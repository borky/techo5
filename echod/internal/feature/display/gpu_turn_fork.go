//go:build !dot && !spot

package display

import (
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
}

func (g *gpuTurnState) reset() {
	g.baseOK = false
}

func cueGPUKeyOf(s scene, r *renderer) cueGPUKey {
	k := cueGPUKey{
		second: s.now.Unix(), cue: s.cue, heard: s.heard, reply: s.reply, failed: s.failed,
		linkDown: s.linkDown, skin: skin(), muted: s.muted, unlitMute: s.unlitMute,
		addonListening: s.addonListening, dark: dark(), redClock: s.redClockFace(),
		dash: s.showDash, dashSheet: s.dashSheetUp(), sheet: s.showSheet, drawer: s.showDrawer,
		weather: s.showWeather, cal: s.showCalendar, deck: s.showDeck, alert: s.showAlert,
		strip: s.strip, nowPlaying: s.nowPlaying, lcars: r.lcarsDrawn,
		notif: s.showNotification, remind: s.showReminder, announce: s.showAnnouncement,
		hasPopup: s.popup != nil, dashScroll: s.dashScroll, deckPage: s.deck.page,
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
