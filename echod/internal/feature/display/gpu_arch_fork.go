//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"image/color"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/lib/skinpack"
)

// Fork-only GPU architectural primitives:
//  1. gpuPageID enum & slot-revision-verified liveFrame receipts (deps verified against
//     hardware/gpu's monotonic FXTexRevs so snapshots can never read displaced/mutated slots).
//  2. fxProgSpecs metadata table + single resolveLayerSet helper shared by live presentation and
//     offscreen flattenLayerToT3 (eliminating uniform-layout drift such as clobbering weather RGB).
//  3. clockPageHits capture/publish so cached GPU foregrounds always restore hit geometry cleanly
//     after overlays/Drawer close, backed by a reflection tripwire over renderer hit fields.
//  4. gpuLookKey comparable struct + defer-safe paintInto scope + unified gpuLivePageForScene.

type gpuPageID uint8

const (
	gpuPageNone gpuPageID = iota
	gpuPageDash
	gpuPageBoard
	gpuPageYTApp
	gpuPageSettings
	gpuPageSlideStatic
	gpuPageCalendar
	gpuPageAlert
	gpuPageDeck
	gpuPageNowPlaying
	gpuPageDrawer
)

func (p gpuPageID) String() string {
	switch p {
	case gpuPageDash:
		return "dash"
	case gpuPageBoard:
		return "board"
	case gpuPageYTApp:
		return "ytapp"
	case gpuPageSettings:
		return "settings"
	case gpuPageSlideStatic:
		return "slide_static"
	case gpuPageCalendar:
		return "calendar"
	case gpuPageAlert:
		return "alert"
	case gpuPageDeck:
		return "deck"
	case gpuPageNowPlaying:
		return "nowplaying"
	case gpuPageDrawer:
		return "drawer"
	default:
		return ""
	}
}

func parseGPUPageID(src string) gpuPageID {
	switch src {
	case "dash":
		return gpuPageDash
	case "board":
		return gpuPageBoard
	case "ytapp":
		return gpuPageYTApp
	case "settings":
		return gpuPageSettings
	case "slide_static":
		return gpuPageSlideStatic
	case "calendar":
		return gpuPageCalendar
	case "alert":
		return gpuPageAlert
	case "deck":
		return gpuPageDeck
	case "nowplaying":
		return gpuPageNowPlaying
	case "drawer":
		return gpuPageDrawer
	default:
		return gpuPageNone
	}
}

// fxProgSpec describes how an FX item shader interprets its parameter rows so both live
// presentation and flattenLayerToT3 settle scroll/slide animations without clobbering non-scroll
// uniforms (such as fxProgWeatherItems' rain RGB in p[0]).
type fxProgSpec struct {
	name      string
	scrollRow int8 // parameter row holding (fromScroll, toScroll, scrollDur, maxScroll), or -1
	slideRow  int8 // parameter row holding (slideDistX, slideDur, slideElapsed, ...), or -1
	isSDF     bool // uses SDF default parameter layout when caller supplies no custom params
	flattens  bool // safe to replay inside flattenLayerToT3
}

var fxProgSpecs = map[uint32]fxProgSpec{
	fxProgQuadT1:       {name: "quad_t1", scrollRow: 0, slideRow: 1, flattens: true},
	fxProgQuadT3:       {name: "quad_t3", scrollRow: 0, slideRow: 1, flattens: true},
	fxProgQuadT4:       {name: "quad_t4", scrollRow: 0, slideRow: 1, flattens: true},
	fxProgQuadT5:       {name: "quad_t5", scrollRow: 0, slideRow: 1, flattens: true},
	fxProgQuadT6:       {name: "quad_t6", scrollRow: 0, slideRow: 1, flattens: true},
	fxProgQuadSDF:      {name: "quad_sdf", scrollRow: 0, slideRow: 1, isSDF: true, flattens: true},
	fxProgBoardSurface: {name: "board_surface", scrollRow: 0, slideRow: 5, flattens: true},
	fxProgWeatherItems: {name: "weather_items", scrollRow: 3, slideRow: -1, flattens: true},
}

// resolveLayerSetParams builds the final uniform parameter slice for an item set, shared by BOTH
// presentGPULayerFrame (settled=false) and flattenLayerToT3 (settled=true).
func resolveLayerSetParams(prog uint32, custom [][4]float32, texW, texH int, f gpuLayerFrame, settled bool) ([][4]float32, bool) {
	spec, ok := fxProgSpecs[prog]
	if !ok {
		if settled {
			return nil, false
		}
		return custom, true
	}
	if settled && !spec.flattens {
		return nil, false
	}
	if len(custom) == 0 {
		fromScroll := float32(f.fromScroll)
		scrollDur := f.scrollDur
		slideDistX := f.slideDistX
		slideDur := f.slideDur
		slideElapsed := f.slideElapsed
		if settled {
			fromScroll = float32(f.toScroll)
			scrollDur = 0
			slideDistX, slideDur, slideElapsed = 0, 0, 0
		}
		if spec.isSDF {
			return [][4]float32{
				{fromScroll, float32(f.toScroll), scrollDur, float32(f.maxScroll)},
				{slideDistX, slideDur, slideElapsed, 0},
				{float32(f.list.Min.Y), float32(f.list.Max.Y), f.thumbH, f.thumbPadY},
			}, true
		}
		return [][4]float32{
			{fromScroll, float32(f.toScroll), scrollDur, float32(f.maxScroll)},
			{slideDistX, slideDur, slideElapsed, f.fadePx},
			{float32(f.list.Min.Y), float32(f.list.Max.Y), float32(max(texW, 1)), float32(max(texH, 1))},
		}, true
	}
	if !settled {
		return custom, true
	}
	out := append([][4]float32(nil), custom...)
	if spec.scrollRow >= 0 && int(spec.scrollRow) < len(out) {
		r := int(spec.scrollRow)
		if prog == fxProgWeatherItems {
			// Weather shader p[3] = (fromScroll, toScroll, scrollDur, ...); settle only if present.
			out[r][0] = out[r][1]
			out[r][2] = 0
		} else {
			out[r][0] = float32(f.toScroll)
			out[r][1] = float32(f.toScroll)
			out[r][2] = 0
		}
	}
	if spec.slideRow >= 0 && int(spec.slideRow) < len(out) {
		r := int(spec.slideRow)
		out[r][0], out[r][1], out[r][2] = 0, 0, 0
	}
	return out, true
}

// gpuLookKey captures every visual theme/skin/font/size/language dependency in one comparable
// struct so cache keys stay consistent across Settings, Drawer, Picker, Photo Clock, and YouTube.
type gpuLookKey struct {
	walnut, amber, cream, dim, ember color.RGBA
	dark                             bool
	w, h                             int
	face                             fontKey
	lang                             string
	skin                             string
	pack                             *skinpack.Pack
	colors                           [5]color.RGBA
}

func (r *renderer) lookKey() gpuLookKey {
	sk := skin()
	cur := current()
	return gpuLookKey{
		walnut: walnut,
		amber:  amber,
		cream:  cream,
		dim:    dim,
		ember:  ember,
		dark:   dark(),
		w:      r.w,
		h:      r.h,
		face:   r.faceKey(),
		lang:   screenLang(),
		skin:   sk,
		pack:   skinPackOf(sk),
		colors: cur.colors,
	}
}

// paintInto borrows r.dst, r.press, and header/ground flags with defer-guaranteed restoration.
func (r *renderer) paintInto(dst *image.RGBA, press pressView, skipHeader bool, fn func()) {
	origDst := r.dst
	origPress := r.press
	origSkipHeader := r.skipHeader
	origTransparent := r.transparentGround
	origSkipArt := r.skipArtWeather
	defer func() {
		r.dst = origDst
		r.press = origPress
		r.skipHeader = origSkipHeader
		r.transparentGround = origTransparent
		r.skipArtWeather = origSkipArt
	}()
	r.dst = dst
	r.press = press
	r.skipHeader = skipHeader
	fn()
}

// clockPageHits bundles every tap-target rect populated by r.draw(s) on a clock / photo-clock page
// so cached GPU foregrounds always restore live hit targets cleanly after overlays/Drawer close.
type clockPageHits struct {
	valid       bool
	badgeAt     image.Rectangle
	weatherAt   image.Rectangle
	tempAt      image.Rectangle
	dateAt      image.Rectangle
	timersAt    image.Rectangle
	nextAt      image.Rectangle
	nextCardAt  image.Rectangle
	nextCardDay time.Time
	portalPill  image.Rectangle
	addonCardID string
	addonLay    *sceneLayout
	addonBox    image.Rectangle
	addonOff    image.Point
	addonLine   bool
}

func (r *renderer) captureClockHits() clockPageHits {
	h := clockPageHits{valid: true}
	r.weatherMu.Lock()
	h.weatherAt = r.weatherAt
	h.tempAt = r.tempAt
	h.dateAt = r.dateAt
	h.timersAt = r.timersAt
	h.nextAt = r.nextAt
	h.nextCardAt = r.nextCardAt
	h.nextCardDay = r.nextCardDay
	r.weatherMu.Unlock()
	r.alertMu.Lock()
	h.badgeAt = r.badgeAt
	r.alertMu.Unlock()
	r.zmu.Lock()
	h.addonCardID = r.addon.cardAt.id
	h.addonLay = r.addon.cardAt.lay
	h.addonBox = r.addon.cardAt.box
	h.addonOff = r.addon.cardAt.off
	h.addonLine = r.addon.cardAt.line
	r.zmu.Unlock()
	h.portalPill = r.portalPillAt()
	return h
}

func (r *renderer) publishClockHits(h clockPageHits) {
	if !h.valid {
		return
	}
	r.weatherMu.Lock()
	r.weatherAt = h.weatherAt
	r.tempAt = h.tempAt
	r.dateAt = h.dateAt
	r.timersAt = h.timersAt
	r.nextAt = h.nextAt
	r.nextCardAt = h.nextCardAt
	r.nextCardDay = h.nextCardDay
	r.weatherMu.Unlock()
	r.alertMu.Lock()
	r.badgeAt = h.badgeAt
	r.alertMu.Unlock()
	r.zmu.Lock()
	r.addon.cardAt.id = h.addonCardID
	r.addon.cardAt.lay = h.addonLay
	r.addon.cardAt.box = h.addonBox
	r.addon.cardAt.off = h.addonOff
	r.addon.cardAt.line = h.addonLine
	r.zmu.Unlock()
}

// slideStaticScenePerMinute reports whether s's photo clock / screensaver only changes on minute
// boundaries (no running timers, no active call, no screensaver countdown, no second-hand style).
func slideStaticScenePerMinute(s scene) bool {
	if len(runningTimers(s)) > 0 || s.call.Phase != phone.Idle || s.saverCountdown {
		return false
	}
	if s.slideshowScreensaver == nil && styleShowsSeconds(s.style.style()) {
		return false
	}
	return true
}

// drawerLiveContentKey identifies the live content behind an open GPU-blurred Drawer so track
// changes, dashboard updates, or photo changes invalidate cached t8 backdrops cleanly.
func drawerLiveContentKey(s scene, r *renderer) string {
	switch {
	case s.showDash && s.drawn.Version > 0:
		return fmt.Sprintf("dash:%d|%s", s.drawn.Version, s.dashPath)
	case s.nowPlaying:
		return "np:" + nowPlayingPageKey(s, r, false)
	case s.slideshow != nil || s.slideshowScreensaver != nil:
		return fmt.Sprintf("sl:%s|m:%d", slideStaticDrawerKey(s, r), s.now.Truncate(time.Minute).Unix())
	default:
		return ""
	}
}

func slotRevsOf(dev any) ([gpu.FXMaxTextures]uint64, bool) {
	if rev, ok := dev.(interface {
		FXTexRevs() [gpu.FXMaxTextures]uint64
	}); ok && rev != nil {
		return rev.FXTexRevs(), true
	}
	return [gpu.FXMaxTextures]uint64{}, false
}

func captureSlotDeps(dev any, reads uint32) ([gpu.FXMaxTextures]uint64, uint32) {
	revs, ok := slotRevsOf(dev)
	if !ok {
		return [gpu.FXMaxTextures]uint64{}, 0
	}
	var deps [gpu.FXMaxTextures]uint64
	var mask uint32
	for slot := uint32(0); slot < gpu.FXMaxTextures; slot++ {
		if (reads>>slot)&1 != 0 {
			deps[slot] = revs[slot]
			mask |= 1 << slot
		}
	}
	return deps, mask
}

func slotDepsMatch(dev any, deps [gpu.FXMaxTextures]uint64, mask uint32) bool {
	if mask == 0 {
		return true
	}
	revs, ok := slotRevsOf(dev)
	if !ok {
		return true
	}
	for slot := uint32(0); slot < gpu.FXMaxTextures; slot++ {
		if (mask>>slot)&1 != 0 && revs[slot] != deps[slot] {
			return false
		}
	}
	return true
}

// gpuLivePageForScene is the single source of truth mapping a scene to the live GPU page ID
// eligible for t3 freezing beneath an overlay (Drawer when forDrawer=true, Volume/Modals otherwise).
func (d *Display) gpuLivePageForScene(s scene, forDrawer bool) gpuPageID {
	if d == nil || d.r == nil {
		return gpuPageNone
	}
	switch {
	case !forDrawer && (s.showSheet || s.showDrawer || s.showCamera || s.showAlert ||
		s.addonPage != nil || s.custom.name != "" || s.showCast || s.showRadar || s.showWeather || s.eq != nil):
		return gpuPageNone
	case !forDrawer && s.ytapp != nil:
		return gpuPageYTApp
	case s.showDash && s.dashMode == config.DashboardDrawn &&
		(!forDrawer || (s.drawn.Version > 0 && !s.dashSheetUp() && !s.dashKbd.up && s.dashAdjust.entity == "")):
		if s.drawn.Local != nil {
			if forDrawer && s.drawn.Local.Editing {
				return gpuPageNone
			}
			return gpuPageBoard
		}
		return gpuPageDash
	case !forDrawer && s.showCalendar:
		return gpuPageCalendar
	case !forDrawer && s.showDeck:
		return gpuPageDeck
	case s.nowPlaying && !s.musicSeek.shown && len(s.timers) == 0:
		if d.gpuUI.pages.kind == "nowplaying" && d.gpuUI.pages.keyNoPress == nowPlayingPageKey(s, d.r, false) {
			return gpuPageNowPlaying
		}
		return gpuPageNone
	case (s.slideshow != nil || s.slideshowScreensaver != nil) && !s.showDash && !s.nowPlaying &&
		!s.showWeather && !s.showCalendar && !s.showDeck && !s.showCamera && !s.showAlert &&
		!s.showCast && !s.showRadar && s.eq == nil && s.addonPage == nil && s.addonFace == nil &&
		s.custom.name == "" && s.phase == "idle" && s.photoHide == nil && s.sunrise == 0 && d.dev != nil:
		ll := d.gpuUI.lastLive
		keyOK := d.gpuUI.media.slideStaticKey == slideStaticBackdropKey(s, d.r)
		if forDrawer {
			keyOK = d.gpuUI.media.slideStaticDrawerKey == slideStaticDrawerKey(s, d.r)
		}
		if ll.valid && ll.page == gpuPageSlideStatic && keyOK {
			sameMin := d.gpuUI.media.slideStaticMin.Equal(s.now.Truncate(time.Minute))
			if !sameMin {
				return gpuPageNone
			}
			if !forDrawer {
				// Overlays like Volume Slider show live clock/countdown behind them: refuse freezing
				// when seconds/timers are ticking or the minute has rolled over.
				if !d.gpuUI.media.slideStaticPerMinute || !slideStaticScenePerMinute(s) {
					return gpuPageNone
				}
			}
			alreadyFrozen := d.gpuUI.freeze.page == gpuPageSlideStatic &&
				d.gpuUI.freeze.liveSeq == ll.seq &&
				d.gpuUI.freezeSlotLive(d.dev, d.gpuUI.progGen, d.r.w, d.r.h)
			if (forDrawer && alreadyFrozen) || d.gpuUI.media.slideStaticSeq == d.dev.CanvasSeq() {
				return gpuPageSlideStatic
			}
		}
		return gpuPageNone
	default:
		return gpuPageNone
	}
}
