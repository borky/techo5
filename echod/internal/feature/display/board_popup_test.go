//go:build !dot && !spot

package display

import (
	"image"
	"path/filepath"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
)

func TestBoardPopupRendersAllDeviceCapabilitiesAndZones(t *testing.T) {
	states := map[string]boards.EntityRecord{
		"light.wled_desk": {
			EntityID: "light.wled_desk",
			State:    "on",
			Attributes: map[string]any{
				"friendly_name":         "Desk WLED",
				"brightness":            float64(180),
				"color_temp_kelvin":     float64(3200),
				"min_color_temp_kelvin": float64(2000),
				"max_color_temp_kelvin": float64(6500),
				"rgb_color":             []any{float64(255), float64(140), float64(40)},
				"hs_color":              []any{float64(28), float64(85)},
				"supported_color_modes": []any{"rgb", "color_temp"},
				"effect":                "Rainbow",
				"effect_list":           []any{"Solid", "Rainbow", "Fireworks"},
				"preset":                "Gaming Glow",
				"preset_id":             float64(2),
				"preset_list": []any{
					map[string]any{"id": float64(1), "name": "Warm Cozy"},
					map[string]any{"id": float64(2), "name": "Gaming Glow"},
				},
				"direct_protocol": "wled",
			},
		},
		"cover.blinds": {
			EntityID: "cover.blinds",
			State:    "open",
			Attributes: map[string]any{
				"friendly_name":         "Office Blinds",
				"current_position":      float64(65),
				"current_tilt_position": float64(40),
			},
		},
		"climate.office": {
			EntityID: "climate.office",
			State:    "heat",
			Attributes: map[string]any{
				"friendly_name":       "Office Radiator",
				"current_temperature": float64(21.2),
				"temperature":         float64(22.5),
				"hvac_modes":          []any{"off", "heat", "auto"},
				"preset_modes":        []any{"eco", "comfort", "boost"},
				"preset_mode":         "comfort",
			},
		},
		"fan.bedroom": {
			EntityID: "fan.bedroom",
			State:    "on",
			Attributes: map[string]any{
				"friendly_name": "Bedroom Fan",
				"percentage":    float64(60),
				"oscillating":   true,
				"preset_modes":  []any{"breeze", "sleep"},
			},
		},
		"media_player.living": {
			EntityID: "media_player.living",
			State:    "playing",
			Attributes: map[string]any{
				"friendly_name":   "Living Speaker",
				"media_title":     "Bohemian Rhapsody",
				"media_artist":    "Queen",
				"volume_level":    float64(0.45),
				"is_volume_muted": false,
				"source":          "Spotify",
				"source_list":     []any{"Spotify", "AirPlay", "TV"},
			},
		},
		"lock.front_door": {
			EntityID:   "lock.front_door",
			State:      "locked",
			Attributes: map[string]any{"friendly_name": "Front Door"},
		},
		"switch.coffee": {
			EntityID:   "switch.coffee",
			State:      "on",
			Attributes: map[string]any{"friendly_name": "Coffee Plug", "power_w": float64(125.4), "direct_protocol": "shelly"},
		},
		"sensor.office_temp": {
			EntityID:   "sensor.office_temp",
			State:      "21.6",
			Attributes: map[string]any{"friendly_name": "Office Temp", "unit_of_measurement": "°C"},
		},
		"weather.home": {
			EntityID:   "weather.home",
			State:      "cloudy",
			Attributes: map[string]any{"friendly_name": "Home Weather", "temperature": float64(4.5), "humidity": float64(78)},
		},
	}

	th := resolveBoardTheme(dashdoc.ThemeConfig{ID: "glass"}, nil, true)
	area := image.Rect(0, 0, 1280, 800)
	_, blurred := getBoardBackdrop(1280, 800, th)
	m := newBoardMetrics(area, th)
	now := time.Now()

	for eid := range states {
		boardPopup.mu.Lock()
		boardPopup.open = true
		boardPopup.closing = false
		boardPopup.entity = eid
		boardPopup.name = eid
		boardPopup.openedAt = now.Add(-time.Second)
		boardPopup.scroll = 0
		boardPopup.mu.Unlock()

		img := image.NewRGBA(area)
		p := &paint{dst: img, w: 1280, h: 800, sNum: 1280, sDen: drawnFor}
		p.drawBoardPopup(area, blurred, th, m, boardRenderOpts{Now: now, States: states})

		boardPopup.mu.Lock()
		zones := append([]popupZone(nil), boardPopup.zones...)
		panel := boardPopup.panelRect
		boardPopup.open = false
		boardPopup.mu.Unlock()

		if panel.Empty() {
			t.Fatalf("%s: empty popup panel rect", eid)
		}
		if len(zones) == 0 {
			t.Fatalf("%s: expected at least close zone", eid)
		}
		if eid == "light.wled_desk" {
			var hasBri, hasCT, hasHue, hasPreset, hasEffect bool
			for _, z := range zones {
				switch z.kind {
				case popupZoneSliderBri:
					hasBri = true
				case popupZoneSliderCT:
					hasCT = true
				case popupZoneSliderHue:
					hasHue = true
				case popupZonePreset:
					hasPreset = true
				case popupZoneEffect:
					hasEffect = true
				}
			}
			if !hasBri || !hasCT || !hasHue || !hasPreset || !hasEffect {
				t.Fatalf("light.wled_desk missing controls: bri=%v ct=%v hue=%v preset=%v effect=%v",
					hasBri, hasCT, hasHue, hasPreset, hasEffect)
			}
		}
		if eid == "cover.blinds" {
			var hasPos, hasTilt bool
			for _, z := range zones {
				if z.kind == popupZoneSliderPos {
					hasPos = true
				}
				if z.kind == popupZoneSliderTilt {
					hasTilt = true
				}
			}
			if !hasPos || !hasTilt {
				t.Fatalf("cover.blinds missing sliders: pos=%v tilt=%v", hasPos, hasTilt)
			}
		}
	}
}

func TestBoardViewSlideAndLevelAnimations(t *testing.T) {
	t0 := time.Now()
	if dx, active := boardViewSlideOffset("b1", "overview", 0, t0); active || dx != 0 {
		t.Fatalf("initial view should not slide: dx=%d active=%v", dx, active)
	}
	if dx, active := boardViewSlideOffset("b1", "lights", 1, t0.Add(10*time.Millisecond)); !active || dx <= 0 {
		t.Fatalf("forward view switch should slide positive: dx=%d active=%v", dx, active)
	}
	if dx, active := boardViewSlideOffset("b1", "lights", 1, t0.Add(boardViewSlideDur+50*time.Millisecond)); active || dx != 0 {
		t.Fatalf("settled view switch should stop: dx=%d active=%v", dx, active)
	}

	// Level animation eases smoothly from 0 to 1 and settles cleanly.
	v0 := boardAnimLevel("light.test_anim", 0, t0, false)
	if v0 != 0 {
		t.Fatalf("initial level = %v, want 0", v0)
	}
	vStart := boardAnimLevel("light.test_anim", 1, t0.Add(10*time.Millisecond), false)
	vMid := boardAnimLevel("light.test_anim", 1, t0.Add(90*time.Millisecond), false)
	vEnd := boardAnimLevel("light.test_anim", 1, t0.Add(400*time.Millisecond), false)
	if vStart != 0 || vMid <= 0.1 || vMid >= 0.99 || vEnd != 1 {
		t.Fatalf("level easing unexpected: start=%v mid=%v end=%v", vStart, vMid, vEnd)
	}
}

func TestBoardPopupCapabilityAndClippingRegressions(t *testing.T) {
	// SF10: White-spectrum color_temp bulb with stray hs_color/rgb_color must NOT show color bar/swatches!
	ctOnly := boards.EntityRecord{
		EntityID: "light.white_bulb",
		State:    "on",
		Attributes: map[string]any{
			"friendly_name":         "Hall White Bulb",
			"brightness":            float64(180),
			"color_temp_kelvin":     float64(3000),
			"hs_color":              []any{float64(28), float64(60)},
			"rgb_color":             []any{float64(255), float64(200), float64(130)},
			"supported_color_modes": []any{"color_temp"},
		},
	}
	hasBri, hasCT, hasColor, _, _ := lightColorModes(ctOnly)
	if !hasBri || !hasCT || hasColor {
		t.Fatalf("color_temp-only bulb modes = bri:%v ct:%v color:%v, want true/true/false", hasBri, hasCT, hasColor)
	}

	// SF12: tap_action: none returns explicit Service=="none" marker (never nil/more-info).
	act := boardCardAction(map[string]any{"type": "tile", "entity": "light.white_bulb", "tap_action": map[string]any{"action": "none"}}, "light.white_bulb", nil)
	if act == nil || act.Service != "none" {
		t.Fatalf("tap_action:none returned %+v, want Service==\"none\"", act)
	}

	// SF11: supported_features strictly gates sliders even when current_position / volume_level exist.
	gatedStates := map[string]boards.EntityRecord{
		"cover.no_pos": {
			EntityID: "cover.no_pos", State: "open",
			Attributes: map[string]any{"current_position": float64(50), "supported_features": float64(1 | 2 | 8)}, // open/close/stop ONLY, no bit 4!
		},
		"media_player.no_vol": {
			EntityID: "media_player.no_vol", State: "playing",
			Attributes: map[string]any{"media_title": "X", "volume_level": float64(0.5), "supported_features": float64(1 | 16 | 32)}, // no bit 4!
		},
	}
	thG := resolveBoardTheme(dashdoc.ThemeConfig{ID: "glass"}, nil, true)
	areaG := image.Rect(0, 0, 1280, 800)
	_, blurG := getBoardBackdrop(1280, 800, thG)
	mG := newBoardMetrics(areaG, thG)
	nowG := time.Now()
	for _, eid := range []string{"cover.no_pos", "media_player.no_vol"} {
		boardPopup.mu.Lock()
		boardPopup.open, boardPopup.closing, boardPopup.entity, boardPopup.openedAt, boardPopup.scroll = true, false, eid, nowG.Add(-time.Second), 0
		boardPopup.mu.Unlock()
		img := image.NewRGBA(areaG)
		p := &paint{dst: img, w: 1280, h: 800, sNum: 1280, sDen: drawnFor}
		p.drawBoardPopup(areaG, blurG, thG, mG, boardRenderOpts{Now: nowG, States: gatedStates})
		boardPopup.mu.Lock()
		for _, z := range boardPopup.zones {
			if z.kind == popupZoneSliderPos || z.kind == popupZoneSliderVol {
				boardPopup.open = false
				boardPopup.mu.Unlock()
				t.Fatalf("%s showed slider zone %d despite missing supported_features bit", eid, z.kind)
			}
		}
		boardPopup.open = false
		boardPopup.mu.Unlock()
	}

	// MF3: Verify full reachability of bottom controls at max scroll across 960x480, 480x960, 1280x800.
	states := map[string]boards.EntityRecord{
		"media_player.m": {
			EntityID: "media_player.m", State: "playing",
			Attributes: map[string]any{
				"media_title": "Song", "volume_level": float64(0.5),
				"source": "TV", "source_list": []any{"TV", "Spotify", "AirPlay"},
			},
		},
		"cover.c": {
			EntityID: "cover.c", State: "open",
			Attributes: map[string]any{"current_position": float64(50), "current_tilt_position": float64(25)},
		},
		"climate.dual": {
			EntityID: "climate.dual", State: "heat_cool",
			Attributes: map[string]any{
				"target_temp_low": float64(20.0), "target_temp_high": float64(24.0),
				"hvac_modes": []any{"off", "heat_cool"},
			},
		},
	}
	th := resolveBoardTheme(dashdoc.ThemeConfig{ID: "glass"}, nil, true)
	now := time.Now()
	for _, sz := range [][2]int{{960, 480}, {480, 960}, {1280, 800}} {
		area := image.Rect(0, 0, sz[0], sz[1])
		_, blurred := getBoardBackdrop(sz[0], sz[1], th)
		m := newBoardMetrics(area, th)

		for _, tc := range []struct {
			eid  string
			want popupZoneKind
		}{
			{"media_player.m", popupZoneSliderVol},
			{"cover.c", popupZoneSliderTilt},
			{"climate.dual", popupZoneClimateStep},
		} {
			// Pass 1: measure maxScr; Pass 2: render scrolled to bottom and verify target zone has full height!
			boardPopup.mu.Lock()
			boardPopup.open, boardPopup.closing, boardPopup.entity, boardPopup.openedAt, boardPopup.scroll = true, false, tc.eid, now.Add(-time.Second), 0
			boardPopup.mu.Unlock()
			img := image.NewRGBA(area)
			p := &paint{dst: img, w: sz[0], h: sz[1], sNum: sz[0], sDen: drawnFor}
			p.drawBoardPopup(area, blurred, th, m, boardRenderOpts{Now: now, States: states})

			boardPopup.mu.Lock()
			boardPopup.scroll = boardPopup.maxScr
			boardPopup.mu.Unlock()
			p.drawBoardPopup(area, blurred, th, m, boardRenderOpts{Now: now, States: states})

			boardPopup.mu.Lock()
			zones := append([]popupZone(nil), boardPopup.zones...)
			boardPopup.open = false
			boardPopup.mu.Unlock()

			found := false
			for _, z := range zones {
				if z.kind == tc.want && z.r.Dy() >= 24 {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%dx%d %s: expected unclipped zone kind %d (>=24px tall), got zones=%+v", sz[0], sz[1], tc.eid, tc.want, zones)
			}
		}
	}

	// Nit 2: explicit supported_features: 0 MUST hide all feature-gated buttons and sliders.
	zeroStates := map[string]boards.EntityRecord{
		"cover.zero": {
			EntityID: "cover.zero", State: "open",
			Attributes: map[string]any{"supported_features": float64(0), "current_position": float64(50), "current_tilt_position": float64(25)},
		},
		"media_player.zero": {
			EntityID: "media_player.zero", State: "playing",
			Attributes: map[string]any{"supported_features": float64(0), "volume_level": float64(0.5)},
		},
	}
	for _, eid := range []string{"cover.zero", "media_player.zero"} {
		boardPopup.mu.Lock()
		boardPopup.open, boardPopup.closing, boardPopup.entity, boardPopup.openedAt, boardPopup.scroll = true, false, eid, nowG.Add(-time.Second), 0
		boardPopup.mu.Unlock()
		img := image.NewRGBA(areaG)
		p := &paint{dst: img, w: 1280, h: 800, sNum: 1280, sDen: drawnFor}
		p.drawBoardPopup(areaG, blurG, thG, mG, boardRenderOpts{Now: nowG, States: zeroStates})
		boardPopup.mu.Lock()
		for _, z := range boardPopup.zones {
			if z.kind == popupZoneSliderPos || z.kind == popupZoneSliderTilt || z.kind == popupZoneSliderVol || z.kind == popupZoneService {
				boardPopup.open = false
				boardPopup.mu.Unlock()
				t.Fatalf("Nit 2: %s with supported_features=0 exposed gated zone %+v", eid, z)
			}
		}
		boardPopup.open = false
		boardPopup.mu.Unlock()
	}

	// Nit 3: re-queuing an already-queued slider slot moves it to the tail so turn_off executes last.
	boardPopup.sendMu.Lock()
	boardPopup.sendActive = true // hold drain worker so we can inspect queue order deterministically
	boardPopup.sendMap = map[string]pendingSliderSend{}
	boardPopup.sendOrder = nil
	boardPopup.sendMu.Unlock()
	d := &Display{}
	d.enqueueSliderSend("light.a|bri", "light.a", "light", "turn_on", map[string]any{"brightness": 120})
	d.enqueueSliderSend("light.a|ct", "light.a", "light", "turn_on", map[string]any{"color_temp_kelvin": 3000})
	d.enqueueSliderSend("light.a|bri", "light.a", "light", "turn_off", map[string]any{"entity_id": "light.a"})
	boardPopup.sendMu.Lock()
	order := append([]string(nil), boardPopup.sendOrder...)
	boardPopup.sendActive = false
	boardPopup.sendMap = nil
	boardPopup.sendOrder = nil
	boardPopup.sendMu.Unlock()
	if len(order) != 2 || order[0] != "light.a|ct" || order[1] != "light.a|bri" {
		t.Fatalf("Nit 3: expected re-queued bri at tail [light.a|ct light.a|bri], got %v", order)
	}

	// Nit 1: boardOptimisticLevelKey changes when optimistic level expires so GPU ring repaints.
	t0 := time.Now()
	boardSetOptimisticLevel("light.opt_test", 0.90)
	kActive := boardOptimisticLevelKey(t0.Add(50 * time.Millisecond))
	kExpired := boardOptimisticLevelKey(t0.Add(5 * time.Second))
	if kActive == "" || kActive == kExpired || kExpired != "" {
		t.Fatalf("Nit 1: optimistic level key did not change on expiry: active=%q expired=%q", kActive, kExpired)
	}
}

func TestVacuumTileTapFallbackOnLocalBoardOnly(t *testing.T) {
	useConfig(t, filepath.Join(t.TempDir(), "state.json"))
	f := dashboard.Get()
	origVacuumState := vacuumState
	t.Cleanup(func() {
		vacuumState = origVacuumState
		f.ClearOverride()
		f.CloseDrawn()
		resetBoardPopup()
	})

	tile := &dashTile{entity: "vacuum.roborock", name: "Roborock"}
	d := &Display{poke: make(chan struct{}, 4)}

	// 1. Live vacuum on a Local Dashboard opens the native vacuum sheet, not boardPopup.
	if err := f.Show("local:home", "drawn"); err != nil {
		t.Fatal(err)
	}
	vacuumState = func(entity string) (vacuumNow, bool) {
		return vacuumNow{Entity: entity, Name: "Roborock", State: "docked", Features: -1}, true
	}
	resetBoardPopup()
	d.tileTap(tile, 100)
	if d.dashVacuum == nil || d.dashVacuum.entity != "vacuum.roborock" {
		t.Fatalf("live vacuum tap: dashVacuum=%+v, want vacuum.roborock", d.dashVacuum)
	}
	if boardPopupVisible(time.Now()) {
		t.Fatal("live vacuum tap unexpectedly opened boardPopup")
	}

	// 2. Unavailable vacuum on a Local Dashboard falls back to boardMoreInfoTap -> boardPopup.
	d.dashVacuum = nil
	vacuumState = func(entity string) (vacuumNow, bool) {
		return vacuumNow{Entity: entity, Name: "Roborock", State: "unavailable", Features: -1}, true
	}
	resetBoardPopup()
	d.tileTap(tile, 100)
	if d.dashVacuum != nil {
		t.Fatalf("unavailable vacuum opened native sheet: %+v", d.dashVacuum)
	}
	if !boardPopupVisible(time.Now()) {
		t.Fatal("unavailable vacuum on Local Dashboard did not fall back to boardPopup")
	}
	boardPopup.mu.Lock()
	gotEntity := boardPopup.entity
	boardPopup.mu.Unlock()
	if gotEntity != "vacuum.roborock" {
		t.Fatalf("fallback boardPopup entity = %q, want vacuum.roborock", gotEntity)
	}

	// 3. Unavailable vacuum on a non-local (Tessera) dashboard must NOT open an invisible boardPopup.
	resetBoardPopup()
	if err := f.Show("home/main", "drawn"); err != nil {
		t.Fatal(err)
	}
	d.tileTap(tile, 100)
	if boardPopupVisible(time.Now()) {
		t.Fatal("unavailable vacuum on Tessera dashboard opened invisible boardPopup")
	}
}
