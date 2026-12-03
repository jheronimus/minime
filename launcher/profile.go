// profile.go holds the opt-in frame timing breakdown used to find where a
// running game's frame budget goes. It is inert unless MINIME_PROFILE is set:
// the frame flow only pays for the clock reads, and nothing is printed.
package main

import (
	"fmt"
	"os"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
)

// stage accumulates time for one stage of the frame pipeline.
type stage struct {
	total time.Duration
	max   time.Duration
	calls int64
}

func (s *stage) add(d time.Duration) {
	s.total += d
	s.calls++
	if d > s.max {
		s.max = d
	}
}

// profilerAccepts reports whether per-frame profiling is enabled.
func profilerEnabled() bool {
	return os.Getenv("MINIME_PROFILE") != ""
}

// frameProfiler accumulates one second of stage timings. All fields are
// touched on the emulation goroutine only: libretro callbacks fire
// synchronously inside core.Run, so video, audio and input cost arrive on the
// same goroutine that clocks the frame.
type frameProfiler struct {
	enabled bool

	frames  int64
	started time.Time

	// updates and draws count the calls the engine makes per second, so the
	// reported fps/tps can be checked against the actual frame structure.
	updates int64
	draws   int64

	// period and draw split the frame: period is the wall time between
	// consecutive Update calls, draw the time spent inside Draw. Whatever the
	// stages and draw do not account for is present/swap wait.
	period   stage
	draw     stage
	lastTick time.Time

	core    stage // retro_run
	convert stage // 16-bit framebuffer -> RGBA
	audio   stage // WriteSamples (resample + ring push)
	capture stage // rewind serialize
	upload  stage // ebiten.Image.WritePixels
	present stage // scaled DrawImage into the screen
	input   stage // retro_input_state callbacks (inside core.Run)
}

func newFrameProfiler() *frameProfiler {
	p := &frameProfiler{enabled: profilerEnabled()}
	if p.enabled {
		p.started = time.Now()
	}
	return p
}

// report prints one line per second and resets the window. Call from Update.
func (p *frameProfiler) report() {
	if !p.enabled || p.frames == 0 {
		return
	}
	elapsed := time.Since(p.started)
	if elapsed < time.Second {
		return
	}
	frames := float64(p.frames)
	per := func(s stage) float64 {
		return float64(s.total.Microseconds()) / 1000 / frames
	}
	// Video, audio and input callbacks fire inside core.Run, so core includes
	// them; subtract to leave the emulation-only time.
	emu := per(p.core) - per(p.convert) - per(p.audio) - per(p.input)
	cpuUsed := emu + per(p.convert) + per(p.audio) + per(p.capture) + per(p.upload) + per(p.draw)
	period := per(p.period)
	secs := elapsed.Seconds()
	fmt.Fprintf(os.Stderr,
		"perf frames=%d fps=%.1f tps=%.1f target_tps=%d | calls update/s=%.1f draw/s=%.1f | emu=%.2fms convert=%.2fms audio=%.2fms input=%.2fms capture=%.2fms write=%.2fms draw=%.2fms | cpu=%.2fms frame=%.2fms other=%.2fms\n",
		p.frames, ebiten.ActualFPS(), ebiten.ActualTPS(), ebiten.TPS(),
		float64(p.updates)/secs, float64(p.draws)/secs,
		emu, per(p.convert), per(p.audio), per(p.input), per(p.capture), per(p.upload), per(p.draw),
		cpuUsed, period, period-cpuUsed,
	)
	p.updates, p.draws = 0, 0
	if p.input.calls > 0 {
		fmt.Fprintf(os.Stderr,
			"perf detail: input_calls/frame=%.1f convert_calls/frame=%.1f capture_calls/frame=%.1f capture_cost=%.2fms\n",
			float64(p.input.calls)/frames, float64(p.convert.calls)/frames,
			float64(p.capture.calls)/frames, per(p.capture),
		)
	}
	p.frames = 0
	p.core, p.convert, p.audio, p.capture, p.upload, p.present, p.input = stage{}, stage{}, stage{}, stage{}, stage{}, stage{}, stage{}
	p.draw = stage{}
	p.period = stage{}
	p.started = time.Now()
}

// now returns the start time for a timed stage, or the zero time when
// profiling is off. Callers subtract with time.Since, which costs nothing
// measurable when the stage is not recorded.
func (p *frameProfiler) now() time.Time {
	if p == nil || !p.enabled {
		return time.Time{}
	}
	return time.Now()
}

// record adds the duration of a stage begun with now; a zero start is a no-op.
func (p *frameProfiler) record(s *stage, start time.Time) {
	if p == nil || !p.enabled || start.IsZero() {
		return
	}
	s.add(time.Since(start))
}

// tick closes out one Update/Draw cycle: it records the frame period and
// resets the per-cycle clock used by Draw.
func (p *frameProfiler) tick() {
	if p == nil || !p.enabled {
		return
	}
	now := time.Now()
	if !p.lastTick.IsZero() {
		p.period.add(now.Sub(p.lastTick))
	}
	p.lastTick = now
}
