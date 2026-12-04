package engine

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/audio"
	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/dsp"
	"github.com/ne0phaze/sdr-voter/internal/voter"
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

type dtmfParrotState struct {
	enabled          bool
	triggerCode      string
	playbackAudio    bool
	cooldown         time.Duration
	maxSamples       int
	dtmf             *dsp.DTMFDetector
	seqBuf           string
	triggeredInCurTX bool
	armedUntil       time.Time
	lockoutUntil     time.Time
	lastReplyAt      time.Time
	recBuf           []int16
}

func newDTMFParrotState(cfg config.ParrotConfig) *dtmfParrotState {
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
	return &dtmfParrotState{
		enabled:       cfg.Enabled,
		triggerCode:   code,
		playbackAudio: cfg.PlaybackAudio,
		cooldown:      time.Duration(cd) * time.Second,
		maxSamples:    maxSec * audio.SampleRateHz,
		dtmf:          dsp.NewDTMFDetector(float64(audio.SampleRateHz)),
	}
}

// ProcessFrame feeds one 20 ms 8 kHz PCM frame into the DTMF Audio Check state machine.
// When a triggered transmission completes with speech, it returns the evaluated AudioCheckRecord
// and the ready-to-transmit 8 kHz G.711 u-law payload (spoken verdict + optional clean parrot playback).
func (p *dtmfParrotState) ProcessFrame(now time.Time, pcm []int16, squelchOpen, prevSquelchOpen, voterPlaying bool) (*AudioCheckRecord, []byte) {
	if p == nil || !p.enabled {
		return nil, nil
	}
	if voterPlaying || now.Before(p.lockoutUntil) {
		p.dtmf.Reset()
		p.seqBuf = ""
		p.triggeredInCurTX = false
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
			if strings.HasSuffix(p.seqBuf, p.triggerCode) {
				p.triggeredInCurTX = true
				p.seqBuf = ""
				p.recBuf = p.recBuf[:0] // Drop everything before/during trigger code
			}
		}

		capturing := p.triggeredInCurTX || now.Before(p.armedUntil)
		if capturing && !toneActive && len(p.recBuf) < p.maxSamples {
			rem := p.maxSamples - len(p.recBuf)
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

		if !wasTriggered && !wasArmed {
			p.recBuf = p.recBuf[:0]
			return nil, nil
		}

		grade := dsp.GradeAudioLevel(p.recBuf)
		p.recBuf = p.recBuf[:0]

		if !grade.HasSpeech {
			// Two-key workflow: operator keyed up, sent *55, and unkeyed without speaking yet.
			// Arm a 12-second window so their very next transmission is graded and parroted.
			if wasTriggered {
				p.armedUntil = now.Add(12 * time.Second)
			}
			return nil, nil
		}

		// Speech captured — clear armed state and enforce anti-abuse cooldown.
		p.armedUntil = time.Time{}
		if p.cooldown > 0 && !p.lastReplyAt.IsZero() && now.Sub(p.lastReplyAt) < p.cooldown {
			return nil, nil
		}

		promptMulaw, err := audio.LevelPromptMulaw(grade.LevelKey)
		if err != nil {
			return nil, nil
		}

		reply := make([]byte, 0, len(promptMulaw)+3200+len(grade.TrimmedPCM))
		reply = append(reply, promptMulaw...)
		if p.playbackAudio && len(grade.TrimmedPCM) > 0 {
			// 400 ms silence pause between spoken verdict and parrot voice echo (3200 bytes @ 8 kHz)
			for i := 0; i < 3200; i++ {
				reply = append(reply, 0xFF)
			}
			for _, s := range grade.TrimmedPCM {
				reply = append(reply, dsp.LinearToMulaw(s))
			}
		}

		// Lock out DTMF detection until playback finishes + 2.5s post-unkey margin (loop guard).
		playDur := time.Duration(len(reply)) * time.Second / time.Duration(audio.SampleRateHz)
		p.lastReplyAt = now
		p.lockoutUntil = now.Add(350*time.Millisecond + playDur + 2500*time.Millisecond)

		rec := &AudioCheckRecord{
			Timestamp:         now.UTC(),
			TriggerCode:       p.triggerCode,
			LevelKey:          grade.LevelKey,
			VerdictPhrase:     grade.VerdictPhrase,
			ActiveRMSDBFS:     grade.ActiveRMSDBFS,
			PeakDevKHz:        grade.PeakDevKHz,
			ClipPercent:       grade.ClipPercent,
			SpeechDurationSec: grade.SpeechDurationSec,
			PlaybackSent:      p.playbackAudio && len(grade.TrimmedPCM) > 0,
		}
		return rec, reply
	}

	return nil, nil
}

// playMulawOverVoter streams a raw 8 kHz G.711 u-law buffer over the authenticated AllStarLink
// chan_voter link at 20 ms cadence with a guaranteed closing RSSI=0 COR drop frame.
func (e *Engine) playMulawOverVoter(initialDelay time.Duration, mulawBuf []byte) error {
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
	if len(mulawBuf) < dsp.AudioFrameSamples {
		return errors.New("audio reply buffer is empty")
	}

	// Cap repeater TX to 35 seconds to respect repeater time-out timers (TOT).
	maxBytes := audio.SampleRateHz * 35
	if len(mulawBuf) > maxBytes {
		mulawBuf = mulawBuf[:maxBytes]
	}

	e.recMu.Lock()
	if e.voterPlaying {
		e.recMu.Unlock()
		return errors.New("repeater playback is already in progress")
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.voterPlaying = true
	e.playbackCancel = cancel
	e.recMu.Unlock()

	bufCopy := make([]byte, len(mulawBuf))
	copy(bufCopy, mulawBuf)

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

		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()

		var frameBytes [dsp.AudioFrameSamples]byte
		sentAny := false

		for off := 0; off < len(bufCopy); off += dsp.AudioFrameSamples {
			select {
			case <-ctx.Done():
				goto sendClose
			case <-ticker.C:
			}
			for i := range frameBytes {
				frameBytes[i] = 0xFF // u-law silence pad on tail frame
			}
			end := off + dsp.AudioFrameSamples
			if end > len(bufCopy) {
				end = len(bufCopy)
			}
			copy(frameBytes[:end-off], bufCopy[off:end])
			_ = vcli.SendAudioFrameNow(voter.Frame{
				RSSI:  255,
				Mulaw: frameBytes,
			})
			sentAny = true
		}

	sendClose:
		if sentAny {
			var quiet voter.Frame
			quiet.RSSI = 0
			for i := range quiet.Mulaw {
				quiet.Mulaw[i] = 0xFF
			}
			_ = vcli.SendAudioFrameNow(quiet)
		}
	}()

	return nil
}
