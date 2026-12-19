//go:build !dot && !spot

package display

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"math"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only Mali-T720 / Panfrost GPU UI acceleration using techo5-gpu's built-in OP_FX_* protocol
// (OP_FX_PROGRAM, OP_FX_TEXTURE, OP_FX_ITEMS, OP_FX_PRESENT). Kept in a dedicated file so merges
// with upstream display.go stay limited to a handful of hook lines.
//
// Two accelerators:
//   1. GPU-composited smooth scrolling for Settings and Drawer lists (t0 = static chrome, t1 =
//      pre-rendered premultiplied RGBA row strip composited over t0 so rounded corners, gradients,
//      outlines and stationary skin textures remain intact, eased at 60 fps with zero 4 MB canvas upload).
//   2. GPU-driven 30 fps weather animations (rain, pouring, snow, sleet, hail + refracting glass
//      droplets) over the static weather backdrop using OP_FX_ITEMS + self-timed OP_FX_PRESENT.

const (
	fxProgScroll       uint32 = 0
	fxProgPassthrough  uint32 = 1
	fxProgWeatherItems uint32 = 2

	fxTexChrome uint32 = 0
	fxTexList   uint32 = 1

	fxScrollMaxStripH = 4096
	fxScrollAnimMs    = 140
	fxScrollStepMs    = 16
	fxScrollSlackMs   = 100
	fxRowPressDelay   = 90 * time.Millisecond
	fxWeatherStepMs   = 33
	fxLiftPace        = 33 * time.Millisecond
)

const fxScrollShader = `
vec3 fx(vec2 c) {
	vec4 list = p[0];
	vec3 base = texture2D(t0, c / csize).rgb;
	vec3 col = base;
	if (c.x >= list.x && c.x < list.z && c.y >= list.y && c.y < list.w) {
		float dur = p[2].z;
		float t = dur > 0.001 ? clamp(since / dur, 0.0, 1.0) : 1.0;
		float u = 1.0 - t;
		float ease = 1.0 - u * u * u;
		float scroll = mix(p[2].x, p[2].y, ease);

		vec2 luv = vec2((c.x - list.x) / p[1].x, (c.y - list.y + scroll) / p[1].y);
		// t1 holds premultiplied RGBA rows drawn over transparent (0,0,0,0), so standard Porter-Duff
		// Over composites buttons, shadows, rules and anti-aliased text identically to CPU over t0
		// while preserving rounded bottom corners, card gradients, outlines and stationary textures.
		vec4 fg = texture2D(t1, luv);

		float fade = p[1].w;
		float maxS = p[1].z;
		float vis = 1.0;
		if (fade > 0.5) {
			float dyTop = c.y - list.y;
			if (scroll > 0.5 && dyTop < fade) {
				vis *= 1.0 - (1.0 - dyTop / fade) * 0.9 * clamp(scroll / 16.0, 0.0, 1.0);
			}
			float dyBot = list.w - c.y;
			if (scroll < maxS - 0.5 && dyBot < fade) {
				vis *= 1.0 - (1.0 - dyBot / fade) * 0.9 * clamp((maxS - scroll) / 16.0, 0.0, 1.0);
			}
		}
		col = clamp(fg.rgb * vis + base * (1.0 - fg.a * vis), 0.0, 1.0);
		if (maxS > 0.5) {
			float tx = p[3].w;
			float tw = p[4].x;
			float th = p[4].y;
			float padY = p[4].z;
			float track = max((list.w - list.y) - 2.0 * padY - th, 0.0);
			float ty0 = list.y + padY + track * clamp(scroll / maxS, 0.0, 1.0);
			float ty1 = ty0 + th;
			float rad = tw * 0.5;
			float cy = clamp(c.y, ty0 + rad, ty1 - rad);
			float d = length(c - vec2(tx, cy)) - rad;
			float cov = clamp(0.5 - d, 0.0, 1.0);
			col = mix(col, p[5].rgb, cov);
		}
	}
	vec4 pr = p[6];
	float pa = p[7].w;
	if (pa > 0.001 && c.x >= pr.x && c.x < pr.z && c.y >= pr.y && c.y < pr.w) {
		vec2 hs = (pr.zw - pr.xy) * 0.5;
		float prad = min(p[4].w, min(hs.x, hs.y));
		vec2 q = abs(c - (pr.xy + hs)) - (hs - vec2(prad));
		float d = length(max(q, 0.0)) + min(max(q.x, q.y), 0.0) - prad;
		float pcov = clamp(0.5 - d, 0.0, 1.0) * pa;
		col = mix(col, p[7].rgb, pcov);
	}
	return col;
}
`

const fxPassthroughShader = `
vec3 fx(vec2 c) {
	return page(c);
}
`

const fxWeatherItemsShader = `
varying vec2 v_uv;
varying vec2 v_pos;
varying vec4 v_meta;

#ifdef VERTEX
void item() {
	float t = since + p[0].w;
	float kind = a2.x;
	vec2 loc = corner * 2.0 - 1.0;
	v_uv = loc;

	if (kind < 0.5) {
		// Rain / sleet streak: wrapped linear travel with quad rotated along velocity.
		float margin = max(a1.x, a1.y) + 12.0;
		float spanX = csize.x + 2.0 * margin;
		float spanY = csize.y + 2.0 * margin;
		float px = mod(a0.x + a0.z * t + margin, spanX) - margin;
		float py = mod(a0.y + a0.w * t + margin, spanY) - margin;
		vec2 dir = normalize(vec2(a0.z, a0.w));
		vec2 perp = vec2(-dir.y, dir.x);
		vec2 pos = vec2(px, py) + dir * (loc.y * a1.y) + perp * (loc.x * a1.x);
		v_pos = pos;
		v_meta = vec4(0.0, a2.y, a1.x, 0.0);
		gl_Position = at(pos);
		return;
	}
	if (kind < 1.5) {
		// Snow / hail disc with sinusoidal horizontal drift.
		float margin = a1.x + 12.0;
		float spanX = csize.x + 2.0 * margin;
		float spanY = csize.y + 2.0 * margin;
		float py = mod(a0.y + a0.w * t + margin, spanY) - margin;
		float sway = sin(t * a1.w + a2.z) * a1.z;
		float px = mod(a0.x + a0.z * t + sway + margin, spanX) - margin;
		vec2 pos = vec2(px, py) + loc * a1.xy;
		v_pos = pos;
		v_meta = vec4(1.0, a2.y, a1.x, a2.w);
		gl_Position = at(pos);
		return;
	}
	// Refracting raindrop on the glass: cycles lifetime, fades in/out, optional slow slide.
	float period = max(a1.w, 4.0);
	float u = mod(t + a2.z, period);
	float fade = clamp(u / 0.25, 0.0, 1.0) * clamp((period - u) / 1.4, 0.0, 1.0);
	float slide = max(u - 1.2, 0.0) * a0.w;
	float wander = sin(slide * 0.025 + a2.w) * a1.z;
	float px = a0.x + wander;
	float py = a0.y + slide;
	float r = a1.x * (0.78 + 0.22 * clamp(u / 0.2, 0.0, 1.0));
	if (py - r > csize.y || fade <= 0.005) {
		v_pos = vec2(-100.0);
		v_meta = vec4(2.0, 0.0, r, 0.0);
		gl_Position = vec4(-2.0, -2.0, 0.0, 1.0);
		return;
	}
	vec2 pos = vec2(px, py) + loc * vec2(r * 1.05, r * 1.12);
	v_pos = pos;
	v_meta = vec4(2.0, a2.y * fade, r, 0.0);
	gl_Position = at(pos);
}
#else
vec4 color() {
	float kind = v_meta.x;
	float alpha = v_meta.y;
	if (alpha <= 0.002) {
		discard;
	}
	if (kind < 0.5) {
		// Soft anti-aliased rain streak tapered at both ends.
		float along = clamp(1.0 - abs(v_uv.y), 0.0, 1.0);
		float across = 1.0 - smoothstep(0.15, 1.0, abs(v_uv.x));
		float a = alpha * across * smoothstep(0.0, 0.45, along);
		return vec4(p[0].rgb * a, a);
	}
	if (kind < 1.5) {
		// Soft snow / hail flake.
		float r = length(v_uv);
		if (r >= 1.0) {
			discard;
		}
		float edge = v_meta.w > 0.5 ? 0.65 : 0.25;
		float a = alpha * (1.0 - smoothstep(edge, 1.0, r));
		return vec4(p[1].rgb * a, a);
	}
	// Optical raindrop on glass: inverted refracted backdrop, dark rim, specular highlight.
	float r = length(v_uv);
	if (r >= 1.0) {
		discard;
	}
	float cov = (1.0 - smoothstep(0.84, 1.0, r)) * alpha;
	vec2 sampleAt = clamp(v_pos - v_uv * (v_meta.z * 0.65), vec2(0.5), csize - vec2(0.5));
	vec3 bg = page(sampleAt);
	float rim = smoothstep(0.62, 0.96, r);
	vec3 col = mix(bg * 0.96, vec3(0.06, 0.09, 0.13), rim * 0.48);
	float spec = 1.0 - smoothstep(0.0, 0.38, length(v_uv - vec2(-0.32, -0.34)));
	float cres = (1.0 - smoothstep(0.0, 0.55, length(v_uv - vec2(0.18, 0.44)))) * smoothstep(0.35, 0.78, r);
	col += vec3(0.96, 0.98, 1.0) * (spec * 0.55 + cres * 0.22);
	col = clamp(col, 0.0, 1.0);
	return vec4(col * cov, cov);
}
#endif
`

type forecastMetaKey struct {
	muted, unlitMute, addonListening bool
	linkDown, missed, slideTrouble   string
	playingWord, btConnected         string
}

type gpuUIState struct {
	progGen   uint64
	disabled  uint64 // helper gen where program compilation failed
	scrollOK  bool
	weatherOK bool

	// Cached GPU scroll state
	chromeGen    uint64
	chromeKey    string
	chromeImg    *image.RGBA
	chromeZones  []zone
	chromePortal image.Rectangle
	chromeTop    int

	stripGen   uint64
	stripKey   [32]byte
	stripImg   *image.RGBA
	stripZones []zone
	stripMax   int
	stripTop   int

	lastScrollKey  [32]byte
	lastScrollFrom float64
	lastScrollTo   int
	lastScrollDur  float64
	lastScrollAt   time.Time

	// Cached GPU weather state
	weatherGen       uint64
	weatherFx        skyFx
	weatherW         int
	weatherH         int
	weatherItems     [][12]float32
	weatherItemsOK   bool
	weatherBaseOK    bool
	weatherCanvasSeq uint64
	weatherTop       int

	forecastKey       weatherCacheKey
	forecastMeta      forecastMetaKey
	forecastDays      forecastDays
	forecastBaseOK    bool
	forecastCanvasSeq uint64
}

func (g *gpuUIState) resetScroll() {
	g.chromeImg = nil
	g.chromeKey = ""
	g.stripImg = nil
	g.stripKey = [32]byte{}
	g.lastScrollKey = [32]byte{}
}

func (g *gpuUIState) ensurePrograms(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := dev.GPUFXGen()
	if gen == 0 || gen == g.disabled {
		return 0
	}
	if g.progGen == gen {
		return gen
	}
	g.scrollOK, g.weatherOK = false, false
	g.chromeGen, g.stripGen, g.weatherGen = 0, 0, 0
	g.weatherItemsOK, g.weatherBaseOK, g.forecastBaseOK = false, false, false

	if err := dev.SetFXProgram(fxProgScroll, gpu.FXPresent, fxScrollShader); err != nil {
		slog.Warn("gpu ui: scroll shader failed; using CPU", "err", err)
	} else {
		g.scrollOK = true
	}
	if err := dev.SetFXProgram(fxProgPassthrough, gpu.FXPresent, fxPassthroughShader); err != nil {
		slog.Warn("gpu ui: passthrough shader failed; using CPU", "err", err)
	} else if err := dev.SetFXProgram(fxProgWeatherItems, gpu.FXItems, fxWeatherItemsShader); err != nil {
		slog.Warn("gpu ui: weather shader failed; using CPU", "err", err)
	} else {
		g.weatherOK = true
	}
	if !g.scrollOK && !g.weatherOK {
		g.disabled = gen
		return 0
	}
	g.progGen = gen
	return gen
}

func gpuBaseBlocked(s scene) bool {
	return s.showVideo || s.redClockFace() || s.callPageUp() || s.ring.any() || s.pin.open ||
		s.setupAsking || s.showVideoAsk || s.portal != nil || s.bt.Pairing || s.qrscan != nil ||
		s.camtest != nil || s.updateActive || s.streaming || s.listening || s.showVolume ||
		s.volSlider.open || s.cue != "" || s.callOverPage() || rainbowHere(s) ||
		s.showNotification || s.showReminder || s.showAnnouncement || s.popup != nil ||
		s.appsPop || s.showWifi || s.announceRecording || s.photoHide != nil
}

// clearGPUOverlays clears transient hit boxes normally reset at the start of renderer.draw, so a
// GPU early return cannot leave stale seek bars, pop-up cards, voice captions or portal pills live.
func (r *renderer) clearGPUOverlays(portalPill image.Rectangle) {
	r.seekBars.begin()
	r.seekBars.publish()
	r.callBarNext, r.hangNext = image.Rectangle{}, image.Rectangle{}
	r.publishCallBar()
	r.skipDrawn, r.skipDrawnOffer = image.Rectangle{}, skipOffer{}
	r.publishSkip(scene{})
	r.setCaptionsAt(image.Rectangle{})
	r.setPopupAt(image.Rectangle{})
	r.setPortalPill(portalPill)
	r.clearAlertTaps()
}

// tryGPUUI accelerates Settings/Drawer scrolling and Forecast weather animations on the GPU using
// OP_FX_TEXTURE / OP_FX_ITEMS + OP_FX_PRESENT. Returns (nextWait, true) when handled; false falls
// back cleanly to normal CPU draw + Present.
func (d *Display) tryGPUUI(s scene, now time.Time) (time.Duration, bool) {
	if d.dev == nil || d.r == nil || len(d.shots) > 0 {
		return 0, false
	}
	if !s.showSheet && !s.showDrawer {
		d.gpuUI.resetScroll()
		if s.showWeather && s.sky.falls() && !s.press.on && !gpuBaseBlocked(s) && !s.showCamera && !s.showAlert &&
			!s.showCalendar && s.addonPage == nil && s.custom.name == "" && !s.showCast && !s.showDeck && !s.showRadar {
			if next, ok := d.tryGPUWeatherForecast(s, now); ok {
				return next, true
			}
		}
		d.gpuUI.forecastBaseOK = false
		return 0, false
	}
	d.gpuUI.forecastBaseOK = false
	if gpuBaseBlocked(s) {
		return 0, false
	}
	gen := d.gpuUI.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuUI.scrollOK {
		return 0, false
	}
	if s.showSheet {
		if s.sheet.picker != "" {
			return 0, false
		}
		if next, ok := d.tryGPUSettingsScroll(s, now, gen); ok {
			return next, true
		}
		return 0, false
	}
	if s.showDrawer {
		if s.drawerPick != "" || s.showCamera || s.showAlert || s.showCalendar || s.addonPage != nil ||
			s.custom.name != "" || s.showCast || s.showDeck || s.showRadar || s.showWeather || s.eq != nil {
			return 0, false
		}
		if next, ok := d.tryGPUDrawerScroll(s, now, gen); ok {
			return next, true
		}
	}
	return 0, false
}

func (d *Display) tryGPUSettingsScroll(s scene, now time.Time, gen uint64) (time.Duration, bool) {
	r := d.r
	r.useFont()
	sv := s.view()
	v := categoryCard(sv)
	if len(v.rows) == 0 {
		return 0, false
	}
	card := r.nextCard(r.w, r.h)
	list := image.Rect(card.Min.X, card.Min.Y+r.headerH(), card.Max.X, card.Max.Y-r.s(8))
	totalH := r.rowsHeight(card, v.rows)
	if totalH <= list.Dy() || totalH > fxScrollMaxStripH {
		return 0, false
	}

	sk := skin()
	fk := r.faceKey()
	pack := skinPackOf(sk)
	styleKey := fmt.Sprintf("sheet|%v|%v|%v|%v|%v|%v|%dx%d|%v|%s|%s|%p|%v",
		walnut, amber, cream, dim, ember, dark(), r.w, r.h, fk, screenLang(), sk, pack, current().colors)
	chromeKey := fmt.Sprintf("%s|%d|%s|%s|%v|%v|%s|%v|%v",
		styleKey, sv.st.cat, v.title, v.blurb, v.actions, s.muted, s.linkDown, s.addonListening, s.unlitMute)

	if d.gpuUI.chromeGen != gen || d.gpuUI.chromeKey != chromeKey || d.gpuUI.chromeImg == nil {
		if d.gpuUI.chromeImg == nil || d.gpuUI.chromeImg.Rect != r.dst.Rect {
			d.gpuUI.chromeImg = image.NewRGBA(r.dst.Rect)
		}
		origDst := r.dst
		origPress := r.press
		r.dst = d.gpuUI.chromeImg
		r.press.on = false
		r.marked = false
		r.pending = r.pending[:0]

		r.settingsBase(sv.st.cat, v.title, v.blurb)
		for c := category(0); c < categories; c++ {
			top := r.navTop() + int(c)*(r.navH()+r.navGap())
			r.addZone(zone{r: image.Rect(0, top-r.navGap()/2, r.railW(), top+r.navH()+r.navGap()/2), kind: zoneCat, cat: c})
		}
		r.addZone(zone{r: image.Rect(0, r.h-r.s(74), r.railW(), r.h), kind: zoneDone})
		x := card.Max.X - r.s(26)
		for _, a := range v.actions {
			left := r.pillButton(x, card.Min.Y+r.headerH()/2-r.s(2), a.label, a.style)
			r.addZone(zone{r: image.Rect(left-r.s(4), card.Min.Y+r.s(8), x+r.s(4), card.Min.Y+r.headerH()-r.s(8)), kind: zoneAction, id: a.id})
			x = left - r.s(12)
		}
		r.setPortalPill(image.Rectangle{})
		r.header(s)
		d.gpuUI.chromePortal = r.portalPillAt()
		d.gpuUI.chromeZones = append(d.gpuUI.chromeZones[:0], r.pending...)
		d.gpuUI.chromeTop = brightestRGBAFast(d.gpuUI.chromeImg)
		r.dst = origDst
		r.press = origPress

		if err := d.dev.SetFXTexture(fxTexChrome, d.gpuUI.chromeImg, false, 0, 0); err != nil {
			slog.Warn("gpu ui: settings chrome upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.chromeGen = gen
		d.gpuUI.chromeKey = chromeKey
	}

	return d.presentGPUScrollList(gen, now, s.press, styleKey, card, list, v.rows, v.scroll, surface(1), true)
}

func (d *Display) tryGPUDrawerScroll(s scene, now time.Time, gen uint64) (time.Duration, bool) {
	r := d.r
	r.useFont()
	rows, _ := drawerRows(s)
	if len(rows) == 0 {
		return 0, false
	}
	panel := image.Rect(r.w-r.cardIn()-r.drawerW(), r.cardIn(), r.w-r.cardIn(), r.h-r.cardIn())
	list := image.Rect(panel.Min.X, panel.Min.Y+r.headerH(), panel.Max.X, panel.Max.Y-r.s(8))
	totalH := r.rowsHeight(panel, rows)
	if totalH <= list.Dy() || totalH > fxScrollMaxStripH {
		return 0, false
	}

	// Require a warm underDrawer background (normal draw populates it on open and after idle refresh).
	// While scrolling (including the first swipe after sitting open) or while a press is held, allow
	// up to 5 s before forcing a background refresh so gestures never stall or flicker mid-action.
	maxScroll := max(totalH-list.Dy(), 0)
	clampedScroll := min(max(s.drawerScroll, 0), maxScroll)
	underWindow := underFor
	scrollingNow := clampedScroll != d.gpuUI.lastScrollTo || s.press.on ||
		(!d.gpuUI.lastScrollAt.IsZero() && now.Sub(d.gpuUI.lastScrollAt) < 1500*time.Millisecond)
	if scrollingNow {
		underWindow = 5 * time.Second
	}
	ukey := underKey(s, r.dst.Rect)
	if r.under.gen == 0 || r.under.key != ukey || len(r.under.pix) != len(r.dst.Pix) ||
		now.Before(r.under.at) || now.Sub(r.under.at) >= underWindow {
		return 0, false
	}

	sk := skin()
	fk := r.faceKey()
	pack := skinPackOf(sk)
	ids := shownTabIDs()
	var tabsMask uint8
	for _, id := range ids {
		tabsMask |= 1 << uint(id)
	}
	// Strip style key intentionally excludes under.gen and header state so background refreshes
	// never re-render or re-upload the tall row strip.
	styleKey := fmt.Sprintf("drawer|%v|%v|%v|%v|%v|%v|%dx%d|%v|%s|%s|%p",
		walnut, amber, cream, dim, ember, dark(), r.w, r.h, fk, screenLang(), sk, pack)
	chromeKey := fmt.Sprintf("%s|%d|%d|%d|%v|%s|%v|%v",
		styleKey, r.under.gen, s.drawerTab, tabsMask, s.muted, s.linkDown, s.addonListening, s.unlitMute)

	if d.gpuUI.chromeGen != gen || d.gpuUI.chromeKey != chromeKey || d.gpuUI.chromeImg == nil {
		if d.gpuUI.chromeImg == nil || d.gpuUI.chromeImg.Rect != r.dst.Rect {
			d.gpuUI.chromeImg = image.NewRGBA(r.dst.Rect)
		}
		origDst := r.dst
		origPress := r.press
		r.dst = d.gpuUI.chromeImg
		copy(r.dst.Pix, r.under.pix)
		r.press.on = false
		r.marked = false
		r.pending = r.pending[:0]

		_, _, _ = r.drawerChrome(s, true)
		r.setPortalPill(image.Rectangle{})
		r.header(s)
		d.gpuUI.chromePortal = r.portalPillAt()
		d.gpuUI.chromeZones = append(d.gpuUI.chromeZones[:0], r.pending...)
		d.gpuUI.chromeTop = brightestRGBAFast(d.gpuUI.chromeImg)
		r.dst = origDst
		r.press = origPress

		if err := d.dev.SetFXTexture(fxTexChrome, d.gpuUI.chromeImg, false, 0, 0); err != nil {
			slog.Warn("gpu ui: drawer chrome upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.chromeGen = gen
		d.gpuUI.chromeKey = chromeKey
	}

	return d.presentGPUScrollList(gen, now, s.press, styleKey, panel, list, rows, s.drawerScroll, surface(2), false)
}

func hashRows(styleKey string, card, list image.Rectangle, bg color.RGBA, rows []settingRow) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeInt := func(v int) {
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		h.Write(buf[:])
	}
	h.Write([]byte(styleKey))
	writeInt(card.Min.X)
	writeInt(card.Min.Y)
	writeInt(card.Max.X)
	writeInt(card.Max.Y)
	writeInt(list.Min.Y)
	writeInt(list.Max.Y)
	h.Write([]byte{bg.R, bg.G, bg.B, bg.A})
	writeInt(len(rows))
	for _, row := range rows {
		writeInt(int(row.kind))
		h.Write([]byte(row.id))
		h.Write([]byte{0})
		h.Write([]byte(row.label))
		h.Write([]byte{0})
		h.Write([]byte(row.sub))
		h.Write([]byte{0})
		h.Write([]byte(row.value))
		h.Write([]byte{0})
		h.Write([]byte(row.button))
		h.Write([]byte{0})
		var flags byte
		if row.bold {
			flags |= 1
		}
		if row.on {
			flags |= 2
		}
		if row.rowTap {
			flags |= 4
		}
		if row.locked {
			flags |= 8
		}
		h.Write([]byte{flags, row.days, byte(row.role)})
		if row.mark != nil {
			h.Write([]byte(row.mark.name))
			h.Write([]byte{0})
			h.Write([]byte(row.mark.icon))
		}
		h.Write([]byte{0xff})
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func (d *Display) presentGPUScrollList(gen uint64, now time.Time, press pressView, styleKey string, card, list image.Rectangle, rows []settingRow, scroll int, bg color.RGBA, isSheet bool) (time.Duration, bool) {
	r := d.r
	skey := hashRows(styleKey, card, list, bg, rows)

	if d.gpuUI.stripGen != gen || d.gpuUI.stripKey != skey || d.gpuUI.stripImg == nil {
		totalH := r.rowsHeight(card, rows)
		if totalH <= list.Dy() || totalH > fxScrollMaxStripH {
			return 0, false
		}
		stripRect := image.Rect(card.Min.X, 0, card.Max.X, totalH)
		if d.gpuUI.stripImg == nil || d.gpuUI.stripImg.Rect != stripRect {
			d.gpuUI.stripImg = image.NewRGBA(stripRect)
		}
		// Render rows as premultiplied RGBA over transparent (0,0,0,0); fxScrollShader composites
		// fg.rgb + base*(1 - fg.a) over t0 so buttons/text match CPU exactly while card corners,
		// gradients, outlines and stationary textures stay intact.
		clear(d.gpuUI.stripImg.Pix)

		origDst := r.dst
		origPress := r.press
		r.dst = d.gpuUI.stripImg
		r.press.on = false
		r.pending = r.pending[:0]
		top := 0
		for i, row := range rows {
			rh := r.rowHeight(card, row)
			r.settingRow(card, top, row)
			if i < len(rows)-1 && row.kind != ctlHeading && rows[i+1].kind != ctlHeading {
				r.rule(card.Min.X+r.rowIn(), card.Max.X-r.rowIn(), top+rh, 0.6)
			}
			top += rh
		}
		d.gpuUI.stripZones = append(d.gpuUI.stripZones[:0], r.pending...)
		d.gpuUI.stripTop = brightestRGBAFast(d.gpuUI.stripImg)
		r.dst = origDst
		r.press = origPress

		if err := d.dev.SetFXTexture(fxTexList, d.gpuUI.stripImg, true, 0, 0); err != nil {
			slog.Warn("gpu ui: list strip upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.stripGen = gen
		d.gpuUI.stripKey = skey
		d.gpuUI.stripMax = max(totalH-list.Dy(), 0)
	}

	maxScroll := d.gpuUI.stripMax
	scroll = min(max(scroll, 0), maxScroll)

	// Publish shifted tap zones matching the final scroll position.
	r.pending = r.pending[:0]
	r.pending = append(r.pending, d.gpuUI.chromeZones...)
	dy := list.Min.Y - scroll
	for _, z := range d.gpuUI.stripZones {
		z.r = z.r.Add(image.Pt(0, dy)).Intersect(list)
		if !z.r.Empty() {
			r.pending = append(r.pending, z)
		}
	}
	// Resolve GPU press tint before swapping r.pending into r.zones.
	var pressRect image.Rectangle
	var pressAlpha float32
	var pressWake time.Duration
	if press.on {
		z, ok := zoneIn(r.pending, press.at, r.s(zoneSlop))
		if ok && z.kind != zoneDismiss && z.r.Dy() <= r.h/2 {
			if z.kind == zoneRow && press.down && !press.since.IsZero() && now.Sub(press.since) < fxRowPressDelay {
				// Finger just landed on a scrollable row: wait briefly before showing the tint so
				// starting a scroll swipe never flashes a dark highlight over the row.
				pressWake = fxRowPressDelay - now.Sub(press.since) + 5*time.Millisecond
			} else {
				pressRect = z.r
				pressAlpha = float32(pressTint)
			}
		}
	}

	r.zmu.Lock()
	r.zones, r.pending = r.pending, r.zones
	if isSheet {
		r.sheetFrames++
	}
	r.cardMax, r.pickMax = maxScroll, 0
	r.zmu.Unlock()

	fromScroll := float64(scroll)
	var everyMs, untilMs uint32
	animDur := float32(0)
	baseDur := float64(fxScrollAnimMs) / 1000.0
	if d.gpuUI.lastScrollKey == skey {
		cur := float64(d.gpuUI.lastScrollTo)
		prevDur := d.gpuUI.lastScrollDur
		if prevDur <= 0 {
			prevDur = baseDur
		}
		var dt float64
		inFlight := false
		if !d.gpuUI.lastScrollAt.IsZero() {
			dt = now.Sub(d.gpuUI.lastScrollAt).Seconds()
			if dt >= 0 && dt < prevDur {
				u := 1 - dt/prevDur
				ease := 1 - u*u*u
				cur = d.gpuUI.lastScrollFrom + (float64(d.gpuUI.lastScrollTo)-d.gpuUI.lastScrollFrom)*ease
				inFlight = true
			}
		}
		if d.gpuUI.lastScrollTo != scroll {
			fromScroll = cur
			everyMs = fxScrollStepMs
			untilMs = fxScrollAnimMs + fxScrollSlackMs
			animDur = float32(baseDur)
			d.gpuUI.lastScrollDur = baseDur
			d.gpuUI.lastScrollAt = now
		} else if inFlight && math.Abs(cur-float64(scroll)) > 0.5 {
			// An unrelated wake arrived mid-glide: finish the remaining ease smoothly instead of snapping.
			rem := prevDur - dt
			fromScroll = cur
			everyMs = fxScrollStepMs
			untilMs = uint32(rem*1000) + fxScrollSlackMs
			animDur = float32(rem)
			d.gpuUI.lastScrollDur = rem
			d.gpuUI.lastScrollAt = now
		}
	}
	d.gpuUI.lastScrollKey = skey
	d.gpuUI.lastScrollFrom = fromScroll
	d.gpuUI.lastScrollTo = scroll

	stripH := float32(d.gpuUI.stripImg.Rect.Dy())
	thumbH := max(float32(list.Dy())*float32(list.Dy())/stripH, float32(r.sf(30)))
	thumbCol := lerp(dim, cream, 0.2)
	params := [][4]float32{
		{float32(list.Min.X), float32(list.Min.Y), float32(list.Max.X), float32(list.Max.Y)},
		{float32(d.gpuUI.stripImg.Rect.Dx()), stripH, float32(maxScroll), float32(r.s(26))},
		{float32(fromScroll), float32(scroll), animDur, 0},
		{0, 0, 0, float32(list.Max.X - r.s(10))},
		{float32(r.sk() * 4), thumbH, float32(r.s(4)), float32(r.sf(10))},
		{float32(thumbCol.R) / 255, float32(thumbCol.G) / 255, float32(thumbCol.B) / 255, 1},
		{float32(pressRect.Min.X), float32(pressRect.Min.Y), float32(pressRect.Max.X), float32(pressRect.Max.Y)},
		{float32(cream.R) / 255, float32(cream.G) / 255, float32(cream.B) / 255, pressAlpha},
	}
	reads := uint32((1 << fxTexChrome) | (1 << fxTexList))
	top := max(d.gpuUI.chromeTop, d.gpuUI.stripTop)
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
	}
	if !d.dev.PresentFX(true, fxProgScroll, params, reads, everyMs, untilMs, top) {
		return 0, false
	}
	r.clearGPUOverlays(d.gpuUI.chromePortal)
	d.clockDrawn = ""
	next := 500 * time.Millisecond
	if d.dev.LiftBusy() {
		next = min(next, fxLiftPace)
	}
	if pressWake > 0 && pressWake < next {
		next = pressWake
	}
	return next, true
}

func weatherParticleTop(fx skyFx) int {
	switch fx {
	case fxSnow, fxHail, fxSleet:
		return 248
	case fxRain, fxPour:
		return 255 // glass raindrop specular highlights
	default:
		return 224
	}
}

func weatherBoundaryWait(s scene, now time.Time, remain time.Duration) time.Duration {
	var boundary time.Duration
	if minuteClock(s) {
		boundary = now.Truncate(time.Minute).Add(time.Minute).Sub(now)
	} else {
		boundary = now.Truncate(idleFrame).Add(idleFrame).Sub(now)
	}
	wait := min(4*time.Second, boundary)
	if remain > 0 && remain < wait {
		wait = remain
	}
	if wait < 16*time.Millisecond {
		wait = 16 * time.Millisecond
	}
	return wait
}

// tryGPUWeatherFX runs smooth 30 fps Mali-T720 weather particles (rain, pouring, snow, sleet, hail
// + refracting glass drops) over the kept clock backdrop (r.skyUnder) using OP_FX_ITEMS + self-timed
// OP_FX_PRESENT. Returns (nextWait, true) when handled.
func (d *Display) tryGPUWeatherFX(s scene, now time.Time, reuseCanvas bool) (time.Duration, bool) {
	if d.dev == nil || d.r == nil || len(d.shots) > 0 || !d.r.skyKept || d.r.skyUnder == nil {
		return 0, false
	}
	if !s.artFx.falls() || skyCovered(s) || skyOnPage(s) || rainbowHere(s) {
		return 0, false
	}
	if _, ok := d.r.packOverEvery(s); ok {
		return 0, false
	}
	if light, _ := cueOver(s); light && cueLit(s.cue) {
		return 0, false
	}
	gen := d.gpuUI.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuUI.weatherOK {
		return 0, false
	}

	w, h := d.r.skyUnder.Rect.Dx(), d.r.skyUnder.Rect.Dy()
	skipCanvas := reuseCanvas && d.gpuUI.weatherGen == gen && d.gpuUI.weatherBaseOK && d.dev.CanvasSeq() == d.gpuUI.weatherCanvasSeq
	if !skipCanvas {
		copy(d.r.dst.Pix, d.r.skyUnder.Pix)
		d.gpuUI.weatherTop = max(brightestRGBAFast(d.r.skyUnder), weatherParticleTop(s.artFx))
	}

	if d.gpuUI.weatherGen != gen || !d.gpuUI.weatherItemsOK || d.gpuUI.weatherFx != s.artFx || d.gpuUI.weatherW != w || d.gpuUI.weatherH != h {
		items := buildGPUWeatherItems(s.artFx, w, h, d.r.sk())
		if len(items) == 0 {
			return 0, false
		}
		d.gpuUI.weatherGen = gen
		d.gpuUI.weatherFx = s.artFx
		d.gpuUI.weatherW, d.gpuUI.weatherH = w, h
		d.gpuUI.weatherItems = items
		d.gpuUI.weatherItemsOK = true
	}
	tOff := float32(math.Mod(float64(time.Now().UnixMilli())/1000.0, 600.0))
	itemParams := [][4]float32{
		{float32(fxRainColor.R) / 255, float32(fxRainColor.G) / 255, float32(fxRainColor.B) / 255, tOff},
		{float32(fxSnowColor.R) / 255, float32(fxSnowColor.G) / 255, float32(fxSnowColor.B) / 255, 1},
	}
	if err := d.dev.SetFXItems(fxProgWeatherItems, 0, d.gpuUI.weatherItems, itemParams, 0); err != nil {
		slog.Warn("gpu ui: weather items upload failed; disabling for helper", "err", err)
		d.gpuUI.weatherOK = false
		d.gpuUI.weatherBaseOK = false
		return 0, false
	}

	remain := artStep - now.Sub(d.clockDrawnAt)
	nextWait := weatherBoundaryWait(s, now, remain)
	everyMs := uint32(fxWeatherStepMs)
	untilMs := uint32(nextWait.Milliseconds()) + 200
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	if !d.dev.PresentFX(skipCanvas, fxProgPassthrough, nil, 0, everyMs, untilMs, d.gpuUI.weatherTop) {
		d.gpuUI.weatherBaseOK = false
		return 0, false
	}
	d.gpuUI.weatherBaseOK = true
	d.gpuUI.weatherCanvasSeq = d.dev.CanvasSeq()
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return nextWait, true
}

func forecastMetaOf(s scene) forecastMetaKey {
	return forecastMetaKey{
		muted: s.muted, unlitMute: s.unlitMute, addonListening: s.addonListening,
		linkDown: s.linkDown, missed: s.missed, slideTrouble: s.slideshowTrouble,
		playingWord: playingWord(s), btConnected: s.bt.Connected,
	}
}

func (d *Display) tryGPUWeatherForecast(s scene, now time.Time) (time.Duration, bool) {
	gen := d.gpuUI.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuUI.weatherOK {
		return 0, false
	}
	r := d.r
	r.useFont()
	prevKey := d.gpuUI.forecastKey
	prevMeta := d.gpuUI.forecastMeta
	meta := forecastMetaOf(s)
	daysSame := forecastDaysEqual(d.gpuUI.forecastDays, s.forecast)

	r.clearGPUOverlays(image.Rectangle{})
	r.weatherPageKept(s)
	r.footer(s)
	r.header(s)
	w, h := r.dst.Rect.Dx(), r.dst.Rect.Dy()
	skipCanvas := d.gpuUI.weatherGen == gen && d.gpuUI.forecastBaseOK &&
		prevKey == r.weatherKey && prevMeta == meta && daysSame &&
		d.gpuUI.weatherFx == s.sky && d.dev.CanvasSeq() == d.gpuUI.forecastCanvasSeq
	if !skipCanvas {
		d.gpuUI.weatherTop = max(brightestRGBAFast(r.dst), weatherParticleTop(s.sky))
	}
	if d.gpuUI.weatherGen != gen || !d.gpuUI.weatherItemsOK || d.gpuUI.weatherFx != s.sky || d.gpuUI.weatherW != w || d.gpuUI.weatherH != h {
		items := buildGPUWeatherItems(s.sky, w, h, r.sk())
		if len(items) == 0 {
			return 0, false
		}
		d.gpuUI.weatherGen = gen
		d.gpuUI.weatherFx = s.sky
		d.gpuUI.weatherW, d.gpuUI.weatherH = w, h
		d.gpuUI.weatherItems = items
		d.gpuUI.weatherItemsOK = true
	}
	tOff := float32(math.Mod(float64(time.Now().UnixMilli())/1000.0, 600.0))
	itemParams := [][4]float32{
		{float32(fxRainColor.R) / 255, float32(fxRainColor.G) / 255, float32(fxRainColor.B) / 255, tOff},
		{float32(fxSnowColor.R) / 255, float32(fxSnowColor.G) / 255, float32(fxSnowColor.B) / 255, 1},
	}
	if err := d.dev.SetFXItems(fxProgWeatherItems, 0, d.gpuUI.weatherItems, itemParams, 0); err != nil {
		slog.Warn("gpu ui: forecast weather items upload failed; disabling for helper", "err", err)
		d.gpuUI.weatherOK = false
		d.gpuUI.forecastBaseOK = false
		return 0, false
	}
	nextWait := 4 * time.Second
	if untilMin := time.Until(now.Truncate(time.Minute).Add(time.Minute)); untilMin > 0 && untilMin < nextWait {
		nextWait = max(untilMin, 50*time.Millisecond)
	}
	d.mu.Lock()
	wu := d.weatherUntil
	d.mu.Unlock()
	if !wu.IsZero() {
		if left := wu.Sub(now); left > 0 && left < nextWait {
			nextWait = max(left, 50*time.Millisecond)
		}
	}
	everyMs := uint32(fxWeatherStepMs)
	untilMs := uint32(nextWait.Milliseconds()) + 200
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	if !d.dev.PresentFX(skipCanvas, fxProgPassthrough, nil, 0, everyMs, untilMs, d.gpuUI.weatherTop) {
		d.gpuUI.forecastBaseOK = false
		return 0, false
	}
	d.gpuUI.forecastKey = r.weatherKey
	d.gpuUI.forecastMeta = meta
	d.gpuUI.forecastDays = append(d.gpuUI.forecastDays[:0], s.forecast...)
	d.gpuUI.forecastBaseOK = true
	d.gpuUI.forecastCanvasSeq = d.dev.CanvasSeq()
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return nextWait, true
}

func buildGPUWeatherItems(fx skyFx, w, h int, k float64) [][12]float32 {
	fw, fh, fk := float32(w), float32(h), float32(max(k, 0.5))
	var items [][12]float32

	addRain := func(n int, speedMul, alpha float32) {
		for i := range n {
			x0 := float32(rnd(i, 1)) * fw
			y0 := float32(rnd(i, 2)) * fh
			vy := (520 + 280*float32(rnd(i, 3))) * fk * speedMul
			vx := (-70 - 45*float32(rnd(i, 4))) * fk * speedMul
			halfW := (1.1 + 0.7*float32(rnd(i, 5))) * fk
			halfH := (14 + 14*float32(rnd(i, 6))) * fk * speedMul
			a := alpha * (0.45 + 0.55*float32(rnd(i, 7)))
			items = append(items, [12]float32{
				x0, y0, vx, vy,
				halfW, halfH, 0, 0,
				0, a, 0, float32(i),
			})
		}
	}
	addGlass := func(n int, alpha float32) {
		for i := range n {
			x0 := float32(rnd(i+500, 1)) * fw
			y0 := float32(rnd(i+500, 2)) * fh * 0.9
			r0 := (2.5 + 11.0*float32(rnd(i+500, 3)*rnd(i+500, 4))) * fk
			period := 9.0 + 11.0*float32(rnd(i+500, 5))
			phase := float32(rnd(i+500, 6)) * period
			var vy, amp float32
			if r0 > 6.5*fk && rnd(i+500, 7) < 0.55 {
				vy = (18 + 26*float32(rnd(i+500, 8))) * fk
				amp = (3.5 + 3.0*float32(rnd(i+500, 9))) * fk
			}
			items = append(items, [12]float32{
				x0, y0, 0, vy,
				r0, r0, amp, period,
				2, alpha, phase, float32(rnd(i+500, 10) * 6.28),
			})
		}
	}
	addSnow := func(n int, hail bool, alpha float32) {
		for i := range n {
			x0 := float32(rnd(i+900, 1)) * fw
			y0 := float32(rnd(i+900, 2)) * fh
			var vy, vx, rad, amp, freq, hard float32
			if hail {
				vy = (480 + 220*float32(rnd(i+900, 3))) * fk
				vx = (-65 - 30*float32(rnd(i+900, 4))) * fk
				rad = (3.2 + 2.5*float32(rnd(i+900, 5))) * fk
				hard = 1
			} else {
				vy = (55 + 65*float32(rnd(i+900, 3))) * fk
				vx = (-12 + 24*float32(rnd(i+900, 4))) * fk
				rad = (2.2 + 3.6*float32(rnd(i+900, 5))) * fk
				amp = (12 + 22*float32(rnd(i+900, 6))) * fk
				freq = 0.8 + 1.1*float32(rnd(i+900, 7))
			}
			phase := float32(rnd(i+900, 8) * 6.28)
			a := alpha * (0.5 + 0.5*float32(rnd(i+900, 9)))
			items = append(items, [12]float32{
				x0, y0, vx, vy,
				rad, rad, amp, freq,
				1, a, phase, hard,
			})
		}
	}

	switch fx {
	case fxRain:
		addRain(75, 1.0, 0.55)
		addGlass(24, 0.85)
	case fxPour:
		addRain(135, 1.25, 0.7)
		addGlass(38, 0.95)
	case fxSnow:
		addSnow(95, false, 0.78)
	case fxSleet:
		addRain(55, 0.95, 0.48)
		addSnow(45, false, 0.65)
		addGlass(18, 0.75)
	case fxHail:
		addSnow(80, true, 0.82)
	}
	return items
}

func brightestRGBAFast(img *image.RGBA) int {
	if img == nil {
		return 255
	}
	pix := img.Pix
	var top byte
	for i := 0; i+2 < len(pix); i += 4 {
		if pix[i] > top {
			top = pix[i]
		}
		if pix[i+1] > top {
			top = pix[i+1]
		}
		if pix[i+2] > top {
			top = pix[i+2]
		}
		if top == 255 {
			return 255
		}
	}
	return int(top)
}
