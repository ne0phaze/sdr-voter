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
	return GradeAudioLevelWithOptions(pcm, false)
}

// GradeAudioLevelWithOptions evaluates recorded 8 kHz PCM16 speech audio with flat-discriminator
// DTMF compensation (set flatInput=true when dsp.deemphasis is disabled so FM pre-emphasis twist
// never hides DTMF tones from exclusion).
func GradeAudioLevelWithOptions(pcm []int16, flatInput bool) AudioCheckGrade {
	const (
		frameLen         = AudioFrameSamples // 160 samples = 20 ms @ 8 kHz
		speechGateDBFS   = -45.0             // Active speech threshold (ignores dead carrier / room quiet)
		minSpeechFrames  = 12                // >= 240 ms of actual non-DTMF speech required
		dtmfPadFrames    = 3                 // +/-60 ms guard around any DTMF tone to strip onset/release tails
		voter3kPeakInt16 = 0.4135 * 32767.0  // 13549 -> 3.0 kHz chan_voter reference (60% of 0 dBm0 full dev 22580)
		clipSampleThresh = 29500             // Near full-scale int16 clipping
	)

	if len(pcm) < frameLen*minSpeechFrames {
		return AudioCheckGrade{}
	}

	dtmf := NewDTMFDetector(float64(AudioRateHz))
	dtmf.SetFlatInput(flatInput)
	nFrames := len(pcm) / frameLen

	// Pass 1: Identify every DTMF frame and pad +/-60 ms around it so tone onset/release
	// transitions and keypad clicks are never included in speech level measurement or playback.
	excluded := make([]bool, nFrames)
	for f := 0; f < nFrames; f++ {
		frame := pcm[f*frameLen : (f+1)*frameLen]
		digit, isTone := dtmf.ProcessFrame(frame)
		if isTone || digit != 0 {
			lo := f - dtmfPadFrames
			if lo < 0 {
				lo = 0
			}
			hi := f + dtmfPadFrames
			if hi >= nFrames {
				hi = nFrames - 1
			}
			for j := lo; j <= hi; j++ {
				excluded[j] = true
			}
		}
	}

	var activePowSum float64
	var activeSamples int
	var clipSamples int
	var framePeaks []float64
	firstSpeechFrame := -1
	lastSpeechFrame := -1

	// Pass 2: Measure only clean non-DTMF speech frames.
	for f := 0; f < nFrames; f++ {
		if excluded[f] {
			continue
		}
		frame := pcm[f*frameLen : (f+1)*frameLen]
		var sumSq float64
		var maxS, minS float64
		var frameClips int
		for _, s := range frame {
			fs := float64(s)
			v := fs / 32768.0
			sumSq += v * v
			if fs > maxS {
				maxS = fs
			}
			if fs < minS {
				minS = fs
			}
			if math.Abs(fs) >= clipSampleThresh {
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
		// Symmetric half peak-to-peak matches pipeline OutPeakDevHz and avoids asymmetric plosive inflation.
		apeak := (maxS - minS) * 0.5
		framePeaks = append(framePeaks, (apeak/voter3kPeakInt16)*3.0)
	}

	if len(framePeaks) < minSpeechFrames || activeSamples == 0 {
		return AudioCheckGrade{}
	}

	activeRMSDB := 10.0 * math.Log10(activePowSum/float64(activeSamples)+1e-12)
	clipPct := 100.0 * float64(clipSamples) / float64(activeSamples)

	sort.Float64s(framePeaks)
	p85Idx := int(math.Floor(0.85 * float64(len(framePeaks)-1)))
	if p85Idx < 0 {
		p85Idx = 0
	}
	peakDevKHz := framePeaks[p85Idx]

	// Classify into the 6 user-requested audio-level tiers calibrated against AllStarLink Node 55553.
	levelKey := classifyAudioLevel(activeRMSDB, peakDevKHz, clipPct)

	// Extract clean trimmed PCM with ~120 ms (6 frames) leading and ~200 ms (10 frames) trailing margin,
	// muting any excluded DTMF frames inside the slice so tones are never echoed back.
	lo := firstSpeechFrame - 6
	if lo < 0 {
		lo = 0
	}
	hi := lastSpeechFrame + 11
	if hi > nFrames {
		hi = nFrames
	}
	trimmed := make([]int16, (hi-lo)*frameLen)
	for f := lo; f < hi; f++ {
		if excluded[f] {
			continue
		}
		copy(trimmed[(f-lo)*frameLen:(f-lo+1)*frameLen], pcm[f*frameLen:(f+1)*frameLen])
	}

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
	case rmsDBFS >= -13.5 || clipPct >= 1.0 || (rmsDBFS >= -16.0 && peakDevKHz >= 5.5):
		return audio.LevelTooHot
	case rmsDBFS >= -16.5 || clipPct >= 0.25 || (rmsDBFS >= -17.5 && peakDevKHz >= 5.0):
		return audio.LevelLittleHigh
	case rmsDBFS >= -22.5:
		return audio.LevelNormal
	case rmsDBFS >= -27.0:
		return audio.LevelPrettyGood
	case rmsDBFS >= -33.0:
		return audio.LevelLow
	default:
		return audio.LevelVeryLow
	}
}
