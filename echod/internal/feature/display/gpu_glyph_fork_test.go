//go:build !dot && !spot && !panel && linux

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
	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/screen"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

func TestGPUGlyphAtlasPackingAndQuads(t *testing.T) {
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, 960, 480)))
	r.useFont()
	atlas := buildGPUGlyphAtlas(r.body, color.RGBA{240, 244, 250, 255}, 320, gpuGlyphDigitsCharset)
	if atlas == nil {
		t.Fatal("buildGPUGlyphAtlas returned nil")
	}
	if atlas.texW <= 0 || atlas.texH <= 0 || atlas.texW > 320 {
		t.Fatalf("unexpected atlas dims: %dx%d", atlas.texW, atlas.texH)
	}
	if w := atlas.measure("100%"); w <= 0 {
		t.Fatalf("atlas.measure(\"100%%\") = %d, want > 0", w)
	}
	dst := image.NewRGBA(image.Rect(0, 0, atlas.texW, atlas.texH+16))
	atlas.paintInto(dst, 16)
	nonZero := 0
	for i := 3; i < len(dst.Pix); i += 4 {
		if dst.Pix[i] > 0 {
			nonZero++
		}
	}
	if nonZero < 40 {
		t.Fatalf("expected >= 40 antialiased alpha pixels in glyph atlas, got %d", nonZero)
	}

	var quads [][12]float32
	quads = atlas.emitRightAlignedQuads("75%", 200, 40, 16, image.Rect(0, 0, 220, 80), 1.0, quads)
	if len(quads) != 3 {
		t.Fatalf("emitRightAlignedQuads(\"75%%\") emitted %d quads, want 3", len(quads))
	}
	// Clipped completely outside clip rect emits zero quads.
	var clipped [][12]float32
	clipped = atlas.emitQuads("75%", 300, 40, 16, image.Rect(0, 0, 200, 80), 1.0, clipped)
	if len(clipped) != 0 {
		t.Fatalf("expected 0 quads when outside clip, got %d", len(clipped))
	}
}

func skipOrFailGPU(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("TECHO5_REQUIRE_GPU_TESTS") != "" {
		t.Fatalf("TECHO5_REQUIRE_GPU_TESTS set: "+format, args...)
	}
	t.Skipf(format, args...)
}

func startTestGPULLVMPipe(t *testing.T, dw, dh int) (*Display, string) {
	t.Helper()
	if _, err := exec.LookPath("cc"); err != nil {
		skipOrFailGPU(t, "cc not installed")
	}
	pkgFlags, err := exec.Command("pkg-config", "--cflags", "--libs", "egl", "glesv2", "gbm", "libdrm").Output()
	if err != nil {
		skipOrFailGPU(t, "GLES2/EGL/GBM/DRM dev libraries not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	srcPath := filepath.Join(repoRoot, "tools", "gpu", "techo5-gpu.c")
	if _, err := os.Stat(srcPath); err != nil {
		skipOrFailGPU(t, "techo5-gpu.c not found at %s", srcPath)
	}
	binPath := filepath.Join(t.TempDir(), "techo5-gpu-test")
	args := append([]string{"-O2", "-o", binPath, srcPath}, strings.Fields(string(pkgFlags))...)
	args = append(args, "-lm", "-lpthread")
	if out, err := exec.Command("cc", args...).CombinedOutput(); err != nil {
		t.Fatalf("compile techo5-gpu.c: %v\n%s", err, out)
	}

	fbPath := filepath.Join(t.TempDir(), "fb0")
	if err := os.WriteFile(fbPath, make([]byte, dw*dh*4), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TECHO5_GPU_FB_TEST", strings.Join([]string{
		itoaInt(dh), "x", itoaInt(dw), ":", fbPath,
	}, ""))
	t.Setenv("TECHO5_GPU_MAX_TEX", "2048")
	t.Setenv("TECHO5_GPU_MAX_UNITS", "8")
	t.Setenv("LIBGL_ALWAYS_SOFTWARE", "1")

	oldRetry := gpu.RetryAfter
	gpu.RetryAfter = 0
	restoreRetryFirst := screen.SetGPURetryFirstForTest(30 * time.Millisecond)
	gpu.Stop(errors.New("reset before GPU test"))
	t.Cleanup(func() {
		gpu.Stop(errors.New("GPU test cleanup"))
		gpu.SetHelperPath("/usr/local/bin/techo5-gpu")
		gpu.RetryAfter = oldRetry
		restoreRetryFirst()
	})
	gpu.SetHelperPath(binPath)

	sdev, err := screen.NewTestGPUDevice(dw, dh)
	if err != nil {
		skipOrFailGPU(t, "host surfaceless GLES2 unavailable: %v", err)
	}
	t.Cleanup(func() { sdev.Close() })

	r := newRenderer(sdev.Canvas())
	return &Display{dev: sdev, r: r}, fbPath
}

func itoaInt(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [16]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func countChangedBytes(a, b []byte) int {
	n := min(len(a), len(b))
	diff := 0
	for i := 0; i+3 < n; i += 4 {
		if a[i] != b[i] || a[i+1] != b[i+1] || a[i+2] != b[i+2] {
			diff++
		}
	}
	return diff
}

// TestGPUBoardZeroRepaintPopupAndCardSlidersAndEditDrag verifies on real Mesa llvmpipe that:
//  1. Popup slider drags update live GPU fill & glyph readout pixels with ZERO t4 repaints.
//  2. Local Dashboard card slider drags update live GPU capsule fill & % glyph pixels with ZERO t1 repaints.
//  3. Edit Mode card dragging translates the pre-painted drag pill & breathing drop glow with ZERO t6 repaints.
//  4. GPU Glass wallpaper populates t9 directly via 2-pass Kawase blur (t0 -> t7 -> t9).
func TestGPUBoardZeroRepaintPopupAndCardSlidersAndEditDrag(t *testing.T) {
	const dw, dh = 960, 480
	d, fbPath := startTestGPULLVMPipe(t, dw, dh)
	t.Cleanup(func() { resetBoardPopup() })

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	boards.Get().EntitiesStore().Update(hass.LiveEntity{
		ID:    "light.desk",
		State: "on",
		Attrs: map[string]any{
			"friendly_name":         "Desk Lamp",
			"brightness":            128.0,
			"color_temp_kelvin":     3200.0,
			"min_color_temp_kelvin": 2000.0,
			"max_color_temp_kelvin": 6500.0,
			"hs_color":              []any{40.0, 90.0},
			"supported_color_modes": []any{"color_temp", "hs"},
		},
	})
	doc, err := dashdoc.Parse([]byte(`{
		"schema": 1,
		"id": "gpu-fast",
		"path": "gpu-fast",
		"title": "GPU Fast",
		"theme": {"id": "glass", "mode": "dark"},
		"views": [{
			"path": "main",
			"title": "Main",
			"sections": [{
				"cards": [
					{"id": "l1", "type": "light", "entity": "light.desk"},
					{"id": "c1", "type": "clock"}
				]
			}]
		}]
	}`))
	if err != nil {
		t.Fatal(err)
	}

	s := scene{
		now:      now,
		phase:    "idle",
		showDash: true,
		dashMode: config.DashboardDrawn,
		drawn:    dashboard.Drawn{Local: &dashboard.LocalBoard{Doc: doc, ViewPath: "main"}},
	}

	// 1. Cold render populates t0 wallpaper and t9 GPU Kawase blur.
	if _, ok := d.tryGPUBoard(s, now, true); !ok {
		t.Fatal("initial tryGPUBoard failed")
	}
	if d.gpuUI.texOwner[fxSlotAux] != fxOwnerBoard {
		t.Fatalf("expected t9 (fxSlotAux) owned by fxOwnerBoard after GPU Kawase glass blur, got %v", d.gpuUI.texOwner[fxSlotAux])
	}

	// 2. Card slider drag (scrolling light + tile + flat single-card dock):
	// drag from 20% to 85%; t1 ring tiles MUST NOT repaint while pixels visibly change!
	sAdj := s
	sAdj.dashAdjust = dashAdjusting{entity: "light.desk", value: 20}
	if _, ok := d.tryGPUBoard(sAdj, now, false); !ok {
		t.Fatal("tryGPUBoard live card slider (20%) failed")
	}
	d.dev.Settle()
	fbAdj20, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	ringHashesBefore := append([]uint64(nil), d.gpuUI.board.ring.tileHashes...)
	dockKeyBefore := d.gpuUI.board.dockKey

	sAdj.dashAdjust.value = 85
	if _, ok := d.tryGPUBoard(sAdj, now.Add(16*time.Millisecond), false); !ok {
		t.Fatal("tryGPUBoard live card slider (85%) failed")
	}
	d.dev.Settle()
	fbAdj85, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	for i, h := range d.gpuUI.board.ring.tileHashes {
		if i < len(ringHashesBefore) && h != ringHashesBefore[i] {
			t.Fatalf("card slider drag repainted ring tile %d (hash %x -> %x), want 0 repaints", i, ringHashesBefore[i], h)
		}
	}
	if d.gpuUI.board.dockKey != dockKeyBefore {
		t.Fatalf("card slider drag invalidated t6 glyph atlas dockKey (%q -> %q), want 0 repaints", dockKeyBefore, d.gpuUI.board.dockKey)
	}
	if changed := countChangedBytes(fbAdj20, fbAdj85); changed < 200 {
		t.Fatalf("card slider drag changed only %d pixels (20%% -> 85%%), want >= 200", changed)
	}

	// 2b. Flat single-card dock slider drag (card.HasSurface == false) MUST still render live slider + %.
	dockDoc, err := dashdoc.Parse([]byte(`{
		"schema": 1, "id": "dock-flat", "path": "dock-flat", "title": "Dock Flat",
		"theme": {"id": "default", "mode": "light"},
		"docks": [{"edge": "top", "style": "flat", "size": 110, "cards": [{"id": "dl1", "type": "light", "entity": "light.desk"}]}],
		"views": [{"path": "main", "title": "Main", "sections": [{"cards": [
			{"id": "t1", "type": "tile", "entity": "light.desk", "features": [{"type": "light-brightness"}]}
		]}]}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	sDock := scene{
		now: now, phase: "idle", showDash: true, dashMode: config.DashboardDrawn,
		drawn:      dashboard.Drawn{Local: &dashboard.LocalBoard{Doc: dockDoc, ViewPath: "main"}},
		dashAdjust: dashAdjusting{entity: "light.desk", value: 15},
	}
	if _, ok := d.tryGPUBoard(sDock, now, true); !ok {
		t.Fatal("tryGPUBoard flat dock + tile slider (15%) failed")
	}
	d.dev.Settle()
	fbDock15, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	sDock.dashAdjust.value = 90
	if _, ok := d.tryGPUBoard(sDock, now.Add(16*time.Millisecond), false); !ok {
		t.Fatal("tryGPUBoard flat dock + tile slider (90%) failed")
	}
	d.dev.Settle()
	fbDock90, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	if changed := countChangedBytes(fbDock15, fbDock90); changed < 400 {
		t.Fatalf("flat dock + tile slider drag changed only %d pixels (15%% -> 90%%), want >= 400", changed)
	}

	// Restore original Glass board before popup & edit checks.
	if _, ok := d.tryGPUBoard(s, now, true); !ok {
		t.Fatal("restore tryGPUBoard failed")
	}

	// 3. Popup slider drag: open More-Info popup, drag brightness 15% -> 90%; t4 popKey MUST NOT change while pixels change!
	boardPopup.mu.Lock()
	boardPopup.open = true
	boardPopup.closing = false
	boardPopup.entity = "light.desk"
	boardPopup.name = "Desk Lamp"
	boardPopup.openedAt = now.Add(-time.Second)
	boardPopup.dragging = true
	boardPopup.dragKind = popupZoneSliderBri
	boardPopup.dragVal = 15
	boardPopup.mu.Unlock()

	if _, ok := d.tryGPUBoard(s, now, false); !ok {
		t.Fatal("tryGPUBoard popup slider (15%) failed")
	}
	d.dev.Settle()
	popKey15 := d.gpuUI.board.popKey
	if len(d.gpuUI.board.popSliders) < 3 {
		t.Fatalf("expected >= 3 live popup sliders (bri+ct+hue), got %d", len(d.gpuUI.board.popSliders))
	}
	fbPop15, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}

	boardPopup.mu.Lock()
	boardPopup.dragVal = 90
	boardPopup.mu.Unlock()
	if _, ok := d.tryGPUBoard(s, now.Add(16*time.Millisecond), false); !ok {
		t.Fatal("tryGPUBoard popup slider (90%) failed")
	}
	d.dev.Settle()
	if d.gpuUI.board.popKey != popKey15 {
		t.Fatalf("popup slider drag invalidated t4 popKey (%q -> %q), want 0 t4 repaints", popKey15, d.gpuUI.board.popKey)
	}
	fbPop90, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	if changed := countChangedBytes(fbPop15, fbPop90); changed < 300 {
		t.Fatalf("popup slider drag changed only %d pixels (15%% -> 90%%), want >= 300", changed)
	}

	// 3b. Scrolled popup gradient thumb clipping (fxSDFFlagClipY): partially scrolled CT thumb MUST still render!
	boardPopup.mu.Lock()
	boardPopup.scroll = 100
	boardPopup.dragKind = popupZoneSliderCT
	boardPopup.dragVal = 4000
	boardPopup.mu.Unlock()
	if _, ok := d.tryGPUBoard(s, now.Add(32*time.Millisecond), false); !ok {
		t.Fatal("tryGPUBoard scrolled popup (scroll=100) failed")
	}
	d.dev.Settle()
	fbScroll1, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	boardPopup.mu.Lock()
	boardPopup.dragVal = 6000
	boardPopup.mu.Unlock()
	if _, ok := d.tryGPUBoard(s, now.Add(48*time.Millisecond), false); !ok {
		t.Fatal("tryGPUBoard scrolled popup CT move failed")
	}
	d.dev.Settle()
	fbScroll2, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	if changed := countChangedBytes(fbScroll1, fbScroll2); changed < 40 {
		t.Fatalf("scrolled popup CT thumb move changed only %d pixels, want >= 40 (thumb should clip, not vanish)", changed)
	}
	resetBoardPopup()

	// 3c. Local Dashboard vacuum entity opens native More-Info popup when Tessera declines.
	boards.Get().EntitiesStore().Update(hass.LiveEntity{
		ID:    "vacuum.roborock",
		State: "docked",
		Attrs: map[string]any{"friendly_name": "Robo", "fan_speed_list": []any{"quiet", "balanced", "turbo"}, "fan_speed": "balanced"},
	})
	if !d.openBoardPopup("vacuum.roborock", "Robo") {
		t.Fatal("openBoardPopup for Local Dashboard vacuum.roborock returned false, want true")
	}
	if _, ok := d.tryGPUBoard(s, time.Now().Add(time.Second), false); !ok {
		t.Fatal("GPU More-Info popup for vacuum.roborock failed")
	}
	resetBoardPopup()

	// 4. Edit Mode drag ghost: move dragPt across screen; t6 dockKey MUST NOT change while pill visibly moves!
	sEdit := s
	sEdit.drawn.Local = &dashboard.LocalBoard{Doc: doc, ViewPath: "main", Editing: true}
	dragCard := &dashdoc.CardRect{ID: "l1", Type: "light", Section: 0, Index: 0}
	boardEditUI.mu.Lock()
	boardEditUI.dragCard = dragCard
	boardEditUI.dragMoved = true
	boardEditUI.dragPt = image.Pt(180, 140)
	boardEditUI.mu.Unlock()
	t.Cleanup(func() {
		boardEditUI.mu.Lock()
		boardEditUI.dragCard = nil
		boardEditUI.dragMoved = false
		boardEditUI.mu.Unlock()
	})

	if _, ok := d.tryGPUBoard(sEdit, now, false); !ok {
		t.Fatal("tryGPUBoard edit drag (pos 1) failed")
	}
	d.dev.Settle()
	editDockKey1 := d.gpuUI.board.dockKey
	fbDrag1, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}

	boardEditUI.mu.Lock()
	boardEditUI.dragPt = image.Pt(640, 300)
	boardEditUI.mu.Unlock()
	if _, ok := d.tryGPUBoard(sEdit, now.Add(32*time.Millisecond), false); !ok {
		t.Fatal("tryGPUBoard edit drag (pos 2) failed")
	}
	d.dev.Settle()
	if d.gpuUI.board.dockKey != editDockKey1 {
		t.Fatalf("edit drag movement invalidated t6 dockKey (%q -> %q), want 0 t6 repaints", editDockKey1, d.gpuUI.board.dockKey)
	}
	fbDrag2, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(fbDrag1, fbDrag2) {
		t.Fatal("edit drag movement produced identical fb0 pixels; expected floating pill to move")
	}
	if changed := countChangedBytes(fbDrag1, fbDrag2); changed < 400 {
		t.Fatalf("edit drag movement changed only %d pixels, want >= 400", changed)
	}
}
