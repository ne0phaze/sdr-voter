package notify

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

func TestSendSMTPLocalPlainServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var capturedBody strings.Builder
	done := make(chan struct{})

	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		write := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
		write("220 localhost ESMTP test")
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			if inData {
				if trimmed == "." {
					inData = false
					write("250 OK queued")
					continue
				}
				mu.Lock()
				capturedBody.WriteString(trimmed + "\n")
				mu.Unlock()
				continue
			}
			upper := strings.ToUpper(trimmed)
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				write("250 localhost")
			case strings.HasPrefix(upper, "MAIL FROM:"):
				write("250 OK")
			case strings.HasPrefix(upper, "RCPT TO:"):
				write("250 OK")
			case upper == "DATA":
				inData = true
				write("354 End data with <CR><LF>.<CR><LF>")
			case upper == "QUIT":
				write("221 Bye")
				return
			default:
				write("250 OK")
			}
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)

	cfg := config.EmailConfig{
		Enabled:       true,
		SMTPHost:      host,
		SMTPPort:      port,
		TLSMode:       "none",
		From:          "sdr-voter@example.org",
		To:            "admin@example.org, ops@example.org",
		SubjectPrefix: "[sdr-voter]",
	}
	if err := SendSMTP(cfg, "[sdr-voter] Test Subject\r\nInjected: bad", "Hello from test"); err != nil {
		t.Fatalf("SendSMTP failed: %v", err)
	}
	<-done

	mu.Lock()
	msg := capturedBody.String()
	mu.Unlock()
	if !strings.Contains(msg, "Subject: [sdr-voter] Test Subject  Injected: bad") {
		t.Fatalf("expected sanitized Subject header, got:\n%s", msg)
	}
	if !strings.Contains(msg, "Hello from test") {
		t.Fatalf("missing message body:\n%s", msg)
	}
}

func TestAlertManagerCooldownAndImmediateTriggers(t *testing.T) {
	cfg := config.EmailConfig{
		Enabled:             true,
		SMTPHost:            "smtp.example.org",
		SMTPPort:            587,
		TLSMode:             "starttls",
		From:                "voter@example.org",
		To:                  "admin@example.org",
		SubjectPrefix:       "[sdr-voter]",
		AlertAccountChanges: true,
		AlertSecurityBlocks: true,
		AlertGPSAnomalies:   true,
		AlertHealthFaults:   true,
		CooldownMinutes:     15,
	}

	var mu sync.Mutex
	var sent []alertJob
	mgr := NewAlertManager(cfg)
	mgr.mu.Lock()
	mgr.sendFn = func(_ config.EmailConfig, subj, body string) error {
		mu.Lock()
		sent = append(sent, alertJob{subject: subj, body: body})
		mu.Unlock()
		return nil
	}
	mgr.mu.Unlock()
	defer mgr.Close()

	// 1. Account changes always send immediately (bypass cooldown).
	mgr.NotifyAccountChange("created", "admin", "op1", "operator", "198.51.100.5", "US", "Example ISP")
	mgr.NotifyAccountChange("created", "admin", "op1", "operator", "198.51.100.5", "US", "Example ISP")

	// 2. Duplicate security block from same IP within cooldown only sends once.
	mgr.NotifySecurityBlock("ip_blocked", "203.0.113.9", "DE", "Germany", "BotNet ISP", "Automated login rate limit exceeded", "/api/auth/login", "curl/8.0")
	mgr.NotifySecurityBlock("ip_blocked", "203.0.113.9", "DE", "Germany", "BotNet ISP", "Automated login rate limit exceeded", "/api/auth/login", "curl/8.0")

	// 3. Single weather holdover does NOT spam email, but lock_lost & repeated_anomalies_24h DO alert.
	mgr.NotifyGPSAnomaly("holdover_entered", "warn", "brief fade", 1, 0, 1)
	mgr.NotifyGPSAnomaly("lock_lost", "critical", "holdover expired", 2, 1, 1)
	mgr.NotifyGPSAnomaly("repeated_anomalies_24h", "critical", "3 events in 24h", 3, 2, 1)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(sent)
		mu.Unlock()
		if n >= 5 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Give worker a moment to ensure no 6th duplicate arrives.
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 5 {
		t.Fatalf("expected 5 delivered alerts (2 acct + 1 sec + 2 gps), got %d: %+v", len(sent), sent)
	}
}

func TestFormatDigestEmailIncludesSections(t *testing.T) {
	subj, body := FormatDigestEmail(DigestReport{
		Hostname:        "site-west",
		Version:         "v0.4.0",
		Running:         true,
		SourceName:      "rtlsdr",
		FrequencyHz:     146520000,
		VoterEnabled:    true,
		VoterAuth:       true,
		VoterMode:       "gps_voting",
		VoterRemote:     "198.51.100.10:1667",
		GPSEnabled:      true,
		GPSState:        "locked",
		GPSSatellites:   9,
		GPSHDOP:         0.9,
		GPSPPSActive:    true,
		GPSAnomalies24h: 2,
		Blocks24h:       4,
		TopBlockedNotes: []string{"203.0.113.10 [US Example ISP] — ip_blocked (Automated login rate limit exceeded)"},
	})
	if !strings.Contains(subj, "site-west") {
		t.Fatalf("unexpected digest subject: %q", subj)
	}
	for _, want := range []string{"RECEIVER STATUS", "ALLSTARLINK VOTER LINK", "GPS & 1PPS TIMING", "SECURITY & AUDIT", "gps_voting", "LOCKED", "203.0.113.10"} {
		if !strings.Contains(body, want) {
			t.Fatalf("digest missing %q:\n%s", want, body)
		}
	}
}

func TestSendInviteEmailDeliversSingleRecipient(t *testing.T) {
	cfg := config.Default().Email
	cfg.SMTPHost = "smtp.example.com"
	cfg.SMTPPort = 587
	cfg.From = "no-reply@example.com"
	cfg.To = "admin-alerts@example.com"

	var gotTo, gotSubj, gotBody string
	am := NewAlertManager(cfg)
	defer am.Close()
	am.sendFn = func(c config.EmailConfig, subj, body string) error {
		gotTo = c.To
		gotSubj = subj
		gotBody = body
		return nil
	}

	exp := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	if err := am.SendInviteEmail(cfg, "newop@example.com", "https://sdr.example.com/?invite=tok123", "operator", "k7test", "sysop", exp); err != nil {
		t.Fatalf("SendInviteEmail: %v", err)
	}
	if gotTo != "newop@example.com" {
		t.Fatalf("expected recipient override to newop@example.com, got %q", gotTo)
	}
	if !strings.Contains(gotSubj, "Account Invite (OPERATOR)") {
		t.Fatalf("unexpected subject: %q", gotSubj)
	}
	for _, want := range []string{"https://sdr.example.com/?invite=tok123", "k7test", "sysop", "2026-12-22T12:00:00Z"} {
		if !strings.Contains(gotBody, want) {
			t.Fatalf("invite email body missing %q:\n%s", want, gotBody)
		}
	}
	if err := am.SendInviteEmail(cfg, "not-an-email", "https://sdr.example.com/?invite=tok123", "operator", "", "sysop", exp); err == nil {
		t.Fatal("expected error for invalid recipient email")
	}
}
