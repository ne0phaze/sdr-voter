package dsp

import (
	"math"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

// SquelchInput provides per-frame RF carrier, discriminator noise, sub-frame peak noise,
// post-HPF voice-band RMS (for clean-room BEW), and CTCSS detection state.
type SquelchInput struct {
	CarrierDBFS   float64
	NoisePowerDB  float64
	MaxSubNoiseDB float64 // Worst 5 ms sub-frame noise power inside the 20 ms frame (0 = use NoisePowerDB)
	HasSubNoise   bool
	VoiceRMS      float64 // 300-3400 Hz voice RMS for speech-gated RSSI hold (BEW)
	CTCSS         CTCSSResult
}

// SquelchState holds per-frame carrier, FM quieting ("squaly"), CTCSS, and RSSI state.
type SquelchState struct {
	CarrierPresent      bool
	CarrierDBFS         float64
	NoiseFloorDB        float64
	NoisePowerDB        float64
	QuietingDB          float64
	RawQuietingDB       float64
	RawClean            bool
	SquelchOpen         bool
	FastUnkey           bool
	RSSIHeld            bool
	RSSI                uint8
	DigitalModeDetected bool
	DigitalModeType     string
	DigitalConfidence   float64
	DigitalGated        bool
}

// Squelch implements combined RF carrier, FM out-of-band noise quieting ("squaly"),
// dual-timescale fast-unkey COR closure, clean-room speech-gated RSSI hold (BEW),
// and CTCSS squelch gating with attack/hang hysteresis and calibrated VOTER RSSI (0-255).
type Squelch struct {
	cfg config.SquelchConfig

	carrierOpen  bool
	squelchOpen  bool
	noiseFloorDB float64
	noiseInit    bool

	attackFrames int
	hangFrames   int
	attackCount  int
	hangCount    int

	smoothCarrierDB float64
	smoothNoiseDB   float64
	smoothInit      bool

	// Dual-timescale ~60 ms quieting history for instant-unkey COR closure on strong signals.
	quietHist       [3]float64
	quietHistPos    int
	quietHistCount  int
	noisyUnkeyCount int

	// Dedicated RSSI noise estimator with key-up fast-seed and speech-gated BEW hold.
	rssiNoiseDB float64
	rssiInit    bool
	bewHist     [3]float64
	bewCooldown int
}

func NewSquelch(cfg config.SquelchConfig) *Squelch {
	attackFrames := (cfg.AttackMs + 19) / 20
	if attackFrames < 1 {
		attackFrames = 1
	}
	hangFrames := (cfg.HangMs + 19) / 20
	if hangFrames < 1 {
		hangFrames = 1
	}
	return &Squelch{
		cfg:          cfg,
		noiseFloorDB: -2.0, // Reasonable initial FM discriminator out-of-band noise floor
		attackFrames: attackFrames,
		hangFrames:   hangFrames,
	}
}

// ResetNoiseFloor clears the auto-tracked discriminator noise floor and smoothing state
// (e.g. right after an RF gain step change so gain-switching spikes don't skew quieting/squelch).
func (s *Squelch) ResetNoiseFloor() {
	s.noiseInit = false
	s.smoothInit = false
	s.rssiInit = false
	s.quietHistCount = 0
	s.quietHistPos = 0
	s.noisyUnkeyCount = 0
	s.bewCooldown = 0
	s.noiseFloorDB = -2.0
}

// UpdateThresholds hot-updates carrier/quieting/hang thresholds without resetting noise floor tracking.
func (s *Squelch) UpdateThresholds(cfg config.SquelchConfig) {
	s.cfg.CarrierOpenDBFS = cfg.CarrierOpenDBFS
	s.cfg.CarrierCloseDBFS = cfg.CarrierCloseDBFS
	s.cfg.QuietingOpenDB = cfg.QuietingOpenDB
	s.cfg.QuietingCloseDB = cfg.QuietingCloseDB
	s.cfg.QuietingMaxDB = cfg.QuietingMaxDB
	if cfg.HangMs > 0 {
		s.cfg.HangMs = cfg.HangMs
		hf := (cfg.HangMs + 19) / 20
		if hf < 1 {
			hf = 1
		}
		s.hangFrames = hf
	}
}

// Update advances squelch state by one 20 ms frame (convenience wrapper without sub-frame/BEW inputs).
func (s *Squelch) Update(carrierDBFS, noisePowerDB float64, ctcss CTCSSResult) SquelchState {
	return s.UpdateDetailed(SquelchInput{
		CarrierDBFS:   carrierDBFS,
		NoisePowerDB:  noisePowerDB,
		MaxSubNoiseDB: noisePowerDB,
		HasSubNoise:   false,
		VoiceRMS:      0,
		CTCSS:         ctcss,
	})
}

// UpdateDetailed advances squelch and RSSI state by one 20 ms frame using sub-frame noise peaks
// (for dual-timescale fast unkey) and post-HPF voice energy (for speech-gated BEW RSSI hold).
func (s *Squelch) UpdateDetailed(in SquelchInput) SquelchState {
	carrierDBFS := in.CarrierDBFS
	noisePowerDB := in.NoisePowerDB
	maxSubNoiseDB := noisePowerDB
	if in.HasSubNoise && in.MaxSubNoiseDB > maxSubNoiseDB {
		maxSubNoiseDB = in.MaxSubNoiseDB
	}

	// Capture prior smoothed carrier before updating so we can distinguish a genuine
	// RF carrier drop (real unkey) from brief FM voice splatter on a solidly keyed 5W HT.
	prevCarrierDB := carrierDBFS
	if s.smoothInit {
		prevCarrierDB = s.smoothCarrierDB
	}

	// Light exponential smoothing (tau ~ 40 ms) to suppress single-frame jitter.
	if !s.smoothInit {
		s.smoothCarrierDB = carrierDBFS
		s.smoothNoiseDB = noisePowerDB
		s.smoothInit = true
	} else {
		s.smoothCarrierDB = 0.6*s.smoothCarrierDB + 0.4*carrierDBFS
		s.smoothNoiseDB = 0.6*s.smoothNoiseDB + 0.4*noisePowerDB
	}

	// Track unsquelched FM discriminator noise floor automatically.
	// Unsquelched FM noise produces the highest out-of-band discriminator power,
	// so tracking the upper envelope captures true open-noise baseline quickly.
	if s.cfg.NoiseRefAuto {
		if !s.noiseInit {
			// Seed at the measured noise power unless we started directly on a quieted
			// carrier, in which case use a nominal unsquelched floor (-4.5 dB).
			s.noiseFloorDB = math.Max(s.smoothNoiseDB, -4.5)
			s.noiseInit = true
		} else if s.smoothNoiseDB > s.noiseFloorDB {
			// Fast rise to lock onto unsquelched noise floor immediately.
			s.noiseFloorDB = 0.75*s.noiseFloorDB + 0.25*s.smoothNoiseDB
		} else if !s.squelchOpen && (!s.carrierOpen || (s.noiseFloorDB-s.smoothNoiseDB) < s.cfg.QuietingCloseDB) {
			// Gentle downward drift whenever squelch is closed and channel is unquieted
			// (even if RF noise floor sits above carrier_open_dbfs).
			s.noiseFloorDB = 0.995*s.noiseFloorDB + 0.005*s.smoothNoiseDB
		}
	}

	quietingDB := s.noiseFloorDB - s.smoothNoiseDB
	if quietingDB < 0 {
		quietingDB = 0
	}
	rawQuietingDB := s.noiseFloorDB - noisePowerDB
	if rawQuietingDB < 0 {
		rawQuietingDB = 0
	}
	subQuietingDB := s.noiseFloorDB - maxSubNoiseDB
	if subQuietingDB < 0 {
		subQuietingDB = 0
	}
	carrierDropped := (prevCarrierDB-carrierDBFS) >= 3.5 || carrierDBFS < s.cfg.CarrierCloseDBFS
	rawClean := rawQuietingDB >= s.cfg.QuietingCloseDB
	if carrierDropped {
		rawClean = rawClean && subQuietingDB >= s.cfg.QuietingCloseDB
	}
	if s.cfg.Mode == "carrier" {
		rawClean = carrierDBFS >= s.cfg.CarrierCloseDBFS
	}

	// Carrier presence with hysteresis.
	if s.carrierOpen {
		if s.smoothCarrierDB < s.cfg.CarrierCloseDBFS {
			s.carrierOpen = false
		}
	} else {
		if s.smoothCarrierDB >= s.cfg.CarrierOpenDBFS {
			s.carrierOpen = true
		}
	}

	// Evaluate raw trigger condition depending on squelch mode.
	var openCond, holdCond bool
	switch s.cfg.Mode {
	case "carrier":
		openCond = s.carrierOpen
		holdCond = s.carrierOpen
	case "noise":
		openCond = s.carrierOpen && quietingDB >= s.cfg.QuietingOpenDB
		holdCond = s.carrierOpen && quietingDB >= s.cfg.QuietingCloseDB
	case "ctcss":
		openCond = s.carrierOpen && quietingDB >= s.cfg.QuietingOpenDB && in.CTCSS.Matched
		holdCond = s.carrierOpen && quietingDB >= s.cfg.QuietingCloseDB && in.CTCSS.Matched
	default:
		openCond = s.carrierOpen && quietingDB >= s.cfg.QuietingOpenDB
		holdCond = s.carrierOpen && quietingDB >= s.cfg.QuietingCloseDB
	}

	// Read quieting from ~60 ms ago (3 frames back) before updating the history ring.
	priorQuietDB := s.quietHist[s.quietHistPos]
	wasOpen := s.squelchOpen
	fastUnkeyed := false

	// Attack / hang state machine with dual-timescale fast unkey for strong signals.
	if !s.squelchOpen {
		if openCond {
			s.attackCount++
			if s.attackCount >= s.attackFrames {
				s.squelchOpen = true
				s.hangCount = s.hangFrames
				s.attackCount = 0
			}
		} else {
			s.attackCount = 0
		}
	} else {
		// Dual-timescale ("two-stage") closure:
		// If the signal was strongly quieted ~60 ms ago and unkeys cleanly, close COR
		// immediately instead of holding COR for the full mobile-flutter hang window.
		// Guard against false unkeys during loud speech splatter on a solidly keyed 5W HT:
		//   - If RF carrier dropped sharply (>= 3.5 dB or below CarrierClose), close on frame 1 (0 ms).
		//   - If carrier stayed steady (e.g. loud speech peak splashing >5.8 kHz), require 2 full
		//     consecutive 20 ms noisy frames (40 ms, still well inside the 80 ms STE mute window).
		minStrong := s.cfg.FastUnkeyMinDB
		if minStrong <= 0 {
			minStrong = 16.0
		}
		if rawQuietingDB < s.cfg.QuietingCloseDB {
			s.noisyUnkeyCount++
		} else {
			s.noisyUnkeyCount = 0
		}
		confirmFastUnkey := (carrierDropped && subQuietingDB < s.cfg.QuietingCloseDB) || s.noisyUnkeyCount >= 2
		if s.cfg.FastUnkey && s.cfg.Mode != "carrier" && s.quietHistCount >= len(s.quietHist) &&
			priorQuietDB >= minStrong && confirmFastUnkey {
			s.squelchOpen = false
			s.hangCount = 0
			s.noisyUnkeyCount = 0
			s.smoothNoiseDB = noisePowerDB
			quietingDB = rawQuietingDB
			fastUnkeyed = true
		} else if holdCond {
			s.hangCount = s.hangFrames
		} else {
			s.hangCount--
			if s.hangCount <= 0 {
				s.squelchOpen = false
				s.hangCount = 0
				s.noisyUnkeyCount = 0
			}
		}
	}

	// Update 60 ms quieting history ring.
	s.quietHist[s.quietHistPos] = rawQuietingDB
	s.quietHistPos = (s.quietHistPos + 1) % len(s.quietHist)
	if s.quietHistCount < len(s.quietHist) {
		s.quietHistCount++
	}

	// Update dedicated RSSI noise estimator:
	// - Fast-seed on closed -> open transition so frame #1 reports true full signal quality
	//   instead of being dragged down by prior open-squelch noise.
	// - Clean-room BEW (speech-gated hold): when active voice modulation could splash
	//   high-frequency harmonics into the noise band, hold the pre-speech clean estimate
	//   against upward (noisier) spikes while still allowing genuine quieting improvements.
	rssiHeld := false
	if s.squelchOpen {
		if !wasOpen || !s.rssiInit {
			s.rssiNoiseDB = noisePowerDB
			s.bewHist = [3]float64{noisePowerDB, noisePowerDB, noisePowerDB}
			s.bewCooldown = 0
			s.rssiInit = true
		} else {
			bewThresh := bewVoiceThreshold(s.cfg.RSSIBewMode)
			voiceActive := bewThresh > 0 && in.VoiceRMS > bewThresh
			if voiceActive {
				// Rewind to pre-contamination lookback only if it is cleaner than current estimate.
				if s.bewHist[0] < s.rssiNoiseDB {
					s.rssiNoiseDB = s.bewHist[0]
				}
				// Allow genuine quieting improvement (lower noise) even during continuous speech/tone.
				if noisePowerDB < s.rssiNoiseDB {
					s.rssiNoiseDB = 0.65*s.rssiNoiseDB + 0.35*noisePowerDB
				}
				s.bewCooldown = 3
				rssiHeld = true
			} else if s.bewCooldown > 0 {
				s.bewCooldown--
				if noisePowerDB < s.rssiNoiseDB {
					s.rssiNoiseDB = 0.65*s.rssiNoiseDB + 0.35*noisePowerDB
				}
				rssiHeld = true
			} else {
				s.rssiNoiseDB = 0.65*s.rssiNoiseDB + 0.35*noisePowerDB
				s.bewHist[0] = s.bewHist[1]
				s.bewHist[1] = s.bewHist[2]
				s.bewHist[2] = s.rssiNoiseDB
			}
		}
	} else {
		s.rssiInit = false
		s.bewCooldown = 0
	}

	// Map signal quality ("squaly") to VOTER RSSI [0..255].
	var rssi uint8
	if s.squelchOpen {
		rssiQuietingDB := s.noiseFloorDB - s.rssiNoiseDB
		if rssiQuietingDB < 0 {
			rssiQuietingDB = 0
		}
		if s.cfg.Mode == "carrier" {
			// Map carrier power over a 40 dB dynamic range above carrier_close_dbfs.
			norm := clamp01((s.smoothCarrierDB - s.cfg.CarrierCloseDBFS) / 40.0)
			rssi = scaleRSSI(norm)
		} else if s.cfg.RSSICurve == "rtcm_compat" {
			rssi = mapRTCMCompatRSSI(rssiQuietingDB)
		} else {
			span := s.cfg.QuietingMaxDB - s.cfg.QuietingCloseDB
			if span < 1.0 {
				span = 20.0
			}
			norm := clamp01((rssiQuietingDB - s.cfg.QuietingCloseDB) / span)
			rssi = scaleRSSI(norm)
		}
	}

	return SquelchState{
		CarrierPresent: s.carrierOpen,
		CarrierDBFS:    s.smoothCarrierDB,
		NoiseFloorDB:   s.noiseFloorDB,
		NoisePowerDB:   s.smoothNoiseDB,
		QuietingDB:     quietingDB,
		RawQuietingDB:  rawQuietingDB,
		RawClean:       rawClean,
		SquelchOpen:    s.squelchOpen,
		FastUnkey:      fastUnkeyed,
		RSSIHeld:       rssiHeld,
		RSSI:           rssi,
	}
}

func bewVoiceThreshold(mode string) float64 {
	switch mode {
	case "normal":
		return 0.14
	case "sensitive":
		return 0.07
	default:
		return 0 // "off" or empty
	}
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func scaleRSSI(norm float64) uint8 {
	val := int(math.Round(1.0 + norm*254.0))
	if val < 1 {
		val = 1
	}
	if val > 255 {
		val = 255
	}
	return uint8(val)
}

// mapRTCMCompatRSSI maps FM quieting (dB) onto an RTCM-compatible piecewise hybrid curve:
//   - High-resolution linear scale (RSSI 56..255) for strong/quieted signals (noise amp < 200/1023)
//   - Expanded logarithmic scale (RSSI 1..55) for weak/noisy signals (noise amp 200..1023)
//
// This aligns multi-site voting behavior when sdr-voter operates alongside hardware RTCM boards.
func mapRTCMCompatRSSI(quietingDB float64) uint8 {
	if quietingDB <= 0 {
		return 1
	}
	// Convert noise power reduction (dB) to normalized noise voltage amplitude on [0..1023].
	noiseAmp := 1023.0 * math.Pow(10.0, -quietingDB/20.0)
	if noiseAmp < 0 {
		noiseAmp = 0
	}
	if noiseAmp > 1023.0 {
		noiseAmp = 1023.0
	}

	var val float64
	if noiseAmp < 200.0 {
		val = 255.0 - noiseAmp
	} else {
		// Smooth logarithmic tail mapping [200..1023] -> [55..1]
		frac := math.Log2(noiseAmp/200.0) / math.Log2(1023.0/200.0)
		val = 55.0 * (1.0 - frac)
	}
	iv := int(math.Round(val))
	if iv < 1 {
		iv = 1
	}
	if iv > 255 {
		iv = 255
	}
	return uint8(iv)
}
