// tray.go draws the persistent chrome: the status tray at the top-right of
// every launcher screen and the key-hint band along the bottom. It is the one
// place the battery, radio and clock glyphs are chosen.
package shell

import (
	"image"

	"github.com/hajimehoshi/ebiten/v2"
)

// batteryIcon picks the status-bar battery glyph for a charge level.
func batteryIcon(percent int, charging bool) IconName {
	if charging {
		return IconBatteryCharging
	}
	switch {
	case percent < 15:
		return IconBattery
	case percent < 45:
		return IconBatteryLow
	case percent < 80:
		return IconBatteryMedium
	default:
		return IconBatteryFull
	}
}

// wifiIcon picks the Wi-Fi strength glyph for a dBm*100 reading: one, two or
// three arcs, so strength reads from the glyph alone.
func wifiIcon(signal int16) IconName {
	switch {
	case signal >= -6000:
		return IconWiFiHigh
	case signal >= -7000:
		return IconWiFiMedium
	default:
		return IconWiFiLow
	}
}

// StatusBar is the top-right system indicator row of the launcher.
type StatusBar struct {
	WiFi       bool
	WiFiSignal int16 // dBm * 100 of the connected network; 0 falls back to the generic glyph
	Bluetooth  bool
	Battery    int // percent; negative hides
	Charging   bool
	Time       string
}

// DrawStatusBar draws the indicators right-aligned along the top edge, time
// rightmost.
func DrawStatusBar(dst *ebiten.Image, w int, s StatusBar) {
	const (
		margin = 16
		// Tray icons hang lower so their centers line up with the menu title.
		trayY = 22
		band  = 26
		igap  = 10
	)
	var items []barItem
	if s.WiFi {
		icon := IconWifi
		if s.WiFiSignal != 0 {
			icon = wifiIcon(s.WiFiSignal)
		}
		items = append(items, barItem{Icon: icon})
	}
	if s.Bluetooth {
		items = append(items, barItem{Icon: IconBluetooth})
	}
	if s.Battery >= 0 {
		items = append(items, barItem{Icon: batteryIcon(s.Battery, s.Charging)})
	}
	if s.Time != "" {
		items = append(items, barItem{Text: s.Time, Primary: true})
	}
	bar := uiBar{items: items, band: band, iconSize: 18, gap: igap}
	bar.draw(dst, w-margin-bar.width(), trayY)
}

// drawBottomBar paints one screen's bottom strip: the transient status message
// when there is one, the key hints otherwise. Every screen anchors it to the
// same bottom margin so hints sit at the same height across the launcher.
func drawBottomBar(dst *ebiten.Image, x int, status string, hints []barItem) {
	_, h := DesignSize(dst.Bounds().Dx(), dst.Bounds().Dy())
	y := h - 32
	if status != "" {
		DrawText(dst, status, float64(x), float64(y+6), TextOptions{Size: textSmall, Color: theme.textMuted})
		return
	}
	uiBar{items: hints, band: 24, iconSize: 18, gap: 18}.draw(dst, x, y)
}

// keyCapArrows maps the d-pad labels to icons. The bundled font has no arrow
// glyphs, so the tester draws these instead of text.
var keyCapArrows = map[string]IconName{
	"▲": IconShift,
	"▼": IconArrowDown,
	"◀": IconArrowLeft,
	"▶": IconArrowRight,
}

// keyCapWidth sizes one keycap for its label: a glyph or a single letter keeps
// the minimum, a word grows to fit.
func keyCapWidth(label string) int {
	if _, ok := keyCapArrows[label]; ok {
		return 38
	}
	return max(38, int(TextWidth(label, textTiny, weightSemiBold))+18)
}

// drawKeyCap draws one Key Tester keycap, filled in accent while pressed.
func drawKeyCap(dst *ebiten.Image, r image.Rectangle, label string, pressed bool) {
	w := keyCapWidth(label)
	drawPill(dst, image.Rect(r.Min.X, r.Min.Y, r.Min.X+w, r.Max.Y), PillOptions{
		Label:    label,
		Icon:     keyCapArrows[label],
		Muted:    true,
		Selected: pressed,
		Compact:  true,
		Radius:   radiusThumb,
	})
}
