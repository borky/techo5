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
	img         *image.RGBA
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
	seekBaseImg *image.RGBA
	seekBarRect image.Rectangle
	seekTop     int
}

func (d *Display) seekMoving() bool {
	d.mu.Lock()
	moving := d.seekF.moving
	d.mu.Unlock()
	return moving
}

func (g *gpuUIState) resetControls(dev interface{ ReleaseFXTexture(uint32) }) {
	c := &g.controls
	if c.img == nil && c.seekBaseImg == nil && g.texOwner[fxTexChrome] != fxOwnerControls {
		return
	}
	c.gen, c.key, c.img, c.colorZones, c.fanZones = 0, "", nil, nil, nil
	c.seekBaseKey, c.seekBaseImg = "", nil
	if dev != nil {
		g.releaseOwned(dev, fxTexChrome, fxOwnerControls)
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

// tryGPUControls accelerates interactive Light Color sheet dragging, Fan speed bar dragging, and
// Now Playing live seekbar scrubbing on the GPU at 60 fps.
func (d *Display) tryGPUControls(s scene, now time.Time) (time.Duration, bool) {
	if s.showDrawer || s.showSheet || gpuBaseBlocked(s) ||
		s.showCamera || s.showAlert || s.showCalendar || s.showDeck || s.showCast || s.showRadar ||
		s.showWeather || s.eq != nil || s.addonPage != nil || s.custom.name != "" {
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
	key := fmt.Sprintf("col|%s|%s|%v|%v|%v|%.0f|%.0f|%d|%d|%s|%s|%p|%v|%v|%v|%v|%v|%.1f|%dx%d|%v|%s|%v|%s|%v|%v",
		c.Entity, c.Name, c.Group, c.Kelvin, c.Colors, c.MinK, c.MaxK,
		s.drawn.Version, s.dashScroll, s.dashTiles, s.dashLayout, s.slideshow,
		pal.bg, pal.card, pal.text, pal.accent, pal.sub, pal.rad, r.w, r.h, r.faceKey(), screenLang(),
		s.muted, s.linkDown, s.addonListening, s.unlitMute)

	if cs.gen != gen || cs.key != key || cs.img == nil || cs.img.Rect != r.dst.Rect ||
		d.gpuUI.texOwner[fxTexChrome] != fxOwnerControls {
		if cs.img == nil || cs.img.Rect != r.dst.Rect {
			cs.img = image.NewRGBA(r.dst.Rect)
		}
		// Render static color sheet over the real drawn dashboard once without the 2 moving markers.
		staticColor := *c
		staticColor.NowK = 0
		staticColor.HasHue = false

		origDst := r.dst
		origPress := r.press
		r.dst = cs.img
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
		cs.top = brightestRGBAFast(cs.img)
		r.dst = origDst
		r.press = origPress

		if err := d.dev.SetFXTexture(fxTexChrome, cs.img, false, 0, 0); err != nil {
			slog.Warn("gpu ui: color sheet upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexChrome, fxOwnerControls)
		cs.gen = gen
		cs.key = key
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
	key := fmt.Sprintf("fan|%s|%s|%v|%d|%s|%s|%v|%d|%d|%d|%s|%s|%p|%v|%v|%v|%v|%v|%.1f|%dx%d|%v|%s|%v|%s|%v|%v",
		c.Entity, c.Name, c.On, pctInt, c.Preset, c.Direction, c.HasDirection, len(c.Presets),
		s.drawn.Version, s.dashScroll, s.dashTiles, s.dashLayout, s.slideshow,
		pal.bg, pal.card, pal.text, pal.accent, pal.sub, pal.rad, r.w, r.h, r.faceKey(), screenLang(),
		s.muted, s.linkDown, s.addonListening, s.unlitMute)

	if cs.gen != gen || cs.key != key || cs.img == nil || cs.img.Rect != r.dst.Rect ||
		d.gpuUI.texOwner[fxTexChrome] != fxOwnerControls {
		if cs.img == nil || cs.img.Rect != r.dst.Rect {
			cs.img = image.NewRGBA(r.dst.Rect)
		}
		origDst := r.dst
		origPress := r.press
		r.dst = cs.img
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
		cs.top = brightestRGBAFast(cs.img)
		r.dst = origDst
		r.press = origPress

		if err := d.dev.SetFXTexture(fxTexChrome, cs.img, false, 0, 0); err != nil {
			slog.Warn("gpu ui: fan sheet upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexChrome, fxOwnerControls)
		cs.gen = gen
		cs.key = key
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
	key := fmt.Sprintf("seek|%v|%s|%s|%s|%v|%v|%s|%s|%d|%d|%dx%d|%v|%v|%s|%v|%s|%v|%v",
		s.modernMusic, s.radio.Title, s.radio.Artist, s.radio.Now, s.radio.Logo,
		s.hasLyric, s.lyric.Line, s.lyric.Next,
		s.now.Truncate(time.Minute).Unix(), toSec,
		r.w, r.h, s.paused, r.faceKey(), screenLang(),
		s.muted, s.linkDown, s.addonListening, s.unlitMute)

	if cs.gen != gen || cs.seekBaseKey != key || cs.seekBaseImg == nil || cs.seekBaseImg.Rect != r.dst.Rect ||
		d.gpuUI.texOwner[fxTexChrome] != fxOwnerControls {
		if cs.seekBaseImg == nil || cs.seekBaseImg.Rect != r.dst.Rect {
			cs.seekBaseImg = image.NewRGBA(r.dst.Rect)
		}
		origDst := r.dst
		origPress := r.press
		origSz := sz
		origSz.view = s.musicSeek
		r.dst = cs.seekBaseImg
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
		cs.seekTop = brightestRGBAFast(cs.seekBaseImg)
		r.dst = origDst
		r.press = origPress

		if cs.seekBarRect.Empty() {
			return 0, false
		}
		if err := d.dev.SetFXTexture(fxTexChrome, cs.seekBaseImg, false, 0, 0); err != nil {
			slog.Warn("gpu ui: seekbar base upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexChrome, fxOwnerControls)
		cs.gen = gen
		cs.seekBaseKey = key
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
