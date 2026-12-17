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

func TestChooseAudioRoutePriority(t *testing.T) {
	tests := []struct {
		name                 string
		headphones, bt, hdmi bool
		want                 AudioRoute
	}{
		{"speakers", false, false, false, AudioRouteSpeakers},
		{"hdmi", false, false, true, AudioRouteHDMI},
		{"jack beats hdmi", true, false, true, AudioRouteHeadphones},
		{"bluetooth beats hdmi", false, true, true, AudioRouteBluetooth},
		{"jack beats bluetooth", true, true, false, AudioRouteHeadphones},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := chooseAudioRoute(tt.headphones, tt.bt, tt.hdmi); got != tt.want {
				t.Fatalf("chooseAudioRoute(%v,%v,%v) = %v, want %v", tt.headphones, tt.bt, tt.hdmi, got, tt.want)
			}
		})
	}
}

func TestVolumeStepsAndPill(t *testing.T) {
	var shown []int
	a := &Audio{volumeLevel: 100}
	a.notify = func(o NoticeOptions) { shown = append(shown, o.Value) }

	// The menu steps in 0-10 units, the rocker in percent: both land on the
	// same percent level, and the 0-10 view rounds it.
	if !a.AddVolume(-10) {
		t.Fatal("a real move should report a change")
	}
	if got := a.volume(); got != 90 {
		t.Fatalf("after -10%% = %d%%, want 90", got)
	}
	if got := a.VolumeLevel(); got != 9 {
		t.Fatalf("90%% = level %d, want 9", got)
	}

	// A move that reaches the ceiling still counts; a move already at it is a
	// no-op and stays silent.
	if !a.AddVolume(10) {
		t.Fatal("90%% -> 100%% should report a change")
	}
	if a.AddVolume(10) {
		t.Fatal("clamped move should report no change")
	}
	if got := a.volume(); got != 100 {
		t.Fatalf("clamped volume = %d%%, want 100", got)
	}

	// Only moves that actually change the level show the pill.
	if len(shown) != 2 || shown[0] != 90 || shown[1] != 100 {
		t.Fatalf("pill shown for %v, want [90 100]", shown)
	}

	// Boot restore and route changes are silent: no pill.
	a.setVolume(0, false)
	if len(shown) != 2 {
		t.Fatalf("silent set showed %d pills, want 2", len(shown))
	}
	if a.VolumeLevel() != 0 {
		t.Fatalf("level after 0%% = %d, want 0", a.VolumeLevel())
	}

	// A move below zero is clamped and therefore silent, and AddVolume needs
	// neither a mixer control nor a settings store to answer.
	if a.AddVolume(-5) {
		t.Fatal("move below zero should report no change")
	}
	if got := a.volume(); got != 0 {
		t.Fatalf("negative clamp = %d%%, want 0", got)
	}
}
