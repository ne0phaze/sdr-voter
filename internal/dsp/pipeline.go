package dsp

import (
	"fmt"
	"math"
	"sync/atomic"

	"github.com/ne0phaze/sdr-voter/internal/config"
)

const (
	IntermediateRateHz = 48000
	AudioRateHz        = 8000
	FrameDurationMs    = 20
	IntermediateFrame  = IntermediateRateHz / (1000 / FrameDurationMs) // 960 samples
	AudioFrameSamples  = AudioRateHz / (1000 / FrameDurationMs)        // 160 samples
	noiseSubFrames     = 4                                             // 5 ms sub-frame noise evaluation
	noiseSubLen        = IntermediateFrame / noiseSubFrames            // 240 samples @ 48 kHz
	steDelayFrames     = 4                                             // 80 ms audio lookahead for squelch-tail elimination
	steFadeSamples     = 16                                            // 2 ms smooth ramp-down on sudden noise mute
)

type delayedAudioFrame struct {
	samples     [AudioFrameSamples]float64
	clean       bool
	voicePeakHz float64
	freqOffHz   float64
}

// FrameResult contains one complete 20 ms demodulated frame plus live signal telemetry.
type FrameResult struct {
	PCM16              [AudioFrameSamples]int16
	Mulaw              [AudioFrameSamples]byte
	Squelch            SquelchState
	CTCSS              CTCSSResult
	AudioRMSDBFS       float64
	PreAGCAudioRMSDBFS float64
	AudioAGCGainDB     float64
	VoicePeakDevHz     float64
	OutPeakDevHz       float64
	FreqOffsetHz       float64
	SpectrumDB         []int
	SpectrumSpanHz     int
	WidebandDBFS       float64
	TailMuted          bool
	ADCClipPercent     float64
	ADCClipped         bool
}

// Pipeline performs NBFM channel decimation, quadrature FM demodulation,
// out-of-band noise ("squaly") estimation, CTCSS Goertzel detection,
// squelch gating, voice HPF/de-emphasis, and 8 kHz PCM16/mu-law framing.
type Pipeline struct {
	iqRateHz      int
	iqFrameLen    int
	cfgDSP        config.DSPConfig
	audioGainBits atomic.Uint64
	resetSquelch  atomic.Bool
	calibBypass   atomic.Bool
	gatedAudio    bool

	iqDecim    *ComplexDecimator
	audioDecim *RealDecimator
	prevIQ     complex64
	discGain   float64

	// Out-of-band noise measurement: steep 6th-order Butterworth HPF (>5.8 kHz) + 11 kHz LPF @ 48 kHz
	noiseHPF HighPass6th
	noiseLPF Biquad

	// Voice path filters (@ 8 kHz): true 6th-order Butterworth CTCSS HPF + optional notch + matched de-emphasis
	voiceHPF   HighPass6th
	ctcssNotch Biquad
	useNotch   bool
	deemph     DeemphasisFilter
	leveler    *AudioLeveler

	// Live host option flag overrides (from AllStarLink chan_voter Payload Type 0)
	hostFlagsActive atomic.Bool
	hostFlatAudio   atomic.Bool
	hostNoPLFilter  atomic.Bool

	// Smooth peak-hold ballistics for VoicePeakDevHz (TX in) and OutPeakDevHz (voter out) meters
	voicePeakHoldHz float64
	outPeakHoldHz   float64
	resetOutPeak    atomic.Bool

	ctcss       *CTCSSDetector
	squelch     *Squelch
	digitalGate *DigitalGate
	pendingSql  atomic.Pointer[config.SquelchConfig]

	// Squelch-Tail Eliminator (STE) audio delay ring
	steRing    [steDelayFrames]delayedAudioFrame
	stePos     int
	wasUnmuted bool

	// Optional digital NCO frequency shift (when RTL-SDR hardware uses offset tuning, e.g. +53 kHz)
	offsetHz  int
	ncoRe     float64
	ncoIm     float64
	ncoStepRe float64
	ncoStepIm float64
	iqShifted []complex64

	// Scratch buffers (zero allocation per 20 ms frame)
	iq48k        []complex64
	disc48k      []float32
	audio8k      []float32
	spectrum     *SpectrumAnalyzer
	specFrameIdx uint64
	lastSpectrum []int
}

func NewPipeline(iqRateHz int, dspCfg config.DSPConfig, sqCfg config.SquelchConfig, gatedAudio bool) (*Pipeline, error) {
	if iqRateHz < IntermediateRateHz || iqRateHz%IntermediateRateHz != 0 {
		return nil, fmt.Errorf("iq sample rate %d must be a multiple of %d", iqRateHz, IntermediateRateHz)
	}
	iqDecimFactor := iqRateHz / IntermediateRateHz
	audioDecimFactor := IntermediateRateHz / AudioRateHz // 6

	// Channel single-sided cutoff tailored to NBFM Carson bandwidth + out-of-band noise headroom
	// (~9.4 kHz for 25 kHz channel so the >5.8 kHz discriminator noise detector has clean passband).
	chanCutoff := dspCfg.ChannelBWHz * 0.75
	if chanCutoff < 4500 {
		chanCutoff = 4500
	}
	if chanCutoff > 16000 {
		chanCutoff = 16000
	}

	// Out-of-band noise HPF corner: 5.8 kHz for standard 25 kHz FM (>34 dB voice rejection @ 3 kHz),
	// scaled proportionally for narrowband 12.5 kHz channels so noise energy stays inside IF BW.
	noiseHPFHz := 5800.0
	if chanCutoff < 7800.0 {
		noiseHPFHz = chanCutoff * 0.72
		if noiseHPFHz < 4000.0 {
			noiseHPFHz = 4000.0
		}
	}
	noiseLPFHz := math.Min(12000.0, chanCutoff*1.25)
	if noiseLPFHz < noiseHPFHz+1500.0 {
		noiseLPFHz = noiseHPFHz + 1500.0
	}

	// Discriminator radians -> normalized [-1, +1] at max_deviation_hz.
	maxDevRad := 2.0 * math.Pi * dspCfg.MaxDeviationHz / float64(IntermediateRateHz)

	hpfCutoff := dspCfg.HighpassHz
	if hpfCutoff <= 0 {
		hpfCutoff = 300.0
	}

	var notch Biquad
	useNotch := sqCfg.CTCSSHz >= 60.0 && sqCfg.CTCSSHz <= 260.0
	if useNotch {
		notch = NewNotchBiquad(sqCfg.CTCSSHz, float64(AudioRateHz), 6.0)
	}

	p := &Pipeline{
		iqRateHz:   iqRateHz,
		iqFrameLen: iqRateHz / (1000 / FrameDurationMs),
		cfgDSP:     dspCfg,
		gatedAudio: gatedAudio,
		iqDecim:    NewComplexDecimator(iqDecimFactor, chanCutoff, float64(iqRateHz)),
		audioDecim: NewRealDecimator(audioDecimFactor, 3400.0, float64(IntermediateRateHz)),
		discGain:   1.0 / maxDevRad,
		noiseHPF:   NewHighPass6th(noiseHPFHz, float64(IntermediateRateHz)),
		noiseLPF:   NewLowPassBiquad(noiseLPFHz, float64(IntermediateRateHz), 0.7071),
		voiceHPF:   NewHighPass6th(hpfCutoff, float64(AudioRateHz)),
		ctcssNotch: notch,
		useNotch:   useNotch,
		deemph:     NewDeemphasisFilter(float64(AudioRateHz), 750e-6),
		leveler: NewAudioLeveler(
			dspCfg.AudioAGC,
			dspCfg.MaxDeviationHz,
			dspCfg.TargetDevHz,
			dspCfg.AGCMaxBoostDB,
			dspCfg.AGCMaxCutDB,
			float64(AudioRateHz),
		),
		ctcss:       NewCTCSSDetector(sqCfg.CTCSSHz, sqCfg.CTCSSToleranceHz, sqCfg.CTCSSMinSNRDB),
		squelch:     NewSquelch(sqCfg),
		digitalGate: NewDigitalGate(sqCfg.DigitalGate, sqCfg.DigitalGateSensitivity, sqCfg.DigitalGateAction, dspCfg.MaxDeviationHz, sqCfg.Mode == "ctcss"),
		iq48k:       make([]complex64, IntermediateFrame),
		disc48k:     make([]float32, IntermediateFrame),
		audio8k:     make([]float32, AudioFrameSamples),
		spectrum:    NewSpectrumAnalyzer(),
	}
	initGain := dspCfg.AudioGain
	if initGain <= 0 {
		initGain = 1.0
	}
	p.audioGainBits.Store(math.Float64bits(initGain))
	return p, nil
}

// SetAudioGain updates the post-conditioning audio output gain live without interrupting DSP.
func (p *Pipeline) SetAudioGain(gain float64) {
	if gain <= 0 {
		gain = 1.0
	}
	p.audioGainBits.Store(math.Float64bits(gain))
	p.resetOutPeak.Store(true)
}

// ResetSquelchNoiseFloor schedules a clean noise-floor re-seed on the next 20 ms DSP frame
// so RF gain changes or calibrations never leave the squelch noise floor skewed.
func (p *Pipeline) ResetSquelchNoiseFloor() {
	p.resetSquelch.Store(true)
}

// SetCalibrationBypass temporarily opens squelch gating and pauses the experimental digital
// interference gate during Idle RF Baseline / Live Signal Test sweeps so misconfigured
// squelch thresholds or gain-step transients never block or chop calibration measurements.
func (p *Pipeline) SetCalibrationBypass(on bool) {
	p.calibBypass.Store(on)
}

// UpdateSquelchConfig hot-applies updated squelch thresholds (e.g. calibrated CarrierOpen/Close
// or QuietingMax) on the next 20 ms DSP frame without restarting the SDR receiver.
func (p *Pipeline) UpdateSquelchConfig(sqCfg config.SquelchConfig) {
	cp := sqCfg
	p.pendingSql.Store(&cp)
}

// SetHostAudioFlags dynamically applies AllStarLink chan_voter Payload Type 0 option flags
// (FlatAudio = bypass de-emphasis, NoPLFilter = bypass sub-audible HPF/notch).
func (p *Pipeline) SetHostAudioFlags(flatAudio, noPLFilter bool) {
	p.hostFlatAudio.Store(flatAudio)
	p.hostNoPLFilter.Store(noPLFilter)
	p.hostFlagsActive.Store(true)
}

// ClearHostAudioFlags reverts voice conditioning back to the local TOML DSP settings.
func (p *Pipeline) ClearHostAudioFlags() {
	p.hostFlagsActive.Store(false)
}

// EffectiveDeemphasis reports whether 750 us FM de-emphasis is currently being applied
// to the 8 kHz voice stream (accounting for both local DSP config and chan_voter host flags).
func (p *Pipeline) EffectiveDeemphasis() bool {
	if p.hostFlagsActive.Load() {
		return !p.hostFlatAudio.Load()
	}
	return p.cfgDSP.Deemphasis
}

// fastAtan2 computes a 5-term minimax polynomial approximation to math.Atan2(y, x)
// with < 1.2e-5 rad peak error (< -95 dB FM distortion) and ~3-4x lower CPU cost on ARM.
func fastAtan2(y, x float64) float64 {
	if x == 0 && y == 0 {
		return 0
	}
	absX := math.Abs(x)
	absY := math.Abs(y)
	if absY <= absX {
		z := y / x
		z2 := z * z
		a := z * (0.9998660 + z2*(-0.3302995+z2*(0.1801410+z2*(-0.0851330+0.0208351*z2))))
		if x < 0 {
			if y >= 0 {
				return a + math.Pi
			}
			return a - math.Pi
		}
		return a
	}
	z := x / y
	z2 := z * z
	a := z * (0.9998660 + z2*(-0.3302995+z2*(0.1801410+z2*(-0.0851330+0.0208351*z2))))
	if y > 0 {
		return math.Pi/2.0 - a
	}
	return -math.Pi/2.0 - a
}

// IQFrameLen returns the exact number of input IQ samples expected per 20 ms ProcessFrame call.
func (p *Pipeline) IQFrameLen() int {
	return p.iqFrameLen
}

// SetTuningOffsetHz configures the digital down-conversion NCO when hardware is offset-tuned
// by -offsetHz (so the desired signal arrives at +offsetHz in baseband).
func (p *Pipeline) SetTuningOffsetHz(offsetHz int) {
	p.offsetHz = offsetHz
	if offsetHz == 0 {
		p.ncoRe, p.ncoIm = 1, 0
		p.ncoStepRe, p.ncoStepIm = 1, 0
		return
	}
	omega := -2.0 * math.Pi * float64(offsetHz) / float64(p.iqRateHz)
	p.ncoRe = 1.0
	p.ncoIm = 0.0
	p.ncoStepRe = math.Cos(omega)
	p.ncoStepIm = math.Sin(omega)
	if len(p.iqShifted) < p.iqFrameLen {
		p.iqShifted = make([]complex64, p.iqFrameLen)
	}
}

// ProcessFrame processes exactly IQFrameLen() samples (20 ms) and returns PCM16, mu-law, and telemetry.
func (p *Pipeline) ProcessFrame(iq []complex64) (FrameResult, error) {
	var res FrameResult
	if len(iq) != p.iqFrameLen {
		return res, fmt.Errorf("expected %d IQ samples per 20ms frame, got %d", p.iqFrameLen, len(iq))
	}

	// 0. Measure wideband IQ power and raw ADC clipping on incoming IQ samples (8-bit rails near +/-1.0).
	clipped := 0
	var wbPowerSum float64
	for _, s := range iq {
		re := real(s)
		im := imag(s)
		wbPowerSum += float64(re*re + im*im)
		if re >= 0.985 || re <= -0.985 || im >= 0.985 || im <= -0.985 {
			clipped++
		}
	}
	res.ADCClipPercent = 100.0 * float64(clipped) / float64(len(iq))
	res.WidebandDBFS = 10.0 * math.Log10(wbPowerSum/float64(len(iq))+1e-12)

	// 1. Optional digital NCO down-conversion (offset tuning removes 0 Hz DC spike & ADC-clip harmonics)
	// followed by channel filter + decimation to 48 kHz complex IQ.
	decimIn := iq
	if p.offsetHz != 0 {
		oscRe, oscIm := p.ncoRe, p.ncoIm
		stepRe, stepIm := p.ncoStepRe, p.ncoStepIm
		dst := p.iqShifted[:len(iq)]
		for i, s := range iq {
			re := real(s)
			im := imag(s)
			c := float32(oscRe)
			si := float32(oscIm)
			dst[i] = complex(re*c-im*si, re*si+im*c)
			nRe := oscRe*stepRe - oscIm*stepIm
			nIm := oscRe*stepIm + oscIm*stepRe
			oscRe, oscIm = nRe, nIm
		}
		// Renormalize once per 20 ms frame to prevent floating-point amplitude drift.
		if inv := 1.0 / math.Hypot(oscRe, oscIm); !math.IsNaN(inv) && !math.IsInf(inv, 0) {
			p.ncoRe = oscRe * inv
			p.ncoIm = oscIm * inv
		}
		decimIn = dst
	}
	n48 := p.iqDecim.Process(decimIn, p.iq48k)

	// 1b. Compute 128-bin baseband IQ spectrum (25 Hz refresh = every 40 ms; ±24 kHz span around RX freq).
	if p.specFrameIdx%2 == 0 && p.spectrum != nil {
		p.lastSpectrum = p.spectrum.Compute(p.iq48k[:n48])
	}
	p.specFrameIdx++
	res.SpectrumDB = p.lastSpectrum
	res.SpectrumSpanHz = IntermediateRateHz

	// 2. Measure channel IQ power (carrier level) & run quadrature FM discriminator + steep noise HPF.
	// Also track 5 ms sub-frame noise peaks for dual-timescale fast-unkey detection.
	var iqPowerSum float64
	var noisePowerSum float64
	var subPow [noiseSubFrames]float64
	var subCnt [noiseSubFrames]int
	prev := p.prevIQ
	for i := 0; i < n48; i++ {
		cur := p.iq48k[i]
		re := float64(real(cur))
		im := float64(imag(cur))
		iqPowerSum += re*re + im*im

		// Quadrature product: cur * conj(prev)
		pRe := float64(real(prev))
		pIm := float64(imag(prev))
		prodRe := re*pRe + im*pIm
		prodIm := im*pRe - re*pIm
		dphi := fastAtan2(prodIm, prodRe) * p.discGain
		prev = cur

		p.disc48k[i] = float32(dphi)

		// Out-of-band discriminator noise (>5.8 kHz 6th-order HPF + LPF) for FM quieting / "squaly".
		nb := p.noiseLPF.Process(p.noiseHPF.Process(dphi))
		nb2 := nb * nb
		noisePowerSum += nb2
		sf := i / noiseSubLen
		if sf >= noiseSubFrames {
			sf = noiseSubFrames - 1
		}
		subPow[sf] += nb2
		subCnt[sf]++
	}
	p.prevIQ = prev

	carrierDBFS := 10.0 * math.Log10(iqPowerSum/float64(n48)+1e-12)
	noisePowerDB := 10.0 * math.Log10(noisePowerSum/float64(n48)+1e-12)
	maxSubNoiseDB := noisePowerDB
	for sf := 0; sf < noiseSubFrames; sf++ {
		if subCnt[sf] > 0 {
			db := 10.0 * math.Log10(subPow[sf]/float64(subCnt[sf])+1e-12)
			if db > maxSubNoiseDB {
				maxSubNoiseDB = db
			}
		}
	}
	res.ADCClipped = res.ADCClipPercent >= 0.5 || carrierDBFS > -1.0

	// 3. Decimate discriminator 48 kHz -> 8 kHz (includes 3.4 kHz voice anti-alias LPF).
	n8 := p.audioDecim.Process(p.disc48k[:n48], p.audio8k)

	// 4. CTCSS Goertzel tone detection on pre-HPF 8 kHz discriminator audio.
	res.CTCSS = p.ctcss.Process(p.audio8k[:n8])

	// 5. Voice audio conditioning: 6th-order Butterworth 300 Hz HPF + CTCSS notch + optional
	// matched pole-zero 750 us de-emphasis + gain. Compute 300-3400 Hz voice RMS here so
	// clean-room BEW can gate RSSI updates against loud modulation splatter.
	applyDeemph := p.cfgDSP.Deemphasis
	bypassPLFilter := false
	if p.hostFlagsActive.Load() {
		applyDeemph = !p.hostFlatAudio.Load()
		bypassPLFilter = p.hostNoPLFilter.Load()
	}

	audioGain := math.Float64frombits(p.audioGainBits.Load())
	if audioGain <= 0 {
		audioGain = 1.0
	}
	var curFrame delayedAudioFrame
	var rawMeanSum float64
	var voicePowSum float64
	var voicePeakNorm float64
	for i := 0; i < n8; i++ {
		rawV := float64(p.audio8k[i])
		rawMeanSum += rawV
		hp := p.voiceHPF.Process(rawV)
		if p.useNotch {
			hp = p.ctcssNotch.Process(hp)
		}
		voicePowSum += hp * hp
		if a := math.Abs(hp); a > voicePeakNorm {
			voicePeakNorm = a
		}
		v := hp
		if bypassPLFilter {
			v = rawV
		}
		if applyDeemph {
			v = p.deemph.Process(v)
		}
		v *= audioGain
		curFrame.samples[i] = v
	}
	voiceBandRMS := math.Sqrt(voicePowSum/float64(n8) + 1e-12)
	curFrame.voicePeakHz = voicePeakNorm * p.cfgDSP.MaxDeviationHz
	curFrame.freqOffHz = (rawMeanSum / float64(n8)) * p.cfgDSP.MaxDeviationHz

	// 6. Update combined carrier + FM quieting ("squaly") + BEW + dual-timescale squelch & RSSI.
	if nextSq := p.pendingSql.Swap(nil); nextSq != nil {
		p.squelch.UpdateThresholds(*nextSq)
	}
	if p.resetSquelch.Swap(false) {
		p.squelch.ResetNoiseFloor()
	}
	res.Squelch = p.squelch.UpdateDetailed(SquelchInput{
		CarrierDBFS:   carrierDBFS,
		NoisePowerDB:  noisePowerDB,
		MaxSubNoiseDB: maxSubNoiseDB,
		HasSubNoise:   true,
		VoiceRMS:      voiceBandRMS,
		CTCSS:         res.CTCSS,
	})
	calibOpen := p.calibBypass.Load()
	if !calibOpen && p.digitalGate != nil && p.digitalGate.Enabled() {
		dg := p.digitalGate.Analyze(p.iq48k[:n48], p.disc48k[:n48], res.Squelch.CarrierPresent, res.Squelch.RawQuietingDB, res.CTCSS)
		res.Squelch.DigitalModeDetected = dg.Detected
		res.Squelch.DigitalModeType = dg.Mode
		res.Squelch.DigitalConfidence = dg.Confidence
		if dg.Gated {
			res.Squelch.DigitalGated = true
			res.Squelch.SquelchOpen = false
			res.Squelch.RawClean = false
			res.Squelch.RSSI = 0
		}
	}
	curFrame.clean = res.Squelch.RawClean || calibOpen

	// 7. Squelch-Tail Eliminator (STE): delay audio by 80 ms (4 frames) so instantaneous
	// unsmoothed unkey noise spikes mute output BEFORE the crash ever reaches the speaker/voter.
	oldest := p.steRing[p.stePos]
	p.steRing[p.stePos] = curFrame
	p.stePos = (p.stePos + 1) % steDelayFrames

	var outSamples [AudioFrameSamples]float64
	speechActive := false
	if !p.gatedAudio {
		outSamples = curFrame.samples
		if res.Squelch.SquelchOpen {
			if curFrame.voicePeakHz > p.voicePeakHoldHz {
				p.voicePeakHoldHz = curFrame.voicePeakHz
			} else {
				p.voicePeakHoldHz = 0.93*p.voicePeakHoldHz + 0.07*curFrame.voicePeakHz
			}
			res.VoicePeakDevHz = p.voicePeakHoldHz
			res.FreqOffsetHz = curFrame.freqOffHz
			speechActive = true
		} else {
			p.voicePeakHoldHz = 0
		}
		p.wasUnmuted = true
	} else {
		allowAudio := calibOpen || (res.Squelch.SquelchOpen && res.Squelch.RawClean && oldest.clean)
		if allowAudio {
			outSamples = oldest.samples
			if oldest.voicePeakHz > p.voicePeakHoldHz {
				p.voicePeakHoldHz = oldest.voicePeakHz
			} else {
				p.voicePeakHoldHz = 0.93*p.voicePeakHoldHz + 0.07*oldest.voicePeakHz
			}
			res.VoicePeakDevHz = p.voicePeakHoldHz
			res.FreqOffsetHz = oldest.freqOffHz
			p.wasUnmuted = true
			speechActive = true
		} else {
			if res.Squelch.SquelchOpen || res.Squelch.FastUnkey {
				res.TailMuted = true
			}
			p.voicePeakHoldHz = 0
			// Smooth 2 ms fade-out from pre-crash clean audio at current AGC level to avoid a click.
			if p.wasUnmuted && oldest.clean {
				prevScale := math.Pow(10.0, p.leveler.GainDB()/20.0)
				for i := 0; i < steFadeSamples && i < n8; i++ {
					fade := 1.0 - float64(i)/float64(steFadeSamples)
					outSamples[i] = oldest.samples[i] * prevScale * fade
				}
			}
			p.wasUnmuted = false
		}
	}

	// Measure pre-AGC speech RMS so Live Signal Calibration can tune audio_gain accurately
	// even when Voice Audio AGC is enabled.
	if speechActive {
		var prePow float64
		for i := 0; i < n8; i++ {
			prePow += outSamples[i] * outSamples[i]
		}
		res.PreAGCAudioRMSDBFS = 10.0 * math.Log10(prePow/float64(n8)+1e-12)
	} else {
		res.PreAGCAudioRMSDBFS = -120.0
	}

	// 8. Speech-gated Voice Audio AGC + Soft-Knee Peak Limiter (optional/experimental).
	p.leveler.ProcessFrame(outSamples[:n8], speechActive)
	res.AudioAGCGainDB = p.leveler.GainDB()

	var audioPowSum float64
	var outMax, outMin float64
	for i := 0; i < n8; i++ {
		v := outSamples[i]
		if v > 1.0 {
			v = 1.0
		} else if v < -1.0 {
			v = -1.0
		}
		if v > outMax {
			outMax = v
		}
		if v < outMin {
			outMin = v
		}
		audioPowSum += v * v
		res.PCM16[i] = int16(math.Round(v * 32767.0))
	}
	if p.resetOutPeak.Swap(false) {
		p.outPeakHoldHz = 0
	}
	if speechActive {
		// Calibrate voter output deviation directly to the AllStarLink chan_voter 0 dBm0
		// full-deviation standard (chan_voter.c ulaw_digital_milliwatt = 22,580/32767 = 0.6891 peak
		// at max_deviation_hz; 3.0 kHz on a 5.0 kHz channel = 0.4135 peak = -7.7 dBFS).
		const voterFullDevNorm = 0.6891
		apeakNorm := (outMax - outMin) * 0.5
		curOutHz := (apeakNorm / voterFullDevNorm) * p.cfgDSP.MaxDeviationHz
		if curOutHz > p.outPeakHoldHz {
			p.outPeakHoldHz = curOutHz
		} else {
			p.outPeakHoldHz = 0.92*p.outPeakHoldHz + 0.08*curOutHz
		}
		res.OutPeakDevHz = p.outPeakHoldHz
	} else {
		p.outPeakHoldHz = 0
	}
	EncodeMulaw(res.PCM16[:], res.Mulaw[:])
	res.AudioRMSDBFS = 10.0 * math.Log10(audioPowSum/float64(n8)+1e-12)

	return res, nil
}
