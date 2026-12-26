// osd.go is the transient layer above every screen: the toast and the
// hardware progress pill. A notice is shown by the shell, the menu or a domain
// and paints over whatever is up, so it lives beside its own geometry rather
// than in the primitives file.
package shell

import (
	"image"
	"image/color"
	"strconv"
	"strings"
	"time"

	"github.com/jheronimus/minime/launcher/platform"

	"github.com/hajimehoshi/ebiten/v2"
)

// osdVisibleFor is how long a notice stays up without an explicit duration.
const osdVisibleFor = 1500 * time.Millisecond

// OSD is the transient on-screen notice widget; the zero value renders
// nothing.
type OSD struct {
	notice platform.Notice
	until  time.Time
	now    func() time.Time // nil: time.Now
}

// Show (re)displays a notice.
func (o *OSD) Show(n platform.Notice) {
	o.notice = n
	d := n.Duration
	if d == 0 {
		d = osdVisibleFor
	}
	o.until = o.currentTime().Add(d)
}

func (o *OSD) currentTime() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

// Visible reports whether the notice should currently be on screen.
func (o *OSD) Visible() bool {
	return o.currentTime().Before(o.until)
}

// Draw renders the notice while visible; call it last so it overlays whatever
// screen is up.
func (o *OSD) Draw(dst *ebiten.Image) {
	if !o.Visible() {
		return
	}
	w, h := DesignSize(dst.Bounds().Dx(), dst.Bounds().Dy())
	if o.notice.Max > 0 {
		drawProgressNotice(dst, w, h, o.notice)
		return
	}
	drawToast(dst, w, h, o.notice)
}

// noticeOrigin anchors a pw×ph pill per its placement.
func noticeOrigin(w, h, pw, ph int, p platform.Placement) (int, int) {
	const margin = 20
	var x int
	switch p {
	case platform.PlacementTopLeft, platform.PlacementBottomLeft:
		x = margin
	case platform.PlacementTopCenter, platform.PlacementBottomCenter:
		x = (w - pw) / 2
	default:
		x = w - pw - margin
	}
	if p >= platform.PlacementBottomLeft {
		return x, h - ph - margin
	}
	return x, margin
}

// drawProgressNotice renders the volume/brightness pill: icon, accent bar and
// percentage readout.
func drawProgressNotice(dst *ebiten.Image, w, h int, n platform.Notice) {
	const (
		iconSize = 20
		barW     = 96
		barH     = 8
		pillH    = 40
	)
	frac := 0.0
	if n.Max > 0 {
		frac = float64(n.Value) / float64(n.Max)
	}
	frac = max(0, min(1, frac))
	pct := strconv.Itoa(int(frac*100)) + "%"
	// The readout is sized for the widest it can get, so the pill does not jump.
	pctW := int(TextWidth("100%", textSmall, weightRegular))
	pillW := 14 + iconSize + 10 + barW + 12 + pctW + 16
	x, y := noticeOrigin(w, h, pillW, pillH, n.Placement)

	DrawSurface(dst, image.Rect(x, y, x+pillW, y+pillH), SurfaceOptions{Radius: RadiusPill, Fill: theme.surface})
	drawIcon(dst, n.Icon, image.Rect(x+14, y+10, x+14+iconSize, y+30), color.RGBA{})
	bar := image.Rect(x+14+iconSize+10, y+pillH/2-barH/2, x+14+iconSize+10+barW, y+pillH/2+barH/2)
	drawProgressBar(dst, bar, frac)
	DrawText(dst, pct, float64(bar.Max.X+12), float64(vcenterY(y, pillH, textSmall, weightRegular)),
		TextOptions{Size: textSmall, Color: theme.text})
}

// drawToast renders the corner toast: tinted icon badge, title, subtitle.
func drawToast(dst *ebiten.Image, w, h int, n platform.Notice) {
	const (
		badgeSize = 32
		margin    = 14
	)
	pillH := 40
	if n.Subtitle != "" {
		pillH = 52
	}
	textW := max(int(TextWidth(n.Title, textSmall, weightSemiBold)), int(TextWidth(n.Subtitle, textTiny, weightRegular)))
	leading := 0
	if n.Icon != "" {
		leading = badgeSize + 12
	}
	pillW := margin + leading + textW + 18
	x, y := noticeOrigin(w, h, pillW, pillH, n.Placement)

	DrawSurface(dst, image.Rect(x, y, x+pillW, y+pillH), SurfaceOptions{Radius: RadiusPill, Fill: theme.surface})

	// An empty Icon renders a text-only pill.
	tx := x + margin
	if n.Icon != "" {
		badgeColor := theme.accent
		if n.Tint == platform.TintNeutral {
			badgeColor = theme.text
		}
		badge := image.Rect(x+margin, y+pillH/2-badgeSize/2, x+margin+badgeSize, y+pillH/2+badgeSize/2)
		DrawSurface(dst, badge, SurfaceOptions{Radius: 10, Fill: badgeColor})
		drawIcon(dst, n.Icon, image.Rect(badge.Min.X+6, badge.Min.Y+6, badge.Max.X-6, badge.Max.Y-6), theme.onAccent)
		tx += badgeSize + 12
	}
	if n.Subtitle != "" {
		DrawText(dst, n.Title, float64(tx), float64(y+9), TextOptions{Size: textSmall, Weight: weightSemiBold, Color: theme.text})
		DrawText(dst, n.Subtitle, float64(tx), float64(y+28), TextOptions{Size: textTiny, Color: theme.textMuted})
	} else {
		DrawText(dst, n.Title, float64(tx), float64(vcenterY(y, pillH, textSmall, weightSemiBold)),
			TextOptions{Size: textSmall, Weight: weightSemiBold, Color: theme.text})
	}
}

// DrawFPSOverlay renders the debug FPS counter as a toast notice.
func DrawFPSOverlay(dst *ebiten.Image, fps float64) {
	w, h := DesignSize(dst.Bounds().Dx(), dst.Bounds().Dy())
	drawToast(dst, w, h, platform.Notice{
		Title:     "FPS: " + strings.TrimSpace(strconv.FormatFloat(fps, 'f', 1, 64)),
		Placement: platform.PlacementTopLeft,
	})
}
