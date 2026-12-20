//go:build !dot && !panel

package video

import (
	"image"
	"slices"
	"strings"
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
	if !strings.Contains(joined, "scale=1280:720:flags=fast_bilinear,format=nv12") {
		t.Fatalf("missing pinned NV12 scale filter: %s", joined)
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
