package sdr

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

// RTLSDRSource reads raw IQ from a local RTL-SDR USB dongle while keeping sdr-voter
// 100% pure Go (CGO_ENABLED=0) for effortless cross-compilation.
//
// On Linux/macOS, it streams binary cu8 IQ from `rtl_sdr -`.
// On Windows, upstream `rtl_sdr.exe` leaves stdout in text mode (corrupting 0x0A bytes
// into 0x0D 0x0A), so sdr-voter automatically launches the bundled `rtl_tcp.exe` on an
// ephemeral 127.0.0.1 loopback port and streams bit-exact binary IQ over TCP!
type RTLSDRSource struct {
	deviceIdx  int
	sampleRate int
	offsetHz   int
	blockBytes int
	cmd        *exec.Cmd
	exited     <-chan error
	closeOnce  sync.Once
	stdout     *bufio.Reader
	tcpClient  *RTLTCPSource
	stderr     *lockedBuffer
	rawBuf     []byte
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// rtlSDRBlockSize chooses the lowest stable libusb transfer block (multiple of 16384 bytes)
// for the configured sample rate (~16-34 ms per USB transfer instead of rtl_tcp's fixed 256 KB / 455-546 ms).
func rtlSDRBlockSize(sampleRateHz int) int {
	switch {
	case sampleRateHz <= 320000:
		return 16384 // 34.1 ms @ 240 kSPS, 28.4 ms @ 288 kSPS
	case sampleRateHz <= 1200000:
		return 32768 // 17.1 ms @ 960 kSPS, 15.5 ms @ 1056 kSPS
	default:
		return 65536 // 17.1 ms @ 1920 kSPS
	}
}

func NewRTLSDRSource(ctx context.Context, cfg config.SDRConfig) (*RTLSDRSource, error) {
	if runtime.GOOS == "windows" {
		return newLoopbackRTLTCPSource(ctx, cfg)
	}
	preferred := strings.TrimSpace(cfg.RTLSDRBin)
	explicitTCP := preferred == "rtl_tcp" || strings.HasSuffix(preferred, "/rtl_tcp")
	// On Linux/macOS, prefer direct low-latency `rtl_sdr -b 16384` (~28-34 ms USB blocks at 240-288 kSPS)
	// when LowLatencyUSB is enabled and Smart Auto Gain (which requires rtl_tcp live gain) is not active.
	if cfg.LowLatencyUSB && cfg.GainMode != "smart_auto" && !explicitTCP {
		if _, err := resolveHelperBinary(preferred, "rtl_sdr"); err == nil {
			return newPOSIXRTLSDRSource(ctx, cfg)
		}
	}
	// Otherwise prefer local loopback rtl_tcp for live runtime RF gain control (Smart Auto Gain & calibration).
	if preferred == "" || preferred == "rtl_sdr" || explicitTCP {
		if _, err := resolveHelperBinary("", "rtl_tcp"); err == nil {
			return newLoopbackRTLTCPSource(ctx, cfg)
		}
	}
	return newPOSIXRTLSDRSource(ctx, cfg)
}

func newPOSIXRTLSDRSource(ctx context.Context, cfg config.SDRConfig) (*RTLSDRSource, error) {
	binPath, err := resolveHelperBinary(cfg.RTLSDRBin, "rtl_sdr")
	if err != nil {
		return nil, fmt.Errorf("local RTL-SDR helper not found (%v) — install the 'rtl-sdr' package (e.g. sudo apt install rtl-sdr) or place rtl_sdr next to sdr-voter", err)
	}

	offsetHz := EffectiveOffsetHz(cfg.OffsetHz, cfg.SampleRateHz)
	tunedFreq := cfg.FrequencyHz - int64(offsetHz)
	if tunedFreq < 100000 {
		tunedFreq = cfg.FrequencyHz
		offsetHz = 0
	}

	blockSize := rtlSDRBlockSize(cfg.SampleRateHz)
	args := []string{
		"-d", strconv.Itoa(cfg.DeviceIndex),
		"-f", strconv.FormatInt(tunedFreq, 10),
		"-s", strconv.Itoa(cfg.SampleRateHz),
		"-b", strconv.Itoa(blockSize),
	}
	if cfg.PPM != 0 {
		args = append(args, "-p", strconv.Itoa(cfg.PPM))
	}
	if cfg.GainMode != "hw_agc" && cfg.GainDB >= 0 {
		args = append(args, "-g", strconv.FormatFloat(cfg.GainDB, 'f', 1, 64))
	}
	args = append(args, "-")

	cmd := exec.CommandContext(ctx, binPath, args...)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("rtl_sdr stdout pipe: %w", err)
	}

	stderr := &lockedBuffer{}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", binPath, err)
	}
	exited := make(chan error, 1)
	go func() {
		exited <- cmd.Wait()
	}()
	return &RTLSDRSource{
		deviceIdx:  cfg.DeviceIndex,
		sampleRate: cfg.SampleRateHz,
		offsetHz:   offsetHz,
		blockBytes: blockSize,
		cmd:        cmd,
		exited:     exited,
		stdout:     bufio.NewReaderSize(pipe, blockSize),
		stderr:     stderr,
	}, nil
}

// newLoopbackRTLTCPSource launches rtl_tcp on a free 127.0.0.1 loopback port.
// This avoids upstream Windows rtl_sdr.exe text-mode stdout corruption and enables
// zero-interruption runtime RF gain control on both Windows and Linux.
func newLoopbackRTLTCPSource(ctx context.Context, cfg config.SDRConfig) (*RTLSDRSource, error) {
	preferred := strings.TrimSpace(cfg.RTLSDRBin)
	// If config still has the Linux default "rtl_sdr", prefer rtl_tcp.exe on Windows.
	if strings.EqualFold(preferred, "rtl_sdr") || strings.EqualFold(preferred, "rtl_sdr.exe") {
		preferred = ""
	}
	binPath, err := resolveHelperBinary(preferred, "rtl_tcp.exe", "rtl_tcp")
	if err != nil {
		return nil, fmt.Errorf("rtl_tcp.exe not found next to sdr-voter.exe or in PATH (%v) — extract the full sdr-voter Windows release zip (includes rtl_tcp.exe + rtlsdr.dll) or use Remote rtl_tcp", err)
	}

	// Reserve a free loopback port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("allocate local loopback port for rtl_tcp.exe: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	offsetHz := EffectiveOffsetHz(cfg.OffsetHz, cfg.SampleRateHz)
	tunedFreq := cfg.FrequencyHz - int64(offsetHz)
	if tunedFreq < 100000 {
		tunedFreq = cfg.FrequencyHz
		offsetHz = 0
	}

	args := []string{
		"-a", "127.0.0.1",
		"-p", strconv.Itoa(port),
		"-d", strconv.Itoa(cfg.DeviceIndex),
		"-f", strconv.FormatInt(tunedFreq, 10),
		"-s", strconv.Itoa(cfg.SampleRateHz),
	}
	if cfg.PPM != 0 {
		args = append(args, "-P", strconv.Itoa(cfg.PPM))
	}

	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Dir = filepath.Dir(binPath)
	hideWindow(cmd)
	outBuf := &lockedBuffer{}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", binPath, err)
	}

	exited := make(chan error, 1)
	go func() {
		exited <- cmd.Wait()
	}()

	loopCfg := cfg
	loopCfg.RTLTCPAddr = fmt.Sprintf("127.0.0.1:%d", port)

	deadline := time.Now().Add(4 * time.Second)
	var lastConnErr error
	for time.Now().Before(deadline) {
		select {
		case werr := <-exited:
			detail := formatWindowsRTLError(outBuf.String())
			if detail != "" {
				return nil, fmt.Errorf("local RTL-SDR failed to open: %s", detail)
			}
			return nil, fmt.Errorf("rtl_tcp.exe exited unexpectedly: %v", werr)
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			return nil, ctx.Err()
		default:
		}

		dialCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		client, cerr := NewRTLTCPSource(dialCtx, loopCfg)
		cancel()
		if cerr == nil {
			return &RTLSDRSource{
				deviceIdx:  cfg.DeviceIndex,
				sampleRate: cfg.SampleRateHz,
				offsetHz:   client.TuningOffsetHz(),
				cmd:        cmd,
				exited:     exited,
				tcpClient:  client,
				stderr:     outBuf,
			}, nil
		}
		lastConnErr = cerr
		time.Sleep(100 * time.Millisecond)
	}

	_ = cmd.Process.Kill()
	detail := formatWindowsRTLError(outBuf.String())
	if detail != "" {
		return nil, fmt.Errorf("timed out connecting to local RTL-SDR (%s)", detail)
	}
	return nil, fmt.Errorf("timed out connecting to local rtl_tcp.exe: %w", lastConnErr)
}

func formatWindowsRTLError(raw string) string {
	msg := strings.TrimSpace(raw)
	if msg == "" {
		return ""
	}
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "no supported devices") || strings.Contains(lower, "usb_open error") {
		return msg + " (Hint: verify the RTL-SDR dongle is plugged in and uses the WinUSB driver via Zadig, and close other SDR apps using the dongle.)"
	}
	if strings.Contains(lower, "cb transfer status: 4") || strings.Contains(lower, "cb transfer status: 5") {
		return msg + " (Hint: USB transfer stalled — often caused by strong nearby TX RF coupling into the dongle/USB cable. Lower RF gain, reduce HT power/distance, or add a ferrite choke on the USB cable.)"
	}
	return msg
}

// resolveHelperBinary searches explicit paths, the directory next to the sdr-voter executable,
// the current working directory, and PATH.
func resolveHelperBinary(preferred string, defaults ...string) (string, error) {
	candidates := make([]string, 0, len(defaults)+2)
	if preferred != "" {
		if filepath.IsAbs(preferred) || strings.ContainsAny(preferred, `/\`) {
			if info, err := os.Stat(preferred); err == nil && !info.IsDir() {
				return preferred, nil
			}
			return "", fmt.Errorf("configured path %q does not exist", preferred)
		}
		candidates = append(candidates, preferred)
		if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(preferred), ".exe") {
			candidates = append(candidates, preferred+".exe")
		}
	}
	candidates = append(candidates, defaults...)

	var searchDirs []string
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		searchDirs = append(searchDirs, exeDir, filepath.Join(exeDir, "tools"))
	}
	if cwd, err := os.Getwd(); err == nil {
		searchDirs = append(searchDirs, cwd)
	}

	for _, dir := range searchDirs {
		for _, name := range candidates {
			p := filepath.Join(dir, name)
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				return p, nil
			}
		}
	}

	for _, name := range candidates {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("not found in executable folder or PATH (looked for: %s)", strings.Join(candidates, ", "))
}

func (s *RTLSDRSource) Name() string {
	if s.tcpClient != nil {
		return fmt.Sprintf("rtlsdr:#%d (rtl_tcp)", s.deviceIdx)
	}
	if s.blockBytes > 0 && s.sampleRate > 0 {
		ms := int(float64(s.blockBytes) / float64(s.sampleRate*2) * 1000.0)
		return fmt.Sprintf("rtlsdr:#%d (low-lat %dms)", s.deviceIdx, ms)
	}
	return fmt.Sprintf("rtlsdr:#%d", s.deviceIdx)
}
func (s *RTLSDRSource) SampleRateHz() int   { return s.sampleRate }
func (s *RTLSDRSource) TuningOffsetHz() int { return s.offsetHz }

func (s *RTLSDRSource) SupportsLiveGain() bool {
	return s.tcpClient != nil
}

func (s *RTLSDRSource) SetGainDB(gainDB float64) error {
	if s.tcpClient == nil {
		return fmt.Errorf("live gain adjustment requires rtl_tcp helper")
	}
	return s.tcpClient.SetGainDB(gainDB)
}

func (s *RTLSDRSource) SetHardwareAGC(enabled bool) error {
	if s.tcpClient == nil {
		return fmt.Errorf("live AGC adjustment requires rtl_tcp helper")
	}
	return s.tcpClient.SetHardwareAGC(enabled)
}

func (s *RTLSDRSource) ReadIQ(dst []complex64) (int, error) {
	if s.tcpClient != nil {
		n, err := s.tcpClient.ReadIQ(dst)
		if err != nil {
			if msg := formatWindowsRTLError(s.stderr.String()); msg != "" {
				return 0, fmt.Errorf("local RTL-SDR stream ended (%w): %s", err, msg)
			}
		}
		return n, err
	}

	need := len(dst) * 2
	if len(s.rawBuf) < need {
		s.rawBuf = make([]byte, need)
	}
	nBytes, err := io.ReadFull(s.stdout, s.rawBuf[:need])
	if err != nil {
		msg := strings.TrimSpace(s.stderr.String())
		if msg != "" {
			return 0, fmt.Errorf("rtl_sdr read failed (%w): %s", err, msg)
		}
		return 0, err
	}
	return cu8ToComplex64(s.rawBuf[:nBytes], dst), nil
}

func (s *RTLSDRSource) Close() error {
	s.closeOnce.Do(func() {
		if s.tcpClient != nil {
			_ = s.tcpClient.Close()
		}
		if s.cmd == nil || s.cmd.Process == nil {
			return
		}
		_ = s.cmd.Process.Kill()
		// Wait on the single cmd.Wait() goroutine with a bounded timeout so a stalled
		// Windows WinUSB/libusb IRP can never deadlock engine shutdown or restart.
		if s.exited != nil {
			select {
			case <-s.exited:
			case <-time.After(1500 * time.Millisecond):
			}
		}
	})
	return nil
}
