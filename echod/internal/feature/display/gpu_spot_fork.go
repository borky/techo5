//go:build spot

package display

import (
	"fmt"
	"image"
	"log/slog"
	"math"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only P2.12 + P3 Echo Spot (480x480 round display) GPU UI accelerator:
//   - Slot 0 (fxSpotProgCue, FXPresent): 60 fps circular Cue Rim (listening breath, thinking
//     90-deg sweeping arc, replying steady, night clock soft red rim) over cached canvas_tex.
//   - Slot 1 (fxSpotProgTurn, FXPresent): 60 fps round Turn visualizers (Bars, Orb, Wave with
//     Spot's 0.22 horizontal ends fade) + live listening/thinking circular rim over hole-punched
//     t0 (ground + static rim + circular words) and 128-byte 32x1 t1 bands texture.
//   - Slot 2 (fxSpotProgScroll, FXPresent): 60 fps smooth scrolling for Spot Settings cards and
//     Spot Drawn Dashboard over hole-punched t0 (static chrome / background + rim) and hole-punched
//     t1 (scrollable content strip with edge fades, scrollbar thumb, and optional rim mask).
//
// Zero vendor assumptions: runs on any GLES 2.0 helper (including clamped Mesa llvmpipe).

const (
	fxSpotProgCue    uint32 = 0
	fxSpotProgTurn   uint32 = 1
	fxSpotProgScroll uint32 = 2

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

// fxSpotScrollShader scrolls a premultiplied content strip (t1) vertically inside a viewport box
// over cached round chrome/backdrop (t0) with 140 ms cubic easing, top/bottom edge fades, optional
// circular rim masking (so baked rim pixels in t0 stay on top), and a round-face circular arc
// scrollbar matching CPU scrollHintsOver.
//
//	p[0] = (fromScroll, toScroll, durSec, maxScroll)
//	p[1] = (listX0, listY0, listX1, listY1)
//	p[2] = (stripW, stripH, fadePx, thumbArcRad) -- thumbArcRad > 0 draws the round arc scrollbar
//	p[3] = (arcRadius, halfStroke, 0, rimClipR)  -- rimClipR > 0 masks strip strictly to r < rimClipR
//	p[4] = (thumbR, thumbG, thumbB, 0)
//	p[5] = (trackR, trackG, trackB, 0)
const fxSpotScrollShader = `
vec3 fx(vec2 c) {
	vec3 col = texture2D(t0, c / csize).rgb;
	float dur = p[0].z;
	float t = dur > 0.001 ? clamp(since / dur, 0.0, 1.0) : 1.0;
	float u = 1.0 - t;
	float scroll = mix(p[0].x, p[0].y, 1.0 - u * u * u);
	vec4 list = p[1];
	bool inList = c.x >= list.x && c.x < list.z && c.y >= list.y && c.y < list.w;
	if (inList && !(p[3].w > 0.5 && length(c - csize * 0.5) >= p[3].w)) {
		float sy = (c.y - list.y) + scroll;
		float sh = max(p[2].y, 1.0);
		if (sy >= 0.0 && sy < sh) {
			vec2 suv = vec2((c.x - list.x) / max(p[2].x, 1.0), sy / sh);
			vec4 fg = texture2D(t1, suv);
			float fadePx = p[2].z;
			float vis = 1.0;
			if (fadePx > 0.5) {
				if (scroll > 0.5) {
					vis *= clamp((c.y - list.y) / fadePx, 0.0, 1.0);
				}
				if (scroll < p[0].w - 0.5) {
					vis *= clamp((list.w - c.y) / fadePx, 0.0, 1.0);
				}
			}
			fg *= vis;
			col = clamp(fg.rgb + col * (1.0 - fg.a), 0.0, 1.0);
		}
	}
	if (p[0].w > 0.5 && p[2].w > 0.001) {
		vec2 d = c - csize * 0.5;
		float rr = length(d);
		float arcR = p[3].x;
		float halfW = p[3].y;
		float dr = abs(rr - arcR);
		if (dr < halfW + 1.0 && d.x > 0.0) {
			float ang = atan(d.y, d.x);
			float a0 = -0.78539816;
			float a1 = 0.78539816;
			float span = 1.57079633;
			float covR = clamp(halfW + 0.5 - dr, 0.0, 1.0);
			if (ang >= a0 - 0.015 && ang <= a1 + 0.015) {
				float covA = clamp(min(ang - a0, a1 - ang) * arcR + 0.5, 0.0, 1.0);
				col = mix(col, p[5].rgb, covR * covA);
			}
			float th = p[2].w;
			float at = a0 + (span - th) * clamp(scroll / p[0].w, 0.0, 1.0);
			if (ang >= at - 0.015 && ang <= at + th + 0.015) {
				float covT = clamp(min(ang - at, (at + th) - ang) * arcR + 0.5, 0.0, 1.0);
				col = mix(col, p[4].rgb, covR * covT);
			}
		}
	}
	return col;
}
`

type spotTexOwner uint8

const (
	spotOwnerNone spotTexOwner = iota
	spotOwnerTurn
	spotOwnerSheet
	spotOwnerDash
)

type gpuSpotState struct {
	progGen  uint64
	disabled uint64
	cueOK    bool
	turnOK   bool
	scrollOK bool

	owner spotTexOwner

	cueBaseOK  bool
	cueBaseKey string
	cueSeq     uint64
	cueTop     int

	turnGen  uint64
	turnKey  string
	turnTop  int
	bandsImg *image.RGBA

	sheetGen      uint64
	sheetBgKey    string
	sheetStripKey string
	sheetStripH   int
	sheetMax      int
	sheetTop      int
	sheetChromeZ  []zone
	sheetRowZ     []zone
	sheetScroll   int
	sheetFrom     float64
	sheetAnimAt   time.Time
	sheetAnimDur  float64
	sheetAnimKey  string

	dashGen        uint64
	dashBgKey      string
	dashStripKey   string
	dashStripH     int
	dashContent    int
	dashMax        int
	dashTop        int
	dashTiles      []dashTile
	dashRefusedGen uint64
	dashRefusedKey string
	dashScroll     int
	dashFrom       float64
	dashAnimAt     time.Time
	dashAnimDur    float64
	dashAnimKey    string
}

func (g *gpuSpotState) claimOwner(owner spotTexOwner) {
	if g.owner != owner && g.owner != spotOwnerNone {
		switch g.owner {
		case spotOwnerTurn:
			g.turnGen, g.turnKey = 0, ""
		case spotOwnerSheet:
			g.sheetGen, g.sheetBgKey, g.sheetStripKey = 0, "", ""
		case spotOwnerDash:
			g.dashGen, g.dashBgKey, g.dashStripKey = 0, "", ""
		}
	}
	g.owner = owner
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
	g.progGen, g.cueOK, g.turnOK, g.scrollOK, g.cueBaseOK = 0, false, false, false, false
	g.owner = spotOwnerNone
	g.turnGen, g.turnKey = 0, ""
	g.sheetGen, g.sheetBgKey, g.sheetStripKey = 0, "", ""
	g.dashGen, g.dashBgKey, g.dashStripKey, g.dashRefusedGen, g.dashRefusedKey = 0, "", "", 0, ""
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
	if err := dev.SetFXProgram(fxSpotProgScroll, gpu.FXPresent, fxSpotScrollShader); err != nil {
		slog.Warn("gpu spot: scroll shader failed; using CPU", "err", err)
	} else {
		g.scrollOK = true
	}
	if !g.cueOK && !g.turnOK && !g.scrollOK {
		g.disabled = gen
		return 0
	}
	g.progGen = gen
	return gen
}

func (g *gpuSpotState) resetTextures(dev interface{ ReleaseFXTexture(uint32) }) {
	if g.owner == spotOwnerNone && g.turnGen == 0 && g.sheetGen == 0 && g.dashGen == 0 {
		return
	}
	g.owner = spotOwnerNone
	g.turnGen, g.turnKey = 0, ""
	g.sheetGen, g.sheetBgKey, g.sheetStripKey, g.sheetChromeZ, g.sheetRowZ = 0, "", "", nil, nil
	g.dashGen, g.dashBgKey, g.dashStripKey, g.dashTiles = 0, "", "", nil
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

func gpuSpotSheetBlocked(s roundScene) bool {
	return !s.sheetOpen || s.sheetGrid || s.sheet.st.picker != "" || s.press.on ||
		s.phase != "idle" || s.cue != "" || s.muted || s.cameraLive || s.listening ||
		s.addonListening || s.showVideo || s.nightClockFace() || s.call.Phase != phone.Idle ||
		s.ringing.any() || s.pin.open || s.setupAsking || s.portal != nil || s.showVideoAsk ||
		s.firstRunUp || s.announceRecording || (s.showNotification && !s.showCamera) ||
		s.showReminder || s.showAnnouncement || (s.showAlert && !s.showCamera) ||
		s.btPairing || s.notifyPulse > 0 || s.photoHide != nil
}

func gpuSpotDashBlocked(s roundScene) bool {
	return !s.showDash || s.dashMode != config.DashboardDrawn || s.dashAdjust.entity != "" ||
		s.sheetOpen || s.menuOpen || s.press.on || s.phase != "idle" || s.cue != "" ||
		s.muted || s.cameraLive || s.listening || s.addonListening || s.showCamera ||
		s.showVideo || s.showVolume || s.eq != nil || s.addonPage != nil || s.nightClockFace() ||
		s.call.Phase != phone.Idle || s.ringing.any() || s.pin.open || s.setupAsking ||
		s.portal != nil || s.showVideoAsk || s.firstRunUp || s.announceRecording ||
		s.showNotification || s.showReminder || s.showAnnouncement || s.showAlert ||
		s.btPairing || s.notifyPulse > 0 || s.photoHide != nil
}

// spotKeepTexOnPress reports whether press.on is the ONLY reason the scrollable Spot Settings or
// Dashboard GPU path skipped this frame — keeping t0/t1 hot eliminates a full repaint hitch when
// a press turns into a drag.
func spotKeepTexOnPress(s roundScene) bool {
	if !s.press.on {
		return false
	}
	s2 := s
	s2.press.on = false
	return !gpuSpotSheetBlocked(s2) || !gpuSpotDashBlocked(s2)
}

// tryGPUSpot drives Echo Spot's 60 fps circular Cue rim, Bars/Orb/Wave turn visualizers, and
// smooth scrolling for Settings cards and Drawn Dashboard on the GPU.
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
	if next, ok := d.tryGPUSpotSheetScroll(s, now); ok {
		return next, true
	}
	if next, ok := d.tryGPUSpotDashScroll(s, now); ok {
		return next, true
	}
	if !spotKeepTexOnPress(s) {
		d.gpuSpot.resetTextures(d.dev)
	}
	return 0, false
}

func (d *Display) clearSpotTransientTaps() {
	r := d.r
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
	d.gpuSpot.resetTextures(d.dev)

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

	if d.gpuSpot.turnGen != gen || d.gpuSpot.turnKey != bgKey || d.gpuSpot.owner != spotOwnerTurn {
		d.gpuSpot.claimOwner(spotOwnerTurn)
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
	d.clearSpotTransientTaps()
	d.gpuSpot.cueBaseOK = false
	if s.phase == "lingering" && s.eq.quiet {
		return time.Until(now.Truncate(idleFrame).Add(idleFrame)), true
	}
	return nextWait, true
}

func spotScrollStep(animKey *string, from *float64, to *int, at *time.Time, dur *float64, key string, scroll int, dragging bool, now time.Time) (fromVal float64, durSec float32, everyMs, untilMs uint32) {
	if *animKey != key {
		*animKey = key
		*from = float64(scroll)
		*to = scroll
		*at = time.Time{}
		*dur = 0
		return float64(scroll), 0, 0, 0
	}
	if dragging {
		*from = float64(scroll)
		*to = scroll
		*at = time.Time{}
		*dur = 0
		return float64(scroll), 0, 0, 0
	}
	if scroll != *to {
		cur := float64(*to)
		if !at.IsZero() && *dur > 0 {
			el := now.Sub(*at).Seconds()
			if el >= 0 && el < *dur {
				u := 1 - el / *dur
				cur = *from + (float64(*to)-*from)*(1-u*u*u)
			}
		}
		*from = cur
		*to = scroll
		*at = now
		*dur = 0.140
		return cur, 0.140, 16, 240
	}
	if !at.IsZero() && *dur > 0 {
		el := now.Sub(*at).Seconds()
		if el >= 0 && el < *dur-0.010 {
			rem := *dur - el
			u := 1 - el / *dur
			cur := *from + (float64(*to)-*from)*(1-u*u*u)
			return cur, float32(rem), 16, uint32(rem*1000) + 100
		}
		*at = time.Time{}
		*dur = 0
	}
	return float64(scroll), 0, 0, 0
}

func spotMaxTex(dev any) int {
	mx := 2048
	if capper, ok := dev.(interface{ GPUCaps() gpu.Caps }); ok {
		if m := int(capper.GPUCaps().MaxTexSize); m > 0 {
			mx = m
		}
	}
	return mx
}

// tryGPUSpotSheetScroll accelerates Echo Spot's scrollable Settings category card on GPU at 60 fps
// (1:1 fingertip tracking while dragging, 140 ms cubic glide on step changes).
func (d *Display) tryGPUSpotSheetScroll(s roundScene, now time.Time) (time.Duration, bool) {
	if gpuSpotSheetBlocked(s) || d.r.packOverViewFor(s) != nil {
		return 0, false
	}
	gen := d.gpuSpot.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuSpot.scrollOK {
		return 0, false
	}
	r := d.r
	r.useFont()
	v := categoryCard(s.sheet)
	if len(v.rows) == 0 {
		return 0, false
	}
	card := image.Rect(spotCardLeft, 0, spotCardRight, side)
	list := image.Rect(spotCardLeft, spotListTop, spotCardRight, spotListBottom)
	totalH := r.rowsHeight(card, v.rows)
	if totalH <= 0 || totalH > spotMaxTex(d.dev) {
		return 0, false
	}
	maxScroll := max(totalH-list.Dy(), 0)
	scroll := min(max(v.scroll, 0), maxScroll)

	styleKey := fmt.Sprintf("ssheet|%v|%v|%v|%v|%v|%v|%v|%s|%d",
		walnut, amber, cream, dim, ember, dark(), r.faceKey(), screenLang(), r.textSize)
	bgKey := fmt.Sprintf("%s|%s|%s", styleKey, v.title, v.blurb)
	for _, a := range v.actions {
		bgKey += fmt.Sprintf("|%s:%s:%d", a.id, a.label, a.style)
	}
	stripKey := bgKey + fmt.Sprintf("|%d", totalH)
	for _, rw := range v.rows {
		mName, mIcon := "", ""
		if rw.mark != nil {
			mName, mIcon = rw.mark.name, rw.mark.icon
		}
		stripKey += fmt.Sprintf("|%s:%s:%s:%t:%d:%s:%t:%s:%d:%d:%t:%t:%s:%s",
			rw.id, rw.label, rw.sub, rw.bold, rw.kind, rw.value, rw.on, rw.button,
			rw.days, rw.role, rw.rowTap, rw.locked, mName, mIcon)
	}

	g := &d.gpuSpot
	g.claimOwner(spotOwnerSheet)
	if g.sheetGen != gen || g.sheetBgKey != bgKey {
		var cz []zone
		_, err := d.dev.PaintFXSurface(fxSpotTexPage, side, side, image.Rect(0, 0, side, side), false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.pending = r.pending[:0]
			r.vgradient(r.dst.Rect, shift(walnut, 8), shift(walnut, -2))
			fc := r.faces()
			r.centeredText(fc.header, r.fit(fc.header, v.title, 340), 66, cream)
			r.centeredText(fc.sub, r.fit(fc.sub, v.blurb, 330), 90, dim)
			r.rule(90, 390, 104, 0.8)
			r.cardButtons(v.actions)
			cz = append(cz, r.pending...)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu spot: sheet chrome paint failed", "err", err)
			return 0, false
		}
		g.sheetChromeZ = cz
		g.sheetBgKey = bgKey
	}

	stripW := card.Dx()
	if g.sheetGen != gen || g.sheetStripKey != stripKey || g.sheetStripH != totalH {
		var rz []zone
		stripCard := image.Rect(spotCardLeft, 0, spotCardRight, totalH)
		_, err := d.dev.PaintFXSurface(fxSpotTexBands, stripW, totalH, stripCard, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			origDst, origW, origH := r.paint.dst, r.paint.w, r.paint.h
			origPress := r.press
			r.paint.dst, r.paint.w, r.paint.h = dst, stripW, totalH
			r.press.on = false
			r.pending = r.pending[:0]
			top := 0
			for i, row := range v.rows {
				h := r.rowHeight(stripCard, row)
				r.settingRow(stripCard, top, row)
				if i < len(v.rows)-1 && row.kind != ctlHeading && v.rows[i+1].kind != ctlHeading {
					r.rule(stripCard.Min.X+r.rowIn(), stripCard.Max.X-r.rowIn(), top+h, 0.6)
				}
				top += h
			}
			rz = append(rz, r.pending...)
			r.paint.dst, r.paint.w, r.paint.h = origDst, origW, origH
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu spot: sheet strip paint failed", "err", err)
			return 0, false
		}
		g.sheetRowZ = rz
		g.sheetStripKey = stripKey
		g.sheetStripH = totalH
		g.sheetMax = maxScroll
		g.sheetTop = 255
		g.sheetGen = gen
	}

	// Publish exact tap zones shifted to scroll and clipped to list (matching rowList).
	zones := make([]zone, 0, len(g.sheetChromeZ)+len(g.sheetRowZ))
	zones = append(zones, g.sheetChromeZ...)
	dy := list.Min.Y - scroll
	for _, z := range g.sheetRowZ {
		z.r = z.r.Add(image.Pt(0, dy)).Intersect(list)
		if !z.r.Empty() {
			zones = append(zones, z)
		}
	}
	r.zmu.Lock()
	r.zones = zones
	r.cardMax, r.pickMax = maxScroll, 0
	r.zmu.Unlock()

	d.mu.Lock()
	dragging := d.dragging
	d.mu.Unlock()
	fromS, durSec, everyMs, untilMs := spotScrollStep(
		&g.sheetAnimKey, &g.sheetFrom, &g.sheetScroll, &g.sheetAnimAt, &g.sheetAnimDur,
		bgKey, scroll, dragging, now,
	)

	// Match CPU scrollHintsOver round-face arc scrollbar (r=228, stroke=3, span=pi/2, min=0.18 rad).
	var thumbArc float32
	if maxScroll > 0 {
		total := float64(list.Dy() + maxScroll)
		thumbArc = float32(max((math.Pi/2)*float64(list.Dy())/total, 0.18))
	}
	thumbCol := lerp(dim, cream, 0.3)
	trackCol := lerp(walnut, dim, 0.25)
	params := [][4]float32{
		{float32(fromS), float32(scroll), durSec, float32(maxScroll)},
		{float32(list.Min.X), float32(list.Min.Y), float32(list.Max.X), float32(list.Max.Y)},
		{float32(stripW), float32(totalH), float32(r.s(26)), thumbArc},
		{float32(side)/2 - 12, 1.5, 0, 0},
		{float32(thumbCol.R) / 255, float32(thumbCol.G) / 255, float32(thumbCol.B) / 255, 0},
		{float32(trackCol.R) / 255, float32(trackCol.G) / 255, float32(trackCol.B) / 255, 0},
	}
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
	}
	unskinned(d.dev, false)
	reads := uint32((1 << fxSpotTexPage) | (1 << fxSpotTexBands))
	if !d.dev.PresentFX(true, fxSpotProgScroll, params, reads, everyMs, untilMs, g.sheetTop) {
		return 0, false
	}
	d.clearSpotTransientTaps()
	g.cueBaseOK = false
	if d.dev.LiftBusy() {
		return 33 * time.Millisecond, true
	}
	return 500 * time.Millisecond, true
}

// tryGPUSpotDashScroll accelerates Echo Spot's single-column Drawn Dashboard on GPU at 60 fps
// (1:1 fingertip tracking while dragging) with circular rim masking so r.rim(s) stays on top.
func (d *Display) tryGPUSpotDashScroll(s roundScene, now time.Time) (time.Duration, bool) {
	if gpuSpotDashBlocked(s) || d.r.packOverViewFor(s) != nil {
		return 0, false
	}
	v := s.drawn
	if len(v.Sections) == 0 {
		return 0, false
	}
	if _, ok := lonePicture(v); ok {
		return 0, false
	}
	if p := skinPack(); p != nil && p.Card.Blur > 0 {
		return 0, false
	}
	gen := d.gpuSpot.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuSpot.scrollOK {
		return 0, false
	}

	r := d.r
	r.useFont()
	pal := r.palette(v.Theme)
	area := spotDashArea
	r.bigTiles = false
	r.nameBelow = false
	padSide, gap := r.s(dashSide), r.s(dashGap)
	width := area.Dx() - 2*padSide
	cols := max(1, (width+gap)/(r.s(sectionMinW)+gap))
	colW := (width - gap*(cols-1)) / cols

	var timerSig string
	if len(s.timers) > 0 && s.timers[0].Total > 0 {
		timerSig = fmt.Sprintf("%d/%d", int64(s.timers[0].Left/time.Second), int64(s.timers[0].Total/time.Second))
	}
	themeKey := fmt.Sprintf("%v|%v|%v|%v|%v|%v", v.Theme, walnut, amber, cream, dim, dark())
	bgKey := fmt.Sprintf("sdashbg|%s|%v|%s|%s|%v", themeKey, s.noIdleRing, s.failed, timerSig, s.style.style())
	stripKey := fmt.Sprintf("sdash|%s|%d|%d|%s|%v|%s|%d",
		s.dashPath, v.Version, len(v.Sections), themeKey, r.faceKey(), screenLang(), r.textSize)

	g := &d.gpuSpot
	if g.dashRefusedGen == gen && g.dashRefusedKey == stripKey {
		return 0, false
	}

	stripW := area.Dx()
	needStrip := g.owner != spotOwnerDash || g.dashGen != gen || g.dashStripKey != stripKey
	var measuredTiles []dashTile
	var measuredTotalH, measuredContent, measuredMax int
	if needStrip {
		// Measure BEFORE painting t0 so oversized dashboards cache their refusal without thrashing t0.
		r.dashVisMode = 1
		heights := make([]int, cols)
		for _, sec := range v.Sections {
			c := 0
			for j := range heights {
				if heights[j] < heights[c] {
					c = j
				}
			}
			x := area.Min.X + padSide + c*(colW+gap)
			y := heights[c] + gap
			h := r.section(sec, x, area.Min.Y+y, colW, pal, dashAdjusting{}, &measuredTiles)
			heights[c] = y + h
		}
		r.dashVisMode = 0
		most := 0
		for _, h := range heights {
			most = max(most, h)
		}
		measuredTotalH = area.Min.Y + most + gap
		if measuredTotalH <= 0 || measuredTotalH > spotMaxTex(d.dev) {
			g.dashRefusedGen = gen
			g.dashRefusedKey = stripKey
			return 0, false
		}
		g.dashRefusedGen, g.dashRefusedKey = 0, ""
		measuredContent = most + gap + (side - area.Dy())
		measuredMax = max(measuredContent-side, 0)
	}

	g.claimOwner(spotOwnerDash)
	if g.dashGen != gen || g.dashBgKey != bgKey {
		_, err := d.dev.PaintFXSurface(fxSpotTexPage, side, side, image.Rect(0, 0, side, side), false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			r.dst = dst
			r.dashBackground(pal)
			r.rim(s)
			r.dst = origDst
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu spot: dash bg paint failed", "err", err)
			return 0, false
		}
		g.dashBgKey = bgKey
	}

	if needStrip {
		stripRect := image.Rect(area.Min.X, 0, area.Max.X, measuredTotalH)
		_, err := d.dev.PaintFXSurface(fxSpotTexBands, stripW, measuredTotalH, stripRect, false, true, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			// Override ONLY r.paint.dst (keep r.paint.w/h at 480x480) so cards clamping to r.h
			// (graphHeight, picture-elements) match the measure pass height & tap zones identically.
			origDst := r.paint.dst
			r.paint.dst = dst
			r.dashVisMode = 3
			h2 := make([]int, cols)
			for _, sec := range v.Sections {
				c := 0
				for j := range h2 {
					if h2[j] < h2[c] {
						c = j
					}
				}
				x := area.Min.X + padSide + c*(colW+gap)
				y := h2[c] + gap
				var scratch []dashTile
				h := r.section(sec, x, area.Min.Y+y, colW, pal, dashAdjusting{}, &scratch)
				h2[c] = y + h
			}
			r.dashVisMode = 0
			r.paint.dst = origDst
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu spot: dash strip paint failed", "err", err)
			return 0, false
		}
		g.dashTiles = measuredTiles
		g.dashStripH = measuredTotalH
		g.dashContent = measuredContent
		g.dashMax = measuredMax
		g.dashStripKey = stripKey
		g.dashTop = 255
		g.dashGen = gen
	}

	scroll := min(max(s.dashScroll, 0), g.dashMax)
	shifted := make([]dashTile, len(g.dashTiles))
	for i, t := range g.dashTiles {
		t.r = t.r.Sub(image.Pt(0, scroll))
		shifted[i] = t
	}
	r.setDash(shifted, g.dashContent)

	d.mu.Lock()
	dragging := d.dashMoved
	d.mu.Unlock()
	fromS, durSec, everyMs, untilMs := spotScrollStep(
		&g.dashAnimKey, &g.dashFrom, &g.dashScroll, &g.dashAnimAt, &g.dashAnimDur,
		stripKey, scroll, dragging, now,
	)

	// Only mask tiles at rimIn when r.rim(s) actually draws a visible ring on t0.
	var rimClip float32
	if !s.noIdleRing || s.failed != "" || (len(s.timers) > 0 && s.timers[0].Total > 0) {
		rimClip = float32(rimIn)
	}
	params := [][4]float32{
		{float32(fromS), float32(scroll), durSec, float32(g.dashMax)},
		{float32(area.Min.X), 0, float32(area.Max.X), float32(side)},
		{float32(stripW), float32(g.dashStripH), 0, 0},
		{0, 0, 0, rimClip},
		{0, 0, 0, 0},
		{0, 0, 0, 0},
	}
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
	}
	unskinned(d.dev, false)
	reads := uint32((1 << fxSpotTexPage) | (1 << fxSpotTexBands))
	if !d.dev.PresentFX(true, fxSpotProgScroll, params, reads, everyMs, untilMs, g.dashTop) {
		return 0, false
	}
	d.clearSpotTransientTaps()
	g.cueBaseOK = false
	if d.dev.LiftBusy() {
		return 33 * time.Millisecond, true
	}
	return time.Second, true
}
