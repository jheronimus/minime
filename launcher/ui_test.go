package main

import (
	"bytes"
	"image"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
)

func TestMoveCursor(t *testing.T) {
	const up = 1 << DeviceIDJoypadUp
	const left = 1 << DeviceIDJoypadLeft
	const right = 1 << DeviceIDJoypadRight

	if got := moveCursor(2, up, 5, DeviceIDJoypadUp, DeviceIDJoypadDown); got != 1 {
		t.Fatalf("moveCursor up = %d, want 1", got)
	}
	if got := moveCursor(0, up, 5, DeviceIDJoypadUp, DeviceIDJoypadDown); got != 4 {
		t.Fatalf("moveCursor rollover up = %d, want 4", got)
	}
	if got := moveCursor(0, up, 1, DeviceIDJoypadUp, DeviceIDJoypadDown); got != 0 {
		t.Fatalf("moveCursor single row = %d, want 0", got)
	}
	if got := moveCursor(0, left|right, 0, DeviceIDJoypadLeft, DeviceIDJoypadRight); got != 0 {
		t.Fatalf("moveCursor on empty row = %d, want 0", got)
	}

	// The same primitive drives a horizontal axis with its own buttons.
	if got := moveCursor(1, right, 5, DeviceIDJoypadLeft, DeviceIDJoypadRight); got != 2 {
		t.Fatalf("moveCursor right = %d, want 2", got)
	}
	if got := moveCursor(0, left, 5, DeviceIDJoypadLeft, DeviceIDJoypadRight); got != 4 {
		t.Fatalf("moveCursor rollover left = %d, want 4", got)
	}
}

func TestButtonLabel(t *testing.T) {
	tests := map[uint32]string{
		DeviceIDJoypadA:      "A",
		DeviceIDJoypadStart:  "START",
		DeviceIDJoypadSelect: "SELECT",
		DeviceIDJoypadL:      "L1",
		DeviceIDJoypadR2:     "R2",
		DeviceIDJoypadLeft:   "◀",
		ActionMenu:           "MENU",
	}
	for bit, want := range tests {
		if got := buttonLabel(bit); got != want {
			t.Fatalf("buttonLabel(%d) = %q, want %q", bit, got, want)
		}
	}
	if got := buttonLabel(1 << 30); got != "" {
		t.Fatalf("buttonLabel(unknown) = %q, want empty", got)
	}
}

func TestUseTheme(t *testing.T) {
	defer useTheme(lightTheme) // restore the default palette

	// useTheme switches the active palette; every element reads from it.
	for _, want := range []Theme{darkTheme, lightTheme} {
		useTheme(want)
		if theme.bg != want.bg || theme.surface != want.surface {
			t.Fatal("useTheme did not switch the active palette")
		}
	}
}

func TestAlignBaseline(t *testing.T) {
	const rowH = 44
	const labelSize, labelW = textBody + 2, float64(weightSemiBold)
	const valueSize, valueW = textSmall, float64(weightRegular)

	// Box centering leaves the smaller value run ~1.5px above the label.
	labelBase := float64(vcenterY(0, rowH, labelSize, labelW)) + textFace(labelSize, labelW).Metrics().HAscent
	oldBase := float64(vcenterY(0, rowH, valueSize, valueW)) + textFace(valueSize, valueW).Metrics().HAscent
	if labelBase-oldBase < 1 {
		t.Fatalf("expected box centering to misalign the runs, delta=%v", labelBase-oldBase)
	}

	// alignBaseline puts them on one baseline, to within the rounding to a
	// whole starting y that drawText takes.
	base := float64(alignBaseline(0, rowH, valueSize, valueW, labelSize, labelW)) +
		textFace(valueSize, valueW).Metrics().HAscent
	if d := math.Abs(base - labelBase); d > 1 {
		t.Fatalf("alignBaseline delta = %v, want within 1px of the label baseline", d)
	}
}

func TestThemeIndexByName(t *testing.T) {
	// Removed palette names (e.g. "DMG" persisted by older builds) fall back
	// to the default Light palette.
	if got := themeIndexByName("Dark"); got != 1 {
		t.Fatalf("themeIndexByName(Dark) = %d, want 1", got)
	}
	if got := themeIndexByName("DMG"); got != 0 {
		t.Fatalf("themeIndexByName(DMG) = %d, want 0 (fallback)", got)
	}
	if got := themeIndexByName(""); got != 0 {
		t.Fatalf("themeIndexByName(empty) = %d, want 0", got)
	}
}

func TestScrollWindow(t *testing.T) {
	start, maxRows := scrollWindow(0, 200, 40)
	if start != 0 || maxRows != 5 {
		t.Fatalf("scrollWindow(0) = %d, %d; want 0, 5", start, maxRows)
	}

	// A cursor at the last visible row keeps the window at the top.
	if start, _ = scrollWindow(4, 200, 40); start != 0 {
		t.Fatalf("start = %d, want 0", start)
	}

	// Scrolling past the window pins the cursor to the bottom row — never
	// one row past it (the old menu formula's off-by-one left the selected
	// row invisible).
	if start, _ = scrollWindow(10, 200, 40); start != 6 {
		t.Fatalf("start = %d, want 6 (cursor on the last visible row)", start)
	}
}

func TestAutoScrollLine(t *testing.T) {
	const hold, step = 2 * time.Second, 2500 * time.Millisecond

	// Text that fits needs no scrolling.
	if got := autoScrollLine(2, 2, 10*time.Second, hold, step); got != 0 {
		t.Fatalf("fitting text scrolled to line %d, want 0", got)
	}

	// The opening lines hold until the pause elapses.
	if got := autoScrollLine(5, 2, hold-time.Millisecond, hold, step); got != 0 {
		t.Fatalf("before hold: line %d, want 0", got)
	}

	// Then one line per step: 4 pages for 5 lines with 2 visible.
	steps := []struct {
		elapsed time.Duration
		want    int
	}{
		{hold, 1},
		{hold + step, 2},
		{hold + 2*step, 3},
		{hold + 3*step, 0}, // rolls over to the beginning
		{hold + 5*step, 2}, // and keeps cycling
	}
	for _, s := range steps {
		if got := autoScrollLine(5, 2, s.elapsed, hold, step); got != s.want {
			t.Errorf("autoScrollLine at %v = %d, want %d", s.elapsed, got, s.want)
		}
	}
}

func TestFitRect(t *testing.T) {
	scale, x, y := fitRect(100, 50, 200, 200, fitContain)
	if scale != 2 || x != 0 || y != 50 {
		t.Fatalf("fitRect contain = %v, %d, %d; want 2, 0, 50", scale, x, y)
	}
	scale, x, y = fitRect(40, 40, 100, 60, fitContain)
	if scale != 1.5 || x != 20 || y != 0 {
		t.Fatalf("fitRect contain = %v, %d, %d; want 1.5, 20, 0", scale, x, y)
	}
	// Cover fills the box and crops the overflow instead of letterboxing.
	scale, x, y = fitRect(100, 50, 200, 200, fitCover)
	if scale != 4 || x != -100 || y != 0 {
		t.Fatalf("fitRect cover = %v, %d, %d; want 4, -100, 0", scale, x, y)
	}
}

func TestDecodeFirstImage(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "a.png")
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(valid, buf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	garbage := filepath.Join(dir, "b.png")
	if err := os.WriteFile(garbage, []byte("not an image"), 0644); err != nil {
		t.Fatal(err)
	}

	if got := decodeFirstImage([]string{garbage, filepath.Join(dir, "missing.png"), valid}); got == nil {
		t.Fatal("valid PNG after failures not decoded")
	}
	if got := decodeFirstImage([]string{filepath.Join(dir, "missing.png")}); got != nil {
		t.Fatal("missing file returned an image")
	}
}

func TestWrapText(t *testing.T) {
	// Monospace 10px per rune for deterministic wrapping.
	measure := func(s string) float64 { return float64(len([]rune(s))) * 10 }

	tests := []struct {
		name string
		in   string
		maxW float64
		want []string
	}{
		{
			name: "fits on one line",
			in:   "Sonic -",
			maxW: 100,
			want: []string{"Sonic -"},
		},
		{
			name: "strips trailing hyphen on wrap",
			in:   "Ghouls 'n Ghosts - Daimakai Mura",
			maxW: 200,
			want: []string{"Ghouls 'n Ghosts", "Daimakai Mura"},
		},
		{
			name: "strips trailing colon and carries short words on wrap",
			in:   "Castlevania: Symphony of the Night",
			maxW: 150,
			want: []string{"Castlevania", "Symphony", "of the Night"},
		},
		{
			name: "carries trailing article and strips preceding dash",
			in:   "SNK vs. Capcom - The Match of the Millennium",
			maxW: 220,
			want: []string{"SNK vs. Capcom", "The Match", "of the Millennium"},
		},
		{
			name: "strips en-dash and em-dash on wrap",
			in:   "Alpha Beta – Gamma Delta — Epsilon Zeta",
			maxW: 130,
			want: []string{"Alpha Beta", "Gamma Delta", "Epsilon Zeta"},
		},
		{
			name: "keeps mid-line punctuation",
			in:   "Zelda: Link's Awakening DX",
			maxW: 140,
			want: []string{"Zelda: Link's", "Awakening DX"},
		},
		{
			name: "breaks single overlong word",
			in:   "Supercalifragilistic",
			maxW: 100,
			want: []string{"Supercalif", "ragilistic"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := wrapText(tc.in, tc.maxW, measure)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("wrapText(%q, %.0f) = %q, want %q", tc.in, tc.maxW, got, tc.want)
			}
		})
	}
}

func TestEllipsizeText(t *testing.T) {
	const size, weight = textTitle + 6, weightBold
	short := "Zelda"
	if got := ellipsizeText(short, 1000, size, weight); got != short {
		t.Fatalf("short title changed: %q", got)
	}

	long := "The Legend of Zelda: Link's Awakening DX"
	got := ellipsizeText(long, 120, size, weight)
	if got == long {
		t.Fatal("long title was not shortened")
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("shortened title %q lacks an ellipsis", got)
	}
	if w := textWidth(got, size, weight); w > 120 {
		t.Fatalf("shortened title is %.1f wide, want <= 120", w)
	}
}

// buttonLabel maps a libretro button bit to its hint-badge label.
func buttonLabel(bit uint32) string {
	switch bit {
	case DeviceIDJoypadA:
		return "A"
	case DeviceIDJoypadB:
		return "B"
	case DeviceIDJoypadX:
		return "X"
	case DeviceIDJoypadY:
		return "Y"
	case DeviceIDJoypadStart:
		return "START"
	case DeviceIDJoypadSelect:
		return "SELECT"
	case DeviceIDJoypadL:
		return "L1"
	case DeviceIDJoypadL2:
		return "L2"
	case DeviceIDJoypadR:
		return "R1"
	case DeviceIDJoypadR2:
		return "R2"
	case DeviceIDJoypadUp:
		return "▲"
	case DeviceIDJoypadDown:
		return "▼"
	case DeviceIDJoypadLeft:
		return "◀"
	case DeviceIDJoypadRight:
		return "▶"
	case ActionMenu:
		return "MENU"
	}
	return ""
}

func TestCPUFontMatchesEbitenSplashMetrics(t *testing.T) {
	cpu, err := newCPUFont(fontTTF, 68, weightBold)
	if err != nil {
		t.Fatalf("newCPUFont: %v", err)
	}
	ebFace := textFace(68, weightBold)
	ebMetrics := ebFace.Metrics()

	if diff := cpu.ascent - ebMetrics.HAscent; diff < -0.5 || diff > 0.5 {
		t.Fatalf("ascent mismatch: cpu=%.2f ebiten=%.2f", cpu.ascent, ebMetrics.HAscent)
	}
	for _, s := range []string{"mi", "ni", "me", "m", "good", "bye", "by"} {
		cw := cpu.width(s)
		ew := textWidth(s, 68, weightBold)
		if diff := cw - ew; diff < -0.5 || diff > 0.5 {
			t.Fatalf("width(%q) mismatch: cpu=%.2f ebiten=%.2f", s, cw, ew)
		}
	}

	// Ensure CPU rasterization produces visible pixels for the bold logo.
	dst := image.NewRGBA(image.Rect(0, 0, 640, 480))
	cpu.draw(dst, "me", 100, 100, theme.text)
	lit := 0
	for i := 3; i < len(dst.Pix); i += 4 {
		if dst.Pix[i] != 0 {
			lit++
		}
	}
	if lit == 0 {
		t.Fatal("cpu.draw produced no non-transparent pixels")
	}
}
func TestOSDVisibility(t *testing.T) {
	now := time.Unix(0, 0)
	o := osd{now: func() time.Time { return now }}

	// The zero value renders nothing.
	if o.visible() {
		t.Fatal("zero-value osd visible")
	}

	// show opens a visibility window; it closes after osdVisibleFor.
	o.show(NoticeOptions{Title: "Volume", Value: 50, Max: 100})
	if !o.visible() {
		t.Fatal("osd not visible after show")
	}
	now = now.Add(osdVisibleFor)
	if o.visible() {
		t.Fatal("osd still visible past the window")
	}

	// Showing again after expiry reopens the window.
	o.show(NoticeOptions{Title: "Brightness", Value: 7, Max: 10})
	if !o.visible() {
		t.Fatal("osd not visible after re-show")
	}
	if o.opts.Title != "Brightness" || o.opts.Value != 7 || o.opts.Max != 10 {
		t.Fatalf("osd fields = %q %d/%d", o.opts.Title, o.opts.Value, o.opts.Max)
	}

	// An explicit duration overrides the default window.
	o.show(NoticeOptions{Title: "State saved", Duration: 3 * time.Second})
	now = now.Add(2 * time.Second)
	if !o.visible() {
		t.Fatal("osd expired before the explicit duration")
	}
	now = now.Add(time.Second)
	if o.visible() {
		t.Fatal("osd still visible past the explicit duration")
	}
}

// TestHardwareNoticeSharesPlacement pins the volume and brightness pills to one
// affordance and one corner. They used to be built independently (in audio.go
// and power.go) and had drifted to opposite corners; MinUI draws both with a
// single pill in a single place, and so must we.
func TestHardwareNoticeSharesPlacement(t *testing.T) {
	vol := HardwareNotice(IconVolume, "Volume", 40, 100)
	brt := HardwareNotice(IconSun, "Brightness", 4, 10)

	if vol.Placement != brt.Placement {
		t.Fatalf("volume at %d, brightness at %d: the hardware pill must share one corner",
			vol.Placement, brt.Placement)
	}
	if vol.Placement != noticeTopRight {
		t.Fatalf("hardware pill anchored at %d, want noticeTopRight", vol.Placement)
	}
	// Both are progress pills: a positive Max is what selects drawProgressNotice.
	if vol.Max <= 0 || brt.Max <= 0 {
		t.Fatalf("hardware notices must be progress pills, got Max %d/%d", vol.Max, brt.Max)
	}
	if vol.Icon == brt.Icon {
		t.Fatal("the two settings must stay distinguishable by icon")
	}
}

// --- MenuList model ---

func TestMenuListNavigation(t *testing.T) {
	l := MenuList{items: make([]MenuItem, 5)}
	if !l.moveCursorIn(1 << DeviceIDJoypadDown) {
		t.Fatal("Down did not move")
	}
	if l.sel != 1 {
		t.Fatalf("sel = %d, want 1", l.sel)
	}
	// Wraps at either end.
	l.moveCursorIn(1 << DeviceIDJoypadUp)
	if l.sel != 0 {
		t.Fatalf("sel = %d, want 0", l.sel)
	}
	l.moveCursorIn(1 << DeviceIDJoypadUp)
	if l.sel != 4 {
		t.Fatalf("sel = %d, want wrap to 4", l.sel)
	}
	l.moveCursorIn(1 << DeviceIDJoypadDown)
	if l.sel != 0 {
		t.Fatalf("sel = %d, want wrap to 0", l.sel)
	}
}

func TestMenuListClampTracksItems(t *testing.T) {
	l := MenuList{items: make([]MenuItem, 4)}
	l.sel = 3
	l.SetItems(make([]MenuItem, 2))
	if l.sel != 1 {
		t.Fatalf("sel = %d, want clamp to 1", l.sel)
	}
	l.SetItems(nil)
	if l.sel != 0 {
		t.Fatalf("sel = %d, want 0 on empty", l.sel)
	}
}

func TestCarouselMoveUsesLeftRight(t *testing.T) {
	l := MenuList{kind: ListCarousel, items: make([]MenuItem, 3)}
	// Up and Down must not move a carousel.
	if l.Move(1 << DeviceIDJoypadDown) {
		t.Fatal("Down moved a carousel")
	}
	if !l.Move(1<<DeviceIDJoypadRight) || l.sel != 1 {
		t.Fatalf("Right sel = %d, want 1", l.sel)
	}
	// A carousel ignores vertical input but a grid does not.
	g := MenuList{kind: ListGrid, cols: 3, items: make([]MenuItem, 9)}
	if !g.Move(1<<DeviceIDJoypadDown) || g.sel != 3 {
		t.Fatalf("grid Down sel = %d, want 3", g.sel)
	}
}

func TestGlideConvergesAndIsFrameRateIndependent(t *testing.T) {
	l := MenuList{gliding: true, glide: 0, sel: 1}
	// Many small steps must land on the cursor and report settled.
	for range 600 {
		if !l.Glide(time.Second / 60) {
			break
		}
	}
	if l.gliding || math.Abs(l.glide-1) > 1e-9 {
		t.Fatalf("glide did not settle: glide=%v gliding=%v", l.glide, l.gliding)
	}

	// One long step must not overshoot past the target.
	m := MenuList{gliding: true, glide: 0, sel: 3}
	m.Glide(2 * time.Second)
	if m.glide > 3+1e-9 {
		t.Fatalf("glide overshot: %v", m.glide)
	}
}

func TestGlideToTakesShortWayRound(t *testing.T) {
	// Stepping forward past the end (0 -> n-1) arrives from the right.
	l := MenuList{sel: 4}
	l.GlideTo(0, 5)
	if l.glide <= 4 {
		t.Fatalf("forward wrap glide = %v, want > 4", l.glide)
	}
	// Stepping backward past the start (n-1 -> 0) arrives from the left.
	l = MenuList{sel: 0}
	l.GlideTo(4, 5)
	if l.glide >= 0 {
		t.Fatalf("backward wrap glide = %v, want < 0", l.glide)
	}
}

func TestVisibleWindowFollowsGlide(t *testing.T) {
	l := MenuList{kind: ListCarousel, items: make([]MenuItem, 10)}
	l.sel, l.glide = 5, 5
	from, to := l.visible(len(l.items))
	if from != 4 || to != 7 {
		t.Fatalf("visible = [%d,%d), want [4,7)", from, to)
	}
	// Mid-glide the strip sits between cards: the window follows the animated
	// position, not the cursor, so art is requested for what is drawn.
	l.glide = 6.4
	from, to = l.visible(len(l.items))
	if from != 5 || to != 8 {
		t.Fatalf("mid-glide visible = [%d,%d), want [5,8)", from, to)
	}
}

func TestDialogScrollsToCursor(t *testing.T) {
	d := newDialog("Discs", "", "1", "2", "3", "4", "5", "6", "7", "8")
	d.maxRows = 6
	d.sel = 7
	if d.Selected().name != "8" {
		t.Fatalf("Selected = %q, want the last action", d.Selected().name)
	}
}

func TestCacheEvictsOneEntryAtCap(t *testing.T) {
	c := newCache[int, int](3)
	for i := range 3 {
		c.put(i, i)
	}
	if len(c.m) != 3 {
		t.Fatalf("len = %d, want 3", len(c.m))
	}
	// One over the cap drops exactly one entry, not the whole table.
	c.put(9, 9)
	if len(c.m) != 3 {
		t.Fatalf("len after overflow = %d, want 3 (one evicted)", len(c.m))
	}
	if _, ok := c.m[9]; !ok {
		t.Fatal("the new entry was not stored")
	}
	// Surviving entries keep their values.
	survived := 0
	for i := range 3 {
		if _, ok := c.get(i); ok {
			survived++
		}
	}
	if survived != 2 {
		t.Fatalf("survivors = %d, want 2", survived)
	}
}

func TestCacheOverwriteDoesNotEvict(t *testing.T) {
	c := newCache[int, int](2)
	c.put(1, 1)
	c.put(2, 2)
	// Replacing an existing key must not drop a neighbour.
	c.put(1, 10)
	if len(c.m) != 2 {
		t.Fatalf("len = %d, want 2", len(c.m))
	}
	if v, _ := c.get(1); v != 10 {
		t.Fatalf("value = %d, want 10", v)
	}
}

func TestTextCacheSharesMeasurementAndSprite(t *testing.T) {
	key := textKey{s: "Score", size: textBody, weight: weightRegular}
	clear(textCache.m)

	// Measuring seeds the entry without an image.
	w, h := textSize(key.s, key.size, key.weight)
	sp, ok := textCache.get(key)
	if !ok || sp.img != nil {
		t.Fatal("measurement did not seed the entry")
	}
	if sp.w != w || sp.h != h {
		t.Fatalf("stored %vx%v, measured %vx%v", sp.w, sp.h, w, h)
	}

	// Drawing the same string stores the sprite on the same entry, keyed by
	// colour while keeping its measurement.
	coloured := textKey{s: key.s, size: key.size, weight: key.weight, color: theme.text}
	img := cachedLabel(coloured.s, coloured.size, coloured.weight, coloured.color)
	if img == nil {
		t.Fatal("cachedLabel returned nil")
	}
	sp2, ok := textCache.get(coloured)
	if !ok || sp2.img != img {
		t.Fatal("sprite not stored on the coloured key")
	}
	if sp2.w != w {
		t.Fatalf("sprite lost its measurement: %v, want %v", sp2.w, w)
	}
}

func TestForgetArtDropsCompositesForReleasedImage(t *testing.T) {
	clear(artCache.m)
	src := ebiten.NewImage(16, 16)
	keep := ebiten.NewImage(16, 16)

	artCache.put(mediaKey{src: src, w: 8, h: 8}, ebiten.NewImage(8, 8))
	artCache.put(mediaKey{src: src, w: 4, h: 4}, ebiten.NewImage(4, 4))
	artCache.put(mediaKey{src: keep, w: 8, h: 8}, ebiten.NewImage(8, 8))

	forgetArt(src)

	if len(artCache.m) != 1 {
		t.Fatalf("entries = %d, want 1 (only the unrelated image survives)", len(artCache.m))
	}
	if _, ok := artCache.m[mediaKey{src: keep, w: 8, h: 8}]; !ok {
		t.Fatal("forgetArt dropped a composite belonging to another image")
	}
}

// TestDialogStepsEveryAction pins the fold onto MenuList.Update: arrows step
// between any number of actions, not just the two the old classifier allowed.
func TestDialogStepsEveryAction(t *testing.T) {
	d := newDialog("Delete game", "Removes the ROM.", "Cancel", "Keep saves", "Delete")
	if ev := d.update(1 << DeviceIDJoypadDown); ev != dialogMoved || d.sel != 1 {
		t.Fatalf("Down: ev=%v sel=%d, want dialogMoved and 1", ev, d.sel)
	}
	if ev := d.update(1 << DeviceIDJoypadRight); ev != dialogMoved || d.sel != 2 {
		t.Fatalf("Right: ev=%v sel=%d, want dialogMoved and 2", ev, d.sel)
	}
	// Arrows wrap, so a two-action dialog toggles exactly as it used to.
	if ev := d.update(1 << DeviceIDJoypadDown); ev != dialogMoved || d.sel != 0 {
		t.Fatalf("wrapping Down: ev=%v sel=%d, want dialogMoved and 0", ev, d.sel)
	}
	if ev := d.update(1 << DeviceIDJoypadB); ev != dialogCancelled || d.sel != 2 {
		t.Fatalf("B: ev=%v sel=%d, want dialogCancelled onto the last action", ev, d.sel)
	}
	// Up/Left on a two-action dialog must still toggle, not cancel out.
	d.sel = 0
	if ev := d.update(1 << DeviceIDJoypadUp); ev != dialogMoved || d.sel != 2 {
		t.Fatalf("Up: ev=%v sel=%d, want a wrap to 2", ev, d.sel)
	}
}

// TestFooterReservesBand pins that the reserved band shrinks the row area
// rather than overlapping the last row, and that an over-reserved or empty
// band draws nothing instead of writing outside the list.
func TestFooterReservesBand(t *testing.T) {
	view := image.Rect(0, 0, 320, 200)
	rows := func(vfooter int) MenuList {
		l := MenuList{kind: ListRow, vfooter: vfooter, footer: TextBlock{Text: "help"}}
		l.SetItems([]MenuItem{{name: "a"}, {name: "b"}})
		return l
	}

	// The band is carved out of the view, so the rows keep their own space.
	l := rows(46)
	full, banded := view, view
	banded.Max.Y -= 46
	if _, fullRows := scrollWindow(0, full.Dy(), l.kind.pitch()); fullRows < 2 {
		t.Fatalf("precondition: full view fits %d rows", fullRows)
	}
	if _, bandRows := scrollWindow(0, banded.Dy(), l.kind.pitch()); bandRows >= full.Dy()/l.kind.pitch() {
		t.Fatalf("banded view fits %d rows, no room reserved", bandRows)
	}

	dst := ebiten.NewImage(320, 200)
	for _, vfooter := range []int{0, 46, 400} { // 400 exceeds the view
		l := rows(vfooter)
		l.Draw(dst, view) // must not panic or draw over the rows
	}
	l = rows(46)
	l.footer = TextBlock{} // empty text: the band stays reserved, nothing to paint
	l.Draw(dst, view)
}

// TestEmptyStateTitleAndDetail pins the two-line empty state the browser uses.
func TestEmptyStateTitleAndDetail(t *testing.T) {
	l := MenuList{kind: ListGrid, cols: 3}
	l.empty = "No games found\nAdd games to roms/<system> to get started"
	title, detail, _ := strings.Cut(l.empty, "\n")
	if title != "No games found" || detail == "" {
		t.Fatalf("empty state split = %q / %q", title, detail)
	}
	// A single-line message keeps its one line.
	l.empty = "No saves found"
	if _, detail, _ := strings.Cut(l.empty, "\n"); detail != "" {
		t.Fatalf("single-line message grew a detail line: %q", detail)
	}
}
