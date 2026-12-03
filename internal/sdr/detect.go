package sdr

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DetectedDevice describes a locally attached RTL-SDR USB dongle discovered on demand.
type DetectedDevice struct {
	Index        int    `json:"index"`
	Manufacturer string `json:"manufacturer,omitempty"`
	Product      string `json:"product,omitempty"`
	Serial       string `json:"serial,omitempty"`
	VIDPID       string `json:"vid_pid,omitempty"`
	Label        string `json:"label"`
}

// DetectResult contains the discovered RTL-SDR devices and the non-intrusive probe method used.
type DetectResult struct {
	Devices []DetectedDevice `json:"devices"`
	Method  string           `json:"method"`
	Note    string           `json:"note,omitempty"`
}

// Known librtlsdr USB VID:PID pairs (lowercase hex).
var knownRTLSDRVIDPIDs = map[string]bool{
	"0bda:2832": true, // Generic RTL2832U
	"0bda:2838": true, // Generic RTL2832U OEM / RTL-SDR Blog V3/V4 / Nooelec NESDR
	"0ccd:00a9": true, // Terratec Cinergy T Stick Black
	"0ccd:00b3": true, // Terratec NOXON DAB/DAB+
	"0ccd:00d3": true, // Terratec Cinergy T Stick RC
	"0ccd:00d7": true, // Terratec T Stick PLUS
	"0ccd:00e0": true, // Terratec NOXON DAB/DAB+ rev 2
	"185b:0620": true, // Compro Videomate U620F
	"185b:0650": true, // Compro Videomate U650F
	"185b:0680": true, // Compro Videomate U680F
	"1f4d:b803": true, // GTek T803
	"1f4d:c803": true, // Lifeview LV5TDeluxe
	"1f4d:d286": true, // MyGica TD312
	"1f4d:d803": true, // PROlectrix DV107669
	"1b80:d3a4": true, // Twintech UT-40
	"1b80:d3a8": true, // ASUS U3100MINI_PLUS_V2
	"1d19:1101": true, // Dexatek DK DVB-T Dongle
	"1d19:1102": true, // Dexatek DK DVB-T Dongle (Logilink VG0002A)
	"1d19:1103": true, // Dexatek Technology Ltd. DK 5217
	"1d19:1104": true, // MSI DigiVox Micro HD
	"0413:6680": true, // DigitalNow Quad DVB-T
	"0413:6f0f": true, // Leadtek WinFast DTV Dongle mini D
	"0458:707f": true, // Genius TVGo DVB-T03
	"15f4:0131": true, // HanfTek DAB+FM+DVB-T
	"15f4:0133": true, // Astrometa DVB-T/T2/C
	"1209:2832": true, // RTL-SDR community VID:PID
}

// DetectLocalRTLSDRs discovers locally attached RTL-SDR USB dongles on demand.
// When streamActive is true, it NEVER invokes libusb/rtl_test so an active SDR stream is
// guaranteed never to be disturbed; on Linux it reads /sys/bus/usb/devices non-intrusively.
func DetectLocalRTLSDRs(ctx context.Context, streamActive bool) DetectResult {
	if !streamActive {
		if devs, ok := detectViaRTLTest(ctx); ok {
			return DetectResult{
				Devices: devs,
				Method:  "rtl_test",
			}
		}
	}
	if runtime.GOOS == "linux" {
		devs := detectViaSysfs("/sys/bus/usb/devices")
		note := ""
		if streamActive {
			note = "Non-intrusive USB sysfs scan (receiver running)"
		}
		return DetectResult{
			Devices: devs,
			Method:  "sysfs",
			Note:    note,
		}
	}
	if streamActive {
		return DetectResult{
			Devices: []DetectedDevice{},
			Method:  "skipped",
			Note:    "Stop receiver briefly to scan USB dongles on this OS",
		}
	}
	return DetectResult{
		Devices: []DetectedDevice{},
		Method:  "none",
		Note:    "rtl_test not found in PATH",
	}
}

var rtlTestLineRe = regexp.MustCompile(`^\s*(\d+):\s*(.+)$`)

func detectViaRTLTest(ctx context.Context) ([]DetectedDevice, bool) {
	binPath, err := resolveHelperBinary("", "rtl_test.exe", "rtl_test")
	if err != nil {
		return nil, false
	}
	tctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()

	cmd := exec.CommandContext(tctx, binPath, "-t")
	hideWindow(cmd)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	_ = cmd.Run() // rtl_test -t may exit non-zero if device 0 has no E4000 tuner; device list is still printed.

	raw := out.String()
	if !strings.Contains(raw, "Found ") && !strings.Contains(raw, "No supported devices") {
		return nil, false
	}
	return parseRTLTestOutput(raw), true
}

func parseRTLTestOutput(raw string) []DetectedDevice {
	var devs []DetectedDevice
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		m := rtlTestLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		idx, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		rest := strings.TrimSpace(m[2])
		// Typical librtlsdr format: "Realtek, RTL2838UHIDIR, SN: 00000001"
		var mfg, prod, serial string
		parts := strings.Split(rest, ",")
		if len(parts) >= 1 {
			mfg = strings.TrimSpace(parts[0])
		}
		if len(parts) >= 2 {
			prod = strings.TrimSpace(parts[1])
		}
		if len(parts) >= 3 {
			s := strings.TrimSpace(parts[2])
			s = strings.TrimPrefix(s, "SN:")
			serial = strings.TrimSpace(s)
		}
		devs = append(devs, DetectedDevice{
			Index:        idx,
			Manufacturer: mfg,
			Product:      prod,
			Serial:       serial,
			Label:        formatDetectedLabel(idx, mfg, prod, serial, ""),
		})
	}
	sort.Slice(devs, func(i, j int) bool { return devs[i].Index < devs[j].Index })
	return devs
}

func detectViaSysfs(baseDir string) []DetectedDevice {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return []DetectedDevice{}
	}
	type rawDev struct {
		path   string
		mfg    string
		prod   string
		serial string
		vidpid string
	}
	var found []rawDev
	for _, e := range entries {
		name := e.Name()
		// Skip USB interface sub-entries (e.g. "1-1.2:1.0") and root hubs without idVendor.
		if strings.Contains(name, ":") {
			continue
		}
		dir := filepath.Join(baseDir, name)
		vid := readTrimmedFile(filepath.Join(dir, "idVendor"))
		pid := readTrimmedFile(filepath.Join(dir, "idProduct"))
		if vid == "" || pid == "" {
			continue
		}
		vp := strings.ToLower(vid + ":" + pid)
		if !knownRTLSDRVIDPIDs[vp] {
			continue
		}
		found = append(found, rawDev{
			path:   name,
			mfg:    readTrimmedFile(filepath.Join(dir, "manufacturer")),
			prod:   readTrimmedFile(filepath.Join(dir, "product")),
			serial: readTrimmedFile(filepath.Join(dir, "serial")),
			vidpid: vp,
		})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].path < found[j].path })
	devs := make([]DetectedDevice, 0, len(found))
	for i, d := range found {
		devs = append(devs, DetectedDevice{
			Index:        i,
			Manufacturer: d.mfg,
			Product:      d.prod,
			Serial:       d.serial,
			VIDPID:       d.vidpid,
			Label:        formatDetectedLabel(i, d.mfg, d.prod, d.serial, d.vidpid),
		})
	}
	return devs
}

func readTrimmedFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func formatDetectedLabel(idx int, mfg, prod, serial, vidpid string) string {
	name := strings.TrimSpace(strings.TrimSpace(mfg) + " " + strings.TrimSpace(prod))
	if name == "" {
		if vidpid != "" {
			name = "RTL-SDR (" + vidpid + ")"
		} else {
			name = "RTL-SDR USB"
		}
	}
	if serial != "" {
		return fmt.Sprintf("#%d — %s (SN: %s)", idx, name, serial)
	}
	return fmt.Sprintf("#%d — %s", idx, name)
}
