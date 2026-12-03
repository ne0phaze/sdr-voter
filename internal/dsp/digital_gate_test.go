package dsp

import (
	"math"
	"math/rand"
	"testing"
)

func genSteadyIQ(n int, amp float64) []complex64 {
	iq := make([]complex64, n)
	for i := range iq {
		iq[i] = complex(float32(amp), 0)
	}
	return iq
}

func TestDigitalGatePassesAnalogVoiceToneAndDeadCarrier(t *testing.T) {
	dg := NewDigitalGate(true, "normal", "block", 5000.0, true)
	iq := genSteadyIQ(IntermediateFrame, 0.25)
	disc := make([]float32, IntermediateFrame)
	ctcss := CTCSSResult{Matched: true, DetectedHz: 100.0, SNRDB: 18.0}

	// 1. Dead carrier + 100 Hz CTCSS (600 Hz dev) -> must NEVER trigger.
	for f := 0; f < 15; f++ {
		for i := range disc {
			tSec := float64(f*IntermediateFrame+i) / float64(IntermediateRateHz)
			disc[i] = float32((600.0 / 5000.0) * math.Sin(2*math.Pi*100.0*tSec))
		}
		res := dg.Analyze(iq, disc, true, 22.0, ctcss)
		if res.Detected || res.Gated {
			t.Fatalf("dead carrier + PL falsely triggered digital gate at frame %d: %+v", f, res)
		}
	}

	// 2. Pure 1000 Hz bench test tone (3000 Hz dev) -> must NEVER trigger.
	for f := 0; f < 15; f++ {
		for i := range disc {
			tSec := float64(f*IntermediateFrame+i) / float64(IntermediateRateHz)
			disc[i] = float32((3000.0 / 5000.0) * math.Sin(2*math.Pi*1000.0*tSec))
		}
		res := dg.Analyze(iq, disc, true, 25.0, ctcss)
		if res.Detected || res.Gated {
			t.Fatalf("1 kHz test tone falsely triggered digital gate at frame %d: %+v", f, res)
		}
	}

	// 3. Simulated syllabic analog FM speech (formants 400/900/1450 Hz with speech envelope) -> must NEVER trigger.
	for f := 0; f < 25; f++ {
		for i := range disc {
			tSec := float64(f*IntermediateFrame+i) / float64(IntermediateRateHz)
			env := math.Pow(math.Max(0, math.Sin(2*math.Pi*3.5*tSec)), 2.5)
			voice := 0.55*math.Sin(2*math.Pi*420.0*tSec) +
				0.30*math.Sin(2*math.Pi*920.0*tSec) +
				0.15*math.Sin(2*math.Pi*1480.0*tSec)
			disc[i] = float32(0.55 * env * voice)
		}
		res := dg.Analyze(iq, disc, true, 20.0, ctcss)
		if res.Detected || res.Gated {
			t.Fatalf("analog speech falsely triggered digital gate at frame %d: %+v", f, res)
		}
	}
}

func TestDigitalGateDetectsDMRTDMAAndContinuous4FSK(t *testing.T) {
	// 1. Single-slot DMR TDMA (27.5 ms ON / 32.5 ms OFF repeating every 60 ms + 4800 sym/s 4FSK).
	dg := NewDigitalGate(true, "normal", "block", 5000.0, false)
	rng := rand.New(rand.NewSource(42))
	levels := [4]float64{-1944.0 / 5000.0, -648.0 / 5000.0, 648.0 / 5000.0, 1944.0 / 5000.0}
	const symSamples = IntermediateRateHz / 4800 // 10 samples per symbol @ 48 kHz

	iq := make([]complex64, IntermediateFrame)
	disc := make([]float32, IntermediateFrame)
	var curSym float64
	detectedTDMA := false
	gatedTDMA := false

	for f := 0; f < 16; f++ {
		for i := 0; i < IntermediateFrame; i++ {
			globalIdx := f*IntermediateFrame + i
			if globalIdx%symSamples == 0 {
				curSym = levels[rng.Intn(4)]
			}
			// 60 ms TDMA cycle = 2880 samples @ 48 kHz; 27.5 ms ON = 1320 samples
			posInCycle := globalIdx % 2880
			if posInCycle < 1320 {
				iq[i] = complex(0.30, 0)
				disc[i] = float32(curSym)
			} else {
				iq[i] = complex(0.005, 0)
				disc[i] = float32(rng.NormFloat64() * 0.05)
			}
		}
		res := dg.Analyze(iq, disc, true, 16.0, CTCSSResult{})
		if res.Detected && res.Mode == "DMR-TDMA" {
			detectedTDMA = true
		}
		if res.Gated {
			gatedTDMA = true
		}
	}
	if !detectedTDMA || !gatedTDMA {
		t.Fatalf("expected DMR-TDMA to be detected and gated (detected=%v gated=%v)", detectedTDMA, gatedTDMA)
	}

	// 2. Continuous dual-slot DMR / P25 / YSF 4FSK (constant RF envelope, 4800 sym/s 4-level FSK)
	// in "log_only" mode -> must detect 4FSK/Digital WITHOUT gating audio!
	dgLog := NewDigitalGate(true, "normal", "log_only", 5000.0, false)
	steadyIQ := genSteadyIQ(IntermediateFrame, 0.30)
	detected4FSK := false
	for f := 0; f < 12; f++ {
		for i := 0; i < IntermediateFrame; i++ {
			if i%symSamples == 0 {
				curSym = levels[rng.Intn(4)]
			}
			disc[i] = float32(curSym)
		}
		res := dgLog.Analyze(steadyIQ, disc, true, 22.0, CTCSSResult{})
		if res.Gated {
			t.Fatalf("log_only mode must never gate audio: %+v", res)
		}
		if res.Detected && res.Mode == "4FSK/Digital" {
			detected4FSK = true
		}
	}
	if !detected4FSK {
		t.Fatal("expected continuous 4800 sym/s 4FSK to be detected as 4FSK/Digital")
	}
}

func TestDigitalGateDisabledIsZeroOp(t *testing.T) {
	dg := NewDigitalGate(false, "high", "block", 5000.0, false)
	res := dg.Analyze(genSteadyIQ(IntermediateFrame, 0.3), make([]float32, IntermediateFrame), true, 20.0, CTCSSResult{})
	if res.Detected || res.Gated {
		t.Fatalf("disabled gate must never detect or gate: %+v", res)
	}
}
