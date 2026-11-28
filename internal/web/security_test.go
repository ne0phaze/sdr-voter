package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"

	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/dsp"
	"github.com/ne0phaze/sdr-voter/internal/engine"
	"github.com/ne0phaze/sdr-voter/internal/web"
)

func TestSpectrumAnalyzerDetectsCarrierPeak(t *testing.T) {
	sa := dsp.NewSpectrumAnalyzer()
	iq := make([]complex64, dsp.SpectrumBins)
	// Tone at +6 kHz on 48 kHz baseband -> bin 64 + (6000/48000)*128 = bin 80
	for i := range iq {
		ph := 2.0 * math.Pi * 6000.0 * float64(i) / 48000.0
		iq[i] = complex(float32(0.5*math.Cos(ph)), float32(0.5*math.Sin(ph)))
	}
	bins := sa.Compute(iq)
	if len(bins) != dsp.SpectrumBins {
		t.Fatalf("expected %d bins, got %d", dsp.SpectrumBins, len(bins))
	}
	maxBin, maxVal := 0, -200
	for i, v := range bins {
		if v > maxVal {
			maxVal = v
			maxBin = i
		}
	}
	if maxBin != 80 {
		t.Fatalf("expected peak at bin 80 (+6 kHz), got bin %d (%d dBFS)", maxBin, maxVal)
	}
	if maxVal < -10 || bins[10] > -60 {
		t.Fatalf("expected strong peak (>-10 dBFS) and low floor (<-60 dBFS), got peak=%d floor=%d", maxVal, bins[10])
	}
}

func TestWebSecurityAuthAccountsVulnScannerAutoBlockAndAuditLog(t *testing.T) {
	cfg := config.Default()
	cfg.Voter.Host = "10.9.8.7"
	cfg.Voter.ClientPassword = "super-secret-voter-pw"
	eng := engine.New("test", cfg)
	defer eng.Stop()

	srv := web.NewServer(eng, "127.0.0.1:0")
	if err := srv.EnableSecurity(t.TempDir()); err != nil {
		t.Fatalf("EnableSecurity: %v", err)
	}
	baseURL, err := srv.Start()
	if err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	defer srv.Shutdown(context.Background())

	// 1. Public signal stats endpoint works WITHOUT login and NEVER leaks passwords or voter IP.
	pubResp, err := http.Get(baseURL + "/api/public/state")
	if err != nil || pubResp.StatusCode != 200 {
		t.Fatalf("GET /api/public/state failed: err=%v status=%v", err, pubResp.StatusCode)
	}
	var pubBuf bytes.Buffer
	_, _ = pubBuf.ReadFrom(pubResp.Body)
	pubResp.Body.Close()
	if strings.Contains(pubBuf.String(), "super-secret") || strings.Contains(pubBuf.String(), "10.9.8.7") {
		t.Fatalf("public state leaked sensitive config: %s", pubBuf.String())
	}

	// 2. Protected endpoints MUST reject unauthenticated requests with 401.
	unauthResp, err := http.Get(baseURL + "/api/state")
	if err != nil || unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /api/state, got err=%v status=%v", err, unauthResp.StatusCode)
	}
	unauthResp.Body.Close()

	// 3. Bootstrap initial Admin account (allowed from localhost), then verify bootstrap permanently locks (403).
	jar, _ := cookiejar.New(nil)
	adminCli := &http.Client{Jar: jar}
	bootResp, err := adminCli.Post(baseURL+"/api/auth/bootstrap", "application/json",
		strings.NewReader(`{"username":"admin","password":"StrongPassword123!"}`))
	if err != nil || bootResp.StatusCode != 200 {
		t.Fatalf("POST /api/auth/bootstrap failed: err=%v status=%v", err, bootResp.StatusCode)
	}
	bootResp.Body.Close()

	boot2, _ := adminCli.Post(baseURL+"/api/auth/bootstrap", "application/json",
		strings.NewReader(`{"username":"hacker","password":"Password123!"}`))
	if boot2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected second bootstrap to return 403, got %d", boot2.StatusCode)
	}
	boot2.Body.Close()

	// 4. Authenticated admin can create an operator account and apply settings (audited with diff + redacted password).
	cuResp, err := adminCli.Post(baseURL+"/api/admin/users", "application/json",
		strings.NewReader(`{"username":"op1","password":"OperatorPass99!","role":"operator"}`))
	if err != nil || cuResp.StatusCode != 200 {
		t.Fatalf("create operator failed: err=%v status=%v", err, cuResp.StatusCode)
	}
	cuResp.Body.Close()

	cfg2 := cfg
	cfg2.SDR.FrequencyHz = 146360000
	cfg2.Voter.ClientPassword = "rotated-secret-pw"
	payload, _ := json.Marshal(map[string]any{"config": cfg2})
	stResp, err := adminCli.Post(baseURL+"/api/start", "application/json", bytes.NewReader(payload))
	if err != nil || stResp.StatusCode != 200 {
		t.Fatalf("authenticated POST /api/start failed: err=%v status=%v", err, stResp.StatusCode)
	}
	stResp.Body.Close()

	// 5. Vuln scanner probe from an external IP (via X-Forwarded-For from loopback proxy) gets auto-blocked (403)!
	probeReq, _ := http.NewRequest(http.MethodGet, baseURL+"/wp-admin/install.php", nil)
	probeReq.Header.Set("X-Forwarded-For", "203.0.113.55")
	probeResp, err := http.DefaultClient.Do(probeReq)
	if err != nil || probeResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 auto-block on /wp-admin vuln probe, got err=%v status=%v", err, probeResp.StatusCode)
	}
	probeResp.Body.Close()

	// Follow-up normal request from that same blocked IP MUST still be blocked (403)!
	followReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/public/state", nil)
	followReq.Header.Set("X-Forwarded-For", "203.0.113.55")
	followResp, err := http.DefaultClient.Do(followReq)
	if err != nil || followResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected banned IP 203.0.113.55 to remain blocked (403), got err=%v status=%v", err, followResp.StatusCode)
	}
	followResp.Body.Close()

	// 6. Rapid non-human login pounding (>=3 attempts in <2s) from another IP gets auto-blocked!
	for i := 0; i < 3; i++ {
		lr, _ := http.NewRequest(http.MethodPost, baseURL+"/api/auth/login",
			strings.NewReader(`{"username":"admin","password":"wrong-password"}`))
		lr.Header.Set("Content-Type", "application/json")
		lr.Header.Set("X-Forwarded-For", "198.51.100.77")
		resp, _ := http.DefaultClient.Do(lr)
		resp.Body.Close()
	}
	checkBanReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/public/state", nil)
	checkBanReq.Header.Set("X-Forwarded-For", "198.51.100.77")
	checkBanResp, _ := http.DefaultClient.Do(checkBanReq)
	if checkBanResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected rapid-pounding IP 198.51.100.77 to be auto-blocked (403), got %d", checkBanResp.StatusCode)
	}
	checkBanResp.Body.Close()

	// 7. Verify Audit Log captured login, user creation, config diff (with password redacted!), and both auto-blocks!
	audResp, err := adminCli.Get(baseURL + "/api/admin/audit")
	if err != nil || audResp.StatusCode != 200 {
		t.Fatalf("GET /api/admin/audit failed: err=%v status=%v", err, audResp.StatusCode)
	}
	var audData struct {
		Events []web.AuditEvent `json:"events"`
	}
	if err := json.NewDecoder(audResp.Body).Decode(&audData); err != nil {
		t.Fatalf("decode audit: %v", err)
	}
	audResp.Body.Close()

	var sawCfgDiff, sawVuln, sawRapidBlock bool
	for _, ev := range audData.Events {
		if strings.Contains(ev.Details, "rotated-secret-pw") {
			t.Fatalf("audit log leaked raw password: %+v", ev)
		}
		if ev.Type == "config_changed" && strings.Contains(ev.Details, "146360000") && strings.Contains(ev.Details, "voter.client_password: [updated]") {
			sawCfgDiff = true
		}
		if ev.Type == "vuln_probe" && ev.IP == "203.0.113.55" {
			sawVuln = true
		}
		if ev.Type == "ip_blocked" && ev.IP == "198.51.100.77" {
			sawRapidBlock = true
		}
	}
	if !sawCfgDiff || !sawVuln || !sawRapidBlock {
		t.Fatalf("missing expected audit events: cfgDiff=%v vuln=%v rapidBlock=%v (events=%d)", sawCfgDiff, sawVuln, sawRapidBlock, len(audData.Events))
	}
}
