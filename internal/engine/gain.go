package engine

import (
	"fmt"
	"sync"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/sdr"
)

// RFBaseline summarizes a site RF environment survey used to anchor RF gain on high-RF multi-transmitter sites.
type RFBaseline struct {
	CalibratedAt     time.Time `json:"calibrated_at"`
	RecommendedGain  float64   `json:"recommended_gain_db"`
	MaxGainCeilingDB float64   `json:"max_gain_ceiling_db"`
	WidebandDBFS     float64   `json:"wideband_dbfs"`
	ChannelDBFS      float64   `json:"channel_dbfs"`
	ADCClipPercent   float64   `json:"adc_clip_pct"`
	SampleRateHz     int       `json:"sample_rate_hz"`
	EnvironmentLabel string    `json:"environment_label"`
	Notes            string    `json:"notes"`
}

// LiveSignalCalibration summarizes a live keyed-TX calibration sweep that optimizes
// RF gain for weak-signal FM quieting (SNR) and sets audio_gain for clean 3.5 kHz leveling.
type LiveSignalCalibration struct {
	CalibratedAt         time.Time `json:"calibrated_at"`
	OptimalRFGainDB      float64   `json:"optimal_rf_gain_db"`
	MaxGainCeilingDB     float64   `json:"max_gain_ceiling_db"`
	MeasuredQuietingDB   float64   `json:"measured_quieting_db"`
	MeasuredCarrierDBFS  float64   `json:"measured_carrier_dbfs"`
	MeasuredRSSI         uint8     `json:"measured_rssi"`
	MeasuredADCClipPct   float64   `json:"measured_adc_clip_pct"`
	MeasuredAudioRMSDBFS float64   `json:"measured_audio_rms_dbfs"`
	RecommendedAudioGain float64   `json:"recommended_audio_gain"`
	AudioSamplesUsed     int       `json:"audio_samples_used"`
	Notes                string    `json:"notes"`
}

// SmartGainController manages live RTL-SDR hardware RF gain with anti-clipping attack
// and controlled post-overload recovery so weak distant stations (e.g. 5W portable at 25 miles)
// maintain sensitivity while nearby strong signals are prevented from saturating the 8-bit ADC.
type SmartGainController struct {
	mu            sync.Mutex
	mode          string // "smart_auto", "manual", "hw_agc"
	stepIdx       int
	currentGainDB float64
	maxGainDB     float64
	clipFrames    int
	lastAdjust    time.Time
	cleanSince    time.Time
	paused        bool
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
	if maxGainDB < snapped {
		maxGainDB = snapped
	}
	maxSnapped, _ := sdr.SnapR820TGain(maxGainDB)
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
		maxSnapped, _ := sdr.SnapR820TGain(maxGainDB)
		g.maxGainDB = maxSnapped
		if g.maxGainDB < g.currentGainDB {
			g.maxGainDB = g.currentGainDB
		}
	}
	g.lastAdjust = time.Now()
	g.cleanSince = time.Time{}
	return g.currentGainDB, g.mode
}

// Update evaluates one 20 ms telemetry frame and returns (newGainDB, true) when hardware gain
// should be stepped down (fast anti-clip) or gently restored (slow non-pumping recovery).
func (g *SmartGainController) Update(now time.Time, adcClipPct, widebandDBFS, carrierDBFS float64, squelchOpen bool) (float64, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.mode != "smart_auto" || g.paused {
		return g.currentGainDB, false
	}

	const (
		attackCooldown   = 350 * time.Millisecond
		mildPersistCount = 3 // Require 3 consecutive frames (~60 ms) of mild overload before cutting gain
		recoveryWait     = 6 * time.Second
		recoveryStepWait = 2500 * time.Millisecond
	)

	severeClip := adcClipPct >= 10.0 || carrierDBFS > 0.0
	mildOverload := adcClipPct >= 1.0 || widebandDBFS > -3.5 || carrierDBFS > -1.0

	if severeClip || mildOverload {
		g.cleanSince = time.Time{}
		g.clipFrames++
		if !severeClip && g.clipFrames < mildPersistCount {
			return g.currentGainDB, false
		}
		if g.stepIdx <= 0 || now.Sub(g.lastAdjust) < attackCooldown {
			return g.currentGainDB, false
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
		return g.currentGainDB, true
	}
	g.clipFrames = 0

	// Controlled non-pumping recovery when squelch is closed and ADC has clean headroom.
	// Uses -10 dBFS wideband threshold (rather than -22 dBFS) so high-RF repeater sites can
	// smoothly return to weak-signal baseline gain (e.g. 36.4–40.2 dB) after a local TX clears.
	if !squelchOpen && adcClipPct == 0 && widebandDBFS < -10.0 && carrierDBFS < -10.0 {
		if g.cleanSince.IsZero() {
			g.cleanSince = now
			return g.currentGainDB, false
		}
		if now.Sub(g.cleanSince) >= recoveryWait && now.Sub(g.lastAdjust) >= recoveryStepWait {
			if g.stepIdx+1 < len(sdr.R820TGainSteps) && sdr.R820TGainSteps[g.stepIdx+1] <= g.maxGainDB {
				g.stepIdx++
				g.currentGainDB = sdr.R820TGainSteps[g.stepIdx]
				g.lastAdjust = now
				return g.currentGainDB, true
			}
		}
	} else {
		g.cleanSince = time.Time{}
	}
	return g.currentGainDB, false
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
