package notify

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

func TestDetectWebhookPlatform(t *testing.T) {
	cases := []struct {
		plat, url, want string
	}{
		{"auto", "https://discord.com/api/webhooks/123/abc", "discord"},
		{"auto", "https://hooks.slack.com/services/T0/B0/XX", "slack"},
		{"auto", "https://ntfy.sh/my-topic-123", "ntfy"},
		{"auto", "https://api.pushover.net/1/messages.json", "pushover"},
		{"auto", "https://example.org/hooks/sdr", "generic"},
		{"ntfy", "https://alerts.myhost.org/repeater", "ntfy"},
	}
	for _, tc := range cases {
		if got := DetectWebhookPlatform(tc.plat, tc.url); got != tc.want {
			t.Fatalf("DetectWebhookPlatform(%q, %q) = %q, want %q", tc.plat, tc.url, got, tc.want)
		}
	}
}

func TestSendWebhookFormatsForAllPlatforms(t *testing.T) {
	var mu sync.Mutex
	var lastBody string
	var lastHeaders http.Header

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastBody = string(b)
		lastHeaders = r.Header.Clone()
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	// 1. Discord embed format
	if err := SendWebhook(config.WebhookConfig{Enabled: true, Platform: "discord", URL: srv.URL}, "security_block", "critical", "IP Blocked", "Bad actor"); err != nil {
		t.Fatalf("discord webhook: %v", err)
	}
	mu.Lock()
	var dMap map[string]any
	_ = json.Unmarshal([]byte(lastBody), &dMap)
	mu.Unlock()
	if _, ok := dMap["embeds"]; !ok {
		t.Fatalf("expected Discord embeds payload, got: %s", lastBody)
	}

	// 2. Slack attachment format
	if err := SendWebhook(config.WebhookConfig{Enabled: true, Platform: "slack", URL: srv.URL}, "gps_anomaly", "warn", "GPS Holdover", "Lost lock"); err != nil {
		t.Fatalf("slack webhook: %v", err)
	}
	mu.Lock()
	var sMap map[string]any
	_ = json.Unmarshal([]byte(lastBody), &sMap)
	mu.Unlock()
	if _, ok := sMap["attachments"]; !ok {
		t.Fatalf("expected Slack attachments payload, got: %s", lastBody)
	}

	// 3. ntfy headers + Bearer token
	if err := SendWebhook(config.WebhookConfig{Enabled: true, Platform: "ntfy", URL: srv.URL, AuthToken: "tk_secret"}, "digital_interference", "warn", "DMR Detected", "DMR on 146.52"); err != nil {
		t.Fatalf("ntfy webhook: %v", err)
	}
	mu.Lock()
	if lastHeaders.Get("Title") != "DMR Detected" || lastHeaders.Get("Authorization") != "Bearer tk_secret" || lastBody != "DMR on 146.52" {
		mu.Unlock()
		t.Fatalf("unexpected ntfy headers/body: hdr=%v body=%q", lastHeaders, lastBody)
	}
	mu.Unlock()

	// 4. Pushover JSON payload
	if err := SendWebhook(config.WebhookConfig{Enabled: true, Platform: "pushover", URL: srv.URL, AuthToken: "app123", UserKey: "usr456"}, "account_change", "critical", "New Admin", "Account added"); err != nil {
		t.Fatalf("pushover webhook: %v", err)
	}
	mu.Lock()
	var pMap map[string]any
	_ = json.Unmarshal([]byte(lastBody), &pMap)
	mu.Unlock()
	if pMap["token"] != "app123" || pMap["user"] != "usr456" {
		t.Fatalf("unexpected pushover payload: %s", lastBody)
	}

	// 5. Generic JSON payload
	if err := SendWebhook(config.WebhookConfig{Enabled: true, Platform: "generic", URL: srv.URL, AuthToken: "gen_tok"}, "health_fault", "warn", "Failover", "Alt peer"); err != nil {
		t.Fatalf("generic webhook: %v", err)
	}
	mu.Lock()
	if lastHeaders.Get("Authorization") != "Bearer gen_tok" || !strings.Contains(lastBody, `"app":"sdr-voter"`) {
		mu.Unlock()
		t.Fatalf("unexpected generic payload: hdr=%v body=%s", lastHeaders, lastBody)
	}
	mu.Unlock()
}

func TestAlertManagerDeliversDigitalInterferenceToWebhookOnly(t *testing.T) {
	var mu sync.Mutex
	var gotTitles []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotTitles = append(gotTitles, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	emCfg := config.Default().Email // SMTP disabled, AlertDigitalInterference=true
	whCfg := config.WebhookConfig{Enabled: true, Platform: "generic", URL: srv.URL}
	mgr := NewAlertManager(emCfg, whCfg)
	defer mgr.Close()

	mgr.NotifyDigitalInterference("DMR-TDMA", 146520000, true, 0.92, -38.5, 19.2, "DMR TDMA burst gated")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(gotTitles)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotTitles) != 1 || !strings.Contains(gotTitles[0], "DMR-TDMA") {
		t.Fatalf("expected 1 DMR-TDMA webhook delivery, got %v", gotTitles)
	}
}
