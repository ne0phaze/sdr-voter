//go:build windows

package gps

import (
	"fmt"
	"io"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32            = syscall.NewLazyDLL("kernel32.dll")
	procGetCommState    = kernel32.NewProc("GetCommState")
	procSetCommState    = kernel32.NewProc("SetCommState")
	procSetCommTimeouts = kernel32.NewProc("SetCommTimeouts")
	procQueryDosDeviceW = kernel32.NewProc("QueryDosDeviceW")
)

type winDCB struct {
	DCBlength  uint32
	BaudRate   uint32
	Flags      uint32
	WReserved  uint16
	XonLim     uint16
	XoffLim    uint16
	ByteSize   byte
	Parity     byte
	StopBits   byte
	XonChar    byte
	XoffChar   byte
	ErrorChar  byte
	EofChar    byte
	EvtChar    byte
	WReserved1 uint16
}

type winCommTimeouts struct {
	ReadIntervalTimeout         uint32
	ReadTotalTimeoutMultiplier  uint32
	ReadTotalTimeoutConstant    uint32
	WriteTotalTimeoutMultiplier uint32
	WriteTotalTimeoutConstant   uint32
}

type winSerial struct {
	h syscall.Handle
}

func (w *winSerial) Read(p []byte) (int, error) {
	var done uint32
	if err := syscall.ReadFile(w.h, p, &done, nil); err != nil {
		return 0, err
	}
	return int(done), nil
}

func (w *winSerial) Close() error {
	return syscall.CloseHandle(w.h)
}

// OpenSerial opens a Windows COM port in raw 8N1 mode via kernel32 (no CGO).
func OpenSerial(path string, baud int) (io.ReadCloser, error) {
	if baud <= 0 {
		baud = 9600
	}
	dev := strings.TrimSpace(path)
	if !strings.HasPrefix(dev, `\\.\`) {
		dev = `\\.\` + dev
	}
	p16, err := syscall.UTF16PtrFromString(dev)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p16, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("open serial %s: %w", path, err)
	}

	var dcb winDCB
	dcb.DCBlength = uint32(unsafe.Sizeof(dcb))
	r1, _, e1 := procGetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(&dcb)))
	if r1 == 0 {
		_ = syscall.CloseHandle(h)
		return nil, fmt.Errorf("GetCommState %s: %w", path, e1)
	}
	dcb.BaudRate = uint32(baud)
	dcb.ByteSize = 8
	dcb.Parity = 0   // NOPARITY
	dcb.StopBits = 0 // ONESTOPBIT
	dcb.Flags = 1    // fBinary
	r1, _, e1 = procSetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(&dcb)))
	if r1 == 0 {
		_ = syscall.CloseHandle(h)
		return nil, fmt.Errorf("SetCommState %s: %w", path, e1)
	}

	timeouts := winCommTimeouts{
		ReadIntervalTimeout:        50,
		ReadTotalTimeoutMultiplier: 0,
		ReadTotalTimeoutConstant:   500,
	}
	_, _, _ = procSetCommTimeouts.Call(uintptr(h), uintptr(unsafe.Pointer(&timeouts)))
	return &winSerial{h: h}, nil
}

func detectWindowsSerialPorts() []SerialDeviceInfo {
	var out []SerialDeviceInfo
	buf := make([]uint16, 256)
	for i := 1; i <= 32; i++ {
		name := fmt.Sprintf("COM%d", i)
		p16, err := syscall.UTF16PtrFromString(name)
		if err != nil {
			continue
		}
		r1, _, _ := procQueryDosDeviceW.Call(uintptr(unsafe.Pointer(p16)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if r1 > 0 {
			target := syscall.UTF16ToString(buf[:r1])
			out = append(out, SerialDeviceInfo{
				Path:  name,
				Label: fmt.Sprintf("%s — %s", name, target),
			})
		}
	}
	return out
}
