//go:build !dot && !spot

package display

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"math"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only Mali-T720 / Panfrost GPU UI acceleration using techo5-gpu's built-in OP_FX_* protocol
// (OP_FX_PROGRAM, OP_FX_TEXTURE, OP_FX_ITEMS, OP_FX_PRESENT). Kept in dedicated *_fork.go files so
// merges with upstream display.go stay limited to a handful of hook lines.
//
// Accelerators:
//   - Settings and Drawer 60 fps scrolling + GPU press tint (fxScrollShader) and 60 fps Drawer
//     slide-in over a clean canvas (fxDrawerSlideShader).
//   - 30 fps weather particles + refracting glass drops on clock and forecast pages (fxWeatherItemsShader).
//   - 60 fps voice-turn Cue light band (gpu_turn_fork.go), 60 fps Drawn Dashboard scrolling
//     (gpu_dash_fork.go), and Glow / Flip clock animations (gpu_clock_fork.go).

const (
	fxProgScroll       uint32 = 0
	fxProgPassthrough  uint32 = 1
	fxProgWeatherItems uint32 = 2
	fxProgCue          uint32 = 3
	fxProgDash         uint32 = 4
	fxProgGlow         uint32 = 5
	fxProgFlip         uint32 = 6
	fxProgDrawerSlide  uint32 = 7
	fxProgVolume       uint32 = 8
	fxProgCrossfade    uint32 = 9
	fxProgSheetDial    uint32 = 10
	fxProgTurnVis      uint32 = 11
	fxProgCamera       uint32 = 12
	fxProgFace         uint32 = 13

	fxTexChrome  uint32 = 0
	fxTexList    uint32 = 1
	fxTexOverlay uint32 = 2

	fxScrollMaxStripH = 4096
	fxScrollAnimMs    = 140
	fxScrollStepMs    = 16
	fxScrollSlackMs   = 100
	fxDrawerSlideMs   = 100
	fxRowPressDelay   = 90 * time.Millisecond
	fxWeatherStepMs   = 33
	fxLiftPace        = 33 * time.Millisecond
)

// fxDrawerSlideShader is the unified GPU Drawer compositor used for both the 100 ms 60 fps
// slide-in AND steady-state scrolling, tab switching, and press feedback.
//
//   - Backdrop: canvas_tex dimmed by underDim (when p[0].w >= 0.5), or t2 (r.under.pix) once refreshed.
//
//   - t0: premultiplied panel-sized chrome (shadow + card + close button + tab strip); tab switches
//     only partial-upload the ~64 px tab strip band (~190 KB).
//
//   - t1: premultiplied lazy viewport-first row strip composited over t0 with scroll easing, edge
//     fades, scrollbar thumb and press tint.
//
//     p[0] = (slideDist, dimTarget, slideDur, useCanvasBG_or_1_plus_slideElapsed)
//     p[1] = (panelX0, panelY0, panelX1, panelY1)
//     p[2] = (listX0, listY0, listX1, listY1)
//     p[3] = (stripW, stripTexH, maxScroll, fadePx)
//     p[4] = (fromScroll, toScroll, scrollDur, contentH)
//     p[5] = (thumbX, thumbW, thumbH, padY)
//     p[6] = (thumbR, thumbG, thumbB, pressRad)
//     p[7] = (pressX0, pressY0, pressX1, pressY1)
//     p[8] = (pressR, pressG, pressB, pressAlpha)
const fxDrawerSlideShader = `
vec3 fx(vec2 c) {
	float sdur = p[0].z;
	float s0 = p[0].w >= 0.5 ? max(p[0].w - 1.0, 0.0) : 0.0;
	float st = sdur > 0.001 ? clamp((since + s0) / sdur, 0.0, 1.0) : 1.0;
	float su = 1.0 - st;
	float sease = 1.0 - su * su * su;
	float sx = c.x - p[0].x * (1.0 - sease);
	vec4 pr = p[1];
	vec4 ch = vec4(0.0);
	if (sx >= pr.x && sx < pr.z && c.y >= pr.y && c.y < pr.w) {
		vec2 puv = vec2((sx - pr.x) / (pr.z - pr.x), (c.y - pr.y) / (pr.w - pr.y));
		ch = texture2D(t0, puv);
	}
	vec3 col;
	if (ch.a >= 0.996) {
		col = ch.rgb;
	} else {
		float dimK = mix(1.0, p[0].y, sease);
		if (p[0].w >= 0.5) {
			col = page(c) * dimK;
		} else {
			col = texture2D(t2, c / csize).rgb;
		}
		if (ch.a > 0.001) {
			col = clamp(ch.rgb + col * (1.0 - ch.a), 0.0, 1.0);
		}
	}
	vec4 list = p[2];
	if (sx >= list.x && sx < list.z && c.y >= list.y && c.y < list.w) {
		float ldur = p[4].z;
		float lt = ldur > 0.001 ? clamp(since / ldur, 0.0, 1.0) : 1.0;
		float lu = 1.0 - lt;
		float lease = 1.0 - lu * lu * lu;
		float scroll = mix(p[4].x, p[4].y, lease);
		float sy = c.y - list.y + scroll;
		float maxS = p[3].z;
		if (sy >= 0.0 && sy < p[4].w) {
			vec2 luv = vec2((sx - list.x) / p[3].x, sy / p[3].y);
			vec4 fg = texture2D(t1, luv);
			float fade = p[3].w;
			float vis = 1.0;
			if (fade > 0.5 && maxS > 0.5) {
				float dyTop = c.y - list.y;
				if (scroll > 0.5 && dyTop < fade) {
					vis *= 1.0 - (1.0 - dyTop / fade) * 0.9 * clamp(scroll / 16.0, 0.0, 1.0);
				}
				float dyBot = list.w - c.y;
				if (scroll < maxS - 0.5 && dyBot < fade) {
					vis *= 1.0 - (1.0 - dyBot / fade) * 0.9 * clamp((maxS - scroll) / 16.0, 0.0, 1.0);
				}
			}
			col = clamp(fg.rgb * vis + col * (1.0 - fg.a * vis), 0.0, 1.0);
		}
		if (maxS > 0.5 && abs(sx - p[5].x) <= p[5].y) {
			float tx = p[5].x;
			float tw = p[5].y;
			float th = p[5].z;
			float padY = p[5].w;
			float track = max((list.w - list.y) - 2.0 * padY - th, 0.0);
			float ty0 = list.y + padY + track * clamp(scroll / maxS, 0.0, 1.0);
			float ty1 = ty0 + th;
			float rad = tw * 0.5;
			float cy = clamp(c.y, ty0 + rad, ty1 - rad);
			float d = length(vec2(sx, c.y) - vec2(tx, cy)) - rad;
			float cov = clamp(0.5 - d, 0.0, 1.0);
			col = mix(col, p[6].rgb, cov);
		}
	}
	vec4 pb = p[7];
	float pa = p[8].w;
	if (pa > 0.001 && sx >= pb.x && sx < pb.z && c.y >= pb.y && c.y < pb.w) {
		vec2 hs = (pb.zw - pb.xy) * 0.5;
		float prad = min(p[6].w, min(hs.x, hs.y));
		vec2 q = abs(vec2(sx, c.y) - (pb.xy + hs)) - (hs - vec2(prad));
		float d = length(max(q, 0.0)) + min(max(q.x, q.y), 0.0) - prad;
		float pcov = clamp(0.5 - d, 0.0, 1.0) * pa;
		col = mix(col, p[8].rgb, pcov);
	}
	return col;
}
`

const fxScrollShader = `
vec3 fx(vec2 c) {
	vec4 list = p[0];
	vec3 col;
	if (c.x >= list.x && c.x < list.z && c.y >= list.y && c.y < list.w) {
		float dur = p[2].z;
		float t = dur > 0.001 ? clamp(since / dur, 0.0, 1.0) : 1.0;
		float u = 1.0 - t;
		float ease = 1.0 - u * u * u;
		float scroll = mix(p[2].x, p[2].y, ease);
		float sy = c.y - list.y + scroll;
		float maxS = p[1].z;

		vec4 fg = vec4(0.0);
		float vis = 1.0;
		if (sy >= 0.0 && sy < p[2].w) {
			vec2 luv = vec2((c.x - list.x) / p[1].x, sy / p[1].y);
			fg = texture2D(t1, luv);
			float fade = p[1].w;
			if (fade > 0.5 && maxS > 0.5) {
				float dyTop = c.y - list.y;
				if (scroll > 0.5 && dyTop < fade) {
					vis *= 1.0 - (1.0 - dyTop / fade) * 0.9 * clamp(scroll / 16.0, 0.0, 1.0);
				}
				float dyBot = list.w - c.y;
				if (scroll < maxS - 0.5 && dyBot < fade) {
					vis *= 1.0 - (1.0 - dyBot / fade) * 0.9 * clamp((maxS - scroll) / 16.0, 0.0, 1.0);
				}
			}
		}
		float fa = fg.a * vis;
		if (fa >= 0.996) {
			col = fg.rgb * vis;
		} else {
			vec3 base = texture2D(t0, c / csize).rgb;
			col = fa > 0.001 ? clamp(fg.rgb * vis + base * (1.0 - fa), 0.0, 1.0) : base;
		}
		if (maxS > 0.5 && abs(c.x - p[3].w) <= p[4].x) {
			float tx = p[3].w;
			float tw = p[4].x;
			float th = p[4].y;
			float padY = p[4].z;
			float track = max((list.w - list.y) - 2.0 * padY - th, 0.0);
			float ty0 = list.y + padY + track * clamp(scroll / maxS, 0.0, 1.0);
			float ty1 = ty0 + th;
			float rad = tw * 0.5;
			float cy = clamp(c.y, ty0 + rad, ty1 - rad);
			float d = length(c - vec2(tx, cy)) - rad;
			float cov = clamp(0.5 - d, 0.0, 1.0);
			col = mix(col, p[5].rgb, cov);
		}
	} else {
		col = texture2D(t0, c / csize).rgb;
	}
	vec4 pr = p[6];
	float pa = p[7].w;
	if (pa > 0.001 && c.x >= pr.x && c.x < pr.z && c.y >= pr.y && c.y < pr.w) {
		vec2 hs = (pr.zw - pr.xy) * 0.5;
		float prad = min(p[4].w, min(hs.x, hs.y));
		vec2 q = abs(c - (pr.xy + hs)) - (hs - vec2(prad));
		float d = length(max(q, 0.0)) + min(max(q.x, q.y), 0.0) - prad;
		float pcov = clamp(0.5 - d, 0.0, 1.0) * pa;
		col = mix(col, p[7].rgb, pcov);
	}
	return col;
}
`

const fxPassthroughShader = `
vec3 fx(vec2 c) {
	return page(c);
}
`

const fxWeatherItemsShader = `
varying vec2 v_uv;
varying vec2 v_pos;
varying vec4 v_meta;

#ifdef VERTEX
void item() {
	float t = since + p[0].w;
	float kind = a2.x;
	vec2 loc = corner * 2.0 - 1.0;
	v_uv = loc;

	if (kind < 0.5) {
		// Rain / sleet streak: wrapped linear travel with quad rotated along velocity.
		float margin = max(a1.x, a1.y) + 12.0;
		float spanX = csize.x + 2.0 * margin;
		float spanY = csize.y + 2.0 * margin;
		float px = mod(a0.x + a0.z * t + margin, spanX) - margin;
		float py = mod(a0.y + a0.w * t + margin, spanY) - margin;
		vec2 dir = normalize(vec2(a0.z, a0.w));
		vec2 perp = vec2(-dir.y, dir.x);
		vec2 pos = vec2(px, py) + dir * (loc.y * a1.y) + perp * (loc.x * a1.x);
		v_pos = pos;
		v_meta = vec4(0.0, a2.y, a1.x, 0.0);
		gl_Position = at(pos);
		return;
	}
	if (kind < 1.5) {
		// Snow / hail disc with sinusoidal horizontal drift.
		float margin = a1.x + 12.0;
		float spanX = csize.x + 2.0 * margin;
		float spanY = csize.y + 2.0 * margin;
		float py = mod(a0.y + a0.w * t + margin, spanY) - margin;
		float sway = sin(t * a1.w + a2.z) * a1.z;
		float px = mod(a0.x + a0.z * t + sway + margin, spanX) - margin;
		vec2 pos = vec2(px, py) + loc * a1.xy;
		v_pos = pos;
		v_meta = vec4(1.0, a2.y, a1.x, a2.w);
		gl_Position = at(pos);
		return;
	}
	// Refracting raindrop on the glass: cycles lifetime, fades in/out, optional slow slide.
	float period = max(a1.w, 4.0);
	float u = mod(t + a2.z, period);
	float fade = clamp(u / 0.25, 0.0, 1.0) * clamp((period - u) / 1.4, 0.0, 1.0);
	float slide = max(u - 1.2, 0.0) * a0.w;
	float wander = sin(slide * 0.025 + a2.w) * a1.z;
	float px = a0.x + wander;
	float py = a0.y + slide;
	float r = a1.x * (0.78 + 0.22 * clamp(u / 0.2, 0.0, 1.0));
	if (py - r > csize.y || fade <= 0.005) {
		v_pos = vec2(-100.0);
		v_meta = vec4(2.0, 0.0, r, 0.0);
		gl_Position = vec4(-2.0, -2.0, 0.0, 1.0);
		return;
	}
	vec2 pos = vec2(px, py) + loc * vec2(r * 1.05, r * 1.12);
	v_pos = pos;
	v_meta = vec4(2.0, a2.y * fade, r, 0.0);
	gl_Position = at(pos);
}
#else
vec4 color() {
	float kind = v_meta.x;
	float alpha = v_meta.y;
	if (alpha <= 0.002) {
		discard;
	}
	if (kind < 0.5) {
		// Soft anti-aliased rain streak tapered at both ends.
		float along = clamp(1.0 - abs(v_uv.y), 0.0, 1.0);
		float across = 1.0 - smoothstep(0.15, 1.0, abs(v_uv.x));
		float a = alpha * across * smoothstep(0.0, 0.45, along);
		return vec4(p[0].rgb * a, a);
	}
	if (kind < 1.5) {
		// Soft snow / hail flake.
		float r = length(v_uv);
		if (r >= 1.0) {
			discard;
		}
		float edge = v_meta.w > 0.5 ? 0.65 : 0.25;
		float a = alpha * (1.0 - smoothstep(edge, 1.0, r));
		return vec4(p[1].rgb * a, a);
	}
	// Optical raindrop on glass: inverted refracted backdrop, dark rim, specular highlight.
	float r = length(v_uv);
	if (r >= 1.0) {
		discard;
	}
	float cov = (1.0 - smoothstep(0.84, 1.0, r)) * alpha;
	vec2 sampleAt = clamp(v_pos - v_uv * (v_meta.z * 0.65), vec2(0.5), csize - vec2(0.5));
	vec3 bg = page(sampleAt);
	float rim = smoothstep(0.62, 0.96, r);
	vec3 col = mix(bg * 0.96, vec3(0.06, 0.09, 0.13), rim * 0.48);
	float spec = 1.0 - smoothstep(0.0, 0.38, length(v_uv - vec2(-0.32, -0.34)));
	float cres = (1.0 - smoothstep(0.0, 0.55, length(v_uv - vec2(0.18, 0.44)))) * smoothstep(0.35, 0.78, r);
	col += vec3(0.96, 0.98, 1.0) * (spec * 0.55 + cres * 0.22);
	col = clamp(col, 0.0, 1.0);
	return vec4(col * cov, cov);
}
#endif
`

type forecastMetaKey struct {
	muted, unlitMute, addonListening bool
	linkDown, missed, slideTrouble   string
	playingWord, btConnected         string
}

type fxTexOwner uint8

const (
	fxOwnerNone fxTexOwner = iota
	fxOwnerScroll
	fxOwnerSlide
	fxOwnerDrawerBG
	fxOwnerDash
	fxOwnerGlow
	fxOwnerFlip
	fxOwnerPicker
	fxOwnerLibrary
	fxOwnerVolume
	fxOwnerMedia
	fxOwnerControls
	fxOwnerTurnVis
	fxOwnerCamera
	fxOwnerYTApp
)

type gpuUIState struct {
	progGen        uint64
	disabled       uint64 // helper gen where base program compilation failed
	scrollOK       bool
	weatherOK      bool
	cueOK          bool
	cueTried       uint64
	dashOK         bool
	dashTried      uint64
	glowOK         bool
	glowTried      uint64
	flipOK         bool
	flipTried      uint64
	slideOK        bool
	slideTried     uint64
	volOK          bool
	volTried       uint64
	xfadeOK        bool
	xfadeTried     uint64
	dialOK         bool
	dialTried      uint64
	turnVisOK      bool
	turnVisTried   uint64
	camOK          bool
	camTried       uint64
	faceOK         bool
	faceTried      uint64
	overlayOK      bool
	overlayTried   uint64
	prewarmGen     uint64
	prewarmIdx     int
	canvasKind     gpuCanvasKind
	canvasFreshGen uint64
	canvasFreshSeq uint64
	canvasFreshSec int64
	canvasSlideOK  bool
	texOwner       [gpu.FXMaxTextures]fxTexOwner

	drawerWasOpen bool

	// Unified GPU drawer panel & backdrop state:
	//   - drawerPanelShell caches the premultiplied panel (shadow + card + close X + rule) across
	//     opens and tab switches so opening the drawer or switching tabs never redraws the shadow or
	//     skin paper texture.
	//   - drawerPanelImg adds the active tab strip and is uploaded to t0 (partial 64 px upload on tab
	//     switches!).
	//   - drawerCanvas* tracks the bare-clock canvas_tex captured on open so the drawer stays on GPU
	//     with zero post-slide CPU stall; once expired, r.under.pix is uploaded once to t2.
	drawerPanelShellKey string
	drawerPanelShell    *image.RGBA
	drawerPanelGen      uint64
	drawerPanelTab      int
	drawerPanelImg      *image.RGBA
	drawerPanelZones    []zone
	drawerPanelTop      int
	drawerCanvasGen     uint64
	drawerCanvasSeq     uint64
	drawerCanvasUK      string
	drawerCanvasAt      time.Time
	drawerCanvasMin     time.Time
	drawerSlideStart    time.Time
	drawerSlideFull     float64
	drawerBGGen         uint64
	drawerBGUnderGen    uint64
	drawerBGImg         *image.RGBA
	drawerBGTop         int
	drawerLastTabAt     time.Time
	drawerLastTab       int

	// Cached Settings chrome state (t0)
	chromeGen      uint64
	chromeKey      string
	chromeStyleKey string
	chromeShellKey baseKey
	chromeImg      *image.RGBA
	chromeTexW     int
	chromeTexH     int
	chromeZones    []zone
	chromePortal   image.Rectangle
	chromeTop      int

	// Shared lazy viewport-first row strip state (t1, used by Settings & Drawer)
	stripGen       uint64
	stripKey       [32]byte
	stripImg       *image.RGBA
	stripTexW      int
	stripTexH      int
	stripTotalH    int
	stripRowTops   []int
	stripRowH      []int
	stripPaintedLo int
	stripPaintedHi int
	stripZones     []zone
	stripMax       int
	stripTop       int

	lastScrollKey  [32]byte
	lastScrollFrom float64
	lastScrollTo   int
	lastScrollDur  float64
	lastScrollAt   time.Time

	// Cached GPU weather state
	weatherGen       uint64
	weatherFx        skyFx
	weatherW         int
	weatherH         int
	weatherItems     [][12]float32
	weatherItemsOK   bool
	weatherBaseOK    bool
	weatherCanvasSeq uint64
	weatherTop       int

	forecastKey       weatherCacheKey
	forecastMeta      forecastMetaKey
	forecastDays      forecastDays
	forecastBaseOK    bool
	forecastCanvasSeq uint64

	turn     gpuTurnState
	dash     gpuDashState
	clock    gpuClockState
	picker   gpuPickerState
	library  gpuLibraryState
	volume   gpuVolumeState
	media    gpuMediaState
	controls gpuControlsState
	cam      gpuCameraState
	ytapp    gpuYTAppState
	overlay  gpuOverlayState
	prof     gpuProfState
}

func (g *gpuUIState) markCanvasFresh(gen, seq uint64, slideOK bool) {
	if gen == 0 || seq == 0 {
		g.clearCanvasFresh()
		return
	}
	g.canvasKind = canvasKindPage
	g.canvasFreshGen = gen
	g.canvasFreshSeq = seq
	g.canvasFreshSec = time.Now().Unix()
	g.canvasSlideOK = slideOK
	g.invalidateOverlay()
}

func (g *gpuUIState) markCanvasOverlay(gen, seq uint64) {
	if gen == 0 || seq == 0 {
		g.clearCanvasFresh()
		return
	}
	g.canvasKind = canvasKindOverlay
	g.canvasFreshGen = gen
	g.canvasFreshSeq = seq
	g.canvasFreshSec = 0
	g.canvasSlideOK = false
}

func (g *gpuUIState) clearCanvasFresh() {
	g.canvasKind = canvasKindNone
	g.canvasFreshGen = 0
	g.canvasFreshSeq = 0
	g.canvasFreshSec = 0
	g.canvasSlideOK = false
}

func (g *gpuUIState) isCanvasFresh(gen, seq uint64) bool {
	return gen != 0 && seq != 0 && g.canvasKind == canvasKindPage && g.canvasFreshGen == gen && g.canvasFreshSeq == seq
}

func (g *gpuUIState) isCanvasSlideOK(gen, seq uint64) bool {
	return g.isCanvasFresh(gen, seq) && g.canvasSlideOK
}

// gpuSlideBackdropOK reports whether a CPU-presented canvas for s is a clean base page (not a
// drawer, sheet, camera, video, modal or overlay) that tryGPUDrawerSlideIn may safely dim and slide
// a newly opened drawer over.
func gpuSlideBackdropOK(s scene) bool {
	return !s.showDrawer && !s.showSheet && !s.showCamera && !s.showAlert && !s.showCalendar &&
		!s.showCast && !s.showDeck && !s.showRadar && !s.showWeather &&
		s.addonPage == nil && s.ytapp == nil && s.custom.name == "" && s.eq == nil && !gpuBaseBlocked(s)
}

func (g *gpuUIState) shouldSlideDrawer(s scene, gen, seq uint64, opening bool) bool {
	return opening && s.drawerScroll == 0 && !s.press.on && !s.headerShown() &&
		!gpuOverlayActive(s) && g.isCanvasSlideOK(gen, seq)
}

// claimSlot records that owner now holds GPU texture slot, invalidating any previous owner's
// cached generation so the displaced feature re-uploads on its next use.
func (g *gpuUIState) claimSlot(slot uint32, owner fxTexOwner) {
	if slot >= gpu.FXMaxTextures {
		return
	}
	if prev := g.texOwner[slot]; prev != owner && prev != fxOwnerNone {
		switch prev {
		case fxOwnerScroll:
			if slot == fxTexChrome {
				g.chromeGen = 0
				g.chromeTexW, g.chromeTexH = 0, 0
			} else if slot == fxTexList {
				g.stripGen = 0
				g.stripTexW, g.stripTexH = 0, 0
			}
		case fxOwnerSlide:
			if slot == fxTexChrome {
				g.drawerPanelGen = 0
			}
		case fxOwnerDrawerBG:
			if slot == fxTexOverlay {
				g.drawerBGGen = 0
			}
		case fxOwnerDash:
			switch slot {
			case fxTexChrome:
				g.dash.bgGen = 0
			case fxTexList:
				g.dash.stripGen = 0
			case fxTexOverlay:
				g.dash.ovGen = 0
			}
		case fxOwnerGlow:
			if slot == fxTexOverlay {
				g.clock.glowGen = 0
			}
		case fxOwnerFlip:
			if slot == fxTexList {
				g.clock.flipGen = 0
				g.clock.flipActive = false
			}
		case fxOwnerPicker:
			if slot == fxTexChrome {
				g.picker.chromeGen = 0
			} else if slot == fxTexList {
				g.picker.stripGen = 0
				g.picker.stripTexW, g.picker.stripTexH = 0, 0
			}
		case fxOwnerLibrary:
			if slot == fxTexChrome {
				g.library.chromeGen = 0
			} else if slot == fxTexList {
				g.library.stripGen = 0
			}
		case fxOwnerVolume:
			if slot == fxTexOverlay {
				g.volume.gen = 0
			}
		case fxOwnerMedia:
			g.media.slideGen = 0
			g.media.radarGen = 0
		case fxOwnerControls:
			if slot == fxTexChrome {
				g.controls.gen = 0
			}
		case fxOwnerTurnVis:
			g.turn.visGen = 0
		case fxOwnerCamera:
			g.cam.gen = 0
		case fxOwnerYTApp:
			g.invalidateYTAppSlot(slot)
		}
	}
	g.texOwner[slot] = owner
}

// releaseOwned releases GPU texture slot only if owner currently holds it, preventing one feature's
// teardown from wiping a shared slot now used by another feature (e.g. Glow vs Dashboard on t2).
func (g *gpuUIState) releaseOwned(dev interface{ ReleaseFXTexture(uint32) }, slot uint32, owner fxTexOwner) {
	if dev == nil || slot >= gpu.FXMaxTextures || g.texOwner[slot] != owner {
		return
	}
	dev.ReleaseFXTexture(slot)
	g.texOwner[slot] = fxOwnerNone
}

func (g *gpuUIState) resetScroll(dev interface{ ReleaseFXTexture(uint32) }) {
	g.drawerCanvasSeq = 0
	g.drawerCanvasGen = 0
	g.drawerSlideStart = time.Time{}
	if g.chromeImg == nil && g.stripImg == nil && g.drawerPanelImg == nil && g.drawerBGImg == nil &&
		g.texOwner[fxTexChrome] != fxOwnerScroll && g.texOwner[fxTexChrome] != fxOwnerSlide &&
		g.texOwner[fxTexList] != fxOwnerScroll && g.texOwner[fxTexOverlay] != fxOwnerDrawerBG {
		return
	}
	g.chromeImg = nil
	g.chromeKey = ""
	g.chromeStyleKey = ""
	g.chromeGen = 0
	g.chromeTexW, g.chromeTexH = 0, 0
	g.stripImg = nil
	g.stripKey = [32]byte{}
	g.stripGen = 0
	g.stripTexW, g.stripTexH = 0, 0
	g.stripPaintedLo, g.stripPaintedHi = 0, 0
	g.lastScrollKey = [32]byte{}
	g.drawerPanelImg = nil
	g.drawerPanelGen = 0
	g.drawerBGImg = nil
	g.drawerBGGen = 0
	g.drawerBGUnderGen = 0
	if dev != nil {
		g.releaseOwned(dev, fxTexChrome, fxOwnerScroll)
		g.releaseOwned(dev, fxTexChrome, fxOwnerSlide)
		g.releaseOwned(dev, fxTexList, fxOwnerScroll)
		g.releaseOwned(dev, fxTexOverlay, fxOwnerDrawerBG)
	}
}

func (g *gpuUIState) resetForGen(dev any, gen uint64) {
	if g.progGen == gen {
		return
	}
	if rel, ok := dev.(interface{ ReleaseFXTexture(uint32) }); ok && rel != nil {
		for slot := uint32(0); slot < gpu.FXMaxTextures; slot++ {
			if g.texOwner[slot] != fxOwnerNone {
				rel.ReleaseFXTexture(slot)
			}
		}
	}
	g.scrollOK, g.weatherOK = false, false
	g.cueOK, g.dashOK, g.glowOK, g.flipOK, g.slideOK = false, false, false, false, false
	g.volOK, g.xfadeOK, g.dialOK, g.turnVisOK, g.camOK, g.faceOK, g.overlayOK = false, false, false, false, false, false, false
	g.cueTried, g.dashTried, g.glowTried, g.flipTried, g.slideTried = 0, 0, 0, 0, 0
	g.volTried, g.xfadeTried, g.dialTried, g.turnVisTried, g.camTried, g.faceTried, g.overlayTried = 0, 0, 0, 0, 0, 0, 0
	g.chromeGen, g.stripGen, g.weatherGen = 0, 0, 0
	g.chromeTexW, g.chromeTexH, g.stripTexW, g.stripTexH = 0, 0, 0, 0
	g.drawerPanelGen, g.drawerBGGen, g.drawerCanvasGen, g.drawerCanvasSeq = 0, 0, 0, 0
	g.weatherItemsOK, g.weatherBaseOK, g.forecastBaseOK = false, false, false
	g.turn.reset()
	g.turn.rbBaseOK = false
	g.turn.visGen = 0
	g.dash.bgGen, g.dash.stripGen, g.dash.ovGen = 0, 0, 0
	g.clock.glowGen, g.clock.flipGen, g.clock.flipActive = 0, 0, false
	g.picker.chromeGen, g.picker.stripGen, g.picker.stripTexW, g.picker.stripTexH = 0, 0, 0, 0
	g.library.chromeGen, g.library.stripGen = 0, 0
	g.volume.gen = 0
	g.media.slideGen, g.media.saverGen, g.media.saverBaseOK, g.media.radarGen = 0, 0, false, 0
	g.controls.gen = 0
	g.cam.gen = 0
	g.texOwner = [gpu.FXMaxTextures]fxTexOwner{}
	g.clearCanvasFresh()
	g.invalidateOverlay()
}

func gpuMaxTexLimit(dev any, capH int) int {
	if capper, ok := dev.(interface{ GPUCaps() gpu.Caps }); ok {
		if mx := int(capper.GPUCaps().MaxTexSize); mx > 0 && mx < capH {
			return mx
		}
	}
	return capH
}

func (g *gpuUIState) ensurePrograms(dev interface {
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
			slog.Warn("gpu ui: GPU lacks fragment highp float; staying on CPU")
			g.disabled = gen
			return 0
		}
	}
	g.resetForGen(dev, gen)

	if err := dev.SetFXProgram(fxProgScroll, gpu.FXPresent, fxScrollShader); err != nil {
		slog.Warn("gpu ui: scroll shader failed; using CPU", "err", err)
	} else {
		g.scrollOK = true
	}
	if err := dev.SetFXProgram(fxProgPassthrough, gpu.FXPresent, fxPassthroughShader); err != nil {
		slog.Warn("gpu ui: passthrough shader failed; using CPU", "err", err)
	} else if err := dev.SetFXProgram(fxProgWeatherItems, gpu.FXItems, fxWeatherItemsShader); err != nil {
		slog.Warn("gpu ui: weather shader failed; using CPU", "err", err)
	} else {
		g.weatherOK = true
	}
	if !g.scrollOK && !g.weatherOK {
		g.disabled = gen
		return 0
	}
	g.progGen = gen
	return gen
}

func (g *gpuUIState) ensureCueProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.cueTried == gen {
		if g.cueOK {
			return gen
		}
		return 0
	}
	g.cueTried = gen
	if err := dev.SetFXProgram(fxProgCue, gpu.FXPresent, fxCueShader); err != nil {
		slog.Warn("gpu ui: cue shader failed; using CPU", "err", err)
		return 0
	}
	g.cueOK = true
	return gen
}

func (g *gpuUIState) ensureDashProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.dashTried == gen {
		if g.dashOK {
			return gen
		}
		return 0
	}
	g.dashTried = gen
	if err := dev.SetFXProgram(fxProgDash, gpu.FXPresent, fxDashShader); err != nil {
		slog.Warn("gpu ui: dashboard shader failed; using CPU", "err", err)
		return 0
	}
	g.dashOK = true
	return gen
}

func (g *gpuUIState) ensureGlowProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.glowTried == gen {
		if g.glowOK {
			return gen
		}
		return 0
	}
	g.glowTried = gen
	if err := dev.SetFXProgram(fxProgGlow, gpu.FXPresent, fxGlowShader); err != nil {
		slog.Warn("gpu ui: glow shader failed; using CPU", "err", err)
		return 0
	}
	g.glowOK = true
	return gen
}

func (g *gpuUIState) ensureFlipProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.flipTried == gen {
		if g.flipOK {
			return gen
		}
		return 0
	}
	g.flipTried = gen
	if err := dev.SetFXProgram(fxProgFlip, gpu.FXPresent, fxFlipShader); err != nil {
		slog.Warn("gpu ui: flip shader failed; using CPU", "err", err)
		return 0
	}
	g.flipOK = true
	return gen
}

func (g *gpuUIState) ensureDrawerSlideProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.slideTried == gen {
		if g.slideOK {
			return gen
		}
		return 0
	}
	g.slideTried = gen
	if err := dev.SetFXProgram(fxProgDrawerSlide, gpu.FXPresent, fxDrawerSlideShader); err != nil {
		slog.Warn("gpu ui: drawer slide shader failed; using CPU", "err", err)
		return 0
	}
	g.slideOK = true
	return gen
}

func (g *gpuUIState) ensureVolumeProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.volTried == gen {
		if g.volOK {
			return gen
		}
		return 0
	}
	g.volTried = gen
	if err := dev.SetFXProgram(fxProgVolume, gpu.FXPresent, fxVolumeShader); err != nil {
		slog.Warn("gpu ui: volume shader failed; using CPU", "err", err)
		return 0
	}
	g.volOK = true
	return gen
}

func (g *gpuUIState) ensureCrossfadeProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.xfadeTried == gen {
		if g.xfadeOK {
			return gen
		}
		return 0
	}
	g.xfadeTried = gen
	if err := dev.SetFXProgram(fxProgCrossfade, gpu.FXPresent, fxCrossfadeShader); err != nil {
		slog.Warn("gpu ui: crossfade shader failed; using CPU", "err", err)
		return 0
	}
	g.xfadeOK = true
	return gen
}

func (g *gpuUIState) ensureSheetDialProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.dialTried == gen {
		if g.dialOK {
			return gen
		}
		return 0
	}
	g.dialTried = gen
	if err := dev.SetFXProgram(fxProgSheetDial, gpu.FXPresent, fxSheetDialShader); err != nil {
		slog.Warn("gpu ui: sheet dial shader failed; using CPU", "err", err)
		return 0
	}
	g.dialOK = true
	return gen
}

func (g *gpuUIState) ensureTurnVisProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.turnVisTried == gen {
		if g.turnVisOK {
			return gen
		}
		return 0
	}
	g.turnVisTried = gen
	if err := dev.SetFXProgram(fxProgTurnVis, gpu.FXPresent, fxTurnVisShader); err != nil {
		slog.Warn("gpu ui: turn visualizer shader failed; using CPU", "err", err)
		return 0
	}
	g.turnVisOK = true
	return gen
}

func (g *gpuUIState) ensureCameraProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.camTried == gen {
		if g.camOK {
			return gen
		}
		return 0
	}
	g.camTried = gen
	if err := dev.SetFXProgram(fxProgCamera, gpu.FXPresent, fxCameraShader); err != nil {
		slog.Warn("gpu ui: camera shader failed; using CPU", "err", err)
		return 0
	}
	g.camOK = true
	return gen
}

func (g *gpuUIState) ensureFaceProgram(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.faceTried == gen {
		if g.faceOK {
			return gen
		}
		return 0
	}
	g.faceTried = gen
	if err := dev.SetFXProgram(fxProgFace, gpu.FXPresent, fxFaceShader); err != nil {
		slog.Warn("gpu ui: face shader failed; using CPU", "err", err)
		return 0
	}
	g.faceOK = true
	return gen
}

// prewarmStep compiles one FX shader group per calm idle frame after splash so the first scroll,
// drawer slide-in, voice turn, volume change or dashboard open never hits a cold Panfrost compile hitch.
func (g *gpuUIState) prewarmStep(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) {
	if dev == nil {
		return
	}
	gen := dev.GPUFXGen()
	if gen == 0 || gen == g.disabled {
		return
	}
	if g.prewarmGen != gen {
		g.prewarmGen = gen
		g.prewarmIdx = 0
	}
	switch g.prewarmIdx {
	case 0:
		g.ensurePrograms(dev)
	case 1:
		g.ensureDrawerSlideProgram(dev)
	case 2:
		g.ensureCueProgram(dev)
	case 3:
		g.ensureDashProgram(dev)
	case 4:
		g.ensureGlowProgram(dev)
	case 5:
		g.ensureFlipProgram(dev)
	case 6:
		g.ensureVolumeProgram(dev)
	case 7:
		g.ensureCrossfadeProgram(dev)
	case 8:
		g.ensureSheetDialProgram(dev)
	case 9:
		g.ensureTurnVisProgram(dev)
	case 10:
		g.ensureCameraProgram(dev)
	case 11:
		g.ensureFaceProgram(dev)
	case 12:
		g.ensureOverlayProgram(dev)
	default:
		return
	}
	g.prewarmIdx++
}

func gpuBaseBlocked(s scene) bool {
	return gpuTakeoverBlocked(s) || gpuOverlayActive(s) || s.ytapp != nil
}

// clearGPUOverlays clears transient hit boxes normally reset at the start of renderer.draw, so a
// GPU early return cannot leave stale seek bars, pop-up cards, voice captions or portal pills live.
// Pass clearAlerts=false on clock faces (e.g. Glow) that render the weather-alert badge themselves.
func (r *renderer) clearGPUOverlays(portalPill image.Rectangle, clearAlerts bool) {
	r.clearGPUOverlaysEx(portalPill, clearAlerts, false)
}

func (r *renderer) clearGPUOverlaysEx(portalPill image.Rectangle, clearAlerts, ytappActive bool) {
	r.seekBars.begin()
	r.seekBars.publish()
	r.callBarNext, r.hangNext = image.Rectangle{}, image.Rectangle{}
	r.publishCallBar()
	r.skipDrawn, r.skipDrawnOffer = image.Rectangle{}, skipOffer{}
	r.publishSkip(scene{})
	r.setCaptionsAt(image.Rectangle{})
	r.setPopupAt(image.Rectangle{})
	r.setPortalPill(portalPill)
	r.ytappDrawn.Store(ytappActive)
	if clearAlerts {
		r.clearAlertTaps()
	}
}

// tryGPUUI accelerates Settings/Drawer scrolling, Drawer 60 fps slide-in, Drawn Dashboard
// scrolling, Glow clock, Cue voice-turn light and Forecast weather animations on the GPU using
// OP_FX_*. Returns (nextWait, true) when handled; false falls back cleanly to CPU.
func (d *Display) tryGPUUI(s scene, now time.Time) (time.Duration, bool) {
	// Track drawer open transitions before every early return (including shots and blockers) so a
	// drawer opened while blocked never replays a slide-in over itself when the blocker clears.
	openingDrawer := s.showDrawer && !d.gpuUI.drawerWasOpen
	d.gpuUI.drawerWasOpen = s.showDrawer

	if d.dev == nil || d.r == nil || len(d.shots) > 0 {
		return 0, false
	}
	if next, ok := d.tryGPUVolume(s, now); ok {
		d.gpuUI.prof.lastPath = "volume"
		return next, true
	}
	if next, ok := d.tryGPUCueFX(s, now, true); ok {
		d.gpuUI.prof.lastPath = "cue"
		return next, true
	}
	if next, ok := d.tryGPURainbowSettled(s, now); ok {
		d.gpuUI.prof.lastPath = "rainbow"
		return next, true
	}
	if next, ok := d.tryGPUFaceTurn(s, now); ok {
		d.gpuUI.prof.lastPath = "face_turn"
		return next, true
	}
	if next, ok := d.tryGPUTurnVis(s, now); ok {
		d.gpuUI.prof.lastPath = "turn_vis"
		return next, true
	}
	if !s.showSheet && !s.showDrawer {
		d.gpuUI.resetScroll(d.dev)
		d.gpuUI.resetPicker(d.dev)
		if next, ok := d.tryGPUYTApp(s, now); ok {
			d.gpuUI.prof.lastPath = "ytapp"
			return next, true
		}
		if next, ok := d.tryGPUCamera(s, now); ok {
			d.gpuUI.prof.lastPath = "camera"
			return next, true
		}
		if next, ok := d.tryGPULibraryScroll(s, now); ok {
			d.gpuUI.prof.lastPath = "library"
			return next, true
		}
		if next, ok := d.tryGPUControls(s, now); ok {
			d.gpuUI.prof.lastPath = "controls"
			return next, true
		}
		if next, ok := d.tryGPUDashboard(s, now); ok {
			d.gpuUI.prof.lastPath = "dash"
			return next, true
		}
		if next, ok := d.tryGPUGlowClock(s, now); ok {
			d.gpuUI.prof.lastPath = "glow"
			return next, true
		}
		if next, ok := d.tryGPUSlideshowCrossfade(s, now); ok {
			d.gpuUI.prof.lastPath = "slide_xfade"
			return next, true
		}
		if next, ok := d.tryGPUScreensaverWeatherFX(s, now); ok {
			d.gpuUI.prof.lastPath = "saver_wx"
			return next, true
		}
		if next, ok := d.tryGPURadarFX(s, now); ok {
			d.gpuUI.prof.lastPath = "radar"
			return next, true
		}
		d.gpuUI.resetMedia(d.dev)
		if s.showWeather && s.sky.falls() && !s.press.on && !gpuBaseBlocked(s) && !s.showCamera && !s.showAlert &&
			!s.showCalendar && s.addonPage == nil && s.custom.name == "" && !s.showCast && !s.showDeck && !s.showRadar {
			if next, ok := d.tryGPUWeatherForecast(s, now); ok {
				d.gpuUI.prof.lastPath = "wx_forecast"
				return next, true
			}
		}
		d.gpuUI.forecastBaseOK = false
		return 0, false
	}
	d.gpuUI.forecastBaseOK = false
	d.gpuUI.resetYTApp(d.dev)
	d.gpuUI.resetDash(d.dev)
	d.gpuUI.resetLibrary(d.dev)
	d.gpuUI.resetControls(d.dev)
	d.gpuUI.resetCamera(d.dev)
	d.gpuUI.resetMedia(d.dev)
	d.releaseGlow(d.dev)
	d.releaseFlip(d.dev)
	if gpuTakeoverBlocked(s) || s.ytapp != nil {
		return 0, false
	}
	gen := d.gpuUI.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuUI.scrollOK {
		return 0, false
	}
	if s.showSheet {
		if s.sheet.picker != "" {
			if next, ok := d.tryGPUPicker(s, now, gen, true); ok {
				d.gpuUI.prof.lastPath = "sheet_picker"
				return next, true
			}
			return 0, false
		}
		d.gpuUI.resetPicker(d.dev)
		if next, ok := d.tryGPUSettingsScroll(s, now, gen); ok {
			d.gpuUI.prof.lastPath = "settings"
			return next, true
		}
		return 0, false
	}
	if s.showDrawer {
		if s.showCamera || s.showAlert || s.showCalendar || s.addonPage != nil ||
			s.custom.name != "" || s.showCast || s.showDeck || s.showRadar || s.showWeather || s.eq != nil {
			d.gpuUI.resetPicker(d.dev)
			return 0, false
		}
		if s.drawerPick != "" {
			if next, ok := d.tryGPUPicker(s, now, gen, false); ok {
				d.gpuUI.prof.lastPath = "drawer_picker"
				return next, true
			}
			return 0, false
		}
		d.gpuUI.resetPicker(d.dev)
		if next, ok := d.tryGPUDrawerUnified(s, now, openingDrawer); ok {
			d.gpuUI.prof.lastPath = "drawer"
			return next, true
		}
	}
	return 0, false
}

func copyRectRows(dst, src *image.RGBA, x0, x1, y0, y1 int) {
	if dst == nil || src == nil {
		return
	}
	x0 = max(x0, dst.Rect.Min.X, src.Rect.Min.X)
	x1 = min(x1, dst.Rect.Max.X, src.Rect.Max.X)
	y0 = max(y0, dst.Rect.Min.Y, src.Rect.Min.Y)
	y1 = min(y1, dst.Rect.Max.Y, src.Rect.Max.Y)
	if x0 >= x1 || y0 >= y1 {
		return
	}
	rowBytes := (x1 - x0) * 4
	for y := y0; y < y1; y++ {
		doff := dst.PixOffset(x0, y)
		soff := src.PixOffset(x0, y)
		copy(dst.Pix[doff:doff+rowBytes], src.Pix[soff:soff+rowBytes])
	}
}

func clearStripRows(img *image.RGBA, y0, y1 int) {
	if img == nil {
		return
	}
	y0 = max(y0, img.Rect.Min.Y)
	y1 = min(y1, img.Rect.Max.Y)
	if y0 >= y1 {
		return
	}
	start := (y0 - img.Rect.Min.Y) * img.Stride
	end := (y1 - img.Rect.Min.Y) * img.Stride
	clear(img.Pix[start:end])
}

func brightestRGBARows(img *image.RGBA, y0, y1 int) int {
	if img == nil {
		return 255
	}
	y0 = max(y0, img.Rect.Min.Y)
	y1 = min(y1, img.Rect.Max.Y)
	if y0 >= y1 {
		return 0
	}
	start := (y0 - img.Rect.Min.Y) * img.Stride
	end := (y1 - img.Rect.Min.Y) * img.Stride
	pix := img.Pix[start:end]
	var top byte
	for i := 0; i+2 < len(pix); i += 4 {
		if pix[i] > top {
			top = pix[i]
		}
		if pix[i+1] > top {
			top = pix[i+1]
		}
		if pix[i+2] > top {
			top = pix[i+2]
		}
		if top == 255 {
			return 255
		}
	}
	return int(top)
}

func stripBucketHLimit(totalH, prevH, maxH int) int {
	if maxH <= 0 {
		maxH = fxScrollMaxStripH
	}
	need := max(totalH+2, 64)
	if need > maxH {
		need = maxH
	}
	if prevH >= need && prevH <= maxH {
		return prevH
	}
	bucket := ((need + 511) / 512) * 512
	if bucket > maxH {
		bucket = maxH
	}
	return bucket
}

func stripBucketH(totalH, prevH int) int {
	return stripBucketHLimit(totalH, prevH, fxScrollMaxStripH)
}

func (r *renderer) drawDrawerTabsInto(panel image.Rectangle, seg image.Rectangle, ids []int, activeTab int) {
	fc := r.faces()
	segRad := r.sf(23)
	r.roundFill(seg, segRad, surface(1), surface(1))
	r.roundStroke(seg, segRad, r.sf(1), ember)
	half := seg.Dx() / len(ids)
	inset, tabRad := r.s(4), r.sf(19)
	for i, id := range ids {
		name := tabLabel(id)
		b := image.Rect(seg.Min.X+i*half+inset, seg.Min.Y+inset, seg.Min.X+(i+1)*half-inset, seg.Max.Y-inset)
		fg, face := lerp(dim, cream, 0.3), fc.nav
		if id == activeTab {
			r.roundShadow(b, tabRad, r.sf(8), r.s(3), shadowAlpha()*0.8)
			r.roundFill(b, tabRad, shift(amber, 14), shift(amber, -14))
			r.roundHighlight(b, tabRad)
			fg, face = onAccent(), fc.navBold
		}
		r.text(face, name, b.Min.X+(b.Dx()-r.width(face, name))/2, b.Min.Y+b.Dy()/2+r.s(9), fg)
	}
}

// tryGPUDrawerUnified handles the entire GPU Drawer lifecycle: snappy 100 ms 60 fps slide-in over
// canvas_tex, immediate post-slide scrolling and tab switching without a CPU underDrawer stall,
// cached panel shell with 64 px partial tab-strip uploads, and lazy viewport-first row rendering
// across scrollable, short, and empty-note tabs.
func (d *Display) tryGPUDrawerUnified(s scene, now time.Time, openingDrawer bool) (time.Duration, bool) {
	gen := d.gpuUI.ensureDrawerSlideProgram(d.dev)
	if gen == 0 {
		return 0, false
	}
	r := d.r
	r.useFont()
	rows, note := drawerRows(s)
	if len(rows) == 0 && note == "" {
		return 0, false
	}
	panel := image.Rect(r.w-r.cardIn()-r.drawerW(), r.cardIn(), r.w-r.cardIn(), r.h-r.cardIn())
	list := image.Rect(panel.Min.X, panel.Min.Y+r.headerH(), panel.Max.X, panel.Max.Y-r.s(8))
	if len(rows) > 0 {
		if totalH := r.rowsHeight(panel, rows); totalH > gpuMaxTexLimit(d.dev, fxScrollMaxStripH) {
			return 0, false
		}
	}

	if d.gpuUI.drawerLastTab != s.drawerTab {
		d.gpuUI.drawerLastTab = s.drawerTab
		d.gpuUI.drawerLastTabAt = now
	}

	// Choose backdrop: prefer the clean canvas_tex captured on open (zero behind-drawer CPU redraw
	// for slide-in AND initial interaction), falling back seamlessly to t2 (r.under.pix) once it
	// expires, when Mode B needs canvas_tex for overlays/header, or when opened over a non-canvas
	// screen (GPU Glow / GPU Dashboard / camera).
	modeBHeader := s.headerShown()
	modeBWanted := gpuOverlayActive(s) || modeBHeader
	ukey := underKey(s, r.dst.Rect)
	var useCanvasBG float32
	var slideDist, slideDur, slideRem float32
	bgTop := 224
	reads := uint32((1 << fxTexChrome) | (1 << fxTexList))

	if modeBWanted {
		d.gpuUI.drawerCanvasSeq = 0
		d.gpuUI.drawerSlideStart = time.Time{}
	} else if openingDrawer {
		if d.gpuUI.shouldSlideDrawer(s, gen, d.dev.CanvasSeq(), true) {
			d.gpuUI.drawerCanvasGen = gen
			d.gpuUI.drawerCanvasSeq = d.dev.CanvasSeq()
			d.gpuUI.drawerCanvasUK = ukey
			d.gpuUI.drawerCanvasAt = now
			d.gpuUI.drawerCanvasMin = s.now.Truncate(time.Minute)
			d.gpuUI.drawerSlideStart = now
			d.gpuUI.drawerSlideFull = float64(r.w - panel.Min.X)
			d.gpuUI.clearCanvasFresh()
			useCanvasBG = 1
			slideDist = float32(r.w - panel.Min.X)
			slideDur = float32(fxDrawerSlideMs) / 1000.0
			slideRem = slideDur
		} else {
			d.gpuUI.drawerCanvasSeq = 0
			d.gpuUI.drawerSlideStart = time.Time{}
		}
	}
	if useCanvasBG == 0 {
		if !modeBWanted && d.gpuUI.drawerCanvasGen == gen && d.gpuUI.drawerCanvasSeq != 0 &&
			d.dev.CanvasSeq() == d.gpuUI.drawerCanvasSeq && d.gpuUI.drawerCanvasUK == ukey &&
			!now.Before(d.gpuUI.drawerCanvasAt) && now.Sub(d.gpuUI.drawerCanvasAt) < 5*time.Second &&
			s.now.Truncate(time.Minute) == d.gpuUI.drawerCanvasMin {
			useCanvasBG = 1
			// If a wake (e.g. PokeGroup/Prewarm) arrived mid-slide, continue smoothly from the
			// exact elapsed offset so neither position nor backdrop dimming jumps or snaps.
			if !d.gpuUI.drawerSlideStart.IsZero() {
				fullDur := float64(fxDrawerSlideMs) / 1000.0
				elapsed := now.Sub(d.gpuUI.drawerSlideStart).Seconds()
				if elapsed >= 0 && elapsed < fullDur-0.012 {
					useCanvasBG = 1 + float32(elapsed)
					slideDist = float32(d.gpuUI.drawerSlideFull)
					slideDur = float32(fullDur)
					slideRem = float32(fullDur - elapsed)
				} else {
					d.gpuUI.drawerSlideStart = time.Time{}
				}
			}
		} else {
			d.gpuUI.drawerCanvasSeq = 0
			d.gpuUI.drawerSlideStart = time.Time{}
			underWindow := underFor
			interacting := s.press.on ||
				(!d.gpuUI.lastScrollAt.IsZero() && now.Sub(d.gpuUI.lastScrollAt) < 1500*time.Millisecond) ||
				(!d.gpuUI.drawerLastTabAt.IsZero() && now.Sub(d.gpuUI.drawerLastTabAt) < 1500*time.Millisecond)
			if interacting {
				underWindow = 5 * time.Second
			}
			if r.under.gen == 0 || r.under.key != ukey || len(r.under.pix) != len(r.dst.Pix) ||
				now.Before(r.under.at) || now.Sub(r.under.at) >= underWindow {
				return 0, false
			}
			if d.gpuUI.drawerBGGen != gen || d.gpuUI.drawerBGUnderGen != r.under.gen ||
				d.gpuUI.texOwner[fxTexOverlay] != fxOwnerDrawerBG || d.gpuUI.drawerBGImg == nil ||
				d.gpuUI.drawerBGImg.Rect != r.dst.Rect {
				if d.gpuUI.drawerBGImg == nil || d.gpuUI.drawerBGImg.Rect != r.dst.Rect {
					d.gpuUI.drawerBGImg = image.NewRGBA(r.dst.Rect)
				}
				copy(d.gpuUI.drawerBGImg.Pix, r.under.pix)
				d.gpuUI.drawerBGTop = brightestRGBAFast(d.gpuUI.drawerBGImg)
				if err := d.dev.SetFXTexture(fxTexOverlay, d.gpuUI.drawerBGImg, false, 0, 0); err != nil {
					slog.Warn("gpu ui: drawer backdrop upload failed", "err", err)
					return 0, false
				}
				d.gpuUI.claimSlot(fxTexOverlay, fxOwnerDrawerBG)
				d.gpuUI.drawerBGGen = gen
				d.gpuUI.drawerBGUnderGen = r.under.gen
			}
			bgTop = d.gpuUI.drawerBGTop
			reads |= 1 << fxTexOverlay
		}
	}

	// Build or incrementally update premultiplied drawer panel chrome in t0.
	sk := skin()
	fk := r.faceKey()
	pack := skinPackOf(sk)
	ids := shownTabIDs()
	var tabsMask uint8
	for _, id := range ids {
		tabsMask |= 1 << uint(id)
	}
	styleKey := fmt.Sprintf("drawer|%v|%v|%v|%v|%v|%v|%dx%d|%v|%s|%s|%p",
		walnut, amber, cream, dim, ember, dark(), r.w, r.h, fk, screenLang(), sk, pack)
	shellKey := fmt.Sprintf("%s|%d", styleKey, tabsMask)

	pad := r.s(36)
	panelRect := image.Rect(max(panel.Min.X-pad, 0), 0, r.w, r.h)
	ipad := r.s(22)
	seg := image.Rect(panel.Min.X+ipad, panel.Min.Y+r.s(18), panel.Min.X+ipad+r.drawerSeg(), panel.Min.Y+r.s(64))

	panelHot := d.gpuUI.drawerPanelGen == gen && d.gpuUI.drawerPanelShellKey == shellKey &&
		d.gpuUI.texOwner[fxTexChrome] == fxOwnerSlide && d.gpuUI.drawerPanelImg != nil &&
		d.gpuUI.drawerPanelImg.Rect == panelRect && d.gpuUI.drawerPanelShell != nil &&
		d.gpuUI.drawerPanelShell.Rect == panelRect

	if panelHot {
		if d.gpuUI.drawerPanelTab != s.drawerTab {
			// Fast tab switch: restore only the ~64 px tab strip rows from cached shell, redraw
			// tabs, and partial-upload only that narrow band (~190 KB) into t0.
			tabY0 := max(seg.Min.Y-r.s(12), panelRect.Min.Y)
			tabY1 := min(seg.Max.Y+r.s(14), panelRect.Max.Y)
			copyRectRows(d.gpuUI.drawerPanelImg, d.gpuUI.drawerPanelShell, panelRect.Min.X, panelRect.Max.X, tabY0, tabY1)
			origDst := r.dst
			origPress := r.press
			r.dst = d.gpuUI.drawerPanelImg
			r.press.on = false
			r.drawDrawerTabsInto(panel, seg, ids, s.drawerTab)
			r.dst = origDst
			r.press = origPress

			if err := d.dev.SetFXTexture(fxTexChrome, d.gpuUI.drawerPanelImg, false, tabY0, tabY1); err != nil {
				slog.Warn("gpu ui: drawer tab partial upload failed", "err", err)
				return 0, false
			}
			d.gpuUI.drawerPanelTab = s.drawerTab
			d.gpuUI.drawerPanelTop = max(d.gpuUI.drawerPanelTop, brightestRGBARows(d.gpuUI.drawerPanelImg, tabY0, tabY1))
		}
	} else {
		// Rebuild cached panel shell only when theme/skin/size/tabs actually changed (survives close).
		if d.gpuUI.drawerPanelShellKey != shellKey || d.gpuUI.drawerPanelShell == nil || d.gpuUI.drawerPanelShell.Rect != panelRect {
			if d.gpuUI.drawerPanelShell == nil || d.gpuUI.drawerPanelShell.Rect != panelRect {
				d.gpuUI.drawerPanelShell = image.NewRGBA(panelRect)
			}
			clear(d.gpuUI.drawerPanelShell.Pix)
			origDst := r.dst
			origPress := r.press
			r.dst = d.gpuUI.drawerPanelShell
			r.press.on = false
			r.marked = false
			r.pending = r.pending[:0]

			r.addZone(zone{r: image.Rect(0, 0, panel.Min.X-r.s(4), r.h), kind: zoneDone})
			half := seg.Dx() / len(ids)
			for i, id := range ids {
				r.addZone(zone{r: image.Rect(seg.Min.X+i*half, seg.Min.Y-r.s(8), seg.Min.X+(i+1)*half, seg.Max.Y+r.s(8)), kind: zoneTab, opt: id})
			}
			side := r.s(46)
			c := image.Rect(panel.Max.X-ipad-side, seg.Min.Y, panel.Max.X-ipad, seg.Max.Y)
			r.addZone(zone{r: c.Inset(-r.s(10)), kind: zoneDone})

			crad := r.cardRadius(panel, r.cardRad())
			r.roundShadow(panel, crad, r.sf(26), r.s(8), shadowAlpha()*1.2)
			r.cardTwo(panel, r.cardRad(), surface(3), surface(2))
			r.roundHighlight(panel, crad)
			segRad := r.sf(23)
			r.roundShadow(c, segRad, r.sf(6), r.s(2), shadowAlpha()*0.5)
			r.roundFill(c, segRad, surface(7), surface(5))
			r.roundHighlight(c, segRad)
			cx, cy := float64(c.Min.X)+float64(c.Dx())/2, float64(c.Min.Y)+float64(c.Dy())/2
			arm, pen := r.sf(7), r.sf(26)/10
			r.aaLine(cx-arm, cy-arm, cx+arm, cy+arm, pen, cream)
			r.aaLine(cx-arm, cy+arm, cx+arm, cy-arm, pen, cream)
			r.rule(panel.Min.X+ipad, panel.Max.X-ipad, panel.Min.Y+r.headerH()-r.s(2), 1)

			d.gpuUI.drawerPanelZones = append(d.gpuUI.drawerPanelZones[:0], r.pending...)
			d.gpuUI.drawerPanelShellKey = shellKey
			r.dst = origDst
			r.press = origPress
		}
		if d.gpuUI.drawerPanelImg == nil || d.gpuUI.drawerPanelImg.Rect != panelRect {
			d.gpuUI.drawerPanelImg = image.NewRGBA(panelRect)
		}
		copy(d.gpuUI.drawerPanelImg.Pix, d.gpuUI.drawerPanelShell.Pix)
		origDst := r.dst
		origPress := r.press
		r.dst = d.gpuUI.drawerPanelImg
		r.press.on = false
		r.drawDrawerTabsInto(panel, seg, ids, s.drawerTab)
		d.gpuUI.drawerPanelTop = brightestRGBAFast(d.gpuUI.drawerPanelImg)
		r.dst = origDst
		r.press = origPress

		if err := d.dev.SetFXTexture(fxTexChrome, d.gpuUI.drawerPanelImg, false, 0, 0); err != nil {
			slog.Warn("gpu ui: drawer panel upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexChrome, fxOwnerSlide)
		d.gpuUI.drawerPanelGen = gen
		d.gpuUI.drawerPanelTab = s.drawerTab
	}

	// Prepare lazy viewport-first row strip in t1.
	skey, scroll, ok := d.prepareLazyStrip(gen, styleKey, panel, list, rows, note, s.drawerScroll, surface(2))
	if !ok {
		return 0, false
	}
	maxScroll := d.gpuUI.stripMax
	pressRect, pressAlpha, pressWake := d.publishScrollZones(d.gpuUI.drawerPanelZones, list, scroll, maxScroll, s.press, now, false)
	fromScroll, scrollDur, everyMs, untilMs := d.stepScrollEase(skey, scroll, now)

	if slideDist > 0 {
		everyMs = fxScrollStepMs
		untilMs = uint32(slideRem*1000) + fxScrollSlackMs
	}
	contentH := float32(max(d.gpuUI.stripTotalH, 1))
	thumbH := max(float32(list.Dy())*float32(list.Dy())/contentH, float32(r.sf(30)))
	thumbCol := lerp(dim, cream, 0.2)
	params := [][4]float32{
		{slideDist, float32(1 - underDim), slideDur, useCanvasBG},
		{float32(panelRect.Min.X), float32(panelRect.Min.Y), float32(panelRect.Max.X), float32(panelRect.Max.Y)},
		{float32(list.Min.X), float32(list.Min.Y), float32(list.Max.X), float32(list.Max.Y)},
		{float32(d.gpuUI.stripImg.Rect.Dx()), float32(d.gpuUI.stripImg.Rect.Dy()), float32(maxScroll), float32(r.s(26))},
		{float32(fromScroll), float32(scroll), scrollDur, contentH},
		{float32(list.Max.X - r.s(10)), float32(r.sk() * 4), thumbH, float32(r.s(4))},
		{float32(thumbCol.R) / 255, float32(thumbCol.G) / 255, float32(thumbCol.B) / 255, float32(r.sf(10))},
		{float32(pressRect.Min.X), float32(pressRect.Min.Y), float32(pressRect.Max.X), float32(pressRect.Max.Y)},
		{float32(cream.R) / 255, float32(cream.G) / 255, float32(cream.B) / 255, pressAlpha},
	}
	top := max(bgTop, d.gpuUI.drawerPanelTop, d.gpuUI.stripTop)
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
	}
	nextCap, ok := d.presentFXModeB(s, gen, fxProgDrawerSlide, params, reads, everyMs, untilMs, top, image.Rectangle{}, true, modeBHeader, false)
	if !ok {
		return 0, false
	}
	next := 500 * time.Millisecond
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	if slideDist > 0 {
		next = time.Duration(slideRem*1000+20) * time.Millisecond
	}
	if d.dev.LiftBusy() {
		next = min(next, fxLiftPace)
	}
	if pressWake > 0 && pressWake < next {
		next = pressWake
	}
	return next, true
}

func (d *Display) tryGPUSettingsScroll(s scene, now time.Time, gen uint64) (time.Duration, bool) {
	r := d.r
	r.useFont()
	sv := s.view()
	v := categoryCard(sv)
	if len(v.rows) == 0 && v.note == "" {
		return 0, false
	}
	card := r.nextCard(r.w, r.h)
	list := image.Rect(card.Min.X, card.Min.Y+r.headerH(), card.Max.X, card.Max.Y-r.s(8))
	if len(v.rows) > 0 {
		if totalH := r.rowsHeight(card, v.rows); totalH > gpuMaxTexLimit(d.dev, fxScrollMaxStripH) {
			return 0, false
		}
	}

	sk := skin()
	fk := r.faceKey()
	pack := skinPackOf(sk)
	styleKey := fmt.Sprintf("sheet|%v|%v|%v|%v|%v|%v|%dx%d|%v|%s|%s|%p|%v",
		walnut, amber, cream, dim, ember, dark(), r.w, r.h, fk, screenLang(), sk, pack, current().colors)
	chromeKey := fmt.Sprintf("%s|%d|%s|%s|%v|%v|%s|%v|%v",
		styleKey, sv.st.cat, v.title, v.blurb, v.actions, s.muted, s.linkDown, s.addonListening, s.unlitMute)
	shellKey := baseKey{g: walnut, a: amber, t: cream, d: dim, rl: ember, w: r.w, h: r.h, font: fk, lang: screenLang(), skin: sk, pack: pack}

	if d.gpuUI.chromeGen != gen || d.gpuUI.chromeKey != chromeKey || d.gpuUI.chromeImg == nil ||
		d.gpuUI.texOwner[fxTexChrome] != fxOwnerScroll {
		// Fast incremental category switch: when the Settings shell and target rail strip are
		// already cached and t0 holds Settings chrome at the same size, update only the left rail
		// and card header band and partial-upload (0..dirtyY1) instead of copying/uploading 4 MB.
		railStrip := r.railStrips[sv.st.cat]
		canPartial := d.gpuUI.chromeGen == gen && d.gpuUI.chromeStyleKey == styleKey &&
			d.gpuUI.chromeShellKey == shellKey && d.gpuUI.texOwner[fxTexChrome] == fxOwnerScroll &&
			d.gpuUI.chromeImg != nil && d.gpuUI.chromeImg.Rect == r.dst.Rect &&
			d.gpuUI.chromeTexW == r.dst.Rect.Dx() && d.gpuUI.chromeTexH == r.dst.Rect.Dy() &&
			r.shell != nil && r.shellKey == shellKey && r.railKey == shellKey && railStrip != nil

		if d.gpuUI.chromeImg == nil || d.gpuUI.chromeImg.Rect != r.dst.Rect {
			d.gpuUI.chromeImg = image.NewRGBA(r.dst.Rect)
			canPartial = false
		}
		origDst := r.dst
		origPress := r.press
		r.dst = d.gpuUI.chromeImg
		r.press.on = false
		r.marked = false
		r.pending = r.pending[:0]

		var dirtyY1 int
		if canPartial {
			hdrY1 := min(card.Min.Y+r.headerH()+r.s(4), r.h)
			navBottom := min(r.navTop()+int(categories)*(r.navH()+r.navGap())+r.s(28), r.h)
			dirtyY1 = max(hdrY1, navBottom)
			railX1 := railStrip.Rect.Max.X
			copyRectRows(d.gpuUI.chromeImg, railStrip, 0, railX1, 0, dirtyY1)
			copyRectRows(d.gpuUI.chromeImg, r.shell, railX1, r.w, 0, hdrY1)
			fc := r.faces()
			room := card.Dx() - 2*r.rowIn()
			r.text(fc.header, r.fit(fc.header, v.title, room), card.Min.X+r.rowIn(), card.Min.Y+r.grownForText(r.s(46)), cream)
			r.text(fc.sub, r.fit(fc.sub, v.blurb, room), card.Min.X+r.rowIn(), card.Min.Y+r.grownForText(r.s(72)), dim)
			r.rule(card.Min.X+r.s(22), card.Max.X-r.s(22), card.Min.Y+r.headerH()-r.s(2), 1)
		} else {
			r.settingsBase(sv.st.cat, v.title, v.blurb)
		}
		for c := category(0); c < categories; c++ {
			top := r.navTop() + int(c)*(r.navH()+r.navGap())
			r.addZone(zone{r: image.Rect(0, top-r.navGap()/2, r.railW(), top+r.navH()+r.navGap()/2), kind: zoneCat, cat: c})
		}
		r.addZone(zone{r: image.Rect(0, r.h-r.s(74), r.railW(), r.h), kind: zoneDone})
		x := card.Max.X - r.s(26)
		for _, a := range v.actions {
			left := r.pillButton(x, card.Min.Y+r.headerH()/2-r.s(2), a.label, a.style)
			r.addZone(zone{r: image.Rect(left-r.s(4), card.Min.Y+r.s(8), x+r.s(4), card.Min.Y+r.headerH()-r.s(8)), kind: zoneAction, id: a.id})
			x = left - r.s(12)
		}
		r.setPortalPill(image.Rectangle{})
		r.header(s)
		d.gpuUI.chromePortal = r.portalPillAt()
		d.gpuUI.chromeZones = append(d.gpuUI.chromeZones[:0], r.pending...)
		if canPartial {
			d.gpuUI.chromeTop = max(d.gpuUI.chromeTop, brightestRGBARows(d.gpuUI.chromeImg, 0, dirtyY1))
		} else {
			d.gpuUI.chromeTop = brightestRGBAFast(d.gpuUI.chromeImg)
		}
		r.dst = origDst
		r.press = origPress

		var upY1 int
		if canPartial {
			upY1 = dirtyY1
		}
		if err := d.dev.SetFXTexture(fxTexChrome, d.gpuUI.chromeImg, false, 0, upY1); err != nil {
			slog.Warn("gpu ui: settings chrome upload failed", "err", err)
			return 0, false
		}
		d.gpuUI.claimSlot(fxTexChrome, fxOwnerScroll)
		d.gpuUI.chromeGen = gen
		d.gpuUI.chromeKey = chromeKey
		d.gpuUI.chromeStyleKey = styleKey
		d.gpuUI.chromeShellKey = shellKey
		d.gpuUI.chromeTexW, d.gpuUI.chromeTexH = d.gpuUI.chromeImg.Rect.Dx(), d.gpuUI.chromeImg.Rect.Dy()
	}

	skey, scroll, ok := d.prepareLazyStrip(gen, styleKey, card, list, v.rows, v.note, v.scroll, surface(1))
	if !ok {
		return 0, false
	}
	maxScroll := d.gpuUI.stripMax
	pressRect, pressAlpha, pressWake := d.publishScrollZones(d.gpuUI.chromeZones, list, scroll, maxScroll, s.press, now, true)
	fromScroll, scrollDur, everyMs, untilMs := d.stepScrollEase(skey, scroll, now)

	contentH := float32(max(d.gpuUI.stripTotalH, 1))
	thumbH := max(float32(list.Dy())*float32(list.Dy())/contentH, float32(r.sf(30)))
	thumbCol := lerp(dim, cream, 0.2)
	params := [][4]float32{
		{float32(list.Min.X), float32(list.Min.Y), float32(list.Max.X), float32(list.Max.Y)},
		{float32(d.gpuUI.stripImg.Rect.Dx()), float32(d.gpuUI.stripImg.Rect.Dy()), float32(maxScroll), float32(r.s(26))},
		{float32(fromScroll), float32(scroll), scrollDur, contentH},
		{0, 0, 0, float32(list.Max.X - r.s(10))},
		{float32(r.sk() * 4), thumbH, float32(r.s(4)), float32(r.sf(10))},
		{float32(thumbCol.R) / 255, float32(thumbCol.G) / 255, float32(thumbCol.B) / 255, 1},
		{float32(pressRect.Min.X), float32(pressRect.Min.Y), float32(pressRect.Max.X), float32(pressRect.Max.Y)},
		{float32(cream.R) / 255, float32(cream.G) / 255, float32(cream.B) / 255, pressAlpha},
	}
	reads := uint32((1 << fxTexChrome) | (1 << fxTexList))
	top := max(d.gpuUI.chromeTop, d.gpuUI.stripTop)
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
	}
	nextCap, ok := d.presentFXModeB(s, gen, fxProgScroll, params, reads, everyMs, untilMs, top, d.gpuUI.chromePortal, true, false, false)
	if !ok {
		return 0, false
	}
	next := 500 * time.Millisecond
	if nextCap > 0 && nextCap < next {
		next = nextCap
	}
	if d.dev.LiftBusy() {
		next = min(next, fxLiftPace)
	}
	if pressWake > 0 && pressWake < next {
		next = pressWake
	}
	return next, true
}

func hashRows(styleKey string, card, list image.Rectangle, bg color.RGBA, rows []settingRow, note string) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeInt := func(v int) {
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		h.Write(buf[:])
	}
	h.Write([]byte(styleKey))
	writeInt(card.Min.X)
	writeInt(card.Min.Y)
	writeInt(card.Max.X)
	writeInt(card.Max.Y)
	writeInt(list.Min.Y)
	writeInt(list.Max.Y)
	h.Write([]byte{bg.R, bg.G, bg.B, bg.A})
	h.Write([]byte(note))
	h.Write([]byte{0})
	writeInt(len(rows))
	for _, row := range rows {
		writeInt(int(row.kind))
		h.Write([]byte(row.id))
		h.Write([]byte{0})
		h.Write([]byte(row.label))
		h.Write([]byte{0})
		h.Write([]byte(row.sub))
		h.Write([]byte{0})
		h.Write([]byte(row.value))
		h.Write([]byte{0})
		h.Write([]byte(row.button))
		h.Write([]byte{0})
		var flags byte
		if row.bold {
			flags |= 1
		}
		if row.on {
			flags |= 2
		}
		if row.rowTap {
			flags |= 4
		}
		if row.locked {
			flags |= 8
		}
		h.Write([]byte{flags, row.days, byte(row.role)})
		if row.mark != nil {
			h.Write([]byte(row.mark.name))
			h.Write([]byte{0})
			h.Write([]byte(row.mark.icon))
		}
		h.Write([]byte{0xff})
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// prepareLazyStrip keeps t1 at a stable bucketed height so switching tabs/sections avoids Panfrost
// glTexImage2D reallocations, renders ONLY the rows intersecting the visible viewport (+ lookahead),
// and uploads only the newly rendered y0..y1 slice via glTexSubImage2D.
func (d *Display) prepareLazyStrip(gen uint64, styleKey string, card, list image.Rectangle, rows []settingRow, note string, rawScroll int, bg color.RGBA) ([32]byte, int, bool) {
	r := d.r
	skey := hashRows(styleKey, card, list, bg, rows, note)

	canSub := d.gpuUI.stripGen == gen && d.gpuUI.texOwner[fxTexList] == fxOwnerScroll &&
		d.gpuUI.stripImg != nil && d.gpuUI.stripTexW == card.Dx() && d.gpuUI.stripTexH > 0
	newKey := !canSub || d.gpuUI.stripKey != skey

	var needFullUpload bool
	if newKey {
		var totalH int
		if len(rows) > 0 {
			d.gpuUI.stripRowTops = d.gpuUI.stripRowTops[:0]
			d.gpuUI.stripRowH = d.gpuUI.stripRowH[:0]
			for _, row := range rows {
				rh := r.rowHeight(card, row)
				d.gpuUI.stripRowTops = append(d.gpuUI.stripRowTops, totalH)
				d.gpuUI.stripRowH = append(d.gpuUI.stripRowH, rh)
				totalH += rh
			}
			if totalH > gpuMaxTexLimit(d.dev, fxScrollMaxStripH) {
				return [32]byte{}, 0, false
			}
		} else {
			d.gpuUI.stripRowTops = d.gpuUI.stripRowTops[:0]
			d.gpuUI.stripRowH = d.gpuUI.stripRowH[:0]
			fc := r.faces()
			lines := r.wrapLines(fc.value, note, card.Dx()-2*r.rowIn())
			totalH = min(list.Dy(), max(r.s(50)+len(lines)*r.s(36)+r.s(20), r.s(120)))
		}

		prevTexH := 0
		if canSub {
			prevTexH = d.gpuUI.stripTexH
		}
		texH := stripBucketHLimit(totalH, prevTexH, gpuMaxTexLimit(d.dev, fxScrollMaxStripH))
		stripRect := image.Rect(card.Min.X, 0, card.Max.X, texH)
		if d.gpuUI.stripImg == nil || d.gpuUI.stripImg.Rect != stripRect {
			d.gpuUI.stripImg = image.NewRGBA(stripRect)
			needFullUpload = true
		} else if !canSub || d.gpuUI.stripTexH != texH {
			needFullUpload = true
		}
		if needFullUpload {
			clear(d.gpuUI.stripImg.Pix)
		}
		d.gpuUI.stripKey = skey
		d.gpuUI.stripTotalH = totalH
		d.gpuUI.stripMax = max(totalH-list.Dy(), 0)
		d.gpuUI.stripPaintedLo = 0
		d.gpuUI.stripPaintedHi = 0
		d.gpuUI.stripZones = d.gpuUI.stripZones[:0]
		d.gpuUI.stripTop = 0
	}

	scroll := min(max(rawScroll, 0), d.gpuUI.stripMax)
	texH := d.gpuUI.stripImg.Rect.Dy()

	// Empty-tab note path (len(rows) == 0).
	if len(rows) == 0 {
		if newKey {
			y1 := min(d.gpuUI.stripTotalH+2, texH)
			clearStripRows(d.gpuUI.stripImg, 0, y1)
			origDst := r.dst
			origPress := r.press
			r.dst = d.gpuUI.stripImg
			r.press.on = false
			fc := r.faces()
			y := r.s(50)
			for _, line := range r.wrapLines(fc.value, note, card.Dx()-2*r.rowIn()) {
				r.text(fc.value, line, card.Min.X+r.rowIn(), y, dim)
				y += r.s(36)
			}
			d.gpuUI.stripTop = brightestRGBARows(d.gpuUI.stripImg, 0, y1)
			r.dst = origDst
			r.press = origPress

			upY0, upY1 := 0, y1
			if needFullUpload {
				upY0, upY1 = 0, 0
			}
			if err := d.dev.SetFXTexture(fxTexList, d.gpuUI.stripImg, true, upY0, upY1); err != nil {
				slog.Warn("gpu ui: note strip upload failed", "err", err)
				d.gpuUI.stripKey = [32]byte{}
				d.gpuUI.stripZones = d.gpuUI.stripZones[:0]
				return [32]byte{}, 0, false
			}
			d.gpuUI.claimSlot(fxTexList, fxOwnerScroll)
			d.gpuUI.stripGen = gen
			d.gpuUI.stripTexW, d.gpuUI.stripTexH = d.gpuUI.stripImg.Rect.Dx(), texH
		}
		return skey, 0, true
	}

	// Determine the row range intersecting the visible viewport plus lookahead buffer.
	wantY0 := max(scroll-r.s(100), 0)
	wantY1 := min(scroll+list.Dy()+r.s(180), d.gpuUI.stripTotalH)
	tops, heights := d.gpuUI.stripRowTops, d.gpuUI.stripRowH
	n := len(rows)
	wantLo := 0
	for wantLo < n && tops[wantLo]+heights[wantLo] <= wantY0 {
		wantLo++
	}
	wantHi := wantLo
	for wantHi < n && tops[wantHi] < wantY1 {
		wantHi++
	}
	if wantHi <= wantLo {
		wantHi = min(wantLo+1, n)
	}

	paintRange := func(r0, r1 int, full bool) bool {
		y0 := tops[r0]
		y1 := tops[r1-1] + heights[r1-1]
		if r1 == n {
			y1 = min(y1+2, texH) // transparent guard rows for linear filtering at list end
		}
		if !full {
			clearStripRows(d.gpuUI.stripImg, y0, y1)
		}
		origDst := r.dst
		origPress := r.press
		r.dst = d.gpuUI.stripImg
		r.press.on = false
		r.pending = r.pending[:0]
		for i := r0; i < r1; i++ {
			row := rows[i]
			top := tops[i]
			// Draw top divider inside row i's own [top, top+rh) band so adjacent lazy chunks never
			// overwrite each other's divider rule.
			if i > 0 && rows[i-1].kind != ctlHeading && row.kind != ctlHeading {
				r.rule(card.Min.X+r.rowIn(), card.Max.X-r.rowIn(), top, 0.6)
			}
			r.settingRow(card, top, row)
		}
		d.gpuUI.stripZones = append(d.gpuUI.stripZones, r.pending...)
		d.gpuUI.stripTop = max(d.gpuUI.stripTop, brightestRGBARows(d.gpuUI.stripImg, y0, y1))
		r.dst = origDst
		r.press = origPress

		upY0, upY1 := y0, y1
		if full {
			upY0, upY1 = 0, 0
		}
		if err := d.dev.SetFXTexture(fxTexList, d.gpuUI.stripImg, true, upY0, upY1); err != nil {
			slog.Warn("gpu ui: list strip upload failed", "err", err)
			d.gpuUI.stripKey = [32]byte{}
			d.gpuUI.stripPaintedLo, d.gpuUI.stripPaintedHi = 0, 0
			d.gpuUI.stripZones = d.gpuUI.stripZones[:0]
			return false
		}
		d.gpuUI.claimSlot(fxTexList, fxOwnerScroll)
		d.gpuUI.stripGen = gen
		d.gpuUI.stripTexW, d.gpuUI.stripTexH = d.gpuUI.stripImg.Rect.Dx(), texH
		return true
	}

	if d.gpuUI.stripPaintedLo == d.gpuUI.stripPaintedHi {
		if !paintRange(wantLo, wantHi, needFullUpload) {
			return [32]byte{}, 0, false
		}
		d.gpuUI.stripPaintedLo = wantLo
		d.gpuUI.stripPaintedHi = wantHi
		return skey, scroll, true
	}
	if wantHi > d.gpuUI.stripPaintedHi {
		// Extend downward by at least half a viewport so flicks amortize uploads cleanly.
		extY := min(wantY1+list.Dy()/2, d.gpuUI.stripTotalH)
		newHi := wantHi
		for newHi < n && tops[newHi] < extY {
			newHi++
		}
		if !paintRange(d.gpuUI.stripPaintedHi, newHi, false) {
			return [32]byte{}, 0, false
		}
		d.gpuUI.stripPaintedHi = newHi
	}
	if wantLo < d.gpuUI.stripPaintedLo {
		extY := max(wantY0-list.Dy()/2, 0)
		newLo := wantLo
		for newLo > 0 && tops[newLo-1]+heights[newLo-1] > extY {
			newLo--
		}
		if !paintRange(newLo, d.gpuUI.stripPaintedLo, false) {
			return [32]byte{}, 0, false
		}
		d.gpuUI.stripPaintedLo = newLo
	}
	return skey, scroll, true
}

func (d *Display) publishScrollZones(chromeZones []zone, list image.Rectangle, scroll, maxScroll int, press pressView, now time.Time, isSheet bool) (image.Rectangle, float32, time.Duration) {
	r := d.r
	r.pending = r.pending[:0]
	r.pending = append(r.pending, chromeZones...)
	dy := list.Min.Y - scroll
	for _, z := range d.gpuUI.stripZones {
		z.r = z.r.Add(image.Pt(0, dy)).Intersect(list)
		if !z.r.Empty() {
			r.pending = append(r.pending, z)
		}
	}
	var pressRect image.Rectangle
	var pressAlpha float32
	var pressWake time.Duration
	if press.on {
		z, ok := zoneIn(r.pending, press.at, r.s(zoneSlop))
		if ok && z.kind != zoneDismiss && z.r.Dy() <= r.h/2 {
			if z.kind == zoneRow && press.down && !press.since.IsZero() && now.Sub(press.since) < fxRowPressDelay {
				pressWake = fxRowPressDelay - now.Sub(press.since) + 5*time.Millisecond
			} else {
				pressRect = z.r
				pressAlpha = float32(pressTint)
			}
		}
	}

	r.zmu.Lock()
	r.zones, r.pending = r.pending, r.zones
	if isSheet {
		r.sheetFrames++
	}
	r.cardMax, r.pickMax = maxScroll, 0
	r.zmu.Unlock()
	return pressRect, pressAlpha, pressWake
}

func (d *Display) stepScrollEase(skey [32]byte, scroll int, now time.Time) (fromScroll float64, animDur float32, everyMs, untilMs uint32) {
	fromScroll = float64(scroll)
	baseDur := float64(fxScrollAnimMs) / 1000.0
	if d.gpuUI.lastScrollKey == skey {
		cur := float64(d.gpuUI.lastScrollTo)
		prevDur := d.gpuUI.lastScrollDur
		if prevDur <= 0 {
			prevDur = baseDur
		}
		var dt float64
		inFlight := false
		if !d.gpuUI.lastScrollAt.IsZero() {
			dt = now.Sub(d.gpuUI.lastScrollAt).Seconds()
			if dt >= 0 && dt < prevDur {
				u := 1 - dt/prevDur
				ease := 1 - u*u*u
				cur = d.gpuUI.lastScrollFrom + (float64(d.gpuUI.lastScrollTo)-d.gpuUI.lastScrollFrom)*ease
				inFlight = true
			}
		}
		if d.gpuUI.lastScrollTo != scroll {
			fromScroll = cur
			everyMs = fxScrollStepMs
			untilMs = fxScrollAnimMs + fxScrollSlackMs
			animDur = float32(baseDur)
			d.gpuUI.lastScrollDur = baseDur
			d.gpuUI.lastScrollAt = now
		} else if inFlight && math.Abs(cur-float64(scroll)) > 0.5 {
			rem := prevDur - dt
			fromScroll = cur
			everyMs = fxScrollStepMs
			untilMs = uint32(rem*1000) + fxScrollSlackMs
			animDur = float32(rem)
			d.gpuUI.lastScrollDur = rem
			d.gpuUI.lastScrollAt = now
		}
	}
	d.gpuUI.lastScrollKey = skey
	d.gpuUI.lastScrollFrom = fromScroll
	d.gpuUI.lastScrollTo = scroll
	return fromScroll, animDur, everyMs, untilMs
}

func weatherParticleTop(fx skyFx) int {
	switch fx {
	case fxSnow, fxHail, fxSleet:
		return 248
	case fxRain, fxPour:
		return 255 // glass raindrop specular highlights
	default:
		return 224
	}
}

func weatherBoundaryWait(s scene, now time.Time, remain time.Duration) time.Duration {
	var boundary time.Duration
	if minuteClock(s) {
		boundary = now.Truncate(time.Minute).Add(time.Minute).Sub(now)
	} else {
		boundary = now.Truncate(idleFrame).Add(idleFrame).Sub(now)
	}
	wait := min(4*time.Second, boundary)
	if remain > 0 && remain < wait {
		wait = remain
	}
	if wait < 16*time.Millisecond {
		wait = 16 * time.Millisecond
	}
	return wait
}

func gpuWeatherFXBlocked(s scene) bool {
	return !s.artFx.falls() || skyCovered(s) || skyOnPage(s) || rainbowHere(s) ||
		s.streaming || s.listening || s.updateActive
}

// tryGPUWeatherFX runs smooth 30 fps Mali-T720 weather particles (rain, pouring, snow, sleet, hail
// + refracting glass drops) over the kept clock backdrop (r.skyUnder) using OP_FX_ITEMS + self-timed
// OP_FX_PRESENT. Returns (nextWait, true) when handled.
func (d *Display) tryGPUWeatherFX(s scene, now time.Time, reuseCanvas bool) (time.Duration, bool) {
	if d.dev == nil || d.r == nil || len(d.shots) > 0 || !d.r.skyKept || d.r.skyUnder == nil {
		return 0, false
	}
	if gpuWeatherFXBlocked(s) {
		return 0, false
	}
	if _, ok := d.r.packOverEvery(s); ok {
		return 0, false
	}
	if light, _ := cueOver(s); light && cueLit(s.cue) {
		return 0, false
	}
	gen := d.gpuUI.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuUI.weatherOK {
		return 0, false
	}

	w, h := d.r.skyUnder.Rect.Dx(), d.r.skyUnder.Rect.Dy()
	skipCanvas := reuseCanvas && d.gpuUI.weatherGen == gen && d.gpuUI.weatherBaseOK && d.dev.CanvasSeq() == d.gpuUI.weatherCanvasSeq
	if !skipCanvas {
		copy(d.r.dst.Pix, d.r.skyUnder.Pix)
		d.gpuUI.weatherTop = max(brightestRGBAFast(d.r.skyUnder), weatherParticleTop(s.artFx))
	}

	if d.gpuUI.weatherGen != gen || !d.gpuUI.weatherItemsOK || d.gpuUI.weatherFx != s.artFx || d.gpuUI.weatherW != w || d.gpuUI.weatherH != h {
		items := buildGPUWeatherItems(s.artFx, w, h, d.r.sk())
		if len(items) == 0 {
			return 0, false
		}
		d.gpuUI.weatherGen = gen
		d.gpuUI.weatherFx = s.artFx
		d.gpuUI.weatherW, d.gpuUI.weatherH = w, h
		d.gpuUI.weatherItems = items
		d.gpuUI.weatherItemsOK = true
	}
	tOff := float32(math.Mod(float64(time.Now().UnixMilli())/1000.0, 600.0))
	itemParams := [][4]float32{
		{float32(fxRainColor.R) / 255, float32(fxRainColor.G) / 255, float32(fxRainColor.B) / 255, tOff},
		{float32(fxSnowColor.R) / 255, float32(fxSnowColor.G) / 255, float32(fxSnowColor.B) / 255, 1},
	}
	if err := d.dev.SetFXItems(fxProgWeatherItems, 0, d.gpuUI.weatherItems, itemParams, 0); err != nil {
		slog.Warn("gpu ui: weather items upload failed; disabling for helper", "err", err)
		d.gpuUI.weatherOK = false
		d.gpuUI.weatherBaseOK = false
		return 0, false
	}

	remain := artStep - now.Sub(d.clockDrawnAt)
	nextWait := weatherBoundaryWait(s, now, remain)
	everyMs := uint32(fxWeatherStepMs)
	untilMs := uint32(nextWait.Milliseconds()) + 200
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	if !d.dev.PresentFX(skipCanvas, fxProgPassthrough, nil, 0, everyMs, untilMs, d.gpuUI.weatherTop) {
		d.gpuUI.weatherBaseOK = false
		return 0, false
	}
	d.gpuUI.weatherBaseOK = true
	d.gpuUI.weatherCanvasSeq = d.dev.CanvasSeq()
	d.gpuUI.markCanvasFresh(gen, d.dev.CanvasSeq(), true)
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return nextWait, true
}

func forecastMetaOf(s scene) forecastMetaKey {
	return forecastMetaKey{
		muted: s.muted, unlitMute: s.unlitMute, addonListening: s.addonListening,
		linkDown: s.linkDown, missed: s.missed, slideTrouble: s.slideshowTrouble,
		playingWord: playingWord(s), btConnected: s.bt.Connected,
	}
}

func (d *Display) tryGPUWeatherForecast(s scene, now time.Time) (time.Duration, bool) {
	gen := d.gpuUI.ensurePrograms(d.dev)
	if gen == 0 || !d.gpuUI.weatherOK {
		return 0, false
	}
	r := d.r
	r.useFont()
	prevKey := d.gpuUI.forecastKey
	prevMeta := d.gpuUI.forecastMeta
	meta := forecastMetaOf(s)
	daysSame := forecastDaysEqual(d.gpuUI.forecastDays, s.forecast)

	r.clearGPUOverlays(image.Rectangle{}, true)
	r.weatherPageKept(s)
	r.footer(s)
	r.header(s)
	w, h := r.dst.Rect.Dx(), r.dst.Rect.Dy()
	skipCanvas := d.gpuUI.weatherGen == gen && d.gpuUI.forecastBaseOK &&
		prevKey == r.weatherKey && prevMeta == meta && daysSame &&
		d.gpuUI.weatherFx == s.sky && d.dev.CanvasSeq() == d.gpuUI.forecastCanvasSeq
	if !skipCanvas {
		d.gpuUI.weatherTop = max(brightestRGBAFast(r.dst), weatherParticleTop(s.sky))
	}
	if d.gpuUI.weatherGen != gen || !d.gpuUI.weatherItemsOK || d.gpuUI.weatherFx != s.sky || d.gpuUI.weatherW != w || d.gpuUI.weatherH != h {
		items := buildGPUWeatherItems(s.sky, w, h, r.sk())
		if len(items) == 0 {
			return 0, false
		}
		d.gpuUI.weatherGen = gen
		d.gpuUI.weatherFx = s.sky
		d.gpuUI.weatherW, d.gpuUI.weatherH = w, h
		d.gpuUI.weatherItems = items
		d.gpuUI.weatherItemsOK = true
	}
	tOff := float32(math.Mod(float64(time.Now().UnixMilli())/1000.0, 600.0))
	itemParams := [][4]float32{
		{float32(fxRainColor.R) / 255, float32(fxRainColor.G) / 255, float32(fxRainColor.B) / 255, tOff},
		{float32(fxSnowColor.R) / 255, float32(fxSnowColor.G) / 255, float32(fxSnowColor.B) / 255, 1},
	}
	if err := d.dev.SetFXItems(fxProgWeatherItems, 0, d.gpuUI.weatherItems, itemParams, 0); err != nil {
		slog.Warn("gpu ui: forecast weather items upload failed; disabling for helper", "err", err)
		d.gpuUI.weatherOK = false
		d.gpuUI.forecastBaseOK = false
		return 0, false
	}
	nextWait := 4 * time.Second
	if untilMin := time.Until(now.Truncate(time.Minute).Add(time.Minute)); untilMin > 0 && untilMin < nextWait {
		nextWait = max(untilMin, 50*time.Millisecond)
	}
	d.mu.Lock()
	wu := d.weatherUntil
	d.mu.Unlock()
	if !wu.IsZero() {
		if left := wu.Sub(now); left > 0 && left < nextWait {
			nextWait = max(left, 50*time.Millisecond)
		}
	}
	everyMs := uint32(fxWeatherStepMs)
	untilMs := uint32(nextWait.Milliseconds()) + 200
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	if !d.dev.PresentFX(skipCanvas, fxProgPassthrough, nil, 0, everyMs, untilMs, d.gpuUI.weatherTop) {
		d.gpuUI.forecastBaseOK = false
		return 0, false
	}
	d.gpuUI.forecastKey = r.weatherKey
	d.gpuUI.forecastMeta = meta
	d.gpuUI.forecastDays = append(d.gpuUI.forecastDays[:0], s.forecast...)
	d.gpuUI.forecastBaseOK = true
	d.gpuUI.forecastCanvasSeq = d.dev.CanvasSeq()
	d.gpuUI.markCanvasFresh(gen, d.dev.CanvasSeq(), false)
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return nextWait, true
}

func buildGPUWeatherItems(fx skyFx, w, h int, k float64) [][12]float32 {
	fw, fh, fk := float32(w), float32(h), float32(max(k, 0.5))
	var items [][12]float32

	addRain := func(n int, speedMul, alpha float32) {
		for i := range n {
			x0 := float32(rnd(i, 1)) * fw
			y0 := float32(rnd(i, 2)) * fh
			vy := (520 + 280*float32(rnd(i, 3))) * fk * speedMul
			vx := (-70 - 45*float32(rnd(i, 4))) * fk * speedMul
			halfW := (1.1 + 0.7*float32(rnd(i, 5))) * fk
			halfH := (14 + 14*float32(rnd(i, 6))) * fk * speedMul
			a := alpha * (0.45 + 0.55*float32(rnd(i, 7)))
			items = append(items, [12]float32{
				x0, y0, vx, vy,
				halfW, halfH, 0, 0,
				0, a, 0, float32(i),
			})
		}
	}
	addGlass := func(n int, alpha float32) {
		for i := range n {
			x0 := float32(rnd(i+500, 1)) * fw
			y0 := float32(rnd(i+500, 2)) * fh * 0.9
			r0 := (2.5 + 11.0*float32(rnd(i+500, 3)*rnd(i+500, 4))) * fk
			period := 9.0 + 11.0*float32(rnd(i+500, 5))
			phase := float32(rnd(i+500, 6)) * period
			var vy, amp float32
			if r0 > 6.5*fk && rnd(i+500, 7) < 0.55 {
				vy = (18 + 26*float32(rnd(i+500, 8))) * fk
				amp = (3.5 + 3.0*float32(rnd(i+500, 9))) * fk
			}
			items = append(items, [12]float32{
				x0, y0, 0, vy,
				r0, r0, amp, period,
				2, alpha, phase, float32(rnd(i+500, 10) * 6.28),
			})
		}
	}
	addSnow := func(n int, hail bool, alpha float32) {
		for i := range n {
			x0 := float32(rnd(i+900, 1)) * fw
			y0 := float32(rnd(i+900, 2)) * fh
			var vy, vx, rad, amp, freq, hard float32
			if hail {
				vy = (480 + 220*float32(rnd(i+900, 3))) * fk
				vx = (-65 - 30*float32(rnd(i+900, 4))) * fk
				rad = (3.2 + 2.5*float32(rnd(i+900, 5))) * fk
				hard = 1
			} else {
				vy = (55 + 65*float32(rnd(i+900, 3))) * fk
				vx = (-12 + 24*float32(rnd(i+900, 4))) * fk
				rad = (2.2 + 3.6*float32(rnd(i+900, 5))) * fk
				amp = (12 + 22*float32(rnd(i+900, 6))) * fk
				freq = 0.8 + 1.1*float32(rnd(i+900, 7))
			}
			phase := float32(rnd(i+900, 8) * 6.28)
			a := alpha * (0.5 + 0.5*float32(rnd(i+900, 9)))
			items = append(items, [12]float32{
				x0, y0, vx, vy,
				rad, rad, amp, freq,
				1, a, phase, hard,
			})
		}
	}

	switch fx {
	case fxRain:
		addRain(75, 1.0, 0.55)
		addGlass(24, 0.85)
	case fxPour:
		addRain(135, 1.25, 0.7)
		addGlass(38, 0.95)
	case fxSnow:
		addSnow(95, false, 0.78)
	case fxSleet:
		addRain(55, 0.95, 0.48)
		addSnow(45, false, 0.65)
		addGlass(18, 0.75)
	case fxHail:
		addSnow(80, true, 0.82)
	}
	return items
}

func brightestRGBAFast(img *image.RGBA) int {
	if img == nil {
		return 255
	}
	pix := img.Pix
	var top byte
	for i := 0; i+2 < len(pix); i += 4 {
		if pix[i] > top {
			top = pix[i]
		}
		if pix[i+1] > top {
			top = pix[i+1]
		}
		if pix[i+2] > top {
			top = pix[i+2]
		}
		if top == 255 {
			return 255
		}
	}
	return int(top)
}
