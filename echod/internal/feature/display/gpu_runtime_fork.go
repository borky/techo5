//go:build !dot && !spot

package display

import (
	"errors"
	"image"
	"image/color"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only P1.9 Unified GPU Layer Runtime + 2x-Viewport Tiled Scroll Ring + 1:1 Finger Tracking:
//
// Replaces bespoke full-screen branching shaders (fxScrollShader, fxDashShader, fxDrawerSlideShader)
// with tiny branchless OP_FX_ITEMS quad programs that fit cleanly inside both stock 16-slot helpers
// and v2 32-slot helpers:
//   - Base (FXPresent, slot 0 fxProgLayerBase): single uniform-selected opaque backdrop (page(c),
//     t0, t2, or frozen t3) with optional cubic-eased dimming.
//   - Textured quads (FXItems, branchless 5-line fragment): fxProgQuadT1 (slot 4, primary tiled
//     scroll ring), fxProgQuadT4 (slot 7, drawer panel chrome), fxProgQuadT5 (slot 1, drawer tiled
//     row ring). All scroll/slide/clip/edge-fade math executes in the vertex half with integer
//     pixel snapping for crisp GL_NEAREST text.
//   - Analytic SDF shapes (FXItems, slot 15 fxProgQuadSDF): scrollbar thumb (tracks animated scroll
//     at 60 fps), GPU press tint, and Dashboard left-edge handle — shaded ONLY inside each shape's
//     tight bounding box instead of per full-screen pixel.
//   - Mode B overlays (FXItems, slot 14 fxProgOverlay, Set 3): tight non-zero overlay quads from
//     canvas_tex, preserving exact render.go z-order and privacy indicators.
//
// 4-ItemSet layout (never exceeds FX_ITEMSETS=4):
//   Set 0: primary strip (t1) OR drawer panel (t4)
//   Set 1: drawer row strip (t5)
//   Set 2: analytic SDF shapes (scrollbar thumb, press tint, dashboard handle)
//   Set 3: Mode B transparent overlay quads (canvas)

const (
	fxProgLayerBase uint32 = 0  // FXPresent: opaque backdrop (page/t0/t2/t3 + dim ease)
	fxProgQuadT5    uint32 = 1  // FXItems: branchless quad sampling t5 (drawer row ring)
	fxProgQuadT1    uint32 = 4  // FXItems: branchless quad sampling t1 (page scroll ring)
	fxProgQuadT4    uint32 = 7  // FXItems: branchless quad sampling t4 (drawer panel)
	fxProgQuadSDF   uint32 = 15 // FXItems: branchless rounded-rect SDF (thumb/press/handle)

	// V2-only extra slots (only compiled when Caps().MaxPrograms >= 18):
	fxProgQuadT6 uint32 = 16 // FXItems: active modal / bottom keyboard / options in t6
	fxProgQuadT3 uint32 = 17 // FXItems: sliding frozen outgoing page snapshot in t3

	// V2-only specialized branchless base programs (when Caps().MaxPrograms > fxProgBaseSolid):
	fxProgBaseT0    uint32 = 21 // FXPresent: branchless t0 * dimK
	fxProgBaseT2    uint32 = 22 // FXPresent: branchless t2 * dimK
	fxProgBaseT3    uint32 = 23 // FXPresent: branchless t3 * dimK
	fxProgBaseSolid uint32 = 24 // FXPresent: branchless solid p[0].rgb (critical pulse wash)

	fxItemSetPrimary uint32 = 0
	fxItemSetList    uint32 = 1
	fxItemSetSDF     uint32 = 2
	// fxOverlayItemSet = 3 (defined in gpu_overlay_fork.go)

	// Per-item vertex transform flags for fxTexQuadShader (a2.x):
	fxQuadFlagScroll uint32 = 1 << 0 // apply animated vertical scroll + clip to [clipY0, clipY1]
	fxQuadFlagSlide  uint32 = 1 << 1 // apply animated horizontal slide X offset

	// Per-item vertex flags for fxQuadSDFShader (a2.y):
	fxSDFFlagThumb uint32 = 1 << 0 // scrollbar thumb whose Y tracks animated scroll
	fxSDFFlagSlide uint32 = 1 << 1 // apply animated horizontal slide X offset
	fxSDFFlagClipY uint32 = 1 << 2 // clip emitted quad Y to [p[2].x, p[2].y] while keeping original v_rect SDF

	// Layer base modes (p[0].x):
	fxBaseModeCanvas float32 = 0 // page(c) * dimK
	fxBaseModeT0     float32 = 1 // t0 * dimK
	fxBaseModeT2     float32 = 2 // t2 * dimK
	fxBaseModeT3     float32 = 3 // t3 * dimK
)

// fxLayerBaseShader renders the full-screen opaque backdrop with optional cubic-eased dimming.
//
//	p[0] = (mode, dim0, dim1, dimDur)
//	p[1] = (slideElapsed, 0, 0, 0)
const fxLayerBaseShader = `
vec3 fx(vec2 c) {
	float dur = p[0].w;
	float t = dur > 0.001 ? clamp((since + p[1].x) / dur, 0.0, 1.0) : 1.0;
	float u = 1.0 - t;
	float dimK = mix(p[0].y, p[0].z, 1.0 - u * u * u);
	float mode = p[0].x;
	if (mode < 0.5) {
		return page(c) * dimK;
	}
	if (mode < 1.5) {
		return texture2D(t0, c / csize).rgb * dimK;
	}
	if (mode < 2.5) {
		return texture2D(t2, c / csize).rgb * dimK;
	}
	return texture2D(t3, c / csize).rgb * dimK;
}
`

// Specialized branchless base shaders for v2 helpers (MaxPrograms >= 25): eliminate the 3-way
// runtime branch in fxLayerBaseShader on every full-screen pixel (~1.02M pixels on Show 8).
const fxBaseDimTemplate = `
vec3 fx(vec2 c) {
	float dur = p[0].w;
	float t = dur > 0.001 ? clamp((since + p[1].x) / dur, 0.0, 1.0) : 1.0;
	float u = 1.0 - t;
	float dimK = mix(p[0].y, p[0].z, 1.0 - u * u * u);
	return texture2D(SAMPLER, c / csize).rgb * dimK;
}
`

func fxBaseTexShader(sampler string) string {
	return strings.ReplaceAll(fxBaseDimTemplate, "SAMPLER", sampler)
}

// fxBaseSolidShader paints a flat RGB wash (e.g. pulsing critical notification) with zero texture
// fetches and zero underlying strip overdraw.
//
//	p[0] = (r, g, b, 1)
const fxBaseSolidShader = `
vec3 fx(vec2 c) {
	return p[0].rgb;
}
`

// fxTexQuadShaderTemplate is a branchless textured quad shader for OP_FX_ITEMS. All scroll/slide
// easing, viewport clipping, pixel snapping, and edge-fade setup happen per-vertex; the fragment
// shader executes one texture2D + 2 clamps with zero runtime branches.
//
//	p[0] = (fromScroll, toScroll, scrollDur, maxScroll)
//	p[1] = (slideDistX, slideDur, slideElapsed, fadePx)
//	p[2] = (clipY0, clipY1, texW, texH)
//	a0   = (dstX0, dstY0, dstX1, dstY1) in canvas pixels before scroll/slide
//	a1   = (srcX0, srcY0, srcX1, srcY1) in texture pixels
//	a2   = (flags, alpha, 0, 0)
const fxTexQuadShaderTemplate = `
varying highp vec2 v_uv;
varying highp vec4 v_fade;
varying lowp float v_alpha;

#ifdef VERTEX
void item() {
	float ldur = p[0].z;
	float lt = ldur > 0.001 ? clamp(since / ldur, 0.0, 1.0) : 1.0;
	float lu = 1.0 - lt;
	float scroll = floor(mix(p[0].x, p[0].y, 1.0 - lu * lu * lu) + 0.5);

	float sdur = p[1].y;
	float st = sdur > 0.001 ? clamp((since + p[1].z) / sdur, 0.0, 1.0) : 1.0;
	float su = 1.0 - st;
	float slideX = floor(p[1].x * (su * su * su) + 0.5);

	float flags = a2.x;
	float doScroll = mod(flags, 2.0);
	float doSlide = mod(floor(flags * 0.5), 2.0);

	float dx0 = a0.x + slideX * doSlide;
	float dx1 = a0.z + slideX * doSlide;
	float sy0 = a0.y - scroll * doScroll;
	float sy1 = a0.w - scroll * doScroll;

	float clipY0 = p[2].x;
	float clipY1 = p[2].y;
	float cy0 = doScroll > 0.5 ? clamp(sy0, clipY0, clipY1) : sy0;
	float cy1 = doScroll > 0.5 ? clamp(sy1, clipY0, clipY1) : sy1;
	if (cy1 <= cy0) {
		v_uv = vec2(0.0);
		v_fade = vec4(1.0);
		v_alpha = 0.0;
		gl_Position = vec4(-2.0, -2.0, 0.0, 1.0);
		return;
	}
	float spanY = max(sy1 - sy0, 0.001);
	float ty0 = mix(a1.y, a1.w, (cy0 - sy0) / spanY);
	float ty1 = mix(a1.y, a1.w, (cy1 - sy0) / spanY);
	vec2 pos = vec2(mix(dx0, dx1, corner.x), mix(cy0, cy1, corner.y));
	v_uv = vec2(mix(a1.x, a1.z, corner.x) / p[2].z, mix(ty0, ty1, corner.y) / p[2].w);

	if (doScroll > 0.5) {
		float fadePx = p[1].w;
		float invFade = 1.0 / max(fadePx, 1.0);
		float topOn = step(0.5, fadePx) * clamp(scroll / max(fadePx, 1.0), 0.0, 1.0);
		float botOn = step(0.5, fadePx) * clamp((p[0].w - scroll) / max(fadePx, 1.0), 0.0, 1.0);
		v_fade = vec4(pos.y - clipY0, clipY1 - pos.y, mix(1000.0, invFade, topOn), mix(1000.0, invFade, botOn));
	} else {
		v_fade = vec4(1.0, 1.0, 1.0, 1.0);
	}
	v_alpha = a2.y;
	gl_Position = at(pos);
}
#else
vec4 color() {
	vec4 fg = texture2D(SAMPLER, v_uv);
	float vis = clamp(v_fade.x * v_fade.z, 0.0, 1.0) * clamp(v_fade.y * v_fade.w, 0.0, 1.0);
	return fg * (vis * v_alpha);
}
#endif
`

func fxTexQuadShader(sampler string) string {
	return strings.ReplaceAll(fxTexQuadShaderTemplate, "SAMPLER", sampler)
}

// fxQuadSDFShader renders anti-aliased rounded rectangles (scrollbar thumb, press highlight tint,
// Dashboard edge handle) strictly inside each shape's tight bounding box with zero fragment branches.
//
//	p[0] = (fromScroll, toScroll, scrollDur, maxScroll)
//	p[1] = (slideDistX, slideDur, slideElapsed, 0)
//	p[2] = (listY0, listY1, thumbH, thumbPadY)
//	a0   = (x0, y0, x1, y1)  -- y0/y1 ignored when fxSDFFlagThumb is set
//	a1   = (r, g, b, alpha)  -- straight RGB + alpha (premultiplied in fragment)
//	a2   = (radius, flags, 0, 0)
const fxQuadSDFShader = `
varying highp vec2 v_pos;
varying highp vec4 v_rect;
varying lowp vec4 v_col;
varying highp float v_rad;

#ifdef VERTEX
void item() {
	float ldur = p[0].z;
	float lt = ldur > 0.001 ? clamp(since / ldur, 0.0, 1.0) : 1.0;
	float lu = 1.0 - lt;
	float scroll = mix(p[0].x, p[0].y, 1.0 - lu * lu * lu);

	float sdur = p[1].y;
	float st = sdur > 0.001 ? clamp((since + p[1].z) / sdur, 0.0, 1.0) : 1.0;
	float su = 1.0 - st;
	float slideX = floor(p[1].x * (su * su * su) + 0.5);

	float flags = a2.y;
	float isThumb = mod(flags, 2.0);
	float doSlide = mod(floor(flags * 0.5), 2.0);
	float doClipY = mod(floor(flags * 0.25), 2.0);

	vec4 rc = a0;
	if (isThumb > 0.5) {
		float maxS = p[0].w;
		if (maxS <= 0.5) {
			v_pos = vec2(0.0);
			v_rect = vec4(0.0);
			v_col = vec4(0.0);
			v_rad = 0.0;
			gl_Position = vec4(-2.0, -2.0, 0.0, 1.0);
			return;
		}
		float padY = p[2].w;
		float thumbH = p[2].z;
		float track = max((p[2].y - p[2].x) - 2.0 * padY - thumbH, 0.0);
		float ty = p[2].x + padY + track * clamp(scroll / maxS, 0.0, 1.0);
		rc.y = ty;
		rc.w = ty + thumbH;
	}
	rc.x += slideX * doSlide;
	rc.z += slideX * doSlide;

	vec2 qmin = rc.xy - vec2(1.0);
	vec2 qmax = rc.zw + vec2(1.0);
	if (doClipY > 0.5) {
		qmin.y = max(qmin.y, p[2].x);
		qmax.y = min(qmax.y, p[2].y);
		if (qmax.y <= qmin.y) {
			v_pos = vec2(0.0);
			v_rect = vec4(0.0);
			v_col = vec4(0.0);
			v_rad = 0.0;
			gl_Position = vec4(-2.0, -2.0, 0.0, 1.0);
			return;
		}
	}
	vec2 pos = mix(qmin, qmax, corner);
	v_pos = pos;
	v_rect = rc;
	v_col = a1;
	v_rad = a2.x;
	gl_Position = at(pos);
}
#else
vec4 color() {
	vec2 hs = (v_rect.zw - v_rect.xy) * 0.5;
	float r = min(v_rad, min(hs.x, hs.y));
	vec2 q = abs(v_pos - (v_rect.xy + hs)) - (hs - vec2(r));
	float d = length(max(q, 0.0)) + min(max(q.x, q.y), 0.0) - r;
	float a = clamp(0.5 - d, 0.0, 1.0) * v_col.a;
	return vec4(v_col.rgb * a, a);
}
#endif
`

func (g *gpuUIState) ensureLayerRuntime(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return 0
	}
	if g.layerTried == gen {
		if g.layerOK {
			return gen
		}
		return 0
	}
	g.layerTried = gen
	if err := dev.SetFXProgram(fxProgQuadT1, gpu.FXItems, fxTexQuadShader("t1")); err != nil {
		slog.Warn("gpu ui: quad-t1 shader failed; using CPU", "err", err)
		return 0
	}
	if err := dev.SetFXProgram(fxProgQuadT4, gpu.FXItems, fxTexQuadShader("t4")); err != nil {
		slog.Warn("gpu ui: quad-t4 shader failed; using CPU", "err", err)
		return 0
	}
	if err := dev.SetFXProgram(fxProgQuadT5, gpu.FXItems, fxTexQuadShader("t5")); err != nil {
		slog.Warn("gpu ui: quad-t5 shader failed; using CPU", "err", err)
		return 0
	}
	if err := dev.SetFXProgram(fxProgQuadSDF, gpu.FXItems, fxQuadSDFShader); err != nil {
		slog.Warn("gpu ui: quad-sdf shader failed; using CPU", "err", err)
		return 0
	}
	g.layerOK = true
	return gen
}

func (g *gpuUIState) ensureExtraQuadsV2(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) bool {
	gen := g.ensureLayerRuntime(dev)
	if gen == 0 {
		return false
	}
	if capper, ok := dev.(interface{ GPUCaps() gpu.Caps }); ok {
		if capper.GPUCaps().MaxPrograms <= fxProgQuadT3 {
			return false
		}
	} else {
		return false
	}
	if g.extraQuadsTried == gen {
		return g.extraQuadsOK
	}
	g.extraQuadsTried = gen
	if err := dev.SetFXProgram(fxProgQuadT6, gpu.FXItems, fxTexQuadShader("t6")); err != nil {
		slog.Warn("gpu ui: quad-t6 shader failed", "err", err)
		return false
	}
	if err := dev.SetFXProgram(fxProgQuadT3, gpu.FXItems, fxTexQuadShader("t3")); err != nil {
		slog.Warn("gpu ui: quad-t3 shader failed", "err", err)
		return false
	}
	g.extraQuadsOK = true
	return true
}

func (g *gpuUIState) ensureSpecializedBaseV2(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) bool {
	gen := g.ensurePrograms(dev)
	if gen == 0 {
		return false
	}
	capper, ok := dev.(interface{ GPUCaps() gpu.Caps })
	if !ok || capper.GPUCaps().MaxPrograms <= fxProgBaseSolid {
		return false
	}
	if g.baseSpecTried == gen {
		return g.baseSpecOK
	}
	g.baseSpecTried = gen
	if err := dev.SetFXProgram(fxProgBaseT0, gpu.FXPresent, fxBaseTexShader("t0")); err != nil {
		slog.Warn("gpu ui: specialized base-t0 shader failed", "err", err)
		return false
	}
	if err := dev.SetFXProgram(fxProgBaseT2, gpu.FXPresent, fxBaseTexShader("t2")); err != nil {
		slog.Warn("gpu ui: specialized base-t2 shader failed", "err", err)
		return false
	}
	if err := dev.SetFXProgram(fxProgBaseT3, gpu.FXPresent, fxBaseTexShader("t3")); err != nil {
		slog.Warn("gpu ui: specialized base-t3 shader failed", "err", err)
		return false
	}
	if err := dev.SetFXProgram(fxProgBaseSolid, gpu.FXPresent, fxBaseSolidShader); err != nil {
		slog.Warn("gpu ui: specialized base-solid shader failed", "err", err)
		return false
	}
	g.baseSpecOK = true
	return true
}

// fxRefreshStepMs derives a refresh-aware animation step interval from negotiated GPU caps,
// keeping fxScrollStepMs (16 ms) as the fallback for stock helpers or unknown refresh rates.
func fxRefreshStepMs(dev any) uint32 {
	if capper, ok := dev.(interface{ GPUCaps() gpu.Caps }); ok {
		if hz := capper.GPUCaps().RefreshHz; hz >= 24 && hz <= 240 {
			ms := 1000 / hz
			if ms < 4 {
				ms = 4
			}
			return ms
		}
	}
	return fxScrollStepMs
}

// gpuScrollRing manages a fixed-RAM 2x-viewport tiled scroll ring in a single GPU texture slot.
// Any arbitrarily tall list, video grid, or dashboard (even >10,000 px) lives inside a compact
// ring texture (typically 4-6 tiles of 256 px = ~4-8 MB VRAM, 0 B Go heap, 0 B resident memfd
// after FALLOC_FL_PUNCH_HOLE).
type gpuScrollRing struct {
	slot       uint32
	owner      fxTexOwner
	gen        uint64
	surfGen    uint64
	texRev     uint64
	layoutKey  [32]byte
	texW       int
	texH       int
	tileH      int
	numTiles   int
	totalH     int
	viewportH  int
	tileIndex  []int    // per ring slot: resident content tile index (-1 = empty)
	tileHashes []uint64 // per ring slot: content hash of resident tile (0 = empty)
	top        int
}

func (sr *gpuScrollRing) invalidate() {
	sr.gen = 0
	sr.surfGen = 0
	sr.texRev = 0
	sr.texW, sr.texH = 0, 0
	for i := range sr.tileIndex {
		sr.tileIndex[i] = -1
		sr.tileHashes[i] = 0
	}
}

func (sr *gpuScrollRing) reset(g *gpuUIState, dev interface{ ReleaseFXTexture(uint32) }) {
	if sr.gen == 0 && g.texOwner[sr.slot] != sr.owner {
		return
	}
	sr.gen = 0
	sr.surfGen = 0
	sr.texRev = 0
	sr.layoutKey = [32]byte{}
	sr.texW, sr.texH, sr.tileH, sr.numTiles, sr.totalH, sr.viewportH, sr.top = 0, 0, 0, 0, 0, 0, 0
	sr.tileIndex = nil
	sr.tileHashes = nil
	if dev != nil {
		g.releaseOwned(dev, sr.slot, sr.owner)
	}
}

// ringGeometry computes tile height, ring tile count, and total ring texture height for a scroll
// viewport of height viewportH and content height totalH, respecting preferredTileH and maxTex.
func ringGeometry(viewportH, totalH, preferredTileH, maxTex int) (tileH, numTiles, texH int) {
	if viewportH <= 0 || totalH <= 0 {
		return 0, 0, 0
	}
	if maxTex <= 0 {
		maxTex = 4096
	}
	tileH = preferredTileH
	if tileH < 128 {
		tileH = 256
	}
	if tileH > 512 {
		tileH = 512
	}
	totalTiles := (totalH + tileH - 1) / tileH
	needH := max(2*viewportH, viewportH+2*tileH)
	ringTiles := (needH + tileH - 1) / tileH
	if totalTiles < ringTiles {
		ringTiles = totalTiles
	}
	maxTiles := maxTex / tileH
	if maxTiles < 2 {
		return 0, 0, 0
	}
	if ringTiles > maxTiles {
		ringTiles = maxTiles
	}
	if ringTiles < 1 {
		ringTiles = 1
	}
	return tileH, ringTiles, ringTiles * tileH
}

func preferredRingTileH(dev any) (tileH, maxTex int) {
	tileH, maxTex = 256, 4096
	if capper, ok := dev.(interface{ GPUCaps() gpu.Caps }); ok {
		c := capper.GPUCaps()
		if c.PreferredTileH >= 128 && c.PreferredTileH <= 512 {
			tileH = int(c.PreferredTileH)
		}
		if c.MaxTexSize > 0 {
			maxTex = int(c.MaxTexSize)
		}
	}
	return tileH, maxTex
}

// paintOwnedSurfaceGen claims slot for owner BEFORE painting so an upload failure after replacing
// the backing memfd never leaves a displaced owner believing its VRAM texture is still live, and
// returns the allocated FXSurface generation for PaintFXSurfaceRowsGen validation.
func (g *gpuUIState) paintOwnedSurfaceGen(
	dev interface {
		PaintFXSurface(slot uint32, w, h int, rect image.Rectangle, linear, punchAfter bool, paint func(dst *image.RGBA) (int, int, bool)) (gpu.FXSurface, error)
	},
	slot uint32, owner fxTexOwner, w, h int, rect image.Rectangle, linear, punchAfter bool,
	paint func(dst *image.RGBA) (int, int, bool),
) (uint64, error) {
	g.claimSlot(slot, owner)
	surf, err := dev.PaintFXSurface(slot, w, h, rect, linear, punchAfter, paint)
	if err != nil {
		if g.texOwner[slot] == owner {
			g.texOwner[slot] = fxOwnerNone
		}
		return 0, err
	}
	return surf.Gen, nil
}

// paintOwnedSurface wraps paintOwnedSurfaceGen when the caller does not perform subsequent partial
// row uploads on the surface.
func (g *gpuUIState) paintOwnedSurface(
	dev interface {
		PaintFXSurface(slot uint32, w, h int, rect image.Rectangle, linear, punchAfter bool, paint func(dst *image.RGBA) (int, int, bool)) (gpu.FXSurface, error)
	},
	slot uint32, owner fxTexOwner, w, h int, rect image.Rectangle, linear, punchAfter bool,
	paint func(dst *image.RGBA) (int, int, bool),
) error {
	_, err := g.paintOwnedSurfaceGen(dev, slot, owner, w, h, rect, linear, punchAfter, paint)
	return err
}

// sync ensures every tile covering [min(fromScroll,destScroll), max(fromScroll,destScroll)+viewportH]
// plus up to 1 lookahead tile on each side (never exceeding numTiles) is freshly rasterized in VRAM.
// If the animated jump exceeds the ring's capacity, sync prioritizes destScroll and returns
// snapped=true so the caller snaps straight to destScroll instead of sliding over uncached tiles.
// If the destination viewport itself exceeds numTiles, sync returns ok=false for explicit CPU fallback.
func (sr *gpuScrollRing) sync(
	d *Display,
	gen uint64,
	slot uint32,
	owner fxTexOwner,
	layoutKey [32]byte,
	dstOriginX, texW, viewportH, totalH int,
	fromScroll, destScroll int,
	tileHashFn func(tileK int) uint64,
	paintTileFn func(tileDst *image.RGBA, tileK, contentY0, contentY1 int),
) (snapped, ok bool) {
	sr.slot = slot
	sr.owner = owner
	prefTileH, maxTex := preferredRingTileH(d.dev)
	if texW <= 0 || texW > maxTex || viewportH <= 0 || totalH <= 0 {
		return false, false
	}
	tileH, numTiles, texH := ringGeometry(viewportH, totalH, prefTileH, maxTex)
	if numTiles == 0 || texH <= 0 {
		return false, false
	}
	totalTiles := (totalH + tileH - 1) / tileH

	loY := max(0, min(fromScroll, destScroll))
	hiY := min(totalH, max(fromScroll, destScroll)+viewportH)
	visLo := max(0, loY/tileH)
	visHi := min(totalTiles, (hiY+tileH-1)/tileH)
	if visHi <= visLo {
		visHi = min(totalTiles, visLo+1)
	}
	// If an instant jump (upward or downward) spans more tiles than the ring holds, prioritize the
	// destination viewport and tell the caller to snap instead of animating across uncached tiles.
	if visHi-visLo > numTiles {
		snapped = true
		visLo = max(0, destScroll/tileH)
		visHi = min(totalTiles, (destScroll+viewportH+tileH-1)/tileH)
		if visHi <= visLo {
			visHi = min(totalTiles, visLo+1)
		}
		if visHi-visLo > numTiles {
			// Destination viewport itself does not fit in the ring (e.g. tiny maxTex).
			// Never silently truncate visible tiles; fall back cleanly to CPU.
			return false, false
		}
	}
	lookLo, lookHi := visLo, visHi
	// Only rasterize off-screen lookahead tiles while actively scrolling so cold page opens at rest
	// (Local Dashboard, Drawer, Settings, Library, YouTube) paint strictly the visible viewport.
	if fromScroll != destScroll {
		if destScroll >= fromScroll && lookHi < totalTiles && lookHi-lookLo < numTiles {
			lookHi++
		}
		if destScroll <= fromScroll && lookLo > 0 && lookHi-lookLo < numTiles {
			lookLo--
		}
	}

	revs, hasRevs := slotRevsOf(d.dev)
	canSub := sr.gen == gen && sr.surfGen != 0 && d.gpuUI.texOwner[slot] == owner &&
		sr.layoutKey == layoutKey && sr.texW == texW && sr.texH == texH &&
		sr.tileH == tileH && sr.numTiles == numTiles && len(sr.tileIndex) == numTiles &&
		(!hasRevs || (sr.texRev != 0 && revs[slot] == sr.texRev))

	paintIntoSlot := func(ringDst *image.RGBA, tileK int, needClear bool) (int, int, int) {
		rs := tileK % numTiles
		y0 := rs * tileH
		y1 := y0 + tileH
		cY0 := tileK * tileH
		cY1 := min(cY0+tileH, totalH)
		if needClear {
			clearStripRows(ringDst, y0, y1)
		}
		tileDst := image.RGBA{
			Pix:    ringDst.Pix[y0*ringDst.Stride : y1*ringDst.Stride],
			Stride: ringDst.Stride,
			Rect:   image.Rect(dstOriginX, cY0, dstOriginX+texW, cY0+tileH),
		}
		paintTileFn(&tileDst, tileK, cY0, cY1)
		return y0, y1, brightestRGBARows(ringDst, y0, y1)
	}

	fullRebuild := func() (bool, bool) {
		sr.tileIndex = make([]int, numTiles)
		sr.tileHashes = make([]uint64, numTiles)
		for i := range sr.tileIndex {
			sr.tileIndex[i] = -1
		}
		// Compute tile hashes BEFORE painting so any async decode finishing mid-paint leaves a
		// mismatch and triggers a clean single-tile refresh on the next frame.
		preHashes := make([]uint64, lookHi-lookLo)
		for k := lookLo; k < lookHi; k++ {
			preHashes[k-lookLo] = tileHashFn(k)
		}
		sr.top = 0
		var top int
		var surfGen uint64
		var err error
		type initTile struct {
			k  int
			rs int
		}
		partialInit := lookHi-lookLo < numTiles &&
			d.dev.GPUCaps().FXAlloc() && d.dev.GPUCaps().RowsOnlyTex()
		if partialInit {
			initTiles := make([]initTile, 0, lookHi-lookLo)
			for k := lookLo; k < lookHi; k++ {
				initTiles = append(initTiles, initTile{k: k, rs: k % numTiles})
			}
			for i := 1; i < len(initTiles); i++ {
				v := initTiles[i]
				j := i - 1
				for j >= 0 && initTiles[j].rs > v.rs {
					initTiles[j+1] = initTiles[j]
					j--
				}
				initTiles[j+1] = v
			}
			first := true
			for i := 0; i < len(initTiles); {
				j := i + 1
				for j < len(initTiles) && initTiles[j].rs == initTiles[j-1].rs+1 {
					j++
				}
				run := initTiles[i:j]
				runY0 := run[0].rs * tileH
				runY1 := (run[len(run)-1].rs + 1) * tileH
				if first {
					d.gpuUI.claimSlot(slot, owner)
					var surf gpu.FXSurface
					surf, err = d.dev.PaintFXSurfacePartialInit(slot, texW, texH, image.Rect(0, 0, texW, texH), false, true, func(dst *image.RGBA) (int, int, bool) {
						clearStripRows(dst, runY0, runY1)
						for _, it := range run {
							_, _, bt := paintIntoSlot(dst, it.k, false)
							if bt > top {
								top = bt
							}
						}
						return runY0, runY1, true
					})
					if err != nil {
						if d.gpuUI.texOwner[slot] == owner {
							d.gpuUI.texOwner[slot] = fxOwnerNone
						}
						break
					}
					surfGen = surf.Gen
					first = false
				} else {
					_, err = d.dev.PaintFXSurfaceRowsGen(slot, surfGen, texW, texH, image.Rect(0, 0, texW, texH), false, true, func(dst *image.RGBA) (int, int, bool) {
						clearStripRows(dst, runY0, runY1)
						for _, it := range run {
							_, _, bt := paintIntoSlot(dst, it.k, false)
							if bt > top {
								top = bt
							}
						}
						return runY0, runY1, true
					})
					if err != nil {
						break
					}
				}
				i = j
			}
		} else {
			surfGen, err = d.gpuUI.paintOwnedSurfaceGen(d.dev, slot, owner, texW, texH, image.Rect(0, 0, texW, texH), false, true, func(dst *image.RGBA) (int, int, bool) {
				clear(dst.Pix)
				for k := lookLo; k < lookHi; k++ {
					_, _, bt := paintIntoSlot(dst, k, false)
					if bt > top {
						top = bt
					}
				}
				return 0, 0, true
			})
		}
		if err != nil {
			slog.Warn("gpu ui: scroll ring full paint failed", "slot", slot, "err", err)
			sr.invalidate()
			return false, false
		}
		for k := lookLo; k < lookHi; k++ {
			rs := k % numTiles
			sr.tileIndex[rs] = k
			sr.tileHashes[rs] = preHashes[k-lookLo]
		}
		sr.gen = gen
		sr.surfGen = surfGen
		if postRevs, ok := slotRevsOf(d.dev); ok {
			sr.texRev = postRevs[slot]
		} else {
			sr.texRev = 0
		}
		sr.layoutKey = layoutKey
		sr.texW, sr.texH = texW, texH
		sr.tileH, sr.numTiles = tileH, numTiles
		sr.totalH, sr.viewportH = totalH, viewportH
		sr.top = top
		return snapped, true
	}

	if !canSub {
		return fullRebuild()
	}

	type dirtyTile struct {
		k    int
		rs   int
		hash uint64
	}
	var dirty []dirtyTile
	for k := lookLo; k < lookHi; k++ {
		rs := k % numTiles
		h := tileHashFn(k)
		if sr.tileIndex[rs] == k && sr.tileHashes[rs] == h {
			continue
		}
		dirty = append(dirty, dirtyTile{k: k, rs: rs, hash: h})
	}
	if len(dirty) == 0 {
		sr.totalH = totalH
		sr.viewportH = viewportH
		return snapped, true
	}

	// If every visible+lookahead tile is dirty and exceeds the driver's partial-upload threshold,
	// do a single full glTexImage2D rebuild instead of multiple glTexSubImage2D uploads.
	partialPct := 45
	if capper, ok := any(d.dev).(interface{ GPUCaps() gpu.Caps }); ok {
		if p := int(capper.GPUCaps().PartialUploadPct); p > 0 {
			partialPct = p
		}
	}
	if len(dirty) == lookHi-lookLo && len(dirty)*tileH*100 >= texH*partialPct {
		return fullRebuild()
	}

	// Sort dirty tiles by ring slot (tiny slice, <= 16 tiles) and coalesce contiguous ring-slot
	// runs into one PaintFXSurfaceRowsGen upload per run (avoiding unpainted punched gaps).
	for i := 1; i < len(dirty); i++ {
		v := dirty[i]
		j := i - 1
		for j >= 0 && dirty[j].rs > v.rs {
			dirty[j+1] = dirty[j]
			j--
		}
		dirty[j+1] = v
	}
	for i := 0; i < len(dirty); {
		j := i + 1
		for j < len(dirty) && dirty[j].rs == dirty[j-1].rs+1 {
			j++
		}
		run := dirty[i:j]
		runY0 := run[0].rs * tileH
		runY1 := (run[len(run)-1].rs + 1) * tileH
		var runTop int
		_, err := d.dev.PaintFXSurfaceRowsGen(slot, sr.surfGen, texW, texH, image.Rect(0, 0, texW, texH), false, true, func(dst *image.RGBA) (int, int, bool) {
			for _, dt := range run {
				_, _, bt := paintIntoSlot(dst, dt.k, true)
				if bt > runTop {
					runTop = bt
				}
			}
			return runY0, runY1, true
		})
		if errors.Is(err, gpu.ErrSurfaceLost) {
			return fullRebuild()
		}
		if err != nil {
			slog.Warn("gpu ui: scroll ring tile upload failed", "slot", slot, "tile", run[0].k, "err", err)
			if d.gpuUI.texOwner[slot] == owner {
				d.gpuUI.texOwner[slot] = fxOwnerNone
			}
			sr.invalidate()
			return false, false
		}
		for _, dt := range run {
			sr.tileIndex[dt.rs] = dt.k
			sr.tileHashes[dt.rs] = dt.hash
		}
		if runTop > sr.top {
			sr.top = runTop
		}
		i = j
	}
	if postRevs, ok := slotRevsOf(d.dev); ok {
		sr.texRev = postRevs[slot]
	}
	sr.totalH = totalH
	sr.viewportH = viewportH
	return snapped, true
}

// tileQuads builds coalesced disjoint textured quads covering the full animated scroll range
// [min(fromScroll, toScroll), max(fromScroll, toScroll)+list.Dy()]. Adjacent resident tiles that
// do not cross the ring wrap boundary merge into a single quad (at most 1 quad with no wrap, or 2
// quads across a ring wrap), preserving exact 1:1 GL_NEAREST texel alignment with minimal vertices.
func (sr *gpuScrollRing) tileQuads(list image.Rectangle, fromScroll, toScroll float64, flags uint32) [][12]float32 {
	if sr.numTiles == 0 || sr.tileH <= 0 || sr.totalH <= 0 {
		return nil
	}
	loY := max(0, int(math.Floor(min(fromScroll, toScroll))))
	hiY := min(sr.totalH, int(math.Ceil(max(fromScroll, toScroll)))+list.Dy())
	totalTiles := (sr.totalH + sr.tileH - 1) / sr.tileH
	firstTile := max(0, loY/sr.tileH)
	lastTile := min(totalTiles, (hiY+sr.tileH-1)/sr.tileH)
	if lastTile <= firstTile {
		return nil
	}
	quads := make([][12]float32, 0, 2)
	x0, x1 := float32(list.Min.X), float32(list.Max.X)
	srcW := float32(sr.texW)
	for k := firstTile; k < lastTile; {
		rs0 := k % sr.numTiles
		if rs0 >= len(sr.tileIndex) || sr.tileIndex[rs0] != k {
			k++
			continue
		}
		cY0 := k * sr.tileH
		cY1 := min(cY0+sr.tileH, sr.totalH)
		prevRS := rs0
		k++
		for k < lastTile {
			rs := k % sr.numTiles
			if rs != prevRS+1 || rs >= len(sr.tileIndex) || sr.tileIndex[rs] != k {
				break
			}
			nextY0 := k * sr.tileH
			if nextY0 != cY1 {
				break
			}
			cY1 = min(nextY0+sr.tileH, sr.totalH)
			prevRS = rs
			k++
		}
		h := cY1 - cY0
		if h <= 0 {
			continue
		}
		srcY0 := float32(rs0 * sr.tileH)
		quads = append(quads, [12]float32{
			x0, float32(list.Min.Y + cY0), x1, float32(list.Min.Y + cY1),
			0, srcY0, srcW, srcY0 + float32(h),
			float32(flags), 1, 0, 0,
		})
	}
	return quads
}

// gpuScrollAnim drives 1:1 fingertip tracking while a finger is down on the glass and smooth
// 60 fps cubic ease-out ONLY after finger release (e.g. swipe/flick steps).
type gpuScrollAnim struct {
	key  [32]byte
	from float64
	to   int
	dur  float64
	at   time.Time
}

func (a *gpuScrollAnim) reset() {
	a.key = [32]byte{}
	a.from, a.to, a.dur = 0, 0, 0
	a.at = time.Time{}
}

func (a *gpuScrollAnim) snap(scroll int) {
	a.from = float64(scroll)
	a.to = scroll
	a.dur = 0
	a.at = time.Time{}
}

func (a *gpuScrollAnim) step(key [32]byte, scroll int, fingerDown bool, now time.Time, easeMs int) (fromScroll float64, durSec float32, everyMs, untilMs uint32) {
	if fingerDown {
		// 1:1 direct tracking while finger is touching the glass: zero rubbery easing lag.
		a.key = key
		a.from = float64(scroll)
		a.to = scroll
		a.dur = 0
		a.at = now
		return float64(scroll), 0, 0, 0
	}
	fromScroll = float64(scroll)
	baseDur := float64(easeMs) / 1000.0
	if a.key == key {
		cur := float64(a.to)
		prevDur := a.dur
		if prevDur <= 0 {
			prevDur = baseDur
		}
		var dt float64
		inFlight := false
		if !a.at.IsZero() && prevDur > 0 {
			dt = now.Sub(a.at).Seconds()
			if dt >= 0 && dt < prevDur {
				u := 1 - dt/prevDur
				ease := 1 - u*u*u
				cur = a.from + (float64(a.to)-a.from)*ease
				inFlight = true
			}
		}
		if a.to != scroll {
			fromScroll = cur
			everyMs = fxScrollStepMs
			untilMs = uint32(easeMs + fxScrollSlackMs)
			durSec = float32(baseDur)
			a.dur = baseDur
			a.at = now
		} else if inFlight && math.Abs(cur-float64(scroll)) > 0.5 {
			rem := prevDur - dt
			fromScroll = cur
			everyMs = fxScrollStepMs
			untilMs = uint32(rem*1000) + fxScrollSlackMs
			durSec = float32(rem)
			a.dur = rem
			a.at = now
		}
	}
	a.key = key
	a.from = fromScroll
	a.to = scroll
	return fromScroll, durSec, everyMs, untilMs
}

func sdfRectItem(r image.Rectangle, c color.RGBA, alpha, radius float32, flags uint32) [12]float32 {
	return [12]float32{
		float32(r.Min.X), float32(r.Min.Y), float32(r.Max.X), float32(r.Max.Y),
		float32(c.R) / 255, float32(c.G) / 255, float32(c.B) / 255, alpha,
		radius, float32(flags), 0, 0,
	}
}

func sdfThumbItem(x0, x1 float32, c color.RGBA, flags uint32) [12]float32 {
	return [12]float32{
		x0, 0, x1, 0,
		float32(c.R) / 255, float32(c.G) / 255, float32(c.B) / 255, 1,
		(x1 - x0) * 0.5, float32(flags | fxSDFFlagThumb), 0, 0,
	}
}

// gpuLayerFrame describes one complete GPU Layer Runtime frame (base backdrop + up to 3 page/SDF
// item sets; Set 3 is reserved for Mode B overlays).
const (
	animTargetNone uint8 = iota
	animTargetZone
	animTargetDash
	animTargetYTApp
	animTargetLib
)

type gpuLayerFrame struct {
	baseProg     uint32 // 0 defaults to fxProgLayerBase; e.g. fxProgBlurBase for v2 Kawase blur
	baseMode     float32
	baseReads    uint32
	dim0, dim1   float32
	dimDur       float32
	slideDistX   float32
	slideDur     float32
	slideElapsed float32

	// Scroll animation & clip shared across tiled strip quads and SDF scrollbar thumb.
	list       image.Rectangle
	fromScroll float64
	toScroll   int
	scrollDur  float32
	maxScroll  int
	fadePx     float32
	thumbH     float32
	thumbPadY  float32

	// Optional Set 0 textured quads (e.g. primary t1 ring OR drawer t4 panel) or custom items.
	set0Prog   uint32
	set0Reads  uint32
	set0TexW   int
	set0TexH   int
	set0Params [][4]float32
	set0Quads  [][12]float32

	// Optional Set 1 textured quads (e.g. drawer t5 row ring) or custom items (e.g. weather).
	set1Prog   uint32
	set1Reads  uint32
	set1TexW   int
	set1TexH   int
	set1Params [][4]float32
	set1Quads  [][12]float32

	// Optional Set 2 custom items (when set2Prog != 0; otherwise Set 2 renders sdfQuads via
	// fxProgQuadSDF for thumb, press tint, and dashboard handle).
	set2Prog   uint32
	set2Reads  uint32
	set2TexW   int
	set2TexH   int
	set2Params [][4]float32
	set2Quads  [][12]float32
	sdfQuads   [][12]float32
	pressQuads [][12]float32 // transient touch press SDF quads; rendered live but automatically omitted from t3 snapshots

	everyMs              uint32
	untilMs              uint32
	baseTop              int
	portalPill           image.Rectangle
	clearAlerts          bool
	forceHeader          bool
	suppressDashTimers   bool
	extraModeB           dashExtraModeB
	ytappActive          bool
	appsActive           bool
	keepCanvasFresh      bool   // preserve clean CPU canvas_tex freshness when baseMode==fxBaseModeCanvas and Mode B wrote nothing
	preserveLive         bool   // overlay frame (Drawer/Picker/Modal): do not clear underlying page's lastLive receipt
	snapshotSource       string // optional page ID ("dash", "board", "settings", "slide_static", "drawer", etc.) to retain settled receipt
	snapshotDropSet0Tail int    // trailing Set 0 item count (e.g. transient board tap pulse) excluded from t3 snapshots
	snapshotDropSDFTail  int    // legacy trailing SDF count excluded from snapshot (prefer pressQuads)
	animTarget           uint8  // optional animation timestamp retimed right at GPU submission
}

func (r *renderer) retimeAnim(target uint8, at time.Time) {
	switch target {
	case animTargetZone:
		r.retimeZoneAnim(at)
	case animTargetDash:
		r.retimeDashAnim(at)
	case animTargetYTApp:
		r.retimeYTAppAnim(at)
	case animTargetLib:
		r.zmu.Lock()
		if r.libAnim.active {
			r.libAnim.at = at
		}
		r.zmu.Unlock()
	}
}

func (d *Display) presentGPULayerFrame(s scene, gen uint64, f gpuLayerFrame) (time.Duration, bool) {
	// Prepare Mode B overlays first (pre-paint descriptor cache -> 0 CPU paint/scan/upload on hit).
	// Preparing up front also verifies overlay shader availability before touching GPU state.
	prep, ok := d.prepareModeBOverlay(s, gen, f.portalPill, f.forceHeader, !f.suppressDashTimers, f.extraModeB)
	if !ok {
		return 0, false
	}
	// If the base shader samples canvas_tex directly (not blurred t8), refuse to present when Mode B
	// has bands (because Mode B writes transparent overlay strips into canvas_tex, overwriting the backdrop!).
	if f.baseMode == fxBaseModeCanvas && f.baseProg != fxProgBlurBase && len(prep.bands) > 0 {
		return 0, false
	}

	// Capture the clean live snapshot BEFORE critical-notification pulse alters base/sets,
	// excluding transient pressQuads (and legacy snapshotDropSDFTail) and any t4/t5 overlay quads
	// (e.g. YouTube keyboard) that an overlay modal will overwrite.
	var snap gpuLayerFrame
	if f.snapshotSource != "" {
		snap = f
		snap.pressQuads = nil
		snap.fromScroll = float64(f.toScroll)
		snap.scrollDur = 0
		snap.slideDistX = 0
		snap.slideDur = 0
		snap.slideElapsed = 0
		if f.snapshotSource != "drawer" {
			snap.dim0 = 1
			snap.dim1 = 1
			snap.dimDur = 0
		} else {
			snap.dim0 = f.dim1
			snap.dimDur = 0
		}
		keepSet0 := len(f.set0Quads) - f.snapshotDropSet0Tail
		if keepSet0 > 0 {
			snap.set0Quads = append([][12]float32(nil), f.set0Quads[:keepSet0]...)
		} else {
			snap.set0Quads = nil
		}
		const overlaySlots = (1 << fxSlotDrawer) | (1 << fxSlotDrawerRow)
		if f.snapshotSource != "drawer" && (f.set1Reads&overlaySlots) != 0 {
			snap.set1Prog, snap.set1Reads, snap.set1Quads = 0, 0, nil
		} else {
			snap.set1Quads = append([][12]float32(nil), f.set1Quads...)
		}
		keepSDF := len(f.sdfQuads) - f.snapshotDropSDFTail
		if keepSDF > 0 {
			snap.sdfQuads = append([][12]float32(nil), f.sdfQuads[:keepSDF]...)
		} else {
			snap.sdfQuads = nil
		}
	}

	baseProg := f.baseProg
	baseReads := f.baseReads
	baseParams := [][4]float32{
		{f.baseMode, f.dim0, f.dim1, f.dimDur},
		{f.slideElapsed, 0, 0, 0},
	}
	set0Quads := f.set0Quads
	set1Quads := f.set1Quads
	set2Prog := f.set2Prog
	set2Reads := f.set2Reads
	set2Params := f.set2Params
	set2Quads := f.set2Quads
	sdfQuads := f.sdfQuads
	if len(f.pressQuads) > 0 {
		sdfQuads = make([][12]float32, 0, len(f.sdfQuads)+len(f.pressQuads))
		sdfQuads = append(sdfQuads, f.sdfQuads...)
		sdfQuads = append(sdfQuads, f.pressQuads...)
	}
	top := f.baseTop

	// When a critical notification is pulsing, the red screen wash covers everything beneath Set 3.
	// Skip Set 0, Set 1, and any custom Set 2 completely; on v2 helpers paint solid base directly
	// (0 texture fetches, 0 Set 2 overdraw), falling back to a single full-screen Set 2 SDF quad on
	// stock helpers.
	if s.showNotification && s.notifyPulse > 0 {
		pc := pulseColor(s.notifyPulse)
		top = max(top, int(pc.R), int(pc.G), int(pc.B))
		set0Quads, set1Quads = nil, nil
		set2Prog, set2Reads, set2Params, set2Quads = 0, 0, nil, nil
		if d.gpuUI.ensureSpecializedBaseV2(d.dev) {
			baseProg = fxProgBaseSolid
			baseParams = [][4]float32{{float32(pc.R) / 255, float32(pc.G) / 255, float32(pc.B) / 255, 1}}
			baseReads = 0
			sdfQuads = nil
		} else {
			sdfQuads = [][12]float32{sdfRectItem(d.r.dst.Rect, pc, 1, 0, 0)}
		}
	} else if baseProg == 0 {
		if d.gpuUI.ensureSpecializedBaseV2(d.dev) {
			switch f.baseMode {
			case fxBaseModeT0:
				baseProg = fxProgBaseT0
			case fxBaseModeT2:
				baseProg = fxProgBaseT2
			case fxBaseModeT3:
				baseProg = fxProgBaseT3
			default:
				baseProg = fxProgLayerBase
			}
		} else {
			baseProg = fxProgLayerBase
		}
	}
	if len(prep.quads) > 0 && prep.ovTop > top {
		top = prep.ovTop
	}

	everyMs, untilMs := f.everyMs, f.untilMs
	if everyMs == fxScrollStepMs {
		everyMs = fxRefreshStepMs(d.dev)
	}
	if d.dev.LiftBusy() {
		everyMs, untilMs = 0, 0
	}

	var set0Params, set1Params, sdfParams [][4]float32
	if len(set0Quads) > 0 {
		set0Params, _ = resolveLayerSetParams(f.set0Prog, f.set0Params, f.set0TexW, f.set0TexH, f, false)
	}
	if len(set1Quads) > 0 {
		set1Params, _ = resolveLayerSetParams(f.set1Prog, f.set1Params, f.set1TexW, f.set1TexH, f, false)
	}
	if set2Prog != 0 && len(set2Quads) > 0 {
		set2Params, _ = resolveLayerSetParams(set2Prog, set2Params, f.set2TexW, f.set2TexH, f, false)
	} else if len(sdfQuads) > 0 {
		set2Prog = fxProgQuadSDF
		set2Reads = 0
		sdfParams, _ = resolveLayerSetParams(fxProgQuadSDF, nil, 0, 0, f, false)
		set2Params = sdfParams
		set2Quads = sdfQuads
	}

	caps := d.dev.GPUCaps()
	var presented bool
	if caps.FXFrame() {
		sets := make([]gpu.FXFrameItemSet, 0, 4)
		if len(set0Quads) > 0 {
			sets = append(sets, gpu.FXFrameItemSet{
				ProgSlot: f.set0Prog, SetIdx: fxItemSetPrimary, Reads: f.set0Reads,
				Params: set0Params, Items: set0Quads,
			})
		}
		if len(set1Quads) > 0 {
			sets = append(sets, gpu.FXFrameItemSet{
				ProgSlot: f.set1Prog, SetIdx: fxItemSetList, Reads: f.set1Reads,
				Params: set1Params, Items: set1Quads,
			})
		}
		if set2Prog != 0 && len(set2Quads) > 0 {
			sets = append(sets, gpu.FXFrameItemSet{
				ProgSlot: set2Prog, SetIdx: fxItemSetSDF, Reads: set2Reads,
				Params: set2Params, Items: set2Quads,
			})
		}
		if len(prep.quads) > 0 {
			sets = append(sets, gpu.FXFrameItemSet{
				ProgSlot: fxProgOverlay, SetIdx: fxOverlayItemSet, Reads: 0,
				Items: prep.quads,
			})
		}
		spec := gpu.FXFrameSpec{
			BaseSlot:   baseProg,
			BaseReads:  baseReads,
			BaseParams: baseParams,
			Sets:       sets,
			SkipCanvas: prep.skipCanvas,
			EveryMs:    everyMs,
			UntilMs:    untilMs,
		}
		if !prep.skipCanvas && prep.dirtyY1 > prep.dirtyY0 && caps.CanvasBands() {
			spec.DirtyY0 = prep.dirtyY0
			spec.DirtyY1 = prep.dirtyY1
		}
		submitAt := time.Now()
		_, presented = d.dev.PresentFXFrame(spec, top)
		if presented && f.animTarget != animTargetNone {
			d.r.retimeAnim(f.animTarget, submitAt)
		}
	} else {
		if len(set0Quads) > 0 {
			if err := d.dev.SetFXItems(f.set0Prog, fxItemSetPrimary, set0Quads, set0Params, f.set0Reads); err != nil {
				slog.Warn("gpu ui: set0 items failed", "prog", f.set0Prog, "err", err)
				return 0, false
			}
		}
		if len(set1Quads) > 0 {
			if err := d.dev.SetFXItems(f.set1Prog, fxItemSetList, set1Quads, set1Params, f.set1Reads); err != nil {
				slog.Warn("gpu ui: set1 items failed", "prog", f.set1Prog, "err", err)
				d.dev.AbortFX()
				return 0, false
			}
		}
		if set2Prog != 0 && len(set2Quads) > 0 {
			if err := d.dev.SetFXItems(set2Prog, fxItemSetSDF, set2Quads, set2Params, set2Reads); err != nil {
				slog.Warn("gpu ui: set2 items failed", "prog", set2Prog, "err", err)
				d.dev.AbortFX()
				return 0, false
			}
		}
		if len(prep.quads) > 0 {
			if err := d.dev.SetFXItems(fxProgOverlay, fxOverlayItemSet, prep.quads, nil, 0); err != nil {
				slog.Warn("gpu ui: overlay items upload failed", "err", err)
				d.dev.AbortFX()
				return 0, false
			}
		}
		submitAt := time.Now()
		presented = d.dev.PresentFX(prep.skipCanvas, baseProg, baseParams, baseReads, everyMs, untilMs, top)
		if !presented {
			d.dev.AbortFX()
		} else if f.animTarget != animTargetNone {
			d.r.retimeAnim(f.animTarget, submitAt)
		}
	}
	if !presented {
		return 0, false
	}

	nextCap := d.commitModeBOverlay(s, gen, prep, f.portalPill, f.clearAlerts, f.ytappActive, f.appsActive, f.keepCanvasFresh)
	if f.snapshotSource == "drawer" {
		reads := snap.baseReads | snap.set0Reads | snap.set1Reads | snap.set2Reads
		deps, mask := captureSlotDeps(d.dev, reads)
		d.gpuUI.lastLiveSeq++
		d.gpuUI.drawerLive = gpuLastLiveFrame{
			valid:     true,
			seq:       d.gpuUI.lastLiveSeq,
			gen:       gen,
			page:      gpuPageDrawer,
			source:    "drawer",
			deps:      deps,
			depsMask:  mask,
			canvasSeq: d.dev.CanvasSeq(),
			frame:     snap,
		}
	} else if f.snapshotSource != "" {
		reads := snap.baseReads | snap.set0Reads | snap.set1Reads | snap.set2Reads
		deps, mask := captureSlotDeps(d.dev, reads)
		d.gpuUI.lastLiveSeq++
		d.gpuUI.lastLive = gpuLastLiveFrame{
			valid:     true,
			seq:       d.gpuUI.lastLiveSeq,
			gen:       gen,
			page:      parseGPUPageID(f.snapshotSource),
			source:    f.snapshotSource,
			deps:      deps,
			depsMask:  mask,
			canvasSeq: d.dev.CanvasSeq(),
			frame:     snap,
		}
	} else if !f.preserveLive {
		// Any non-snapshotable primary page frame (e.g. mid-transition deck/board A->B->C or
		// temporary pressed foreground) clears the prior receipt so an older page is never frozen.
		d.gpuUI.lastLive = gpuLastLiveFrame{}
	}
	return nextCap, true
}
