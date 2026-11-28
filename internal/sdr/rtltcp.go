package sdr

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"sync"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

// Standard rtl_tcp 5-byte command opcodes.
const (
	rtlTCPCmdSetFreq       byte = 0x01
	rtlTCPCmdSetSampleRate byte = 0x02
	rtlTCPCmdSetGainMode   byte = 0x03
	rtlTCPCmdSetGain       byte = 0x04
	rtlTCPCmdSetFreqCorr   byte = 0x05
	rtlTCPCmdSetAGCMode    byte = 0x08
)

// RTLTCPInfo describes the 12-byte dongle header returned by rtl_tcp on connect.
type RTLTCPInfo struct {
	Magic     string
	TunerType uint32
	GainCount uint32
}

// RTLTCPSource streams raw cu8 IQ from a remote rtl_tcp server over LAN/VPN.
type RTLTCPSource struct {
	addr       string
	sampleRate int
	offsetHz   int
	conn       net.Conn
	writeMu    sync.Mutex
	info       RTLTCPInfo
	rawBuf     []byte
}

func NewRTLTCPSource(ctx context.Context, cfg config.SDRConfig) (*RTLTCPSource, error) {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", cfg.RTLTCPAddr)
	if err != nil {
		return nil, fmt.Errorf("connect rtl_tcp %q: %w", cfg.RTLTCPAddr, err)
	}

	// Read 12-byte dongle info header ("RTL0" + tuner_type + gain_count).
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var hdr [12]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		conn.Close()
		return nil, fmt.Errorf("read rtl_tcp header from %q: %w", cfg.RTLTCPAddr, err)
	}
	_ = conn.SetReadDeadline(time.Time{})

	magic := string(hdr[0:4])
	if magic != "RTL0" {
		conn.Close()
		return nil, fmt.Errorf("invalid rtl_tcp magic %q (expected RTL0)", magic)
	}

	src := &RTLTCPSource{
		addr:       cfg.RTLTCPAddr,
		sampleRate: cfg.SampleRateHz,
		offsetHz:   EffectiveOffsetHz(cfg.OffsetHz, cfg.SampleRateHz),
		conn:       conn,
		info: RTLTCPInfo{
			Magic:     magic,
			TunerType: binary.BigEndian.Uint32(hdr[4:8]),
			GainCount: binary.BigEndian.Uint32(hdr[8:12]),
		},
	}

	if err := src.configure(cfg); err != nil {
		conn.Close()
		return nil, err
	}
	return src, nil
}

func (s *RTLTCPSource) configure(cfg config.SDRConfig) error {
	if err := s.sendCmd(rtlTCPCmdSetSampleRate, uint32(cfg.SampleRateHz)); err != nil {
		return err
	}
	// Tune hardware to (FrequencyHz - offsetHz) so the desired channel sits at +offsetHz
	// in baseband, well clear of 0 Hz DC/LO spurs and ADC-clipping harmonic foldback.
	tunedFreq := cfg.FrequencyHz - int64(s.offsetHz)
	if tunedFreq < 100000 {
		tunedFreq = cfg.FrequencyHz
		s.offsetHz = 0
	}
	if err := s.sendCmd(rtlTCPCmdSetFreq, uint32(tunedFreq)); err != nil {
		return err
	}
	if cfg.PPM != 0 {
		if err := s.sendCmd(rtlTCPCmdSetFreqCorr, uint32(int32(cfg.PPM))); err != nil {
			return err
		}
	}
	if cfg.GainMode == "hw_agc" || cfg.GainDB < 0 {
		return s.SetHardwareAGC(true)
	}
	return s.SetGainDB(cfg.GainDB)
}

// SetHardwareAGC switches the RTL-SDR tuner/RTL2832 between automatic and manual gain mode.
func (s *RTLTCPSource) SetHardwareAGC(enabled bool) error {
	if enabled {
		if err := s.sendCmd(rtlTCPCmdSetGainMode, 0); err != nil {
			return err
		}
		return s.sendCmd(rtlTCPCmdSetAGCMode, 1)
	}
	if err := s.sendCmd(rtlTCPCmdSetAGCMode, 0); err != nil {
		return err
	}
	return s.sendCmd(rtlTCPCmdSetGainMode, 1)
}

// SetGainDB sets manual hardware tuner gain (in dB, rounded to tenths of a dB) live without restarting the stream.
func (s *RTLTCPSource) SetGainDB(gainDB float64) error {
	if gainDB < 0 {
		gainDB = 0
	}
	if err := s.sendCmd(rtlTCPCmdSetAGCMode, 0); err != nil {
		return err
	}
	if err := s.sendCmd(rtlTCPCmdSetGainMode, 1); err != nil {
		return err
	}
	tenthsDB := int32(math.Round(gainDB * 10.0))
	return s.sendCmd(rtlTCPCmdSetGain, uint32(tenthsDB))
}

func (s *RTLTCPSource) SupportsLiveGain() bool { return true }

func (s *RTLTCPSource) sendCmd(op byte, param uint32) error {
	var pkt [5]byte
	pkt[0] = op
	binary.BigEndian.PutUint32(pkt[1:5], param)
	s.writeMu.Lock()
	_, err := s.conn.Write(pkt[:])
	s.writeMu.Unlock()
	if err != nil {
		return fmt.Errorf("rtl_tcp cmd 0x%02x failed: %w", op, err)
	}
	return nil
}

func (s *RTLTCPSource) Info() RTLTCPInfo    { return s.info }
func (s *RTLTCPSource) Name() string        { return "rtl_tcp:" + s.addr }
func (s *RTLTCPSource) SampleRateHz() int   { return s.sampleRate }
func (s *RTLTCPSource) TuningOffsetHz() int { return s.offsetHz }

const rtlTCPReadTimeout = 2500 * time.Millisecond

func (s *RTLTCPSource) ReadIQ(dst []complex64) (int, error) {
	need := len(dst) * 2
	if len(s.rawBuf) < need {
		s.rawBuf = make([]byte, need)
	}
	// Bound each IQ read so a stalled USB dongle or broken TCP link is detected quickly
	// instead of blocking indefinitely (2.5s easily covers even 240 kSPS 546ms USB blocks).
	_ = s.conn.SetReadDeadline(time.Now().Add(rtlTCPReadTimeout))
	nBytes, err := io.ReadFull(s.conn, s.rawBuf[:need])
	if err != nil {
		return 0, err
	}
	return cu8ToComplex64(s.rawBuf[:nBytes], dst), nil
}

func (s *RTLTCPSource) Close() error {
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}
