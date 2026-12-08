package main

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	textv2 "github.com/hajimehoshi/ebiten/v2/text/v2"
)

func TestButtonRepeater(t *testing.T) {
	now := time.Unix(0, 0)
	r := buttonRepeater{now: func() time.Time { return now }}
	const up = 1 << DeviceIDJoypadUp
	const down = 1 << DeviceIDJoypadDown

	// Edge detect: a held button reports once, not on every poll.
	if got := r.poll(up, DeviceIDJoypadUp); got != up {
		t.Fatalf("press = %d, want %d", got, up)
	}
	if got := r.poll(up, DeviceIDJoypadUp); got != 0 {
		t.Fatalf("held button re-reported: %d", got)
	}

	// No repeat before the 250ms delay elapses.
	now = now.Add(240 * time.Millisecond)
	if got := r.poll(up, DeviceIDJoypadUp); got != 0 {
		t.Fatal("repeat injected before the delay")
	}

	// After the delay, repeats come at the 60ms rate.
	now = now.Add(20 * time.Millisecond) // 260ms total
	if got := r.poll(up, DeviceIDJoypadUp); got != up {
		t.Fatal("no repeat after the delay")
	}
	now = now.Add(50 * time.Millisecond)
	if got := r.poll(up, DeviceIDJoypadUp); got != 0 {
		t.Fatal("repeat injected before the rate interval")
	}
	now = now.Add(15 * time.Millisecond)
	if got := r.poll(up, DeviceIDJoypadUp); got != up {
		t.Fatal("no repeat at the rate interval")
	}

	// Release clears repeat state; re-press is a fresh edge.
	now = now.Add(time.Second)
	if got := r.poll(0); got != 0 {
		t.Fatal("release reported a press")
	}
	if got := r.poll(down, DeviceIDJoypadUp, DeviceIDJoypadDown); got != down {
		t.Fatalf("new direction edge = %d, want %d", got, down)
	}
	now = now.Add(100 * time.Millisecond)
	if got := r.poll(down, DeviceIDJoypadUp, DeviceIDJoypadDown); got != 0 {
		t.Fatal("new direction repeated before the delay")
	}
	now = now.Add(200 * time.Millisecond)
	if got := r.poll(down, DeviceIDJoypadUp, DeviceIDJoypadDown); got != down {
		t.Fatal("new direction never repeated")
	}

	// reset seeds the mask: a button held before the reset (e.g. the one that
	// opened the menu) must not count as just-pressed afterwards.
	r.reset(up)
	if got := r.poll(up, DeviceIDJoypadUp); got != 0 {
		t.Fatal("held button counted as just-pressed after reset")
	}
}

func TestOSKShortcutsAndRollover(t *testing.T) {
	var k osk
	k.open("")

	// Left/right and up/down roll over at the keycap grid edges.
	if got := k.update(1 << DeviceIDJoypadLeft); got != oskNone || k.row != 1 || k.col != len(oskLayers[0][1])-1 {
		t.Fatalf("left rollover = row %d col %d, want row 1 col %d", k.row, k.col, len(oskLayers[0][1])-1)
	}
	k.update(1 << DeviceIDJoypadUp) // row 1 -> row 0
	if got := k.update(1 << DeviceIDJoypadUp); got != oskNone || k.row != len(oskLayers[0])-1 {
		t.Fatalf("up rollover = row %d, want %d", k.row, len(oskLayers[0])-1)
	}

	// Advertised physical shortcuts: R2 shift, L2 symbols, Y space, X backspace.
	k.update(1 << DeviceIDJoypadR2)
	if k.layer != 1 {
		t.Fatalf("R2 shift layer = %d, want 1", k.layer)
	}
	k.update(1 << DeviceIDJoypadR2)
	if k.layer != 0 {
		t.Fatalf("R2 unshift layer = %d, want 0", k.layer)
	}
	k.update(1 << DeviceIDJoypadL2)
	if k.layer != 2 {
		t.Fatalf("L2 symbols layer = %d, want 2", k.layer)
	}
	k.update(1 << DeviceIDJoypadL2)
	if k.layer != 0 {
		t.Fatalf("L2 letters layer = %d, want 0", k.layer)
	}
	k.update(1 << DeviceIDJoypadY)
	if k.text() != " " {
		t.Fatalf("Y space buffer = %q", k.text())
	}
	k.update(1 << DeviceIDJoypadX)
	if k.text() != "" {
		t.Fatalf("X backspace buffer = %q", k.text())
	}

	// SELECT reveals a masked password; Start submits and B cancels.
	k.update(1 << DeviceIDJoypadSelect)
	if !k.reveal {
		t.Fatal("SELECT did not toggle reveal")
	}
	if got := k.update(1 << DeviceIDJoypadStart); got != oskSubmit {
		t.Fatalf("Start event = %v, want oskSubmit", got)
	}
	if got := k.update(1 << DeviceIDJoypadB); got != oskCancel {
		t.Fatalf("B event = %v, want oskCancel", got)
	}
}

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
	o.show(NoticeOptions{Title: "State Saved", Duration: 3 * time.Second})
	now = now.Add(2 * time.Second)
	if !o.visible() {
		t.Fatal("osd expired before the explicit duration")
	}
	now = now.Add(time.Second)
	if o.visible() {
		t.Fatal("osd still visible past the explicit duration")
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

func TestWheelTitleStyleAndSizing(t *testing.T) {
	for i, source := range wheelFontSources {
		if source() == nil {
			t.Fatalf("wheel font %d did not load", i)
		}
	}

	seed := "gb\x00The Legend of Zelda"
	style := wheelStyle(seed)
	if style != wheelStyle(seed) {
		t.Fatal("wheel style changed for the same game")
	}
	if style.font < 0 || style.font >= len(wheelFontSources) {
		t.Fatalf("wheel font index out of range: %d", style.font)
	}

	box := image.Rect(0, 0, 180, 90)
	_, shortSize, _ := fitWheelTitle("Zelda", box, style)
	lines, longSize, face := fitWheelTitle("The Legend of Zelda: A Link to the Past", box, style)
	if shortSize <= longSize || longSize == 0 {
		t.Fatalf("title sizes short=%.1f, long=%.1f; expected the long title to shrink", shortSize, longSize)
	}
	if len(lines) < 2 {
		t.Fatalf("long title did not wrap: %q", lines)
	}
	for _, line := range lines {
		width, _ := textv2.Measure(line, face, 0)
		if width > float64(box.Dx()) {
			t.Errorf("wrapped line %q is %.1f wide, exceeds card width %d", line, width, box.Dx())
		}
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
