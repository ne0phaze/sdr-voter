package audio

import "testing"

func TestEmbeddedLevelPrompts(t *testing.T) {
	prompts := AllLevelPrompts()
	if len(prompts) != 6 {
		t.Fatalf("expected 6 level prompts, got %d", len(prompts))
	}
	for _, p := range prompts {
		raw, err := LevelPromptMulaw(p.Key)
		if err != nil {
			t.Fatalf("LevelPromptMulaw(%q): %v", p.Key, err)
		}
		if len(raw) < SampleRateHz { // at least 1.0 second of spoken audio
			t.Fatalf("prompt %q unexpectedly short: %d bytes", p.Key, len(raw))
		}
	}
	if _, err := LevelPromptMulaw("nonexistent"); err == nil {
		t.Fatal("expected error for unknown prompt key")
	}
}
