package notify

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

// WebhookStatus summarizes webhook notification delivery health for the Admin UI.
type WebhookStatus struct {
	Enabled          bool      `json:"enabled"`
	Configured       bool      `json:"configured"`
	DetectedPlatform string    `json:"detected_platform,omitempty"`
	SentCount        uint64    `json:"sent_count"`
	FailedCount      uint64    `json:"failed_count"`
	LastSentAt       time.Time `json:"last_sent_at,omitempty"`
	LastError        string    `json:"last_error,omitempty"`
}

// DetectWebhookPlatform resolves "auto" into a concrete platform based on the webhook URL.
func DetectWebhookPlatform(platform, rawURL string) string {
	p := strings.ToLower(strings.TrimSpace(platform))
	if p != "" && p != "auto" {
		return p
	}
	u := strings.ToLower(strings.TrimSpace(rawURL))
	switch {
	case strings.Contains(u, "discord.com/api/webhooks/") || strings.Contains(u, "discordapp.com/api/webhooks/"):
		return "discord"
	case strings.Contains(u, "hooks.slack.com/"):
		return "slack"
	case strings.Contains(u, "api.pushover.net/"):
		return "pushover"
	case strings.Contains(u, "ntfy.sh/") || strings.Contains(u, "/ntfy/"):
		return "ntfy"
	default:
		return "generic"
	}
}

func isWebhookConfigured(cfg config.WebhookConfig) bool {
	u := strings.TrimSpace(cfg.URL)
	if u == "" {
		return false
	}
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return false
	}
	if DetectWebhookPlatform(cfg.Platform, u) == "pushover" {
		return strings.TrimSpace(cfg.AuthToken) != "" && strings.TrimSpace(cfg.UserKey) != ""
	}
	return true
}

// SendWebhook posts a formatted alert to Discord, Slack, ntfy, Pushover, or a Generic JSON endpoint.
func SendWebhook(cfg config.WebhookConfig, eventType, severity, title, message string) error {
	targetURL := strings.TrimSpace(cfg.URL)
	if targetURL == "" {
		return errors.New("webhook.url is empty")
	}
	parsed, err := url.Parse(targetURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("invalid webhook URL %q (must start with http:// or https://)", targetURL)
	}

	platform := DetectWebhookPlatform(cfg.Platform, targetURL)
	host, _ := os.Hostname()
	now := time.Now().UTC()

	var bodyBytes []byte
	contentType := "application/json"
	headers := map[string]string{}

	switch platform {
	case "discord":
		// Discord Webhook Embeds (https://discord.com/developers/docs/resources/webhook)
		desc := message
		if len(desc) > 3800 {
			desc = desc[:3797] + "..."
		}
		payload := map[string]any{
			"username": "sdr-voter",
			"embeds": []map[string]any{{
				"title":       truncateStr(title, 250),
				"description": desc,
				"color":       discordSeverityColor(severity),
				"timestamp":   now.Format(time.RFC3339),
				"footer":      map[string]string{"text": fmt.Sprintf("sdr-voter · %s · %s", host, eventType)},
			}},
		}
		bodyBytes, err = json.Marshal(payload)

	case "slack":
		// Slack Incoming Webhook Attachments (https://api.slack.com/messaging/webhooks)
		payload := map[string]any{
			"text": title,
			"attachments": []map[string]any{{
				"color":  slackSeverityColor(severity),
				"title":  title,
				"text":   message,
				"footer": fmt.Sprintf("sdr-voter (%s · %s)", host, eventType),
				"ts":     now.Unix(),
			}},
		}
		bodyBytes, err = json.Marshal(payload)

	case "ntfy":
		// ntfy HTTP publish (https://docs.ntfy.sh/publish/)
		contentType = "text/plain; charset=utf-8"
		bodyBytes = []byte(message)
		headers["Title"] = sanitizeHeader(title)
		headers["Priority"] = ntfyPriority(severity)
		headers["Tags"] = ntfyTags(eventType, severity)
		if tok := strings.TrimSpace(cfg.AuthToken); tok != "" {
			headers["Authorization"] = "Bearer " + tok
		}

	case "pushover":
		// Pushover Messages API (https://pushover.net/api)
		if strings.TrimSpace(cfg.AuthToken) == "" || strings.TrimSpace(cfg.UserKey) == "" {
			return errors.New("Pushover requires both Auth Token (App API Token) and User Key")
		}
		prio := 0
		if strings.EqualFold(severity, "critical") {
			prio = 1
		}
		payload := map[string]any{
			"token":    strings.TrimSpace(cfg.AuthToken),
			"user":     strings.TrimSpace(cfg.UserKey),
			"title":    truncateStr(title, 240),
			"message":  truncateStr(message, 1020),
			"priority": prio,
		}
		bodyBytes, err = json.Marshal(payload)

	default:
		// Generic JSON webhook (Home Assistant, Node-RED, Gotify bridge, custom automation)
		payload := map[string]any{
			"app":       "sdr-voter",
			"host":      host,
			"event":     eventType,
			"severity":  severity,
			"title":     title,
			"message":   message,
			"timestamp": now.Format(time.RFC3339),
		}
		bodyBytes, err = json.Marshal(payload)
		if tok := strings.TrimSpace(cfg.AuthToken); tok != "" {
			headers["Authorization"] = "Bearer " + tok
		}
	}
	if err != nil {
		return fmt.Errorf("encode %s webhook payload: %w", platform, err)
	}

	req, err := http.NewRequest(http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("create webhook request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", "sdr-voter-webhook/1.0")
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("POST %s webhook: %w", platform, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 240))
		return fmt.Errorf("%s webhook HTTP %d: %s", platform, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return nil
}

func discordSeverityColor(sev string) int {
	switch strings.ToLower(sev) {
	case "critical":
		return 0xEF4444 // red
	case "warn":
		return 0xF59E0B // amber
	case "ok":
		return 0x22C55E // green
	default:
		return 0x38BDF8 // cyan/info
	}
}

func slackSeverityColor(sev string) string {
	switch strings.ToLower(sev) {
	case "critical":
		return "danger"
	case "warn":
		return "warning"
	case "ok":
		return "good"
	default:
		return "#38bdf8"
	}
}

func ntfyPriority(sev string) string {
	switch strings.ToLower(sev) {
	case "critical":
		return "high"
	case "warn":
		return "default"
	default:
		return "low"
	}
}

func ntfyTags(eventType, sev string) string {
	switch {
	case strings.Contains(eventType, "security") || strings.Contains(eventType, "account"):
		return "shield,warning"
	case strings.Contains(eventType, "gps"):
		return "satellite"
	case strings.Contains(eventType, "digital"):
		return "radio,no_entry_sign"
	case strings.Contains(eventType, "digest"):
		return "bar_chart"
	case strings.EqualFold(sev, "critical"):
		return "rotating_light"
	default:
		return "radio"
	}
}

func truncateStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}
