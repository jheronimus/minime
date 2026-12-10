package main

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The secondary card (TF2) is data only: Minime never boots from it and never
// executes anything stored on it. It lives at a second explicit root so every
// path that belongs to a game resolves against the card its ROM is on.
const (
	// defaultDataCardRoot is where the initramfs mounts the secondary card.
	defaultDataCardRoot = "/mnt/sdcard2"
	// dataCardLabel marks a FAT32 volume as a Minime data card. The boot card
	// keeps the "minime" label, so label probing tells the two apart.
	dataCardLabel = "roms"
)

// Card is one mounted Minime root: the boot card, or the optional data card.
type Card struct {
	Root   string
	Device string
	Data   bool
}

// RomsDir is the scanned ROM root of the card.
func (c Card) RomsDir() string { return filepath.Join(c.Root, "roms") }

// SaveDir holds savestates and screenshots for the card's games.
func (c Card) SaveDir() string { return filepath.Join(c.Root, "saves") }

// BiosDir holds BIOS files. Cores take a single system directory, so files
// from the data card are merged into the boot card's copy.
func (c Card) BiosDir() string { return filepath.Join(c.Root, "bios") }

// ConfigDir holds the settings replica.
func (c Card) ConfigDir() string { return filepath.Join(c.Root, ".minime", "config") }

// CheckDirs creates the card's directory layout: one roms folder per system
// plus bios, saves and screenshots.
func CheckDirs(root string) error {
	for _, sys := range Systems {
		if err := os.MkdirAll(filepath.Join(root, "roms", sys), 0755); err != nil {
			return fmt.Errorf("create roms/%s: %w", sys, err)
		}
	}
	for _, dir := range []string{"bios", "saves", "screenshots"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	return nil
}

// dataCardState is what the second slot currently holds.
type dataCardState int

const (
	dataCardAbsent dataCardState = iota
	dataCardMounted
	dataCardNeedsFormat
)

// CardManager probes the second SD slot, mounts and formats data cards, and
// owns the merged BIOS view handed to the cores. Cards are inserted and
// removed while the launcher runs, so the slot is polled rather than assumed.
type CardManager struct {
	mu sync.RWMutex
	// op serializes slot operations: the monitor probes on its own goroutine
	// while the UI may be formatting or mounting from a dialog.
	op     sync.Mutex
	system Card
	root   string // mount point of the secondary card
	data   *Card
	state  dataCardState
	device string // device in the second slot, mounted or awaiting a format

	lastProbe time.Time
	probing   atomic.Bool

	// Slot watch loop and its consumers, wired by main before Watch starts:
	// notify words the mount/removal toasts, onChange runs main's reactions on
	// the UI goroutine, polling suspends probing while a game or splash owns
	// the slot.
	polling   atomic.Bool
	notify    func(NoticeOptions)
	onChange  func(state dataCardState, device string)
	stopCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewCardManager returns a manager whose boot card is systemRoot.
func NewCardManager(systemRoot string) *CardManager {
	m := &CardManager{system: Card{Root: systemRoot}, root: defaultDataCardRoot, stopCh: make(chan struct{})}
	m.polling.Store(true)
	return m
}

// SetNotify wires the OSD hook for the slot toasts. It runs before Watch.
func (m *CardManager) SetNotify(f func(NoticeOptions)) { m.notify = f }

// SetOnChange wires the slot-transition consumer. It runs before Watch.
func (m *CardManager) SetOnChange(f func(state dataCardState, device string)) { m.onChange = f }

// SetPolling enables or disables slot probing. Main turns it off while a game
// or splash owns the cards, matching the policy that cards never mount or
// unmount under a running game.
func (m *CardManager) SetPolling(on bool) { m.polling.Store(on) }

// Watch polls the second slot once a second, words the mount/removal toasts
// and reports transitions to onChange. The first tick surfaces a card that was
// already mounted at boot, so the launcher offers its settings replica and
// shows the library without waiting for a hotplug event.
func (m *CardManager) Watch() {
	if runtime.GOOS != "linux" {
		return
	}
	m.wg.Go(m.watchLoop)
}

func (m *CardManager) watchLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	primed := false
	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
		}
		if !m.polling.Load() {
			continue
		}
		changed := m.Probe()
		state, device := m.State()
		if !primed {
			primed = true
			changed = state != dataCardAbsent
		}
		if !changed {
			continue
		}
		if m.notify != nil && state != dataCardNeedsFormat {
			n := NoticeOptions{Placement: noticeTopLeft}
			if state == dataCardMounted {
				n.Icon, n.Title, n.Subtitle = IconCheck, "SD Card Mounted", device
			} else {
				n.Title = "SD Card Removed"
			}
			m.notify(n)
		}
		if m.onChange != nil {
			m.onChange(state, device)
		}
	}
}

// Close stops the slot watch loop. Safe to call more than once.
func (m *CardManager) Close() error {
	m.closeOnce.Do(func() { close(m.stopCh) })
	m.wg.Wait()
	return nil
}

// Cards returns the mounted roots, boot card first.
func (m *CardManager) Cards() []Card {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Card{m.system}
	if m.data != nil {
		out = append(out, *m.data)
	}
	return out
}

// System returns the boot card.
func (m *CardManager) System() Card {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.system
}

// RomDirs lists the ROM roots to scan, boot card first.
func (m *CardManager) RomDirs() []string {
	cards := m.Cards()
	out := make([]string, 0, len(cards))
	for _, c := range cards {
		out = append(out, c.RomsDir())
	}
	return out
}

// State reports the second slot's state and the device in it.
func (m *CardManager) State() (dataCardState, string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.state, m.device
}

// DataCard returns the mounted data card, if any.
func (m *CardManager) DataCard() (Card, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.data == nil {
		return Card{}, false
	}
	return *m.data, true
}

// ProbeAsync schedules a slot probe off the caller's goroutine. Mounting a
// card or repairing its FAT can take seconds, and the monitor loop must keep
// servicing input and hotplug events meanwhile. A second request while a
// probe is already running is coalesced.
func (m *CardManager) ProbeAsync() {
	if !m.probing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer m.probing.Store(false)
		m.Probe()
	}()
}

// Probe re-reads the second slot and reports whether anything changed. It only
// stats block devices unless a card actually appeared or disappeared, so it is
// cheap enough for the update loop.
func (m *CardManager) Probe() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	m.op.Lock()
	defer m.op.Unlock()
	if time.Since(m.lastProbe) < 2*time.Second {
		return false
	}
	m.lastProbe = time.Now()

	m.mu.RLock()
	data := m.data
	state := m.state
	device := m.device
	m.mu.RUnlock()

	// Adopt a data card the initramfs already mounted at boot.
	if data == nil && isMountpoint(m.root) {
		if dev := mountSource(m.root); dev != "" && devicePresent(dev) {
			card := Card{Root: m.root, Device: dev, Data: true}
			_ = CheckDirs(card.Root)
			m.mu.Lock()
			m.data, m.state, m.device = &card, dataCardMounted, dev
			m.mergeBIOSLocked()
			m.mu.Unlock()
			return true
		}
	}

	if data != nil {
		if devicePresent(data.Device) {
			return false
		}
		// The card was pulled: drop the mount so nothing writes into a dead
		// device, and let the next scan hide its games.
		unmountDir(data.Root)
		m.mu.Lock()
		m.data, m.state, m.device = nil, dataCardAbsent, ""
		m.mergeBIOSLocked()
		m.mu.Unlock()
		return true
	}

	dev := secondSlotDevice(m.system.Root)
	if dev == "" {
		changed := state != dataCardAbsent
		m.mu.Lock()
		m.state, m.device = dataCardAbsent, ""
		m.mergeBIOSLocked()
		m.mu.Unlock()
		return changed
	}
	// Already asked about this card: wait for an answer instead of asking
	// again on every poll.
	if state == dataCardNeedsFormat && device == dev {
		return false
	}

	card, err := mountDataCard(dev, m.root)
	if err != nil {
		m.mu.Lock()
		m.state, m.device = dataCardNeedsFormat, dev
		m.mergeBIOSLocked()
		m.mu.Unlock()
		return true
	}
	m.mu.Lock()
	m.data, m.state, m.device = &card, dataCardMounted, dev
	m.mergeBIOSLocked()
	m.mu.Unlock()
	return true
}

// FormatPending erases the card in the second slot, recreates it as FAT32
// labelled "roms" with the standard directory layout, and mounts it. Every
// byte on the card is lost.
func (m *CardManager) FormatPending() error {
	m.op.Lock()
	defer m.op.Unlock()
	m.mu.RLock()
	dev := m.device
	m.mu.RUnlock()
	if dev == "" {
		return fmt.Errorf("no card in the second slot")
	}
	unmountDir(m.root)
	bin, err := exec.LookPath("mkfs.vfat")
	if err != nil {
		bin = "/sbin/mkfs.vfat"
	}
	out, err := exec.Command(bin, "-F", "32", "-n", dataCardLabel, dev).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mkfs.vfat %s: %w: %s", dev, err, strings.TrimSpace(string(out)))
	}
	card, err := mountDataCard(dev, m.root)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.data, m.state, m.device = &card, dataCardMounted, dev
	m.mergeBIOSLocked()
	m.mu.Unlock()
	return nil
}

// secondSlotDevice finds a card that is not the boot card: its first FAT
// partition, or the whole device when it carries no partition table.
func secondSlotDevice(systemRoot string) string {
	sysDev := mountSource(systemRoot)
	sysDisk := baseDisk(sysDev)
	var found []string
	matches, _ := filepath.Glob("/dev/mmcblk*p1")
	for _, dev := range matches {
		if dev == sysDev || !devicePresent(dev) {
			continue
		}
		found = append(found, dev)
	}
	if len(found) == 0 {
		disks, _ := filepath.Glob("/dev/mmcblk[0-9]")
		for _, dev := range disks {
			if dev == sysDisk || !devicePresent(dev) {
				continue
			}
			if parts, _ := filepath.Glob(dev + "p*"); len(parts) > 0 {
				continue // partitioned card, but no usable first partition
			}
			found = append(found, dev)
		}
	}
	if len(found) == 0 {
		return ""
	}
	sort.Strings(found)
	return found[0]
}

// baseDisk strips a partition suffix: /dev/mmcblk0p1 and /dev/sda1 both map to
// their whole device.
func baseDisk(dev string) string {
	if i := strings.LastIndex(dev, "p"); i > 0 {
		if _, err := strconv.Atoi(dev[i+1:]); err == nil {
			return dev[:i]
		}
	}
	return strings.TrimRight(dev, "0123456789")
}

// mountSource returns the device a path is mounted from, or "".
func mountSource(path string) string {
	f, err := os.Open("/proc/mounts")
	if err != nil {
		return ""
	}
	defer func() {
		_ = f.Close()
	}()
	buf := make([]byte, 64*1024)
	n, _ := f.Read(buf)
	for line := range strings.SplitSeq(string(buf[:n]), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == path {
			return fields[0]
		}
	}
	return ""
}

// devicePresent reports whether a block device is still enumerated, which is
// how an ejected card is noticed without touching the dead mount.
func devicePresent(dev string) bool {
	_, err := os.Stat(filepath.Join("/sys/class/block", filepath.Base(dev)))
	return err == nil
}

// mountDataCard mounts dev at the data root and makes sure the standard
// directory layout exists on it.
func mountDataCard(dev, root string) (Card, error) {
	if err := os.MkdirAll(root, 0755); err != nil {
		return Card{}, err
	}
	if err := mountFAT(dev, root); err != nil {
		// A card pulled without unmounting usually needs its FAT repaired
		// before it mounts again.
		_ = exec.Command("/sbin/fsck.fat", "-a", dev).Run()
		if err := mountFAT(dev, root); err != nil {
			return Card{}, fmt.Errorf("mount %s: %w", dev, err)
		}
	}
	card := Card{Root: root, Device: dev, Data: true}
	if err := CheckDirs(card.Root); err != nil {
		unmountDir(root)
		return Card{}, err
	}
	return card, nil
}

// mergeBIOSLocked copies any BIOS file from the data card that the boot card
// does not have yet. Cores get one system directory and may write into it, so
// the boot card's copy stays authoritative and real. Must hold m.mu for
// writing.
func (m *CardManager) mergeBIOSLocked() {
	if m.data == nil {
		return
	}
	mergeBIOSFiles(m.data.BiosDir(), m.system.BiosDir())
}

// mergeBIOSFiles copies every file of src that dst is missing.
func mergeBIOSFiles(src, dst string) int {
	copied := 0
	_ = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, relErr := filepath.Rel(src, path)
		if relErr != nil || rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			_ = os.MkdirAll(target, 0755)
			return nil
		}
		if _, statErr := os.Stat(target); statErr == nil {
			return nil
		}
		if copyFile(path, target) == nil {
			copied++
		}
		return nil
	})
	return copied
}

// isMountpoint reports whether a path is a mount point.
func isMountpoint(path string) bool {
	return mountSource(path) != ""
}

// mountFAT mounts a FAT volume at target.
func mountFAT(dev, target string) error {
	if err := os.MkdirAll(target, 0755); err != nil {
		return err
	}
	if out, err := exec.Command("mount", "-t", "vfat", dev, target).CombinedOutput(); err != nil {
		return fmt.Errorf("mount %s on %s: %w: %s", dev, target, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// unmountDir unmounts a path, lazily when something still holds it open.
func unmountDir(path string) {
	if err := exec.Command("umount", path).Run(); err != nil {
		_ = exec.Command("umount", "-l", path).Run()
	}
}

// --- Card dialogs ---
//
// The slot watch loop reports data-card transitions; the card layer answers
// them with the format and settings-replica dialogs below. The dialog
// primitive itself lives in ui.go.

// raiseFormatPrompt offers to prepare an unusable card. Formatting erases the
// card, so it always takes an explicit yes.
func (a *app) raiseFormatPrompt() {
	a.cardPrompted = true
	a.dialog = &dialog{
		Title:   "Card in Slot 2 Is Not FAT32",
		Body:    "Format it as a Minime data card?\nEverything on it will be erased.",
		Actions: []string{"Format", "Cancel"},
		onAnswer: func(choice int) {
			if choice != 0 {
				return
			}
			if err := a.cards.FormatPending(); err != nil {
				a.browser.SetStatus("Format failed: " + err.Error())
				return
			}
			a.browser.SetRoots(a.cards.RomDirs())
			if data, ok := a.cards.DataCard(); ok {
				if _, err := SyncSettings(a.cards.System(), data, nil); err != nil {
					a.browser.SetStatus("Settings: " + err.Error())
				}
			}
			a.settingsChecked = true
			a.browser.SetStatus("Data card ready")
		},
	}
}

// checkSettingsReplica reconciles the boot card's live settings with the data
// card's mirror. It runs once per card change, on its own goroutine: the
// adoption prompt blocks until the user has answered.
func (a *app) checkSettingsReplica() {
	if a.settingsChecked {
		return
	}
	data, ok := a.cards.DataCard()
	if !ok {
		return
	}
	a.settingsChecked = true
	go func() {
		adopted, err := SyncSettings(a.cards.System(), data, a.promptSettingsSync)
		if err != nil {
			a.onMain(func() { a.browser.SetStatus("Settings: " + err.Error()) })
			return
		}
		if adopted {
			a.onMain(a.confirmSettingsAdoption)
		}
	}()
}

// promptSettingsSync asks whether to adopt the data card's settings. It blocks
// until the user has answered, so it runs on the sync goroutine.
func (a *app) promptSettingsSync(d SyncDecision) bool {
	answer := make(chan int, 1)
	a.onMain(func() {
		a.cardPrompted = true
		a.dialog = &dialog{
			Title:    d.Title,
			Body:     d.Body,
			Actions:  []string{"Apply", "Keep This Card's"},
			onAnswer: func(choice int) { answer <- choice },
		}
	})
	return <-answer == 0
}

// confirmSettingsAdoption offers a reboot after the data card's settings were
// applied: they only take effect on a fresh boot.
func (a *app) confirmSettingsAdoption() {
	a.dialog = &dialog{
		Title:   "Settings Applied",
		Body:    "Reboot the device to take effect?",
		Actions: []string{"Reboot", "Later"},
		onAnswer: func(choice int) {
			if choice == 0 {
				a.requestRestart()
			}
		},
	}
}

// applyCardChange refreshes the browser library and per-card save layout after
// the second slot changes.
func (a *app) applyCardChange() {
	if a.cards == nil {
		return
	}
	if a.browser != nil {
		a.browser.SetRoots(a.cards.RomDirs())
	}
	for _, card := range a.cards.Cards() {
		migrateSavestateLayout(card.SaveDir())
	}
	a.cardPrompted = false
	a.settingsChecked = false
}
