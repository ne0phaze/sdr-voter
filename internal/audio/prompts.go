package audio

import (
	"embed"
	"fmt"
)

//go:embed prompts/*.ulaw
var embeddedPrompts embed.FS

// Audio level grade keys matching the 6 embedded 8 kHz G.711 u-law voice prompts.
const (
	LevelVeryLow    = "very_low"
	LevelLow        = "low"
	LevelPrettyGood = "pretty_good"
	LevelNormal     = "normal"
	LevelLittleHigh = "little_high"
	LevelTooHot     = "too_hot"
)

// PromptInfo describes an embedded voice prompt.
type PromptInfo struct {
	Key    string `json:"key"`
	Phrase string `json:"phrase"`
}

// AllLevelPrompts lists all 6 embedded audio-check voice prompts in ascending loudness order.
func AllLevelPrompts() []PromptInfo {
	return []PromptInfo{
		{Key: LevelVeryLow, Phrase: "Your audio level is very low."},
		{Key: LevelLow, Phrase: "Your audio level is low."},
		{Key: LevelPrettyGood, Phrase: "Your audio level is pretty good."},
		{Key: LevelNormal, Phrase: "Your audio level is normal."},
		{Key: LevelLittleHigh, Phrase: "Your audio level is a little high."},
		{Key: LevelTooHot, Phrase: "Your audio level is way too hot."},
	}
}

// LevelPromptPhrase returns the spoken text for a given audio level grade key.
func LevelPromptPhrase(level string) string {
	for _, p := range AllLevelPrompts() {
		if p.Key == level {
			return p.Phrase
		}
	}
	return "Your audio level is normal."
}

// LevelPromptMulaw returns raw 8 kHz G.711 u-law bytes for one of the 6 embedded audio-check prompts.
func LevelPromptMulaw(level string) ([]byte, error) {
	switch level {
	case LevelVeryLow, LevelLow, LevelPrettyGood, LevelNormal, LevelLittleHigh, LevelTooHot:
		return embeddedPrompts.ReadFile("prompts/" + level + ".ulaw")
	default:
		return nil, fmt.Errorf("unknown audio level prompt %q", level)
	}
}
