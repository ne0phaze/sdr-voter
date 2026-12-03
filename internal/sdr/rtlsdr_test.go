package sdr

import "testing"

func TestRTLSDRBlockSizeLowLatency(t *testing.T) {
	cases := []struct {
		rate int
		want int
	}{
		{240000, 16384},  // 34.1 ms
		{288000, 16384},  // 28.4 ms
		{960000, 32768},  // 17.1 ms
		{1056000, 32768}, // 15.5 ms
		{1920000, 65536}, // 17.1 ms
	}
	for _, tc := range cases {
		got := rtlSDRBlockSize(tc.rate)
		if got != tc.want {
			t.Fatalf("rtlSDRBlockSize(%d) = %d, want %d", tc.rate, got, tc.want)
		}
		if got%16384 != 0 {
			t.Fatalf("rtlSDRBlockSize(%d) = %d is not a multiple of 16384", tc.rate, got)
		}
	}
}
