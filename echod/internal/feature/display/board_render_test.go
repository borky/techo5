//go:build !dot && !spot

package display

import (
	"image"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
)

func TestBoardRenderAllResolutionsAndSkins(t *testing.T) {
	now := time.Date(2026, 12, 27, 14, 30, 0, 0, time.UTC)
	catalog := []dashdoc.CatalogEntity{
		{EntityID: "weather.home", Domain: "weather", State: "sunny", FriendlyName: "Home", Attributes: map[string]any{"temperature": 22.0}},
		{EntityID: "light.kitchen", Domain: "light", State: "on", FriendlyName: "Kitchen", AreaName: "Kitchen", Attributes: map[string]any{"brightness": 190.0}},
		{EntityID: "light.desk", Domain: "light", State: "off", FriendlyName: "Desk", AreaName: "Office"},
		{EntityID: "climate.living", Domain: "climate", State: "heat", FriendlyName: "Living", AreaName: "Living", Attributes: map[string]any{"current_temperature": 20.5, "temperature": 22.0, "min_temp": 10.0, "max_temp": 30.0}},
		{EntityID: "sensor.living_temp", Domain: "sensor", DeviceClass: "temperature", Numeric: true, State: "21.4", FriendlyName: "Living Temp", Attributes: map[string]any{"unit_of_measurement": "°C"}},
		{EntityID: "cover.blinds", Domain: "cover", State: "open", FriendlyName: "Blinds", Attributes: map[string]any{"current_position": 75.0}},
		{EntityID: "person.alex", Domain: "person", State: "home", FriendlyName: "Alex"},
	}
	states := map[string]boards.EntityRecord{}
	for _, c := range catalog {
		states[c.EntityID] = boards.EntityRecord{
			EntityID:   c.EntityID,
			State:      c.State,
			Attributes: c.Attributes,
			Confirmed:  true,
		}
	}

	doc, err := dashdoc.FillTemplate(dashdoc.BuiltinTemplates()[1], catalog, dashdoc.FillOptions{Title: "Home", Now: now})
	if err != nil {
		t.Fatalf("FillTemplate: %v", err)
	}

	darkTrue, darkFalse := true, false
	sizes := []image.Point{{960, 480}, {1280, 800}, {1920, 1080}}
	for _, sz := range sizes {
		for _, skin := range []string{"default", "glass"} {
			for _, dk := range []*bool{&darkTrue, &darkFalse} {
				styled, err := dashdoc.ApplySetting(doc, dashdoc.Selection{Kind: "dashboard"}, "theme.id", skin)
				if err != nil {
					t.Fatal(err)
				}
				img := image.NewRGBA(image.Rect(0, 0, sz.X, sz.Y))
				r := newRenderer(img)
				plan, _ := r.renderBoard(styled, "overview", img.Rect, boardRenderOpts{
					Now:          now,
					States:       states,
					DarkOverride: dk,
					EditMode:     true,
					Unreachable:  true,
				})
				if plan == nil {
					t.Fatalf("nil plan for %v %s", sz, skin)
				}
				if len(plan.Report.Cards) == 0 || len(plan.Report.Docks) == 0 {
					t.Errorf("%v %s: expected cards and docks in report, got cards=%d docks=%d", sz, skin, len(plan.Report.Cards), len(plan.Report.Docks))
				}
				// Verify content rect does not overlap bottom dock.
				for _, dock := range plan.Docks {
					if plan.ContentRect.Overlaps(dock.Rect) {
						t.Errorf("%v %s: ContentRect %v overlaps dock %v", sz, skin, plan.ContentRect, dock.Rect)
					}
				}
			}
		}
	}
}

func TestBoardThermostatAndCoverNonOverlappingGeometry(t *testing.T) {
	now := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	doc, err := dashdoc.FromMap(map[string]any{
		"schema": 1,
		"id":     "geom-check",
		"path":   "geom-check",
		"title":  "Climate & Covers",
		"theme":  map[string]any{"id": "glass", "mode": "dark"},
		"views": []any{
			map[string]any{
				"path":  "climate",
				"title": "Climate",
				"sections": []any{
					map[string]any{
						"cards": []any{
							map[string]any{"type": "thermostat", "entity": "climate.office", "name": "Office Radiator"},
							map[string]any{"type": "cover", "entity": "cover.blinds", "name": "Office Blinds"},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]boards.EntityRecord{
		"climate.office": {EntityID: "climate.office", State: "heat", Attributes: map[string]any{"current_temperature": 20.5, "temperature": 22.0, "min_temp": 10.0, "max_temp": 30.0}},
		"cover.blinds":   {EntityID: "cover.blinds", State: "open", Attributes: map[string]any{"current_position": 75.0}},
	}
	for _, sz := range []image.Point{{960, 480}, {1280, 800}, {1920, 1080}} {
		area := image.Rect(0, 0, sz.X, sz.Y)
		th := resolveBoardTheme(doc.Theme(), nil, true)
		plan := layoutBoard(doc, "climate", area, th, nil, states, false, false, now)
		if plan == nil || len(plan.ScrollCards) != 2 {
			t.Fatalf("%v: unexpected plan %+v", sz, plan)
		}
		m := newBoardMetrics(area, th)
		// Thermostat disjointness: name above dial, dial above status, status above steppers, steppers inside card.
		thCard := plan.ScrollCards[0].Rect
		tl := computeThermostatLayout(thCard, m)
		if tl.nameRect.Max.Y > tl.statusRect.Min.Y || tl.statusRect.Max.Y > tl.minusR.Min.Y || !tl.minusR.In(thCard) || !tl.plusR.In(thCard) {
			t.Errorf("%v thermostat overlap/escape: card=%v name=%v status=%v minus=%v plus=%v", sz, thCard, tl.nameRect, tl.statusRect, tl.minusR, tl.plusR)
		}
		if !tl.compact {
			arcBottom := tl.dialCenter.Y + int(tl.dialRadius*0.7071+tl.dialStroke/2)
			if arcBottom > tl.statusRect.Min.Y {
				t.Errorf("%v thermostat dial bottom (%d) collides with statusRect (%v)", sz, arcBottom, tl.statusRect)
			}
		}
		// Cover disjointness: name above state, state above buttons, all buttons inside card.
		cvCard := plan.ScrollCards[1].Rect
		cl := computeCoverLayout(cvCard, m)
		if cl.nameRect.Max.Y > cl.stateRect.Min.Y || cl.stateRect.Max.Y > cl.btnArea.Min.Y || !cl.btnArea.In(cvCard) {
			t.Errorf("%v cover overlap/escape: card=%v name=%v state=%v btns=%v", sz, cvCard, cl.nameRect, cl.stateRect, cl.btnArea)
		}
		btns := coverButtonSpecs(cl.btnArea, "cover.blinds", m)
		if len(btns) != 3 {
			t.Fatalf("%v expected 3 cover buttons, got %d", sz, len(btns))
		}
		for i, bt := range btns {
			if !bt.rect.In(cvCard) {
				t.Errorf("%v cover button %d (%v) escapes card %v", sz, i, bt.rect, cvCard)
			}
		}
	}
}

func TestBoardPortraitHighScaleEditBarAndCompactDocks(t *testing.T) {
	now := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	doc, err := dashdoc.FromMap(map[string]any{
		"schema": 1,
		"id":     "portrait-check",
		"path":   "portrait-check",
		"title":  "Portrait & Docks",
		"theme":  map[string]any{"id": "glass", "mode": "dark", "ui_scale": 1.8},
		"docks": []any{
			map[string]any{
				"id":    "dk1",
				"edge":  "bottom",
				"style": "flat",
				"size":  64,
				"cards": []any{
					map[string]any{"type": "thermostat", "entity": "climate.office", "name": "Office"},
					map[string]any{"type": "cover", "entity": "cover.blinds", "name": "Blinds"},
				},
			},
		},
		"views": []any{
			map[string]any{
				"path":        "main",
				"title":       "Main",
				"max_columns": 2,
				"sections": []any{
					map[string]any{
						"cards": []any{
							map[string]any{"type": "thermostat", "entity": "climate.office", "name": "Office"},
							map[string]any{"type": "cover", "entity": "cover.blinds", "name": "Blinds"},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]boards.EntityRecord{
		"climate.office": {EntityID: "climate.office", State: "heat", Attributes: map[string]any{"current_temperature": 20.5, "temperature": 22.0, "min_temp": 10.0, "max_temp": 30.0}},
		"cover.blinds":   {EntityID: "cover.blinds", State: "open", Attributes: map[string]any{"current_position": 75.0}},
	}
	// 1. Portrait 480x960 at ui_scale=1.8 must never collapse cards into slivers!
	portrait := image.Rect(0, 0, 480, 960)
	thHigh := resolveBoardTheme(doc.Theme(), nil, true)
	pHigh := layoutBoard(doc, "main", portrait, thHigh, nil, states, false, false, now)
	if pHigh == nil || len(pHigh.ScrollCards) != 2 {
		t.Fatalf("portrait high-scale plan failed: %+v", pHigh)
	}
	for i, c := range pHigh.ScrollCards {
		if c.Rect.Dx() < 200 {
			t.Errorf("portrait high-scale card %d collapsed to width %d (want >=200)", i, c.Rect.Dx())
		}
	}

	// 2. Edit bar never overlaps flat bottom dock and all bar buttons are >=44px tall across all 3 screens!
	thDef := resolveBoardTheme(dashdoc.ThemeConfig{ID: "glass", Mode: "dark", UIScale: 1}, nil, true)
	for _, sz := range []image.Point{{960, 480}, {1280, 800}, {480, 960}} {
		area := image.Rect(0, 0, sz.X, sz.Y)
		plan := layoutBoard(doc, "main", area, thDef, nil, states, true, true, now)
		if plan == nil {
			t.Fatalf("%v: nil plan", sz)
		}
		m := newBoardMetrics(area, thDef)
		barR, btns := editBarLayout(plan, m)
		for _, bt := range btns {
			if bt.rect.Dy() < 44 {
				t.Errorf("%v edit bar button %s height=%d, want >=44", sz, bt.id, bt.rect.Dy())
			}
		}
		for _, dk := range plan.Docks {
			if dk.Rect.Overlaps(barR) {
				t.Errorf("%v flat dock %v overlaps edit bar %v", sz, dk.Rect, barR)
			}
		}
	}

	// 3. Compact dock thermostat & cover cards have non-overlapping horizontal layouts on Show 8!
	show8 := image.Rect(0, 0, 1280, 800)
	pShow8 := layoutBoard(doc, "main", show8, thDef, nil, states, false, false, now)
	if len(pShow8.Docks) != 1 || len(pShow8.Docks[0].Cards) != 2 {
		t.Fatalf("expected 1 dock with 2 cards, got %+v", pShow8.Docks)
	}
	m8 := newBoardMetrics(show8, thDef)
	dkTh := pShow8.Docks[0].Cards[0].Rect
	tl := computeThermostatLayout(dkTh, m8)
	if !tl.dockRow || tl.nameRect.Overlaps(tl.minusR) || tl.minusR.Overlaps(tl.plusR) || !tl.plusR.In(dkTh) {
		t.Errorf("compact dock thermostat layout invalid: card=%v tl=%+v", dkTh, tl)
	}
	dkCv := pShow8.Docks[0].Cards[1].Rect
	cl := computeCoverLayout(dkCv, m8)
	if !cl.dockRow || cl.nameRect.Overlaps(cl.btnArea) || !cl.btnArea.In(dkCv) {
		t.Errorf("compact dock cover layout invalid: card=%v cl=%+v", dkCv, cl)
	}
}
