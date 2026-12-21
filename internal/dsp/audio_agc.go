package dsp

import "math"

// AudioLeveler implements a broadcast/repeater-style speech-gated voice AGC
// paired with a fast soft-knee peak limiter anchored to a target FM deviation
// (e.g. 3.5 kHz on a 5.0 kHz channel).
//
// Design goals:
//   - Pull loud / over-deviated stations cleanly down into target_dev_hz without harsh clipping.
//   - Lift weak / under-deviated stations up by up to agc_max_boost_db.
//   - Freeze gain during pauses/silence (below voice-activity gate) so background hiss never pumps.
//   - Reset smoothly to unity (0 dB) when squelch closes so each new station starts clean.
type AudioLeveler struct {
	enabled    bool
	ceiling    float64 // Peak amplitude corresponding to target_dev_hz / max_deviation_hz (e.g. 0.70 for 3.5 kHz)
	targetRMS  float64 // Nominal speech RMS target (~10 dB below ceiling -> ~-13 dBFS @ 3.5 kHz)
	gateRMS    float64 // Voice activity gate RMS (-34 dBFS): freeze gain below this so silence isn't boosted
	maxGain    float64 // Linear max boost
	minGain    float64 // Linear max cut
	attackCoef float64 // Syllabic AGC attack (fast cut on loud speech)
	relCoef    float64 // Syllabic AGC release (gentle rise on quiet speech)
	limAtk     float64 // Peak limiter fast attack (~1 ms)
	limRel     float64 // Peak limiter smooth release (~60 ms)

	gain       float64 // Current smoothed syllabic AGC linear gain
	limEnv     float64 // Fast peak envelope for brickwall-free soft limiting
	lastGainDB float64 // Last applied total gain (dB) for telemetry
}

func NewAudioLeveler(enabled bool, maxDevHz, targetDevHz, maxBoostDB, maxCutDB float64, sampleRateHz float64) *AudioLeveler {
	if maxDevHz <= 0 {
		maxDevHz = 5000.0
	}
	if targetDevHz <= 0 {
		targetDevHz = 2500.0
	}
	ceiling := targetDevHz / maxDevHz
	if ceiling > 0.96 {
		ceiling = 0.96
	}
	if ceiling < 0.20 {
		ceiling = 0.20
	}

	if maxBoostDB < 0 {
		maxBoostDB = 0
	}
	if maxBoostDB > 24 {
		maxBoostDB = 24
	}
	if maxCutDB < 0 {
		maxCutDB = 0
	}
	if maxCutDB > 24 {
		maxCutDB = 24
	}

	// AllStarLink-safe nominal speech RMS (~13 dB below ceiling -> ~-19 dBFS @ 2.5 kHz target)
	// so boosted speech stays comfortably inside repeater TX deviation limiters.
	targetRMS := ceiling * 0.22

	return &AudioLeveler{
		enabled:    enabled,
		ceiling:    ceiling,
		targetRMS:  targetRMS,
		gateRMS:    0.0125, // -38 dBFS voice activity threshold (amplifies weak stations down to -37 dBFS while preventing room-echo/dead-carrier feedback)
		maxGain:    math.Pow(10.0, maxBoostDB/20.0),
		minGain:    math.Pow(10.0, -maxCutDB/20.0),
		attackCoef: 1.0 - math.Exp(-1.0/(0.012*sampleRateHz)), // 12 ms fast syllabic attack on hot peaks
		relCoef:    1.0 - math.Exp(-1.0/(0.065*sampleRateHz)), // 65 ms responsive syllabic boost on weak voices
		limAtk:     1.0 - math.Exp(-1.0/(0.001*sampleRateHz)), // 1 ms fast peak limiter attack
		limRel:     1.0 - math.Exp(-1.0/(0.060*sampleRateHz)), // 60 ms peak limiter release
		gain:       1.0,
		limEnv:     0.0,
	}
}

// Reset returns the leveler to unity gain between transmissions (on squelch close).
func (a *AudioLeveler) Reset() {
	a.gain = 1.0
	a.limEnv = 0.0
	a.lastGainDB = 0.0
}

// GainDB returns the most recent AGC gain in dB (positive = boost, negative = cut).
func (a *AudioLeveler) GainDB() float64 {
	return a.lastGainDB
}

// ProcessFrame levels and soft-limits a 20 ms conditioned voice frame in-place.
// If speechActive is false (e.g. squelch closed), the leveler resets cleanly to unity.
func (a *AudioLeveler) ProcessFrame(samples []float64, speechActive bool) {
	if !a.enabled {
		a.lastGainDB = 0.0
		// Still apply hard-clip safety clamp into [-1, +1].
		for i, v := range samples {
			if v > 1.0 {
				samples[i] = 1.0
			} else if v < -1.0 {
				samples[i] = -1.0
			}
		}
		return
	}
	if !speechActive {
		a.Reset()
		return
	}

	// Measure frame RMS before AGC to drive speech-gated syllabic gain target.
	var sumSq float64
	for _, v := range samples {
		sumSq += v * v
	}
	frameRMS := math.Sqrt(sumSq/float64(len(samples)) + 1e-12)

	desiredGain := a.gain
	if frameRMS > a.gateRMS {
		desiredGain = a.targetRMS / frameRMS
		if desiredGain > a.maxGain {
			desiredGain = a.maxGain
		} else if desiredGain < a.minGain {
			desiredGain = a.minGain
		}
	}

	knee := a.ceiling * 0.85
	kneeMargin := a.ceiling - knee

	for i, v := range samples {
		// Smooth per-sample syllabic AGC gain transition (zero zipper noise).
		if desiredGain < a.gain {
			a.gain += a.attackCoef * (desiredGain - a.gain)
		} else if frameRMS > a.gateRMS {
			a.gain += a.relCoef * (desiredGain - a.gain)
		}

		y := v * a.gain

		// Fast peak limiter envelope so sudden plosives / over-deviated spikes stay cleanly within ceiling.
		absY := math.Abs(y)
		if absY > a.limEnv {
			a.limEnv += a.limAtk * (absY - a.limEnv)
		} else {
			a.limEnv += a.limRel * (absY - a.limEnv)
		}
		if a.limEnv > a.ceiling {
			y *= a.ceiling / a.limEnv
		}

		// Soft-knee tanh saturation above 85% of ceiling: mathematically eliminates harsh hard clipping.
		absY = math.Abs(y)
		if absY > knee && kneeMargin > 1e-6 {
			excess := (absY - knee) / kneeMargin
			shaped := knee + kneeMargin*math.Tanh(excess)
			if y < 0 {
				y = -shaped
			} else {
				y = shaped
			}
		}
		samples[i] = y
	}

	// Report total effective gain (syllabic AGC + any active peak limiting) in dB.
	effGain := a.gain
	if a.limEnv > a.ceiling {
		effGain *= a.ceiling / a.limEnv
	}
	if effGain < 1e-4 {
		effGain = 1e-4
	}
	a.lastGainDB = 20.0 * math.Log10(effGain)
}
