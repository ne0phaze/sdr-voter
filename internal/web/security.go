package web

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

const (
	sessionCookieName     = "sdr_voter_session"
	sessionTTL            = 24 * time.Hour
	pbkdf2Iterations      = 100000
	maxAuditEntries       = 600
	defaultAuditMaxSizeKB = 2048 // 2 MB default disk cap so SBC/SD cards never fill up (0 = unlimited)
)

// UserAccount represents a persisted Web UI account (passwords stored as PBKDF2-HMAC-SHA256).
type UserAccount struct {
	Username    string    `json:"username"`
	Role        string    `json:"role"` // "admin" or "operator"
	SaltHex     string    `json:"salt_hex"`
	HashHex     string    `json:"hash_hex"`
	CreatedAt   time.Time `json:"created_at"`
	LastLoginAt time.Time `json:"last_login_at,omitempty"`
	CreatedBy   string    `json:"created_by,omitempty"`
}

// PublicUser omits password hashes/salts for safe display in the Admin UI.
type PublicUser struct {
	Username    string    `json:"username"`
	Role        string    `json:"role"`
	CreatedAt   time.Time `json:"created_at"`
	LastLoginAt time.Time `json:"last_login_at,omitempty"`
	CreatedBy   string    `json:"created_by,omitempty"`
}

// UserInvite represents a persisted single-use, time-expiring account invite.
// Only the SHA-256 hash of the invite token is persisted to disk.
type UserInvite struct {
	ID           string    `json:"id"`
	TokenHash    string    `json:"token_hash"`
	Role         string    `json:"role"`
	UsernameHint string    `json:"username_hint,omitempty"`
	CreatedBy    string    `json:"created_by,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// PublicInvite omits the secret token hash for safe display in the Admin UI and redemption handshake.
type PublicInvite struct {
	ID           string    `json:"id"`
	Role         string    `json:"role"`
	UsernameHint string    `json:"username_hint,omitempty"`
	CreatedBy    string    `json:"created_by,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// Session represents an active authenticated browser session.
type Session struct {
	Token     string
	Username  string
	Role      string
	IP        string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// AuditEvent records visits, logins, blocks, user management, and config changes.
type AuditEvent struct {
	Timestamp   time.Time `json:"timestamp"`
	Type        string    `json:"type"` // visit, login_ok, login_fail, logout, ip_blocked, ip_unblocked, vuln_probe, config_changed, gain_changed, receiver_started, receiver_stopped, user_created, user_deleted, password_changed, defaults_reset, repeater_tx
	IP          string    `json:"ip"`
	CountryCode string    `json:"country_code,omitempty"`
	Country     string    `json:"country,omitempty"`
	ISP         string    `json:"isp,omitempty"`
	User        string    `json:"user,omitempty"`
	Method      string    `json:"method,omitempty"`
	Path        string    `json:"path,omitempty"`
	UserAgent   string    `json:"user_agent,omitempty"`
	Details     string    `json:"details,omitempty"`
}

// IPBan tracks an automatically or manually blocked IP address.
type IPBan struct {
	IP          string    `json:"ip"`
	CountryCode string    `json:"country_code,omitempty"`
	Country     string    `json:"country,omitempty"`
	ISP         string    `json:"isp,omitempty"`
	Reason      string    `json:"reason"`
	BlockedAt   time.Time `json:"blocked_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	OffenseNum  int       `json:"offense_num"`
	LastPath    string    `json:"last_path,omitempty"`
}

type ipActivity struct {
	loginFails    []time.Time
	loginAttempts []time.Time
	notFoundPaths map[string]time.Time
	apiHits       []time.Time
	offenseCount  int
	lastVisitLog  time.Time
}

// SecurityManager handles multi-user auth, session cookies, vuln-scanner/brute-force
// auto-blocking, and persistent JSONL audit logging.
type SecurityManager struct {
	mu             sync.RWMutex
	auditFileMu    sync.Mutex
	dataDir        string
	usersPath      string
	invitesPath    string
	auditPath      string
	settingsPath   string
	setupToken     string // One-time token allowing remote first-admin creation if not on LAN/Tailscale
	users          map[string]*UserAccount
	invites        map[string]*UserInvite
	sessions       map[string]*Session
	bans           map[string]*IPBan
	activity       map[string]*ipActivity
	auditRing      []AuditEvent
	auditMaxSizeKB int
	requireAuth    bool
	geo            *GeoIPLookup
	onAuditAlert   func(AuditEvent)
}

// SetAuditAlertCallback registers a listener invoked asynchronously when security block events are logged.
func (sm *SecurityManager) SetAuditAlertCallback(fn func(AuditEvent)) {
	sm.mu.Lock()
	sm.onAuditAlert = fn
	sm.mu.Unlock()
}

// AuditStats summarizes on-disk audit log size and configured cap.
type AuditStats struct {
	SizeBytes int64 `json:"size_bytes"`
	MaxSizeKB int   `json:"max_size_kb"`
	Entries   int   `json:"entries"`
}

type securitySettings struct {
	AuditMaxSizeKB *int `json:"audit_max_size_kb,omitempty"`
}

// NewSecurityManager initializes persistent users, audit log, and active intrusion protection.
func NewSecurityManager(dataDir string) (*SecurityManager, error) {
	sm := &SecurityManager{
		dataDir:        dataDir,
		users:          make(map[string]*UserAccount),
		invites:        make(map[string]*UserInvite),
		sessions:       make(map[string]*Session),
		bans:           make(map[string]*IPBan),
		activity:       make(map[string]*ipActivity),
		auditRing:      make([]AuditEvent, 0, maxAuditEntries),
		auditMaxSizeKB: defaultAuditMaxSizeKB,
		requireAuth:    true,
		setupToken:     randomHex(12),
		geo:            NewGeoIPLookup(),
	}
	if dataDir != "" {
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			return nil, fmt.Errorf("create security data dir: %w", err)
		}
		sm.usersPath = filepath.Join(dataDir, "users.json")
		sm.invitesPath = filepath.Join(dataDir, "invites.json")
		sm.auditPath = filepath.Join(dataDir, "audit.jsonl")
		sm.settingsPath = filepath.Join(dataDir, "security_settings.json")
		_ = sm.loadSettings()
		_ = sm.loadUsers()
		_ = sm.loadInvites()
		_ = sm.loadAuditTail()
	}
	return sm, nil
}

// SetupToken returns the one-time first-run setup token (only relevant when 0 users exist).
func (sm *SecurityManager) SetupToken() string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.setupToken
}

func (sm *SecurityManager) HasUsers() bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return len(sm.users) > 0
}

func (sm *SecurityManager) loadUsers() error {
	if sm.usersPath == "" {
		return nil
	}
	raw, err := os.ReadFile(sm.usersPath)
	if err != nil {
		return err
	}
	var list []*UserAccount
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	for _, u := range list {
		if u.Username != "" {
			sm.users[strings.ToLower(u.Username)] = u
		}
	}
	return nil
}

func (sm *SecurityManager) saveUsersLocked() error {
	if sm.usersPath == "" {
		return nil
	}
	list := make([]*UserAccount, 0, len(sm.users))
	for _, u := range sm.users {
		list = append(list, u)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Username < list[j].Username })
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := sm.usersPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, sm.usersPath); err != nil {
		_ = os.Remove(tmp)
		return os.WriteFile(sm.usersPath, data, 0o600)
	}
	return nil
}

func (sm *SecurityManager) loadAuditTail() error {
	if sm.auditPath == "" {
		return nil
	}
	f, err := os.Open(sm.auditPath)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var all []AuditEvent
	for sc.Scan() {
		var ev AuditEvent
		if json.Unmarshal(sc.Bytes(), &ev) == nil {
			all = append(all, ev)
		}
	}
	if len(all) > maxAuditEntries {
		all = all[len(all)-maxAuditEntries:]
	}
	sm.auditRing = append(sm.auditRing[:0], all...)
	return nil
}

// backfillGeo retroactively enriches in-memory audit events and active bans when an async GeoIP lookup finishes.
func (sm *SecurityManager) backfillGeo(ip string, info GeoInfo) {
	if ip == "" || (info.CountryCode == "" && info.Country == "" && info.ISP == "") {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for i := range sm.auditRing {
		if sm.auditRing[i].IP == ip {
			if sm.auditRing[i].CountryCode == "" && info.CountryCode != "" {
				sm.auditRing[i].CountryCode = info.CountryCode
			}
			if sm.auditRing[i].Country == "" && info.Country != "" {
				sm.auditRing[i].Country = info.Country
			}
			if sm.auditRing[i].ISP == "" && info.ISP != "" {
				sm.auditRing[i].ISP = info.ISP
			}
		}
	}
	if ban, ok := sm.bans[ip]; ok {
		if ban.CountryCode == "" && info.CountryCode != "" {
			ban.CountryCode = info.CountryCode
		}
		if ban.Country == "" && info.Country != "" {
			ban.Country = info.Country
		}
		if ban.ISP == "" && info.ISP != "" {
			ban.ISP = info.ISP
		}
	}
}

// LogAudit appends a structured event to the in-memory ring and persistent audit.jsonl file.
func (sm *SecurityManager) LogAudit(ev AuditEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	if len(ev.UserAgent) > 140 {
		ev.UserAgent = ev.UserAgent[:140]
	}
	if sm.geo != nil && ev.IP != "" && (ev.CountryCode == "" || ev.ISP == "") {
		info := sm.geo.ResolveAsync(ev.IP, ev.CountryCode, sm.backfillGeo)
		if ev.CountryCode == "" {
			ev.CountryCode = info.CountryCode
		}
		if ev.Country == "" {
			ev.Country = info.Country
		}
		if ev.ISP == "" {
			ev.ISP = info.ISP
		}
	}
	sm.mu.Lock()
	if len(sm.auditRing) >= maxAuditEntries {
		copy(sm.auditRing, sm.auditRing[1:])
		sm.auditRing[len(sm.auditRing)-1] = ev
	} else {
		sm.auditRing = append(sm.auditRing, ev)
	}
	auditPath := sm.auditPath
	maxBytes := int64(sm.auditMaxSizeKB) * 1024
	alertCB := sm.onAuditAlert
	sm.mu.Unlock()

	if auditPath != "" {
		if line, err := json.Marshal(ev); err == nil {
			sm.auditFileMu.Lock()
			if f, err := os.OpenFile(auditPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				_, _ = f.Write(append(line, '\n'))
				_ = f.Close()
				sm.trimAuditFileLocked(auditPath, maxBytes)
			}
			sm.auditFileMu.Unlock()
		}
	}
	if alertCB != nil && (ev.Type == "ip_blocked" || ev.Type == "vuln_probe") {
		alertCB(ev)
	}
}

func (sm *SecurityManager) loadSettings() error {
	if sm.settingsPath == "" {
		return nil
	}
	raw, err := os.ReadFile(sm.settingsPath)
	if err != nil {
		return err
	}
	var st securitySettings
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	if st.AuditMaxSizeKB != nil && *st.AuditMaxSizeKB >= 0 {
		sm.auditMaxSizeKB = *st.AuditMaxSizeKB
	}
	return nil
}

func (sm *SecurityManager) saveSettingsLocked() error {
	if sm.settingsPath == "" {
		return nil
	}
	v := sm.auditMaxSizeKB
	data, err := json.MarshalIndent(securitySettings{AuditMaxSizeKB: &v}, "", "  ")
	if err != nil {
		return err
	}
	tmp := sm.settingsPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, sm.settingsPath); err != nil {
		_ = os.Remove(tmp)
		return os.WriteFile(sm.settingsPath, data, 0o600)
	}
	return nil
}

// AuditStats returns current audit.jsonl size on disk, configured max cap (KB, 0 = unlimited), and in-memory count.
func (sm *SecurityManager) AuditStats() AuditStats {
	sm.mu.RLock()
	auditPath := sm.auditPath
	maxKB := sm.auditMaxSizeKB
	entries := len(sm.auditRing)
	sm.mu.RUnlock()

	var sz int64
	if auditPath != "" {
		sm.auditFileMu.Lock()
		if fi, err := os.Stat(auditPath); err == nil {
			sz = fi.Size()
		}
		sm.auditFileMu.Unlock()
	}
	return AuditStats{
		SizeBytes: sz,
		MaxSizeKB: maxKB,
		Entries:   entries,
	}
}

// SetAuditMaxSizeKB updates and persists the audit log size cap (any positive KB, or 0 for unlimited)
// and immediately trims audit.jsonl if a cap is active.
func (sm *SecurityManager) SetAuditMaxSizeKB(kb int) (int, error) {
	if kb < 0 {
		return 0, errors.New("audit max size must be 0 (unlimited) or a positive number of KB")
	}
	const maxSafeKB = (1<<62 - 1) / 1024
	if int64(kb) > maxSafeKB {
		return 0, errors.New("audit max size is too large")
	}
	sm.mu.Lock()
	sm.auditMaxSizeKB = kb
	auditPath := sm.auditPath
	err := sm.saveSettingsLocked()
	sm.mu.Unlock()
	if err != nil {
		return 0, fmt.Errorf("save security settings: %w", err)
	}
	if auditPath != "" && kb > 0 {
		sm.auditFileMu.Lock()
		sm.trimAuditFileLocked(auditPath, int64(kb)*1024)
		sm.auditFileMu.Unlock()
	}
	return kb, nil
}

// ClearAuditLog deletes all previous audit records in memory and on disk, then writes a single
// final "audit_cleared" entry recording who cleared the logs, from what IP, and when.
func (sm *SecurityManager) ClearAuditLog(actor, ip string) error {
	if strings.TrimSpace(actor) == "" {
		actor = "admin"
	}
	ev := AuditEvent{
		Timestamp: time.Now().UTC(),
		Type:      "audit_cleared",
		IP:        ip,
		User:      actor,
		Details:   fmt.Sprintf("Logs cleared by %s from %s", actor, ip),
	}
	if sm.geo != nil && ip != "" {
		info := sm.geo.ResolveAsync(ip, "", sm.backfillGeo)
		if info.CountryCode != "" {
			ev.CountryCode = info.CountryCode
		}
		if info.Country != "" {
			ev.Country = info.Country
		}
		if info.ISP != "" {
			ev.ISP = info.ISP
		}
	}

	sm.mu.Lock()
	sm.auditRing = append(sm.auditRing[:0], ev)
	auditPath := sm.auditPath
	sm.mu.Unlock()

	if auditPath != "" {
		line, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		line = append(line, '\n')
		sm.auditFileMu.Lock()
		defer sm.auditFileMu.Unlock()
		tmp := auditPath + ".tmp"
		if err := os.WriteFile(tmp, line, 0o600); err != nil {
			return fmt.Errorf("write cleared audit log: %w", err)
		}
		if err := os.Rename(tmp, auditPath); err != nil {
			_ = os.Remove(tmp)
			if err := os.WriteFile(auditPath, line, 0o600); err != nil {
				return fmt.Errorf("rewrite cleared audit log: %w", err)
			}
		}
	}
	return nil
}

// trimAuditFileLocked keeps audit.jsonl within maxBytes by retaining the newest ~80% of complete lines.
func (sm *SecurityManager) trimAuditFileLocked(path string, maxBytes int64) {
	if path == "" || maxBytes <= 0 {
		return
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() <= maxBytes {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil || int64(len(raw)) <= maxBytes {
		return
	}
	keepTarget := (maxBytes * 4) / 5
	if keepTarget < 512 {
		keepTarget = maxBytes
	}
	start := int64(len(raw)) - keepTarget
	if start < 0 {
		start = 0
	}
	trimmed := raw[start:]
	if idx := bytes.IndexByte(trimmed, '\n'); idx >= 0 && idx+1 < len(trimmed) {
		trimmed = trimmed[idx+1:]
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, trimmed, 0o600); err == nil {
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			_ = os.WriteFile(path, trimmed, 0o600)
		}
	}
}

// AuditEvents returns recent audit events newest-first, overlaying cached GeoIP/ISP labels
// and queueing background enrichment for any uncached public IPs loaded from history.
func (sm *SecurityManager) AuditEvents(limit int) []AuditEvent {
	sm.mu.RLock()
	if limit <= 0 || limit > len(sm.auditRing) {
		limit = len(sm.auditRing)
	}
	out := make([]AuditEvent, 0, limit)
	for i := len(sm.auditRing) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, sm.auditRing[i])
	}
	sm.mu.RUnlock()

	if sm.geo != nil {
		for i := range out {
			if out[i].IP != "" && (out[i].CountryCode == "" || out[i].ISP == "") {
				info := sm.geo.ResolveAsync(out[i].IP, out[i].CountryCode, sm.backfillGeo)
				if out[i].CountryCode == "" {
					out[i].CountryCode = info.CountryCode
				}
				if out[i].Country == "" {
					out[i].Country = info.Country
				}
				if out[i].ISP == "" {
					out[i].ISP = info.ISP
				}
			}
		}
	}
	return out
}

// CreateUser adds a new user account with salted PBKDF2-HMAC-SHA256 password hashing.
func (sm *SecurityManager) CreateUser(username, password, role, createdBy string) (PublicUser, error) {
	username = strings.TrimSpace(username)
	if len(username) < 3 || len(username) > 32 || strings.ContainsAny(username, " \t\r\n/\\:") {
		return PublicUser{}, errors.New("username must be 3–32 characters with no spaces")
	}
	if len(password) < 8 {
		return PublicUser{}, errors.New("password must be at least 8 characters")
	}
	role = strings.ToLower(strings.TrimSpace(role))
	if role != "admin" && role != "operator" {
		role = "operator"
	}

	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return PublicUser{}, err
	}
	hash := pbkdf2SHA256([]byte(password), salt, pbkdf2Iterations, 32)

	sm.mu.Lock()
	defer sm.mu.Unlock()
	key := strings.ToLower(username)
	if _, exists := sm.users[key]; exists {
		return PublicUser{}, fmt.Errorf("user %q already exists", username)
	}
	acc := &UserAccount{
		Username:  username,
		Role:      role,
		SaltHex:   hex.EncodeToString(salt),
		HashHex:   hex.EncodeToString(hash),
		CreatedAt: time.Now().UTC(),
		CreatedBy: createdBy,
	}
	sm.users[key] = acc
	if err := sm.saveUsersLocked(); err != nil {
		delete(sm.users, key)
		return PublicUser{}, fmt.Errorf("save users: %w", err)
	}
	return toPublicUser(acc), nil
}

func toPublicInvite(inv *UserInvite) PublicInvite {
	return PublicInvite{
		ID:           inv.ID,
		Role:         inv.Role,
		UsernameHint: inv.UsernameHint,
		CreatedBy:    inv.CreatedBy,
		CreatedAt:    inv.CreatedAt,
		ExpiresAt:    inv.ExpiresAt,
	}
}

func hashInviteToken(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}

func (sm *SecurityManager) loadInvites() error {
	if sm.invitesPath == "" {
		return nil
	}
	raw, err := os.ReadFile(sm.invitesPath)
	if err != nil {
		return err
	}
	var list []*UserInvite
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	now := time.Now().UTC()
	sm.mu.Lock()
	for _, inv := range list {
		if inv != nil && inv.ID != "" && inv.TokenHash != "" && now.Before(inv.ExpiresAt) {
			sm.invites[inv.ID] = inv
		}
	}
	sm.mu.Unlock()
	return nil
}

func (sm *SecurityManager) saveInvitesLocked() error {
	if sm.invitesPath == "" {
		return nil
	}
	list := make([]*UserInvite, 0, len(sm.invites))
	for _, inv := range sm.invites {
		list = append(list, inv)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.After(list[j].CreatedAt) })
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := sm.invitesPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, sm.invitesPath)
}

func (sm *SecurityManager) pruneExpiredInvitesLocked(now time.Time) bool {
	pruned := false
	for id, inv := range sm.invites {
		if !now.Before(inv.ExpiresAt) {
			delete(sm.invites, id)
			pruned = true
		}
	}
	return pruned
}

// CreateInvite creates a single-use, time-expiring invite link token (stored hashed on disk).
// The plaintext token is returned once to the creating admin and cannot be recovered later.
func (sm *SecurityManager) CreateInvite(role, usernameHint, createdBy string, ttl time.Duration) (PublicInvite, string, error) {
	const (
		minInviteTTL = 5 * time.Minute
		maxInviteTTL = 7 * 24 * time.Hour
	)
	if ttl < minInviteTTL || ttl > maxInviteTTL {
		return PublicInvite{}, "", errors.New("invite expiration must be between 5 minutes and 7 days")
	}
	role = strings.ToLower(strings.TrimSpace(role))
	if role != "admin" && role != "operator" {
		role = "operator"
	}
	usernameHint = strings.TrimSpace(usernameHint)
	if usernameHint != "" {
		if len(usernameHint) < 3 || len(usernameHint) > 32 || strings.ContainsAny(usernameHint, " \t\r\n/\\:") {
			return PublicInvite{}, "", errors.New("suggested username must be 3–32 characters with no spaces")
		}
	}

	rawBytes := make([]byte, 32)
	if _, err := rand.Read(rawBytes); err != nil {
		return PublicInvite{}, "", err
	}
	rawToken := base64.RawURLEncoding.EncodeToString(rawBytes)
	tokHash := hashInviteToken(rawToken)
	now := time.Now().UTC()

	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.pruneExpiredInvitesLocked(now)
	if len(sm.invites) >= 50 {
		return PublicInvite{}, "", errors.New("too many pending invites (max 50); revoke unused invites first")
	}
	inv := &UserInvite{
		ID:           randomHex(6),
		TokenHash:    tokHash,
		Role:         role,
		UsernameHint: usernameHint,
		CreatedBy:    createdBy,
		CreatedAt:    now,
		ExpiresAt:    now.Add(ttl),
	}
	sm.invites[inv.ID] = inv
	if err := sm.saveInvitesLocked(); err != nil {
		delete(sm.invites, inv.ID)
		return PublicInvite{}, "", fmt.Errorf("save invites: %w", err)
	}
	return toPublicInvite(inv), rawToken, nil
}

// ListInvites returns active (unexpired) pending invites without secret tokens.
func (sm *SecurityManager) ListInvites() []PublicInvite {
	now := time.Now().UTC()
	sm.mu.Lock()
	if sm.pruneExpiredInvitesLocked(now) {
		_ = sm.saveInvitesLocked()
	}
	out := make([]PublicInvite, 0, len(sm.invites))
	for _, inv := range sm.invites {
		out = append(out, toPublicInvite(inv))
	}
	sm.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// RevokeInvite permanently invalidates a pending invite by ID.
func (sm *SecurityManager) RevokeInvite(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("invite id is required")
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if _, ok := sm.invites[id]; !ok {
		return errors.New("invite not found or already expired")
	}
	delete(sm.invites, id)
	return sm.saveInvitesLocked()
}

func (sm *SecurityManager) findInviteByTokenLocked(token string, now time.Time) *UserInvite {
	token = strings.TrimSpace(token)
	if len(token) < 16 {
		return nil
	}
	wantHash := []byte(hashInviteToken(token))
	var matched *UserInvite
	for _, inv := range sm.invites {
		if !now.Before(inv.ExpiresAt) {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(inv.TokenHash), wantHash) == 1 {
			matched = inv
		}
	}
	return matched
}

// ValidateInvite checks whether a plaintext invite token is active and unexpired.
func (sm *SecurityManager) ValidateInvite(token string) (PublicInvite, error) {
	now := time.Now().UTC()
	sm.mu.RLock()
	inv := sm.findInviteByTokenLocked(token, now)
	sm.mu.RUnlock()
	if inv == nil {
		return PublicInvite{}, errors.New("invite link is invalid or has expired")
	}
	return toPublicInvite(inv), nil
}

// RedeemInvite atomically validates & consumes a single-use invite token and creates the new account.
func (sm *SecurityManager) RedeemInvite(token, username, password string) (PublicUser, PublicInvite, error) {
	username = strings.TrimSpace(username)
	if len(username) < 3 || len(username) > 32 || strings.ContainsAny(username, " \t\r\n/\\:") {
		return PublicUser{}, PublicInvite{}, errors.New("username must be 3–32 characters with no spaces")
	}
	if len(password) < 8 {
		return PublicUser{}, PublicInvite{}, errors.New("password must be at least 8 characters")
	}

	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return PublicUser{}, PublicInvite{}, err
	}
	hash := pbkdf2SHA256([]byte(password), salt, pbkdf2Iterations, 32)
	now := time.Now().UTC()

	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.pruneExpiredInvitesLocked(now)
	inv := sm.findInviteByTokenLocked(token, now)
	if inv == nil {
		return PublicUser{}, PublicInvite{}, errors.New("invite link is invalid or has expired")
	}
	key := strings.ToLower(username)
	if _, exists := sm.users[key]; exists {
		return PublicUser{}, PublicInvite{}, fmt.Errorf("username %q is already taken — choose another", username)
	}
	createdBy := "invite"
	if inv.CreatedBy != "" {
		createdBy = "invite:" + inv.CreatedBy
	}
	acc := &UserAccount{
		Username:  username,
		Role:      inv.Role,
		SaltHex:   hex.EncodeToString(salt),
		HashHex:   hex.EncodeToString(hash),
		CreatedAt: now,
		CreatedBy: createdBy,
	}
	sm.users[key] = acc
	if err := sm.saveUsersLocked(); err != nil {
		delete(sm.users, key)
		return PublicUser{}, PublicInvite{}, fmt.Errorf("save users: %w", err)
	}
	pubInv := toPublicInvite(inv)
	delete(sm.invites, inv.ID)
	_ = sm.saveInvitesLocked()
	return toPublicUser(acc), pubInv, nil
}

// UpdatePassword changes a user's password and revokes their existing sessions.
func (sm *SecurityManager) UpdatePassword(username, newPassword string) error {
	if len(newPassword) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	hash := pbkdf2SHA256([]byte(newPassword), salt, pbkdf2Iterations, 32)

	sm.mu.Lock()
	defer sm.mu.Unlock()
	key := strings.ToLower(strings.TrimSpace(username))
	acc, ok := sm.users[key]
	if !ok {
		return fmt.Errorf("user %q not found", username)
	}
	acc.SaltHex = hex.EncodeToString(salt)
	acc.HashHex = hex.EncodeToString(hash)
	for tok, sess := range sm.sessions {
		if strings.EqualFold(sess.Username, acc.Username) {
			delete(sm.sessions, tok)
		}
	}
	return sm.saveUsersLocked()
}

// DeleteUser deletes an account (refuses to delete the last remaining admin).
func (sm *SecurityManager) DeleteUser(username string) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	key := strings.ToLower(strings.TrimSpace(username))
	acc, ok := sm.users[key]
	if !ok {
		return fmt.Errorf("user %q not found", username)
	}
	if acc.Role == "admin" {
		admins := 0
		for _, u := range sm.users {
			if u.Role == "admin" {
				admins++
			}
		}
		if admins <= 1 {
			return errors.New("cannot delete the last remaining admin account")
		}
	}
	delete(sm.users, key)
	for tok, sess := range sm.sessions {
		if strings.EqualFold(sess.Username, acc.Username) {
			delete(sm.sessions, tok)
		}
	}
	return sm.saveUsersLocked()
}

func (sm *SecurityManager) ListUsers() []PublicUser {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	out := make([]PublicUser, 0, len(sm.users))
	for _, u := range sm.users {
		out = append(out, toPublicUser(u))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out
}

func toPublicUser(u *UserAccount) PublicUser {
	return PublicUser{
		Username:    u.Username,
		Role:        u.Role,
		CreatedAt:   u.CreatedAt,
		LastLoginAt: u.LastLoginAt,
		CreatedBy:   u.CreatedBy,
	}
}

// Authenticate verifies username/password, enforces login rate-limiting and brute-force auto-blocking,
// and returns a fresh Session on success.
func (sm *SecurityManager) Authenticate(ip, ua, username, password string) (*Session, error) {
	now := time.Now().UTC()

	// Check login rate abuse (automated burst: >= 3 attempts in 2 seconds) BEFORE hashing.
	sm.mu.Lock()
	act := sm.getActivityLocked(ip)
	act.loginAttempts = pruneTimes(act.loginAttempts, now.Add(-2*time.Second))
	act.loginAttempts = append(act.loginAttempts, now)
	if len(act.loginAttempts) >= 3 {
		ban := sm.blockIPLocked(ip, "Automated login rate limit exceeded (>=3 attempts in 2s)", "/api/auth/login", now)
		sm.mu.Unlock()
		sm.LogAudit(AuditEvent{
			Timestamp: now, Type: "ip_blocked", IP: ip, User: username,
			Method: "POST", Path: "/api/auth/login", UserAgent: ua,
			Details: ban.Reason,
		})
		return nil, errors.New("too many rapid login attempts — IP temporarily blocked")
	}

	acc, exists := sm.users[strings.ToLower(strings.TrimSpace(username))]
	var saltHex, hashHex, realName, role string
	if exists {
		saltHex = acc.SaltHex
		hashHex = acc.HashHex
		realName = acc.Username
		role = acc.Role
	}
	sm.mu.Unlock()

	valid := false
	if exists {
		salt, err1 := hex.DecodeString(saltHex)
		want, err2 := hex.DecodeString(hashHex)
		if err1 == nil && err2 == nil {
			got := pbkdf2SHA256([]byte(password), salt, pbkdf2Iterations, 32)
			valid = subtle.ConstantTimeCompare(got, want) == 1
		}
	} else {
		// Burn constant PBKDF2 time even for unknown usernames to thwart timing enumeration.
		_ = pbkdf2SHA256([]byte(password), []byte("0123456789abcdef"), pbkdf2Iterations, 32)
	}

	if !valid {
		sm.mu.Lock()
		act := sm.getActivityLocked(ip)
		act.loginFails = pruneTimes(act.loginFails, now.Add(-2*time.Minute))
		act.loginFails = append(act.loginFails, now)
		failCount := len(act.loginFails)
		var ban *IPBan
		if failCount >= 5 {
			ban = sm.blockIPLocked(ip, fmt.Sprintf("Brute-force login failures (%d failed attempts in 2m)", failCount), "/api/auth/login", now)
		}
		sm.mu.Unlock()

		sm.LogAudit(AuditEvent{
			Timestamp: now, Type: "login_fail", IP: ip, User: username,
			Method: "POST", Path: "/api/auth/login", UserAgent: ua,
			Details: fmt.Sprintf("Invalid credentials (failures in 2m: %d)", failCount),
		})
		if ban != nil {
			sm.LogAudit(AuditEvent{
				Timestamp: now, Type: "ip_blocked", IP: ip, User: username,
				Method: "POST", Path: "/api/auth/login", UserAgent: ua,
				Details: ban.Reason,
			})
			return nil, errors.New("too many failed logins — IP temporarily blocked")
		}
		return nil, errors.New("invalid username or password")
	}

	token := randomBase64URL(32)
	sess := &Session{
		Token:     token,
		Username:  realName,
		Role:      role,
		IP:        ip,
		CreatedAt: now,
		ExpiresAt: now.Add(sessionTTL),
	}

	sm.mu.Lock()
	sm.sessions[token] = sess
	if a, ok := sm.users[strings.ToLower(realName)]; ok {
		a.LastLoginAt = now
		_ = sm.saveUsersLocked()
	}
	// Clear fail counter on valid login
	if act, ok := sm.activity[ip]; ok {
		act.loginFails = nil
	}
	sm.mu.Unlock()

	sm.LogAudit(AuditEvent{
		Timestamp: now, Type: "login_ok", IP: ip, User: realName,
		Method: "POST", Path: "/api/auth/login", UserAgent: ua,
		Details: fmt.Sprintf("Signed in (%s)", role),
	})
	return sess, nil
}

func (sm *SecurityManager) SessionFromRequest(r *http.Request) *Session {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return nil
	}
	now := time.Now().UTC()
	sm.mu.RLock()
	sess, ok := sm.sessions[c.Value]
	sm.mu.RUnlock()
	if !ok || now.After(sess.ExpiresAt) {
		if ok {
			sm.mu.Lock()
			delete(sm.sessions, c.Value)
			sm.mu.Unlock()
		}
		return nil
	}
	return sess
}

func (sm *SecurityManager) RevokeSession(token string) {
	if token == "" {
		return
	}
	sm.mu.Lock()
	delete(sm.sessions, token)
	sm.mu.Unlock()
}

// CheckRequest inspects incoming requests for banned IPs, common vulnerability scanner probes,
// malicious User-Agents, SQLi/XSS/traversal payloads, and abnormal request-rate bursts.
func (sm *SecurityManager) CheckRequest(r *http.Request) (blocked bool, reason string) {
	ip := ClientIP(r)
	now := time.Now().UTC()

	// 1. Check active ban list
	sm.mu.Lock()
	if ban, ok := sm.bans[ip]; ok {
		if now.Before(ban.ExpiresAt) {
			sm.mu.Unlock()
			return true, ban.Reason
		}
		delete(sm.bans, ip)
	}
	sm.mu.Unlock()

	// 2. Common vulnerability scanner User-Agent & path/payload signatures
	ua := r.UserAgent()
	pathAndQuery := r.URL.Path
	if r.URL.RawQuery != "" {
		pathAndQuery += "?" + r.URL.RawQuery
	}
	if probeReason := detectVulnProbe(pathAndQuery, ua); probeReason != "" {
		sm.mu.Lock()
		ban := sm.blockIPLocked(ip, probeReason, r.URL.Path, now)
		sm.mu.Unlock()
		sm.LogAudit(AuditEvent{
			Timestamp: now, Type: "vuln_probe", IP: ip, CountryCode: ClientCountryHint(r),
			Method: r.Method, Path: pathAndQuery, UserAgent: ua,
			Details: fmt.Sprintf("Auto-blocked (%s): %s", time.Until(ban.ExpiresAt).Round(time.Second), probeReason),
		})
		return true, probeReason
	}

	// 3. Excessive non-SSE request rate (> 60 requests in 10 seconds -> likely automated scanner/fuzzer)
	if !strings.HasSuffix(r.URL.Path, "/events") && r.URL.Path != "/api/audio.pcm" {
		sm.mu.Lock()
		act := sm.getActivityLocked(ip)
		act.apiHits = pruneTimes(act.apiHits, now.Add(-10*time.Second))
		act.apiHits = append(act.apiHits, now)
		if len(act.apiHits) > 60 {
			ban := sm.blockIPLocked(ip, "Automated request rate limit exceeded (>60 reqs in 10s)", r.URL.Path, now)
			sm.mu.Unlock()
			sm.LogAudit(AuditEvent{
				Timestamp: now, Type: "ip_blocked", IP: ip, CountryCode: ClientCountryHint(r),
				Method: r.Method, Path: r.URL.Path, UserAgent: ua,
				Details: ban.Reason,
			})
			return true, ban.Reason
		}
		sm.mu.Unlock()
	}

	return false, ""
}

// RecordNotFound tracks 404 probes per IP and auto-blocks directory/path scanners (>= 8 distinct 404s in 60s).
func (sm *SecurityManager) RecordNotFound(r *http.Request) {
	ip := ClientIP(r)
	now := time.Now().UTC()
	sm.mu.Lock()
	act := sm.getActivityLocked(ip)
	if act.notFoundPaths == nil {
		act.notFoundPaths = make(map[string]time.Time)
	}
	cutoff := now.Add(-60 * time.Second)
	for p, ts := range act.notFoundPaths {
		if ts.Before(cutoff) {
			delete(act.notFoundPaths, p)
		}
	}
	act.notFoundPaths[r.URL.Path] = now
	distinct := len(act.notFoundPaths)
	var ban *IPBan
	if distinct >= 8 {
		ban = sm.blockIPLocked(ip, fmt.Sprintf("Directory/path scanning detected (%d distinct 404s in 60s)", distinct), r.URL.Path, now)
		act.notFoundPaths = nil
	}
	sm.mu.Unlock()

	if ban != nil {
		sm.LogAudit(AuditEvent{
			Timestamp: now, Type: "ip_blocked", IP: ip, CountryCode: ClientCountryHint(r),
			Method: r.Method, Path: r.URL.Path, UserAgent: r.UserAgent(),
			Details: ban.Reason,
		})
	}
}

// RecordPageVisit logs visitor hits (throttled per IP to once every 5 minutes to keep audit log clean).
func (sm *SecurityManager) RecordPageVisit(r *http.Request, user string) {
	ip := ClientIP(r)
	now := time.Now().UTC()
	sm.mu.Lock()
	act := sm.getActivityLocked(ip)
	shouldLog := act.lastVisitLog.IsZero() || now.Sub(act.lastVisitLog) >= 5*time.Minute
	if shouldLog {
		act.lastVisitLog = now
	}
	sm.mu.Unlock()
	if shouldLog {
		sm.LogAudit(AuditEvent{
			Timestamp: now, Type: "visit", IP: ip, CountryCode: ClientCountryHint(r), User: user,
			Method: r.Method, Path: r.URL.Path, UserAgent: r.UserAgent(),
			Details: "Visited Web Console",
		})
	}
}

func (sm *SecurityManager) getActivityLocked(ip string) *ipActivity {
	act, ok := sm.activity[ip]
	if !ok {
		act = &ipActivity{}
		sm.activity[ip] = act
	}
	return act
}

func (sm *SecurityManager) blockIPLocked(ip, reason, path string, now time.Time) *IPBan {
	act := sm.getActivityLocked(ip)
	act.offenseCount++
	dur := 30 * time.Minute
	if act.offenseCount == 2 {
		dur = 2 * time.Hour
	} else if act.offenseCount >= 3 {
		dur = 24 * time.Hour
	}
	// Never lock loopback out for hours during local testing/admin work (cap at 60s).
	if isLoopbackIP(ip) && dur > 60*time.Second {
		dur = 60 * time.Second
	}
	ban := &IPBan{
		IP:         ip,
		Reason:     reason,
		BlockedAt:  now,
		ExpiresAt:  now.Add(dur),
		OffenseNum: act.offenseCount,
		LastPath:   path,
	}
	sm.bans[ip] = ban
	return ban
}

func (sm *SecurityManager) ListBans() []IPBan {
	now := time.Now().UTC()
	sm.mu.Lock()
	out := make([]IPBan, 0, len(sm.bans))
	for ip, b := range sm.bans {
		if now.After(b.ExpiresAt) {
			delete(sm.bans, ip)
			continue
		}
		out = append(out, *b)
	}
	sm.mu.Unlock()

	if sm.geo != nil {
		for i := range out {
			if out[i].IP != "" && (out[i].CountryCode == "" || out[i].ISP == "") {
				info := sm.geo.ResolveAsync(out[i].IP, out[i].CountryCode, sm.backfillGeo)
				if out[i].CountryCode == "" {
					out[i].CountryCode = info.CountryCode
				}
				if out[i].Country == "" {
					out[i].Country = info.Country
				}
				if out[i].ISP == "" {
					out[i].ISP = info.ISP
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BlockedAt.After(out[j].BlockedAt) })
	return out
}

func (sm *SecurityManager) UnblockIP(ip, actor, actorIP string) bool {
	sm.mu.Lock()
	_, existed := sm.bans[ip]
	delete(sm.bans, ip)
	delete(sm.activity, ip)
	sm.mu.Unlock()
	if existed {
		sm.LogAudit(AuditEvent{
			Type: "ip_unblocked", IP: actorIP, User: actor,
			Details: fmt.Sprintf("Manually unblocked IP %s", ip),
		})
	}
	return existed
}

var vulnPathIndicators = []string{
	"/.env", "/.git", "/.svn", "/.htaccess", "/.ds_store",
	"/wp-admin", "/wp-login", "/wp-content", "/wp-includes", "/xmlrpc.php",
	"/phpmyadmin", "/pma", "/adminer", "/cgi-bin/", "/actuator",
	"/vendor/phpunit", "/boaform", "/hnap1", "/setup.cgi", "/shell",
	"/etc/passwd", "../", "..\\", "%2e%2e", "<script", "union select",
	"${jndi:", "/solr/", "/manager/html", "/config.php", "/backup.sql",
	"/database.sql", "/.well-known/security.txt.bak", "/eval-stdin.php",
}

var scannerUAIndicators = []string{
	"sqlmap", "nikto", "nmap", "masscan", "zgrab", "nuclei",
	"gobuster", "dirbuster", "feroxbuster", "ffuf", "wpscan",
	"acunetix", "nessus", "openvas", "metasploit", "hydra",
	"burpsuite", "havij", "netsparker", "qualys", "censys",
}

func detectVulnProbe(pathAndQuery, ua string) string {
	lowPath := strings.ToLower(pathAndQuery)
	for _, sig := range vulnPathIndicators {
		if strings.Contains(lowPath, sig) {
			return fmt.Sprintf("Common vulnerability/exploit probe matched (%s)", sig)
		}
	}
	lowUA := strings.ToLower(ua)
	for _, sig := range scannerUAIndicators {
		if strings.Contains(lowUA, sig) {
			return fmt.Sprintf("Vulnerability scanner User-Agent blocked (%s)", sig)
		}
	}
	return ""
}

// cloudflareCIDRs are Cloudflare's published edge proxy ranges (https://www.cloudflare.com/ips/)
// trusted to supply CF-Connecting-IP / X-Forwarded-For without allowing arbitrary spoofing.
var trustedProxyCIDRs = mustParseCIDRs([]string{
	// Cloudflare IPv4
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
	"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
	"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	// Cloudflare IPv6
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
	"2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
})

func mustParseCIDRs(list []string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(list))
	for _, s := range list {
		if _, n, err := net.ParseCIDR(s); err == nil {
			out = append(out, n)
		}
	}
	return out
}

var localHostIPSet = detectLocalHostIPs()

func detectLocalHostIPs() map[string]struct{} {
	set := make(map[string]struct{})
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return set
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil {
			set[ip.String()] = struct{}{}
		}
	}
	return set
}

func isTrustedProxyIP(ipStr string) bool {
	if IsLocalOrPrivateIP(ipStr) {
		return true
	}
	if _, isSelf := localHostIPSet[ipStr]; isSelf {
		return true
	}
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	if _, isSelf := localHostIPSet[ip.String()]; isSelf {
		return true
	}
	for _, cidr := range trustedProxyCIDRs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

// ClientCountryHint returns a trusted proxy country hint (e.g. Cloudflare CF-IPCountry)
// when the immediate peer is a trusted proxy, or "" otherwise.
func ClientCountryHint(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !isTrustedProxyIP(host) {
		return ""
	}
	return normalizeCountryCode(r.Header.Get("CF-IPCountry"))
}

// ClientIP extracts the real remote client IP address cleanly.
// When the immediate peer is a trusted proxy (localhost, LAN/Docker/Tailscale reverse proxy
// like cloudflared/Caddy/Nginx, or Cloudflare's published edge ranges), it prefers
// CF-Connecting-IP, then True-Client-IP, X-Real-IP, and X-Forwarded-For.
// Untrusted direct public peers cannot spoof forwarded headers.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if isTrustedProxyIP(host) {
		for _, hdr := range []string{"CF-Connecting-IP", "True-Client-IP", "X-Real-IP"} {
			if val := strings.TrimSpace(r.Header.Get(hdr)); val != "" && net.ParseIP(val) != nil {
				return val
			}
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first := strings.TrimSpace(strings.Split(xff, ",")[0])
			if net.ParseIP(first) != nil {
				return first
			}
		}
	}
	return host
}

func isLoopbackIP(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	return ip != nil && ip.IsLoopback()
}

// IsLocalOrPrivateIP returns true for loopback, RFC1918 LAN, or Tailscale CGNAT (100.64.0.0/10).
// Used to safely allow first-run admin setup from local/LAN/Tailscale without a console token.
func IsLocalOrPrivateIP(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		// Tailscale CGNAT range 100.64.0.0/10
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
	}
	return false
}

// DiffConfigs builds a concise human-readable list of changed settings for the Audit Log
// while keeping voter passwords strictly redacted.
func DiffConfigs(oldCfg, newCfg config.Config) string {
	var diffs []string
	add := func(field string, a, b any) {
		sa, sb := fmt.Sprintf("%v", a), fmt.Sprintf("%v", b)
		if sa != sb {
			diffs = append(diffs, fmt.Sprintf("%s: %s -> %s", field, sa, sb))
		}
	}
	add("sdr.backend", oldCfg.SDR.Backend, newCfg.SDR.Backend)
	add("sdr.frequency_hz", oldCfg.SDR.FrequencyHz, newCfg.SDR.FrequencyHz)
	add("sdr.sample_rate_hz", oldCfg.SDR.SampleRateHz, newCfg.SDR.SampleRateHz)
	add("sdr.gain_mode", oldCfg.SDR.GainMode, newCfg.SDR.GainMode)
	add("sdr.gain_db", fmt.Sprintf("%.1f", oldCfg.SDR.GainDB), fmt.Sprintf("%.1f", newCfg.SDR.GainDB))
	add("sdr.gain_max_db", fmt.Sprintf("%.1f", oldCfg.SDR.GainMaxDB), fmt.Sprintf("%.1f", newCfg.SDR.GainMaxDB))
	add("sdr.ppm", oldCfg.SDR.PPM, newCfg.SDR.PPM)
	add("sdr.low_latency_usb", oldCfg.SDR.LowLatencyUSB, newCfg.SDR.LowLatencyUSB)
	add("dsp.deemphasis", oldCfg.DSP.Deemphasis, newCfg.DSP.Deemphasis)
	add("dsp.audio_gain", fmt.Sprintf("%.2f", oldCfg.DSP.AudioGain), fmt.Sprintf("%.2f", newCfg.DSP.AudioGain))
	add("dsp.audio_agc", oldCfg.DSP.AudioAGC, newCfg.DSP.AudioAGC)
	add("dsp.target_dev_hz", fmt.Sprintf("%.0f", oldCfg.DSP.TargetDevHz), fmt.Sprintf("%.0f", newCfg.DSP.TargetDevHz))
	add("dsp.channel_bw_hz", fmt.Sprintf("%.0f", oldCfg.DSP.ChannelBWHz), fmt.Sprintf("%.0f", newCfg.DSP.ChannelBWHz))
	add("dsp.max_deviation_hz", fmt.Sprintf("%.0f", oldCfg.DSP.MaxDeviationHz), fmt.Sprintf("%.0f", newCfg.DSP.MaxDeviationHz))
	add("squelch.mode", oldCfg.Squelch.Mode, newCfg.Squelch.Mode)
	add("squelch.ctcss_hz", fmt.Sprintf("%.1f", oldCfg.Squelch.CTCSSHz), fmt.Sprintf("%.1f", newCfg.Squelch.CTCSSHz))
	add("squelch.quieting_open_db", fmt.Sprintf("%.1f", oldCfg.Squelch.QuietingOpenDB), fmt.Sprintf("%.1f", newCfg.Squelch.QuietingOpenDB))
	add("squelch.quieting_close_db", fmt.Sprintf("%.1f", oldCfg.Squelch.QuietingCloseDB), fmt.Sprintf("%.1f", newCfg.Squelch.QuietingCloseDB))
	add("squelch.carrier_open_dbfs", fmt.Sprintf("%.1f", oldCfg.Squelch.CarrierOpenDBFS), fmt.Sprintf("%.1f", newCfg.Squelch.CarrierOpenDBFS))
	add("squelch.fast_unkey", oldCfg.Squelch.FastUnkey, newCfg.Squelch.FastUnkey)
	add("squelch.fast_unkey_min_db", fmt.Sprintf("%.1f", oldCfg.Squelch.FastUnkeyMinDB), fmt.Sprintf("%.1f", newCfg.Squelch.FastUnkeyMinDB))
	add("squelch.rssi_bew_mode", oldCfg.Squelch.RSSIBewMode, newCfg.Squelch.RSSIBewMode)
	add("squelch.rssi_curve", oldCfg.Squelch.RSSICurve, newCfg.Squelch.RSSICurve)
	add("squelch.digital_gate", oldCfg.Squelch.DigitalGate, newCfg.Squelch.DigitalGate)
	add("squelch.digital_gate_sensitivity", oldCfg.Squelch.DigitalGateSensitivity, newCfg.Squelch.DigitalGateSensitivity)
	add("squelch.digital_gate_action", oldCfg.Squelch.DigitalGateAction, newCfg.Squelch.DigitalGateAction)
	add("voter.enabled", oldCfg.Voter.Enabled, newCfg.Voter.Enabled)
	add("voter.host", oldCfg.Voter.Host, newCfg.Voter.Host)
	add("voter.port", oldCfg.Voter.Port, newCfg.Voter.Port)
	add("voter.alt_host", oldCfg.Voter.AltHost, newCfg.Voter.AltHost)
	add("voter.alt_port", oldCfg.Voter.AltPort, newCfg.Voter.AltPort)
	add("voter.general_purpose", oldCfg.Voter.GeneralPurpose, newCfg.Voter.GeneralPurpose)
	add("voter.follow_host_flags", oldCfg.Voter.FollowHostFlags, newCfg.Voter.FollowHostFlags)
	add("voter.dscp", oldCfg.Voter.DSCP, newCfg.Voter.DSCP)
	add("voter.tx_buffer_samples", oldCfg.Voter.TxBufferSamples, newCfg.Voter.TxBufferSamples)
	add("voter.gps_lat", oldCfg.Voter.GPSLat, newCfg.Voter.GPSLat)
	add("voter.gps_lon", oldCfg.Voter.GPSLon, newCfg.Voter.GPSLon)
	add("voter.gps_elev", oldCfg.Voter.GPSElev, newCfg.Voter.GPSElev)
	add("voter.watchdog_url", oldCfg.Voter.WatchdogURL, newCfg.Voter.WatchdogURL)
	add("voter.watchdog_node", oldCfg.Voter.WatchdogNode, newCfg.Voter.WatchdogNode)
	add("voter.watchdog_primary_client", oldCfg.Voter.WatchdogPrimaryClient, newCfg.Voter.WatchdogPrimaryClient)
	add("voter.watchdog_backup_client", oldCfg.Voter.WatchdogBackupClient, newCfg.Voter.WatchdogBackupClient)
	if oldCfg.Voter.WatchdogAPIKey != newCfg.Voter.WatchdogAPIKey {
		diffs = append(diffs, "voter.watchdog_api_key: [updated]")
	}
	if oldCfg.Voter.ClientPassword != newCfg.Voter.ClientPassword {
		diffs = append(diffs, "voter.client_password: [updated]")
	}
	if oldCfg.Voter.HostPassword != newCfg.Voter.HostPassword {
		diffs = append(diffs, "voter.host_password: [updated]")
	}
	add("gps.enabled", oldCfg.GPS.Enabled, newCfg.GPS.Enabled)
	add("gps.serial_device", oldCfg.GPS.SerialDevice, newCfg.GPS.SerialDevice)
	add("gps.baud_rate", oldCfg.GPS.BaudRate, newCfg.GPS.BaudRate)
	add("gps.protocol", oldCfg.GPS.Protocol, newCfg.GPS.Protocol)
	add("gps.pps_device", oldCfg.GPS.PPSDevice, newCfg.GPS.PPSDevice)
	add("gps.pps_fallback_serial", oldCfg.GPS.PPSFallbackSerial, newCfg.GPS.PPSFallbackSerial)
	add("gps.min_satellites", oldCfg.GPS.MinSatellites, newCfg.GPS.MinSatellites)
	add("gps.max_hdop", fmt.Sprintf("%.1f", oldCfg.GPS.MaxHDOP), fmt.Sprintf("%.1f", newCfg.GPS.MaxHDOP))
	add("gps.lock_acquire_sec", oldCfg.GPS.LockAcquireSec, newCfg.GPS.LockAcquireSec)
	add("gps.holdover_sec", oldCfg.GPS.HoldoverSec, newCfg.GPS.HoldoverSec)
	add("gps.timing_offset_ms", fmt.Sprintf("%.1f", oldCfg.GPS.TimingOffsetMs), fmt.Sprintf("%.1f", newCfg.GPS.TimingOffsetMs))
	add("gps.anomaly_24h_threshold", oldCfg.GPS.Anomaly24hThreshold, newCfg.GPS.Anomaly24hThreshold)
	add("parrot.enabled", oldCfg.Parrot.Enabled, newCfg.Parrot.Enabled)
	add("parrot.dtmf_code", oldCfg.Parrot.DTMFCode, newCfg.Parrot.DTMFCode)
	add("parrot.playback_audio", oldCfg.Parrot.PlaybackAudio, newCfg.Parrot.PlaybackAudio)
	add("parrot.cooldown_sec", oldCfg.Parrot.CooldownSec, newCfg.Parrot.CooldownSec)
	add("parrot.max_record_sec", oldCfg.Parrot.MaxRecordSec, newCfg.Parrot.MaxRecordSec)
	add("email.enabled", oldCfg.Email.Enabled, newCfg.Email.Enabled)
	add("email.smtp_host", oldCfg.Email.SMTPHost, newCfg.Email.SMTPHost)
	add("email.smtp_port", oldCfg.Email.SMTPPort, newCfg.Email.SMTPPort)
	add("email.tls_mode", oldCfg.Email.TLSMode, newCfg.Email.TLSMode)
	add("email.username", oldCfg.Email.Username, newCfg.Email.Username)
	add("email.from", oldCfg.Email.From, newCfg.Email.From)
	add("email.to", oldCfg.Email.To, newCfg.Email.To)
	add("email.alert_account_changes", oldCfg.Email.AlertAccountChanges, newCfg.Email.AlertAccountChanges)
	add("email.alert_security_blocks", oldCfg.Email.AlertSecurityBlocks, newCfg.Email.AlertSecurityBlocks)
	add("email.alert_gps_anomalies", oldCfg.Email.AlertGPSAnomalies, newCfg.Email.AlertGPSAnomalies)
	add("email.alert_health_faults", oldCfg.Email.AlertHealthFaults, newCfg.Email.AlertHealthFaults)
	add("email.alert_digital_interference", oldCfg.Email.AlertDigitalInterference, newCfg.Email.AlertDigitalInterference)
	add("email.digest_enabled", oldCfg.Email.DigestEnabled, newCfg.Email.DigestEnabled)
	add("email.digest_interval_hours", oldCfg.Email.DigestIntervalHours, newCfg.Email.DigestIntervalHours)
	add("email.cooldown_minutes", oldCfg.Email.CooldownMinutes, newCfg.Email.CooldownMinutes)
	if oldCfg.Email.Password != newCfg.Email.Password {
		diffs = append(diffs, "email.password: [updated]")
	}
	add("webhook.enabled", oldCfg.Webhook.Enabled, newCfg.Webhook.Enabled)
	add("webhook.platform", oldCfg.Webhook.Platform, newCfg.Webhook.Platform)
	if oldCfg.Webhook.URL != newCfg.Webhook.URL {
		diffs = append(diffs, "webhook.url: [updated]")
	}
	if oldCfg.Webhook.AuthToken != newCfg.Webhook.AuthToken {
		diffs = append(diffs, "webhook.auth_token: [updated]")
	}
	if oldCfg.Webhook.UserKey != newCfg.Webhook.UserKey {
		diffs = append(diffs, "webhook.user_key: [updated]")
	}
	if len(diffs) == 0 {
		return "no config field changes"
	}
	return strings.Join(diffs, "; ")
}

func pruneTimes(list []time.Time, cutoff time.Time) []time.Time {
	out := list[:0]
	for _, t := range list {
		if t.After(cutoff) {
			out = append(out, t)
		}
	}
	return out
}

// pbkdf2SHA256 implements RFC 2898 PBKDF2-HMAC-SHA256 using only Go stdlib (zero external deps).
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	const hashLen = sha256.Size
	numBlocks := (keyLen + hashLen - 1) / hashLen
	dk := make([]byte, 0, numBlocks*hashLen)
	var blockBuf [4]byte
	for block := 1; block <= numBlocks; block++ {
		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		binary.BigEndian.PutUint32(blockBuf[:], uint32(block))
		mac.Write(blockBuf[:])
		u := mac.Sum(nil)
		t := make([]byte, hashLen)
		copy(t, u)
		for i := 1; i < iter; i++ {
			mac.Reset()
			mac.Write(u)
			u = mac.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randomBase64URL(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
