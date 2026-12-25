package home

import (
	"context"
	"fmt"
	"image"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

// A camera's live stream on the camera page, instead of its snapshots, when Live camera video is on
// (CameraLive). Home Assistant hands out an HLS playlist for any camera it can stream (camera/stream),
// and the video decoder plays it, scaled to the page (feature/video, camera.go). On a Show 5, a 640×480
// sub stream at 10 to 15 frames a second costs the decoder about a seventh of a core; a 896×672 stream
// at 20 to 24 about two thirds of one. The picture is a few seconds behind the camera, since HLS comes
// in parts a keyframe interval long.
//
// Snapshots keep coming, as they did before, until the stream's first frame: that can take seconds
// (seventeen from cold has been seen) while Home Assistant starts the camera's stream. The first one
// also gives the stream its shape, kept for the camera's next view; without one, the stream fills the
// panel with bars where its shape does not. A camera that cannot stream, a decoder that is missing or
// refuses the stream (H.265, which the image cannot decode; a stream over 1080p), and a stream that
// stalls all leave the page on snapshots, and a camera whose stream failed is not tried again for a
// while.

const (
	// streamStart is how long the first frame of a stream may take: Home Assistant starts a camera's
	// stream on the first request and hands out the playlist before it has its first part.
	streamStart = 25 * time.Second
	// streamStall is how long a stream may go without a frame once it has started before it is given
	// up for snapshots.
	streamStall = 10 * time.Second
	// failedFor is how long a camera whose stream failed is shown from snapshots without trying again.
	failedFor = 10 * time.Minute
)

// shapeWait is how long the stream waits for the first snapshot to learn its shape from, and
// shapeWaitRTSP the same for a camera read from its own address, whose picture is there in a moment
// (#1228: a doorbell whose snapshots take longer than its stream was waited for every time). Variables
// for the tests.
var (
	shapeWait     = 5 * time.Second
	shapeWaitRTSP = time.Second
)

// shapes is each camera's shape by its last snapshot, under the Camera picture setting it was fitted
// with, so that its next stream waits for none.
var shapes = struct {
	sync.Mutex
	of map[[2]string]image.Point
}{of: map[[2]string]image.Point{}}

func shapeKnown(entity string) (image.Point, bool) {
	shapes.Lock()
	defer shapes.Unlock()
	p, ok := shapes.of[[2]string{entity, CameraFit()}]
	return p, ok
}

func shapeLearned(entity string, p image.Point) {
	shapes.Lock()
	defer shapes.Unlock()
	shapes.of[[2]string{entity, CameraFit()}] = p
}

// viewPoll is how often a stream looks to see whether its view is still up.
var viewPoll = 500 * time.Millisecond

// cameraStreamURL is Home Assistant's HLS playlist for entity, canStream whether it says it can
// stream it, and cameraNV12 whether the GPU NV12 camera stream path is ready; variables for tests.
var (
	cameraStreamURL = func(ctx context.Context, entity string) (string, error) {
		return hass.Get().CameraStream(ctx, entity)
	}
	canStream      = haCanStream
	cameraNV12     = video.CameraNV12Ready
	videoInstalled = video.Installed
	cameraSnapshot = func(f *Feature, entity string) (*image.RGBA, error) { return f.snapshot(entity) }
)

// failedStreams is when each camera's stream last failed.
var failedStreams = struct {
	sync.Mutex
	at map[string]time.Time
}{at: map[string]time.Time{}}

// streamFailed remembers that entity's stream failed, unless it only stopped because its view did (ctx):
// a view closed while its stream was starting says nothing about the stream.
func streamFailed(ctx context.Context, entity string) {
	if ctx.Err() != nil {
		return
	}
	failedStreams.Lock()
	failedStreams.at[entity] = time.Now()
	failedStreams.Unlock()
}

func streamFailedLately(entity string) bool {
	failedStreams.Lock()
	defer failedStreams.Unlock()
	at, ok := failedStreams.at[entity]
	return ok && time.Since(at) < failedFor
}

// streamFrames shows entity's live stream while its view gen is up, for a view put up with Live camera
// video on. It reports whether the view was seen to its end that way; false leaves it to snapshots, from
// wherever the stream got to.
func (f *Feature) streamFrames(ctx context.Context, entity string, gen uint64, wantAudio bool, audioSlot *webrtcAudioSlot) bool {
	if isReolink(entity) || !cameraStreamHere || !videoInstalled() {
		f.clearWebRTCAudioSlot(audioSlot)
		return false
	}
	picAddr, user, pass, hasConfiguredRTSP := pictureAddress(entity)
	rtsp := hasConfiguredRTSP
	hls := false
	if isGo2RTC(entity) {
		// go2rtc serves every stream on RTSP, with no camera's login: that address, and nothing else,
		// since Home Assistant does not have the camera.
		picAddr, rtsp = go2rtcRTSP(entity)
		user, pass = "", ""
	} else {
		hls = canStream(entity)
	}
	rtsp = rtsp && video.CanRTSP()
	legacyBlocked := streamFailedLately(entity)
	webrtcEligible := !isGo2RTC(entity) && !hasConfiguredRTSP && hls && webrtcSupported && !webrtcFailedLately(entity)
	if !webrtcEligible && (legacyBlocked || (!rtsp && !hls)) {
		f.clearWebRTCAudioSlot(audioSlot)
		return false
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// A view that runs out is not canceled by anybody: it is noticed here, so that its decoder is ended
	// within a poll rather than when a wait for its next frame (up to streamStart) runs out.
	f.spawn(func() {
		for f.viewUp(ctx, entity, gen) {
			pause(ctx, viewPoll)
		}
		cancel()
	})

	// Snapshots until the stream's first frame, the first of them giving the stream its shape.
	var streaming atomic.Bool
	shape := make(chan image.Point, 1)
	f.spawn(func() {
		told := false
		for !streaming.Load() && f.viewUp(ctx, entity, gen) {
			frame, err := cameraSnapshot(f, entity)
			if err == nil {
				shapeLearned(entity, frame.Bounds().Size()) // one too late for this stream is for the next
			}
			if streaming.Load() {
				return
			}
			if err != nil {
				slog.Debug("camera frame while the stream starts", "entity", entity, "err", err)
				pause(ctx, 2*time.Second)
				continue
			}
			if !told {
				shape <- frame.Bounds().Size()
				told = true
			}
			f.showStartupFrame(entity, gen, frame, &streaming)
		}
	})

	// Native Home Assistant WebRTC first for eligible HA camera entities (when no direct RTSP
	// address is configured): sub-second startup feeding our existing NV12/RGBA pipeline, with
	// automatic clean fallback to HLS (without tainting HLS cooldown) if unavailable or timed out.
	var (
		gotShape     bool
		learnedShape image.Point
	)
	if webrtcEligible {
		var done, shown bool
		done, shown, gotShape, learnedShape = f.tryWebRTCStream(ctx, entity, gen, shape, wantAudio, audioSlot, &streaming)
		if done {
			return true
		}
		if shown {
			return false
		}
		if !f.viewUp(ctx, entity, gen) {
			return true
		}
	} else {
		f.clearWebRTCAudioSlot(audioSlot)
	}
	if legacyBlocked || (!rtsp && !hls) {
		return false
	}

	w, h := cameraFrameSize()
	if gotShape {
		w, h = learnedShape.X, learnedShape.Y
	} else if p, ok := shapeKnown(entity); ok {
		w, h = p.X, p.Y
	} else {
		wait := shapeWait
		if rtsp {
			wait = shapeWaitRTSP
		}
		select {
		case p := <-shape:
			w, h = p.X, p.Y
		case <-time.After(wait):
		case <-ctx.Done():
			return true
		}
	}
	if !f.viewUp(ctx, entity, gen) {
		return true // it ended while the stream waited for its shape: no decoder for a view that is gone
	}
	w, h = max(w&^1, 2), max(h&^1, 2)

	// The camera's own address first, given for its picture: live, where Home Assistant's HLS of it is
	// a keyframe interval and more behind. If it cannot be read, or brings no picture, HLS.
	covering := CameraFit() == "fill"
	if rtsp {
		var done, shown bool
		var opened bool
		if cameraNV12() {
			if camNV, err := video.OpenCameraRTSPNV12(ctx, picAddr, user, pass, w, h, covering); err == nil {
				done, shown = f.showStreamNV12(ctx, entity, gen, camNV, "rtsp", &streaming)
				if done || shown {
					opened = true
				} else {
					slog.Info("camera: nv12 rtsp brought no picture, retrying rgba", "entity", entity)
				}
			}
		}
		if !opened && f.viewUp(ctx, entity, gen) {
			open := video.OpenCameraRTSP
			if covering {
				open = video.OpenCameraRTSPCovering
			}
			cam, err := open(ctx, picAddr, user, pass, w, h)
			if err == nil {
				opened = true
				done, shown = f.showStream(ctx, entity, gen, cam, w, h, "rtsp", &streaming)
			} else {
				slog.Info("camera: its address not opened, trying Home Assistant's stream", "entity", entity, "err", err)
			}
		}
		if opened {
			if done {
				return true
			}
			if shown {
				streamFailed(ctx, entity)
				return false
			}
			slog.Info("camera: no picture from its address, trying Home Assistant's stream", "entity", entity)
		}
		if !hls {
			streamFailed(ctx, entity)
			return false
		}
		if !f.viewUp(ctx, entity, gen) {
			return true
		}
	}
	url, err := cameraStreamURL(ctx, entity)
	if err != nil {
		slog.Info("camera: no stream, showing snapshots", "entity", entity, "err", err)
		streamFailed(ctx, entity)
		return false
	}
	if cameraNV12() {
		if camNV, err := video.OpenCameraNV12(ctx, url, w, h, covering); err == nil {
			done, shown := f.showStreamNV12(ctx, entity, gen, camNV, "hls", &streaming)
			if done {
				return true
			}
			if shown {
				streamFailed(ctx, entity)
				return false
			}
			if !f.viewUp(ctx, entity, gen) {
				return true
			}
			slog.Info("camera: nv12 hls brought no picture, retrying rgba", "entity", entity)
		}
	}
	openHLS := video.OpenCamera
	if covering {
		openHLS = video.OpenCameraCovering
	}
	cam, err := openHLS(ctx, url, w, h)
	if err != nil {
		slog.Info("camera: stream not opened, showing snapshots", "entity", entity, "err", err)
		streamFailed(ctx, entity)
		return false
	}
	done, _ := f.showStream(ctx, entity, gen, cam, w, h, "hls", &streaming)
	if !done {
		streamFailed(ctx, entity)
	}
	return done
}

// showStreamNV12 publishes zero-copy GPU NV12 frames directly from the decoder's leased persistent
// shared memfd ring. On stream failure while the view is still open, it converts the final valid
// frame to a stale RGBA fallback and publishes it atomically BEFORE closing the ring slots.
func (f *Feature) showStreamNV12(ctx context.Context, entity string, gen uint64, cam *video.CameraNV12, how string, streaming *atomic.Bool) (done, shown bool) {
	return f.showStreamNV12WithStart(ctx, entity, gen, cam, how, streaming, streamStart, nil)
}

func (f *Feature) showStreamNV12WithStart(ctx context.Context, entity string, gen uint64, cam *video.CameraNV12, how string, streaming *atomic.Bool, startWait time.Duration, onFirstFrame func()) (done, shown bool) {
	var lastFr *video.CameraNV12Frame
	var failErr error
	defer func() {
		var fallback *image.RGBA
		if failErr != nil && lastFr != nil {
			lastFr.ReadPix(func(pix []byte) {
				fallback = video.NV12ToRGBA(pix, lastFr.BufW, lastFr.BufH, lastFr.CropW, lastFr.CropH,
					lastFr.BT709, lastFr.FullRange, lastFr.DispW, lastFr.DispH)
			})
		}
		f.endNV12Stream(entity, gen, fallback, failErr)
		cam.Close()
	}()
	began, frames := time.Now(), 0
	wait := startWait
	if wait <= 0 {
		wait = streamStart
	}
	for f.viewUp(ctx, entity, gen) {
		fr, err := cam.Next(wait)
		if err != nil {
			if !f.viewUp(ctx, entity, gen) {
				break
			}
			slog.Warn("camera: stream ended", "entity", entity, "from", how, "frames", frames, "err", err)
			if frames > 0 {
				failErr = err
			}
			return false, frames > 0
		}
		if frames == 0 {
			streaming.Store(true)
			if onFirstFrame != nil {
				onFirstFrame()
			}
			slog.Info("camera: streaming", "entity", entity, "from", how, "nv12", true,
				"size", fmt.Sprintf("%dx%d", fr.CropW, fr.CropH),
				"first frame in", time.Since(began).Round(100*time.Millisecond))
		}
		frames++
		lastFr = fr
		wait = streamStall
		f.showNV12Frame(entity, gen, fr)
	}
	slog.Info("camera: stream closed", "entity", entity, "nv12", true, "frames", frames,
		"for", time.Since(began).Round(time.Second))
	return true, frames > 0
}

// showStream shows a stream's frames while view gen is up. done is whether the view was seen to its
// end; shown whether any frame came, which tells a stream that never started from one that stalled.
func (f *Feature) showStream(ctx context.Context, entity string, gen uint64, cam *video.Camera, w, h int, how string, streaming *atomic.Bool) (done, shown bool) {
	return f.showStreamWithStart(ctx, entity, gen, cam, w, h, how, streaming, streamStart, nil)
}

func (f *Feature) showStreamWithStart(ctx context.Context, entity string, gen uint64, cam *video.Camera, w, h int, how string, streaming *atomic.Bool, startWait time.Duration, onFirstFrame func()) (done, shown bool) {
	defer cam.Close()
	began, frames := time.Now(), 0
	// The view's picture: each frame is copied into it from the decoder's (which the next frame is
	// read into) while the screen is kept from reading it (ReadFrame), one picture for the whole stream.
	pic := image.NewRGBA(image.Rect(0, 0, w, h))
	wait := startWait
	if wait <= 0 {
		wait = streamStart
	}
	for f.viewUp(ctx, entity, gen) {
		frame, err := cam.Next(wait)
		if err != nil {
			if !f.viewUp(ctx, entity, gen) {
				break
			}
			slog.Warn("camera: stream ended", "entity", entity, "from", how, "frames", frames, "err", err)
			return false, frames > 0
		}
		if frames == 0 {
			streaming.Store(true)
			if onFirstFrame != nil {
				onFirstFrame()
			}
			slog.Info("camera: streaming", "entity", entity, "from", how, "size", fmt.Sprintf("%dx%d", w, h),
				"first frame in", time.Since(began).Round(100*time.Millisecond))
		}
		frames++
		wait = streamStall
		if frame.Bounds() != pic.Bounds() {
			pic = image.NewRGBA(frame.Bounds())
		}
		frameMu.Lock()
		copy(pic.Pix, frame.Pix)
		frameMu.Unlock()
		f.showStreamRGBAFrame(entity, gen, pic)
	}
	slog.Info("camera: stream closed", "entity", entity, "frames", frames,
		"for", time.Since(began).Round(time.Second))
	return true, frames > 0
}

// soundSources are the ways to hear entity on the device, best first, each tried in turn and Home
// Assistant asked after them (camera_sound.go): the camera's own RTSP address, the one it is talked to
// through, when Talk is allowed and the decoder reads RTSP, live (rtspSounds); then the HLS stream its picture comes
// from, a keyframe interval and more behind. None when live video is off, the decoder is missing, or it
// is a recorder's camera, which Home Assistant does not have. A variable for the tests.
var soundSources = func(entity string) []func(context.Context) (io.ReadCloser, error) {
	if !CameraLive() || isReolink(entity) || isGo2RTC(entity) || !cameraStreamHere || !video.Installed() {
		return nil
	}
	var out []func(context.Context) (io.ReadCloser, error)
	if addr, user, pass, ok := talkAddress(entity); ok && video.CanRTSP() {
		out = append(out, rtspSounds(addr, func(ctx context.Context, picture bool) (io.ReadCloser, error) {
			return video.OpenCameraSoundRTSP(ctx, addr, user, pass, picture)
		})...)
	}
	if !streamFailedLately(entity) && canStream(entity) {
		out = append(out, func(ctx context.Context) (io.ReadCloser, error) {
			url, err := cameraStreamURL(ctx, entity)
			if err != nil {
				return nil, err
			}
			return video.OpenCameraSound(ctx, url)
		})
	}
	return out
}

// talkAddress is the RTSP address a Home Assistant camera is talked to through (feature/talkback) and
// its login, as the setup page set them, while Talk through cameras is allowed: that switch is what
// lets the device use the camera's login at all.
func talkAddress(entity string) (addr, user, pass string, ok bool) {
	c := config.Get()
	if !c.Security.TalkBack {
		return "", "", "", false
	}
	if a := c.TalkBack.Cameras[entity]; strings.HasPrefix(a, "rtsp://") {
		return a, c.TalkBack.User, c.TalkBack.Pass, true
	}
	return "", "", "", false
}

// pictureAddress is the RTSP address a Home Assistant camera's picture is read from and its login, as
// the setup page set them, under the same switch as talkAddress.
func pictureAddress(entity string) (addr, user, pass string, ok bool) {
	c := config.Get()
	if !c.Security.TalkBack {
		return "", "", "", false
	}
	if a := c.TalkBack.Pictures[entity]; strings.HasPrefix(a, "rtsp://") {
		return a, c.TalkBack.User, c.TalkBack.Pass, true
	}
	return "", "", "", false
}

// LiveRTSP is where entity's live picture is read from over RTSP and its login, with Live camera video on
// and a decoder that reads RTSP: go2rtc's own stream for one of its cameras, else the picture address the
// setup page gave it (pictureAddress). The Tessera page's camera tiles play it; one without it is shown
// from snapshots.
func LiveRTSP(entity string) (addr, user, pass string, ok bool) {
	if !CameraLive() || !cameraStreamHere || !video.Installed() || !video.CanRTSP() {
		return "", "", "", false
	}
	if isGo2RTC(entity) {
		addr, ok = go2rtcRTSP(entity)
		return addr, "", "", ok
	}
	return pictureAddress(entity)
}

// haCanStream is whether Home Assistant says it can stream the camera.
func haCanStream(entity string) bool {
	st, err := hass.Get().State(entity)
	if err != nil {
		return false
	}
	features, _ := st.Attributes["supported_features"].(float64)
	return int(features)&hass.CameraCanStream != 0
}

// pause waits d, or less if ctx ends; false when it did.
func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
