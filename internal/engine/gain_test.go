package engine

import (
	"context"
	"testing"
	"time"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

func TestSmartGainControllerGentleAntiClipAndHilltopRecovery(t *testing.T) {
	gc := NewSmartGainController("smart_auto", 36.4, 40.2)
	if gc.CurrentGainDB() != 36.4 {
		t.Fatalf("expected initial gain 36.4 dB, got %.1f", gc.CurrentGainDB())
	}

	t0 := time.Now()
	// Single-frame mild wideband spike (-5 dBFS, 0% clip) must NOT cut gain on a hilltop!
	if _, changed := gc.Update(t0, 0.0, -5.0, -25.0, false); changed {
		t.Fatal("expected Smart Auto NOT to cut gain on -5 dBFS wideband with 0% ADC clipping")
	}

	// Single transient mild clip frame (1.5%) must NOT immediately cut gain (needs 3 consecutive frames).
	if _, changed := gc.Update(t0.Add(20*time.Millisecond), 1.5, -4.0, -10.0, true); changed {
		t.Fatal("expected single mild-clip glitch frame to be ignored")
	}
	// Reset glitch counter on clean frame
	_, _ = gc.Update(t0.Add(40*time.Millisecond), 0.0, -12.0, -20.0, true)

	// Sustained severe 100% ADC clipping (nearby HT at 36.4 dB): should step down steadily.
	cur := 36.4
	for i := 0; i < 14; i++ {
		now := t0.Add(time.Duration(i+1) * 400 * time.Millisecond)
		if g, changed := gc.Update(now, 100.0, 1.5, 1.5, true); changed {
			cur = g
		}
	}
	if cur > 2.0 {
		t.Fatalf("expected sustained severe clip to step gain down near 0 dB, got %.1f dB", cur)
	}

	// While squelch is open, gain must NOT pump back up.
	t1 := t0.Add(10 * time.Second)
	if _, changed := gc.Update(t1, 0.0, -14.0, -15.0, true); changed {
		t.Fatal("expected no gain recovery while squelch is open")
	}

	// Hilltop idle at -14 dBFS wideband (0% clip): should smoothly recover after 6s clean dwell!
	_, _ = gc.Update(t1, 0.0, -14.0, -20.0, false)
	if _, changed := gc.Update(t1.Add(3*time.Second), 0.0, -14.0, -20.0, false); changed {
		t.Fatal("expected no recovery before 6s clean dwell")
	}
	gUp, changed := gc.Update(t1.Add(7*time.Second), 0.0, -14.0, -20.0, false)
	if !changed || gUp <= cur {
		t.Fatalf("expected gentle +1 step recovery at -14 dBFS hilltop idle after 7s, got changed=%v gain=%.1f", changed, gUp)
	}
}

func TestSmartGainControllerManualDoesNotAutoChange(t *testing.T) {
	gc := NewSmartGainController("manual", 36.4, 40.2)
	if _, changed := gc.Update(time.Now(), 100.0, 1.5, 1.5, true); changed {
		t.Fatal("manual mode must never auto-adjust gain")
	}
}

func TestEngineCalibrateLiveSignalTunesAudioGain(t *testing.T) {
	cfg := config.Default()
	cfg.SDR.Backend = "synth"
	cfg.SDR.SynthProfile = "steady"
	cfg.SDR.SynthCTCSSHz = 103.5
	cfg.SDR.SynthVoiceHz = 1000.0
	cfg.SDR.SynthSNRDB = 24.0
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 103.5
	cfg.DSP.AudioGain = 1.0

	eng := New("test", cfg)
	if err := eng.Start(cfg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	res, newCfg, err := eng.CalibrateLiveSignal(ctx)
	if err != nil {
		t.Fatalf("CalibrateLiveSignal: %v", err)
	}
	if res.MeasuredQuietingDB < 10.0 {
		t.Fatalf("expected strong measured quieting >= 10 dB on synth signal, got %.1f dB", res.MeasuredQuietingDB)
	}
	if res.AudioSamplesUsed < 5 {
		t.Fatalf("expected >= 5 speech samples measured, got %d", res.AudioSamplesUsed)
	}
	if newCfg.DSP.AudioGain < 0.5 || newCfg.DSP.AudioGain > 2.5 {
		t.Fatalf("expected calibrated audio gain in [0.5, 2.5], got %.2f", newCfg.DSP.AudioGain)
	}
}
