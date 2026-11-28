/*
Package libretro is a purego binding for the libretro API, adapted from Ludo.

Libretro is a simple but powerful development interface that allows for the easy creation of
emulators, games and multimedia applications that can plug straight into any libretro-compatible
frontend. This development interface is open to others so that they can run these pluggable emulator
and game cores also in their own programs or devices.
*/
package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Core represents a dynamically loaded libretro core and its bound ABI functions.
type Core struct {
	handle uintptr

	MemoryMap           []MemoryDescriptor
	FrameTimeCallback   *FrameTimeCallback
	AudioCallback       *AudioCallback
	DiskControlCallback *DiskControlCallback

	retroInit                    func()
	retroDeinit                  func()
	retroAPIVersion              func() uint32
	retroGetSystemInfo           func(*cSystemInfo)
	retroGetSystemAVInfo         func(*cSystemAVInfo)
	retroSetEnvironment          func(uintptr)
	retroSetVideoRefresh         func(uintptr)
	retroSetControllerPortDevice func(uint32, uint32)
	retroSetInputPoll            func(uintptr)
	retroSetInputState           func(uintptr)
	retroSetAudioSample          func(uintptr)
	retroSetAudioSampleBatch     func(uintptr)
	retroRun                     func()
	retroReset                   func()
	retroLoadGame                func(*cGameInfo) bool
	retroUnloadGame              func()
	retroSerializeSize           func() uintptr
	retroSerialize               func(unsafe.Pointer, uintptr) bool
	retroUnserialize             func(unsafe.Pointer, uintptr) bool
	retroGetMemorySize           func(uint32) uintptr
	retroGetMemoryData           func(uint32) unsafe.Pointer
}

// C ABI structs matching libretro.h on 64-bit LP64 platforms.
type (
	cGameGeometry struct {
		baseWidth   uint32
		baseHeight  uint32
		maxWidth    uint32
		maxHeight   uint32
		aspectRatio float32
	}

	cSystemTiming struct {
		fps        float64
		sampleRate float64
	}

	cSystemAVInfo struct {
		geometry cGameGeometry
		_        uint32 // 8-byte alignment padding before float64 timing
		timing   cSystemTiming
	}

	cSystemInfo struct {
		libraryName     *byte
		libraryVersion  *byte
		validExtensions *byte
		needFullpath    bool
		blockExtract    bool
		_               [6]byte
	}

	cGameInfo struct {
		path *byte
		data unsafe.Pointer
		size uintptr
		_    *byte // meta
	}

	cCoreOptionsIntl struct {
		us    *CoreOptionDefinition
		local *CoreOptionDefinition
	}

	cMemoryDescriptor struct {
		flags      uint64
		ptr        unsafe.Pointer
		offset     uintptr
		start      uintptr
		_select    uintptr
		disconnect uintptr
		len        uintptr
		addrspace  *byte
	}

	cMemoryMap struct {
		descriptors    *cMemoryDescriptor
		numDescriptors uint32
	}

	cFrameTimeCallback struct {
		callback  uintptr
		reference int64
	}

	cAudioCallback struct {
		callback uintptr
		setState uintptr
	}

	cDiskControlCallback struct {
		setEjectState uintptr
		getEjectState uintptr
		getImageIndex uintptr
		setImageIndex uintptr
		getNumImages  uintptr
	}

	cPerfCallback struct {
		getTimeUsec    uintptr
		getCPUFeatures uintptr
		getPerfCounter uintptr
		perfRegister   uintptr
		perfStart      uintptr
		perfStop       uintptr
		perfLog        uintptr
	}

	cHWRenderCallback struct {
		contextType           uint32
		_                     uint32
		contextReset          uintptr
		getCurrentFramebuffer uintptr
		getProcAddress        uintptr
		depth                 bool
		stencil               bool
		bottomLeftOrigin      bool
		_                     [5]byte
		versionMajor          uint32
		versionMinor          uint32
		cacheContext          bool
		_                     [7]byte
		contextDestroy        uintptr
		debugContext          bool
		_                     [7]byte
	}
)

// GameGeometry represents the geometry of a game, with its aspect ratio, width and height.
type GameGeometry struct {
	AspectRatio float64
	BaseWidth   int
	BaseHeight  int
	MaxWidth    int
	MaxHeight   int
}

// GameInfo stores information about a ROM.
type GameInfo struct {
	Path string
	Size int64
	Data unsafe.Pointer
}

// SystemInfo stores information about the emulated system.
type SystemInfo struct {
	LibraryName     string
	LibraryVersion  string
	ValidExtensions string
	NeedFullpath    bool
	BlockExtract    bool
}

// SystemTiming stores information about the timing of the emulated system.
type SystemTiming struct {
	FPS        float64
	SampleRate float64
}

// SystemAVInfo stores information about the emulated system audio and video.
type SystemAVInfo struct {
	Geometry GameGeometry
	Timing   SystemTiming
}

// MemoryDescriptor stores information about the emulated memory regions.
type MemoryDescriptor struct {
	Flags      uint64
	Ptr        unsafe.Pointer
	Offset     uintptr
	Start      uintptr
	Select     uintptr
	Disconnect uintptr
	Len        uintptr
	Addrspace  string
}

// Variable is a key value pair that represents a core option.
type Variable struct {
	key   *byte
	value *byte
}

// Key returns the key of a Variable as a string.
func (v *Variable) Key() string {
	return goString(v.key)
}

// Desc returns the description of a Variable as a string.
func (v *Variable) Desc() string {
	val := goString(v.value)
	s := strings.Split(val, "; ")
	return s[0]
}

// Choices returns the list of possible choices for a given Variable.
func (v *Variable) Choices() []string {
	val := goString(v.value)
	s := strings.Split(val, "; ")
	if len(s) < 2 {
		return nil
	}
	return strings.Split(s[1], "|")
}

// SetValue sets the value of a Variable.
func (v *Variable) SetValue(val string) {
	v.value = cString(val)
}

// DefaultValue returns the default value of a Variable.
func (v *Variable) DefaultValue() string {
	choices := v.Choices()
	if len(choices) == 0 {
		return ""
	}
	return choices[0]
}

// CoreOptionValue represents the value of a core option in version 1 of the core options API.
type CoreOptionValue struct {
	value *byte
	label *byte
}

// Value is the expected option value.
func (cov *CoreOptionValue) Value() string {
	return goString(cov.value)
}

// Label is the human readable value label of the CoreOptionValue.
func (cov *CoreOptionValue) Label() string {
	return goString(cov.label)
}

const numCoreOptionValuesMax = 128

// CoreOptionDefinition represents a core option in version 1 of the core options API.
type CoreOptionDefinition struct {
	key          *byte
	desc         *byte
	info         *byte
	values       [numCoreOptionValuesMax]CoreOptionValue
	defaultValue *byte
}

// Key returns the key of a CoreOptionDefinition as a string.
func (cod *CoreOptionDefinition) Key() string {
	return goString(cod.key)
}

// Desc returns the name of a CoreOptionDefinition as a string.
func (cod *CoreOptionDefinition) Desc() string {
	return goString(cod.desc)
}

// Info returns the detailed description of a CoreOptionDefinition as a string.
func (cod *CoreOptionDefinition) Info() string {
	return goString(cod.info)
}

// Values returns the possible values of a CoreOptionDefinition.
func (cod *CoreOptionDefinition) Values() []CoreOptionValue {
	var values []CoreOptionValue
	for i := 0; i < numCoreOptionValuesMax; i++ {
		v := cod.values[i]
		if v.value == nil {
			break
		}
		values = append(values, v)
	}
	return values
}

// Choices returns the CoreOptionDefinition values as a string slice for compatibility with options v0.
func (cod *CoreOptionDefinition) Choices() []string {
	var choices []string
	for i := 0; i < numCoreOptionValuesMax; i++ {
		v := cod.values[i]
		if v.value == nil {
			break
		}
		choices = append(choices, goString(v.value))
	}
	return choices
}

// DefaultValue returns the default value of a CoreOptionDefinition as a string.
func (cod *CoreOptionDefinition) DefaultValue() string {
	return goString(cod.defaultValue)
}

// FrameTimeCallback stores the frame time callback itself and the reference time.
type FrameTimeCallback struct {
	Callback  func(int64)
	Reference int64
}

// HWRenderCallback sets an interface to let a libretro core render with hardware acceleration.
type HWRenderCallback struct {
	HWContextType              uint32
	ContextReset               func()
	Depth                      bool
	Stencil                    bool
	BottomLeftOrigin           bool
	VersionMajor, VersionMinor uint
	CacheContext               bool
	ContextDestroy             func()
	DebugContext               bool
}

// AudioCallback stores the audio callback itself and the SetState callback.
type AudioCallback struct {
	Callback func()
	SetState func(bool)
}

// The pixel format the core must use to render into data.
const (
	PixelFormat0RGB1555 uint32 = 0
	PixelFormatXRGB8888 uint32 = 1
	PixelFormatRGB565   uint32 = 2
)

// Libretro's fundamental device abstractions.
const (
	DeviceNone     uint32 = 0
	DeviceJoypad   uint32 = 1
	DeviceMouse    uint32 = 2
	DeviceKeyboard uint32 = 3
	DeviceLightgun uint32 = 4
	DeviceAnalog   uint32 = 5
)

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

// Index / ID values for analog device.
const (
	DeviceIndexAnalogLeft   uint32 = 0
	DeviceIndexAnalogRight  uint32 = 1
	DeviceIndexAnalogButton uint32 = 2
	DeviceIDAnalogX         uint32 = 0
	DeviceIDAnalogY         uint32 = 1
)

// ID values for the mouse device.
const (
	DeviceIDMouseX              uint32 = 0
	DeviceIDMouseY              uint32 = 1
	DeviceIDMouseLeft           uint32 = 2
	DeviceIDMouseRight          uint32 = 3
	DeviceIDMouseWheelUp        uint32 = 4
	DeviceIDMouseWheelDown      uint32 = 5
	DeviceIDMouseMiddle         uint32 = 6
	DeviceIDMouseHorizWheelUp   uint32 = 7
	DeviceIDMouseHorizWheelDown uint32 = 8
	DeviceIDMouseButton4        uint32 = 9
	DeviceIDMouseButton5        uint32 = 10
)

const (
	environmentExperimental uint32 = 0x10000
)

// Environment callback API. See libretro.h for details.
const (
	EnvironmentSetRotation                      uint32 = 1
	EnvironmentGetOverscan                      uint32 = 2
	EnvironmentGetCanDupe                       uint32 = 3
	EnvironmentSetMessage                       uint32 = 6
	EnvironmentShutdown                         uint32 = 7
	EnvironmentSetPerformanceLevel              uint32 = 8
	EnvironmentGetSystemDirectory               uint32 = 9
	EnvironmentSetPixelFormat                   uint32 = 10
	EnvironmentSetInputDescriptors              uint32 = 11
	EnvironmentSetKeyboardCallback              uint32 = 12
	EnvironmentSetDiskControlInterface          uint32 = 13
	EnvironmentSetHWRender                      uint32 = 14
	EnvironmentGetVariable                      uint32 = 15
	EnvironmentSetVariables                     uint32 = 16
	EnvironmentGetVariableUpdate                uint32 = 17
	EnvironmentSetSupportNoGame                 uint32 = 18
	EnvironmentGetLibretroPath                  uint32 = 19
	EnvironmentSetFrameTimeCallback             uint32 = 21
	EnvironmentSetAudioCallback                 uint32 = 22
	EnvironmentGetRumbleInterface               uint32 = 23
	EnvironmentGetInputDeviceCapabilities       uint32 = 24
	EnvironmentGetSensorInterface               uint32 = 25 | environmentExperimental
	EnvironmentGetCameraInterface               uint32 = 26 | environmentExperimental
	EnvironmentGetLogInterface                  uint32 = 27
	EnvironmentGetPerfInterface                 uint32 = 28
	EnvironmentGetLocationInterface             uint32 = 29
	EnvironmentGetCoreAssetDirectory            uint32 = 30
	EnvironmentGetSaveDirectory                 uint32 = 31
	EnvironmentSetSystemAVInfo                  uint32 = 32
	EnvironmentSetProcAddressCallback           uint32 = 33
	EnvironmentSetSubsystemInfo                 uint32 = 34
	EnvironmentSetControllerInfo                uint32 = 35
	EnvironmentSetMemoryMaps                    uint32 = 36 | environmentExperimental
	EnvironmentSetGeometry                      uint32 = 37
	EnvironmentGetUsername                      uint32 = 38
	EnvironmentGetLanguage                      uint32 = 39
	EnvironmentGetCurrentSoftwareFramebuffer    uint32 = 40 | environmentExperimental
	EnvironmentGetHWRenderInterface             uint32 = 41 | environmentExperimental
	EnvironmentSetSupportAchievements           uint32 = 42 | environmentExperimental
	EnvironmentSetHWContextNegociationInterface uint32 = 43 | environmentExperimental
	EnvironmentSetSerializationQuirks           uint32 = 44
	EnvironmentSetHWSharedContext               uint32 = 44 | environmentExperimental
	EnvironmentGetVFSInterface                  uint32 = 45 | environmentExperimental
	EnvironmentGetLEDInterface                  uint32 = 46 | environmentExperimental
	EnvironmentGetAudioVideoEnable              uint32 = 47 | environmentExperimental
	EnvironmentGetMIDIInterface                 uint32 = 48 | environmentExperimental
	EnvironmentGetFastforwarding                uint32 = 49 | environmentExperimental
	EnvironmentGetTargetRefreshRate             uint32 = 50 | environmentExperimental
	EnvironmentGetInputBitmasks                 uint32 = 51 | environmentExperimental
	EnvironmentGetCoreOptionsVersion            uint32 = 52
	EnvironmentSetCoreOptions                   uint32 = 53
	EnvironmentSetCoreOptionsIntl               uint32 = 54
	EnvironmentSetCoreOptionsDisplay            uint32 = 55
	EnvironmentGetPrefferedHWRender             uint32 = 56
	EnvironmentGetDiskControlInterfaceVersion   uint32 = 57
	EnvironmentGetDiskControlExtInterface       uint32 = 58
)

// Debug levels.
const (
	LogLevelDebug uint32 = 0
	LogLevelInfo  uint32 = 1
	LogLevelWarn  uint32 = 2
	LogLevelError uint32 = 3
	LogLevelDummy uint32 = 0x7fffffff
)

// Memory constants.
const (
	MemoryMask      uint32 = 0xff
	MemorySaveRAM   uint32 = 0
	MemoryRTC       uint32 = 1
	MemorySystemRAM uint32 = 2
	MemoryVideoRAM  uint32 = 3
)

// Hardware contexts.
const (
	HWContextNone            uint32 = 0
	HWContextOpenGL          uint32 = 1
	HWContextOpenGLES2       uint32 = 2
	HWContextOpenGLCore      uint32 = 3
	HWContextOpenGLES3       uint32 = 4
	HWContextOpenGLESVersion uint32 = 5
	HWContextVulkan          uint32 = 6
	HWContextDummy           uint32 = 0x7fffffff
)

var hwFrameBufferValidBits = ^uintptr(0)

// HWFrameBufferValid is passed to video_refresh if rendering to hardware.
var HWFrameBufferValid = *(*unsafe.Pointer)(unsafe.Pointer(&hwFrameBufferValidBits))

type (
	environmentFunc           func(uint32, unsafe.Pointer) bool
	videoRefreshFunc          func(unsafe.Pointer, int32, int32, int32)
	audioSampleFunc           func(int16, int16)
	audioSampleBatchFunc      func([]byte, int32) int32
	inputPollFunc             func()
	inputStateFunc            func(uint, uint32, uint, uint) int16
	logFunc                   func(uint32, string)
	getTimeUsecFunc           func() int64
	getCurrentFramebufferFunc func() uintptr
	getProcAddressFunc        func(string) uintptr
)

var (
	environment           environmentFunc
	videoRefresh          videoRefreshFunc
	audioSample           audioSampleFunc
	audioSampleBatch      audioSampleBatchFunc
	inputPoll             inputPollFunc
	inputState            inputStateFunc
	getTimeUsec           getTimeUsecFunc
	getProcAddress        getProcAddressFunc
	currentFramebufferVal uintptr

	// Registered once so purego's fixed callback table is never exhausted across core reloads.
	callbacksOnce           sync.Once
	cbEnvironment           uintptr
	cbVideoRefresh          uintptr
	cbInputPoll             uintptr
	cbInputState            uintptr
	cbAudioSample           uintptr
	cbAudioSampleBatch      uintptr
	cbGetTimeUsec           uintptr
	cbGetCurrentFramebuffer uintptr
	cbGetProcAddress        uintptr
	cStringPool             [][]byte
	cStringPoolMu           sync.Mutex
)

func initCallbacks() {
	callbacksOnce.Do(func() {
		cbEnvironment = purego.NewCallback(coreEnvironment)
		cbVideoRefresh = purego.NewCallback(coreVideoRefresh)
		cbInputPoll = purego.NewCallback(coreInputPoll)
		cbInputState = purego.NewCallback(coreInputState)
		cbAudioSample = purego.NewCallback(coreAudioSample)
		cbAudioSampleBatch = purego.NewCallback(coreAudioSampleBatch)
		cbGetTimeUsec = purego.NewCallback(coreGetTimeUsec)
		cbGetCurrentFramebuffer = purego.NewCallback(coreGetCurrentFramebuffer)
		cbGetProcAddress = purego.NewCallback(coreGetProcAddress)
	})
}

func goString(p *byte) string {
	if p == nil {
		return ""
	}
	var n int
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

func cString(s string) *byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	cStringPoolMu.Lock()
	cStringPool = append(cStringPool, b)
	cStringPoolMu.Unlock()
	return &b[0]
}

// Load dynamically loads a libretro core at the given path and returns a Core instance.
func Load(sofile string) (*Core, error) {
	initCallbacks()

	absPath, err := filepath.Abs(sofile)
	if err != nil {
		return nil, fmt.Errorf("resolve core path %s: %w", sofile, err)
	}

	handle, err := purego.Dlopen(absPath, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("dlopen core %s: %w", absPath, err)
	}

	core := &Core{handle: handle}
	symbols := []struct {
		target any
		name   string
	}{
		{&core.retroInit, "retro_init"},
		{&core.retroDeinit, "retro_deinit"},
		{&core.retroAPIVersion, "retro_api_version"},
		{&core.retroGetSystemInfo, "retro_get_system_info"},
		{&core.retroGetSystemAVInfo, "retro_get_system_av_info"},
		{&core.retroSetEnvironment, "retro_set_environment"},
		{&core.retroSetVideoRefresh, "retro_set_video_refresh"},
		{&core.retroSetControllerPortDevice, "retro_set_controller_port_device"},
		{&core.retroSetInputPoll, "retro_set_input_poll"},
		{&core.retroSetInputState, "retro_set_input_state"},
		{&core.retroSetAudioSample, "retro_set_audio_sample"},
		{&core.retroSetAudioSampleBatch, "retro_set_audio_sample_batch"},
		{&core.retroRun, "retro_run"},
		{&core.retroReset, "retro_reset"},
		{&core.retroLoadGame, "retro_load_game"},
		{&core.retroUnloadGame, "retro_unload_game"},
		{&core.retroSerializeSize, "retro_serialize_size"},
		{&core.retroSerialize, "retro_serialize"},
		{&core.retroUnserialize, "retro_unserialize"},
		{&core.retroGetMemorySize, "retro_get_memory_size"},
		{&core.retroGetMemoryData, "retro_get_memory_data"},
	}

	for _, s := range symbols {
		sym, err := purego.Dlsym(handle, s.name)
		if err != nil {
			_ = purego.Dlclose(handle)
			return nil, fmt.Errorf("dlsym %s: %w", s.name, err)
		}
		purego.RegisterFunc(s.target, sym)
	}

	return core, nil
}

// Init takes care of the library global initialization.
func (core *Core) Init() {
	core.retroInit()
}

// APIVersion returns the RETRO_API_VERSION.
func (core *Core) APIVersion() uint {
	return uint(core.retroAPIVersion())
}

// Deinit takes care of the library global deinitialization.
func (core *Core) Deinit() {
	if core.retroDeinit != nil {
		core.retroDeinit()
	}
	if core.handle != 0 {
		_ = purego.Dlclose(core.handle)
		core.handle = 0
	}
	core.MemoryMap = nil
	environment = nil
	videoRefresh = nil
	audioSample = nil
	audioSampleBatch = nil
	inputPoll = nil
	inputState = nil
	getTimeUsec = nil
	getProcAddress = nil

	cStringPoolMu.Lock()
	cStringPool = nil
	cStringPoolMu.Unlock()
}

// Run runs the game for one video frame.
func (core *Core) Run() {
	core.retroRun()
}

// Reset resets the current game.
func (core *Core) Reset() {
	core.retroReset()
}

// GetSystemInfo returns statically known system info.
func (core *Core) GetSystemInfo() SystemInfo {
	var rsi cSystemInfo
	core.retroGetSystemInfo(&rsi)
	return SystemInfo{
		LibraryName:     goString(rsi.libraryName),
		LibraryVersion:  goString(rsi.libraryVersion),
		ValidExtensions: goString(rsi.validExtensions),
		NeedFullpath:    rsi.needFullpath,
		BlockExtract:    rsi.blockExtract,
	}
}

// GetSystemAVInfo returns information about system audio/video timings and geometry.
func (core *Core) GetSystemAVInfo() SystemAVInfo {
	var avi cSystemAVInfo
	core.retroGetSystemAVInfo(&avi)
	return SystemAVInfo{
		Geometry: GameGeometry{
			AspectRatio: float64(avi.geometry.aspectRatio),
			BaseWidth:   int(avi.geometry.baseWidth),
			BaseHeight:  int(avi.geometry.baseHeight),
			MaxWidth:    int(avi.geometry.maxWidth),
			MaxHeight:   int(avi.geometry.maxHeight),
		},
		Timing: SystemTiming{
			FPS:        avi.timing.fps,
			SampleRate: avi.timing.sampleRate,
		},
	}
}

// LoadGame loads a game.
func (core *Core) LoadGame(gi GameInfo) bool {
	rgi := cGameInfo{
		path: cString(gi.Path),
		size: uintptr(gi.Size),
		data: gi.Data,
	}
	return core.retroLoadGame(&rgi)
}

// SerializeSize returns the amount of data the implementation requires to serialize internal state.
func (core *Core) SerializeSize() uint {
	return uint(core.retroSerializeSize())
}

// Serialize serializes internal state and returns the state as a byte slice.
func (core *Core) Serialize(size uint) ([]byte, error) {
	if size == 0 {
		return nil, errors.New("retro_serialize failed")
	}
	buf := make([]byte, size)
	if !core.retroSerialize(unsafe.Pointer(&buf[0]), uintptr(size)) {
		return nil, errors.New("retro_serialize failed")
	}
	return buf, nil
}

// Unserialize unserializes internal state from a byte slice.
func (core *Core) Unserialize(bytes []byte, size uint) error {
	if size == 0 || len(bytes) == 0 {
		return errors.New("retro_unserialize failed")
	}
	if uint(len(bytes)) > size {
		size = uint(len(bytes))
	}
	if !core.retroUnserialize(unsafe.Pointer(&bytes[0]), uintptr(size)) {
		return errors.New("retro_unserialize failed")
	}
	return nil
}

// UnloadGame unloads a currently loaded game.
func (core *Core) UnloadGame() {
	if core.retroUnloadGame != nil {
		core.retroUnloadGame()
	}
}

// SetEnvironment sets the environment callback. Must be called before Init.
func (core *Core) SetEnvironment(f environmentFunc) {
	environment = f
	core.retroSetEnvironment(cbEnvironment)
}

// SetVideoRefresh sets the video refresh callback.
func (core *Core) SetVideoRefresh(f videoRefreshFunc) {
	videoRefresh = f
	core.retroSetVideoRefresh(cbVideoRefresh)
}

// SetAudioSample sets the audio sample callback.
func (core *Core) SetAudioSample(f audioSampleFunc) {
	audioSample = f
	core.retroSetAudioSample(cbAudioSample)
}

// SetAudioSampleBatch sets the audio sample batch callback.
func (core *Core) SetAudioSampleBatch(f audioSampleBatchFunc) {
	audioSampleBatch = f
	core.retroSetAudioSampleBatch(cbAudioSampleBatch)
}

// SetInputPoll sets the input poll callback.
func (core *Core) SetInputPoll(f inputPollFunc) {
	inputPoll = f
	core.retroSetInputPoll(cbInputPoll)
}

// SetInputState sets the input state callback.
func (core *Core) SetInputState(f inputStateFunc) {
	inputState = f
	core.retroSetInputState(cbInputState)
}

// BindLogCallback is a no-op under purego because retro_log_printf_t is variadic.
func (core *Core) BindLogCallback(_ unsafe.Pointer, _ logFunc) {}

// BindPerfCallback binds f to the perf callback get_time_usec.
func (core *Core) BindPerfCallback(data unsafe.Pointer, f getTimeUsecFunc) {
	getTimeUsec = f
	cb := (*cPerfCallback)(data)
	cb.getTimeUsec = cbGetTimeUsec
}

// SetControllerPortDevice sets the device type attached to a controller port.
func (core *Core) SetControllerPortDevice(port uint, device uint32) {
	core.retroSetControllerPortDevice(uint32(port), device)
}

func coreEnvironment(cmd uintptr, data unsafe.Pointer) uintptr {
	if environment == nil {
		return 0
	}
	if environment(uint32(cmd), data) {
		return 1
	}
	return 0
}

func coreVideoRefresh(data unsafe.Pointer, width, height, pitch uintptr) uintptr {
	if videoRefresh != nil {
		videoRefresh(data, int32(width), int32(height), int32(pitch))
	}
	return 0
}

func coreInputPoll() uintptr {
	if inputPoll != nil {
		inputPoll()
	}
	return 0
}

func coreInputState(port, device, index, id uintptr) uintptr {
	if inputState == nil {
		return 0
	}
	return uintptr(uint16(inputState(uint(port), uint32(device), uint(index), uint(id))))
}

func coreAudioSample(left, right uintptr) uintptr {
	if audioSample != nil {
		audioSample(int16(left), int16(right))
	}
	return 0
}

func coreAudioSampleBatch(buf unsafe.Pointer, frames uintptr) uintptr {
	if audioSampleBatch == nil || buf == nil || frames == 0 {
		return 0
	}
	slice := unsafe.Slice((*byte)(buf), int(frames)*4)
	return uintptr(audioSampleBatch(slice, int32(frames))) / 4
}

func coreGetTimeUsec() uintptr {
	if getTimeUsec == nil {
		return 0
	}
	return uintptr(getTimeUsec())
}

func coreGetCurrentFramebuffer() uintptr {
	return currentFramebufferVal
}

func coreGetProcAddress(sym *byte) uintptr {
	if getProcAddress == nil {
		return 0
	}
	return getProcAddress(goString(sym))
}

// SetCurrentFramebufferValue updates the framebuffer callback target.
func SetCurrentFramebufferValue(fb uintptr) {
	currentFramebufferVal = fb
}

// SetData is a setter for the data of a GameInfo type.
// Callers passing a Go slice should keep it alive for the duration of LoadGame.
func (gi *GameInfo) SetData(bytes []byte) {
	if len(bytes) == 0 {
		gi.Data = nil
		return
	}
	b := make([]byte, len(bytes))
	copy(b, bytes)
	cStringPoolMu.Lock()
	cStringPool = append(cStringPool, b)
	cStringPoolMu.Unlock()
	gi.Data = unsafe.Pointer(&b[0])
}

// Environment helpers

// GetPixelFormat returns the pixel format in EnvironmentSetPixelFormat.
func GetPixelFormat(data unsafe.Pointer) uint32 {
	return *(*uint32)(data)
}

// GetVariable returns a Variable.
func GetVariable(data unsafe.Pointer) *Variable {
	return (*Variable)(data)
}

// GetVariables returns the list of Variable needed by a core.
func GetVariables(data unsafe.Pointer) []Variable {
	var vars []Variable
	for {
		v := (*Variable)(data)
		if v.key == nil || v.value == nil {
			break
		}
		vars = append(vars, *v)
		data = unsafe.Add(data, unsafe.Sizeof(*v))
	}
	return vars
}

// GetCoreOptionDefinitions returns the list of CoreOptionDefinition needed by a core.
func GetCoreOptionDefinitions(data unsafe.Pointer) []CoreOptionDefinition {
	var definitions []CoreOptionDefinition
	for {
		v := (*CoreOptionDefinition)(data)
		if v.key == nil {
			break
		}
		definitions = append(definitions, *v)
		data = unsafe.Add(data, unsafe.Sizeof(*v))
	}
	return definitions
}

// GetCoreOptionsIntl returns the list of CoreOptionsIntl needed by a core.
func GetCoreOptionsIntl(data unsafe.Pointer) []CoreOptionDefinition {
	intl := (*cCoreOptionsIntl)(data)
	return GetCoreOptionDefinitions(unsafe.Pointer(intl.us))
}

// GetMemoryMap returns the list of memory regions in EnvironmentSetMemoryMaps.
func GetMemoryMap(data unsafe.Pointer) []MemoryDescriptor {
	cMemmap := (*cMemoryMap)(data)
	descriptors := make([]MemoryDescriptor, int(cMemmap.numDescriptors))
	for i := 0; i < len(descriptors); i++ {
		cDescriptor := unsafe.Add(unsafe.Pointer(cMemmap.descriptors), uintptr(i)*unsafe.Sizeof(cMemoryDescriptor{}))
		d := *(*cMemoryDescriptor)(cDescriptor)
		descriptors[i] = MemoryDescriptor{
			Flags:      d.flags,
			Ptr:        d.ptr,
			Offset:     d.offset,
			Start:      d.start,
			Select:     d._select,
			Disconnect: d.disconnect,
			Len:        d.len,
			Addrspace:  goString(d.addrspace),
		}
	}
	return descriptors
}

// GetGeometry returns the game geometry in EnvironmentSetGeometry.
func GetGeometry(data unsafe.Pointer) GameGeometry {
	geometry := (*cGameGeometry)(data)
	return GameGeometry{
		AspectRatio: float64(geometry.aspectRatio),
		BaseWidth:   int(geometry.baseWidth),
		BaseHeight:  int(geometry.baseHeight),
		MaxWidth:    int(geometry.maxWidth),
		MaxHeight:   int(geometry.maxHeight),
	}
}

// GetSystemAVInfo returns the AV info in EnvironmentSetSystemAVInfo.
func GetSystemAVInfo(data unsafe.Pointer) SystemAVInfo {
	avi := (*cSystemAVInfo)(data)
	return SystemAVInfo{
		Geometry: GameGeometry{
			AspectRatio: float64(avi.geometry.aspectRatio),
			BaseWidth:   int(avi.geometry.baseWidth),
			BaseHeight:  int(avi.geometry.baseHeight),
			MaxWidth:    int(avi.geometry.maxWidth),
			MaxHeight:   int(avi.geometry.maxHeight),
		},
		Timing: SystemTiming{
			FPS:        avi.timing.fps,
			SampleRate: avi.timing.sampleRate,
		},
	}
}

// SetBool sets a boolean in an environment callback.
func SetBool(data unsafe.Pointer, val bool) {
	*(*bool)(data) = val
}

// SetString sets a C string pointer in an environment callback.
func SetString(data unsafe.Pointer, val string) {
	*(**byte)(data) = cString(val)
}

// SetUint sets an unsigned int in an environment callback.
func SetUint(data unsafe.Pointer, val uint) {
	*(*uint32)(data) = uint32(val)
}

// SetFrameTimeCallback sets the FrameTimeCallback.
func (core *Core) SetFrameTimeCallback(data unsafe.Pointer) {
	c := *(*cFrameTimeCallback)(data)
	var fn func(int64)
	if c.callback != 0 {
		purego.RegisterFunc(&fn, c.callback)
	}
	core.FrameTimeCallback = &FrameTimeCallback{
		Reference: c.reference,
		Callback:  fn,
	}
}

// SetHWRenderCallback sets the HWRenderCallback.
func SetHWRenderCallback(
	data unsafe.Pointer,
	currentFramebuffer getCurrentFramebufferFunc,
	procAddress getProcAddressFunc,
) *HWRenderCallback {
	c := (*cHWRenderCallback)(data)
	getProcAddress = procAddress
	SetCurrentFramebufferValue(currentFramebuffer())
	c.getCurrentFramebuffer = cbGetCurrentFramebuffer
	c.getProcAddress = cbGetProcAddress

	var resetFn, destroyFn func()
	if c.contextReset != 0 {
		purego.RegisterFunc(&resetFn, c.contextReset)
	}
	if c.contextDestroy != 0 {
		purego.RegisterFunc(&destroyFn, c.contextDestroy)
	}

	return &HWRenderCallback{
		HWContextType:    c.contextType,
		ContextReset:     resetFn,
		Depth:            c.depth,
		Stencil:          c.stencil,
		BottomLeftOrigin: c.bottomLeftOrigin,
		VersionMajor:     uint(c.versionMajor),
		VersionMinor:     uint(c.versionMinor),
		CacheContext:     c.cacheContext,
		ContextDestroy:   destroyFn,
		DebugContext:     c.debugContext,
	}
}

// SetAudioCallback sets the AudioCallback.
func (core *Core) SetAudioCallback(data unsafe.Pointer) {
	c := *(*cAudioCallback)(data)
	var cbFn func()
	var setStateFn func(bool)
	if c.callback != 0 {
		purego.RegisterFunc(&cbFn, c.callback)
	}
	if c.setState != 0 {
		purego.RegisterFunc(&setStateFn, c.setState)
	}
	core.AudioCallback = &AudioCallback{
		Callback: cbFn,
		SetState: setStateFn,
	}
}

// GetMemorySize returns the size of a region of memory.
func (core *Core) GetMemorySize(id uint32) uint {
	return uint(core.retroGetMemorySize(id))
}

// GetMemoryData returns a pointer to a region of memory.
func (core *Core) GetMemoryData(id uint32) unsafe.Pointer {
	return core.retroGetMemoryData(id)
}

// DiskControlCallback is an interface to eject and insert disk images.
type DiskControlCallback struct {
	SetEjectState func(bool)
	GetEjectState func() bool
	GetImageIndex func() uint
	SetImageIndex func(uint)
	GetNumImages  func() uint
}

// SetDiskControlCallback sets the disk control interface.
func (core *Core) SetDiskControlCallback(data unsafe.Pointer) {
	if data == nil {
		return
	}
	c := *(*cDiskControlCallback)(data)
	var (
		setEject func(bool) bool
		getEject func() bool
		getIdx   func() uint32
		setIdx   func(uint32) bool
		getNum   func() uint32
	)
	if c.setEjectState != 0 {
		purego.RegisterFunc(&setEject, c.setEjectState)
	}
	if c.getEjectState != 0 {
		purego.RegisterFunc(&getEject, c.getEjectState)
	}
	if c.getImageIndex != 0 {
		purego.RegisterFunc(&getIdx, c.getImageIndex)
	}
	if c.setImageIndex != 0 {
		purego.RegisterFunc(&setIdx, c.setImageIndex)
	}
	if c.getNumImages != 0 {
		purego.RegisterFunc(&getNum, c.getNumImages)
	}

	core.DiskControlCallback = &DiskControlCallback{
		SetEjectState: func(state bool) {
			if setEject != nil {
				setEject(state)
			}
		},
		GetEjectState: func() bool {
			if getEject != nil {
				return getEject()
			}
			return false
		},
		GetImageIndex: func() uint {
			if getIdx != nil {
				return uint(getIdx())
			}
			return 0
		},
		SetImageIndex: func(index uint) {
			if setIdx != nil {
				setIdx(uint32(index))
			}
		},
		GetNumImages: func() uint {
			if getNum != nil {
				return uint(getNum())
			}
			return 0
		},
	}
}
