//go:build !dot && !panel

package video

import (
	"image"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

func TestNV12SWSizingRule(t *testing.T) {
	show8 := Screen{W: 1280, H: 800, Rotated: true, PixFmt: "bgra"}
	show5 := Screen{W: 960, H: 480, Rotated: true, PixFmt: "bgra"}
	spot := Screen{W: 480, H: 480, Rotated: false, PixFmt: "bgra"}

	cases := []struct {
		name   string
		info   Info
		scr    Screen
		wantW  int
		wantH  int
		wantOK bool
	}{
		{"show8_720p_native", Info{Width: 1280, Height: 720}, show8, 1280, 720, true},
		{"show8_480p_aligned64", Info{Width: 854, Height: 480}, show8, 896, 480, true},
		{"show8_360p_native", Info{Width: 640, Height: 360}, show8, 640, 360, true},
		{"show8_1080p_scaled", Info{Width: 1920, Height: 1080}, show8, 1280, 720, true},
		{"show5_480p_aligned64", Info{Width: 854, Height: 480}, show5, 896, 480, true},
		// 1280/854 = 1.50 <= 2x and 720/480 = 1.50 <= 2x -> native 720p on Show 5.
		{"show5_720p_native", Info{Width: 1280, Height: 720}, show5, 1280, 720, true},
		// 1080p > 1280x720 -> scaled in NV12 to fitted 852x480 rounded up to 896x480 (64-byte stride).
		{"show5_1080p_scaled", Info{Width: 1920, Height: 1080}, show5, 896, 480, true},
		// Spot 480x480: 1280/480 = 2.67 > 2x -> scaled to fitted 480x270 rounded up to 512x270.
		{"spot_720p_scaled", Info{Width: 1280, Height: 720}, spot, 512, 270, true},
		// Portrait phone video (1080x1920 rotated 90 -> upright 1920x1080 -> scaled to 1280x720).
		{"show8_rotated_phone", Info{Width: 1080, Height: 1920, Rotation: 90}, show8, 1280, 720, true},
		// Portrait upright video (720x1280 on Show 8 -> fit 450x800 -> aligned 512x800).
		{"show8_portrait_aligned64", Info{Width: 720, Height: 1280}, show8, 512, 800, true},
		// Invalid zero dimensions rejected.
		{"invalid_zero", Info{Width: 0, Height: 720}, show8, 0, 0, false},
	}
	for _, tc := range cases {
		w, h, ok := nv12SWSize(tc.info, tc.scr)
		if ok != tc.wantOK || w != tc.wantW || h != tc.wantH {
			t.Errorf("%s: nv12SWSize = (%d, %d, %v), want (%d, %d, %v)", tc.name, w, h, ok, tc.wantW, tc.wantH, tc.wantOK)
		}
		if ok && (w%64 != 0 || h%2 != 0) {
			t.Errorf("%s: NV12 size %dx%d not 64-byte width-aligned / even height", tc.name, w, h)
		}
	}
}

func TestNV12SWDecodeArgsPinnedAndNoTranspose(t *testing.T) {
	d := Decoding{
		URL:    "https://rr1---sn.googlevideo.com/videoplayback?id=1",
		Audio:  "https://rr1---sn.googlevideo.com/videoplayback?id=2",
		Info:   Info{Width: 1280, Height: 720, FPS: 30, VideoIndex: 0, AudioIndex: 0},
		Screen: Screen{W: 1280, H: 800, Rotated: true, PixFmt: "bgra"},
	}
	args := DecodeArgsNV12(d, 1280, 720)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "scale=1280:720:flags=fast_bilinear:out_color_matrix=bt601:out_range=limited,format=nv12") {
		t.Fatalf("missing pinned NV12 scale filter with explicit colorimetry: %s", joined)
	}
	if !slices.Contains(args, "nv12") {
		t.Fatalf("missing -pix_fmt nv12: %s", joined)
	}
	if strings.Contains(joined, "transpose") || strings.Contains(joined, "pad=") || strings.Contains(joined, "bgra") {
		t.Fatalf("NV12 args should not contain transpose/pad/bgra: %s", joined)
	}
	if !strings.Contains(joined, "-map 1:a:0") || !strings.Contains(joined, "-request_size 4194304") {
		t.Fatalf("separate YouTube audio / 4MB chunk args missing: %s", joined)
	}
}

func TestNV12SWInstantRefitAndFallback(t *testing.T) {
	scr := Screen{W: 1280, H: 800, Rotated: true, PixFmt: "bgra"}
	info := Info{Width: 1280, Height: 720, FPS: 30, BT709: true, FullRange: false}

	// Verify Fit, Fill, Stretch crops and destinations.
	fitSpec := nv12SWSpec(info, scr, 1280, 720, AspectFit)
	fillSpec := nv12SWSpec(info, scr, 1280, 720, AspectFill)
	stretchSpec := nv12SWSpec(info, scr, 1280, 720, AspectStretch)

	if !fitSpec.Linear || !fitSpec.BT709 || fitSpec.FullRange {
		t.Fatalf("fitSpec flags unexpected: %+v", fitSpec)
	}
	if fitSpec.Crop != image.Rect(0, 0, 1280, 720) || fitSpec.Dst != image.Rect(0, 40, 1280, 760) {
		t.Fatalf("fitSpec geometry = crop %v dst %v", fitSpec.Crop, fitSpec.Dst)
	}
	if fillSpec.Dst != image.Rect(0, 0, 1280, 800) || fillSpec.Crop.Dx() >= 1280 || fillSpec.Crop.Dy() != 720 {
		t.Fatalf("fillSpec should crop horizontally to fill 16:10: crop %v dst %v", fillSpec.Crop, fillSpec.Dst)
	}
	if stretchSpec.Crop != image.Rect(0, 0, 1280, 720) || stretchSpec.Dst != image.Rect(0, 0, 1280, 800) {
		t.Fatalf("stretchSpec geometry = crop %v dst %v", stretchSpec.Crop, stretchSpec.Dst)
	}

	// Live unseekable swNV12 session refits instantaneously without restarting ffmpeg, updating both
	// queued frames and NV12For(heldFrame).
	f := &Feature{}
	s := newSession(42, Request{URL: "https://example.invalid/live.m3u8"}, nil, scr, 800, 1280)
	s.info, s.probed, s.decoding = info, true, true // Duration == 0 (live stream)
	s.swNV12, s.nv12BufW, s.nv12BufH, s.nv12Spec = true, 1280, 720, fitSpec
	queuedSpec := fitSpec
	heldSpec := fitSpec
	queued := &Frame{Pix: make([]byte, 1280*720*3/2), NV12: &queuedSpec, owner: s}
	held := &Frame{Pix: make([]byte, 1280*720*3/2), NV12: &heldSpec, owner: s}
	s.ready = []*Frame{queued}
	f.cur = s

	if ok, known := f.Refittable(42); !ok || !known {
		t.Fatalf("Refittable on live swNV12 stream = (%v, %v), want (true, true)", ok, known)
	}
	gotAspect, err := f.Refit(42)
	if err != nil || gotAspect != AspectFill {
		t.Fatalf("Refit(42) = (%v, %v), want (AspectFill, nil)", gotAspect, err)
	}
	if got := NV12For(held); got == nil || got.Dst != fillSpec.Dst || got.Crop != fillSpec.Crop {
		t.Fatalf("NV12For(held) after instant Refit = %+v, want %+v", got, fillSpec)
	}
	if queued.NV12.Dst != fillSpec.Dst {
		t.Fatalf("queued frame NV12 dst = %v, want %v", queued.NV12.Dst, fillSpec.Dst)
	}

	// Mid-video GPU failure on swNV12 triggers fallbackSW cleanly (not ignored because !s.hw).
	called := make(chan bool, 1)
	s.fallback = func(failed *session) bool {
		called <- failed == s && failed.presentFailed
		return true
	}
	s.hwPresentFailed()
	select {
	case ok := <-called:
		if !ok {
			t.Fatal("fallback called with wrong session or presentFailed=false")
		}
	case <-time.After(time.Second):
		t.Fatal("hwPresentFailed on swNV12 did not invoke fallback")
	}
	var dummy gpu.MM21
	_ = dummy
}

// TestHWToSWFallbackFrameGenPoolRecycle is the P0 #1 regression test: after hwInit fails and
// resetSW() increments s.gen, newly allocated SW NV12 and BGRA frames must be stamped with s.gen
// so recycleLocked returns them to s.pool instead of discarding every frame and starving the pool.
func TestHWToSWFallbackFrameGenPoolRecycle(t *testing.T) {
	scr := Screen{W: 1280, H: 800, Rotated: true, PixFmt: "bgra"}
	for _, tc := range []struct {
		name   string
		swNV12 bool
	}{
		{"bgra_fallback", false},
		{"nv12_fallback", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession(7, Request{URL: "https://example.invalid/v.mp4"}, nil, scr, 64, 64)
			s.most = 4
			s.swNV12 = tc.swNV12
			if tc.swNV12 {
				s.nv12BufW, s.nv12BufH = 128, 64
			}
			// Simulate HW decode failure switching to SW: bumps s.gen from 0 -> 1.
			s.resetSW()
			if s.gen != 1 {
				t.Fatalf("s.gen after resetSW = %d, want 1", s.gen)
			}

			for i := 0; i < s.most*4; i++ {
				fr := s.buffer()
				if fr == nil {
					t.Fatalf("iter %d: buffer() returned nil (pool starved)", i)
				}
				if fr.gen != s.gen {
					t.Fatalf("iter %d: fr.gen = %d, want %d", i, fr.gen, s.gen)
				}
				s.mu.Lock()
				s.recycleLocked(fr)
				made := s.made
				poolLen := len(s.free)
				s.mu.Unlock()
				if made > s.most {
					t.Fatalf("iter %d: made = %d exceeded most = %d", i, made, s.most)
				}
				if poolLen == 0 {
					t.Fatalf("iter %d: recycled frame was dropped instead of returned to pool", i)
				}
			}

			// A genuinely stale frame from a prior generation must NOT re-enter the pool.
			stale := &Frame{gen: s.gen - 1, owner: s}
			s.mu.Lock()
			beforePool := len(s.free)
			s.recycleLocked(stale)
			afterPool := len(s.free)
			s.mu.Unlock()
			if afterPool != beforePool {
				t.Fatalf("stale frame entered pool: %d -> %d", beforePool, afterPool)
			}
		})
	}
}

func TestDecoupledNV12AlignAndExplicitColorimetry(t *testing.T) {
	show8 := Screen{W: 1280, H: 800, Rotated: true, PixFmt: "bgra"}
	// With align=0 (no extra stride alignment quirk), 854x480 stays 854x480 (only even-aligned).
	w0, h0, ok := nv12SWSizeWithAlign(Info{Width: 854, Height: 480}, show8, 0)
	if !ok || w0 != 854 || h0 != 480 {
		t.Fatalf("align=0 size = (%d,%d,%v), want (854,480,true)", w0, h0, ok)
	}
	// With align=64, 854x480 rounds up to 896x480.
	w64, h64, ok := nv12SWSizeWithAlign(Info{Width: 854, Height: 480}, show8, 64)
	if !ok || w64 != 896 || h64 != 480 {
		t.Fatalf("align=64 size = (%d,%d,%v), want (896,480,true)", w64, h64, ok)
	}
	// Non-power-of-two alignments (S11 safety): alignWidth rounds up cleanly without bitmask distortion.
	if got := alignWidth(854, 24); got != 864 {
		t.Fatalf("alignWidth(854, 24) = %d, want 864", got)
	}

	// Verify explicit FFmpeg color matrix & range pins for all 4 combinations.
	for _, tc := range []struct {
		bt709, full bool
		want        string
	}{
		{false, false, "out_color_matrix=bt601:out_range=limited"},
		{false, true, "out_color_matrix=bt601:out_range=full"},
		{true, false, "out_color_matrix=bt709:out_range=limited"},
		{true, true, "out_color_matrix=bt709:out_range=full"},
	} {
		f := FilterNV12(Info{Width: 1280, Height: 720, BT709: tc.bt709, FullRange: tc.full}, 1280, 720)
		if !strings.Contains(f, tc.want) {
			t.Errorf("FilterNV12(bt709=%v,full=%v) = %q, missing %q", tc.bt709, tc.full, f, tc.want)
		}
	}
}

func TestSWNV12SlotSharedFDFrameReadyAndStats(t *testing.T) {
	const sz = 128 * 64 * 3 / 2
	slot, err := newSWNV12Slot(2, sz, 11)
	if err != nil {
		t.Fatalf("newSWNV12Slot: %v", err)
	}
	defer slot.close()
	fr := &Frame{Pix: slot.mem, swSlot: slot}
	idx, gen, size, dupFD, ok := fr.SharedSlot()
	if !ok || dupFD == nil || size != sz || idx != 2 || gen != 11 {
		t.Fatalf("SharedSlot = (idx=%d, gen=%d, size=%d, ok=%v), want valid memfd slot 2 gen 11", idx, gen, size, ok)
	}
	fd, dupOK := dupFD()
	if !dupOK || fd < 0 {
		t.Fatalf("dupFD() = (%d, %v), want valid dup fd", fd, dupOK)
	}
	if _, err := syscall.Seek(fd, 0, 1); err != nil {
		_ = syscall.Close(fd)
		t.Fatalf("SharedSlot dupFD is not an open seekable memfd: %v", err)
	}
	_ = syscall.Close(fd)

	// M2: Process-wide slot generation counter must yield strictly distinct non-zero IDs across seeks.
	g1 := nextVideoSlotGen()
	g2 := nextVideoSlotGen()
	if g1 == 0 || g2 == 0 || g1 == g2 {
		t.Fatalf("nextVideoSlotGen() not strictly distinct non-zero: g1=%d g2=%d", g1, g2)
	}

	// S7: Session teardown (resetSW / closeSWSlots) must close pooled SW memfds immediately
	// while keeping a painter-held frame readable until released.
	heldSlot, err := newSWNV12Slot(0, sz, g1)
	if err != nil {
		t.Fatalf("newSWNV12Slot held: %v", err)
	}
	pooledSlot, err := newSWNV12Slot(1, sz, g1)
	if err != nil {
		heldSlot.close()
		t.Fatalf("newSWNV12Slot pooled: %v", err)
	}
	sTear := newSession(10, Request{URL: "https://example.invalid/v.mp4"}, nil, Screen{W: 1280, H: 800}, 64, 64)
	sTear.free = []*Frame{{Pix: pooledSlot.mem, swSlot: pooledSlot, owner: sTear}}
	heldFr := &Frame{Pix: heldSlot.mem, swSlot: heldSlot, owner: sTear}
	sTear.resetSW()
	if dfd, ok := pooledSlot.dupFD(); ok {
		_ = syscall.Close(dfd)
		t.Fatal("pooled swNV12Slot remained open after resetSW()")
	}
	if dfd, ok := heldSlot.dupFD(); !ok {
		t.Fatal("painter-held swNV12Slot was closed prematurely by resetSW()")
	} else {
		_ = syscall.Close(dfd)
	}
	fTear := &Feature{cur: sTear}
	fTear.Done(heldFr)
	if dfd, ok := heldSlot.dupFD(); ok {
		_ = syscall.Close(dfd)
		t.Fatal("painter-held stale swNV12Slot was not closed by Feature.Done()")
	}

	// FrameReady wakes immediately when signalFrameReady fires, and RecordPresent updates Stats.
	f := &Feature{}
	s := newSession(9, Request{URL: "https://example.invalid/v.mp4"}, nil, Screen{W: 1280, H: 800}, 64, 64)
	f.cur = s
	ch := FrameReady()
	// Drain any pending signal from prior tests.
	select {
	case <-ch:
	default:
	}
	s.mu.Lock()
	s.ready = append(s.ready, fr)
	s.read = 1
	s.mu.Unlock()
	signalFrameReady()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("FrameReady did not signal when frame arrived")
	}

	fr.owner = s
	f.RecordPresent(fr, true, false)
	f.RecordPresent(fr, false, true)
	st := f.Stats()
	if st.Decoded != 1 || st.Presented != 1 || st.DarkDropped != 1 {
		t.Fatalf("Stats() = %+v, want Decoded=1 Presented=1 DarkDropped=1", st)
	}
}
