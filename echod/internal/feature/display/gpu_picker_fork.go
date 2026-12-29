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
	chromeSlot   uint32
	cardBox      image.Rectangle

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
	if g.freeze.page == gpuPageSettings || g.freeze.page == gpuPageDrawer {
		g.resetFreeze(dev)
	}
	if p.chromeGen == 0 && p.ring.gen == 0 &&
		g.texOwner[fxSlotPage] != fxOwnerPicker && g.texOwner[fxSlotStrip] != fxOwnerPicker &&
		g.texOwner[fxSlotDrawer] != fxOwnerPicker && g.texOwner[fxSlotDrawerRow] != fxOwnerPicker &&
		g.texOwner[fxSlotModal] != fxOwnerPicker {
		return
	}
	p.chromeKey, p.chromeGen, p.chromeTop, p.chromeSlot = "", 0, 0, 0
	p.cardBox = image.Rectangle{}
	p.anim.reset()
	p.ring.reset(g, dev)
	if dev != nil {
		g.releaseOwned(dev, fxSlotPage, fxOwnerPicker)
		g.releaseOwned(dev, fxSlotStrip, fxOwnerPicker)
		g.releaseOwned(dev, fxSlotDrawer, fxOwnerPicker)
		g.releaseOwned(dev, fxSlotDrawerRow, fxOwnerPicker)
		g.releaseOwned(dev, fxSlotModal, fxOwnerPicker)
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

// tryGPUPicker accelerates ALL Settings & Drawer dropdown pickers (both <= pickScrollOver
// multi-column pickers and > pickScrollOver scrollable pickers) at 60 fps using the Unified GPU
// Layer Runtime. For Settings pickers, it freezes the live Settings page into dimmed t3 (<0.5 ms)
// and paints only the compact picker card into t4 (plus optional scroll ring in t5), keeping
// Settings' t0/t1 hot in VRAM so closing the picker returns to Settings with 0 KB uploaded.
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
	if !ok || len(pv.opts) == 0 {
		return 0, false
	}

	r := d.r
	r.useFont()
	fc := r.faces()
	optH, pad, titleH, gap := r.s(54), r.s(18), r.s(62), r.s(8)
	n := len(pv.opts)
	cols, scrolls := 1, n > pickScrollOver
	switch {
	case scrolls:
	case n > 12:
		cols = 3
	case n > 6:
		cols = 2
	}
	per := (n + cols - 1) / cols
	optW := r.s(300)
	switch {
	case scrolls:
		optW = r.s(640)
	case cols == 3:
		optW = r.s(220)
	case cols == 2:
		optW = r.s(250)
	}
	if !scrolls {
		for _, o := range pv.opts {
			optW = max(optW, min(r.width(fc.value, o)+r.s(90), (r.w-r.s(80))/cols-gap))
		}
	}
	if tw := r.width(fc.header, pv.title) + r.s(12); cols*optW+(cols-1)*gap < tw {
		optW = (tw - (cols-1)*gap + cols - 1) / cols
	}
	shown := per
	if scrolls {
		shown = pickRows
	}
	w := cols*optW + (cols-1)*gap + 2*pad
	h := titleH + shown*optH + pad
	card := image.Rect((r.w-w)/2, (r.h-h)/2, (r.w+w)/2, (r.h+h)/2)
	list := image.Rect(card.Min.X+r.s(4), card.Min.Y+titleH, card.Max.X+r.s(2), card.Min.Y+titleH+shown*optH)
	totalH := per * optH
	maxScroll := 0
	if scrolls {
		maxScroll = max(totalH-list.Dy(), 0)
		if maxScroll == 0 {
			scrolls = false
		}
	}

	sk := skin()
	pack := skinPackOf(sk)
	look := r.lookKey()
	sheetStyleKey := fmt.Sprintf("sheet|%v", look)
	drawerStyleKey := fmt.Sprintf("drawer|%v", look)
	styleKey := fmt.Sprintf("pick|%v|%v", isSheet, look)
	ukey := underKey(s, r.dst.Rect)
	var (
		svCard     cardView
		drows      []settingRow
		dnote      string
		underHash  [32]byte
		underExtra string
	)
	if isSheet {
		svCard = categoryCard(sv)
		underHash = hashRows(sheetStyleKey, image.Rectangle{}, image.Rectangle{}, surface(1), svCard.rows, svCard.note)
		underExtra = fmt.Sprintf("%d|%s|%s|%v", svCard.scroll, svCard.title, svCard.blurb, svCard.actions)
	} else {
		drows, dnote = drawerRows(s)
		underHash = hashRows(drawerStyleKey, image.Rectangle{}, image.Rectangle{}, surface(2), drows, dnote)
		underExtra = fmt.Sprintf("%d", s.drawerScroll)
	}

	// Freeze live Settings (t0+t1 -> t3, picker in t4/t5) OR live GPU Drawer (t8+t4+t5 -> t3,
	// picker in t6 + optional t1) so Settings and Drawer both stay 100% GPU with zero CPU r.under
	// fallback and 0 bytes uploaded on return.
	useSettingsFreeze := false
	useDrawerFreeze := false
	if pack == nil || (pack.Card.Blur == 0 && pack.Card.Glow == 0) {
		if isSheet {
			wantSnapKey := fmt.Sprintf("%s|%d|%d|%s|%s|%v|%x",
				sheetStyleKey, sv.st.cat, svCard.scroll, svCard.title, svCard.blurb, svCard.actions, underHash)
			if d.gpuUI.settingsSnapKey == wantSnapKey {
				if _, ok := d.snapshotLivePageToT3(gen, "settings"); ok {
					useSettingsFreeze = true
				}
			}
		} else if d.gpuUI.ensureExtraQuadsV2(d.dev) {
			wantDrawerSnap := fmt.Sprintf("%s|%d|%d|%s|%x",
				drawerStyleKey, s.drawerTab, s.drawerScroll, ukey, underHash)
			wantDrawerPrefix := fmt.Sprintf("%s|%d|%d|%s|",
				drawerStyleKey, s.drawerTab, s.drawerScroll, ukey)
			untouchedMask := d.gpuUI.drawerLive.depsMask &^ (1 << fxSlotDrawerRow)
			if d.gpuUI.drawerSnapKey != wantDrawerSnap &&
				d.gpuUI.drawerLive.valid && d.gpuUI.drawerLive.gen == gen &&
				len(d.gpuUI.drawerSnapKey) >= len(wantDrawerPrefix) &&
				d.gpuUI.drawerSnapKey[:len(wantDrawerPrefix)] == wantDrawerPrefix &&
				d.gpuUI.texOwner[fxSlotDrawer] == fxOwnerSlide &&
				slotDepsMatch(d.dev, d.gpuUI.drawerLive.deps, untouchedMask) {
				// Underlying Drawer rows changed between settled Drawer and opening picker (e.g.
				// radio station list updated): pin all untouched Drawer dependencies (t8/t2/t4)
				// across t5 reallocation, refresh t5 in place, and update ONLY t5's dependency
				// revision so an evicted backdrop can never be legitimized.
				unpin := d.gpuUI.pinSlots(d.gpuUI.drawerLive.depsMask | (1 << fxSlotDrawerRow))
				dpanel := image.Rect(r.w-r.cardIn()-r.drawerW(), r.cardIn(), r.w-r.cardIn(), r.h-r.cardIn())
				dlist := image.Rect(dpanel.Min.X, dpanel.Min.Y+r.headerH(), dpanel.Max.X, dpanel.Max.Y-r.s(8))
				dscroll, _, _, _, _, ok := d.syncRowListRing(
					&d.gpuUI.drawerList, gen, fxSlotDrawerRow, fxOwnerSlide,
					drawerStyleKey, dpanel, dlist, drows, dnote, s.drawerScroll, surface(2), false, now,
				)
				unpin()
				if ok && dscroll == s.drawerScroll && slotDepsMatch(d.dev, d.gpuUI.drawerLive.deps, untouchedMask) {
					dl := &d.gpuUI.drawerList
					d.gpuUI.drawerLive.frame.set1TexW = dl.ring.texW
					d.gpuUI.drawerLive.frame.set1TexH = dl.ring.texH
					d.gpuUI.drawerLive.frame.set1Quads = dl.ring.tileQuads(dlist, float64(dscroll), float64(dscroll), fxQuadFlagScroll|fxQuadFlagSlide)
					d.gpuUI.drawerLive.frame.maxScroll = dl.maxScroll
					d.gpuUI.drawerLive.frame.toScroll = dscroll
					d.gpuUI.drawerLive.frame.fromScroll = float64(dscroll)
					d.gpuUI.drawerLive.frame.sdfQuads = nil
					d.gpuUI.drawerLive.frame.thumbH = 0
					if dl.maxScroll > 0 {
						th := max(float32(dlist.Dy())*float32(dlist.Dy())/float32(max(dl.totalH, 1)), float32(r.sf(30)))
						tx0 := float32(dlist.Max.X - r.s(10))
						d.gpuUI.drawerLive.frame.thumbH = th
						d.gpuUI.drawerLive.frame.sdfQuads = [][12]float32{sdfThumbItem(tx0, tx0+float32(r.sk()*4), lerp(dim, cream, 0.2), fxSDFFlagSlide)}
					}
					d.gpuUI.lastLiveSeq++
					d.gpuUI.drawerLive.seq = d.gpuUI.lastLiveSeq
					if revs, hasRevs := slotRevsOf(d.dev); hasRevs {
						d.gpuUI.drawerLive.deps[fxSlotDrawerRow] = revs[fxSlotDrawerRow]
						d.gpuUI.drawerLive.depsMask |= 1 << fxSlotDrawerRow
					}
					d.gpuUI.drawerSnapKey = wantDrawerSnap
				}
			}
			if d.gpuUI.drawerSnapKey == wantDrawerSnap {
				if _, ok := d.snapshotDrawerToT3(gen); ok {
					useDrawerFreeze = true
				}
			}
		}
	}
	useFreeze := useSettingsFreeze || useDrawerFreeze

	// For Drawer pickers without a GPU-frozen Drawer receipt, fall back to a warm CPU r.under backdrop.
	if !isSheet && !useDrawerFreeze {
		if r.under.gen == 0 || r.under.key != ukey || len(r.under.pix) != len(r.dst.Pix) ||
			now.Before(r.under.at) || now.Sub(r.under.at) >= 5*time.Second {
			return 0, false
		}
	}

	k := r.sk()
	drawOption := func(i, x0, oy int) {
		o := pv.opts[i]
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

	skey := hashPickerOpts(styleKey, pv, card, list)
	ps := &d.gpuUI.picker
	chromeSlot := uint32(fxSlotPage)
	ringSlot := uint32(fxSlotStrip)
	var cardBox image.Rectangle
	var chromeKey string
	if useFreeze {
		if useSettingsFreeze {
			chromeSlot = fxSlotDrawer
			ringSlot = fxSlotDrawerRow
		} else {
			chromeSlot = fxSlotModal
			ringSlot = fxSlotStrip
		}
		shadowPad := int(r.sf(26)) + r.s(10) + 4
		if pack != nil && pack.Card.Shadow > 0 {
			shadowPad = max(shadowPad, r.s(14))
		}
		cardBox = image.Rect(card.Min.X-shadowPad, card.Min.Y-shadowPad, card.Max.X+shadowPad, card.Max.Y+shadowPad).Intersect(r.dst.Rect)
		if cardBox.Empty() {
			cardBox = r.dst.Rect
		}
		chromeKey = fmt.Sprintf("tf|%d|%s|%s|%s|%v|%v|%x", chromeSlot, styleKey, pickID, pv.title, scrolls, cardBox, skey)
		if scrolls {
			chromeKey = fmt.Sprintf("tfs|%d|%s|%s|%s|%v|%v", chromeSlot, styleKey, pickID, pv.title, card, cardBox)
		}
	} else {
		cardBox = r.dst.Rect
		if scrolls {
			chromeKey = fmt.Sprintf("t0s|%s|%s|%s|%d|%d|%d|%x|%s",
				styleKey, pickID, pv.title, sv.st.cat, s.drawerTab, r.under.gen, underHash, underExtra)
		} else {
			chromeKey = fmt.Sprintf("t0|%s|%s|%s|%d|%d|%d|%x|%s|%x",
				styleKey, pickID, pv.title, sv.st.cat, s.drawerTab, r.under.gen, underHash, underExtra, skey)
		}
	}

	// If switching between freeze slots and full-backdrop slots, release old picker slots cleanly.
	if ps.chromeSlot != 0 && ps.chromeSlot != chromeSlot {
		d.gpuUI.releaseOwned(d.dev, ps.chromeSlot, fxOwnerPicker)
		ps.ring.reset(&d.gpuUI, d.dev)
		ps.chromeGen = 0
	}
	if !scrolls && ps.ring.gen != 0 {
		ps.ring.reset(&d.gpuUI, d.dev)
	}

	if useSettingsFreeze {
		// Pin frozen Settings t3 and live Settings t0/t1 while painting picker card t4/t5.
		defer d.gpuUI.pinSlots((1 << fxSlotFrozen) | (1 << fxSlotPage) | (1 << fxSlotStrip))()
	} else if useDrawerFreeze {
		// Pin frozen Drawer t3 and live Drawer t4/t5/t8 while painting picker card t6 (+ optional t1).
		defer d.gpuUI.pinSlots((1 << fxSlotFrozen) | (1 << fxSlotDrawer) | (1 << fxSlotDrawerRow) | (1 << fxSlotBlurB))()
	}

	// Paint picker chrome (+ all static options when !scrolls).
	if ps.chromeGen != gen || ps.chromeKey != chromeKey || ps.chromeSlot != chromeSlot || d.gpuUI.texOwner[chromeSlot] != fxOwnerPicker {
		var (
			portal image.Rectangle
			ctop   int
		)
		err := d.gpuUI.paintOwnedSurface(d.dev, chromeSlot, fxOwnerPicker, cardBox.Dx(), cardBox.Dy(), cardBox, false, true, func(dst *image.RGBA) (int, int, bool) {
			r.paintInto(dst, pressView{}, true, func() {
				r.marked = false
				r.pending = r.pending[:0]
				if useFreeze {
					clear(dst.Pix)
				} else {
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
				}
				crad := r.cardRadius(card, r.cardRad())
				r.roundShadow(card, crad, r.sf(26), r.s(10), shadowAlpha()*1.2)
				r.cardTwo(card, r.cardRad(), surface(4), surface(3))
				r.roundHighlight(card, crad)
				if !scrolls {
					for i := range pv.opts {
						col, row := i/per, i%per
						drawOption(i, card.Min.X+pad+col*(optW+gap), card.Min.Y+titleH+row*optH)
					}
				}
				r.text(fc.header, pv.title, card.Min.X+pad+r.s(6), card.Min.Y+r.s(44), cream)
				r.setPortalPill(image.Rectangle{})
				portal = r.portalPillAt()
				ctop = brightestRGBAFast(dst)
			})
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
		ps.chromeSlot = chromeSlot
		ps.cardBox = cardBox
	}

	var (
		scroll     int
		fromScroll float64
		scrollDur  float32
		everyMs    uint32
		untilMs    uint32
		ringQuads  [][12]float32
		sdfQuads   [][12]float32
		pressQuads [][12]float32
		pressWake  time.Duration
		thumbH     float32
		anim       gpuAnimTouch
	)
	r.pending = r.pending[:0]
	r.pending = append(r.pending, zone{r: r.dst.Rect, kind: zoneDismiss})

	if scrolls {
		scroll = min(max(rawScroll, 0), maxScroll)
		// Pickers scroll by SwipeUp/Down notches while the finger is down; ease every notch over 140 ms.
		fromScroll, scrollDur, everyMs, untilMs = ps.anim.step(skey, scroll, false, now, fxScrollAnimMs)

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
				drawOption(i, x0, i*optH)
			}
			r.dst = origDst
			r.press = origPress
		}

		unpinChrome := d.gpuUI.pinSlots(1 << chromeSlot)
		snapped, ok := ps.ring.sync(d, gen, ringSlot, fxOwnerPicker, skey, list.Min.X, list.Dx(), list.Dy(), totalH, int(fromScroll), scroll, tileHash, paintTile)
		unpinChrome()
		if !ok {
			return 0, false
		}
		if snapped {
			ps.anim.snap(scroll)
			fromScroll, scrollDur, everyMs, untilMs = float64(scroll), 0, 0, 0
		}

		animAt := time.Now()
		anim = newGPUAnimTouch(list, fromScroll, scroll, scrollDur, animAt, 0, 0, 0)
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
		if s.press.on {
			z, ok := zoneInAnimated(r.pending, anim, s.press.at, r.s(zoneSlop), animAt)
			if ok && z.kind == zoneOption {
				if s.press.down && !s.press.since.IsZero() && now.Sub(s.press.since) < fxRowPressDelay {
					pressWake = fxRowPressDelay - now.Sub(s.press.since) + 5*time.Millisecond
				} else {
					pressQuads = append(pressQuads, sdfRectItem(z.r, cream, float32(pressTint), float32(r.sf(10)), 0))
				}
			}
		}
		contentH := float32(totalH)
		thumbH = max(float32(list.Dy())*float32(list.Dy())/contentH, float32(r.sf(30)))
		thumbCol := lerp(dim, cream, 0.2)
		tx0 := float32(list.Max.X - r.s(10))
		sdfQuads = append(sdfQuads, sdfThumbItem(tx0, tx0+float32(r.sk()*4), thumbCol, 0))
		ringQuads = ps.ring.tileQuads(list, fromScroll, float64(scroll), fxQuadFlagScroll)
	} else {
		for i, o := range pv.opts {
			col, row := i/per, i%per
			x0 := card.Min.X + pad + col*(optW+gap)
			y0 := card.Min.Y + titleH + row*optH
			zr := image.Rect(x0-gap/2, y0, x0+optW+gap/2, y0+optH)
			r.pending = append(r.pending, zone{r: zr, kind: zoneOption, opt: i, label: pv.title, value: o})
		}
		if s.press.on {
			if z, ok := zoneIn(r.pending, s.press.at, r.s(zoneSlop)); ok && z.kind == zoneOption {
				pressQuads = append(pressQuads, sdfRectItem(z.r, cream, float32(pressTint), float32(r.sf(10)), 0))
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

	baseTop := ps.chromeTop
	if scrolls {
		baseTop = max(baseTop, ps.ring.top)
	}
	frame := gpuLayerFrame{
		list:         list,
		fromScroll:   fromScroll,
		toScroll:     scroll,
		scrollDur:    scrollDur,
		maxScroll:    maxScroll,
		fadePx:       float32(r.s(26)),
		thumbH:       thumbH,
		thumbPadY:    float32(r.s(4)),
		sdfQuads:     sdfQuads,
		pressQuads:   pressQuads,
		everyMs:      everyMs,
		untilMs:      untilMs,
		baseTop:      baseTop,
		portalPill:   ps.chromePortal,
		clearAlerts:  true,
		forceHeader:  s.headerShown(),
		preserveLive: true,
		animTarget:   animTargetZone,
	}
	if useFreeze {
		frame.baseMode = fxBaseModeT3
		frame.baseReads = 1 << fxSlotFrozen
		frame.dim0 = 0.5
		frame.dim1 = 0.5
		frame.baseTop = max(baseTop, d.gpuUI.freeze.top/2)
		if useSettingsFreeze {
			frame.set0Prog = fxProgQuadT4
			frame.set0Reads = 1 << fxSlotDrawer
		} else {
			frame.set0Prog = fxProgQuadT6
			frame.set0Reads = 1 << fxSlotModal
		}
		frame.set0TexW = ps.cardBox.Dx()
		frame.set0TexH = ps.cardBox.Dy()
		frame.set0Quads = [][12]float32{{
			float32(ps.cardBox.Min.X), float32(ps.cardBox.Min.Y),
			float32(ps.cardBox.Max.X), float32(ps.cardBox.Max.Y),
			0, 0, float32(ps.cardBox.Dx()), float32(ps.cardBox.Dy()),
			0, 1, 0, 0,
		}}
		if scrolls {
			if useSettingsFreeze {
				frame.set1Prog = fxProgQuadT5
				frame.set1Reads = 1 << fxSlotDrawerRow
			} else {
				frame.set1Prog = fxProgQuadT1
				frame.set1Reads = 1 << fxSlotStrip
			}
			frame.set1TexW = ps.ring.texW
			frame.set1TexH = ps.ring.texH
			frame.set1Quads = ringQuads
		}
	} else {
		frame.baseMode = fxBaseModeT0
		frame.baseReads = 1 << fxSlotPage
		frame.dim0 = 1
		frame.dim1 = 1
		if scrolls {
			frame.set0Prog = fxProgQuadT1
			frame.set0Reads = 1 << fxSlotStrip
			frame.set0TexW = ps.ring.texW
			frame.set0TexH = ps.ring.texH
			frame.set0Quads = ringQuads
		}
	}
	nextCap, ok := d.presentGPULayerFrame(s, gen, frame)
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
		baseMode:     fxBaseModeT0,
		baseReads:    1 << fxSlotPage,
		dim0:         1,
		dim1:         1,
		list:         g.view,
		fromScroll:   fromScroll,
		toScroll:     scroll,
		scrollDur:    scrollDur,
		maxScroll:    maxScroll,
		fadePx:       float32(r.s(20)),
		thumbH:       thumbH,
		thumbPadY:    float32(r.s(4)),
		set0Prog:     fxProgQuadT1,
		set0Reads:    1 << fxSlotStrip,
		set0TexW:     ls.ring.texW,
		set0TexH:     ls.ring.texH,
		set0Quads:    quads,
		sdfQuads:     sdfQuads,
		everyMs:      everyMs,
		untilMs:      untilMs,
		baseTop:      max(ls.chromeTop, ls.ring.top),
		portalPill:   ls.chromePortal,
		clearAlerts:  true,
		preserveLive: true,
		animTarget:   animTargetLib,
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
