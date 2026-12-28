//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// V2 specialized branchless Turn visualizer program slots (when Caps().MaxPrograms >= 29):
const (
	fxProgTurnBars    uint32 = 25
	fxProgTurnOrb     uint32 = 26
	fxProgTurnWave    uint32 = 27
	fxProgTurnRainbow uint32 = 28
)

// Fork-only GPU voice-turn shaders:
//   - fxCueShader: top Cue band (listening 1.6 s breath, thinking 2.0 s sweep, replying steady).
//   - fxTurnVisShader:
//       mode 0 = 32-band segmented EQ bars + peak caps + reflection (t0=ground+text, t1=32x1 bands)
//       mode 1 = glowing Orb with band-wavering ring (t0=ground+text, t1=32x1 bands)
//       mode 2 = full Rainbow lifecycle: entry wave (gold globe + pink/violet ripple + frost),
//                settled perimeter aura, exit decay, and GPU rounded corners over canvas_tex
//       mode 3 = glowing multi-strand Wave visualizer with bilinear t1 band modulation & light skin

// fxCueShader uniforms:
//
//	p[0] = (mode, tOff, bandTop, bandH)
//	       mode: 0=cue listening, 1=cue thinking, 2=cue replying
//	p[1] = (bandR, bandG, bandB, 0)
const fxCueShader = `
vec3 fx(vec2 c) {
	vec3 col = page(c);
	float mode = p[0].x;
	float t = since + p[0].y;
	float top = p[0].z;
	float bh = p[0].w;
	if (c.y >= top && c.y < top + bh) {
		vec3 bandCol = p[1].rgb;
		if (mode < 0.5) {
			// Listening: 1.6 s sine breath matching render_cue.go.
			float k = 0.6 + 0.4 * sin(6.2831853 * t / 1.6);
			return bandCol * k;
		}
		if (mode < 1.5) {
			// Thinking: 1/3-width sine pulse sweeping across every 2.0 s over a dim base.
			float seg = csize.x / 3.0;
			float x0 = (csize.x + seg) * fract(t / 2.0) - seg;
			vec3 outCol = bandCol * 0.3137;
			if (c.x >= x0 && c.x < x0 + seg) {
				float a = sin(3.14159265 * (c.x - x0) / seg);
				outCol = mix(outCol, bandCol, clamp(a, 0.0, 1.0));
			}
			return outCol;
		}
		return bandCol;
	}
	return col;
}
`

type cueGPUKey struct {
	second                                           int64
	cue, heard, reply, failed, linkDown, skin        string
	muted, unlitMute, addonListening, dark, redClock bool
	dash, dashSheet, sheet, drawer, weather, cal     bool
	deck, alert, strip, nowPlaying, faved, lcars     bool
	notif, remind, announce, hasPopup                bool
	streaming, listening, updateActive, callOver     bool
	dashScroll, deckPage, reviewPage, w, h           int
	drawnVersion                                     uint64
	addonID                                          string
	addonRev                                         uint64
	longerAddon                                      string
	longerLeft                                       int
}

type gpuTurnState struct {
	gen       uint64
	baseOK    bool
	baseKey   cueGPUKey
	canvasSeq uint64
	top       int

	// Full-screen voice-turn visualizer cache (Bars, Orb, Wave, Face: t0 direct-paint punched,
	// t1 = 128-byte 32x1 band texture)
	visGen      uint64
	visKey      string
	visBandsImg *image.RGBA
	visPortal   image.Rectangle
	visTop      int

	// Full-lifecycle Rainbow cache (canvas_tex = base page + optional frosted card via FinishNoGlow)
	rbGen       uint64
	rbKey       string
	rbBaseOK    bool
	rbCanvasSeq uint64
	rbTop       int
}

func (g *gpuTurnState) reset() {
	g.baseOK = false
}

func (g *gpuUIState) resetTurnVis(dev interface{ ReleaseFXTexture(uint32) }) {
	t := &g.turn
	t.rbBaseOK = false
	if t.visGen == 0 && t.visBandsImg == nil &&
		g.texOwner[fxSlotPage] != fxOwnerTurnVis && g.texOwner[fxSlotStrip] != fxOwnerTurnVis {
		return
	}
	t.visGen, t.visKey, t.visBandsImg = 0, "", nil
	if dev != nil {
		g.releaseOwned(dev, fxSlotPage, fxOwnerTurnVis)
		g.releaseOwned(dev, fxSlotStrip, fxOwnerTurnVis)
	}
}

// fxTurnVisShader drives full-screen voice-turn visualizers and full-lifecycle Rainbow:
//
//	Mode 0 (Bars):    p[0]=(0, x0, y0, x1), p[1]=(y1, night, 0, 0), p[2]=(groundRGB, 0)
//	Mode 1 (Orb):     p[0]=(1, x0, y0, x1), p[1]=(y1, thinking, tOff, energy), p[2]=(coreRGB,0), p[3]=(glowRGB,0)
//	Mode 2 (Rainbow): p[0]=(2, vis, visRate, entryAge), p[1]=(boost, thinking, tOff, energy), p[2]=(bandW, 0, 0, 0)
//	Mode 3 (Wave):    p[0]=(3, 0, top, pad), p[1]=(bot, night, tOff, lightSkin)
const fxTurnVisShader = `
vec3 eqSegCol(float t, float night) {
	if (night >= 0.5) {
		return mix(vec3(110.0, 10.0, 10.0), vec3(255.0, 60.0, 40.0), t) / 255.0;
	}
	vec3 g = vec3(57.0, 211.0, 83.0) / 255.0;
	vec3 y = vec3(245.0, 213.0, 71.0) / 255.0;
	vec3 r = vec3(255.0, 77.0, 77.0) / 255.0;
	if (t < 0.65) {
		return mix(g, y, t / 0.65);
	}
	return mix(y, r, (t - 0.65) / 0.35);
}

vec3 waveStopCol(float u, float t, float night) {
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

float waveStrand(float dy, float u2pi, float t, float amp, float f1, float f2, float ph, float sp, float spread, float bright) {
	float y = amp * spread * (0.75 * sin(f1 * u2pi + ph + sp * t) + 0.25 * sin(f2 * u2pi + 1.7 * ph + 1.3 * sp * t));
	float d = abs(dy - y);
	return bright * (exp(-d * d * 0.22) + 0.28 * exp(-d * d * 0.0075));
}

vec3 fx(vec2 c) {
	float mode = p[0].x;
	if (mode < 0.5) {
		// Mode 0: 32-band x 18-segment EQ bars matching turn_draw.go:drawBars.
		vec3 col = texture2D(t0, c / csize).rgb;
		float x0 = p[0].y;
		float y0 = p[0].z;
		float x1 = p[0].w;
		float y1 = p[1].x;
		float sh = (y1 - y0) / 18.0;
		float reflH = sh * 2.4;
		if (c.x >= x0 && c.x < x1 && c.y >= y0 && c.y < y1 + reflH) {
			float bandX = (c.x - x0) / max(x1 - x0, 1.0) * 32.0;
			float ci = floor(bandX);
			float cellX = fract(bandX);
			if (cellX >= 0.11 && cellX <= 0.89) {
				vec4 b = texture2D(t1, vec2((ci + 0.5) / 32.0, 0.5));
				float lit = floor(b.r * 18.0 + 0.5);
				float pk = floor(b.g * 18.0 + 0.5);
				vec3 ground = p[2].rgb;
				if (c.y < y1) {
					float fy = (y1 - c.y) / sh;
					float k = floor(fy);
					float cellY = fract(fy);
					if (cellY >= 0.14 && cellY <= 0.86) {
						vec3 sc = eqSegCol(k / 17.0, p[1].y);
						if (k < lit) {
							col = sc;
						} else if (k == pk - 1.0 && pk > lit) {
							col = mix(sc, vec3(1.0), 0.35);
						} else {
							col = mix(ground, sc, 0.10);
						}
					}
				} else {
					float ry = (c.y - y1) / sh;
					float rk = floor(ry);
					float rcell = fract(ry);
					if (rk < 2.0 && rcell >= 0.14 && rcell <= 0.86) {
						vec3 sc = eqSegCol(rk / 17.0, p[1].y);
						float rf = rk < 0.5 ? 0.20 : 0.08;
						if (rk >= lit) {
							rf /= 3.0;
						}
						col = mix(ground, sc, rf);
					}
				}
			}
		}
		return col;
	}
	if (mode < 1.5) {
		// Mode 1: Voice Orb matching turn_visual.go:drawOrb.
		vec3 col = texture2D(t0, c / csize).rgb;
		float x0 = p[0].y;
		float y0 = p[0].z;
		float x1 = p[0].w;
		float y1 = p[1].x;
		vec2 center = vec2((x0 + x1) * 0.5, (y0 + y1) * 0.5);
		float bandH = max(y1 - y0, 1.0);
		float e = p[1].w;
		if (p[1].y >= 0.5) {
			e = 0.25 + 0.15 * sin((since + p[1].z) * 2.4);
		}
		float base = bandH * 0.26;
		float r0 = base * (0.75 + 0.6 * e);
		float reach = min(r0 * 3.0, bandH * 0.5 + base);
		vec2 dvec = c - center;
		float d = length(dvec);
		if (d <= reach) {
			float edge = r0;
			float q0 = d / max(r0, 1.0);
			if (q0 > 0.8 && q0 < 1.25 && d > 0.001) {
				float ang = atan(dvec.y, dvec.x);
				float u = (ang + 3.14159265) / 6.2831853;
				float bv = texture2D(t1, vec2(clamp(u, 0.0, 0.999), 0.5)).r;
				edge *= 1.0 + 0.12 * bv;
			}
			float q = d / max(edge, 1.0);
			vec3 coreCol = p[2].rgb;
			vec3 glowCol = p[3].rgb;
			if (q < 1.0) {
				col = mix(coreCol, glowCol, q * q);
			} else {
				float f = (q - 1.0) * 3.2;
				float a = clamp((0.55 + 0.35 * e) / (1.0 + f * f), 0.0, 1.0);
				col = mix(col, glowCol, a);
			}
		}
		return col;
	}
	if (mode < 2.5) {
		// Mode 2: Full-lifecycle Rainbow (entry wave -> settled perimeter aura -> exit decay + corners).
		float entryAge = p[0].w;
		vec3 col = page(c);
		float a = entryAge + since;
		float entryOver = 0.0;
		if (entryAge >= 0.0 && a < 1.4) {
			entryOver = smoothstep(0.0, 0.12, a) * (1.0 - smoothstep(1.1, 1.4, a));
			if (entryOver > 0.001) {
				float k = csize.x / 640.0;
				vec2 dp = c / k;
				float wd = 640.0;
				float hd = csize.y / k;
				float pf = smoothstep(0.09, 0.74, a);
				float front = wd + 110.0 - (wd + 340.0) * pf;
				float bulge = 160.0 * (1.0 - 0.45 * pf);
				float haze = smoothstep(0.02, 0.30, a) * (1.0 - smoothstep(0.62, 1.4, a));
				float wave = smoothstep(0.0, 0.14, a) * (1.0 - smoothstep(0.55, 1.05, a));
				float fg = smoothstep(0.03, 0.16, a) * (1.0 - smoothstep(0.50, 0.80, a));
				float bell = sin(3.14159265 * clamp((a - 0.08) / 1.28, 0.0, 1.0));
				float invScl = 1.0 / (1.0 - 0.035 * bell * bell);
				vec2 mid = vec2(wd * 0.5, hd * 0.5);
				vec2 q = (dp - mid) * invScl + mid;
				float ny = (q.y - hd * 0.42) / max(hd * 0.62, 1.0);
				float fxPos = front - bulge * max(0.0, 1.0 - ny * ny) + 12.0 * sin(q.y * 0.022 + a * 8.0);
				float dx = q.x - fxPos;
				float env = exp(-dx * dx / 3200.0);
				float rip = env * sin(dx * 0.085 - a * 19.0);
				vec2 disp = vec2(
					(-dx * env * 0.28 + 7.0 * rip) * wave,
					(11.0 * rip * sin(q.y * 0.018 + a * 5.0) - 6.0 * env * ny) * wave
				);
				vec2 sc = clamp((q + disp) * k, vec2(0.0), csize - vec2(1.0));
				vec3 ec = page(sc);
				float h = haze * smoothstep(-90.0, 90.0, dx);
				if (h > 0.01) {
					// Fast 4-tap GPU frost blur + richer color + warm-pink-violet tint from right edge.
					float bo = 4.5 * h * k;
					vec3 blur = 0.25 * (
						page(clamp(sc + vec2(bo, 0.0), vec2(0.0), csize - vec2(1.0))) +
						page(clamp(sc - vec2(bo, 0.0), vec2(0.0), csize - vec2(1.0))) +
						page(clamp(sc + vec2(0.0, bo), vec2(0.0), csize - vec2(1.0))) +
						page(clamp(sc - vec2(0.0, bo), vec2(0.0), csize - vec2(1.0)))
					);
					ec = mix(ec, blur, clamp(h * 0.85, 0.0, 0.85));
					float lum = dot(ec, vec3(0.30, 0.59, 0.11));
					ec = vec3(lum * (1.0 + 0.14 * h)) + (ec - vec3(lum)) * ((1.0 + 0.35 * h) * (1.0 + 0.14 * h));
					vec2 td = (q - vec2(wd, hd * 0.42)) / (wd * 1.3);
					float rr = length(td);
					vec3 tCol = mix(
						mix(vec3(1.0, 0.59, 0.31), vec3(1.0, 0.24, 0.67), smoothstep(0.0, 0.35, rr)),
						vec3(0.59, 0.27, 1.0),
						smoothstep(0.35, 1.0, rr)
					);
					ec += tCol * (0.42 * h);
				}
				float band = exp(-dx * dx / 700.0) * fg * 0.75;
				if (band > 0.005) {
					vec3 bandC = mix(vec3(1.0, 0.47, 0.82), vec3(1.0, 0.75, 0.45), smoothstep(-1.0, 1.0, ny));
					ec += bandC * band;
				}
				float gA = 0.8 * smoothstep(0.0, 0.10, a) * (1.0 - smoothstep(0.28, 0.62, a));
				if (gA > 0.004) {
					float gR = 70.0 + 330.0 * smoothstep(0.0, 0.42, a);
					vec2 gd = vec2((dp.x - wd) / 0.6, dp.y - hd * 0.42) / gR;
					float g2 = dot(gd, gd);
					if (g2 < 9.0) {
						vec3 gc = mix(vec3(1.0, 0.66, 0.26), vec3(1.0, 0.30, 0.62), smoothstep(0.0, 1.0, sqrt(g2)));
						ec += gc * (exp(-g2 * 1.6) * gA);
					}
				}
				col = mix(col, clamp(ec, 0.0, 1.0), entryOver);
			}
		}

		float v = p[0].y;
		float vRate = p[0].z;
		if (vRate > 0.5) {
			v *= exp(-vRate * since);
		} else if (vRate < -0.5) {
			v = 1.0 - (1.0 - v) * exp(-10.46 * since);
		}
		if (v > 0.004) {
			float t = since + p[1].z;
			float boost = p[1].x;
			float thinking = p[1].y;
			float energy = p[1].w;
			float dTop = c.y;
			float dBot = csize.y - c.y;
			float dLeft = c.x;
			float dRight = csize.x - c.x;
			float bw = max(p[2].x, 24.0) * (0.85 + 0.35 * energy + 0.45 * boost * smoothstep(csize.x * 0.4, csize.x, c.x));
			float dEdge = thinking >= 0.5 ? min(dTop, dBot) : min(min(dTop, dBot), min(dLeft, dRight));
			if (dEdge < bw) {
				float fall = 1.0 - smoothstep(0.0, bw, dEdge);
				float glow = fall * fall * (0.62 + 0.28 * energy + 0.25 * boost) * v;
				vec2 rel = c - csize * 0.5;
				float ang = (abs(rel.x) + abs(rel.y) > 0.5) ? atan(rel.y, rel.x) : 0.0;
				float ph = ang * 1.5 - t * (thinking >= 0.5 ? 2.2 : 1.7);
				vec3 c0 = vec3(1.00, 0.34, 0.66);
				vec3 c1 = vec3(0.56, 0.36, 1.00);
				vec3 c2 = vec3(0.24, 0.70, 1.00);
				vec3 c3 = vec3(1.00, 0.62, 0.28);
				float s0 = 0.5 + 0.5 * sin(ph);
				float s1 = 0.5 + 0.5 * cos(ph * 0.85 + 1.2);
				vec3 aura = mix(mix(c0, c1, s0), mix(c2, c3, s0), s1);
				col = clamp(col + aura * glow * (1.0 - col * 0.35), 0.0, 1.0);
			}
		}

		// GPU rounded screen corners (matching lib/rainbow/glow.go:corners, cornerR = 38 design units).
		float cOn = max(clamp(5.0 * v, 0.0, 1.0), entryOver);
		if (cOn > 0.004) {
			float cR = csize.x * (38.0 / 640.0);
			if ((c.x < cR + 2.0 || c.x > csize.x - cR - 2.0) && (c.y < cR + 2.0 || c.y > csize.y - cR - 2.0)) {
				vec2 cq = abs(c - csize * 0.5) - (csize * 0.5 - vec2(cR));
				float csd = length(max(cq, 0.0)) + min(max(cq.x, cq.y), 0.0) - cR;
				float ckeep = clamp(0.5 - csd, 0.0, 1.0);
				col *= mix(1.0, ckeep, cOn);
			}
		}
		return col;
	}
	// Mode 3: Multi-strand glowing Wave visualizer with bilinear t1 band modulation & light skin.
	vec3 col = texture2D(t0, c / csize).rgb;
	float y0 = p[0].z;
	float pad = p[0].w;
	float y1 = p[1].x;
	if (c.y < y0 - pad || c.y >= y1 + pad) {
		return col;
	}
	float t = since + p[1].z;
	float u = c.x / max(csize.x, 1.0);
	float e = texture2D(t1, vec2(clamp(u, 0.0, 1.0), 0.5)).r;
	float taper = pow(max(sin(3.14159265 * u), 0.0), 0.7);
	float full = max((y1 - y0) * 0.46, 1.0);
	float amp = full * taper * (0.07 + 0.93 * e);
	float dy = c.y - (y0 + y1) * 0.5;
	float u2pi = 6.2831853 * u;

	float w = 0.0;
	w += waveStrand(dy, u2pi, t, amp, 2.35, 5.4, 0.40, 0.72, 0.96, 0.72);
	w += waveStrand(dy, u2pi, t, amp, 2.85, 6.3, 1.65, 1.08, 0.82, 0.52);
	w += waveStrand(dy, u2pi, t, amp, 3.30, 7.1, 2.90, 0.86, 0.68, 0.48);
	w += waveStrand(dy, u2pi, t, amp, 2.55, 5.9, 4.10, 1.32, 0.56, 0.64);
	w += waveStrand(dy, u2pi, t, amp, 3.65, 7.7, 5.20, 0.96, 0.44, 0.44);
	w += waveStrand(dy, u2pi, t, amp, 3.05, 6.8, 0.95, 1.42, 0.36, 0.42);

	float haloSig2 = max(amp * amp * 0.34, 48.0);
	w += 0.36 * (0.25 + 0.75 * e) * taper * exp(-dy * dy / (2.0 * haloSig2));

	float coreY = amp * 0.12 * sin(3.0 * u2pi + 1.2 + 0.8 * t);
	float coreD = abs(dy - coreY);
	float coreS = clamp(amp / full, 0.0, 1.0) * (0.95 * exp(-coreD * coreD * 0.26) + 0.24 * exp(-coreD * coreD * 0.012));

	float edgeFade = smoothstep(0.0, max(pad, 1.0), c.y - (y0 - pad)) * smoothstep(0.0, max(pad, 1.0), (y1 + pad) - c.y);
	vec3 wcol = waveStopCol(u, t, p[1].y);
	vec3 coreCol = mix(vec3(1.0), wcol, 0.35);
	vec3 acc = (wcol * w + coreCol * coreS) * edgeFade;
	if (p[1].w >= 0.5) {
		return clamp(col - acc, 0.0, 1.0);
	}
	return clamp(col + acc, 0.0, 1.0);
}
`

// Specialized v2 Turn visualizer shaders (slots 25..28): eliminate the 4-way mega-shader branch
// and reduce register pressure & uniform count per visualizer on constrained GLES 2.0 GPUs.
const fxTurnBarsShader = `
vec3 eqSegCol(float t, float night) {
	if (night >= 0.5) {
		return mix(vec3(110.0, 10.0, 10.0), vec3(255.0, 60.0, 40.0), t) / 255.0;
	}
	vec3 g = vec3(57.0, 211.0, 83.0) / 255.0;
	vec3 y = vec3(245.0, 213.0, 71.0) / 255.0;
	vec3 r = vec3(255.0, 77.0, 77.0) / 255.0;
	if (t < 0.65) {
		return mix(g, y, t / 0.65);
	}
	return mix(y, r, (t - 0.65) / 0.35);
}

vec3 fx(vec2 c) {
	vec3 col = texture2D(t0, c / csize).rgb;
	float x0 = p[0].y;
	float y0 = p[0].z;
	float x1 = p[0].w;
	float y1 = p[1].x;
	float sh = (y1 - y0) / 18.0;
	float reflH = sh * 2.4;
	if (c.x >= x0 && c.x < x1 && c.y >= y0 && c.y < y1 + reflH) {
		float bandX = (c.x - x0) / max(x1 - x0, 1.0) * 32.0;
		float ci = floor(bandX);
		float cellX = fract(bandX);
		if (cellX >= 0.11 && cellX <= 0.89) {
			vec4 b = texture2D(t1, vec2((ci + 0.5) / 32.0, 0.5));
			float lit = floor(b.r * 18.0 + 0.5);
			float pk = floor(b.g * 18.0 + 0.5);
			vec3 ground = p[2].rgb;
			if (c.y < y1) {
				float fy = (y1 - c.y) / sh;
				float k = floor(fy);
				float cellY = fract(fy);
				if (cellY >= 0.14 && cellY <= 0.86) {
					vec3 sc = eqSegCol(k / 17.0, p[1].y);
					if (k < lit) {
						col = sc;
					} else if (k == pk - 1.0 && pk > lit) {
						col = mix(sc, vec3(1.0), 0.35);
					} else {
						col = mix(ground, sc, 0.10);
					}
				}
			} else {
				float ry = (c.y - y1) / sh;
				float rk = floor(ry);
				float rcell = fract(ry);
				if (rk < 2.0 && rcell >= 0.14 && rcell <= 0.86) {
					vec3 sc = eqSegCol(rk / 17.0, p[1].y);
					float rf = rk < 0.5 ? 0.20 : 0.08;
					if (rk >= lit) {
						rf /= 3.0;
					}
					col = mix(ground, sc, rf);
				}
			}
		}
	}
	return col;
}
`

const fxTurnOrbShader = `
vec3 fx(vec2 c) {
	vec3 col = texture2D(t0, c / csize).rgb;
	float x0 = p[0].y;
	float y0 = p[0].z;
	float x1 = p[0].w;
	float y1 = p[1].x;
	vec2 center = vec2((x0 + x1) * 0.5, (y0 + y1) * 0.5);
	float bandH = max(y1 - y0, 1.0);
	float e = p[1].w;
	if (p[1].y >= 0.5) {
		e = 0.25 + 0.15 * sin((since + p[1].z) * 2.4);
	}
	float base = bandH * 0.26;
	float r0 = base * (0.75 + 0.6 * e);
	float reach = min(r0 * 3.0, bandH * 0.5 + base);
	vec2 dvec = c - center;
	float d = length(dvec);
	if (d <= reach) {
		float edge = r0;
		float q0 = d / max(r0, 1.0);
		if (q0 > 0.8 && q0 < 1.25 && d > 0.001) {
			float ang = atan(dvec.y, dvec.x);
			float u = (ang + 3.14159265) / 6.2831853;
			float bv = texture2D(t1, vec2(clamp(u, 0.0, 0.999), 0.5)).r;
			edge *= 1.0 + 0.12 * bv;
		}
		float q = d / max(edge, 1.0);
		vec3 coreCol = p[2].rgb;
		vec3 glowCol = p[3].rgb;
		if (q < 1.0) {
			col = mix(coreCol, glowCol, q * q);
		} else {
			float f = (q - 1.0) * 3.2;
			float a = clamp((0.55 + 0.35 * e) / (1.0 + f * f), 0.0, 1.0);
			col = mix(col, glowCol, a);
		}
	}
	return col;
}
`

const fxTurnWaveShader = `
vec3 waveStopCol(float u, float t, float night) {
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

float waveStrand(float dy, float u2pi, float t, float amp, float f1, float f2, float ph, float sp, float spread, float bright) {
	float y = amp * spread * (0.75 * sin(f1 * u2pi + ph + sp * t) + 0.25 * sin(f2 * u2pi + 1.7 * ph + 1.3 * sp * t));
	float d = abs(dy - y);
	return bright * (exp(-d * d * 0.22) + 0.28 * exp(-d * d * 0.0075));
}

vec3 fx(vec2 c) {
	vec3 col = texture2D(t0, c / csize).rgb;
	float y0 = p[0].z;
	float pad = p[0].w;
	float y1 = p[1].x;
	if (c.y < y0 - pad || c.y >= y1 + pad) {
		return col;
	}
	float t = since + p[1].z;
	float u = c.x / max(csize.x, 1.0);
	float e = texture2D(t1, vec2(clamp(u, 0.0, 1.0), 0.5)).r;
	float taper = pow(max(sin(3.14159265 * u), 0.0), 0.7);
	float full = max((y1 - y0) * 0.46, 1.0);
	float amp = full * taper * (0.07 + 0.93 * e);
	float dy = c.y - (y0 + y1) * 0.5;
	float u2pi = 6.2831853 * u;

	float w = 0.0;
	w += waveStrand(dy, u2pi, t, amp, 2.35, 5.4, 0.40, 0.72, 0.96, 0.72);
	w += waveStrand(dy, u2pi, t, amp, 2.85, 6.3, 1.65, 1.08, 0.82, 0.52);
	w += waveStrand(dy, u2pi, t, amp, 3.30, 7.1, 2.90, 0.86, 0.68, 0.48);
	w += waveStrand(dy, u2pi, t, amp, 2.55, 5.9, 4.10, 1.32, 0.56, 0.64);
	w += waveStrand(dy, u2pi, t, amp, 3.65, 7.7, 5.20, 0.96, 0.44, 0.44);
	w += waveStrand(dy, u2pi, t, amp, 3.05, 6.8, 0.95, 1.42, 0.36, 0.42);

	float haloSig2 = max(amp * amp * 0.34, 48.0);
	w += 0.36 * (0.25 + 0.75 * e) * taper * exp(-dy * dy / (2.0 * haloSig2));

	float coreY = amp * 0.12 * sin(3.0 * u2pi + 1.2 + 0.8 * t);
	float coreD = abs(dy - coreY);
	float coreS = clamp(amp / full, 0.0, 1.0) * (0.95 * exp(-coreD * coreD * 0.26) + 0.24 * exp(-coreD * coreD * 0.012));

	float edgeFade = smoothstep(0.0, max(pad, 1.0), c.y - (y0 - pad)) * smoothstep(0.0, max(pad, 1.0), (y1 + pad) - c.y);
	vec3 wcol = waveStopCol(u, t, p[1].y);
	vec3 coreCol = mix(vec3(1.0), wcol, 0.35);
	vec3 acc = (wcol * w + coreCol * coreS) * edgeFade;
	if (p[1].w >= 0.5) {
		return clamp(col - acc, 0.0, 1.0);
	}
	return clamp(col + acc, 0.0, 1.0);
}
`

const fxTurnRainbowShader = `
vec3 fx(vec2 c) {
	float entryAge = p[0].w;
	vec3 col = page(c);
	float a = entryAge + since;
	float entryOver = 0.0;
	if (entryAge >= 0.0 && a < 1.4) {
		entryOver = smoothstep(0.0, 0.12, a) * (1.0 - smoothstep(1.1, 1.4, a));
		if (entryOver > 0.001) {
			float k = csize.x / 640.0;
			vec2 dp = c / k;
			float wd = 640.0;
			float hd = csize.y / k;
			float pf = smoothstep(0.09, 0.74, a);
			float front = wd + 110.0 - (wd + 340.0) * pf;
			float bulge = 160.0 * (1.0 - 0.45 * pf);
			float haze = smoothstep(0.02, 0.30, a) * (1.0 - smoothstep(0.62, 1.4, a));
			float wave = smoothstep(0.0, 0.14, a) * (1.0 - smoothstep(0.55, 1.05, a));
			float fg = smoothstep(0.03, 0.16, a) * (1.0 - smoothstep(0.50, 0.80, a));
			float bell = sin(3.14159265 * clamp((a - 0.08) / 1.28, 0.0, 1.0));
			float invScl = 1.0 / (1.0 - 0.035 * bell * bell);
			vec2 mid = vec2(wd * 0.5, hd * 0.5);
			vec2 q = (dp - mid) * invScl + mid;
			float ny = (q.y - hd * 0.42) / max(hd * 0.62, 1.0);
			float fxPos = front - bulge * max(0.0, 1.0 - ny * ny) + 12.0 * sin(q.y * 0.022 + a * 8.0);
			float dx = q.x - fxPos;
			float env = exp(-dx * dx / 3200.0);
			float rip = env * sin(dx * 0.085 - a * 19.0);
			vec2 disp = vec2(
				(-dx * env * 0.28 + 7.0 * rip) * wave,
				(11.0 * rip * sin(q.y * 0.018 + a * 5.0) - 6.0 * env * ny) * wave
			);
			vec2 sc = clamp((q + disp) * k, vec2(0.0), csize - vec2(1.0));
			vec3 ec = page(sc);
			float h = haze * smoothstep(-90.0, 90.0, dx);
			if (h > 0.01) {
				float bo = 4.5 * h * k;
				vec3 blur = 0.25 * (
					page(clamp(sc + vec2(bo, 0.0), vec2(0.0), csize - vec2(1.0))) +
					page(clamp(sc - vec2(bo, 0.0), vec2(0.0), csize - vec2(1.0))) +
					page(clamp(sc + vec2(0.0, bo), vec2(0.0), csize - vec2(1.0))) +
					page(clamp(sc - vec2(0.0, bo), vec2(0.0), csize - vec2(1.0)))
				);
				ec = mix(ec, blur, clamp(h * 0.85, 0.0, 0.85));
				float lum = dot(ec, vec3(0.30, 0.59, 0.11));
				ec = vec3(lum * (1.0 + 0.14 * h)) + (ec - vec3(lum)) * ((1.0 + 0.35 * h) * (1.0 + 0.14 * h));
				vec2 td = (q - vec2(wd, hd * 0.42)) / (wd * 1.3);
				float rr = length(td);
				vec3 tCol = mix(
					mix(vec3(1.0, 0.59, 0.31), vec3(1.0, 0.24, 0.67), smoothstep(0.0, 0.35, rr)),
					vec3(0.59, 0.27, 1.0),
					smoothstep(0.35, 1.0, rr)
				);
				ec += tCol * (0.42 * h);
			}
			float band = exp(-dx * dx / 700.0) * fg * 0.75;
			if (band > 0.005) {
				vec3 bandC = mix(vec3(1.0, 0.47, 0.82), vec3(1.0, 0.75, 0.45), smoothstep(-1.0, 1.0, ny));
				ec += bandC * band;
			}
			float gA = 0.8 * smoothstep(0.0, 0.10, a) * (1.0 - smoothstep(0.28, 0.62, a));
			if (gA > 0.004) {
				float gR = 70.0 + 330.0 * smoothstep(0.0, 0.42, a);
				vec2 gd = vec2((dp.x - wd) / 0.6, dp.y - hd * 0.42) / gR;
				float g2 = dot(gd, gd);
				if (g2 < 9.0) {
					vec3 gc = mix(vec3(1.0, 0.66, 0.26), vec3(1.0, 0.30, 0.62), smoothstep(0.0, 1.0, sqrt(g2)));
					ec += gc * (exp(-g2 * 1.6) * gA);
				}
			}
			col = mix(col, clamp(ec, 0.0, 1.0), entryOver);
		}
	}

	float v = p[0].y;
	float vRate = p[0].z;
	if (vRate > 0.5) {
		v *= exp(-vRate * since);
	} else if (vRate < -0.5) {
		v = 1.0 - (1.0 - v) * exp(-10.46 * since);
	}
	if (v > 0.004) {
		float t = since + p[1].z;
		float boost = p[1].x;
		float thinking = p[1].y;
		float energy = p[1].w;
		float dTop = c.y;
		float dBot = csize.y - c.y;
		float dLeft = c.x;
		float dRight = csize.x - c.x;
		float bw = max(p[2].x, 24.0) * (0.85 + 0.35 * energy + 0.45 * boost * smoothstep(csize.x * 0.4, csize.x, c.x));
		float dEdge = thinking >= 0.5 ? min(dTop, dBot) : min(min(dTop, dBot), min(dLeft, dRight));
		if (dEdge < bw) {
			float fall = 1.0 - smoothstep(0.0, bw, dEdge);
			float glow = fall * fall * (0.62 + 0.28 * energy + 0.25 * boost) * v;
			vec2 rel = c - csize * 0.5;
			float ang = (abs(rel.x) + abs(rel.y) > 0.5) ? atan(rel.y, rel.x) : 0.0;
			float ph = ang * 1.5 - t * (thinking >= 0.5 ? 2.2 : 1.7);
			vec3 c0 = vec3(1.00, 0.34, 0.66);
			vec3 c1 = vec3(0.56, 0.36, 1.00);
			vec3 c2 = vec3(0.24, 0.70, 1.00);
			vec3 c3 = vec3(1.00, 0.62, 0.28);
			float s0 = 0.5 + 0.5 * sin(ph);
			float s1 = 0.5 + 0.5 * cos(ph * 0.85 + 1.2);
			vec3 aura = mix(mix(c0, c1, s0), mix(c2, c3, s0), s1);
			col = clamp(col + aura * glow * (1.0 - col * 0.35), 0.0, 1.0);
		}
	}

	float cOn = max(clamp(5.0 * v, 0.0, 1.0), entryOver);
	if (cOn > 0.004) {
		float cR = csize.x * (38.0 / 640.0);
		if ((c.x < cR + 2.0 || c.x > csize.x - cR - 2.0) && (c.y < cR + 2.0 || c.y > csize.y - cR - 2.0)) {
			vec2 cq = abs(c - csize * 0.5) - (csize * 0.5 - vec2(cR));
			float csd = length(max(cq, 0.0)) + min(max(cq.x, cq.y), 0.0) - cR;
			float ckeep = clamp(0.5 - csd, 0.0, 1.0);
			col *= mix(1.0, ckeep, cOn);
		}
	}
	return col;
}
`

func (g *gpuUIState) ensureSpecializedTurnV2(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) bool {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return false
	}
	capper, ok := dev.(interface{ GPUCaps() gpu.Caps })
	if !ok || capper.GPUCaps().MaxPrograms <= fxProgTurnRainbow {
		return false
	}
	if g.turnSpecTried == gen {
		return g.turnSpecOK
	}
	g.turnSpecTried = gen
	if err := dev.SetFXProgram(fxProgTurnBars, gpu.FXPresent, fxTurnBarsShader); err != nil {
		slog.Warn("gpu ui: specialized turn-bars shader failed", "err", err)
		return false
	}
	if err := dev.SetFXProgram(fxProgTurnOrb, gpu.FXPresent, fxTurnOrbShader); err != nil {
		slog.Warn("gpu ui: specialized turn-orb shader failed", "err", err)
		return false
	}
	if err := dev.SetFXProgram(fxProgTurnWave, gpu.FXPresent, fxTurnWaveShader); err != nil {
		slog.Warn("gpu ui: specialized turn-wave shader failed", "err", err)
		return false
	}
	if err := dev.SetFXProgram(fxProgTurnRainbow, gpu.FXPresent, fxTurnRainbowShader); err != nil {
		slog.Warn("gpu ui: specialized turn-rainbow shader failed", "err", err)
		return false
	}
	g.turnSpecOK = true
	return true
}

func cueGPUKeyOf(s scene, r *renderer) cueGPUKey {
	k := cueGPUKey{
		second: s.now.Unix(), cue: s.cue, heard: s.heard, reply: s.reply, failed: s.failed,
		linkDown: s.linkDown, skin: skin(), muted: s.muted, unlitMute: s.unlitMute,
		addonListening: s.addonListening, dark: dark(), redClock: s.redClockFace(),
		dash: s.showDash, dashSheet: s.dashSheetUp(), sheet: s.showSheet, drawer: s.showDrawer,
		weather: s.showWeather, cal: s.showCalendar, deck: s.showDeck, alert: s.showAlert,
		strip: s.strip, nowPlaying: s.nowPlaying, faved: s.faved, lcars: r.lcarsDrawn,
		notif: s.showNotification, remind: s.showReminder, announce: s.showAnnouncement,
		hasPopup: s.popup != nil, streaming: s.streaming, listening: s.listening,
		updateActive: s.updateActive, callOver: s.callOverPage(),
		dashScroll: s.dashScroll, deckPage: s.deck.page, reviewPage: s.reviewPage,
		drawnVersion: s.drawn.Version, w: r.w, h: r.h,
		longerAddon: s.longer.addon, longerLeft: s.longer.left,
	}
	if s.addonPage != nil {
		k.addonID, k.addonRev = s.addonPage.id, s.addonPage.sc.Rev
	}
	return k
}

// gpuCueMovingPage reports whether the page underneath the cue band animates or receives live
// frames faster than once a second (weather art/forecast FX, photo crossfades, flip clock turns,
// cast, streamed dashboards or Tessera layouts), so tryGPUCueFX stays on the CPU path instead of
// caching canvas_tex for a whole second.
func gpuCueMovingPage(s scene, r *renderer, now time.Time) bool {
	if s.showCast || s.notifyPulse > 0 {
		return true
	}
	if s.showDash && s.dashMode != config.DashboardDrawn {
		return true
	}
	if s.showDash && s.picFx != fxNone {
		return true
	}
	if s.artFx != fxNone && !s.artFx.calm() {
		return true
	}
	if s.showWeather && s.sky != fxNone && !s.sky.calm() {
		return true
	}
	if r != nil && r.flipBusy(now) {
		return true
	}
	if (s.slideshow != nil || s.slideshowScreensaver != nil) && home.Get().SlideshowTransitioning() {
		return true
	}
	return false
}

// tryGPUCueFX drives the top Cue light band (listening/thinking/replying) at 60 fps on the GPU
// between base-page/caption updates. When reuseCanvas is true, it skips both CPU drawing and the
// 4 MB canvas upload.
func (d *Display) tryGPUCueFX(s scene, now time.Time, reuseCanvas bool) (time.Duration, bool) {
	if d.dev == nil || d.r == nil || len(d.shots) > 0 || s.press.on || s.showVideo || s.showCamera ||
		s.showRadar || s.showVolume || s.volSlider.open || s.turnOver || s.failed != "" ||
		s.dashAdjust.entity != "" || rainbowHere(s) || (s.micOffSaid() && !s.redClockFace()) ||
		gpuCueMovingPage(s, d.r, now) {
		d.gpuUI.turn.reset()
		return 0, false
	}
	light, _ := cueOver(s)
	if !light || !cueLit(s.cue) || d.r.packOverViewFor(s) != nil {
		d.gpuUI.turn.reset()
		return 0, false
	}
	gen := d.gpuUI.ensureCueProgram(d.dev)
	if gen == 0 {
		return 0, false
	}

	key := cueGPUKeyOf(s, d.r)
	if reuseCanvas {
		if !d.gpuUI.turn.baseOK || d.gpuUI.turn.gen != gen || d.gpuUI.turn.baseKey != key ||
			d.dev.CanvasSeq() != d.gpuUI.turn.canvasSeq {
			return 0, false
		}
	}

	var mode float32
	switch s.cue {
	case "listening":
		mode = 0
	case "thinking":
		mode = 1
	default:
		mode = 2
	}

	bandCol := cueColor(s, amber)
	top := d.r.cueTop()
	bandH := d.r.s(cueBand)
	tOff := float32(math.Mod(float64(time.Since(s.since).Milliseconds())/1000.0, 600.0))
	if tOff < 0 {
		tOff = 0
	}

	params := [][4]float32{
		{mode, tOff, float32(top), float32(bandH)},
		{float32(bandCol.R) / 255, float32(bandCol.G) / 255, float32(bandCol.B) / 255, 0},
	}

	nextWait := now.Truncate(idleFrame).Add(idleFrame).Sub(now)
	if nextWait < 33*time.Millisecond {
		nextWait = 33 * time.Millisecond
	}

	everyMs := fxRefreshStepMs(d.dev)
	untilMs := uint32(nextWait.Milliseconds()) + 120
	if mode == 0 {
		// Smooth 1.6 s listening breath looks identical at 30 fps with half the scanout bandwidth.
		everyMs = 33
	} else if mode == 2 {
		// Replying cue bar is steady: no self-timer needed.
		everyMs, untilMs = 0, 0
	}
	if !reuseCanvas {
		d.gpuUI.turn.top = max(brightestRGBAFast(d.r.dst), int(max(bandCol.R, max(bandCol.G, bandCol.B))))
	}
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}

	skipCanvas := reuseCanvas
	if !d.dev.PresentFX(skipCanvas, fxProgCue, params, 0, everyMs, untilMs, d.gpuUI.turn.top) {
		d.gpuUI.turn.reset()
		return 0, false
	}
	d.gpuUI.turn.gen = gen
	d.gpuUI.turn.baseOK = true
	d.gpuUI.turn.baseKey = key
	d.gpuUI.turn.canvasSeq = d.dev.CanvasSeq()
	d.gpuUI.markCanvasFresh(gen, d.dev.CanvasSeq(), false)
	d.gpuUI.setCanvasHeaderMeta(s)
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return nextWait, true
}

// gpuCueAfterDraw uploads the freshly CPU-drawn cue base frame into canvas_tex and kicks off the
// 60 fps GPU band animation immediately.
func (d *Display) gpuCueAfterDraw(s scene, now time.Time) (time.Duration, bool) {
	return d.tryGPUCueFX(s, now, false)
}

func gpuTurnVisBlocked(s scene) bool {
	return !turnShown(s) || s.eq == nil || s.press.on || s.showVideo || s.showCamera ||
		s.showVolume || s.volSlider.open || s.showSheet || s.showDrawer || s.showAlert ||
		s.showNotification || s.showReminder || s.showAnnouncement || s.popup != nil ||
		s.updateActive || s.bt.Pairing || s.pin.open || s.setupAsking || s.showVideoAsk ||
		s.portal != nil || s.qrscan != nil || s.camtest != nil || s.showWifi || s.announceRecording ||
		s.streaming || s.listening || s.callOverPage() || s.addonPage != nil ||
		s.ytapp != nil || s.custom.name != "" || s.showCast || s.appsPop || s.photoHide != nil
}

// eqLinesKey encodes the exact visible laid-out voice-turn lines (face identity, RGBA color,
// line height, text) so GPU turn backgrounds repaint only when visible lines change rather than
// on every 30 fps s.said tick.
func eqLinesKey(r *renderer, lines []eqLine) string {
	var b strings.Builder
	for _, l := range lines {
		faceTag := 0
		if r != nil {
			switch l.face {
			case r.body:
				faceTag = 1
			case r.small:
				faceTag = 2
			case r.tiny:
				faceTag = 3
			}
		}
		fmt.Fprintf(&b, "%d:%d:%02x%02x%02x%02x:%s\x00", faceTag, l.lineH, l.c.R, l.c.G, l.c.B, l.c.A, l.text)
	}
	return b.String()
}

// tryGPUTurnVis accelerates full-screen voice-turn EQ bars, Orb, and Wave visualizers on the GPU
// using a direct-paint hole-punched ground+text texture (t0) and a 128-byte 32x1 band texture (t1).
func (d *Display) tryGPUTurnVis(s scene, now time.Time) (time.Duration, bool) {
	if gpuTurnVisBlocked(s) {
		d.gpuUI.resetTurnVis(d.dev)
		return 0, false
	}
	if _, ok := turnPackEvery(s.eq.style); ok {
		d.gpuUI.resetTurnVis(d.dev)
		return 0, false
	}
	isWave := s.eq.wave || s.eq.style == "wave"
	isBars := !isWave && (s.eq.style == "" || s.eq.style == "bars")
	isOrb := !isWave && s.eq.style == "orb"
	if !isBars && !isOrb && !isWave {
		d.gpuUI.resetTurnVis(d.dev)
		return 0, false
	}
	gen := d.gpuUI.ensureTurnVisProgram(d.dev)
	if gen == 0 {
		d.gpuUI.turn.rbBaseOK = false
		return 0, false
	}

	r := d.r
	r.useFont()
	ground := turnGround(s)
	pct := 54
	if isOrb || isWave {
		pct = 58
	}
	top, bot, under, bottom, lines := r.eqLayout(s, pct)
	band := image.Rect(r.s(40), top, r.w-r.s(40), bot)

	styleTag := "bars"
	if isOrb {
		styleTag = "orb"
	} else if isWave {
		styleTag = "wave"
	}
	ts := &d.gpuUI.turn
	bgKey := fmt.Sprintf("tv|%s|%s|%d|%d|%d|%s|%v|%v|%v|%v|%v|%v|%s|%s|%v|%s|%d|%dx%d",
		styleTag, s.phase, bot, under, bottom, eqLinesKey(r, lines), s.eq.night, ground, s.muted,
		s.unlitMute, s.micOffSaid(), s.addonListening, s.linkDown, skin(), r.faceKey(), screenLang(), r.textSize, r.w, r.h)
	if ts.visGen != gen || ts.visKey != bgKey || d.gpuUI.texOwner[fxSlotPage] != fxOwnerTurnVis {
		err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPage, fxOwnerTurnVis, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			fillCanvas(r.dst, ground)
			r.eqText(lines, bot+under, bottom)
			r.setPortalPill(image.Rectangle{})
			r.header(s)
			ts.visPortal = r.portalPillAt()
			ts.visTop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: turn bg upload failed", "err", err)
			return 0, false
		}
		ts.visGen = gen
		ts.visKey = bgKey
	}

	// Pack 32 bands into a 32x1 RGBA texture (128 bytes total!).
	if ts.visBandsImg == nil || ts.visBandsImg.Rect != image.Rect(0, 0, eqBands, 1) {
		ts.visBandsImg = image.NewRGBA(image.Rect(0, 0, eqBands, 1))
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
		ts.visBandsImg.Pix[off] = uint8(lv*255 + 0.5)
		ts.visBandsImg.Pix[off+1] = uint8(pk*255 + 0.5)
		ts.visBandsImg.Pix[off+2] = 0
		ts.visBandsImg.Pix[off+3] = 255
	}
	d.gpuUI.claimSlot(fxSlotStrip, fxOwnerTurnVis)
	if err := d.dev.SetFXTexture(fxSlotStrip, ts.visBandsImg, isWave, 0, 0); err != nil {
		if d.gpuUI.texOwner[fxSlotStrip] == fxOwnerTurnVis {
			d.gpuUI.texOwner[fxSlotStrip] = fxOwnerNone
		}
		slog.Warn("gpu ui: turn bands upload failed", "err", err)
		return 0, false
	}

	var params [][4]float32
	var everyMs, untilMs uint32
	nextWait := eqFrame
	useSpec := d.gpuUI.ensureSpecializedTurnV2(d.dev)
	prog := fxProgTurnVis
	switch {
	case isBars:
		var nightF float32
		if s.eq.night {
			nightF = 1
		}
		params = [][4]float32{
			{0, float32(band.Min.X), float32(band.Min.Y), float32(band.Max.X)},
			{float32(band.Max.Y), nightF, 0, 0},
			{float32(ground.R) / 255, float32(ground.G) / 255, float32(ground.B) / 255, 0},
		}
		if useSpec {
			prog = fxProgTurnBars
		}
	case isOrb:
		core, glow := orbColors(s.eq.phase, s.eq.night)
		e := turnEnergy(s.eq)
		var thinkingF float32
		tOff := float32(float64(now.UnixMilli()%100000) / 1000.0)
		if s.eq.phase == "thinking" {
			thinkingF = 1
			everyMs = 33 // smooth 2.4 rad/s thinking pulse at 30 fps
			untilMs = 200
		}
		nextWait = waveFrame
		params = [][4]float32{
			{1, float32(band.Min.X), float32(band.Min.Y), float32(band.Max.X)},
			{float32(band.Max.Y), thinkingF, tOff, float32(e)},
			{float32(core.R) / 255, float32(core.G) / 255, float32(core.B) / 255, 0},
			{float32(glow.R) / 255, float32(glow.G) / 255, float32(glow.B) / 255, 0},
		}
		if useSpec {
			prog = fxProgTurnOrb
		}
	default: // Wave
		var nightF, lightSkinF float32
		if s.eq.night {
			nightF = 1
		}
		if luma(ground.R, ground.G, ground.B) > 128 {
			lightSkinF = 1
		}
		tOff := float32(float64(now.UnixMilli()%100000) / 1000.0)
		pad := r.s(20)
		if s.phase == "lingering" {
			if !s.eq.quiet {
				everyMs = 33
				untilMs = 120
			}
		} else {
			everyMs = fxRefreshStepMs(d.dev)
			untilMs = 120
		}
		nextWait = eqFrame
		params = [][4]float32{
			{3, 0, float32(top), float32(pad)},
			{float32(bot), nightF, tOff, lightSkinF},
		}
		if useSpec {
			prog = fxProgTurnWave
		}
	}
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	reads := uint32((1 << fxSlotPage) | (1 << fxSlotStrip))
	if !d.dev.PresentFX(true, prog, params, reads, everyMs, untilMs, max(ts.visTop, 245)) {
		return 0, false
	}
	r.clearGPUOverlays(ts.visPortal, true)
	d.gpuUI.clearCanvasFresh()
	d.clockDrawn = ""
	if s.phase == "lingering" && s.eq.quiet {
		return time.Until(now.Truncate(idleFrame).Add(idleFrame)), true
	}
	return nextWait, true
}

// tryGPURainbow drives the full Rainbow lifecycle (entry wave -> settled perimeter aura -> exit
// decay + rounded corners) at 60 fps on the GPU without spawning the 3-core CPU entry blur or
// CPU glow buffers. Canvas redraws run ONLY when the underlying page changes or the frosted card
// is actively animating/scrolling/fading (via FinishNoGlow).
func (d *Display) tryGPURainbow(s scene, now time.Time) (time.Duration, bool) {
	if !rainbowHere(s) || d.dev == nil || d.r == nil || len(d.shots) > 0 || s.press.on ||
		s.showVideo || s.showCamera || s.showRadar || s.showVolume || s.volSlider.open ||
		s.turnOver || s.failed != "" || s.dashAdjust.entity != "" ||
		gpuCueMovingPage(s, d.r, now) || d.r.packOverViewFor(s) != nil {
		d.gpuUI.turn.rbBaseOK = false
		return 0, false
	}
	light, _ := cueOver(s)
	r := d.r
	if (!light || !cueLit(s.cue)) && !r.rainbow.Busy() {
		d.gpuUI.turn.rbBaseOK = false
		return 0, false
	}
	// Compile the shader BEFORE calling rainbowBegin so a shader failure never steals wasLit.
	gen := d.gpuUI.ensureTurnVisProgram(d.dev)
	if gen == 0 {
		d.gpuUI.turn.rbBaseOK = false
		return 0, false
	}
	r.rainbowBegin(s)
	gf := r.rainbow.GPUFrame()
	if !gf.Active {
		d.gpuUI.turn.rbBaseOK = false
		return 0, false
	}

	needCard := r.rainbow.CardNeedsDraw()
	ck := cueGPUKeyOf(s, r)
	rbKey := fmt.Sprintf("rb|%v|%.3f|%v|%v", ck, s.said, gf.CardUp, s.micOffSaid())
	ts := &d.gpuUI.turn
	skipCanvas := !needCard && ts.rbGen == gen && ts.rbBaseOK && ts.rbKey == rbKey && d.dev.CanvasSeq() == ts.rbCanvasSeq
	if !skipCanvas {
		// Preserve GPU entry state across r.draw's internal same-timestamp rainbowBegin call.
		r.rainbow.MarkGPUEntering()
		r.skipRainbowGlow = true
		r.draw(s)
		r.skipRainbowGlow = false
		ts.rbTop = max(brightestRGBAFast(r.dst), 245)
	}

	var thinkingF float32
	if gf.On && s.cue == "thinking" && gf.Boost < 0.05 {
		thinkingF = 1
	}
	energy := float32(0.35)
	if gf.On && (s.cue == "listening" || s.cue == "replying") {
		energy = float32(turnEnergy(eqFor(s.cue, false, now)))
	}
	var visRate float32
	if !gf.On {
		visRate = 5.0 // matches (1-0.08)^60 per second exit decay
	} else if gf.Vis < 0.99 && (!gf.Entering || gf.EntryAge >= 0.16) {
		visRate = -1.0 // matches (1-0.16)^60 per second entry ramp
	}
	entryAge := float32(-1.0)
	if gf.Entering {
		entryAge = float32(gf.EntryAge)
	}
	tOff := float32(math.Mod(float64(time.Since(s.since).Milliseconds())/1000.0, 600.0))
	if tOff < 0 {
		tOff = 0
	}
	params := [][4]float32{
		{2, float32(gf.Vis), visRate, entryAge},
		{float32(gf.Boost), thinkingF, tOff, energy},
		{float32(r.s(54)), 0, 0, 0},
	}

	nextWait := eqFrame
	everyMs := fxRefreshStepMs(d.dev)
	if needCard {
		nextWait = 33 * time.Millisecond
	} else if !gf.Entering && gf.On && s.cue == "thinking" {
		everyMs = 33 // settled thinking perimeter aura turns smoothly at 30 fps
		nextWait = min(now.Truncate(idleFrame).Add(idleFrame).Sub(now), 250*time.Millisecond)
		if nextWait < 33*time.Millisecond {
			nextWait = 33 * time.Millisecond
		}
	}
	untilMs := uint32(nextWait.Milliseconds()) + 80
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	prog := fxProgTurnVis
	if d.gpuUI.ensureSpecializedTurnV2(d.dev) {
		prog = fxProgTurnRainbow
	}
	if !d.dev.PresentFX(skipCanvas, prog, params, 0, everyMs, untilMs, ts.rbTop) {
		ts.rbBaseOK = false
		return 0, false
	}
	if skipCanvas {
		r.rainbow.ConsumeGPUSkip()
	}
	ts.rbGen = gen
	ts.rbKey = rbKey
	ts.rbBaseOK = true
	ts.rbCanvasSeq = d.dev.CanvasSeq()
	d.gpuUI.markCanvasFresh(gen, d.dev.CanvasSeq(), false)
	d.gpuUI.setCanvasHeaderMeta(s)
	return nextWait, true
}
