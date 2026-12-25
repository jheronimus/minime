// libretro.go holds the libretro ABI as purego bindings, adapted from Ludo.

package game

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

	DiskControlCallback *DiskControlCallback

	retroInit                    func()
	retroDeinit                  func()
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
	retroLoadGame                func(*cGameInfo) bool
	retroUnloadGame              func()
	retroSerializeSize           func() uintptr
	retroSerialize               func(unsafe.Pointer, uintptr) bool
	retroUnserialize             func(unsafe.Pointer, uintptr) bool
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
		us *CoreOptionDefinition
	}

	cCoreOptionDisplay struct {
		key     *byte
		visible bool
	}

	cDiskControlCallback struct {
		setEjectState uintptr
		getEjectState uintptr
		getImageIndex uintptr
		setImageIndex uintptr
		getNumImages  uintptr
	}

	cLogCallback struct {
		log uintptr
	}

	// cHWRenderCallback mirrors struct retro_hw_render_callback on LP64: three
	// leading pointers, four bools packed with padding, two u32 versions,
	// cache_context, the destroy pointer, then the debug bool.
	cHWRenderCallback struct {
		contextType      uint32
		_                uint32
		contextReset     uintptr
		getCurrentFB     uintptr
		getProcAddress   uintptr
		depth            bool
		stencil          bool
		bottomLeftOrigin bool
		_                uint8
		versionMajor     uint32
		versionMinor     uint32
		cacheContext     bool
		_                [3]byte
		contextDestroy   uintptr
		debugContext     bool
		_                [7]byte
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
	desc, _, _ := strings.Cut(goString(v.value), "; ")
	return desc
}

// Choices returns the list of possible choices for a given Variable.
func (v *Variable) Choices() []string {
	_, choices, ok := strings.Cut(goString(v.value), "; ")
	if !ok {
		return nil
	}
	return strings.Split(choices, "|")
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
	for i := range numCoreOptionValuesMax {
		v := cod.values[i]
		if v.value == nil {
			break
		}
		values = append(values, v)
	}
	return values
}

// DefaultValue returns the default value of a CoreOptionDefinition as a string.
func (cod *CoreOptionDefinition) DefaultValue() string {
	return goString(cod.defaultValue)
}

// CoreOptionChoice is a Go-owned choice of a core option definition.
type CoreOptionChoice struct {
	Value string
	Label string
}

// CoreOption is a Go-owned copy of a core option definition, converted at
// environment-callback time: the CoreOptionDefinition C layout points into
// core-owned memory that is only guaranteed valid during the callback.
type CoreOption struct {
	Key     string
	Label   string
	Default string
	Choices []CoreOptionChoice

	// Description is the core's help text for the option. It is empty for
	// options v0 cores and for cores that do not provide one.
	Description string

	// Value is the current effective value. It is only populated in snapshots;
	// the session's coreOptions map is the authoritative store.
	Value string
}

// coreOptionFromVariable copies a v0 core option into Go-owned memory. The first choice is the default per the v0 variable contract.
func coreOptionFromVariable(v *Variable) CoreOption {
	opt := CoreOption{
		Key:     v.Key(),
		Label:   v.Desc(),
		Default: v.DefaultValue(),
	}
	for _, c := range v.Choices() {
		opt.Choices = append(opt.Choices, CoreOptionChoice{Value: c, Label: c})
	}
	return opt
}

// coreOptionFromDefinition copies a v1 core option definition into Go-owned memory, preferring human-readable labels over raw values.
func coreOptionFromDefinition(d *CoreOptionDefinition) CoreOption {
	opt := CoreOption{
		Key:         d.Key(),
		Label:       d.Desc(),
		Default:     d.DefaultValue(),
		Description: d.Info(),
	}
	for _, v := range d.Values() {
		label := v.Label()
		if label == "" {
			label = v.Value()
		}
		opt.Choices = append(opt.Choices, CoreOptionChoice{Value: v.Value(), Label: label})
	}
	return opt
}

// The pixel format the core must use to render into data.
const (
	PixelFormat0RGB1555 uint32 = 0
	PixelFormatXRGB8888 uint32 = 1
	PixelFormatRGB565   uint32 = 2
)

// The RetroPad device and button ids live in platform/pad.go: they are the
// input vocabulary the whole launcher shares, not ABI internals. The unused
// device classes (mouse, keyboard, lightgun, analog) were dropped.

const (
	environmentExperimental uint32 = 0x10000
)

// Environment callback API. See libretro.h for details.
const (
	EnvironmentGetCanDupe              uint32 = 3
	EnvironmentGetSystemDirectory      uint32 = 9
	EnvironmentSetPixelFormat          uint32 = 10
	EnvironmentSetDiskControlInterface uint32 = 13
	EnvironmentSetHWRender             uint32 = 14
	EnvironmentGetVariable             uint32 = 15
	EnvironmentSetVariables            uint32 = 16
	EnvironmentGetVariableUpdate       uint32 = 17
	EnvironmentGetLogInterface         uint32 = 27
	EnvironmentGetSaveDirectory        uint32 = 31
	EnvironmentSetSystemAVInfo         uint32 = 32
	EnvironmentSetGeometry             uint32 = 37
	EnvironmentGetFastforwarding       uint32 = 49 | environmentExperimental
	EnvironmentGetInputBitmasks        uint32 = 51 | environmentExperimental
	EnvironmentGetCoreOptionsVersion   uint32 = 52
	EnvironmentSetCoreOptions          uint32 = 53
	EnvironmentSetCoreOptionsIntl      uint32 = 54
	EnvironmentSetCoreOptionsDisplay   uint32 = 55
)

// Hardware contexts.
const (
	HWContextOpenGLES2       uint32 = 2
	HWContextOpenGLES3       uint32 = 4
	HWContextOpenGLESVersion uint32 = 5
)

type (
	environmentFunc      func(uint32, unsafe.Pointer) bool
	videoRefreshFunc     func(unsafe.Pointer, int32, int32, int32)
	audioSampleFunc      func(int16, int16)
	audioSampleBatchFunc func([]byte, int32) int32
	inputPollFunc        func()
	inputStateFunc       func(uint, uint32, uint, uint) int16
)

var (
	environment      environmentFunc
	videoRefresh     videoRefreshFunc
	audioSample      audioSampleFunc
	audioSampleBatch audioSampleBatchFunc
	inputPoll        inputPollFunc
	inputState       inputStateFunc

	// Registered once so purego's fixed callback table is never exhausted across core reloads.
	callbacksOnce      sync.Once
	cbEnvironment      uintptr
	cbVideoRefresh     uintptr
	cbInputPoll        uintptr
	cbInputState       uintptr
	cbAudioSample      uintptr
	cbAudioSampleBatch uintptr
	cbLogCallback      uintptr
	cStringPool        [][]byte
	cStringPoolMu      sync.Mutex
)

func initCallbacks() {
	callbacksOnce.Do(func() {
		cbEnvironment = purego.NewCallback(coreEnvironment)
		cbVideoRefresh = purego.NewCallback(coreVideoRefresh)
		cbInputPoll = purego.NewCallback(coreInputPoll)
		cbInputState = purego.NewCallback(coreInputState)
		cbAudioSample = purego.NewCallback(coreAudioSample)
		cbAudioSampleBatch = purego.NewCallback(coreAudioSampleBatch)
		cbLogCallback = purego.NewCallback(coreLogCallback)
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

	handle, err := purego.Dlopen(absPath, purego.RTLD_NOW|purego.RTLD_LOCAL)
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
		{&core.retroLoadGame, "retro_load_game"},
		{&core.retroUnloadGame, "retro_unload_game"},
		{&core.retroSerializeSize, "retro_serialize_size"},
		{&core.retroSerialize, "retro_serialize"},
		{&core.retroUnserialize, "retro_unserialize"},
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

// Deinit takes care of the library global deinitialization.
func (core *Core) Deinit() {
	if core.retroDeinit != nil {
		core.retroDeinit()
	}
	core.UnloadHandle()
}

// UnloadHandle closes the dlopen handle and clears callback state without calling retro_deinit (for error paths before Init was called).
func (core *Core) UnloadHandle() {
	if core.handle != 0 {
		_ = purego.Dlclose(core.handle)
		core.handle = 0
	}
	core.DiskControlCallback = nil
	environment = nil
	videoRefresh = nil
	audioSample = nil
	audioSampleBatch = nil
	inputPoll = nil
	inputState = nil

	cStringPoolMu.Lock()
	cStringPool = nil
	cStringPoolMu.Unlock()
}

// Run runs the game for one video frame.
func (core *Core) Run() {
	core.retroRun()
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
	return systemAVInfoFromC(avi)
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

// SerializeInto serializes internal state into buf. The buffer must be at least SerializeSize bytes long.
func (core *Core) SerializeInto(buf []byte) error {
	if len(buf) == 0 || !core.retroSerialize(unsafe.Pointer(&buf[0]), uintptr(len(buf))) {
		return errors.New("retro_serialize failed")
	}
	return nil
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

// BindLogCallback installs the no-op log trampoline into the callback struct a core passes via GET_LOG_INTERFACE. retro_log_printf_t is variadic, so a purego frontend cannot format the message; see coreLogCallback.
func (core *Core) BindLogCallback(data unsafe.Pointer) {
	(*cLogCallback)(data).log = cbLogCallback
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

// coreLogCallback is a no-op: retro_log_printf_t is variadic, which purego callbacks cannot express, so the fixed prefix (level, format string) is all a Go callee can receive. Cores like fceumm call log_cb unconditionally, so the pointer must still be valid.
func coreLogCallback(level uint32, format *byte) {}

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

// GetCoreOptionDisplay returns the visibility hint in EnvironmentSetCoreOptionsDisplay.
func GetCoreOptionDisplay(data unsafe.Pointer) (string, bool) {
	c := (*cCoreOptionDisplay)(data)
	return goString(c.key), c.visible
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
	return systemAVInfoFromC(*(*cSystemAVInfo)(data))
}

func systemAVInfoFromC(avi cSystemAVInfo) SystemAVInfo {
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

// DiskControlCallback is an interface to eject and insert disk images.
type DiskControlCallback struct {
	SetEjectState func(bool)
	GetEjectState func() bool
	GetImageIndex func() uint
	SetImageIndex func(uint) bool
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
		SetImageIndex: func(index uint) bool {
			if setIdx != nil {
				return setIdx(uint32(index))
			}
			return false
		},
		GetNumImages: func() uint {
			if getNum != nil {
				return uint(getNum())
			}
			return 0
		},
	}
}
