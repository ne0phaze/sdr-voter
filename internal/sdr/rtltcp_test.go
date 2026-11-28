package sdr_test

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/sdr"
)

func TestRTLTCPClientHandshakeCommandsAndIQ(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	type cmd struct {
		op    byte
		param uint32
	}
	cmdsCh := make(chan []cmd, 1)

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		// Send 12-byte RTL0 dongle header.
		var hdr [12]byte
		copy(hdr[0:4], "RTL0")
		binary.BigEndian.PutUint32(hdr[4:8], 5)   // R820T
		binary.BigEndian.PutUint32(hdr[8:12], 29) // gain steps
		_, _ = conn.Write(hdr[:])

		// Expect 6 commands (sample_rate, freq, ppm, agc=0, gain_mode=1, gain=320).
		var got []cmd
		var pkt [5]byte
		for i := 0; i < 6; i++ {
			if _, err := io.ReadFull(conn, pkt[:]); err != nil {
				break
			}
			got = append(got, cmd{op: pkt[0], param: binary.BigEndian.Uint32(pkt[1:5])})
		}
		cmdsCh <- got

		// Stream 4 known cu8 IQ samples: (255,0), (0,255), (128,128), (127,128)
		iq := []byte{255, 0, 0, 255, 128, 128, 127, 128}
		_, _ = conn.Write(iq)
	}()

	cfg := config.Default().SDR
	cfg.Backend = "rtl_tcp"
	cfg.RTLTCPAddr = ln.Addr().String()
	cfg.FrequencyHz = 146520000
	cfg.SampleRateHz = 240000
	cfg.GainDB = 32.0
	cfg.PPM = -2

	src, err := sdr.NewRTLTCPSource(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewRTLTCPSource: %v", err)
	}
	defer src.Close()

	if src.Info().TunerType != 5 || src.Info().GainCount != 29 {
		t.Fatalf("unexpected rtl_tcp header info: %+v", src.Info())
	}

	buf := make([]complex64, 4)
	n, err := src.ReadIQ(buf)
	if err != nil || n != 4 {
		t.Fatalf("ReadIQ: n=%d err=%v", n, err)
	}
	if real(buf[0]) < 0.99 || imag(buf[0]) > -0.99 {
		t.Fatalf("unexpected first IQ sample: %v", buf[0])
	}

	gotCmds := <-cmdsCh
	if len(gotCmds) != 6 {
		t.Fatalf("expected 6 rtl_tcp commands, got %d", len(gotCmds))
	}
	if gotCmds[0].op != 0x02 || gotCmds[0].param != 240000 {
		t.Fatalf("unexpected sample rate cmd: %+v", gotCmds[0])
	}
	if gotCmds[1].op != 0x01 || gotCmds[1].param != uint32(146520000-cfg.OffsetHz) {
		t.Fatalf("unexpected freq cmd: %+v (expected %d)", gotCmds[1], 146520000-cfg.OffsetHz)
	}
	if gotCmds[5].op != 0x04 || gotCmds[5].param != 320 {
		t.Fatalf("unexpected gain cmd: %+v", gotCmds[5])
	}
}

func TestFileSourceCU8(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.cu8")
	if err := os.WriteFile(path, []byte{255, 0, 0, 255}, 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	cfg := config.Default().SDR
	cfg.Backend = "file"
	cfg.FilePath = path
	cfg.FileFormat = "cu8"
	cfg.FileLoop = false

	src, err := sdr.NewFileSource(cfg, false)
	if err != nil {
		t.Fatalf("NewFileSource: %v", err)
	}
	defer src.Close()

	buf := make([]complex64, 2)
	n, err := src.ReadIQ(buf)
	if err != nil || n != 2 {
		t.Fatalf("ReadIQ: n=%d err=%v", n, err)
	}
	if real(buf[0]) < 0.99 || imag(buf[1]) < 0.99 {
		t.Fatalf("unexpected decoded IQ: %v", buf)
	}
}
