//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
)

// Fork-only GPU interactive controls & seekbar accelerator (fxProgSheetDial, slot 10):
//   - Light Color sheet (s.dashColor != nil): caches the dimmed backdrop, card and both 640-column
//     pixel-by-pixel Kelvin + Hue gradient bands once in t0, drawing both live markers on GPU at
//     60 fps during finger drags.
//   - Fan Speed sheet (s.dashFan != nil && HasSpeed): caches the static fan card + track in t0 and
//     draws the live rounded accent speed fill on GPU at 60 fps.
//   - Now Playing live seekbar drag (s.nowPlaying && s.seek.shown): caches the static Now Playing
//     frame (blurred cover art + lyrics/text + transport buttons) in t0 and draws the live progress
//     fill + glowing circular thumb directly on GPU at 60 fps.

// fxSheetDialShader uniforms:
//
//	p[0] = (mode, ratio0, ratio1, knobRad)
//	       mode 0 = color sheet (up to 2 vertical marker bars on b0 / b1)
//	       mode 1 = horizontal rounded fill bar on b0 (+ optional circular knob when knobRad > 0)
//	p[1] = (b0x0, b0y0, b0x1, b0y1)   -- band 0 / track rect
//	p[2] = (b1x0, b1y0, b1x1, b1y1)   -- band 1 rect (color sheet hue band, unused if z <= x)
//	p[3] = (fillR, fillG, fillB, trackRad)
//	p[4] = (knobR, knobG, knobB, markerHalfW)
//	p[5] = (markerOutY, has0, has1, 0)
const fxSheetDialShader = `
float rrectCtrl(vec2 c, vec4 b, float rad) {
	vec2 hs = (b.zw - b.xy) * 0.5;
	float r = min(rad, min(hs.x, hs.y));
	vec2 q = abs(c - (b.xy + hs)) - (hs - vec2(r));
	return length(max(q, 0.0)) + min(max(q.x, q.y), 0.0) - r;
}

vec3 fx(vec2 c) {
	vec3 col = texture2D(t0, c / csize).rgb;
	float mode = p[0].x;
	if (mode < 0.5) {
		float hw = p[4].w;
		float outY = p[5].x;
		if (p[5].y >= 0.5) {
			vec4 b0 = p[1];
			float mx = clamp(b0.x + (b0.z - b0.x) * clamp(p[0].y, 0.0, 1.0), b0.x + hw, b0.z - hw);
			if (c.x >= mx - hw && c.x < mx + hw && c.y >= b0.y - outY && c.y < b0.w + outY) {
				col = p[3].rgb;
			}
		}
		if (p[5].z >= 0.5) {
			vec4 b1 = p[2];
			float mx = clamp(b1.x + (b1.z - b1.x) * clamp(p[0].z, 0.0, 1.0), b1.x + hw, b1.z - hw);
			if (c.x >= mx - hw && c.x < mx + hw && c.y >= b1.y - outY && c.y < b1.w + outY) {
				col = p[3].rgb;
			}
		}
		return col;
	}
	// Mode 1: horizontal rounded progress/speed fill bar + optional circular thumb.
	vec4 tr = p[1];
	float ratio = clamp(p[0].y, 0.0, 1.0);
	float fillX = tr.x + (tr.z - tr.x) * ratio;
	if (ratio > 0.001 && c.x >= tr.x - 1.0 && c.x <= fillX + 1.0 && c.y >= tr.y - 1.0 && c.y <= tr.w + 1.0) {
		float d = rrectCtrl(c, vec4(tr.x, tr.y, fillX, tr.w), p[3].w);
		col = mix(col, p[3].rgb, clamp(0.5 - d, 0.0, 1.0));
	}
	if (p[0].w > 0.5) {
		vec2 kc = vec2(fillX, (tr.y + tr.w) * 0.5);
		float d = length(c - kc) - p[0].w;
		col = mix(col, p[4].rgb, clamp(0.5 - d, 0.0, 1.0));
	}
	return col;
}
`

type gpuControlsState struct {
	gen         uint64
	key         string
	top         int
	kelvinRect  image.Rectangle
	hueRect     image.Rectangle
	colorZones  []colorZone
	colorCard   image.Rectangle
	portal      image.Rectangle
	fanTrack    image.Rectangle
	fanZones    []mediaZone
	fanCard     image.Rectangle
	seekBaseKey string
	seekBarRect image.Rectangle
	seekTop     int

	// GPU Thermostat sheet (s.dashClimate) cached card in hole-punched t4 over frosted t8/t3.
	climateGen   uint64
	climateKey   string
	climateZones []mediaZone
	climateCard  image.Rectangle
	climateTop   int
}

func (d *Display) seekMoving() bool {
	d.mu.Lock()
	moving := d.seekF.moving
	d.mu.Unlock()
	return moving
}

func (g *gpuUIState) resetControls(dev interface{ ReleaseFXTexture(uint32) }) {
	c := &g.controls
	hadClimate := c.climateGen != 0 || c.climateKey != "" || g.texOwner[fxSlotDrawer] == fxOwnerControls
	if c.gen == 0 && c.key == "" && c.seekBaseKey == "" && !hadClimate && g.texOwner[fxTexChrome] != fxOwnerControls {
		return
	}
	c.gen, c.key, c.colorZones, c.fanZones = 0, "", nil, nil
	c.seekBaseKey = ""
	c.climateGen, c.climateKey, c.climateZones, c.climateCard = 0, "", nil, image.Rectangle{}
	g.resetSheets(dev)
	if dev != nil {
		g.releaseOwned(dev, fxTexChrome, fxOwnerControls)
		if hadClimate {
			g.releaseOwned(dev, fxSlotDrawer, fxOwnerControls)
			if g.freeze.source == "dash" {
				g.resetBlur(dev)
				g.resetFreeze(dev)
			}
		}
	}
}

func (r *renderer) pressOnColorBand(s scene, cached []colorZone) bool {
	if !s.press.on {
		return true
	}
	r.zmu.Lock()
	zones := r.colorZones
	r.zmu.Unlock()
	if len(zones) == 0 {
		zones = cached
	}
	for _, z := range zones {
		if (z.kind == colorPartWhite || z.kind == colorPartHue) && s.press.at.In(z.r) {
			return true
		}
	}
	return false
}

func (r *renderer) pressOnFanSpeed(s scene, cached []mediaZone) bool {
	if !s.press.on {
		return true
	}
	r.zmu.Lock()
	zones := r.fanZones
	r.zmu.Unlock()
	if len(zones) == 0 {
		zones = cached
	}
	for _, z := range zones {
		if z.kind == fanPartSpeed && s.press.at.In(z.r) {
			return true
		}
	}
	return false
}

// tryGPUControls accelerates interactive Light Color sheet dragging, Fan speed bar dragging,
// Thermostat sheet controls (with frosted v2 Kawase Dashboard backdrop), and Now Playing live
// seekbar scrubbing on the GPU at 60 fps.
func (d *Display) tryGPUControls(s scene, now time.Time) (time.Duration, bool) {
	if s.showDrawer || s.showSheet || gpuTakeoverBlocked(s) || s.ytapp != nil ||
		s.showCamera || s.showAlert || s.showCalendar || s.showDeck || s.showCast || s.showRadar ||
		s.showWeather || s.eq != nil || s.addonPage != nil || s.custom.name != "" {
		d.gpuUI.resetControls(d.dev)
		return 0, false
	}
	if s.showDash && s.dashMode == config.DashboardDrawn && s.dashClimate != nil {
		return d.tryGPUClimateSheet(s)
	}
	if s.dashAlarm != nil {
		return d.tryGPUAlarmSheet(s)
	}
	if s.showDash && s.dashMode == config.DashboardDrawn && s.dashVacuum != nil {
		return d.tryGPUVacuumSheet(s)
	}
	if s.showDash && s.dashMode == config.DashboardDrawn && s.dashMedia != nil {
		return d.tryGPUMediaSheet(s, now)
	}
	if gpuOverlayActive(s) {
		d.gpuUI.resetControls(d.dev)
		return 0, false
	}
	if s.showDash && s.dashMode == config.DashboardDrawn && s.dashColor != nil {
		if !d.r.pressOnColorBand(s, d.gpuUI.controls.colorZones) {
			return 0, false
		}
		return d.tryGPUColorSheet(s)
	}
	if s.showDash && s.dashMode == config.DashboardDrawn && s.dashFan != nil && s.dashFan.now.HasSpeed {
		if !d.r.pressOnFanSpeed(s, d.gpuUI.controls.fanZones) {
			return 0, false
		}
		return d.tryGPUFanSheet(s)
	}
	if s.nowPlaying && s.musicSeek.shown && s.musicSeek.tappable() && s.musicPosition.Dur > 0 &&
		len(s.timers) == 0 && (!s.press.on || d.seekMoving()) {
		return d.tryGPUSeekbarDrag(s)
	}
	d.gpuUI.resetControls(d.dev)
	return 0, false
}

func (d *Display) tryGPUColorSheet(s scene) (time.Duration, bool) {
	c := s.dashColor
	if c == nil || (!c.Kelvin && !c.Colors) {
		return 0, false
	}
	gen := d.gpuUI.ensureSheetDialProgram(d.dev)
	if gen == 0 {
		return 0, false
	}

	r := d.r
	r.useFont()
	pal := r.palette(s.drawn.Theme)
	cs := &d.gpuUI.controls
	key := fmt.Sprintf("col|%s|%s|%v|%v|%v|%.0f|%.0f|%d|%d|%s|%s|%p|%v|%v|%v|%v|%v|%.1f|%dx%d|%v|%s|%v|%s|%v|%v|%v",
		c.Entity, c.Name, c.Group, c.Kelvin, c.Colors, c.MinK, c.MaxK,
		s.drawn.Version, s.dashScroll, s.dashTiles, s.dashLayout, s.slideshow,
		pal.bg, pal.card, pal.text, pal.accent, pal.sub, pal.rad, r.w, r.h, r.faceKey(), screenLang(),
		s.muted, s.linkDown, s.addonListening, s.unlitMute, s.micOffSaid())

	if cs.gen != gen || cs.key != key || d.gpuUI.texOwner[fxTexChrome] != fxOwnerControls {
		// Render static color sheet over the real drawn dashboard once without the 2 moving markers.
		staticColor := *c
		staticColor.NowK = 0
		staticColor.HasHue = false

		err := d.gpuUI.paintOwnedSurface(d.dev, fxTexChrome, fxOwnerControls, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.dashSlideshow = s.slideshow
			r.dashPage(s.drawn, s.dashScroll, dashAdjusting{}, r.dst.Rect, s.dashTiles, s.dashLayout)
			r.dashSlideshow = nil
			r.colorSheet(&staticColor, s.drawn.Theme)
			r.setPortalPill(image.Rectangle{})
			r.header(s)
			cs.portal = r.portalPillAt()

			r.zmu.Lock()
			cs.colorZones = append(cs.colorZones[:0], r.colorZones...)
			cs.colorCard = r.colorCard
			r.zmu.Unlock()
			cs.kelvinRect, cs.hueRect = image.Rectangle{}, image.Rectangle{}
			for _, z := range cs.colorZones {
				if z.kind == colorPartWhite {
					cs.kelvinRect = z.r
				} else if z.kind == colorPartHue {
					cs.hueRect = z.r
				}
			}
			cs.top = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: color sheet upload failed", "err", err)
			return 0, false
		}
		cs.gen = gen
		cs.key = key
		cs.seekBaseKey = ""
	}

	r.setColor(cs.colorZones, cs.colorCard)
	var ratio0, ratio1, has0, has1 float32
	if c.Kelvin && c.NowK > 0 && c.MaxK > c.MinK && !cs.kelvinRect.Empty() {
		ratio0 = float32((c.NowK - c.MinK) / (c.MaxK - c.MinK))
		has0 = 1
	}
	if c.Colors && c.HasHue && !cs.hueRect.Empty() {
		ratio1 = float32(c.NowHue / 360.0)
		has1 = 1
	}
	params := [][4]float32{
		{0, ratio0, ratio1, 0},
		{float32(cs.kelvinRect.Min.X), float32(cs.kelvinRect.Min.Y), float32(cs.kelvinRect.Max.X), float32(cs.kelvinRect.Max.Y)},
		{float32(cs.hueRect.Min.X), float32(cs.hueRect.Min.Y), float32(cs.hueRect.Max.X), float32(cs.hueRect.Max.Y)},
		{float32(pal.text.R) / 255, float32(pal.text.G) / 255, float32(pal.text.B) / 255, 0},
		{0, 0, 0, float32(r.s(3))},
		{float32(r.s(5)), has0, has1, 0},
	}
	if !d.dev.PresentFX(true, fxProgSheetDial, params, 1<<fxTexChrome, 0, 0, cs.top) {
		return 0, false
	}
	r.clearGPUOverlays(cs.portal, true)
	d.gpuUI.clearCanvasFresh()
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return time.Second, true
}

func (d *Display) tryGPUFanSheet(s scene) (time.Duration, bool) {
	v := s.dashFan
	if v == nil || !v.now.HasSpeed {
		return 0, false
	}
	gen := d.gpuUI.ensureSheetDialProgram(d.dev)
	if gen == 0 {
		return 0, false
	}

	r := d.r
	r.useFont()
	pal := r.palette(s.drawn.Theme)
	c := v.now
	pctInt := int(c.Percentage + 0.5)
	cs := &d.gpuUI.controls
	key := fmt.Sprintf("fan|%s|%s|%v|%d|%s|%s|%v|%d|%d|%d|%s|%s|%p|%v|%v|%v|%v|%v|%.1f|%dx%d|%v|%s|%v|%s|%v|%v|%v",
		c.Entity, c.Name, c.On, pctInt, c.Preset, c.Direction, c.HasDirection, len(c.Presets),
		s.drawn.Version, s.dashScroll, s.dashTiles, s.dashLayout, s.slideshow,
		pal.bg, pal.card, pal.text, pal.accent, pal.sub, pal.rad, r.w, r.h, r.faceKey(), screenLang(),
		s.muted, s.linkDown, s.addonListening, s.unlitMute, s.micOffSaid())

	if cs.gen != gen || cs.key != key || d.gpuUI.texOwner[fxTexChrome] != fxOwnerControls {
		err := d.gpuUI.paintOwnedSurface(d.dev, fxTexChrome, fxOwnerControls, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.dashSlideshow = s.slideshow
			r.dashPage(s.drawn, s.dashScroll, dashAdjusting{}, r.dst.Rect, s.dashTiles, s.dashLayout)
			r.dashSlideshow = nil
			r.fanSheet(v, s.drawn.Theme)
			r.setPortalPill(image.Rectangle{})
			r.header(s)
			cs.portal = r.portalPillAt()

			r.zmu.Lock()
			cs.fanZones = append(cs.fanZones[:0], r.fanZones...)
			cs.fanCard = r.fanCard
			r.zmu.Unlock()
			cs.fanTrack = image.Rectangle{}
			for _, z := range cs.fanZones {
				if z.kind == fanPartSpeed {
					cy := (z.r.Min.Y + z.r.Max.Y) / 2
					cs.fanTrack = image.Rect(z.r.Min.X, cy-r.s(7), z.r.Max.X, cy+r.s(7))
					// Repaint empty track behind GPU fill so moving down never leaves an old accent bar.
					track := lerp(pal.card, pal.text, 0.15)
					r.roundFill(cs.fanTrack, float64(cs.fanTrack.Dy())/2, track, track)
					break
				}
			}
			cs.top = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: fan sheet upload failed", "err", err)
			return 0, false
		}
		cs.gen = gen
		cs.key = key
		cs.seekBaseKey = ""
	}

	r.setFan(cs.fanZones, cs.fanCard)
	ratio := float32(min(max(c.Percentage/100.0, 0), 1))
	params := [][4]float32{
		{1, ratio, 0, 0},
		{float32(cs.fanTrack.Min.X), float32(cs.fanTrack.Min.Y), float32(cs.fanTrack.Max.X), float32(cs.fanTrack.Max.Y)},
		{0, 0, 0, 0},
		{float32(pal.accent.R) / 255, float32(pal.accent.G) / 255, float32(pal.accent.B) / 255, float32(cs.fanTrack.Dy()) * 0.5},
		{0, 0, 0, 0},
		{0, 0, 0, 0},
	}
	if !d.dev.PresentFX(true, fxProgSheetDial, params, 1<<fxTexChrome, 0, 0, cs.top) {
		return 0, false
	}
	r.clearGPUOverlays(cs.portal, true)
	d.gpuUI.clearCanvasFresh()
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return time.Second, true
}

// tryGPUSeekbarDrag accelerates active Now Playing seekbar scrubbing at 60 fps on the GPU,
// keeping the blurred album art and page text cached in t0 (rebuilt only when the displayed whole
// second changes) while drawing the moving progress fill and knob on GPU every frame.
func (d *Display) tryGPUSeekbarDrag(s scene) (time.Duration, bool) {
	gen := d.gpuUI.ensureSheetDialProgram(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	sz := r.seekBars.zone()
	if !sz.view.tappable() || sz.bar.Empty() ||
		sz.view.route != s.musicSeek.route || sz.view.id != s.musicSeek.id || s.musicSeek.dur <= 0 {
		return 0, false
	}
	toSec := int64(min(max(s.musicSeek.to, 0), s.musicSeek.dur) / time.Second)
	cs := &d.gpuUI.controls
	key := fmt.Sprintf("seek|%v|%v|%s|%s|%s|%v|%v|%s|%s|%d|%d|%dx%d|%v|%v|%s|%v|%s|%v|%v|%v",
		s.modernMusic, s.faved, s.radio.Title, s.radio.Artist, s.radio.Now, s.radio.Logo,
		s.hasLyric, s.lyric.Line, s.lyric.Next,
		s.now.Truncate(time.Minute).Unix(), toSec,
		r.w, r.h, s.paused, r.faceKey(), screenLang(),
		s.muted, s.linkDown, s.addonListening, s.unlitMute, s.micOffSaid())

	if cs.gen != gen || cs.seekBaseKey != key || d.gpuUI.texOwner[fxTexChrome] != fxOwnerControls {
		err := d.gpuUI.paintOwnedSurface(d.dev, fxTexChrome, fxOwnerControls, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			origSz := sz
			origSz.view = s.musicSeek
			r.dst = dst
			r.press.on = false
			// Draw the real page with the accurate whole-second elapsed label, but set route=seekNone
			// so seekBar skips drawing the CPU knob, then repaint the rounded track clean underneath.
			baseScene := s
			baseScene.musicSeek.route = seekNone
			baseScene.musicSeek.shown = true
			baseScene.musicSeek.to = time.Duration(toSec) * time.Second
			r.draw(baseScene)
			bar := origSz.bar
			trackCol := ember
			if s.modernMusic {
				trackCol = color.RGBA{32, 42, 54, 255}
			}
			r.roundRect(bar, bar.Dy()/2, trackCol)
			// Restore the live tappable seekbar hit box (r.draw cleared it because route was seekNone).
			r.seekBars.drew(origSz)
			r.seekBars.publish()
			cs.seekBarRect = bar
			cs.seekTop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			if cs.seekBarRect.Empty() {
				return 0, 0, false
			}
			return 0, 0, true
		})
		if err != nil || cs.seekBarRect.Empty() {
			if err != nil {
				slog.Warn("gpu ui: seekbar base upload failed", "err", err)
			}
			return 0, false
		}
		cs.gen = gen
		cs.seekBaseKey = key
		cs.key = ""
	}

	fillCol := amber
	if s.modernMusic {
		fillCol = color.RGBA{163, 226, 211, 255}
	}
	ratio := float32(min(max(float64(s.musicSeek.to)/float64(s.musicSeek.dur), 0), 1))
	bar := cs.seekBarRect
	params := [][4]float32{
		{1, ratio, 0, float32(r.s(11))},
		{float32(bar.Min.X), float32(bar.Min.Y), float32(bar.Max.X), float32(bar.Max.Y)},
		{0, 0, 0, 0},
		{float32(fillCol.R) / 255, float32(fillCol.G) / 255, float32(fillCol.B) / 255, float32(bar.Dy()) * 0.5},
		{float32(fillCol.R) / 255, float32(fillCol.G) / 255, float32(fillCol.B) / 255, 0},
		{0, 0, 0, 0},
	}
	if !d.dev.PresentFX(true, fxProgSheetDial, params, 1<<fxTexChrome, 0, 0, max(cs.seekTop, 224)) {
		return 0, false
	}
	d.gpuUI.clearCanvasFresh()
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return activeFrame, true
}

// tryGPUClimateSheet renders the Thermostat sheet card in hole-punched t4 over a frozen/frosted
// v2 Kawase snapshot of the live GPU Dashboard (t3 -> t7 -> t8), eliminating full Dashboard CPU
// redraws on rapid +/- temperature taps and supporting Mode B overlays.
func (d *Display) tryGPUClimateSheet(s scene) (time.Duration, bool) {
	v := s.dashClimate
	if v == nil || d.dev == nil || d.r == nil {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()

	snapKey, ok := d.snapshotLivePageToT3(gen, "dash")
	if !ok && s.drawn.Local != nil {
		snapKey, ok = d.snapshotLivePageToT3(gen, "board")
	}
	if !ok {
		return 0, false
	}

	// Pin the selected backdrop (t3/t7/t8) across climate sheet surface allocations until present completes.
	defer d.gpuUI.pinSlots((1 << fxSlotFrozen) | (1 << fxSlotBlurA) | (1 << fxSlotBlurB))()

	baseProg := fxProgLayerBase
	baseMode := fxBaseModeT3
	baseReads := uint32(1 << fxSlotFrozen)
	if d.gpuUI.prepareKawaseBlur(d.dev, "clim|"+snapKey, 4.0, 1<<fxSlotFrozen, r.w, r.h, 1.0) {
		baseProg = fxProgBlurBase
		baseReads = 1 << fxSlotBlurB
	}

	c := v.now
	pal := r.palette(s.drawn.Theme)
	sk := skin()
	pack := skinPackOf(sk)
	pressSig := ""
	if s.press.on {
		pressSig = fmt.Sprintf("P:%d,%d", s.press.at.X, s.press.at.Y)
	}
	var presetSig string
	for _, p := range c.Presets {
		presetSig += "|" + p + "=" + c.PresetWord(p)
	}
	if po := c.PresetOn(); po != "" {
		presetSig += "|on:" + po + "=" + c.PresetWord(po)
	}
	climateKey := fmt.Sprintf("clim|%s|%s|%s|%v|%.2f|%v|%.2f|%v|%.2f|%.2f|%q|%s|%s|%s|%d|%v|%v|%v|%s|%p|%s|%dx%d|%v|%s|%d",
		c.Entity, c.Name, c.State, c.HasCurrent, c.Current, c.HasTarget, c.Target,
		c.HasRange, c.Low, c.High, c.Modes, presetSig, c.Preset, v.lit, v.presetPage,
		s.drawn.Theme, pal, dark(), sk, pack, pressSig, r.w, r.h, r.faceKey(), screenLang(), r.textSize)

	cs := &d.gpuUI.controls
	if cs.climateGen != gen || cs.climateKey != climateKey || d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerControls {
		var ctop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotDrawer, fxOwnerControls, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press = s.press
			r.skipClimateScrim = true
			r.climateSheet(v, s.drawn.Theme)
			r.skipClimateScrim = false
			r.zmu.Lock()
			cs.climateZones = append(cs.climateZones[:0], r.climateZones...)
			cs.climateCard = r.climateCard
			r.zmu.Unlock()
			ctop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: climate sheet surface paint failed", "err", err)
			return 0, false
		}
		cs.climateGen = gen
		cs.climateKey = climateKey
		cs.climateTop = ctop
	}
	r.setClimate(cs.climateZones, cs.climateCard)

	if (baseReads&(1<<fxSlotBlurB)) != 0 && d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerBlur {
		return 0, false
	}
	if (baseReads&(1<<fxSlotFrozen)) != 0 && d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		return 0, false
	}

	cardQuads := [][12]float32{{
		0, 0, float32(r.w), float32(r.h),
		0, 0, float32(r.w), float32(r.h),
		0, 1, 0, 0,
	}}
	// Match climateSheet's alpha=150 scrim: remaining brightness = 1 - 150/255 ≈ 0.412.
	const scrimDim float32 = 1.0 - 150.0/255.0
	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseProg:     baseProg,
		baseMode:     baseMode,
		baseReads:    baseReads,
		dim0:         scrimDim,
		dim1:         scrimDim,
		set0Prog:     fxProgQuadT4,
		set0Reads:    1 << fxSlotDrawer,
		set0TexW:     r.w,
		set0TexH:     r.h,
		set0Quads:    cardQuads,
		baseTop:      max(d.gpuUI.freeze.top, cs.climateTop),
		portalPill:   image.Rectangle{},
		clearAlerts:  true,
		forceHeader:  s.headerShown(),
		preserveLive: true,
	})
	if !ok {
		return 0, false
	}
	next := 500 * time.Millisecond
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	if d.dev.LiftBusy() {
		next = min(next, fxLiftPace)
	}
	return next, true
}
