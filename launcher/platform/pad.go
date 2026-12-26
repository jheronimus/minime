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

// InputScheme selects the button layout and menu modifier of a controller.
// The handheld's own controls carry a dedicated Menu button, so Menu is the
// chord modifier. An external Bluetooth pad has no usable Menu button, so its
// Select doubles as the modifier and Select+X opens the menu instead.
type InputScheme int

const (
	SchemeOnboard InputScheme = iota
	SchemeExternal
)

// bindings returns the evdev key table a scheme reads its codes through.
func bindings(scheme InputScheme) map[uint16]uint32 {
	if scheme == SchemeExternal {
		return evdevBindExternal
	}
	return evdevBindOnboard
}

// evdevBind maps one evdev key code to a RetroPad bit for a scheme.
func evdevBind(scheme InputScheme, code uint16) (uint32, bool) {
	btn, ok := bindings(scheme)[code]
	return btn, ok
}

// evdevBindOnboard is the handheld's own controls, which label face buttons by
// letter and carry Select, Start and Menu as dedicated keys. The KEY_ aliases
// cover boards whose gamepad arrives as a plain keyboard device.
var evdevBindOnboard = map[uint16]uint32{
	103: DeviceIDJoypadUp, 544: DeviceIDJoypadUp, // KEY_UP, BTN_DPAD_UP
	108: DeviceIDJoypadDown, 545: DeviceIDJoypadDown, // KEY_DOWN, BTN_DPAD_DOWN
	105: DeviceIDJoypadLeft, 546: DeviceIDJoypadLeft, // KEY_LEFT, BTN_DPAD_LEFT
	106: DeviceIDJoypadRight, 547: DeviceIDJoypadRight, // KEY_RIGHT, BTN_DPAD_RIGHT
	305: DeviceIDJoypadA, 45: DeviceIDJoypadA, // BTN_EAST, KEY_X
	304: DeviceIDJoypadB, 44: DeviceIDJoypadB, // BTN_SOUTH, KEY_Z
	308: DeviceIDJoypadX, 31: DeviceIDJoypadX, // BTN_WEST (physical X on Nintendo layout), KEY_S
	307: DeviceIDJoypadY, 30: DeviceIDJoypadY, // BTN_NORTH (physical Y on Nintendo layout), KEY_A
	315: DeviceIDJoypadStart, 28: DeviceIDJoypadStart, // BTN_START, KEY_ENTER
	314: DeviceIDJoypadSelect, 14: DeviceIDJoypadSelect, 54: DeviceIDJoypadSelect, 158: DeviceIDJoypadSelect, 278: DeviceIDJoypadSelect, // BTN_SELECT, KEY_BACKSPACE, KEY_RIGHTSHIFT, KEY_BACK, BTN_BACK
	310: DeviceIDJoypadL, 16: DeviceIDJoypadL, // BTN_TL, KEY_Q
	311: DeviceIDJoypadR, 18: DeviceIDJoypadR, // BTN_TR, KEY_E
	312:     DeviceIDJoypadL2,                   // BTN_TL2
	313:     DeviceIDJoypadR2,                   // BTN_TR2
	keyMenu: ActionMenu, keyMenuAlt: ActionMenu, // BTN_MODE, KEY_MENU
}

// evdevBindExternal is the external-pad table. Bluetooth pads in XInput mode
// advertise the Microsoft vendor id but report their own DirectInput block: the
// faces, shoulders and Select/Start shift one group up from the layout a real
// Xbox pad sends, so the shoulders land on BTN_WEST/BTN_Z, Select/Start on
// BTN_TL/BTN_TR, and the stick clicks on BTN_TL2/BTN_TR2. L2 and R2 expose no
// key at all: they arrive as the ABS_Z/ABS_RZ axes (see setTrigger).
var evdevBindExternal = map[uint16]uint32{
	103: DeviceIDJoypadUp, 544: DeviceIDJoypadUp, // KEY_UP, BTN_DPAD_UP
	108: DeviceIDJoypadDown, 545: DeviceIDJoypadDown, // KEY_DOWN, BTN_DPAD_DOWN
	105: DeviceIDJoypadLeft, 546: DeviceIDJoypadLeft, // KEY_LEFT, BTN_DPAD_LEFT
	106: DeviceIDJoypadRight, 547: DeviceIDJoypadRight, // KEY_RIGHT, BTN_DPAD_RIGHT
	305: DeviceIDJoypadA,                                // BTN_EAST, labelled A
	304: DeviceIDJoypadB,                                // BTN_SOUTH, labelled B
	307: DeviceIDJoypadX,                                // BTN_NORTH, labelled X
	306: DeviceIDJoypadY,                                // BTN_C, labelled Y
	308: DeviceIDJoypadL,                                // BTN_WEST, physical L1
	309: DeviceIDJoypadR,                                // BTN_Z, physical R1
	310: DeviceIDJoypadSelect,                           // BTN_TL, physical Select
	311: DeviceIDJoypadStart,                            // BTN_TR, physical Start
	312: DeviceIDJoypadL3,                               // BTN_TL2, left stick click
	313: DeviceIDJoypadR3,                               // BTN_TR2, right stick click
	314: DeviceIDJoypadSelect, 315: DeviceIDJoypadStart, // BTN_SELECT, BTN_START: pads with a real Select/Start
	keyMenu: ActionMenu, keyMenuAlt: ActionMenu, // BTN_MODE (the star), KEY_MENU
}

// Trigger axes and the travel at which a trigger counts as pressed. Pads that
// report their triggers as axes send no key event at all, so half travel stands
// in for the click of a digital trigger.
const (
	absZ             = 0x02
	absRZ            = 0x05
	triggerThreshold = 512
)
