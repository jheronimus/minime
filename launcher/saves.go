// saves.go drives the per-tick frame flow of a running game: fast-forward and rewind holds, savestate slots with thumbnails, and the rewind state buffer.
package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pierrec/lz4/v4"
)

// Tuning constants follow the proven minarch defaults; they are fixed
// here rather than exposed as settings.
const (
	rewindBudgetBytes   = 64 << 20 // 64 MB compressed-state ring
	rewindCadenceFrames = 16       // capture every N core frames (~267ms at 60fps)
	rewindPoolSize      = 3        // concurrent serialize slots on the frame thread
	rewindEntryCapacity = 4096     // metadata ring; bounds rewind depth for tiny cores
	fastForwardSpeed    = 4        // TPS multiplier while Menu+L1 is held
	thumbnailWidth      = 160
	thumbnailHeight     = 120
	maxSavestateSize    = 256 << 20 // header sanity ceiling; real cores stay far below
)

// coreRunner is the slice of the libretro Core binding the frame flow needs.
// *Core implements it; see libretro.go.
type coreRunner interface {
	Run()
	SerializeSize() uint
	SerializeInto(buf []byte) error
	Unserialize(data []byte, size uint) error
}

// RewindBuffer keeps a rolling history of compressed core states for rewind.
//
// Captures run on the emulation goroutine: the core serializes into a pool
// slot and the slot is queued. A worker goroutine XOR-diffs the slot against
// the encoder anchor, LZ4-compresses the delta, and commits it to a byte ring
// evicted oldest-first under a fixed budget. Restores pop the newest entry and
// reverse the delta chain; each delta XORs against the next-newer state, so
// eviction of old entries never breaks decoding of the newest ones.
type RewindBuffer struct {
	runner coreRunner

	// gen invalidates queued captures on Reset; commits re-check it.
	gen atomic.Uint64

	compressor lz4.Compressor // worker-private

	mu         sync.Mutex
	buf        []byte // byte ring: entries live at [tail, head) and may wrap the end
	head       int
	tail       int
	entries    []rewindEntry
	entryHead  int
	entryTail  int
	entryCount int

	stateSize  int
	pool       [][]byte // serialize slots handed to the worker
	prevEnc    []byte   // encoder anchor: last committed state (worker + EndWalk)
	prevDec    []byte   // decode chain seed (walk start only)
	xorRef     []byte   // worker-private copy of prevEnc taken at encode start
	delta      []byte   // decompressed entry staging
	scratch    []byte   // compressed output staging
	compBuf    []byte   // reassembly staging for entries that wrap the ring end
	hasPrevEnc bool
	hasPrevDec bool
	reseed     bool // anchor moved: next walk must seed prevDec from prevEnc
	inFlight   int  // captures queued or being compressed

	// walkBufs ping-pong the states decoded by the walk worker: the worker
	// writes one while the emulation goroutine unserializes the other.
	walkBufs [2][]byte
	walkLast int // index of the last state handed to the core, -1 before the first
	walkStop chan struct{}
	walkReq  chan struct{}
	walkRes  chan walkResult
	walkDone chan struct{}

	freeSlots chan int
	queue     chan rewindCapture
	quit      chan struct{}
	closeOnce sync.Once
	stopped   chan struct{}
	drained   chan struct{} // closed by release when inFlight hits zero
}

type rewindEntry struct {
	offset     int
	size       int
	isKeyframe bool
}

// rewindCapture is one queued serialization waiting for the worker.
type rewindCapture struct {
	slot int
	gen  uint64
}

// walkResult reports the walkBufs index holding the next decoded state, or -1
// when the history is exhausted.
type walkResult struct {
	idx int
}

// NewRewindBuffer builds a rewind buffer for the runner with the default memory budget. The runner must already have a loaded game.
func NewRewindBuffer(runner coreRunner) *RewindBuffer {
	return newRewindBuffer(runner, rewindBudgetBytes)
}

func newRewindBuffer(runner coreRunner, budget int) *RewindBuffer {
	rw := &RewindBuffer{
		runner:    runner,
		buf:       make([]byte, budget),
		entries:   make([]rewindEntry, rewindEntryCapacity),
		freeSlots: make(chan int, rewindPoolSize),
		queue:     make(chan rewindCapture, rewindPoolSize),
		quit:      make(chan struct{}),
		stopped:   make(chan struct{}),
	}
	rw.allocate(int(runner.SerializeSize()))
	for i := range rewindPoolSize {
		rw.freeSlots <- i
	}
	go rw.work()
	return rw
}

// allocate (re)builds every state-sized buffer under the lock. It is called with no captures in flight.
func (rw *RewindBuffer) allocate(size int) {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	rw.stateSize = size
	rw.pool = make([][]byte, rewindPoolSize)
	for i := range rw.pool {
		rw.pool[i] = make([]byte, size)
	}
	rw.prevEnc = make([]byte, size)
	rw.prevDec = make([]byte, size)
	rw.xorRef = make([]byte, size)
	rw.delta = make([]byte, size)
	rw.scratch = make([]byte, lz4.CompressBlockBound(size))
	rw.compBuf = make([]byte, lz4.CompressBlockBound(size))
	rw.walkBufs = [2][]byte{make([]byte, size), make([]byte, size)}
	rw.walkLast = -1
}

func (rw *RewindBuffer) work() {
	defer close(rw.stopped)
	for {
		select {
		case capture := <-rw.queue:
			rw.encode(capture)
		case <-rw.quit:
			// Drain whatever is still queued, then exit.
			for {
				select {
				case capture := <-rw.queue:
					rw.encode(capture)
				default:
					return
				}
			}
		}
	}
}

// Capture serializes the current core state into a free pool slot and queues it for compression. size is the size the caller already probed this frame: retro_serialize_size is a core call that can cost milliseconds (mGBA spends ~5.5 ms in it), so it must not run on the frame path more than necessary. Call on the emulation goroutine after core.Run.
func (rw *RewindBuffer) Capture(size int) {
	// Cores may report a new size before their first run or mid-session
	// (e.g. mgba); (re)build the buffers whenever the size drifts.
	if size != rw.stateSize {
		rw.Drain()
		rw.Reset()
		rw.allocate(size)
	}
	if rw.stateSize == 0 {
		return
	}

	var slot int
	select {
	case slot = <-rw.freeSlots: // blocks until the worker frees one; bounded by pool depth
	case <-rw.quit:
		return
	}
	rw.mu.Lock()
	rw.inFlight++
	rw.mu.Unlock()
	if err := rw.runner.SerializeInto(rw.pool[slot]); err != nil {
		rw.release(slot)
		return
	}
	select {
	case rw.queue <- rewindCapture{slot: slot, gen: rw.gen.Load()}:
	case <-rw.quit:
		rw.release(slot)
		return
	}
}

func (rw *RewindBuffer) release(slot int) {
	rw.mu.Lock()
	rw.inFlight--
	if rw.inFlight == 0 && rw.drained != nil {
		close(rw.drained)
		rw.drained = nil
	}
	rw.mu.Unlock()
	rw.freeSlots <- slot
}

// encode compresses one queued capture and commits it. Captures invalidated by a Reset are discarded instead of committed.
func (rw *RewindBuffer) encode(capture rewindCapture) {
	defer rw.release(capture.slot)

	// Snapshot the anchor under the lock, then compress lock-free: delta,
	// scratch and xorRef are worker-private.
	rw.mu.Lock()
	keyframe := capture.gen != rw.gen.Load() || !rw.hasPrevEnc || rw.stateSize == 0
	if !keyframe {
		copy(rw.xorRef, rw.prevEnc)
	}
	rw.mu.Unlock()

	src := rw.pool[capture.slot]
	plain := src
	if !keyframe {
		xorInto(rw.delta, src, rw.xorRef)
		plain = rw.delta
	}
	n, err := rw.compressor.CompressBlock(plain, rw.scratch)
	if err != nil || n <= 0 {
		// CompressBlockBound-sized destinations always fit; treat any failure
		// as a dropped capture.
		return
	}

	rw.mu.Lock()
	defer rw.mu.Unlock()
	if capture.gen != rw.gen.Load() {
		return // invalidated by Reset while compressing
	}
	if !rw.commitLocked(rw.scratch[:n], keyframe) {
		return
	}
	if keyframe {
		copy(rw.prevEnc, src)
	} else {
		xorInto(rw.prevEnc, rw.prevEnc, rw.delta) // anchor advances to src
	}
	rw.hasPrevEnc = true
	rw.reseed = true
}

// commitLocked writes data at head, splitting it across the end of the ring when it would not fit contiguously, evicting oldest entries until the free space suffices. It reports whether the data was committed.
func (rw *RewindBuffer) commitLocked(data []byte, keyframe bool) bool {
	size := len(data)
	if size > len(rw.buf) {
		return false
	}
	for {
		if rw.entryCount == 0 {
			rw.head, rw.tail = 0, 0
			break
		}
		if rw.entryCount < len(rw.entries) && rw.freeBytesLocked() > size {
			break
		}
		rw.dropOldestLocked()
	}
	n := copy(rw.buf[rw.head:], data)
	copy(rw.buf, data[n:])
	rw.entries[rw.entryHead] = rewindEntry{offset: rw.head, size: size, isKeyframe: keyframe}
	rw.entryHead = (rw.entryHead + 1) % len(rw.entries)
	rw.entryCount++
	rw.head = (rw.head + size) % len(rw.buf)
	return true
}

func (rw *RewindBuffer) freeBytesLocked() int {
	if rw.entryCount == 0 {
		return len(rw.buf)
	}
	if rw.head >= rw.tail {
		return len(rw.buf) - (rw.head - rw.tail)
	}
	return rw.tail - rw.head
}

func (rw *RewindBuffer) dropOldestLocked() bool {
	if rw.entryCount == 0 {
		return false
	}
	e := rw.entries[rw.entryTail]
	rw.entryTail = (rw.entryTail + 1) % len(rw.entries)
	rw.entryCount--
	rw.tail = (rw.tail + e.size) % len(rw.buf)
	if rw.entryCount == 0 {
		rw.head, rw.tail = 0, 0
		rw.entryHead, rw.entryTail = 0, 0
	}
	return true
}

// peekNewestLocked returns the newest entry without removing it.
func (rw *RewindBuffer) peekNewestLocked() (rewindEntry, bool) {
	if rw.entryCount == 0 {
		return rewindEntry{}, false
	}
	return rw.entries[(rw.entryHead-1+len(rw.entries))%len(rw.entries)], true
}

// popNewestLocked removes and returns the newest entry.
func (rw *RewindBuffer) popNewestLocked() (rewindEntry, bool) {
	if rw.entryCount == 0 {
		return rewindEntry{}, false
	}
	idx := (rw.entryHead - 1 + len(rw.entries)) % len(rw.entries)
	e := rw.entries[idx]
	rw.entryHead = idx
	rw.entryCount--
	rw.head = (rw.head - e.size + len(rw.buf)) % len(rw.buf)
	if rw.entryCount == 0 {
		rw.head, rw.tail = 0, 0
		rw.entryHead, rw.entryTail = 0, 0
	}
	return e, true
}

// entrySrcLocked returns the entry's compressed bytes, reassembling entries that wrap the end of the ring into compBuf. compBuf is sized CompressBlockBound(stateSize) in allocate, which bounds every committed entry. Called with mu held.
func (rw *RewindBuffer) entrySrcLocked(e rewindEntry) []byte {
	if e.offset+e.size <= len(rw.buf) {
		return rw.buf[e.offset : e.offset+e.size]
	}
	n := copy(rw.compBuf, rw.buf[e.offset:])
	copy(rw.compBuf[n:], rw.buf[:e.size-n])
	return rw.compBuf[:e.size]
}

// StartWalk begins a rewind walk. Queued captures are drained first so no commit can land mid-walk, then the walk worker decodes buffered states ahead of playback: decompression and the delta XOR run off the emulation goroutine, which keeps only the core Unserialize on the frame path. Call on the emulation goroutine.
func (rw *RewindBuffer) StartWalk() {
	rw.EndWalk()
	rw.Drain()
	rw.mu.Lock()
	if rw.reseed && rw.hasPrevEnc {
		copy(rw.prevDec, rw.prevEnc)
		rw.hasPrevDec = true
	}
	rw.reseed = false
	rw.walkLast = -1
	stop := make(chan struct{})
	req := make(chan struct{}, 1)
	res := make(chan walkResult, 1)
	done := make(chan struct{})
	rw.walkStop, rw.walkReq, rw.walkRes, rw.walkDone = stop, req, res, done
	rw.mu.Unlock()
	go func() {
		defer close(done)
		rw.walkDecode(stop, req, res)
	}()
	req <- struct{}{}
}

// walkDecode decodes one state per request, alternating between the two walk buffers so the state the emulation goroutine is unserializing is never overwritten. It exits when the history is exhausted or the walk stops, and closes res so a later StepBack reports no state instead of blocking.
func (rw *RewindBuffer) walkDecode(stop <-chan struct{}, req <-chan struct{}, res chan<- walkResult) {
	defer close(res)
	src := -1 // buffer holding the state the next delta applies to
	for {
		select {
		case <-stop:
			return
		case <-req:
		}

		// Peek rather than pop: an entry is only consumed when the core
		// actually unserializes it, so a step ahead that is never played
		// leaves the remaining history intact for the resume anchor.
		var entry rewindEntry
		valid := false
		for !valid {
			rw.mu.Lock()
			var ok bool
			entry, ok = rw.peekNewestLocked()
			if ok {
				n, err := lz4.UncompressBlock(rw.entrySrcLocked(entry), rw.delta)
				if err != nil || n != rw.stateSize {
					rw.popNewestLocked() // corrupt entry: drop it, try the next older
				} else {
					valid = true
				}
			}
			empty := rw.entryCount == 0
			rw.mu.Unlock()
			if !ok || empty {
				break
			}
		}
		if !valid {
			select {
			case res <- walkResult{idx: -1}:
			case <-stop:
			}
			return
		}

		dst := 0
		if src == 0 {
			dst = 1
		}
		rw.mu.Lock()
		switch {
		case entry.isKeyframe:
			copy(rw.walkBufs[dst], rw.delta)
		case src >= 0:
			// state_(N-1) = delta XOR state_N
			xorInto(rw.walkBufs[dst], rw.walkBufs[src], rw.delta)
		case rw.hasPrevDec:
			xorInto(rw.walkBufs[dst], rw.prevDec, rw.delta)
		default:
			// A delta without a reference is treated as a full state,
			// matching the reference fallback.
			copy(rw.walkBufs[dst], rw.delta)
		}
		rw.hasPrevDec = true
		rw.mu.Unlock()
		src = dst

		select {
		case res <- walkResult{idx: dst}:
		case <-stop:
			return
		}
	}
}

// StepBack unserializes the next decoded state into the core and reports whether one was available. Only the core call happens here: the state was already decompressed and delta-decoded by the walk worker. Call on the emulation goroutine during a walk, then core.Run to render the frame.
func (rw *RewindBuffer) StepBack() bool {
	rw.mu.Lock()
	res, req := rw.walkRes, rw.walkReq
	rw.mu.Unlock()
	if res == nil {
		return false
	}
	r, ok := <-res
	if !ok || r.idx < 0 {
		return false
	}
	rw.mu.Lock()
	state, size := rw.walkBufs[r.idx], rw.stateSize
	rw.mu.Unlock()
	if err := rw.runner.Unserialize(state, uint(size)); err != nil {
		return false
	}
	rw.mu.Lock()
	rw.popNewestLocked() // the entry just entered the core is now consumed
	rw.walkLast = r.idx
	rw.mu.Unlock()
	// Ask for the next state now: the worker decodes it during the frames
	// held between steps.
	req <- struct{}{}
	return true
}

// EndWalk stops the decode worker and re-anchors the encoder to the last state actually restored, which is exactly the source state of the next unpopped entry, so the remaining history stays decodeable.
func (rw *RewindBuffer) EndWalk() {
	rw.mu.Lock()
	stop, done, last := rw.walkStop, rw.walkDone, rw.walkLast
	rw.walkStop, rw.walkReq, rw.walkRes, rw.walkDone = nil, nil, nil, nil
	rw.walkLast = -1
	rw.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
	rw.mu.Lock()
	if last >= 0 {
		copy(rw.prevEnc, rw.walkBufs[last])
		rw.hasPrevEnc = true
	}
	rw.reseed = true
	rw.mu.Unlock()
}

// Reset drops all buffered history; the next capture becomes a keyframe.
func (rw *RewindBuffer) Reset() {
	rw.gen.Add(1)
	rw.mu.Lock()
	defer rw.mu.Unlock()
	rw.head, rw.tail = 0, 0
	rw.entryHead, rw.entryTail, rw.entryCount = 0, 0, 0
	rw.hasPrevEnc = false
	rw.hasPrevDec = false
	rw.reseed = true
}

// Drain waits until every queued capture has been committed or discarded. Rewind walks call it before their first step so no commit can land mid-walk and break the decode chain. Callers are serialized on the emulation goroutine; Drain is not safe to overlap with itself.
func (rw *RewindBuffer) Drain() {
	rw.mu.Lock()
	if rw.inFlight == 0 {
		rw.mu.Unlock()
		return
	}
	drained := make(chan struct{})
	rw.drained = drained
	rw.mu.Unlock()
	<-drained
}

// Close stops the worker after draining any queued captures. The queue is never closed, so a Capture racing Close parks on quit instead of panicking on a send to a closed channel.
func (rw *RewindBuffer) Close() {
	rw.EndWalk()
	if rw.queue == nil {
		return
	}
	rw.closeOnce.Do(func() { close(rw.quit) })
	<-rw.stopped
}

// xorInto sets dst[i] = a[i] ^ b[i]; a and b may alias dst.
func xorInto(dst, a, b []byte) {
	i := 0
	for ; i+8 <= len(dst); i += 8 {
		x := binary.LittleEndian.Uint64(a[i:]) ^ binary.LittleEndian.Uint64(b[i:])
		binary.LittleEndian.PutUint64(dst[i:], x)
	}
	for ; i < len(dst); i++ {
		dst[i] = a[i] ^ b[i]
	}
}

// --- Savestate slots ---

// SavestateSlot describes one savestate slot of a game.
type SavestateSlot struct {
	Slot         int
	Exists       bool
	HasThumbnail bool
	ModTime      time.Time
}

const (
	stateMagic      = "MNST"
	stateVersion    = 1
	stateHeaderSize = 16
)

// Savestate files are a fixed 16-byte header followed by one LZ4 block:
// magic "MNST", version byte, 3 reserved bytes, LE u32 raw size, 4 reserved.

// gameSaveDir is the folder holding one game's savestates. Keeping them apart rather than side by side in saves/ keeps games (and different versions of one game) from ever picking up each other's states.
func gameSaveDir(saveDir, title string) string {
	return filepath.Join(saveDir, title)
}

func stateFilePath(saveDir, title string, slot int) string {
	return filepath.Join(gameSaveDir(saveDir, title), fmt.Sprintf("st%d", slot))
}

func thumbnailPath(saveDir, title string, slot int) string {
	return filepath.Join(gameSaveDir(saveDir, title), fmt.Sprintf("st%d.png", slot))
}

// migrateSavestateLayout moves states written by older builds, which kept them side by side in saves/ as "<title>.st<N>", into the per-game folders this build uses. Running it on every start is safe: a moved file leaves nothing to match, and an existing destination is never overwritten so a newer state wins.
func migrateSavestateLayout(saveDir string) int {
	entries, err := os.ReadDir(saveDir)
	if err != nil {
		return 0
	}
	moved := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		thumb := strings.HasSuffix(name, ".png")
		base := strings.TrimSuffix(name, ".png")
		idx := strings.LastIndex(base, ".st")
		if idx <= 0 {
			continue
		}
		title, slot := base[:idx], base[idx+len(".st"):]
		if !allDigits(slot) {
			continue
		}
		dstName := "st" + slot
		if thumb {
			dstName += ".png"
		}
		dst := filepath.Join(gameSaveDir(saveDir, title), dstName)
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			continue
		}
		if err := os.Rename(filepath.Join(saveDir, name), dst); err != nil {
			continue
		}
		moved++
	}
	return moved
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// FindSavestates scans the game's save folder for its savestate slots. Slots are unlimited: the returned slice is indexed by slot number and extends to the highest slot found (empty when the game has no states). Files are matched by their exact "st<N>" name rather than globbed: titles routinely contain glob metacharacters, and a half-written "st2.tmp" must not count.
func FindSavestates(saveDir, title string) []SavestateSlot {
	entries, err := os.ReadDir(gameSaveDir(saveDir, title))
	if err != nil {
		return nil
	}
	type found struct {
		exists  bool
		thumb   bool
		modTime time.Time
	}
	bySlot := make(map[int]found)
	highest := -1
	const prefix = "st"
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		isThumb := strings.HasSuffix(name, ".png")
		num := strings.TrimSuffix(name, ".png")
		if !strings.HasPrefix(num, prefix) {
			continue
		}
		num = num[len(prefix):]
		if !allDigits(num) {
			continue
		}
		slot, err := strconv.Atoi(num)
		if err != nil || slot < 0 {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		entry := bySlot[slot]
		if isThumb {
			entry.thumb = true
		} else {
			entry.exists = true
			entry.modTime = info.ModTime()
		}
		bySlot[slot] = entry
		if slot > highest {
			highest = slot
		}
	}
	if highest < 0 {
		return nil
	}
	slots := make([]SavestateSlot, highest+1)
	for i := range slots {
		slots[i].Slot = i
		if entry, ok := bySlot[i]; ok {
			slots[i].Exists = entry.exists
			slots[i].HasThumbnail = entry.thumb
			slots[i].ModTime = entry.modTime
		}
	}
	return slots
}

// nextEmptySlot returns the first empty slot after the given slot, wrapping at the end. When every slot is occupied it returns the slot after 'after' — the rotation target. 'after' may be -1 for "before the first slot". nextEmptySlot returns the first free slot after the given one. When every slot up to the current end is occupied it returns len(slots), extending the unlimited slot list by one.
func nextEmptySlot(slots []SavestateSlot, after int) int {
	for slot := after + 1; slot < len(slots); slot++ {
		if !slots[slot].Exists {
			return slot
		}
	}
	return max(after+1, len(slots))
}

// previousStateSlot picks the preview after deleting the given slot: the nearest preceding state, else the newest survivor, or -1 when none are left.
func previousStateSlot(slots []SavestateSlot, deleted int) int {
	for i := min(deleted-1, len(slots)-1); i >= 0; i-- {
		if slots[i].Exists {
			return i
		}
	}
	if newest := newestSavestate(slots); newest != nil {
		return newest.Slot
	}
	return -1
}

// newestSavestate returns the most recently written existing slot, or nil when the game has no savestates.
func newestSavestate(slots []SavestateSlot) *SavestateSlot {
	var newest *SavestateSlot
	for i := range slots {
		s := &slots[i]
		if !s.Exists {
			continue
		}
		if newest == nil || s.ModTime.After(newest.ModTime) {
			newest = s
		}
	}
	return newest
}

// savestateThumbnailCandidates lists available game-version thumbnails, newest first, so cards can fall back past black or unreadable captures.
func savestateThumbnailCandidates(g GameEntry) []string {
	type candidate struct {
		path    string
		modTime time.Time
	}
	var candidates []candidate
	seen := make(map[string]bool)
	for _, version := range g.Versions {
		if version.Path == "" {
			continue
		}
		title := gameTitle(version.Path)
		for _, slot := range FindSavestates(g.SaveDir(), title) {
			if !slot.Exists || !slot.HasThumbnail {
				continue
			}
			path := thumbnailPath(g.SaveDir(), title, slot.Slot)
			if seen[path] {
				continue
			}
			seen[path] = true
			candidates = append(candidates, candidate{path: path, modTime: slot.ModTime})
		}
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		if c := b.modTime.Compare(a.modTime); c != 0 {
			return c
		}
		return strings.Compare(a.path, b.path)
	})
	paths := make([]string, len(candidates))
	for i, candidate := range candidates {
		paths[i] = candidate.path
	}
	return paths
}

// writeStateFile stores a serialized core state compressed behind the header, written to a temp file and renamed for crash-safe commits.
func writeStateFile(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create save folder: %w", err)
	}
	payload := make([]byte, stateHeaderSize+lz4.CompressBlockBound(len(raw)))
	var c lz4.Compressor
	n, err := c.CompressBlock(raw, payload[stateHeaderSize:])
	if err != nil {
		return fmt.Errorf("compress state: %w", err)
	}
	copy(payload, stateMagic)
	payload[4] = stateVersion
	binary.LittleEndian.PutUint32(payload[8:12], uint32(len(raw)))

	if err := writeFileAtomic(path, payload[:stateHeaderSize+n], 0644); err != nil {
		return fmt.Errorf("write state %s: %w", path, err)
	}
	return nil
}

// writeFileAtomic writes data to path through a temp file and rename, so a crash never leaves a truncated file behind. Update extraction and the art download keep their own writers: one runs under os.Root confinement, the other streams the response body.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// readStateFile loads and decompresses a state file, trusting the stored raw size so cores whose reported serialize size drifts still load.
func readStateFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read state %s: %w", path, err)
	}
	if len(data) < stateHeaderSize || string(data[:4]) != stateMagic {
		return nil, fmt.Errorf("not a minime savestate: %s", path)
	}
	if data[4] != stateVersion {
		return nil, fmt.Errorf("unsupported savestate version %d in %s", data[4], path)
	}
	// Clamp the declared size against a generous ceiling: a corrupt header
	// must not drive a multi-GB allocation before LZ4 rejects it.
	rawSize := binary.LittleEndian.Uint32(data[8:12])
	if rawSize > maxSavestateSize {
		return nil, fmt.Errorf("savestate declares %d bytes, over the %d byte limit: %s", rawSize, maxSavestateSize, path)
	}
	raw := make([]byte, rawSize)
	if _, err := lz4.UncompressBlock(data[stateHeaderSize:], raw); err != nil {
		return nil, fmt.Errorf("decompress state %s: %w", path, err)
	}
	return raw, nil
}

// scaleThumbnail downscales a rendered frame into a letterboxed thumbnail canvas with nearest-neighbor sampling.
func scaleThumbnail(f Frame) *image.RGBA {
	if f.Width <= 0 || f.Height <= 0 || len(f.RGBA) < f.Width*f.Height*4 {
		return nil
	}
	img := image.NewRGBA(image.Rect(0, 0, thumbnailWidth, thumbnailHeight))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{0, 0, 0, 255}), image.Point{}, draw.Src)

	scale := min(float64(thumbnailWidth)/float64(f.Width), float64(thumbnailHeight)/float64(f.Height))
	w := max(1, int(float64(f.Width)*scale))
	h := max(1, int(float64(f.Height)*scale))
	ox := (thumbnailWidth - w) / 2
	oy := (thumbnailHeight - h) / 2
	for y := range h {
		sy := min(f.Height-1, int(float64(y)/scale))
		src := f.RGBA[sy*f.Width*4:]
		for x := range w {
			sx := min(f.Width-1, int(float64(x)/scale))
			off := sx * 4
			img.SetRGBA(ox+x, oy+y, color.RGBA{src[off], src[off+1], src[off+2], 255})
		}
	}
	return img
}

// writeThumbnail encodes a frame's thumbnail as PNG.
func writeThumbnail(path string, f Frame) error {
	img := scaleThumbnail(f)
	if img == nil {
		return errors.New("no rendered frame to capture")
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return fmt.Errorf("encode thumbnail: %w", err)
	}
	if err := writeFileAtomic(path, buf.Bytes(), 0644); err != nil {
		return fmt.Errorf("write thumbnail %s: %w", path, err)
	}
	return nil
}

// --- Frame controller ---

// FrameConfig carries the dependencies of a new FrameController. Audio
// playback and the global tick rate are injected: the frame flow owns pacing
// policy, the session owns the audio hardware and the ebiten engine.
type FrameConfig struct {
	Core     coreRunner
	Input    *InputService
	FPS      float64
	Title    string
	SaveDir  string
	Snapshot func() Frame // latest rendered frame for thumbnails

	// suspendAudio pauses playback and drops buffered samples so audio from a
	// hold never plays; restoreAudio drops and resumes normal-speed playback.
	SuspendAudio func()
	RestoreAudio func()

	// Prof is the session's frame profiler, shared so core and pipeline stage
	// timings print on one line. Nil builds a private one.
	Prof *frameProfiler
}

// FrameController drives the per-tick frame flow for a running game: core
// runs, fast-forward and rewind holds, and savestate operations. All state is
// owned by the emulation goroutine except the rewind worker.
type FrameController struct {
	core     coreRunner
	input    *InputService
	snapshot func() Frame

	suspendAudio func()
	restoreAudio func()

	fps     float64
	title   string
	saveDir string

	rewind *RewindBuffer
	tick   int

	// cadence is the current rewind capture/playback spacing in core frames,
	// widened for cores whose serialized state is large enough that a capture
	// is a visible hitch on the emulation thread.
	cadence int

	// cachedStateSize is the core's serialized state size, refreshed by
	// stateSize every stateSizeProbeFrames ticks. Probing it per frame is
	// expensive for some cores (mGBA: ~5.5 ms).
	cachedStateSize int
	sizeProbe       int

	prof *frameProfiler

	ffHold     bool
	rewindHold bool
	stepPause  int // ticks remaining before the next rewind step

	// activeSlot is the slot the shortcut save action writes to and the menu
	// scrolls to: the first empty slot after the last used one. It advances
	// after every save so successive saves never land on the same slot.
	activeSlot int
}

// NewFrameController builds the frame-flow controller for a running game.
func NewFrameController(cfg FrameConfig) *FrameController {
	fc := &FrameController{
		core:         cfg.Core,
		input:        cfg.Input,
		snapshot:     cfg.Snapshot,
		suspendAudio: cfg.SuspendAudio,
		restoreAudio: cfg.RestoreAudio,
		fps:          cfg.FPS,
		title:        cfg.Title,
		saveDir:      cfg.SaveDir,
		rewind:       NewRewindBuffer(cfg.Core),
		cadence:      rewindCadenceFrames,
		prof:         cfg.Prof,
	}
	if fc.prof == nil {
		fc.prof = newFrameProfiler()
	}
	// Start saving after the newest state on disk, so a fresh session adds
	// states instead of overwriting one that already exists.
	slots := fc.Slots()
	after := -1
	if newest := newestSavestate(slots); newest != nil {
		after = newest.Slot
	}
	fc.activeSlot = nextEmptySlot(slots, after)
	return fc
}

// SetFPS updates the core refresh rate used to restore TPS after fast-forward.
func (fc *FrameController) SetFPS(fps float64) {
	fc.fps = fps
}

// FastForwarding reports whether the fast-forward hold is engaged. Cores may query it through ENVIRONMENT_GET_FASTFORWARDING.
func (fc *FrameController) FastForwarding() bool {
	return fc.ffHold
}

// Rate returns the core rate the emulation loop should pace itself to: the core's own refresh rate, or a multiple of it while fast-forward is held.
func (fc *FrameController) Rate() float64 {
	fps := fc.fps
	if fps <= 0 {
		fps = 60
	}
	if fc.ffHold {
		return fps * fastForwardSpeed
	}
	return fps
}

// Tick advances one emulation frame: it runs the core (or steps rewind back) according to the Menu+L1/R1 holds and captures rewind states at the cadence.
func (fc *FrameController) Tick() {
	rewindHeld, ffHeld := holdKeys(fc.rawMask())

	if rewindHeld {
		fc.enterRewind()
		fc.stepRewind()
		return
	}
	fc.exitRewind()

	if ffHeld {
		fc.enterFastForward()
		fc.runFrame()
		return
	}
	fc.exitFastForward()
	fc.runFrame()
}

func (fc *FrameController) rawMask() uint32 {
	if fc.input == nil {
		return 0
	}
	// The published mask, not RawState: this runs on the emulation goroutine.
	return fc.input.Snapshot()
}

// holdKeys reports the active hold-mode shortcuts from defaultShortcuts. The holds are mutually exclusive; rewind wins when both are held.
func holdKeys(mask uint32) (rewindHeld, ffHeld bool) {
	rewindHeld = shortcutHeld(mask, ShortcutRewind)
	ffHeld = !rewindHeld && shortcutHeld(mask, ShortcutFastForward)
	return rewindHeld, ffHeld
}

func (fc *FrameController) runFrame() {
	start := fc.prof.now()
	fc.core.Run()
	fc.prof.record(&fc.prof.core, start)

	size := fc.stateSize()
	fc.cadence = rewindCadence(size)
	fc.tick++
	if fc.tick >= fc.cadence {
		fc.tick = 0
		start = fc.prof.now()
		fc.rewind.Capture(size)
		fc.prof.record(&fc.prof.capture, start)
	}
}

// stateSizeProbeFrames spaces out the core size probe. The size is stable for
// a running game, but cores such as mGBA can report a new one mid-session, so
// it is refreshed about once a second instead of every frame: a probe is a
// call into the core and costs up to several milliseconds.
const stateSizeProbeFrames = 60

// stateSize returns the cached serialized state size, re-probing the core when the cache expires.
func (fc *FrameController) stateSize() int {
	if fc.sizeProbe <= 0 {
		start := fc.prof.now()
		fc.cachedStateSize = int(fc.core.SerializeSize())
		fc.prof.record(&fc.prof.size, start)
		fc.sizeProbe = stateSizeProbeFrames
	}
	fc.sizeProbe--
	return fc.cachedStateSize
}

// rewindCadence returns the capture spacing for the current state size. A capture serializes the whole machine state on the emulation thread, so a large-state core (mGBA, PCSX) pays several milliseconds every cadence; the default 16 frames turned that into a visible hitch. Widening the spacing trades rewind granularity for a steady frame rate.
func rewindCadence(size int) int {
	switch {
	case size >= 4<<20:
		return rewindCadenceFrames * 3
	case size >= 1<<20:
		return rewindCadenceFrames * 2
	}
	return rewindCadenceFrames
}

func (fc *FrameController) enterFastForward() {
	if fc.ffHold {
		return
	}
	// Rate reports the multiplied rate while the hold is engaged.
	fc.ffHold = true
	fc.pauseAudio()
}

func (fc *FrameController) exitFastForward() {
	if !fc.ffHold {
		return
	}
	fc.ffHold = false
	fc.flushAudio()
}

func (fc *FrameController) enterRewind() {
	if fc.rewindHold {
		return
	}
	fc.rewindHold = true
	// The newest buffered state is already a cadence behind; step immediately.
	fc.stepPause = fc.cadence - 1
	// Start the decode worker: it drains pending commits and then decodes
	// states ahead of playback, off the emulation goroutine.
	fc.rewind.StartWalk()
	fc.pauseAudio()
}

func (fc *FrameController) exitRewind() {
	if !fc.rewindHold {
		return
	}
	fc.rewindHold = false
	fc.rewind.EndWalk()
	fc.flushAudio()
}

// stepRewind steps back one buffered state per playback cadence, holding the current frame between steps so rewind plays at native speed.
func (fc *FrameController) stepRewind() {
	fc.stepPause++
	if fc.stepPause < fc.cadence {
		return
	}
	fc.stepPause = 0
	if fc.rewind.StepBack() {
		fc.core.Run() // render the restored state's frame
	}
}

// OnPause clears any active fast-forward or rewind hold. The caller owns TPS and audio playback while paused (menu, suspend).
func (fc *FrameController) OnPause() {
	fc.ffHold = false
	if fc.rewindHold {
		fc.rewindHold = false
		fc.rewind.EndWalk()
	}
	fc.flushAudio()
}

// Close stops the rewind capture and decode workers.
func (fc *FrameController) Close() {
	if fc.rewind != nil {
		fc.rewind.EndWalk()
		fc.rewind.Close()
	}
}

func (fc *FrameController) pauseAudio() {
	if fc.suspendAudio != nil {
		fc.suspendAudio()
	}
}

// flushAudio drops buffered samples so stale audio from a hold never plays, then resumes playback.
func (fc *FrameController) flushAudio() {
	if fc.restoreAudio != nil {
		fc.restoreAudio()
	}
}

// --- Savestate backend ---

// ActiveSlot returns the slot shortcut saves write to: the first empty slot after the last used one.
func (fc *FrameController) ActiveSlot() int {
	// After deleting the highest slots, clamp the shortcut target to the first
	// free index so a save never leaves a gap behind the last used slot.
	if n := len(fc.Slots()); fc.activeSlot > n {
		return n
	}
	return fc.activeSlot
}

// SetActiveSlot moves the shortcut save target, used by the save-slot cycle shortcuts. Slots are unlimited, so only a negative index is invalid.
func (fc *FrameController) SetActiveSlot(slot int) {
	if slot < 0 {
		return
	}
	fc.activeSlot = slot
}

// NewestSlot returns the most recently written existing slot, or -1 when the game has no savestates. Shortcut load restores it.
func (fc *FrameController) NewestSlot() int {
	if newest := newestSavestate(fc.Slots()); newest != nil {
		return newest.Slot
	}
	return -1
}

// SaveSavestate serializes the core into the active slot and captures a thumbnail, returning the slot used. The active slot then advances to the next empty one, so successive shortcut saves never overwrite a state.
func (fc *FrameController) SaveSavestate() (int, error) {
	slot := fc.ActiveSlot()
	return slot, fc.SaveSavestateSlot(slot)
}

// SaveSavestateSlot serializes the core into a specific slot, for menu saves where the user picked the slot. It never prompts for overwrite: the caller owns that decision.
func (fc *FrameController) SaveSavestateSlot(slot int) error {
	if slot < 0 {
		return fmt.Errorf("savestate slot %d out of range", slot)
	}
	raw := make([]byte, fc.core.SerializeSize())
	if err := fc.core.SerializeInto(raw); err != nil {
		return fmt.Errorf("serialize state: %w", err)
	}
	if err := writeStateFile(stateFilePath(fc.saveDir, fc.title, slot), raw); err != nil {
		return err
	}
	if fc.snapshot != nil {
		if err := writeThumbnail(thumbnailPath(fc.saveDir, fc.title, slot), fc.snapshot()); err != nil {
			return fmt.Errorf("capture thumbnail: %w", err)
		}
	}
	// Whatever slot was written becomes the last used one, so the next save
	// goes into the first empty slot after it.
	fc.activeSlot = nextEmptySlot(fc.Slots(), slot)
	return nil
}

// LoadSavestate restores a slot into the core and resets the rewind buffer.
func (fc *FrameController) LoadSavestate(slot int) error {
	if slot < 0 {
		return fmt.Errorf("savestate slot %d out of range", slot)
	}
	raw, err := readStateFile(stateFilePath(fc.saveDir, fc.title, slot))
	if err != nil {
		return err
	}
	// A state's size includes the cartridge's save area, which the core sizes
	// from the save type in effect. A game that has already picked its SRAM or
	// flash chip saves a state smaller than the same core asks for in a fresh
	// session, where the type is still autodetect, and mGBA copies a whole state
	// image out of the buffer and refuses a short one. The tail is harmless to
	// invent: the state records its own save type and the loader sizes the save
	// area from that, never from the buffer.
	need := int(fc.core.SerializeSize())
	if len(raw) > need {
		return fmt.Errorf("savestate slot %d holds %d bytes but this core needs only %d: it was written by a newer core",
			slot, len(raw), need)
	}
	if len(raw) < need {
		padded := make([]byte, need)
		copy(padded, raw)
		for i := len(raw); i < need; i++ {
			padded[i] = 0xFF // erased flash
		}
		raw = padded
	}
	if err := fc.core.Unserialize(raw, uint(len(raw))); err != nil {
		return fmt.Errorf("restore savestate slot %d: %w", slot, err)
	}
	fc.rewind.Reset()
	fc.flushAudio()
	return nil
}

// DeleteSavestate removes a slot's state and thumbnail.
func (fc *FrameController) DeleteSavestate(slot int) error {
	if slot < 0 {
		return fmt.Errorf("savestate slot %d out of range", slot)
	}
	for _, path := range []string{
		stateFilePath(fc.saveDir, fc.title, slot),
		thumbnailPath(fc.saveDir, fc.title, slot),
	} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("delete %s: %w", path, err)
		}
	}
	// Drop the game's folder once its last state is gone; Remove refuses a
	// folder that still holds a battery save or another slot.
	_ = os.Remove(gameSaveDir(fc.saveDir, fc.title))
	return nil
}

// CompactSavestates renumbers the existing slots so they sit without holes,
// like a stack: with slots 1, 2, 3 and 4, deleting 3 moves 4 into its place.
// The menu calls it only after the user quits the pause menu, so the deleted
// state stays visible while the menu is open.
func (fc *FrameController) CompactSavestates() error {
	next := 0
	for _, slot := range FindSavestates(fc.saveDir, fc.title) {
		if !slot.Exists {
			continue
		}
		if slot.Slot != next {
			if err := moveSavestate(fc.saveDir, fc.title, slot.Slot, next); err != nil {
				return err
			}
		}
		next++
	}
	// The shortcut save target is the first empty slot after the last state.
	fc.activeSlot = next
	return nil
}

// moveSavestate renames a slot's state and thumbnail files to another slot.
func moveSavestate(saveDir, title string, from, to int) error {
	pairs := [][2]string{
		{stateFilePath(saveDir, title, from), stateFilePath(saveDir, title, to)},
		{thumbnailPath(saveDir, title, from), thumbnailPath(saveDir, title, to)},
	}
	for _, p := range pairs {
		if _, err := os.Stat(p[0]); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if err := os.Rename(p[0], p[1]); err != nil {
			return fmt.Errorf("renumber %s: %w", p[0], err)
		}
	}
	return nil
}

// Slots reports the savestate slots of the running game.
func (fc *FrameController) Slots() []SavestateSlot {
	return FindSavestates(fc.saveDir, fc.title)
}

// Thumbnail decodes a slot's thumbnail, if present.
func (fc *FrameController) Thumbnail(slot int) (image.Image, bool) {
	if slot < 0 {
		return nil, false
	}
	img, err := decodeImageFile(thumbnailPath(fc.saveDir, fc.title, slot))
	if err != nil {
		return nil, false
	}
	return img, true
}

// pausedForTouch stops emulation around a call that touches core state (savestates must not race the emulation goroutine), then resumes unless the player had paused the game explicitly.
func (a *app) pausedForTouch(fn func() error) error {
	wasPaused := a.paused
	a.session.Pause()
	err := fn()
	if !wasPaused {
		a.session.Resume()
	}
	return err
}

// saveStateSlot serializes the running game into the active slot. Saving into an occupied slot asks for confirmation first, hosted by the pause menu.
func (a *app) saveStateSlot() {
	slot := a.session.ActiveStateSlot()
	slots := a.session.Slots()
	if slot >= 0 && slot < len(slots) && slots[slot].Exists {
		if a.menu != nil {
			a.session.Pause()
			a.menu.Open(true, a.session.Title())
			a.menu.PromptOverwriteSave(slot)
			return
		}
	}
	if err := a.pausedForTouch(func() error { return a.session.SaveStateSlot(slot) }); err != nil {
		a.osd.show(NoticeOptions{
			Title:     "Save Failed",
			Subtitle:  err.Error(),
			Placement: noticeTopLeft,
		})
		return
	}
	a.osd.show(NoticeOptions{
		Icon:      IconCheck,
		Title:     "State Saved",
		Subtitle:  fmt.Sprintf("Slot %d", slot+1),
		Placement: noticeTopLeft,
	})
}

// loadStateSlot restores the most recent savestate into the running game.
func (a *app) loadStateSlot() {
	slot := a.session.NewestStateSlot()
	if slot < 0 {
		a.osd.show(NoticeOptions{
			Title:     "No Save States",
			Placement: noticeTopLeft,
		})
		return
	}
	// Loading discards everything since the state was written, so the shortcut
	// asks first; the menu hosts the prompt while the game stays paused.
	if a.menu != nil {
		a.session.Pause()
		a.menu.Open(true, a.session.Title())
		a.menu.PromptLoadState(slot)
		return
	}
	if err := a.pausedForTouch(func() error { return a.session.LoadState(slot) }); err != nil {
		a.osd.show(NoticeOptions{
			Title:     "Load Failed",
			Subtitle:  err.Error(),
			Placement: noticeTopLeft,
		})
		return
	}
	a.osd.show(NoticeOptions{
		Icon:      IconCheck,
		Title:     "State Loaded",
		Subtitle:  fmt.Sprintf("Slot %d", slot+1),
		Placement: noticeTopLeft,
	})
}

// cycleSaveSlot moves the shortcut save target by dir and shows the new slot.
func (a *app) cycleSaveSlot(dir int) {
	// Walk the used slots plus the next free one; with no states yet that is
	// just slot 0.
	count := len(a.session.Slots()) + 1
	slot := (a.session.ActiveStateSlot() + dir + count) % count
	a.session.SetActiveStateSlot(slot)
	a.osd.show(NoticeOptions{
		Title:     "Save Slot",
		Subtitle:  fmt.Sprintf("Slot %d", slot+1),
		Placement: noticeBottomCenter,
	})
}

// togglePause freezes or resumes emulation without opening the menu.
func (a *app) togglePause() {
	a.paused = !a.paused
	if a.paused {
		a.session.Pause()
		a.osd.show(NoticeOptions{Title: "Paused", Placement: noticeBottomCenter})
		return
	}
	a.session.Resume()
	a.osd.show(NoticeOptions{Title: "Resumed", Placement: noticeBottomCenter})
}
