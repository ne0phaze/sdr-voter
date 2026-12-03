package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/engine"
	"github.com/ne0phaze/sdr-voter/internal/web"
)

func TestWebServerPresetsStartCaptureDiagnosticsAndStop(t *testing.T) {
	cfg := config.Default()
	cfg.SDR.FrequencyHz = 146340000
	cfg.SDR.SynthProfile = "steady"
	cfg.SDR.SynthCTCSSHz = 100.0
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 100.0

	eng := engine.New("test", cfg)
	defer eng.Stop()

	srv := web.NewServer(eng, "127.0.0.1:0")
	baseURL, err := srv.Start()
	if err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	defer srv.Shutdown(context.Background())

	// 1. Index HTML loads and embeds UI.
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "sdr-voter") {
		t.Fatalf("unexpected / response: status=%d", resp.StatusCode)
	}

	// 2. Default presets include generic 2m Simplex & NOAA WX, and custom presets can be saved/deleted.
	resp, err = http.Get(baseURL + "/api/presets")
	if err != nil {
		t.Fatalf("GET /api/presets: %v", err)
	}
	var presetsResp web.PresetsResponse
	if err := json.NewDecoder(resp.Body).Decode(&presetsResp); err != nil {
		t.Fatalf("decode presets: %v", err)
	}
	resp.Body.Close()

	var foundSimplex, foundWX bool
	for _, p := range presetsResp.Presets {
		if p.FrequencyHz == 146520000 {
			foundSimplex = true
		}
		if p.FrequencyHz == 162550000 {
			foundWX = true
		}
	}
	if !foundSimplex || !foundWX {
		t.Fatalf("expected generic 2m Simplex & NOAA WX presets, got %+v", presetsResp.Presets)
	}

	// Save a custom repeater preset and verify it appears at the top of /api/presets.
	savePreset, err := http.Post(baseURL+"/api/presets/custom", "application/json",
		strings.NewReader(`{"label":"W1AW 2m Voter RX (146.340 MHz)","frequency_hz":146340000,"ctcss_hz":100.0,"squelch_mode":"ctcss"}`))
	if err != nil || savePreset.StatusCode != 200 {
		t.Fatalf("POST /api/presets/custom failed: err=%v status=%v", err, savePreset.StatusCode)
	}
	var savedList web.PresetsResponse
	_ = json.NewDecoder(savePreset.Body).Decode(&savedList)
	savePreset.Body.Close()
	if len(savedList.Presets) == 0 || !savedList.Presets[0].Custom || savedList.Presets[0].FrequencyHz != 146340000 {
		t.Fatalf("expected saved custom preset first in list, got %+v", savedList.Presets)
	}

	// 3. Start receiver via POST /api/start & start WAV diagnostic capture.
	payload, _ := json.Marshal(map[string]any{"config": cfg})
	resp, err = http.Post(baseURL+"/api/start", "application/json", bytes.NewReader(payload))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /api/start failed: err=%v status=%v", err, resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = http.Post(baseURL+"/api/capture/start", "application/json", nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /api/capture/start failed: err=%v", err)
	}
	resp.Body.Close()

	deadline := time.Now().Add(2 * time.Second)
	var locked bool
	for time.Now().Before(deadline) {
		st := eng.State()
		if st.HasTelemetry && st.Latest.SquelchOpen && st.Latest.CTCSSMatched && st.Latest.CTCSSDetectedHz == 100.0 {
			locked = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !locked {
		t.Fatalf("receiver did not lock onto 100.0 Hz PL tone: state=%+v", eng.State())
	}

	// 4. Stop capture and download WAV + Diagnostic JSON + TOML.
	resp, _ = http.Post(baseURL+"/api/capture/stop", "application/json", nil)
	resp.Body.Close()

	wavResp, err := http.Get(baseURL + "/api/capture.wav")
	if err != nil || wavResp.StatusCode != 200 {
		t.Fatalf("GET /api/capture.wav failed: err=%v", err)
	}
	wavBytes, _ := io.ReadAll(wavResp.Body)
	wavResp.Body.Close()
	if len(wavBytes) <= 44 || string(wavBytes[0:4]) != "RIFF" {
		t.Fatalf("expected valid WAV header, got len=%d", len(wavBytes))
	}

	diagResp, err := http.Get(baseURL + "/api/diagnostics.json")
	if err != nil || diagResp.StatusCode != 200 {
		t.Fatalf("GET /api/diagnostics.json failed: err=%v", err)
	}
	diagBytes, _ := io.ReadAll(diagResp.Body)
	diagResp.Body.Close()
	if !strings.Contains(string(diagBytes), `"snapshots"`) {
		t.Fatalf("diagnostic JSON missing snapshots")
	}

	tomlResp, err := http.Get(baseURL + "/api/config.toml")
	if err != nil || tomlResp.StatusCode != 200 {
		t.Fatalf("GET /api/config.toml failed: err=%v", err)
	}
	tomlBytes, _ := io.ReadAll(tomlResp.Body)
	tomlResp.Body.Close()
	if !strings.Contains(string(tomlBytes), "frequency_hz = 146340000") {
		t.Fatalf("exported TOML missing configured frequency: %s", string(tomlBytes))
	}

	// 4b. Test raw IQ (.cu8) capture endpoints.
	resp, err = http.Post(baseURL+"/api/iq/start", "application/json", nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /api/iq/start failed: err=%v", err)
	}
	resp.Body.Close()
	time.Sleep(120 * time.Millisecond)
	resp, err = http.Post(baseURL+"/api/iq/stop", "application/json", nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /api/iq/stop failed: err=%v", err)
	}
	resp.Body.Close()

	iqResp, err := http.Get(baseURL + "/api/capture.cu8")
	if err != nil || iqResp.StatusCode != 200 {
		t.Fatalf("GET /api/capture.cu8 failed: err=%v status=%v", err, iqResp.StatusCode)
	}
	iqBytes, _ := io.ReadAll(iqResp.Body)
	iqResp.Body.Close()
	if len(iqBytes) < 1000 || len(iqBytes)%2 != 0 {
		t.Fatalf("expected non-empty even-length cu8 IQ capture, got %d bytes", len(iqBytes))
	}

	// 4c. Test TOML config import endpoint.
	impResp, err := http.Post(baseURL+"/api/config/import", "text/plain", bytes.NewReader(tomlBytes))
	if err != nil || impResp.StatusCode != 200 {
		t.Fatalf("POST /api/config/import failed: err=%v status=%v", err, impResp.StatusCode)
	}
	impResp.Body.Close()

	// 4d. Test Reset RF/Audio/Squelch Defaults endpoint preserves freq/PL while restoring manual 35.0 dB + 0.8x audio + 240 kSPS.
	rstResp, err := http.Post(baseURL+"/api/config/reset-defaults", "application/json", nil)
	if err != nil || rstResp.StatusCode != 200 {
		t.Fatalf("POST /api/config/reset-defaults failed: err=%v status=%v", err, rstResp.StatusCode)
	}
	var rstData struct {
		Config config.Config `json:"config"`
	}
	if err := json.NewDecoder(rstResp.Body).Decode(&rstData); err != nil {
		t.Fatalf("decode reset-defaults: %v", err)
	}
	rstResp.Body.Close()
	if rstData.Config.SDR.FrequencyHz != 146340000 || rstData.Config.SDR.SampleRateHz != 240000 || rstData.Config.SDR.GainMode != "manual" || rstData.Config.SDR.GainDB != 35.0 || !rstData.Config.SDR.LowLatencyUSB || rstData.Config.DSP.AudioGain != 0.8 || rstData.Config.DSP.Deemphasis {
		t.Fatalf("unexpected config after reset-defaults: sdr=%+v dsp=%+v", rstData.Config.SDR, rstData.Config.DSP)
	}

	// 4e. Test live audio gain update endpoint (/api/audio-gain) without restarting engine.
	agResp, err := http.Post(baseURL+"/api/audio-gain", "application/json", strings.NewReader(`{"audio_gain":1.45}`))
	if err != nil || agResp.StatusCode != 200 {
		t.Fatalf("POST /api/audio-gain failed: err=%v status=%v", err, agResp.StatusCode)
	}
	var agData struct {
		Config config.Config `json:"config"`
	}
	if err := json.NewDecoder(agResp.Body).Decode(&agData); err != nil {
		t.Fatalf("decode audio-gain: %v", err)
	}
	agResp.Body.Close()
	if agData.Config.DSP.AudioGain != 1.45 {
		t.Fatalf("expected live audio_gain=1.45, got %.2f", agData.Config.DSP.AudioGain)
	}
	badAGResp, err := http.Post(baseURL+"/api/audio-gain", "application/json", strings.NewReader(`{"audio_gain":9.9}`))
	if err != nil || badAGResp.StatusCode != 400 {
		t.Fatalf("expected 400 for out-of-range audio_gain, got err=%v status=%v", err, badAGResp.StatusCode)
	}
	badAGResp.Body.Close()

	// 4f. Test live RTCM voter buffer update endpoint (/api/voter-buffer).
	bufResp, err := http.Post(baseURL+"/api/voter-buffer", "application/json", strings.NewReader(`{"tx_buffer_samples":640}`))
	if err != nil || bufResp.StatusCode != 200 {
		t.Fatalf("POST /api/voter-buffer failed: err=%v status=%v", err, bufResp.StatusCode)
	}
	var bufData struct {
		Config config.Config `json:"config"`
	}
	if err := json.NewDecoder(bufResp.Body).Decode(&bufData); err != nil {
		t.Fatalf("decode voter-buffer: %v", err)
	}
	bufResp.Body.Close()
	if bufData.Config.Voter.TxBufferSamples != 640 {
		t.Fatalf("expected live tx_buffer_samples=640, got %d", bufData.Config.Voter.TxBufferSamples)
	}
	badBufResp, err := http.Post(baseURL+"/api/voter-buffer", "application/json", strings.NewReader(`{"tx_buffer_samples":9999}`))
	if err != nil || badBufResp.StatusCode != 400 {
		t.Fatalf("expected 400 for out-of-range tx_buffer_samples, got err=%v status=%v", err, badBufResp.StatusCode)
	}
	badBufResp.Body.Close()

	// 4g. Test on-demand non-intrusive USB SDR detection endpoint (/api/sdr/devices).
	devResp, err := http.Get(baseURL + "/api/sdr/devices")
	if err != nil || devResp.StatusCode != 200 {
		t.Fatalf("GET /api/sdr/devices failed: err=%v status=%v", err, devResp.StatusCode)
	}
	var devData struct {
		Devices []any  `json:"devices"`
		Method  string `json:"method"`
	}
	if err := json.NewDecoder(devResp.Body).Decode(&devData); err != nil {
		t.Fatalf("decode /api/sdr/devices: %v", err)
	}
	devResp.Body.Close()
	if devData.Method == "" {
		t.Fatal("expected non-empty detection method from /api/sdr/devices")
	}

	// 5. Stop receiver via POST /api/stop.
	stopResp, err := http.Post(baseURL+"/api/stop", "application/json", nil)
	if err != nil || stopResp.StatusCode != 200 {
		t.Fatalf("POST /api/stop failed: err=%v", err)
	}
	stopResp.Body.Close()
	if eng.State().Running {
		t.Fatal("expected engine stopped after POST /api/stop")
	}
}
