package notify

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

// Status summarizes email alerting health for the Admin UI.
type Status struct {
	Enabled       bool          `json:"enabled"`
	Configured    bool          `json:"configured"`
	DigestEnabled bool          `json:"digest_enabled"`
	SentCount     uint64        `json:"sent_count"`
	FailedCount   uint64        `json:"failed_count"`
	LastSentAt    time.Time     `json:"last_sent_at,omitempty"`
	LastError     string        `json:"last_error,omitempty"`
	NextDigestAt  time.Time     `json:"next_digest_at,omitempty"`
	Webhook       WebhookStatus `json:"webhook"`
}

// DigestReport carries live receiver, voter, GPS, and security summary data for a scheduled health report.
type DigestReport struct {
	GeneratedAt     time.Time
	Hostname        string
	Version         string
	Running         bool
	SourceName      string
	FrequencyHz     int64
	StartedAt       time.Time
	FramesProcessed uint64
	ADCClipPct      float64
	VoterEnabled    bool
	VoterAuth       bool
	VoterMode       string
	VoterRemote     string
	VoterUsingAlt   bool
	VoterFramesSent uint64
	VoterLastErr    string
	GPSEnabled      bool
	GPSState        string
	GPSSatellites   int
	GPSHDOP         float64
	GPSPPSActive    bool
	GPSPPSJitterUs  float64
	GPSAnomalies24h int
	GPSLosses24h    int
	GPSHoldovers24h int
	GPSLastAnomaly  string
	ActiveBans      int
	Logins24h       int
	FailedLogins24h int
	Blocks24h       int
	AccountOps24h   int
	ConfigDiffs24h  int
	TopBlockedNotes []string
}

type alertJob struct {
	eventType string
	severity  string
	subject   string
	body      string
}

// AlertManager delivers asynchronous SMTP email & Webhook (Discord/Slack/ntfy/Pushover/Generic)
// alerts with per-key cooldowns and scheduled health digests.
type AlertManager struct {
	mu            sync.RWMutex
	cfg           config.EmailConfig
	webhookCfg    config.WebhookConfig
	cooldowns     map[string]time.Time
	sentCount     uint64
	failedCount   uint64
	lastSentAt    time.Time
	lastErr       string
	nextDigestAt  time.Time
	whSentCount   uint64
	whFailedCount uint64
	whLastSentAt  time.Time
	whLastErr     string
	sendFn        func(cfg config.EmailConfig, subject, body string) error
	webhookSendFn func(cfg config.WebhookConfig, eventType, severity, title, body string) error

	queue  chan alertJob
	stopCh chan struct{}
	wg     sync.WaitGroup
	closed bool
}

// NewAlertManager constructs a new AlertManager and starts its background delivery worker.
func NewAlertManager(cfg config.EmailConfig, whCfg ...config.WebhookConfig) *AlertManager {
	var wh config.WebhookConfig
	if len(whCfg) > 0 {
		wh = whCfg[0]
	}
	m := &AlertManager{
		cfg:           normalizeEmailConfig(cfg),
		webhookCfg:    wh,
		cooldowns:     make(map[string]time.Time),
		sendFn:        SendSMTP,
		webhookSendFn: SendWebhook,
		queue:         make(chan alertJob, 32),
		stopCh:        make(chan struct{}),
	}
	m.wg.Add(1)
	go m.workerLoop()
	return m
}

func normalizeEmailConfig(cfg config.EmailConfig) config.EmailConfig {
	if cfg.SMTPPort <= 0 {
		switch strings.ToLower(cfg.TLSMode) {
		case "smtps":
			cfg.SMTPPort = 465
		case "none":
			cfg.SMTPPort = 25
		default:
			cfg.SMTPPort = 587
		}
	}
	if cfg.TLSMode == "" {
		cfg.TLSMode = "starttls"
	}
	if strings.TrimSpace(cfg.SubjectPrefix) == "" {
		cfg.SubjectPrefix = "[sdr-voter]"
	}
	if cfg.DigestIntervalHours <= 0 {
		cfg.DigestIntervalHours = 24
	}
	if cfg.CooldownMinutes <= 0 {
		cfg.CooldownMinutes = 15
	}
	return cfg
}

// UpdateConfig replaces the active SMTP & alert configuration live.
func (m *AlertManager) UpdateConfig(cfg config.EmailConfig) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.cfg = normalizeEmailConfig(cfg)
	m.mu.Unlock()
}

// UpdateWebhookConfig replaces the active Webhook delivery configuration live.
func (m *AlertManager) UpdateWebhookConfig(wh config.WebhookConfig) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.webhookCfg = wh
	m.mu.Unlock()
}

// Close shuts down the background worker cleanly.
func (m *AlertManager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	close(m.stopCh)
	m.mu.Unlock()
	m.wg.Wait()
}

// Status returns delivery statistics and next scheduled digest time.
func (m *AlertManager) Status() Status {
	if m == nil {
		return Status{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return Status{
		Enabled:       m.cfg.Enabled,
		Configured:    isEmailConfigured(m.cfg),
		DigestEnabled: m.anyTransportActiveLocked() && m.cfg.DigestEnabled,
		SentCount:     m.sentCount,
		FailedCount:   m.failedCount,
		LastSentAt:    m.lastSentAt,
		LastError:     m.lastErr,
		NextDigestAt:  m.nextDigestAt,
		Webhook: WebhookStatus{
			Enabled:          m.webhookCfg.Enabled,
			Configured:       isWebhookConfigured(m.webhookCfg),
			DetectedPlatform: DetectWebhookPlatform(m.webhookCfg.Platform, m.webhookCfg.URL),
			SentCount:        m.whSentCount,
			FailedCount:      m.whFailedCount,
			LastSentAt:       m.whLastSentAt,
			LastError:        m.whLastErr,
		},
	}
}

func (m *AlertManager) anyTransportActiveLocked() bool {
	return (m.cfg.Enabled && isEmailConfigured(m.cfg)) || (m.webhookCfg.Enabled && isWebhookConfigured(m.webhookCfg))
}

func isEmailConfigured(cfg config.EmailConfig) bool {
	return strings.TrimSpace(cfg.SMTPHost) != "" &&
		strings.TrimSpace(cfg.From) != "" &&
		len(parseRecipients(cfg.To)) > 0
}

func (m *AlertManager) workerLoop() {
	defer m.wg.Done()
	for {
		select {
		case <-m.stopCh:
			return
		case job := <-m.queue:
			m.mu.RLock()
			cfg := m.cfg
			whCfg := m.webhookCfg
			fn := m.sendFn
			whFn := m.webhookSendFn
			m.mu.RUnlock()

			if cfg.Enabled && isEmailConfigured(cfg) {
				err := fn(cfg, job.subject, job.body)
				m.mu.Lock()
				if err != nil {
					m.failedCount++
					m.lastErr = err.Error()
				} else {
					m.sentCount++
					m.lastSentAt = time.Now().UTC()
					m.lastErr = ""
				}
				m.mu.Unlock()
			}
			if whCfg.Enabled && isWebhookConfigured(whCfg) {
				err := whFn(whCfg, job.eventType, job.severity, job.subject, job.body)
				m.mu.Lock()
				if err != nil {
					m.whFailedCount++
					m.whLastErr = err.Error()
				} else {
					m.whSentCount++
					m.whLastSentAt = time.Now().UTC()
					m.whLastErr = ""
				}
				m.mu.Unlock()
			}
		}
	}
}

func (m *AlertManager) enqueue(eventType, severity, cooldownKey string, bypassCooldown bool, subject, body string) bool {
	if m == nil {
		return false
	}
	now := time.Now()
	m.mu.Lock()
	if m.closed || !m.anyTransportActiveLocked() {
		m.mu.Unlock()
		return false
	}
	if !bypassCooldown && cooldownKey != "" {
		cd := time.Duration(m.cfg.CooldownMinutes) * time.Minute
		if last, ok := m.cooldowns[cooldownKey]; ok && now.Sub(last) < cd {
			m.mu.Unlock()
			return false
		}
		m.cooldowns[cooldownKey] = now
	}
	prefix := strings.TrimSpace(m.cfg.SubjectPrefix)
	fullSubj := subject
	if prefix != "" && !strings.HasPrefix(subject, prefix) {
		fullSubj = prefix + " " + subject
	}
	m.mu.Unlock()

	select {
	case m.queue <- alertJob{eventType: eventType, severity: severity, subject: fullSubj, body: body}:
		return true
	default:
		return false
	}
}

// NotifyAccountChange sends an immediate alert whenever a user account is added, deleted, or has its password changed.
func (m *AlertManager) NotifyAccountChange(action, actor, targetUser, role, ip, countryCode, isp string) {
	if m == nil {
		return
	}
	m.mu.RLock()
	enabled := m.anyTransportActiveLocked() && m.cfg.AlertAccountChanges
	m.mu.RUnlock()
	if !enabled {
		return
	}
	host, _ := os.Hostname()
	geo := formatGeoLabel(countryCode, isp)
	subj := fmt.Sprintf("Security Alert: Account %s (%s)", action, targetUser)
	body := fmt.Sprintf(
		"An account security event occurred on sdr-voter (%s).\n\n"+
			"Timestamp (UTC): %s\n"+
			"Action:          %s\n"+
			"Target Account:  %s (role: %s)\n"+
			"Performed By:    %s\n"+
			"Client IP:       %s %s\n\n"+
			"If this action was not authorized, sign in to the Admin console immediately to audit accounts and rotate credentials.\n",
		host, time.Now().UTC().Format(time.RFC3339), action, targetUser, role, actor, ip, geo,
	)
	// Account modifications always bypass cooldown.
	m.enqueue("account_change", "critical", "acct:"+action+":"+targetUser, true, subj, body)
}

// NotifySecurityBlock alerts on automated/non-human authentication bursts, brute-force bans, or scanner blocks.
func (m *AlertManager) NotifySecurityBlock(eventType, ip, countryCode, country, isp, reason, reqPath, userAgent string) {
	if m == nil {
		return
	}
	m.mu.RLock()
	enabled := m.anyTransportActiveLocked() && m.cfg.AlertSecurityBlocks
	m.mu.RUnlock()
	if !enabled {
		return
	}
	host, _ := os.Hostname()
	geo := formatGeoLabel(countryCode, isp)
	if country != "" && country != countryCode {
		geo = fmt.Sprintf("[%s / %s] %s", countryCode, country, isp)
	}
	subj := fmt.Sprintf("Security Alert: IP Auto-Blocked (%s) — %s", ip, eventType)
	body := fmt.Sprintf(
		"Unusual or automated access was automatically blocked on sdr-voter (%s).\n\n"+
			"Timestamp (UTC): %s\n"+
			"Event Type:      %s\n"+
			"Source IP:       %s %s\n"+
			"Reason:          %s\n"+
			"Request Path:    %s\n"+
			"User-Agent:      %s\n",
		host, time.Now().UTC().Format(time.RFC3339), eventType, ip, strings.TrimSpace(geo), reason, reqPath, userAgent,
	)
	m.enqueue("security_block", "critical", "sec:"+eventType+":"+ip, false, subj, body)
}

// NotifyGPSAnomaly alerts on GPS lock loss, PPS safety fallback, lock restoration, or 24-hour repeated anomalies.
func (m *AlertManager) NotifyGPSAnomaly(kind, severity, details string, anomalies24h, losses24h, holdovers24h int) {
	if m == nil {
		return
	}
	m.mu.RLock()
	enabled := m.anyTransportActiveLocked() && m.cfg.AlertGPSAnomalies
	m.mu.RUnlock()
	if !enabled {
		return
	}
	// Do not spam alerts on a single brief weather holdover; alert on lock_lost, pps_fallback,
	// lock_restored, pps_jitter, serial_error, and repeated_anomalies_24h escalation.
	if kind == "holdover_entered" || kind == "sat_drop" {
		return
	}
	host, _ := os.Hostname()
	subj := fmt.Sprintf("GPS %s: %s", strings.ToUpper(severity), kind)
	body := fmt.Sprintf(
		"A GPS timing / lock event occurred on sdr-voter (%s).\n\n"+
			"Timestamp (UTC):     %s\n"+
			"Event:               %s (%s)\n"+
			"Details:             %s\n"+
			"24h Anomaly Summary: %d total (%d lock losses, %d holdovers)\n",
		host, time.Now().UTC().Format(time.RFC3339), kind, severity, details, anomalies24h, losses24h, holdovers24h,
	)
	bypass := kind == "repeated_anomalies_24h"
	m.enqueue("gps_anomaly", severity, "gps:"+kind, bypass, subj, body)
}

// NotifyHealthFault alerts on voter disconnects/failovers, SDR capture errors, or sustained ADC clipping.
func (m *AlertManager) NotifyHealthFault(kind, severity, details string) {
	if m == nil {
		return
	}
	m.mu.RLock()
	enabled := m.anyTransportActiveLocked() && m.cfg.AlertHealthFaults
	m.mu.RUnlock()
	if !enabled {
		return
	}
	host, _ := os.Hostname()
	subj := fmt.Sprintf("Health %s: %s", strings.ToUpper(severity), kind)
	body := fmt.Sprintf(
		"A receiver or voter health event occurred on sdr-voter (%s).\n\n"+
			"Timestamp (UTC): %s\n"+
			"Event:           %s (%s)\n"+
			"Details:         %s\n",
		host, time.Now().UTC().Format(time.RFC3339), kind, severity, details,
	)
	m.enqueue("health_fault", severity, "health:"+kind, false, subj, body)
}

// NotifyDigitalInterference alerts when the experimental digital-mode gate detects DMR/4FSK interference.
func (m *AlertManager) NotifyDigitalInterference(mode string, freqHz int64, gated bool, confidence, carrierDBFS, quietingDB float64, details string) {
	if m == nil {
		return
	}
	m.mu.RLock()
	enabled := m.anyTransportActiveLocked() && m.cfg.AlertDigitalInterference
	m.mu.RUnlock()
	if !enabled {
		return
	}
	host, _ := os.Hostname()
	action := "Logged Only"
	if gated {
		action = "Squelch Gated"
	}
	subj := fmt.Sprintf("RF Interference (%s): %s on %.4f MHz", action, mode, float64(freqHz)/1e6)
	body := fmt.Sprintf(
		"Digital-mode RF interference was identified on sdr-voter (%s).\n\n"+
			"Timestamp (UTC): %s\n"+
			"Mode Detected:   %s (confidence %.0f%%)\n"+
			"Frequency:       %.4f MHz\n"+
			"Action Taken:    %s\n"+
			"Signal Metrics:  Carrier %.1f dBFS · Quieting %.1f dB\n"+
			"Details:         %s\n",
		host, time.Now().UTC().Format(time.RFC3339), mode, confidence*100, float64(freqHz)/1e6, action, carrierDBFS, quietingDB, details,
	)
	m.enqueue("digital_interference", "warn", "digital:"+mode, false, subj, body)
}

// StartDigestLoop periodically builds and sends scheduled Health & Security Digest reports.
func (m *AlertManager) StartDigestLoop(ctx context.Context, buildReport func() DigestReport) {
	if m == nil || buildReport == nil {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		var lastSent time.Time
		ticker := time.NewTicker(1 * time.Minute)
		defer ticker.Stop()

		for {
			m.mu.Lock()
			cfg := m.cfg
			interval := time.Duration(cfg.DigestIntervalHours) * time.Hour
			if interval < time.Hour {
				interval = 24 * time.Hour
			}
			now := time.Now().UTC()
			active := m.anyTransportActiveLocked()
			if active && cfg.DigestEnabled {
				if lastSent.IsZero() {
					lastSent = now
				}
				m.nextDigestAt = lastSent.Add(interval)
			} else {
				m.nextDigestAt = time.Time{}
			}
			m.mu.Unlock()

			if active && cfg.DigestEnabled && !lastSent.IsZero() && now.Sub(lastSent) >= interval {
				rep := buildReport()
				subj, body := FormatDigestEmail(rep)
				if m.enqueue("health_digest", "info", "digest", true, subj, body) {
					lastSent = now
				}
			}

			select {
			case <-ctx.Done():
				return
			case <-m.stopCh:
				return
			case <-ticker.C:
			}
		}
	}()
}

// SendDigestNow immediately delivers a health & security digest report synchronously
// to all configured and enabled notification transports (SMTP Email and/or Webhook).
func (m *AlertManager) SendDigestNow(rep DigestReport) error {
	if m == nil {
		return errors.New("alert manager is not initialized")
	}
	m.mu.RLock()
	cfg := m.cfg
	whCfg := m.webhookCfg
	fn := m.sendFn
	whFn := m.webhookSendFn
	m.mu.RUnlock()

	emailReady := isEmailConfigured(cfg) && (cfg.Enabled || !whCfg.Enabled)
	whReady := whCfg.Enabled && isWebhookConfigured(whCfg)
	if !emailReady && !whReady {
		return errors.New("configure SMTP email or enable a Webhook (Discord/Slack/ntfy/Pushover/Generic) first")
	}
	subj, body := FormatDigestEmail(rep)
	prefix := strings.TrimSpace(cfg.SubjectPrefix)
	if prefix != "" && !strings.HasPrefix(subj, prefix) {
		subj = prefix + " " + subj
	}

	var errs []string
	if isEmailConfigured(cfg) && (cfg.Enabled || !whReady) {
		err := fn(cfg, subj, body)
		m.mu.Lock()
		if err != nil {
			m.failedCount++
			m.lastErr = err.Error()
			errs = append(errs, "SMTP: "+err.Error())
		} else {
			m.sentCount++
			m.lastSentAt = time.Now().UTC()
			m.lastErr = ""
		}
		m.mu.Unlock()
	}
	if whReady {
		err := whFn(whCfg, "health_digest", "info", subj, body)
		m.mu.Lock()
		if err != nil {
			m.whFailedCount++
			m.whLastErr = err.Error()
			errs = append(errs, "Webhook: "+err.Error())
		} else {
			m.whSentCount++
			m.whLastSentAt = time.Now().UTC()
			m.whLastErr = ""
		}
		m.mu.Unlock()
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// SendTestWebhook synchronously validates and posts a test alert to the configured Webhook.
func (m *AlertManager) SendTestWebhook(whCfg config.WebhookConfig) error {
	if !isWebhookConfigured(whCfg) {
		if DetectWebhookPlatform(whCfg.Platform, whCfg.URL) == "pushover" {
			return errors.New("Pushover requires URL, Auth Token (App API Token), and User Key")
		}
		return errors.New("valid http:// or https:// Webhook URL is required")
	}
	host, _ := os.Hostname()
	plat := DetectWebhookPlatform(whCfg.Platform, whCfg.URL)
	title := "[sdr-voter] Test Webhook Notification"
	body := fmt.Sprintf(
		"This is a test notification from sdr-voter on host %s.\nTimestamp (UTC): %s\nPlatform: %s\n\nIf you see this message, %s alerting is configured correctly.",
		host, time.Now().UTC().Format(time.RFC3339), plat, plat,
	)
	fn := SendWebhook
	if m != nil && m.webhookSendFn != nil {
		fn = m.webhookSendFn
	}
	err := fn(whCfg, "test_webhook", "ok", title, body)
	if m != nil {
		m.mu.Lock()
		if err != nil {
			m.whFailedCount++
			m.whLastErr = err.Error()
		} else {
			m.whSentCount++
			m.whLastSentAt = time.Now().UTC()
			m.whLastErr = ""
		}
		m.mu.Unlock()
	}
	return err
}

// SendTest synchronously validates and sends a test email using cfg.
func (m *AlertManager) SendTest(cfg config.EmailConfig) error {
	norm := normalizeEmailConfig(cfg)
	if !isEmailConfigured(norm) {
		return errors.New("SMTP host, From address, and at least one To recipient are required")
	}
	host, _ := os.Hostname()
	subj := strings.TrimSpace(norm.SubjectPrefix) + " Test Email"
	body := fmt.Sprintf(
		"This is a test notification from sdr-voter on host %s.\n\n"+
			"Timestamp (UTC): %s\n"+
			"SMTP Server:     %s:%d (TLS: %s)\n\n"+
			"If you received this message, SMTP alerting and health digests are configured correctly.\n",
		host, time.Now().UTC().Format(time.RFC3339), norm.SMTPHost, norm.SMTPPort, norm.TLSMode,
	)
	fn := SendSMTP
	if m != nil && m.sendFn != nil {
		fn = m.sendFn
	}
	err := fn(norm, subj, body)
	if m != nil {
		m.mu.Lock()
		if err != nil {
			m.failedCount++
			m.lastErr = err.Error()
		} else {
			m.sentCount++
			m.lastSentAt = time.Now().UTC()
			m.lastErr = ""
		}
		m.mu.Unlock()
	}
	return err
}

// SendInviteEmail synchronously sends a one-time account invite link to a single recipient
// using the configured SMTP server (requires smtp_host and from address).
func (m *AlertManager) SendInviteEmail(cfg config.EmailConfig, toEmail, inviteURL, role, usernameHint, invitedBy string, expiresAt time.Time) error {
	norm := normalizeEmailConfig(cfg)
	if strings.TrimSpace(norm.SMTPHost) == "" || strings.TrimSpace(norm.From) == "" {
		return errors.New("SMTP server is not configured (set SMTP Host and From address in Email & Webhook Alerts)")
	}
	rcpt, err := parseSingleAddress(toEmail)
	if err != nil {
		return fmt.Errorf("invalid recipient email address: %w", err)
	}
	norm.To = rcpt

	host, _ := os.Hostname()
	roleLabel := strings.ToUpper(strings.TrimSpace(role))
	if roleLabel == "" {
		roleLabel = "OPERATOR"
	}
	hintLine := ""
	if h := strings.TrimSpace(usernameHint); h != "" {
		hintLine = fmt.Sprintf("Suggested Username: %s\n", h)
	}
	inviter := strings.TrimSpace(invitedBy)
	if inviter == "" {
		inviter = "an administrator"
	}
	subj := fmt.Sprintf("%s Account Invite (%s)", strings.TrimSpace(norm.SubjectPrefix), roleLabel)
	body := fmt.Sprintf(
		"You have been invited by %s to create an %s account for sdr-voter (%s).\n\n"+
			"%s"+
			"One-Time Invite Link:\n%s\n\n"+
			"Expires (UTC): %s\n\n"+
			"Open the link above to choose your username and password. This link can only be used once.\n",
		inviter, roleLabel, host, hintLine, strings.TrimSpace(inviteURL), expiresAt.UTC().Format(time.RFC3339),
	)

	fn := SendSMTP
	if m != nil && m.sendFn != nil {
		fn = m.sendFn
	}
	err = fn(norm, subj, body)
	if m != nil {
		m.mu.Lock()
		if err != nil {
			m.failedCount++
			m.lastErr = err.Error()
		} else {
			m.sentCount++
			m.lastSentAt = time.Now().UTC()
			m.lastErr = ""
		}
		m.mu.Unlock()
	}
	return err
}

// FormatDigestEmail builds a readable plain-text Health & Security Digest email.
func FormatDigestEmail(r DigestReport) (subject, body string) {
	host := r.Hostname
	if host == "" {
		host, _ = os.Hostname()
	}
	ts := r.GeneratedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	subject = fmt.Sprintf("Health & Security Digest (%s)", host)

	var b strings.Builder
	fmt.Fprintf(&b, "sdr-voter Health & Security Digest\n")
	fmt.Fprintf(&b, "==================================\n")
	fmt.Fprintf(&b, "Host:            %s\n", host)
	fmt.Fprintf(&b, "Version:         %s\n", r.Version)
	fmt.Fprintf(&b, "Generated (UTC): %s\n\n", ts.Format(time.RFC3339))

	fmt.Fprintf(&b, "RECEIVER STATUS\n")
	fmt.Fprintf(&b, "---------------\n")
	fmt.Fprintf(&b, "Running:         %t (%s)\n", r.Running, r.SourceName)
	fmt.Fprintf(&b, "Frequency:       %.4f MHz\n", float64(r.FrequencyHz)/1e6)
	if !r.StartedAt.IsZero() && r.Running {
		fmt.Fprintf(&b, "Uptime:          %s\n", ts.Sub(r.StartedAt).Round(time.Second))
	}
	fmt.Fprintf(&b, "Frames:          %d\n", r.FramesProcessed)
	fmt.Fprintf(&b, "ADC Clipping:    %.2f%%\n\n", r.ADCClipPct)

	fmt.Fprintf(&b, "ALLSTARLINK VOTER LINK\n")
	fmt.Fprintf(&b, "----------------------\n")
	if !r.VoterEnabled {
		fmt.Fprintf(&b, "Status:          Disabled\n\n")
	} else {
		fmt.Fprintf(&b, "Mode:            %s\n", r.VoterMode)
		fmt.Fprintf(&b, "Authenticated:   %t (Peer: %s, Alt Failover: %t)\n", r.VoterAuth, r.VoterRemote, r.VoterUsingAlt)
		fmt.Fprintf(&b, "Audio Frames:    %d\n", r.VoterFramesSent)
		if r.VoterLastErr != "" {
			fmt.Fprintf(&b, "Last Error:      %s\n", r.VoterLastErr)
		}
		fmt.Fprintf(&b, "\n")
	}

	fmt.Fprintf(&b, "GPS & 1PPS TIMING\n")
	fmt.Fprintf(&b, "-----------------\n")
	if !r.GPSEnabled {
		fmt.Fprintf(&b, "Status:          Disabled\n\n")
	} else {
		fmt.Fprintf(&b, "Lock State:      %s\n", strings.ToUpper(r.GPSState))
		fmt.Fprintf(&b, "Fix / Sats:      %d satellites (HDOP %.2f)\n", r.GPSSatellites, r.GPSHDOP)
		fmt.Fprintf(&b, "1PPS Active:     %t (jitter %.1f us)\n", r.GPSPPSActive, r.GPSPPSJitterUs)
		fmt.Fprintf(&b, "24h Anomalies:   %d total (%d lock losses, %d holdovers)\n", r.GPSAnomalies24h, r.GPSLosses24h, r.GPSHoldovers24h)
		if r.GPSLastAnomaly != "" {
			fmt.Fprintf(&b, "Last Anomaly:    %s\n", r.GPSLastAnomaly)
		}
		fmt.Fprintf(&b, "\n")
	}

	fmt.Fprintf(&b, "SECURITY & AUDIT (LAST 24 HOURS)\n")
	fmt.Fprintf(&b, "--------------------------------\n")
	fmt.Fprintf(&b, "Active IP Bans:  %d\n", r.ActiveBans)
	fmt.Fprintf(&b, "Successful Auth: %d\n", r.Logins24h)
	fmt.Fprintf(&b, "Failed Logins:   %d\n", r.FailedLogins24h)
	fmt.Fprintf(&b, "Auto-Blocks:     %d\n", r.Blocks24h)
	fmt.Fprintf(&b, "Account Changes: %d\n", r.AccountOps24h)
	fmt.Fprintf(&b, "Config Changes:  %d\n", r.ConfigDiffs24h)
	if len(r.TopBlockedNotes) > 0 {
		fmt.Fprintf(&b, "\nRecent Blocked Activity:\n")
		for _, line := range r.TopBlockedNotes {
			fmt.Fprintf(&b, "  - %s\n", line)
		}
	}
	return subject, b.String()
}

// SendSMTP delivers a plain-text RFC 5322 message via STARTTLS (587), SMTPS (465), or plain SMTP (25).
func SendSMTP(cfg config.EmailConfig, subject, body string) error {
	cfg = normalizeEmailConfig(cfg)
	host := strings.TrimSpace(cfg.SMTPHost)
	if host == "" {
		return errors.New("smtp_host is empty")
	}
	fromAddr, err := parseSingleAddress(cfg.From)
	if err != nil {
		return fmt.Errorf("invalid from address: %w", err)
	}
	rcpts := parseRecipients(cfg.To)
	if len(rcpts) == 0 {
		return errors.New("no valid recipient addresses in email.to")
	}

	addr := net.JoinHostPort(host, fmt.Sprintf("%d", cfg.SMTPPort))
	tlsCfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: 15 * time.Second}

	var conn net.Conn
	tlsMode := strings.ToLower(strings.TrimSpace(cfg.TLSMode))
	if tlsMode == "smtps" {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("dial SMTP %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp handshake %s: %w", addr, err)
	}
	defer func() { _ = client.Close() }()

	if tlsMode == "starttls" {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return fmt.Errorf("SMTP server %s does not advertise STARTTLS", addr)
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("STARTTLS %s: %w", addr, err)
		}
	}

	if strings.TrimSpace(cfg.Username) != "" {
		auth := smtp.PlainAuth("", cfg.Username, cfg.Password, host)
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("SMTP auth failed: %w", err)
		}
	}

	if err := client.Mail(fromAddr); err != nil {
		return fmt.Errorf("MAIL FROM: %w", err)
	}
	for _, rcpt := range rcpts {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("RCPT TO %s: %w", rcpt, err)
		}
	}

	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA: %w", err)
	}

	msg := buildRFC5322Message(cfg.From, rcpts, subject, body, host)
	if _, err := w.Write([]byte(msg)); err != nil {
		_ = w.Close()
		return fmt.Errorf("write SMTP body: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("finalize SMTP DATA: %w", err)
	}
	_ = client.Quit()
	return nil
}

func buildRFC5322Message(fromHeader string, rcpts []string, subject, body, domain string) string {
	safeFrom := sanitizeHeader(fromHeader)
	safeSubj := sanitizeHeader(subject)
	safeTo := sanitizeHeader(strings.Join(rcpts, ", "))
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	if domain == "" {
		domain = "localhost"
	}
	msgID := fmt.Sprintf("<%d.%s@%s>", time.Now().UnixNano(), hex.EncodeToString(rnd[:]), sanitizeHeader(domain))

	normBody := strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", safeFrom)
	fmt.Fprintf(&b, "To: %s\r\n", safeTo)
	fmt.Fprintf(&b, "Subject: %s\r\n", safeSubj)
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().UTC().Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: %s\r\n", msgID)
	fmt.Fprintf(&b, "MIME-Version: 1.0\r\n")
	fmt.Fprintf(&b, "Content-Type: text/plain; charset=UTF-8\r\n")
	fmt.Fprintf(&b, "\r\n%s", normBody)
	return b.String()
}

func sanitizeHeader(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func parseSingleAddress(raw string) (string, error) {
	a, err := mail.ParseAddress(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	return a.Address, nil
}

func parseRecipients(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if a, err := mail.ParseAddress(part); err == nil && a.Address != "" {
			out = append(out, a.Address)
		}
	}
	return out
}

func formatGeoLabel(cc, isp string) string {
	if cc == "" && isp == "" {
		return ""
	}
	if cc != "" && isp != "" {
		return fmt.Sprintf("[%s] %s", cc, isp)
	}
	if cc != "" {
		return fmt.Sprintf("[%s]", cc)
	}
	return isp
}
