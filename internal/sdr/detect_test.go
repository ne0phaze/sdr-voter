package sdr

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseRTLTestOutput(t *testing.T) {
	sample := `Found 2 device(s):
  0:  RTLSDRBlog, Blog V4, SN: 00000001
  1:  Realtek, RTL2838UHIDIR, SN: 00000002

Using device 0: Generic RTL2832U OEM
`
	devs := parseRTLTestOutput(sample)
	if len(devs) != 2 {
		t.Fatalf("expected 2 devices, got %d (%+v)", len(devs), devs)
	}
	if devs[0].Index != 0 || devs[0].Manufacturer != "RTLSDRBlog" || devs[0].Product != "Blog V4" || devs[0].Serial != "00000001" {
		t.Fatalf("unexpected device 0: %+v", devs[0])
	}
	if devs[1].Index != 1 || devs[1].Serial != "00000002" {
		t.Fatalf("unexpected device 1: %+v", devs[1])
	}
}

func TestDetectViaSysfsFiltersRTLSDRs(t *testing.T) {
	dir := t.TempDir()
	mkDev := func(name, vid, pid, mfg, prod, sn string) {
		p := filepath.Join(dir, name)
		_ = os.MkdirAll(p, 0o755)
		_ = os.WriteFile(filepath.Join(p, "idVendor"), []byte(vid+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(p, "idProduct"), []byte(pid+"\n"), 0o644)
		if mfg != "" {
			_ = os.WriteFile(filepath.Join(p, "manufacturer"), []byte(mfg+"\n"), 0o644)
		}
		if prod != "" {
			_ = os.WriteFile(filepath.Join(p, "product"), []byte(prod+"\n"), 0o644)
		}
		if sn != "" {
			_ = os.WriteFile(filepath.Join(p, "serial"), []byte(sn+"\n"), 0o644)
		}
	}

	mkDev("1-1.2", "0bda", "2838", "Realtek", "RTL2838UHIDIR", "00000001")
	mkDev("1-1.2:1.0", "0bda", "2838", "Realtek", "Interface", "ignored")
	mkDev("1-1.3", "046d", "c52b", "Logitech", "Unifying Receiver", "not-sdr")
	mkDev("1-2.1", "0bda", "2832", "Nooelec", "NESDR SMArt v5", "00000105")

	devs := detectViaSysfs(dir)
	if len(devs) != 2 {
		t.Fatalf("expected 2 RTL-SDRs from sysfs, got %d (%+v)", len(devs), devs)
	}
	if devs[0].Index != 0 || devs[0].Serial != "00000001" || devs[0].VIDPID != "0bda:2838" {
		t.Fatalf("unexpected sysfs dev 0: %+v", devs[0])
	}
	if devs[1].Index != 1 || devs[1].Serial != "00000105" || devs[1].VIDPID != "0bda:2832" {
		t.Fatalf("unexpected sysfs dev 1: %+v", devs[1])
	}
}
