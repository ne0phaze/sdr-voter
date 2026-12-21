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

	// Sustained severe 100% ADC clipping (nearby HT at 36.4 dB): should step down steadily
	// while respecting rtl_tcp-safe 750 ms attack cooldown and 2-frame transient filter.
	cur := 36.4
	for i := 0; i < 16; i++ {
		base := t0.Add(time.Duration(i+1) * 800 * time.Millisecond)
		// 2 consecutive clipped frames (40 ms) confirms real overload (1 frame alone is ignored as a transient).
		_, _ = gc.Update(base, 100.0, 1.5, 1.5, true)
		if g, changed := gc.Update(base.Add(20*time.Millisecond), 100.0, 1.5, 1.5, true); changed {
			cur = g
		}
	}
	if cur > 2.0 {
		t.Fatalf("expected sustained severe clip to step gain down near 0 dB, got %.1f dB", cur)
	}

	// While squelch is open, gain must NOT pump back up.
	t1 := t0.Add(15 * time.Second)
	if _, changed := gc.Update(t1, 0.0, -24.0, -25.0, true); changed {
		t.Fatal("expected no gain recovery while squelch is open")
	}

	// Clean idle at -24 dBFS wideband (0% clip): should smoothly recover after 6s clean dwell!
	_, _ = gc.Update(t1, 0.0, -24.0, -30.0, false)
	if _, changed := gc.Update(t1.Add(3*time.Second), 0.0, -24.0, -30.0, false); changed {
		t.Fatal("expected no recovery before 6s clean dwell")
	}
	gUp, changed := gc.Update(t1.Add(7*time.Second), 0.0, -24.0, -30.0, false)
	if !changed || gUp <= cur {
		t.Fatalf("expected gentle +1 step recovery at -24 dBFS idle after 7s, got changed=%v gain=%.1f", changed, gUp)
	}
}

func TestSmartGainControllerLinearSiteStopsInSweetSpotNot40dB(t *testing.T) {
	// Realistic linear RF site: wideband = -46 dBFS + gainDB (so ~26-30 dB puts WB in -20..-16 dBFS).
	// Even with Auto Max Ceiling = 40.2 dB, Smart Auto MUST stop in the sweet spot instead of
	// climbing blindly up to 40.2 dB.
	gc := NewSmartGainController("smart_auto", 16.6, 40.2)
	t0 := time.Now()
	cur := gc.CurrentGainDB()

	// Simulate 120 seconds of 20 ms frames.
	for step := 0; step < 6000; step++ {
		now := t0.Add(time.Duration(step) * 20 * time.Millisecond)
		wb := -46.0 + cur
		car := wb - 14.0
		if g, changed := gc.Update(now, 0.0, wb, car, false); changed {
			cur = g
		}
	}

	finalWB := -46.0 + cur
	if cur >= 35.0 {
		t.Fatalf("Smart Auto climbed excessively to %.1f dB (wideband %.1f dBFS); expected stop in sweet spot (~26-30 dB)", cur, finalWB)
	}
	if finalWB < -20.5 || finalWB > -14.0 {
		t.Fatalf("expected final idle wideband in [-20.5, -14.0] dBFS sweet spot, got %.1f dBFS at %.1f dB gain", finalWB, cur)
	}
}

func TestSmartGainControllerRevertsUndesirableStepUpAndPreventsHunting(t *testing.T) {
	gc := NewSmartGainController("smart_auto", 25.4, 40.2)
	t0 := time.Now()
	cur := gc.CurrentGainDB()

	// Dwell cleanly for 7 seconds at 25.4 dB with -21.0 dBFS wideband -> triggers +1 step probe to 28.0 dB.
	steppedUp := false
	stepTime := t0
	for i := 0; i <= 400; i++ {
		now := t0.Add(time.Duration(i) * 20 * time.Millisecond)
		if g, changed := gc.Update(now, 0.0, -21.0, -36.0, false); changed {
			cur = g
			steppedUp = true
			stepTime = now
			break
		}
	}
	if !steppedUp || cur != 28.0 {
		t.Fatalf("expected step-up probe from 25.4 to 28.0 dB, got steppedUp=%v cur=%.1f", steppedUp, cur)
	}

	// Simulate stepping up to 28.0 dB hitting intermod / wideband overshoot (-14.5 dBFS).
	reverted := false
	revertTime := stepTime
	for i := 1; i <= 140; i++ {
		now := stepTime.Add(time.Duration(i) * 20 * time.Millisecond)
		if g, changed := gc.Update(now, 0.0, -14.5, -26.0, false); changed {
			cur = g
			reverted = true
			revertTime = now
			break
		}
	}
	if !reverted || cur != 25.4 {
		t.Fatalf("expected Smart Auto to revert back to prior better 25.4 dB step, got reverted=%v cur=%.1f", reverted, cur)
	}

	// Verify anti-hunting: for the next 20 seconds at -21.0 dBFS, Smart Auto must NOT bounce back up to 28.0 dB.
	for i := 1; i <= 1000; i++ {
		now := revertTime.Add(time.Duration(i) * 20 * time.Millisecond)
		if g, changed := gc.Update(now, 0.0, -21.0, -36.0, false); changed {
			t.Fatalf("unexpected gain hunting to %.1f dB during soft-ceiling hold", g)
		}
	}

	// If ambient RF genuinely quiets down by >= 3 dB (e.g. -25.0 dBFS), soft ceiling releases and allows stepping up.
	quietStart := revertTime.Add(21 * time.Second)
	allowedAgain := false
	for i := 0; i <= 400; i++ {
		now := quietStart.Add(time.Duration(i) * 20 * time.Millisecond)
		if g, changed := gc.Update(now, 0.0, -25.0, -40.0, false); changed && g > 25.4 {
			allowedAgain = true
			break
		}
	}
	if !allowedAgain {
		t.Fatal("expected soft ceiling to release once ambient wideband dropped >= 3 dB below prior level")
	}
}

func TestSmartGainControllerTrimsExcessiveIdleWideband(t *testing.T) {
	// Starts too hot at 36.4 dB where idle wideband is -9.6 dBFS (0% clip).
	gc := NewSmartGainController("smart_auto", 36.4, 40.2)
	t0 := time.Now()
	cur := gc.CurrentGainDB()

	for i := 0; i < 1500; i++ {
		now := t0.Add(time.Duration(i) * 20 * time.Millisecond)
		wb := -46.0 + cur // 36.4 dB -> -9.6 dBFS; 29.7 dB -> -16.3 dBFS
		if g, changed := gc.Update(now, 0.0, wb, wb-12.0, false); changed {
			cur = g
		}
	}
	finalWB := -46.0 + cur
	if cur >= 33.0 || finalWB > -14.0 {
		t.Fatalf("expected Smart Auto to trim excessive idle wideband below -14 dBFS, ended at %.1f dB (WB %.1f dBFS)", cur, finalWB)
	}
}

func TestSmartGainControllerRespectsMaxGainCeiling(t *testing.T) {
	gc := NewSmartGainController("smart_auto", 35.0, 28.0)
	if gc.CurrentGainDB() != 28.0 {
		t.Fatalf("expected initial smart_auto gain clamped to ceiling 28.0 dB, got %.1f dB", gc.CurrentGainDB())
	}
	snapped, mode := gc.SetState("smart_auto", 36.4, 25.4)
	if mode != "smart_auto" || snapped != 25.4 || gc.CurrentGainDB() != 25.4 {
		t.Fatalf("expected SetState smart_auto gain clamped to ceiling 25.4 dB, got mode=%q snapped=%.1f cur=%.1f", mode, snapped, gc.CurrentGainDB())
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

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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
	if newCfg.DSP.AudioGain < 0.3 || newCfg.DSP.AudioGain > 2.5 {
		t.Fatalf("expected calibrated audio gain in [0.3, 2.5], got %.2f", newCfg.DSP.AudioGain)
	}
}
