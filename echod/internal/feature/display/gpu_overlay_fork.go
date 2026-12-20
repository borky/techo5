//go:build !dot && !spot

package display

import (
	"bytes"
	"image"
	"log/slog"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only Mode B Transparent Overlay Canvas compositor (P0c):
//
// Any GPU-accelerated scrolling page whose base shader reads only persistent textures (t0..t2)
// leaves canvas_tex free. When transient overlays are active (streaming/listening dot, volume HUD,
// call bar, announcement/recording strip, reminder/notification/popup card, update dialog, or
// drawer header pill), Go draws only those overlays onto the transparent premultiplied canvas
// (r.dst), scans tight non-zero bounding bands, hashes them, and composites only those tight
// quads over the live 60 fps GPU base via OP_FX_ITEMS (fxProgOverlay, set 3).
//
// Benefits:
//   - Zero CPU page redraws and zero frame-rate drops when notifications, volume bar, call bar,
//     or streaming/listening privacy dots appear over Settings, Drawer, YouTube, Dashboard,
//     Pickers, or Music Library.
//   - Zero redundant canvas_take() uploads while the overlay pixels remain unchanged across 60 fps
//     scroll frames (FNV-1a hash skips upload and passes skipCanvas=true).
//   - Zero overlay fillrate outside the tight non-zero overlay rects (GL_ONE, GL_ONE_MINUS_SRC_ALPHA).
//   - Zero GPU vendor hardcoding; works on both stock 16-slot helpers and v2 32-slot helpers.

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
}

func (g *gpuUIState) invalidateOverlay() {
	g.overlay.dstValid = false
	g.overlay.prevBands = g.overlay.prevBands[:0]
	g.overlay.texHashValid = false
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

// gpuOverlayActive reports transient overlays that composite cleanly onto the Mode B transparent
// overlay canvas over any GPU scrolling page (preserving exact render.go z-order and tap targets).
// Pulsing critical notifications keep their static card + buttons + red border in Mode B Set 3
// while Set 2 paints the 60 fps red screen pulse underneath.
func gpuOverlayActive(s scene) bool {
	return s.streaming || s.listening || s.updateActive || s.showVolume || s.callOverPage() ||
		s.announceRecording || s.showAnnouncement || s.showReminder ||
		s.showNotification || s.popup != nil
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
	critPulse := s.showNotification && s.notifyPulse > 0
	if !critPulse {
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
	r.streamingDot(s)
}

// presentFXModeB presents a GPU scrolling page whose base shader does not sample canvas_tex,
// compositing any active Mode B overlays (and optional header pill) from the transparent canvas
// via tight OP_FX_ITEMS quads. Returns (nextCap, true) on success; false falls back to CPU.
//
// When no Mode B overlay is active and forceHeader is false, this takes the zero-overhead fast
// path (skipCanvas=true, no SetFXItems call).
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
	r := d.r
	ovActive := gpuOverlayActive(s)
	if !ovActive && !forceHeader {
		if !d.dev.PresentFX(true, progSlot, params, reads, everyMs, untilMs, baseTop) {
			return 0, false
		}
		r.clearGPUOverlaysEx(portalPill, clearAlerts, ytappActive)
		d.gpuUI.clearCanvasFresh()
		d.clockDrawn = ""
		return 0, true
	}

	if d.gpuUI.ensureOverlayProgram(d.dev) == 0 {
		return 0, false
	}

	ov := &d.gpuUI.overlay
	dstClean := ov.dstValid && ov.dstGen == gen && ov.dstSeq == d.dev.CanvasSeq() &&
		ov.dstDrawGen == r.drawGen && ov.dstW == r.w && ov.dstH == r.h
	// Mark invalid before mutating r.dst so any early return or failed PresentFX forces a full
	// clear on the next Mode B call.
	ov.dstValid = false
	if dstClean {
		clearOverlayBands(r.dst, ov.prevBands)
	} else {
		clear(r.dst.Pix)
	}

	origPress := r.press
	r.press = s.press
	r.callBarNext, r.hangNext = image.Rectangle{}, image.Rectangle{}
	r.setPopupAt(image.Rectangle{})
	r.setPortalPill(portalPill)
	r.drawModeBOverlays(s, true)
	r.press = origPress

	bands, hash, ovTop := scanOverlayBands(r.dst, &ov.zeroRow)
	skipCanvas := true
	top := baseTop
	if len(bands) > 0 {
		quads := make([][12]float32, len(bands))
		for i, b := range bands {
			quads[i][0] = float32(b.Min.X)
			quads[i][1] = float32(b.Min.Y)
			quads[i][2] = float32(b.Max.X)
			quads[i][3] = float32(b.Max.Y)
		}
		if err := d.dev.SetFXItems(fxProgOverlay, fxOverlayItemSet, quads, nil, 0); err != nil {
			slog.Warn("gpu ui: overlay items upload failed", "err", err)
			return 0, false
		}
		if d.gpuUI.canvasKind != canvasKindOverlay || d.gpuUI.canvasFreshGen != gen ||
			d.gpuUI.canvasFreshSeq != d.dev.CanvasSeq() || !ov.texHashValid || ov.texHash != hash {
			skipCanvas = false
		}
		if ovTop > top {
			top = ovTop
		}
	}

	if !d.dev.PresentFX(skipCanvas, progSlot, params, reads, everyMs, untilMs, top) {
		return 0, false
	}

	seq := d.dev.CanvasSeq()
	if len(bands) > 0 {
		d.gpuUI.markCanvasOverlay(gen, seq)
		ov.texHash = hash
		ov.texHashValid = true
	} else {
		d.gpuUI.clearCanvasFresh()
		ov.texHashValid = false
	}
	ov.dstValid = true
	ov.dstGen = gen
	ov.dstSeq = seq
	ov.dstDrawGen = r.drawGen
	ov.dstW = r.w
	ov.dstH = r.h
	ov.prevBands = append(ov.prevBands[:0], bands...)

	// Clear transient hit boxes not owned by Mode B overlays, then publish callBar drawn above
	// (popupAt and portalPill were already updated by drawModeBOverlays).
	r.seekBars.begin()
	r.seekBars.publish()
	r.skipDrawn, r.skipDrawnOffer = image.Rectangle{}, skipOffer{}
	r.publishSkip(scene{})
	r.setCaptionsAt(image.Rectangle{})
	r.ytappDrawn.Store(ytappActive)
	if clearAlerts {
		r.clearAlertTaps()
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
		s.showReminder || s.showNotification || s.popup != nil:
		nextCap = 500 * time.Millisecond
	}
	return nextCap, true
}
