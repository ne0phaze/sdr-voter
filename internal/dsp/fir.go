package dsp

import "math"

// DesignLowPassFIR builds a Hamming-windowed sinc low-pass FIR kernel with unity DC gain.
func DesignLowPassFIR(numTaps int, cutoffHz, sampleRateHz float64) []float32 {
	if numTaps < 3 {
		numTaps = 3
	}
	if numTaps%2 == 0 {
		numTaps++
	}
	fc := cutoffHz / sampleRateHz
	if fc >= 0.49 {
		fc = 0.49
	}
	if fc <= 0.0005 {
		fc = 0.0005
	}

	taps := make([]float64, numTaps)
	m := float64(numTaps - 1)
	half := m / 2.0
	var sum float64
	for i := 0; i < numTaps; i++ {
		n := float64(i) - half
		var sinc float64
		if math.Abs(n) < 1e-12 {
			sinc = 2.0 * fc
		} else {
			sinc = math.Sin(2.0*math.Pi*fc*n) / (math.Pi * n)
		}
		// Hamming window for ~53 dB stopband rejection with narrow transition band.
		win := 0.54 - 0.46*math.Cos(2.0*math.Pi*float64(i)/m)
		taps[i] = sinc * win
		sum += taps[i]
	}

	out := make([]float32, numTaps)
	inv := 1.0 / sum
	for i := 0; i < numTaps; i++ {
		out[i] = float32(taps[i] * inv)
	}
	return out
}

// ComplexDecimator applies a real-valued symmetric low-pass FIR and decimates complex64 IQ by factor D.
// For high decimation factors (e.g. 960 kSPS -> 48 kHz = 20x, or 1920 kSPS -> 48 kHz = 40x),
// it automatically cascades two efficient FIR stages to preserve sharp channel selectivity at low CPU cost.
type ComplexDecimator struct {
	stage1   *ComplexDecimator
	stageBuf []complex64

	taps   []float32
	factor int
	delay  []complex64
	pos    int
}

func newSingleStageComplexDecimator(factor int, cutoffHz, sampleRateHz float64) *ComplexDecimator {
	if factor < 1 {
		factor = 1
	}
	numTaps := factor*6 + 1
	if numTaps < 31 {
		numTaps = 31
	}
	if numTaps > 127 {
		numTaps = 127
	}
	taps := DesignLowPassFIR(numTaps, cutoffHz, sampleRateHz)
	return &ComplexDecimator{
		taps:   taps,
		factor: factor,
		delay:  make([]complex64, len(taps)),
	}
}

func NewComplexDecimator(factor int, cutoffHz, sampleRateHz float64) *ComplexDecimator {
	if factor < 1 {
		factor = 1
	}
	if factor >= 10 {
		// Prefer second-stage factor 5 (240 kHz -> 48 kHz) when divisible, else 4/6/8/3/2.
		for _, d2 := range []int{5, 4, 6, 8, 3, 2} {
			if factor%d2 == 0 && factor/d2 >= 2 {
				d1 := factor / d2
				interRate := sampleRateHz / float64(d1)
				stage1 := newSingleStageComplexDecimator(d1, interRate*0.38, sampleRateHz)
				stage2 := newSingleStageComplexDecimator(d2, cutoffHz, interRate)
				stage2.stage1 = stage1
				return stage2
			}
		}
	}
	return newSingleStageComplexDecimator(factor, cutoffHz, sampleRateHz)
}

// Process decimates in (length must be a multiple of factor) into dst and returns samples written.
func (d *ComplexDecimator) Process(in []complex64, dst []complex64) int {
	if d.stage1 != nil {
		interLen := len(in) / d.stage1.factor
		if len(d.stageBuf) < interLen {
			d.stageBuf = make([]complex64, interLen)
		}
		nInter := d.stage1.Process(in, d.stageBuf[:interLen])
		return d.processSingle(d.stageBuf[:nInter], dst)
	}
	return d.processSingle(in, dst)
}

func (d *ComplexDecimator) processSingle(in []complex64, dst []complex64) int {
	nTaps := len(d.taps)
	outIdx := 0
	for i, s := range in {
		d.delay[d.pos] = s
		d.pos++
		if d.pos == nTaps {
			d.pos = 0
		}
		if (i+1)%d.factor == 0 {
			var accRe, accIm float32
			idx := d.pos // oldest sample
			for k := 0; k < nTaps; k++ {
				c := d.delay[idx]
				h := d.taps[k]
				accRe += real(c) * h
				accIm += imag(c) * h
				idx++
				if idx == nTaps {
					idx = 0
				}
			}
			dst[outIdx] = complex(accRe, accIm)
			outIdx++
		}
	}
	return outIdx
}

// RealDecimator applies a low-pass FIR and decimates float32 audio by factor D.
type RealDecimator struct {
	taps   []float32
	factor int
	delay  []float32
	pos    int
}

func NewRealDecimator(factor int, cutoffHz, sampleRateHz float64) *RealDecimator {
	if factor < 1 {
		factor = 1
	}
	numTaps := factor*6 + 1
	if numTaps < 31 {
		numTaps = 31
	}
	taps := DesignLowPassFIR(numTaps, cutoffHz, sampleRateHz)
	return &RealDecimator{
		taps:   taps,
		factor: factor,
		delay:  make([]float32, len(taps)),
	}
}

func (d *RealDecimator) Process(in []float32, dst []float32) int {
	nTaps := len(d.taps)
	outIdx := 0
	for i, s := range in {
		d.delay[d.pos] = s
		d.pos++
		if d.pos == nTaps {
			d.pos = 0
		}
		if (i+1)%d.factor == 0 {
			var acc float32
			idx := d.pos
			for k := 0; k < nTaps; k++ {
				acc += d.delay[idx] * d.taps[k]
				idx++
				if idx == nTaps {
					idx = 0
				}
			}
			dst[outIdx] = acc
			outIdx++
		}
	}
	return outIdx
}

// Biquad implements a Direct Form II Transposed 2nd-order IIR filter.
type Biquad struct {
	b0, b1, b2 float64
	a1, a2     float64
	z1, z2     float64
}

func (b *Biquad) Process(x float64) float64 {
	y := b.b0*x + b.z1
	b.z1 = b.b1*x - b.a1*y + b.z2
	b.z2 = b.b2*x - b.a2*y
	return y
}

// NewLowPassBiquad creates an RBJ 2nd-order low-pass filter.
func NewLowPassBiquad(cutoffHz, sampleRateHz, q float64) Biquad {
	w0 := 2.0 * math.Pi * cutoffHz / sampleRateHz
	cw := math.Cos(w0)
	sw := math.Sin(w0)
	alpha := sw / (2.0 * q)

	b0 := (1.0 - cw) / 2.0
	b1 := 1.0 - cw
	b2 := (1.0 - cw) / 2.0
	a0 := 1.0 + alpha
	a1 := -2.0 * cw
	a2 := 1.0 - alpha

	return Biquad{
		b0: b0 / a0, b1: b1 / a0, b2: b2 / a0,
		a1: a1 / a0, a2: a2 / a0,
	}
}

// NewHighPassBiquad creates an RBJ 2nd-order high-pass filter.
func NewHighPassBiquad(cutoffHz, sampleRateHz, q float64) Biquad {
	w0 := 2.0 * math.Pi * cutoffHz / sampleRateHz
	cw := math.Cos(w0)
	sw := math.Sin(w0)
	alpha := sw / (2.0 * q)

	b0 := (1.0 + cw) / 2.0
	b1 := -(1.0 + cw)
	b2 := (1.0 + cw) / 2.0
	a0 := 1.0 + alpha
	a1 := -2.0 * cw
	a2 := 1.0 - alpha

	return Biquad{
		b0: b0 / a0, b1: b1 / a0, b2: b2 / a0,
		a1: a1 / a0, a2: a2 / a0,
	}
}

// NewBandPassBiquad creates an RBJ constant-0dB-peak 2nd-order bandpass filter.
func NewBandPassBiquad(centerHz, sampleRateHz, q float64) Biquad {
	w0 := 2.0 * math.Pi * centerHz / sampleRateHz
	cw := math.Cos(w0)
	sw := math.Sin(w0)
	alpha := sw / (2.0 * q)

	b0 := alpha
	b1 := 0.0
	b2 := -alpha
	a0 := 1.0 + alpha
	a1 := -2.0 * cw
	a2 := 1.0 - alpha

	return Biquad{
		b0: b0 / a0, b1: b1 / a0, b2: b2 / a0,
		a1: a1 / a0, a2: a2 / a0,
	}
}

// NewNotchBiquad creates an RBJ 2nd-order band-stop (notch) filter for stripping CTCSS hum.
func NewNotchBiquad(centerHz, sampleRateHz, q float64) Biquad {
	w0 := 2.0 * math.Pi * centerHz / sampleRateHz
	cw := math.Cos(w0)
	sw := math.Sin(w0)
	alpha := sw / (2.0 * q)

	b0 := 1.0
	b1 := -2.0 * cw
	b2 := 1.0
	a0 := 1.0 + alpha
	a1 := -2.0 * cw
	a2 := 1.0 - alpha

	return Biquad{
		b0: b0 / a0, b1: b1 / a0, b2: b2 / a0,
		a1: a1 / a0, a2: a2 / a0,
	}
}

// DeemphasisFilter implements a standard 750 us FM de-emphasis single-pole filter
// normalized to unity gain at 1000 Hz.
type DeemphasisFilter struct {
	alpha float64
	gain  float64
	prev  float64
}

func NewDeemphasisFilter(sampleRateHz, tauSec float64) DeemphasisFilter {
	dt := 1.0 / sampleRateHz
	alpha := dt / (tauSec + dt)
	// Magnitude response at 1000 Hz so voice level stays well-scaled.
	w := 2.0 * math.Pi * 1000.0 / sampleRateHz
	re := 1.0 - (1.0-alpha)*math.Cos(w)
	im := (1.0 - alpha) * math.Sin(w)
	magAt1k := alpha / math.Hypot(re, im)
	gain := 1.0
	if magAt1k > 1e-6 {
		gain = 1.0 / magAt1k
	}
	return DeemphasisFilter{
		alpha: alpha,
		gain:  gain,
	}
}

func (f *DeemphasisFilter) Process(x float64) float64 {
	f.prev += f.alpha * (x - f.prev)
	return f.prev * f.gain
}
