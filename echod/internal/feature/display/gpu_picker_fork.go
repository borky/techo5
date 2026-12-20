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
)

// Fork-only GPU 60 fps scrolling for:
//   1. Scrollable Settings & Drawer dropdown pickers (Timezone, Theme, Skin, Language, Radio Source,
//      Wake Word, etc.) using fxProgScroll with lazy viewport-first option rendering in t1.
//   2. Music Library vertical scrolling (library_draw.go) using fxProgScroll with static header/tab
//      chrome in t0 and premultiplied block strip in t1.

type gpuPickerState struct {
	chromeGen    uint64
	chromeKey    string
	chromeImg    *image.RGBA
	chromePortal image.Rectangle
	chromeTop    int

	stripGen       uint64
	stripKey       [32]byte
	stripImg       *image.RGBA
	stripTexW      int
	stripTexH      int
	stripTotalH    int
	stripOptH      int
	stripPaintedLo int
	stripPaintedHi int
	stripZones     []zone
	stripMax       int
	stripTop       int

	lastKey  [32]byte
	lastFrom float64
	lastTo   int
	lastDur  float64
	lastAt   time.Time
}

type gpuLibraryState struct {
	chromeGen    uint64
	chromeKey    string
	chromeImg    *image.RGBA
	chromeZone   []mediaZone
	chromePortal image.Rectangle
	chromeTop    int

	stripGen   uint64
	stripKey   string
	stripImg   *image.RGBA
	stripH     int
	stripZones []mediaZone
	stripRowMx []int
	stripTop   int
	refusedKey string
	refusedGen uint64

	lastKey  string
	lastFrom float64
	lastTo   int
	lastDur  float64
	lastAt   time.Time
}

func (g *gpuUIState) resetPicker(dev interface{ ReleaseFXTexture(uint32) }) {
	p := &g.picker
	if p.chromeImg == nil && p.stripImg == nil &&
		g.texOwner[fxTexChrome] != fxOwnerPicker && g.texOwner[fxTexList] != fxOwnerPicker {
		return
	}
	p.chromeImg, p.chromeKey, p.chromeGen = nil, "", 0
	p.stripImg, p.stripKey, p.stripGen = nil, [32]byte{}, 0
	p.stripTexW, p.stripTexH, p.stripPaintedLo, p.stripPaintedHi = 0, 0, 0, 0
	p.stripZones = nil
	p.lastKey = [32]byte{}
	if dev != nil {
		g.releaseOwned(dev, fxTexChrome, fxOwnerPicker)
		g.releaseOwned(dev, fxTexList, fxOwnerPicker)
	}
}

func (g *gpuUIState) resetLibrary(dev interface{ ReleaseFXTexture(uint32) }) {
	l := &g.library
	if l.chromeImg == nil && l.stripImg == nil &&
		g.texOwner[fxTexChrome] != fxOwnerLibrary && g.texOwner[fxTexList] != fxOwnerLibrary {
		return
	}
	l.chromeImg, l.chromeKey, l.chromeGen, l.chromeZone = nil, "", 0, nil
	l.stripImg, l.stripKey, l.stripGen, l.stripZones, l.stripRowMx = nil, "", 0, nil, nil
	l.refusedKey, l.refusedGen = "", 0
	l.lastKey = ""
	if dev != nil {
		g.releaseOwned(dev, fxTexChrome, fxOwnerLibrary)
		g.releaseOwned(dev, fxTexList, fxOwnerLibrary)
	}
}

func hashPickerOpts(styleKey string, p pickerView, card, list image.Rectangle) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeInt := func(v int) {
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		h.Write(buf[:])
	}
	h.Write([]byte(styleKey))
	h.Write([]byte(p.title))
	h.Write([]byte{0})
	writeInt(p.cur)
	writeInt(card.Min.X)
	writeInt(card.Max.X)
	writeInt(list.Min.Y)
	writeInt(list.Max.Y)
	writeInt(len(p.opts))
	for i, o := range p.opts {
		h.Write([]byte(o))
		h.Write([]byte{0})
		if i < len(p.swatches) {
			sw := p.swatches[i]
			h.Write([]byte{sw[0].R, sw[0].G, sw[0].B, sw[1].R, sw[1].G, sw[1].B})
		}
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// tryGPUPicker accelerates scrollable Settings & Drawer dropdown pickers at 60 fps using
// fxProgScroll with lazy viewport-first option rendering in t1.
func (d *Display) tryGPUPicker(s scene, now time.Time, gen uint64, isSheet bool) (time.Duration, bool) {
	pickID := s.drawerPick
	rawScroll := s.pickScroll
	if isSheet {
		pickID = s.sheet.picker
		rawScroll = s.sheet.pickScroll
	}
	if pickID == "" {
		return 0, false
	}
	sv := s.view()
	pv, ok := pickerFor(pickID, sv)
	if !ok || len(pv.opts) <= pickScrollOver {
		return 0, false
	}

	r := d.r
	r.useFont()
	fc := r.faces()
	optH, pad, titleH, gap := r.s(54), r.s(18), r.s(62), r.s(8)
	n := len(pv.opts)
	totalH := n * optH
	if totalH > gpuMaxTexLimit(d.dev, fxScrollMaxStripH) {
		return 0, false
	}
	optW := r.s(640)
	if tw := r.width(fc.header, pv.title) + r.s(12); optW < tw {
		optW = tw
	}
	w := optW + 2*pad
	h := titleH + pickRows*optH + pad
	card := image.Rect((r.w-w)/2, (r.h-h)/2, (r.w+w)/2, (r.h+h)/2)
	list := image.Rect(card.Min.X+r.s(4), card.Min.Y+titleH, card.Max.X+r.s(2), card.Min.Y+titleH+pickRows*optH)
	maxScroll := max(totalH-list.Dy(), 0)
	if maxScroll == 0 {
		return 0, false
	}

	// For Drawer pickers, require a warm underDrawer backdrop.
	ukey := ""
	if !isSheet {
		ukey = underKey(s, r.dst.Rect)
		if r.under.gen == 0 || r.under.key != ukey || len(r.under.pix) != len(r.dst.Pix) ||
			now.Before(r.under.at) || now.Sub(r.under.at) >= 5*time.Second {
			return 0, false
		}
	}

	sk := skin()
	fk := r.faceKey()
	pack := skinPackOf(sk)
	styleKey := fmt.Sprintf("pick|%v|%v|%v|%v|%v|%v|%v|%dx%d|%v|%s|%s|%p",
		isSheet, walnut, amber, cream, dim, ember, dark(), r.w, r.h, fk, screenLang(), sk, pack)
	var (
		svCard     cardView
		drows      []settingRow
		underHash  [32]byte
		underExtra string
	)
	if isSheet {
		svCard = categoryCard(sv)
		underHash = hashRows(styleKey, image.Rectangle{}, image.Rectangle{}, surface(1), svCard.rows, svCard.note)
		underExtra = fmt.Sprintf("%d|%s|%s|%v", svCard.scroll, svCard.title, svCard.blurb, svCard.actions)
	} else {
		var dnote string
		drows, dnote = drawerRows(s)
		underHash = hashRows(styleKey, image.Rectangle{}, image.Rectangle{}, surface(2), drows, dnote)
		underExtra = fmt.Sprintf("%d", s.drawerScroll)
	}
	chromeKey := fmt.Sprintf("%s|%s|%s|%d|%d|%d|%v|%s|%v|%v|%v|%x|%s",
		styleKey, pickID, pv.title, sv.st.cat, s.drawerTab, r.under.gen, s.muted, s.linkDown, s.addonListening, s.unlitMute, s.micOffSaid(), underHash, underExtra)

	// Build dimmed backdrop + picker card chrome once into t0.
	ps := &d.gpuUI.picker
	if ps.chromeGen != gen || ps.chromeKey != chromeKey || ps.chromeImg == nil ||
		d.gpuUI.texOwner[fxTexChrome] != fxOwnerPicker {
		if ps.chromeImg == nil || ps.chromeImg.Rect != r.dst.Rect {
			ps.chromeImg = image.NewRGBA(r.dst.Rect)
		}
		origDst := r.dst
		origPress := r.press
		r.dst = ps.chromeImg
		r.press.on = false
		r.marked = false
		r.pending = r.pending[:0]

		if isSheet {
			v := svCard
			r.settingsBase(sv.st.cat, v.title, v.blurb)
			scard := r.nextCard(r.w, r.h)
			slist := image.Rect(scard.Min.X, scard.Min.Y+r.headerH(), scard.Max.X, scard.Max.Y-r.s(8))
			_ = r.rowList(scard, slist, v.rows, v.scroll, surface(1), r.base.Pix)
			x := scard.Max.X - r.s(26)
			for _, a := range v.actions {
				left := r.pillButton(x, scard.Min.Y+r.headerH()/2-r.s(2), a.label, a.style)
				x = left - r.s(12)
			}
		} else {
			copy(r.dst.Pix, r.under.pix)
			panel, dlist, basePix := r.drawerChrome(s, true)
			under := basePix
			if under == nil {
				under = append([]byte(nil), r.dst.Pix...)
			}
			_ = r.rowList(panel, dlist, drows, s.drawerScroll, surface(2), under)
		}
		r.dimAll(0.5)
		crad := r.cardRadius(card, r.cardRad())
		r.roundShadow(card, crad, r.sf(26), r.s(10), shadowAlpha()*1.2)
		r.cardTwo(card, r.cardRad(), surface(4), surface(3))
		r.roundHighlight(card, crad)
		r.text(fc.header, pv.title, card.Min.X+pad+r.s(6), card.Min.Y+r.s(44), cream)
		r.setPortalPill(image.Rectangle{})
		r.header(s)
		ps.chromePortal = r.portalPillAt()
		ps.chromeTop = brightestRGBAFast(ps.chromeImg)
		r.dst = origDst
		r.press = origPress

		if err := d.dev.SetFXTexture(fxTexChrome, ps.chromeImg, false, 0, 0); err != nil {
			slog.Warn("gpu ui: picker chrome upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexChrome, fxOwnerPicker)
		ps.chromeGen = gen
		ps.chromeKey = chromeKey
	}

	// Prepare lazy viewport-first option strip in t1.
	skey := hashPickerOpts(styleKey, pv, card, list)
	canSub := ps.stripGen == gen && d.gpuUI.texOwner[fxTexList] == fxOwnerPicker &&
		ps.stripImg != nil && ps.stripTexW == list.Dx() && ps.stripTexH > 0
	newKey := !canSub || ps.stripKey != skey
	var needFull bool
	if newKey {
		prevTexH := 0
		if canSub {
			prevTexH = ps.stripTexH
		}
		texH := stripBucketHLimit(totalH, prevTexH, gpuMaxTexLimit(d.dev, fxScrollMaxStripH))
		stripRect := image.Rect(list.Min.X, 0, list.Max.X, texH)
		if ps.stripImg == nil || ps.stripImg.Rect != stripRect {
			ps.stripImg = image.NewRGBA(stripRect)
			needFull = true
		} else if !canSub || ps.stripTexH != texH {
			needFull = true
		}
		if needFull {
			clear(ps.stripImg.Pix)
		}
		ps.stripKey = skey
		ps.stripTotalH = totalH
		ps.stripOptH = optH
		ps.stripMax = maxScroll
		ps.stripPaintedLo, ps.stripPaintedHi = 0, 0
		ps.stripZones = ps.stripZones[:0]
		ps.stripTop = 0
	}

	scroll := min(max(rawScroll, 0), ps.stripMax)
	texH := ps.stripImg.Rect.Dy()
	wantLo := max((scroll-r.s(100))/optH, 0)
	wantHi := min((scroll+list.Dy()+r.s(180)+optH-1)/optH, n)
	if wantHi <= wantLo {
		wantHi = min(wantLo+1, n)
	}

	k := r.sk()
	paintOpts := func(r0, r1 int, full bool) bool {
		y0 := r0 * optH
		y1 := r1 * optH
		if r1 == n {
			y1 = min(y1+2, texH)
		}
		if !full {
			clearStripRows(ps.stripImg, y0, y1)
		}
		origDst := r.dst
		origPress := r.press
		r.dst = ps.stripImg
		r.press.on = false
		r.pending = r.pending[:0]
		for i := r0; i < r1; i++ {
			o := pv.opts[i]
			x0 := card.Min.X + pad
			oy := i * optH
			b := image.Rect(x0, oy+r.s(3), x0+optW, oy+optH-r.s(3))
			fg := cream
			if i == pv.cur {
				r.roundFill(b, r.sf(14), shift(amber, 12), shift(amber, -12))
				r.roundHighlight(b, r.sf(14))
				fg = onAccent()
				cx, cy := float64(b.Max.X-r.s(26)), float64(b.Min.Y+b.Dy()/2)
				r.aaLine(cx-k*8, cy, cx-k*3, cy+k*6, k*2.8, fg)
				r.aaLine(cx-k*3, cy+k*6, cx+k*8, cy-k*6, k*2.8, fg)
			} else {
				r.roundFill(b, r.sf(14), surface(6), surface(5))
			}
			tx := b.Min.X + r.s(18)
			if i < len(pv.swatches) {
				sw := pv.swatches[i]
				cx, cy := float64(b.Min.X+r.s(30)), float64(b.Min.Y+b.Dy()/2)
				r.aaDisc(cx, cy, k*13, sw[0])
				r.aaRing(cx, cy, k*13, k*1.4, 0, 2*math.Pi, lerp(sw[0], color.RGBA{255, 255, 255, 255}, 0.3))
				r.aaDisc(cx, cy, k*6.5, sw[1])
				tx = b.Min.X + r.s(54)
			}
			r.text(fc.value, r.fit(fc.value, o, b.Max.X-r.s(44)-tx), tx, b.Min.Y+b.Dy()/2+r.s(9), fg)
			zr := image.Rect(x0-gap/2, oy, x0+optW+gap/2, oy+optH)
			r.addZone(zone{r: zr, kind: zoneOption, opt: i, label: pv.title, value: o})
		}
		ps.stripZones = append(ps.stripZones, r.pending...)
		ps.stripTop = max(ps.stripTop, brightestRGBARows(ps.stripImg, y0, y1))
		r.dst = origDst
		r.press = origPress

		upY0, upY1 := y0, y1
		if full {
			upY0, upY1 = 0, 0
		}
		if err := d.dev.SetFXTexture(fxTexList, ps.stripImg, true, upY0, upY1); err != nil {
			slog.Warn("gpu ui: picker strip upload failed", "err", err)
			ps.stripKey = [32]byte{}
			ps.stripPaintedLo, ps.stripPaintedHi = 0, 0
			ps.stripZones = ps.stripZones[:0]
			return false
		}
		d.gpuUI.claimSlot(fxTexList, fxOwnerPicker)
		ps.stripGen = gen
		ps.stripTexW, ps.stripTexH = ps.stripImg.Rect.Dx(), texH
		return true
	}

	if ps.stripPaintedLo == ps.stripPaintedHi {
		if !paintOpts(wantLo, wantHi, needFull) {
			return 0, false
		}
		ps.stripPaintedLo, ps.stripPaintedHi = wantLo, wantHi
	} else {
		if wantHi > ps.stripPaintedHi {
			newHi := min(wantHi+pickRows/2+1, n)
			if !paintOpts(ps.stripPaintedHi, newHi, false) {
				return 0, false
			}
			ps.stripPaintedHi = newHi
		}
		if wantLo < ps.stripPaintedLo {
			newLo := max(wantLo-pickRows/2-1, 0)
			if !paintOpts(newLo, ps.stripPaintedLo, false) {
				return 0, false
			}
			ps.stripPaintedLo = newLo
		}
	}

	// Publish dismiss zone + shifted option zones.
	r.pending = r.pending[:0]
	r.pending = append(r.pending, zone{r: r.dst.Rect, kind: zoneDismiss})
	dy := list.Min.Y - scroll
	for _, z := range ps.stripZones {
		z.r = z.r.Add(image.Pt(0, dy)).Intersect(list)
		if !z.r.Empty() {
			r.pending = append(r.pending, z)
		}
	}
	var pressRect image.Rectangle
	var pressAlpha float32
	var pressWake time.Duration
	if s.press.on {
		z, ok := zoneIn(r.pending, s.press.at, r.s(zoneSlop))
		if ok && z.kind == zoneOption {
			if s.press.down && !s.press.since.IsZero() && now.Sub(s.press.since) < fxRowPressDelay {
				pressWake = fxRowPressDelay - now.Sub(s.press.since) + 5*time.Millisecond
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
	r.pickMax = maxScroll
	r.zmu.Unlock()

	// Smooth 60 fps cubic ease-out on picker scroll.
	fromScroll := float64(scroll)
	var everyMs, untilMs uint32
	animDur := float32(0)
	baseDur := float64(fxScrollAnimMs) / 1000.0
	if ps.lastKey == skey {
		cur := float64(ps.lastTo)
		prevDur := ps.lastDur
		if prevDur <= 0 {
			prevDur = baseDur
		}
		var dt float64
		inFlight := false
		if !ps.lastAt.IsZero() {
			dt = now.Sub(ps.lastAt).Seconds()
			if dt >= 0 && dt < prevDur {
				u := 1 - dt/prevDur
				ease := 1 - u*u*u
				cur = ps.lastFrom + (float64(ps.lastTo)-ps.lastFrom)*ease
				inFlight = true
			}
		}
		if ps.lastTo != scroll {
			fromScroll = cur
			everyMs = fxScrollStepMs
			untilMs = fxScrollAnimMs + fxScrollSlackMs
			animDur = float32(baseDur)
			ps.lastDur = baseDur
			ps.lastAt = now
		} else if inFlight && math.Abs(cur-float64(scroll)) > 0.5 {
			rem := prevDur - dt
			fromScroll = cur
			everyMs = fxScrollStepMs
			untilMs = uint32(rem*1000) + fxScrollSlackMs
			animDur = float32(rem)
			ps.lastDur = rem
			ps.lastAt = now
		}
	}
	ps.lastKey = skey
	ps.lastFrom = fromScroll
	ps.lastTo = scroll

	contentH := float32(totalH)
	thumbH := max(float32(list.Dy())*float32(list.Dy())/contentH, float32(r.sf(30)))
	thumbCol := lerp(dim, cream, 0.2)
	params := [][4]float32{
		{float32(list.Min.X), float32(list.Min.Y), float32(list.Max.X), float32(list.Max.Y)},
		{float32(ps.stripImg.Rect.Dx()), float32(ps.stripImg.Rect.Dy()), float32(maxScroll), float32(r.s(26))},
		{float32(fromScroll), float32(scroll), animDur, contentH},
		{0, 0, 0, float32(list.Max.X - r.s(10))},
		{float32(r.sk() * 4), thumbH, float32(r.s(4)), float32(r.sf(14))},
		{float32(thumbCol.R) / 255, float32(thumbCol.G) / 255, float32(thumbCol.B) / 255, 1},
		{float32(pressRect.Min.X), float32(pressRect.Min.Y), float32(pressRect.Max.X), float32(pressRect.Max.Y)},
		{float32(cream.R) / 255, float32(cream.G) / 255, float32(cream.B) / 255, pressAlpha},
	}
	reads := uint32((1 << fxTexChrome) | (1 << fxTexList))
	top := max(ps.chromeTop, ps.stripTop)
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
	}
	nextCap, ok := d.presentFXModeB(s, gen, fxProgScroll, params, reads, everyMs, untilMs, top, ps.chromePortal, true, false, false)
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
	if pressWake > 0 && pressWake < next {
		next = pressWake
	}
	return next, true
}

// tryGPULibraryScroll accelerates Music Library vertical scrolling at 60 fps using fxProgScroll
// (t0 = static dimmed backdrop + library card + tab bars, t1 = premultiplied vertical block strip).
func (d *Display) tryGPULibraryScroll(s scene, now time.Time) (time.Duration, bool) {
	if !s.showDash || s.dashMode != config.DashboardDrawn || s.dashLibrary == nil ||
		s.dashLibrary.sheet.typing || s.dashLibrary.sheet.menu.open ||
		s.showDrawer || s.showSheet || gpuTakeoverBlocked(s) || s.ytapp != nil ||
		s.eq != nil || s.showCamera || s.showAlert || s.showCalendar || s.showCast ||
		s.showDeck || s.showRadar || s.showWeather || s.addonPage != nil || s.custom.name != "" {
		d.gpuUI.resetLibrary(d.dev)
		return 0, false
	}
	gen := d.gpuUI.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuUI.scrollOK {
		return 0, false
	}

	r := d.r
	r.useFont()
	l := s.dashLibrary.sheet
	th := s.drawn.Theme
	pal := r.palette(th)
	fc := r.faces()
	g := r.libGeometry()
	if !l.set || len(l.stack) > 0 {
		g.view.Min.Y = g.bar.Max.Y + r.s(10)
	}
	p := l.current()

	sk := skin()
	fk := r.faceKey()
	pack := skinPackOf(sk)
	var secSig string
	for i, sec := range p.sections {
		along := 0
		if i < len(p.along) {
			along = p.along[i]
		}
		secSig += fmt.Sprintf("|%d:%d:%s:%d:%d", sec.word, sec.show, sec.kind, len(sec.entries), along)
	}
	stripKey := fmt.Sprintf("lib|%d|%v|%d|%d|%d|%d|%v|%v|%s|%s|%v|%v|%v|%v|%v|%.1f|%v|%dx%d|%v|%s|%p%s",
		p.id, l.set, l.tab, len(l.stack), l.audiobookSort, p.what, p.loading, p.loaded, p.problem, p.query,
		pal.bg, pal.card, pal.accent, pal.sub, pal.text, pal.rad, dark(), r.w, r.h, fk, sk, pack, secSig)

	ls := &d.gpuUI.library
	if ls.refusedGen == gen && ls.refusedKey == stripKey {
		return 0, false
	}

	// Build static library chrome (dimmed real dashboard backdrop + card + tab bars) once into t0.
	chromeKey := fmt.Sprintf("libch|%v|%d|%d|%v|%d|%d|%d|%s|%s|%p|%v|%v|%v|%v|%v|%.1f|%v|%dx%d|%v|%s|%p|%v|%s|%v|%v|%v",
		l.set, l.tab, len(l.stack), l.playing, l.audiobookSort,
		s.drawn.Version, s.dashScroll, s.dashTiles, s.dashLayout, s.slideshow,
		pal.bg, pal.card, pal.accent, pal.sub, pal.text, pal.rad, dark(), r.w, r.h, fk, sk, pack,
		s.muted, s.linkDown, s.addonListening, s.unlitMute, s.micOffSaid())

	pillDraw := func(zones *[]mediaZone, clip image.Rectangle) func(image.Rectangle, string, string, color.RGBA, color.RGBA, bool, int, int) {
		return func(b image.Rectangle, icon, word string, fill, fg color.RGBA, off bool, kind, index int) {
			if off {
				fill, fg = lerp(pal.card, pal.text, 0.05), lerp(pal.card, pal.sub, 0.6)
			}
			r.roundFill(b, float64(b.Dy())/2, fill, fill)
			face := fc.navBold
			tw := r.width(face, word)
			iw := 0
			if icon != "" {
				iw = r.s(24)
				if word != "" {
					iw += r.s(8)
				}
			}
			start := b.Min.X + max((b.Dx()-iw-tw)/2, r.s(12))
			if icon != "" {
				r.mdiIcon(icon, start, b.Min.Y+(b.Dy()-r.s(24))/2, 24, fg)
			}
			r.text(face, r.fit(face, word, b.Max.X-start-iw-r.s(10)), start+iw, b.Min.Y+b.Dy()/2+r.s(8), fg)
			if z := b.Intersect(clip); !off && !z.Empty() {
				*zones = append(*zones, mediaZone{r: z, kind: kind, index: index})
			}
		}
	}
	pillW := func(word string, icon bool) int {
		w := r.width(fc.navBold, word) + 2*r.s(20)
		if icon {
			w += r.s(32)
		}
		return max(w, r.s(84))
	}

	// Compute blocks & content height first to check scrollability and strip cap.
	var dummyZones []mediaZone
	blocks, _ := r.libBlocks(&l, p, g, pal, fc, pillDraw(&dummyZones, image.Rectangle{}), &dummyZones)
	contentH := 0
	for _, b := range blocks {
		contentH += b.h
	}
	viewH := g.view.Dy()
	if contentH <= viewH || contentH > gpuMaxTexLimit(d.dev, dashMaxStripH(r.w)) {
		ls.refusedKey = stripKey
		ls.refusedGen = gen
		return 0, false
	}
	ls.refusedKey, ls.refusedGen = "", 0

	if ls.chromeGen != gen || ls.chromeKey != chromeKey || ls.chromeImg == nil ||
		d.gpuUI.texOwner[fxTexChrome] != fxOwnerLibrary {
		if ls.chromeImg == nil || ls.chromeImg.Rect != r.dst.Rect {
			ls.chromeImg = image.NewRGBA(r.dst.Rect)
		}
		origDst := r.dst
		origPress := r.press
		r.dst = ls.chromeImg
		r.press.on = false
		r.dashSlideshow = s.slideshow
		r.dashPage(s.drawn, s.dashScroll, dashAdjusting{}, r.dst.Rect, s.dashTiles, s.dashLayout)
		r.dashSlideshow = nil
		washOver(r.dst, r.dst.Rect, color.RGBA{0, 0, 0, 150})
		r.card(g.card, pal.rad, pal.card)

		var czones []mediaZone
		pill := pillDraw(&czones, r.dst.Rect)
		plain, lit := lerp(pal.card, pal.text, 0.1), pal.accent
		bar := g.bar
		doneW := pillW(libWord(libWordDone), false)
		pill(image.Rect(bar.Max.X-doneW, bar.Min.Y, bar.Max.X, bar.Max.Y), "", libWord(libWordDone), lit, pal.bg, false, libPartDone, 0)
		right := bar.Max.X - doneW - r.s(10)
		if l.playing {
			nw := r.s(64)
			pill(image.Rect(right-nw, bar.Min.Y, right, bar.Max.Y), "music-note", "", plain, pal.text, false, libPartNowPlaying, 0)
			right -= nw + r.s(10)
		}
		switch {
		case !l.set:
			r.text(fc.labelBold, r.fit(fc.labelBold, libWord(libWordLibrary), right-bar.Min.X), bar.Min.X, bar.Min.Y+r.s(33), pal.text)
		case len(l.stack) > 0:
			bw := pillW(libWord(libWordBack), true)
			pill(image.Rect(bar.Min.X, bar.Min.Y, bar.Min.X+bw, bar.Max.Y), "chevron-left", libWord(libWordBack), plain, pal.text, false, libPartBack, 0)
		default:
			tabGap := r.s(10)
			widths := make([]int, libRowTabs)
			sum := 0
			for i := range widths {
				widths[i] = pillW(libWord(i), false)
				if i == libSearch {
					widths[i] = r.s(64)
				}
				sum += widths[i]
			}
			if room := right - bar.Min.X - tabGap*(libRowTabs-1); sum > room {
				for i := range widths[:libSearch] {
					widths[i] = (room - widths[libSearch]) / libSearch
				}
			}
			x := bar.Min.X
			for i, w := range widths {
				icon, word := "", libWord(i)
				if i == libSearch {
					icon, word = "magnify", ""
				}
				fill, fg := plain, pal.text
				if i == l.tab {
					fill, fg = lit, pal.bg
				}
				pill(image.Rect(x, bar.Min.Y, x+w, bar.Max.Y), icon, word, fill, fg, false, libPartTab, i)
				x += w + tabGap
			}
			row := g.row2
			iconW := r.s(64)
			iconsX := row.Max.X - (libTabs-libFavorites)*iconW - (libTabs-libFavorites-1)*tabGap
			for i := libFavorites; i < libTabs; i++ {
				fill, fg := plain, pal.text
				if i == l.tab {
					fill, fg = lit, pal.bg
				}
				ix := iconsX + (i-libFavorites)*(iconW+tabGap)
				pill(image.Rect(ix, row.Min.Y, ix+iconW, row.Max.Y), libTabIcon(i), "", fill, fg, false, libPartTab, i)
			}
			x = row.Min.X
			for i := libRowTabs; i < libFavorites; i++ {
				w := pillW(libWord(i), false)
				fill, fg := plain, pal.text
				if i == l.tab {
					fill, fg = lit, pal.bg
				}
				pill(image.Rect(x, row.Min.Y, x+w, row.Max.Y), "", libWord(i), fill, fg, false, libPartTab, i)
				x += w + tabGap
			}
			if l.tab == libAudiobooks {
				word := libWord(libWordSortAuthor + l.audiobookSort)
				w := pillW(word, true)
				right := iconsX - tabGap
				pill(image.Rect(right-w, row.Min.Y, right, row.Max.Y), "swap-vertical", word, plain, pal.text, false, libPartSort, 0)
			}
		}
		r.setPortalPill(image.Rectangle{})
		r.header(s)
		ls.chromePortal = r.portalPillAt()
		ls.chromeZone = czones
		ls.chromeTop = brightestRGBAFast(ls.chromeImg)
		r.dst = origDst
		r.press = origPress

		if err := d.dev.SetFXTexture(fxTexChrome, ls.chromeImg, false, 0, 0); err != nil {
			slog.Warn("gpu ui: library chrome upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexChrome, fxOwnerLibrary)
		ls.chromeGen = gen
		ls.chromeKey = chromeKey
	}

	// Render vertical content strip into premultiplied RGBA t1 when changed.
	if ls.stripGen != gen || ls.stripKey != stripKey || ls.stripImg == nil ||
		d.gpuUI.texOwner[fxTexList] != fxOwnerLibrary {
		stripRect := image.Rect(g.view.Min.X, 0, g.view.Max.X, contentH)
		if ls.stripImg == nil || ls.stripImg.Rect != stripRect {
			ls.stripImg = image.NewRGBA(stripRect)
		}
		clear(ls.stripImg.Pix)
		origDst := r.dst
		origPress := r.press
		r.dst = ls.stripImg
		r.press.on = false
		var szones []mediaZone
		gStrip := g
		gStrip.view = stripRect
		sblocks, srowMax := r.libBlocks(&l, p, gStrip, pal, fc, pillDraw(&szones, stripRect), &szones)
		y := 0
		for _, b := range sblocks {
			b.draw(y)
			y += b.h
		}
		ls.stripZones = szones
		ls.stripRowMx = srowMax
		ls.stripH = contentH
		ls.stripTop = brightestRGBAFast(ls.stripImg)
		r.dst = origDst
		r.press = origPress

		if err := d.dev.SetFXTexture(fxTexList, ls.stripImg, true, 0, 0); err != nil {
			slog.Warn("gpu ui: library strip upload failed", "err", err)
			ls.stripKey = ""
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexList, fxOwnerLibrary)
		ls.stripGen = gen
		ls.stripKey = stripKey
	}

	maxScroll := max(ls.stripH-viewH, 0)
	scroll := min(max(p.scroll, 0), maxScroll)
	zones := make([]mediaZone, 0, len(ls.chromeZone)+len(ls.stripZones)+1)
	zones = append(zones, ls.chromeZone...)
	dy := g.view.Min.Y - scroll
	for _, z := range ls.stripZones {
		z.r = z.r.Add(image.Pt(0, dy)).Intersect(g.view)
		if !z.r.Empty() {
			zones = append(zones, z)
		}
	}
	zones = append(zones, mediaZone{r: g.view, kind: libPartContent})
	visible := g.cols * (viewH/max(g.tileH, 1) + 1)
	r.setLibrary(zones, r.dst.Rect)
	r.setLibraryScroll(ls.stripH, viewH, scroll, visible, ls.stripRowMx)

	var pressRect image.Rectangle
	var pressAlpha float32
	if s.press.on {
		if z, ok := r.pressPart(zones, r.dst.Rect); ok && libPartActs(&l, z) {
			pressRect = z.r
			pressAlpha = float32(pressTint)
		}
	}

	fromScroll := float64(scroll)
	var everyMs, untilMs uint32
	animDur := float32(0)
	const libEaseMs = 80
	baseDur := float64(libEaseMs) / 1000.0
	if ls.lastKey == stripKey {
		cur := float64(ls.lastTo)
		prevDur := ls.lastDur
		if prevDur <= 0 {
			prevDur = baseDur
		}
		var dt float64
		inFlight := false
		if !ls.lastAt.IsZero() {
			dt = now.Sub(ls.lastAt).Seconds()
			if dt >= 0 && dt < prevDur {
				u := 1 - dt/prevDur
				ease := 1 - u*u*u
				cur = ls.lastFrom + (float64(ls.lastTo)-ls.lastFrom)*ease
				inFlight = true
			}
		}
		if ls.lastTo != scroll {
			fromScroll = cur
			everyMs = fxScrollStepMs
			untilMs = libEaseMs + fxScrollSlackMs
			animDur = float32(baseDur)
			ls.lastDur = baseDur
			ls.lastAt = now
		} else if inFlight && math.Abs(cur-float64(scroll)) > 0.5 {
			rem := prevDur - dt
			fromScroll = cur
			everyMs = fxScrollStepMs
			untilMs = uint32(rem*1000) + fxScrollSlackMs
			animDur = float32(rem)
			ls.lastDur = rem
			ls.lastAt = now
		}
	}
	ls.lastKey = stripKey
	ls.lastFrom = fromScroll
	ls.lastTo = scroll

	contentHF := float32(ls.stripH)
	thumbH := max(float32(viewH)*float32(viewH)/contentHF, float32(r.sf(30)))
	thumbCol := lerp(pal.sub, pal.text, 0.2)
	params := [][4]float32{
		{float32(g.view.Min.X), float32(g.view.Min.Y), float32(g.view.Max.X), float32(g.view.Max.Y)},
		{float32(ls.stripImg.Rect.Dx()), float32(ls.stripImg.Rect.Dy()), float32(maxScroll), float32(r.s(20))},
		{float32(fromScroll), float32(scroll), animDur, contentHF},
		{0, 0, 0, float32(g.view.Max.X - r.s(8))},
		{float32(r.sk() * 4), thumbH, float32(r.s(4)), float32(pal.rad)},
		{float32(thumbCol.R) / 255, float32(thumbCol.G) / 255, float32(thumbCol.B) / 255, 1},
		{float32(pressRect.Min.X), float32(pressRect.Min.Y), float32(pressRect.Max.X), float32(pressRect.Max.Y)},
		{float32(pal.text.R) / 255, float32(pal.text.G) / 255, float32(pal.text.B) / 255, pressAlpha},
	}
	reads := uint32((1 << fxTexChrome) | (1 << fxTexList))
	top := max(ls.chromeTop, ls.stripTop)
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
	}
	nextCap, ok := d.presentFXModeB(s, gen, fxProgScroll, params, reads, everyMs, untilMs, top, ls.chromePortal, true, false, false)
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
	return next, true
}
