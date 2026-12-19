//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"log/slog"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/talkback"
)

// Fork-only GPU Live Camera compositor (fxProgCamera, slot 12):
//   - t0 (fxTexChrome): live camera frame (v.Frame), uploaded directly inside home.ReadFrame without
//     CPU draw.Draw, fadeStrip, or text re-blending.
//   - t2 (fxTexOverlay): cached premultiplied camera chrome (top/bottom fade strips, name, clock,
//     countdown, stale chip, captions, action/talk/sound buttons, header pills), rebuilt only once
//     per second or when chrome state changes, and bounded in the shader to the top/bottom bands
//     when no mid-screen caption or action buttons are shown.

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
	gen    uint64
	ovKey  string
	ovImg  *image.RGBA
	ovTop  int
	portal image.Rectangle
	talkAt image.Rectangle
	sndAt  image.Rectangle
}

func (g *gpuUIState) resetCamera(dev interface{ ReleaseFXTexture(uint32) }) {
	c := &g.cam
	if c.ovImg == nil &&
		g.texOwner[fxTexChrome] != fxOwnerCamera &&
		g.texOwner[fxTexOverlay] != fxOwnerCamera {
		return
	}
	c.gen, c.ovKey, c.ovImg = 0, "", nil
	if dev != nil {
		g.releaseOwned(dev, fxTexChrome, fxOwnerCamera)
		g.releaseOwned(dev, fxTexOverlay, fxOwnerCamera)
	}
}

// tryGPUCamera accelerates single-camera live views (the highest-frequency CPU page during camera
// monitoring) by uploading v.Frame directly to t0 and compositing cached premultiplied chrome in t2.
func (d *Display) tryGPUCamera(s scene, now time.Time) (time.Duration, bool) {
	if !s.showCamera || s.camera.Frame == nil || len(s.camera.Grid) > 0 ||
		s.press.on || s.showDrawer || s.showSheet || gpuBaseBlocked(s) {
		d.gpuUI.resetCamera(d.dev)
		return 0, false
	}
	gen := d.gpuUI.ensureCameraProgram(d.dev)
	if gen == 0 {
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
	capSig := ""
	if v.Caption != nil {
		capSig = fmt.Sprintf("%s|%s|%s|%v", v.Caption.Title, v.Caption.Message, v.Caption.Size, v.Caption.UntilTapped)
	}
	btnSig := ""
	for _, b := range s.camButtons {
		btnSig += "|" + b.label
	}
	ovKey := fmt.Sprintf("cam|%s|%s|%v|%v|%v|%d|%v|%v|%s|%v|%s|%v|%v|%s|%s|%d|%v|%s|%v|%v|%dx%d|%v|%s",
		v.Entity, v.Name, s.demo, fade, wordless, leftSec, stale,
		s.talkOffered, s.talk.Entity, s.talk.Phase, s.talk.Error, s.cameraSound, s.cameraSoundLive,
		capSig, btnSig, s.now.Truncate(time.Minute).Unix(),
		s.muted, s.linkDown, s.addonListening, s.unlitMute,
		r.w, r.h, r.faceKey(), screenLang())

	cs := &d.gpuUI.cam
	if cs.gen != gen || cs.ovKey != ovKey || cs.ovImg == nil || cs.ovImg.Rect != r.dst.Rect ||
		d.gpuUI.texOwner[fxTexOverlay] != fxOwnerCamera {
		if cs.ovImg == nil || cs.ovImg.Rect != r.dst.Rect {
			cs.ovImg = image.NewRGBA(r.dst.Rect)
		}
		clear(cs.ovImg.Pix)
		origDst := r.dst
		origPress := r.press
		r.dst = cs.ovImg
		r.press.on = false
		r.skipCameraFrame = true
		r.drawnSound, r.drawnTalk, r.drawnButtons = image.Rectangle{}, image.Rectangle{}, nil
		r.setPortalPill(image.Rectangle{})
		r.cameraView(s, v)
		r.header(s)
		r.publishCameraTaps()
		r.skipCameraFrame = false
		cs.portal = r.portalPillAt()
		cs.ovTop = brightestRGBAFast(cs.ovImg)
		r.dst = origDst
		r.press = origPress

		if err := d.dev.SetFXTexture(fxTexOverlay, cs.ovImg, false, 0, 0); err != nil {
			slog.Warn("gpu ui: camera overlay upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexOverlay, fxOwnerCamera)
		cs.ovKey = ovKey
	} else if s.talkOffered && !s.announceRecording && !s.showAnnouncement &&
		!s.showReminder && !s.showNotification && s.popup == nil {
		// Keep talkback watchdog alive on cached-overlay frames too.
		talkback.Get().Seen(v.Entity)
	}

	// Upload live camera frame directly into t0 inside home.ReadFrame (no CPU blend/draw).
	var fr image.Rectangle
	var upErr error
	home.ReadFrame(func() {
		if v.Frame == nil || v.Frame.Rect.Empty() {
			return
		}
		b := v.Frame.Bounds()
		x := (r.w - b.Dx()) / 2
		y := (r.h - b.Dy()) / 2
		fr = image.Rect(x, y, x+b.Dx(), y+b.Dy())
		upErr = d.dev.SetFXTexture(fxTexChrome, v.Frame, false, 0, 0)
	})
	if upErr != nil || fr.Empty() {
		if upErr != nil {
			slog.Warn("gpu ui: camera frame upload failed", "err", upErr)
		}
		return 0, false
	}
	d.gpuUI.claimSlot(fxTexChrome, fxOwnerCamera)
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
