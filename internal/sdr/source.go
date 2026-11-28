package sdr

import (
	"context"
	"fmt"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

// Source provides a stream of complex baseband IQ samples normalized to [-1, +1].
type Source interface {
	Name() string
	SampleRateHz() int
	// ReadIQ fills dst with up to len(dst) complex64 samples.
	ReadIQ(dst []complex64) (int, error)
	Close() error
}

// GainController is optionally implemented by live SDR sources that support
// zero-interruption runtime RF gain control (e.g. rtl_tcp / local RTL-SDR).
type GainController interface {
	SetGainDB(gainDB float64) error
	SetHardwareAGC(enabled bool) error
	SupportsLiveGain() bool
}

// OffsetProvider is optionally implemented by hardware SDR sources that tune
// off-center (hardware tuned to FrequencyHz - OffsetHz) to avoid the 0 Hz DC spike
// and odd-harmonic ADC clipping foldback into the voice band.
type OffsetProvider interface {
	TuningOffsetHz() int
}

// EffectiveOffsetHz returns a safe hardware offset frequency (Hz) for the given sample rate.
func EffectiveOffsetHz(requestedOffsetHz, sampleRateHz int) int {
	if requestedOffsetHz == 0 {
		return 0
	}
	maxSafe := sampleRateHz/2 - 20000
	if maxSafe < 20000 {
		return 0
	}
	if requestedOffsetHz > maxSafe {
		return maxSafe
	}
	if requestedOffsetHz < -maxSafe {
		return -maxSafe
	}
	return requestedOffsetHz
}

// R820TGainSteps lists the 29 standard discrete hardware gain steps (dB) for
// Rafael Micro R820T / R820T2 / R828D tuners used in RTL-SDR v3/v4/Nooelec dongles.
var R820TGainSteps = []float64{
	0.0, 0.9, 1.4, 2.7, 3.7, 7.7, 8.7, 12.5, 14.4, 15.7,
	16.6, 19.7, 20.7, 22.9, 25.4, 28.0, 29.7, 32.8, 33.8, 36.4,
	37.2, 38.6, 40.2, 42.1, 43.4, 43.9, 44.5, 48.0, 49.6,
}

// SnapR820TGain returns the nearest standard R820T gain step and its index.
func SnapR820TGain(targetDB float64) (float64, int) {
	if targetDB <= R820TGainSteps[0] {
		return R820TGainSteps[0], 0
	}
	last := len(R820TGainSteps) - 1
	if targetDB >= R820TGainSteps[last] {
		return R820TGainSteps[last], last
	}
	bestIdx := 0
	bestDiff := 1e9
	for i, g := range R820TGainSteps {
		d := g - targetDB
		if d < 0 {
			d = -d
		}
		if d < bestDiff {
			bestDiff = d
			bestIdx = i
		}
	}
	return R820TGainSteps[bestIdx], bestIdx
}

// cu8LUT maps unsigned 8-bit RTL-SDR I/Q bytes [0..255] to float32 [-1..+1].
var cu8LUT [256]float32

func init() {
	for i := 0; i < 256; i++ {
		cu8LUT[i] = (float32(i) - 127.5) * (1.0 / 127.5)
	}
}

// cu8ToComplex64 converts interleaved uint8 I,Q pairs into complex64 samples.
func cu8ToComplex64(raw []byte, dst []complex64) int {
	n := len(raw) / 2
	if n > len(dst) {
		n = len(dst)
	}
	for i := 0; i < n; i++ {
		dst[i] = complex(cu8LUT[raw[2*i]], cu8LUT[raw[2*i+1]])
	}
	return n
}

// NewSource creates an SDR input backend based on config.
func NewSource(ctx context.Context, cfg config.SDRConfig) (Source, error) {
	switch cfg.Backend {
	case "synth":
		return NewSynthSource(cfg, true), nil
	case "file":
		return NewFileSource(cfg, true)
	case "rtl_tcp":
		return NewRTLTCPSource(ctx, cfg)
	case "rtlsdr":
		return NewRTLSDRSource(ctx, cfg)
	default:
		return nil, fmt.Errorf("unknown sdr backend %q", cfg.Backend)
	}
}
