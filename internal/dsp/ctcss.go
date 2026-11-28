package dsp

import "math"

// StandardCTCSSTones lists the 50 standard EIA/TIA + extended amateur radio CTCSS tones (Hz).
var StandardCTCSSTones = []float64{
	67.0, 69.3, 71.9, 74.4, 77.0, 79.7, 82.5, 85.4, 88.5, 91.5,
	94.8, 97.4, 100.0, 103.5, 107.2, 110.9, 114.8, 118.8, 123.0, 127.3,
	131.8, 136.5, 141.3, 146.2, 151.4, 156.7, 159.8, 162.2, 165.5, 167.9,
	171.3, 173.8, 177.3, 179.9, 183.5, 186.2, 189.9, 192.8, 196.6, 199.5,
	203.5, 206.5, 210.7, 218.1, 225.7, 229.1, 233.6, 241.8, 250.3, 254.1,
}

// CTCSSResult reports the latest sub-audible tone detection state.
type CTCSSResult struct {
	DetectedHz float64
	SNRDB      float64
	Valid      bool
	Matched    bool
}

// CTCSSDetector downsamples 8 kHz pre-HPF discriminator audio to 1 kHz and runs
// a Hann-windowed Goertzel bank across all 50 standard CTCSS tones.
type CTCSSDetector struct {
	lpf1, lpf2  Biquad
	decimCount  int
	expectedHz  float64
	toleranceHz float64
	minSNRDB    float64

	windowSize int
	hopSize    int
	ring       []float64
	ringPos    int
	filled     int
	sinceEval  int
	hann       []float64
	coeffs     []float64

	last CTCSSResult
}

func NewCTCSSDetector(expectedHz, toleranceHz, minSNRDB float64) *CTCSSDetector {
	const (
		inputRate  = 8000.0
		decimRate  = 1000.0
		windowSize = 250 // 250 ms -> 4 Hz resolution at 1 kHz sample rate
		hopSize    = 80  // evaluate every 80 ms for responsive key-up decode
	)
	if toleranceHz <= 0 {
		toleranceHz = 1.5
	}
	if minSNRDB <= 0 {
		minSNRDB = 6.0
	}

	hann := make([]float64, windowSize)
	for i := 0; i < windowSize; i++ {
		hann[i] = 0.5 * (1.0 - math.Cos(2.0*math.Pi*float64(i)/float64(windowSize-1)))
	}

	coeffs := make([]float64, len(StandardCTCSSTones))
	for i, f := range StandardCTCSSTones {
		coeffs[i] = 2.0 * math.Cos(2.0*math.Pi*f/decimRate)
	}

	return &CTCSSDetector{
		lpf1:        NewLowPassBiquad(275.0, inputRate, 0.7071),
		lpf2:        NewLowPassBiquad(275.0, inputRate, 0.7071),
		expectedHz:  expectedHz,
		toleranceHz: toleranceHz,
		minSNRDB:    minSNRDB,
		windowSize:  windowSize,
		hopSize:     hopSize,
		ring:        make([]float64, windowSize),
		hann:        hann,
		coeffs:      coeffs,
	}
}

// Process feeds a slice of 8 kHz pre-HPF discriminator audio samples and returns the latest result.
func (d *CTCSSDetector) Process(samples8k []float32) CTCSSResult {
	for _, s := range samples8k {
		y := d.lpf2.Process(d.lpf1.Process(float64(s)))
		d.decimCount++
		if d.decimCount == 8 {
			d.decimCount = 0
			d.ring[d.ringPos] = y
			d.ringPos = (d.ringPos + 1) % d.windowSize
			if d.filled < d.windowSize {
				d.filled++
			}
			d.sinceEval++
			if d.filled == d.windowSize && d.sinceEval >= d.hopSize {
				d.sinceEval = 0
				d.evaluate()
			}
		}
	}
	return d.last
}

func (d *CTCSSDetector) Reset() {
	d.filled = 0
	d.sinceEval = 0
	d.ringPos = 0
	d.last = CTCSSResult{}
}

func (d *CTCSSDetector) evaluate() {
	// Extract ordered, DC-removed, Hann-windowed 250-sample block.
	var mean float64
	for i := 0; i < d.windowSize; i++ {
		mean += d.ring[i]
	}
	mean /= float64(d.windowSize)

	var block [250]float64
	var totalEnergy float64
	idx := d.ringPos
	for i := 0; i < d.windowSize; i++ {
		v := (d.ring[idx] - mean) * d.hann[i]
		block[i] = v
		totalEnergy += v * v
		idx++
		if idx == d.windowSize {
			idx = 0
		}
	}

	// Reject near-silent blocks.
	if totalEnergy < 1e-6 {
		d.last = CTCSSResult{}
		return
	}

	bestIdx := -1
	bestPower := 0.0
	var powers [50]float64

	for t, coeff := range d.coeffs {
		var s1, s2 float64
		for i := 0; i < d.windowSize; i++ {
			s0 := block[i] + coeff*s1 - s2
			s2 = s1
			s1 = s0
		}
		p := s1*s1 + s2*s2 - coeff*s1*s2
		if p < 0 {
			p = 0
		}
		powers[t] = p
		if p > bestPower {
			bestPower = p
			bestIdx = t
		}
	}

	if bestIdx < 0 || bestPower <= 0 {
		d.last = CTCSSResult{}
		return
	}

	// Compute average background power across non-adjacent tones (skip +/-2 bins around peak
	// so main lobe of the Hann window doesn't inflate the noise floor estimate).
	var bgSum float64
	var bgCount int
	for t := range powers {
		if t >= bestIdx-2 && t <= bestIdx+2 {
			continue
		}
		bgSum += powers[t]
		bgCount++
	}
	bgAvg := bgSum / float64(bgCount)
	if bgAvg < 1e-12 {
		bgAvg = 1e-12
	}
	snrDB := 10.0 * math.Log10(bestPower/bgAvg)

	// Also require tone to represent a meaningful fraction of total sub-audible energy
	// (Goertzel power normalization: for a sine with Hann window, peak P ~ (N/2 * 0.5 * A)^2,
	// totalEnergy ~ N * 3/8 * (A^2/2) -> P / (totalEnergy * N) ~ 0.33 for a pure tone).
	normRatio := bestPower / (totalEnergy * float64(d.windowSize))

	valid := snrDB >= d.minSNRDB && normRatio >= 0.04
	detected := 0.0
	if valid {
		detected = StandardCTCSSTones[bestIdx]
	}

	matched := false
	if valid {
		if d.expectedHz <= 0 {
			matched = true
		} else if math.Abs(detected-d.expectedHz) <= d.toleranceHz {
			matched = true
		}
	}

	d.last = CTCSSResult{
		DetectedHz: detected,
		SNRDB:      snrDB,
		Valid:      valid,
		Matched:    matched,
	}
}
