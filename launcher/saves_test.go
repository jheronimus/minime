package main

import (
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pierrec/lz4/v4"
)

// stubCore is an in-memory coreRunner for frame-flow tests.
type stubCore struct {
	state []byte
	runs  int
	unser int
}

func (c *stubCore) Run() { c.runs++ }

func (c *stubCore) SerializeSize() uint { return uint(len(c.state)) }

func (c *stubCore) SerializeInto(buf []byte) error {
	copy(buf, c.state)
	return nil
}

func (c *stubCore) Unserialize(data []byte, size uint) error {
	copy(c.state, data)
	c.unser++
	return nil
}

// recordingCore keeps the exact image it was asked to restore.
type recordingCore struct {
	stubCore
	got []byte
}

func (c *recordingCore) Unserialize(data []byte, size uint) error {
	c.got = append([]byte(nil), data...)
	c.unser++
	return nil
}

// captureInto serializes state into the buffer and waits for the worker to commit it, so tests observe a deterministic ring contents.
func captureInto(rw *RewindBuffer, state []byte) {
	core := rw.runner.(*stubCore)
	core.state = append([]byte(nil), state...)
	rw.Capture(len(state))
	rw.Drain()
}

func TestRewindBufferRoundTrip(t *testing.T) {
	core := &stubCore{state: make([]byte, 4096)}
	rw := NewRewindBuffer(core, rewindBudgetBytes)
	defer rw.Close()

	for i := range 25 {
		s := make([]byte, 4096)
		s[0] = byte(i)
		s[100+i] = byte(i * 7)
		captureInto(rw, s)
	}

	// Newest entry encodes S24 as a delta from S23, so walking back yields
	// S23, S22, ... down to S0 (the keyframe pop re-lands on S0).
	rw.StartWalk()
	for want := 23; want >= 0; want-- {
		if !rw.StepBack() {
			t.Fatalf("StepBack %d: expected state, buffer empty", want)
		}
		if got := core.state[0]; got != byte(want) {
			t.Fatalf("StepBack %d: restored state tag %d", want, got)
		}
	}
	if !rw.StepBack() {
		t.Fatal("expected keyframe pop after walking to S0")
	}
	if core.state[0] != 0 {
		t.Fatalf("keyframe pop restored tag %d, want 0", core.state[0])
	}
	if rw.StepBack() {
		t.Fatal("expected buffer exhausted")
	}
}

func TestRewindBufferEviction(t *testing.T) {
	core := &stubCore{}
	rw := NewRewindBuffer(core, 4096)
	defer rw.Close()

	for i := range 100 {
		s := make([]byte, 1024)
		fillIncompressible(s, 0x9E3779B97F4A7C15+uint64(i))
		s[0] = byte(i)
		captureInto(rw, s)
	}

	// Walk back and verify every restored state is strictly older than the
	// previous one, matching the pushed suffix.
	prevTag := byte(100)
	rw.StartWalk()
	for rw.StepBack() {
		tag := core.state[0]
		if tag >= prevTag {
			t.Fatalf("restored tag %d not older than previous %d", tag, prevTag)
		}
		prevTag = tag
	}
	if prevTag == 100 {
		t.Fatal("eviction emptied the whole ring")
	}
}

// fillIncompressible writes a deterministic xorshift pattern: entries never shrink below ~state size, so tiny budgets force eviction and wrap straddles.
func fillIncompressible(s []byte, seed uint64) {
	for j := range s {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		s[j] = byte(seed)
	}
}

func TestRewindBufferCommitWrapsRing(t *testing.T) {
	core := &stubCore{state: make([]byte, 512)}
	rw := NewRewindBuffer(core, 2048)
	defer rw.Close()

	// compress returns plain as an LZ4 block ready for commitLocked.
	compress := func(plain []byte) []byte {
		t.Helper()
		var c lz4.Compressor
		out := make([]byte, lz4.CompressBlockBound(len(plain)))
		n, err := c.CompressBlock(plain, out)
		if err != nil || n <= 0 {
			t.Fatalf("CompressBlock: n=%d err=%v", n, err)
		}
		return out[:n]
	}

	// Commit keyframes until one cannot fit contiguously at head, then
	// commit it anyway: the ring must split it across the end while keeping
	// the older entries, not wipe them and restart at offset 0.
	tag := byte(1)
	for i := 0; ; i++ {
		if i == 64 {
			t.Fatal("head never approached the ring end; history is being wiped instead of wrapped")
		}
		s := make([]byte, 512)
		fillIncompressible(s, 0x9E3779B97F4A7C15+uint64(tag))
		s[0] = tag
		data := compress(s)
		rw.mu.Lock()
		fits := rw.head+len(data) <= len(rw.buf)
		rw.mu.Unlock()
		rw.commitLocked(data, true)
		if !fits {
			break
		}
		tag++
	}

	rw.mu.Lock()
	count := rw.entryCount
	wrapped := 0
	for i := range rw.entryCount {
		e := rw.entries[(rw.entryTail+i)%len(rw.entries)]
		if e.offset+e.size > len(rw.buf) {
			wrapped++
		}
	}
	rw.mu.Unlock()
	if wrapped == 0 {
		t.Fatal("no entry wraps the ring end; wrap path not exercised")
	}
	if count < 2 {
		t.Fatalf("straddle wiped history: %d entries remain", count)
	}

	// Walking back decodes the straddler itself, then the surviving
	// keyframes: consecutive tags down to the oldest survivor.
	steps := 0
	want := tag
	rw.StartWalk()
	for rw.StepBack() {
		if got := core.state[0]; got != want {
			t.Fatalf("restored tag %d, want %d", got, want)
		}
		want--
		steps++
	}
	if steps < 2 {
		t.Fatalf("walk restored %d entries; pre-straddle history lost", steps)
	}
}

func TestRewindBufferWalkAcrossWrap(t *testing.T) {
	core := &stubCore{state: make([]byte, 1024)}
	rw := NewRewindBuffer(core, 4096)
	defer rw.Close()

	tag := byte(0)
	nextState := func() []byte {
		s := make([]byte, 1024)
		fillIncompressible(s, 0x9E3779B97F4A7C15+uint64(tag))
		s[0] = tag
		tag++
		return s
	}

	// Capture until the next state's compressed block would straddle the
	// ring end, then commit it and one more: the straddler is a delta whose
	// split halves must reassemble to decode.
	for {
		s := nextState()
		rw.mu.Lock()
		head := rw.head
		rw.mu.Unlock()
		var c lz4.Compressor
		out := make([]byte, lz4.CompressBlockBound(len(s)))
		n, err := c.CompressBlock(s, out)
		if err != nil || n <= 0 {
			t.Fatalf("CompressBlock: n=%d err=%v", n, err)
		}
		if head+n > len(rw.buf) {
			captureInto(rw, s) // straddles the ring end
			break
		}
		captureInto(rw, s)
	}
	captureInto(rw, nextState()) // newest, delta-chains against the straddler

	rw.mu.Lock()
	n0 := rw.entryCount
	wrapped := 0
	for i := range rw.entryCount {
		e := rw.entries[(rw.entryTail+i)%len(rw.entries)]
		if e.offset+e.size > len(rw.buf) {
			wrapped++
		}
	}
	rw.mu.Unlock()
	if wrapped == 0 {
		t.Fatal("no wrapped entry in the final ring; wrap path not exercised")
	}
	if n0 < 2 {
		t.Fatalf("ring holds %d entries; wrap path not exercised", n0)
	}

	// Every committed entry, wrapped ones included, must decode back to a
	// strictly older tag.
	prev := byte(255)
	steps := 0
	rw.StartWalk()
	for rw.StepBack() {
		got := core.state[0]
		if got >= prev {
			t.Fatalf("restored tag %d not older than %d", got, prev)
		}
		prev = got
		steps++
	}
	if steps != n0 {
		t.Fatalf("walk restored %d of %d entries", steps, n0)
	}
}

func TestRewindBufferResumeAfterWalk(t *testing.T) {
	core := &stubCore{state: make([]byte, 4096)}
	rw := NewRewindBuffer(core, rewindBudgetBytes)
	defer rw.Close()

	for i := range 10 {
		s := make([]byte, 4096)
		s[0] = byte(i)
		captureInto(rw, s)
	}

	// Walk back three entries: E9→S8, E8→S7, E7→S6.
	rw.StartWalk()
	for _, want := range []byte{8, 7, 6} {
		if !rw.StepBack() {
			t.Fatalf("walk: expected state %d", want)
		}
		if core.state[0] != want {
			t.Fatalf("walk: restored tag %d, want %d", core.state[0], want)
		}
	}

	// Forward playback re-anchors the encoder to the walk endpoint (S6);
	// new captures delta against it and the chain stays decodeable across
	// the resume boundary, re-joining the untouched older history.
	rw.EndWalk()
	for i := 10; i <= 12; i++ {
		s := make([]byte, 4096)
		s[0] = byte(i)
		captureInto(rw, s)
	}

	want := []byte{11, 10, 6, 5, 4, 3, 2, 1, 0}
	rw.StartWalk()
	for _, w := range want {
		if !rw.StepBack() {
			t.Fatalf("resume walk: expected state %d", w)
		}
		if core.state[0] != w {
			t.Fatalf("resume walk: restored tag %d, want %d", core.state[0], w)
		}
	}
	// The keyframe E0 pop re-lands on S0 before the buffer is exhausted.
	if !rw.StepBack() {
		t.Fatal("expected keyframe pop")
	}
	if rw.StepBack() {
		t.Fatal("expected buffer exhausted")
	}
}

func TestRewindBufferResetInvalidatesQueued(t *testing.T) {
	core := &stubCore{state: make([]byte, 4096)}
	rw := NewRewindBuffer(core, rewindBudgetBytes)
	defer rw.Close()

	old := make([]byte, 4096)
	old[0] = 200
	core.state = old
	rw.Capture(rw.stateSize) // queued, not yet committed

	rw.Reset()

	fresh := make([]byte, 4096)
	fresh[0] = 42
	captureInto(rw, fresh)

	rw.StartWalk()
	if !rw.StepBack() {
		t.Fatal("expected post-reset state")
	}
	if core.state[0] != 42 {
		t.Fatalf("stale pre-reset capture committed: tag %d", core.state[0])
	}
	if rw.StepBack() {
		t.Fatal("expected buffer exhausted after reset")
	}
}

func TestStateFileRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "game.st0")
	raw := make([]byte, 3000)
	seed := uint64(0x1234567890ABCDEF)
	for i := range raw {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		raw[i] = byte(seed)
	}
	if err := writeStateFile(path, raw); err != nil {
		t.Fatalf("writeStateFile: %v", err)
	}
	got, err := readStateFile(path)
	if err != nil {
		t.Fatalf("readStateFile: %v", err)
	}
	if string(got) != string(raw) {
		t.Fatal("round trip mismatch")
	}

	// Garbage and truncated files must be rejected, not crash.
	bad := filepath.Join(t.TempDir(), "bad.st0")
	if err := os.WriteFile(bad, []byte("not a state at all"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readStateFile(bad); err == nil {
		t.Fatal("expected error for garbage state file")
	}
	trunc := filepath.Join(t.TempDir(), "trunc.st0")
	if err := os.WriteFile(trunc, raw[:8], 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readStateFile(trunc); err == nil {
		t.Fatal("expected error for truncated state file")
	}
}

func TestFindSavestates(t *testing.T) {
	dir := t.TempDir()
	title := "[Gambette] (Europe) v1.0" // glob metacharacters must not matter
	gameDir := gameSaveDir(dir, title)
	if err := os.MkdirAll(gameDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"st2",
		"st5",
		"st5.png",
		"st99",   // highest slot defines the slice length
		"stX",    // not numeric
		"st.tmp", // interrupted write
		"other.st1",
	} {
		if err := os.WriteFile(filepath.Join(gameDir, name), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	// A different game's folder must not leak into this game's slots.
	if err := os.MkdirAll(gameSaveDir(dir, "other"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stateFilePath(dir, "other", 1), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	slots := FindSavestates(dir, title)
	if len(slots) != 100 {
		t.Fatalf("expected highest slot + 1 = 100 entries, got %d", len(slots))
	}
	if !slots[99].Exists {
		t.Errorf("slot 99: %+v", slots[99])
	}
	if !slots[2].Exists || slots[2].HasThumbnail {
		t.Errorf("slot 2: %+v", slots[2])
	}
	if !slots[5].Exists || !slots[5].HasThumbnail {
		t.Errorf("slot 5: %+v", slots[5])
	}
	if slots[0].Exists || slots[7].Exists {
		t.Error("unexpected occupied slots")
	}

	newest := newestSavestate(slots)
	if newest == nil {
		t.Fatal("expected a newest slot")
	}
	// st5 was written last; keep the high-numbered slot older so it does not
	// win the newest-state check.
	old := time.Now().Add(-time.Minute)
	for _, slot := range []int{2, 99} {
		if err := os.Chtimes(stateFilePath(dir, title, slot), old, old); err != nil {
			t.Fatal(err)
		}
	}
	slots = FindSavestates(dir, title)
	if newest := newestSavestate(slots); newest == nil || newest.Slot != 5 {
		t.Fatalf("expected newest slot 5, got %+v", newest)
	}
}

// Deleting a middle slot leaves a hole until the menu closes; compaction then
// moves the later states down and renumbers them like a stack.
func TestCompactSavestates(t *testing.T) {
	dir := t.TempDir()
	title := "Stack Game"
	for slot := range 4 {
		if err := os.MkdirAll(gameSaveDir(dir, title), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeStateFile(stateFilePath(dir, title, slot), []byte{byte(slot)}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(thumbnailPath(dir, title, slot), []byte{byte(slot)}, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fc := &FrameController{saveDir: dir, title: title}

	// The menu deletes slot 2 and only quits afterwards.
	if err := fc.DeleteSavestate(2); err != nil {
		t.Fatalf("DeleteSavestate: %v", err)
	}
	if slots := FindSavestates(dir, title); !slots[3].Exists || slots[2].Exists {
		t.Fatalf("expected the hole to stay while the menu is open: %+v", slots)
	}

	if err := fc.CompactSavestates(); err != nil {
		t.Fatalf("CompactSavestates: %v", err)
	}
	slots := FindSavestates(dir, title)
	if len(slots) != 3 {
		t.Fatalf("expected 3 slots after compaction, got %d", len(slots))
	}
	for slot, want := range []byte{0, 1, 3} {
		raw, err := readStateFile(stateFilePath(dir, title, slot))
		if err != nil || len(raw) != 1 || raw[0] != want {
			t.Fatalf("slot %d holds %q (err=%v), want %d", slot, raw, err, want)
		}
		if _, err := os.Stat(thumbnailPath(dir, title, slot)); err != nil {
			t.Fatalf("thumbnail for slot %d missing: %v", slot, err)
		}
	}
	if _, err := os.Stat(stateFilePath(dir, title, 3)); !os.IsNotExist(err) {
		t.Fatalf("slot 3 must be gone after compaction")
	}
	if fc.activeSlot != 3 {
		t.Fatalf("expected the save target to follow the stack (3), got %d", fc.activeSlot)
	}
}

// States from builds that kept them flat in saves/ move into the per-game folder once, and a newer state already in place is never overwritten.
func TestMigrateSavestateLayout(t *testing.T) {
	dir := t.TempDir()
	legacy := []string{
		"Belzebub (1.1).st0",
		"Belzebub (1.1).st0.png",
		"Sonic 1.0.st3",
		"notes.txt",  // not a state
		"Game.stX",   // not a slot
		"orphan.st7", // moved even without a thumbnail
	}
	for _, name := range legacy {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	// A newer state already sits in the new layout and must win.
	if err := writeStateFile(stateFilePath(dir, "Belzebub (1.1)", 0), []byte{1, 2}); err != nil {
		t.Fatal(err)
	}

	if moved := migrateSavestateLayout(dir); moved != 3 {
		t.Fatalf("expected 3 files moved, got %d", moved)
	}
	if _, err := os.Stat(stateFilePath(dir, "Sonic 1.0", 3)); err != nil {
		t.Fatalf("Sonic state not migrated: %v", err)
	}
	if _, err := os.Stat(thumbnailPath(dir, "Belzebub (1.1)", 0)); err != nil {
		t.Fatalf("thumbnail not migrated: %v", err)
	}
	if _, err := os.Stat(stateFilePath(dir, "orphan", 7)); err != nil {
		t.Fatalf("state without a thumbnail not migrated: %v", err)
	}
	raw, err := readStateFile(stateFilePath(dir, "Belzebub (1.1)", 0))
	if err != nil || string(raw) != "\x01\x02" {
		t.Fatalf("migration overwrote the newer state: %q, %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.txt")); err != nil {
		t.Fatalf("unrelated file was moved: %v", err)
	}

	// Running it again finds nothing left to move.
	if moved := migrateSavestateLayout(dir); moved != 0 {
		t.Fatalf("expected an idempotent second run, moved %d", moved)
	}
}

func TestSavestateSlotRotation(t *testing.T) {
	dir := t.TempDir()
	core := &stubCore{state: []byte{1, 2, 3, 4}}
	snapshot := func() Frame {
		rgba := make([]byte, 4*4*4)
		for i := 3; i < len(rgba); i += 4 {
			rgba[i] = 255
		}
		return Frame{Width: 4, Height: 4, RGBA: rgba}
	}
	// Pre-existing states: st3 older, st5 newest. They are written before the
	// controller is built, which is when it picks the active (empty) slot.
	old := stateFilePath(dir, "Rotation Game", 3)
	if err := writeStateFile(old, []byte{9, 9}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(old, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := writeStateFile(stateFilePath(dir, "Rotation Game", 5), core.state); err != nil {
		t.Fatal(err)
	}

	fc := NewFrameController(FrameConfig{
		Core: core, Title: "Rotation Game", SaveDir: dir, Snapshot: snapshot,
	})
	defer fc.Close()
	if fc.ActiveSlot() != 6 {
		t.Fatalf("expected active slot 6 after newest st5, got %d", fc.ActiveSlot())
	}

	slot, err := fc.SaveSavestate()
	if err != nil {
		t.Fatalf("SaveSavestate: %v", err)
	}
	if slot != 6 {
		t.Fatalf("expected auto slot 6 after newest st5, got %d", slot)
	}
	if _, err := os.Stat(stateFilePath(dir, "Rotation Game", 6)); err != nil {
		t.Fatalf("state file missing: %v", err)
	}
	if _, err := os.Stat(thumbnailPath(dir, "Rotation Game", 6)); err != nil {
		t.Fatalf("thumbnail missing: %v", err)
	}

	if slot, _ = fc.SaveSavestate(); slot != 7 {
		t.Fatalf("expected auto slot 7, got %d", slot)
	}
	// Slots are unlimited: saving keeps extending past the previous highest.
	end := slot + 4
	for want := slot + 1; want < end; want++ {
		if slot, err = fc.SaveSavestate(); err != nil || slot != want {
			t.Fatalf("expected auto slot %d, got %d (err=%v)", want, slot, err)
		}
	}

	// Loading restores the exact serialized bytes.
	if err := fc.LoadSavestate(5); err != nil {
		t.Fatalf("LoadSavestate: %v", err)
	}
	if core.unser == 0 {
		t.Fatal("expected Unserialize call on load")
	}

	// Deleting removes both files.
	if err := fc.DeleteSavestate(6); err != nil {
		t.Fatalf("DeleteSavestate: %v", err)
	}
	if _, err := os.Stat(stateFilePath(dir, "Rotation Game", 6)); !os.IsNotExist(err) {
		t.Fatal("state file still present after delete")
	}
	if _, err := os.Stat(thumbnailPath(dir, "Rotation Game", 6)); !os.IsNotExist(err) {
		t.Fatal("thumbnail still present after delete")
	}
}

// A state written by a core whose serialized size later changed cannot be restored; that must be reported as a layout mismatch, not the core's opaque retro_unserialize failure. A state written once the game had picked a smaller save type is shorter than a fresh session's core asks for; it loads padded, because the state itself records the save type. A state longer than the core can hold is refused.
func TestLoadSavestateSizeTolerance(t *testing.T) {
	dir := t.TempDir()
	// A short state is padded up to the core's size and handed over intact.
	//nolint:modernize // embedded fields have no elided form in struct literals
	short := &recordingCore{stubCore: stubCore{state: make([]byte, 8)}, got: nil}
	if err := writeStateFile(stateFilePath(dir, "Big Game", 1), []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	fc := NewFrameController(FrameConfig{Core: short, Title: "Big Game", SaveDir: dir})
	defer fc.Close()
	if err := fc.LoadSavestate(1); err != nil {
		t.Fatalf("short state should load: %v", err)
	}
	if len(short.got) != 8 {
		t.Fatalf("core should receive a %d-byte image, got %d", 8, len(short.got))
	}
	if string(short.got[:4]) != "\x01\x02\x03\x04" {
		t.Fatalf("state bytes must be preserved, got % x", short.got[:4])
	}
	for i := 4; i < 8; i++ {
		if short.got[i] != 0xFF {
			t.Fatalf("padding byte %d should be 0xFF, got %#x", i, short.got[i])
		}
	}

	// A larger state means a newer layout this core cannot represent.
	dir2 := t.TempDir()
	core := &stubCore{state: []byte{1, 2, 3, 4}}
	if err := writeStateFile(stateFilePath(dir2, "Big Game", 1), make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	fc2 := NewFrameController(FrameConfig{Core: core, Title: "Big Game", SaveDir: dir2})
	defer fc2.Close()
	err := fc2.LoadSavestate(1)
	if err == nil {
		t.Fatal("expected a size-mismatch error")
	}
	if core.unser != 0 {
		t.Fatal("core must not be asked to restore an oversized state")
	}
	for _, want := range []string{"8 bytes", "4"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q should mention %q", err, want)
		}
	}
}

func TestScaleThumbnail(t *testing.T) {
	// 4:3 source fills the 4:3 canvas exactly.
	frame := Frame{Width: 320, Height: 240, RGBA: make([]byte, 320*240*4)}
	for i := range frame.RGBA {
		frame.RGBA[i] = 200
	}
	img := scaleThumbnail(frame)
	if img == nil {
		t.Fatal("expected thumbnail")
	}
	if r, g, b, a := img.At(0, 0).RGBA(); r>>8 != 200 || g>>8 != 200 || b>>8 != 200 || a>>8 != 255 {
		t.Fatalf("corner pixel should be sampled frame data, got %v", color.RGBAModel.Convert(img.At(0, 0)))
	}

	// Wider source letterboxes top and bottom.
	wide := Frame{Width: 400, Height: 240, RGBA: make([]byte, 400*240*4)}
	for i := range wide.RGBA {
		wide.RGBA[i] = 200
	}
	img = scaleThumbnail(wide)
	if r, g, b, a := img.At(0, 0).RGBA(); r != 0 || g != 0 || b != 0 || a>>8 != 255 {
		t.Fatalf("letterbox pixel should be opaque black, got %v", color.RGBAModel.Convert(img.At(0, 0)))
	}
	if r, _, _, _ := img.At(0, 12).RGBA(); r>>8 != 200 {
		t.Fatalf("first content row should sample the frame, got %v", color.RGBAModel.Convert(img.At(0, 12)))
	}

	if scaleThumbnail(Frame{}) != nil {
		t.Fatal("empty frame should yield no thumbnail")
	}
}

func TestThumbnailEncodeDecode(t *testing.T) {
	frame := Frame{Width: 8, Height: 8, RGBA: make([]byte, 8*8*4)}
	for i := range frame.RGBA {
		frame.RGBA[i] = 90
	}
	path := filepath.Join(t.TempDir(), "game.st0.png")
	if err := writeThumbnail(path, frame); err != nil {
		t.Fatalf("writeThumbnail: %v", err)
	}
	img, err := decodeImageFile(path)
	if err != nil {
		t.Fatalf("decodeImageFile: %v", err)
	}
	if b := img.Bounds(); b.Dx() != thumbnailWidth || b.Dy() != thumbnailHeight {
		t.Fatalf("thumbnail size %dx%d, want %dx%d", b.Dx(), b.Dy(), thumbnailWidth, thumbnailHeight)
	}

	// Encoded content must be a valid PNG even when read independently.
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := png.Decode(f); err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
}

func TestUnmatchedScreenshotUsesNewestNonBlackSavestate(t *testing.T) {
	root := t.TempDir()
	saveDir := filepath.Join(root, "saves")
	romPath := filepath.Join(root, "roms", "gb", "Adventure (USA).gb")
	game := GameEntry{Root: root, System: "gb", Title: "Adventure", Versions: []GameVersion{{Path: romPath}}}
	title := gameTitle(romPath)
	oldState := stateFilePath(saveDir, title, 0)
	newState := stateFilePath(saveDir, title, 1)
	mustWriteFile(t, oldState, "old state")
	mustWriteFile(t, newState, "new state")

	writeSolidPNG := func(path string, clr color.RGBA) {
		t.Helper()
		img := image.NewRGBA(image.Rect(0, 0, 2, 2))
		for y := range 2 {
			for x := range 2 {
				img.SetRGBA(x, y, clr)
			}
		}
		f, err := os.Create(path)
		if err != nil {
			t.Fatalf("create screenshot: %v", err)
		}
		if err := png.Encode(f, img); err != nil {
			t.Fatalf("encode screenshot: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close screenshot: %v", err)
		}
	}
	writeSolidPNG(thumbnailPath(saveDir, title, 0), color.RGBA{R: 12, G: 34, B: 56, A: 255})
	writeSolidPNG(thumbnailPath(saveDir, title, 1), color.RGBA{A: 255})

	older := time.Now().Add(-time.Hour)
	newer := time.Now()
	if err := os.Chtimes(oldState, older, older); err != nil {
		t.Fatalf("set old state time: %v", err)
	}
	if err := os.Chtimes(newState, newer, newer); err != nil {
		t.Fatalf("set new state time: %v", err)
	}

	candidates := savestateThumbnailCandidates(game)
	if len(candidates) != 2 || candidates[0] != thumbnailPath(saveDir, title, 1) {
		t.Fatalf("thumbnail candidates = %v, want newest first", candidates)
	}
	img := decodeFirstCached(candidates, 0, 0, true)
	if img == nil {
		t.Fatal("expected an older non-black screenshot")
	}
	r, g, b, _ := img.At(0, 0).RGBA()
	if r>>8 != 12 || g>>8 != 34 || b>>8 != 56 {
		t.Fatalf("selected screenshot pixel = %d,%d,%d, want 12,34,56", r>>8, g>>8, b>>8)
	}
}

func TestHoldKeys(t *testing.T) {
	if rewind, ff := holdKeys(0); rewind || ff {
		t.Fatalf("no menu: rewind=%v ff=%v", rewind, ff)
	}
	if rewind, ff := holdKeys(1 << ActionMenu); rewind || ff {
		t.Fatalf("menu only: rewind=%v ff=%v", rewind, ff)
	}
	if rewind, ff := holdKeys((1 << ActionMenu) | (1 << DeviceIDJoypadL)); !rewind || ff {
		t.Fatalf("menu+L1: rewind=%v ff=%v", rewind, ff)
	}
	if rewind, ff := holdKeys((1 << ActionMenu) | (1 << DeviceIDJoypadR)); rewind || !ff {
		t.Fatalf("menu+R1: rewind=%v ff=%v", rewind, ff)
	}
	if rewind, ff := holdKeys((1 << ActionMenu) | (1 << DeviceIDJoypadL) | (1 << DeviceIDJoypadR)); !rewind || ff {
		t.Fatalf("both held: rewind must win, got rewind=%v ff=%v", rewind, ff)
	}
}

func TestFrameControllerRewindTick(t *testing.T) {
	core := &stubCore{state: make([]byte, 256)}
	fc := NewFrameController(FrameConfig{Core: core, Title: "Tick", SaveDir: t.TempDir()})
	defer fc.Close()

	// Three cadences of frames: captures land at frames 16 (keyframe, tag 16),
	// 32 and 48. Each rewind step pops one capture, i.e. rewinds a cadence.
	for k := 1; k <= 3*rewindCadenceFrames; k++ {
		core.state = make([]byte, 256)
		core.state[0] = byte(k)
		fc.runFrame()
	}
	fc.rewind.Drain()
	core.runs = 0

	// Rewind hold: the first tick steps back immediately, rendering once.
	fc.enterRewind()
	fc.stepRewind()
	if core.runs != 1 {
		t.Fatalf("expected one render run on first rewind step, got %d", core.runs)
	}
	if tag := core.state[0]; tag != 2*rewindCadenceFrames {
		t.Fatalf("expected rewind to state %d, got %d", 2*rewindCadenceFrames, tag)
	}

	// Each further step arrives after a full cadence of held ticks; the
	// frame is held without running the core in between.
	want := []struct {
		tick byte
		runs int
	}{{tick: rewindCadenceFrames, runs: 2}, {tick: rewindCadenceFrames, runs: 3}}
	for _, w := range want {
		for range rewindCadenceFrames - 1 {
			fc.stepRewind()
		}
		if core.runs != w.runs-1 {
			t.Fatalf("expected %d runs before the step, got %d", w.runs-1, core.runs)
		}
		fc.stepRewind()
		if core.runs != w.runs {
			t.Fatalf("expected %d runs after the step, got %d", w.runs, core.runs)
		}
		if tag := core.state[0]; tag != w.tick {
			t.Fatalf("expected rewind to state %d, got %d", w.tick, tag)
		}
	}

	if fc.rewind.StepBack() {
		t.Fatal("expected buffer exhausted")
	}

	// Exiting the hold re-anchors the encoder.
	fc.exitRewind()
}

func TestFrameControllerFastForward(t *testing.T) {
	core := &stubCore{state: make([]byte, 16)}
	fc := NewFrameController(FrameConfig{Core: core, Title: "FF", SaveDir: t.TempDir()})
	defer fc.Close()

	if fc.FastForwarding() {
		t.Fatal("fast-forward must start off")
	}
	fc.enterFastForward()
	if !fc.FastForwarding() {
		t.Fatal("expected fast-forward engaged")
	}
	fc.exitFastForward()
	if fc.FastForwarding() {
		t.Fatal("expected fast-forward cleared")
	}
}

func TestRewindBufferZeroSizeState(t *testing.T) {
	core := &stubCore{}
	rw := NewRewindBuffer(core, rewindBudgetBytes)
	defer rw.Close()

	rw.Capture(rw.stateSize)
	rw.Drain()
	rw.StartWalk()
	if rw.StepBack() {
		t.Fatal("zero-size states must not be buffered")
	}
}

func TestReadStateFileRejectsHugeSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "game.st0")
	payload := make([]byte, stateHeaderSize+16)
	copy(payload, stateMagic)
	payload[4] = stateVersion
	binary.LittleEndian.PutUint32(payload[8:12], 0xFFFFFFFF) // ~4 GB
	if err := os.WriteFile(path, payload, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readStateFile(path); err == nil {
		t.Fatal("corrupt savestate with huge declared size accepted")
	}
}

func TestRewindBufferAfterClose(t *testing.T) {
	core := &stubCore{state: make([]byte, 4096)}
	rw := NewRewindBuffer(core, rewindBudgetBytes)
	rw.Close()

	// A Capture racing Close must return instead of panicking or blocking
	// forever, and a second Close must not panic.
	done := make(chan struct{})
	go func() {
		defer close(done)
		rw.Capture(rw.stateSize)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Capture blocked forever after Close")
	}
	rw.Close()
}
