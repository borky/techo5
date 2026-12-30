//go:build !dot && !spot

package display

import (
	"image"
	"image/color"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/alarm"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/notify"
	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
	"github.com/HuskerMinion/techo5/echod/internal/feature/timer"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

func TestModeBOverlayBandScanAndClear(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 320, 200))
	var zeroRow []byte

	// Empty transparent canvas yields zero bands.
	bands, hash, top := scanOverlayBands(img, &zeroRow)
	if len(bands) != 0 || hash != 0 || top != 0 {
		t.Fatalf("empty canvas: bands=%v hash=%x top=%d, want all zero", bands, hash, top)
	}

	// Paint a top-right small dot (x=290..305, y=8..22) and a bottom bar (x=20..300, y=150..185),
	// plus a second tiny patch 3 rows below the dot (should coalesce into band 0 because gap <= 4).
	fillRect := func(r image.Rectangle, c color.RGBA) {
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				img.SetRGBA(x, y, c)
			}
		}
	}
	fillRect(image.Rect(290, 8, 305, 22), color.RGBA{200, 40, 20, 255})
	fillRect(image.Rect(285, 25, 300, 30), color.RGBA{120, 120, 120, 255}) // gap = 3 rows -> merges
	fillRect(image.Rect(20, 150, 300, 185), color.RGBA{50, 220, 80, 255})

	bands, hash1, top := scanOverlayBands(img, &zeroRow)
	if len(bands) != 2 {
		t.Fatalf("got %d bands %v, want 2", len(bands), bands)
	}
	if bands[0] != image.Rect(285, 8, 305, 30) {
		t.Fatalf("band[0] = %v, want (285,8)-(305,30)", bands[0])
	}
	if bands[1] != image.Rect(20, 150, 300, 185) {
		t.Fatalf("band[1] = %v, want (20,150)-(300,185)", bands[1])
	}
	if top != 220 {
		t.Fatalf("top = %d, want 220", top)
	}

	// Hash must be stable across repeated scans and change when a single pixel changes.
	_, hash2, _ := scanOverlayBands(img, &zeroRow)
	if hash1 != hash2 {
		t.Fatal("scanOverlayBands hash not deterministic")
	}
	img.SetRGBA(25, 155, color.RGBA{51, 220, 80, 255})
	_, hash3, _ := scanOverlayBands(img, &zeroRow)
	if hash3 == hash1 {
		t.Fatal("scanOverlayBands hash did not change after pixel edit")
	}

	// clearOverlayBands clears every painted pixel so a subsequent scan returns 0 bands.
	clearOverlayBands(img, bands)
	bandsAfter, _, _ := scanOverlayBands(img, &zeroRow)
	if len(bandsAfter) != 0 {
		t.Fatalf("bands after clearOverlayBands = %v, want empty", bandsAfter)
	}

	// More than overlayMaxBands separated spans must merge cleanly to <= overlayMaxBands.
	for i := 0; i < 12; i++ {
		y := i * 16
		fillRect(image.Rect(10+i, y, 30+i, y+4), color.RGBA{80, 80, 80, 255})
	}
	clamped, _, _ := scanOverlayBands(img, &zeroRow)
	if len(clamped) != overlayMaxBands {
		t.Fatalf("got %d bands for 12 spans, want clamped %d", len(clamped), overlayMaxBands)
	}
	if clamped[overlayMaxBands-1].Max.Y < 11*16+4 {
		t.Fatalf("clamped final band %v did not include bottom span", clamped[overlayMaxBands-1])
	}
}

func TestModeBOverlayClassificationAndCanvasKind(t *testing.T) {
	at := time.Date(2026, 12, 20, 14, 0, 0, 0, time.Local)
	base := scene{now: at, phase: "idle"}
	if gpuTakeoverBlocked(base) || gpuOverlayActive(base) {
		t.Fatal("clean idle scene unexpectedly blocked or overlay-active")
	}

	// Mode B overlays must activate gpuOverlayActive without triggering gpuTakeoverBlocked.
	modeBCases := []struct {
		name string
		mod  func(*scene)
	}{
		{"streaming", func(s *scene) { s.streaming = true }},
		{"listening", func(s *scene) { s.listening = true }},
		{"updateActive", func(s *scene) { s.updateActive = true }},
		{"showVolume", func(s *scene) { s.showVolume = true }},
		{"callOverPage", func(s *scene) { s.call = phone.State{Phase: phone.Talking}; s.callBar = callBarDetails }},
		{"announceRecording", func(s *scene) { s.announceRecording = true }},
		{"showAnnouncement", func(s *scene) { s.showAnnouncement = true }},
		{"showReminder", func(s *scene) { s.showReminder = true }},
		{"showNotification_steady", func(s *scene) { s.showNotification = true; s.notifyPulse = 0 }},
		{"popup", func(s *scene) { s.popup = &hass.Event{Summary: "Standup"} }},
	}
	for _, tc := range modeBCases {
		s := base
		tc.mod(&s)
		if !gpuOverlayActive(s) {
			t.Errorf("gpuOverlayActive(%s) = false, want true", tc.name)
		}
		if gpuTakeoverBlocked(s) {
			t.Errorf("gpuTakeoverBlocked(%s) = true, want false (should compose via Mode B)", tc.name)
		}
		if !gpuBaseBlocked(s) {
			t.Errorf("gpuBaseBlocked(%s) = false, want true for non-Mode-B callers", tc.name)
		}
	}

	// Full-screen / input-taking / per-frame-pulsing states must stay in gpuTakeoverBlocked.
	takeoverCases := []struct {
		name string
		mod  func(*scene)
	}{
		{"showVideo", func(s *scene) { s.showVideo = true }},
		{"callPageUp", func(s *scene) { s.call = phone.State{Phase: phone.Talking} }},
		{"ring", func(s *scene) { s.ring.alarm = &alarm.Ring{Label: "Alarm"} }},
		{"volSlider", func(s *scene) { s.volSlider.open = true }},
		{"cue", func(s *scene) { s.cue = "listening" }},
		{"appsPop", func(s *scene) { s.appsPop = true }},
		{"photoHide", func(s *scene) { s.photoHide = &photoHideView{} }},
	}
	for _, tc := range takeoverCases {
		s := base
		tc.mod(&s)
		if !gpuTakeoverBlocked(s) {
			t.Errorf("gpuTakeoverBlocked(%s) = false, want true", tc.name)
		}
	}
	// Pulsing critical notifications now run via Mode B (Set 2 screen pulse + Set 3 cached card).
	sCrit := base
	sCrit.showNotification = true
	sCrit.notification = notify.Notification{Critical: true}
	sCrit.notifyPulse = 0.7
	if gpuTakeoverBlocked(sCrit) || !gpuOverlayActive(sCrit) {
		t.Errorf("notifyPulse: blocked=%v overlay=%v, want false, true", gpuTakeoverBlocked(sCrit), gpuOverlayActive(sCrit))
	}

	// shouldSlideDrawer must reject when any Mode B overlay or header pill is active, or when
	// canvasKind is canvasKindOverlay.
	var st gpuUIState
	st.markCanvasFresh(1, 5, true)
	cleanDrawer := scene{now: at, phase: "idle", showDrawer: true}
	if !st.shouldSlideDrawer(cleanDrawer, 1, 5, true) {
		t.Fatal("clean drawer open over clean page should allow slide-in")
	}
	ovDrawer := cleanDrawer
	ovDrawer.streaming = true
	if st.shouldSlideDrawer(ovDrawer, 1, 5, true) {
		t.Fatal("drawer slide-in should be rejected when a Mode B overlay is active")
	}
	st.markCanvasOverlay(1, 5)
	if st.shouldSlideDrawer(cleanDrawer, 1, 5, true) {
		t.Fatal("drawer slide-in should be rejected over a canvasKindOverlay canvas")
	}
}

func TestModeBDrawOverlaysZOrderAndHitBoxes(t *testing.T) {
	keepPalette(t)
	at := time.Date(2026, 12, 20, 14, 15, 0, 0, time.Local)
	img := image.NewRGBA(image.Rect(0, 0, 960, 480))
	r := newRenderer(img)
	clear(img.Pix)

	s := scene{
		now:        at,
		phase:      "idle",
		streaming:  true,
		linkDown:   linkPortal,
		call:       phone.State{Phase: phone.Talking, Peer: "Kitchen", Since: at.Add(-45 * time.Second)},
		callBar:    callBarDetails,
		popup:      &hass.Event{Summary: "Dentist", Start: at.Add(15 * time.Minute), End: at.Add(time.Hour)},
		showVolume: true,
		volume:     5,
		volumeOf:   10,
	}

	r.callBarNext, r.hangNext = image.Rectangle{}, image.Rectangle{}
	r.setPopupAt(image.Rectangle{})
	r.setPortalPill(image.Rectangle{})
	r.drawModeBOverlays(s, true)
	r.publishCallBar()

	// Verify all three Mode B interactive hit boxes were published.
	if !r.callBarDrawn() {
		t.Fatal("callBarAt not published after drawModeBOverlays")
	}
	if !r.popupTapped(r.popupBox().Min.Add(image.Pt(20, 20))) {
		t.Fatal("popupAt not published after drawModeBOverlays")
	}
	if r.portalPillAt().Empty() {
		t.Fatal("portalPill not published after drawModeBOverlays")
	}

	// Verify strict premultiplied alpha across the entire transparent overlay canvas and non-empty bands.
	for y := 0; y < 480; y++ {
		for x := 0; x < 960; x++ {
			i := img.PixOffset(x, y)
			cr, cg, cb, ca := img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3]
			if cr > ca || cg > ca || cb > ca {
				t.Fatalf("non-premultiplied Mode B pixel at (%d,%d): RGBA(%d,%d,%d,%d)", x, y, cr, cg, cb, ca)
			}
		}
	}
	var zeroRow []byte
	bands, hash, top := scanOverlayBands(img, &zeroRow)
	if len(bands) == 0 || hash == 0 || top == 0 {
		t.Fatalf("expected non-empty overlay bands, got bands=%v hash=%x top=%d", bands, hash, top)
	}

	// Verify Opus S1: notification buttons show their pressed appearance in Mode B when r.press = s.press.
	btnNote := notify.Notification{
		Title:   "Doorbell",
		Message: "Someone is at the door",
		Buttons: []notify.Button{{Label: "Dismiss", ID: "dismiss"}, {Label: "Open", ID: "open"}},
	}
	btns := r.notifyButtons(btnNote)
	if len(btns) == 0 {
		t.Fatal("expected notification button geometry")
	}
	ns := scene{now: at, phase: "idle", showNotification: true, notification: btnNote}
	clear(img.Pix)
	r.press = pressView{}
	r.drawModeBOverlays(ns, false)
	_, hashUnpressed, _ := scanOverlayBands(img, &zeroRow)

	nsPressed := ns
	nsPressed.press = pressView{on: true, at: btns[0].Min.Add(image.Pt(10, 10))}
	clear(img.Pix)
	r.press = nsPressed.press
	r.drawModeBOverlays(nsPressed, false)
	_, hashPressed, _ := scanOverlayBands(img, &zeroRow)
	if hashPressed == hashUnpressed {
		t.Fatal("pressed notification button in Mode B produced identical pixels to unpressed state")
	}
}

// TestModeBPrePaintDescKeyPrivacyAndBandUnion verifies that overlayDescKey invalidates
// synchronously on EVERY privacy indicator (streaming, listening, muted, unlitMute, micOffPill,
// linkDown, addonListening) and unionBandY computes tight dirty row spans for CAP_CANVAS_BANDS.
func TestModeBPrePaintDescKeyPrivacyAndBandUnion(t *testing.T) {
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, 960, 480)))
	at := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	base := scene{now: at, phase: "idle"}
	kBase := overlayDescKey(base, r, image.Rectangle{}, true)

	// Every privacy flag flip and rendered overlay input (M9) MUST synchronously change overlayDescKey.
	mutators := []struct {
		name string
		fn   func(*scene)
	}{
		{"streaming", func(s *scene) { s.streaming = true }},
		{"listening", func(s *scene) { s.listening = true }},
		{"muted", func(s *scene) { s.muted = true }},
		{"unlitMute", func(s *scene) { s.muted = true; s.unlitMute = true }},
		{"showSheet", func(s *scene) { s.showSheet = true }},
		{"addonListening", func(s *scene) { s.addonListening = true }},
		{"linkDown", func(s *scene) { s.linkDown = linkPortal }},
		{"showVolume", func(s *scene) { s.showVolume = true; s.volume = 4; s.volumeOf = 10 }},
		{"updateActive", func(s *scene) { s.updateActive = true }},
		{"press", func(s *scene) { s.press = pressView{on: true, at: image.Pt(100, 100)} }},
	}
	for _, m := range mutators {
		s2 := base
		m.fn(&s2)
		if k2 := overlayDescKey(s2, r, image.Rectangle{}, true); k2 == kBase {
			t.Errorf("overlayDescKey did not change for %s", m.name)
		}
	}

	// M9: listening indicator color (babymon.Dim() snapshot) must invalidate overlayDescKey independently.
	sListen := base
	sListen.listening = true
	kBright := overlayDescKeyWith(sListen, r, image.Rectangle{}, true, true, dashExtraModeB{}, colRoomHeard)
	kDimmed := overlayDescKeyWith(sListen, r, image.Rectangle{}, true, true, dashExtraModeB{}, color.RGBA{colRoomHeard.R / 3, colRoomHeard.G / 3, colRoomHeard.B / 3, colRoomHeard.A})
	if kBright == kDimmed {
		t.Fatal("M9 regression: overlayDescKeyWith did not change when roomHeard color dimmed")
	}

	// M9: call bar s.atDoor and event-relative rounded seconds must invalidate independently.
	callStart := at.Add(-45*time.Second - 400*time.Millisecond)
	sCall := base
	sCall.call = phone.State{Phase: phone.Talking, Peer: "Kitchen", Since: callStart}
	sCall.callBar = callBarDetails
	kCall1 := overlayDescKey(sCall, r, image.Rectangle{}, true)
	sCallDoor := sCall
	sCallDoor.atDoor = true
	if overlayDescKey(sCallDoor, r, image.Rectangle{}, true) == kCall1 {
		t.Fatal("M9 regression: overlayDescKey did not change on s.atDoor")
	}
	// Advance by 200 ms across the Round(time.Second) boundary (45.4s -> 45.6s) within the SAME wall second.
	sCallRound := sCall
	sCallRound.now = at.Add(200 * time.Millisecond)
	if overlayDescKey(sCallRound, r, image.Rectangle{}, true) == kCall1 {
		t.Fatal("M9 regression: call bar duration rounding boundary did not change overlayDescKey")
	}

	// M9: popupSoon rounding boundary within the same wall minute must invalidate overlayDescKey.
	sPop := base
	sPop.now = at.Add(10 * time.Second)
	sPop.popup = &hass.Event{Summary: "Standup", Start: at.Add(2*time.Minute + 45*time.Second), End: at.Add(time.Hour)}
	kPop1 := overlayDescKey(sPop, r, image.Rectangle{}, true)
	sPop2 := sPop
	sPop2.now = at.Add(30 * time.Second) // still in same wall minute, but Start.Sub(now) crosses 2m30s -> rounds from 3m to 2m!
	if overlayDescKey(sPop2, r, image.Rectangle{}, true) == kPop1 {
		t.Fatal("M9 regression: popupSoon rounding boundary did not change overlayDescKey")
	}

	// M9: dim palette color change must invalidate overlayDescKey.
	keepPalette(t)
	kDimBefore := overlayDescKey(base, r, image.Rectangle{}, true)
	dim = color.RGBA{0x12, 0x34, 0x56, 0xff}
	if overlayDescKey(base, r, image.Rectangle{}, true) == kDimBefore {
		t.Fatal("M9 regression: dim palette color change did not change overlayDescKey")
	}

	// NIT1: distinct firmware progress floats that round to the same 1000-bucket (0.5049 vs 0.5051)
	// must NOT collide in overlayDescKey.
	sUpdA := base
	sUpdA.updateActive = true
	sUpdA.updatePhase = "downloading"
	sUpdA.updateProgress = 0.5049
	sUpdB := sUpdA
	sUpdB.updateProgress = 0.5051
	if overlayDescKey(sUpdA, r, image.Rectangle{}, true) == overlayDescKey(sUpdB, r, image.Rectangle{}, true) {
		t.Fatal("NIT1 regression: updateProgress 0.5049 and 0.5051 collided in overlayDescKey")
	}

	// Verify unionBandY covers both previous and new bands tightly.
	oldB := []image.Rectangle{image.Rect(10, 20, 200, 60)}
	newB := []image.Rectangle{image.Rect(10, 40, 200, 95)}
	y0, y1 := unionBandY(oldB, newB, 480)
	if y0 != 20 || y1 != 95 {
		t.Fatalf("unionBandY = (%d, %d), want (20, 95)", y0, y1)
	}
	// Empty inputs return (0, 0).
	if y0, y1 := unionBandY(nil, nil, 480); y0 != 0 || y1 != 0 {
		t.Fatalf("unionBandY(nil,nil) = (%d, %d), want (0, 0)", y0, y1)
	}
}

func TestModeBDashTimersAndCueFavedKey(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 960, 480))
	r := newRenderer(img)
	at := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)

	dash := scene{
		now:      at,
		phase:    "idle",
		showDash: true,
		dashMode: config.DashboardDrawn,
		timers: []timer.Countdown{
			{Name: "Pasta", Total: 10 * time.Minute, Left: 5 * time.Minute, Active: true},
		},
	}
	if !dashTimersOverlayActive(dash) || !gpuOverlayActive(dash) {
		t.Fatal("drawn dashboard with running timer must activate Mode B overlay")
	}
	if gpuTransientOverlayActive(dash) {
		t.Fatal("running dashboard timer alone must not count as a transient overlay blocking drawer close")
	}

	// Sheet, drawer, volume, announcement, or drawer-close suppression hide the timer chip.
	suppressed := dash
	suppressed.showDrawer = true
	if dashTimersOverlayActive(suppressed) {
		t.Fatal("drawer open must suppress dashboard timer chip")
	}
	if overlayDescKeyWith(dash, r, image.Rectangle{}, false, false, dashExtraModeB{}, colRoomHeard) == overlayDescKey(dash, r, image.Rectangle{}, false) {
		t.Fatal("allowDashTimers=false must differ from active dashboard timer overlay key")
	}

	// Critical notification pulse suppresses the timer chip and its tap box.
	crit := dash
	crit.showNotification = true
	crit.notifyPulse = 0.5
	crit.notification = notify.Notification{Title: "Alert", Critical: true}
	clear(img.Pix)
	r.setTimersAt(image.Rectangle{})
	r.drawModeBOverlays(crit, false)
	if !r.timersAtRect().Empty() {
		t.Fatalf("critical pulse should not register dashboard timersAt, got %v", r.timersAtRect())
	}

	// Descriptor key must change when remaining time or timer count changes.
	k1 := overlayDescKey(dash, r, image.Rectangle{}, false)
	dashTick := dash
	dashTick.timers = []timer.Countdown{{Name: "Pasta", Total: 10 * time.Minute, Left: 4*time.Minute + 59*time.Second, Active: true}}
	if overlayDescKey(dashTick, r, image.Rectangle{}, false) == k1 {
		t.Fatal("countdown tick did not invalidate overlayDescKey for dashboard timer chip")
	}
	dashTwo := dash
	dashTwo.timers = append(append([]timer.Countdown(nil), dash.timers...),
		timer.Countdown{Name: "Tea", Total: 3 * time.Minute, Left: 2 * time.Minute, Active: true})
	if overlayDescKey(dashTwo, r, image.Rectangle{}, false) == k1 {
		t.Fatal("adding a second running timer did not invalidate overlayDescKey")
	}

	// Drawing Mode B overlays paints the chip and registers timersAt; clearGPUOverlays(..., true)
	// clears it while clearGPUOverlays(..., false) (Glow clock) preserves it.
	clear(img.Pix)
	r.setTimersAt(image.Rectangle{})
	r.drawModeBOverlays(dash, false)
	box := r.timersAtRect()
	if box.Empty() {
		t.Fatal("drawModeBOverlays did not register timersAt for running dashboard timer")
	}
	bands, _, _ := scanOverlayBands(img, nil)
	if len(bands) == 0 {
		t.Fatal("drawModeBOverlays painted no pixels for dashboard timer chip")
	}
	r.clearGPUOverlays(image.Rectangle{}, false)
	if r.timersAtRect() != box {
		t.Fatalf("clearGPUOverlays(clearAlerts=false) clobbered timersAt: got %v, want %v", r.timersAtRect(), box)
	}
	r.clearGPUOverlays(image.Rectangle{}, true)
	if !r.timersAtRect().Empty() {
		t.Fatalf("clearGPUOverlays(clearAlerts=true) left timersAt=%v", r.timersAtRect())
	}

	// Show cue GPU key must distinguish Music Assistant favorite star state (#1120) and answer reviewPage (#1181).
	np := scene{now: at, phase: "idle", nowPlaying: true, cue: "listening"}
	kUnfav := cueGPUKeyOf(np, r)
	np.faved = true
	kFav := cueGPUKeyOf(np, r)
	if kFav == kUnfav {
		t.Fatal("cueGPUKeyOf did not distinguish s.faved state")
	}
	np.reviewPage = 2
	if cueGPUKeyOf(np, r) == kFav {
		t.Fatal("cueGPUKeyOf did not distinguish s.reviewPage")
	}
}

func TestModeBLongerSignAddonCameraAndDashPictureWeatherHash(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 960, 480))
	r := newRenderer(img)
	at := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)

	// 1. Longer listening sign (#1182): activates Mode B, changes key on addon/left ticks,
	// registers longerAt when drawn, and is cleared by clearGPUOverlays.
	base := scene{now: at, phase: "idle"}
	longer := base
	longer.longer = longerView{addon: "Helper", left: 75}
	if !gpuTransientOverlayActive(longer) || !gpuOverlayActive(longer) {
		t.Fatal("longer listening must activate Mode B transient overlay")
	}
	if !gpuWeatherFXBlocked(longer) {
		t.Fatal("longer listening must block full-screen weather FX")
	}
	kBase := overlayDescKey(base, r, image.Rectangle{}, false)
	kLong1 := overlayDescKey(longer, r, image.Rectangle{}, false)
	if kLong1 == kBase {
		t.Fatal("overlayDescKey did not change when longer listening became active")
	}
	longerTick := longer
	longerTick.longer.left = 74
	if overlayDescKey(longerTick, r, image.Rectangle{}, false) == kLong1 {
		t.Fatal("overlayDescKey did not change on longer listening countdown tick")
	}
	clear(img.Pix)
	r.setLongerAt(image.Rectangle{})
	r.drawModeBOverlays(longer, false)
	if r.longerAtRect().Empty() {
		t.Fatal("drawModeBOverlays did not register longerAt for longer listening sign")
	}
	bands, _, _ := scanOverlayBands(img, nil)
	if len(bands) == 0 {
		t.Fatal("drawModeBOverlays painted no pixels for longer listening sign")
	}
	r.clearGPUOverlays(image.Rectangle{}, true)
	if !r.longerAtRect().Empty() {
		t.Fatalf("clearGPUOverlays left longerAt=%v", r.longerAtRect())
	}

	// 2. Cue GPU key must distinguish longer listening addon and remaining seconds.
	cueS := scene{now: at, phase: "idle", cue: "listening", longer: longerView{addon: "Helper", left: 75}}
	ck1 := cueGPUKeyOf(cueS, r)
	cueS.longer.left = 74
	if cueGPUKeyOf(cueS, r) == ck1 {
		t.Fatal("cueGPUKeyOf did not distinguish s.longer.left")
	}

	// 3. Camera GPU overlay key must distinguish add-on ownership (#1191).
	v := home.CameraView{Entity: "camera.front", Name: "Front"}
	camK1 := cameraOverlayKey(base, r, v, false, false, false, 30)
	v.Addon = "doorbell"
	v.AddonName = "Doorbell"
	camK2 := cameraOverlayKey(base, r, v, false, false, false, 30)
	if camK2 == camK1 {
		t.Fatal("cameraOverlayKey did not distinguish Addon/AddonName")
	}
	v.AddonName = "Porch"
	if cameraOverlayKey(base, r, v, false, false, false, 30) == camK2 {
		t.Fatal("cameraOverlayKey did not distinguish changed AddonName")
	}

	// 4. Dashboard picture tile hash must distinguish Weather flag (#1202).
	pic := dashboard.Picture{Name: "Garden"}
	h1 := newFNV64()
	h1.dashPicture(pic)
	pic.Weather = true
	h2 := newFNV64()
	h2.dashPicture(pic)
	if h1.h == h2.h {
		t.Fatal("fnv64.dashPicture did not distinguish Weather flag")
	}

	// 5. M1: gpuWeatherParams always sends all 4 vec4s so full-screen weather clears prior clip/scroll uniforms.
	fullP := gpuWeatherParams(1.25, 1, image.Rectangle{}, 0, 0, 0)
	if len(fullP) != 4 || fullP[2] != [4]float32{} || fullP[3] != [4]float32{} {
		t.Fatalf("M1 regression: full-screen gpuWeatherParams = %v, want 4 vec4s with zero clip/scroll", fullP)
	}

	// 6. M2: failed/oversized weather picture with gpuPictureBaseOnly=true MUST still draw Elements & Name.
	clear(img.Pix)
	r.gpuPictureBaseOnly = true
	picRect := image.Rect(40, 40, 440, 280)
	r.pictureFace(picRect, picRect, dashboard.Picture{
		Name:     "Broken",
		Weather:  true,
		Failed:   true,
		Shape:    image.Pt(400, 240),
		Elements: []dashboard.Element{{X: 0.5, Y: 0.5, Label: "Lamp"}},
	}, r.palette(dashboard.Theme{}), nil)
	r.gpuPictureBaseOnly = false
	if bands, _, _ := scanOverlayBands(img, nil); len(bands) == 0 {
		t.Fatal("M2 regression: failed weather picture with gpuPictureBaseOnly=true lost its elements and name")
	}

	// 7. M3: claiming t4 (fxSlotDrawer) from fxOwnerDash must NOT clear lastLive("dash"), while claiming t0 does.
	var ui gpuUIState
	ui.lastLive = gpuLastLiveFrame{valid: true, source: "dash"}
	ui.texOwner[fxSlotPage] = fxOwnerDash
	ui.texOwner[fxSlotDrawer] = fxOwnerDash
	ui.dash.picOvGen = 7
	ui.claimSlot(fxSlotDrawer, fxOwnerSlide)
	if !ui.lastLive.valid {
		t.Fatal("M3 regression: claiming fxSlotDrawer from fxOwnerDash cleared lastLive(dash)")
	}
	if ui.dash.picOvGen != 0 {
		t.Fatal("M3 regression: claiming fxSlotDrawer did not invalidate dash.picOvGen")
	}
	ui.claimSlot(fxSlotPage, fxOwnerScroll)
	if ui.lastLive.valid {
		t.Fatal("claiming fxSlotPage from fxOwnerDash should clear lastLive(dash)")
	}

	// 8. M4: gpuCueMovingPage must treat dashboard picture weather as a moving page.
	wxDash := scene{now: at, phase: "idle", showDash: true, dashMode: config.DashboardDrawn, picFx: fxRain}
	if !gpuCueMovingPage(wxDash, r, at) {
		t.Fatal("M4 regression: gpuCueMovingPage returned false for dashboard with active picFx")
	}
}
