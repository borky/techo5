//go:build linux && !dot && !panel

package screen

import (
	"image"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu/gputest"
)

// TestPresentFXDeferredCanvasErrorLeavesGPU verifies Opus M1: when a prior canvas PresentAhead
// fails asynchronously on an fbdev board and its deferred StatusError is returned on the next
// PresentFX call, PresentFX must call leaveGPU instead of swallowing the error forever.
func TestPresentFXDeferredCanvasErrorLeavesGPU(t *testing.T) {
	d, _ := gpuDevice(t, gputest.Config{Panel: "4x8"})
	if d.gpu == nil {
		t.Fatal("expected active GPU path")
	}
	gen := d.GPUFXGen()
	if gen == 0 {
		t.Fatal("expected non-zero GPUFXGen")
	}

	d.yieldMu.Lock()
	d.gpuPath.ahead = true
	d.gpuPath.aheadWasFX = false
	d.handleFXPresentError(&gpu.StatusError{Errno: syscall.EIO}, gen, 0, true, false)
	stillGPU := d.gpu != nil
	retrySet := !d.gpuPath.retryAt.IsZero()
	d.yieldMu.Unlock()

	if stillGPU {
		t.Fatal("deferred canvas Present error on PresentFX did not call leaveGPU")
	}
	if !retrySet {
		t.Fatal("leaveGPU did not schedule retryAt")
	}
}

// TestPresentFXPerSlotBlacklistKeepsHelperAlive verifies that repeated StatusError shader
// refusals keep the helper alive and blacklist only the offending slot for the current generation,
// while ENODEV still abandons the GPU path.
func TestPresentFXPerSlotBlacklistKeepsHelperAlive(t *testing.T) {
	d, _ := gpuDevice(t, gputest.Config{Panel: "4x8"})
	if d.gpu == nil {
		t.Fatal("expected active GPU path")
	}
	gen := d.GPUFXGen()
	if gen == 0 {
		t.Fatal("expected non-zero GPUFXGen")
	}

	d.yieldMu.Lock()
	for i := 1; i <= fxSlotMaxFails; i++ {
		d.handleFXPresentError(&gpu.StatusError{Errno: syscall.EINVAL}, gen, 5, false, false)
		if d.gpu == nil {
			d.yieldMu.Unlock()
			t.Fatalf("attempt %d: shader EINVAL unexpectedly dropped the helper", i)
		}
		blocked := d.fxSlotBlockedLocked(gen, 5)
		wantBlocked := i >= fxSlotMaxFails
		if blocked != wantBlocked {
			d.yieldMu.Unlock()
			t.Fatalf("attempt %d: fxSlotBlockedLocked(slot 5) = %v, want %v", i, blocked, wantBlocked)
		}
	}
	if d.fxSlotBlockedLocked(gen, 6) {
		d.yieldMu.Unlock()
		t.Fatal("unrelated slot 6 was blacklisted alongside slot 5")
	}
	if d.fxSlotBlockedLocked(gen+1, 5) {
		d.yieldMu.Unlock()
		t.Fatal("new helper generation did not clear slot 5 blacklist")
	}
	// Restore gen failure counter and verify PresentFX short-circuits cleanly without dropping GPU.
	d.gpuPath.fxFailGen = gen
	d.gpuPath.fxFails[5] = fxSlotMaxFails
	d.yieldMu.Unlock()

	if d.PresentFX(true, 5, nil, 0, 0, 0, 128) {
		t.Fatal("blacklisted slot 5 unexpectedly succeeded")
	}
	if !d.UsingGPU() {
		t.Fatal("blacklisted slot 5 short-circuit dropped the helper")
	}

	// ENODEV must still abandon the GPU path.
	d.yieldMu.Lock()
	d.handleFXPresentError(&gpu.StatusError{Errno: syscall.ENODEV}, gen, 6, false, false)
	stillGPU := d.gpu != nil
	d.yieldMu.Unlock()
	if stillGPU {
		t.Fatal("ENODEV StatusError did not call leaveGPU")
	}
}

// TestPresentFXStructuredErrorClassification verifies P0 #3: structured v3 StatusError classes
// blacklist ONLY the reported offending slot for ErrClassShader, keep the helper alive without
// blacklisting for ErrClassProto, and route Scanout/Device/GL/legacy-EIO straight to leaveGPU.
func TestPresentFXStructuredErrorClassification(t *testing.T) {
	d, _ := gpuDevice(t, gputest.Config{Panel: "4x8"})
	if d.gpu == nil {
		t.Fatal("expected active GPU path")
	}
	gen := d.GPUFXGen()

	// 1. ErrClassShader with ErrSlot=15 while base progSlot=0 must charge ONLY slot 15.
	d.yieldMu.Lock()
	for range fxSlotMaxFails {
		d.handleFXPresentError(&gpu.StatusError{
			Errno:    syscall.EINVAL,
			ErrClass: gpu.ErrClassShader,
			ErrSlot:  15,
		}, gen, 0, false, false)
	}
	if d.gpu == nil {
		d.yieldMu.Unlock()
		t.Fatal("ErrClassShader unexpectedly dropped helper")
	}
	if !d.fxSlotBlockedLocked(gen, 15) {
		d.yieldMu.Unlock()
		t.Fatal("ErrClassShader did not blacklist reported ErrSlot=15")
	}
	if d.fxSlotBlockedLocked(gen, 0) {
		d.yieldMu.Unlock()
		t.Fatal("ErrClassShader misblamed base progSlot=0 instead of ErrSlot=15")
	}

	// 2. ErrClassProto keeps helper alive and does NOT blacklist any slot.
	for range fxSlotMaxFails + 1 {
		d.handleFXPresentError(&gpu.StatusError{
			Errno:    syscall.EINVAL,
			ErrClass: gpu.ErrClassProto,
			ErrSlot:  4,
		}, gen, 4, false, false)
	}
	if d.gpu == nil {
		d.yieldMu.Unlock()
		t.Fatal("ErrClassProto unexpectedly dropped helper")
	}
	if d.fxSlotBlockedLocked(gen, 4) {
		d.yieldMu.Unlock()
		t.Fatal("ErrClassProto must not blacklist shader slot 4")
	}
	d.yieldMu.Unlock()

	// 3. Scanout, Device, GL, deferred non-FX canvas shader (N1), and legacy EIO must ALL call leaveGPU.
	for _, tc := range []struct {
		name string
		err  *gpu.StatusError
	}{
		{"scanout", &gpu.StatusError{Errno: syscall.EIO, ErrClass: gpu.ErrClassScanout, ErrSlot: 0}},
		{"device", &gpu.StatusError{Errno: syscall.ENODEV, ErrClass: gpu.ErrClassDevice, ErrSlot: 0}},
		{"gl", &gpu.StatusError{Errno: syscall.EIO, ErrClass: gpu.ErrClassGL, ErrSlot: 0}},
		{"deferred_canvas_shader", &gpu.StatusError{Errno: syscall.EINVAL, ErrClass: gpu.ErrClassShader, ErrOp: 3, ErrSlot: 0}},
		{"legacy_eio", &gpu.StatusError{Errno: syscall.EIO}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d2, _ := gpuDevice(t, gputest.Config{Panel: "4x8"})
			g2 := d2.GPUFXGen()
			d2.yieldMu.Lock()
			d2.handleFXPresentError(tc.err, g2, 0, false, false)
			alive := d2.gpu != nil
			fails0 := d2.gpuPath.fxFails[0]
			d2.yieldMu.Unlock()
			if alive {
				t.Fatalf("%s did not call leaveGPU", tc.name)
			}
			if fails0 != 0 {
				t.Fatalf("%s unexpectedly charged FX slot 0 (fails=%d)", tc.name, fails0)
			}
		})
	}
}

// TestDeferredShaderErrorOnCanvasAndBlacklistedItems verifies MF1/S5:
//   - A deferred FX ErrClassShader (ErrOp=OpFXFrame) blacklists ONLY the reported slot and keeps
//     the helper alive; SetFXItems rejects the blacklisted slot before queuing.
//   - A direct non-FX shader error (ErrOp=16 / OP_PRESENT_MM21) is NEVER mistaken for an FX error
//     and never blacklists FX slot 0.
func TestDeferredShaderErrorOnCanvasAndBlacklistedItems(t *testing.T) {
	d, _ := gpuDevice(t, gputest.Config{Panel: "4x8"})
	if d.gpu == nil {
		t.Fatal("expected active GPU path")
	}
	gen := d.GPUFXGen()

	// Deliver fxSlotMaxFails deferred FX ErrClassShader errors via handleDeferredFXError.
	for range fxSlotMaxFails {
		d.yieldMu.Lock()
		handled := d.handleDeferredFXError(&gpu.StatusError{
			Errno:    syscall.EINVAL,
			ErrClass: gpu.ErrClassShader,
			ErrOp:    gpu.OpFXFrame,
			ErrSlot:  15,
		})
		alive := d.gpu != nil
		d.yieldMu.Unlock()
		if !handled {
			t.Fatal("handleDeferredFXError did not handle deferred FX ErrClassShader")
		}
		if !alive {
			t.Fatal("handleDeferredFXError dropped helper on deferred FX ErrClassShader")
		}
	}

	// Slot 15 is now blacklisted -> SetFXItems(15, ...) must fail locally without dropping helper.
	err := d.SetFXItems(15, 0, [][12]float32{{0, 0, 10, 10}}, nil, 0)
	if err == nil {
		t.Fatal("SetFXItems unexpectedly allowed blacklisted progSlot 15")
	}
	if !d.UsingGPU() || d.GPUFXGen() != gen {
		t.Fatal("blacklisted SetFXItems dropped helper")
	}

	// MF1: A direct non-FX shader error (e.g. OP_PRESENT_MM21=16, slot=0) must NOT be handled
	// as a deferred FX error and must NEVER blacklist FX slot 0!
	d.yieldMu.Lock()
	handledNonFX := d.handleDeferredFXError(&gpu.StatusError{
		Errno:    syscall.EINVAL,
		ErrClass: gpu.ErrClassShader,
		ErrOp:    16, // opPresentMM21
		ErrSlot:  0,
	})
	fails0 := d.gpuPath.fxFails[0]
	d.yieldMu.Unlock()
	if handledNonFX {
		t.Fatal("MF1 regression: handleDeferredFXError swallowed non-FX shader error")
	}
	if fails0 != 0 {
		t.Fatalf("MF1 regression: non-FX shader error charged FX slot 0 (fails=%d)", fails0)
	}

	// A scanout/device error must NOT be swallowed by handleDeferredFXError.
	d.yieldMu.Lock()
	handled := d.handleDeferredFXError(&gpu.StatusError{
		Errno:    syscall.EIO,
		ErrClass: gpu.ErrClassScanout,
		ErrOp:    gpu.OpFXFrame,
	})
	d.yieldMu.Unlock()
	if handled {
		t.Fatal("handleDeferredFXError unexpectedly swallowed ErrClassScanout")
	}
}

// TestDeferredFXErrorEndToEndVideoCanvasAndSync verifies MF1 & SF5 end-to-end through screen.Device
// and real Unix-socket RPCs:
//  1. An async FX failure (LateFXSlot=15) delivered on the next PresentMM21 charges slot 15 once,
//     retries PresentMM21 once, and succeeds without terminating video or dropping GPU.
//  2. The same deferred FX failure delivered on ordinary canvas Present retries once on GPU
//     instead of falling through to CPU scanout while GPU still owns the panel.
//  3. Delivered on Settle(), it keeps the helper alive while returning a non-nil error because
//     the preceding FX frame genuinely failed to reach scanout.
//  4. SF5: DRM AsyncDRM (gpuFXAsync=true, gpuPresentsAhead=false) sends Ahead=true on steady FX
//     presents and keeps Ahead=false while lit.stepping is true.
func TestDeferredFXErrorEndToEndVideoCanvasAndSync(t *testing.T) {
	oldAhead, oldFXAsync := gpuPresentsAhead, gpuFXAsync
	gpuPresentsAhead = func() bool { return false }
	gpuFXAsync = func() bool { return true } // simulates DRM CapAsyncDRM without fbdev CapPresentsAhead
	t.Cleanup(func() {
		gpuPresentsAhead = oldAhead
		gpuFXAsync = oldFXAsync
	})

	d, log := gpuDevice(t, gputest.Config{Panel: "4x8", LateFXSlot: 15})
	if !d.UsingGPU() {
		t.Fatal("expected active GPU path")
	}

	// 1. Steady async FX -> next PresentMM21 hits deferred FX error, retries once, succeeds!
	if !d.PresentFX(true, 15, nil, 0, 0, 0, 128) {
		t.Fatal("first async PresentFX failed")
	}
	mm := gpu.MM21{
		BufW: 32, BufH: 32,
		Crop: image.Rect(0, 0, 32, 32),
		Dst:  image.Rect(0, 0, 8, 4),
	}
	frame := make([]byte, 32*32*3/2)
	if err := d.PresentMM21(frame, mm, image.Rectangle{}); err != nil {
		t.Fatalf("MF1 regression: PresentMM21 failed on unrelated deferred FX error: %v", err)
	}
	if !d.UsingGPU() {
		t.Fatal("PresentMM21 dropped GPU after recoverable deferred FX error")
	}
	lines := strings.Join(log.Lines(), "\n")
	if !strings.Contains(lines, "fx_present slot=15 ahead") {
		t.Fatalf("SF5 regression: PresentFX with gpuFXAsync=true did not send ahead:\n%s", lines)
	}
	if !strings.Contains(lines, "late") || !strings.Contains(lines, "mm21 buf=32x32") {
		t.Fatalf("MF1 regression: expected deferred 'late' followed by retried 'mm21':\n%s", lines)
	}

	// 2. Async FX -> next canvas Present() hits deferred FX error, retries once on GPU!
	if !d.PresentFX(true, 15, nil, 0, 0, 0, 128) {
		t.Fatal("second async PresentFX failed")
	}
	d.Present()
	if !d.UsingGPU() {
		t.Fatal("canvas Present dropped GPU after recoverable deferred FX error")
	}
	lines2 := strings.Join(log.Lines(), "\n")
	if !strings.Contains(lines2, "present first=") {
		t.Fatalf("MF1 regression: canvas Present fell through instead of retrying on GPU:\n%s", lines2)
	}

	// 3. Async FX -> Settle() returns non-nil error (failed scanout) while keeping GPU alive,
	//    and now slot 15 has 3 strikes -> blacklisted!
	if !d.PresentFX(true, 15, nil, 0, 0, 0, 128) {
		t.Fatal("third async PresentFX failed")
	}
	if err := d.Settle(); err == nil {
		t.Fatal("MF1 regression: Settle returned nil when preceding ahead FX frame failed")
	}
	if !d.UsingGPU() {
		t.Fatal("Settle dropped GPU on recoverable deferred FX shader error")
	}
	if d.PresentFX(true, 15, nil, 0, 0, 0, 128) {
		t.Fatal("slot 15 should be blacklisted after 3 deferred shader errors")
	}

	// 4. SF5 backlight guard: during a real Adaptive Backlight ramp step (lit.stepping=true),
	//    PresentFX must stay synchronous (no ahead flag) even when gpuFXAsync=true.
	bl := filepath.Join(t.TempDir(), "brightness")
	lit.mu.Lock()
	oldHeld, oldLowSince, oldLowTop := lit.held, lit.lowSince, lit.lowTop
	oldPath, oldTop, oldAsked, oldWritten := lit.path, lit.top, lit.asked, lit.written
	oldGain, oldPos, oldStepped, oldManual := lit.gain, lit.pos, lit.stepped, lit.manual
	lit.held, lit.lowSince, lit.lowTop = 255, time.Time{}, 0
	lit.gain, lit.pos, lit.stepped, lit.manual = 1, 1, time.Time{}, true
	lit.mu.Unlock()
	t.Cleanup(func() {
		d.SetLift(false)
		lit.mu.Lock()
		lit.held, lit.lowSince, lit.lowTop = oldHeld, oldLowSince, oldLowTop
		lit.path, lit.top, lit.asked, lit.written = oldPath, oldTop, oldAsked, oldWritten
		lit.gain, lit.pos, lit.stepped, lit.manual = oldGain, oldPos, oldStepped, oldManual
		lit.mu.Unlock()
	})
	if err := lit.setBacklight(bl, 1023, 200); err != nil {
		t.Fatal(err)
	}
	d.SetLift(true)
	lit.mu.Lock()
	lit.held = 128
	lit.pos = 199.0001 / 200.0
	lit.stepped = time.Now().Add(-50 * time.Millisecond)
	lit.mu.Unlock()
	if !d.PresentFX(true, 4, nil, 0, 0, 0, 128) {
		t.Fatal("synchronous stepping PresentFX failed")
	}
	lines3 := log.Lines()
	last := lines3[len(lines3)-1]
	if strings.Contains(last, "ahead") || !strings.Contains(last, "fx_present slot=4") {
		t.Fatalf("SF5 regression: PresentFX during backlight step sent ahead: %q", last)
	}
}
