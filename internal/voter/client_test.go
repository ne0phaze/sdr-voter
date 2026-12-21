package voter

import (
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/timing"
)

func TestUDPClientCHAPHandshakeAndAudioStream(t *testing.T) {
	srvAddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	srvConn, err := net.ListenUDP("udp", srvAddr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer srvConn.Close()

	const (
		hostChallenge  = "987654321"
		hostPassword   = "hostsecret"
		clientPassword = "clientsecret"
	)
	expectedClientDigest := ComputeDigest(hostChallenge, clientPassword)

	audioReceived := make(chan []byte, 1)
	go func() {
		buf := make([]byte, 512)
		for {
			_ = srvConn.SetReadDeadline(time.Now().Add(3 * time.Second))
			n, peer, err := srvConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < HeaderSize {
				continue
			}
			clientChallenge := cString(buf[8:18])
			digest := binary.BigEndian.Uint32(buf[18:22])
			ptype := binary.BigEndian.Uint16(buf[22:24])

			if ptype == PayloadAuthFlags && digest == 0 {
				// Real AllStarLink chan_voter always sends flags == 0 on its initial
				// challenge packet before identifying the client by its digest.
				var resp [authPacketSize]byte
				copy(resp[8:17], hostChallenge)
				binary.BigEndian.PutUint32(resp[18:22], ComputeDigest(clientChallenge, hostPassword))
				binary.BigEndian.PutUint16(resp[22:24], PayloadAuthFlags)
				resp[24] = 0
				_, _ = srvConn.WriteToUDP(resp[:], peer)
				continue
			}
			if ptype == PayloadAuthFlags && digest == expectedClientDigest {
				// Follow-up auth/config packet with populated host flags.
				var resp [authPacketSize]byte
				copy(resp[8:17], hostChallenge)
				binary.BigEndian.PutUint32(resp[18:22], ComputeDigest(clientChallenge, hostPassword))
				binary.BigEndian.PutUint16(resp[22:24], PayloadAuthFlags)
				resp[24] = FlagGeneralPurpose
				_, _ = srvConn.WriteToUDP(resp[:], peer)
				continue
			}
			if ptype == PayloadMulawRSSI && digest == expectedClientDigest {
				pkt := make([]byte, n)
				copy(pkt, buf[:n])
				audioReceived <- pkt
				return
			}
		}
	}()

	port := srvConn.LocalAddr().(*net.UDPAddr).Port
	cfg := config.VoterConfig{
		Enabled:        true,
		Host:           "127.0.0.1",
		Port:           port,
		ClientPassword: clientPassword,
		HostPassword:   hostPassword,
		GeneralPurpose: true,
	}

	client, err := NewUDPClient(cfg, timing.NewGeneralPurposeClock())
	if err != nil {
		t.Fatalf("NewUDPClient: %v", err)
	}
	defer client.Close()

	// Wait for CHAP handshake to complete.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if client.Status().Authenticated {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	st := client.Status()
	if !st.Authenticated || !st.HostVerified {
		t.Fatalf("expected authenticated & host-verified client, got %+v", st)
	}

	// Send one Payload Type 1 frame (RSSI + 160 bytes mu-law).
	var f Frame
	f.RSSI = 210
	for i := range f.Mulaw {
		f.Mulaw[i] = byte(i)
	}
	if err := client.SendAudioFrame(f); err != nil {
		t.Fatalf("SendAudioFrame: %v", err)
	}

	select {
	case pkt := <-audioReceived:
		if len(pkt) != mulawPacketSize {
			t.Fatalf("expected %d-byte Payload Type 1 packet, got %d", mulawPacketSize, len(pkt))
		}
		if pkt[24] != 210 {
			t.Fatalf("expected RSSI=210 at octet 24, got %d", pkt[24])
		}
		if pkt[25] != 0 || pkt[184] != 159 {
			t.Fatalf("unexpected mu-law payload boundary bytes: first=%d last=%d", pkt[25], pkt[184])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Payload Type 1 audio frame at mock chan_voter server")
	}
}

func TestUDPClientPacesBurstFramesAt20ms(t *testing.T) {
	srvAddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	srvConn, err := net.ListenUDP("udp", srvAddr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer srvConn.Close()

	const (
		hostChallenge  = "123456789"
		clientPassword = "secret"
	)
	expectedDigest := ComputeDigest(hostChallenge, clientPassword)

	rxTimes := make(chan time.Time, 8)
	go func() {
		buf := make([]byte, 512)
		for {
			_ = srvConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, peer, err := srvConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < HeaderSize {
				continue
			}
			ptype := binary.BigEndian.Uint16(buf[22:24])
			digest := binary.BigEndian.Uint32(buf[18:22])
			if ptype == PayloadAuthFlags && digest == 0 {
				var resp [authPacketSize]byte
				copy(resp[8:17], hostChallenge)
				binary.BigEndian.PutUint16(resp[22:24], PayloadAuthFlags)
				resp[24] = FlagGeneralPurpose
				_, _ = srvConn.WriteToUDP(resp[:], peer)
				continue
			}
			if ptype == PayloadMulawRSSI && digest == expectedDigest {
				rxTimes <- time.Now()
			}
		}
	}()

	cfg := config.VoterConfig{
		Enabled:        true,
		Host:           "127.0.0.1",
		Port:           srvConn.LocalAddr().(*net.UDPAddr).Port,
		ClientPassword: clientPassword,
		GeneralPurpose: true,
	}
	client, err := NewUDPClient(cfg, timing.NewGeneralPurposeClock())
	if err != nil {
		t.Fatalf("NewUDPClient: %v", err)
	}
	defer client.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !client.Status().Authenticated {
		time.Sleep(10 * time.Millisecond)
	}
	if !client.Status().Authenticated {
		t.Fatal("client did not authenticate")
	}

	// Enqueue 4 frames instantaneously (simulating a burst from rtl_tcp).
	for i := 0; i < 4; i++ {
		var f Frame
		f.RSSI = 200
		_ = client.SendAudioFrame(f)
	}

	var got []time.Time
	for i := 0; i < 4; i++ {
		select {
		case ts := <-rxTimes:
			got = append(got, ts)
		case <-time.After(1 * time.Second):
			t.Fatalf("only received %d/4 paced frames", len(got))
		}
	}
	span := got[3].Sub(got[0])
	if span < 45*time.Millisecond {
		t.Fatalf("expected 4 burst frames to be paced over ~60 ms, got %v", span)
	}
}

func TestUDPClientPingResponderAndType2KeepaliveWithGPS(t *testing.T) {
	srvAddr, err := net.ResolveUDPAddr("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	srvConn, err := net.ListenUDP("udp4", srvAddr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer srvConn.Close()

	const (
		hostChallenge  = "555444333"
		hostPassword   = "hostpw"
		clientPassword = "clipw"
	)
	expectedClientDigest := ComputeDigest(hostChallenge, clientPassword)

	pingEchoed := make(chan []byte, 1)
	gpsKeepalive := make(chan []byte, 1)
	pingSent := false

	go func() {
		buf := make([]byte, 512)
		for {
			_ = srvConn.SetReadDeadline(time.Now().Add(4 * time.Second))
			n, peer, err := srvConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < HeaderSize {
				continue
			}
			cliChall := cString(buf[8:18])
			digest := binary.BigEndian.Uint32(buf[18:22])
			ptype := binary.BigEndian.Uint16(buf[22:24])
			hostDig := ComputeDigest(cliChall, hostPassword)

			if ptype == PayloadAuthFlags && digest == 0 {
				// Initial host challenge packet carries flags == 0 in real chan_voter.
				var resp [authPacketSize]byte
				copy(resp[8:17], hostChallenge)
				binary.BigEndian.PutUint32(resp[18:22], hostDig)
				binary.BigEndian.PutUint16(resp[22:24], PayloadAuthFlags)
				resp[24] = 0
				_, _ = srvConn.WriteToUDP(resp[:], peer)
				continue
			}
			if ptype == PayloadAuthFlags && digest == expectedClientDigest && !pingSent {
				pingSent = true
				// Send follow-up auth/config packet with real host flags (as chan_voter does).
				var ack [authPacketSize]byte
				copy(ack[8:17], hostChallenge)
				binary.BigEndian.PutUint32(ack[18:22], hostDig)
				binary.BigEndian.PutUint16(ack[22:24], PayloadAuthFlags)
				ack[24] = FlagGeneralPurpose | FlagFlatAudio
				_, _ = srvConn.WriteToUDP(ack[:], peer)
				// Send a Payload Type 5 PING packet to the authenticated client.
				payload := []byte("voter-ping-test-payload-12345")
				pkt := make([]byte, HeaderSize+len(payload))
				copy(pkt[8:17], hostChallenge)
				binary.BigEndian.PutUint32(pkt[18:22], hostDig)
				binary.BigEndian.PutUint16(pkt[22:24], PayloadPing)
				copy(pkt[HeaderSize:], payload)
				_, _ = srvConn.WriteToUDP(pkt, peer)
				continue
			}
			if ptype == PayloadPing && digest == expectedClientDigest {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				select {
				case pingEchoed <- cp:
				default:
				}
			}
			if ptype == PayloadGPSInfo && digest == expectedClientDigest {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				select {
				case gpsKeepalive <- cp:
				default:
				}
			}
		}
	}()

	var flagEvents []uint8
	flagCh := make(chan uint8, 4)
	cfg := config.VoterConfig{
		Enabled:         true,
		Host:            "127.0.0.1",
		Port:            srvConn.LocalAddr().(*net.UDPAddr).Port,
		ClientPassword:  clientPassword,
		HostPassword:    hostPassword,
		GeneralPurpose:  true,
		FollowHostFlags: true,
		DSCP:            48,
		GPSLat:          "4807.04N",
		GPSLon:          "01131.00E",
		GPSElev:         "545.4",
	}
	client, err := NewUDPClient(cfg, timing.NewGeneralPurposeClock())
	if err != nil {
		t.Fatalf("NewUDPClient: %v", err)
	}
	defer client.Close()
	client.SetHostFlagsCallback(func(connected bool, flags uint8) {
		if connected {
			select {
			case flagCh <- flags:
			default:
			}
		}
	})

	// Wait for the follow-up auth/config packet carrying FlagFlatAudio (after initial flags == 0).
	flagDeadline := time.After(2 * time.Second)
	gotFlatAudio := false
	for !gotFlatAudio {
		select {
		case fl := <-flagCh:
			flagEvents = append(flagEvents, fl)
			if fl&FlagFlatAudio != 0 {
				gotFlatAudio = true
			}
		case <-flagDeadline:
			t.Fatalf("timed out waiting for FlagFlatAudio via callback, got %v", flagEvents)
		}
	}

	select {
	case pkt := <-pingEchoed:
		gotPayload := string(pkt[HeaderSize:])
		if gotPayload != "voter-ping-test-payload-12345" {
			t.Fatalf("unexpected PING echo payload: %q", gotPayload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Payload Type 5 PING echo")
	}

	select {
	case pkt := <-gpsKeepalive:
		if len(pkt) != gpsPacketSize {
			t.Fatalf("expected %d-byte Payload Type 2 GPS keepalive, got %d", gpsPacketSize, len(pkt))
		}
		if lat := cString(pkt[24:33]); lat != "4807.04N" {
			t.Fatalf("unexpected GPS lat field: %q", lat)
		}
		if lon := cString(pkt[33:43]); lon != "01131.00E" {
			t.Fatalf("unexpected GPS lon field: %q", lon)
		}
		if elev := cString(pkt[43:50]); elev != "545.4" {
			t.Fatalf("unexpected GPS elev field: %q", elev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Payload Type 2 keep-alive")
	}

	var st Status
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		st = client.Status()
		if st.PingsResponded >= 1 && st.KeepalivesSent >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st.PingsResponded < 1 || st.KeepalivesSent < 1 {
		t.Fatalf("expected PingsResponded>=1 and KeepalivesSent>=1, got %+v", st)
	}
}

func TestUDPClientHostChallengeRotationResetsClock(t *testing.T) {
	srvAddr, err := net.ResolveUDPAddr("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	srvConn, err := net.ListenUDP("udp4", srvAddr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer srvConn.Close()

	const (
		hostChall1     = "111111111"
		hostChall2     = "222222222"
		hostPassword   = "hostpw"
		clientPassword = "clipw"
	)
	dig1 := ComputeDigest(hostChall1, clientPassword)
	dig2 := ComputeDigest(hostChall2, clientPassword)

	reauthDone := make(chan struct{}, 1)
	rotated := false

	go func() {
		buf := make([]byte, 512)
		for {
			_ = srvConn.SetReadDeadline(time.Now().Add(3 * time.Second))
			n, peer, err := srvConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < HeaderSize {
				continue
			}
			cliChall := cString(buf[8:18])
			digest := binary.BigEndian.Uint32(buf[18:22])
			ptype := binary.BigEndian.Uint16(buf[22:24])
			hostDig := ComputeDigest(cliChall, hostPassword)

			if ptype == PayloadAuthFlags && digest == 0 && !rotated {
				var resp [authPacketSize]byte
				copy(resp[8:17], hostChall1)
				binary.BigEndian.PutUint32(resp[18:22], hostDig)
				binary.BigEndian.PutUint16(resp[22:24], PayloadAuthFlags)
				resp[24] = FlagGeneralPurpose
				_, _ = srvConn.WriteToUDP(resp[:], peer)
				continue
			}
			if ptype == PayloadAuthFlags && digest == dig1 && !rotated {
				// Simulate host restart with a brand new challenge!
				rotated = true
				var resp [authPacketSize]byte
				copy(resp[8:17], hostChall2)
				binary.BigEndian.PutUint32(resp[18:22], hostDig)
				binary.BigEndian.PutUint16(resp[22:24], PayloadAuthFlags)
				resp[24] = FlagGeneralPurpose
				_, _ = srvConn.WriteToUDP(resp[:], peer)
				continue
			}
			if ptype == PayloadAuthFlags && digest == dig2 {
				select {
				case reauthDone <- struct{}{}:
				default:
				}
				return
			}
		}
	}()

	clk := timing.NewGeneralPurposeClock()
	for i := 0; i < 50; i++ {
		clk.TickFrame()
	}

	cfg := config.VoterConfig{
		Enabled:        true,
		Host:           "127.0.0.1",
		Port:           srvConn.LocalAddr().(*net.UDPAddr).Port,
		ClientPassword: clientPassword,
		HostPassword:   hostPassword,
		GeneralPurpose: true,
	}
	client, err := NewUDPClient(cfg, clk)
	if err != nil {
		t.Fatalf("NewUDPClient: %v", err)
	}
	defer client.Close()

	select {
	case <-reauthDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client to re-authenticate after host challenge rotation")
	}

	// Clock must have been reset to 0 on challenge rotation (next tick == 1).
	if ts := clk.TickFrame(); ts.FracOrSeq != 1 {
		t.Fatalf("expected GeneralPurposeClock reset to 0 on re-auth (next seq=1), got %d", ts.FracOrSeq)
	}
}

func TestUDPClientRTCMTxBufferDelaysTalkspurt(t *testing.T) {
	srvAddr, err := net.ResolveUDPAddr("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	srvConn, err := net.ListenUDP("udp4", srvAddr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer srvConn.Close()

	const (
		hostChallenge  = "777888999"
		clientPassword = "secret"
	)
	expectedDigest := ComputeDigest(hostChallenge, clientPassword)

	rxTimes := make(chan time.Time, 4)
	go func() {
		buf := make([]byte, 512)
		for {
			_ = srvConn.SetReadDeadline(time.Now().Add(3 * time.Second))
			n, peer, err := srvConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < HeaderSize {
				continue
			}
			ptype := binary.BigEndian.Uint16(buf[22:24])
			digest := binary.BigEndian.Uint32(buf[18:22])
			if ptype == PayloadAuthFlags && digest == 0 {
				var resp [authPacketSize]byte
				copy(resp[8:17], hostChallenge)
				binary.BigEndian.PutUint16(resp[22:24], PayloadAuthFlags)
				resp[24] = 0
				_, _ = srvConn.WriteToUDP(resp[:], peer)
				continue
			}
			if ptype == PayloadAuthFlags && digest == expectedDigest {
				var ack [authPacketSize]byte
				copy(ack[8:17], hostChallenge)
				binary.BigEndian.PutUint16(ack[22:24], PayloadAuthFlags)
				ack[24] = FlagGeneralPurpose
				_, _ = srvConn.WriteToUDP(ack[:], peer)
				continue
			}
			if ptype == PayloadMulawRSSI && digest == expectedDigest {
				rxTimes <- time.Now()
			}
		}
	}()

	// 800 samples @ 8 kHz = 100 ms RTCM-style outbound audio buffer delay.
	cfg := config.VoterConfig{
		Enabled:         true,
		Host:            "127.0.0.1",
		Port:            srvConn.LocalAddr().(*net.UDPAddr).Port,
		ClientPassword:  clientPassword,
		GeneralPurpose:  true,
		TxBufferSamples: 800,
	}
	client, err := NewUDPClient(cfg, timing.NewGeneralPurposeClock())
	if err != nil {
		t.Fatalf("NewUDPClient: %v", err)
	}
	defer client.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !client.Status().Authenticated {
		time.Sleep(10 * time.Millisecond)
	}
	if !client.Status().Authenticated {
		t.Fatal("client did not authenticate")
	}
	if st := client.Status(); st.TxBufferSamples != 800 || st.TxBufferMs != 100.0 {
		t.Fatalf("expected TxBufferSamples=800 (100ms), got %+v", st)
	}

	sentAt := time.Now()
	var f Frame
	f.RSSI = 180
	_ = client.SendAudioFrame(f)

	select {
	case gotAt := <-rxTimes:
		delay := gotAt.Sub(sentAt)
		if delay < 80*time.Millisecond || delay > 300*time.Millisecond {
			t.Fatalf("expected ~100 ms RTCM buffer delay for 800 samples, got %v", delay)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for buffered audio frame")
	}
}

func TestUDPClientReauthenticatesOnSameChallengeZeroFlagsRechallenge(t *testing.T) {
	srvAddr, err := net.ResolveUDPAddr("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	srvConn, err := net.ListenUDP("udp4", srvAddr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer srvConn.Close()

	const (
		hostChallenge  = "842794092"
		hostPassword   = "hostpw"
		clientPassword = "clipw"
	)
	expectedDigest := ComputeDigest(hostChallenge, clientPassword)

	reauthCount := 0
	reauthOK := make(chan struct{}, 1)
	droppedOnce := false

	go func() {
		buf := make([]byte, 512)
		for {
			_ = srvConn.SetReadDeadline(time.Now().Add(4 * time.Second))
			n, peer, err := srvConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < HeaderSize {
				continue
			}
			cliChall := cString(buf[8:18])
			digest := binary.BigEndian.Uint32(buf[18:22])
			ptype := binary.BigEndian.Uint16(buf[22:24])
			hostDig := ComputeDigest(cliChall, hostPassword)

			if ptype == PayloadAuthFlags && digest == 0 {
				var resp [authPacketSize]byte
				copy(resp[8:17], hostChallenge)
				binary.BigEndian.PutUint32(resp[18:22], hostDig)
				binary.BigEndian.PutUint16(resp[22:24], PayloadAuthFlags)
				resp[24] = 0
				_, _ = srvConn.WriteToUDP(resp[:], peer)
				continue
			}
			if ptype == PayloadAuthFlags && digest == expectedDigest {
				reauthCount++
				var ack [authPacketSize]byte
				copy(ack[8:17], hostChallenge)
				binary.BigEndian.PutUint32(ack[18:22], hostDig)
				binary.BigEndian.PutUint16(ack[22:24], PayloadAuthFlags)
				ack[24] = FlagGeneralPurpose
				_, _ = srvConn.WriteToUDP(ack[:], peer)
				if reauthCount >= 2 {
					select {
					case reauthOK <- struct{}{}:
					default:
					}
					return
				}
				continue
			}
			// Simulate chan_voter dropping client on timeout/reload and replying to a keepalive
			// with Payload Type 0, flags=0 using the SAME hostChallenge.
			if ptype == PayloadGPSInfo && digest == expectedDigest && !droppedOnce {
				droppedOnce = true
				var rechall [authPacketSize]byte
				copy(rechall[8:17], hostChallenge)
				binary.BigEndian.PutUint32(rechall[18:22], hostDig)
				binary.BigEndian.PutUint16(rechall[22:24], PayloadAuthFlags)
				rechall[24] = 0
				_, _ = srvConn.WriteToUDP(rechall[:], peer)
			}
		}
	}()

	cfg := config.VoterConfig{
		Enabled:        true,
		Host:           "127.0.0.1",
		Port:           srvConn.LocalAddr().(*net.UDPAddr).Port,
		ClientPassword: clientPassword,
		HostPassword:   hostPassword,
		GeneralPurpose: true,
	}
	client, err := NewUDPClient(cfg, timing.NewGeneralPurposeClock())
	if err != nil {
		t.Fatalf("NewUDPClient: %v", err)
	}
	defer client.Close()

	select {
	case <-reauthOK:
	case <-time.After(3 * time.Second):
		t.Fatal("client failed to re-authenticate after host sent flags=0 re-challenge with same hostChallenge")
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) && !client.Status().Authenticated {
		time.Sleep(10 * time.Millisecond)
	}
	if !client.Status().Authenticated {
		t.Fatalf("expected client authenticated after re-challenge recovery, got %+v", client.Status())
	}
}

func TestUDPClientDoesNotReportAuthenticatedWhenHostRejectsWithZeroFlags(t *testing.T) {
	srvAddr, err := net.ResolveUDPAddr("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	srvConn, err := net.ListenUDP("udp4", srvAddr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer srvConn.Close()

	const (
		hostChallenge = "842794092"
		hostPassword  = "hostpw"
	)

	go func() {
		buf := make([]byte, 512)
		for {
			_ = srvConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, peer, err := srvConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < HeaderSize {
				continue
			}
			cliChall := cString(buf[8:18])
			hostDig := ComputeDigest(cliChall, hostPassword)
			// Simulate client disabled in voter.conf: host always replies Type 0, flags=0.
			var resp [authPacketSize]byte
			copy(resp[8:17], hostChallenge)
			binary.BigEndian.PutUint32(resp[18:22], hostDig)
			binary.BigEndian.PutUint16(resp[22:24], PayloadAuthFlags)
			resp[24] = 0
			_, _ = srvConn.WriteToUDP(resp[:], peer)
		}
	}()

	cfg := config.VoterConfig{
		Enabled:        true,
		Host:           "127.0.0.1",
		Port:           srvConn.LocalAddr().(*net.UDPAddr).Port,
		ClientPassword: "disabled-client-pass",
		HostPassword:   hostPassword,
		GeneralPurpose: true,
	}
	client, err := NewUDPClient(cfg, timing.NewGeneralPurposeClock())
	if err != nil {
		t.Fatalf("NewUDPClient: %v", err)
	}
	defer client.Close()

	time.Sleep(1200 * time.Millisecond)
	st := client.Status()
	if st.Authenticated {
		t.Fatalf("client falsely reported Authenticated=true while host only sent flags=0 challenges: %+v", st)
	}
}

func TestUDPClientPauseStopsAuthAndResumeReauthenticates(t *testing.T) {
	srvAddr, err := net.ResolveUDPAddr("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	srvConn, err := net.ListenUDP("udp4", srvAddr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer srvConn.Close()

	const (
		hostChallenge  = "424242424"
		hostPassword   = "hostpw"
		clientPassword = "clipw"
	)
	expectedDigest := ComputeDigest(hostChallenge, clientPassword)

	pktCh := make(chan uint16, 32)
	go func() {
		buf := make([]byte, 512)
		for {
			_ = srvConn.SetReadDeadline(time.Now().Add(4 * time.Second))
			n, peer, err := srvConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < HeaderSize {
				continue
			}
			cliChall := cString(buf[8:18])
			digest := binary.BigEndian.Uint32(buf[18:22])
			ptype := binary.BigEndian.Uint16(buf[22:24])
			hostDig := ComputeDigest(cliChall, hostPassword)

			select {
			case pktCh <- ptype:
			default:
			}

			if ptype == PayloadAuthFlags && digest == 0 {
				var resp [authPacketSize]byte
				copy(resp[8:17], hostChallenge)
				binary.BigEndian.PutUint32(resp[18:22], hostDig)
				binary.BigEndian.PutUint16(resp[22:24], PayloadAuthFlags)
				resp[24] = 0
				_, _ = srvConn.WriteToUDP(resp[:], peer)
			} else if ptype == PayloadAuthFlags && digest == expectedDigest {
				var ack [authPacketSize]byte
				copy(ack[8:17], hostChallenge)
				binary.BigEndian.PutUint32(ack[18:22], hostDig)
				binary.BigEndian.PutUint16(ack[22:24], PayloadAuthFlags)
				ack[24] = FlagGeneralPurpose
				_, _ = srvConn.WriteToUDP(ack[:], peer)
			}
		}
	}()

	cfg := config.VoterConfig{
		Enabled:        true,
		Host:           "127.0.0.1",
		Port:           srvConn.LocalAddr().(*net.UDPAddr).Port,
		ClientPassword: clientPassword,
		HostPassword:   hostPassword,
		GeneralPurpose: true,
	}
	client, err := NewUDPClient(cfg, timing.NewGeneralPurposeClock())
	if err != nil {
		t.Fatalf("NewUDPClient: %v", err)
	}
	defer client.Close()

	// Wait until initially authenticated.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !client.Status().Authenticated {
		time.Sleep(15 * time.Millisecond)
	}
	if !client.Status().Authenticated {
		t.Fatal("expected initial authentication")
	}

	// Pause voter auth (simulating switch to hardware RTCM).
	client.SetPaused(true, "Hardware RTCM active")
	st := client.Status()
	if !st.Paused || st.Authenticated || st.PauseReason != "Hardware RTCM active" {
		t.Fatalf("expected paused & unauthenticated status, got %+v", st)
	}

	// Drain any packets sent before pause took effect, then verify ZERO packets arrive for 1.5s.
	time.Sleep(100 * time.Millisecond)
	for len(pktCh) > 0 {
		<-pktCh
	}
	select {
	case pt := <-pktCh:
		t.Fatalf("expected zero UDP packets while voter is paused, received payload type %d", pt)
	case <-time.After(1500 * time.Millisecond):
	}

	// Resume voter auth (simulating switch back to SDR Voter) and verify re-authentication.
	client.SetPaused(false, "")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !client.Status().Authenticated {
		time.Sleep(15 * time.Millisecond)
	}
	st = client.Status()
	if st.Paused || !st.Authenticated {
		t.Fatalf("expected resumed & authenticated status, got %+v", st)
	}
}
