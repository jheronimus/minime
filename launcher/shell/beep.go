// Synthesized interface sounds: PSG-style UI haptics and the boot/shutdown
// jingles, rendered to PCM once at startup and played through the shared Audio.
package shell

import (
	"bytes"
	"math"
	"sync"

	"github.com/jheronimus/minime/launcher/platform"
	"github.com/jheronimus/minime/launcher/settings"

	"github.com/ebitengine/oto/v3"
)

// Note is a single voice in a Sound: a tone (pulse/triangle/sine mix at a
// gliding pitch) or noise, with its own start time and amplitude envelope.
// A Sound is a sequence of notes mixed into one PCM buffer. The fields are
// exported because the boot package's splash scenes compose jingles from them.
type Note struct {
	Start  float64 // seconds from the Sound's start
	Dur    float64 // seconds
	F0, F1 float64 // pitch glide endpoints, Hz
	Amp    float64 // peak amplitude before the envelope
	Attack float64 // seconds to reach full amplitude
	Decay  float64 // exponential release rate
	Tail   float64 // extra (1-t^tail) fade; 0 disables
	Glide  float64 // fraction of the note the pitch takes to reach F1
	Pulse  float64 // square-wave mix weight
	Tri    float64 // triangle-wave mix weight
	Sine   float64 // sine-wave mix weight
	Noise  float64 // white-noise mix weight
}

// Sound is a sequence of notes rendered into one PCM buffer.
type Sound []Note

// SoundEffects owns the pre-rendered UI cues and plays them directly into
// the shared Audio (48 kHz stereo).
type SoundEffects struct {
	audio    *platform.Audio
	settings *settings.SettingsStore

	mu      sync.Mutex
	players []*oto.Player

	nav      []byte
	enter    []byte
	back     []byte
	card     []byte
	boot     []byte
	shutdown []byte
}

// NewSoundEffects pre-synthesizes all UI cues and the boot/shutdown jingles
// once. The jingles come from the splash scenes so the chime and the
// animation share one schedule.
func NewSoundEffects(audio *platform.Audio, settings *settings.SettingsStore, boot, shutdown Sound) *SoundEffects {
	return &SoundEffects{
		audio:    audio,
		settings: settings,
		nav: synth(Sound{
			{Dur: 0.022, F0: 600, F1: 480, Amp: 0.11, Attack: 0.002, Decay: 5.5, Tail: 6, Glide: 1, Tri: 0.45, Sine: 0.55},
		}),
		enter: synth(Sound{
			{Dur: 0.052, F0: 440, F1: 587.33, Amp: 0.13, Attack: 0.002, Decay: 4.2, Tail: 6, Glide: 1, Tri: 0.50, Sine: 0.50},
		}),
		back: synth(Sound{
			{Dur: 0.052, F0: 523.25, F1: 392, Amp: 0.12, Attack: 0.002, Decay: 4.5, Tail: 6, Glide: 1, Tri: 0.45, Sine: 0.55},
		}),
		card: synth(Sound{
			{Dur: 0.17, Amp: 0.20, Attack: 0.025, Decay: 7.5, Tail: 2.5, Glide: 1, Noise: 1},
		}),
		boot:     synth(boot),
		shutdown: synth(shutdown),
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
func (s *SoundEffects) PlayBoot() {
	if s != nil {
		s.play(s.boot)
	}
}

// PlayShutdown plays the goodbyē power-off chime.
func (s *SoundEffects) PlayShutdown() {
	if s != nil {
		s.play(s.shutdown)
	}
}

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

// EaseOutCubic is the normalized [0,1]->[0,1] animation curve shared with the splash scenes.
func EaseOutCubic(t float64) float64 {
	t = max(0, min(1, t))
	u := 1.0 - t
	return 1.0 - u*u*u
}

// synth renders a Sound into interleaved stereo 16-bit PCM at platform.OutputSampleRate.
func synth(s Sound) []byte {
	var total float64
	for _, v := range s {
		total = max(total, v.Start+v.Dur)
	}
	n := int(platform.OutputSampleRate * total)
	buf := make([]float64, n)
	for ni, v := range s {
		i0 := int(v.Start * platform.OutputSampleRate)
		i1 := min(n, int((v.Start+v.Dur)*platform.OutputSampleRate))
		var phase float64
		rng := uint32(ni+1) * 2654435761
		for i := i0; i < i1; i++ {
			nt := float64(i-i0) / float64(max(1, i1-i0))
			gp := min(1.0, nt/v.Glide)
			freq := v.F0 + (v.F1-v.F0)*EaseOutCubic(gp)
			phase += freq / platform.OutputSampleRate

			atk := min(1.0, float64(i-i0)/(v.Attack*platform.OutputSampleRate))
			env := atk * math.Exp(-v.Decay*nt)
			if v.Tail > 0 {
				env *= 1.0 - math.Pow(nt, v.Tail)
			}
			val := v.Pulse*psgPulse(phase, 0.50) + v.Tri*psgTriangle(phase) + v.Sine*math.Sin(2.0*math.Pi*phase)
			if v.Noise > 0 {
				val += v.Noise * noiseSample(&rng)
			}
			buf[i] += val * v.Amp * env
		}
	}
	applyLowPass(buf, 0.42)
	return encodeStereoPCM(buf)
}
