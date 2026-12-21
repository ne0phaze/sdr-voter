package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/audio"
	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/dsp"
	"github.com/ne0phaze/sdr-voter/internal/engine"
	"github.com/ne0phaze/sdr-voter/internal/gps"
	"github.com/ne0phaze/sdr-voter/internal/notify"
	"github.com/ne0phaze/sdr-voter/internal/sdr"
	"github.com/ne0phaze/sdr-voter/internal/telemetry"
)

//go:embed static/index.html
var staticFS embed.FS

// Server exposes the responsive Web GUI, unprotected public signal+waterfall monitor,
// password-protected operator/admin console, user accounts, scanner auto-ban, and audit log.
type Server struct {
	engine       *engine.Engine
	listen       string
	saveCfgPath  string
	sec          *SecurityManager
	alerts       *notify.AlertManager
	digestCancel context.CancelFunc
	presetStore  *PresetStore
	httpSrv      *http.Server
	listener     net.Listener
}

// SetConfigSavePath enables automatic persistence of sdr-voter.toml and custom presets
// when settings are applied or saved via the Web GUI.
func (s *Server) SetConfigSavePath(path string) {
	s.saveCfgPath = path
	if path != "" {
		s.presetStore = NewPresetStore(filepath.Dir(path))
	}
}

// EnableSecurity activates password authentication, multi-user accounts, scanner/brute-force
// auto-blocking, and persistent JSONL audit logging stored in dataDir.
func (s *Server) EnableSecurity(dataDir string) error {
	sm, err := NewSecurityManager(dataDir)
	if err != nil {
		return err
	}
	s.sec = sm
	if s.presetStore == nil {
		s.presetStore = NewPresetStore(dataDir)
	}
	sm.SetAuditAlertCallback(func(ev AuditEvent) {
		if s.alerts != nil {
			s.alerts.NotifySecurityBlock(ev.Type, ev.IP, ev.CountryCode, ev.Country, ev.ISP, ev.Details, ev.Path, ev.UserAgent)
		}
	})
	return nil
}

// Security returns the active SecurityManager (nil if security was not enabled).
func (s *Server) Security() *SecurityManager {
	return s.sec
}

func NewServer(eng *engine.Engine, listenAddr string) *Server {
	if listenAddr == "" {
		listenAddr = "127.0.0.1:8080"
	}
	s := &Server{
		engine:      eng,
		listen:      listenAddr,
		alerts:      notify.NewAlertManager(eng.Config().Email, eng.Config().Webhook),
		presetStore: NewPresetStore(""),
	}
	eng.SetGPSAnomalyCallback(func(ev gps.AnomalyEvent) {
		if s.sec != nil {
			evType := "gps_anomaly"
			if ev.Kind == "lock_restored" {
				evType = "gps_locked"
			}
			s.sec.LogAudit(AuditEvent{
				Timestamp: ev.Timestamp,
				Type:      evType,
				User:      "system",
				Details:   fmt.Sprintf("[%s] %s (24h anomalies: %d, losses: %d, holdovers: %d)", ev.Kind, ev.Details, ev.Anomalies24h, ev.LockLosses24h, ev.Holdovers24h),
			})
		}
		if s.alerts != nil {
			s.alerts.NotifyGPSAnomaly(ev.Kind, ev.Severity, ev.Details, ev.Anomalies24h, ev.LockLosses24h, ev.Holdovers24h)
		}
	})
	eng.SetHealthEventCallback(func(kind, severity, details string) {
		if s.sec != nil {
			s.sec.LogAudit(AuditEvent{
				Type:    "health_fault",
				User:    "system",
				Details: fmt.Sprintf("[%s/%s] %s", kind, severity, details),
			})
		}
		if s.alerts != nil {
			s.alerts.NotifyHealthFault(kind, severity, details)
		}
	})
	eng.SetDigitalInterferenceCallback(func(ev engine.DigitalInterferenceEvent) {
		if s.sec != nil {
			s.sec.LogAudit(AuditEvent{
				Timestamp: ev.Timestamp,
				Type:      "digital_interference",
				User:      "system",
				Details:   ev.Details,
			})
		}
		if s.alerts != nil {
			s.alerts.NotifyDigitalInterference(ev.Mode, ev.FrequencyHz, ev.Gated, ev.Confidence, ev.CarrierDBFS, ev.QuietingDB, ev.Details)
		}
	})
	eng.SetAudioCheckCallback(func(rec engine.AudioCheckRecord) {
		if s.sec != nil {
			s.sec.LogAudit(AuditEvent{
				Timestamp: rec.Timestamp,
				Type:      "audio_check",
				User:      "rf_user",
				Details: fmt.Sprintf("DTMF %s audio check: %q (RMS %.1f dBFS, peak %.2f kHz, %.1fs speech, parrot=%t)",
					rec.TriggerCode, rec.VerdictPhrase, rec.ActiveRMSDBFS, rec.PeakDevKHz, rec.SpeechDurationSec, rec.PlaybackSent),
			})
		}
	})
	digestCtx, digestCancel := context.WithCancel(context.Background())
	s.digestCancel = digestCancel
	s.alerts.StartDigestLoop(digestCtx, s.buildDigestReport)
	go s.watchdogSyncLoop(digestCtx)
	mux := http.NewServeMux()
	// Public read-only endpoints (signal stats + SDR waterfall + auth handshake)
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/public/state", s.handlePublicState)
	mux.HandleFunc("/api/public/events", s.handlePublicEvents)
	mux.HandleFunc("/api/auth/status", s.handleAuthStatus)
	mux.HandleFunc("/api/auth/bootstrap", s.handleAuthBootstrap)
	mux.HandleFunc("/api/auth/login", s.handleAuthLogin)
	mux.HandleFunc("/api/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("/api/auth/invite", s.handleAuthInvite)

	// Operator/Admin protected endpoints
	mux.HandleFunc("/api/presets", s.requireAuth(s.handlePresets))
	mux.HandleFunc("/api/presets/custom", s.requireAuth(s.handleCustomPresets))
	mux.HandleFunc("/api/repeaters/search", s.requireAuth(s.handleRepeaterSearch))
	mux.HandleFunc("/api/state", s.requireAuth(s.handleState))
	mux.HandleFunc("/api/start", s.requireAuth(s.handleStart))
	mux.HandleFunc("/api/stop", s.requireAuth(s.handleStop))
	mux.HandleFunc("/api/events", s.requireAuth(s.handleEvents))
	mux.HandleFunc("/api/audio.pcm", s.requireAuth(s.handleAudioPCM))
	mux.HandleFunc("/api/audio/prompt", s.requireAuth(s.handleAudioPromptWAV))
	mux.HandleFunc("/api/audio/prompt/play", s.requireAuth(s.handlePlayPromptOverVoter))
	mux.HandleFunc("/api/parrot/voices", s.requireAuth(s.handleParrotVoices))
	mux.HandleFunc("/api/parrot/config", s.requireAuth(s.handleParrotConfig))
	mux.HandleFunc("/api/capture/start", s.requireAuth(s.handleCaptureStart))
	mux.HandleFunc("/api/capture/stop", s.requireAuth(s.handleCaptureStop))
	mux.HandleFunc("/api/capture/auto", s.requireAuth(s.handleCaptureAuto))
	mux.HandleFunc("/api/capture/parrot", s.requireAuth(s.handleCaptureParrot))
	mux.HandleFunc("/api/capture/play-voter", s.requireAuth(s.handlePlayOverVoter))
	mux.HandleFunc("/api/capture/stop-voter", s.requireAuth(s.handleStopVoterPlay))
	mux.HandleFunc("/api/capture.wav", s.requireAuth(s.handleCaptureWAV))
	mux.HandleFunc("/api/iq/start", s.requireAuth(s.handleIQStart))
	mux.HandleFunc("/api/iq/stop", s.requireAuth(s.handleIQStop))
	mux.HandleFunc("/api/capture.cu8", s.requireAuth(s.handleCaptureIQ))
	mux.HandleFunc("/api/diagnostics.json", s.requireAuth(s.handleDiagnosticsJSON))
	mux.HandleFunc("/api/config.toml", s.requireAuth(s.handleConfigTOML))
	mux.HandleFunc("/api/config/import", s.requireAuth(s.handleConfigImport))
	mux.HandleFunc("/api/config/reset-defaults", s.requireAuth(s.handleResetDefaults))
	mux.HandleFunc("/api/gain", s.requireAuth(s.handleLiveGain))
	mux.HandleFunc("/api/audio-gain", s.requireAuth(s.handleLiveAudioGain))
	mux.HandleFunc("/api/voter-buffer", s.requireAuth(s.handleLiveVoterBuffer))
	mux.HandleFunc("/api/voter/watchdog", s.requireAuth(s.handleVoterWatchdogStatus))
	mux.HandleFunc("/api/voter/watchdog/switch", s.requireAuth(s.handleVoterWatchdogSwitch))
	mux.HandleFunc("/api/voter/watchdog/config", s.requireAdmin(s.handleVoterWatchdogConfig))
	mux.HandleFunc("/api/voter/watchdog/policy", s.requireAdmin(s.handleVoterWatchdogPolicy))
	mux.HandleFunc("/api/sdr/devices", s.requireAuth(s.handleSDRDevices))
	mux.HandleFunc("/api/gps/devices", s.requireAuth(s.handleGPSDevices))
	mux.HandleFunc("/api/rf/calibrate", s.requireAuth(s.handleRFCalibrate))
	mux.HandleFunc("/api/rf/calibrate-live", s.requireAuth(s.handleRFCalibrateLive))

	// Admin-only security, user management, email alerts & audit log endpoints
	mux.HandleFunc("/api/admin/users", s.requireAdmin(s.handleAdminUsers))
	mux.HandleFunc("/api/admin/users/password", s.requireAdmin(s.handleAdminUserPassword))
	mux.HandleFunc("/api/admin/invites", s.requireAdmin(s.handleAdminInvites))
	mux.HandleFunc("/api/admin/invites/email", s.requireAdmin(s.handleAdminInviteEmail))
	mux.HandleFunc("/api/admin/audit", s.requireAdmin(s.handleAdminAudit))
	mux.HandleFunc("/api/admin/audit/clear", s.requireAdmin(s.handleAdminAuditClear))
	mux.HandleFunc("/api/admin/audit/config", s.requireAdmin(s.handleAdminAuditConfig))
	mux.HandleFunc("/api/admin/audit.jsonl", s.requireAdmin(s.handleAdminAuditDownload))
	mux.HandleFunc("/api/admin/bans", s.requireAdmin(s.handleAdminBans))
	mux.HandleFunc("/api/admin/bans/unblock", s.requireAdmin(s.handleAdminUnblock))
	mux.HandleFunc("/api/admin/netinfo", s.requireAdmin(s.handleAdminNetInfo))
	mux.HandleFunc("/api/admin/email", s.requireAdmin(s.handleAdminEmail))
	mux.HandleFunc("/api/admin/email/test", s.requireAdmin(s.handleAdminEmailTest))
	mux.HandleFunc("/api/admin/email/digest", s.requireAdmin(s.handleAdminEmailDigest))
	mux.HandleFunc("/api/admin/webhook/test", s.requireAdmin(s.handleAdminWebhookTest))
	mux.HandleFunc("/api/admin/parrot/install-engine", s.requireAdmin(s.handleParrotInstallEngine))

	s.httpSrv = &http.Server{
		Handler:           s.securityMiddleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s
}

func (s *Server) Start() (string, error) {
	ln, err := net.Listen("tcp", s.listen)
	if err != nil {
		return "", fmt.Errorf("web listen %q: %w", s.listen, err)
	}
	s.listener = ln
	go func() {
		_ = s.httpSrv.Serve(ln)
	}()

	addr := ln.Addr().String()
	host, port, err := net.SplitHostPort(addr)
	if err == nil && (host == "" || host == "0.0.0.0" || host == "::") {
		addr = net.JoinHostPort("127.0.0.1", port)
	}
	return "http://" + addr, nil
}

// BoundAddr returns the actual TCP socket address bound by the Web server (e.g. 0.0.0.0:8080 or 127.0.0.1:8080).
func (s *Server) BoundAddr() string {
	if s.listener == nil {
		return s.listen
	}
	return s.listener.Addr().String()
}

func (s *Server) Shutdown(ctx context.Context) error {
	if s.digestCancel != nil {
		s.digestCancel()
	}
	if s.alerts != nil {
		s.alerts.Close()
	}
	return s.httpSrv.Shutdown(ctx)
}

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; media-src 'self' blob:;")

		if s.sec != nil {
			if blocked, reason := s.sec.CheckRequest(r); blocked {
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error":  "Access temporarily blocked by security guard",
					"reason": reason,
				})
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) currentActor(r *http.Request) (user, role, ip string) {
	ip = ClientIP(r)
	if s.sec == nil {
		return "local", "admin", ip
	}
	if sess := s.sec.SessionFromRequest(r); sess != nil {
		return sess.Username, sess.Role, ip
	}
	return "", "", ip
}

func (s *Server) audit(r *http.Request, evType, details string) {
	if s.sec == nil {
		return
	}
	user, _, ip := s.currentActor(r)
	s.sec.LogAudit(AuditEvent{
		Type:        evType,
		IP:          ip,
		CountryCode: ClientCountryHint(r),
		User:        user,
		Method:      r.Method,
		Path:        r.URL.Path,
		UserAgent:   r.UserAgent(),
		Details:     details,
	})
}

func (s *Server) requireAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.sec == nil {
			h(w, r)
			return
		}
		if s.sec.SessionFromRequest(r) == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error":          "authentication required",
				"setup_required": !s.sec.HasUsers(),
			})
			return
		}
		h(w, r)
	}
}

func (s *Server) requireAdmin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.sec == nil {
			h(w, r)
			return
		}
		sess := s.sec.SessionFromRequest(r)
		if sess == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error":          "authentication required",
				"setup_required": !s.sec.HasUsers(),
			})
			return
		}
		if sess.Role != "admin" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin privileges required"})
			return
		}
		h(w, r)
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		if s.sec != nil {
			s.sec.RecordNotFound(r)
		}
		http.NotFound(w, r)
		return
	}
	if s.sec != nil {
		user, _, _ := s.currentActor(r)
		s.sec.RecordPageVisit(r, user)
	}
	data, err := fs.ReadFile(staticFS, "static/index.html")
	if err != nil {
		http.Error(w, "ui asset missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

// PublicState is served on the unprotected dashboard: live signal stats + SDR waterfall ONLY.
// Never includes software version, OS/arch, config secrets, passwords, internal voter host/IPs, or control endpoints.
type PublicVoterSummary struct {
	Enabled         bool   `json:"enabled"`
	Paused          bool   `json:"paused,omitempty"`
	Authenticated   bool   `json:"authenticated"`
	VotingMode      string `json:"voting_mode,omitempty"`
	VotingGated     bool   `json:"voting_gated,omitempty"`
	AudioFramesSent uint64 `json:"audio_frames_sent"`
}

type PublicGPSSummary struct {
	Enabled    bool   `json:"enabled"`
	State      string `json:"state"`
	Satellites int    `json:"satellites"`
}

type PublicState struct {
	Running      bool               `json:"running"`
	FrequencyHz  int64              `json:"frequency_hz"`
	CTCSSHz      float64            `json:"ctcss_hz"`
	SquelchMode  string             `json:"squelch_mode"`
	Voter        PublicVoterSummary `json:"voter"`
	GPS          PublicGPSSummary   `json:"gps"`
	Latest       telemetry.Snapshot `json:"latest"`
	HasTelemetry bool               `json:"has_telemetry"`
}

func (s *Server) buildPublicState() PublicState {
	st := s.engine.State()
	cfg := s.engine.Config()
	return PublicState{
		Running:     st.Running,
		FrequencyHz: cfg.SDR.FrequencyHz,
		CTCSSHz:     cfg.Squelch.CTCSSHz,
		SquelchMode: cfg.Squelch.Mode,
		Voter: PublicVoterSummary{
			Enabled:         st.Voter.Enabled,
			Paused:          st.Voter.Paused,
			Authenticated:   st.Voter.Authenticated,
			VotingMode:      st.Voter.VotingMode,
			VotingGated:     st.Voter.VotingGated,
			AudioFramesSent: st.Voter.AudioFramesSent,
		},
		GPS: PublicGPSSummary{
			Enabled:    st.GPS.Enabled,
			State:      st.GPS.State,
			Satellites: st.GPS.Satellites,
		},
		Latest:       st.Latest,
		HasTelemetry: st.HasTelemetry,
	}
}

func (s *Server) handlePublicState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.buildPublicState())
}

func parseSSEInterval(r *http.Request) time.Duration {
	const defaultMs = 100
	raw := strings.TrimSpace(r.URL.Query().Get("ms"))
	if raw == "" {
		return defaultMs * time.Millisecond
	}
	ms, err := strconv.Atoi(raw)
	if err != nil {
		return defaultMs * time.Millisecond
	}
	if ms < 40 {
		ms = 40
	} else if ms > 500 {
		ms = 500
	}
	return time.Duration(ms) * time.Millisecond
}

func (s *Server) handlePublicEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	send := func() {
		payload, err := json.Marshal(s.buildPublicState())
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
		flusher.Flush()
	}

	send()
	ticker := time.NewTicker(parseSSEInterval(r))
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			send()
		}
	}
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if s.sec == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"auth_enabled":   false,
			"authenticated":  true,
			"setup_required": false,
			"username":       "local",
			"role":           "admin",
		})
		return
	}
	sess := s.sec.SessionFromRequest(r)
	ip := ClientIP(r)
	resp := map[string]any{
		"auth_enabled":    true,
		"authenticated":   sess != nil,
		"setup_required":  !s.sec.HasUsers(),
		"is_local_client": IsLocalOrPrivateIP(ip),
	}
	if sess != nil {
		resp["username"] = sess.Username
		resp["role"] = sess.Role
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAuthBootstrap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.sec == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "security is not enabled"})
		return
	}
	if s.sec.HasUsers() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "initial admin account already exists"})
		return
	}
	var req struct {
		Username   string `json:"username"`
		Password   string `json:"password"`
		SetupToken string `json:"setup_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	ip := ClientIP(r)
	if !IsLocalOrPrivateIP(ip) && strings.TrimSpace(req.SetupToken) != s.sec.SetupToken() {
		s.sec.LogAudit(AuditEvent{
			Type: "login_fail", IP: ip, User: req.Username, Method: r.Method, Path: r.URL.Path,
			UserAgent: r.UserAgent(), Details: "Blocked remote first-admin bootstrap without valid setup_token",
		})
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "remote initial admin setup requires the one-time Setup Token printed in sdr-voter server logs (or open from localhost/LAN/Tailscale)",
		})
		return
	}

	u, err := s.sec.CreateUser(req.Username, req.Password, "admin", "bootstrap")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.sec.LogAudit(AuditEvent{
		Type: "user_created", IP: ip, CountryCode: ClientCountryHint(r), User: u.Username, Method: r.Method, Path: r.URL.Path,
		UserAgent: r.UserAgent(), Details: fmt.Sprintf("Created initial admin account %q", u.Username),
	})
	s.notifyAccountOp(r, "created (bootstrap)", "bootstrap", u.Username, u.Role)
	sess, err := s.sec.Authenticate(ip, r.UserAgent(), req.Username, req.Password)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	setSessionCookie(w, r, sess)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"username":      sess.Username,
		"role":          sess.Role,
	})
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.sec == nil {
		writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "username": "local", "role": "admin"})
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	sess, err := s.sec.Authenticate(ClientIP(r), r.UserAgent(), req.Username, req.Password)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	setSessionCookie(w, r, sess)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"username":      sess.Username,
		"role":          sess.Role,
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.sec != nil {
		if c, err := r.Cookie(sessionCookieName); err == nil {
			s.audit(r, "logout", "Signed out")
			s.sec.RevokeSession(c.Value)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": false})
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, sess *Session) {
	isHTTPS := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sess.Token,
		Path:     "/",
		Expires:  sess.ExpiresAt,
		HttpOnly: true,
		Secure:   isHTTPS,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	if s.sec == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "security not enabled"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"users": s.sec.ListUsers()})
	case http.MethodPost:
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Role     string `json:"role"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		actor, _, _ := s.currentActor(r)
		u, err := s.sec.CreateUser(req.Username, req.Password, req.Role, actor)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.audit(r, "user_created", fmt.Sprintf("Created user %q (role=%s)", u.Username, u.Role))
		s.notifyAccountOp(r, "created", actor, u.Username, u.Role)
		writeJSON(w, http.StatusOK, map[string]any{"user": u, "users": s.sec.ListUsers()})
	case http.MethodDelete:
		username := r.URL.Query().Get("username")
		actor, _, _ := s.currentActor(r)
		if err := s.sec.DeleteUser(username); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.audit(r, "user_deleted", fmt.Sprintf("Deleted user %q", username))
		s.notifyAccountOp(r, "deleted", actor, username, "-")
		writeJSON(w, http.StatusOK, map[string]any{"users": s.sec.ListUsers()})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAdminInvites(w http.ResponseWriter, r *http.Request) {
	if s.sec == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "security not enabled"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"invites": s.sec.ListInvites()})
	case http.MethodPost:
		var req struct {
			Role           string `json:"role"`
			UsernameHint   string `json:"username_hint"`
			ExpiresMinutes int    `json:"expires_minutes"`
			Email          string `json:"email"`
			BaseURL        string `json:"base_url"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if req.ExpiresMinutes <= 0 {
			req.ExpiresMinutes = 24 * 60
		}
		actor, _, _ := s.currentActor(r)
		inv, token, err := s.sec.CreateInvite(req.Role, req.UsernameHint, actor, time.Duration(req.ExpiresMinutes)*time.Minute)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		inviteURL := buildInviteURL(r, req.BaseURL, token)
		emailTo := strings.TrimSpace(req.Email)
		emailSent := false
		emailErr := ""
		if emailTo != "" {
			if err := s.alerts.SendInviteEmail(s.engine.Config().Email, emailTo, inviteURL, inv.Role, inv.UsernameHint, actor, inv.ExpiresAt); err != nil {
				emailErr = err.Error()
			} else {
				emailSent = true
			}
		}
		hintDesc := ""
		if inv.UsernameHint != "" {
			hintDesc = fmt.Sprintf(", hint=%q", inv.UsernameHint)
		}
		emailDesc := ""
		if emailSent {
			emailDesc = fmt.Sprintf(", emailed to %s", emailTo)
		}
		s.audit(r, "invite_created", fmt.Sprintf("Created %s invite %s (expires in %dm%s%s)", inv.Role, inv.ID, req.ExpiresMinutes, hintDesc, emailDesc))
		writeJSON(w, http.StatusOK, map[string]any{
			"invite":      inv,
			"token":       token,
			"invite_url":  inviteURL,
			"email_sent":  emailSent,
			"email_to":    emailTo,
			"email_error": emailErr,
			"invites":     s.sec.ListInvites(),
		})
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if err := s.sec.RevokeInvite(id); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.audit(r, "invite_revoked", fmt.Sprintf("Revoked pending invite %s", id))
		writeJSON(w, http.StatusOK, map[string]any{"invites": s.sec.ListInvites()})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func buildInviteURL(r *http.Request, requestedBase, token string) string {
	base := strings.TrimSpace(requestedBase)
	if u, err := url.Parse(base); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
		u.RawQuery = "invite=" + url.QueryEscape(token)
		u.Fragment = ""
		return u.String()
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	return fmt.Sprintf("%s://%s/?invite=%s", scheme, host, url.QueryEscape(token))
}

func (s *Server) handleAdminInviteEmail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.sec == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "security not enabled"})
		return
	}
	var req struct {
		Token   string `json:"token"`
		Email   string `json:"email"`
		BaseURL string `json:"base_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	emailTo := strings.TrimSpace(req.Email)
	if emailTo == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "recipient email address is required"})
		return
	}
	inv, err := s.sec.ValidateInvite(req.Token)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	actor, _, _ := s.currentActor(r)
	inviteURL := buildInviteURL(r, req.BaseURL, req.Token)
	if err := s.alerts.SendInviteEmail(s.engine.Config().Email, emailTo, inviteURL, inv.Role, inv.UsernameHint, actor, inv.ExpiresAt); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.audit(r, "invite_created", fmt.Sprintf("Emailed %s invite %s to %s", inv.Role, inv.ID, emailTo))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "email_to": emailTo})
}

func (s *Server) handleAuthInvite(w http.ResponseWriter, r *http.Request) {
	if s.sec == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "security not enabled"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		token := r.URL.Query().Get("token")
		inv, err := s.sec.ValidateInvite(token)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"valid": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"valid":         true,
			"role":          inv.Role,
			"username_hint": inv.UsernameHint,
			"expires_at":    inv.ExpiresAt,
		})
	case http.MethodPost:
		var req struct {
			Token    string `json:"token"`
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		ip := ClientIP(r)
		u, inv, err := s.sec.RedeemInvite(req.Token, req.Username, req.Password)
		if err != nil {
			if strings.Contains(err.Error(), "invalid or has expired") {
				s.sec.LogAudit(AuditEvent{
					Type: "login_fail", IP: ip, CountryCode: ClientCountryHint(r), Method: r.Method, Path: r.URL.Path,
					UserAgent: r.UserAgent(), Details: "Failed invite redemption (invalid or expired token)",
				})
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.sec.LogAudit(AuditEvent{
			Type: "invite_redeemed", IP: ip, CountryCode: ClientCountryHint(r), User: u.Username, Method: r.Method, Path: r.URL.Path,
			UserAgent: r.UserAgent(), Details: fmt.Sprintf("Redeemed invite %s created by %q (role=%s)", inv.ID, inv.CreatedBy, u.Role),
		})
		s.notifyAccountOp(r, "created (invite)", inv.CreatedBy, u.Username, u.Role)
		sess, err := s.sec.Authenticate(ip, r.UserAgent(), req.Username, req.Password)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		setSessionCookie(w, r, sess)
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated": true,
			"username":      sess.Username,
			"role":          sess.Role,
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAdminUserPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.sec == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "security not enabled"})
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if err := s.sec.UpdatePassword(req.Username, req.Password); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	actor, _, _ := s.currentActor(r)
	s.audit(r, "password_changed", fmt.Sprintf("Updated password for user %q", req.Username))
	s.notifyAccountOp(r, "password changed", actor, req.Username, "-")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	if s.sec == nil {
		writeJSON(w, http.StatusOK, map[string]any{"events": []AuditEvent{}, "stats": AuditStats{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"events": s.sec.AuditEvents(250),
		"stats":  s.sec.AuditStats(),
	})
}

func (s *Server) handleAdminAuditClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.sec == nil {
		writeJSON(w, http.StatusOK, map[string]any{"events": []AuditEvent{}, "stats": AuditStats{}})
		return
	}
	actor, _, ip := s.currentActor(r)
	if err := s.sec.ClearAuditLog(actor, ip); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"events": s.sec.AuditEvents(250),
		"stats":  s.sec.AuditStats(),
	})
}

func (s *Server) handleAdminAuditConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.sec == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "security not enabled"})
		return
	}
	var req struct {
		MaxSizeKB int `json:"max_size_kb"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	kb, err := s.sec.SetAuditMaxSizeKB(req.MaxSizeKB)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if kb == 0 {
		s.audit(r, "config_changed", "audit_max_size_kb = unlimited")
	} else {
		s.audit(r, "config_changed", fmt.Sprintf("audit_max_size_kb = %d KB", kb))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"events": s.sec.AuditEvents(250),
		"stats":  s.sec.AuditStats(),
	})
}

func (s *Server) handleAdminAuditDownload(w http.ResponseWriter, r *http.Request) {
	if s.sec == nil {
		http.Error(w, "security not enabled", http.StatusNotFound)
		return
	}
	events := s.sec.AuditEvents(maxAuditEntries)
	var buf bytes.Buffer
	for _, ev := range events {
		if b, err := json.Marshal(ev); err == nil {
			buf.Write(b)
			buf.WriteByte('\n')
		}
	}
	name := fmt.Sprintf("sdr-voter-audit-%s.jsonl", time.Now().UTC().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleAdminBans(w http.ResponseWriter, r *http.Request) {
	if s.sec == nil {
		writeJSON(w, http.StatusOK, map[string]any{"bans": []IPBan{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bans": s.sec.ListBans()})
}

func (s *Server) handleAdminUnblock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.sec == nil {
		writeJSON(w, http.StatusOK, map[string]any{"bans": []IPBan{}})
		return
	}
	var req struct {
		IP string `json:"ip"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	actor, _, actorIP := s.currentActor(r)
	s.sec.UnblockIP(strings.TrimSpace(req.IP), actor, actorIP)
	writeJSON(w, http.StatusOK, map[string]any{"bans": s.sec.ListBans()})
}

func (s *Server) handleAdminNetInfo(w http.ResponseWriter, r *http.Request) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := ClientIP(r)
	var geo GeoInfo
	if s.sec != nil && s.sec.geo != nil {
		geo = s.sec.geo.ResolveAsync(ip, ClientCountryHint(r), s.sec.backfillGeo)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"detected_client_ip": ip,
		"country_code":       geo.CountryCode,
		"country":            geo.Country,
		"isp":                geo.ISP,
		"remote_addr":        host,
		"trusted_proxy":      isTrustedProxyIP(host),
		"cf_connecting_ip":   r.Header.Get("CF-Connecting-IP"),
		"x_real_ip":          r.Header.Get("X-Real-IP"),
		"x_forwarded_for":    r.Header.Get("X-Forwarded-For"),
	})
}

func (s *Server) handlePresets(w http.ResponseWriter, r *http.Request) {
	var custom []FrequencyPreset
	if s.presetStore != nil {
		custom = s.presetStore.List()
	}
	writeJSON(w, http.StatusOK, BuildPresetsResponse(custom))
}

func (s *Server) handleCustomPresets(w http.ResponseWriter, r *http.Request) {
	if s.presetStore == nil {
		s.presetStore = NewPresetStore("")
	}
	switch r.Method {
	case http.MethodPost:
		var req FrequencyPreset
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		saved, err := s.presetStore.Add(req)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.audit(r, "config_changed", fmt.Sprintf("Saved custom preset %q (%.4f MHz, PL %.1f Hz)", saved.Label, float64(saved.FrequencyHz)/1e6, saved.CTCSSHz))
		writeJSON(w, http.StatusOK, BuildPresetsResponse(s.presetStore.List()))
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if err := s.presetStore.Delete(id); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.audit(r, "config_changed", fmt.Sprintf("Deleted custom preset %q", id))
		writeJSON(w, http.StatusOK, BuildPresetsResponse(s.presetStore.List()))
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleRepeaterSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	st := r.URL.Query().Get("state")
	band := r.URL.Query().Get("band")
	aslOnly := r.URL.Query().Get("asl") == "1"
	res := SearchBundledRepeaters(q, st, band, aslOnly, 60)
	writeJSON(w, http.StatusOK, res)
}

type stateResponse struct {
	State      engine.StateSnapshot `json:"state"`
	Config     config.Config        `json:"config"`
	ConfigPath string               `json:"config_path,omitempty"`
}

func (s *Server) safeClientConfig(cfg config.Config) config.Config {
	cfg.Email.Password = ""
	cfg.Webhook.URL = ""
	cfg.Webhook.AuthToken = ""
	cfg.Webhook.UserKey = ""
	cfg.Voter.WatchdogAPIKey = ""
	return cfg
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	cfg := s.safeClientConfig(s.engine.Config())
	writeJSON(w, http.StatusOK, stateResponse{
		State:      s.engine.State(),
		Config:     cfg,
		ConfigPath: s.saveCfgPath,
	})
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Config *config.Config `json:"config"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid json: %v", err)})
		return
	}
	oldCfg := s.engine.Config()
	cfg := oldCfg
	if req.Config != nil {
		cfg = *req.Config
		// Preserve Admin SMTP Email, Webhook, and Watchdog pairing secrets when starting from Tab 2.
		cfg.Email = oldCfg.Email
		cfg.Webhook = oldCfg.Webhook
		if strings.TrimSpace(cfg.Voter.WatchdogURL) == "" && strings.TrimSpace(oldCfg.Voter.WatchdogURL) != "" {
			cfg.Voter.WatchdogURL = oldCfg.Voter.WatchdogURL
		}
		if strings.TrimSpace(cfg.Voter.WatchdogAPIKey) == "" {
			cfg.Voter.WatchdogAPIKey = oldCfg.Voter.WatchdogAPIKey
		}
		if strings.TrimSpace(cfg.Voter.WatchdogNode) == "" {
			cfg.Voter.WatchdogNode = oldCfg.Voter.WatchdogNode
		}
		if strings.TrimSpace(cfg.Voter.WatchdogPrimaryClient) == "" {
			cfg.Voter.WatchdogPrimaryClient = oldCfg.Voter.WatchdogPrimaryClient
		}
		if strings.TrimSpace(cfg.Voter.WatchdogBackupClient) == "" {
			cfg.Voter.WatchdogBackupClient = oldCfg.Voter.WatchdogBackupClient
		}
		// Custom DSP channel filter bandwidth selection is only enabled when sample_rate_hz > 240000.
		if cfg.SDR.SampleRateHz <= 240000 || cfg.DSP.ChannelBWHz <= 0 {
			cfg.DSP.ChannelBWHz = config.Default().DSP.ChannelBWHz
		}
	}
	if err := s.engine.Start(cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if s.saveCfgPath != "" {
		_ = config.SaveFile(s.saveCfgPath, cfg, true)
	}
	diff := DiffConfigs(oldCfg, cfg)
	s.audit(r, "config_changed", fmt.Sprintf("Applied & started receiver (%s)", diff))
	writeJSON(w, http.StatusOK, stateResponse{
		State:      s.engine.State(),
		Config:     s.safeClientConfig(s.engine.Config()),
		ConfigPath: s.saveCfgPath,
	})
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.engine.Stop()
	s.audit(r, "receiver_stopped", "Stopped receiver")
	writeJSON(w, http.StatusOK, stateResponse{
		State:  s.engine.State(),
		Config: s.engine.Config(),
	})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	send := func() {
		payload, err := json.Marshal(s.engine.State())
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
		flusher.Flush()
	}

	send()
	ticker := time.NewTicker(parseSSEInterval(r))
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			send()
		}
	}
}

func (s *Server) handleAudioPCM(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Audio-Sample-Rate", "8000")
	w.Header().Set("X-Audio-Format", "s16le")

	ch, unsub := s.engine.SubscribeAudio(32)
	defer unsub()

	for {
		select {
		case <-r.Context().Done():
			return
		case chunk, ok := <-ch:
			if !ok {
				return
			}
			if _, err := w.Write(chunk); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleCaptureStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.engine.StartRecording()
	writeJSON(w, http.StatusOK, s.engine.State())
}

func (s *Server) handleCaptureStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.engine.StopRecording()
	writeJSON(w, http.StatusOK, s.engine.State())
}

func (s *Server) handleCaptureAuto(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid json: %v", err)})
		return
	}
	s.engine.SetAutoRecord(req.Enabled)
	writeJSON(w, http.StatusOK, s.engine.State())
}

func (s *Server) handleCaptureParrot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid json: %v", err)})
		return
	}
	s.engine.SetAutoParrot(req.Enabled)
	s.audit(r, "config_changed", fmt.Sprintf("auto_parrot = %t", req.Enabled))
	writeJSON(w, http.StatusOK, s.engine.State())
}

func (s *Server) handlePlayOverVoter(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.engine.PlayRecordedOverVoter(0); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.audit(r, "repeater_tx", "Sent recorded audio clip over AllStarLink chan_voter")
	writeJSON(w, http.StatusOK, s.engine.State())
}

func (s *Server) handleStopVoterPlay(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.engine.StopVoterPlayback()
	writeJSON(w, http.StatusOK, s.engine.State())
}

func (s *Server) handleCaptureWAV(w http.ResponseWriter, r *http.Request) {
	wav, err := s.engine.RecordedWAV()
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	name := fmt.Sprintf("sdr-voter-audio-%s.wav", time.Now().UTC().Format("20060102-150405"))
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	}
	http.ServeContent(w, r, name, time.Now().UTC(), bytes.NewReader(wav))
}

func (s *Server) handleIQStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.engine.StartIQRecording()
	writeJSON(w, http.StatusOK, s.engine.State())
}

func (s *Server) handleIQStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.engine.StopIQRecording()
	writeJSON(w, http.StatusOK, s.engine.State())
}

func (s *Server) handleCaptureIQ(w http.ResponseWriter, r *http.Request) {
	data, rate, freq, err := s.engine.RecordedIQ()
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	name := fmt.Sprintf("sdr-voter-iq-%dHz-%dsps-%s.cu8", freq, rate, time.Now().UTC().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	_, _ = w.Write(data)
}

func (s *Server) handleDiagnosticsJSON(w http.ResponseWriter, r *http.Request) {
	var recentAudit any
	if s.sec != nil {
		recentAudit = s.sec.AuditEvents(50)
	}
	data, err := s.engine.ExportDiagnosticJSONWithAudit(recentAudit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	name := fmt.Sprintf("sdr-voter-diag-%s.json", time.Now().UTC().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	_, _ = w.Write(data)
}

func (s *Server) handleConfigTOML(w http.ResponseWriter, r *http.Request) {
	cfg := s.engine.Config()
	includeSecrets := r.URL.Query().Get("include_secrets") == "1"
	toml := config.FormatTOML(cfg, includeSecrets)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="sdr-voter.toml"`)
	_, _ = w.Write([]byte(toml))
}

func (s *Server) handleConfigImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 256*1024))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("read body: %v", err)})
		return
	}
	tomlText := string(raw)
	if strings.HasPrefix(strings.TrimSpace(tomlText), "{") {
		var req struct {
			TOML string `json:"toml"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid json: %v", err)})
			return
		}
		tomlText = req.TOML
	}
	if strings.TrimSpace(tomlText) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty TOML configuration"})
		return
	}

	cur := s.engine.Config()
	parsed, err := config.ParseTOML(strings.NewReader(tomlText), "import.toml", config.Default())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	parsed.Telemetry.WebEnabled = cur.Telemetry.WebEnabled
	if parsed.Telemetry.WebListen == "" {
		parsed.Telemetry.WebListen = cur.Telemetry.WebListen
	}
	if parsed.Voter.ClientPassword == "" && cur.Voter.ClientPassword != "" && parsed.Voter.Host == cur.Voter.Host {
		parsed.Voter.ClientPassword = cur.Voter.ClientPassword
	}
	if parsed.Voter.HostPassword == "" && cur.Voter.HostPassword != "" && parsed.Voter.Host == cur.Voter.Host {
		parsed.Voter.HostPassword = cur.Voter.HostPassword
	}
	if parsed.Voter.WatchdogAPIKey == "" && cur.Voter.WatchdogAPIKey != "" {
		parsed.Voter.WatchdogAPIKey = cur.Voter.WatchdogAPIKey
	}
	if parsed.Email.Password == "" && cur.Email.Password != "" && parsed.Email.SMTPHost == cur.Email.SMTPHost {
		parsed.Email.Password = cur.Email.Password
	}
	if parsed.Webhook.URL == "" && cur.Webhook.URL != "" {
		parsed.Webhook.URL = cur.Webhook.URL
	}
	if parsed.Webhook.AuthToken == "" && cur.Webhook.AuthToken != "" {
		parsed.Webhook.AuthToken = cur.Webhook.AuthToken
	}
	if parsed.Webhook.UserKey == "" && cur.Webhook.UserKey != "" {
		parsed.Webhook.UserKey = cur.Webhook.UserKey
	}

	s.engine.SetConfig(parsed)
	if s.alerts != nil {
		s.alerts.UpdateConfig(parsed.Email)
		s.alerts.UpdateWebhookConfig(parsed.Webhook)
	}
	if s.saveCfgPath != "" {
		_ = config.SaveFile(s.saveCfgPath, parsed, true)
	}
	s.audit(r, "config_changed", fmt.Sprintf("Imported TOML config (%s)", DiffConfigs(cur, parsed)))
	writeJSON(w, http.StatusOK, stateResponse{
		State:      s.engine.State(),
		Config:     s.safeClientConfig(parsed),
		ConfigPath: s.saveCfgPath,
	})
}

func (s *Server) handleResetDefaults(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	oldCfg := s.engine.Config()
	wasRunning := s.engine.State().Running
	resetCfg := config.ResetTuningDefaults(oldCfg)
	if wasRunning {
		if err := s.engine.Start(resetCfg); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	} else {
		s.engine.SetConfig(resetCfg)
	}
	if s.saveCfgPath != "" {
		_ = config.SaveFile(s.saveCfgPath, resetCfg, true)
	}
	s.audit(r, "defaults_reset", fmt.Sprintf("Reset RF/Audio/Squelch defaults (%s)", DiffConfigs(oldCfg, resetCfg)))
	writeJSON(w, http.StatusOK, stateResponse{
		State:      s.engine.State(),
		Config:     s.engine.Config(),
		ConfigPath: s.saveCfgPath,
	})
}

func (s *Server) handleLiveGain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		GainMode  string  `json:"gain_mode"`
		GainDB    float64 `json:"gain_db"`
		GainMaxDB float64 `json:"gain_max_db"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid json: %v", err)})
		return
	}
	oldCfg := s.engine.Config()
	cfg, err := s.engine.SetLiveGain(req.GainMode, req.GainDB, req.GainMaxDB)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if s.saveCfgPath != "" {
		_ = config.SaveFile(s.saveCfgPath, cfg, true)
	}
	s.audit(r, "gain_changed", DiffConfigs(oldCfg, cfg))
	writeJSON(w, http.StatusOK, stateResponse{
		State:      s.engine.State(),
		Config:     cfg,
		ConfigPath: s.saveCfgPath,
	})
}

func (s *Server) handleLiveAudioGain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		AudioGain float64 `json:"audio_gain"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid json: %v", err)})
		return
	}
	oldCfg := s.engine.Config()
	cfg, err := s.engine.SetLiveAudioGain(req.AudioGain)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if s.saveCfgPath != "" {
		_ = config.SaveFile(s.saveCfgPath, cfg, true)
	}
	s.audit(r, "audio_gain_changed", DiffConfigs(oldCfg, cfg))
	writeJSON(w, http.StatusOK, stateResponse{
		State:      s.engine.State(),
		Config:     cfg,
		ConfigPath: s.saveCfgPath,
	})
}

func (s *Server) handleLiveVoterBuffer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TxBufferSamples int `json:"tx_buffer_samples"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid json: %v", err)})
		return
	}
	oldCfg := s.engine.Config()
	cfg, err := s.engine.SetLiveVoterBuffer(req.TxBufferSamples)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if s.saveCfgPath != "" {
		_ = config.SaveFile(s.saveCfgPath, cfg, true)
	}
	s.audit(r, "voter_buffer_changed", DiffConfigs(oldCfg, cfg))
	writeJSON(w, http.StatusOK, stateResponse{
		State:      s.engine.State(),
		Config:     s.safeClientConfig(cfg),
		ConfigPath: s.saveCfgPath,
	})
}

func validateWatchdogURL(raw string) (string, error) {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if u == "" {
		return "", nil
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return "", fmt.Errorf("watchdog_url must start with http:// or https://")
	}
	return u, nil
}

func (s *Server) callWatchdogAPI(ctx context.Context, baseURL, apiKey, method, path string, bodyObj any) (map[string]any, int, error) {
	var bodyReader io.Reader
	if bodyObj != nil {
		raw, err := json.Marshal(bodyObj)
		if err != nil {
			return nil, 0, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, strings.TrimRight(baseURL, "/")+path, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	if bodyObj != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("invalid watchdog response (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		msg, _ := out["error"].(string)
		if msg == "" {
			msg = fmt.Sprintf("watchdog returned HTTP %d", resp.StatusCode)
		}
		return out, resp.StatusCode, errors.New(msg)
	}
	return out, resp.StatusCode, nil
}

func (s *Server) handleVoterWatchdogStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.engine.Config()
	baseURL := strings.TrimSpace(cfg.Voter.WatchdogURL)
	apiKey := strings.TrimSpace(cfg.Voter.WatchdogAPIKey)
	if baseURL == "" || apiKey == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured":   false,
			"has_api_key":  apiKey != "",
			"watchdog_url": baseURL,
		})
		return
	}
	status, _, err := s.callWatchdogAPI(r.Context(), baseURL, apiKey, http.MethodGet, "/api/watchdog/status", nil)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured":   true,
			"has_api_key":  true,
			"watchdog_url": baseURL,
			"reachable":    false,
			"error":        err.Error(),
		})
		return
	}
	s.applyWatchdogPauseState(status)
	writeJSON(w, http.StatusOK, map[string]any{
		"configured":   true,
		"has_api_key":  true,
		"watchdog_url": baseURL,
		"reachable":    true,
		"status":       status,
	})
}

func (s *Server) applyWatchdogPauseState(status map[string]any) {
	if status == nil {
		return
	}
	activeMode, _ := status["active_mode"].(string)
	switch activeMode {
	case "backup":
		bkp, _ := status["backup_client"].(string)
		ov, _ := status["override"].(string)
		reason := "Hardware RTCM active"
		if bkp != "" {
			if ov == "manual_backup" {
				reason = fmt.Sprintf("Hardware RTCM (%s) active — manual switch", bkp)
			} else {
				reason = fmt.Sprintf("Hardware RTCM (%s) active — failover", bkp)
			}
		}
		s.engine.SetVoterPaused(true, reason)
	case "primary":
		s.engine.SetVoterPaused(false, "")
	}
}

func (s *Server) watchdogSyncLoop(ctx context.Context) {
	syncOnce := func() {
		cfg := s.engine.Config()
		baseURL := strings.TrimSpace(cfg.Voter.WatchdogURL)
		apiKey := strings.TrimSpace(cfg.Voter.WatchdogAPIKey)
		if baseURL == "" || apiKey == "" {
			return
		}
		status, _, err := s.callWatchdogAPI(ctx, baseURL, apiKey, http.MethodGet, "/api/watchdog/status", nil)
		if err != nil {
			return
		}
		s.applyWatchdogPauseState(status)
	}

	syncOnce()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			syncOnce()
		}
	}
}

func (s *Server) handleVoterWatchdogSwitch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Target string `json:"target"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid json: %v", err)})
		return
	}
	target := strings.ToLower(strings.TrimSpace(req.Target))
	if target != "primary" && target != "backup" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "target must be 'primary' (SDR Voter) or 'backup' (Hardware RTCM)"})
		return
	}
	cfg := s.engine.Config()
	baseURL := strings.TrimSpace(cfg.Voter.WatchdogURL)
	apiKey := strings.TrimSpace(cfg.Voter.WatchdogAPIKey)
	if baseURL == "" || apiKey == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "watchdog pairing is not configured (set Watchdog URL and API key first)"})
		return
	}
	actor, _, _ := s.currentActor(r)
	if actor == "" {
		actor = "operator"
	}

	// When switching to hardware RTCM (backup), pause voter auth immediately before reloading
	// chan_voter so no rejected auth packets are sent while RTCM is active (revert on error).
	prevSt := s.engine.State().Voter
	if target == "backup" {
		s.engine.SetVoterPaused(true, "Switching to hardware RTCM")
	}

	status, code, err := s.callWatchdogAPI(r.Context(), baseURL, apiKey, http.MethodPost, "/api/watchdog/switch", map[string]string{
		"target": target,
		"actor":  actor,
	})
	if err != nil {
		if target == "backup" && !prevSt.Paused {
			s.engine.SetVoterPaused(false, "")
		}
		httpCode := http.StatusBadGateway
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			httpCode = code
		}
		writeJSON(w, httpCode, map[string]string{"error": err.Error()})
		return
	}
	s.applyWatchdogPauseState(status)
	activeClient, _ := status["active_client"].(string)
	s.audit(r, "voter_switch", fmt.Sprintf("Switched site voter receiver to %s (%s)", target, activeClient))
	writeJSON(w, http.StatusOK, map[string]any{
		"configured":   true,
		"has_api_key":  true,
		"watchdog_url": baseURL,
		"reachable":    true,
		"status":       status,
	})
}

func (s *Server) handleVoterWatchdogConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		WatchdogURL    string `json:"watchdog_url"`
		WatchdogAPIKey string `json:"watchdog_api_key"`
		ClearAPIKey    bool   `json:"clear_api_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid json: %v", err)})
		return
	}
	normURL, err := validateWatchdogURL(req.WatchdogURL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	oldCfg := s.engine.Config()
	cfg := oldCfg
	cfg.Voter.WatchdogURL = normURL
	if req.ClearAPIKey {
		cfg.Voter.WatchdogAPIKey = ""
	} else if k := strings.TrimSpace(req.WatchdogAPIKey); k != "" {
		cfg.Voter.WatchdogAPIKey = k
	}
	s.engine.SetConfig(cfg)
	if s.saveCfgPath != "" {
		_ = config.SaveFile(s.saveCfgPath, cfg, true)
	}
	s.audit(r, "config_changed", fmt.Sprintf("Updated watchdog pairing (%s)", DiffConfigs(oldCfg, cfg)))

	resp := map[string]any{
		"configured":   cfg.Voter.WatchdogURL != "" && cfg.Voter.WatchdogAPIKey != "",
		"has_api_key":  cfg.Voter.WatchdogAPIKey != "",
		"watchdog_url": cfg.Voter.WatchdogURL,
		"config":       s.safeClientConfig(cfg),
	}
	if cfg.Voter.WatchdogURL != "" && cfg.Voter.WatchdogAPIKey != "" {
		st, _, cerr := s.callWatchdogAPI(r.Context(), cfg.Voter.WatchdogURL, cfg.Voter.WatchdogAPIKey, http.MethodGet, "/api/watchdog/status", nil)
		if cerr != nil {
			resp["reachable"] = false
			resp["error"] = cerr.Error()
		} else {
			resp["reachable"] = true
			resp["status"] = st
			if changed, autoFilled := syncWatchdogMetadata(&cfg, cfg.Voter.WatchdogURL, st); changed {
				s.engine.SetConfig(cfg)
				if s.saveCfgPath != "" {
					_ = config.SaveFile(s.saveCfgPath, cfg, true)
				}
				resp["config"] = s.safeClientConfig(cfg)
				if len(autoFilled) > 0 {
					resp["auto_filled"] = autoFilled
				}
			}
			s.applyWatchdogPauseState(st)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func syncWatchdogMetadata(cfg *config.Config, baseURL string, st map[string]any) (bool, []string) {
	if cfg == nil || st == nil {
		return false, nil
	}
	changed := false
	var autoFilled []string

	if inst, _ := st["instance"].(string); strings.TrimSpace(inst) != "" && cfg.Voter.WatchdogNode != strings.TrimSpace(inst) {
		cfg.Voter.WatchdogNode = strings.TrimSpace(inst)
		changed = true
	}
	if pri, _ := st["primary_client"].(string); strings.TrimSpace(pri) != "" && cfg.Voter.WatchdogPrimaryClient != strings.TrimSpace(pri) {
		cfg.Voter.WatchdogPrimaryClient = strings.TrimSpace(pri)
		changed = true
	}
	if bkp, _ := st["backup_client"].(string); strings.TrimSpace(bkp) != "" && cfg.Voter.WatchdogBackupClient != strings.TrimSpace(bkp) {
		cfg.Voter.WatchdogBackupClient = strings.TrimSpace(bkp)
		changed = true
	}

	curHost := strings.TrimSpace(cfg.Voter.Host)
	hostWasDefault := curHost == "" || curHost == "127.0.0.1" || strings.EqualFold(curHost, "localhost")
	if hostWasDefault {
		if u, err := url.Parse(baseURL); err == nil {
			if h := strings.TrimSpace(u.Hostname()); h != "" && h != curHost {
				cfg.Voter.Host = h
				changed = true
				autoFilled = append(autoFilled, "voter.host")
			}
		}
	}
	if rawPort, ok := st["voter_port"].(float64); ok {
		vp := int(rawPort)
		if vp >= 1 && vp <= 65535 && (cfg.Voter.Port <= 0 || hostWasDefault) && cfg.Voter.Port != vp {
			cfg.Voter.Port = vp
			changed = true
			autoFilled = append(autoFilled, "voter.port")
		}
	}
	return changed, autoFilled
}

func (s *Server) handleVoterWatchdogPolicy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		AutoFailback *bool `json:"auto_failback"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid json: %v", err)})
		return
	}
	if req.AutoFailback == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "auto_failback boolean is required"})
		return
	}
	cfg := s.engine.Config()
	baseURL := strings.TrimSpace(cfg.Voter.WatchdogURL)
	apiKey := strings.TrimSpace(cfg.Voter.WatchdogAPIKey)
	if baseURL == "" || apiKey == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "watchdog pairing is not configured (set Watchdog URL and API key first)"})
		return
	}
	actor, _, _ := s.currentActor(r)
	if actor == "" {
		actor = "admin"
	}
	status, code, err := s.callWatchdogAPI(r.Context(), baseURL, apiKey, http.MethodPost, "/api/watchdog/config", map[string]any{
		"auto_failback": *req.AutoFailback,
		"actor":         actor,
	})
	if err != nil {
		httpCode := http.StatusBadGateway
		if code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusBadRequest {
			httpCode = code
		}
		writeJSON(w, httpCode, map[string]string{"error": err.Error()})
		return
	}
	s.audit(r, "voter_watchdog_policy", fmt.Sprintf("Set watchdog auto_failback=%v", *req.AutoFailback))
	writeJSON(w, http.StatusOK, map[string]any{
		"configured":   true,
		"has_api_key":  true,
		"watchdog_url": baseURL,
		"reachable":    true,
		"status":       status,
	})
}

func (s *Server) handleSDRDevices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	res := sdr.DetectLocalRTLSDRs(r.Context(), s.engine.State().Running)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGPSDevices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, gps.DetectDevices())
}

func (s *Server) handleParrotVoices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, audio.DiscoverVoiceCatalog())
}

func (s *Server) handleParrotConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var pcfg config.ParrotConfig
	if err := json.NewDecoder(r.Body).Decode(&pcfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid parrot config JSON: " + err.Error()})
		return
	}
	newCfg, err := s.engine.UpdateParrotConfig(pcfg)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if s.saveCfgPath != "" {
		_ = config.SaveFile(s.saveCfgPath, newCfg, true)
	}
	s.audit(r, "config_changed", fmt.Sprintf("Live-updated DTMF Audio Check (enabled=%t, code=%s, preset=%s, engine=%s, profile=%s)",
		newCfg.Parrot.Enabled, newCfg.Parrot.DTMFCode, newCfg.Parrot.Preset, newCfg.Parrot.VoiceEngine, newCfg.Parrot.VoiceProfile))
	writeJSON(w, http.StatusOK, stateResponse{
		State:      s.engine.State(),
		Config:     s.safeClientConfig(newCfg),
		ConfigPath: s.saveCfgPath,
	})
}

func (s *Server) handleParrotInstallEngine(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Engine string `json:"engine"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON request"})
		return
	}
	res, err := audio.InstallVoiceEngine(r.Context(), req.Engine)
	if err != nil {
		s.audit(r, "tts_install_failed", fmt.Sprintf("Voice engine %q install failed: %v", req.Engine, err))
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":      res.Message,
			"manual_cmd": res.ManualCmd,
			"catalog":    res.Catalog,
		})
		return
	}
	s.audit(r, "tts_installed", fmt.Sprintf("Installed/downloaded voice engine %q: %s", res.Engine, res.Message))
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAudioPromptWAV(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pcfg := s.engine.Config().Parrot
	req := audio.PromptSynthesisRequest{
		Preset:        pcfg.Preset,
		LevelKey:      audio.LevelNormal,
		CustomPhrases: pcfg.CustomPhrasesMap(),
		VoiceEngine:   pcfg.VoiceEngine,
		VoiceProfile:  pcfg.VoiceProfile,
		VoiceSpeed:    pcfg.VoiceSpeed,
	}
	if r.Method == http.MethodPost {
		var body struct {
			Level   string  `json:"level"`
			Preset  string  `json:"preset"`
			Engine  string  `json:"voice_engine"`
			Profile string  `json:"voice_profile"`
			Speed   float64 `json:"voice_speed"`
			Text    string  `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.TrimSpace(body.Level) != "" {
			req.LevelKey = strings.TrimSpace(body.Level)
		}
		if strings.TrimSpace(body.Preset) != "" {
			req.Preset = strings.TrimSpace(body.Preset)
		}
		if strings.TrimSpace(body.Engine) != "" {
			req.VoiceEngine = strings.TrimSpace(body.Engine)
		}
		if body.Profile != "" || strings.TrimSpace(body.Engine) != "" {
			req.VoiceProfile = strings.TrimSpace(body.Profile)
		}
		if body.Speed > 0 {
			req.VoiceSpeed = body.Speed
		}
		if strings.TrimSpace(body.Text) != "" {
			req.Text = strings.TrimSpace(body.Text)
		}
	} else {
		q := r.URL.Query()
		if v := strings.TrimSpace(q.Get("level")); v != "" {
			req.LevelKey = v
		}
		if v := strings.TrimSpace(q.Get("preset")); v != "" {
			req.Preset = v
		}
		if v := strings.TrimSpace(q.Get("engine")); v != "" {
			req.VoiceEngine = v
		}
		if q.Has("profile") {
			req.VoiceProfile = strings.TrimSpace(q.Get("profile"))
		}
		if v := strings.TrimSpace(q.Get("speed")); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
				req.VoiceSpeed = f
			}
		}
		if v := strings.TrimSpace(q.Get("text")); v != "" {
			req.Text = v
		}
	}

	ulaw, _, err := audio.SynthesizePromptMulaw(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	dataSize := uint32(len(ulaw) * 2)
	var buf bytes.Buffer
	buf.Grow(44 + int(dataSize))
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(audio.SampleRateHz))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(audio.SampleRateHz*2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, dataSize)
	for _, b := range ulaw {
		_ = binary.Write(&buf, binary.LittleEndian, dsp.MulawToLinear(b))
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handlePlayPromptOverVoter(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Level   string  `json:"level"`
		Preset  string  `json:"preset"`
		Engine  string  `json:"voice_engine"`
		Profile string  `json:"voice_profile"`
		Speed   float64 `json:"voice_speed"`
		Text    string  `json:"text"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	req := audio.PromptSynthesisRequest{
		LevelKey:     strings.TrimSpace(body.Level),
		Preset:       strings.TrimSpace(body.Preset),
		VoiceEngine:  strings.TrimSpace(body.Engine),
		VoiceProfile: strings.TrimSpace(body.Profile),
		VoiceSpeed:   body.Speed,
		Text:         strings.TrimSpace(body.Text),
	}
	spoken, err := s.engine.PlayTestPromptOverVoter(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.audit(r, "repeater_tx", fmt.Sprintf("Sent test voice prompt %q (%q) over AllStarLink voter", req.LevelKey, spoken))
	writeJSON(w, http.StatusOK, s.engine.State())
}

func (s *Server) notifyAccountOp(r *http.Request, action, actor, targetUser, role string) {
	if s.alerts == nil {
		return
	}
	ip := ClientIP(r)
	cc := ClientCountryHint(r)
	isp := ""
	if s.sec != nil && s.sec.geo != nil {
		info := s.sec.geo.ResolveAsync(ip, cc, s.sec.backfillGeo)
		if info.CountryCode != "" {
			cc = info.CountryCode
		}
		isp = info.ISP
	}
	s.alerts.NotifyAccountChange(action, actor, targetUser, role, ip, cc, isp)
}

func (s *Server) buildDigestReport() notify.DigestReport {
	st := s.engine.State()
	cfg := s.engine.Config()
	host, _ := os.Hostname()
	rep := notify.DigestReport{
		GeneratedAt:     time.Now().UTC(),
		Hostname:        host,
		Version:         st.Version,
		Running:         st.Running,
		SourceName:      st.SourceName,
		FrequencyHz:     cfg.SDR.FrequencyHz,
		StartedAt:       st.StartedAt,
		FramesProcessed: st.Latest.FramesProcessed,
		ADCClipPct:      st.Latest.ADCClipPercent,
		VoterEnabled:    st.Voter.Enabled,
		VoterAuth:       st.Voter.Authenticated,
		VoterMode:       st.Voter.VotingMode,
		VoterRemote:     st.Voter.RemoteAddr,
		VoterUsingAlt:   st.Voter.UsingAltHost,
		VoterFramesSent: st.Voter.AudioFramesSent,
		VoterLastErr:    st.Voter.LastError,
		GPSEnabled:      st.GPS.Enabled,
		GPSState:        st.GPS.State,
		GPSSatellites:   st.GPS.Satellites,
		GPSHDOP:         st.GPS.HDOP,
		GPSPPSActive:    st.GPS.PPSActive,
		GPSPPSJitterUs:  st.GPS.PPSJitterUs,
		GPSAnomalies24h: st.GPS.Anomalies24h,
		GPSLosses24h:    st.GPS.LockLosses24h,
		GPSHoldovers24h: st.GPS.Holdovers24h,
		GPSLastAnomaly:  st.GPS.LastAnomaly,
	}
	if s.sec != nil {
		rep.ActiveBans = len(s.sec.ListBans())
		cutoff := time.Now().UTC().Add(-24 * time.Hour)
		events := s.sec.AuditEvents(maxAuditEntries)
		for _, ev := range events {
			if ev.Timestamp.Before(cutoff) {
				continue
			}
			switch ev.Type {
			case "login_ok":
				rep.Logins24h++
			case "login_fail":
				rep.FailedLogins24h++
			case "ip_blocked", "vuln_probe":
				rep.Blocks24h++
				if len(rep.TopBlockedNotes) < 8 {
					geo := ""
					if ev.CountryCode != "" {
						geo = " [" + ev.CountryCode
						if ev.ISP != "" {
							geo += " " + ev.ISP
						}
						geo += "]"
					}
					rep.TopBlockedNotes = append(rep.TopBlockedNotes, fmt.Sprintf("%s%s — %s (%s)", ev.IP, geo, ev.Type, ev.Details))
				}
			case "user_created", "user_deleted", "password_changed":
				rep.AccountOps24h++
			case "config_changed":
				rep.ConfigDiffs24h++
			}
		}
	}
	return rep
}

func (s *Server) handleAdminEmail(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		full := s.engine.Config()
		em := full.Email
		wh := full.Webhook
		hasPass := em.Password != ""
		hasWhURL := wh.URL != ""
		hasWhTok := wh.AuthToken != ""
		hasWhUser := wh.UserKey != ""
		em.Password = ""
		wh.URL = ""
		wh.AuthToken = ""
		wh.UserKey = ""
		writeJSON(w, http.StatusOK, map[string]any{
			"email":             em,
			"has_password":      hasPass,
			"webhook":           wh,
			"has_webhook_url":   hasWhURL,
			"has_webhook_token": hasWhTok,
			"has_webhook_user":  hasWhUser,
			"status":            s.alerts.Status(),
		})
	case http.MethodPost:
		// Support either unified {"email":..., "webhook":...} or direct EmailConfig JSON.
		raw, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
			return
		}
		var wrapper struct {
			Email   *config.EmailConfig   `json:"email"`
			Webhook *config.WebhookConfig `json:"webhook"`
		}
		oldCfg := s.engine.Config()
		newCfg := oldCfg
		if err := json.Unmarshal(raw, &wrapper); err == nil && (wrapper.Email != nil || wrapper.Webhook != nil) {
			if wrapper.Email != nil {
				em := *wrapper.Email
				if em.Password == "" && oldCfg.Email.Password != "" {
					em.Password = oldCfg.Email.Password
				}
				newCfg.Email = em
			}
			if wrapper.Webhook != nil {
				wh := *wrapper.Webhook
				if wh.URL == "" && oldCfg.Webhook.URL != "" {
					wh.URL = oldCfg.Webhook.URL
				}
				if wh.AuthToken == "" && oldCfg.Webhook.AuthToken != "" {
					wh.AuthToken = oldCfg.Webhook.AuthToken
				}
				if wh.UserKey == "" && oldCfg.Webhook.UserKey != "" {
					wh.UserKey = oldCfg.Webhook.UserKey
				}
				newCfg.Webhook = wh
			}
		} else {
			var em config.EmailConfig
			if err := json.Unmarshal(raw, &em); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
				return
			}
			if em.Password == "" && oldCfg.Email.Password != "" {
				em.Password = oldCfg.Email.Password
			}
			newCfg.Email = em
		}
		if err := newCfg.Validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.engine.SetConfig(newCfg)
		if s.alerts != nil {
			s.alerts.UpdateConfig(newCfg.Email)
			s.alerts.UpdateWebhookConfig(newCfg.Webhook)
		}
		if s.saveCfgPath != "" {
			_ = config.SaveFile(s.saveCfgPath, newCfg, true)
		}
		s.audit(r, "config_changed", fmt.Sprintf("Updated notification settings (%s)", DiffConfigs(oldCfg, newCfg)))
		safeEm := newCfg.Email
		safeWh := newCfg.Webhook
		hasPass := safeEm.Password != ""
		hasWhURL := safeWh.URL != ""
		hasWhTok := safeWh.AuthToken != ""
		hasWhUser := safeWh.UserKey != ""
		safeEm.Password = ""
		safeWh.URL = ""
		safeWh.AuthToken = ""
		safeWh.UserKey = ""
		writeJSON(w, http.StatusOK, map[string]any{
			"email":             safeEm,
			"has_password":      hasPass,
			"webhook":           safeWh,
			"has_webhook_url":   hasWhURL,
			"has_webhook_token": hasWhTok,
			"has_webhook_user":  hasWhUser,
			"status":            s.alerts.Status(),
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAdminWebhookTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	saved := s.engine.Config().Webhook
	var req config.WebhookConfig
	if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
		if req.URL == "" {
			req.URL = saved.URL
		}
		if req.AuthToken == "" {
			req.AuthToken = saved.AuthToken
		}
		if req.UserKey == "" {
			req.UserKey = saved.UserKey
		}
		if req.Platform == "" {
			req.Platform = saved.Platform
		}
		saved = req
	}
	if err := s.alerts.SendTestWebhook(saved); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "status": s.alerts.Status()})
		return
	}
	plat := notify.DetectWebhookPlatform(saved.Platform, saved.URL)
	s.audit(r, "webhook_test", fmt.Sprintf("Sent test %s webhook notification", plat))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "platform": plat, "status": s.alerts.Status()})
}

func (s *Server) handleAdminEmailTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	saved := s.engine.Config().Email
	var req config.EmailConfig
	if err := json.NewDecoder(r.Body).Decode(&req); err == nil && strings.TrimSpace(req.SMTPHost) != "" {
		if req.Password == "" {
			req.Password = saved.Password
		}
		saved = req
	}
	if err := s.alerts.SendTest(saved); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "status": s.alerts.Status()})
		return
	}
	s.audit(r, "email_test", fmt.Sprintf("Sent SMTP test email to %s via %s:%d", saved.To, saved.SMTPHost, saved.SMTPPort))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": s.alerts.Status()})
}

func (s *Server) handleAdminEmailDigest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.alerts.SendDigestNow(s.buildDigestReport()); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "status": s.alerts.Status()})
		return
	}
	s.audit(r, "email_digest", "Sent on-demand health & security digest email")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": s.alerts.Status()})
}

func (s *Server) handleRFCalibrate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	oldCfg := s.engine.Config()
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	baseline, cfg, err := s.engine.CalibrateRFBaseline(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if s.saveCfgPath != "" {
		_ = config.SaveFile(s.saveCfgPath, cfg, true)
	}
	s.audit(r, "gain_changed", fmt.Sprintf("Idle RF Baseline: %.1f dB (WB %.1f dBFS, Ch %.1f dBFS, %d steps; %s)",
		baseline.RecommendedGain, baseline.WidebandDBFS, baseline.ChannelDBFS, len(baseline.Steps), DiffConfigs(oldCfg, cfg)))
	writeJSON(w, http.StatusOK, map[string]any{
		"baseline":    baseline,
		"state":       s.engine.State(),
		"config":      cfg,
		"config_path": s.saveCfgPath,
	})
}

func (s *Server) handleRFCalibrateLive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	oldCfg := s.engine.Config()
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	result, cfg, err := s.engine.CalibrateLiveSignal(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if s.saveCfgPath != "" {
		_ = config.SaveFile(s.saveCfgPath, cfg, true)
	}
	s.audit(r, "gain_changed", fmt.Sprintf("Live Signal Test: RF %.1f dB, Audio %.2fx (Q %.1f dB, RMS %.1f dBFS, PL SNR %.1f dB, %d steps; %s)",
		result.OptimalRFGainDB, result.RecommendedAudioGain, result.MeasuredQuietingDB, result.MeasuredAudioRMSDBFS, result.MeasuredCTCSSSNRDB, len(result.Steps), DiffConfigs(oldCfg, cfg)))
	writeJSON(w, http.StatusOK, map[string]any{
		"live_calibration": result,
		"state":            s.engine.State(),
		"config":           cfg,
		"config_path":      s.saveCfgPath,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
