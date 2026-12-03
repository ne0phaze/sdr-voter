package dsp

// ITU-T G.711 mu-law encoding constants (standard Asterisk / chan_voter format).
const (
	mulawBias = 0x84
	mulawClip = 32635
)

// mulawExpLUT maps (biasedPCM >> 7) & 0xFF to the G.711 3-bit exponent in O(1) without branching.
var mulawExpLUT [256]byte

func init() {
	for i := 0; i < 256; i++ {
		var exp byte
		switch {
		case i >= 128:
			exp = 7
		case i >= 64:
			exp = 6
		case i >= 32:
			exp = 5
		case i >= 16:
			exp = 4
		case i >= 8:
			exp = 3
		case i >= 4:
			exp = 2
		case i >= 2:
			exp = 1
		default:
			exp = 0
		}
		mulawExpLUT[i] = exp
	}
}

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

	exponent := mulawExpLUT[(pcm>>7)&0xFF]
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
