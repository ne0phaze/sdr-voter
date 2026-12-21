package voter

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/timing"
)

const (
	challengeLen        = 10 // 9 ASCII chars + null terminator
	authPacketSize      = HeaderSize + 1
	mulawPacketSize     = HeaderSize + 1 + MulawFrameBytes // 24 + 1 + 160 = 185 bytes
	gpsPacketSize       = HeaderSize + GPSPayloadBytes     // 24 + 26 = 50 bytes
	keepaliveInterval   = 1000 * time.Millisecond
	authRetryInterval   = 1 * time.Second
	authAckMinInterval  = 500 * time.Millisecond
	peerTimeout         = 10 * time.Second
	altFailoverInterval = 15 * time.Second
	dnsRefreshInterval  = 60 * time.Second
	minPingInterval     = 95 * time.Millisecond
	txFrameInterval     = 20 * time.Millisecond
	maxTxBufferSamples  = 6400 // RTCM Menu 7 max: 6400 samples @ 8 kHz = 800 ms
	txQueueCapacity     = 88   // 1.76 s headroom (covers 6400-sample max buffer + USB burst jitter)
)

// Status describes live chan_voter UDP client telemetry for CLI/Web UI/diagnostics.
type Status struct {
	Enabled         bool      `json:"enabled"`
	Paused          bool      `json:"paused,omitempty"`
	PauseReason     string    `json:"pause_reason,omitempty"`
	VotingMode      string    `json:"voting_mode,omitempty"` // "general_purpose" or "gps_voting"
	VotingGated     bool      `json:"voting_gated,omitempty"`
	RemoteAddr      string    `json:"remote_addr"`
	UsingAltHost    bool      `json:"using_alt_host,omitempty"`
	Authenticated   bool      `json:"authenticated"`
	HostVerified    bool      `json:"host_verified"`
	HostFlags       uint8     `json:"host_flags"`
	DSCP            int       `json:"dscp,omitempty"`
	TxBufferSamples int       `json:"tx_buffer_samples"`
	TxBufferMs      float64   `json:"tx_buffer_ms"`
	TxQueueDepth    int       `json:"tx_queue_depth"`
	TxQueuePeak     int       `json:"tx_queue_peak,omitempty"`
	PacketsSent     uint64    `json:"packets_sent"`
	AudioFramesSent uint64    `json:"audio_frames_sent"`
	KeepalivesSent  uint64    `json:"keepalives_sent"`
	PingsResponded  uint64    `json:"pings_responded,omitempty"`
	PacketsReceived uint64    `json:"packets_received"`
	LastRX          time.Time `json:"last_rx,omitempty"`
	LastTX          time.Time `json:"last_tx,omitempty"`
	LastError       string    `json:"last_error,omitempty"`
}

// UDPClient implements the AllStarLink chan_voter UDP RX protocol:
//   - CHAP CRC-32 mutual authentication & mid-stream host challenge rotation recovery
//   - General-Purpose mode (0x0020) with continuous 20 ms sequence clock reset on re-auth
//   - Payload Type 2 keep-alives (+ optional static GPS coordinates)
//   - Payload Type 5 (PING) connectivity test responder
//   - DSCP QoS marking, periodic DNS re-resolution, and primary/alternate host failover
type UDPClient struct {
	cfg       config.VoterConfig
	network   string // "udp4" or "udp6"
	isIPv6    bool
	conn      *net.UDPConn
	clock     timing.Provider
	gpsProv   timing.GPSProvider
	dscp      int
	hasAlt    bool
	primHost  string
	primPort  int
	altHost   string
	altPort   int
	hasStatic bool
	gpsLat    string
	gpsLon    string
	gpsElev   string

	mu              sync.RWMutex
	usingAlt        bool
	remoteAddr      string
	targetAddr      *net.UDPAddr
	clientChallenge string
	authenticated   bool
	hostVerified    bool
	hostChallenge   string
	hostFlags       uint8
	clientDigest    uint32
	expectedHostDig uint32
	packetsSent     uint64
	audioFramesSent uint64
	keepalivesSent  uint64
	pingsResponded  uint64
	packetsReceived uint64
	lastRX          time.Time
	lastTX          time.Time
	lastKeepalive   time.Time
	lastPingReply   time.Time
	lastAuthAckSent time.Time
	authRejectCount int
	paused          bool
	pauseReason     string
	lastErr         string
	onHostFlags     func(connected bool, flags uint8)

	txCh            chan Frame
	txBufferSamples atomic.Int64
	txQueuePeak     atomic.Int64
	stopCh          chan struct{}
	wg              sync.WaitGroup
	closed          bool
}

// ComputeDigest computes the exact chan_voter.c crc32_bufs(challenge, password) digest.
func ComputeDigest(challenge, password string) uint32 {
	h := crc32.NewIEEE()
	_, _ = h.Write([]byte(challenge))
	_, _ = h.Write([]byte(password))
	return h.Sum32()
}

// generateChallenge produces a 9-digit ASCII challenge guaranteed not to produce a 0 CRC-32
// digest with hostPassword (per VOTER Protocol v1.0, digest == 0 denotes unauthenticated).
func generateChallenge(hostPassword string) string {
	const digits = "0123456789"
	var b [9]byte
	var raw [9]byte
	for attempt := 0; attempt < 32; attempt++ {
		_, _ = rand.Read(raw[:])
		for i := range b {
			b[i] = digits[int(raw[i])%len(digits)]
		}
		ch := string(b[:])
		if ComputeDigest(ch, hostPassword) != 0 {
			return ch
		}
	}
	return "123456789"
}

func NewUDPClient(cfg config.VoterConfig, clock timing.Provider) (*UDPClient, error) {
	return NewUDPClientWithPause(cfg, clock, false, "")
}

func NewUDPClientWithPause(cfg config.VoterConfig, clock timing.Provider, paused bool, pauseReason string) (*UDPClient, error) {
	if strings.TrimSpace(cfg.Host) == "" {
		return nil, errors.New("voter.host is required when voter is enabled")
	}
	port := cfg.Port
	if port <= 0 {
		port = DefaultASL3Port
	}
	altHost := strings.TrimSpace(cfg.AltHost)
	altPort := cfg.AltPort
	if altPort <= 0 {
		altPort = port
	}
	if clock == nil {
		clock = timing.NewGeneralPurposeClock()
	}

	addrStr := net.JoinHostPort(strings.TrimSpace(cfg.Host), fmt.Sprintf("%d", port))
	raddr, err := net.ResolveUDPAddr("udp", addrStr)
	if err != nil {
		return nil, fmt.Errorf("resolve voter address %q: %w", addrStr, err)
	}

	network := "udp4"
	isIPv6 := false
	if raddr.IP != nil && raddr.IP.To4() == nil {
		network = "udp6"
		isIPv6 = true
	}

	conn, err := net.ListenUDP(network, nil)
	if err != nil {
		return nil, fmt.Errorf("open voter UDP socket (%s): %w", network, err)
	}

	dscp := cfg.DSCP
	if dscp < 0 || dscp > 63 {
		dscp = 0
	}
	if dscp > 0 {
		_ = applySocketDSCP(conn, dscp, isIPv6)
	}

	lat := strings.TrimSpace(cfg.GPSLat)
	lon := strings.TrimSpace(cfg.GPSLon)
	elev := strings.TrimSpace(cfg.GPSElev)
	hasStatic := lat != "" && lon != ""

	ch := generateChallenge(cfg.HostPassword)
	c := &UDPClient{
		cfg:             cfg,
		network:         network,
		isIPv6:          isIPv6,
		conn:            conn,
		clock:           clock,
		dscp:            dscp,
		hasAlt:          altHost != "",
		primHost:        strings.TrimSpace(cfg.Host),
		primPort:        port,
		altHost:         altHost,
		altPort:         altPort,
		hasStatic:       hasStatic,
		gpsLat:          lat,
		gpsLon:          lon,
		gpsElev:         elev,
		remoteAddr:      addrStr,
		targetAddr:      raddr,
		clientChallenge: ch,
		expectedHostDig: ComputeDigest(ch, cfg.HostPassword),
		paused:          paused,
		pauseReason:     strings.TrimSpace(pauseReason),
		txCh:            make(chan Frame, txQueueCapacity),
		stopCh:          make(chan struct{}),
	}
	if gp, ok := clock.(timing.GPSProvider); ok {
		c.gpsProv = gp
	}
	c.SetTxBufferSamples(cfg.TxBufferSamples)

	c.wg.Add(3)
	go c.rxLoop()
	go c.keepaliveLoop()
	go c.txLoop()

	if paused {
		log.Printf("voter %s: started in standby/paused mode (%s)", addrStr, c.pauseReason)
	} else {
		// Kick off initial CHAP authentication immediately.
		_ = c.sendAuthPacket(0)
	}
	return c, nil
}

// IsPaused reports whether voter authentication and UDP streaming are currently paused.
func (c *UDPClient) IsPaused() bool {
	c.mu.RLock()
	p := c.paused
	c.mu.RUnlock()
	return p
}

// SetPaused pauses or resumes CHAP authentication, keepalives, and audio TX without closing
// the receiver pipeline (used when switching between SDR Voter and backup Hardware RTCM).
func (c *UDPClient) SetPaused(paused bool, reason string) {
	reason = strings.TrimSpace(reason)

	c.mu.RLock()
	wasAuth := c.authenticated
	wasPaused := c.paused
	c.mu.RUnlock()

	if paused && !wasPaused && wasAuth {
		// Drop COR cleanly on chan_voter before pausing UDP transmission.
		var quiet Frame
		quiet.Timestamp = c.clock.NextFrameTimestamp()
		quiet.RSSI = 0
		for i := range quiet.Mulaw {
			quiet.Mulaw[i] = 0xFF
		}
		_ = c.writeAudioFrame(quiet)
	}

	var flagCB func(bool, uint8)
	var remoteAddr string
	var needResumeAuth bool

	c.mu.Lock()
	remoteAddr = c.remoteAddr
	if paused {
		changed := !c.paused
		wasAuthNow := c.authenticated
		c.paused = true
		c.pauseReason = reason
		c.authenticated = false
		c.hostVerified = false
		c.hostChallenge = ""
		c.hostFlags = 0
		c.clientDigest = 0
		c.lastKeepalive = time.Time{}
		c.lastAuthAckSent = time.Time{}
		c.authRejectCount = 0
		c.lastErr = ""
		if wasAuthNow && c.onHostFlags != nil {
			flagCB = c.onHostFlags
		}
		c.mu.Unlock()

		// Drain any queued outbound audio frames while entering standby.
		for {
			select {
			case <-c.txCh:
			default:
				goto drained
			}
		}
	drained:
		c.clock.Reset()
		if flagCB != nil {
			flagCB(false, 0)
		}
		if changed {
			log.Printf("voter %s: authentication & TX paused (%s)", remoteAddr, reason)
		}
		return
	}

	if c.paused {
		c.paused = false
		c.pauseReason = ""
		c.authenticated = false
		c.hostVerified = false
		c.hostChallenge = ""
		c.hostFlags = 0
		c.clientDigest = 0
		c.lastKeepalive = time.Time{}
		c.lastAuthAckSent = time.Time{}
		c.authRejectCount = 0
		c.lastErr = ""
		c.clientChallenge = generateChallenge(c.cfg.HostPassword)
		c.expectedHostDig = ComputeDigest(c.clientChallenge, c.cfg.HostPassword)
		needResumeAuth = !c.closed
	}
	c.mu.Unlock()

	if needResumeAuth {
		c.clock.Reset()
		log.Printf("voter %s: resumed; initiating CHAP authentication", remoteAddr)
		_ = c.sendAuthPacket(0)
	}
}

// SetTxBufferSamples updates the RTCM-style outbound audio buffer / delay in 8 kHz samples
// (8 samples = 1 ms; clamped to [0, 6400]) live without dropping the voter connection.
func (c *UDPClient) SetTxBufferSamples(samples int) {
	if samples < 0 {
		samples = 0
	} else if samples > maxTxBufferSamples {
		samples = maxTxBufferSamples
	}
	c.txBufferSamples.Store(int64(samples))
	c.txQueuePeak.Store(0)
}

// SetGPSProvider attaches a live hardware GPS provider for Payload Type 2 coordinates
// and strict RTCM lock-state gating.
func (c *UDPClient) SetGPSProvider(gp timing.GPSProvider) {
	c.mu.Lock()
	c.gpsProv = gp
	c.mu.Unlock()
}

// SetHostFlagsCallback registers a callback invoked whenever connection state or host option
// flags (Payload Type 0 octet 24) change.
func (c *UDPClient) SetHostFlagsCallback(fn func(connected bool, flags uint8)) {
	c.mu.Lock()
	c.onHostFlags = fn
	auth := c.authenticated
	flags := c.hostFlags
	c.mu.Unlock()
	if fn != nil {
		fn(auth, flags)
	}
}

// SendAudioAlways reports whether the host has requested continuous Payload Type 1 audio
// streaming (OPTION_FLAG_SENDALWAYS) and FollowHostFlags is enabled.
func (c *UDPClient) SendAudioAlways() bool {
	if !c.cfg.FollowHostFlags {
		return false
	}
	c.mu.RLock()
	ok := c.authenticated && (c.hostFlags&FlagSendAudioAlways != 0)
	c.mu.RUnlock()
	return ok
}

func (c *UDPClient) clientFlags() uint8 {
	var flags uint8
	if c.cfg.GeneralPurpose {
		flags |= FlagGeneralPurpose
	}
	return flags
}

func (c *UDPClient) writeHeader(buf []byte, ts timing.Timestamp, challenge string, digest uint32, payloadType uint16) {
	binary.BigEndian.PutUint32(buf[0:4], ts.Secs)
	binary.BigEndian.PutUint32(buf[4:8], ts.FracOrSeq)
	for i := 8; i < 18; i++ {
		buf[i] = 0
	}
	copy(buf[8:17], challenge) // null-terminated in byte 17
	binary.BigEndian.PutUint32(buf[18:22], digest)
	binary.BigEndian.PutUint16(buf[22:24], payloadType)
}

func (c *UDPClient) writeUDP(pkt []byte) error {
	c.mu.RLock()
	target := c.targetAddr
	closed := c.closed
	c.mu.RUnlock()
	if closed || target == nil {
		return net.ErrClosed
	}
	_, err := c.conn.WriteToUDP(pkt, target)
	return err
}

func (c *UDPClient) sendAuthPacket(digest uint32) error {
	c.mu.RLock()
	ch := c.clientChallenge
	c.mu.RUnlock()

	now := time.Now().UTC()
	ts := timing.Timestamp{
		Secs:      uint32(now.Unix()),
		FracOrSeq: uint32(now.Nanosecond()),
	}

	var pkt [authPacketSize]byte
	c.writeHeader(pkt[:], ts, ch, digest, PayloadAuthFlags)
	payload := pkt[:HeaderSize]
	if flags := c.clientFlags(); flags != 0 {
		pkt[24] = flags
		payload = pkt[:authPacketSize]
	}

	err := c.writeUDP(payload)
	c.mu.Lock()
	if err != nil {
		if !c.closed && !errors.Is(err, net.ErrClosed) {
			c.lastErr = err.Error()
		}
	} else {
		c.packetsSent++
		c.lastTX = time.Now()
	}
	c.mu.Unlock()
	return err
}

// sendKeepalivePacket transmits a VOTER Protocol Payload Type 2 keep-alive packet
// (24 bytes empty, or 50 bytes with live hardware GPS or static lat/lon/elev).
func (c *UDPClient) sendKeepalivePacket(digest uint32) error {
	c.mu.RLock()
	ch := c.clientChallenge
	gp := c.gpsProv
	c.mu.RUnlock()

	var ts timing.Timestamp
	if !c.cfg.GeneralPurpose && gp != nil {
		if gp.IsVotingAllowed() {
			ts = gp.NextFrameTimestamp()
		} else {
			// Strict RTCM contract: vtime_sec=0 signals GPS unlocked to chan_voter.
			ts = timing.Timestamp{Secs: 0, FracOrSeq: 0}
		}
	} else {
		now := time.Now().UTC()
		ts = timing.Timestamp{
			Secs:      uint32(now.Unix()),
			FracOrSeq: 0,
		}
	}

	var pkt [gpsPacketSize]byte
	c.writeHeader(pkt[:], ts, ch, digest, PayloadGPSInfo)
	payload := pkt[:HeaderSize]
	if gp != nil {
		if lat, lon, elev, ok := gp.Coordinates(); ok {
			copyNullTerm(pkt[HeaderSize:HeaderSize+GPSLatBytes], lat)
			copyNullTerm(pkt[HeaderSize+GPSLatBytes:HeaderSize+GPSLatBytes+GPSLonBytes], lon)
			copyNullTerm(pkt[HeaderSize+GPSLatBytes+GPSLonBytes:gpsPacketSize], elev)
			payload = pkt[:gpsPacketSize]
		}
	}
	if len(payload) == HeaderSize && c.hasStatic {
		copyNullTerm(pkt[HeaderSize:HeaderSize+GPSLatBytes], c.gpsLat)
		copyNullTerm(pkt[HeaderSize+GPSLatBytes:HeaderSize+GPSLatBytes+GPSLonBytes], c.gpsLon)
		copyNullTerm(pkt[HeaderSize+GPSLatBytes+GPSLonBytes:gpsPacketSize], c.gpsElev)
		payload = pkt[:gpsPacketSize]
	}

	err := c.writeUDP(payload)
	c.mu.Lock()
	if err != nil {
		if !c.closed && !errors.Is(err, net.ErrClosed) {
			c.lastErr = err.Error()
		}
	} else {
		nowTX := time.Now()
		c.packetsSent++
		c.keepalivesSent++
		c.lastTX = nowTX
		c.lastKeepalive = nowTX
	}
	c.mu.Unlock()
	return err
}

func (c *UDPClient) sendPingReply(pingPayload []byte, digest uint32) error {
	if len(pingPayload) > MaxPingPayload {
		pingPayload = pingPayload[:MaxPingPayload]
	}
	c.mu.RLock()
	ch := c.clientChallenge
	c.mu.RUnlock()

	now := time.Now().UTC()
	ts := timing.Timestamp{
		Secs:      uint32(now.Unix()),
		FracOrSeq: 0,
	}

	var pkt [HeaderSize + MaxPingPayload]byte
	c.writeHeader(pkt[:], ts, ch, digest, PayloadPing)
	copy(pkt[HeaderSize:], pingPayload)

	err := c.writeUDP(pkt[:HeaderSize+len(pingPayload)])
	c.mu.Lock()
	if err != nil {
		if !c.closed && !errors.Is(err, net.ErrClosed) {
			c.lastErr = err.Error()
		}
	} else {
		nowTX := time.Now()
		c.packetsSent++
		c.pingsResponded++
		c.lastTX = nowTX
		c.lastPingReply = nowTX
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
	paused := c.paused
	c.mu.RUnlock()

	if !auth || digest == 0 || closed || paused {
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
	if d := int64(len(c.txCh)); d > c.txQueuePeak.Load() {
		c.txQueuePeak.Store(d)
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
	ch := c.clientChallenge
	paused := c.paused
	c.mu.RUnlock()

	if !auth || digest == 0 || paused {
		return nil
	}

	ts := frame.Timestamp
	if ts.Secs == 0 {
		ts = c.clock.NextFrameTimestamp()
	}

	var pkt [mulawPacketSize]byte
	c.writeHeader(pkt[:], ts, ch, digest, PayloadMulawRSSI)
	pkt[24] = frame.RSSI
	copy(pkt[25:185], frame.Mulaw[:])

	err := c.writeUDP(pkt[:])
	c.mu.Lock()
	if err != nil {
		if !c.closed && !errors.Is(err, net.ErrClosed) {
			c.lastErr = err.Error()
		}
	} else {
		c.packetsSent++
		c.audioFramesSent++
		c.lastTX = time.Now()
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
				// Start of a new talkspurt (or after idle gap): apply RTCM-style TX buffer delay
				// (8 samples = 1 ms => 125 us/sample) before draining at steady 20 ms cadence.
				bufSamples := c.txBufferSamples.Load()
				if bufSamples <= 0 {
					_ = c.writeAudioFrame(frame)
					nextSend = now.Add(txFrameInterval)
					continue
				}
				nextSend = now.Add(time.Duration(bufSamples) * 125 * time.Microsecond)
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
		n, peer, err := c.conn.ReadFromUDP(buf)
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

		c.mu.RLock()
		target := c.targetAddr
		paused := c.paused
		c.mu.RUnlock()
		if paused {
			continue
		}
		if target != nil && peer != nil {
			if !peer.IP.Equal(target.IP) || peer.Port != target.Port {
				continue
			}
		}

		hostChallenge := cString(buf[8:18])
		hostDigest := binary.BigEndian.Uint32(buf[18:22])
		payloadType := binary.BigEndian.Uint16(buf[22:24])
		var hostFlags uint8
		if n >= HeaderSize+1 {
			hostFlags = buf[24]
		}

		now := time.Now()
		var needAuthAck bool
		var needReauth bool
		var computedDigest uint32
		var pingPayload []byte
		var pingDigest uint32
		var flagCB func(bool, uint8)
		var flagCBAuth bool
		var flagCBFlags uint8
		var resetClock bool
		var logMsg string

		c.mu.Lock()
		c.packetsReceived++

		prevAuth := c.authenticated
		prevFlags := c.hostFlags
		challengeChanged := hostChallenge != "" && c.hostChallenge != "" && hostChallenge != c.hostChallenge

		// Detect mid-stream host restart / challenge rotation on any packet type.
		if challengeChanged {
			c.authenticated = false
			c.hostVerified = false
			c.hostChallenge = hostChallenge
			c.clientDigest = ComputeDigest(hostChallenge, c.cfg.ClientPassword)
			c.lastKeepalive = time.Time{}
			c.authRejectCount = 0
			resetClock = true
			if payloadType != PayloadAuthFlags {
				needReauth = true
				computedDigest = c.clientDigest
			}
		}

		if payloadType == PayloadAuthFlags && hostChallenge != "" {
			verified := true
			if c.cfg.HostPassword != "" {
				verified = (hostDigest == c.expectedHostDig)
			}
			c.hostVerified = verified

			if !verified {
				c.authenticated = false
				c.hostFlags = 0
				c.lastErr = "host password digest mismatch"
				c.lastKeepalive = time.Time{}
				resetClock = true
			} else {
				c.hostChallenge = hostChallenge
				c.clientDigest = ComputeDigest(hostChallenge, c.cfg.ClientPassword)
				computedDigest = c.clientDigest

				if hostFlags == 0 {
					// AllStarLink chan_voter sends Payload Type 0 with flags == 0 for both the
					// initial unauthenticated challenge AND whenever a client is dropped/rejected
					// (e.g., timeout, reload, or disabled in voter.conf). Never treat flags == 0
					// as authenticated; drop any stale authenticated state and reply with our digest.
					c.authenticated = false
					c.hostFlags = 0
					c.lastKeepalive = time.Time{}
					resetClock = true
					if prevAuth {
						logMsg = fmt.Sprintf("voter %s: host sent re-challenge (flags=0); re-authenticating", c.remoteAddr)
					}
					if challengeChanged || prevAuth || c.lastAuthAckSent.IsZero() || now.Sub(c.lastAuthAckSent) >= authAckMinInterval {
						needAuthAck = true
						c.lastAuthAckSent = now
						c.authRejectCount++
						if c.authRejectCount >= 3 {
							c.lastErr = "host did not accept client auth (verify client enabled & password in voter.conf)"
						} else if prevAuth {
							c.lastErr = "host requested re-authentication"
						}
					}
				} else {
					// Host acknowledged our client digest and returned active option flags.
					c.hostFlags = hostFlags
					c.lastRX = now
					c.authRejectCount = 0
					if !c.authenticated || challengeChanged {
						needAuthAck = true
						c.lastAuthAckSent = now
						c.lastKeepalive = time.Time{}
						resetClock = true
					}
					c.authenticated = true
					if !prevAuth {
						logMsg = fmt.Sprintf("voter %s: authenticated (host_flags=0x%02x)", c.remoteAddr, hostFlags)
					}
					if hostFlags&FlagADPCM != 0 {
						c.lastErr = "host requested deprecated ADPCM; configure ulaw in voter.conf"
					} else {
						c.lastErr = ""
					}
				}
			}
		} else {
			// Non-auth packet (Payload Type 1/2/5/etc.): verify host digest when configured.
			verified := true
			if c.cfg.HostPassword != "" {
				verified = (hostDigest == c.expectedHostDig)
			}
			if !verified {
				if c.authenticated {
					c.authenticated = false
					c.hostVerified = false
					c.lastKeepalive = time.Time{}
					c.lastErr = "host digest mismatch on data packet"
					resetClock = true
					needReauth = true
					computedDigest = 0
					logMsg = fmt.Sprintf("voter %s: host digest mismatch on data packet; re-authenticating", c.remoteAddr)
				}
			} else if c.clientDigest != 0 {
				// Receiving a valid data/keepalive/ping packet after digest exchange confirms
				// authentication (even on GPS-mode hosts whose option flags are all 0).
				c.lastRX = now
				c.hostVerified = true
				c.authRejectCount = 0
				if !c.authenticated {
					c.authenticated = true
					c.lastKeepalive = time.Time{}
					c.lastErr = ""
					logMsg = fmt.Sprintf("voter %s: authenticated via host data packet (type=%d)", c.remoteAddr, payloadType)
				}
				switch payloadType {
				case PayloadPing:
					if n <= HeaderSize+MaxPingPayload && (c.lastPingReply.IsZero() || now.Sub(c.lastPingReply) >= minPingInterval) {
						pingPayload = make([]byte, n-HeaderSize)
						copy(pingPayload, buf[HeaderSize:n])
						pingDigest = c.clientDigest
					}
				case PayloadADPCM:
					c.lastErr = "received deprecated ADPCM packet; configure ulaw in voter.conf"
				}
			}
		}

		if c.onHostFlags != nil && (c.authenticated != prevAuth || c.hostFlags != prevFlags) {
			flagCB = c.onHostFlags
			flagCBAuth = c.authenticated
			flagCBFlags = c.hostFlags
		}
		c.mu.Unlock()

		if logMsg != "" {
			log.Print(logMsg)
		}
		if resetClock {
			c.clock.Reset()
		}
		if flagCB != nil {
			flagCB(flagCBAuth, flagCBFlags)
		}
		if needAuthAck && computedDigest != 0 {
			_ = c.sendAuthPacket(computedDigest)
		} else if needReauth {
			_ = c.sendAuthPacket(computedDigest)
		}
		if pingPayload != nil && pingDigest != 0 {
			_ = c.sendPingReply(pingPayload, pingDigest)
		}
	}
}

func (c *UDPClient) activeHostPort() (string, int, bool) {
	c.mu.RLock()
	usingAlt := c.usingAlt
	c.mu.RUnlock()
	if usingAlt && c.hasAlt {
		return c.altHost, c.altPort, true
	}
	return c.primHost, c.primPort, false
}

func (c *UDPClient) switchOrRefreshHost(flipHost bool) {
	c.mu.Lock()
	if flipHost && c.hasAlt {
		c.usingAlt = !c.usingAlt
	}
	usingAlt := c.usingAlt
	host := c.primHost
	port := c.primPort
	if usingAlt && c.hasAlt {
		host = c.altHost
		port = c.altPort
	}
	curAddr := c.targetAddr
	c.mu.Unlock()

	addrStr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	// Skip periodic DNS lookups for literal IP addresses unless flipping host.
	if !flipHost && net.ParseIP(host) != nil {
		return
	}
	raddr, err := net.ResolveUDPAddr(c.network, addrStr)
	if err != nil {
		c.mu.Lock()
		c.lastErr = fmt.Sprintf("resolve %s: %v", addrStr, err)
		c.mu.Unlock()
		return
	}

	changed := flipHost || curAddr == nil || !curAddr.IP.Equal(raddr.IP) || curAddr.Port != raddr.Port
	if !changed {
		return
	}

	var flagCB func(bool, uint8)
	c.mu.Lock()
	wasAuth := c.authenticated
	c.targetAddr = raddr
	c.remoteAddr = addrStr
	c.authenticated = false
	c.hostVerified = false
	c.hostChallenge = ""
	c.clientDigest = 0
	c.clientChallenge = generateChallenge(c.cfg.HostPassword)
	c.expectedHostDig = ComputeDigest(c.clientChallenge, c.cfg.HostPassword)
	if wasAuth && c.onHostFlags != nil {
		flagCB = c.onHostFlags
	}
	c.mu.Unlock()

	c.clock.Reset()
	if flagCB != nil {
		flagCB(false, 0)
	}
}

func (c *UDPClient) keepaliveLoop() {
	defer c.wg.Done()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	lastRetry := time.Time{}
	disconnectedSince := time.Now()
	lastDNSCheck := time.Now()

	for {
		select {
		case <-c.stopCh:
			return
		case now := <-ticker.C:
			var flagCB func(bool, uint8)
			var timedOut bool

			c.mu.Lock()
			if c.paused {
				c.mu.Unlock()
				disconnectedSince = now
				lastRetry = time.Time{}
				continue
			}
			auth := c.authenticated
			digest := c.clientDigest
			lastRX := c.lastRX
			lastKA := c.lastKeepalive
			if auth && !lastRX.IsZero() && now.Sub(lastRX) > peerTimeout {
				// Peer went quiet; drop session and re-initiate handshake.
				c.authenticated = false
				c.hostVerified = false
				c.hostChallenge = ""
				auth = false
				digest = 0
				c.clientDigest = 0
				c.lastKeepalive = time.Time{}
				c.authRejectCount = 0
				c.clientChallenge = generateChallenge(c.cfg.HostPassword)
				c.expectedHostDig = ComputeDigest(c.clientChallenge, c.cfg.HostPassword)
				c.lastErr = "peer timeout; re-authenticating"
				timedOut = true
				flagCB = c.onHostFlags
			}
			remoteAddr := c.remoteAddr
			c.mu.Unlock()

			if timedOut {
				log.Printf("voter %s: peer timeout (>%v without RX); dropping session and re-authenticating", remoteAddr, peerTimeout)
				c.clock.Reset()
				disconnectedSince = now
				if flagCB != nil {
					flagCB(false, 0)
				}
				if c.hasAlt {
					c.switchOrRefreshHost(true)
				}
			}

			if auth {
				disconnectedSince = now
			} else if c.hasAlt && now.Sub(disconnectedSince) >= altFailoverInterval {
				disconnectedSince = now
				c.switchOrRefreshHost(true)
			}

			if now.Sub(lastDNSCheck) >= dnsRefreshInterval {
				lastDNSCheck = now
				c.switchOrRefreshHost(false)
			}

			if !auth {
				if lastRetry.IsZero() || now.Sub(lastRetry) >= authRetryInterval {
					if err := c.sendAuthPacket(0); err == nil {
						lastRetry = now
					}
				}
			} else if lastKA.IsZero() || now.Sub(lastKA) >= keepaliveInterval {
				// Only advances lastKeepalive on successful transmit (RTCM v4.01 pattern).
				_ = c.sendKeepalivePacket(digest)
			}
		}
	}
}

func (c *UDPClient) Status() Status {
	c.mu.RLock()
	gp := c.gpsProv
	bufSamples := int(c.txBufferSamples.Load())
	vMode := "general_purpose"
	votingGated := false
	if !c.cfg.GeneralPurpose {
		vMode = "gps_voting"
		if gp == nil || !gp.IsVotingAllowed() {
			votingGated = true
		}
	}
	st := Status{
		Enabled:         true,
		Paused:          c.paused,
		PauseReason:     c.pauseReason,
		VotingMode:      vMode,
		VotingGated:     votingGated,
		RemoteAddr:      c.remoteAddr,
		UsingAltHost:    c.usingAlt,
		Authenticated:   c.authenticated,
		HostVerified:    c.hostVerified,
		HostFlags:       c.hostFlags,
		DSCP:            c.dscp,
		TxBufferSamples: bufSamples,
		TxBufferMs:      float64(bufSamples) / 8.0,
		TxQueueDepth:    len(c.txCh),
		TxQueuePeak:     int(c.txQueuePeak.Load()),
		PacketsSent:     c.packetsSent,
		AudioFramesSent: c.audioFramesSent,
		KeepalivesSent:  c.keepalivesSent,
		PingsResponded:  c.pingsResponded,
		PacketsReceived: c.packetsReceived,
		LastRX:          toUTCIfNonZero(c.lastRX),
		LastTX:          toUTCIfNonZero(c.lastTX),
		LastError:       c.lastErr,
	}
	c.mu.RUnlock()
	return st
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

func copyNullTerm(dst []byte, s string) {
	for i := range dst {
		dst[i] = 0
	}
	if len(dst) <= 1 {
		return
	}
	if len(s) >= len(dst) {
		s = s[:len(dst)-1]
	}
	copy(dst, s)
}

func toUTCIfNonZero(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC()
}

func cString(b []byte) string {
	for i, ch := range b {
		if ch == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
