// Synthesized interface sounds: PSG-style UI haptics and the boot/shutdown
// jingles, rendered to PCM once at startup and played through the shared Audio.
package main

import (
	"bytes"
	"math"
	"sync"

	"github.com/ebitengine/oto/v3"
)

// note is a single voice in a sound: a tone (pulse/triangle/sine mix at a
// gliding pitch) or noise, with its own start time and amplitude envelope.
// A sound is a sequence of notes mixed into one PCM buffer.
type note struct {
	start  float64 // seconds from the sound's start
	dur    float64 // seconds
	f0, f1 float64 // pitch glide endpoints, Hz
	amp    float64 // peak amplitude before the envelope
	attack float64 // seconds to reach full amplitude
	decay  float64 // exponential release rate
	tail   float64 // extra (1-t^tail) fade; 0 disables
	glide  float64 // fraction of the note the pitch takes to reach f1
	pulse  float64 // square-wave mix weight
	tri    float64 // triangle-wave mix weight
	sine   float64 // sine-wave mix weight
	noise  float64 // white-noise mix weight
}

// sound is a sequence of notes rendered into one PCM buffer.
type sound []note

// SoundEffects owns the pre-rendered UI cues and plays them directly into
// the shared Audio (48 kHz stereo).
type SoundEffects struct {
	audio    *Audio
	settings *SettingsStore

	mu      sync.Mutex
	players []*oto.Player

	nav      []byte
	enter    []byte
	back     []byte
	card     []byte
	boot     []byte
	shutdown []byte
}

// NewSoundEffects pre-synthesizes all UI and splash sounds once.
func NewSoundEffects(audio *Audio, settings *SettingsStore) *SoundEffects {
	const (
		jinglePulse = 0.35
		jingleTri   = 0.45
		jingleSine  = 0.20
	)
	return &SoundEffects{
		audio:    audio,
		settings: settings,
		nav: synth(sound{
			{dur: 0.022, f0: 600, f1: 480, amp: 0.11, attack: 0.002, decay: 5.5, tail: 6, glide: 1, tri: 0.45, sine: 0.55},
		}),
		enter: synth(sound{
			{dur: 0.052, f0: 440, f1: 587.33, amp: 0.13, attack: 0.002, decay: 4.2, tail: 6, glide: 1, tri: 0.50, sine: 0.50},
		}),
		back: synth(sound{
			{dur: 0.052, f0: 523.25, f1: 392, amp: 0.12, attack: 0.002, decay: 4.5, tail: 6, glide: 1, tri: 0.45, sine: 0.55},
		}),
		card: synth(sound{
			{dur: 0.17, amp: 0.20, attack: 0.025, decay: 7.5, tail: 2.5, glide: 1, noise: 1},
		}),
		// v1_gba_chime: mi-ni-mē (G4 · A4 · C#5->D5)
		boot: synth(sound{
			{start: 0.30, dur: 0.12, f0: 392, f1: 392, amp: 0.25, attack: 0.010, decay: 2, tail: 4, glide: 0.12, pulse: jinglePulse, tri: jingleTri, sine: jingleSine},
			{start: 0.48, dur: 0.12, f0: 440, f1: 440, amp: 0.27, attack: 0.010, decay: 2, tail: 4, glide: 0.12, pulse: jinglePulse, tri: jingleTri, sine: jingleSine},
			{start: 0.68, dur: 0.60, f0: 554.37, f1: 587.33, amp: 0.32, attack: 0.010, decay: 3.2, glide: 0.12, pulse: jinglePulse, tri: jingleTri, sine: jingleSine},
		}),
		// Down-tempo descending good-byē (D5 · A4->G4)
		shutdown: synth(sound{
			{start: 0.25, dur: 0.24, f0: 587.33, f1: 587.33, amp: 0.26, attack: 0.010, decay: 2, tail: 4, glide: 0.30, pulse: jinglePulse, tri: jingleTri, sine: jingleSine},
			{start: 0.55, dur: 0.95, f0: 440, f1: 392, amp: 0.30, attack: 0.010, decay: 3.0, glide: 0.30, pulse: jinglePulse, tri: jingleTri, sine: jingleSine},
		}),
	}
}

func (s *SoundEffects) enabled() bool {
	if s == nil {
		return false
	}
	if s.settings == nil {
		return true
	}
	return s.settings.Snapshot().SoundsEnabled()
}

func (s *SoundEffects) play(pcm []byte) {
	if s == nil || s.audio == nil || len(pcm) == 0 {
		return
	}
	p := s.audio.NewPlayer(bytes.NewReader(pcm))
	if p == nil {
		return
	}
	p.Play()

	// Retain active oto.Player instances until playback finishes so GC
	// finalizers cannot close the audio stream mid-jingle.
	s.mu.Lock()
	kept := s.players[:0]
	for _, prev := range s.players {
		if prev.IsPlaying() {
			kept = append(kept, prev)
		}
	}
	kept = append(kept, p)
	s.players = kept
	s.mu.Unlock()
}

// PlayNav plays the faint key/row navigation tick when interface sounds are enabled.
func (s *SoundEffects) PlayNav() {
	if s.enabled() {
		s.play(s.nav)
	}
}

// PlayEnter plays the faint ascending cue when entering a screen.
func (s *SoundEffects) PlayEnter() {
	if s.enabled() {
		s.play(s.enter)
	}
}

// PlayBack plays the faint descending cue when leaving a screen.
func (s *SoundEffects) PlayBack() {
	if s.enabled() {
		s.play(s.back)
	}
}

// PlayCard plays the whoosh when the focused game card changes.
func (s *SoundEffects) PlayCard() {
	if s.enabled() {
		s.play(s.card)
	}
}

// PlayBoot plays the minimē startup chime.
func (s *SoundEffects) PlayBoot() { s.play(s.boot) }

// PlayShutdown plays the goodbyē power-off chime.
func (s *SoundEffects) PlayShutdown() { s.play(s.shutdown) }

func psgPulse(phase, duty float64) float64 {
	if math.Mod(phase, 1.0) < duty {
		return 1.0
	}
	return -1.0
}

func psgTriangle(phase float64) float64 {
	p := math.Mod(phase, 1.0)
	return 4.0*math.Abs(p-0.5) - 1.0
}

// noiseSample is a deterministic xorshift32 white-noise source, seeded per
// note so overlapping notes do not correlate.
func noiseSample(rng *uint32) float64 {
	x := *rng
	x ^= x << 13
	x ^= x >> 17
	x ^= x << 5
	*rng = x
	return float64(int32(x)) / 2147483648.0
}

func encodeStereoPCM(buf []float64) []byte {
	out := make([]byte, len(buf)*4)
	for i, v := range buf {
		if v > 0.95 {
			v = 0.95
		} else if v < -0.95 {
			v = -0.95
		}
		sample := int16(v * 32767)
		lo, hi := byte(sample), byte(sample>>8)
		off := i * 4
		out[off], out[off+1] = lo, hi
		out[off+2], out[off+3] = lo, hi
	}
	return out
}

func applyLowPass(buf []float64, alpha float64) {
	var prev float64
	for i := range buf {
		prev += alpha * (buf[i] - prev)
		buf[i] = prev
	}
}

// synth renders a sound into interleaved stereo 16-bit PCM at outputSampleRate.
func synth(s sound) []byte {
	var total float64
	for _, n := range s {
		total = max(total, n.start+n.dur)
	}
	n := int(outputSampleRate * total)
	buf := make([]float64, n)
	for ni, note := range s {
		i0 := int(note.start * outputSampleRate)
		i1 := min(n, int((note.start+note.dur)*outputSampleRate))
		var phase float64
		rng := uint32(ni+1) * 2654435761
		for i := i0; i < i1; i++ {
			nt := float64(i-i0) / float64(max(1, i1-i0))
			gp := min(1.0, nt/note.glide)
			freq := note.f0 + (note.f1-note.f0)*easeOutCubic(gp)
			phase += freq / outputSampleRate

			atk := min(1.0, float64(i-i0)/(note.attack*outputSampleRate))
			env := atk * math.Exp(-note.decay*nt)
			if note.tail > 0 {
				env *= 1.0 - math.Pow(nt, note.tail)
			}
			val := note.pulse*psgPulse(phase, 0.50) + note.tri*psgTriangle(phase) + note.sine*math.Sin(2.0*math.Pi*phase)
			if note.noise > 0 {
				val += note.noise * noiseSample(&rng)
			}
			buf[i] += val * note.amp * env
		}
	}
	applyLowPass(buf, 0.42)
	return encodeStereoPCM(buf)
}
