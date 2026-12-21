package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/audio"
	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/dsp"
)

// AudioCheckRecord describes the most recent DTMF-triggered Audio Check & Parrot evaluation.
type AudioCheckRecord struct {
	Timestamp         time.Time `json:"timestamp"`
	TriggerCode       string    `json:"trigger_code"`
	LevelKey          string    `json:"level_key"`
	VerdictPhrase     string    `json:"verdict_phrase"`
	ActiveRMSDBFS     float64   `json:"active_rms_dbfs"`
	PeakDevKHz        float64   `json:"peak_dev_khz"`
	ClipPercent       float64   `json:"clip_pct"`
	SpeechDurationSec float64   `json:"speech_duration_sec"`
	PlaybackSent      bool      `json:"playback_sent"`
}

// ParrotStatus exposes live DTMF decoding, arming state, and playback diagnostics to the Web UI.
type ParrotStatus struct {
	Enabled      bool      `json:"enabled"`
	TriggerCode  string    `json:"trigger_code,omitempty"`
	Preset       string    `json:"preset,omitempty"`
	VoiceEngine  string    `json:"voice_engine,omitempty"`
	VoiceProfile string    `json:"voice_profile,omitempty"`
	Armed        bool      `json:"armed"`
	ArmedLeftSec float64   `json:"armed_left_sec,omitempty"`
	RecentDTMF   string    `json:"recent_dtmf,omitempty"`
	LastDTMFAt   time.Time `json:"last_dtmf_at,omitempty"`
	StatusText   string    `json:"status_text,omitempty"`
}

type dtmfParrotState struct {
	mu                 sync.RWMutex
	enabled            bool
	flatAudio          bool
	triggerCode        string
	playbackAudio      bool
	cooldown           time.Duration
	maxSamples         int
	cfg                config.ParrotConfig
	dtmf               *dsp.DTMFDetector
	seqBuf             string
	recentDTMF         string
	lastDTMFAt         time.Time
	statusText         string
	triggeredInCurTX   bool
	waitTriggerRelease bool
	dtmfGuardFrames    int
	wasToneActive      bool
	armedUntil         time.Time
	lockoutUntil       time.Time
	lastReplyAt        time.Time
	recBuf             []int16
}

func newDTMFParrotState(cfg config.ParrotConfig, flatAudio bool) *dtmfParrotState {
	code := strings.ToUpper(strings.TrimSpace(cfg.DTMFCode))
	if code == "" {
		code = "*55"
	}
	maxSec := cfg.MaxRecordSec
	if maxSec < 2 {
		maxSec = 12
	} else if maxSec > 30 {
		maxSec = 30
	}
	cd := cfg.CooldownSec
	if cd < 0 {
		cd = 15
	}
	cfg.Preset = audio.NormalizePreset(cfg.Preset)
	cfg.VoiceEngine = audio.NormalizeVoiceEngine(cfg.VoiceEngine)
	if strings.TrimSpace(cfg.VoiceProfile) == "" && (cfg.VoiceEngine == audio.EngineAuto || cfg.VoiceEngine == audio.EngineBuiltin) {
		cfg.VoiceProfile = audio.ProfileUSFemale
	}
	if cfg.VoiceSpeed <= 0 {
		cfg.VoiceSpeed = 1.0
	}

	det := dsp.NewDTMFDetector(float64(audio.SampleRateHz))
	det.SetFlatInput(flatAudio)
	stText := "Disabled"
	if cfg.Enabled {
		stText = fmt.Sprintf("Listening for %s (%s)", code, cfg.Preset)
	}
	ps := &dtmfParrotState{
		enabled:       cfg.Enabled,
		flatAudio:     flatAudio,
		triggerCode:   code,
		playbackAudio: cfg.PlaybackAudio,
		cooldown:      time.Duration(cd) * time.Second,
		maxSamples:    maxSec * audio.SampleRateHz,
		cfg:           cfg,
		dtmf:          det,
		statusText:    stText,
	}
	if cfg.Enabled && (cfg.Preset == audio.PresetCustom || (cfg.VoiceEngine != audio.EngineAuto && cfg.VoiceEngine != audio.EngineBuiltin)) {
		go ps.prewarmPrompts()
	}
	return ps
}

// prewarmPrompts renders all 6 configured phrases into the TTS cache in the background
// so *55 replies transmit immediately with zero synthesis latency.
func (p *dtmfParrotState) prewarmPrompts() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	custom := p.cfg.CustomPhrasesMap()
	for _, lvl := range audio.LevelOrder {
		_, _, _ = audio.SynthesizePromptMulaw(ctx, audio.PromptSynthesisRequest{
			Preset:        p.cfg.Preset,
			LevelKey:      lvl,
			CustomPhrases: custom,
			VoiceEngine:   p.cfg.VoiceEngine,
			VoiceProfile:  p.cfg.VoiceProfile,
			VoiceSpeed:    p.cfg.VoiceSpeed,
		})
	}
}

// UpdateConfig hot-applies updated Parrot settings (preset, voice engine/profile/speed,
// custom phrases, DTMF code, enable flag, cooldown) without restarting the SDR receiver.
func (p *dtmfParrotState) UpdateConfig(cfg config.ParrotConfig) {
	if p == nil {
		return
	}
	code := strings.ToUpper(strings.TrimSpace(cfg.DTMFCode))
	if code == "" {
		code = "*55"
	}
	maxSec := cfg.MaxRecordSec
	if maxSec < 2 {
		maxSec = 12
	} else if maxSec > 30 {
		maxSec = 30
	}
	cd := cfg.CooldownSec
	if cd < 0 {
		cd = 15
	}
	cfg.DTMFCode = code
	cfg.CooldownSec = cd
	cfg.MaxRecordSec = maxSec
	cfg.Preset = audio.NormalizePreset(cfg.Preset)
	cfg.VoiceEngine = audio.NormalizeVoiceEngine(cfg.VoiceEngine)
	if strings.TrimSpace(cfg.VoiceProfile) == "" && (cfg.VoiceEngine == audio.EngineAuto || cfg.VoiceEngine == audio.EngineBuiltin) {
		cfg.VoiceProfile = audio.ProfileUSFemale
	}
	if cfg.VoiceSpeed <= 0 {
		cfg.VoiceSpeed = 1.0
	}

	p.mu.Lock()
	p.enabled = cfg.Enabled
	p.triggerCode = code
	p.playbackAudio = cfg.PlaybackAudio
	p.cooldown = time.Duration(cd) * time.Second
	p.maxSamples = maxSec * audio.SampleRateHz
	p.cfg = cfg
	if !cfg.Enabled {
		p.statusText = "Disabled"
	} else {
		p.statusText = fmt.Sprintf("Listening for %s (%s)", code, cfg.Preset)
	}
	p.mu.Unlock()

	if cfg.Enabled && (cfg.Preset == audio.PresetCustom || (cfg.VoiceEngine != audio.EngineAuto && cfg.VoiceEngine != audio.EngineBuiltin)) {
		go p.prewarmPrompts()
	}
}

// UpdateParrotConfig updates the engine's stored ParrotConfig and hot-applies it to the
// live running DTMF Audio Check state machine immediately (no SDR restart required).
func (e *Engine) UpdateParrotConfig(pcfg config.ParrotConfig) (config.Config, error) {
	e.mu.Lock()
	nextCfg := e.cfg
	nextCfg.Parrot = pcfg
	if err := nextCfg.Validate(); err != nil {
		e.mu.Unlock()
		return e.cfg, err
	}
	e.cfg = nextCfg
	dp := e.dtmfParrot
	e.mu.Unlock()

	if dp != nil {
		dp.UpdateConfig(pcfg)
	}
	return nextCfg, nil
}

// SetFlatInput dynamically updates whether incoming 8 kHz audio is flat discriminator audio
// (no FM de-emphasis applied yet). Must be kept synchronized with pipeline.EffectiveDeemphasis()
// so chan_voter host flags (FlagFlatAudio) never cause double de-emphasis of DTMF tones.
func (p *dtmfParrotState) SetFlatInput(flat bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.flatAudio = flat
	p.dtmf.SetFlatInput(flat)
	p.mu.Unlock()
}

// ExtendLockout suppresses DTMF/parrot capture during and after any repeater TX playback
// (including Test Repeater TX, Send Over Repeater, Auto-Parrot, and *55 replies) so
// repeater TX audio leaking into SDR RX can never trigger a feedback loop.
func (p *dtmfParrotState) ExtendLockout(dur time.Duration) {
	if p == nil || dur <= 0 {
		return
	}
	until := time.Now().Add(dur)
	p.mu.Lock()
	if until.After(p.lockoutUntil) {
		p.lockoutUntil = until
	}
	p.armedUntil = time.Time{}
	p.triggeredInCurTX = false
	p.waitTriggerRelease = false
	p.dtmfGuardFrames = 0
	p.recBuf = p.recBuf[:0]
	p.mu.Unlock()
}

func (p *dtmfParrotState) SetStatusText(msg string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.statusText = msg
	p.mu.Unlock()
}

func (p *dtmfParrotState) Status(now time.Time) ParrotStatus {
	if p == nil {
		return ParrotStatus{}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.enabled {
		return ParrotStatus{
			Enabled:      false,
			TriggerCode:  p.triggerCode,
			Preset:       p.cfg.Preset,
			VoiceEngine:  p.cfg.VoiceEngine,
			VoiceProfile: p.cfg.VoiceProfile,
			StatusText:   "Disabled",
		}
	}
	armed := now.Before(p.armedUntil)
	var armedLeft float64
	if armed {
		armedLeft = math.Round(p.armedUntil.Sub(now).Seconds()*10) / 10
	}
	recent := p.recentDTMF
	if !p.lastDTMFAt.IsZero() && now.Sub(p.lastDTMFAt) > 60*time.Second {
		recent = ""
	}
	return ParrotStatus{
		Enabled:      true,
		TriggerCode:  p.triggerCode,
		Preset:       p.cfg.Preset,
		VoiceEngine:  p.cfg.VoiceEngine,
		VoiceProfile: p.cfg.VoiceProfile,
		Armed:        armed,
		ArmedLeftSec: armedLeft,
		RecentDTMF:   recent,
		LastDTMFAt:   p.lastDTMFAt,
		StatusText:   p.statusText,
	}
}

// ProcessFrame feeds one 20 ms 8 kHz PCM frame into the DTMF Audio Check state machine.
// When a triggered transmission completes with speech, it returns the evaluated AudioCheckRecord
// and the ready-to-transmit 8 kHz G.711 u-law payload (spoken verdict + optional clean parrot playback).
func (p *dtmfParrotState) ProcessFrame(now time.Time, pcm []int16, squelchOpen, prevSquelchOpen, voterPlaying bool) (*AudioCheckRecord, []byte) {
	if p == nil {
		return nil, nil
	}
	p.mu.RLock()
	enabled := p.enabled
	flatAudio := p.flatAudio
	triggerCode := p.triggerCode
	playbackAudio := p.playbackAudio
	cooldown := p.cooldown
	maxSamples := p.maxSamples
	curCfg := p.cfg
	lockoutUntil := p.lockoutUntil
	p.mu.RUnlock()

	if !enabled {
		return nil, nil
	}
	if voterPlaying || now.Before(lockoutUntil) {
		p.dtmf.Reset()
		p.seqBuf = ""
		p.triggeredInCurTX = false
		p.waitTriggerRelease = false
		p.dtmfGuardFrames = 0
		p.wasToneActive = false
		p.recBuf = p.recBuf[:0]
		return nil, nil
	}

	if squelchOpen {
		digit, toneActive := p.dtmf.ProcessFrame(pcm)
		if digit != 0 {
			p.seqBuf += string(digit)
			if len(p.seqBuf) > 12 {
				p.seqBuf = p.seqBuf[len(p.seqBuf)-12:]
			}
			p.mu.Lock()
			if now.Sub(p.lastDTMFAt) > 10*time.Second {
				p.recentDTMF = string(digit)
			} else {
				p.recentDTMF += string(digit)
				if len(p.recentDTMF) > 12 {
					p.recentDTMF = p.recentDTMF[len(p.recentDTMF)-12:]
				}
			}
			p.lastDTMFAt = now
			p.statusText = fmt.Sprintf("Decoded DTMF: %s", p.recentDTMF)
			p.mu.Unlock()

			if strings.HasSuffix(p.seqBuf, triggerCode) {
				p.triggeredInCurTX = true
				p.waitTriggerRelease = true
				p.dtmfGuardFrames = 8 // 160 ms post-trigger release guard so DTMF tails/clicks never enter recBuf
				p.seqBuf = ""
				p.recBuf = p.recBuf[:0] // Drop everything before/during trigger code
				p.SetStatusText(fmt.Sprintf("Matched %s — recording speech...", triggerCode))
			}
		}

		capturing := p.triggeredInCurTX || now.Before(p.armedUntil)
		if toneActive || digit != 0 {
			// If a DTMF tone starts mid-capture, strip the last 2 frames (40 ms) of unflagged tone onset
			// that may have entered recBuf before Goertzel confirmation fired.
			if capturing && !p.wasToneActive && len(p.recBuf) > 0 {
				trim := 2 * dsp.AudioFrameSamples
				if len(p.recBuf) <= trim {
					p.recBuf = p.recBuf[:0]
				} else {
					p.recBuf = p.recBuf[:len(p.recBuf)-trim]
				}
			}
			if p.dtmfGuardFrames < 6 {
				p.dtmfGuardFrames = 6 // 120 ms post-DTMF release guard
			}
			p.wasToneActive = true
			return nil, nil
		}

		p.wasToneActive = false
		if p.waitTriggerRelease {
			p.waitTriggerRelease = false
		}
		if p.dtmfGuardFrames > 0 {
			p.dtmfGuardFrames--
			return nil, nil
		}

		if capturing && len(p.recBuf) < maxSamples {
			rem := maxSamples - len(p.recBuf)
			if len(pcm) > rem {
				p.recBuf = append(p.recBuf, pcm[:rem]...)
			} else {
				p.recBuf = append(p.recBuf, pcm...)
			}
		}
		return nil, nil
	}

	// Squelch closed transition: evaluate any triggered or armed audio check capture.
	if prevSquelchOpen {
		p.dtmf.Reset()
		p.seqBuf = ""
		wasTriggered := p.triggeredInCurTX
		wasArmed := now.Before(p.armedUntil)
		p.triggeredInCurTX = false
		p.waitTriggerRelease = false
		p.dtmfGuardFrames = 0
		p.wasToneActive = false

		if !wasTriggered && !wasArmed {
			p.recBuf = p.recBuf[:0]
			return nil, nil
		}

		grade := dsp.GradeAudioLevelWithOptions(p.recBuf, flatAudio)
		p.recBuf = p.recBuf[:0]

		if !grade.HasSpeech {
			// Two-key workflow: operator keyed up, sent *55, and unkeyed without speaking yet.
			// Arm a 12-second window so their very next transmission is graded and parroted.
			if wasTriggered {
				p.mu.Lock()
				p.armedUntil = now.Add(12 * time.Second)
				p.statusText = fmt.Sprintf("Matched %s — armed 12s, key up and speak", triggerCode)
				p.mu.Unlock()
			}
			return nil, nil
		}

		// Speech captured — clear armed state and enforce anti-abuse cooldown.
		p.mu.Lock()
		p.armedUntil = time.Time{}
		p.mu.Unlock()

		if cooldown > 0 && !p.lastReplyAt.IsZero() && now.Sub(p.lastReplyAt) < cooldown {
			rem := cooldown - now.Sub(p.lastReplyAt)
			p.SetStatusText(fmt.Sprintf("Cooldown active (%ds remaining)", int(math.Ceil(rem.Seconds()))))
			return nil, nil
		}

		promptMulaw, spokenPhrase, err := synthesizeParrotPrompt(curCfg, grade.LevelKey)
		if err != nil {
			return nil, nil
		}

		reply := make([]byte, 0, len(promptMulaw)+3200+len(grade.TrimmedPCM))
		reply = append(reply, promptMulaw...)
		if playbackAudio && len(grade.TrimmedPCM) > 0 {
			// 400 ms silence pause between spoken verdict and parrot voice echo (3200 bytes @ 8 kHz)
			for i := 0; i < 3200; i++ {
				reply = append(reply, 0xFF)
			}
			for _, s := range grade.TrimmedPCM {
				reply = append(reply, dsp.LinearToMulaw(s))
			}
		}

		// Lock out DTMF detection until playback finishes + 4.0s post-unkey margin (loop guard).
		playDur := time.Duration(len(reply)) * time.Second / time.Duration(audio.SampleRateHz)
		p.mu.Lock()
		p.lastReplyAt = now
		p.lockoutUntil = now.Add(360*time.Millisecond + playDur + 4000*time.Millisecond)
		p.statusText = fmt.Sprintf("Transmitting verdict: %s", spokenPhrase)
		p.mu.Unlock()

		rec := &AudioCheckRecord{
			Timestamp:         now.UTC(),
			TriggerCode:       triggerCode,
			LevelKey:          grade.LevelKey,
			VerdictPhrase:     spokenPhrase,
			ActiveRMSDBFS:     grade.ActiveRMSDBFS,
			PeakDevKHz:        grade.PeakDevKHz,
			ClipPercent:       grade.ClipPercent,
			SpeechDurationSec: grade.SpeechDurationSec,
			PlaybackSent:      playbackAudio && len(grade.TrimmedPCM) > 0,
		}
		return rec, reply
	}

	return nil, nil
}

// synthesizeParrotPrompt synthesizes the audio-level verdict prompt using the configured engine,
// falling back automatically to EngineAuto (e.g. pico2wave/espeak-ng/builtin) and finally the
// zero-dependency embedded studio voice pack if the configured host engine is missing or fails.
func synthesizeParrotPrompt(curCfg config.ParrotConfig, levelKey string) ([]byte, string, error) {
	req := audio.PromptSynthesisRequest{
		Preset:        curCfg.Preset,
		LevelKey:      levelKey,
		CustomPhrases: curCfg.CustomPhrasesMap(),
		VoiceEngine:   curCfg.VoiceEngine,
		VoiceProfile:  curCfg.VoiceProfile,
		VoiceSpeed:    curCfg.VoiceSpeed,
	}
	promptMulaw, spokenPhrase, err := audio.SynthesizePromptMulaw(context.Background(), req)
	if err == nil && len(promptMulaw) >= dsp.AudioFrameSamples {
		return promptMulaw, spokenPhrase, nil
	}
	if audio.NormalizeVoiceEngine(curCfg.VoiceEngine) != audio.EngineAuto {
		fallbackReq := req
		fallbackReq.VoiceEngine = audio.EngineAuto
		if promptMulaw, spokenPhrase, err = audio.SynthesizePromptMulaw(context.Background(), fallbackReq); err == nil && len(promptMulaw) >= dsp.AudioFrameSamples {
			return promptMulaw, spokenPhrase, nil
		}
	}
	promptMulaw, err = audio.BuiltinPromptMulaw(curCfg.Preset, levelKey, curCfg.VoiceProfile, curCfg.VoiceSpeed)
	if err != nil {
		return nil, "", err
	}
	return promptMulaw, audio.PresetLevelPhrase(curCfg.Preset, levelKey, nil), nil
}

// BuildAutoParrotReply grades a recorded Auto-Parrot clip and builds a spoken TTS verdict
// followed by a 400 ms pause and clean parrot playback of the user's audio. Returns (nil, nil)
// when parrot TTS is disabled or the clip contains no detectable speech (caller falls back to
// plain audio echo playback).
func (p *dtmfParrotState) BuildAutoParrotReply(now time.Time, samples []int16) (*AudioCheckRecord, []byte) {
	if p == nil || len(samples) < dsp.AudioFrameSamples {
		return nil, nil
	}
	p.mu.RLock()
	enabled := p.enabled
	flatAudio := p.flatAudio
	playbackAudio := p.playbackAudio
	curCfg := p.cfg
	p.mu.RUnlock()

	if !enabled {
		return nil, nil
	}
	grade := dsp.GradeAudioLevelWithOptions(samples, flatAudio)
	if !grade.HasSpeech {
		return nil, nil
	}
	promptMulaw, spokenPhrase, err := synthesizeParrotPrompt(curCfg, grade.LevelKey)
	if err != nil || len(promptMulaw) == 0 {
		return nil, nil
	}

	echoPCM := grade.TrimmedPCM
	if len(echoPCM) == 0 {
		echoPCM = samples
	}
	reply := make([]byte, 0, len(promptMulaw)+3200+len(echoPCM))
	reply = append(reply, promptMulaw...)
	if playbackAudio && len(echoPCM) > 0 {
		for i := 0; i < 3200; i++ {
			reply = append(reply, 0xFF)
		}
		for _, s := range echoPCM {
			reply = append(reply, dsp.LinearToMulaw(s))
		}
	}

	playDur := time.Duration(len(reply)) * time.Second / time.Duration(audio.SampleRateHz)
	p.mu.Lock()
	p.lastReplyAt = now
	p.lockoutUntil = now.Add(1500*time.Millisecond + playDur + 4000*time.Millisecond)
	p.statusText = fmt.Sprintf("Auto-Parrot verdict: %s", spokenPhrase)
	p.mu.Unlock()

	rec := &AudioCheckRecord{
		Timestamp:         now.UTC(),
		TriggerCode:       "auto-parrot",
		LevelKey:          grade.LevelKey,
		VerdictPhrase:     spokenPhrase,
		ActiveRMSDBFS:     grade.ActiveRMSDBFS,
		PeakDevKHz:        grade.PeakDevKHz,
		ClipPercent:       grade.ClipPercent,
		SpeechDurationSec: grade.SpeechDurationSec,
		PlaybackSent:      playbackAudio && len(echoPCM) > 0,
	}
	return rec, reply
}

// queueVoterMulaw schedules an 8 kHz G.711 u-law buffer for synchronized 20 ms playback inside
// runLoop using the exact same single monotonic voter clock as live RX audio (prevents seq jumps
// that cause chan_voter to drop packets).
func (e *Engine) queueVoterMulaw(initialDelay time.Duration, mulawBuf []byte) error {
	e.mu.RLock()
	running := e.running
	vcli := e.voterCli
	dp := e.dtmfParrot
	e.mu.RUnlock()

	if !running || vcli == nil {
		return errors.New("start receiver with AllStarLink chan_voter enabled first")
	}
	if !vcli.Status().Authenticated {
		return errors.New("AllStarLink chan_voter is not authenticated yet")
	}
	if len(mulawBuf) < dsp.AudioFrameSamples {
		return errors.New("audio reply buffer is empty")
	}

	// Cap repeater TX to 35 seconds to respect repeater time-out timers (TOT).
	maxBytes := audio.SampleRateHz * 35
	if len(mulawBuf) > maxBytes {
		mulawBuf = mulawBuf[:maxBytes]
	}

	delayFrames := int(initialDelay / (20 * time.Millisecond))
	if delayFrames < 0 {
		delayFrames = 0
	}

	bufCopy := make([]byte, len(mulawBuf))
	copy(bufCopy, mulawBuf)

	e.recMu.Lock()
	if e.voterPlaying {
		e.recMu.Unlock()
		return errors.New("repeater playback is already in progress")
	}
	e.voterPlaying = true
	e.playBuf = bufCopy
	e.playOff = 0
	e.playDelayFrames = delayFrames
	// Hold SDR RX muted out of chan_voter for 700 ms (35 frames) after closing RSSI=0
	// so rtl_tcp USB latency + voter TX queue drain never feeds repeater TX tail back into RX.
	e.playHoldoffFrames = 35
	e.playSentAny = false
	e.recMu.Unlock()

	if dp != nil {
		playDur := time.Duration(len(bufCopy)) * time.Second / time.Duration(audio.SampleRateHz)
		dp.ExtendLockout(initialDelay + playDur + 4*time.Second)
	}
	return nil
}

// PlayTestPromptOverVoter synthesizes and queues an audio-check prompt over the live chan_voter link
// so operators can immediately verify repeater TX audio, tone presets, custom phrases, and voice profiles.
func (e *Engine) PlayTestPromptOverVoter(ctx context.Context, req audio.PromptSynthesisRequest) (string, error) {
	e.mu.RLock()
	pcfg := e.cfg.Parrot
	e.mu.RUnlock()

	if strings.TrimSpace(req.LevelKey) == "" {
		req.LevelKey = audio.LevelNormal
	}
	if strings.TrimSpace(req.Preset) == "" {
		req.Preset = pcfg.Preset
	}
	if strings.TrimSpace(req.VoiceEngine) == "" {
		req.VoiceEngine = pcfg.VoiceEngine
	}
	if strings.TrimSpace(req.VoiceProfile) == "" {
		req.VoiceProfile = pcfg.VoiceProfile
	}
	if req.VoiceSpeed <= 0 {
		req.VoiceSpeed = pcfg.VoiceSpeed
	}
	if req.CustomPhrases == nil {
		req.CustomPhrases = pcfg.CustomPhrasesMap()
	}

	ulaw, phrase, err := audio.SynthesizePromptMulaw(ctx, req)
	if err != nil {
		return phrase, err
	}
	if err := e.queueVoterMulaw(100*time.Millisecond, ulaw); err != nil {
		return phrase, err
	}
	return phrase, nil
}

// nextVoterPlaybackFrame advances the synchronized repeater playback queue by one 20 ms frame.
// Returns:
//   - frame: 160-byte u-law audio frame when hasAudio is true
//   - hasAudio: true when a live playback frame should be sent with RSSI=255
//   - sendClose: true on the exact frame playback ends or is canceled (send closing RSSI=0)
//   - active: true while playback (including initial courtesy delay) owns the voter TX path
func (e *Engine) nextVoterPlaybackFrame() (frame [dsp.AudioFrameSamples]byte, hasAudio, sendClose, active bool) {
	e.recMu.Lock()
	defer e.recMu.Unlock()

	if !e.voterPlaying {
		return frame, false, false, false
	}

	// Canceled or finished buffer -> emit closing RSSI=0 once, then hold RX muted
	// through playHoldoffFrames so USB/TX pipeline drain cannot cause repeater audio feedback.
	if len(e.playBuf) == 0 || e.playOff >= len(e.playBuf) {
		if e.playSentAny {
			e.playBuf = nil
			e.playOff = 0
			e.playDelayFrames = 0
			e.playSentAny = false
			if e.playHoldoffFrames <= 0 {
				e.voterPlaying = false
			}
			return frame, false, true, true
		}
		if e.playHoldoffFrames > 0 {
			e.playHoldoffFrames--
			if e.playHoldoffFrames == 0 {
				e.voterPlaying = false
			}
			return frame, false, false, true
		}
		e.voterPlaying = false
		e.playBuf = nil
		e.playOff = 0
		e.playDelayFrames = 0
		return frame, false, false, false
	}

	// Courtesy pause before keying repeater TX.
	if e.playDelayFrames > 0 {
		e.playDelayFrames--
		return frame, false, false, true
	}

	for i := range frame {
		frame[i] = 0xFF // u-law silence pad on tail frame
	}
	end := e.playOff + dsp.AudioFrameSamples
	if end > len(e.playBuf) {
		end = len(e.playBuf)
	}
	copy(frame[:end-e.playOff], e.playBuf[e.playOff:end])
	e.playOff = end
	e.playSentAny = true
	return frame, true, false, true
}
