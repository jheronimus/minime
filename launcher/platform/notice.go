// Package platform is the notice vocabulary that crosses domain boundaries:
// platform, game and the wiring layer describe a transient pill or toast, and
// shell decides how it looks. It imports nothing so every domain can emit.
package platform

import "time"

// IconName names one vendored Lucide glyph (plus the hand-drawn cartridge
// emblem).
type IconName string

const (
	IconWifi               IconName = "wifi"
	IconWifiOff            IconName = "wifi-off"
	IconBluetooth          IconName = "bluetooth"
	IconBluetoothOff       IconName = "bluetooth-off"
	IconBluetoothConnected IconName = "bluetooth-connected"
	IconBattery            IconName = "battery"
	IconBatteryLow         IconName = "battery-low"
	IconBatteryMedium      IconName = "battery-medium"
	IconBatteryFull        IconName = "battery-full"
	IconBatteryCharging    IconName = "battery-charging"
	IconVolume             IconName = "volume-2"
	IconSun                IconName = "sun-medium"
	IconChevronLeft        IconName = "chevron-left"
	IconChevronRight       IconName = "chevron-right"
	IconChevronDown        IconName = "chevron-down"
	IconBookmark           IconName = "bookmark"
	IconTrophy             IconName = "trophy"
	IconCheck              IconName = "check"
	IconCartridge          IconName = "cartridge"
	IconBackspace          IconName = "delete"
	IconShift              IconName = "arrow-big-up"
	IconArrowDown          IconName = "arrow-big-down"
	IconArrowLeft          IconName = "arrow-big-left"
	IconArrowRight         IconName = "arrow-big-right"
	IconSymbols            IconName = "hash"
	IconLetters            IconName = "case-sensitive"
	IconKey                IconName = "key-round"
	IconSignalLow          IconName = "signal-low"
	IconSignalMedium       IconName = "signal-medium"
	IconSignalHigh         IconName = "signal-high"
)

// Placement anchors a notice pill to a screen edge.
type Placement uint8

const (
	PlacementTopCenter Placement = iota
	PlacementTopLeft
	PlacementTopRight
	PlacementBottomLeft
	PlacementBottomCenter
	PlacementBottomRight
)

// Tint picks the icon badge color of a toast.
type Tint uint8

const (
	TintAccent  Tint = iota // DMG pink badge (State Saved)
	TintNeutral             // charcoal badge (Achievement, Bluetooth)
)

// Notice describes one transient pill: a hardware progress pill
// (Max > 0) or an icon toast with title and subtitle.
type Notice struct {
	Icon      IconName
	Tint      Tint
	Title     string
	Subtitle  string
	Value     int
	Max       int
	Placement Placement
	Duration  time.Duration // 0: the shell's default visible time
}

// Hardware describes one physical setting change — volume, brightness —
// as the single progress pill both are drawn with, in the corner they share.
// Volume and brightness are the same affordance with a different icon and
// range, so one constructor keeps them from drifting into different corners.
func Hardware(icon IconName, title string, value, max int) Notice {
	return Notice{
		Icon:      icon,
		Title:     title,
		Value:     value,
		Max:       max,
		Placement: PlacementTopRight,
	}
}
