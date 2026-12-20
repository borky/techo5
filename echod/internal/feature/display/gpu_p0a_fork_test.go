//go:build !dot && !spot

package display

import (
	"image"
	"image/color"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/alarm"
	"github.com/HuskerMinion/techo5/echod/internal/feature/announce"
	"github.com/HuskerMinion/techo5/echod/internal/feature/notify"
	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
	"github.com/HuskerMinion/techo5/echod/internal/feature/remind"
	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

// TestGPUP0aPrivacyAndPrecedenceMatrix verifies that privacy indicators (streamingDot, room
// listening), update overlays, calls, rings, and higher-precedence pages are never hidden by GPU
// weather, turn-visualizer, face-turn, or fullscreen video paths.
func TestGPUP0aPrivacyAndPrecedenceMatrix(t *testing.T) {
	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.Local)

	// 1. Weather clock particles: clean rainy clock allowed; streaming, listening, or update blocks.
	wxBase := scene{now: at, phase: "idle", artFx: fxRain}
	if gpuWeatherFXBlocked(wxBase) {
		t.Fatal("clean rainy clock unexpectedly blocked by gpuWeatherFXBlocked")
	}
	for _, tc := range []struct {
		name string
		mod  func(*scene)
	}{
		{"streaming", func(s *scene) { s.streaming = true }},
		{"listening", func(s *scene) { s.listening = true }},
		{"updateActive", func(s *scene) { s.updateActive = true }},
	} {
		s := wxBase
		tc.mod(&s)
		if !gpuWeatherFXBlocked(s) {
			t.Errorf("gpuWeatherFXBlocked(%s) = false, want true", tc.name)
		}
	}

	// 2. Turn visualizers (bars/orb) and Face turn: clean turn allowed; every privacy indicator,
	// overlay, and higher-precedence page in render.draw blocks both.
	barsBase := scene{now: at, phase: "listening", eq: &eqView{style: "bars", phase: "listening"}}
	faceBase := scene{now: at, phase: "listening", eq: &eqView{style: "face", phase: "listening"}}
	if gpuTurnVisBlocked(barsBase) {
		t.Fatal("clean bars turn unexpectedly blocked")
	}
	if gpuFaceTurnBlocked(faceBase) {
		t.Fatal("clean face turn unexpectedly blocked")
	}
	blockers := []struct {
		name string
		mod  func(*scene)
	}{
		{"streaming", func(s *scene) { s.streaming = true }},
		{"listening", func(s *scene) { s.listening = true }},
		{"callOverPage", func(s *scene) { s.call = phone.State{Phase: phone.Talking}; s.callBar = callBarDetails }},
		{"callPageUp", func(s *scene) { s.call = phone.State{Phase: phone.Talking} }},
		{"ring", func(s *scene) { s.ring.alarm = &alarm.Ring{Label: "Wake"} }},
		{"updateActive", func(s *scene) { s.updateActive = true }},
		{"addonPage", func(s *scene) { s.addonPage = &addonPageView{id: "test"} }},
		{"ytapp", func(s *scene) { s.ytapp = &ytAppView{} }},
		{"custom", func(s *scene) { s.custom = customView{name: "info"} }},
		{"showCast", func(s *scene) { s.showCast = true }},
		{"appsPop", func(s *scene) { s.appsPop = true }},
		{"photoHide", func(s *scene) { s.photoHide = &photoHideView{} }},
		{"showAlert", func(s *scene) { s.showAlert = true }},
		{"showCalendar", func(s *scene) { s.showCalendar = true }},
		{"showWeather", func(s *scene) { s.showWeather = true }},
		{"showDash", func(s *scene) { s.showDash = true }},
		{"showDeck", func(s *scene) { s.showDeck = true }},
		{"showNotification", func(s *scene) { s.showNotification = true }},
		{"popup", func(s *scene) { s.popup = &hass.Event{Summary: "Meeting"} }},
	}
	for _, tc := range blockers {
		sb := barsBase
		tc.mod(&sb)
		if !gpuTurnVisBlocked(sb) {
			t.Errorf("gpuTurnVisBlocked(%s) = false, want true", tc.name)
		}
		sf := faceBase
		tc.mod(&sf)
		if !gpuFaceTurnBlocked(sf) {
			t.Errorf("gpuFaceTurnBlocked(%s) = false, want true", tc.name)
		}
	}

	// 3. Fullscreen live video: streamingDot (streaming / listening) and updateOverlay must be
	// covered by r.videoOver so PresentFrame/PresentMM21 blends every non-zero pixel.
	playing := video.State{ID: 1, Phase: video.Playing, Frames: true, Title: "Clip", Dur: time.Minute}
	for _, tc := range []struct {
		name string
		s    scene
	}{
		{"streaming_only", scene{now: at, phase: "idle", showVideo: true, videoLive: true, video: playing, streaming: true}},
		{"listening_only", scene{now: at, phase: "idle", showVideo: true, videoLive: true, video: playing, listening: true}},
		{"both_dots_with_controls", scene{now: at, phase: "idle", showVideo: true, videoLive: true, videoControls: true, video: playing, streaming: true, listening: true}},
		{"update_overlay", scene{now: at, phase: "idle", showVideo: true, videoLive: true, video: playing, updateActive: true, updateTarget: "v1.7.0"}},
	} {
		img := image.NewRGBA(image.Rect(0, 0, 960, 480))
		r := newRenderer(img)
		r.draw(tc.s)
		if r.videoOver.Empty() {
			t.Fatalf("%s: r.videoOver is empty, overlay would be invisible over video", tc.name)
		}
		nonZero := 0
		for y := 0; y < 480; y++ {
			for x := 0; x < 960; x++ {
				if img.Pix[img.PixOffset(x, y)+3] != 0 {
					nonZero++
					if !image.Pt(x, y).In(r.videoOver) {
						t.Fatalf("%s: non-zero overlay pixel at (%d,%d) outside r.videoOver %v", tc.name, x, y, r.videoOver)
					}
				}
			}
		}
		if nonZero == 0 {
			t.Fatalf("%s: expected overlay pixels on canvas, found none", tc.name)
		}
	}
}

func assertPremulAndParity(t *testing.T, name string, w, h int, drawFn func(r *renderer), tol int) {
	t.Helper()
	bgs := []color.RGBA{
		{0, 0, 0, 255},
		{110, 125, 140, 255},
		{235, 228, 215, 255},
	}

	// Mode B: draw onto cleared transparent canvas.
	transImg := image.NewRGBA(image.Rect(0, 0, w, h))
	rTrans := newRenderer(transImg)
	clear(transImg.Pix)
	drawFn(rTrans)

	// Verify strict premultiplied alpha invariant: max(R, G, B) <= A on every pixel.
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := transImg.PixOffset(x, y)
			r, g, b, a := transImg.Pix[i], transImg.Pix[i+1], transImg.Pix[i+2], transImg.Pix[i+3]
			if r > a || g > a || b > a {
				t.Fatalf("%s: non-premultiplied pixel at (%d,%d): RGBA(%d,%d,%d,%d)", name, x, y, r, g, b, a)
			}
		}
	}

	// Verify compositing Mode B over 3 opaque backgrounds matches direct Mode A within tolerance.
	for _, bg := range bgs {
		opaqueImg := image.NewRGBA(image.Rect(0, 0, w, h))
		fillCanvas(opaqueImg, bg)
		rOpaque := newRenderer(opaqueImg)
		drawFn(rOpaque)

		maxDiff := 0
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				i := transImg.PixOffset(x, y)
				sr, sg, sb, sa := uint32(transImg.Pix[i]), uint32(transImg.Pix[i+1]), uint32(transImg.Pix[i+2]), uint32(transImg.Pix[i+3])
				inv := 255 - sa
				cr := int(min(sr+(uint32(bg.R)*inv+127)/255, 255))
				cg := int(min(sg+(uint32(bg.G)*inv+127)/255, 255))
				cb := int(min(sb+(uint32(bg.B)*inv+127)/255, 255))
				or, og, ob := int(opaqueImg.Pix[i]), int(opaqueImg.Pix[i+1]), int(opaqueImg.Pix[i+2])
				for _, d := range []int{absInt(cr - or), absInt(cg - og), absInt(cb - ob)} {
					if d > maxDiff {
						maxDiff = d
					}
				}
			}
		}
		if maxDiff > tol {
			t.Errorf("%s over bg %v: max channel diff = %d, want <= %d", name, bg, maxDiff, tol)
		}
	}
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// TestModeBTransparentAlphaHelpersAndOverlays verifies that every fixed low-level painting helper
// and all 9 Mode B deferred overlays produce valid premultiplied RGBA on a transparent canvas and
// composite cleanly over dark, mid, and light backgrounds matching direct Mode A rendering.
func TestModeBTransparentAlphaHelpersAndOverlays(t *testing.T) {
	keepPalette(t)
	at := time.Date(2026, 12, 20, 14, 30, 0, 0, time.Local)

	// 1. Low-level helpers fixed in P0a.
	assertPremulAndParity(t, "paint.lay", 160, 120, func(r *renderer) {
		r.over.ground = color.RGBA{22, 18, 15, 255}
		alpha := make([]uint8, 80*40)
		for i := range alpha {
			alpha[i] = uint8((i * 7) % 256)
		}
		r.lay(&patchShape{parts: []patchPart{{area: image.Rect(20, 20, 100, 60), alpha: alpha}}})
	}, 2)

	assertPremulAndParity(t, "paint.overlapLay", 160, 120, func(r *renderer) {
		m := image.NewAlpha(image.Rect(0, 0, 40, 40))
		under := image.NewAlpha(image.Rect(0, 0, 40, 40))
		for i := range m.Pix {
			m.Pix[i] = uint8((i * 11) % 256)
			under.Pix[i] = uint8((i * 5) % 256)
		}
		r.overlapLay(m, image.Pt(20, 20), color.RGBA{240, 190, 80, 255}, under, image.Pt(10, 20))
	}, 2)

	assertPremulAndParity(t, "turnPut", 120, 80, func(r *renderer) {
		for x := 10; x < 70; x++ {
			turnPut(r.dst, x, 30, color.RGBA{240, 160, 60, 255}, float64(x-10)/60.0)
		}
	}, 2)

	assertPremulAndParity(t, "turnShade", 160, 120, func(r *renderer) {
		turnShade(r.dst, image.Rect(10, 10, 150, 110), 0.65, 0.3, image.Rect(60, 40, 100, 80))
	}, 3)

	assertPremulAndParity(t, "dimAll", 96, 64, func(r *renderer) {
		r.dimAll(0.55)
	}, 3)

	assertPremulAndParity(t, "blendSpanFrom", 120, 60, func(r *renderer) {
		under := make([]uint8, len(r.dst.Pix))
		for i := 0; i+3 < len(under); i += 4 {
			under[i], under[i+1], under[i+2], under[i+3] = 40, 80, 160, 255
		}
		r.blendSpanFrom(20, 10, 100, under, 0.45)
	}, 2)

	assertPremulAndParity(t, "frost_edges", 160, 120, func(r *renderer) {
		pix := make([]uint8, 160*120*4)
		for i := 0; i+3 < len(pix); i += 4 {
			pix[i], pix[i+1], pix[i+2], pix[i+3] = 50, 90, 130, 255
		}
		r.frostPix = pix
		r.frost(image.Rect(20, 20, 140, 100), 18)
	}, 2)

	assertPremulAndParity(t, "glow.stretch_masked", 128, 128, func(r *renderer) {
		field := image.NewRGBA(image.Rect(0, 0, 16, 16))
		for i := 0; i+3 < len(field.Pix); i += 4 {
			field.Pix[i], field.Pix[i+1], field.Pix[i+2], field.Pix[i+3] = 180, 90, 40, 255
		}
		mask := image.NewAlpha(image.Rect(0, 0, 128, 128))
		for y := 16; y < 112; y++ {
			for x := 16; x < 112; x++ {
				mask.SetAlpha(x, y, color.Alpha{A: uint8((x + y) % 256)})
			}
		}
		var gb glowBuffers
		gb.stretch(r.dst, field, mask)
	}, 2)

	// 2. All 9 deferred Mode B overlays on Show 5 dimensions (960x480).
	const w, h = 960, 480
	assertPremulAndParity(t, "overlay_header", w, h, func(r *renderer) {
		r.header(scene{now: at, phase: "idle", muted: true, unlitMute: true, linkDown: linkPortal, addonListening: true})
	}, 4)

	assertPremulAndParity(t, "overlay_callBarDraw", w, h, func(r *renderer) {
		r.callBarDraw(scene{
			now:     at,
			phase:   "idle",
			call:    phone.State{Phase: phone.Talking, Peer: "Kitchen", Since: at.Add(-42 * time.Second)},
			callBar: callBarDetails,
		})
	}, 4)

	assertPremulAndParity(t, "overlay_recordingStrip", w, h, func(r *renderer) {
		r.recordingStrip(scene{now: at, phase: "idle", announceRecording: true, announcePeers: 2})
	}, 4)

	assertPremulAndParity(t, "overlay_announcementStrip", w, h, func(r *renderer) {
		r.announcementStrip(scene{
			now:              at,
			phase:            "idle",
			showAnnouncement: true,
			announcement:     announce.Message{From: "Kitchen", Text: "Dinner is ready"},
		})
	}, 4)

	assertPremulAndParity(t, "overlay_reminderCard", w, h, func(r *renderer) {
		r.reminderCard(scene{
			now:          at,
			phase:        "idle",
			showReminder: true,
			reminderFrom: "Office",
			reminder:     remind.Reminder{Label: "Take out the laundry"},
		})
	}, 4)

	assertPremulAndParity(t, "overlay_notifyCard", w, h, func(r *renderer) {
		r.notifyCard(scene{
			now:              at,
			phase:            "idle",
			showNotification: true,
			notification:     notify.Notification{Title: "Doorbell", Message: "Front door motion detected"},
		})
	}, 4)

	assertPremulAndParity(t, "overlay_popupCard", w, h, func(r *renderer) {
		ev := hass.Event{Summary: "Team Sync", Start: at.Add(10 * time.Minute), End: at.Add(40 * time.Minute)}
		r.popupCard(scene{now: at, phase: "idle", popup: &ev}, ev)
	}, 4)

	assertPremulAndParity(t, "overlay_updateOverlay", w, h, func(r *renderer) {
		r.updateOverlay(scene{now: at, phase: "idle", updateActive: true, updateTarget: "v1.7.0"})
	}, 4)

	assertPremulAndParity(t, "overlay_streamingDot", w, h, func(r *renderer) {
		r.streamingDot(scene{now: at, phase: "idle", streaming: true, listening: true})
	}, 3)
}
