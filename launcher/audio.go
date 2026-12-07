package main

import (
	"encoding/binary"
	"io"
	"sync"

	"github.com/ebitengine/oto/v3"
)

// AudioService manages the shared hardware audio context (48 kHz 16-bit stereo).
type AudioService struct {
	mu  sync.RWMutex
	ctx *oto.Context
}

// NewAudioService initializes the audio output device.
func NewAudioService() (*AudioService, error) {
	ctx, err := openAudioContext()
	if err != nil {
		return nil, err
	}
	return &AudioService{ctx: ctx}, nil
}

// openAudioContext creates one oto context on ALSA's current default PCM.
func openAudioContext() (*oto.Context, error) {
	ctx, ready, err := oto.NewContext(&oto.NewContextOptions{
		SampleRate:   outputSampleRate,
		ChannelCount: 2,
		Format:       oto.FormatSignedInt16LE,
	})
	if err != nil {
		return nil, err
	}
	<-ready
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ctx, nil
}

// Reopen re-creates the output context after the ALSA default PCM changed
// (Bluetooth or HDMI route). Existing players keep their source but must be
// rebuilt by the owner; the old context is suspended so it stops consuming
// samples and keeps only its idle ALSA handle.
func (s *AudioService) Reopen() error {
	if s == nil {
		return nil
	}
	ctx, err := openAudioContext()
	if err != nil {
		return err
	}
	s.mu.Lock()
	old := s.ctx
	s.ctx = ctx
	s.mu.Unlock()
	if old != nil {
		_ = old.Suspend()
	}
	return nil
}

// NewPlayer creates an audio player configured with a 60ms jitter buffer.
func (s *AudioService) NewPlayer(r io.Reader) *oto.Player {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	ctx := s.ctx
	s.mu.RUnlock()
	if ctx == nil {
		return nil
	}
	p := ctx.NewPlayer(r)
	p.SetBufferSize(outputSampleRate * 4 * 60 / 1000)
	return p
}

const (
	outputSampleRate = 48000
	// 170ms capacity buffer at 48kHz stereo 16-bit. A power of two so the ring
	// index is a mask, and large enough to ride out a rewind capture or a
	// dropped frame without an audible gap.
	audioBufferCapacity = 32768
	audioRingMask       = audioBufferCapacity - 1
	// Target watermark is 64ms of latency at 48kHz stereo.
	targetWatermark = 12288
)

// AudioBuffer provides a thread-safe ring buffer feeding the audio output
// with 4-point Cubic Hermite resampling and Dynamic Rate Control (DRC).
type AudioBuffer struct {
	mutex sync.Mutex
	data  []byte
	head  int
	tail  int
	size  int

	rateIn  int
	rateOut int

	// Cubic Hermite history (4 samples for Left and Right channels).
	histL [4]float64
	histR [4]float64
	phase float64
}

// NewAudioBuffer initializes an audio ring buffer configured for outputSampleRate.
func NewAudioBuffer() *AudioBuffer {
	return &AudioBuffer{
		data:    make([]byte, audioBufferCapacity),
		rateOut: outputSampleRate,
	}
}

// SetRates configures input (core) and output sample rates.
func (ab *AudioBuffer) SetRates(rateIn, rateOut int) {
	ab.mutex.Lock()
	defer ab.mutex.Unlock()

	ab.rateIn = rateIn
	ab.rateOut = rateOut
	ab.phase = 0
	ab.histL = [4]float64{}
	ab.histR = [4]float64{}
}

// Reset discards all buffered samples and resets interpolation history, so
// audio held during fast-forward or rewind never plays stale sound.
func (ab *AudioBuffer) Reset() {
	ab.mutex.Lock()
	defer ab.mutex.Unlock()

	ab.head, ab.tail, ab.size = 0, 0, 0
	ab.phase = 0
	ab.histL = [4]float64{}
	ab.histR = [4]float64{}
}

// WriteSamples receives interleaved stereo 16-bit PCM from the emulation core,
// resamples to outputSampleRate with Dynamic Rate Control, and pushes to the ring buffer.
func (ab *AudioBuffer) WriteSamples(samples []int16) {
	frames := len(samples) / 2
	if frames == 0 {
		return
	}

	ab.mutex.Lock()
	defer ab.mutex.Unlock()

	// Direct pass-through if rates match or rates are unconfigured
	if ab.rateIn <= 0 || ab.rateOut <= 0 || ab.rateIn == ab.rateOut {
		for f := range frames {
			ab.pushFrame(samples[f*2], samples[f*2+1])
		}
		return
	}

	// Dynamic Rate Control (DRC):
	// Modulate input consumption step by ±0.75% based on buffer fullness relative to target watermark.
	// If buffer is filling up (>50%), consume input slightly faster (advance phase faster).
	// If buffer is draining (<50%), consume input slightly slower.
	fillDiff := float64(ab.size-targetWatermark) / float64(targetWatermark)
	drcFactor := 1.0 + 0.0075*min(1, max(-1, fillDiff))
	step := (float64(ab.rateIn) / float64(ab.rateOut)) * drcFactor

	for f := range frames {
		newL := float64(samples[f*2])
		newR := float64(samples[f*2+1])

		// Shift 4-point history window: p0, p1, p2, p3
		ab.histL[0], ab.histL[1], ab.histL[2], ab.histL[3] = ab.histL[1], ab.histL[2], ab.histL[3], newL
		ab.histR[0], ab.histR[1], ab.histR[2], ab.histR[3] = ab.histR[1], ab.histR[2], ab.histR[3], newR

		// Interpolate and produce output samples while phase < 1.0
		for ab.phase < 1.0 {
			outL := hermiteInterpolation(ab.histL[0], ab.histL[1], ab.histL[2], ab.histL[3], ab.phase)
			outR := hermiteInterpolation(ab.histR[0], ab.histR[1], ab.histR[2], ab.histR[3], ab.phase)

			ab.pushFrame(clampInt16(outL), clampInt16(outR))
			ab.phase += step
		}

		ab.phase -= 1.0
	}
}

// pushFrame appends a single 16-bit stereo frame (4 bytes) to the circular
// buffer with one 32-bit store. If the buffer is full, it drops the oldest
// frame to preserve bounded audio latency.
func (ab *AudioBuffer) pushFrame(left, right int16) {
	if ab.size+4 > audioBufferCapacity {
		ab.head = (ab.head + 4) & audioRingMask
		ab.size -= 4
	}

	frame := uint32(uint16(left)) | uint32(uint16(right))<<16
	idx := ab.tail & audioRingMask
	binary.LittleEndian.PutUint32(ab.data[idx:idx+4], frame)

	ab.tail = (ab.tail + 4) & audioRingMask
	ab.size += 4
}

// Read implements io.Reader, supplying PCM bytes to the audio device player.
func (ab *AudioBuffer) Read(dest []byte) (int, error) {
	ab.mutex.Lock()
	defer ab.mutex.Unlock()

	if ab.size == 0 {
		return 0, nil
	}

	toRead := min(len(dest), ab.size)
	first := min(toRead, len(ab.data)-ab.head)
	copy(dest[:first], ab.data[ab.head:ab.head+first])
	if first < toRead {
		copy(dest[first:toRead], ab.data[:toRead-first])
	}
	ab.head = (ab.head + toRead) & audioRingMask
	ab.size -= toRead

	return toRead, nil
}

// hermiteInterpolation computes 4-point cubic Hermite interpolation.
// t is the fractional phase in [0, 1).
func hermiteInterpolation(p0, p1, p2, p3, t float64) float64 {
	c0 := p1
	c1 := 0.5 * (p2 - p0)
	c2 := p0 - 2.5*p1 + 2.0*p2 - 0.5*p3
	c3 := 0.5*(p3-p0) + 1.5*(p1-p2)
	return ((c3*t+c2)*t+c1)*t + c0
}

func clampInt16(v float64) int16 {
	return int16(min(32767, max(-32768, v)))
}
