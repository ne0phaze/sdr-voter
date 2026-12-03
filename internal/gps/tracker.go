package gps

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/timing"
)

// Hardware voter (RTCM) GPS lock states.
const (
	StateDisabled  = "disabled"
	StateAcquiring = "acquiring"
	StateLocked    = "locked"
	StateHoldover  = "holdover"
	StateUnlocked  = "unlocked"
)

// AnomalyEvent records a GPS/1PPS timing or lock anomaly for the audit log and email alerts.
type AnomalyEvent struct {
	Timestamp     time.Time `json:"timestamp"`
	Kind          string    `json:"kind"`     // "lock_lost", "lock_restored", "holdover_entered", "pps_fallback", "pps_jitter", "sat_drop", "serial_error", "repeated_anomalies_24h"
	Severity      string    `json:"severity"` // "info", "warn", "critical"
	Details       string    `json:"details"`
	Anomalies24h  int       `json:"anomalies_24h"`
	LockLosses24h int       `json:"lock_losses_24h"`
	Holdovers24h  int       `json:"holdovers_24h"`
}

// Status summarizes live hardware GPS, 1PPS, RTCM lock state, and 24-hour anomaly health.
type Status struct {
	Enabled         bool      `json:"enabled"`
	State           string    `json:"state"` // disabled, acquiring, locked, holdover, unlocked
	VotingAllowed   bool      `json:"voting_allowed"`
	Protocol        string    `json:"protocol,omitempty"`
	ActiveProtocol  string    `json:"active_protocol,omitempty"`
	SerialDevice    string    `json:"serial_device,omitempty"`
	PPSDevice       string    `json:"pps_device,omitempty"`
	PPSActive       bool      `json:"pps_active"`
	PPSFallback     bool      `json:"pps_fallback"`
	PPSSequence     uint32    `json:"pps_sequence,omitempty"`
	PPSJitterUs     float64   `json:"pps_jitter_us"`
	FixValid        bool      `json:"fix_valid"`
	FixQuality      int       `json:"fix_quality"`
	Satellites      int       `json:"satellites"`
	HDOP            float64   `json:"hdop"`
	LatDeg          float64   `json:"lat_deg"`
	LonDeg          float64   `json:"lon_deg"`
	ElevMeters      float64   `json:"elev_meters"`
	VoterLat        string    `json:"voter_lat,omitempty"`
	VoterLon        string    `json:"voter_lon,omitempty"`
	VoterElev       string    `json:"voter_elev,omitempty"`
	AcquireStreak   int       `json:"acquire_streak_sec"`
	AcquireRequired int       `json:"acquire_required_sec"`
	HoldoverLeftSec float64   `json:"holdover_left_sec"`
	TimingOffsetMs  float64   `json:"timing_offset_ms"`
	LastUTC         time.Time `json:"last_utc,omitempty"`
	LastPPS         time.Time `json:"last_pps,omitempty"`
	Anomalies24h    int       `json:"anomalies_24h"`
	LockLosses24h   int       `json:"lock_losses_24h"`
	Holdovers24h    int       `json:"holdovers_24h"`
	LastAnomaly     string    `json:"last_anomaly,omitempty"`
	LastAnomalyAt   time.Time `json:"last_anomaly_at,omitempty"`
	LastError       string    `json:"last_error,omitempty"`
}

type anomalyRecord struct {
	at   time.Time
	kind string
}

// Tracker implements hardware-voter (RTCM) GPS + 1PPS lock state logic, monotonic
// timekeeping between 1PPS pulses, PPS-to-serial safety fallback, and rolling 24h
// anomaly escalation. It implements timing.GPSProvider.
type Tracker struct {
	mu          sync.RWMutex
	cfg         config.GPSConfig
	state       string
	activeProto string

	// Navigation & fix state
	fixValid      bool
	fixQuality    int
	satellites    int
	hdop          float64
	hasPos        bool
	latDeg        float64
	lonDeg        float64
	elevMeters    float64
	voterLat      string
	voterLon      string
	voterElev     string
	tsipHoldover  bool
	lastFixAt     time.Time
	lastUTC       time.Time
	lastUTCSec    int64
	lastUTCMonoAt time.Time

	// 1PPS state
	ppsConfigured bool
	ppsActive     bool
	ppsFallback   bool
	ppsSeq        uint32
	lastPPSAt     time.Time
	prevPPSAt     time.Time
	ppsJitterUs   float64
	ppsAnchorSec  int64     // UTC whole second corresponding to lastPPSAt
	ppsAnchorMono time.Time // Local monotonic instant of lastPPSAt

	// RTCM acquisition & holdover hysteresis
	lastGoodSec   int64
	acquireStreak int
	holdoverSince time.Time
	lastError     string

	// Rolling 24-hour anomaly tracking
	anomalies      []anomalyRecord
	lastAnomaly    string
	lastAnomalyAt  time.Time
	escalated24hAt time.Time
	onAnomaly      func(AnomalyEvent)
}

// NewTracker constructs a GPS lock tracker for cfg.
func NewTracker(cfg config.GPSConfig, onAnomaly func(AnomalyEvent)) *Tracker {
	norm := normalizeGPSConfig(cfg)
	initState := StateDisabled
	if norm.Enabled {
		initState = StateAcquiring
	}
	return &Tracker{
		cfg:           norm,
		state:         initState,
		ppsConfigured: strings.TrimSpace(norm.PPSDevice) != "",
		onAnomaly:     onAnomaly,
	}
}

func normalizeGPSConfig(cfg config.GPSConfig) config.GPSConfig {
	if cfg.BaudRate <= 0 {
		cfg.BaudRate = 9600
	}
	if cfg.Protocol == "" {
		cfg.Protocol = ProtocolAuto
	}
	if cfg.MinSatellites <= 0 {
		cfg.MinSatellites = 4
	}
	if cfg.MaxHDOP <= 0 {
		cfg.MaxHDOP = 5.0
	}
	if cfg.LockAcquireSec <= 0 {
		cfg.LockAcquireSec = 10
	}
	if cfg.HoldoverSec <= 0 {
		cfg.HoldoverSec = 30
	}
	if cfg.Anomaly24hThreshold <= 0 {
		cfg.Anomaly24hThreshold = 3
	}
	return cfg
}

// Mode implements timing.Provider.
func (t *Tracker) Mode() string {
	return "gps_pps"
}

// Reset implements timing.Provider (no-op for absolute GPS UTC time).
func (t *Tracker) Reset() {}

// IsVotingAllowed implements timing.GPSProvider.
// Following strict RTCM hardware voter logic, audio voting is allowed only while LOCKED or in HOLDOVER.
func (t *Tracker) IsVotingAllowed() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if !t.cfg.Enabled {
		return false
	}
	return t.state == StateLocked || t.state == StateHoldover
}

// Coordinates implements timing.GPSProvider.
func (t *Tracker) Coordinates() (lat, lon, elev string, ok bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if !t.hasPos || t.voterLat == "" || t.voterLon == "" {
		return "", "", "", false
	}
	return t.voterLat, t.voterLon, t.voterElev, true
}

// TickFrame implements timing.Provider.
func (t *Tracker) TickFrame() timing.Timestamp {
	return t.TimestampAt(time.Now())
}

// NextFrameTimestamp implements timing.Provider.
func (t *Tracker) NextFrameTimestamp() timing.Timestamp {
	return t.TimestampAt(time.Now())
}

// TimestampAt computes the GPS-disciplined UTC (Secs, Nanoseconds) timestamp at monotonic instant now.
func (t *Tracker) TimestampAt(now time.Time) timing.Timestamp {
	t.mu.RLock()
	state := t.state
	offsetDur := time.Duration(math.Round(t.cfg.TimingOffsetMs * float64(time.Millisecond)))
	ppsAnchorSec := t.ppsAnchorSec
	ppsAnchorMono := t.ppsAnchorMono
	lastUTCSec := t.lastUTCSec
	lastUTCMono := t.lastUTCMonoAt
	t.mu.RUnlock()

	synced := state == StateLocked || state == StateHoldover
	var utc time.Time
	switch {
	case ppsAnchorSec > 0 && !ppsAnchorMono.IsZero():
		elapsed := now.Sub(ppsAnchorMono)
		if elapsed < 0 {
			elapsed = 0
		}
		utc = time.Unix(ppsAnchorSec, 0).UTC().Add(elapsed)
	case lastUTCSec > 0 && !lastUTCMono.IsZero():
		elapsed := now.Sub(lastUTCMono)
		if elapsed < 0 {
			elapsed = 0
		}
		utc = time.Unix(lastUTCSec, 0).UTC().Add(elapsed)
	default:
		utc = now.UTC()
	}

	utc = utc.Add(offsetDur)
	if utc.Unix() < 0 {
		utc = now.UTC()
	}
	return timing.Timestamp{
		Secs:      uint32(utc.Unix()),
		FracOrSeq: uint32(utc.Nanosecond()),
		Synced:    synced,
		Mode:      "gps_pps",
	}
}

// OnPPS ingests a 1PPS assert pulse and updates PPS cadence/jitter and anchor epoch.
func (t *Tracker) OnPPS(ev PPSEvent) {
	now := ev.ReceivedAt
	if now.IsZero() {
		now = time.Now()
	}

	var emit []AnomalyEvent

	t.mu.Lock()
	if !t.cfg.Enabled {
		t.mu.Unlock()
		return
	}
	t.ppsSeq = ev.Sequence
	if !t.lastPPSAt.IsZero() {
		delta := now.Sub(t.lastPPSAt)
		errUs := math.Abs(float64(delta-time.Second)) / 1000.0
		t.ppsJitterUs = errUs
		// Flag severe 1PPS cadence jitter (> 25 ms off 1.000 s, excluding missed >1.8s pulse gaps)
		if delta > 500*time.Millisecond && delta < 1800*time.Millisecond && errUs > 25000 {
			emit = append(emit, t.recordAnomalyLocked(now, "pps_jitter", "warn",
				fmt.Sprintf("1PPS pulse interval deviation %.1f ms (expected 1000 ms)", errUs/1000.0))...)
		}
	}
	t.prevPPSAt = t.lastPPSAt
	t.lastPPSAt = now
	t.ppsActive = true
	if t.ppsFallback {
		t.ppsFallback = false
	}

	// Pair this 1PPS edge with the nearest whole UTC second:
	// Prefer GPS serial UTC when recently received (< 2.5s), otherwise kernel assert timestamp.
	if !t.lastUTC.IsZero() && now.Sub(t.lastUTCMonoAt) < 2500*time.Millisecond {
		est := t.lastUTC.Add(now.Sub(t.lastUTCMonoAt))
		t.ppsAnchorSec = est.Round(time.Second).Unix()
	} else if !ev.AssertTime.IsZero() {
		t.ppsAnchorSec = ev.AssertTime.Round(time.Second).Unix()
	} else {
		t.ppsAnchorSec = now.UTC().Round(time.Second).Unix()
	}
	t.ppsAnchorMono = now

	emit = append(emit, t.evaluateLocked(now)...)
	t.mu.Unlock()

	t.dispatchAnomalies(emit)
}

// OnFix ingests a decoded NMEA/UBX/TSIP FixReport and evaluates RTCM lock criteria.
func (t *Tracker) OnFix(rep FixReport) {
	now := rep.ReceivedAt
	if now.IsZero() {
		now = time.Now()
	}

	var emit []AnomalyEvent

	t.mu.Lock()
	if !t.cfg.Enabled {
		t.mu.Unlock()
		return
	}
	t.activeProto = rep.Protocol
	t.lastError = ""
	t.lastFixAt = now

	if rep.HasFix {
		t.fixValid = rep.FixValid
		t.fixQuality = rep.FixQuality
	}
	if rep.HasSats {
		prevSats := t.satellites
		t.satellites = rep.Satellites
		if t.state == StateLocked && prevSats >= t.cfg.MinSatellites && rep.Satellites < t.cfg.MinSatellites {
			emit = append(emit, t.recordAnomalyLocked(now, "sat_drop", "warn",
				fmt.Sprintf("GPS satellites dropped to %d (minimum %d)", rep.Satellites, t.cfg.MinSatellites))...)
		}
	}
	if rep.HasHDOP {
		t.hdop = rep.HDOP
	}
	if rep.HasHoldover {
		t.tsipHoldover = rep.InHoldover
	}
	if rep.HasPosition {
		t.hasPos = true
		t.latDeg = rep.LatDeg
		t.lonDeg = rep.LonDeg
		if rep.HasElevation {
			t.elevMeters = rep.ElevMeters
		}
		t.voterLat, t.voterLon, t.voterElev = FormatVoterCoords(t.latDeg, t.lonDeg, t.elevMeters)
	} else if rep.HasElevation {
		t.elevMeters = rep.ElevMeters
		if t.hasPos {
			t.voterLat, t.voterLon, t.voterElev = FormatVoterCoords(t.latDeg, t.lonDeg, t.elevMeters)
		}
	}
	if rep.HasUTC {
		t.lastUTC = rep.UTCTime.UTC()
		t.lastUTCSec = rep.UTCTime.UTC().Unix()
		t.lastUTCMonoAt = now
		// If a 1PPS edge arrived within the last 800 ms, refine its whole-second anchor with exact GPS UTC.
		if !t.ppsAnchorMono.IsZero() && now.Sub(t.ppsAnchorMono) < 800*time.Millisecond {
			t.ppsAnchorSec = rep.UTCTime.UTC().Round(time.Second).Unix()
		}
	}

	emit = append(emit, t.evaluateLocked(now)...)
	t.mu.Unlock()

	t.dispatchAnomalies(emit)
}

// Tick runs once per second to catch serial/PPS timeouts and advance holdover expiration.
func (t *Tracker) Tick(now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	var emit []AnomalyEvent
	t.mu.Lock()
	if t.cfg.Enabled {
		emit = t.evaluateLocked(now)
	}
	t.mu.Unlock()
	t.dispatchAnomalies(emit)
}

// ReportError records a serial or PPS hardware I/O error.
func (t *Tracker) ReportError(now time.Time, msg string) {
	if now.IsZero() {
		now = time.Now()
	}
	var emit []AnomalyEvent
	t.mu.Lock()
	changed := t.lastError != msg
	t.lastError = msg
	if changed && msg != "" && t.cfg.Enabled {
		emit = append(emit, t.recordAnomalyLocked(now, "serial_error", "warn", msg)...)
	}
	emit = append(emit, t.evaluateLocked(now)...)
	t.mu.Unlock()
	t.dispatchAnomalies(emit)
}

func (t *Tracker) evaluateLocked(now time.Time) []AnomalyEvent {
	var emit []AnomalyEvent

	// Check freshness of serial fix (stale after 3.5s) and 1PPS (stale after 2.2s).
	fixFresh := !t.lastFixAt.IsZero() && now.Sub(t.lastFixAt) <= 3500*time.Millisecond
	utcFresh := !t.lastUTCMonoAt.IsZero() && now.Sub(t.lastUTCMonoAt) <= 3500*time.Millisecond
	ppsFresh := !t.lastPPSAt.IsZero() && now.Sub(t.lastPPSAt) <= 2200*time.Millisecond
	if !ppsFresh {
		t.ppsActive = false
	}

	// Hardware voter fix validation (RTCM criteria).
	satsOK := t.satellites >= t.cfg.MinSatellites || (t.activeProto == ProtocolTSIP && t.fixValid && !t.tsipHoldover)
	hdopOK := t.hdop == 0 || t.hdop <= t.cfg.MaxHDOP
	navOK := fixFresh && utcFresh && t.fixValid && satsOK && hdopOK && !t.tsipHoldover

	// Evaluate PPS requirement + optional serial safety fallback.
	ppsOK := true
	if t.ppsConfigured {
		if ppsFresh {
			ppsOK = true
			t.ppsFallback = false
		} else if t.cfg.PPSFallbackSerial && navOK {
			// Safety fallback: stay locked/acquiring on serial UTC while logging the PPS loss anomaly.
			ppsOK = true
			if !t.ppsFallback {
				t.ppsFallback = true
				emit = append(emit, t.recordAnomalyLocked(now, "pps_fallback", "warn",
					fmt.Sprintf("1PPS signal absent on %s — active safety fallback to serial UTC (%s)", t.cfg.PPSDevice, t.cfg.SerialDevice))...)
			}
		} else {
			ppsOK = false
		}
	}

	goodNow := navOK && ppsOK
	secBucket := now.Unix()

	switch t.state {
	case StateAcquiring, StateUnlocked:
		if goodNow {
			if secBucket != t.lastGoodSec {
				t.lastGoodSec = secBucket
				t.acquireStreak++
			}
			if t.acquireStreak >= t.cfg.LockAcquireSec {
				wasUnlocked := t.state == StateUnlocked
				t.state = StateLocked
				t.holdoverSince = time.Time{}
				if wasUnlocked {
					emit = append(emit, t.recordAnomalyLocked(now, "lock_restored", "info",
						fmt.Sprintf("GPS lock restored (%d sats, HDOP %.1f, PPS=%t)", t.satellites, t.hdop, t.ppsActive))...)
				}
			}
		} else {
			t.acquireStreak = 0
		}

	case StateLocked:
		if !goodNow {
			t.state = StateHoldover
			t.holdoverSince = now
			t.acquireStreak = 0
			emit = append(emit, t.recordAnomalyLocked(now, "holdover_entered", "warn",
				fmt.Sprintf("GPS signal degraded — entered %ds holdover (fix=%t, sats=%d, hdop=%.1f, pps=%t)",
					t.cfg.HoldoverSec, t.fixValid && fixFresh, t.satellites, t.hdop, t.ppsActive))...)
		} else {
			t.lastGoodSec = secBucket
		}

	case StateHoldover:
		if goodNow {
			// Require 2 clean seconds to confirm recovery out of holdover.
			if secBucket != t.lastGoodSec {
				t.lastGoodSec = secBucket
				t.acquireStreak++
			}
			if t.acquireStreak >= 2 {
				t.state = StateLocked
				t.holdoverSince = time.Time{}
				t.acquireStreak = t.cfg.LockAcquireSec
			}
		} else {
			t.acquireStreak = 0
			if !t.holdoverSince.IsZero() && now.Sub(t.holdoverSince) >= time.Duration(t.cfg.HoldoverSec)*time.Second {
				t.state = StateUnlocked
				emit = append(emit, t.recordAnomalyLocked(now, "lock_lost", "critical",
					fmt.Sprintf("GPS holdover (%ds) expired — UNLOCKED; voting audio TX paused until GPS re-locks", t.cfg.HoldoverSec))...)
			}
		}
	}

	return emit
}

func (t *Tracker) pruneAnomaliesLocked(now time.Time) {
	cutoff := now.Add(-24 * time.Hour)
	keep := t.anomalies[:0]
	for _, a := range t.anomalies {
		if a.at.After(cutoff) {
			keep = append(keep, a)
		}
	}
	t.anomalies = keep
}

func (t *Tracker) counts24hLocked(now time.Time) (total, losses, holdovers int) {
	t.pruneAnomaliesLocked(now)
	for _, a := range t.anomalies {
		total++
		switch a.kind {
		case "lock_lost":
			losses++
		case "holdover_entered":
			holdovers++
		}
	}
	return total, losses, holdovers
}

func (t *Tracker) recordAnomalyLocked(now time.Time, kind, severity, details string) []AnomalyEvent {
	// lock_restored is informational and does not count as a fault in the 24h anomaly counter.
	if kind != "lock_restored" {
		t.anomalies = append(t.anomalies, anomalyRecord{at: now, kind: kind})
		t.lastAnomaly = details
		t.lastAnomalyAt = now.UTC()
	}
	total, losses, holdovers := t.counts24hLocked(now)

	out := []AnomalyEvent{{
		Timestamp:     now.UTC(),
		Kind:          kind,
		Severity:      severity,
		Details:       details,
		Anomalies24h:  total,
		LockLosses24h: losses,
		Holdovers24h:  holdovers,
	}}

	// Escalate when repeated anomalies hit the rolling 24-hour threshold (at most once per 4 hours).
	if kind != "lock_restored" && total >= t.cfg.Anomaly24hThreshold &&
		(t.escalated24hAt.IsZero() || now.Sub(t.escalated24hAt) >= 4*time.Hour) {
		t.escalated24hAt = now
		out = append(out, AnomalyEvent{
			Timestamp:     now.UTC(),
			Kind:          "repeated_anomalies_24h",
			Severity:      "critical",
			Details:       fmt.Sprintf("Repeated GPS anomalies detected: %d events in 24h (%d lock losses, %d holdovers; threshold=%d). Inspect GPS antenna/sky view or 1PPS wiring.", total, losses, holdovers, t.cfg.Anomaly24hThreshold),
			Anomalies24h:  total,
			LockLosses24h: losses,
			Holdovers24h:  holdovers,
		})
	}
	return out
}

func (t *Tracker) dispatchAnomalies(events []AnomalyEvent) {
	if t.onAnomaly == nil || len(events) == 0 {
		return
	}
	for _, ev := range events {
		t.onAnomaly(ev)
	}
}

// Status returns a thread-safe snapshot for telemetry, diagnostics, and the Web UI.
func (t *Tracker) Status() Status {
	now := time.Now()
	t.mu.Lock()
	total, losses, holdovers := t.counts24hLocked(now)
	var holdLeft float64
	if t.state == StateHoldover && !t.holdoverSince.IsZero() {
		rem := time.Duration(t.cfg.HoldoverSec)*time.Second - now.Sub(t.holdoverSince)
		if rem > 0 {
			holdLeft = math.Round(rem.Seconds()*10) / 10
		}
	}
	st := Status{
		Enabled:         t.cfg.Enabled,
		State:           t.state,
		VotingAllowed:   t.cfg.Enabled && (t.state == StateLocked || t.state == StateHoldover),
		Protocol:        t.cfg.Protocol,
		ActiveProtocol:  t.activeProto,
		SerialDevice:    t.cfg.SerialDevice,
		PPSDevice:       t.cfg.PPSDevice,
		PPSActive:       t.ppsActive,
		PPSFallback:     t.ppsFallback,
		PPSSequence:     t.ppsSeq,
		PPSJitterUs:     math.Round(t.ppsJitterUs*10) / 10,
		FixValid:        t.fixValid,
		FixQuality:      t.fixQuality,
		Satellites:      t.satellites,
		HDOP:            math.Round(t.hdop*100) / 100,
		LatDeg:          t.latDeg,
		LonDeg:          t.lonDeg,
		ElevMeters:      t.elevMeters,
		VoterLat:        t.voterLat,
		VoterLon:        t.voterLon,
		VoterElev:       t.voterElev,
		AcquireStreak:   t.acquireStreak,
		AcquireRequired: t.cfg.LockAcquireSec,
		HoldoverLeftSec: holdLeft,
		TimingOffsetMs:  t.cfg.TimingOffsetMs,
		LastUTC:         t.lastUTC,
		LastPPS:         t.lastPPSAt.UTC(),
		Anomalies24h:    total,
		LockLosses24h:   losses,
		Holdovers24h:    holdovers,
		LastAnomaly:     t.lastAnomaly,
		LastAnomalyAt:   t.lastAnomalyAt,
		LastError:       t.lastError,
	}
	if t.lastPPSAt.IsZero() {
		st.LastPPS = time.Time{}
	}
	t.mu.Unlock()
	return st
}

// Manager runs the serial GPS reader, optional Linux 1PPS watcher, and 1 Hz lock evaluator.
type Manager struct {
	tracker *Tracker
	cfg     config.GPSConfig

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewManager creates a hardware GPS + 1PPS Manager.
func NewManager(cfg config.GPSConfig, onAnomaly func(AnomalyEvent)) *Manager {
	norm := normalizeGPSConfig(cfg)
	return &Manager{
		tracker: NewTracker(norm, onAnomaly),
		cfg:     norm,
	}
}

// Tracker returns the underlying GPS lock tracker & timing.GPSProvider.
func (m *Manager) Tracker() *Tracker {
	return m.tracker
}

// Status returns current GPS lock and anomaly status.
func (m *Manager) Status() Status {
	if m == nil {
		return Status{State: StateDisabled}
	}
	return m.tracker.Status()
}

// Start launches serial and optional 1PPS reader loops if cfg.Enabled is true.
func (m *Manager) Start(parent context.Context) {
	if m == nil || !m.cfg.Enabled {
		return
	}
	m.mu.Lock()
	if m.cancel != nil {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	m.cancel = cancel
	m.mu.Unlock()

	// 1 Hz lock/holdover watchdog ticker
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		tk := time.NewTicker(1 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tk.C:
				m.tracker.Tick(now)
			}
		}
	}()

	// Serial GPS reader loop (auto-reconnects every 3s if USB/UART disconnects)
	if dev := strings.TrimSpace(m.cfg.SerialDevice); dev != "" {
		m.wg.Add(1)
		go m.runSerialLoop(ctx, dev)
	} else {
		m.tracker.ReportError(time.Now(), "gps.serial_device is not configured")
	}

	// Optional Linux 1PPS watcher loop
	if ppsDev := strings.TrimSpace(m.cfg.PPSDevice); ppsDev != "" {
		m.wg.Add(1)
		go m.runPPSLoop(ctx, ppsDev)
	}
}

// Stop shuts down serial and PPS goroutines cleanly.
func (m *Manager) Stop() {
	if m == nil {
		return
	}
	m.mu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
}

func (m *Manager) runSerialLoop(ctx context.Context, dev string) {
	defer m.wg.Done()
	dec := NewProtocolDecoder(m.cfg.Protocol)
	buf := make([]byte, 512)

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		port, err := OpenSerial(dev, m.cfg.BaudRate)
		if err != nil {
			m.tracker.ReportError(time.Now(), err.Error())
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
				continue
			}
		}

		// Close port when ctx cancels so blocked Read returns promptly.
		readDone := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				_ = port.Close()
			case <-readDone:
			}
		}()

		for {
			n, rerr := port.Read(buf)
			if n > 0 {
				now := time.Now()
				dec.Feed(buf[:n], now, func(rep FixReport) {
					m.tracker.OnFix(rep)
				})
			}
			if rerr != nil {
				if ctx.Err() != nil {
					close(readDone)
					_ = port.Close()
					return
				}
				m.tracker.ReportError(time.Now(), fmt.Sprintf("serial read %s: %v", dev, rerr))
				break
			}
		}
		close(readDone)
		_ = port.Close()

		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (m *Manager) runPPSLoop(ctx context.Context, ppsDev string) {
	defer m.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		err := WatchPPS(ctx, ppsDev, func(ev PPSEvent) {
			m.tracker.OnPPS(ev)
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			m.tracker.ReportError(time.Now(), err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}
