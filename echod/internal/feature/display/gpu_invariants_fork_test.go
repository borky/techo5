//go:build !dot && !spot && !panel && linux

package display

import (
	"fmt"
	"image"
	"image/color"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/timer"
	"github.com/HuskerMinion/techo5/echod/internal/feature/ytapp"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

// TestRendererHitFieldsClassified is a merge tripwire: every image.Rectangle or zone slice field
// on renderer (and embedded paint) must be classified below so any new tap-target field added by
// upstream fails loudly until GPU cached pages know whether to capture/publish/clear it.
func TestRendererHitFieldsClassified(t *testing.T) {
	known := map[string]string{
		// Page hit geometry captured/published by cached GPU pages (clockPageHits, board/sheet/yt/deck/camera):
		"renderer.portalPill":    "page-or-overlay",
		"renderer.deckZones":     "page-deck",
		"renderer.deckClose":     "page-deck",
		"renderer.ytZones":       "page-ytapp",
		"renderer.weatherAt":     "page-clock",
		"renderer.tempAt":        "page-clock",
		"renderer.badgeAt":       "page-clock",
		"renderer.dateAt":        "page-clock",
		"renderer.timersAt":      "page-clock-or-overlay",
		"renderer.nextAt":        "page-clock",
		"renderer.nextCardAt":    "page-clock",
		"renderer.cameraSoundAt": "page-camera",
		"renderer.cameraTalkAt":  "page-camera",
		"renderer.drawnSound":    "page-camera",
		"renderer.drawnTalk":     "page-camera",
		"renderer.drawnButtons":  "page-camera",
		"paint.zones":            "page-sheet-drawer-picker",
		"paint.pending":          "page-scratch",
		"paint.npBarRect":        "page-nowplaying",
		"paint.rowCard":          "page-scratch",
		"paint.colorZones":       "page-controls",
		"paint.colorCard":        "page-controls",
		"paint.mediaZones":       "page-sheet",
		"paint.mediaCard":        "page-sheet",

		// Mode B overlay hit geometry managed by commitModeBOverlay / clearGPUOverlays:
		"renderer.callBarAt":   "overlay",
		"renderer.hangAt":      "overlay",
		"renderer.callBarNext": "overlay-scratch",
		"renderer.hangNext":    "overlay-scratch",
		"renderer.skipDrawn":   "overlay-scratch",
		"renderer.skipAt":      "overlay",
		"renderer.popupAt":     "overlay",
		"paint.captionsAt":     "overlay",
		"paint.longerAt":       "overlay",

		// Nested addonDrawn hit structs:
		"renderer.addon.pageAt":       "page-addon",
		"renderer.addon.pageAt.close": "page-addon",
		"renderer.addon.faceAt":       "page-addon-face",
		"renderer.addon.cardAt":       "page-clock",
		"renderer.addon.cardAt.box":   "page-clock",

		// CPU-only / video / radar / hotspot / dashboard layout fields not cached behind Mode B GPU pages:
		"renderer.videoZones":      "video",
		"renderer.videoOver":       "video",
		"renderer.cameraButtonsAt": "page-camera",
		"renderer.pillsAt":         "page-radar",
		"renderer.reviewAt":        "overlay-turn",
		"renderer.secrets":         "cpu-hotspot-mask",
		"paint.zoneAnim":           "page-sheet-drawer-picker-anim",
		"paint.footAt":             "page-clock-layout-int",
		"paint.roomsAt":            "page-rooms",
		"paint.roomsAt.zones":      "page-rooms",
	}

	rectType := reflect.TypeOf(image.Rectangle{})
	var checkStruct func(prefix string, rt reflect.Type, depth int)
	checkStruct = func(prefix string, rt reflect.Type, depth int) {
		if depth > 2 {
			return
		}
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			if f.Anonymous {
				continue
			}
			ft := f.Type
			key := prefix + "." + f.Name
			isRect := ft == rectType || (ft.Kind() == reflect.Slice && ft.Elem() == rectType)
			isZone := strings.Contains(strings.ToLower(f.Name), "zone") ||
				(ft.Kind() == reflect.Slice && strings.Contains(strings.ToLower(ft.Elem().Name()), "zone"))
			isAt := strings.HasSuffix(f.Name, "At")
			if isRect || isZone || isAt {
				if _, ok := known[key]; !ok {
					t.Errorf("unclassified hit/rect field %q (type %s): classify in TestRendererHitFieldsClassified and wire into GPU hit capture/publish if needed", key, ft)
				}
			}
			// Recurse into nested hit-holder structs (such as renderer.addon / addonDrawn) so new
			// nested *At or Rectangle fields are caught too.
			if ft.Kind() == reflect.Struct && ft != rectType && ft != reflect.TypeOf(time.Time{}) &&
				(strings.Contains(strings.ToLower(f.Name), "addon") || isAt) {
				checkStruct(key, ft, depth+1)
			}
		}
	}
	checkStruct("renderer", reflect.TypeOf(renderer{}), 0)
	checkStruct("paint", reflect.TypeOf(paint{}), 0)
}

// TestGPUWarmEqualsColdInvariants runs real Mesa llvmpipe warm-vs-cold pixel, hit-rect, upload
// budget, and slot-eviction checks across all Phase 1 architectural primitives and Round 1 +
// consultation defects:
//   - I1/I2/I4: Photo Clock (with alert badge + weather + date) -> Drawer -> Close -> warm == cold
//     with exact 0 pixel diff, restored badgeAt/weatherAt/dateAt, and 0-upload badge SDF press.
//   - Rain color parity in frozen Storm Photo Clock Drawer backdrop (fxProgSpecs preserves p[0]).
//   - Drawer Picker ("skin" multi-col + "nightfromh" scrollable) over GPU-frozen Photo Clock Drawer
//     with zero CPU r.under fallback, pixel parity vs CPU, and 0-upload return to Drawer.
//   - Settings picker closes -> t3 freeze released (0 leaked 4 MB t3 after exiting Settings).
//   - Drawer close skipped when running timers exist (!perMinute) so no stale countdown flashes.
//   - Drawer slide-out final frame clears right-edge shadow completely (0 shadow sliver).
//   - Screensaver clock advances while streaming (empty clockFrameKey fallback).
//   - YouTube muted -> Drawer -> unmute leaves 0 stale red header pixels in frozen t3.
//   - Deck press excluded from frozen t3 (pressQuads) and transition frame clears lastLive.
//   - I5: Releasing t3/t7/t8 mid-session recovers cleanly with exact warm == cold parity.
func TestGPUWarmEqualsColdInvariants(t *testing.T) {
	for _, panel := range []struct {
		name   string
		dw, dh int
	}{
		{"show5", 960, 480},
		{"show8", 1280, 800},
	} {
		t.Run(panel.name, func(t *testing.T) {
			runGPUWarmEqualsColdInvariants(t, panel.dw, panel.dh)
		})
	}
}

func runGPUWarmEqualsColdInvariants(t *testing.T, dw, dh int) {
	useConfig(t, "")
	d, fbPath := startTestGPULLVMPipe(t, dw, dh)
	now := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)

	readFB := func() []byte {
		d.dev.Settle()
		b, err := os.ReadFile(fbPath)
		if err != nil {
			t.Fatalf("read fb: %v", err)
		}
		return b
	}

	photo := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			photo.SetRGBA(x, y, color.RGBA{
				R: uint8(35 + x*120/dw),
				G: uint8(85 + y*115/dh),
				B: uint8(165),
				A: 255,
			})
		}
	}

	// --- 1. Photo Clock (alert badge + weather) -> Drawer -> Close: I1 + I2 + I4 ---
	sClock := scene{
		now:       now,
		phase:     "idle",
		slideshow: photo,
		weather:   home.Weather{Condition: "sunny", Temp: "72°"},
		alerts: home.AlertView{
			Here: []home.Alert{{
				ID: "a1", Event: "Wind Advisory", Severity: "Moderate",
				Ends: now.Add(time.Hour), Color: color.RGBA{230, 140, 40, 255},
			}},
		},
	}
	if _, ok := d.tryGPUUI(sClock, now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("cold photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbColdClock := readFB()
	badgeBefore := d.r.alertBadgeAt()
	if badgeBefore.Empty() {
		t.Fatal("expected non-empty alert badge hit rect on photo clock")
	}

	// Open Drawer over photo clock (freezes slide_static into t3 -> Kawase blur t8).
	sDrw := sClock
	sDrw.showDrawer = true
	if _, ok := d.tryGPUUI(sDrw, now.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("open Drawer over photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	// Settle Drawer past 100 ms slide-in so drawerLive receipt is captured over t8.
	if _, ok := d.tryGPUUI(sDrw, now.Add(220*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("settled Drawer over photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if !d.gpuUI.drawerLive.valid || d.gpuUI.drawerLive.page != gpuPageDrawer {
		t.Fatal("expected settled Drawer to record drawerLive receipt")
	}
	// Verify Drawer cleared badgeAt while open (confirming the exact hazard MF1 guards against).
	if !d.r.alertBadgeAt().Empty() {
		t.Fatalf("expected Drawer clearAlerts to wipe badgeAt while open, got %v", d.r.alertBadgeAt())
	}

	// --- 2. Drawer Picker over GPU-frozen Drawer (Astra MF3: zero CPU r.under!) ---
	if d.r.under.gen != 0 {
		t.Fatalf("expected r.under.gen == 0 for GPU-frozen Drawer, got %d", d.r.under.gen)
	}
	for _, pickID := range []string{"skin", "nightfromh"} {
		sDrwPick := sDrw
		sDrwPick.drawerPick = pickID
		if _, ok := d.tryGPUUI(sDrwPick, now.Add(240*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer_picker" {
			t.Fatalf("Astra MF3: Drawer picker %q over GPU-frozen Drawer failed: ok=%v path=%q", pickID, ok, d.gpuUI.prof.lastPath)
		}
		if d.r.under.gen != 0 {
			t.Fatalf("Astra MF3: Drawer picker %q required CPU r.under", pickID)
		}
		if d.gpuUI.freeze.page != gpuPageDrawer || d.gpuUI.texOwner[fxSlotModal] != fxOwnerPicker {
			t.Fatalf("Astra MF3: Drawer picker %q did not use t3 drawer freeze + t6 card: freeze=%v t6=%v",
				pickID, d.gpuUI.freeze.page, d.gpuUI.texOwner[fxSlotModal])
		}
		fbPick := readFB()
		// Verify picker card is visibly drawn near center (not blank/dimmed-only).
		centerDiff := 0
		for y := dh/2 - 60; y < dh/2+60; y += 4 {
			for x := dw/2 - 120; x < dw/2+120; x += 4 {
				c := readFBColor(fbPick, dw, dh, x, y)
				if int(c.R)+int(c.G)+int(c.B) > 60 {
					centerDiff++
				}
			}
		}
		if centerDiff < 100 {
			t.Fatalf("Astra MF3: Drawer picker %q center appears blank (%d lit samples)", pickID, centerDiff)
		}
	}
	// Close Drawer picker back to Drawer: t3 drawer freeze must be released and Drawer t4/t5 stay hot.
	if _, ok := d.tryGPUUI(sDrw, now.Add(260*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("return from Drawer picker to Drawer failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.texOwner[fxSlotModal] == fxOwnerPicker {
		t.Fatal("closing Drawer picker left t6 owned by fxOwnerPicker")
	}

	// --- 3. Close Drawer back to Photo Clock: check slide-out final frame (Astra SF2) + I1/I2/I4 ---
	// First re-open clean photo clock -> Drawer so slide_static t1 is hot (scrollable Drawer picker
	// used t1 above), then close Drawer to test full slide-out + hit-rect restoration.
	if _, ok := d.tryGPUUI(sClock, now.Add(300*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("restore photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(sDrw, now.Add(320*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("re-open Drawer failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(sDrw, now.Add(520*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("settle re-opened Drawer failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	// Start close at +536 ms, then sample final slide-out frame right before completion (+624 ms = 88 ms).
	if _, ok := d.tryGPUUI(sClock, now.Add(536*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer_close" {
		t.Fatalf("expected drawer_close on close, got ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(sClock, now.Add(624*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer_close" {
		t.Fatalf("expected drawer_close near end, got ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbSlideEnd := readFB()
	// Astra SF2: rightmost 16 px must not have a dark shadow sliver (> 12/255 darker than photo clock).
	darkSliverPx := 0
	for y := 40; y < dh-40; y += 2 {
		for x := dw - 16; x < dw; x++ {
			a := readFBColor(fbColdClock, dw, dh, x, y)
			b := readFBColor(fbSlideEnd, dw, dh, x, y)
			if int(a.R)-int(b.R) > 15 || int(a.G)-int(b.G) > 15 || int(a.B)-int(b.B) > 15 {
				darkSliverPx++
			}
		}
	}
	if darkSliverPx > 0 {
		t.Fatalf("Astra SF2: Drawer slide-out final frame left %d dark shadow-sliver pixels along right edge", darkSliverPx)
	}

	// Finish close (+700 ms) -> cached slide_static must match cold clock EXACTLY (I1) and restore badgeAt (I2)!
	mBeforeWarm, _ := d.dev.GPUMetrics()
	if _, ok := d.tryGPUUI(sClock, now.Add(700*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("post-close slide_static failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbWarmClock := readFB()
	mAfterWarm, _ := d.dev.GPUMetrics()
	if mAfterWarm.UploadBytes != mBeforeWarm.UploadBytes {
		t.Fatalf("I4: returning from Drawer to cached photo clock uploaded %d bytes, want 0", mAfterWarm.UploadBytes-mBeforeWarm.UploadBytes)
	}
	if diff := countChangedBytes(fbColdClock, fbWarmClock); diff != 0 {
		t.Fatalf("I1: warm photo clock after Drawer close differed by %d pixels from cold frame, want 0", diff)
	}
	badgeAfter := d.r.alertBadgeAt()
	if badgeAfter != badgeBefore {
		t.Fatalf("I2 (Astra/Opus MF1): alert badge hit rect after Drawer close = %v, want %v", badgeAfter, badgeBefore)
	}
	// Pressing the restored alert badge must highlight via 0-upload GPU SDF!
	sBadgePress := sClock
	sBadgePress.press = pressView{
		on: true, down: true, since: now,
		at: image.Pt((badgeAfter.Min.X+badgeAfter.Max.X)/2, (badgeAfter.Min.Y+badgeAfter.Max.Y)/2),
	}
	if _, ok := d.tryGPUUI(sBadgePress, now.Add(720*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("I2: badge press after Drawer close failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbBadgePress := readFB()
	mAfterPress, _ := d.dev.GPUMetrics()
	if mAfterPress.UploadBytes != mAfterWarm.UploadBytes {
		t.Fatalf("I4: badge press after Drawer close uploaded %d bytes, want 0", mAfterPress.UploadBytes-mAfterWarm.UploadBytes)
	}
	badgeChanged := 0
	for y := badgeAfter.Min.Y; y < badgeAfter.Max.Y; y++ {
		for x := badgeAfter.Min.X; x < badgeAfter.Max.X; x++ {
			if readFBColor(fbWarmClock, dw, dh, x, y) != readFBColor(fbBadgePress, dw, dh, x, y) {
				badgeChanged++
			}
		}
	}
	if badgeChanged < 50 {
		t.Fatalf("I2 (Astra/Opus MF1): alert badge press after Drawer close only changed %d px, want >= 50", badgeChanged)
	}

	// --- 4. Storm Photo Clock -> Drawer freeze: rain must NOT turn black (Astra/Opus MF2) ---
	sStorm := sClock
	sStorm.artFx = fxStorm
	if _, ok := d.tryGPUUI(sStorm, now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("storm photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbStormLive := readFB()
	sStormDrw := sStorm
	sStormDrw.showDrawer = true
	if _, ok := d.tryGPUUI(sStormDrw, now.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Drawer over storm photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbStormFrozen := readFB()
	// Sample the left half (uncovered by Drawer): rain drops in frozen t3 must NOT be darker than
	// live frame by >15/255 across the rainfield (black rain bug caused >8000 pixels >12/255 darker).
	blackRainPx := 0
	for y := 60; y < dh-60; y += 2 {
		for x := 40; x < dw/2-60; x += 2 {
			live := readFBColor(fbStormLive, dw, dh, x, y)
			frz := readFBColor(fbStormFrozen, dw, dh, x, y)
			// Live frame is un-dimmed; first slide-in frame starts at dim=1.0 -> dim=0.45 over 100 ms.
			// Compare brightness ratio against local photo color: black rain drops well below 40% of photo.
			if int(frz.R)+int(frz.G)+int(frz.B) < 35 && int(live.R)+int(live.G)+int(live.B) > 120 {
				blackRainPx++
			}
		}
	}
	if blackRainPx > 20 {
		t.Fatalf("Astra/Opus MF2: frozen storm Drawer backdrop has %d near-black rain pixels, want <= 20", blackRainPx)
	}

	// --- 5. Running timer on Photo Clock -> Drawer close & Volume slider checks (Opus SF1/SF4, Astra SF2) ---
	sTimerClock := sClock
	sTimerClock.timers = []timer.Countdown{{ID: "t1", Name: "Tea", Left: 45 * time.Second, Total: time.Minute, Active: true}}
	if _, ok := d.tryGPUUI(sTimerClock, now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("timer photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	// Opus SF1: Volume slider over photo clock with running timer must NOT freeze stale countdown.
	sTimerVol := sTimerClock
	sTimerVol.volSlider = volumeSliderView{open: true, target: volumeTarget{name: "Desk", level: 0.4}}
	if page := d.gpuLivePageForScene(sTimerVol, false); page != gpuPageNone {
		t.Fatalf("Opus SF1: gpuLivePageForScene(forDrawer=false) returned %v with running timer, want none", page)
	}
	sTimerDrw := sTimerClock
	sTimerDrw.showDrawer = true
	if _, ok := d.tryGPUUI(sTimerDrw, now.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Drawer over timer photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(sTimerDrw, now.Add(200*time.Millisecond)); !ok {
		t.Fatal("settled Drawer over timer photo clock failed")
	}
	// Close 10 s later: must NOT run drawer_close over stale countdown.
	sTimerClose := sTimerClock
	sTimerClose.now = now.Add(10 * time.Second)
	if d.canStartDrawerClose(sTimerClose, now.Add(10*time.Second)) {
		t.Fatal("Opus SF4: canStartDrawerClose returned true on photo clock with running timer")
	}
	// Astra SF2: Timer started while Drawer was open over a calm photo clock must also skip drawer_close.
	if _, ok := d.tryGPUUI(sClock, now.Add(250*time.Millisecond)); !ok {
		t.Fatal("calm photo clock before Astra SF2 check failed")
	}
	if _, ok := d.tryGPUUI(sDrw, now.Add(270*time.Millisecond)); !ok {
		t.Fatal("Drawer over calm photo clock failed")
	}
	if _, ok := d.tryGPUUI(sDrw, now.Add(450*time.Millisecond)); !ok {
		t.Fatal("settled Drawer over calm photo clock failed")
	}
	sStartedTimer := sClock
	sStartedTimer.timers = []timer.Countdown{{ID: "t2", Name: "Pasta", Left: 30 * time.Second, Total: time.Minute, Active: true}}
	if d.canStartDrawerClose(sStartedTimer, now.Add(466*time.Millisecond)) {
		t.Fatal("Astra SF2: canStartDrawerClose returned true when timer started while Drawer was open")
	}

	// --- 5b. Opus MF1: Add-on card on photo clock retains cardAt.id after Drawer opens and closes ---
	// First settle out of the open Drawer left by 5a.
	d.tryGPUUI(sClock, now.Add(480*time.Millisecond))
	d.tryGPUUI(sClock, now.Add(650*time.Millisecond))
	sAddonClock := sClock
	sAddonClock.addonCard = addonCardOf(sampleHost(t, cardScene()), "meals")
	if _, ok := d.tryGPUUI(sAddonClock, now.Add(700*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("Opus MF1: photo clock with add-on card failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.r.zmu.Lock()
	addonIDBefore, addonBoxBefore := d.r.addon.cardAt.id, d.r.addon.cardAt.box
	d.r.zmu.Unlock()
	if addonIDBefore != "meals" || addonBoxBefore.Empty() {
		t.Fatalf("Opus MF1: expected addon cardAt id=%q non-empty box before Drawer, got id=%q box=%v", "meals", addonIDBefore, addonBoxBefore)
	}
	sAddonDrw := sAddonClock
	sAddonDrw.addonCard = nil // addonCardScene clears s.addonCard while Drawer is up
	sAddonDrw.showDrawer = true
	if _, ok := d.tryGPUUI(sAddonDrw, now.Add(720*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Opus MF1: Drawer over add-on card photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	// Close Drawer: first frame starts drawer_close (100 ms), next settled frame lands on cached slide_static.
	d.tryGPUUI(sAddonClock, now.Add(920*time.Millisecond))
	mAdd0, _ := d.dev.GPUMetrics()
	if _, ok := d.tryGPUUI(sAddonClock, now.Add(1100*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("Opus MF1: return to add-on card photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	mAdd1, _ := d.dev.GPUMetrics()
	if mAdd1.UploadBytes != mAdd0.UploadBytes {
		t.Fatalf("Opus MF1: cached return to add-on card photo clock uploaded %d bytes, want 0", mAdd1.UploadBytes-mAdd0.UploadBytes)
	}
	d.r.zmu.Lock()
	addonIDAfter, addonBoxAfter := d.r.addon.cardAt.id, d.r.addon.cardAt.box
	d.r.zmu.Unlock()
	if addonIDAfter != "meals" || addonBoxAfter != addonBoxBefore {
		t.Fatalf("Opus MF1: add-on cardAt after Drawer close = (%q, %v), want (%q, %v)", addonIDAfter, addonBoxAfter, "meals", addonBoxBefore)
	}

	// --- 6. Settings -> Picker -> Close -> Photo Clock: t3 freeze MUST be released (Opus SF3) ---
	sSheet := scene{now: now, phase: "idle", showSheet: true, sheet: settings{cat: catDisplay}}
	if _, ok := d.tryGPUUI(sSheet, now); !ok || d.gpuUI.prof.lastPath != "settings" {
		t.Fatalf("Settings frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbColdSettings := readFB()
	sSheetPick := sSheet
	sSheetPick.sheet.picker = "theme"
	if _, ok := d.tryGPUUI(sSheetPick, now.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "sheet_picker" {
		t.Fatalf("Settings theme picker failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze || d.gpuUI.freeze.page != gpuPageSettings {
		t.Fatalf("expected Settings t3 freeze while picker open, got owner=%v page=%v",
			d.gpuUI.texOwner[fxSlotFrozen], d.gpuUI.freeze.page)
	}
	mS0, _ := d.dev.GPUMetrics()
	if _, ok := d.tryGPUUI(sSheet, now.Add(32*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "settings" {
		t.Fatalf("return to Settings failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbWarmSettings := readFB()
	mS1, _ := d.dev.GPUMetrics()
	if mS1.UploadBytes != mS0.UploadBytes {
		t.Fatalf("I4: return to Settings uploaded %d bytes, want 0", mS1.UploadBytes-mS0.UploadBytes)
	}
	if diff := countChangedBytes(fbColdSettings, fbWarmSettings); diff != 0 {
		t.Fatalf("I1: warm Settings after picker differed by %d pixels from cold Settings, want 0", diff)
	}
	if d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerNone {
		t.Fatalf("Opus SF3: closing Settings picker leaked t3 freeze (owner=%v)", d.gpuUI.texOwner[fxSlotFrozen])
	}
	if _, ok := d.tryGPUUI(sClock, now.Add(48*time.Millisecond)); !ok {
		t.Fatal("leaving Settings to photo clock failed")
	}
	if d.gpuUI.texOwner[fxSlotFrozen] == fxOwnerFreeze {
		t.Fatal("Opus SF3: leaving Settings leaked frozen t3 texture")
	}

	// --- 7. Screensaver clock ticks while streaming (Opus Consultation Defect #1) ---
	sSaver1 := scene{
		now:                  now,
		phase:                "idle",
		slideshowScreensaver: photo,
		slideshowOverlay:     config.SlideshowOverlaySmall,
		streaming:            true,
	}
	if _, ok := d.tryGPUUI(sSaver1, now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("streaming screensaver frame 1 failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbSaver1 := readFB()
	sSaver2 := sSaver1
	sSaver2.now = now.Add(7 * time.Minute)
	if _, ok := d.tryGPUUI(sSaver2, now.Add(7*time.Minute)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("streaming screensaver frame 2 failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbSaver2 := readFB()
	if diff := countChangedBytes(fbSaver1, fbSaver2); diff < 50 {
		t.Fatalf("Opus Consultation #1: streaming screensaver clock froze after +7 min (%d changed pixels)", diff)
	}

	// --- 8. Astra MF2 / I5 Eviction recovery: release t3/t7/t8 while Drawer is settled and
	// verify exact pixel recovery (must NOT present corrupted 1x1 released textures!) ---
	if _, ok := d.tryGPUUI(sClock, now.Add(8*time.Minute)); !ok {
		t.Fatal("I5: photo clock before eviction failed")
	}
	if _, ok := d.tryGPUUI(sDrw, now.Add(8*time.Minute+16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatal("I5: Drawer open before eviction failed")
	}
	if _, ok := d.tryGPUUI(sDrw, now.Add(8*time.Minute+220*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatal("I5: settled Drawer before eviction failed")
	}
	fbDrwBeforeEvict := readFB()
	// Directly release t3, t7, t8 bypassing claimSlot (exact Astra MF2 reproducer).
	d.dev.ReleaseFXTexture(fxSlotFrozen)
	d.dev.ReleaseFXTexture(fxSlotBlurA)
	d.dev.ReleaseFXTexture(fxSlotBlurB)
	if _, ok := d.tryGPUUI(sDrw, now.Add(8*time.Minute+250*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("I5 (Astra MF2): Drawer recovery after direct t3/t7/t8 release failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbDrwAfterEvict := readFB()
	if diff := countChangedBytes(fbDrwBeforeEvict, fbDrwAfterEvict); diff != 0 {
		t.Fatalf("I5 (Astra MF2): recovered Drawer after direct t3/t7/t8 release differed by %d pixels, want 0", diff)
	}

	// --- 9. Opus SF2: Failed GPU Drawer must clear drawerLive; CanvasSeq mismatch rejects stale canvas receipt ---
	d.gpuUI.drawerLive.valid = true
	d.gpuUI.drawerLive.gen = d.dev.GPUFXGen()
	d.gpuUI.drawerLive.page = gpuPageDrawer
	d.gpuUI.drawerLive.seq = 999
	d.gpuUI.drawerLive.frame.baseProg = fxProgLayerBase
	d.gpuUI.drawerLive.frame.baseMode = fxBaseModeCanvas
	d.gpuUI.drawerLive.canvasSeq = d.dev.CanvasSeq() + 42 // mismatched CanvasSeq
	if _, ok := d.snapshotDrawerToT3(d.dev.GPUFXGen()); ok {
		t.Fatal("Opus SF2: snapshotDrawerToT3 accepted stale canvas receipt with mismatched CanvasSeq")
	}
	// A failed GPU Drawer call (e.g. CPU clock without r.under) must clear drawerLive.valid via defer.
	sDrwCPUFallback := scene{now: now.Add(9 * time.Minute), phase: "idle", showDrawer: true}
	if _, ok := d.tryGPUUI(sDrwCPUFallback, now.Add(9*time.Minute)); ok {
		t.Fatal("Opus SF2: expected CPU fallback when Drawer has no cached backdrop")
	}
	if d.gpuUI.drawerLive.valid {
		t.Fatal("Opus SF2: failed GPU Drawer left drawerLive.valid=true")
	}

	// --- 10. Opus SF3: Now Playing track change invalidates drawerFreezeBlurUK ---
	sNP1 := scene{now: now, phase: "idle", nowPlaying: true, radio: home.Radio{Title: "Song A", Artist: "Band 1"}}
	sNP2 := scene{now: now, phase: "idle", nowPlaying: true, radio: home.Radio{Title: "Song B", Artist: "Band 2"}}
	if drawerLiveContentKey(sNP1, d.r) == drawerLiveContentKey(sNP2, d.r) {
		t.Fatal("Opus SF3: drawerLiveContentKey did not change on Now Playing track change")
	}

	// --- 11. YouTube muted -> Options -> unmute (0 stale red header pixels) ---
	sYT := scene{
		now:   now,
		phase: "idle",
		muted: true,
		ytapp: &ytAppView{
			tab:   ytapp.TabHome,
			items: []ytapp.VideoItem{{ID: "v1", Title: "Demo Video", Channel: "Channel"}},
		},
	}
	if _, ok := d.tryGPUUI(sYT, now); !ok || d.gpuUI.prof.lastPath != "ytapp" {
		t.Fatalf("YouTube muted frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	sYTOpt := sYT
	sYTOpt.muted = false
	ytOptView := *sYT.ytapp
	ytOptView.optionsOpen = true
	ytOptView.optionsScroll = 0
	sYTOpt.ytapp = &ytOptView
	if _, ok := d.tryGPUUI(sYTOpt, now.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "ytapp" {
		t.Fatalf("YouTube unmuted Options frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbYTOpt := readFB()
	ytPill := d.r.headerPillAt(sYT)
	if ytPill.Empty() {
		t.Fatal("YouTube headerPillAt returned empty rect for muted pill")
	}
	ytStaleRed := 0
	for y := ytPill.Min.Y; y < ytPill.Max.Y; y++ {
		for x := ytPill.Min.X; x < ytPill.Max.X; x++ {
			c := readFBColor(fbYTOpt, dw, dh, x, y)
			if int(c.R) > 150 && int(c.G) < 80 && int(c.B) < 80 {
				ytStaleRed++
			}
		}
	}
	if ytStaleRed != 0 {
		t.Fatalf("YouTube unmuted Options left %d stale red header pixels in frozen t3", ytStaleRed)
	}

	// --- 12. Astra R3 MF1: Direct t3 eviction right after settled photo Drawer rejects drawer_close ---
	t12 := now.Add(12 * time.Minute)
	sClock12 := sClock
	sClock12.now = t12
	if _, ok := d.tryGPUUI(sClock12, t12); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("R3 MF1: photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	sDrw12 := sClock12
	sDrw12.showDrawer = true
	if _, ok := d.tryGPUUI(sDrw12, t12.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("R3 MF1: Drawer open failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(sDrw12, t12.Add(240*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("R3 MF1: settled Drawer failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.ReleaseFXTexture(fxSlotFrozen)
	if d.canStartDrawerClose(sClock12, t12.Add(260*time.Millisecond)) {
		t.Fatal("Astra R3 MF1: canStartDrawerClose accepted directly evicted t3")
	}
	if _, ok := d.tryGPUUI(sClock12, t12.Add(260*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("Astra R3 MF1: closing Drawer after t3 eviction = (ok=%v path=%q), want live slide_static", ok, d.gpuUI.prof.lastPath)
	}
	fbAfterT3Evict := readFB()
	nonBlackT3 := 0
	for y := 20; y < dh-20; y += 8 {
		for x := 20; x < dw/3; x += 8 {
			c := readFBColor(fbAfterT3Evict, dw, dh, x, y)
			if c.R > 15 || c.G > 15 || c.B > 15 {
				nonBlackT3++
			}
		}
	}
	if nonBlackT3 == 0 {
		t.Fatal("Astra R3 MF1: closing Drawer after t3 eviction produced all-black backdrop")
	}

	// --- 13. Astra R3 MF2: Direct t8 eviction during muted CPU-clock Drawer (drw0) must not read evicted t8 ---
	t13 := now.Add(13 * time.Minute)
	sCPUClock13 := scene{now: t13, phase: "idle", muted: true}
	d.r.draw(sCPUClock13)
	if err := d.dev.Present(); err != nil {
		t.Fatalf("R3 MF2: present muted CPU clock: %v", err)
	}
	d.gpuUI.drawerWasOpen = false
	d.gpuUI.markCanvasFresh(d.dev.GPUFXGen(), d.dev.CanvasSeq(), false)
	d.gpuUI.setCanvasHeaderMeta(sCPUClock13)
	d.gpuUI.setCanvasClockMeta(true, t13.Truncate(time.Minute))
	d.gpuUI.setCanvasUnderKey(sCPUClock13, d.r.dst.Rect)
	d.r.under.gen, d.r.under.pix = 0, nil
	sDrw13 := sCPUClock13
	sDrw13.showDrawer = true
	if _, ok := d.tryGPUUI(sDrw13, t13.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("R3 MF2: muted CPU-clock Drawer failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.drawerCanvasBlurGen == 0 {
		t.Fatal("R3 MF2: expected muted CPU-clock Drawer to use drw0 canvas blur in t8")
	}
	d.dev.ReleaseFXTexture(fxSlotBlurB)
	if _, ok := d.tryGPUUI(sDrw13, t13.Add(40*time.Millisecond)); ok {
		t.Fatal("Astra R3 MF2: muted CPU-clock Drawer stayed on GPU reading evicted t8")
	}
	if d.gpuUI.drawerCanvasBlurGen != 0 {
		t.Fatalf("Astra R3 MF2: drawerCanvasBlurGen = %d after t8 eviction, want 0", d.gpuUI.drawerCanvasBlurGen)
	}

	// --- 14. Astra R3 MF3 & Opus R3 SF1: Drawer station refresh in-place (normal + with evicted t8) ---
	t14 := now.Add(14 * time.Minute)
	sClock14 := sClock
	sClock14.now = t14
	if _, ok := d.tryGPUUI(sClock14, t14); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("R3 SF1: photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	sRadioDrw := sClock14
	sRadioDrw.showDrawer = true
	sRadioDrw.drawerTab = drawerRadio
	sRadioDrw.radio = home.Radio{Configured: true, Stations: []string{"Jazz FM", "Classic FM"}}
	if _, ok := d.tryGPUUI(sRadioDrw, t14.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("R3 SF1: Radio Drawer open failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(sRadioDrw, t14.Add(240*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("R3 SF1: Radio Drawer settle failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.r.under.gen, d.r.under.pix = 0, nil
	// (a) Stations change right before opening picker, no eviction: must stay on GPU with non-black backdrop.
	sRadioPick := sRadioDrw
	sRadioPick.radio.Stations = []string{"Jazz FM", "News 24", "Ambient Radio"}
	sRadioPick.drawerPick = "skin"
	if _, ok := d.tryGPUUI(sRadioPick, t14.Add(260*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer_picker" {
		t.Fatalf("R3 SF1(a): station-refresh Drawer picker failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbPickOK := readFB()
	nonBlackPick := 0
	for y := 40; y < dh-40; y += 8 {
		for x := 20; x < dw/6; x += 8 {
			c := readFBColor(fbPickOK, dw, dh, x, y)
			if c.R > 8 || c.G > 8 || c.B > 8 {
				nonBlackPick++
			}
		}
	}
	if nonBlackPick == 0 {
		t.Fatal("R3 SF1(a): station-refresh Drawer picker had black backdrop")
	}
	// (b) Return to Radio Drawer, release t8, change stations, then open picker: MUST reject evicted t8.
	sRadioDrw2 := sRadioDrw
	sRadioDrw2.radio.Stations = sRadioPick.radio.Stations
	if _, ok := d.tryGPUUI(sRadioDrw2, t14.Add(300*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("R3 SF1(b): return to Radio Drawer failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.ReleaseFXTexture(fxSlotBlurB)
	sRadioPickEvict := sRadioDrw2
	sRadioPickEvict.radio.Stations = []string{"Lo-Fi Beats", "Rock FM"}
	sRadioPickEvict.drawerPick = "skin"
	if _, ok := d.tryGPUUI(sRadioPickEvict, t14.Add(320*time.Millisecond)); ok {
		t.Fatal("Astra R3 MF3 / Opus R3 SF1: Drawer picker station refresh re-blessed directly evicted t8")
	}

	// --- 15. Astra R3/R4 SF1 & Blocker #1/#3: Rapid Now Playing Red->Blue->Green (500 ms apart)
	// behind open Drawer using full Art + combined t2+t8 eviction recovery ---
	t15 := now.Add(15 * time.Minute)
	artRed := image.NewRGBA(image.Rect(0, 0, 240, 240))
	artBlue := image.NewRGBA(image.Rect(0, 0, 240, 240))
	artGreen := image.NewRGBA(image.Rect(0, 0, 240, 240))
	for y := 0; y < 240; y++ {
		for x := 0; x < 240; x++ {
			artRed.SetRGBA(x, y, color.RGBA{220, 40, 30, 255})
			artBlue.SetRGBA(x, y, color.RGBA{30, 80, 220, 255})
			artGreen.SetRGBA(x, y, color.RGBA{30, 200, 40, 255})
		}
	}
	sNPTrack1 := scene{
		now: t15, phase: "idle", nowPlaying: true,
		radio: home.Radio{Playing: true, Title: "Track Red", Artist: "Band A", Art: artRed, Thumb: artRed},
	}
	if _, ok := d.tryGPUUI(sNPTrack1, t15); !ok || d.gpuUI.prof.lastPath != "nowplaying" {
		t.Fatalf("R4(NP): cold Now Playing failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	sNPDrw1 := sNPTrack1
	sNPDrw1.showDrawer = true
	if _, ok := d.tryGPUUI(sNPDrw1, t15.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("R4(NP): Drawer over Now Playing failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(sNPDrw1, t15.Add(240*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("R4(NP): settled Drawer over Now Playing failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	// Track 1 -> Track 2 (Blue) while Drawer stays open: GPU refuses stale blur, CPU refreshes r.under,
	// next GPU frame uploads r.under -> t2 and restores 1/4-res Kawase blur into t8.
	sNPDrw2 := sNPDrw1
	sNPDrw2.now = t15.Add(300 * time.Millisecond)
	sNPDrw2.radio = home.Radio{Playing: true, Title: "Track Blue", Artist: "Band B", Art: artBlue, Thumb: artBlue}
	if _, ok := d.tryGPUUI(sNPDrw2, sNPDrw2.now); ok {
		t.Fatal("R4(NP): expected 1 CPU refresh frame when Now Playing track changes red->blue")
	}
	d.r.draw(sNPDrw2)
	if _, ok := d.tryGPUUI(sNPDrw2, sNPDrw2.now.Add(20*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("R4(NP): GPU Drawer after blue CPU refresh failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.gpuUI.drawerLive.frame.baseProg != fxProgBlurBase || (d.gpuUI.drawerLive.frame.baseReads&(1<<fxSlotBlurB)) == 0 {
		t.Fatalf("R4(NP): blue Drawer did not restore Kawase blur (baseProg=%d baseReads=%#x)",
			d.gpuUI.drawerLive.frame.baseProg, d.gpuUI.drawerLive.frame.baseReads)
	}
	fbNPBlue := readFB()
	// Astra R4 Blocker #1: combined t2 + t8 eviction right after drw2 must recover with 0 pixel diff!
	d.dev.ReleaseFXTexture(fxSlotPageExtra)
	d.dev.ReleaseFXTexture(fxSlotBlurB)
	if _, ok := d.tryGPUUI(sNPDrw2, sNPDrw2.now.Add(40*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Astra R4 #1: combined t2+t8 eviction recovery failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbNPBlueRecovered := readFB()
	if diff := countChangedBytes(fbNPBlue, fbNPBlueRecovered); diff != 0 {
		t.Fatalf("Astra R4 #1: combined t2+t8 eviction recovery differed by %d pixels, want 0", diff)
	}
	// Astra R4 Blocker #3: rapid Track 2 -> Track 3 (Green) only 500 ms later (within underFor=1s)
	// must invalidate underKey immediately and show green blurred artwork (not stale blue!).
	sNPDrw3 := sNPDrw2
	sNPDrw3.now = sNPDrw2.now.Add(500 * time.Millisecond)
	sNPDrw3.radio = home.Radio{Playing: true, Title: "Track Green", Artist: "Band C", Art: artGreen, Thumb: artGreen}
	if _, ok := d.tryGPUUI(sNPDrw3, sNPDrw3.now); ok {
		t.Fatal("Astra R4 #3: rapid blue->green (500 ms) reused stale blue r.under instead of refreshing")
	}
	d.r.draw(sNPDrw3)
	if _, ok := d.tryGPUUI(sNPDrw3, sNPDrw3.now.Add(20*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Astra R4 #3: GPU Drawer after green CPU refresh failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbNPGreen := readFB()
	if diff := countChangedBytes(fbNPBlue, fbNPGreen); diff < 5000 {
		t.Fatalf("Astra R4 #3: rapid blue->green changed only %d pixels (retained stale blue artwork)", diff)
	}

	// --- 16. Astra R4 Blocker #2: Direct t4 / t5 eviction during settled Drawer must rebuild cleanly ---
	t16 := now.Add(16 * time.Minute)
	sClock16 := sClock
	sClock16.now = t16
	if _, ok := d.tryGPUUI(sClock16, t16); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("R4 #2: photo clock failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	sDrw16 := sClock16
	sDrw16.showDrawer = true
	if _, ok := d.tryGPUUI(sDrw16, t16.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("R4 #2: Drawer open failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(sDrw16, t16.Add(240*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("R4 #2: Drawer settle failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbDrw16Ref := readFB()
	// Directly evict t4 (drawer panel chrome): intervening redraw must rebuild t4 with 0 pixel diff.
	d.dev.ReleaseFXTexture(fxSlotDrawer)
	if _, ok := d.tryGPUUI(sDrw16, t16.Add(260*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Astra R4 #2(t4): Drawer redraw after t4 eviction failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if diff := countChangedBytes(fbDrw16Ref, readFB()); diff != 0 {
		t.Fatalf("Astra R4 #2(t4): Drawer redraw after direct t4 eviction differed by %d pixels, want 0", diff)
	}
	// Directly evict t5 (drawer row scroll ring): intervening redraw must rebuild t5 with 0 pixel diff.
	d.dev.ReleaseFXTexture(fxSlotDrawerRow)
	if _, ok := d.tryGPUUI(sDrw16, t16.Add(280*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Astra R4 #2(t5): Drawer redraw after t5 eviction failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if diff := countChangedBytes(fbDrw16Ref, readFB()); diff != 0 {
		t.Fatalf("Astra R4 #2(t5): Drawer redraw after direct t5 eviction differed by %d pixels, want 0", diff)
	}
	// Astra R5: Canvas-backed Drawer close immediately after direct t4 or t5 eviction (no redraw)
	// must reject drawer_close so evicted textures are never presented.
	t16c := now.Add(17 * time.Minute)
	sCPU16 := scene{now: t16c, phase: "idle"}
	d.r.draw(sCPU16)
	if err := d.dev.Present(); err != nil {
		t.Fatalf("Astra R5: present CPU clock: %v", err)
	}
	d.gpuUI.resetDrawer(d.dev)
	d.gpuUI.drawerWasOpen = false
	d.gpuUI.markCanvasFresh(d.dev.GPUFXGen(), d.dev.CanvasSeq(), true)
	d.gpuUI.setCanvasHeaderMeta(sCPU16)
	d.gpuUI.setCanvasClockMeta(true, t16c.Truncate(time.Minute))
	d.gpuUI.setCanvasUnderKey(sCPU16, d.r.dst.Rect)
	sCPUDrw := sCPU16
	sCPUDrw.showDrawer = true
	if _, ok := d.tryGPUUI(sCPUDrw, t16c.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Astra R5: CPU-canvas Drawer open failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(sCPUDrw, t16c.Add(240*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Astra R5: CPU-canvas Drawer settle failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if !d.canStartDrawerClose(sCPU16, t16c.Add(250*time.Millisecond)) {
		t.Fatal("Astra R5: expected healthy CPU-canvas Drawer to allow drawer_close")
	}
	d.dev.ReleaseFXTexture(fxSlotDrawer)
	if d.canStartDrawerClose(sCPU16, t16c.Add(260*time.Millisecond)) {
		t.Fatal("Astra R5: CPU-canvas canStartDrawerClose accepted directly evicted t4")
	}
	// Redraw to recover t4, then directly evict t5 and verify immediate close rejects it too.
	if _, ok := d.tryGPUUI(sCPUDrw, t16c.Add(280*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Astra R5: CPU-canvas Drawer recovery failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	d.dev.ReleaseFXTexture(fxSlotDrawerRow)
	if d.canStartDrawerClose(sCPU16, t16c.Add(290*time.Millisecond)) {
		t.Fatal("Astra R5: CPU-canvas canStartDrawerClose accepted directly evicted t5")
	}

	// Verify FXTexRevs is non-zero and advancing on real GPU helper.
	revs := d.dev.FXTexRevs()
	var sumRev uint64
	for i := uint32(0); i < gpu.FXMaxTextures; i++ {
		sumRev += revs[i]
	}
	if sumRev == 0 {
		t.Fatal("expected non-zero FXTexRevs after GPU presentations")
	}
}

// TestCopyWashBrightestParity verifies that the 1-pass streaming copyWashBrightest helper is
// bit-for-bit identical to copyRectRows + washOver + brightestRGBAFast across all wash alpha modes
// and non-zero source rect origins.
func TestCopyWashBrightestParity(t *testing.T) {
	const w, h = 64, 48
	full := image.NewRGBA(image.Rect(0, 0, w+8, h+8))
	for y := 0; y < h+8; y++ {
		for x := 0; x < w+8; x++ {
			full.SetRGBA(x, y, color.RGBA{
				R: uint8((x*17 + y*3) & 0xff),
				G: uint8((x*5 + y*29) & 0xff),
				B: uint8((x*11 + y*13) & 0xff),
				A: 255,
			})
		}
	}
	subSrc := full.SubImage(image.Rect(4, 3, 4+w, 3+h)).(*image.RGBA)
	cases := []struct {
		name string
		src  *image.RGBA
		wash color.Color
	}{
		{"nil_wash", full.SubImage(image.Rect(0, 0, w, h)).(*image.RGBA), nil},
		{"zero_alpha", full.SubImage(image.Rect(0, 0, w, h)).(*image.RGBA), color.NRGBA{20, 30, 40, 0}},
		{"walnut_slideshow_wash", full.SubImage(image.Rect(0, 0, w, h)).(*image.RGBA), washOf(walnut, slideshowWash)},
		{"cream_slideshow_wash", full.SubImage(image.Rect(0, 0, w, h)).(*image.RGBA), washOf(cream, slideshowWash)},
		{"opaque_wash", full.SubImage(image.Rect(0, 0, w, h)).(*image.RGBA), color.NRGBA{12, 34, 56, 255}},
		{"nonzero_origin_wash", subSrc, washOf(walnut, slideshowWash)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref := image.NewRGBA(image.Rect(0, 0, w, h))
			for y := 0; y < h; y++ {
				for x := 0; x < w; x++ {
					ref.SetRGBA(x, y, tc.src.RGBAAt(tc.src.Rect.Min.X+x, tc.src.Rect.Min.Y+y))
				}
			}
			if tc.wash != nil {
				washOver(ref, ref.Rect, tc.wash)
			}
			refTop := brightestRGBAFast(ref)

			got := image.NewRGBA(image.Rect(0, 0, w, h))
			gotTop := copyWashBrightest(got, tc.src, tc.wash)
			if gotTop != refTop {
				t.Fatalf("brightest = %d, want %d", gotTop, refTop)
			}
			for i := range ref.Pix {
				if got.Pix[i] != ref.Pix[i] {
					t.Fatalf("pixel byte %d = %d, want %d", i, got.Pix[i], ref.Pix[i])
				}
			}
		})
	}
}

// TestGPUShow8PostBenchmarkThreeFixes verifies the 3 follow-up fixes from the live Show 8 GPU
// benchmark on real Mesa llvmpipe at both Show 5 (960x480) and Show 8 (1280x800):
//  1. Local Board tile tap pulse keeps a pulse-free lastLive receipt so immediately opening
//     climate_sheet or Drawer stays 100% GPU (0 CPU fallbacks, 0 baked pulse pixels in t3/t8).
//  2. Drawer open over Weather Art stays 100% GPU across 10 s artGen cloud ticks (invalidating
//     cleanly when weather.Condition changes).
//  3. Weather Art 10 s ticks skip bit-for-bit identical t1 clock repaints during readable.go's
//     shapesFresh window (0 bytes uploaded for t1 on ticks +1/+2, refreshing on +3) and recover
//     cleanly from direct t0/t1 eviction.
func TestGPUShow8PostBenchmarkThreeFixes(t *testing.T) {
	for _, panel := range []struct {
		name   string
		dw, dh int
	}{
		{"show5", 960, 480},
		{"show8", 1280, 800},
	} {
		t.Run(panel.name, func(t *testing.T) {
			runGPUShow8PostBenchmarkThreeFixes(t, panel.dw, panel.dh)
		})
	}
}

func runGPUShow8PostBenchmarkThreeFixes(t *testing.T, dw, dh int) {
	useConfig(t, "")
	d, fbPath := startTestGPULLVMPipe(t, dw, dh)
	now := time.Date(2026, 6, 15, 11, 15, 0, 0, time.UTC)

	readFB := func() []byte {
		d.dev.Settle()
		b, err := os.ReadFile(fbPath)
		if err != nil {
			t.Fatalf("read fb: %v", err)
		}
		return b
	}

	// --- Fix #1: Local Board tap pulse keeps pulse-free lastLive -> climate_sheet & Drawer 100% GPU ---
	catalog := []dashdoc.CatalogEntity{
		{EntityID: "weather.home", Domain: "weather", State: "sunny", FriendlyName: "Home", Attributes: map[string]any{"temperature": 21.0}},
		{EntityID: "light.kitchen", Domain: "light", State: "on", FriendlyName: "Kitchen", AreaName: "Kitchen", Attributes: map[string]any{"brightness": 200.0}},
		{EntityID: "climate.living", Domain: "climate", State: "heat", FriendlyName: "Living", AreaName: "Living", Attributes: map[string]any{"current_temperature": 20.0, "temperature": 22.0}},
	}
	boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "light.kitchen", State: "on", Attrs: map[string]any{"brightness": 200.0}})
	doc, err := dashdoc.FillTemplate(dashdoc.BuiltinTemplates()[1], catalog, dashdoc.FillOptions{Title: "Pulse Test", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	scBoard := scene{
		now:      now,
		phase:    "idle",
		showDash: true,
		dashMode: config.DashboardDrawn,
		drawn: dashboard.Drawn{
			Local:   &dashboard.LocalBoard{Doc: doc, ViewPath: "overview"},
			Version: 1,
		},
	}
	if _, ok := d.tryGPUUI(scBoard, now); !ok || d.gpuUI.prof.lastPath != "dash" {
		t.Fatalf("Fix #1: cold Local Board failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	calmSet0Len := len(d.gpuUI.lastLive.frame.set0Quads)
	// Capture calm climate_sheet reference over settled Local Board.
	scClim := scBoard
	scClim.dashClimate = &climateView{
		now: dashboard.ClimateNow{
			Entity: "climate.living", Name: "Living", State: "heat",
			HasCurrent: true, Current: 20, HasTarget: true, Target: 22,
			Modes: []string{"off", "heat"},
		},
	}
	if _, ok := d.tryGPUUI(scClim, now.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "controls" {
		t.Fatalf("Fix #1: calm climate_sheet failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbCalmClim := readFB()

	// Find a tappable board tile and trigger a live Set 0 tap pulse on the Local Board.
	d.r.zmu.Lock()
	var tapPt image.Point
	for _, tile := range d.r.dashTiles {
		if !tile.r.Empty() {
			tapPt = image.Pt((tile.r.Min.X+tile.r.Max.X)/2, (tile.r.Min.Y+tile.r.Max.Y)/2)
			break
		}
	}
	d.r.zmu.Unlock()
	if tapPt == (image.Point{}) {
		t.Fatal("Fix #1: no tappable board tile found")
	}
	scBoardPress := scBoard
	scBoardPress.press = pressView{on: true, at: tapPt}
	if _, ok := d.tryGPUUI(scBoardPress, now.Add(40*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "dash" {
		t.Fatalf("Fix #1: pressed Local Board failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if !d.gpuUI.lastLive.valid || d.gpuUI.lastLive.source != "board" {
		t.Fatalf("Fix #1: tap pulse cleared board lastLive (valid=%v source=%q)", d.gpuUI.lastLive.valid, d.gpuUI.lastLive.source)
	}
	if len(d.gpuUI.lastLive.frame.set0Quads) != calmSet0Len {
		t.Fatalf("Fix #1: board lastLive baked tap pulse quad (len=%d, want calm=%d)", len(d.gpuUI.lastLive.frame.set0Quads), calmSet0Len)
	}
	// Immediately open climate_sheet while pulse was just active: MUST stay GPU and match calm control!
	if _, ok := d.tryGPUUI(scClim, now.Add(56*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "controls" {
		t.Fatalf("Fix #1: climate_sheet after Local Board tap pulse fell back to CPU: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if diff := countChangedBytes(fbCalmClim, readFB()); diff != 0 {
		t.Fatalf("Fix #1: climate_sheet after tap pulse differed by %d pixels from calm reference (baked pulse?)", diff)
	}
	// Immediately open Drawer after a Local Board tap pulse: MUST stay GPU with t3 freeze (0 r.under)!
	d.r.under.gen, d.r.under.pix = 0, nil
	if _, ok := d.tryGPUUI(scBoardPress, now.Add(80*time.Millisecond)); !ok {
		t.Fatal("Fix #1: second pressed Local Board frame failed")
	}
	scBoardDrw := scBoard
	scBoardDrw.showDrawer = true
	if _, ok := d.tryGPUUI(scBoardDrw, now.Add(96*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Fix #1: Drawer after Local Board tap pulse fell back to CPU: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if !d.gpuUI.drawerUsedFreeze || d.r.under.gen != 0 {
		t.Fatalf("Fix #1: Drawer after board tap pulse did not use GPU freeze (usedFreeze=%v underGen=%d)", d.gpuUI.drawerUsedFreeze, d.r.under.gen)
	}
	d.gpuUI.resetDrawer(d.dev)
	d.gpuUI.drawerWasOpen = false

	// --- Fix #2 & #3: Weather Art 10 s artGen ticks (Drawer stability + t1 shapesFresh skip) ---
	artImg := image.NewRGBA(image.Rect(0, 0, dw, dh))
	paintArt := func(shift uint8) {
		for y := 0; y < dh; y++ {
			for x := 0; x < dw; x++ {
				artImg.SetRGBA(x, y, color.RGBA{
					R: uint8(45 + (x*90/dw+int(shift))%120),
					G: uint8(95 + (y*90/dh)%100),
					B: uint8(175),
					A: 255,
				})
			}
		}
	}
	paintArt(0)
	arts.mu.Lock()
	origArtFrame, origArtGen := arts.frame, arts.gen
	arts.frame, arts.gen = artImg, 200
	arts.mu.Unlock()
	t.Cleanup(func() {
		arts.mu.Lock()
		arts.frame, arts.gen = origArtFrame, origArtGen
		arts.mu.Unlock()
	})

	tArt := now.Add(2 * time.Minute)
	sArt := scene{
		now:       tArt,
		phase:     "idle",
		slideshow: artImg,
		weather:   home.Weather{Condition: "sunny", Temp: "72°"},
	}
	// Cold Weather Art frame at artGen=200 (uploads t0 + t1).
	if _, ok := d.tryGPUUI(sArt, tArt); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("Fix #3: cold Weather Art frame failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	panelBytes := uint64(dw * dh * 4)

	// Tick artGen 200 -> 201 (< shapesFresh): ONLY t0 uploads (~1x panel), t1 skips repaint (0 B)!
	paintArt(2)
	arts.mu.Lock()
	arts.gen = 201
	arts.mu.Unlock()
	sArt1 := sArt
	sArt1.now = tArt.Add(10 * time.Second)
	m0, _ := d.dev.GPUMetrics()
	if _, ok := d.tryGPUUI(sArt1, sArt1.now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("Fix #3: Weather Art tick +1 failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	m1, _ := d.dev.GPUMetrics()
	upTick1 := m1.UploadBytes - m0.UploadBytes
	if upTick1 == 0 || upTick1 > panelBytes+65536 {
		t.Fatalf("Fix #3: Weather Art tick +1 uploaded %d bytes, want ~1x panel (%d B, t0 only, 0 B for t1)", upTick1, panelBytes)
	}

	// Tick artGen 201 -> 202 (< shapesFresh): still t0 only!
	paintArt(4)
	arts.mu.Lock()
	arts.gen = 202
	arts.mu.Unlock()
	sArt2 := sArt
	sArt2.now = tArt.Add(20 * time.Second)
	m2, _ := d.dev.GPUMetrics()
	if _, ok := d.tryGPUUI(sArt2, sArt2.now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("Fix #3: Weather Art tick +2 failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	m3, _ := d.dev.GPUMetrics()
	upTick2 := m3.UploadBytes - m2.UploadBytes
	if upTick2 == 0 || upTick2 > panelBytes+65536 {
		t.Fatalf("Fix #3: Weather Art tick +2 uploaded %d bytes, want ~1x panel (%d B, t0 only)", upTick2, panelBytes)
	}

	// Tick artGen 202 -> 203 (== 200 + shapesFresh): t1 refreshes cleanly (~2x panel)!
	paintArt(6)
	arts.mu.Lock()
	arts.gen = 203
	arts.mu.Unlock()
	sArt3 := sArt
	sArt3.now = tArt.Add(30 * time.Second)
	m4, _ := d.dev.GPUMetrics()
	if _, ok := d.tryGPUUI(sArt3, sArt3.now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("Fix #3: Weather Art tick +3 failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	m5, _ := d.dev.GPUMetrics()
	upTick3 := m5.UploadBytes - m4.UploadBytes
	if upTick3 < 2*panelBytes {
		t.Fatalf("Fix #3: Weather Art tick +3 (shapesFresh boundary) uploaded %d bytes, want >= 2x panel (%d B)", upTick3, 2*panelBytes)
	}

	// Astra MF1: When r.over.shapes is full (len == shapesKept), readable.go would reset its shape
	// cache on the next artGen tick; GPU MUST repaint t1 rather than skipping it!
	for i := len(d.r.over.shapes); i < shapesKept; i++ {
		d.r.over.shapes[fmt.Sprintf("synthetic-fill-%d", i)] = &patchShape{}
	}
	paintArt(7)
	arts.mu.Lock()
	arts.gen = 204
	arts.mu.Unlock()
	sArt4 := sArt
	sArt4.now = tArt.Add(40 * time.Second)
	mFull0, _ := d.dev.GPUMetrics()
	if _, ok := d.tryGPUUI(sArt4, sArt4.now); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("Astra MF1: full-shapes Weather Art tick failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	mFull1, _ := d.dev.GPUMetrics()
	if upFull := mFull1.UploadBytes - mFull0.UploadBytes; upFull < 2*panelBytes {
		t.Fatalf("Astra MF1: full shape cache skipped t1 repaint (uploaded %d B, want >= %d B)", upFull, 2*panelBytes)
	}

	// Direct t0 + t1 eviction recovery on slide_static: 0 pixel diff!
	fbArtRef := readFB()
	d.dev.ReleaseFXTexture(fxSlotPage)
	d.dev.ReleaseFXTexture(fxSlotStrip)
	if _, ok := d.tryGPUUI(sArt4, tArt.Add(41*time.Second)); !ok || d.gpuUI.prof.lastPath != "slide_static" {
		t.Fatalf("Fix #3: slide_static recovery after direct t0+t1 eviction failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if diff := countChangedBytes(fbArtRef, readFB()); diff != 0 {
		t.Fatalf("Fix #3: slide_static recovery after direct t0+t1 eviction differed by %d pixels, want 0", diff)
	}

	// Fix #2: Open Drawer over Weather Art -> artGen ticks 204 -> 205 while Drawer is open ->
	// Drawer stays 100% GPU with 0 pixel drift, Drawer picker stays GPU, closing rejects stale
	// drawer_close (Astra MF2), and minute rollover invalidates the open Drawer (Astra MF3)!
	d.r.under.gen, d.r.under.pix = 0, nil
	sArtDrw := sArt4
	sArtDrw.now = tArt.Add(42 * time.Second)
	sArtDrw.showDrawer = true
	if _, ok := d.tryGPUUI(sArtDrw, sArtDrw.now); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Fix #2: open Drawer over Weather Art failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(sArtDrw, sArtDrw.now.Add(240*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Fix #2: settle Drawer over Weather Art failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	fbArtDrw := readFB()
	paintArt(8)
	arts.mu.Lock()
	arts.gen = 205
	arts.mu.Unlock()
	sArtDrwTick := sArtDrw
	sArtDrwTick.now = tArt.Add(52 * time.Second)
	if _, ok := d.tryGPUUI(sArtDrwTick, sArtDrwTick.now); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Fix #2: Drawer fell back to CPU on Weather Art 10 s artGen tick: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if d.r.under.gen != 0 {
		t.Fatalf("Fix #2: Drawer triggered CPU r.under on Weather Art artGen tick (underGen=%d)", d.r.under.gen)
	}
	if diff := countChangedBytes(fbArtDrw, readFB()); diff != 0 {
		t.Fatalf("Fix #2: Drawer pixel drift on Weather Art artGen tick = %d, want 0", diff)
	}
	// Drawer picker ("skin") after Weather Art +1 tick stays 100% GPU!
	sArtDrwPick := sArtDrwTick
	sArtDrwPick.drawerPick = "skin"
	if _, ok := d.tryGPUUI(sArtDrwPick, sArtDrwTick.now.Add(16*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer_picker" {
		t.Fatalf("Fix #2: Drawer picker after Weather Art tick failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	if _, ok := d.tryGPUUI(sArtDrwTick, sArtDrwTick.now.Add(32*time.Millisecond)); !ok || d.gpuUI.prof.lastPath != "drawer" {
		t.Fatalf("Fix #2: return from Drawer picker after Weather Art tick failed: ok=%v path=%q", ok, d.gpuUI.prof.lastPath)
	}
	// Astra MF2: Closing Drawer after Weather Art drifted MUST reject stale drawer_close animation!
	sArtClose := sArtDrwTick
	sArtClose.showDrawer = false
	if d.canStartDrawerClose(sArtClose, sArtDrwTick.now.Add(48*time.Millisecond)) {
		t.Fatal("Astra MF2: canStartDrawerClose accepted stale Weather Art t3 after artGen drifted")
	}
	// Astra MF3: Minute rollover while Drawer is open over Weather Art MUST invalidate both
	// drawerLiveSource and drawerLiveContentKey (rejecting stale frozen backdrop).
	sArtDrwNextMin := sArtDrwTick
	sArtDrwNextMin.now = tArt.Add(65 * time.Second)
	if src := d.drawerLiveSource(sArtDrwNextMin); src != "" {
		t.Fatalf("Astra MF3: drawerLiveSource across minute rollover = %q, want empty", src)
	}
	if drawerLiveContentKey(sArtDrwTick, d.r) == drawerLiveContentKey(sArtDrwNextMin, d.r) {
		t.Fatal("Astra MF3: drawerLiveContentKey did not change across minute rollover")
	}
	if _, ok := d.tryGPUUI(sArtDrwNextMin, sArtDrwNextMin.now); ok {
		t.Fatal("Astra MF3: open Drawer over Weather Art kept stale frozen backdrop across minute rollover")
	}
	// Weather condition change (sunny -> rainy) while Drawer is open MUST invalidate drawerLiveContentKey!
	sArtDrwRain := sArtDrwTick
	sArtDrwRain.weather.Condition = "rainy"
	if drawerLiveContentKey(sArtDrwTick, d.r) == drawerLiveContentKey(sArtDrwRain, d.r) {
		t.Fatal("Fix #2: weather.Condition change did not invalidate Weather Art drawerLiveContentKey")
	}
}
