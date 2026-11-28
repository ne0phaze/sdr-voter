package audio

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

const SampleRateHz = 8000

// Sink consumes demodulated 8 kHz signed 16-bit mono PCM audio frames (typically 160 samples = 20 ms).
type Sink interface {
	WriteFrame(pcm []int16) error
	Close() error
}

// NullSink discards audio frames.
type NullSink struct{}

func (NullSink) WriteFrame([]int16) error { return nil }
func (NullSink) Close() error             { return nil }

// RawSink writes little-endian signed 16-bit PCM frames to a file or stdout.
type RawSink struct {
	w       io.WriteCloser
	owned   bool
	scratch []byte
}

func NewRawSink(path string) (*RawSink, error) {
	if path == "-" {
		return &RawSink{w: os.Stdout, owned: false}, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("create raw audio sink %q: %w", path, err)
	}
	return &RawSink{w: f, owned: true}, nil
}

func (s *RawSink) WriteFrame(pcm []int16) error {
	need := len(pcm) * 2
	if len(s.scratch) < need {
		s.scratch = make([]byte, need)
	}
	for i, sample := range pcm {
		binary.LittleEndian.PutUint16(s.scratch[i*2:], uint16(sample))
	}
	_, err := s.w.Write(s.scratch[:need])
	return err
}

func (s *RawSink) Close() error {
	if s.owned && s.w != nil {
		return s.w.Close()
	}
	return nil
}

// WAVSink writes standard 8 kHz 16-bit mono RIFF WAV audio and patches header sizes on Close().
type WAVSink struct {
	f         *os.File
	dataBytes uint32
	scratch   []byte
}

func NewWAVSink(path string) (*WAVSink, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("create wav sink %q: %w", path, err)
	}
	s := &WAVSink{f: f}
	if err := s.writeHeader(0); err != nil {
		f.Close()
		return nil, err
	}
	return s, nil
}

func (s *WAVSink) writeHeader(dataBytes uint32) error {
	var hdr [44]byte
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], 36+dataBytes)
	copy(hdr[8:12], "WAVE")
	copy(hdr[12:16], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:20], 16)           // PCM fmt chunk size
	binary.LittleEndian.PutUint16(hdr[20:22], 1)            // PCM format
	binary.LittleEndian.PutUint16(hdr[22:24], 1)            // Mono
	binary.LittleEndian.PutUint32(hdr[24:28], SampleRateHz) // 8000 Hz
	binary.LittleEndian.PutUint32(hdr[28:32], SampleRateHz*2)
	binary.LittleEndian.PutUint16(hdr[32:34], 2) // Block align
	binary.LittleEndian.PutUint16(hdr[34:36], 16)
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], dataBytes)
	if _, err := s.f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err := s.f.Write(hdr[:])
	return err
}

func (s *WAVSink) WriteFrame(pcm []int16) error {
	need := len(pcm) * 2
	if len(s.scratch) < need {
		s.scratch = make([]byte, need)
	}
	for i, sample := range pcm {
		binary.LittleEndian.PutUint16(s.scratch[i*2:], uint16(sample))
	}
	n, err := s.f.Write(s.scratch[:need])
	s.dataBytes += uint32(n)
	return err
}

func (s *WAVSink) Close() error {
	if s.f == nil {
		return nil
	}
	errHeader := s.writeHeader(s.dataBytes)
	errClose := s.f.Close()
	s.f = nil
	if errHeader != nil {
		return errHeader
	}
	return errClose
}

// NewSink builds an audio sink from config strings.
func NewSink(kind, outputPath string) (Sink, error) {
	switch kind {
	case "", "null":
		return NullSink{}, nil
	case "raw":
		return NewRawSink(outputPath)
	case "wav":
		return NewWAVSink(outputPath)
	default:
		return nil, fmt.Errorf("unsupported audio sink %q", kind)
	}
}
