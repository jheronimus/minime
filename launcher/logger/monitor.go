package logger

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	// sampleWindow is how many 1 Hz system samples the history ring retains:
	// one hour of monitor output.
	sampleWindow = 3600
	// stageWindow caps each stage's duration ring. At 60 fps it covers about
	// a minute of emulation, the horizon Dump's percentiles are read over.
	stageWindow = 4096
)

// sysSample is one second of machine state.
type sysSample struct {
	fps        float64
	cpu        float64 // process CPU time, all threads, as % of one core
	gpu        float64 // GPU busy %, -1 when the driver exposes none
	gpuMem     float64 // resident GPU memory, MB; -1 when the driver reports none
	mem        float64 // system memory used, %
	rss        float64 // this process's resident set, MB
	read       float64 // bytes read/s; process, or whole disk without /proc/self/io
	write      float64 // bytes written/s; same source as read
	thr        int     // threads in this process; cores are .so's, so this counts them
	load       float64 // 1-minute system load average
	cpuTotal   time.Duration
	readTotal  int64
	writeTotal int64
}

// stageRing keeps the last stageWindow durations of one stage for percentiles
// plus the current one-second window's aggregates for the live line.
type stageRing struct {
	samples []uint32 // microseconds
	head    int
	count   int

	total time.Duration
	max   time.Duration
	calls int
}

func (r *stageRing) push(us uint32) {
	r.samples[r.head] = us
	r.head = (r.head + 1) % len(r.samples)
	if r.count < len(r.samples) {
		r.count++
	}
}

// stageWin is one stage's aggregate for the window being printed.
type stageWin struct {
	name string
	avg  time.Duration
	max  time.Duration
}

// Monitor samples the machine once a second and reports one line, so a
// slowdown can be attributed to a resource (cpu/gpu/mem/io) and a domain (the
// activity tags) without a debugger. It keeps an hour of samples so Dump can
// answer "when" after the fact. Everything is inert unless MINIME_PROFILE is
// set; the zero Monitor is safe to use regardless.
type Monitor struct {
	enabled bool

	fpsBits atomic.Uint64 // math.Float64bits of the last reported FPS

	mu        sync.Mutex
	acts      map[string]int
	stages    map[string]*stageRing
	samples   []sysSample
	head      int
	count     int
	prevCPU   time.Duration
	prevAt    time.Time
	prevRead  int64
	prevWrite int64
	engPrev   map[string]int64 // GPU engine ns totals at the previous tick

	profOnce sync.Once
	profPath string // panfrost profiling sysfs node, "" when absent
	profOrig string // its value before we touched it

	done     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// NewMonitor returns a monitor that samples only when MINIME_PROFILE is set,
// which keeps a normal run free of clock reads and /proc scans.
func NewMonitor() *Monitor {
	m := &Monitor{done: make(chan struct{})}
	if os.Getenv("MINIME_PROFILE") == "" {
		return m
	}
	m.enabled = true
	m.acts = make(map[string]int)
	m.stages = make(map[string]*stageRing)
	m.samples = make([]sysSample, sampleWindow)
	m.prevAt = time.Now()
	m.prevCPU = processCPUTime()
	// Prime the I/O baselines so the first sample's rate isn't the whole
	// cumulative counter since boot.
	if r, w, ok := ioTotals(); ok {
		m.prevRead, m.prevWrite = r, w
	}
	return m
}

// Start launches the one-second sampler and enables Panfrost job profiling so
// fdinfo reports engine busy time. Profiling costs a little power, which is
// why it is tied to MINIME_PROFILE and restored on Stop. It runs until Stop
// or process exit.
func (m *Monitor) Start() {
	if m == nil || !m.enabled {
		return
	}
	m.setProfiling(true)
	m.wg.Go(func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-m.done:
				return
			case <-t.C:
				m.tick()
			}
		}
	})
}

// Stop ends the sampler and waits for it. Dump stays usable afterwards.
func (m *Monitor) Stop() {
	if m == nil || !m.enabled {
		return
	}
	m.stopOnce.Do(func() { close(m.done) })
	m.wg.Wait()
	m.setProfiling(false)
}

// FPS records the frame rate the caller considers current — the emulated
// rate during a session, the draw rate otherwise. Called once per drawn
// frame; a single atomic store.
func (m *Monitor) FPS(v float64) {
	if m == nil || !m.enabled {
		return
	}
	m.fpsBits.Store(math.Float64bits(v))
}

// Hold marks tag as active until the returned func runs. Nested holds of the
// same tag count, so a tag disappears only when its last holder releases, and
// the release is safe to call twice. Tags are free-form domain names
// ("game", "scrape", "update"); the monitor prints the sorted set each second.
func (m *Monitor) Hold(tag string) func() {
	if m == nil || !m.enabled {
		return func() {}
	}
	m.mu.Lock()
	m.acts[tag]++
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.acts[tag] <= 1 {
				delete(m.acts, tag)
			} else {
				m.acts[tag]--
			}
		})
	}
}

// Span is a bracketed stage measurement returned by Begin.
type Span struct {
	m     *Monitor
	name  string
	start time.Time
}

// Begin starts timing stage name; End folds the elapsed time into the stage's
// window statistics and duration ring. A disabled monitor returns a zero Span
// whose End is a no-op, so callers never check.
func (m *Monitor) Begin(name string) Span {
	if m == nil || !m.enabled {
		return Span{}
	}
	return Span{m: m, name: name, start: time.Now()}
}

// End records the span's duration.
func (s Span) End() {
	if s.m == nil {
		return
	}
	s.m.recordStage(s.name, time.Since(s.start))
}

func (m *Monitor) recordStage(name string, d time.Duration) {
	us := uint64(d) / uint64(time.Microsecond)
	if us > math.MaxUint32 {
		us = math.MaxUint32
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.stages[name]
	if st == nil {
		st = &stageRing{samples: make([]uint32, stageWindow)}
		m.stages[name] = st
	}
	st.push(uint32(us))
	st.total += d
	st.calls++
	if d > st.max {
		st.max = d
	}
}

func (m *Monitor) tick() {
	now := time.Now()

	m.mu.Lock()
	prevCPU, prevAt, prevRead, prevWrite := m.prevCPU, m.prevAt, m.prevRead, m.prevWrite
	m.mu.Unlock()
	smp := m.readSystem(now, prevCPU, prevAt, prevRead, prevWrite)
	engNow, gpuMem := gpuStats()

	m.mu.Lock()
	m.prevCPU, m.prevAt = smp.cpuTotal, now
	m.prevRead, m.prevWrite = smp.readTotal, smp.writeTotal
	smp.gpu = engineBusy(m.engPrev, engNow, now.Sub(prevAt))
	m.engPrev = engNow
	if gpuMem >= 0 {
		smp.gpuMem = gpuMem
	}
	m.samples[m.head] = smp
	m.head = (m.head + 1) % len(m.samples)
	if m.count < len(m.samples) {
		m.count++
	}

	acts := make([]string, 0, len(m.acts))
	for tag := range m.acts {
		acts = append(acts, tag)
	}
	sort.Strings(acts)

	wins := make([]stageWin, 0, len(m.stages))
	for name, st := range m.stages {
		if st.calls == 0 {
			continue
		}
		wins = append(wins, stageWin{name: name, avg: st.total / time.Duration(st.calls), max: st.max})
		st.total, st.max, st.calls = 0, 0, 0
	}
	sort.Slice(wins, func(i, j int) bool { return wins[i].name < wins[j].name })
	m.mu.Unlock()

	fmt.Fprintln(os.Stderr, formatSample(smp, acts, wins))
}

// readSystem gathers one sample without holding the monitor lock: /proc and
// /sys reads can take a millisecond, and the emulation goroutine's End calls
// must not queue behind them.
func (m *Monitor) readSystem(now time.Time, prevCPU time.Duration, prevAt time.Time, prevRead, prevWrite int64) sysSample {
	smp := sysSample{gpu: -1, gpuMem: -1, thr: -1, fps: math.Float64frombits(m.fpsBits.Load())}
	smp.cpuTotal = processCPUTime()
	if d := now.Sub(prevAt); d > 0 {
		smp.cpu = 100 * float64(smp.cpuTotal-prevCPU) / float64(d)
	}
	if total, avail := memInfo(); total > 0 {
		smp.mem = 100 * float64(total-avail) / float64(total)
	}
	smp.rss = rssMB()
	if read, write, ok := ioTotals(); ok {
		smp.readTotal, smp.writeTotal = read, write
		if d := now.Sub(prevAt); d > 0 {
			smp.read = float64(read-prevRead) / d.Seconds()
			smp.write = float64(write-prevWrite) / d.Seconds()
		}
	}
	smp.thr = threadCount()
	smp.load = loadAverage()
	return smp
}

// setProfiling toggles Panfrost's job profiling, which gates the drm-engine-*
// fdinfo counters the GPU busy figure is computed from. The node's previous
// value is restored on Stop; a missing node or a failed write just leaves the
// gpu column empty.
func (m *Monitor) setProfiling(on bool) {
	m.profOnce.Do(func() {
		for _, pattern := range []string{
			"/sys/bus/platform/drivers/panfrost/*/profiling",
			"/sys/devices/platform/*/*.gpu/profiling",
		} {
			if paths, err := filepath.Glob(pattern); err == nil && len(paths) > 0 {
				m.profPath = paths[0]
				return
			}
		}
	})
	if m.profPath == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if on {
		if b, err := os.ReadFile(m.profPath); err == nil {
			m.profOrig = strings.TrimSpace(string(b))
		}
		_ = os.WriteFile(m.profPath, []byte("1\n"), 0o644)
	} else if m.profOrig != "" {
		_ = os.WriteFile(m.profPath, []byte(m.profOrig+"\n"), 0o644)
		m.profOrig = ""
	}
}

// gpuStats reads this process's DRM clients' fdinfo once per tick and returns
// two figures: engine busy nanoseconds by engine name (drm-engine-* lines,
// enabled by the profiling toggle) and resident GPU memory in MB
// (drm-resident-memory lines). Engines and memory are per client, so a client
// holding several fds (primary + render nodes) that each report the same
// totals is deduplicated per drm-client-id taking the max. Only DRM fds are
// read — found via /proc/self/fd symlinks — because scanning every fdinfo
// file each second was itself a measurable idle CPU cost. Returns nil, -1
// when the process holds no DRM client or the driver reports nothing.
func gpuStats() (map[string]int64, float64) {
	fds := drmFDs()
	if len(fds) == 0 {
		return nil, -1
	}
	perClient := make(map[string]map[string]int64)
	memKB := make(map[string]float64)
	for _, fd := range fds {
		data, err := os.ReadFile("/proc/self/fdinfo/" + strconv.Itoa(fd))
		if err != nil || !bytes.Contains(data, []byte("drm-driver:")) {
			continue
		}
		client := strconv.Itoa(fd)
		engines := make(map[string]int64)
		var resident float64
		for _, line := range strings.Split(string(data), "\n") {
			if name, ok := strings.CutPrefix(line, "drm-client-id:"); ok {
				if id := strings.TrimSpace(name); id != "" {
					client = id
				}
				continue
			}
			if name, ok := strings.CutPrefix(line, "drm-engine-"); ok {
				fields := strings.Fields(name)
				if len(fields) < 2 || !strings.HasSuffix(fields[0], ":") {
					continue
				}
				if v, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					engines[strings.TrimSuffix(fields[0], ":")] = v
				}
				continue
			}
			if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "drm-resident-memory:" {
				if v, err := strconv.ParseFloat(fields[1], 64); err == nil {
					resident = v
				}
			}
		}
		if len(engines) == 0 && resident == 0 {
			continue
		}
		m := perClient[client]
		if m == nil {
			m = make(map[string]int64)
			perClient[client] = m
		}
		for engine, v := range engines {
			if v > m[engine] {
				m[engine] = v
			}
		}
		if resident > memKB[client] {
			memKB[client] = resident
		}
	}
	if len(perClient) == 0 {
		return nil, -1
	}
	totals := make(map[string]int64)
	var kb float64
	foundMem := false
	for client, engines := range perClient {
		for engine, v := range engines {
			totals[engine] += v
		}
		if v := memKB[client]; v > 0 {
			kb += v
			foundMem = true
		}
	}
	if !foundMem {
		return totals, -1
	}
	return totals, kb / 1024
}

// drmFDs returns the fd numbers of this process's open DRM devices, found by
// following /proc/self/fd symlinks — much cheaper per tick than reading every
// fdinfo file to discover which ones are DRM.
func drmFDs() []int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return nil
	}
	var fds []int
	for _, e := range entries {
		target, err := os.Readlink("/proc/self/fd/" + e.Name())
		if err != nil || !strings.Contains(target, "/dri/") {
			continue
		}
		if fd, err := strconv.Atoi(e.Name()); err == nil {
			fds = append(fds, fd)
		}
	}
	return fds
}

// engineBusy converts engine-ns deltas into a busy percentage: the busiest
// engine's share of the window, clamped to 100. Engines overlap, so their sum
// can exceed the wall clock; the max is the honest single number. -1 when
// either side has no counters (profiling off, or the first tick).
func engineBusy(prev, now map[string]int64, dt time.Duration) float64 {
	if prev == nil || now == nil || dt <= 0 {
		return -1
	}
	busy := -1.0
	for name, total := range now {
		d := float64(total - prev[name])
		if d < 0 {
			continue // counter reset
		}
		if pct := 100 * d / float64(dt); pct > busy {
			busy = pct
		}
	}
	if busy < 0 {
		return -1
	}
	return min(busy, 100)
}

// Dump writes a percentile summary of the retained history to the log. The
// per-second lines remain the raw record; this is the "when did it hurt"
// answer, called once at shutdown.
func (m *Monitor) Dump() {
	if m == nil || !m.enabled {
		return
	}
	m.mu.Lock()
	samples := make([]sysSample, 0, m.count)
	for i := 0; i < m.count; i++ {
		samples = append(samples, m.samples[(m.head-m.count+i+len(m.samples))%len(m.samples)])
	}
	stages := make(map[string][]uint32, len(m.stages))
	for name, st := range m.stages {
		vals := make([]uint32, st.count)
		for i := 0; i < st.count; i++ {
			vals[i] = st.samples[(st.head-st.count+i+len(st.samples))%len(st.samples)]
		}
		stages[name] = vals
	}
	m.mu.Unlock()

	fmt.Fprintf(os.Stderr, "profile-summary samples=%d\n", len(samples))
	metric := func(name string, pick func(sysSample) float64) {
		vals := make([]float64, 0, len(samples))
		for _, s := range samples {
			if v := pick(s); v >= 0 {
				vals = append(vals, v)
			}
		}
		if len(vals) == 0 {
			return
		}
		sort.Float64s(vals)
		fmt.Fprintf(os.Stderr, "  %-8s min=%.1f avg=%.1f p50=%.1f p95=%.1f p99=%.1f max=%.1f\n",
			name, vals[0], mean(vals), percentile(vals, 0.50), percentile(vals, 0.95), percentile(vals, 0.99), vals[len(vals)-1])
	}
	metric("fps", func(s sysSample) float64 { return s.fps })
	metric("cpu%", func(s sysSample) float64 { return s.cpu })
	metric("gpu%", func(s sysSample) float64 { return s.gpu })
	metric("gpumemMB", func(s sysSample) float64 { return s.gpuMem })
	metric("mem%", func(s sysSample) float64 { return s.mem })
	metric("rssMB", func(s sysSample) float64 { return s.rss })
	metric("readBps", func(s sysSample) float64 { return s.read })
	metric("writeBps", func(s sysSample) float64 { return s.write })
	metric("load", func(s sysSample) float64 { return s.load })
	metric("thr", func(s sysSample) float64 { return float64(s.thr) })

	names := make([]string, 0, len(stages))
	for name := range stages {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		vals := make([]float64, len(stages[name]))
		for i, us := range stages[name] {
			vals[i] = float64(us) / 1000 // µs → ms
		}
		if len(vals) == 0 {
			continue
		}
		sort.Float64s(vals)
		fmt.Fprintf(os.Stderr, "  stage %-10s n=%d avg=%.1fms p50=%.1f p95=%.1f p99=%.1f max=%.1f\n",
			name, len(vals), mean(vals), percentile(vals, 0.50), percentile(vals, 0.95), percentile(vals, 0.99), vals[len(vals)-1])
	}
}

func formatSample(s sysSample, acts []string, wins []stageWin) string {
	var b strings.Builder
	b.WriteString("profile")
	act := "-"
	if len(acts) > 0 {
		act = strings.Join(acts, "+")
	}
	fmt.Fprintf(&b, " act=%s fps=%.1f cpu=%.0f%%", act, s.fps, s.cpu)
	if s.gpu >= 0 {
		fmt.Fprintf(&b, " gpu=%.0f%%", s.gpu)
	}
	if s.gpuMem >= 0 {
		fmt.Fprintf(&b, " gpumem=%dMB", int(s.gpuMem+0.5))
	}
	fmt.Fprintf(&b, " mem=%.0f%%", s.mem)
	if s.rss >= 0 {
		fmt.Fprintf(&b, " rss=%dMB", int(s.rss+0.5))
	}
	fmt.Fprintf(&b, " read=%s/s write=%s/s", humanBytes(s.read), humanBytes(s.write))
	if s.thr >= 0 {
		fmt.Fprintf(&b, " thr=%d", s.thr)
	}
	fmt.Fprintf(&b, " load=%.2f", s.load)
	for _, w := range wins {
		fmt.Fprintf(&b, " %s=%s(%s)", w.name, w.avg.Round(100*time.Microsecond), w.max.Round(100*time.Microsecond))
	}
	return b.String()
}

// --- system probes: all stdlib, all degrade to "absent" on kernels without them ---

// processCPUTime returns the process's user+system time across all threads,
// read straight from getrusage so the core's C threads count too.
func processCPUTime() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// memInfo returns total and available memory in kB from /proc/meminfo.
func memInfo() (total, avail int64) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		v, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total = v
		case "MemAvailable:":
			avail = v
		}
	}
	return total, avail
}

// rssMB returns this process's resident set size in MB.
func rssMB() float64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
				return kb / 1024
			}
		}
	}
	return -1
}

// ioTotals returns cumulative bytes read and written, preferring per-process
// accounting and falling back to whole-disk counters on kernels without
// CONFIG_TASK_IO_ACCOUNTING — the next best answer on a single-purpose device.
func ioTotals() (read, write int64, ok bool) {
	if r, w, ok := ioCounters(); ok {
		return r, w, true
	}
	return diskSectors()
}

// ioCounters returns cumulative bytes read and written by this process.
func ioCounters() (read, write int64, ok bool) {
	data, err := os.ReadFile("/proc/self/io")
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		v, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "rchar:":
			read = v
		case "wchar:":
			write = v
		}
	}
	return read, write, true
}

// diskSectors returns cumulative bytes read and written across real block
// devices, the fallback when /proc/self/io is absent. Sectors are 512 bytes.
func diskSectors() (read, write int64, ok bool) {
	data, err := os.ReadFile("/proc/diskstats")
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		name := fields[2]
		if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "ram") || strings.HasPrefix(name, "zram") {
			continue
		}
		r, err1 := strconv.ParseInt(fields[5], 10, 64)
		w, err2 := strconv.ParseInt(fields[9], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		read += r * 512
		write += w * 512
	}
	return read, write, true
}

// threadCount counts this process's threads; cores run in-process as .so's,
// so this is the honest "processes inside minime" figure.
func threadCount() int {
	entries, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return -1
	}
	return len(entries)
}

// loadAverage returns the 1-minute system load average.
func loadAverage() float64 {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return -1
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return -1
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return -1
	}
	return v
}

func humanBytes(v float64) string {
	switch {
	case v >= 1<<20:
		return fmt.Sprintf("%.1fMB", v/(1<<20))
	case v >= 1<<10:
		return fmt.Sprintf("%.0fKB", v/(1<<10))
	default:
		return fmt.Sprintf("%.0fB", v)
	}
}

func mean(vals []float64) float64 {
	var sum float64
	for _, v := range vals {
		sum += v
	}
	return sum / float64(len(vals))
}

// percentile returns the nearest-rank value at quantile q of sorted vals.
func percentile(vals []float64, q float64) float64 {
	return vals[int(q*float64(len(vals)-1))]
}
