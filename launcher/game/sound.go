package game

import (
	"encoding/binary"
	"io"
	"sync"
	"time"

	"github.com/ebitengine/oto/v3"
	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/util"
)

const (
	// 170ms capacity buffer at 48kHz stereo 16-bit. A power of two so the ring
	// index is a mask, and large enough to ride out a rewind capture or a
	// dropped frame without an audible gap.
	audioBufferCapacity = 32768
	audioRingMask       = audioBufferCapacity - 1
	// Target watermark is 64ms of latency at 48kHz stereo.
	targetWatermark = 12288
)

// Sound is one session's audio path: the sample ring the core writes into, the
// resampler that keeps it in step with the output device, and the player that
// drains it. The core goroutine produces samples, the oto mixer goroutine
// consumes them; the mutex guards the ring, and the session's pause/hold
// operations go through the player here rather than in the caller.
type Sound struct {
	mu sync.Mutex
	// ready is a capacity-1 wakeup for Read, signaled on every mutation. It
	// coalesces bursts: one pending token is enough because Read re-checks
	// the ring under the mutex.
	ready chan struct{}
	data  []byte
	head  int
	tail  int
	size  int
	// closed ends Read with io.EOF once the ring drains; it is set by Close
	// so a parked reader never outlives the session that owns the buffer.
	closed bool

	rateIn  int
	rateOut int

	// Cubic Hermite history (4 samples for Left and Right channels).
	histL [4]float64
	histR [4]float64
	phase float64

	player *oto.Player // nil when the device could not be opened
}

// NewSound builds an audio path configured for platform.OutputSampleRate.
func NewSound() *Sound {
	return &Sound{
		ready:   make(chan struct{}, 1),
		data:    make([]byte, audioBufferCapacity),
		rateOut: platform.OutputSampleRate,
	}
}

// Open starts draining the ring through the device. A nil audio service, or a
// device that will not open, leaves the session silent rather than failing.
func (s *Sound) Open(audio *platform.Audio) {
	if audio == nil {
		return
	}
	s.player = audio.NewPlayer(s)
	if s.player != nil {
		s.player.Play()
	}
}

// SetRates configures input (core) and output sample rates.
func (s *Sound) SetRates(rateIn, rateOut int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.rateIn = rateIn
	s.rateOut = rateOut
	s.phase = 0
	s.histL = [4]float64{}
	s.histR = [4]float64{}
}

// audioReadIdlePoll bounds how long Read parks on an empty ring. The oto
// mixer serves every player from one goroutine, so an unbounded wait would
// starve the other players (menu sound effects) for as long as the game
// core is silent; the timeout keeps the stall at a few milliseconds while
// still replacing the old once-a-millisecond empty-read polling.
const audioReadIdlePoll = 10 * time.Millisecond

// signal wakes a parked Read. It never blocks: a pending token already
// guarantees the next Read re-checks the ring.
func (s *Sound) signal() {
	util.Kick(s.ready)
}

// Reset discards all buffered samples and resets interpolation history, so
// audio held during fast-forward or rewind never plays stale sound.
func (s *Sound) Reset() {
	s.mu.Lock()
	defer func() {
		s.mu.Unlock()
		s.signal()
	}()

	s.head, s.tail, s.size = 0, 0, 0
	s.phase = 0
	s.histL = [4]float64{}
	s.histR = [4]float64{}
}

// Pause halts playback without touching pacing; used around suspend and the
// menu.
func (s *Sound) Pause() {
	if s.player != nil {
		s.player.Pause()
	}
}

// Resume restarts playback after Pause.
func (s *Sound) Resume() {
	if s.player != nil {
		s.player.Play()
	}
}

// Hold pauses playback and drops buffered samples, so a held fast-forward or
// rewind never plays stale sound.
func (s *Sound) Hold() {
	s.Pause()
	s.Reset()
}

// Release drops buffered samples and resumes normal-speed playback.
func (s *Sound) Release() {
	s.Pause()
	s.Reset()
	s.Resume()
}

// Close ends the buffer: Read drains what remains, then returns io.EOF. It
// unblocks a reader parked on an empty ring so session shutdown never waits
// on a producer that has stopped.
func (s *Sound) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.signal()

	if s.player != nil {
		// PauseAndStopReading waits for an in-flight Read to finish, and that
		// Read takes s.mu to re-check the closed flag. Holding the lock across
		// this call deadlocks the two: the reader waits for the mutex this
		// goroutine owns, and this goroutine waits for the reader. The flag is
		// set and signalled above so the parked Read wakes and returns io.EOF
		// once the ring drains.
		s.player.PauseAndStopReading()
	}
}

// WriteSamples receives interleaved stereo 16-bit PCM from the emulation core,
// resamples to platform.OutputSampleRate with Dynamic Rate Control, and pushes
// to the ring buffer.
func (s *Sound) WriteSamples(samples []int16) {
	frames := len(samples) / 2
	if frames == 0 {
		return
	}

	s.mu.Lock()
	defer func() {
		s.mu.Unlock()
		s.signal()
	}()

	// Direct pass-through if rates match or rates are unconfigured
	if s.rateIn <= 0 || s.rateOut <= 0 || s.rateIn == s.rateOut {
		for f := range frames {
			s.pushFrame(samples[f*2], samples[f*2+1])
		}
		return
	}

	// Dynamic Rate Control (DRC):
	// Modulate input consumption step by ±0.75% based on buffer fullness relative to target watermark.
	// If buffer is filling up (>50%), consume input slightly faster (advance phase faster).
	// If buffer is draining (<50%), consume input slightly slower.
	fillDiff := float64(s.size-targetWatermark) / float64(targetWatermark)
	drcFactor := 1.0 + 0.0075*min(1, max(-1, fillDiff))
	step := (float64(s.rateIn) / float64(s.rateOut)) * drcFactor

	for f := range frames {
		newL := float64(samples[f*2])
		newR := float64(samples[f*2+1])

		// Shift 4-point history window: p0, p1, p2, p3
		s.histL[0], s.histL[1], s.histL[2], s.histL[3] = s.histL[1], s.histL[2], s.histL[3], newL
		s.histR[0], s.histR[1], s.histR[2], s.histR[3] = s.histR[1], s.histR[2], s.histR[3], newR

		// Interpolate and produce output samples while phase < 1.0
		for s.phase < 1.0 {
			outL := hermiteInterpolation(s.histL[0], s.histL[1], s.histL[2], s.histL[3], s.phase)
			outR := hermiteInterpolation(s.histR[0], s.histR[1], s.histR[2], s.histR[3], s.phase)

			s.pushFrame(clampInt16(outL), clampInt16(outR))
			s.phase += step
		}

		s.phase -= 1.0
	}
}

// pushFrame appends a single 16-bit stereo frame (4 bytes) to the circular
// buffer with one 32-bit store. If the buffer is full, it drops the oldest
// frame to preserve bounded audio latency.
func (s *Sound) pushFrame(left, right int16) {
	if s.size+4 > audioBufferCapacity {
		s.head = (s.head + 4) & audioRingMask
		s.size -= 4
	}

	frame := uint32(uint16(left)) | uint32(uint16(right))<<16
	idx := s.tail & audioRingMask
	binary.LittleEndian.PutUint32(s.data[idx:idx+4], frame)

	s.tail = (s.tail + 4) & audioRingMask
	s.size += 4
}

// Fill reports ring occupancy as a percentage of capacity, for the perf report.
func (s *Sound) Fill() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.size * 100 / len(s.data)
}

// Read implements io.Reader, supplying PCM bytes to the audio device player. On
// an empty ring it waits for the next WriteSamples/Close signal, bounded by
// audioReadIdlePoll; returning (0, nil) unconditionally would make the oto
// mixer poll the buffer once a millisecond forever. io.EOF is returned only
// after Close, once the ring has drained.
func (s *Sound) Read(dest []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for s.size == 0 && !s.closed {
		s.mu.Unlock()
		select {
		case <-s.ready:
		case <-time.After(audioReadIdlePoll):
		}
		s.mu.Lock()
	}
	if s.size == 0 {
		return 0, io.EOF
	}

	toRead := min(len(dest), s.size)
	first := min(toRead, len(s.data)-s.head)
	copy(dest[:first], s.data[s.head:s.head+first])
	if first < toRead {
		copy(dest[first:toRead], s.data[:toRead-first])
	}
	s.head = (s.head + toRead) & audioRingMask
	s.size -= toRead

	return toRead, nil
}

// hermiteInterpolation computes 4-point cubic Hermite interpolation. t is the
// fractional phase in [0, 1).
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
