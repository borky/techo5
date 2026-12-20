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

// Phase 3 GPU 60 fps scroll compositor for the standalone YouTube app (fork-only, FORK.md).
// Reuses fxProgScroll (already compiled for Settings/Drawer) with:
//   - t0 (fxTexChrome, fxOwnerYTApp): static YouTube chrome (top bar, optional search bar, header).
//   - t1 (fxTexList, fxOwnerYTApp): premultiplied bucketed lazy viewport-first 2/3-column video
//     grid strip that extends and partial-uploads on scroll and refreshes only when newly decoded
//     thumbnails arrive.
// Scrolling runs purely on Mali-T720 / Panfrost at 60 fps (140 ms cubic ease-out, GPU scrollbar
// thumb, top/bottom fade) with zero CPU redraws while keeping tap zones and ytappDrawn in sync.

type gpuYTAppState struct {
	chromeGen    uint64
	chromeKey    string
	chromeImg    *image.RGBA
	chromeView   image.Rectangle
	chromeZones  []ytZone
	chromePortal image.Rectangle
	chromeTop    int

	stripGen       uint64
	stripKey       [32]byte
	stripImg       *image.RGBA
	stripTexW      int
	stripTexH      int
	stripTotalH    int
	stripRowPitch  int
	stripRows      int
	stripPaintedLo int
	stripPaintedHi int
	stripMax       int
	stripTop       int
}

func (g *gpuUIState) invalidateYTAppSlot(slot uint32) {
	if slot == fxTexChrome {
		g.ytapp.chromeGen = 0
	} else if slot == fxTexList {
		g.ytapp.stripGen = 0
		g.ytapp.stripTexW, g.ytapp.stripTexH = 0, 0
	}
}

func (g *gpuUIState) resetYTApp(dev interface{ ReleaseFXTexture(uint32) }) {
	if g.ytapp.chromeImg == nil && g.ytapp.stripImg == nil &&
		g.texOwner[fxTexChrome] != fxOwnerYTApp && g.texOwner[fxTexList] != fxOwnerYTApp {
		return
	}
	g.ytapp.chromeImg = nil
	g.ytapp.chromeKey = ""
	g.ytapp.chromeGen = 0
	g.ytapp.chromeZones = nil
	g.ytapp.stripImg = nil
	g.ytapp.stripKey = [32]byte{}
	g.ytapp.stripGen = 0
	g.ytapp.stripTexW, g.ytapp.stripTexH = 0, 0
	g.ytapp.stripPaintedLo, g.ytapp.stripPaintedHi = 0, 0
	if dev != nil {
		g.releaseOwned(dev, fxTexChrome, fxOwnerYTApp)
		g.releaseOwned(dev, fxTexList, fxOwnerYTApp)
	}
}

// gpuYTAppBlocked checks every overlay/page blocker except s.ytapp != nil itself.
func gpuYTAppBlocked(s scene) bool {
	return s.showVideo || s.redClockFace() || s.callPageUp() || s.ring.any() || s.pin.open ||
		s.setupAsking || s.showVideoAsk || s.portal != nil || s.bt.Pairing || s.qrscan != nil ||
		s.camtest != nil || s.updateActive || s.streaming || s.listening || s.showVolume ||
		s.volSlider.open || s.cue != "" || s.callOverPage() || rainbowHere(s) ||
		s.showNotification || s.showReminder || s.showAnnouncement || s.popup != nil ||
		s.appsPop || s.showWifi || s.announceRecording || s.photoHide != nil ||
		s.showSheet || s.showCamera || s.showAlert || s.showCalendar || s.addonPage != nil
}

func (d *Display) tryGPUYTApp(s scene, now time.Time) (time.Duration, bool) {
	v := s.ytapp
	if v == nil || gpuYTAppBlocked(s) || v.typing || v.optionsOpen || v.profilesOpen || v.loginOpen ||
		v.needsSignIn || v.resolving || (v.tab == ytapp.TabPlaylists && v.openPlaylistID == "") ||
		len(v.items) == 0 {
		d.gpuUI.resetYTApp(d.dev)
		return 0, false
	}
	gen := d.gpuUI.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuUI.scrollOK {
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
	chromeKey := fmt.Sprintf("%s|%s|%s|%s|%s|%t|%s|%s|%s|%t|%t|%t|%s|%t|%t|%t",
		styleKey, v.tab, v.query, v.openPlaylistID, v.openPlaylistTitle, v.signedIn, v.active.ID, v.active.Name, v.active.AvatarURL, avCached,
		v.videoOff, s.muted, s.linkDown, s.addonListening, s.unlitMute, s.micOffSaid())

	st := &d.gpuUI.ytapp
	if st.chromeGen != gen || st.chromeKey != chromeKey || st.chromeImg == nil ||
		d.gpuUI.texOwner[fxTexChrome] != fxOwnerYTApp {
		if st.chromeImg == nil || st.chromeImg.Rect != r.dst.Rect {
			st.chromeImg = image.NewRGBA(r.dst.Rect)
		}
		origDst := r.dst
		origPress := r.press
		r.dst = st.chromeImg
		r.press.on = false
		r.marked = false
		fillCanvas(r.dst, surface(0))
		var cz []ytZone
		viewRect := r.ytDrawChrome(v, &cz)
		r.setPortalPill(image.Rectangle{})
		r.header(s)
		st.chromePortal = r.portalPillAt()
		st.chromeZones = append(st.chromeZones[:0], cz...)
		st.chromeView = viewRect
		st.chromeTop = brightestRGBAFast(st.chromeImg)
		r.dst = origDst
		r.press = origPress

		if err := d.dev.SetFXTexture(fxTexChrome, st.chromeImg, false, 0, 0); err != nil {
			slog.Warn("gpu ui: ytapp chrome upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexChrome, fxOwnerYTApp)
		st.chromeGen = gen
		st.chromeKey = chromeKey
	}

	viewRect := st.chromeView
	sp := r.ytGridMetrics(viewRect, len(v.items), v.loadingMore)
	if sp.rows == 0 || sp.totalH <= 0 || sp.totalH > fxScrollMaxStripH {
		d.gpuUI.resetYTApp(d.dev)
		return 0, false
	}

	skey, scroll, ok := d.prepareYTAppStrip(gen, styleKey, viewRect, sp, v)
	if !ok {
		return 0, false
	}

	// Publish exact hit zones (chrome + visible video cards at current scroll).
	zones := make([]ytZone, 0, len(st.chromeZones)+sp.cols*4)
	zones = append(zones, st.chromeZones...)
	r.ytPublishGridZones(viewRect, v, scroll, &zones)
	r.zmu.Lock()
	r.ytZones = ytAppZones{zones: zones, maxScroll: sp.maxScroll}
	r.zmu.Unlock()

	fromScroll, scrollDur, everyMs, untilMs := d.stepScrollEase(skey, scroll, now)

	contentH := float32(max(sp.totalH, 1))
	thumbH := max(float32(viewRect.Dy())*float32(viewRect.Dy())/contentH, float32(r.s(40)))
	thumbCol := lerp(dim, cream, 0.4)
	params := [][4]float32{
		{float32(viewRect.Min.X), float32(viewRect.Min.Y), float32(viewRect.Max.X), float32(viewRect.Max.Y)},
		{float32(st.stripImg.Rect.Dx()), float32(st.stripImg.Rect.Dy()), float32(sp.maxScroll), float32(r.s(18))},
		{float32(fromScroll), float32(scroll), scrollDur, contentH},
		{0, 0, 0, float32(viewRect.Max.X - r.s(3))},
		{float32(r.s(6)), thumbH, float32(r.s(4)), float32(r.sf(10))},
		{float32(thumbCol.R) / 255, float32(thumbCol.G) / 255, float32(thumbCol.B) / 255, 1},
		{0, 0, 0, 0},
		{0, 0, 0, 0},
	}
	reads := uint32((1 << fxTexChrome) | (1 << fxTexList))
	top := max(st.chromeTop, st.stripTop)
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
	}
	if !d.dev.PresentFX(true, fxProgScroll, params, reads, everyMs, untilMs, top) {
		return 0, false
	}
	r.clearGPUOverlays(st.chromePortal, true)
	r.ytappDrawn.Store(true)
	d.gpuUI.clearCanvasFresh()
	d.clockDrawn = ""
	next := 500 * time.Millisecond
	if d.dev.LiftBusy() {
		next = min(next, fxLiftPace)
	}
	return next, true
}

func hashYTAppItems(styleKey string, view image.Rectangle, sp ytGridSpec, items []ytapp.VideoItem, loadingMore bool) [32]byte {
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
	writeInt(sp.totalH)
	if loadingMore {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	for _, it := range items {
		h.Write([]byte(it.ID))
		h.Write([]byte{0})
		h.Write([]byte(it.Title))
		h.Write([]byte{0})
		h.Write([]byte(it.Channel))
		h.Write([]byte{0})
		h.Write([]byte(it.Meta))
		h.Write([]byte{0})
		h.Write([]byte(it.Duration))
		h.Write([]byte{0})
		h.Write([]byte(it.ThumbURL))
		if ytPics.has(it.ThumbURL, sp.cardW, sp.thumbH, false) {
			h.Write([]byte{1})
		} else {
			h.Write([]byte{0})
		}
		h.Write([]byte{0xff})
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// prepareYTAppStrip keeps t1 at a bucketed height, paints only visible grid rows (+ lookahead)
// onto a transparent premultiplied strip, and partial-uploads newly painted bands on scroll.
func (d *Display) prepareYTAppStrip(gen uint64, styleKey string, view image.Rectangle, sp ytGridSpec, v *ytAppView) ([32]byte, int, bool) {
	r := d.r
	st := &d.gpuUI.ytapp
	skey := hashYTAppItems(styleKey, view, sp, v.items, v.loadingMore)

	canSub := st.stripGen == gen && d.gpuUI.texOwner[fxTexList] == fxOwnerYTApp &&
		st.stripImg != nil && st.stripTexW == view.Dx() && st.stripTexH > 0
	newKey := !canSub || st.stripKey != skey

	var needFullUpload bool
	if newKey {
		prevTexH := 0
		if canSub {
			prevTexH = st.stripTexH
		}
		texH := stripBucketH(sp.totalH, prevTexH)
		stripRect := image.Rect(0, 0, view.Dx(), texH)
		if st.stripImg == nil || st.stripImg.Rect != stripRect {
			st.stripImg = image.NewRGBA(stripRect)
			needFullUpload = true
		} else if !canSub || st.stripTexH != texH {
			needFullUpload = true
		}
		if needFullUpload {
			clear(st.stripImg.Pix)
		}
		st.stripKey = skey
		st.stripTotalH = sp.totalH
		st.stripRowPitch = sp.rowPitch
		st.stripRows = sp.rows
		st.stripMax = sp.maxScroll
		st.stripPaintedLo = 0
		st.stripPaintedHi = 0
		st.stripTop = 0
	}

	scroll := min(max(v.scroll, 0), sp.maxScroll)
	texH := st.stripImg.Rect.Dy()

	paintRows := func(lo, hi int, full bool) bool {
		if lo >= hi && !full {
			return true
		}
		y0 := 0
		y1 := 0
		if lo < hi {
			y0 = lo * sp.rowPitch
			y1 = hi * sp.rowPitch
			if hi == sp.rows && sp.totalH > y1 {
				y1 = sp.totalH
			}
			y1 = min(y1, texH)
			clearStripRows(st.stripImg, y0, y1)
		}
		// paint is carried by the renderer, not a pointer, so the strip is drawn by pointing the
		// renderer's own canvas at it for the band and putting it back after (as gpu_dash_fork.go
		// does); copying paint would copy its zone mutex.
		origDst, origW, origH := r.paint.dst, r.paint.w, r.paint.h
		r.paint.dst = st.stripImg
		r.paint.w = st.stripImg.Rect.Dx()
		r.paint.h = st.stripImg.Rect.Dy()
		defer func() { r.paint.dst, r.paint.w, r.paint.h = origDst, origW, origH }()
		p := &r.paint
		clip := st.stripImg.Rect
		for row := lo; row < hi; row++ {
			ry := row * sp.rowPitch
			for col := 0; col < sp.cols; col++ {
				idx := row*sp.cols + col
				if idx >= len(v.items) {
					break
				}
				x := col * (sp.cardW + sp.gap)
				cr := image.Rect(x, ry, x+sp.cardW, ry+sp.cardH)
				r.ytDrawCardTo(p, cr, clip, sp.thumbH, v.items[idx])
			}
		}

		upY0, upY1 := y0, y1
		if full {
			upY0, upY1 = 0, 0
		}
		if err := d.dev.SetFXTexture(fxTexList, st.stripImg, false, upY0, upY1); err != nil {
			slog.Warn("gpu ui: ytapp strip upload failed", "err", err)
			st.stripKey = [32]byte{}
			st.stripPaintedLo, st.stripPaintedHi = 0, 0
			return false
		}
		d.gpuUI.claimSlot(fxTexList, fxOwnerYTApp)
		st.stripGen = gen
		st.stripTexW, st.stripTexH = st.stripImg.Rect.Dx(), st.stripImg.Rect.Dy()
		if y1 > y0 {
			st.stripTop = max(st.stripTop, brightestRGBARows(st.stripImg, y0, y1))
		}
		return true
	}

	wantLo := max(0, scroll/sp.rowPitch)
	wantHi := min(sp.rows, (scroll+view.Dy()+sp.rowPitch-1)/sp.rowPitch+1)

	if st.stripPaintedLo == st.stripPaintedHi {
		initHi := min(sp.rows, wantHi+1)
		if !paintRows(wantLo, initHi, needFullUpload) {
			return [32]byte{}, 0, false
		}
		st.stripPaintedLo, st.stripPaintedHi = wantLo, initHi
		return skey, scroll, true
	}
	if wantHi > st.stripPaintedHi {
		newHi := min(sp.rows, wantHi+1)
		if !paintRows(st.stripPaintedHi, newHi, false) {
			return [32]byte{}, 0, false
		}
		st.stripPaintedHi = newHi
	}
	if wantLo < st.stripPaintedLo {
		newLo := max(0, wantLo-1)
		if !paintRows(newLo, st.stripPaintedLo, false) {
			return [32]byte{}, 0, false
		}
		st.stripPaintedLo = newLo
	}
	return skey, scroll, true
}
