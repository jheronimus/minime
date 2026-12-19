package platform

// probeBluetoothAudio reports whether a Bluetooth audio device is attached.
//
// The answer needs the BlueZ object tree, which only the link domain reads. Until
// that domain exists and publishes its devices, no Bluetooth audio is ever
// selected, which keeps the speakers audible instead of routing to nothing.
func probeBluetoothAudio() bool {
	return false
}
