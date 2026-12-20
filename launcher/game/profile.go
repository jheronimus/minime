// profile.go holds opt-in per-stage timing for the emulation frame, so the
// split between the core's own work and the frontend's readback is measured
// rather than inferred.
//
// Everything is inert unless MINIME_PROFILE is set. The stages are recorded
// from the emulation goroutine and the report is emitted there too, so no
// locking is needed; the app goroutine never touches this.

package game

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

// stageStats accumulates one stage of the frame pipeline.
type stageStats struct {
	total time.Duration
	max   time.Duration
	calls int
}

func (s *stageStats) add(d time.Duration) {
	s.total += d
	s.calls++
	if d > s.max {
		s.max = d
	}
}

// avg returns the mean duration, or zero when the stage never ran.
func (s *stageStats) avg() time.Duration {
	if s.calls == 0 {
		return 0
	}
	return s.total / time.Duration(s.calls)
}

// frameProfiler holds one reporting window of stage timings. The stages nest:
// tick covers retro_run plus the frontend work a core frame triggers, and the
// inner stages say where inside that the time went.
type frameProfiler struct {
	enabled bool

	windowStart time.Time
	frames      int

	tick     stageStats // the whole Tick call: retro_run plus our video callback
	readback stageStats // glReadPixels out of the core's FBO, inside that call

	cpuAtStart time.Duration // process CPU time at the window start
}

// newFrameProfiler returns a profiler that is inert unless MINIME_PROFILE is
// set, which keeps a normal run free of clock reads.
func newFrameProfiler() *frameProfiler {
	return &frameProfiler{
		enabled:     os.Getenv("MINIME_PROFILE") != "",
		windowStart: time.Now(),
		cpuAtStart:  processCPUTime(),
	}
}

// now returns a timestamp, or the zero time when profiling is off, so callers
// pay nothing to record a stage they will not report. A nil profiler means off:
// sessions built without newFrameProfiler, as tests do, stay silent.
func (p *frameProfiler) now() time.Time {
	if p == nil || !p.enabled {
		return time.Time{}
	}
	return time.Now()
}

// record folds a stage duration into its accumulator. A zero start means the
// caller skipped the measurement.
func (p *frameProfiler) record(s *stageStats, start time.Time) {
	if p == nil || !p.enabled || start.IsZero() {
		return
	}
	s.add(time.Since(start))
}

// frame accounts for one completed emulation frame and emits the report once a
// second. Costs are per emulated frame, not per app frame: when the core cannot
// keep up the two rates differ, and the per-frame cost is what matters.
func (p *frameProfiler) frame() {
	if p == nil || !p.enabled {
		return
	}
	p.frames++
	elapsed := time.Since(p.windowStart)
	if elapsed < time.Second {
		return
	}

	// CPU is all threads of the process, so a serial pipe shows up as one
	// full core's worth (~100% of a single CPU) while a parallel one climbs
	// towards the core count.
	cpu := processCPUTime() - p.cpuAtStart

	// The readback runs inside retro_run, so the core's own cost is the
	// remainder. It also carries the rewind state probe on the frames that pay
	// it, which is why the figure is an average and not an exact split.
	coreOwn := max(p.tick.avg()-p.readback.avg(), 0)

	fmt.Fprintf(os.Stderr,
		"frame-profile fps=%.1f tick=%s core=%s readback=%s cpu=%.0f%%\n",
		float64(p.frames)/elapsed.Seconds(),
		p.tick.avg().Round(100*time.Microsecond),
		coreOwn.Round(100*time.Microsecond),
		p.readback.avg().Round(100*time.Microsecond),
		100*float64(cpu)/float64(elapsed),
	)

	p.tick, p.readback = stageStats{}, stageStats{}
	p.frames = 0
	p.windowStart = time.Now()
	p.cpuAtStart = processCPUTime()
}

// processCPUTime returns the process's user+system time. It is read straight
// from getrusage so it also counts the core's threads, which a Go-side counter
// would miss entirely.
func processCPUTime() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
