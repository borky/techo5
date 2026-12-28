//go:build !dot && !spot

package display

import (
	"fmt"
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
	fxProgCopyPass uint32 = 20 // FXPass: opaque base copy into t3 before withItems flatten
)

// fxCopyPassShader copies the active base surface (canvas/t0/t2) into t3 (fxSlotFrozen) before
// OP_FX_PASS(withItems=true) composites item sets 0..2 on top of it in a single GPU pass.
//
//	p[0] = (baseMode, dimK, 0, 0) -- baseMode: 0=canvas, 1=t0, 2=t2
const fxCopyPassShader = `
vec4 pass(vec2 c) {
	float m = p[0].x;
	vec3 col;
	if (m < 0.5) {
		col = texture2D(canvas, uv).rgb;
	} else if (m < 1.5) {
		col = texture2D(t0, uv).rgb;
	} else {
		col = texture2D(t2, uv).rgb;
	}
	return vec4(col * p[0].y, 1.0);
}
`

// fxKawasePassShader runs a 4-tap diagonal Kawase kernel.
//
//	p[0] = (srcMode, offsetTexels, dimK, 0)
//	       srcMode: 0=canvas, 1=t0, 2=t2, 3=t7, 4=t3, 5=t9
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
	if (mode < 3.5) {
		return texture2D(t7, cu).rgb;
	}
	if (mode < 4.5) {
		return texture2D(t3, cu).rgb;
	}
	return texture2D(t9, cu).rgb;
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

type gpuFreezeState struct {
	gen     uint64
	liveSeq uint64
	key     string
	source  string
	w, h    int
	top     int
}

// gpuLastLiveFrame records the settled layer-runtime parameters of the most recently presented
// primary GPU page (Dashboard or YouTube) so opening the Drawer, YouTube Options, or Thermostat
// sheet on a v2 helper can flatten it directly into t3 in <0.5 ms with zero CPU redraw.
type gpuLastLiveFrame struct {
	valid  bool
	seq    uint64
	gen    uint64
	source string
	frame  gpuLayerFrame
}

func (g *gpuUIState) clearLastLive(source string) {
	if source == "" || g.lastLive.source == source {
		g.lastLive = gpuLastLiveFrame{}
	}
}

func (g *gpuUIState) resetFreeze(dev interface{ ReleaseFXTexture(uint32) }) {
	f := &g.freeze
	if f.gen == 0 && f.key == "" && g.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		return
	}
	f.gen, f.liveSeq, f.key, f.source, f.w, f.h, f.top = 0, 0, "", "", 0, 0, 0
	if dev != nil {
		g.releaseOwned(dev, fxSlotFrozen, fxOwnerFreeze)
	}
}

func (g *gpuUIState) resetBlur(dev interface{ ReleaseFXTexture(uint32) }) {
	b := &g.blur
	if b.gen == 0 && b.key == "" && g.texOwner[fxSlotBlurA] != fxOwnerBlur && g.texOwner[fxSlotBlurB] != fxOwnerBlur {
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
		// Require ABI >= 2 and CAP_FX_ABORT so failed multi-set flatten uploads can always drain
		// queued item sets cleanly without leaking into the next frame.
		if c.ABIVersion < 2 || c.MaxPrograms <= fxProgCopyPass || !c.ItemsToTex() || !c.FXAbort() {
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
	if err := dev.SetFXProgram(fxProgCopyPass, gpu.FXPass, fxCopyPassShader); err != nil {
		slog.Warn("gpu ui: copy pass shader failed", "err", err)
		return 0
	}
	g.blur.ok = true
	return gen
}

// flattenLayerToT3 snapshots an existing GPU Layer Runtime frame (base + Set 0/1/2 items) directly
// into t3 (fxSlotFrozen) in a single v2 GPU pass (0 B Go heap, 0 B resident memfd, <0.5 ms).
func (d *Display) flattenLayerToT3(gen uint64, source, key string, liveSeq uint64, f gpuLayerFrame) bool {
	if d.dev == nil || d.r == nil {
		return false
	}
	if d.gpuUI.ensureBlurV2(d.dev) != gen {
		return false
	}
	w, h := d.r.w, d.r.h
	if w <= 0 || h <= 0 {
		return false
	}
	fr := &d.gpuUI.freeze
	if fr.gen == gen && fr.source == source && fr.liveSeq == liveSeq && fr.key == key && fr.w == w && fr.h == h &&
		d.gpuUI.texOwner[fxSlotFrozen] == fxOwnerFreeze {
		return true
	}
	// Never read t3 while flattening into t3.
	if f.baseMode == fxBaseModeT3 || (f.baseReads&(1<<fxSlotFrozen)) != 0 {
		return false
	}
	if fr.gen != gen || fr.w != w || fr.h != h || d.gpuUI.texOwner[fxSlotFrozen] != fxOwnerFreeze {
		pin := uint32(1<<fxSlotFrozen) | f.baseReads | f.set0Reads | f.set1Reads | f.set2Reads
		unpin := d.gpuUI.pinSlots(pin)
		defer unpin()
		d.gpuUI.claimSlot(fxSlotFrozen, fxOwnerFreeze)
		// Linear filtering is exact at 1:1 and gives smooth 1/4-res Kawase downsampling.
		if err := d.dev.AllocFXTexture(fxSlotFrozen, w, h, true); err != nil {
			if d.gpuUI.texOwner[fxSlotFrozen] == fxOwnerFreeze {
				d.gpuUI.texOwner[fxSlotFrozen] = fxOwnerNone
			}
			slog.Warn("gpu ui: freeze t3 alloc failed", "err", err)
			return false
		}
	}
	queued := false
	drainQueued := func() {
		if queued {
			d.dev.AbortFX()
			queued = false
		}
	}
	if len(f.set0Quads) > 0 {
		p := f.set0Params
		if len(p) == 0 {
			p = [][4]float32{
				{float32(f.toScroll), float32(f.toScroll), 0, float32(f.maxScroll)},
				{0, 0, 0, f.fadePx},
				{float32(f.list.Min.Y), float32(f.list.Max.Y), float32(max(f.set0TexW, 1)), float32(max(f.set0TexH, 1))},
			}
		} else {
			p = append([][4]float32(nil), p...)
			p[0][0], p[0][1], p[0][2] = float32(f.toScroll), float32(f.toScroll), 0
		}
		if err := d.dev.SetFXItems(f.set0Prog, fxItemSetPrimary, f.set0Quads, p, f.set0Reads); err != nil {
			slog.Warn("gpu ui: flatten set0 items failed", "err", err)
			return false
		}
		queued = true
	}
	if len(f.set1Quads) > 0 {
		p := f.set1Params
		if len(p) == 0 {
			p = [][4]float32{
				{float32(f.toScroll), float32(f.toScroll), 0, float32(f.maxScroll)},
				{0, 0, 0, f.fadePx},
				{float32(f.list.Min.Y), float32(f.list.Max.Y), float32(max(f.set1TexW, 1)), float32(max(f.set1TexH, 1))},
			}
		}
		if err := d.dev.SetFXItems(f.set1Prog, fxItemSetList, f.set1Quads, p, f.set1Reads); err != nil {
			drainQueued()
			slog.Warn("gpu ui: flatten set1 items failed", "err", err)
			return false
		}
		queued = true
	}
	if f.set2Prog != 0 && len(f.set2Quads) > 0 {
		p := f.set2Params
		if len(p) == 0 {
			p = [][4]float32{
				{0, 0, 0, 0},
				{0, 0, 0, 0},
				{0, float32(h), float32(max(f.set2TexW, 1)), float32(max(f.set2TexH, 1))},
			}
		}
		if err := d.dev.SetFXItems(f.set2Prog, fxItemSetSDF, f.set2Quads, p, f.set2Reads); err != nil {
			drainQueued()
			slog.Warn("gpu ui: flatten set2 items failed", "err", err)
			return false
		}
		queued = true
	} else if len(f.sdfQuads) > 0 {
		p := [][4]float32{
			{float32(f.toScroll), float32(f.toScroll), 0, float32(f.maxScroll)},
			{0, 0, 0, 0},
			{float32(f.list.Min.Y), float32(f.list.Max.Y), f.thumbH, f.thumbPadY},
		}
		if err := d.dev.SetFXItems(fxProgQuadSDF, fxItemSetSDF, f.sdfQuads, p, 0); err != nil {
			drainQueued()
			slog.Warn("gpu ui: flatten sdf items failed", "err", err)
			return false
		}
		queued = true
	}
	dim := f.dim1
	if dim <= 0 {
		dim = 1
	}
	copyParams := [][4]float32{{f.baseMode, dim, 0, 0}}
	withItems := len(f.set0Quads) > 0 || len(f.set1Quads) > 0 || len(f.set2Quads) > 0 || len(f.sdfQuads) > 0
	if err := d.dev.SetFXPassEx(fxProgCopyPass, fxSlotFrozen, copyParams, f.baseReads, image.Rect(0, 0, w, h), true, withItems); err != nil {
		drainQueued()
		slog.Warn("gpu ui: flatten pass to t3 failed", "err", err)
		return false
	}
	fr.gen, fr.liveSeq, fr.source, fr.key, fr.w, fr.h, fr.top = gen, liveSeq, source, key, w, h, f.baseTop
	return true
}

// snapshotLivePageToT3 flattens the most recently presented GPU page (Dashboard or YouTube) into t3
// if its source textures (t0/t1) are still live and un-displaced, or reuses an already-frozen t3
// keyed on the monotonic lastLive sequence number so scene changes behind an open overlay never
// re-flatten a stale frame.
func (d *Display) snapshotLivePageToT3(gen uint64, source string) (string, bool) {
	ll := d.gpuUI.lastLive
	if !ll.valid || ll.gen != gen || ll.source != source || ll.seq == 0 {
		return "", false
	}
	key := fmt.Sprintf("%s#%d|%dx%d", source, ll.seq, d.r.w, d.r.h)
	fr := &d.gpuUI.freeze
	if fr.gen == gen && fr.source == source && fr.liveSeq == ll.seq && fr.key == key &&
		fr.w == d.r.w && fr.h == d.r.h && d.gpuUI.texOwner[fxSlotFrozen] == fxOwnerFreeze {
		return fr.key, true
	}
	wantOwner := fxOwnerNone
	needStrip := true
	switch source {
	case "dash":
		wantOwner = fxOwnerDash
	case "board":
		wantOwner = fxOwnerBoard
	case "ytapp":
		wantOwner = fxOwnerYTApp
	case "calendar", "alert", "deck", "nowplaying":
		wantOwner = fxOwnerPages
		needStrip = false
	default:
		return "", false
	}
	if d.gpuUI.texOwner[fxSlotPage] != wantOwner || (needStrip && d.gpuUI.texOwner[fxSlotStrip] != wantOwner) {
		return "", false
	}
	if !d.flattenLayerToT3(gen, source, key, ll.seq, ll.frame) {
		return "", false
	}
	return key, true
}

// prepareKawaseBlur ensures t8 (fxSlotBlurB) holds a 2-pass 1/4-res Kawase blur of srcMode
// (0=canvas, 1=t0, 2=t2, 3=t7, 4=t3) for key. When already cached in VRAM, it queues zero passes.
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

	pin := uint32((1<<fxSlotBlurA)|(1<<fxSlotBlurB)) | srcReads
	defer g.pinSlots(pin)()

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

// prepareKawaseBlurToSlot renders a 2-pass 1/4-res Kawase blur of srcMode (0=canvas, 1=t0,
// 2=t2, 3=t7, 4=t3) into dstSlot (e.g. fxSlotAux t9 for Local Dashboard Glass wallpapers) using
// fxSlotBlurA (t7) as a transient scratch buffer. Runs in <1 ms on Mali vs ~84 ms on CPU.
func (g *gpuUIState) prepareKawaseBlurToSlot(
	dev interface {
		GPUFXGen() uint64
		SetFXProgram(slot, kind uint32, src string) error
		AllocFXTexture(slot uint32, w, h int, linear bool) error
		SetFXPassEx(progSlot, toSlot uint32, params [][4]float32, reads uint32, rect image.Rectangle, oneShot, withItems bool) error
	},
	dstSlot uint32,
	dstOwner fxTexOwner,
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
	pin := uint32((1<<fxSlotBlurA)|(1<<dstSlot)) | srcReads
	defer g.pinSlots(pin)()

	if g.blur.gen != gen || g.blur.w != bw || g.blur.h != bh || g.texOwner[fxSlotBlurA] != fxOwnerBlur {
		g.claimSlot(fxSlotBlurA, fxOwnerBlur)
		if err := dev.AllocFXTexture(fxSlotBlurA, bw, bh, true); err != nil {
			if g.texOwner[fxSlotBlurA] == fxOwnerBlur {
				g.texOwner[fxSlotBlurA] = fxOwnerNone
			}
			slog.Warn("gpu ui: blur scratch t7 alloc failed", "err", err)
			return false
		}
		g.blur.w, g.blur.h = bw, bh
	}
	g.claimSlot(dstSlot, dstOwner)
	if err := dev.AllocFXTexture(dstSlot, bw, bh, true); err != nil {
		if g.texOwner[dstSlot] == dstOwner {
			g.texOwner[dstSlot] = fxOwnerNone
		}
		slog.Warn("gpu ui: blur dst alloc failed", "slot", dstSlot, "err", err)
		return false
	}

	rect := image.Rect(0, 0, bw, bh)
	// Four 1/4-res Kawase ping-pong passes (offsets 1.5, 3.5, 5.5, 8.5) match CPU blurQuarterRes's
	// wide frost even on detailed high-contrast wallpapers while staying <1 ms on Mali.
	passes := []struct {
		srcMode float32
		reads   uint32
		toSlot  uint32
		off     float32
		invW    float32
		invH    float32
		dim     float32
	}{
		{srcMode, srcReads, fxSlotBlurA, 1.5, 1.0 / float32(srcW), 1.0 / float32(srcH), 1.0},
		{3.0, 1 << fxSlotBlurA, dstSlot, 3.5, 1.0 / float32(bw), 1.0 / float32(bh), 1.0},
		{5.0, 1 << dstSlot, fxSlotBlurA, 5.5, 1.0 / float32(bw), 1.0 / float32(bh), 1.0},
		{3.0, 1 << fxSlotBlurA, dstSlot, 8.5, 1.0 / float32(bw), 1.0 / float32(bh), dimK},
	}
	// If dstSlot != fxSlotAux (t9), fallback to the 2-pass blur since fxKawaseShader mode 5 samples t9.
	if dstSlot != fxSlotAux {
		passes = passes[:2]
		passes[1].off = 3.2
		passes[1].dim = dimK
	}
	for i, ps := range passes {
		p := [][4]float32{
			{ps.srcMode, ps.off, ps.dim, 0},
			{ps.invW, ps.invH, 0, 0},
		}
		if err := dev.SetFXPassEx(fxProgKawase, ps.toSlot, p, ps.reads, rect, true, false); err != nil {
			slog.Warn("gpu ui: kawase slot pass failed", "pass", i+1, "err", err)
			return false
		}
	}
	return true
}
