//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"image/color"
	"path/filepath"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/palette"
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

func TestTecho5BoardThemesContrastAndFollow(t *testing.T) {
	useConfig(t, filepath.Join(t.TempDir(), "state.json"))
	if err := config.Set().Screen().ThemeMode(""); err != nil {
		t.Fatal(err)
	}

	// 1. Every single TECHO5 preset (all 13) + extreme Custom palettes MUST meet WCAG contrast
	// floors in both "techo5" (solid) and "techo5-glass" (frosted glass) skins.
	allThemes := make([]theme, 0, len(palette.Presets)+2)
	for _, p := range palette.Presets {
		allThemes = append(allThemes, preset(p.Name, p.Ground, p.Accent, p.Text, p.Dim, p.Rules))
	}
	customMidGrayDark := preset("CustomMidGrayDark", 0x303030, 0xffbb55, 0xffffff, 0xcccccc, 0x606060)
	allThemes = append(allThemes,
		preset("CustomDarkLowDim", 0x101820, 0x33ddff, 0xe8f0f8, 0x303840, 0x1c2836),
		preset("CustomLightLowDim", 0xf4eee6, 0x0066cc, 0x202020, 0xc8c0b8, 0xd8cfc2),
		preset("CustomDarkPaleRules", 0x101820, 0x38bdf8, 0xe8f0f8, 0x8ea0b2, 0xd8dfe6),
		customMidGrayDark,
		preset("CustomMaxDark", 0x7f7f7f, 0xffbb55, 0xffffff, 0xdddddd, 0x7f7f7f),
		preset("CustomMinLight", 0x818181, 0x1e40af, 0x111111, 0x444444, 0x202020),
	)
	for _, skin := range []string{"techo5", "techo5-glass"} {
		for _, dev := range allThemes {
			th := resolveTecho5BoardTheme(skin, dev)
			enforceBoardThemeContrast(&th)
			if th.SkinID != skin {
				t.Fatalf("%s/%s: SkinID=%q", skin, dev.name, th.SkinID)
			}
			eff := th.CardFill
			effDock := th.DockFill
			activeSwitch := lerp(th.CardFill, color.RGBA{34, 197, 94, 255}, boardActiveTint(th))
			if th.Glass {
				bgMix := th.BgMid
				if th.BgGlowA.A > 0 {
					bgMix = lerp(bgMix, color.RGBA{th.BgGlowA.R, th.BgGlowA.G, th.BgGlowA.B, 255}, float64(th.BgGlowA.A)/255.0*0.65)
				}
				eff = lerp(bgMix, th.CardFill, th.CardAlpha)
				effDock = lerp(bgMix, th.DockFill, th.CardAlpha)
				activeSwitch = lerp(bgMix, activeSwitch, th.CardAlpha)
			}
			activeNav := lerp(effDock, th.Accent, 0.28)
			if cr := boardContrastRatio(th.Text, th.CardFill); cr < 7.0 {
				t.Errorf("%s/%s: Text vs CardFill contrast=%.2f, want >=7.0", skin, dev.name, cr)
			}
			if cr := boardContrastRatio(th.Text, eff); cr < 7.0 {
				t.Errorf("%s/%s: Text vs effGlass contrast=%.2f, want >=7.0", skin, dev.name, cr)
			}
			if cr := boardContrastRatio(th.Text, activeNav); cr < 4.5 {
				t.Errorf("%s/%s: Text vs activeNav contrast=%.2f, want >=4.5", skin, dev.name, cr)
			}
			if cr := boardContrastRatio(th.Sub, th.CardFill); cr < 4.5 {
				t.Errorf("%s/%s: Sub vs CardFill contrast=%.2f, want >=4.5", skin, dev.name, cr)
			}
			if cr := boardContrastRatio(th.Sub, eff); cr < 4.5 {
				t.Errorf("%s/%s: Sub vs effGlass contrast=%.2f, want >=4.5", skin, dev.name, cr)
			}
			if cr := boardContrastRatio(th.Sub, activeSwitch); cr < 4.5 {
				t.Errorf("%s/%s: Sub vs activeSwitch contrast=%.2f, want >=4.5", skin, dev.name, cr)
			}
			if cr := boardContrastRatio(th.Accent, th.CardFill); cr < 3.2 {
				t.Errorf("%s/%s: Accent vs CardFill contrast=%.2f, want >=3.2", skin, dev.name, cr)
			}
			onAcc := boardOnColor(th.Accent)
			if cr := boardContrastRatio(onAcc, th.Accent); cr < 4.5 {
				t.Errorf("%s/%s: boardOnColor(Accent) contrast=%.2f, want >=4.5 (accent=%v fg=%v)", skin, dev.name, cr, th.Accent, onAcc)
			}
			bgMix := th.BgMid
			if th.BgGlowA.A > 0 {
				bgMix = lerp(bgMix, color.RGBA{th.BgGlowA.R, th.BgGlowA.G, th.BgGlowA.B, 255}, float64(th.BgGlowA.A)/255.0*0.65)
			}
			if cr := boardSliderBarContrast(th, bgMix); cr < 3.0 {
				t.Errorf("%s/%s: slider bar contrast=%.2f, want >=3.0", skin, dev.name, cr)
			}
		}
	}

	// All 13 built-in Glass presets must keep their exact original frosted translucency (0.64 dark /
	// 0.76 light) and default slider track style.
	for _, dev := range themes {
		th := resolveTecho5BoardTheme("techo5-glass", dev)
		enforceBoardThemeContrast(&th)
		wantA := 0.64
		if !th.Dark {
			wantA = 0.76
		}
		if th.CardAlpha != wantA {
			t.Errorf("built-in %s Glass CardAlpha=%.2f, want %.2f", dev.name, th.CardAlpha, wantA)
		}
		if th.SliderTrack.A != 0 {
			t.Errorf("built-in %s Glass unexpectedly engaged SliderTrack override %v", dev.name, th.SliderTrack)
		}
	}

	// Custom mid-gray dark palette (#303030/#606060) across standard and custom wallpapers.
	for _, skin := range []string{"techo5", "techo5-glass"} {
		for _, hex := range []string{"", "#9e9e9e", "#777777", "#ffffff", "#000000"} {
			th := resolveTecho5BoardTheme(skin, customMidGrayDark)
			if hex != "" {
				c, _ := parseBoardHexColor(hex)
				th.BgKind = "color"
				th.BgColor = c
				th.BgTop, th.BgMid, th.BgBottom = c, c, c
				th.BgGlowA, th.BgGlowB = color.RGBA{}, color.RGBA{}
			}
			enforceBoardThemeContrast(&th)
			bgMix := th.BgMid
			if th.BgGlowA.A > 0 {
				bgMix = lerp(bgMix, color.RGBA{th.BgGlowA.R, th.BgGlowA.G, th.BgGlowA.B, 255}, float64(th.BgGlowA.A)/255.0*0.65)
			}
			if cr := boardSliderBarContrast(th, bgMix); cr < 3.0 {
				t.Errorf("%s CustomMidGrayDark bg=%q slider contrast=%.2f, want >=3.0", skin, hex, cr)
			}
		}
	}

	// Paper Glass heading subtitle over BgTop+BgGlowA AND brightness fill vs track contrast must pass.
	paperGlass := resolveTecho5BoardTheme("techo5-glass", themes[themeIndex("Paper")])
	enforceBoardThemeContrast(&paperGlass)
	paperTopGlow := lerp(paperGlass.BgTop, color.RGBA{paperGlass.BgGlowA.R, paperGlass.BgGlowA.G, paperGlass.BgGlowA.B, 255}, float64(paperGlass.BgGlowA.A)/255.0*0.85)
	if cr := boardContrastRatio(paperGlass.BgSub, paperTopGlow); cr < 4.5 {
		t.Errorf("Paper Glass heading subtitle vs BgTop+GlowA contrast=%.2f, want >=4.5", cr)
	}
	checkSliderBar := func(label string, th boardTheme) {
		bgMix := th.BgMid
		if th.BgGlowA.A > 0 {
			bgMix = lerp(bgMix, color.RGBA{th.BgGlowA.R, th.BgGlowA.G, th.BgGlowA.B, 255}, float64(th.BgGlowA.A)/255.0*0.65)
		}
		if cr := boardSliderBarContrast(th, bgMix); cr < 3.0 {
			t.Errorf("%s slider fill vs track contrast=%.2f, want >=3.0", label, cr)
		}
	}
	checkSliderBar("Paper Glass", paperGlass)
	if paperGlass.CardAlpha != 0.76 {
		t.Errorf("standard Paper Glass CardAlpha=%.2f, want 0.76 (frosted translucency preserved)", paperGlass.CardAlpha)
	}

	// Custom solid wallpapers across the entire luminance spectrum — including opposing polarity
	// (#000000/#ffffff), mid-grays (#767676, #777777, #808080, #9e9e9e), every gray step, and
	// saturated colors — must keep borderless headings (>=4.5:1), subtitles (>=4.5:1), cards,
	// brightness sliders (>=3.0:1), and More-Info popups legible.
	if err := config.Set().Screen().Themes("Walnut", "Paper", ""); err != nil {
		t.Fatal(err)
	}
	stdWalnutGlass := resolveBoardTheme(dashdoc.ThemeConfig{ID: "techo5-glass"}, nil, true)
	if stdWalnutGlass.CardAlpha != 0.64 {
		t.Errorf("standard Walnut Glass CardAlpha=%.2f, want 0.64 (frosted translucency preserved)", stdWalnutGlass.CardAlpha)
	}
	for _, skin := range []string{"techo5", "techo5-glass"} {
		walnutOnWhite := resolveBoardTheme(dashdoc.ThemeConfig{ID: skin, Background: "color", Color: "#ffffff"}, nil, true)
		if cr := boardContrastRatio(walnutOnWhite.BgText, walnutOnWhite.BgMid); cr < 7.0 {
			t.Errorf("%s Walnut on #ffffff heading contrast=%.2f, want >=7.0", skin, cr)
		}
		effW := walnutOnWhite.CardFill
		if walnutOnWhite.Glass {
			effW = lerp(walnutOnWhite.BgMid, walnutOnWhite.CardFill, walnutOnWhite.CardAlpha)
		}
		if cr := boardContrastRatio(walnutOnWhite.Sub, effW); cr < 4.5 {
			t.Errorf("%s Walnut on #ffffff card Sub contrast=%.2f, want >=4.5", skin, cr)
		}
		checkSliderBar(skin+" Walnut on #ffffff", walnutOnWhite)
		popCard := lerp(walnutOnWhite.CardFill, color.RGBA{0, 0, 0, 255}, 0.14)
		popEff := popCard
		if walnutOnWhite.Glass {
			popEff = lerp(walnutOnWhite.BgMid, popCard, max(0.94, walnutOnWhite.CardAlpha))
		}
		if cr := boardContrastRatio(walnutOnWhite.Sub, popEff); cr < 4.5 {
			t.Errorf("%s Walnut on #ffffff popup Sub contrast=%.2f, want >=4.5", skin, cr)
		}

		paperOnBlack := resolveBoardTheme(dashdoc.ThemeConfig{ID: skin, Mode: "light", Background: "color", Color: "#000000"}, nil, false)
		if cr := boardContrastRatio(paperOnBlack.BgText, paperOnBlack.BgMid); cr < 7.0 {
			t.Errorf("%s Paper on #000000 heading contrast=%.2f, want >=7.0", skin, cr)
		}
		checkSliderBar(skin+" Paper on #000000", paperOnBlack)
	}

	// Exhaustive grayscale (0..255) + saturated color custom wallpaper sweep for Walnut & Paper Glass.
	sweepColors := make([]string, 0, 262)
	for g := 0; g <= 255; g++ {
		sweepColors = append(sweepColors, fmt.Sprintf("#%02x%02x%02x", g, g, g))
	}
	sweepColors = append(sweepColors, "#ff0000", "#00ff00", "#0000ff", "#ffff00", "#ff00ff", "#00ffff")
	for _, hex := range sweepColors {
		for _, tc := range []struct {
			name string
			cfg  dashdoc.ThemeConfig
			dark bool
		}{
			{"Walnut Glass " + hex, dashdoc.ThemeConfig{ID: "techo5-glass", Background: "color", Color: hex}, true},
			{"Paper Glass " + hex, dashdoc.ThemeConfig{ID: "techo5-glass", Mode: "light", Background: "color", Color: hex}, false},
		} {
			th := resolveBoardTheme(tc.cfg, nil, tc.dark)
			if cr := boardContrastRatio(th.BgText, th.BgMid); cr < 4.5 {
				t.Fatalf("%s BgText contrast=%.3f, want >=4.5", tc.name, cr)
			}
			if cr := boardContrastRatio(th.BgSub, th.BgMid); cr < 4.5 {
				t.Fatalf("%s BgSub contrast=%.3f, want >=4.5", tc.name, cr)
			}
			eff := lerp(th.BgMid, th.CardFill, th.CardAlpha)
			if cr := boardContrastRatio(th.Text, eff); cr < 7.0 {
				t.Fatalf("%s Text vs effCard contrast=%.3f (CardAlpha=%.2f), want >=7.0", tc.name, cr, th.CardAlpha)
			}
			if cr := boardContrastRatio(th.Sub, eff); cr < 4.5 {
				t.Fatalf("%s Sub vs effCard contrast=%.3f (CardAlpha=%.2f), want >=4.5", tc.name, cr, th.CardAlpha)
			}
			if cr := boardSliderBarContrast(th, th.BgMid); cr < 3.0 {
				t.Fatalf("%s slider contrast=%.3f (CardAlpha=%.2f), want >=3.0", tc.name, cr, th.CardAlpha)
			}
		}
	}

	// Rendered-pixel regression test for borderless heading & subtitle contrast across real
	// wallpaper gradients (Show 5 960x480 and Show 8 1280x800) on extreme custom palettes
	// (#7f7f7f CustomMaxDark, #818181 CustomMinLight) and Paper Glass.
	headingCard := boardCardItem{
		Type: "heading",
		Raw: map[string]any{
			"type":     "heading",
			"heading":  "Living Room",
			"subtitle": "2 lights on",
			"icon":     "mdi:sofa",
		},
	}
	for _, tc := range []struct {
		name string
		dev  theme
	}{
		{"CustomMaxDark", preset("CustomMaxDark", 0x7f7f7f, 0xffbb55, 0xffffff, 0xdddddd, 0x7f7f7f)},
		{"CustomMinLight", preset("CustomMinLight", 0x818181, 0x1e40af, 0x111111, 0x444444, 0x202020)},
		{"Paper", themes[themeIndex("Paper")]},
	} {
		th := resolveTecho5BoardTheme("techo5-glass", tc.dev)
		th.UIScale, th.TextScale = 1, 1
		enforceBoardThemeContrast(&th)
		for _, sz := range [][2]int{{960, 480}, {1280, 800}} {
			w, h := sz[0], sz[1]
			bg, _ := getBoardBackdrop(w, h, th)
			// Verify every sampled pixel across the full wallpaper gradient (including radial glow
			// peaks at 20%,18% and 82%,78%) achieves >=4.5:1 against both BgText and BgSub.
			minTitleCR, minSubCR := 99.0, 99.0
			for y := 0; y < h; y += 8 {
				for x := 0; x < w; x += 16 {
					px := bg.RGBAAt(x, y)
					if cr := boardContrastRatio(th.BgText, px); cr < minTitleCR {
						minTitleCR = cr
					}
					if cr := boardContrastRatio(th.BgSub, px); cr < minSubCR {
						minSubCR = cr
					}
				}
			}
			if minTitleCR < 4.5 || minSubCR < 4.5 {
				t.Errorf("techo5-glass/%s %dx%d rendered wallpaper min heading CR=(title %.2f, sub %.2f), want >=4.5", tc.name, w, h, minTitleCR, minSubCR)
			}
			// Render the actual heading card onto the wallpaper and verify ink pixels were drawn
			// with >=4.5:1 contrast against the underlying wallpaper pixels.
			area := image.Rect(0, 0, w, h)
			dst := image.NewRGBA(area)
			copy(dst.Pix, bg.Pix)
			r := newRenderer(dst)
			m := newBoardMetrics(area, th)
			opts := boardRenderOpts{Now: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
			hb := image.Rect(m.sc(24), m.sc(24), w-m.sc(24), m.sc(92))
			r.drawBoardHeading(hb, headingCard, m, th, opts)
			peakTitleCR, peakSubCR := 0.0, 0.0
			splitY := hb.Min.Y + m.sc(36)
			for y := hb.Min.Y; y < hb.Max.Y; y++ {
				for x := hb.Min.X; x < hb.Max.X; x++ {
					fgPx := dst.RGBAAt(x, y)
					bgPx := bg.RGBAAt(x, y)
					if fgPx == bgPx {
						continue
					}
					cr := boardContrastRatio(fgPx, bgPx)
					if y < splitY {
						if cr > peakTitleCR {
							peakTitleCR = cr
						}
					} else if cr > peakSubCR {
						peakSubCR = cr
					}
				}
			}
			if peakTitleCR < 4.5 || peakSubCR < 4.5 {
				t.Errorf("techo5-glass/%s %dx%d rendered heading glyph peak CR=(title %.2f, sub %.2f), want >=4.5", tc.name, w, h, peakTitleCR, peakSubCR)
			}
		}
	}

	// Graphite has a white accent (#ffffff); boardOnColor MUST choose dark ink.
	gTh := resolveTecho5BoardTheme("techo5", themes[themeIndex("Graphite")])
	if fg := boardOnColor(gTh.Accent); fg.R > 40 {
		t.Fatalf("Graphite accent foreground = %v, want dark ink", fg)
	}

	// 2. Switching device theme between two dark presets (Walnut -> Ocean) MUST change paletteSig,
	// backdropKey, and rendered pixels (no stale cache reuse!).
	if err := config.Set().Screen().Theme("Walnut"); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Screen().ThemeFor(true, "Paper"); err != nil {
		t.Fatal(err)
	}
	thWalnut := resolveBoardTheme(dashdoc.ThemeConfig{ID: "techo5-glass"}, nil, boardSystemDark())
	if err := config.Set().Screen().Theme("Ocean"); err != nil {
		t.Fatal(err)
	}
	thOcean := resolveBoardTheme(dashdoc.ThemeConfig{ID: "techo5-glass"}, nil, boardSystemDark())
	if thWalnut.paletteSig() == thOcean.paletteSig() {
		t.Fatal("Walnut and Ocean produced identical paletteSig")
	}
	if thWalnut.backdropKey(1280, 800) == thOcean.backdropKey(1280, 800) {
		t.Fatal("Walnut and Ocean produced identical backdropKey")
	}

	// 3. Explicit Light override (Studio toggle or theme.mode="light") resolves the configured Light
	// TECHO5 theme (Paper) even while device is currently in dark Ocean mode.
	wantLight := false
	thPaper := resolveBoardTheme(dashdoc.ThemeConfig{ID: "techo5-glass"}, &wantLight, boardSystemDark())
	if thPaper.Dark {
		t.Fatal("expected light override to produce light boardTheme")
	}
	paperP := palette.Named("Paper")
	wantPaperMid := rgb(paperP.Ground)
	if thPaper.BgMid != wantPaperMid {
		t.Fatalf("light override BgMid = %v, want Paper ground %v", thPaper.BgMid, wantPaperMid)
	}
	thModeLight := resolveBoardTheme(dashdoc.ThemeConfig{ID: "techo5", Mode: "light"}, nil, true)
	if thModeLight.Dark || thModeLight.BgTop != wantPaperMid {
		t.Fatalf("theme.mode=light resolved dark=%v bg=%v, want light Paper %v", thModeLight.Dark, thModeLight.BgTop, wantPaperMid)
	}
}
