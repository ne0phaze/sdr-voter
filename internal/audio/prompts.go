package audio

import (
	"embed"
	"fmt"
	"math"
	"strings"
)

//go:embed prompts/*/*/*.ulaw
var embeddedPrompts embed.FS

// Audio level grade keys matching the 6 audio-check tiers.
const (
	LevelVeryLow    = "very_low"
	LevelLow        = "low"
	LevelPrettyGood = "pretty_good"
	LevelNormal     = "normal"
	LevelLittleHigh = "little_high"
	LevelTooHot     = "too_hot"
)

// Tone preset identifiers for spoken audio-check reports.
const (
	PresetProper    = "proper"
	PresetPolite    = "polite"
	PresetSnarky    = "snarky"
	PresetSarcastic = "sarcastic"
	PresetCustom    = "custom"
)

// Built-in zero-dependency voice profile identifiers.
const (
	ProfileUSFemale   = "us_female"
	ProfileUKFemale   = "uk_female"
	ProfileUSDeep     = "us_deep"
	ProfileUKDeep     = "uk_deep"
	ProfileCommsCrisp = "comms_crisp"
)

// LevelOrder lists all 6 audio-check tiers in ascending loudness order.
var LevelOrder = []string{
	LevelVeryLow,
	LevelLow,
	LevelPrettyGood,
	LevelNormal,
	LevelLittleHigh,
	LevelTooHot,
}

// LevelLabels maps each tier key to its human-readable UI label.
var LevelLabels = map[string]string{
	LevelVeryLow:    "Very Low",
	LevelLow:        "Low",
	LevelPrettyGood: "Pretty Good",
	LevelNormal:     "Normal",
	LevelLittleHigh: "Hot",
	LevelTooHot:     "Way Too Hot",
}

// PromptInfo describes an audio-check voice prompt tier.
type PromptInfo struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Phrase string `json:"phrase"`
}

// PresetInfo describes a tone preset and its 6 default phrases.
type PresetInfo struct {
	ID          string            `json:"id"`
	Label       string            `json:"label"`
	Description string            `json:"description"`
	Builtin     bool              `json:"builtin"`
	Phrases     map[string]string `json:"phrases"`
}

var builtinPresets = []PresetInfo{
	{
		ID:          PresetProper,
		Label:       "Proper (Standard)",
		Description: "Concise, professional amateur radio signal reports.",
		Builtin:     true,
		Phrases: map[string]string{
			LevelVeryLow:    "Your audio level is very low.",
			LevelLow:        "Your audio level is low.",
			LevelPrettyGood: "Your audio level is pretty good.",
			LevelNormal:     "Your audio level is normal.",
			LevelLittleHigh: "Your audio level is hot.",
			LevelTooHot:     "Your audio level is way too hot.",
		},
	},
	{
		ID:          PresetPolite,
		Label:       "Polite (Friendly)",
		Description: "Warm, helpful coaching for operators dialing in mic gain.",
		Builtin:     true,
		Phrases: map[string]string{
			LevelVeryLow:    "Hello. Your audio is very quiet. Please speak closer to the mic or raise your mic gain.",
			LevelLow:        "Your audio sounds a bit quiet. A little more mic gain would sound great.",
			LevelPrettyGood: "Your audio sounds pretty good, nice and clear.",
			LevelNormal:     "Your audio level is right on target, sounding great.",
			LevelLittleHigh: "Your audio is running hot. You may want to back off the mic just a bit.",
			LevelTooHot:     "Your audio is way too hot and clipping. Please turn down your mic gain.",
		},
	},
	{
		ID:          PresetSnarky,
		Label:       "Snarky (Playful)",
		Description: "Lighthearted ham radio banter for club repeaters.",
		Builtin:     true,
		Phrases: map[string]string{
			LevelVeryLow:    "Are you whispering from another room? Your audio is way too quiet.",
			LevelLow:        "Speak up. Your audio is pretty quiet over here.",
			LevelPrettyGood: "Not bad at all. Your audio is pretty good.",
			LevelNormal:     "Look at that, textbook normal audio. Do not touch a single knob.",
			LevelLittleHigh: "Whoa, easy on the mic gain. Your audio is running hot.",
			LevelTooHot:     "My ears. Your audio is way too hot. Back away from the microphone.",
		},
	},
	{
		ID:          PresetSarcastic,
		Label:       "Extremely Sarcastic",
		Description: "Dry, over-the-top sarcasm while staying clean for Part 97.",
		Builtin:     true,
		Phrases: map[string]string{
			LevelVeryLow:    "Incredible. A masterclass in mime radio. Nobody can hear you.",
			LevelLow:        "Oh, so close to audible. Maybe try talking into the microphone next time.",
			LevelPrettyGood: "Shockingly decent audio. Even a broken clock gets it right eventually.",
			LevelNormal:     "Spot on normal audio. Enjoy this rare moment of perfection.",
			LevelLittleHigh: "Nice. Your audio is hot enough to toast bread on the repeater.",
			LevelTooHot:     "Congratulations, you just melted the repeater. Turn that mic gain way down.",
		},
	},
}

// AllPresets returns all 4 built-in presets plus the editable custom preset metadata.
func AllPresets() []PresetInfo {
	out := make([]PresetInfo, 0, len(builtinPresets)+1)
	for _, p := range builtinPresets {
		cp := PresetInfo{
			ID:          p.ID,
			Label:       p.Label,
			Description: p.Description,
			Builtin:     p.Builtin,
			Phrases:     make(map[string]string, len(p.Phrases)),
		}
		for k, v := range p.Phrases {
			cp.Phrases[k] = v
		}
		out = append(out, cp)
	}
	customPhrases := make(map[string]string, len(builtinPresets[0].Phrases))
	for k, v := range builtinPresets[0].Phrases {
		customPhrases[k] = v
	}
	out = append(out, PresetInfo{
		ID:          PresetCustom,
		Label:       "Custom (Admin Phrases)",
		Description: "Write your own phrases for each level (synthesized by your selected host TTS voice engine).",
		Builtin:     false,
		Phrases:     customPhrases,
	})
	return out
}

// NormalizePreset returns a valid preset ID, defaulting to "proper".
func NormalizePreset(preset string) string {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case PresetPolite:
		return PresetPolite
	case PresetSnarky:
		return PresetSnarky
	case PresetSarcastic:
		return PresetSarcastic
	case PresetCustom:
		return PresetCustom
	default:
		return PresetProper
	}
}

// IsBuiltinPreset reports whether preset has pre-rendered studio audio embedded in the binary.
func IsBuiltinPreset(preset string) bool {
	switch NormalizePreset(preset) {
	case PresetProper, PresetPolite, PresetSnarky, PresetSarcastic:
		return true
	default:
		return false
	}
}

// IsValidLevel reports whether level is one of the 6 audio check grade keys.
func IsValidLevel(level string) bool {
	switch level {
	case LevelVeryLow, LevelLow, LevelPrettyGood, LevelNormal, LevelLittleHigh, LevelTooHot:
		return true
	default:
		return false
	}
}

// AllLevelPrompts lists all 6 audio-check voice prompts for the default "proper" preset.
func AllLevelPrompts() []PromptInfo {
	return PresetLevelPrompts(PresetProper, nil)
}

// PresetLevelPrompts lists all 6 prompts for a given preset and optional custom overrides.
func PresetLevelPrompts(preset string, custom map[string]string) []PromptInfo {
	out := make([]PromptInfo, 0, len(LevelOrder))
	for _, k := range LevelOrder {
		out = append(out, PromptInfo{
			Key:    k,
			Label:  LevelLabels[k],
			Phrase: PresetLevelPhrase(preset, k, custom),
		})
	}
	return out
}

// PresetLevelPhrase returns the spoken text for a given preset and audio level key.
func PresetLevelPhrase(preset, level string, custom map[string]string) string {
	norm := NormalizePreset(preset)
	if norm == PresetCustom && custom != nil {
		if txt := strings.TrimSpace(custom[level]); txt != "" {
			return txt
		}
	}
	for _, p := range builtinPresets {
		if p.ID == norm {
			if txt, ok := p.Phrases[level]; ok {
				return txt
			}
		}
	}
	// Fallback to proper preset
	if txt, ok := builtinPresets[0].Phrases[level]; ok {
		return txt
	}
	return "Your audio level is normal."
}

// LevelPromptPhrase returns the spoken text for a given audio level grade key in the default preset.
func LevelPromptPhrase(level string) string {
	return PresetLevelPhrase(PresetProper, level, nil)
}

// LevelPromptMulaw returns raw 8 kHz G.711 u-law bytes for the default ("proper" / "us_female") prompt.
func LevelPromptMulaw(level string) ([]byte, error) {
	return BuiltinPromptMulaw(PresetProper, level, ProfileUSFemale, 1.0)
}

// BuiltinVoiceProfiles returns the 5 zero-dependency embedded voice profiles.
func BuiltinVoiceProfiles() []VoiceProfileInfo {
	return []VoiceProfileInfo{
		{ID: ProfileUSFemale, Label: "US English — Studio Clear (Built-in)", Engine: EngineBuiltin, Lang: "en-US", Builtin: true},
		{ID: ProfileUKFemale, Label: "British English — Studio Clear (Built-in)", Engine: EngineBuiltin, Lang: "en-GB", Builtin: true},
		{ID: ProfileUSDeep, Label: "US English — Deep Announcer (Built-in)", Engine: EngineBuiltin, Lang: "en-US", Builtin: true},
		{ID: ProfileUKDeep, Label: "British English — Deep Announcer (Built-in)", Engine: EngineBuiltin, Lang: "en-GB", Builtin: true},
		{ID: ProfileCommsCrisp, Label: "US English — Fast Repeater (Built-in)", Engine: EngineBuiltin, Lang: "en-US", Builtin: true},
	}
}

// IsBuiltinProfile reports whether profile is one of the built-in embedded studio profiles.
func IsBuiltinProfile(profile string) bool {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "", ProfileUSFemale, ProfileUKFemale, ProfileUSDeep, ProfileUKDeep, ProfileCommsCrisp:
		return true
	default:
		return false
	}
}

// BuiltinPromptMulaw returns 8 kHz G.711 u-law bytes from the embedded studio prompt library,
// applying any built-in voice profile transform and speed scaling.
func BuiltinPromptMulaw(preset, level, profile string, speed float64) ([]byte, error) {
	if !IsValidLevel(level) {
		return nil, fmt.Errorf("unknown audio level prompt %q", level)
	}
	normPreset := NormalizePreset(preset)
	if !IsBuiltinPreset(normPreset) {
		normPreset = PresetProper
	}

	baseVoice := ProfileUSFemale
	profileScale := 1.0
	presence := false
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case ProfileUKFemale:
		baseVoice = ProfileUKFemale
	case ProfileUSDeep:
		baseVoice = ProfileUSFemale
		profileScale = 0.88
	case ProfileUKDeep:
		baseVoice = ProfileUKFemale
		profileScale = 0.88
	case ProfileCommsCrisp:
		baseVoice = ProfileUSFemale
		profileScale = 1.12
		presence = true
	default:
		baseVoice = ProfileUSFemale
	}

	raw, err := embeddedPrompts.ReadFile("prompts/" + baseVoice + "/" + normPreset + "/" + level + ".ulaw")
	if err != nil {
		return nil, fmt.Errorf("read embedded prompt %s/%s/%s: %w", baseVoice, normPreset, level, err)
	}

	if speed <= 0 {
		speed = 1.0
	}
	if speed < 0.7 {
		speed = 0.7
	} else if speed > 1.4 {
		speed = 1.4
	}
	totalScale := profileScale * speed
	if math.Abs(totalScale-1.0) < 0.01 && !presence {
		out := make([]byte, len(raw))
		copy(out, raw)
		return out, nil
	}
	return transformMulaw(raw, totalScale, presence), nil
}

// transformMulaw applies pure-Go resampling (cadence/pitch profile + speed) and optional
// communications presence emphasis to an 8 kHz G.711 u-law buffer.
func transformMulaw(ulaw []byte, rateScale float64, presence bool) []byte {
	if len(ulaw) == 0 {
		return nil
	}
	in := make([]float64, len(ulaw))
	for i, b := range ulaw {
		in[i] = float64(mulawToLinear(b))
	}

	outLen := int(math.Round(float64(len(in)) / rateScale))
	if outLen < 160 {
		outLen = 160
	}
	pcm := make([]float64, outLen)
	for i := 0; i < outLen; i++ {
		srcPos := float64(i) * rateScale
		idx := int(srcPos)
		frac := srcPos - float64(idx)
		if idx >= len(in)-1 {
			pcm[i] = in[len(in)-1]
		} else {
			pcm[i] = in[idx]*(1.0-frac) + in[idx+1]*frac
		}
	}

	if presence {
		// Gentle +3 dB high-shelf comms presence emphasis (1st-order pre-emphasis blend)
		var prev float64
		for i, v := range pcm {
			hp := v - 0.55*prev
			prev = v
			pcm[i] = 0.65*v + 0.35*hp
		}
	}

	return floatPCMToNormalizedMulaw(pcm)
}

func mulawToLinear(u byte) int16 {
	u = ^u
	sign := u & 0x80
	exp := (u >> 4) & 0x07
	mant := u & 0x0F
	t := ((int(mant) << 3) + 0x84) << exp
	t -= 0x84
	if sign != 0 {
		return int16(-t)
	}
	return int16(t)
}

func linearToMulaw(sample int16) byte {
	const (
		bias = 0x84
		clip = 32635
	)
	s := int(sample)
	var sign byte
	if s < 0 {
		sign = 0x80
		s = -s
	}
	if s > clip {
		s = clip
	}
	s += bias
	exp := 7
	for mask := 0x4000; exp > 0 && (s&mask) == 0; exp-- {
		mask >>= 1
	}
	mant := (s >> (exp + 3)) & 0x0F
	return ^(sign | byte(exp<<4) | byte(mant))
}

func floatPCMToNormalizedMulaw(pcm []float64) []byte {
	if len(pcm) == 0 {
		return nil
	}
	var peak float64
	for _, v := range pcm {
		if a := math.Abs(v); a > peak {
			peak = a
		}
	}
	thresh := math.Max(120.0, peak*0.015)
	var sumSq float64
	var active int
	for _, v := range pcm {
		if math.Abs(v) > thresh {
			sumSq += v * v
			active++
		}
	}
	gain := 1.0
	if active > 0 {
		rms := math.Sqrt(sumSq / float64(active))
		targetRMS := 32767.0 * math.Pow(10.0, -18.5/20.0)
		if rms > 1.0 {
			gain = targetRMS / rms
		}
	}
	if peak*gain > 26000.0 {
		gain = 26000.0 / peak
	}

	out := make([]byte, len(pcm))
	for i, v := range pcm {
		s := math.Round(v * gain)
		if s > 32767 {
			s = 32767
		} else if s < -32768 {
			s = -32768
		}
		out[i] = linearToMulaw(int16(s))
	}
	return out
}
