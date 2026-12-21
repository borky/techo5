//go:build !dot && !panel

package video

import (
	"context"
	"fmt"
	"image"
	"io"
	"log/slog"
	"math"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/lib/safe"
)

// Fork-only GPU-accelerated NV12 software video path + shared video slot helpers + video telemetry:
//   - Decodes directly to linear 8-bit NV12 with an explicit FFmpeg color matrix & range contract
//     matching the GPU shader flags (BT.601/BT.709, limited/full).
//   - Allocates persistent memfd-backed frames (swNV12Slot) so io.ReadFull writes directly into
//     shared memory that techo5-gpu maps once via OP_VIDEO_SLOT — zero Go->memfd frame copy!
//   - Width alignment is driven by the active helper's decoupled nv12_stride_align capability.

const (
	nv12SWMaxW     = 1280
	nv12SWMaxH     = 720
	nv12SWMaxQueue = 8
)

var (
	frameReadyCh    = make(chan struct{}, 1)
	swSlotGenGlobal atomic.Uint32
)

// FrameReady returns a channel signaled whenever a decoder pushes a frame onto an empty ready
// queue, letting videoPainter wake immediately instead of polling on a 10 ms timer.
func FrameReady() <-chan struct{} { return frameReadyCh }

func signalFrameReady() {
	select {
	case frameReadyCh <- struct{}{}:
	default:
	}
}

// swNV12Slot holds a persistent memfd backing one software-decoded NV12 frame so techo5-gpu can
// map it once via OP_VIDEO_SLOT without a per-frame CPU copy.
type swNV12Slot struct {
	mu    sync.Mutex
	fd    int
	mem   []byte
	index uint32
	gen   uint32
	gone  bool
}

func newSWNV12Slot(index uint32, size int, gen uint32) (*swNV12Slot, error) {
	fd, err := unix.MemfdCreate("techo5-sw-nv12", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	if err := unix.Ftruncate(fd, int64(size)); err != nil {
		unix.Close(fd)
		return nil, err
	}
	mem, err := unix.Mmap(fd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	sl := &swNV12Slot{fd: fd, mem: mem, index: index, gen: gen}
	runtime.SetFinalizer(sl, (*swNV12Slot).close)
	return sl, nil
}

func (s *swNV12Slot) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone {
		return
	}
	s.gone = true
	runtime.SetFinalizer(s, nil)
	if s.mem != nil {
		_ = unix.Munmap(s.mem)
		s.mem = nil
	}
	if s.fd >= 0 {
		_ = unix.Close(s.fd)
		s.fd = -1
	}
}

func nextVideoSlotGen() uint32 {
	for {
		g := swSlotGenGlobal.Add(1)
		if g != 0 {
			return g
		}
	}
}

func closeSWSlots(frames []*Frame) {
	for _, fr := range frames {
		if fr != nil && fr.swSlot != nil {
			fr.Pix = nil
			fr.swSlot.close()
			fr.swSlot = nil
		}
	}
}

func (s *swNV12Slot) dupFD() (int, bool) {
	if s == nil {
		return -1, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone || s.fd < 0 {
		return -1, false
	}
	dup, err := unix.FcntlInt(uintptr(s.fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil || dup < 0 {
		return -1, false
	}
	return dup, true
}

// SharedSlot returns the persistent slot index, process-wide unique generation, byte size, and a
// race-free CLOEXEC fd duplicator for zero-copy GPU video presentation (OP_VIDEO_SLOT /
// OP_PRESENT_VIDEO_SLOT), working uniformly for both hardware vdec frames and software NV12 frames.
// Caller invokes dupFD() ONLY when registering or re-registering and MUST close the returned fd.
func (fr *Frame) SharedSlot() (slotIdx uint32, gen uint32, size int, dupFD func() (int, bool), ok bool) {
	if fr == nil {
		return 0, 0, 0, nil, false
	}
	if fr.slot != nil && fr.slotGen != 0 && fr.slot.Index >= 0 && fr.slot.Index < gpu.MaxVideoSlots && len(fr.slot.Mem) > 0 {
		sl := fr.slot
		return uint32(sl.Index), fr.slotGen, len(sl.Mem), sl.DupFD, true
	}
	if fr.swSlot != nil {
		sw := fr.swSlot
		sw.mu.Lock()
		valid := !sw.gone && sw.fd >= 0 && sw.index < gpu.MaxVideoSlots && len(sw.mem) > 0 && sw.gen != 0
		idx, g, sz := sw.index, sw.gen, len(sw.mem)
		sw.mu.Unlock()
		if valid {
			return idx, g, sz, sw.dupFD, true
		}
	}
	return 0, 0, 0, nil, false
}

// VideoStats exposes accurate video playback telemetry for profiling and diagnostics.
type VideoStats struct {
	Decoded     int
	Dequeued    int
	Presented   int
	Dropped     int
	DarkDropped int
	AVErr       time.Duration
}

// Stats returns live telemetry for the currently active video session.
func (f *Feature) Stats() VideoStats {
	f.mu.Lock()
	s := f.cur
	f.mu.Unlock()
	if s == nil {
		return VideoStats{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return VideoStats{
		Decoded:     s.read,
		Dequeued:    s.shown,
		Presented:   s.presented,
		Dropped:     s.dropped,
		DarkDropped: s.darkDropped,
		AVErr:       s.lastAVErr,
	}
}

// RecordPresent records whether a dequeued frame was actually presented on the panel or discarded
// because the display was dark, along with its instantaneous A/V clock error at presentation.
func (f *Feature) RecordPresent(fr *Frame, presented, darkDropped bool) {
	if fr == nil || fr.owner == nil {
		return
	}
	s := fr.owner
	var avErr time.Duration
	if presented {
		clk := s.clock()
		s.mu.Lock()
		avErr = clk - s.due(fr)
		s.presented++
		s.lastAVErr = avErr
		s.mu.Unlock()
		return
	}
	if darkDropped {
		s.mu.Lock()
		s.darkDropped++
		s.mu.Unlock()
	}
}

// alignWidth rounds w up to a multiple of align (or even when align <= 2), clamped to [max(2,align), nv12SWMaxW].
// Handles both power-of-two and arbitrary positive alignments safely.
func alignWidth(w, align int) int {
	if align <= 2 || align > 256 {
		a := even(w)
		if a < 2 {
			a = 2
		}
		if a > nv12SWMaxW {
			a = nv12SWMaxW
		}
		return a
	}
	var a int
	if align&(align-1) == 0 {
		a = (w + align - 1) &^ (align - 1)
	} else {
		a = ((w + align - 1) / align) * align
		a = even(a)
	}
	if a < align {
		a = align
	}
	if a > nv12SWMaxW {
		a = nv12SWMaxW
	}
	return a
}

// align64Width rounds w up to a multiple of 64 bytes (clamped to [64, nv12SWMaxW]).
func align64Width(w int) int { return alignWidth(w, 64) }

// nv12SWSize chooses the pinned NV12 frame dimensions for software decode on GPU using the active
// helper's decoupled nv12_stride_align capability:
//   - Keep native upright source size (width aligned to nv12_stride_align, height even) when at
//     most 1280x720 AND shrinking by no more than 2x per axis relative to the fitted screen size.
//   - Otherwise scale in NV12 to the fitted upright dimensions (aligned to nv12_stride_align).
func nv12SWSize(info Info, scr Screen) (bufW, bufH int, ok bool) {
	return nv12SWSizeWithAlign(info, scr, gpu.NV12StrideAlign())
}

func nv12SWSizeWithAlign(info Info, scr Screen, align int) (bufW, bufH int, ok bool) {
	dw, dh := info.Display()
	if dw < 64 || dh < 64 || scr.W < 64 || scr.H < 64 {
		return 0, 0, false
	}
	fit := FitIn(info, scr)
	if fit.W < 2 || fit.H < 2 {
		return 0, 0, false
	}
	srcW := max(even(int(math.Round(dw))), 2)
	srcH := max(even(int(math.Round(dh))), 2)
	if srcW <= nv12SWMaxW && srcH <= nv12SWMaxH && srcW <= fit.W*2 && srcH <= fit.H*2 {
		return alignWidth(srcW, align), srcH, true
	}
	return alignWidth(fit.W, align), fit.H, true
}

// nv12SWSpec computes the GPU linear-NV12 crop and destination geometry for aspect on scr.
func nv12SWSpec(info Info, scr Screen, bufW, bufH int, aspect Aspect) gpu.MM21 {
	fit, cut := PlaceIn(info, scr, aspect)
	cw := min(max(even(int(math.Round(float64(bufW)*cut.W))), 2), bufW)
	ch := min(max(even(int(math.Round(float64(bufH)*cut.H))), 2), bufH)
	cx := even((bufW - cw) / 2)
	cy := even((bufH - ch) / 2)
	return gpu.MM21{
		BufW:      bufW,
		BufH:      bufH,
		Crop:      image.Rect(cx, cy, cx+cw, cy+ch),
		Dst:       image.Rect(fit.X, fit.Y, fit.X+fit.W, fit.Y+fit.H),
		BT709:     info.BT709,
		FullRange: info.FullRange,
		Linear:    true,
	}
}

// FilterNV12 builds the lightweight NV12 ffmpeg filter graph with an explicit output color matrix
// and range contract matching the GPU shader flags (BT.601/BT.709, limited/full).
func FilterNV12(i Info, bufW, bufH int) string {
	r := FrameRate(i.FPS)
	mat := "bt601"
	if i.BT709 {
		mat = "bt709"
	}
	rng := "limited"
	if i.FullRange {
		rng = "full"
	}
	return fmt.Sprintf("fps=fps=%s,scale=%d:%d:flags=fast_bilinear:out_color_matrix=%s:out_range=%s,format=nv12",
		r.String(), bufW, bufH, mat, rng)
}

// DecodeArgsNV12 builds ffmpeg arguments identical to DecodeArgs except emitting pinned linear
// NV12 frames on pipe:3 for GPU presentation.
func DecodeArgsNV12(d Decoding, bufW, bufH int) []string {
	a := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-max_pixels", maxPixels}
	a = append(a, netArgs(d.URL, d.CAFile, d.Insecure, d.Proxy)...)
	_, h := d.Info.Display()
	a = append(a, "-threads", strconv.Itoa(threads(int(h))))
	if d.Start > 0 {
		a = append(a, "-ss", strconv.FormatFloat(d.Start.Seconds(), 'f', 3, 64))
	}
	a = append(a, "-i", d.URL)
	sound := "0:a:" + strconv.Itoa(d.Info.AudioIndex)
	if d.Audio != "" {
		a = append(a, netArgs(d.Audio, d.CAFile, d.Insecure, d.Proxy)...)
		if d.Start > 0 {
			a = append(a, "-ss", strconv.FormatFloat(d.Start.Seconds(), 'f', 3, 64))
		}
		a = append(a, "-i", d.Audio)
		sound = "1:a:0"
	}
	a = append(a, "-map", "0:v:"+strconv.Itoa(d.Info.VideoIndex), "-an", "-sn", "-dn",
		"-vf", FilterNV12(d.Info, bufW, bufH), "-fps_mode", "cfr", "-r", FrameRate(d.Info.FPS).String(),
		"-f", "rawvideo", "-pix_fmt", "nv12", "pipe:3")
	if d.Info.AudioIndex >= 0 {
		a = append(a, "-map", sound, "-vn", "-sn", "-dn",
			"-af", soundFilter, "-ac", strconv.Itoa(soundChannels), "-ar", strconv.Itoa(soundRate),
			"-f", "s16le", "pipe:1")
	}
	return a
}

// decodeSWNV12 runs software ffmpeg decoding directly into persistent shared NV12 memfd slots for
// zero-copy GPU presentation. Returns ok=false if unavailable or disabled (caller falls back to BGRA).
func (s *session) decodeSWNV12(d Decoding) (*decoder, error, bool) {
	if s.noSWNV12 || !gpuUp() {
		return nil, nil, false
	}
	bufW, bufH, ok := nv12SWSize(d.Info, d.Screen)
	if !ok {
		return nil, nil, false
	}
	size := bufW * bufH * 3 / 2
	spec := nv12SWSpec(d.Info, d.Screen, bufW, bufH, d.Aspect)

	dec, err := start(s.ctx, DecodeArgsNV12(d, bufW, bufH), true, s.sound)
	if err != nil {
		return nil, nil, false
	}
	slotGen := nextVideoSlotGen()
	var nextSlot uint32

	s.mu.Lock()
	s.dec = dec
	s.swNV12 = true
	s.nv12BufW, s.nv12BufH = bufW, bufH
	s.nv12Spec = spec
	// Keep NV12 queue shallow so smaller frames genuinely reduce RAM instead of buffering deeper.
	if s.most > nv12SWMaxQueue {
		s.most = nv12SWMaxQueue
	}
	s.newFrame = func() *Frame {
		idx := nextSlot
		nextSlot++
		if idx < gpu.MaxVideoSlots {
			if sl, serr := newSWNV12Slot(idx, size, slotGen); serr == nil {
				return &Frame{Pix: sl.mem[:size], swSlot: sl, owner: s}
			}
		}
		return &Frame{Pix: make([]byte, size), owner: s}
	}
	s.mu.Unlock()

	slog.Info("video: software NV12 on GPU", "id", s.id, "buf", fmt.Sprintf("%dx%d", bufW, bufH),
		"dst", spec.Dst, "bt709", spec.BT709, "full_range", spec.FullRange)

	if s.sound {
		src := &soundSource{f: dec.audio, s: s, quit: make(chan struct{})}
		s.mu.Lock()
		s.src = src
		s.mu.Unlock()
		safe.Go("video sound", src.begin)
	}
	return dec, s.readFramesNV12(dec.video, size), true
}

func (s *session) readFramesNV12(r *os.File, size int) error {
	stats := time.NewTicker(statsEvery)
	defer stats.Stop()
	shown, presented, dropped, dark := 0, 0, 0, 0
	for {
		fr := s.buffer()
		if fr == nil {
			return nil
		}
		if _, err := io.ReadFull(r, fr.Pix[:size]); err != nil {
			s.mu.Lock()
			s.recycleLocked(fr)
			s.videoIn = true
			s.mu.Unlock()
			return err
		}
		s.mu.Lock()
		spec := s.nv12Spec
		fr.NV12 = &spec
		fr.owner = s
		fr.N = s.read
		s.read++
		wasEmpty := len(s.ready) == 0
		s.ready = append(s.ready, fr)
		first := !s.playing
		s.playing = true
		if first {
			s.lastMove = time.Now()
			if !s.sound {
				s.wallFrom = time.Now()
			}
		}
		s.mu.Unlock()
		if wasEmpty {
			signalFrameReady()
		}
		if first {
			s.changed()
		}
		select {
		case <-stats.C:
			s.mu.Lock()
			sh, pr, dr, dk, av := s.shown-shown, s.presented-presented, s.dropped-dropped, s.darkDropped-dark, s.lastAVErr
			shown, presented, dropped, dark = s.shown, s.presented, s.dropped, s.darkDropped
			s.mu.Unlock()
			slog.Log(context.TODO(), s.level(), "video: playing", "id", s.id, "nv12", true,
				"dequeued", sh, "presented", pr, "dropped", dr, "dark", dk,
				"av_err_ms", av.Milliseconds(),
				"at", s.clock().Round(100*time.Millisecond), "fps", float64(pr)/statsEvery.Seconds())
		default:
		}
	}
}

// nv12RefitLocked applies a new aspect ratio instantly on GPU for an active swNV12 session without
// restarting ffmpeg (works on live unseekable streams too). Caller holds s.mu.
func (s *session) nv12RefitLocked(next Aspect) bool {
	if !s.swNV12 || s.nv12BufW <= 0 || s.nv12BufH <= 0 {
		return false
	}
	spec := nv12SWSpec(s.info, s.screen, s.nv12BufW, s.nv12BufH, next)
	s.aspect = next
	s.nv12Spec = spec
	for _, fr := range s.ready {
		cp := spec
		fr.NV12 = &cp
	}
	return true
}

func (s *session) swNV12Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.swNV12
}

// NV12For returns the live GPU NV12 placement spec for fr. For swNV12 frames this reads the
// session's current spec under lock so an instant Refit updates even a paused held frame cleanly
// with no data race on fr.NV12.
func NV12For(fr *Frame) *gpu.MM21 {
	if fr == nil || fr.NV12 == nil {
		return nil
	}
	if s := fr.owner; s != nil {
		s.mu.Lock()
		if s.swNV12 {
			spec := s.nv12Spec
			s.mu.Unlock()
			return &spec
		}
		s.mu.Unlock()
	}
	return fr.NV12
}
