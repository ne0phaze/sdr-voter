//go:build !linux

package gps

import (
	"context"
	"fmt"
	"runtime"
	"time"
)

// PPSEvent captures a single 1PPS edge timestamp.
type PPSEvent struct {
	Sequence   uint32
	AssertTime time.Time
	ReceivedAt time.Time
}

// WatchPPS returns an unsupported error on non-Linux operating systems.
func WatchPPS(_ context.Context, device string, _ func(PPSEvent)) error {
	return fmt.Errorf("kernel PPS device %s is only supported on Linux (current OS: %s)", device, runtime.GOOS)
}
