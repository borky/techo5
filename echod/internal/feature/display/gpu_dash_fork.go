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

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
)

// Fork-only GPU Drawn Dashboard scroll compositor powered by the Unified GPU Layer Runtime
// (gpu_runtime_fork.go):
//   - t0 (fxSlotPage, fxOwnerDash): static dashboard backdrop (r.dashBackground), painted directly
//     into shared memfd and hole-punched (0 B Go heap, 0 B resident memfd).
//   - t1 (fxSlotStrip, fxOwnerDash): 2x-viewport tiled scroll ring (gpuScrollRing) painted lazily
//     per 256 px tile via dashVisMode=3 (0 B Go heap, 0 B resident memfd, NO 2560/3200 px height cap).
//   - Set 2 (fxProgQuadSDF): left-edge handle (2 SDF quads — eliminates the old 4 MB t2 ovImg!) +
//     GPU tile press highlight tint.
//   - Set 3 (fxProgOverlay): Mode B overlays + header pill whenever s.headerShown().
//   - 1:1 fingertip tracking while dragging, smooth 70 ms cubic ease-out on release.

type gpuDashState struct {
	bgGen uint64
	bgKey string
	bgTop int

	layoutGen   uint64
	layoutKey   [32]byte
	measureStr  string
	layoutTiles []dashTile
	totalH      int
	cols        int
	colW        int
	secTops     []int
	secBottoms  []int
	secCols     []int
	refusedKey  string
	refusedGen  uint64

	ring       gpuScrollRing
	anim       gpuScrollAnim
	slideStart time.Time
}

func (g *gpuUIState) resetDash(dev interface{ ReleaseFXTexture(uint32) }) {
	d := &g.dash
	d.slideStart = time.Time{}
	g.clearLastLive("dash")
	if d.bgGen == 0 && d.ring.gen == 0 && d.layoutGen == 0 &&
		g.texOwner[fxSlotPage] != fxOwnerDash && g.texOwner[fxSlotStrip] != fxOwnerDash {
		return
	}
	d.bgKey, d.bgGen, d.bgTop = "", 0, 0
	d.layoutGen, d.measureStr, d.layoutKey = 0, "", [32]byte{}
	d.layoutTiles, d.secTops, d.secBottoms, d.secCols, d.totalH = nil, nil, nil, nil, 0
	d.refusedKey, d.refusedGen = "", 0
	d.anim.reset()
	d.ring.reset(g, dev)
	if dev != nil {
		g.releaseOwned(dev, fxSlotPage, fxOwnerDash)
	}
}

func (d *Display) tryGPUDashboard(s scene, now time.Time, openingDash bool) (time.Duration, bool) {
	if !s.showDash || s.dashMode != config.DashboardDrawn || s.dashKbd.up ||
		(s.dashSheetUp() && s.dashClimate == nil) {
		d.gpuUI.resetDash(d.dev)
		return 0, false
	}
	if s.dashClimate != nil || s.showDrawer || s.dashAdjust.entity != "" || gpuTakeoverBlocked(s) || s.ytapp != nil ||
		s.showCamera || s.showAlert || s.showCalendar || s.addonPage != nil ||
		s.custom.name != "" || s.showCast || s.showDeck || s.showRadar || s.showWeather || s.eq != nil {
		return 0, false
	}
	// Clear any prior dashboard snapshot before eligibility checks so navigating from a tall GPU
	// dashboard to a short/lone-picture/loading CPU dashboard never leaves the old view in lastLive.
	d.gpuUI.clearLastLive("dash")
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
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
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
	styleStr := fmt.Sprintf("dash|%s|%v|%s|%s|%v|%v|%v|%v|%v|%v|%dx%d|%v|%s|%s|%p",
		s.dashPath, v.Theme, s.dashTiles, s.dashLayout,
		walnut, amber, cream, dim, ember, dark(), r.w, r.h, fk, screenLang(), sk, pack)
	measureStr := fmt.Sprintf("%s|%d|%d", styleStr, v.Version, len(v.Sections))

	ds := &d.gpuUI.dash
	if ds.refusedGen == gen && ds.refusedKey == measureStr {
		return 0, false
	}

	// Measure exact section placement & all content-space tile hit boxes via zero-pixel
	// dashVisMode=1. Separate layout geometry (geomKey) from per-tile content hashes so a Home
	// Assistant sensor tick that preserves section bounds only repaints the 1-2 affected tiles!
	if ds.layoutGen != gen || ds.measureStr != measureStr {
		r.dashVisMode = 1
		heights := make([]int, cols)
		secTops := make([]int, len(v.Sections))
		secBottoms := make([]int, len(v.Sections))
		secCols := make([]int, len(v.Sections))
		var tiles []dashTile
		for i, sec := range v.Sections {
			c := 0
			for j := range heights {
				if heights[j] < heights[c] {
					c = j
				}
			}
			x := area.Min.X + side + c*(colW+gap)
			y := heights[c] + gap
			secTops[i] = y
			secCols[i] = c
			h := r.section(sec, x, area.Min.Y+y, colW, pal, dashAdjusting{}, &tiles)
			secBottoms[i] = y + h
			heights[c] = y + h
		}
		r.dashVisMode = 0
		most := 0
		for _, h := range heights {
			most = max(most, h)
		}
		totalH := most + gap
		if totalH <= r.h {
			ds.refusedKey = measureStr
			ds.refusedGen = gen
			return 0, false
		}
		ds.refusedKey, ds.refusedGen = "", 0
		ds.layoutGen = gen
		ds.measureStr = measureStr
		ds.layoutKey = dashGeomKey(styleStr, totalH, cols, colW, secTops, secBottoms, secCols)
		ds.layoutTiles = tiles
		ds.secTops = secTops
		ds.secBottoms = secBottoms
		ds.secCols = secCols
		ds.totalH = totalH
		ds.cols = cols
		ds.colW = colW
	}

	// Upload static dashboard backdrop directly into memfd t0 (hole-punched after upload).
	bgKey := fmt.Sprintf("dashbg|%v|%v|%v|%p|%dx%d|%s|%p",
		pal.bg, dark(), v.Theme, s.slideshow, r.w, r.h, sk, pack)
	if ds.bgGen != gen || ds.bgKey != bgKey || d.gpuUI.texOwner[fxSlotPage] != fxOwnerDash {
		var btop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerDash, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			r.dst = dst
			r.dashSlideshow = s.slideshow
			r.dashBackground(pal)
			r.dashSlideshow = nil
			btop = brightestRGBAFast(dst)
			r.dst = origDst
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: dashboard bg surface paint failed", "err", err)
			return 0, false
		}
		ds.bgGen = gen
		ds.bgKey = bgKey
		ds.bgTop = btop
	}

	maxScroll := max(ds.totalH-r.h, 0)
	scroll := min(max(s.dashScroll, 0), maxScroll)
	fingerDown := s.press.down || d.edgeSwipe.isFingerDown()
	fromScroll, scrollDur, everyMs, untilMs := ds.anim.step(ds.layoutKey, scroll, fingerDown, now, 70)

	prefTileH, maxTex := preferredRingTileH(d.dev)
	tileH, _, _ := ringGeometry(r.h, ds.totalH, prefTileH, maxTex)
	shadowMargin := r.s(32)
	tileHash := func(tileK int) uint64 {
		return hashDashTile(v.Sections, ds.secTops, ds.secBottoms, ds.secCols, tileK, tileH, shadowMargin)
	}
	paintTile := func(tileDst *image.RGBA, tileK, cY0, cY1 int) {
		origDst := r.dst
		origPress := r.press
		origOnBackdrop := r.onBackdrop
		r.dst = tileDst
		r.dashVisMode = 3 // draw ONLY blocks intersecting tileDst.Rect (plus shadow margin)
		r.onBackdrop = true
		r.press.on = false
		r.dashSlideshow = s.slideshow
		var dummy []dashTile
		padY0 := cY0 - shadowMargin
		padY1 := cY1 + shadowMargin
		for i, sec := range v.Sections {
			if i < len(ds.secBottoms) && (ds.secBottoms[i] <= padY0 || ds.secTops[i] >= padY1) {
				continue
			}
			x := area.Min.X + side + ds.secCols[i]*(ds.colW+gap)
			y := area.Min.Y + ds.secTops[i]
			r.section(sec, x, y, ds.colW, pal, dashAdjusting{}, &dummy)
		}
		r.dashVisMode = 0
		r.onBackdrop = origOnBackdrop
		r.dashSlideshow = nil
		r.dst = origDst
		r.press = origPress
	}

	snapped, ok := ds.ring.sync(d, gen, fxSlotStrip, fxOwnerDash, ds.layoutKey, 0, r.w, r.h, ds.totalH, int(fromScroll), scroll, tileHash, paintTile)
	if !ok {
		return 0, false
	}
	if snapped {
		ds.anim.snap(scroll)
		fromScroll, scrollDur, everyMs, untilMs = float64(scroll), 0, 0, 0
	}

	var slideDistX, slideDur, slideElapsed, slideRem float32
	if s.press.on {
		ds.slideStart = time.Time{}
	} else if openingDash && scroll == 0 {
		ds.slideStart = now
		slideDistX = -float32(r.s(120))
		slideDur = float32(fxDashSlideMs) / 1000.0
		slideRem = slideDur
	} else if !ds.slideStart.IsZero() {
		fullDur := float64(fxDashSlideMs) / 1000.0
		elapsed := now.Sub(ds.slideStart).Seconds()
		if elapsed >= 0 && elapsed < fullDur-0.012 {
			slideDistX = -float32(r.s(120))
			slideDur = float32(fullDur)
			slideElapsed = float32(elapsed)
			slideRem = float32(fullDur - elapsed)
		} else {
			ds.slideStart = time.Time{}
		}
	}
	if slideDistX != 0 {
		everyMs = fxScrollStepMs
		untilMs = uint32(slideRem*1000) + fxScrollSlackMs
	}

	// Publish shifted tile rectangles covering the entire animated scroll range together with
	// active easing params so taps mid-ease hit the visually displayed tile coordinates.
	loContent := min(int(math.Floor(fromScroll)), scroll)
	hiContent := max(int(math.Ceil(fromScroll)), scroll) + r.h
	shifted := make([]dashTile, 0, len(ds.layoutTiles))
	for _, t := range ds.layoutTiles {
		if t.r.Max.Y > loContent && t.r.Min.Y < hiContent {
			t.r = t.r.Add(image.Pt(0, -scroll))
			shifted = append(shifted, t)
		}
	}
	r.setDashAnim(shifted, ds.totalH, newGPUAnimTouch(area, fromScroll, scroll, scrollDur, time.Now(), slideDistX, slideDur, slideElapsed))

	// Build Set 2 SDF shapes: left-edge dashboard handle (2 SDF quads!) + optional trailing tile
	// press highlight tint (excluded from live snapshots via snapshotDropSDFTail).
	var sdfQuads [][12]float32
	if !s.dashHide {
		hx, hy, half := r.s(dashHandleIn), r.h/2, r.s(dashHandleLong)/2
		bar := image.Rect(hx, hy-half, hx+r.s(dashHandleWide), hy+half)
		rim := color.RGBA{0x10, 0x10, 0x10, 0xff}
		ink := color.RGBA{0xb4, 0xb0, 0xaa, 0xff}
		if s.nightDim {
			ink = nightTone(ink)
		}
		outer := bar.Inset(-r.s(2))
		sdfQuads = append(sdfQuads,
			sdfRectItem(outer, rim, 1, float32(outer.Dx())*0.5, fxSDFFlagSlide),
			sdfRectItem(bar, ink, 1, float32(bar.Dx())*0.5, fxSDFFlagSlide),
		)
	}
	var pressWake time.Duration
	pressTail := 0
	var pressOnTimer bool
	if s.press.on && dashTimersOverlayActive(s) && !(s.showNotification && s.notifyPulse > 0) {
		origPress := r.press
		r.press = s.press
		pressOnTimer = r.pressOnTimers(r.planDashTimers(s, r.h))
		r.press = origPress
	}
	if s.press.on && !pressOnTimer {
		for _, t := range shifted {
			if s.press.at.In(t.r) && t.page == 0 {
				if s.press.down && !s.press.since.IsZero() && now.Sub(s.press.since) < fxRowPressDelay {
					pressWake = fxRowPressDelay - now.Sub(s.press.since) + 5*time.Millisecond
				} else {
					sdfQuads = append(sdfQuads, sdfRectItem(t.r, pal.text, float32(pressTint), float32(pal.rad), 0))
					pressTail = 1
				}
				break
			}
		}
	}

	quads := ds.ring.tileQuads(area, fromScroll, float64(scroll), fxQuadFlagScroll|fxQuadFlagSlide)
	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseMode:            fxBaseModeT0,
		baseReads:           1 << fxSlotPage,
		dim0:                1,
		dim1:                1,
		slideDistX:          slideDistX,
		slideDur:            slideDur,
		slideElapsed:        slideElapsed,
		list:                area,
		fromScroll:          fromScroll,
		toScroll:            scroll,
		scrollDur:           scrollDur,
		maxScroll:           maxScroll,
		set0Prog:            fxProgQuadT1,
		set0Reads:           1 << fxSlotStrip,
		set0TexW:            ds.ring.texW,
		set0TexH:            ds.ring.texH,
		set0Quads:           quads,
		sdfQuads:            sdfQuads,
		everyMs:             everyMs,
		untilMs:             untilMs,
		baseTop:             max(ds.bgTop, ds.ring.top),
		portalPill:          image.Rectangle{},
		clearAlerts:         true,
		forceHeader:         s.headerShown(),
		snapshotSource:      "dash",
		snapshotDropSDFTail: pressTail,
		animTarget:          animTargetDash,
	})
	if !ok {
		return 0, false
	}
	next := time.Second
	if dashTimersOverlayActive(s) {
		wait := time.Until(now.Truncate(idleFrame).Add(idleFrame))
		next = min(next, max(wait, 10*time.Millisecond))
	}
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	if slideDistX != 0 {
		next = min(next, time.Duration(slideRem*1000+20)*time.Millisecond)
	}
	if d.dev.LiftBusy() {
		next = min(next, fxLiftPace)
	}
	if pressWake > 0 && pressWake < next {
		next = pressWake
	}
	return next, true
}

func dashGeomKey(styleStr string, totalH, cols, colW int, secTops, secBottoms, secCols []int) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeInt := func(v int) {
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		h.Write(buf[:])
	}
	h.Write([]byte(styleStr))
	writeInt(totalH)
	writeInt(cols)
	writeInt(colW)
	writeInt(len(secTops))
	for i := range secTops {
		writeInt(secTops[i])
		writeInt(secBottoms[i])
		writeInt(secCols[i])
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

type fnv64 struct{ h uint64 }

func newFNV64() fnv64 { return fnv64{h: 14695981039346656037} }

func (f *fnv64) byte(b byte) {
	f.h ^= uint64(b)
	f.h *= 1099511628211
}

func (f *fnv64) bool(v bool) {
	if v {
		f.byte(1)
	} else {
		f.byte(0)
	}
}

func (f *fnv64) u64(v uint64) {
	for i := 0; i < 8; i++ {
		f.byte(byte(v))
		v >>= 8
	}
}

func (f *fnv64) str(s string) {
	for i := 0; i < len(s); i++ {
		f.byte(s[i])
	}
	f.byte(0xff)
}

func (f *fnv64) rgba(c color.RGBA) {
	f.byte(c.R)
	f.byte(c.G)
	f.byte(c.B)
	f.byte(c.A)
}

func (f *fnv64) dashTile(t dashboard.Tile) {
	f.str(t.Entity)
	f.str(t.Name)
	f.str(t.Icon)
	f.str(t.Value)
	f.bool(t.On)
	f.bool(t.Gone)
	f.bool(t.Switch)
	f.rgba(t.Color)
	f.bool(t.Wide)
	f.u64(uint64(t.High))
	if t.Adjust != nil {
		f.byte(1)
		f.str(t.Adjust.Entity)
		f.str(t.Adjust.Kind)
		f.u64(math.Float64bits(t.Adjust.Value))
		f.u64(math.Float64bits(t.Adjust.Min))
		f.u64(math.Float64bits(t.Adjust.Max))
		f.u64(math.Float64bits(t.Adjust.Step))
	} else {
		f.byte(0)
	}
}

func (f *fnv64) dashPicture(p dashboard.Picture) {
	f.str(p.Name)
	f.bool(p.TooLarge)
	f.bool(p.Failed)
	f.u64(uint64(p.Shape.X))
	f.u64(uint64(p.Shape.Y))
	if p.Image != nil {
		b := p.Image.Bounds()
		f.str(fmt.Sprintf("%p|%d,%d,%d,%d", p.Image, b.Min.X, b.Min.Y, b.Max.X, b.Max.Y))
	} else {
		f.byte(0)
	}
	f.u64(uint64(len(p.Elements)))
	for _, el := range p.Elements {
		f.u64(math.Float64bits(el.X))
		f.u64(math.Float64bits(el.Y))
		f.u64(math.Float64bits(el.W))
		f.u64(math.Float64bits(el.H))
		f.u64(math.Float64bits(el.ShiftX))
		f.u64(math.Float64bits(el.ShiftY))
		f.str(el.Icon)
		f.str(el.Label)
		f.bool(el.On)
		f.bool(el.Gone)
		f.str(el.Entity)
		f.rgba(el.Color)
		f.bool(el.Hidden)
	}
}

// hashDashTile hashes ONLY the dashboard sections whose vertical extent (plus shadow margin)
// intersects tile tileK, so a sensor update in one room never dirties unrelated ring tiles.
func hashDashTile(sections []dashboard.Section, secTops, secBottoms, secCols []int, tileK, tileH, shadowMargin int) uint64 {
	h := newFNV64()
	h.u64(uint64(tileK))
	h.u64(uint64(tileH))
	cY0 := tileK*tileH - shadowMargin
	cY1 := (tileK+1)*tileH + shadowMargin
	for i, sec := range sections {
		if i < len(secBottoms) && (secBottoms[i] <= cY0 || secTops[i] >= cY1) {
			continue
		}
		h.u64(uint64(i))
		if i < len(secTops) {
			h.u64(uint64(secTops[i]))
			h.u64(uint64(secCols[i]))
		}
		h.u64(uint64(len(sec.Blocks)))
		for _, b := range sec.Blocks {
			h.str(b.Heading)
			h.str(b.Right)
			h.str(b.Title)
			h.u64(uint64(b.Columns))
			h.rgba(b.Color)
			h.u64(uint64(len(b.Tiles)))
			for _, t := range b.Tiles {
				h.dashTile(t)
			}
			h.u64(uint64(len(b.Rows)))
			for _, t := range b.Rows {
				h.dashTile(t)
			}
			h.u64(uint64(len(b.Text)))
			for _, s := range b.Text {
				h.str(s)
			}
			h.u64(uint64(len(b.Marked)))
			for _, m := range b.Marked {
				h.str(m.Kind)
				h.u64(uint64(m.Level))
				h.u64(uint64(len(m.Runs)))
				for _, run := range m.Runs {
					h.str(run.Text)
					h.bool(run.Bold)
				}
			}
			if b.Graph != nil {
				h.byte(1)
				h.str(b.Graph.Name)
				h.str(b.Graph.Icon)
				h.str(b.Graph.Value)
				h.rgba(b.Graph.Color)
				h.u64(uint64(b.Graph.High))
				h.u64(uint64(len(b.Graph.Points)))
				for _, pt := range b.Graph.Points {
					h.u64(math.Float64bits(pt))
				}
			} else {
				h.byte(0)
			}
			if b.Gauge != nil {
				h.byte(1)
				h.str(b.Gauge.Name)
				h.str(b.Gauge.Value)
				h.u64(math.Float64bits(b.Gauge.Frac))
				h.str(b.Gauge.Severity)
			} else {
				h.byte(0)
			}
			if b.Forecast != nil {
				h.byte(1)
				h.bool(b.Forecast.Current)
				h.str(b.Forecast.Name)
				h.str(b.Forecast.Icon)
				h.str(b.Forecast.Condition)
				h.str(b.Forecast.Temp)
				h.bool(b.Forecast.Gone)
				h.bool(b.Forecast.Hourly)
				h.u64(uint64(b.Forecast.Max))
				h.u64(uint64(len(b.Forecast.Days)))
				for _, day := range b.Forecast.Days {
					h.u64(uint64(day.When.Unix()))
					h.str(day.Condition)
					h.u64(math.Float64bits(day.High))
					h.u64(math.Float64bits(day.Low))
					h.u64(uint64(day.Rain))
					h.bool(day.HasHigh)
					h.bool(day.HasLow)
					h.bool(day.Night)
				}
			} else {
				h.byte(0)
			}
			if b.Picture != nil {
				h.byte(1)
				h.dashPicture(*b.Picture)
			} else {
				h.byte(0)
			}
			h.u64(uint64(len(b.Pictures)))
			for _, pic := range b.Pictures {
				h.dashPicture(pic)
			}
		}
	}
	if h.h == 0 {
		return 1
	}
	return h.h
}
