package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	LastAudioCheck    *AudioCheckRecord      `json:"last_audio_check,omitempty"`
	Latest            telemetry.Snapshot     `json:"latest"`
	HasTelemetry      bool                   `json:"has_telemetry"`
}

// DiagnosticBundle is exported by CLI (--diag-out) and Web UI ("Download Diagnostics").
type DiagnosticBundle struct {
	Version     string               `json:"version"`
	OS          string               `json:"os"`
	Arch        string               `json:"arch"`
	GeneratedAt time.Time            `json:"generated_at"`
	Config      config.Config        `json:"config"`
	Voter       voter.Status         `json:"voter"`
	GPS         gps.Status           `json:"gps"`
	LastError   string               `json:"last_error,omitempty"`
	Snapshots   []telemetry.Snapshot `json:"snapshots"`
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
	gpsMgr                *gps.Manager
	lastGPS               gps.Status
	onGPSAnomaly          func(gps.AnomalyEvent)
	onHealthFault         func(kind, severity, details string)
	onDigitalInterference func(DigitalInterferenceEvent)
	onAudioCheck          func(AudioCheckRecord)
	lastAudioCheck        *AudioCheckRecord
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
	recMu          sync.Mutex
	recording      bool
	autoRec        bool
	autoParrot     bool
	autoRecActive  bool
	recSeq         uint64
	recSamples     []int16
	maxRecSamps    int
	voterPlaying   bool
	playbackCancel context.CancelFunc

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
	e.mu.RLock()
	fn := e.onHealthFault
	e.mu.RUnlock()
	if fn != nil {
		fn(kind, severity, details)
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
		voterCli, err = voter.NewUDPClient(cfg.Voter, clock)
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
			})
		}
	}

	var gainCtrl sdr.GainController
	if gc, ok := src.(sdr.GainController); ok && gc.SupportsLiveGain() {
		gainCtrl = gc
	}
	gainMgr := NewSmartGainController(cfg.SDR.GainMode, cfg.SDR.GainDB, cfg.SDR.GainMaxDB)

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
	dtmfParrot := newDTMFParrotState(cfg.Parrot)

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
		e.pipeline = nil
		e.gainCtrl = nil
		e.calibrating = false
		e.calibrateStatus = ""
		e.lastVoter = finalVoter
		e.lastGPS = finalGPS
		e.mu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		filled := 0
		for filled < len(iqBuf) {
			n, rerr := src.ReadIQ(iqBuf[filled:])
			filled += n
			if rerr != nil {
				if errors.Is(rerr, io.EOF) || ctx.Err() != nil {
					return
				}
				readErrors++
				msg := fmt.Sprintf("iq read error: %v", rerr)
				e.setError(msg)
				e.emitHealthFault("sdr_read_error", "critical", fmt.Sprintf("SDR capture stopped on %s: %v", src.Name(), rerr))
				return
			}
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

		// Stream 20 ms G.711 mu-law + RSSI frames to chan_voter when squelch/PL is open
		// (unless a manual/auto parrot playback clip is currently transmitting over voter).
		// In strict RTCM GPS voting mode (!GeneralPurpose), voting TX is gated on GPS lock/holdover:
		// when lock expires, drop COR cleanly and resume automatically upon re-lock.
		votingAllowed := true
		if !cfg.Voter.GeneralPurpose {
			votingAllowed = gpsMgr != nil && gpsMgr.Tracker().IsVotingAllowed()
		}
		if voterCli != nil && !e.isVoterPlaying() {
			if votingAllowed && res.Squelch.SquelchOpen {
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
				if prevVoterAuth && !vst.Authenticated {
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
		e.handleAutoRecord(res.Squelch.SquelchOpen, prevSquelchOpen)
		e.recordAudio(res.PCM16[:])
		now := time.Now().UTC()
		if rec, replyMulaw := dtmfParrot.ProcessFrame(now, res.PCM16[:], res.Squelch.SquelchOpen, prevSquelchOpen, e.isVoterPlaying()); rec != nil {
			if len(replyMulaw) > 0 && voterCli != nil {
				if err := e.playMulawOverVoter(350*time.Millisecond, replyMulaw); err != nil {
					rec.PlaybackSent = false
				}
			} else {
				rec.PlaybackSent = false
			}
			e.recordAudioCheck(*rec)
		}
		prevSquelchOpen = res.Squelch.SquelchOpen

		// Smart Auto RF Gain (fast anti-clip protection + slow non-pumping recovery).
		if res.Squelch.DigitalModeDetected {
			if !prevDigitalDetected && (lastDigitalLogAt.IsZero() || now.Sub(lastDigitalLogAt) >= 15*time.Second) {
				lastDigitalLogAt = now
				actionLabel := "logged only"
				if res.Squelch.DigitalGated {
					actionLabel = "squelch gated"
				}
				details := fmt.Sprintf("Detected %s digital interference on %.4f MHz (%s, confidence %.0f%%, carrier %.1f dBFS, quieting %.1f dB, PL matched=%t)",
					res.Squelch.DigitalModeType, float64(cfg.SDR.FrequencyHz)/1e6, actionLabel,
					res.Squelch.DigitalConfidence*100, res.Squelch.CarrierDBFS, res.Squelch.RawQuietingDB, res.CTCSS.Matched)
				e.emitDigitalInterference(DigitalInterferenceEvent{
					Timestamp:   now,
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
			if newGain, changed := gainMgr.Update(now, res.ADCClipPercent, res.WidebandDBFS, res.Squelch.CarrierDBFS, res.Squelch.SquelchOpen); changed {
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
			Timestamp:           now,
			Backend:             src.Name(),
			FrequencyHz:         cfg.SDR.FrequencyHz,
			SampleRateHz:        src.SampleRateHz(),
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
	cancel := e.playbackCancel
	e.recMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// PlayRecordedOverVoter streams the captured WAV clip over the authenticated AllStarLink
// chan_voter link at 20 ms cadence (with a closing RSSI=0 frame on finish or cancel).
func (e *Engine) PlayRecordedOverVoter(initialDelay time.Duration) error {
	e.mu.RLock()
	running := e.running
	vcli := e.voterCli
	e.mu.RUnlock()

	if !running || vcli == nil {
		return errors.New("start receiver with AllStarLink chan_voter enabled first")
	}
	if !vcli.Status().Authenticated {
		return errors.New("AllStarLink chan_voter is not authenticated yet")
	}

	e.recMu.Lock()
	if e.voterPlaying {
		e.recMu.Unlock()
		return errors.New("repeater playback is already in progress")
	}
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
	samples := make([]int16, n)
	copy(samples, e.recSamples[:n])
	ctx, cancel := context.WithCancel(context.Background())
	e.voterPlaying = true
	e.playbackCancel = cancel
	e.recMu.Unlock()

	go func() {
		defer func() {
			cancel()
			e.recMu.Lock()
			e.voterPlaying = false
			e.playbackCancel = nil
			e.recMu.Unlock()
		}()

		if initialDelay > 0 {
			timer := time.NewTimer(initialDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}

		// Stream 20 ms G.711 mu-law frames spaced in real time so live RX/voter pacing stays smooth.
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()

		var pcmFrame [dsp.AudioFrameSamples]int16
		var mulaw [dsp.AudioFrameSamples]byte
		sentAny := false

		for off := 0; off < len(samples); off += dsp.AudioFrameSamples {
			select {
			case <-ctx.Done():
				goto sendClose
			default:
			}

			end := off + dsp.AudioFrameSamples
			if end > len(samples) {
				end = len(samples)
			}
			for i := range pcmFrame {
				pcmFrame[i] = 0
			}
			copy(pcmFrame[:], samples[off:end])
			dsp.EncodeMulaw(pcmFrame[:], mulaw[:])

			if err := vcli.SendAudioFrame(voter.Frame{
				RSSI:  240,
				Mulaw: mulaw,
			}); err != nil {
				goto sendClose
			}
			sentAny = true

			select {
			case <-ctx.Done():
				goto sendClose
			case <-ticker.C:
			}
		}

	sendClose:
		if sentAny {
			var quiet voter.Frame
			quiet.RSSI = 0
			for i := range quiet.Mulaw {
				quiet.Mulaw[i] = 0xFF // mu-law silence
			}
			_ = vcli.SendAudioFrameNow(quiet)
		}
	}()

	return nil
}

func (e *Engine) handleAutoRecord(squelchOpen, prevOpen bool) {
	triggerParrot := false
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
			}
		}
	}
	e.recMu.Unlock()

	if triggerParrot {
		// Wait 1.5s after unkey so repeater courtesy tone clears before playing back.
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

// CalibrateRFBaseline probes the idle RF environment across R820T gain steps (up to 42.1 dB)
// to find the highest weak-signal-friendly baseline gain with 0% idle ADC clipping.
func (e *Engine) CalibrateRFBaseline(ctx context.Context) (RFBaseline, config.Config, error) {
	e.mu.Lock()
	if !e.running || e.gainCtrl == nil || e.gainMgr == nil {
		e.mu.Unlock()
		return RFBaseline{}, e.Config(), errors.New("start a live RTL-SDR or rtl_tcp receiver first before calibrating RF baseline")
	}
	if e.calibrating {
		e.mu.Unlock()
		return RFBaseline{}, e.Config(), errors.New("RF calibration is already in progress")
	}
	e.calibrating = true
	e.calibrateStatus = "Probing idle RF noise floor across R820T gain steps (do not transmit)..."
	gc := e.gainCtrl
	gm := e.gainMgr
	pipe := e.pipeline
	sampleRate := e.cfg.SDR.SampleRateHz
	e.mu.Unlock()

	gm.SetPaused(true)
	defer func() {
		if pipe != nil {
			pipe.ResetSquelchNoiseFloor()
		}
		gm.SetPaused(false)
		e.mu.Lock()
		e.calibrating = false
		e.calibrateStatus = ""
		e.mu.Unlock()
	}()

	sub, unsub := e.hub.Subscribe(64)
	defer unsub()

	settle := 250 * time.Millisecond
	if sampleRate <= 288000 {
		settle = 480 * time.Millisecond
	}

	// 8 well-spaced R820T gain steps (~6s worst-case even at 288 kSPS, well under 25s timeout).
	probes := []float64{40.2, 36.4, 32.8, 28.0, 22.9, 16.6, 8.7, 0.0}
	var chosenGain float64
	var chosenWB, chosenCar, chosenClip float64
	found := false

	for idx, g := range probes {
		e.mu.Lock()
		e.calibrateStatus = fmt.Sprintf("Probing idle RF at %.1f dB (step %d/%d)...", g, idx+1, len(probes))
		e.mu.Unlock()

		if err := gc.SetGainDB(g); err != nil {
			return RFBaseline{}, e.Config(), fmt.Errorf("set probe gain %.1f dB: %w", g, err)
		}
		gm.SetState(gm.Mode(), g, 0)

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

		// Measure fresh frames at this gain step.
		var wbSum, carSum, maxClip float64
		var count int
		measureDeadline := time.NewTimer(700 * time.Millisecond)
	measureLoop:
		for count < 6 {
			select {
			case <-ctx.Done():
				measureDeadline.Stop()
				return RFBaseline{}, e.Config(), ctx.Err()
			case snap, ok := <-sub:
				if !ok {
					break measureLoop
				}
				wbSum += snap.WidebandDBFS
				carSum += snap.CarrierDBFS
				if snap.ADCClipPercent > maxClip {
					maxClip = snap.ADCClipPercent
				}
				count++
			case <-measureDeadline.C:
				break measureLoop
			}
		}
		measureDeadline.Stop()
		if count == 0 {
			continue
		}
		avgWB := wbSum / float64(count)
		avgCar := carSum / float64(count)

		chosenGain = g
		chosenWB = avgWB
		chosenCar = avgCar
		chosenClip = maxClip

		// Require 0% clipping and ~11 dB idle wideband headroom so weak distant HTs keep full sensitivity.
		if maxClip < 0.05 && avgWB <= -11.0 {
			found = true
			break
		}
	}

	if !found {
		chosenGain = 0.0
	}
	maxCeiling := chosenGain
	if chosenWB <= -15.0 {
		maxCeiling, _ = sdr.SnapR820TGain(chosenGain + 3.5)
	}
	if maxCeiling > 42.1 {
		maxCeiling = 42.1
	}
	if maxCeiling < chosenGain {
		maxCeiling = chosenGain
	}

	label, notes := classifyRFEnvironment(chosenGain, chosenWB, chosenClip)
	baseline := RFBaseline{
		CalibratedAt:     time.Now().UTC(),
		RecommendedGain:  chosenGain,
		MaxGainCeilingDB: maxCeiling,
		WidebandDBFS:     chosenWB,
		ChannelDBFS:      chosenCar,
		ADCClipPercent:   chosenClip,
		SampleRateHz:     sampleRate,
		EnvironmentLabel: label,
		Notes:            notes,
	}

	_ = gc.SetGainDB(chosenGain)
	targetMode := gm.Mode()
	if targetMode == "hw_agc" || targetMode == "" {
		targetMode = "manual"
	}
	gm.SetState(targetMode, chosenGain, maxCeiling)
	if pipe != nil {
		pipe.ResetSquelchNoiseFloor()
	}

	e.mu.Lock()
	e.cfg.SDR.GainMode = targetMode
	e.cfg.SDR.GainDB = chosenGain
	e.cfg.SDR.GainMaxDB = maxCeiling
	bCopy := baseline
	e.rfBaseline = &bCopy
	cfg := e.cfg
	e.mu.Unlock()

	return baseline, cfg, nil
}

// CalibrateLiveSignal waits for a live keyed transmission (e.g. a weak/distant handheld or mobile),
// sweeps RF gain steps around the current baseline to maximize FM Quieting (SNR) with 0% ADC clipping,
// and measures pre-AGC voice RMS to tune dsp.audio_gain cleanly for 3.5 kHz deviation.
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
	e.calibrateStatus = "Waiting for live TX... Key up and speak normally for 4–6 seconds!"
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
	setStatus := func(msg string) {
		e.mu.Lock()
		e.calibrateStatus = msg
		e.mu.Unlock()
	}
	defer func() {
		if pipe != nil {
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

	// Phase 1: Wait up to 12 seconds for a live keyed signal (squelch open or >= 6 dB quieting).
	waitTimer := time.NewTimer(12 * time.Second)
	detected := false
	for !detected {
		select {
		case <-ctx.Done():
			waitTimer.Stop()
			return LiveSignalCalibration{}, e.Config(), ctx.Err()
		case <-waitTimer.C:
			return LiveSignalCalibration{}, e.Config(), errors.New("no live signal detected within 12 seconds — key up on the target frequency and try again")
		case snap, ok := <-sub:
			if !ok {
				waitTimer.Stop()
				return LiveSignalCalibration{}, e.Config(), errors.New("telemetry stream closed")
			}
			if snap.SquelchOpen || snap.QuietingDB >= 6.0 {
				detected = true
			}
		}
	}
	waitTimer.Stop()

	// Phase 2: Sweep RF gain around current/baseline gain to maximize weak-signal FM Quieting with 0% clip.
	settle := 240 * time.Millisecond
	if sampleRate <= 288000 {
		settle = 550 * time.Millisecond
	}

	bestGain := curGain
	bestQuiet := -1e9
	bestCarrier := -120.0
	bestRSSI := uint8(0)
	bestClip := 0.0
	bestValid := false

	if gc != nil {
		setStatus("Signal detected! Sweeping RF gain for peak weak-signal quieting — keep talking...")
		_, baseIdx := sdr.SnapR820TGain(curGain)
		maxAllowedIdx := len(sdr.R820TGainSteps) - 1
		for i, v := range sdr.R820TGainSteps {
			if v <= 42.1 {
				maxAllowedIdx = i
			}
		}
		// Test [current, +1 step, +2 steps (for weak HTs), -1 step, -2 steps (if strong/intermod)]
		offsets := []int{0, 1, 2, -1, -2}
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

		for _, g := range candidates {
			if err := gc.SetGainDB(g); err != nil {
				continue
			}
			if gm != nil {
				gm.SetState(gm.Mode(), g, 0)
			}

			// Settle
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

			// Measure 8 frames (~160 ms) while keyed
			var qSum, carSum, rssiSum, maxClip float64
			var activeCount int
			mt := time.NewTimer(450 * time.Millisecond)
		liveMeasure:
			for activeCount < 8 {
				select {
				case <-ctx.Done():
					mt.Stop()
					return LiveSignalCalibration{}, e.Config(), ctx.Err()
				case snap, ok := <-sub:
					if !ok {
						break liveMeasure
					}
					if snap.SquelchOpen || snap.QuietingDB >= 4.0 {
						qSum += snap.QuietingDB
						carSum += snap.CarrierDBFS
						rssiSum += float64(snap.RSSI)
						if snap.ADCClipPercent > maxClip {
							maxClip = snap.ADCClipPercent
						}
						activeCount++
					}
				case <-mt.C:
					break liveMeasure
				}
			}
			mt.Stop()

			if activeCount < 3 {
				// User unkeyed mid-sweep; stop sweeping and use best so far.
				break
			}
			avgQ := qSum / float64(activeCount)
			avgCar := carSum / float64(activeCount)
			avgRSSI := uint8(math.Round(rssiSum / float64(activeCount)))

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
				if avgQ > bestQuiet+0.8 {
					better = true
				} else if math.Abs(avgQ-bestQuiet) <= 0.8 && g < bestGain {
					better = true
				}
			}
			if better {
				bestValid = true
				bestGain = g
				bestQuiet = avgQ
				bestCarrier = avgCar
				bestRSSI = avgRSSI
				bestClip = maxClip
			}
		}

		// Lock in winning RF gain before measuring voice audio level.
		_ = gc.SetGainDB(bestGain)
	}

	// Phase 3: Measure pre-AGC speech RMS at optimal RF gain to calibrate Audio Output Gain.
	setStatus("Measuring voice audio level at optimal RF gain — keep speaking normally...")
	var speechLinSum float64
	var speechFrames int
	var qSum, carSum, rssiSum float64
	var activeFrames int
	audioDeadline := time.NewTimer(1800 * time.Millisecond)
audioLoop:
	for speechFrames < 45 {
		select {
		case <-ctx.Done():
			audioDeadline.Stop()
			return LiveSignalCalibration{}, e.Config(), ctx.Err()
		case snap, ok := <-sub:
			if !ok {
				break audioLoop
			}
			if snap.SquelchOpen || snap.QuietingDB >= 4.0 {
				qSum += snap.QuietingDB
				carSum += snap.CarrierDBFS
				rssiSum += float64(snap.RSSI)
				activeFrames++
				// Only average active speech frames (> -34 dBFS), ignoring pauses between words.
				if snap.PreAGCAudioRMSDBFS > -34.0 {
					speechLinSum += math.Pow(10.0, snap.PreAGCAudioRMSDBFS/10.0)
					speechFrames++
				}
			}
		case <-audioDeadline.C:
			break audioLoop
		}
	}
	audioDeadline.Stop()

	if !bestValid && activeFrames > 0 {
		bestQuiet = qSum / float64(activeFrames)
		bestCarrier = carSum / float64(activeFrames)
		bestRSSI = uint8(math.Round(rssiSum / float64(activeFrames)))
	}

	recAudioGain := curAudioGain
	measuredAudioDBFS := -120.0
	audioNote := "No voice modulation detected (carrier only) — audio gain kept unchanged."
	if speechFrames >= 5 {
		measuredAudioDBFS = 10.0 * math.Log10(speechLinSum/float64(speechFrames)+1e-12)
		// Target pre-AGC speech RMS of -15.0 dBFS (~3.5 kHz nominal peaks with ~10 dB speech crest factor).
		deltaDB := -15.0 - measuredAudioDBFS
		rec := curAudioGain * math.Pow(10.0, deltaDB/20.0)
		if rec < 0.5 {
			rec = 0.5
		} else if rec > 2.5 {
			rec = 2.5
		}
		recAudioGain = math.Round(rec*10.0) / 10.0
		audioNote = fmt.Sprintf("Voice RMS %.1f dBFS -> tuned audio_gain to %.1fx (centered for 3.5 kHz AGC).", measuredAudioDBFS, recAudioGain)
	}

	maxCeiling, _ := sdr.SnapR820TGain(bestGain + 3.5)
	if maxCeiling > 42.1 {
		maxCeiling = 42.1
	}
	if maxCeiling < bestGain {
		maxCeiling = bestGain
	}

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
		pipe.ResetSquelchNoiseFloor()
	}

	rfNote := fmt.Sprintf("Peak quieting %.1f dB (RSSI %d, Car %.1f dBFS, Clip %.1f%%) at %.1f dB RF gain.",
		bestQuiet, bestRSSI, bestCarrier, bestClip, bestGain)
	if bestQuiet < 10.0 {
		rfNote += " Weak signal — consider a 2m bandpass filter/preamp or higher antenna."
	}

	result := LiveSignalCalibration{
		CalibratedAt:         time.Now().UTC(),
		OptimalRFGainDB:      bestGain,
		MaxGainCeilingDB:     maxCeiling,
		MeasuredQuietingDB:   bestQuiet,
		MeasuredCarrierDBFS:  bestCarrier,
		MeasuredRSSI:         bestRSSI,
		MeasuredADCClipPct:   bestClip,
		MeasuredAudioRMSDBFS: measuredAudioDBFS,
		RecommendedAudioGain: recAudioGain,
		AudioSamplesUsed:     speechFrames,
		Notes:                rfNote + " " + audioNote,
	}

	e.mu.Lock()
	if e.cfg.SDR.GainMode == "hw_agc" || e.cfg.SDR.GainMode == "" {
		e.cfg.SDR.GainMode = "manual"
	}
	e.cfg.SDR.GainDB = bestGain
	e.cfg.SDR.GainMaxDB = maxCeiling
	e.cfg.DSP.AudioGain = recAudioGain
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
	e.mu.RUnlock()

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
		LastAudioCheck:    lastAudioCheck,
		Latest:            latest,
		HasTelemetry:      hasLatest,
	}
}

// ExportDiagnosticJSON returns a redacted diagnostic bundle for troubleshooting.
func (e *Engine) ExportDiagnosticJSON() ([]byte, error) {
	e.mu.RLock()
	safeCfg := e.cfg
	lastErr := e.lastErr
	vcli := e.voterCli
	lastV := e.lastVoter
	gpsMgr := e.gpsMgr
	lastG := e.lastGPS
	e.mu.RUnlock()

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

	bundle := DiagnosticBundle{
		Version:     e.version,
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		GeneratedAt: time.Now().UTC(),
		Config:      safeCfg,
		Voter:       vstat,
		GPS:         gstat,
		LastError:   lastErr,
		Snapshots:   e.hub.History(),
	}
	return json.MarshalIndent(bundle, "", "  ")
}
