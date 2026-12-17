// A linear render target for hardware-rendering cores.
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
// the core's FBO in place of a driver-chosen texture.
//
// Rendering into linear memory loses the GPU's tiling, which costs fill rate.
// That is the right trade here: profiling shows the GPU spends ~3ms per frame on
// this core while the readback spends ~77ms, so trading a little rasterisation
// throughput for a flat copy is a large net win.
package main

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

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
