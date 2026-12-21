package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

	// 6. Automated high-rate login attempts (>=3 attempts in <2s) from another IP gets auto-blocked.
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
		t.Fatalf("expected high-rate login IP 198.51.100.77 to be auto-blocked (403), got %d", checkBanResp.StatusCode)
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

	// 8. Verify setting audit max size (KB) and clearing all audit logs via admin endpoints.
	limResp, err := adminCli.Post(baseURL+"/api/admin/audit/config", "application/json", strings.NewReader(`{"max_size_kb":128}`))
	if err != nil || limResp.StatusCode != 200 {
		t.Fatalf("POST /api/admin/audit/config failed: err=%v status=%v", err, limResp.StatusCode)
	}
	limResp.Body.Close()

	clrResp, err := adminCli.Post(baseURL+"/api/admin/audit/clear", "application/json", nil)
	if err != nil || clrResp.StatusCode != 200 {
		t.Fatalf("POST /api/admin/audit/clear failed: err=%v status=%v", err, clrResp.StatusCode)
	}
	var clrData struct {
		Events []web.AuditEvent `json:"events"`
		Stats  web.AuditStats   `json:"stats"`
	}
	_ = json.NewDecoder(clrResp.Body).Decode(&clrData)
	clrResp.Body.Close()
	if len(clrData.Events) != 1 || clrData.Events[0].Type != "audit_cleared" || !strings.Contains(clrData.Events[0].Details, "Logs cleared by admin") || clrData.Stats.MaxSizeKB != 128 {
		t.Fatalf("unexpected audit state after clear+limit: events=%+v stats=%+v", clrData.Events, clrData.Stats)
	}
}

func TestAuditLogAutoTrimAndPersistence(t *testing.T) {
	dir := t.TempDir()
	sm, err := web.NewSecurityManager(dir)
	if err != nil {
		t.Fatalf("NewSecurityManager: %v", err)
	}
	// Reject negative values.
	if _, err := sm.SetAuditMaxSizeKB(-1); err == nil {
		t.Fatalf("expected error for negative max size")
	}
	// Allow arbitrary large values (e.g., 500 MB) and custom small values (e.g., 16 KB).
	if _, err := sm.SetAuditMaxSizeKB(512000); err != nil {
		t.Fatalf("SetAuditMaxSizeKB(512000): %v", err)
	}
	if _, err := sm.SetAuditMaxSizeKB(16); err != nil {
		t.Fatalf("SetAuditMaxSizeKB(16): %v", err)
	}
	// Write enough events (> 35 KB) to trigger automatic trimming below 16 KB.
	pad := strings.Repeat("A", 300)
	for i := 0; i < 120; i++ {
		sm.LogAudit(web.AuditEvent{
			Type:    "visit",
			IP:      "192.0.2.10",
			Details: pad,
		})
	}
	st := sm.AuditStats()
	if st.MaxSizeKB != 16 || st.SizeBytes > 16*1024 || st.SizeBytes == 0 {
		t.Fatalf("expected audit log auto-trimmed <= 16 KB, got %+v", st)
	}

	// Verify 0 (unlimited) persists across restart along with surviving audit_cleared entry.
	if _, err := sm.SetAuditMaxSizeKB(0); err != nil {
		t.Fatalf("SetAuditMaxSizeKB(0): %v", err)
	}
	if err := sm.ClearAuditLog("sysop", "203.0.113.5"); err != nil {
		t.Fatalf("ClearAuditLog: %v", err)
	}
	sm2, err := web.NewSecurityManager(dir)
	if err != nil {
		t.Fatalf("reload NewSecurityManager: %v", err)
	}
	st2 := sm2.AuditStats()
	evs := sm2.AuditEvents(10)
	if st2.MaxSizeKB != 0 {
		t.Fatalf("expected persisted max_size_kb=0 (unlimited) after reload, got %d", st2.MaxSizeKB)
	}
	if len(evs) != 1 || evs[0].Type != "audit_cleared" || !strings.Contains(evs[0].Details, "Logs cleared by sysop from 203.0.113.5") {
		t.Fatalf("expected single persisted audit_cleared event after reload, got %+v", evs)
	}
}

func TestClientIPExtractsCloudflareAndProxyHeadersSafely(t *testing.T) {
	// 1. Cloudflare Tunnel / LAN reverse proxy on private IP -> trusts CF-Connecting-IP
	r1, _ := http.NewRequest(http.MethodGet, "/", nil)
	r1.RemoteAddr = "192.168.1.50:54321"
	r1.Header.Set("CF-Connecting-IP", "203.0.113.42")
	r1.Header.Set("X-Forwarded-For", "198.51.100.1, 192.168.1.50")
	if got := web.ClientIP(r1); got != "203.0.113.42" {
		t.Fatalf("expected CF-Connecting-IP 203.0.113.42 from LAN cloudflared proxy, got %q", got)
	}

	// 2. Direct Cloudflare edge proxy IP -> trusts CF-Connecting-IP
	r2, _ := http.NewRequest(http.MethodGet, "/", nil)
	r2.RemoteAddr = "172.64.10.5:44321"
	r2.Header.Set("CF-Connecting-IP", "198.51.100.88")
	if got := web.ClientIP(r2); got != "198.51.100.88" {
		t.Fatalf("expected CF-Connecting-IP 198.51.100.88 from Cloudflare edge, got %q", got)
	}

	// 3. Untrusted direct public attacker trying to spoof CF-Connecting-IP -> MUST ignore spoofed header!
	r3, _ := http.NewRequest(http.MethodGet, "/", nil)
	r3.RemoteAddr = "203.0.113.99:12345"
	r3.Header.Set("CF-Connecting-IP", "127.0.0.1")
	r3.Header.Set("X-Forwarded-For", "127.0.0.1")
	if got := web.ClientIP(r3); got != "203.0.113.99" {
		t.Fatalf("expected untrusted peer to ignore spoofed headers and return 203.0.113.99, got %q", got)
	}
}

func TestDiffConfigsIncludesChannelBWHz(t *testing.T) {
	oldCfg := config.Default()
	newCfg := oldCfg
	newCfg.SDR.SampleRateHz = 960000
	newCfg.DSP.ChannelBWHz = 15000
	diff := web.DiffConfigs(oldCfg, newCfg)
	if !strings.Contains(diff, "dsp.channel_bw_hz: 12500 -> 15000") {
		t.Fatalf("expected diff to include dsp.channel_bw_hz change, got %q", diff)
	}
}

func TestUserInviteLinksLifecycleAndPersistence(t *testing.T) {
	dir := t.TempDir()
	sm, err := web.NewSecurityManager(dir)
	if err != nil {
		t.Fatalf("NewSecurityManager: %v", err)
	}
	if _, err := sm.CreateUser("rootadmin", "AdminPass123!", "admin", "bootstrap"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Reject out-of-range TTLs (< 5m or > 7d).
	if _, _, err := sm.CreateInvite("operator", "", "rootadmin", 2*time.Minute); err == nil {
		t.Fatal("expected error for TTL < 5m")
	}
	if _, _, err := sm.CreateInvite("operator", "", "rootadmin", 10*24*time.Hour); err == nil {
		t.Fatal("expected error for TTL > 7d")
	}

	// Create valid invite and verify plaintext token is never written to disk.
	inv, token, err := sm.CreateInvite("operator", "k7test", "rootadmin", 15*time.Minute)
	if err != nil || token == "" || inv.ID == "" {
		t.Fatalf("CreateInvite failed: inv=%+v err=%v", inv, err)
	}
	rawDisk, err := os.ReadFile(filepath.Join(dir, "invites.json"))
	if err != nil {
		t.Fatalf("read invites.json: %v", err)
	}
	if strings.Contains(string(rawDisk), token) {
		t.Fatal("plaintext invite token must never be persisted to disk")
	}

	// Reload from disk and validate invite survives restart.
	sm2, err := web.NewSecurityManager(dir)
	if err != nil {
		t.Fatalf("reload NewSecurityManager: %v", err)
	}
	val, err := sm2.ValidateInvite(token)
	if err != nil || val.Role != "operator" || val.UsernameHint != "k7test" {
		t.Fatalf("ValidateInvite after reload failed: val=%+v err=%v", val, err)
	}

	// Redeem invite -> creates user, authenticates, and consumes token (single-use).
	u, _, err := sm2.RedeemInvite(token, "k7test", "OperatorPass123!")
	if err != nil || u.Username != "k7test" || u.Role != "operator" {
		t.Fatalf("RedeemInvite failed: u=%+v err=%v", u, err)
	}
	if _, err := sm2.Authenticate("127.0.0.1", "test-agent", "k7test", "OperatorPass123!"); err != nil {
		t.Fatalf("expected redeemed user to authenticate: %v", err)
	}
	if _, err := sm2.ValidateInvite(token); err == nil {
		t.Fatal("expected consumed invite token to fail validation")
	}
	if _, _, err := sm2.RedeemInvite(token, "otheruser", "AnotherPass123!"); err == nil {
		t.Fatal("expected consumed invite token to reject replay")
	}

	// Create and revoke a second invite.
	inv2, tok2, err := sm2.CreateInvite("admin", "", "rootadmin", 24*time.Hour)
	if err != nil {
		t.Fatalf("CreateInvite 2: %v", err)
	}
	if err := sm2.RevokeInvite(inv2.ID); err != nil {
		t.Fatalf("RevokeInvite: %v", err)
	}
	if _, err := sm2.ValidateInvite(tok2); err == nil {
		t.Fatal("expected revoked invite token to fail validation")
	}
}
