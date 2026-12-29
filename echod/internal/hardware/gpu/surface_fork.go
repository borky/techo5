//go:build linux

package gpu

import (
	"errors"
	"image"
	"syscall"

	"golang.org/x/sys/unix"
)

// Fork-only Memfd-Backed Direct-Paint Surface Pool:
//
// Painting directly into the shared memfd eliminates the extra Go-heap *image.RGBA copy (3x -> 2x
// RAM and zero upload memcpy). Static surfaces can additionally punch their memfd pages via
// FALLOC_FL_PUNCH_HOLE | FALLOC_FL_KEEP_SIZE immediately after GL upload (2x -> ~1x RAM while the
// texture stays live in GPU memory).
//
// Safety contract:
//   - Callers never retain *image.RGBA pointers to memfd memory across calls; the image header is
//     stack-scoped to the paint callback, and callers hold only a generation-tagged FXSurface handle.
//   - backingComplete is tracked independently from punched residency so a failed punch after a
//     previous punch never misclassifies a holey surface as fully backed.
//   - Punched slots may NEVER be read back or widened to a full upload from unrepainted memory;
//     rows-only updates enforce sameLive + expectedGen on Go and FX_TEX_ROWS_ONLY (-ESTALE/-EINVAL)
//     on v2+ helpers.
//   - Only FX texture memfds (never techo5-page / techo5-frame / EGLImage buffers) may be punched.

// FXSurface is an immutable, generation-tagged handle describing a live GPU FX texture slot.
type FXSurface struct {
	Slot uint32
	W, H int
	Gen  uint64
}

// FXTexResidentBytes returns the total resident bytes across all live, unpunched FX texture memfds.
func (d *Display) FXTexResidentBytes() uint64 {
	mu.Lock()
	defer mu.Unlock()
	return d.fxResidentBytesLocked(FXMaxTextures)
}

func (d *Display) fxResidentBytesLocked(excludeSlot uint32) uint64 {
	var total uint64
	for i := uint32(0); i < FXMaxTextures; i++ {
		if i == excludeSlot {
			continue
		}
		b := d.fx.tex[i]
		if b == nil || len(b.mem) <= 4 || d.fx.punched[i] {
			continue
		}
		total += uint64(len(b.mem))
	}
	return total
}

// PaintFXSurface paints directly into slot's shared memfd (zero heap RGBA, zero upload memcpy)
// and uploads it to the GPU. rect's size must equal (w, h); its Min offset lets callers paint in
// screen coordinates directly into the memfd.
//
// The paint callback returns (dirtyY0, dirtyY1, ok) in texture-relative rows [0..h]. Returning
// (0, 0, true) uploads the whole texture; returning ok=false aborts without uploading.
// When punchAfter is true, the memfd pages are reclaimed via FALLOC_FL_PUNCH_HOLE after upload.
func (d *Display) PaintFXSurface(
	slot uint32,
	w, h int,
	rect image.Rectangle,
	linear, punchAfter bool,
	paint func(dst *image.RGBA) (dirtyY0, dirtyY1 int, ok bool),
) (FXSurface, error) {
	return d.paintFXSurface(slot, 0, w, h, rect, linear, punchAfter, false, paint)
}

// PaintFXSurfaceRows updates only a sub-band of rows inside an already-live same-size GPU texture
// slot without widening to a full upload. Returns ErrSurfaceLost if the slot is fresh, resized, or
// on a new helper generation, enforcing punch-hole safety on both stock and v2+ helpers.
func (d *Display) PaintFXSurfaceRows(
	slot uint32,
	w, h int,
	rect image.Rectangle,
	linear, punchAfter bool,
	paint func(dst *image.RGBA) (dirtyY0, dirtyY1 int, ok bool),
) (FXSurface, error) {
	return d.paintFXSurface(slot, 0, w, h, rect, linear, punchAfter, true, paint)
}

// PaintFXSurfaceRowsGen is like PaintFXSurfaceRows but additionally requires the slot's live
// generation to match expectedGen (when expectedGen != 0), returning ErrSurfaceLost otherwise.
func (d *Display) PaintFXSurfaceRowsGen(
	slot uint32,
	expectedGen uint64,
	w, h int,
	rect image.Rectangle,
	linear, punchAfter bool,
	paint func(dst *image.RGBA) (dirtyY0, dirtyY1 int, ok bool),
) (FXSurface, error) {
	return d.paintFXSurface(slot, expectedGen, w, h, rect, linear, punchAfter, true, paint)
}

// PaintFXSurfacePartialInit allocates a fresh (w x h) GPU texture slot via OP_FX_ALLOC
// (glTexImage2D(..., NULL), zero bytes uploaded) and uploads only the rows [dirtyY0, dirtyY1)
// returned by paint via FX_TEX_ROWS_ONLY. This lets large scroll rings avoid zero-filling and
// uploading off-screen empty tiles on cold open. Falls back to PaintFXSurface on legacy helpers.
func (d *Display) PaintFXSurfacePartialInit(
	slot uint32,
	w, h int,
	rect image.Rectangle,
	linear, punchAfter bool,
	paint func(dst *image.RGBA) (dirtyY0, dirtyY1 int, ok bool),
) (FXSurface, error) {
	caps := d.Caps()
	if !caps.FXAlloc() || !caps.RowsOnlyTex() {
		return d.PaintFXSurface(slot, w, h, rect, linear, punchAfter, func(dst *image.RGBA) (int, int, bool) {
			clear(dst.Pix)
			_, _, ok := paint(dst)
			return 0, 0, ok
		})
	}
	if slot >= FXMaxTextures || paint == nil {
		return FXSurface{}, errors.New("gpu: invalid FX surface arguments")
	}
	maxTex := int(caps.MaxTexSize)
	if maxTex <= 0 || maxTex > maxSide {
		maxTex = maxSide
	}
	if w <= 0 || h <= 0 || w > maxTex || h > maxTex {
		return FXSurface{}, errors.New("gpu: invalid FX surface bounds")
	}
	if rect.Empty() {
		rect = image.Rect(0, 0, w, h)
	} else if rect.Dx() != w || rect.Dy() != h {
		return FXSurface{}, errors.New("gpu: FX surface rect size mismatch")
	}
	if err := d.reopen(nil); err != nil {
		return FXSurface{}, err
	}
	need := w * h * 4
	if err := d.ensureFXBudget(slot, uint64(need), uint64(need)); err != nil {
		return FXSurface{}, err
	}
	// Allocate backing GPU storage with NULL pixels (0 upload bytes) if not already this size,
	// or replace cleanly so no stale pixels remain in metadata.
	var allocFlags uint32
	if linear {
		allocFlags |= fxAllocLinear
	}
	_, allocHlp, err := callRunning(request{
		op: opFXAlloc,
		a:  [7]uint32{slot, uint32(w), uint32(h), allocFlags},
	}, nil, replyWait)
	if err != nil {
		return FXSurface{}, err
	}
	// fx_alloc_texture drops the helper's shm mapping for slot, so mirror that by clearing b.sent
	// before ensureFXTexBuf so the next OP_FX_TEXTURE re-sends the memfd descriptor.
	mu.Lock()
	if cur := d.fx.tex[slot]; cur != nil {
		cur.sent = nil
	}
	d.fx.texHelper[slot] = allocHlp
	d.fx.texW[slot], d.fx.texH[slot] = w, h
	d.fx.punched[slot] = true
	d.fx.backingComplete[slot] = false
	d.fx.texGen[slot]++
	d.fx.texRev[slot]++
	mu.Unlock()

	b, err := d.ensureFXTexBuf(slot, need)
	if err != nil {
		return FXSurface{}, err
	}
	dst := image.RGBA{
		Pix:    b.mem[:need],
		Stride: w * 4,
		Rect:   rect,
	}
	y0, y1, ok := paint(&dst)
	if !ok {
		return FXSurface{}, nil
	}
	if y0 < 0 || y1 <= y0 || y1 > h {
		return FXSurface{}, errors.New("gpu: invalid FX surface partial init row range")
	}
	var flags uint32 = fxTexRowsOnly
	if linear {
		flags |= fxTexLinear
	}
	mu.Lock()
	fds := b.fdFor()
	mu.Unlock()
	_, hlp, err := callRunning(request{
		op: opFXTexture,
		a:  [7]uint32{slot, uint32(w), uint32(h), flags, uint32(y0), uint32(y1)},
	}, fds, replyWait)
	if err != nil {
		return FXSurface{}, err
	}
	punched := false
	if punchAfter {
		if unix.Fallocate(b.fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, int64(len(b.mem))) == nil {
			punched = true
		}
	}
	mu.Lock()
	b.sent = hlp
	d.fx.texHelper[slot] = hlp
	d.fx.texW[slot], d.fx.texH[slot] = w, h
	d.fx.punched[slot] = punched
	d.fx.backingComplete[slot] = false
	d.fx.texGen[slot]++
	d.fx.texRev[slot]++
	gen := d.fx.texGen[slot]
	mu.Unlock()
	return FXSurface{Slot: slot, W: w, H: h, Gen: gen}, nil
}

func (d *Display) paintFXSurface(
	slot uint32,
	expectedGen uint64,
	w, h int,
	rect image.Rectangle,
	linear, punchAfter, rowsOnly bool,
	paint func(dst *image.RGBA) (dirtyY0, dirtyY1 int, ok bool),
) (FXSurface, error) {
	if slot >= FXMaxTextures || paint == nil {
		return FXSurface{}, errors.New("gpu: invalid FX surface arguments")
	}
	maxTex := int(d.Caps().MaxTexSize)
	if maxTex <= 0 || maxTex > maxSide {
		maxTex = maxSide
	}
	if w <= 0 || h <= 0 || w > maxTex || h > maxTex {
		return FXSurface{}, errors.New("gpu: invalid FX surface bounds")
	}
	if rect.Empty() {
		rect = image.Rect(0, 0, w, h)
	} else if rect.Dx() != w || rect.Dy() != h {
		return FXSurface{}, errors.New("gpu: FX surface rect size mismatch")
	}
	if err := d.reopen(nil); err != nil {
		return FXSurface{}, err
	}

	need := w * h * 4
	if err := d.ensureFXBudget(slot, uint64(need), uint64(need)); err != nil {
		return FXSurface{}, err
	}

	if rowsOnly {
		mu.Lock()
		b := d.fx.tex[slot]
		sameLive := b != nil && len(b.mem) == need && b.sent != nil && b.sent == running &&
			d.fx.texW[slot] == w && d.fx.texH[slot] == h &&
			(expectedGen == 0 || d.fx.texGen[slot] == expectedGen)
		mu.Unlock()
		if !sameLive {
			return FXSurface{}, ErrSurfaceLost
		}
	}

	b, err := d.ensureFXTexBuf(slot, need)
	if err != nil {
		return FXSurface{}, err
	}

	mu.Lock()
	sameLive := b.sent != nil && b.sent == running && d.fx.texW[slot] == w && d.fx.texH[slot] == h &&
		(!rowsOnly || expectedGen == 0 || d.fx.texGen[slot] == expectedGen)
	wasComplete := d.fx.backingComplete[slot]
	wasPunched := d.fx.punched[slot]
	mu.Unlock()
	if rowsOnly && !sameLive {
		return FXSurface{}, ErrSurfaceLost
	}

	// Wrap b.mem in a stack-local RGBA header so callers never retain a pointer past this call.
	dst := image.RGBA{
		Pix:    b.mem[:need],
		Stride: w * 4,
		Rect:   rect,
	}
	y0, y1, ok := paint(&dst)
	if !ok {
		return FXSurface{}, nil
	}
	if y0 < 0 || y1 < y0 || y1 > h {
		return FXSurface{}, errors.New("gpu: invalid FX surface dirty row range")
	}
	if rowsOnly && y1 <= y0 {
		return FXSurface{}, errors.New("gpu: rows-only surface upload requires y1 > y0")
	}
	if !rowsOnly && !wasComplete && y1 > y0 {
		// Never silently widen a partial ordinary paint over a previously punched/incomplete
		// backing — that would upload unrepainted zero holes to VRAM.
		return FXSurface{}, ErrSurfaceLost
	}
	if !sameLive {
		y0, y1 = 0, 0
	} else if y1 == y0 {
		y0, y1 = 0, 0
	}

	var flags uint32
	if linear {
		flags |= fxTexLinear
	}
	if rowsOnly && d.Caps().RowsOnlyTex() {
		flags |= fxTexRowsOnly
	}
	mu.Lock()
	fds := b.fdFor()
	mu.Unlock()
	_, hlp, err := callRunning(request{
		op: opFXTexture,
		a:  [7]uint32{slot, uint32(w), uint32(h), flags, uint32(y0), uint32(y1)},
	}, fds, replyWait)
	if err != nil {
		if rowsOnly && errors.Is(err, syscall.ESTALE) {
			return FXSurface{}, ErrSurfaceLost
		}
		return FXSurface{}, err
	}

	punched := false
	complete := (!rowsOnly && y0 == 0 && y1 == 0) || wasComplete
	if punchAfter || (wasPunched && rowsOnly) {
		// Reclaim backing shmem pages immediately; ignore ENOSYS/EOPNOTSUPP on exotic kernels.
		if unix.Fallocate(b.fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, int64(len(b.mem))) == nil {
			punched = true
			complete = false
		} else if !wasComplete {
			// If a previous punch already created holes, failing a later punch NEVER makes
			// the unrepainted regions complete again.
			complete = false
		}
	}

	mu.Lock()
	b.sent = hlp
	d.fx.texHelper[slot] = hlp
	d.fx.texW[slot], d.fx.texH[slot] = w, h
	d.fx.punched[slot] = punched
	d.fx.backingComplete[slot] = complete
	// Increment surface generation on every logical full replacement (not incremental rowsOnly)
	// so prior owners holding an earlier generation get ErrSurfaceLost on stale partial writes.
	if !rowsOnly || d.fx.texGen[slot] == 0 {
		d.fx.texGen[slot]++
	}
	d.fx.texRev[slot]++
	surf := FXSurface{Slot: slot, W: w, H: h, Gen: d.fx.texGen[slot]}
	mu.Unlock()
	return surf, nil
}

func (d *Display) fxBudgetLimit() uint64 {
	if d.fx.budgetOverride > 0 {
		return d.fx.budgetOverride
	}
	return FXTexBudgetBytes()
}
