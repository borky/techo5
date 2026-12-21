//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"log/slog"
	"math"
	"time"
)

// Fork-only GPU Voice-Turn Face visualizer (fxProgFace, slot 13):
//   - t0 (fxTexChrome): static ground + right-hand conversation text + header pills (rebuilt only
//     when heard/said/phase/header changes).
//   - Left 42% face box: pure GLSL ES 2.0 SDF evaluation of the exact same rounded eyes, smiling
//     arcs, tilted curved talking mouth, thinking dots, and soft glow as turn_face.go at 60 fps
//     with ~0% CPU.

// fxFaceShader uniforms:
//
//	p[0] = (cx, cy, u, splitX)
//	p[1] = (sinTilt, cosTilt, glowR, stroke)
//	p[2] = (inkR, inkG, inkB, faceTopY)
//	p[3] = (glowCR, glowCG, glowCB, eyeRad)
//	p[4] = (exL, exR, ey, ew)
//	p[5] = (eh, eyeStr, arcStr, arcY)
//	p[6] = (arcRad, mx, my, mouthHW)
//	p[7] = (mouthMH, mouthRad, mouthSmile, mouthCos)
//	p[8] = (mouthSin, dot0Str, dot1Str, dot2Str)
//	p[9] = (groundR, groundG, groundB, 0)
const fxFaceShader = `
float faceRR(vec2 pt, vec2 lo, vec2 hi, float rad) {
	vec2 hs = (hi - lo) * 0.5;
	vec2 q = abs(pt - (lo + hs)) - (hs - vec2(rad));
	return length(max(q, 0.0)) + min(max(q.x, q.y), 0.0) - rad;
}

vec3 facePut(vec3 col, float dPx, float strength, float invGlow, vec3 glowC, vec3 inkC) {
	if (strength <= 0.01) {
		return col;
	}
	if (invGlow > 0.0 && dPx > -0.5) {
		float q = dPx * invGlow;
		if (q < 3.0) {
			float fall = 1.0 - q * 0.33333334;
			float a = strength * 0.42 * fall * fall / (1.0 + q * q * 3.0);
			if (a > 0.002) {
				col = mix(col, glowC, clamp(a, 0.0, 1.0));
			}
		}
	}
	if (dPx < 0.5) {
		float a = strength * clamp(0.5 - dPx, 0.0, 1.0);
		col = mix(col, inkC, clamp(a, 0.0, 1.0));
	}
	return col;
}

vec3 fx(vec2 c) {
	if (c.x >= p[0].w || c.y < p[2].w) {
		return texture2D(t0, c / csize).rgb;
	}
	vec3 col = p[9].rgb;
	float u = p[0].z;
	vec2 d0 = (c - p[0].xy) / u;
	float st = p[1].x;
	float ct = p[1].y;
	vec2 f = vec2(d0.x * ct + d0.y * st, -d0.x * st + d0.y * ct);
	if (abs(f.x) > 0.72 || abs(f.y) > 0.68) {
		return col;
	}

	float glowR = p[1].z;
	float invGlow = glowR > 0.0001 ? 1.0 / (u * glowR) : 0.0;
	float stroke = p[1].w;
	vec3 inkC = p[2].rgb;
	vec3 glowC = p[3].rgb;

	// Left and right eyes (rounded rect or smiling arch).
	float ey = p[4].z;
	float ew = p[4].w;
	float eh = p[5].x;
	float eyeStr = p[5].y;
	float arcStr = p[5].z;
	float ay = p[5].w;
	float ar = p[6].x;
	float eyeRad = p[3].w;

	if (eyeStr > 0.01) {
		vec2 halfE = vec2(ew * 0.5, eh * 0.5);
		float dL = faceRR(f, vec2(p[4].x, ey) - halfE, vec2(p[4].x, ey) + halfE, eyeRad) * u;
		col = facePut(col, dL, eyeStr, invGlow, glowC, inkC);
		float dR = faceRR(f, vec2(p[4].y, ey) - halfE, vec2(p[4].y, ey) + halfE, eyeRad) * u;
		col = facePut(col, dR, eyeStr, invGlow, glowC, inkC);
	}
	if (arcStr > 0.01) {
		vec2 aL = vec2(f.x - p[4].x, f.y - ay);
		float dL = (aL.y > 0.0 ? length(vec2(abs(aL.x) - ar, aL.y)) : abs(length(aL) - ar)) - stroke * 0.5;
		col = facePut(col, dL * u, arcStr, invGlow, glowC, inkC);
		vec2 aR = vec2(f.x - p[4].y, f.y - ay);
		float dR = (aR.y > 0.0 ? length(vec2(abs(aR.x) - ar, aR.y)) : abs(length(aR) - ar)) - stroke * 0.5;
		col = facePut(col, dR * u, arcStr, invGlow, glowC, inkC);
	}

	// Curved talking / smiling mouth.
	vec2 dm = f - p[6].yz;
	float mc = p[7].w;
	float ms = p[8].x;
	vec2 lm = vec2(dm.x * mc - dm.y * ms, dm.x * ms + dm.y * mc);
	float hw = p[6].w;
	float k = clamp(abs(lm.x) / max(hw, 0.0001), 0.0, 1.0);
	lm.y -= p[7].z * (1.0 - k * k);
	float mh = p[7].x;
	float dM = faceRR(lm, vec2(-hw, -mh * 0.5), vec2(hw, mh * 0.5), p[7].y) * u;
	col = facePut(col, dM, 1.0, invGlow, glowC, inkC);

	// Three rising thinking dots.
	if (p[8].y > 0.01) {
		float d0d = (length(f - vec2(0.33, -0.30)) - 0.018) * u;
		col = facePut(col, d0d, p[8].y, invGlow, glowC, inkC);
	}
	if (p[8].z > 0.01) {
		float d1d = (length(f - vec2(0.40, -0.37)) - 0.026) * u;
		col = facePut(col, d1d, p[8].z, invGlow, glowC, inkC);
	}
	if (p[8].w > 0.01) {
		float d2d = (length(f - vec2(0.47, -0.44)) - 0.034) * u;
		col = facePut(col, d2d, p[8].w, invGlow, glowC, inkC);
	}
	return col;
}
`

func gpuFaceTurnBlocked(s scene) bool {
	return !turnShown(s) || s.eq == nil || s.eq.wave || s.eq.style != "face" ||
		s.showDrawer || s.showVideo || s.showVolume || s.volSlider.open || s.press.on ||
		s.callOverPage() || s.showNotification || s.showReminder || s.showAnnouncement ||
		s.popup != nil || s.pin.open || s.showVideoAsk || s.portal != nil ||
		s.qrscan != nil || s.camtest != nil || s.updateActive || s.streaming || s.listening ||
		s.addonPage != nil || s.ytapp != nil || s.custom.name != "" || s.showCast ||
		s.appsPop || s.announceRecording || s.photoHide != nil
}

// tryGPUFaceTurn accelerates the Face voice-turn screen (s.eq.style == "face") on GPU at 60 fps.
func (d *Display) tryGPUFaceTurn(s scene, now time.Time) (time.Duration, bool) {
	if gpuFaceTurnBlocked(s) {
		return 0, false
	}
	gen := d.gpuUI.ensureFaceProgram(d.dev)
	if gen == 0 {
		return 0, false
	}

	r := d.r
	r.useFont()
	ground := turnGround(s)
	top, bottom := r.s(headerH)+r.s(8), r.h-r.s(14)
	split := r.w * 42 / 100
	band := image.Rect(r.s(16), top, split, bottom)
	u := float64(min(band.Dx(), band.Dy()))
	if u <= 0 {
		return 0, false
	}

	left := split + r.s(24)
	lines := r.eqWords(s, bottom-top, r.w-r.margin-left)
	// Key on the actual laid-out visible lines rather than raw s.said so 30 fps TTS progress
	// never triggers redundant 4 MB background repaints when the visible reply page hasn't turned.
	bgKey := fmt.Sprintf("face|%s|%v|%s|%v|%v|%v|%v|%v|%s|%v|%v|%s|%dx%d|%v|%s|%d",
		s.phase, s.eq.night, eqLinesKey(r, lines),
		ground, cream, dim, s.muted, s.micOffSaid(), s.linkDown, s.addonListening, s.unlitMute,
		skin(), r.w, r.h, r.faceKey(), screenLang(), r.textSize)

	ts := &d.gpuUI.turn
	if ts.visGen != gen || ts.visKey != bgKey || d.gpuUI.texOwner[fxSlotPage] != fxOwnerTurnVis {
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerTurnVis, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			fillCanvas(r.dst, ground)
			words := 0
			for _, l := range lines {
				words += l.lineH
			}
			y := top + max(0, (bottom-top-words)/2)
			r.eqTextAt(lines, y, bottom, left)
			r.setPortalPill(image.Rectangle{})
			r.header(s)
			ts.visPortal = r.portalPillAt()
			ts.visTop = max(brightestRGBAFast(dst), 240)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: face bg upload failed", "err", err)
			return 0, false
		}
		ts.visGen = gen
		ts.visKey = bgKey
	}

	// Step faceState identically to turn_face.go so transitions and faceSettled() stay exact.
	t := float64(s.now.UnixMilli()%(1<<40)) / 1000
	f := faceNow(faceFor(s.eq.phase, t), s.now)
	e := turnEnergy(s.eq)
	ink, glowC, glows := faceColors(s.eq.phase, s.eq.night, ground)

	cx := float64(band.Min.X+band.Max.X) / 2
	cy := float64(band.Min.Y+band.Max.Y) / 2
	sinT, cosT := math.Sincos(f.tilt)
	glowR := f.glow
	if !glows {
		glowR = 0
	}
	swell := 1 + f.listenDepth*e
	open := blinkAt(t, f.blinkEvery)
	shut := clamp01(1 - 2*f.happy)
	arcs := clamp01(2*f.happy - 1)
	ew, eh := f.eyeW*swell, max(f.eyeH*swell*open*shut, f.stroke)
	ey := -0.12 + f.lookY
	exL := -f.gap/2 + f.lookX
	exR := f.gap/2 + f.lookX
	eyeRad := math.Min(ew*f.eyeR*2, math.Min(ew, eh)/2)
	eyeStr := bool01(f.happy < 0.5)
	arcY := ey + f.eyeH*0.18
	arcRad := ew * 0.55

	talk := f.speechDepth * e
	if talk > 0 {
		talk *= 0.7 + 0.3*math.Abs(math.Sin(t*11))
	}
	mo := f.mouthOpen + talk
	mx := f.mouthX + f.lookX*0.4
	my := 0.2 + f.lookY*0.4 + mo*0.3
	ms, mc := math.Sincos(-f.mouthTilt)
	hw := f.mouthW / 2 * (1 - 0.35*clamp01(mo/f.mouthW))
	mh := mo + f.stroke
	mouthRad := math.Min(hw, mh/2)

	dotStr := func(fi float64) float32 {
		pulse := 0.35 + 0.65*math.Pow(0.5+0.5*math.Sin(t*4-fi*1.1), 2)
		return float32(f.dots * pulse)
	}

	params := [][4]float32{
		{float32(cx), float32(cy), float32(u), float32(split + r.s(8))},
		{float32(sinT), float32(cosT), float32(glowR), float32(f.stroke)},
		{float32(ink.R) / 255, float32(ink.G) / 255, float32(ink.B) / 255, float32(top)},
		{float32(glowC.R) / 255, float32(glowC.G) / 255, float32(glowC.B) / 255, float32(eyeRad)},
		{float32(exL), float32(exR), float32(ey), float32(ew)},
		{float32(eh), float32(eyeStr), float32(arcs), float32(arcY)},
		{float32(arcRad), float32(mx), float32(my), float32(hw)},
		{float32(mh), float32(mouthRad), float32(f.mouthSmile), float32(mc)},
		{float32(ms), dotStr(0), dotStr(1), dotStr(2)},
		{float32(ground.R) / 255, float32(ground.G) / 255, float32(ground.B) / 255, 0},
	}

	if !d.dev.PresentFX(true, fxProgFace, params, 1<<fxSlotPage, 0, 0, ts.visTop) {
		return 0, false
	}
	r.clearGPUOverlays(ts.visPortal, true)
	d.gpuUI.clearCanvasFresh()
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	if s.eq.phase == "lingering" && s.eq.quiet && faceSettled(s.eq) {
		return time.Second, true
	}
	return 33 * time.Millisecond, true
}
