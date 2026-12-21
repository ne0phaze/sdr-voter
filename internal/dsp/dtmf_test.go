package dsp

import (
	"math"
	"testing"

	"github.com/ne0phaze/sdr-voter/internal/audio"
)

func genDTMFTonePCM(digit byte, durMs int, amp float64) []int16 {
	var rFreq, cFreq float64
	for r := 0; r < 4; r++ {
		for c := 0; c < 4; c++ {
			if dtmfKeyMap[r][c] == digit {
				rFreq = dtmfRowFreqs[r]
				cFreq = dtmfColFreqs[c]
			}
		}
	}
	n := (AudioRateHz * durMs) / 1000
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		t := float64(i) / float64(AudioRateHz)
		v := 0.5*amp*math.Sin(2*math.Pi*rFreq*t) + 0.5*amp*math.Sin(2*math.Pi*cFreq*t)
		out[i] = int16(math.Round(v * 32767.0))
	}
	return out
}

func genSpeechPCM(durMs int, rmsTargetDBFS float64) []int16 {
	n := (AudioRateHz * durMs) / 1000
	out := make([]int16, n)
	raw := make([]float64, n)
	var powSum float64
	for i := 0; i < n; i++ {
		t := float64(i) / float64(AudioRateHz)
		v := 0.55*math.Sin(2*math.Pi*410*t) + 0.30*math.Sin(2*math.Pi*980*t) + 0.15*math.Sin(2*math.Pi*1720*t)
		raw[i] = v
		powSum += v * v
	}
	curRMS := math.Sqrt(powSum / float64(n))
	wantRMS := math.Pow(10.0, rmsTargetDBFS/20.0)
	scale := (wantRMS / curRMS) * 32767.0
	for i, v := range raw {
		s := math.Round(v * scale)
		if s > 32767 {
			s = 32767
		} else if s < -32767 {
			s = -32767
		}
		out[i] = int16(s)
	}
	return out
}

func TestDTMFDetectorDecodesSequenceWithRepeatedDigitsAndRejectsSpeech(t *testing.T) {
	det := NewDTMFDetector(float64(AudioRateHz))

	// Build "*55" sequence: 80 ms tone + 60 ms silence between digits.
	var pcm []int16
	for _, ch := range []byte{'*', '5', '5'} {
		pcm = append(pcm, genDTMFTonePCM(ch, 80, 0.45)...)
		pcm = append(pcm, make([]int16, (AudioRateHz*60)/1000)...)
	}
	// Follow with 600 ms of speech -> must NOT false-trigger any DTMF digits!
	pcm = append(pcm, genSpeechPCM(600, -25.0)...)

	var decoded string
	for off := 0; off+AudioFrameSamples <= len(pcm); off += AudioFrameSamples {
		if d, _ := det.ProcessFrame(pcm[off : off+AudioFrameSamples]); d != 0 {
			decoded += string(d)
		}
	}
	if decoded != "*55" {
		t.Fatalf("expected DTMF sequence \"*55\", got %q", decoded)
	}
}

func TestDTMFDetectorFastPreEmphasizedAndQuietHTBursts(t *testing.T) {
	det := NewDTMFDetector(float64(AudioRateHz))
	det.SetFlatInput(true)

	// Simulate an HT with +10 dB high-group pre-emphasis twist, 45 ms tone / 45 ms gap,
	// quiet level (~-34 dBFS), and 12 ms frame misalignment!
	genTwisted := func(digit byte, durMs int) []int16 {
		var rFreq, cFreq float64
		for r := 0; r < 4; r++ {
			for c := 0; c < 4; c++ {
				if dtmfKeyMap[r][c] == digit {
					rFreq = dtmfRowFreqs[r]
					cFreq = dtmfColFreqs[c]
				}
			}
		}
		n := (AudioRateHz * durMs) / 1000
		out := make([]int16, n)
		for i := 0; i < n; i++ {
			tSec := float64(i) / float64(AudioRateHz)
			// Row tone -10 dB below col tone (simulating heavy FM pre-emphasis on flat discriminator audio)
			v := 0.025*math.Sin(2*math.Pi*rFreq*tSec) + 0.079*math.Sin(2*math.Pi*cFreq*tSec)
			out[i] = int16(math.Round(v * 32767.0))
		}
		return out
	}

	var pcm []int16
	pcm = append(pcm, make([]int16, 96)...) // 12 ms unaligned start offset
	for _, ch := range []byte{'*', '5', '5'} {
		pcm = append(pcm, genTwisted(ch, 45)...)
		pcm = append(pcm, make([]int16, (AudioRateHz*45)/1000)...)
	}
	pcm = append(pcm, make([]int16, 320)...)

	var decoded string
	for off := 0; off+AudioFrameSamples <= len(pcm); off += AudioFrameSamples {
		if d, _ := det.ProcessFrame(pcm[off : off+AudioFrameSamples]); d != 0 {
			decoded += string(d)
		}
	}
	if decoded != "*55" {
		t.Fatalf("expected twisted fast 45ms \"*55\" to decode cleanly, got %q", decoded)
	}
}

func TestDTMFDetectorWeakNoisyFMStation(t *testing.T) {
	det := NewDTMFDetector(float64(AudioRateHz))
	det.SetFlatInput(false) // Already de-emphasized by chan_voter host_flags

	// Weak station: quiet -35 dBFS DTMF tones buried in broadband FM hiss (~7 dB SNR across 300-3400 Hz).
	var seed uint32 = 0x12345678
	nextRand := func() float64 {
		seed ^= seed << 13
		seed ^= seed >> 17
		seed ^= seed << 5
		return (float64(seed)/float64(0xFFFFFFFF))*2.0 - 1.0
	}

	var pcm []int16
	appendNoisy := func(sig []int16, noiseAmp float64) {
		for _, s := range sig {
			v := float64(s) + nextRand()*noiseAmp*32767.0
			if v > 32767 {
				v = 32767
			} else if v < -32768 {
				v = -32768
			}
			pcm = append(pcm, int16(v))
		}
	}
	for _, ch := range []byte{'*', '5', '5'} {
		appendNoisy(genDTMFTonePCM(ch, 75, 0.025), 0.022)
		appendNoisy(make([]int16, 480), 0.022) // 60 ms noisy inter-digit gap
	}
	appendNoisy(make([]int16, 480), 0.022)

	var decoded string
	for off := 0; off+AudioFrameSamples <= len(pcm); off += AudioFrameSamples {
		if d, _ := det.ProcessFrame(pcm[off : off+AudioFrameSamples]); d != 0 {
			decoded += string(d)
		}
	}
	if decoded != "*55" {
		t.Fatalf("expected weak noisy FM \"*55\" to decode cleanly, got %q", decoded)
	}
}

func TestGradeAudioLevelSixTiers(t *testing.T) {
	cases := []struct {
		rmsDBFS float64
		want    string
	}{
		{-36.0, audio.LevelVeryLow},
		{-30.0, audio.LevelLow},
		{-24.5, audio.LevelPrettyGood},
		{-19.5, audio.LevelNormal},
		{-15.0, audio.LevelLittleHigh},
		{-11.0, audio.LevelTooHot},
	}
	for _, tc := range cases {
		// Prepend a stray DTMF tone + silence to verify DTMF is excluded from grading.
		var pcm []int16
		pcm = append(pcm, genDTMFTonePCM('5', 80, 0.6)...)
		pcm = append(pcm, make([]int16, 800)...)
		pcm = append(pcm, genSpeechPCM(600, tc.rmsDBFS)...)
		g := GradeAudioLevel(pcm)
		if !g.HasSpeech {
			t.Fatalf("rms=%.1f dBFS: expected HasSpeech=true", tc.rmsDBFS)
		}
		if g.LevelKey != tc.want {
			t.Fatalf("rms=%.1f dBFS: got level %q (measured RMS %.1f, peak %.2f kHz), want %q",
				tc.rmsDBFS, g.LevelKey, g.ActiveRMSDBFS, g.PeakDevKHz, tc.want)
		}
		if len(g.TrimmedPCM) < AudioFrameSamples*10 {
			t.Fatalf("rms=%.1f dBFS: expected trimmed PCM, got %d samples", tc.rmsDBFS, len(g.TrimmedPCM))
		}
	}

	// Bare DTMF with no speech must report HasSpeech=false (triggers two-key armed window).
	bare := genDTMFTonePCM('*', 100, 0.5)
	bare = append(bare, make([]int16, 1600)...)
	if g := GradeAudioLevel(bare); g.HasSpeech {
		t.Fatalf("expected HasSpeech=false for bare DTMF without voice, got %+v", g)
	}

	// Natural human speech at -18.7 dBFS RMS with brief 5 kHz plosive consonants and 0% clipping
	// must grade as "normal" (never false-flagged as "too_hot").
	plosiveSpeech := genSpeechPCM(1000, -19.5)
	for f := 5; f < len(plosiveSpeech)/AudioFrameSamples; f += 10 {
		// Inject brief high-crest consonant plosive (22,500 peak, 0% clip) on 10% of frames
		off := f * AudioFrameSamples
		plosiveSpeech[off+20] = 22500
		plosiveSpeech[off+21] = -21000
	}
	gp := GradeAudioLevel(plosiveSpeech)
	if !gp.HasSpeech || gp.LevelKey != audio.LevelNormal {
		t.Fatalf("expected normal-RMS speech with plosive consonants to grade as 'normal', got %+v", gp)
	}
}
