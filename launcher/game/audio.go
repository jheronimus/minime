package game

import (
	"encoding/binary"
	"io"
	"sync"
	"time"
)

// idlePoll bounds how long Read parks on an empty ring. The mixer serves every
// player from one goroutine, so an unbounded wait would starve the launcher's
// own sounds while the core is silent.
const idlePoll = 10 * time.Millisecond

// outputRate is the rate the sound server runs at, so the ring's target and
// capacity are stated in frames of this rate.
const outputRate = 48000

const (
	// ringFrames is 170 ms at the output rate: a power of two, so the index is
	// a mask, and long enough to ride out a dropped frame without a gap.
	ringFrames = 8192
	// The storage counts samples, not frames, because the ring holds two
	// interleaved channels; mixing the two units would halve the buffer without
	// saying so.
	ringSamples = ringFrames * 2
	ringMask    = ringSamples - 1
	// targetFrames is 64 ms, the fill the rate control steers toward.
	targetFrames = 3072
)

// ring buffers the core's samples for the sound server.
//
// The core produces its own sample rate and the output has another, so the two
// clocks drift. The ring corrects that drift with Dynamic Rate Control: a ring
// running dry is played slightly fast and a ring that fills slightly slow.
// This is the whole sync mechanism. Nothing sleeps and nothing blocks.
type ring struct {
	mu     sync.Mutex
	data   [ringSamples]int16
	head   int // next sample to read
	tail   int // next sample to write
	size   int // frames held
	closed bool

	rateIn  int
	rateOut int
	ready   chan struct{}

	// Cubic Hermite history for the left and right channel, and the resample
	// phase carried between batches.
	histL [4]float64
	histR [4]float64
	phase float64
}

func newRing() *ring {
	return &ring{rateOut: outputRate, ready: make(chan struct{}, 1)}
}

// setRates records the core's rate. A rate the core reports after the ring
// already played samples simply restarts the interpolation history.
func (r *ring) setRates(rateIn int) {
	if rateIn <= 0 || rateIn == r.rateIn {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rateIn = rateIn
	r.phase = 0
	r.histL = [4]float64{}
	r.histR = [4]float64{}
}

// Write accepts interleaved stereo 16-bit PCM from the core.
func (r *ring) Write(samples []int16) {
	frames := len(samples) / 2
	if frames == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.kick()

	if r.rateIn <= 0 || r.rateIn == r.rateOut {
		for f := range frames {
			r.push(samples[f*2], samples[f*2+1])
		}
		return
	}

	// Steer the resample step by how full the ring is: a ring above the target
	// is consumed faster, one below it slower, by at most 0.75%.
	fill := float64(r.size-targetFrames) / targetFrames
	step := float64(r.rateIn) / float64(r.rateOut) * (1 + 0.0075*min(1, max(-1, fill)))

	for f := range frames {
		l, rr := float64(samples[f*2]), float64(samples[f*2+1])
		r.histL[0], r.histL[1], r.histL[2], r.histL[3] = r.histL[1], r.histL[2], r.histL[3], l
		r.histR[0], r.histR[1], r.histR[2], r.histR[3] = r.histR[1], r.histR[2], r.histR[3], rr
		for r.phase < 1 {
			r.push(
				clampSample(hermite(r.histL[0], r.histL[1], r.histL[2], r.histL[3], r.phase)),
				clampSample(hermite(r.histR[0], r.histR[1], r.histR[2], r.histR[3], r.phase)),
			)
			r.phase += step
		}
		r.phase--
	}
}

// push appends one frame, dropping the oldest when the ring is full so latency
// stays bounded instead of growing without limit.
func (r *ring) push(left, right int16) {
	if r.size == ringFrames {
		r.head = (r.head + 2) & ringMask
		r.size--
	}
	r.data[r.tail&ringMask] = left
	r.data[(r.tail+1)&ringMask] = right
	r.tail = (r.tail + 2) & ringMask
	r.size++
}

// Read is the sound server's side. An empty ring waits once for the core,
// bounded so a silent core cannot hold the mixer thread that also serves the
// launcher's own sounds; a ring still empty after that reports no bytes, which
// is a poll rather than an end.
func (r *ring) Read(dst []byte) (int, error) {
	r.mu.Lock()
	if r.size > 0 {
		defer r.mu.Unlock()
		return r.copyOut(dst), nil
	}
	closed := r.closed
	r.mu.Unlock()

	if closed {
		return 0, io.EOF
	}
	select {
	case <-r.ready:
	case <-time.After(idlePoll):
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.size == 0 {
		if r.closed {
			return 0, io.EOF
		}
		return 0, nil
	}
	return r.copyOut(dst), nil
}

// copyOut drains up to one buffer's worth of frames. The caller holds the lock.
func (r *ring) copyOut(dst []byte) int {
	frames := min(len(dst)/4, r.size)
	for f := range frames {
		binary.LittleEndian.PutUint16(dst[f*4:], uint16(r.data[r.head&ringMask]))
		binary.LittleEndian.PutUint16(dst[f*4+2:], uint16(r.data[(r.head+1)&ringMask]))
		r.head = (r.head + 2) & ringMask
	}
	r.size -= frames
	return frames * 4
}

// Close ends the stream once the ring drains, so a player's reader never
// outlives the session that owns it.
func (r *ring) Close() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.kick()
}

// kick wakes a parked reader without blocking.
func (r *ring) kick() {
	select {
	case r.ready <- struct{}{}:
	default:
	}
}

// hermite interpolates four samples at t in [0,1) without clipping.
func hermite(p0, p1, p2, p3, t float64) float64 {
	c0 := p1
	c1 := 0.5 * (p2 - p0)
	c2 := p0 - 2.5*p1 + 2*p2 - 0.5*p3
	c3 := 0.5*(p3-p0) + 1.5*(p1-p2)
	return ((c3*t+c2)*t+c1)*t + c0
}

func clampSample(v float64) int16 { return int16(min(32767, max(-32768, v))) }
