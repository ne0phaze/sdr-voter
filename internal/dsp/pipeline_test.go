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

	// 2. Weak / under-deviated station (-36 dBFS quiet HT voice -> +/-0.022 amplitude):
	// must amplify quickly within 200 ms and lift by > +10 dB.
	lev.Reset()
	var sumSq float64
	var weakCount int
	for f := 0; f < 20; f++ { // 400 ms total
		for i := 0; i < frameLen; i++ {
			tSec := float64(f*frameLen+i) / sr
			env := 0.65 + 0.35*math.Sin(2.0*math.Pi*4.0*tSec)
			samples[i] = 0.035 * env * math.Sin(2.0*math.Pi*800.0*tSec)
		}
		lev.ProcessFrame(samples[:], true)
		if f >= 10 { // after 200 ms, boost must already be locked in
			for _, v := range samples {
				sumSq += v * v
				weakCount++
			}
		}
	}
	outRMSDBFS := 10.0 * math.Log10(sumSq/float64(weakCount)+1e-12)
	if lev.GainDB() < 9.5 {
		t.Fatalf("expected fast strong AGC boost (>= +9.5 dB) on weak under-deviated station, got %.2f dB", lev.GainDB())
	}
	if outRMSDBFS < -26.0 || outRMSDBFS > -13.0 {
		t.Fatalf("expected weak station lifted into AllStarLink-safe -26..-13 dBFS range, got %.1f dBFS", outRMSDBFS)
	}

	// 3. Dead-carrier / silent floor (-48 dBFS, below -42 dBFS voice-activity gate): must NOT boost silence!
	lev.Reset()
	for f := 0; f < 30; f++ {
		for i := 0; i < frameLen; i++ {
			tSec := float64(f*frameLen+i) / sr
			samples[i] = 0.004 * math.Sin(2.0*math.Pi*1200.0*tSec)
		}
		lev.ProcessFrame(samples[:], true)
	}
	if math.Abs(lev.GainDB()) > 0.01 {
		t.Fatalf("expected voice-activity gate to hold gain at 0.0 dB during dead-carrier silence, got %.2f dB", lev.GainDB())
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

func TestDualTimescaleFastUnkeyStrongVsWeak(t *testing.T) {
	cfg := config.Default().Squelch
	cfg.Mode = "noise"
	cfg.HangMs = 250 // 13 frames
	cfg.FastUnkey = true
	cfg.FastUnkeyMinDB = 16.0

	// 1. Strong full-quieting signal (~25 dB quieting): must fast-unkey immediately on abrupt noise burst.
	sqStrong := dsp.NewSquelch(cfg)
	// Seed open noise floor at -2 dB.
	for i := 0; i < 5; i++ {
		sqStrong.UpdateDetailed(dsp.SquelchInput{CarrierDBFS: -80, NoisePowerDB: -2.0, MaxSubNoiseDB: -2.0, HasSubNoise: true})
	}
	// Hold strong carrier (~25 dB quieting) for 6 frames so 60 ms history is populated.
	var st dsp.SquelchState
	for i := 0; i < 6; i++ {
		st = sqStrong.UpdateDetailed(dsp.SquelchInput{CarrierDBFS: -25, NoisePowerDB: -27.0, MaxSubNoiseDB: -26.5, HasSubNoise: true})
	}
	if !st.SquelchOpen {
		t.Fatalf("expected squelch open on strong signal, got %+v", st)
	}
	// Loud speech splatter on a solidly keyed 5W HT (carrier steady at -25 dBFS, 5 ms sub-frame noise spikes to -2 dB):
	// must NOT false-unkey or chop squelch!
	splash := sqStrong.UpdateDetailed(dsp.SquelchInput{CarrierDBFS: -25, NoisePowerDB: -14.0, MaxSubNoiseDB: -2.0, HasSubNoise: true, VoiceRMS: 0.35})
	if !splash.SquelchOpen || splash.FastUnkey {
		t.Fatalf("expected steady-carrier 5W HT speech splatter NOT to fast-unkey, got %+v", splash)
	}
	// Abrupt genuine unkey: carrier drops and sub-frame noise spikes back to -2 dB.
	unkey := sqStrong.UpdateDetailed(dsp.SquelchInput{CarrierDBFS: -80, NoisePowerDB: -2.5, MaxSubNoiseDB: -2.0, HasSubNoise: true})
	if unkey.SquelchOpen || !unkey.FastUnkey || unkey.RSSI != 0 {
		t.Fatalf("expected immediate fast-unkey COR drop on strong signal, got %+v", unkey)
	}

	// 2. Weak mobile signal (~10 dB quieting < 16 dB): brief fade must hold open through hang window.
	sqWeak := dsp.NewSquelch(cfg)
	for i := 0; i < 5; i++ {
		sqWeak.UpdateDetailed(dsp.SquelchInput{CarrierDBFS: -80, NoisePowerDB: -2.0, MaxSubNoiseDB: -2.0, HasSubNoise: true})
	}
	for i := 0; i < 6; i++ {
		st = sqWeak.UpdateDetailed(dsp.SquelchInput{CarrierDBFS: -45, NoisePowerDB: -12.0, MaxSubNoiseDB: -11.5, HasSubNoise: true})
	}
	if !st.SquelchOpen {
		t.Fatalf("expected squelch open on weak signal, got %+v", st)
	}
	fade := sqWeak.UpdateDetailed(dsp.SquelchInput{CarrierDBFS: -80, NoisePowerDB: -2.5, MaxSubNoiseDB: -2.0, HasSubNoise: true})
	if !fade.SquelchOpen || fade.FastUnkey {
		t.Fatalf("expected weak signal fade to ride through hang window without fast-unkey, got %+v", fade)
	}
}

func TestBEWSpeechGatedRSSIHold(t *testing.T) {
	cfg := config.Default().Squelch
	cfg.Mode = "noise"
	cfg.RSSIBewMode = "normal"
	cfg.FastUnkey = false

	sq := dsp.NewSquelch(cfg)
	for i := 0; i < 5; i++ {
		sq.UpdateDetailed(dsp.SquelchInput{CarrierDBFS: -80, NoisePowerDB: -2.0})
	}
	// Quiet carrier settles at 24 dB quieting.
	var base dsp.SquelchState
	for i := 0; i < 8; i++ {
		base = sq.UpdateDetailed(dsp.SquelchInput{CarrierDBFS: -25, NoisePowerDB: -26.0, VoiceRMS: 0.01})
	}
	if !base.SquelchOpen || base.RSSI < 180 {
		t.Fatalf("expected strong baseline RSSI >= 180, got %+v", base)
	}

	// Loud speech syllable splashes +12 dB noise into out-of-band detector: BEW must hold RSSI steady!
	duringSpeech := sq.UpdateDetailed(dsp.SquelchInput{CarrierDBFS: -25, NoisePowerDB: -14.0, VoiceRMS: 0.30})
	if !duringSpeech.RSSIHeld {
		t.Fatalf("expected RSSIHeld=true during loud voice modulation, got %+v", duringSpeech)
	}
	if int(base.RSSI)-int(duringSpeech.RSSI) > 5 {
		t.Fatalf("expected BEW to prevent voice-induced RSSI drop: baseline=%d duringSpeech=%d", base.RSSI, duringSpeech.RSSI)
	}
}

func TestRTCMCompatRSSICurveMonotonic(t *testing.T) {
	cfg := config.Default().Squelch
	cfg.Mode = "noise"
	cfg.RSSIBewMode = "off"
	cfg.RSSICurve = "rtcm_compat"
	cfg.AttackMs = 20

	var prev uint8
	for _, q := range []float64{7.0, 10.0, 14.0, 18.0, 24.0, 32.0} {
		sq := dsp.NewSquelch(cfg)
		for i := 0; i < 5; i++ {
			sq.Update(-80, -2.0, dsp.CTCSSResult{})
		}
		var st dsp.SquelchState
		for i := 0; i < 10; i++ {
			st = sq.Update(-25, -2.0-q, dsp.CTCSSResult{})
		}
		if !st.SquelchOpen || st.RSSI < 1 {
			t.Fatalf("quieting %.1f dB: expected open with RSSI >= 1, got %+v", q, st)
		}
		if st.RSSI <= prev {
			t.Fatalf("expected strictly increasing rtcm_compat RSSI at %.1f dB: prev=%d cur=%d", q, prev, st.RSSI)
		}
		prev = st.RSSI
	}
	// At 32 dB quieting, RTCM hybrid curve should be near top of range (>220).
	if prev < 220 {
		t.Fatalf("expected high rtcm_compat RSSI at 32 dB quieting, got %d", prev)
	}
}

func TestDeemphasisMatchedPoleZeroAccuracy(t *testing.T) {
	const sr = 8000.0
	const tau = 750e-6

	measureGainDB := func(freqHz float64) float64 {
		f := dsp.NewDeemphasisFilter(sr, tau)
		var sumSq float64
		const settle = 800
		const meas = 800
		for i := 0; i < settle+meas; i++ {
			x := math.Sin(2.0 * math.Pi * freqHz * float64(i) / sr)
			y := f.Process(x)
			if i >= settle {
				sumSq += y * y
			}
		}
		rms := math.Sqrt(sumSq / float64(meas))
		// Input sine RMS is 1/sqrt(2)
		return 20.0 * math.Log10(rms*math.Sqrt2)
	}

	g1k := measureGainDB(1000.0)
	if math.Abs(g1k) > 0.2 {
		t.Fatalf("expected 0 dB unity gain at 1000 Hz, got %.2f dB", g1k)
	}
	for _, tc := range []struct {
		freq   float64
		wantDB float64
	}{
		{300.0, 8.62},
		{2000.0, -5.88},
		{3200.0, -9.93},
	} {
		got := measureGainDB(tc.freq)
		if math.Abs(got-tc.wantDB) > 0.45 {
			t.Fatalf("de-emphasis at %.0f Hz: got %.2f dB, want %.2f dB (+/-0.45 dB)", tc.freq, got, tc.wantDB)
		}
	}
}

func TestHighPass6thOrderRejectsCTCSSAndPassesVoice(t *testing.T) {
	const sr = 8000.0
	measureDB := func(freqHz float64) float64 {
		f := dsp.NewHighPass6th(300.0, sr)
		var sumSq float64
		const settle = 1200
		const meas = 800
		for i := 0; i < settle+meas; i++ {
			x := math.Sin(2.0 * math.Pi * freqHz * float64(i) / sr)
			y := f.Process(x)
			if i >= settle {
				sumSq += y * y
			}
		}
		return 20.0 * math.Log10(math.Sqrt(sumSq/float64(meas))*math.Sqrt2+1e-12)
	}

	if db100 := measureDB(100.0); db100 > -50.0 {
		t.Fatalf("expected 6th-order 300 Hz HPF to attenuate 100 Hz below -50 dB, got %.1f dB", db100)
	}
	if db500 := measureDB(500.0); math.Abs(db500) > 0.5 {
		t.Fatalf("expected 6th-order 300 Hz HPF passband flat at 500 Hz (+/-0.5 dB), got %.2f dB", db500)
	}
}

func TestMulawLUTMatchesITUReferenceExhaustive(t *testing.T) {
	refEncode := func(sample int16) byte {
		sign := byte(0)
		pcm := int(sample)
		if pcm < 0 {
			sign = 0x80
			pcm = -pcm
		}
		if pcm > 32635 {
			pcm = 32635
		}
		pcm += 0x84
		exp := byte(7)
		for mask := 0x4000; (pcm&mask) == 0 && exp > 0; mask >>= 1 {
			exp--
		}
		mant := byte((pcm >> (exp + 3)) & 0x0F)
		return ^(sign | (exp << 4) | mant)
	}
	for s := -32768; s <= 32767; s++ {
		got := dsp.LinearToMulaw(int16(s))
		want := refEncode(int16(s))
		if got != want {
			t.Fatalf("mulaw mismatch at %d: got 0x%02x want 0x%02x", s, got, want)
		}
	}
}

func TestHostAudioFlagsOverridePLFilter(t *testing.T) {
	cfg := config.Default()
	cfg.SDR.SynthProfile = "steady"
	cfg.SDR.SynthCTCSSHz = 103.5
	cfg.SDR.SynthVoiceHz = 0 // Only 103.5 Hz PL tone
	cfg.SDR.SynthSNRDB = 30.0
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 103.5

	src := sdr.NewSynthSource(cfg.SDR, false)
	p, err := dsp.NewPipeline(src.SampleRateHz(), cfg.DSP, cfg.Squelch, true)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}

	// Host sets FlagNoSubAudibleHPF + FlagFlatAudio -> PL tone should pass into output audio!
	p.SetHostAudioFlags(true, true)
	frames := runFrames(t, src, p, 35)
	if frames[len(frames)-1].AudioRMSDBFS < -30.0 {
		t.Fatalf("expected PL tone to pass when host sets NoPLFilter=true, got %.1f dBFS", frames[len(frames)-1].AudioRMSDBFS)
	}

	// Clearing host flags reverts to local 6th-order HPF + notch -> PL tone suppressed < -45 dBFS.
	p.ClearHostAudioFlags()
	frames2 := runFrames(t, src, p, 20)
	if frames2[len(frames2)-1].AudioRMSDBFS > -45.0 {
		t.Fatalf("expected PL tone suppressed after ClearHostAudioFlags, got %.1f dBFS", frames2[len(frames2)-1].AudioRMSDBFS)
	}
}

func TestOutPeakDevCalibratedToAllStarLink3kHzRef(t *testing.T) {
	// Synthesize a 1 kHz FM tone at 2500 Hz RF deviation (0.50 normalized amplitude before audio_gain).
	// Set audio_gain so post-gain 1 kHz tone peak = 0.4135 (AllStarLink chan_voter 3.0 kHz ref = 60% of 0 dBm0 0.6891):
	//   audio_gain = 0.4135 / 0.50 = 0.827
	// Expect OutPeakDevHz to report ~3000 Hz (+/- 250 Hz), matching chan_voter.c ulaw_digital_milliwatt scaling.
	cfg := config.Default()
	cfg.SDR.SynthProfile = "steady"
	cfg.SDR.SynthCTCSSHz = 100.0
	cfg.SDR.SynthVoiceHz = 1000.0
	cfg.SDR.SynthSNRDB = 35.0
	cfg.DSP.MaxDeviationHz = 5000.0
	cfg.DSP.Deemphasis = false
	cfg.DSP.AudioGain = 0.827
	cfg.Squelch.Mode = "ctcss"
	cfg.Squelch.CTCSSHz = 100.0

	src := sdr.NewSynthSource(cfg.SDR, false)
	p, err := dsp.NewPipeline(src.SampleRateHz(), cfg.DSP, cfg.Squelch, true)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}
	frames := runFrames(t, src, p, 40)
	last := frames[len(frames)-1]
	if math.Abs(last.OutPeakDevHz-3000.0) > 250.0 {
		t.Fatalf("expected ASL-calibrated OutPeakDevHz ~3000 Hz (within +/-250 Hz), got %.1f Hz (RMS=%.1f dBFS)",
			last.OutPeakDevHz, last.AudioRMSDBFS)
	}
}
