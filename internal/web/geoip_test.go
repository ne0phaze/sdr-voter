package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/engine"
)

func TestGeoIPSpecialRangesInstant(t *testing.T) {
	g := NewGeoIPLookup()
	g.disabled = true

	cases := []struct {
		ip     string
		wantCC string
		subISP string
	}{
		{"127.0.0.1", "LOCAL", "Loopback"},
		{"192.168.1.50", "LAN", "Private"},
		{"100.80.1.5", "VPN", "Tailscale"},
		{"44.25.141.37", "AMPR", "AMPRNet"},
	}
	for _, tc := range cases {
		info, ok := g.LookupImmediate(tc.ip, "")
		if !ok {
			t.Fatalf("expected immediate classification for %s", tc.ip)
		}
		if info.CountryCode != tc.wantCC || !strings.Contains(info.ISP, tc.subISP) {
			t.Fatalf("ip %s: got %+v, want cc=%q isp containing %q", tc.ip, info, tc.wantCC, tc.subISP)
		}
	}
}

func TestGeoIPAsyncBackfillsAuditAndBans(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"country":"United States","country_code":"US","connection":{"isp":"Example Fiber ISP"}}`))
	}))
	defer srv.Close()

	sm, err := NewSecurityManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewSecurityManager: %v", err)
	}
	sm.geo.primaryBase = srv.URL
	sm.geo.fallbackBase = ""

	const pubIP = "203.0.113.42"
	probeReq := httptest.NewRequest(http.MethodGet, "/.env", nil)
	probeReq.RemoteAddr = pubIP + ":54321"
	if blocked, _ := sm.CheckRequest(probeReq); !blocked {
		t.Fatalf("expected vuln probe from %s to be blocked", pubIP)
	}

	deadline := time.Now().Add(2 * time.Second)
	var got AuditEvent
	var gotBan IPBan
	for time.Now().Before(deadline) {
		evs := sm.AuditEvents(10)
		bans := sm.ListBans()
		if len(evs) > 0 && evs[0].CountryCode == "US" && evs[0].ISP == "Example Fiber ISP" &&
			len(bans) > 0 && bans[0].CountryCode == "US" && bans[0].ISP == "Example Fiber ISP" {
			got = evs[0]
			gotBan = bans[0]
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got.CountryCode != "US" || got.ISP != "Example Fiber ISP" {
		t.Fatalf("expected async GeoIP backfill on audit (US / Example Fiber ISP), got %+v", sm.AuditEvents(10))
	}
	if gotBan.CountryCode != "US" || gotBan.ISP != "Example Fiber ISP" {
		t.Fatalf("expected async GeoIP backfill on bans (US / Example Fiber ISP), got %+v", sm.ListBans())
	}
}

func TestPublicStateOmitsVersionOSAndArch(t *testing.T) {
	eng := engine.New("v9.9.9-test", config.Default())
	defer eng.Stop()
	srv := NewServer(eng, "127.0.0.1:0")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/public/state", nil)
	srv.handlePublicState(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("unmarshal public state: %v", err)
	}
	for _, forbidden := range []string{"version", "os", "arch"} {
		if _, exists := m[forbidden]; exists {
			t.Fatalf("public state must not expose %q (body=%s)", forbidden, rec.Body.String())
		}
	}
}
