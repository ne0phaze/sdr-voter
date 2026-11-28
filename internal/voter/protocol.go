package voter

import "github.com/ne0phaze/sdr-voter/internal/timing"

// AllStarLink chan_voter protocol constants (used in Milestone 3).
const (
	DefaultASL3Port = 1667
	DefaultASL2Port = 667

	HeaderSize       = 24
	MulawFrameBytes  = 160 // 20 ms @ 8 kHz G.711 u-law
	PayloadAuthFlags = uint16(0)
	PayloadMulawRSSI = uint16(1)
	PayloadGPSInfo   = uint16(2)
	PayloadADPCM     = uint16(3)

	FlagFlatAudio       uint8 = 1 << 0 // 0x01
	FlagSendAudioAlways uint8 = 1 << 1 // 0x02
	FlagNoSubAudibleHPF uint8 = 1 << 2 // 0x04
	FlagMasterTiming    uint8 = 1 << 3 // 0x08
	FlagADPCM           uint8 = 1 << 4 // 0x10
	FlagGeneralPurpose  uint8 = 1 << 5 // 0x20 (32)
)

// Frame represents a single 20 ms demodulated frame ready for chan_voter transmission.
type Frame struct {
	Timestamp timing.Timestamp
	RSSI      uint8
	Mulaw     [MulawFrameBytes]byte
}

// Client defines the Milestone 3 interface for streaming RX frames to AllStarLink chan_voter.
type Client interface {
	SendAudioFrame(frame Frame) error
	Close() error
}
