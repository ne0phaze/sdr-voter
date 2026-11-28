package dsp

import "math"

const SpectrumBins = 128

// SpectrumAnalyzer computes a zero-allocation 128-point Hann-windowed complex FFT
// on the 48 kHz baseband IQ stream (covering -24 kHz to +24 kHz around channel center),
// outputting quantized dBFS levels (-110..0 dBFS) ordered from -Fs/2 to +Fs/2.
type SpectrumAnalyzer struct {
	win  [SpectrumBins]float64
	re   [SpectrumBins]float64
	im   [SpectrumBins]float64
	cosT [SpectrumBins / 2]float64
	sinT [SpectrumBins / 2]float64
	out  [SpectrumBins]int
}

func NewSpectrumAnalyzer() *SpectrumAnalyzer {
	s := &SpectrumAnalyzer{}
	for i := 0; i < SpectrumBins; i++ {
		s.win[i] = 0.5 * (1.0 - math.Cos(2.0*math.Pi*float64(i)/float64(SpectrumBins-1)))
	}
	for i := 0; i < SpectrumBins/2; i++ {
		ang := -2.0 * math.Pi * float64(i) / float64(SpectrumBins)
		s.cosT[i] = math.Cos(ang)
		s.sinT[i] = math.Sin(ang)
	}
	return s
}

// Compute runs an FFT-shifted power spectrum over the first 128 complex IQ samples
// and returns a fresh slice copy of 128 integer dBFS bins ([-110, 0]).
func (s *SpectrumAnalyzer) Compute(iq []complex64) []int {
	if len(iq) < SpectrumBins {
		return nil
	}
	// Bit-reversal copy with Hann windowing.
	const bits = 7 // log2(128)
	for i := 0; i < SpectrumBins; i++ {
		rev := bitReverse7(i)
		w := s.win[i]
		s.re[rev] = float64(real(iq[i])) * w
		s.im[rev] = float64(imag(iq[i])) * w
	}

	// Iterative Cooley-Tukey radix-2 FFT.
	for size := 2; size <= SpectrumBins; size <<= 1 {
		half := size >> 1
		step := SpectrumBins / size
		for start := 0; start < SpectrumBins; start += size {
			for k := 0; k < half; k++ {
				tw := k * step
				wr := s.cosT[tw]
				wi := s.sinT[tw]
				i0 := start + k
				i1 := i0 + half
				tr := wr*s.re[i1] - wi*s.im[i1]
				ti := wr*s.im[i1] + wi*s.re[i1]
				s.re[i1] = s.re[i0] - tr
				s.im[i1] = s.im[i0] - ti
				s.re[i0] += tr
				s.im[i0] += ti
			}
		}
	}

	// Normalize for coherent Hann gain (~0.5 * N) and FFT-shift so DC sits at bin 64.
	const normSq = (0.5 * SpectrumBins) * (0.5 * SpectrumBins)
	const halfN = SpectrumBins / 2
	res := make([]int, SpectrumBins)
	for i := 0; i < SpectrumBins; i++ {
		src := (i + halfN) & (SpectrumBins - 1)
		pwr := (s.re[src]*s.re[src] + s.im[src]*s.im[src]) / normSq
		db := 10.0 * math.Log10(pwr+1e-11)
		v := int(math.Round(db))
		if v < -110 {
			v = -110
		} else if v > 0 {
			v = 0
		}
		res[i] = v
	}
	return res
}

func bitReverse7(x int) int {
	var r int
	for i := 0; i < 7; i++ {
		r = (r << 1) | (x & 1)
		x >>= 1
	}
	return r
}
