//go:build linux

package gpu

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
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

	FXMaxPrograms = 16
	FXMaxTextures = 10
	FXMaxParams   = 32
	FXMaxItemSets = 4
	FXMaxItems    = 4096

	// Program kinds for SetFXProgram.
	FXPresent uint32 = 0
	FXPass    uint32 = 1
	FXItems   uint32 = 2
)

type fxState struct {
	helper *helper
	gen    uint64
	tex    [FXMaxTextures]*buffer
	params *buffer
	items  [FXMaxItemSets]*buffer
}

func (f *fxState) resetSent() {
	for _, b := range f.tex {
		if b != nil {
			b.sent = nil
		}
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

// SetFXProgram compiles a GLES 2.0 shader program into slot (0..15) of kind FXPresent, FXPass, or FXItems.
func (d *Display) SetFXProgram(slot, kind uint32, src string) error {
	if slot >= FXMaxPrograms || kind > FXItems || len(src) == 0 || len(src) > 1<<20 {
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

	r, err := doRunning(request{op: opFXProgram, a: [7]uint32{slot, kind}}, []int{fd}, helloWait)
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
	if slot >= FXMaxTextures || img == nil {
		return errors.New("gpu: invalid FX texture arguments")
	}
	w, h := img.Rect.Dx(), img.Rect.Dy()
	if w <= 0 || h <= 0 || w > maxSide || h > maxSide || y0 < 0 || y1 < y0 || y1 > h {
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
	rowBytes := w * 4
	firstRow, lastRow := 0, h
	if y1 > y0 && b.sent != nil {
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
		flags = 1
	}
	mu.Lock()
	fds := b.fdFor()
	mu.Unlock()
	_, hlp, err := callRunning(request{
		op: opFXTexture,
		a:  [7]uint32{slot, uint32(w), uint32(h), flags, uint32(y0), uint32(y1)},
	}, fds, replyWait)
	if err != nil {
		return err
	}
	mu.Lock()
	b.sent = hlp
	mu.Unlock()
	return nil
}

// AllocFXTexture creates or resizes GPU texture slot (0..9) to w×h zeroed pixels (for OP_FX_PASS
// render targets) without allocating a Go image.RGBA.
func (d *Display) AllocFXTexture(slot uint32, w, h int, linear bool) error {
	if slot >= FXMaxTextures || w <= 0 || h <= 0 || w > maxSide || h > maxSide {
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
	mu.Lock()
	b.sent = hlp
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
	d.fx.tex[slot] = nil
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
		mu.Unlock()
	}
}

// SetFXPass runs a compiled FXPass shader into target texture slot toSlot (optionally restricted to
// rect; empty rect renders the whole texture) and queues it for self-timed FX redraws.
func (d *Display) SetFXPass(progSlot, toSlot uint32, params [][4]float32, reads uint32, rect image.Rectangle) error {
	if progSlot >= FXMaxPrograms || toSlot >= FXMaxTextures || (reads>>toSlot&1) != 0 || len(params) > FXMaxParams {
		return errors.New("gpu: invalid FX pass arguments")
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
	_, hlp, err := callRunning(request{
		op: opFXPass,
		a:  [7]uint32{progSlot, toSlot, uint32(len(params)), reads, a4, a5},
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
		if err := sized(&d.fx.items[set], "techo5-fx-items", need); err != nil {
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
