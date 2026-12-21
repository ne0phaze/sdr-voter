package engine

import (
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/sdr"
)

// RFBaselineStep records measurements collected at one R820T gain step during Idle RF Baseline calibration.
type RFBaselineStep struct {
	GainDB         float64 `json:"gain_db"`
	WidebandDBFS   float64 `json:"wideband_dbfs"`
	ChannelDBFS    float64 `json:"channel_dbfs"`
	NoiseFloorDB   float64 `json:"noise_floor_db"`
	ADCClipPercent float64 `json:"adc_clip_pct"`
	Samples        int     `json:"samples"`
	LinearityDelta float64 `json:"linearity_delta_db,omitempty"`
}

// RFBaseline summarizes a site RF environment survey used to anchor RF gain on high-RF multi-transmitter sites.
type RFBaseline struct {
	CalibratedAt     time.Time        `json:"calibrated_at"`
	RecommendedGain  float64          `json:"recommended_gain_db"`
	MaxGainCeilingDB float64          `json:"max_gain_ceiling_db"`
	WidebandDBFS     float64          `json:"wideband_dbfs"`
	ChannelDBFS      float64          `json:"channel_dbfs"`
	ADCClipPercent   float64          `json:"adc_clip_pct"`
	SampleRateHz     int              `json:"sample_rate_hz"`
	SweptAllSteps    bool             `json:"swept_all_steps"`
	Steps            []RFBaselineStep `json:"steps,omitempty"`
	EnvironmentLabel string           `json:"environment_label"`
	Notes            string           `json:"notes"`
}

// LiveCalibStep records measurements collected at one RF gain step during a Live Signal Test.
type LiveCalibStep struct {
	GainDB         float64 `json:"gain_db"`
	QuietingDB     float64 `json:"quieting_db"`
	CarrierDBFS    float64 `json:"carrier_dbfs"`
	WidebandDBFS   float64 `json:"wideband_dbfs"`
	RSSI           uint8   `json:"rssi"`
	ADCClipPercent float64 `json:"adc_clip_pct"`
	Samples        int     `json:"samples"`
}

// LiveSignalCalibration summarizes a live keyed-TX calibration sweep that optimizes
// RF gain for weak-signal FM quieting (SNR) and sets audio_gain for clean 3.0 kHz chan_voter leveling.
type LiveSignalCalibration struct {
	CalibratedAt         time.Time       `json:"calibrated_at"`
	OptimalRFGainDB      float64         `json:"optimal_rf_gain_db"`
	MaxGainCeilingDB     float64         `json:"max_gain_ceiling_db"`
	MeasuredQuietingDB   float64         `json:"measured_quieting_db"`
	MeasuredCarrierDBFS  float64         `json:"measured_carrier_dbfs"`
	MeasuredRSSI         uint8           `json:"measured_rssi"`
	MeasuredADCClipPct   float64         `json:"measured_adc_clip_pct"`
	MeasuredCTCSSSNRDB   float64         `json:"measured_ctcss_snr_db,omitempty"`
	MeasuredAudioRMSDBFS float64         `json:"measured_audio_rms_dbfs"`
	MeasuredPeakDevKHz   float64         `json:"measured_peak_dev_khz,omitempty"`
	RecommendedAudioGain float64         `json:"recommended_audio_gain"`
	AudioSamplesUsed     int             `json:"audio_samples_used"`
	RFGainSwept          bool            `json:"rf_gain_swept"`
	Steps                []LiveCalibStep `json:"steps,omitempty"`
	Notes                string          `json:"notes"`
}

// SmartGainController manages live RTL-SDR hardware RF gain with fast anti-clipping attack,
// wideband IQ sweet-spot regulation (-20 to -14 dBFS idle), and step-up probe verification
// that automatically reverts to the prior better gain step if incrementing degrades wideband
// headroom or triggers non-linear intermodulation/overload.
type SmartGainController struct {
	mu            sync.Mutex
	mode          string // "smart_auto", "manual", "hw_agc"
	stepIdx       int
	currentGainDB float64
	maxGainDB     float64
	clipFrames    int
	lastAdjust    time.Time
	cleanSince    time.Time
	highWBSince   time.Time
	paused        bool

	// Time-aware EMA of settled wideband IQ and in-band channel level (dBFS)
	emaInit bool
	emaTime time.Time
	wbEMA   float64
	carEMA  float64

	// Step-up probe verification state
	probeActive    bool
	probeFromIdx   int
	probeDeltaGain float64
	probePrevWB    float64
	probePrevCar   float64
	probeStartedAt time.Time
	probeWBVals    []float64
	probeCarVals   []float64
	probeMaxClip   float64

	// Learned soft ceiling after a rejected step-up or idle high-wideband trim
	// to prevent hunting back into undesirable gain levels.
	hasRejectCap bool
	rejectCapIdx int
	rejectUntil  time.Time
	rejectRefWB  float64
}

// EffectiveGainMode normalizes legacy configs where GainMode may be empty.
func EffectiveGainMode(mode string, gainDB float64) string {
	switch mode {
	case "smart_auto", "manual", "hw_agc":
		return mode
	default:
		if gainDB < 0 {
			return "hw_agc"
		}
		return "manual"
	}
}

func NewSmartGainController(mode string, initGainDB, maxGainDB float64) *SmartGainController {
	effMode := EffectiveGainMode(mode, initGainDB)
	if initGainDB < 0 {
		initGainDB = 0
	}
	snapped, idx := sdr.SnapR820TGain(initGainDB)
	if maxGainDB <= 0 {
		maxGainDB = 40.2
	}
	maxSnapped, maxIdx := sdr.SnapR820TGain(maxGainDB)
	if effMode == "smart_auto" && idx > maxIdx {
		snapped = maxSnapped
		idx = maxIdx
	} else if maxSnapped < snapped {
		maxSnapped = snapped
	}
	return &SmartGainController{
		mode:          effMode,
		stepIdx:       idx,
		currentGainDB: snapped,
		maxGainDB:     maxSnapped,
	}
}

func (g *SmartGainController) Mode() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.mode
}

func (g *SmartGainController) CurrentGainDB() float64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.mode == "hw_agc" {
		return -1
	}
	return g.currentGainDB
}

func (g *SmartGainController) SetPaused(paused bool) {
	g.mu.Lock()
	g.paused = paused
	g.cleanSince = time.Time{}
	g.highWBSince = time.Time{}
	g.clipFrames = 0
	g.probeActive = false
	g.emaInit = false
	g.mu.Unlock()
}

func (g *SmartGainController) SetState(mode string, gainDB, maxGainDB float64) (float64, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mode = EffectiveGainMode(mode, gainDB)
	if gainDB >= 0 {
		snapped, idx := sdr.SnapR820TGain(gainDB)
		g.currentGainDB = snapped
		g.stepIdx = idx
	}
	if maxGainDB > 0 {
		maxSnapped, maxIdx := sdr.SnapR820TGain(maxGainDB)
		g.maxGainDB = maxSnapped
		if g.mode == "smart_auto" && g.stepIdx > maxIdx {
			g.stepIdx = maxIdx
			g.currentGainDB = maxSnapped
		} else if g.maxGainDB < g.currentGainDB {
			g.maxGainDB = g.currentGainDB
		}
	}
	g.lastAdjust = time.Now()
	g.cleanSince = time.Time{}
	g.highWBSince = time.Time{}
	g.clipFrames = 0
	g.probeActive = false
	g.hasRejectCap = false
	g.emaInit = false
	return g.currentGainDB, g.mode
}

const (
	// Fast anti-clip protection (active whether squelch is open or closed).
	// Cooldowns strictly exceed rtl_tcp's worst-case ~546 ms USB transfer block so
	// Smart Auto never double-steps down on stale pre-change IQ buffers.
	smartSevereClipPct      = 5.0
	smartSevereCarrierDBFS  = -0.5
	smartSeverePersistCount = 2 // 40 ms: ignores single-frame RF/tuner transients
	smartMildClipPct        = 0.5
	smartMildWidebandDBFS   = -6.0
	smartMildCarrierDBFS    = -1.5
	smartMildPersistCount   = 3 // 60 ms
	smartSevereAttackCD     = 750 * time.Millisecond
	smartMildAttackCD       = 1000 * time.Millisecond

	// Idle wideband IQ sweet-spot regulation (-20 to -14 dBFS gives strong sensitivity
	// above the ~-42 dBFS 8-bit quantization floor while preserving 14-20 dB overload headroom).
	smartIdleHighWBDBFS    = -14.0
	smartIdleHighPersist   = 1500 * time.Millisecond
	smartIdleTrimCD        = 1500 * time.Millisecond
	smartRecoverWBMaxDBFS  = -20.0
	smartRecoverCarMaxDBFS = -18.0
	smartRecoveryWait      = 6 * time.Second
	smartRecoveryStepWait  = 2500 * time.Millisecond

	// Step-up probe verification (waits well past rtl_tcp's ~546 ms USB block @ 240 kSPS
	// and uses median sampling to ignore 1-frame R820T tuner-switch drop-out glitches).
	smartProbeSettleWait    = 1200 * time.Millisecond
	smartProbeEvalDuration  = 500 * time.Millisecond
	smartProbeMaxWBDBFS     = -15.5
	smartProbeIMDExcessWBDB = 2.5
	smartProbeIMDExcessCar  = 3.5
	smartProbeRejectHold    = 60 * time.Second
	smartProbeRejectRelease = 3.0
)

func (g *SmartGainController) setRejectCap(capIdx int, now time.Time, refWB float64) {
	if capIdx < 0 {
		capIdx = 0
	}
	g.hasRejectCap = true
	g.rejectCapIdx = capIdx
	g.rejectUntil = now.Add(smartProbeRejectHold)
	g.rejectRefWB = refWB
}

// Update evaluates one 20 ms telemetry frame and returns (newGainDB, true) when hardware gain
// should be stepped down (anti-clip / high-wideband trim), verified after a step-up (reverted
// if wideband headroom or linearity degraded), or gently stepped up into the wideband sweet spot.
func (g *SmartGainController) Update(now time.Time, adcClipPct, widebandDBFS, carrierDBFS float64, squelchOpen bool) (float64, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.mode != "smart_auto" || g.paused {
		return g.currentGainDB, false
	}

	// 1. Fast anti-clip / severe overload protection (always active, even while squelch is open).
	severeClip := adcClipPct >= smartSevereClipPct || carrierDBFS > smartSevereCarrierDBFS
	mildOverload := adcClipPct >= smartMildClipPct || widebandDBFS > smartMildWidebandDBFS || carrierDBFS > smartMildCarrierDBFS

	if severeClip || mildOverload {
		g.cleanSince = time.Time{}
		g.highWBSince = time.Time{}
		g.clipFrames++
		needFrames := smartMildPersistCount
		if severeClip {
			needFrames = smartSeverePersistCount
		}
		if g.clipFrames < needFrames {
			return g.currentGainDB, false
		}
		cooldown := smartMildAttackCD
		if severeClip {
			cooldown = smartSevereAttackCD
		}
		if g.stepIdx <= 0 || (!g.lastAdjust.IsZero() && now.Sub(g.lastAdjust) < cooldown) {
			return g.currentGainDB, false
		}
		if g.probeActive {
			targetIdx := g.probeFromIdx
			if severeClip && targetIdx > 0 {
				targetIdx--
			}
			g.setRejectCap(g.probeFromIdx, now, g.probePrevWB)
			g.probeActive = false
			g.stepIdx = targetIdx
			g.currentGainDB = sdr.R820TGainSteps[g.stepIdx]
			g.lastAdjust = now
			g.clipFrames = 0
			g.emaInit = false
			return g.currentGainDB, true
		}
		drop := 1
		if severeClip {
			drop = 2
		}
		g.stepIdx -= drop
		if g.stepIdx < 0 {
			g.stepIdx = 0
		}
		g.currentGainDB = sdr.R820TGainSteps[g.stepIdx]
		g.lastAdjust = now
		g.clipFrames = 0
		g.emaInit = false
		return g.currentGainDB, true
	}
	g.clipFrames = 0

	// 2. If a step-up probe is active, wait for USB pipeline settle and evaluate whether
	// the higher gain kept clean wideband headroom and linear RF response; otherwise revert.
	if g.probeActive {
		if squelchOpen {
			// A live transmission started during the probe — cancel without penalizing.
			g.probeActive = false
			g.cleanSince = time.Time{}
			return g.currentGainDB, false
		}
		elapsed := now.Sub(g.probeStartedAt)
		if elapsed < smartProbeSettleWait {
			return g.currentGainDB, false
		}
		g.probeWBVals = append(g.probeWBVals, widebandDBFS)
		g.probeCarVals = append(g.probeCarVals, carrierDBFS)
		if adcClipPct > g.probeMaxClip {
			g.probeMaxClip = adcClipPct
		}
		if elapsed < smartProbeSettleWait+smartProbeEvalDuration {
			return g.currentGainDB, false
		}

		avgWB := medianFloat64(g.probeWBVals)
		avgCar := medianFloat64(g.probeCarVals)
		deltaWB := avgWB - g.probePrevWB
		deltaCar := avgCar - g.probePrevCar

		overshotWB := avgWB > smartProbeMaxWBDBFS
		clipIntroduced := g.probeMaxClip >= 0.05
		nonLinearWB := deltaWB > g.probeDeltaGain+smartProbeIMDExcessWBDB
		nonLinearCar := avgCar > -45.0 && deltaCar > g.probeDeltaGain+smartProbeIMDExcessCar

		g.probeActive = false
		if overshotWB || clipIntroduced || nonLinearWB || nonLinearCar {
			// Stepping up degraded wideband headroom or caused IMD/clipping — revert to prior better step!
			g.stepIdx = g.probeFromIdx
			g.currentGainDB = sdr.R820TGainSteps[g.stepIdx]
			g.lastAdjust = now
			g.cleanSince = time.Time{}
			g.highWBSince = time.Time{}
			g.emaInit = false
			g.setRejectCap(g.probeFromIdx, now, g.probePrevWB)
			return g.currentGainDB, true
		}

		// Step-up stayed clean, linear, and inside the target wideband window.
		g.wbEMA = avgWB
		g.carEMA = avgCar
		g.emaTime = now
		g.emaInit = true
		g.lastAdjust = now
		return g.currentGainDB, false
	}

	// 3. Wait for USB/rtl_tcp latency to settle after any gain adjustment before sampling EMA.
	if !g.lastAdjust.IsZero() && now.Sub(g.lastAdjust) < smartProbeSettleWait {
		return g.currentGainDB, false
	}

	// 4. Update time-aware smoothed wideband IQ and channel level.
	if !g.emaInit {
		g.wbEMA = widebandDBFS
		g.carEMA = carrierDBFS
		g.emaTime = now
		g.emaInit = true
	} else {
		dt := now.Sub(g.emaTime).Seconds()
		alpha := 0.20
		if dt > 0 {
			alpha = 1.0 - math.Exp(-dt/0.15)
			if alpha < 0.12 {
				alpha = 0.12
			} else if alpha > 1.0 {
				alpha = 1.0
			}
		}
		g.wbEMA += alpha * (widebandDBFS - g.wbEMA)
		g.carEMA += alpha * (carrierDBFS - g.carEMA)
		g.emaTime = now
	}

	// 5. Idle high-wideband trim: if idle wideband IQ stays above -14 dBFS (e.g. site started
	// at excessive gain or ambient RF rose), step down smoothly into the sweet spot.
	if !squelchOpen && g.wbEMA > smartIdleHighWBDBFS {
		g.cleanSince = time.Time{}
		if g.highWBSince.IsZero() {
			g.highWBSince = now
			return g.currentGainDB, false
		}
		if now.Sub(g.highWBSince) >= smartIdleHighPersist && g.stepIdx > 0 && (g.lastAdjust.IsZero() || now.Sub(g.lastAdjust) >= smartIdleTrimCD) {
			prevIdx := g.stepIdx
			g.stepIdx--
			stepDelta := sdr.R820TGainSteps[prevIdx] - sdr.R820TGainSteps[g.stepIdx]
			g.currentGainDB = sdr.R820TGainSteps[g.stepIdx]
			g.lastAdjust = now
			g.highWBSince = time.Time{}
			g.emaInit = false
			g.setRejectCap(g.stepIdx, now, g.wbEMA-stepDelta)
			return g.currentGainDB, true
		}
		return g.currentGainDB, false
	}
	g.highWBSince = time.Time{}

	// 6. Release learned soft ceiling once hold expires or ambient wideband drops noticeably.
	if g.hasRejectCap {
		if now.After(g.rejectUntil) || (!squelchOpen && g.wbEMA <= g.rejectRefWB-smartProbeRejectRelease) {
			g.hasRejectCap = false
		}
	}

	// 7. Controlled step-up when squelch is closed and wideband IQ has ample headroom
	// below the target sweet spot (< -20 dBFS), armed with post-step verification.
	if !squelchOpen && adcClipPct == 0 && widebandDBFS < smartRecoverWBMaxDBFS && g.wbEMA < smartRecoverWBMaxDBFS && g.carEMA < smartRecoverCarMaxDBFS {
		if g.cleanSince.IsZero() {
			g.cleanSince = now
			return g.currentGainDB, false
		}
		if now.Sub(g.cleanSince) >= smartRecoveryWait && (g.lastAdjust.IsZero() || now.Sub(g.lastAdjust) >= smartRecoveryStepWait) {
			nextIdx := g.stepIdx + 1
			underSoftCap := !g.hasRejectCap || nextIdx <= g.rejectCapIdx
			if nextIdx < len(sdr.R820TGainSteps) && sdr.R820TGainSteps[nextIdx] <= g.maxGainDB && underSoftCap {
				fromIdx := g.stepIdx
				g.stepIdx = nextIdx
				g.currentGainDB = sdr.R820TGainSteps[g.stepIdx]
				g.lastAdjust = now
				g.probeActive = true
				g.probeFromIdx = fromIdx
				g.probeDeltaGain = sdr.R820TGainSteps[nextIdx] - sdr.R820TGainSteps[fromIdx]
				g.probePrevWB = g.wbEMA
				g.probePrevCar = g.carEMA
				g.probeStartedAt = now
				g.probeWBVals = g.probeWBVals[:0]
				g.probeCarVals = g.probeCarVals[:0]
				g.probeMaxClip = 0
				return g.currentGainDB, true
			}
		}
	} else {
		g.cleanSince = time.Time{}
	}
	return g.currentGainDB, false
}

func medianFloat64(vals []float64) float64 {
	if len(vals) == 0 {
		return -120.0
	}
	cp := make([]float64, len(vals))
	copy(cp, vals)
	sort.Float64s(cp)
	return cp[len(cp)/2]
}

func classifyRFEnvironment(recGainDB, widebandDBFS, maxClip float64) (label, notes string) {
	if recGainDB <= 0.0 && (maxClip >= 0.05 || widebandDBFS > -12.0) {
		return "Overloaded RF Environment", fmt.Sprintf("0 dB minimum gain still measures %.1f dBFS wideband (%.1f%% ADC clip) — add an inline bandpass cavity/filter or 10 dB attenuator.", widebandDBFS, maxClip)
	}
	switch {
	case recGainDB <= 8.7:
		return "High Ambient RF Environment", "High ambient RF level — low baseline gain reduces intermodulation and receiver desensing; Smart Auto protects against nearby transmitters."
	case recGainDB <= 19.7:
		return "Elevated Ambient RF Environment", "Strong ambient RF level — baseline set with ~15 dB headroom below ADC clipping."
	case recGainDB <= 29.7:
		return "Moderate RF Environment", "Clean baseline with adequate ADC headroom; Smart Auto will step down automatically on nearby strong signals."
	default:
		return "Low-Noise RF Environment", "Low ambient RF noise — high sensitivity baseline with 0% ADC clipping."
	}
}
