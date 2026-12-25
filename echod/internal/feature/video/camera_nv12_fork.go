//go:build !dot && !spot && !panel

package video

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Fork-only zero-copy GPU NV12 live camera decoder:
//   - Decodes camera HLS/RTSP streams directly into linear 8-bit NV12 (1.5 bytes/px vs 4 bytes/px
//     RGBA, with zero CPU YUV->RGBA conversion and capped <= 896x640 buffer scaled smoothly on GPU).
//   - Uses a 4-slot persistent memfd ring in slots 12..15 (disjoint from video's 0..7) with explicit
//     per-slot RWMutex + monotonic frame generation leases so neither CPU fallback reads (ReadPix)
//     nor synchronous GPU slot presents (WithSlot) can ever race against Next() writes or Close().

const (
	cameraNV12MaxW   = 1280
	cameraNV12MaxH   = 800
	cameraNV12SDMaxW = 896
	cameraNV12SDMaxH = 640
	cameraNV12Slots  = 4
)

// cameraNV12Buf owns one ring buffer (memfd slot or heap fallback) with RWMutex + versioned gen.
// Readers acquire RLock via ReadPix/WithSlot and verify !gone && gen == frameGen; writers (Next
// and Close) acquire Lock so no active CPU or GPU reader can ever see a torn or unmapped buffer.
type cameraNV12Buf struct {
	mu   sync.RWMutex
	slot *swNV12Slot
	fb   []byte
	gen  uint64
	gone bool
}

func (b *cameraNV12Buf) bytesLocked(size int) []byte {
	if b.slot != nil && !b.slot.gone && len(b.slot.mem) >= size {
		return b.slot.mem[:size]
	}
	if len(b.fb) >= size {
		return b.fb[:size]
	}
	return nil
}

// CameraNV12Frame describes one decoded NV12 camera frame backed by a leased ring buffer.
// Callers must access pixel bytes via ReadPix and GPU slots via WithSlot so the buffer's RLock
// and generation lease protect the entire read or synchronous GPU presentation.
type CameraNV12Frame struct {
	buf       *cameraNV12Buf
	frameGen  uint64
	size      int
	BufW      int
	BufH      int
	CropW     int
	CropH     int
	DispW     int
	DispH     int
	BT709     bool
	FullRange bool
}

// HasSlot reports whether this frame is backed by a persistent shared memfd video slot.
// Uses TryRLock so a stale descriptor never blocks the display behind a slow decoder read.
func (f *CameraNV12Frame) HasSlot() bool {
	if f == nil || f.buf == nil {
		return false
	}
	if !f.buf.mu.TryRLock() {
		return false
	}
	ok := !f.buf.gone && f.buf.gen == f.frameGen && f.buf.slot != nil
	f.buf.mu.RUnlock()
	return ok
}

// ReadPix invokes fn with the frame's raw NV12 bytes while holding the buffer's read lease and
// verifying the frame generation hasn't been overwritten or closed. Uses TryRLock so a delayed
// descriptor whose slot is already being overwritten or closed returns false immediately.
func (f *CameraNV12Frame) ReadPix(fn func(pix []byte)) bool {
	if f == nil || f.buf == nil || fn == nil || f.size <= 0 {
		return false
	}
	if !f.buf.mu.TryRLock() {
		return false
	}
	defer f.buf.mu.RUnlock()
	if f.buf.gone || f.buf.gen != f.frameGen {
		return false
	}
	pix := f.buf.bytesLocked(f.size)
	if len(pix) < f.size {
		return false
	}
	fn(pix)
	return true
}

// WithSlot invokes fn with the persistent video slot descriptor while holding the buffer's read
// lease across the synchronous GPU presentation, preventing Next() overwrite or Close() munmap.
// Uses TryRLock so a stale/busy descriptor never stalls the display thread behind io.ReadFull.
func (f *CameraNV12Frame) WithSlot(fn func(slotIdx, slotGen uint32, slotSize int, dupFD func() (int, bool)) error) (bool, error) {
	if f == nil || f.buf == nil || fn == nil || f.size <= 0 {
		return false, nil
	}
	if !f.buf.mu.TryRLock() {
		return false, nil
	}
	defer f.buf.mu.RUnlock()
	if f.buf.gone || f.buf.gen != f.frameGen || f.buf.slot == nil {
		return false, nil
	}
	sl := f.buf.slot
	return true, fn(sl.index, sl.gen, len(sl.mem), sl.dupFD)
}

// NewCameraNV12FrameForTest creates a heap-backed leased CameraNV12Frame for unit tests.
func NewCameraNV12FrameForTest(pix []byte, bufW, bufH, cropW, cropH, dispW, dispH int, bt709, fullRange bool) *CameraNV12Frame {
	cp := append([]byte(nil), pix...)
	b := &cameraNV12Buf{fb: cp, gen: 1}
	return &CameraNV12Frame{
		buf:       b,
		frameGen:  1,
		size:      len(cp),
		BufW:      bufW,
		BufH:      bufH,
		CropW:     cropW,
		CropH:     cropH,
		DispW:     dispW,
		DispH:     dispH,
		BT709:     bt709,
		FullRange: fullRange,
	}
}

// NewCameraNV12SlotFrameForTest creates a real memfd swNV12Slot-backed CameraNV12Frame for GPU
// integration tests, returning a close function to release the memfd cleanly.
func NewCameraNV12SlotFrameForTest(pix []byte, bufW, bufH, cropW, cropH, dispW, dispH int, bt709, fullRange bool) (*CameraNV12Frame, func(), error) {
	sl, err := newSWNV12Slot(uint32(gpu.MaxVideoSlots-1), len(pix), nextVideoSlotGen())
	if err != nil {
		return nil, nil, err
	}
	copy(sl.mem[:len(pix)], pix)
	b := &cameraNV12Buf{slot: sl, gen: 1}
	fr := &CameraNV12Frame{
		buf:       b,
		frameGen:  1,
		size:      len(pix),
		BufW:      bufW,
		BufH:      bufH,
		CropW:     cropW,
		CropH:     cropH,
		DispW:     dispW,
		DispH:     dispH,
		BT709:     bt709,
		FullRange: fullRange,
	}
	cleanup := func() {
		b.mu.Lock()
		b.gone = true
		if b.slot != nil {
			b.slot.close()
			b.slot = nil
		}
		b.mu.Unlock()
	}
	return fr, cleanup, nil
}

// CameraNV12 streams live NV12 camera frames directly into a 4-slot leased persistent memfd ring.
type CameraNV12 struct {
	d            *decoder
	bufW, bufH   int
	cropW, cropH int
	dispW, dispH int
	bt709        bool
	fullRange    bool
	bufs         [cameraNV12Slots]*cameraNV12Buf
	next         int
	lastIdx      int
	release      func()
}

// CameraNV12Ready reports whether the GPU path is active and can present zero-copy NV12 camera frames.
func CameraNV12Ready() bool {
	return gpuUp()
}

// cameraNV12Dims computes the aligned NV12 buffer size and active crop rect for a display target
// of dispW x dispH, capping to cameraNV12MaxW x cameraNV12MaxH (native 1280x800 on Show 8) while
// preserving aspect ratio.
func cameraNV12Dims(dispW, dispH, align int) (bufW, bufH, cropW, cropH int) {
	return cameraNV12DimsCapped(dispW, dispH, align, cameraNV12MaxW, cameraNV12MaxH)
}

func cameraNV12DimsCapped(dispW, dispH, align, maxW, maxH int) (bufW, bufH, cropW, cropH int) {
	if dispW < 2 || dispH < 2 || maxW < 2 || maxH < 2 {
		return 0, 0, 0, 0
	}
	cw, ch := dispW, dispH
	if cw > maxW {
		ch = ch * maxW / cw
		cw = maxW
	}
	if ch > maxH {
		cw = cw * maxH / ch
		ch = maxH
	}
	cw = max(cw&^1, 2)
	ch = max(ch&^1, 2)
	bw := alignWidth(cw, align)
	if bw < cw {
		bw = alignWidth(cw, 2)
	}
	return bw, ch, cw, ch
}

// cameraNV12Filter builds the ffmpeg filter outputting linear BT.709 limited-range NV12 frames.
// Uses proper filtered scaling ("bilinear" by default, or "area" when downscaling high-res Clear
// streams via cameraNV12FilterWithFlags) instead of fast_bilinear, which aliases badly on 2x-4x
// downscales and visibly degrades clarity compared to full-resolution snapshots.
func cameraNV12Filter(bufW, bufH, cropW, cropH int, covering bool) string {
	return cameraNV12FilterWithFlags(bufW, bufH, cropW, cropH, covering, "bilinear")
}

func cameraNV12FilterWithFlags(bufW, bufH, cropW, cropH int, covering bool, scaleFlags string) string {
	return cameraNV12FilterSpec(bufW, bufH, cropW, cropH, covering, scaleFlags, true, false)
}

// cameraNV12FilterSpec builds the ffmpeg NV12 filter. When convertColor is false, the stream's
// native YUV matrix and range pass straight through to the GPU NV12 shader (avoiding slow scalar
// libswscale color-range conversion on full-range yuvj420p 4K IP cameras, +67% faster on Show 8).
// When exactFit is true (source aspect already matches cropW x cropH and bufW == cropW), pad is
// omitted to avoid an extra full-frame copy per frame.
func cameraNV12FilterSpec(bufW, bufH, cropW, cropH int, covering bool, scaleFlags string, convertColor, exactFit bool) string {
	if scaleFlags == "" {
		scaleFlags = "bilinear"
	}
	colorOpts := ""
	if convertColor {
		colorOpts = ":out_color_matrix=bt709:out_range=limited"
	}
	if covering {
		f := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=increase:flags=%s%s,crop=%d:%d",
			cropW, cropH, scaleFlags, colorOpts, cropW, cropH)
		if bufW > cropW || bufH > cropH {
			f += fmt.Sprintf(",pad=%d:%d:0:0:color=black", bufW, bufH)
		}
		return f + ",format=nv12"
	}
	if exactFit && bufW == cropW && bufH == cropH {
		return fmt.Sprintf("scale=%d:%d:flags=%s%s,format=nv12", cropW, cropH, scaleFlags, colorOpts)
	}
	return fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease:flags=%s%s,pad=%d:%d:floor((%d-iw)/4)*2:floor((%d-ih)/4)*2:color=black,format=nv12",
		cropW, cropH, scaleFlags, colorOpts, bufW, bufH, cropW, cropH)
}

func cameraNV12Args(url string, h int, insecure bool, proxy string, filter string) []string {
	a := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-max_pixels", cameraMaxPixels}
	a = append(a, netArgs(url, caFileIf(), insecure, proxy)...)
	a = append(a, "-threads", strconv.Itoa(max(threads(h), 4)), "-re", "-live_start_index", "-1",
		"-fflags", "nobuffer", "-flags", "low_delay",
		"-probesize", "500000", "-analyzeduration", "500000",
		"-i", url,
		"-map", "0:v:0", "-an", "-sn", "-dn",
		"-vf", filter, "-fps_mode", "passthrough",
		"-f", "rawvideo", "-pix_fmt", "nv12", "pipe:3")
	return a
}

func cameraRTSPNV12Args(addr string, h int, filter string) []string {
	a := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-max_pixels", cameraMaxPixels}
	a = append(a, rtspInput("video", lookPicture)...)
	a = append(a, "-threads", strconv.Itoa(max(threads(h), 4)), "-i", addr,
		"-map", "0:v:0", "-an", "-sn", "-dn",
		"-vf", filter, "-fps_mode", "passthrough",
		"-f", "rawvideo", "-pix_fmt", "nv12", "pipe:3")
	return a
}

func newCameraNV12(d *decoder, bufW, bufH, cropW, cropH, dispW, dispH int, release func()) *CameraNV12 {
	c := &CameraNV12{
		d:       d,
		bufW:    bufW,
		bufH:    bufH,
		cropW:   cropW,
		cropH:   cropH,
		dispW:   dispW,
		dispH:   dispH,
		bt709:   true,
		lastIdx: -1,
		release: release,
	}
	size := bufW * bufH * 3 / 2
	gen := nextVideoSlotGen()
	baseSlot := uint32(gpu.MaxVideoSlots - cameraNV12Slots)
	for i := 0; i < cameraNV12Slots; i++ {
		if sl, err := newSWNV12Slot(baseSlot+uint32(i), size, gen); err == nil {
			c.bufs[i] = &cameraNV12Buf{slot: sl}
		} else {
			c.bufs[i] = &cameraNV12Buf{fb: make([]byte, size)}
		}
	}
	return c
}

// OpenCameraNV12 starts decoding an HLS camera stream directly into NV12 GPU slots.
func OpenCameraNV12(ctx context.Context, url string, dispW, dispH int, covering bool) (*CameraNV12, error) {
	if dispW <= 0 || dispH <= 0 || dispW&1 != 0 || dispH&1 != 0 {
		return nil, fmt.Errorf("video: a camera picture of %dx%d", dispW, dispH)
	}
	if !Installed() {
		return nil, errors.New("video: this image has no decoder")
	}
	bufW, bufH, cropW, cropH := cameraNV12Dims(dispW, dispH, gpu.NV12StrideAlign())
	if bufW <= 0 || bufH <= 0 {
		return nil, fmt.Errorf("video: invalid nv12 camera dims for %dx%d", dispW, dispH)
	}
	release := holdGuard()
	proxy, err := netGuard(ctx)
	if err != nil {
		release()
		return nil, err
	}
	filter := cameraNV12Filter(bufW, bufH, cropW, cropH, covering)
	d, err := start(ctx, cameraNV12Args(url, bufH, config.Get().Diag.InsecureTLS, proxy, filter), true, false)
	if err != nil {
		release()
		return nil, err
	}
	releaseWhenDone(d, release)
	return newCameraNV12(d, bufW, bufH, cropW, cropH, dispW, dispH, release), nil
}

// OpenCameraRTSPNV12 starts decoding an RTSP camera stream directly into NV12 GPU slots.
func OpenCameraRTSPNV12(ctx context.Context, addr, user, pass string, dispW, dispH int, covering bool) (*CameraNV12, error) {
	if dispW <= 0 || dispH <= 0 || dispW&1 != 0 || dispH&1 != 0 {
		return nil, fmt.Errorf("video: a camera picture of %dx%d", dispW, dispH)
	}
	if !Installed() || !CanRTSP() {
		return nil, errors.New("video: this image's decoder does not read RTSP")
	}
	if err := rtspFence(ctx); err != nil {
		return nil, err
	}
	u, err := rtspURL(addr, user, pass)
	if err != nil {
		return nil, err
	}
	bufW, bufH, cropW, cropH := cameraNV12Dims(dispW, dispH, gpu.NV12StrideAlign())
	if bufW <= 0 || bufH <= 0 {
		return nil, fmt.Errorf("video: invalid nv12 camera dims for %dx%d", dispW, dispH)
	}
	filter := cameraNV12Filter(bufW, bufH, cropW, cropH, covering)
	d, err := start(ctx, cameraRTSPNV12Args(u, bufH, filter), true, false)
	if err != nil {
		return nil, err
	}
	return newCameraNV12(d, bufW, bufH, cropW, cropH, dispW, dispH, nil), nil
}

// OpenCameraPipeNV12 starts decoding a live MPEG-TS video stream from input directly into the
// leased 4-slot GPU NV12 memfd ring using the network-isolated startPipe sandbox. srcW/srcH and
// bt709/fullRange come from the parsed H.264 SPS (0 if unknown); when srcW/srcH are known, native
// YUV passes straight through ffmpeg without CPU color-space conversion and the GPU shader applies
// the exact BT.601/BT.709 and limited/full matrix in hardware.
func OpenCameraPipeNV12(ctx context.Context, input *os.File, dispW, dispH, srcW, srcH int, bt709, fullRange, covering bool) (*CameraNV12, error) {
	if input == nil {
		return nil, errors.New("video: nil camera pipe input")
	}
	if dispW <= 0 || dispH <= 0 || dispW&1 != 0 || dispH&1 != 0 {
		return nil, fmt.Errorf("video: a camera picture of %dx%d", dispW, dispH)
	}
	if !Installed() {
		return nil, errors.New("video: this image has no decoder")
	}
	maxW, maxH := cameraNV12MaxW, cameraNV12MaxH
	scaleFlags := "bilinear"
	if srcW > 0 && srcH > 0 && srcW <= cameraNV12SDMaxW && srcH <= cameraNV12SDMaxH {
		// Small sub-streams (e.g. 640x360 fluent): avoid wasting CPU upscaling to 1280x720;
		// keep lightweight <=896x640 NV12 and let GPU GL_LINEAR handle the final stretch.
		maxW, maxH = cameraNV12SDMaxW, cameraNV12SDMaxH
	}
	bufW, bufH, cropW, cropH := cameraNV12DimsCapped(dispW, dispH, gpu.NV12StrideAlign(), maxW, maxH)
	if bufW <= 0 || bufH <= 0 {
		return nil, fmt.Errorf("video: invalid nv12 camera dims for %dx%d", dispW, dispH)
	}
	switch {
	case srcW > 0 && srcH > 0 && srcW*srcH > 2560*1440:
		// True 4K (>2K) downscaled ~3x to native 1280x720: fast_bilinear sustains ~20 fps on Show 8
		// without CPU color-range conversion while preserving 1:1 native 1280x720 display pixels.
		scaleFlags = "fast_bilinear"
	case srcW > cropW || srcH > cropH:
		scaleFlags = "area"
	}
	hasSPS := srcW > 0 && srcH > 0
	exactFit := hasSPS && int64(srcW)*int64(cropH) == int64(srcH)*int64(cropW)
	filter := cameraNV12FilterSpec(bufW, bufH, cropW, cropH, covering, scaleFlags, !hasSPS, exactFit)
	d, err := startPipe(ctx, cameraPipeArgs(bufH, srcW, srcH, filter, "nv12"), input)
	if err != nil {
		return nil, err
	}
	c := newCameraNV12(d, bufW, bufH, cropW, cropH, dispW, dispH, nil)
	if hasSPS {
		c.bt709 = bt709
		c.fullRange = fullRange
	}
	return c, nil
}

// acquireWriteSlot locks a ring slot that is neither the most recently published frame nor pinned
// by an active ReadPix/WithSlot reader.
func (c *CameraNV12) acquireWriteSlot() (int, *cameraNV12Buf) {
	for step := 0; step < cameraNV12Slots; step++ {
		idx := (c.next + step) % cameraNV12Slots
		if idx == c.lastIdx {
			continue
		}
		if c.bufs[idx].mu.TryLock() {
			c.next = (idx + 1) % cameraNV12Slots
			return idx, c.bufs[idx]
		}
	}
	// All non-latest slots are currently pinned by slow readers; block on the next non-latest slot.
	idx := c.next
	if idx == c.lastIdx {
		idx = (idx + 1) % cameraNV12Slots
	}
	c.next = (idx + 1) % cameraNV12Slots
	c.bufs[idx].mu.Lock()
	return idx, c.bufs[idx]
}

// Next reads the next NV12 frame into a write-locked free slot of the 4-slot ring, bumping its
// generation before writing so any delayed reader holding an older descriptor sees a stale gen.
func (c *CameraNV12) Next(wait time.Duration) (*CameraNV12Frame, error) {
	return c.readNextFrom(c.d.video, wait, true)
}

func (c *CameraNV12) readNextFrom(r io.Reader, wait time.Duration, hasDecoder bool) (*CameraNV12Frame, error) {
	size := c.bufW * c.bufH * 3 / 2
	idx, b := c.acquireWriteSlot()
	if b.gone {
		b.mu.Unlock()
		return nil, errors.New("video: camera stream: closed")
	}
	pix := b.bytesLocked(size)
	if len(pix) < size {
		b.mu.Unlock()
		return nil, errors.New("video: camera stream: closed")
	}
	// Bump generation BEFORE overwriting so any delayed reader holding a previous frame in this
	// slot observes gen mismatch even after the write finishes.
	b.gen++
	gen := b.gen
	if hasDecoder && c.d != nil {
		_ = c.d.video.SetReadDeadline(time.Now().Add(wait))
	}
	_, err := io.ReadFull(r, pix)
	b.mu.Unlock()
	if err != nil {
		if hasDecoder && c.d != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				select {
				case <-c.d.done:
				case <-time.After(250 * time.Millisecond):
				}
			}
			select {
			case <-c.d.done:
				if why := c.d.stderr.lastRawFinal(); why != "" {
					return nil, errors.New("video: camera stream: " + hideTokens(why))
				}
			default:
			}
		}
		return nil, fmt.Errorf("video: camera stream: %w", err)
	}
	c.lastIdx = idx
	return &CameraNV12Frame{
		buf:       b,
		frameGen:  gen,
		size:      size,
		BufW:      c.bufW,
		BufH:      c.bufH,
		CropW:     c.cropW,
		CropH:     c.cropH,
		DispW:     c.dispW,
		DispH:     c.dispH,
		BT709:     c.bt709,
		FullRange: c.fullRange,
	}, nil
}

// Close stops the decoder first (unblocking any in-flight io.ReadFull), then write-locks every
// ring slot in turn to drain all active writers and CPU/GPU readers before unmapping memfds.
func (c *CameraNV12) Close() {
	if c == nil {
		return
	}
	if c.d != nil {
		c.d.stop()
	}
	for i := range c.bufs {
		b := c.bufs[i]
		if b == nil {
			continue
		}
		b.mu.Lock()
		b.gone = true
		if b.slot != nil {
			b.slot.close()
			b.slot = nil
		}
		b.fb = nil
		b.mu.Unlock()
	}
	if c.release != nil {
		c.release()
	}
}

// NV12ToRGBA converts a linear NV12 frame into a dstW x dstH RGBA image for rare CPU-fallback
// draws (touch press, volume bar, drawer backdrop, or screenshots) so live NV12 cameras never
// flash blank when the GPU camera path yields to CPU.
func NV12ToRGBA(pix []byte, bufW, bufH, cropW, cropH int, bt709, fullRange bool, dstW, dstH int) *image.RGBA {
	if bufW <= 0 || bufH <= 0 || cropW <= 0 || cropH <= 0 || dstW <= 0 || dstH <= 0 {
		return nil
	}
	if cropW > bufW {
		cropW = bufW
	}
	if cropH > bufH {
		cropH = bufH
	}
	need := bufW * bufH * 3 / 2
	if len(pix) < need {
		return nil
	}
	out := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	uvBase := bufW * bufH
	// Fixed-point 10-bit coefficients matching BT.709 / BT.601 limited or full range.
	var cy, crv, cgu, cgv, cbu, yOff int32
	if fullRange {
		cy, yOff = 1024, 0
		if bt709 {
			crv, cgu, cgv, cbu = 1613, 192, 479, 1900
		} else {
			crv, cgu, cgv, cbu = 1436, 352, 731, 1815
		}
	} else {
		cy, yOff = 1192, 16
		if bt709 {
			crv, cgu, cgv, cbu = 1836, 218, 546, 2163
		} else {
			crv, cgu, cgv, cbu = 1634, 401, 833, 2066
		}
	}
	clampByte := func(v int32) uint8 {
		if v <= 0 {
			return 0
		}
		if v >= 255 {
			return 255
		}
		return uint8(v)
	}
	for dy := 0; dy < dstH; dy++ {
		sy := dy * cropH / dstH
		yRow := sy * bufW
		uvRow := uvBase + (sy>>1)*bufW
		dstRow := out.Pix[dy*out.Stride:]
		for dx := 0; dx < dstW; dx++ {
			sx := dx * cropW / dstW
			y := (int32(pix[yRow+sx]) - yOff) * cy
			uvIdx := uvRow + (sx &^ 1)
			u := int32(pix[uvIdx]) - 128
			v := int32(pix[uvIdx+1]) - 128
			r := (y + crv*v + 512) >> 10
			g := (y - cgu*u - cgv*v + 512) >> 10
			b := (y + cbu*u + 512) >> 10
			off := dx * 4
			dstRow[off] = clampByte(r)
			dstRow[off+1] = clampByte(g)
			dstRow[off+2] = clampByte(b)
			dstRow[off+3] = 255
		}
	}
	return out
}
