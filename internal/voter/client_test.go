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
