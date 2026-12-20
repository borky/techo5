//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"log/slog"
	"math"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
)

// Fork-only GPU voice-turn Cue light shader:
// Drives the top Cue band (listening 1.6 s sine breath, thinking 2.0 s traveling sweep, replying
// steady bar) at 60 fps directly over canvas_tex with ~0% CPU between base-page/caption updates.
// Rainbow turns stay on the CPU path so their multi-phase entry wave, growing frosted card and
// scrolling spoken reply animate accurately without double-drawing the perimeter glow.

// fxCueShader uniforms:
//
//	p[0] = (mode, tOff, bandTop, bandH)
//	       mode: 0=cue listening, 1=cue thinking, 2=cue replying
//	p[1] = (bandR, bandG, bandB, 0)
const fxCueShader = `
vec3 fx(vec2 c) {
	vec3 col = page(c);
	float mode = p[0].x;
	float t = since + p[0].y;
	float top = p[0].z;
	float bh = p[0].w;
	if (c.y >= top && c.y < top + bh) {
		vec3 bandCol = p[1].rgb;
		if (mode < 0.5) {
			// Listening: 1.6 s sine breath matching render_cue.go.
			float k = 0.6 + 0.4 * sin(6.2831853 * t / 1.6);
			return bandCol * k;
		}
		if (mode < 1.5) {
			// Thinking: 1/3-width sine pulse sweeping across every 2.0 s over a dim base.
			float seg = csize.x / 3.0;
			float x0 = (csize.x + seg) * fract(t / 2.0) - seg;
			vec3 outCol = bandCol * 0.3137;
			if (c.x >= x0 && c.x < x0 + seg) {
				float a = sin(3.14159265 * (c.x - x0) / seg);
				outCol = mix(outCol, bandCol, clamp(a, 0.0, 1.0));
			}
			return outCol;
		}
		return bandCol;
	}
	return col;
}
`

type cueGPUKey struct {
	second                                           int64
	cue, heard, reply, failed, linkDown, skin        string
	muted, unlitMute, addonListening, dark, redClock bool
	dash, dashSheet, sheet, drawer, weather, cal     bool
	deck, alert, strip, nowPlaying, lcars            bool
	notif, remind, announce, hasPopup                bool
	streaming, listening, updateActive, callOver     bool
	dashScroll, deckPage, w, h                       int
	drawnVersion                                     uint64
	addonID                                          string
	addonRev                                         uint64
}

type gpuTurnState struct {
	gen       uint64
	baseOK    bool
	baseKey   cueGPUKey
	canvasSeq uint64
	top       int

	// Full-screen voice-turn visualizer cache (EQ bars & Orb: t0 = static ground+text, t1 = 32x1 bands)
	visGen      uint64
	visKey      string
	visBGImg    *image.RGBA
	visBandsImg *image.RGBA
	visPortal   image.Rectangle
	visTop      int

	// Settled Rainbow perimeter aura cache (canvas_tex = settled frosted card without CPU glow)
	rbGen       uint64
	rbKey       string
	rbBaseOK    bool
	rbCanvasSeq uint64
	rbTop       int
}

func (g *gpuTurnState) reset() {
	g.baseOK = false
}

func (g *gpuUIState) resetTurnVis(dev interface{ ReleaseFXTexture(uint32) }) {
	t := &g.turn
	t.rbBaseOK = false
	if t.visBGImg == nil && t.visBandsImg == nil &&
		g.texOwner[fxTexChrome] != fxOwnerTurnVis && g.texOwner[fxTexList] != fxOwnerTurnVis {
		return
	}
	t.visGen, t.visKey, t.visBGImg, t.visBandsImg = 0, "", nil, nil
	if dev != nil {
		g.releaseOwned(dev, fxTexChrome, fxOwnerTurnVis)
		g.releaseOwned(dev, fxTexList, fxOwnerTurnVis)
	}
}

// fxTurnVisShader drives full-screen voice-turn visualizers and settled Rainbow perimeter glow:
//
//	p[0] = (mode, bandX0, bandY0, bandX1)
//	       mode 0 = 32-band segmented EQ bars + peak caps + reflection (t0=ground+text, t1=32x1 bands)
//	       mode 1 = glowing Orb with band-wavering ring (t0=ground+text, t1=32x1 bands)
//	       mode 2 = settled Rainbow perimeter aura over canvas_tex (drawn via FinishNoGlow)
//	p[1] = (bandY1, nightOrThinking, tOff, energy)
//	p[2] = (col0R, col0G, col0B, extra0)  -- ground (EQ), core (Orb), or bandWidth (Rainbow)
//	p[3] = (col1R, col1G, col1B, extra1)  -- glow (Orb)
const fxTurnVisShader = `
vec3 eqSegCol(float t, float night) {
	if (night >= 0.5) {
		return mix(vec3(110.0, 10.0, 10.0), vec3(255.0, 60.0, 40.0), t) / 255.0;
	}
	vec3 g = vec3(57.0, 211.0, 83.0) / 255.0;
	vec3 y = vec3(245.0, 213.0, 71.0) / 255.0;
	vec3 r = vec3(255.0, 77.0, 77.0) / 255.0;
	if (t < 0.65) {
		return mix(g, y, t / 0.65);
	}
	return mix(y, r, (t - 0.65) / 0.35);
}

vec3 fx(vec2 c) {
	float mode = p[0].x;
	if (mode < 0.5) {
		// Mode 0: 32-band x 18-segment EQ bars matching turn_draw.go:drawBars.
		vec3 col = texture2D(t0, c / csize).rgb;
		float x0 = p[0].y;
		float y0 = p[0].z;
		float x1 = p[0].w;
		float y1 = p[1].x;
		float sh = (y1 - y0) / 18.0;
		float reflH = sh * 2.4;
		if (c.x >= x0 && c.x < x1 && c.y >= y0 && c.y < y1 + reflH) {
			float bandX = (c.x - x0) / max(x1 - x0, 1.0) * 32.0;
			float ci = floor(bandX);
			float cellX = fract(bandX);
			if (cellX >= 0.11 && cellX <= 0.89) {
				vec4 b = texture2D(t1, vec2((ci + 0.5) / 32.0, 0.5));
				float lit = floor(b.r * 18.0 + 0.5);
				float pk = floor(b.g * 18.0 + 0.5);
				vec3 ground = p[2].rgb;
				if (c.y < y1) {
					float fy = (y1 - c.y) / sh;
					float k = floor(fy);
					float cellY = fract(fy);
					if (cellY >= 0.14 && cellY <= 0.86) {
						vec3 sc = eqSegCol(k / 17.0, p[1].y);
						if (k < lit) {
							col = sc;
						} else if (k == pk - 1.0 && pk > lit) {
							col = mix(sc, vec3(1.0), 0.35);
						} else {
							col = mix(ground, sc, 0.10);
						}
					}
				} else {
					float ry = (c.y - y1) / sh;
					float rk = floor(ry);
					float rcell = fract(ry);
					if (rk < 2.0 && rcell >= 0.14 && rcell <= 0.86) {
						vec3 sc = eqSegCol(rk / 17.0, p[1].y);
						float rf = rk < 0.5 ? 0.20 : 0.08;
						if (rk >= lit) {
							rf /= 3.0;
						}
						col = mix(ground, sc, rf);
					}
				}
			}
		}
		return col;
	}
	if (mode < 1.5) {
		// Mode 1: Voice Orb matching turn_visual.go:drawOrb.
		vec3 col = texture2D(t0, c / csize).rgb;
		float x0 = p[0].y;
		float y0 = p[0].z;
		float x1 = p[0].w;
		float y1 = p[1].x;
		vec2 center = vec2((x0 + x1) * 0.5, (y0 + y1) * 0.5);
		float bandH = max(y1 - y0, 1.0);
		float e = p[1].w;
		if (p[1].y >= 0.5) {
			e = 0.25 + 0.15 * sin((since + p[1].z) * 2.4);
		}
		float base = bandH * 0.26;
		float r0 = base * (0.75 + 0.6 * e);
		float reach = min(r0 * 3.0, bandH * 0.5 + base);
		vec2 dvec = c - center;
		float d = length(dvec);
		if (d <= reach) {
			float edge = r0;
			float q0 = d / max(r0, 1.0);
			if (q0 > 0.8 && q0 < 1.25 && d > 0.001) {
				float ang = atan(dvec.y, dvec.x);
				float u = (ang + 3.14159265) / 6.2831853;
				float bv = texture2D(t1, vec2(clamp(u, 0.0, 0.999), 0.5)).r;
				edge *= 1.0 + 0.12 * bv;
			}
			float q = d / max(edge, 1.0);
			vec3 coreCol = p[2].rgb;
			vec3 glowCol = p[3].rgb;
			if (q < 1.0) {
				col = mix(coreCol, glowCol, q * q);
			} else {
				float f = (q - 1.0) * 3.2;
				float a = clamp((0.55 + 0.35 * e) / (1.0 + f * f), 0.0, 1.0);
				col = mix(col, glowCol, a);
			}
		}
		return col;
	}
	// Mode 2: Settled Rainbow perimeter aura over canvas_tex (drawn without CPU glowEnd).
	vec3 col = page(c);
	float t = since + p[1].z;
	float thinking = p[1].y;
	float energy = p[1].w;
	float bw = max(p[2].x, 24.0) * (0.85 + 0.35 * energy);
	float dTop = c.y;
	float dBot = csize.y - c.y;
	float dLeft = c.x;
	float dRight = csize.x - c.x;
	float dEdge = thinking >= 0.5 ? min(dTop, dBot) : min(min(dTop, dBot), min(dLeft, dRight));
	if (dEdge < bw) {
		float fall = 1.0 - smoothstep(0.0, bw, dEdge);
		float glow = fall * fall * (0.62 + 0.28 * energy);
		vec2 rel = c - csize * 0.5;
		float ang = (abs(rel.x) + abs(rel.y) > 0.5) ? atan(rel.y, rel.x) : 0.0;
		float ph = ang * 1.5 - t * (thinking >= 0.5 ? 2.2 : 1.7);
		// Palette matching Rainbow's pinks, violets, blues and warm oranges.
		vec3 c0 = vec3(1.00, 0.34, 0.66);
		vec3 c1 = vec3(0.56, 0.36, 1.00);
		vec3 c2 = vec3(0.24, 0.70, 1.00);
		vec3 c3 = vec3(1.00, 0.62, 0.28);
		float s0 = 0.5 + 0.5 * sin(ph);
		float s1 = 0.5 + 0.5 * cos(ph * 0.85 + 1.2);
		vec3 aura = mix(mix(c0, c1, s0), mix(c2, c3, s0), s1);
		col = clamp(col + aura * glow * (1.0 - col * 0.35), 0.0, 1.0);
	}
	return col;
}
`

func cueGPUKeyOf(s scene, r *renderer) cueGPUKey {
	k := cueGPUKey{
		second: s.now.Unix(), cue: s.cue, heard: s.heard, reply: s.reply, failed: s.failed,
		linkDown: s.linkDown, skin: skin(), muted: s.muted, unlitMute: s.unlitMute,
		addonListening: s.addonListening, dark: dark(), redClock: s.redClockFace(),
		dash: s.showDash, dashSheet: s.dashSheetUp(), sheet: s.showSheet, drawer: s.showDrawer,
		weather: s.showWeather, cal: s.showCalendar, deck: s.showDeck, alert: s.showAlert,
		strip: s.strip, nowPlaying: s.nowPlaying, lcars: r.lcarsDrawn,
		notif: s.showNotification, remind: s.showReminder, announce: s.showAnnouncement,
		hasPopup: s.popup != nil, streaming: s.streaming, listening: s.listening,
		updateActive: s.updateActive, callOver: s.callOverPage(),
		dashScroll: s.dashScroll, deckPage: s.deck.page,
		drawnVersion: s.drawn.Version, w: r.w, h: r.h,
	}
	if s.addonPage != nil {
		k.addonID, k.addonRev = s.addonPage.id, s.addonPage.sc.Rev
	}
	return k
}

// gpuCueMovingPage reports whether the page underneath the cue band animates or receives live
// frames faster than once a second (weather art/forecast FX, photo crossfades, flip clock turns,
// cast, streamed dashboards or Tessera layouts), so tryGPUCueFX stays on the CPU path instead of
// caching canvas_tex for a whole second.
func gpuCueMovingPage(s scene, r *renderer, now time.Time) bool {
	if s.showCast || s.notifyPulse > 0 {
		return true
	}
	if s.showDash && s.dashMode != config.DashboardDrawn {
		return true
	}
	if s.artFx != fxNone && !s.artFx.calm() {
		return true
	}
	if s.showWeather && s.sky != fxNone && !s.sky.calm() {
		return true
	}
	if r != nil && r.flipBusy(now) {
		return true
	}
	if (s.slideshow != nil || s.slideshowScreensaver != nil) && home.Get().SlideshowTransitioning() {
		return true
	}
	return false
}

// tryGPUCueFX drives the top Cue light band (listening/thinking/replying) at 60 fps on the GPU
// between base-page/caption updates. When reuseCanvas is true, it skips both CPU drawing and the
// 4 MB canvas upload.
func (d *Display) tryGPUCueFX(s scene, now time.Time, reuseCanvas bool) (time.Duration, bool) {
	if d.dev == nil || d.r == nil || len(d.shots) > 0 || s.press.on || s.showVideo || s.showCamera ||
		s.showRadar || s.showVolume || s.volSlider.open || s.turnOver || s.failed != "" ||
		s.dashAdjust.entity != "" || rainbowHere(s) || (s.micOffSaid() && !s.redClockFace()) ||
		gpuCueMovingPage(s, d.r, now) {
		d.gpuUI.turn.reset()
		return 0, false
	}
	light, _ := cueOver(s)
	if !light || !cueLit(s.cue) || d.r.packOverViewFor(s) != nil {
		d.gpuUI.turn.reset()
		return 0, false
	}
	gen := d.gpuUI.ensureCueProgram(d.dev)
	if gen == 0 {
		return 0, false
	}

	key := cueGPUKeyOf(s, d.r)
	if reuseCanvas {
		if !d.gpuUI.turn.baseOK || d.gpuUI.turn.gen != gen || d.gpuUI.turn.baseKey != key ||
			d.dev.CanvasSeq() != d.gpuUI.turn.canvasSeq {
			return 0, false
		}
	}

	var mode float32
	switch s.cue {
	case "listening":
		mode = 0
	case "thinking":
		mode = 1
	default:
		mode = 2
	}

	bandCol := cueColor(s, amber)
	top := d.r.cueTop()
	bandH := d.r.s(cueBand)
	tOff := float32(math.Mod(float64(time.Since(s.since).Milliseconds())/1000.0, 600.0))
	if tOff < 0 {
		tOff = 0
	}

	params := [][4]float32{
		{mode, tOff, float32(top), float32(bandH)},
		{float32(bandCol.R) / 255, float32(bandCol.G) / 255, float32(bandCol.B) / 255, 0},
	}

	nextWait := now.Truncate(idleFrame).Add(idleFrame).Sub(now)
	if nextWait < 33*time.Millisecond {
		nextWait = 33 * time.Millisecond
	}

	everyMs := uint32(fxScrollStepMs) // 60 fps self-timed GPU frames
	untilMs := uint32(nextWait.Milliseconds()) + 120
	if mode == 2 {
		// Replying cue bar is steady: no self-timer needed.
		everyMs, untilMs = 0, 0
	}
	if !reuseCanvas {
		d.gpuUI.turn.top = max(brightestRGBAFast(d.r.dst), int(max(bandCol.R, max(bandCol.G, bandCol.B))))
	}
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}

	skipCanvas := reuseCanvas
	if !d.dev.PresentFX(skipCanvas, fxProgCue, params, 0, everyMs, untilMs, d.gpuUI.turn.top) {
		d.gpuUI.turn.reset()
		return 0, false
	}
	d.gpuUI.turn.gen = gen
	d.gpuUI.turn.baseOK = true
	d.gpuUI.turn.baseKey = key
	d.gpuUI.turn.canvasSeq = d.dev.CanvasSeq()
	d.gpuUI.markCanvasFresh(gen, d.dev.CanvasSeq(), false)
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return nextWait, true
}

// gpuCueAfterDraw uploads the freshly CPU-drawn cue base frame into canvas_tex and kicks off the
// 60 fps GPU band animation immediately.
func (d *Display) gpuCueAfterDraw(s scene, now time.Time) (time.Duration, bool) {
	return d.tryGPUCueFX(s, now, false)
}

func gpuTurnVisBlocked(s scene) bool {
	return !turnShown(s) || s.eq == nil || s.press.on || s.showVideo || s.showCamera ||
		s.showVolume || s.volSlider.open || s.showSheet || s.showDrawer || s.showAlert ||
		s.showNotification || s.showReminder || s.showAnnouncement || s.popup != nil ||
		s.updateActive || s.bt.Pairing || s.pin.open || s.setupAsking || s.showVideoAsk ||
		s.portal != nil || s.qrscan != nil || s.camtest != nil || s.showWifi || s.announceRecording ||
		s.streaming || s.listening || s.callOverPage() || s.addonPage != nil ||
		s.ytapp != nil || s.custom.name != "" || s.showCast || s.appsPop || s.photoHide != nil
}

// tryGPUTurnVis accelerates full-screen voice-turn EQ bars and Orb visualizers on the GPU using a
// cached ground+text texture (t0) and a tiny 128-byte 32x1 band texture (t1).
func (d *Display) tryGPUTurnVis(s scene, now time.Time) (time.Duration, bool) {
	if gpuTurnVisBlocked(s) {
		d.gpuUI.resetTurnVis(d.dev)
		return 0, false
	}
	if _, ok := turnPackEvery(s.eq.style); ok {
		d.gpuUI.resetTurnVis(d.dev)
		return 0, false
	}
	isBars := !s.eq.wave && (s.eq.style == "" || s.eq.style == "bars")
	isOrb := !s.eq.wave && s.eq.style == "orb"
	if !isBars && !isOrb {
		d.gpuUI.resetTurnVis(d.dev)
		return 0, false
	}
	gen := d.gpuUI.ensureTurnVisProgram(d.dev)
	if gen == 0 {
		d.gpuUI.turn.rbBaseOK = false
		return 0, false
	}

	r := d.r
	r.useFont()
	ground := turnGround(s)
	pct := 54
	if isOrb {
		pct = 58
	}
	top, bot, under, bottom, lines := r.eqLayout(s, pct)
	band := image.Rect(r.s(40), top, r.w-r.s(40), bot)

	ts := &d.gpuUI.turn
	bgKey := fmt.Sprintf("tv|%v|%s|%s|%s|%s|%.3f|%v|%v|%v|%v|%v|%s|%s|%v|%s|%d|%dx%d",
		isOrb, s.phase, s.heard, s.reply, s.failed, s.said, s.eq.night, ground, s.muted,
		s.unlitMute, s.addonListening, s.linkDown, skin(), r.faceKey(), screenLang(), r.textSize, r.w, r.h)
	if ts.visGen != gen || ts.visKey != bgKey || ts.visBGImg == nil || ts.visBGImg.Rect != r.dst.Rect ||
		d.gpuUI.texOwner[fxTexChrome] != fxOwnerTurnVis {
		if ts.visBGImg == nil || ts.visBGImg.Rect != r.dst.Rect {
			ts.visBGImg = image.NewRGBA(r.dst.Rect)
		}
		origDst := r.dst
		r.dst = ts.visBGImg
		fillCanvas(r.dst, ground)
		r.eqText(lines, bot+under, bottom)
		r.header(s)
		ts.visTop = brightestRGBAFast(ts.visBGImg)
		r.dst = origDst

		if err := d.dev.SetFXTexture(fxTexChrome, ts.visBGImg, false, 0, 0); err != nil {
			slog.Warn("gpu ui: turn bg upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexChrome, fxOwnerTurnVis)
		ts.visGen = gen
		ts.visKey = bgKey
	}

	// Pack 32 bands into a 32x1 RGBA texture (128 bytes total!).
	if ts.visBandsImg == nil || ts.visBandsImg.Rect != image.Rect(0, 0, eqBands, 1) {
		ts.visBandsImg = image.NewRGBA(image.Rect(0, 0, eqBands, 1))
	}
	for c := 0; c < eqBands; c++ {
		var lv, pk float64
		if c < len(s.eq.level) {
			lv = min(max(s.eq.level[c], 0), 1)
		}
		if c < len(s.eq.peak) {
			pk = min(max(s.eq.peak[c], 0), 1)
		}
		off := c * 4
		ts.visBandsImg.Pix[off] = uint8(lv*255 + 0.5)
		ts.visBandsImg.Pix[off+1] = uint8(pk*255 + 0.5)
		ts.visBandsImg.Pix[off+2] = 0
		ts.visBandsImg.Pix[off+3] = 255
	}
	if err := d.dev.SetFXTexture(fxTexList, ts.visBandsImg, false, 0, 0); err != nil {
		slog.Warn("gpu ui: turn bands upload failed", "err", err)
		return 0, false
	}
	d.gpuUI.claimSlot(fxTexList, fxOwnerTurnVis)

	var params [][4]float32
	var everyMs, untilMs uint32
	nextWait := eqFrame
	if isBars {
		var nightF float32
		if s.eq.night {
			nightF = 1
		}
		params = [][4]float32{
			{0, float32(band.Min.X), float32(band.Min.Y), float32(band.Max.X)},
			{float32(band.Max.Y), nightF, 0, 0},
			{float32(ground.R) / 255, float32(ground.G) / 255, float32(ground.B) / 255, 0},
			{0, 0, 0, 0},
		}
	} else {
		core, glow := orbColors(s.eq.phase, s.eq.night)
		e := turnEnergy(s.eq)
		var thinkingF float32
		tOff := float32(float64(now.UnixMilli()%100000) / 1000.0)
		if s.eq.phase == "thinking" {
			thinkingF = 1
			everyMs = fxScrollStepMs
			untilMs = 200
		}
		nextWait = waveFrame
		params = [][4]float32{
			{1, float32(band.Min.X), float32(band.Min.Y), float32(band.Max.X)},
			{float32(band.Max.Y), thinkingF, tOff, float32(e)},
			{float32(core.R) / 255, float32(core.G) / 255, float32(core.B) / 255, 0},
			{float32(glow.R) / 255, float32(glow.G) / 255, float32(glow.B) / 255, 0},
		}
	}
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	reads := uint32((1 << fxTexChrome) | (1 << fxTexList))
	if !d.dev.PresentFX(true, fxProgTurnVis, params, reads, everyMs, untilMs, max(ts.visTop, 245)) {
		return 0, false
	}
	r.clearGPUOverlays(r.portalPillAt(), true)
	d.gpuUI.clearCanvasFresh()
	d.clockDrawn = ""
	if s.phase == "lingering" && s.eq.quiet {
		return time.Until(now.Truncate(idleFrame).Add(idleFrame)), true
	}
	return nextWait, true
}

// tryGPURainbowSettled drives the Rainbow perimeter glow at 60 fps on the GPU ONLY once the entry
// wave has finished and the frosted card has settled (r.rainbow.Settled() == true). The base canvas
// is drawn once with FinishNoGlow (preventing double-glow) and includes s.said in its key so
// scrolling replies immediately refresh the card.
func (d *Display) tryGPURainbowSettled(s scene, now time.Time) (time.Duration, bool) {
	if !rainbowHere(s) || d.dev == nil || d.r == nil || len(d.shots) > 0 || s.press.on ||
		s.showVideo || s.showCamera || s.showRadar || s.showVolume || s.volSlider.open ||
		s.turnOver || s.failed != "" || s.dashAdjust.entity != "" ||
		gpuCueMovingPage(s, d.r, now) || d.r.packOverViewFor(s) != nil {
		d.gpuUI.turn.rbBaseOK = false
		return 0, false
	}
	light, _ := cueOver(s)
	if !light || !cueLit(s.cue) {
		d.gpuUI.turn.rbBaseOK = false
		return 0, false
	}
	r := d.r
	// Check ReadyForGPU BEFORE calling rainbowBegin so we never steal the first lit frame's
	// entry-wave capture (wasLit) when Rainbow is still entering or resizing its card.
	if !r.rainbow.ReadyForGPU() {
		d.gpuUI.turn.rbBaseOK = false
		return 0, false
	}
	r.rainbowBegin(s)
	if !r.rainbow.Settled() {
		d.gpuUI.turn.rbBaseOK = false
		return 0, false
	}
	gen := d.gpuUI.ensureTurnVisProgram(d.dev)
	if gen == 0 {
		d.gpuUI.turn.rbBaseOK = false
		return 0, false
	}

	ck := cueGPUKeyOf(s, r)
	rbKey := fmt.Sprintf("rb|%v|%.3f", ck, s.said)
	ts := &d.gpuUI.turn
	skipCanvas := ts.rbGen == gen && ts.rbBaseOK && ts.rbKey == rbKey && d.dev.CanvasSeq() == ts.rbCanvasSeq
	if !skipCanvas {
		r.skipRainbowGlow = true
		r.draw(s)
		r.skipRainbowGlow = false
		ts.rbTop = max(brightestRGBAFast(r.dst), 245)
	}

	var thinkingF float32
	if s.cue == "thinking" {
		thinkingF = 1
	}
	energy := float32(0.35)
	if s.cue == "listening" || s.cue == "replying" {
		energy = float32(turnEnergy(eqFor(s.cue, false, now)))
	}
	tOff := float32(math.Mod(float64(time.Since(s.since).Milliseconds())/1000.0, 600.0))
	if tOff < 0 {
		tOff = 0
	}
	params := [][4]float32{
		{2, 0, 0, 0},
		{0, thinkingF, tOff, energy},
		{float32(r.s(54)), 0, 0, 0},
		{0, 0, 0, 0},
	}

	nextWait := eqFrame
	if s.cue == "thinking" {
		nextWait = min(now.Truncate(idleFrame).Add(idleFrame).Sub(now), 250*time.Millisecond)
		if nextWait < 33*time.Millisecond {
			nextWait = 33 * time.Millisecond
		}
	}
	everyMs := uint32(fxScrollStepMs)
	untilMs := uint32(nextWait.Milliseconds()) + 80
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	if !d.dev.PresentFX(skipCanvas, fxProgTurnVis, params, 0, everyMs, untilMs, ts.rbTop) {
		ts.rbBaseOK = false
		return 0, false
	}
	ts.rbGen = gen
	ts.rbKey = rbKey
	ts.rbBaseOK = true
	ts.rbCanvasSeq = d.dev.CanvasSeq()
	d.gpuUI.markCanvasFresh(gen, d.dev.CanvasSeq(), false)
	return nextWait, true
}
