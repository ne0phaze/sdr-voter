package dsp

// ITU-T G.711 mu-law encoding constants (standard Asterisk / chan_voter format).
const (
	mulawBias = 0x84
	mulawClip = 32635
)

// LinearToMulaw encodes a single 16-bit signed linear PCM sample into an 8-bit G.711 mu-law byte.
func LinearToMulaw(sample int16) byte {
	sign := byte(0)
	pcm := int(sample)
	if pcm < 0 {
		sign = 0x80
		pcm = -pcm
	}
	if pcm > mulawClip {
		pcm = mulawClip
	}
	pcm += mulawBias

	exponent := byte(7)
	for expMask := 0x4000; (pcm&expMask) == 0 && exponent > 0; expMask >>= 1 {
		exponent--
	}
	mantissa := byte((pcm >> (exponent + 3)) & 0x0F)
	return ^(sign | (exponent << 4) | mantissa)
}

// MulawToLinear decodes an 8-bit G.711 mu-law byte back into a 16-bit signed linear PCM sample.
func MulawToLinear(u byte) int16 {
	u = ^u
	sign := u & 0x80
	exponent := (u >> 4) & 0x07
	mantissa := u & 0x0F
	t := ((int(mantissa) << 3) + mulawBias) << exponent
	t -= mulawBias
	if sign != 0 {
		return int16(-t)
	}
	return int16(t)
}

// EncodeMulaw encodes pcm into dst (len(dst) must be >= len(pcm)).
func EncodeMulaw(pcm []int16, dst []byte) {
	for i, s := range pcm {
		dst[i] = LinearToMulaw(s)
	}
}
