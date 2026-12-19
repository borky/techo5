//go:build !dot && !panel

package screen

import (
	"errors"
	"image"
	"math"
	"time"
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

// SetFXProgram compiles a shader into slot on the running GPU helper.
func (d *Device) SetFXProgram(slot, kind uint32, src string) error {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return ErrNoGPU
	}
	return d.gpu.SetFXProgram(slot, kind, src)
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

// SetFXItems uploads a batch of instanced quads for the next PresentFX call.
func (d *Device) SetFXItems(progSlot, set uint32, items [][12]float32, params [][4]float32, reads uint32) error {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return ErrNoGPU
	}
	return d.gpu.SetFXItems(progSlot, set, items, params, reads)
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
	_ = d.settle()
	d.retryGPU()
	if d.gpu == nil {
		return false
	}
	if lit.lost() {
		d.leaveGPU(errors.New("screen: the lift found the GPU helper gone"))
		return false
	}
	began := time.Now()
	src := d.canvas
	err := lit.present(false, func(measure bool) (int, error) {
		d.gpuPath.ahead = false
		ahead := !lit.stepping && gpuPresentsAhead()
		if err := d.gpu.PresentFX(src, skipCanvas, ahead, progSlot, params, reads, everyMs, untilMs); err != nil {
			return -1, err
		}
		if ahead {
			d.gpuPath.ahead = true
		}
		if !measure {
			return -1, nil
		}
		if top >= 0 {
			return top, nil
		}
		return brightestRGB(src), nil
	})
	if err != nil {
		d.leaveGPU(err)
		return false
	}
	if !skipCanvas {
		d.gpuPath.canvasSeq++
	}
	d.frames.add(time.Since(began), true)
	return true
}
