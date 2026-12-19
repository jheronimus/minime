package platform

// probeBluetoothAudio is false until the link domain reads the BlueZ object
// tree. A headset attached now plays through the speakers, which is wrong but
// audible, and an update follows the device that owns BlueZ.
func probeBluetoothAudio() bool {
	return false
}
