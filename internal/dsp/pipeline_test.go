package dsp_test

import (
	"math"
	"testing"

	"github.com/ne0phaze/sdr-voter/internal/config"
	"github.com/ne0phaze/sdr-voter/internal/dsp"
	"github.com/ne0phaze/sdr-voter/internal/sdr"
)

func runFrames(t *testing.T, src sdr.Source, p *dsp.Pipeline, count int) []dsp.FrameResult {
	t.Helper()
	buf := make([]complex64, p.IQFrameLen())
	out := make([]dsp.FrameResult, 0, count)
	for i := 0; i < count; i++ {
		n, err := src.ReadIQ(buf)
		if err != nil || n != len(buf) {
			t.Fatalf("ReadIQ frame %d: n=%d err=%v", i, n, err)
		}
		res, err := p.ProcessFrame(buf)
		if err != nil {
			t.Fatalf("ProcessFrame %d: %v", i, err)
		}
		out = append(out, res)
	}
	return out
}

func TestPipelineNoiseOnlyStaysClosed(t *testing.T) {
	cfg := config.Default()
	cfg.SDR.SynthProfile = "noise_only"
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 100.0

	src := sdr.NewSynthSource(cfg.SDR, false)
	p, err := dsp.NewPipeline(src.SampleRateHz(), cfg.DSP, cfg.Squelch, true)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}

	frames := runFrames(t, src, p, 80) // 1.6 seconds
	for i, f := range frames {
		if f.Squelch.SquelchOpen {
			t.Fatalf("frame %d: expected squelch closed on pure noise, got open (RSSI=%d, quiet=%.1f dB)",
				i, f.Squelch.RSSI, f.Squelch.QuietingDB)
		}
		if f.Squelch.RSSI != 0 {
			t.Fatalf("frame %d: expected RSSI=0 when squelch closed, got %d", i, f.Squelch.RSSI)
		}
	}
}

func TestPipelineKeyedToneDetectsCTCSSOpensAndCloses(t *testing.T) {
	for _, tone := range []float64{67.0, 100.0, 141.3, 250.3} {
		t.Run("tone", func(t *testing.T) {
			cfg := config.Default()
			cfg.SDR.SynthProfile = "keyed_tone"
			cfg.SDR.SynthCTCSSHz = tone
			cfg.SDR.SynthVoiceHz = 1000.0
			cfg.SDR.SynthSNRDB = 24.0
			cfg.SDR.SynthKeyOnSec = 1.2
			cfg.SDR.SynthKeyOffSec = 1.0
			cfg.Squelch.Mode = "ctcss"
			cfg.Squelch.CTCSSHz = tone

			src := sdr.NewSynthSource(cfg.SDR, false)
			p, err := dsp.NewPipeline(src.SampleRateHz(), cfg.DSP, cfg.Squelch, true)
			if err != nil {
				t.Fatalf("NewPipeline: %v", err)
			}

			// Warmup noise is 0.6s (30 frames), key-on is 1.2s (frames 30..90), key-off is 1.0s (frames 90..140).
			frames := runFrames(t, src, p, 140)

			// During initial noise (frame 20): closed.
			if frames[20].Squelch.SquelchOpen {
				t.Fatalf("tone %.1f: expected closed during initial noise", tone)
			}

			// Mid key-on (frame 75 = 1.5s, 0.9s into key-on): open, CTCSS matched, strong RSSI.
			mid := frames[75]
			if !mid.Squelch.SquelchOpen {
				t.Fatalf("tone %.1f: expected squelch OPEN during key-on (quiet=%.1f dB, car=%.1f dBFS, ctcss=%.1f snr=%.1f)",
					tone, mid.Squelch.QuietingDB, mid.Squelch.CarrierDBFS, mid.CTCSS.DetectedHz, mid.CTCSS.SNRDB)
			}
			if math.Abs(mid.CTCSS.DetectedHz-tone) > 1.5 {
				t.Fatalf("tone %.1f: detected wrong CTCSS %.1f Hz", tone, mid.CTCSS.DetectedHz)
			}
			if mid.Squelch.RSSI < 100 {
				t.Fatalf("tone %.1f: expected strong RSSI >= 100 on 24 dB SNR signal, got %d (quiet=%.1f dB)",
					tone, mid.Squelch.RSSI, mid.Squelch.QuietingDB)
			}
			if mid.AudioRMSDBFS < -25.0 {
				t.Fatalf("tone %.1f: expected audible 1 kHz voice tone in PCM16, got RMS %.1f dBFS",
					tone, mid.AudioRMSDBFS)
			}

			// Well after key-off + hang (frame 135): closed again, RSSI=0.
			end := frames[135]
			if end.Squelch.SquelchOpen || end.Squelch.RSSI != 0 {
				t.Fatalf("tone %.1f: expected squelch CLOSED after key-off, got open=%v rssi=%d",
					tone, end.Squelch.SquelchOpen, end.Squelch.RSSI)
			}
		})
	}
}

func TestPipelineRejectsWrongCTCSS(t *testing.T) {
	cfg := config.Default()
	cfg.SDR.SynthProfile = "keyed_tone"
	cfg.SDR.SynthCTCSSHz = 141.3
	cfg.SDR.SynthSNRDB = 25.0
	cfg.SDR.SynthKeyOnSec = 1.5
	cfg.SDR.SynthKeyOffSec = 0.5
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 100.0 // Expect 100.0 Hz while transmitter sends 141.3 Hz

	src := sdr.NewSynthSource(cfg.SDR, false)
	p, err := dsp.NewPipeline(src.SampleRateHz(), cfg.DSP, cfg.Squelch, true)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}

	frames := runFrames(t, src, p, 95)
	mid := frames[80]
	if math.Abs(mid.CTCSS.DetectedHz-141.3) > 1.5 {
		t.Fatalf("expected CTCSS detector to report 141.3 Hz, got %.1f Hz", mid.CTCSS.DetectedHz)
	}
	if mid.CTCSS.Matched {
		t.Fatal("expected CTCSS.Matched == false for mismatched tone")
	}
	if mid.Squelch.SquelchOpen || mid.Squelch.RSSI != 0 {
		t.Fatalf("expected squelch closed on wrong CTCSS, got open=%v rssi=%d", mid.Squelch.SquelchOpen, mid.Squelch.RSSI)
	}
}

func TestMulawRoundTrip(t *testing.T) {
	testVals := []int16{0, 128, -128, 1024, -1024, 8192, -8192, 24000, -24000}
	for _, v := range testVals {
		u := dsp.LinearToMulaw(v)
		got := dsp.MulawToLinear(u)
		diff := math.Abs(float64(got) - float64(v))
		// G.711 mu-law quantization error is < 5% of amplitude (plus small floor near 0).
		tol := math.Max(16.0, math.Abs(float64(v))*0.05)
		if diff > tol {
			t.Fatalf("mulaw round-trip for %d -> 0x%02x -> %d exceeded tolerance %.1f", v, u, got, tol)
		}
	}
}

func TestPipelineSquelchTailEliminatorMutesUnkeyCrash(t *testing.T) {
	cfg := config.Default()
	cfg.SDR.SynthProfile = "keyed_tone"
	cfg.SDR.SynthCTCSSHz = 103.5
	cfg.SDR.SynthVoiceHz = 0 // Unmodulated carrier so any unkey noise burst stands out dramatically
	cfg.SDR.SynthSNRDB = 28.0
	cfg.SDR.SynthKeyOnSec = 1.0
	cfg.SDR.SynthKeyOffSec = 1.0
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 103.5
	cfg.Squelch.HangMs = 250

	src := sdr.NewSynthSource(cfg.SDR, false)
	p, err := dsp.NewPipeline(src.SampleRateHz(), cfg.DSP, cfg.Squelch, true)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}

	// Warmup noise: frames 0..29, key-on: frames 30..79, key-off: frames 80..129.
	frames := runFrames(t, src, p, 130)

	if !frames[65].Squelch.SquelchOpen {
		t.Fatalf("expected squelch open during key-on, got %+v", frames[65].Squelch)
	}

	// Verify STE mutes the unkey noise crash across the entire key-off + 250 ms hang window.
	// Previously raw discriminator noise leaked at -5 dBFS for ~15 frames!
	var sawTailMuted bool
	for i := 80; i < 120; i++ {
		if frames[i].TailMuted {
			sawTailMuted = true
		}
		if frames[i].AudioRMSDBFS > -28.0 {
			t.Fatalf("frame %d (unkey/hang): squelch crash leaked into audio! RMS=%.1f dBFS (squelchOpen=%v tailMuted=%v rawQuiet=%.1f)",
				i, frames[i].AudioRMSDBFS, frames[i].Squelch.SquelchOpen, frames[i].TailMuted, frames[i].Squelch.RawQuietingDB)
		}
	}
	if !sawTailMuted {
		t.Fatal("expected TailMuted=true during unkey hang frames")
	}
}

func TestPipelineHighSampleRates960kAnd1920k(t *testing.T) {
	for _, rate := range []int{960000, 1920000} {
		cfg := config.Default()
		cfg.SDR.SampleRateHz = rate
		cfg.SDR.SynthProfile = "steady"
		cfg.SDR.SynthCTCSSHz = 103.5
		cfg.SDR.SynthVoiceHz = 1000.0
		cfg.SDR.SynthSNRDB = 24.0
		cfg.Squelch.Mode = "ctcss"
		cfg.Squelch.CTCSSHz = 103.5

		src := sdr.NewSynthSource(cfg.SDR, false)
		p, err := dsp.NewPipeline(src.SampleRateHz(), cfg.DSP, cfg.Squelch, true)
		if err != nil {
			t.Fatalf("rate %d NewPipeline: %v", rate, err)
		}

		frames := runFrames(t, src, p, 35)
		last := frames[len(frames)-1]
		if !last.Squelch.SquelchOpen || !last.CTCSS.Matched || last.Squelch.RSSI < 120 {
			t.Fatalf("rate %d: expected open/locked/strong RSSI, got sql=%+v ctcss=%+v", rate, last.Squelch, last.CTCSS)
		}
		if last.AudioRMSDBFS < -25.0 {
			t.Fatalf("rate %d: expected audible 1 kHz tone, got %.1f dBFS", rate, last.AudioRMSDBFS)
		}
	}
}

func TestSquelchNoiseFloorTracksDownWhenCarrierPresent(t *testing.T) {
	cfg := config.Default().Squelch
	cfg.Mode = "ctcss"
	cfg.CTCSSHz = 103.5
	cfg.CarrierOpenDBFS = -55.0
	cfg.CarrierCloseDBFS = -58.0

	sq := dsp.NewSquelch(cfg)
	// Seed high noise spike while RF floor is -30 dBFS (so carrier_present stays true).
	st := sq.Update(-30.0, -2.0, dsp.CTCSSResult{})
	if !st.CarrierPresent {
		t.Fatal("expected carrier_present=true at -30 dBFS")
	}
	highFloor := st.NoiseFloorDB

	// Feed steady -4.5 dB open noise for 200 frames; floor must drift downward despite carrier_present=true.
	for i := 0; i < 200; i++ {
		st = sq.Update(-30.0, -4.5, dsp.CTCSSResult{})
	}
	if st.NoiseFloorDB >= highFloor-0.5 {
		t.Fatalf("expected noiseFloorDB to drift downward from %.2f toward -4.5, stuck at %.2f", highFloor, st.NoiseFloorDB)
	}
}

func TestPipelineDetectsADCClipping(t *testing.T) {
	cfg := config.Default()
	p, err := dsp.NewPipeline(cfg.SDR.SampleRateHz, cfg.DSP, cfg.Squelch, true)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}
	clippedIQ := make([]complex64, p.IQFrameLen())
	for i := range clippedIQ {
		clippedIQ[i] = complex(1.0, -1.0)
	}
	res, err := p.ProcessFrame(clippedIQ)
	if err != nil {
		t.Fatalf("ProcessFrame: %v", err)
	}
	if !res.ADCClipped || res.ADCClipPercent < 99.0 {
		t.Fatalf("expected ADCClipped=true (~100%%), got clipped=%v pct=%.1f", res.ADCClipped, res.ADCClipPercent)
	}
	if res.WidebandDBFS < 2.0 {
		t.Fatalf("expected WidebandDBFS ~ +3.0 dBFS on full-scale (+/-1,+/-1), got %.1f", res.WidebandDBFS)
	}
}

func TestPipelineCTCSSNotchSuppressesPLHum(t *testing.T) {
	cfg := config.Default()
	cfg.SDR.SynthProfile = "steady"
	cfg.SDR.SynthCTCSSHz = 103.5
	cfg.SDR.SynthVoiceHz = 0 // No voice, only 103.5 Hz CTCSS tone
	cfg.SDR.SynthSNRDB = 30.0
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 103.5

	src := sdr.NewSynthSource(cfg.SDR, false)
	p, err := dsp.NewPipeline(src.SampleRateHz(), cfg.DSP, cfg.Squelch, true)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}
	frames := runFrames(t, src, p, 40)
	last := frames[len(frames)-1]
	if !last.Squelch.SquelchOpen || !last.CTCSS.Matched {
		t.Fatalf("expected open + PL lock, got %+v %+v", last.Squelch, last.CTCSS)
	}
	// With 4th-order 300 Hz HPF + 103.5 Hz notch, unmodulated carrier with PL must be very quiet (<-45 dBFS).
	if last.AudioRMSDBFS > -45.0 {
		t.Fatalf("expected CTCSS notch + HPF to suppress 103.5 Hz hum below -45 dBFS, got %.1f dBFS", last.AudioRMSDBFS)
	}
}

func TestPipelineOffsetTuningEliminatesClippingBuzz(t *testing.T) {
	cfg := config.Default()
	cfg.SDR.SampleRateHz = 240000
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 103.5

	p, err := dsp.NewPipeline(cfg.SDR.SampleRateHz, cfg.DSP, cfg.Squelch, true)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}
	const offsetHz = 53000
	p.SetTuningOffsetHz(offsetHz)

	// Synthesize a 100% hard-clipped FM carrier with 103.5 Hz PL and 425 Hz crystal offset
	// sitting at +53 kHz baseband (simulating an HT 10 feet from an 8-bit RTL-SDR).
	sr := float64(cfg.SDR.SampleRateHz)
	frameLen := p.IQFrameLen()
	buf := make([]complex64, frameLen)
	phase := 0.0
	var last dsp.FrameResult
	for f := 0; f < 35; f++ {
		for i := 0; i < frameLen; i++ {
			tSec := float64(f*frameLen+i) / sr
			instF := float64(offsetHz) + 425.0 + 600.0*math.Cos(2.0*math.Pi*103.5*tSec)
			phase += 2.0 * math.Pi * instF / sr
			// 100% hard clipping to +/-1.0 like an overloaded 8-bit RTL-SDR ADC
			re := math.Max(-1.0, math.Min(1.0, 4.5*math.Cos(phase)))
			im := math.Max(-1.0, math.Min(1.0, 4.5*math.Sin(phase)))
			re = math.Round(re*127.5) / 127.5
			im = math.Round(im*127.5) / 127.5
			buf[i] = complex(float32(re), float32(im))
		}
		last, err = p.ProcessFrame(buf)
		if err != nil {
			t.Fatalf("ProcessFrame %d: %v", f, err)
		}
	}
	if !last.Squelch.SquelchOpen || !last.CTCSS.Matched {
		t.Fatalf("expected squelch open + 103.5 Hz PL lock under offset-tuned clipped carrier, got sql=%+v ctcss=%+v", last.Squelch, last.CTCSS)
	}
	// Without offset tuning this buzzes around -23..-33 dBFS; with +53 kHz offset tuning it must be < -48 dBFS!
	if last.AudioRMSDBFS > -48.0 {
		t.Fatalf("expected +53 kHz offset tuning to eliminate clipping buzz (<-48 dBFS), got %.1f dBFS", last.AudioRMSDBFS)
	}
}

func TestAudioLevelerTamesOverDrivenAndBoostsWeakStations(t *testing.T) {
	const sr = 8000.0
	const frameLen = dsp.AudioFrameSamples

	// 1. Over-driven station (~7.0 kHz peak deviation on a 5.0 kHz channel -> +/-1.40 amplitude).
	lev := dsp.NewAudioLeveler(true, 5000.0, 3500.0, 12.0, 12.0, sr)
	var samples [frameLen]float64
	var maxPeak float64
	for f := 0; f < 25; f++ { // 500 ms
		for i := 0; i < frameLen; i++ {
			tSec := float64(f*frameLen+i) / sr
			samples[i] = 1.40 * math.Sin(2.0*math.Pi*1000.0*tSec)
		}
		lev.ProcessFrame(samples[:], true)
		if f >= 5 {
			for _, v := range samples {
				if a := math.Abs(v); a > maxPeak {
					maxPeak = a
				}
			}
		}
	}
	if maxPeak > 0.72 {
		t.Fatalf("expected over-driven station peak <= 0.72 (~3.5 kHz ceiling), got %.3f", maxPeak)
	}
	if lev.GainDB() > -4.0 {
		t.Fatalf("expected strong AGC cut (< -4.0 dB) on 7 kHz over-driven audio, got %.2f dB", lev.GainDB())
	}

	// 2. Weak / under-deviated station (~800 Hz peak deviation -> +/-0.16 amplitude, speech-like modulation).
	lev.Reset()
	var sumSq float64
	var weakCount int
	for f := 0; f < 40; f++ { // 800 ms
		for i := 0; i < frameLen; i++ {
			tSec := float64(f*frameLen+i) / sr
			// Speech-like crest factor (~0.065 RMS, 0.16 peak, above -28 dBFS gate)
			env := 0.5 + 0.5*math.Sin(2.0*math.Pi*4.0*tSec)
			samples[i] = 0.16 * env * math.Sin(2.0*math.Pi*800.0*tSec)
		}
		lev.ProcessFrame(samples[:], true)
		if f >= 20 {
			for _, v := range samples {
				sumSq += v * v
				weakCount++
			}
		}
	}
	outRMSDBFS := 10.0 * math.Log10(sumSq/float64(weakCount)+1e-12)
	if lev.GainDB() < 2.0 {
		t.Fatalf("expected AGC boost (> +2.0 dB) on weak under-deviated station, got %.2f dB", lev.GainDB())
	}
	if outRMSDBFS < -22.0 || outRMSDBFS > -13.0 {
		t.Fatalf("expected weak station lifted into AllStarLink-safe -22..-13 dBFS range, got %.1f dBFS", outRMSDBFS)
	}

	// 3. Silent / weak-signal hiss (-32 dBFS, below -28 dBFS voice-activity gate): must NOT boost hiss!
	lev.Reset()
	for f := 0; f < 30; f++ {
		for i := 0; i < frameLen; i++ {
			tSec := float64(f*frameLen+i) / sr
			samples[i] = 0.025 * math.Sin(2.0*math.Pi*1200.0*tSec)
		}
		lev.ProcessFrame(samples[:], true)
	}
	if math.Abs(lev.GainDB()) > 0.01 {
		t.Fatalf("expected voice-activity gate to hold gain at 0.0 dB during low-level hiss, got %.2f dB", lev.GainDB())
	}
}

func TestPipelineMeasuresVoiceDeviationAndCarrierOffset(t *testing.T) {
	cfg := config.Default()
	cfg.SDR.SampleRateHz = 288000
	cfg.DSP.Deemphasis = false
	cfg.DSP.AudioAGC = false
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 103.5

	p, err := dsp.NewPipeline(cfg.SDR.SampleRateHz, cfg.DSP, cfg.Squelch, true)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}

	// Synthesize FM carrier with +350 Hz crystal offset, 600 Hz PL, and exact 2500 Hz peak voice tone.
	sr := float64(cfg.SDR.SampleRateHz)
	frameLen := p.IQFrameLen()
	buf := make([]complex64, frameLen)
	phase := 0.0
	var last dsp.FrameResult
	for f := 0; f < 35; f++ {
		for i := 0; i < frameLen; i++ {
			tSec := float64(f*frameLen+i) / sr
			instF := 350.0 + 600.0*math.Cos(2.0*math.Pi*103.5*tSec) + 2500.0*math.Cos(2.0*math.Pi*1000.0*tSec)
			phase += 2.0 * math.Pi * instF / sr
			buf[i] = complex(float32(0.5*math.Cos(phase)), float32(0.5*math.Sin(phase)))
		}
		last, err = p.ProcessFrame(buf)
		if err != nil {
			t.Fatalf("ProcessFrame %d: %v", f, err)
		}
	}
	if !last.Squelch.SquelchOpen || !last.CTCSS.Matched {
		t.Fatalf("expected open + PL lock, got sql=%+v ctcss=%+v", last.Squelch, last.CTCSS)
	}
	if math.Abs(last.VoicePeakDevHz-2500.0) > 250.0 {
		t.Fatalf("expected measured VoicePeakDevHz ~2500 Hz (within +/-250 Hz), got %.1f Hz", last.VoicePeakDevHz)
	}
	if math.Abs(last.FreqOffsetHz-350.0) > 80.0 {
		t.Fatalf("expected measured FreqOffsetHz ~+350 Hz (within +/-80 Hz), got %.1f Hz", last.FreqOffsetHz)
	}
}

func TestPipelineOverDrivenAudioSoftLimitsWithoutHardClipping(t *testing.T) {
	cfg := config.Default()
	cfg.SDR.SampleRateHz = 240000
	cfg.DSP.Deemphasis = false // Flat discriminator so peak deviation maps directly to sample amplitude
	cfg.DSP.AudioAGC = true
	cfg.DSP.TargetDevHz = 3500.0
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 103.5

	p, err := dsp.NewPipeline(cfg.SDR.SampleRateHz, cfg.DSP, cfg.Squelch, true)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}

	// Synthesize a severely over-driven FM transmitter: 7.5 kHz voice deviation + 600 Hz PL on a 5 kHz channel.
	sr := float64(cfg.SDR.SampleRateHz)
	frameLen := p.IQFrameLen()
	buf := make([]complex64, frameLen)
	phase := 0.0
	var maxPCM int
	var last dsp.FrameResult
	for f := 0; f < 45; f++ {
		for i := 0; i < frameLen; i++ {
			tSec := float64(f*frameLen+i) / sr
			instF := 600.0*math.Cos(2.0*math.Pi*103.5*tSec) + 7500.0*math.Cos(2.0*math.Pi*1000.0*tSec)
			phase += 2.0 * math.Pi * instF / sr
			buf[i] = complex(float32(0.5*math.Cos(phase)), float32(0.5*math.Sin(phase)))
		}
		last, err = p.ProcessFrame(buf)
		if err != nil {
			t.Fatalf("ProcessFrame %d: %v", f, err)
		}
		if f >= 25 {
			for _, s := range last.PCM16 {
				v := int(s)
				if v < 0 {
					v = -v
				}
				if v > maxPCM {
					maxPCM = v
				}
			}
		}
	}
	if !last.Squelch.SquelchOpen || !last.CTCSS.Matched {
		t.Fatalf("expected squelch open + PL match, got sql=%+v ctcss=%+v", last.Squelch, last.CTCSS)
	}
	// 3.5 kHz target ceiling = 0.70 * 32767 = 22937; ensure well below hard clip (32767) and cleanly leveled.
	if maxPCM > 23500 {
		t.Fatalf("expected over-driven 7.5 kHz FM audio soft-limited <= 23500 (~3.5 kHz), got max PCM16 %d", maxPCM)
	}
	if last.AudioAGCGainDB > -3.0 {
		t.Fatalf("expected negative AudioAGCGainDB (< -3 dB) on 7.5 kHz over-driven signal, got %.2f dB", last.AudioAGCGainDB)
	}
}
