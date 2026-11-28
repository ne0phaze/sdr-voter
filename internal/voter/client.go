package voter

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"net"
	"sync"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/timing"
)

const (
	challengeLen      = 10 // 9 ASCII chars + null terminator
	authPacketSize    = HeaderSize + 1
	mulawPacketSize   = HeaderSize + 1 + MulawFrameBytes // 24 + 1 + 160 = 185 bytes
	keepaliveInterval = 1 * time.Second
	authRetryInterval = 2 * time.Second
	peerTimeout       = 10 * time.Second
	txFrameInterval   = 20 * time.Millisecond
	txQueueCapacity   = 48 // 960 ms burst headroom (absorbs even 240 kSPS 546 ms rtl_tcp blocks)
)

// Status describes live chan_voter UDP client telemetry for CLI/Web UI/diagnostics.
type Status struct {
	Enabled         bool      `json:"enabled"`
	RemoteAddr      string    `json:"remote_addr"`
	Authenticated   bool      `json:"authenticated"`
	HostVerified    bool      `json:"host_verified"`
	HostFlags       uint8     `json:"host_flags"`
	PacketsSent     uint64    `json:"packets_sent"`
	AudioFramesSent uint64    `json:"audio_frames_sent"`
	KeepalivesSent  uint64    `json:"keepalives_sent"`
	PacketsReceived uint64    `json:"packets_received"`
	LastRX          time.Time `json:"last_rx,omitempty"`
	LastTX          time.Time `json:"last_tx,omitempty"`
	LastError       string    `json:"last_error,omitempty"`
}

// UDPClient implements the AllStarLink chan_voter UDP RX protocol (CHAP CRC-32 auth,
// General-Purpose mode 0x0020, keep-alives, and 20 ms G.711 mu-law + RSSI streaming).
type UDPClient struct {
	cfg        config.VoterConfig
	remoteAddr string
	conn       *net.UDPConn
	clock      timing.Provider

	clientChallenge string

	mu              sync.RWMutex
	authenticated   bool
	hostVerified    bool
	hostChallenge   string
	hostFlags       uint8
	clientDigest    uint32
	packetsSent     uint64
	audioFramesSent uint64
	keepalivesSent  uint64
	packetsReceived uint64
	lastRX          time.Time
	lastTX          time.Time
	lastErr         string

	txCh   chan Frame
	stopCh chan struct{}
	wg     sync.WaitGroup
	closed bool
}

// ComputeDigest computes the exact chan_voter.c crc32_bufs(challenge, password) digest.
func ComputeDigest(challenge, password string) uint32 {
	h := crc32.NewIEEE()
	_, _ = h.Write([]byte(challenge))
	_, _ = h.Write([]byte(password))
	return h.Sum32()
}

func generateChallenge() string {
	const digits = "0123456789"
	var b [9]byte
	var raw [9]byte
	_, _ = rand.Read(raw[:])
	for i := range b {
		b[i] = digits[int(raw[i])%len(digits)]
	}
	return string(b[:])
}

func NewUDPClient(cfg config.VoterConfig, clock timing.Provider) (*UDPClient, error) {
	if cfg.Host == "" {
		return nil, errors.New("voter.host is required when voter is enabled")
	}
	port := cfg.Port
	if port <= 0 {
		port = DefaultASL3Port
	}
	if clock == nil {
		clock = timing.NewGeneralPurposeClock()
	}

	addrStr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", port))
	raddr, err := net.ResolveUDPAddr("udp", addrStr)
	if err != nil {
		return nil, fmt.Errorf("resolve voter address %q: %w", addrStr, err)
	}
	conn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		return nil, fmt.Errorf("dial voter UDP %q: %w", addrStr, err)
	}

	c := &UDPClient{
		cfg:             cfg,
		remoteAddr:      addrStr,
		conn:            conn,
		clock:           clock,
		clientChallenge: generateChallenge(),
		txCh:            make(chan Frame, txQueueCapacity),
		stopCh:          make(chan struct{}),
	}

	c.wg.Add(3)
	go c.rxLoop()
	go c.keepaliveLoop()
	go c.txLoop()

	// Kick off initial CHAP authentication immediately.
	_ = c.sendAuthPacket(0)
	return c, nil
}

func (c *UDPClient) clientFlags() uint8 {
	var flags uint8
	if c.cfg.GeneralPurpose {
		flags |= FlagGeneralPurpose
	}
	return flags
}

func (c *UDPClient) writeHeader(buf []byte, ts timing.Timestamp, digest uint32, payloadType uint16) {
	binary.BigEndian.PutUint32(buf[0:4], ts.Secs)
	binary.BigEndian.PutUint32(buf[4:8], ts.FracOrSeq)
	for i := 8; i < 18; i++ {
		buf[i] = 0
	}
	copy(buf[8:17], c.clientChallenge) // null-terminated in byte 17
	binary.BigEndian.PutUint32(buf[18:22], digest)
	binary.BigEndian.PutUint16(buf[22:24], payloadType)
}

func (c *UDPClient) sendAuthPacket(digest uint32) error {
	var pkt [authPacketSize]byte
	now := time.Now().UTC()
	ts := timing.Timestamp{
		Secs:      uint32(now.Unix()),
		FracOrSeq: uint32(now.Nanosecond()),
	}
	c.writeHeader(pkt[:], ts, digest, PayloadAuthFlags)
	pkt[24] = c.clientFlags()

	_, err := c.conn.Write(pkt[:])
	c.mu.Lock()
	if err != nil {
		if !c.closed && !errors.Is(err, net.ErrClosed) {
			c.lastErr = err.Error()
		}
	} else {
		c.packetsSent++
		c.keepalivesSent++
		c.lastTX = time.Now().UTC()
	}
	c.mu.Unlock()
	return err
}

// SendAudioFrame enqueues a 20 ms Payload Type 1 (RSSI + 160-byte mu-law) packet
// for smooth 20 ms paced UDP transmission once the CHAP handshake has completed.
func (c *UDPClient) SendAudioFrame(frame Frame) error {
	c.mu.RLock()
	auth := c.authenticated
	digest := c.clientDigest
	closed := c.closed
	c.mu.RUnlock()

	if !auth || digest == 0 || closed {
		return nil
	}
	if frame.Timestamp.Secs == 0 {
		frame.Timestamp = c.clock.NextFrameTimestamp()
	}

	select {
	case c.txCh <- frame:
	default:
		// Drop oldest buffered frame rather than stalling DSP if TX queue ever saturates.
		select {
		case <-c.txCh:
		default:
		}
		select {
		case c.txCh <- frame:
		default:
		}
	}
	return nil
}

// SendAudioFrameNow transmits a Payload Type 1 frame immediately without waiting
// for the pacer (used to send a closing RSSI=0 COR-drop frame on shutdown/error).
func (c *UDPClient) SendAudioFrameNow(frame Frame) error {
	return c.writeAudioFrame(frame)
}

func (c *UDPClient) writeAudioFrame(frame Frame) error {
	c.mu.RLock()
	auth := c.authenticated
	digest := c.clientDigest
	c.mu.RUnlock()

	if !auth || digest == 0 {
		return nil
	}

	ts := frame.Timestamp
	if ts.Secs == 0 {
		ts = c.clock.NextFrameTimestamp()
	}

	var pkt [mulawPacketSize]byte
	c.writeHeader(pkt[:], ts, digest, PayloadMulawRSSI)
	pkt[24] = frame.RSSI
	copy(pkt[25:185], frame.Mulaw[:])

	_, err := c.conn.Write(pkt[:])
	c.mu.Lock()
	if err != nil {
		if !c.closed && !errors.Is(err, net.ErrClosed) {
			c.lastErr = err.Error()
		}
	} else {
		c.packetsSent++
		c.audioFramesSent++
		c.lastTX = time.Now().UTC()
	}
	c.mu.Unlock()
	return err
}

// txLoop paces queued audio frames at steady 20 ms intervals so bursty USB IQ transfers
// (e.g. rtl_tcp 256 KB blocks) arrive smoothly at AllStarLink chan_voter's jitter buffer.
func (c *UDPClient) txLoop() {
	defer c.wg.Done()
	var nextSend time.Time
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		select {
		case <-c.stopCh:
			return
		case frame := <-c.txCh:
			now := time.Now()
			if nextSend.IsZero() || now.After(nextSend.Add(3*txFrameInterval)) {
				// Start of a new talkspurt (or after idle gap): send immediately.
				_ = c.writeAudioFrame(frame)
				nextSend = now.Add(txFrameInterval)
				continue
			}

			wait := time.Until(nextSend)
			if wait > 0 {
				if timer == nil {
					timer = time.NewTimer(wait)
				} else {
					timer.Reset(wait)
				}
				select {
				case <-c.stopCh:
					if frame.RSSI == 0 {
						_ = c.writeAudioFrame(frame)
					}
					return
				case <-timer.C:
				}
			}
			_ = c.writeAudioFrame(frame)
			nextSend = nextSend.Add(txFrameInterval)
		}
	}
}

func (c *UDPClient) rxLoop() {
	defer c.wg.Done()
	buf := make([]byte, 512)
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}

		_ = c.conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, err := c.conn.Read(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			select {
			case <-c.stopCh:
				return
			default:
			}
			c.mu.Lock()
			if !c.closed && !errors.Is(err, net.ErrClosed) {
				c.lastErr = err.Error()
			}
			c.mu.Unlock()
			continue
		}
		if n < HeaderSize {
			continue
		}

		hostChallenge := cString(buf[8:18])
		hostDigest := binary.BigEndian.Uint32(buf[18:22])
		payloadType := binary.BigEndian.Uint16(buf[22:24])
		var hostFlags uint8
		if n >= HeaderSize+1 {
			hostFlags = buf[24]
		}

		now := time.Now().UTC()
		var needAuthAck bool
		var computedDigest uint32

		c.mu.Lock()
		c.packetsReceived++
		c.lastRX = now
		c.lastErr = ""

		if payloadType == PayloadAuthFlags && hostChallenge != "" {
			verified := true
			if c.cfg.HostPassword != "" {
				expected := ComputeDigest(c.clientChallenge, c.cfg.HostPassword)
				verified = (hostDigest == expected)
			}
			c.hostVerified = verified
			c.hostFlags = hostFlags
			if verified {
				c.hostChallenge = hostChallenge
				c.clientDigest = ComputeDigest(hostChallenge, c.cfg.ClientPassword)
				if !c.authenticated {
					needAuthAck = true
				}
				c.authenticated = true
				computedDigest = c.clientDigest
			} else {
				c.authenticated = false
				c.lastErr = "host password digest mismatch"
			}
		}
		c.mu.Unlock()

		if needAuthAck && computedDigest != 0 {
			_ = c.sendAuthPacket(computedDigest)
		}
	}
}

func (c *UDPClient) keepaliveLoop() {
	defer c.wg.Done()
	ticker := time.NewTicker(keepaliveInterval)
	defer ticker.Stop()

	lastRetry := time.Now()
	for {
		select {
		case <-c.stopCh:
			return
		case now := <-ticker.C:
			c.mu.Lock()
			auth := c.authenticated
			digest := c.clientDigest
			lastRX := c.lastRX
			lastTX := c.lastTX
			if auth && !lastRX.IsZero() && now.Sub(lastRX) > peerTimeout {
				// Peer went quiet; re-initiate challenge handshake.
				c.authenticated = false
				auth = false
				digest = 0
				c.clientChallenge = generateChallenge()
			}
			c.mu.Unlock()

			if !auth {
				if now.Sub(lastRetry) >= authRetryInterval {
					lastRetry = now
					_ = c.sendAuthPacket(0)
				}
			} else if lastTX.IsZero() || now.Sub(lastTX) >= keepaliveInterval {
				_ = c.sendAuthPacket(digest)
			}
		}
	}
}

func (c *UDPClient) Status() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Status{
		Enabled:         true,
		RemoteAddr:      c.remoteAddr,
		Authenticated:   c.authenticated,
		HostVerified:    c.hostVerified,
		HostFlags:       c.hostFlags,
		PacketsSent:     c.packetsSent,
		AudioFramesSent: c.audioFramesSent,
		KeepalivesSent:  c.keepalivesSent,
		PacketsReceived: c.packetsReceived,
		LastRX:          c.lastRX,
		LastTX:          c.lastTX,
		LastError:       c.lastErr,
	}
}

func (c *UDPClient) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.stopCh)
	c.mu.Unlock()

	err := c.conn.Close()
	c.wg.Wait()
	return err
}

func cString(b []byte) string {
	for i, ch := range b {
		if ch == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
