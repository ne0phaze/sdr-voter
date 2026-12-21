package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"runtime"
	"sync"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/audio"
	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/dsp"
	"github.com/ne0phaze/sdr-voter/internal/gps"
	"github.com/ne0phaze/sdr-voter/internal/sdr"
	"github.com/ne0phaze/sdr-voter/internal/telemetry"
	"github.com/ne0phaze/sdr-voter/internal/timing"
	"github.com/ne0phaze/sdr-voter/internal/voter"
)

// StateSnapshot summarizes engine lifecycle, active config, voter state, and recording status.
type StateSnapshot struct {
	Version           string                 `json:"version"`
	OS                string                 `json:"os"`
	Arch              string                 `json:"arch"`
	Running           bool                   `json:"running"`
	SourceName        string                 `json:"source_name,omitempty"`
	StartedAt         time.Time              `json:"started_at,omitempty"`
	LastError         string                 `json:"last_error,omitempty"`
	Recording         bool                   `json:"recording"`
	AutoRecord        bool                   `json:"auto_record"`
	AutoParrot        bool                   `json:"auto_parrot"`
	VoterPlaying      bool                   `json:"voter_playing"`
	RecordedSecs      float64                `json:"recorded_secs"`
	HasRecording      bool                   `json:"has_recording"`
	CaptureSeq        uint64                 `json:"capture_seq"`
	IQRecording       bool                   `json:"iq_recording"`
	IQRecordedSecs    float64                `json:"iq_recorded_secs"`
	HasIQRecording    bool                   `json:"has_iq_recording"`
	IQSampleRateHz    int                    `json:"iq_sample_rate_hz,omitempty"`
	LiveGainSupported bool                   `json:"live_gain_supported"`
	Calibrating       bool                   `json:"calibrating"`
	CalibrateStatus   string                 `json:"calibrate_status,omitempty"`
	RFBaseline        *RFBaseline            `json:"rf_baseline,omitempty"`
	LiveCalibration   *LiveSignalCalibration `json:"live_calibration,omitempty"`
	Voter             voter.Status           `json:"voter"`
	GPS               gps.Status             `json:"gps"`
	Parrot            ParrotStatus           `json:"parrot"`
	LastAudioCheck    *AudioCheckRecord      `json:"last_audio_check,omitempty"`
	Latest            telemetry.Snapshot     `json:"latest"`
	HasTelemetry      bool                   `json:"has_telemetry"`
}

// DiagnosticBundle is exported by CLI (--diag-out) and Web UI ("Download Diagnostics").
type DiagnosticBundle struct {
	Version             string                 `json:"version"`
	OS                  string                 `json:"os"`
	Arch                string                 `json:"arch"`
	GeneratedAt         time.Time              `json:"generated_at"`
	EffectiveDeemphasis bool                   `json:"effective_deemphasis"`
	LiveGainCapable     bool                   `json:"live_gain_capable"`
	Config              config.Config          `json:"config"`
	Voter               voter.Status           `json:"voter"`
	GPS                 gps.Status             `json:"gps"`
	Parrot              ParrotStatus           `json:"parrot"`
	LastAudioCheck      *AudioCheckRecord      `json:"last_audio_check,omitempty"`
	RFBaseline          *RFBaseline            `json:"rf_baseline,omitempty"`
	LiveCalib           *LiveSignalCalibration `json:"live_calib,omitempty"`
	RecentAudit         any                    `json:"recent_audit,omitempty"`
	LastError           string                 `json:"last_error,omitempty"`
	Snapshots           []telemetry.Snapshot   `json:"snapshots"`
}

// Engine manages a reconfigurable live SDR -> DSP -> Audio/Voter pipeline
// plus live audio fan-out and in-memory WAV diagnostic recording.
type Engine struct {
	version string
	hub     *telemetry.Hub

	mu                    sync.RWMutex
	cfg                   config.Config
	running               bool
	sourceName            string
	startedAt             time.Time
	lastErr               string
	cancel                context.CancelFunc
	doneCh                chan struct{}
	voterCli              *voter.UDPClient
	lastVoter             voter.Status
	voterPaused           bool
	voterPauseReason      string
	gpsMgr                *gps.Manager
	lastGPS               gps.Status
	onGPSAnomaly          func(gps.AnomalyEvent)
	onHealthFault         func(kind, severity, details string)
	onDigitalInterference func(DigitalInterferenceEvent)
	onAudioCheck          func(AudioCheckRecord)
	lastAudioCheck        *AudioCheckRecord
	dtmfParrot            *dtmfParrotState
	pipeline              *dsp.Pipeline
	gainCtrl              sdr.GainController
	gainMgr               *SmartGainController
	calibrating           bool
	calibrateStatus       string
	rfBaseline            *RFBaseline
	liveCalib             *LiveSignalCalibration

	// Live browser audio subscribers (8 kHz int16 little-endian chunks)
	audioMu   sync.Mutex
	audioSubs map[chan []byte]struct{}

	// Diagnostic WAV capture buffer (max ~60 seconds @ 8 kHz 16-bit mono = 960 KB)
	recMu             sync.Mutex
	recording         bool
	autoRec           bool
	autoParrot        bool
	autoRecActive     bool
	recSeq            uint64
	recSamples        []int16
	maxRecSamps       int
	voterPlaying      bool
	playBuf           []byte
	playOff           int
	playDelayFrames   int
	playHoldoffFrames int
	playSentAny       bool

	// Diagnostic raw IQ (.cu8) capture buffer (capped at 16 MB: ~8.7s @ 960 kSPS, ~35s @ 240 kSPS)
	iqRecMu    sync.Mutex
	iqRecOn    bool
	iqRecBytes []byte
	iqRecRate  int
	iqRecFreq  int64
	maxIQBytes int
}

func New(version string, initial config.Config) *Engine {
	ringSize := initial.Telemetry.RingBufferSize
	if ringSize < 1 {
		ringSize = 600
	}
	return &Engine{
		version:     version,
		hub:         telemetry.NewHub(ringSize),
		cfg:         initial,
		audioSubs:   make(map[chan []byte]struct{}),
		maxRecSamps: audio.SampleRateHz * 60, // cap at 60 s to protect memory on SBCs
		maxIQBytes:  32 * 1024 * 1024,        // 32 MB raw cu8 IQ cap (~17.4s @ 960 kSPS)
	}
}

func (e *Engine) Hub() *telemetry.Hub { return e.hub }

func (e *Engine) Config() config.Config {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.cfg
}

// SetConfig replaces the stored configuration without starting/restarting the pipeline.
func (e *Engine) SetConfig(cfg config.Config) {
	e.mu.Lock()
	e.cfg = cfg
	e.mu.Unlock()
}

// SetGPSAnomalyCallback registers a callback for GPS lock/holdover/PPS/24h anomaly events.
func (e *Engine) SetGPSAnomalyCallback(fn func(gps.AnomalyEvent)) {
	e.mu.Lock()
	e.onGPSAnomaly = fn
	e.mu.Unlock()
}

// DigitalInterferenceEvent describes a detected DMR/4FSK/digital-mode interference burst
// logged to the Audit Log to help operators pinpoint repeater interference.
type DigitalInterferenceEvent struct {
	Timestamp   time.Time
	FrequencyHz int64
	Mode        string
	Confidence  float64
	Gated       bool
	CarrierDBFS float64
	QuietingDB  float64
	CTCSSHz     float64
	CTCSSMatch  bool
	Details     string
}

// SetHealthEventCallback registers a callback for voter failover/disconnect, SDR errors, and clipping faults.
func (e *Engine) SetHealthEventCallback(fn func(kind, severity, details string)) {
	e.mu.Lock()
	e.onHealthFault = fn
	e.mu.Unlock()
}

// SetDigitalInterferenceCallback registers a callback invoked when the experimental digital-mode
// interference gate identifies a DMR/4FSK/digital burst.
func (e *Engine) SetDigitalInterferenceCallback(fn func(DigitalInterferenceEvent)) {
	e.mu.Lock()
	e.onDigitalInterference = fn
	e.mu.Unlock()
}

func (e *Engine) emitDigitalInterference(ev DigitalInterferenceEvent) {
	e.mu.RLock()
	fn := e.onDigitalInterference
	e.mu.RUnlock()
	if fn != nil {
		fn(ev)
	}
}

// SetAudioCheckCallback registers a callback invoked after a DTMF-triggered Audio Check & Parrot completes.
func (e *Engine) SetAudioCheckCallback(fn func(AudioCheckRecord)) {
	e.mu.Lock()
	e.onAudioCheck = fn
	e.mu.Unlock()
}

func (e *Engine) recordAudioCheck(rec AudioCheckRecord) {
	cp := rec
	e.mu.Lock()
	e.lastAudioCheck = &cp
	fn := e.onAudioCheck
	e.mu.Unlock()
	if fn != nil {
		fn(rec)
	}
}

func (e *Engine) emitHealthFault(kind, severity, details string) {
	log.Printf("health_fault [%s/%s]: %s", kind, severity, details)
	e.mu.RLock()
	fn := e.onHealthFault
	e.mu.RUnlock()
	if fn != nil {
		fn(kind, severity, details)
	}
}

// SetVoterPaused pauses or resumes chan_voter authentication and UDP transmission
// while keeping the SDR/DSP pipeline running (e.g. while a hardware RTCM backup is active).
func (e *Engine) SetVoterPaused(paused bool, reason string) {
	e.mu.Lock()
	e.voterPaused = paused
	if paused {
		e.voterPauseReason = reason
	} else {
		e.voterPauseReason = ""
	}
	vcli := e.voterCli
	e.mu.Unlock()
	if vcli != nil {
		vcli.SetPaused(paused, reason)
	}
}

// Start launches the receiver pipeline with cfg. If already running, it restarts cleanly.
func (e *Engine) Start(cfg config.Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	e.Stop()

	ctx, cancel := context.WithCancel(context.Background())

	src, err := sdr.NewSource(ctx, cfg.SDR)
	if err != nil {
		cancel()
		e.setError(err.Error())
		return err
	}

	pipeline, err := dsp.NewPipeline(src.SampleRateHz(), cfg.DSP, cfg.Squelch, cfg.Audio.Gated)
	if err != nil {
		_ = src.Close()
		cancel()
		e.setError(err.Error())
		return err
	}
	if op, ok := src.(sdr.OffsetProvider); ok {
		pipeline.SetTuningOffsetHz(op.TuningOffsetHz())
	}

	sink, err := audio.NewSink(cfg.Audio.Sink, cfg.Audio.OutputPath)
	if err != nil {
		_ = src.Close()
		cancel()
		e.setError(err.Error())
		return err
	}

	e.mu.RLock()
	gpsAnomalyCB := e.onGPSAnomaly
	e.mu.RUnlock()

	var gpsMgr *gps.Manager
	if cfg.GPS.Enabled {
		gpsMgr = gps.NewManager(cfg.GPS, gpsAnomalyCB)
		gpsMgr.Start(ctx)
	}

	var clock timing.Provider = timing.NewGeneralPurposeClock()
	if gpsMgr != nil && !cfg.Voter.GeneralPurpose {
		clock = gpsMgr.Tracker()
	}

	var voterCli *voter.UDPClient
	if cfg.Voter.Enabled {
		e.mu.RLock()
		startPaused := e.voterPaused
		pauseReason := e.voterPauseReason
		e.mu.RUnlock()
		voterCli, err = voter.NewUDPClientWithPause(cfg.Voter, clock, startPaused, pauseReason)
		if err != nil {
			if gpsMgr != nil {
				gpsMgr.Stop()
			}
			_ = sink.Close()
			_ = src.Close()
			cancel()
			e.setError(err.Error())
			return err
		}
		if gpsMgr != nil {
			voterCli.SetGPSProvider(gpsMgr.Tracker())
		}
		if cfg.Voter.FollowHostFlags {
			voterCli.SetHostFlagsCallback(func(connected bool, flags uint8) {
				if connected {
					pipeline.SetHostAudioFlags(
						flags&voter.FlagFlatAudio != 0,
						flags&voter.FlagNoSubAudibleHPF != 0,
					)
				} else {
					pipeline.ClearHostAudioFlags()
				}
				e.mu.RLock()
				dp := e.dtmfParrot
				e.mu.RUnlock()
				if dp != nil {
					dp.SetFlatInput(!pipeline.EffectiveDeemphasis())
				}
			})
		}
	}

	var gainCtrl sdr.GainController
	if gc, ok := src.(sdr.GainController); ok && gc.SupportsLiveGain() {
		gainCtrl = gc
	}
	gainMgr := NewSmartGainController(cfg.SDR.GainMode, cfg.SDR.GainDB, cfg.SDR.GainMaxDB)
	if gainCtrl != nil && gainMgr.Mode() == "smart_auto" {
		if initGain := gainMgr.CurrentGainDB(); math.Abs(initGain-cfg.SDR.GainDB) > 0.05 {
			_ = gainCtrl.SetGainDB(initGain)
		}
	}

	doneCh := make(chan struct{})
	e.mu.Lock()
	e.cfg = cfg
	e.running = true
	e.sourceName = src.Name()
	e.startedAt = time.Now().UTC()
	e.lastErr = ""
	e.cancel = cancel
	e.doneCh = doneCh
	e.voterCli = voterCli
	e.lastVoter = voter.Status{}
	e.gpsMgr = gpsMgr
	e.lastGPS = gps.Status{State: gps.StateDisabled}
	e.pipeline = pipeline
	e.gainCtrl = gainCtrl
	e.gainMgr = gainMgr
	e.calibrating = false
	e.calibrateStatus = ""
	e.mu.Unlock()

	go e.runLoop(ctx, cfg, src, pipeline, sink, clock, voterCli, gpsMgr, gainCtrl, gainMgr, doneCh)
	return nil
}

// Stop halts any active receiver loop and closes hardware/network handles cleanly.
func (e *Engine) Stop() {
	e.mu.Lock()
	cancel := e.cancel
	done := e.doneCh
	e.cancel = nil
	e.doneCh = nil
	e.mu.Unlock()

	// Cancel any active voter playback before shutting down the loop.
	e.StopVoterPlayback()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (e *Engine) setError(msg string) {
	e.mu.Lock()
	e.lastErr = msg
	e.mu.Unlock()
}

func (e *Engine) runLoop(
	ctx context.Context,
	cfg config.Config,
	src sdr.Source,
	pipeline *dsp.Pipeline,
	sink audio.Sink,
	clock timing.Provider,
	voterCli *voter.UDPClient,
	gpsMgr *gps.Manager,
	gainCtrl sdr.GainController,
	gainMgr *SmartGainController,
	doneCh chan struct{},
) {
	iqBuf := make([]complex64, pipeline.IQFrameLen())
	var frames uint64
	var readErrors uint64
	prevSquelchOpen := false
	prevVoterTXActive := false
	prevVoterAuth := false
	prevVoterAlt := false
	clipStreakFrames := 0
	prevDigitalDetected := false
	var lastDigitalLogAt time.Time
	dtmfParrot := newDTMFParrotState(cfg.Parrot, !pipeline.EffectiveDeemphasis())
	e.mu.Lock()
	e.dtmfParrot = dtmfParrot
	e.mu.Unlock()
	// Re-sync once immediately in case host flags arrived while starting runLoop.
	dtmfParrot.SetFlatInput(!pipeline.EffectiveDeemphasis())

	defer close(doneCh)
	defer func() {
		var finalVoter voter.Status
		var finalGPS gps.Status
		if voterCli != nil {
			// Always drop COR cleanly on chan_voter if we exit/error while squelch is open.
			if prevVoterTXActive {
				var quiet voter.Frame
				quiet.Timestamp = clock.NextFrameTimestamp()
				quiet.RSSI = 0
				for i := range quiet.Mulaw {
					quiet.Mulaw[i] = 0xFF // mu-law silence
				}
				_ = voterCli.SendAudioFrameNow(quiet)
			}
			_ = voterCli.Close()
			finalVoter = voterCli.Status()
		}
		if gpsMgr != nil {
			finalGPS = gpsMgr.Status()
			gpsMgr.Stop()
		} else {
			finalGPS = gps.Status{State: gps.StateDisabled}
		}
		_ = sink.Close()
		_ = src.Close()

		// Publish an idle closing telemetry frame so the Web UI meter immediately drops
		// to RSSI=0 / SQL CLOSED instead of staying frozen on the last active frame.
		if frames > 0 {
			e.hub.Publish(telemetry.Snapshot{
				Timestamp:       time.Now().UTC(),
				Backend:         src.Name(),
				FrequencyHz:     cfg.SDR.FrequencyHz,
				SampleRateHz:    src.SampleRateHz(),
				CarrierDBFS:     -120,
				AudioRMSDBFS:    -120,
				FramesProcessed: frames,
				IQReadErrors:    readErrors,
			})
		}

		e.mu.Lock()
		e.running = false
		e.voterCli = nil
		e.gpsMgr = nil
		e.dtmfParrot = nil
		e.pipeline = nil
		e.gainCtrl = nil
		e.calibrating = false
		e.calibrateStatus = ""
		e.lastVoter = finalVoter
		e.lastGPS = finalGPS
		e.mu.Unlock()
		e.recMu.Lock()
		e.voterPlaying = false
		e.playBuf = nil
		e.playOff = 0
		e.playDelayFrames = 0
		e.playHoldoffFrames = 0
		e.playSentAny = false
		e.recMu.Unlock()
	}()

	liveBackend := cfg.SDR.Backend == "rtlsdr" || cfg.SDR.Backend == "rtl_tcp"
	var lastSDRErrFault time.Time

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		filled := 0
		var readErr error
		for filled < len(iqBuf) {
			n, rerr := src.ReadIQ(iqBuf[filled:])
			filled += n
			if rerr != nil {
				readErr = rerr
				break
			}
		}
		if readErr != nil {
			if ctx.Err() != nil {
				return
			}
			if !liveBackend && errors.Is(readErr, io.EOF) {
				return
			}
			readErrors++
			msg := fmt.Sprintf("iq read error: %v", readErr)
			e.setError(msg)
			if lastSDRErrFault.IsZero() || time.Since(lastSDRErrFault) >= 60*time.Second {
				lastSDRErrFault = time.Now()
				e.emitHealthFault("sdr_read_error", "critical", fmt.Sprintf("SDR capture interrupted on %s: %v", src.Name(), readErr))
			} else {
				log.Printf("sdr read error on %s: %v", src.Name(), readErr)
			}

			// Always drop COR cleanly on chan_voter before attempting recovery or exiting.
			if voterCli != nil && prevVoterTXActive {
				var quiet voter.Frame
				quiet.Timestamp = clock.NextFrameTimestamp()
				quiet.RSSI = 0
				for i := range quiet.Mulaw {
					quiet.Mulaw[i] = 0xFF
				}
				_ = voterCli.SendAudioFrameNow(quiet)
				prevVoterTXActive = false
			}
			// Publish idle telemetry so Web UI & external watchdogs immediately see signal drop.
			e.hub.Publish(telemetry.Snapshot{
				Timestamp:       time.Now().UTC(),
				Backend:         src.Name(),
				FrequencyHz:     cfg.SDR.FrequencyHz,
				SampleRateHz:    src.SampleRateHz(),
				ChannelBWHz:     cfg.DSP.ChannelBWHz,
				CarrierDBFS:     -120,
				AudioRMSDBFS:    -120,
				FramesProcessed: frames,
				IQReadErrors:    readErrors,
			})

			if !liveBackend {
				return
			}

			// Live SDR backend (rtlsdr / rtl_tcp): close broken helper and auto-reconnect
			// with bounded backoff so USB stalls or rtl_tcp drops self-recover cleanly.
			_ = src.Close()
			backoff := 2 * time.Second
			recovered := false
			for attempt := 1; !recovered; attempt++ {
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				newSrc, serr := sdr.NewSource(ctx, cfg.SDR)
				if serr != nil {
					readErrors++
					e.setError(fmt.Sprintf("sdr reconnect attempt %d failed: %v", attempt, serr))
					log.Printf("sdr reconnect attempt %d failed (%s): %v", attempt, cfg.SDR.Backend, serr)
					backoff *= 2
					if backoff > 10*time.Second {
						backoff = 10 * time.Second
					}
					continue
				}
				if newSrc.SampleRateHz() != cfg.SDR.SampleRateHz {
					_ = newSrc.Close()
					e.setError(fmt.Sprintf("sdr reconnect sample rate mismatch: got %d, expected %d", newSrc.SampleRateHz(), cfg.SDR.SampleRateHz))
					continue
				}
				src = newSrc
				if op, ok := src.(sdr.OffsetProvider); ok {
					pipeline.SetTuningOffsetHz(op.TuningOffsetHz())
				} else {
					pipeline.SetTuningOffsetHz(0)
				}
				pipeline.ResetSquelchNoiseFloor()
				var newGC sdr.GainController
				if gc, ok := src.(sdr.GainController); ok && gc.SupportsLiveGain() {
					newGC = gc
					if gainMgr != nil {
						if gMode := gainMgr.Mode(); gMode == "hw_agc" {
							_ = newGC.SetHardwareAGC(true)
						} else if curG := gainMgr.CurrentGainDB(); curG >= 0 {
							_ = newGC.SetGainDB(curG)
						}
					}
				}
				gainCtrl = newGC
				e.mu.Lock()
				e.gainCtrl = newGC
				e.sourceName = src.Name()
				e.lastErr = ""
				e.mu.Unlock()
				log.Printf("sdr capture recovered on %s after %d reconnect attempt(s)", src.Name(), attempt)
				recovered = true
			}
			continue
		}

		iqFreq := cfg.SDR.FrequencyHz
		if op, ok := src.(sdr.OffsetProvider); ok {
			iqFreq -= int64(op.TuningOffsetHz())
		}
		e.recordIQ(iqBuf, src.SampleRateHz(), iqFreq)

		res, err := pipeline.ProcessFrame(iqBuf)
		if err != nil {
			e.setError(err.Error())
			return
		}
		frames++

		if err := sink.WriteFrame(res.PCM16[:]); err != nil {
			e.setError(fmt.Sprintf("audio sink write: %v", err))
			return
		}

		// Advance the 20 ms frame sequence clock on every DSP frame regardless of squelch state
		// (required by VOTER Protocol v1.0 General-Purpose mode).
		frameTS := clock.TickFrame()

		// Stream 20 ms G.711 mu-law + RSSI frames to chan_voter on the exact single monotonic frameTS.
		// Synchronized repeater playback (DTMF Audio Check, Auto-Parrot, Send Over Repeater, Test Voice)
		// takes ownership of the voter TX stream using the exact same single clock so chan_voter's
		// sequence/timestamp ring buffer stays 100% locked with +1 per 20 ms.
		votingAllowed := true
		if !cfg.Voter.GeneralPurpose {
			votingAllowed = gpsMgr != nil && gpsMgr.Tracker().IsVotingAllowed()
		}
		if e.isCalibrating() {
			votingAllowed = false
		}
		if voterCli != nil {
			playFrame, hasPlay, sendPlayClose, playOwned := e.nextVoterPlaybackFrame()
			if playOwned {
				if hasPlay {
					_ = voterCli.SendAudioFrame(voter.Frame{
						Timestamp: frameTS,
						RSSI:      255,
						Mulaw:     playFrame,
					})
					prevVoterTXActive = true
				} else if sendPlayClose {
					var quiet voter.Frame
					quiet.Timestamp = frameTS
					quiet.RSSI = 0
					for i := range quiet.Mulaw {
						quiet.Mulaw[i] = 0xFF // mu-law silence
					}
					_ = voterCli.SendAudioFrame(quiet)
					prevVoterTXActive = false
				}
			} else if votingAllowed && res.Squelch.SquelchOpen {
				_ = voterCli.SendAudioFrame(voter.Frame{
					Timestamp: frameTS,
					RSSI:      res.Squelch.RSSI,
					Mulaw:     res.Mulaw,
				})
				prevVoterTXActive = true
			} else if prevVoterTXActive || (votingAllowed && voterCli.SendAudioAlways()) {
				var quiet voter.Frame
				quiet.Timestamp = frameTS
				quiet.RSSI = 0
				for i := range quiet.Mulaw {
					quiet.Mulaw[i] = 0xFF // mu-law silence
				}
				_ = voterCli.SendAudioFrame(quiet)
				prevVoterTXActive = false
			}
			// Periodically check voter connection / failover transitions (~1 Hz = every 50 frames).
			if frames%50 == 0 {
				vst := voterCli.Status()
				if prevVoterAuth && !vst.Authenticated && !vst.Paused {
					e.emitHealthFault("voter_disconnected", "warn", fmt.Sprintf("AllStarLink chan_voter link lost to %s (%s)", vst.RemoteAddr, vst.LastError))
				}
				if !prevVoterAlt && vst.UsingAltHost {
					e.emitHealthFault("voter_failover", "warn", fmt.Sprintf("AllStarLink chan_voter failed over to alternate host %s", vst.RemoteAddr))
				}
				prevVoterAuth = vst.Authenticated
				prevVoterAlt = vst.UsingAltHost
			}
		}
		// Detect sustained severe ADC clipping (>= 5% for 10 continuous seconds = 500 frames).
		if res.ADCClipPercent >= 5.0 {
			clipStreakFrames++
			if clipStreakFrames == 500 {
				e.emitHealthFault("adc_clipping", "warn", fmt.Sprintf("Sustained severe ADC clipping (%.1f%% clip, wideband %.1f dBFS) for >10s — reduce RF gain or verify bandpass filtering", res.ADCClipPercent, res.WidebandDBFS))
			}
		} else {
			clipStreakFrames = 0
		}
		e.fanOutAudio(res.PCM16[:])
		nowMono := time.Now()
		nowUTC := nowMono.UTC()
		voterBusy := e.isVoterPlaying()
		if rec, replyMulaw := dtmfParrot.ProcessFrame(nowMono, res.PCM16[:], res.Squelch.SquelchOpen, prevSquelchOpen, voterBusy); rec != nil {
			if len(replyMulaw) > 0 && voterCli != nil {
				if err := e.queueVoterMulaw(360*time.Millisecond, replyMulaw); err != nil {
					rec.PlaybackSent = false
					dtmfParrot.SetStatusText("TX skipped: " + err.Error())
				}
			} else {
				rec.PlaybackSent = false
				dtmfParrot.SetStatusText("TX skipped: voter not enabled")
			}
			e.recordAudioCheck(*rec)
		}
		if !voterBusy && !e.isVoterPlaying() {
			e.handleAutoRecord(res.Squelch.SquelchOpen, prevSquelchOpen)
			e.recordAudio(res.PCM16[:])
		}
		prevSquelchOpen = res.Squelch.SquelchOpen

		// Smart Auto RF Gain (fast anti-clip protection + slow non-pumping recovery).
		if res.Squelch.DigitalModeDetected {
			if !prevDigitalDetected && (lastDigitalLogAt.IsZero() || nowMono.Sub(lastDigitalLogAt) >= 15*time.Second) {
				lastDigitalLogAt = nowMono
				actionLabel := "logged only"
				if res.Squelch.DigitalGated {
					actionLabel = "squelch gated"
				}
				details := fmt.Sprintf("Detected %s digital interference on %.4f MHz (%s, confidence %.0f%%, carrier %.1f dBFS, quieting %.1f dB, PL matched=%t)",
					res.Squelch.DigitalModeType, float64(cfg.SDR.FrequencyHz)/1e6, actionLabel,
					res.Squelch.DigitalConfidence*100, res.Squelch.CarrierDBFS, res.Squelch.RawQuietingDB, res.CTCSS.Matched)
				e.emitDigitalInterference(DigitalInterferenceEvent{
					Timestamp:   nowUTC,
					FrequencyHz: cfg.SDR.FrequencyHz,
					Mode:        res.Squelch.DigitalModeType,
					Confidence:  res.Squelch.DigitalConfidence,
					Gated:       res.Squelch.DigitalGated,
					CarrierDBFS: res.Squelch.CarrierDBFS,
					QuietingDB:  res.Squelch.RawQuietingDB,
					CTCSSHz:     res.CTCSS.DetectedHz,
					CTCSSMatch:  res.CTCSS.Matched,
					Details:     details,
				})
			}
		}
		prevDigitalDetected = res.Squelch.DigitalModeDetected
		if gainCtrl != nil && gainMgr != nil {
			if newGain, changed := gainMgr.Update(nowMono, res.ADCClipPercent, res.WidebandDBFS, res.Squelch.CarrierDBFS, res.Squelch.SquelchOpen); changed {
				_ = gainCtrl.SetGainDB(newGain)
			}
		}

		activeGain := cfg.SDR.GainDB
		activeGainMode := EffectiveGainMode(cfg.SDR.GainMode, cfg.SDR.GainDB)
		if gainMgr != nil {
			activeGain = gainMgr.CurrentGainDB()
			activeGainMode = gainMgr.Mode()
		}

		snap := telemetry.Snapshot{
			Timestamp:           nowUTC,
			Backend:             src.Name(),
			FrequencyHz:         cfg.SDR.FrequencyHz,
			SampleRateHz:        src.SampleRateHz(),
			ChannelBWHz:         cfg.DSP.ChannelBWHz,
			CarrierPresent:      res.Squelch.CarrierPresent,
			CarrierDBFS:         res.Squelch.CarrierDBFS,
			NoiseFloorDB:        res.Squelch.NoiseFloorDB,
			NoisePowerDB:        res.Squelch.NoisePowerDB,
			QuietingDB:          res.Squelch.QuietingDB,
			CTCSSDetectedHz:     res.CTCSS.DetectedHz,
			CTCSSSNRDB:          res.CTCSS.SNRDB,
			CTCSSMatched:        res.CTCSS.Matched,
			SquelchOpen:         res.Squelch.SquelchOpen,
			TailMuted:           res.TailMuted,
			FastUnkey:           res.Squelch.FastUnkey,
			RSSIHeld:            res.Squelch.RSSIHeld,
			RSSI:                res.Squelch.RSSI,
			DigitalModeDetected: res.Squelch.DigitalModeDetected,
			DigitalModeType:     res.Squelch.DigitalModeType,
			DigitalConfidence:   res.Squelch.DigitalConfidence,
			DigitalGated:        res.Squelch.DigitalGated,
			AudioRMSDBFS:        res.AudioRMSDBFS,
			PreAGCAudioRMSDBFS:  res.PreAGCAudioRMSDBFS,
			AudioAGCGainDB:      res.AudioAGCGainDB,
			VoicePeakDevHz:      res.VoicePeakDevHz,
			OutPeakDevHz:        res.OutPeakDevHz,
			FreqOffsetHz:        res.FreqOffsetHz,
			SpectrumDB:          res.SpectrumDB,
			SpectrumSpanHz:      res.SpectrumSpanHz,
			WidebandDBFS:        res.WidebandDBFS,
			ActiveGainDB:        activeGain,
			GainMode:            activeGainMode,
			ADCClipPercent:      res.ADCClipPercent,
			ADCClipped:          res.ADCClipped,
			FramesProcessed:     frames,
			IQReadErrors:        readErrors,
		}
		e.hub.Publish(snap)
	}
}

func (e *Engine) fanOutAudio(pcm []int16) {
	e.audioMu.Lock()
	if len(e.audioSubs) == 0 {
		e.audioMu.Unlock()
		return
	}
	raw := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(raw[i*2:], uint16(s))
	}
	for ch := range e.audioSubs {
		select {
		case ch <- raw:
		default:
		}
	}
	e.audioMu.Unlock()
}

// SubscribeAudio returns a channel of 20 ms 8 kHz signed 16-bit LE PCM byte frames.
func (e *Engine) SubscribeAudio(buf int) (<-chan []byte, func()) {
	if buf < 4 {
		buf = 16
	}
	ch := make(chan []byte, buf)
	e.audioMu.Lock()
	e.audioSubs[ch] = struct{}{}
	e.audioMu.Unlock()
	return ch, func() {
		e.audioMu.Lock()
		delete(e.audioSubs, ch)
		close(ch)
		e.audioMu.Unlock()
	}
}

func (e *Engine) recordAudio(pcm []int16) {
	e.recMu.Lock()
	if e.recording {
		remain := e.maxRecSamps - len(e.recSamples)
		if remain > 0 {
			n := len(pcm)
			if n > remain {
				n = remain
			}
			e.recSamples = append(e.recSamples, pcm[:n]...)
		}
		if len(e.recSamples) >= e.maxRecSamps {
			e.recording = false
		}
	}
	e.recMu.Unlock()
}

func (e *Engine) StartRecording() {
	e.recMu.Lock()
	e.recSamples = e.recSamples[:0]
	e.recording = true
	e.autoRecActive = false
	e.recMu.Unlock()
}

func (e *Engine) StopRecording() {
	e.recMu.Lock()
	wasRec := e.recording
	e.recording = false
	e.autoRecActive = false
	if wasRec && len(e.recSamples) > 0 {
		e.recSeq++
	}
	e.recMu.Unlock()
}

func (e *Engine) SetAutoRecord(enabled bool) {
	e.recMu.Lock()
	e.autoRec = enabled
	if !enabled {
		e.autoParrot = false
	}
	if !enabled && e.autoRecActive {
		e.recording = false
		e.autoRecActive = false
		if len(e.recSamples) > 0 {
			e.recSeq++
		}
	}
	e.recMu.Unlock()
}

func (e *Engine) SetAutoParrot(enabled bool) {
	e.recMu.Lock()
	e.autoParrot = enabled
	if enabled {
		e.autoRec = true
	}
	e.recMu.Unlock()
}

func (e *Engine) isVoterPlaying() bool {
	e.recMu.Lock()
	playing := e.voterPlaying
	e.recMu.Unlock()
	return playing
}

// StopVoterPlayback immediately halts any in-progress repeater clip playback.
func (e *Engine) StopVoterPlayback() {
	e.recMu.Lock()
	if e.voterPlaying {
		e.playBuf = nil
		e.playOff = 0
		e.playDelayFrames = 0
		e.playHoldoffFrames = 0
		if !e.playSentAny {
			e.voterPlaying = false
		}
	}
	e.recMu.Unlock()
}

// PlayRecordedOverVoter streams the captured WAV clip over the authenticated AllStarLink
// chan_voter link synchronized to runLoop's single 20 ms clock (with a closing RSSI=0 frame).
func (e *Engine) PlayRecordedOverVoter(initialDelay time.Duration) error {
	e.recMu.Lock()
	if len(e.recSamples) < dsp.AudioFrameSamples {
		e.recMu.Unlock()
		return errors.New("no recorded audio clip available to send")
	}
	// Cap repeater playback to 30 seconds to respect repeater time-out timers (TOT).
	maxPlaySamps := audio.SampleRateHz * 30
	n := len(e.recSamples)
	if n > maxPlaySamps {
		n = maxPlaySamps
	}
	mulawBuf := make([]byte, n)
	dsp.EncodeMulaw(e.recSamples[:n], mulawBuf)
	e.recMu.Unlock()

	return e.queueVoterMulaw(initialDelay, mulawBuf)
}

func (e *Engine) handleAutoRecord(squelchOpen, prevOpen bool) {
	triggerParrot := false
	var samplesCopy []int16
	e.recMu.Lock()
	if !e.autoRec || e.voterPlaying {
		e.recMu.Unlock()
		return
	}
	if squelchOpen && !prevOpen {
		e.recSamples = e.recSamples[:0]
		e.recording = true
		e.autoRecActive = true
	} else if !squelchOpen && prevOpen && e.autoRecActive {
		e.recording = false
		e.autoRecActive = false
		if len(e.recSamples) > 0 {
			e.recSeq++
			// Only auto-parrot clips >= 0.4 seconds so tiny kerchunks don't echo back.
			if e.autoParrot && len(e.recSamples) >= audio.SampleRateHz*4/10 {
				triggerParrot = true
				samplesCopy = make([]int16, len(e.recSamples))
				copy(samplesCopy, e.recSamples)
			}
		}
	}
	e.recMu.Unlock()

	if triggerParrot {
		// Wait 1.5s after unkey so repeater courtesy tone clears before playing back.
		e.mu.RLock()
		dp := e.dtmfParrot
		e.mu.RUnlock()
		if dp != nil {
			if rec, replyMulaw := dp.BuildAutoParrotReply(time.Now(), samplesCopy); rec != nil && len(replyMulaw) > 0 {
				if err := e.queueVoterMulaw(1500*time.Millisecond, replyMulaw); err != nil {
					rec.PlaybackSent = false
					dp.SetStatusText("Auto-Parrot TX skipped: " + err.Error())
				}
				e.recordAudioCheck(*rec)
				return
			}
		}
		_ = e.PlayRecordedOverVoter(1500 * time.Millisecond)
	}
}

func (e *Engine) recordIQ(iq []complex64, sampleRate int, freqHz int64) {
	e.iqRecMu.Lock()
	if !e.iqRecOn {
		e.iqRecMu.Unlock()
		return
	}
	remain := e.maxIQBytes - len(e.iqRecBytes)
	if remain >= 2 {
		maxSamps := remain / 2
		n := len(iq)
		if n > maxSamps {
			n = maxSamps
		}
		if e.iqRecRate == 0 {
			e.iqRecRate = sampleRate
			e.iqRecFreq = freqHz
		}
		for i := 0; i < n; i++ {
			re := float64(real(iq[i]))*127.5 + 127.5
			im := float64(imag(iq[i]))*127.5 + 127.5
			if re < 0 {
				re = 0
			} else if re > 255 {
				re = 255
			}
			if im < 0 {
				im = 0
			} else if im > 255 {
				im = 255
			}
			e.iqRecBytes = append(e.iqRecBytes, byte(re+0.5), byte(im+0.5))
		}
	}
	if len(e.iqRecBytes) >= e.maxIQBytes {
		e.iqRecOn = false
	}
	e.iqRecMu.Unlock()
}

func (e *Engine) StartIQRecording() {
	e.iqRecMu.Lock()
	e.iqRecBytes = e.iqRecBytes[:0]
	e.iqRecRate = 0
	e.iqRecFreq = 0
	e.iqRecOn = true
	e.iqRecMu.Unlock()
}

func (e *Engine) StopIQRecording() {
	e.iqRecMu.Lock()
	e.iqRecOn = false
	e.iqRecMu.Unlock()
}

// RecordedIQ returns a copy of the captured unsigned 8-bit I/Q (.cu8) buffer with rate and frequency.
func (e *Engine) RecordedIQ() ([]byte, int, int64, error) {
	e.iqRecMu.Lock()
	data := make([]byte, len(e.iqRecBytes))
	copy(data, e.iqRecBytes)
	rate := e.iqRecRate
	freq := e.iqRecFreq
	e.iqRecMu.Unlock()
	if len(data) == 0 {
		return nil, 0, 0, errors.New("no recorded IQ capture available yet")
	}
	return data, rate, freq, nil
}

// RecordedWAV encodes the captured in-memory PCM samples as a standard 8 kHz mono 16-bit WAV file.
func (e *Engine) RecordedWAV() ([]byte, error) {
	e.recMu.Lock()
	samples := make([]int16, len(e.recSamples))
	copy(samples, e.recSamples)
	e.recMu.Unlock()

	if len(samples) == 0 {
		return nil, errors.New("no recorded audio available yet")
	}

	dataBytes := uint32(len(samples) * 2)
	var buf bytes.Buffer
	buf.Grow(44 + int(dataBytes))

	var hdr [44]byte
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], 36+dataBytes)
	copy(hdr[8:12], "WAVE")
	copy(hdr[12:16], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:20], 16)
	binary.LittleEndian.PutUint16(hdr[20:22], 1)
	binary.LittleEndian.PutUint16(hdr[22:24], 1)
	binary.LittleEndian.PutUint32(hdr[24:28], audio.SampleRateHz)
	binary.LittleEndian.PutUint32(hdr[28:32], audio.SampleRateHz*2)
	binary.LittleEndian.PutUint16(hdr[32:34], 2)
	binary.LittleEndian.PutUint16(hdr[34:36], 16)
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], dataBytes)
	buf.Write(hdr[:])

	var sampleBytes [2]byte
	for _, s := range samples {
		binary.LittleEndian.PutUint16(sampleBytes[:], uint16(s))
		buf.Write(sampleBytes[:])
	}
	return buf.Bytes(), nil
}

// SetLiveGain updates hardware RF gain and gain mode without restarting the SDR stream.
func (e *Engine) SetLiveGain(mode string, gainDB, maxGainDB float64) (config.Config, error) {
	e.mu.Lock()
	gc := e.gainCtrl
	gm := e.gainMgr
	pipe := e.pipeline
	running := e.running
	if mode != "" {
		e.cfg.SDR.GainMode = EffectiveGainMode(mode, gainDB)
	}
	if gainDB >= 0 || e.cfg.SDR.GainMode == "hw_agc" {
		e.cfg.SDR.GainDB = gainDB
	}
	if maxGainDB > 0 {
		e.cfg.SDR.GainMaxDB = maxGainDB
	}
	cfg := e.cfg
	e.mu.Unlock()

	if !running || gc == nil || gm == nil {
		return cfg, nil
	}
	snapped, effMode := gm.SetState(cfg.SDR.GainMode, cfg.SDR.GainDB, cfg.SDR.GainMaxDB)
	if effMode == "hw_agc" {
		if err := gc.SetHardwareAGC(true); err != nil {
			return cfg, err
		}
	} else {
		if err := gc.SetGainDB(snapped); err != nil {
			return cfg, err
		}
	}
	if pipe != nil {
		pipe.ResetSquelchNoiseFloor()
	}
	return cfg, nil
}

// SetLiveAudioGain updates dsp.audio_gain live without restarting the SDR or dropping the voter link.
func (e *Engine) SetLiveAudioGain(gain float64) (config.Config, error) {
	if gain < 0.05 || gain > 4.0 {
		return e.Config(), fmt.Errorf("audio_gain must be between 0.05 and 4.0 (got %.2f)", gain)
	}
	gain = math.Round(gain*100.0) / 100.0

	e.mu.Lock()
	pipe := e.pipeline
	e.cfg.DSP.AudioGain = gain
	cfg := e.cfg
	e.mu.Unlock()

	if pipe != nil {
		pipe.SetAudioGain(gain)
	}
	return cfg, nil
}

// SetLiveVoterBuffer updates voter.tx_buffer_samples (0..6400 samples @ 8 kHz = 0..800 ms)
// live without restarting the SDR or dropping the voter link.
func (e *Engine) SetLiveVoterBuffer(samples int) (config.Config, error) {
	if samples < 0 || samples > 6400 {
		return e.Config(), fmt.Errorf("tx_buffer_samples must be between 0 and 6400 (got %d)", samples)
	}
	e.mu.Lock()
	cli := e.voterCli
	e.cfg.Voter.TxBufferSamples = samples
	cfg := e.cfg
	e.mu.Unlock()

	if cli != nil {
		cli.SetTxBufferSamples(samples)
	}
	return cfg, nil
}

func (e *Engine) isCalibrating() bool {
	e.mu.RLock()
	c := e.calibrating
	e.mu.RUnlock()
	return c
}

// CalibrateRFBaseline thoroughly probes the idle RF environment across R820T gain steps
// (low -> high) to map linearity, detect intermodulation onset, and choose the cleanest
// fixed manual RF gain with 0% clipping and ample overload headroom.
func (e *Engine) CalibrateRFBaseline(ctx context.Context) (RFBaseline, config.Config, error) {
	e.mu.Lock()
	if !e.running {
		e.mu.Unlock()
		return RFBaseline{}, e.Config(), errors.New("start a live RTL-SDR or rtl_tcp receiver first before calibrating RF baseline")
	}
	if e.calibrating {
		e.mu.Unlock()
		return RFBaseline{}, e.Config(), errors.New("RF calibration is already in progress")
	}
	e.calibrating = true
	e.calibrateStatus = "Probing idle RF noise floor (keep channel clear, do not transmit)..."
	gc := e.gainCtrl
	gm := e.gainMgr
	pipe := e.pipeline
	sampleRate := e.cfg.SDR.SampleRateHz
	curGain := e.cfg.SDR.GainDB
	if gm != nil && gm.CurrentGainDB() >= 0 {
		curGain = gm.CurrentGainDB()
	}
	e.mu.Unlock()

	if gm != nil {
		gm.SetPaused(true)
	}
	if pipe != nil {
		pipe.SetCalibrationBypass(true)
	}
	defer func() {
		if pipe != nil {
			pipe.SetCalibrationBypass(false)
			pipe.ResetSquelchNoiseFloor()
		}
		if gm != nil {
			gm.SetPaused(false)
		}
		e.mu.Lock()
		e.calibrating = false
		e.calibrateStatus = ""
		e.mu.Unlock()
	}()

	sub, unsub := e.hub.Subscribe(128)
	defer unsub()

	measureIdleStep := func(gainDB float64, minWait, maxWait time.Duration, minSamples int) (RFBaselineStep, error) {
		var wbVals, carVals, nfVals []float64
		var maxClip float64
		startAt := time.Now()
		deadline := time.NewTimer(maxWait)
		defer deadline.Stop()
		for {
			select {
			case <-ctx.Done():
				return RFBaselineStep{}, ctx.Err()
			case snap, ok := <-sub:
				if !ok {
					goto done
				}
				wbVals = append(wbVals, snap.WidebandDBFS)
				carVals = append(carVals, snap.CarrierDBFS)
				nfVals = append(nfVals, snap.NoiseFloorDB)
				if snap.ADCClipPercent > maxClip {
					maxClip = snap.ADCClipPercent
				}
				if len(wbVals) >= minSamples && time.Since(startAt) >= minWait {
					goto done
				}
			case <-deadline.C:
				goto done
			}
		}
	done:
		return RFBaselineStep{
			GainDB:         gainDB,
			WidebandDBFS:   math.Round(medianFloat64(wbVals)*10) / 10,
			ChannelDBFS:    math.Round(medianFloat64(carVals)*10) / 10,
			NoiseFloorDB:   math.Round(medianFloat64(nfVals)*10) / 10,
			ADCClipPercent: math.Round(maxClip*100) / 100,
			Samples:        len(wbVals),
		}, nil
	}

	var steps []RFBaselineStep
	sweptAll := false
	hitCeilingLimit := false
	chosenGain := curGain
	var chosenWB, chosenCar, chosenClip float64

	if gc == nil {
		// Low-Latency USB (rtl_sdr) fixes gain at launch; measure a thorough 3-second idle snapshot at current gain.
		e.mu.Lock()
		e.calibrateStatus = fmt.Sprintf("Measuring 3s idle RF baseline at fixed %.1f dB (uncheck Low-Latency USB for full multi-step sweep)...", curGain)
		e.mu.Unlock()
		st, err := measureIdleStep(curGain, 2800*time.Millisecond, 3600*time.Millisecond, 100)
		if err != nil {
			return RFBaseline{}, e.Config(), err
		}
		if st.Samples == 0 {
			return RFBaseline{}, e.Config(), errors.New("no telemetry samples received during idle baseline")
		}
		steps = append(steps, st)
		chosenGain = st.GainDB
		chosenWB = st.WidebandDBFS
		chosenCar = st.ChannelDBFS
		chosenClip = st.ADCClipPercent
	} else {
		// Full multi-step low-to-high sweep across 7 R820T gain steps (~12-15s total).
		// Settle strictly exceeds rtl_tcp's worst-case 546 ms USB block @ 240 kSPS.
		settle := 350 * time.Millisecond
		if sampleRate <= 288000 {
			settle = 850 * time.Millisecond
		}
		probes := []float64{8.7, 16.6, 22.9, 28.0, 32.8, 36.4, 40.2}
		sweptAll = true

		for idx, g := range probes {
			e.mu.Lock()
			e.calibrateStatus = fmt.Sprintf("Sweeping idle RF at %.1f dB (step %d/%d)...", g, idx+1, len(probes))
			e.mu.Unlock()

			if err := gc.SetGainDB(g); err != nil {
				return RFBaseline{}, e.Config(), fmt.Errorf("set probe gain %.1f dB: %w", g, err)
			}
			if gm != nil {
				gm.SetState(gm.Mode(), g, 0)
			}

			// Flush stale USB frames during settle period.
			settleTimer := time.NewTimer(settle)
		settleLoop:
			for {
				select {
				case <-ctx.Done():
					settleTimer.Stop()
					return RFBaseline{}, e.Config(), ctx.Err()
				case <-sub:
				case <-settleTimer.C:
					break settleLoop
				}
			}
			settleTimer.Stop()

			st, err := measureIdleStep(g, 650*time.Millisecond, 1400*time.Millisecond, 25)
			if err != nil {
				return RFBaseline{}, e.Config(), err
			}
			if st.Samples == 0 {
				continue
			}
			if len(steps) > 0 {
				prev := steps[len(steps)-1]
				dGain := st.GainDB - prev.GainDB
				dWB := st.WidebandDBFS - prev.WidebandDBFS
				st.LinearityDelta = math.Round((dWB-dGain)*10) / 10
			}
			steps = append(steps, st)
			// Stop sweeping higher once ADC clipping or severe wideband overload appears.
			if st.ADCClipPercent >= 0.5 || st.WidebandDBFS > -8.0 {
				break
			}
		}

		// If even 8.7 dB clipped or overloaded, also probe 0.0 dB minimum gain.
		if len(steps) > 0 && (steps[0].ADCClipPercent >= 0.05 || steps[0].WidebandDBFS > -14.0) {
			_ = gc.SetGainDB(0.0)
			if gm != nil {
				gm.SetState(gm.Mode(), 0.0, 0)
			}
			time.Sleep(settle)
			for len(sub) > 0 {
				<-sub
			}
			if st0, err := measureIdleStep(0.0, 650*time.Millisecond, 1400*time.Millisecond, 25); err == nil && st0.Samples > 0 {
				steps = append([]RFBaselineStep{st0}, steps...)
			}
		}

		// Select highest clean linear step with 0% clip, <= -14.0 dBFS wideband, and no non-linear intermod jump.
		chosenIdx := -1
		for i, st := range steps {
			if st.ADCClipPercent >= 0.05 || st.WidebandDBFS > -14.0 {
				hitCeilingLimit = true
				break
			}
			if i > 0 && st.LinearityDelta > 2.5 {
				// Out-of-band intermodulation jumped faster than linear gain — stay at prior clean step
				// and cap MaxGainCeilingDB here so Smart Auto never climbs into this non-linear step!
				hitCeilingLimit = true
				break
			}
			chosenIdx = i
			// Once idle wideband enters the -19..-14 dBFS sweet spot cleanly, stop climbing further.
			if st.WidebandDBFS >= -19.0 {
				hitCeilingLimit = true
				break
			}
		}
		if chosenIdx < 0 {
			if len(steps) > 0 {
				chosenIdx = 0
			}
		}
		if chosenIdx >= 0 {
			chosenGain = steps[chosenIdx].GainDB
			chosenWB = steps[chosenIdx].WidebandDBFS
			chosenCar = steps[chosenIdx].ChannelDBFS
			chosenClip = steps[chosenIdx].ADCClipPercent
		}
	}

	maxCeiling := chosenGain
	if !hitCeilingLimit && chosenWB <= -18.0 {
		maxCeiling, _ = sdr.SnapR820TGain(chosenGain + 3.5)
	}
	if maxCeiling > 42.1 {
		maxCeiling = 42.1
	}
	if maxCeiling < chosenGain {
		maxCeiling = chosenGain
	}

	// Calibrate carrier squelch thresholds cleanly above the measured idle channel noise floor
	// so carrier squelch actually closes on idle RF instead of staying stuck open at -65 dBFS.
	recCarOpen := math.Round(chosenCar + 4.0)
	if recCarOpen < -75.0 {
		recCarOpen = -75.0
	} else if recCarOpen > -35.0 {
		recCarOpen = -35.0
	}
	recCarClose := recCarOpen - 3.0

	label, notes := classifyRFEnvironment(chosenGain, chosenWB, chosenClip)
	if !sweptAll {
		notes += fmt.Sprintf(" Idle channel %.1f dBFS -> Carrier Squelch %.0f/%.0f dBFS (uncheck Low-Latency USB to sweep all gain steps).", chosenCar, recCarOpen, recCarClose)
	} else {
		capReason := ""
		if hitCeilingLimit {
			capReason = fmt.Sprintf(" Ceiling capped at %.1f dB (above this, non-linear noise/intermod rose).", maxCeiling)
		}
		notes += fmt.Sprintf(" Swept %d steps; idle channel %.1f dBFS -> tuned Carrier Squelch to %.0f/%.0f dBFS.%s",
			len(steps), chosenCar, recCarOpen, recCarClose, capReason)
	}
	baseline := RFBaseline{
		CalibratedAt:     time.Now().UTC(),
		RecommendedGain:  chosenGain,
		MaxGainCeilingDB: maxCeiling,
		WidebandDBFS:     chosenWB,
		ChannelDBFS:      chosenCar,
		ADCClipPercent:   chosenClip,
		SampleRateHz:     sampleRate,
		SweptAllSteps:    sweptAll,
		Steps:            steps,
		EnvironmentLabel: label,
		Notes:            notes,
	}

	if gc != nil {
		_ = gc.SetGainDB(chosenGain)
	}
	targetMode := "manual"
	if gm != nil {
		targetMode = gm.Mode()
		if targetMode == "hw_agc" || targetMode == "" {
			targetMode = "manual"
		}
		gm.SetState(targetMode, chosenGain, maxCeiling)
	}

	e.mu.Lock()
	e.cfg.SDR.GainMode = targetMode
	e.cfg.SDR.GainDB = chosenGain
	e.cfg.SDR.GainMaxDB = maxCeiling
	e.cfg.Squelch.CarrierOpenDBFS = recCarOpen
	e.cfg.Squelch.CarrierCloseDBFS = recCarClose
	nextSql := e.cfg.Squelch
	bCopy := baseline
	e.rfBaseline = &bCopy
	cfg := e.cfg
	e.mu.Unlock()

	if pipe != nil {
		pipe.UpdateSquelchConfig(nextSql)
		pipe.ResetSquelchNoiseFloor()
	}

	return baseline, cfg, nil
}

// CalibrateLiveSignal waits for a live keyed transmission, sweeps RF gain steps (when live gain
// control is available) to maximize FM Quieting (SNR) with 0% ADC clipping, and measures 3-5 seconds
// of active speech to calibrate dsp.audio_gain cleanly for 3.0 kHz chan_voter alignment.
func (e *Engine) CalibrateLiveSignal(ctx context.Context) (LiveSignalCalibration, config.Config, error) {
	e.mu.Lock()
	if !e.running {
		e.mu.Unlock()
		return LiveSignalCalibration{}, e.Config(), errors.New("start the receiver first before running live signal calibration")
	}
	if e.calibrating {
		e.mu.Unlock()
		return LiveSignalCalibration{}, e.Config(), errors.New("calibration is already in progress")
	}
	e.calibrating = true
	e.calibrateStatus = "Waiting for live TX (up to 15s)... Key up and speak normally for 6–10 seconds!"
	gc := e.gainCtrl
	gm := e.gainMgr
	pipe := e.pipeline
	sampleRate := e.cfg.SDR.SampleRateHz
	curGain := e.cfg.SDR.GainDB
	if gm != nil && gm.CurrentGainDB() >= 0 {
		curGain = gm.CurrentGainDB()
	}
	curAudioGain := e.cfg.DSP.AudioGain
	if curAudioGain <= 0 {
		curAudioGain = 1.0
	}
	e.mu.Unlock()

	if gm != nil {
		gm.SetPaused(true)
	}
	if pipe != nil {
		pipe.SetCalibrationBypass(true)
	}
	setStatus := func(msg string) {
		e.mu.Lock()
		e.calibrateStatus = msg
		e.mu.Unlock()
	}
	defer func() {
		if pipe != nil {
			pipe.SetCalibrationBypass(false)
			pipe.ResetSquelchNoiseFloor()
		}
		if gm != nil {
			gm.SetPaused(false)
		}
		e.mu.Lock()
		e.calibrating = false
		e.calibrateStatus = ""
		e.mu.Unlock()
	}()

	sub, unsub := e.hub.Subscribe(128)
	defer unsub()

	// Phase 1: Wait up to 15 seconds for a live keyed signal (squelch open or >= 5 dB quieting).
	waitTimer := time.NewTimer(15 * time.Second)
	detected := false
	for !detected {
		select {
		case <-ctx.Done():
			waitTimer.Stop()
			return LiveSignalCalibration{}, e.Config(), ctx.Err()
		case <-waitTimer.C:
			return LiveSignalCalibration{}, e.Config(), errors.New("no live signal detected within 15 seconds — key up on the target frequency and try again")
		case snap, ok := <-sub:
			if !ok {
				waitTimer.Stop()
				return LiveSignalCalibration{}, e.Config(), errors.New("telemetry stream closed")
			}
			if snap.SquelchOpen || snap.QuietingDB >= 5.0 {
				detected = true
			}
		}
	}
	waitTimer.Stop()

	// Phase 2: Sweep RF gain around current/baseline gain (when rtl_tcp live gain is active).
	// Settle strictly exceeds rtl_tcp's worst-case 546 ms USB block @ 240 kSPS!
	settle := 350 * time.Millisecond
	if sampleRate <= 288000 {
		settle = 850 * time.Millisecond
	}

	bestGain := curGain
	bestQuiet := -1e9
	bestCarrier := -120.0
	bestRSSI := uint8(0)
	bestClip := 0.0
	bestValid := false
	rfSwept := false
	var steps []LiveCalibStep

	if gc != nil {
		rfSwept = true
		_, baseIdx := sdr.SnapR820TGain(curGain)
		maxAllowedIdx := len(sdr.R820TGainSteps) - 1
		for i, v := range sdr.R820TGainSteps {
			if v <= 42.1 {
				maxAllowedIdx = i
			}
		}
		// Test [current, -2 steps, -1 step, +1 step, +2 steps] around current gain.
		offsets := []int{0, -2, -1, 1, 2}
		seenIdx := make(map[int]bool)
		var candidates []float64
		for _, off := range offsets {
			idx := baseIdx + off
			if idx < 0 {
				idx = 0
			}
			if idx > maxAllowedIdx {
				idx = maxAllowedIdx
			}
			if !seenIdx[idx] {
				seenIdx[idx] = true
				candidates = append(candidates, sdr.R820TGainSteps[idx])
			}
		}

		for idx, g := range candidates {
			setStatus(fmt.Sprintf("Signal locked! Sweeping RF gain %.1f dB (%d/%d) — keep keyed & talking...", g, idx+1, len(candidates)))
			if err := gc.SetGainDB(g); err != nil {
				continue
			}
			if gm != nil {
				gm.SetState(gm.Mode(), g, 0)
			}

			// Settle past USB block latency.
			st := time.NewTimer(settle)
		liveSettle:
			for {
				select {
				case <-ctx.Done():
					st.Stop()
					return LiveSignalCalibration{}, e.Config(), ctx.Err()
				case <-sub:
				case <-st.C:
					break liveSettle
				}
			}
			st.Stop()

			// Measure >= 15 active frames (deadline 1400 ms > 546 ms rtl_tcp block @ 240 kSPS!).
			var qVals, carVals, wbVals []float64
			var rssiSum, maxClip float64
			mt := time.NewTimer(1400 * time.Millisecond)
		liveMeasure:
			for len(qVals) < 15 {
				select {
				case <-ctx.Done():
					mt.Stop()
					return LiveSignalCalibration{}, e.Config(), ctx.Err()
				case snap, ok := <-sub:
					if !ok {
						break liveMeasure
					}
					if snap.SquelchOpen || snap.QuietingDB >= 4.0 {
						qVals = append(qVals, snap.QuietingDB)
						carVals = append(carVals, snap.CarrierDBFS)
						wbVals = append(wbVals, snap.WidebandDBFS)
						rssiSum += float64(snap.RSSI)
						if snap.ADCClipPercent > maxClip {
							maxClip = snap.ADCClipPercent
						}
					}
				case <-mt.C:
					break liveMeasure
				}
			}
			mt.Stop()

			if len(qVals) < 4 {
				// User unkeyed mid-sweep; stop sweeping and use best so far.
				break
			}
			medQ := medianFloat64(qVals)
			medCar := medianFloat64(carVals)
			medWB := medianFloat64(wbVals)
			avgRSSI := uint8(math.Round(rssiSum / float64(len(qVals))))
			steps = append(steps, LiveCalibStep{
				GainDB:         g,
				QuietingDB:     math.Round(medQ*10) / 10,
				CarrierDBFS:    math.Round(medCar*10) / 10,
				WidebandDBFS:   math.Round(medWB*10) / 10,
				RSSI:           avgRSSI,
				ADCClipPercent: math.Round(maxClip*100) / 100,
				Samples:        len(qVals),
			})

			// Score: strongly prefer 0% clipping (< 0.1%), then highest FM Quieting (SNR).
			// Within 0.8 dB quieting tie, prefer lower RF gain for extra headroom.
			clean := maxClip < 0.1
			prevClean := bestClip < 0.1
			better := false
			if !bestValid {
				better = true
			} else if clean && !prevClean {
				better = true
			} else if clean == prevClean {
				if medQ > bestQuiet+0.8 {
					better = true
				} else if math.Abs(medQ-bestQuiet) <= 0.8 && g < bestGain {
					better = true
				}
			}
			if better {
				bestValid = true
				bestGain = g
				bestQuiet = medQ
				bestCarrier = medCar
				bestRSSI = avgRSSI
				bestClip = maxClip
			}
		}

		// Lock in winning RF gain and let USB settle before measuring voice audio level.
		_ = gc.SetGainDB(bestGain)
		st := time.NewTimer(settle)
	postLockSettle:
		for {
			select {
			case <-ctx.Done():
				st.Stop()
				return LiveSignalCalibration{}, e.Config(), ctx.Err()
			case <-sub:
			case <-st.C:
				break postLockSettle
			}
		}
		st.Stop()
	}

	// Phase 3: Measure 3–5 seconds of active pre-AGC speech RMS, deviation, quieting, and PL SNR.
	setStatus(fmt.Sprintf("Measuring voice & squelch quality at %.1f dB — keep speaking normally for 3–5s...", bestGain))
	var speechLinSum float64
	var speechFrames int
	var qVals, carVals, plSNRVals, peakKHzVals []float64
	var rssiSum, maxAudioClip float64
	var inactiveStreak int
	audioDeadline := time.NewTimer(5000 * time.Millisecond)
audioLoop:
	for speechFrames < 150 {
		select {
		case <-ctx.Done():
			audioDeadline.Stop()
			return LiveSignalCalibration{}, e.Config(), ctx.Err()
		case snap, ok := <-sub:
			if !ok {
				break audioLoop
			}
			if snap.SquelchOpen || snap.QuietingDB >= 4.0 {
				inactiveStreak = 0
				qVals = append(qVals, snap.QuietingDB)
				carVals = append(carVals, snap.CarrierDBFS)
				rssiSum += float64(snap.RSSI)
				if snap.ADCClipPercent > maxAudioClip {
					maxAudioClip = snap.ADCClipPercent
				}
				if snap.CTCSSSNRDB > 0 {
					plSNRVals = append(plSNRVals, snap.CTCSSSNRDB)
				}
				if snap.OutPeakDevHz > 0 {
					peakKHzVals = append(peakKHzVals, snap.OutPeakDevHz/1000.0)
				}
				// Average active speech frames (> -38 dBFS), ignoring pauses between words.
				if snap.PreAGCAudioRMSDBFS > -38.0 {
					speechLinSum += math.Pow(10.0, snap.PreAGCAudioRMSDBFS/10.0)
					speechFrames++
				}
			} else if speechFrames >= 25 {
				// Operator unkeyed after speaking at least 0.5s; wait ~400 ms (20 frames) then finish cleanly.
				inactiveStreak++
				if inactiveStreak >= 20 {
					break audioLoop
				}
			}
		case <-audioDeadline.C:
			break audioLoop
		}
	}
	audioDeadline.Stop()

	if !bestValid && len(qVals) > 0 {
		bestQuiet = medianFloat64(qVals)
		bestCarrier = medianFloat64(carVals)
		bestRSSI = uint8(math.Round(rssiSum / float64(len(qVals))))
		bestClip = maxAudioClip
	}
	medPLSNR := 0.0
	if len(plSNRVals) > 0 {
		medPLSNR = math.Round(medianFloat64(plSNRVals)*10) / 10
	}
	p85PeakKHz := 0.0
	if len(peakKHzVals) > 0 {
		p85PeakKHz = math.Round(medianFloat64(peakKHzVals)*100) / 100
	}

	recAudioGain := curAudioGain
	measuredAudioDBFS := -120.0
	audioNote := "No voice modulation detected (carrier only) — audio gain kept unchanged."
	if speechFrames >= 5 {
		measuredAudioDBFS = 10.0 * math.Log10(speechLinSum/float64(speechFrames)+1e-12)
		// Target pre-AGC speech RMS of -19.0 dBFS (~3.0 kHz chan_voter nominal peaks).
		deltaDB := -19.0 - measuredAudioDBFS
		rec := curAudioGain * math.Pow(10.0, deltaDB/20.0)
		if rec < 0.30 {
			rec = 0.30
		} else if rec > 2.50 {
			rec = 2.50
		}
		recAudioGain = math.Round(rec*20.0) / 20.0 // 0.05x resolution
		audioNote = fmt.Sprintf("Voice RMS %.1f dBFS (%d frames, %.1fs speech) -> tuned audio_gain to %.2fx (target -19 dBFS / 3.0 kHz).",
			measuredAudioDBFS, speechFrames, float64(speechFrames)*0.02, recAudioGain)
	}

	// Cap MaxGainCeilingDB below any higher tested step that degraded quieting (>2.5 dB drop) or clipped!
	maxCeiling, _ := sdr.SnapR820TGain(bestGain + 3.5)
	for _, st := range steps {
		if st.GainDB > bestGain && (st.ADCClipPercent >= 0.1 || st.QuietingDB < bestQuiet-2.5) {
			if bestGain < maxCeiling {
				maxCeiling = bestGain
			}
		}
	}
	if maxCeiling > 42.1 {
		maxCeiling = 42.1
	}
	if maxCeiling < bestGain {
		maxCeiling = bestGain
	}

	// Evaluate & calibrate squelch thresholds against the live test signal (and idle baseline if available).
	e.mu.Lock()
	nextSql := e.cfg.Squelch
	idleChDBFS := -120.0
	if e.rfBaseline != nil {
		idleChDBFS = e.rfBaseline.ChannelDBFS
	}
	e.mu.Unlock()

	sqlNotes := ""
	if bestCarrier > -100.0 {
		// Ensure Carrier Open stays safely below this live signal (at least 6 dB margin)
		// while staying above the idle channel floor if known.
		wantOpen := nextSql.CarrierOpenDBFS
		if wantOpen > bestCarrier-6.0 {
			wantOpen = math.Round(bestCarrier - 6.0)
		}
		if idleChDBFS > -100.0 && wantOpen < idleChDBFS+3.0 && bestCarrier > idleChDBFS+6.0 {
			wantOpen = math.Round(idleChDBFS + 3.0)
		}
		if wantOpen < -75.0 {
			wantOpen = -75.0
		} else if wantOpen > -35.0 {
			wantOpen = -35.0
		}
		nextSql.CarrierOpenDBFS = wantOpen
		nextSql.CarrierCloseDBFS = wantOpen - 3.0
	}
	if bestQuiet >= 18.0 {
		qMax := math.Round(bestQuiet + 4.0)
		if qMax < 25.0 {
			qMax = 25.0
		} else if qMax > 40.0 {
			qMax = 40.0
		}
		nextSql.QuietingMaxDB = qMax
	}
	sqlNotes = fmt.Sprintf(" Squelch calibrated: Carrier %.0f/%.0f dBFS, QuietingMax %.0f dB.",
		nextSql.CarrierOpenDBFS, nextSql.CarrierCloseDBFS, nextSql.QuietingMaxDB)

	if gm != nil {
		// Preserve user's chosen gain mode (prefer manual over hw_agc; never force smart_auto).
		targetMode := gm.Mode()
		if targetMode == "hw_agc" || targetMode == "" {
			targetMode = "manual"
		}
		gm.SetState(targetMode, bestGain, maxCeiling)
	}
	if pipe != nil {
		pipe.SetAudioGain(recAudioGain)
		pipe.UpdateSquelchConfig(nextSql)
		pipe.ResetSquelchNoiseFloor()
	}

	rfNote := fmt.Sprintf("Quieting %.1f dB (RSSI %d, Car %.1f dBFS, PL SNR %.1f dB, Clip %.1f%%) at %.1f dB RF gain (ceiling %.1f dB).",
		bestQuiet, bestRSSI, bestCarrier, medPLSNR, bestClip, bestGain, maxCeiling)
	if !rfSwept {
		rfNote += " (Fixed Low-Latency USB gain — uncheck Low-Latency USB to also sweep RF gain steps.)"
	} else if bestQuiet < 10.0 {
		rfNote += " Weak signal — consider a 2m bandpass filter/preamp or higher antenna."
	}

	result := LiveSignalCalibration{
		CalibratedAt:         time.Now().UTC(),
		OptimalRFGainDB:      bestGain,
		MaxGainCeilingDB:     maxCeiling,
		MeasuredQuietingDB:   math.Round(bestQuiet*10) / 10,
		MeasuredCarrierDBFS:  math.Round(bestCarrier*10) / 10,
		MeasuredRSSI:         bestRSSI,
		MeasuredADCClipPct:   math.Round(bestClip*100) / 100,
		MeasuredCTCSSSNRDB:   medPLSNR,
		MeasuredAudioRMSDBFS: math.Round(measuredAudioDBFS*10) / 10,
		MeasuredPeakDevKHz:   p85PeakKHz,
		RecommendedAudioGain: recAudioGain,
		AudioSamplesUsed:     speechFrames,
		RFGainSwept:          rfSwept,
		Steps:                steps,
		Notes:                rfNote + sqlNotes + " " + audioNote,
	}

	e.mu.Lock()
	if e.cfg.SDR.GainMode == "hw_agc" || e.cfg.SDR.GainMode == "" {
		e.cfg.SDR.GainMode = "manual"
	}
	e.cfg.SDR.GainDB = bestGain
	e.cfg.SDR.GainMaxDB = maxCeiling
	e.cfg.DSP.AudioGain = recAudioGain
	e.cfg.Squelch = nextSql
	rCopy := result
	e.liveCalib = &rCopy
	cfg := e.cfg
	e.mu.Unlock()

	return result, cfg, nil
}

func (e *Engine) State() StateSnapshot {
	e.mu.RLock()
	running := e.running
	srcName := e.sourceName
	started := e.startedAt
	lastErr := e.lastErr
	vcli := e.voterCli
	lastV := e.lastVoter
	gpsMgr := e.gpsMgr
	lastG := e.lastGPS
	liveGain := e.gainCtrl != nil
	calibrating := e.calibrating
	calibStatus := e.calibrateStatus
	var baseline *RFBaseline
	if e.rfBaseline != nil {
		b := *e.rfBaseline
		baseline = &b
	}
	var liveCalib *LiveSignalCalibration
	if e.liveCalib != nil {
		c := *e.liveCalib
		liveCalib = &c
	}
	var lastAudioCheck *AudioCheckRecord
	if e.lastAudioCheck != nil {
		ac := *e.lastAudioCheck
		lastAudioCheck = &ac
	}
	dp := e.dtmfParrot
	cfgParrot := e.cfg.Parrot
	e.mu.RUnlock()

	var parrotStat ParrotStatus
	if dp != nil {
		parrotStat = dp.Status(time.Now())
	} else {
		parrotStat = ParrotStatus{Enabled: cfgParrot.Enabled, TriggerCode: cfgParrot.DTMFCode, StatusText: "Stopped"}
	}

	vstat := lastV
	if vcli != nil {
		vstat = vcli.Status()
	}
	gstat := lastG
	if gpsMgr != nil {
		gstat = gpsMgr.Status()
	} else if gstat.State == "" {
		gstat.State = gps.StateDisabled
	}

	e.recMu.Lock()
	rec := e.recording
	autoRec := e.autoRec
	autoParrot := e.autoParrot
	voterPlaying := e.voterPlaying
	recSamps := len(e.recSamples)
	recSeq := e.recSeq
	e.recMu.Unlock()

	e.iqRecMu.Lock()
	iqRec := e.iqRecOn
	iqBytes := len(e.iqRecBytes)
	iqRate := e.iqRecRate
	e.iqRecMu.Unlock()
	var iqSecs float64
	if iqRate > 0 && iqBytes > 0 {
		iqSecs = float64(iqBytes/2) / float64(iqRate)
	}

	latest, hasLatest := e.hub.Latest()

	return StateSnapshot{
		Version:           e.version,
		OS:                runtime.GOOS,
		Arch:              runtime.GOARCH,
		Running:           running,
		SourceName:        srcName,
		StartedAt:         started,
		LastError:         lastErr,
		Recording:         rec,
		AutoRecord:        autoRec,
		AutoParrot:        autoParrot,
		VoterPlaying:      voterPlaying,
		RecordedSecs:      float64(recSamps) / float64(audio.SampleRateHz),
		HasRecording:      recSamps > 0,
		CaptureSeq:        recSeq,
		IQRecording:       iqRec,
		IQRecordedSecs:    iqSecs,
		HasIQRecording:    iqBytes > 0,
		IQSampleRateHz:    iqRate,
		LiveGainSupported: liveGain,
		Calibrating:       calibrating,
		CalibrateStatus:   calibStatus,
		RFBaseline:        baseline,
		LiveCalibration:   liveCalib,
		Voter:             vstat,
		GPS:               gstat,
		Parrot:            parrotStat,
		LastAudioCheck:    lastAudioCheck,
		Latest:            latest,
		HasTelemetry:      hasLatest,
	}
}

// ExportDiagnosticJSON returns a redacted diagnostic bundle for troubleshooting.
func (e *Engine) ExportDiagnosticJSON() ([]byte, error) {
	return e.ExportDiagnosticJSONWithAudit(nil)
}

func (e *Engine) ExportDiagnosticJSONWithAudit(recentAudit any) ([]byte, error) {
	e.mu.RLock()
	safeCfg := e.cfg
	lastErr := e.lastErr
	vcli := e.voterCli
	lastV := e.lastVoter
	gpsMgr := e.gpsMgr
	lastG := e.lastGPS
	dp := e.dtmfParrot
	pipe := e.pipeline
	liveGain := e.gainCtrl != nil
	var lastAC *AudioCheckRecord
	if e.lastAudioCheck != nil {
		cp := *e.lastAudioCheck
		lastAC = &cp
	}
	var rfBase *RFBaseline
	if e.rfBaseline != nil {
		cp := *e.rfBaseline
		rfBase = &cp
	}
	var liveCal *LiveSignalCalibration
	if e.liveCalib != nil {
		cp := *e.liveCalib
		liveCal = &cp
	}
	e.mu.RUnlock()

	effDeemph := safeCfg.DSP.Deemphasis
	if pipe != nil {
		effDeemph = pipe.EffectiveDeemphasis()
	}

	if safeCfg.Voter.ClientPassword != "" {
		safeCfg.Voter.ClientPassword = "***REDACTED***"
	}
	if safeCfg.Voter.HostPassword != "" {
		safeCfg.Voter.HostPassword = "***REDACTED***"
	}
	if safeCfg.Email.Password != "" {
		safeCfg.Email.Password = "***REDACTED***"
	}
	if safeCfg.Webhook.URL != "" {
		safeCfg.Webhook.URL = "***REDACTED***"
	}
	if safeCfg.Webhook.AuthToken != "" {
		safeCfg.Webhook.AuthToken = "***REDACTED***"
	}
	if safeCfg.Webhook.UserKey != "" {
		safeCfg.Webhook.UserKey = "***REDACTED***"
	}

	vstat := lastV
	if vcli != nil {
		vstat = vcli.Status()
	}
	gstat := lastG
	if gpsMgr != nil {
		gstat = gpsMgr.Status()
	} else if gstat.State == "" {
		gstat.State = gps.StateDisabled
	}

	var pstat ParrotStatus
	if dp != nil {
		pstat = dp.Status(time.Now())
	} else {
		pstat = ParrotStatus{
			Enabled:      safeCfg.Parrot.Enabled,
			TriggerCode:  safeCfg.Parrot.DTMFCode,
			Preset:       safeCfg.Parrot.Preset,
			VoiceEngine:  safeCfg.Parrot.VoiceEngine,
			VoiceProfile: safeCfg.Parrot.VoiceProfile,
			StatusText:   "Stopped",
		}
	}

	bundle := DiagnosticBundle{
		Version:             e.version,
		OS:                  runtime.GOOS,
		Arch:                runtime.GOARCH,
		GeneratedAt:         time.Now().UTC(),
		EffectiveDeemphasis: effDeemph,
		LiveGainCapable:     liveGain,
		Config:              safeCfg,
		Voter:               vstat,
		GPS:                 gstat,
		Parrot:              pstat,
		LastAudioCheck:      lastAC,
		RFBaseline:          rfBase,
		LiveCalib:           liveCal,
		RecentAudit:         recentAudit,
		LastError:           lastErr,
		Snapshots:           e.hub.History(),
	}
	return json.MarshalIndent(bundle, "", "  ")
}
