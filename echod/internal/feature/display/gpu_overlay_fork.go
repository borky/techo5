//go:build !dot && !spot

package display

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"math"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
	"github.com/HuskerMinion/techo5/echod/internal/feature/timer"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only Mode B Transparent Overlay Canvas compositor:
//   - Pre-paint descriptor caching (overlayDescKey): when transient overlay state (including ALL
//     privacy indicators synchronously) is unchanged, skips clearing, repainting, row-scanning,
//     hashing, and canvas uploading completely — 0 B/s CPU bandwidth on unchanged frames!
//   - Dirty-band union upload: when an overlay changes on v2/v3 helpers (OP_FX_FRAME +
//     CAP_CANVAS_BANDS), uploads only the union row span of old and new bands instead of the full
//     4 MB canvas.
//   - Tight OP_FX_ITEMS quads (fxProgOverlay, Set 3): zero overlay fillrate outside tight bounds.

const (
	fxProgOverlay    uint32 = 14
	fxOverlayItemSet uint32 = 3

	overlayGapMergeRows = 4
	overlayMaxBands     = 8
)

// fxOverlayItemsShader is a branchless OP_FX_ITEMS quad compositor that samples premultiplied
// RGBA overlay pixels directly from canvas_tex over whatever FX base shader just rendered.
// Each item packs its canvas-pixel rectangle (x0, y0, x1, y1) in a0.
const fxOverlayItemsShader = `
varying highp vec2 v_uv;

#ifdef VERTEX
void item() {
	vec2 pos = mix(a0.xy, a0.zw, corner);
	v_uv = pos / csize;
	gl_Position = at(pos);
}
#else
vec4 color() {
	return texture2D(canvas, v_uv);
}
#endif
`

// gpuCanvasKind distinguishes what currently occupies canvas_tex on the GPU helper so no shader
// reading page(c) (drawer slide-in, volume HUD, weather FX, cue) can ever mistake a Mode B
// transparent overlay canvas for a full CPU-drawn base page.
type gpuCanvasKind uint8

const (
	canvasKindNone gpuCanvasKind = iota
	canvasKindPage
	canvasKindOverlay
)

type gpuOverlayState struct {
	dstValid   bool
	dstGen     uint64
	dstSeq     uint64
	dstDrawGen uint64
	dstW       int
	dstH       int
	prevBands  []image.Rectangle
	zeroRow    []byte

	texHash      uint64
	texHashValid bool

	// Pre-paint descriptor cache (skips raster + scan + hash when unchanged).
	descKey       string
	descValid     bool
	cachedQuads   [][12]float32
	cachedTop     int
	cachedPopup   image.Rectangle
	cachedPortal  image.Rectangle
	cachedCallBar image.Rectangle
	cachedHang    image.Rectangle
	cachedTimers  image.Rectangle
	cachedLonger  image.Rectangle
}

// dashExtraModeB carries dashboard chrome (left-edge handle, optional tile press highlight, and
// local dashboard unreachable pill / transient info toast) drawn into Mode B Set 3.
type dashExtraModeB struct {
	handle           bool
	pressRect        image.Rectangle
	pressCol         color.RGBA
	pressRad         float64
	pressAlpha       float64
	boardUnreachable bool
	boardToast       string
	boardEditing     bool
	boardUIScale     float64
	boardTextScale   float64
}

func (e dashExtraModeB) active() bool {
	return e.handle || !e.pressRect.Empty() || e.boardUnreachable || e.boardToast != ""
}

func (g *gpuUIState) invalidateOverlay() {
	g.overlay.dstValid = false
	g.overlay.prevBands = g.overlay.prevBands[:0]
	g.overlay.texHashValid = false
	g.overlay.descValid = false
	g.overlay.descKey = ""
	g.overlay.cachedQuads = nil
}

func (g *gpuUIState) ensureOverlayProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.overlayTried == gen {
		if g.overlayOK {
			return gen
		}
		return 0
	}
	g.overlayTried = gen
	if err := dev.SetFXProgram(fxProgOverlay, gpu.FXItems, fxOverlayItemsShader); err != nil {
		slog.Warn("gpu ui: overlay items shader failed; using CPU", "err", err)
		return 0
	}
	g.overlayOK = true
	return gen
}

// gpuTakeoverBlocked reports full-screen, input-taking, or per-frame-animated states that must
// NOT run a Mode B scrolling base page underneath them. Does NOT include s.ytapp != nil so YouTube
// can share the exact same takeover check cleanly.
func gpuTakeoverBlocked(s scene) bool {
	return s.showVideo || s.redClockFace() || s.callPageUp() || s.ring.any() || s.pin.open ||
		s.setupAsking || s.showVideoAsk || s.portal != nil || s.bt.Pairing || s.qrscan != nil ||
		s.camtest != nil || s.volSlider.open || s.cue != "" || rainbowHere(s) ||
		s.appsPop || s.showWifi || s.photoHide != nil
}

// dashTimersOverlayActive reports whether the GPU Drawn Dashboard should composite the
// bottom-right running timers chip (#1152) in Mode B Set 3. Suppresses the chip when dashboard
// sheets, keyboards, settings, corner overlays, or the frosted drawer are open (on GPU the
// drawer dims/blurs the frozen backdrop without baking Set 3 overlays into it).
func dashTimersOverlayActive(s scene) bool {
	return s.showDash && s.dashMode == config.DashboardDrawn &&
		!s.dashSheetUp() && !s.dashKbd.up && !s.showDrawer && !s.showSheet &&
		!s.showVolume && !s.announceRecording && !s.showAnnouncement && !s.appsPop &&
		len(nowPlayingTimers(s)) > 0
}

// gpuTransientOverlayActive reports transient global overlays (everything in Mode B except the
// Drawn Dashboard's running-timer chip) that block drawer slide-out animations.
func gpuTransientOverlayActive(s scene) bool {
	return s.streaming || s.listening || s.updateActive || s.showVolume || s.callOverPage() ||
		s.announceRecording || s.showAnnouncement || s.showReminder ||
		s.showNotification || s.popup != nil || s.longer.up()
}

// gpuOverlayActive reports transient overlays (plus the Drawn Dashboard's running-timer chip)
// that composite cleanly onto the Mode B transparent overlay canvas over any GPU scrolling page
// (preserving exact render.go z-order and tap targets). Pulsing critical notifications keep their
// static card + buttons + red border in Mode B Set 3 while the base/Set 2 paints the red screen
// pulse underneath.
func gpuOverlayActive(s scene) bool {
	return gpuTransientOverlayActive(s) || dashTimersOverlayActive(s)
}

// overlayDescKey builds a deterministic pre-rasterization key covering EVERY input read by
// drawModeBOverlays, including resolved header mode, indicator colors, dynamic labels, and styling.
func overlayDescKey(s scene, r *renderer, portalPill image.Rectangle, includeHeader bool) string {
	return overlayDescKeyWith(s, r, portalPill, includeHeader, true, dashExtraModeB{}, roomHeard(colRoomHeard))
}

func overlayDescKeyWith(s scene, r *renderer, portalPill image.Rectangle, includeHeader, allowDashTimers bool, extra dashExtraModeB, heardCol color.RGBA) string {
	critPulse := s.showNotification && s.notifyPulse > 0
	var callDurSec int64
	if s.callOverPage() && !s.atDoor && s.call.Phase == phone.Talking && !s.call.Since.IsZero() {
		callDurSec = int64(s.now.Sub(s.call.Since).Round(time.Second) / time.Second)
	}
	var updTick int64
	if s.updateActive && updateBarSpins(s.updatePhase) {
		updTick = s.now.UnixMilli() / 20
	}
	var popStr string
	if s.popup != nil {
		popStr = fmt.Sprintf("%+v|%d|%s|%s|%s", *s.popup, s.popupWaiting,
			popupSoon(*s.popup, s.now), popupCalendarName(s.popup.Calendar), eventWhen(*s.popup, s.now))
	}
	var remStr string
	if s.showReminder {
		remStr = fmt.Sprintf("%+v|%s|%v", s.reminder, s.reminderFrom, criticalOnTop(s.showNotification, s.notification))
	}
	var notStr string
	if s.showNotification {
		notStr = fmt.Sprintf("%+v", s.notification)
	}
	var annStr string
	if s.showAnnouncement {
		annStr = fmt.Sprintf("%+v", s.announcement)
	}
	var pressStr string
	if s.press.on {
		pressStr = fmt.Sprintf("1|%v|%d,%d", s.press.down, s.press.at.X, s.press.at.Y)
	}
	var hdrLine string
	var addonPill image.Rectangle
	if includeHeader {
		hdrLine = headerLine(s)
		addonPill = r.addonPillAt(s)
	}
	var dashTmrStr string
	if !critPulse && allowDashTimers && dashTimersOverlayActive(s) {
		run := nowPlayingTimers(s)
		c0 := run[0]
		frac := 0
		if c0.Total > 0 {
			frac = int(math.Round((1 - timerFrac(c0)) * 360))
		}
		dashTmrStr = fmt.Sprintf("dt|%s|%s|%d|%d", timerName(c0), timer.LeftText(c0.Left), frac, len(run))
	}
	sk := skin()
	pack := skinPackOf(sk)
	return fmt.Sprintf("ov|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%s|%v|%v|%v|%d/%d|%v|%d|%s|%s|%s|%s|%v|%v|%d|%v|%v|%v|%v|%d|%s|%s|%s|%x|%s|%s|%d|%v|%v|%v|%v|%v|%x|%x|%v|%q|%v|%x|%x|%s|%v|%dx%d|%v|%d|%s|%v|%v|%v|%s|%p|%v|%v|%v|%v|%v|%v",
		// Privacy indicators & resolved header mode (always checked synchronously):
		s.streaming, s.listening, heardCol,
		s.showSheet, s.muted, s.unlitMute, s.micOffSaid(), s.linkDown, s.addonListening, s.addonMicShown(),
		includeHeader, hdrLine, addonPill, critPulse,
		// Volume / announcements / cards:
		s.showVolume, s.volume, s.volumeOf,
		s.announceRecording, s.announcePeers, annStr, remStr, notStr, popStr,
		// Call bar:
		s.callOverPage(), s.atDoor, callDurSec, s.call, s.callBar,
		// Firmware update dialog:
		s.updateActive, s.ring.any(), updTick, s.updatePhase, s.updateTarget, s.updateMessage, math.Float32bits(s.updateProgress),
		// Dashboard running timers chip:
		dashTmrStr,
		// Longer listening sign & dashboard Set 3 extras:
		s.longer.addon, s.longer.left, s.redClockFace(), r.lcarsDrawn,
		extra.handle, extra.pressRect, extra.pressCol, math.Float64bits(extra.pressRad), math.Float64bits(extra.pressAlpha),
		extra.boardUnreachable, extra.boardToast, extra.boardEditing, math.Float64bits(extra.boardUIScale), math.Float64bits(extra.boardTextScale),
		// Press & layout/theme:
		pressStr, portalPill, r.w, r.h, r.faceKey(), r.textSize, screenLang(),
		dark(), s.nightDim, cardsUnder(s), sk, pack, walnut, amber, cream, dim, ember, danger)
}

// clearOverlayBands zeroes only the row spans touched by bands on img, avoiding a full 4 MB canvas
// clear on consecutive Mode B overlay frames.
func clearOverlayBands(img *image.RGBA, bands []image.Rectangle) {
	if img == nil || len(bands) == 0 {
		return
	}
	w, h := img.Rect.Dx(), img.Rect.Dy()
	if w <= 0 || h <= 0 {
		return
	}
	for _, b := range bands {
		y0 := max(b.Min.Y-img.Rect.Min.Y, 0)
		y1 := min(b.Max.Y-img.Rect.Min.Y, h)
		if y1 <= y0 {
			continue
		}
		start := y0 * img.Stride
		end := (y1-1)*img.Stride + w*4
		if start < 0 {
			start = 0
		}
		if end > len(img.Pix) {
			end = len(img.Pix)
		}
		if end > start {
			clear(img.Pix[start:end])
		}
	}
}

// scanOverlayBands scans a transparent premultiplied RGBA canvas for tight non-zero horizontal
// bands, trims each band's left/right bounds, and computes an FNV-1a 64-bit content hash plus the
// brightest RGB byte (0..255) for Adaptive Backlight in the same pass.
func scanOverlayBands(img *image.RGBA, zeroRow *[]byte) (bands []image.Rectangle, hash uint64, top int) {
	if img == nil || img.Rect.Empty() {
		return nil, 0, 0
	}
	w, h := img.Rect.Dx(), img.Rect.Dy()
	rowBytes := w * 4
	if zeroRow != nil {
		if len(*zeroRow) < rowBytes {
			*zeroRow = make([]byte, rowBytes)
		}
	}
	var z []byte
	if zeroRow != nil {
		z = (*zeroRow)[:rowBytes]
	} else {
		z = make([]byte, rowBytes)
	}

	type rowSpan struct{ y0, y1 int }
	var spans []rowSpan
	inSpan := false
	curY0, curY1 := 0, 0

	for y := 0; y < h; y++ {
		off := y * img.Stride
		row := img.Pix[off : off+rowBytes]
		if bytes.Equal(row, z) {
			if inSpan && y-curY1 > overlayGapMergeRows {
				spans = append(spans, rowSpan{curY0, curY1})
				inSpan = false
			}
			continue
		}
		if !inSpan {
			curY0 = y
			inSpan = true
		}
		curY1 = y + 1
	}
	if inSpan {
		spans = append(spans, rowSpan{curY0, curY1})
	}
	if len(spans) == 0 {
		return nil, 0, 0
	}
	if len(spans) > overlayMaxBands {
		spans[overlayMaxBands-1].y1 = spans[len(spans)-1].y1
		spans = spans[:overlayMaxBands]
	}

	const (
		fnvOffset64 uint64 = 14695981039346656037
		fnvPrime64  uint64 = 1099511628211
	)
	hash = fnvOffset64
	mixU32 := func(v uint32) {
		hash ^= uint64(v & 0xff)
		hash *= fnvPrime64
		hash ^= uint64((v >> 8) & 0xff)
		hash *= fnvPrime64
		hash ^= uint64((v >> 16) & 0xff)
		hash *= fnvPrime64
		hash ^= uint64((v >> 24) & 0xff)
		hash *= fnvPrime64
	}

	bands = make([]image.Rectangle, 0, len(spans))
	for _, sp := range spans {
		minX, maxX := w, 0
		for y := sp.y0; y < sp.y1; y++ {
			off := y * img.Stride
			row := img.Pix[off : off+rowBytes]
			if bytes.Equal(row, z) {
				continue
			}
			// Find leftmost non-zero pixel on this row.
			lx := 0
			for lx < minX {
				i := lx * 4
				if (row[i] | row[i+1] | row[i+2] | row[i+3]) != 0 {
					minX = lx
					break
				}
				lx++
			}
			// Find rightmost non-zero pixel on this row.
			rx := w - 1
			for rx >= maxX {
				i := rx * 4
				if (row[i] | row[i+1] | row[i+2] | row[i+3]) != 0 {
					maxX = rx + 1
					break
				}
				rx--
			}
		}
		if maxX <= minX {
			continue
		}
		b := image.Rect(img.Rect.Min.X+minX, img.Rect.Min.Y+sp.y0, img.Rect.Min.X+maxX, img.Rect.Min.Y+sp.y1)
		bands = append(bands, b)
		mixU32(uint32(b.Min.X))
		mixU32(uint32(b.Min.Y))
		mixU32(uint32(b.Max.X))
		mixU32(uint32(b.Max.Y))

		// Hash tight band pixels and compute brightest RGB byte in one pass.
		for y := sp.y0; y < sp.y1; y++ {
			off := y * img.Stride
			seg := img.Pix[off+minX*4 : off+maxX*4]
			for i := 0; i+3 < len(seg); i += 4 {
				r, g, bl, a := seg[i], seg[i+1], seg[i+2], seg[i+3]
				if int(r) > top {
					top = int(r)
				}
				if int(g) > top {
					top = int(g)
				}
				if int(bl) > top {
					top = int(bl)
				}
				px := uint32(r) | uint32(g)<<8 | uint32(bl)<<16 | uint32(a)<<24
				hash ^= uint64(px)
				hash *= fnvPrime64
			}
		}
	}
	if len(bands) == 0 {
		return nil, 0, 0
	}
	return bands, hash, top
}

// drawModeBOverlays draws every active Mode B overlay onto r.dst (which must be transparent) in
// the exact LIFO z-order that renderer.draw produces on CPU:
//
//	volumeBar -> recording/announcement strip -> reminder/notify/popup card -> header ->
//	callBarDraw -> updateOverlay -> streamingDot.
func (r *renderer) drawModeBOverlays(s scene, includeHeader bool) {
	r.drawModeBOverlaysWith(s, includeHeader, true, dashExtraModeB{}, roomHeard(colRoomHeard))
}

func (r *renderer) drawModeBOverlaysWith(s scene, includeHeader, allowDashTimers bool, extra dashExtraModeB, heardCol color.RGBA) {
	critPulse := s.showNotification && s.notifyPulse > 0
	if !critPulse {
		if !extra.pressRect.Empty() {
			pa := extra.pressAlpha
			if pa <= 0 {
				pa = pressTint
			}
			r.roundOver(extra.pressRect, extra.pressRad, extra.pressCol, pa)
		}
		if extra.handle {
			r.dashHandle(s)
		}
		if extra.boardUnreachable || extra.boardToast != "" {
			uiScale := extra.boardUIScale
			if uiScale <= 0 {
				uiScale = 1.0
			}
			txtScale := extra.boardTextScale
			if txtScale <= 0 {
				txtScale = 1.0
			}
			th := boardTheme{UIScale: uiScale, TextScale: txtScale}
			if extra.boardUnreachable {
				sc := func(px int) int { return scaleBoardPx(px, r.dst.Rect, uiScale) }
				r.drawBoardUnreachablePill(r.dst.Rect, th, sc)
			}
			if extra.boardToast != "" {
				m := newBoardMetrics(r.dst.Rect, th)
				r.drawBoardEditToast(r.dst.Rect, extra.boardToast, boardRenderOpts{
					EditMode:        extra.boardEditing,
					OnDeviceEditBar: extra.boardEditing,
				}, th, m)
			}
		}
		if allowDashTimers && dashTimersOverlayActive(s) {
			r.drawNowPlayingTimers(r.planDashTimers(s, r.h))
		}
		if s.showVolume {
			r.volumeBar(s)
		}
		switch {
		case s.announceRecording:
			r.recordingStrip(s)
		case s.showAnnouncement:
			r.announcementStrip(s)
		}
	}
	r.cardsUnder = cardsUnder(s)
	if s.showReminder && !criticalOnTop(s.showNotification, s.notification) {
		r.reminderCard(s)
	} else if s.showNotification {
		r.skipCriticalScreen = true
		r.notifyCard(s)
		r.skipCriticalScreen = false
	} else if s.popup != nil {
		r.popupCard(s, *s.popup)
	}
	if includeHeader {
		r.header(s)
	}
	r.callBarDraw(s)
	r.updateOverlay(s)
	r.streamingDotColor(s, heardCol)
	r.longerSign(s)
}

type preparedModeB struct {
	active     bool
	cacheHit   bool
	descKey    string
	bands      []image.Rectangle
	quads      [][12]float32
	hash       uint64
	ovTop      int
	skipCanvas bool
	dirtyY0    int
	dirtyY1    int
	callBar    image.Rectangle
	hang       image.Rectangle
	popup      image.Rectangle
	portal     image.Rectangle
	timers     image.Rectangle
	longer     image.Rectangle
}

func (r *renderer) popupAtRect() image.Rectangle {
	r.zmu.Lock()
	b := r.popupAt
	r.zmu.Unlock()
	return b
}

func (r *renderer) longerAtRect() image.Rectangle {
	r.zmu.Lock()
	b := r.longerAt
	r.zmu.Unlock()
	return b
}

func (r *renderer) timersAtRect() image.Rectangle {
	r.weatherMu.Lock()
	b := r.timersAt
	r.weatherMu.Unlock()
	return b
}

func unionBandY(a, b []image.Rectangle, h int) (y0, y1 int) {
	y0, y1 = h, 0
	for _, r := range a {
		if r.Min.Y < y0 {
			y0 = r.Min.Y
		}
		if r.Max.Y > y1 {
			y1 = r.Max.Y
		}
	}
	for _, r := range b {
		if r.Min.Y < y0 {
			y0 = r.Min.Y
		}
		if r.Max.Y > y1 {
			y1 = r.Max.Y
		}
	}
	y0 = max(y0, 0)
	y1 = min(y1, h)
	if y1 <= y0 {
		return 0, 0
	}
	return y0, y1
}

// prepareModeBOverlay either hits the pre-paint descriptor cache (0 CPU paint, 0 canvas scan,
// 0 upload) or rasterizes + scans only the changed overlays and computes the minimal dirty row
// span for CAP_CANVAS_BANDS partial canvas upload.
func (d *Display) prepareModeBOverlay(s scene, gen uint64, portalPill image.Rectangle, forceHeader, allowDashTimers bool, extra dashExtraModeB) (preparedModeB, bool) {
	r := d.r
	ovActive := gpuTransientOverlayActive(s) || (allowDashTimers && dashTimersOverlayActive(s)) || extra.active()
	if !ovActive && !forceHeader {
		return preparedModeB{skipCanvas: true}, true
	}
	if d.gpuUI.ensureOverlayProgram(d.dev) == 0 {
		return preparedModeB{}, false
	}
	ov := &d.gpuUI.overlay
	seq := d.dev.CanvasSeq()
	heardCol := roomHeard(colRoomHeard)
	descKey := overlayDescKeyWith(s, r, portalPill, true, allowDashTimers, extra, heardCol)
	texFresh := d.gpuUI.canvasKind == canvasKindOverlay && d.gpuUI.canvasFreshGen == gen &&
		d.gpuUI.canvasFreshSeq == seq && ov.texHashValid
	dstClean := ov.dstValid && ov.dstGen == gen && ov.dstSeq == seq &&
		ov.dstDrawGen == r.drawGen && ov.dstW == r.w && ov.dstH == r.h

	// Fast path: unchanged overlay descriptor + live overlay texture -> 0 paint, 0 scan, 0 upload!
	if ov.descValid && ov.descKey == descKey && texFresh && dstClean {
		if d.gpuUI.prof.enabled {
			d.gpuUI.prof.ovHits++
		}
		r.callBarNext = ov.cachedCallBar
		r.hangNext = ov.cachedHang
		r.setPopupAt(ov.cachedPopup)
		r.setPortalPill(ov.cachedPortal)
		return preparedModeB{
			active:     true,
			cacheHit:   true,
			descKey:    descKey,
			bands:      ov.prevBands,
			quads:      ov.cachedQuads,
			hash:       ov.texHash,
			ovTop:      ov.cachedTop,
			skipCanvas: true,
			callBar:    ov.cachedCallBar,
			hang:       ov.cachedHang,
			popup:      ov.cachedPopup,
			portal:     ov.cachedPortal,
			timers:     ov.cachedTimers,
			longer:     ov.cachedLonger,
		}, true
	}

	// Slow path: clear previous bands (or whole canvas if dirty), rasterize, and scan.
	var ovStart time.Time
	if d.gpuUI.prof.enabled {
		ovStart = time.Now()
		d.gpuUI.prof.ovMisses++
	}
	oldBands := append([]image.Rectangle(nil), ov.prevBands...)
	ov.dstValid = false
	ov.descValid = false
	if dstClean {
		clearOverlayBands(r.dst, oldBands)
	} else {
		clear(r.dst.Pix)
	}

	origPress := r.press
	prevTimers := r.timersAtRect()
	prevLonger := r.longerAtRect()
	r.press = s.press
	r.callBarNext, r.hangNext = image.Rectangle{}, image.Rectangle{}
	r.setPopupAt(image.Rectangle{})
	r.setPortalPill(portalPill)
	r.drawModeBOverlaysWith(s, true, allowDashTimers, extra, heardCol)
	var drawnTimers image.Rectangle
	if allowDashTimers && dashTimersOverlayActive(s) && !(s.showNotification && s.notifyPulse > 0) {
		drawnTimers = r.timersAtRect()
	}
	if r.timersAtRect() != prevTimers {
		r.setTimersAt(prevTimers)
	}
	drawnLonger := r.longerAtRect()
	if drawnLonger != prevLonger {
		r.setLongerAt(prevLonger)
	}
	r.press = origPress

	bands, hash, ovTop := scanOverlayBands(r.dst, &ov.zeroRow)
	if !ovStart.IsZero() {
		if us := time.Since(ovStart).Microseconds(); us > d.gpuUI.prof.ovPaintMaxUs {
			d.gpuUI.prof.ovPaintMaxUs = us
		}
	}
	skipCanvas := true
	var quads [][12]float32
	var dy0, dy1 int
	if len(bands) > 0 {
		quads = make([][12]float32, len(bands))
		for i, b := range bands {
			quads[i][0] = float32(b.Min.X)
			quads[i][1] = float32(b.Min.Y)
			quads[i][2] = float32(b.Max.X)
			quads[i][3] = float32(b.Max.Y)
		}
		if !texFresh || ov.texHash != hash {
			skipCanvas = false
			if dstClean && texFresh {
				dy0, dy1 = unionBandY(oldBands, bands, r.h)
			}
		}
	}
	return preparedModeB{
		active:     true,
		descKey:    descKey,
		bands:      bands,
		quads:      quads,
		hash:       hash,
		ovTop:      ovTop,
		skipCanvas: skipCanvas,
		dirtyY0:    dy0,
		dirtyY1:    dy1,
		callBar:    r.callBarNext,
		hang:       r.hangNext,
		popup:      r.popupAtRect(),
		portal:     r.portalPillAt(),
		timers:     drawnTimers,
		longer:     drawnLonger,
	}, true
}

func (d *Display) commitModeBOverlay(s scene, gen uint64, prep preparedModeB, portalPill image.Rectangle, clearAlerts, ytappActive, appsActive, keepCanvasFresh bool) time.Duration {
	r := d.r
	r.clearStaleGPUPageZones(s)
	if !prep.active {
		r.clearGPUOverlaysEx(portalPill, clearAlerts, ytappActive)
		r.appsDrawn.Store(appsActive)
		if !keepCanvasFresh {
			d.gpuUI.clearCanvasFresh()
		}
		d.clockDrawn = ""
		return 0
	}
	ov := &d.gpuUI.overlay
	seq := d.dev.CanvasSeq()
	if len(prep.bands) > 0 {
		d.gpuUI.markCanvasOverlay(gen, seq)
		ov.texHash = prep.hash
		ov.texHashValid = true
	} else {
		if !keepCanvasFresh {
			d.gpuUI.clearCanvasFresh()
		}
		ov.texHashValid = false
	}
	ov.dstValid = true
	ov.dstGen = gen
	ov.dstSeq = seq
	ov.dstDrawGen = r.drawGen
	ov.dstW = r.w
	ov.dstH = r.h
	ov.descKey = prep.descKey
	ov.descValid = true
	if !prep.cacheHit {
		ov.prevBands = append(ov.prevBands[:0], prep.bands...)
		ov.cachedQuads = append(ov.cachedQuads[:0], prep.quads...)
		ov.cachedTop = prep.ovTop
		ov.cachedCallBar = prep.callBar
		ov.cachedHang = prep.hang
		ov.cachedPopup = prep.popup
		ov.cachedPortal = prep.portal
		ov.cachedTimers = prep.timers
		ov.cachedLonger = prep.longer
	}

	r.seekBars.begin()
	r.seekBars.publish()
	r.skipDrawn, r.skipDrawnOffer = image.Rectangle{}, skipOffer{}
	r.publishSkip(scene{})
	r.setCaptionsAt(image.Rectangle{})
	r.setLongerAt(prep.longer)
	r.reviewPages.Store(0)
	r.reviewAt.Store(0)
	r.ytappDrawn.Store(ytappActive)
	r.appsDrawn.Store(appsActive)
	if clearAlerts {
		r.clearAlertTaps()
		r.setTimersAt(prep.timers)
	}
	r.publishCallBar()
	d.clockDrawn = ""

	var nextCap time.Duration
	switch {
	case s.showNotification && s.notifyPulse > 0:
		nextCap = pulseFrame
	case s.updateActive:
		nextCap = 250 * time.Millisecond
	case s.showVolume || s.callOverPage() || s.announceRecording || s.showAnnouncement ||
		s.showReminder || s.showNotification || s.popup != nil || s.longer.up():
		nextCap = 500 * time.Millisecond
	case dashTimersOverlayActive(s):
		nextCap = idleFrame
	}
	return nextCap
}

// presentFXModeB presents a GPU scrolling page whose base shader does not sample canvas_tex,
// compositing any active Mode B overlays (and optional header pill) from the transparent canvas
// via tight OP_FX_ITEMS quads.
func (d *Display) presentFXModeB(
	s scene,
	gen uint64,
	progSlot uint32,
	params [][4]float32,
	reads, everyMs, untilMs uint32,
	baseTop int,
	portalPill image.Rectangle,
	clearAlerts bool,
	forceHeader bool,
	ytappActive bool,
) (time.Duration, bool) {
	prep, ok := d.prepareModeBOverlay(s, gen, portalPill, forceHeader, true, dashExtraModeB{})
	if !ok {
		return 0, false
	}
	top := baseTop
	if len(prep.quads) > 0 && prep.ovTop > top {
		top = prep.ovTop
	}
	caps := d.dev.GPUCaps()
	if caps.FXFrame() {
		spec := gpu.FXFrameSpec{
			BaseSlot:   progSlot,
			BaseReads:  reads,
			BaseParams: params,
			SkipCanvas: prep.skipCanvas,
			EveryMs:    everyMs,
			UntilMs:    untilMs,
		}
		if len(prep.quads) > 0 {
			spec.Sets = []gpu.FXFrameItemSet{{
				ProgSlot: fxProgOverlay,
				SetIdx:   fxOverlayItemSet,
				Items:    prep.quads,
			}}
		}
		if !prep.skipCanvas && prep.dirtyY1 > prep.dirtyY0 && caps.CanvasBands() {
			spec.DirtyY0 = prep.dirtyY0
			spec.DirtyY1 = prep.dirtyY1
		}
		if _, ok := d.dev.PresentFXFrame(spec, top); !ok {
			return 0, false
		}
		return d.commitModeBOverlay(s, gen, prep, portalPill, clearAlerts, ytappActive, false, false), true
	}
	if len(prep.quads) > 0 {
		if err := d.dev.SetFXItems(fxProgOverlay, fxOverlayItemSet, prep.quads, nil, 0); err != nil {
			slog.Warn("gpu ui: overlay items upload failed", "err", err)
			d.dev.AbortFX()
			return 0, false
		}
	}
	if !d.dev.PresentFX(prep.skipCanvas, progSlot, params, reads, everyMs, untilMs, top) {
		d.dev.AbortFX()
		return 0, false
	}
	return d.commitModeBOverlay(s, gen, prep, portalPill, clearAlerts, ytappActive, false, false), true
}
