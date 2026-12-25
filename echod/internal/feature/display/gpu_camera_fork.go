//go:build !dot && !spot

package display

import (
	"errors"
	"fmt"
	"image"
	"log/slog"
	"syscall"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/talkback"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only GPU Live Camera compositor:
//   1. Zero-copy GPU NV12 live stream path (when v.NV12 != nil): presents ffmpeg's persistent
//      shared NV12 memfd slots directly via PresentMM21Slot (1.5 bytes/px, zero CPU YUV->RGBA,
//      zero pixel copies) with cached premultiplied chrome in canvas_tex (SkipOverlay=true when
//      ovKey is unchanged so 0 KB of overlay uploads between 1 s countdown ticks).
//   2. Warm-memfd RGBA path (fxProgCamera, slot 12, for snapshots / Reolink / local camera):
//      - Tracks v.FrameSeq + v.View so unchanged frames (countdown ticks, 250 ms wakes, lift_busy
//        ramps) skip both home.ReadFrame copy and GPU upload (0 KB uploaded!).
//      - Copies directly into the warm (punchAfter=false) fxTexChrome memfd with zero intermediate
//        Go heap staging copy and zero per-frame kernel page faults; resetCamera frees the memfd
//        immediately on exit.

// fxCameraShader uniforms:
//
//	p[0] = (fx0, fy0, fx1, fy1)    -- centered camera frame rect in canvas coords
//	p[1] = (bgR, bgG, bgB, hasOv)  -- walnut ground + whether t2 overlay is bound
//	p[2] = (ovTopY, ovBotY, 0, 0)  -- sample t2 only when c.y < ovTopY || c.y >= ovBotY
const fxCameraShader = `
vec3 fx(vec2 c) {
	vec4 fr = p[0];
	vec3 col = p[1].rgb;
	if (c.x >= fr.x && c.x < fr.z && c.y >= fr.y && c.y < fr.w) {
		col = texture2D(t0, vec2((c.x - fr.x) / (fr.z - fr.x), (c.y - fr.y) / (fr.w - fr.y))).rgb;
	}
	if (p[1].w >= 0.5 && (c.y < p[2].x || c.y >= p[2].y)) {
		vec4 ov = texture2D(t2, c / csize);
		if (ov.a > 0.001) {
			col = clamp(ov.rgb + col * (1.0 - ov.a), 0.0, 1.0);
		}
	}
	return col;
}
`

type gpuCameraState struct {
	gen       uint64
	ovKey     string
	ovTop     int
	portal    image.Rectangle
	talkAt    image.Rectangle
	sndAt     image.Rectangle
	frameView uint64
	frameSeq  uint64
	frameRect image.Rectangle

	// NV12 zero-copy slot & cached overlay state
	nv12Active    bool
	nv12OverGen   uint64
	nv12OverKey   string
	nv12CanvasSeq uint64
	nv12Stage     []byte
	slotGPU       uint64
	slotGen       [gpu.MaxVideoSlots]uint32
	slotSize      [gpu.MaxVideoSlots]int
}

func (c *gpuCameraState) unregisterSlots(dev any) {
	unreg, ok := dev.(interface{ UnregisterVideoSlot(uint32) })
	for idx := uint32(0); idx < gpu.MaxVideoSlots; idx++ {
		if c.slotGen[idx] != 0 {
			if ok && unreg != nil {
				unreg.UnregisterVideoSlot(idx)
			}
			c.slotGen[idx], c.slotSize[idx] = 0, 0
		}
	}
	c.slotGPU = 0
}

func (g *gpuUIState) resetCamera(dev interface{ ReleaseFXTexture(uint32) }) {
	c := &g.cam
	if c.gen == 0 && c.ovKey == "" && !c.nv12Active && c.nv12OverKey == "" &&
		c.nv12Stage == nil && c.frameSeq == 0 && c.slotGPU == 0 &&
		g.texOwner[fxTexChrome] != fxOwnerCamera &&
		g.texOwner[fxTexOverlay] != fxOwnerCamera {
		return
	}
	c.unregisterSlots(dev)
	c.gen, c.ovKey = 0, ""
	c.frameView, c.frameSeq, c.frameRect = 0, 0, image.Rectangle{}
	c.nv12Active, c.nv12OverGen, c.nv12OverKey, c.nv12CanvasSeq, c.nv12Stage = false, 0, "", 0, nil
	if dev != nil {
		g.releaseOwned(dev, fxTexChrome, fxOwnerCamera)
		g.releaseOwned(dev, fxTexOverlay, fxOwnerCamera)
	}
}

func cameraOverlayKey(s scene, r *renderer, v home.CameraView, fade, wordless, stale bool, leftSec int64) string {
	capSig := ""
	if v.Caption != nil {
		capSig = fmt.Sprintf("%s|%s|%s|%v", v.Caption.Title, v.Caption.Message, v.Caption.Size, v.Caption.UntilTapped)
	}
	btnSig := ""
	for _, b := range s.camButtons {
		btnSig += fmt.Sprintf("|%s:%v:%v", b.label, b.armed, b.failed)
	}
	return fmt.Sprintf("cam|%s|%s|%s|%s|%v|%v|%v|%v|%d|%v|%v|%s|%v|%s|%v|%v|%s|%s|%d|%v|%v|%s|%v|%v|%dx%d|%v|%s",
		v.Entity, v.Name, v.Addon, v.AddonName, s.demo, fade, cameraStripShade(fade), wordless, leftSec, stale,
		s.talkOffered, talkLabel(s.talk, v.Entity), s.talk.Phase, s.talk.Error, s.cameraSound, s.cameraSoundLive,
		capSig, btnSig, s.now.Truncate(time.Minute).Unix(),
		s.muted, s.micOffSaid(), s.linkDown, s.addonListening, s.unlitMute,
		r.w, r.h, r.faceKey(), screenLang())
}

// tryGPUCameraNV12 presents a live NV12 camera stream frame directly via PresentMM21Slot (zero
// CPU frame copies) with cached premultiplied chrome in canvas_tex (VideoSkipOverlay when unchanged).
func (d *Display) tryGPUCameraNV12(s scene, v home.CameraView, ovKey string) (time.Duration, bool) {
	gen := d.dev.GPUFXGen()
	if gen == 0 {
		return 0, false
	}
	r := d.r
	cs := &d.gpuUI.cam

	caps := d.dev.GPUCaps()
	fr := v.NV12
	if fr == nil || fr.BufW <= 0 || fr.BufH <= 0 || fr.CropW <= 0 || fr.CropH <= 0 {
		return 0, false
	}
	var staged []byte
	stageNV12 := func() bool {
		need := fr.BufW * fr.BufH * 3 / 2
		ok := fr.ReadPix(func(pix []byte) {
			if len(pix) < need {
				return
			}
			if len(cs.nv12Stage) != need {
				cs.nv12Stage = make([]byte, need)
			}
			copy(cs.nv12Stage, pix[:need])
			staged = cs.nv12Stage
		})
		return ok && len(staged) == need
	}
	// holdStale keeps the currently displayed live NV12 presentation for one short tick when a
	// stale descriptor loses its TryRLock lease mid-ring-wrap (avoiding a 1-frame blank CPU flash),
	// ONLY when overlays/privacy state are unchanged so privacy indicators are never delayed.
	holdStale := func() (time.Duration, bool) {
		if cs.nv12Active && cs.nv12OverGen == gen && cs.nv12OverKey == ovKey && cs.nv12CanvasSeq == d.dev.CanvasSeq() {
			return 16 * time.Millisecond, true
		}
		return 0, false
	}
	if !caps.HasVideoSlots() || !fr.HasSlot() {
		if !stageNV12() {
			return holdStale()
		}
	}

	// Free any previous RGBA camera textures once NV12 streaming takes over.
	if d.gpuUI.texOwner[fxTexChrome] == fxOwnerCamera || d.gpuUI.texOwner[fxTexOverlay] == fxOwnerCamera {
		d.gpuUI.releaseOwned(d.dev, fxTexChrome, fxOwnerCamera)
		d.gpuUI.releaseOwned(d.dev, fxTexOverlay, fxOwnerCamera)
		cs.ovKey, cs.frameSeq, cs.frameView = "", 0, 0
	}

	dw := min(max(fr.DispW, 1), r.w)
	dh := min(max(fr.DispH, 1), r.h)
	x := (r.w - dw) / 2
	y := (r.h - dh) / 2
	dstRect := image.Rect(x, y, x+dw, y+dh)
	over := image.Rect(0, 0, r.w, r.h)

	needOver := cs.nv12OverGen != gen || cs.nv12OverKey != ovKey ||
		cs.nv12CanvasSeq != d.dev.CanvasSeq() || !caps.VideoSkipOverlay()
	if needOver {
		clear(r.dst.Pix)
		origPress := r.press
		r.press.on = false
		r.skipCameraFrame = true
		r.drawnSound, r.drawnTalk, r.drawnButtons = image.Rectangle{}, image.Rectangle{}, nil
		r.setPortalPill(image.Rectangle{})
		r.cameraView(s, v)
		r.header(s)
		r.publishCameraTaps()
		r.skipCameraFrame = false
		cs.portal = r.portalPillAt()
		r.press = origPress
	} else if s.talkOffered && !s.announceRecording && !s.showAnnouncement &&
		!s.showReminder && !s.showNotification && s.popup == nil {
		talkback.Get().Seen(v.Entity)
	}

	mm := gpu.MM21{
		BufW:        fr.BufW,
		BufH:        fr.BufH,
		Crop:        image.Rect(0, 0, fr.CropW, fr.CropH),
		Dst:         dstRect,
		BT709:       fr.BT709,
		FullRange:   fr.FullRange,
		Linear:      true,
		SkipOverlay: !needOver && caps.VideoSkipOverlay(),
	}

	var err error
	presentedBySlot := false
	if caps.HasVideoSlots() {
		slotOK, serr := fr.WithSlot(func(slotIdx, slotGen uint32, slotSize int, dupFD func() (int, bool)) error {
			if dupFD == nil || slotGen == 0 || slotIdx >= caps.VideoSlots {
				return nil
			}
			if cs.slotGPU != gen {
				cs.slotGPU = gen
				cs.slotGen = [gpu.MaxVideoSlots]uint32{}
				cs.slotSize = [gpu.MaxVideoSlots]int{}
			}
			registerSlot := func() bool {
				fd, ok := dupFD()
				if !ok {
					return false
				}
				defer syscall.Close(fd)
				if rerr := d.dev.RegisterVideoSlot(slotIdx, fd, slotSize, slotGen, false); rerr != nil {
					return false
				}
				cs.slotGen[slotIdx], cs.slotSize[slotIdx] = slotGen, slotSize
				return true
			}
			needReg := cs.slotGen[slotIdx] != slotGen || cs.slotSize[slotIdx] != slotSize
			if needReg && registerSlot() {
				needReg = false
			}
			if needReg {
				return nil
			}
			perr := d.dev.PresentMM21Slot(slotIdx, slotGen, mm, over, false)
			if errors.Is(perr, syscall.ESTALE) && registerSlot() {
				perr = d.dev.PresentMM21Slot(slotIdx, slotGen, mm, over, false)
			}
			if perr == nil {
				presentedBySlot = true
				return nil
			}
			if errors.Is(perr, syscall.ESTALE) || errors.Is(perr, syscall.ENOSYS) {
				cs.slotGen[slotIdx], cs.slotSize[slotIdx] = 0, 0
				return nil
			}
			return perr
		})
		if slotOK {
			err = serr
		}
	}
	if !presentedBySlot && err == nil {
		if len(staged) == 0 && !stageNV12() {
			return holdStale()
		}
		err = d.dev.PresentMM21(staged, mm, over)
	}
	if err != nil {
		cs.nv12OverGen = 0
		slog.Warn("gpu ui: nv12 camera present failed", "err", err)
		return 0, false
	}
	cs.nv12Active = true
	cs.nv12OverGen = gen
	cs.nv12OverKey = ovKey
	cs.nv12CanvasSeq = d.dev.CanvasSeq()
	r.clearGPUOverlays(cs.portal, true)
	d.gpuUI.clearCanvasFresh()
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return 250 * time.Millisecond, true
}

// tryGPUCamera accelerates single-camera live views on GPU: zero-copy NV12 via PresentMM21Slot
// for live RTSP/HLS streams, or warm direct-paint RGBA with FrameSeq dedup for snapshots/local.
func (d *Display) tryGPUCamera(s scene, now time.Time) (time.Duration, bool) {
	if !s.showCamera || (s.camera.Frame == nil && s.camera.NV12 == nil) || len(s.camera.Grid) > 0 ||
		s.press.on || s.showDrawer || s.showSheet || gpuBaseBlocked(s) {
		d.gpuUI.resetCamera(d.dev)
		return 0, false
	}

	r := d.r
	r.useFont()
	v := s.camera
	fade := cameraBandsFade()
	wordless := v.Caption != nil && v.Caption.Wordless()
	stale := cameraStale(v)
	talking := s.talk.Entity == v.Entity && s.talk.Phase != talkback.Idle
	untilTapped := v.Caption != nil && v.Caption.UntilTapped
	leftSec := int64(0)
	if !untilTapped && !talking {
		left := time.Until(v.Until).Round(time.Second)
		if left > 0 && left < 24*time.Hour {
			leftSec = int64(left / time.Second)
		}
	}
	ovKey := cameraOverlayKey(s, r, v, fade, wordless, stale, leftSec)

	if v.NV12 != nil {
		if wait, ok := d.tryGPUCameraNV12(s, v, ovKey); ok {
			return wait, true
		}
		if v.Frame == nil {
			return 0, false
		}
	}

	gen := d.gpuUI.ensureCameraProgram(d.dev)
	if gen == 0 {
		return 0, false
	}
	cs := &d.gpuUI.cam
	if cs.nv12Active {
		cs.unregisterSlots(d.dev)
		cs.nv12Active, cs.nv12OverGen, cs.nv12OverKey, cs.nv12CanvasSeq, cs.nv12Stage = false, 0, "", 0, nil
	}

	if cs.gen != gen || cs.ovKey != ovKey || d.gpuUI.texOwner[fxTexOverlay] != fxOwnerCamera {
		err := d.gpuUI.paintOwnedSurface(d.dev, fxTexOverlay, fxOwnerCamera, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.skipCameraFrame = true
			r.drawnSound, r.drawnTalk, r.drawnButtons = image.Rectangle{}, image.Rectangle{}, nil
			r.setPortalPill(image.Rectangle{})
			r.cameraView(s, v)
			r.header(s)
			r.publishCameraTaps()
			r.skipCameraFrame = false
			cs.portal = r.portalPillAt()
			cs.ovTop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: camera overlay upload failed", "err", err)
			return 0, false
		}
		cs.ovKey = ovKey
	} else if s.talkOffered && !s.announceRecording && !s.showAnnouncement &&
		!s.showReminder && !s.showNotification && s.popup == nil {
		// Keep talkback watchdog alive on cached-overlay frames too.
		talkback.Get().Seen(v.Entity)
	}

	// Skip copying and uploading v.Frame completely when no new frame has arrived since the last
	// upload (countdown ticks, 250 ms wakes, lift_busy ramps).
	fr := cs.frameRect
	frameUnchanged := v.FrameSeq != 0 && cs.gen == gen &&
		cs.frameView == v.View && cs.frameSeq == v.FrameSeq &&
		d.gpuUI.texOwner[fxTexChrome] == fxOwnerCamera && !fr.Empty()
	if !frameUnchanged {
		var fw, fh int
		home.ReadFrame(func() {
			if v.Frame == nil || v.Frame.Rect.Empty() {
				return
			}
			b := v.Frame.Bounds()
			fw, fh = b.Dx(), b.Dy()
		})
		if fw <= 0 || fh <= 0 {
			return 0, false
		}
		x := (r.w - fw) / 2
		y := (r.h - fh) / 2
		fr = image.Rect(x, y, x+fw, y+fh)

		// Copy straight from home.ReadFrame into the warm (punchAfter=false) shared memfd BEFORE
		// PaintFXSurface sends IPC: single copy, zero kernel page faults per frame, and frameMu
		// is never held across IPC. resetCamera releases fxTexChrome on exit.
		var copied bool
		upErr := d.gpuUI.paintOwnedSurface(d.dev, fxTexChrome, fxOwnerCamera, fw, fh, image.Rect(0, 0, fw, fh), false, false, func(dst *image.RGBA) (int, int, bool) {
			home.ReadFrame(func() {
				if v.Frame == nil || v.Frame.Rect.Empty() {
					return
				}
				b := v.Frame.Bounds()
				if b.Dx() != fw || b.Dy() != fh {
					return
				}
				rowBytes := fw * 4
				if v.Frame.Stride == rowBytes && dst.Stride == rowBytes {
					copy(dst.Pix, v.Frame.Pix[:fh*rowBytes])
				} else {
					for row := 0; row < fh; row++ {
						srcOff := row * v.Frame.Stride
						dstOff := row * dst.Stride
						copy(dst.Pix[dstOff:dstOff+rowBytes], v.Frame.Pix[srcOff:srcOff+rowBytes])
					}
				}
				copied = true
			})
			return 0, 0, copied
		})
		if upErr != nil {
			slog.Warn("gpu ui: camera frame upload failed", "err", upErr)
			return 0, false
		}
		if !copied {
			return 0, false
		}
		cs.frameView = v.View
		cs.frameSeq = v.FrameSeq
		cs.frameRect = fr
	}
	cs.gen = gen

	ovTopY := float32(r.s(118))
	if stale {
		ovTopY = float32(r.s(164))
	}
	ovBotY := float32(r.h - max(r.cameraStrip(), r.s(116)))
	if (v.Caption != nil && !wordless) || len(s.camButtons) > 0 {
		// Mid-screen caption or action buttons above strip: composite full overlay.
		ovTopY = float32(r.h)
		ovBotY = 0
	}

	params := [][4]float32{
		{float32(fr.Min.X), float32(fr.Min.Y), float32(fr.Max.X), float32(fr.Max.Y)},
		{float32(walnut.R) / 255, float32(walnut.G) / 255, float32(walnut.B) / 255, 1},
		{ovTopY, ovBotY, 0, 0},
	}
	reads := uint32((1 << fxTexChrome) | (1 << fxTexOverlay))
	if !d.dev.PresentFX(true, fxProgCamera, params, reads, 0, 0, max(cs.ovTop, 232)) {
		return 0, false
	}
	r.clearGPUOverlays(cs.portal, true)
	d.gpuUI.clearCanvasFresh()
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	if stillOnly(v) {
		return time.Until(time.Now().Truncate(idleFrame).Add(idleFrame)), true
	}
	return 250 * time.Millisecond, true
}
