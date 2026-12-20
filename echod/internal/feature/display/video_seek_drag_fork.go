//go:build !dot && !spot

package display

import (
	"fmt"
	"image"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/touch"
)

// Fork-only live horizontal drag-to-seek over the fullscreen video picture (FORK.md).
// Dragging left/right anywhere over a seekable video scrubs smoothly with live seekbar + delta
// preview and commits on release; quick SwipeLeft/SwipeRight steps -10s/+10s. Vertical swipes
// (SwipeDown to close, SwipeUp for controls) cancel drag tracking cleanly.

const (
	videoDragTriggerPx = 28 // horizontal travel (in Show 5 base px) to begin scrubbing
	videoDragCancelY   = 36 // vertical travel that yields back to SwipeUp/SwipeDown
	videoSwipeStep     = 10 * time.Second
)

type videoDragState struct {
	mu         sync.Mutex
	activeMask uint32
	armed      bool
	scrubbing  bool
	swallowAll bool
	startX     int
	startY     int
	startPos   time.Duration
	target     time.Duration
	delta      time.Duration
	route      seekView
}

// videoDragSpan maps a full-screen horizontal drag to a proportional seek range clamped to [30s, 3m].
func videoDragSpan(dur time.Duration) time.Duration {
	span := dur / 3
	if span < 30*time.Second {
		span = 30 * time.Second
	}
	if span > 3*time.Minute {
		span = 3 * time.Minute
	}
	if dur > 0 && span > dur {
		span = dur
	}
	return span
}

func (d *Display) videoDragContact(c touch.Contact) {
	r := d.r
	if r == nil {
		return
	}
	var bit uint32
	if c.ID >= 0 && c.ID < 32 {
		bit = 1 << uint(c.ID)
	}

	switch c.Phase {
	case touch.ContactDown:
		d.videoDrag.mu.Lock()
		wasEmpty := d.videoDrag.activeMask == 0
		d.videoDrag.activeMask |= bit
		if wasEmpty {
			d.videoDrag.swallowAll = false
		}
		if !wasEmpty || c.ID != 0 {
			// Multi-touch cancels any active scrub cleanly.
			wasScrub := d.videoDrag.scrubbing
			d.videoDrag.armed = false
			d.videoDrag.scrubbing = false
			d.videoDrag.delta = 0
			d.videoDrag.mu.Unlock()
			if wasScrub {
				d.mu.Lock()
				d.seekF.moving = false
				d.mu.Unlock()
				d.wake()
			}
			return
		}
		d.videoDrag.armed = false
		d.videoDrag.scrubbing = false
		d.videoDrag.delta = 0
		d.videoDrag.mu.Unlock()

		if !d.videoUp() {
			return
		}
		st := video.Get().State()
		route := videoSeekRoute(st)
		if !route.tappable() {
			return
		}
		// Let seekbar.go own touches landing directly on the visible seekbar.
		pt := image.Pt(c.X, c.Y)
		if d.videoBarUp(st) && r.seekBars.zone().on(pt) {
			return
		}
		startPos := min(max(route.start+st.Pos, 0), route.dur)
		d.videoDrag.mu.Lock()
		d.videoDrag.armed = true
		d.videoDrag.startX = c.X
		d.videoDrag.startY = c.Y
		d.videoDrag.startPos = startPos
		d.videoDrag.target = startPos
		d.videoDrag.route = route
		d.videoDrag.mu.Unlock()

	case touch.ContactMove:
		if c.ID != 0 {
			return
		}
		d.videoDrag.mu.Lock()
		if !d.videoDrag.armed && !d.videoDrag.scrubbing {
			d.videoDrag.mu.Unlock()
			return
		}
		dx := c.X - d.videoDrag.startX
		dy := c.Y - d.videoDrag.startY
		adx, ady := dx, dy
		if adx < 0 {
			adx = -adx
		}
		if ady < 0 {
			ady = -ady
		}
		if !d.videoDrag.scrubbing {
			if ady >= r.s(videoDragCancelY) {
				d.videoDrag.armed = false
				d.videoDrag.mu.Unlock()
				return
			}
			if adx < r.s(videoDragTriggerPx) || adx*2 < ady*3 {
				d.videoDrag.mu.Unlock()
				return
			}
			d.videoDrag.scrubbing = true
			d.videoDrag.swallowAll = true
		}
		route := d.videoDrag.route
		span := videoDragSpan(route.dur)
		delta := time.Duration(float64(dx) / float64(max(r.w, 1)) * float64(span))
		target := min(max(d.videoDrag.startPos+delta, 0), route.dur)
		d.videoDrag.target = target
		d.videoDrag.delta = target - d.videoDrag.startPos
		d.videoDrag.mu.Unlock()

		d.mu.Lock()
		d.seekF.moving = true
		d.seekF.zone.view = route
		d.seekF.to = target
		d.videoUntil = time.Now().Add(videoControls)
		d.mu.Unlock()
		d.wake()

	case touch.ContactUp:
		d.videoDrag.mu.Lock()
		d.videoDrag.activeMask &^= bit
		scrub := c.ID == 0 && d.videoDrag.scrubbing
		route := d.videoDrag.route
		target := d.videoDrag.target
		if c.ID == 0 {
			d.videoDrag.armed = false
			d.videoDrag.scrubbing = false
			d.videoDrag.delta = 0
		}
		d.videoDrag.mu.Unlock()
		if scrub {
			d.mu.Lock()
			d.seekF.moving = false
			d.seekSentLocked(route, target)
			d.videoUntil = time.Now().Add(videoControls)
			d.mu.Unlock()
			seekRun(route, target)
			d.wake()
		}

	case touch.ContactCancel:
		d.videoDrag.mu.Lock()
		d.videoDrag.activeMask &^= bit
		wasScrub := c.ID == 0 && d.videoDrag.scrubbing
		if c.ID == 0 {
			d.videoDrag.armed = false
			d.videoDrag.scrubbing = false
			d.videoDrag.delta = 0
		}
		d.videoDrag.mu.Unlock()
		if wasScrub {
			d.mu.Lock()
			d.seekF.moving = false
			d.mu.Unlock()
			d.wake()
		}
	}
}

func (d *Display) swallowVideoDrag(_ touch.Gesture) bool {
	d.videoDrag.mu.Lock()
	defer d.videoDrag.mu.Unlock()
	return d.videoDrag.swallowAll
}

func (d *Display) videoDragNotice() string {
	d.videoDrag.mu.Lock()
	defer d.videoDrag.mu.Unlock()
	if !d.videoDrag.scrubbing {
		return ""
	}
	secs := int(d.videoDrag.delta.Round(time.Second) / time.Second)
	sign := "+"
	if secs < 0 {
		sign = "-"
		secs = -secs
	}
	return fmt.Sprintf("%s%ds  →  %s", sign, secs, videoTime(d.videoDrag.target))
}

func (d *Display) videoStepSeek(step time.Duration) bool {
	st := video.Get().State()
	route := videoSeekRoute(st)
	if !route.tappable() {
		return false
	}
	cur := route.start + st.Pos
	d.mu.Lock()
	if d.seekF.heldRoute == route.route && d.seekF.heldID == route.id && time.Now().Before(d.seekF.heldUntil) {
		cur = d.seekF.held
	}
	target := min(max(cur+step, 0), route.dur)
	d.seekSentLocked(route, target)
	d.videoUntil = time.Now().Add(videoControls)
	d.mu.Unlock()
	seekRun(route, target)
	return true
}

// videoOverlayBadge draws a compact themed toast pill (SponsorBlock skip notice or live
// drag-to-seek timestamp) right above the video controls bar and returns its bounding rectangle.
func (r *renderer) videoOverlayBadge(text string, controlsUp bool, hasSeek bool) image.Rectangle {
	if text == "" {
		return image.Rectangle{}
	}
	fc := r.faces()
	pw := min(r.w-2*r.margin, r.width(fc.navBold, text)+r.s(40))
	ph := r.s(44)
	botY := r.h - r.s(26)
	if controlsUp {
		botY = r.h - r.s(videoStripH) - r.s(14)
		if hasSeek {
			botY -= r.s(videoSeekH)
		}
	}
	pr := image.Rect((r.w-pw)/2, botY-ph, (r.w+pw)/2, botY)
	r.roundFill(pr, r.sf(22), surface(2), surface(1))
	r.roundStroke(pr, r.sf(22), r.sf(2), amber)
	lbl := r.fit(fc.navBold, text, pr.Dx()-r.s(24))
	r.text(fc.navBold, lbl, pr.Min.X+(pr.Dx()-r.width(fc.navBold, lbl))/2, pr.Min.Y+ph/2+r.s(7), cream)
	return pr.Inset(-r.s(4))
}
