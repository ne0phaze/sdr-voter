package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"testing"
)

func TestEmbeddedLevelPromptsAndPresets(t *testing.T) {
	prompts := AllLevelPrompts()
	if len(prompts) != 6 {
		t.Fatalf("expected 6 level prompts, got %d", len(prompts))
	}
	if got := LevelPromptPhrase(LevelLittleHigh); got != "Your audio level is hot." {
		t.Fatalf("expected reworded hot phrase, got %q", got)
	}

	presets := []string{PresetProper, PresetPolite, PresetSnarky, PresetSarcastic}
	profiles := []string{ProfileUSFemale, ProfileUKFemale, ProfileUSDeep, ProfileUKDeep, ProfileCommsCrisp}
	for _, preset := range presets {
		for _, prof := range profiles {
			for _, lvl := range LevelOrder {
				ulaw, phrase, err := SynthesizePromptMulaw(context.Background(), PromptSynthesisRequest{
					Preset:       preset,
					LevelKey:     lvl,
					VoiceEngine:  EngineBuiltin,
					VoiceProfile: prof,
					VoiceSpeed:   1.0,
				})
				if err != nil {
					t.Fatalf("SynthesizePromptMulaw(%s, %s, %s): %v", preset, prof, lvl, err)
				}
				if phrase == "" {
					t.Fatalf("empty phrase for %s/%s", preset, lvl)
				}
				if len(ulaw) < SampleRateHz/2 {
					t.Fatalf("prompt %s/%s/%s unexpectedly short: %d bytes", preset, prof, lvl, len(ulaw))
				}
			}
		}
	}

	if _, err := LevelPromptMulaw("nonexistent"); err == nil {
		t.Fatal("expected error for unknown prompt key")
	}

	cat := DiscoverVoiceCatalog()
	if len(cat.Presets) != 5 {
		t.Fatalf("expected 5 presets (4 builtin + custom), got %d", len(cat.Presets))
	}
	if len(cat.Engines) == 0 || !cat.Engines[0].Available || cat.Engines[0].ID != EngineBuiltin {
		t.Fatalf("expected builtin voice engine always available, got %+v", cat.Engines)
	}
}

func TestWAVToMulaw8kResamplingAndNormalization(t *testing.T) {
	const sr = 22050
	const n = sr // 1 second
	var buf bytes.Buffer
	dataSize := uint32(n * 2)
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sr))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sr*2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, dataSize)
	for i := 0; i < n; i++ {
		s := int16(math.Round(0.25 * 32767.0 * math.Sin(2*math.Pi*600.0*float64(i)/float64(sr))))
		_ = binary.Write(&buf, binary.LittleEndian, s)
	}

	ulaw, err := wavBytesToMulaw8k(buf.Bytes())
	if err != nil {
		t.Fatalf("wavBytesToMulaw8k: %v", err)
	}
	if len(ulaw) < 7500 || len(ulaw) > 8500 {
		t.Fatalf("expected ~8000 samples @ 8 kHz for 1s tone, got %d", len(ulaw))
	}
}
