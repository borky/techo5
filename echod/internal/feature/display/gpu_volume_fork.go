//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"log/slog"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
)

// Fork-only GPU Volume HUD & draggable Volume Slider overlay (fxProgVolume, slot 8):
// Composites a small premultiplied volume card/bar (t2, ~680 KB) directly over canvas_tex with
// GPU-drawn rounded track fill and knob at 60 fps, avoiding a full 4 MB screen redraw on every
// volume step or slider drag.

// fxVolumeShader uniforms:
//
//	p[0] = (ovX0, ovY0, ovX1, ovY1)       -- overlay texture rect in screen pixels
//	p[1] = (trX0, trY0, trX1, trY1)       -- track rect in screen pixels
//	p[2] = (fillRatio, trackRad, knobRad, hasKnob)
//	p[3] = (fillR, fillG, fillB, 1)
//	p[4] = (knobR, knobG, knobB, 1)
const fxVolumeShader = `
float rrectVol(vec2 c, vec4 b, float rad) {
	vec2 hs = (b.zw - b.xy) * 0.5;
	float r = min(rad, min(hs.x, hs.y));
	vec2 q = abs(c - (b.xy + hs)) - (hs - vec2(r));
	return length(max(q, 0.0)) + min(max(q.x, q.y), 0.0) - r;
}

vec3 fx(vec2 c) {
	vec3 col = page(c);
	vec4 ov = p[0];
	if (c.x >= ov.x && c.x < ov.z && c.y >= ov.y && c.y < ov.w) {
		vec2 uv = vec2((c.x - ov.x) / max(ov.z - ov.x, 1.0), (c.y - ov.y) / max(ov.w - ov.y, 1.0));
		vec4 fg = texture2D(t2, uv);
		col = clamp(fg.rgb + col * (1.0 - fg.a), 0.0, 1.0);
	}
	vec4 tr = p[1];
	float ratio = clamp(p[2].x, 0.0, 1.0);
	float fillX = tr.x + (tr.z - tr.x) * ratio;
	if (ratio > 0.001 && c.x >= tr.x - 1.0 && c.x <= fillX + 1.0 && c.y >= tr.y - 1.0 && c.y <= tr.w + 1.0) {
		vec4 fb = vec4(tr.x, tr.y, fillX, tr.w);
		float d = rrectVol(c, fb, p[2].y);
		float cov = clamp(0.5 - d, 0.0, 1.0);
		col = mix(col, p[3].rgb, cov);
	}
	if (p[2].w >= 0.5) {
		vec2 kc = vec2(fillX, (tr.y + tr.w) * 0.5);
		float d = length(c - kc) - p[2].z;
		float cov = clamp(0.5 - d, 0.0, 1.0);
		col = mix(col, p[4].rgb, cov);
	}
	return col;
}
`

type gpuVolumeState struct {
	gen  uint64
	key  string
	rect image.Rectangle
	top  int
}

func (g *gpuUIState) resetVolume(dev interface{ ReleaseFXTexture(uint32) }) {
	v := &g.volume
	if v.gen == 0 && v.key == "" && g.texOwner[fxTexOverlay] != fxOwnerVolume {
		return
	}
	v.rect, v.key, v.gen = image.Rectangle{}, "", 0
	if dev != nil {
		g.releaseOwned(dev, fxTexOverlay, fxOwnerVolume)
	}
}

func (d *Display) tryGPUVolume(s scene, now time.Time) (time.Duration, bool) {
	if !s.showVolume && !s.volSlider.open {
		d.gpuUI.resetVolume(d.dev)
		return 0, false
	}
	// Defer plain showVolume on Mode B scrolling pages so scrolling continues at 60 fps underneath
	// the volume bar instead of freezing on the last CPU canvas.
	if !s.volSlider.open && (s.showSheet || s.showDrawer || s.ytapp != nil ||
		(s.showDash && s.dashMode == config.DashboardDrawn)) {
		return 0, false
	}
	// Require a fresh clean canvas_tex from the current second (so the clock/timers/music behind
	// the volume HUD never freeze past 1 s), and defer to moving pages or an active drawer slide.
	if s.showVideo || s.redClockFace() || s.callPageUp() || s.ring.any() || s.pin.open ||
		s.setupAsking || s.showVideoAsk || s.portal != nil || s.bt.Pairing || s.qrscan != nil ||
		s.camtest != nil || s.updateActive || s.streaming || s.listening || s.cue != "" ||
		s.callOverPage() || rainbowHere(s) || s.showNotification || s.showReminder ||
		s.showAnnouncement || s.popup != nil || s.appsPop || s.showWifi || s.announceRecording ||
		s.photoHide != nil || !d.gpuUI.drawerSlideStart.IsZero() || gpuCueMovingPage(s, d.r, now) {
		return 0, false
	}
	gen := d.gpuUI.ensureVolumeProgram(d.dev)
	if gen == 0 || !d.gpuUI.isCanvasFresh(gen, d.dev.CanvasSeq()) || s.now.Unix() != d.gpuUI.canvasFreshSec {
		return 0, false
	}

	r := d.r
	r.useFont()
	vs := &d.gpuUI.volume

	var ovRect, trackRect image.Rectangle
	var ratio, trackRad, knobRad, hasKnob float32
	var fillCol, knobCol color.RGBA
	var key string

	if s.volSlider.open {
		t := s.volSlider.target
		panel, track := r.volumeSliderRects(s.strip)
		ovRect = panel.Inset(-r.s(4)).Intersect(r.dst.Rect)
		trackRect = track
		ratio = float32(min(max(t.level, 0), 1))
		trackRad = float32(track.Dy()) * 0.5
		knobRad = float32(r.s(18))
		hasKnob = 1

		card, edge, rail, lit, knob, ink, accent := shift(walnut, 6), ember, ember, amber, cream, cream, amber
		if s.modernMusic {
			card, rail = color.RGBA{24, 31, 40, 255}, color.RGBA{44, 56, 70, 255}
			edge, ink = rail, color.RGBA{242, 246, 250, 255}
			lit, accent, knob = color.RGBA{163, 226, 211, 255}, color.RGBA{163, 226, 211, 255}, ink
		}
		fillCol, knobCol = lit, knob
		pctNum := int(t.level*100 + 0.5)
		key = fmt.Sprintf("vsl|%v|%v|%v|%v|%s|%d|%v|%v|%v|%dx%d|%v|%s",
			s.strip, s.modernMusic, t.muted, t.followed, t.name, pctNum, card, ink, accent, r.w, r.h, r.faceKey(), screenLang())

		if vs.gen != gen || vs.key != key || vs.rect != ovRect ||
			d.gpuUI.texOwner[fxTexOverlay] != fxOwnerVolume {
			err := d.gpuUI.paintOwnedSurface(d.dev, fxTexOverlay, fxOwnerVolume, ovRect.Dx(), ovRect.Dy(), ovRect, true, true, func(dst *image.RGBA) (int, int, bool) {
				clear(dst.Pix)
				origDst := r.dst
				origPress := r.press
				r.dst = dst
				r.press.on = false

				rad := float64(r.s(16))
				r.card(panel, rad, card)
				r.roundStroke(panel, r.cardRadius(panel, rad), 2, edge)
				icon := "volume-high"
				if t.muted {
					icon = "volume-off"
				}
				head := image.Rect(track.Min.X, panel.Min.Y+r.s(12), track.Min.X+r.s(36), panel.Min.Y+r.s(48))
				r.mdiIconIn(icon, head, 32, accent)
				name := tr("volume")
				if t.followed {
					name = t.name
				}
				pct := fmt.Sprintf("%d%%", pctNum)
				x := head.Max.X + r.s(12)
				room := track.Max.X - r.width(r.body, pct) - r.s(24) - x
				base := head.Min.Y + head.Dy()/2 + r.s(12)
				r.text(r.body, r.clipTo(r.body, name, room), x, base, ink)
				r.text(r.body, pct, track.Max.X-r.width(r.body, pct), base, ink)
				r.roundFill(track, float64(track.Dy())/2, rail, rail)

				vs.top = brightestRGBAFast(dst)
				r.dst = origDst
				r.press = origPress
				return 0, 0, true
			})
			if err != nil {
				slog.Warn("gpu ui: volume slider upload failed", "err", err)
				return 0, false
			}
			vs.gen = gen
			vs.key = key
			vs.rect = ovRect
		}
	} else {
		topY := r.h - r.s(volumeBarH)
		ovRect = image.Rect(0, topY, r.w, r.h)
		full := r.w - 2*r.margin
		y0, thick := topY+r.s(56), r.s(14)
		trackRect = image.Rect(r.margin, y0, r.margin+full, y0+thick)
		of := s.volumeOf
		if of <= 0 {
			of = media.VolumeSteps
		}
		vol := min(max(s.volume, 0), of)
		ratio = float32(vol) / float32(of)
		trackRad = 0
		hasKnob = 0
		fillCol, knobCol = amber, cream
		pctNum := vol * 100 / of
		key = fmt.Sprintf("vbar|%d|%v|%v|%v|%v|%dx%d|%v|%s",
			pctNum, walnut, ember, dim, cream, r.w, r.h, r.faceKey(), screenLang())

		if vs.gen != gen || vs.key != key || vs.rect != ovRect ||
			d.gpuUI.texOwner[fxTexOverlay] != fxOwnerVolume {
			err := d.gpuUI.paintOwnedSurface(d.dev, fxTexOverlay, fxOwnerVolume, ovRect.Dx(), ovRect.Dy(), ovRect, false, true, func(dst *image.RGBA) (int, int, bool) {
				origDst := r.dst
				r.dst = dst
				draw.Draw(r.dst, ovRect, image.NewUniform(walnut), image.Point{}, draw.Src)
				r.text(r.small, tr("volume"), r.margin, topY+r.s(38), dim)
				draw.Draw(r.dst, trackRect, image.NewUniform(ember), image.Point{}, draw.Src)
				pct := fmt.Sprintf("%d%%", pctNum)
				r.text(r.small, pct, r.w-r.margin-r.width(r.small, pct), topY+r.s(38), cream)
				vs.top = brightestRGBAFast(dst)
				r.dst = origDst
				return 0, 0, true
			})
			if err != nil {
				slog.Warn("gpu ui: volume bar upload failed", "err", err)
				return 0, false
			}
			vs.gen = gen
			vs.key = key
			vs.rect = ovRect
		}
	}

	params := [][4]float32{
		{float32(ovRect.Min.X), float32(ovRect.Min.Y), float32(ovRect.Max.X), float32(ovRect.Max.Y)},
		{float32(trackRect.Min.X), float32(trackRect.Min.Y), float32(trackRect.Max.X), float32(trackRect.Max.Y)},
		{ratio, trackRad, knobRad, hasKnob},
		{float32(fillCol.R) / 255, float32(fillCol.G) / 255, float32(fillCol.B) / 255, 1},
		{float32(knobCol.R) / 255, float32(knobCol.G) / 255, float32(knobCol.B) / 255, 1},
	}
	top := max(vs.top, int(max(fillCol.R, max(fillCol.G, fillCol.B))), 224)
	if !d.dev.PresentFX(true, fxProgVolume, params, 1<<fxTexOverlay, 0, 0, top) {
		return 0, false
	}
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return activeFrame, true
}
