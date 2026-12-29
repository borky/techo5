//go:build !dot && !spot && !panel && linux

package display

import (
	"errors"
	"fmt"
	"image"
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
	"github.com/HuskerMinion/techo5/echod/internal/hardware/touch"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

// TestGPUBoardSurfaceShaderCompileAndPresent runs the full end-to-end tryGPUBoard pipeline
// (BaseT0 wallpaper + slot 31 fxProgBoardSurface Glass cards sampling t9 + t1 scroll ring +
// t6 pinned dock + Mode B overlays + snapshotLivePageToT3 Drawer freeze) on real Mesa llvmpipe
// with clamped 8 texture units matching Mali-T720.
func TestGPUBoardSurfaceShaderCompileAndPresent(t *testing.T) {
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

	binPath := filepath.Join(t.TempDir(), "techo5-gpu-board-test")
	args := append([]string{"-O2", "-o", binPath, srcPath}, strings.Fields(string(pkgFlags))...)
	args = append(args, "-lm")
	if out, err := exec.Command("cc", args...).CombinedOutput(); err != nil {
		t.Fatalf("compile techo5-gpu.c: %v\n%s", err, out)
	}

	const dw, dh = 960, 480
	fbPath := filepath.Join(t.TempDir(), "fb0")
	if err := os.WriteFile(fbPath, make([]byte, dw*dh*4), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TECHO5_GPU_FB_TEST", "480x960:"+fbPath)
	t.Setenv("TECHO5_GPU_MAX_TEX", "2048")
	t.Setenv("TECHO5_GPU_MAX_UNITS", "8")
	t.Setenv("LIBGL_ALWAYS_SOFTWARE", "1")

	oldRetry := gpu.RetryAfter
	gpu.RetryAfter = 0
	restoreRetryFirst := screen.SetGPURetryFirstForTest(30 * time.Millisecond)
	gpu.Stop(errors.New("reset before board GPU gate"))
	t.Cleanup(func() {
		gpu.Stop(errors.New("board GPU gate cleanup"))
		gpu.SetHelperPath("/usr/local/bin/techo5-gpu")
		gpu.RetryAfter = oldRetry
		restoreRetryFirst()
	})
	gpu.SetHelperPath(binPath)

	sdev, err := screen.NewTestGPUDevice(dw, dh)
	if err != nil {
		t.Skipf("host surfaceless GLES2 unavailable: %v", err)
	}
	defer sdev.Close()

	// Seed a rich Glass local dashboard with docks and live states.
	now := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	catalog := []dashdoc.CatalogEntity{
		{EntityID: "weather.home", Domain: "weather", State: "sunny", FriendlyName: "Home", Attributes: map[string]any{"temperature": 21.0}},
		{EntityID: "light.kitchen", Domain: "light", State: "on", FriendlyName: "Kitchen", AreaName: "Kitchen", Attributes: map[string]any{"brightness": 200.0}},
		{EntityID: "climate.living", Domain: "climate", State: "heat", FriendlyName: "Living", AreaName: "Living", Attributes: map[string]any{"current_temperature": 20.0, "temperature": 22.0}},
	}
	boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "light.kitchen", State: "on", Attrs: map[string]any{"brightness": 200.0}})
	doc, err := dashdoc.FillTemplate(dashdoc.BuiltinTemplates()[1], catalog, dashdoc.FillOptions{Title: "GPU Glass Test", Now: now})
	if err != nil {
		t.Fatal(err)
	}

	r := newRenderer(sdev.Canvas())
	d := &Display{dev: sdev, r: r}
	sc := scene{
		now:      now,
		phase:    "idle",
		showDash: true,
		dashMode: config.DashboardDrawn,
		drawn: dashboard.Drawn{
			Local: &dashboard.LocalBoard{
				Doc:      doc,
				ViewPath: "overview",
			},
			Version: 1,
		},
	}

	if _, ok := d.tryGPUDashboard(sc, now, false); !ok {
		t.Fatal("tryGPUDashboard returned ok=false for Glass local board")
	}
	if d.gpuUI.texOwner[fxSlotPage] != fxOwnerBoard || d.gpuUI.texOwner[fxSlotStrip] != fxOwnerBoard || d.gpuUI.texOwner[fxSlotAux] != fxOwnerBoard {
		t.Fatalf("unexpected owners: t0=%v t1=%v t9=%v", d.gpuUI.texOwner[fxSlotPage], d.gpuUI.texOwner[fxSlotStrip], d.gpuUI.texOwner[fxSlotAux])
	}
	if d.gpuUI.texOwner[fxSlotDrawer] == fxOwnerBoard || d.gpuUI.texOwner[fxSlotDrawerRow] == fxOwnerBoard {
		t.Fatal("board GPU compositor must never evict drawer slots t4/t5")
	}

	// Verify flattenLayerToT3 snapshots the full board (including Set 0 Glass + Set 1 ring + Set 2 dock) for Drawer freeze!
	gen := d.dev.GPUFXGen()
	if _, ok := d.snapshotLivePageToT3(gen, "board"); !ok {
		t.Fatal("snapshotLivePageToT3 failed for local board")
	}

	// Verify non-empty pixels were actually rendered to fb0.
	if err := sdev.Settle(); err != nil {
		t.Fatalf("sdev.Settle: %v", err)
	}
	raw, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatalf("read fb0: %v", err)
	}
	nonZero := 0
	for i := 0; i < len(raw); i += 4 {
		if raw[i] != 0 || raw[i+1] != 0 || raw[i+2] != 0 {
			nonZero++
		}
	}
	if nonZero < dw*dh/2 {
		t.Fatalf("expected rendered Glass board in fb0, got only %d non-black pixels", nonZero)
	}

	readCanvasFB := func() *image.RGBA {
		t.Helper()
		if err := sdev.Settle(); err != nil {
			t.Fatalf("sdev.Settle: %v", err)
		}
		fbRaw, err := os.ReadFile(fbPath)
		if err != nil {
			t.Fatalf("read fb0: %v", err)
		}
		const pw = dh
		out := image.NewRGBA(image.Rect(0, 0, dw, dh))
		for cy := 0; cy < dh; cy++ {
			px := pw - 1 - cy
			for cx := 0; cx < dw; cx++ {
				py := cx
				src := (py*pw + px) * 4
				dst := cy*out.Stride + cx*4
				out.Pix[dst] = fbRaw[src+2]
				out.Pix[dst+1] = fbRaw[src+1]
				out.Pix[dst+2] = fbRaw[src]
				out.Pix[dst+3] = 255
			}
		}
		return out
	}

	// Build a tall (>700 px) multi-card Glass board with thermostat, cover, media, and nav dock
	// and assert CPU-vs-GPU pixel AND touch-zone parity across scroll 0, scroll 300 (past 256px
	// ring tile boundary), top dock, bottom dock, left dock, and unreachable pill + edge handle.
	makeTallBoard := func(tb *testing.T, dockPos string) *dashdoc.Doc {
		tb.Helper()
		cards := []any{
			map[string]any{"type": "heading", "heading": "Living Room"},
			map[string]any{"type": "tile", "entity": "light.kitchen", "name": "Light 1"},
			map[string]any{"type": "thermostat", "entity": "climate.living", "name": "Thermostat"},
			map[string]any{"type": "cover", "entity": "cover.blinds", "name": "Blinds"},
			map[string]any{"type": "mini-media-player", "name": "Speaker"},
			map[string]any{"type": "tile", "entity": "light.kitchen", "name": "Light 4"},
			map[string]any{"type": "tile", "entity": "light.kitchen", "name": "Light 5"},
			map[string]any{"type": "tile", "entity": "light.kitchen", "name": "Light 6"},
			map[string]any{"type": "tile", "entity": "light.kitchen", "name": "Light 7"},
			map[string]any{"type": "tile", "entity": "light.kitchen", "name": "Light 8"},
			map[string]any{"type": "tile", "entity": "light.kitchen", "name": "Light 9"},
			map[string]any{"type": "tile", "entity": "light.kitchen", "name": "Light 10"},
			map[string]any{"type": "tile", "entity": "light.kitchen", "name": "Light 11"},
		}
		docMap := map[string]any{
			"schema": 1,
			"id":     "parity-" + dockPos,
			"path":   "parity-" + dockPos,
			"title":  "Parity " + dockPos,
			"theme":  map[string]any{"id": "glass", "mode": "dark"},
			"docks": []any{
				map[string]any{
					"id":   "nav",
					"edge": dockPos,
					"size": 64,
					"cards": []any{
						map[string]any{
							"type":  "navigation",
							"views": []any{"overview", "rooms"},
						},
					},
				},
			},
			"views": []any{
				map[string]any{
					"path":  "overview",
					"title": "Overview",
					"sections": []any{
						map[string]any{"cards": cards},
					},
				},
			},
		}
		dParsed, err := dashdoc.FromMap(docMap)
		if err != nil {
			tb.Fatalf("FromMap(%s): %v", dockPos, err)
		}
		return dParsed
	}

	boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "climate.living", State: "heat", Attrs: map[string]any{"current_temperature": 20.0, "temperature": 22.0}})
	boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "cover.blinds", State: "open", Attrs: map[string]any{"current_position": 75.0}})

	cases := []struct {
		name        string
		dockPos     string
		scroll      int
		unreachable bool
	}{
		{name: "bottom_scroll0_unreach", dockPos: "bottom", scroll: 0, unreachable: true},
		{name: "bottom_scroll300", dockPos: "bottom", scroll: 300, unreachable: false},
		{name: "top_scroll0", dockPos: "top", scroll: 0, unreachable: false},
		{name: "top_scroll180", dockPos: "top", scroll: 180, unreachable: false},
		{name: "left_scroll0", dockPos: "left", scroll: 0, unreachable: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pDoc := makeTallBoard(t, tc.dockPos)
			boards.Get().Store().Put(pDoc, "", false)
			boards.Get().SetActive(pDoc.Path(), "overview")
			t.Cleanup(func() { _ = boards.Get().Store().Delete(pDoc.ID(), "") })

			// 1. Render CPU reference (including left-edge handle).
			cpuImg := image.NewRGBA(image.Rect(0, 0, dw, dh))
			rCPU := newRenderer(cpuImg)
			rCPU.useFont()
			cpuSc := scene{
				now:        now,
				phase:      "idle",
				showDash:   true,
				dashMode:   config.DashboardDrawn,
				dashScroll: tc.scroll,
				drawn: dashboard.Drawn{
					Local: &dashboard.LocalBoard{
						Doc:         pDoc,
						ViewPath:    "overview",
						Unreachable: tc.unreachable,
					},
					Version: 1,
				},
			}
			planCPU, cpuTiles := rCPU.renderBoard(pDoc, "overview", cpuImg.Rect, boardRenderOpts{
				Scroll:      tc.scroll,
				Now:         now,
				States:      boards.Get().EntitiesStore().Snapshot(),
				Unreachable: tc.unreachable,
			})
			if maxScr := max(planCPU.ContentH-planCPU.ContentRect.Dy(), 0); tc.scroll > maxScr {
				t.Fatalf("%s: test fixture too short for scroll=%d (maxScroll=%d, ContentH=%d)", tc.name, tc.scroll, maxScr, planCPU.ContentH)
			}
			rCPU.dashHandle(cpuSc)

			// 2. Render GPU frame (snap immediately with openingDash=true so scroll matches tc.scroll).
			if _, ok := d.tryGPUDashboard(cpuSc, now, true); !ok {
				t.Fatalf("tryGPUDashboard(%s) returned false", tc.name)
			}
			// Verify tight t6 dock texture packing (must not allocate a full-screen dw x dh texture).
			if (tc.dockPos == "bottom" || tc.dockPos == "top") && d.gpuUI.board.dockTexH >= dh/2 {
				t.Fatalf("%s: expected tight t6 dock height < %d, got %dx%d", tc.name, dh/2, d.gpuUI.board.dockTexW, d.gpuUI.board.dockTexH)
			}
			if tc.dockPos == "left" && d.gpuUI.board.dockTexW >= dw/2 {
				t.Fatalf("%s: expected tight t6 left dock width < %d, got %dx%d", tc.name, dw/2, d.gpuUI.board.dockTexW, d.gpuUI.board.dockTexH)
			}
			gpuImg := readCanvasFB()
			r.zmu.Lock()
			gpuTiles := append([]dashTile(nil), r.dashTiles...)
			r.zmu.Unlock()

			// 3. Exact touch-zone parity (including thermostat +/-, cover open/stop/close, media, nav pills).
			if len(gpuTiles) != len(cpuTiles) {
				t.Fatalf("%s: touch zone count mismatch: gpu=%d cpu=%d", tc.name, len(gpuTiles), len(cpuTiles))
			}
			for i := range cpuTiles {
				if gpuTiles[i].r != cpuTiles[i].r {
					t.Fatalf("%s: tile[%d] rect mismatch: gpu=%v cpu=%v", tc.name, i, gpuTiles[i].r, cpuTiles[i].r)
				}
			}

			// 4. Pixel parity across the entire framebuffer (catches shifted tiles, squashed left docks, missing pills/handles).
			var sumAbs uint64
			var diffPx int
			for i := 0; i < len(cpuImg.Pix); i += 4 {
				dr := absInt(int(cpuImg.Pix[i]) - int(gpuImg.Pix[i]))
				dg := absInt(int(cpuImg.Pix[i+1]) - int(gpuImg.Pix[i+1]))
				db := absInt(int(cpuImg.Pix[i+2]) - int(gpuImg.Pix[i+2]))
				sumAbs += uint64(dr + dg + db)
				if dr > 40 || dg > 40 || db > 40 {
					diffPx++
				}
			}
			meanChanDiff := float64(sumAbs) / float64(dw*dh*3)
			badPct := float64(diffPx) * 100 / float64(dw*dh)
			if meanChanDiff > 10.0 || badPct > 5.0 {
				t.Fatalf("%s: CPU vs GPU pixel mismatch: meanChanDiff=%.2f badPx(>40)=%.2f%%", tc.name, meanChanDiff, badPct)
			}

			// 5. Verify baseTop is a valid 0..255 brightness (never screen height 480/800).
			if d.gpuUI.board.bgTop > 255 || d.gpuUI.board.dockTop > 255 {
				t.Fatalf("%s: invalid brightness > 255: bgTop=%d dockTop=%d", tc.name, d.gpuUI.board.bgTop, d.gpuUI.board.dockTop)
			}

			// 6. On the first case, verify transient info toasts render visibly on the GPU path!
			if tc.name == "bottom_scroll0_unreach" {
				setBoardEditToast("Front Door · Locked", 5*time.Second)
				defer setBoardEditToast("", 0)
				if _, ok := d.tryGPUDashboard(cpuSc, time.Now(), true); !ok {
					t.Fatalf("tryGPUDashboard with toast returned false")
				}
				gpuToastImg := readCanvasFB()
				toastDiff := 0
				for i := 0; i < len(gpuImg.Pix); i += 4 {
					if absInt(int(gpuImg.Pix[i])-int(gpuToastImg.Pix[i])) > 20 ||
						absInt(int(gpuImg.Pix[i+1])-int(gpuToastImg.Pix[i+1])) > 20 ||
						absInt(int(gpuImg.Pix[i+2])-int(gpuToastImg.Pix[i+2])) > 20 {
						toastDiff++
					}
				}
				if toastDiff < 200 {
					t.Fatalf("GPU toast did not render visibly: changed=%d px, want >=200", toastDiff)
				}
			}
			_ = fmt.Sprint
		})
	}

	t.Run("popup_edit_pertile_idle_climate", func(t *testing.T) {
		raw := []byte(`{
			"schema": 1,
			"id": "perf-guard",
			"title": "Perf Guard",
			"path": "perf-guard",
			"theme": {"id": "glass", "mode": "dark"},
			"docks": [{"id": "nav", "edge": "bottom", "size": 60, "cards": [
				{"type": "navigation", "items": [{"label": "Main", "path": "main"}]}
			]}],
			"views": [{"path": "main", "title": "Main", "sections": [{
				"id": "s1",
				"cards": [
					{"type": "light", "entity": "light.top_lamp", "name": "Top Lamp"},
					{"type": "tile", "entity": "switch.mid1", "name": "Mid 1"},
					{"type": "tile", "entity": "switch.mid2", "name": "Mid 2"},
					{"type": "tile", "entity": "switch.mid3", "name": "Mid 3"},
					{"type": "tile", "entity": "switch.mid4", "name": "Mid 4"},
					{"type": "tile", "entity": "switch.mid5", "name": "Mid 5"},
					{"type": "tile", "entity": "switch.mid6", "name": "Mid 6"},
					{"type": "tile", "entity": "switch.mid7", "name": "Mid 7"},
					{"type": "tile", "entity": "switch.mid8", "name": "Mid 8"},
					{"type": "tile", "entity": "switch.mid9", "name": "Mid 9"},
					{"type": "tile", "entity": "switch.mid10", "name": "Mid 10"},
					{"type": "tile", "entity": "switch.bot_plug", "name": "Bottom Plug"}
				]
			}]}]
		}`)
		pDoc, err := dashdoc.Parse(raw)
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		boards.Get().Store().Put(pDoc, "", false)
		boards.Get().SetActive(pDoc.Path(), "main")
		t.Cleanup(func() {
			resetBoardPopup()
			_ = boards.Get().Store().Delete(pDoc.ID(), "")
		})
		boards.Get().EntitiesStore().Update(hass.LiveEntity{
			ID: "light.top_lamp", State: "on",
			Attrs: map[string]any{"friendly_name": "Top Lamp", "brightness": float64(200), "supported_color_modes": []any{"rgb"}},
		})
		boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "switch.bot_plug", State: "off", Attrs: map[string]any{"friendly_name": "Bottom Plug"}})

		// 1. Live GPU board + Smart idle sleep (must sleep to next minute, NOT 1 Hz!).
		idleNow := time.Date(2026, 12, 28, 10, 15, 10, 0, time.UTC)
		sc := scene{
			now:      idleNow,
			phase:    "idle",
			showDash: true,
			dashMode: config.DashboardDrawn,
			drawn: dashboard.Drawn{
				Local:   &dashboard.LocalBoard{Doc: pDoc, ViewPath: "main"},
				Version: 1,
			},
		}
		next, ok := d.tryGPUDashboard(sc, idleNow, true)
		if !ok {
			t.Fatal("tryGPUDashboard live board returned false")
		}
		if next < 30*time.Second {
			t.Fatalf("idle GPU board woke too early (%v); expected minute-boundary sleep (~50s)", next)
		}
		baseImg := readCanvasFB()

		// 2. Per-tile entity hashing + dock isolation: updating switch.bot_plug MUST NOT dirty tile 0 or docks!
		th := resolveBoardTheme(pDoc.Theme(), nil, true)
		_, blurred := getBoardBackdrop(dw, dh, th)
		states1 := boards.Get().EntitiesStore().Snapshot()
		plan := layoutBoard(pDoc, "main", image.Rect(0, 0, dw, dh), th, blurred, states1, false, false, idleNow)
		botCard := plan.ScrollCards[len(plan.ScrollCards)-1]
		botTileK := botCard.Rect.Min.Y / 256
		if botTileK < 1 {
			t.Fatalf("expected bottom card past tile 0, got rect=%v", botCard.Rect)
		}
		botY0, botY1 := botTileK*256, (botTileK+1)*256
		styleKey := boardStyleKey(sc.drawn.Local, plan, th, th.backdropKey(dw, dh), r.font, r.fontGen, r.textSize, false)
		t0Before := hashBoardTile(styleKey, plan, states1, 1, dashAdjusting{}, dashdoc.Selection{}, false, idleNow, 0, 0, 256)
		tLastBefore := hashBoardTile(styleKey, plan, states1, 1, dashAdjusting{}, dashdoc.Selection{}, false, idleNow, botTileK, botY0, botY1)
		dockBefore := hashBoardDocksKey(styleKey, plan, states1, 1, dashAdjusting{}, dashdoc.Selection{}, false, 0, nil, image.Point{}, false, idleNow, dw, dh)

		boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "switch.bot_plug", State: "on", Attrs: map[string]any{"friendly_name": "Bottom Plug"}})
		states2 := boards.Get().EntitiesStore().Snapshot()
		plan2 := layoutBoard(pDoc, "main", image.Rect(0, 0, dw, dh), th, blurred, states2, false, false, idleNow)
		t0After := hashBoardTile(styleKey, plan2, states2, 2, dashAdjusting{}, dashdoc.Selection{}, false, idleNow, 0, 0, 256)
		tLastAfter := hashBoardTile(styleKey, plan2, states2, 2, dashAdjusting{}, dashdoc.Selection{}, false, idleNow, botTileK, botY0, botY1)
		dockAfter := hashBoardDocksKey(styleKey, plan2, states2, 2, dashAdjusting{}, dashdoc.Selection{}, false, 0, nil, image.Point{}, false, idleNow, dw, dh)
		if t0After != t0Before {
			t.Fatalf("unrelated bottom entity update dirtied tile 0 hash")
		}
		if tLastAfter == tLastBefore {
			t.Fatalf("bottom entity update failed to dirty bottom tile hash")
		}
		if dockAfter != dockBefore {
			t.Fatalf("scrollable card entity update dirtied pinned dock hash")
		}

		// 3. GPU More-Info Popup: renders on GPU across ENTIRE open (0.1 ms!) -> hold -> close
		// (including the last 14 ms window 126..139 ms where p<=0.01!), caches t4 across entrance,
		// preserves HA unreachable pill (S3), and releases t4 cleanly on close.
		scUnreach := sc
		scUnreach.drawn.Local = &dashboard.LocalBoard{Doc: pDoc, ViewPath: "main", Unreachable: true}
		d.openBoardPopup("light.top_lamp", "Top Lamp")
		boardPopup.mu.Lock()
		openedAt := boardPopup.openedAt
		boardPopup.mu.Unlock()
		// M1 open frame 0 (0.1 ms after open): MUST NOT drop to CPU!
		if _, ok := d.tryGPUDashboard(scUnreach, openedAt.Add(100*time.Microsecond), false); !ok {
			t.Fatal("M1: GPU popup dropped to CPU on frame 0 (0.1 ms after open)")
		}
		popNow := openedAt.Add(40 * time.Millisecond)
		popNext, ok := d.tryGPUDashboard(scUnreach, popNow, false)
		if !ok {
			t.Fatal("GPU More-Info Popup fell back to CPU")
		}
		if popNext > 25*time.Millisecond {
			t.Fatalf("animating GPU popup paced too slowly: %v", popNext)
		}
		if d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerBoard {
			t.Fatalf("GPU popup did not own t4 (fxSlotDrawer): owner=%v", d.gpuUI.texOwner[fxSlotDrawer])
		}
		firstPopKey := d.gpuUI.board.popKey
		popImg := readCanvasFB()
		diffPx := 0
		for i := 0; i < len(baseImg.Pix); i += 4 {
			if absInt(int(baseImg.Pix[i])-int(popImg.Pix[i])) > 20 ||
				absInt(int(baseImg.Pix[i+1])-int(popImg.Pix[i+1])) > 20 ||
				absInt(int(baseImg.Pix[i+2])-int(popImg.Pix[i+2])) > 20 {
				diffPx++
			}
		}
		if diffPx < 5000 {
			t.Fatalf("GPU popup did not render visibly over board: changed=%d px", diffPx)
		}
		// Next entrance animation frame (32 ms later) MUST reuse cached t4 key without repainting foreground!
		if _, ok := d.tryGPUDashboard(scUnreach, popNow.Add(32*time.Millisecond), false); !ok {
			t.Fatal("GPU popup frame 2 fell back to CPU")
		}
		if d.gpuUI.board.popKey != firstPopKey {
			t.Fatalf("GPU popup invalidated t4 foreground cache mid-entrance animation")
		}
		boardPopup.mu.Lock()
		zoneCount := len(boardPopup.zones)
		boardPopup.mu.Unlock()
		if zoneCount < 3 {
			t.Fatalf("GPU popup published too few touch zones: %d", zoneCount)
		}
		// M1 close animation tail: drive real closeBoardPopup() across 120..145 ms — ZERO CPU fallbacks!
		d.closeBoardPopup()
		boardPopup.mu.Lock()
		closedAt := boardPopup.closedAt
		boardPopup.mu.Unlock()
		for _, off := range []time.Duration{
			120 * time.Millisecond, 126 * time.Millisecond, 130 * time.Millisecond,
			135 * time.Millisecond, 139 * time.Millisecond, 145 * time.Millisecond,
		} {
			if _, ok := d.tryGPUDashboard(sc, closedAt.Add(off), false); !ok {
				t.Fatalf("M1: GPU popup dropped to CPU during close at +%v", off)
			}
		}
		if d.gpuUI.texOwner[fxSlotDrawer] == fxOwnerBoard {
			t.Fatal("t4 popup cache was not released after popup closed")
		}

		// 4. GPU Climate Sheet over Local Board: snapshotLivePageToT3("board") succeeds!
		climSc := sc
		climSc.dashClimate = &climateView{
			now: dashboard.ClimateNow{Entity: "climate.living", Name: "Living", State: "heat", HasCurrent: true, Current: 21, HasTarget: true, Target: 22, Modes: []string{"off", "heat"}},
		}
		if _, ok := d.tryGPUControls(climSc, closedAt.Add(2*time.Second)); !ok {
			t.Fatal("native climate sheet over Local Dashboard fell back to CPU")
		}

		// 5. GPU Edit Mode + S2 edit toast placement above bottom edit bar.
		sess, err := boards.Get().StartEdit(pDoc.ID())
		if err != nil {
			t.Fatalf("StartEdit: %v", err)
		}
		defer func() { _ = boards.Get().DiscardEdit() }()
		editSc := sc
		editSc.drawn.Local = &dashboard.LocalBoard{Doc: sess.Doc(), ViewPath: "main", Editing: true, Session: sess}
		if _, ok := d.tryGPUDashboard(editSc, closedAt.Add(3*time.Second), false); !ok {
			t.Fatal("GPU Edit Mode fell back to CPU")
		}
		if d.gpuUI.texOwner[fxSlotModal] != fxOwnerBoard {
			t.Fatalf("GPU Edit Mode did not upload t6 edit overlay: owner=%v", d.gpuUI.texOwner[fxSlotModal])
		}
		editNoToast := readCanvasFB()
		setBoardEditToast("Card moved", 5*time.Second)
		if _, ok := d.tryGPUDashboard(editSc, time.Now(), false); !ok {
			setBoardEditToast("", 0)
			t.Fatal("GPU Edit Mode with toast fell back to CPU")
		}
		editWithToast := readCanvasFB()
		setBoardEditToast("", 0)
		// S2: Bottom 52 px (edit bar) MUST remain untouched while toast renders cleanly above it.
		barDiff, aboveDiff := 0, 0
		for y := dh - 52; y < dh; y++ {
			for x := 0; x < dw; x++ {
				o := editNoToast.PixOffset(x, y)
				if absInt(int(editNoToast.Pix[o])-int(editWithToast.Pix[o])) > 18 {
					barDiff++
				}
			}
		}
		for y := dh - 150; y < dh-56; y++ {
			for x := 0; x < dw; x++ {
				o := editNoToast.PixOffset(x, y)
				if absInt(int(editNoToast.Pix[o])-int(editWithToast.Pix[o])) > 18 {
					aboveDiff++
				}
			}
		}
		if barDiff > 40 || aboveDiff < 100 {
			t.Fatalf("S2: edit toast overlapped bottom bar or failed to draw above it: barDiff=%d aboveDiff=%d", barDiff, aboveDiff)
		}

		// 6. M2 (direct-only WLED repaint) + S1 (clock-weather temperature_sensor) + M3 (conditional shift at constant height).
		rawM := []byte(`{
			"schema": 1,
			"id": "m2-m3-s1",
			"title": "M2 M3 S1",
			"path": "m2-m3-s1",
			"theme": {"id": "glass", "mode": "dark"},
			"views": [{"path": "main", "title": "Main", "columns": 2, "sections": [
				{"id": "left", "column": 1, "cards": [
					{"type": "light", "name": "Direct Strip", "direct": {"protocol": "wled", "url": "http://192.168.1.50", "kind": "light"}},
					{"type": "clock-weather", "entity": "weather.home", "temperature_sensor": "sensor.outdoor_t"},
					{"type": "tile", "entity": "switch.mid1"},
					{"type": "tile", "entity": "switch.mid2"}
				]},
				{"id": "right", "column": 2, "cards": [
					{"type": "heading", "heading": "Conditional", "visibility": [{"condition": "state", "entity": "input_boolean.cond_hdr", "state": "on"}]},
					{"type": "light", "entity": "light.shift_lamp", "name": "Shifted Lamp"}
				]}
			]}]
		}`)
		mDoc, err := dashdoc.Parse(rawM)
		if err != nil {
			t.Fatalf("Parse m2-m3-s1: %v", err)
		}
		boards.Get().Store().Put(mDoc, "", false)
		t.Cleanup(func() { _ = boards.Get().Store().Delete(mDoc.ID(), "") })
		var directEID string
		for eid := range mDoc.DirectDevices() {
			directEID = eid
		}
		if directEID == "" {
			t.Fatal("expected virtual direct entity ID")
		}
		boards.Get().EntitiesStore().UpdateDirect(boards.EntityRecord{
			EntityID: directEID, State: "on",
			Attributes: map[string]any{"friendly_name": "Direct Strip", "brightness": float64(50)},
		})
		boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "sensor.outdoor_t", State: "12.0", Attrs: map[string]any{"unit_of_measurement": "°C"}})
		boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "input_boolean.cond_hdr", State: "on"})
		boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "light.shift_lamp", State: "on", Attrs: map[string]any{"brightness": float64(180)}})

		mSc := scene{
			now:      idleNow,
			phase:    "idle",
			showDash: true,
			dashMode: config.DashboardDrawn,
			drawn:    dashboard.Drawn{Local: &dashboard.LocalBoard{Doc: mDoc, ViewPath: "main"}, Version: 1},
		}
		if _, ok := d.tryGPUDashboard(mSc, idleNow, true); !ok {
			t.Fatal("m2-m3-s1 GPU render failed")
		}
		mImg1 := readCanvasFB()

		// M2: update direct-only WLED brightness 50 -> 240 MUST repaint GPU pixels!
		boards.Get().EntitiesStore().UpdateDirect(boards.EntityRecord{
			EntityID: directEID, State: "on",
			Attributes: map[string]any{"friendly_name": "Direct Strip", "brightness": float64(240)},
		})
		mSc.drawn.Version++
		if _, ok := d.tryGPUDashboard(mSc, idleNow, false); !ok {
			t.Fatal("m2 GPU render after brightness change failed")
		}
		mImg2 := readCanvasFB()
		m2Diff := 0
		for i := 0; i < len(mImg1.Pix); i += 4 {
			if absInt(int(mImg1.Pix[i])-int(mImg2.Pix[i])) > 18 || absInt(int(mImg1.Pix[i+1])-int(mImg2.Pix[i+1])) > 18 {
				m2Diff++
			}
		}
		if m2Diff < 300 {
			t.Fatalf("M2: direct-only WLED brightness update did not repaint GPU: diff=%d px", m2Diff)
		}

		// S1: update clock-weather temperature_sensor MUST dirty its tile hash!
		stA := boards.Get().EntitiesStore().Snapshot()
		pA := layoutBoard(mDoc, "main", image.Rect(0, 0, dw, dh), th, blurred, stA, false, false, idleNow)
		skM := boardStyleKey(mSc.drawn.Local, pA, th, th.backdropKey(dw, dh), r.font, r.fontGen, r.textSize, false)
		hTempBefore := hashBoardTile(skM, pA, stA, 2, dashAdjusting{}, dashdoc.Selection{}, false, idleNow, 0, 0, 480)
		boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "sensor.outdoor_t", State: "19.5", Attrs: map[string]any{"unit_of_measurement": "°C"}})
		stB := boards.Get().EntitiesStore().Snapshot()
		pB := layoutBoard(mDoc, "main", image.Rect(0, 0, dw, dh), th, blurred, stB, false, false, idleNow)
		hTempAfter := hashBoardTile(skM, pB, stB, 3, dashAdjusting{}, dashdoc.Selection{}, false, idleNow, 0, 0, 480)
		if hTempAfter == hTempBefore {
			t.Fatal("S1: clock-weather temperature_sensor update did not invalidate tile hash")
		}

		// M3: hide conditional heading in shorter column 2 (ContentH stays constant!) -> hash ONLY a
		// lower band containing the shifted card (strictly below the hidden heading) so the test
		// genuinely guards c.Rect hashing!
		var shiftY0, shiftY1 int
		for _, c := range pB.ScrollCards {
			if c.Type == "light" && strAny(c.Raw, "entity") == "light.shift_lamp" {
				shiftY0, shiftY1 = c.Rect.Min.Y, c.Rect.Max.Y
			}
		}
		if shiftY0 <= 0 {
			t.Fatal("M3: light.shift_lamp not found in layout")
		}
		// Ensure band starts strictly below the conditional heading so removing c.Rect breaks this check.
		hShiftBefore := hashBoardTile(skM, pB, stB, 3, dashAdjusting{}, dashdoc.Selection{}, false, idleNow, 1, shiftY0+2, shiftY1+20)
		boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "input_boolean.cond_hdr", State: "off"})
		stC := boards.Get().EntitiesStore().Snapshot()
		pC := layoutBoard(mDoc, "main", image.Rect(0, 0, dw, dh), th, blurred, stC, false, false, idleNow)
		hShiftAfter := hashBoardTile(skM, pC, stC, 4, dashAdjusting{}, dashdoc.Selection{}, false, idleNow, 1, shiftY0+2, shiftY1+20)
		if hShiftAfter == hShiftBefore {
			t.Fatal("M3: conditional card shift at constant ContentH did not invalidate tile hash")
		}

		// 7. Fast CPU blurQuarterRes allocation guardrail (must stay <= 8 allocs, zero 8.8 MB temp buffer).
		// Take min across 3 runs so an unrelated background flush goroutine cannot flake AllocsPerRun.
		bg := image.NewRGBA(image.Rect(0, 0, 1280, 800))
		renderBoardWallpaper(bg, th)
		bestAllocs := testing.AllocsPerRun(1, func() { _ = blurQuarterRes(bg, 13) })
		for range 2 {
			if a := testing.AllocsPerRun(1, func() { _ = blurQuarterRes(bg, 13) }); a < bestAllocs {
				bestAllocs = a
			}
		}
		if bestAllocs > 8 {
			t.Fatalf("blurQuarterRes allocated %v objects, want <=8", bestAllocs)
		}

		// 8. Regression: leaving an add-on page directly onto a GPU-rendered Local Dashboard MUST
		// clear stale r.addon.pageAt/cardAt/faceAt (and deck/video/yt/camera zones) so Display.gesture
		// never hijacks dashboard taps/swipes into addonGesture.
		r.zmu.Lock()
		r.addon.pageAt.id = "techo5-browser"
		r.addon.pageAt.held = false
		r.addon.cardAt.id = "weather-card"
		r.addon.faceAt.id = "clock-face"
		r.deckZones = []image.Rectangle{image.Rect(0, 0, 50, 50)}
		r.deckClose = image.Rect(0, 0, 40, 40)
		r.videoZones = []videoZone{{r: image.Rect(0, 0, 50, 50)}}
		r.ytZones = ytAppZones{zones: []ytZone{{r: image.Rect(0, 0, 40, 40), kind: "close"}}}
		r.zmu.Unlock()
		r.drawnSound = image.Rect(0, 0, 40, 40)
		r.publishCameraTaps()
		d.gpuUI.cam.ovKey = "cam-ov-1"
		d.gpuUI.cam.nv12OverKey = "cam-nv12-1"
		if !d.addonPageShowing() {
			t.Fatal("expected seeded addon.pageAt.id to report addonPageShowing=true")
		}
		if _, ok := d.tryGPUUI(mSc, idleNow); !ok {
			t.Fatal("tryGPUUI on Local Dashboard failed")
		}
		if d.gpuUI.cam.ovKey != "" || d.gpuUI.cam.nv12OverKey != "" {
			t.Fatalf("tryGPUUI left stale camera overlay keys set: ov=%q nv12=%q", d.gpuUI.cam.ovKey, d.gpuUI.cam.nv12OverKey)
		}
		if d.addonPageShowing() {
			t.Fatal("tryGPUUI left stale addon.pageAt.id set after leaving add-on page for Local Dashboard")
		}
		r.zmu.Lock()
		stale := r.addon.cardAt.id != "" || r.addon.faceAt.id != "" || len(r.deckZones) != 0 ||
			!r.deckClose.Empty() || len(r.videoZones) != 0 || len(r.ytZones.zones) != 0
		r.zmu.Unlock()
		if stale {
			t.Fatal("tryGPUUI left stale non-overlay page zones set")
		}
		if r.cameraSoundTapped(image.Pt(10, 10)) {
			t.Fatal("tryGPUUI left stale camera sound tap zone set")
		}
		useConfig(t, filepath.Join(t.TempDir(), "state.json"))
		if err := config.Set().Dashboard().Mode(config.DashboardDrawn); err != nil {
			t.Fatal(err)
		}
		if err := config.Set().Dashboard().Path("local:" + mDoc.Path()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			dashboard.Get().ClearOverride()
			dashboard.Get().CloseDrawn()
			_ = config.Set().Dashboard().Mode(config.DashboardOff)
		})
		d.on, d.dash, d.dashShowing = true, true, true
		d.gesture(touch.Gesture{Kind: touch.Tap, X: r.s(8), Y: dh / 2})
		if d.dash {
			t.Fatal("tap on dashboard handle after leaving add-on page did not close Local Dashboard")
		}

		// 9. TECHO5 Theme & TECHO5 Glass GPU live theme switching (Walnut -> Ocean -> Paper):
		// verify GPU t0/t9/t1/t6 caches invalidate cleanly on dark->dark and dark->light switches
		// and match CPU pixels closely.
		if err := config.Set().Screen().Themes("Walnut", "Paper", ""); err != nil {
			t.Fatal(err)
		}
		tDoc, err := dashdoc.ApplySetting(doc, dashdoc.Selection{Kind: "dashboard"}, "theme.id", "techo5-glass")
		if err != nil {
			t.Fatal(err)
		}
		tSc := scene{
			now:      idleNow,
			phase:    "idle",
			showDash: true,
			dashMode: config.DashboardDrawn,
			drawn:    dashboard.Drawn{Local: &dashboard.LocalBoard{Doc: tDoc, ViewPath: "overview"}, Version: 1},
		}
		if _, ok := d.tryGPUDashboard(tSc, idleNow, true); !ok {
			t.Fatal("techo5-glass Walnut GPU render failed")
		}
		imgWalnut := readCanvasFB()
		if err := config.Set().Screen().Theme("Ocean"); err != nil {
			t.Fatal(err)
		}
		if _, ok := d.tryGPUDashboard(tSc, idleNow, false); !ok {
			t.Fatal("techo5-glass Ocean GPU render failed")
		}
		imgOcean := readCanvasFB()
		themeDiff := 0
		for i := 0; i < len(imgWalnut.Pix); i += 4 {
			if absInt(int(imgWalnut.Pix[i])-int(imgOcean.Pix[i])) > 12 || absInt(int(imgWalnut.Pix[i+2])-int(imgOcean.Pix[i+2])) > 12 {
				themeDiff++
			}
		}
		if themeDiff < dw*dh/2 {
			t.Fatalf("GPU techo5-glass did not repaint on Walnut->Ocean switch: diff=%d px", themeDiff)
		}
		// Verify GPU vs CPU parity on Paper (light) techo5-glass!
		if err := config.Set().Screen().ThemeMode(config.ThemeModeLight); err != nil {
			t.Fatal(err)
		}
		if _, ok := d.tryGPUDashboard(tSc, idleNow, false); !ok {
			t.Fatal("techo5-glass Paper GPU render failed")
		}
		imgPaperGPU := readCanvasFB()
		cpuPaper := image.NewRGBA(image.Rect(0, 0, dw, dh))
		rPaper := newRenderer(cpuPaper)
		rPaper.useFont()
		rPaper.renderBoard(tDoc, "overview", cpuPaper.Rect, boardRenderOpts{
			Now:    idleNow,
			States: boards.Get().EntitiesStore().Snapshot(),
		})
		rPaper.dashHandle(tSc)
		badPaper := 0
		for i := 0; i < len(cpuPaper.Pix); i += 4 {
			dr := absInt(int(cpuPaper.Pix[i]) - int(imgPaperGPU.Pix[i]))
			dg := absInt(int(cpuPaper.Pix[i+1]) - int(imgPaperGPU.Pix[i+1]))
			db := absInt(int(cpuPaper.Pix[i+2]) - int(imgPaperGPU.Pix[i+2]))
			if max(dr, max(dg, db)) > 26 {
				badPaper++
			}
		}
		if pct := float64(badPaper) * 100 / float64(dw*dh); pct > 4.0 {
			t.Fatalf("techo5-glass Paper GPU vs CPU parity diff=%.2f%% (want <=4%%)", pct)
		}

		// 10. Regression (Astra Must-Fix #1): switching Walnut -> Ocean -> Paper while More-Info
		// popup is OPEN on GPU MUST refresh the frozen blurred board backdrop to Paper (not retain
		// Walnut's dark frozen snapshot!).
		if err := config.Set().Screen().Themes("Walnut", "Paper", ""); err != nil {
			t.Fatal(err)
		}
		if _, ok := d.tryGPUDashboard(tSc, idleNow, true); !ok {
			t.Fatal("pre-popup Walnut GPU render failed")
		}
		d.openBoardPopup("light.kitchen", "Kitchen")
		popSettled := time.Now().Add(boardPopupOpenDur + 50*time.Millisecond)
		tSc.now = popSettled
		if _, ok := d.tryGPUDashboard(tSc, popSettled, false); !ok {
			t.Fatal("Walnut GPU popup render failed")
		}
		if err := config.Set().Screen().Theme("Ocean"); err != nil {
			t.Fatal(err)
		}
		if _, ok := d.tryGPUDashboard(tSc, popSettled, false); !ok {
			t.Fatal("Ocean GPU popup render (live theme switch) failed")
		}
		if err := config.Set().Screen().ThemeMode(config.ThemeModeLight); err != nil {
			t.Fatal(err)
		}
		if _, ok := d.tryGPUDashboard(tSc, popSettled, false); !ok {
			t.Fatal("Paper GPU popup render (live theme switch) failed")
		}
		imgSwitchedPop := readCanvasFB()
		// Compare against a freshly opened Paper GPU popup!
		resetBoardPopup()
		if _, ok := d.tryGPUDashboard(tSc, popSettled, true); !ok {
			t.Fatal("fresh Paper GPU board render failed")
		}
		d.openBoardPopup("light.kitchen", "Kitchen")
		popFreshSettled := time.Now().Add(boardPopupOpenDur + 50*time.Millisecond)
		tSc.now = popFreshSettled
		if _, ok := d.tryGPUDashboard(tSc, popFreshSettled, false); !ok {
			t.Fatal("fresh Paper GPU popup render failed")
		}
		imgFreshPop := readCanvasFB()
		resetBoardPopup()
		popBad := 0
		for i := 0; i < len(imgSwitchedPop.Pix); i += 4 {
			dr := absInt(int(imgSwitchedPop.Pix[i]) - int(imgFreshPop.Pix[i]))
			dg := absInt(int(imgSwitchedPop.Pix[i+1]) - int(imgFreshPop.Pix[i+1]))
			db := absInt(int(imgSwitchedPop.Pix[i+2]) - int(imgFreshPop.Pix[i+2]))
			if max(dr, max(dg, db)) > 16 {
				popBad++
			}
		}
		if pct := float64(popBad) * 100 / float64(dw*dh); pct > 1.0 {
			t.Fatalf("GPU popup backdrop stale after Walnut->Ocean->Paper switch: diff=%.2f%% (want <=1%%)", pct)
		}

		// 11. Regression: Glass card shadows & specular bevel rims MUST remain stable across
		// repeated frames (no dynamic qualityTier downshift/upshift toggling shadows on/off).
		if err := config.Set().Screen().Themes("Ocean", "Paper", ""); err != nil {
			t.Fatal(err)
		}
		if err := config.Set().Screen().ThemeMode(""); err != nil {
			t.Fatal(err)
		}
		tSc.now = idleNow
		if _, ok := d.tryGPUDashboard(tSc, idleNow, true); !ok {
			t.Fatal("glass stability frame 0 failed")
		}
		refGlass := readCanvasFB()
		for frame := 1; frame <= 8; frame++ {
			if _, ok := d.tryGPUDashboard(tSc, idleNow, false); !ok {
				t.Fatalf("glass stability frame %d failed", frame)
			}
			curGlass := readCanvasFB()
			diffPx := 0
			for i := 0; i < len(refGlass.Pix); i += 4 {
				if refGlass.Pix[i] != curGlass.Pix[i] || refGlass.Pix[i+1] != curGlass.Pix[i+1] || refGlass.Pix[i+2] != curGlass.Pix[i+2] {
					diffPx++
				}
			}
			if diffPx != 0 {
				t.Fatalf("glass frame %d drifted from frame 0 by %d pixels (shadows/bevels must not toggle)", frame, diffPx)
			}
		}
	})
}
