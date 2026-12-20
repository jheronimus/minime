// Hardware GL rendering for libretro cores, over EGL/GLES via purego.
//
// Software cores hand the frontend a CPU framebuffer through
// retro_set_video_refresh; HW cores instead negotiate a GL context through
// RETRO_ENVIRONMENT_SET_HW_RENDER and render into a framebuffer the frontend
// names. Minime answers with its own EGL context — deliberately NOT shared
// with Ebiten's GBM context, since frames return through glReadPixels into the
// same CPU frame pipeline the software cores use.
//
// The context migrates between threads: retro_load_game and retro_run may run
// on different goroutines, and an EGL context can only be current on one
// thread at a time, so the session releases it after load and re-acquires it
// on the emulation goroutine.

package game

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// EGL constants (eglplatform.h / eglext.h).
const (
	eglPlatformDeviceEXT    uintptr = 0x313F
	eglPlatformSurfaceless  uintptr = 0x31DD // EGL_PLATFORM_SURFACELESS_MESA
	eglOpenGLESAPI          uintptr = 0x30A0 // EGL_OPENGL_ES_API
	eglSurfaceType          uintptr = 0x3033 // EGL_SURFACE_TYPE
	eglPbufferBit           uintptr = 0x0001 // EGL_PBUFFER_BIT
	eglRenderableType       uintptr = 0x3040 // EGL_RENDERABLE_TYPE
	eglOpenGLES2Bit         uintptr = 0x0004 // EGL_OPENGL_ES2_BIT
	eglOpenGLES3Bit         uintptr = 0x0040 // EGL_OPENGL_ES3_BIT
	eglNone                 uintptr = 0x3038 // EGL_NONE
	eglWidth                uintptr = 0x3057 // EGL_WIDTH
	eglHeight               uintptr = 0x3056 // EGL_HEIGHT
	eglContextClientVersion uintptr = 0x3098 // EGL_CONTEXT_CLIENT_VERSION

	eglDefaultDisplay uintptr = 0
	eglNoSurface      uintptr = 0
	eglNoContext      uintptr = 0
)

// GL enums (GLES2/GLES3).
const (
	glFramebuffer         uint32 = 0x8D40
	glReadFramebuffer     uint32 = 0x8CA8
	glRenderbuffer        uint32 = 0x8D41
	glColorAttachment0    uint32 = 0x8CE0
	glDepthAttachment     uint32 = 0x8D00
	glStencilAttachment   uint32 = 0x8D20
	glTexture2D           uint32 = 0x0DE1
	glRgba                uint32 = 0x1908
	glUnsignedByte        uint32 = 0x1401
	glRgba8               uint32 = 0x8058
	glDepthComponent16    uint32 = 0x81A5
	glStencilIndex8       uint32 = 0x8D48
	glDepth24Stencil8     uint32 = 0x88F0
	glTextureMinFilter    uint32 = 0x2801
	glTextureMagFilter    uint32 = 0x2800
	glTextureWrapS        uint32 = 0x2802
	glTextureWrapT        uint32 = 0x2803
	glLinear              int32  = 0x2601
	glClampToEdge         int32  = 0x812F
	glFramebufferComplete uint32 = 0x8CD5
)

// eglAPI binds the libEGL entry points the context needs. eglGetPlatformDisplay
// exists as both the EGL 1.5 name and the EXT alias depending on the driver.
type eglAPI struct {
	getPlatformDisplay func(platform uintptr, attribs unsafe.Pointer) uintptr
	getDisplay         func(native uintptr) uintptr
	initialize         func(display uintptr, major, minor *int32) bool
	bindAPI            func(api uintptr) bool
	chooseConfig       func(display uintptr, attribs *int32, configs unsafe.Pointer, size int32, num *int32) bool
	createContext      func(display, config, share uintptr, attribs *int32) uintptr
	createPbuffer      func(display, config uintptr, attribs *int32) uintptr
	makeCurrent        func(display, draw, read, context uintptr) bool
	getError           func() int32
	getProcAddress     func(name *byte) uintptr
	destroySurface     func(display, surface uintptr) bool
	destroyContext     func(display, context uintptr) bool
	getCurrentContext  func() uintptr

	// dmabuf import, for the linear render target
	createImage        func(display, context, target uintptr, buffer uintptr, attribs unsafe.Pointer) uintptr
	destroyImage       func(display, image uintptr) bool
	imageTargetTexture func(target uintptr, image uintptr)
}

var (
	eglOnce sync.Once
	egl     *eglAPI
	eglErr  error
	glesLib uintptr
)

func loadEGL() (*eglAPI, error) {
	eglOnce.Do(func() {
		lib, err := purego.Dlopen("libEGL.so.1", purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err != nil {
			eglErr = fmt.Errorf("dlopen libEGL: %w", err)
			return
		}
		gles, err := purego.Dlopen("libGLESv2.so.2", purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err != nil {
			eglErr = fmt.Errorf("dlopen libGLESv2: %w", err)
			return
		}
		glesLib = gles

		api := &eglAPI{}
		addr := func(names ...string) (uintptr, error) {
			for _, name := range names {
				if a, err := purego.Dlsym(lib, name); err == nil {
					return a, nil
				}
			}
			return 0, fmt.Errorf("missing EGL symbol %v", names)
		}
		// extAddr resolves an extension entry point the way EGL defines it:
		// through eglGetProcAddress first, since GL-side extensions such as
		// glEGLImageTargetTexture2DOES are exported by neither library, then
		// through dlsym on both libEGL and libGLESv2 for drivers that only
		// expose them as plain symbols.
		var getProc func(name *byte) uintptr
		if a, err := addr("eglGetProcAddress"); err == nil {
			purego.RegisterFunc(&getProc, a)
		}
		extAddr := func(names ...string) (uintptr, error) {
			for _, name := range names {
				if getProc != nil {
					if p := getProc(cString(name)); p != 0 {
						return p, nil
					}
				}
				for _, h := range []uintptr{lib, gles} {
					if a, err := purego.Dlsym(h, name); err == nil {
						return a, nil
					}
				}
			}
			return 0, fmt.Errorf("missing extension symbol %v", names)
		}
		bind := func(target any, names ...string) error {
			a, err := addr(names...)
			if err != nil {
				return err
			}
			purego.RegisterFunc(target, a)
			return nil
		}
		// eglGetPlatformDisplay is optional: without it only the default
		// display path remains.
		if a, err := addr("eglGetPlatformDisplay", "eglGetPlatformDisplayEXT"); err == nil {
			purego.RegisterFunc(&api.getPlatformDisplay, a)
		}
		for _, s := range []struct {
			target any
			names  []string
		}{
			{&api.getDisplay, []string{"eglGetDisplay"}},
			{&api.initialize, []string{"eglInitialize"}},
			{&api.bindAPI, []string{"eglBindAPI"}},
			{&api.chooseConfig, []string{"eglChooseConfig"}},
			{&api.createContext, []string{"eglCreateContext"}},
			{&api.createPbuffer, []string{"eglCreatePbufferSurface"}},
			{&api.makeCurrent, []string{"eglMakeCurrent"}},
			{&api.getError, []string{"eglGetError"}},
			{&api.getProcAddress, []string{"eglGetProcAddress"}},
			{&api.destroySurface, []string{"eglDestroySurface"}},
			{&api.destroyContext, []string{"eglDestroyContext"}},
			{&api.getCurrentContext, []string{"eglGetCurrentContext"}},
		} {
			if err := bind(s.target, s.names...); err != nil {
				eglErr = err
				return
			}
		}

		// The dmabuf path is optional: a driver without the extensions keeps
		// the tiled framebuffer and the slow readback rather than failing to
		// start a hardware-rendering core. All three must resolve for it to be
		// usable, so a partial set is treated as absent.
		if a, err := extAddr("eglCreateImageKHR", "eglCreateImage"); err == nil {
			purego.RegisterFunc(&api.createImage, a)
		}
		if a, err := extAddr("eglDestroyImageKHR", "eglDestroyImage"); err == nil {
			purego.RegisterFunc(&api.destroyImage, a)
		}
		if a, err := extAddr("glEGLImageTargetTexture2DOES"); err == nil {
			purego.RegisterFunc(&api.imageTargetTexture, a)
		}
		if api.createImage == nil || api.destroyImage == nil || api.imageTargetTexture == nil {
			fmt.Fprintf(os.Stderr, "hwgl: dmabuf import incomplete: create=%v destroy=%v texture=%v\n",
				api.createImage != nil, api.destroyImage != nil, api.imageTargetTexture != nil)
		}

		egl = api
	})
	return egl, eglErr
}

// glFuncs are the GLES entry points the frontend itself calls: FBO management
// and the framebuffer readback. The core resolves its own symbols through
// get_proc_address.
type glFuncs struct {
	genFramebuffers      func(n int32, ids *uint32)
	deleteFramebuffers   func(n int32, ids *uint32)
	bindFramebuffer      func(target uint32, fb uint32)
	genRenderbuffers     func(n int32, ids *uint32)
	bindRenderbuffer     func(target uint32, rb uint32)
	renderbufferStorage  func(target uint32, format uint32, w, h int32)
	framebufferTexture2D func(target, attachment, textarget uint32, tex uint32, level int32)
	framebufferRenderbuf func(target, attachment, rbtarget uint32, rb uint32)
	checkFramebuffer     func(target uint32) uint32
	genTextures          func(n int32, ids *uint32)
	deleteTextures       func(n int32, ids *uint32)
	bindTexture          func(target uint32, tex uint32)
	texImage2D           func(target uint32, level int32, internal uint32, w, h, border int32, format, typ uint32, pixels unsafe.Pointer)
	texParameteri        func(target uint32, pname uint32, param int32)
	deleteRenderbuffers  func(n int32, ids *uint32)
	readPixels           func(x, y, w, h int32, format, typ uint32, pixels unsafe.Pointer)
	getString            func(name uint32) *byte
}

// hwGL owns one EGL context, its pbuffer surface and the render-target FBO a
// HW core draws into. wantW/wantH track the largest geometry the core has
// advertised; the FBO is (re)allocated to cover it.
type hwGL struct {
	display uintptr
	context uintptr
	surface uintptr
	config  uintptr
	pbufW   int
	pbufH   int
	eglAPI  *eglAPI
	gl      glFuncs

	wantW, wantH int
	fboW, fboH   int
	fbo          uint32
	tex          uint32
	depthRB      uint32
	stencilRB    uint32
	depthStencil bool // depth and stencil share one packed renderbuffer
	hasDepth     bool
	hasStencil   bool
	fboFailed    bool

	// linear is the render target's storage when the driver accepted a
	// linear dma-buf; nil means the FBO uses a driver-chosen (tiled) texture
	// and readback pays the CPU untiling cost.
	linear *linearTarget

	coreReset   func()
	coreDestroy func()
	glesVersion int32
}

// activeHW is the session whose context the shared purego callbacks serve.
// Only one session runs at a time, and the callbacks only fire inside its core
// calls, so a single slot is enough.
var activeHW atomic.Pointer[hwGL]

var (
	cbHWGetCurrentFramebuffer = purego.NewCallback(func() uintptr {
		g := activeHW.Load()
		if g == nil {
			return 0
		}
		g.ensureFramebuffer()
		return uintptr(g.fbo)
	})
	cbHWGetProcAddress = purego.NewCallback(func(sym *byte) uintptr {
		g := activeHW.Load()
		if g == nil {
			return 0
		}
		return g.glsym(goString(sym))
	})
)

// newHWGL opens an EGL display, creates a GLES context on a pbuffer surface
// and makes it current on the calling thread.
func newHWGL() (*hwGL, error) {
	api, err := loadEGL()
	if err != nil {
		return nil, err
	}

	// Try the platforms in order of preference: a device platform needs no
	// native display at all, surfaceless is the Mesa fallback, and the default
	// display covers drivers that only know EGL_DEFAULT_DISPLAY. No attempt
	// answers EGL_PLATFORM_GBM_KHR: that would bind us to Ebiten's device
	// platform and needs a native display handle we do not have.
	var display uintptr
	for _, platform := range []uintptr{eglPlatformDeviceEXT, eglPlatformSurfaceless} {
		if api.getPlatformDisplay == nil {
			break
		}
		if d := api.getPlatformDisplay(platform, nil); d != 0 {
			var major, minor int32
			if api.initialize(d, &major, &minor) {
				display = d
				break
			}
		}
	}
	if display == 0 && api.getDisplay != nil {
		if d := api.getDisplay(eglDefaultDisplay); d != 0 {
			var major, minor int32
			if api.initialize(d, &major, &minor) {
				display = d
			}
		}
	}
	if display == 0 {
		return nil, errors.New("no usable EGL display")
	}
	// The display is never terminated: Mesa may hand back the same EGLDisplay
	// Ebiten's GBM backend owns, and eglTerminate would kill the UI context.

	if !api.bindAPI(eglOpenGLESAPI) {
		return nil, fmt.Errorf("eglBindAPI: 0x%x", api.getError())
	}

	configAttribs := []int32{
		int32(eglSurfaceType), int32(eglPbufferBit),
		int32(eglRenderableType), int32(eglOpenGLES2Bit | eglOpenGLES3Bit),
		int32(eglNone),
	}
	var configs [16]uintptr
	var numConfigs int32
	if !api.chooseConfig(display, &configAttribs[0], unsafe.Pointer(&configs[0]), int32(len(configs)), &numConfigs) || numConfigs == 0 {
		return nil, fmt.Errorf("eglChooseConfig: 0x%x", api.getError())
	}
	config := configs[0]

	// Prefer a GLES 3 context; GLES 2 is the fallback for older drivers. A
	// GLES 3 context is a superset, so cores that asked for GLES 2 are fine.
	var context uintptr
	var glesVersion int32
	for _, version := range []int32{3, 2} {
		attribs := []int32{int32(eglContextClientVersion), version, int32(eglNone)}
		context = api.createContext(display, config, eglNoContext, &attribs[0])
		if context != 0 {
			glesVersion = version
			break
		}
	}
	if context == 0 {
		return nil, fmt.Errorf("eglCreateContext: 0x%x", api.getError())
	}

	g := &hwGL{display: display, context: context, config: config, eglAPI: api, glesVersion: glesVersion}
	if err := g.ensureSurface(64, 64); err != nil {
		return nil, err
	}
	if !api.makeCurrent(display, g.surface, g.surface, context) {
		return nil, fmt.Errorf("eglMakeCurrent: 0x%x", api.getError())
	}
	if err := g.loadGLFuncs(); err != nil {
		return nil, err
	}
	fmt.Fprintf(os.Stderr, "hwgl: gles %d renderer=%q\n", glesVersion,
		goString(g.gl.getString(0x1F01)))
	return g, nil
}

// ensureSurface (re)creates the pbuffer at w x h when the current one is
// smaller. The surface only backs framebuffer object 0 — cores render into the
// FBO we hand them — but keeping it at least framebuffer-sized means a core
// that ignores the callback still lands somewhere sane.
func (g *hwGL) ensureSurface(w, h int) error {
	if g.surface != 0 && g.pbufW >= w && g.pbufH >= h {
		return nil
	}
	attribs := []int32{
		int32(eglWidth), int32(w),
		int32(eglHeight), int32(h),
		int32(eglNone),
	}
	surface := g.eglAPI.createPbuffer(g.display, g.config, &attribs[0])
	if surface == 0 {
		return fmt.Errorf("eglCreatePbufferSurface: 0x%x", g.eglAPI.getError())
	}
	old := g.surface
	if !g.eglAPI.makeCurrent(g.display, surface, surface, g.context) {
		return fmt.Errorf("eglMakeCurrent: 0x%x", g.eglAPI.getError())
	}
	if old != 0 {
		_ = g.eglAPI.destroySurface(g.display, old)
	}
	g.surface = surface
	g.pbufW, g.pbufH = w, h
	return nil
}

// ensureCurrent binds the context to the calling thread.
func (g *hwGL) ensureCurrent() error {
	if g.context == 0 {
		return errors.New("no GL context")
	}
	if !g.eglAPI.makeCurrent(g.display, g.surface, g.surface, g.context) {
		return fmt.Errorf("eglMakeCurrent: 0x%x", g.eglAPI.getError())
	}
	return nil
}

// release detaches the context from the calling thread so another thread can
// acquire it. A context can only be current on one thread at a time.
func (g *hwGL) release() {
	if g.context == 0 {
		return
	}
	_ = g.eglAPI.makeCurrent(g.display, eglNoSurface, eglNoSurface, eglNoContext)
}

// glsym resolves a GL entry point through eglGetProcAddress, falling back to
// dlsym on libGLESv2 for drivers that only export it there.
func (g *hwGL) glsym(name string) uintptr {
	if p := g.eglAPI.getProcAddress(cString(name)); p != 0 {
		return p
	}
	if glesLib != 0 {
		if p, err := purego.Dlsym(glesLib, name); err == nil {
			return p
		}
	}
	return 0
}

func (g *hwGL) loadGLFuncs() error {
	gl := &g.gl
	for _, s := range []struct {
		target any
		name   string
	}{
		{&gl.genFramebuffers, "glGenFramebuffers"},
		{&gl.deleteFramebuffers, "glDeleteFramebuffers"},
		{&gl.bindFramebuffer, "glBindFramebuffer"},
		{&gl.genRenderbuffers, "glGenRenderbuffers"},
		{&gl.bindRenderbuffer, "glBindRenderbuffer"},
		{&gl.renderbufferStorage, "glRenderbufferStorage"},
		{&gl.framebufferTexture2D, "glFramebufferTexture2D"},
		{&gl.framebufferRenderbuf, "glFramebufferRenderbuffer"},
		{&gl.checkFramebuffer, "glCheckFramebufferStatus"},
		{&gl.genTextures, "glGenTextures"},
		{&gl.deleteTextures, "glDeleteTextures"},
		{&gl.bindTexture, "glBindTexture"},
		{&gl.texImage2D, "glTexImage2D"},
		{&gl.texParameteri, "glTexParameteri"},
		{&gl.deleteRenderbuffers, "glDeleteRenderbuffers"},
		{&gl.readPixels, "glReadPixels"},
		{&gl.getString, "glGetString"},
	} {
		addr := g.glsym(s.name)
		if addr == 0 {
			return fmt.Errorf("resolve GL symbol %s", s.name)
		}
		purego.RegisterFunc(s.target, addr)
	}
	return nil
}

// accept fills in the frontend half of the core's retro_hw_render_callback and
// binds the core's reset/destroy hooks. Only GLES context types are accepted:
// Vulkan and D3D have no presentation path through Ebiten.
func (g *hwGL) accept(cb *cHWRenderCallback) error {
	switch cb.contextType {
	case HWContextOpenGLES2, HWContextOpenGLES3, HWContextOpenGLESVersion:
	default:
		return fmt.Errorf("unsupported hw context type %d", cb.contextType)
	}
	cb.getCurrentFB = cbHWGetCurrentFramebuffer
	cb.getProcAddress = cbHWGetProcAddress
	if cb.contextReset != 0 {
		var reset func()
		purego.RegisterFunc(&reset, cb.contextReset)
		g.coreReset = reset
	}
	if cb.contextDestroy != 0 {
		var destroy func()
		purego.RegisterFunc(&destroy, cb.contextDestroy)
		g.coreDestroy = destroy
	}
	g.hasDepth = cb.depth
	g.hasStencil = cb.stencil
	g.depthStencil = cb.depth && cb.stencil
	activeHW.Store(g)
	return nil
}

// geometry records the largest output the core has advertised and re-runs the
// core's context reset when the FBO must grow to cover it — the core re-queries
// get_current_framebuffer during that reset and picks up the new size. The
// reset only runs while the context is current on this thread (inside
// retro_run); off-thread callers skip it rather than crash on unbound GL.
func (g *hwGL) geometry(w, h int) {
	if w <= 0 || h <= 0 {
		return
	}
	g.wantW = max(g.wantW, w)
	g.wantH = max(g.wantH, h)
	if g.fbo == 0 || g.wantW <= g.fboW && g.wantH <= g.fboH || g.coreReset == nil {
		return
	}
	if g.eglAPI.getCurrentContext() != g.context {
		fmt.Fprintf(os.Stderr, "hwgl: skipping context reset, context not current\n")
		return
	}
	g.coreReset()
}

// ensureFramebuffer (re)allocates the render-target FBO at the wanted size.
// GL names are never reused across sizes, so growth deletes and recreates.
func (g *hwGL) ensureFramebuffer() {
	w, h := g.wantW, g.wantH
	if w <= 0 {
		w = 640 // libretro's conventional base size before avinfo arrives
	}
	if h <= 0 {
		h = 480
	}
	if g.fbo != 0 && g.fboW == w && g.fboH == h {
		return
	}
	g.freeFramebuffer()
	if err := g.ensureSurface(max(w, 64), max(h, 64)); err != nil {
		fmt.Fprintf(os.Stderr, "hwgl: %v\n", err)
		return
	}

	gl := &g.gl

	// Prefer a linear colour attachment: it turns the per-frame readback from
	// a CPU untiling pass (~74ms at 640x480) into a plain copy; see the linear
	// target section below. The tiled texture stays as the fallback.
	var tex uint32
	if target, err := g.newLinearTarget(w, h); err == nil {
		g.linear = target
		tex = target.tex
	} else {
		if _, forced := os.LookupEnv("MINIME_TILED_FBO"); !forced {
			fmt.Fprintf(os.Stderr, "hwgl: linear target unavailable, using tiled: %v\n", err)
		}
		gl.genTextures(1, &tex)
		gl.bindTexture(glTexture2D, tex)
		gl.texImage2D(glTexture2D, 0, glRgba8, int32(w), int32(h), 0, glRgba, glUnsignedByte, nil)
		gl.texParameteri(glTexture2D, glTextureMinFilter, glLinear)
		gl.texParameteri(glTexture2D, glTextureMagFilter, glLinear)
		gl.texParameteri(glTexture2D, glTextureWrapS, glClampToEdge)
		gl.texParameteri(glTexture2D, glTextureWrapT, glClampToEdge)
	}

	// Depth and stencil share one packed renderbuffer when both are requested,
	// matching the libretro contract ("a packed 24/8 buffer will be added").
	var depthRB, stencilRB uint32
	if g.depthStencil {
		gl.genRenderbuffers(1, &depthRB)
		gl.bindRenderbuffer(glRenderbuffer, depthRB)
		gl.renderbufferStorage(glRenderbuffer, glDepth24Stencil8, int32(w), int32(h))
	} else {
		if g.hasDepth {
			gl.genRenderbuffers(1, &depthRB)
			gl.bindRenderbuffer(glRenderbuffer, depthRB)
			gl.renderbufferStorage(glRenderbuffer, glDepthComponent16, int32(w), int32(h))
		}
		if g.hasStencil {
			gl.genRenderbuffers(1, &stencilRB)
			gl.bindRenderbuffer(glRenderbuffer, stencilRB)
			gl.renderbufferStorage(glRenderbuffer, glStencilIndex8, int32(w), int32(h))
		}
	}

	var fbo uint32
	gl.genFramebuffers(1, &fbo)
	gl.bindFramebuffer(glFramebuffer, fbo)
	gl.framebufferTexture2D(glFramebuffer, glColorAttachment0, glTexture2D, tex, 0)
	if g.depthStencil {
		gl.framebufferRenderbuf(glFramebuffer, glDepthAttachment, glRenderbuffer, depthRB)
		gl.framebufferRenderbuf(glFramebuffer, glStencilAttachment, glRenderbuffer, depthRB)
	} else {
		if depthRB != 0 {
			gl.framebufferRenderbuf(glFramebuffer, glDepthAttachment, glRenderbuffer, depthRB)
		}
		if stencilRB != 0 {
			gl.framebufferRenderbuf(glFramebuffer, glStencilAttachment, glRenderbuffer, stencilRB)
		}
	}
	g.fbo, g.tex, g.depthRB, g.stencilRB = fbo, tex, depthRB, stencilRB
	g.fboW, g.fboH = w, h
	fmt.Fprintf(os.Stderr, "hwgl: framebuffer %dx%d\n", w, h)
	if status := gl.checkFramebuffer(glFramebuffer); status != glFramebufferComplete {
		fmt.Fprintf(os.Stderr, "hwgl: framebuffer incomplete (status 0x%x, gles %d) at %dx%d\n", status, g.glesVersion, w, h)
		g.fboFailed = true
		return
	}
	g.fboFailed = false
}

// freeFramebuffer releases the current FBO's GL objects. The context must be current.
func (g *hwGL) freeFramebuffer() {
	gl := &g.gl
	if g.fbo != 0 {
		gl.deleteFramebuffers(1, &g.fbo)
		g.fbo = 0
	}
	// The linear target owns its texture, so it is released whole.
	if g.linear != nil {
		g.linear.release(g)
		g.linear = nil
		g.tex = 0
	}
	if g.tex != 0 {
		gl.deleteTextures(1, &g.tex)
		g.tex = 0
	}
	if g.depthRB != 0 {
		gl.deleteRenderbuffers(1, &g.depthRB)
		g.depthRB = 0
	}
	if g.stencilRB != 0 {
		gl.deleteRenderbuffers(1, &g.stencilRB)
		g.stencilRB = 0
	}
	g.fboW, g.fboH = 0, 0
}

// readFrame copies the core's rendered image out of the FBO into dst, which
// must hold w*h*4 bytes. The rows come back bottom-up and stay that way: the
// core negotiates bottom_left_origin, the presenter folds the flip into its
// draw transform, and only a screenshot or thumbnail pays for real row order.
//
// The read is synchronous, and stays that way. A pixel-pack buffer was tried and
// measured slower, not faster: reading into a pack buffer and mapping it a frame
// later cost 41ms per 640x480 frame against 27ms for the direct read. Panfrost
// resolves the pack blit synchronously, so the pipeline only added a copy.
func (g *hwGL) readFrame(dst []byte, w, h int) bool {
	if g.fbo == 0 || g.fboFailed || w <= 0 || h <= 0 || len(dst) < w*h*4 {
		return false
	}
	if w > g.fboW || h > g.fboH {
		fmt.Fprintf(os.Stderr, "hwgl: frame %dx%d exceeds fbo %dx%d\n", w, h, g.fboW, g.fboH)
		return false
	}
	g.gl.bindFramebuffer(glReadFramebuffer, g.fbo)
	g.gl.readPixels(0, 0, int32(w), int32(h), glRgba, glUnsignedByte, unsafe.Pointer(&dst[0]))
	return true
}

// contextDestroy runs the core's GL teardown with the context current, then
// releases the thread. Call before retro_unload_game/retro_deinit.
func (g *hwGL) contextDestroy() {
	if g.coreDestroy != nil {
		if err := g.ensureCurrent(); err == nil {
			g.coreDestroy()
		}
	}
	g.release()
}

// close releases all GL/EGL objects. Call after the core is deinitialized; no
// core functions may be invoked afterwards.
func (g *hwGL) close() {
	if g.context == 0 {
		return
	}
	_ = g.ensureCurrent()
	g.freeFramebuffer()
	if g.surface != 0 {
		_ = g.eglAPI.destroySurface(g.display, g.surface)
		g.surface = 0
	}
	_ = g.eglAPI.destroyContext(g.display, g.context)
	g.context = 0
	activeHW.Store(nil)
}

// --- Linear render target ---
//
// Mesa's Panfrost driver hands back a *tiled* framebuffer: glReadPixels from it
// has to be untiled on the CPU, one pixel at a time, because Mali-G31 has no
// hardware blitter for tiled copies (ROCKNIX documents the same gap and works
// around it for PPSSPP). Measured on the handheld that costs ~0.24µs per pixel,
// which is 74ms for a 640x480 frame — the entire frame budget.
//
// Allocating the colour attachment from a *linear* dma-buf removes the untiling:
// glReadPixels then does a plain copy. The buffer comes from gbm with
// GBM_BO_USE_LINEAR, is imported into GLES as an EGLImage, and is attached to
// the core's FBO in place of a driver-chosen texture. The tiled texture in
// ensureFramebuffer stays as the fallback when the import fails.
//
// Rendering into linear memory loses the GPU's tiling, which costs fill rate.
// That is the right trade here: profiling shows the GPU spends ~3ms per frame on
// this core while the readback spends ~77ms, so trading a little rasterisation
// throughput for a flat copy is a large net win.
// DRM/EGL constants for the linear-buffer path.
const (
	// GLES's GL_RGBA8 texel is bytes R,G,B,A, which on little-endian is
	// DRM_FORMAT_ABGR8888. ARGB8888 stores B,G,R,A and either imports with
	// swapped channels or is refused outright as a render target.
	drmFormatABGR8888  uint32 = 0x34324241 // DRM_FORMAT_ABGR8888
	drmFormatModLinear uint64 = 0          // DRM_FORMAT_MOD_LINEAR

	// GBM_BO_USE_LINEAR asks gbm for a buffer without the driver's tiling;
	// GBM_BO_USE_RENDERING marks it as a render target, without which the
	// driver may return a format GLES refuses to import.
	gbmUseLinear    uint32 = 1 << 4
	gbmUseRendering uint32 = 1 << 2

	// EGL attribute names and values are 32-bit EGLint, not uintptr: a wider
	// element type makes the driver read past each name/value pair.
	eglLinuxDMABufEXT            int32 = 0x3270
	eglLinuxDRMFourCCEXT         int32 = 0x3271
	eglDMABufPlane0FDEXT         int32 = 0x3272
	eglDMABufPlane0OffsetEXT     int32 = 0x3273
	eglDMABufPlane0PitchEXT      int32 = 0x3274
	eglDMABufPlane0ModifierLoEXT int32 = 0x3443
	eglDMABufPlane0ModifierHiEXT int32 = 0x3444
	eglImagePreservedKHR         int32 = 0x30D2
)

// gbmAPI binds the libgbm entry points a linear buffer needs.
type gbmAPI struct {
	createDevice  func(fd int32) uintptr
	destroyDevice func(device uintptr)
	boCreate      func(device uintptr, w, h, format, usage uint32) uintptr
	boDestroy     func(bo uintptr)
	boGetFD       func(bo uintptr) int32
	boGetStride   func(bo uintptr) uint32
	boGetOffset   func(bo uintptr, plane int32) uint32
}

var (
	gbmOnce sync.Once
	gbm     *gbmAPI
	gbmErr  error
)

// loadGBM opens libgbm and binds what the linear path needs.
func loadGBM() (*gbmAPI, error) {
	gbmOnce.Do(func() {
		lib, err := purego.Dlopen("libgbm.so.1", purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err != nil {
			gbmErr = fmt.Errorf("dlopen libgbm: %w", err)
			return
		}
		api := &gbmAPI{}
		for _, s := range []struct {
			target any
			name   string
		}{
			{&api.createDevice, "gbm_create_device"},
			{&api.destroyDevice, "gbm_device_destroy"},
			{&api.boCreate, "gbm_bo_create"},
			{&api.boDestroy, "gbm_bo_destroy"},
			{&api.boGetFD, "gbm_bo_get_fd"},
			{&api.boGetStride, "gbm_bo_get_stride"},
			{&api.boGetOffset, "gbm_bo_get_offset"},
		} {
			addr, err := purego.Dlsym(lib, s.name)
			if err != nil {
				gbmErr = fmt.Errorf("gbm symbol %s: %w", s.name, err)
				return
			}
			purego.RegisterFunc(s.target, addr)
		}
		gbm = api
	})
	return gbm, gbmErr
}

// linearTarget is the render target's storage: a gbm buffer, the fd it was
// imported from, and the EGLImage + GL texture wrapping it.
type linearTarget struct {
	device uintptr
	bo     uintptr
	fd     int
	image  uintptr
	tex    uint32
	w, h   int
}

// linearSupported reports whether a linear target can be requested. Set
// MINIME_TILED_FBO to force the tiled path back for comparison.
var linearSupported = func() bool {
	return os.Getenv("MINIME_TILED_FBO") == ""
}

// newLinearTarget allocates a linear gbm buffer, imports it as an EGLImage and
// binds it to a fresh GL texture. The context must be current.
func (g *hwGL) newLinearTarget(w, h int) (*linearTarget, error) {
	if !linearSupported() {
		return nil, errors.New("linear target disabled")
	}
	api, err := loadGBM()
	if err != nil {
		return nil, err
	}
	if g.eglAPI.createImage == nil || g.eglAPI.imageTargetTexture == nil {
		return nil, errors.New("EGL dmabuf import unavailable")
	}

	fd, err := unix.Open("/dev/dri/renderD128", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open render node: %w", err)
	}
	device := api.createDevice(int32(fd))
	if device == 0 {
		_ = unix.Close(fd)
		return nil, errors.New("gbm_create_device failed")
	}
	// gbm keeps the fd; it is abandoned with the device.
	bo := api.boCreate(device, uint32(w), uint32(h), drmFormatABGR8888, gbmUseLinear|gbmUseRendering)
	if bo == 0 {
		api.destroyDevice(device)
		return nil, errors.New("gbm_bo_create failed")
	}
	boFD := int(api.boGetFD(bo))
	if boFD < 0 {
		api.boDestroy(bo)
		api.destroyDevice(device)
		return nil, errors.New("gbm_bo_get_fd failed")
	}
	stride := int32(api.boGetStride(bo))
	offset := int32(api.boGetOffset(bo, 0))

	if stride <= 0 {
		api.boDestroy(bo)
		api.destroyDevice(device)
		return nil, errors.New("gbm buffer has no stride")
	}
	// Panfrost refuses a linear import unless the modifier is passed
	// explicitly, even though linear is its zero value.
	attribs := []int32{
		int32(eglWidth), int32(w),
		int32(eglHeight), int32(h),
		eglLinuxDRMFourCCEXT, int32(drmFormatABGR8888),
		eglDMABufPlane0FDEXT, int32(boFD),
		eglDMABufPlane0OffsetEXT, offset,
		eglDMABufPlane0PitchEXT, stride,
		eglDMABufPlane0ModifierLoEXT, int32(uint32(drmFormatModLinear)),
		eglDMABufPlane0ModifierHiEXT, int32(uint32(drmFormatModLinear >> 32)),
		int32(eglNone),
	}
	// EGL_LINUX_DMA_BUF_EXT requires EGL_NO_CONTEXT: the image has no client
	// API until it is bound to a texture, and passing one is EGL_BAD_PARAMETER.
	image := g.eglAPI.createImage(g.display, eglNoContext, uintptr(eglLinuxDMABufEXT), 0, unsafe.Pointer(&attribs[0]))
	if image == 0 {
		api.boDestroy(bo)
		api.destroyDevice(device)
		return nil, fmt.Errorf("eglCreateImageKHR: 0x%x", g.eglAPI.getError())
	}

	var tex uint32
	g.gl.genTextures(1, &tex)
	g.gl.bindTexture(glTexture2D, tex)
	g.eglAPI.imageTargetTexture(uintptr(glTexture2D), image)
	g.gl.texParameteri(glTexture2D, glTextureMinFilter, glLinear)
	g.gl.texParameteri(glTexture2D, glTextureMagFilter, glLinear)
	g.gl.texParameteri(glTexture2D, glTextureWrapS, glClampToEdge)
	g.gl.texParameteri(glTexture2D, glTextureWrapT, glClampToEdge)

	return &linearTarget{device: device, bo: bo, fd: boFD, image: image, tex: tex, w: w, h: h}, nil
}

// release frees the GL and gbm objects behind the target.
func (t *linearTarget) release(g *hwGL) {
	if t.tex != 0 {
		g.gl.deleteTextures(1, &t.tex)
	}
	if t.image != 0 && g.eglAPI.destroyImage != nil {
		g.eglAPI.destroyImage(g.display, t.image)
	}
	if t.bo != 0 {
		gbm.boDestroy(t.bo)
	}
	if t.device != 0 {
		gbm.destroyDevice(t.device)
	}
}
