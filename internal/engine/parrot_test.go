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
	ps := newDTMFParrotState(cfg, true)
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

	// 1. Single-key workflow: dial "*55", pause 100ms, speak at Normal (-19.5 dBFS chan_voter nominal), unkey.
	var tx1 []int16
	for _, ch := range []byte{'*', '5', '5'} {
		tx1 = append(tx1, synthDTMF(ch, 80)...)
		tx1 = append(tx1, make([]int16, 480)...)
	}
	tx1 = append(tx1, synthVoice(600, -19.5)...)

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
	recB, replyB, _ := feedTX(synthVoice(500, -10.5), tMid.Add(2*time.Second))
	if recB == nil || len(replyB) == 0 || recB.LevelKey != audio.LevelTooHot {
		t.Fatalf("expected armed second TX to grade as too_hot, got rec=%+v replyLen=%d", recB, len(replyB))
	}

	// 4. Live hot-update of preset & voice profile must take effect immediately without restart.
	cfg.Preset = audio.PresetSarcastic
	cfg.VoiceProfile = audio.ProfileUKDeep
	ps.UpdateConfig(cfg)
	recC, replyC, _ := feedTX(tx1, tMid.Add(25*time.Second))
	if recC == nil || len(replyC) == 0 {
		t.Fatal("expected hot-updated parrot config to reply")
	}
	wantSarc := audio.PresetLevelPhrase(audio.PresetSarcastic, audio.LevelNormal, nil)
	if recC.VerdictPhrase != wantSarc {
		t.Fatalf("expected live hot-updated sarcastic phrase %q, got %q", wantSarc, recC.VerdictPhrase)
	}
}

func TestDTMFTonesNeverInflateAudioCheckGrade(t *testing.T) {
	cfg := config.ParrotConfig{
		Enabled:       true,
		DTMFCode:      "*55",
		PlaybackAudio: true,
		CooldownSec:   0,
		MaxRecordSec:  12,
		Preset:        audio.PresetSnarky,
		VoiceEngine:   audio.EngineBuiltin,
		VoiceProfile:  audio.ProfileUKFemale,
		VoiceSpeed:    1.0,
	}
	ps := newDTMFParrotState(cfg, true)
	now := time.Date(2026, 12, 7, 0, 40, 0, 0, time.UTC)

	// Loud pre-emphasized DTMF (-7 dBFS, +8 dB twist) immediately followed by a quiet voice (-34 dBFS -> "low").
	synthLoudTwistedDTMF := func(digit byte, durMs int) []int16 {
		freqs := map[byte][2]float64{'*': {941, 1209}, '5': {770, 1336}}[digit]
		n := (audio.SampleRateHz * durMs) / 1000
		out := make([]int16, n)
		for i := 0; i < n; i++ {
			tm := float64(i) / float64(audio.SampleRateHz)
			s := 0.22*math.Sin(2*math.Pi*freqs[0]*tm) + 0.55*math.Sin(2*math.Pi*freqs[1]*tm)
			out[i] = int16(math.Round(s * 32767.0))
		}
		return out
	}

	var tx []int16
	for _, ch := range []byte{'*', '5', '5'} {
		tx = append(tx, synthLoudTwistedDTMF(ch, 100)...)
		tx = append(tx, make([]int16, 480)...) // 60 ms gap
	}
	// Quiet voice right after (200 ms pause + 600 ms quiet -30 dBFS voice + accidental extra '5' tap)
	tx = append(tx, make([]int16, 1600)...)
	tx = append(tx, synthVoice(600, -30.0)...)
	tx = append(tx, make([]int16, 480)...)
	tx = append(tx, synthLoudTwistedDTMF('5', 80)...)

	cur := now
	prevOpen := false
	for off := 0; off+dsp.AudioFrameSamples <= len(tx); off += dsp.AudioFrameSamples {
		ps.ProcessFrame(cur, tx[off:off+dsp.AudioFrameSamples], true, prevOpen, false)
		prevOpen = true
		cur = cur.Add(20 * time.Millisecond)
	}
	rec, reply := ps.ProcessFrame(cur, make([]int16, dsp.AudioFrameSamples), false, true, false)
	if rec == nil || len(reply) == 0 {
		t.Fatal("expected valid audio check record after loud DTMF + quiet speech")
	}
	if rec.LevelKey != audio.LevelLow {
		t.Fatalf("expected loud DTMF tones to be excluded so -34 dBFS voice grades as 'low', got %q (RMS %.1f dBFS, Peak %.2f kHz)", rec.LevelKey, rec.ActiveRMSDBFS, rec.PeakDevKHz)
	}
	wantPhrase := audio.PresetLevelPhrase(audio.PresetSnarky, audio.LevelLow, nil)
	if rec.VerdictPhrase != wantPhrase {
		t.Fatalf("expected snarky verdict phrase %q, got %q", wantPhrase, rec.VerdictPhrase)
	}
}

func TestVoterPlaybackSingleClockStateMachine(t *testing.T) {
	eng := New("test", config.Default())
	buf := make([]byte, dsp.AudioFrameSamples*3)
	for i := range buf {
		buf[i] = 0x55
	}
	eng.recMu.Lock()
	eng.voterPlaying = true
	eng.playBuf = buf
	eng.playOff = 0
	eng.playDelayFrames = 2
	eng.playSentAny = false
	eng.recMu.Unlock()

	// 2 courtesy delay frames: owned=true, hasAudio=false, sendClose=false
	for i := 0; i < 2; i++ {
		_, hasAudio, sendClose, active := eng.nextVoterPlaybackFrame()
		if !active || hasAudio || sendClose {
			t.Fatalf("delay frame %d: got hasAudio=%v sendClose=%v active=%v", i, hasAudio, sendClose, active)
		}
	}
	// 3 audio frames: owned=true, hasAudio=true, sendClose=false
	for i := 0; i < 3; i++ {
		fr, hasAudio, sendClose, active := eng.nextVoterPlaybackFrame()
		if !active || !hasAudio || sendClose || fr[0] != 0x55 {
			t.Fatalf("audio frame %d: got hasAudio=%v sendClose=%v active=%v b0=%x", i, hasAudio, sendClose, active, fr[0])
		}
	}
	// Closing frame: sendClose=true, hasAudio=false, releases voterPlaying when holdoff=0
	_, hasAudio, sendClose, active := eng.nextVoterPlaybackFrame()
	if !active || hasAudio || !sendClose {
		t.Fatalf("closing frame: got hasAudio=%v sendClose=%v active=%v", hasAudio, sendClose, active)
	}
	// Next frame: completely idle
	_, hasAudio, sendClose, active = eng.nextVoterPlaybackFrame()
	if active || hasAudio || sendClose {
		t.Fatalf("post-close frame: expected all false, got hasAudio=%v sendClose=%v active=%v", hasAudio, sendClose, active)
	}

	// Verify post-TX RX feedback holdoff keeps voterPlaying owned without sending live RX audio.
	eng.recMu.Lock()
	eng.voterPlaying = true
	eng.playBuf = buf[:dsp.AudioFrameSamples]
	eng.playOff = 0
	eng.playDelayFrames = 0
	eng.playHoldoffFrames = 3
	eng.playSentAny = false
	eng.recMu.Unlock()
	if _, hasAudio, _, active := eng.nextVoterPlaybackFrame(); !active || !hasAudio {
		t.Fatal("expected 1 active audio frame")
	}
	if _, hasAudio, sendClose, active := eng.nextVoterPlaybackFrame(); !active || hasAudio || !sendClose {
		t.Fatal("expected closing RSSI=0 frame")
	}
	for i := 0; i < 3; i++ {
		if _, hasAudio, sendClose, active := eng.nextVoterPlaybackFrame(); !active || hasAudio || sendClose {
			t.Fatalf("holdoff frame %d: expected active=true, hasAudio=false, sendClose=false", i)
		}
	}
	if _, hasAudio, sendClose, active := eng.nextVoterPlaybackFrame(); active || hasAudio || sendClose {
		t.Fatal("expected idle immediately after holdoff expires")
	}
}

func TestAutoParrotSpeaksTTSVerdictWithFallback(t *testing.T) {
	cfg := config.ParrotConfig{
		Enabled:       true,
		DTMFCode:      "*55",
		PlaybackAudio: true,
		CooldownSec:   10,
		MaxRecordSec:  12,
		Preset:        audio.PresetSnarky,
		VoiceEngine:   audio.EnginePiper, // unavailable in test env -> must fall back cleanly
		VoiceProfile:  audio.ProfileUSFemale,
		VoiceSpeed:    1.0,
	}
	ps := newDTMFParrotState(cfg, false)
	now := time.Now()
	voice := synthVoice(800, -19.5)

	rec, reply := ps.BuildAutoParrotReply(now, voice)
	if rec == nil || len(reply) == 0 {
		t.Fatal("expected Auto-Parrot to grade speech and produce TTS verdict + playback mulaw")
	}
	if rec.TriggerCode != "auto-parrot" || rec.LevelKey != audio.LevelNormal || !rec.PlaybackSent {
		t.Fatalf("unexpected auto-parrot record: %+v", rec)
	}
	wantPhrase := audio.PresetLevelPhrase(audio.PresetSnarky, audio.LevelNormal, nil)
	if rec.VerdictPhrase != wantPhrase {
		t.Fatalf("expected snarky normal verdict %q, got %q", wantPhrase, rec.VerdictPhrase)
	}
	if len(reply) <= len(voice)+3200 {
		t.Fatalf("expected reply (%d bytes) to include spoken TTS prompt + 400ms gap + voice (%d bytes)", len(reply), len(voice))
	}
}
