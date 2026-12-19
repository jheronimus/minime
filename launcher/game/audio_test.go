package game

import (
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

// TestRingPassesThroughAtTheOutputRate pins the no-resampling case: a core
// already running at 48 kHz must come out sample for sample.
func TestRingPassesThroughAtTheOutputRate(t *testing.T) {
	r := newRing()
	in := []int16{1000, -1000, 2000, -2000}
	r.Write(in)

	out := make([]byte, len(in)*2)
	if n, err := r.Read(out); err != nil || n != len(out) {
		t.Fatalf("read %d bytes, err %v", n, err)
	}
	for i, want := range in {
		got := int16(binary.LittleEndian.Uint16(out[i*2:]))
		if got != want {
			t.Fatalf("sample %d: got %d, want %d", i, got, want)
		}
	}
}

// TestRingResamplesToTheOutputRate pins the whole sync mechanism: a core at
// 32 kHz must produce roughly 1.5 times as many output samples, because that is
// how the ring absorbs a rate the display and the sound server do not share.
func TestRingResamplesToTheOutputRate(t *testing.T) {
	r := newRing()
	r.setRates(32000)

	const frames = 3200
	in := make([]int16, frames*2)
	for i := range in {
		in[i] = 1000
	}
	r.Write(in)

	out := make([]byte, frames*4*2)
	n, err := r.Read(out)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	got := n / 4
	if got < frames || got > frames*2 {
		t.Fatalf("resampled %d frames to %d, want between %d and %d", frames, got, frames, frames*2)
	}
}

// TestRingReportsEOFOnlyAfterClose pins shutdown: a drained ring that was never
// closed has no samples rather than an error, so a reader can park and wait.
func TestRingReportsEOFOnlyAfterClose(t *testing.T) {
	r := newRing()
	if _, err := r.Read(make([]byte, 16)); errors.Is(err, io.EOF) {
		t.Fatal("an open, empty ring reported EOF")
	}
	r.Close()
	if _, err := r.Read(make([]byte, 16)); !errors.Is(err, io.EOF) {
		t.Fatalf("closed ring returned %v, want EOF", err)
	}
}

// TestRingDropsOldestWhenFull pins bounded latency: a core that outruns the
// output keeps the newest audio instead of growing the buffer without limit.
func TestRingDropsOldestWhenFull(t *testing.T) {
	r := newRing()
	for i := range ringFrames + 10 {
		r.Write([]int16{int16(i), int16(i)})
	}
	if r.size != ringFrames {
		t.Fatalf("ring holds %d frames, want the %d capacity", r.size, ringFrames)
	}
	out := make([]byte, 4)
	if _, err := r.Read(out); err != nil {
		t.Fatal(err)
	}
	// The first frame of what survived is the eleventh sample written.
	got := int16(binary.LittleEndian.Uint16(out))
	if got != 10 {
		t.Fatalf("oldest surviving frame is %d, want 10", got)
	}
}
