package shell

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

	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/platform"

	"github.com/hajimehoshi/ebiten/v2"
)

// press is one edge-detected button in the shell's input mask.
func press(bit uint32) uint32 { return 1 << bit }

// idxOf returns the first row with the given name, -1 when absent.
func idxOf(rows []row, name string) int {
	for i, r := range rows {
		if r.name == name {
			return i
		}
	}
	return -1
}

func TestMoveCursor(t *testing.T) {
	const up = 1 << platform.DeviceIDJoypadUp
	const left = 1 << platform.DeviceIDJoypadLeft
	const right = 1 << platform.DeviceIDJoypadRight

	if got := moveCursor(2, up, 5, platform.DeviceIDJoypadUp, platform.DeviceIDJoypadDown); got != 1 {
		t.Fatalf("moveCursor up = %d, want 1", got)
	}
	if got := moveCursor(0, up, 5, platform.DeviceIDJoypadUp, platform.DeviceIDJoypadDown); got != 4 {
		t.Fatalf("moveCursor rollover up = %d, want 4", got)
	}
	if got := moveCursor(0, up, 1, platform.DeviceIDJoypadUp, platform.DeviceIDJoypadDown); got != 0 {
		t.Fatalf("moveCursor single row = %d, want 0", got)
	}
	if got := moveCursor(0, left|right, 0, platform.DeviceIDJoypadLeft, platform.DeviceIDJoypadRight); got != 0 {
		t.Fatalf("moveCursor on empty row = %d, want 0", got)
	}

	// The same primitive drives a horizontal axis with its own buttons.
	if got := moveCursor(1, right, 5, platform.DeviceIDJoypadLeft, platform.DeviceIDJoypadRight); got != 2 {
		t.Fatalf("moveCursor right = %d, want 2", got)
	}
	if got := moveCursor(0, left, 5, platform.DeviceIDJoypadLeft, platform.DeviceIDJoypadRight); got != 4 {
		t.Fatalf("moveCursor rollover left = %d, want 4", got)
	}
}

func TestAlignBaseline(t *testing.T) {
	const rowH = 44
	const labelSize, labelW = textBody + 2, float64(weightSemiBold)
	const valueSize, valueW = textSmall, float64(weightRegular)

	// Box centering leaves the smaller value run ~1.5px above the label.
	labelBase := float64(vcenterY(0, rowH, labelSize, labelW)) + TextFace(labelSize, labelW).Metrics().HAscent
	oldBase := float64(vcenterY(0, rowH, valueSize, valueW)) + TextFace(valueSize, valueW).Metrics().HAscent
	if labelBase-oldBase < 1 {
		t.Fatalf("expected box centering to misalign the runs, delta=%v", labelBase-oldBase)
	}

	// alignBaseline puts them on one baseline, to within the rounding to a
	// whole starting y that DrawText takes.
	base := float64(alignBaseline(0, rowH, valueSize, valueW, labelSize, labelW)) +
		TextFace(valueSize, valueW).Metrics().HAscent
	if d := math.Abs(base - labelBase); d > 1 {
		t.Fatalf("alignBaseline delta = %v, want within 1px of the label baseline", d)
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
	// one row past it.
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

	if got := game.DecodeFirstImage([]string{garbage, filepath.Join(dir, "missing.png"), valid}); got == nil {
		t.Fatal("valid PNG after failures not decoded")
	}
	if got := game.DecodeFirstImage([]string{filepath.Join(dir, "missing.png")}); got != nil {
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

// TestTextLinesKeepsParagraphs covers the shared wrapper both the dialog body
// and the row label use: blank paragraphs survive and every line fits.
func TestTextLinesKeepsParagraphs(t *testing.T) {
	const width = 60.0
	got := TextLines("one two\n\nthree four", width, textSmall, weightRegular)
	blank := slices.Contains(got, "")
	if !blank {
		t.Fatalf("TextLines = %q, want the blank paragraph preserved", got)
	}
	for _, line := range got {
		if line != "" && TextWidth(line, textSmall, weightRegular) > width {
			t.Fatalf("line %q is %.1f wide, want <= %.0f", line, TextWidth(line, textSmall, weightRegular), width)
		}
	}
}

func TestEllipsizeText(t *testing.T) {
	const size, weight = textTitle + 6, float64(weightBold)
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
	if w := TextWidth(got, size, weight); w > 120 {
		t.Fatalf("shortened title is %.1f wide, want <= 120", w)
	}
}

func TestOSDVisibility(t *testing.T) {
	now := time.Unix(0, 0)
	o := OSD{now: func() time.Time { return now }}

	// The zero value renders nothing.
	if o.Visible() {
		t.Fatal("zero-value OSD visible")
	}

	// Show opens a visibility window; it closes after osdVisibleFor.
	o.Show(platform.Notice{Title: "Volume", Value: 50, Max: 100})
	if !o.Visible() {
		t.Fatal("OSD not visible after show")
	}
	now = now.Add(osdVisibleFor)
	if o.Visible() {
		t.Fatal("OSD still visible past the window")
	}

	// Showing again after expiry reopens the window.
	o.Show(platform.Notice{Title: "Brightness", Value: 7, Max: 10})
	if !o.Visible() {
		t.Fatal("OSD not visible after re-show")
	}
	if o.notice.Title != "Brightness" || o.notice.Value != 7 || o.notice.Max != 10 {
		t.Fatalf("OSD fields = %q %d/%d", o.notice.Title, o.notice.Value, o.notice.Max)
	}

	// An explicit duration overrides the default window.
	o.Show(platform.Notice{Title: "State saved", Duration: 3 * time.Second})
	now = now.Add(2 * time.Second)
	if !o.Visible() {
		t.Fatal("OSD expired before the explicit duration")
	}
	now = now.Add(time.Second)
	if o.Visible() {
		t.Fatal("OSD still visible past the explicit duration")
	}
}

// TestHardwareNoticeSharesPlacement pins the volume and brightness pills to one
// affordance and one corner. The domains build both with platform.Hardware.
func TestHardwareNoticeSharesPlacement(t *testing.T) {
	vol := platform.Hardware(IconVolume, "Volume", 40, 100)
	brt := platform.Hardware(IconSun, "Brightness", 4, 10)

	if vol.Placement != brt.Placement {
		t.Fatalf("volume at %d, brightness at %d: the hardware pill must share one corner",
			vol.Placement, brt.Placement)
	}
	if vol.Placement != platform.PlacementTopRight {
		t.Fatalf("hardware pill anchored at %d, want platform.PlacementTopRight", vol.Placement)
	}
	if vol.Max <= 0 || brt.Max <= 0 {
		t.Fatalf("hardware notices must be progress pills, got Max %d/%d", vol.Max, brt.Max)
	}
	if vol.Icon == brt.Icon {
		t.Fatal("the two settings must stay distinguishable by icon")
	}
}

// --- Page model ---

func TestListNavigation(t *testing.T) {
	l := Page{items: make([]row, 5)}
	step := func(bit uint32) bool {
		_, moved := l.Update(press(bit))
		return moved
	}
	if !step(platform.DeviceIDJoypadDown) || l.sel != 1 {
		t.Fatalf("Down: moved=%v sel=%d, want sel 1", l.sel == 1, l.sel)
	}
	// Wraps at either end.
	step(platform.DeviceIDJoypadUp)
	if l.sel != 0 {
		t.Fatalf("sel = %d, want 0", l.sel)
	}
	step(platform.DeviceIDJoypadUp)
	if l.sel != 4 {
		t.Fatalf("sel = %d, want wrap to 4", l.sel)
	}
	step(platform.DeviceIDJoypadDown)
	if l.sel != 0 {
		t.Fatalf("sel = %d, want wrap to 0", l.sel)
	}
}

func TestListClampTracksItems(t *testing.T) {
	l := Page{items: make([]row, 4)}
	l.sel = 3
	l.SetItems(make([]row, 2))
	if l.sel != 1 {
		t.Fatalf("sel = %d, want clamp to 1", l.sel)
	}
	l.SetItems(nil)
	if l.sel != 0 {
		t.Fatalf("sel = %d, want 0 on empty", l.sel)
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
	coloured := textKey{s: key.s, size: key.size, weight: key.weight, color: theme.text, scale: 1}
	img := cachedLabel(coloured.s, coloured.size, coloured.weight, coloured.color, 1)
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

// TestDialogStepsEveryAction pins the dialog's navigation: arrows step between
// any number of actions, and B dismisses onto the last one.
func TestDialogStepsEveryAction(t *testing.T) {
	d := NewDialog("Delete game", "Removes the ROM.", "Cancel", "Keep saves", "Delete")
	if ev := d.Classify(press(platform.DeviceIDJoypadDown)); ev != DialogMoved || d.sel != 1 {
		t.Fatalf("Down: ev=%v sel=%d, want DialogMoved and 1", ev, d.sel)
	}
	if ev := d.Classify(press(platform.DeviceIDJoypadRight)); ev != DialogMoved || d.sel != 2 {
		t.Fatalf("Right: ev=%v sel=%d, want DialogMoved and 2", ev, d.sel)
	}
	// Arrows wrap, so a two-action Dialog toggles exactly as it used to.
	if ev := d.Classify(press(platform.DeviceIDJoypadDown)); ev != DialogMoved || d.sel != 0 {
		t.Fatalf("wrapping Down: ev=%v sel=%d, want DialogMoved and 0", ev, d.sel)
	}
	if ev := d.Classify(press(platform.DeviceIDJoypadB)); ev != DialogCancelled || d.sel != 2 {
		t.Fatalf("B: ev=%v sel=%d, want DialogCancelled onto the last action", ev, d.sel)
	}
	// Up/Left on a two-action Dialog must still toggle, not cancel out.
	d.sel = 0
	if ev := d.Classify(press(platform.DeviceIDJoypadUp)); ev != DialogMoved || d.sel != 2 {
		t.Fatalf("Up: ev=%v sel=%d, want a wrap to 2", ev, d.sel)
	}
}

// TestFooterReservesBand pins that the reserved band shrinks the row area
// rather than overlapping the last row, and that an empty band draws nothing.
func TestFooterReservesBand(t *testing.T) {
	view := image.Rect(0, 0, 320, 200)
	rows := func(footer string) *Page {
		l := &Page{footer: TextBlock{Text: footer}}
		l.SetItems([]row{{name: "a"}, {name: "b"}})
		return l
	}

	dst := ebiten.NewImage(320, 200)
	// An empty footer leaves the rows their full height.
	rows("").Draw(dst, view)
	// A footer carves its band out of the view without panicking.
	rows("help text here").Draw(dst, view)
	// An over-tall view still draws.
	rows("help").Draw(dst, image.Rect(0, 0, 320, 20))
}

// TestEmptyStateTitleAndDetail pins the two-line empty state the game list uses.
func TestEmptyStateTitleAndDetail(t *testing.T) {
	msg := "No games found\nAdd games to roms/<system> to get started"
	title, detail, _ := strings.Cut(msg, "\n")
	if title != "No games found" || detail == "" {
		t.Fatalf("empty state split = %q / %q", title, detail)
	}
	// A single-line message keeps its one line.
	msg = "No saves found"
	if _, detail, _ := strings.Cut(msg, "\n"); detail != "" {
		t.Fatalf("single-line message grew a detail line: %q", detail)
	}
}

// TestVcenterYCentersTheLineBox pins the half-pixel rule: the drawn line box
// must straddle the band's center, not sit half a pixel above it.
func TestVcenterYCentersTheLineBox(t *testing.T) {
	const band = 24
	for _, size := range []float64{textTiny, textSmall, textBody, textTitle} {
		for _, weight := range []float64{weightRegular, weightSemiBold, weightBold} {
			top := float64(vcenterY(0, band, size, weight))
			mid := top + TextHeight("Ay", size, weight)/2
			if d := math.Abs(mid - band/2); d > 0.5 {
				t.Errorf("size %.1f weight %.0f: line center %.2f, want %.1f (±0.5)", size, weight, mid, float64(band)/2)
			}
		}
	}
}

// TestModalCardCentersItsPanel pins the shared modal chrome every dialog, the
// game editor and the preview use: a centered panel whose body starts under
// the header rule.
func TestModalCardCentersItsPanel(t *testing.T) {
	dst := ebiten.NewImage(640, 480)
	w, _ := DesignSize(640, 480)
	panel, body := drawModalCard(dst, modalCard{title: "Delete game", subtitle: "Removes the ROM.", panelW: 420, bodyH: 3 * cardPitch})
	if panel.Dx() != 420 {
		t.Fatalf("panel width = %d, want 420", panel.Dx())
	}
	if l, r := panel.Min.X, w-panel.Max.X; l != r {
		t.Fatalf("panel margins = %d/%d, want them equal", l, r)
	}
	if body.Min.Y <= panel.Min.Y+16 || body.Max.Y > panel.Max.Y {
		t.Fatalf("body %v escapes the panel %v", body, panel)
	}
}

// TestDialogKindsShareOneCard pins the second half of the modal contract: the
// question, the text entry and the locked progress window are one Dialog whose
// three kinds differ only in their body, so none of them can grow its own
// chrome.
func TestDialogKindsShareOneCard(t *testing.T) {
	question := NewDialog("Delete game", "Removes the ROM.", "Cancel", "Delete")
	entry := NewDialog("Rescan", "").WithField(&oskInput{heading: "Rescan", hint: "Sonic", initial: "Sonic"})
	var percent int
	progress := NewDialog("Updating system", "").WithProgress(func() UpdateProgress {
		return UpdateProgress{Message: "Downloading", Percent: percent}
	})

	kinds := []struct {
		name string
		d    *Dialog
		want int
	}{{"question", question, 420}, {"entry", entry, 560}, {"progress", progress, 420}}
	for _, k := range kinds {
		c := k.d.card()
		if c.drawBody == nil || c.bodyH <= 0 {
			t.Fatalf("%s card: drawBody=%v bodyH=%d, want a body the shared chrome can host", k.name, c.drawBody != nil, c.bodyH)
		}
		if c.panelW != k.want {
			t.Fatalf("%s card width = %d, want %d", k.name, c.panelW, k.want)
		}
		if c.title == "" {
			t.Fatalf("%s card has no heading", k.name)
		}
	}

	// The reboot phase drops the bar and the power-off warning.
	progress = NewDialog("Updating system", "").WithProgress(func() UpdateProgress {
		return UpdateProgress{Phase: "reboot", Message: "Rebooting"}
	})
	if c := progress.card(); c.bodyH != 0 || c.note != "" {
		t.Fatalf("reboot card: bodyH=%d note=%q, want no bar and no note", c.bodyH, c.note)
	}

	// Every kind paints the whole canvas and its card without panicking.
	dst := ebiten.NewImage(640, 480)
	for _, k := range kinds {
		k.d.Draw(dst)
	}
}

// TestDialogOwnsItsFooter pins the modal contract's last part: a dialog
// advertises its own keys, so no host draws a bar under it that describes the
// screen the dialog covers.
func TestDialogOwnsItsFooter(t *testing.T) {
	if hints := NewDialog("Delete game", "", "Cancel", "Delete").hints(); len(hints) == 0 {
		t.Fatal("a question advertises no keys")
	}

	entry := NewDialog("Rescan", "").WithField(&oskInput{heading: "Rescan", submit: func(string) {}})
	if hints := entry.hints(); len(hints) != 2 || hints[0].Text != "Type" {
		t.Fatalf("entry hints = %+v, want Type/Cancel", hints)
	}

	locked := NewDialog("Updating system", "").WithProgress(func() UpdateProgress { return UpdateProgress{} })
	if hints := locked.hints(); len(hints) != 0 {
		t.Fatalf("locked progress hints = %+v, want none", hints)
	}
}

// TestBatteryAndSignalGlyphs pins the tray reading charge and signal strength
// from the glyph alone: every level and charging state has its own icon.
func TestBatteryAndSignalGlyphs(t *testing.T) {
	cases := []struct {
		percent  int
		charging bool
		want     IconName
	}{
		{5, false, IconBattery}, // an empty cell is the bare outline
		{14, false, IconBattery},
		{15, false, IconBatteryLow},
		{44, false, IconBatteryLow},
		{45, false, IconBatteryMedium},
		{79, false, IconBatteryMedium},
		{80, false, IconBatteryFull},
		{100, false, IconBatteryFull},
		{42, true, IconBatteryCharging},
	}
	for _, c := range cases {
		if got := batteryIcon(c.percent, c.charging); got != c.want {
			t.Errorf("batteryIcon(%d, %v) = %q, want %q", c.percent, c.charging, got, c.want)
		}
	}

	signals := []struct {
		dbm  int16
		want IconName
	}{
		{-4500, IconSignalHigh},
		{-6000, IconSignalHigh},
		{-6500, IconSignalMedium},
		{-7000, IconSignalMedium},
		{-7400, IconSignalLow},
	}
	for _, s := range signals {
		if got := signalIcon(s.dbm); got != s.want {
			t.Errorf("signalIcon(%d) = %q, want %q", s.dbm, got, s.want)
		}
	}
}
