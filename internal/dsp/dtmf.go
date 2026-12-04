package dsp

import (
	"math"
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
)

// DTMFDetector implements an ITU-T Q.23/Q.24 Goertzel 8-tone DTMF decoder on 8 kHz PCM
// frames with twist limits, 2nd-harmonic voice talk-off rejection, and 40 ms hysteresis.
// Zero allocations per frame.
type DTMFDetector struct {
	rowCoef  [4]float64
	colCoef  [4]float64
	rowH2    [4]float64
	colH2    [4]float64
	cand     byte
	candHits int
	latched  byte
	gapHits  int
}

// NewDTMFDetector initializes Goertzel coefficients for 8 kHz narrowband voice audio.
func NewDTMFDetector(sampleRateHz float64) *DTMFDetector {
	if sampleRateHz <= 0 {
		sampleRateHz = float64(AudioRateHz)
	}
	d := &DTMFDetector{}
	for i := 0; i < 4; i++ {
		d.rowCoef[i] = 2.0 * math.Cos(2.0*math.Pi*dtmfRowFreqs[i]/sampleRateHz)
		d.colCoef[i] = 2.0 * math.Cos(2.0*math.Pi*dtmfColFreqs[i]/sampleRateHz)
		d.rowH2[i] = 2.0 * math.Cos(2.0*math.Pi*(2.0*dtmfRowFreqs[i])/sampleRateHz)
		d.colH2[i] = 2.0 * math.Cos(2.0*math.Pi*(2.0*dtmfColFreqs[i])/sampleRateHz)
	}
	return d
}

// Reset clears digit confirmation and latch state (call on squelch close).
func (d *DTMFDetector) Reset() {
	if d == nil {
		return
	}
	d.cand = 0
	d.candHits = 0
	d.latched = 0
	d.gapHits = 0
}

// ProcessFrame analyzes one 20 ms (160-sample @ 8 kHz) PCM16 frame.
// Returns:
//   - newDigit: non-zero ASCII DTMF symbol ('0'-'9','A'-'D','*','#') on the rising edge of a confirmed digit
//   - toneActive: true whenever a valid DTMF tone pair is present in this frame
func (d *DTMFDetector) ProcessFrame(pcm []int16) (newDigit byte, toneActive bool) {
	if d == nil || len(pcm) < 64 {
		return 0, false
	}

	raw := d.detectRaw(pcm)
	if raw == 0 {
		d.cand = 0
		d.candHits = 0
		if d.latched != 0 {
			d.gapHits++
			if d.gapHits >= 2 { // 40 ms inter-digit gap clears latch so repeated digits like "55" decode cleanly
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
	} else {
		d.cand = raw
		d.candHits = 1
	}
	if d.candHits >= 2 { // 40 ms minimum tone duration confirmed
		d.latched = raw
		d.cand = 0
		d.candHits = 0
		return raw, true
	}
	return 0, true
}

func (d *DTMFDetector) detectRaw(pcm []int16) byte {
	n := float64(len(pcm))
	var totalEnergy float64
	var rS1, rS2 [4]float64
	var cS1, cS2 [4]float64
	var rH1, rH2 [4]float64
	var cH1, cH2 [4]float64

	for _, sv := range pcm {
		x := float64(sv) / 32768.0
		totalEnergy += x * x
		for i := 0; i < 4; i++ {
			s0 := x + d.rowCoef[i]*rS1[i] - rS2[i]
			rS2[i], rS1[i] = rS1[i], s0

			s0 = x + d.colCoef[i]*cS1[i] - cS2[i]
			cS2[i], cS1[i] = cS1[i], s0

			s0 = x + d.rowH2[i]*rH1[i] - rH2[i]
			rH2[i], rH1[i] = rH1[i], s0

			s0 = x + d.colH2[i]*cH1[i] - cH2[i]
			cH2[i], cH1[i] = cH1[i], s0
		}
	}

	// Minimum average power threshold (~ -36 dBFS) to reject idle noise.
	avgPow := totalEnergy / n
	if avgPow < 2.5e-4 {
		return 0
	}

	// Compute normalized tone powers (Parseval: 2 * |X(k)|^2 / N^2 gives sine power = A^2/2).
	var rowPow, colPow [4]float64
	bestR, secondR := 0, -1
	bestC, secondC := 0, -1
	scale := 2.0 / (n * n)

	for i := 0; i < 4; i++ {
		rp := (rS1[i]*rS1[i] + rS2[i]*rS2[i] - d.rowCoef[i]*rS1[i]*rS2[i]) * scale
		cp := (cS1[i]*cS1[i] + cS2[i]*cS2[i] - d.colCoef[i]*cS1[i]*cS2[i]) * scale
		rowPow[i] = rp
		colPow[i] = cp
		if i > 0 {
			if rp > rowPow[bestR] {
				secondR = bestR
				bestR = i
			} else if secondR < 0 || rp > rowPow[secondR] {
				secondR = i
			}
			if cp > colPow[bestC] {
				secondC = bestC
				bestC = i
			} else if secondC < 0 || cp > colPow[secondC] {
				secondC = i
			}
		}
	}

	rMax := rowPow[bestR]
	cMax := colPow[bestC]
	if rMax <= 0 || cMax <= 0 {
		return 0
	}

	// 1. Both tones must clearly dominate the other frequencies in their group (>= +6 dB).
	if secondR >= 0 && rMax < 4.0*rowPow[secondR] {
		return 0
	}
	if secondC >= 0 && cMax < 4.0*colPow[secondC] {
		return 0
	}

	// 2. Twist ratio check (row vs col within +/- 9 dB to tolerate FM pre-emphasis/de-emphasis tilt).
	twist := rMax / cMax
	if twist > 8.0 || twist < 0.125 {
		return 0
	}

	// 3. Combined DTMF pair must represent >= 50% of total frame power (rejects broadband speech/noise).
	if (rMax + cMax) < 0.50*avgPow {
		return 0
	}

	// 4. 2nd-harmonic rejection (prevents human voice formants from false-triggering DTMF).
	rHarm := (rH1[bestR]*rH1[bestR] + rH2[bestR]*rH2[bestR] - d.rowH2[bestR]*rH1[bestR]*rH2[bestR]) * scale
	cHarm := (cH1[bestC]*cH1[bestC] + cH2[bestC]*cH2[bestC] - d.colH2[bestC]*cH1[bestC]*cH2[bestC]) * scale
	if rHarm > 0.30*rMax || cHarm > 0.30*cMax {
		return 0
	}

	return dtmfKeyMap[bestR][bestC]
}
