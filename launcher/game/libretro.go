// Package game runs a libretro core: the ABI binding, the frame conversion,
// the controller reading and its sample ring, and the session that ties them
// to an Ebiten frame. Doc 07 covers the ABI rules, docs 10 and 11 the output.
package game

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The pixel formats a core may hand back.
const (
	pixelFormat0RGB1555 uint32 = 0
	pixelFormatXRGB8888 uint32 = 1
	pixelFormatRGB565   uint32 = 2
)

// deviceJoypad is the only RETRO_DEVICE_* this frontend attaches.
const deviceJoypad uint32 = 1

// hwFrameBufferValid is ((void*)-1), which a hardware-rendered core sends in
// place of a CPU framebuffer. No such core runs here, so a session that sees it
// simply keeps the picture it has.
const hwFrameBufferValid = ^uintptr(0)

// deviceIDJoypadMask asks for all sixteen buttons in one query, which the
// bottom row of the RetroPad makes safe.
const deviceIDJoypadMask = 256

// Environment commands, from libretro.h.
const (
	envGetCanDupe            uint32 = 3
	envGetSystemDirectory    uint32 = 9
	envSetPixelFormat        uint32 = 10
	envSetInputDescriptors   uint32 = 11
	envSetHWRender           uint32 = 14
	envGetVariable           uint32 = 15
	envSetVariables          uint32 = 16
	envGetVariableUpdate     uint32 = 17
	envSetSupportNoGame      uint32 = 18
	envGetLogInterface       uint32 = 27
	envGetSaveDirectory      uint32 = 31
	envSetSystemAVInfo       uint32 = 32
	envSetControllerInfo     uint32 = 35
	envSetGeometry           uint32 = 37
	envGetLanguage           uint32 = 39
	envGetInputBitmasks      uint32 = 51 | 0x10000
	envGetCoreOptionsVersion uint32 = 52
	envSetCoreOptions        uint32 = 53
)

// The C layouts below mirror libretro.h on a 64-bit LP64 platform. They are
// the one place a wrong field order is a crash instead of a compile error.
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
		_        uint32 // padding to the float64 alignment of timing
		timing   cSystemTiming
	}

	cSystemInfo struct {
		_               *byte
		_               *byte
		validExtensions *byte
		_               bool
		_               bool
		_               [6]byte
	}

	cGameInfo struct {
		path *byte
		data unsafe.Pointer
		size uintptr
		_    *byte
	}

	cVariable struct {
		key   *byte
		value *byte
	}
)

// geometry is a core's picture size.
type geometry struct {
	Width  int
	Height int
	Aspect float64
}

// core is one loaded .so and its bound ABI functions.
type core struct {
	handle uintptr

	retroInit                    func()
	retroDeinit                  func()
	retroGetSystemInfo           func(*cSystemInfo)
	retroGetSystemAVInfo         func(*cSystemAVInfo)
	retroSetEnvironment          func(uintptr)
	retroSetVideoRefresh         func(uintptr)
	retroSetAudioSampleBatch     func(uintptr)
	retroSetControllerPortDevice func(uint32, uint32)
	retroSetInputPoll            func(uintptr)
	retroSetInputState           func(uintptr)
	retroRun                     func()
	retroLoadGame                func(*cGameInfo) bool
	retroUnloadGame              func()
}

// active is the session the ABI callbacks dispatch to.
//
// The trampolines are bound once for the process, because purego keeps a fixed
// callback table, so each session installs itself here before it lets the core
// call anything back.
var (
	active    *Session
	callbacks sync.Once
	cbEnv     uintptr
	cbVideo   uintptr
	cbAudio   uintptr
	cbPoll    uintptr
	cbState   uintptr
)

func bindCallbacks() {
	callbacks.Do(func() {
		cbEnv = purego.NewCallback(callEnvironment)
		cbVideo = purego.NewCallback(callVideoRefresh)
		cbAudio = purego.NewCallback(callAudioBatch)
		cbPoll = purego.NewCallback(callInputPoll)
		cbState = purego.NewCallback(callInputState)
	})
}

// loadCore opens a core and resolves the symbols a session needs. Only these
// are bound: a symbol no caller uses would be a function nobody can reach.
func loadCore(path string) (*core, error) {
	bindCallbacks()

	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("core path %s: %w", path, err)
	}
	handle, err := purego.Dlopen(abs, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, fmt.Errorf("dlopen %s: %w", abs, err)
	}

	c := &core{handle: handle}
	symbols := []struct {
		target any
		name   string
	}{
		{&c.retroInit, "retro_init"},
		{&c.retroDeinit, "retro_deinit"},
		{&c.retroGetSystemInfo, "retro_get_system_info"},
		{&c.retroGetSystemAVInfo, "retro_get_system_av_info"},
		{&c.retroSetEnvironment, "retro_set_environment"},
		{&c.retroSetVideoRefresh, "retro_set_video_refresh"},
		{&c.retroSetAudioSampleBatch, "retro_set_audio_sample_batch"},
		{&c.retroSetControllerPortDevice, "retro_set_controller_port_device"},
		{&c.retroSetInputPoll, "retro_set_input_poll"},
		{&c.retroSetInputState, "retro_set_input_state"},
		{&c.retroRun, "retro_run"},
		{&c.retroLoadGame, "retro_load_game"},
		{&c.retroUnloadGame, "retro_unload_game"},
	}
	for _, s := range symbols {
		sym, err := purego.Dlsym(handle, s.name)
		if err != nil {
			_ = purego.Dlclose(handle)
			return nil, fmt.Errorf("dlsym %s: %w", s.name, err)
		}
		purego.RegisterFunc(s.target, sym)
	}
	return c, nil
}

// extension is the first file suffix the core declares, without the dot. The
// session uses it to decide whether a ROM has to be unpacked first.
func (c *core) extension() string {
	var si cSystemInfo
	c.retroGetSystemInfo(&si)
	first, _, _ := strings.Cut(goString(si.validExtensions), "|")
	return first
}

// avInfo reports the geometry, frame rate and sample rate the core will run
// at. The rates matter as much as the size: the ring resamples from the core's
// rate to the output's, and the frame loop paces itself off the core's fps.
func (c *core) avInfo() (geometry, float64, int) {
	var avi cSystemAVInfo
	c.retroGetSystemAVInfo(&avi)
	g := geometry{
		Width:  int(avi.geometry.baseWidth),
		Height: int(avi.geometry.baseHeight),
		Aspect: float64(avi.geometry.aspectRatio),
	}
	fps := avi.timing.fps
	if fps <= 0 {
		fps = 60
	}
	rate := int(avi.timing.sampleRate)
	if rate <= 0 {
		rate = 44100
	}
	return g, fps, rate
}

// detach releases a core that never initialized, for the load paths that fail
// before retro_init could run.
func (c *core) detach() {
	if c.handle != 0 {
		_ = purego.Dlclose(c.handle)
		c.handle = 0
		active = nil
	}
}

// install points the ABI callbacks at s. It must run before retro_load_game.
func (c *core) install(s *Session) {
	active = s
	c.retroSetEnvironment(cbEnv)
	c.retroSetVideoRefresh(cbVideo)
	c.retroSetAudioSampleBatch(cbAudio)
	c.retroSetInputPoll(cbPoll)
	c.retroSetInputState(cbState)
}

// loadGame hands the content over. path is what the core opens when it needs
// the file; data is the in-memory copy it reads instead when it can.
func (c *core) loadGame(path string, data []byte) bool {
	gi := cGameInfo{path: cString(path), size: uintptr(len(data))}
	if len(data) > 0 {
		gi.data = unsafe.Pointer(&data[0])
	}
	return c.retroLoadGame(&gi)
}

// close unloads the game, deinitializes the core, and releases the handle.
func (c *core) close() {
	if c.handle == 0 {
		return
	}
	c.retroUnloadGame()
	c.retroDeinit()
	_ = purego.Dlclose(c.handle)
	c.handle = 0
	active = nil
}

func goString(p *byte) string {
	if p == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

// cString returns a NUL-terminated copy. A core may keep the pointers it is
// handed for the whole session, so the session keeps them reachable through
// its keep lists rather than letting the garbage collector take them back.
func cString(s string) *byte { return keepString(&active.strings, s) }

func keepString(keep *[][]byte, s string) *byte {
	b := append([]byte(s), 0)
	*keep = append(*keep, b)
	return &b[0]
}

func setBool(data unsafe.Pointer, v bool)     { *(*bool)(data) = v }
func setUint(data unsafe.Pointer, v uint32)   { *(*uint32)(data) = v }
func setString(data unsafe.Pointer, v string) { *(**byte)(data) = cString(v) }

// callEnvironment answers the core's capabilities.
func callEnvironment(cmd uintptr, data unsafe.Pointer) uintptr {
	s := active
	if s == nil || data == nil {
		return 0
	}
	if answerEnvironment(s, uint32(cmd), data) {
		return 1
	}
	return 0
}

// traceEnv logs every environment command when MINIME_DEBUG_ENV is set. A core
// that refuses to load is almost always asking for something the frontend
// answered wrongly, and the sequence is the only way to see which.
var traceEnv = os.Getenv("MINIME_DEBUG_ENV") != ""

func answerEnvironment(s *Session, cmd uint32, data unsafe.Pointer) (ok bool) {
	if traceEnv {
		defer func() { log.Printf("env %d -> %v", cmd, ok) }()
	}
	return answer(s, cmd, data)
}

// answer is the decision itself.
func answer(s *Session, cmd uint32, data unsafe.Pointer) bool {
	// Commands that need no session state are answered first, so the switch that
	// does need it stays short enough to read in one screen.
	if answerConstant(cmd, data) {
		return true
	}
	switch cmd {
	case envSetPixelFormat:
		format := *(*uint32)(data)
		if format > pixelFormatRGB565 {
			return false
		}
		s.pixelFormat = format
		return true
	case envGetSystemDirectory:
		setString(data, s.systemDir)
		return true
	case envGetSaveDirectory:
		setString(data, s.saveDir)
		return true
	case envSetVariables:
		s.storeVariables(data)
		return true
	case envGetVariable:
		value, ok := s.options[goString((*cVariable)(data).key)]
		if ok {
			setString(data, value)
		}
		return ok
	case envSetGeometry:
		s.applyGeometry(readGeometry(data))
		return true
	case envSetSystemAVInfo:
		g, fps := readAVInfo(data)
		s.applyGeometry(g)
		if fps > 0 {
			s.fps = fps
		}
		return true
	}
	// SET_HW_RENDER, GET_LOG_INTERFACE and SET_CORE_OPTIONS are refused: there
	// is no GL context to hand out, a variadic log callback cannot be written
	// through purego, and the option list is not shown yet, so v0 variables are
	// the only source of defaults.
	return false
}

// answerConstant handles the commands whose whole answer is a fixed value: a
// yes, a false, or a zero. The zeroes are the language (English) and the core
// options API version (v0, which is what the variable list uses).
func answerConstant(cmd uint32, data unsafe.Pointer) bool {
	switch cmd {
	case envGetCanDupe, envSetInputDescriptors, envSetControllerInfo,
		envSetSupportNoGame:
		return true
	case envGetVariableUpdate:
		setBool(data, false)
		return true
	case envGetInputBitmasks:
		setBool(data, true)
		return true
	case envGetCoreOptionsVersion, envGetLanguage:
		setUint(data, 0)
		return true
	}
	return false
}

// storeVariables records the v0 option list, so a core that asks for a value
// receives a real answer instead of its compiled-in default.
func (s *Session) storeVariables(data unsafe.Pointer) {
	for ptr := data; ; ptr = unsafe.Add(ptr, unsafe.Sizeof(cVariable{})) {
		v := (*cVariable)(ptr)
		if v.key == nil || v.value == nil {
			return
		}
		if _, seen := s.options[goString(v.key)]; !seen {
			s.options[goString(v.key)] = firstChoice(goString(v.value))
		}
	}
}

// firstChoice drops the description of a v0 "Desc; a|b|c" value and keeps the
// first choice, which is the default.
func firstChoice(value string) string {
	_, choices, ok := strings.Cut(value, "; ")
	if !ok {
		return value
	}
	first, _, _ := strings.Cut(choices, "|")
	return first
}
func readGeometry(data unsafe.Pointer) geometry {
	g := (*cGameGeometry)(data)
	return geometry{
		Width:  int(g.baseWidth),
		Height: int(g.baseHeight),
		Aspect: float64(g.aspectRatio),
	}
}

func readAVInfo(data unsafe.Pointer) (geometry, float64) {
	av := (*cSystemAVInfo)(data)
	return geometry{
		Width:  int(av.geometry.baseWidth),
		Height: int(av.geometry.baseHeight),
		Aspect: float64(av.geometry.aspectRatio),
	}, av.timing.fps
}

func callVideoRefresh(data unsafe.Pointer, width, height, pitch uintptr) uintptr {
	if s := active; s != nil {
		s.videoFrame(data, int(width), int(height), int(pitch))
	}
	return 0
}

func callAudioBatch(data unsafe.Pointer, frames uintptr) uintptr {
	s := active
	if s == nil || data == nil || frames == 0 {
		return 0
	}
	s.ring.Write(unsafe.Slice((*int16)(data), int(frames)*2))
	return frames
}

func callInputPoll() uintptr {
	if s := active; s != nil {
		s.input.poll()
	}
	return 0
}

func callInputState(port, device, index, id uintptr) uintptr {
	s := active
	if s == nil || uint32(device) != deviceJoypad || index != 0 {
		return 0
	}
	return uintptr(s.input.state(int(port), uint16(id)))
}
