//go:build linux

package gpu

import (
	"errors"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestHelperV2PortabilityAndClampedES20 is the portable non-Mali CI gate: it compiles
// tools/gpu/techo5-gpu.c on the host and runs it through TECHO5_GPU_FB_TEST (Mesa llvmpipe / host
// GLES2) with artificially clamped ES 2.0 limits (2048 px max texture, 8 texture image units).
// It verifies OP_CAPS negotiation, compact texture-unit binding for t8/t9, max-texture rejection
// without helper loss, FX_TEX_ROWS_ONLY punch-hole guard, FXItemsOpaque Bayer-dithered lifting,
// OP_LIFT FX redraw, one-shot items-to-texture flattening, and safe self-timing continuity.
func TestHelperV2PortabilityAndClampedES20(t *testing.T) {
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
	if _, err := os.Stat(srcPath); err != nil {
		t.Skipf("techo5-gpu.c not found at %s", srcPath)
	}

	binPath := filepath.Join(t.TempDir(), "techo5-gpu-test")
	args := append([]string{"-O2", "-Wall", "-Wextra", "-Wno-unused-parameter", "-o", binPath, srcPath}, strings.Fields(string(pkgFlags))...)
	args = append(args, "-lm")
	if out, err := exec.Command("cc", args...).CombinedOutput(); err != nil {
		t.Fatalf("compile techo5-gpu.c: %v\n%s", err, out)
	}

	// Create a 3-page 160x120 stand-in framebuffer file for TECHO5_GPU_FB_TEST.
	const pw, ph = 160, 120
	fbPath := filepath.Join(t.TempDir(), "fb0")
	if err := os.WriteFile(fbPath, make([]byte, pw*ph*4*3), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TECHO5_GPU_FB_TEST", "160x120:"+fbPath)
	t.Setenv("TECHO5_GPU_MAX_TEX", "2048")
	t.Setenv("TECHO5_GPU_MAX_UNITS", "8")
	t.Setenv("LIBGL_ALWAYS_SOFTWARE", "1")

	oldHelper := helperPath
	t.Cleanup(func() {
		Stop(errors.New("test cleanup"))
		SetHelperPath(oldHelper)
	})
	Stop(errors.New("reset before test"))
	SetHelperPath(binPath)

	disp, canvas, err := NewDisplay(pw, ph, false)
	if err != nil {
		t.Fatal(err)
	}
	defer disp.Close()
	if err := disp.Open(); err != nil {
		t.Skipf("host surfaceless GLES2 unavailable: %v", err)
	}

	// 1. Verify OP_CAPS negotiated cleanly with clamped ES 2.0 limits and all v2 capability bits.
	caps := disp.Caps()
	if caps.ABIVersion != 1 {
		t.Fatalf("ABIVersion = %d, want 1", caps.ABIVersion)
	}
	if caps.MaxTexSize != 2048 {
		t.Fatalf("MaxTexSize = %d, want clamped 2048", caps.MaxTexSize)
	}
	if caps.MaxTexUnits != 8 {
		t.Fatalf("MaxTexUnits = %d, want clamped 8", caps.MaxTexUnits)
	}
	if caps.MaxPrograms != 32 {
		t.Fatalf("MaxPrograms = %d, want 32", caps.MaxPrograms)
	}
	if !caps.PresentsAhead() || !caps.SafeSelfTime() || !caps.FXLiftColor() || !caps.DitheredItems() ||
		!caps.RowsOnlyTex() || !caps.VideoSkipOverlay() || !caps.ItemsToTex() || !caps.PrecompileVar() {
		t.Fatalf("missing expected v2 capability flags: 0x%x", caps.Flags)
	}
	if !PresentsAhead() {
		t.Fatal("PresentsAhead() = false on fbdev helper, want true")
	}

	// 2. Uploading a texture exceeding MaxTexSize (2049) must be refused without killing the helper.
	genBefore := disp.FXGen()
	tooTall := image.NewRGBA(image.Rect(0, 0, 4, 2049))
	if err := disp.SetFXTexture(0, tooTall, false, 0, 0); err == nil {
		t.Fatal("expected error for 2049-tall texture under 2048 clamp")
	}
	if disp.FXGen() != genBefore {
		t.Fatal("oversized texture refusal dropped the helper")
	}

	// 3. Compact texture-unit binding: binding t8 and t9 simultaneously must succeed under 8 units!
	solid := func(w, h int, c color.RGBA) *image.RGBA {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for i := 0; i+3 < len(img.Pix); i += 4 {
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
		}
		return img
	}
	if err := disp.SetFXTexture(8, solid(16, 16, color.RGBA{40, 80, 120, 255}), false, 0, 0); err != nil {
		t.Fatalf("upload t8: %v", err)
	}
	if err := disp.SetFXTexture(9, solid(16, 16, color.RGBA{10, 20, 30, 255}), false, 0, 0); err != nil {
		t.Fatalf("upload t9: %v", err)
	}
	const blendT8T9 = `vec3 fx(vec2 c) {
		return clamp(texture2D(t8, c / csize).rgb + texture2D(t9, c / csize).rgb, 0.0, 1.0);
	}`
	// Use slot 20 (> 15!) to verify negotiated raised FX_PROGRAMS = 32 AND precompileVariants.
	if err := disp.SetFXProgramEx(20, FXPresent, blendT8T9, true); err != nil {
		t.Fatalf("compile slot 20: %v", err)
	}
	if err := disp.PresentFX(canvas, true, false, 20, nil, (1<<8)|(1<<9), 0, 0); err != nil {
		t.Fatalf("PresentFX with t8+t9 under 8-unit limit failed: %v", err)
	}

	// 4. FX_TEX_ROWS_ONLY must refuse a fresh slot (slot 7) and succeed on an existing same-size slot (slot 8).
	if err := disp.SetFXTextureRowsOnly(7, solid(16, 16, color.RGBA{1, 2, 3, 255}), false, 0, 8); !errors.Is(err, ErrSurfaceLost) {
		t.Fatalf("rows-only on fresh slot 7 = %v, want ErrSurfaceLost", err)
	}
	if err := disp.SetFXTextureRowsOnly(8, solid(16, 16, color.RGBA{50, 90, 130, 255}), false, 0, 8); err != nil {
		t.Fatalf("rows-only on live slot 8 failed: %v", err)
	}

	// 5. FXItemsOpaque (kind 3) compiles with Bayer lift dithering, and SetLift redraws active FX!
	const opaqueItem = `
	varying vec4 v_col;
	#ifdef VERTEX
	void item() {
		vec2 pos = mix(a0.xy, a0.zw, corner);
		v_col = a1;
		gl_Position = at(pos);
	}
	#else
	vec4 color() { return v_col; }
	#endif
	`
	if err := disp.SetFXProgramEx(21, FXItemsOpaque, opaqueItem, true); err != nil {
		t.Fatalf("compile FXItemsOpaque slot 21: %v", err)
	}
	items := [][12]float32{{10, 10, 80, 60, 0.25, 0.25, 0.25, 1, 0, 0, 0, 0}}
	if err := disp.SetFXItems(21, 0, items, nil, 0); err != nil {
		t.Fatalf("SetFXItems opaque: %v", err)
	}
	if err := disp.PresentFX(canvas, true, false, 20, nil, (1<<8)|(1<<9), 0, 0); err != nil {
		t.Fatalf("PresentFX with opaque item: %v", err)
	}
	if err := disp.SetLift(2.0, true); err != nil {
		t.Fatalf("SetLift redraw on active FX frame failed: %v", err)
	}
	_ = disp.SetLift(1.0, false)

	// 6. One-shot items-to-texture flatten into t3 (slot 3) without replaying on later frames.
	if err := disp.AllocFXTexture(3, pw, ph, false); err != nil {
		t.Fatalf("AllocFXTexture t3: %v", err)
	}
	if err := disp.SetFXItems(21, 0, items, nil, 0); err != nil {
		t.Fatalf("queue items for flatten: %v", err)
	}
	if err := disp.SetFXPassEx(^uint32(0), 3, nil, 0, image.Rectangle{}, true, true); err != nil {
		t.Fatalf("items-to-texture flatten into t3 failed: %v", err)
	}

	// 7. Mode B overlay items shader sampling canvas_tex + PresentMM21 SkipOverlay reuse.
	const overlayItems = `
	varying highp vec2 v_uv;
	#ifdef VERTEX
	void item() {
		vec2 pos = mix(a0.xy, a0.zw, corner);
		v_uv = pos / csize;
		gl_Position = at(pos);
	}
	#else
	vec4 color() { return texture2D(canvas, v_uv); }
	#endif
	`
	if err := disp.SetFXProgram(14, FXItems, overlayItems); err != nil {
		t.Fatalf("compile Mode B overlay shader slot 14: %v", err)
	}
	ovQuad := [][12]float32{{8, 8, 48, 32, 0, 0, 0, 0, 0, 0, 0, 0}}
	if err := disp.SetFXItems(14, 3, ovQuad, nil, 0); err != nil {
		t.Fatalf("SetFXItems overlay quad: %v", err)
	}
	if err := disp.PresentFX(canvas, false, false, 20, nil, (1<<8)|(1<<9), 0, 0); err != nil {
		t.Fatalf("PresentFX with Mode B overlay quad (upload canvas) failed: %v", err)
	}
	if err := disp.SetFXItems(14, 3, ovQuad, nil, 0); err != nil {
		t.Fatalf("SetFXItems overlay quad reuse: %v", err)
	}
	if err := disp.PresentFX(canvas, true, false, 20, nil, (1<<8)|(1<<9), 0, 0); err != nil {
		t.Fatalf("PresentFX with Mode B overlay quad (skipCanvas reuse) failed: %v", err)
	}

	nv12Buf := make([]byte, 64*64*3/2)
	mm := MM21{
		BufW:   64,
		BufH:   64,
		Crop:   image.Rect(0, 0, 64, 64),
		Dst:    image.Rect(0, 0, pw, ph),
		Linear: true,
	}
	overRect := image.Rect(0, 0, 40, 20)
	if err := disp.PresentMM21(nv12Buf, mm, overRect); err != nil {
		t.Fatalf("PresentMM21 linear NV12 with overlay failed: %v", err)
	}
	mm.SkipOverlay = true
	if err := disp.PresentMM21(nv12Buf, mm, overRect); err != nil {
		t.Fatalf("PresentMM21 linear NV12 with SkipOverlay=true failed: %v", err)
	}

	// 8. Refused PresentFX (invalid slot) must return StatusError and leave the helper alive!
	err = disp.PresentFX(canvas, true, false, 31, nil, 0, 0, 0)
	var st *StatusError
	if !errors.As(err, &st) {
		t.Fatalf("uncompiled slot 31 PresentFX err = %v, want *StatusError", err)
	}
	if disp.FXGen() != genBefore {
		t.Fatal("StatusError dropped the helper")
	}
	// Verify helper still serves a clean present afterward.
	if err := disp.Present(canvas); err != nil {
		t.Fatalf("Present after StatusError failed: %v", err)
	}
}
