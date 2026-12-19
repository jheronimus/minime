package platform

// The RetroPad button map is input vocabulary, not ABI internals: input.go
// produces these bits, libretro.go feeds them to the core, and the shell reads
// them for UI navigation. It lives here so every domain can name a button
// without importing the core binding. The unused device classes (mouse,
// keyboard, lightgun, analog) were dropped with the carve.

// DeviceJoypad is the RETRO_DEVICE_JOYPAD class id.
const DeviceJoypad uint32 = 1

// Buttons for the RetroPad (JOYPAD).
const (
	DeviceIDJoypadB      uint32 = 0
	DeviceIDJoypadY      uint32 = 1
	DeviceIDJoypadSelect uint32 = 2
	DeviceIDJoypadStart  uint32 = 3
	DeviceIDJoypadUp     uint32 = 4
	DeviceIDJoypadDown   uint32 = 5
	DeviceIDJoypadLeft   uint32 = 6
	DeviceIDJoypadRight  uint32 = 7
	DeviceIDJoypadA      uint32 = 8
	DeviceIDJoypadX      uint32 = 9
	DeviceIDJoypadL      uint32 = 10
	DeviceIDJoypadR      uint32 = 11
	DeviceIDJoypadL2     uint32 = 12
	DeviceIDJoypadR2     uint32 = 13
	DeviceIDJoypadL3     uint32 = 14
	DeviceIDJoypadR3     uint32 = 15
)

// DeviceIDJoypadMask is the mask used to query all joypad buttons as a bitmask.
const DeviceIDJoypadMask uint32 = 256
