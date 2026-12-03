//go:build linux

package gps

import (
	"fmt"
	"io"
	"os"
	"syscall"
	"unsafe"
)

func detectWindowsSerialPorts() []SerialDeviceInfo {
	return nil
}

// OpenSerial opens a Linux USB/UART serial device in raw 8N1 mode using pure-Go termios ioctl (no CGO).
func OpenSerial(path string, baud int) (io.ReadCloser, error) {
	if baud <= 0 {
		baud = 9600
	}
	rate, err := linuxBaudRate(baud)
	if err != nil {
		return nil, err
	}

	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open serial %s: %w", path, err)
	}

	var t syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCGETS, uintptr(unsafe.Pointer(&t))); errno != 0 {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("tcgets %s: %w", path, errno)
	}

	// Raw 8N1 input
	t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP |
		syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON | syscall.IXOFF | syscall.IXANY
	t.Oflag &^= syscall.OPOST
	t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	const linuxCBAUD uint32 = 0o010017 // standard Linux termios CBAUD bitmask (amd64/arm64/arm)
	t.Cflag &^= syscall.CSIZE | syscall.PARENB | syscall.CSTOPB | linuxCBAUD
	t.Cflag |= syscall.CS8 | syscall.CREAD | syscall.CLOCAL | rate
	t.Ispeed = rate
	t.Ospeed = rate
	t.Cc[syscall.VMIN] = 0
	t.Cc[syscall.VTIME] = 5 // 500 ms read timeout so cancellation exits promptly

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCSETS, uintptr(unsafe.Pointer(&t))); errno != 0 {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("tcsets %s: %w", path, errno)
	}

	// Switch back to blocking mode now that VTIME timeout is configured.
	if err := syscall.SetNonblock(fd, false); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("set blocking %s: %w", path, err)
	}

	return os.NewFile(uintptr(fd), path), nil
}

func linuxBaudRate(baud int) (uint32, error) {
	switch baud {
	case 4800:
		return syscall.B4800, nil
	case 9600:
		return syscall.B9600, nil
	case 19200:
		return syscall.B19200, nil
	case 38400:
		return syscall.B38400, nil
	case 57600:
		return syscall.B57600, nil
	case 115200:
		return syscall.B115200, nil
	default:
		return 0, fmt.Errorf("unsupported serial baud rate %d (supported: 4800, 9600, 19200, 38400, 57600, 115200)", baud)
	}
}
