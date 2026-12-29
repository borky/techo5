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

// setFilter updates the active panel row/affine filter safely under yieldMu. When pf is non-nil
// and the active GPU helper advertises CapPostFilter, the CPU row filter stays cleared so all GPU
// UI shaders remain enabled and syncPostFilterLocked latches pf lazily before the next present.
func (d *Device) setFilter(name string, pf *gpu.PostFilter, fallback func(row []byte, y int)) {
	if d == nil {
		return
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	d.gpuPath.postName = name
	if pf != nil {
		cp := *pf
		d.gpuPath.postFilter = &cp
	} else {
		d.gpuPath.postFilter = nil
	}
	d.gpuPath.postFallback = fallback
	if d.gpuPath.postFilter != nil && d.gpu != nil && d.gpu.Caps().PostFilter() {
		d.filter.set("", nil)
		return
	}
	d.filter.set(name, fallback)
}

// syncPostFilterLocked flushes any changed GPU affine post-filter state to the helper right before
// a presentation (yieldMu held), costing zero IPC calls when the effective filter is unchanged.
func (d *Device) syncPostFilterLocked() bool {
	if d.gpu == nil || !d.gpu.Caps().PostFilter() {
		return true
	}
	wantName := ""
	var wantPF *gpu.PostFilter
	if d.filter.f == nil && d.gpuPath.postFilter != nil {
		wantName = d.gpuPath.postName
		wantPF = d.gpuPath.postFilter
	}
	gen := d.gpu.FXGen()
	if d.gpuPath.postSentGen == gen && d.gpuPath.postSentName == wantName {
		return true
	}
	err := d.gpu.SetPostFilter(wantPF)
	if err != nil && d.handleDeferredFXError(err) {
		err = d.gpu.SetPostFilter(wantPF)
	}
	if err != nil {
		d.leaveGPU(err)
		return false
	}
	d.gpuPath.postSentGen = d.gpu.FXGen()
	d.gpuPath.postSentName = wantName
	return true
}

// GPULostCh returns a channel that closes as soon as the running GPU helper exits, or nil if
// the device is not currently backed by a live GPU helper.
func (d *Device) GPULostCh() <-chan struct{} {
	if d == nil {
		return nil
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return nil
	}
	return d.gpu.LostCh()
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

// FXTexRevs returns a snapshot of the monotonic per-slot content revisions from hardware/gpu.
func (d *Device) FXTexRevs() [gpu.FXMaxTextures]uint64 {
	if d == nil {
		return [gpu.FXMaxTextures]uint64{}
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil {
		return [gpu.FXMaxTextures]uint64{}
	}
	return d.gpu.FXTexRevs()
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

// PaintFXSurfaceRows updates only a sub-band of rows inside an already-live same-size GPU texture
// slot without widening to a full upload. Returns gpu.ErrSurfaceLost if the slot was evicted,
// resized, or recreated on a new helper.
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

// PaintFXSurfaceRowsGen updates only dirty rows inside a live GPU texture slot whose generation
// matches expectedGen, returning gpu.ErrSurfaceLost if the slot was replaced or resized.
func (d *Device) PaintFXSurfaceRowsGen(
	slot uint32,
	expectedGen uint64,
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
	return d.gpu.PaintFXSurfaceRowsGen(slot, expectedGen, w, h, rect, linear, punchAfter, paint)
}

// PaintFXSurfacePartialInit allocates a fresh GPU texture slot via OP_FX_ALLOC (zero upload) and
// uploads only the painted row band [dirtyY0, dirtyY1) via FX_TEX_ROWS_ONLY.
func (d *Device) PaintFXSurfacePartialInit(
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
	return d.gpu.PaintFXSurfacePartialInit(slot, w, h, rect, linear, punchAfter, paint)
}

// GPUMetrics queries helper-side flip, upload, and latency telemetry via OP_METRICS.
func (d *Device) GPUMetrics() (gpu.Metrics, error) {
	if d == nil {
		return gpu.Metrics{}, ErrNoGPU
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return gpu.Metrics{}, ErrNoGPU
	}
	return d.gpu.Metrics()
}

// GPUMemStats returns unified GL + staging + retained-CPU memory accounting.
func (d *Device) GPUMemStats() gpu.MemStats {
	if d == nil {
		return gpu.MemStats{}
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil {
		return gpu.MemStats{}
	}
	return d.gpu.MemStats()
}

// RegisterGPUEvictor installs an eviction callback invoked before GPU memory admission denies an
// allocation (e.g. dropping optional frozen t3 / Kawase t7-t8 surfaces). The callback receives a
// lock-safe release(slot) function that releases GPU textures directly without re-locking yieldMu.
func (d *Device) RegisterGPUEvictor(fn func(needBytes uint64, release func(uint32)) uint64) {
	if d == nil {
		return
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu != nil {
		disp := d.gpu
		if fn == nil {
			disp.RegisterEvictor(nil)
			return
		}
		disp.RegisterEvictor(func(need uint64) uint64 {
			return fn(need, disp.ReleaseFXTexture)
		})
	}
}

// ReportGPURetainedBytes updates retained CPU source image cache bytes for unified accounting.
func (d *Device) ReportGPURetainedBytes(bytes uint64) {
	if d == nil {
		return
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu != nil {
		d.gpu.ReportCPURetainedBytes(bytes)
	}
}

// AbortFX cancels any queued FX passes and item sets cleanly without presenting.
func (d *Device) AbortFX() {
	if d == nil {
		return
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return
	}
	_ = d.gpu.AbortFX()
}

// RegisterVideoSlot maps a persistent shared video memfd/DMA-BUF slot into techo5-gpu once per
// generation for zero-copy PresentMM21Slot playback.
func (d *Device) RegisterVideoSlot(slotIdx uint32, fd, size int, gen uint32, dmabuf bool) error {
	if d == nil {
		return ErrNoGPU
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return ErrNoGPU
	}
	return d.gpu.RegisterVideoSlot(slotIdx, fd, size, gen, dmabuf)
}

// UnregisterVideoSlot closes a previously registered video slot on techo5-gpu.
func (d *Device) UnregisterVideoSlot(slotIdx uint32) {
	if d == nil {
		return
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return
	}
	_ = d.gpu.UnregisterVideoSlot(slotIdx)
}

// PresentMM21Slot presents a video frame already residing in persistent slot slotIdx (generation
// gen) without copying frame bytes into d.mm.
func (d *Device) PresentMM21Slot(slotIdx, gen uint32, f gpu.MM21, over image.Rectangle, dmabuf bool) error {
	if d == nil {
		return ErrNoGPU
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if (d.yielded && !d.videoSuspended) || d.filter.f != nil {
		return ErrNoGPU
	}
	d.retryGPU()
	if d.gpu == nil {
		return ErrNoGPU
	}
	if lit.lost() {
		d.leaveGPU(errors.New("screen: the lift found the GPU helper gone"))
		return ErrNoGPU
	}
	if !d.syncPostFilterLocked() {
		return ErrNoGPU
	}
	err := lit.present(false, func(bool) (int, error) {
		d.gpuPath.ahead = false
		d.gpuPath.aheadWasFX = false
		err := d.gpu.PresentVideoSlot(slotIdx, gen, f, over, dmabuf)
		if err != nil && d.handleDeferredFXError(err) {
			err = d.gpu.PresentVideoSlot(slotIdx, gen, f, over, dmabuf)
		}
		return -1, err
	})
	if err != nil {
		var st *gpu.StatusError
		if errors.As(err, &st) && st.ErrClass == gpu.ErrClassProto && (st.Errno == syscall.ESTALE || st.Errno == syscall.ENOSYS) {
			return err // stale slot or unsupported dmabuf: caller re-registers or falls back cleanly
		}
		d.leaveGPU(err)
		return err
	}
	if !over.Empty() && !f.SkipOverlay {
		d.gpuPath.canvasSeq++
	}
	return nil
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

// SetFXItems uploads a batch of instanced quads for the next PresentFX call. Refuses immediately
// if progSlot was blacklisted for the current helper generation.
func (d *Device) SetFXItems(progSlot, set uint32, items [][12]float32, params [][4]float32, reads uint32) error {
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if d.gpu == nil || (d.yielded && !d.videoSuspended) {
		return ErrNoGPU
	}
	if d.fxSlotBlockedLocked(d.gpu.FXGen(), progSlot) {
		return errors.New("screen: FX item shader slot blacklisted")
	}
	return d.gpu.SetFXItems(progSlot, set, items, params, reads)
}

// handleDeferredFXError intercepts a structured deferred FX shader/protocol error delivered on a
// subsequent non-FX screen operation (Present, Sync, PresentFrame, PresentMM21, PresentMM21Slot).
// Requires st.IsFXOp() so a direct non-FX shader error never blacklists FX slot 0.
// Caller must hold d.yieldMu.
func (d *Device) handleDeferredFXError(err error) bool {
	if d.gpu == nil {
		return false
	}
	var st *gpu.StatusError
	if !errors.As(err, &st) || st.ErrClass == gpu.ErrClassNone || !st.IsFXOp() {
		return false
	}
	switch st.ErrClass {
	case gpu.ErrClassShader:
		d.chargeFXSlotLocked(d.gpu.FXGen(), uint32(st.ErrSlot), err)
		return true
	case gpu.ErrClassProto:
		slog.Warn("screen: deferred GPU FX protocol error; keeping helper alive",
			"op", st.ErrOp, "slot", st.ErrSlot, "serial", st.ErrSerial, "err", err)
		return true
	default:
		return false
	}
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

func (d *Device) chargeFXSlotLocked(gen uint64, slot uint32, err error) {
	if gen != 0 && slot < gpu.FXMaxPrograms {
		if d.gpuPath.fxFailGen != gen {
			d.gpuPath.fxFailGen = gen
			d.gpuPath.fxFails = [gpu.FXMaxPrograms]uint8{}
		}
		if d.gpuPath.fxFails[slot] < fxSlotMaxFails {
			d.gpuPath.fxFails[slot]++
		}
		slog.Warn("screen: GPU FX shader refused; keeping helper alive",
			"slot", slot, "fails", d.gpuPath.fxFails[slot], "disabled", d.gpuPath.fxFails[slot] >= fxSlotMaxFails, "err", err)
		return
	}
	slog.Warn("screen: GPU FX shader refused; keeping helper alive", "slot", slot, "err", err)
}

// handleFXPresentError classifies a PresentFX / PresentFXFrame error:
//   - Structured ErrClassShader blacklists ONLY the reported offending slot (never misblaming
//     frame N for frame N-1's deferred failure or an item shader for the base shader).
//   - Structured ErrClassProto logs and falls back without killing the helper or blacklisting.
//   - Structured ErrClassDevice / ErrClassScanout / ErrClassGL always route through leaveGPU.
//   - Legacy pre-v2 helpers without structured errors only blacklist confirmed shader/validation
//     refusals (EINVAL / ENOENT) and route EIO / ENODEV / ETIMEDOUT to leaveGPU.
//
// Caller must hold d.yieldMu.
func (d *Device) handleFXPresentError(err error, gen uint64, progSlot uint32, prevAhead, prevAheadFX bool) {
	var st *gpu.StatusError
	if errors.As(err, &st) {
		if st.ErrClass != gpu.ErrClassNone {
			// A deferred non-FX error (e.g. delayed canvas redraw OP_PRESENT failing shader compile)
			// must abandon the GPU path instead of charging FX slot 0 and leaving the panel frozen.
			if st.ErrOp != 0 && !st.IsFXOp() {
				d.leaveGPU(err)
				return
			}
			switch st.ErrClass {
			case gpu.ErrClassShader:
				slot := uint32(st.ErrSlot)
				if slot >= gpu.FXMaxPrograms {
					slot = progSlot
				}
				d.chargeFXSlotLocked(gen, slot, err)
				return
			case gpu.ErrClassProto:
				slog.Warn("screen: GPU FX protocol error; keeping helper alive",
					"slot", st.ErrSlot, "serial", st.ErrSerial, "err", err)
				return
			default:
				d.leaveGPU(err)
				return
			}
		}
		if !(prevAhead && !prevAheadFX) && (st.Errno == syscall.EINVAL || st.Errno == syscall.ENOENT) {
			d.chargeFXSlotLocked(gen, progSlot, err)
			return
		}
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
	if !d.syncPostFilterLocked() {
		return false
	}
	gen := d.gpu.FXGen()
	if d.fxSlotBlockedLocked(gen, progSlot) {
		return false
	}
	began := time.Now()
	src := d.canvas
	prevAhead, prevAheadFX := d.gpuPath.ahead, d.gpuPath.aheadWasFX
	usedAhead := false
	err := lit.present(false, func(measure bool) (int, error) {
		d.gpuPath.ahead = false
		d.gpuPath.aheadWasFX = false
		ahead := !lit.stepping && (gpuPresentsAhead() || gpuFXAsync())
		usedAhead = ahead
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
	// Only clear failure counters on confirmed synchronous completion so alternating early acks
	// and deferred failures cannot reset the blacklist counter.
	if !usedAhead && gen != 0 && progSlot < gpu.FXMaxPrograms && d.gpuPath.fxFailGen == gen {
		d.gpuPath.fxFails[progSlot] = 0
	}
	if !skipCanvas {
		d.gpuPath.canvasSeq++
	}
	d.frames.add(time.Since(began), true)
	return true
}

// PresentFXFrame atomically presents a base program plus all item sets and optional dirty-band
// canvas upload via OP_FX_FRAME in one RPC (abi >= 2). Falls back cleanly if unavailable or
// any referenced shader slot is blacklisted.
func (d *Device) PresentFXFrame(spec gpu.FXFrameSpec, top int) (gpu.FXFrameResult, bool) {
	if d == nil {
		return gpu.FXFrameResult{}, false
	}
	d.yieldMu.Lock()
	defer d.yieldMu.Unlock()
	if (d.yielded && !d.videoSuspended) || d.filter.f != nil {
		return gpu.FXFrameResult{}, false
	}
	d.retryGPU()
	if d.gpu == nil || !d.gpu.Caps().FXFrame() {
		return gpu.FXFrameResult{}, false
	}
	if lit.lost() {
		d.leaveGPU(errors.New("screen: the lift found the GPU helper gone"))
		return gpu.FXFrameResult{}, false
	}
	if !d.syncPostFilterLocked() {
		return gpu.FXFrameResult{}, false
	}
	gen := d.gpu.FXGen()
	if d.fxSlotBlockedLocked(gen, spec.BaseSlot) {
		return gpu.FXFrameResult{}, false
	}
	for _, s := range spec.Sets {
		if d.fxSlotBlockedLocked(gen, s.ProgSlot) {
			return gpu.FXFrameResult{}, false
		}
	}
	began := time.Now()
	src := d.canvas
	prevAhead, prevAheadFX := d.gpuPath.ahead, d.gpuPath.aheadWasFX
	usedAhead := false
	var res gpu.FXFrameResult
	err := lit.present(false, func(measure bool) (int, error) {
		d.gpuPath.ahead = false
		d.gpuPath.aheadWasFX = false
		ahead := !lit.stepping && (gpuPresentsAhead() || gpuFXAsync())
		usedAhead = ahead
		s := spec
		s.Ahead = ahead
		r, err := d.gpu.PresentFXFrame(src, s)
		if err != nil {
			return -1, err
		}
		res = r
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
		d.handleFXPresentError(err, gen, spec.BaseSlot, prevAhead, prevAheadFX)
		return res, false
	}
	if !usedAhead && gen != 0 && d.gpuPath.fxFailGen == gen {
		if spec.BaseSlot < gpu.FXMaxPrograms {
			d.gpuPath.fxFails[spec.BaseSlot] = 0
		}
		for _, s := range spec.Sets {
			if s.ProgSlot < gpu.FXMaxPrograms {
				d.gpuPath.fxFails[s.ProgSlot] = 0
			}
		}
	}
	if !spec.SkipCanvas {
		d.gpuPath.canvasSeq++
	}
	d.frames.add(time.Since(began), true)
	return res, true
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
