package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Voice synthesis engine identifiers.
const (
	EngineAuto      = "auto"
	EngineBuiltin   = "builtin"
	EnginePico2Wave = "pico2wave"
	EngineEspeakNG  = "espeak-ng"
	EngineEspeak    = "espeak"
	EngineFlite     = "flite"
	EnginePiper     = "piper"
	EngineSAPI      = "sapi"
	EngineSay       = "say"
)

// VoiceProfileInfo describes an individual selectable voice inside a voice engine.
type VoiceProfileInfo struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Engine  string `json:"engine"`
	Lang    string `json:"lang,omitempty"`
	Builtin bool   `json:"builtin,omitempty"`
}

// VoiceEngineInfo describes one voice synthesis engine and whether it is available on this host.
type VoiceEngineInfo struct {
	ID             string             `json:"id"`
	Label          string             `json:"label"`
	Available      bool               `json:"available"`
	SupportsCustom bool               `json:"supports_custom"`
	CanInstall     bool               `json:"can_install,omitempty"`
	InstallAction  string             `json:"install_action,omitempty"` // "download" or "install"
	Binary         string             `json:"binary,omitempty"`
	InstallHint    string             `json:"install_hint,omitempty"`
	Profiles       []VoiceProfileInfo `json:"profiles"`
}

// VoiceCatalog is returned to the Web UI to populate tone presets, voice engines, and voice profiles.
type VoiceCatalog struct {
	Presets           []PresetInfo      `json:"presets"`
	Engines           []VoiceEngineInfo `json:"engines"`
	CustomReady       bool              `json:"custom_ready"`
	RecommendedEngine string            `json:"recommended_engine"`
	InstallHint       string            `json:"install_hint,omitempty"`
}

// PromptSynthesisRequest specifies everything needed to synthesize or retrieve an 8 kHz u-law audio-check prompt.
type PromptSynthesisRequest struct {
	Preset        string
	LevelKey      string
	Text          string // Optional direct text override (used for custom phrases or live UI preview)
	CustomPhrases map[string]string
	VoiceEngine   string
	VoiceProfile  string
	VoiceSpeed    float64
}

type ttsCacheEntry struct {
	ulaw   []byte
	phrase string
	usedAt time.Time
}

var (
	ttsCacheMu sync.Mutex
	ttsCache   = make(map[string]ttsCacheEntry)
)

const maxTTSCacheEntries = 128

// NormalizeVoiceEngine normalizes a configured voice engine ID.
func NormalizeVoiceEngine(engine string) string {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "", EngineAuto:
		return EngineAuto
	case EngineBuiltin:
		return EngineBuiltin
	case EnginePico2Wave:
		return EnginePico2Wave
	case EngineEspeakNG:
		return EngineEspeakNG
	case EngineEspeak:
		return EngineEspeak
	case EngineFlite:
		return EngineFlite
	case EnginePiper:
		return EnginePiper
	case EngineSAPI:
		return EngineSAPI
	case EngineSay:
		return EngineSay
	default:
		return EngineAuto
	}
}

// DiscoverVoiceCatalog inspects the local host for available TTS engines and voice profiles.
func DiscoverVoiceCatalog() VoiceCatalog {
	engines := make([]VoiceEngineInfo, 0, 7)

	// 1. Built-in studio voice engine (always available, zero dependencies)
	engines = append(engines, VoiceEngineInfo{
		ID:             EngineBuiltin,
		Label:          "Built-in Studio Voices (Zero-Install)",
		Available:      true,
		SupportsCustom: false,
		Profiles:       BuiltinVoiceProfiles(),
	})

	customReady := false
	bestHostEngine := ""

	// 2. pico2wave (SVOX Pico CLI — natural studio voice on Linux)
	if bin, err := exec.LookPath("pico2wave"); err == nil {
		customReady = true
		if bestHostEngine == "" {
			bestHostEngine = EnginePico2Wave
		}
		engines = append(engines, VoiceEngineInfo{
			ID:             EnginePico2Wave,
			Label:          "SVOX Pico (pico2wave)",
			Available:      true,
			SupportsCustom: true,
			Binary:         bin,
			Profiles: []VoiceProfileInfo{
				{ID: "en-US", Label: "en-US — US English", Engine: EnginePico2Wave, Lang: "en-US"},
				{ID: "en-GB", Label: "en-GB — British English", Engine: EnginePico2Wave, Lang: "en-GB"},
				{ID: "de-DE", Label: "de-DE — German", Engine: EnginePico2Wave, Lang: "de-DE"},
				{ID: "es-ES", Label: "es-ES — Spanish", Engine: EnginePico2Wave, Lang: "es-ES"},
				{ID: "fr-FR", Label: "fr-FR — French", Engine: EnginePico2Wave, Lang: "fr-FR"},
				{ID: "it-IT", Label: "it-IT — Italian", Engine: EnginePico2Wave, Lang: "it-IT"},
			},
		})
	} else if runtime.GOOS == "linux" {
		engines = append(engines, VoiceEngineInfo{
			ID:             EnginePico2Wave,
			Label:          "SVOX Pico (pico2wave)",
			Available:      false,
			SupportsCustom: true,
			CanInstall:     true,
			InstallAction:  "install",
			InstallHint:    "sudo apt install libttspico-utils",
		})
	}

	// 3. Piper (local neural TTS — auto-downloadable without root on Linux & Windows)
	if bin, err := resolvePiperBinary(); err == nil {
		models := discoverPiperModels()
		avail := len(models) > 0
		if avail {
			customReady = true
			if bestHostEngine == "" {
				bestHostEngine = EnginePiper
			}
		}
		engines = append(engines, VoiceEngineInfo{
			ID:             EnginePiper,
			Label:          "Piper Neural TTS",
			Available:      avail,
			SupportsCustom: true,
			CanInstall:     !avail && (runtime.GOOS == "linux" || runtime.GOOS == "windows"),
			InstallAction:  "download",
			Binary:         bin,
			InstallHint:    "Download Piper Neural TTS + US/UK studio voice models (no sudo required)",
			Profiles:       models,
		})
	} else if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		engines = append(engines, VoiceEngineInfo{
			ID:             EnginePiper,
			Label:          "Piper Neural TTS",
			Available:      false,
			SupportsCustom: true,
			CanInstall:     true,
			InstallAction:  "download",
			InstallHint:    "Download Piper Neural TTS + US/UK studio voice models (no sudo required)",
		})
	}

	// 4. espeak-ng (or legacy espeak)
	if bin, err := exec.LookPath("espeak-ng"); err == nil {
		customReady = true
		if bestHostEngine == "" {
			bestHostEngine = EngineEspeakNG
		}
		engines = append(engines, VoiceEngineInfo{
			ID:             EngineEspeakNG,
			Label:          "eSpeak NG",
			Available:      true,
			SupportsCustom: true,
			Binary:         bin,
			Profiles:       discoverEspeakVoices(bin, EngineEspeakNG),
		})
	} else if bin, err := exec.LookPath("espeak"); err == nil {
		customReady = true
		if bestHostEngine == "" {
			bestHostEngine = EngineEspeak
		}
		engines = append(engines, VoiceEngineInfo{
			ID:             EngineEspeak,
			Label:          "eSpeak",
			Available:      true,
			SupportsCustom: true,
			Binary:         bin,
			Profiles:       discoverEspeakVoices(bin, EngineEspeak),
		})
	} else if runtime.GOOS == "linux" {
		engines = append(engines, VoiceEngineInfo{
			ID:             EngineEspeakNG,
			Label:          "eSpeak NG",
			Available:      false,
			SupportsCustom: true,
			CanInstall:     true,
			InstallAction:  "install",
			InstallHint:    "sudo apt install espeak-ng",
		})
	}

	// 5. Flite (Festival Lite)
	if bin, err := exec.LookPath("flite"); err == nil {
		customReady = true
		if bestHostEngine == "" {
			bestHostEngine = EngineFlite
		}
		engines = append(engines, VoiceEngineInfo{
			ID:             EngineFlite,
			Label:          "Flite (Festival Lite)",
			Available:      true,
			SupportsCustom: true,
			Binary:         bin,
			Profiles:       discoverFliteVoices(bin),
		})
	} else if runtime.GOOS == "linux" {
		engines = append(engines, VoiceEngineInfo{
			ID:             EngineFlite,
			Label:          "Flite (Festival Lite)",
			Available:      false,
			SupportsCustom: true,
			CanInstall:     true,
			InstallAction:  "install",
			InstallHint:    "sudo apt install flite",
		})
	}

	// 6. Windows SAPI (System.Speech via PowerShell — built-in on Windows!)
	if runtime.GOOS == "windows" {
		if psBin, err := exec.LookPath("powershell.exe"); err == nil {
			customReady = true
			if bestHostEngine == "" {
				bestHostEngine = EngineSAPI
			}
			engines = append(engines, VoiceEngineInfo{
				ID:             EngineSAPI,
				Label:          "Windows Speech (SAPI)",
				Available:      true,
				SupportsCustom: true,
				Binary:         psBin,
				Profiles:       discoverWindowsSAPIVoices(psBin),
			})
		}
	}

	// 7. macOS built-in `say`
	if runtime.GOOS == "darwin" {
		if bin, err := exec.LookPath("say"); err == nil {
			customReady = true
			if bestHostEngine == "" {
				bestHostEngine = EngineSay
			}
			engines = append(engines, VoiceEngineInfo{
				ID:             EngineSay,
				Label:          "macOS Speech (say)",
				Available:      true,
				SupportsCustom: true,
				Binary:         bin,
				Profiles: []VoiceProfileInfo{
					{ID: "Samantha", Label: "Samantha (US Female)", Engine: EngineSay, Lang: "en-US"},
					{ID: "Alex", Label: "Alex (US Male)", Engine: EngineSay, Lang: "en-US"},
					{ID: "Daniel", Label: "Daniel (UK Male)", Engine: EngineSay, Lang: "en-GB"},
					{ID: "Karen", Label: "Karen (AU Female)", Engine: EngineSay, Lang: "en-AU"},
				},
			})
		}
	}

	hint := ""
	if !customReady && runtime.GOOS == "linux" {
		hint = "To speak custom admin phrases or additional voice engines on Linux, install SVOX Pico (`sudo apt install libttspico-utils`) or eSpeak NG (`sudo apt install espeak-ng`). All 4 built-in presets work immediately with zero installs."
	}
	recEngine := EngineBuiltin
	if bestHostEngine != "" {
		recEngine = bestHostEngine
	}

	return VoiceCatalog{
		Presets:           AllPresets(),
		Engines:           engines,
		CustomReady:       customReady,
		RecommendedEngine: recEngine,
		InstallHint:       hint,
	}
}

// SynthesizePromptMulaw produces 8 kHz G.711 u-law audio and the resolved spoken phrase
// for the requested preset/level/custom text and voice engine/profile.
func SynthesizePromptMulaw(ctx context.Context, req PromptSynthesisRequest) ([]byte, string, error) {
	level := strings.TrimSpace(req.LevelKey)
	if !IsValidLevel(level) {
		level = LevelNormal
	}
	preset := NormalizePreset(req.Preset)
	phrase := strings.TrimSpace(req.Text)
	if phrase == "" {
		phrase = PresetLevelPhrase(preset, level, req.CustomPhrases)
	}
	if len(phrase) > 280 {
		phrase = phrase[:280]
	}

	speed := req.VoiceSpeed
	if speed <= 0 {
		speed = 1.0
	}
	if speed < 0.7 {
		speed = 0.7
	} else if speed > 1.4 {
		speed = 1.4
	}

	engine := NormalizeVoiceEngine(req.VoiceEngine)
	profile := strings.TrimSpace(req.VoiceProfile)

	// Decide whether embedded zero-dependency studio audio matches this request exactly.
	canUseBuiltin := IsBuiltinPreset(preset) && phrase == PresetLevelPhrase(preset, level, nil)
	useBuiltin := false
	switch engine {
	case EngineBuiltin:
		if canUseBuiltin {
			useBuiltin = true
		} else {
			return nil, phrase, errors.New("custom phrases require a host TTS voice engine (select Auto or install pico2wave / espeak-ng / flite)")
		}
	case EngineAuto:
		if canUseBuiltin && IsBuiltinProfile(profile) {
			useBuiltin = true
		}
	}

	if useBuiltin {
		ulaw, err := BuiltinPromptMulaw(preset, level, profile, speed)
		return ulaw, phrase, err
	}

	// Resolve host TTS engine for custom text or explicit host voice engine selection.
	targetEngine := engine
	if targetEngine == EngineAuto {
		targetEngine = firstAvailableHostEngine()
		if targetEngine == "" {
			if canUseBuiltin {
				ulaw, err := BuiltinPromptMulaw(preset, level, ProfileUSFemale, speed)
				return ulaw, phrase, err
			}
			return nil, phrase, errors.New("no host TTS engine found for custom phrases — install `sudo apt install libttspico-utils` or `sudo apt install espeak-ng`")
		}
	}

	cacheKey := fmt.Sprintf("%s|%s|%.2f|%s", targetEngine, profile, speed, phrase)
	if ulaw, ok := getCachedTTS(cacheKey); ok {
		return ulaw, phrase, nil
	}

	if ctx == nil {
		ctx = context.Background()
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	wavBytes, err := runHostTTS(sctx, targetEngine, profile, speed, phrase)
	if err != nil {
		return nil, phrase, err
	}
	ulaw, err := wavBytesToMulaw8k(wavBytes)
	if err != nil {
		return nil, phrase, fmt.Errorf("convert %s WAV to 8 kHz u-law: %w", targetEngine, err)
	}
	putCachedTTS(cacheKey, ulaw, phrase)
	return ulaw, phrase, nil
}

func firstAvailableHostEngine() string {
	if _, err := exec.LookPath("pico2wave"); err == nil {
		return EnginePico2Wave
	}
	if _, err := resolvePiperBinary(); err == nil && len(discoverPiperModels()) > 0 {
		return EnginePiper
	}
	if _, err := exec.LookPath("espeak-ng"); err == nil {
		return EngineEspeakNG
	}
	if _, err := exec.LookPath("espeak"); err == nil {
		return EngineEspeak
	}
	if _, err := exec.LookPath("flite"); err == nil {
		return EngineFlite
	}
	if runtime.GOOS == "windows" {
		if _, err := exec.LookPath("powershell.exe"); err == nil {
			return EngineSAPI
		}
	}
	if runtime.GOOS == "darwin" {
		if _, err := exec.LookPath("say"); err == nil {
			return EngineSay
		}
	}
	return ""
}

func runHostTTS(ctx context.Context, engine, profile string, speed float64, phrase string) ([]byte, error) {
	tmpFile, err := os.CreateTemp("", "sdr-voter-tts-*.wav")
	if err != nil {
		return nil, err
	}
	wavPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(wavPath)

	var cmd *exec.Cmd
	switch engine {
	case EnginePico2Wave:
		lang := sanitizeVoiceArg(profile)
		switch lang {
		case "en-US", "en-GB", "de-DE", "es-ES", "fr-FR", "it-IT":
		default:
			lang = "en-US"
		}
		cmd = exec.CommandContext(ctx, "pico2wave", "-l", lang, "-w", wavPath, phrase)

	case EngineEspeakNG, EngineEspeak:
		bin := "espeak-ng"
		if engine == EngineEspeak {
			bin = "espeak"
		}
		wpm := int(math.Round(165.0 * speed))
		if wpm < 95 {
			wpm = 95
		} else if wpm > 260 {
			wpm = 260
		}
		args := []string{"-w", wavPath, "-s", strconv.Itoa(wpm)}
		if v := sanitizeVoiceArg(profile); v != "" && !IsBuiltinProfile(v) {
			args = append(args, "-v", v)
		} else {
			args = append(args, "-v", "en-us")
		}
		args = append(args, "--", phrase)
		cmd = exec.CommandContext(ctx, bin, args...)

	case EngineFlite:
		args := []string{"-o", wavPath}
		if v := sanitizeVoiceArg(profile); v != "" && !IsBuiltinProfile(v) {
			args = append(args, "-voice", v)
		}
		args = append(args, "-t", phrase)
		cmd = exec.CommandContext(ctx, "flite", args...)

	case EnginePiper:
		piperBin, err := resolvePiperBinary()
		if err != nil {
			return nil, errors.New("Piper TTS binary is not installed yet — click Download Piper Neural TTS")
		}
		modelPath := resolvePiperModel(profile)
		if modelPath == "" {
			return nil, errors.New("no Piper .onnx voice model found — click Download Piper Neural TTS")
		}
		lengthScale := 1.0 / speed
		cmd = exec.CommandContext(ctx, piperBin, "--model", modelPath, "--length_scale", fmt.Sprintf("%.2f", lengthScale), "--output_file", wavPath)
		cmd.Stdin = strings.NewReader(phrase + "\n")

	case EngineSAPI:
		// Windows built-in System.Speech — pass text & voice via env vars (zero shell injection risk).
		rate := int(math.Round((speed - 1.0) * 8.0))
		if rate < -5 {
			rate = -5
		} else if rate > 5 {
			rate = 5
		}
		psScript := `Add-Type -AssemblyName System.Speech; ` +
			`$s = New-Object System.Speech.Synthesis.SpeechSynthesizer; ` +
			`if ($env:SDR_VOTER_TTS_VOICE) { try { $s.SelectVoice($env:SDR_VOTER_TTS_VOICE) } catch {} }; ` +
			`$s.Rate = [int]$env:SDR_VOTER_TTS_RATE; ` +
			`$s.SetOutputToWaveFile($env:SDR_VOTER_TTS_WAV); ` +
			`$s.Speak($env:SDR_VOTER_TTS_TEXT); ` +
			`$s.Dispose()`
		cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", psScript)
		v := profile
		if IsBuiltinProfile(v) {
			v = ""
		}
		cmd.Env = append(os.Environ(),
			"SDR_VOTER_TTS_TEXT="+phrase,
			"SDR_VOTER_TTS_VOICE="+v,
			"SDR_VOTER_TTS_RATE="+strconv.Itoa(rate),
			"SDR_VOTER_TTS_WAV="+wavPath,
		)

	case EngineSay:
		wpm := int(math.Round(175.0 * speed))
		args := []string{"-o", wavPath, "--data-format=LEI16@8000", "-r", strconv.Itoa(wpm)}
		if v := sanitizeVoiceArg(profile); v != "" && !IsBuiltinProfile(v) {
			args = append(args, "-v", v)
		}
		args = append(args, phrase)
		cmd = exec.CommandContext(ctx, "say", args...)

	default:
		return nil, fmt.Errorf("unsupported voice engine %q", engine)
	}

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("%s failed: %s", engine, msg)
		}
		return nil, fmt.Errorf("%s failed: %w", engine, err)
	}

	data, err := os.ReadFile(wavPath)
	if err != nil {
		return nil, err
	}
	if len(data) < 44 {
		return nil, fmt.Errorf("%s produced empty WAV output", engine)
	}
	return data, nil
}

func sanitizeVoiceArg(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || strings.HasPrefix(v, "-") {
		return ""
	}
	var b strings.Builder
	for _, r := range v {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '+' || r == '.' || r == ' ' {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func discoverEspeakVoices(bin, engineID string) []VoiceProfileInfo {
	profiles := []VoiceProfileInfo{
		{ID: "en-us", Label: "en-us — US English (Default)", Engine: engineID, Lang: "en-US"},
		{ID: "en-us+m3", Label: "en-us+m3 — US Male (Clear)", Engine: engineID, Lang: "en-US"},
		{ID: "en-us+f3", Label: "en-us+f3 — US Female (Clear)", Engine: engineID, Lang: "en-US"},
		{ID: "en-gb", Label: "en-gb — British English", Engine: engineID, Lang: "en-GB"},
		{ID: "en-gb+m2", Label: "en-gb+m2 — British Male", Engine: engineID, Lang: "en-GB"},
		{ID: "en-gb+f2", Label: "en-gb+f2 — British Female", Engine: engineID, Lang: "en-GB"},
		{ID: "en-us+whisper", Label: "en-us+whisper — Whisper", Engine: engineID, Lang: "en-US"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--voices=en").Output()
	if err != nil {
		return profiles
	}
	seen := make(map[string]bool, len(profiles))
	for _, p := range profiles {
		seen[strings.ToLower(p.ID)] = true
	}
	for i, line := range strings.Split(string(out), "\n") {
		if i == 0 {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		lang := fields[1]
		name := fields[3]
		if seen[strings.ToLower(lang)] {
			continue
		}
		seen[strings.ToLower(lang)] = true
		profiles = append(profiles, VoiceProfileInfo{
			ID:     lang,
			Label:  fmt.Sprintf("%s — %s", lang, name),
			Engine: engineID,
			Lang:   lang,
		})
		if len(profiles) >= 20 {
			break
		}
	}
	return profiles
}

func discoverFliteVoices(bin string) []VoiceProfileInfo {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "-lv").Output()
	if err != nil {
		return []VoiceProfileInfo{
			{ID: "slt", Label: "slt — US Female", Engine: EngineFlite, Lang: "en-US"},
			{ID: "rms", Label: "rms — US Male", Engine: EngineFlite, Lang: "en-US"},
			{ID: "kal16", Label: "kal16 — US Male (16 kHz)", Engine: EngineFlite, Lang: "en-US"},
		}
	}
	text := string(out)
	if idx := strings.Index(text, ":"); idx >= 0 {
		text = text[idx+1:]
	}
	var profiles []VoiceProfileInfo
	for _, name := range strings.Fields(text) {
		profiles = append(profiles, VoiceProfileInfo{
			ID:     name,
			Label:  fmt.Sprintf("%s (Flite)", name),
			Engine: EngineFlite,
			Lang:   "en",
		})
	}
	if len(profiles) == 0 {
		profiles = append(profiles, VoiceProfileInfo{ID: "kal16", Label: "kal16 (Flite)", Engine: EngineFlite, Lang: "en-US"})
	}
	return profiles
}

func piperModelDirs() []string {
	dirs := []string{
		filepath.Join(ManagedTTSDir(), "piper", "voices"),
		"/usr/share/piper-voices",
		"/opt/piper/voices",
		"voices",
	}
	if udir, err := os.UserConfigDir(); err == nil && udir != "" {
		dirs = append(dirs, filepath.Join(udir, "sdr-voter", "tts", "piper", "voices"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "share", "piper-voices"))
	}
	return dirs
}

func discoverPiperModels() []VoiceProfileInfo {
	dirs := piperModelDirs()
	seen := make(map[string]bool)
	var out []VoiceProfileInfo
	for _, d := range dirs {
		matches, _ := filepath.Glob(filepath.Join(d, "*.onnx"))
		for _, m := range matches {
			base := strings.TrimSuffix(filepath.Base(m), ".onnx")
			if seen[base] {
				continue
			}
			seen[base] = true
			out = append(out, VoiceProfileInfo{
				ID:     base,
				Label:  base + " (Piper Neural)",
				Engine: EnginePiper,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func resolvePiperModel(profile string) string {
	dirs := piperModelDirs()
	want := sanitizeVoiceArg(profile)
	var first string
	for _, d := range dirs {
		matches, _ := filepath.Glob(filepath.Join(d, "*.onnx"))
		for _, m := range matches {
			if first == "" {
				first = m
			}
			base := strings.TrimSuffix(filepath.Base(m), ".onnx")
			if want != "" && strings.EqualFold(base, want) {
				return m
			}
		}
	}
	return first
}

func discoverWindowsSAPIVoices(psBin string) []VoiceProfileInfo {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	script := `Add-Type -AssemblyName System.Speech; (New-Object System.Speech.Synthesis.SpeechSynthesizer).GetInstalledVoices() | ForEach-Object { $_.VoiceInfo.Name }`
	out, err := exec.CommandContext(ctx, psBin, "-NoProfile", "-NonInteractive", "-Command", script).Output()
	var profiles []VoiceProfileInfo
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			name := strings.TrimSpace(line)
			if name == "" {
				continue
			}
			profiles = append(profiles, VoiceProfileInfo{
				ID:     name,
				Label:  name + " (Windows SAPI)",
				Engine: EngineSAPI,
			})
		}
	}
	if len(profiles) == 0 {
		profiles = append(profiles, VoiceProfileInfo{ID: "", Label: "System Default Voice (Windows SAPI)", Engine: EngineSAPI})
	}
	return profiles
}

func getCachedTTS(key string) ([]byte, bool) {
	ttsCacheMu.Lock()
	defer ttsCacheMu.Unlock()
	ent, ok := ttsCache[key]
	if !ok {
		return nil, false
	}
	ent.usedAt = time.Now()
	ttsCache[key] = ent
	cp := make([]byte, len(ent.ulaw))
	copy(cp, ent.ulaw)
	return cp, true
}

func putCachedTTS(key string, ulaw []byte, phrase string) {
	ttsCacheMu.Lock()
	defer ttsCacheMu.Unlock()
	if len(ttsCache) >= maxTTSCacheEntries {
		var oldestK string
		var oldestT time.Time
		for k, v := range ttsCache {
			if oldestK == "" || v.usedAt.Before(oldestT) {
				oldestK = k
				oldestT = v.usedAt
			}
		}
		if oldestK != "" {
			delete(ttsCache, oldestK)
		}
	}
	cp := make([]byte, len(ulaw))
	copy(cp, ulaw)
	ttsCache[key] = ttsCacheEntry{ulaw: cp, phrase: phrase, usedAt: time.Now()}
}

// wavBytesToMulaw8k parses an uncompressed PCM WAV file (8/16/24/32-bit, mono/stereo, any sample rate),
// anti-alias resamples to 8 kHz mono, trims excessive dead air, normalizes to -18.5 dBFS, and encodes u-law.
func wavBytesToMulaw8k(wav []byte) ([]byte, error) {
	if len(wav) < 44 || string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return nil, errors.New("invalid RIFF/WAVE header")
	}
	var audioFmt, channels, bitsPerSample uint16
	var sampleRate uint32
	var pcmData []byte

	off := 12
	for off+8 <= len(wav) {
		chunkID := string(wav[off : off+4])
		chunkSize := int(binary.LittleEndian.Uint32(wav[off+4 : off+8]))
		off += 8
		if chunkSize < 0 || off+chunkSize > len(wav) {
			if chunkID == "data" && off < len(wav) {
				pcmData = wav[off:]
			}
			break
		}
		switch chunkID {
		case "fmt ":
			if chunkSize >= 16 {
				audioFmt = binary.LittleEndian.Uint16(wav[off : off+2])
				channels = binary.LittleEndian.Uint16(wav[off+2 : off+4])
				sampleRate = binary.LittleEndian.Uint32(wav[off+4 : off+8])
				bitsPerSample = binary.LittleEndian.Uint16(wav[off+14 : off+16])
			}
		case "data":
			pcmData = wav[off : off+chunkSize]
		}
		off += chunkSize
		if chunkSize%2 == 1 {
			off++
		}
	}

	if audioFmt != 1 || channels == 0 || sampleRate == 0 || len(pcmData) == 0 {
		return nil, fmt.Errorf("unsupported WAV format (fmt=%d ch=%d sr=%d bytes=%d)", audioFmt, channels, sampleRate, len(pcmData))
	}
	bytesPerSample := int(bitsPerSample / 8)
	if bytesPerSample < 1 || bytesPerSample > 4 {
		return nil, fmt.Errorf("unsupported WAV bit depth %d", bitsPerSample)
	}
	frameBytes := bytesPerSample * int(channels)
	nFrames := len(pcmData) / frameBytes
	if nFrames == 0 {
		return nil, errors.New("WAV contains zero audio frames")
	}

	mono := make([]float64, nFrames)
	for i := 0; i < nFrames; i++ {
		var sum float64
		for ch := 0; ch < int(channels); ch++ {
			pos := i*frameBytes + ch*bytesPerSample
			switch bytesPerSample {
			case 1:
				sum += (float64(pcmData[pos]) - 128.0) * 256.0
			case 2:
				sum += float64(int16(binary.LittleEndian.Uint16(pcmData[pos : pos+2])))
			case 3:
				v := int32(pcmData[pos]) | int32(pcmData[pos+1])<<8 | int32(int8(pcmData[pos+2]))<<16
				sum += float64(v) / 256.0
			case 4:
				v := int32(binary.LittleEndian.Uint32(pcmData[pos : pos+4]))
				sum += float64(v) / 65536.0
			}
		}
		mono[i] = sum / float64(channels)
	}

	// Resample cleanly to 8000 Hz using windowed box/triangle anti-aliasing when downsampling.
	var pcm8k []float64
	if sampleRate == SampleRateHz {
		pcm8k = mono
	} else {
		ratio := float64(sampleRate) / float64(SampleRateHz)
		outLen := int(math.Round(float64(len(mono)) / ratio))
		if outLen < 160 {
			outLen = 160
		}
		pcm8k = make([]float64, outLen)
		if ratio > 1.0 {
			// Triangle-windowed averaging across the source kernel to prevent aliasing.
			halfW := ratio
			for i := 0; i < outLen; i++ {
				center := (float64(i) + 0.5) * ratio
				lo := int(math.Floor(center - halfW))
				hi := int(math.Ceil(center + halfW))
				if lo < 0 {
					lo = 0
				}
				if hi >= len(mono) {
					hi = len(mono) - 1
				}
				var acc, wsum float64
				for j := lo; j <= hi; j++ {
					w := 1.0 - math.Abs(float64(j)-center)/halfW
					if w > 0 {
						acc += mono[j] * w
						wsum += w
					}
				}
				if wsum > 0 {
					pcm8k[i] = acc / wsum
				}
			}
		} else {
			for i := 0; i < outLen; i++ {
				pos := float64(i) * ratio
				idx := int(pos)
				frac := pos - float64(idx)
				if idx >= len(mono)-1 {
					pcm8k[i] = mono[len(mono)-1]
				} else {
					pcm8k[i] = mono[idx]*(1.0-frac) + mono[idx+1]*frac
				}
			}
		}
	}

	// Trim excessive leading/trailing silence (leave 50 ms lead-in and 100 ms tail).
	var peak float64
	for _, v := range pcm8k {
		if a := math.Abs(v); a > peak {
			peak = a
		}
	}
	thresh := math.Max(120.0, peak*0.015)
	first := 0
	for first < len(pcm8k) && math.Abs(pcm8k[first]) < thresh {
		first++
	}
	last := len(pcm8k) - 1
	for last > first && math.Abs(pcm8k[last]) < thresh {
		last--
	}
	if first < last {
		lo := first - 400
		if lo < 0 {
			lo = 0
		}
		hi := last + 800
		if hi > len(pcm8k) {
			hi = len(pcm8k)
		}
		pcm8k = pcm8k[lo:hi]
	}

	return floatPCMToNormalizedMulaw(pcm8k), nil
}
