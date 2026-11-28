package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ne0phaze/sdr-voter/internal/dsp"
)

// FrequencyPreset defines a selectable RX channel preset for the Web GUI dropdown.
type FrequencyPreset struct {
	ID          string  `json:"id"`
	Label       string  `json:"label"`
	FrequencyHz int64   `json:"frequency_hz"`
	CTCSSHz     float64 `json:"ctcss_hz"`
	SquelchMode string  `json:"squelch_mode"`
	Notes       string  `json:"notes"`
	Custom      bool    `json:"custom,omitempty"`
}

// DefaultPresets returns generic amateur radio bench & reference frequencies.
// Operators can save any repeater from the offline directory as a persistent custom preset.
func DefaultPresets() []FrequencyPreset {
	return []FrequencyPreset{
		{
			ID:          "2m_simplex_call",
			Label:       "2m National Simplex Calling (146.520 MHz, Noise Squelch)",
			FrequencyHz: 146520000,
			CTCSSHz:     0,
			SquelchMode: "noise",
			Notes:       "Standard 2m FM simplex calling frequency for bench testing.",
		},
		{
			ID:          "70cm_simplex_call",
			Label:       "70cm National Simplex Calling (446.000 MHz, Noise Squelch)",
			FrequencyHz: 446000000,
			CTCSSHz:     0,
			SquelchMode: "noise",
			Notes:       "Standard 70cm FM simplex calling frequency for bench testing.",
		},
		{
			ID:          "noaa_wx",
			Label:       "NOAA Weather Radio Ch 4 (162.550 MHz, Noise Squelch)",
			FrequencyHz: 162550000,
			CTCSSHz:     0,
			SquelchMode: "noise",
			Notes:       "Continuous NBFM broadcast useful for antenna, gain, and PPM verification.",
		},
		{
			ID:          "custom",
			Label:       "Custom Frequency...",
			FrequencyHz: 0,
			CTCSSHz:     0,
			SquelchMode: "",
			Notes:       "Search the Repeater Directory above or enter any frequency and PL tone.",
		},
	}
}

// PresetStore manages persistent user-saved repeater presets (presets.json).
type PresetStore struct {
	mu      sync.RWMutex
	path    string
	presets []FrequencyPreset
}

func NewPresetStore(dataDir string) *PresetStore {
	ps := &PresetStore{}
	if dataDir != "" {
		ps.path = filepath.Join(dataDir, "presets.json")
		_ = ps.load()
	}
	return ps
}

func (ps *PresetStore) load() error {
	if ps.path == "" {
		return nil
	}
	raw, err := os.ReadFile(ps.path)
	if err != nil {
		return err
	}
	var list []FrequencyPreset
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	for i := range list {
		list[i].Custom = true
	}
	ps.presets = list
	return nil
}

func (ps *PresetStore) saveLocked() error {
	if ps.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(ps.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(ps.presets, "", "  ")
	if err != nil {
		return err
	}
	tmp := ps.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, ps.path); err != nil {
		_ = os.Remove(tmp)
		return os.WriteFile(ps.path, data, 0o600)
	}
	return nil
}

func (ps *PresetStore) List() []FrequencyPreset {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	out := make([]FrequencyPreset, len(ps.presets))
	copy(out, ps.presets)
	return out
}

func (ps *PresetStore) Add(p FrequencyPreset) (FrequencyPreset, error) {
	p.Label = strings.TrimSpace(p.Label)
	if p.Label == "" || p.FrequencyHz <= 0 {
		return FrequencyPreset{}, errors.New("preset label and positive frequency_hz are required")
	}
	if p.SquelchMode == "" {
		if p.CTCSSHz > 0 {
			p.SquelchMode = "ctcss"
		} else {
			p.SquelchMode = "noise"
		}
	}
	if p.ID == "" {
		p.ID = fmt.Sprintf("user_%d_%d", p.FrequencyHz, int(p.CTCSSHz*10))
	}
	p.Custom = true

	ps.mu.Lock()
	defer ps.mu.Unlock()
	replaced := false
	for i := range ps.presets {
		if ps.presets[i].ID == p.ID {
			ps.presets[i] = p
			replaced = true
			break
		}
	}
	if !replaced {
		ps.presets = append(ps.presets, p)
	}
	if err := ps.saveLocked(); err != nil {
		return FrequencyPreset{}, err
	}
	return p, nil
}

func (ps *PresetStore) Delete(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("preset id required")
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	filtered := ps.presets[:0]
	for _, p := range ps.presets {
		if p.ID != id {
			filtered = append(filtered, p)
		}
	}
	ps.presets = filtered
	return ps.saveLocked()
}

type PresetsResponse struct {
	Presets    []FrequencyPreset `json:"presets"`
	CTCSSTones []float64         `json:"ctcss_tones"`
}

func BuildPresetsResponse(custom []FrequencyPreset) PresetsResponse {
	all := make([]FrequencyPreset, 0, len(custom)+4)
	all = append(all, custom...)
	all = append(all, DefaultPresets()...)
	return PresetsResponse{
		Presets:    all,
		CTCSSTones: dsp.StandardCTCSSTones,
	}
}
