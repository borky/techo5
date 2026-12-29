//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"
)

// Fork-only GPU Sheet & Popup Compositors:
//   - Quick Apps popup (s.appsPop)
//   - Alarm Keypad sheet (s.dashAlarm)
//   - Vacuum Room/Speed sheet (s.dashVacuum)
//   - Media Player Favorites/Speakers sheet (s.dashMedia)
//
// Each paints ONLY its transparent card/keypad into cached t4 (fxSlotDrawer) over a 1/4-res
// Kawase-blurred frozen GPU backdrop (t3 -> t7 -> t8, or fresh canvas -> t7 -> t8) with Mode B
// overlays in Set 3 — avoiding full-screen CPU backdrop redraws on every digit, room, or speaker tap.

type gpuSheetsState struct {
	gen uint64
	key string
	top int

	// Cached zones/geometry restored on every GPU cache hit so taps hit exact regions.
	appsZones   []zone
	appsPickMax int

	alarmZones    []mediaZone
	alarmCard     image.Rectangle
	alarmServices []string

	vacuumZones []mediaZone
	vacuumCard  image.Rectangle

	mediaZones        []mediaZone
	mediaCard         image.Rectangle
	mediaPages        int
	mediaSpeakerPages int
}

func (g *gpuUIState) resetSheets(dev interface{ ReleaseFXTexture(uint32) }) {
	sh := &g.sheets
	if sh.gen == 0 && sh.key == "" && g.texOwner[fxSlotDrawer] != fxOwnerControls {
		return
	}
	sh.gen, sh.key, sh.top = 0, "", 0
	sh.appsZones, sh.appsPickMax = nil, 0
	sh.alarmZones, sh.alarmCard, sh.alarmServices = nil, image.Rectangle{}, nil
	sh.vacuumZones, sh.vacuumCard = nil, image.Rectangle{}
	sh.mediaZones, sh.mediaCard, sh.mediaPages, sh.mediaSpeakerPages = nil, image.Rectangle{}, 0, 0
	if dev != nil {
		g.releaseOwned(dev, fxSlotDrawer, fxOwnerControls)
		if strings.Contains(g.blur.key, "|cv|") {
			g.blur.key = ""
		}
	}
}

// resolveSheetBackdrop chooses a frozen live GPU page snapshot (t3) matching what s is currently
// showing, or a clean (non-sheet) CPU canvas, and applies a 2-pass 1/4-res Kawase blur into t8
// when v2 blur is available.
func (d *Display) resolveSheetBackdrop(s scene, gen uint64, blurPrefix string, preferDash bool) (baseProg uint32, baseMode float32, baseReads uint32, baseTop int, ok bool) {
	r := d.r
	var snapKey string
	var gotSnap bool
	wantSrc := d.gpuExpectedLiveSource(s)
	if preferDash {
		if s.showDash && s.drawn.Local == nil {
			if key, k := d.snapshotLivePageToT3(gen, "dash"); k {
				snapKey, gotSnap = key, true
			}
		} else if s.showDash && s.drawn.Local != nil {
			if key, k := d.snapshotLivePageToT3(gen, "board"); k {
				snapKey, gotSnap = key, true
			}
		}
	}
	if !gotSnap && wantSrc != "" && d.gpuUI.lastLive.source == wantSrc && d.gpuUI.lastLive.gen == gen {
		if key, k := d.snapshotLivePageToT3(gen, wantSrc); k {
			snapKey, gotSnap = key, true
		}
	}
	if gotSnap {
		baseProg = fxProgLayerBase
		if d.gpuUI.ensureSpecializedBaseV2(d.dev) {
			baseProg = fxProgBaseT3
		}
		baseMode = fxBaseModeT3
		baseReads = 1 << fxSlotFrozen
		baseTop = d.gpuUI.freeze.top
		if d.gpuUI.prepareKawaseBlur(d.dev, blurPrefix+"|"+snapKey, 4.0, 1<<fxSlotFrozen, r.w, r.h, 1.0) {
			baseProg = fxProgBlurBase
			baseReads = 1 << fxSlotBlurB
		}
		return baseProg, baseMode, baseReads, baseTop, true
	}
	if d.gpuUI.isCanvasCleanPage(gen, d.dev.CanvasSeq()) {
		baseProg = fxProgLayerBase
		baseMode = fxBaseModeCanvas
		baseReads = 0
		if d.gpuUI.prepareKawaseBlur(d.dev, fmt.Sprintf("%s|cv|%d", blurPrefix, d.dev.CanvasSeq()), 0.0, 0, r.w, r.h, 1.0) {
			baseProg = fxProgBlurBase
			baseReads = 1 << fxSlotBlurB
		}
		return baseProg, baseMode, baseReads, 0, true
	}
	// If this sheet already blurred the clean CPU canvas into t8 on frame 0 and stays open,
	// keep reusing that cached t8 backdrop across subsequent taps so the sheet never drops to CPU!
	if d.gpuUI.blurSlotLive(d.dev, gen) &&
		strings.HasPrefix(d.gpuUI.blur.key, blurPrefix+"|cv|") &&
		d.gpuUI.ensureBlurV2(d.dev) == gen {
		return fxProgBlurBase, fxBaseModeCanvas, 1 << fxSlotBlurB, 0, true
	}
	return 0, 0, 0, 0, false
}

// tryGPUAppsPopup renders the panel Quick Apps picker (s.appsPop) in cached t4 over a Kawase-blurred
// frozen backdrop (t8/t3/canvas) with GPU dim = 0.5 and Mode B overlays.
func (d *Display) tryGPUAppsPopup(s scene, now time.Time) (time.Duration, bool) {
	if !s.appsPop || d.dev == nil || d.r == nil {
		return 0, false
	}
	if s.showVideo || s.redClockFace() || s.callPageUp() || s.ring.any() || s.pin.open ||
		s.setupAsking || s.showVideoAsk || s.portal != nil || s.bt.Pairing || s.qrscan != nil ||
		s.camtest != nil || s.updateActive || s.streaming || s.listening || s.cue != "" ||
		s.callOverPage() || rainbowHere(s) || s.showNotification || s.showReminder ||
		s.showAnnouncement || s.popup != nil || s.showWifi || s.announceRecording ||
		s.photoHide != nil {
		return 0, false
	}
	p, hasApps := tabletAppsPicker()
	if !hasApps {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()

	baseProg, baseMode, baseReads, baseTop, ok := d.resolveSheetBackdrop(s, gen, "apps", s.showDash)
	if !ok {
		return 0, false
	}
	defer d.gpuUI.pinSlots((1 << fxSlotFrozen) | (1 << fxSlotBlurA) | (1 << fxSlotBlurB))()

	h := newFNV64()
	h.str("apps")
	h.str(p.title)
	h.u64(uint64(p.cur))
	h.u64(uint64(s.pickScroll))
	h.u64(uint64(len(p.opts)))
	for _, o := range p.opts {
		h.str(o)
	}
	h.bool(dark())
	h.str(skin())
	h.u64(uint64(r.w))
	h.u64(uint64(r.h))
	h.str(r.font)
	h.u64(r.fontGen)
	h.u64(uint64(r.textSize))
	h.str(screenLang())
	key := fmt.Sprintf("apps|%x", h.h)

	sh := &d.gpuUI.sheets
	if sh.gen != gen || sh.key != key || d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerControls {
		var atop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotDrawer, fxOwnerControls, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.skipClimateScrim = true
			r.appsPopup(s)
			r.skipClimateScrim = false
			r.zmu.Lock()
			sh.appsZones = append(sh.appsZones[:0], r.zones...)
			sh.appsPickMax = r.pickMax
			r.zmu.Unlock()
			atop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: apps popup paint failed", "err", err)
			return 0, false
		}
		sh.gen, sh.key, sh.top = gen, key, atop
	}
	r.zmu.Lock()
	r.zones = append(r.zones[:0], sh.appsZones...)
	r.zoneAnim = gpuAnimTouch{}
	r.cardMax, r.pickMax = 0, sh.appsPickMax
	r.appsNext = true
	r.zmu.Unlock()

	if (baseReads&(1<<fxSlotBlurB)) != 0 && d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerBlur {
		return 0, false
	}
	if (baseReads&(1<<fxSlotFrozen)) != 0 && d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		return 0, false
	}

	cardQuads := [][12]float32{{
		0, 0, float32(r.w), float32(r.h),
		0, 0, float32(r.w), float32(r.h),
		0, 1, 0, 0,
	}}
	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseProg:     baseProg,
		baseMode:     baseMode,
		baseReads:    baseReads,
		dim0:         0.5,
		dim1:         0.5,
		set0Prog:     fxProgQuadT4,
		set0Reads:    1 << fxSlotDrawer,
		set0TexW:     r.w,
		set0TexH:     r.h,
		set0Quads:    cardQuads,
		baseTop:      max(baseTop, sh.top),
		portalPill:   image.Rectangle{},
		clearAlerts:  true,
		forceHeader:  s.headerShown(),
		appsActive:   true,
		preserveLive: true,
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

// tryGPUAlarmSheet renders the Home Assistant Alarm Keypad sheet (s.dashAlarm) in cached t4 over
// a Kawase-blurred frozen backdrop (or opaque red full-screen alert when v.alert is active).
func (d *Display) tryGPUAlarmSheet(s scene) (time.Duration, bool) {
	v := s.dashAlarm
	if v == nil || d.dev == nil || d.r == nil {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()

	var baseProg uint32
	var baseMode float32
	var baseReads uint32
	var baseTop int
	dimK := float32(1.0 - 150.0/255.0)
	if v.alert {
		// Full-screen red alert covers the entire canvas; no backdrop snapshot needed.
		baseProg = fxProgBaseSolid
		if !d.gpuUI.ensureSpecializedBaseV2(d.dev) {
			// Fall back cleanly if solid base isn't available and we have no snapshot.
			bp, bm, br, bt, ok := d.resolveSheetBackdrop(s, gen, "alarm", true)
			if !ok {
				return 0, false
			}
			baseProg, baseMode, baseReads, baseTop = bp, bm, br, bt
		}
		dimK = 1.0
	} else {
		var ok bool
		baseProg, baseMode, baseReads, baseTop, ok = d.resolveSheetBackdrop(s, gen, "alarm", true)
		if !ok {
			return 0, false
		}
	}
	defer d.gpuUI.pinSlots((1 << fxSlotFrozen) | (1 << fxSlotBlurA) | (1 << fxSlotBlurB))()

	pal := r.palette(s.drawn.Theme)
	sk := skin()
	pack := skinPackOf(sk)
	h := newFNV64()
	h.str("alarm")
	h.str(v.now.Entity)
	h.str(v.now.Name)
	h.str(v.now.State)
	h.str(v.chosen)
	h.bool(v.keypad)
	h.bool(v.noKey)
	h.u64(uint64(v.digits)) // count of entered digits only — never the code itself!
	h.u64(uint64(v.slots))
	h.bool(v.sends)
	h.str(v.names)
	h.bool(v.alert)
	h.u64(uint64((v.left + time.Second - 1) / time.Second))
	h.bool(v.busy)
	h.str(v.msg)
	h.u64(uint64((v.locked + time.Second - 1) / time.Second))
	for _, b := range v.buttons {
		h.str(b.service)
		h.str(b.word)
		h.bool(b.coded)
	}
	h.str(fmt.Sprintf("%v|%v|%v|%s|%p", s.drawn.Theme, pal, dark(), sk, pack))
	if s.press.on {
		h.u64(uint64(s.press.at.X))
		h.u64(uint64(s.press.at.Y))
	}
	h.u64(uint64(r.w))
	h.u64(uint64(r.h))
	h.str(r.font)
	h.u64(r.fontGen)
	h.u64(uint64(r.textSize))
	h.str(screenLang())
	key := fmt.Sprintf("alarm|%x", h.h)

	sh := &d.gpuUI.sheets
	if sh.gen != gen || sh.key != key || d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerControls {
		var atop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotDrawer, fxOwnerControls, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press = s.press
			r.skipClimateScrim = !v.alert
			r.alarmSheet(v, s.drawn.Theme)
			r.skipClimateScrim = false
			r.zmu.Lock()
			sh.alarmZones = append(sh.alarmZones[:0], r.alarmZones...)
			sh.alarmCard = r.alarmCard
			sh.alarmServices = slices.Clone(r.alarmServices)
			r.zmu.Unlock()
			atop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: alarm sheet paint failed", "err", err)
			return 0, false
		}
		sh.gen, sh.key, sh.top = gen, key, atop
	}
	r.setAlarm(sh.alarmZones, sh.alarmCard, sh.alarmServices)

	if (baseReads&(1<<fxSlotBlurB)) != 0 && d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerBlur {
		return 0, false
	}
	if (baseReads&(1<<fxSlotFrozen)) != 0 && d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		return 0, false
	}

	cardQuads := [][12]float32{{
		0, 0, float32(r.w), float32(r.h),
		0, 0, float32(r.w), float32(r.h),
		0, 1, 0, 0,
	}}
	frame := gpuLayerFrame{
		baseProg:    baseProg,
		baseMode:    baseMode,
		baseReads:   baseReads,
		dim0:        dimK,
		dim1:        dimK,
		set0Prog:    fxProgQuadT4,
		set0Reads:   1 << fxSlotDrawer,
		set0TexW:    r.w,
		set0TexH:    r.h,
		set0Quads:   cardQuads,
		baseTop:     max(baseTop, sh.top),
		portalPill:  image.Rectangle{},
		clearAlerts: true,
		forceHeader: s.headerShown(),
	}
	if v.alert && baseProg == fxProgBaseSolid {
		// Solid dark-red fallback under opaque red t4 card.
		frame.baseProg = fxProgBaseSolid
		frame.baseMode = 0x9B / 255.0
		frame.dim0 = 0x1C / 255.0
		frame.dim1 = 0x1C / 255.0
		frame.dimDur = 1
	}
	frame.preserveLive = true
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
	return next, true
}

// tryGPUVacuumSheet renders the Vacuum room/speed picker sheet (s.dashVacuum) in cached t4 over a
// Kawase-blurred frozen backdrop with GPU scrim dim and Mode B overlays.
func (d *Display) tryGPUVacuumSheet(s scene) (time.Duration, bool) {
	v := s.dashVacuum
	if v == nil || d.dev == nil || d.r == nil {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()

	baseProg, baseMode, baseReads, baseTop, ok := d.resolveSheetBackdrop(s, gen, "vac", true)
	if !ok {
		return 0, false
	}
	defer d.gpuUI.pinSlots((1 << fxSlotFrozen) | (1 << fxSlotBlurA) | (1 << fxSlotBlurB))()

	c := v.now
	pal := r.palette(s.drawn.Theme)
	sk := skin()
	pack := skinPackOf(sk)
	h := newFNV64()
	h.str("vac")
	h.str(c.Entity)
	h.str(c.Name)
	h.str(c.State)
	h.u64(uint64(c.Features))
	h.str(c.Speed)
	for _, sp := range c.Speeds {
		h.str(sp)
	}
	for _, sw := range c.SpeedWords {
		h.str(sw)
	}
	for _, rm := range c.Rooms {
		h.str(rm.ID)
		h.str(rm.Name)
		h.str(rm.Icon)
		h.u64(uint64(rm.Floor))
	}
	for _, fl := range c.Floors {
		h.str(fl)
	}
	h.bool(c.Unmapped)
	for _, pk := range v.picks {
		h.str(pk)
	}
	h.u64(uint64(v.floor))
	h.u64(uint64(v.page))
	h.u64(uint64(v.speedPage))
	h.str(fmt.Sprintf("%v|%v|%v|%s|%p", s.drawn.Theme, pal, dark(), sk, pack))
	if s.press.on {
		h.u64(uint64(s.press.at.X))
		h.u64(uint64(s.press.at.Y))
	}
	h.u64(uint64(r.w))
	h.u64(uint64(r.h))
	h.str(r.font)
	h.u64(r.fontGen)
	h.u64(uint64(r.textSize))
	h.str(screenLang())
	key := fmt.Sprintf("vac|%x", h.h)

	sh := &d.gpuUI.sheets
	if sh.gen != gen || sh.key != key || d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerControls {
		var vtop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotDrawer, fxOwnerControls, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press = s.press
			r.skipClimateScrim = true
			r.vacuumSheet(v, s.drawn.Theme)
			r.skipClimateScrim = false
			r.zmu.Lock()
			sh.vacuumZones = append(sh.vacuumZones[:0], r.vacuumZones...)
			sh.vacuumCard = r.vacuumCard
			r.zmu.Unlock()
			vtop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: vacuum sheet paint failed", "err", err)
			return 0, false
		}
		sh.gen, sh.key, sh.top = gen, key, vtop
	}
	r.setVacuum(sh.vacuumZones, sh.vacuumCard)

	if (baseReads&(1<<fxSlotBlurB)) != 0 && d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerBlur {
		return 0, false
	}
	if (baseReads&(1<<fxSlotFrozen)) != 0 && d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		return 0, false
	}

	cardQuads := [][12]float32{{
		0, 0, float32(r.w), float32(r.h),
		0, 0, float32(r.w), float32(r.h),
		0, 1, 0, 0,
	}}
	const scrimDim float32 = 1.0 - 150.0/255.0
	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseProg:     baseProg,
		baseMode:     baseMode,
		baseReads:    baseReads,
		dim0:         scrimDim,
		dim1:         scrimDim,
		set0Prog:     fxProgQuadT4,
		set0Reads:    1 << fxSlotDrawer,
		set0TexW:     r.w,
		set0TexH:     r.h,
		set0Quads:    cardQuads,
		baseTop:      max(baseTop, sh.top),
		portalPill:   image.Rectangle{},
		clearAlerts:  true,
		forceHeader:  s.headerShown(),
		preserveLive: true,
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

// tryGPUMediaSheet renders the Home Assistant Media Favorites/Speakers sheet (s.dashMedia) in
// cached t4 over a Kawase-blurred frozen backdrop with GPU scrim dim and Mode B overlays.
func (d *Display) tryGPUMediaSheet(s scene, now time.Time) (time.Duration, bool) {
	v := s.dashMedia
	if v == nil || d.dev == nil || d.r == nil {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()

	baseProg, baseMode, baseReads, baseTop, ok := d.resolveSheetBackdrop(s, gen, "media", true)
	if !ok {
		return 0, false
	}
	defer d.gpuUI.pinSlots((1 << fxSlotFrozen) | (1 << fxSlotBlurA) | (1 << fxSlotBlurB))()

	m, mn := v.sheet, v.now
	pal := r.palette(s.drawn.Theme)
	sk := skin()
	pack := skinPackOf(sk)
	h := newFNV64()
	h.str("media")
	h.str(m.entity)
	h.str(m.name)
	h.bool(m.loading)
	h.str(m.problem)
	h.u64(uint64(int(m.volume*1000 + 0.5)))
	litActive := now.Before(m.litUntil)
	h.bool(litActive)
	if litActive {
		h.u64(uint64(m.lit))
	}
	h.u64(uint64(m.page))
	h.u64(uint64(m.speakerPage))
	h.str(mn.Name)
	h.str(mn.State)
	h.str(mn.Title)
	h.str(mn.Artist)
	h.u64(uint64(int(mn.Volume*1000 + 0.5)))
	for _, mb := range mn.Members {
		h.str(mb)
	}
	h.str(m.lists.Target)
	h.bool(m.lists.MusicAssistant)
	h.bool(m.lists.Queued)
	if uri, ok := putOn.Load(m.entity); ok {
		if us, ok := uri.(string); ok {
			h.str(us)
		}
	}
	for _, f := range m.lists.Favorites {
		h.str(f.Name)
		h.str(f.URI)
		h.str(f.Kind)
	}
	for _, sp := range m.lists.Speakers {
		h.str(sp.Entity)
		h.str(sp.Name)
		h.u64(uint64(int(sp.Volume*1000 + 0.5)))
	}
	if len(m.grouped) > 0 {
		ks := make([]string, 0, len(m.grouped))
		for k := range m.grouped {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			h.str(k)
			h.bool(m.grouped[k])
		}
	}
	if len(m.speakerVol) > 0 {
		ks := make([]string, 0, len(m.speakerVol))
		for k := range m.speakerVol {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			h.str(k)
			h.u64(uint64(int(m.speakerVol[k]*1000 + 0.5)))
		}
	}
	h.str(fmt.Sprintf("%v|%v|%v|%s|%p", s.drawn.Theme, pal, dark(), sk, pack))
	if s.press.on {
		h.u64(uint64(s.press.at.X))
		h.u64(uint64(s.press.at.Y))
	}
	h.u64(uint64(r.w))
	h.u64(uint64(r.h))
	h.str(r.font)
	h.u64(r.fontGen)
	h.u64(uint64(r.textSize))
	h.str(screenLang())
	key := fmt.Sprintf("media|%x", h.h)

	sh := &d.gpuUI.sheets
	if sh.gen != gen || sh.key != key || d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerControls {
		var mtop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotDrawer, fxOwnerControls, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press = s.press
			r.skipClimateScrim = true
			r.mediaSheet(v, s.drawn.Theme)
			r.skipClimateScrim = false
			r.zmu.Lock()
			sh.mediaZones = append(sh.mediaZones[:0], r.mediaZones...)
			sh.mediaCard = r.mediaCard
			sh.mediaPages = r.mediaPages
			sh.mediaSpeakerPages = r.mediaSpeakerPages
			r.zmu.Unlock()
			mtop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: media sheet paint failed", "err", err)
			return 0, false
		}
		sh.gen, sh.key, sh.top = gen, key, mtop
	}
	r.setMedia(sh.mediaZones, sh.mediaCard)
	r.zmu.Lock()
	r.mediaPages, r.mediaSpeakerPages = sh.mediaPages, sh.mediaSpeakerPages
	r.zmu.Unlock()

	if (baseReads&(1<<fxSlotBlurB)) != 0 && d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerBlur {
		return 0, false
	}
	if (baseReads&(1<<fxSlotFrozen)) != 0 && d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		return 0, false
	}

	cardQuads := [][12]float32{{
		0, 0, float32(r.w), float32(r.h),
		0, 0, float32(r.w), float32(r.h),
		0, 1, 0, 0,
	}}
	const scrimDim float32 = 1.0 - 150.0/255.0
	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseProg:     baseProg,
		baseMode:     baseMode,
		baseReads:    baseReads,
		dim0:         scrimDim,
		dim1:         scrimDim,
		set0Prog:     fxProgQuadT4,
		set0Reads:    1 << fxSlotDrawer,
		set0TexW:     r.w,
		set0TexH:     r.h,
		set0Quads:    cardQuads,
		baseTop:      max(baseTop, sh.top),
		portalPill:   image.Rectangle{},
		clearAlerts:  true,
		forceHeader:  s.headerShown(),
		preserveLive: true,
	})
	if !ok {
		return 0, false
	}
	next := 500 * time.Millisecond
	if litActive {
		if rem := m.litUntil.Sub(now); rem > 0 && rem < next {
			next = rem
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
