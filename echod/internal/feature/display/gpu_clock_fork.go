//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"log/slog"
	"math"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

const fxProgGlowOnly uint32 = 29 // V2 branchless Glow clock (zero Sunrise branch, zero sin())

// Fork-only GPU clock shaders:
//   - fxGlowShader (slot 5) & fxGlowOnlyShader (v2 slot 29): GPU Lissajous glow field evaluated
//     via degree-2 Taylor polynomials around the window midpoint (<0.26 px error over 4 s, ZERO
//     per-pixel sin() calls!) composited under a cached premultiplied clock foreground (t2).
//   - fxFlipShader: 60 fps GPU cosine-folded flip-clock card turns (up to 5 cards simultaneously)
//     using pre-rendered cached card faces packed into an atlas (t1) over canvas_tex.

// fxGlowOnlyShader is the v2 branchless Glow clock shader (zero Sunrise branch, zero sin()).
//
//	p[0] = (groundR, groundG, groundB, tMidSec)
//	p[1..3] = blob colors 0..2
//	p[4..5] = c0 positions (b0.xy, b1.xy) and (b2.xy, b3.xy) at tMid
//	p[6..7] = c1 velocities at tMid
//	p[8..9] = c2 half-accelerations at tMid
const fxGlowOnlyShader = `
vec3 fx(vec2 c) {
	vec2 uv = c / csize;
	float asp = csize.x / max(csize.y, 1.0);
	float dt = since - p[0].w;
	float dt2 = dt * dt;
	vec4 b01 = p[4] + p[6] * dt + p[8] * dt2;
	vec4 b23 = p[5] + p[7] * dt + p[9] * dt2;

	vec2 d0 = (uv - b01.xy) * vec2(asp, 1.0);
	vec2 d1 = (uv - b01.zw) * vec2(asp, 1.0);
	vec2 d2 = (uv - b23.xy) * vec2(asp, 1.0);
	vec2 d3 = (uv - b23.zw) * vec2(asp, 1.0);

	float r0 = 0.42 * 0.42;
	float r1 = 0.36 * 0.36;
	float r2 = 0.40 * 0.40;
	float r3 = 0.30 * 0.30;

	float v0 = r0 / (dot(d0, d0) + r0 * 0.25);
	float v1 = r1 / (dot(d1, d1) + r1 * 0.25);
	float v2 = r2 / (dot(d2, d2) + r2 * 0.25);
	float v3 = r3 / (dot(d3, d3) + r3 * 0.25);

	float w0 = v0 + v3;
	float w1 = v1;
	float w2 = v2;
	float total = max(w0 + w1 + w2, 0.0001);
	float k = 0.5 * smoothstep(0.35, 1.6, total);
	vec3 blobCol = (p[1].rgb * w0 + p[2].rgb * w1 + p[3].rgb * w2) / total;
	vec3 bg = mix(p[0].rgb, blobCol, k);

	vec4 fg = texture2D(t2, uv);
	return clamp(fg.rgb + bg * (1.0 - fg.a), 0.0, 1.0);
}
`

// fxGlowShader uniforms (dual Glow + Sunrise fallback for stock 16-slot helpers, and Sunrise on v2):
//
//	Mode 0 (p[1].w < 0.5, Glow clock):
//	  p[0] = (groundR, groundG, groundB, tMidSec)
//	  p[1..3] = blob colors 0..2 (p[1].w = 0)
//	  p[4..9] = quadratic Taylor coefficients (c0, c1, c2) for blobs 0..3 around tMid
//	Mode 1 (p[1].w >= 0.5, Sunrise sky + rising glowing sun + optional face):
//	  p[0] = (topR, topG, topB, 1)
//	  p[1] = (botR, botG, botB, 1)
//	  p[2] = (sunR, sunG, sunB, faceOn)
//	  p[3] = (cx, cy, rad, 0)
const fxGlowShader = `
vec3 fx(vec2 c) {
	vec2 uv = c / csize;
	if (p[1].w >= 0.5) {
		vec3 bg = mix(p[0].rgb, p[1].rgb, uv.y);
		vec2 sunC = p[3].xy;
		float rad = max(p[3].z, 1.0);
		vec3 sunCol = p[2].rgb;
		float d = length(c - sunC);
		// Soft radial glow matching render_sunrise.go's 6 stacked concentric rings (~0.70 at sun
		// edge down to ~0.24 near 1.75*rad, with a 4 px smooth outer feather).
		float outer = rad * 1.75;
		if (d < outer) {
			float u = clamp((d - rad) / max(rad * 0.75, 1.0), 0.0, 1.0);
			float haloA = mix(0.70, 0.24, u * u) * clamp((outer - d) / 4.0, 0.0, 1.0);
			bg = mix(bg, sunCol, haloA);
			float discA = clamp(0.5 - (d - rad), 0.0, 1.0);
			if (discA > 0.0) {
				vec3 sc = sunCol;
				if (p[2].w >= 0.5) {
					vec3 ink = sunCol * vec3(0.35, 0.25, 0.20);
					float eyeR = max(rad / 9.0, 3.0);
					float eyeD = min(
						length(c - (sunC + vec2(-rad / 3.0, -rad / 4.0))),
						length(c - (sunC + vec2( rad / 3.0, -rad / 4.0)))
					) - eyeR;
					float sx = clamp((c.x - sunC.x) / (rad * 0.52), -1.0, 1.0);
					vec2 smilePt = sunC + vec2(sx * rad * 0.52, rad * (0.18 + 0.30 * (1.0 - sx * sx)));
					float smileD = length(c - smilePt) - max(rad / 14.0, 2.0);
					float fA = clamp(0.5 - min(eyeD, smileD), 0.0, 1.0);
					sc = mix(sc, ink, fA);
				}
				bg = mix(bg, sc, discA);
			}
		}
		vec4 fg = texture2D(t2, uv);
		return clamp(fg.rgb + bg * (1.0 - fg.a), 0.0, 1.0);
	}

	float asp = csize.x / max(csize.y, 1.0);
	float dt = since - p[0].w;
	float dt2 = dt * dt;
	vec4 b01 = p[4] + p[6] * dt + p[8] * dt2;
	vec4 b23 = p[5] + p[7] * dt + p[9] * dt2;

	vec2 d0 = (uv - b01.xy) * vec2(asp, 1.0);
	vec2 d1 = (uv - b01.zw) * vec2(asp, 1.0);
	vec2 d2 = (uv - b23.xy) * vec2(asp, 1.0);
	vec2 d3 = (uv - b23.zw) * vec2(asp, 1.0);

	float r0 = 0.42 * 0.42;
	float r1 = 0.36 * 0.36;
	float r2 = 0.40 * 0.40;
	float r3 = 0.30 * 0.30;

	float v0 = r0 / (dot(d0, d0) + r0 * 0.25);
	float v1 = r1 / (dot(d1, d1) + r1 * 0.25);
	float v2 = r2 / (dot(d2, d2) + r2 * 0.25);
	float v3 = r3 / (dot(d3, d3) + r3 * 0.25);

	float w0 = v0 + v3;
	float w1 = v1;
	float w2 = v2;
	float total = max(w0 + w1 + w2, 0.0001);
	float k = 0.5 * smoothstep(0.35, 1.6, total);
	vec3 blobCol = (p[1].rgb * w0 + p[2].rgb * w1 + p[3].rgb * w2) / total;
	vec3 bg = mix(p[0].rgb, blobCol, k);

	vec4 fg = texture2D(t2, uv);
	return clamp(fg.rgb + bg * (1.0 - fg.a), 0.0, 1.0);
}
`

func (g *gpuUIState) ensureGlowOnlyV2(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) bool {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return false
	}
	capper, ok := dev.(interface{ GPUCaps() gpu.Caps })
	if !ok || capper.GPUCaps().MaxPrograms <= fxProgGlowOnly {
		return false
	}
	if g.glowOnlyTried == gen {
		return g.glowOnlyOK
	}
	g.glowOnlyTried = gen
	if err := dev.SetFXProgram(fxProgGlowOnly, gpu.FXPresent, fxGlowOnlyShader); err != nil {
		slog.Warn("gpu ui: specialized glow shader failed", "err", err)
		return false
	}
	g.glowOnlyOK = true
	return true
}

// fxFlipShader animates up to 5 turning flip-clock cards simultaneously at 60 fps.
//
//	p[0] = (count, flipDur, elapsed0, atlasW)
//	p[1] = (atlasH, splitHalfH, 0, 0)
//	p[2] = (splitR, splitG, splitB, 1)
//	For card i (0..4):
//	  p[3 + 2*i] = (cardX0, cardY0, cardX1, cardY1)  -- destination rect on canvas
//	  p[4 + 2*i] = (oldU0, newU0, cardW, cardH)      -- atlas X offsets (pixels) and card size
const fxFlipShader = `
vec3 sampleFlipCard(vec2 c, vec4 dst, vec4 atl, float prog, vec3 bg) {
	vec2 loc = c - dst.xy;
	float cw = atl.z;
	float ch = atl.w;
	float halfH = ch * 0.5;
	vec2 invAtl = vec2(1.0 / p[0].w, 1.0 / p[1].x);

	// Base behind the moving leaf: new face on top half, old face on bottom half.
	float uBase = (loc.y < halfH) ? atl.y : atl.x;
	vec4 baseFace = texture2D(t1, vec2(uBase + loc.x, loc.y) * invAtl);
	vec3 col = clamp(baseFace.rgb + bg * (1.0 - baseFace.a), 0.0, 1.0);

	// Moving leaf: cosine fold with progressive shading matching render_night.go:flipTurning.
	if (prog < 0.5) {
		float fold = cos(prog * 3.14159265);
		float leafTop = halfH - fold * halfH;
		if (fold > 0.004 && loc.y >= leafTop && loc.y < halfH) {
			float sy = (loc.y - leafTop) / fold;
			vec4 leaf = texture2D(t1, vec2(atl.x + loc.x, sy) * invAtl);
			float shade = 1.0 - clamp(1.0 - fold, 0.0, 1.0) * (190.0 / 255.0);
			vec3 shaded = leaf.rgb * shade;
			col = clamp(shaded + col * (1.0 - leaf.a), 0.0, 1.0);
		}
	} else {
		float fold = -cos(prog * 3.14159265);
		float leafBot = halfH + fold * halfH;
		if (fold > 0.004 && loc.y >= halfH && loc.y < leafBot) {
			float sy = halfH + (loc.y - halfH) / fold;
			vec4 leaf = texture2D(t1, vec2(atl.y + loc.x, sy) * invAtl);
			float shade = 1.0 - clamp(1.0 - fold, 0.0, 1.0) * (190.0 / 255.0);
			vec3 shaded = leaf.rgb * shade;
			col = clamp(shaded + col * (1.0 - leaf.a), 0.0, 1.0);
		}
	}

	// Center split bar over the moving leaf.
	if (abs(loc.y - halfH) < p[1].y) {
		col = p[2].rgb;
	}
	return col;
}

vec3 fx(vec2 c) {
	vec3 col = page(c);
	int n = int(p[0].x + 0.5);
	float dur = max(p[0].y, 0.01);
	float prog = clamp((since + p[0].z) / dur, 0.0, 1.0);

	if (n > 0) {
		vec4 d0 = p[3];
		if (c.x >= d0.x && c.x < d0.z && c.y >= d0.y && c.y < d0.w) return sampleFlipCard(c, d0, p[4], prog, col);
	}
	if (n > 1) {
		vec4 d1 = p[5];
		if (c.x >= d1.x && c.x < d1.z && c.y >= d1.y && c.y < d1.w) return sampleFlipCard(c, d1, p[6], prog, col);
	}
	if (n > 2) {
		vec4 d2 = p[7];
		if (c.x >= d2.x && c.x < d2.z && c.y >= d2.y && c.y < d2.w) return sampleFlipCard(c, d2, p[8], prog, col);
	}
	if (n > 3) {
		vec4 d3 = p[9];
		if (c.x >= d3.x && c.x < d3.z && c.y >= d3.y && c.y < d3.w) return sampleFlipCard(c, d3, p[10], prog, col);
	}
	if (n > 4) {
		vec4 d4 = p[11];
		if (c.x >= d4.x && c.x < d4.z && c.y >= d4.y && c.y < d4.w) return sampleFlipCard(c, d4, p[12], prog, col);
	}
	return col;
}
`

type flipCardSlot struct {
	rect        image.Rectangle
	inset       int
	from, shown string
	active      bool
}

type gpuClockState struct {
	glowGen      uint64
	glowKey      string
	glowPortal   image.Rectangle
	glowTop      int
	sunSkipRect  image.Rectangle
	sunSkipOffer skipOffer

	flipGen    uint64
	flipAt     time.Time
	flipAtlas  *image.RGBA
	flipActive bool
}

func (d *Display) releaseGlow(dev interface{ ReleaseFXTexture(uint32) }) {
	if d.gpuUI.clock.glowGen == 0 && d.gpuUI.texOwner[fxTexOverlay] != fxOwnerGlow {
		return
	}
	d.gpuUI.clock.glowKey = ""
	d.gpuUI.clock.glowGen = 0
	d.gpuUI.clock.sunSkipRect = image.Rectangle{}
	d.gpuUI.clock.sunSkipOffer = skipOffer{}
	d.gpuUI.releaseOwned(dev, fxTexOverlay, fxOwnerGlow)
}

func (d *Display) releaseFlip(dev interface{ ReleaseFXTexture(uint32) }) {
	if !d.gpuUI.clock.flipActive && d.gpuUI.clock.flipAtlas == nil && d.gpuUI.texOwner[fxTexList] != fxOwnerFlip {
		return
	}
	d.gpuUI.clock.flipActive = false
	d.gpuUI.clock.flipAtlas = nil
	d.gpuUI.clock.flipGen = 0
	d.gpuUI.releaseOwned(dev, fxTexList, fxOwnerFlip)
}

// glowBlobPoly computes exact degree-2 Taylor polynomials around tSec+tMid for all 4 Lissajous
// blob centers in float64 so the fragment shader evaluates 4 MADs with ZERO per-pixel sin() calls
// and <0.26 px max error across the entire 4 s window.
func glowBlobPoly(tSec, tMid float64) (p4, p5, p6, p7, p8, p9 [4]float32) {
	const twoPi = 2 * math.Pi
	coeff := func(amp, period, off float64) (c0, c1, c2 float32) {
		w := twoPi / period
		ph := math.Mod(w*(tSec+tMid)+off, twoPi)
		s, c := math.Sin(ph), math.Cos(ph)
		return float32(0.5 + amp*s), float32(amp * w * c), float32(-0.5 * amp * w * w * s)
	}
	b0x0, b0x1, b0x2 := coeff(0.38, glowBlobs[0].periodX, glowBlobs[0].phase)
	b0y0, b0y1, b0y2 := coeff(0.36, glowBlobs[0].periodY, glowBlobs[0].phase*1.3)
	b1x0, b1x1, b1x2 := coeff(0.38, glowBlobs[1].periodX, glowBlobs[1].phase)
	b1y0, b1y1, b1y2 := coeff(0.36, glowBlobs[1].periodY, glowBlobs[1].phase*1.3)
	b2x0, b2x1, b2x2 := coeff(0.38, glowBlobs[2].periodX, glowBlobs[2].phase)
	b2y0, b2y1, b2y2 := coeff(0.36, glowBlobs[2].periodY, glowBlobs[2].phase*1.3)
	b3x0, b3x1, b3x2 := coeff(0.38, glowBlobs[3].periodX, glowBlobs[3].phase)
	b3y0, b3y1, b3y2 := coeff(0.36, glowBlobs[3].periodY, glowBlobs[3].phase*1.3)

	p4 = [4]float32{b0x0, b0y0, b1x0, b1y0}
	p5 = [4]float32{b2x0, b2y0, b3x0, b3y0}
	p6 = [4]float32{b0x1, b0y1, b1x1, b1y1}
	p7 = [4]float32{b2x1, b2y1, b3x1, b3y1}
	p8 = [4]float32{b0x2, b0y2, b1x2, b1y2}
	p9 = [4]float32{b2x2, b2y2, b3x2, b3y2}
	return p4, p5, p6, p7, p8, p9
}

// tryGPUGlowClock animates the Glow clock style's Lissajous blobs on the GPU at 15 fps with
// ~0% CPU, caching the premultiplied clock foreground in t2 across the whole minute (when no timer
// or call is active).
func (d *Display) tryGPUGlowClock(s scene, now time.Time) (time.Duration, bool) {
	if s.sunrise > 0 {
		// Hand off to tryGPUSunrise right after without tearing down its shared fxOwnerGlow cache.
		return 0, false
	}
	if d.dev == nil || d.r == nil || len(d.shots) > 0 || s.press.on || s.slideshow != nil ||
		s.style.style() != styleGlow || s.phase != "idle" || s.nowPlaying || s.strip ||
		s.showDash || s.showSheet || s.showDrawer || s.showWeather || s.showCalendar ||
		s.showDeck || s.showCamera || s.showAlert || s.showCast || s.showRadar || s.eq != nil ||
		s.addonPage != nil || s.addonFace != nil || s.custom.name != "" ||
		s.slideshowScreensaver != nil || gpuBaseBlocked(s) {
		d.releaseGlow(d.dev)
		return 0, false
	}
	if c64Skin() || skinBackdropName() == "lcars" || (timerStyle() == timerBig && len(runningTimers(s)) > 0) {
		d.releaseGlow(d.dev)
		return 0, false
	}
	if p := skinPack(); p != nil && p.Card.Blur > 0 {
		d.releaseGlow(d.dev)
		return 0, false
	}
	gen := d.gpuUI.ensureGlowProgram(d.dev)
	if gen == 0 {
		return 0, false
	}

	r := d.r
	keyScene := s
	perMinute := len(runningTimers(s)) == 0 && s.call.Phase == phone.Idle
	if perMinute {
		// Truncate to minute so the Glow foreground is rendered and uploaded once a minute,
		// not every 4 seconds.
		keyScene.now = s.now.Truncate(time.Minute)
	}
	fgKey := clockFrameKey(keyScene)
	if fgKey == "" {
		return 0, false
	}
	fgKey = fmt.Sprintf("glow|%s|%v|%v|%v|%v|%v|%dx%d", fgKey, walnut, amber, cream, dim, ember, r.w, r.h)

	if d.gpuUI.clock.glowGen != gen || d.gpuUI.clock.glowKey != fgKey ||
		d.gpuUI.texOwner[fxTexOverlay] != fxOwnerGlow {
		var fgTop int
		err := d.gpuUI.paintOwnedSurface(d.dev, fxTexOverlay, fxOwnerGlow, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst := r.dst
			r.dst = dst
			r.transparentGround = true
			r.draw(s)
			r.transparentGround = false
			d.gpuUI.clock.glowPortal = r.portalPillAt()
			fgTop = brightestRGBAFast(dst)
			r.dst = origDst
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: glow foreground upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.clock.glowGen = gen
		d.gpuUI.clock.glowKey = fgKey
		c2 := lerp(dim, amber, 0.3)
		bgMax := 0
		for _, c := range [4]struct{ R, G, B uint8 }{
			{walnut.R, walnut.G, walnut.B},
			{amber.R, amber.G, amber.B},
			{ember.R, ember.G, ember.B},
			{c2.R, c2.G, c2.B},
		} {
			bgMax = max(bgMax, int(c.R), int(c.G), int(c.B))
		}
		d.gpuUI.clock.glowTop = max(fgTop, bgMax)
	}

	var nextWait time.Duration
	if perMinute {
		nextWait = min(4*time.Second, now.Truncate(time.Minute).Add(time.Minute).Sub(now))
	} else {
		nextWait = now.Truncate(idleFrame).Add(idleFrame).Sub(now)
	}
	if nextWait < 50*time.Millisecond {
		nextWait = 50 * time.Millisecond
	}
	tMid := nextWait.Seconds() * 0.5
	c2 := lerp(dim, amber, 0.3)
	p4, p5, p6, p7, p8, p9 := glowBlobPoly(float64(time.Now().UnixMilli())/1000.0, tMid)
	params := [][4]float32{
		{float32(walnut.R) / 255, float32(walnut.G) / 255, float32(walnut.B) / 255, float32(tMid)},
		{float32(amber.R) / 255, float32(amber.G) / 255, float32(amber.B) / 255, 0},
		{float32(ember.R) / 255, float32(ember.G) / 255, float32(ember.B) / 255, 0},
		{float32(c2.R) / 255, float32(c2.G) / 255, float32(c2.B) / 255, 0},
		p4, p5, p6, p7, p8, p9,
	}

	// Adaptive idle cadence: 89-211 s Lissajous blobs move <1 px per 100 ms; step at 10 fps
	// (8 fps in night dim) to cut idle GPU wakeups and DDR bandwidth without visible stepping.
	everyMs := uint32(100)
	if s.nightDim {
		everyMs = 125
	}
	untilMs := uint32(nextWait.Milliseconds()) + 200
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	prog := fxProgGlow
	if d.gpuUI.ensureGlowOnlyV2(d.dev) {
		prog = fxProgGlowOnly
	}
	if !d.dev.PresentFX(true, prog, params, 1<<fxTexOverlay, everyMs, untilMs, d.gpuUI.clock.glowTop) {
		return 0, false
	}
	// Preserve alert badge taps drawn by Glow clock while clearing stale overlay hit boxes.
	r.clearGPUOverlays(d.gpuUI.clock.glowPortal, false)
	d.gpuUI.clearCanvasFresh()
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return nextWait, true
}

// tryGPUSunrise renders the sunrise sky gradient, rising sun + soft halo, and optional sun face
// analytically on the GPU (fxGlowShader mode 1, 0 extra shader slots) under a cached hole-punched
// foreground (clock, date, optional skip button, header) in t2, with Mode B overlay compositing.
func (d *Display) tryGPUSunrise(s scene, now time.Time) (time.Duration, bool) {
	if d.dev == nil || d.r == nil || len(d.shots) > 0 || s.sunrise <= 0 || s.phase != "idle" ||
		s.press.on || s.showDash || s.showSheet || s.showDrawer || s.appsPop || s.ytapp != nil ||
		s.showWeather || s.showCalendar || s.showDeck || s.showCamera || s.showAlert ||
		s.showCast || s.showRadar || s.eq != nil || s.addonPage != nil || s.addonFace != nil ||
		s.custom.name != "" || d.r.rainbowCovering(s) || gpuTakeoverBlocked(s) ||
		(s.showNotification && s.notifyPulse > 0) {
		if s.sunrise > 0 || (len(d.gpuUI.clock.glowKey) >= 4 && d.gpuUI.clock.glowKey[:4] == "sun|") {
			d.releaseGlow(d.dev)
		}
		return 0, false
	}
	gen := d.gpuUI.ensureGlowProgram(d.dev)
	if gen == 0 {
		return 0, false
	}

	r := d.r
	r.useFont()
	p := min(max(s.sunrise, 0), 1)
	base := r.h/2 - r.s(56)
	ink := sunriseInk(p, float64(base-capHeight(r.clock)/2)/float64(r.h-1))
	offer := sunriseSkip(s.now)
	showSkip := offer != nil && !skipOccluded(s) && !r.rainbowCovering(s)
	var skipSig string
	if showSkip {
		skipSig = fmt.Sprintf("%s|%s|%d|%.2f", offer.token.ID, offer.label, offer.token.At.Unix(), math.Round(p*20)/20)
	}
	playWord := playingWord(s)
	fgKey := fmt.Sprintf("sun|%d|%v|%s|%v|%s|%v|%v|%v|%dx%d|%v|%s|%d|%s|%s|%s|%s|%v|%s|%v|%v",
		s.now.Truncate(time.Minute).Unix(), ink, skipSig, s.muted, s.linkDown,
		s.addonListening, s.unlitMute, s.micOffSaid(), r.w, r.h, r.faceKey(), screenLang(), r.textSize,
		s.missed, s.slideshowTrouble, playWord, s.bt.Connected, s.nowPlaying, s.libraryWord, s.modernMusic, s.spoken)

	if d.gpuUI.clock.glowGen != gen || d.gpuUI.clock.glowKey != fgKey ||
		d.gpuUI.texOwner[fxTexOverlay] != fxOwnerGlow {
		var fgTop int
		var skipRect image.Rectangle
		var skipOff skipOffer
		err := d.gpuUI.paintOwnedSurface(d.dev, fxTexOverlay, fxOwnerGlow, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.skipDrawn, r.skipDrawnOffer = image.Rectangle{}, skipOffer{}
			r.sunriseClock(s, p)
			if showSkip {
				r.sunriseSkipButton(*offer, p)
			}
			r.footer(s)
			skipRect, skipOff = r.skipDrawn, r.skipDrawnOffer
			r.setPortalPill(image.Rectangle{})
			r.header(s)
			d.gpuUI.clock.glowPortal = r.portalPillAt()
			fgTop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: sunrise foreground upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.clock.glowGen = gen
		d.gpuUI.clock.glowKey = fgKey
		d.gpuUI.clock.glowTop = fgTop
		d.gpuUI.clock.sunSkipRect = skipRect
		d.gpuUI.clock.sunSkipOffer = skipOff
	}

	topCol := sunriseSkyAt(p, 0)
	botCol := sunriseSkyAt(p, 1)
	sunCol := lerpRGB(color.RGBA{219, 74, 28, 255}, color.RGBA{255, 246, 205, 255}, p)
	rad := float32(float64(r.h) * (0.15 + 0.07*p))
	cy := float32(float64(r.h)*1.12 - float64(r.h)*0.40*p)
	cx := float32(r.w) * 0.5
	var faceOn float32
	if s.sunriseFace {
		faceOn = 1
	}
	params := [][4]float32{
		{float32(topCol.R) / 255, float32(topCol.G) / 255, float32(topCol.B) / 255, 1},
		{float32(botCol.R) / 255, float32(botCol.G) / 255, float32(botCol.B) / 255, 1},
		{float32(sunCol.R) / 255, float32(sunCol.G) / 255, float32(sunCol.B) / 255, faceOn},
		{cx, cy, rad, 0},
	}
	bgTop := max(int(topCol.R), int(topCol.G), int(topCol.B), int(botCol.R), int(botCol.G), int(botCol.B), int(sunCol.R), int(sunCol.G), int(sunCol.B))
	baseTop := max(d.gpuUI.clock.glowTop, bgTop)

	nextCap, ok := d.presentFXModeB(s, gen, fxProgGlow, params, 1<<fxTexOverlay, 0, 0, baseTop, d.gpuUI.clock.glowPortal, true, false, false)
	if !ok {
		return 0, false
	}
	// Clear clock tap targets that renderer.draw resets every frame so quick taps on sunrise
	// cannot hit stale weather, date, timer, or next-event zones from the clock face.
	r.setWeatherAt(image.Rectangle{})
	r.setTempAt(image.Rectangle{})
	r.setDateAt(image.Rectangle{})
	r.setTimersAt(image.Rectangle{})
	r.setNextAt(image.Rectangle{})
	r.setNextCard(image.Rectangle{}, time.Time{})
	if showSkip {
		r.skipDrawn, r.skipDrawnOffer = d.gpuUI.clock.sunSkipRect, d.gpuUI.clock.sunSkipOffer
		r.publishSkip(s)
	} else {
		r.skipDrawn, r.skipDrawnOffer = image.Rectangle{}, skipOffer{}
		r.publishSkip(scene{})
	}
	next := time.Until(now.Truncate(time.Minute).Add(time.Minute))
	if next > 5*time.Second {
		next = 5 * time.Second
	}
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	if d.dev.LiftBusy() {
		next = min(next, fxLiftPace)
	}
	return next, true
}

// gpuFlipBlocked checks whether any overlay, drawer, sheet, cue or page is covering the Flip clock
// (applied even when s.redClockFace() is true so flip cards can never paint over an open drawer,
// sheet, cue or alert).
func gpuFlipBlocked(s scene) bool {
	if s.showDrawer || s.showSheet || s.showDash || s.showWeather || s.showCalendar ||
		s.showDeck || s.showCamera || s.showAlert || s.showCast || s.showRadar ||
		s.eq != nil || s.addonPage != nil || s.addonFace != nil || s.custom.name != "" ||
		s.nowPlaying || s.press.on || s.style.named != "" {
		return true
	}
	return s.showVideo || s.callPageUp() || s.ring.any() || s.pin.open ||
		s.setupAsking || s.showVideoAsk || s.portal != nil || s.bt.Pairing || s.qrscan != nil ||
		s.camtest != nil || s.updateActive || s.streaming || s.listening || s.showVolume ||
		s.volSlider.open || s.cue != "" || s.callOverPage() || rainbowHere(s) ||
		s.showNotification || s.showReminder || s.showAnnouncement || s.popup != nil ||
		s.appsPop || s.showWifi || s.announceRecording || s.photoHide != nil
}

// tryGPUFlipClock animates active Flip-clock card turns at 60 fps on the GPU right after the base
// frame of a minute flip is drawn onto r.dst. Returns (nextWait, true) when the GPU owns the flip.
func (d *Display) tryGPUFlipClock(s scene, now time.Time) (time.Duration, bool) {
	if d.dev == nil || d.r == nil || len(d.shots) > 0 || !d.r.flipBusy(now) || gpuFlipBlocked(s) {
		d.releaseFlip(d.dev)
		return 0, false
	}
	// Count currently turning cards recorded by flipCard().
	var slots [5]flipCardSlot
	n := 0
	atlasW, atlasH := 0, 0
	for _, sl := range d.r.flipSlots {
		if !sl.active || sl.from == sl.shown || sl.rect.Empty() {
			continue
		}
		slots[n] = sl
		atlasW += sl.rect.Dx() * 2
		atlasH = max(atlasH, sl.rect.Dy())
		n++
	}
	maxTex := gpuMaxTexLimit(d.dev, fxScrollMaxStripH)
	if n == 0 || atlasW <= 0 || atlasH <= 0 || atlasW > maxTex || atlasH > maxTex {
		return 0, false
	}
	gen := d.gpuUI.ensureFlipProgram(d.dev)
	if gen == 0 {
		return 0, false
	}

	r := d.r
	// Pack old and new faces (already cached in r.flipPics!) side by side into t1.
	atlasRect := image.Rect(0, 0, atlasW, atlasH)
	if d.gpuUI.clock.flipAtlas == nil || d.gpuUI.clock.flipAtlas.Rect != atlasRect {
		d.gpuUI.clock.flipAtlas = image.NewRGBA(atlasRect)
	}
	clear(d.gpuUI.clock.flipAtlas.Pix)

	params := make([][4]float32, 3+2*n)
	elapsed := now.Sub(r.flip.at).Seconds()
	if elapsed < 0 {
		elapsed = 0
	}
	params[0] = [4]float32{float32(n), float32(flipFor.Seconds()), float32(elapsed), float32(atlasW)}
	params[1] = [4]float32{float32(atlasH), float32(r.s(2)), 0, 0}
	sp := r.ink.split
	params[2] = [4]float32{float32(sp.R) / 255, float32(sp.G) / 255, float32(sp.B) / 255, 1}

	ax := 0
	for i := 0; i < n; i++ {
		sl := slots[i]
		oldFace := r.flipFaceKept(sl.rect, sl.from, sl.inset)
		newFace := r.flipFaceKept(sl.rect, sl.shown, sl.inset)
		cw, ch := sl.rect.Dx(), sl.rect.Dy()
		draw.Draw(d.gpuUI.clock.flipAtlas, image.Rect(ax, 0, ax+cw, ch), oldFace, oldFace.Rect.Min, draw.Src)
		draw.Draw(d.gpuUI.clock.flipAtlas, image.Rect(ax+cw, 0, ax+2*cw, ch), newFace, newFace.Rect.Min, draw.Src)
		params[3+2*i] = [4]float32{float32(sl.rect.Min.X), float32(sl.rect.Min.Y), float32(sl.rect.Max.X), float32(sl.rect.Max.Y)}
		params[4+2*i] = [4]float32{float32(ax), float32(ax + cw), float32(cw), float32(ch)}
		ax += 2 * cw
	}

	if err := d.dev.SetFXTexture(fxTexList, d.gpuUI.clock.flipAtlas, true, 0, 0); err != nil {
		slog.Warn("gpu ui: flip atlas upload failed", "err", err)
		return 0, false
	}
	d.gpuUI.claimSlot(fxTexList, fxOwnerFlip)

	rem := flipFor - now.Sub(r.flip.at)
	if rem < 16*time.Millisecond {
		rem = 16 * time.Millisecond
	}
	everyMs := uint32(fxScrollStepMs) // 60 fps self-timed GPU card flip
	untilMs := uint32(rem.Milliseconds()) + 100
	top := max(brightestRGBAFast(r.dst), brightestRGBAFast(d.gpuUI.clock.flipAtlas))
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
	}
	if !d.dev.PresentFX(false, fxProgFlip, params, 1<<fxTexList, everyMs, untilMs, top) {
		return 0, false
	}
	d.gpuUI.clock.flipGen = gen
	d.gpuUI.clock.flipAt = r.flip.at
	d.gpuUI.clock.flipActive = true
	d.gpuUI.markCanvasFresh(gen, d.dev.CanvasSeq(), gpuSlideBackdropOK(s))
	d.gpuUI.setCanvasHeaderMeta(s)
	d.gpuUI.setCanvasClockMeta(false, s.now.Truncate(time.Minute))
	d.gpuUI.setCanvasUnderKey(s, d.r.dst.Rect)
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return rem + 20*time.Millisecond, true
}
