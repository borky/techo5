//go:build spot

package display

import (
	"errors"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
}
