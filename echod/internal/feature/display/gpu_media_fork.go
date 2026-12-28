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
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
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
	float t = p[0].y > 0.001 ? clamp((since + p[0].x) / p[0].y, 0.0, 1.0) : 1.0;
	float k = t * t * (3.0 - 2.0 * t);
	vec3 a, b;
	if (p[1].w >= 0.5) {
		a = texture2D(t1, uv).rgb;
		b = texture2D(t0, uv).rgb;
	} else {
		a = texture2D(t0, uv).rgb;
		b = texture2D(t1, uv).rgb;
	}
	vec3 col = mix(a, b, k);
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
	slideGen     uint64
	slidePrevPtr *image.RGBA
	slideCurPtr  *image.RGBA
	slideFGKey   string
	slideFGPort  image.Rectangle
	slideTop     int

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
	radarBaseKey   string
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

func (g *gpuUIState) resetMedia(dev interface{ ReleaseFXTexture(uint32) }) {
	m := &g.media
	m.saverBaseOK = false
	if m.slideGen == 0 && m.slideFGKey == "" && m.radarGen == 0 && m.radarBaseKey == "" &&
		g.texOwner[fxTexChrome] != fxOwnerMedia &&
		g.texOwner[fxTexList] != fxOwnerMedia &&
		g.texOwner[fxSlotFrozen] != fxOwnerMedia &&
		g.texOwner[fxTexOverlay] != fxOwnerMedia {
		return
	}
	m.slideGen, m.slidePrevPtr, m.slideCurPtr, m.slideFGKey = 0, nil, nil, ""
	m.radarGen, m.radarOvSurfGen, m.radarBaseKey, m.radarHasFrame = 0, 0, "", false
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
	// Slideshow and Radar share fxOwnerMedia on t0/t1/t2 (plus t3 for layered radar);
	// invalidate Radar cache and release warm t3 rain texture immediately on switch.
	if m.radarGen != 0 || m.radarHasFrame || m.radarBaseKey != "" || m.radarGroundPtr != nil || m.radarLayered ||
		d.gpuUI.texOwner[fxSlotFrozen] == fxOwnerMedia {
		m.radarGen, m.radarOvSurfGen, m.radarBaseKey, m.radarHasFrame = 0, 0, "", false
		m.radarGroundPtr, m.radarLayered = nil, false
		m.radarFrameIdx = -1
		m.radarFrameAt = time.Time{}
		m.radarClockMin = time.Time{}
		m.radarSwap = false
		m.radarLastAt = time.Time{}
		d.gpuUI.releaseOwned(d.dev, fxSlotFrozen, fxOwnerMedia)
	}
	// Upload outgoing (t0) and incoming (t1) photos once per transition pair via hole-punched memfd
	// so static slideshow photos do not retain ~8 MB of staging RAM on Show 8.
	if m.slideGen != gen || m.slidePrevPtr != prev || d.gpuUI.texOwner[fxTexChrome] != fxOwnerMedia {
		err := d.gpuUI.paintOwnedSurface(d.dev, fxTexChrome, fxOwnerMedia, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			copyRectRows(dst, prev, r.dst.Rect.Min.X, r.dst.Rect.Max.X, r.dst.Rect.Min.Y, r.dst.Rect.Max.Y)
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: slideshow prev upload failed", "err", err)
			return 0, false
		}
		m.slidePrevPtr = prev
	}
	if m.slideGen != gen || m.slideCurPtr != cur || d.gpuUI.texOwner[fxTexList] != fxOwnerMedia {
		err := d.gpuUI.paintOwnedSurface(d.dev, fxTexList, fxOwnerMedia, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			copyRectRows(dst, cur, r.dst.Rect.Min.X, r.dst.Rect.Max.X, r.dst.Rect.Min.Y, r.dst.Rect.Max.Y)
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: slideshow cur upload failed", "err", err)
			return 0, false
		}
		m.slideCurPtr = cur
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
	fgKey := fmt.Sprintf("slfg|%p|%s|%v|%v|%v|%v|%s|%v|%d|%v|%v|%dx%d",
		cur, clockFrameKey(s), s.slideshowOverlay, s.slideshowClockAt, s.saverWeather,
		s.slideshowCaptions, s.slideshowCollageTitle, s.saverCountdown, fgCountdown, walnut, cream, r.w, r.h)
	if m.slideGen != gen || m.slideFGKey != fgKey || d.gpuUI.texOwner[fxTexOverlay] != fxOwnerMedia {
		var fgTop int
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
			r.draw(fgScene)
			r.transparentGround = false
			m.slideFGPort = r.portalPillAt()
			fgTop = brightestRGBAFast(dst)
			r.dst = origDst
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: slideshow overlay upload failed", "err", err)
			return 0, false
		}
		m.slideFGKey = fgKey
		m.slideTop = max(brightestRGBAFast(prev), brightestRGBAFast(cur), fgTop)
	}
	m.slideGen = gen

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
	params := [][4]float32{
		{float32(elapsed.Seconds()), float32(dur.Seconds()), washAlpha, 1},
		{float32(walnut.R) / 255, float32(walnut.G) / 255, float32(walnut.B) / 255, 0},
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

// tryGPUScreensaverWeatherFX runs 30 fps GPU rain/snow/glass-droplets over the weather-art
// screensaver using the existing fxProgPassthrough + fxProgWeatherItems shaders.
func (d *Display) tryGPUScreensaverWeatherFX(s scene, now time.Time) (time.Duration, bool) {
	if s.slideshowScreensaver == nil || !gpuWeatherSupported(s.artFx) || s.press.on ||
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
	keyScene := s
	keyScene.now = s.now.Truncate(time.Minute)
	sk := skin()
	countdownBucket := 0
	if s.saverCountdown {
		countdownBucket = int(min(max(s.saverDone, 0), 1)*200 + 0.5)
	}
	saverKey := fmt.Sprintf("svwx|%p|%v|%v|%v|%s|%v|%v|%v|%s|%v|%v|%v|%d|%v|%s|%p|%v|%s|%v|%v|%dx%d",
		s.slideshowScreensaver, keyScene.now.Unix(), s.slideshowOverlay, s.slideshowClockAt,
		s.slideshowCollageTitle, s.saverWeather, s.weather.Temp, s.weather.Condition,
		s.linkDown, s.muted, s.addonListening, s.saverCountdown, countdownBucket,
		s.slideshowCaptions, sk, skinPackOf(sk), r.faceKey(), screenLang(), walnut, cream, r.w, r.h)

	skipCanvas := m.saverGen == gen && m.saverBaseOK && m.saverKey == saverKey &&
		d.dev.CanvasSeq() == m.saverCanvasSeq
	if !skipCanvas {
		r.skipArtWeather = true
		r.draw(s)
		r.skipArtWeather = false
		m.saverTop = max(brightestRGBAFast(r.dst), weatherParticleTop(s.artFx))
	}

	w, h := r.dst.Rect.Dx(), r.dst.Rect.Dy()
	if d.gpuUI.weatherGen != gen || !d.gpuUI.weatherItemsOK || d.gpuUI.weatherFx != s.artFx ||
		d.gpuUI.weatherW != w || d.gpuUI.weatherH != h {
		items := buildGPUWeatherItems(s.artFx, w, h, r.sk())
		if len(items) == 0 {
			return 0, false
		}
		d.gpuUI.weatherGen = gen
		d.gpuUI.weatherFx = s.artFx
		d.gpuUI.weatherW, d.gpuUI.weatherH = w, h
		d.gpuUI.weatherItems = items
		d.gpuUI.weatherItemsOK = true
	}

	tOff := float32(math.Mod(float64(time.Now().UnixMilli())/1000.0, 3600.0))
	itemParams := gpuWeatherParams(tOff, 1, image.Rectangle{}, 0, 0, 0)
	if err := d.dev.SetFXItems(fxProgWeatherItems, 0, d.gpuUI.weatherItems, itemParams, 0); err != nil {
		slog.Warn("gpu ui: screensaver weather items upload failed", "err", err)
		d.gpuUI.weatherOK = false
		m.saverBaseOK = false
		return 0, false
	}

	nextWait := now.Truncate(time.Minute).Add(time.Minute).Sub(now)
	if s.saverStep > 0 && s.saverStep < nextWait {
		nextWait = s.saverStep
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
	if !s.showRadar || len(s.radar.Frames) < 2 || s.press.on ||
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
	// Radar and Slideshow share fxOwnerMedia on t0/t1/t2; invalidate Slideshow cache on switch.
	if m.slideGen != 0 || m.slidePrevPtr != nil || m.slideCurPtr != nil || m.slideFGKey != "" {
		m.slideGen, m.slidePrevPtr, m.slideCurPtr, m.slideFGKey = 0, nil, nil, ""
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
	baseKey := fmt.Sprintf("rad|%d|%d|%v|%v|%s|%s|%v|%v|%s|%v|%v|%v|%v|%v|%v|%dx%d|%s%s%s",
		v.Gen, n, v.Home, v.Origin, v.Credit, v.Note,
		s.muted, s.micOffSaid(), s.linkDown, s.addonListening, walnut, amber, cream, dim, r.faceKey(),
		r.w, r.h, screenLang(), alertSig, placeSig)
	topBandH := min(r.margin+r.s(42), r.h)

	// Build full static premultiplied overlay in hole-punched t2 once per radar view, or
	// partial-update only the top 60 px timestamp/clock band via PaintFXSurfaceRows on step/minute.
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
	ovFullRebuild := m.radarGen != gen || m.radarOvSurfGen == 0 || m.radarBaseKey != baseKey || d.gpuUI.texOwner[fxTexOverlay] != fxOwnerMedia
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
			r.weatherToggle(tr("ui_forecast"))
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
		m.radarBaseKey = baseKey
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
		needGround := ovFullRebuild || !m.radarLayered || m.radarGroundPtr != v.Ground ||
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
		if ovFullRebuild || m.radarLayered || !m.radarHasFrame || d.gpuUI.texOwner[fxTexChrome] != fxOwnerMedia ||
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
