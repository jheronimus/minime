// profile.go holds the opt-in frame timing breakdown used to find where a
// running game's frame budget goes. It is inert unless MINIME_PROFILE is set:
// the frame flow only pays for the clock reads, and nothing is printed.
package main

import (
	"fmt"
	"os"
	"runtime/debug"
	"sync"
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

// audioSinkEnabled is false under MINIME_NOAUDIO: an A/B switch that drops
// core samples before they reach the audio device, so a stall in the audio
// thread can be told apart from frame work.
var audioSinkEnabled = os.Getenv("MINIME_NOAUDIO") == ""

// presentEnabled is false under MINIME_NOPRESENT, the matching A/B switch for
// the scaled screen blit in Draw.
var presentEnabled = os.Getenv("MINIME_NOPRESENT") == ""

// frameProfiler accumulates one second of stage timings. The mutex is only
// taken while profiling is enabled: stages arrive from the emulation goroutine
// (core, callbacks, frame period) and from the app loop (upload and present),
// and the window report runs on the emulation goroutine.
type frameProfiler struct {
	enabled bool
	mu      sync.Mutex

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

	// update is the whole of app.Update, so wait (= period - update - draw)
	// isolates the time the engine spends outside the game: command flush and
	// the KMS page-flip wait.
	update stage
	// hotkeys is the global hotkey poll inside app.Update, tick the whole of
	// GameSession.Update, size the per-frame core serialize-size probe. tick
	// minus the sum of the stages is time spent in the frame controller itself.
	hotkeys  stage
	tickSpan stage
	size     stage
	env      stage

	// Frame interval histogram: how many frames landed in each bucket. A steady
	// 59-60 shows up as everything under 18ms; dropped frames accumulate in the
	// 28ms+ buckets.
	buckets [5]int64

	// GC counters, differenced per window: a pause longer than the remaining
	// frame budget is exactly what turns one slow frame into a missed vblank.
	gcNum   int64
	gcPause time.Duration
	gcLast  time.Duration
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
	p.mu.Lock()
	defer p.mu.Unlock()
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
	emu := per(p.core) - per(p.convert) - per(p.audio) - per(p.input) - per(p.env)
	cpuUsed := emu + per(p.convert) + per(p.audio) + per(p.capture) + per(p.upload) + per(p.draw)
	period := per(p.period)
	secs := elapsed.Seconds()
	fmt.Fprintf(os.Stderr,
		"perf frames=%d fps=%.1f tps=%.1f target_tps=%d | calls update/s=%.1f draw/s=%.1f | emu=%.2fms emu_max=%.2fms convert=%.2fms audio=%.2fms input=%.2fms capture=%.2fms write=%.2fms draw=%.2fms | cpu=%.2fms frame=%.2fms other=%.2fms | update=%.2fms wait=%.2fms\n",
		p.frames, ebiten.ActualFPS(), ebiten.ActualTPS(), ebiten.TPS(),
		float64(p.updates)/secs, float64(p.draws)/secs,
		emu, float64(p.core.max.Microseconds())/1000, per(p.convert), per(p.audio), per(p.input), per(p.capture), per(p.upload), per(p.draw),
		cpuUsed, period, period-cpuUsed,
		per(p.update), period-per(p.update)-per(p.draw),
	)
	fmt.Fprintf(os.Stderr,
		"perf split: hotkeys=%.2fms tick=%.2fms size=%.2fms | in_tick=%.2fms\n",
		per(p.hotkeys), per(p.tickSpan), per(p.size),
		per(p.tickSpan)-emu-per(p.convert)-per(p.audio)-per(p.input)-per(p.env)-per(p.capture)-per(p.upload)-per(p.draw),
	)
	fmt.Fprintf(os.Stderr, "perf env: cost=%.2fms calls/frame=%.1f\n",
		per(p.env), float64(p.env.calls)/frames)
	p.hotkeys, p.tickSpan, p.size, p.env = stage{}, stage{}, stage{}, stage{}
	// GC delta over this window: count, total pause, longest single pause.
	var gs debug.GCStats
	gs.Pause = make([]time.Duration, 1)
	debug.ReadGCStats(&gs)
	gcNum := int64(gs.NumGC) - p.gcNum
	gcPause := gs.PauseTotal - p.gcPause
	gcLast := gs.Pause[0]
	p.gcNum, p.gcPause, p.gcLast = int64(gs.NumGC), gs.PauseTotal, gcLast
	fmt.Fprintf(os.Stderr,
		"perf dist: <18ms=%d <21ms=%d <28ms=%d <45ms=%d >=45ms=%d | gc=%d gc_pause=%.1fms gc_last=%.2fms\n",
		p.buckets[0], p.buckets[1], p.buckets[2], p.buckets[3], p.buckets[4],
		gcNum, float64(gcPause.Microseconds())/1000, float64(gcLast.Microseconds())/1000,
	)
	p.buckets = [5]int64{}
	p.update = stage{}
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
	d := time.Since(start)
	p.mu.Lock()
	s.add(d)
	p.mu.Unlock()
}

// tick closes out one Update/Draw cycle: it records the frame period and
// resets the per-cycle clock used by Draw.
func (p *frameProfiler) tick() {
	if p == nil || !p.enabled {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if !p.lastTick.IsZero() {
		d := now.Sub(p.lastTick)
		p.period.add(d)
		switch {
		case d < 18*time.Millisecond:
			p.buckets[0]++
		case d < 21*time.Millisecond:
			p.buckets[1]++
		case d < 28*time.Millisecond:
			p.buckets[2]++
		case d < 45*time.Millisecond:
			p.buckets[3]++
		default:
			p.buckets[4]++
		}
	}
	p.lastTick = now
}
