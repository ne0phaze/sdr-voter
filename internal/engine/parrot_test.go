package engine

import (
	"math"
	"testing"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/audio"
	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/dsp"
)

func synthDTMF(digit byte, durMs int) []int16 {
	freqs := map[byte][2]float64{
		'*': {941, 1209},
		'5': {770, 1336},
	}[digit]
	n := (audio.SampleRateHz * durMs) / 1000
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		t := float64(i) / float64(audio.SampleRateHz)
		out[i] = int16(math.Round((0.25*math.Sin(2*math.Pi*freqs[0]*t) + 0.25*math.Sin(2*math.Pi*freqs[1]*t)) * 32767.0))
	}
	return out
}

func synthVoice(durMs int, rmsDB float64) []int16 {
	n := (audio.SampleRateHz * durMs) / 1000
	out := make([]int16, n)
	want := math.Pow(10.0, rmsDB/20.0)
	var sum float64
	raw := make([]float64, n)
	for i := 0; i < n; i++ {
		t := float64(i) / float64(audio.SampleRateHz)
		v := 0.6*math.Sin(2*math.Pi*450*t) + 0.4*math.Sin(2*math.Pi*1050*t)
		raw[i] = v
		sum += v * v
	}
	scale := (want / math.Sqrt(sum/float64(n))) * 32767.0
	for i, v := range raw {
		out[i] = int16(math.Round(v * scale))
	}
	return out
}

func TestDTMFParrotSingleKeyAndTwoKeyWorkflows(t *testing.T) {
	cfg := config.ParrotConfig{
		Enabled:       true,
		DTMFCode:      "*55",
		PlaybackAudio: true,
		CooldownSec:   10,
		MaxRecordSec:  12,
	}
	ps := newDTMFParrotState(cfg)
	now := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)

	feedTX := func(pcm []int16, start time.Time) (*AudioCheckRecord, []byte, time.Time) {
		cur := start
		prevOpen := false
		for off := 0; off+dsp.AudioFrameSamples <= len(pcm); off += dsp.AudioFrameSamples {
			ps.ProcessFrame(cur, pcm[off:off+dsp.AudioFrameSamples], true, prevOpen, false)
			prevOpen = true
			cur = cur.Add(20 * time.Millisecond)
		}
		// Squelch close frame
		rec, reply := ps.ProcessFrame(cur, make([]int16, dsp.AudioFrameSamples), false, true, false)
		return rec, reply, cur.Add(20 * time.Millisecond)
	}

	// 1. Single-key workflow: dial "*55", pause 100ms, speak at Normal (-26 dBFS), unkey.
	var tx1 []int16
	for _, ch := range []byte{'*', '5', '5'} {
		tx1 = append(tx1, synthDTMF(ch, 80)...)
		tx1 = append(tx1, make([]int16, 480)...)
	}
	tx1 = append(tx1, synthVoice(600, -26.0)...)

	rec, reply, tAfter := feedTX(tx1, now)
	if rec == nil || len(reply) == 0 {
		t.Fatal("expected single-key *55 + speech to produce AudioCheckRecord and reply mulaw")
	}
	if rec.LevelKey != audio.LevelNormal || !rec.PlaybackSent {
		t.Fatalf("expected normal level + parrot playback, got %+v", rec)
	}
	promptRaw, _ := audio.LevelPromptMulaw(audio.LevelNormal)
	if len(reply) <= len(promptRaw)+3200 {
		t.Fatalf("expected reply to contain prompt (%d) + 400ms pause + user parrot audio, got %d bytes", len(promptRaw), len(reply))
	}

	// 2. Cooldown/lockout must suppress an immediate repeat trigger.
	rec2, _, _ := feedTX(tx1, tAfter.Add(1*time.Second))
	if rec2 != nil {
		t.Fatalf("expected cooldown/lockout to suppress immediate repeat, got %+v", rec2)
	}

	// 3. Two-key workflow after cooldown expires: TX A = bare "*55" -> arms; TX B = voice ("too hot") -> grades!
	tLater := tAfter.Add(20 * time.Second)
	var bareDTMF []int16
	for _, ch := range []byte{'*', '5', '5'} {
		bareDTMF = append(bareDTMF, synthDTMF(ch, 80)...)
		bareDTMF = append(bareDTMF, make([]int16, 480)...)
	}
	recA, _, tMid := feedTX(bareDTMF, tLater)
	if recA != nil {
		t.Fatalf("expected bare *55 to arm without replying yet, got %+v", recA)
	}
	recB, replyB, _ := feedTX(synthVoice(500, -14.0), tMid.Add(2*time.Second))
	if recB == nil || len(replyB) == 0 || recB.LevelKey != audio.LevelTooHot {
		t.Fatalf("expected armed second TX to grade as too_hot, got rec=%+v replyLen=%d", recB, len(replyB))
	}
}
