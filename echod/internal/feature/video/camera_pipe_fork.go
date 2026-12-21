//go:build !dot && !panel

package video

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
)

// cameraPipeArgs builds ffmpeg arguments for a pipe-fed MPEG-TS live camera stream (used by
// Home Assistant WebRTC). Uses tight probing (4 KiB / 20 ms) and slice-only threading (no
// multi-frame decoder queue delay) WITHOUT -fflags nobuffer or -analyzeduration 0 so FFmpeg
// outputs Frame #1 immediately on a single IDR instead of buffering 4-6 frames on 10 fps streams.
func cameraPipeArgs(h int, filter, pixFmt string) []string {
	return []string{
		"-hide_banner", "-nostdin", "-loglevel", "error", "-max_pixels", maxPixels,
		"-protocol_whitelist", "pipe",
		"-thread_type", "slice", "-threads", strconv.Itoa(min(threads(h), 2)),
		"-f", "mpegts", "-probesize", "4096", "-analyzeduration", "20000",
		"-flags", "low_delay",
		"-i", "pipe:0",
		"-map", "0:v:0", "-an", "-sn", "-dn",
		"-vf", filter, "-fps_mode", "passthrough",
		"-f", "rawvideo", "-pix_fmt", pixFmt, "pipe:3",
	}
}

// OpenCameraPipe starts decoding a live MPEG-TS video stream from input into w×h RGBA frames
// inside the network-isolated startPipe sandbox (unprivileged user, no inet group, empty network
// namespace when running as root). The caller still owns input and should close its copy after
// OpenCameraPipe returns.
func OpenCameraPipe(ctx context.Context, input *os.File, w, h int, covering bool) (*Camera, error) {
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
	d, err := startPipe(ctx, cameraPipeArgs(h, filter, "rgba"), input)
	if err != nil {
		return nil, err
	}
	return &Camera{d: d, w: w, h: h}, nil
}
