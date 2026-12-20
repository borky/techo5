//go:build linux

package gpu

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Fork-only Go client wrappers for techo5-gpu's OP_FX_* protocol (tools/gpu/techo5-gpu.c:79-104).
// Kept in a separate file so upstream gpu.go stays untouched beyond 3 lifecycle hook lines.

const (
	opFXProgram = 11
	opFXTexture = 12
	opFXPresent = 13
	opFXPass    = 14
	opFXItems   = 15
	opCaps      = 20

	// FXMaxPrograms is the upper bound for v2 helpers (negotiated dynamically via OP_CAPS;
	// pre-v2 helpers report 16 through the legacy shim).
	FXMaxPrograms = 32
	FXMaxTextures = 10
	FXMaxParams   = 32
	FXMaxItemSets = 4
	FXMaxItems    = 4096

	// Program kinds for SetFXProgram.
	FXPresent     uint32 = 0
	FXPass        uint32 = 1
	FXItems       uint32 = 2
	FXItemsOpaque uint32 = 3 // opaque quads with 4x4 Bayer lift dithering (v2 CAP_DITHERED_ITEMS)

	// OP_FX_TEXTURE flags.
	fxTexLinear   uint32 = 1 << 0
	fxTexRowsOnly uint32 = 1 << 1

	// OP_FX_PASS flags encoded in a[2]'s top bits.
	fxPassOneShot uint32 = 1 << 30
	fxPassItems   uint32 = 1 << 31

	// OP_CAPS feature bits (must match tools/gpu/techo5-gpu.c).
	CapPresentsAhead uint32 = 1 << 0
	CapHighPFrag     uint32 = 1 << 1
	CapSafeSelfTime  uint32 = 1 << 2
	CapFXLiftColor   uint32 = 1 << 3
	CapDitheredItems uint32 = 1 << 4
	CapRowsOnlyTex   uint32 = 1 << 5
	CapVideoSkipOver uint32 = 1 << 6
	CapItemsToTex    uint32 = 1 << 7
	CapPrecompileVar uint32 = 1 << 8
)

// Caps describes the active GPU helper's negotiated capabilities and normalized driver quirk
// parameters. Go consumes only these capability flags and numeric limits — never GPU vendor names
// (outside the single legacy fallback shim for pre-OP_CAPS helpers).
type Caps struct {
	ABIVersion       uint32
	Flags            uint32
	ReplyWaitMs      uint32
	MaxTexSize       uint32
	MaxTexUnits      uint32
	MaxFragUniforms  uint32
	MaxPrograms      uint32
	MaxTextures      uint32
	MaxItemSets      uint32
	RefreshHz        uint32
	PartialUploadPct uint32
	PreferredTileH   uint32
}

func (c Caps) PresentsAhead() bool    { return c.Flags&CapPresentsAhead != 0 }
func (c Caps) HasHighPFrag() bool     { return c.ABIVersion == 0 || c.Flags&CapHighPFrag != 0 }
func (c Caps) SafeSelfTime() bool     { return c.Flags&CapSafeSelfTime != 0 }
func (c Caps) FXLiftColor() bool      { return c.Flags&CapFXLiftColor != 0 }
func (c Caps) DitheredItems() bool    { return c.Flags&CapDitheredItems != 0 }
func (c Caps) RowsOnlyTex() bool      { return c.Flags&CapRowsOnlyTex != 0 }
func (c Caps) VideoSkipOverlay() bool { return c.Flags&CapVideoSkipOver != 0 }
func (c Caps) ItemsToTex() bool       { return c.Flags&CapItemsToTex != 0 }
func (c Caps) PrecompileVar() bool    { return c.Flags&CapPrecompileVar != 0 }

// ErrSurfaceLost is returned when a rows-only partial texture upload hits a fresh or resized GPU
// texture slot (e.g. after helper restart or slot eviction on a hole-punched memfd), telling the
// caller to repaint the whole surface before retrying.
var ErrSurfaceLost = errors.New("gpu: texture slot lost; full repaint required")

func legacyCaps() Caps {
	waitMs := uint32(3000)
	var flags uint32 = CapHighPFrag
	if kbaseGPU {
		waitMs = 8000
		flags |= CapPresentsAhead
	}
	return Caps{
		ABIVersion:       0,
		Flags:            flags,
		ReplyWaitMs:      waitMs,
		MaxTexSize:       4096,
		MaxTexUnits:      8,
		MaxFragUniforms:  32,
		MaxPrograms:      16,
		MaxTextures:      FXMaxTextures,
		MaxItemSets:      FXMaxItemSets,
		RefreshHz:        60,
		PartialUploadPct: 50,
		PreferredTileH:   256,
	}
}

func (h *helper) probeCaps() error {
	h.caps = legacyCaps()
	r, err := h.callWait(request{op: opCaps}, nil, replyWait)
	if err != nil {
		// Pre-v2 helpers reply -ENOSYS (StatusError); keep legacyCaps() and keep the helper running.
		// Transport / timeout errors leave the request/reply stream out of step and must drop the helper.
		var st *StatusError
		if errors.As(err, &st) {
			return nil
		}
		return err
	}
	if r.wire.a[0] < 48 {
		return nil
	}
	b := r.wire.text[:48]
	abi := binary.LittleEndian.Uint32(b[0:4])
	if abi == 0 {
		return nil
	}
	h.caps = Caps{
		ABIVersion:       abi,
		Flags:            binary.LittleEndian.Uint32(b[4:8]),
		ReplyWaitMs:      binary.LittleEndian.Uint32(b[8:12]),
		MaxTexSize:       binary.LittleEndian.Uint32(b[12:16]),
		MaxTexUnits:      binary.LittleEndian.Uint32(b[16:20]),
		MaxFragUniforms:  binary.LittleEndian.Uint32(b[20:24]),
		MaxPrograms:      binary.LittleEndian.Uint32(b[24:28]),
		MaxTextures:      binary.LittleEndian.Uint32(b[28:32]),
		MaxItemSets:      binary.LittleEndian.Uint32(b[32:36]),
		RefreshHz:        binary.LittleEndian.Uint32(b[36:40]),
		PartialUploadPct: binary.LittleEndian.Uint32(b[40:44]),
		PreferredTileH:   binary.LittleEndian.Uint32(b[44:48]),
	}
	return nil
}

func (h *helper) effectiveWait(wait time.Duration) time.Duration {
	if wait == replyWait && h.caps.ReplyWaitMs > 0 && wait >= 3*time.Second {
		return time.Duration(h.caps.ReplyWaitMs) * time.Millisecond
	}
	return wait
}

// Caps returns the negotiated capabilities of the currently running GPU helper (or conservative
// legacy defaults if no helper is open yet).
func (d *Display) Caps() Caps {
	mu.Lock()
	defer mu.Unlock()
	if running != nil {
		return running.caps
	}
	return legacyCaps()
}

type fxState struct {
	helper         *helper
	gen            uint64
	tex            [FXMaxTextures]*buffer
	texW           [FXMaxTextures]int
	texH           [FXMaxTextures]int
	texGen         [FXMaxTextures]uint64
	punched        [FXMaxTextures]bool
	budgetOverride uint64 // tests only
	params         *buffer
	items          [FXMaxItemSets]*buffer
}

func (f *fxState) resetSent() {
	for i, b := range f.tex {
		if b != nil {
			b.sent = nil
		}
		f.texW[i], f.texH[i] = 0, 0
		f.punched[i] = false
		f.texGen[i]++
	}
	if f.params != nil {
		f.params.sent = nil
	}
	for _, b := range f.items {
		if b != nil {
			b.sent = nil
		}
	}
}

func (f *fxState) close() {
	for i, b := range f.tex {
		if b != nil {
			b.close()
			f.tex[i] = nil
		}
		f.texW[i], f.texH[i] = 0, 0
		f.punched[i] = false
		f.texGen[i]++
	}
	if f.params != nil {
		f.params.close()
		f.params = nil
	}
	for i, b := range f.items {
		if b != nil {
			b.close()
			f.items[i] = nil
		}
	}
}

// sizedGrow ensures *b holds at least size bytes without reallocating when a smaller count arrives,
// avoiding memfd churn for dynamic OP_FX_ITEMS batches.
func sizedGrow(b **buffer, name string, size int) error {
	if *b != nil && len((*b).mem) >= size {
		return nil
	}
	if *b != nil {
		(*b).close()
	}
	nb, err := newBuffer(name, size)
	if err != nil {
		*b = nil
		return err
	}
	*b = nb
	return nil
}

// FXGen returns a non-zero generation number identifying the currently live helper instance (0 when
// no helper is running). When the helper restarts, FXGen advances so callers re-upload shaders and
// persistent textures.
func (d *Display) FXGen() uint64 {
	mu.Lock()
	defer mu.Unlock()
	if running == nil || d.shown == nil || d.shown.sent != running {
		return 0
	}
	if d.fx.helper != running {
		d.fx.helper = running
		d.fx.gen++
	}
	return d.fx.gen
}

// SetFXProgram compiles a GLES 2.0 shader program into slot of kind FXPresent, FXPass, FXItems,
// or FXItemsOpaque (when CAP_DITHERED_ITEMS is negotiated).
func (d *Display) SetFXProgram(slot, kind uint32, src string) error {
	return d.SetFXProgramEx(slot, kind, src, false)
}

// SetFXProgramEx compiles a shader program into slot; when precompileVariants is true on a v2
// helper, all LIFT/TONE variants are compiled upfront to avoid mid-animation shader hitches.
func (d *Display) SetFXProgramEx(slot, kind uint32, src string, precompileVariants bool) error {
	maxProgs := d.Caps().MaxPrograms
	if maxProgs == 0 {
		maxProgs = 16
	}
	maxKind := FXItems
	if d.Caps().DitheredItems() {
		maxKind = FXItemsOpaque
	}
	if slot >= maxProgs || kind > maxKind || len(src) == 0 || len(src) > 1<<20 {
		return errors.New("gpu: invalid FX program arguments")
	}
	if err := d.reopen(nil); err != nil {
		return err
	}
	fd, err := unix.MemfdCreate("techo5-fx-src", unix.MFD_CLOEXEC)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Ftruncate(fd, int64(len(src))); err != nil {
		return err
	}
	mem, err := unix.Mmap(fd, 0, len(src), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return err
	}
	copy(mem, src)
	_ = unix.Munmap(mem)

	var flags uint32
	if precompileVariants && d.Caps().PrecompileVar() {
		flags = 1
	}
	r, err := doRunning(request{op: opFXProgram, a: [7]uint32{slot, kind, flags}}, []int{fd}, helloWait)
	if err != nil {
		if msg := cstring(r.wire.text[:]); msg != "" {
			return fmt.Errorf("gpu: fx program slot %d: %w (%s)", slot, err, msg)
		}
		return err
	}
	return nil
}

// SetFXTexture uploads img (or rows y0..y1 when y1 > y0) into GPU texture slot (0..9).
func (d *Display) SetFXTexture(slot uint32, img *image.RGBA, linear bool, y0, y1 int) error {
	return d.setFXTexture(slot, img, linear, y0, y1, false)
}

// SetFXTextureRowsOnly uploads only rows y0..y1 into an already-live same-size texture slot,
// returning ErrSurfaceLost instead of widening to a full upload (enforcing punch-hole safety).
func (d *Display) SetFXTextureRowsOnly(slot uint32, img *image.RGBA, linear bool, y0, y1 int) error {
	if y1 <= y0 {
		return errors.New("gpu: rows-only upload requires y1 > y0")
	}
	return d.setFXTexture(slot, img, linear, y0, y1, true)
}

func (d *Display) setFXTexture(slot uint32, img *image.RGBA, linear bool, y0, y1 int, rowsOnly bool) error {
	if slot >= FXMaxTextures || img == nil {
		return errors.New("gpu: invalid FX texture arguments")
	}
	w, h := img.Rect.Dx(), img.Rect.Dy()
	maxTex := int(d.Caps().MaxTexSize)
	if maxTex <= 0 || maxTex > maxSide {
		maxTex = maxSide
	}
	if w <= 0 || h <= 0 || w > maxTex || h > maxTex || y0 < 0 || y1 < y0 || y1 > h {
		return errors.New("gpu: invalid FX texture bounds")
	}
	if err := d.reopen(nil); err != nil {
		return err
	}
	need := w * h * 4
	if err := sized(&d.fx.tex[slot], "techo5-fx-tex", need); err != nil {
		return err
	}
	b := d.fx.tex[slot]
	mu.Lock()
	sameLive := b.sent != nil && b.sent == running && d.fx.texW[slot] == w && d.fx.texH[slot] == h
	wasPunched := d.fx.punched[slot]
	mu.Unlock()
	if rowsOnly && !sameLive {
		return ErrSurfaceLost
	}
	rowBytes := w * 4
	firstRow, lastRow := 0, h
	if y1 > y0 && sameLive && (!wasPunched || rowsOnly) {
		firstRow, lastRow = y0, y1
	} else {
		y0, y1 = 0, 0
	}
	if img.Stride == rowBytes && firstRow == 0 && lastRow == h {
		copy(b.mem[:need], img.Pix[:need])
	} else {
		for y := firstRow; y < lastRow; y++ {
			srcOff := y * img.Stride
			dstOff := y * rowBytes
			copy(b.mem[dstOff:dstOff+rowBytes], img.Pix[srcOff:srcOff+rowBytes])
		}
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
			return ErrSurfaceLost
		}
		return err
	}
	mu.Lock()
	b.sent = hlp
	d.fx.texW[slot], d.fx.texH[slot] = w, h
	if !rowsOnly {
		d.fx.punched[slot] = false
	}
	mu.Unlock()
	return nil
}

// AllocFXTexture creates or resizes GPU texture slot (0..9) to w×h zeroed pixels (for OP_FX_PASS
// render targets) without allocating a Go image.RGBA.
func (d *Display) AllocFXTexture(slot uint32, w, h int, linear bool) error {
	maxTex := int(d.Caps().MaxTexSize)
	if maxTex <= 0 || maxTex > maxSide {
		maxTex = maxSide
	}
	if slot >= FXMaxTextures || w <= 0 || h <= 0 || w > maxTex || h > maxTex {
		return errors.New("gpu: invalid FX texture bounds")
	}
	if err := d.reopen(nil); err != nil {
		return err
	}
	need := w * h * 4
	if err := sized(&d.fx.tex[slot], "techo5-fx-tex", need); err != nil {
		return err
	}
	b := d.fx.tex[slot]
	clear(b.mem[:need])
	var flags uint32
	if linear {
		flags = 1
	}
	mu.Lock()
	fds := b.fdFor()
	mu.Unlock()
	_, hlp, err := callRunning(request{
		op: opFXTexture,
		a:  [7]uint32{slot, uint32(w), uint32(h), flags, 0, 0},
	}, fds, replyWait)
	if err != nil {
		return err
	}
	// Render targets are written by GL passes (never read back from memfd), so punch immediately.
	punched := unix.Fallocate(b.fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, int64(len(b.mem))) == nil
	mu.Lock()
	b.sent = hlp
	d.fx.texW[slot], d.fx.texH[slot] = w, h
	d.fx.punched[slot] = punched
	d.fx.texGen[slot]++
	mu.Unlock()
	return nil
}

// ReleaseFXTexture replaces a large GPU texture slot with a 1×1 pixel and closes the old memfd on
// both sides so closed menus/lists immediately return their RAM on memory-tight boards.
func (d *Display) ReleaseFXTexture(slot uint32) {
	if slot >= FXMaxTextures {
		return
	}
	b := d.fx.tex[slot]
	if b == nil || len(b.mem) <= 4 {
		return
	}
	b.close()
	mu.Lock()
	d.fx.tex[slot] = nil
	d.fx.texW[slot], d.fx.texH[slot] = 0, 0
	d.fx.punched[slot] = false
	d.fx.texGen[slot]++
	mu.Unlock()
	if err := d.reopen(nil); err != nil {
		return
	}
	if err := sized(&d.fx.tex[slot], "techo5-fx-tex", 4); err != nil {
		return
	}
	nb := d.fx.tex[slot]
	clear(nb.mem[:4])
	mu.Lock()
	fds := nb.fdFor()
	mu.Unlock()
	_, hlp, err := callRunning(request{
		op: opFXTexture,
		a:  [7]uint32{slot, 1, 1, 0, 0, 0},
	}, fds, replyWait)
	if err == nil {
		mu.Lock()
		nb.sent = hlp
		d.fx.texW[slot], d.fx.texH[slot] = 1, 1
		mu.Unlock()
	}
}

// SetFXPass runs a compiled FXPass shader into target texture slot toSlot (optionally restricted to
// rect; empty rect renders the whole texture) and queues it for self-timed FX redraws.
func (d *Display) SetFXPass(progSlot, toSlot uint32, params [][4]float32, reads uint32, rect image.Rectangle) error {
	return d.SetFXPassEx(progSlot, toSlot, params, reads, rect, false, false)
}

// SetFXPassEx runs an offscreen pass into toSlot with optional v2 flags: oneShot prevents replaying
// the pass on self-timed frames, and withItems flattens queued OP_FX_ITEMS sets into toSlot (pass
// progSlot = ^uint32(0) to clear toSlot transparent and draw items only).
func (d *Display) SetFXPassEx(progSlot, toSlot uint32, params [][4]float32, reads uint32, rect image.Rectangle, oneShot, withItems bool) error {
	maxProgs := d.Caps().MaxPrograms
	if maxProgs == 0 {
		maxProgs = 16
	}
	noBase := withItems && progSlot == ^uint32(0)
	if (!noBase && progSlot >= maxProgs) || toSlot >= FXMaxTextures || (reads>>toSlot&1) != 0 || len(params) > FXMaxParams {
		return errors.New("gpu: invalid FX pass arguments")
	}
	if withItems && !d.Caps().ItemsToTex() {
		return errors.New("gpu: helper does not support items-to-texture pass")
	}
	if err := d.reopen(nil); err != nil {
		return err
	}
	pfds, pb, err := d.writeFXParams(params)
	if err != nil {
		return err
	}
	var a4, a5 uint32
	if !rect.Empty() {
		a4 = uint32(rect.Min.X) | uint32(rect.Min.Y)<<16
		a5 = uint32(rect.Max.X) | uint32(rect.Max.Y)<<16
	}
	nWire := uint32(len(params))
	if oneShot && d.Caps().ItemsToTex() {
		nWire |= fxPassOneShot
	}
	if withItems {
		nWire |= fxPassItems
	}
	_, hlp, err := callRunning(request{
		op: opFXPass,
		a:  [7]uint32{progSlot, toSlot, nWire, reads, a4, a5},
	}, pfds, replyWait)
	if err != nil {
		return err
	}
	if pb != nil {
		mu.Lock()
		pb.sent = hlp
		mu.Unlock()
	}
	return nil
}

func (d *Display) writeFXParams(params [][4]float32) ([]int, *buffer, error) {
	if len(params) == 0 {
		return nil, nil, nil
	}
	if len(params) > FXMaxParams {
		return nil, nil, errors.New("gpu: too many FX params")
	}
	need := FXMaxParams * 4 * 4
	if err := sized(&d.fx.params, "techo5-fx-params", need); err != nil {
		return nil, nil, err
	}
	b := d.fx.params
	for i, v := range params {
		off := i * 16
		binary.LittleEndian.PutUint32(b.mem[off:], math.Float32bits(v[0]))
		binary.LittleEndian.PutUint32(b.mem[off+4:], math.Float32bits(v[1]))
		binary.LittleEndian.PutUint32(b.mem[off+8:], math.Float32bits(v[2]))
		binary.LittleEndian.PutUint32(b.mem[off+12:], math.Float32bits(v[3]))
	}
	mu.Lock()
	fds := b.fdFor()
	mu.Unlock()
	return fds, b, nil
}

// SetFXItems uploads a batch of instanced quad items (12 floats each) for the next PresentFX.
func (d *Display) SetFXItems(progSlot, set uint32, items [][12]float32, params [][4]float32, reads uint32) error {
	if progSlot >= FXMaxPrograms || set >= FXMaxItemSets || len(items) > FXMaxItems || len(params) > FXMaxParams {
		return errors.New("gpu: invalid FX items arguments")
	}
	if err := d.reopen(nil); err != nil {
		return err
	}
	var fds []int
	var has uint32
	var ib *buffer
	if len(items) > 0 {
		need := len(items) * 12 * 4
		if err := sizedGrow(&d.fx.items[set], "techo5-fx-items", need); err != nil {
			return err
		}
		ib = d.fx.items[set]
		src := unsafe.Slice((*byte)(unsafe.Pointer(&items[0])), need)
		copy(ib.mem[:need], src)
		mu.Lock()
		if ifds := ib.fdFor(); len(ifds) > 0 {
			fds = append(fds, ifds...)
			has |= 1
		}
		mu.Unlock()
	}
	pfds, pb, err := d.writeFXParams(params)
	if err != nil {
		return err
	}
	if len(pfds) > 0 {
		fds = append(fds, pfds...)
		has |= 2
	}
	_, hlp, err := callRunning(request{
		op: opFXItems,
		a:  [7]uint32{progSlot, uint32(len(items)), uint32(len(params)), reads, set, has},
	}, fds, replyWait)
	if err != nil {
		return err
	}
	mu.Lock()
	if ib != nil {
		ib.sent = hlp
	}
	if pb != nil {
		pb.sent = hlp
	}
	mu.Unlock()
	return nil
}

// PresentFX draws through progSlot, optionally skipping canvas re-upload (skipCanvas), answering
// early on the framebuffer path (ahead), and self-redrawing every everyMs ms for up to untilMs ms.
func (d *Display) PresentFX(src *image.RGBA, skipCanvas, ahead bool, progSlot uint32, params [][4]float32, reads, everyMs, untilMs uint32) error {
	if progSlot >= FXMaxPrograms || len(params) > FXMaxParams {
		return errors.New("gpu: invalid FX present arguments")
	}
	if !skipCanvas {
		b, err := d.bufferOf(src)
		if err != nil {
			return err
		}
		if err := d.reopen(b); err != nil {
			return err
		}
	} else {
		if err := d.reopen(nil); err != nil {
			return err
		}
	}
	pfds, pb, err := d.writeFXParams(params)
	if err != nil {
		return err
	}
	var flags uint32
	if skipCanvas {
		flags |= 1
	}
	if ahead {
		flags |= 2
	}
	_, hlp, err := callRunning(request{
		op: opFXPresent,
		a:  [7]uint32{flags, progSlot, uint32(len(params)), reads, everyMs, untilMs},
	}, pfds, replyWait)
	if err != nil {
		return err
	}
	if pb != nil {
		mu.Lock()
		pb.sent = hlp
		mu.Unlock()
	}
	return nil
}
