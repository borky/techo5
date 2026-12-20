//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"image/draw"
	"log/slog"
	"math"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
)

// Fork-only GPU clock shaders:
//   - fxGlowShader: GPU Lissajous glow field (exact match to glow.go, with exact full-Unix phases
//     computed in float64 on Go so blobs never jump on GPU<->CPU transitions or midnight UTC)
//     composited under a cached premultiplied clock foreground (t2).
//   - fxFlipShader: 60 fps GPU cosine-folded flip-clock card turns (up to 5 cards simultaneously)
//     using pre-rendered cached card faces packed into an atlas (t1) over canvas_tex.

// fxGlowShader uniforms:
//
//	p[0] = (groundR, groundG, groundB, 0)
//	p[1] = (col0R, col0G, col0B, 0)
//	p[2] = (col1R, col1G, col1B, 0)
//	p[3] = (col2R, col2G, col2B, 0)
//	p[4] = (px0, py0, px1, py1) -- initial radians for blobs 0 and 1 at since=0
//	p[5] = (px2, py2, px3, py3) -- initial radians for blobs 2 and 3 at since=0
const fxGlowShader = `
vec3 fx(vec2 c) {
	float t = since;
	vec2 uv = c / csize;
	float asp = csize.x / max(csize.y, 1.0);

	// 4 Lissajous blobs matching glow.go's periods, phases, sizes and color indices.
	vec2 b0 = vec2(0.5 + 0.38 * sin(p[4].x + 6.2831853 * t / 97.0),  0.5 + 0.36 * sin(p[4].y + 6.2831853 * t / 131.0));
	vec2 b1 = vec2(0.5 + 0.38 * sin(p[4].z + 6.2831853 * t / 151.0), 0.5 + 0.36 * sin(p[4].w + 6.2831853 * t / 89.0));
	vec2 b2 = vec2(0.5 + 0.38 * sin(p[5].x + 6.2831853 * t / 173.0), 0.5 + 0.36 * sin(p[5].y + 6.2831853 * t / 113.0));
	vec2 b3 = vec2(0.5 + 0.38 * sin(p[5].z + 6.2831853 * t / 211.0), 0.5 + 0.36 * sin(p[5].w + 6.2831853 * t / 157.0));

	vec2 d0 = (uv - b0) * vec2(asp, 1.0);
	vec2 d1 = (uv - b1) * vec2(asp, 1.0);
	vec2 d2 = (uv - b2) * vec2(asp, 1.0);
	vec2 d3 = (uv - b3) * vec2(asp, 1.0);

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
	glowGen    uint64
	glowKey    string
	glowImg    *image.RGBA
	glowPortal image.Rectangle
	glowTop    int

	flipGen    uint64
	flipAt     time.Time
	flipAtlas  *image.RGBA
	flipActive bool
}

func (d *Display) releaseGlow(dev interface{ ReleaseFXTexture(uint32) }) {
	if d.gpuUI.clock.glowImg == nil && d.gpuUI.texOwner[fxTexOverlay] != fxOwnerGlow {
		return
	}
	d.gpuUI.clock.glowImg = nil
	d.gpuUI.clock.glowKey = ""
	d.gpuUI.clock.glowGen = 0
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

// glowBlobPhases computes the 8 exact initial radians (x, y for each of the 4 Lissajous blobs in
// glow.go) at tSec in float64 modulo 2*pi so the GPU shader matches CPU glowField with zero jump
// across GPU<->CPU switches or midnight UTC.
func glowBlobPhases(tSec float64) (p4, p5 [4]float32) {
	const twoPi = 2 * math.Pi
	ph := func(period, off float64) float32 {
		return float32(math.Mod(twoPi*tSec/period+off, twoPi))
	}
	p4 = [4]float32{
		ph(glowBlobs[0].periodX, glowBlobs[0].phase),
		ph(glowBlobs[0].periodY, glowBlobs[0].phase*1.3),
		ph(glowBlobs[1].periodX, glowBlobs[1].phase),
		ph(glowBlobs[1].periodY, glowBlobs[1].phase*1.3),
	}
	p5 = [4]float32{
		ph(glowBlobs[2].periodX, glowBlobs[2].phase),
		ph(glowBlobs[2].periodY, glowBlobs[2].phase*1.3),
		ph(glowBlobs[3].periodX, glowBlobs[3].phase),
		ph(glowBlobs[3].periodY, glowBlobs[3].phase*1.3),
	}
	return p4, p5
}

// tryGPUGlowClock animates the Glow clock style's Lissajous blobs on the Mali-T720 at 15 fps with
// ~0% CPU, caching the premultiplied clock foreground in t2 across the whole minute (when no timer
// or call is active).
func (d *Display) tryGPUGlowClock(s scene, now time.Time) (time.Duration, bool) {
	if d.dev == nil || d.r == nil || len(d.shots) > 0 || s.press.on || s.slideshow != nil ||
		s.style.style() != styleGlow || s.phase != "idle" || s.nowPlaying || s.strip ||
		s.showDash || s.showSheet || s.showDrawer || s.showWeather || s.showCalendar ||
		s.showDeck || s.showCamera || s.showAlert || s.showCast || s.showRadar || s.eq != nil ||
		s.addonPage != nil || s.addonFace != nil || s.custom.name != "" || s.sunrise > 0 ||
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

	if d.gpuUI.clock.glowGen != gen || d.gpuUI.clock.glowKey != fgKey || d.gpuUI.clock.glowImg == nil ||
		d.gpuUI.texOwner[fxTexOverlay] != fxOwnerGlow {
		if d.gpuUI.clock.glowImg == nil || d.gpuUI.clock.glowImg.Rect != r.dst.Rect {
			d.gpuUI.clock.glowImg = image.NewRGBA(r.dst.Rect)
		}
		origDst := r.dst
		r.dst = d.gpuUI.clock.glowImg
		r.transparentGround = true
		r.draw(s)
		r.transparentGround = false
		d.gpuUI.clock.glowPortal = r.portalPillAt()
		r.dst = origDst

		if err := d.dev.SetFXTexture(fxTexOverlay, d.gpuUI.clock.glowImg, false, 0, 0); err != nil {
			slog.Warn("gpu ui: glow foreground upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexOverlay, fxOwnerGlow)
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
		d.gpuUI.clock.glowTop = max(brightestRGBAFast(d.gpuUI.clock.glowImg), bgMax)
	}

	c2 := lerp(dim, amber, 0.3)
	p4, p5 := glowBlobPhases(float64(time.Now().UnixMilli()) / 1000.0)
	params := [][4]float32{
		{float32(walnut.R) / 255, float32(walnut.G) / 255, float32(walnut.B) / 255, 0},
		{float32(amber.R) / 255, float32(amber.G) / 255, float32(amber.B) / 255, 0},
		{float32(ember.R) / 255, float32(ember.G) / 255, float32(ember.B) / 255, 0},
		{float32(c2.R) / 255, float32(c2.G) / 255, float32(c2.B) / 255, 0},
		p4,
		p5,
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
	everyMs := uint32(66) // ~15 fps smooth slow drift with low memory-bandwidth/power cost
	untilMs := uint32(nextWait.Milliseconds()) + 200
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	if !d.dev.PresentFX(true, fxProgGlow, params, 1<<fxTexOverlay, everyMs, untilMs, d.gpuUI.clock.glowTop) {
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
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return rem + 20*time.Millisecond, true
}
