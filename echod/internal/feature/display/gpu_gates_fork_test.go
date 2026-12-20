//go:build !dot && !spot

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

	"github.com/HuskerMinion/techo5/echod/internal/feature/alarm"
	"github.com/HuskerMinion/techo5/echod/internal/feature/notify"
	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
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
	d.gpuUI.resetDrawer(d.dev)
	if d.gpuUI.texOwner[fxSlotBlurA] != fxOwnerNone || d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerNone {
		t.Fatalf("resetDrawer did not release blur slots: (%v, %v)", d.gpuUI.texOwner[fxSlotBlurA], d.gpuUI.texOwner[fxSlotBlurB])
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

	// (d) Section 4 Gate #4: Mid-flight GPU helper crash recovery + GPU re-entry!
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
