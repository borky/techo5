//go:build !dot && !spot && !panel

package display

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"image"
	"log/slog"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/ytapp"
)

// GPU 60 fps scroll compositor for the standalone YouTube app (fork-only, FORK.md), powered by the
// Unified GPU Layer Runtime (gpu_runtime_fork.go):
//   - t0 (fxSlotPage, fxOwnerYTApp): static YouTube chrome painted directly into shared memfd and
//     hole-punched immediately after upload (0 B Go heap, 0 B resident memfd).
//   - t1 (fxSlotStrip, fxOwnerYTApp): 2x-viewport tiled scroll ring (gpuScrollRing) with per-tile
//     content+thumbnail hashing — removes the 4,096 px height limit and repaints ONLY the single
//     256 px tile affected when a thumbnail finishes decoding.
//   - Set 2 (fxProgQuadSDF): animated scrollbar thumb; Set 3 (fxProgOverlay): Mode B overlays.
//   - 1:1 fingertip tracking while finger is down; smooth 140 ms cubic ease-out on release.

type gpuYTAppState struct {
	chromeGen    uint64
	chromeKey    string
	chromeView   image.Rectangle
	chromeZones  []ytZone
	chromePortal image.Rectangle
	chromeTop    int

	ring gpuScrollRing
	anim gpuScrollAnim

	// Translucent search keyboard + autocomplete suggestions overlay cached in t4 (fxSlotDrawer,
	// free whenever !s.showDrawer) so typing never repaints the hot YouTube video grid in t1.
	kbGen   uint64
	kbKey   string
	kbZones []ytZone
	kbTop   int

	// GPU YouTube Options modal (t4 card chrome + t5 scrollable row strip over frosted t8/t3).
	optChromeGen   uint64
	optChromeKey   string
	optChromeZones []ytZone
	optChromeTop   int
	optStripGen    uint64
	optStripKey    string
	optStripW      int
	optStripH      int
	optStripTop    int
	optAnim        gpuScrollAnim
}

func (g *gpuUIState) invalidateYTAppSlot(slot uint32) {
	switch slot {
	case fxSlotPage:
		g.ytapp.chromeGen = 0
	case fxSlotStrip:
		g.ytapp.ring.invalidate()
	case fxSlotDrawer:
		g.ytapp.kbGen = 0
		g.ytapp.optChromeGen = 0
	case fxSlotDrawerRow:
		g.ytapp.optStripGen = 0
	}
}

func (g *gpuUIState) resetYTApp(dev interface{ ReleaseFXTexture(uint32) }) {
	g.clearLastLive("ytapp")
	hadOpt := g.ytapp.optChromeGen != 0 || g.ytapp.optStripGen != 0 || g.texOwner[fxSlotDrawerRow] == fxOwnerYTApp
	if g.ytapp.chromeGen == 0 && g.ytapp.ring.gen == 0 && g.ytapp.kbGen == 0 && !hadOpt &&
		g.texOwner[fxSlotPage] != fxOwnerYTApp && g.texOwner[fxSlotStrip] != fxOwnerYTApp &&
		g.texOwner[fxSlotDrawer] != fxOwnerYTApp {
		return
	}
	g.ytapp.chromeKey = ""
	g.ytapp.chromeGen = 0
	g.ytapp.chromeZones = nil
	g.ytapp.kbGen = 0
	g.ytapp.kbKey = ""
	g.ytapp.kbZones = nil
	g.ytapp.optChromeGen, g.ytapp.optChromeKey, g.ytapp.optChromeZones = 0, "", nil
	g.ytapp.optStripGen, g.ytapp.optStripKey, g.ytapp.optStripW, g.ytapp.optStripH = 0, "", 0, 0
	g.ytapp.optAnim.reset()
	g.ytapp.anim.reset()
	g.ytapp.ring.reset(g, dev)
	if dev != nil {
		g.releaseOwned(dev, fxSlotPage, fxOwnerYTApp)
		g.releaseOwned(dev, fxSlotDrawer, fxOwnerYTApp)
		g.releaseOwned(dev, fxSlotDrawerRow, fxOwnerYTApp)
		if g.freeze.source == "ytapp" {
			g.resetBlur(dev)
			g.resetFreeze(dev)
		}
	}
}

// gpuYTAppBlocked checks full-screen takeovers and higher-precedence pages (transient Mode B
// overlays like streaming/listening dot, volume bar, call bar, notifications, reminders, popups,
// announcements, and update dialog composite over GPU YouTube via Mode B).
func gpuYTAppBlocked(s scene) bool {
	return gpuTakeoverBlocked(s) ||
		s.showSheet || s.showCamera || s.showAlert || s.showCalendar || s.addonPage != nil
}

func (d *Display) tryGPUYTApp(s scene, now time.Time) (time.Duration, bool) {
	v := s.ytapp
	if v == nil || gpuYTAppBlocked(s) {
		d.gpuUI.resetYTApp(d.dev)
		return 0, false
	}
	if v.optionsOpen && !v.profilesOpen && !v.loginOpen {
		return d.tryGPUYTAppOptions(s, now)
	}
	if d.gpuUI.ytapp.optChromeGen != 0 || d.gpuUI.ytapp.optStripGen != 0 ||
		d.gpuUI.texOwner[fxSlotDrawerRow] == fxOwnerYTApp {
		d.gpuUI.ytapp.optChromeGen, d.gpuUI.ytapp.optChromeKey, d.gpuUI.ytapp.optChromeZones = 0, "", nil
		d.gpuUI.ytapp.optStripGen, d.gpuUI.ytapp.optStripKey, d.gpuUI.ytapp.optStripW, d.gpuUI.ytapp.optStripH = 0, "", 0, 0
		d.gpuUI.ytapp.optAnim.reset()
		d.gpuUI.releaseOwned(d.dev, fxSlotDrawerRow, fxOwnerYTApp)
		if !v.typing {
			d.gpuUI.releaseOwned(d.dev, fxSlotDrawer, fxOwnerYTApp)
		}
		if d.gpuUI.freeze.source == "ytapp" {
			d.gpuUI.resetBlur(d.dev)
			d.gpuUI.resetFreeze(d.dev)
		}
	}
	if v.profilesOpen || v.loginOpen || v.needsSignIn || v.resolving ||
		(v.tab == ytapp.TabPlaylists && v.openPlaylistID == "") || len(v.items) == 0 {
		d.gpuUI.resetYTApp(d.dev)
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}

	r := d.r
	r.useFont()

	sk := skin()
	fk := r.faceKey()
	pack := skinPackOf(sk)
	styleKey := fmt.Sprintf("ytapp|%v|%v|%v|%v|%v|%v|%dx%d|%v|%s|%s|%p",
		walnut, amber, cream, dim, ember, dark(), r.w, r.h, fk, screenLang(), sk, pack)

	avSide := r.s(36)
	avCached := ytPics.has(v.active.AvatarURL, avSide, avSide, true)
	chromeKey := fmt.Sprintf("%s|%s|%s|%t|%s|%s|%s|%t|%s|%s|%s|%t|%t|%t|%s|%t|%t|%t",
		styleKey, v.tab, v.query, v.typing, v.draft, v.openPlaylistID, v.openPlaylistTitle, v.signedIn, v.active.ID, v.active.Name, v.active.AvatarURL, avCached,
		v.videoOff, s.muted, s.linkDown, s.addonListening, s.unlitMute, s.micOffSaid())

	st := &d.gpuUI.ytapp
	if st.chromeGen != gen || st.chromeKey != chromeKey || d.gpuUI.texOwner[fxSlotPage] != fxOwnerYTApp {
		var (
			cz       []ytZone
			viewRect image.Rectangle
			portal   image.Rectangle
			ctop     int
		)
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerYTApp, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.marked = false
			fillCanvas(r.dst, surface(0))
			viewRect = r.ytDrawChrome(v, &cz)
			r.setPortalPill(image.Rectangle{})
			r.header(s)
			portal = r.portalPillAt()
			ctop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: ytapp chrome surface paint failed", "err", err)
			return 0, false
		}
		st.chromePortal = portal
		st.chromeZones = append(st.chromeZones[:0], cz...)
		st.chromeView = viewRect
		st.chromeTop = ctop
		st.chromeGen = gen
		st.chromeKey = chromeKey
	}

	viewRect := st.chromeView
	sp := r.ytGridMetrics(viewRect, len(v.items), v.loadingMore)
	if sp.rows == 0 || sp.totalH <= 0 || viewRect.Dx() <= 0 || viewRect.Dy() <= 0 {
		d.gpuUI.resetYTApp(d.dev)
		return 0, false
	}

	lkey := hashYTAppLayout(styleKey, viewRect, sp, len(v.items), v.loadingMore)
	scroll := min(max(v.scroll, 0), sp.maxScroll)
	// YouTube scrolls by SwipeUp/Down notches while the finger is down; ease every notch over 140 ms.
	fromScroll, scrollDur, everyMs, untilMs := st.anim.step(lkey, scroll, false, now, fxScrollAnimMs)

	prefTileH, _ := preferredRingTileH(d.dev)
	tileH := prefTileH

	tileHash := func(tileK int) uint64 {
		cY0 := tileK * tileH
		cY1 := min(cY0+tileH, sp.totalH)
		firstRow := max(0, cY0/sp.rowPitch)
		lastRow := min(sp.rows, (cY1+sp.rowPitch-1)/sp.rowPitch)
		const prime uint64 = 1099511628211
		var h uint64 = 14695981039346656037
		for row := firstRow; row < lastRow; row++ {
			h ^= hashYTAppRow(sp, v.items, row)
			h *= prime
		}
		if h == 0 {
			return 1
		}
		return h
	}
	fullClip := image.Rect(0, 0, viewRect.Dx(), sp.totalH)
	paintTile := func(tileDst *image.RGBA, tileK, cY0, cY1 int) {
		firstRow := max(0, cY0/sp.rowPitch)
		lastRow := min(sp.rows, (cY1+sp.rowPitch-1)/sp.rowPitch)
		origDst, origW, origH := r.paint.dst, r.paint.w, r.paint.h
		r.paint.dst = tileDst
		r.paint.w = tileDst.Rect.Dx()
		r.paint.h = tileDst.Rect.Dy()
		defer func() { r.paint.dst, r.paint.w, r.paint.h = origDst, origW, origH }()
		p := &r.paint
		for row := firstRow; row < lastRow; row++ {
			ry := row * sp.rowPitch
			for col := 0; col < sp.cols; col++ {
				idx := row*sp.cols + col
				if idx >= len(v.items) {
					break
				}
				x := col * (sp.cardW + sp.gap)
				cr := image.Rect(x, ry, x+sp.cardW, ry+sp.cardH)
				r.ytDrawCardTo(p, cr, fullClip, sp.thumbH, v.items[idx])
			}
		}
	}

	snapped, ok := st.ring.sync(d, gen, fxSlotStrip, fxOwnerYTApp, lkey, 0, viewRect.Dx(), viewRect.Dy(), sp.totalH, int(fromScroll), scroll, tileHash, paintTile)
	if !ok {
		return 0, false
	}
	if snapped {
		st.anim.snap(scroll)
		fromScroll, scrollDur, everyMs, untilMs = float64(scroll), 0, 0, 0
	}

	// Optional translucent search keyboard + suggestion chips cached in t4 (fxSlotDrawer),
	// keeping the video thumbnail grid in t1 hot across keystrokes.
	var kbQuads [][12]float32
	var kbSetReads uint32
	var kbProg uint32
	if v.typing {
		kbKey := fmt.Sprintf("%s|%v|%t|%t|%q", styleKey, viewRect, v.shifted, v.symbols, v.suggestions)
		if st.kbGen != gen || st.kbKey != kbKey || d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerYTApp {
			var kz []ytZone
			var ktop int
			err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotDrawer, fxOwnerYTApp, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
				clear(dst.Pix)
				origDst := r.dst
				origPress := r.press
				r.dst = dst
				r.press.on = false
				kbTop := r.ytBottomKBTop()
				if len(v.suggestions) > 0 {
					r.ytDrawSuggestions(viewRect, kbTop, v.suggestions, &kz)
				}
				r.ytDrawBottomKeyboard(v.shifted, v.symbols)
				ktop = brightestRGBAFast(dst)
				r.dst = origDst
				r.press = origPress
				return 0, 0, true
			})
			if err != nil {
				slog.Warn("gpu ui: ytapp keyboard surface paint failed", "err", err)
				return 0, false
			}
			st.kbZones = append(st.kbZones[:0], kz...)
			st.kbTop = ktop
			st.kbGen = gen
			st.kbKey = kbKey
			st.optChromeGen = 0
		}
		kbProg = fxProgQuadT4
		kbSetReads = 1 << fxSlotDrawer
		kbQuads = [][12]float32{{
			0, 0, float32(r.w), float32(r.h),
			0, 0, float32(r.w), float32(r.h),
			0, 1, 0, 0,
		}}
	}

	// Publish exact hit zones (chrome + visible video cards + optional suggestion chips on top).
	// Capture fresh time after any cold tile/chrome/keyboard paints so anim.at matches helper submit.
	animAt := time.Now()
	anim := newGPUAnimTouch(viewRect, fromScroll, scroll, scrollDur, animAt, 0, 0, 0)
	zones := make([]ytZone, 0, len(st.chromeZones)+sp.cols*4+len(st.kbZones))
	zones = append(zones, st.chromeZones...)
	if anim.active && sp.rows > 0 {
		loY := min(scroll, max(0, int(fromScroll)))
		hiY := max(scroll, int(fromScroll)+1) + viewRect.Dy()
		firstRow := max(0, loY/sp.rowPitch)
		lastRow := min(sp.rows-1, hiY/sp.rowPitch+1)
		for row := firstRow; row <= lastRow; row++ {
			y := viewRect.Min.Y + row*sp.rowPitch - scroll
			for col := 0; col < sp.cols; col++ {
				idx := row*sp.cols + col
				if idx >= len(v.items) {
					break
				}
				x := viewRect.Min.X + col*(sp.cardW+sp.gap)
				zones = append(zones, ytZone{r: image.Rect(x, y, x+sp.cardW, y+sp.cardH), kind: "card", id: v.items[idx].ID, idx: idx})
			}
		}
	} else {
		r.ytPublishGridZones(viewRect, v, scroll, &zones)
	}
	if v.typing {
		zones = append(zones, st.kbZones...)
	}
	r.zmu.Lock()
	r.ytZones = ytAppZones{
		zones:     zones,
		maxScroll: sp.maxScroll,
		anim:      anim,
	}
	r.zmu.Unlock()

	quads := st.ring.tileQuads(viewRect, fromScroll, float64(scroll), fxQuadFlagScroll)
	var sdfQuads [][12]float32
	var thumbH float32
	if sp.maxScroll > 0 && !v.typing {
		contentH := float32(max(sp.totalH, 1))
		thumbH = max(float32(viewRect.Dy())*float32(viewRect.Dy())/contentH, float32(r.s(40)))
		thumbCol := lerp(dim, cream, 0.4)
		tx0 := float32(viewRect.Max.X - r.s(3))
		sdfQuads = append(sdfQuads, sdfThumbItem(tx0, tx0+float32(r.s(6)), thumbCol, 0))
	}

	baseTop := max(st.chromeTop, st.ring.top)
	if v.typing {
		baseTop = max(baseTop, st.kbTop)
	}
	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseMode:       fxBaseModeT0,
		baseReads:      1 << fxSlotPage,
		dim0:           1,
		dim1:           1,
		list:           viewRect,
		fromScroll:     fromScroll,
		toScroll:       scroll,
		scrollDur:      scrollDur,
		maxScroll:      sp.maxScroll,
		fadePx:         float32(r.s(18)),
		thumbH:         thumbH,
		thumbPadY:      float32(r.s(4)),
		set0Prog:       fxProgQuadT1,
		set0Reads:      1 << fxSlotStrip,
		set0TexW:       st.ring.texW,
		set0TexH:       st.ring.texH,
		set0Quads:      quads,
		set1Prog:       kbProg,
		set1Reads:      kbSetReads,
		set1TexW:       r.w,
		set1TexH:       r.h,
		set1Quads:      kbQuads,
		sdfQuads:       sdfQuads,
		everyMs:        everyMs,
		untilMs:        untilMs,
		baseTop:        baseTop,
		portalPill:     st.chromePortal,
		clearAlerts:    true,
		ytappActive:    true,
		snapshotSource: "ytapp",
		animTarget:     animTargetYTApp,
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
	return next, true
}

// hashYTAppLayout hashes only grid geometry, style, item count, and loading state so arriving
// thumbnails never invalidate unaffected tiles/rows.
func hashYTAppLayout(styleKey string, view image.Rectangle, sp ytGridSpec, itemCount int, loadingMore bool) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeInt := func(v int) {
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		h.Write(buf[:])
	}
	h.Write([]byte(styleKey))
	writeInt(view.Min.X)
	writeInt(view.Min.Y)
	writeInt(view.Max.X)
	writeInt(view.Max.Y)
	writeInt(sp.cols)
	writeInt(sp.cardW)
	writeInt(sp.cardH)
	writeInt(sp.rowPitch)
	writeInt(sp.totalH)
	writeInt(itemCount)
	if loadingMore {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// hashYTAppRow computes a non-zero 64-bit FNV-1a hash of the video cards in grid row r, including
// each card's thumbnail availability so a newly decoded thumbnail dirties ONLY its own row/tile.
func hashYTAppRow(sp ytGridSpec, items []ytapp.VideoItem, row int) uint64 {
	const (
		fnvOffset64 uint64 = 14695981039346656037
		prime       uint64 = 1099511628211
	)
	h := fnvOffset64
	mixStr := func(s string) {
		for i := 0; i < len(s); i++ {
			h ^= uint64(s[i])
			h *= prime
		}
		h ^= 0xff
		h *= prime
	}
	for col := 0; col < sp.cols; col++ {
		idx := row*sp.cols + col
		if idx >= len(items) {
			h ^= 0xfe
			h *= prime
			break
		}
		it := items[idx]
		mixStr(it.ID)
		mixStr(it.Title)
		mixStr(it.Channel)
		mixStr(it.Meta)
		mixStr(it.Duration)
		mixStr(it.ThumbURL)
		if ytPics.has(it.ThumbURL, sp.cardW, sp.thumbH, false) {
			h ^= 1
		} else {
			h ^= 2
		}
		h *= prime
	}
	if h == 0 {
		return 1 // 0 is reserved for "unpainted in VRAM"
	}
	return h
}

// tryGPUYTAppOptions renders the scrollable YouTube Options modal at 60 fps (including smooth
// 140 ms cubic scrolling on Show 5) over a frosted v2 Kawase YouTube backdrop (t3 -> t7 -> t8),
// keeping the hot YouTube grid intact in t0/t1. On stock abi=0 helpers without v2 t3 flattening,
// it falls back to CPU so the dimmed video grid stays visible behind the modal.
func (d *Display) tryGPUYTAppOptions(s scene, now time.Time) (time.Duration, bool) {
	v := s.ytapp
	if v == nil || d.dev == nil || d.r == nil {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()
	st := &d.gpuUI.ytapp

	// Backdrop: flatten live YouTube grid (t0+t1) into t3 and Kawase blur into t8 (v2 helper).
	// Pin t3/t7/t8 across modal chrome/list allocations until presentGPULayerFrame returns.
	snapKey, ok := d.snapshotLivePageToT3(gen, "ytapp")
	if !ok {
		return 0, false
	}
	defer d.gpuUI.pinSlots((1 << fxSlotFrozen) | (1 << fxSlotBlurA) | (1 << fxSlotBlurB))()

	baseProg := fxProgLayerBase
	baseMode := fxBaseModeT3
	baseReads := uint32(1 << fxSlotFrozen)
	bgTop := d.gpuUI.freeze.top
	if d.gpuUI.prepareKawaseBlur(d.dev, "ytopt|"+snapKey, 4.0, 1<<fxSlotFrozen, r.w, r.h, 1.0) {
		baseProg = fxProgBlurBase
		baseReads = 1 << fxSlotBlurB
	}

	m := r.ytOptionsLayout()
	maxTex := gpuMaxTexLimit(d.dev, fxScrollMaxStripH)
	if m.totalH <= 0 || m.totalH > maxTex || m.listView.Dx() <= 0 || m.listView.Dy() <= 0 {
		return 0, false
	}

	sk := skin()
	fk := r.faceKey()
	pack := skinPackOf(sk)
	styleKey := fmt.Sprintf("ytopt|%v|%v|%v|%v|%v|%v|%dx%d|%v|%s|%s|%p",
		walnut, amber, cream, dim, ember, dark(), r.w, r.h, fk, screenLang(), sk, pack)

	// 1. Options modal card chrome (shadow, card, title, close button, track) in hole-punched t4.
	chromeKey := fmt.Sprintf("%s|%v|%v|%d", styleKey, m.card, m.listView, m.maxScroll)
	if st.optChromeGen != gen || st.optChromeKey != chromeKey || d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerYTApp {
		var cz []ytZone
		var ctop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotDrawer, fxOwnerYTApp, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.ytDrawOptionsChrome(m, &cz)
			ctop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: ytapp options chrome surface paint failed", "err", err)
			return 0, false
		}
		st.optChromeZones = append(st.optChromeZones[:0], cz...)
		st.optChromeTop = ctop
		st.optChromeGen = gen
		st.optChromeKey = chromeKey
		st.kbGen = 0
	}

	// 2. Options scrollable section & row strip in hole-punched t5.
	stripKey := styleKey + fmt.Sprintf("|%d|%d", m.listView.Dx(), m.totalH)
	for _, sec := range m.sections {
		stripKey += "|" + sec.Title()
		for _, it := range sec.Items {
			on := it.On != nil && it.On()
			val := ""
			if it.Value != nil {
				val = it.Value()
			}
			sub := ""
			if it.Sub != nil {
				sub = it.Sub()
			}
			stripKey += fmt.Sprintf("|%s:%s:%s:%t:%s", it.ID, it.Label(), sub, on, val)
		}
	}
	stripW, stripH := m.listView.Dx(), m.totalH
	if st.optStripGen != gen || st.optStripKey != stripKey || st.optStripW != stripW || st.optStripH != stripH ||
		d.gpuUI.texOwner[fxSlotDrawerRow] != fxOwnerYTApp {
		var stop int
		stripRect := image.Rect(0, 0, stripW, stripH)
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotDrawerRow, fxOwnerYTApp, stripW, stripH, stripRect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst, origW, origH := r.paint.dst, r.paint.w, r.paint.h
			origPress := r.press
			r.paint.dst, r.paint.w, r.paint.h = dst, stripW, stripH
			r.press.on = false
			r.ytDrawOptionsItems(m, 0, 0, stripRect, nil)
			stop = brightestRGBAFast(dst)
			r.paint.dst, r.paint.w, r.paint.h = origDst, origW, origH
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: ytapp options strip surface paint failed", "err", err)
			return 0, false
		}
		st.optStripGen = gen
		st.optStripKey = stripKey
		st.optStripW, st.optStripH = stripW, stripH
		st.optStripTop = stop
	}

	scroll := min(max(v.optionsScroll, 0), m.maxScroll)
	animKey := sha256.Sum256([]byte(chromeKey))
	fromScroll, scrollDur, everyMs, untilMs := st.optAnim.step(animKey, scroll, false, now, fxScrollAnimMs)

	// Guard against unexpected backdrop loss before submitting.
	if (baseReads&(1<<fxSlotBlurB)) != 0 && d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerBlur {
		return 0, false
	}
	if (baseReads&(1<<fxSlotFrozen)) != 0 && d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		return 0, false
	}

	// Publish exact hit zones (modal backdrop close, card noop, close button, and option rows).
	// When scrolling, emit unclipped rows over the full swept range so mid-ease taps hit visible
	// outgoing/incoming rows cleanly and clip to listView at touch time.
	animAt := time.Now()
	anim := newGPUAnimTouch(m.listView, fromScroll, scroll, scrollDur, animAt, 0, 0, 0)
	zones := make([]ytZone, 0, len(st.optChromeZones)+8)
	zones = append(zones, st.optChromeZones...)
	if anim.active {
		loY := min(scroll, max(0, int(fromScroll)))
		hiY := max(scroll, int(fromScroll)+1) + m.listView.Dy()
		r.ytOptionsRowZonesRange(m, scroll, loY, hiY, false, &zones)
	} else {
		r.ytOptionsRowZones(m, scroll, &zones)
	}
	r.zmu.Lock()
	r.ytZones = ytAppZones{
		zones:        zones,
		optMaxScroll: m.maxScroll,
		anim:         anim,
	}
	r.zmu.Unlock()

	cardQuads := [][12]float32{{
		0, 0, float32(r.w), float32(r.h),
		0, 0, float32(r.w), float32(r.h),
		0, 1, 0, 0,
	}}
	listQuads := [][12]float32{{
		float32(m.listView.Min.X), float32(m.listView.Min.Y),
		float32(m.listView.Max.X), float32(m.listView.Min.Y + stripH),
		0, 0, float32(stripW), float32(stripH),
		float32(fxQuadFlagScroll), 1, 0, 0,
	}}
	var sdfQuads [][12]float32
	var thumbH float32
	if m.maxScroll > 0 {
		trackH := max(m.listView.Dy()-2*r.s(4), 1)
		thumbH = float32(max(r.s(36), trackH*m.listView.Dy()/max(m.totalH, 1)))
		thumbCol := lerp(dim, cream, 0.4)
		sdfQuads = append(sdfQuads, sdfThumbItem(float32(m.listView.Max.X-r.s(6)), float32(m.listView.Max.X), thumbCol, 0))
	}

	// Match ytDrawOptionsModal's r.dimAll(0.72): remaining backdrop brightness = 1 - 0.72 = 0.28.
	const optDim float32 = 1.0 - 0.72
	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseProg:    baseProg,
		baseMode:    baseMode,
		baseReads:   baseReads,
		dim0:        optDim,
		dim1:        optDim,
		list:        m.listView,
		fromScroll:  fromScroll,
		toScroll:    scroll,
		scrollDur:   scrollDur,
		maxScroll:   m.maxScroll,
		fadePx:      0,
		thumbH:      thumbH,
		thumbPadY:   float32(r.s(4)),
		set0Prog:    fxProgQuadT4,
		set0Reads:   1 << fxSlotDrawer,
		set0TexW:    r.w,
		set0TexH:    r.h,
		set0Quads:   cardQuads,
		set1Prog:    fxProgQuadT5,
		set1Reads:   1 << fxSlotDrawerRow,
		set1TexW:    stripW,
		set1TexH:    stripH,
		set1Quads:   listQuads,
		sdfQuads:    sdfQuads,
		everyMs:     everyMs,
		untilMs:     untilMs,
		baseTop:     max(bgTop, st.optChromeTop, st.optStripTop),
		portalPill:  st.chromePortal,
		clearAlerts: true,
		forceHeader: s.headerShown(),
		ytappActive: true,
		animTarget:  animTargetYTApp,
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
	return next, true
}
