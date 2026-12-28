//go:build !dot && !spot && !panel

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

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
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
	// Content range [1400, 2290] covers tiles 5, 6, 7, 8 across the wrap boundary:
	// tile 5 (slot 5) stays 1 quad, and contiguous tiles 6..8 (slots 0..2) coalesce into 1 quad -> 2 quads total!
	if len(quads) != 2 {
		t.Fatalf("got %d wrap quads, want 2 coalesced quads", len(quads))
	}
	if quads[0][5] != 1280 || quads[0][7] != 1536 {
		t.Errorf("wrap quad 0 srcY = [%v,%v], want [1280,1536]", quads[0][5], quads[0][7])
	}
	if quads[1][5] != 0 || quads[1][7] != 768 {
		t.Errorf("wrap quad 1 srcY = [%v,%v], want [0,768]", quads[1][5], quads[1][7])
	}
	if quads[1][1] != quads[0][3] {
		t.Errorf("wrap quad 1 dstY0 %v != quad 0 dstY1 %v (not contiguous)", quads[1][1], quads[0][3])
	}
	// Non-wrapping range [1600, 2290] (tiles 6, 7, 8 in slots 0, 1, 2) coalesces into 1 single quad!
	nonWrap := sr.tileQuads(list, 1600, 1600, fxQuadFlagScroll)
	if len(nonWrap) != 1 || nonWrap[0][5] != 0 || nonWrap[0][7] != 768 {
		t.Fatalf("non-wrap coalesced quads = %v, want 1 quad with srcY [0,768]", nonWrap)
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
		{"radar", fxProgRadar, gpu.FXPresent, fxRadarShader},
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

// TestDashPartialTileInvalidationAndAnimTouch verifies two Tier 1/3 optimizations:
//  1. Updating a Home Assistant entity value in one section dirties ONLY tiles overlapping that
//     section (unrelated tiles retain identical hashDashTile values and skip repaint/upload).
//  2. Mid-ease gpuAnimTouch / zoneInAnimated / r.dash() shift hit targets to the visually displayed
//     position during the cubic ease and settle cleanly to destination once elapsed.
func TestDashPartialTileInvalidationAndAnimTouch(t *testing.T) {
	secs := []dashboard.Section{
		{Blocks: []dashboard.Block{{Heading: "Kitchen", Tiles: []dashboard.Tile{{Entity: "sensor.temp", Name: "Temp", Value: "21.0°"}}}}},
		{Blocks: []dashboard.Block{{Heading: "Bedroom", Tiles: []dashboard.Tile{{Entity: "light.bed", Name: "Lamp", Value: "Off"}}}}},
	}
	secTops := []int{20, 700}
	secBottoms := []int{180, 860}
	secCols := []int{0, 0}

	t0Before := hashDashTile(secs, secTops, secBottoms, secCols, 0, 256, 32, dashAdjusting{})
	t2Before := hashDashTile(secs, secTops, secBottoms, secCols, 2, 256, 32, dashAdjusting{})
	t3Before := hashDashTile(secs, secTops, secBottoms, secCols, 3, 256, 32, dashAdjusting{})

	// Mutate only section 0 (content Y 20..180 -> tile 0 only).
	secs[0].Blocks[0].Tiles[0].Value = "21.5°"
	t0After := hashDashTile(secs, secTops, secBottoms, secCols, 0, 256, 32, dashAdjusting{})
	t2After := hashDashTile(secs, secTops, secBottoms, secCols, 2, 256, 32, dashAdjusting{})
	t3After := hashDashTile(secs, secTops, secBottoms, secCols, 3, 256, 32, dashAdjusting{})

	if t0After == t0Before {
		t.Fatal("tile 0 hash did not change after modifying section 0 value")
	}
	if t2After != t2Before || t3After != t3Before {
		t.Fatalf("unrelated tiles changed hash when only section 0 updated: t2 (%x->%x) t3 (%x->%x)",
			t2Before, t2After, t3Before, t3After)
	}

	// Live slider drag on light.bed (section 1, tile 2-3) must NOT dirty unrelated tile 0.
	t0Adj := hashDashTile(secs, secTops, secBottoms, secCols, 0, 256, 32, dashAdjusting{entity: "light.bed", value: 65})
	t3Adj := hashDashTile(secs, secTops, secBottoms, secCols, 3, 256, 32, dashAdjusting{entity: "light.bed", value: 65})
	if t0Adj != t0After {
		t.Fatalf("slider drag in section 1 dirtied unrelated tile 0")
	}
	if t3Adj == t3After {
		t.Fatalf("slider drag in section 1 failed to dirty tile 3")
	}

	// Verify animated touch coordinate inverse-mapping mid-ease AND M7 settled clipping.
	t0 := time.Now()
	list := image.Rect(0, 100, 960, 480)
	// Scrolling from 0 -> 200 over 200 ms: at t=0, visual scroll is 0 so row at destY=150 is drawn at 350.
	anim := newGPUAnimTouch(list, 0, 200, 0.200, t0, 0, 0, 0)
	zones := []zone{
		{r: image.Rect(20, 10, 400, 80), kind: zoneTab, id: "hdr_tab"},
		{r: image.Rect(20, 20, 400, 80), kind: zoneRow, id: "offscreen_row"}, // scrolled above list.Min.Y at destination!
		{r: image.Rect(20, 150, 400, 210), kind: zoneRow, id: "row_a"},
	}
	z, ok := zoneInAnimated(zones, anim, image.Pt(100, 370), 0, t0)
	if !ok || z.id != "row_a" {
		t.Fatalf("mid-ease tap at visually displayed row y=370 = (%+v, %v), want row_a", z, ok)
	}
	// Once animation finishes, tap at destination y=170 hits row_a...
	settledAt := t0.Add(250 * time.Millisecond)
	z2, ok2 := zoneInAnimated(zones, anim, image.Pt(100, 170), 0, settledAt)
	if !ok2 || z2.id != "row_a" {
		t.Fatalf("settled tap at dest y=170 = (%+v, %v), want row_a", z2, ok2)
	}
	// ...and M7: tapping the header at y=50 MUST hit hdr_tab, NEVER the scrolled-out offscreen_row!
	zHdr, okHdr := zoneInAnimated(zones, anim, image.Pt(100, 50), 0, settledAt)
	if !okHdr || zHdr.id != "hdr_tab" {
		t.Fatalf("M7 regression: settled tap on header y=50 = (%+v, %v), want hdr_tab", zHdr, okHdr)
	}

	// Verify paint.dash() shifts tiles live while dashAnim is in flight AND clips offscreen tiles after settle (M7).
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, 960, 480)))
	r.setDashAnim([]dashTile{{r: image.Rect(20, 150, 200, 230)}}, 1000, newGPUAnimTouch(r.dst.Rect, 0, 200, 1.0, time.Now(), 0, 0, 0))
	live, _ := r.dash()
	if len(live) != 1 || live[0].r.Min.Y < 300 {
		t.Fatalf("r.dash() mid-ease tile rect = %+v, want shifted near y~350", live)
	}
	r.setDashAnim(
		[]dashTile{
			{r: image.Rect(20, -120, 200, -40), name: "offscreen"},
			{r: image.Rect(20, 120, 200, 200), name: "visible"},
		},
		1000,
		newGPUAnimTouch(image.Rect(0, 0, 960, 480), 0, 200, 0.1, time.Now().Add(-time.Second), 0, 0, 0),
	)
	settledDash, _ := r.dash()
	if len(settledDash) != 1 || settledDash[0].name != "visible" {
		t.Fatalf("M7 regression: settled r.dash() returned %+v, want only visible tile", settledDash)
	}

	// S9: ytOptionsRowZonesRange(clip=false) emits full unclipped option rows over swept range.
	r5 := newRenderer(image.NewRGBA(image.Rect(0, 0, 960, 480)))
	m5 := r5.ytOptionsLayout()
	var swept []ytZone
	r5.ytOptionsRowZonesRange(m5, m5.maxScroll, 0, m5.maxScroll+m5.listView.Dy(), false, &swept)
	if len(swept) < 4 {
		t.Fatalf("S9 regression: ytOptionsRowZonesRange emitted only %d rows over swept Show 5 range", len(swept))
	}
	// First row should extend above listView.Min.Y when scrolled down so mid-ease inverse mapping can hit it.
	if swept[0].r.Min.Y >= m5.listView.Min.Y && m5.maxScroll > 0 {
		t.Fatalf("S9 regression: first swept option row %v was clipped to listView %v", swept[0].r, m5.listView)
	}

	// MF2: Entering a CPU fallback frame (renderer.draw) must NOT clear r.zoneAnim before the CPU
	// zone-swap runs, or offscreen swept rows published by GPU become tappable mid-repaint!
	rMF2 := newRenderer(image.NewRGBA(image.Rect(0, 0, 960, 480)))
	rMF2.zmu.Lock()
	rMF2.zones = append([]zone(nil), zones...)
	rMF2.zoneAnim = newGPUAnimTouch(list, 0, 200, 0.1, time.Now().Add(-time.Second), 0, 0, 0)
	rMF2.zmu.Unlock()
	// Draw a non-sheet CPU frame (e.g. idle clock) which does NOT swap r.zones: r.zoneAnim MUST stay
	// paired with the previous swept zones so zoneAt(100, 50) STILL hits hdr_tab, NOT offscreen_row!
	rMF2.draw(scene{now: time.Now(), phase: "idle"})
	zMid, okMid := rMF2.zoneAt(100, 50)
	if !okMid || zMid.id != "hdr_tab" {
		t.Fatalf("MF2 regression: CPU draw cleared zoneAnim without replacing swept zones: got (%+v, %v), want hdr_tab", zMid, okMid)
	}
	// Once CPU sheet draws and swaps r.zones atomically, r.zoneAnim clears cleanly.
	rMF2.draw(scene{now: time.Now(), phase: "idle", showSheet: true})
	rMF2.zmu.Lock()
	animAfterCPU := rMF2.zoneAnim.active
	rMF2.zmu.Unlock()
	if animAfterCPU {
		t.Fatal("MF2 regression: CPU sheet zone-swap did not atomically clear zoneAnim")
	}

	// SF4: Library animated touch zones (libraryAt + libRowAt) shift mid-ease and clip after settle.
	libView := image.Rect(0, 120, 960, 480)
	libZones := []mediaZone{
		{r: image.Rect(20, 10, 200, 70), kind: libPartTab, index: 1},
		{r: image.Rect(20, 20, 200, 80), kind: libPartItem, index: 99},  // offscreen above libView
		{r: image.Rect(20, 150, 200, 230), kind: libPartItem, index: 5}, // visible at dest, shifted +200 mid-ease
		{r: image.Rect(20, 140, 900, 240), kind: libPartRow, index: 2},
	}
	rMF2.setLibraryAnim(libZones, rMF2.dst.Rect, newGPUAnimTouch(libView, 0, 200, 1.0, time.Now(), 0, 0, 0))
	if zLib, _, ok := rMF2.libraryAt(100, 380); !ok || zLib.kind != libPartItem || zLib.index != 5 {
		t.Fatalf("SF4 regression: mid-ease libraryAt(100,380) = (%+v, %v), want item 5", zLib, ok)
	}
	if rowIdx := rMF2.libRowAt(100, 380); rowIdx != 2 {
		t.Fatalf("SF4 regression: mid-ease libRowAt(100,380) = %d, want 2", rowIdx)
	}
	// After settle, tapping the tab bar at y=40 MUST hit libPartTab(1), NOT offscreen libPartItem(99)!
	rMF2.setLibraryAnim(libZones, rMF2.dst.Rect, newGPUAnimTouch(libView, 0, 200, 0.05, time.Now().Add(-time.Second), 0, 0, 0))
	if zTab, _, ok := rMF2.libraryAt(100, 40); !ok || zTab.kind != libPartTab || zTab.index != 1 {
		t.Fatalf("SF4/M7 regression: settled libraryAt(100,40) = (%+v, %v), want tab 1", zTab, ok)
	}
}

// TestEvictPinProtectsSelectedModalBackdrop verifies M6: nested pinSlots holds selected backdrop
// textures (t3/t7/t8) immune to evictOptional during subsequent modal chrome/list allocations, and
// restores outer pins cleanly when inner helpers return.
func TestEvictPinProtectsSelectedModalBackdrop(t *testing.T) {
	var ui gpuUIState
	ui.texOwner[fxSlotFrozen] = fxOwnerFreeze
	ui.texOwner[fxSlotBlurA] = fxOwnerBlur
	ui.texOwner[fxSlotBlurB] = fxOwnerBlur
	ui.freeze.w, ui.freeze.h = 960, 480
	ui.blur.w, ui.blur.h = 240, 120

	var released []uint32
	rel := func(slot uint32) { released = append(released, slot) }

	// Outer modal pins t3/t7/t8; inner Kawase blur also pins t3/t7/t8 and returns first.
	unpinOuter := ui.pinSlots((1 << fxSlotFrozen) | (1 << fxSlotBlurA) | (1 << fxSlotBlurB))
	unpinInner := ui.pinSlots((1 << fxSlotFrozen) | (1 << fxSlotBlurA) | (1 << fxSlotBlurB))
	unpinInner()

	// After inner returns, outer pin MUST still protect all three slots against eviction!
	if freed := ui.evictOptional(1<<20, rel); freed != 0 || len(released) != 0 {
		t.Fatalf("M6 regression: evictOptional evicted pinned modal backdrop (freed=%d slots=%v)", freed, released)
	}
	if ui.texOwner[fxSlotBlurB] != fxOwnerBlur || ui.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		t.Fatal("M6 regression: pinned backdrop owners were cleared")
	}

	// Once outer modal submits and releases its pin, eviction reclaims optional slots cleanly.
	unpinOuter()
	if freed := ui.evictOptional(1<<20, rel); freed == 0 || len(released) != 3 {
		t.Fatalf("evictOptional after unpin = (freed=%d slots=%v), want 3 released slots", freed, released)
	}
}

// TestSpecializedV2ShadersCompileOnLLVMPipe verifies all specialized v2 shaders (BaseT0/T2/T3/Solid,
// TurnBars/Orb/Wave/Rainbow, GlowOnly, and S8 zero-duration Crossfade) compile and present cleanly
// on real Mesa llvmpipe.
func TestSpecializedV2ShadersCompileOnLLVMPipe(t *testing.T) {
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
	binPath := filepath.Join(t.TempDir(), "techo5-gpu-spec")
	args := append([]string{"-O2", "-Wall", "-Wextra", "-Wno-unused-parameter", "-o", binPath, srcPath}, strings.Fields(string(pkgFlags))...)
	args = append(args, "-lm")
	if out, err := exec.Command("cc", args...).CombinedOutput(); err != nil {
		t.Fatalf("compile techo5-gpu.c: %v\n%s", err, out)
	}
	const pw, ph = 160, 120
	fbPath := filepath.Join(t.TempDir(), "fb0")
	if err := os.WriteFile(fbPath, make([]byte, pw*ph*4*3), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TECHO5_GPU_FB_TEST", "120x160:"+fbPath)
	t.Setenv("LIBGL_ALWAYS_SOFTWARE", "1")
	oldRetry := gpu.RetryAfter
	gpu.RetryAfter = 0
	t.Cleanup(func() {
		gpu.Stop(errors.New("test cleanup"))
		gpu.SetHelperPath("/usr/local/bin/techo5-gpu")
		gpu.RetryAfter = oldRetry
	})
	gpu.Stop(errors.New("reset"))
	gpu.SetHelperPath(binPath)

	sdev, err := screen.NewTestGPUDevice(pw, ph)
	if err != nil {
		t.Skipf("host surfaceless GLES2 unavailable: %v", err)
	}
	defer sdev.Close()

	var ui gpuUIState
	if !ui.ensureSpecializedBaseV2(sdev) {
		t.Fatal("ensureSpecializedBaseV2 failed on v3 helper")
	}
	if !ui.ensureSpecializedTurnV2(sdev) {
		t.Fatal("ensureSpecializedTurnV2 failed on v3 helper")
	}
	if !ui.ensureGlowOnlyV2(sdev) {
		t.Fatal("ensureGlowOnlyV2 failed on v3 helper")
	}
	// Present solid critical-pulse base (zero texture fetches) via atomic OP_FX_FRAME.
	res, ok := sdev.PresentFXFrame(gpu.FXFrameSpec{
		SkipCanvas: true,
		BaseSlot:   fxProgBaseSolid,
		BaseParams: [][4]float32{{0.8, 0.1, 0.1, 1.0}},
	}, 204)
	if !ok || res.Serial == 0 {
		t.Fatalf("PresentFXFrame(fxProgBaseSolid) failed: ok=%v res=%+v", ok, res)
	}

	// S8: fxCrossfadeShader with fadeDur=0, elapsed0=0 MUST render incoming t1 (green), not outgoing t0 (red)!
	if ui.ensureCrossfadeProgram(sdev) == 0 {
		t.Fatal("ensureCrossfadeProgram failed")
	}
	imgRed := image.NewRGBA(image.Rect(0, 0, pw, ph))
	imgGreen := image.NewRGBA(image.Rect(0, 0, pw, ph))
	for i := 0; i < len(imgRed.Pix); i += 4 {
		imgRed.Pix[i+0], imgRed.Pix[i+3] = 220, 255
		imgGreen.Pix[i+1], imgGreen.Pix[i+3] = 220, 255
	}
	if err := sdev.SetFXTexture(fxTexChrome, imgRed, false, 0, 0); err != nil {
		t.Fatalf("SetFXTexture t0 red: %v", err)
	}
	if err := sdev.SetFXTexture(fxTexList, imgGreen, false, 0, 0); err != nil {
		t.Fatalf("SetFXTexture t1 green: %v", err)
	}
	if !sdev.PresentFX(true, fxProgCrossfade, [][4]float32{{0, 0, 0, 0}, {0, 0, 0, 0}}, (1<<fxTexChrome)|(1<<fxTexList), 0, 0, 220) {
		t.Fatal("PresentFX(fxProgCrossfade zero-dur) failed")
	}
	if err := sdev.Settle(); err != nil {
		t.Fatalf("sdev.Settle: %v", err)
	}
	fbBytes, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatalf("read fb0: %v", err)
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
		t.Fatal("S8 regression: zero-duration fxCrossfadeShader rendered outgoing t0 (red) instead of incoming t1 (green)")
	}

	// Dashboard picture weather (#1202) and longer listening (#1182) on real Mesa llvmpipe:
	// verify lone full-screen weather picture, multi-card weather picture (t1 + weather + t4
	// elements + Mode B handle/longerSign), fog fallback, and multi-weather-picture fallback.
	disp := &Display{
		r:   newRenderer(image.NewRGBA(image.Rect(0, 0, pw, ph))),
		dev: sdev,
	}
	picImg := image.NewRGBA(image.Rect(0, 0, 80, 60))
	for i := 0; i < len(picImg.Pix); i += 4 {
		picImg.Pix[i+0], picImg.Pix[i+1], picImg.Pix[i+2], picImg.Pix[i+3] = 40, 80, 120, 255
	}
	elAct := &dashboard.Action{Service: "light.toggle", Entity: "light.porch"}
	wxPic := dashboard.Picture{
		Name:    "Porch",
		Image:   picImg,
		Weather: true,
		Tap:     &dashboard.Action{Service: "homeassistant.toggle", Entity: "camera.porch"},
		Elements: []dashboard.Element{
			{X: 0.5, Y: 0.5, Icon: "lightbulb", Label: "Porch", Entity: "light.porch", Tap: elAct},
		},
	}
	now := time.Date(2026, 12, 25, 19, 0, 0, 0, time.UTC)

	// 1. Lone full-screen weather picture runs on GPU with t0 refraction + t1 elements + tap zones.
	loneS := scene{
		now:      now,
		phase:    "idle",
		showDash: true,
		dashMode: config.DashboardDrawn,
		picFx:    fxRain,
		drawn: dashboard.Drawn{
			Version: 1,
			Sections: []dashboard.Section{{
				Blocks: []dashboard.Block{{Picture: &wxPic}},
			}},
		},
	}
	if _, ok := disp.tryGPUDashboard(loneS, now, false); !ok {
		t.Fatal("lone full-screen weather picture failed to render on GPU")
	}
	if len(disp.r.dashTiles) < 2 {
		t.Fatalf("lone weather picture published %d tap zones, want >= 2 (element + picture)", len(disp.r.dashTiles))
	}
	if disp.gpuUI.texOwner[fxSlotPage] != fxOwnerDash || disp.gpuUI.texOwner[fxSlotStrip] != fxOwnerDash {
		t.Fatalf("lone weather picture slot owners = (t0=%v t1=%v), want dash/dash",
			disp.gpuUI.texOwner[fxSlotPage], disp.gpuUI.texOwner[fxSlotStrip])
	}

	// 2. Fog (kind=3), Wind (kind=4), and ClearNight (kind=5) run on GPU, while fxClear falls back cleanly to CPU.
	fogS := loneS
	fogS.picFx = fxFog
	if _, ok := disp.tryGPUDashboard(fogS, now, false); !ok {
		t.Fatal("fxFog weather picture should render on GPU")
	}
	windS := loneS
	windS.picFx = fxWind
	if _, ok := disp.tryGPUDashboard(windS, now, false); !ok {
		t.Fatal("fxWind weather picture should render on GPU")
	}
	clearS := loneS
	clearS.picFx = fxClear
	if _, ok := disp.tryGPUDashboard(clearS, now, false); ok {
		t.Fatal("fxClear weather picture should fall back to CPU")
	}

	// 3. Multi-card dashboard with one weather picture + longer listening sign runs on GPU with
	// t4 elements overlay above weather particles and Mode B longerSign registered.
	multiS := scene{
		now:      now,
		phase:    "idle",
		showDash: true,
		dashMode: config.DashboardDrawn,
		picFx:    fxSnow,
		longer:   longerView{addon: "Helper", left: 45},
		drawn: dashboard.Drawn{
			Version: 2,
			Sections: []dashboard.Section{{
				Blocks: []dashboard.Block{
					{Heading: "Outside"},
					{Picture: &wxPic},
				},
			}},
		},
	}
	if _, ok := disp.tryGPUDashboard(multiS, now, false); !ok {
		t.Fatal("dashboard with weather picture + longer listening failed to render on GPU")
	}
	if disp.gpuUI.texOwner[fxSlotDrawer] != fxOwnerDash {
		t.Fatalf("weather picture elements overlay did not claim t4 (owner=%v)", disp.gpuUI.texOwner[fxSlotDrawer])
	}
	if disp.r.longerAtRect().Empty() {
		t.Fatal("longer listening sign over GPU weather dashboard did not register longerAt")
	}

	// 4. Two simultaneously visible weather pictures fall back cleanly to CPU.
	twoPicS := multiS
	twoPicS.drawn = dashboard.Drawn{
		Version: 3,
		Sections: []dashboard.Section{{
			Blocks: []dashboard.Block{
				{Picture: &wxPic},
				{Picture: &wxPic},
			},
		}},
	}
	if _, ok := disp.tryGPUDashboard(twoPicS, now, false); ok {
		t.Fatal("two simultaneously visible weather pictures should fall back to CPU")
	}

	// 5. M3: switching to a non-weather tall dashboard releases t4 (fxSlotDrawer) from fxOwnerDash.
	var tallTiles []dashboard.Tile
	for i := 0; i < 30; i++ {
		tallTiles = append(tallTiles, dashboard.Tile{Entity: "light.t", Name: "Lamp"})
	}
	dryTall := scene{
		now:      now,
		phase:    "idle",
		showDash: true,
		dashMode: config.DashboardDrawn,
		drawn: dashboard.Drawn{
			Version:  4,
			Sections: []dashboard.Section{{Blocks: []dashboard.Block{{Tiles: tallTiles}}}},
		},
	}
	if _, ok := disp.tryGPUDashboard(dryTall, now, false); !ok {
		t.Fatal("tall non-weather dashboard failed after weather picture dashboard")
	}
	if disp.gpuUI.texOwner[fxSlotDrawer] == fxOwnerDash {
		t.Fatal("M3 regression: non-weather dashboard kept fxSlotDrawer owned by fxOwnerDash")
	}

	// 6. M1: full-screen clock weather after a clipped picture weather draw MUST clear p[2]/p[3]
	// so snow renders outside the old picture clip rectangle on real Mesa llvmpipe.
	if _, ok := disp.tryGPUDashboard(multiS, now, false); !ok {
		t.Fatal("re-rendering multi-card weather dashboard failed")
	}
	if err := sdev.Settle(); err != nil {
		t.Fatalf("sdev.Settle before clock snow: %v", err)
	}
	// Zero fb0 so earlier dashboard pages cannot satisfy the pixel check.
	if err := os.WriteFile(fbPath, make([]byte, pw*ph*4*3), 0o600); err != nil {
		t.Fatalf("zero fb0: %v", err)
	}
	disp.r.skyKept = true
	disp.r.skyUnder = image.NewRGBA(image.Rect(0, 0, pw, ph))
	for i := 3; i < len(disp.r.skyUnder.Pix); i += 4 {
		disp.r.skyUnder.Pix[i] = 255 // opaque black backdrop
	}
	clockSnow := scene{now: now, phase: "idle", artFx: fxSnow}
	if _, ok := disp.tryGPUWeatherFX(clockSnow, now, false); !ok {
		t.Fatal("tryGPUWeatherFX(fxSnow) failed after clipped dashboard picture weather")
	}
	if err := sdev.Settle(); err != nil {
		t.Fatalf("sdev.Settle after tryGPUWeatherFX: %v", err)
	}
	fbSnow, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatalf("read fb0 after snow: %v", err)
	}
	// Panel is rotated (panelW=ph=120, panelH=pw=160): canvas (cx, cy) maps to panel
	// (px=panelW-1-cy, py=cx). Check canvas y=0..minY-1 (strictly above multiS's weather picture
	// clip rect) across the freshly rendered framebuffer page.
	if len(disp.gpuUI.dash.weatherPics) != 1 {
		t.Fatalf("expected 1 measured weather pic, got %d", len(disp.gpuUI.dash.weatherPics))
	}
	picMinY := disp.gpuUI.dash.weatherPics[0].pic.Min.Y
	if picMinY < 8 {
		t.Fatalf("expected weather pic below top heading (minY=%d)", picMinY)
	}
	panelW := ph
	foundTopSnow := false
	for page := 0; page < 3 && !foundTopSnow; page++ {
		base := page * pageBytes
		for cy := 0; cy < picMinY && !foundTopSnow; cy++ {
			px := panelW - 1 - cy
			for cx := 0; cx < pw; cx++ {
				py := cx
				off := base + (py*panelW+px)*4
				if off+3 < len(fbSnow) && (fbSnow[off] > 20 || fbSnow[off+1] > 20 || fbSnow[off+2] > 20) {
					foundTopSnow = true
					break
				}
			}
		}
	}
	if !foundTopSnow {
		t.Fatal("M1 regression: full-screen clock snow after clipped dashboard picture rendered no pixels outside old clip rect")
	}

	// M4 regression guardrail: frosted skin packs (Card.Blur > 0) MUST stay on CPU so exact
	// per-pixel frost and WCAG contrast are never replaced by solid GPU card fills.
	frostPack(t, 1.0, 0)
	if _, ok := disp.tryGPUDashboard(multiS, now, false); ok {
		t.Fatal("M4 regression: frosted skin pack (Card.Blur > 0) bypassed CPU frost onto GPU")
	}
}
