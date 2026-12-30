//go:build !dot && !spot

package display

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"math"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/lib/fonts"
	xdraw "golang.org/x/image/draw"
)

// Fork-only GPU media & weather accelerators:
//   1. Slideshow photo crossfades (fxProgCrossfade, slot 9): blends outgoing (t0) and incoming (t1)
//      photos with smoothstep easing + optional theme wash + cached premultiplied clock/caption
//      foreground (t2) at 60 fps with ~0% CPU.
//   2. Weather-art screensaver rain/snow/droplets: reuses fxProgPassthrough + fxProgWeatherItems at
//      30 fps over a static screensaver backdrop without CPU artWeather.
//   3. Weather Radar animation (fxProgCrossfade): caches the static alert polygons/pills/home ring/
//      town labels/Forecast button in t2, partial-uploads only the 60 px timestamp bar on frame
//      steps, and smoothly crossfades radar map frames (t0 -> t1) on the GPU.

// fxCrossfadeShader uniforms:
//
//	p[0] = (elapsed0, dur, washAlpha, hasOverlay)
//	p[1] = (washR, washG, washB, swapAB)
const fxCrossfadeShader = `
vec3 fx(vec2 c) {
	vec2 uv = c / csize;
	vec3 col;
	if (p[0].y > 0.001) {
		float t = clamp((since + p[0].x) / p[0].y, 0.0, 1.0);
		float k = t * t * (3.0 - 2.0 * t);
		vec3 a, b;
		if (p[1].w >= 0.5) {
			a = texture2D(t1, uv).rgb;
			b = texture2D(t0, uv).rgb;
		} else {
			a = texture2D(t0, uv).rgb;
			b = texture2D(t1, uv).rgb;
		}
		col = mix(a, b, k);
	} else {
		col = p[1].w >= 0.5 ? texture2D(t0, uv).rgb : texture2D(t1, uv).rgb;
	}
	if (p[0].z > 0.001) {
		col = mix(col, p[1].rgb, p[0].z);
	}
	if (p[0].w >= 0.5) {
		vec4 fg = texture2D(t2, uv);
		if (fg.a > 0.001) {
			col = clamp(fg.rgb + col * (1.0 - fg.a), 0.0, 1.0);
		}
	}
	return col;
}
`

type gpuMediaState struct {
	// Slideshow crossfade cache (foreground painted directly into hole-punched t2 memfd)
	slideGen             uint64
	slidePrevPtr         *image.RGBA
	slidePrevArt         uint64
	slideCurPtr          *image.RGBA
	slideCurArt          uint64
	slideFGKey           string
	slideFGKeyBase       string
	stripMarqueeGen      uint64
	stripMarqueeKey      string
	slideFGArtGen        uint64
	slideFGUsedOver      bool
	slideFGRev           uint64
	slideFGPort          image.Rectangle
	slideFGHits          clockPageHits
	slideBGTop           int
	slideFGTop           int
	slideTop             int
	slideArtKey          string
	slideArtGen          uint64
	slideArtRev          uint64
	slideStaticKey       string
	slideStaticDrawerKey string
	slideStaticSeq       uint64
	slideStaticMin       time.Time
	slideStaticPerMinute bool

	// Screensaver weather-art cache
	saverGen       uint64
	saverKey       string
	saverBaseOK    bool
	saverCanvasSeq uint64
	saverTop       int

	// Radar loop cache (overlays & scaled frames painted directly into hole-punched/warm memfds)
	radarProgTried uint64
	radarProgOK    bool
	radarGen       uint64
	radarOvSurfGen uint64
	radarMapKey    string
	radarPressBtn  bool
	radarGroundPtr *image.RGBA
	radarLayered   bool
	radarFrameIdx  int
	radarFrameAt   time.Time
	radarClockMin  time.Time
	radarSwap      bool
	radarHasFrame  bool
	radarOvTop     int
	radarLastAt    time.Time
}

// fxProgRadar (V2+ slot 30) composites static 1:1 ground+clouds (t0), linearly-filtered ping-pong
// premultiplied rain layers (t1, t3), and static UI overlays (t2) with zero fragment branches.
const fxProgRadar uint32 = 30

// fxRadarShader uniforms:
//
//	p[0] = (elapsed0, dur, swapAB, 0)
const fxRadarShader = `
vec3 fx(vec2 c) {
	vec2 uv = c / csize;
	float t = p[0].y > 0.001 ? clamp((since + p[0].x) / p[0].y, 0.0, 1.0) : 1.0;
	float k = t * t * (3.0 - 2.0 * t);
	float w = mix(k, 1.0 - k, p[0].z);
	vec3 col = texture2D(t0, uv).rgb;
	vec4 rain = mix(texture2D(t1, uv), texture2D(t3, uv), w);
	col = clamp(rain.rgb + col * (1.0 - rain.a), 0.0, 1.0);
	vec4 ov = texture2D(t2, uv);
	return clamp(ov.rgb + col * (1.0 - ov.a), 0.0, 1.0);
}
`

func (g *gpuUIState) ensureRadarProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	capper, ok := any(dev).(interface{ GPUCaps() gpu.Caps })
	if !ok || capper.GPUCaps().MaxPrograms <= fxProgRadar {
		return 0
	}
	if g.media.radarProgTried == gen {
		if g.media.radarProgOK {
			return gen
		}
		return 0
	}
	g.media.radarProgTried = gen
	if err := dev.SetFXProgram(fxProgRadar, gpu.FXPresent, fxRadarShader); err != nil {
		slog.Warn("gpu ui: radar layered shader failed; using crossfade", "err", err)
		return 0
	}
	g.media.radarProgOK = true
	return gen
}

func (m *gpuMediaState) clearSlideFG() {
	m.slideFGKey, m.slideFGKeyBase, m.slideFGArtGen, m.slideFGUsedOver, m.slideFGRev = "", "", 0, false, 0
	m.slideFGHits = clockPageHits{}
	m.slideFGPort = image.Rectangle{}
	m.slideFGTop = 0
}

func (m *gpuMediaState) clearSlideStatic() {
	m.slideStaticKey, m.slideStaticDrawerKey = "", ""
	m.slideStaticSeq, m.slideStaticMin, m.slideStaticPerMinute = 0, time.Time{}, false
}

func (g *gpuUIState) resetMedia(dev interface{ ReleaseFXTexture(uint32) }) {
	m := &g.media
	m.saverBaseOK = false
	if m.slideGen == 0 && m.slideFGKey == "" && m.radarGen == 0 && m.radarMapKey == "" &&
		g.texOwner[fxTexChrome] != fxOwnerMedia &&
		g.texOwner[fxTexList] != fxOwnerMedia &&
		g.texOwner[fxSlotFrozen] != fxOwnerMedia &&
		g.texOwner[fxTexOverlay] != fxOwnerMedia {
		return
	}
	m.slideGen, m.slidePrevPtr, m.slidePrevArt, m.slideCurPtr, m.slideCurArt = 0, nil, 0, nil, 0
	m.clearSlideFG()
	m.slideBGTop, m.slideTop = 0, 0
	m.slideArtKey, m.slideArtGen, m.slideArtRev = "", 0, 0
	m.clearSlideStatic()
	g.clearLastLive("slide_static")
	m.radarGen, m.radarOvSurfGen, m.radarMapKey, m.radarPressBtn, m.radarHasFrame = 0, 0, "", false, false
	m.radarGroundPtr, m.radarLayered = nil, false
	m.radarFrameIdx = -1
	m.radarFrameAt = time.Time{}
	m.radarClockMin = time.Time{}
	m.radarSwap = false
	if dev != nil {
		g.releaseOwned(dev, fxTexChrome, fxOwnerMedia)
		g.releaseOwned(dev, fxTexList, fxOwnerMedia)
		g.releaseOwned(dev, fxSlotFrozen, fxOwnerMedia)
		g.releaseOwned(dev, fxTexOverlay, fxOwnerMedia)
	}
}

// stripMarqueeKey captures only the inputs that affect whether musicStrip text overflows into a
// sliding marquee (omitting clock minute, countdown steps, weather-art generation, and press state
// so long music-strip titles never trigger throwaway GPU paints/uploads before yielding to CPU).
func stripMarqueeKey(s scene, r *renderer) string {
	rd := s.radio
	h := newFNV64()
	h.str("stmq")
	h.bool(s.strip)
	h.bool(s.paused)
	h.bool(s.libraryWord != "")
	h.bool(s.appsPop)
	h.str(rd.Title)
	h.str(rd.Artist)
	h.str(rd.Now)
	h.str(rd.Chosen)
	h.u64(uint64(r.w))
	h.u64(uint64(r.h))
	h.str(r.font)
	h.u64(r.fontGen)
	h.u64(uint64(r.textSize))
	h.str(screenLang())
	return fmt.Sprintf("stmq|%x", h.h)
}

// tryGPUSlideshowCrossfade drives photo-to-photo crossfades on Background and Screensaver clocks
// at 60 fps on the GPU, uploading each photo once instead of blending 4 MB on CPU per frame.
func (d *Display) tryGPUSlideshowCrossfade(s scene, now time.Time) (time.Duration, bool) {
	if (s.slideshow == nil && s.slideshowScreensaver == nil) || s.press.on || s.nowPlaying ||
		s.showDrawer || s.showSheet || s.showDash || s.showWeather || s.showCalendar ||
		s.showDeck || s.showCamera || s.showAlert || s.showCast || s.showRadar || s.eq != nil ||
		s.addonPage != nil || s.addonFace != nil || s.custom.name != "" || s.sunrise > 0 ||
		gpuBaseBlocked(s) || (s.artFx != fxNone && !s.artFx.calm()) {
		return 0, false
	}
	if p := skinPack(); p != nil && p.Card.Blur > 0 {
		return 0, false
	}
	prev, cur, elapsed, dur, ok := home.Get().SlideshowPair()
	if !ok || dur <= 0 || elapsed >= dur {
		return 0, false
	}
	r := d.r
	if prev.Rect.Size() != r.dst.Rect.Size() || cur.Rect.Size() != r.dst.Rect.Size() {
		return 0, false
	}
	gen := d.gpuUI.ensureCrossfadeProgram(d.dev)
	if gen == 0 {
		return 0, false
	}

	m := &d.gpuUI.media
	var stripMarqKey string
	if s.strip {
		r.useFont()
		stripMarqKey = stripMarqueeKey(s, r)
		if m.stripMarqueeGen == gen && m.stripMarqueeKey == stripMarqKey {
			d.gpuUI.clearLastLive("slide_static")
			return 0, false
		}
	}
	// Slideshow and Radar share fxOwnerMedia on t0/t1/t2 (plus t3 for layered radar);
	// invalidate Radar cache and release warm t3 rain texture immediately on switch.
	if m.radarGen != 0 || m.radarHasFrame || m.radarMapKey != "" || m.radarGroundPtr != nil || m.radarLayered ||
		d.gpuUI.texOwner[fxSlotFrozen] == fxOwnerMedia {
		m.radarGen, m.radarOvSurfGen, m.radarMapKey, m.radarPressBtn, m.radarHasFrame = 0, 0, "", false, false
		m.radarGroundPtr, m.radarLayered = nil, false
		m.radarFrameIdx = -1
		m.radarFrameAt = time.Time{}
		m.radarClockMin = time.Time{}
		m.radarSwap = false
		m.radarLastAt = time.Time{}
		d.gpuUI.releaseOwned(d.dev, fxSlotFrozen, fxOwnerMedia)
	}
	prevArt, _ := artVersion(prev)
	curArt, _ := artVersion(cur)
	// Upload outgoing (t0) and incoming (t1) photos once per transition pair via hole-punched memfd
	// so static slideshow photos do not retain ~8 MB of staging RAM on Show 8.
	if m.slideGen != gen || m.slidePrevPtr != prev || m.slidePrevArt != prevArt || d.gpuUI.texOwner[fxTexChrome] != fxOwnerMedia {
		err := d.gpuUI.paintOwnedSurface(d.dev, fxTexChrome, fxOwnerMedia, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			copyRectRows(dst, prev, r.dst.Rect.Min.X, r.dst.Rect.Max.X, r.dst.Rect.Min.Y, r.dst.Rect.Max.Y)
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: slideshow prev upload failed", "err", err)
			return 0, false
		}
		m.slidePrevPtr = prev
		m.slidePrevArt = prevArt
		m.slideArtKey, m.slideArtGen = "", 0
	}
	if m.slideGen != gen || m.slideCurPtr != cur || m.slideCurArt != curArt || d.gpuUI.texOwner[fxTexList] != fxOwnerMedia {
		err := d.gpuUI.paintOwnedSurface(d.dev, fxTexList, fxOwnerMedia, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			copyRectRows(dst, cur, r.dst.Rect.Min.X, r.dst.Rect.Max.X, r.dst.Rect.Min.Y, r.dst.Rect.Max.Y)
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: slideshow cur upload failed", "err", err)
			return 0, false
		}
		m.slideCurPtr = cur
		m.slideCurArt = curArt
	}

	// Determine wash and whether a foreground overlay is needed.
	washAlpha := float32(slideshowWash) / 255.0
	if s.slideshowScreensaver != nil && s.slideshowOverlay == config.SlideshowOverlayOff {
		washAlpha = 0
	}
	fgCountdown := 0
	if s.saverCountdown {
		fgCountdown = int(min(max(s.saverDone, 0), 1)*200 + 0.5)
	}
	fgKey := fmt.Sprintf("slfg|%p|%s|%v|%v|%v|%v|%s|%d|%v|%d|%v|%v|%s|%p|%p|%v|%v|%v|%v|%s|%v|%v|%v|%dx%d",
		cur, clockFrameKey(s), s.slideshowOverlay, s.slideshowClockAt, s.saverWeather,
		s.slideshowCaptions, s.slideshowCollageTitle, s.photoWordsShort, s.saverCountdown, fgCountdown,
		s.appsPop, s.strip, stripMarqKey, s.radio.Thumb, s.radio.Art, s.spoken,
		s.muted, s.unlitMute, s.micOffSaid(), s.linkDown, s.addonListening, walnut, cream, r.w, r.h)
	if m.slideGen != gen || m.slideFGKey != fgKey || d.gpuUI.texOwner[fxTexOverlay] != fxOwnerMedia {
		var fgTop int
		var fgPort image.Rectangle
		var hasMarquee bool
		err := d.gpuUI.paintOwnedSurface(d.dev, fxTexOverlay, fxOwnerMedia, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			fgScene := s
			if fgScene.slideshowScreensaver != nil {
				fgScene.slideshowScreensaver = cur
			} else {
				fgScene.slideshow = cur
			}
			origDst := r.dst
			r.dst = dst
			r.transparentGround = true
			r.wordsFade = wordsFade{}
			r.draw(fgScene)
			r.wordsFade = wordsFade{}
			hasMarquee = r.marq.next > 0
			r.marq.next = 0
			r.transparentGround = false
			fgPort = r.portalPillAt()
			fgTop = brightestRGBAFast(dst)
			r.dst = origDst
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: slideshow overlay upload failed", "err", err)
			return 0, false
		}
		if hasMarquee {
			if s.strip {
				m.stripMarqueeGen, m.stripMarqueeKey = gen, stripMarqKey
			}
			m.slideFGKey, m.slideFGKeyBase, m.slideFGRev = "", "", 0
			d.gpuUI.clearLastLive("slide_static")
			return 0, false
		}
		if s.strip {
			m.stripMarqueeGen, m.stripMarqueeKey = 0, ""
		}
		m.clearSlideFG()
		m.slideFGKey = fgKey
		m.slideFGPort = fgPort
		m.slideTop = max(brightestRGBAFast(prev), brightestRGBAFast(cur), fgTop)
	}
	m.slideGen = gen
	m.slideArtKey, m.slideArtGen, m.slideArtRev = "", 0, 0
	m.clearSlideStatic()
	d.gpuUI.clearLastLive("slide_static")

	rem := dur - elapsed
	nextWait := min(rem+20*time.Millisecond, now.Truncate(idleFrame).Add(idleFrame).Sub(now))
	if nextWait < 16*time.Millisecond {
		nextWait = 16 * time.Millisecond
	}
	everyMs := uint32(fxScrollStepMs)
	untilMs := uint32(nextWait.Milliseconds()) + 80
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	washCol := walnut
	if !dark() {
		washCol = cream
	}
	params := [][4]float32{
		{float32(elapsed.Seconds()), float32(dur.Seconds()), washAlpha, 1},
		{float32(washCol.R) / 255, float32(washCol.G) / 255, float32(washCol.B) / 255, 0},
	}
	reads := uint32((1 << fxTexChrome) | (1 << fxTexList) | (1 << fxTexOverlay))
	if !d.dev.PresentFX(true, fxProgCrossfade, params, reads, everyMs, untilMs, m.slideTop) {
		return 0, false
	}
	r.clearGPUOverlays(m.slideFGPort, false)
	d.gpuUI.clearCanvasFresh()
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return nextWait, true
}

// styleShowsSeconds reports whether st visibly advances every second (analog second hand,
// binary clock seconds) so static photo clocks keep second-precision keys and 1 s pacing.
func styleShowsSeconds(st string) bool {
	return st == styleAnalog || st == styleBinary
}

// photoIdleStep is the idle wakeup ceiling for settled minute-only photo clocks and single-frame
// radar (matching tryGPUGlowClock's 4 s cap so popupTick/idleDimTick/awayTick stay responsive
// without re-presenting every second).
const photoIdleStep = 4 * time.Second

// slideStaticBackdropKey uniquely identifies the settled photo/weather/clock backdrop behind
// an opening Drawer so theme, art version, weather FX, caption, or bar changes never freeze a stale frame.
func slideStaticKeyCore(s scene, r *renderer, cur *image.RGBA, artPart string) string {
	return fmt.Sprintf("%s|%p|%s|%d|%v|%v|%v|%v|%s|%v|%v|%v",
		underKey(s, r.dst.Rect), cur, artPart, s.artFx,
		s.slideshowOverlay, s.slideshowClockAt, s.saverWeather,
		s.slideshowCaptions, s.slideshowCollageTitle,
		s.callButton, s.strip, r.lookKey())
}

func slideStaticBackdropKey(s scene, r *renderer) string {
	cur := s.slideshow
	if s.slideshowScreensaver != nil {
		cur = s.slideshowScreensaver
	}
	artGen, _ := artVersion(cur)
	return slideStaticKeyCore(s, r, cur, fmt.Sprintf("%d", artGen))
}

// slideStaticDrawerKey identifies the photo/weather-art backdrop behind an open Drawer: for
// Weather Art (isArt) it keys on weather.Condition + artFx instead of every 10 s artGen cloud
// drift so an open blurred/dimmed Drawer stays 100% GPU without 380 ms CPU fallbacks mid-tap.
func slideStaticDrawerKey(s scene, r *renderer) string {
	cur := s.slideshow
	if s.slideshowScreensaver != nil {
		cur = s.slideshowScreensaver
	}
	if _, isArt := artVersion(cur); isArt {
		return slideStaticKeyCore(s, r, cur, "art:"+s.weather.Condition)
	}
	return slideStaticBackdropKey(s, r)
}

// copyWashBrightest copies src into dst in a single streaming pass, optionally applying the exact
// 256-entry LUT wash of washOver(dst, dst.Rect, wash), and returns the brightest RGB channel.
// Cuts full-panel 1280x800 memory traffic from 3 passes (20 MB) to 1 pass (8 MB) with exact parity.
func copyWashBrightest(dst, src *image.RGBA, wash color.Color) int {
	w := min(dst.Rect.Dx(), src.Rect.Dx())
	h := min(dst.Rect.Dy(), src.Rect.Dy())
	if w <= 0 || h <= 0 {
		return 0
	}
	var sa uint32
	var sr, sg, sb uint32
	if wash != nil {
		sr, sg, sb, sa = wash.RGBA()
	}
	var top byte
	n := w * 4
	sx0, sy0 := src.Rect.Min.X, src.Rect.Min.Y
	dx0, dy0 := dst.Rect.Min.X, dst.Rect.Min.Y
	if sa == 0 {
		for y := 0; y < h; y++ {
			soff := src.PixOffset(sx0, sy0+y)
			doff := dst.PixOffset(dx0, dy0+y)
			sp := src.Pix[soff : soff+n : soff+n]
			dp := dst.Pix[doff : doff+n : doff+n]
			copy(dp, sp)
			if top < 255 {
				for i := 0; i+2 < len(dp); i += 4 {
					if dp[i] > top {
						top = dp[i]
					}
					if dp[i+1] > top {
						top = dp[i+1]
					}
					if dp[i+2] > top {
						top = dp[i+2]
					}
				}
			}
		}
		return int(top)
	}
	if sa == 0xffff {
		r8, g8, b8 := byte(sr>>8), byte(sg>>8), byte(sb>>8)
		for y := 0; y < h; y++ {
			doff := dst.PixOffset(dx0, dy0+y)
			dp := dst.Pix[doff : doff+n : doff+n]
			for i := 0; i+3 < len(dp); i += 4 {
				dp[i], dp[i+1], dp[i+2], dp[i+3] = r8, g8, b8, 255
			}
		}
		return int(max(r8, max(g8, b8)))
	}
	const m = 1<<16 - 1
	a := (m - sa) * 0x101
	var lut [4][256]uint8
	for v := uint32(0); v < 256; v++ {
		lut[0][v] = uint8((v*a/m + sr) >> 8)
		lut[1][v] = uint8((v*a/m + sg) >> 8)
		lut[2][v] = uint8((v*a/m + sb) >> 8)
		lut[3][v] = uint8((v*a/m + sa) >> 8)
	}
	for y := 0; y < h; y++ {
		soff := src.PixOffset(sx0, sy0+y)
		doff := dst.PixOffset(dx0, dy0+y)
		sp := src.Pix[soff : soff+n : soff+n]
		dp := dst.Pix[doff : doff+n : doff+n]
		for i := 0; i+3 < len(dp); i += 4 {
			r0 := lut[0][sp[i]]
			g0 := lut[1][sp[i+1]]
			b0 := lut[2][sp[i+2]]
			dp[i] = r0
			dp[i+1] = g0
			dp[i+2] = b0
			dp[i+3] = lut[3][sp[i+3]]
			if r0 > top {
				top = r0
			}
			if g0 > top {
				top = g0
			}
			if b0 > top {
				top = b0
			}
		}
	}
	return int(top)
}

// slideStaticFGPressSig returns a discrete press signature ONLY when a finger press actually
// changes the foreground texture on a Background photo clock (Call button or Music strip buttons).
// Off-button touches, edge swipes, finger jitter, and Photo Screensavers return "" (0 repaints).
func slideStaticFGPressSig(s scene, r *renderer) string {
	if !s.press.on || s.slideshowScreensaver != nil || s.slideshow == nil {
		return ""
	}
	at := s.press.at
	if s.callButton && at.In(r.callButtonRect().Inset(-r.s(12))) {
		return "|P:call"
	}
	if s.strip && at.In(r.stripRect()) {
		back, play, next, closeX := r.stripButtons(s.libraryWord != "")
		reach := -r.s(pressReach)
		switch {
		case at.In(back.Inset(reach)):
			return "|P:st:back"
		case at.In(play.Inset(reach)):
			return "|P:st:play"
		case at.In(next.Inset(reach)):
			return "|P:st:next"
		case s.libraryWord != "" && at.In(r.stripLibrary().Inset(reach)):
			return "|P:st:lib"
		case at.In(r.stripVolume().Inset(reach)):
			return "|P:st:vol"
		case at.In(closeX.Inset(reach)):
			return "|P:st:close"
		}
	}
	return ""
}

// slideStaticClockPressRect returns the clock tap-target highlight rect for pressClock(s) so
// Background photo clock presses render as a zero-upload GPU SDF quad instead of repainting t1.
func slideStaticClockPressRect(s scene, r *renderer) image.Rectangle {
	if !s.press.on || s.slideshowScreensaver != nil || s.slideshow == nil {
		return image.Rectangle{}
	}
	at := s.press.at
	if s.strip && at.In(r.stripRect()) || s.callButton && at.In(r.callButtonRect().Inset(-r.s(12))) {
		return image.Rectangle{}
	}
	var b image.Rectangle
	switch {
	case r.badgeTapped(at):
		b = r.alertBadgeAt().Inset(-r.s(10))
	case r.weatherTapped(at):
		r.weatherMu.Lock()
		b = r.tempAt
		if !r.weatherAt.Empty() && at.In(r.weatherAt) {
			b = r.weatherAt
		}
		r.weatherMu.Unlock()
	case r.timersTapped(at):
		r.weatherMu.Lock()
		b = r.timersAt
		r.weatherMu.Unlock()
	case !calendarsShown():
	case r.dateTapped(at):
		r.weatherMu.Lock()
		b = r.dateAt
		r.weatherMu.Unlock()
	case r.nextCardAtPoint(at):
		r.weatherMu.Lock()
		b = r.nextCardAt
		r.weatherMu.Unlock()
	case r.nextTapped(at):
		r.weatherMu.Lock()
		b = r.nextAt
		r.weatherMu.Unlock()
	}
	if b.Empty() && s.musicAway && playingWord(s) != "" && at.In(r.playingButton()) && at.Y >= topEdge {
		b = r.playingButton()
	}
	return b
}

// tryGPUSlideshowStatic keeps settled Background photo clocks and Photo Screensavers on the GPU
// after crossfade completes, uploading each washed photo once into t0 and repainting only the
// transparent clock/date/caption foreground in t1 on minute ticks instead of blending 4 MB on CPU.
// Both calm photos and animated weather-art photos run through the unified layer runtime so
// opening the Drawer freezes t0+(weather)+t1 directly into t3 -> Kawase blur (<1 ms) and clock
// taps highlight via zero-upload GPU SDF quads.
func (d *Display) tryGPUSlideshowStatic(s scene, now time.Time) (time.Duration, bool) {
	if s.photoWordsShort > 0 {
		d.gpuUI.clearLastLive("slide_static")
		return 0, false
	}
	if (s.slideshow == nil && s.slideshowScreensaver == nil) || s.phase != "idle" ||
		s.nowPlaying || s.photoHide != nil || s.showDrawer || s.showSheet || s.showDash ||
		s.showWeather || s.showCalendar || s.showDeck || s.showCamera || s.showAlert ||
		s.showCast || s.showRadar || s.eq != nil || s.addonPage != nil || s.addonFace != nil ||
		s.custom.name != "" || s.sunrise > 0 || d.r.rainbowCovering(s) ||
		gpuTakeoverBlocked(s) || s.ytapp != nil {
		return 0, false
	}
	if s.slideshow != nil && s.slideshowScreensaver == nil && (c64Skin() || s.style.style() == styleFlip || d.r.flipBusy(now)) {
		return 0, false
	}
	if p := skinPack(); p != nil && p.Card.Blur > 0 {
		return 0, false
	}
	clockArtBehind := s.slideshow != nil && s.slideshowScreensaver == nil &&
		(s.artFx == fxStorm || s.artFx == fxFog || s.artFx == fxWind)
	saverArtBehind := s.slideshowScreensaver != nil &&
		(s.slideshowOverlay != config.SlideshowOverlayOff || len(s.slideshowCaptions) > 0 || s.slideshowCollageTitle != "") &&
		gpuWeatherForecastSupported(s.artFx)
	artBehind := clockArtBehind || saverArtBehind
	if skyCovered(s) || s.callOverPage() || s.longer.up() {
		// CPU suppresses photo/screensaver weather while covered and draws transient overlays in r.draw;
		// reject here so r.draw(fgScene) never bakes a transient overlay into t1.
		return 0, false
	}
	if !artBehind && s.artFx != fxNone && !s.artFx.calm() {
		return 0, false
	}
	cur := s.slideshow
	if s.slideshowScreensaver != nil {
		cur = s.slideshowScreensaver
	}
	r := d.r
	if cur == nil || cur.Rect.Size() != r.dst.Rect.Size() {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 || (artBehind && !d.gpuUI.weatherOK) {
		return 0, false
	}
	artGen, isArt := artVersion(cur)
	showsSec := s.slideshowScreensaver == nil && styleShowsSeconds(s.style.style())
	perMinute := len(runningTimers(s)) == 0 && s.call.Phase == phone.Idle && !showsSec
	keyScene := s
	keyScene.press = pressView{}
	if perMinute {
		keyScene.now = s.now.Truncate(time.Minute)
	}
	if artBehind {
		keyScene.artFx = fxNone
	}
	ckey := clockFrameKey(keyScene)
	if ckey == "" && s.slideshowScreensaver == nil {
		return 0, false
	}
	// clockFrameKey returns "" while streaming/listening; include the active screensaver clock
	// timestamp explicitly so screensaver clocks still tick while audio streams.
	ckeyNoArt := ckey
	if ckey == "" {
		ckey = fmt.Sprintf("saver-t:%d|%v|%v", keyScene.now.Unix(), s.weather.Condition, s.weather.Temp)
		ckeyNoArt = ckey
	} else if isArt {
		// Mirror clockFrameKey without raw artGen so t1 can be reused across readable.go's
		// shapesFresh (30 s) window when Weather Art clouds drift without changing readableOver.
		at := keyScene.now.Truncate(time.Second)
		if minuteClock(keyScene) {
			at = keyScene.now.Truncate(time.Minute)
		}
		ckeyNoArt = fmt.Sprintf("%+v|%v|%s|%d|%d", clockKeyOf(keyScene, at),
			[5]color.RGBA{walnut, amber, cream, dim, ember}, drawnFont(), fonts.Generation(), textSize())
	}
	washAlpha := float32(slideshowWash) / 255.0
	if s.slideshowScreensaver != nil && s.slideshowOverlay == config.SlideshowOverlayOff {
		washAlpha = 0
	}
	fgCountdown := 0
	if s.saverCountdown {
		fgCountdown = int(min(max(s.saverDone, 0), 1)*200 + 0.5)
	}
	fgPressSig := slideStaticFGPressSig(s, r)
	fgKeyBase := fmt.Sprintf("slst|%v|%p|%s|%v|%v|%v|%v|%s|%v|%d|%v|%v|%v|%v%s",
		artBehind, cur, ckeyNoArt, s.slideshowOverlay, s.slideshowClockAt, s.saverWeather,
		s.slideshowCaptions, s.slideshowCollageTitle, s.saverCountdown, fgCountdown,
		s.callButton, s.strip, s.appsPop, r.lookKey(), fgPressSig)
	fgKey := fmt.Sprintf("%s|art:%d", fgKeyBase, artGen)

	m := &d.gpuUI.media
	var stripMarqKey string
	if s.strip {
		r.useFont()
		stripMarqKey = stripMarqueeKey(s, r)
		if m.stripMarqueeGen == gen && m.stripMarqueeKey == stripMarqKey {
			d.gpuUI.clearLastLive("slide_static")
			return 0, false
		}
	}
	if d.gpuUI.texOwner[fxTexOverlay] == fxOwnerMedia {
		// Release the 4 MB crossfade t2 slot once settled onto t0/t1.
		d.gpuUI.releaseOwned(d.dev, fxTexOverlay, fxOwnerMedia)
	}
	if m.radarGen != 0 || m.radarHasFrame || m.radarMapKey != "" || m.radarGroundPtr != nil || m.radarLayered ||
		d.gpuUI.texOwner[fxSlotFrozen] == fxOwnerMedia {
		m.radarGen, m.radarOvSurfGen, m.radarMapKey, m.radarPressBtn, m.radarHasFrame = 0, 0, "", false, false
		m.radarGroundPtr, m.radarLayered = nil, false
		m.radarFrameIdx = -1
		m.radarFrameAt = time.Time{}
		m.radarClockMin = time.Time{}
		m.radarSwap = false
		m.radarLastAt = time.Time{}
		d.gpuUI.releaseOwned(d.dev, fxSlotFrozen, fxOwnerMedia)
	}

	washCol := walnut
	if !dark() {
		washCol = cream
	}
	artBgKey := fmt.Sprintf("slart|%p|%d|%v|%.3f|%dx%d", cur, artGen, washCol, washAlpha, r.w, r.h)
	revsSlide, hasRevsSlide := slotRevsOf(d.dev)
	artHot := m.slideArtGen == gen && m.slideArtKey == artBgKey && d.gpuUI.texOwner[fxSlotPage] == fxOwnerMedia &&
		(!hasRevsSlide || (m.slideArtRev != 0 && revsSlide[fxSlotPage] == m.slideArtRev))
	if !artHot {
		var bgTop int
		var wash color.Color
		if washAlpha > 0.001 {
			wash = washOf(washCol, slideshowWash)
		}
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerMedia, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			bgTop = copyWashBrightest(dst, cur, wash)
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: static slideshow bg upload failed", "err", err)
			return 0, false
		}
		m.slideArtGen = gen
		m.slideArtKey = artBgKey
		if postRevs, ok := slotRevsOf(d.dev); ok {
			m.slideArtRev = postRevs[fxSlotPage]
		} else {
			m.slideArtRev = 0
		}
		m.slidePrevPtr, m.slidePrevArt = nil, 0
		m.slideBGTop = bgTop
	}
	unpinBG := d.gpuUI.pinSlots(1 << fxSlotPage)
	revsFG, hasRevsFG := slotRevsOf(d.dev)
	fgSlotLive := m.slideGen == gen && d.gpuUI.texOwner[fxSlotStrip] == fxOwnerMedia &&
		(!hasRevsFG || (m.slideFGRev != 0 && revsFG[fxSlotStrip] == m.slideFGRev))
	fgHot := fgSlotLive && m.slideFGKey == fgKey
	if !fgHot && fgSlotLive && isArt && m.slideFGKeyBase == fgKeyBase &&
		artGen >= m.slideFGArtGen && artGen-m.slideFGArtGen < shapesFresh {
		// Mirror readable.go's shapesFresh (3 frames / 30 s) and shapesKept cache guard so t1 skips
		// redundant 4 MB repaints on 2 of every 3 Weather Art ticks while repainting whenever the
		// shape cache would reset or evict.
		if !m.slideFGUsedOver || (r.over.shaped == cur && r.over.shapedGen == m.slideFGArtGen && len(r.over.shapes) < shapesKept) {
			fgHot = true
		}
	}
	if !fgHot {
		var fgTop int
		var hasMarquee bool
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotStrip, fxOwnerMedia, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			fgScene := s
			fgScene.streaming = false
			fgScene.listening = false
			if fgPressSig == "" {
				fgScene.press = pressView{}
			}
			r.paintInto(dst, fgScene.press, true, func() {
				r.transparentGround = true
				r.skipArtWeather = artBehind
				r.wordsFade = wordsFade{}
				r.draw(fgScene)
				r.wordsFade = wordsFade{}
				hasMarquee = r.marq.next > 0
				r.marq.next = 0
				m.slideFGHits = r.captureClockHits()
				m.slideFGPort = m.slideFGHits.portalPill
				fgTop = brightestRGBAFast(dst)
			})
			return 0, 0, true
		})
		if err != nil {
			unpinBG()
			slog.Warn("gpu ui: static slideshow fg upload failed", "err", err)
			return 0, false
		}
		if hasMarquee {
			unpinBG()
			if s.strip {
				m.stripMarqueeGen, m.stripMarqueeKey = gen, stripMarqKey
			}
			m.slideFGKey, m.slideFGKeyBase, m.slideFGRev = "", "", 0
			d.gpuUI.clearLastLive("slide_static")
			return 0, false
		}
		if s.strip {
			m.stripMarqueeGen, m.stripMarqueeKey = 0, ""
		}
		m.slideFGKey = fgKey
		m.slideFGKeyBase = fgKeyBase
		m.slideFGUsedOver = r.over.shaped == cur
		if m.slideFGUsedOver {
			m.slideFGArtGen = r.over.shapedGen
		} else {
			m.slideFGArtGen = artGen
		}
		if postRevs, ok := slotRevsOf(d.dev); ok {
			m.slideFGRev = postRevs[fxSlotStrip]
		} else {
			m.slideFGRev = 0
		}
		m.slideCurPtr, m.slideCurArt = nil, 0
		m.slideFGTop = fgTop
	}
	m.slideTop = max(m.slideBGTop, m.slideFGTop)
	if artBehind {
		m.slideTop = max(m.slideTop, weatherParticleTop(s.artFx))
	}
	unpinBG()
	m.slideGen = gen

	// Restore cached clock hit targets before evaluating clock press SDF quads (overlays such as
	// Drawer wipe badgeAt/timersAt while open and cached t1 skips r.draw on return).
	r.publishClockHits(m.slideFGHits)

	var pressQuads [][12]float32
	if fgPressSig == "" {
		if b := slideStaticClockPressRect(s, r); !b.Empty() {
			pressQuads = append(pressQuads, sdfRectItem(b, cream, float32(pressTint), float32(r.sf(14)), 0))
		}
	}

	fgQuads := [][12]float32{{
		0, 0, float32(r.w), float32(r.h),
		0, 0, float32(r.w), float32(r.h),
		0, 1.0, 0, 0,
	}}
	snapSrc := "slide_static"
	if fgPressSig != "" {
		snapSrc = ""
	}

	next := now.Truncate(time.Minute).Add(time.Minute).Sub(now)
	if !perMinute || s.saverCountdown {
		next = min(next, time.Second)
	} else {
		next = min(next, photoIdleStep)
	}
	if s.saverStep > 0 && s.saverStep < next {
		next = s.saverStep
	}
	if isArt {
		stepRem := now.Truncate(artStep).Add(artStep).Sub(now) + 10*time.Millisecond
		if stepRem < next {
			next = stepRem
		}
	}

	frame := gpuLayerFrame{
		baseMode:       fxBaseModeT0,
		baseReads:      1 << fxSlotPage,
		dim0:           1,
		dim1:           1,
		pressQuads:     pressQuads,
		baseTop:        m.slideTop,
		portalPill:     m.slideFGPort,
		clearAlerts:    false,
		forceHeader:    s.headerShown(),
		snapshotSource: snapSrc,
	}
	if artBehind {
		w, h := r.w, r.h
		if d.gpuUI.weatherGen != gen || !d.gpuUI.weatherItemsOK || d.gpuUI.weatherFx != s.artFx ||
			d.gpuUI.weatherDark != dark() || d.gpuUI.weatherW != w || d.gpuUI.weatherH != h {
			items := buildGPUWeatherItems(s.artFx, w, h, r.sk())
			if len(items) == 0 {
				return 0, false
			}
			d.gpuUI.weatherGen = gen
			d.gpuUI.weatherFx = s.artFx
			d.gpuUI.weatherDark = dark()
			d.gpuUI.weatherW, d.gpuUI.weatherH = w, h
			d.gpuUI.weatherItems = items
			d.gpuUI.weatherItemsOK = true
		}
		items := d.gpuUI.weatherItems
		stormStrike := false
		if s.artFx == fxStorm {
			boltR := image.Rect(r.w/5, 0, r.w*4/5, r.h/2)
			baseN := len(items)
			items = appendGPUStormLightningItems(append([][12]float32(nil), items...), float64(s.now.UnixMilli())/1000.0, r.dst.Rect, boltR, r.sk())
			stormStrike = len(items) > baseN
		}
		tOff := float32(math.Mod(float64(time.Now().UnixMilli())/1000.0, 3600.0))
		set0Params := gpuWeatherParams(tOff, -1, image.Rectangle{}, 0, 0, 0)
		if s.artFx == fxStorm {
			if stormStrike {
				next = min(next, 33*time.Millisecond)
			} else {
				next = min(next, 120*time.Millisecond)
			}
		}
		if s.artFx == fxClearNight {
			if mb := gpuClearNightNextBoundary(now); mb < next {
				next = mb
			}
		}
		if next < 33*time.Millisecond {
			next = 33 * time.Millisecond
		}
		frame.set0Prog = fxProgWeatherItems
		frame.set0Reads = 1 << fxSlotPage
		frame.set0Params = set0Params
		frame.set0Quads = items
		frame.set1Prog = fxProgQuadT1
		frame.set1Reads = 1 << fxSlotStrip
		frame.set1TexW = r.w
		frame.set1TexH = r.h
		frame.set1Quads = fgQuads
		frame.everyMs = gpuWeatherStepMs(s.artFx, now)
		frame.untilMs = uint32(next.Milliseconds()) + 200
	} else {
		if s.press.on && next > 500*time.Millisecond {
			next = 500 * time.Millisecond
		}
		if next < 50*time.Millisecond {
			next = 50 * time.Millisecond
		}
		frame.set0Prog = fxProgQuadT1
		frame.set0Reads = 1 << fxSlotStrip
		frame.set0TexW = r.w
		frame.set0TexH = r.h
		frame.set0Quads = fgQuads
	}
	nextCap, ok := d.presentGPULayerFrame(s, gen, frame)
	if !ok {
		return 0, false
	}
	r.publishClockHits(m.slideFGHits)
	if snapSrc != "" {
		m.slideStaticKey = slideStaticBackdropKey(s, r)
		m.slideStaticDrawerKey = slideStaticDrawerKey(s, r)
		m.slideStaticSeq = d.dev.CanvasSeq()
		m.slideStaticMin = s.now.Truncate(time.Minute)
		m.slideStaticPerMinute = slideStaticScenePerMinute(s)
	}
	d.clockDrawn = ""
	if !s.showVideo && s.phase == "idle" {
		d.gpuUI.prewarmStep(d.dev)
	}
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return next, true
}

// tryGPUScreensaverWeatherFX runs 30 fps GPU rain/snow/storm/glass-droplets over the weather-art
// screensaver using the existing fxProgPassthrough + fxProgWeatherItems shaders.
func (d *Display) tryGPUScreensaverWeatherFX(s scene, now time.Time) (time.Duration, bool) {
	if s.slideshowScreensaver == nil || s.photoWordsShort > 0 || !gpuWeatherForecastSupported(s.artFx) || s.press.on ||
		s.showDrawer || s.showSheet || s.showDash || s.showWeather || s.showCalendar ||
		s.showDeck || s.showCamera || s.showAlert || s.showCast || s.showRadar || s.eq != nil ||
		s.addonPage != nil || s.custom.name != "" || gpuBaseBlocked(s) {
		d.gpuUI.media.saverBaseOK = false
		return 0, false
	}
	gen := d.gpuUI.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuUI.weatherOK {
		return 0, false
	}

	r := d.r
	m := &d.gpuUI.media
	var stripMarqKey string
	if s.strip {
		r.useFont()
		stripMarqKey = stripMarqueeKey(s, r)
		if m.stripMarqueeGen == gen && m.stripMarqueeKey == stripMarqKey {
			m.saverBaseOK = false
			return 0, false
		}
	}
	keyScene := s
	keyScene.now = s.now.Truncate(time.Minute)
	sk := skin()
	artGen, isArt := artVersion(s.slideshowScreensaver)
	countdownBucket := 0
	if s.saverCountdown {
		countdownBucket = int(min(max(s.saverDone, 0), 1)*200 + 0.5)
	}
	saverKey := fmt.Sprintf("svwx|%p|%d|%v|%v|%v|%s|%v|%v|%v|%s|%v|%v|%v|%v|%v|%d|%v|%v|%v|%v|%v|%v|%p|%p|%s|%s|%s|%s|%s|%s|%p|%v|%s|%v|%v|%dx%d",
		s.slideshowScreensaver, artGen, keyScene.now.Unix(), s.slideshowOverlay, s.slideshowClockAt,
		s.slideshowCollageTitle, s.saverWeather, s.weather.Temp, s.weather.Condition,
		s.linkDown, s.muted, s.unlitMute, s.micOffSaid(), s.addonListening, s.saverCountdown, countdownBucket,
		s.slideshowCaptions, s.strip, s.appsPop, s.playing, s.paused, s.spoken,
		s.radio.Thumb, s.radio.Art,
		s.radio.Title, s.radio.Artist, s.radio.Now, s.radio.Chosen, s.libraryWord,
		sk, skinPackOf(sk), r.faceKey(), screenLang(), walnut, cream, r.w, r.h)

	skipCanvas := m.saverGen == gen && m.saverBaseOK && m.saverKey == saverKey &&
		d.dev.CanvasSeq() == m.saverCanvasSeq
	if !skipCanvas {
		r.skipArtWeather = true
		r.draw(s)
		r.skipArtWeather = false
		hasMarquee := r.marq.next > 0
		r.marq.next = 0
		if hasMarquee {
			if s.strip {
				m.stripMarqueeGen, m.stripMarqueeKey = gen, stripMarqKey
			}
			m.saverBaseOK = false
			return 0, false
		}
		if s.strip {
			m.stripMarqueeGen, m.stripMarqueeKey = 0, ""
		}
		m.saverTop = max(brightestRGBAFast(r.dst), weatherParticleTop(s.artFx))
	}

	w, h := r.dst.Rect.Dx(), r.dst.Rect.Dy()
	if d.gpuUI.weatherGen != gen || !d.gpuUI.weatherItemsOK || d.gpuUI.weatherFx != s.artFx ||
		d.gpuUI.weatherDark != dark() || d.gpuUI.weatherW != w || d.gpuUI.weatherH != h {
		items := buildGPUWeatherItems(s.artFx, w, h, r.sk())
		if len(items) == 0 {
			return 0, false
		}
		d.gpuUI.weatherGen = gen
		d.gpuUI.weatherFx = s.artFx
		d.gpuUI.weatherDark = dark()
		d.gpuUI.weatherW, d.gpuUI.weatherH = w, h
		d.gpuUI.weatherItems = items
		d.gpuUI.weatherItemsOK = true
	}

	tOff := float32(math.Mod(float64(time.Now().UnixMilli())/1000.0, 3600.0))
	items := d.gpuUI.weatherItems
	stormStrike := false
	if s.artFx == fxStorm {
		boltR := image.Rect(r.w/5, 0, r.w*4/5, r.h/2)
		baseN := len(items)
		items = appendGPUStormLightningItems(append([][12]float32(nil), items...), float64(s.now.UnixMilli())/1000.0, r.dst.Rect, boltR, r.sk())
		stormStrike = len(items) > baseN
	}
	itemParams := gpuWeatherParams(tOff, 1, image.Rectangle{}, 0, 0, 0)
	if err := d.dev.SetFXItems(fxProgWeatherItems, 0, items, itemParams, 0); err != nil {
		slog.Warn("gpu ui: screensaver weather items upload failed", "err", err)
		d.gpuUI.weatherOK = false
		m.saverBaseOK = false
		return 0, false
	}

	nextWait := now.Truncate(time.Minute).Add(time.Minute).Sub(now)
	if s.saverStep > 0 && s.saverStep < nextWait {
		nextWait = s.saverStep
	}
	if isArt {
		stepRem := now.Truncate(artStep).Add(artStep).Sub(now) + 10*time.Millisecond
		if stepRem < nextWait {
			nextWait = stepRem
		}
	}
	if s.artFx == fxStorm {
		if stormStrike {
			nextWait = min(nextWait, 33*time.Millisecond)
		} else {
			nextWait = min(nextWait, 120*time.Millisecond)
		}
	}
	if nextWait < 33*time.Millisecond {
		nextWait = 33 * time.Millisecond
	}
	if s.artFx == fxClearNight {
		if mb := gpuClearNightNextBoundary(now); mb < nextWait {
			nextWait = mb
		}
	}
	everyMs := gpuWeatherStepMs(s.artFx, now)
	untilMs := uint32(nextWait.Milliseconds()) + 200
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	if !d.dev.PresentFX(skipCanvas, fxProgLayerBase, [][4]float32{{fxBaseModeCanvas, 1, 1, 0}}, 0, everyMs, untilMs, m.saverTop) {
		m.saverBaseOK = false
		return 0, false
	}
	m.saverGen = gen
	m.saverKey = saverKey
	m.saverBaseOK = true
	m.saverCanvasSeq = d.dev.CanvasSeq()
	d.gpuUI.markCanvasFresh(gen, d.dev.CanvasSeq(), gpuSlideBackdropOK(s))
	d.gpuUI.setCanvasHeaderMeta(s)
	d.gpuUI.setCanvasClockMeta(false, s.now.Truncate(time.Minute))
	d.gpuUI.setCanvasUnderKey(s, d.r.dst.Rect)
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return nextWait, true
}

// uploadRadarFrame writes src directly into a GPU texture slot via PaintFXSurface (zero Go-heap
// staging buffer and zero pinned stage_mb when punchAfter is true), scaling on the fly only when
// src's size differs from dstRect.
func (d *Display) uploadRadarFrame(slot uint32, src *image.RGBA, dstRect image.Rectangle, linear, punchAfter bool) error {
	return d.gpuUI.paintOwnedSurface(d.dev, slot, fxOwnerMedia, dstRect.Dx(), dstRect.Dy(), dstRect, linear, punchAfter, func(dst *image.RGBA) (int, int, bool) {
		if src.Rect.Size() == dstRect.Size() {
			rowBytes := dstRect.Dx() * 4
			if src.Stride == rowBytes && dst.Stride == rowBytes {
				copy(dst.Pix, src.Pix[:dstRect.Dy()*rowBytes])
			} else {
				for y := 0; y < dstRect.Dy(); y++ {
					srcOff := y * src.Stride
					dstOff := y * dst.Stride
					copy(dst.Pix[dstOff:dstOff+rowBytes], src.Pix[srcOff:srcOff+rowBytes])
				}
			}
		} else {
			xdraw.ApproxBiLinear.Scale(dst, dstRect, src, cover(src.Rect, dstRect), xdraw.Src, nil)
		}
		return 0, 0, true
	})
}

// tryGPURadarFX caches the static radar map overlays (alert polygons, alert pills, home ring, town
// labels, credits, Forecast button) in premultiplied t2, updates only the 60 px top timestamp bar
// via partial upload on each step, and crossfades radar frames (t0 -> t1) on the GPU.
func (d *Display) tryGPURadarFX(s scene, now time.Time) (time.Duration, bool) {
	if !s.showRadar || len(s.radar.Frames) == 0 ||
		s.showDrawer || s.showSheet || s.showDash || s.showCalendar ||
		s.showDeck || s.showCamera || s.showAlert || s.showCast || s.eq != nil ||
		s.addonPage != nil || s.custom.name != "" || gpuBaseBlocked(s) {
		return 0, false
	}
	gen := d.gpuUI.ensureCrossfadeProgram(d.dev)
	if gen == 0 {
		return 0, false
	}

	r := d.r
	r.useFont()
	v := s.radar
	n := len(v.Frames)
	cycle := int64(n+2) * radarStep.Milliseconds()
	idx := int(s.now.UnixMilli() % cycle / radarStep.Milliseconds())
	if idx >= n {
		idx = n - 1
	}
	f := v.Frames[idx]
	if f.Image == nil {
		return 0, false
	}

	m := &d.gpuUI.media
	// Radar and Slideshow share fxOwnerMedia on t0/t1/t2; invalidate all Slideshow state (including
	// layered art-behind-clock t0 cache) on switch.
	if m.slideGen != 0 || m.slidePrevPtr != nil || m.slideCurPtr != nil || m.slideFGKey != "" ||
		m.slideArtGen != 0 || m.slideArtKey != "" || m.slideStaticKey != "" || m.slideStaticDrawerKey != "" {
		m.slideGen, m.slidePrevPtr, m.slidePrevArt, m.slideCurPtr, m.slideCurArt = 0, nil, 0, nil, 0
		m.clearSlideFG()
		m.slideBGTop, m.slideTop = 0, 0
		m.slideArtGen, m.slideArtKey, m.slideArtRev = 0, "", 0
		m.clearSlideStatic()
		d.gpuUI.clearLastLive("slide_static")
	}
	var alertSig string
	for _, a := range s.alerts.Here {
		alertSig += fmt.Sprintf("|H:%s:%s:%s:%d:%v", a.ID, a.Event, a.Severity, a.Ends.Unix(), a.Color)
	}
	for _, a := range s.alerts.Near {
		alertSig += fmt.Sprintf("|N:%s:%s:%s:%d:%v", a.ID, a.Event, a.Severity, a.Ends.Unix(), a.Color)
	}
	var placeSig string
	for _, pl := range v.Places {
		placeSig += fmt.Sprintf("|P:%s:%d,%d", pl.Name, pl.At.X, pl.At.Y)
	}
	pressBtn := s.press.on && s.press.at.In(r.weatherButton())
	mapKey := fmt.Sprintf("rad|%d|%d|%v|%v|%s|%s|%v|%v|%s|%v|%v|%v|%v|%v|%v|%dx%d|%s%s%s",
		v.Gen, n, v.Home, v.Origin, v.Credit, v.Note,
		s.muted, s.micOffSaid(), s.linkDown, s.addonListening, walnut, amber, cream, dim, r.faceKey(),
		r.w, r.h, screenLang(), alertSig, placeSig)
	topBandH := min(r.margin+r.s(42), r.h)

	// Build full static premultiplied overlay in hole-punched t2 once per radar view, or
	// partial-update only the top 60 px timestamp/clock band via PaintFXSurfaceRowsGen on step/minute.
	// Forecast-button press changes rebuild t2 cleanly (preserving RadarView.Note, places, and alert
	// shapes in overlapping rows) while keeping mapRebuild false so map layers t0/t1/t3 stay cached.
	paintTopBand := func(dst *image.RGBA) {
		clearStripRows(dst, 0, topBandH)
		origDst := r.dst
		r.dst = dst
		washOver(r.dst, image.Rect(0, 0, r.w, topBandH), color.RGBA{0, 0, 0, 150})
		label := tr("ui_radar") + "  " + clockText(f.At.Local())
		if idx == n-1 {
			label += "  (" + tr("ui_radar_latest") + ")"
		}
		r.text(r.small, label, r.margin, r.margin+r.s(26), amber)
		r.cornerClock(s)
		r.header(s)
		r.dst = origDst
	}
	frameChanged := m.radarFrameIdx != idx || !m.radarFrameAt.Equal(f.At)
	mapRebuild := m.radarGen != gen || m.radarMapKey != mapKey
	pressChanged := m.radarPressBtn != pressBtn
	ovFullRebuild := mapRebuild || pressChanged || m.radarOvSurfGen == 0 || d.gpuUI.texOwner[fxTexOverlay] != fxOwnerMedia
	if !ovFullRebuild && (frameChanged || m.radarClockMin != s.now.Truncate(time.Minute)) {
		_, err := d.dev.PaintFXSurfaceRowsGen(fxTexOverlay, m.radarOvSurfGen, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			paintTopBand(dst)
			return 0, topBandH, true
		})
		if errors.Is(err, gpu.ErrSurfaceLost) {
			ovFullRebuild = true
		} else if err != nil {
			slog.Warn("gpu ui: radar top band upload failed", "err", err)
			return 0, false
		}
	}
	if ovFullRebuild {
		var ovTop int
		surfGen, err := d.gpuUI.paintOwnedSurfaceGen(d.dev, fxTexOverlay, fxOwnerMedia, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst := r.dst
			r.dst = dst
			r.clearAlertTaps()

			alertShapes(r.dst, v, s.alerts.Near, image.Point{}, 1, nil, &r.shapes)
			pillY := r.margin + r.s(42) + r.s(10)
			pills, _, _ := r.alertPills(s.alerts.Here, r.margin, pillY)
			h := v.Home
			r.ring(h, r.s(9), walnut)
			r.ring(h, r.s(7), amber)
			r.ring(h, r.s(5), amber)

			keep := []image.Rectangle{
				image.Rect(0, 0, r.w, topBandH),
				image.Rect(0, r.h-r.s(34), r.w, r.h),
				image.Rect(r.w-r.s(200), r.h-r.s(110), r.w, r.h),
				image.Rect(h.X-r.s(12), h.Y-r.s(12), h.X+r.s(12), h.Y+r.s(12)),
			}
			keep = append(keep, pills...)
			if v.Note != "" {
				room := r.weatherButton().Min.X - r.s(12) - r.margin
				keep = append(keep, image.Rect(0, r.h-r.s(62), r.margin+r.width(r.tiny, clipText(r, r.tiny, v.Note, room))+r.s(10), r.h-r.s(34)))
			}
			drawPlaces(r.dst, r.tiny, v.Places, keep, func(b image.Rectangle) bool { return b.In(r.dst.Bounds()) }, 14)

			shade := func(rect image.Rectangle) { washOver(r.dst, rect, color.RGBA{0, 0, 0, 150}) }
			label := tr("ui_radar") + "  " + clockText(f.At.Local())
			if idx == n-1 {
				label += "  (" + tr("ui_radar_latest") + ")"
			}
			shade(image.Rect(0, 0, r.w, topBandH))
			r.text(r.small, label, r.margin, r.margin+r.s(26), amber)
			r.cornerClock(s)
			r.drawAlertPills(s.alerts.Here, r.margin, pillY)

			credit := clipText(r, r.tiny, v.Credit, r.w-2*r.margin)
			shade(image.Rect(0, r.h-r.s(34), r.w, r.h))
			r.text(r.tiny, credit, r.margin, r.h-r.s(10), dim)
			if v.Note != "" {
				room := r.weatherButton().Min.X - r.s(12) - r.margin
				note := clipText(r, r.tiny, v.Note, room)
				shade(image.Rect(0, r.h-r.s(62), r.margin+r.width(r.tiny, note)+r.s(10), r.h-r.s(34)))
				r.text(r.tiny, note, r.margin, r.h-r.s(40), amber)
			}
			origPress := r.press
			r.press = s.press
			r.weatherToggle(tr("ui_forecast"))
			r.press = origPress
			r.header(s)
			ovTop = brightestRGBAFast(dst)
			r.dst = origDst
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: radar overlay upload failed", "err", err)
			return 0, false
		}
		m.radarOvSurfGen = surfGen
		m.radarOvTop = ovTop
		m.radarMapKey = mapKey
		m.radarPressBtn = pressBtn
	}
	m.radarClockMin = s.now.Truncate(time.Minute)

	// Dissolve smoothly over 460 ms of each 600 ms step so the 6-frame RainViewer loop flows
	// continuously (holding crisp during the newest frame's 3-step pause). On V2+ helpers with
	// separate Ground+Rain layers, keep the 1:1 map+clouds pinned in t0 and ping-pong only the
	// compact 1/4-res (~1 MB) premultiplied rain layer between t1 and t3 (linear GPU upscale).
	const radarFadeSec = 0.46
	const radarFadeUntilMs = 540
	elapsed0 := float32(0)
	fadeDur := float32(0)
	var everyMs, untilMs uint32

	layered := v.Ground != nil && f.Rain != nil && d.gpuUI.ensureRadarProgram(d.dev) != 0
	if layered {
		needGround := mapRebuild || !m.radarLayered || m.radarGroundPtr != v.Ground ||
			d.gpuUI.texOwner[fxTexChrome] != fxOwnerMedia
		if needGround {
			if err := d.uploadRadarFrame(fxTexChrome, v.Ground, r.dst.Rect, false, true); err != nil {
				return 0, false
			}
			m.radarGroundPtr = v.Ground
		}
		rainRect := image.Rect(0, 0, f.Rain.Rect.Dx(), f.Rain.Rect.Dy())
		if needGround || !m.radarHasFrame || d.gpuUI.texOwner[fxTexList] != fxOwnerMedia ||
			d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerMedia {
			if err := d.uploadRadarFrame(fxTexList, f.Rain, rainRect, true, false); err != nil {
				return 0, false
			}
			if err := d.uploadRadarFrame(fxSlotFrozen, f.Rain, rainRect, true, false); err != nil {
				return 0, false
			}
			m.radarHasFrame = true
			m.radarLayered = true
			m.radarFrameIdx = idx
			m.radarFrameAt = f.At
			m.radarSwap = false
			m.radarLastAt = time.Time{}
		} else if frameChanged {
			m.radarSwap = !m.radarSwap
			dstSlot := fxSlotFrozen
			if m.radarSwap {
				dstSlot = fxTexList
			}
			if err := d.uploadRadarFrame(dstSlot, f.Rain, rainRect, true, false); err != nil {
				return 0, false
			}
			m.radarFrameIdx = idx
			m.radarFrameAt = f.At
			m.radarLastAt = now
			fadeDur = radarFadeSec
			everyMs = fxRefreshStepMs(d.dev)
			untilMs = radarFadeUntilMs
		} else if !m.radarLastAt.IsZero() {
			if el := now.Sub(m.radarLastAt).Seconds(); el >= 0 && el < radarFadeSec {
				elapsed0 = float32(el)
				fadeDur = radarFadeSec
				everyMs = fxRefreshStepMs(d.dev)
				untilMs = uint32((radarFadeSec-el)*1000) + fxScrollSlackMs
			} else {
				m.radarLastAt = time.Time{}
			}
		}
	} else {
		if mapRebuild || m.radarLayered || !m.radarHasFrame || d.gpuUI.texOwner[fxTexChrome] != fxOwnerMedia ||
			d.gpuUI.texOwner[fxTexList] != fxOwnerMedia {
			if err := d.uploadRadarFrame(fxTexChrome, f.Image, r.dst.Rect, false, true); err != nil {
				return 0, false
			}
			if err := d.uploadRadarFrame(fxTexList, f.Image, r.dst.Rect, false, true); err != nil {
				return 0, false
			}
			m.radarHasFrame = true
			m.radarLayered = false
			m.radarGroundPtr = nil
			m.radarFrameIdx = idx
			m.radarFrameAt = f.At
			m.radarSwap = false
			m.radarLastAt = time.Time{}
		} else if frameChanged {
			m.radarSwap = !m.radarSwap
			dstSlot := fxTexList
			if m.radarSwap {
				dstSlot = fxTexChrome
			}
			if err := d.uploadRadarFrame(dstSlot, f.Image, r.dst.Rect, false, true); err != nil {
				return 0, false
			}
			m.radarFrameIdx = idx
			m.radarFrameAt = f.At
			m.radarLastAt = now
			fadeDur = radarFadeSec
			everyMs = fxRefreshStepMs(d.dev)
			untilMs = radarFadeUntilMs
		} else if !m.radarLastAt.IsZero() {
			if el := now.Sub(m.radarLastAt).Seconds(); el >= 0 && el < radarFadeSec {
				elapsed0 = float32(el)
				fadeDur = radarFadeSec
				everyMs = fxRefreshStepMs(d.dev)
				untilMs = uint32((radarFadeSec-el)*1000) + fxScrollSlackMs
			} else {
				m.radarLastAt = time.Time{}
			}
		}
	}
	m.radarGen = gen

	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
	}
	var swapF float32
	if m.radarSwap {
		swapF = 1
	}
	var presented bool
	if layered {
		params := [][4]float32{{elapsed0, fadeDur, swapF, 0}}
		reads := uint32((1 << fxTexChrome) | (1 << fxTexList) | (1 << fxSlotFrozen) | (1 << fxTexOverlay))
		presented = d.dev.PresentFX(true, fxProgRadar, params, reads, everyMs, untilMs, max(m.radarOvTop, 224))
	} else {
		params := [][4]float32{
			{elapsed0, fadeDur, 0, 1},
			{0, 0, 0, swapF},
		}
		reads := uint32((1 << fxTexChrome) | (1 << fxTexList) | (1 << fxTexOverlay))
		presented = d.dev.PresentFX(true, fxProgCrossfade, params, reads, everyMs, untilMs, max(m.radarOvTop, 224))
	}
	if !presented {
		return 0, false
	}
	r.clearGPUOverlays(r.portalPillAt(), false)
	d.gpuUI.clearCanvasFresh()
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	if n <= 1 {
		next := now.Truncate(time.Minute).Add(time.Minute).Sub(now)
		if next > photoIdleStep {
			next = photoIdleStep
		}
		if next < 50*time.Millisecond {
			next = 50 * time.Millisecond
		}
		return next, true
	}
	stepMs := radarStep.Milliseconds()
	mod := s.now.UnixMilli() % stepMs
	if mod < 0 {
		mod += stepMs
	}
	rem := time.Duration(stepMs-mod)*time.Millisecond + 10*time.Millisecond
	if rem < 33*time.Millisecond {
		rem = 33 * time.Millisecond
	}
	if rem > radarStep {
		rem = radarStep
	}
	return rem, true
}
