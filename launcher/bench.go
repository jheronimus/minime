// bench.go holds the opt-in per-second performance report: frame-pipeline stage
// timings for finding where the frame budget goes, plus process CPU, memory,
// disk I/O and buffer sizes so idle cost is visible too. Everything is inert
// unless MINIME_PROFILE is set.
package main

import (
	"cmp"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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

// profilerEnabled reports whether per-frame profiling is enabled.
func profilerEnabled() bool {
	return os.Getenv("MINIME_PROFILE") != ""
}

// frameProfiler accumulates one second of stage timings. The mutex is only
// taken while profiling is enabled: stages arrive from the emulation goroutine
// (core, callbacks, frame period) and from the app loop (update, draw, system
// stats), and the window report runs on whichever goroutine ticks first.
type frameProfiler struct {
	enabled bool
	mu      sync.Mutex

	frames  int64
	started time.Time

	// emuIters counts emulation-loop iterations (one per retro_run) so emu-side
	// stages average per emulated frame, not per app frame: the two clocks
	// diverge whenever the core cannot keep up.
	emuIters int64

	// updates and draws count the calls the engine makes per second, so the
	// reported fps/tps can be checked against the actual frame structure.
	// presents counts frames that wrote to the screen (and so reach the display);
	// presentForce counts the ones an overlay, chrome change or screenshot
	// forced rather than browser dirtiness.
	updates      int64
	draws        int64
	presents     int64
	presentForce int64

	// App-loop stages: what the launcher itself did inside Update and Draw.
	hotkeys  stage // global hotkey poll
	dispatch stage // runDispatched
	ui       stage // browser/menu Update
	base     stage // browser/session/splash Draw
	overlays stage // menu, chrome, dialog, OSD Draw

	// Game stages: populated only while a session runs.
	core    stage // retro_run
	convert stage // 16-bit framebuffer -> RGBA
	audio   stage // WriteSamples (resample + ring push)
	capture stage // rewind serialize
	upload  stage // ebiten.Image.WritePixels
	present stage // scaled DrawImage into the screen
	input   stage // retro_input_state callbacks (inside core.Run)

	// update is the whole of app.Update; wait (= period - update - draw)
	// isolates the time the engine spends outside the game: command flush and
	// the KMS page-flip wait.
	update   stage
	tickSpan stage // whole of GameSession.Update
	size     stage // per-frame core serialize-size probe
	env      stage // core environment callbacks

	// period and draw split the frame: period is the wall time between
	// consecutive Update calls, draw the time spent inside Draw.
	period   stage
	draw     stage
	lastTick time.Time

	// Frame interval histogram: how many frames landed in each bucket. A steady
	// 59-60 shows up as everything under 18ms; dropped frames accumulate in the
	// 28ms+ buckets.
	buckets [5]int64

	// GC counters, differenced per window: a pause longer than the remaining
	// frame budget is exactly what turns one slow frame into a missed vblank.
	gcNum   int64
	gcPause time.Duration
	gcLast  time.Duration

	// Report context, written by the app loop and read by report on either
	// goroutine that drives it.
	scene     atomic.Value // string
	gfxW      atomic.Int64
	gfxH      atomic.Int64
	gfxBytes  atomic.Int64
	audioFill atomic.Int64 // ring occupancy %, -1 until a session reports

	// System-stat deltas for the per-second report.
	lastCPU     time.Duration
	cpuOK       bool
	lastIORead  int64
	lastIOWrite int64
	ioOK        bool
}

func newFrameProfiler() *frameProfiler {
	p := &frameProfiler{enabled: profilerEnabled()}
	p.audioFill.Store(-1)
	if p.enabled {
		p.started = time.Now()
	}
	return p
}

// setScene labels the next report with what the app loop was doing.
func (p *frameProfiler) setScene(s string) {
	if p == nil || !p.enabled {
		return
	}
	p.scene.Store(s)
}

// noteFrame publishes the presented geometry and total pixel-buffer bytes for the report.
func (p *frameProfiler) noteFrame(w, h int, bytes int64) {
	if p == nil || !p.enabled {
		return
	}
	p.gfxW.Store(int64(w))
	p.gfxH.Store(int64(h))
	p.gfxBytes.Store(bytes)
}

// noteAudio publishes the session audio ring's fill percentage.
func (p *frameProfiler) noteAudio(fill int) {
	if p == nil || !p.enabled {
		return
	}
	p.audioFill.Store(int64(fill))
}

// cpuTime returns this process's total user+system CPU time.
func cpuTime() (time.Duration, bool) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0, false
	}
	return time.Duration(ru.Utime.Sec)*time.Second + time.Duration(ru.Utime.Usec)*time.Microsecond +
		time.Duration(ru.Stime.Sec)*time.Second + time.Duration(ru.Stime.Usec)*time.Microsecond, true
}

// procIO reads the /proc/self/io byte counters; ok is false where procfs is absent.
func procIO() (read, written int64, ok bool) {
	b, err := os.ReadFile("/proc/self/io")
	if err != nil {
		return 0, 0, false
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		v, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "rchar:":
			read = v
		case "wchar:":
			written = v
		}
	}
	return read, written, true
}

// memBytes returns resident memory: VmRSS on Linux, the Go heap elsewhere.
func memBytes() int64 {
	if b, err := os.ReadFile("/proc/self/status"); err == nil {
		for line := range strings.SplitSeq(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 && f[0] == "VmRSS:" {
				if kb, err := strconv.ParseInt(f[1], 10, 64); err == nil {
					return kb * 1024
				}
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.HeapInuse)
}

// byteStr renders a byte count as B/KB/MB.
func byteStr(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1fMB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0fKB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%dB", n)
	}
}

// report prints the per-second summary and resets the window. Call from Update.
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
	secs := elapsed.Seconds()
	per := func(s stage) float64 {
		return float64(s.total.Microseconds()) / 1000 / frames
	}
	emuFrames := float64(p.emuIters)
	perEmu := func(s stage) float64 {
		if emuFrames == 0 {
			return 0
		}
		return float64(s.total.Microseconds()) / 1000 / emuFrames
	}

	scene := "-"
	if v := p.scene.Load(); v != nil {
		scene = v.(string)
	}

	// Line 1: process resources over this window.
	cpu := "-"
	if now, ok := cpuTime(); ok {
		if p.cpuOK {
			cpu = fmt.Sprintf("cpu=%.1f%%", float64(now-p.lastCPU)/float64(elapsed)*100)
		}
		p.lastCPU, p.cpuOK = now, true
	}
	io := "-"
	if r, w, ok := procIO(); ok {
		if p.ioOK {
			io = fmt.Sprintf("io rd=%s wr=%s", byteStr(r-p.lastIORead), byteStr(w-p.lastIOWrite))
		}
		p.lastIORead, p.lastIOWrite, p.ioOK = r, w, true
	}
	gfx := "-"
	if w, h := p.gfxW.Load(), p.gfxH.Load(); w > 0 && h > 0 {
		gfx = fmt.Sprintf("gfx=%dx%d %s", w, h, byteStr(p.gfxBytes.Load()))
	}
	audio := fmt.Sprintf("audio=ring %dKB player %dKB",
		audioBufferCapacity/1024, outputSampleRate*audioPlayerBufferMS/1000/1024)
	if f := p.audioFill.Load(); f >= 0 {
		audio += fmt.Sprintf(" fill=%d%%", f)
	}
	fmt.Fprintf(os.Stderr, "perf sys %s mem=%s %s | %s | %s\n",
		cpu, byteStr(memBytes()), io, gfx, audio)

	// Line 2: scene, frame pacing and the most expensive stages this window.
	type named struct {
		name string
		s    stage
		emu  bool // stage runs on the emulation goroutine; divide by emuIters
	}
	top := []named{
		{"keys", p.hotkeys, false}, {"dispatch", p.dispatch, false}, {"ui", p.ui, false},
		{"base", p.base, false}, {"ovl", p.overlays, false},
		{"core", p.core, true}, {"convert", p.convert, true}, {"audio", p.audio, true},
		{"input", p.input, true}, {"capture", p.capture, true}, {"size", p.size, true},
		{"env", p.env, true},
		{"upload", p.upload, false}, {"present", p.present, false}, {"tick", p.tickSpan, false},
	}
	slices.SortFunc(top, func(a, b named) int { return cmp.Compare(b.s.total, a.s.total) })
	var work strings.Builder
	shown := 0
	for _, e := range top {
		if e.s.calls == 0 || shown == 6 {
			break
		}
		v := per(e.s)
		if e.emu {
			v = perEmu(e.s)
		}
		fmt.Fprintf(&work, " %s=%.2fms", e.name, v)
		shown++
	}
	if shown == 0 {
		work.WriteString(" -")
	}

	// GC delta over this window: count, total pause, longest single pause.
	var gs debug.GCStats
	gs.Pause = make([]time.Duration, 1)
	debug.ReadGCStats(&gs)
	gcNum := int64(gs.NumGC) - p.gcNum
	gcPause := gs.PauseTotal - p.gcPause
	gcLast := gs.Pause[0]
	p.gcNum, p.gcPause, p.gcLast = int64(gs.NumGC), gs.PauseTotal, gcLast

	fmt.Fprintf(os.Stderr,
		"perf %s fps=%.0f tps=%.0f upd=%.2fms drw=%.2fms wait=%.2fms |%s | gc=%d pause=%.1fms last=%.2fms ivl[<18=%d <21=%d <28=%d <45=%d >=45=%d]\n",
		scene, ebiten.ActualFPS(), ebiten.ActualTPS(),
		per(p.update), per(p.draw),
		per(p.period)-per(p.update)-per(p.draw),
		work.String(), gcNum, float64(gcPause.Microseconds())/1000, float64(gcLast.Microseconds())/1000,
		p.buckets[0], p.buckets[1], p.buckets[2], p.buckets[3], p.buckets[4],
	)
	fmt.Fprintf(os.Stderr, "perf calls update/s=%.1f draw/s=%.1f prs/s=%.1f force/s=%.1f\n",
		float64(p.updates)/secs, float64(p.draws)/secs, float64(p.presents)/secs, float64(p.presentForce)/secs)

	p.hotkeys, p.dispatch, p.ui, p.base, p.overlays = stage{}, stage{}, stage{}, stage{}, stage{}
	p.update, p.tickSpan, p.size, p.env = stage{}, stage{}, stage{}, stage{}
	p.emuIters = 0
	p.draw = stage{}
	p.period = stage{}
	p.core, p.convert, p.audio, p.capture, p.upload, p.present, p.input = stage{}, stage{}, stage{}, stage{}, stage{}, stage{}, stage{}
	p.buckets = [5]int64{}
	p.frames = 0
	p.updates, p.draws = 0, 0
	p.presents, p.presentForce = 0, 0
	p.started = time.Now()
}

// now returns the start time for a timed stage, or the zero time when profiling is off. Callers subtract with time.Since, which costs nothing measurable when the stage is not recorded.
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

// tick closes out one Update/Draw cycle: it records the frame period and resets the per-cycle clock used by Draw.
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
