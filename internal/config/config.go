package config

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const DefaultConfigPath = "/etc/sdr-voter/sdr-voter.toml"

// Config holds the complete sdr-voter runtime configuration.
type Config struct {
	SDR       SDRConfig       `json:"sdr"`
	DSP       DSPConfig       `json:"dsp"`
	Squelch   SquelchConfig   `json:"squelch"`
	Audio     AudioConfig     `json:"audio"`
	Voter     VoterConfig     `json:"voter"`
	GPS       GPSConfig       `json:"gps"`
	Parrot    ParrotConfig    `json:"parrot"`
	Email     EmailConfig     `json:"email"`
	Webhook   WebhookConfig   `json:"webhook"`
	Telemetry TelemetryConfig `json:"telemetry"`
}

type SDRConfig struct {
	Backend        string  `json:"backend"`
	FrequencyHz    int64   `json:"frequency_hz"`
	OffsetHz       int     `json:"offset_hz"` // Hardware IF offset tuning (Hz, e.g. 53000) to avoid 0 Hz DC spike & ADC-clip harmonics
	SampleRateHz   int     `json:"sample_rate_hz"`
	GainMode       string  `json:"gain_mode"` // "smart_auto", "manual", "hw_agc"
	GainDB         float64 `json:"gain_db"`
	GainMaxDB      float64 `json:"gain_max_db"`
	PPM            int     `json:"ppm"`
	DeviceIndex    int     `json:"device_index"`
	RTLSDRBin      string  `json:"rtl_sdr_bin"`
	LowLatencyUSB  bool    `json:"low_latency_usb"` // Linux/macOS: use direct rtl_sdr -b 16384 (~28-34 ms USB block vs 455-546 ms rtl_tcp)
	RTLTCPAddr     string  `json:"rtl_tcp_addr"`
	FilePath       string  `json:"file_path"`
	FileFormat     string  `json:"file_format"`
	FileLoop       bool    `json:"file_loop"`
	SynthProfile   string  `json:"synth_profile"`
	SynthCTCSSHz   float64 `json:"synth_ctcss_hz"`
	SynthVoiceHz   float64 `json:"synth_voice_hz"`
	SynthSNRDB     float64 `json:"synth_snr_db"`
	SynthKeyOnSec  float64 `json:"synth_key_on_sec"`
	SynthKeyOffSec float64 `json:"synth_key_off_sec"`
}

type DSPConfig struct {
	ChannelBWHz    float64 `json:"channel_bw_hz"`
	MaxDeviationHz float64 `json:"max_deviation_hz"`
	Deemphasis     bool    `json:"deemphasis"`
	HighpassHz     float64 `json:"highpass_hz"`
	AudioGain      float64 `json:"audio_gain"`
	AudioAGC       bool    `json:"audio_agc"`
	TargetDevHz    float64 `json:"target_dev_hz"`
	AGCMaxBoostDB  float64 `json:"agc_max_boost_db"`
	AGCMaxCutDB    float64 `json:"agc_max_cut_db"`
}

type SquelchConfig struct {
	Mode                   string  `json:"mode"`
	CTCSSHz                float64 `json:"ctcss_hz"`
	CTCSSToleranceHz       float64 `json:"ctcss_tolerance_hz"`
	CTCSSMinSNRDB          float64 `json:"ctcss_min_snr_db"`
	CarrierOpenDBFS        float64 `json:"carrier_open_dbfs"`
	CarrierCloseDBFS       float64 `json:"carrier_close_dbfs"`
	QuietingOpenDB         float64 `json:"quieting_open_db"`
	QuietingCloseDB        float64 `json:"quieting_close_db"`
	QuietingMaxDB          float64 `json:"quieting_max_db"`
	AttackMs               int     `json:"attack_ms"`
	HangMs                 int     `json:"hang_ms"`
	NoiseRefAuto           bool    `json:"noise_ref_auto"`
	FastUnkey              bool    `json:"fast_unkey"`
	FastUnkeyMinDB         float64 `json:"fast_unkey_min_db"`
	RSSIBewMode            string  `json:"rssi_bew_mode"`
	RSSICurve              string  `json:"rssi_curve"`
	DigitalGate            bool    `json:"digital_gate"`             // Experimental: zero-latency DMR/4FSK/digital-mode interference gate
	DigitalGateSensitivity string  `json:"digital_gate_sensitivity"` // "low", "normal", "high"
	DigitalGateAction      string  `json:"digital_gate_action"`      // "block" or "log_only"
}

type AudioConfig struct {
	Sink       string `json:"sink"`
	OutputPath string `json:"output_path"`
	Gated      bool   `json:"gated"`
}

type VoterConfig struct {
	Enabled         bool   `json:"enabled"`
	Host            string `json:"host"`
	Port            int    `json:"port"`
	AltHost         string `json:"alt_host"`
	AltPort         int    `json:"alt_port"`
	ClientPassword  string `json:"client_password"`
	HostPassword    string `json:"host_password"`
	GeneralPurpose  bool   `json:"general_purpose"`
	TimingMode      string `json:"timing_mode"`
	FollowHostFlags bool   `json:"follow_host_flags"`
	DSCP            int    `json:"dscp"`
	TxBufferSamples int    `json:"tx_buffer_samples"`
	GPSLat          string `json:"gps_lat"`
	GPSLon          string `json:"gps_lon"`
	GPSElev         string `json:"gps_elev"`
	WatchdogURL           string `json:"watchdog_url"`
	WatchdogAPIKey        string `json:"watchdog_api_key"`
	WatchdogNode          string `json:"watchdog_node"`
	WatchdogPrimaryClient string `json:"watchdog_primary_client"`
	WatchdogBackupClient  string `json:"watchdog_backup_client"`
}

type TelemetryConfig struct {
	PrintIntervalMs int    `json:"print_interval_ms"`
	RingBufferSize  int    `json:"ring_buffer_size"`
	WebEnabled      bool   `json:"web_enabled"`
	WebListen       string `json:"web_listen"`
}

// GPSConfig configures a hardware GPS receiver (USB/UART serial) and optional 1PPS input
// (/dev/pps0 via Linux pps-gpio or serial DCD) using hardware-voter (RTCM) lock logic.
type GPSConfig struct {
	Enabled             bool    `json:"enabled"`
	SerialDevice        string  `json:"serial_device"`         // e.g. /dev/ttyACM0, /dev/ttyUSB0, /dev/serial0, COM3
	BaudRate            int     `json:"baud_rate"`             // 4800, 9600, 19200, 38400, 57600, 115200
	Protocol            string  `json:"protocol"`              // "auto", "nmea", "ubx", "tsip"
	PPSDevice           string  `json:"pps_device"`            // e.g. /dev/pps0 (Linux pps-gpio / serial DCD); empty = serial-only
	PPSFallbackSerial   bool    `json:"pps_fallback_serial"`   // Safety fallback to serial UTC timing if 1PPS temporarily drops (logged as anomaly)
	MinSatellites       int     `json:"min_satellites"`        // Minimum satellites in fix for lock (default 4)
	MaxHDOP             float64 `json:"max_hdop"`              // Maximum HDOP for lock (default 5.0; 0 disables HDOP check)
	LockAcquireSec      int     `json:"lock_acquire_sec"`      // Consecutive valid seconds required before LOCKED (default 10)
	HoldoverSec         int     `json:"holdover_sec"`          // Monotonic holdover seconds before UNLOCKED on signal drop (default 30)
	TimingOffsetMs      float64 `json:"timing_offset_ms"`      // SDR/DSP timestamp alignment offset in ms relative to 1PPS
	Anomaly24hThreshold int     `json:"anomaly_24h_threshold"` // Rolling 24h anomaly count threshold that triggers audit/email escalation (default 3)
}

// EmailConfig configures SMTP delivery for security, GPS anomaly, and system health reports.
type EmailConfig struct {
	Enabled                  bool   `json:"enabled"`
	SMTPHost                 string `json:"smtp_host"`
	SMTPPort                 int    `json:"smtp_port"` // 587 (STARTTLS), 465 (SMTPS), 25 (local relay)
	TLSMode                  string `json:"tls_mode"`  // "starttls", "smtps", "none"
	Username                 string `json:"username"`
	Password                 string `json:"password"`
	From                     string `json:"from"`
	To                       string `json:"to"`                         // Comma-separated recipient email addresses
	SubjectPrefix            string `json:"subject_prefix"`             // Default "[sdr-voter]"
	AlertAccountChanges      bool   `json:"alert_account_changes"`      // Immediate alert on user create/delete/password change
	AlertSecurityBlocks      bool   `json:"alert_security_blocks"`      // Immediate alert on automated login bursts, brute-force, scanner blocks
	AlertGPSAnomalies        bool   `json:"alert_gps_anomalies"`        // Alert on GPS lock loss, PPS fallback, recovery, and 24h repeated anomalies
	AlertHealthFaults        bool   `json:"alert_health_faults"`        // Alert on voter disconnect/failover, SDR read errors, sustained ADC clipping
	AlertDigitalInterference bool   `json:"alert_digital_interference"` // Alert on detected/gated DMR or digital-mode RF interference
	DigestEnabled            bool   `json:"digest_enabled"`             // Periodic health & security summary report
	DigestIntervalHours      int    `json:"digest_interval_hours"`      // Hours between scheduled health digests (default 24)
	CooldownMinutes          int    `json:"cooldown_minutes"`           // Minimum minutes between identical non-account anomaly alerts (default 15)
}

// WebhookConfig configures push/chat webhook notifications (Discord, Slack, ntfy, Pushover, Generic JSON).
type WebhookConfig struct {
	Enabled   bool   `json:"enabled"`
	Platform  string `json:"platform"`   // "auto", "discord", "slack", "ntfy", "pushover", "generic"
	URL       string `json:"url"`        // Webhook endpoint URL (redacted on non-secret export)
	AuthToken string `json:"auth_token"` // Optional Bearer token (ntfy/generic) or App API token (Pushover)
	UserKey   string `json:"user_key"`   // Optional User Key (Pushover)
}

// ParrotConfig configures the DTMF-triggered Audio Check & Parrot repeater test.
// Operators dial dtmf_code (e.g. "*55"), speak, and upon unkey sdr-voter speaks one of 6
// audio-level prompts (using a built-in tone preset or custom admin phrases) followed by
// their clean recorded transmission (with DTMF tones stripped).
type ParrotConfig struct {
	Enabled          bool    `json:"enabled"`
	DTMFCode         string  `json:"dtmf_code"`          // Trigger code (1-8 chars from 0-9, A-D, *, #; default "*55")
	PlaybackAudio    bool    `json:"playback_audio"`     // Play back recorded user audio after speaking level prompt (default true)
	CooldownSec      int     `json:"cooldown_sec"`       // Minimum seconds between automated parrot replies (default 15)
	MaxRecordSec     int     `json:"max_record_sec"`     // Maximum recorded audio check duration in seconds (default 12)
	Preset           string  `json:"preset"`             // "proper", "polite", "snarky", "sarcastic", or "custom" (default "proper")
	VoiceEngine      string  `json:"voice_engine"`       // "auto", "builtin", "pico2wave", "espeak-ng", "espeak", "flite", "piper", "sapi", "say"
	VoiceProfile     string  `json:"voice_profile"`      // Voice profile ID within selected engine (default "us_female")
	VoiceSpeed       float64 `json:"voice_speed"`        // Speech speed multiplier [0.7..1.4] (default 1.0)
	PhraseVeryLow    string  `json:"phrase_very_low"`    // Custom phrase for "very_low" tier
	PhraseLow        string  `json:"phrase_low"`         // Custom phrase for "low" tier
	PhrasePrettyGood string  `json:"phrase_pretty_good"` // Custom phrase for "pretty_good" tier
	PhraseNormal     string  `json:"phrase_normal"`      // Custom phrase for "normal" tier
	PhraseLittleHigh string  `json:"phrase_little_high"` // Custom phrase for "little_high" ("Hot") tier
	PhraseTooHot     string  `json:"phrase_too_hot"`     // Custom phrase for "too_hot" ("Way Too Hot") tier
}

// CustomPhrasesMap returns the non-empty custom phrase overrides keyed by audio level.
func (p ParrotConfig) CustomPhrasesMap() map[string]string {
	m := make(map[string]string, 6)
	if s := strings.TrimSpace(p.PhraseVeryLow); s != "" {
		m["very_low"] = s
	}
	if s := strings.TrimSpace(p.PhraseLow); s != "" {
		m["low"] = s
	}
	if s := strings.TrimSpace(p.PhrasePrettyGood); s != "" {
		m["pretty_good"] = s
	}
	if s := strings.TrimSpace(p.PhraseNormal); s != "" {
		m["normal"] = s
	}
	if s := strings.TrimSpace(p.PhraseLittleHigh); s != "" {
		m["little_high"] = s
	}
	if s := strings.TrimSpace(p.PhraseTooHot); s != "" {
		m["too_hot"] = s
	}
	return m
}

// Default returns a sane Phase 1 prototype default configuration.
func Default() Config {
	return Config{
		SDR: SDRConfig{
			Backend:        "synth",
			FrequencyHz:    146520000,
			OffsetHz:       53000,
			SampleRateHz:   240000,
			GainMode:       "manual",
			GainDB:         35.0,
			GainMaxDB:      40.2,
			PPM:            0,
			DeviceIndex:    0,
			RTLSDRBin:      "rtl_sdr",
			LowLatencyUSB:  true,
			RTLTCPAddr:     "127.0.0.1:1234",
			FileFormat:     "cu8",
			FileLoop:       true,
			SynthProfile:   "keyed_tone",
			SynthCTCSSHz:   100.0,
			SynthVoiceHz:   1000.0,
			SynthSNRDB:     22.0,
			SynthKeyOnSec:  3.0,
			SynthKeyOffSec: 2.0,
		},
		DSP: DSPConfig{
			ChannelBWHz:    12500.0,
			MaxDeviationHz: 5000.0,
			Deemphasis:     false,
			HighpassHz:     300.0,
			AudioGain:      0.8,
			AudioAGC:       false,
			TargetDevHz:    2500.0,
			AGCMaxBoostDB:  12.0,
			AGCMaxCutDB:    10.0,
		},
		Squelch: SquelchConfig{
			Mode:                   "noise",
			CTCSSHz:                0.0,
			CTCSSToleranceHz:       1.5,
			CTCSSMinSNRDB:          6.0,
			CarrierOpenDBFS:        -65.0,
			CarrierCloseDBFS:       -68.0,
			QuietingOpenDB:         6.0,
			QuietingCloseDB:        3.5,
			QuietingMaxDB:          30.0,
			AttackMs:               40,
			HangMs:                 250,
			NoiseRefAuto:           true,
			FastUnkey:              true,
			FastUnkeyMinDB:         16.0,
			RSSIBewMode:            "normal",
			RSSICurve:              "linear_db",
			DigitalGate:            false,
			DigitalGateSensitivity: "normal",
			DigitalGateAction:      "block",
		},
		Audio: AudioConfig{
			Sink:  "null",
			Gated: true,
		},
		Voter: VoterConfig{
			Enabled:         false,
			Host:            "127.0.0.1",
			Port:            1667,
			AltHost:         "",
			AltPort:         0,
			GeneralPurpose:  true,
			TimingMode:      "general_purpose",
			FollowHostFlags: true,
			DSCP:            48,
		},
		GPS: GPSConfig{
			Enabled:             false,
			SerialDevice:        "",
			BaudRate:            9600,
			Protocol:            "auto",
			PPSDevice:           "",
			PPSFallbackSerial:   true,
			MinSatellites:       4,
			MaxHDOP:             5.0,
			LockAcquireSec:      10,
			HoldoverSec:         30,
			TimingOffsetMs:      0.0,
			Anomaly24hThreshold: 3,
		},
		Parrot: ParrotConfig{
			Enabled:       false,
			DTMFCode:      "*55",
			PlaybackAudio: true,
			CooldownSec:   15,
			MaxRecordSec:  12,
			Preset:        "proper",
			VoiceEngine:   "auto",
			VoiceProfile:  "us_female",
			VoiceSpeed:    1.0,
		},
		Email: EmailConfig{
			Enabled:                  false,
			SMTPHost:                 "",
			SMTPPort:                 587,
			TLSMode:                  "starttls",
			SubjectPrefix:            "[sdr-voter]",
			AlertAccountChanges:      true,
			AlertSecurityBlocks:      true,
			AlertGPSAnomalies:        true,
			AlertHealthFaults:        true,
			AlertDigitalInterference: true,
			DigestEnabled:            false,
			DigestIntervalHours:      24,
			CooldownMinutes:          15,
		},
		Webhook: WebhookConfig{
			Enabled:  false,
			Platform: "auto",
		},
		Telemetry: TelemetryConfig{
			PrintIntervalMs: 250,
			RingBufferSize:  600,
			WebEnabled:      false,
			WebListen:       "0.0.0.0:8080",
		},
	}
}

// LoadFile reads a TOML config file on top of Default() and validates it.
func LoadFile(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Default(), fmt.Errorf("open config %q: %w", path, err)
	}
	defer f.Close()
	return ParseTOML(f, path, Default())
}

// ParseTOML parses TOML configuration on top of base and validates the result.
func ParseTOML(r io.Reader, sourceName string, base Config) (Config, error) {
	cfg := base
	if sourceName == "" {
		sourceName = "config.toml"
	}
	section := ""
	scanner := bufio.NewScanner(r)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := stripTOMLComment(scanner.Text())
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			return cfg, fmt.Errorf("%s:%d: expected key = value", sourceName, lineNo)
		}
		key := strings.ToLower(strings.TrimSpace(line[:eq]))
		val := strings.TrimSpace(line[eq+1:])
		if err := cfg.applyKey(section, key, val); err != nil {
			return cfg, fmt.Errorf("%s:%d: %w", sourceName, lineNo, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return cfg, fmt.Errorf("read config %q: %w", sourceName, err)
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// UserConfigPath returns the per-user persistent config path (e.g. %APPDATA%\sdr-voter\sdr-voter.toml
// on Windows or ~/.config/sdr-voter/sdr-voter.toml on Linux) so upgrades preserve settings automatically.
func UserConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return ""
	}
	return filepath.Join(dir, "sdr-voter", "sdr-voter.toml")
}

// ResolveAutoConfigPath returns an existing config path to auto-load and the persistent
// path where Web GUI saves should be written.
// Always prioritizes UserConfigPath() (%APPDATA%\sdr-voter\sdr-voter.toml or
// ~/.config/sdr-voter/sdr-voter.toml) first so user settings survive restarts and reinstalls
// even when an installer places a default sdr-voter.toml next to the binary.
func ResolveAutoConfigPath() (loadPath string, savePath string) {
	savePath = UserConfigPath()
	if savePath != "" {
		if info, err := os.Stat(savePath); err == nil && !info.IsDir() {
			return savePath, savePath
		}
	}
	if exe, err := os.Executable(); err == nil {
		localPath := filepath.Join(filepath.Dir(exe), "sdr-voter.toml")
		if info, err := os.Stat(localPath); err == nil && !info.IsDir() {
			if savePath == "" {
				savePath = localPath
			}
			return localPath, savePath
		}
	}
	return "", savePath
}

// ResetTuningDefaults resets RF gain, IQ sample rate, DSP/audio, and squelch thresholds
// back to standard default manual RF/audio/squelch settings while preserving backend, frequency,
// PL tone, squelch mode, and AllStarLink voter settings.
func ResetTuningDefaults(c Config) Config {
	def := Default()
	c.SDR.OffsetHz = def.SDR.OffsetHz
	c.SDR.SampleRateHz = def.SDR.SampleRateHz
	c.SDR.GainMode = def.SDR.GainMode
	c.SDR.GainDB = def.SDR.GainDB
	c.SDR.GainMaxDB = def.SDR.GainMaxDB
	c.SDR.PPM = def.SDR.PPM
	c.SDR.LowLatencyUSB = def.SDR.LowLatencyUSB

	c.DSP = def.DSP

	c.Squelch.CarrierOpenDBFS = def.Squelch.CarrierOpenDBFS
	c.Squelch.CarrierCloseDBFS = def.Squelch.CarrierCloseDBFS
	c.Squelch.QuietingOpenDB = def.Squelch.QuietingOpenDB
	c.Squelch.QuietingCloseDB = def.Squelch.QuietingCloseDB
	c.Squelch.QuietingMaxDB = def.Squelch.QuietingMaxDB
	c.Squelch.AttackMs = def.Squelch.AttackMs
	c.Squelch.HangMs = def.Squelch.HangMs
	c.Squelch.NoiseRefAuto = def.Squelch.NoiseRefAuto
	c.Squelch.FastUnkey = def.Squelch.FastUnkey
	c.Squelch.FastUnkeyMinDB = def.Squelch.FastUnkeyMinDB
	c.Squelch.RSSIBewMode = def.Squelch.RSSIBewMode
	c.Squelch.RSSICurve = def.Squelch.RSSICurve
	c.Squelch.DigitalGate = def.Squelch.DigitalGate
	c.Squelch.DigitalGateSensitivity = def.Squelch.DigitalGateSensitivity
	c.Squelch.DigitalGateAction = def.Squelch.DigitalGateAction
	return c
}

// SaveFile writes cfg as TOML to path, creating parent directories if needed.
func SaveFile(path string, cfg Config, includeSecrets bool) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("config save path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	data := []byte(FormatTOML(cfg, includeSecrets))
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write config %q: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		// Fallback for Windows if destination exists and Rename fails on some filesystems.
		_ = os.Remove(tmp)
		if werr := os.WriteFile(path, data, 0o600); werr != nil {
			return fmt.Errorf("write config %q: %w", path, werr)
		}
	}
	return nil
}

// FormatTOML serializes Config into a valid sdr-voter.toml document.
func FormatTOML(c Config, includeSecrets bool) string {
	clientPass := ""
	hostPass := ""
	watchdogKey := ""
	emailPass := ""
	webhookURL := ""
	webhookToken := ""
	webhookUser := ""
	if includeSecrets {
		clientPass = c.Voter.ClientPassword
		hostPass = c.Voter.HostPassword
		watchdogKey = c.Voter.WatchdogAPIKey
		emailPass = c.Email.Password
		webhookURL = c.Webhook.URL
		webhookToken = c.Webhook.AuthToken
		webhookUser = c.Webhook.UserKey
	}
	return fmt.Sprintf(`# Generated by sdr-voter

[sdr]
backend = %q
frequency_hz = %d
offset_hz = %d
sample_rate_hz = %d
gain_mode = %q
gain_db = %.1f
gain_max_db = %.1f
ppm = %d
device_index = %d
rtl_sdr_bin = %q
low_latency_usb = %t
rtl_tcp_addr = %q
file_path = %q
file_format = %q
file_loop = %t
synth_profile = %q
synth_ctcss_hz = %.1f
synth_voice_hz = %.1f
synth_snr_db = %.1f
synth_key_on_sec = %.1f
synth_key_off_sec = %.1f

[dsp]
channel_bw_hz = %.1f
max_deviation_hz = %.1f
deemphasis = %t
highpass_hz = %.1f
audio_gain = %.2f
audio_agc = %t
target_dev_hz = %.1f
agc_max_boost_db = %.1f
agc_max_cut_db = %.1f

[squelch]
mode = %q
ctcss_hz = %.1f
ctcss_tolerance_hz = %.1f
ctcss_min_snr_db = %.1f
carrier_open_dbfs = %.1f
carrier_close_dbfs = %.1f
quieting_open_db = %.1f
quieting_close_db = %.1f
quieting_max_db = %.1f
attack_ms = %d
hang_ms = %d
noise_ref_auto = %t
fast_unkey = %t
fast_unkey_min_db = %.1f
rssi_bew_mode = %q
rssi_curve = %q
digital_gate = %t
digital_gate_sensitivity = %q
digital_gate_action = %q

[audio]
sink = %q
output_path = %q
gated = %t

[voter]
enabled = %t
host = %q
port = %d
alt_host = %q
alt_port = %d
client_password = %q
host_password = %q
general_purpose = %t
timing_mode = %q
follow_host_flags = %t
dscp = %d
tx_buffer_samples = %d
gps_lat = %q
gps_lon = %q
gps_elev = %q
watchdog_url = %q
watchdog_api_key = %q
watchdog_node = %q
watchdog_primary_client = %q
watchdog_backup_client = %q

[gps]
enabled = %t
serial_device = %q
baud_rate = %d
protocol = %q
pps_device = %q
pps_fallback_serial = %t
min_satellites = %d
max_hdop = %.1f
lock_acquire_sec = %d
holdover_sec = %d
timing_offset_ms = %.1f
anomaly_24h_threshold = %d

[parrot]
enabled = %t
dtmf_code = %q
playback_audio = %t
cooldown_sec = %d
max_record_sec = %d
preset = %q
voice_engine = %q
voice_profile = %q
voice_speed = %.2f
phrase_very_low = %q
phrase_low = %q
phrase_pretty_good = %q
phrase_normal = %q
phrase_little_high = %q
phrase_too_hot = %q

[email]
enabled = %t
smtp_host = %q
smtp_port = %d
tls_mode = %q
username = %q
password = %q
from = %q
to = %q
subject_prefix = %q
alert_account_changes = %t
alert_security_blocks = %t
alert_gps_anomalies = %t
alert_health_faults = %t
alert_digital_interference = %t
digest_enabled = %t
digest_interval_hours = %d
cooldown_minutes = %d

[webhook]
enabled = %t
platform = %q
url = %q
auth_token = %q
user_key = %q

[telemetry]
print_interval_ms = %d
ring_buffer_size = %d
web_enabled = %t
web_listen = %q
`,
		c.SDR.Backend, c.SDR.FrequencyHz, c.SDR.OffsetHz, c.SDR.SampleRateHz, c.SDR.GainMode, c.SDR.GainDB, c.SDR.GainMaxDB, c.SDR.PPM,
		c.SDR.DeviceIndex, c.SDR.RTLSDRBin, c.SDR.LowLatencyUSB, c.SDR.RTLTCPAddr, c.SDR.FilePath, c.SDR.FileFormat, c.SDR.FileLoop,
		c.SDR.SynthProfile, c.SDR.SynthCTCSSHz, c.SDR.SynthVoiceHz, c.SDR.SynthSNRDB, c.SDR.SynthKeyOnSec, c.SDR.SynthKeyOffSec,
		c.DSP.ChannelBWHz, c.DSP.MaxDeviationHz, c.DSP.Deemphasis, c.DSP.HighpassHz, c.DSP.AudioGain,
		c.DSP.AudioAGC, c.DSP.TargetDevHz, c.DSP.AGCMaxBoostDB, c.DSP.AGCMaxCutDB,
		c.Squelch.Mode, c.Squelch.CTCSSHz, c.Squelch.CTCSSToleranceHz, c.Squelch.CTCSSMinSNRDB,
		c.Squelch.CarrierOpenDBFS, c.Squelch.CarrierCloseDBFS, c.Squelch.QuietingOpenDB, c.Squelch.QuietingCloseDB, c.Squelch.QuietingMaxDB,
		c.Squelch.AttackMs, c.Squelch.HangMs, c.Squelch.NoiseRefAuto, c.Squelch.FastUnkey, c.Squelch.FastUnkeyMinDB, c.Squelch.RSSIBewMode, c.Squelch.RSSICurve,
		c.Squelch.DigitalGate, c.Squelch.DigitalGateSensitivity, c.Squelch.DigitalGateAction,
		c.Audio.Sink, c.Audio.OutputPath, c.Audio.Gated,
		c.Voter.Enabled, c.Voter.Host, c.Voter.Port, c.Voter.AltHost, c.Voter.AltPort, clientPass, hostPass, c.Voter.GeneralPurpose, c.Voter.TimingMode,
		c.Voter.FollowHostFlags, c.Voter.DSCP, c.Voter.TxBufferSamples, c.Voter.GPSLat, c.Voter.GPSLon, c.Voter.GPSElev, c.Voter.WatchdogURL, watchdogKey, c.Voter.WatchdogNode, c.Voter.WatchdogPrimaryClient, c.Voter.WatchdogBackupClient,
		c.GPS.Enabled, c.GPS.SerialDevice, c.GPS.BaudRate, c.GPS.Protocol, c.GPS.PPSDevice, c.GPS.PPSFallbackSerial,
		c.GPS.MinSatellites, c.GPS.MaxHDOP, c.GPS.LockAcquireSec, c.GPS.HoldoverSec, c.GPS.TimingOffsetMs, c.GPS.Anomaly24hThreshold,
		c.Parrot.Enabled, c.Parrot.DTMFCode, c.Parrot.PlaybackAudio, c.Parrot.CooldownSec, c.Parrot.MaxRecordSec,
		c.Parrot.Preset, c.Parrot.VoiceEngine, c.Parrot.VoiceProfile, c.Parrot.VoiceSpeed,
		c.Parrot.PhraseVeryLow, c.Parrot.PhraseLow, c.Parrot.PhrasePrettyGood,
		c.Parrot.PhraseNormal, c.Parrot.PhraseLittleHigh, c.Parrot.PhraseTooHot,
		c.Email.Enabled, c.Email.SMTPHost, c.Email.SMTPPort, c.Email.TLSMode, c.Email.Username, emailPass, c.Email.From, c.Email.To, c.Email.SubjectPrefix,
		c.Email.AlertAccountChanges, c.Email.AlertSecurityBlocks, c.Email.AlertGPSAnomalies, c.Email.AlertHealthFaults, c.Email.AlertDigitalInterference,
		c.Email.DigestEnabled, c.Email.DigestIntervalHours, c.Email.CooldownMinutes,
		c.Webhook.Enabled, c.Webhook.Platform, webhookURL, webhookToken, webhookUser,
		c.Telemetry.PrintIntervalMs, c.Telemetry.RingBufferSize, c.Telemetry.WebEnabled, c.Telemetry.WebListen,
	)
}

func (c *Config) applyKey(section, key, raw string) error {
	switch section {
	case "sdr":
		switch key {
		case "backend":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.SDR.Backend = strings.ToLower(s)
		case "frequency_hz":
			v, err := parseInt64(raw)
			if err != nil {
				return err
			}
			c.SDR.FrequencyHz = v
		case "offset_hz":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.SDR.OffsetHz = v
		case "sample_rate_hz":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.SDR.SampleRateHz = v
		case "gain_mode":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.SDR.GainMode = strings.ToLower(s)
		case "gain_db":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.SDR.GainDB = v
		case "gain_max_db":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.SDR.GainMaxDB = v
		case "ppm":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.SDR.PPM = v
		case "device_index":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.SDR.DeviceIndex = v
		case "rtl_sdr_bin":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.SDR.RTLSDRBin = s
		case "low_latency_usb":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.SDR.LowLatencyUSB = v
		case "rtl_tcp_addr":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.SDR.RTLTCPAddr = s
		case "file_path":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.SDR.FilePath = s
		case "file_format":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.SDR.FileFormat = strings.ToLower(s)
		case "file_loop":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.SDR.FileLoop = v
		case "synth_profile":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.SDR.SynthProfile = strings.ToLower(s)
		case "synth_ctcss_hz":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.SDR.SynthCTCSSHz = v
		case "synth_voice_hz":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.SDR.SynthVoiceHz = v
		case "synth_snr_db":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.SDR.SynthSNRDB = v
		case "synth_key_on_sec":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.SDR.SynthKeyOnSec = v
		case "synth_key_off_sec":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.SDR.SynthKeyOffSec = v
		default:
			return fmt.Errorf("unknown key %s.%s", section, key)
		}
	case "dsp":
		switch key {
		case "channel_bw_hz":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.DSP.ChannelBWHz = v
		case "max_deviation_hz":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.DSP.MaxDeviationHz = v
		case "deemphasis":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.DSP.Deemphasis = v
		case "highpass_hz":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.DSP.HighpassHz = v
		case "audio_gain":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.DSP.AudioGain = v
		case "audio_agc":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.DSP.AudioAGC = v
		case "target_dev_hz":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.DSP.TargetDevHz = v
		case "agc_max_boost_db":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.DSP.AGCMaxBoostDB = v
		case "agc_max_cut_db":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.DSP.AGCMaxCutDB = v
		default:
			return fmt.Errorf("unknown key %s.%s", section, key)
		}
	case "squelch":
		switch key {
		case "mode":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Squelch.Mode = strings.ToLower(s)
		case "ctcss_hz":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.Squelch.CTCSSHz = v
		case "ctcss_tolerance_hz":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.Squelch.CTCSSToleranceHz = v
		case "ctcss_min_snr_db":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.Squelch.CTCSSMinSNRDB = v
		case "carrier_open_dbfs":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.Squelch.CarrierOpenDBFS = v
		case "carrier_close_dbfs":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.Squelch.CarrierCloseDBFS = v
		case "quieting_open_db":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.Squelch.QuietingOpenDB = v
		case "quieting_close_db":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.Squelch.QuietingCloseDB = v
		case "quieting_max_db":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.Squelch.QuietingMaxDB = v
		case "attack_ms":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Squelch.AttackMs = v
		case "hang_ms":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Squelch.HangMs = v
		case "noise_ref_auto":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Squelch.NoiseRefAuto = v
		case "fast_unkey":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Squelch.FastUnkey = v
		case "fast_unkey_min_db":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.Squelch.FastUnkeyMinDB = v
		case "rssi_bew_mode":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Squelch.RSSIBewMode = strings.ToLower(s)
		case "rssi_curve":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Squelch.RSSICurve = strings.ToLower(s)
		case "digital_gate":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Squelch.DigitalGate = v
		case "digital_gate_sensitivity":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Squelch.DigitalGateSensitivity = strings.ToLower(s)
		case "digital_gate_action":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Squelch.DigitalGateAction = strings.ToLower(s)
		default:
			return fmt.Errorf("unknown key %s.%s", section, key)
		}
	case "audio":
		switch key {
		case "sink":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Audio.Sink = strings.ToLower(s)
		case "output_path":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Audio.OutputPath = s
		case "gated":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Audio.Gated = v
		default:
			return fmt.Errorf("unknown key %s.%s", section, key)
		}
	case "voter":
		switch key {
		case "enabled":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Voter.Enabled = v
		case "host":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.Host = s
		case "port":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Voter.Port = v
		case "alt_host":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.AltHost = s
		case "alt_port":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Voter.AltPort = v
		case "client_password":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.ClientPassword = s
		case "host_password":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.HostPassword = s
		case "general_purpose":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Voter.GeneralPurpose = v
		case "timing_mode":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.TimingMode = strings.ToLower(s)
		case "follow_host_flags":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Voter.FollowHostFlags = v
		case "dscp":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Voter.DSCP = v
		case "tx_buffer_samples":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Voter.TxBufferSamples = v
		case "gps_lat":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.GPSLat = s
		case "gps_lon":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.GPSLon = s
		case "gps_elev":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.GPSElev = s
		case "watchdog_url":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.WatchdogURL = strings.TrimSpace(s)
		case "watchdog_api_key":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.WatchdogAPIKey = strings.TrimSpace(s)
		case "watchdog_node":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.WatchdogNode = strings.TrimSpace(s)
		case "watchdog_primary_client":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.WatchdogPrimaryClient = strings.TrimSpace(s)
		case "watchdog_backup_client":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Voter.WatchdogBackupClient = strings.TrimSpace(s)
		default:
			return fmt.Errorf("unknown key %s.%s", section, key)
		}
	case "gps":
		switch key {
		case "enabled":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.GPS.Enabled = v
		case "serial_device":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.GPS.SerialDevice = s
		case "baud_rate":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.GPS.BaudRate = v
		case "protocol":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.GPS.Protocol = strings.ToLower(s)
		case "pps_device":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.GPS.PPSDevice = s
		case "pps_fallback_serial":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.GPS.PPSFallbackSerial = v
		case "min_satellites":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.GPS.MinSatellites = v
		case "max_hdop":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.GPS.MaxHDOP = v
		case "lock_acquire_sec":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.GPS.LockAcquireSec = v
		case "holdover_sec":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.GPS.HoldoverSec = v
		case "timing_offset_ms":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.GPS.TimingOffsetMs = v
		case "anomaly_24h_threshold":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.GPS.Anomaly24hThreshold = v
		default:
			return fmt.Errorf("unknown key %s.%s", section, key)
		}
	case "parrot":
		switch key {
		case "enabled":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Parrot.Enabled = v
		case "dtmf_code":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Parrot.DTMFCode = strings.ToUpper(strings.TrimSpace(s))
		case "playback_audio":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Parrot.PlaybackAudio = v
		case "cooldown_sec":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Parrot.CooldownSec = v
		case "max_record_sec":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Parrot.MaxRecordSec = v
		case "preset":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Parrot.Preset = strings.ToLower(strings.TrimSpace(s))
		case "voice_engine":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Parrot.VoiceEngine = strings.ToLower(strings.TrimSpace(s))
		case "voice_profile":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Parrot.VoiceProfile = strings.TrimSpace(s)
		case "voice_speed":
			v, err := parseFloat(raw)
			if err != nil {
				return err
			}
			c.Parrot.VoiceSpeed = v
		case "phrase_very_low":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Parrot.PhraseVeryLow = s
		case "phrase_low":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Parrot.PhraseLow = s
		case "phrase_pretty_good":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Parrot.PhrasePrettyGood = s
		case "phrase_normal":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Parrot.PhraseNormal = s
		case "phrase_little_high":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Parrot.PhraseLittleHigh = s
		case "phrase_too_hot":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Parrot.PhraseTooHot = s
		default:
			return fmt.Errorf("unknown key %s.%s", section, key)
		}
	case "email":
		switch key {
		case "enabled":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Email.Enabled = v
		case "smtp_host":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Email.SMTPHost = s
		case "smtp_port":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Email.SMTPPort = v
		case "tls_mode":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Email.TLSMode = strings.ToLower(s)
		case "username":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Email.Username = s
		case "password":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Email.Password = s
		case "from":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Email.From = s
		case "to":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Email.To = s
		case "subject_prefix":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Email.SubjectPrefix = s
		case "alert_account_changes":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Email.AlertAccountChanges = v
		case "alert_security_blocks":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Email.AlertSecurityBlocks = v
		case "alert_gps_anomalies":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Email.AlertGPSAnomalies = v
		case "alert_health_faults":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Email.AlertHealthFaults = v
		case "alert_digital_interference":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Email.AlertDigitalInterference = v
		case "digest_enabled":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Email.DigestEnabled = v
		case "digest_interval_hours":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Email.DigestIntervalHours = v
		case "cooldown_minutes":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Email.CooldownMinutes = v
		default:
			return fmt.Errorf("unknown key %s.%s", section, key)
		}
	case "webhook":
		switch key {
		case "enabled":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Webhook.Enabled = v
		case "platform":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Webhook.Platform = strings.ToLower(s)
		case "url":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Webhook.URL = s
		case "auth_token":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Webhook.AuthToken = s
		case "user_key":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Webhook.UserKey = s
		default:
			return fmt.Errorf("unknown key %s.%s", section, key)
		}
	case "telemetry":
		switch key {
		case "print_interval_ms":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Telemetry.PrintIntervalMs = v
		case "ring_buffer_size":
			v, err := parseInt(raw)
			if err != nil {
				return err
			}
			c.Telemetry.RingBufferSize = v
		case "web_enabled":
			v, err := parseBool(raw)
			if err != nil {
				return err
			}
			c.Telemetry.WebEnabled = v
		case "web_listen":
			s, err := parseString(raw)
			if err != nil {
				return err
			}
			c.Telemetry.WebListen = s
		default:
			return fmt.Errorf("unknown key %s.%s", section, key)
		}
	default:
		return fmt.Errorf("unknown section [%s]", section)
	}
	return nil
}

// Validate checks configuration values for consistency.
func (c Config) Validate() error {
	switch c.SDR.Backend {
	case "synth", "file", "rtl_tcp", "rtlsdr":
	default:
		return fmt.Errorf("invalid sdr.backend %q (expected synth, file, rtl_tcp, or rtlsdr)", c.SDR.Backend)
	}
	if c.SDR.SampleRateHz < 48000 || c.SDR.SampleRateHz%48000 != 0 {
		return fmt.Errorf("sdr.sample_rate_hz (%d) must be a positive multiple of 48000 (e.g. 240000, 960000)", c.SDR.SampleRateHz)
	}
	if c.SDR.FrequencyHz <= 0 {
		return fmt.Errorf("sdr.frequency_hz must be positive")
	}
	switch c.SDR.GainMode {
	case "", "smart_auto", "manual", "hw_agc":
	default:
		return fmt.Errorf("invalid sdr.gain_mode %q (expected smart_auto, manual, or hw_agc)", c.SDR.GainMode)
	}
	if c.SDR.Backend == "file" && c.SDR.FilePath == "" {
		return fmt.Errorf("sdr.file_path is required when sdr.backend = \"file\"")
	}
	if c.SDR.Backend == "rtl_tcp" && c.SDR.RTLTCPAddr == "" {
		return fmt.Errorf("sdr.rtl_tcp_addr is required when sdr.backend = \"rtl_tcp\"")
	}
	if c.DSP.MaxDeviationHz <= 0 {
		return fmt.Errorf("dsp.max_deviation_hz must be positive")
	}
	if c.DSP.ChannelBWHz < 4000 || c.DSP.ChannelBWHz > 40000 {
		return fmt.Errorf("dsp.channel_bw_hz (%g) out of narrowband FM range [4000, 40000]", c.DSP.ChannelBWHz)
	}
	switch c.Squelch.Mode {
	case "ctcss", "noise", "carrier":
	default:
		return fmt.Errorf("invalid squelch.mode %q (expected ctcss, noise, or carrier)", c.Squelch.Mode)
	}
	if c.Squelch.Mode == "ctcss" && c.Squelch.CTCSSHz <= 0 {
		return fmt.Errorf("squelch.ctcss_hz must be > 0 when squelch.mode = \"ctcss\"")
	}
	if c.Squelch.QuietingCloseDB > c.Squelch.QuietingOpenDB {
		return fmt.Errorf("squelch.quieting_close_db (%.1f) must be <= quieting_open_db (%.1f)", c.Squelch.QuietingCloseDB, c.Squelch.QuietingOpenDB)
	}
	if c.Squelch.CarrierCloseDBFS > c.Squelch.CarrierOpenDBFS {
		return fmt.Errorf("squelch.carrier_close_dbfs (%.1f) must be <= carrier_open_dbfs (%.1f)", c.Squelch.CarrierCloseDBFS, c.Squelch.CarrierOpenDBFS)
	}
	if c.Squelch.QuietingMaxDB <= c.Squelch.QuietingOpenDB {
		return fmt.Errorf("squelch.quieting_max_db (%.1f) must be > quieting_open_db (%.1f)", c.Squelch.QuietingMaxDB, c.Squelch.QuietingOpenDB)
	}
	switch c.Squelch.RSSIBewMode {
	case "", "off", "normal", "sensitive":
	default:
		return fmt.Errorf("invalid squelch.rssi_bew_mode %q (expected off, normal, or sensitive)", c.Squelch.RSSIBewMode)
	}
	switch c.Squelch.RSSICurve {
	case "", "linear_db", "rtcm_compat":
	default:
		return fmt.Errorf("invalid squelch.rssi_curve %q (expected linear_db or rtcm_compat)", c.Squelch.RSSICurve)
	}
	switch c.Squelch.DigitalGateSensitivity {
	case "", "low", "normal", "high":
	default:
		return fmt.Errorf("invalid squelch.digital_gate_sensitivity %q (expected low, normal, or high)", c.Squelch.DigitalGateSensitivity)
	}
	switch c.Squelch.DigitalGateAction {
	case "", "block", "log_only":
	default:
		return fmt.Errorf("invalid squelch.digital_gate_action %q (expected block or log_only)", c.Squelch.DigitalGateAction)
	}
	if c.Voter.DSCP < 0 || c.Voter.DSCP > 63 {
		return fmt.Errorf("voter.dscp (%d) must be in [0, 63]", c.Voter.DSCP)
	}
	if c.Voter.TxBufferSamples < 0 || c.Voter.TxBufferSamples > 6400 {
		return fmt.Errorf("voter.tx_buffer_samples (%d) must be in [0, 6400] (0-800 ms @ 8 kHz)", c.Voter.TxBufferSamples)
	}
	switch c.GPS.Protocol {
	case "", "auto", "nmea", "ubx", "tsip":
	default:
		return fmt.Errorf("invalid gps.protocol %q (expected auto, nmea, ubx, or tsip)", c.GPS.Protocol)
	}
	if c.GPS.BaudRate < 0 || c.GPS.BaudRate > 921600 {
		return fmt.Errorf("gps.baud_rate (%d) out of range", c.GPS.BaudRate)
	}
	if c.GPS.MinSatellites < 0 || c.GPS.MinSatellites > 32 {
		return fmt.Errorf("gps.min_satellites (%d) must be in [0, 32]", c.GPS.MinSatellites)
	}
	if c.GPS.LockAcquireSec < 0 || c.GPS.LockAcquireSec > 300 {
		return fmt.Errorf("gps.lock_acquire_sec (%d) must be in [0, 300]", c.GPS.LockAcquireSec)
	}
	if c.GPS.HoldoverSec < 0 || c.GPS.HoldoverSec > 3600 {
		return fmt.Errorf("gps.holdover_sec (%d) must be in [0, 3600]", c.GPS.HoldoverSec)
	}
	if code := strings.ToUpper(strings.TrimSpace(c.Parrot.DTMFCode)); code != "" {
		if len(code) > 8 {
			return fmt.Errorf("parrot.dtmf_code %q too long (max 8 digits)", code)
		}
		for i := 0; i < len(code); i++ {
			ch := code[i]
			if !((ch >= '0' && ch <= '9') || (ch >= 'A' && ch <= 'D') || ch == '*' || ch == '#') {
				return fmt.Errorf("parrot.dtmf_code %q contains invalid DTMF symbol %q (allowed: 0-9, A-D, *, #)", code, ch)
			}
		}
	}
	if c.Parrot.CooldownSec < 0 || c.Parrot.CooldownSec > 300 {
		return fmt.Errorf("parrot.cooldown_sec (%d) must be in [0, 300]", c.Parrot.CooldownSec)
	}
	if c.Parrot.MaxRecordSec < 0 || c.Parrot.MaxRecordSec > 30 {
		return fmt.Errorf("parrot.max_record_sec (%d) must be in [0, 30]", c.Parrot.MaxRecordSec)
	}
	switch c.Parrot.Preset {
	case "", "proper", "polite", "snarky", "sarcastic", "custom":
	default:
		return fmt.Errorf("invalid parrot.preset %q (expected proper, polite, snarky, sarcastic, or custom)", c.Parrot.Preset)
	}
	switch c.Parrot.VoiceEngine {
	case "", "auto", "builtin", "pico2wave", "espeak-ng", "espeak", "flite", "piper", "sapi", "say":
	default:
		return fmt.Errorf("invalid parrot.voice_engine %q", c.Parrot.VoiceEngine)
	}
	if c.Parrot.VoiceSpeed < 0 || c.Parrot.VoiceSpeed > 2.0 {
		return fmt.Errorf("parrot.voice_speed (%.2f) must be in [0.7, 1.4]", c.Parrot.VoiceSpeed)
	}
	switch c.Email.TLSMode {
	case "", "starttls", "smtps", "none":
	default:
		return fmt.Errorf("invalid email.tls_mode %q (expected starttls, smtps, or none)", c.Email.TLSMode)
	}
	if c.Email.SMTPPort < 0 || c.Email.SMTPPort > 65535 {
		return fmt.Errorf("email.smtp_port (%d) must be in [0, 65535]", c.Email.SMTPPort)
	}
	switch c.Webhook.Platform {
	case "", "auto", "discord", "slack", "ntfy", "pushover", "generic":
	default:
		return fmt.Errorf("invalid webhook.platform %q (expected auto, discord, slack, ntfy, pushover, or generic)", c.Webhook.Platform)
	}
	switch c.Audio.Sink {
	case "null", "wav", "raw":
	default:
		return fmt.Errorf("invalid audio.sink %q (expected null, wav, or raw)", c.Audio.Sink)
	}
	if (c.Audio.Sink == "wav" || c.Audio.Sink == "raw") && c.Audio.OutputPath == "" {
		return fmt.Errorf("audio.output_path is required when audio.sink = %q", c.Audio.Sink)
	}
	return nil
}

func stripTOMLComment(s string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble && ch == '\\' {
			escaped = true
			continue
		}
		if !inSingle && ch == '"' {
			inDouble = !inDouble
		} else if !inDouble && ch == '\'' {
			inSingle = !inSingle
		} else if !inSingle && !inDouble && ch == '#' {
			return s[:i]
		}
	}
	return s
}

func parseString(raw string) (string, error) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return strconv.Unquote(raw)
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return raw[1 : len(raw)-1], nil
	}
	return "", fmt.Errorf("expected quoted string, got %q", raw)
}

func parseInt(raw string) (int, error) {
	v, err := strconv.ParseInt(strings.ReplaceAll(raw, "_", ""), 0, 64)
	return int(v), err
}

func parseInt64(raw string) (int64, error) {
	return strconv.ParseInt(strings.ReplaceAll(raw, "_", ""), 0, 64)
}

func parseFloat(raw string) (float64, error) {
	return strconv.ParseFloat(strings.ReplaceAll(raw, "_", ""), 64)
}

func parseBool(raw string) (bool, error) {
	switch strings.ToLower(raw) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("expected boolean, got %q", raw)
	}
}
