//go:build linux

package gpu

import (
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestHelperV2PortabilityAndClampedES20 is the portable driver-agnostic CI gate: it compiles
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
	if caps.ABIVersion != 2 {
		t.Fatalf("ABIVersion = %d, want 2", caps.ABIVersion)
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

	// 8. Refused PresentFX (invalid slot) must return structured StatusError and leave the helper alive!
	err = disp.PresentFX(canvas, true, false, 31, nil, 0, 0, 0)
	var st *StatusError
	if !errors.As(err, &st) {
		t.Fatalf("uncompiled slot 31 PresentFX err = %v, want *StatusError", err)
	}
	if st.ErrClass != ErrClassShader || st.ErrSlot != 31 {
		t.Fatalf("structured error = (class=%d slot=%d), want (shader=%d slot=31)", st.ErrClass, st.ErrSlot, ErrClassShader)
	}
	if disp.FXGen() != genBefore {
		t.Fatal("StatusError dropped the helper")
	}
	// Verify helper still serves a clean present afterward.
	if err := disp.Present(canvas); err != nil {
		t.Fatalf("Present after StatusError failed: %v", err)
	}

	// 9. V3 capabilities: OP_FX_FRAME, OP_FX_ALLOC, OP_FX_ABORT, OP_VIDEO_SLOT, OP_METRICS.
	if !caps.FXFrame() || !caps.CanvasBands() || !caps.FXAlloc() || !caps.HasVideoSlots() || !caps.HasMetrics() {
		t.Fatalf("missing v3 capability bits: 0x%x", caps.Flags)
	}
	if caps.VideoSlots < 16 {
		t.Fatalf("VideoSlots = %d, want >= 16", caps.VideoSlots)
	}

	// Duplicate SetIdx on OP_FX_ITEMS must fail with structured ErrClassProto (EINVAL);
	// AbortFX drains queued items cleanly so subsequent frames aren't polluted.
	if err := disp.SetFXItems(21, 0, items, nil, 0); err != nil {
		t.Fatalf("first SetFXItems(set=0): %v", err)
	}
	err = disp.SetFXItems(21, 0, items, nil, 0)
	var dupSt *StatusError
	if !errors.As(err, &dupSt) || dupSt.ErrClass != ErrClassProto || dupSt.Errno != syscall.EINVAL {
		t.Fatalf("duplicate SetFXItems(set=0) err = %v, want ErrClassProto/EINVAL", err)
	}
	if err := disp.AbortFX(); err != nil {
		t.Fatalf("AbortFX: %v", err)
	}

	// Atomic OP_FX_FRAME with base + Set 0 + Set 3 + dirty-band canvas upload.
	res, err := disp.PresentFXFrame(canvas, FXFrameSpec{
		SkipCanvas: false,
		DirtyY0:    8,
		DirtyY1:    40,
		BaseSlot:   20,
		BaseReads:  (1 << 8) | (1 << 9),
		Sets: []FXFrameItemSet{
			{ProgSlot: 21, SetIdx: 0, Items: items},
			{ProgSlot: 14, SetIdx: 3, Items: ovQuad},
		},
	})
	if err != nil {
		t.Fatalf("PresentFXFrame atomic: %v", err)
	}
	if res.Serial == 0 || res.FlipSeq == 0 {
		t.Fatalf("PresentFXFrame returned zero telemetry: %+v", res)
	}

	// S10: OP_FX_FRAME with ReuseVBO=true and Items=nil must reuse the stored VBO count and succeed;
	// reusing an unpopulated set (SetIdx=2) must return ErrClassProto/ESTALE.
	if _, err := disp.PresentFXFrame(canvas, FXFrameSpec{
		SkipCanvas: true,
		BaseSlot:   20,
		BaseReads:  (1 << 8) | (1 << 9),
		Sets: []FXFrameItemSet{
			{ProgSlot: 21, SetIdx: 0, ReuseVBO: true},
		},
	}); err != nil {
		t.Fatalf("PresentFXFrame ReuseVBO on populated set 0 failed: %v", err)
	}
	_, err = disp.PresentFXFrame(canvas, FXFrameSpec{
		SkipCanvas: true,
		BaseSlot:   20,
		BaseReads:  (1 << 8) | (1 << 9),
		Sets: []FXFrameItemSet{
			{ProgSlot: 21, SetIdx: 2, ReuseVBO: true},
		},
	})
	var vboSt *StatusError
	if !errors.As(err, &vboSt) || vboSt.ErrClass != ErrClassProto || vboSt.Errno != syscall.ESTALE {
		t.Fatalf("PresentFXFrame ReuseVBO on unpopulated set 2 = %v, want ErrClassProto/ESTALE", err)
	}

	// M5: Multi-texture FX present without canvas (t8+t9 on units 0 & 1) followed immediately by
	// PresentFrame (BGRA) MUST restore GL_TEXTURE0 and render the green BGRA frame, not stale FX textures!
	if err := disp.PresentFX(canvas, true, false, 20, nil, (1<<8)|(1<<9), 0, 0); err != nil {
		t.Fatalf("multi-tex FX present before BGRA: %v", err)
	}
	bgraGreen := make([]byte, pw*ph*4)
	for i := 0; i < len(bgraGreen); i += 4 {
		bgraGreen[i+0] = 0   // B
		bgraGreen[i+1] = 220 // G
		bgraGreen[i+2] = 0   // R
		bgraGreen[i+3] = 255 // A
	}
	if err := disp.PresentFrame(bgraGreen, pw, ph, FrameBGRA, image.Rectangle{}); err != nil {
		t.Fatalf("PresentFrame after multi-tex FX: %v", err)
	}
	fbBytes, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatalf("read fb0 after PresentFrame: %v", err)
	}
	pageBytes := pw * ph * 4
	midOff := (ph/2*pw + pw/2) * 4
	foundGreen := false
	for page := 0; page < 3; page++ {
		off := page*pageBytes + midOff
		if off+3 < len(fbBytes) && fbBytes[off+1] > 180 && fbBytes[off+2] < 40 && fbBytes[off+0] < 40 {
			foundGreen = true
			break
		}
	}
	if !foundGreen {
		t.Fatal("M5 regression: PresentFrame after multi-tex FX did not render green BGRA pixels into fb0")
	}

	// Persistent video slot: register memfd, present via OP_PRESENT_VIDEO_SLOT, reject stale gen
	// (including M2 16-bit gen differing only in upper byte: 0x1234 vs 0x1334!).
	vbuf, err := newBuffer("test-vid-slot", 64*64*3/2)
	if err != nil {
		t.Fatalf("newBuffer video slot: %v", err)
	}
	defer vbuf.close()
	if err := disp.RegisterVideoSlot(0, vbuf.fd, len(vbuf.mem), 0x1234, false); err != nil {
		t.Fatalf("RegisterVideoSlot: %v", err)
	}
	if err := disp.PresentVideoSlot(0, 0x1234, mm, overRect, false); err != nil {
		t.Fatalf("PresentVideoSlot: %v", err)
	}
	err = disp.PresentVideoSlot(0, 0x1334, mm, overRect, false)
	var staleSt *StatusError
	if !errors.As(err, &staleSt) || staleSt.ErrClass != ErrClassProto || staleSt.Errno != syscall.ESTALE {
		t.Fatalf("stale 16-bit video slot gen err = %v, want ErrClassProto/ESTALE", err)
	}
	if err := disp.UnregisterVideoSlot(0); err != nil {
		t.Fatalf("UnregisterVideoSlot: %v", err)
	}
	// NIT2: GLBytes must continue accounting for the helper's allocated NV12 video textures even
	// after UnregisterVideoSlot releases the client slot registration.
	wantVideoGL := uint64(64 * 64 * 3 / 2)
	if ms := disp.MemStats(); ms.GLBytes < uint64(pw*ph*4)+wantVideoGL {
		t.Fatalf("NIT2 regression: MemStats().GLBytes = %d after UnregisterVideoSlot, missing video GL textures (%d)",
			ms.GLBytes, wantVideoGL)
	}

	// OP_METRICS must return populated flip, upload, and latency percentile counters.
	met, err := disp.Metrics()
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	if met.FlipCount == 0 || met.FlipSeq == 0 || met.UploadBytes == 0 {
		t.Fatalf("Metrics counters unexpectedly zero: %+v", met)
	}
	if met.PresentUsP50 > met.PresentUsP95 || met.PresentUsP95 > met.PresentUsP99 {
		t.Fatalf("Metrics percentiles out of order: p50=%d p95=%d p99=%d", met.PresentUsP50, met.PresentUsP95, met.PresentUsP99)
	}

	// MF3: Failed canvas upload MUST return structured ErrClassGL instead of silently succeeding
	// and allowing Mode B to cache stale canvas pixels as fresh.
	t.Run("mf3_failed_canvas_upload", func(t *testing.T) {
		Stop(errors.New("restart with fail-canvas"))
		SetHelperPath(binPath) // clears failed backoff so fresh helper starts immediately
		t.Setenv("TECHO5_GPU_TEST_FAIL_CANVAS", "1")
		d2, _, err := NewDisplay(pw, ph, false)
		if err != nil {
			t.Fatal(err)
		}
		defer d2.Close()
		if err := d2.Open(); err != nil {
			t.Fatalf("Open under FAIL_CANVAS: %v", err)
		}
		if err := d2.SetFXProgram(0, FXPresent, `vec3 fx(vec2 c) { return vec3(0.2); }`); err != nil {
			t.Fatalf("SetFXProgram: %v", err)
		}
		_, err = d2.PresentFXFrame(canvas, FXFrameSpec{
			SkipCanvas: false,
			DirtyY0:    8,
			DirtyY1:    40,
			BaseSlot:   0,
		})
		var canvasErr *StatusError
		if !errors.As(err, &canvasErr) || canvasErr.ErrClass != ErrClassGL {
			t.Fatalf("MF3 regression: failed canvas upload on PresentFXFrame returned %v, want ErrClassGL", err)
		}
		// SkipCanvas=true must still work (no canvas upload attempted).
		if _, err := d2.PresentFXFrame(canvas, FXFrameSpec{
			SkipCanvas: true,
			BaseSlot:   0,
		}); err != nil {
			t.Fatalf("PresentFXFrame(SkipCanvas=true) under FAIL_CANVAS unexpectedly failed: %v", err)
		}
		// Ordinary Present must also return ErrClassGL when canvas_take fails.
		err = d2.Present(canvas)
		if !errors.As(err, &canvasErr) || canvasErr.ErrClass != ErrClassGL {
			t.Fatalf("MF3 regression: failed canvas upload on Present returned %v, want ErrClassGL", err)
		}
	})
}

// TestHelperPortabilityUniformCapAndNoHighP verifies constrained GLES 2.0 portability profiles against the real
// compiled techo5-gpu.c helper:
//  1. TECHO5_GPU_MAX_FRAG_UNIFORMS=16: small p[N] shaders pass while oversized p[14] shaders fail
//     cleanly with ErrClassShader without killing the helper.
//  2. TECHO5_GPU_NO_HIGHP=1: helper still opens cleanly via mediump fallback, basic Present works,
//     CAP_HIGHP_FRAG and CAP_CAMERA_GL are 0, and FX shader compilation returns ErrClassShader.
func TestHelperPortabilityUniformCapAndNoHighP(t *testing.T) {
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
	binPath := filepath.Join(t.TempDir(), "techo5-gpu-port")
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

	oldHelper := helperPath
	t.Cleanup(func() {
		Stop(errors.New("test cleanup"))
		SetHelperPath(oldHelper)
	})

	t.Run("max_frag_uniforms_16", func(t *testing.T) {
		t.Setenv("TECHO5_GPU_FB_TEST", "128x96:"+fbPath)
		t.Setenv("TECHO5_GPU_MAX_FRAG_UNIFORMS", "16")
		t.Setenv("LIBGL_ALWAYS_SOFTWARE", "1")
		Stop(errors.New("reset"))
		SetHelperPath(binPath)

		disp, canvas, err := NewDisplay(pw, ph, false)
		if err != nil {
			t.Fatal(err)
		}
		defer disp.Close()
		if err := disp.Open(); err != nil {
			t.Skipf("host surfaceless GLES2 unavailable: %v", err)
		}
		if got := disp.Caps().MaxFragUniforms; got != 16 {
			t.Fatalf("MaxFragUniforms = %d, want 16", got)
		}
		if err := disp.SetFXProgram(0, FXPresent, `vec3 fx(vec2 c) { return p[0].rgb + p[2].rgb; }`); err != nil {
			t.Fatalf("small p[3] shader refused under 16-uniform cap: %v", err)
		}
		if err := disp.PresentFX(canvas, true, false, 0, [][4]float32{{0.1, 0.2, 0.3, 1}, {}, {0.1, 0, 0, 0}}, 0, 0, 0); err != nil {
			t.Fatalf("PresentFX small shader: %v", err)
		}
		genBefore := disp.FXGen()
		err = disp.SetFXProgram(6, FXPresent, `vec3 fx(vec2 c) { return p[0].rgb + p[14].rgb; }`)
		var st *StatusError
		if !errors.As(err, &st) || st.ErrClass != ErrClassShader || st.ErrSlot != 6 {
			t.Fatalf("oversized p[15] shader err = %v, want ErrClassShader slot 6", err)
		}
		if disp.FXGen() != genBefore {
			t.Fatal("uniform-budget shader refusal dropped helper")
		}
	})

	t.Run("no_highp_frag_fallback", func(t *testing.T) {
		t.Setenv("TECHO5_GPU_FB_TEST", "128x96:"+fbPath)
		t.Setenv("TECHO5_GPU_NO_HIGHP", "1")
		t.Setenv("LIBGL_ALWAYS_SOFTWARE", "1")
		Stop(errors.New("reset"))
		SetHelperPath(binPath)

		disp, canvas, err := NewDisplay(pw, ph, false)
		if err != nil {
			t.Fatal(err)
		}
		defer disp.Close()
		if err := disp.Open(); err != nil {
			t.Skipf("host surfaceless GLES2 unavailable: %v", err)
		}
		caps := disp.Caps()
		if caps.HasHighPFrag() {
			t.Fatalf("HasHighPFrag() = true under TECHO5_GPU_NO_HIGHP=1 (flags=0x%x)", caps.Flags)
		}
		if caps.CameraGL() {
			t.Fatalf("CameraGL() = true under TECHO5_GPU_NO_HIGHP=1")
		}
		// Basic CPU canvas Present MUST still work via mediump NO_HIGHP shaders.
		if err := disp.Present(canvas); err != nil {
			t.Fatalf("Present under NO_HIGHP failed: %v", err)
		}
		// FX program compilation must be rejected cleanly with ErrClassShader while helper stays alive.
		genBefore := disp.FXGen()
		err = disp.SetFXProgram(0, FXPresent, `vec3 fx(vec2 c) { return page(c); }`)
		var st *StatusError
		if !errors.As(err, &st) || st.ErrClass != ErrClassShader {
			t.Fatalf("SetFXProgram under NO_HIGHP err = %v, want ErrClassShader", err)
		}
		if disp.FXGen() != genBefore {
			t.Fatal("NO_HIGHP FX refusal dropped helper")
		}
	})
}

func TestParseCapsStrictPrefixAndSafetyFloor(t *testing.T) {
	// Truncated payloads must fail parsing cleanly.
	if _, ok := parseCapsBytes(make([]byte, 20)); ok {
		t.Fatal("20-byte truncated caps unexpectedly parsed")
	}
	truncV2 := make([]byte, 48)
	binary.LittleEndian.PutUint32(truncV2[0:4], 2)
	if _, ok := parseCapsBytes(truncV2); ok {
		t.Fatal("48-byte truncated ABI v2 caps unexpectedly parsed")
	}

	// Valid ABI v1 (48 B) parses cleanly, strips v2-only flags (S11), and keeps v2 defaults (NV12StrideAlign=64).
	v1 := make([]byte, 48)
	binary.LittleEndian.PutUint32(v1[0:4], 1)                                                   // ABIVersion
	binary.LittleEndian.PutUint32(v1[4:8], CapHighPFrag|CapPresentsAhead|CapFXFrame|CapFXAbort) // Flags (v2 bits must be masked off)
	binary.LittleEndian.PutUint32(v1[8:12], 500)                                                // ReplyWaitMs
	binary.LittleEndian.PutUint32(v1[12:16], 4096)                                              // MaxTexSize
	binary.LittleEndian.PutUint32(v1[16:20], 8)                                                 // MaxTexUnits
	binary.LittleEndian.PutUint32(v1[20:24], 64)                                                // MaxFragUniforms
	binary.LittleEndian.PutUint32(v1[24:28], 32)                                                // MaxPrograms
	binary.LittleEndian.PutUint32(v1[28:32], 10)                                                // MaxTextures
	binary.LittleEndian.PutUint32(v1[32:36], 4)                                                 // MaxItemSets
	binary.LittleEndian.PutUint32(v1[36:40], 60)                                                // RefreshHz
	binary.LittleEndian.PutUint32(v1[40:44], 45)                                                // PartialUploadPct
	binary.LittleEndian.PutUint32(v1[44:48], 256)                                               // PreferredTileH
	c1, ok := parseCapsBytes(v1)
	if !ok || c1.ABIVersion != 1 || c1.MaxTexSize != 4096 || c1.NV12StrideAlign != 64 || c1.FXFrame() || c1.FXAbort() {
		t.Fatalf("v1 parse = (%+v, %v)", c1, ok)
	}

	// Valid ABI v2 (72 B) parses explicit NV12StrideAlign=0 (no extra alignment) and SafetyWaitFloorMs.
	v2 := make([]byte, 72)
	copy(v2[:48], v1)
	binary.LittleEndian.PutUint32(v2[0:4], 2)
	binary.LittleEndian.PutUint32(v2[48:52], 0)         // NV12StrideAlign (0 = no extra stride alignment quirk)
	binary.LittleEndian.PutUint32(v2[52:56], 2)         // ScanoutKind (DRM)
	binary.LittleEndian.PutUint32(v2[56:60], 16)        // VideoSlots
	binary.LittleEndian.PutUint32(v2[60:64], 0)         // CapsFlags2
	binary.LittleEndian.PutUint32(v2[64:68], 2000)      // SafetyWaitFloorMs
	binary.LittleEndian.PutUint32(v2[68:72], (2<<16)|0) // GLMajorMinor
	c2, ok := parseCapsBytes(v2)
	if !ok || c2.ABIVersion != 2 || c2.NV12StrideAlign != 0 || c2.ScanoutKind != 2 ||
		c2.VideoSlots != 16 || c2.SafetyWaitFloorMs < 2000 || c2.ReplyWaitMs < c2.SafetyWaitFloorMs || !c2.FXFrame() || !c2.FXAbort() {
		t.Fatalf("v2 parse = (%+v, %v)", c2, ok)
	}

	// S11: Invalid non-power-of-two NV12StrideAlign must be rejected cleanly (reset to 64).
	binary.LittleEndian.PutUint32(v2[48:52], 13)
	cBadAlign, ok := parseCapsBytes(v2)
	if !ok || cBadAlign.NV12StrideAlign != 64 {
		t.Fatalf("invalid NV12StrideAlign=13 parsed as %d, want safe default 64", cBadAlign.NV12StrideAlign)
	}
}
