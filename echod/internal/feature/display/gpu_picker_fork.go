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

// Fork-only GPU 60 fps scrolling via the Unified GPU Layer Runtime (gpu_runtime_fork.go) for:
//   1. Scrollable Settings & Drawer dropdown pickers (Timezone, Theme, Skin, Language, Radio Source,
//      Wake Word, etc.) with direct-paint memfd chrome (t0) + 2x-viewport tiled scroll ring (t1).
//   2. Music Library vertical scrolling (library_draw.go) with direct-paint memfd chrome (t0) +
//      2x-viewport tiled scroll ring (t1) — removing the 2560/3200 px height cap and Go heap copies.

type gpuPickerState struct {
	chromeGen    uint64
	chromeKey    string
	chromePortal image.Rectangle
	chromeTop    int

	ring gpuScrollRing
	anim gpuScrollAnim
}

type gpuLibraryState struct {
	chromeGen    uint64
	chromeKey    string
	chromeZone   []mediaZone
	chromePortal image.Rectangle
	chromeTop    int

	layoutGen  uint64
	layoutStr  string
	layoutKey  [32]byte
	stripH     int
	stripZones []mediaZone
	stripRowMx []int
	refusedKey string
	refusedGen uint64

	ring gpuScrollRing
	anim gpuScrollAnim
}

func (g *gpuUIState) resetPicker(dev interface{ ReleaseFXTexture(uint32) }) {
	p := &g.picker
	if p.chromeGen == 0 && p.ring.gen == 0 &&
		g.texOwner[fxSlotPage] != fxOwnerPicker && g.texOwner[fxSlotStrip] != fxOwnerPicker {
		return
	}
	p.chromeKey, p.chromeGen, p.chromeTop = "", 0, 0
	p.anim.reset()
	p.ring.reset(g, dev)
	if dev != nil {
		g.releaseOwned(dev, fxSlotPage, fxOwnerPicker)
	}
}

func (g *gpuUIState) resetLibrary(dev interface{ ReleaseFXTexture(uint32) }) {
	l := &g.library
	if l.chromeGen == 0 && l.ring.gen == 0 && l.layoutGen == 0 &&
		g.texOwner[fxSlotPage] != fxOwnerLibrary && g.texOwner[fxSlotStrip] != fxOwnerLibrary {
		return
	}
	l.chromeKey, l.chromeGen, l.chromeZone, l.chromeTop = "", 0, nil, 0
	l.layoutGen, l.layoutStr, l.layoutKey = 0, "", [32]byte{}
	l.stripZones, l.stripRowMx, l.stripH = nil, nil, 0
	l.refusedKey, l.refusedGen = "", 0
	l.anim.reset()
	l.ring.reset(g, dev)
	if dev != nil {
		g.releaseOwned(dev, fxSlotPage, fxOwnerLibrary)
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

// tryGPUPicker accelerates scrollable Settings & Drawer dropdown pickers at 60 fps using the
// Unified GPU Layer Runtime (direct-paint punched t0 chrome + 2x-viewport t1 scroll ring).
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
	if !isSheet {
		ukey := underKey(s, r.dst.Rect)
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

	// Build dimmed backdrop + picker card chrome directly into memfd t0 (hole-punched).
	ps := &d.gpuUI.picker
	if ps.chromeGen != gen || ps.chromeKey != chromeKey || d.gpuUI.texOwner[fxSlotPage] != fxOwnerPicker {
		var (
			portal image.Rectangle
			ctop   int
		)
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerPicker, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			r.dst = dst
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
			portal = r.portalPillAt()
			ctop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: picker chrome surface paint failed", "err", err)
			return 0, false
		}
		ps.chromePortal = portal
		ps.chromeTop = ctop
		ps.chromeGen = gen
		ps.chromeKey = chromeKey
	}

	skey := hashPickerOpts(styleKey, pv, card, list)
	scroll := min(max(rawScroll, 0), maxScroll)
	// Pickers scroll by SwipeUp/Down notches while the finger is down; ease every notch over 140 ms.
	fromScroll, scrollDur, everyMs, untilMs := ps.anim.step(skey, scroll, false, now, fxScrollAnimMs)

	k := r.sk()
	x0 := card.Min.X + pad

	tileHash := func(tileK int) uint64 { return uint64(tileK) + 1 }
	paintTile := func(tileDst *image.RGBA, tileK, cY0, cY1 int) {
		r0 := max(0, cY0/optH)
		r1 := min(n, (cY1+optH-1)/optH)
		origDst := r.dst
		origPress := r.press
		r.dst = tileDst
		r.press.on = false
		for i := r0; i < r1; i++ {
			o := pv.opts[i]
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
		}
		r.dst = origDst
		r.press = origPress
	}

	snapped, ok := ps.ring.sync(d, gen, fxSlotStrip, fxOwnerPicker, skey, list.Min.X, list.Dx(), list.Dy(), totalH, int(fromScroll), scroll, tileHash, paintTile)
	if !ok {
		return 0, false
	}
	if snapped {
		ps.anim.snap(scroll)
		fromScroll, scrollDur, everyMs, untilMs = float64(scroll), 0, 0, 0
	}

	// Publish dismiss zone + visible option zones cleanly from exact option geometry.
	animAt := time.Now()
	anim := newGPUAnimTouch(list, fromScroll, scroll, scrollDur, animAt, 0, 0, 0)
	r.pending = r.pending[:0]
	r.pending = append(r.pending, zone{r: r.dst.Rect, kind: zoneDismiss})
	dy := list.Min.Y - scroll
	loY := scroll
	hiY := scroll + list.Dy()
	if anim.active {
		loY = min(loY, max(0, int(fromScroll)))
		hiY = max(hiY, int(fromScroll)+1+list.Dy())
	}
	visLo := max(0, loY/optH)
	visHi := min(n, (hiY+optH-1)/optH)
	for i := visLo; i < visHi; i++ {
		oy := i * optH
		zr := image.Rect(x0-gap/2, oy, x0+optW+gap/2, oy+optH).Add(image.Pt(0, dy))
		if !anim.active {
			zr = zr.Intersect(list)
		}
		if !zr.Empty() {
			r.pending = append(r.pending, zone{r: zr, kind: zoneOption, opt: i, label: pv.title, value: pv.opts[i]})
		}
	}

	var sdfQuads [][12]float32
	var pressWake time.Duration
	if s.press.on {
		z, ok := zoneInAnimated(r.pending, anim, s.press.at, r.s(zoneSlop), animAt)
		if ok && z.kind == zoneOption {
			if s.press.down && !s.press.since.IsZero() && now.Sub(s.press.since) < fxRowPressDelay {
				pressWake = fxRowPressDelay - now.Sub(s.press.since) + 5*time.Millisecond
			} else {
				sdfQuads = append(sdfQuads, sdfRectItem(z.r, cream, float32(pressTint), float32(r.sf(14)), 0))
			}
		}
	}
	r.zmu.Lock()
	r.zones, r.pending = r.pending, r.zones
	r.zoneAnim = anim
	if isSheet {
		r.sheetFrames++
	}
	r.pickMax = maxScroll
	r.zmu.Unlock()

	contentH := float32(totalH)
	thumbH := max(float32(list.Dy())*float32(list.Dy())/contentH, float32(r.sf(30)))
	thumbCol := lerp(dim, cream, 0.2)
	tx0 := float32(list.Max.X - r.s(10))
	sdfQuads = append(sdfQuads, sdfThumbItem(tx0, tx0+float32(r.sk()*4), thumbCol, 0))

	quads := ps.ring.tileQuads(list, fromScroll, float64(scroll), fxQuadFlagScroll)
	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseMode:    fxBaseModeT0,
		baseReads:   1 << fxSlotPage,
		dim0:        1,
		dim1:        1,
		list:        list,
		fromScroll:  fromScroll,
		toScroll:    scroll,
		scrollDur:   scrollDur,
		maxScroll:   maxScroll,
		fadePx:      float32(r.s(26)),
		thumbH:      thumbH,
		thumbPadY:   float32(r.s(4)),
		set0Prog:    fxProgQuadT1,
		set0Reads:   1 << fxSlotStrip,
		set0TexW:    ps.ring.texW,
		set0TexH:    ps.ring.texH,
		set0Quads:   quads,
		sdfQuads:    sdfQuads,
		everyMs:     everyMs,
		untilMs:     untilMs,
		baseTop:     max(ps.chromeTop, ps.ring.top),
		portalPill:  ps.chromePortal,
		clearAlerts: true,
		animTarget:  animTargetZone,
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
	if pressWake > 0 && pressWake < next {
		next = pressWake
	}
	return next, true
}

// tryGPULibraryScroll accelerates Music Library vertical scrolling at 60 fps using the Unified GPU
// Layer Runtime (direct-paint punched t0 chrome + 2x-viewport tiled scroll ring t1).
func (d *Display) tryGPULibraryScroll(s scene, now time.Time) (time.Duration, bool) {
	if !s.showDash || s.dashMode != config.DashboardDrawn || s.dashLibrary == nil ||
		s.dashLibrary.sheet.typing || s.dashLibrary.sheet.menu.open ||
		s.showDrawer || s.showSheet || gpuTakeoverBlocked(s) || s.ytapp != nil ||
		s.eq != nil || s.showCamera || s.showAlert || s.showCalendar || s.showCast ||
		s.showDeck || s.showRadar || s.showWeather || s.addonPage != nil || s.custom.name != "" {
		d.gpuUI.resetLibrary(d.dev)
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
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
	stripStr := fmt.Sprintf("lib|%d|%v|%d|%d|%d|%d|%v|%v|%s|%s|%v|%v|%v|%v|%v|%.1f|%v|%dx%d|%v|%s|%p%s",
		p.id, l.set, l.tab, len(l.stack), l.audiobookSort, p.what, p.loading, p.loaded, p.problem, p.query,
		pal.bg, pal.card, pal.accent, pal.sub, pal.text, pal.rad, dark(), r.w, r.h, fk, sk, pack, secSig)

	ls := &d.gpuUI.library
	if ls.refusedGen == gen && ls.refusedKey == stripStr {
		return 0, false
	}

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

	viewH := g.view.Dy()
	// Compute block list + content height once.
	var dummyZones []mediaZone
	blocks, rowMax := r.libBlocks(&l, p, g, pal, fc, pillDraw(&dummyZones, image.Rectangle{}), &dummyZones)
	contentH := 0
	for _, b := range blocks {
		contentH += b.h
	}
	if contentH <= viewH {
		ls.refusedKey = stripStr
		ls.refusedGen = gen
		return 0, false
	}
	ls.refusedKey, ls.refusedGen = "", 0

	// Build static library chrome directly into memfd t0 (hole-punched).
	if ls.chromeGen != gen || ls.chromeKey != chromeKey || d.gpuUI.texOwner[fxSlotPage] != fxOwnerLibrary {
		var (
			czones []mediaZone
			portal image.Rectangle
			ctop   int
		)
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerLibrary, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.dashSlideshow = s.slideshow
			r.dashPage(s.drawn, s.dashScroll, dashAdjusting{}, r.dst.Rect, s.dashTiles, s.dashLayout)
			r.dashSlideshow = nil
			washOver(r.dst, r.dst.Rect, color.RGBA{0, 0, 0, 150})
			r.card(g.card, pal.rad, pal.card)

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
			portal = r.portalPillAt()
			ctop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: library chrome surface paint failed", "err", err)
			return 0, false
		}
		ls.chromePortal = portal
		ls.chromeZone = czones
		ls.chromeTop = ctop
		ls.chromeGen = gen
		ls.chromeKey = chromeKey
	}

	if ls.layoutGen != gen || ls.layoutStr != stripStr {
		ls.layoutGen = gen
		ls.layoutStr = stripStr
		ls.layoutKey = sha256.Sum256([]byte(stripStr))
		ls.stripH = contentH
		ls.stripRowMx = rowMax
		// Collect full content-space zones once by running a no-draw pass? libBlocks appends zones
		// inside b.draw(y), so collect zones across blocks into a tiny 1x1 dummy destination once.
		stripBounds := image.Rect(g.view.Min.X, 0, g.view.Max.X, contentH)
		var szones []mediaZone
		gStrip := g
		gStrip.view = stripBounds
		sblocks, _ := r.libBlocks(&l, p, gStrip, pal, fc, pillDraw(&szones, stripBounds), &szones)
		origDst := r.dst
		origPress := r.press
		r.dst = image.NewRGBA(image.Rect(-10000, -10000, -9999, -9999)) // off-screen 1x1 clips all pixel writes while still emitting exact zones
		r.press.on = false
		y := 0
		for _, b := range sblocks {
			b.draw(y)
			y += b.h
		}
		r.dst = origDst
		r.press = origPress
		ls.stripZones = szones
	}

	maxScroll := max(ls.stripH-viewH, 0)
	scroll := min(max(p.scroll, 0), maxScroll)
	fingerDown := s.press.down || d.edgeSwipe.isFingerDown()
	fromScroll, scrollDur, everyMs, untilMs := ls.anim.step(ls.layoutKey, scroll, fingerDown, now, 80)

	tileHash := func(tileK int) uint64 { return uint64(tileK) + 1 }
	paintTile := func(tileDst *image.RGBA, tileK, cY0, cY1 int) {
		origDst := r.dst
		origPress := r.press
		r.dst = tileDst
		r.press.on = false
		var zDummy []mediaZone
		gStrip := g
		gStrip.view = tileDst.Rect
		sblocks, _ := r.libBlocks(&l, p, gStrip, pal, fc, pillDraw(&zDummy, tileDst.Rect), &zDummy)
		y := 0
		for _, b := range sblocks {
			if y+b.h > cY0 && y < cY1 {
				b.draw(y)
			}
			y += b.h
		}
		r.dst = origDst
		r.press = origPress
	}

	snapped, ok := ls.ring.sync(d, gen, fxSlotStrip, fxOwnerLibrary, ls.layoutKey, g.view.Min.X, g.view.Dx(), viewH, ls.stripH, int(fromScroll), scroll, tileHash, paintTile)
	if !ok {
		return 0, false
	}
	if snapped {
		ls.anim.snap(scroll)
		fromScroll, scrollDur, everyMs, untilMs = float64(scroll), 0, 0, 0
	}

	anim := newGPUAnimTouch(g.view, fromScroll, scroll, scrollDur, time.Now(), 0, 0, 0)
	zones := make([]mediaZone, 0, len(ls.chromeZone)+len(ls.stripZones)+1)
	zones = append(zones, ls.chromeZone...)
	dy := g.view.Min.Y - scroll
	loY := scroll
	hiY := scroll + viewH
	if anim.active {
		loY = min(loY, max(0, int(fromScroll)))
		hiY = max(hiY, int(fromScroll)+1+viewH)
	}
	for _, z := range ls.stripZones {
		if z.r.Max.Y <= loY || z.r.Min.Y >= hiY {
			continue
		}
		z.r = z.r.Add(image.Pt(0, dy))
		if !anim.active {
			z.r = z.r.Intersect(g.view)
		}
		if !z.r.Empty() {
			zones = append(zones, z)
		}
	}
	zones = append(zones, mediaZone{r: g.view, kind: libPartContent})
	visible := g.cols * (viewH/max(g.tileH, 1) + 1)
	r.setLibraryAnim(zones, r.dst.Rect, anim)
	r.setLibraryScroll(ls.stripH, viewH, scroll, visible, ls.stripRowMx)

	var sdfQuads [][12]float32
	if s.press.on {
		if z, _, ok := r.libraryAt(s.press.at.X, s.press.at.Y); ok && libPartActs(&l, z) {
			sdfQuads = append(sdfQuads, sdfRectItem(z.r, pal.text, float32(pressTint), float32(pal.rad), 0))
		}
	}
	contentHF := float32(ls.stripH)
	thumbH := max(float32(viewH)*float32(viewH)/contentHF, float32(r.sf(30)))
	thumbCol := lerp(pal.sub, pal.text, 0.2)
	tx0 := float32(g.view.Max.X - r.s(8))
	sdfQuads = append(sdfQuads, sdfThumbItem(tx0, tx0+float32(r.sk()*4), thumbCol, 0))

	quads := ls.ring.tileQuads(g.view, fromScroll, float64(scroll), fxQuadFlagScroll)
	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseMode:    fxBaseModeT0,
		baseReads:   1 << fxSlotPage,
		dim0:        1,
		dim1:        1,
		list:        g.view,
		fromScroll:  fromScroll,
		toScroll:    scroll,
		scrollDur:   scrollDur,
		maxScroll:   maxScroll,
		fadePx:      float32(r.s(20)),
		thumbH:      thumbH,
		thumbPadY:   float32(r.s(4)),
		set0Prog:    fxProgQuadT1,
		set0Reads:   1 << fxSlotStrip,
		set0TexW:    ls.ring.texW,
		set0TexH:    ls.ring.texH,
		set0Quads:   quads,
		sdfQuads:    sdfQuads,
		everyMs:     everyMs,
		untilMs:     untilMs,
		baseTop:     max(ls.chromeTop, ls.ring.top),
		portalPill:  ls.chromePortal,
		clearAlerts: true,
		animTarget:  animTargetLib,
	})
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
