//go:build linux

package gpu

import (
	"errors"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBudgetForMemTotalKB(t *testing.T) {
	cases := []struct {
		kb   uint64
		want uint64
	}{
		{0, fxBudget512MB},
		{512 * 1024, fxBudget512MB},
		{600 * 1024, fxBudget512MB},
		{980 * 1024, fxBudget1GB},
		{1200 * 1024, fxBudget1GB},
		{1918788, fxBudget2GB}, // 2 GB Show 8
		{4096 * 1024, fxBudget2GB},
	}
	for _, tc := range cases {
		if got := budgetForMemTotalKB(tc.kb); got != tc.want {
			t.Errorf("budgetForMemTotalKB(%d) = %d, want %d", tc.kb, got, tc.want)
		}
	}
}

// TestMemfdSurfacePoolPunchHoleAndBudget exercises PaintFXSurface, PaintFXSurfaceRows,
// FALLOC_FL_PUNCH_HOLE resident-byte drop, ErrSurfaceLost, and ErrSurfaceBudget against the real
// compiled techo5-gpu.c helper on Mesa llvmpipe.
func TestMemfdSurfacePoolPunchHoleAndBudget(t *testing.T) {
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("cc not installed")
	}
	pkgFlags, err := exec.Command("pkg-config", "--cflags", "--libs", "egl", "glesv2", "gbm", "libdrm").Output()
	if err != nil {
		t.Skip("GLES2/EGL/GBM/DRM dev libraries not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	srcPath := filepath.Join(repoRoot, "tools", "gpu", "techo5-gpu.c")
	binPath := filepath.Join(t.TempDir(), "techo5-gpu-surf")
	args := append([]string{"-O2", "-Wall", "-Wextra", "-Wno-unused-parameter", "-o", binPath, srcPath}, strings.Fields(string(pkgFlags))...)
	args = append(args, "-lm")
	if out, err := exec.Command("cc", args...).CombinedOutput(); err != nil {
		t.Fatalf("compile techo5-gpu.c: %v\n%s", err, out)
	}

	const pw, ph = 128, 96
	fbPath := filepath.Join(t.TempDir(), "fb0")
	if err := os.WriteFile(fbPath, make([]byte, pw*ph*4*3), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TECHO5_GPU_FB_TEST", "128x96:"+fbPath)
	t.Setenv("LIBGL_ALWAYS_SOFTWARE", "1")

	oldHelper := helperPath
	t.Cleanup(func() {
		Stop(errors.New("test cleanup"))
		SetHelperPath(oldHelper)
	})
	Stop(errors.New("reset before test"))
	SetHelperPath(binPath)

	disp, _, err := NewDisplay(pw, ph, false)
	if err != nil {
		t.Fatal(err)
	}
	defer disp.Close()
	if err := disp.Open(); err != nil {
		t.Skipf("host surfaceless GLES2 unavailable: %v", err)
	}

	// 1. PaintFXSurfaceRows on a fresh slot must fail with ErrSurfaceLost (never widen).
	_, err = disp.PaintFXSurfaceRows(0, 64, 64, image.Rect(0, 0, 64, 64), false, false, func(dst *image.RGBA) (int, int, bool) {
		return 0, 16, true
	})
	if !errors.Is(err, ErrSurfaceLost) {
		t.Fatalf("PaintFXSurfaceRows on fresh slot = %v, want ErrSurfaceLost", err)
	}

	// 2. Full direct-paint with punchAfter=true uploads cleanly and reclaims resident memfd bytes.
	surf, err := disp.PaintFXSurface(0, 64, 64, image.Rect(10, 20, 74, 84), false, true, func(dst *image.RGBA) (int, int, bool) {
		if dst.Rect != image.Rect(10, 20, 74, 84) {
			t.Errorf("dst.Rect = %v, want (10,20)-(74,84)", dst.Rect)
		}
		for i := 0; i+3 < len(dst.Pix); i += 4 {
			dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = 20, 40, 80, 255
		}
		return 0, 0, true
	})
	if err != nil {
		t.Fatalf("PaintFXSurface(punchAfter=true): %v", err)
	}
	if surf.Slot != 0 || surf.W != 64 || surf.H != 64 || surf.Gen == 0 {
		t.Fatalf("unexpected surface handle: %+v", surf)
	}
	if got := disp.FXTexResidentBytes(); got != 0 {
		t.Fatalf("FXTexResidentBytes after punchAfter=true = %d, want 0", got)
	}

	// 3. Partial rows-only update on that live punched slot succeeds and keeps resident bytes at 0.
	surf2, err := disp.PaintFXSurfaceRows(0, 64, 64, image.Rect(0, 0, 64, 64), false, true, func(dst *image.RGBA) (int, int, bool) {
		for y := 16; y < 32; y++ {
			off := y * dst.Stride
			for x := 0; x < 64; x++ {
				dst.Pix[off+x*4+0] = 200
				dst.Pix[off+x*4+3] = 255
			}
		}
		return 16, 32, true
	})
	if err != nil {
		t.Fatalf("PaintFXSurfaceRows on live punched slot: %v", err)
	}
	if surf2.Gen != surf.Gen {
		t.Fatalf("same-size rows update changed Gen: %d -> %d", surf.Gen, surf2.Gen)
	}
	if got := disp.FXTexResidentBytes(); got != 0 {
		t.Fatalf("FXTexResidentBytes after rows-only punch = %d, want 0", got)
	}

	// 4. Unpunched surface tracks exact resident bytes; exceeding budget returns ErrSurfaceBudget.
	_, err = disp.PaintFXSurface(1, 64, 64, image.Rect(0, 0, 64, 64), false, false, func(dst *image.RGBA) (int, int, bool) {
		clear(dst.Pix)
		return 0, 0, true
	})
	if err != nil {
		t.Fatalf("PaintFXSurface slot 1: %v", err)
	}
	if got, want := disp.FXTexResidentBytes(), uint64(64*64*4); got != want {
		t.Fatalf("FXTexResidentBytes = %d, want %d", got, want)
	}

	disp.fx.budgetOverride = uint64(64*64*4) + 1024 // room for slot 1 only, not slot 2 (16 KB)
	_, err = disp.PaintFXSurface(2, 64, 64, image.Rect(0, 0, 64, 64), false, false, func(dst *image.RGBA) (int, int, bool) {
		return 0, 0, true
	})
	if !errors.Is(err, ErrSurfaceBudget) {
		t.Fatalf("over-budget PaintFXSurface = %v, want ErrSurfaceBudget", err)
	}
	disp.fx.budgetOverride = 0

	// 5. ReleaseFXTexture drops resident bytes back to 0 and bumps generation so rows-only fails.
	disp.ReleaseFXTexture(1)
	if got := disp.FXTexResidentBytes(); got != 0 {
		t.Fatalf("FXTexResidentBytes after ReleaseFXTexture = %d, want 0", got)
	}
	_, err = disp.PaintFXSurfaceRows(1, 64, 64, image.Rect(0, 0, 64, 64), false, false, func(dst *image.RGBA) (int, int, bool) {
		return 0, 8, true
	})
	if !errors.Is(err, ErrSurfaceLost) {
		t.Fatalf("PaintFXSurfaceRows after ReleaseFXTexture = %v, want ErrSurfaceLost", err)
	}
}
