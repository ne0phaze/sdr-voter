package gps

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// SerialDeviceInfo describes a discovered local USB/UART serial device.
type SerialDeviceInfo struct {
	Path  string `json:"path"`
	Label string `json:"label"`
}

// PPSDeviceInfo describes a discovered kernel 1PPS device (/dev/pps*).
type PPSDeviceInfo struct {
	Path  string `json:"path"`
	Label string `json:"label"`
}

// DeviceInventory is returned by GET /api/gps/devices for on-demand UI discovery.
type DeviceInventory struct {
	SerialDevices []SerialDeviceInfo `json:"serial_devices"`
	PPSDevices    []PPSDeviceInfo    `json:"pps_devices"`
	Note          string             `json:"note,omitempty"`
}

// DetectDevices scans local USB/UART serial ports and Linux kernel PPS devices on demand.
func DetectDevices() DeviceInventory {
	inv := DeviceInventory{
		SerialDevices: []SerialDeviceInfo{},
		PPSDevices:    []PPSDeviceInfo{},
	}
	if runtime.GOOS == "windows" {
		inv.SerialDevices = detectWindowsSerialPorts()
		inv.Note = "Windows supports USB/UART COM ports; kernel /dev/pps0 requires Linux."
		return inv
	}

	seen := make(map[string]bool)
	addSerial := func(path, desc string) {
		if path == "" || seen[path] {
			return
		}
		if fi, err := os.Stat(path); err != nil || fi.IsDir() {
			return
		}
		seen[path] = true
		label := path
		if desc != "" {
			label = path + " — " + desc
		}
		inv.SerialDevices = append(inv.SerialDevices, SerialDeviceInfo{Path: path, Label: label})
	}

	// Prefer /dev/serial/by-id symlinks first to get human-readable USB product names.
	byIDMap := make(map[string]string)
	if entries, err := os.ReadDir("/dev/serial/by-id"); err == nil {
		for _, e := range entries {
			full := filepath.Join("/dev/serial/by-id", e.Name())
			if target, err := filepath.EvalSymlinks(full); err == nil {
				byIDMap[target] = strings.ReplaceAll(e.Name(), "_", " ")
			}
		}
	}

	globs := []struct {
		pattern string
		desc    string
	}{
		{"/dev/ttyACM*", "USB CDC Serial"},
		{"/dev/ttyUSB*", "USB-UART Adapter"},
		{"/dev/serial0", "Primary Board UART (GPIO)"},
		{"/dev/serial1", "Secondary Board UART (GPIO)"},
		{"/dev/ttyAMA*", "PL011 Hardware UART (GPIO)"},
		{"/dev/ttyS0", "Hardware UART / Serial0"},
		{"/dev/cu.usb*", "macOS USB Serial"},
	}
	for _, g := range globs {
		matches, _ := filepath.Glob(g.pattern)
		sort.Strings(matches)
		for _, m := range matches {
			desc := g.desc
			if realPath, err := filepath.EvalSymlinks(m); err == nil {
				if name, ok := byIDMap[realPath]; ok {
					desc = name
				}
			}
			if name, ok := byIDMap[m]; ok {
				desc = name
			}
			addSerial(m, desc)
		}
	}

	// Scan Linux kernel PPS devices (/dev/pps0, /dev/pps1, ...)
	ppsMatches, _ := filepath.Glob("/dev/pps*")
	sort.Strings(ppsMatches)
	for _, p := range ppsMatches {
		base := filepath.Base(p)
		desc := "Kernel 1PPS"
		if raw, err := os.ReadFile(filepath.Join("/sys/class/pps", base, "name")); err == nil {
			if name := strings.TrimSpace(string(raw)); name != "" {
				desc = name
			}
		}
		inv.PPSDevices = append(inv.PPSDevices, PPSDeviceInfo{
			Path:  p,
			Label: p + " — " + desc,
		})
	}

	if len(inv.SerialDevices) == 0 && len(inv.PPSDevices) == 0 {
		inv.Note = "No local serial or PPS devices detected. Connect a USB GPS or enable Raspberry Pi UART / pps-gpio."
	}
	return inv
}
