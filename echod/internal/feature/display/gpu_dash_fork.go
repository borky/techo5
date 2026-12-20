//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"log/slog"
	"math"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
)

// Fork-only GPU Drawn Dashboard scroll compositor:
//   - t0 (fxTexChrome): static dashboard backdrop (r.dashBackground)
//   - t1 (fxTexList): premultiplied RGBA tall strip of all dashboard sections/tiles
//   - t2 (fxTexOverlay): premultiplied RGBA static overlays (left handle + header pill)
//   - Composites scrolled tiles over the backdrop at 60 fps with cubic ease-out and GPU tile press
//     feedback. Live dimmer sliding (s.dashAdjust) uses the CPU + card_keep path so the tile's live
//     percentage/temperature label and fill-under-text match CPU exactly.

// fxDashShader uniforms:
//
//	p[0] = (stripW, stripH, fromScroll, toScroll)
//	p[1] = (animDur, pressRad, ovMaxX, ovMaxY)
//	p[2] = (pressX0, pressY0, pressX1, pressY1)
//	p[3] = (pressR, pressG, pressB, pressAlpha)
const fxDashShader = `
float rrectSDF(vec2 c, vec4 b, float rad) {
	vec2 hs = (b.zw - b.xy) * 0.5;
	float r = min(rad, min(hs.x, hs.y));
	vec2 q = abs(c - (b.xy + hs)) - (hs - vec2(r));
	return length(max(q, 0.0)) + min(max(q.x, q.y), 0.0) - r;
}

vec3 fx(vec2 c) {
	float dur = p[1].x;
	float t = dur > 0.001 ? clamp(since / dur, 0.0, 1.0) : 1.0;
	float u = 1.0 - t;
	float ease = 1.0 - u * u * u;
	float scroll = mix(p[0].z, p[0].w, ease);

	vec4 fg = vec4(0.0);
	float sy = c.y + scroll;
	if (sy >= 0.0 && sy < p[0].y && c.x >= 0.0 && c.x < p[0].x) {
		fg = texture2D(t1, vec2(c.x / p[0].x, sy / p[0].y));
	}
	vec3 col;
	if (fg.a >= 0.996) {
		col = fg.rgb;
	} else {
		vec3 bg = texture2D(t0, c / csize).rgb;
		col = fg.a > 0.001 ? clamp(fg.rgb + bg * (1.0 - fg.a), 0.0, 1.0) : bg;
	}

	// GPU tile press tint.
	vec4 pb = p[2];
	float pa = p[3].w;
	if (pa > 0.001 && c.x >= pb.x && c.x < pb.z && c.y >= pb.y && c.y < pb.w) {
		float d = rrectSDF(c, pb, p[1].y);
		float cov = clamp(0.5 - d, 0.0, 1.0) * pa;
		col = mix(col, p[3].rgb, cov);
	}

	// Static overlays (left-edge dashboard handle + header privacy/link pill), bounded to save bandwidth.
	if (c.x < p[1].z || c.y < p[1].w) {
		vec4 ov = texture2D(t2, c / csize);
		if (ov.a > 0.001) {
			col = clamp(ov.rgb + col * (1.0 - ov.a), 0.0, 1.0);
		}
	}
	return col;
}
`

type gpuDashState struct {
	bgGen uint64
	bgKey string
	bgImg *image.RGBA
	bgTop int

	stripGen   uint64
	stripKey   string
	stripImg   *image.RGBA
	stripTiles []dashTile
	stripH     int
	stripTop   int
	refusedKey string
	refusedGen uint64

	ovGen      uint64
	ovKey      string
	ovImg      *image.RGBA
	portalPill image.Rectangle

	lastKey  string
	lastFrom float64
	lastTo   int
	lastDur  float64
	lastAt   time.Time
}

func (g *gpuUIState) resetDash(dev interface{ ReleaseFXTexture(uint32) }) {
	d := &g.dash
	if d.bgImg == nil && d.stripImg == nil && d.ovImg == nil {
		return
	}
	d.bgImg, d.bgKey, d.bgGen = nil, "", 0
	d.stripImg, d.stripKey, d.stripTiles, d.stripGen = nil, "", nil, 0
	d.refusedKey, d.refusedGen = "", 0
	d.ovImg, d.ovKey, d.ovGen = nil, "", 0
	d.lastKey = ""
	if dev != nil {
		g.releaseOwned(dev, fxTexChrome, fxOwnerDash)
		g.releaseOwned(dev, fxTexList, fxOwnerDash)
		g.releaseOwned(dev, fxTexOverlay, fxOwnerDash)
	}
}

func dashMaxStripH(w int) int {
	if w <= 960 {
		return 2560 // keep GPU + Go strip footprint modest on 1 GB boards
	}
	return 3200
}

func (d *Display) tryGPUDashboard(s scene, now time.Time) (time.Duration, bool) {
	if !s.showDash || s.dashMode != config.DashboardDrawn || s.dashSheetUp() || s.showDrawer || s.dashKbd.up {
		d.gpuUI.resetDash(d.dev)
		return 0, false
	}
	if s.dashAdjust.entity != "" || gpuTakeoverBlocked(s) || s.ytapp != nil || s.showCamera || s.showAlert || s.showCalendar ||
		s.addonPage != nil || s.custom.name != "" || s.showCast || s.showDeck || s.showRadar ||
		s.showWeather || s.eq != nil {
		return 0, false
	}
	v := s.drawn
	if len(v.Sections) == 0 {
		return 0, false
	}
	if _, ok := lonePicture(v); ok {
		return 0, false
	}
	if s.dashTiles == "fill" {
		if _, ok := loneCard(v); ok {
			return 0, false
		}
		if _, ok := fewTiles(v); ok {
			return 0, false
		}
	}
	// Frosted skin packs run WCAG 4.5:1 contrast checks against exact backdrop pixels; keep them on
	// the CPU frost + card_keep path so readability stays exact.
	if p := skinPack(); p != nil && p.Card.Blur > 0 {
		return 0, false
	}
	gen := d.gpuUI.ensureDashProgram(d.dev)
	if gen == 0 {
		return 0, false
	}

	r := d.r
	r.useFont()
	pal := r.palette(v.Theme)
	area := r.dst.Rect

	r.bigTiles = s.dashTiles == "large" || s.dashTiles == "fill"
	r.nameBelow = s.dashLayout == "below"
	side, gap := r.s(dashSide), r.s(dashGap)
	width := area.Dx() - 2*side
	cols := max(1, (width+gap)/(r.s(sectionMinW)+gap))
	if r.bigTiles {
		cols = max(1, min(cols, len(v.Sections)))
	}
	colW := (width - gap*(cols-1)) / cols

	sk := skin()
	pack := skinPackOf(sk)
	fk := r.faceKey()
	stripKey := fmt.Sprintf("dash|%d|%d|%v|%s|%s|%v|%v|%v|%v|%v|%v|%dx%d|%v|%s|%s|%p",
		v.Version, len(v.Sections), v.Theme, s.dashTiles, s.dashLayout,
		walnut, amber, cream, dim, ember, dark(), r.w, r.h, fk, screenLang(), sk, pack)

	// Avoid re-measuring a short or oversized dashboard on every frame.
	if d.gpuUI.dash.refusedGen == gen && d.gpuUI.dash.refusedKey == stripKey {
		return 0, false
	}

	// Only activate GPU dashboard strip if the dashboard actually scrolls and fits within the RAM cap.
	if d.gpuUI.dash.stripGen != gen || d.gpuUI.dash.stripKey != stripKey || d.gpuUI.dash.stripImg == nil ||
		d.gpuUI.texOwner[fxTexList] != fxOwnerDash {
		// Measure exact height using dashVisMode=1 (never mutating r.h, so no data race with touch
		// and picture-elements/graphHeight compute identical heights to CPU).
		r.dashVisMode = 1
		heights := make([]int, cols)
		var dummy []dashTile
		for _, sec := range v.Sections {
			c := 0
			for i := range heights {
				if heights[i] < heights[c] {
					c = i
				}
			}
			x := area.Min.X + side + c*(colW+gap)
			y := heights[c] + gap
			h := r.section(sec, x, area.Min.Y+y, colW, pal, dashAdjusting{}, &dummy)
			heights[c] = y + h
		}
		r.dashVisMode = 0
		most := 0
		for _, h := range heights {
			most = max(most, h)
		}
		totalH := most + gap
		if totalH <= r.h || totalH > gpuMaxTexLimit(d.dev, dashMaxStripH(r.w)) {
			d.gpuUI.dash.refusedKey = stripKey
			d.gpuUI.dash.refusedGen = gen
			return 0, false
		}
		d.gpuUI.dash.refusedKey, d.gpuUI.dash.refusedGen = "", 0

		// Render all sections into a transparent premultiplied RGBA strip using dashVisMode=2.
		stripRect := image.Rect(0, 0, r.w, totalH)
		if d.gpuUI.dash.stripImg == nil || d.gpuUI.dash.stripImg.Rect != stripRect {
			d.gpuUI.dash.stripImg = image.NewRGBA(stripRect)
		}
		clear(d.gpuUI.dash.stripImg.Pix)

		origDst := r.dst
		origPress := r.press
		origOnBackdrop := r.onBackdrop
		r.dst = d.gpuUI.dash.stripImg
		r.dashVisMode = 2
		r.onBackdrop = true // matches dashPage's frostBegin() so skins with card.glow render identically
		r.press.on = false
		r.dashSlideshow = s.slideshow

		heights = make([]int, cols)
		var tiles []dashTile
		for _, sec := range v.Sections {
			c := 0
			for i := range heights {
				if heights[i] < heights[c] {
					c = i
				}
			}
			x := area.Min.X + side + c*(colW+gap)
			y := heights[c] + gap
			h := r.section(sec, x, area.Min.Y+y, colW, pal, dashAdjusting{}, &tiles)
			heights[c] = y + h
		}
		r.dashVisMode = 0
		r.onBackdrop = origOnBackdrop
		r.dashSlideshow = nil
		r.dst = origDst
		r.press = origPress

		d.gpuUI.dash.stripTop = brightestRGBAFast(d.gpuUI.dash.stripImg)
		if err := d.dev.SetFXTexture(fxTexList, d.gpuUI.dash.stripImg, true, 0, 0); err != nil {
			slog.Warn("gpu ui: dashboard strip upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexList, fxOwnerDash)
		d.gpuUI.dash.stripGen = gen
		d.gpuUI.dash.stripKey = stripKey
		d.gpuUI.dash.stripTiles = tiles
		d.gpuUI.dash.stripH = totalH
	}

	// Upload static dashboard backdrop into t0 when changed or displaced.
	bgKey := fmt.Sprintf("dashbg|%v|%v|%v|%p|%dx%d|%s|%p",
		pal.bg, dark(), v.Theme, s.slideshow, r.w, r.h, sk, pack)
	if d.gpuUI.dash.bgGen != gen || d.gpuUI.dash.bgKey != bgKey || d.gpuUI.dash.bgImg == nil ||
		d.gpuUI.texOwner[fxTexChrome] != fxOwnerDash {
		if d.gpuUI.dash.bgImg == nil || d.gpuUI.dash.bgImg.Rect != r.dst.Rect {
			d.gpuUI.dash.bgImg = image.NewRGBA(r.dst.Rect)
		}
		origDst := r.dst
		r.dst = d.gpuUI.dash.bgImg
		r.dashSlideshow = s.slideshow
		r.dashBackground(pal)
		r.dashSlideshow = nil
		r.dst = origDst
		d.gpuUI.dash.bgTop = brightestRGBAFast(d.gpuUI.dash.bgImg)
		if err := d.dev.SetFXTexture(fxTexChrome, d.gpuUI.dash.bgImg, false, 0, 0); err != nil {
			slog.Warn("gpu ui: dashboard bg upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexChrome, fxOwnerDash)
		d.gpuUI.dash.bgGen = gen
		d.gpuUI.dash.bgKey = bgKey
	}

	// Upload static overlay (left-edge handle + header pill) into t2 when changed or displaced.
	ovKey := fmt.Sprintf("dashov|%v|%v|%v|%s|%v|%v|%v|%v|%dx%d|%v|%s|%s",
		s.dashHide, s.nightDim, s.muted, s.linkDown, s.addonListening, s.unlitMute, s.micOffSaid(), dark(), r.w, r.h, fk, screenLang(), sk)
	if d.gpuUI.dash.ovGen != gen || d.gpuUI.dash.ovKey != ovKey || d.gpuUI.dash.ovImg == nil ||
		d.gpuUI.texOwner[fxTexOverlay] != fxOwnerDash {
		if d.gpuUI.dash.ovImg == nil || d.gpuUI.dash.ovImg.Rect != r.dst.Rect {
			d.gpuUI.dash.ovImg = image.NewRGBA(r.dst.Rect)
		}
		clear(d.gpuUI.dash.ovImg.Pix)
		origDst := r.dst
		origPress := r.press
		r.dst = d.gpuUI.dash.ovImg
		r.press.on = false
		r.setPortalPill(image.Rectangle{})
		r.dashHandle(s)
		r.header(s)
		d.gpuUI.dash.portalPill = r.portalPillAt()
		r.dst = origDst
		r.press = origPress
		if err := d.dev.SetFXTexture(fxTexOverlay, d.gpuUI.dash.ovImg, false, 0, 0); err != nil {
			slog.Warn("gpu ui: dashboard overlay upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexOverlay, fxOwnerDash)
		d.gpuUI.dash.ovGen = gen
		d.gpuUI.dash.ovKey = ovKey
	}

	maxScroll := max(d.gpuUI.dash.stripH-r.h, 0)
	scroll := min(max(s.dashScroll, 0), maxScroll)

	// Publish shifted tile rectangles for touch/drag/tap handling.
	shifted := make([]dashTile, 0, len(d.gpuUI.dash.stripTiles))
	for _, t := range d.gpuUI.dash.stripTiles {
		t.r = t.r.Add(image.Pt(0, -scroll))
		if t.r.Max.Y > 0 && t.r.Min.Y < r.h {
			shifted = append(shifted, t)
		}
	}
	r.setDash(shifted, d.gpuUI.dash.stripH)

	// Resolve GPU tile press tint (with 90 ms scroll-start defer while finger is down).
	var pressRect image.Rectangle
	var pressAlpha float32
	var pressWake time.Duration
	if s.press.on {
		for _, t := range shifted {
			if s.press.at.In(t.r) && t.page == 0 {
				if s.press.down && !s.press.since.IsZero() && now.Sub(s.press.since) < fxRowPressDelay {
					pressWake = fxRowPressDelay - now.Sub(s.press.since) + 5*time.Millisecond
				} else {
					pressRect = t.r
					pressAlpha = float32(pressTint)
				}
				break
			}
		}
	}

	// Smooth 60 fps cubic ease-out on scroll changes (continuous across rapid drag steps).
	fromScroll := float64(scroll)
	var everyMs, untilMs uint32
	animDur := float32(0)
	const dashEaseMs = 70
	baseDur := float64(dashEaseMs) / 1000.0
	if d.gpuUI.dash.lastKey == stripKey {
		cur := float64(d.gpuUI.dash.lastTo)
		prevDur := d.gpuUI.dash.lastDur
		if prevDur <= 0 {
			prevDur = baseDur
		}
		var dt float64
		inFlight := false
		if !d.gpuUI.dash.lastAt.IsZero() {
			dt = now.Sub(d.gpuUI.dash.lastAt).Seconds()
			if dt >= 0 && dt < prevDur {
				u := 1 - dt/prevDur
				ease := 1 - u*u*u
				cur = d.gpuUI.dash.lastFrom + (float64(d.gpuUI.dash.lastTo)-d.gpuUI.dash.lastFrom)*ease
				inFlight = true
			}
		}
		if d.gpuUI.dash.lastTo != scroll {
			fromScroll = cur
			everyMs = fxScrollStepMs
			untilMs = dashEaseMs + fxScrollSlackMs
			animDur = float32(baseDur)
			d.gpuUI.dash.lastDur = baseDur
			d.gpuUI.dash.lastAt = now
		} else if inFlight && math.Abs(cur-float64(scroll)) > 0.5 {
			rem := prevDur - dt
			fromScroll = cur
			everyMs = fxScrollStepMs
			untilMs = uint32(rem*1000) + fxScrollSlackMs
			animDur = float32(rem)
			d.gpuUI.dash.lastDur = rem
			d.gpuUI.dash.lastAt = now
		}
	}
	d.gpuUI.dash.lastKey = stripKey
	d.gpuUI.dash.lastFrom = fromScroll
	d.gpuUI.dash.lastTo = scroll

	var ovMaxX, ovMaxY float32
	if !s.dashHide {
		ovMaxX = float32(r.s(48))
	}
	if s.micOffSaid() || s.linkDown != linkUp || s.addonListening {
		ovMaxY = float32(r.s(96))
	}
	params := [][4]float32{
		{float32(d.gpuUI.dash.stripImg.Rect.Dx()), float32(d.gpuUI.dash.stripImg.Rect.Dy()), float32(fromScroll), float32(scroll)},
		{animDur, float32(pal.rad), ovMaxX, ovMaxY},
		{float32(pressRect.Min.X), float32(pressRect.Min.Y), float32(pressRect.Max.X), float32(pressRect.Max.Y)},
		{float32(pal.text.R) / 255, float32(pal.text.G) / 255, float32(pal.text.B) / 255, pressAlpha},
	}
	reads := uint32((1 << fxTexChrome) | (1 << fxTexList) | (1 << fxTexOverlay))
	top := max(d.gpuUI.dash.bgTop, d.gpuUI.dash.stripTop)
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
	}
	nextCap, ok := d.presentFXModeB(s, gen, fxProgDash, params, reads, everyMs, untilMs, top, d.gpuUI.dash.portalPill, true, false, false)
	if !ok {
		return 0, false
	}
	next := time.Second
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	if d.dev.LiftBusy() {
		next = min(next, fxLiftPace)
	}
	if pressWake > 0 && pressWake < next {
		next = pressWake
	}
	return next, true
}
