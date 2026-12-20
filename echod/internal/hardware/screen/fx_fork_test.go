//go:build linux && !dot && !panel

package screen

import (
	"syscall"
	"testing"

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
