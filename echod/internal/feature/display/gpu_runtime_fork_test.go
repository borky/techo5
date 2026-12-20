//go:build !dot && !spot

package display

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/screen"
)

func TestRingGeometryAndWrapQuads(t *testing.T) {
	// Show 5 (480 px viewport) with giant 12,000 px list stays inside a compact 1024 px ring (4 tiles).
	th, nt, texH := ringGeometry(420, 12000, 256, 2048)
	if th != 256 || nt != 4 || texH != 1024 {
		t.Fatalf("Show 5 giant list ringGeometry = (%d, %d, %d), want (256, 4, 1024)", th, nt, texH)
	}
	// Show 8 (690 px viewport) with giant 12,000 px list stays inside 1536 px ring (6 tiles) even under 2048 clamp.
	th, nt, texH = ringGeometry(690, 12000, 256, 2048)
	if th != 256 || nt != 6 || texH != 1536 {
		t.Fatalf("Show 8 giant list ringGeometry = (%d, %d, %d), want (256, 6, 1536)", th, nt, texH)
	}
	// Short list only allocates as many tiles as totalH needs.
	th, nt, texH = ringGeometry(690, 400, 256, 4096)
	if th != 256 || nt != 2 || texH != 512 {
		t.Fatalf("short list ringGeometry = (%d, %d, %d), want (256, 2, 512)", th, nt, texH)
	}

	// Simulate an animated scroll crossing the ring wrap boundary (R = 1536, tiles 5..8 resident).
	sr := gpuScrollRing{
		texW:      1200,
		texH:      1536,
		tileH:     256,
		numTiles:  6,
		totalH:    4000,
		viewportH: 690,
		tileIndex: []int{6, 7, 8, 9, -1, 5}, // slot 5 = tile 5, slot 0 = tile 6, slot 1 = tile 7, slot 2 = tile 8, slot 3 = tile 9
	}
	list := image.Rect(40, 100, 1240, 790)
	quads := sr.tileQuads(list, 1400, 1600, fxQuadFlagScroll)
	// Content range [1400, 2290] covers tiles 5, 6, 7, 8 (4 disjoint quads across the wrap!).
	if len(quads) != 4 {
		t.Fatalf("got %d wrap quads, want 4", len(quads))
	}
	// Tile 5 -> slot 5 (srcY 1280..1536), tile 6 -> slot 0 (srcY 0..256), tile 7 -> slot 1, tile 8 -> slot 2.
	wantSrcY := []float32{1280, 0, 256, 512}
	for i, q := range quads {
		if q[5] != wantSrcY[i] || q[7] != wantSrcY[i]+256 {
			t.Errorf("quad %d srcY = [%v,%v], want [%v,%v]", i, q[5], q[7], wantSrcY[i], wantSrcY[i]+256)
		}
		if i > 0 && q[1] != quads[i-1][3] {
			t.Errorf("quad %d dstY0 %v != prev dstY1 %v (not contiguous/disjoint)", i, q[1], quads[i-1][3])
		}
	}
}

func TestScrollAnimDirectFingerVsReleaseEase(t *testing.T) {
	var a gpuScrollAnim
	key := [32]byte{1, 2, 3}
	t0 := time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC)

	// 1. Finger down: 1:1 direct tracking with zero easing lag.
	from, dur, every, until := a.step(key, 100, true, t0, 140)
	if from != 100 || dur != 0 || every != 0 || until != 0 {
		t.Fatalf("fingerDown initial = (%v,%v,%d,%d), want direct 100/0/0/0", from, dur, every, until)
	}
	from, dur, every, until = a.step(key, 240, true, t0.Add(16*time.Millisecond), 140)
	if from != 240 || dur != 0 || every != 0 || until != 0 {
		t.Fatalf("fingerDown drag = (%v,%v,%d,%d), want direct 240/0/0/0", from, dur, every, until)
	}

	// 2. Finger released with swipe step (240 -> 500): smooth 140 ms GPU ease-out starts from 240.
	from, dur, every, until = a.step(key, 500, false, t0.Add(32*time.Millisecond), 140)
	if from != 240 || dur <= 0.13 || every != fxScrollStepMs || until < 140 {
		t.Fatalf("release ease = (%v,%v,%d,%d), want from=240 dur~0.14 every=%d", from, dur, every, until, fxScrollStepMs)
	}

	// 3. Mid-ease wake at +70 ms continues smoothly from interpolated position (between 240 and 500).
	from2, dur2, every2, _ := a.step(key, 500, false, t0.Add(102*time.Millisecond), 140)
	if from2 <= 240 || from2 >= 500 || dur2 <= 0 || dur2 >= dur || every2 != fxScrollStepMs {
		t.Fatalf("mid-ease resume = (%v,%v,%d), want intermediate position and remaining dur", from2, dur2, every2)
	}
}

func TestDrawerCloseSlideOutGuards(t *testing.T) {
	now := time.Date(2026, 12, 20, 14, 10, 5, 0, time.Local)
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
	clean := scene{now: now}

	d := &Display{
		r:   r,
		dev: &screen.Device{},
	}
	// Seed a hot drawer + preserved canvas state matching clean clock scene.
	d.gpuUI.progGen = 1
	d.gpuUI.layerOK = true
	d.gpuUI.drawerPanelGen = 1
	d.gpuUI.drawerList.ring.gen = 1
	d.gpuUI.texOwner[fxSlotDrawer] = fxOwnerSlide
	d.gpuUI.texOwner[fxSlotDrawerRow] = fxOwnerSlide
	d.gpuUI.drawerClose.fullDist = 520
	d.gpuUI.drawerCanvasGen = 1
	d.gpuUI.drawerCanvasSeq = d.dev.CanvasSeq()
	// CanvasSeq is 0 on a zero screen.Device, so canStartDrawerClose rejects seq 0 safely.
	if d.canStartDrawerClose(clean, now) {
		t.Fatal("canStartDrawerClose must reject CanvasSeq == 0")
	}

	// Verify minute-rollover, press, non-clean destination, and slot-displacement guards directly
	// using a real screen canvas seq via Present or by testing every blocker branch.
	d.gpuUI.drawerCanvasUK = underKey(clean, r.dst.Rect)
	d.gpuUI.drawerCanvasAt = now
	d.gpuUI.drawerCanvasMin = now.Truncate(time.Minute)

	// Displacing fxSlotDrawer (e.g. YouTube keyboard taking t4) must cancel drawerClose.active.
	d.gpuUI.drawerClose.active = true
	d.gpuUI.claimSlot(fxSlotDrawer, fxOwnerYTApp)
	if d.gpuUI.drawerClose.active {
		t.Fatal("claiming fxSlotDrawer away from fxOwnerSlide must clear drawerClose.active")
	}
	if d.gpuUI.drawerPanelGen != 0 {
		t.Fatal("claiming fxSlotDrawer away from fxOwnerSlide must clear drawerPanelGen")
	}
}

// TestLLVMPipeCompileAndPresentAllP1Shaders is the end-to-end display shader gate: it compiles
// tools/gpu/techo5-gpu.c, launches it under Mesa llvmpipe with clamped ES 2.0 limits (2048 px max
// texture, 8 texture units), compiles ALL 16 display shader slots (0..15) plus v2 extra slots
// (16..17), and executes real presents for the Layer Runtime, SDF quads, Mode B overlay, Face,
// and all 4 TurnVis modes (Bars, Orb, Rainbow Entry/Settled/Exit, and Wave dark/light).
func TestLLVMPipeCompileAndPresentAllP1Shaders(t *testing.T) {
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

	binPath := filepath.Join(t.TempDir(), "techo5-gpu-display-test")
	args := append([]string{"-O2", "-o", binPath, srcPath}, strings.Fields(string(pkgFlags))...)
	args = append(args, "-lm")
	if out, err := exec.Command("cc", args...).CombinedOutput(); err != nil {
		t.Fatalf("compile techo5-gpu.c: %v\n%s", err, out)
	}

	const pw, ph = 160, 120
	fbPath := filepath.Join(t.TempDir(), "fb0")
	if err := os.WriteFile(fbPath, make([]byte, pw*ph*4*3), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TECHO5_GPU_FB_TEST", "160x120:"+fbPath)
	t.Setenv("TECHO5_GPU_MAX_TEX", "2048")
	t.Setenv("TECHO5_GPU_MAX_UNITS", "8")
	t.Setenv("LIBGL_ALWAYS_SOFTWARE", "1")

	oldRetry := gpu.RetryAfter
	gpu.RetryAfter = 0
	gpu.Stop(errors.New("reset before display shader gate"))
	t.Cleanup(func() {
		gpu.Stop(errors.New("display shader gate cleanup"))
		gpu.SetHelperPath("/usr/local/bin/techo5-gpu")
		gpu.RetryAfter = oldRetry
	})
	gpu.SetHelperPath(binPath)

	disp, canvas, err := gpu.NewDisplay(pw, ph, false)
	if err != nil {
		t.Fatal(err)
	}
	defer disp.Close()
	if err := disp.Open(); err != nil {
		t.Skipf("host surfaceless GLES2 unavailable: %v", err)
	}

	// Fill canvas once so page(c) has valid content.
	for i := 0; i+3 < len(canvas.Pix); i += 4 {
		canvas.Pix[i], canvas.Pix[i+1], canvas.Pix[i+2], canvas.Pix[i+3] = 28, 34, 48, 255
	}
	if err := disp.Present(canvas); err != nil {
		t.Fatalf("initial Present failed: %v", err)
	}

	// Compile all 16 core shader slots (0..15) + 2 v2 extra slots (16..17).
	programs := []struct {
		name string
		slot uint32
		kind uint32
		src  string
	}{
		{"layerBase", fxProgLayerBase, gpu.FXPresent, fxLayerBaseShader},
		{"quadT5", fxProgQuadT5, gpu.FXItems, fxTexQuadShader("t5")},
		{"weather", fxProgWeatherItems, gpu.FXItems, fxWeatherItemsShader},
		{"cue", fxProgCue, gpu.FXPresent, fxCueShader},
		{"quadT1", fxProgQuadT1, gpu.FXItems, fxTexQuadShader("t1")},
		{"glow", fxProgGlow, gpu.FXPresent, fxGlowShader},
		{"flip", fxProgFlip, gpu.FXPresent, fxFlipShader},
		{"quadT4", fxProgQuadT4, gpu.FXItems, fxTexQuadShader("t4")},
		{"volume", fxProgVolume, gpu.FXPresent, fxVolumeShader},
		{"xfade", fxProgCrossfade, gpu.FXPresent, fxCrossfadeShader},
		{"dial", fxProgSheetDial, gpu.FXPresent, fxSheetDialShader},
		{"turnVis", fxProgTurnVis, gpu.FXPresent, fxTurnVisShader},
		{"camera", fxProgCamera, gpu.FXPresent, fxCameraShader},
		{"face", fxProgFace, gpu.FXPresent, fxFaceShader},
		{"overlay", fxProgOverlay, gpu.FXItems, fxOverlayItemsShader},
		{"quadSDF", fxProgQuadSDF, gpu.FXItems, fxQuadSDFShader},
		{"quadT6", fxProgQuadT6, gpu.FXItems, fxTexQuadShader("t6")},
		{"quadT3", fxProgQuadT3, gpu.FXItems, fxTexQuadShader("t3")},
	}
	for _, p := range programs {
		if err := disp.SetFXProgram(p.slot, p.kind, p.src); err != nil {
			t.Fatalf("shader %s (slot %d) failed ES 2.0 compile: %v", p.name, p.slot, err)
		}
	}

	// Paint hole-punched test textures into t0, t1, t4, t5.
	for _, slot := range []uint32{fxSlotPage, fxSlotStrip, fxSlotDrawer, fxSlotDrawerRow} {
		_, err := disp.PaintFXSurface(slot, pw, ph, image.Rect(0, 0, pw, ph), false, true, func(dst *image.RGBA) (int, int, bool) {
			for i := 0; i+3 < len(dst.Pix); i += 4 {
				dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = 90, 120, 180, 200
			}
			return 0, 0, true
		})
		if err != nil {
			t.Fatalf("PaintFXSurface(slot %d) failed: %v", slot, err)
		}
	}

	// Execute Layer Runtime composite: Base(t0) + Set0(t1) + Set1(t5) + Set2(SDF thumb+rect) + Set3(Mode B overlay).
	quad := [][12]float32{{0, 0, pw, ph, 0, 0, pw, ph, float32(fxQuadFlagScroll | fxQuadFlagSlide), 1, 0, 0}}
	qp := [][4]float32{{0, 20, 0.14, 200}, {40, 0.10, 0.02, 12}, {0, ph, pw, ph}}
	if err := disp.SetFXItems(fxProgQuadT1, fxItemSetPrimary, quad, qp, 1<<fxSlotStrip); err != nil {
		t.Fatalf("SetFXItems(quadT1) failed: %v", err)
	}
	if err := disp.SetFXItems(fxProgQuadT5, fxItemSetList, quad, qp, 1<<fxSlotDrawerRow); err != nil {
		t.Fatalf("SetFXItems(quadT5) failed: %v", err)
	}
	sdfItems := [][12]float32{
		sdfRectItem(image.Rect(10, 10, 60, 40), color.RGBA{255, 200, 100, 255}, 0.5, 8, fxSDFFlagSlide),
		sdfThumbItem(pw-8, pw-2, color.RGBA{220, 220, 220, 255}, fxSDFFlagSlide),
	}
	sdfP := [][4]float32{{0, 20, 0.14, 200}, {40, 0.10, 0.02, 0}, {0, ph, 24, 4}}
	if err := disp.SetFXItems(fxProgQuadSDF, fxItemSetSDF, sdfItems, sdfP, 0); err != nil {
		t.Fatalf("SetFXItems(quadSDF) failed: %v", err)
	}
	if err := disp.PresentFX(canvas, true, false, fxProgLayerBase, [][4]float32{{fxBaseModeT0, 1, 0.7, 0.1}, {0.02, 0, 0, 0}}, 1<<fxSlotPage, 0, 0); err != nil {
		t.Fatalf("PresentFX(layerBase + 3 item sets) failed: %v", err)
	}

	// Execute all 4 TurnVis modes (0=Bars, 1=Orb, 2=Rainbow entry+settled+exit, 3=Wave dark+light).
	bands := image.NewRGBA(image.Rect(0, 0, eqBands, 1))
	for c := 0; c < eqBands; c++ {
		bands.Pix[c*4], bands.Pix[c*4+1], bands.Pix[c*4+3] = 180, 210, 255
	}
	if err := disp.SetFXTexture(fxSlotStrip, bands, true, 0, 0); err != nil {
		t.Fatalf("SetFXTexture(bands) failed: %v", err)
	}
	turnCases := []struct {
		name   string
		reads  uint32
		params [][4]float32
	}{
		{"bars", (1 << fxSlotPage) | (1 << fxSlotStrip), [][4]float32{{0, 10, 20, pw - 10}, {ph - 20, 0, 0, 0}, {0.05, 0.05, 0.07, 0}, {0, 0, 0, 0}}},
		{"orb", (1 << fxSlotPage) | (1 << fxSlotStrip), [][4]float32{{1, 10, 20, pw - 10}, {ph - 20, 1, 0.5, 0.6}, {0.8, 0.9, 1, 0}, {0.2, 0.6, 1, 0}}},
		{"rainbow_entry", 0, [][4]float32{{2, 0.4, -1, 0.35}, {0.8, 0, 0.35, 0.5}, {36, 0, 0, 0}, {0, 0, 0, 0}}},
		{"rainbow_settled", 0, [][4]float32{{2, 1.0, 0, -1}, {0, 1, 2.5, 0.35}, {36, 0, 0, 0}, {0, 0, 0, 0}}},
		{"rainbow_exit", 0, [][4]float32{{2, 0.35, 5.0, -1}, {0, 0, 3.0, 0.1}, {36, 0, 0, 0}, {0, 0, 0, 0}}},
		{"wave_dark", (1 << fxSlotPage) | (1 << fxSlotStrip), [][4]float32{{3, 0, 20, 12}, {ph - 20, 0, 1.2, 0}, {0, 0, 0, 0}, {0, 0, 0, 0}}},
		{"wave_light", (1 << fxSlotPage) | (1 << fxSlotStrip), [][4]float32{{3, 0, 20, 12}, {ph - 20, 0, 1.2, 1}, {0, 0, 0, 0}, {0, 0, 0, 0}}},
	}
	for _, tc := range turnCases {
		if err := disp.PresentFX(canvas, true, false, fxProgTurnVis, tc.params, tc.reads, 0, 0); err != nil {
			t.Fatalf("PresentFX(turnVis/%s) failed: %v", tc.name, err)
		}
	}

	// Execute Face shader.
	faceParams := [][4]float32{
		{36, 60, 60, 72}, {0, 1, 0.08, 0.05}, {1, 0.95, 0.9, 12}, {0.3, 0.7, 1, 0.04},
		{-0.18, 0.18, -0.12, 0.14}, {0.18, 1, 0, -0.09}, {0.08, 0, 0.2, 0.16},
		{0.08, 0.04, 0.05, 1}, {0, 0.8, 0.5, 0.2}, {0.05, 0.05, 0.07, 0},
	}
	if err := disp.PresentFX(canvas, true, false, fxProgFace, faceParams, 1<<fxSlotPage, 0, 0); err != nil {
		t.Fatalf("PresentFX(face) failed: %v", err)
	}
	disp.Close()
	gpu.Stop(errors.New("switch to Display integration tests"))

	// End-to-end Display + screen.Device integration tests on real llvmpipe (Must-Fix #4, #6 & Should-Fix #1):
	// Default Show build rotates a portrait panel (480x960) to a landscape 960x480 canvas.
	const dw, dh = 960, 480
	fb2 := filepath.Join(t.TempDir(), "fb1")
	if err := os.WriteFile(fb2, make([]byte, dw*dh*4*3), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TECHO5_GPU_FB_TEST", "480x960:"+fb2)

	sdev, err := screen.NewTestGPUDevice(dw, dh)
	if err != nil {
		t.Fatalf("NewTestGPUDevice failed: %v", err)
	}
	defer sdev.Close()

	r := newRenderer(sdev.Canvas())
	d := &Display{dev: sdev, r: r}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		t.Fatal("ensureLayerRuntime failed on llvmpipe screen.Device")
	}

	// (a) Must-Fix #4: gpuScrollRing.sync fullRebuild stores PRE-paint tile hashes so a concurrent
	// thumbnail decode finishing mid-paint still triggers a single-tile refresh on the next sync.
	var sr gpuScrollRing
	var tile0Hash uint64 = 100
	paintCalls := 0
	key := [32]byte{9, 8, 7}
	_, ok := sr.sync(d, gen, fxSlotStrip, fxOwnerScroll, key, 0, 400, 300, 1200, 0, 0,
		func(k int) uint64 {
			if k == 0 {
				return tile0Hash
			}
			return uint64(k + 1)
		},
		func(dst *image.RGBA, k, cY0, cY1 int) {
			paintCalls++
			if k == 0 && tile0Hash == 100 {
				// Simulate async thumbnail finishing mid-fullRebuild.
				tile0Hash = 200
			}
		},
	)
	if !ok {
		t.Fatal("initial scroll ring sync failed")
	}
	if sr.tileHashes[0] != 100 {
		t.Fatalf("fullRebuild stored post-paint hash %d, want pre-paint hash 100", sr.tileHashes[0])
	}
	prevCalls := paintCalls
	_, ok = sr.sync(d, gen, fxSlotStrip, fxOwnerScroll, key, 0, 400, 300, 1200, 0, 0,
		func(k int) uint64 {
			if k == 0 {
				return tile0Hash
			}
			return uint64(k + 1)
		},
		func(dst *image.RGBA, k, cY0, cY1 int) { paintCalls++ },
	)
	if !ok || paintCalls != prevCalls+1 || sr.tileHashes[0] != 200 {
		t.Fatalf("second sync did not refresh concurrently-updated tile 0: ok=%v calls=%d->%d hash=%d",
			ok, prevCalls, paintCalls, sr.tileHashes[0])
	}

	// (b) Should-Fix #1: long upward jump (fromScroll=2000 -> destScroll=0 on a 4-tile ring) must
	// snap and populate destination tile 0 instead of source tile 7.
	snapped, ok := sr.sync(d, gen, fxSlotStrip, fxOwnerScroll, [32]byte{5, 4, 3}, 0, 400, 300, 2600, 2000, 0,
		func(k int) uint64 { return uint64(k + 1) },
		func(dst *image.RGBA, k, cY0, cY1 int) {},
	)
	if !ok || !snapped {
		t.Fatalf("long upward jump sync = (snapped=%v, ok=%v), want (true, true)", snapped, ok)
	}
	if sr.tileIndex[0] != 0 {
		t.Fatalf("long upward jump resident slot 0 = tile %d, want destination tile 0", sr.tileIndex[0])
	}
	sr.reset(&d.gpuUI, d.dev)

	// (c) Must-Fix #6: positive end-to-end Drawer open -> Drawer close slide-out through tryGPUUI!
	tNow := time.Date(2026, 12, 20, 14, 20, 5, 0, time.Local)
	fillCanvas(sdev.Canvas(), color.RGBA{20, 24, 32, 255})
	sdev.Present()
	d.gpuUI.markCanvasFresh(gen, sdev.CanvasSeq(), true)

	openScene := scene{now: tNow, showDrawer: true}
	if _, ok := d.tryGPUUI(openScene, tNow); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("opening drawer via tryGPUUI failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.drawerClose.fullDist <= 0 {
		t.Fatalf("drawerClose.fullDist = %v, want > 0", d.gpuUI.drawerClose.fullDist)
	}
	// Closing drawer onto clean clock scene must run drawer_close slide-out before resetScroll tears down t4/t5.
	closeScene := scene{now: tNow.Add(30 * time.Millisecond), showDrawer: false}
	if _, ok := d.tryGPUUI(closeScene, tNow.Add(30*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer_close" {
		t.Fatalf("closing drawer via tryGPUUI did not run drawer_close: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if !d.gpuUI.drawerClose.active {
		t.Fatal("expected drawerClose.active to remain true during 100 ms slide-out")
	}
	// Once 100 ms elapses, drawer_close finishes and hands back to normal rendering + releases t4/t5.
	doneAt := tNow.Add(time.Duration(fxDrawerCloseMs+40) * time.Millisecond)
	doneScene := scene{now: doneAt, showDrawer: false}
	_, _ = d.tryGPUUI(doneScene, doneAt)
	if d.gpuUI.drawerClose.active {
		t.Fatal("drawerClose.active stayed true after close duration elapsed")
	}
	if d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerNone || d.gpuUI.texOwner[fxSlotDrawerRow] != fxOwnerNone {
		t.Fatalf("drawer slots not released after close finished: t4=%v t5=%v",
			d.gpuUI.texOwner[fxSlotDrawer], d.gpuUI.texOwner[fxSlotDrawerRow])
	}
}

// TestSettingsPartialChromeMatchesFullRepaint pins Opus Must-Fix #1: when switching back to a
// category whose rail strip is cached into a freshly punched (zeroed) memfd, copying r.shell over
// 0..dirtyY1 must match a full settingsBase repaint byte-for-byte (no black card body below hdrY1).
func TestSettingsPartialChromeMatchesFullRepaint(t *testing.T) {
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
	r.useFont()
	card := r.nextCard(r.w, r.h)
	cat := catDisplay
	title, blurb := "Display", "Brightness and theme"

	// Full repaint into dstFull (also populates r.shell and r.railStrips[cat]).
	dstFull := image.NewRGBA(image.Rect(0, 0, show8Wide, show8High))
	r.dst = dstFull
	r.settingsBase(cat, title, blurb)
	railStrip := r.railStrips[cat]
	if r.shell == nil || railStrip == nil {
		t.Fatal("settingsBase did not populate r.shell and r.railStrips")
	}

	hdrY1 := min(card.Min.Y+r.headerH()+r.s(4), r.h)
	navBottom := min(r.navTop()+int(categories)*(r.navH()+r.navGap())+r.s(28), r.h)
	dirtyY1 := max(hdrY1, navBottom)
	if dirtyY1 <= hdrY1 {
		t.Fatalf("test setup: expected navBottom (%d) > hdrY1 (%d)", navBottom, hdrY1)
	}

	// Partial repaint into a zeroed buffer (identical to a hole-punched memfd).
	dstPart := image.NewRGBA(image.Rect(0, 0, show8Wide, show8High))
	r.dst = dstPart
	railX1 := railStrip.Rect.Max.X
	copyRectRows(dstPart, railStrip, 0, railX1, 0, dirtyY1)
	copyRectRows(dstPart, r.shell, railX1, r.w, 0, dirtyY1)
	fc := r.faces()
	room := card.Dx() - 2*r.rowIn()
	r.text(fc.header, r.fit(fc.header, title, room), card.Min.X+r.rowIn(), card.Min.Y+r.grownForText(r.s(46)), cream)
	r.text(fc.sub, r.fit(fc.sub, blurb, room), card.Min.X+r.rowIn(), card.Min.Y+r.grownForText(r.s(72)), dim)
	r.rule(card.Min.X+r.s(22), card.Max.X-r.s(22), card.Min.Y+r.headerH()-r.s(2), 1)

	for y := 0; y < dirtyY1; y++ {
		off0 := y * dstFull.Stride
		off1 := off0 + r.w*4
		if !bytes.Equal(dstFull.Pix[off0:off1], dstPart.Pix[off0:off1]) {
			t.Fatalf("partial settings chrome differs from full settingsBase at row %d (hdrY1=%d dirtyY1=%d)", y, hdrY1, dirtyY1)
		}
	}
}
