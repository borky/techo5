//go:build spot

package display

import (
	"fmt"
	"image"
	"log/slog"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only P2.12 Echo Spot (480x480 round display) GPU UI accelerator:
//   - Slot 0 (fxSpotProgCue, FXPresent): 60 fps circular Cue Rim (listening breath, thinking
//     90-deg sweeping arc, replying steady, night clock soft red rim) over cached canvas_tex.
//   - Slot 1 (fxSpotProgTurn, FXPresent): 60 fps round Turn visualizers (Bars, Orb, Wave with
//     Spot's 0.22 horizontal ends fade) over direct-paint hole-punched t0 (ground + rim + circular
//     words) and 128-byte 32x1 t1 bands texture.
//
// Zero vendor assumptions: runs on any GLES 2.0 helper (including clamped Mesa llvmpipe).

const (
	fxSpotProgCue  uint32 = 0
	fxSpotProgTurn uint32 = 1

	fxSpotTexPage  uint32 = 0
	fxSpotTexBands uint32 = 1
)

// fxSpotCueShader animates the circular Cue rim over canvas_tex at 60 fps.
//
//	p[0] = (mode, rIn, rOut, tOffSec)
//	       mode: 0=listening breath, 1=thinking 90-deg sweep, 2=replying steady, 3=night red breath
//	p[1] = (colR, colG, colB, darkUnderlay)  -- darkUnderlay >= 0.5 draws 0xb0 dark ring under rim
//	p[2] = (trackR, trackG, trackB, 0)
const fxSpotCueShader = `
vec3 fx(vec2 c) {
	vec3 col = page(c);
	vec2 ctr = csize * 0.5;
	vec2 dv = c - ctr;
	float r = length(dv);
	float rIn = p[0].y;
	float rOut = p[0].z;

	if (p[1].w >= 0.5 && r >= rIn - 6.0 && r <= csize.x * 0.5 + 1.0) {
		float ua = clamp(r - (rIn - 5.5), 0.0, 1.0) * clamp(csize.x * 0.5 + 0.5 - r, 0.0, 1.0);
		col = mix(col, vec3(0.0), ua * (176.0 / 255.0));
	}

	if (r < rIn - 1.0 || r > rOut + 1.0) {
		return col;
	}
	float cov = clamp(r - (rIn - 0.5), 0.0, 1.0) * clamp((rOut + 0.5) - r, 0.0, 1.0);
	float mode = p[0].x;
	float t = since + p[0].w;
	vec3 rimCol = p[1].rgb;

	if (mode < 0.5 || mode >= 2.5) {
		float pulse = 0.55 + 0.45 * sin(t * (1000.0 / 180.0));
		return mix(col, rimCol * pulse, cov);
	}
	if (mode < 1.5) {
		float a = atan(dv.x, -dv.y);
		if (a < 0.0) a += 6.2831853;
		float start = mod(t * (1000.0 / 300.0), 6.2831853);
		float rel = a - start;
		if (rel < 0.0) rel += 6.2831853;
		vec3 cUse = (rel <= 1.5707963) ? rimCol : p[2].rgb;
		return mix(col, cUse, cov);
	}
	return mix(col, rimCol, cov);
}
`

// fxSpotTurnShader drives Echo Spot's Bars, Orb, and Wave turn visualizers at 60 fps over t0
// (cached ground + static rim + circular words) and t1 (32x1 audio bands), plus optional live
// listening/thinking circular rim overlay in p[4..6] so the rim never freezes while cached.
//
//	Mode 0 (Bars): p[0]=(0, x0, y0, x1), p[1]=(y1, night, 0, 0), p[2]=(groundRGB, 0)
//	Mode 1 (Orb):  p[0]=(1, x0, y0, x1), p[1]=(y1, thinking, tOff, energy), p[2]=(coreRGB,0), p[3]=(glowRGB,0)
//	Mode 2 (Wave): p[0]=(2, x0, y0, x1), p[1]=(y1, night, tOff, pad), p[2]=(fadeFrac, 0, 0, 0)
//	Rim overlay:   p[4]=(rimMode, rIn, rOut, tOff) -- 0=baked in t0, 1=listening breath, 2=thinking 90-deg sweep
//	               p[5]=(rimR, rimG, rimB, 0), p[6]=(trackR, trackG, trackB, 0)
const fxSpotTurnShader = `
vec3 spotApplyTurnRim(vec2 c, vec3 col) {
	float rm = p[4].x;
	if (rm < 0.5) return col;
	vec2 dv = c - csize * 0.5;
	float r = length(dv);
	float rIn = p[4].y;
	float rOut = p[4].z;
	if (r < rIn - 1.0 || r > rOut + 1.0) return col;
	float cov = clamp(r - (rIn - 0.5), 0.0, 1.0) * clamp((rOut + 0.5) - r, 0.0, 1.0);
	float t = since + p[4].w;
	if (rm < 1.5) {
		float pulse = 0.55 + 0.45 * sin(t * (1000.0 / 180.0));
		return mix(col, p[5].rgb * pulse, cov);
	}
	float a = atan(dv.x, -dv.y);
	if (a < 0.0) a += 6.2831853;
	float start = mod(t * (1000.0 / 300.0), 6.2831853);
	float rel = a - start;
	if (rel < 0.0) rel += 6.2831853;
	vec3 cUse = (rel <= 1.5707963) ? p[5].rgb : p[6].rgb;
	return mix(col, cUse, cov);
}

vec3 spotEqCol(float t, float night) {
	if (night >= 0.5) {
		return mix(vec3(110.0, 10.0, 10.0), vec3(255.0, 60.0, 40.0), t) / 255.0;
	}
	vec3 g = vec3(57.0, 211.0, 83.0) / 255.0;
	vec3 y = vec3(245.0, 213.0, 71.0) / 255.0;
	vec3 r = vec3(255.0, 77.0, 77.0) / 255.0;
	if (t < 0.65) return mix(g, y, t / 0.65);
	return mix(y, r, (t - 0.65) / 0.35);
}

vec3 spotWaveCol(float u, float t, float night) {
	if (night >= 0.5) {
		float f = mod(u * 2.7, 4.0);
		vec3 n0 = vec3(0.431, 0.031, 0.031);
		vec3 n1 = vec3(0.745, 0.098, 0.078);
		vec3 n2 = vec3(1.000, 0.235, 0.137);
		vec3 n3 = vec3(0.588, 0.059, 0.196);
		if (f < 1.0) return mix(n0, n1, f);
		if (f < 2.0) return mix(n1, n2, f - 1.0);
		if (f < 3.0) return mix(n2, n3, f - 2.0);
		return mix(n3, n0, f - 3.0);
	}
	float f = mod(fract(t / 30.0) * 6.0 + u * 2.7, 6.0);
	vec3 s0 = vec3(1.000, 0.588, 0.157);
	vec3 s1 = vec3(1.000, 0.196, 0.549);
	vec3 s2 = vec3(0.667, 0.235, 1.000);
	vec3 s3 = vec3(0.157, 0.588, 1.000);
	vec3 s4 = vec3(0.000, 0.902, 0.784);
	vec3 s5 = vec3(0.353, 1.000, 0.471);
	if (f < 1.0) return mix(s0, s1, f);
	if (f < 2.0) return mix(s1, s2, f - 1.0);
	if (f < 3.0) return mix(s2, s3, f - 2.0);
	if (f < 4.0) return mix(s3, s4, f - 3.0);
	if (f < 5.0) return mix(s4, s5, f - 4.0);
	return mix(s5, s0, f - 5.0);
}

float spotStrand(float dy, float u2pi, float t, float amp, float f1, float f2, float ph, float sp, float spread, float bright) {
	float y = amp * spread * (0.75 * sin(f1 * u2pi + ph + sp * t) + 0.25 * sin(f2 * u2pi + 1.7 * ph + 1.3 * sp * t));
	float d = abs(dy - y);
	return bright * (exp(-d * d * 0.22) + 0.28 * exp(-d * d * 0.0075));
}

vec3 fx(vec2 c) {
	vec3 col = texture2D(t0, c / csize).rgb;
	float mode = p[0].x;
	float x0 = p[0].y;
	float y0 = p[0].z;
	float x1 = p[0].w;
	float y1 = p[1].x;

	if (mode < 0.5) {
		float sh = (y1 - y0) / 18.0;
		float reflH = sh * 2.4;
		if (c.x >= x0 && c.x < x1 && c.y >= y0 && c.y < y1 + reflH) {
			float bx = (c.x - x0) / max(x1 - x0, 1.0) * 32.0;
			float ci = floor(bx);
			float cx = fract(bx);
			if (cx >= 0.11 && cx <= 0.89) {
				vec4 b = texture2D(t1, vec2((ci + 0.5) / 32.0, 0.5));
				float lit = floor(b.r * 18.0 + 0.5);
				float pk = floor(b.g * 18.0 + 0.5);
				vec3 gnd = p[2].rgb;
				if (c.y < y1) {
					float fy = (y1 - c.y) / sh;
					float k = floor(fy);
					float cy = fract(fy);
					if (cy >= 0.14 && cy <= 0.86) {
						vec3 sc = spotEqCol(k / 17.0, p[1].y);
						if (k < lit) col = sc;
						else if (k == pk - 1.0 && pk > lit) col = mix(sc, vec3(1.0), 0.35);
						else col = mix(gnd, sc, 0.10);
					}
				} else {
					float ry = (c.y - y1) / sh;
					float rk = floor(ry);
					float rc = fract(ry);
					if (rk < 2.0 && rc >= 0.14 && rc <= 0.86) {
						vec3 sc = spotEqCol(rk / 17.0, p[1].y);
						float rf = rk < 0.5 ? 0.20 : 0.08;
						if (rk >= lit) rf /= 3.0;
						col = mix(gnd, sc, rf);
					}
				}
			}
		}
		return spotApplyTurnRim(c, col);
	}
	if (mode < 1.5) {
		vec2 ctr = vec2((x0 + x1) * 0.5, (y0 + y1) * 0.5);
		float bh = max(y1 - y0, 1.0);
		float e = p[1].w;
		if (p[1].y >= 0.5) e = 0.25 + 0.15 * sin((since + p[1].z) * 2.4);
		float base = bh * 0.26;
		float r0 = base * (0.75 + 0.6 * e);
		float reach = min(r0 * 3.0, bh * 0.5 + base);
		vec2 dv = c - ctr;
		float d = length(dv);
		if (d <= reach) {
			float edge = r0;
			float q0 = d / max(r0, 1.0);
			if (q0 > 0.8 && q0 < 1.25 && d > 0.001) {
				float u = (atan(dv.y, dv.x) + 3.14159265) / 6.2831853;
				edge *= 1.0 + 0.12 * texture2D(t1, vec2(clamp(u, 0.0, 0.999), 0.5)).r;
			}
			float q = d / max(edge, 1.0);
			if (q < 1.0) col = mix(p[2].rgb, p[3].rgb, q * q);
			else {
				float f = (q - 1.0) * 3.2;
				col = mix(col, p[3].rgb, clamp((0.55 + 0.35 * e) / (1.0 + f * f), 0.0, 1.0));
			}
		}
		return spotApplyTurnRim(c, col);
	}
	// Mode 2: Spot Wave with horizontal fade at band ends (0.22).
	float pad = p[1].w;
	if (c.x < x0 || c.x >= x1 || c.y < y0 - pad || c.y >= y1 + pad) {
		return spotApplyTurnRim(c, col);
	}
	float t = since + p[1].z;
	float u = (c.x - x0) / max(x1 - x0, 1.0);
	float e = texture2D(t1, vec2(clamp(u, 0.0, 1.0), 0.5)).r;
	float taper = pow(max(sin(3.14159265 * u), 0.0), 0.7);
	float fadeFrac = max(p[2].x, 0.001);
	float f = min(1.0, min(u / fadeFrac, (1.0 - u) / fadeFrac));
	float endFade = f * f * (3.0 - 2.0 * f);
	float full = max((y1 - y0) * 0.46, 1.0);
	float amp = full * taper * (0.07 + 0.93 * e);
	float dy = c.y - (y0 + y1) * 0.5;
	float u2pi = 6.2831853 * u;

	float w = 0.0;
	w += spotStrand(dy, u2pi, t, amp, 2.35, 5.4, 0.40, 0.72, 0.96, 0.72);
	w += spotStrand(dy, u2pi, t, amp, 2.85, 6.3, 1.65, 1.08, 0.82, 0.52);
	w += spotStrand(dy, u2pi, t, amp, 3.30, 7.1, 2.90, 0.86, 0.68, 0.48);
	w += spotStrand(dy, u2pi, t, amp, 2.55, 5.9, 4.10, 1.32, 0.56, 0.64);
	w += spotStrand(dy, u2pi, t, amp, 3.65, 7.7, 5.20, 0.96, 0.44, 0.44);
	w += spotStrand(dy, u2pi, t, amp, 3.05, 6.8, 0.95, 1.42, 0.36, 0.42);
	float haloSig2 = max(amp * amp * 0.34, 36.0);
	w += 0.36 * (0.25 + 0.75 * e) * taper * exp(-dy * dy / (2.0 * haloSig2));

	float coreY = amp * 0.12 * sin(3.0 * u2pi + 1.2 + 0.8 * t);
	float coreD = abs(dy - coreY);
	float coreS = clamp(amp / full, 0.0, 1.0) * (0.95 * exp(-coreD * coreD * 0.26) + 0.24 * exp(-coreD * coreD * 0.012));

	float vFade = smoothstep(0.0, max(pad, 1.0), c.y - (y0 - pad)) * smoothstep(0.0, max(pad, 1.0), (y1 + pad) - c.y);
	vec3 wcol = spotWaveCol(u, t, p[1].y);
	vec3 acc = (wcol * w + mix(vec3(1.0), wcol, 0.35) * coreS) * (endFade * vFade);
	return spotApplyTurnRim(c, clamp(col + acc, 0.0, 1.0));
}
`

type gpuSpotState struct {
	progGen  uint64
	disabled uint64
	cueOK    bool
	turnOK   bool

	cueBaseOK  bool
	cueBaseKey string
	cueSeq     uint64
	cueTop     int

	turnGen   uint64
	turnKey   string
	turnTop   int
	bandsImg  *image.RGBA
	turnOwned bool
}

func (g *gpuSpotState) ensurePrograms(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := dev.GPUFXGen()
	if gen == 0 || gen == g.disabled {
		return 0
	}
	if g.progGen == gen {
		return gen
	}
	if capper, ok := dev.(interface{ GPUCaps() gpu.Caps }); ok {
		if c := capper.GPUCaps(); c.ABIVersion > 0 && !c.HasHighPFrag() {
			g.disabled = gen
			return 0
		}
	}
	g.progGen, g.cueOK, g.turnOK, g.cueBaseOK, g.turnGen, g.turnOwned = 0, false, false, false, 0, false
	if err := dev.SetFXProgram(fxSpotProgCue, gpu.FXPresent, fxSpotCueShader); err != nil {
		slog.Warn("gpu spot: cue shader failed; using CPU", "err", err)
	} else {
		g.cueOK = true
	}
	if err := dev.SetFXProgram(fxSpotProgTurn, gpu.FXPresent, fxSpotTurnShader); err != nil {
		slog.Warn("gpu spot: turn shader failed; using CPU", "err", err)
	} else {
		g.turnOK = true
	}
	if !g.cueOK && !g.turnOK {
		g.disabled = gen
		return 0
	}
	g.progGen = gen
	return gen
}

func (g *gpuSpotState) resetTurn(dev interface{ ReleaseFXTexture(uint32) }) {
	if !g.turnOwned && g.turnGen == 0 {
		return
	}
	g.turnGen, g.turnKey, g.turnOwned = 0, "", false
	if dev != nil {
		dev.ReleaseFXTexture(fxSpotTexPage)
		dev.ReleaseFXTexture(fxSpotTexBands)
	}
}

func gpuSpotCueBlocked(s roundScene) bool {
	if !cueFace(s) || !cueLit(s.cue) || s.muted || s.failed != "" || s.press.on ||
		s.cameraLive || s.listening || s.addonListening || s.showCamera || s.showVideo ||
		s.showVolume || s.menuOpen || s.sheetOpen || s.showDash || s.firstRunUp || s.pin.open ||
		s.setupAsking || s.portal != nil || s.showVideoAsk || s.photoHide != nil ||
		s.eq != nil || s.addonPage != nil || s.turnOver || s.btPairing || s.notifyPulse > 0 ||
		s.call.Phase != phone.Idle || s.ringing.any() || s.sky != fxNone || (s.artFx != fxNone && !s.artFx.calm()) {
		return true
	}
	if (s.slideshow != nil || s.slideshowScreensaver != nil) && home.Get().SlideshowTransitioning() {
		return true
	}
	return false
}

func gpuSpotTurnBlocked(s roundScene) bool {
	return s.eq == nil || s.phase == "idle" || s.muted || s.press.on ||
		s.cameraLive || s.listening || s.addonListening || s.showCamera || s.showVideo ||
		s.showVolume || s.menuOpen || s.sheetOpen || s.showDash || s.firstRunUp || s.pin.open ||
		s.setupAsking || s.portal != nil || s.showVideoAsk || s.photoHide != nil ||
		s.showNotification || s.showReminder || s.showAnnouncement || s.showAlert ||
		s.announceRecording || s.btPairing || s.call.Phase != phone.Idle || s.ringing.any() ||
		s.addonPage != nil
}

// tryGPUSpot drives Echo Spot's 60 fps circular Cue rim and Bars/Orb/Wave turn visualizers on GPU.
func (d *Display) tryGPUSpot(s roundScene, now time.Time) (time.Duration, bool) {
	if d.dev == nil || d.r == nil || len(d.shots) > 0 {
		d.gpuSpot.cueBaseOK = false
		return 0, false
	}
	if next, ok := d.tryGPUSpotCue(s, now); ok {
		return next, true
	}
	if next, ok := d.tryGPUSpotTurnVis(s, now); ok {
		return next, true
	}
	d.gpuSpot.resetTurn(d.dev)
	return 0, false
}

func (d *Display) tryGPUSpotCue(s roundScene, now time.Time) (time.Duration, bool) {
	if gpuSpotCueBlocked(s) || d.r.packOverViewFor(s) != nil {
		d.gpuSpot.cueBaseOK = false
		return 0, false
	}
	gen := d.gpuSpot.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuSpot.cueOK {
		return 0, false
	}
	d.gpuSpot.resetTurn(d.dev)

	key := fmt.Sprintf("scue|%d|%s|%s|%s|%.3f|%v|%v|%v|%p|%p|%s|%s|%s|%v|%v",
		s.now.Unix(), s.cue, s.heard, s.reply, s.said, s.nightClockFace(),
		s.nowPlaying, s.sunrise > 0, s.slideshow, s.slideshowScreensaver,
		s.radio.Title, s.radio.Artist, s.linkDown, s.style.style(), s.noIdleRing)

	skipCanvas := d.gpuSpot.cueBaseOK && d.gpuSpot.cueBaseKey == key && d.dev.CanvasSeq() == d.gpuSpot.cueSeq
	if !skipCanvas {
		d.r.draw(s)
		d.pressUnshown(s.press, d.r.press.shown)
		d.mu.Lock()
		d.callShown = d.r.callDrawn
		d.mu.Unlock()
		d.gpuSpot.cueTop = 255
	}
	plain := s.nightClockFace() || s.muted || s.cameraLive || s.addonListening
	unskinned(d.dev, plain)

	var mode float32
	rIn, rOut := float32(rimIn), float32(rimOut)
	col := colListening
	// d.r.draw(s) -> turnCue already bakes the 0xb0 dark underlay ring onto canvas_tex over
	// photos/sunrise, so keep darkUnder=0 here to avoid darkening it twice.
	const darkUnder float32 = 0
	if s.nightClockFace() {
		mode = 3
		rIn = float32(rimOut - mutedSoftWidth)
		col = nightRed
	} else {
		switch s.cue {
		case "listening":
			mode = 0
			col = colListening
		case "thinking":
			mode = 1
			col = colThinking
		default:
			mode = 2
			col = colReplying
		}
	}
	tOff := float32(float64(now.UnixMilli()%600000) / 1000.0)
	params := [][4]float32{
		{mode, rIn, rOut, tOff},
		{float32(col.R) / 255, float32(col.G) / 255, float32(col.B) / 255, darkUnder},
		{float32(colTrack.R) / 255, float32(colTrack.G) / 255, float32(colTrack.B) / 255, 0},
	}

	nextWait := now.Truncate(idleFrame).Add(idleFrame).Sub(now)
	if nextWait < 33*time.Millisecond {
		nextWait = 33 * time.Millisecond
	}
	everyMs := uint32(16)
	untilMs := uint32(nextWait.Milliseconds()) + 120
	if mode == 2 {
		everyMs, untilMs = 0, 0
	}
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, 33*time.Millisecond)
	}
	if !d.dev.PresentFX(skipCanvas, fxSpotProgCue, params, 0, everyMs, untilMs, d.gpuSpot.cueTop) {
		d.gpuSpot.cueBaseOK = false
		return 0, false
	}
	d.gpuSpot.cueBaseOK = true
	d.gpuSpot.cueBaseKey = key
	d.gpuSpot.cueSeq = d.dev.CanvasSeq()
	return nextWait, true
}

func (d *Display) tryGPUSpotTurnVis(s roundScene, now time.Time) (time.Duration, bool) {
	if gpuSpotTurnBlocked(s) || d.r.packOverViewFor(s) != nil || addonTurnPack(s.eq.style) != nil {
		return 0, false
	}
	isWave := s.eq.wave || s.eq.style == "wave"
	isBars := !isWave && (s.eq.style == "" || s.eq.style == "bars")
	isOrb := !isWave && s.eq.style == "orb"
	if !isBars && !isOrb && !isWave {
		return 0, false
	}
	gen := d.gpuSpot.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuSpot.turnOK {
		return 0, false
	}

	r := d.r
	r.useFont()
	styleTag := "bars"
	if isOrb {
		styleTag = "orb"
	} else if isWave {
		styleTag = "wave"
	}
	// Listening/thinking rims animate in fxSpotTurnShader so t0 never freezes the breath or sweep.
	liveRim := s.failed == "" && (s.phase == "listening" || s.phase == "thinking")
	var timerSig string
	if !liveRim && s.failed == "" && s.phase != "replying" && len(s.timers) > 0 && s.timers[0].Total > 0 {
		timerSig = fmt.Sprintf("%d/%d", int64(s.timers[0].Left/time.Second), int64(s.timers[0].Total/time.Second))
	}
	bgKey := fmt.Sprintf("sturn|%s|%s|%s|%s|%s|%.3f|%v|%s|%v|%v|%s|%d|%s",
		styleTag, s.phase, s.heard, s.reply, s.failed, s.said, s.eq.night, s.linkDown, s.noIdleRing,
		r.faceKey(), screenLang(), r.textSize, timerSig)

	if d.gpuSpot.turnGen != gen || d.gpuSpot.turnKey != bgKey || !d.gpuSpot.turnOwned {
		_, err := d.dev.PaintFXSurface(fxSpotTexPage, side, side, image.Rect(0, 0, side, side), false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			r.dst = dst
			fillCanvas(r.dst, colBackground)
			if !liveRim {
				r.rim(s)
			}
			// Draw only the words portion of turnFace without painting the CPU visualizer.
			y := turnWordsTop
			switch s.phase {
			case "listening":
				r.centered(r.body, tr("ui_listening_turn"), y, colListening)
			case "thinking":
				r.centered(r.body, tr("ui_thinking_turn"), y, colThinking)
				y += 36
				fallthrough
			default:
				if s.phase != "listening" {
					answer := s.reply != "" && (s.phase == "replying" || s.phase == "lingering")
					if s.heard != "" {
						lines := 2
						if answer || s.failed != "" {
							lines = 1
						}
						y = r.paragraph(r.small, "“"+s.heard+"”", y, colDim, lines)
						y += 6
					}
					if s.failed != "" {
						r.failedWords(s, y)
					} else if answer {
						r.replyParagraph(r.body, s.reply, y, colText, 3, s.said)
					}
				}
			}
			d.gpuSpot.turnTop = 255
			r.dst = origDst
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu spot: turn bg paint failed", "err", err)
			return 0, false
		}
		d.gpuSpot.turnGen = gen
		d.gpuSpot.turnKey = bgKey
		d.gpuSpot.turnOwned = true
	}

	if d.gpuSpot.bandsImg == nil {
		d.gpuSpot.bandsImg = image.NewRGBA(image.Rect(0, 0, eqBands, 1))
	}
	for c := 0; c < eqBands; c++ {
		var lv, pk float64
		if c < len(s.eq.level) {
			lv = min(max(s.eq.level[c], 0), 1)
		}
		if c < len(s.eq.peak) {
			pk = min(max(s.eq.peak[c], 0), 1)
		}
		off := c * 4
		d.gpuSpot.bandsImg.Pix[off] = uint8(lv*255 + 0.5)
		d.gpuSpot.bandsImg.Pix[off+1] = uint8(pk*255 + 0.5)
		d.gpuSpot.bandsImg.Pix[off+2] = 0
		d.gpuSpot.bandsImg.Pix[off+3] = 255
	}
	if err := d.dev.SetFXTexture(fxSpotTexBands, d.gpuSpot.bandsImg, isWave, 0, 0); err != nil {
		slog.Warn("gpu spot: turn bands upload failed", "err", err)
		return 0, false
	}

	var params [][4]float32
	var everyMs, untilMs uint32
	nextWait := eqFrame
	switch {
	case isBars:
		var nightF float32
		if s.eq.night {
			nightF = 1
		}
		b := turnBarsBand
		params = [][4]float32{
			{0, float32(b.Min.X), float32(b.Min.Y), float32(b.Max.X)},
			{float32(b.Max.Y), nightF, 0, 0},
			{float32(colBackground.R) / 255, float32(colBackground.G) / 255, float32(colBackground.B) / 255, 0},
			{0, 0, 0, 0},
		}
	case isOrb:
		core, glow := orbColors(s.eq.phase, s.eq.night)
		e := turnEnergy(s.eq)
		var thinkingF float32
		tOff := float32(float64(now.UnixMilli()%100000) / 1000.0)
		if s.eq.phase == "thinking" {
			thinkingF = 1
			everyMs = 16
			untilMs = 200
		}
		nextWait = waveFrame
		b := turnWaveBand
		params = [][4]float32{
			{1, float32(b.Min.X), float32(b.Min.Y), float32(b.Max.X)},
			{float32(b.Max.Y), thinkingF, tOff, float32(e)},
			{float32(core.R) / 255, float32(core.G) / 255, float32(core.B) / 255, 0},
			{float32(glow.R) / 255, float32(glow.G) / 255, float32(glow.B) / 255, 0},
		}
	default:
		var nightF float32
		if s.eq.night {
			nightF = 1
		}
		tOff := float32(float64(now.UnixMilli()%100000) / 1000.0)
		if !(s.phase == "lingering" && s.eq.quiet) {
			everyMs = 16
			untilMs = 120
		}
		b := turnWaveBand
		params = [][4]float32{
			{2, float32(b.Min.X), float32(b.Min.Y), float32(b.Max.X)},
			{float32(b.Max.Y), nightF, tOff, float32(turnWavePad)},
			{0.22, 0, 0, 0},
			{0, 0, 0, 0},
		}
	}
	// Append live listening/thinking circular rim parameters (p[4..6]).
	var rimMode float32
	rimCol := colListening
	if liveRim {
		if s.phase == "listening" {
			rimMode = 1
			rimCol = colListening
		} else {
			rimMode = 2
			rimCol = colThinking
		}
		if everyMs == 0 {
			everyMs = 16
			untilMs = 120
		}
	}
	rimTOff := float32(float64(now.UnixMilli()%600000) / 1000.0)
	params = append(params,
		[4]float32{rimMode, float32(rimIn), float32(rimOut), rimTOff},
		[4]float32{float32(rimCol.R) / 255, float32(rimCol.G) / 255, float32(rimCol.B) / 255, 0},
		[4]float32{float32(colTrack.R) / 255, float32(colTrack.G) / 255, float32(colTrack.B) / 255, 0},
	)
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, 33*time.Millisecond)
	}
	unskinned(d.dev, false)
	reads := uint32((1 << fxSpotTexPage) | (1 << fxSpotTexBands))
	if !d.dev.PresentFX(true, fxSpotProgTurn, params, reads, everyMs, untilMs, d.gpuSpot.turnTop) {
		return 0, false
	}
	// Mirror roundRenderer.draw(s) tap-state cleanup so stale clock/camera/caption hit targets
	// cannot intercept taps during a GPU turn frame.
	r.callDrawn, r.artDrawn = false, false
	r.clearAlertTaps()
	r.clearCameraSoundTap()
	r.publishCameraTaps()
	r.setCaptionsAt(image.Rectangle{})
	r.addonForget(&r.addon, true, true)
	r.addonForgetFace(&r.addon, true)
	r.seekBars.begin()
	r.seekBars.publish()
	r.zmu.Lock()
	r.videoZones = nil
	r.secrets = r.secrets[:0]
	r.zmu.Unlock()
	d.mu.Lock()
	d.callShown = false
	d.mu.Unlock()
	d.gpuSpot.cueBaseOK = false
	if s.phase == "lingering" && s.eq.quiet {
		return time.Until(now.Truncate(idleFrame).Add(idleFrame)), true
	}
	return nextWait, true
}
