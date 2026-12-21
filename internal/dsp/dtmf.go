package dsp

import (
	"math"
)

const (
	dtmfWinLen = 160 // 20 ms analysis window @ 8 kHz
	dtmfHopLen = 80  // 10 ms hop (50% overlap catches 40-50 ms HT DTMF tones & gaps cleanly)
)

var (
	dtmfRowFreqs = [4]float64{697.0, 770.0, 852.0, 941.0}
	dtmfColFreqs = [4]float64{1209.0, 1336.0, 1477.0, 1633.0}
	dtmfKeyMap   = [4][4]byte{
		{'1', '2', '3', 'A'},
		{'4', '5', '6', 'B'},
		{'7', '8', '9', 'C'},
		{'*', '0', '#', 'D'},
	}
	dtmfHann    [dtmfWinLen]float64
	dtmfHannSum float64 // sum(w[i]) for coherent amplitude normalization
	dtmfHannPow float64 // sum(w[i]^2) for windowed signal power normalization
)

func init() {
	for i := 0; i < dtmfWinLen; i++ {
		w := 0.5 * (1.0 - math.Cos(2.0*math.Pi*float64(i)/float64(dtmfWinLen-1)))
		dtmfHann[i] = w
		dtmfHannSum += w
		dtmfHannPow += w * w
	}
}

// DTMFDetector implements an ITU-T Q.23/Q.24 Goertzel 8-tone DTMF decoder on 8 kHz PCM
// frames with Hann windowing, 10 ms overlapped hops, optional internal 750 us FM de-emphasis
// (so flat-discriminator AllStarLink audio decodes FM pre-emphasized HTs cleanly), twist
// checks, and 2nd-harmonic voice talk-off rejection. Zero allocations per frame.
type DTMFDetector struct {
	rowCoef    [4]float64
	colCoef    [4]float64
	rowH2      [4]float64
	colH2      [4]float64
	applyDeemp bool
	deempAlpha float64
	deempPrev  float64

	// 160-sample sliding buffer (prev 80 + cur 80) for 10 ms overlapped analysis
	prevHalf [dtmfHopLen]float64
	havePrev bool
	winBuf   [dtmfWinLen]float64

	cand     byte
	candHits int
	candMiss int
	latched  byte
	gapHits  int
}

// NewDTMFDetector initializes Goertzel coefficients for 8 kHz narrowband voice audio.
// By default internal 750 us de-emphasis is enabled for DTMF analysis (pass SetFlatInput(false)
// if input audio is already de-emphasized).
func NewDTMFDetector(sampleRateHz float64) *DTMFDetector {
	if sampleRateHz <= 0 {
		sampleRateHz = float64(AudioRateHz)
	}
	// Single-pole 750 us de-emphasis: tau = 750e-6 s => fc = 212 Hz => alpha = 1 - exp(-1/(fs*tau))
	alpha := 1.0 - math.Exp(-1.0/(sampleRateHz*750e-6))
	d := &DTMFDetector{
		applyDeemp: true,
		deempAlpha: alpha,
	}
	for i := 0; i < 4; i++ {
		d.rowCoef[i] = 2.0 * math.Cos(2.0*math.Pi*dtmfRowFreqs[i]/sampleRateHz)
		d.colCoef[i] = 2.0 * math.Cos(2.0*math.Pi*dtmfColFreqs[i]/sampleRateHz)
		d.rowH2[i] = 2.0 * math.Cos(2.0*math.Pi*(2.0*dtmfRowFreqs[i])/sampleRateHz)
		d.colH2[i] = 2.0 * math.Cos(2.0*math.Pi*(2.0*dtmfColFreqs[i])/sampleRateHz)
	}
	return d
}

// SetFlatInput configures whether the incoming PCM is flat discriminator audio (true = apply
// internal 750 us de-emphasis to flatten FM transmitter pre-emphasis before DTMF twist checks).
func (d *DTMFDetector) SetFlatInput(flat bool) {
	if d != nil {
		d.applyDeemp = flat
	}
}

// Reset clears digit confirmation, latch, and sliding-window state (call on squelch close).
func (d *DTMFDetector) Reset() {
	if d == nil {
		return
	}
	d.cand = 0
	d.candHits = 0
	d.candMiss = 0
	d.latched = 0
	d.gapHits = 0
	d.havePrev = false
	d.deempPrev = 0
}

// ProcessFrame analyzes one 20 ms (160-sample @ 8 kHz) PCM16 frame using two 10 ms overlapped
// Hann-windowed hops so fast 40-50 ms HT DTMF bursts and repeated digits (e.g. "*55") decode reliably.
func (d *DTMFDetector) ProcessFrame(pcm []int16) (newDigit byte, toneActive bool) {
	if d == nil || len(pcm) < dtmfWinLen {
		return 0, false
	}

	// Convert & optionally de-emphasize the 160 incoming samples (normalized to [-1, +1]).
	var cur [dtmfWinLen]float64
	if d.applyDeemp {
		y := d.deempPrev
		a := d.deempAlpha
		for i := 0; i < dtmfWinLen; i++ {
			x := float64(pcm[i]) / 32768.0
			y += a * (x - y)
			// Boost by ~3.5x to restore ~1 kHz unity gain after 212 Hz pole
			cur[i] = y * 3.5
		}
		d.deempPrev = y
	} else {
		for i := 0; i < dtmfWinLen; i++ {
			cur[i] = float64(pcm[i]) / 32768.0
		}
	}

	// Hop 1: [prevHalf (80) | cur[0:80]] (if we have previous half-frame)
	if d.havePrev {
		copy(d.winBuf[:dtmfHopLen], d.prevHalf[:])
		copy(d.winBuf[dtmfHopLen:], cur[:dtmfHopLen])
		if dig, act := d.stepHop(); dig != 0 || act {
			if dig != 0 {
				newDigit = dig
			}
			if act {
				toneActive = true
			}
		}
	}

	// Hop 2: [cur[0:160]]
	copy(d.winBuf[:], cur[:])
	if dig, act := d.stepHop(); dig != 0 || act {
		if dig != 0 && newDigit == 0 {
			newDigit = dig
		}
		if act {
			toneActive = true
		}
	}

	copy(d.prevHalf[:], cur[dtmfHopLen:])
	d.havePrev = true
	return newDigit, toneActive
}

func (d *DTMFDetector) stepHop() (newDigit byte, toneActive bool) {
	raw := d.detectWindow()
	if raw == 0 {
		if d.cand != 0 {
			// Tolerate a single 10 ms FM noise-spike dropout during weak-signal digit confirmation.
			d.candMiss++
			if d.candMiss >= 2 {
				d.cand = 0
				d.candHits = 0
				d.candMiss = 0
			}
		}
		if d.latched != 0 {
			d.gapHits++
			// 2 silent 10 ms hops (20 ms) clears latch so 40-50 ms inter-digit gaps in "*55" never merge.
			if d.gapHits >= 2 {
				d.latched = 0
				d.gapHits = 0
			}
		}
		return 0, false
	}

	d.gapHits = 0
	if raw == d.latched {
		return 0, true
	}
	if raw == d.cand {
		d.candHits++
		d.candMiss = 0
	} else {
		d.cand = raw
		d.candHits = 1
		d.candMiss = 0
	}
	// 3 matching 10 ms hops (~30-40 ms continuous tone) confirms a valid DTMF digit.
	if d.candHits >= 3 {
		d.latched = raw
		d.cand = 0
		d.candHits = 0
		d.candMiss = 0
		return raw, true
	}
	return 0, true
}

func (d *DTMFDetector) detectWindow() byte {
	// Remove DC offset and apply Hann window (-32 dB sidelobes -> crisp 697/770/852/941 Hz separation).
	var mean float64
	for i := 0; i < dtmfWinLen; i++ {
		mean += d.winBuf[i]
	}
	mean /= float64(dtmfWinLen)

	var winEnergy float64
	var rS1, rS2 [4]float64
	var cS1, cS2 [4]float64
	var rH1, rH2 [4]float64
	var cH1, cH2 [4]float64

	for i := 0; i < dtmfWinLen; i++ {
		x := (d.winBuf[i] - mean) * dtmfHann[i]
		winEnergy += x * x
		for k := 0; k < 4; k++ {
			s0 := x + d.rowCoef[k]*rS1[k] - rS2[k]
			rS2[k], rS1[k] = rS1[k], s0

			s0 = x + d.colCoef[k]*cS1[k] - cS2[k]
			cS2[k], cS1[k] = cS1[k], s0

			s0 = x + d.rowH2[k]*rH1[k] - rH2[k]
			rH2[k], rH1[k] = rH1[k], s0

			s0 = x + d.colH2[k]*cH1[k] - cH2[k]
			cH2[k], cH1[k] = cH1[k], s0
		}
	}

	// Windowed average signal power; reject quiet idle noise (< -50 dBFS).
	avgPow := winEnergy / dtmfHannPow
	if avgPow < 1.0e-5 {
		return 0
	}

	// For a Hann-windowed sinusoid A*cos(wt), |X(w)| = A * sum(w[i]) / 2,
	// so mean square sine power A^2/2 = 2 * |X(w)|^2 / (sum(w[i])^2).
	scale := 2.0 / (dtmfHannSum * dtmfHannSum)

	var rowPow, colPow [4]float64
	bestR, secondR := 0, -1
	bestC, secondC := 0, -1

	for k := 0; k < 4; k++ {
		rp := (rS1[k]*rS1[k] + rS2[k]*rS2[k] - d.rowCoef[k]*rS1[k]*rS2[k]) * scale
		cp := (cS1[k]*cS1[k] + cS2[k]*cS2[k] - d.colCoef[k]*cS1[k]*cS2[k]) * scale
		rowPow[k] = rp
		colPow[k] = cp
		if k > 0 {
			if rp > rowPow[bestR] {
				secondR = bestR
				bestR = k
			} else if secondR < 0 || rp > rowPow[secondR] {
				secondR = k
			}
			if cp > colPow[bestC] {
				secondC = bestC
				bestC = k
			} else if secondC < 0 || cp > colPow[secondC] {
				secondC = k
			}
		}
	}

	rMax := rowPow[bestR]
	cMax := colPow[bestC]
	if rMax <= 0 || cMax <= 0 {
		return 0
	}

	// 1. Dominant row & col tones must exceed all other tones in their group by >= +5.4 dB (3.5x).
	if secondR >= 0 && rMax < 3.5*rowPow[secondR] {
		return 0
	}
	if secondC >= 0 && cMax < 3.5*colPow[secondC] {
		return 0
	}

	// 2. Twist ratio check (+/- 12 dB accommodates HT twist + residual pre-emphasis/de-emphasis tilt).
	twist := rMax / cMax
	if twist > 16.0 || twist < 0.0625 {
		return 0
	}

	// 3. Combined DTMF pair must account for >= 24% of total windowed frame power.
	// Tolerates noisy weak FM stations (broadband hiss across 300-3400 Hz) while per-group
	// dominance (+6.5 dB) and 2nd-harmonic rejection maintain strong voice talk-off immunity.
	if (rMax + cMax) < 0.24*avgPow {
		return 0
	}

	// 4. 2nd-harmonic rejection (voice talk-off immunity).
	rHarm := (rH1[bestR]*rH1[bestR] + rH2[bestR]*rH2[bestR] - d.rowH2[bestR]*rH1[bestR]*rH2[bestR]) * scale
	cHarm := (cH1[bestC]*cH1[bestC] + cH2[bestC]*cH2[bestC] - d.colH2[bestC]*cH1[bestC]*cH2[bestC]) * scale
	if rHarm > 0.35*rMax || cHarm > 0.35*cMax {
		return 0
	}

	return dtmfKeyMap[bestR][bestC]
}
