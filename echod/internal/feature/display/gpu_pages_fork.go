//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"math"
	"slices"
	"time"

	"golang.org/x/image/font"
)

// Fork-only GPU Full-Page Compositors:
//   - Calendar (s.showCalendar): cached t0 page + instant 60 fps SDF press highlight + Mode B.
//   - Weather Alerts (s.showAlert): cached t0 page + instant 60 fps SDF press highlight + Mode B.
//   - Control Deck (s.showDeck): cached t0 page + 60 fps t3 horizontal grid slide transition on
//     page switches (keeping shared footer stationary) + instant 60 fps SDF press highlight + Mode B.
//   - Now Playing Steady Playback (s.nowPlaying && !s.musicSeek.shown): cached static t0 page
//     (including walnut theme ground and footer) + compact GPU glyph atlas in t4 for live MM:SS
//     elapsed time + Set 2 SDF progress fill & knob — cutting 1 Hz music playback from ~40 ms
//     full-screen CPU redraws to <0.2 ms (0 uploads!).

const deckTransDur = 180 * time.Millisecond

type gpuPagesState struct {
	kind       string // "calendar", "alert", "deck", "nowplaying"
	gen        uint64
	key        string
	keyNoPress string
	top        int

	// Cached hit zones restored on every cache hit.
	calHits   []calHit
	alertMax  int
	deckZones []image.Rectangle
	deckClose image.Rectangle
	deckPill  image.Rectangle

	// Deck 60 fps horizontal push-reveal transition on page switches & press state tracking.
	deckPage        int
	deckTransAt     time.Time
	deckTransDir    float32
	deckTransLive   bool
	deckPressActive bool

	// Now Playing live progress bar + glyph atlas state.
	npBarRect    image.Rectangle
	npFillCol    color.RGBA
	npTappable   bool
	npElapsedX   int
	npElapsedY   int
	npTextCol    color.RGBA
	npTextFace   font.Face
	npModern     bool
	npAtlas      *gpuGlyphAtlas
	npAtlasGen   uint64
	npAtlasKey   string
	npAtlasW     int
	npAtlasH     int
	npSeekZone   seekZone
	npHasSeek    bool
	npMarqueeGen uint64
	npMarqueeKey string

	// Cloudy weather forecast (fxCloudy) cached background (t0), drifting cloud sprite (t4),
	// and premultiplied foreground (t1).
	cloudyRect image.Rectangle
	cloudyW    int
	cloudyH    int
}

func (g *gpuUIState) resetPages(dev interface{ ReleaseFXTexture(uint32) }) {
	pg := &g.pages
	if pg.kind != "" {
		g.clearLastLive(pg.kind)
	}
	if pg.gen == 0 && pg.key == "" && pg.npAtlasGen == 0 &&
		g.texOwner[fxSlotPage] != fxOwnerPages &&
		g.texOwner[fxSlotStrip] != fxOwnerPages &&
		g.texOwner[fxSlotDrawer] != fxOwnerPages {
		return
	}
	pg.kind, pg.gen, pg.key, pg.keyNoPress, pg.top = "", 0, "", "", 0
	pg.calHits, pg.alertMax = nil, 0
	pg.deckZones, pg.deckClose, pg.deckPill = nil, image.Rectangle{}, image.Rectangle{}
	pg.deckTransLive, pg.deckPressActive = false, false
	pg.npBarRect, pg.npAtlas, pg.npAtlasGen, pg.npAtlasKey = image.Rectangle{}, nil, 0, ""
	pg.npTextFace, pg.npAtlasW, pg.npAtlasH, pg.npHasSeek = nil, 0, 0, false
	pg.cloudyRect, pg.cloudyW, pg.cloudyH = image.Rectangle{}, 0, 0
	if dev != nil {
		g.releaseOwned(dev, fxSlotPage, fxOwnerPages)
		g.releaseOwned(dev, fxSlotStrip, fxOwnerPages)
		g.releaseOwned(dev, fxSlotDrawer, fxOwnerPages)
	}
}

func (g *gpuUIState) deckBusy(s scene) bool {
	if !s.showDeck {
		return false
	}
	return g.pages.deckTransLive || s.press.on || g.pages.deckPressActive
}

func (d *Display) gpuSimplePageBlocked(s scene) bool {
	return s.showSheet || s.showDrawer || gpuTakeoverBlocked(s) || s.ytapp != nil ||
		s.showCamera || s.addonPage != nil || s.custom.name != "" || s.showCast ||
		s.showRadar || s.showWeather || s.eq != nil
}

func hashThemeColors(h *fnv64) {
	h.bool(dark())
	h.str(skin())
	h.rgba(walnut)
	h.rgba(amber)
	h.rgba(cream)
	h.rgba(dim)
	h.rgba(ember)
}

// tryGPUCalendar renders the Calendar page (s.showCalendar) cached in t0 with instant 60 fps GPU
// press feedback via fxProgQuadSDF and Mode B overlays.
func (d *Display) tryGPUCalendar(s scene, now time.Time) (time.Duration, bool) {
	if !s.showCalendar || d.gpuSimplePageBlocked(s) || s.showAlert || s.showDeck || s.showDash {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()

	v := s.cal
	h := newFNV64()
	h.str("cal")
	h.u64(uint64(v.month.Unix()))
	h.u64(uint64(v.day.Unix()))
	h.bool(v.week)
	h.bool(v.agenda)
	h.u64(uint64(v.scroll))
	h.bool(v.loaded)
	h.bool(v.chipsOpen)
	h.u64(uint64(v.trouble))
	h.str(v.now.Format("200601021504"))
	if v.detail != nil {
		h.byte(1)
		h.str(v.detail.Summary)
		h.str(v.detail.Calendar)
		h.str(v.detail.Location)
		h.str(v.detail.Description)
		h.u64(uint64(v.detail.Start.Unix()))
		h.u64(uint64(v.detail.End.Unix()))
		h.bool(v.detail.AllDay)
	}
	for _, ev := range v.events {
		h.str(ev.Summary)
		h.str(ev.Calendar)
		h.str(ev.Location)
		h.u64(uint64(ev.Start.Unix()))
		h.u64(uint64(ev.End.Unix()))
		h.bool(ev.AllDay)
	}
	look := r.look()
	h.bool(look.monday)
	h.bool(look.timeline)
	h.bool(look.refined)
	h.bool(look.monthFull)
	h.bool(look.icons)
	h.bool(look.week)
	h.bool(look.smallChips)
	h.bool(look.weather)
	for _, o := range v.order {
		h.str(o)
		h.str(v.names[o])
	}
	for _, hd := range v.hidden {
		h.str(hd)
	}
	for _, fc := range v.forecast {
		h.u64(uint64(fc.When.Unix()))
		h.str(fc.Condition)
		h.u64(uint64(int(fc.High * 10)))
		h.u64(uint64(int(fc.Low * 10)))
	}
	hashThemeColors(&h)
	h.u64(uint64(r.w))
	h.u64(uint64(r.h))
	h.str(r.font)
	h.u64(r.fontGen)
	h.u64(uint64(r.textSize))
	h.str(screenLang())
	key := fmt.Sprintf("cal|%x", h.h)

	pg := &d.gpuUI.pages
	if pg.kind != "calendar" || pg.gen != gen || pg.key != key || d.gpuUI.texOwner[fxSlotPage] != fxOwnerPages {
		var ptop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerPages, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			fillCanvas(dst, walnut)
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.calendarPage(s)
			r.calMu.Lock()
			pg.calHits = append(pg.calHits[:0], r.calHits...)
			r.calMu.Unlock()
			ptop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu pages: calendar upload failed", "err", err)
			return 0, false
		}
		pg.kind, pg.gen, pg.key, pg.top = "calendar", gen, key, ptop
	}
	r.calMu.Lock()
	r.calHits = append(r.calHits[:0], pg.calHits...)
	r.calMu.Unlock()

	// Match pressCalendar() (press_show.go): stop on the FIRST (topmost) hit containing the press
	// so modal detail/chip overlays never leak press highlights to controls underneath!
	var sdfQuads [][12]float32
	if s.press.on {
		for i := len(pg.calHits) - 1; i >= 0; i-- {
			ht := pg.calHits[i]
			if !s.press.at.In(ht.r) {
				continue
			}
			switch ht.kind {
			case calNone, calOutside, calInside:
				// Modal scrim or modal background: swallow press without highlighting underneath.
			case calChipsDone:
				if ht.r != r.dst.Rect {
					in := ht.r.Inset(r.s(6))
					if in.Empty() {
						in = ht.r
					}
					sdfQuads = append(sdfQuads, sdfRectItem(in, cream, pressTint, float32(in.Dy())/2, 0))
				}
			case calViewDay, calViewWeek, calMonthView:
				in := ht.r.Inset(r.s(6))
				if !in.Empty() {
					sdfQuads = append(sdfQuads, sdfRectItem(in, cream, pressTint, float32(in.Dy())/2, 0))
				}
			case calPrev, calNext, calToday, calDone, calBack, calClose:
				// Header pill buttons register hit rects expanded by r.s(6) slop; inset back to visual pill.
				in := ht.r.Inset(r.s(6))
				if in.Empty() {
					in = ht.r
				}
				sdfQuads = append(sdfQuads, sdfRectItem(in, cream, pressTint, float32(in.Dy())/2, 0))
			default:
				sdfQuads = append(sdfQuads, sdfRectItem(ht.r, cream, pressTint, float32(r.s(10)), 0))
			}
			break
		}
	}

	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseMode:       fxBaseModeT0,
		baseReads:      1 << fxSlotPage,
		dim0:           1,
		dim1:           1,
		pressQuads:     sdfQuads,
		baseTop:        pg.top,
		portalPill:     image.Rectangle{},
		clearAlerts:    true,
		forceHeader:    s.headerShown(),
		snapshotSource: "calendar",
	})
	if !ok {
		return 0, false
	}
	next := now.Truncate(time.Minute).Add(time.Minute).Sub(now)
	if next < 50*time.Millisecond {
		next = 50 * time.Millisecond
	}
	if s.press.on {
		next = min(next, 16*time.Millisecond)
	}
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	return next, true
}

// tryGPUAlert renders the Weather Alerts detail page (s.showAlert) cached in t0 with instant 60 fps
// GPU press feedback on navigation buttons and Mode B overlays.
func (d *Display) tryGPUAlert(s scene, now time.Time) (time.Duration, bool) {
	if !s.showAlert || len(s.alerts.Here) == 0 || s.alertIdx < 0 || s.alertIdx >= len(s.alerts.Here) {
		return 0, false
	}
	if d.gpuSimplePageBlocked(s) || s.showCalendar || s.showDeck || s.showDash {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()

	a := s.alerts.Here[s.alertIdx]
	h := newFNV64()
	h.str("alert")
	h.u64(uint64(s.alertIdx))
	h.u64(uint64(len(s.alerts.Here)))
	h.u64(uint64(s.alertScroll))
	h.str(a.ID)
	h.str(a.Event)
	h.str(a.Headline)
	h.str(a.Description)
	h.str(a.Instruction)
	h.str(a.Area)
	h.str(a.Sender)
	h.rgba(a.Color)
	h.u64(uint64(a.Issued.Unix()))
	h.u64(uint64(a.Ends.Unix()))
	h.bool(alertReadOffered(s.alerts))
	h.str(s.now.Format("200601021504"))
	hashThemeColors(&h)
	h.u64(uint64(r.w))
	h.u64(uint64(r.h))
	h.str(r.font)
	h.u64(r.fontGen)
	h.u64(uint64(r.textSize))
	h.str(screenLang())
	key := fmt.Sprintf("alert|%x", h.h)

	pg := &d.gpuUI.pages
	if pg.kind != "alert" || pg.gen != gen || pg.key != key || d.gpuUI.texOwner[fxSlotPage] != fxOwnerPages {
		var ptop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerPages, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.alertPage(s)
			r.alertMu.Lock()
			pg.alertMax = r.alertMax
			r.alertMu.Unlock()
			ptop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu pages: alert upload failed", "err", err)
			return 0, false
		}
		pg.kind, pg.gen, pg.key, pg.top = "alert", gen, key, ptop
	}
	r.alertMu.Lock()
	r.alertMax = pg.alertMax
	r.alertMu.Unlock()

	var sdfQuads [][12]float32
	if s.press.on {
		n := len(s.alerts.Here)
		read := alertReadOffered(s.alerts)
		var hitR image.Rectangle
		switch {
		case s.press.at.In(r.alertCloseButton()):
			hitR = r.alertCloseButton()
		case read && s.press.at.In(r.alertReadButton(n)):
			hitR = r.alertReadButton(n)
		case n >= 2 && s.press.at.In(r.alertPrevButton()):
			hitR = r.alertPrevButton()
		case n >= 2 && s.press.at.In(r.alertNextButton()):
			hitR = r.alertNextButton()
		}
		if !hitR.Empty() {
			sdfQuads = append(sdfQuads, sdfRectItem(hitR, cream, pressTint, float32(hitR.Dy())/2, 0))
		}
	}

	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseMode:       fxBaseModeT0,
		baseReads:      1 << fxSlotPage,
		dim0:           1,
		dim1:           1,
		pressQuads:     sdfQuads,
		baseTop:        pg.top,
		portalPill:     image.Rectangle{},
		clearAlerts:    false,
		forceHeader:    s.headerShown(),
		snapshotSource: "alert",
	})
	if !ok {
		return 0, false
	}
	next := now.Truncate(time.Minute).Add(time.Minute).Sub(now)
	if next < 50*time.Millisecond {
		next = 50 * time.Millisecond
	}
	if s.press.on {
		next = min(next, 16*time.Millisecond)
	}
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	return next, true
}

// deckClosePillRect matches render_deck.go:108-112 so GPU press highlights align tightly to the
// visible Clock pill instead of its expanded corner hit zone.
func (r *renderer) deckClosePillRect() image.Rectangle {
	m, foot := r.s(deckMargin), r.s(deckFoot)
	fc := r.faces()
	word := tr("clock")
	icon := r.s(20)
	pw := icon + r.s(6) + r.width(fc.sub, word) + 2*r.s(14)
	ph := foot - r.s(10)
	return image.Rect(r.w-m-pw, r.h-foot/2-ph/2, r.w-m, r.h-foot/2+ph/2)
}

// tryGPUDeck renders the Control Deck page (s.showDeck) cached in t0 with 60 fps horizontal grid
// slide transitions on page switches (leaving the shared footer stationary) and instant SDF press highlights.
func (d *Display) tryGPUDeck(s scene, now time.Time) (time.Duration, bool) {
	if !s.showDeck || d.gpuSimplePageBlocked(s) || s.showCalendar || s.showAlert || s.showDash {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()

	v := s.deck
	pg := &d.gpuUI.pages
	// Detect deck page switch and trigger a 60 fps directional slide transition using frozen t3!
	if pg.kind == "deck" && pg.gen == gen && v.page != pg.deckPage && d.gpuUI.ensureExtraQuadsV2(d.dev) {
		if _, ok := d.snapshotLivePageToT3(gen, "deck"); ok {
			dir := float32(1)
			if v.page < pg.deckPage {
				dir = -1
			}
			pg.deckTransAt = now
			pg.deckTransDir = dir
			pg.deckTransLive = true
		}
	} else if pg.kind != "deck" {
		pg.deckTransLive = false
	}
	pg.deckPage = v.page

	h := newFNV64()
	h.str("deck")
	h.u64(uint64(v.cols))
	h.u64(uint64(v.rows))
	h.u64(uint64(v.page))
	h.u64(uint64(v.pages))
	h.bool(v.connected)
	h.str(v.problem)
	h.bool(v.obsSet)
	h.str(v.away)
	h.str(v.reason)
	for _, b := range v.buttons {
		h.bool(b.empty)
		h.str(b.label)
		h.str(b.icon)
		h.str(b.color)
		h.bool(b.lit)
		h.bool(b.known)
		h.bool(b.pressed)
		h.bool(b.failed)
	}
	h.str(s.now.Format("200601021504"))
	hashThemeColors(&h)
	h.u64(uint64(r.w))
	h.u64(uint64(r.h))
	h.str(r.font)
	h.u64(r.fontGen)
	h.u64(uint64(r.textSize))
	h.str(screenLang())
	key := fmt.Sprintf("deck|%x", h.h)

	if pg.kind != "deck" || pg.gen != gen || pg.key != key || d.gpuUI.texOwner[fxSlotPage] != fxOwnerPages {
		var ptop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerPages, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.deckPage(s)
			r.zmu.Lock()
			pg.deckZones = slices.Clone(r.deckZones)
			pg.deckClose = r.deckClose
			pg.deckPill = r.deckClosePillRect()
			r.zmu.Unlock()
			ptop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu pages: deck upload failed", "err", err)
			return 0, false
		}
		pg.kind, pg.gen, pg.key, pg.top = "deck", gen, key, ptop
	}
	r.zmu.Lock()
	r.deckZones = slices.Clone(pg.deckZones)
	r.deckClose = pg.deckClose
	r.zmu.Unlock()

	var set0Prog, set0Reads uint32
	var set0Quads [][12]float32
	var set0Params [][4]float32
	var everyMs, untilMs uint32
	if pg.deckTransLive && now.Sub(pg.deckTransAt) < deckTransDur && d.gpuUI.texOwner[fxSlotFrozen] == fxOwnerFreeze {
		t := clamp01(float64(now.Sub(pg.deckTransAt)) / float64(deckTransDur))
		inv := 1.0 - t
		ease := 1.0 - inv*inv*inv
		// Non-overlapping opaque push-reveal over ONLY the button grid band [0..gridY1]:
		// outgoing t3 slides off-screen at alpha=1.0 while revealing incoming t0 behind it —
		// zero doubled/overlapping button labels and stationary footer dots/Clock pill!
		gridY1 := float32(r.h - r.s(deckFoot))
		revealX := float32(math.Round(float64(r.w) * ease))
		var dstX0, dstX1, srcX0, srcX1 float32
		if pg.deckTransDir >= 0 {
			// Advancing to next page: outgoing grid slides left, incoming revealed from right.
			dstX0, dstX1 = 0, float32(r.w)-revealX
			srcX0, srcX1 = revealX, float32(r.w)
		} else {
			// Returning to previous page: outgoing grid slides right, incoming revealed from left.
			dstX0, dstX1 = revealX, float32(r.w)
			srcX0, srcX1 = 0, float32(r.w)-revealX
		}
		if dstX1 > dstX0+0.5 {
			set0Prog = fxProgQuadT3
			set0Reads = 1 << fxSlotFrozen
			set0Quads = [][12]float32{{
				dstX0, 0, dstX1, gridY1,
				srcX0, 0, srcX1, gridY1,
				0, 1.0, 0, 0,
			}}
			set0Params = [][4]float32{
				{0, 0, 0, 0},
				{0, 0, 0, 0},
				{0, gridY1, float32(r.w), float32(r.h)},
			}
		}
		everyMs = fxScrollStepMs
		untilMs = uint32(deckTransDur.Milliseconds())
	} else {
		pg.deckTransLive = false
	}

	var sdfQuads [][12]float32
	if s.press.on {
		for _, box := range pg.deckZones {
			if s.press.at.In(box) {
				sdfQuads = append(sdfQuads, sdfRectItem(box, cream, pressTint, float32(r.s(deckRadius)), 0))
				break
			}
		}
		if len(sdfQuads) == 0 && s.press.at.In(pg.deckClose) && !pg.deckPill.Empty() {
			sdfQuads = append(sdfQuads, sdfRectItem(pg.deckPill, cream, pressTint, float32(pg.deckPill.Dy())/2, 0))
		}
	}
	pg.deckPressActive = s.press.on

	snapSrc := "deck"
	if pg.deckTransLive {
		snapSrc = ""
	}
	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseMode:       fxBaseModeT0,
		baseReads:      1 << fxSlotPage,
		dim0:           1,
		dim1:           1,
		set0Prog:       set0Prog,
		set0Reads:      set0Reads,
		set0TexW:       r.w,
		set0TexH:       r.h,
		set0Params:     set0Params,
		set0Quads:      set0Quads,
		pressQuads:     sdfQuads,
		everyMs:        everyMs,
		untilMs:        untilMs,
		baseTop:        pg.top,
		portalPill:     image.Rectangle{},
		clearAlerts:    true,
		forceHeader:    s.headerShown(),
		snapshotSource: snapSrc,
	})
	if !ok {
		return 0, false
	}
	next := 500 * time.Millisecond
	if pg.deckTransLive || s.press.on {
		next = 16 * time.Millisecond
	}
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	return next, true
}

// nowPlayingMarqueeKey captures only the inputs that affect whether Now Playing text lines
// overflow into a sliding marquee (omitting clock minute, weather, footer, press, and seek state
// so long-title tracks never repaint/re-upload 4 MB on minute ticks before yielding to CPU).
func nowPlayingMarqueeKey(s scene, r *renderer) string {
	rd := s.radio
	h := newFNV64()
	h.str("npmq")
	h.bool(s.modernMusic)
	h.bool(s.playing)
	h.bool(s.paused)
	h.bool(s.hasLyric)
	h.bool(s.appsPop)
	h.str(rd.Now)
	h.str(rd.Chosen)
	h.str(rd.Title)
	h.str(rd.Artist)
	h.u64(uint64(r.w))
	h.u64(uint64(r.h))
	h.str(r.font)
	h.u64(r.fontGen)
	h.u64(uint64(r.textSize))
	h.str(screenLang())
	return fmt.Sprintf("npmq|%x", h.h)
}

func nowPlayingPageKey(s scene, r *renderer, includePress bool) string {
	rd := s.radio
	h := newFNV64()
	h.str("np")
	h.bool(s.modernMusic)
	h.bool(s.playing)
	h.bool(s.paused)
	h.bool(s.faved)
	h.bool(s.noStar)
	h.bool(s.appsPop)
	h.bool(s.queue)
	h.bool(s.spoken)
	h.str(s.libraryWord)
	h.str(fmt.Sprintf("%v", s.modes()))
	h.str(fmt.Sprintf("%.2f", s.speed))
	h.bool(s.hasLyric)
	h.str(s.lyric.Line)
	h.str(s.lyric.Next)
	h.str(rd.Now)
	h.str(rd.Chosen)
	h.str(rd.Title)
	h.str(rd.Artist)
	h.bool(rd.Logo)
	h.bool(rd.Music)
	h.bool(rd.MA)
	h.bool(rd.Followed)
	h.bool(rd.Received)
	if s.modernMusic {
		h.str(fmt.Sprintf("%p", rd.Thumb))
	} else {
		h.str(fmt.Sprintf("%p|%p", rd.Art, rd.Thumb))
	}
	h.u64(uint64(s.musicPosition.Dur / time.Second))
	h.bool(s.musicSeek.tappable())
	h.str(s.now.Format("200601021504"))
	h.str(s.weather.Condition)
	h.str(s.weather.Temp)
	h.str(s.weather.Humidity)
	// Footer inputs (render.go:1220 draws r.footer(s) after r.nowPlaying(s)).
	h.bool(s.muted)
	h.bool(s.unlitMute)
	h.bool(s.micOffSaid())
	h.bool(s.addonListening)
	h.str(s.linkDown)
	h.str(s.missed)
	h.str(s.slideshowTrouble)
	h.str(playingWord(s))
	h.str(s.bt.Connected)
	if includePress && s.press.on {
		h.u64(uint64(s.press.at.X))
		h.u64(uint64(s.press.at.Y))
	}
	hashThemeColors(&h)
	h.u64(uint64(r.w))
	h.u64(uint64(r.h))
	h.str(r.font)
	h.u64(r.fontGen)
	h.u64(uint64(r.textSize))
	h.str(screenLang())
	return fmt.Sprintf("np|%x", h.h)
}

// tryGPUNowPlaying accelerates steady music/radio playback (s.nowPlaying && !s.musicSeek.shown):
//   - Base (t0): static Now Playing page (walnut ground, album art, clock, weather, lyrics,
//     transport buttons, empty seekbar track, total duration, and footer) painted ONCE per
//     track/lyric/minute/footer change.
//   - Set 0 (t4): tiny GPU glyph atlas ("0123456789:") drawing live MM:SS elapsed time with 0 uploads!
//     (Checked outside the t0 miss block so closing the Volume slider restores MM:SS immediately.)
//   - Set 2 (fxProgQuadSDF): live rounded progress bar fill + circular knob!
//   - Set 3 (Mode B): header/volume/notifications/privacy overlays.
func (d *Display) tryGPUNowPlaying(s scene, now time.Time) (time.Duration, bool) {
	if !s.nowPlaying || s.musicSeek.shown || len(s.timers) > 0 || s.showDash ||
		s.showCalendar || s.showAlert || s.showDeck || d.gpuSimplePageBlocked(s) {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()

	key := nowPlayingPageKey(s, r, true)
	keyNoPress := nowPlayingPageKey(s, r, false)
	marqKey := nowPlayingMarqueeKey(s, r)
	pg := &d.gpuUI.pages
	if pg.npMarqueeGen == gen && pg.npMarqueeKey == marqKey {
		d.gpuUI.clearLastLive("nowplaying")
		return 0, false
	}
	if pg.kind != "nowplaying" || pg.gen != gen || pg.key != key || d.gpuUI.texOwner[fxSlotPage] != fxOwnerPages {
		var ptop int
		var hasMarquee bool
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerPages, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			fillCanvas(dst, walnut)
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press = s.press
			r.skipSeekLive = true
			r.npBarRect = image.Rectangle{}
			r.npTextFace = nil
			r.seekBars.begin()
			r.marq.begin()
			r.nowPlaying(s)
			hasMarquee = r.marq.next > 0
			r.skipSeekLive = false
			r.footer(s)
			pg.npBarRect = r.npBarRect
			pg.npFillCol = r.npFillCol
			pg.npTappable = r.npTappable
			pg.npElapsedX = r.npElapsedX
			pg.npElapsedY = r.npElapsedY
			pg.npTextCol = r.npTextCol
			pg.npTextFace = r.npTextFace
			pg.npModern = s.modernMusic
			pg.npHasSeek = false
			if r.npTappable && !r.npBarRect.Empty() {
				reach := r.s(seekReach)
				cy := (r.npBarRect.Min.Y + r.npBarRect.Max.Y) / 2
				pg.npSeekZone = seekZone{
					view:  s.musicSeek,
					bar:   r.npBarRect,
					reach: image.Rect(r.npBarRect.Min.X-r.s(8), cy-reach, r.npBarRect.Max.X+r.s(8), cy+reach),
				}
				pg.npHasSeek = true
			}
			ptop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu pages: nowplaying upload failed", "err", err)
			return 0, false
		}
		if hasMarquee {
			pg.npMarqueeGen, pg.npMarqueeKey = gen, marqKey
			pg.kind = ""
			r.marq.next = 0
			d.gpuUI.clearLastLive("nowplaying")
			return 0, false
		}
		pg.npMarqueeGen, pg.npMarqueeKey = 0, ""
		r.marq.next = 0
		pg.kind, pg.gen, pg.key, pg.keyNoPress, pg.top = "nowplaying", gen, key, keyNoPress, ptop
	}

	// Always verify t4 digit atlas ownership OUTSIDE the t0 cache-miss block so closing Volume or
	// another t4 overlay restores the live MM:SS readout immediately on the very next frame!
	if s.musicPosition.Dur > 0 && pg.npTextFace != nil {
		atlasKey := fmt.Sprintf("npa|%v|%v|%dx%d|%v", pg.npModern, pg.npTextCol, r.w, r.h, r.faceKey())
		if pg.npAtlasGen != gen || pg.npAtlasKey != atlasKey || pg.npAtlas == nil || d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerPages {
			atlas := buildGPUGlyphAtlas(pg.npTextFace, pg.npTextCol, 256, "0123456789:")
			if atlas != nil {
				err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotDrawer, fxOwnerPages, atlas.texW, atlas.texH, image.Rect(0, 0, atlas.texW, atlas.texH), false, true, func(dst *image.RGBA) (int, int, bool) {
					clear(dst.Pix)
					atlas.paintInto(dst, 0)
					return 0, 0, true
				})
				if err == nil {
					pg.npAtlas = atlas
					pg.npAtlasGen = gen
					pg.npAtlasKey = atlasKey
					pg.npAtlasW, pg.npAtlasH = atlas.texW, atlas.texH
				}
			}
		}
	}

	var set0Prog, set0Reads uint32
	var set0Quads [][12]float32
	var set0Params [][4]float32
	var sdfQuads [][12]float32
	if p := s.musicPosition; p.Dur > 0 && !pg.npBarRect.Empty() {
		elapsed := p.Now(s.now)
		bar := pg.npBarRect
		fw := seekFill(bar.Dx(), s.musicSeek.at(elapsed), p.Dur)
		if fw > 0 {
			doneR := image.Rect(bar.Min.X, bar.Min.Y, bar.Min.X+fw, bar.Max.Y)
			sdfQuads = append(sdfQuads, sdfRectItem(doneR, pg.npFillCol, 1.0, float32(min(doneR.Dx(), doneR.Dy()))/2, 0))
		}
		if pg.npTappable {
			kr := r.s(8)
			cy := (bar.Min.Y + bar.Max.Y) / 2
			kx := bar.Min.X + fw
			knobR := image.Rect(kx-kr, cy-kr, kx+kr, cy+kr)
			sdfQuads = append(sdfQuads, sdfRectItem(knobR, pg.npFillCol, 1.0, float32(kr), 0))
		}
		if pg.npAtlas != nil && d.gpuUI.texOwner[fxSlotDrawer] == fxOwnerPages {
			txt := musicTime(s.musicSeek.at(elapsed))
			set0Quads = pg.npAtlas.emitQuads(txt, pg.npElapsedX, pg.npElapsedY, 0, image.Rectangle{}, 1.0, set0Quads)
			if len(set0Quads) > 0 {
				set0Prog = fxProgQuadT4
				set0Reads = 1 << fxSlotDrawer
				set0Params = [][4]float32{
					{0, 0, 0, 0},
					{0, 0, 0, 0},
					{0, float32(r.h), float32(max(pg.npAtlasW, 1)), float32(max(pg.npAtlasH, 1))},
				}
			}
		}
	}

	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseMode:       fxBaseModeT0,
		baseReads:      1 << fxSlotPage,
		dim0:           1,
		dim1:           1,
		set0Prog:       set0Prog,
		set0Reads:      set0Reads,
		set0TexW:       pg.npAtlasW,
		set0TexH:       pg.npAtlasH,
		set0Params:     set0Params,
		set0Quads:      set0Quads,
		sdfQuads:       sdfQuads,
		baseTop:        pg.top,
		portalPill:     image.Rectangle{},
		clearAlerts:    true,
		forceHeader:    s.headerShown(),
		snapshotSource: "nowplaying",
	})
	if !ok {
		return 0, false
	}

	// Publish seekbar hit zone AFTER presentGPULayerFrame (commitModeBOverlay clears r.seekBars!).
	if pg.npHasSeek {
		z := pg.npSeekZone
		z.view = s.musicSeek
		r.seekBars.begin()
		r.seekBars.drew(z)
		r.seekBars.publish()
	}

	next := now.Truncate(time.Minute).Add(time.Minute).Sub(now)
	if s.playing && !s.paused && s.musicPosition.Dur > 0 {
		next = now.Truncate(time.Second).Add(time.Second).Sub(now)
		if next < 50*time.Millisecond {
			next = 50 * time.Millisecond
		}
	}
	if s.press.on {
		next = min(next, 16*time.Millisecond)
	}
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	return next, true
}

// tryGPUWeatherCloudy renders the cloudy/partly-cloudy weather forecast page (s.sky == fxCloudy)
// on the GPU with zero per-tick CPU work and zero per-tick uploads:
//   - Base (t0): static sky + twilight tint + faded sun/moon (uploaded once per minute)
//   - Set 0 (t4): pre-rendered drifting cloud sprite shifted horizontally by cloudDrift(s.now)
//   - Set 1 (t1): exact premultiplied forecast foreground + footer (fg = kept - bg*trans, a = 255 - trans)
//   - Set 3 (Mode B): header/timers/privacy pills
func (d *Display) tryGPUWeatherCloudy(s scene, now time.Time) (time.Duration, bool) {
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()

	cond := weatherNow(s.weather, s.forecast, s.now)
	tintCol, tintW := skySunTint(s.now, s.sunRise, s.sunSet, s.sunOK, s.sunPlaced, s.sky)
	tintStep := uint8(math.Round(tintW * 64))
	var fh fnv64
	fh.h = 14695981039346656037
	for _, day := range s.forecast {
		fh.u64(uint64(day.When.Unix()))
		fh.str(day.Condition)
		fh.u64(math.Float64bits(day.High))
		fh.u64(math.Float64bits(day.Low))
		fh.bool(day.HasHigh)
		fh.bool(day.HasLow)
		fh.bool(day.Night)
		fh.u64(uint64(day.Rain))
	}
	key := fmt.Sprintf("wxcl|%d:%d|%d|%v|%x|%s|%v|%d|%s|%s|%s|%s|%v|%v|%v|%v|%v|%v|%v|%v|%v|%s|%v|%d|%dx%d",
		s.now.Hour(), s.now.Minute(), clockIndex(), s.weather, fh.h, cond, tintCol, tintStep,
		s.missed, s.slideshowTrouble, playingWord(s), s.bt.Connected,
		s.setupAsking, s.takes.Up(), s.takes.Run, s.join.Up(),
		walnut, cream, amber, dim, ember, screenLang(), r.faceKey(), r.textSize, r.w, r.h)

	pg := &d.gpuUI.pages
	needRebuild := pg.kind != "wx_cloudy" || pg.gen != gen || pg.key != key ||
		d.gpuUI.texOwner[fxSlotPage] != fxOwnerPages ||
		d.gpuUI.texOwner[fxSlotStrip] != fxOwnerPages ||
		(!pg.cloudyRect.Empty() && d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerPages)
	if needRebuild {
		// Ensure r.weatherBg, r.weatherSky, r.weatherKept, r.weatherTrans, and r.weatherCloud are up to date.
		// weatherPageKept paints an opaque weather page into r.dst, so invalidate Mode B's dst cache.
		r.weatherPageKept(s)
		d.gpuUI.invalidateOverlay()
		if len(r.weatherBg) != len(r.dst.Pix) || len(r.weatherKept) != len(r.dst.Pix) ||
			len(r.weatherTrans) != len(r.dst.Pix)/4 || len(r.weatherSky) != r.h {
			return 0, false
		}
		var bgTop, fgTop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerPages, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			copy(dst.Pix, r.weatherBg)
			bgTop = brightestRGBAFast(dst)
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu pages: cloudy weather bg upload failed", "err", err)
			return 0, false
		}
		unpinBG := d.gpuUI.pinSlots(1 << fxSlotPage)
		err = d.gpuUI.paintOwnedSurface(d.dev, fxSlotStrip, fxOwnerPages, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			nPix := len(dst.Pix) / 4
			bg := r.weatherBg
			kept := r.weatherKept
			trans := r.weatherTrans
			for p, i := 0, 0; p < nPix; p, i = p+1, i+4 {
				t := int(trans[p])
				dst.Pix[i+0] = clampByte(int(kept[i+0]) - roundDiv255(int(bg[i+0])*t))
				dst.Pix[i+1] = clampByte(int(kept[i+1]) - roundDiv255(int(bg[i+1])*t))
				dst.Pix[i+2] = clampByte(int(kept[i+2]) - roundDiv255(int(bg[i+2])*t))
				dst.Pix[i+3] = uint8(255 - t)
			}
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.footer(s)
			r.dst = origDst
			r.press = origPress
			fgTop = brightestRGBAFast(dst)
			return 0, 0, true
		})
		if err != nil {
			unpinBG()
			slog.Warn("gpu pages: cloudy weather fg upload failed", "err", err)
			return 0, false
		}
		unpinFG := d.gpuUI.pinSlots(1 << fxSlotStrip)
		var cloudRect image.Rectangle
		var cloudW, cloudH int
		if m := r.weatherCloud; m != nil && !m.Rect.Empty() {
			cloudRect = m.Rect
			cloudW, cloudH = m.Rect.Dx(), m.Rect.Dy()
			ink := cloudInk()
			cr, cg, cb := int(ink.R), int(ink.G), int(ink.B)
			const cloudAlpha = 40
			err = d.gpuUI.paintOwnedSurface(d.dev, fxSlotDrawer, fxOwnerPages, cloudW, cloudH, image.Rect(0, 0, cloudW, cloudH), false, true, func(dst *image.RGBA) (int, int, bool) {
				clear(dst.Pix)
				for y := cloudRect.Min.Y; y < cloudRect.Max.Y; y++ {
					sy := y - r.dst.Rect.Min.Y
					if sy < 0 || sy >= len(r.weatherSky) {
						continue
					}
					sky := r.weatherSky[sy]
					cR := int(sky.R) + roundDiv255((cr-int(sky.R))*cloudAlpha)
					cG := int(sky.G) + roundDiv255((cg-int(sky.G))*cloudAlpha)
					cB := int(sky.B) + roundDiv255((cb-int(sky.B))*cloudAlpha)
					dy := y - cloudRect.Min.Y
					for x := cloudRect.Min.X; x < cloudRect.Max.X; x++ {
						ma := int(m.Pix[m.PixOffset(x, y)])
						if ma == 0 {
							continue
						}
						off := dst.PixOffset(x-cloudRect.Min.X, dy)
						dst.Pix[off+0] = uint8(roundDiv255(cR * ma))
						dst.Pix[off+1] = uint8(roundDiv255(cG * ma))
						dst.Pix[off+2] = uint8(roundDiv255(cB * ma))
						dst.Pix[off+3] = uint8(ma)
					}
				}
				return 0, 0, true
			})
			if err != nil {
				unpinFG()
				unpinBG()
				slog.Warn("gpu pages: cloudy weather cloud sprite upload failed", "err", err)
				return 0, false
			}
		}
		unpinFG()
		unpinBG()
		pg.kind = "wx_cloudy"
		pg.gen = gen
		pg.key = key
		pg.keyNoPress = key
		pg.top = max(bgTop, fgTop)
		pg.cloudyRect = cloudRect
		pg.cloudyW, pg.cloudyH = cloudW, cloudH
	}

	var set0Prog, set0Reads uint32
	var set0Quads [][12]float32
	var set0Params [][4]float32
	if !pg.cloudyRect.Empty() && pg.cloudyW > 0 && pg.cloudyH > 0 {
		dx := cloudDrift(float64(s.now.UnixMilli())/1000, r.w)
		qR := pg.cloudyRect.Add(image.Pt(dx, 0))
		set0Prog = fxProgQuadT4
		set0Reads = 1 << fxSlotDrawer
		set0Quads = [][12]float32{{
			float32(qR.Min.X), float32(qR.Min.Y), float32(qR.Max.X), float32(qR.Max.Y),
			0, 0, float32(pg.cloudyW), float32(pg.cloudyH),
			0, 1.0, 0, 0,
		}}
		set0Params = [][4]float32{
			{0, 0, 0, 0},
			{0, 0, 0, 0},
			{0, float32(r.h), float32(pg.cloudyW), float32(pg.cloudyH)},
		}
	}
	set1Quads := [][12]float32{{
		0, 0, float32(r.w), float32(r.h),
		0, 0, float32(r.w), float32(r.h),
		0, 1.0, 0, 0,
	}}
	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseMode:       fxBaseModeT0,
		baseReads:      1 << fxSlotPage,
		dim0:           1,
		dim1:           1,
		set0Prog:       set0Prog,
		set0Reads:      set0Reads,
		set0TexW:       pg.cloudyW,
		set0TexH:       pg.cloudyH,
		set0Params:     set0Params,
		set0Quads:      set0Quads,
		set1Prog:       fxProgQuadT1,
		set1Reads:      1 << fxSlotStrip,
		set1TexW:       r.w,
		set1TexH:       r.h,
		set1Quads:      set1Quads,
		baseTop:        pg.top,
		portalPill:     image.Rectangle{},
		clearAlerts:    true,
		forceHeader:    s.headerShown(),
		snapshotSource: "wx_cloudy",
	})
	if !ok {
		return 0, false
	}
	d.clockDrawn = ""
	next := min(slowFxFrame, now.Truncate(time.Minute).Add(time.Minute).Sub(now))
	if next < 33*time.Millisecond {
		next = 33 * time.Millisecond
	}
	d.mu.Lock()
	wu := d.weatherUntil
	d.mu.Unlock()
	if !wu.IsZero() {
		if left := wu.Sub(now); left > 0 && left < next {
			next = max(left, 33*time.Millisecond)
		}
	}
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	if d.dev.LiftBusy() {
		next = min(next, fxLiftPace)
	}
	return next, true
}

// gpuClearNextBoundary returns the time until the next clear-day bird crossing begins (or ends),
// matching weatherfx_calm.go birdCrossing so GPU frames sleep cleanly until birds appear.
func gpuClearNextBoundary(now time.Time) time.Duration {
	secs := float64(now.UnixMilli()) / 1000.0
	cycle := math.Floor(secs / birdPeriod)
	inWin := secs - cycle*birdPeriod
	seed := windowSeed(cycle, 3000)
	start := 20.0 + rnd(seed, 1)*(birdPeriod-20.0-birdMaxDur)
	dur := birdMinDur + rnd(seed, 2)*(birdMaxDur-birdMinDur)
	if inWin < start {
		d := time.Duration((start - inWin) * float64(time.Second))
		if d < 16*time.Millisecond {
			return 16 * time.Millisecond
		}
		return d
	}
	if inWin < start+dur {
		return calmFxFrame
	}
	nextSeed := windowSeed(cycle+1, 3000)
	nextStart := birdPeriod + 20.0 + rnd(nextSeed, 1)*(birdPeriod-20.0-birdMaxDur)
	d := time.Duration((nextStart - inWin) * float64(time.Second))
	if d < 16*time.Millisecond {
		return 16 * time.Millisecond
	}
	return d
}

// appendGPUClearBirdItems appends exact wing line-segment items (fxWeatherItemsShader kind=6) for
// clear-day chevron birds when birdCrossing(secs) is active.
func appendGPUClearBirdItems(items [][12]float32, secs float64, a image.Rectangle, k float64) [][12]float32 {
	seed, u, ok := birdCrossing(secs)
	if !ok || a.Empty() {
		return items
	}
	sc := func(n int) float64 { return math.Round(float64(n) * max(k, 0.5)) }
	w, h := float64(a.Dx()), float64(a.Dy())
	dir := 1.0
	if rnd(seed, 3) < 0.5 {
		dir = -1.0
	}
	baseY := h * (0.14 + 0.24*rnd(seed, 4))
	slope := (rnd(seed, 5) - 0.5) * h * 0.10
	count := 3 + int(rnd(seed, 6)*3)
	pad := sc(40)
	leadX := -pad + u*(w+2*pad)
	if dir < 0 {
		leadX = w + pad - u*(w+2*pad)
	}
	fade := clamp01(u/0.08) * clamp01((1-u)/0.08)
	colMode, alpha := float32(0), float32(0.36*fade)
	if !dark() {
		colMode, alpha = 1, float32(0.32*fade)
	}
	halfW := float32(math.Max(1, sc(2)*0.75) * 0.5)
	for i := range count {
		rank := (i + 1) / 2
		side := 0.0
		if i > 0 {
			side = 1.0
			if i%2 == 0 {
				side = -1.0
			}
		}
		bx := leadX - dir*float64(rank)*sc(18)*(0.85+0.3*rnd(seed+i, 7))
		by := baseY + slope*(u-0.5) + side*float64(rank)*sc(11)*(0.8+0.4*rnd(seed+i, 8))
		span := sc(7) * (0.85 + 0.3*rnd(seed+i, 9))
		flap := math.Sin(secs*5.5 + rnd(seed+i, 10)*6.28)
		wy := span * (0.45*flap - 0.15)
		items = append(items,
			[12]float32{float32(bx), float32(by), float32(bx - span), float32(by + wy), halfW, 0, 0, 0, 6, alpha, colMode, 0},
			[12]float32{float32(bx), float32(by), float32(bx + span), float32(by + wy), halfW, 0, 0, 0, 6, alpha, colMode, 0},
		)
	}
	return items
}

// appendGPUStormLightningItems appends active thunderstorm sky-flash (kind=7) and jagged bolt
// segment (kind=6) items matching CPU weatherfx_glass.go lightning().
func appendGPUStormLightningItems(items [][12]float32, secs float64, a, b image.Rectangle, k float64) [][12]float32 {
	if a.Empty() {
		return items
	}
	slot := int(math.Floor(secs / strikeSlot))
	mainW := math.Max(1, math.Round(4*max(k, 0.5)))
	for s := slot - 1; s <= slot; s++ {
		if !strikes(s) {
			continue
		}
		t := secs - (float64(s)+rnd(s, 102)*0.6)*strikeSlot
		if t < 0 || t > 1.6 {
			continue
		}
		level := strokeLevel(s, t)
		if level < 0.02 {
			continue
		}
		cloud := rnd(s, 103) < 0.3
		strength, spread := 0.3, 0.8
		cx := float64(b.Min.X+b.Max.X)/2 - float64(a.Min.X)
		if cloud || b.Empty() {
			strength, spread = 0.42, 0.5
			cx = rnd(s, 105) * float64(a.Dx())
		}
		items = append(items, [12]float32{
			0, 0, float32(a.Dx()), float32(a.Dy()),
			float32(cx), float32(spread * float64(a.Dx())), 0, 0,
			7, float32(level * strength), 0, 0,
		})
		if cloud || b.Empty() {
			continue
		}
		rng := boltRand(uint32(s)*2654435761 | 1)
		top, foot := float64(b.Min.Y), float64(b.Max.Y)-rng.next()*0.2*float64(b.Dy())
		x0 := float64(b.Min.X) + (0.2+0.6*rng.next())*float64(b.Dx())
		x1 := float64(b.Min.X) + (0.15+0.7*rng.next())*float64(b.Dx())
		var segs []boltSeg
		branches := 0
		var channel func(x0, y0, x1, y1, w, al float64, levels int, branchy float64)
		channel = func(x0, y0, x1, y1, w, al float64, levels int, branchy float64) {
			pts := [][2]float64{{x0, y0}, {x1, y1}}
			rough := 0.42
			for range levels {
				next := make([][2]float64, 0, 2*len(pts))
				for i := 0; i+1 < len(pts); i++ {
					ax, ay, bx, by := pts[i][0], pts[i][1], pts[i+1][0], pts[i+1][1]
					l := math.Hypot(bx-ax, by-ay)
					off := (rng.next() - 0.5) * 2 * rough * l
					nx, ny := -(by-ay)/math.Max(l, 1e-6), (bx-ax)/math.Max(l, 1e-6)
					next = append(next, pts[i], [2]float64{(ax+bx)/2 + nx*off, (ay+by)/2 + ny*off})
				}
				pts = append(next, pts[len(pts)-1])
				rough *= 0.82
			}
			total := float64(len(pts) - 1)
			for i := 0; i+1 < len(pts); i++ {
				along := float64(i) / total
				segs = append(segs, boltSeg{pts[i][0], pts[i][1], pts[i+1][0], pts[i+1][1],
					w * (1 - 0.45*along), al * (1 - 0.55*along*branchy)})
				if branches < 12 && i > 2 && i+3 < len(pts) && rng.next() < 0.09*branchy+0.03 {
					branches++
					dirx, diry := pts[i+1][0]-pts[i][0], pts[i+1][1]-pts[i][1]
					l := math.Max(math.Hypot(dirx, diry), 1e-6)
					turn := (0.4 + 0.6*rng.next()) * math.Copysign(1, rng.next()-0.5)
					cs, sn := math.Cos(turn), math.Sin(turn)
					ux, uy := (dirx*cs-diry*sn)/l, (dirx*sn+diry*cs)/l
					if uy < 0.25 {
						uy = 0.25
					}
					reach := (foot - top) * (0.12 + 0.28*rng.next()) * math.Max(0.5, al)
					channel(pts[i][0], pts[i][1], pts[i][0]+ux*reach, pts[i][1]+uy*reach,
						w*0.45, al*0.6, max(levels-2, 3), branchy*0.6)
				}
			}
		}
		channel(x0, top, x1, foot, mainW, 1, 6, 1)
		lo, hi := math.Inf(1), math.Inf(-1)
		for _, g := range segs {
			lo, hi = math.Min(lo, math.Min(g.x0, g.x1)), math.Max(hi, math.Max(g.x0, g.x1))
		}
		if room := float64(b.Dx()); hi-lo > room {
			mid, scale := (lo+hi)/2, room/(hi-lo)
			cmid := float64(b.Min.X+b.Max.X) / 2
			for i := range segs {
				segs[i].x0 = cmid + (segs[i].x0-mid)*scale
				segs[i].x1 = cmid + (segs[i].x1-mid)*scale
			}
		}
		ox, oy := float64(a.Min.X), float64(a.Min.Y)
		for _, g := range segs {
			items = append(items, [12]float32{
				float32(g.x0 - ox), float32(g.y0 - oy), float32(g.x1 - ox), float32(g.y1 - oy),
				float32(g.w * 1.4), 0, 0, 0,
				6, float32(0.30 * level * g.a), 2, 0,
			})
			items = append(items, [12]float32{
				float32(g.x0 - ox), float32(g.y0 - oy), float32(g.x1 - ox), float32(g.y1 - oy),
				float32(math.Max(1, g.w) * 0.5), 0, 0, 0,
				6, float32(math.Min(1, 1.15*level) * g.a), 3, 0,
			})
		}
	}
	return items
}

// tryGPUWeatherPage is the catch-all GPU weather forecast renderer covering EVERY skyFx state
// not routed through tryGPUWeatherCloudy or legacy tryGPUWeatherForecast — specifically fxClear
// (including flying birds), fxNone, AND any animated sky (rain/snow/storm/fog/wind/clear-night)
// while transient Mode B overlays (timers, volume bar, notifications, listening dot) are active.
func (d *Display) tryGPUWeatherPage(s scene, now time.Time) (time.Duration, bool) {
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()

	cond := weatherNow(s.weather, s.forecast, s.now)
	tintCol, tintW := skySunTint(s.now, s.sunRise, s.sunSet, s.sunOK, s.sunPlaced, s.sky)
	tintStep := uint8(math.Round(tintW * 64))
	var fh fnv64
	fh.h = 14695981039346656037
	for _, day := range s.forecast {
		fh.u64(uint64(day.When.Unix()))
		fh.str(day.Condition)
		fh.u64(math.Float64bits(day.High))
		fh.u64(math.Float64bits(day.Low))
		fh.bool(day.HasHigh)
		fh.bool(day.HasLow)
		fh.bool(day.Night)
		fh.u64(uint64(day.Rain))
	}
	key := fmt.Sprintf("wxpg|%d|%d:%d|%d|%v|%x|%s|%v|%d|%s|%s|%s|%s|%v|%v|%v|%v|%v|%v|%v|%v|%v|%s|%v|%d|%dx%d",
		s.sky, s.now.Hour(), s.now.Minute(), clockIndex(), s.weather, fh.h, cond, tintCol, tintStep,
		s.missed, s.slideshowTrouble, playingWord(s), s.bt.Connected,
		s.setupAsking, s.takes.Up(), s.takes.Run, s.join.Up(),
		walnut, cream, amber, dim, ember, screenLang(), r.faceKey(), r.textSize, r.w, r.h)

	pg := &d.gpuUI.pages
	if pg.kind != "wx_page" || pg.gen != gen || pg.key != key || d.gpuUI.texOwner[fxSlotPage] != fxOwnerPages {
		var top int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerPages, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.weatherPageKept(s)
			r.footer(s)
			r.dst = origDst
			r.press = origPress
			top = brightestRGBAFast(dst)
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu pages: weather page upload failed", "err", err)
			return 0, false
		}
		pg.kind = "wx_page"
		pg.gen = gen
		pg.key = key
		pg.keyNoPress = key
		pg.top = max(top, weatherParticleTop(s.sky))
	}

	var set0Prog, set0Reads uint32
	var set0Quads [][12]float32
	var set0Params [][4]float32
	var everyMs, untilMs uint32
	next := now.Truncate(time.Minute).Add(time.Minute).Sub(now)
	if next < 50*time.Millisecond {
		next = 50 * time.Millisecond
	}

	secs := float64(s.now.UnixMilli()) / 1000.0
	if gpuWeatherForecastSupported(s.sky) {
		if !d.gpuUI.weatherOK {
			return 0, false
		}
		w, h := r.w, r.h
		if d.gpuUI.weatherGen != gen || !d.gpuUI.weatherItemsOK || d.gpuUI.weatherFx != s.sky ||
			d.gpuUI.weatherDark != dark() || d.gpuUI.weatherW != w || d.gpuUI.weatherH != h {
			items := buildGPUWeatherItems(s.sky, w, h, r.sk())
			if len(items) > 0 {
				d.gpuUI.weatherGen = gen
				d.gpuUI.weatherFx = s.sky
				d.gpuUI.weatherDark = dark()
				d.gpuUI.weatherW, d.gpuUI.weatherH = w, h
				d.gpuUI.weatherItems = items
				d.gpuUI.weatherItemsOK = true
			}
		}
		if !d.gpuUI.weatherItemsOK || d.gpuUI.weatherFx != s.sky || len(d.gpuUI.weatherItems) == 0 {
			return 0, false
		}
		items := d.gpuUI.weatherItems
		stormStrike := false
		if s.sky == fxStorm {
			boltR := image.Rect(r.w/2-r.s(80), r.s(70), r.w/2-r.s(10), r.s(400))
			baseN := len(items)
			items = appendGPUStormLightningItems(append([][12]float32(nil), items...), secs, r.dst.Rect, boltR, r.sk())
			stormStrike = len(items) > baseN
		}
		tOff := float32(math.Mod(float64(time.Now().UnixMilli())/1000.0, 3600.0))
		set0Prog = fxProgWeatherItems
		set0Reads = 1 << fxSlotPage
		set0Quads = items
		// refractMode = -1 samples t0 for glass raindrops instead of canvas_tex.
		set0Params = gpuWeatherParams(tOff, -1, image.Rectangle{}, 0, 0, 0)
		if s.sky == fxStorm {
			if stormStrike {
				next = min(next, 33*time.Millisecond)
			} else {
				next = min(next, 120*time.Millisecond)
			}
		}
		if s.sky == fxClearNight {
			if mb := gpuClearNightNextBoundary(now); mb < next {
				next = mb
			}
		}
		everyMs = gpuWeatherStepMs(s.sky, now)
		untilMs = uint32(next.Milliseconds()) + 200
	} else if s.sky == fxClear {
		if !d.gpuUI.weatherOK {
			return 0, false
		}
		if birds := appendGPUClearBirdItems(nil, secs, r.dst.Rect, r.sk()); len(birds) > 0 {
			set0Prog = fxProgWeatherItems
			set0Quads = birds
			set0Params = gpuWeatherParams(0, 0, image.Rectangle{}, 0, 0, 0)
		}
		if cb := gpuClearNextBoundary(now); cb < next {
			next = cb
		}
	}

	d.mu.Lock()
	wu := d.weatherUntil
	d.mu.Unlock()
	if !wu.IsZero() {
		if left := wu.Sub(now); left > 0 && left < next {
			next = max(left, 50*time.Millisecond)
		}
	}

	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseMode:       fxBaseModeT0,
		baseReads:      1 << fxSlotPage,
		dim0:           1,
		dim1:           1,
		set0Prog:       set0Prog,
		set0Reads:      set0Reads,
		set0Params:     set0Params,
		set0Quads:      set0Quads,
		everyMs:        everyMs,
		untilMs:        untilMs,
		baseTop:        pg.top,
		portalPill:     image.Rectangle{},
		clearAlerts:    true,
		forceHeader:    s.headerShown(),
		snapshotSource: "wx_page",
	})
	if !ok {
		return 0, false
	}
	d.clockDrawn = ""
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	if d.dev.LiftBusy() {
		next = min(next, fxLiftPace)
	}
	return next, true
}
