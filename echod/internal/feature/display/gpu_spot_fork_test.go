//go:build spot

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
	"github.com/HuskerMinion/techo5/echod/internal/feature/alarm"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/screen"
)

func TestGPUSpotPrivacyAndSafetyGuards(t *testing.T) {
	baseCue := roundScene{now: time.Now(), phase: "idle", cue: "listening"}
	if gpuSpotCueBlocked(baseCue) {
		t.Fatal("clean Spot listening cue should not be blocked")
	}
	for name, mod := range map[string]func(roundScene) roundScene{
		"cameraLive":  func(s roundScene) roundScene { s.cameraLive = true; return s },
		"listening":   func(s roundScene) roundScene { s.listening = true; return s },
		"muted":       func(s roundScene) roundScene { s.muted = true; return s },
		"notifyPulse": func(s roundScene) roundScene { s.notifyPulse = 0.5; return s },
		"call":        func(s roundScene) roundScene { s.call.Phase = phone.Talking; return s },
		"pin":         func(s roundScene) roundScene { s.pin.open = true; return s },
		"setup":       func(s roundScene) roundScene { s.setupAsking = true; return s },
	} {
		if !gpuSpotCueBlocked(mod(baseCue)) {
			t.Errorf("Spot cue not blocked by %s", name)
		}
	}

	baseTurn := roundScene{now: time.Now(), phase: "listening", eq: &eqView{style: "wave", wave: true}}
	if gpuSpotTurnBlocked(baseTurn) {
		t.Fatal("clean Spot wave turn should not be blocked")
	}
	for name, mod := range map[string]func(roundScene) roundScene{
		"cameraLive":   func(s roundScene) roundScene { s.cameraLive = true; return s },
		"listening":    func(s roundScene) roundScene { s.listening = true; return s },
		"muted":        func(s roundScene) roundScene { s.muted = true; return s },
		"notification": func(s roundScene) roundScene { s.showNotification = true; return s },
		"call":         func(s roundScene) roundScene { s.call.Phase = phone.Ringing; return s },
	} {
		if !gpuSpotTurnBlocked(mod(baseTurn)) {
			t.Errorf("Spot turn not blocked by %s", name)
		}
	}

	baseSheet := roundScene{now: time.Now(), phase: "idle", sheetOpen: true}
	if gpuSpotSheetBlocked(baseSheet) {
		t.Fatal("clean Spot settings card should not be blocked")
	}
	for name, mod := range map[string]func(roundScene) roundScene{
		"cameraLive":  func(s roundScene) roundScene { s.cameraLive = true; return s },
		"listening":   func(s roundScene) roundScene { s.listening = true; return s },
		"muted":       func(s roundScene) roundScene { s.muted = true; return s },
		"call":        func(s roundScene) roundScene { s.call.Phase = phone.Talking; return s },
		"notifyPulse": func(s roundScene) roundScene { s.notifyPulse = 0.7; return s },
		"sheetGrid":   func(s roundScene) roundScene { s.sheetGrid = true; return s },
	} {
		if !gpuSpotSheetBlocked(mod(baseSheet)) {
			t.Errorf("Spot sheet scroll not blocked by %s", name)
		}
	}

	baseDash := roundScene{now: time.Now(), phase: "idle", showDash: true, dashMode: config.DashboardDrawn}
	if gpuSpotDashBlocked(baseDash) {
		t.Fatal("clean Spot drawn dashboard should not be blocked")
	}
	for name, mod := range map[string]func(roundScene) roundScene{
		"cameraLive": func(s roundScene) roundScene { s.cameraLive = true; return s },
		"listening":  func(s roundScene) roundScene { s.listening = true; return s },
		"muted":      func(s roundScene) roundScene { s.muted = true; return s },
		"call":       func(s roundScene) roundScene { s.call.Phase = phone.Talking; return s },
		"volume":     func(s roundScene) roundScene { s.showVolume = true; return s },
		"menuOpen":   func(s roundScene) roundScene { s.menuOpen = true; return s },
		"rooms":      func(s roundScene) roundScene { s.drawn.Rooms = []dashboard.Room{{Name: "Kitchen"}}; return s },
	} {
		if !gpuSpotDashBlocked(mod(baseDash)) {
			t.Errorf("Spot dash scroll not blocked by %s", name)
		}
	}
}

func TestLLVMPipeCompileAndPresentSpotShaders(t *testing.T) {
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

	binPath := filepath.Join(t.TempDir(), "techo5-gpu-spot-test")
	args := append([]string{"-O2", "-o", binPath, srcPath}, strings.Fields(string(pkgFlags))...)
	args = append(args, "-lm")
	if out, err := exec.Command("cc", args...).CombinedOutput(); err != nil {
		t.Fatalf("compile techo5-gpu.c: %v\n%s", err, out)
	}

	const pw, ph = side, side
	fbPath := filepath.Join(t.TempDir(), "fb0")
	if err := os.WriteFile(fbPath, make([]byte, pw*ph*4), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TECHO5_GPU_FB_TEST", "480x480:"+fbPath)
	t.Setenv("TECHO5_GPU_MAX_TEX", "2048")
	t.Setenv("TECHO5_GPU_MAX_UNITS", "8")
	t.Setenv("LIBGL_ALWAYS_SOFTWARE", "1")

	readSpotFB := func(dev *screen.Device) []byte {
		t.Helper()
		if err := dev.Settle(); err != nil {
			t.Fatalf("spot dev.Settle: %v", err)
		}
		b, err := os.ReadFile(fbPath)
		if err != nil {
			t.Fatalf("read spot fb0: %v", err)
		}
		return b
	}

	oldRetry := gpu.RetryAfter
	gpu.RetryAfter = 0
	gpu.Stop(errors.New("reset before spot shader gate"))
	t.Cleanup(func() {
		gpu.Stop(errors.New("spot shader gate cleanup"))
		gpu.SetHelperPath("/usr/local/bin/techo5-gpu")
		gpu.RetryAfter = oldRetry
	})
	gpu.SetHelperPath(binPath)

	sdev, err := screen.NewTestGPUDevice(pw, ph)
	if err != nil {
		t.Skipf("host surfaceless GLES2 unavailable: %v", err)
	}
	defer sdev.Close()

	d := &Display{dev: sdev, r: newRoundRenderer(sdev.Canvas())}
	now := time.Date(2026, 12, 20, 14, 30, 0, 0, time.Local)

	// 1. Exercise real d.tryGPUSpot across all 4 Spot Cue modes (listening over photo, thinking,
	//    replying, night clock).
	photo := image.NewRGBA(image.Rect(0, 0, pw, ph))
	fillCanvas(photo, colText)
	for _, sc := range []roundScene{
		{now: now, phase: "idle", cue: "listening", slideshow: photo},
		{now: now, phase: "idle", cue: "thinking"},
		{now: now, phase: "idle", cue: "replying"},
		{now: now, phase: "idle", cue: "listening", redClock: true},
	} {
		if _, ok := d.tryGPUSpot(sc, now); !ok {
			t.Fatalf("tryGPUSpot(cue=%q redClock=%v) returned false", sc.cue, sc.redClock)
		}
	}

	// 2. Exercise real d.tryGPUSpot TurnVis across Bars (listening), Orb (thinking), and Wave
	//    (replying), verifying:
	//    (a) stale clock/alert/caption tap targets are cleared on turn present,
	//    (b) thinking rim actually animates in the framebuffer across time while t0 stays cached!
	d.callShown = true
	d.r.callDrawn = true
	d.r.alertPillAt = image.Rect(10, 10, 90, 50)
	d.r.setCaptionsAt(image.Rect(0, 300, pw, 400))

	eq := &eqView{style: "bars"}
	for i := range eq.level {
		eq.level[i] = 0.5
		eq.peak[i] = 0.7
	}
	if _, ok := d.tryGPUSpot(roundScene{now: now, phase: "listening", eq: eq}, now); !ok {
		t.Fatal("tryGPUSpot(turn bars listening) returned false")
	}
	if d.callShown || d.r.callDrawn {
		t.Fatalf("tryGPUSpot(turn) left callShown=%v callDrawn=%v, want false", d.callShown, d.r.callDrawn)
	}
	if d.r.alertPillTapped(40, 30) || !d.r.captionsAt.Empty() {
		t.Fatal("tryGPUSpot(turn) left stale alert/caption tap targets live")
	}

	// Thinking Orb at t0 vs t0 + 450ms (t0 texture stays cached, live thinking rim rotates 90 deg).
	orbT0 := roundScene{now: now, phase: "thinking", heard: "weather", eq: &eqView{style: "orb", phase: "thinking"}}
	if _, ok := d.tryGPUSpot(orbT0, now); !ok {
		t.Fatal("tryGPUSpot(turn orb thinking t0) returned false")
	}
	fbT0 := readSpotFB(sdev)
	t1 := now.Add(450 * time.Millisecond)
	orbT1 := orbT0
	orbT1.now = t1
	if _, ok := d.tryGPUSpot(orbT1, t1); !ok {
		t.Fatal("tryGPUSpot(turn orb thinking t1) returned false")
	}
	fbT1 := readSpotFB(sdev)
	// Check pixels along the top-right rim radius (r = (rimIn+rimOut)/2) for live rotation change.
	rimDiff := 0
	for y := 0; y < ph; y++ {
		for x := 0; x < pw; x++ {
			dx, dy := float64(x)-float64(pw)/2, float64(y)-float64(ph)/2
			rr := dx*dx + dy*dy
			if rr >= float64(rimIn*rimIn) && rr <= float64(rimOut*rimOut) {
				off := (y*pw + x) * 4
				if fbT0[off] != fbT1[off] || fbT0[off+1] != fbT1[off+1] || fbT0[off+2] != fbT1[off+2] {
					rimDiff++
				}
			}
		}
	}
	if rimDiff < 200 {
		t.Fatalf("Spot GPU thinking rim stayed frozen across 450 ms (rim pixel diff=%d)", rimDiff)
	}

	// Wave replying mode.
	waveEq := &eqView{style: "wave", wave: true}
	for i := range waveEq.level {
		waveEq.level[i] = 0.6
	}
	if _, ok := d.tryGPUSpot(roundScene{now: t1, phase: "replying", reply: "Sunny", eq: waveEq}, t1); !ok {
		t.Fatal("tryGPUSpot(turn wave replying) returned false")
	}

	// 3. Exercise real d.tryGPUSpot Settings card scroll (Slot 2 fxSpotProgScroll) with
	//    framebuffer pixel shift verification and tap-state cleanup.
	d.callShown = true
	sheetS0 := roundScene{now: t1, phase: "idle", sheetOpen: true, sheet: sheetView{st: settings{cat: catDisplay, cardScroll: 0}}}
	if _, ok := d.tryGPUSpot(sheetS0, t1); !ok {
		t.Fatal("tryGPUSpot(sheet scroll=0) returned false")
	}
	if d.callShown {
		t.Fatal("tryGPUSpot(sheet) left callShown=true")
	}
	cardMax, _ := d.r.scrollLimits()
	if cardMax <= 0 {
		t.Fatalf("Spot Settings catDisplay cardMax = %d, want > 0", cardMax)
	}
	fbSheet0 := readSpotFB(sdev)
	// S6 regression: press.on alone must keep t0/t1 hot (no repaint hitch at drag start), whereas
	// adding a privacy blocker (muted) must immediately release textures.
	sheetPress := sheetS0
	sheetPress.press = pressView{on: true, at: image.Pt(240, 240)}
	if _, ok := d.tryGPUSpot(sheetPress, t1.Add(10*time.Millisecond)); ok {
		t.Fatal("tryGPUSpot(sheet press.on) unexpectedly returned true")
	}
	if d.gpuSpot.owner != spotOwnerSheet || d.gpuSpot.sheetGen == 0 {
		t.Fatalf("S6 regression: press.on released Spot sheet textures (owner=%v gen=%d)", d.gpuSpot.owner, d.gpuSpot.sheetGen)
	}

	d.dragging = true
	sheetDelta := min(80, cardMax)
	sheetS1 := sheetS0
	sheetS1.sheet.st.cardScroll = sheetDelta
	if _, ok := d.tryGPUSpot(sheetS1, t1.Add(30*time.Millisecond)); !ok {
		t.Fatal("tryGPUSpot(sheet scroll=80) returned false")
	}
	d.dragging = false
	fbSheet1 := readSpotFB(sdev)
	// Verify exact scroll offset inside the non-faded center band (allowing <=4 RGB tolerance for
	// the fixed vertical background gradient in t0, while verifying wrong offset matches far worse)
	// AND circular arc scrollbar movement along the right rim (r=228, x≈452..468) matching CPU (S7).
	absDiff := func(a, b int) int {
		if a < b {
			return b - a
		}
		return a - b
	}
	sheetMoved, sheetMatched, sheetWrong, sheetTotal := 0, 0, 0, 0
	for y := spotListTop + 32; y < spotListBottom-sheetDelta-32; y++ {
		for x := spotCardLeft + 24; x < spotCardRight-24; x++ {
			sheetTotal++
			off0 := (y*pw + x) * 4
			off0Shift := ((y+sheetDelta)*pw + x) * 4
			off0Wrong := ((y+sheetDelta/2)*pw + x) * 4
			if absDiff(int(fbSheet0[off0]), int(fbSheet1[off0])) > 4 ||
				absDiff(int(fbSheet0[off0+1]), int(fbSheet1[off0+1])) > 4 ||
				absDiff(int(fbSheet0[off0+2]), int(fbSheet1[off0+2])) > 4 {
				sheetMoved++
			}
			if absDiff(int(fbSheet0[off0Shift]), int(fbSheet1[off0])) <= 4 &&
				absDiff(int(fbSheet0[off0Shift+1]), int(fbSheet1[off0+1])) <= 4 &&
				absDiff(int(fbSheet0[off0Shift+2]), int(fbSheet1[off0+2])) <= 4 {
				sheetMatched++
			}
			if absDiff(int(fbSheet0[off0Wrong]), int(fbSheet1[off0])) <= 4 &&
				absDiff(int(fbSheet0[off0Wrong+1]), int(fbSheet1[off0+1])) <= 4 &&
				absDiff(int(fbSheet0[off0Wrong+2]), int(fbSheet1[off0+2])) <= 4 {
				sheetWrong++
			}
		}
	}
	if sheetMoved < 400 || sheetTotal == 0 || sheetMatched*100/sheetTotal < 95 || sheetMatched <= sheetWrong+1000 {
		t.Fatalf("Spot GPU Settings scroll offset mismatch: moved=%d matched=%d/%d wrong=%d (delta=%d)",
			sheetMoved, sheetMatched, sheetTotal, sheetWrong, sheetDelta)
	}
	// Check the entire right-side quarter-circle arc annulus (r≈228, ang ∈ [-pi/4, +pi/4]) for
	// circular scrollbar thumb movement (at r=228, the ends of the arc sit at x≈401..447).
	arcDiff := 0
	for y := 70; y < 410; y++ {
		for x := 395; x < 474; x++ {
			dx, dy := float64(x)-float64(pw)/2, float64(y)-float64(ph)/2
			rr := dx*dx + dy*dy
			if rr >= 225*225 && rr <= 231*231 {
				off := (y*pw + x) * 4
				if fbSheet0[off] != fbSheet1[off] || fbSheet0[off+1] != fbSheet1[off+1] || fbSheet0[off+2] != fbSheet1[off+2] {
					arcDiff++
				}
			}
		}
	}
	if arcDiff < 30 {
		t.Fatalf("S7 regression: Spot circular arc scrollbar did not move along right bezel (arcDiff=%d)", arcDiff)
	}

	// 4. Exercise real d.tryGPUSpot Drawn Dashboard scroll (Slot 2 fxSpotProgScroll) with a tall
	//    graph card above interactive tiles (M3 regression: painted positions match tap zones!),
	//    circular rim preservation, and exact scroll pixel-offset verification.
	tap := &dashboard.Action{Service: "homeassistant.toggle"}
	spotDrawn := dashboard.Drawn{
		Version: 2,
		Sections: []dashboard.Section{
			{Blocks: []dashboard.Block{
				{Heading: "Home"},
				{Graph: &dashboard.Graph{Name: "Power", Icon: "flash", Value: "25 W", High: 8, Points: []float64{10, 25, 18, 30, 22}}},
				{Tiles: []dashboard.Tile{
					{Entity: "light.a", Name: "Lamp A", Icon: "lamp", Value: "On", On: true, Tap: tap},
					{Entity: "light.b", Name: "Lamp B", Icon: "lamp", Value: "Off", Tap: tap},
					{Entity: "switch.c", Name: "Fan C", Icon: "fan", Value: "On", On: true, Tap: tap},
					{Entity: "climate.d", Name: "Temp D", Icon: "thermometer", Value: "22°"},
					{Entity: "light.e", Name: "Desk E", Icon: "desk-lamp", Value: "On", On: true, Tap: tap},
					{Entity: "light.f", Name: "Hall F", Icon: "lightbulb", Value: "Off", Tap: tap},
				}},
			}},
		},
	}
	// Transition from CPU Rooms page to GPU cards dashboard must clear stale roomsAt touch state.
	roomsDrawn := dashboard.Drawn{
		Version: 1,
		Rooms: []dashboard.Room{{
			Name: "Kitchen",
			Big:  []dashboard.Tile{{Entity: "light.kitchen", Name: "Ceiling", Icon: "lamp", Value: "On", On: true, Tap: tap}},
		}},
	}
	d.r.roomPage(roomsDrawn, roomsView{}, dashAdjusting{}, side/2, side/2, roomsRad, t1)
	if !d.roomsUp() {
		t.Fatal("expected d.roomsUp() after CPU roomPage")
	}
	dashS0 := roundScene{now: t1, phase: "idle", showDash: true, dashMode: config.DashboardDrawn, dashPath: "spot/home", drawn: spotDrawn, dashScroll: 0}
	if _, ok := d.tryGPUSpot(dashS0, t1); !ok {
		t.Fatal("tryGPUSpot(dash scroll=0) returned false")
	}
	if d.roomsUp() {
		t.Fatal("tryGPUSpot(dash scroll=0) left stale roomsAt touch state live")
	}
	tiles, content := d.r.dash()
	if len(tiles) < 6 || content <= side {
		t.Fatalf("Spot GPU Dashboard published tiles=%d content=%d, want >=6 and >%d", len(tiles), content, side)
	}
	// M3 check: scroll so the tiles below the tall clamped Graph are on screen, then compare GPU
	// tile zones directly against CPU dashFace tile zones (must match identically).
	checkScroll := min(320, max(content-side, 0))
	dashCheck := dashS0
	dashCheck.dashScroll = checkScroll
	d.dashMoved = true
	if _, ok := d.tryGPUSpot(dashCheck, t1.Add(15*time.Millisecond)); !ok {
		t.Fatal("tryGPUSpot(dash scroll=checkScroll) returned false")
	}
	d.dashMoved = false
	gpuTilesAtCheck, _ := d.r.dash()
	rCPU := newRoundRenderer(image.NewRGBA(image.Rect(0, 0, side, side)))
	rCPU.useFont()
	rCPU.dashFace(dashCheck)
	cpuTiles, _ := rCPU.dash()
	if len(cpuTiles) == 0 {
		t.Fatal("CPU Spot Dashboard recorded zero visible tiles at checkScroll")
	}
	for _, ct := range cpuTiles {
		found := false
		for _, gt := range gpuTilesAtCheck {
			if gt.entity == ct.entity && gt.r == ct.r {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("M3 regression: CPU Spot tile %+v not matched in GPU tiles %+v", ct, gpuTilesAtCheck)
		}
	}
	// Also confirm painted tile pixels in fb0 match CPU dashFace inside cpuTiles[0].r (proving
	// strip paint did not override r.paint.h and shift cards below their measured zones).
	fbDashCheck := readSpotFB(sdev)
	box := cpuTiles[0].r.Intersect(image.Rect(spotDashArea.Min.X+8, 70, spotDashArea.Max.X-8, 410))
	m3Match, m3Total := 0, 0
	for y := box.Min.Y + 4; y < box.Max.Y-4; y++ {
		for x := box.Min.X + 4; x < box.Max.X-4; x++ {
			m3Total++
			off := (y*pw + x) * 4
			c := rCPU.dst.RGBAAt(x, y)
			if absDiff(int(fbDashCheck[off+2]), int(c.R)) <= 2 &&
				absDiff(int(fbDashCheck[off+1]), int(c.G)) <= 2 &&
				absDiff(int(fbDashCheck[off]), int(c.B)) <= 2 {
				m3Match++
			}
		}
	}
	if m3Total < 100 || m3Match*100/m3Total < 95 {
		t.Fatalf("M3 regression: Spot GPU painted pixels inside tile[0] %v diverged from CPU (%d/%d match)",
			box, m3Match, m3Total)
	}
	// Reset back to scroll=0 before exact pixel-shift check.
	d.dashMoved = true
	if _, ok := d.tryGPUSpot(dashS0, t1.Add(20*time.Millisecond)); !ok {
		t.Fatal("tryGPUSpot(dash scroll=0 reset) returned false")
	}
	d.dashMoved = false

	fbDash0 := readSpotFB(sdev)
	d.dashMoved = true
	const dashDelta = 70
	dashS1 := dashS0
	dashS1.dashScroll = dashDelta
	if _, ok := d.tryGPUSpot(dashS1, t1.Add(30*time.Millisecond)); !ok {
		t.Fatal("tryGPUSpot(dash scroll=70) returned false")
	}
	d.dashMoved = false
	fbDash1 := readSpotFB(sdev)
	dashMoved, dashMatched, dashTotal := 0, 0, 0
	for y := 100; y < 380-dashDelta; y++ {
		for x := spotDashArea.Min.X + 24; x < spotDashArea.Max.X-24; x++ {
			dashTotal++
			off0 := (y*pw + x) * 4
			off0Shift := ((y+dashDelta)*pw + x) * 4
			if fbDash0[off0] != fbDash1[off0] || fbDash0[off0+1] != fbDash1[off0+1] || fbDash0[off0+2] != fbDash1[off0+2] {
				dashMoved++
			}
			if fbDash0[off0Shift] == fbDash1[off0] && fbDash0[off0Shift+1] == fbDash1[off0+1] && fbDash0[off0Shift+2] == fbDash1[off0+2] {
				dashMatched++
			}
		}
	}
	if dashMoved < 400 || dashTotal == 0 || dashMatched*100/dashTotal < 90 {
		t.Fatalf("Spot GPU Dashboard scroll offset mismatch: moved=%d matched=%d/%d (delta=%d)",
			dashMoved, dashMatched, dashTotal, dashDelta)
	}

	// 5. Oversized Spot Drawn Dashboard (> 2048 px maxTex) MUST succeed via compact tiled scroll
	// ring (1024 px ring texture) instead of refusing and falling back to CPU!
	tallSecs := make([]dashboard.Section, 40)
	for i := range tallSecs {
		tallSecs[i] = dashboard.Section{
			Blocks: []dashboard.Block{{
				Heading: fmt.Sprintf("Room %d", i+1),
				Tiles:   []dashboard.Tile{{Entity: fmt.Sprintf("light.r%d", i+1), Name: fmt.Sprintf("Light %d", i+1), Value: "On", On: i%2 == 0}},
			}},
		}
	}
	tallDash := dashS0
	tallDash.drawn = dashboard.Drawn{Version: 99, Sections: tallSecs}
	tallDash.dashScroll = 0
	d.dashMoved = true
	if _, ok := d.tryGPUSpot(tallDash, t1.Add(40*time.Millisecond)); !ok {
		t.Fatal("oversized (>2048 px) Spot GPU dashboard refused instead of using tiled scroll ring")
	}
	if d.gpuSpot.dashStripH <= 2048 {
		t.Fatalf("test setup: tall dashboard height = %d, expected > 2048", d.gpuSpot.dashStripH)
	}
	if d.gpuSpot.dashRing.texH != 1024 || d.gpuSpot.dashRing.numTiles != 4 {
		t.Fatalf("Spot tiled scroll ring = (texH=%d numTiles=%d), want (1024, 4)",
			d.gpuSpot.dashRing.texH, d.gpuSpot.dashRing.numTiles)
	}
	// Scroll deep past the 1024 px ring wrap boundary (scroll=1600) and verify incremental ring updates succeed.
	tallDash.dashScroll = 1600
	if _, ok := d.tryGPUSpot(tallDash, t1.Add(60*time.Millisecond)); !ok {
		t.Fatal("oversized Spot GPU dashboard failed scrolling past ring wrap (scroll=1600)")
	}
	d.dashMoved = false

	// 6. Spot GPU Turn must NOT repaint t0 on same-page s.said ticks during voice reply.
	turnS := roundScene{
		now:   t1,
		phase: "replying",
		reply: "It is sunny today.",
		said:  0.10,
		eq:    &eqView{style: "bars", phase: "replying"},
	}
	if _, ok := d.tryGPUSpot(turnS, t1); !ok {
		t.Fatal("Spot GPU Turn initial replying frame failed")
	}
	mSpot1, _ := sdev.GPUMetrics()
	spotKey1 := d.gpuSpot.turnKey
	turnS.said = 0.85
	if _, ok := d.tryGPUSpot(turnS, t1.Add(33*time.Millisecond)); !ok {
		t.Fatal("Spot GPU Turn second replying frame failed")
	}
	mSpot2, _ := sdev.GPUMetrics()
	if d.gpuSpot.turnKey != spotKey1 || mSpot2.UploadBytes-mSpot1.UploadBytes > 1024 {
		t.Fatalf("Spot GPU Turn repainted background on same-page s.said tick: delta=%d bytes",
			mSpot2.UploadBytes-mSpot1.UploadBytes)
	}

	// 7. Spot GPU dashboard blocks weather-animated pictures (#1202) and longer listening (#1182);
	// clearSpotTransientTaps clears longerAt; Spot Cue key refreshes on longer listening and next alarm.
	wxPic := dashboard.Picture{Weather: true}
	wxDash := dashS0
	wxDash.picFx = fxRain
	wxDash.drawn = dashboard.Drawn{
		Version:  100,
		Sections: []dashboard.Section{{Blocks: []dashboard.Block{{Picture: &wxPic}}}},
	}
	if !gpuSpotDashBlocked(wxDash) {
		t.Fatal("Spot GPU dashboard must fall back to CPU when a picture has active weather")
	}
	longDash := dashS0
	longDash.longer = longerView{addon: "Helper", left: 30}
	if !gpuSpotDashBlocked(longDash) {
		t.Fatal("Spot GPU dashboard must block while longer listening sign is up")
	}
	d.r.setLongerAt(image.Rect(140, 24, 340, 82))
	d.clearSpotTransientTaps()
	if d.r.longerTapped(image.Pt(200, 50)) {
		t.Fatal("clearSpotTransientTaps did not clear longerAt")
	}

	cueNight := roundScene{
		now:       t1,
		phase:     "idle",
		cue:       "listening",
		redClock:  true,
		nextAlarm: &alarm.Upcoming{At: t1.Add(2 * time.Hour)},
		longer:    longerView{addon: "Helper", left: 60},
	}
	if _, ok := d.tryGPUSpotCue(cueNight, t1); !ok {
		t.Fatal("Spot GPU Cue with night alarm + longer listening failed")
	}
	kCue1 := d.gpuSpot.cueBaseKey
	cueNight.longer.left = 59
	if _, ok := d.tryGPUSpotCue(cueNight, t1); !ok {
		t.Fatal("Spot GPU Cue after longer tick failed")
	}
	if d.gpuSpot.cueBaseKey == kCue1 {
		t.Fatal("Spot GPU Cue key did not change on s.longer.left tick")
	}
	kCue2 := d.gpuSpot.cueBaseKey
	cueNight.nextAlarm = &alarm.Upcoming{At: t1.Add(3 * time.Hour)}
	if _, ok := d.tryGPUSpotCue(cueNight, t1); !ok {
		t.Fatal("Spot GPU Cue after nextAlarm change failed")
	}
	if d.gpuSpot.cueBaseKey == kCue2 {
		t.Fatal("Spot GPU Cue key did not change when s.nextAlarm changed")
	}

	// Opus R3 #1: Spot E-ink GPU post-filter keeps GPUFXGen() > 0 while unskinned video frames
	// (matching display_spot.go's live/waiting video branches) stay in vivid color.
	prevSkin := skinPreview
	skinPreview = skinEInk
	defer func() {
		skinPreview = prevSkin
		applySkin(sdev, pw, ph)
	}()
	applySkin(sdev, pw, ph)
	if sdev.GPUFXGen() == 0 {
		t.Fatal("Spot E-ink skin disabled GPUFXGen(); expected GPU post-filter")
	}
	redFrame := make([]byte, pw*ph*4)
	for i := 0; i < len(redFrame); i += 4 {
		// Spot fb_test pixel format is BGRA (B=20, G=40, R=200, A=255).
		redFrame[i+0], redFrame[i+1], redFrame[i+2], redFrame[i+3] = 20, 40, 200, 255
	}
	// With E-ink active and unskinned(sdev, true) as in display_spot.go's video branches, video stays red.
	unskinned(sdev, true)
	if err := sdev.PresentFrame(redFrame, image.Rectangle{}); err != nil {
		t.Fatalf("Spot PresentFrame unskinned under E-ink failed: %v", err)
	}
	fbVid := readSpotFB(sdev)
	midOff := (ph/2*pw + pw/2) * 4
	b, g, r := fbVid[midOff], fbVid[midOff+1], fbVid[midOff+2]
	if r < 180 || g > 60 || b > 60 {
		t.Fatalf("Spot E-ink unskinned video lost color: BGRA=(%d,%d,%d), want ~(20,40,200)", b, g, r)
	}
	// Re-applying E-ink restores monochrome paper-and-ink output on the next frame.
	applySkin(sdev, pw, ph)
	if err := sdev.PresentFrame(redFrame, image.Rectangle{}); err != nil {
		t.Fatalf("Spot PresentFrame filtered under E-ink failed: %v", err)
	}
	fbMono := readSpotFB(sdev)
	mb, mg, mr := fbMono[midOff], fbMono[midOff+1], fbMono[midOff+2]
	if absDiff(int(mr), int(mg)) > 15 || absDiff(int(mr), int(mb)) > 20 {
		t.Fatalf("Spot E-ink filter did not restore monochrome after video: BGRA=(%d,%d,%d)", mb, mg, mr)
	}
}
