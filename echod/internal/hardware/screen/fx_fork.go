//go:build !dot && !panel

package screen

import (
	"errors"
	"image"
	"log/slog"
	"math"
	"syscall"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only GPU FX surface on screen.Device, bridging to gpu.Display's OP_FX_* helpers while
// keeping screen.go and screen_gpu.go nearly free of fork edits.

// GPUFXGen returns a non-zero generation when the GPU helper is actively driving the panel without
// a CPU row filter, so callers can safely upload FX programs/textures and present via PresentFX.
func (d *Device) GPUFXGen() uint64 {
	if d == nil {
		return 0
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) || d.filter.f != nil {
		return 0
	}
	return d.gpu.FXGen()
}

// CanvasSeq returns a monotonic counter bumped every time the helper's canvas texture is uploaded
// (Present, PresentFrame, PresentMM21, or non-skip PresentFX). Callers may pass skipCanvas=true
// only while CanvasSeq matches the value recorded after their own canvas upload.
func (d *Device) CanvasSeq() uint64 {
	if d == nil {
		return 0
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	return d.gpuPath.canvasSeq
}

// LiftBusy reports whether Adaptive Backlight's ramp is still moving toward its target, so GPU FX
// callers can pace frames at liftTick (~33 ms) until the ramp settles.
func (d *Device) LiftBusy() bool {
	lit.mu.Lock()
	defer lit.mu.Unlock()
	if lit.disp == nil || lit.disabled || lit.asked <= 0 || lit.top <= 0 {
		return false
	}
	return math.Abs(lit.pos-lit.targetLocked(time.Now())) > 1e-6
}

// GPUCaps returns the active GPU helper's negotiated capability flags and hardware limits.
func (d *Device) GPUCaps() gpu.Caps {
	if d == nil {
		return gpu.Caps{}
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil {
		return gpu.Caps{}
	}
	return d.gpu.Caps()
}

// SetFXProgram compiles a shader into slot on the running GPU helper.
func (d *Device) SetFXProgram(slot, kind uint32, src string) error {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return ErrNoGPU
	}
	return d.gpu.SetFXProgram(slot, kind, src)
}

// SetFXProgramEx compiles a shader into slot with optional v2 idle LIFT/TONE variant precompilation.
func (d *Device) SetFXProgramEx(slot, kind uint32, src string, precompileVariants bool) error {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return ErrNoGPU
	}
	return d.gpu.SetFXProgramEx(slot, kind, src, precompileVariants)
}

// SetFXTexture uploads img (or rows y0..y1) into GPU texture slot on the running helper.
func (d *Device) SetFXTexture(slot uint32, img *image.RGBA, linear bool, y0, y1 int) error {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return ErrNoGPU
	}
	return d.gpu.SetFXTexture(slot, img, linear, y0, y1)
}

// SetFXTextureRowsOnly uploads only rows y0..y1 into an existing same-size texture slot, returning
// gpu.ErrSurfaceLost if the slot was recreated or resized.
func (d *Device) SetFXTextureRowsOnly(slot uint32, img *image.RGBA, linear bool, y0, y1 int) error {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return ErrNoGPU
	}
	return d.gpu.SetFXTextureRowsOnly(slot, img, linear, y0, y1)
}

// PaintFXSurface paints directly into slot's shared memfd (zero Go heap RGBA, zero upload copy)
// and uploads it to the GPU, optionally punching the memfd pages immediately after upload.
func (d *Device) PaintFXSurface(
	slot uint32,
	w, h int,
	rect image.Rectangle,
	linear, punchAfter bool,
	paint func(dst *image.RGBA) (dirtyY0, dirtyY1 int, ok bool),
) (gpu.FXSurface, error) {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return gpu.FXSurface{}, ErrNoGPU
	}
	return d.gpu.PaintFXSurface(slot, w, h, rect, linear, punchAfter, paint)
}

// PaintFXSurfaceRows paints and uploads only dirty rows inside a live same-size GPU texture slot,
// returning gpu.ErrSurfaceLost if the slot was evicted, resized, or recreated on a new helper.
func (d *Device) PaintFXSurfaceRows(
	slot uint32,
	w, h int,
	rect image.Rectangle,
	linear, punchAfter bool,
	paint func(dst *image.RGBA) (dirtyY0, dirtyY1 int, ok bool),
) (gpu.FXSurface, error) {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return gpu.FXSurface{}, ErrNoGPU
	}
	return d.gpu.PaintFXSurfaceRows(slot, w, h, rect, linear, punchAfter, paint)
}

// FXTexResidentBytes returns the total resident bytes across all unpunched GPU FX memfds.
func (d *Device) FXTexResidentBytes() uint64 {
	if d == nil {
		return 0
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil {
		return 0
	}
	return d.gpu.FXTexResidentBytes()
}

// FXTexBudgetBytes returns the device's /proc/meminfo-derived GPU FX surface RAM budget.
func (d *Device) FXTexBudgetBytes() uint64 {
	return gpu.FXTexBudgetBytes()
}

// AllocFXTexture creates or resizes a GPU render-target texture slot to w×h.
func (d *Device) AllocFXTexture(slot uint32, w, h int, linear bool) error {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return ErrNoGPU
	}
	return d.gpu.AllocFXTexture(slot, w, h, linear)
}

// ReleaseFXTexture shrinks a GPU texture slot to 1×1 to reclaim memfd and GL memory.
func (d *Device) ReleaseFXTexture(slot uint32) {
	if d == nil {
		return
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return
	}
	d.gpu.ReleaseFXTexture(slot)
}

// SetFXPass runs a compiled FXPass shader into target texture toSlot on the running helper.
func (d *Device) SetFXPass(progSlot, toSlot uint32, params [][4]float32, reads uint32, rect image.Rectangle) error {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return ErrNoGPU
	}
	return d.gpu.SetFXPass(progSlot, toSlot, params, reads, rect)
}

// SetFXPassEx runs an offscreen pass into toSlot with optional v2 one-shot and items-to-texture
// flattening flags.
func (d *Device) SetFXPassEx(progSlot, toSlot uint32, params [][4]float32, reads uint32, rect image.Rectangle, oneShot, withItems bool) error {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return ErrNoGPU
	}
	return d.gpu.SetFXPassEx(progSlot, toSlot, params, reads, rect, oneShot, withItems)
}

// SetFXItems uploads a batch of instanced quads for the next PresentFX call.
func (d *Device) SetFXItems(progSlot, set uint32, items [][12]float32, params [][4]float32, reads uint32) error {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return ErrNoGPU
	}
	return d.gpu.SetFXItems(progSlot, set, items, params, reads)
}

const fxSlotMaxFails = 3

// fxSlotBlockedLocked reports whether progSlot has been blacklisted for gen after repeated
// consecutive helper refusals. Caller must hold d.yieldMu.
func (d *Device) fxSlotBlockedLocked(gen uint64, progSlot uint32) bool {
	if gen == 0 || progSlot >= gpu.FXMaxPrograms {
		return false
	}
	if d.gpuPath.fxFailGen != gen {
		d.gpuPath.fxFailGen = gen
		d.gpuPath.fxFails = [gpu.FXMaxPrograms]uint8{}
		return false
	}
	return d.gpuPath.fxFails[progSlot] >= fxSlotMaxFails
}

// handleFXPresentError decides whether a PresentFX error means the GPU helper/panel failed (calling
// leaveGPU) or a single FX shader slot was refused (keeping the helper alive and blacklisting the
// slot after fxSlotMaxFails consecutive refusals). Caller must hold d.yieldMu.
func (d *Device) handleFXPresentError(err error, gen uint64, progSlot uint32, prevAhead, prevAheadFX bool) {
	var st *gpu.StatusError
	if errors.As(err, &st) && !(prevAhead && !prevAheadFX) && st.Errno != syscall.ENODEV {
		if gen != 0 && progSlot < gpu.FXMaxPrograms {
			if d.gpuPath.fxFailGen != gen {
				d.gpuPath.fxFailGen = gen
				d.gpuPath.fxFails = [gpu.FXMaxPrograms]uint8{}
			}
			if d.gpuPath.fxFails[progSlot] < fxSlotMaxFails {
				d.gpuPath.fxFails[progSlot]++
			}
			slog.Warn("screen: GPU FX present refused; keeping helper alive",
				"slot", progSlot, "fails", d.gpuPath.fxFails[progSlot], "disabled", d.gpuPath.fxFails[progSlot] >= fxSlotMaxFails, "err", err)
			return
		}
		slog.Warn("screen: GPU FX present refused; keeping helper alive", "slot", progSlot, "err", err)
		return
	}
	d.leaveGPU(err)
}

// PresentFX presents through a compiled FX shader on the GPU. Returns false if the GPU path is
// unavailable or failed (caller should fall back to normal CPU draw + Present). top is the
// brightest RGB byte (0..255) for Adaptive Backlight, or -1 if unknown (treated as 255).
func (d *Device) PresentFX(skipCanvas bool, progSlot uint32, params [][4]float32, reads, everyMs, untilMs uint32, top int) bool {
	if d == nil {
		return false
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if (d.yielded && !d.videoSuspended) || d.filter.f != nil {
		return false
	}
	d.retryGPU()
	if d.gpu == nil {
		return false
	}
	if lit.lost() {
		d.leaveGPU(errors.New("screen: the lift found the GPU helper gone"))
		return false
	}
	gen := d.gpu.FXGen()
	if d.fxSlotBlockedLocked(gen, progSlot) {
		return false
	}
	began := time.Now()
	src := d.canvas
	prevAhead, prevAheadFX := d.gpuPath.ahead, d.gpuPath.aheadWasFX
	err := lit.present(false, func(measure bool) (int, error) {
		d.gpuPath.ahead = false
		d.gpuPath.aheadWasFX = false
		ahead := !lit.stepping && gpuPresentsAhead()
		if err := d.gpu.PresentFX(src, skipCanvas, ahead, progSlot, params, reads, everyMs, untilMs); err != nil {
			return -1, err
		}
		if ahead {
			d.gpuPath.ahead = true
			d.gpuPath.aheadWasFX = true
		}
		if !measure {
			return -1, nil
		}
		if top >= 0 {
			return top, nil
		}
		return 255, nil
	})
	if err != nil {
		d.handleFXPresentError(err, gen, progSlot, prevAhead, prevAheadFX)
		return false
	}
	if gen != 0 && progSlot < gpu.FXMaxPrograms && d.gpuPath.fxFailGen == gen {
		d.gpuPath.fxFails[progSlot] = 0
	}
	if !skipCanvas {
		d.gpuPath.canvasSeq++
	}
	d.frames.add(time.Since(began), true)
	return true
}

// SetGPURetryFirstForTest overrides the post-crash GPU retry backoff duration for tests and
// returns a restore function.
func SetGPURetryFirstForTest(d time.Duration) func() {
	if !testing.Testing() {
		return func() {}
	}
	old := gpuRetryFirst
	gpuRetryFirst = d
	return func() { gpuRetryFirst = old }
}

// NewTestGPUDevice creates an in-memory screen.Device backed by the configured GPU helper (e.g.
// Mesa llvmpipe via TECHO5_GPU_FB_TEST) for end-to-end integration tests in feature/display.
func NewTestGPUDevice(w, h int) (*Device, error) {
	if !testing.Testing() {
		return nil, errors.New("screen: NewTestGPUDevice is for tests only")
	}
	pw, ph := w, h
	if rotated {
		pw, ph = h, w
	}
	d := &Device{
		panelW:    pw,
		panelH:    ph,
		line:      pw * 4,
		pages:     1,
		shift:     [4]uint{16, 8, 0, 24},
		pageBytes: pw * ph * 4,
		mem:       make([]byte, pw*ph*4),
		canvas:    image.NewRGBA(image.Rect(0, 0, w, h)),
	}
	d.useGPU()
	if d.gpu == nil {
		return nil, errors.New("screen: GPU helper did not open")
	}
	return d, nil
}
