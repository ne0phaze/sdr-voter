package sdr

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

// SynthSource generates synthetic NBFM + CTCSS + voice tone + AWGN IQ samples
// for offline/bench testing without live RF hardware.
type SynthSource struct {
	sampleRate    int
	profile       string
	ctcssHz       float64
	voiceHz       float64
	snrDB         float64
	keyOnSamples  int64
	keyOffSamples int64
	paced         bool

	rng        *rand.Rand
	sampleIdx  int64
	fmPhase    float64
	ctcssPhase float64
	voicePhase float64
	startTime  time.Time
}

func NewSynthSource(cfg config.SDRConfig, paced bool) *SynthSource {
	sr := cfg.SampleRateHz
	if sr <= 0 {
		sr = 240000
	}
	keyOn := int64(math.Round(cfg.SynthKeyOnSec * float64(sr)))
	if keyOn < int64(sr/10) {
		keyOn = int64(sr)
	}
	keyOff := int64(math.Round(cfg.SynthKeyOffSec * float64(sr)))
	if keyOff < 0 {
		keyOff = 0
	}
	return &SynthSource{
		sampleRate:    sr,
		profile:       cfg.SynthProfile,
		ctcssHz:       cfg.SynthCTCSSHz,
		voiceHz:       cfg.SynthVoiceHz,
		snrDB:         cfg.SynthSNRDB,
		keyOnSamples:  keyOn,
		keyOffSamples: keyOff,
		paced:         paced,
		rng:           rand.New(rand.NewSource(42)),
	}
}

func (s *SynthSource) Name() string      { return "synth:" + s.profile }
func (s *SynthSource) SampleRateHz() int { return s.sampleRate }
func (s *SynthSource) Close() error      { return nil }

func (s *SynthSource) isKeyed(sampleIdx int64) bool {
	switch s.profile {
	case "steady":
		return true
	case "noise_only":
		return false
	default: // "keyed_tone"
		cycle := s.keyOnSamples + s.keyOffSamples
		if cycle <= 0 {
			return true
		}
		// Start unkeyed for 0.6 s so auto-noise-floor calibration sees noise first,
		// then alternate key-on / key-off cleanly.
		warmup := int64(float64(s.sampleRate) * 0.6)
		if sampleIdx < warmup {
			return false
		}
		pos := (sampleIdx - warmup) % cycle
		return pos < s.keyOnSamples
	}
}

func (s *SynthSource) ReadIQ(dst []complex64) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if s.paced {
		if s.startTime.IsZero() {
			s.startTime = time.Now()
		}
	}

	fs := float64(s.sampleRate)
	twoPiOverFs := 2.0 * math.Pi / fs
	ctcssStep := twoPiOverFs * s.ctcssHz
	voiceStep := twoPiOverFs * s.voiceHz

	// Standard NBFM deviations: ~600 Hz CTCSS (12% of 5 kHz), ~2400 Hz voice tone.
	ctcssDev := 600.0
	if s.ctcssHz <= 0 {
		ctcssDev = 0
	}
	voiceDev := 2400.0
	if s.voiceHz <= 0 {
		voiceDev = 0
	}

	// Noise floor RMS per I/Q component (~-57 dBFS in-channel, realistic RTL-SDR noise floor).
	const noiseSigma = 0.004
	// Carrier amplitude chosen so channel SNR matches synth_snr_db (accounting for 48 kHz channel vs fs).
	bwFactor := math.Sqrt(fs / 25000.0)
	carrierAmp := noiseSigma * math.Sqrt(2.0) * math.Pow(10.0, s.snrDB/20.0) / bwFactor
	if carrierAmp > 0.7 {
		carrierAmp = 0.7
	}

	for i := 0; i < len(dst); i++ {
		ni := s.rng.NormFloat64() * noiseSigma
		nq := s.rng.NormFloat64() * noiseSigma

		if s.isKeyed(s.sampleIdx) {
			instFreq := 0.0
			if ctcssDev > 0 {
				instFreq += ctcssDev * math.Sin(s.ctcssPhase)
				s.ctcssPhase += ctcssStep
				if s.ctcssPhase >= 2*math.Pi {
					s.ctcssPhase -= 2 * math.Pi
				}
			}
			if voiceDev > 0 {
				instFreq += voiceDev * math.Sin(s.voicePhase)
				s.voicePhase += voiceStep
				if s.voicePhase >= 2*math.Pi {
					s.voicePhase -= 2 * math.Pi
				}
			}
			s.fmPhase += twoPiOverFs * instFreq
			if s.fmPhase >= 2*math.Pi {
				s.fmPhase -= 2 * math.Pi
			} else if s.fmPhase < 0 {
				s.fmPhase += 2 * math.Pi
			}
			ci := carrierAmp * math.Cos(s.fmPhase)
			cq := carrierAmp * math.Sin(s.fmPhase)
			dst[i] = complex(float32(ci+ni), float32(cq+nq))
		} else {
			dst[i] = complex(float32(ni), float32(nq))
		}
		s.sampleIdx++
	}

	if s.paced {
		targetElapsed := time.Duration(float64(s.sampleIdx) / fs * float64(time.Second))
		if wait := targetElapsed - time.Since(s.startTime); wait > 0 {
			time.Sleep(wait)
		}
	}
	return len(dst), nil
}

// FileSource replays recorded raw IQ files (.cu8 or .cf32) for repeatable bench tests.
type FileSource struct {
	path       string
	format     string
	sampleRate int
	loop       bool
	paced      bool

	f         *os.File
	rawBuf    []byte
	sampleIdx int64
	startTime time.Time
}

func NewFileSource(cfg config.SDRConfig, paced bool) (*FileSource, error) {
	f, err := os.Open(cfg.FilePath)
	if err != nil {
		return nil, fmt.Errorf("open iq file %q: %w", cfg.FilePath, err)
	}
	format := cfg.FileFormat
	if format == "" {
		format = "cu8"
	}
	if format != "cu8" && format != "cf32" {
		f.Close()
		return nil, fmt.Errorf("unsupported file_format %q (expected cu8 or cf32)", format)
	}
	return &FileSource{
		path:       cfg.FilePath,
		format:     format,
		sampleRate: cfg.SampleRateHz,
		loop:       cfg.FileLoop,
		paced:      paced,
		f:          f,
	}, nil
}

func (f *FileSource) Name() string      { return fmt.Sprintf("file(%s):%s", f.format, f.path) }
func (f *FileSource) SampleRateHz() int { return f.sampleRate }
func (f *FileSource) Close() error {
	if f.f != nil {
		return f.f.Close()
	}
	return nil
}

func (f *FileSource) ReadIQ(dst []complex64) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if f.paced && f.startTime.IsZero() {
		f.startTime = time.Now()
	}

	bytesPerSample := 2
	if f.format == "cf32" {
		bytesPerSample = 8
	}
	need := len(dst) * bytesPerSample
	if len(f.rawBuf) < need {
		f.rawBuf = make([]byte, need)
	}
	buf := f.rawBuf[:need]

	total := 0
	for total < need {
		n, err := f.f.Read(buf[total:])
		total += n
		if err == io.EOF {
			if f.loop {
				if _, serr := f.f.Seek(0, io.SeekStart); serr != nil {
					return 0, serr
				}
				if total == 0 && n == 0 {
					return 0, io.EOF
				}
				continue
			}
			if total == 0 {
				return 0, io.EOF
			}
			break
		}
		if err != nil {
			return 0, err
		}
	}

	samples := total / bytesPerSample
	if f.format == "cu8" {
		cu8ToComplex64(buf[:samples*2], dst[:samples])
	} else {
		for i := 0; i < samples; i++ {
			re := math.Float32frombits(binary.LittleEndian.Uint32(buf[i*8:]))
			im := math.Float32frombits(binary.LittleEndian.Uint32(buf[i*8+4:]))
			dst[i] = complex(re, im)
		}
	}

	f.sampleIdx += int64(samples)
	if f.paced {
		targetElapsed := time.Duration(float64(f.sampleIdx) / float64(f.sampleRate) * float64(time.Second))
		if wait := targetElapsed - time.Since(f.startTime); wait > 0 {
			time.Sleep(wait)
		}
	}
	return samples, nil
}
