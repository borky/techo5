//go:build !dot

package display

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/HuskerMinion/techo5/echod/internal/layout"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/picscale"
)

// boardTheme is an immutable resolved visual theme for local dashboards (never touches global skinPack).
type boardTheme struct {
	SkinID           string
	Dark             bool
	Glass            bool
	BgTop            color.RGBA
	BgMid            color.RGBA
	BgBottom         color.RGBA
	BgGlowA          color.RGBA
	BgGlowB          color.RGBA
	BgKind           string // "" | "color" | "image" | "url"
	BgColor          color.RGBA
	BgImage          string
	CardFill         color.RGBA
	CardFillBot      color.RGBA
	CardAlpha        float64
	DockFill         color.RGBA
	Text             color.RGBA
	Sub              color.RGBA
	BgText           color.RGBA // foreground for surface-less headings directly on wallpaper
	BgSub            color.RGBA // secondary text for surface-less headings directly on wallpaper
	SliderTrack      color.RGBA // optional override for capsule slider empty tracks (A==0 uses Sub)
	SliderTrackAlpha float64    // optional override for capsule slider track alpha (0 uses 0.16/0.14)
	Accent           color.RGBA
	Active           color.RGBA
	RimLight         color.RGBA
	RimDark          color.RGBA
	ShadowAlpha      float64
	CornerRad        float64
	UIScale          float64
	TextScale        float64
}

func resolveBoardTheme(tc dashdoc.ThemeConfig, darkOverride *bool, systemDark bool) boardTheme {
	isDark := systemDark
	var explicitDark *bool
	switch tc.Mode {
	case "dark":
		isDark = true
		v := true
		explicitDark = &v
	case "light":
		isDark = false
		v := false
		explicitDark = &v
	}
	if darkOverride != nil {
		isDark = *darkOverride
		v := *darkOverride
		explicitDark = &v
	}
	skin := tc.ID
	if skin == "" {
		skin = "default"
	}
	uiScale := tc.UIScale
	if uiScale <= 0 {
		uiScale = 1.0
	}
	uiScale = min(max(uiScale, 0.6), 1.8)
	textScale := tc.TextScale
	if textScale <= 0 {
		textScale = 1.0
	}
	textScale = min(max(textScale, 0.7), 1.6)

	var th boardTheme
	switch {
	case skin == "techo5" || skin == "techo5-glass":
		th = resolveTecho5BoardTheme(skin, boardDeviceTheme(explicitDark))
	case skin == "glass" && isDark:
		th = boardTheme{
			SkinID:      "glass",
			Dark:        true,
			Glass:       true,
			BgTop:       color.RGBA{13, 21, 38, 255},
			BgMid:       color.RGBA{22, 34, 58, 255},
			BgBottom:    color.RGBA{14, 19, 33, 255},
			BgGlowA:     color.RGBA{46, 118, 224, 95},
			BgGlowB:     color.RGBA{142, 74, 210, 75},
			CardFill:    color.RGBA{34, 46, 68, 255},
			CardFillBot: color.RGBA{24, 32, 48, 255},
			CardAlpha:   0.58,
			DockFill:    color.RGBA{22, 32, 50, 255},
			Text:        color.RGBA{244, 247, 252, 255},
			Sub:         color.RGBA{182, 197, 218, 255},
			Accent:      color.RGBA{88, 174, 255, 255},
			Active:      color.RGBA{255, 194, 71, 255},
			RimLight:    color.RGBA{255, 255, 255, 90},
			RimDark:     color.RGBA{255, 255, 255, 20},
			ShadowAlpha: 0.26,
			CornerRad:   20,
		}
	case skin == "glass" && !isDark:
		th = boardTheme{
			SkinID:      "glass",
			Dark:        false,
			Glass:       true,
			BgTop:       color.RGBA{214, 232, 252, 255},
			BgMid:       color.RGBA{234, 224, 248, 255},
			BgBottom:    color.RGBA{220, 238, 245, 255},
			BgGlowA:     color.RGBA{96, 165, 250, 85},
			BgGlowB:     color.RGBA{196, 148, 245, 70},
			CardFill:    color.RGBA{255, 255, 255, 255},
			CardFillBot: color.RGBA{244, 247, 252, 255},
			CardAlpha:   0.70,
			DockFill:    color.RGBA{252, 254, 255, 255},
			Text:        color.RGBA{20, 27, 42, 255},
			Sub:         color.RGBA{73, 90, 114, 255},
			Accent:      color.RGBA{37, 99, 235, 255},
			Active:      color.RGBA{217, 119, 6, 255},
			RimLight:    color.RGBA{255, 255, 255, 180},
			RimDark:     color.RGBA{148, 163, 184, 52},
			ShadowAlpha: 0.10,
			CornerRad:   20,
		}
	case !isDark:
		th = boardTheme{
			SkinID:      "default",
			Dark:        false,
			Glass:       false,
			BgTop:       color.RGBA{242, 244, 248, 255},
			BgMid:       color.RGBA{242, 244, 248, 255},
			BgBottom:    color.RGBA{242, 244, 248, 255},
			CardFill:    color.RGBA{255, 255, 255, 255},
			CardFillBot: color.RGBA{255, 255, 255, 255},
			CardAlpha:   1.0,
			DockFill:    color.RGBA{255, 255, 255, 255},
			Text:        color.RGBA{22, 28, 38, 255},
			Sub:         color.RGBA{88, 99, 118, 255},
			Accent:      color.RGBA{37, 99, 235, 255},
			Active:      color.RGBA{217, 119, 6, 255},
			RimLight:    color.RGBA{220, 226, 236, 255},
			RimDark:     color.RGBA{206, 214, 226, 255},
			ShadowAlpha: 0.06,
			CornerRad:   16,
		}
	default:
		th = boardTheme{
			SkinID:      "default",
			Dark:        true,
			Glass:       false,
			BgTop:       color.RGBA{17, 21, 29, 255},
			BgMid:       color.RGBA{17, 21, 29, 255},
			BgBottom:    color.RGBA{17, 21, 29, 255},
			CardFill:    color.RGBA{28, 34, 46, 255},
			CardFillBot: color.RGBA{26, 31, 42, 255},
			CardAlpha:   1.0,
			DockFill:    color.RGBA{24, 30, 41, 255},
			Text:        color.RGBA{240, 244, 250, 255},
			Sub:         color.RGBA{162, 174, 194, 255},
			Accent:      color.RGBA{78, 168, 255, 255},
			Active:      color.RGBA{255, 186, 66, 255},
			RimLight:    color.RGBA{255, 255, 255, 30},
			RimDark:     color.RGBA{255, 255, 255, 14},
			ShadowAlpha: 0.16,
			CornerRad:   16,
		}
	}

	th.BgKind = tc.Background
	th.BgImage = tc.Image
	customSolidBg := false
	if tc.Background == "color" {
		if c, ok := parseBoardHexColor(tc.Color); ok {
			th.BgColor = c
			th.BgTop, th.BgMid, th.BgBottom = c, c, c
			th.BgGlowA, th.BgGlowB = color.RGBA{}, color.RGBA{}
			customSolidBg = true
		}
	}
	th.BgText = th.Text
	th.BgSub = th.Sub
	if customSolidBg {
		// Protect surface-less headings/labels drawn directly over a custom solid wallpaper.
		bgFallback := boardOnColor(th.BgMid)
		th.BgText = boardEnsureContrast(th.Text, th.BgMid, 7.0, bgFallback)
		th.BgSub = boardEnsureContrast(th.Sub, th.BgMid, 4.6, th.BgText)
	}
	if th.SkinID == "techo5" || th.SkinID == "techo5-glass" || (customSolidBg && th.Glass) {
		enforceBoardThemeContrast(&th)
	}
	th.UIScale = uiScale
	th.TextScale = textScale
	return th
}

func themeIsDark(t theme) bool {
	g := t.colors[roleGround]
	return int(g.R)*299+int(g.G)*587+int(g.B)*114 <= 128*1000
}

func resolveTecho5BoardTheme(skin string, dev theme) boardTheme {
	ground := dev.colors[roleGround]
	accent := dev.colors[roleAccent]
	text := dev.colors[roleText]
	dim := dev.colors[roleDim]
	rules := dev.colors[roleRules]
	isDark := themeIsDark(dev)
	glass := skin == "techo5-glass"
	white := color.RGBA{255, 255, 255, 255}
	black := color.RGBA{0, 0, 0, 255}

	// Clamp custom Rules luminance when building card/dock surfaces so an unusual custom palette
	// (e.g. a dark Ground paired with a pale Rules color) never flips dark cards light.
	surfRules := rules
	if isDark && boardRelLum(surfRules) > 0.16 {
		surfRules = lerp(ground, white, 0.14)
	} else if !isDark && boardRelLum(surfRules) < 0.45 {
		surfRules = lerp(ground, black, 0.12)
	}
	// Guard card/dock surface luminance on extreme custom palettes (e.g. Ground #303030 + Rules
	// #606060, or Ground #7f7f7f) so dark cards stay dark enough for 7:1 text and 3:1 sliders
	// while leaving all 13 built-in presets (dark <= 0.025, light >= 0.85) untouched.
	clampSurfLum := func(c color.RGBA) color.RGBA {
		if isDark && boardRelLum(c) > 0.06 {
			for step := 1; step <= 20; step++ {
				cand := lerp(c, black, float64(step)*0.05)
				if boardRelLum(cand) <= 0.06 {
					return cand
				}
			}
			return black
		}
		if !isDark && boardRelLum(c) < 0.60 {
			for step := 1; step <= 20; step++ {
				cand := lerp(c, white, float64(step)*0.05)
				if boardRelLum(cand) >= 0.60 {
					return cand
				}
			}
			return white
		}
		return c
	}

	var th boardTheme
	if glass {
		if isDark {
			bgTop := lerp(ground, black, 0.22)
			bgMid := lerp(ground, surfRules, 0.58)
			bgBot := lerp(ground, black, 0.14)
			glowA := lerp(accent, surfRules, 0.30)
			glowA.A = 68
			glowB := lerp(surfRules, accent, 0.42)
			glowB.A = 56
			cardFill := lerp(ground, surfRules, 0.72)
			cardBot := lerp(ground, surfRules, 0.46)
			dockFill := lerp(ground, surfRules, 0.56)
			rimLight := lerp(text, white, 0.45)
			rimLight.A = 88
			rimDark := text
			rimDark.A = 22
			th = boardTheme{
				SkinID:      "techo5-glass",
				Dark:        true,
				Glass:       true,
				BgTop:       bgTop,
				BgMid:       bgMid,
				BgBottom:    bgBot,
				BgGlowA:     glowA,
				BgGlowB:     glowB,
				CardFill:    cardFill,
				CardFillBot: cardBot,
				CardAlpha:   0.64,
				DockFill:    dockFill,
				Text:        text,
				Sub:         dim,
				Accent:      accent,
				Active:      accent,
				RimLight:    rimLight,
				RimDark:     rimDark,
				ShadowAlpha: 0.26,
				CornerRad:   20,
			}
		} else {
			bgTop := lerp(ground, surfRules, 0.40)
			bgMid := ground
			bgBot := lerp(ground, surfRules, 0.24)
			glowA := lerp(accent, white, 0.46)
			glowA.A = 66
			glowB := lerp(surfRules, accent, 0.26)
			glowB.A = 60
			cardFill := lerp(ground, white, 0.86)
			cardBot := lerp(ground, white, 0.66)
			dockFill := lerp(ground, white, 0.88)
			rimDark := surfRules
			rimDark.A = 148
			th = boardTheme{
				SkinID:      "techo5-glass",
				Dark:        false,
				Glass:       true,
				BgTop:       bgTop,
				BgMid:       bgMid,
				BgBottom:    bgBot,
				BgGlowA:     glowA,
				BgGlowB:     glowB,
				CardFill:    cardFill,
				CardFillBot: cardBot,
				CardAlpha:   0.76,
				DockFill:    dockFill,
				Text:        text,
				Sub:         dim,
				Accent:      accent,
				Active:      accent,
				RimLight:    color.RGBA{255, 255, 255, 195},
				RimDark:     rimDark,
				ShadowAlpha: 0.10,
				CornerRad:   20,
			}
		}
	} else {
		if isDark {
			cardFill := lerp(ground, surfRules, 0.58)
			cardBot := lerp(ground, surfRules, 0.44)
			dockFill := lerp(ground, surfRules, 0.38)
			rimLight := lerp(surfRules, text, 0.28)
			rimLight.A = 96
			rimDark := lerp(ground, surfRules, 0.55)
			rimDark.A = 140
			th = boardTheme{
				SkinID:      "techo5",
				Dark:        true,
				Glass:       false,
				BgTop:       ground,
				BgMid:       ground,
				BgBottom:    ground,
				CardFill:    cardFill,
				CardFillBot: cardBot,
				CardAlpha:   1.0,
				DockFill:    dockFill,
				Text:        text,
				Sub:         dim,
				Accent:      accent,
				Active:      accent,
				RimLight:    rimLight,
				RimDark:     rimDark,
				ShadowAlpha: 0.20,
				CornerRad:   16,
			}
		} else {
			cardFill := lerp(ground, white, 0.66)
			cardBot := lerp(ground, white, 0.48)
			dockFill := lerp(ground, white, 0.74)
			th = boardTheme{
				SkinID:      "techo5",
				Dark:        false,
				Glass:       false,
				BgTop:       ground,
				BgMid:       ground,
				BgBottom:    ground,
				CardFill:    cardFill,
				CardFillBot: cardBot,
				CardAlpha:   1.0,
				DockFill:    dockFill,
				Text:        text,
				Sub:         dim,
				Accent:      accent,
				Active:      accent,
				RimLight:    lerp(surfRules, white, 0.35),
				RimDark:     surfRules,
				ShadowAlpha: 0.08,
				CornerRad:   16,
			}
		}
	}
	th.CardFill = clampSurfLum(th.CardFill)
	th.CardFillBot = clampSurfLum(th.CardFillBot)
	th.DockFill = clampSurfLum(th.DockFill)
	return th
}

// boardSliderTrackStyle returns the capsule slider empty-track color and alpha shared by CPU
// drawCapsuleBar, GPU appendBoardSliderSet0Quads, and contrast verification.
func boardSliderTrackStyle(th boardTheme) (color.RGBA, float64) {
	col := th.Sub
	if th.SliderTrack.A > 0 {
		col = th.SliderTrack
	}
	alpha := 0.16
	if !th.Dark {
		alpha = 0.14
	}
	if th.SliderTrackAlpha > 0 {
		alpha = th.SliderTrackAlpha
	}
	return col, alpha
}

// boardSliderBarContrast computes the minimum rendered brightness-bar fill-vs-track contrast
// across the vertical gradient (top and bottom shaded fill) of an active light card, matching
// drawBoardSurface and appendBoardSliderSet0Quads.
func boardSliderBarContrast(th boardTheme, bgMix color.RGBA) float64 {
	lightCol := boardDomainColor("light.x", "", th)
	topFill := lerp(th.CardFill, lightCol, boardActiveTint(th))
	shade := float64(boardBotShadeScale(th))
	botFill := color.RGBA{
		R: uint8(math.Round(float64(topFill.R) * shade)),
		G: uint8(math.Round(float64(topFill.G) * shade)),
		B: uint8(math.Round(float64(topFill.B) * shade)),
		A: 255,
	}
	trackCol, trackAlpha := boardSliderTrackStyle(th)
	minCR := 99.0
	for _, fillBase := range []color.RGBA{topFill, botFill} {
		surf := fillBase
		if th.Glass {
			surf = lerp(bgMix, fillBase, th.CardAlpha)
		}
		track := lerp(surf, trackCol, trackAlpha)
		fill := lerp(track, lightCol, 0.88)
		if cr := boardContrastRatio(fill, track); cr < minCR {
			minCR = cr
		}
	}
	return minCR
}

// enforceBoardThemeContrast verifies Text, Sub, Accent, CardAlpha, and active/composited surfaces
// after any custom background override so titles (>=7:1), subtitles (>=4.5:1 even on active-tinted
// switches/lights and frosted glass), brightness sliders (>=3.0:1), and active navigation pills
// remain legible on rendered pixels across all presets and custom wallpapers.
func enforceBoardThemeContrast(th *boardTheme) {
	white := color.RGBA{255, 255, 255, 255}
	black := color.RGBA{0, 0, 0, 255}
	darkInk := color.RGBA{18, 22, 30, 255}
	bgSamples := func() []color.RGBA {
		topGlow := th.BgTop
		midGlow := th.BgMid
		botGlow := th.BgBottom
		if th.BgGlowA.A > 0 {
			ga := color.RGBA{th.BgGlowA.R, th.BgGlowA.G, th.BgGlowA.B, 255}
			a := float64(th.BgGlowA.A) / 255.0
			topGlow = lerp(topGlow, ga, a)
			midGlow = lerp(midGlow, ga, a)
		}
		if th.BgGlowB.A > 0 {
			gb := color.RGBA{th.BgGlowB.R, th.BgGlowB.G, th.BgGlowB.B, 255}
			b := float64(th.BgGlowB.A) / 255.0
			botGlow = lerp(botGlow, gb, b)
		}
		return []color.RGBA{th.BgTop, th.BgMid, th.BgBottom, topGlow, midGlow, botGlow}
	}
	minCR := func(fg color.RGBA, bgs []color.RGBA) float64 {
		m := 99.0
		for _, bg := range bgs {
			if cr := boardContrastRatio(fg, bg); cr < m {
				m = cr
			}
		}
		return m
	}

	if th.BgKind != "color" {
		// If an extreme custom palette's gradient/glow spans across the WCAG midpoint (e.g.
		// CustomMaxDark #7f7f7f where BgTop is dark and BgMid is light), no single ink color can
		// reach 4.5:1 everywhere. Gently deepen dark wallpapers or brighten light wallpapers until
		// at least one natural ink reaches >= 4.8:1 across every stop and radial glow peak. All 13
		// built-in presets exceed 10:1 and exit on step 0 without changing a single pixel.
		for step := 0; step < 24; step++ {
			bgs := bgSamples()
			if max(minCR(white, bgs), minCR(black, bgs)) >= 4.8 {
				break
			}
			target := black
			if !th.Dark {
				target = white
			}
			th.BgTop = lerp(th.BgTop, target, 0.08)
			th.BgMid = lerp(th.BgMid, target, 0.08)
			th.BgBottom = lerp(th.BgBottom, target, 0.08)
			if th.BgGlowA.A > 0 {
				g := lerp(color.RGBA{th.BgGlowA.R, th.BgGlowA.G, th.BgGlowA.B, 255}, target, 0.12)
				th.BgGlowA = color.RGBA{g.R, g.G, g.B, th.BgGlowA.A}
			}
			if th.BgGlowB.A > 0 {
				g := lerp(color.RGBA{th.BgGlowB.R, th.BgGlowB.G, th.BgGlowB.B, 255}, target, 0.12)
				th.BgGlowB = color.RGBA{g.R, g.G, g.B, th.BgGlowB.A}
			}
		}
	}

	bgMix := th.BgMid
	if th.BgGlowA.A > 0 {
		bgMix = lerp(bgMix, color.RGBA{th.BgGlowA.R, th.BgGlowA.G, th.BgGlowA.B, 255}, float64(th.BgGlowA.A)/255.0*0.65)
	}
	baseText, baseSub, baseAccent, baseActive := th.Text, th.Sub, th.Accent, th.Active
	for {
		th.Text, th.Sub, th.Accent, th.Active = baseText, baseSub, baseAccent, baseActive
		th.SliderTrack, th.SliderTrackAlpha = color.RGBA{}, 0
		effCard := th.CardFill
		effDock := th.DockFill
		if th.Glass {
			effCard = lerp(bgMix, th.CardFill, th.CardAlpha)
			effDock = lerp(bgMix, th.DockFill, th.CardAlpha)
		}
		// Derive fallback ink from actual composited card luminance so fallback itself always passes.
		fallbackText := boardOnColor(effCard)
		if boardContrastRatio(fallbackText, th.CardFill) < 7.0 {
			if boardContrastRatio(color.RGBA{255, 255, 255, 255}, effCard) >= boardContrastRatio(color.RGBA{0, 0, 0, 255}, effCard) {
				fallbackText = color.RGBA{255, 255, 255, 255}
			} else {
				fallbackText = color.RGBA{0, 0, 0, 255}
			}
		}
		th.Text = boardEnsureContrast(th.Text, th.CardFill, 7.0, fallbackText)
		th.Text = boardEnsureContrast(th.Text, effCard, 7.0, fallbackText)

		th.Accent = boardEnsureContrast(th.Accent, th.CardFill, 3.2, th.Text)
		if th.SkinID == "techo5" || th.SkinID == "techo5-glass" {
			th.Active = th.Accent
		}

		tint := boardActiveTint(*th)
		activeSurf := func(c color.RGBA) color.RGBA {
			tinted := lerp(th.CardFill, c, tint)
			if th.Glass {
				return lerp(bgMix, tinted, th.CardAlpha)
			}
			return tinted
		}
		activeSwitch := activeSurf(color.RGBA{34, 197, 94, 255})
		activeLight := activeSurf(boardDomainColor("light.x", "", *th))
		activeTheme := activeSurf(th.Active)
		activeNavDock := lerp(effDock, th.Accent, 0.28)
		activeNavCard := lerp(effCard, th.Accent, 0.28)

		th.Text = boardEnsureContrast(th.Text, activeNavDock, 4.8, fallbackText)
		th.Text = boardEnsureContrast(th.Text, activeNavCard, 4.8, fallbackText)

		th.Sub = boardEnsureContrast(th.Sub, th.CardFill, 4.6, th.Text)
		th.Sub = boardEnsureContrast(th.Sub, effCard, 4.6, th.Text)
		th.Sub = boardEnsureContrast(th.Sub, activeSwitch, 4.6, th.Text)
		th.Sub = boardEnsureContrast(th.Sub, lerp(effCard, color.RGBA{34, 197, 94, 255}, tint), 4.6, th.Text)
		th.Sub = boardEnsureContrast(th.Sub, activeLight, 4.6, th.Text)
		th.Sub = boardEnsureContrast(th.Sub, activeTheme, 4.6, th.Text)

		if !th.Glass || th.CardAlpha >= 0.98 {
			break
		}
		// Step up glass card opacity only as far as needed so any custom wallpaper (including
		// mid-grays like #9e9e9e and opposing-polarity #000000/#ffffff) preserves card text,
		// active-tile subtitles, and brightness slider contrast without dulling standard presets.
		if boardContrastRatio(th.Text, effCard) >= 7.0 &&
			boardContrastRatio(th.Sub, effCard) >= 4.6 &&
			boardContrastRatio(th.Sub, activeSwitch) >= 4.6 &&
			boardContrastRatio(th.Sub, activeLight) >= 4.6 &&
			boardSliderBarContrast(*th, bgMix) >= 3.2 {
			break
		}
		th.CardAlpha = math.Min(0.98, math.Round((th.CardAlpha+0.02)*100)/100)
	}

	// Fallback for flat skins or extreme custom palettes where CardAlpha alone cannot lift
	// brightness-bar fill-vs-track contrast above WCAG 3.0:1 (even over a radial glow peak):
	// darken (dark skins) or brighten (light skins) the empty slider track.
	bgPeak := bgMix
	if th.BgGlowA.A > 0 {
		bgPeak = lerp(th.BgMid, color.RGBA{th.BgGlowA.R, th.BgGlowA.G, th.BgGlowA.B, 255}, float64(th.BgGlowA.A)/255.0*0.90)
	}
	sliderMin := func() float64 {
		return min(boardSliderBarContrast(*th, bgMix), boardSliderBarContrast(*th, bgPeak))
	}
	if sliderMin() < 3.15 {
		if th.Dark {
			th.SliderTrack = color.RGBA{0, 0, 0, 255}
		} else {
			th.SliderTrack = color.RGBA{255, 255, 255, 255}
		}
		for a := 0.24; a <= 0.85; a += 0.06 {
			th.SliderTrackAlpha = math.Round(a*100) / 100
			if sliderMin() >= 3.25 {
				break
			}
		}
	}

	if th.BgKind != "color" {
		// Check borderless headings/subtitles against all wallpaper gradient stops and radial glow
		// peaks, choosing fallback ink by worst-case contrast across the entire gradient.
		bgs := bgSamples()
		crDark := minCR(darkInk, bgs)
		crWhite := minCR(white, bgs)
		crBlack := minCR(black, bgs)
		bgFallback := white
		switch {
		case crDark >= crWhite && crDark >= 4.6:
			bgFallback = darkInk
		case crWhite >= crDark && crWhite >= 4.6:
			bgFallback = white
		case crBlack >= crWhite:
			bgFallback = black
		default:
			bgFallback = white
		}
		th.BgText = th.Text
		th.BgSub = th.Sub
		for _, bg := range bgs {
			th.BgText = boardEnsureContrast(th.BgText, bg, 7.0, bgFallback)
		}
		for _, bg := range bgs {
			th.BgSub = boardEnsureContrast(th.BgSub, bg, 4.6, th.BgText)
		}
	}
}

func boardRelLum(c color.RGBA) float64 {
	lin := func(u uint8) float64 {
		v := float64(u) / 255.0
		if v <= 0.03928 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c.R) + 0.7152*lin(c.G) + 0.0722*lin(c.B)
}

func boardContrastRatio(a, b color.RGBA) float64 {
	l1, l2 := boardRelLum(a), boardRelLum(b)
	if l1 < l2 {
		l1, l2 = l2, l1
	}
	return (l1 + 0.05) / (l2 + 0.05)
}

func boardEnsureContrast(fg, bg color.RGBA, minRatio float64, fallback color.RGBA) color.RGBA {
	if boardContrastRatio(fg, bg) >= minRatio {
		return fg
	}
	for step := 1; step <= 10; step++ {
		cand := lerp(fg, fallback, float64(step)*0.1)
		if boardContrastRatio(cand, bg) >= minRatio {
			return cand
		}
	}
	return fallback
}

// boardOnColor picks crisp dark ink or pure white for text/icons placed directly on a filled
// accent button, pill, or custom wallpaper (essential for bright TECHO5 accents like Graphite
// #ffffff or Mint). In the narrow mid-gray band around #777777 where neither dark ink nor white
// reaches WCAG AA (4.5:1), it falls back to pure black or white — whichever maximizes contrast
// (mathematically guaranteed >= sqrt(21) ≈ 4.58:1 for every 24-bit RGB color).
func boardOnColor(bg color.RGBA) color.RGBA {
	darkInk := color.RGBA{18, 22, 30, 255}
	white := color.RGBA{255, 255, 255, 255}
	black := color.RGBA{0, 0, 0, 255}
	crDark := boardContrastRatio(darkInk, bg)
	crWhite := boardContrastRatio(white, bg)
	if crDark >= crWhite && crDark >= 4.6 {
		return darkInk
	}
	if crWhite > crDark && crWhite >= 4.6 {
		return white
	}
	if boardContrastRatio(black, bg) >= crWhite {
		return black
	}
	return white
}

func (th boardTheme) paletteSig() string {
	return fmt.Sprintf("%02x%02x%02x-%02x%02x%02x-%02x%02x%02x-%02x%02x%02x%02x-%02x%02x%02x%02x-%02x%02x%02x-%02x%02x%02x-%02x%02x%02x-%02x%02x%02x-%02x%02x%02x-%02x%02x%02x-%02x%02x%02x%02x-%d-%d",
		th.BgTop.R, th.BgTop.G, th.BgTop.B,
		th.BgMid.R, th.BgMid.G, th.BgMid.B,
		th.BgBottom.R, th.BgBottom.G, th.BgBottom.B,
		th.BgGlowA.R, th.BgGlowA.G, th.BgGlowA.B, th.BgGlowA.A,
		th.BgGlowB.R, th.BgGlowB.G, th.BgGlowB.B, th.BgGlowB.A,
		th.CardFill.R, th.CardFill.G, th.CardFill.B,
		th.Text.R, th.Text.G, th.Text.B,
		th.Sub.R, th.Sub.G, th.Sub.B,
		th.BgText.R, th.BgText.G, th.BgText.B,
		th.BgSub.R, th.BgSub.G, th.BgSub.B,
		th.Accent.R, th.Accent.G, th.Accent.B,
		th.SliderTrack.R, th.SliderTrack.G, th.SliderTrack.B, th.SliderTrack.A,
		int(math.Round(th.SliderTrackAlpha*100)),
		int(math.Round(th.CardAlpha*100)))
}

func (th boardTheme) backdropKey(w, h int) string {
	return fmt.Sprintf("%s|%t|%s|%s|%s|%02x%02x%02x|%dx%d",
		th.SkinID, th.Dark, th.paletteSig(), th.BgKind, th.BgImage, th.BgColor.R, th.BgColor.G, th.BgColor.B, w, h)
}

// boardBackdropCache holds a byte-bounded LRU of generated full-res wallpapers and their 1/4-res
// blurred twin so both CPU glass and GPU t9 share the exact same pre-blurred backdrop.
type boardBgPair struct {
	key     string
	bg      *image.RGBA
	blurred *image.RGBA // 1/4-resolution blurred copy for fast glass sampling & GPU t9 upload
	bytes   int
}

const (
	boardBgCacheMaxBytes = 12 << 20 // 12 MiB cap across cached wallpapers
	boardImageMaxBytes   = 4 << 20  // 4 MiB max on-disk wallpaper file
	boardImageMaxDim     = 2560     // max width or height
	boardImageMaxPixels  = 4_000_000
)

var boardBgCache struct {
	mu    sync.Mutex
	items []boardBgPair
	bytes int
}

func getBoardBackdrop(w, h int, th boardTheme) (bg, blurred *image.RGBA) {
	return getBoardBackdropOpt(w, h, th, true)
}

// getBoardWallpaper returns the cached full-res wallpaper without running CPU blurQuarterRes
// (used on GPU v2 where t0 -> t7 -> t9 Kawase blur runs in <1 ms instead of ~84 ms on CPU).
func getBoardWallpaper(w, h int, th boardTheme) *image.RGBA {
	bg, _ := getBoardBackdropOpt(w, h, th, false)
	return bg
}

func getBoardBackdropOpt(w, h int, th boardTheme, wantCPUBlur bool) (bg, blurred *image.RGBA) {
	if w <= 0 || h <= 0 {
		return nil, nil
	}
	key := th.backdropKey(w, h)
	boardBgCache.mu.Lock()
	for i := range boardBgCache.items {
		if boardBgCache.items[i].key == key {
			p := &boardBgCache.items[i]
			if !wantCPUBlur || !th.Glass || p.blurred != nil {
				bg, blurred = p.bg, p.blurred
				boardBgCache.mu.Unlock()
				return bg, blurred
			}
			// Lazily compute CPU blur if an earlier GPU-only call cached bg without blurred.
			bg = p.bg
			boardBgCache.mu.Unlock()
			blurred = blurQuarterRes(bg, max(4, min(w, h)/60))
			boardBgCache.mu.Lock()
			for j := range boardBgCache.items {
				if boardBgCache.items[j].key == key && boardBgCache.items[j].blurred == nil {
					boardBgCache.items[j].blurred = blurred
					boardBgCache.items[j].bytes += len(blurred.Pix)
					boardBgCache.bytes += len(blurred.Pix)
					break
				}
			}
			boardBgCache.mu.Unlock()
			return bg, blurred
		}
	}
	boardBgCache.mu.Unlock()

	bg = image.NewRGBA(image.Rect(0, 0, w, h))
	renderBoardWallpaper(bg, th)
	if th.Glass && wantCPUBlur {
		blurred = blurQuarterRes(bg, max(4, min(w, h)/60))
	}
	sz := len(bg.Pix)
	if blurred != nil {
		sz += len(blurred.Pix)
	}

	boardBgCache.mu.Lock()
	for len(boardBgCache.items) > 0 && (len(boardBgCache.items) >= 3 || boardBgCache.bytes+sz > boardBgCacheMaxBytes) {
		boardBgCache.bytes -= boardBgCache.items[0].bytes
		boardBgCache.items = boardBgCache.items[1:]
	}
	boardBgCache.items = append(boardBgCache.items, boardBgPair{key: key, bg: bg, blurred: blurred, bytes: sz})
	boardBgCache.bytes += sz
	boardBgCache.mu.Unlock()
	return bg, blurred
}

// boardImagesDir is the single directory from which theme.image wallpapers may be loaded.
func boardImagesDir() string {
	return filepath.Join(layout.StateDir, "dashboards", "images")
}

// loadSafeBoardImage validates and decodes a wallpaper strictly inside boardImagesDir(),
// rejecting symlink escapes, special files (FIFOs, /dev/zero), oversized files, and pixel bombs.
func loadSafeBoardImage(name string) (image.Image, bool) {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsRune(name, 0) {
		return nil, false
	}
	baseDir := boardImagesDir()
	realBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		return nil, false
	}
	var candidate string
	if filepath.IsAbs(name) {
		candidate = filepath.Clean(name)
	} else {
		candidate = filepath.Join(realBase, filepath.Clean(name))
	}
	realPath, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return nil, false
	}
	rel, err := filepath.Rel(realBase, realPath)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return nil, false
	}
	fi, err := os.Stat(realPath)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > boardImageMaxBytes {
		return nil, false
	}
	f, err := os.Open(realPath)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(io.LimitReader(f, boardImageMaxBytes))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > boardImageMaxDim || cfg.Height > boardImageMaxDim ||
		int64(cfg.Width)*int64(cfg.Height) > boardImageMaxPixels {
		return nil, false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, false
	}
	img, _, err := image.Decode(io.LimitReader(f, boardImageMaxBytes))
	if err != nil || img.Bounds().Empty() {
		return nil, false
	}
	return img, true
}

func renderBoardWallpaper(dst *image.RGBA, th boardTheme) {
	w, h := dst.Rect.Dx(), dst.Rect.Dy()
	if th.BgKind == "image" && th.BgImage != "" {
		if src, ok := loadSafeBoardImage(th.BgImage); ok {
			fillCanvas(dst, th.BgTop)
			picscale.CatmullRom.Scale(dst, dst.Rect, src, cover(src.Bounds(), dst.Rect), draw.Over)
			return
		}
	}
	if !th.Glass && th.BgTop == th.BgBottom {
		fillCanvas(dst, th.BgTop)
		return
	}
	// Smooth vertical multi-stop gradient with two soft radial ambient glows (classic Glass look).
	// Uses squared-distance early-out and fixed-point integer blending for ~8x faster ARMv7 CPU speed.
	cxA, cyA, rA := float64(w)*0.20, float64(h)*0.18, float64(max(w, h))*0.62
	cxB, cyB, rB := float64(w)*0.82, float64(h)*0.78, float64(max(w, h))*0.58
	rA2, invRA := rA*rA, 1.0/rA
	rB2, invRB := rB*rB, 1.0/rB
	hasA, gAR, gAG, gAB, gAA := th.BgGlowA.A > 0, int(th.BgGlowA.R), int(th.BgGlowA.G), int(th.BgGlowA.B), float64(th.BgGlowA.A)*(256.0/255.0)
	hasB, gBR, gBG, gBB, gBA := th.BgGlowB.A > 0, int(th.BgGlowB.R), int(th.BgGlowB.G), int(th.BgGlowB.B), float64(th.BgGlowB.A)*(256.0/255.0)
	invH := 1.0 / float64(max(h-1, 1))
	for y := 0; y < h; y++ {
		t := float64(y) * invH
		var base color.RGBA
		if t < 0.5 {
			base = lerp(th.BgTop, th.BgMid, t*2)
		} else {
			base = lerp(th.BgMid, th.BgBottom, (t-0.5)*2)
		}
		bR, bG, bB := int(base.R), int(base.G), int(base.B)
		o := dst.PixOffset(0, y)
		row := dst.Pix[o : o+w*4]
		dyA := float64(y) - cyA
		dyA2 := dyA * dyA
		dyB := float64(y) - cyB
		dyB2 := dyB * dyB
		for x := 0; x < w; x++ {
			cr, cg, cb := bR, bG, bB
			if hasA {
				dx := float64(x) - cxA
				if d2 := dx*dx + dyA2; d2 < rA2 {
					u := 1.0 - math.Sqrt(d2)*invRA
					wgt := int(u*u*gAA + 0.5)
					inv := 256 - wgt
					cr = (cr*inv + gAR*wgt + 128) >> 8
					cg = (cg*inv + gAG*wgt + 128) >> 8
					cb = (cb*inv + gAB*wgt + 128) >> 8
				}
			}
			if hasB {
				dx := float64(x) - cxB
				if d2 := dx*dx + dyB2; d2 < rB2 {
					u := 1.0 - math.Sqrt(d2)*invRB
					wgt := int(u*u*gBA + 0.5)
					inv := 256 - wgt
					cr = (cr*inv + gBR*wgt + 128) >> 8
					cg = (cg*inv + gBG*wgt + 128) >> 8
					cb = (cb*inv + gBB*wgt + 128) >> 8
				}
			}
			i := x * 4
			row[i], row[i+1], row[i+2], row[i+3] = uint8(cr), uint8(cg), uint8(cb), 255
		}
	}
}

// blurQuarterRes downsamples src to 1/4 resolution via direct 4x4 integer box averaging (zero
// intermediate full-res allocations) and runs a fast 3-pass separable box blur.
// Used identically by CPU glass cards and GPU t9 glass shader upload.
func blurQuarterRes(src *image.RGBA, radius int) *image.RGBA {
	sw, sh := src.Rect.Dx(), src.Rect.Dy()
	qw, qh := max(sw/4, 4), max(sh/4, 4)
	small := image.NewRGBA(image.Rect(0, 0, qw, qh))
	srcPix := src.Pix
	srcStride := src.Stride
	dstPix := small.Pix
	dstStride := small.Stride
	if sw >= qw*4 && sh >= qh*4 {
		for y := 0; y < qh; y++ {
			sy := y * 4
			r0 := srcPix[(sy+0)*srcStride:]
			r1 := srcPix[(sy+1)*srcStride:]
			r2 := srcPix[(sy+2)*srcStride:]
			r3 := srcPix[(sy+3)*srcStride:]
			do := y * dstStride
			for x := 0; x < qw; x++ {
				sx := x * 16
				sr := int(r0[sx]) + int(r0[sx+4]) + int(r0[sx+8]) + int(r0[sx+12]) +
					int(r1[sx]) + int(r1[sx+4]) + int(r1[sx+8]) + int(r1[sx+12]) +
					int(r2[sx]) + int(r2[sx+4]) + int(r2[sx+8]) + int(r2[sx+12]) +
					int(r3[sx]) + int(r3[sx+4]) + int(r3[sx+8]) + int(r3[sx+12])
				sg := int(r0[sx+1]) + int(r0[sx+5]) + int(r0[sx+9]) + int(r0[sx+13]) +
					int(r1[sx+1]) + int(r1[sx+5]) + int(r1[sx+9]) + int(r1[sx+13]) +
					int(r2[sx+1]) + int(r2[sx+5]) + int(r2[sx+9]) + int(r2[sx+13]) +
					int(r3[sx+1]) + int(r3[sx+5]) + int(r3[sx+9]) + int(r3[sx+13])
				sb := int(r0[sx+2]) + int(r0[sx+6]) + int(r0[sx+10]) + int(r0[sx+14]) +
					int(r1[sx+2]) + int(r1[sx+6]) + int(r1[sx+10]) + int(r1[sx+14]) +
					int(r2[sx+2]) + int(r2[sx+6]) + int(r2[sx+10]) + int(r2[sx+14]) +
					int(r3[sx+2]) + int(r3[sx+6]) + int(r3[sx+10]) + int(r3[sx+14])
				dstPix[do] = uint8((sr + 8) >> 4)
				dstPix[do+1] = uint8((sg + 8) >> 4)
				dstPix[do+2] = uint8((sb + 8) >> 4)
				dstPix[do+3] = 255
				do += 4
			}
		}
	} else {
		picscale.BiLinear.Scale(small, small.Rect, src, src.Rect, draw.Src)
	}
	tmp := image.NewRGBA(small.Rect)
	rad := max(2, radius/2)
	for pass := 0; pass < 3; pass++ {
		boxBlurH(small, tmp, rad)
		boxBlurV(tmp, small, rad)
	}
	return small
}

func boxBlurH(src, dst *image.RGBA, r int) {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	win := 2*r + 1
	for y := 0; y < h; y++ {
		var sr, sg, sb int
		for dx := -r; dx <= r; dx++ {
			sx := min(max(dx, 0), w-1)
			o := src.PixOffset(sx, y)
			sr += int(src.Pix[o])
			sg += int(src.Pix[o+1])
			sb += int(src.Pix[o+2])
		}
		for x := 0; x < w; x++ {
			do := dst.PixOffset(x, y)
			dst.Pix[do] = uint8(sr / win)
			dst.Pix[do+1] = uint8(sg / win)
			dst.Pix[do+2] = uint8(sb / win)
			dst.Pix[do+3] = 255
			remX := min(max(x-r, 0), w-1)
			addX := min(max(x+r+1, 0), w-1)
			ro := src.PixOffset(remX, y)
			ao := src.PixOffset(addX, y)
			sr += int(src.Pix[ao]) - int(src.Pix[ro])
			sg += int(src.Pix[ao+1]) - int(src.Pix[ro+1])
			sb += int(src.Pix[ao+2]) - int(src.Pix[ro+2])
		}
	}
}

func boxBlurV(src, dst *image.RGBA, r int) {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	win := 2*r + 1
	for x := 0; x < w; x++ {
		var sr, sg, sb int
		for dy := -r; dy <= r; dy++ {
			sy := min(max(dy, 0), h-1)
			o := src.PixOffset(x, sy)
			sr += int(src.Pix[o])
			sg += int(src.Pix[o+1])
			sb += int(src.Pix[o+2])
		}
		for y := 0; y < h; y++ {
			do := dst.PixOffset(x, y)
			dst.Pix[do] = uint8(sr / win)
			dst.Pix[do+1] = uint8(sg / win)
			dst.Pix[do+2] = uint8(sb / win)
			dst.Pix[do+3] = 255
			remY := min(max(y-r, 0), h-1)
			addY := min(max(y+r+1, 0), h-1)
			ro := src.PixOffset(x, remY)
			ao := src.PixOffset(x, addY)
			sr += int(src.Pix[ao]) - int(src.Pix[ro])
			sg += int(src.Pix[ao+1]) - int(src.Pix[ro+1])
			sb += int(src.Pix[ao+2]) - int(src.Pix[ro+2])
		}
	}
}

// sampleQuarterRGB bilinearly samples the 1/4-res blurred backdrop at full-screen pixel (fx, fy).
func sampleQuarterRGB(q *image.RGBA, fullW, fullH int, fx, fy float64) color.RGBA {
	if q == nil || fullW <= 0 || fullH <= 0 {
		return color.RGBA{0, 0, 0, 255}
	}
	qw, qh := q.Rect.Dx(), q.Rect.Dy()
	ux := clamp01(fx/float64(fullW)) * float64(qw-1)
	uy := clamp01(fy/float64(fullH)) * float64(qh-1)
	x0, y0 := int(ux), int(uy)
	x1, y1 := min(x0+1, qw-1), min(y0+1, qh-1)
	tx, ty := ux-float64(x0), uy-float64(y0)
	o00 := q.PixOffset(x0, y0)
	o10 := q.PixOffset(x1, y0)
	o01 := q.PixOffset(x0, y1)
	o11 := q.PixOffset(x1, y1)
	bilerp := func(off int) uint8 {
		top := float64(q.Pix[o00+off])*(1-tx) + float64(q.Pix[o10+off])*tx
		bot := float64(q.Pix[o01+off])*(1-tx) + float64(q.Pix[o11+off])*tx
		return uint8(top*(1-ty) + bot*ty + 0.5)
	}
	return color.RGBA{bilerp(0), bilerp(1), bilerp(2), 255}
}

// boardCardMinAlpha computes a single stable glass tint alpha for a card over its scroll range
// so text stays crisp while preserving Glass translucency (shared identically by CPU and GPU).
func boardCardMinAlpha(blurred *image.RGBA, fullW, fullH int, rect image.Rectangle, th boardTheme) float64 {
	if !th.Glass || blurred == nil {
		return 1.0
	}
	base := th.CardAlpha
	// Sample a 4x4 grid across the card's horizontal column over the screen height to find worst-case luminance.
	textLum := relLum(th.Text)
	fillLum := relLum(th.CardFill)
	worstAlpha := base
	for gy := 0; gy < 4; gy++ {
		fy := float64(fullH) * (float64(gy) + 0.5) / 4.0
		for gx := 0; gx < 4; gx++ {
			fx := float64(rect.Min.X) + float64(rect.Dx())*(float64(gx)+0.5)/4.0
			bg := sampleQuarterRGB(blurred, fullW, fullH, fx, fy)
			bgLum := relLum(bg)
			for a := base; a <= 0.88; a += 0.06 {
				mixLum := bgLum*(1-a) + fillLum*a
				hi, lo := max(textLum, mixLum), min(textLum, mixLum)
				if (hi+0.05)/(lo+0.05) >= 4.5 {
					if a > worstAlpha {
						worstAlpha = a
					}
					break
				}
				if a >= 0.82 && 0.88 > worstAlpha {
					worstAlpha = 0.88
				}
			}
		}
	}
	return worstAlpha
}

// Shared CPU/GPU surface tuning helpers so both paths use identical tint, sheen, and shade values.
func boardActiveTint(th boardTheme) float64 {
	if th.Glass {
		if th.Dark {
			return 0.16
		}
		return 0.13
	}
	if th.Dark {
		return 0.12
	}
	return 0.10
}

func boardSheen(th boardTheme) float64 {
	if !th.Glass {
		return 0
	}
	if th.Dark {
		return 0.055
	}
	return 0.095
}

func boardBotShadeScale(th boardTheme) float32 {
	if th.CardFill == th.CardFillBot {
		return 1.0
	}
	if th.CardFill.R == 0 && th.CardFill.G == 0 && th.CardFill.B == 0 {
		return 1.0
	}
	top := float64(th.CardFill.R) + float64(th.CardFill.G) + float64(th.CardFill.B)
	bot := float64(th.CardFillBot.R) + float64(th.CardFillBot.G) + float64(th.CardFillBot.B)
	return float32(clamp01(bot / max(top, 1)))
}

// drawBoardSurface paints one card or dock surface with Glass frost + directional upper-left
// specular bevel + subtle rim refraction + soft drop shadow + optional active domain tint/glow.
func (r *paint) drawBoardSurface(b image.Rectangle, rad float64, blurred *image.RGBA, th boardTheme, activeColor color.RGBA, active bool, alpha float64) {
	if b.Empty() {
		return
	}
	area := b.Intersect(r.dst.Rect)
	if area.Empty() {
		return
	}
	rad = max(0, min(rad, float64(min(b.Dx(), b.Dy()))/2))
	fullW, fullH := r.w, r.h
	if fullW <= 0 || fullH <= 0 {
		fullW, fullH = r.dst.Rect.Dx(), r.dst.Rect.Dy()
	}
	bScale := math.Sqrt(float64(fullW*fullH)) / math.Sqrt(1280.0*800.0)
	bScale = min(max(bScale, 0.72), 1.45) * th.UIScale

	// 1. Soft outer drop shadow (uses local boardRoundBlendSkip so core builds cleanly on upstream/main).
	if th.ShadowAlpha > 0 {
		drop := b.Add(image.Pt(0, max(1, int(math.Round(3*bScale)))))
		covered := b.Inset(int(math.Ceil(rad)) + 2)
		for i := 1; i <= 3; i++ {
			grow := max(1, int(math.Round(float64(i*2)*bScale)))
			r.boardRoundBlendSkip(drop.Inset(-grow), rad+float64(grow), color.RGBA{0, 0, 0, 255}, th.ShadowAlpha/3.5, covered)
		}
	}

	topFill := th.CardFill
	if active {
		c := th.Active
		if activeColor.A > 0 {
			c = activeColor
		}
		topFill = lerp(topFill, c, boardActiveTint(th))
	}
	shade := float64(boardBotShadeScale(th))
	botFill := color.RGBA{
		R: uint8(math.Round(float64(topFill.R) * shade)),
		G: uint8(math.Round(float64(topFill.G) * shade)),
		B: uint8(math.Round(float64(topFill.B) * shade)),
		A: 255,
	}

	x0, y0, x1, y1 := rectF(b)
	bw, bh := max(x1-x0, 1), max(y1-y0, 1)
	rimWidth := max(1.2, bScale*1.5)
	sheenStr := boardSheen(th)

	// Split the card into outer edge/corner/refraction bands and an interior fast-path box where
	// cov == 1.0, dist <= -8.0, and dist <= -rimWidth (~94% of pixels on large modals/cards).
	// Interior scanlines use fixed-point integer math (zero rrDist / float64 / PixOffset), cutting
	// CPU drawBoardSurface from ~445 ms to ~15-25 ms on Cortex-A53 while keeping edge pixels exact.
	edgeInset := max(int(math.Ceil(rad))+1, max(9, int(math.Ceil(rimWidth))+1))
	xIn0 := max(area.Min.X, b.Min.X+edgeInset)
	xIn1 := min(area.Max.X, b.Max.X-edgeInset)
	yIn0 := max(area.Min.Y, b.Min.Y+edgeInset)
	yIn1 := min(area.Max.Y, b.Max.Y-edgeInset)
	useGlass := th.Glass && blurred != nil
	var qw, qh int
	var qPix []uint8
	var qStride int
	var aInt, invA int
	if useGlass {
		qw, qh = blurred.Rect.Dx(), blurred.Rect.Dy()
		qPix = blurred.Pix
		qStride = blurred.Stride
		aInt = int(math.Round(clamp01(alpha) * 256.0))
		invA = 256 - aInt
	}

	drawEdgePixel := func(x, y int, fy, vy float64, fillC color.RGBA) {
		fx := float64(x) + 0.5
		dist := rrDist(fx, fy, x0, y0, x1, y1, rad)
		cov := clamp01(0.5 - dist)
		if cov <= 0 {
			return
		}
		var surf color.RGBA
		if useGlass {
			sx, sy := fx, fy
			if dist > -8.0 {
				edgeFrac := clamp01((dist + 8.0) / 8.0)
				nx := ((fx - (x0+x1)*0.5) / (bw * 0.5))
				ny := ((fy - (y0+y1)*0.5) / (bh * 0.5))
				sx -= nx * edgeFrac * 4.5
				sy -= ny * edgeFrac * 4.5
			}
			bgC := sampleQuarterRGB(blurred, fullW, fullH, sx, sy)
			surf = lerp(bgC, fillC, alpha)
			if vy < 0.35 && sheenStr > 0 {
				sheen := (1 - vy/0.35) * sheenStr
				surf = lerp(surf, color.RGBA{255, 255, 255, 255}, sheen)
			}
		} else {
			surf = fillC
		}
		if dist > -rimWidth {
			rimCov := clamp01((dist + rimWidth) / rimWidth)
			vx := clamp01((fx - x0) / bw)
			dir := clamp01(1.0 - (vx*0.55 + vy*0.65))
			rimC := lerp(th.RimDark, th.RimLight, dir)
			rimAlpha := float64(th.RimDark.A)*(1-dir) + float64(th.RimLight.A)*dir
			rimA := (rimAlpha / 255.0) * rimCov
			surf = lerp(surf, color.RGBA{rimC.R, rimC.G, rimC.B, 255}, rimA)
		}
		if cov >= 0.999 {
			o := r.dst.PixOffset(x, y)
			r.dst.Pix[o], r.dst.Pix[o+1], r.dst.Pix[o+2], r.dst.Pix[o+3] = surf.R, surf.G, surf.B, 255
		} else {
			r.blendAt(x, y, surf, cov)
		}
	}

	// Precompute fixed-point X step into quarter-res blur for interior scanlines.
	var fpStepX int64
	if useGlass && fullW > 0 && qw > 1 {
		fpStepX = int64(math.Round(float64(qw-1) / float64(fullW) * 65536.0))
	}

	for y := area.Min.Y; y < area.Max.Y; y++ {
		fy := float64(y) + 0.5
		vy := clamp01((fy - y0) / bh)
		fillC := lerp(topFill, botFill, vy)
		if y < yIn0 || y >= yIn1 || xIn1 <= xIn0 {
			for x := area.Min.X; x < area.Max.X; x++ {
				drawEdgePixel(x, y, fy, vy, fillC)
			}
			continue
		}
		for x := area.Min.X; x < xIn0; x++ {
			drawEdgePixel(x, y, fy, vy, fillC)
		}
		// Fast interior span [xIn0, xIn1): 100% opaque coverage, no bevel/refraction.
		rowOff := r.dst.PixOffset(xIn0, y)
		dstSpan := r.dst.Pix[rowOff : rowOff+(xIn1-xIn0)*4]
		if !useGlass {
			fr, fg, fb := fillC.R, fillC.G, fillC.B
			for i := 0; i < len(dstSpan); i += 4 {
				dstSpan[i], dstSpan[i+1], dstSpan[i+2], dstSpan[i+3] = fr, fg, fb, 255
			}
		} else {
			uy := clamp01(fy/float64(fullH)) * float64(qh-1)
			qy0 := int(uy)
			qy1 := min(qy0+1, qh-1)
			wy := int(math.Round((uy - float64(qy0)) * 256.0))
			iwy := 256 - wy
			qRow0 := qPix[qy0*qStride:]
			qRow1 := qPix[qy1*qStride:]
			// Fold upper inner sheen into per-row fixed-point scale/bias:
			// final = (bg*invA + fill*aInt)/256, then lerp with 255 by sheen.
			shInt := 0
			if vy < 0.35 && sheenStr > 0 {
				shInt = int(math.Round((1 - vy/0.35) * sheenStr * 256.0))
			}
			ishInt := 256 - shInt
			shBias := shInt * 255
			fR, fG, fB := int(fillC.R)*aInt, int(fillC.G)*aInt, int(fillC.B)*aInt
			fpX := int64(math.Round(clamp01((float64(xIn0)+0.5)/float64(fullW)) * float64(qw-1) * 65536.0))
			maxQx := qw - 1
			for i := 0; i < len(dstSpan); i += 4 {
				qx0 := int(fpX >> 16)
				if qx0 < 0 {
					qx0 = 0
				} else if qx0 > maxQx {
					qx0 = maxQx
				}
				qx1 := qx0 + 1
				if qx1 > maxQx {
					qx1 = maxQx
				}
				wx := int((fpX >> 8) & 0xff)
				iwx := 256 - wx
				o0 := qx0 * 4
				o1 := qx1 * 4
				topR := int(qRow0[o0])*iwx + int(qRow0[o1])*wx
				botR := int(qRow1[o0])*iwx + int(qRow1[o1])*wx
				bgR := (topR*iwy + botR*wy + 32768) >> 16
				topG := int(qRow0[o0+1])*iwx + int(qRow0[o1+1])*wx
				botG := int(qRow1[o0+1])*iwx + int(qRow1[o1+1])*wx
				bgG := (topG*iwy + botG*wy + 32768) >> 16
				topB := int(qRow0[o0+2])*iwx + int(qRow0[o1+2])*wx
				botB := int(qRow1[o0+2])*iwx + int(qRow1[o1+2])*wx
				bgB := (topB*iwy + botB*wy + 32768) >> 16

				sr := (bgR*invA + fR + 128) >> 8
				sg := (bgG*invA + fG + 128) >> 8
				sb := (bgB*invA + fB + 128) >> 8
				if shInt > 0 {
					sr = (sr*ishInt + shBias + 128) >> 8
					sg = (sg*ishInt + shBias + 128) >> 8
					sb = (sb*ishInt + shBias + 128) >> 8
				}
				dstSpan[i], dstSpan[i+1], dstSpan[i+2], dstSpan[i+3] = uint8(sr), uint8(sg), uint8(sb), 255
				fpX += fpStepX
			}
		}
		for x := xIn1; x < area.Max.X; x++ {
			drawEdgePixel(x, y, fy, vy, fillC)
		}
	}
}

// boardRoundBlendSkip draws a rounded fill skipping an interior covered rect, using only upstream
// paint primitives so board_theme.go has zero fork-only symbol dependencies.
func (r *paint) boardRoundBlendSkip(b image.Rectangle, rad float64, c color.RGBA, alpha float64, covered image.Rectangle) {
	if b.Empty() || !(alpha > 0) {
		return
	}
	x0, y0, x1, y1 := rectF(b)
	rad = min(rad, float64(min(b.Dx(), b.Dy()))/2)
	corner := min(int(math.Ceil(rad))+1, b.Dx()/2)
	yMin := max(b.Min.Y, r.dst.Rect.Min.Y)
	yMax := min(b.Max.Y, r.dst.Rect.Max.Y)
	xLeftEnd := b.Min.X + corner
	xRightStart := b.Max.X - corner
	hasCovered := !covered.Empty()
	blendMid := func(y, lo, hi int) {
		if hasCovered && y >= covered.Min.Y && y < covered.Max.Y {
			if covered.Min.X > lo {
				r.blendSpan(y, lo, min(hi, covered.Min.X), c, alpha)
			}
			if covered.Max.X < hi {
				r.blendSpan(y, max(lo, covered.Max.X), hi, c, alpha)
			}
			return
		}
		r.blendSpan(y, lo, hi, c, alpha)
	}
	for y := yMin; y < yMax; y++ {
		py := float64(y) + 0.5
		if y < b.Min.Y+corner || y >= b.Max.Y-corner {
			for x := max(b.Min.X, r.dst.Rect.Min.X); x < min(xLeftEnd, r.dst.Rect.Max.X); x++ {
				if cov := clamp01(0.5 - rrDist(float64(x)+0.5, py, x0, y0, x1, y1, rad)); cov > 0 {
					r.blendAt(x, y, c, cov*alpha)
				}
			}
			blendMid(y, xLeftEnd, xRightStart)
			for x := max(xRightStart, r.dst.Rect.Min.X); x < min(b.Max.X, r.dst.Rect.Max.X); x++ {
				if cov := clamp01(0.5 - rrDist(float64(x)+0.5, py, x0, y0, x1, y1, rad)); cov > 0 {
					r.blendAt(x, y, c, cov*alpha)
				}
			}
			continue
		}
		blendMid(y, b.Min.X, b.Max.X)
	}
}

func parseBoardHexColor(s string) (color.RGBA, bool) {
	s = strings.TrimSpace(strings.TrimPrefix(s, "#"))
	if len(s) == 3 {
		s = string([]byte{s[0], s[0], s[1], s[1], s[2], s[2]})
	}
	if len(s) != 6 {
		return color.RGBA{}, false
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return color.RGBA{}, false
	}
	return color.RGBA{uint8(v >> 16), uint8(v >> 8), uint8(v), 255}, true
}

func boardDomainColor(entityID string, explicit string, th boardTheme) color.RGBA {
	if c, ok := parseBoardHexColor(explicit); ok {
		return c
	}
	if named := namedBoardColor(explicit); named.A > 0 {
		return named
	}
	dom, _, _ := strings.Cut(entityID, ".")
	switch dom {
	case "light":
		if !th.Dark {
			// High-contrast rich caramel-amber on light surfaces (>=3.2:1 vs light capsule tracks).
			return color.RGBA{138, 78, 0, 255}
		}
		return color.RGBA{255, 193, 7, 255}
	case "climate":
		return color.RGBA{255, 112, 67, 255}
	case "fan", "weather":
		return color.RGBA{56, 189, 248, 255}
	case "cover":
		return color.RGBA{139, 92, 246, 255}
	case "lock":
		return color.RGBA{52, 211, 153, 255}
	case "media_player":
		return color.RGBA{96, 165, 250, 255}
	case "switch", "input_boolean":
		return color.RGBA{34, 197, 94, 255}
	case "alarm_control_panel":
		return color.RGBA{239, 68, 68, 255}
	default:
		return th.Active
	}
}

func namedBoardColor(name string) color.RGBA {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "red":
		return color.RGBA{239, 68, 68, 255}
	case "orange", "deep-orange":
		return color.RGBA{249, 115, 22, 255}
	case "amber", "yellow":
		return color.RGBA{245, 158, 11, 255}
	case "green", "light-green":
		return color.RGBA{34, 197, 94, 255}
	case "teal", "cyan":
		return color.RGBA{20, 184, 166, 255}
	case "blue", "light-blue", "indigo":
		return color.RGBA{59, 130, 246, 255}
	case "purple", "deep-purple":
		return color.RGBA{168, 85, 247, 255}
	case "pink":
		return color.RGBA{236, 72, 153, 255}
	case "grey", "gray", "blue-grey":
		return color.RGBA{148, 163, 184, 255}
	}
	return color.RGBA{}
}
