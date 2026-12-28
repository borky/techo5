//go:build !dot && !spot

package display

import (
	"image"
	"path/filepath"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/touch"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

// When a dashboard times out (ReturnAfter), dashScene clears any open Drawn/Tessera popup sheets
// even if an idle dashboard keeps the page up in a sheeted mode.
func TestDashSceneTimeoutClearsPopups(t *testing.T) {
	useConfig(t, filepath.Join(t.TempDir(), "state.json"))
	if err := config.Set().Dashboard().Mode(config.DashboardDrawn); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Dashboard().Idle(true); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Dashboard().ReturnAfter(30); err != nil {
		t.Fatal(err)
	}
	f := dashboard.Get()
	t.Cleanup(func() {
		f.ClearOverride()
		f.CloseDrawn()
		_ = config.Set().Dashboard().Mode(config.DashboardOff)
		_ = config.Set().Dashboard().Idle(false)
		_ = config.Set().Dashboard().ReturnAfter(0)
	})
	if err := f.Show("other/view", "drawn"); err != nil {
		t.Fatal(err)
	}

	d := &Display{
		r:           newRenderer(image.NewRGBA(image.Rect(0, 0, showWide, showHigh))),
		poke:        make(chan struct{}, 1),
		dash:        true,
		dashHeld:    false,
		dashTouched: time.Now().Add(-time.Hour),
		dashFollow:  true,
		dashColor:   &dashboard.LightColor{Entity: "light.desk"},
		dashMedia:   &mediaSheet{entity: "media_player.den"},
		dashClimate: &climateSheet{entity: "climate.hall"},
		dashFan:     &fanSheet{entity: "fan.bedroom"},
		dashLibrary: &librarySheet{},
	}

	s := scene{phase: "idle"}
	d.dashScene(&s, false)

	if d.dash {
		t.Error("timed-out dashboard stayed active")
	}
	if !s.showDash {
		t.Error("expected idle drawn dashboard to remain shown after timeout")
	}
	if got := f.ActivePath(); got != "" {
		t.Errorf("ActivePath after timeout = %q, want empty", got)
	}
	if d.dashColor != nil || d.dashMedia != nil || d.dashClimate != nil || d.dashFan != nil || d.dashLibrary != nil {
		t.Errorf("timeout left popup sheets set on Display: color=%v media=%v climate=%v fan=%v library=%v",
			d.dashColor != nil, d.dashMedia != nil, d.dashClimate != nil, d.dashFan != nil, d.dashLibrary != nil)
	}
	if s.dashColor != nil || s.dashMedia != nil || s.dashClimate != nil || s.dashFan != nil || s.dashLibrary != nil {
		t.Errorf("timeout left popup sheets in scene: color=%v media=%v climate=%v fan=%v library=%v",
			s.dashColor != nil, s.dashMedia != nil, s.dashClimate != nil, s.dashFan != nil, s.dashLibrary != nil)
	}
}

func TestClearStaleGPUPageZonesPreservesActiveAndClearsGone(t *testing.T) {
	r := newRenderer(image.NewRGBA(image.Rect(0, 0, show8Wide, show8High)))
	seed := func() {
		r.zmu.Lock()
		r.addon.pageAt.id = "techo5-browser"
		r.addon.cardAt.id = "weather-card"
		r.addon.faceAt.id = "clock-face"
		r.deckZones = []image.Rectangle{image.Rect(0, 0, 40, 40)}
		r.deckClose = image.Rect(0, 0, 20, 20)
		r.videoZones = []videoZone{{r: image.Rect(0, 0, 40, 40)}}
		r.zmu.Unlock()
		r.drawnSound = image.Rect(0, 0, 30, 30)
		r.publishCameraTaps()
	}

	// Active pages in scene must be preserved (e.g. Cue over an add-on page or GPU deck/camera).
	seed()
	r.clearStaleGPUPageZones(scene{
		addonPage:  &addonPageView{id: "techo5-browser"},
		addonCard:  &addonCardView{id: "weather-card"},
		addonFace:  &addonFaceView{id: "clock-face"},
		showDeck:   true,
		showVideo:  true,
		showCamera: true,
	})
	r.zmu.Lock()
	if r.addon.pageAt.id == "" || r.addon.cardAt.id == "" || r.addon.faceAt.id == "" ||
		len(r.deckZones) == 0 || r.deckClose.Empty() || len(r.videoZones) == 0 {
		r.zmu.Unlock()
		t.Fatal("clearStaleGPUPageZones cleared active zones present in scene")
	}
	r.zmu.Unlock()
	if !r.cameraSoundTapped(image.Pt(10, 10)) {
		t.Fatal("clearStaleGPUPageZones cleared camera zones while showCamera=true")
	}

	// Absent pages in scene must all be cleared.
	r.clearStaleGPUPageZones(scene{})
	r.zmu.Lock()
	if r.addon.pageAt.id != "" || r.addon.cardAt.id != "" || r.addon.faceAt.id != "" ||
		len(r.deckZones) != 0 || !r.deckClose.Empty() || len(r.videoZones) != 0 {
		r.zmu.Unlock()
		t.Fatal("clearStaleGPUPageZones left stale zones set for inactive pages")
	}
	r.zmu.Unlock()
	if r.cameraSoundTapped(image.Pt(10, 10)) {
		t.Fatal("clearStaleGPUPageZones left stale camera sound tap zone set")
	}
}

func TestLocalBoardHandleTapAndEdgeSwipes(t *testing.T) {
	useConfig(t, filepath.Join(t.TempDir(), "state.json"))
	if err := config.Set().Dashboard().Mode(config.DashboardDrawn); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Dashboard().Path("local:edge-test"); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{
		"schema": 1,
		"id": "edge-test",
		"path": "edge-test",
		"title": "Edge Test",
		"theme": {"id": "glass"},
		"views": [{
			"path": "main",
			"title": "Main",
			"max_columns": 2,
			"sections": [
				{"column": 1, "cards": [
					{"type": "clock-weather", "entity": "weather.home"},
					{"type": "mini-media-player", "entity": "media_player.show"},
					{"type": "sensor", "entity": "sensor.temp", "grid_options": {"columns": 12}},
					{"type": "sensor", "entity": "sensor.hum", "grid_options": {"columns": 12}},
					{"type": "sensor", "entity": "sensor.press", "grid_options": {"columns": 12}},
					{"type": "sensor", "entity": "sensor.co2", "grid_options": {"columns": 12}},
					{"type": "sensor", "entity": "sensor.lux", "grid_options": {"columns": 12}},
					{"type": "sensor", "entity": "sensor.noise", "grid_options": {"columns": 12}},
					{"type": "sensor", "entity": "sensor.pm25", "grid_options": {"columns": 12}},
					{"type": "sensor", "entity": "sensor.voc", "grid_options": {"columns": 12}}
				]},
				{"column": 2, "cards": [
					{"type": "light", "entity": "light.lamp", "grid_options": {"columns": 12}},
					{"type": "sensor", "entity": "sensor.right_edge", "grid_options": {"columns": 12}},
					{"type": "sensor", "entity": "sensor.right_edge_2", "grid_options": {"columns": 12}}
				]}
			]
		}]
	}`)
	doc, err := dashdoc.Parse(raw)
	if err != nil {
		t.Fatalf("parse local board: %v", err)
	}
	boards.Get().Store().Put(doc, "", false)
	boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "media_player.show", State: "playing", Attrs: map[string]any{"friendly_name": "Show"}})
	boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "light.lamp", State: "on", Attrs: map[string]any{"friendly_name": "Lamp", "brightness": float64(128)}})
	boards.Get().EntitiesStore().Update(hass.LiveEntity{ID: "sensor.right_edge", State: "42", Attrs: map[string]any{"friendly_name": "Right"}})
	f := dashboard.Get()
	t.Cleanup(func() {
		resetBoardPopup()
		f.ClearOverride()
		f.CloseDrawn()
		_ = boards.Get().Store().Delete(doc.ID(), "")
		_ = config.Set().Dashboard().Mode(config.DashboardOff)
		_ = config.Set().Dashboard().HideHandle(false)
	})

	img := image.NewRGBA(image.Rect(0, 0, show8Wide, show8High))
	r := newRenderer(img)
	drawn := f.Drawn(show8Wide)
	if drawn.Local == nil {
		t.Fatal("expected LocalBoard from dashboard.Get().Drawn")
	}
	r.draw(scene{now: time.Now(), phase: "idle", showDash: true, dashMode: config.DashboardDrawn, drawn: drawn})

	d := &Display{r: r, poke: make(chan struct{}, 1), on: true, dash: true, dashShowing: true, dashFollow: true}

	// Verify Column 1 actually overlaps the handle tap strip (reproducing the 8px-margin bug).
	if d.tileAt(r.s(12), show8High/2) == nil {
		t.Fatalf("test setup expected a card tile behind handle at x=%d y=%d", r.s(12), show8High/2)
	}

	// 1. Tapping the visible handle MUST close Local Dashboard despite the card behind it.
	d.dashGesture(touch.Gesture{Kind: touch.Tap, X: r.s(12), Y: show8High / 2})
	if d.dash {
		t.Fatal("tapping visible left handle did not close Local Dashboard")
	}

	// 2. With HideHandle=true, tapping that same strip must NOT close Local Dashboard.
	d.dash = true
	if err := config.Set().Dashboard().HideHandle(true); err != nil {
		t.Fatal(err)
	}
	d.dashGesture(touch.Gesture{Kind: touch.Tap, X: r.s(12), Y: show8High / 2})
	if !d.dash {
		t.Fatal("tapping hidden handle strip closed Local Dashboard")
	}
	_ = config.Set().Dashboard().HideHandle(false)

	// 3. While a More-Info popup is open, tapping the handle area must NOT close the dashboard.
	d.dash = true
	d.openBoardPopup("light.lamp", "Lamp")
	d.dashGesture(touch.Gesture{Kind: touch.Tap, X: r.s(12), Y: show8High / 2})
	if !d.dash {
		t.Fatal("tapping handle while More-Info popup is open closed Local Dashboard instead of popup")
	}
	resetBoardPopup()

	// 4. Rightward swipe starting inside the left edge band (x=48) over a non-slider card closes
	// Local Dashboard mid-swipe AND swallows trailing Drag/Release so dashScroll is never corrupted.
	d.dash, d.dashScroll = true, 300
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 48, Y: show8High / 2})
	d.gesture(touch.Gesture{Kind: touch.Hold, X: 48, Y: show8High / 2, Moved: true})
	d.gesture(touch.Gesture{Kind: touch.Drag, X: 48 + r.s(90), Y: show8High / 2})
	if d.dash {
		t.Fatal("left-edge rightward swipe over non-slider card did not close Local Dashboard")
	}
	// Trailing Drag + Release from the same finger must be swallowed cleanly (no scroll jump!).
	d.gesture(touch.Gesture{Kind: touch.Drag, X: 48 + r.s(150), Y: show8High/2 + r.s(120)})
	d.gesture(touch.Gesture{Kind: touch.Release, X: 48 + r.s(155), Y: show8High/2 + r.s(120)})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 48 + r.s(155), Y: show8High/2 + r.s(120)})
	if d.dashScroll != 300 {
		t.Fatalf("trailing Drag after mid-swipe close corrupted dashScroll: got %d, want 300", d.dashScroll)
	}
	// Same check for bezel x=10 through d.gesture (must arm edge swallow AND preserve edgeDone).
	d.dash, d.dashScroll = true, 300
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 10, Y: show8High / 2})
	d.gesture(touch.Gesture{Kind: touch.Hold, X: 10, Y: show8High / 2, Moved: true})
	d.gesture(touch.Gesture{Kind: touch.Drag, X: 10 + r.s(90), Y: show8High / 2})
	if d.dash {
		t.Fatal("bezel rightward swipe did not close Local Dashboard")
	}
	if !d.swallowEdgeSwipe(touch.Gesture{Kind: touch.Drag}) {
		t.Fatal("bezel rightward swipe did not arm edge swallow")
	}
	d.gesture(touch.Gesture{Kind: touch.Drag, X: 10 + r.s(160), Y: show8High/2 + r.s(120)})
	d.gesture(touch.Gesture{Kind: touch.Release, X: 10 + r.s(165), Y: show8High/2 + r.s(120)})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 10 + r.s(165), Y: show8High/2 + r.s(120)})
	if d.dashScroll != 300 {
		t.Fatalf("trailing Drag after bezel close corrupted dashScroll: got %d, want 300", d.dashScroll)
	}

	// 4b. Secondary() local dashboard opened over saved Tessera: trailing Drag after closing the
	// secondary local view must be swallowed (must not feed Tessera scrolling or page turn).
	if err := config.Set().Dashboard().Mode(config.DashboardTessera); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Dashboard().Path("home/main"); err != nil {
		t.Fatal(err)
	}
	if err := f.Show("local:edge-test", "drawn"); err != nil {
		t.Fatal(err)
	}
	if !f.Secondary() {
		t.Fatal("expected local drawn view over saved Tessera to be Secondary")
	}
	d.dash, d.dashShowing, d.dashScroll = true, true, 0
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 48, Y: show8High / 2})
	d.gesture(touch.Gesture{Kind: touch.Hold, X: 48, Y: show8High / 2, Moved: true})
	d.gesture(touch.Gesture{Kind: touch.Drag, X: 48 + r.s(90), Y: show8High / 2})
	if f.Secondary() {
		t.Fatal("left-edge swipe did not close Secondary local board")
	}
	d.gesture(touch.Gesture{Kind: touch.Drag, X: 48 + r.s(220), Y: show8High / 2})
	d.gesture(touch.Gesture{Kind: touch.Release, X: 48 + r.s(230), Y: show8High / 2})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 48 + r.s(230), Y: show8High / 2})
	if d.dashDrag.down || d.dashDrag.scrolling {
		t.Fatalf("trailing Drag leaked into underlying Tessera dashboard: drag=%+v", d.dashDrag)
	}
	// Temporary Tessera view over a saved local: path: ActivePath() is still local:, but ActiveMode()
	// is Tessera, so handleTapped must still check tileAt == nil.
	if err := config.Set().Dashboard().Mode(config.DashboardDrawn); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Dashboard().Path("local:edge-test"); err != nil {
		t.Fatal(err)
	}
	if err := f.Show("", "tessera"); err != nil {
		t.Fatal(err)
	}
	if f.ActiveMode() != config.DashboardTessera {
		t.Fatalf("expected temporary Tessera ActiveMode, got %q", f.ActiveMode())
	}
	if d.handleTapped(r.s(12), show8High/2, false) {
		t.Fatal("handleTapped bypassed tileAt check under temporary Tessera view")
	}
	f.ClearOverride()

	// 5. Leftward swipe starting inside right edge band opens the Drawer mid-swipe.
	d.dash, d.drawer = true, false
	startRight := show8Wide - 48
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: startRight, Y: show8High / 2})
	d.gesture(touch.Gesture{Kind: touch.Hold, X: startRight, Y: show8High / 2, Moved: true})
	d.gesture(touch.Gesture{Kind: touch.Drag, X: startRight - r.s(90), Y: show8High / 2})
	if !d.drawer {
		t.Fatal("right-edge leftward swipe over non-slider card did not open Drawer")
	}
	d.gesture(touch.Gesture{Kind: touch.Release, X: startRight - r.s(95), Y: show8High / 2})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: startRight - r.s(95), Y: show8High / 2})

	// 6. Vertical drag inside the left edge band (including x=20 on a non-slider card) must still
	// scroll rather than being blocked by bezel or closing Local Dashboard.
	if _, content := r.dash(); content <= show8High {
		t.Fatalf("test setup expected scrollable content > %d, got %d", show8High, content)
	}
	d.dash, d.drawer, d.dashScroll = true, false, 0
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactDown, X: 20, Y: show8High / 2})
	d.gesture(touch.Gesture{Kind: touch.Hold, X: 20, Y: show8High / 2, Moved: true})
	d.gesture(touch.Gesture{Kind: touch.Drag, X: 22, Y: show8High/2 - r.s(80)})
	d.gesture(touch.Gesture{Kind: touch.Release, X: 22, Y: show8High/2 - r.s(80)})
	d.edgeSwipeContact(touch.Contact{ID: 0, Phase: touch.ContactUp, X: 22, Y: show8High/2 - r.s(80)})
	if !d.dash {
		t.Fatal("vertical drag at x=20 closed Local Dashboard instead of scrolling")
	}
	if d.dashScroll == 0 {
		t.Fatal("vertical drag at x=20 on non-slider card did not scroll Local Dashboard")
	}

	// 7. Horizontal drag on a light slider card past the bezel must slide brightness, NOT open Drawer.
	var lightTile *dashTile
	tiles, _ := r.dash()
	for i := range tiles {
		if tiles[i].entity == "light.lamp" && tiles[i].adjust != nil {
			lightTile = &tiles[i]
			break
		}
	}
	if lightTile == nil {
		t.Fatal("light.lamp slider tile not found")
	}
	sx := show8Wide - 48 // inside right drawerEdge, on the light slider tile
	sy := lightTile.r.Min.Y + lightTile.r.Dy()/2
	d.dash, d.drawer = true, false
	d.dashGesture(touch.Gesture{Kind: touch.Hold, X: sx, Y: sy, Moved: true})
	d.dashGesture(touch.Gesture{Kind: touch.Drag, X: sx - r.s(90), Y: sy})
	if d.drawer {
		t.Fatal("dragging light brightness slider near right edge opened Drawer instead of sliding")
	}
	if d.dashAdjust.entity != "light.lamp" {
		t.Fatalf("expected active brightness slide on light.lamp, got %q", d.dashAdjust.entity)
	}
	d.dashGesture(touch.Gesture{Kind: touch.Release, X: sx - r.s(90), Y: sy})

	// 8. Starting right on the outer bezel (x < r.s(dashHandleTap)) over a slider card STILL opens Drawer.
	d.dash, d.drawer = true, false
	bx := show8Wide - r.s(dashHandleTap) + 2
	d.dashGesture(touch.Gesture{Kind: touch.Hold, X: bx, Y: sy, Moved: true})
	d.dashGesture(touch.Gesture{Kind: touch.Drag, X: bx - r.s(90), Y: sy})
	if !d.drawer {
		t.Fatal("bezel swipe over light slider card did not open Drawer")
	}
	d.dashGesture(touch.Gesture{Kind: touch.Release, X: bx - r.s(95), Y: sy})
}
