package settings

// Radio is the power switch the wireless services share; the launcher wiring
// adapts platform.WiFiBackend and platform.BluetoothBackend to it, keeping
// this package free of platform imports.
type Radio interface {
	SetPowered(on bool) error
}

// BootSinks collects the services that take their persisted settings once, at
// boot. Every field is optional: a nil sink or an unset persisted value is
// skipped. Callers may run Restore in stages as services come up — the audio
// device warms up ahead of the shell while the radios and the browser only
// exist once initServices has built them.
type BootSinks struct {
	Volume     func(level int)
	Brightness func(level int) error
	WiFi       Radio
	Bluetooth  Radio
	LastGame   func(game LastGame)
}

// Restore pushes the persisted settings into the given boot sinks. It reads a
// single snapshot; values the player changes while the launcher runs keep
// flowing through Snapshot, so this is only for state a service must be handed
// once. Errors from the sinks are ignored, matching the old per-service boot
// reads which never surfaced them either.
func (s *SettingsStore) Restore(sinks BootSinks) {
	snap := s.Snapshot()
	if sinks.Volume != nil {
		if v := snap.Volume; v != nil {
			sinks.Volume(*v)
		}
	}
	if sinks.Brightness != nil {
		if b := snap.Brightness; b != nil {
			_ = sinks.Brightness(*b)
		}
	}
	if sinks.WiFi != nil {
		if on := snap.WiFiEnabled; on != nil {
			_ = sinks.WiFi.SetPowered(*on)
		}
	}
	if sinks.Bluetooth != nil {
		if on := snap.BluetoothEnabled; on != nil {
			_ = sinks.Bluetooth.SetPowered(*on)
		}
	}
	if sinks.LastGame != nil {
		if g := snap.LastGame; g != nil {
			sinks.LastGame(*g)
		}
	}
}
