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
	gen    uint64
	key    string
	rect   image.Rectangle
	top    int
	texH   int
	atlas  *gpuGlyphAtlas
	atlasY int
	baseY  int
}

func (g *gpuUIState) resetVolume(dev interface{ ReleaseFXTexture(uint32) }) {
	v := &g.volume
	if v.gen == 0 && v.key == "" &&
		g.texOwner[fxTexOverlay] != fxOwnerVolume &&
		g.texOwner[fxSlotDrawer] != fxOwnerVolume {
		return
	}
	v.rect, v.key, v.gen, v.texH, v.atlas, v.atlasY, v.baseY = image.Rectangle{}, "", 0, 0, nil, 0, 0
	if dev != nil {
		g.releaseOwned(dev, fxTexOverlay, fxOwnerVolume)
		g.releaseOwned(dev, fxSlotDrawer, fxOwnerVolume)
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
	// Defer to full-screen blocking modals/overlays or non-compatible pages.
	if s.showVideo || s.redClockFace() || s.callPageUp() || s.ring.any() || s.pin.open ||
		s.setupAsking || s.showVideoAsk || s.portal != nil || s.bt.Pairing || s.qrscan != nil ||
		s.camtest != nil || s.updateActive || s.streaming || s.listening || s.cue != "" ||
		s.callOverPage() || rainbowHere(s) || s.showNotification || s.showReminder ||
		s.showAnnouncement || s.popup != nil || s.appsPop || s.showWifi || s.announceRecording ||
		s.photoHide != nil || s.showCamera || s.showAlert || !d.gpuUI.drawerSlideStart.IsZero() {
		return 0, false
	}
	// Draggable volume slider: use the Unified Layer Runtime (t4 static card + embedded GPU glyph
	// atlas + Set 2 SDF fill/knob) so it runs at 60 fps with ZERO t4 repaints over BOTH live GPU
	// pages (Local Dashboard, Drawn Dashboard, YouTube, Calendar, Deck, etc.) AND fresh CPU pages!
	if s.volSlider.open {
		if next, ok := d.tryGPUVolumeSliderLayer(s, now); ok {
			return next, true
		}
	}
	if gpuCueMovingPage(s, d.r, now) {
		return 0, false
	}
	gen := d.gpuUI.ensureVolumeProgram(d.dev)
	if gen == 0 || !d.gpuUI.isCanvasFresh(gen, d.dev.CanvasSeq()) || !d.gpuUI.canvasHeaderMatch(s) || s.now.Unix() != d.gpuUI.canvasFreshSec {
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

// gpuExpectedLiveSource returns the GPU page snapshot source that matches what s is currently
// showing, preventing a stale lastLive snapshot from covering a different page or changed track.
func (d *Display) gpuExpectedLiveSource(s scene) string {
	switch {
	case s.showSheet || s.showDrawer || s.showCamera || s.showAlert || s.addonPage != nil ||
		s.custom.name != "" || s.showCast || s.showRadar || s.showWeather || s.eq != nil:
		return ""
	case s.ytapp != nil:
		return "ytapp"
	case s.showDash && s.dashMode == config.DashboardDrawn:
		if s.drawn.Local != nil {
			return "board"
		}
		return "dash"
	case s.showCalendar:
		return "calendar"
	case s.showDeck:
		return "deck"
	case s.nowPlaying && !s.musicSeek.shown && len(s.timers) == 0:
		if d.gpuUI.pages.kind == "nowplaying" && d.gpuUI.pages.keyNoPress == nowPlayingPageKey(s, d.r, false) {
			return "nowplaying"
		}
		return ""
	default:
		return ""
	}
}

// tryGPUVolumeSliderLayer renders the draggable volume slider via the Unified Layer Runtime:
//   - Base: matching live GPU page snapshot in t3 (board/dash/ytapp/calendar/deck/nowplaying), OR
//     clean CPU canvas_tex (preserved across consecutive drag frames via keepCanvasFresh!).
//   - Set 0 (fxProgQuadT4): static volume card + embedded GPU glyph atlas rendering live "74%"
//     with ZERO CPU repaints per %!
//   - Set 2 (fxProgQuadSDF): live rounded fill bar + circular thumb at 60 fps!
//   - Set 3 (Mode B): header/timers/privacy overlays.
func (d *Display) tryGPUVolumeSliderLayer(s scene, now time.Time) (time.Duration, bool) {
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()

	var baseMode float32
	var baseReads uint32
	baseTop := 0
	wantSrc := d.gpuExpectedLiveSource(s)
	if wantSrc != "" && d.gpuUI.lastLive.source == wantSrc && d.gpuUI.lastLive.gen == gen {
		if _, ok := d.snapshotLivePageToT3(gen, wantSrc); ok {
			baseMode = fxBaseModeT3
			baseReads = 1 << fxSlotFrozen
			baseTop = d.gpuUI.freeze.top
		}
	}
	if baseReads == 0 {
		sameFreshWindow := s.now.Unix() == d.gpuUI.canvasFreshSec ||
			(len(s.timers) == 0 && s.now.Truncate(time.Minute).Equal(time.Unix(d.gpuUI.canvasFreshSec, 0).Truncate(time.Minute)))
		if d.gpuUI.isCanvasCleanPage(gen, d.dev.CanvasSeq()) && d.gpuUI.canvasHeaderMatch(s) && sameFreshWindow && !gpuCueMovingPage(s, r, now) {
			baseMode = fxBaseModeCanvas
			baseReads = 0
		} else {
			return 0, false
		}
	}
	if baseReads != 0 {
		defer d.gpuUI.pinSlots(baseReads)()
	}

	t := s.volSlider.target
	panel, track := r.volumeSliderRects(s.strip)
	ovRect := panel.Inset(-r.s(4)).Intersect(r.dst.Rect)
	if ovRect.Empty() {
		return 0, false
	}
	ratio := min(max(t.level, 0), 1)
	card, edge, rail, lit, knob, ink, accent := shift(walnut, 6), ember, ember, amber, cream, cream, amber
	if s.modernMusic {
		card, rail = color.RGBA{24, 31, 40, 255}, color.RGBA{44, 56, 70, 255}
		edge, ink = rail, color.RGBA{242, 246, 250, 255}
		lit, accent, knob = color.RGBA{163, 226, 211, 255}, color.RGBA{163, 226, 211, 255}, ink
	}
	// Note: pctNum is intentionally excluded from key so dragging across 0..100% triggers ZERO t4 repaints!
	key := fmt.Sprintf("vsll|%v|%v|%v|%v|%s|%v|%v|%v|%dx%d|%v|%s",
		s.strip, s.modernMusic, t.muted, t.followed, t.name, card, ink, accent, r.w, r.h, r.faceKey(), screenLang())

	vs := &d.gpuUI.volume
	ovW, ovH := ovRect.Dx(), ovRect.Dy()
	if vs.gen != gen || vs.key != key || vs.rect != ovRect || d.gpuUI.texOwner[fxSlotDrawer] != fxOwnerVolume {
		atlas := buildGPUGlyphAtlas(r.body, ink, ovW, "0123456789%")
		atlasH := 0
		if atlas != nil {
			atlasH = atlas.texH
		}
		t4H := ovH + atlasH
		dstRect := image.Rect(ovRect.Min.X, ovRect.Min.Y, ovRect.Max.X, ovRect.Min.Y+t4H)
		var baseY int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotDrawer, fxOwnerVolume, ovW, t4H, dstRect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst := r.dst
			origPress := r.press
			r.dst = dst.SubImage(ovRect).(*image.RGBA)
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
			x := head.Max.X + r.s(12)
			room := track.Max.X - r.width(r.body, "100%") - r.s(24) - x
			baseY = head.Min.Y + head.Dy()/2 + r.s(12)
			r.text(r.body, r.clipTo(r.body, name, room), x, baseY, ink)
			r.roundFill(track, float64(track.Dy())/2, rail, rail)
			vs.top = brightestRGBAFast(r.dst)
			if atlas != nil {
				atlas.paintInto(dst, ovH)
			}
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: volume slider layer upload failed", "err", err)
			return 0, false
		}
		vs.gen, vs.key, vs.rect, vs.texH = gen, key, ovRect, t4H
		vs.atlas, vs.atlasY, vs.baseY = atlas, ovH, baseY
	}
	if baseReads != 0 && d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		return 0, false
	}

	pctNum := int(ratio*100 + 0.5)
	pctStr := fmt.Sprintf("%d%%", pctNum)
	set0Quads := make([][12]float32, 0, 6)
	set0Quads = append(set0Quads, [12]float32{
		float32(ovRect.Min.X), float32(ovRect.Min.Y), float32(ovRect.Max.X), float32(ovRect.Max.Y),
		0, 0, float32(ovW), float32(ovH),
		0, 1.0, 0, 0,
	})
	if vs.atlas != nil {
		set0Quads = vs.atlas.emitRightAlignedQuads(pctStr, track.Max.X, vs.baseY, vs.atlasY, ovRect, 1.0, set0Quads)
	}
	set0Params := [][4]float32{
		{0, 0, 0, 0},
		{0, 0, 0, 0},
		{0, float32(r.h), float32(ovW), float32(max(vs.texH, ovH))},
	}

	fillX := track.Min.X + int(float64(track.Dx())*ratio+0.5)
	var sdfQuads [][12]float32
	if fillX > track.Min.X+1 {
		fillR := image.Rect(track.Min.X, track.Min.Y, fillX, track.Max.Y)
		sdfQuads = append(sdfQuads, sdfRectItem(fillR, lit, 1.0, float32(track.Dy())*0.5, 0))
	}
	kr := r.s(18)
	cy := (track.Min.Y + track.Max.Y) / 2
	knobR := image.Rect(fillX-kr, cy-kr, fillX+kr, cy+kr)
	sdfQuads = append(sdfQuads, sdfRectItem(knobR, knob, 1.0, float32(kr), 0))

	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseMode:        baseMode,
		baseReads:       baseReads,
		dim0:            1,
		dim1:            1,
		set0Prog:        fxProgQuadT4,
		set0Reads:       1 << fxSlotDrawer,
		set0TexW:        ovW,
		set0TexH:        max(vs.texH, ovH),
		set0Params:      set0Params,
		set0Quads:       set0Quads,
		sdfQuads:        sdfQuads,
		baseTop:         max(baseTop, vs.top, 224),
		portalPill:      image.Rectangle{},
		clearAlerts:     false,
		forceHeader:     baseMode != fxBaseModeCanvas && s.headerShown(),
		keepCanvasFresh: baseMode == fxBaseModeCanvas,
	})
	if !ok {
		return 0, false
	}
	next := 16 * time.Millisecond
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	if d.dev.LiftBusy() {
		next = min(next, fxLiftPace)
	}
	return next, true
}
