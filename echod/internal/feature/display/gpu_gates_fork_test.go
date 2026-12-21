//go:build !dot && !spot && !panel

package display

import (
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
	"github.com/HuskerMinion/techo5/echod/internal/feature/alarm"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/notify"
	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
	"github.com/HuskerMinion/techo5/echod/internal/feature/talkback"
	"github.com/HuskerMinion/techo5/echod/internal/feature/timer"
	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/screen"
)

// TestPrivacyAndSafetyMatrixAcrossAllGPUPages is Section 4 Gate #1 of gpu_cpu_architecture.md:
// verifies that NO privacy indicator or safety alert (streamingDot, listening, callOverPage, ring,
// updateOverlay, critical pulsing notification) can ever be silently hidden by any GPU page or by
// video playback's overlay rect.
func TestPrivacyAndSafetyMatrixAcrossAllGPUPages(t *testing.T) {
	now := time.Date(2026, 12, 20, 14, 30, 0, 0, time.Local)

	// 1. Mode B scrolling pages (Settings, Drawer, Dashboard, YouTube, Picker, Library):
	//    every privacy/safety state must either block via gpuTakeoverBlocked OR trigger Mode B
	//    compositing via gpuOverlayActive (never fall through unhandled!).
	modeBCases := []struct {
		name      string
		mod       func(*scene)
		wantBlock bool
		wantModeB bool
	}{
		{"streaming_dot", func(s *scene) { s.streaming = true }, false, true},
		{"listening_dot", func(s *scene) { s.listening = true }, false, true},
		{"call_full_page", func(s *scene) { s.call.Phase = phone.Talking }, true, false},
		{"call_over_page", func(s *scene) { s.call.Phase = phone.Talking; s.callBar = callBarDetails }, false, true},
		{"ringing_alarm", func(s *scene) { s.ring.alarm = &alarm.Ring{Label: "Wake"} }, true, false},
		{"update_dialog", func(s *scene) { s.updateActive = true }, false, true},
		{"critical_notify_pulse", func(s *scene) {
			s.showNotification = true
			s.notification = notify.Notification{ID: "crit1", Title: "Smoke", Message: "Alarm", Critical: true}
			s.notifyPulse = 0.8
		}, false, true},
	}
	for _, tc := range modeBCases {
		s := scene{now: now}
		tc.mod(&s)
		blocked := gpuTakeoverBlocked(s)
		modeB := gpuOverlayActive(s)
		if blocked != tc.wantBlock || modeB != tc.wantModeB {
			t.Errorf("Mode B matrix[%s]: blocked=%v modeB=%v, want blocked=%v modeB=%v",
				tc.name, blocked, modeB, tc.wantBlock, tc.wantModeB)
		}
		if !blocked && !modeB {
			t.Errorf("Mode B matrix[%s]: neither blocked nor composited via Mode B (indicator would vanish!)", tc.name)
		}
	}

	// 2. Non-Mode-B GPU pages (Base, TurnVis, FaceTurn, FlipClock, WeatherFX):
	//    first verify a clean base scene for EACH predicate is NOT blocked (preventing false-pass
	//    masks), then verify every privacy/safety state blocks each predicate.
	cleanBase := scene{now: now, phase: "idle"}
	cleanTurn := scene{now: now, phase: "listening", eq: &eqView{style: "bars"}}
	cleanFace := scene{now: now, phase: "listening", eq: &eqView{style: "face"}}
	cleanFlip := scene{now: now, phase: "idle", style: styleFacts{kind: styleFlip, chosen: true}}
	cleanWx := scene{now: now, phase: "idle", artFx: fxRain}
	if gpuBaseBlocked(cleanBase) {
		t.Fatal("clean base unexpectedly blocked by gpuBaseBlocked")
	}
	if gpuTurnVisBlocked(cleanTurn) {
		t.Fatal("clean turn unexpectedly blocked by gpuTurnVisBlocked")
	}
	if gpuFaceTurnBlocked(cleanFace) {
		t.Fatal("clean face unexpectedly blocked by gpuFaceTurnBlocked")
	}
	if gpuFlipBlocked(cleanFlip) {
		t.Fatal("clean flip clock unexpectedly blocked by gpuFlipBlocked")
	}
	if gpuWeatherFXBlocked(cleanWx) {
		t.Fatal("clean weather FX unexpectedly blocked by gpuWeatherFXBlocked")
	}

	nonModeBCases := []struct {
		name string
		mod  func(*scene)
	}{
		{"streaming_dot", func(s *scene) { s.streaming = true }},
		{"listening_dot", func(s *scene) { s.listening = true }},
		{"call_over_page", func(s *scene) { s.call.Phase = phone.Talking; s.callBar = callBarDetails }},
		{"ringing_alarm", func(s *scene) { s.ring.alarm = &alarm.Ring{Label: "Wake"} }},
		{"update_dialog", func(s *scene) { s.updateActive = true }},
		{"critical_notify_pulse", func(s *scene) {
			s.showNotification = true
			s.notifyPulse = 0.8
		}},
	}
	for _, tc := range nonModeBCases {
		sb := cleanBase
		tc.mod(&sb)
		if !gpuBaseBlocked(sb) {
			t.Errorf("gpuBaseBlocked did not block %s", tc.name)
		}
		st := cleanTurn
		tc.mod(&st)
		if !gpuTurnVisBlocked(st) {
			t.Errorf("gpuTurnVisBlocked did not block %s", tc.name)
		}
		sf := cleanFace
		tc.mod(&sf)
		if !gpuFaceTurnBlocked(sf) {
			t.Errorf("gpuFaceTurnBlocked did not block %s", tc.name)
		}
		sfl := cleanFlip
		tc.mod(&sfl)
		if !gpuFlipBlocked(sfl) {
			t.Errorf("gpuFlipBlocked did not block %s", tc.name)
		}
		if tc.name == "streaming_dot" || tc.name == "listening_dot" || tc.name == "update_dialog" {
			sw := cleanWx
			tc.mod(&sw)
			if !gpuWeatherFXBlocked(sw) {
				t.Errorf("gpuWeatherFXBlocked did not block %s", tc.name)
			}
		}
	}

	// 3. Mode B pulsing critical notification must keep card pixels in canvas WITHOUT filling the
	//    full screen with criticalScreen AND WITHOUT painting volumeBar/strips above the red pulse.
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
	clear(r.dst.Pix)
	critScene := scene{
		now:              now,
		showVolume:       true,
		volume:           65,
		showNotification: true,
		notification:     notify.Notification{ID: "c1", Title: "Alert", Message: "Door open", Critical: true},
		notifyPulse:      0.9,
	}
	r.drawModeBOverlays(critScene, false)
	// Corner pixel (2,2) must stay transparent (alpha 0) because criticalScreen was skipped!
	if px := r.dst.RGBAAt(2, 2); px.A != 0 {
		t.Errorf("Mode B critical notification painted corner pixel %v (criticalScreen was not skipped)", px)
	}
	// Bottom foot where volumeBar sits must also stay transparent during critical pulse!
	if px := r.dst.RGBAAt(show8Wide/2, show8High-r.s(26)); px.A != 0 {
		t.Errorf("Mode B critical notification painted volumeBar at bottom foot (%v)", px)
	}
	// Center of notification box must have non-zero premultiplied pixels.
	box := r.notifyBoxFor(critScene.notification)
	if px := r.dst.RGBAAt((box.Min.X+box.Max.X)/2, (box.Min.Y+box.Max.Y)/2); px.A == 0 {
		t.Error("Mode B critical notification did not paint notification card")
	}

	// 4. Video playback overlay rect (r.videoOver) must include streamingDot and updateOverlay.
	for _, tc := range []struct {
		name string
		mod  func(*scene)
	}{
		{"streaming_over_video", func(s *scene) { s.streaming = true }},
		{"listening_over_video", func(s *scene) { s.listening = true }},
		{"update_over_video", func(s *scene) { s.updateActive = true; s.updatePhase = "downloading" }},
	} {
		rv := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
		sv := scene{now: now, showVideo: true, videoLive: true}
		tc.mod(&sv)
		rv.draw(sv)
		if rv.videoOver.Empty() {
			t.Errorf("videoPage left r.videoOver empty when %s was active", tc.name)
		}
	}
}

// TestLLVMPipeP2SunriseKawaseBlurSettingsAndCrashRecovery exercises P2.14 (GPU Sunrise, v2 1/4-res
// 2-pass Kawase blur under 8-unit clamp, Mode B pulsing critical notification), direct
// tryGPUSettingsScroll category switching (Opus P1 follow-up), and Section 4 Gate #4 (mid-flight
// GPU helper death + clean CPU fallback & recovery) on real Mesa llvmpipe.
func TestLLVMPipeP2SunriseKawaseBlurSettingsAndCrashRecovery(t *testing.T) {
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

	binPath := filepath.Join(t.TempDir(), "techo5-gpu-p2-gate")
	args := append([]string{"-O2", "-o", binPath, srcPath}, strings.Fields(string(pkgFlags))...)
	args = append(args, "-lm")
	if out, err := exec.Command("cc", args...).CombinedOutput(); err != nil {
		t.Fatalf("compile techo5-gpu.c: %v\n%s", err, out)
	}

	const dw, dh = 960, 480
	// Single-page BGRA test framebuffer so fb_show always writes the latest frame at offset 0.
	fbPath := filepath.Join(t.TempDir(), "fb0")
	if err := os.WriteFile(fbPath, make([]byte, dw*dh*4), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TECHO5_GPU_FB_TEST", "480x960:"+fbPath)
	t.Setenv("TECHO5_GPU_MAX_TEX", "2048")
	t.Setenv("TECHO5_GPU_MAX_UNITS", "8")
	t.Setenv("LIBGL_ALWAYS_SOFTWARE", "1")

	readCanvasFB := func(dev *screen.Device) *image.RGBA {
		t.Helper()
		if err := dev.Settle(); err != nil {
			t.Fatalf("dev.Settle: %v", err)
		}
		raw, err := os.ReadFile(fbPath)
		if err != nil {
			t.Fatalf("read fb0: %v", err)
		}
		const pw = dh // rotated panel width = canvas height (480)
		img := image.NewRGBA(image.Rect(0, 0, dw, dh))
		for cy := 0; cy < dh; cy++ {
			px := pw - 1 - cy
			for cx := 0; cx < dw; cx++ {
				py := cx
				src := (py*pw + px) * 4
				dst := cy*img.Stride + cx*4
				img.Pix[dst] = raw[src+2]   // R
				img.Pix[dst+1] = raw[src+1] // G
				img.Pix[dst+2] = raw[src]   // B
				img.Pix[dst+3] = 255
			}
		}
		return img
	}

	oldRetry := gpu.RetryAfter
	gpu.RetryAfter = 0
	restoreRetryFirst := screen.SetGPURetryFirstForTest(30 * time.Millisecond)
	gpu.Stop(errors.New("reset before P2 gate"))
	t.Cleanup(func() {
		gpu.Stop(errors.New("P2 gate cleanup"))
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

	r := newRenderer(sdev.Canvas())
	d := &Display{dev: sdev, r: r}
	now := time.Date(2026, 12, 20, 7, 15, 0, 0, time.Local)

	// (a) P2.14 GPU Sunrise Ramp (mode 1 of fxGlowShader) + footer + cleared clock tap targets
	//     + Mode B streaming dot pixel verification.
	r.setWeatherAt(image.Rect(10, 10, 100, 60))
	r.setDateAt(image.Rect(200, 200, 400, 250))
	r.setTimersAt(image.Rect(10, 400, 200, 460))
	sunBase := scene{now: now, phase: "idle", sunrise: 0.55, sunriseFace: true}
	if _, ok := d.tryGPUUI(sunBase, now); !ok || d.gpuUI.prof.lastPath != "sunrise" {
		t.Fatalf("GPU Sunrise (base) failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if !r.weatherTapped(image.Pt(50, 30)) && !r.dateTapped(image.Pt(300, 220)) && !r.timersTapped(image.Pt(80, 430)) {
		// Expected: stale clock tap targets were cleared by tryGPUSunrise.
	} else {
		t.Fatal("tryGPUSunrise left stale clock tap targets live")
	}
	fbSunBase := readCanvasFB(sdev)

	sunWithFooterAndDot := sunBase
	sunWithFooterAndDot.missed = "Missed alarm"
	sunWithFooterAndDot.streaming = true
	if _, ok := d.tryGPUUI(sunWithFooterAndDot, now); !ok || d.gpuUI.prof.lastPath != "sunrise" {
		t.Fatalf("GPU Sunrise (footer+dot) failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbSunFull := readCanvasFB(sdev)
	footerDiff := 0
	for y := dh - r.s(42); y < dh-r.s(12); y++ {
		for x := r.margin; x < r.margin+r.s(200); x++ {
			if fbSunBase.RGBAAt(x, y) != fbSunFull.RGBAAt(x, y) {
				footerDiff++
			}
		}
	}
	if footerDiff < 20 {
		t.Fatalf("GPU Sunrise framebuffer did not render footer pixels (diff=%d)", footerDiff)
	}
	dotDiff := 0
	for y := 0; y < r.s(44); y++ {
		for x := dw - r.s(44); x < dw; x++ {
			if fbSunBase.RGBAAt(x, y) != fbSunFull.RGBAAt(x, y) {
				dotDiff++
			}
		}
	}
	if dotDiff < 10 {
		t.Fatalf("Mode B streaming dot did not render into framebuffer over GPU Sunrise (diff=%d)", dotDiff)
	}

	// (b) P2.14 1/4-res 2-pass Kawase Modal Blur on v2 helper under clamped 8 texture units.
	fillCanvas(sdev.Canvas(), color.RGBA{40, 80, 140, 255})
	sdev.Present()
	if !d.gpuUI.prepareKawaseBlur(d.dev, "gate-blur", fxBaseModeCanvas, 0, dw, dh, 0.72) {
		t.Fatal("prepareKawaseBlur failed on clamped 8-unit v2 llvmpipe helper")
	}
	if d.gpuUI.texOwner[fxSlotBlurA] != fxOwnerBlur || d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerBlur {
		t.Fatalf("blur slot owners = (%v, %v), want both fxOwnerBlur",
			d.gpuUI.texOwner[fxSlotBlurA], d.gpuUI.texOwner[fxSlotBlurB])
	}
	if !d.dev.PresentFX(true, fxProgBlurBase, [][4]float32{{0, 1, 1, 0}, {0, 0, 0, 0}}, 1<<fxSlotBlurB, 0, 0, 220) {
		t.Fatal("PresentFX(fxProgBlurBase) failed on clamped 8-unit v2 llvmpipe helper")
	}
	d.gpuUI.resetBlur(d.dev)
	if d.gpuUI.texOwner[fxSlotBlurA] != fxOwnerNone || d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerNone {
		t.Fatalf("resetBlur did not release blur slots: (%v, %v)", d.gpuUI.texOwner[fxSlotBlurA], d.gpuUI.texOwner[fxSlotBlurB])
	}

	// (c) Direct tryGPUSettingsScroll category switch A -> B -> A (exercises partial chrome on
	//     hole-punched memfd end-to-end through tryGPUUI, plus Mode B pulsing critical notification
	//     with framebuffer red-pulse verification).
	sCatA := scene{now: now, showSheet: true, sheet: settings{cat: catDisplay}}
	if _, ok := d.tryGPUUI(sCatA, now); !ok || d.gpuUI.prof.lastPath != "settings" {
		t.Fatalf("Settings cat A failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	sCatB := scene{now: now, showSheet: true, sheet: settings{cat: catSound}}
	if _, ok := d.tryGPUUI(sCatB, now); !ok || d.gpuUI.prof.lastPath != "settings" {
		t.Fatalf("Settings cat B failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	// Switching back to cat A hits the partial PaintFXSurfaceRows branch with cached railStrip[catDisplay].
	if _, ok := d.tryGPUUI(sCatA, now); !ok || d.gpuUI.prof.lastPath != "settings" {
		t.Fatalf("Settings return to cat A (partial chrome) failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	// Pulsing critical notification over GPU Settings must stay on GPU via Mode B Set 2 + Set 3,
	// and paint the red screen pulse onto the framebuffer behind the card.
	sCrit := sCatA
	sCrit.showNotification = true
	sCrit.notification = notify.Notification{ID: "crit-gate", Title: "Smoke", Message: "Kitchen", Critical: true}
	sCrit.notifyPulse = 0.85
	if _, ok := d.tryGPUUI(sCrit, now); !ok || d.gpuUI.prof.lastPath != "settings" {
		t.Fatalf("Mode B pulsing critical notification over Settings failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbCrit := readCanvasFB(sdev)
	corner := fbCrit.RGBAAt(12, 12)
	if corner.R < 90 || corner.R <= corner.G*2 || corner.R <= corner.B*2 {
		t.Fatalf("Mode B critical notification did not paint red pulse at corner (12,12): got %v", corner)
	}

	// (d) P3 v2 Live Dashboard -> t3 flatten + Frosted Kawase Drawer open (0 CPU r.under) +
	//     60 fps Drawer close slide-out + GPU Thermostat Sheet over Frosted Dashboard + Radar
	//     hole-punched partial top-band update.
	var livingTiles []dashboard.Tile
	tap := &dashboard.Action{Service: "homeassistant.toggle"}
	for i := 0; i < 24; i++ {
		livingTiles = append(livingTiles, dashboard.Tile{
			Entity: "light.lamp",
			Name:   "Lamp",
			Icon:   "lamp",
			Value:  "On · 80%",
			On:     i%2 == 0,
			Tap:    tap,
		})
	}
	drawn := dashboard.Drawn{
		Version: 1,
		Sections: []dashboard.Section{
			{Blocks: []dashboard.Block{{Heading: "Living Room"}, {Tiles: livingTiles}}},
			{Blocks: []dashboard.Block{{Heading: "Kitchen"}, {Tiles: livingTiles[:12]}}},
		},
	}
	dashScene := scene{now: now, phase: "idle", showDash: true, dashMode: config.DashboardDrawn, dashPath: "home/main", drawn: drawn}
	// Present with a pressed tile + pulsing critical notification to verify S1 (neither the
	// press tint nor the full-screen red pulse leaks into lastLive.frame.sdfQuads).
	dashPress := dashScene
	dashPress.showNotification = true
	dashPress.notification = notify.Notification{ID: "crit-dash", Title: "Alert", Message: "Test", Critical: true}
	dashPress.notifyPulse = 0.8
	dashPress.press = pressView{on: true, at: image.Pt(120, 120)}
	if _, ok := d.tryGPUUI(dashPress, now); !ok || d.gpuUI.prof.lastPath != "dash" {
		t.Fatalf("GPU Dashboard (press+pulse) failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if got := len(d.gpuUI.lastLive.frame.sdfQuads); got != 2 {
		t.Fatalf("lastLive captured %d sdfQuads during press+pulse, want only 2 (dashboard handle)", got)
	}
	if _, ok := d.tryGPUUI(dashScene, now); !ok || d.gpuUI.prof.lastPath != "dash" {
		t.Fatalf("GPU Dashboard failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if dt, _ := r.dash(); len(dt) == 0 {
		t.Fatal("GPU Dashboard published zero tile tap zones (dashVisMode=1 zone capture broken)")
	}
	if !d.gpuUI.lastLive.valid || d.gpuUI.lastLive.source != "dash" {
		t.Fatalf("lastLive after Dashboard = %+v, want valid dash snapshot", d.gpuUI.lastLive)
	}

	// Open Drawer over live GPU Dashboard with NO CPU r.under capture: opening slide animates
	// over sharp t3, then once settled at peak dim switches to 1/4-res Kawase blur in t8.
	r.under.gen, r.under.pix = 0, nil
	drwOverDash := dashScene
	drwOverDash.showDrawer = true
	drwOverDash.drawerTab = drawerRadio
	drwOverDash.radio = home.Radio{Configured: true, Stations: []string{"Jazz FM", "News Radio"}}
	if _, ok := d.tryGPUUI(drwOverDash, now); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("v2 Drawer open over live GPU Dashboard failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		t.Fatalf("expected t3=Freeze during Drawer slide-in, got %v", d.gpuUI.texOwner[fxSlotFrozen])
	}
	// Settled frame past fxDrawerSlideMs builds & binds Kawase blur t8 at peak dim.
	settledAt := now.Add(160 * time.Millisecond)
	drwOverDash.now = settledAt
	if _, ok := d.tryGPUUI(drwOverDash, settledAt); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("v2 frosted settled Drawer over Dashboard failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze || d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerBlur {
		t.Fatalf("expected t3=Freeze & t8=Blur when Drawer settles over Dashboard, got t3=%v t8=%v",
			d.gpuUI.texOwner[fxSlotFrozen], d.gpuUI.texOwner[fxSlotBlurB])
	}
	// Closing Drawer triggers 60 fps slide-out un-dimming over sharp t3!
	if _, ok := d.tryGPUUI(dashScene, settledAt.Add(30*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer_close" {
		t.Fatalf("Drawer close slide-out over Dashboard failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	// After close finishes, resetDrawer releases t3/t7/t8 and Dashboard resumes cleanly.
	afterClose := settledAt.Add(200 * time.Millisecond)
	if _, ok := d.tryGPUUI(dashScene, afterClose); !ok || d.gpuUI.prof.lastPath != "dash" {
		t.Fatalf("Dashboard resume after Drawer close failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerNone || d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerNone {
		t.Fatalf("resetDrawer did not release freeze/blur after Drawer close: t3=%v t8=%v",
			d.gpuUI.texOwner[fxSlotFrozen], d.gpuUI.texOwner[fxSlotBlurB])
	}

	// M2 regression: navigating from tall GPU Dashboard A to short CPU Dashboard B must clear
	// lastLive so opening Drawer over B cannot flatten stale view A into t3!
	shortDash := dashScene
	shortDash.dashPath = "home/short"
	shortDash.drawn = dashboard.Drawn{
		Version:  1,
		Sections: []dashboard.Section{{Blocks: []dashboard.Block{{Tiles: livingTiles[:1]}}}},
	}
	if _, ok := d.tryGPUUI(shortDash, afterClose); ok {
		t.Fatal("expected short 1-tile dashboard to fall back to CPU")
	}
	if d.gpuUI.lastLive.valid {
		t.Fatalf("short dashboard left stale lastLive valid (%+v)", d.gpuUI.lastLive)
	}
	drwOverShort := shortDash
	drwOverShort.showDrawer = true
	drwOverShort.drawerTab = drawerRadio
	drwOverShort.radio = drwOverDash.radio
	if _, ok := d.tryGPUUI(drwOverShort, afterClose); ok {
		t.Fatal("Drawer over short dashboard with no r.under unexpectedly reused stale t3 snapshot")
	}
	// Re-enter tall Dashboard A so Thermostat test has a fresh live snapshot.
	if _, ok := d.tryGPUUI(dashScene, afterClose); !ok || d.gpuUI.prof.lastPath != "dash" {
		t.Fatalf("re-enter tall GPU Dashboard failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}

	// GPU Thermostat Sheet (dashClimate) over frosted Kawase Dashboard + Mode B streaming dot.
	climScene := dashScene
	climScene.now = afterClose
	climScene.streaming = true
	climScene.dashClimate = &climateView{
		now: dashboard.ClimateNow{
			Entity:     "climate.lounge",
			Name:       "Lounge",
			State:      "heat",
			HasCurrent: true,
			Current:    20.5,
			HasTarget:  true,
			Target:     21.5,
			Modes:      []string{"off", "heat", "auto"},
			Presets:    []string{"eco", "comfort"},
			Preset:     "comfort",
		},
	}
	if _, ok := d.tryGPUUI(climScene, afterClose); !ok || d.gpuUI.prof.lastPath != "controls" {
		t.Fatalf("GPU Thermostat sheet over frosted Dashboard failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerBlur || d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerControls {
		t.Fatalf("Thermostat slot owners: blurB=%v t4=%v, want Blur & Controls",
			d.gpuUI.texOwner[fxSlotBlurB], d.gpuUI.texOwner[fxSlotDrawer])
	}
	if _, in := r.climateAt(dw/2, dh/2); !in {
		t.Fatal("GPU Thermostat sheet did not publish climateAt hit zones")
	}
	fbClim1 := readCanvasFB(sdev)
	// Stepping temperature target updates card pixels while keeping t8 frosted backdrop cached.
	climStep := climScene
	climStep.dashClimate = &climateView{now: climScene.dashClimate.now}
	climStep.dashClimate.now.Target = 23.0
	if _, ok := d.tryGPUUI(climStep, afterClose.Add(50*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "controls" {
		t.Fatalf("GPU Thermostat sheet step failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbClim2 := readCanvasFB(sdev)
	climDiff := 0
	for y := 60; y < dh-60; y++ {
		for x := 160; x < dw-160; x++ {
			if fbClim1.RGBAAt(x, y) != fbClim2.RGBAAt(x, y) {
				climDiff++
			}
		}
	}
	if climDiff < 15 {
		t.Fatalf("GPU Thermostat target step did not update framebuffer card pixels (diff=%d)", climDiff)
	}

	// Hole-punched Radar full overlay paint + PaintFXSurfaceRows 60 px top-band partial update,
	// verifying pixels below the 60 px top band (home pin & bottom credit) survive intact in fb0!
	rf0 := image.NewRGBA(image.Rect(0, 0, 320, 200))
	fillCanvas(rf0, color.RGBA{20, 40, 80, 255})
	rf1 := image.NewRGBA(image.Rect(0, 0, 320, 200))
	fillCanvas(rf1, color.RGBA{20, 40, 80, 255})
	radScene := scene{
		now:       now,
		phase:     "idle",
		showRadar: true,
		radar: home.RadarView{
			Home:   image.Pt(dw/2, dh/2),
			Credit: "RainViewer",
			Frames: []home.RadarFrame{
				{Image: rf0, At: now.Add(-10 * time.Minute)},
				{Image: rf1, At: now},
			},
		},
	}
	if _, ok := d.tryGPUUI(radScene, now); !ok || d.gpuUI.prof.lastPath != "radar" {
		t.Fatalf("GPU Radar initial frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbRad0 := readCanvasFB(sdev)
	radStep := radScene
	radStep.now = now.Add(radarStep)
	if _, ok := d.tryGPUUI(radStep, radStep.now); !ok || d.gpuUI.prof.lastPath != "radar" {
		t.Fatalf("GPU Radar partial top-band step failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbRad1 := readCanvasFB(sdev)
	// Bottom band (y=dh-48..dh-4) holds the RainViewer credit & controls baked into t2 during
	// the initial full paint; partial top-band upload must keep those GPU pixels 100% intact.
	radOverlayPx, radChanged := 0, 0
	for y := dh - 48; y < dh-4; y++ {
		for x := 0; x < dw; x++ {
			p0, p1 := fbRad0.RGBAAt(x, y), fbRad1.RGBAAt(x, y)
			if p0 != p1 {
				radChanged++
			}
			if p1.R > 60 || p1.G > 80 || p1.B > 120 {
				radOverlayPx++
			}
		}
	}
	if radChanged > 0 || radOverlayPx < 20 {
		t.Fatalf("Radar partial top-band update disturbed lower overlay: changed=%d overlayPx=%d", radChanged, radOverlayPx)
	}
	// Fallback radar path must not pin full-res staging buffers (stage_mb == 0).
	if resBytes := sdev.FXTexResidentBytes(); resBytes != 0 {
		t.Fatalf("Radar fallback pinned resident staging bytes = %d, want 0", resBytes)
	}

	// Layered Radar GPU path (fxProgRadar slot 30): static 1:1 Ground in t0 + compact 1/4-res
	// premultiplied Rain ping-pong in t1/t3 + boundary-aligned wake + clean resetMedia release.
	groundImg := image.NewRGBA(image.Rect(0, 0, dw, dh))
	fillCanvas(groundImg, color.RGBA{20, 40, 80, 255})
	rain0 := image.NewRGBA(image.Rect(0, 0, dw/2, dh/2))
	for y := 60; y < 180; y++ {
		for x := 60; x < 180; x++ {
			rain0.SetRGBA(x, y, color.RGBA{40, 180, 80, 200})
		}
	}
	rain1 := image.NewRGBA(image.Rect(0, 0, dw/2, dh/2))
	for y := 60; y < 180; y++ {
		for x := 260; x < 380; x++ {
			rain1.SetRGBA(x, y, color.RGBA{210, 120, 30, 210})
		}
	}
	radLayered := scene{
		now:       now,
		phase:     "idle",
		showRadar: true,
		radar: home.RadarView{
			Ground: groundImg,
			Home:   image.Pt(dw/2, dh/2),
			Credit: "RainViewer",
			Frames: []home.RadarFrame{
				{Image: rf0, Rain: rain0, At: now.Add(-10 * time.Minute)},
				{Image: rf1, Rain: rain1, At: now},
			},
		},
	}
	waitRad, ok := d.tryGPUUI(radLayered, now)
	if !ok || d.gpuUI.prof.lastPath != "radar" || !d.gpuUI.media.radarLayered {
		t.Fatalf("Layered GPU Radar initial frame failed: ok=%v path=%q layered=%v",
			ok, d.gpuUI.prof.lastPath, d.gpuUI.media.radarLayered)
	}
	if waitRad <= 0 || waitRad > radarStep {
		t.Fatalf("Layered GPU Radar wake = %v, want in (0, %v]", waitRad, radarStep)
	}
	fbLay0 := readCanvasFB(sdev)
	// Left rain patch (x=240, y=240 on 960x480) should show green rain over blue ground.
	if gp := fbLay0.RGBAAt(240, 240); gp.G < 110 {
		t.Fatalf("Layered GPU Radar rain0 pixel at (240,240) = %+v, want green rain", gp)
	}
	mRad0, _ := sdev.GPUMetrics()
	radLayStep := radLayered
	radLayStep.now = now.Add(radarStep)
	if _, ok := d.tryGPUUI(radLayStep, radLayStep.now); !ok || !d.gpuUI.media.radarLayered {
		t.Fatal("Layered GPU Radar step frame failed")
	}
	mRad1, _ := sdev.GPUMetrics()
	// Step uploads ONLY one compact 480x240 rain layer (~460 KB) + 60 px top band (~230 KB), never full 1.8 MB frame + ground!
	if delta := mRad1.UploadBytes - mRad0.UploadBytes; delta > 900*1024 {
		t.Fatalf("Layered GPU Radar step uploaded %d bytes, want < 900 KB (ground must stay cached)", delta)
	}
	d.gpuUI.resetMedia(sdev)
	if resBytes := sdev.FXTexResidentBytes(); resBytes != 0 {
		t.Fatalf("resetMedia left %d resident bytes, want 0", resBytes)
	}

	// GPU Camera: (1) RGBA FrameSeq dedup skips unchanged frame uploads; (2) NV12 live stream
	// presents via GPU with SkipOverlay reuse + CPU fallback renders real frame (no blank flash).
	camImg := image.NewRGBA(image.Rect(0, 0, 640, 360))
	fillCanvas(camImg, color.RGBA{30, 140, 200, 255})
	camScene := scene{
		now:        now,
		phase:      "idle",
		showCamera: true,
		camera: home.CameraView{
			Entity:   "camera.front",
			Name:     "Front",
			View:     7,
			Frame:    camImg,
			FrameSeq: 1,
			Until:    now.Add(time.Minute),
		},
	}
	if _, ok := d.tryGPUUI(camScene, now); !ok || d.gpuUI.prof.lastPath != "camera" {
		t.Fatalf("GPU Camera initial RGBA frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	mCam1, _ := sdev.GPUMetrics()
	// Same FrameSeq + same second: must upload 0 bytes (countdown/lift wake no-op)!
	if _, ok := d.tryGPUUI(camScene, now.Add(50*time.Millisecond)); !ok {
		t.Fatal("GPU Camera unchanged FrameSeq frame failed")
	}
	mCam2, _ := sdev.GPUMetrics()
	if mCam2.UploadBytes != mCam1.UploadBytes {
		t.Fatalf("GPU Camera re-uploaded %d bytes for unchanged FrameSeq=1", mCam2.UploadBytes-mCam1.UploadBytes)
	}
	// Bump FrameSeq: must upload new frame bytes.
	camScene.camera.FrameSeq = 2
	if _, ok := d.tryGPUUI(camScene, now.Add(100*time.Millisecond)); !ok {
		t.Fatal("GPU Camera FrameSeq=2 frame failed")
	}
	mCam3, _ := sdev.GPUMetrics()
	if mCam3.UploadBytes <= mCam2.UploadBytes {
		t.Fatalf("GPU Camera did not upload when FrameSeq incremented (%d -> %d)", mCam2.UploadBytes, mCam3.UploadBytes)
	}

	// NV12 live camera stream path using a REAL memfd swNV12Slot: exercises actual PresentMM21Slot,
	// strict VideoSkipOverlay (CanvasSeq unchanged!), ESTALE re-registration recovery, Talk/button
	// overlay key invalidation, and CPU NV12 fallback rendering.
	nvW, nvH := 320, 180
	nvPix := make([]byte, nvW*nvH*3/2)
	for i := 0; i < nvW*nvH; i++ {
		nvPix[i] = 63 // BT.709 limited red Y
	}
	for i := nvW * nvH; i+1 < len(nvPix); i += 2 {
		nvPix[i] = 102   // U
		nvPix[i+1] = 240 // V
	}
	nvFr, closeNV, err := video.NewCameraNV12SlotFrameForTest(nvPix, nvW, nvH, nvW, nvH, 640, 360, true, false)
	if err != nil {
		t.Fatalf("NewCameraNV12SlotFrameForTest: %v", err)
	}
	defer closeNV()
	camNVScene := scene{
		now:        now,
		phase:      "idle",
		showCamera: true,
		camera: home.CameraView{
			Entity:   "camera.front",
			Name:     "Front",
			View:     8,
			NV12:     nvFr,
			FrameSeq: 1,
			Until:    now.Add(time.Minute),
		},
	}
	if _, ok := d.tryGPUUI(camNVScene, now); !ok || !d.gpuUI.cam.nv12Active {
		t.Fatalf("GPU NV12 Camera initial slot frame failed: ok=%v nv12Active=%v", ok, d.gpuUI.cam.nv12Active)
	}
	if d.gpuUI.cam.slotGPU == 0 {
		t.Fatal("GPU NV12 Camera did not register real memfd video slot")
	}
	fbNV := readCanvasFB(sdev)
	if cp := fbNV.RGBAAt(dw/2, dh/2); cp.R < 180 || cp.G > 60 {
		t.Fatalf("GPU NV12 Camera center pixel = %+v, want red", cp)
	}
	// Second frame with same ovKey: PresentMM21Slot with VideoSkipOverlay MUST leave CanvasSeq strictly unchanged!
	seqNV1 := sdev.CanvasSeq()
	camNVScene.camera.FrameSeq = 2
	if _, ok := d.tryGPUUI(camNVScene, now.Add(50*time.Millisecond)); !ok {
		t.Fatal("GPU NV12 Camera second slot frame failed")
	}
	if sdev.CanvasSeq() != seqNV1 {
		t.Fatalf("GPU NV12 Camera re-uploaded overlay canvas on unchanged ovKey: CanvasSeq %d -> %d", seqNV1, sdev.CanvasSeq())
	}
	// Force real helper ESTALE by unregistering the slot directly, then verify transparent re-registration
	// (strictly asserting slot re-registration succeeded and did NOT silently fall back to staged PresentMM21).
	var regSlot uint32
	for i := uint32(0); i < gpu.MaxVideoSlots; i++ {
		if d.gpuUI.cam.slotGen[i] != 0 {
			regSlot = i
			break
		}
	}
	sdev.UnregisterVideoSlot(regSlot)
	camNVScene.camera.FrameSeq = 3
	if _, ok := d.tryGPUUI(camNVScene, now.Add(80*time.Millisecond)); !ok {
		t.Fatal("GPU NV12 Camera failed to recover from ESTALE slot eviction")
	}
	if d.gpuUI.cam.slotGen[regSlot] == 0 || len(d.gpuUI.cam.nv12Stage) != 0 {
		t.Fatalf("ESTALE recovery fell back to staging instead of re-registering slot %d: slotGen=%d stageLen=%d",
			regSlot, d.gpuUI.cam.slotGen[regSlot], len(d.gpuUI.cam.nv12Stage))
	}
	// Verify Talk countdown (s.talk.Left) and button armed state invalidate cameraOverlayKey.
	talkA := camNVScene
	talkA.talk = talkback.State{Entity: "camera.front", Phase: talkback.Talking, Left: 45 * time.Second}
	talkB := talkA
	talkB.talk.Left = 44 * time.Second
	if cameraOverlayKey(talkA, r, talkA.camera, true, false, false, 0) == cameraOverlayKey(talkB, r, talkB.camera, true, false, false, 0) {
		t.Fatal("cameraOverlayKey ignored Talk countdown s.talk.Left change")
	}
	btnA := camNVScene
	btnA.camButtons = []camButtonFace{{label: "Gate", armed: false}}
	btnB := camNVScene
	btnB.camButtons = []camButtonFace{{label: "Gate", armed: true}}
	if cameraOverlayKey(btnA, r, btnA.camera, true, false, false, 0) == cameraOverlayKey(btnB, r, btnB.camera, true, false, false, 0) {
		t.Fatal("cameraOverlayKey ignored camButton armed state change")
	}
	// CPU fallback (e.g. during press/screenshot) must draw real NV12 pixels when Frame == nil.
	rCamCPU := newRenderer(image.NewRGBA(image.Rect(0, 0, dw, dh)))
	rCamCPU.useFont()
	rCamCPU.cameraView(camNVScene, camNVScene.camera)
	if cp := rCamCPU.dst.RGBAAt(dw/2, dh/2); cp.R < 180 || cp.G > 60 {
		t.Fatalf("CPU NV12 Camera fallback center pixel = %+v, want red", cp)
	}
	// Stale NV12 lease failure (released slot) with unchanged overlay retains the live GPU presentation
	// for 16 ms instead of flashing blank via CPU, while a privacy/overlay change still falls back immediately.
	closeNV()
	if wait, ok := d.tryGPUUI(camNVScene, now.Add(110*time.Millisecond)); !ok || wait != 16*time.Millisecond {
		t.Fatalf("stale NV12 lease with unchanged overlay should retain presentation (16ms): ok=%v wait=%v", ok, wait)
	}
	camNVPrivacy := camNVScene
	camNVPrivacy.muted = true
	if _, ok := d.tryGPUUI(camNVPrivacy, now.Add(120*time.Millisecond)); ok {
		t.Fatal("stale NV12 lease must NOT retain old presentation when privacy/overlay state changes")
	}
	d.gpuUI.resetCamera(sdev)
	if d.gpuUI.cam.nv12Active || d.gpuUI.cam.slotGPU != 0 {
		t.Fatal("resetCamera did not clear nv12Active and registered video slots")
	}

	// Drawer over a static photo clock must stay on GPU past underFor (1 s) within the same minute,
	// while a running timer disqualifies drawerUnderStatic so the ticking countdown refreshes.
	photoBG := image.NewRGBA(image.Rect(0, 0, dw, dh))
	fillCanvas(photoBG, color.RGBA{35, 50, 70, 255})
	drwStaticAt := time.Date(2026, 12, 20, 14, 30, 5, 0, time.Local)
	drwStatic := scene{
		now:        drwStaticAt,
		phase:      "idle",
		showDrawer: true,
		drawerTab:  drawerCameras,
		style:      styleFacts{kind: styleWeather, chosen: true},
		slideshow:  photoBG,
		cameras:    []config.Camera{{Entity: "camera.front", Name: "Front"}},
	}
	r.draw(drwStatic) // populates r.under at 14:30:05
	drwLater := drwStatic
	drwLater.now = drwStaticAt.Add(4 * time.Second) // 14:30:09: past 1 s underFor, same minute!
	if _, ok := d.tryGPUUI(drwLater, drwLater.now); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Drawer over static photo clock fell back to CPU at +4 s: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	drwTimer := drwLater
	drwTimer.timers = []timer.Countdown{{Name: "Tea", Left: 30 * time.Second, Total: time.Minute, Active: true}}
	if drawerUnderStatic(drwTimer, r, drwTimer.now) {
		t.Fatal("drawerUnderStatic returned true with an active running timer")
	}
	drwAlert := drwLater
	drwAlert.alerts.Here = []home.Alert{{Event: "Storm Warning"}}
	if drawerUnderStatic(drwAlert, r, drwAlert.now) {
		t.Fatal("drawerUnderStatic returned true with an active weather alert badge")
	}
	drwNamed := drwLater
	drwNamed.style.named = "Weather"
	if drawerUnderStatic(drwNamed, r, drwNamed.now) {
		t.Fatal("drawerUnderStatic returned true with a transient style name label")
	}
	mutedClock := scene{now: drwStaticAt, phase: "idle", muted: true, unlitMute: true}
	if gpuSlideBackdropOK(mutedClock) {
		t.Fatal("gpuSlideBackdropOK accepted a canvas with a baked header pill")
	}
	// Dynamic-to-static transition (canvas_tex path): a previously rendered non-static canvas
	// (canvasStatic == false) must NOT become 15 s-eligible even if the drawer opens after the
	// dynamic badge clears. Also verify minute rollover rejects an older rendered canvas.
	d.gpuUI.markCanvasFresh(sdev.GPUFXGen(), sdev.CanvasSeq(), true)
	d.gpuUI.setCanvasClockMeta(true, drwStaticAt.Truncate(time.Minute))
	drwNextMin := drwStatic
	drwNextMin.now = drwStaticAt.Add(time.Minute)
	if d.gpuUI.shouldSlideDrawer(drwNextMin, sdev.GPUFXGen(), sdev.CanvasSeq(), true) {
		t.Fatal("shouldSlideDrawer accepted a canvas rendered in the previous minute")
	}
	d.gpuUI.markCanvasFresh(sdev.GPUFXGen(), sdev.CanvasSeq(), true)
	d.gpuUI.setCanvasClockMeta(false, drwStaticAt.Truncate(time.Minute))
	d.gpuUI.drawerWasOpen = false
	d.gpuUI.drawerCanvasSeq = 0
	if _, ok := d.tryGPUUI(drwStatic, drwStaticAt); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Drawer open over canvas failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.drawerCanvasSeq == 0 {
		t.Fatal("Drawer open over fresh canvas fell back to r.under instead of using canvas_tex")
	}
	if d.gpuUI.drawerCanvasStatic {
		t.Fatal("drawerCanvasStatic was true despite canvasStatic == false at render time")
	}
	// Dynamic-to-static transition (r.under path): backdrop captured WITH a dynamic timer must NOT
	// qualify for 15 s retention once the timer disappears (r.under.static must be false!).
	drwDyn := drwStatic
	drwDyn.now = drwStaticAt.Add(10 * time.Second)
	drwDyn.timers = []timer.Countdown{{Name: "Tea", Left: 30 * time.Second, Total: time.Minute, Active: true}}
	r.under = underKept{} // force fresh capture
	r.draw(drwDyn)
	if r.under.static {
		t.Fatal("r.under.static was true for a backdrop captured with an active running timer")
	}
	drwAfterDyn := drwStatic
	drwAfterDyn.now = drwDyn.now.Add(4 * time.Second) // timer gone, past 1 s underFor, same minute
	d.gpuUI.drawerCanvasSeq = 0                       // exercise r.under path
	if _, ok := d.tryGPUUI(drwAfterDyn, drwAfterDyn.now); ok {
		t.Fatal("Drawer retained a previously-dynamic backdrop past underFor after timer vanished")
	}

	// Voice Face-Turn and TurnVis must NOT repaint/re-upload their background on 30 fps s.said
	// ticks while the visible reply page hasn't turned, and MUST repaint when a multi-page reply turns.
	faceScene := scene{
		now:   now,
		phase: "replying",
		reply: "It is twenty degrees and partly cloudy today.",
		said:  0.10,
		eq:    &eqView{style: "face", phase: "replying"},
	}
	if _, ok := d.tryGPUUI(faceScene, now); !ok || d.gpuUI.prof.lastPath != "face_turn" {
		t.Fatalf("GPU Face initial frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	mFace1, _ := sdev.GPUMetrics()
	faceKey1 := d.gpuUI.turn.visKey
	for _, said := range []float64{0.35, 0.65, 0.95} {
		faceScene.said = said
		if _, ok := d.tryGPUUI(faceScene, now.Add(33*time.Millisecond)); !ok {
			t.Fatalf("GPU Face frame at said=%.2f failed", said)
		}
	}
	mFace2, _ := sdev.GPUMetrics()
	if mFace2.UploadBytes != mFace1.UploadBytes || d.gpuUI.turn.visKey != faceKey1 {
		t.Fatalf("GPU Face repainted on same-page s.said ticks: upload delta=%d bytes", mFace2.UploadBytes-mFace1.UploadBytes)
	}
	// Multi-page reply MUST update visKey when s.said advances to a later page.
	longReply := strings.Repeat("The weather across the valley remains mild with light coastal breezes. ", 25)
	faceScene.reply = longReply
	faceScene.said = 0.0
	if _, ok := d.tryGPUUI(faceScene, now); !ok {
		t.Fatal("GPU Face long reply page 0 failed")
	}
	longKey0 := d.gpuUI.turn.visKey
	faceScene.said = 0.95
	if _, ok := d.tryGPUUI(faceScene, now.Add(33*time.Millisecond)); !ok {
		t.Fatal("GPU Face long reply last page failed")
	}
	if d.gpuUI.turn.visKey == longKey0 {
		t.Fatal("GPU Face visKey did not change when multi-page reply turned pages")
	}
	// Bars TurnVis: same-page s.said ticks must upload only tiny 128 B bands, never a full background.
	barsScene := scene{
		now:   now,
		phase: "replying",
		reply: "All lights are off.",
		said:  0.10,
		eq:    &eqView{style: "bars", phase: "replying"},
	}
	if _, ok := d.tryGPUUI(barsScene, now); !ok || d.gpuUI.prof.lastPath != "turn_vis" {
		t.Fatalf("GPU TurnVis bars initial frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	mBars1, _ := sdev.GPUMetrics()
	barsKey1 := d.gpuUI.turn.visKey
	barsScene.said = 0.80
	if _, ok := d.tryGPUUI(barsScene, now.Add(33*time.Millisecond)); !ok {
		t.Fatal("GPU TurnVis bars second frame failed")
	}
	mBars2, _ := sdev.GPUMetrics()
	if d.gpuUI.turn.visKey != barsKey1 || mBars2.UploadBytes-mBars1.UploadBytes > 1024 {
		t.Fatalf("GPU TurnVis repainted background on same-page s.said tick: delta=%d bytes", mBars2.UploadBytes-mBars1.UploadBytes)
	}

	// (e) Section 4 Gate #4: Mid-flight GPU helper crash recovery + GPU re-entry!
	//     Kill the live helper mid-session, verify tryGPUUI cleanly falls back to CPU, CPU Present
	//     drops UsingGPU, and once the retry window elapses GPU recovers and tryGPUUI runs again.
	if !sdev.UsingGPU() {
		t.Fatal("expected GPU active before crash injection")
	}
	genBefore := sdev.GPUFXGen()
	gpu.Stop(errors.New("simulated mid-flight SIGKILL"))
	if _, ok := d.tryGPUUI(sCatA, now); ok {
		t.Fatal("tryGPUUI unexpectedly succeeded after helper death")
	}
	r.draw(scene{now: now, phase: "idle"})
	if err := sdev.Present(); err != nil {
		t.Fatalf("CPU fallback Present failed after helper death: %v", err)
	}
	if sdev.UsingGPU() {
		t.Fatal("screen.Device still reports UsingGPU after CPU fallback Present")
	}
	// Wait past the 30 ms test retry backoff and present again so screen.Device re-opens the GPU.
	time.Sleep(60 * time.Millisecond)
	if err := sdev.Present(); err != nil {
		t.Fatalf("Present after GPU retry window failed: %v", err)
	}
	if !sdev.UsingGPU() {
		t.Fatal("screen.Device did not re-enter GPU mode after retry window")
	}
	if genAfter := sdev.GPUFXGen(); genAfter == 0 || genAfter == genBefore {
		t.Fatalf("GPUFXGen after recovery = %d (before=%d), want fresh non-zero generation", genAfter, genBefore)
	}
	if _, ok := d.tryGPUUI(sCatA, now); !ok || d.gpuUI.prof.lastPath != "settings" {
		t.Fatalf("tryGPUUI failed to recover after GPU re-entry: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
}

// TestDrawnDashboardMeasureZonesMatchCPU verifies that dashVisMode=1 (used by Show and Spot GPU
// Drawn Dashboard measure passes) records the EXACT same tap zones as CPU dashVisMode=0 across
// every block type (Tiles, Pictures, Rows, Forecast, Picture, Picture+Elements, Text, Graph, Gauge).
func TestDrawnDashboardMeasureZonesMatchCPU(t *testing.T) {
	tapA := &dashboard.Action{Service: "light.toggle"}
	tapB := &dashboard.Action{Service: "switch.toggle"}
	picImg := image.NewRGBA(image.Rect(0, 0, 320, 180))
	fillCanvas(picImg, color.RGBA{50, 90, 130, 255})

	sec := dashboard.Section{
		Blocks: []dashboard.Block{
			{Heading: "All Blocks"},
			{Tiles: []dashboard.Tile{
				{Entity: "light.one", Name: "One", Icon: "lamp", On: true, Tap: tapA},
				{Entity: "climate.hall", Name: "Hall", Icon: "thermometer", Value: "21°"},
				{Entity: "sensor.temp", Name: "Temp", Icon: "thermometer", Value: "20°"}, // non-interactive
			}},
			{Pictures: []dashboard.Picture{
				{Image: picImg, Name: "Cam 1", Tap: tapA},
				{Image: picImg, Name: "Cam 2", Tap: tapB},
			}},
			{Title: "Entities", Rows: []dashboard.Tile{
				{Entity: "switch.fan", Name: "Fan", Icon: "fan", Tap: tapB},
				{Entity: "media_player.tv", Name: "TV", Icon: "television"},
			}},
			{Forecast: &dashboard.Forecast{
				Current:   true,
				Name:      "Weather",
				Icon:      "weather-sunny",
				Condition: "Sunny",
				Temp:      "20°",
				Tap:       tapA,
			}},
			{Title: "Note", Text: []string{"Non-interactive markdown text"}},
			{Graph: &dashboard.Graph{Name: "Power", Icon: "flash", Value: "3 W", High: 3, Points: []float64{1, 2, 3}}},
			{Gauge: &dashboard.Gauge{Name: "CPU", Value: "42%", Frac: 0.42}},
			{Picture: &dashboard.Picture{
				Image: picImg,
				Name:  "Floorplan",
				Elements: []dashboard.Element{
					{X: 0.25, Y: 0.5, ShiftX: -0.5, ShiftY: -0.5, Icon: "lamp", Tap: tapA},
					{X: 0.75, Y: 0.5, ShiftX: -0.5, ShiftY: -0.5, Label: "21°", Tap: tapB},
				},
			}},
			{Picture: &dashboard.Picture{Image: picImg, Name: "Plain Pic", Tap: tapB}},
		},
	}

	// Render into a tall canvas at dashVisMode=3 (draw all blocks inside dst.Rect while clamping
	// graph/picture-elements heights to r.h=480) so every block draws and records its exact zones.
	cpuCanvas := image.NewRGBA(image.Rect(0, 0, 960, 4000))
	rCPU := newRenderer(cpuCanvas)
	rCPU.w, rCPU.h = 960, 480
	rCPU.useFont()
	rCPU.dashVisMode = 3
	pal := rCPU.palette(dashboard.Theme{})
	var cpuTiles []dashTile
	cpuH := rCPU.section(sec, 20, 20, 440, pal, dashAdjusting{}, &cpuTiles)
	rCPU.dashVisMode = 0

	rMeas := newRenderer(image.NewRGBA(image.Rect(0, 0, 960, 480)))
	rMeas.useFont()
	rMeas.dashVisMode = 1
	var measTiles []dashTile
	measH := rMeas.section(sec, 20, 20, 440, pal, dashAdjusting{}, &measTiles)
	rMeas.dashVisMode = 0

	if measH != cpuH {
		t.Fatalf("section height mismatch: dashVisMode=1 got %d, CPU got %d", measH, cpuH)
	}
	if len(measTiles) != len(cpuTiles) || len(measTiles) < 9 {
		t.Fatalf("zone count mismatch: dashVisMode=1 got %d, CPU got %d (want >=9)", len(measTiles), len(cpuTiles))
	}
	for i := range cpuTiles {
		if measTiles[i].r != cpuTiles[i].r || measTiles[i].entity != cpuTiles[i].entity || measTiles[i].name != cpuTiles[i].name {
			t.Errorf("zone[%d] mismatch:\n  meas: %+v\n   cpu: %+v", i, measTiles[i], cpuTiles[i])
		}
	}
}
