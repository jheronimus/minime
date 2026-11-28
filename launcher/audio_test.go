package main

import (
	"testing"
)

func TestAudioBufferPassThroughAndWrap(t *testing.T) {
	ab := NewAudioBuffer()
	ab.SetRates(48000, 48000)

	// Write 4 frames (16 bytes) and read them back in two chunks.
	in := []int16{1, -1, 2, -2, 3, -3, 4, -4}
	ab.WriteSamples(in)

	buf := make([]byte, 8)
	n, err := ab.Read(buf)
	if err != nil || n != 8 {
		t.Fatalf("first Read() = (%d, %v), want (8, nil)", n, err)
	}
	if buf[0] != 1 || buf[1] != 0 || buf[2] != 0xff || buf[3] != 0xff {
		t.Fatalf("unexpected first frame bytes: %v", buf[:4])
	}

	// Fill past capacity to exercise ring wraparound and oldest-frame drop.
	big := make([]int16, (audioBufferCapacity/4+10)*2)
	for i := range big {
		big[i] = int16(i)
	}
	ab.WriteSamples(big)

	out := make([]byte, audioBufferCapacity+64)
	n, err = ab.Read(out)
	if err != nil {
		t.Fatalf("Read after overflow failed: %v", err)
	}
	if n != audioBufferCapacity {
		t.Fatalf("Read after overflow = %d bytes, want %d", n, audioBufferCapacity)
	}
	// First 10 frames were dropped; frame 10 (samples 20, 21) is now oldest.
	if out[0] != 20 || out[1] != 0 || out[2] != 21 || out[3] != 0 {
		t.Fatalf("oldest retained frame = %v, want [20 0 21 0]", out[:4])
	}
}

func TestAudioBufferResample(t *testing.T) {
	ab := NewAudioBuffer()
	ab.SetRates(44100, 48000)

	// 441 stereo frames (~10ms at 44.1kHz) should produce ~480 frames (~1920 bytes) at 48kHz.
	in := make([]int16, 441*2)
	for i := range 441 {
		in[i*2] = 1000
		in[i*2+1] = -1000
	}
	ab.WriteSamples(in)

	out := make([]byte, 4096)
	n, err := ab.Read(out)
	if err != nil {
		t.Fatalf("Read() failed: %v", err)
	}
	if n < 1800 || n > 2050 || n%4 != 0 {
		t.Fatalf("unexpected resampled byte count: %d", n)
	}
}
