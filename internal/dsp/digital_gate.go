package dsp

import (
	"math"
	"strings"
)

const (
	dgSubBlocksPerFrame = 8  // 2.5 ms per sub-block across 20 ms (960 samples @ 48 kHz = 120 samples/block)
	dgHistoryBlocks     = 48 // 120 ms rolling window = 2 full DMR TDMA 60 ms superframes
)

// DigitalGateResult reports per-frame experimental digital-mode interference classification.
type DigitalGateResult struct {
	Detected   bool    // True when a digital mode signature is confirmed
	Gated      bool    // True when action=="block" and squelch was actively suppressed
	Mode       string  // "", "DMR-TDMA", "4FSK/Digital"
	Confidence float64 // 0.0 to 1.0
	Kurtosis   float64 // Smoothed discriminator 4th-moment kurtosis (analog speech > 3.5; 4FSK ~ 1.6-2.4)
	SymRatio   float64 // 2.0-4.8 kHz symbol-band / 0.3-1.8 kHz voice-band energy ratio
	SlewRatio  float64 // Normalized discriminator slew rate
	TDMADropDB float64 // 120 ms envelope dynamic range (dB)
}

// DigitalGate implements an experimental, zero-added-latency classifier that distinguishes
// digital FM interference (DMR TDMA, dual-slot DMR, P25 C4FM, YSF, NXDN, D-STAR) from
// analog FM voice, dead carriers, CW IDs, and test tones.
//
// Zero-allocation per 20 ms frame (<0.05 ms CPU per frame); completely bypassed when disabled.
type DigitalGate struct {
	enabled     bool
	blockMode   bool // true = "block", false = "log_only"
	maxDevHz    float64
	ctcssMode   bool
	confirmNeed int
	holdFrames  int
	scoreThresh float64

	// Lightweight IIR band-split filters (@ 48 kHz)
	discLPF4k2 Biquad // 4.2 kHz LPF to strip wideband receiver noise before kurtosis/slew
	lowLPF1k2  Biquad // 1.2 kHz LPF for speech-fundamental / 1 kHz tone reference band
	symHPF1k4  Biquad // 1.4 kHz HPF paired with 4.2 kHz LPF covering 4800 sym/s Nyquist band (1.4-4.2 kHz)

	// Rolling 120 ms (48 x 2.5 ms) RF envelope RMS buffer for DMR TDMA burst detection
	envRing  [dgHistoryBlocks]float64
	envPos   int
	envCount int

	// Hysteresis state
	hitStreak int
	holdLeft  int
	lastMode  string
	lastConf  float64
}

// NewDigitalGate creates an experimental digital-mode interference gate.
func NewDigitalGate(enabled bool, sensitivity, action string, maxDevHz float64, ctcssMode bool) *DigitalGate {
	if maxDevHz <= 0 {
		maxDevHz = 5000.0
	}
	block := strings.ToLower(strings.TrimSpace(action)) != "log_only"
	confirmNeed := 3 // 60 ms
	holdFrames := 6  // 120 ms (spans DMR TDMA off-slot gap cleanly)
	scoreThresh := 0.62
	switch strings.ToLower(strings.TrimSpace(sensitivity)) {
	case "high":
		confirmNeed = 2
		scoreThresh = 0.52
	case "low":
		confirmNeed = 5
		scoreThresh = 0.74
	}
	return &DigitalGate{
		enabled:     enabled,
		blockMode:   block,
		maxDevHz:    maxDevHz,
		ctcssMode:   ctcssMode,
		confirmNeed: confirmNeed,
		holdFrames:  holdFrames,
		scoreThresh: scoreThresh,
		discLPF4k2:  NewLowPassBiquad(4200.0, float64(IntermediateRateHz), 0.7071),
		lowLPF1k2:   NewLowPassBiquad(1200.0, float64(IntermediateRateHz), 0.7071),
		symHPF1k4:   NewHighPassBiquad(1400.0, float64(IntermediateRateHz), 0.7071),
	}
}

// Enabled reports whether the experimental gate is active.
func (dg *DigitalGate) Enabled() bool {
	return dg != nil && dg.enabled
}

// BlockEnabled reports whether confirmed digital interference should suppress squelch.
func (dg *DigitalGate) BlockEnabled() bool {
	return dg != nil && dg.enabled && dg.blockMode
}

// Reset clears envelope history and hysteresis counters when channel returns to idle.
func (dg *DigitalGate) Reset() {
	if dg == nil {
		return
	}
	dg.envPos = 0
	dg.envCount = 0
	dg.hitStreak = 0
	dg.holdLeft = 0
	dg.lastMode = ""
	dg.lastConf = 0
}

// Analyze inspects one 20 ms frame of 48 kHz baseband IQ and FM discriminator samples.
// Runs in parallel with squelch evaluation with zero added audio latency.
func (dg *DigitalGate) Analyze(iq48k []complex64, disc48k []float32, carrierPresent bool, quietingDB float64, ctcss CTCSSResult) DigitalGateResult {
	if dg == nil || !dg.enabled {
		return DigitalGateResult{}
	}
	n := len(iq48k)
	if len(disc48k) < n {
		n = len(disc48k)
	}
	if n < dgSubBlocksPerFrame || (!carrierPresent && dg.holdLeft == 0) {
		dg.Reset()
		return DigitalGateResult{}
	}

	// 1. Update 2.5 ms baseband IQ envelope ring (detects DMR 30 ms / 16.67 Hz TDMA pulsing).
	subLen := n / dgSubBlocksPerFrame
	for sb := 0; sb < dgSubBlocksPerFrame; sb++ {
		start := sb * subLen
		end := start + subLen
		if sb == dgSubBlocksPerFrame-1 {
			end = n
		}
		var pSum float64
		for i := start; i < end; i++ {
			re := float64(real(iq48k[i]))
			im := float64(imag(iq48k[i]))
			pSum += re*re + im*im
		}
		rms := math.Sqrt(pSum/float64(end-start) + 1e-18)
		dg.envRing[dg.envPos] = rms
		dg.envPos = (dg.envPos + 1) % dgHistoryBlocks
		if dg.envCount < dgHistoryBlocks {
			dg.envCount++
		}
	}

	tdmaScore, tdmaDropDB := dg.evalTDMA()

	// 2. Discriminator waveform statistics (4FSK / GMSK / digital vs analog voice & pure tones).
	// Remove carrier frequency offset first.
	var meanSum float64
	for i := 0; i < n; i++ {
		meanSum += float64(disc48k[i])
	}
	mean := meanSum / float64(n)

	var m2, m4 float64
	var diffSqSum float64
	var lowPow, symPow float64
	var prevSmooth float64
	for i := 0; i < n; i++ {
		x := float64(disc48k[i]) - mean
		sm := dg.discLPF4k2.Process(x)
		x2 := sm * sm
		m2 += x2
		m4 += x2 * x2
		if i > 0 {
			d := sm - prevSmooth
			diffSqSum += d * d
		}
		prevSmooth = sm

		lo := dg.lowLPF1k2.Process(sm)
		sy := dg.symHPF1k4.Process(sm)
		lowPow += lo * lo
		symPow += sy * sy
	}

	invN := 1.0 / float64(n)
	variance := m2 * invN
	rmsNorm := math.Sqrt(variance + 1e-18)
	rmsHz := rmsNorm * dg.maxDevHz

	var kurtosis float64
	if variance > 1e-12 {
		kurtosis = (m4 * invN) / (variance * variance)
	}
	slewRatio := math.Sqrt(diffSqSum/float64(n-1)+1e-18) / (rmsNorm + 1e-9)
	symRatio := symPow / (lowPow + 1e-12)

	// Score broadband FSK/digital waveform only when carrier is actually modulated (not dead carrier / idle PL)
	// and has enough FM quieting that we aren't scoring pure unsquelched white discriminator noise.
	fskScore := 0.0
	if carrierPresent && quietingDB >= 4.0 && rmsHz >= 550.0 {
		// All three physical digital signatures must concur:
		//   (a) High 1.4-4.2 kHz symbol-Nyquist band relative to <1.2 kHz voice-fundamental band
		//       (4800 sym/s 4FSK/GMSK has flat spectrum across 0-2.4 kHz -> ratio ~0.6-1.2;
		//        human speech & 1 kHz tones are heavily biased <1.2 kHz -> ratio <0.25)
		//   (b) Flat / platykurtic FSK distribution (kurtosis < 2.75; analog speech is spiky > 3.5)
		//   (c) Elevated symbol-transition slew rate (slew >= 0.17; 1 kHz tone is 0.13, speech is 0.08-0.15)
		symComp := clamp01((symRatio - 0.35) / 0.50)
		kurtComp := clamp01((2.85 - kurtosis) / 1.05)
		slewComp := clamp01((slewRatio - 0.16) / 0.12)
		if symComp > 0.15 && kurtComp > 0.15 && slewComp > 0.15 {
			fskScore = 0.40*symComp + 0.30*kurtComp + 0.30*slewComp
		}
	}

	// Select winning digital mode signature & confidence.
	frameScore := fskScore
	frameMode := ""
	if tdmaScore >= 0.65 && tdmaScore >= fskScore {
		frameScore = tdmaScore
		frameMode = "DMR-TDMA"
	} else if fskScore > 0 {
		frameMode = "4FSK/Digital"
		if tdmaScore >= 0.45 {
			frameMode = "DMR-TDMA"
			frameScore = math.Min(1.0, frameScore+0.20)
		}
	}

	// Extra protection for genuine analog stations carrying a locked CTCSS tone:
	// - DMR/digital signals cannot produce a clean >=14 dB SNR CTCSS tone alongside >=12 dB FM quieting.
	// - Weak/moderate analog FM voice (6-12 dB quieting) has white hiss in 1.4-4.2 kHz that can mimic
	//   broadband 4FSK slew/spectrum; never false-gate non-TDMA signals carrying a matched PL tone (>=8 dB SNR).
	plProtected := dg.ctcssMode && ctcss.Matched &&
		((ctcss.SNRDB >= 14.0 && quietingDB >= 12.0) ||
			(frameMode != "DMR-TDMA" && ctcss.SNRDB >= 8.0 && quietingDB >= 6.0))
	if plProtected {
		if dg.hitStreak > 0 {
			dg.hitStreak--
		}
		if dg.holdLeft > 0 {
			dg.holdLeft--
			if dg.holdLeft == 0 {
				dg.lastMode = ""
				dg.lastConf = 0
			}
		}
		return DigitalGateResult{
			Kurtosis:   math.Round(kurtosis*100) / 100,
			SymRatio:   math.Round(symRatio*100) / 100,
			SlewRatio:  math.Round(slewRatio*100) / 100,
			TDMADropDB: math.Round(tdmaDropDB*10) / 10,
		}
	}

	thresh := dg.scoreThresh
	if dg.ctcssMode && ctcss.Matched && ctcss.SNRDB >= 10.0 && frameMode != "DMR-TDMA" {
		thresh += 0.12
	}

	if frameScore >= thresh && frameMode != "" {
		dg.hitStreak++
		if dg.hitStreak >= dg.confirmNeed {
			dg.holdLeft = dg.holdFrames
			dg.lastMode = frameMode
			dg.lastConf = frameScore
		}
	} else {
		if dg.hitStreak > 0 {
			dg.hitStreak--
		}
		if dg.holdLeft > 0 {
			dg.holdLeft--
			if dg.holdLeft == 0 {
				dg.lastMode = ""
				dg.lastConf = 0
			}
		}
	}

	detected := dg.holdLeft > 0
	return DigitalGateResult{
		Detected:   detected,
		Gated:      detected && dg.blockMode,
		Mode:       dg.lastMode,
		Confidence: math.Round(dg.lastConf*100) / 100,
		Kurtosis:   math.Round(kurtosis*100) / 100,
		SymRatio:   math.Round(symRatio*100) / 100,
		SlewRatio:  math.Round(slewRatio*100) / 100,
		TDMADropDB: math.Round(tdmaDropDB*10) / 10,
	}
}

// evalTDMA evaluates the 120 ms rolling 2.5 ms envelope buffer for DMR TDMA burst pulsing
// (27.5 ms ON / 32.5 ms OFF repeating every 60 ms = ~45% duty cycle, >11 dB ON/OFF step, 2-6 transitions).
func (dg *DigitalGate) evalTDMA() (score float64, dropDB float64) {
	if dg.envCount < 40 { // Need ~100-120 ms (at least 1.5-2 full 60 ms TDMA frames) to avoid key-up/unkey false hits
		return 0, 0
	}
	n := dg.envCount
	maxV := 0.0
	minV := math.MaxFloat64
	for i := 0; i < n; i++ {
		v := dg.envRing[i]
		if v > maxV {
			maxV = v
		}
		if v < minV {
			minV = v
		}
	}
	if maxV < 1e-4 {
		return 0, 0
	}
	ratio := maxV / (minV + 1e-9)
	dropDB = 20.0 * math.Log10(ratio)
	if dropDB < 10.0 {
		return 0, dropDB
	}

	// Count ON/OFF duty cycle and clean burst edges in chronological order.
	mid := maxV * 0.45
	onCount := 0
	transitions := 0
	start := (dg.envPos - n + dgHistoryBlocks) % dgHistoryBlocks
	prevOn := dg.envRing[start] >= mid
	for i := 0; i < n; i++ {
		idx := (start + i) % dgHistoryBlocks
		isOn := dg.envRing[idx] >= mid
		if isOn {
			onCount++
		}
		if i > 0 && isOn != prevOn {
			transitions++
			prevOn = isOn
		}
	}
	duty := float64(onCount) / float64(n)
	// Single-slot DMR TDMA repeats every 60 ms (~45% duty, >= 3 clean ON/OFF edges over 100-120 ms);
	// requiring >= 3 transitions rejects single analog key-up/unkey or RF gain-step edges.
	if duty >= 0.22 && duty <= 0.78 && transitions >= 3 && transitions <= 8 {
		dropComp := clamp01((dropDB - 10.0) / 10.0)
		dutyComp := 1.0 - math.Min(1.0, math.Abs(duty-0.46)/0.35)
		return 0.60*dropComp + 0.40*dutyComp, dropDB
	}
	return 0, dropDB
}
