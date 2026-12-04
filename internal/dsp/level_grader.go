package dsp

import (
	"math"
	"sort"

	"github.com/ne0phaze/sdr-voter/internal/audio"
)

// AudioCheckGrade summarizes speech-gated audio level analysis for the DTMF Audio Check & Parrot.
type AudioCheckGrade struct {
	HasSpeech         bool    `json:"has_speech"`
	LevelKey          string  `json:"level_key"`       // very_low, low, pretty_good, normal, little_high, too_hot
	VerdictPhrase     string  `json:"verdict_phrase"`  // Spoken prompt phrase
	ActiveRMSDBFS     float64 `json:"active_rms_dbfs"` // Active-speech RMS in dBFS (ASL 55553 nominal: -29 to -24 dBFS)
	PeakDevKHz        float64 `json:"peak_dev_khz"`    // 95th-percentile active-speech peak deviation in kHz (ASL 3.0 kHz = -13.4 dBFS)
	ClipPercent       float64 `json:"clip_pct"`        // Percentage of active-speech samples near full-scale/clipping
	SpeechDurationSec float64 `json:"speech_duration_sec"`
	TrimmedPCM        []int16 `json:"-"` // Clean user voice slice with leading/trailing dead air trimmed
}

// GradeAudioLevel evaluates recorded 8 kHz PCM16 speech audio and classifies it into one of
// the 6 AllStarLink-calibrated voice prompt tiers while ignoring silence and DTMF tones.
func GradeAudioLevel(pcm []int16) AudioCheckGrade {
	const (
		frameLen         = AudioFrameSamples // 160 samples = 20 ms @ 8 kHz
		speechGateDBFS   = -45.0             // Active speech threshold (ignores dead carrier / room quiet)
		minSpeechFrames  = 8                 // >= 160 ms of actual speech required
		asl3kPeakInt16   = 0.21335 * 32767.0 // 6991 -> 3.0 kHz ASL RX Voice Display reference
		clipSampleThresh = 29500             // Near full-scale int16 clipping
	)

	if len(pcm) < frameLen*minSpeechFrames {
		return AudioCheckGrade{}
	}

	dtmf := NewDTMFDetector(float64(AudioRateHz))
	nFrames := len(pcm) / frameLen

	var activePowSum float64
	var activeSamples int
	var clipSamples int
	var framePeaks []float64
	firstSpeechFrame := -1
	lastSpeechFrame := -1

	for f := 0; f < nFrames; f++ {
		frame := pcm[f*frameLen : (f+1)*frameLen]
		// Exclude any residual DTMF tone frames from speech level grading.
		if _, isTone := dtmf.ProcessFrame(frame); isTone {
			continue
		}
		var sumSq float64
		var peakAbs float64
		var frameClips int
		for _, s := range frame {
			v := float64(s) / 32768.0
			sumSq += v * v
			a := math.Abs(float64(s))
			if a > peakAbs {
				peakAbs = a
			}
			if a >= clipSampleThresh {
				frameClips++
			}
		}
		rmsDB := 10.0 * math.Log10(sumSq/float64(frameLen)+1e-12)
		if rmsDB < speechGateDBFS {
			continue
		}
		if firstSpeechFrame < 0 {
			firstSpeechFrame = f
		}
		lastSpeechFrame = f
		activePowSum += sumSq
		activeSamples += frameLen
		clipSamples += frameClips
		framePeaks = append(framePeaks, (peakAbs/asl3kPeakInt16)*3.0)
	}

	if len(framePeaks) < minSpeechFrames || activeSamples == 0 {
		return AudioCheckGrade{}
	}

	activeRMSDB := 10.0 * math.Log10(activePowSum/float64(activeSamples)+1e-12)
	clipPct := 100.0 * float64(clipSamples) / float64(activeSamples)

	sort.Float64s(framePeaks)
	p95Idx := int(math.Floor(0.95 * float64(len(framePeaks)-1)))
	if p95Idx < 0 {
		p95Idx = 0
	}
	peakDevKHz := framePeaks[p95Idx]

	// Classify into the 6 user-requested audio-level tiers calibrated against AllStarLink Node 55553.
	levelKey := classifyAudioLevel(activeRMSDB, peakDevKHz, clipPct)

	// Extract clean trimmed PCM with ~120 ms (6 frames) leading and ~200 ms (10 frames) trailing margin.
	lo := firstSpeechFrame - 6
	if lo < 0 {
		lo = 0
	}
	hi := lastSpeechFrame + 11
	if hi > nFrames {
		hi = nFrames
	}
	trimmed := make([]int16, (hi-lo)*frameLen)
	copy(trimmed, pcm[lo*frameLen:hi*frameLen])

	return AudioCheckGrade{
		HasSpeech:         true,
		LevelKey:          levelKey,
		VerdictPhrase:     audio.LevelPromptPhrase(levelKey),
		ActiveRMSDBFS:     math.Round(activeRMSDB*10) / 10,
		PeakDevKHz:        math.Round(peakDevKHz*100) / 100,
		ClipPercent:       math.Round(clipPct*100) / 100,
		SpeechDurationSec: math.Round(float64(len(framePeaks))*0.02*100) / 100,
		TrimmedPCM:        trimmed,
	}
}

func classifyAudioLevel(rmsDBFS, peakDevKHz, clipPct float64) string {
	switch {
	case rmsDBFS >= -18.5 || peakDevKHz >= 4.4 || clipPct >= 1.5:
		return audio.LevelTooHot
	case rmsDBFS >= -23.5 || peakDevKHz >= 3.6:
		return audio.LevelLittleHigh
	case rmsDBFS >= -28.0:
		return audio.LevelNormal
	case rmsDBFS >= -32.5:
		return audio.LevelPrettyGood
	case rmsDBFS >= -37.5:
		return audio.LevelLow
	default:
		return audio.LevelVeryLow
	}
}
