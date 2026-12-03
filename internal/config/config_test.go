package config

import (
	"path/filepath"
	"testing"
)

func TestLoadExampleConfig(t *testing.T) {
	examplePath := filepath.Join("..", "..", "configs", "sdr-voter.example.toml")
	cfg, err := LoadFile(examplePath)
	if err != nil {
		t.Fatalf("LoadFile(%q) failed: %v", examplePath, err)
	}
	if cfg.SDR.Backend != "synth" {
		t.Fatalf("expected backend synth, got %q", cfg.SDR.Backend)
	}
	if cfg.SDR.SampleRateHz != 240000 {
		t.Fatalf("expected sample_rate_hz 240000, got %d", cfg.SDR.SampleRateHz)
	}
	if cfg.SDR.GainMode != "manual" || cfg.SDR.GainDB != 35.0 || !cfg.SDR.LowLatencyUSB {
		t.Fatalf("expected default manual 35.0 dB gain + low_latency_usb=true, got mode=%q gain=%.1f low_lat=%v", cfg.SDR.GainMode, cfg.SDR.GainDB, cfg.SDR.LowLatencyUSB)
	}
	if cfg.DSP.Deemphasis || cfg.DSP.AudioAGC || cfg.DSP.AudioGain != 0.8 {
		t.Fatalf("expected deemphasis=false, audio_agc=false, audio_gain=0.8 by default, got %+v", cfg.DSP)
	}
	if cfg.Squelch.Mode != "ctcss" || cfg.Squelch.CTCSSHz != 100.0 {
		t.Fatalf("unexpected squelch config: %+v", cfg.Squelch)
	}
}

func TestResetTuningDefaultsPreservesIdentityAndVoter(t *testing.T) {
	cfg := Default()
	cfg.SDR.Backend = "rtlsdr"
	cfg.SDR.FrequencyHz = 146340000
	cfg.SDR.GainMode = "smart_auto"
	cfg.SDR.GainDB = 0.0
	cfg.DSP.Deemphasis = true
	cfg.DSP.AudioGain = 3.5
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 100.0
	cfg.Squelch.CarrierOpenDBFS = -20.0
	cfg.Squelch.QuietingOpenDB = 20.0
	cfg.Voter.Enabled = true
	cfg.Voter.Host = "198.51.100.10"
	cfg.Voter.ClientPassword = "secret"

	reset := ResetTuningDefaults(cfg)
	if reset.SDR.Backend != "rtlsdr" || reset.SDR.FrequencyHz != 146340000 {
		t.Fatalf("expected backend/freq preserved, got %+v", reset.SDR)
	}
	if reset.Squelch.Mode != "ctcss" || reset.Squelch.CTCSSHz != 100.0 {
		t.Fatalf("expected squelch mode/CTCSS preserved, got %+v", reset.Squelch)
	}
	if !reset.Voter.Enabled || reset.Voter.Host != "198.51.100.10" || reset.Voter.ClientPassword != "secret" {
		t.Fatalf("expected voter credentials preserved, got %+v", reset.Voter)
	}
	if reset.SDR.SampleRateHz != 240000 || reset.SDR.GainMode != "manual" || reset.SDR.GainDB != 35.0 || !reset.SDR.LowLatencyUSB || reset.DSP.Deemphasis || reset.DSP.AudioAGC || reset.DSP.AudioGain != 0.8 {
		t.Fatalf("expected RF/Audio tuning reset to defaults, got sdr=%+v dsp=%+v", reset.SDR, reset.DSP)
	}
	if reset.Squelch.CarrierOpenDBFS != -65.0 || reset.Squelch.QuietingOpenDB != 6.0 {
		t.Fatalf("expected squelch thresholds reset to gentle defaults, got %+v", reset.Squelch)
	}
}

func TestValidateRejectsInvalidSampleRate(t *testing.T) {
	cfg := Default()
	cfg.SDR.SampleRateHz = 100000 // not a multiple of 48000
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for non-multiple-of-48000 sample rate")
	}
}

func TestValidateRequiresCTCSSToneInCTCSSMode(t *testing.T) {
	cfg := Default()
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 0
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error when squelch.mode=ctcss and ctcss_hz=0")
	}
}

func TestSaveAndLoadConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "sdr-voter.toml")

	cfg := Default()
	cfg.SDR.Backend = "rtlsdr"
	cfg.SDR.FrequencyHz = 146340000
	cfg.SDR.SampleRateHz = 288000
	cfg.SDR.GainDB = 18.5
	cfg.DSP.AudioGain = 1.4
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 100.0
	cfg.Voter.Enabled = true
	cfg.Voter.Host = "198.51.100.20"
	cfg.Voter.Port = 1667
	cfg.Voter.ClientPassword = "client-secret"
	cfg.Voter.HostPassword = "host-secret"

	if err := SaveFile(path, cfg, true); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	loaded, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if loaded.SDR.Backend != "rtlsdr" || loaded.SDR.FrequencyHz != 146340000 || loaded.SDR.SampleRateHz != 288000 {
		t.Fatalf("unexpected SDR fields after round-trip: %+v", loaded.SDR)
	}
	if loaded.Voter.ClientPassword != "client-secret" || loaded.Voter.HostPassword != "host-secret" || !loaded.Voter.Enabled {
		t.Fatalf("unexpected voter fields after round-trip: %+v", loaded.Voter)
	}

	// Verify includeSecrets=false strips passwords.
	redactedPath := filepath.Join(dir, "redacted.toml")
	if err := SaveFile(redactedPath, cfg, false); err != nil {
		t.Fatalf("SaveFile(redacted): %v", err)
	}
	redacted, err := LoadFile(redactedPath)
	if err != nil {
		t.Fatalf("LoadFile(redacted): %v", err)
	}
	if redacted.Voter.ClientPassword != "" || redacted.Voter.HostPassword != "" {
		t.Fatalf("expected stripped passwords when includeSecrets=false, got %+v", redacted.Voter)
	}
}

func TestRTCMOptimizationConfigRoundTripAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rtcm-opt.toml")

	cfg := Default()
	cfg.Squelch.FastUnkey = true
	cfg.Squelch.FastUnkeyMinDB = 18.5
	cfg.Squelch.RSSIBewMode = "sensitive"
	cfg.Squelch.RSSICurve = "rtcm_compat"
	cfg.Voter.AltHost = "backup.example.org"
	cfg.Voter.AltPort = 1668
	cfg.Voter.FollowHostFlags = false
	cfg.Voter.DSCP = 46
	cfg.Voter.GPSLat = "3405.12N"
	cfg.Voter.GPSLon = "11815.00W"
	cfg.Voter.GPSElev = "312.0"

	if err := SaveFile(path, cfg, false); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	loaded, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if !loaded.Squelch.FastUnkey || loaded.Squelch.FastUnkeyMinDB != 18.5 ||
		loaded.Squelch.RSSIBewMode != "sensitive" || loaded.Squelch.RSSICurve != "rtcm_compat" {
		t.Fatalf("unexpected squelch fields after round-trip: %+v", loaded.Squelch)
	}
	if loaded.Voter.AltHost != "backup.example.org" || loaded.Voter.AltPort != 1668 ||
		loaded.Voter.FollowHostFlags || loaded.Voter.DSCP != 46 ||
		loaded.Voter.GPSLat != "3405.12N" || loaded.Voter.GPSLon != "11815.00W" || loaded.Voter.GPSElev != "312.0" {
		t.Fatalf("unexpected voter fields after round-trip: %+v", loaded.Voter)
	}

	// Verify validation rejects invalid BEW mode, RSSI curve, and DSCP.
	bad := Default()
	bad.Squelch.RSSIBewMode = "bogus"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error for invalid rssi_bew_mode")
	}
	bad = Default()
	bad.Squelch.RSSICurve = "bogus"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error for invalid rssi_curve")
	}
	bad = Default()
	bad.Voter.DSCP = 64
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error for out-of-range voter.dscp")
	}
}
