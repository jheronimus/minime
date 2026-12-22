// power.go owns the power domain: the battery gauge, the backlight, hardware suspend, the lid sleep policy and the low-battery shutdown sequence.
package platform

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// BatteryState reports current battery capacity and charging status.
type BatteryState struct {
	Percent  int  // 0-100, or -1 if unavailable
	Charging bool // true if on AC mains or USB power
}

// PowerDeps carries the narrow outputs power needs from the app: power owns
// when, the app owns how. Every field is optional; a nil hook is skipped.
type PowerDeps struct {
	// Settings persists brightness changes and restores the saved level.
	Settings *SettingsStore
	// HDMIActive reports that the TV, not the panel, is the display.
	HDMIActive func() bool
	// OnMain runs fn on the launcher's main goroutine.
	OnMain func(func())
	// FrozenPlayback runs fn with session audio paused.
	FrozenPlayback func(func())
	// BankState banks the running session before a power-off and returns the
	// OSD subtitle describing the outcome.
	BankState func() string
	// Notify shows an OSD notice.
	Notify func(Notice)
	// PowerOffRequest starts the graceful shutdown path.
	PowerOffRequest func()
}

// IdleTimers are the Power page's idle limits. Zero means that timer is off.
type IdleTimers struct {
	Sleep    time.Duration // suspend after this much idle
	Shutdown time.Duration // power off after this much idle, or this long asleep
}

// idleLimit returns the first timer that can fire, and its limit. A shutdown
// limit of zero means no idle timer is armed at all.
func (t IdleTimers) idleLimit() (time.Duration, bool) {
	switch {
	case t.Shutdown <= 0:
		return 0, false
	case t.Sleep > 0 && t.Sleep < t.Shutdown:
		return t.Sleep, true
	default:
		return t.Shutdown, true
	}
}

// Power holds the power domain's entire mutable state and runs the battery
// loop.
type Power struct {
	mu            sync.RWMutex
	battery       BatteryState
	brightness    int
	maxBrightness int
	backlightPath string

	deps PowerDeps

	stopCh    chan struct{}
	closeOnce sync.Once

	// batteryWarned logs the gauge/voltage mismatch once.
	batteryWarned bool
	// lowBatteryAt holds the unix-nano deadline of the active low-battery
	// power-off: nonzero from the moment the notice shows until the power-off
	// request fires. The frame loop gates on it so nothing overwrites the
	// message or races the save. It is atomic because the loop writes it
	// while Update and Draw read it.
	lowBatteryAt atomic.Int64

	// idleAt is the unix-nano deadline of the armed auto-sleep or auto-shutdown;
	// 0 when no idle timer is armed. lastActivity is the unix-nano stamp of the
	// most recent input. Both are atomic because the loop reads them while the
	// shell stamps every input frame.
	idleAt       atomic.Int64
	lastActivity atomic.Int64
}

// NewPower probes the battery and backlight, restores the persisted brightness, and starts the battery loop.
func NewPower(deps PowerDeps) *Power {
	p := &Power{
		battery:       BatteryState{Percent: 100, Charging: true},
		brightness:    10,
		maxBrightness: 10,
		deps:          deps,
		stopCh:        make(chan struct{}),
	}

	// Probe before restoring: the backlight's own level and maximum are what
	// the saved level has to be clamped against, and probing after the restore
	// would overwrite it with whatever the kernel happens to report.
	p.battery.Percent = -1
	p.probeBacklight()
	p.probeBattery()
	if deps.Settings != nil {
		if b := deps.Settings.Snapshot().Brightness; b != nil {
			_ = p.SetBrightness(*b)
		}
	}

	go p.loop()
	return p
}

// Close stops the battery loop.
func (p *Power) Close() {
	p.closeOnce.Do(func() { close(p.stopCh) })
}

// Battery returns the current battery state.
func (p *Power) Battery() BatteryState {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.battery
}

// ShuttingDown reports that the low-battery power-off is counting down and the frame loop should hold still until it fires.
func (p *Power) ShuttingDown() bool {
	return p.lowBatteryAt.Load() != 0
}

// --- Backlight ---

// Brightness returns the current backlight level.
func (p *Power) Brightness() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.brightness
}

// MaxBrightness returns the panel's maximum backlight level.
func (p *Power) MaxBrightness() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.maxBrightness
}

// SetBrightness sets the display backlight level and persists it.
func (p *Power) SetBrightness(val int) error {
	p.mu.Lock()
	if p.maxBrightness > 0 && val > p.maxBrightness {
		val = p.maxBrightness
	}
	if val < 1 {
		val = 1
	}
	p.brightness = val
	path := p.backlightPath
	p.mu.Unlock()

	if p.deps.Settings != nil {
		v := val
		_ = p.deps.Settings.Update(func(s *Settings) {
			s.Brightness = new(v)
		})
	}

	if path == "" {
		return nil
	}
	return os.WriteFile(path, []byte(strconv.Itoa(val)+"\n"), 0644)
}

// SetPanelOn switches the panel backlight fully off or back to the user's level
// without changing the saved brightness. The display domain calls it when a TV
// output takes over: a blanked connector with a lit backlight shows white, not
// black. The stored level is restored, so unplugging HDMI brings the panel back
// where the user left it.
func (p *Power) SetPanelOn(on bool) {
	p.mu.RLock()
	path, level := p.backlightPath, p.brightness
	p.mu.RUnlock()
	if path == "" {
		return
	}
	if !on {
		level = 0
	}
	_ = os.WriteFile(path, []byte(strconv.Itoa(level)+"\n"), 0644)
}

// The idle limits Power saving arms: a sleep, then a window asleep before the
// device powers off.
const (
	SleepAfter    = 5 * time.Minute
	ShutdownAfter = 30 * time.Minute
)

// IdleTimers returns the idle limits Power saving arms, or none when the
// setting or the store is absent.
func (p *Power) IdleTimers() IdleTimers {
	if p.deps.Settings == nil {
		return IdleTimers{}
	}
	cfg := p.deps.Settings.Snapshot().Power
	if !cfg.SavesPower() {
		return IdleTimers{}
	}
	// On a TV the timers are ignored by default. The handheld is across the
	// room from the player, and nothing over HDMI wakes it or turns it back
	// on: sleeping or powering off means getting up to press the button.
	if cfg.IgnoreOnHDMI() && p.deps.HDMIActive != nil && p.deps.HDMIActive() {
		return IdleTimers{}
	}
	return IdleTimers{Sleep: SleepAfter, Shutdown: ShutdownAfter}
}

// AdjustBrightness steps the display backlight by 10% and shows the brightness pill.
func (p *Power) AdjustBrightness(increase bool) {
	p.mu.RLock()
	cur := p.brightness
	maxB := p.maxBrightness
	p.mu.RUnlock()

	step := max(1, maxB/10)
	target := cur + step
	if !increase {
		target = cur - step
	}
	_ = p.SetBrightness(target)
	// Only a move that actually changed the level shows the pill, so holding
	// the key at either end of the range does not flash an unchanged value.
	if got := p.Brightness(); got != cur && p.deps.Notify != nil {
		p.deps.Notify(Hardware(IconSun, "Brightness", got, p.MaxBrightness()))
	}
}

// backlightGlob is the sysfs pattern for backlight devices; a var so tests can
// point it at a fake device tree.
var backlightGlob = "/sys/class/backlight/*"

// --- GPU clock ---

// gpuDevfreqGlob matches the GPU's devfreq device; a var so tests can point it
// at a fake device tree.
var gpuDevfreqGlob = "/sys/class/devfreq/*.gpu"

// gpuClock remembers the governors a held clock replaced, so releasing it puts
// back what was there instead of guessing at a default.
var gpuClock struct {
	mu      sync.Mutex
	held    bool
	restore map[string]string // governor path -> governor to restore
}

// HeldGPUClock pins the GPU at its maximum frequency for the duration of a
// session and restores the previous governor afterwards. It is not reference
// counted: the launcher runs one session at a time.
//
// Why pin rather than let devfreq decide: the only governor a Panfrost GPU
// offers is simple_ondemand, which samples busy time over a 50 ms window and
// scales from the floor frequency upwards. Emulation is a burst of draws per
// frame with the GPU idle between them, so the sample reads as idle and the
// clock only rises after a frame that already needed it. That keeps the GPU on
// a tile-setup-rate limit for the frames that matter.
func HeldGPUClock(on bool) {
	gpuClock.mu.Lock()
	defer gpuClock.mu.Unlock()

	dirs, _ := filepath.Glob(gpuDevfreqGlob)
	switch {
	case on && !gpuClock.held:
		gpuClock.restore = make(map[string]string, len(dirs))
		for _, dir := range dirs {
			path := filepath.Join(dir, "governor")
			prev, err := ReadTrimmed(path)
			if err != nil {
				continue
			}
			if err := os.WriteFile(path, []byte("performance\n"), 0644); err != nil {
				fmt.Fprintf(os.Stderr, "gpu clock: pin %s: %v\n", dir, err)
				continue
			}
			gpuClock.restore[path] = prev
		}
		gpuClock.held = len(gpuClock.restore) > 0
	case !on && gpuClock.held:
		for path, prev := range gpuClock.restore {
			if err := os.WriteFile(path, []byte(prev+"\n"), 0644); err != nil {
				fmt.Fprintf(os.Stderr, "gpu clock: restore %s: %v\n", path, err)
			}
		}
		gpuClock.restore = nil
		gpuClock.held = false
	}
}

// probeBacklight discovers the backlight device. The chosen path is fixed during initialization and immutable afterwards, so SetBrightness may read it under the state mutex alone.
func (p *Power) probeBacklight() {
	entries, err := filepath.Glob(backlightGlob)
	if err != nil || len(entries) == 0 {
		return
	}

	dir := entries[0]
	p.backlightPath = filepath.Join(dir, "brightness")

	if maxStr, err := ReadTrimmed(filepath.Join(dir, "max_brightness")); err == nil {
		if val, err := strconv.Atoi(maxStr); err == nil && val > 0 {
			p.mu.Lock()
			p.maxBrightness = val
			p.mu.Unlock()
		}
	}

	if curStr, err := ReadTrimmed(p.backlightPath); err == nil {
		if val, err := strconv.Atoi(curStr); err == nil && val > 0 {
			p.mu.Lock()
			p.brightness = val
			p.mu.Unlock()
		}
	}
}

// --- Idle timers ---

// TouchActivity stamps one frame of input. The idle timer starts counting from
// the last stamp, so the countdown restarts on any press, release or stick move.
func (p *Power) TouchActivity() { p.lastActivity.Store(time.Now().UnixNano()) }

// tickIdle arms the idle timer for the current settings and fires suspend or
// power-off once the limit has passed without input. It runs from the battery
// loop; its work is two clock reads on the common path.
func (p *Power) tickIdle() {
	timers := p.IdleTimers()
	limit, armed := timers.idleLimit()
	if !armed {
		p.idleAt.Store(0)
		return
	}
	if p.lastActivity.Load() == 0 {
		p.TouchActivity()
	}
	deadline := p.lastActivity.Load() + int64(limit)
	p.idleAt.Store(deadline)
	if time.Now().UnixNano() < deadline {
		return
	}
	// A zero stamp means the timer fired; the next input re-arms it after the
	// device wakes or the power-off request has been raised.
	p.idleAt.Store(0)
	p.lastActivity.Store(0)

	// The first limit to expire wins: a sleep shorter than the shutdown sleeps,
	// otherwise the device powers off.
	if timers.Sleep > 0 && limit < timers.Shutdown {
		p.Sleep()
		return
	}
	p.powerOff("Idle")
}

// powerOff banks the running session and raises the graceful shutdown, with an
// OSD notice titled title explaining who asked for it.
func (p *Power) powerOff(title string) {
	if p.deps.OnMain != nil {
		p.deps.OnMain(func() {
			subtitle := "Powering off..."
			if p.deps.BankState != nil {
				subtitle = p.deps.BankState()
			}
			if p.deps.Notify != nil {
				p.deps.Notify(Notice{Title: title, Subtitle: subtitle, Placement: PlacementTopCenter})
			}
		})
	}
	if p.deps.PowerOffRequest != nil {
		p.deps.PowerOffRequest()
	}
}

// --- Suspend and the lid ---

// Suspend is the sleep the user asked for: the power key or the lid. Manual
// sleep arms the shutdown window only when Power off after any sleep is on.
func (p *Power) Suspend() { p.sleep(false) }

// Sleep is the sleep the idle timer asked for, which always carries the
// shutdown window the Power page configured.
func (p *Power) Sleep() { p.sleep(true) }

// sleep suspends the device and, when a shutdown window is configured, lets it
// power off once that much time has passed asleep.
//
// The window is armed on the SoC RTC rather than timed here: suspend freezes the
// process until something wakes the device, so a shutdown that fires while only
// an alarm is watching can only happen if the device wakes itself. The arm is
// therefore a wake alarm, and the power-off runs on resume.
func (p *Power) sleep(auto bool) {
	window := p.IdleTimers().Shutdown
	if !auto && p.deps.Settings != nil && !p.deps.Settings.Snapshot().Power.Strict() {
		// The user asked for this sleep, so there is nothing to rescue them
		// from: leave the device asleep until they come back to it.
		window = 0
	}
	if window > 0 {
		if err := armWakeAlarm(window); err != nil {
			fmt.Fprintf(os.Stderr, "power: arm wake alarm: %v\n", err)
			window = 0
		}
	}

	if p.deps.FrozenPlayback != nil {
		p.deps.FrozenPlayback(p.suspendHW)
	} else {
		p.suspendHW()
	}

	if window <= 0 {
		return
	}
	// Back from suspend. An alarm still armed means a button or the lid woke the
	// device early, and the alarm goes with the sleep it belonged to. A spent
	// alarm is the one that woke it, so the window has elapsed.
	if wakeAlarmPending() {
		clearWakeAlarm()
		return
	}
	p.powerOff("Sleeping")
}

// armWakeAlarm points the SoC RTC at now+window. It is a var so tests can
// substitute a fake clock and filesystem.
var armWakeAlarm = func(window time.Duration) error {
	base, err := os.ReadFile(wakeAlarmPath + "since_epoch")
	if err != nil {
		return err
	}
	epoch, err := strconv.ParseInt(strings.TrimSpace(string(base)), 10, 64)
	if err != nil {
		return err
	}
	target := epoch + int64(window/time.Second)
	return os.WriteFile(wakeAlarmPath+"wakealarm", fmt.Appendf(nil, "%d\n", target), 0644)
}

// wakeAlarmPending reports whether an alarm is still armed, i.e. nothing fired.
var wakeAlarmPending = func() bool {
	data, err := os.ReadFile(wakeAlarmPath + "wakealarm")
	return err == nil && strings.TrimSpace(string(data)) != ""
}

var clearWakeAlarm = func() { _ = os.WriteFile(wakeAlarmPath+"wakealarm", []byte("0\n"), 0644) }

// wakeAlarmPath is the SoC RTC's sysfs directory: the only clock on the board
// that keeps running in suspend. It disagrees with system time, so the alarm is
// armed against the RTC's own epoch.
var wakeAlarmPath = "/sys/class/rtc/rtc1/"

// suspendHW triggers kernel suspend-to-RAM or suspend-to-idle.
func (p *Power) suspendHW() {
	if err := os.WriteFile("/sys/power/state", []byte("mem\n"), 0644); err == nil {
		return
	}
	_ = os.WriteFile("/sys/power/state", []byte("freeze\n"), 0644)
}

// LidClosed applies the sleep policy for a lid transition: a closed lid means sleep only when the handheld screen is still the display; on HDMI the device keeps running on the TV.
func (p *Power) LidClosed(closed bool) {
	if closed && (p.deps.HDMIActive == nil || !p.deps.HDMIActive()) {
		p.Suspend()
	}
}

// --- Battery ---

// probeBattery reads the power supplies and reconciles the gauge with the cell voltage.
func (p *Power) probeBattery() {
	supplies, err := filepath.Glob("/sys/class/power_supply/*")
	if err != nil || len(supplies) == 0 {
		return
	}

	capacity := -1
	voltageUV := -1
	charging := false

	for _, supply := range supplies {
		typ, _ := ReadTrimmed(filepath.Join(supply, "type"))
		if typ == "Battery" {
			if capStr, err := ReadTrimmed(filepath.Join(supply, "capacity")); err == nil {
				if val, err := strconv.Atoi(capStr); err == nil && val >= 0 && val <= 100 {
					capacity = val
				}
			}
			if vStr, err := ReadTrimmed(filepath.Join(supply, "voltage_now")); err == nil {
				if val, err := strconv.Atoi(vStr); err == nil && val > 0 {
					voltageUV = val
				}
			}
			if status, err := ReadTrimmed(filepath.Join(supply, "status")); err == nil {
				if status == "Charging" || status == "Full" {
					charging = true
				}
			}
		}
		if typ == "Mains" || typ == "USB" {
			if online, err := ReadTrimmed(filepath.Join(supply, "online")); err == nil && online == "1" {
				charging = true
			}
		}
	}

	// The AXP717 gauge (H700 boards) is register-based and reports a stale
	// capacity when its boot-time OCV sampling never ran. Cross-check against
	// the cell voltage: a near-empty reading on a healthy cell is a gauge
	// misread, so derive the percent from the voltage instead. Under load the
	// voltage sags, which keeps this override conservative; a genuinely empty
	// battery stays reported as empty.
	if voltageUV > 0 && capacity >= 0 && capacity <= 5 {
		if pct := liionPercent(voltageUV); pct > capacity {
			if !p.batteryWarned {
				p.batteryWarned = true
				fmt.Fprintf(os.Stderr, "battery: capacity %d%% inconsistent with %.2fV, using voltage estimate %d%%\n",
					capacity, float64(voltageUV)/1e6, pct)
			}
			capacity = pct
		}
	} else if capacity < 0 && voltageUV > 0 {
		capacity = liionPercent(voltageUV)
	}

	p.mu.Lock()
	p.battery.Percent = capacity
	p.battery.Charging = charging
	p.mu.Unlock()
}

// liionPercent maps a single-cell Li-ion voltage to a conservative charge percent (empty ≈ 3.3V, full ≈ 4.2V). The low end is deliberately pessimistic so low-battery shutdown still triggers in time.
func liionPercent(uv int) int {
	switch mv := uv / 1000; {
	case mv >= 4100:
		return 100
	case mv >= 4020:
		return 90
	case mv >= 3950:
		return 80
	case mv >= 3900:
		return 70
	case mv >= 3850:
		return 60
	case mv >= 3800:
		return 50
	case mv >= 3750:
		return 40
	case mv >= 3700:
		return 30
	case mv >= 3650:
		return 20
	case mv >= 3550:
		return 10
	case mv >= 3450:
		return 5
	default:
		return 1
	}
}

// RebootDevice is the power-layer reboot primitive, also used by the CLI update path before the launcher UI exists.
func RebootDevice() {
	_ = exec.Command("reboot").Run()
}

// PoweroffDevice is the power-layer power-off primitive.
func PoweroffDevice() {
	_ = exec.Command("poweroff").Run()
}

// loop refreshes the battery and runs the low-battery shutdown sequence.
func (p *Power) loop() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.probeBattery()
			p.checkLowBattery()
			p.tickIdle()
		}
	}
}

// lowBatteryDeadline is how long the low-battery message stays readable
// before the power-off request fires. It is a var so tests can shrink it.
var lowBatteryDeadline = 4 * time.Second

// checkLowBattery arms the low-battery countdown on a critically empty cell and fires the power-off request when the deadline passes. The notice and the session save run through OnMain so the save never races the emulation goroutine; the countdown itself sleeps on the loop goroutine so the power-off lands on time.
func (p *Power) checkLowBattery() {
	if p.lowBatteryAt.Load() != 0 {
		return // countdown already armed; its sleeper fires the request
	}

	bat := p.Battery()
	if bat.Charging || bat.Percent < 0 || bat.Percent > 1 {
		return
	}

	armed := time.Now().Add(lowBatteryDeadline).UnixNano()
	if !p.lowBatteryAt.CompareAndSwap(0, armed) {
		return
	}
	if p.deps.OnMain != nil {
		p.deps.OnMain(func() {
			subtitle := "Powering off..."
			if p.deps.BankState != nil {
				subtitle = p.deps.BankState()
			}
			if p.deps.Notify != nil {
				p.deps.Notify(Notice{
					Title:     "Battery low",
					Subtitle:  subtitle,
					Placement: PlacementTopCenter,
					Duration:  lowBatteryDeadline,
				})
			}
		})
	}
	go p.fireLowBattery(armed)
}

// fireLowBattery waits out the countdown and requests the power-off, unless the countdown was rearmed in the meantime (then the new sleeper fires).
func (p *Power) fireLowBattery(armed int64) {
	time.Sleep(time.Until(time.Unix(0, armed)))
	if p.lowBatteryAt.CompareAndSwap(armed, 0) && p.deps.PowerOffRequest != nil {
		p.deps.PowerOffRequest()
	}
}

func ReadTrimmed(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}
