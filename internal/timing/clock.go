package timing

import (
	"sync/atomic"
	"time"
)

// Timestamp represents a VOTER protocol header timestamp/sequence pair.
// In General-Purpose mode (0x0020), Secs is whole-second GMT wall time and
// FracOrSeq is a monotonically increasing audio packet sequence counter.
// In future GPS/NTP disciplined modes, FracOrSeq carries nanoseconds.
type Timestamp struct {
	Secs      uint32
	FracOrSeq uint32
	Synced    bool
	Mode      string
}

// Provider abstracts timing discipline so Phase 1 general-purpose timing can
// be swapped for GPS+1PPS (/dev/pps0 + serial NMEA/UBX/TSIP) or NTP.
type Provider interface {
	// TickFrame advances the 20 ms frame clock once per DSP frame regardless of
	// whether audio is transmitted (required by VOTER Protocol v1.0 General-Purpose mode).
	TickFrame() Timestamp
	// NextFrameTimestamp advances and returns a frame timestamp for standalone callers.
	NextFrameTimestamp() Timestamp
	// Reset resets the General-Purpose sequence counter to 0 upon session (re-)authentication.
	Reset()
	Mode() string
}

// GPSProvider is optionally implemented by GPS-disciplined timing providers so chan_voter
// can enforce strict RTCM lock gating and populate live Payload Type 2 site coordinates.
type GPSProvider interface {
	Provider
	IsVotingAllowed() bool
	Coordinates() (lat, lon, elev string, ok bool)
}

// GeneralPurposeClock implements chan_voter non-GPS General-Purpose mode (bit 0x0020).
type GeneralPurposeClock struct {
	seq atomic.Uint32
}

func NewGeneralPurposeClock() *GeneralPurposeClock {
	return &GeneralPurposeClock{}
}

func (c *GeneralPurposeClock) Mode() string {
	return "general_purpose"
}

func (c *GeneralPurposeClock) Reset() {
	c.seq.Store(0)
}

func (c *GeneralPurposeClock) TickFrame() Timestamp {
	return c.NextFrameTimestamp()
}

func (c *GeneralPurposeClock) NextFrameTimestamp() Timestamp {
	now := time.Now().UTC()
	seq := c.seq.Add(1)
	return Timestamp{
		Secs:      uint32(now.Unix()),
		FracOrSeq: seq,
		Synced:    false,
		Mode:      c.Mode(),
	}
}
