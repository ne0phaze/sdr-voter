//go:build !linux && !windows

package gps

import (
	"fmt"
	"io"
	"os"
)

func detectWindowsSerialPorts() []SerialDeviceInfo {
	return nil
}

// OpenSerial opens a serial device on non-Linux/non-Windows platforms.
func OpenSerial(path string, _ int) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open serial %s: %w", path, err)
	}
	return f, nil
}
