//go:build !dot && !panel

package video

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
)

// cameraMaxPixels bounds full-screen live camera decoding up to DCI 4K (4096×2160) so 2K/5MP/4K
// IP cameras (e.g. 2560×1440, 2560×1920, 3840×2160) can be decoded and downscaled to the panel
// while still rejecting absurdly large headers. Multi-tile grids keep maxPixels (1080p).
const cameraMaxPixels = "8847360"

// cameraPipeArgs builds ffmpeg arguments for a pipe-fed MPEG-TS live camera stream (used by
// Home Assistant WebRTC). Threading and probe limits adapt to the parsed SPS source size:
//   - <= 720p (e.g. 640×360 fluent): slice-only 2-thread decode + 4 KiB probe so Frame #1 arrives
//     immediately on a single IDR (~100 ms) with zero frame-threading queue delay.
//   - 1080p / 2K (or unknown): full 4-thread decode with spec-accurate deblocking (~42/28 fps).
//   - > 2K (5MP / 4K downscaled ≥3×): 4-thread decode + skip_loop_filter all (~20 fps at 4K).
func cameraPipeArgs(h, srcW, srcH int, filter, pixFmt string) []string {
	a := []string{
		"-hide_banner", "-nostdin", "-loglevel", "error", "-max_pixels", cameraMaxPixels,
		"-protocol_whitelist", "pipe",
	}
	srcPx := srcW * srcH
	probeSize, analyzeDur := "65536", "50000"
	switch {
	case srcW > 0 && srcH > 0 && srcPx <= 1280*720:
		a = append(a, "-thread_type", "slice", "-threads", strconv.Itoa(min(threads(h), 2)))
		probeSize, analyzeDur = "4096", "20000"
	case srcW > 0 && srcH > 0 && srcPx > 2560*1440:
		a = append(a, "-threads", "4", "-skip_loop_filter", "all")
	default:
		a = append(a, "-threads", "4")
	}
	a = append(a,
		"-f", "mpegts", "-probesize", probeSize, "-analyzeduration", analyzeDur,
		"-flags", "low_delay",
		"-i", "pipe:0",
		"-map", "0:v:0", "-an", "-sn", "-dn",
		"-vf", filter, "-fps_mode", "passthrough",
		"-f", "rawvideo", "-pix_fmt", pixFmt, "pipe:3",
	)
	return a
}

// OpenCameraPipe starts decoding a live MPEG-TS video stream from input into w×h RGBA frames
// inside the network-isolated startPipe sandbox (unprivileged user, no inet group, empty network
// namespace when running as root). srcW/srcH are optional parsed source stream dimensions (0 if
// unknown). The caller still owns input and should close its copy after OpenCameraPipe returns.
func OpenCameraPipe(ctx context.Context, input *os.File, w, h, srcW, srcH int, covering bool) (*Camera, error) {
	if input == nil {
		return nil, errors.New("video: nil camera pipe input")
	}
	if w <= 0 || h <= 0 || w&1 != 0 || h&1 != 0 {
		return nil, fmt.Errorf("video: a camera picture of %dx%d", w, h)
	}
	if !Installed() {
		return nil, errors.New("video: this image has no decoder")
	}
	filter := fitFilter(w, h)
	if covering {
		filter = coverFilter(w, h)
	}
	d, err := startPipe(ctx, cameraPipeArgs(h, srcW, srcH, filter, "rgba"), input)
	if err != nil {
		return nil, err
	}
	return &Camera{d: d, w: w, h: h}, nil
}
