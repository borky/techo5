//go:build !dot && !spot

package display

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"math"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/phone"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only GPU UI acceleration using techo5-gpu's OP_FX_* protocol (OP_FX_PROGRAM, OP_FX_TEXTURE,
// OP_FX_ITEMS, OP_FX_PRESENT). Kept in dedicated *_fork.go files so merges with upstream display.go
// stay limited to a handful of hook lines.
//
// Accelerators:
//   - Unified GPU Layer Runtime (gpu_runtime_fork.go): 60 fps 2x-viewport tiled scroll rings +
//     1:1 finger tracking + Mode B overlays for Settings, Drawer (dedicated t4/t5 slots), YouTube,
//     Drawn Dashboard, Pickers, and Music Library.
//   - 30 fps weather particles + refracting glass drops on clock and forecast pages (fxWeatherItemsShader).
//   - 60 fps voice-turn Cue light, EQ/Orb/Rainbow/Face (gpu_turn_fork.go, gpu_face_fork.go), and
//     Glow / Flip clock animations (gpu_clock_fork.go).

const (
	fxProgWeatherItems uint32 = 2
	fxProgCue          uint32 = 3
	fxProgGlow         uint32 = 5
	fxProgFlip         uint32 = 6
	fxProgVolume       uint32 = 8
	fxProgCrossfade    uint32 = 9
	fxProgSheetDial    uint32 = 10
	fxProgTurnVis      uint32 = 11
	fxProgCamera       uint32 = 12
	fxProgFace         uint32 = 13

	fxTexChrome  uint32 = fxSlotPage
	fxTexList    uint32 = fxSlotStrip
	fxTexOverlay uint32 = fxSlotPageExtra

	fxScrollMaxStripH = 4096
	fxScrollAnimMs    = 140
	fxScrollStepMs    = 16
	fxScrollSlackMs   = 100
	fxDrawerSlideMs   = 100
	fxDrawerCloseMs   = 100
	fxDashSlideMs     = 110
	fxRowPressDelay   = 90 * time.Millisecond
	fxWeatherStepMs   = 16 // panel-rate vsync-locked weather particles (avoids 33ms vs 33.33ms cadence beat)
	fxLiftPace        = 33 * time.Millisecond
)

const fxWeatherItemsShader = `
varying vec2 v_uv;
varying vec2 v_pos;
varying vec4 v_meta;
varying vec4 v_clip;

#ifdef VERTEX
void item() {
	float t = since + p[0].w;
	float kind = a2.x;
	vec2 loc = corner * 2.0 - 1.0;
	v_uv = loc;

	vec2 boxMin = vec2(0.0);
	vec2 boxMax = csize;
	float hasClip = step(p[2].x + 0.5, p[2].z);
	if (hasClip > 0.5) {
		float ldur = p[3].z;
		float lt = ldur > 0.001 ? clamp(since / ldur, 0.0, 1.0) : 1.0;
		float lu = 1.0 - lt;
		float scroll = floor(mix(p[3].x, p[3].y, 1.0 - lu * lu * lu) + 0.5);
		boxMin = vec2(p[2].x + p[3].w, p[2].y - scroll);
		boxMax = vec2(p[2].z + p[3].w, p[2].w - scroll);
	}
	vec4 clipRect = vec4(max(boxMin.x, 0.0), max(boxMin.y, 0.0), min(boxMax.x, csize.x), min(boxMax.y, csize.y));
	v_clip = clipRect;
	if (clipRect.z <= clipRect.x || clipRect.w <= clipRect.y) {
		v_pos = vec2(-100.0);
		v_meta = vec4(0.0);
		gl_Position = vec4(-2.0, -2.0, 0.0, 1.0);
		return;
	}
	vec2 boxSize = max(boxMax - boxMin, vec2(1.0));

	if (kind < 0.5) {
		// Rain / sleet streak: wrapped linear travel with quad rotated along velocity.
		float margin = max(a1.x, a1.y) + 12.0;
		float spanX = boxSize.x + 2.0 * margin;
		float spanY = boxSize.y + 2.0 * margin;
		float px = boxMin.x + mod(a0.x + a0.z * t + margin, spanX) - margin;
		float py = boxMin.y + mod(a0.y + a0.w * t + margin, spanY) - margin;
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
		float spanX = boxSize.x + 2.0 * margin;
		float spanY = boxSize.y + 2.0 * margin;
		float py = boxMin.y + mod(a0.y + a0.w * t + margin, spanY) - margin;
		float sway = sin(t * a1.w + a2.z) * a1.z;
		float px = boxMin.x + mod(a0.x + a0.z * t + sway + margin, spanX) - margin;
		vec2 pos = vec2(px, py) + loc * a1.xy;
		v_pos = pos;
		v_meta = vec4(1.0, a2.y, a1.x, a2.w);
		gl_Position = at(pos);
		return;
	}
	if (kind >= 2.5 && kind < 3.5) {
		// Soft drifting fog band (3 horizontal mist layers matching CPU weatherfx.go fog).
		float bandIdx = a2.z;
		float mid = boxMin.y + a0.y + sin(t * 0.15 + bandIdx * 2.0) * a1.y;
		float halfH = a1.x;
		float strength = 0.10 + 0.06 * sin(t * 0.25 + bandIdx * 1.7);
		vec2 pos = vec2(mix(boxMin.x, boxMax.x, corner.x), mid + loc.y * halfH);
		v_pos = pos;
		v_meta = vec4(3.0, strength, bandIdx, t);
		gl_Position = at(pos);
		return;
	}
	if (kind >= 3.5 && kind < 4.5) {
		// Wind streak blowing horizontally with subtle -0.05 slope (matching CPU weatherfx.go wind).
		float halfL = a1.y;
		float spanX = boxSize.x + 2.0 * halfL;
		float px = boxMin.x + mod(a0.x + a0.z * t + halfL, spanX) - halfL;
		float py = boxMin.y + a0.y;
		vec2 dir = normalize(vec2(1.0, -0.05));
		vec2 perp = vec2(0.05, 1.0);
		vec2 pos = vec2(px, py) + dir * (loc.y * halfL) + perp * (loc.x * a1.x);
		v_pos = pos;
		v_meta = vec4(4.0, a2.y, 0.0, 0.0);
		gl_Position = at(pos);
		return;
	}
	if (kind >= 4.5 && kind < 5.5) {
		if (a2.w < 0.5) {
			// Clear-night twinkling star with optional 4-point cross glint (matching weatherfx_calm.go).
			float twinkle = 0.5 + 0.5 * sin(t * a1.z + a2.z);
			float alpha = (0.14 + 0.38 * twinkle * twinkle) * a2.y;
			float hasGlint = (a1.y > 0.5 && twinkle > 0.7) ? 1.0 : 0.0;
			float ext = hasGlint > 0.5 ? a1.x * 2.4 : a1.x * 1.25;
			vec2 pos = boxMin + a0.xy + loc * ext;
			v_pos = pos;
			v_meta = vec4(5.0, alpha, a0.z, hasGlint);
			gl_Position = at(pos);
			return;
		}
		// Periodic shooting star streaking across the upper sky.
		float period = max(a1.w, 6.0);
		float u = mod(t + a2.z, period);
		if (u >= a1.z) {
			v_pos = vec2(-100.0);
			v_meta = vec4(6.0, 0.0, 0.0, 0.0);
			gl_Position = vec4(-2.0, -2.0, 0.0, 1.0);
			return;
		}
		float frac = u / max(a1.z, 0.01);
		float fade = clamp(frac / 0.15, 0.0, 1.0) * clamp((1.0 - frac) / 0.35, 0.0, 1.0) * a2.y;
		vec2 head = boxMin + a0.xy + a0.zw * frac;
		vec2 dir = normalize(a0.zw);
		vec2 perp = vec2(-dir.y, dir.x);
		float tail = a1.y * clamp(frac / 0.25, 0.0, 1.0);
		vec2 pos = head - dir * (corner.y * tail) + perp * (loc.x * a1.x);
		v_uv = vec2(loc.x, corner.y);
		v_pos = pos;
		v_meta = vec4(6.0, fade, a2.w > 1.5 ? 2.0 : 0.0, 0.0);
		gl_Position = at(pos);
		return;
	}
	if (kind >= 5.5 && kind < 6.5) {
		// Exact AA line segment in box-local coords (used for clear-day birds & storm lightning bolts).
		vec2 p0 = boxMin + a0.xy;
		vec2 p1 = boxMin + a0.zw;
		vec2 dvec = p1 - p0;
		float segLen = max(length(dvec), 0.5);
		vec2 dir = dvec / segLen;
		vec2 perp = vec2(-dir.y, dir.x);
		float halfW = max(a1.x, 0.5);
		float pad = halfW + 1.0;
		vec2 mid = 0.5 * (p0 + p1);
		float halfL = 0.5 * segLen;
		vec2 pos = mid + dir * (loc.y * (halfL + pad)) + perp * (loc.x * pad);
		v_uv = vec2(loc.x * pad, loc.y * (halfL + pad));
		v_pos = pos;
		v_meta = vec4(7.0, a2.y, a2.z, halfW);
		v_clip = vec4(halfL, halfW, clipRect.z, clipRect.w);
		gl_Position = at(pos);
		return;
	}
	if (kind >= 6.5) {
		// Storm sky flash matching CPU weatherfx_glass.go flashSky.
		vec2 pos = mix(boxMin + a0.xy, boxMin + a0.zw, corner);
		v_uv = corner;
		v_pos = pos;
		v_meta = vec4(8.0, a2.y, boxMin.x + a1.x, a1.y);
		gl_Position = at(pos);
		return;
	}
	// Refracting raindrop on the glass: cycles lifetime, fades in/out, optional slow slide.
	float period = max(a1.w, 4.0);
	float u = mod(t + a2.z, period);
	float fade = clamp(u / 0.25, 0.0, 1.0) * clamp((period - u) / 1.4, 0.0, 1.0);
	float slide = max(u - 1.2, 0.0) * a0.w;
	float wander = sin(slide * 0.025 + a2.w) * a1.z;
	float px = boxMin.x + a0.x + wander;
	float py = boxMin.y + a0.y + slide;
	float r = a1.x * (0.78 + 0.22 * clamp(u / 0.2, 0.0, 1.0));
	if (py - r > boxMax.y || fade <= 0.005) {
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
	if (kind < 6.5 || kind >= 7.5) {
		if (v_pos.x < v_clip.x || v_pos.x > v_clip.z || v_pos.y < v_clip.y || v_pos.y > v_clip.w) {
			discard;
		}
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
	if (kind >= 2.5 && kind < 3.5) {
		// Soft horizontal mist band with slow sinusoidal drift along X, matching CPU fxFogColor (0xc8, 0xc4, 0xbe).
		float d = abs(v_uv.y);
		if (d >= 1.0) {
			discard;
		}
		float rowA = alpha * (1.0 - d * d);
		float ripple = 0.75 + 0.25 * sin(v_pos.x * 0.012 + v_meta.w * 0.4 + v_meta.z);
		float a = rowA * ripple;
		return vec4(vec3(0.7843, 0.7686, 0.7451) * a, a);
	}
	if (kind >= 3.5 && kind < 4.5) {
		// Faint blowing wind streak in fxFogColor.
		float along = clamp(1.0 - abs(v_uv.y), 0.0, 1.0);
		float across = 1.0 - smoothstep(0.15, 1.0, abs(v_uv.x));
		float a = alpha * across * smoothstep(0.0, 0.35, along);
		return vec4(vec3(0.7843, 0.7686, 0.7451) * a, a);
	}
	if (kind >= 4.5 && kind < 5.5) {
		// Twinkling star disc with optional 4-point cross glint.
		vec3 col = v_meta.z > 1.5 ? vec3(0.35, 0.42, 0.56) : (v_meta.z > 0.5 ? vec3(1.0, 0.92, 0.80) : vec3(0.91, 0.94, 1.0));
		float r = length(v_uv) * (v_meta.w > 0.5 ? 2.0 : 1.0);
		float core = 1.0 - smoothstep(0.25, 1.0, r);
		float glint = 0.0;
		if (v_meta.w > 0.5) {
			float gx = (1.0 - smoothstep(0.0, 0.16, abs(v_uv.y))) * clamp(1.0 - abs(v_uv.x), 0.0, 1.0);
			float gy = (1.0 - smoothstep(0.0, 0.16, abs(v_uv.x))) * clamp(1.0 - abs(v_uv.y), 0.0, 1.0);
			glint = max(gx, gy) * 0.45;
		}
		float a = alpha * clamp(core + glint, 0.0, 1.0);
		if (a <= 0.002) {
			discard;
		}
		return vec4(col * a, a);
	}
	if (kind >= 5.5 && kind < 6.5) {
		// Shooting star tapered meteor tail + head (respects dark/light sky color via v_meta.z).
		vec3 col = v_meta.z > 1.5 ? vec3(0.35, 0.42, 0.56) : vec3(0.92, 0.95, 1.0);
		float across = 1.0 - smoothstep(0.1, 1.0, abs(v_uv.x));
		float along = pow(clamp(1.0 - v_uv.y, 0.0, 1.0), 1.6);
		float a = alpha * across * along * 0.78;
		if (a <= 0.002) {
			discard;
		}
		return vec4(col * a, a);
	}
	if (kind >= 6.5 && kind < 7.5) {
		// Exact AA capsule line segment (birds & lightning bolts).
		float dy = max(abs(v_uv.y) - v_clip.x, 0.0);
		float dist = length(vec2(v_uv.x, dy)) - v_clip.y;
		float a = clamp(0.5 - dist, 0.0, 1.0) * alpha;
		if (a <= 0.002) {
			discard;
		}
		vec3 col = vec3(0.8471, 0.8314, 0.8000); // fxBirdDark
		if (v_meta.z > 2.5) {
			col = vec3(0.9804, 0.9843, 1.0); // fxBoltColor
		} else if (v_meta.z > 1.5) {
			col = vec3(0.7059, 0.7529, 1.0); // fxBoltGlow
		} else if (v_meta.z > 0.5) {
			col = vec3(0.2667, 0.2824, 0.3216); // fxBirdLight
		}
		return vec4(col * a, a);
	}
	if (kind >= 7.5) {
		// Storm sky flash (fxFlashSky = 0xd6, 0xdc, 0xff).
		float e = (v_pos.x - v_meta.z) / max(v_meta.w, 1.0);
		float k = alpha * (1.0 - 0.65 * clamp(v_uv.y, 0.0, 1.0)) * (0.35 + 0.65 * exp(-e * e));
		if (k <= 0.002) {
			discard;
		}
		return vec4(vec3(0.8392, 0.8627, 1.0) * k, k);
	}
	// Optical raindrop on glass: inverted refracted backdrop (canvas or t0), or specular-only
	// translucent droplet when p[1].w == 0 (scrolled dashboard pictures).
	float r = length(v_uv);
	if (r >= 1.0) {
		discard;
	}
	float cov = (1.0 - smoothstep(0.84, 1.0, r)) * alpha;
	float rim = smoothstep(0.62, 0.96, r);
	float spec = 1.0 - smoothstep(0.0, 0.38, length(v_uv - vec2(-0.32, -0.34)));
	float cres = (1.0 - smoothstep(0.0, 0.55, length(v_uv - vec2(0.18, 0.44)))) * smoothstep(0.35, 0.78, r);
	if (abs(p[1].w) <= 0.5) {
		float hi = spec * 0.60 + cres * 0.24;
		float a = cov * clamp(rim * 0.42 + hi, 0.0, 1.0);
		vec3 col = mix(vec3(0.06, 0.09, 0.13), vec3(0.96, 0.98, 1.0), clamp(hi / max(rim * 0.42 + hi, 0.001), 0.0, 1.0));
		return vec4(col * a, a);
	}
	vec2 lo = v_clip.xy + vec2(0.5);
	vec2 hi = max(v_clip.zw - vec2(0.5), lo);
	vec2 sampleAt = clamp(v_pos - v_uv * (v_meta.z * 0.65), lo, hi);
	vec3 bg = p[1].w < -0.5 ? texture2D(t0, sampleAt / csize).rgb : page(sampleAt);
	vec3 col = mix(bg * 0.96, vec3(0.06, 0.09, 0.13), rim * 0.48);
	col += vec3(0.96, 0.98, 1.0) * (spec * 0.55 + cres * 0.22);
	col = clamp(col, 0.0, 1.0);
	return vec4(col * cov, cov);
}
#endif
`

type forecastMetaKey struct {
	muted, unlitMute, micOffSaid, addonListening bool
	linkDown, missed, slideTrouble               string
	playingWord, btConnected                     string
}

type fxTexOwner uint8

const (
	fxOwnerNone fxTexOwner = iota
	fxOwnerScroll
	fxOwnerSlide
	fxOwnerDrawerBG
	fxOwnerDash
	fxOwnerBoard
	fxOwnerGlow
	fxOwnerFlip
	fxOwnerPicker
	fxOwnerLibrary
	fxOwnerVolume
	fxOwnerMedia
	fxOwnerControls
	fxOwnerPages
	fxOwnerTurnVis
	fxOwnerCamera
	fxOwnerYTApp
	fxOwnerBlur
	fxOwnerFreeze
)

type gpuDrawerCloseState struct {
	active    bool
	start     time.Time
	fullDist  float64
	panelRect image.Rectangle
	list      image.Rectangle
	scroll    int
	maxScroll int
	fadePx    float32
	thumbH    float32
	thumbX0   float32
	thumbX1   float32
	thumbCol  color.RGBA
	top       int
	useFreeze bool
	freezeKey string
	freezeSeq uint64
	underKey  string
}

type gpuRowListState struct {
	key       [32]byte
	rowTops   []int
	rowH      []int
	rowZones  [][]zone
	totalH    int
	maxScroll int
	ring      gpuScrollRing
	anim      gpuScrollAnim
}

func (rl *gpuRowListState) reset(g *gpuUIState, dev interface{ ReleaseFXTexture(uint32) }) {
	rl.key = [32]byte{}
	rl.rowTops, rl.rowH, rl.rowZones = nil, nil, nil
	rl.totalH, rl.maxScroll = 0, 0
	rl.anim.reset()
	rl.ring.reset(g, dev)
}

type gpuUIState struct {
	progGen          uint64
	disabled         uint64 // helper gen where base program compilation failed
	layerBaseOK      bool
	layerOK          bool
	layerTried       uint64
	extraQuadsOK     bool
	extraQuadsTried  uint64
	baseSpecOK       bool
	baseSpecTried    uint64
	turnSpecOK       bool
	turnSpecTried    uint64
	glowOnlyOK       bool
	glowOnlyTried    uint64
	weatherOK        bool
	cueOK            bool
	cueTried         uint64
	glowOK           bool
	glowTried        uint64
	flipOK           bool
	flipTried        uint64
	volOK            bool
	volTried         uint64
	xfadeOK          bool
	xfadeTried       uint64
	dialOK           bool
	dialTried        uint64
	turnVisOK        bool
	turnVisTried     uint64
	camOK            bool
	camTried         uint64
	faceOK           bool
	faceTried        uint64
	overlayOK        bool
	overlayTried     uint64
	prewarmGen       uint64
	prewarmIdx       int
	canvasKind       gpuCanvasKind
	canvasFreshGen   uint64
	canvasFreshSeq   uint64
	canvasFreshSec   int64
	canvasSlideOK    bool
	canvasStatic     bool      // whether the rendered canvas_tex itself came from a calm static clock
	canvasHasSheet   bool      // whether the rendered canvas_tex already contains a modal sheet/popup
	canvasMuted      bool      // mute header state baked into canvas_tex
	canvasUnlitMute  bool      // unlit-mute state baked into canvas_tex
	canvasMicOffSaid bool      // resolved micOffSaid() pill visibility baked into canvas_tex
	canvasLinkDown   string    // linkDown header state baked into canvas_tex
	canvasAddonList  bool      // addonListening header state baked into canvas_tex
	canvasUK         string    // underKey of the page baked into canvas_tex
	canvasMin        time.Time // truncated minute of the rendered canvas_tex (guards minute rollover)
	texOwner         [gpu.FXMaxTextures]fxTexOwner
	evictPinMask     uint32

	drawerWasOpen bool
	dashWasOpen   bool

	drawerClose gpuDrawerCloseState

	// Unified GPU drawer panel (t4), row ring (t5), and backdrop (canvas or t2) state:
	drawerPanelShellKey string
	drawerPanelShell    *image.RGBA
	drawerPanelGen      uint64
	drawerPanelSurfGen  uint64
	drawerPanelRev      uint64
	drawerPanelTab      int
	drawerPanelRect     image.Rectangle
	drawerPanelZones    []zone
	drawerPanelTop      int
	drawerCanvasGen     uint64
	drawerCanvasSeq     uint64
	drawerCanvasBlurGen uint64
	drawerCanvasBlurKey string
	drawerCanvasUK      string
	drawerCanvasAt      time.Time
	drawerCanvasMin     time.Time
	drawerCanvasStatic  bool
	drawerSlideStart    time.Time
	drawerSlideFull     float64
	drawerBGGen         uint64
	drawerBGUnderGen    uint64
	drawerBGRev         uint64
	drawerBGTop         int
	drawerUsedFreeze    bool
	drawerFreezeSeq     uint64
	drawerFreezeUK      string
	drawerFreezeBlurGen uint64
	drawerFreezeBlurKey string
	drawerFreezeBlurUK  string
	drawerFreezeBlurRev uint64
	drawerLastTabAt     time.Time
	drawerLastTab       int
	drawerList          gpuRowListState

	// Cached Settings chrome state (t0) + tiled row ring (t1)
	chromeGen       uint64
	chromeSurfGen   uint64
	chromeKey       string
	chromeStyleKey  string
	chromeShellKey  baseKey
	chromeTexW      int
	chromeTexH      int
	chromeZones     []zone
	chromePortal    image.Rectangle
	chromeTop       int
	settingsSnapKey string
	sheetList       gpuRowListState

	// Cached GPU weather state
	weatherGen       uint64
	weatherFx        skyFx
	weatherDark      bool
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

	turn          gpuTurnState
	dash          gpuDashState
	board         gpuBoardState
	clock         gpuClockState
	picker        gpuPickerState
	library       gpuLibraryState
	volume        gpuVolumeState
	media         gpuMediaState
	controls      gpuControlsState
	sheets        gpuSheetsState
	pages         gpuPagesState
	cam           gpuCameraState
	ytapp         gpuYTAppState
	blur          gpuBlurState
	freeze        gpuFreezeState
	lastLive      gpuLastLiveFrame
	drawerLive    gpuLastLiveFrame
	drawerSnapKey string
	lastLiveSeq   uint64
	overlay       gpuOverlayState
	prof          gpuProfState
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
	g.canvasStatic = false
	g.canvasHasSheet = false
	g.canvasMuted = false
	g.canvasUnlitMute = false
	g.canvasMicOffSaid = false
	g.canvasLinkDown = ""
	g.canvasAddonList = false
	g.canvasUK = ""
	g.canvasMin = time.Time{}
	g.invalidateOverlay()
}

func (g *gpuUIState) setCanvasSheetMeta(hasSheet bool) {
	if g.canvasKind == canvasKindPage {
		g.canvasHasSheet = hasSheet
	}
}

func (g *gpuUIState) setCanvasHeaderMeta(s scene) {
	if g.canvasKind == canvasKindPage {
		g.canvasMuted = s.muted
		g.canvasUnlitMute = s.unlitMute
		g.canvasMicOffSaid = s.micOffSaid()
		g.canvasLinkDown = s.linkDown
		g.canvasAddonList = s.addonListening
	}
}

func (g *gpuUIState) canvasHeaderMatch(s scene) bool {
	return g.canvasMuted == s.muted &&
		g.canvasUnlitMute == s.unlitMute &&
		g.canvasMicOffSaid == s.micOffSaid() &&
		g.canvasLinkDown == s.linkDown &&
		g.canvasAddonList == s.addonListening
}

func (g *gpuUIState) setCanvasUnderKey(s scene, rect image.Rectangle) {
	if g.canvasKind == canvasKindPage && gpuBlurBackdropOK(s) {
		g.canvasUK = underKey(s, rect)
	}
}

func (g *gpuUIState) setCanvasClockMeta(static bool, minute time.Time) {
	if g.canvasKind == canvasKindPage {
		g.canvasStatic = static
		g.canvasMin = minute
	}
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
	g.canvasStatic = false
	g.canvasMin = time.Time{}
}

func (g *gpuUIState) clearCanvasFresh() {
	g.canvasKind = canvasKindNone
	g.canvasFreshGen = 0
	g.canvasFreshSeq = 0
	g.canvasFreshSec = 0
	g.canvasSlideOK = false
	g.canvasStatic = false
	g.canvasHasSheet = false
	g.canvasMin = time.Time{}
}

func (g *gpuUIState) isCanvasFresh(gen, seq uint64) bool {
	return gen != 0 && seq != 0 && g.canvasKind == canvasKindPage && g.canvasFreshGen == gen && g.canvasFreshSeq == seq
}

func (g *gpuUIState) isCanvasCleanPage(gen, seq uint64) bool {
	return g.isCanvasFresh(gen, seq) && !g.canvasHasSheet
}

func (g *gpuUIState) isCanvasSlideOK(gen, seq uint64) bool {
	return g.isCanvasFresh(gen, seq) && g.canvasSlideOK
}

// gpuSlideBackdropOK reports whether a CPU-presented canvas for s is a clean base page (not a
// drawer, sheet, camera, video, modal, overlay, or baked header pill) that tryGPUDrawerSlideIn
// may safely dim and slide a newly opened drawer over.
func gpuSlideBackdropOK(s scene) bool {
	return !s.showDrawer && !s.showSheet && !s.showCamera && !s.showAlert && !s.showCalendar &&
		!s.showCast && !s.showDeck && !s.showRadar && !s.showWeather && !s.headerShown() &&
		s.addonPage == nil && s.ytapp == nil && s.custom.name == "" && s.eq == nil && !gpuBaseBlocked(s)
}

// gpuBlurBackdropOK mirrors gpuSlideBackdropOK for the muted drw0 Kawase-blur path: it allows
// s.headerShown() (the reason Mode B prevented direct canvas sampling), while rejecting forecast,
// radar, calendar, deck, camera, sheets, takeovers, press highlights, and transient overlays.
func gpuBlurBackdropOK(s scene) bool {
	return !s.showDrawer && !s.showSheet && !s.showCamera && !s.showAlert && !s.showCalendar &&
		!s.showCast && !s.showDeck && !s.showRadar && !s.showWeather && !s.press.on &&
		!s.dashSheetUp() && !s.appsPop && !s.volSlider.open &&
		s.addonPage == nil && s.ytapp == nil && s.custom.name == "" && s.eq == nil &&
		!gpuBaseBlocked(s) && !gpuTransientOverlayActive(s)
}

func (g *gpuUIState) shouldSlideDrawer(s scene, gen, seq uint64, opening bool) bool {
	if !opening || s.drawerScroll != 0 || s.press.on || s.headerShown() ||
		gpuOverlayActive(s) || !g.isCanvasSlideOK(gen, seq) {
		return false
	}
	if !g.canvasMin.IsZero() && !g.canvasMin.Equal(s.now.Truncate(time.Minute)) {
		return false
	}
	return true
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
			g.clearLastLive("settings")
			g.settingsSnapKey = ""
			if slot == fxSlotPage {
				g.chromeGen = 0
				g.chromeTexW, g.chromeTexH = 0, 0
			} else if slot == fxSlotStrip {
				g.sheetList.ring.invalidate()
			}
		case fxOwnerSlide:
			if slot == fxSlotDrawer {
				g.drawerPanelGen = 0
				g.drawerClose.active = false
			} else if slot == fxSlotDrawerRow {
				g.drawerList.ring.invalidate()
				g.drawerClose.active = false
			}
		case fxOwnerDrawerBG:
			if slot == fxSlotPageExtra {
				g.drawerBGGen = 0
			}
		case fxOwnerDash:
			switch slot {
			case fxSlotPage:
				g.clearLastLive("dash")
				g.dash.bgGen = 0
				g.dash.lonePicGen = 0
				g.dash.lonePicRef = nil
			case fxSlotStrip:
				g.clearLastLive("dash")
				g.dash.ring.invalidate()
				g.dash.loneOvGen = 0
				g.dash.loneOvHas = false
			case fxSlotDrawer:
				g.dash.picOvGen = 0
				g.dash.picOvKey = ""
			}
		case fxOwnerBoard:
			switch slot {
			case fxSlotPage:
				g.clearLastLive("board")
				g.board.bgGen = 0
			case fxSlotStrip:
				g.clearLastLive("board")
				g.board.ring.invalidate()
			case fxSlotModal:
				g.clearLastLive("board")
				g.board.dockGen = 0
			case fxSlotAux:
				g.clearLastLive("board")
				g.board.blurGen = 0
			}
		case fxOwnerGlow:
			if slot == fxSlotPageExtra {
				g.clock.glowGen = 0
			}
		case fxOwnerFlip:
			if slot == fxSlotStrip {
				g.clock.flipGen = 0
				g.clock.flipActive = false
			}
		case fxOwnerPicker:
			if slot == fxSlotPage || slot == fxSlotDrawer || slot == fxSlotModal {
				g.picker.chromeGen = 0
			} else if slot == fxSlotStrip || slot == fxSlotDrawerRow {
				g.picker.ring.invalidate()
			}
		case fxOwnerLibrary:
			if slot == fxSlotPage {
				g.library.chromeGen = 0
			} else if slot == fxSlotStrip {
				g.library.ring.invalidate()
			}
		case fxOwnerVolume:
			if slot == fxTexOverlay {
				g.volume.gen = 0
			}
		case fxOwnerMedia:
			if slot == fxSlotPage {
				g.media.slideArtKey, g.media.slideArtGen, g.media.slideArtRev = "", 0, 0
			}
			if slot == fxSlotStrip {
				g.media.clearSlideFG()
			}
			if slot == fxSlotPage || slot == fxSlotStrip {
				g.clearLastLive("slide_static")
				g.media.clearSlideStatic()
			}
			g.media.slideGen = 0
			g.media.radarGen = 0
		case fxOwnerControls:
			if slot == fxTexChrome {
				g.controls.gen = 0
			} else if slot == fxSlotDrawer {
				g.controls.climateGen = 0
			}
		case fxOwnerTurnVis:
			g.turn.visGen = 0
		case fxOwnerCamera:
			g.cam.gen, g.cam.frameView, g.cam.frameSeq = 0, 0, 0
		case fxOwnerYTApp:
			if slot == fxSlotPage || slot == fxSlotStrip {
				g.clearLastLive("ytapp")
			}
			g.invalidateYTAppSlot(slot)
		case fxOwnerBlur:
			g.blur.gen = 0
			g.blur.key = ""
		case fxOwnerFreeze:
			g.freeze.gen = 0
			g.freeze.key = ""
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

func (g *gpuUIState) resetDrawer(dev interface{ ReleaseFXTexture(uint32) }) {
	g.clearDrawerLive()
	if g.drawerUsedFreeze || g.drawerCanvasBlurGen != 0 || g.drawerFreezeBlurGen != 0 {
		g.drawerUsedFreeze = false
		g.drawerFreezeSeq = 0
		g.drawerFreezeUK = ""
		g.drawerFreezeBlurGen = 0
		g.drawerFreezeBlurKey = ""
		g.drawerFreezeBlurUK = ""
		g.drawerFreezeBlurRev = 0
		g.drawerCanvasBlurGen = 0
		g.drawerCanvasBlurKey = ""
		g.resetBlur(dev)
		g.resetFreeze(dev)
	}
	g.drawerCanvasSeq = 0
	g.drawerCanvasGen = 0
	g.drawerSlideStart = time.Time{}
	g.drawerClose.active = false
	if g.drawerPanelGen == 0 && g.drawerBGGen == 0 && g.drawerList.ring.gen == 0 &&
		g.texOwner[fxSlotDrawer] != fxOwnerSlide && g.texOwner[fxSlotDrawerRow] != fxOwnerSlide &&
		g.texOwner[fxSlotPageExtra] != fxOwnerDrawerBG {
		return
	}
	g.drawerPanelGen = 0
	g.drawerBGGen = 0
	g.drawerBGUnderGen = 0
	g.drawerList.reset(g, dev)
	if dev != nil {
		g.releaseOwned(dev, fxSlotDrawer, fxOwnerSlide)
		g.releaseOwned(dev, fxSlotPageExtra, fxOwnerDrawerBG)
	}
}

func (g *gpuUIState) resetScroll(dev interface{ ReleaseFXTexture(uint32) }) {
	g.resetDrawer(dev)
	g.clearLastLive("settings")
	g.settingsSnapKey = ""
	if g.freeze.page == gpuPageSettings {
		g.resetFreeze(dev)
	}
	if g.chromeGen == 0 && g.sheetList.ring.gen == 0 &&
		g.texOwner[fxSlotPage] != fxOwnerScroll && g.texOwner[fxSlotStrip] != fxOwnerScroll {
		return
	}
	g.chromeKey = ""
	g.chromeStyleKey = ""
	g.chromeGen = 0
	g.chromeTexW, g.chromeTexH = 0, 0
	g.sheetList.reset(g, dev)
	if dev != nil {
		g.releaseOwned(dev, fxSlotPage, fxOwnerScroll)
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
	g.layerBaseOK, g.layerOK, g.extraQuadsOK, g.weatherOK = false, false, false, false
	g.baseSpecOK, g.turnSpecOK, g.glowOnlyOK = false, false, false
	g.cueOK, g.glowOK, g.flipOK = false, false, false
	g.volOK, g.xfadeOK, g.dialOK, g.turnVisOK, g.camOK, g.faceOK, g.overlayOK = false, false, false, false, false, false, false
	g.layerTried, g.extraQuadsTried, g.baseSpecTried, g.turnSpecTried, g.glowOnlyTried = 0, 0, 0, 0, 0
	g.cueTried, g.glowTried, g.flipTried = 0, 0, 0
	g.volTried, g.xfadeTried, g.dialTried, g.turnVisTried, g.camTried, g.faceTried, g.overlayTried = 0, 0, 0, 0, 0, 0, 0
	g.chromeGen, g.chromeSurfGen, g.weatherGen = 0, 0, 0
	g.chromeTexW, g.chromeTexH = 0, 0
	g.sheetList.ring.invalidate()
	g.drawerList.ring.invalidate()
	g.drawerPanelGen, g.drawerPanelSurfGen, g.drawerPanelRev, g.drawerBGGen, g.drawerBGRev, g.drawerCanvasGen, g.drawerCanvasSeq = 0, 0, 0, 0, 0, 0, 0
	g.drawerCanvasBlurGen, g.drawerCanvasBlurKey = 0, ""
	g.drawerUsedFreeze = false
	g.drawerFreezeSeq = 0
	g.drawerFreezeUK = ""
	g.weatherItemsOK, g.weatherBaseOK, g.forecastBaseOK = false, false, false
	g.turn.reset()
	g.turn.rbBaseOK = false
	g.turn.visGen = 0
	g.dash.bgGen, g.dash.layoutGen, g.dash.slideStart = 0, 0, time.Time{}
	g.dash.lonePicGen, g.dash.lonePicRef, g.dash.loneOvGen, g.dash.picOvGen, g.dash.picWxGen = 0, nil, 0, 0, 0
	g.dash.ring.invalidate()
	g.clock.glowGen, g.clock.flipGen, g.clock.flipActive = 0, 0, false
	g.picker.chromeGen = 0
	g.picker.ring.invalidate()
	g.library.chromeGen, g.library.layoutGen = 0, 0
	g.library.ring.invalidate()
	g.invalidateYTAppSlot(fxSlotPage)
	g.invalidateYTAppSlot(fxSlotStrip)
	g.invalidateYTAppSlot(fxSlotDrawer)
	g.invalidateYTAppSlot(fxSlotDrawerRow)
	g.blur = gpuBlurState{}
	g.freeze = gpuFreezeState{}
	g.lastLive = gpuLastLiveFrame{}
	g.drawerClose.active = false
	g.volume.gen = 0
	g.media.slideGen, g.media.saverGen, g.media.saverBaseOK, g.media.radarGen = 0, 0, false, 0
	g.media.radarProgTried, g.media.radarProgOK, g.media.radarGroundPtr, g.media.radarLayered = 0, false, nil, false
	g.controls.gen, g.controls.climateGen = 0, 0
	g.cam.gen, g.cam.frameView, g.cam.frameSeq = 0, 0, 0
	g.cam.nv12Active, g.cam.nv12OverGen, g.cam.nv12OverKey, g.cam.nv12CanvasSeq = false, 0, "", 0
	g.cam.slotGPU = 0
	g.cam.slotGen = [gpu.MaxVideoSlots]uint32{}
	g.cam.slotSize = [gpu.MaxVideoSlots]int{}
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

	if err := dev.SetFXProgram(fxProgLayerBase, gpu.FXPresent, fxLayerBaseShader); err != nil {
		slog.Warn("gpu ui: layer base shader failed; using CPU", "err", err)
	} else {
		g.layerBaseOK = true
	}
	if g.layerBaseOK {
		if err := dev.SetFXProgram(fxProgWeatherItems, gpu.FXItems, fxWeatherItemsShader); err != nil {
			slog.Warn("gpu ui: weather shader failed; using CPU", "err", err)
		} else {
			g.weatherOK = true
		}
	}
	if !g.layerBaseOK {
		g.disabled = gen
		return 0
	}
	if ev, ok := any(dev).(interface {
		RegisterGPUEvictor(func(needBytes uint64, release func(uint32)) uint64)
	}); ok {
		ev.RegisterGPUEvictor(g.evictOptional)
	}
	g.progGen = gen
	return gen
}

// pinSlots adds mask to evictPinMask and returns a restore callback preserving any outer pins.
func (g *gpuUIState) pinSlots(mask uint32) func() {
	prev := g.evictPinMask
	g.evictPinMask |= mask
	return func() { g.evictPinMask = prev }
}

// evictOptional releases optional cached GPU textures (Kawase blur t7/t8 first, then frozen t3
// snapshot) when unified memory admission needs headroom, skipping any slot pinned by an active
// in-progress allocation/pass. Uses the lock-safe release callback so yieldMu is never re-entered.
func (g *gpuUIState) evictOptional(needBytes uint64, release func(uint32)) uint64 {
	var freed uint64
	if (g.evictPinMask & ((1 << fxSlotBlurA) | (1 << fxSlotBlurB))) == 0 {
		if g.texOwner[fxSlotBlurA] == fxOwnerBlur || g.texOwner[fxSlotBlurB] == fxOwnerBlur {
			est := uint64(max(g.blur.w, 1)*max(g.blur.h, 1)*4) * 2
			if g.texOwner[fxSlotBlurA] == fxOwnerBlur {
				release(fxSlotBlurA)
				g.texOwner[fxSlotBlurA] = fxOwnerNone
			}
			if g.texOwner[fxSlotBlurB] == fxOwnerBlur {
				release(fxSlotBlurB)
				g.texOwner[fxSlotBlurB] = fxOwnerNone
			}
			g.blur.gen, g.blur.key, g.blur.w, g.blur.h, g.blur.texRevA, g.blur.texRevB = 0, "", 0, 0, 0, 0
			freed += est
		}
	}
	if freed >= needBytes {
		return freed
	}
	if (g.evictPinMask & (1 << fxSlotFrozen)) == 0 {
		if g.texOwner[fxSlotFrozen] == fxOwnerFreeze {
			est := uint64(max(g.freeze.w, 1) * max(g.freeze.h, 1) * 4)
			release(fxSlotFrozen)
			g.texOwner[fxSlotFrozen] = fxOwnerNone
			g.freeze.gen, g.freeze.liveSeq, g.freeze.key, g.freeze.page, g.freeze.source, g.freeze.w, g.freeze.h, g.freeze.top, g.freeze.texRev = 0, 0, "", gpuPageNone, "", 0, 0, 0, 0
			freed += est
		}
	}
	return freed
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
// drawer slide-in, voice turn, volume change or dashboard open never hits a cold shader compile hitch.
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
		g.ensureLayerRuntime(dev)
	case 2:
		g.ensureOverlayProgram(dev)
	case 3:
		g.ensureCueProgram(dev)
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
		g.ensureExtraQuadsV2(dev)
	case 13:
		g.ensureSpecializedBaseV2(dev)
	case 14:
		g.ensureSpecializedTurnV2(dev)
	case 15:
		g.ensureGlowOnlyV2(dev)
	case 16:
		g.ensureBoardSurfaceProgram(dev)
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
	r.setLongerAt(image.Rectangle{})
	r.setPopupAt(image.Rectangle{})
	r.setPortalPill(portalPill)
	r.reviewPages.Store(0)
	r.reviewAt.Store(0)
	r.ytappDrawn.Store(ytappActive)
	r.appsDrawn.Store(false)
	if clearAlerts {
		r.clearAlertTaps()
		r.setTimersAt(image.Rectangle{})
	}
}

// clearStaleGPUPageZones mirrors the non-overlay page-zone clearing at the top of renderer.draw(s)
// for frames presented on the GPU path (which bypasses renderer.draw). Without this, leaving a
// CPU-drawn page (such as an add-on's page) directly onto a GPU-drawn page (e.g. Local Dashboard
// or Glow clock) leaves r.addon.pageAt.id set and hijacks all subsequent taps/swipes into
// addonGesture.
func (r *renderer) clearStaleGPUPageZones(s scene) {
	r.addonClear(s)
	if s.ytapp == nil {
		r.zmu.Lock()
		r.ytZones = ytAppZones{}
		r.zmu.Unlock()
	}
	if !s.showDeck {
		r.zmu.Lock()
		r.deckZones = nil
		r.deckClose = image.Rectangle{}
		r.zmu.Unlock()
	}
	if !s.showVideo {
		r.zmu.Lock()
		r.videoZones = nil
		r.zmu.Unlock()
	}
	if !s.showCamera {
		r.drawnSound, r.drawnTalk, r.drawnButtons = image.Rectangle{}, image.Rectangle{}, nil
		r.publishCameraTaps()
	}
}

// tryGPUUI accelerates Settings/Drawer scrolling, Drawer 60 fps slide-in, Drawn Dashboard
// scrolling, Glow clock, Cue voice-turn light and Forecast weather animations on the GPU using
// OP_FX_*. Returns (nextWait, true) when handled; false falls back cleanly to CPU.
func (d *Display) tryGPUUI(s scene, now time.Time) (next time.Duration, ok bool) {
	plain := gpuFramePlain(s)
	defer func() {
		if ok {
			d.shotPlain = plain
			if d.r != nil {
				d.r.clearStaleGPUPageZones(s)
				if !s.showCamera {
					d.gpuUI.cam.ovKey = ""
					d.gpuUI.cam.nv12OverKey = ""
				}
			}
		} else if plain && d.dev != nil {
			w, h := d.dev.Size()
			applySkinFilter(d.dev, w, h)
		}
	}()
	// Track drawer and dashboard open/close transitions before every early return (including shots
	// and blockers) so a panel opened while blocked never replays a slide when the blocker clears.
	openingDrawer := s.showDrawer && !d.gpuUI.drawerWasOpen
	closingDrawer := !s.showDrawer && d.gpuUI.drawerWasOpen
	d.gpuUI.drawerWasOpen = s.showDrawer
	openingDash := s.showDash && !d.gpuUI.dashWasOpen
	d.gpuUI.dashWasOpen = s.showDash

	if s.showDrawer {
		d.gpuUI.drawerClose.active = false
	}
	if d.dev == nil || d.r == nil || len(d.shots) > 0 {
		d.gpuUI.drawerClose.active = false
		return 0, false
	}
	if plain {
		unskinned(d.dev, true)
	}
	if next, ok := d.tryGPUVolume(s, now); ok {
		d.gpuUI.drawerClose.active = false
		d.gpuUI.prof.lastPath = "volume"
		return next, true
	}
	if next, ok := d.tryGPUAppsPopup(s, now); ok {
		d.gpuUI.drawerClose.active = false
		d.gpuUI.prof.lastPath = "apps_pop"
		return next, true
	}
	if next, ok := d.tryGPUCueFX(s, now, true); ok {
		d.gpuUI.drawerClose.active = false
		d.gpuUI.prof.lastPath = "cue"
		return next, true
	}
	if next, ok := d.tryGPURainbow(s, now); ok {
		d.gpuUI.drawerClose.active = false
		d.gpuUI.prof.lastPath = "rainbow"
		return next, true
	}
	if next, ok := d.tryGPUFaceTurn(s, now); ok {
		d.gpuUI.drawerClose.active = false
		d.gpuUI.prof.lastPath = "face_turn"
		return next, true
	}
	if next, ok := d.tryGPUTurnVis(s, now); ok {
		d.gpuUI.drawerClose.active = false
		d.gpuUI.prof.lastPath = "turn_vis"
		return next, true
	}
	if !s.showSheet && !s.showDrawer {
		// Evaluate drawer close slide-out BEFORE resetScroll (which calls resetDrawer and releases
		// t4/t5 + clears drawerCanvasSeq). While the 100 ms slide-out runs, keep t4/t5 live.
		if closingDrawer && d.canStartDrawerClose(s, now) {
			d.gpuUI.drawerClose.active = true
			d.gpuUI.drawerClose.start = now
		}
		if d.gpuUI.drawerClose.active {
			if next, ok := d.tryGPUDrawerClose(s, now); ok {
				d.gpuUI.prof.lastPath = "drawer_close"
				return next, true
			}
			d.gpuUI.drawerClose.active = false
		}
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
		if next, ok := d.tryGPUDashboard(s, now, openingDash); ok {
			d.gpuUI.prof.lastPath = "dash"
			return next, true
		}
		if next, ok := d.tryGPUCalendar(s, now); ok {
			d.gpuUI.prof.lastPath = "calendar"
			return next, true
		}
		if next, ok := d.tryGPUAlert(s, now); ok {
			d.gpuUI.prof.lastPath = "alert"
			return next, true
		}
		if next, ok := d.tryGPUDeck(s, now); ok {
			d.gpuUI.prof.lastPath = "deck"
			return next, true
		}
		if next, ok := d.tryGPUNowPlaying(s, now); ok {
			d.gpuUI.prof.lastPath = "nowplaying"
			return next, true
		}
		if s.showWeather && !gpuTakeoverBlocked(s) && s.ytapp == nil && !s.showCamera && !s.showAlert &&
			!s.showCalendar && s.addonPage == nil && s.custom.name == "" && !s.showCast && !s.showDeck && !s.showRadar {
			if s.sky == fxCloudy {
				d.gpuUI.forecastBaseOK = false
				if next, ok := d.tryGPUWeatherCloudy(s, now); ok {
					d.gpuUI.resetMedia(d.dev)
					d.gpuUI.prof.lastPath = "wx_cloudy"
					return next, true
				}
			}
			if !gpuOverlayActive(s) && gpuWeatherForecastSupported(s.sky) {
				d.gpuUI.resetPages(d.dev)
				if next, ok := d.tryGPUWeatherForecast(s, now); ok {
					d.gpuUI.resetMedia(d.dev)
					d.gpuUI.prof.lastPath = "wx_forecast"
					return next, true
				}
				// If the animated forecast shader failed or is disabled, fall back to CPU rather
				// than presenting a still sky via tryGPUWeatherPage.
				d.gpuUI.forecastBaseOK = false
				return 0, false
			}
			d.gpuUI.forecastBaseOK = false
			if next, ok := d.tryGPUWeatherPage(s, now); ok {
				d.gpuUI.resetMedia(d.dev)
				d.gpuUI.prof.lastPath = "wx_page"
				return next, true
			}
		}
		d.gpuUI.resetPages(d.dev)
		if next, ok := d.tryGPUGlowClock(s, now); ok {
			d.gpuUI.prof.lastPath = "glow"
			return next, true
		}
		if next, ok := d.tryGPUSunrise(s, now); ok {
			d.gpuUI.prof.lastPath = "sunrise"
			return next, true
		}
		if next, ok := d.tryGPUSlideshowCrossfade(s, now); ok {
			d.gpuUI.prof.lastPath = "slide_xfade"
			return next, true
		}
		if next, ok := d.tryGPUSlideshowStatic(s, now); ok {
			d.gpuUI.prof.lastPath = "slide_static"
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
		d.gpuUI.forecastBaseOK = false
		return 0, false
	}
	d.gpuUI.forecastBaseOK = false
	if s.showSheet {
		d.gpuUI.resetDrawer(d.dev)
		d.gpuUI.resetYTApp(d.dev)
		d.gpuUI.resetDash(d.dev)
		d.gpuUI.resetBoard(d.dev)
		d.gpuUI.resetLibrary(d.dev)
		d.gpuUI.resetControls(d.dev)
		d.gpuUI.resetPages(d.dev)
		d.gpuUI.resetCamera(d.dev)
		d.gpuUI.resetMedia(d.dev)
		d.releaseGlow(d.dev)
		d.releaseFlip(d.dev)
	} else {
		// Drawer uses dedicated slots t4/t5 (and optional t2/t3/t8 backdrop), leaving YouTube,
		// Dashboard, Now Playing, and Photo Clock hot long enough for snapshotLivePageToT3 -> Kawase blur (<1 ms).
		d.gpuUI.resetControls(d.dev)
		if !s.nowPlaying {
			d.gpuUI.resetPages(d.dev)
		}
		d.gpuUI.resetCamera(d.dev)
		if d.drawerLiveSource(s) != "slide_static" {
			d.gpuUI.resetMedia(d.dev)
		}
		d.releaseGlow(d.dev)
		d.releaseFlip(d.dev)
	}
	if gpuTakeoverBlocked(s) || s.ytapp != nil {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 {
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
		d.gpuUI.clearDrawerLive()
		d.gpuUI.resetPages(d.dev)
		d.gpuUI.resetMedia(d.dev)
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

// drawerUnderStatic positively identifies calm idle clock scenes with no per-second elements
// (no timers, active call, blinking C64/BASIC cursor, screensaver countdown, add-on cards,
// moving weather/glow/analog/binary clocks, photo crossfade, or flip animation), allowing the
// cached backdrop to stay on GPU until the minute rolls over or up to 15 s.
func drawerUnderStatic(s scene, r *renderer, now time.Time) bool {
	if s.phase != "idle" || s.showDash || s.showWeather || s.showRadar || s.showCalendar || s.showDeck ||
		s.nowPlaying || s.sunrise > 0 || s.eq != nil || s.addonPage != nil || s.addonFace != nil ||
		s.addonCard != nil || s.custom.name != "" || s.slideshowScreensaver != nil || s.redClock ||
		s.style.named != "" || len(s.alerts.Here) > 0 || len(runningTimers(s)) > 0 || s.call.Phase != phone.Idle {
		return false
	}
	if s.artFx != fxNone && !s.artFx.calm() {
		return false
	}
	if sk := skin(); sk == skinC64 || sk == skinBASIC {
		return false
	}
	switch s.style.style() {
	case styleWeather, styleClassic, styleBig, styleStack, styleOverlap, styleWords, styleFlip, styleLED, styleNixie:
	default:
		return false
	}
	if r != nil && r.flipBusy(now) {
		return false
	}
	if s.slideshow != nil && home.Get().SlideshowTransitioning() {
		return false
	}
	return true
}

// tryGPUDrawerUnified handles the entire GPU Drawer lifecycle via the Unified GPU Layer Runtime:
// dedicated t4 panel chrome + t5 2x-viewport tiled row ring (leaving YouTube/Dashboard/Settings
// hot in t0/t1!), 100 ms 60 fps slide-in over canvas_tex, direct-paint punched t2 backdrop,
// 64 px partial tab-strip uploads, 1:1 finger tracking, and Mode B overlays/header.
func (d *Display) tryGPUDrawerUnified(s scene, now time.Time, openingDrawer bool) (wait time.Duration, ok bool) {
	defer func() {
		if !ok {
			d.gpuUI.clearDrawerLive()
		}
	}()
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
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
	pad := r.s(36)
	panelRect := image.Rect(max(panel.Min.X-pad, 0), 0, r.w, r.h)
	list := image.Rect(panel.Min.X, panel.Min.Y+r.headerH(), panel.Max.X, panel.Max.Y-r.s(8))

	if d.gpuUI.drawerLastTab != s.drawerTab {
		d.gpuUI.drawerLastTab = s.drawerTab
		d.gpuUI.drawerLastTabAt = now
	}

	modeBHeader := s.headerShown()
	modeBWanted := gpuOverlayActive(s) || modeBHeader
	ukey := underKey(s, r.dst.Rect)
	var useCanvasBG, useFreezeBG bool
	var freezeKey string
	var slideDist, slideDur, slideRem, slideElapsed float32
	var baseMode float32 = fxBaseModeT2
	var baseProg uint32 = fxProgLayerBase
	var baseReads uint32
	dim0, dim1, dimDur := float32(1), float32(1), float32(0)
	bgTop := 224

	// On v2 helpers (Caps().ItemsToTex), opening the Drawer over a live GPU Dashboard flattens
	// t0+t1 directly into t3 (<0.5 ms, 0 CPU redraw). Opening and closing slides animate over sharp
	// t3 so the un-dim meets the live page seamlessly; once settled at peak dim, the backdrop uses
	// the cached 1/4-res Kawase blur in t8.
	var freezeSeq uint64
	var freezeUK string
	if liveSrc := d.drawerLiveSource(s); liveSrc != "" {
		if snapKey, ok := d.snapshotLivePageToT3(gen, liveSrc); ok {
			useFreezeBG = true
			d.gpuUI.drawerUsedFreeze = true
			freezeKey = snapKey
			freezeSeq = d.gpuUI.freeze.liveSeq
			// Capture the base page identity + dashPath once at freeze time so theme/view changes
			// while Drawer is open skip the close slide instead of un-dimming a stale snapshot.
			if d.gpuUI.drawerFreezeSeq != freezeSeq || d.gpuUI.drawerFreezeUK == "" {
				d.gpuUI.drawerFreezeSeq = freezeSeq
				d.gpuUI.drawerFreezeUK = ukey + "|p:" + s.dashPath
			}
			freezeUK = d.gpuUI.drawerFreezeUK
			bgTop = d.gpuUI.freeze.top
			if openingDrawer && s.drawerScroll == 0 && !s.press.on {
				d.gpuUI.drawerSlideStart = now
				d.gpuUI.drawerSlideFull = float64(r.w - panelRect.Min.X)
			}
			dim0, dim1 = float32(1-underDim), float32(1-underDim)
			if !d.gpuUI.drawerSlideStart.IsZero() {
				fullDur := float64(fxDrawerSlideMs) / 1000.0
				elapsed := now.Sub(d.gpuUI.drawerSlideStart).Seconds()
				if elapsed >= 0 && elapsed < fullDur-0.012 {
					slideElapsed = float32(elapsed)
					slideDist = float32(d.gpuUI.drawerSlideFull)
					slideDur = float32(fullDur)
					slideRem = float32(fullDur - elapsed)
					dim0, dim1, dimDur = 1, float32(1-underDim), slideDur
				} else {
					d.gpuUI.drawerSlideStart = time.Time{}
				}
			}
			// Keep sharp t3 during the opening dim glide; switch to blurred t8 at peak dim once settled.
			if slideDist == 0 && d.gpuUI.prepareKawaseBlur(d.dev, "drw3|"+snapKey, 4.0, 1<<fxSlotFrozen, r.w, r.h, 1.0) {
				baseProg = fxProgBlurBase
				baseReads = 1 << fxSlotBlurB
				d.gpuUI.drawerFreezeBlurGen = gen
				d.gpuUI.drawerFreezeBlurKey = "drw3|" + snapKey
				d.gpuUI.drawerFreezeBlurUK = fmt.Sprintf("%s|%s|%v", ukey, drawerLiveContentKey(s, r), r.lookKey())
				if revs, hasRevs := slotRevsOf(d.dev); hasRevs {
					d.gpuUI.drawerFreezeBlurRev = revs[fxSlotBlurB]
				} else {
					d.gpuUI.drawerFreezeBlurRev = 0
				}
			} else {
				baseMode = fxBaseModeT3
				baseReads = 1 << fxSlotFrozen
			}
		}
	}

	// If a scrollable Drawer picker temporarily displaced the underlying page's t1 (preventing
	// re-flattening t0+t1 -> t3), reuse the already-cached Kawase-blurred t8 backdrop directly as
	// long as the underlying page content, lookKey, and t8 slot revision haven't changed.
	if !useFreezeBG && d.gpuUI.drawerFreezeBlurGen == gen && d.gpuUI.drawerFreezeBlurKey != "" &&
		d.gpuUI.blurSlotLive(d.dev, gen) &&
		d.gpuUI.blur.key == d.gpuUI.drawerFreezeBlurKey &&
		d.gpuUI.drawerFreezeBlurUK == fmt.Sprintf("%s|%s|%v", ukey, drawerLiveContentKey(s, r), r.lookKey()) {
		revs, hasRevs := slotRevsOf(d.dev)
		if !hasRevs || (d.gpuUI.drawerFreezeBlurRev != 0 && revs[fxSlotBlurB] == d.gpuUI.drawerFreezeBlurRev) {
			useFreezeBG = true
			baseProg = fxProgBlurBase
			baseReads = 1 << fxSlotBlurB
			dim0, dim1 = float32(1-underDim), float32(1-underDim)
			bgTop = max(d.gpuUI.freeze.top, 180)
		}
	}

	if !useFreezeBG {
		useCanvasBlur := false
		if modeBWanted {
			d.gpuUI.drawerCanvasSeq = 0
			d.gpuUI.drawerSlideStart = time.Time{}
			// When Mode B (e.g. mic_off header or timers) prevents sampling canvas_tex directly,
			// Kawase-blur the fresh page canvas into t8 on GPU (<1 ms) instead of falling back to
			// 529 ms CPU blurQuarterRes — only when both underKey and minute match the drawer's scene!
			if openingDrawer && d.gpuUI.isCanvasCleanPage(gen, d.dev.CanvasSeq()) &&
				d.gpuUI.canvasHeaderMatch(s) &&
				d.gpuUI.canvasUK != "" && d.gpuUI.canvasUK == ukey &&
				!d.gpuUI.canvasMin.IsZero() && d.gpuUI.canvasMin.Equal(s.now.Truncate(time.Minute)) {
				bkey := fmt.Sprintf("drw0|%d|%d", gen, d.dev.CanvasSeq())
				if d.gpuUI.prepareKawaseBlur(d.dev, bkey, 0.0, 0, r.w, r.h, 1.0) {
					d.gpuUI.drawerCanvasBlurGen = gen
					d.gpuUI.drawerCanvasBlurKey = bkey
					d.gpuUI.drawerCanvasUK = ukey
					d.gpuUI.drawerCanvasAt = now
					canvasMin := d.gpuUI.canvasMin
					if canvasMin.IsZero() {
						canvasMin = s.now.Truncate(time.Minute)
					}
					d.gpuUI.drawerCanvasMin = canvasMin
					d.gpuUI.drawerCanvasStatic = d.gpuUI.canvasStatic && !d.gpuUI.canvasMin.IsZero() &&
						d.gpuUI.canvasMin.Equal(s.now.Truncate(time.Minute)) && drawerUnderStatic(s, r, now)
					d.gpuUI.clearCanvasFresh()
					useCanvasBlur = true
					baseProg = fxProgBlurBase
					baseReads = 1 << fxSlotBlurB
					dim0, dim1 = float32(1-underDim), float32(1-underDim)
				}
			}
			if !useCanvasBlur {
				staticUnder := drawerUnderStatic(s, r, now)
				canvasWindow := 5 * time.Second
				if staticUnder && d.gpuUI.drawerCanvasStatic {
					canvasWindow = 15 * time.Second
				}
				if d.gpuUI.drawerCanvasBlurGen == gen && d.gpuUI.drawerCanvasBlurKey != "" &&
					d.gpuUI.blurSlotLive(d.dev, gen) &&
					d.gpuUI.blur.key == d.gpuUI.drawerCanvasBlurKey &&
					d.gpuUI.drawerCanvasUK == ukey &&
					!now.Before(d.gpuUI.drawerCanvasAt) && now.Sub(d.gpuUI.drawerCanvasAt) < canvasWindow &&
					s.now.Truncate(time.Minute) == d.gpuUI.drawerCanvasMin {
					useCanvasBlur = true
					baseProg = fxProgBlurBase
					baseReads = 1 << fxSlotBlurB
					dim0, dim1 = float32(1-underDim), float32(1-underDim)
				} else {
					d.gpuUI.drawerCanvasBlurGen = 0
					d.gpuUI.drawerCanvasBlurKey = ""
				}
			}
		} else if openingDrawer {
			d.gpuUI.drawerCanvasBlurGen = 0
			d.gpuUI.drawerCanvasBlurKey = ""
			if d.gpuUI.shouldSlideDrawer(s, gen, d.dev.CanvasSeq(), true) {
				d.gpuUI.drawerCanvasGen = gen
				d.gpuUI.drawerCanvasSeq = d.dev.CanvasSeq()
				d.gpuUI.drawerCanvasUK = ukey
				d.gpuUI.drawerCanvasAt = now
				canvasMin := d.gpuUI.canvasMin
				if canvasMin.IsZero() {
					canvasMin = s.now.Truncate(time.Minute)
				}
				d.gpuUI.drawerCanvasMin = canvasMin
				d.gpuUI.drawerCanvasStatic = d.gpuUI.canvasStatic && !d.gpuUI.canvasMin.IsZero() &&
					d.gpuUI.canvasMin.Equal(s.now.Truncate(time.Minute)) && drawerUnderStatic(s, r, now)
				d.gpuUI.drawerSlideStart = now
				d.gpuUI.drawerSlideFull = float64(r.w - panelRect.Min.X)
				d.gpuUI.clearCanvasFresh()
				useCanvasBG = true
				slideDist = float32(r.w - panelRect.Min.X)
				slideDur = float32(fxDrawerSlideMs) / 1000.0
				slideRem = slideDur
				dim0, dim1, dimDur = 1, float32(1-underDim), slideDur
			} else {
				d.gpuUI.drawerCanvasSeq = 0
				d.gpuUI.drawerSlideStart = time.Time{}
			}
		}
		if !useCanvasBG && !useCanvasBlur {
			staticUnder := drawerUnderStatic(s, r, now)
			canvasWindow := 5 * time.Second
			if staticUnder && d.gpuUI.drawerCanvasStatic {
				canvasWindow = 15 * time.Second
			}
			if !modeBWanted && d.gpuUI.drawerCanvasGen == gen && d.gpuUI.drawerCanvasSeq != 0 &&
				d.dev.CanvasSeq() == d.gpuUI.drawerCanvasSeq && d.gpuUI.drawerCanvasUK == ukey &&
				!now.Before(d.gpuUI.drawerCanvasAt) && now.Sub(d.gpuUI.drawerCanvasAt) < canvasWindow &&
				s.now.Truncate(time.Minute) == d.gpuUI.drawerCanvasMin {
				useCanvasBG = true
				dim0, dim1 = float32(1-underDim), float32(1-underDim)
				if !d.gpuUI.drawerSlideStart.IsZero() {
					fullDur := float64(fxDrawerSlideMs) / 1000.0
					elapsed := now.Sub(d.gpuUI.drawerSlideStart).Seconds()
					if elapsed >= 0 && elapsed < fullDur-0.012 {
						slideElapsed = float32(elapsed)
						slideDist = float32(d.gpuUI.drawerSlideFull)
						slideDur = float32(fullDur)
						slideRem = float32(fullDur - elapsed)
						dim0, dim1, dimDur = 1, float32(1-underDim), slideDur
					} else {
						d.gpuUI.drawerSlideStart = time.Time{}
					}
				}
			} else {
				d.gpuUI.drawerCanvasSeq = 0
				d.gpuUI.drawerCanvasStatic = false
				d.gpuUI.drawerSlideStart = time.Time{}
				underWindow := underFor
				interacting := s.press.on ||
					(!d.gpuUI.drawerList.anim.at.IsZero() && now.Sub(d.gpuUI.drawerList.anim.at) < 1500*time.Millisecond) ||
					(!d.gpuUI.drawerLastTabAt.IsZero() && now.Sub(d.gpuUI.drawerLastTabAt) < 1500*time.Millisecond)
				if interacting {
					underWindow = 5 * time.Second
				}
				if staticUnder && r.under.static && s.now.Truncate(time.Minute) == r.under.at.Truncate(time.Minute) {
					underWindow = 15 * time.Second
				}
				if r.under.gen == 0 || r.under.key != ukey || len(r.under.pix) != len(r.dst.Pix) ||
					now.Before(r.under.at) || now.Sub(r.under.at) >= underWindow {
					return 0, false
				}
				revsBG, hasRevsBG := slotRevsOf(d.dev)
				if d.gpuUI.drawerBGGen != gen || d.gpuUI.drawerBGUnderGen != r.under.gen ||
					d.gpuUI.texOwner[fxSlotPageExtra] != fxOwnerDrawerBG ||
					(hasRevsBG && (d.gpuUI.drawerBGRev == 0 || revsBG[fxSlotPageExtra] != d.gpuUI.drawerBGRev)) {
					var btop int
					err := d.gpuUI.paintOwnedSurface(d.dev, fxSlotPageExtra, fxOwnerDrawerBG, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
						copy(dst.Pix, r.under.pix)
						btop = brightestRGBAFast(dst)
						return 0, 0, true
					})
					if err != nil {
						slog.Warn("gpu ui: drawer backdrop surface paint failed", "err", err)
						return 0, false
					}
					d.gpuUI.drawerBGGen = gen
					d.gpuUI.drawerBGUnderGen = r.under.gen
					d.gpuUI.drawerBGTop = btop
					if postRevs, ok := slotRevsOf(d.dev); ok {
						d.gpuUI.drawerBGRev = postRevs[fxSlotPageExtra]
					} else {
						d.gpuUI.drawerBGRev = 0
					}
				}
				bgTop = d.gpuUI.drawerBGTop
				baseMode = fxBaseModeT2
				baseReads = 1 << fxSlotPageExtra
				// If Drawer originally opened with GPU Kawase blur (e.g. Now Playing) and a track
				// or content change refreshed r.under via CPU, restore the 1/4-res Kawase frost
				// from t2 into t8 (<0.5 ms, dim=1 since r.under is already dimmed by underDim).
				if d.gpuUI.drawerUsedFreeze && slideDist == 0 &&
					d.gpuUI.prepareKawaseBlur(d.dev, fmt.Sprintf("drw2|%d|%d", gen, r.under.gen), 2.0, 1<<fxSlotPageExtra, r.w, r.h, 1.0) {
					baseProg = fxProgBlurBase
					baseReads = 1 << fxSlotBlurB
				}
			}
		}
		if useCanvasBG {
			baseMode = fxBaseModeCanvas
			baseReads = 0
		}
	}

	// Pin the selected backdrop slots (t3/t7/t8/t2) across drawer chrome/list allocations until
	// presentGPULayerFrame completes so memory-pressure eviction cannot shrink the active backdrop.
	if baseReads != 0 {
		defer d.gpuUI.pinSlots(baseReads | (1 << fxSlotFrozen) | (1 << fxSlotBlurA) | (1 << fxSlotBlurB))()
	}

	// Build or incrementally update premultiplied drawer panel chrome in dedicated slot t4.
	ids := shownTabIDs()
	var tabsMask uint8
	for _, id := range ids {
		tabsMask |= 1 << uint(id)
	}
	styleKey := fmt.Sprintf("drawer|%v", r.lookKey())
	shellKey := fmt.Sprintf("%s|%d", styleKey, tabsMask)

	ipad := r.s(22)
	seg := image.Rect(panel.Min.X+ipad, panel.Min.Y+r.s(18), panel.Min.X+ipad+r.drawerSeg(), panel.Min.Y+r.s(64))

	revsPanel, hasRevsPanel := slotRevsOf(d.dev)
	panelHot := d.gpuUI.drawerPanelGen == gen && d.gpuUI.drawerPanelSurfGen != 0 &&
		d.gpuUI.drawerPanelShellKey == shellKey &&
		d.gpuUI.texOwner[fxSlotDrawer] == fxOwnerSlide && d.gpuUI.drawerPanelRect == panelRect &&
		d.gpuUI.drawerPanelShell != nil && d.gpuUI.drawerPanelShell.Rect == panelRect &&
		(!hasRevsPanel || (d.gpuUI.drawerPanelRev != 0 && revsPanel[fxSlotDrawer] == d.gpuUI.drawerPanelRev))

	needFullPanel := !panelHot
	if panelHot && d.gpuUI.drawerPanelTab != s.drawerTab {
		// Fast tab switch: restore only the ~64 px tab strip band from drawerPanelShell directly
		// into t4 memfd and partial-upload (~190 KB), re-punching t4 afterward.
		tabY0 := max(seg.Min.Y-r.s(12), panelRect.Min.Y)
		tabY1 := min(seg.Max.Y+r.s(14), panelRect.Max.Y)
		var ttop int
		_, err := d.dev.PaintFXSurfaceRowsGen(fxSlotDrawer, d.gpuUI.drawerPanelSurfGen, panelRect.Dx(), panelRect.Dy(), panelRect, false, true, func(dst *image.RGBA) (int, int, bool) {
			copyRectRows(dst, d.gpuUI.drawerPanelShell, panelRect.Min.X, panelRect.Max.X, tabY0, tabY1)
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.drawDrawerTabsInto(panel, seg, ids, s.drawerTab)
			ttop = brightestRGBARows(dst, tabY0-panelRect.Min.Y, tabY1-panelRect.Min.Y)
			r.dst = origDst
			r.press = origPress
			return tabY0 - panelRect.Min.Y, tabY1 - panelRect.Min.Y, true
		})
		if errors.Is(err, gpu.ErrSurfaceLost) {
			needFullPanel = true
		} else if err != nil {
			slog.Warn("gpu ui: drawer tab partial paint failed", "err", err)
			if d.gpuUI.texOwner[fxSlotDrawer] == fxOwnerSlide {
				d.gpuUI.texOwner[fxSlotDrawer] = fxOwnerNone
			}
			d.gpuUI.drawerPanelGen = 0
			d.gpuUI.drawerPanelSurfGen = 0
			return 0, false
		} else {
			d.gpuUI.drawerPanelTab = s.drawerTab
			d.gpuUI.drawerPanelTop = max(d.gpuUI.drawerPanelTop, ttop)
			if postRevs, ok := slotRevsOf(d.dev); ok {
				d.gpuUI.drawerPanelRev = postRevs[fxSlotDrawer]
			} else {
				d.gpuUI.drawerPanelRev = 0
			}
		}
	}
	if needFullPanel {
		if d.gpuUI.drawerPanelShellKey != shellKey || d.gpuUI.drawerPanelShell == nil || d.gpuUI.drawerPanelShell.Rect != panelRect {
			if d.gpuUI.drawerPanelShell == nil || d.gpuUI.drawerPanelShell.Rect != panelRect {
				d.gpuUI.drawerPanelShell = image.NewRGBA(panelRect)
				d.dev.ReportGPURetainedBytes(uint64(len(d.gpuUI.drawerPanelShell.Pix)))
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
		var ptop int
		surfGen, err := d.gpuUI.paintOwnedSurfaceGen(d.dev, fxSlotDrawer, fxOwnerSlide, panelRect.Dx(), panelRect.Dy(), panelRect, false, true, func(dst *image.RGBA) (int, int, bool) {
			copy(dst.Pix, d.gpuUI.drawerPanelShell.Pix)
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.drawDrawerTabsInto(panel, seg, ids, s.drawerTab)
			ptop = brightestRGBAFast(dst)
			r.dst = origDst
			r.press = origPress
			return 0, 0, true
		})
		if err != nil {
			slog.Warn("gpu ui: drawer panel surface paint failed", "err", err)
			return 0, false
		}
		d.gpuUI.drawerPanelGen = gen
		d.gpuUI.drawerPanelSurfGen = surfGen
		d.gpuUI.drawerPanelTab = s.drawerTab
		d.gpuUI.drawerPanelRect = panelRect
		d.gpuUI.drawerPanelTop = ptop
		if postRevs, ok := slotRevsOf(d.dev); ok {
			d.gpuUI.drawerPanelRev = postRevs[fxSlotDrawer]
		} else {
			d.gpuUI.drawerPanelRev = 0
		}
	}

	// Sync drawer tiled row ring in dedicated slot t5 (drawer scrolls by SwipeUp/Down notches).
	scroll, fromScroll, scrollDur, everyMs, untilMs, ok := d.syncRowListRing(
		&d.gpuUI.drawerList, gen, fxSlotDrawerRow, fxOwnerSlide,
		styleKey, panel, list, rows, note, s.drawerScroll, surface(2), false, now,
	)
	if !ok {
		return 0, false
	}
	dl := &d.gpuUI.drawerList
	// Guard against unexpected backdrop loss before submitting.
	if (baseReads&(1<<fxSlotBlurB)) != 0 && d.gpuUI.texOwner[fxSlotBlurB] != fxOwnerBlur {
		return 0, false
	}
	if (baseReads&(1<<fxSlotFrozen)) != 0 && d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		return 0, false
	}
	if (baseReads&(1<<fxSlotPageExtra)) != 0 && d.gpuUI.texOwner[fxSlotPageExtra] != fxOwnerDrawerBG {
		return 0, false
	}
	animAt := time.Now()
	anim := newGPUAnimTouch(list, fromScroll, scroll, scrollDur, animAt, slideDist, slideDur, slideElapsed)
	pressRect, pressAlpha, pressWake := d.publishRowListZones(dl, d.gpuUI.drawerPanelZones, list, scroll, anim, s.press, animAt, false)

	if slideDist > 0 {
		everyMs = fxScrollStepMs
		untilMs = uint32(slideRem*1000) + fxScrollSlackMs
	}

	panelQuads := [][12]float32{{
		float32(panelRect.Min.X), float32(panelRect.Min.Y), float32(panelRect.Max.X), float32(panelRect.Max.Y),
		0, 0, float32(panelRect.Dx()), float32(panelRect.Dy()),
		float32(fxQuadFlagSlide), 1, 0, 0,
	}}
	rowQuads := dl.ring.tileQuads(list, fromScroll, float64(scroll), fxQuadFlagScroll|fxQuadFlagSlide)

	var sdfQuads [][12]float32
	var pressQuads [][12]float32
	var thumbH float32
	if dl.maxScroll > 0 {
		contentH := float32(max(dl.totalH, 1))
		thumbH = max(float32(list.Dy())*float32(list.Dy())/contentH, float32(r.sf(30)))
		thumbCol := lerp(dim, cream, 0.2)
		tx0 := float32(list.Max.X - r.s(10))
		sdfQuads = append(sdfQuads, sdfThumbItem(tx0, tx0+float32(r.sk()*4), thumbCol, fxSDFFlagSlide))
	}
	if pressAlpha > 0.001 && !pressRect.Empty() {
		pressQuads = append(pressQuads, sdfRectItem(pressRect, cream, pressAlpha, float32(r.sf(10)), fxSDFFlagSlide))
	}

	drawerSnapSrc := ""
	if slideDist == 0 && baseMode != fxBaseModeT3 && (baseReads&(1<<fxSlotFrozen)) == 0 {
		drawerSnapSrc = "drawer"
	} else {
		d.gpuUI.clearDrawerLive()
	}

	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseProg:       baseProg,
		baseMode:       baseMode,
		baseReads:      baseReads,
		dim0:           dim0,
		dim1:           dim1,
		dimDur:         dimDur,
		slideDistX:     slideDist,
		slideDur:       slideDur,
		slideElapsed:   slideElapsed,
		list:           list,
		fromScroll:     fromScroll,
		toScroll:       scroll,
		scrollDur:      scrollDur,
		maxScroll:      dl.maxScroll,
		fadePx:         float32(r.s(26)),
		thumbH:         thumbH,
		thumbPadY:      float32(r.s(4)),
		set0Prog:       fxProgQuadT4,
		set0Reads:      1 << fxSlotDrawer,
		set0TexW:       panelRect.Dx(),
		set0TexH:       panelRect.Dy(),
		set0Quads:      panelQuads,
		set1Prog:       fxProgQuadT5,
		set1Reads:      1 << fxSlotDrawerRow,
		set1TexW:       dl.ring.texW,
		set1TexH:       dl.ring.texH,
		set1Quads:      rowQuads,
		sdfQuads:       sdfQuads,
		pressQuads:     pressQuads,
		everyMs:        everyMs,
		untilMs:        untilMs,
		baseTop:        max(bgTop, d.gpuUI.drawerPanelTop, dl.ring.top),
		portalPill:     image.Rectangle{},
		clearAlerts:    true,
		forceHeader:    modeBHeader,
		preserveLive:   true,
		snapshotSource: drawerSnapSrc,
		animTarget:     animTargetZone,
	})
	if !ok {
		return 0, false
	}
	if drawerSnapSrc != "" {
		rowHash := hashRows(styleKey, image.Rectangle{}, image.Rectangle{}, surface(2), rows, note)
		d.gpuUI.drawerSnapKey = fmt.Sprintf("%s|%d|%d|%s|%x", styleKey, s.drawerTab, scroll, ukey, rowHash)
	}
	d.gpuUI.drawerClose = gpuDrawerCloseState{
		fullDist:  float64(r.w - panelRect.Min.X),
		panelRect: panelRect,
		list:      list,
		scroll:    scroll,
		maxScroll: dl.maxScroll,
		fadePx:    float32(r.s(26)),
		thumbH:    thumbH,
		thumbX0:   float32(list.Max.X - r.s(10)),
		thumbX1:   float32(list.Max.X - r.s(10) + int(r.sk()*4)),
		thumbCol:  lerp(dim, cream, 0.2),
		top:       max(bgTop, d.gpuUI.drawerPanelTop, dl.ring.top),
		useFreeze: useFreezeBG,
		freezeKey: freezeKey,
		freezeSeq: freezeSeq,
		underKey:  freezeUK,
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

func (d *Display) drawerLiveSource(s scene) string {
	return d.gpuLivePageForScene(s, true).String()
}

func (d *Display) canStartDrawerClose(s scene, now time.Time) bool {
	if d.dev == nil || d.r == nil || s.showDrawer || s.showSheet || s.press.on ||
		gpuTakeoverBlocked(s) || gpuTransientOverlayActive(s) || s.headerShown() ||
		cueLit(s.cue) || d.r.rainbow.Busy() {
		return false
	}
	g := &d.gpuUI
	if g.progGen == 0 || !g.layerOK || g.drawerClose.fullDist <= 0 ||
		g.drawerPanelGen != g.progGen || g.drawerList.ring.gen != g.progGen ||
		g.texOwner[fxSlotDrawer] != fxOwnerSlide || g.texOwner[fxSlotDrawerRow] != fxOwnerSlide {
		return false
	}
	if revs, hasRevs := slotRevsOf(d.dev); hasRevs {
		if g.drawerPanelRev == 0 || revs[fxSlotDrawer] != g.drawerPanelRev ||
			g.drawerList.ring.texRev == 0 || revs[fxSlotDrawerRow] != g.drawerList.ring.texRev {
			return false
		}
	}
	ukey := underKey(s, d.r.dst.Rect)
	if g.drawerClose.useFreeze {
		liveSrc := d.drawerLiveSource(s)
		if liveSrc == "" || (ukey+"|p:"+s.dashPath) != g.drawerClose.underKey ||
			g.freeze.source != liveSrc ||
			g.freeze.liveSeq != g.drawerClose.freezeSeq || g.freeze.key != g.drawerClose.freezeKey ||
			!g.freezeSlotLive(d.dev, g.progGen, d.r.w, d.r.h) {
			return false
		}
		if liveSrc == "slide_static" && (!g.media.slideStaticPerMinute || !slideStaticScenePerMinute(s) ||
			!g.media.slideStaticMin.Equal(s.now.Truncate(time.Minute)) ||
			g.media.slideStaticKey != slideStaticBackdropKey(s, d.r)) {
			return false
		}
		return true
	}
	if s.showDash || !gpuSlideBackdropOK(s) {
		return false
	}
	return g.drawerCanvasGen == g.progGen && g.drawerCanvasSeq != 0 &&
		d.dev.CanvasSeq() == g.drawerCanvasSeq && g.drawerCanvasUK == ukey &&
		!now.Before(g.drawerCanvasAt) && now.Sub(g.drawerCanvasAt) < 5*time.Second &&
		s.now.Truncate(time.Minute) == g.drawerCanvasMin
}

// tryGPUDrawerClose animates a 100 ms 60 fps slide-out of the cached drawer panel (t4/t5) back
// off-screen right while smoothly un-dimming the preserved sharp base page in canvas_tex or t3.
func (d *Display) tryGPUDrawerClose(s scene, now time.Time) (time.Duration, bool) {
	if !d.canStartDrawerClose(s, now) {
		return 0, false
	}
	g := &d.gpuUI
	dc := &g.drawerClose
	fullDur := float64(fxDrawerCloseMs) / 1000.0
	elapsed := now.Sub(dc.start).Seconds()
	if elapsed < 0 || elapsed >= fullDur-0.010 {
		return 0, false
	}
	gen := d.gpuUI.ensureLayerRuntime(d.dev)
	if gen == 0 || gen != g.progGen {
		return 0, false
	}

	shiftX := float32(dc.fullDist)
	panelQuads := [][12]float32{{
		float32(dc.panelRect.Min.X) + shiftX, float32(dc.panelRect.Min.Y),
		float32(dc.panelRect.Max.X) + shiftX, float32(dc.panelRect.Max.Y),
		0, 0, float32(dc.panelRect.Dx()), float32(dc.panelRect.Dy()),
		float32(fxQuadFlagSlide), 1, 0, 0,
	}}
	dl := &g.drawerList
	rowQuads := dl.ring.tileQuads(dc.list, float64(dc.scroll), float64(dc.scroll), fxQuadFlagScroll|fxQuadFlagSlide)
	for i := range rowQuads {
		rowQuads[i][0] += shiftX
		rowQuads[i][2] += shiftX
	}
	var sdfQuads [][12]float32
	if dc.maxScroll > 0 && dc.thumbH > 0 {
		sdfQuads = append(sdfQuads, sdfThumbItem(dc.thumbX0+shiftX, dc.thumbX1+shiftX, dc.thumbCol, fxSDFFlagSlide))
	}

	// Un-dim against sharp t3 (switching from blurred t8 at the dimmed start of the close slide)
	// so the final un-dimmed frame meets the live sharp dashboard seamlessly.
	baseProg := fxProgLayerBase
	baseMode := fxBaseModeCanvas
	var baseReads uint32
	if dc.useFreeze {
		baseMode = fxBaseModeT3
		baseReads = 1 << fxSlotFrozen
	}

	rem := fullDur - elapsed
	_, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseProg:           baseProg,
		baseMode:           baseMode,
		baseReads:          baseReads,
		dim0:               float32(1 - underDim),
		dim1:               1,
		dimDur:             float32(fullDur),
		slideDistX:         -shiftX,
		slideDur:           float32(fullDur),
		slideElapsed:       float32(elapsed),
		list:               dc.list,
		fromScroll:         float64(dc.scroll),
		toScroll:           dc.scroll,
		maxScroll:          dc.maxScroll,
		fadePx:             dc.fadePx,
		thumbH:             dc.thumbH,
		thumbPadY:          float32(d.r.s(4)),
		set0Prog:           fxProgQuadT4,
		set0Reads:          1 << fxSlotDrawer,
		set0TexW:           dc.panelRect.Dx(),
		set0TexH:           dc.panelRect.Dy(),
		set0Quads:          panelQuads,
		set1Prog:           fxProgQuadT5,
		set1Reads:          1 << fxSlotDrawerRow,
		set1TexW:           dl.ring.texW,
		set1TexH:           dl.ring.texH,
		set1Quads:          rowQuads,
		sdfQuads:           sdfQuads,
		everyMs:            fxScrollStepMs,
		untilMs:            uint32(rem*1000) + fxScrollSlackMs,
		baseTop:            dc.top,
		portalPill:         image.Rectangle{},
		clearAlerts:        true,
		preserveLive:       true,
		suppressDashTimers: true,
	})
	if !ok {
		return 0, false
	}
	next := time.Duration(rem*1000+16) * time.Millisecond
	if d.dev.LiftBusy() {
		next = min(next, fxLiftPace)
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

	sk := skin()
	fk := r.faceKey()
	pack := skinPackOf(sk)
	styleKey := fmt.Sprintf("sheet|%v", r.lookKey())
	chromeKey := fmt.Sprintf("%s|%d|%s|%s|%v",
		styleKey, sv.st.cat, v.title, v.blurb, v.actions)
	shellKey := baseKey{g: walnut, a: amber, t: cream, d: dim, rl: ember, w: r.w, h: r.h, font: fk, lang: screenLang(), skin: sk, pack: pack}

	if d.gpuUI.chromeGen != gen || d.gpuUI.chromeKey != chromeKey || d.gpuUI.texOwner[fxSlotPage] != fxOwnerScroll {
		railStrip := r.railStrips[sv.st.cat]
		canPartial := d.gpuUI.chromeGen == gen && d.gpuUI.chromeSurfGen != 0 &&
			d.gpuUI.chromeStyleKey == styleKey &&
			d.gpuUI.chromeShellKey == shellKey && d.gpuUI.texOwner[fxSlotPage] == fxOwnerScroll &&
			d.gpuUI.chromeTexW == r.w && d.gpuUI.chromeTexH == r.h &&
			r.shell != nil && r.shellKey == shellKey && r.railKey == shellKey && railStrip != nil

		var (
			zones  []zone
			portal image.Rectangle
			ctop   int
		)
		paintChrome := func(dst *image.RGBA, partial bool) (int, int, bool) {
			origDst := r.dst
			origPress := r.press
			r.dst = dst
			r.press.on = false
			r.marked = false
			r.pending = r.pending[:0]

			var dirtyY1 int
			if partial {
				hdrY1 := min(card.Min.Y+r.headerH()+r.s(4), r.h)
				navBottom := min(r.navTop()+int(categories)*(r.navH()+r.navGap())+r.s(28), r.h)
				dirtyY1 = max(hdrY1, navBottom)
				railX1 := railStrip.Rect.Max.X
				copyRectRows(dst, railStrip, 0, railX1, 0, dirtyY1)
				copyRectRows(dst, r.shell, railX1, r.w, 0, dirtyY1)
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
			portal = r.portalPillAt()
			zones = append(zones[:0], r.pending...)
			if partial {
				ctop = max(d.gpuUI.chromeTop, brightestRGBARows(dst, 0, dirtyY1))
			} else {
				ctop = brightestRGBAFast(dst)
			}
			r.dst = origDst
			r.press = origPress
			if partial {
				return 0, dirtyY1, true
			}
			return 0, 0, true
		}

		var err error
		surfGen := d.gpuUI.chromeSurfGen
		if canPartial {
			_, err = d.dev.PaintFXSurfaceRowsGen(fxSlotPage, d.gpuUI.chromeSurfGen, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
				return paintChrome(dst, true)
			})
			if errors.Is(err, gpu.ErrSurfaceLost) {
				canPartial = false
			} else if err != nil {
				if d.gpuUI.texOwner[fxSlotPage] == fxOwnerScroll {
					d.gpuUI.texOwner[fxSlotPage] = fxOwnerNone
				}
				d.gpuUI.chromeGen = 0
				d.gpuUI.chromeSurfGen = 0
			}
		}
		if !canPartial {
			surfGen, err = d.gpuUI.paintOwnedSurfaceGen(d.dev, fxSlotPage, fxOwnerScroll, r.w, r.h, r.dst.Rect, false, true, func(dst *image.RGBA) (int, int, bool) {
				return paintChrome(dst, false)
			})
		}
		if err != nil {
			slog.Warn("gpu ui: settings chrome surface paint failed", "err", err)
			return 0, false
		}
		d.gpuUI.chromePortal = portal
		d.gpuUI.chromeZones = append(d.gpuUI.chromeZones[:0], zones...)
		d.gpuUI.chromeTop = ctop
		d.gpuUI.chromeGen = gen
		d.gpuUI.chromeSurfGen = surfGen
		d.gpuUI.chromeKey = chromeKey
		d.gpuUI.chromeStyleKey = styleKey
		d.gpuUI.chromeShellKey = shellKey
		d.gpuUI.chromeTexW, d.gpuUI.chromeTexH = r.w, r.h
	}

	// Settings scrolls by SwipeUp/Down notches while the finger is down; ease every notch over 140 ms.
	scroll, fromScroll, scrollDur, everyMs, untilMs, ok := d.syncRowListRing(
		&d.gpuUI.sheetList, gen, fxSlotStrip, fxOwnerScroll,
		styleKey, card, list, v.rows, v.note, v.scroll, surface(1), false, now,
	)
	if !ok {
		return 0, false
	}
	sl := &d.gpuUI.sheetList
	animAt := time.Now()
	anim := newGPUAnimTouch(list, fromScroll, scroll, scrollDur, animAt, 0, 0, 0)
	pressRect, pressAlpha, pressWake := d.publishRowListZones(sl, d.gpuUI.chromeZones, list, scroll, anim, s.press, animAt, true)

	rowQuads := sl.ring.tileQuads(list, fromScroll, float64(scroll), fxQuadFlagScroll)
	var sdfQuads [][12]float32
	var thumbH float32
	if sl.maxScroll > 0 {
		contentH := float32(max(sl.totalH, 1))
		thumbH = max(float32(list.Dy())*float32(list.Dy())/contentH, float32(r.sf(30)))
		thumbCol := lerp(dim, cream, 0.2)
		tx0 := float32(list.Max.X - r.s(10))
		sdfQuads = append(sdfQuads, sdfThumbItem(tx0, tx0+float32(r.sk()*4), thumbCol, 0))
	}
	var pressQuads [][12]float32
	if pressAlpha > 0.001 && !pressRect.Empty() {
		pressQuads = append(pressQuads, sdfRectItem(pressRect, cream, pressAlpha, float32(r.sf(10)), 0))
	}

	nextCap, ok := d.presentGPULayerFrame(s, gen, gpuLayerFrame{
		baseMode:       fxBaseModeT0,
		baseReads:      1 << fxSlotPage,
		dim0:           1,
		dim1:           1,
		list:           list,
		fromScroll:     fromScroll,
		toScroll:       scroll,
		scrollDur:      scrollDur,
		maxScroll:      sl.maxScroll,
		fadePx:         float32(r.s(26)),
		thumbH:         thumbH,
		thumbPadY:      float32(r.s(4)),
		set0Prog:       fxProgQuadT1,
		set0Reads:      1 << fxSlotStrip,
		set0TexW:       sl.ring.texW,
		set0TexH:       sl.ring.texH,
		set0Quads:      rowQuads,
		sdfQuads:       sdfQuads,
		pressQuads:     pressQuads,
		everyMs:        everyMs,
		untilMs:        untilMs,
		baseTop:        max(d.gpuUI.chromeTop, sl.ring.top),
		portalPill:     d.gpuUI.chromePortal,
		clearAlerts:    true,
		forceHeader:    s.headerShown(),
		animTarget:     animTargetZone,
		snapshotSource: "settings",
	})
	if !ok {
		return 0, false
	}
	rowHash := hashRows(styleKey, image.Rectangle{}, image.Rectangle{}, surface(1), v.rows, v.note)
	d.gpuUI.settingsSnapKey = fmt.Sprintf("%s|%d|%d|%s|%s|%v|%x",
		styleKey, sv.st.cat, scroll, v.title, v.blurb, v.actions, rowHash)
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

// syncRowListRing manages a 2x-viewport tiled scroll ring for Settings (t1) or Drawer (t5) rows
// (or empty-tab note) with zero Go heap strip allocation, zero resident memfd after punch-hole,
// unlimited list height, and per-row cached content-space hit zones.
func (d *Display) syncRowListRing(
	st *gpuRowListState,
	gen uint64,
	slot uint32,
	owner fxTexOwner,
	styleKey string,
	card, list image.Rectangle,
	rows []settingRow,
	note string,
	rawScroll int,
	bg color.RGBA,
	fingerDown bool,
	now time.Time,
) (scroll int, fromScroll float64, scrollDur float32, everyMs, untilMs uint32, ok bool) {
	r := d.r
	skey := hashRows(styleKey, card, list, bg, rows, note)
	if st.key != skey {
		st.key = skey
		st.rowTops = st.rowTops[:0]
		st.rowH = st.rowH[:0]
		var totalH int
		if len(rows) > 0 {
			for _, row := range rows {
				rh := r.rowHeight(card, row)
				st.rowTops = append(st.rowTops, totalH)
				st.rowH = append(st.rowH, rh)
				totalH += rh
			}
			st.rowZones = make([][]zone, len(rows))
		} else {
			st.rowZones = nil
			fc := r.faces()
			lines := r.wrapLines(fc.value, note, card.Dx()-2*r.rowIn())
			totalH = min(list.Dy(), max(r.s(50)+len(lines)*r.s(36)+r.s(20), r.s(120)))
		}
		st.totalH = totalH
		st.maxScroll = max(totalH-list.Dy(), 0)
	}

	scroll = min(max(rawScroll, 0), st.maxScroll)
	fromScroll, scrollDur, everyMs, untilMs = st.anim.step(skey, scroll, fingerDown, now, fxScrollAnimMs)

	tileHash := func(tileK int) uint64 { return uint64(tileK) + 1 }
	paintTile := func(tileDst *image.RGBA, tileK, cY0, cY1 int) {
		origDst := r.dst
		origPress := r.press
		r.dst = tileDst
		r.press.on = false
		defer func() {
			r.dst = origDst
			r.press = origPress
		}()
		if len(rows) == 0 {
			fc := r.faces()
			y := r.s(50)
			for _, line := range r.wrapLines(fc.value, note, card.Dx()-2*r.rowIn()) {
				r.text(fc.value, line, card.Min.X+r.rowIn(), y, dim)
				y += r.s(36)
			}
			return
		}
		n := len(rows)
		for i := 0; i < n; i++ {
			top, rh := st.rowTops[i], st.rowH[i]
			if top+rh <= cY0 || top >= cY1 {
				continue
			}
			r.pending = r.pending[:0]
			if i > 0 && rows[i-1].kind != ctlHeading && rows[i].kind != ctlHeading {
				r.rule(card.Min.X+r.rowIn(), card.Max.X-r.rowIn(), top, 0.6)
			}
			r.settingRow(card, top, rows[i])
			if i < len(st.rowZones) && st.rowZones[i] == nil && len(r.pending) > 0 {
				st.rowZones[i] = append([]zone(nil), r.pending...)
			}
		}
	}

	snapped, synced := st.ring.sync(d, gen, slot, owner, skey, card.Min.X, card.Dx(), list.Dy(), st.totalH, int(fromScroll), scroll, tileHash, paintTile)
	if !synced {
		return 0, 0, 0, 0, 0, false
	}
	if snapped {
		st.anim.snap(scroll)
		fromScroll, scrollDur, everyMs, untilMs = float64(scroll), 0, 0, 0
	}
	return scroll, fromScroll, scrollDur, everyMs, untilMs, true
}

func (d *Display) publishRowListZones(st *gpuRowListState, chromeZones []zone, list image.Rectangle, scroll int, anim gpuAnimTouch, press pressView, now time.Time, isSheet bool) (image.Rectangle, float32, time.Duration) {
	r := d.r
	r.pending = r.pending[:0]
	r.pending = append(r.pending, chromeZones...)
	dy := list.Min.Y - scroll
	loY := scroll
	hiY := scroll + list.Dy()
	if anim.active {
		loY = min(loY, max(0, int(anim.fromScroll)))
		hiY = max(hiY, int(anim.fromScroll)+1+list.Dy())
	}
	for i := range st.rowZones {
		if i < len(st.rowTops) && (st.rowTops[i]+st.rowH[i] <= loY || st.rowTops[i] >= hiY) {
			continue
		}
		for _, z := range st.rowZones[i] {
			z.r = z.r.Add(image.Pt(0, dy))
			if !anim.active {
				z.r = z.r.Intersect(list)
			}
			if !z.r.Empty() {
				r.pending = append(r.pending, z)
			}
		}
	}
	var pressRect image.Rectangle
	var pressAlpha float32
	var pressWake time.Duration
	if press.on {
		z, ok := zoneInAnimated(r.pending, anim, press.at, r.s(zoneSlop), now)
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
	r.zoneAnim = anim
	if isSheet {
		r.sheetFrames++
	}
	r.cardMax, r.pickMax = st.maxScroll, 0
	r.zmu.Unlock()
	return pressRect, pressAlpha, pressWake
}

func weatherParticleTop(fx skyFx) int {
	switch fx {
	case fxSnow, fxHail, fxSleet:
		return 248
	case fxRain, fxPour, fxStorm:
		return 255 // glass raindrop specular highlights / lightning flash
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
	wait := boundary
	if remain > 0 && remain < wait {
		wait = remain
	}
	if wait < 16*time.Millisecond {
		wait = 16 * time.Millisecond
	}
	return wait
}

func gpuWeatherParams(tOff, glassMode float32, clip image.Rectangle, fromScroll, toScroll float64, scrollDur float32) [][4]float32 {
	var c0, c1, c2, c3 float32
	if !clip.Empty() {
		c0, c1, c2, c3 = float32(clip.Min.X), float32(clip.Min.Y), float32(clip.Max.X), float32(clip.Max.Y)
	}
	return [][4]float32{
		{float32(fxRainColor.R) / 255, float32(fxRainColor.G) / 255, float32(fxRainColor.B) / 255, tOff},
		{float32(fxSnowColor.R) / 255, float32(fxSnowColor.G) / 255, float32(fxSnowColor.B) / 255, glassMode},
		{c0, c1, c2, c3},
		{float32(fromScroll), float32(toScroll), scrollDur, 0},
	}
}

// gpuClearNightMeteorActive reports whether the GPU ClearNight shooting star shader is currently
// streaking (or about to start within 0.35 s) at now, keeping GPU frame pacing synchronized with
// the exact shader phase (180 s period, 42 s phase offset, 0.85 s streak).
func gpuClearNightMeteorActive(now time.Time) bool {
	tOff := math.Mod(float64(now.UnixMilli())/1000.0, 3600.0)
	u := math.Mod(tOff+42.0, 180.0)
	return u < 1.2 || u > 179.65
}

// gpuClearNightNextBoundary returns the duration until the next meteor pacing transition
// (entering 16 ms lead-in at u=179.65 or returning to 125 ms quiet twinkling at u=1.2) so all
// three weather paths reschedule the GPU helper right before each shooting star streaks.
func gpuClearNightNextBoundary(now time.Time) time.Duration {
	tOff := math.Mod(float64(now.UnixMilli())/1000.0, 3600.0)
	u := math.Mod(tOff+42.0, 180.0)
	var remSec float64
	switch {
	case u < 1.2:
		remSec = 1.2 - u
	case u > 179.65:
		remSec = (180.0 - u) + 1.2
	default:
		remSec = 179.65 - u
	}
	d := time.Duration(remSec * float64(time.Second))
	if d < 16*time.Millisecond {
		d = 16 * time.Millisecond
	}
	return d
}

func gpuWeatherStepMs(fx skyFx, now time.Time) uint32 {
	if fx == fxClearNight && !gpuClearNightMeteorActive(now) {
		return 125 // match CPU clear-night quiet twinkling (~8 fps)
	}
	return fxWeatherStepMs
}

func gpuWeatherSupported(fx skyFx) bool {
	return fx.falls() || fx == fxFog || fx == fxWind || fx == fxClearNight
}

// gpuWeatherForecastSupported includes fxStorm for paths that emit thunderstorm lightning bolts
// and sky flashes (Forecast page, Photo Clock weather art, and Weather-Art Screensaver).
func gpuWeatherForecastSupported(fx skyFx) bool {
	return gpuWeatherSupported(fx) || fx == fxStorm
}

func gpuWeatherFXBlocked(s scene) bool {
	return !gpuWeatherSupported(s.artFx) || skyCovered(s) || skyOnPage(s) || rainbowHere(s) ||
		s.streaming || s.listening || s.updateActive || s.longer.up()
}

// tryGPUWeatherFX runs smooth 30 fps GPU weather particles (rain, pouring, snow, sleet, hail
// + refracting glass drops) over the kept clock backdrop (r.skyUnder) using OP_FX_ITEMS + self-timed
// OP_FX_PRESENT. Returns (nextWait, true) when handled.
func (d *Display) tryGPUWeatherFX(s scene, now time.Time, reuseCanvas bool) (next time.Duration, ok bool) {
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
	plain := gpuFramePlain(s)
	if plain {
		unskinned(d.dev, true)
	}
	defer func() {
		if ok {
			d.shotPlain = plain
		} else if plain && d.dev != nil {
			w, h := d.dev.Size()
			applySkinFilter(d.dev, w, h)
		}
	}()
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

	if d.gpuUI.weatherGen != gen || !d.gpuUI.weatherItemsOK || d.gpuUI.weatherFx != s.artFx || d.gpuUI.weatherDark != dark() || d.gpuUI.weatherW != w || d.gpuUI.weatherH != h {
		items := buildGPUWeatherItems(s.artFx, w, h, d.r.sk())
		if len(items) == 0 {
			return 0, false
		}
		d.gpuUI.weatherGen = gen
		d.gpuUI.weatherFx = s.artFx
		d.gpuUI.weatherDark = dark()
		d.gpuUI.weatherW, d.gpuUI.weatherH = w, h
		d.gpuUI.weatherItems = items
		d.gpuUI.weatherItemsOK = true
	}
	tOff := float32(math.Mod(float64(time.Now().UnixMilli())/1000.0, 3600.0))
	itemParams := gpuWeatherParams(tOff, 1, image.Rectangle{}, 0, 0, 0)
	if err := d.dev.SetFXItems(fxProgWeatherItems, 0, d.gpuUI.weatherItems, itemParams, 0); err != nil {
		slog.Warn("gpu ui: weather items upload failed; disabling for helper", "err", err)
		d.gpuUI.weatherOK = false
		d.gpuUI.weatherBaseOK = false
		return 0, false
	}

	remain := clockKeepDuration(s) - now.Sub(d.clockDrawnAt)
	nextWait := weatherBoundaryWait(s, now, remain)
	if s.artFx == fxClearNight {
		if mb := gpuClearNightNextBoundary(now); mb < nextWait {
			nextWait = mb
		}
	}
	everyMs := gpuWeatherStepMs(s.artFx, now)
	untilMs := uint32(nextWait.Milliseconds()) + 200
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	if !d.dev.PresentFX(skipCanvas, fxProgLayerBase, [][4]float32{{fxBaseModeCanvas, 1, 1, 0}}, 0, everyMs, untilMs, d.gpuUI.weatherTop) {
		d.gpuUI.weatherBaseOK = false
		return 0, false
	}
	d.gpuUI.weatherBaseOK = true
	d.gpuUI.weatherCanvasSeq = d.dev.CanvasSeq()
	d.gpuUI.markCanvasFresh(gen, d.dev.CanvasSeq(), gpuSlideBackdropOK(s))
	d.gpuUI.setCanvasHeaderMeta(s)
	d.gpuUI.setCanvasClockMeta(false, s.now.Truncate(time.Minute))
	d.gpuUI.setCanvasUnderKey(s, d.r.dst.Rect)
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return nextWait, true
}

func forecastMetaOf(s scene) forecastMetaKey {
	return forecastMetaKey{
		muted: s.muted, unlitMute: s.unlitMute, micOffSaid: s.micOffSaid(), addonListening: s.addonListening,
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
	if d.gpuUI.weatherGen != gen || !d.gpuUI.weatherItemsOK || d.gpuUI.weatherFx != s.sky || d.gpuUI.weatherDark != dark() || d.gpuUI.weatherW != w || d.gpuUI.weatherH != h {
		items := buildGPUWeatherItems(s.sky, w, h, r.sk())
		if len(items) == 0 {
			return 0, false
		}
		d.gpuUI.weatherGen = gen
		d.gpuUI.weatherFx = s.sky
		d.gpuUI.weatherDark = dark()
		d.gpuUI.weatherW, d.gpuUI.weatherH = w, h
		d.gpuUI.weatherItems = items
		d.gpuUI.weatherItemsOK = true
	}
	tOff := float32(math.Mod(float64(time.Now().UnixMilli())/1000.0, 3600.0))
	items := d.gpuUI.weatherItems
	stormStrike := false
	if s.sky == fxStorm {
		boltR := image.Rect(r.w/2-r.s(80), r.s(70), r.w/2-r.s(10), r.s(400))
		baseN := len(items)
		items = appendGPUStormLightningItems(append([][12]float32(nil), items...), float64(s.now.UnixMilli())/1000.0, r.dst.Rect, boltR, r.sk())
		stormStrike = len(items) > baseN
	}
	itemParams := gpuWeatherParams(tOff, 1, image.Rectangle{}, 0, 0, 0)
	if err := d.dev.SetFXItems(fxProgWeatherItems, 0, items, itemParams, 0); err != nil {
		slog.Warn("gpu ui: forecast weather items upload failed; disabling for helper", "err", err)
		d.gpuUI.weatherOK = false
		d.gpuUI.forecastBaseOK = false
		return 0, false
	}
	nextWait := now.Truncate(time.Minute).Add(time.Minute).Sub(now)
	if nextWait < 50*time.Millisecond {
		nextWait = 50 * time.Millisecond
	}
	if s.sky == fxStorm {
		if stormStrike {
			nextWait = min(nextWait, 33*time.Millisecond)
		} else {
			nextWait = min(nextWait, 120*time.Millisecond)
		}
	}
	if s.sky == fxClearNight {
		if mb := gpuClearNightNextBoundary(now); mb < nextWait {
			nextWait = mb
		}
	}
	d.mu.Lock()
	wu := d.weatherUntil
	d.mu.Unlock()
	if !wu.IsZero() {
		if left := wu.Sub(now); left > 0 && left < nextWait {
			nextWait = max(left, 50*time.Millisecond)
		}
	}
	everyMs := gpuWeatherStepMs(s.sky, now)
	untilMs := uint32(nextWait.Milliseconds()) + 200
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
		nextWait = min(nextWait, fxLiftPace)
	}
	if !d.dev.PresentFX(skipCanvas, fxProgLayerBase, [][4]float32{{fxBaseModeCanvas, 1, 1, 0}}, 0, everyMs, untilMs, d.gpuUI.weatherTop) {
		d.gpuUI.forecastBaseOK = false
		return 0, false
	}
	d.gpuUI.forecastKey = r.weatherKey
	d.gpuUI.forecastMeta = meta
	d.gpuUI.forecastDays = append(d.gpuUI.forecastDays[:0], s.forecast...)
	d.gpuUI.forecastBaseOK = true
	d.gpuUI.forecastCanvasSeq = d.dev.CanvasSeq()
	d.gpuUI.markCanvasFresh(gen, d.dev.CanvasSeq(), false)
	d.gpuUI.setCanvasHeaderMeta(s)
	d.clockDrawn = ""
	if d.dev.LiftBusy() {
		return fxLiftPace, true
	}
	return nextWait, true
}

func buildGPUWeatherItems(fx skyFx, w, h int, k float64) [][12]float32 {
	return buildGPUWeatherItemsScaled(fx, w, h, k, 1.0)
}

func buildGPUPictureWeatherItems(fx skyFx, picW, picH, screenW, screenH int, k float64) [][12]float32 {
	if picW <= 0 || picH <= 0 {
		return nil
	}
	scale := 1.0
	if screenW > 0 && screenH > 0 {
		scale = float64(picW*picH) / float64(screenW*screenH)
		if scale < 0.2 {
			scale = 0.2
		}
		if scale > 1.0 {
			scale = 1.0
		}
	}
	return buildGPUWeatherItemsScaled(fx, picW, picH, k, scale)
}

func buildGPUWeatherItemsScaled(fx skyFx, w, h int, k, scale float64) [][12]float32 {
	fw, fh, fk := float32(w), float32(h), float32(max(k, 0.5))
	scaledCount := func(n, floor int) int {
		if scale >= 0.999 {
			return n
		}
		return max(int(math.Round(float64(n)*scale)), floor)
	}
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
		addRain(scaledCount(75, 16), 1.0, 0.55)
		addGlass(scaledCount(24, 6), 0.85)
	case fxPour:
		addRain(scaledCount(135, 28), 1.25, 0.7)
		addGlass(scaledCount(38, 10), 0.95)
	case fxSnow:
		addSnow(scaledCount(95, 20), false, 0.78)
	case fxSleet:
		addRain(scaledCount(55, 12), 0.95, 0.48)
		addSnow(scaledCount(45, 10), false, 0.65)
		addGlass(scaledCount(18, 5), 0.75)
	case fxHail:
		addSnow(scaledCount(80, 18), true, 0.82)
	case fxStorm:
		addRain(scaledCount(110, 22), 1.25, 0.62)
		addGlass(scaledCount(30, 8), 0.90)
	case fxFog:
		halfH := 40.0 * fk
		sway := 20.0 * fk
		for i := range 3 {
			baseY := fh * (0.25 + 0.25*float32(i))
			items = append(items, [12]float32{
				0, baseY, 0, 0,
				halfH, sway, 0, 0,
				3, 0.16, float32(i), 0,
			})
		}
	case fxWind:
		n := scaledCount(14, 6)
		halfL := 35.0 * fk
		halfW := max(float32(1.0), 1.2*fk)
		for i := range n {
			vx := fw * (0.5 + 0.4*float32(rnd(i, 1)))
			x0 := float32(rnd(i, 0)) * (fw + 2*halfL)
			y0 := float32(rnd(i, 2)) * fh
			items = append(items, [12]float32{
				x0, y0, vx, 0,
				halfW, halfL, 0, 0,
				4, 0.22, 0, 0,
			})
		}
	case fxClearNight:
		n := scaledCount(starCount, 12)
		isDark := dark()
		sc := float32(1.0)
		if !isDark {
			sc = 0.72
		}
		for i := range n {
			x0 := fw * (0.04 + 0.92*float32(rnd(i, 101)))
			y0 := fh * (0.06 + 0.62*float32(rnd(i, 102)))
			rad := max(float32(1.1), fk*(1.0+1.2*float32(rnd(i, 103))))
			speed := 0.7 + 1.1*float32(rnd(i, 104))
			phase := float32(rnd(i, 105) * 2 * math.Pi)
			colKind := float32(0)
			if !isDark {
				colKind = 2
			} else if i%4 == 0 {
				colKind = 1
			}
			glintOn := float32(0)
			if rad >= 2.0*fk {
				glintOn = 1
			}
			items = append(items, [12]float32{
				x0, y0, colKind, 0,
				rad, glintOn, speed, 0,
				5, sc, phase, 0,
			})
		}
		// Single rare shooting star on a 180 s cycle (matching CPU weatherfx_calm.go cadence) with
		// light-theme color flag in a2.w (2 = light sky dark-slate meteor, 1 = dark sky cool white).
		meteorKind := float32(1)
		if !isDark {
			meteorKind = 2
		}
		x0 := fw * (0.15 + 0.65*float32(rnd(17, 2)))
		y0 := fh * (0.06 + 0.22*float32(rnd(17, 3)))
		dx := fw * (0.18 + 0.10*float32(rnd(17, 4)))
		if rnd(17, 5) < 0.5 {
			dx = -dx
		}
		dy := fh * (0.14 + 0.08*float32(rnd(17, 6)))
		tailLen := float32(math.Hypot(float64(dx), float64(dy))) * 0.28
		items = append(items, [12]float32{
			x0, y0, dx, dy,
			max(float32(1.3), 1.6*fk), tailLen, 0.85, 180.0,
			5, sc, 42.0, meteorKind,
		})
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
