//go:build linux

package gps

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// PPSEvent captures a single 1PPS edge timestamp from Linux /dev/pps*.
type PPSEvent struct {
	Sequence   uint32
	AssertTime time.Time // Kernel REALTIME assert timestamp
	ReceivedAt time.Time // Local monotonic receive timestamp
}

// Kernel ABI structs matching <linux/pps.h> across amd64, arm64, and arm EABI.
type ppsKTime struct {
	Sec   int64
	Nsec  int32
	Flags uint32
}

type ppsKInfo struct {
	AssertSequence uint32
	ClearSequence  uint32
	AssertTU       ppsKTime
	ClearTU        ppsKTime
	CurrentMode    int32
	_              int32
}

type ppsFData struct {
	Info    ppsKInfo
	Timeout ppsKTime
}

// PPS_FETCH = _IOWR('p', 0xa4, struct pps_fdata *) — note pointer size per Linux <linux/pps.h>.
var ppsFetchIoctl = (uintptr(3) << 30) | (unsafe.Sizeof(uintptr(0)) << 16) | (uintptr('p') << 8) | uintptr(0xa4)

// WatchPPS streams 1PPS assert edges from a Linux kernel PPS device (e.g. /dev/pps0
// backed by Raspberry Pi pps-gpio or serial DCD pps-ldisc) until ctx is canceled.
func WatchPPS(ctx context.Context, device string, onPulse func(PPSEvent)) error {
	f, err := os.OpenFile(device, os.O_RDWR, 0)
	if err != nil {
		// Fall back to read-only open (some udev rules grant 0444 to /dev/pps0)
		f, err = os.Open(device)
		if err != nil {
			// Try sysfs polling fallback if /sys/class/pps/<dev>/assert is readable
			if sysErr := watchPPSSysfs(ctx, device, onPulse); sysErr == nil {
				return nil
			}
			return fmt.Errorf("open pps %s: %w", device, err)
		}
	}
	defer f.Close()

	var lastSeq uint32
	haveSeq := false
	fd := f.Fd()

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}

		var fdata ppsFData
		fdata.Timeout = ppsKTime{Sec: 0, Nsec: 500_000_000, Flags: 0} // 500 ms timeout
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, ppsFetchIoctl, uintptr(unsafe.Pointer(&fdata)))
		if errno != 0 {
			if errno == syscall.ETIMEDOUT || errno == syscall.EINTR || errno == syscall.EAGAIN {
				continue
			}
			// If ioctl is unsupported on this device, try sysfs fallback before returning error.
			if sysErr := watchPPSSysfs(ctx, device, onPulse); sysErr == nil {
				return nil
			}
			return fmt.Errorf("pps fetch %s: %w", device, errno)
		}

		seq := fdata.Info.AssertSequence
		if seq == 0 || (haveSeq && seq == lastSeq) {
			continue
		}
		haveSeq = true
		lastSeq = seq
		now := time.Now()
		assertTime := time.Unix(fdata.Info.AssertTU.Sec, int64(fdata.Info.AssertTU.Nsec)).UTC()
		onPulse(PPSEvent{
			Sequence:   seq,
			AssertTime: assertTime,
			ReceivedAt: now,
		})
	}
}

func watchPPSSysfs(ctx context.Context, device string, onPulse func(PPSEvent)) error {
	assertPath := filepath.Join("/sys/class/pps", filepath.Base(device), "assert")
	if _, err := os.Stat(assertPath); err != nil {
		return err
	}
	var lastSeq uint32
	haveSeq := false
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			raw, err := os.ReadFile(assertPath)
			if err != nil {
				return err
			}
			ev, ok := parseSysfsPPSAssert(strings.TrimSpace(string(raw)), time.Now())
			if !ok || ev.Sequence == 0 || (haveSeq && ev.Sequence == lastSeq) {
				continue
			}
			haveSeq = true
			lastSeq = ev.Sequence
			onPulse(ev)
		}
	}
}

// parseSysfsPPSAssert parses Linux /sys/class/pps/pps0/assert ("1700000000.000012345#42").
func parseSysfsPPSAssert(line string, now time.Time) (PPSEvent, bool) {
	parts := strings.Split(line, "#")
	if len(parts) != 2 {
		return PPSEvent{}, false
	}
	seq, err := strconv.ParseUint(parts[1], 10, 32)
	if err != nil {
		return PPSEvent{}, false
	}
	tsParts := strings.Split(parts[0], ".")
	if len(tsParts) != 2 {
		return PPSEvent{}, false
	}
	sec, e1 := strconv.ParseInt(tsParts[0], 10, 64)
	nsec, e2 := strconv.ParseInt(tsParts[1], 10, 64)
	if e1 != nil || e2 != nil {
		return PPSEvent{}, false
	}
	return PPSEvent{
		Sequence:   uint32(seq),
		AssertTime: time.Unix(sec, nsec).UTC(),
		ReceivedAt: now,
	}, true
}
