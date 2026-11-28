package dsp

import (
	"math"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

// SquelchState holds per-frame carrier, FM quieting ("squaly"), CTCSS, and RSSI state.
type SquelchState struct {
	CarrierPresent bool
	CarrierDBFS    float64
	NoiseFloorDB   float64
	NoisePowerDB   float64
	QuietingDB     float64
	RawQuietingDB  float64
	RawClean       bool
	SquelchOpen    bool
	RSSI           uint8
}

// Squelch implements combined RF carrier, FM out-of-band noise quieting ("squaly"),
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
	s.noiseFloorDB = -2.0
}

// Update advances squelch state by one 20 ms frame.
func (s *Squelch) Update(carrierDBFS, noisePowerDB float64, ctcss CTCSSResult) SquelchState {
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
			// carrier (below -10 dB), in which case use the nominal unsquelched floor (-4.5 dB).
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
	rawClean := rawQuietingDB >= s.cfg.QuietingCloseDB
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
		openCond = s.carrierOpen && quietingDB >= s.cfg.QuietingOpenDB && ctcss.Matched
		holdCond = s.carrierOpen && quietingDB >= s.cfg.QuietingCloseDB && ctcss.Matched
	default:
		openCond = s.carrierOpen && quietingDB >= s.cfg.QuietingOpenDB
		holdCond = s.carrierOpen && quietingDB >= s.cfg.QuietingCloseDB
	}

	// Attack / hang state machine.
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
		if holdCond {
			s.hangCount = s.hangFrames
		} else {
			s.hangCount--
			if s.hangCount <= 0 {
				s.squelchOpen = false
				s.hangCount = 0
			}
		}
	}

	// Map signal quality ("squaly") to VOTER RSSI [0..255].
	var rssi uint8
	if s.squelchOpen {
		var norm float64
		if s.cfg.Mode == "carrier" {
			// Map carrier power over a 40 dB dynamic range above carrier_close_dbfs.
			norm = (s.smoothCarrierDB - s.cfg.CarrierCloseDBFS) / 40.0
		} else {
			span := s.cfg.QuietingMaxDB - s.cfg.QuietingCloseDB
			if span < 1.0 {
				span = 20.0
			}
			norm = (quietingDB - s.cfg.QuietingCloseDB) / span
		}
		if norm < 0 {
			norm = 0
		}
		if norm > 1 {
			norm = 1
		}
		val := int(math.Round(1.0 + norm*254.0))
		if val < 1 {
			val = 1
		}
		if val > 255 {
			val = 255
		}
		rssi = uint8(val)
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
		RSSI:           rssi,
	}
}
