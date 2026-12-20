//go:build !dot && !spot

package display

import (
	"image"
	"log/slog"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only P2.14 1/4-resolution 2-pass Kawase modal blur pipeline (v2 helpers only):
//   - Slot 18 (fxProgKawase, FXPass): 4-tap diagonal Kawase downsample/blur using uv*size (immune
//     to mediump gl_FragCoord > 1024 px).
//   - Slot 19 (fxProgBlurBase, FXPresent): branchless backdrop sampling t8 (fxSlotBlurB) * dimK.
//   - Uses fxSlotBlurA (t7) and fxSlotBlurB (t8) at w/4 x h/4 with GL_LINEAR (only ~256 KB VRAM on
//     1280x800, 0 B resident memfd via AllocFXTexture punch-hole, <0.5 ms one-shot GPU cost).
//   - Gracefully skipped on stock abi=0 16-slot helpers (requires Caps().MaxPrograms > 19 and
//     Caps().ItemsToTex() / v2 compact 8-unit binding).

const (
	fxProgKawase   uint32 = 18 // FXPass: 4-tap Kawase blur (src -> t7, then t7 -> t8)
	fxProgBlurBase uint32 = 19 // FXPresent: branchless t8 * dimK backdrop
)

// fxKawasePassShader runs a 4-tap diagonal Kawase kernel.
//
//	p[0] = (srcMode, offsetTexels, dimK, 0)
//	       srcMode: 0=canvas, 1=t0, 2=t2, 3=t7
//	p[1] = (invSrcW, invSrcH, 0, 0)
const fxKawasePassShader = `
vec3 kawaseTap(vec2 u, float mode) {
	vec2 cu = clamp(u, vec2(0.001), vec2(0.999));
	if (mode < 0.5) {
		return texture2D(canvas, cu).rgb;
	}
	if (mode < 1.5) {
		return texture2D(t0, cu).rgb;
	}
	if (mode < 2.5) {
		return texture2D(t2, cu).rgb;
	}
	return texture2D(t7, cu).rgb;
}

vec4 pass(vec2 c) {
	float mode = p[0].x;
	vec2 d = p[1].xy * p[0].y;
	vec3 col = 0.25 * (
		kawaseTap(uv + vec2(-d.x, -d.y), mode) +
		kawaseTap(uv + vec2( d.x, -d.y), mode) +
		kawaseTap(uv + vec2(-d.x,  d.y), mode) +
		kawaseTap(uv + vec2( d.x,  d.y), mode)
	);
	return vec4(col * p[0].z, 1.0);
}
`

// fxBlurBaseShader renders the cached 1/4-res Kawase blurred backdrop from t8 with optional cubic
// dimming ease (matching fxLayerBaseShader's parameter layout).
//
//	p[0] = (0, dim0, dim1, dimDur)
//	p[1] = (slideElapsed, 0, 0, 0)
const fxBlurBaseShader = `
vec3 fx(vec2 c) {
	float dur = p[0].w;
	float t = dur > 0.001 ? clamp((since + p[1].x) / dur, 0.0, 1.0) : 1.0;
	float u = 1.0 - t;
	float dimK = mix(p[0].y, p[0].z, 1.0 - u * u * u);
	return texture2D(t8, c / csize).rgb * dimK;
}
`

type gpuBlurState struct {
	tried uint64
	ok    bool
	gen   uint64
	key   string
	w, h  int
}

func (g *gpuUIState) resetBlur(dev interface{ ReleaseFXTexture(uint32) }) {
	b := &g.blur
	if b.gen == 0 && g.texOwner[fxSlotBlurA] != fxOwnerBlur && g.texOwner[fxSlotBlurB] != fxOwnerBlur {
		return
	}
	b.gen, b.key, b.w, b.h = 0, "", 0, 0
	if dev != nil {
		g.releaseOwned(dev, fxSlotBlurA, fxOwnerBlur)
		g.releaseOwned(dev, fxSlotBlurB, fxOwnerBlur)
	}
}

func (g *gpuUIState) ensureBlurV2(dev interface {
	GPUFXGen() uint64
	SetFXProgram(slot, kind uint32, src string) error
}) uint64 {
	gen := g.ensureLayerRuntime(dev)
	if gen == 0 {
		return 0
	}
	if capper, ok := dev.(interface{ GPUCaps() gpu.Caps }); ok {
		c := capper.GPUCaps()
		if c.ABIVersion < 1 || c.MaxPrograms <= fxProgBlurBase || !c.ItemsToTex() {
			return 0
		}
	} else {
		return 0
	}
	if g.blur.tried == gen {
		if g.blur.ok {
			return gen
		}
		return 0
	}
	g.blur.tried = gen
	if err := dev.SetFXProgram(fxProgKawase, gpu.FXPass, fxKawasePassShader); err != nil {
		slog.Warn("gpu ui: kawase pass shader failed", "err", err)
		return 0
	}
	if err := dev.SetFXProgram(fxProgBlurBase, gpu.FXPresent, fxBlurBaseShader); err != nil {
		slog.Warn("gpu ui: blur base shader failed", "err", err)
		return 0
	}
	g.blur.ok = true
	return gen
}

// prepareKawaseBlur ensures t8 (fxSlotBlurB) holds a 2-pass 1/4-res Kawase blur of srcMode
// (0=canvas, 1=t0, 2=t2) for key. When already cached in VRAM, it queues zero passes (0 ms cost).
func (g *gpuUIState) prepareKawaseBlur(
	dev interface {
		GPUFXGen() uint64
		SetFXProgram(slot, kind uint32, src string) error
		AllocFXTexture(slot uint32, w, h int, linear bool) error
		SetFXPassEx(progSlot, toSlot uint32, params [][4]float32, reads uint32, rect image.Rectangle, oneShot, withItems bool) error
	},
	key string,
	srcMode float32,
	srcReads uint32,
	srcW, srcH int,
	dimK float32,
) bool {
	gen := g.ensureBlurV2(dev)
	if gen == 0 || srcW <= 0 || srcH <= 0 {
		return false
	}
	bw := max(srcW/4, 32)
	bh := max(srcH/4, 32)
	b := &g.blur
	if b.gen == gen && b.key == key && b.w == bw && b.h == bh &&
		g.texOwner[fxSlotBlurB] == fxOwnerBlur {
		return true
	}

	if b.gen != gen || b.w != bw || b.h != bh || g.texOwner[fxSlotBlurA] != fxOwnerBlur {
		g.claimSlot(fxSlotBlurA, fxOwnerBlur)
		if err := dev.AllocFXTexture(fxSlotBlurA, bw, bh, true); err != nil {
			if g.texOwner[fxSlotBlurA] == fxOwnerBlur {
				g.texOwner[fxSlotBlurA] = fxOwnerNone
			}
			slog.Warn("gpu ui: blur t7 alloc failed", "err", err)
			return false
		}
	}
	if b.gen != gen || b.w != bw || b.h != bh || g.texOwner[fxSlotBlurB] != fxOwnerBlur {
		g.claimSlot(fxSlotBlurB, fxOwnerBlur)
		if err := dev.AllocFXTexture(fxSlotBlurB, bw, bh, true); err != nil {
			if g.texOwner[fxSlotBlurB] == fxOwnerBlur {
				g.texOwner[fxSlotBlurB] = fxOwnerNone
			}
			slog.Warn("gpu ui: blur t8 alloc failed", "err", err)
			return false
		}
	}

	rect := image.Rect(0, 0, bw, bh)
	p1 := [][4]float32{
		{srcMode, 1.5, 1.0, 0},
		{1.0 / float32(srcW), 1.0 / float32(srcH), 0, 0},
	}
	if err := dev.SetFXPassEx(fxProgKawase, fxSlotBlurA, p1, srcReads, rect, true, false); err != nil {
		slog.Warn("gpu ui: kawase pass 1 failed", "err", err)
		return false
	}
	p2 := [][4]float32{
		{3.0, 2.5, dimK, 0},
		{1.0 / float32(bw), 1.0 / float32(bh), 0, 0},
	}
	if err := dev.SetFXPassEx(fxProgKawase, fxSlotBlurB, p2, 1<<fxSlotBlurA, rect, true, false); err != nil {
		slog.Warn("gpu ui: kawase pass 2 failed", "err", err)
		return false
	}
	b.gen, b.key, b.w, b.h = gen, key, bw, bh
	return true
}
