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
	"strconv"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/lib/safe"
)

// Fork-only GPU-accelerated NV12 software video path: when hardware vdec is unavailable (all 1st
// gen MT8163 Shows/Spot, or dual-stream YouTube video+audio), ffmpeg decodes directly to linear
// 8-bit NV12 (zero YUV->BGRA conversion, zero 90-degree transpose, zero letterbox padding) and the
// GPU converts, crops, scales, and rotates each frame onto the panel via PresentMM21{Linear: true}.

const (
	nv12SWMaxW     = 1280
	nv12SWMaxH     = 720
	nv12SWMaxQueue = 8
)

// align64Width rounds w up to a multiple of 64 bytes (clamped to [64, nv12SWMaxW]) so both
// linear NV12 planes (Y: w*1 Bpp, UV: (w/2)*2 = w Bpp) have 64-byte-aligned row strides.
// This avoids tiled-to-linear streaming texture BO under-allocation faults on tile-based GPUs
// whose linear pitch aligns to 64 bytes while keeping the GPU's exact FitIn display aspect ratio.
func align64Width(w int) int {
	a := (w + 63) &^ 63
	if a < 64 {
		a = 64
	}
	if a > nv12SWMaxW {
		a = nv12SWMaxW
	}
	return a
}

// nv12SWSize chooses the pinned NV12 frame dimensions for software decode on GPU:
//   - Keep native upright source size (width aligned up to 64 bytes, height even) when at most
//     1280x720 AND shrinking by no more than 2x per axis relative to the fitted screen size.
//   - Otherwise scale in NV12 to the fitted upright dimensions (width aligned up to 64 bytes,
//     still zero RGB conversion or rotation).
//
// Pinning the output size in ffmpeg's scale filter keeps frame sizes constant across adaptive
// mid-stream resolution jumps (HLS/DASH 720p -> 1080p) so fixed-size pipe reads never desync.
func nv12SWSize(info Info, scr Screen) (bufW, bufH int, ok bool) {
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
		return align64Width(srcW), srcH, true
	}
	return align64Width(fit.W), fit.H, true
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

// FilterNV12 builds the lightweight NV12 ffmpeg filter graph: constant frame rate + pinned even
// dimensions + 8-bit NV12 packing (no letterbox pad, no 90-degree transpose, no RGB conversion).
func FilterNV12(i Info, bufW, bufH int) string {
	r := FrameRate(i.FPS)
	return fmt.Sprintf("fps=fps=%s,scale=%d:%d:flags=fast_bilinear,format=nv12", r.String(), bufW, bufH)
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

// decodeSWNV12 runs software ffmpeg decoding directly into linear NV12 frames for the GPU shader.
// Returns ok=false if unavailable or disabled (caller falls back to BGRA DecodeArgs).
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
	shown, dropped := 0, 0
	for {
		fr := s.buffer()
		if fr == nil {
			return nil
		}
		if _, err := io.ReadFull(r, fr.Pix[:size]); err != nil {
			s.mu.Lock()
			s.free = append(s.free, fr)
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
		if first {
			s.changed()
		}
		select {
		case <-stats.C:
			s.mu.Lock()
			sh, dr := s.shown-shown, s.dropped-dropped
			shown, dropped = s.shown, s.dropped
			s.mu.Unlock()
			slog.Log(context.TODO(), s.level(), "video: playing", "id", s.id, "nv12", true, "shown", sh, "dropped", dr,
				"at", s.clock().Round(100*time.Millisecond), "fps", float64(sh)/statsEvery.Seconds())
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
