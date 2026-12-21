package telemetry

import (
	"encoding/json"
	"sync"
	"time"
)

// Snapshot represents a single real-time receiver telemetry observation.
// It is designed to feed the CLI status line today, as well as the upcoming
// real-time Web UI (SSE/WebSocket) and downloadable diagnostic bundle exporter.
type Snapshot struct {
	Timestamp           time.Time `json:"timestamp"`
	Backend             string    `json:"backend"`
	FrequencyHz         int64     `json:"frequency_hz"`
	SampleRateHz        int       `json:"sample_rate_hz"`
	ChannelBWHz         float64   `json:"channel_bw_hz,omitempty"`
	CarrierPresent      bool      `json:"carrier_present"`
	CarrierDBFS         float64   `json:"carrier_dbfs"`
	NoiseFloorDB        float64   `json:"noise_floor_db"`
	NoisePowerDB        float64   `json:"noise_power_db"`
	QuietingDB          float64   `json:"quieting_db"`
	CTCSSDetectedHz     float64   `json:"ctcss_detected_hz"`
	CTCSSSNRDB          float64   `json:"ctcss_snr_db"`
	CTCSSMatched        bool      `json:"ctcss_matched"`
	SquelchOpen         bool      `json:"squelch_open"`
	TailMuted           bool      `json:"tail_muted,omitempty"`
	FastUnkey           bool      `json:"fast_unkey,omitempty"`
	RSSIHeld            bool      `json:"rssi_held,omitempty"`
	RSSI                uint8     `json:"rssi"`
	DigitalModeDetected bool      `json:"digital_mode_detected,omitempty"`
	DigitalModeType     string    `json:"digital_mode_type,omitempty"`
	DigitalConfidence   float64   `json:"digital_confidence,omitempty"`
	DigitalGated        bool      `json:"digital_gated,omitempty"`
	AudioRMSDBFS        float64   `json:"audio_rms_dbfs"`
	PreAGCAudioRMSDBFS  float64   `json:"pre_agc_audio_rms_dbfs,omitempty"`
	AudioAGCGainDB      float64   `json:"audio_agc_gain_db,omitempty"`
	VoicePeakDevHz      float64   `json:"voice_peak_dev_hz,omitempty"`
	OutPeakDevHz        float64   `json:"out_peak_dev_hz,omitempty"`
	FreqOffsetHz        float64   `json:"freq_offset_hz,omitempty"`
	SpectrumDB          []int     `json:"spectrum_db,omitempty"`
	SpectrumSpanHz      int       `json:"spectrum_span_hz,omitempty"`
	WidebandDBFS        float64   `json:"wideband_dbfs"`
	ActiveGainDB        float64   `json:"active_gain_db"`
	GainMode            string    `json:"gain_mode,omitempty"`
	ADCClipPercent      float64   `json:"adc_clip_pct,omitempty"`
	ADCClipped          bool      `json:"adc_clipped,omitempty"`
	FramesProcessed     uint64    `json:"frames_processed"`
	IQReadErrors        uint64    `json:"iq_read_errors"`
}

// Hub maintains the latest telemetry snapshot, a bounded ring buffer of recent
// history for diagnostic exports, and fan-out subscribers for real-time UI/CLI.
type Hub struct {
	mu      sync.RWMutex
	latest  Snapshot
	hasData bool
	history []Snapshot
	cap     int
	head    int
	count   int
	subs    map[chan Snapshot]struct{}
}

func NewHub(historySize int) *Hub {
	if historySize < 1 {
		historySize = 256
	}
	return &Hub{
		history: make([]Snapshot, historySize),
		cap:     historySize,
		subs:    make(map[chan Snapshot]struct{}),
	}
}

func (h *Hub) Publish(s Snapshot) {
	h.mu.Lock()
	h.latest = s
	h.hasData = true
	h.history[h.head] = s
	h.head = (h.head + 1) % h.cap
	if h.count < h.cap {
		h.count++
	}
	for ch := range h.subs {
		select {
		case ch <- s:
		default:
			// Drop for slow consumers rather than stalling DSP.
		}
	}
	h.mu.Unlock()
}

func (h *Hub) Latest() (Snapshot, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.latest, h.hasData
}

// History returns a chronological copy of buffered snapshots for diagnostic export.
func (h *Hub) History() []Snapshot {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]Snapshot, 0, h.count)
	start := (h.head - h.count + h.cap) % h.cap
	for i := 0; i < h.count; i++ {
		out = append(out, h.history[(start+i)%h.cap])
	}
	return out
}

func (h *Hub) Subscribe(buf int) (<-chan Snapshot, func()) {
	if buf < 1 {
		buf = 8
	}
	ch := make(chan Snapshot, buf)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	unsub := func() {
		h.mu.Lock()
		delete(h.subs, ch)
		close(ch)
		h.mu.Unlock()
	}
	return ch, unsub
}

// ExportJSON marshals the telemetry history buffer for diagnostic inspection.
func (h *Hub) ExportJSON() ([]byte, error) {
	return json.MarshalIndent(h.History(), "", "  ")
}
