//go:build !dot && !spot

package display

import (
	"image"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/touch"
)

// Fork-only live edge-swipe opener/closer using touch.Contacts so right-edge drawer opens,
// drawer right-swipe closes, and left-edge dashboard opens trigger mid-gesture (~60 px of
// horizontal travel) instead of waiting ~120-180 ms for finger release (touch.go:lift).
// Upstream touch.go stays untouched. Once a live swipe fires, every subsequent gesture from
// that same contact (including follow-mode Hold/Drag/Release if a dashboard just opened) is
// swallowed in Display.gesture until a fresh first-finger ContactDown arrives.

type edgeSwipeMode uint8

const (
	edgeModeNone edgeSwipeMode = iota
	edgeModeOpenDrawer
	edgeModeOpenDash
	edgeModeCloseDrawer
)

const (
	edgeTriggerPx    = 60 // horizontal travel (in Show 5 base px) to fire mid-swipe
	edgeClosePx      = 65 // slightly wider for in-drawer right-swipe close so scrolling never misfires
	edgeCancelVertPx = 36 // vertical travel that cancels edge tracking (vertical scroll / volume)
)

type edgeSwipeState struct {
	mu         sync.Mutex
	activeMask uint32 // bitmask of currently pressed contact IDs (0..MaxContacts-1)
	fingerDown atomic.Bool
	active     bool
	mode       edgeSwipeMode
	startX     int
	startY     int
	swallowAll bool // swallow all gestures from the fired contact until next fresh ContactDown
}

func (e *edgeSwipeState) isFingerDown() bool {
	return e.fingerDown.Load()
}

func isPlainEdgeClock(p pageID) bool {
	return p.phase == "idle" &&
		!p.call && !p.ring && !p.pin && !p.ask && !p.videoAsk && !p.video &&
		!p.pairing && !p.wifi && !p.qr && !p.camTest && !p.sheet && !p.picker &&
		!p.camera && !p.alert && !p.calendar && !p.deck && !p.radar && !p.weather &&
		!p.dash && !p.dashSheet && !p.playing && !p.drawer && !p.drawerPick &&
		!p.saver && !p.sunrise && !p.redClock && p.custom == ""
}

func isCleanOpenDrawer(p pageID) bool {
	return p.drawer && !p.drawerPick && !p.sheet && !p.picker &&
		!p.call && !p.ring && !p.pin && !p.ask && !p.videoAsk && !p.video &&
		!p.pairing && !p.wifi && !p.qr && !p.camTest && !p.camera &&
		!p.alert && !p.calendar && !p.deck && !p.radar && !p.weather
}

// edgeSwipeBlockedOutsideMu checks overlays/pages not represented in pageID without holding d.mu.
func (d *Display) edgeSwipeBlockedOutsideMu(now time.Time) bool {
	return d.panelActive() || d.volumeSliderUp() || d.addonPageShowing() || d.ytappShowing() || d.firstRunActive() ||
		d.portalViewAt(now) != nil || d.noticeHeld() || d.answerUp(now) || d.ringing(now).any()
}

// edgeSwipeContact observes raw single-finger contact events and triggers right-edge drawer open,
// left-edge dashboard open, or drawer close as soon as clear horizontal travel crosses threshold.
func (d *Display) edgeSwipeContact(c touch.Contact) {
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
		now := time.Now()
		d.edgeSwipe.mu.Lock()
		wasEmpty := d.edgeSwipe.activeMask == 0
		d.edgeSwipe.activeMask |= bit
		d.edgeSwipe.fingerDown.Store(d.edgeSwipe.activeMask != 0)
		d.edgeSwipe.active = false
		d.edgeSwipe.mode = edgeModeNone
		if wasEmpty {
			// Fresh first finger down: end any swallow from the previous contact.
			d.edgeSwipe.swallowAll = false
		}
		d.edgeSwipe.mu.Unlock()

		// Arm only on a clean single first finger (never on a multi-touch chord or reused ID 0
		// while another finger is still held down).
		if !wasEmpty || c.ID != 0 {
			return
		}
		if d.edgeSwipeBlockedOutsideMu(now) {
			return
		}
		d.mu.Lock()
		// deckShowing() and customShowing() both re-acquire d.mu, so their predicates are inlined
		// here (the lock is already held) to avoid a self-deadlock.
		on := d.on && !d.nightGlow && !d.appsPop && d.photoHide == nil && !d.wifiOpen &&
			!d.castShowing && !(d.deckUp && d.deckOnScreen && pageIdle(d.view.Phase)) &&
			!(d.customs.shown != "" && pageIdle(d.view.Phase)) && !d.sheet
		shown := d.pageShown
		upd := d.updateShown(now)
		drawerOpen := d.drawer && d.drawerPick == ""
		d.mu.Unlock()
		if !on || upd {
			return
		}

		// Do not intercept contacts starting on an add-on card, pop-up or seek bar.
		pt := image.Pt(c.X, c.Y)
		if r.popupTapped(pt) || !r.seekBars.zone().bar.Empty() {
			return
		}
		r.zmu.Lock()
		cardAt := r.addon.cardAt
		r.zmu.Unlock()
		if cardAt.id != "" && pt.In(cardAt.box) {
			return
		}

		edge := r.drawerEdge()
		var mode edgeSwipeMode
		switch {
		case drawerOpen && isCleanOpenDrawer(shown):
			mode = edgeModeCloseDrawer
		case !drawerOpen && isPlainEdgeClock(shown):
			if c.X >= r.w-edge {
				mode = edgeModeOpenDrawer
			} else if c.X < edge {
				mode = edgeModeOpenDash
			}
		}
		if mode == edgeModeNone {
			return
		}
		d.edgeSwipe.mu.Lock()
		// Verify no second finger landed while we inspected display state.
		if d.edgeSwipe.activeMask == bit {
			d.edgeSwipe.active = true
			d.edgeSwipe.mode = mode
			d.edgeSwipe.startX = c.X
			d.edgeSwipe.startY = c.Y
		}
		d.edgeSwipe.mu.Unlock()

	case touch.ContactMove:
		if c.ID != 0 {
			return
		}
		d.edgeSwipe.mu.Lock()
		if !d.edgeSwipe.active {
			d.edgeSwipe.mu.Unlock()
			return
		}
		mode := d.edgeSwipe.mode
		dx := c.X - d.edgeSwipe.startX
		dy := c.Y - d.edgeSwipe.startY
		if abs(dy) >= r.s(edgeCancelVertPx) && abs(dy)*2 > abs(dx) {
			d.edgeSwipe.active = false
			d.edgeSwipe.mode = edgeModeNone
			d.edgeSwipe.mu.Unlock()
			return
		}
		var fire edgeSwipeMode
		switch mode {
		case edgeModeOpenDrawer:
			if -dx >= r.s(edgeTriggerPx) && -dx > 2*abs(dy) {
				fire = mode
			}
		case edgeModeOpenDash:
			if dx >= r.s(edgeTriggerPx) && dx > 2*abs(dy) {
				fire = mode
			}
		case edgeModeCloseDrawer:
			if dx >= r.s(edgeClosePx) && dx > 2*abs(dy) {
				fire = mode
			}
		}
		if fire == edgeModeNone {
			d.edgeSwipe.mu.Unlock()
			return
		}
		d.edgeSwipe.active = false
		d.edgeSwipe.mode = edgeModeNone
		d.edgeSwipe.mu.Unlock()

		now := time.Now()
		if d.edgeSwipeBlockedOutsideMu(now) {
			return
		}
		d.mu.Lock()
		if !d.on || d.nightGlow || d.sheet {
			d.mu.Unlock()
			return
		}
		d.touchedAt = now
		tab := d.drawerTab
		drawerStillOpen := d.drawer && d.drawerPick == ""
		d.mu.Unlock()

		switch fire {
		case edgeModeOpenDrawer:
			d.pressClear()
			d.armEdgeSwallow()
			d.openDrawer(tab)
		case edgeModeCloseDrawer:
			if !drawerStillOpen {
				return
			}
			d.pressClear()
			d.armEdgeSwallow()
			d.closeDrawer()
		case edgeModeOpenDash:
			d.pressClear()
			if d.openDashboard() || d.openCustom("") {
				d.armEdgeSwallow()
			}
		}

	case touch.ContactUp, touch.ContactCancel:
		// Keep swallowAll armed across ContactUp/ContactCancel because touch.go emits ContactUp
		// just before emitting the release gesture (SwipeLeft/SwipeRight or follow-mode Release).
		d.edgeSwipe.mu.Lock()
		d.edgeSwipe.activeMask &^= bit
		d.edgeSwipe.fingerDown.Store(d.edgeSwipe.activeMask != 0)
		if c.ID == 0 {
			d.edgeSwipe.active = false
			d.edgeSwipe.mode = edgeModeNone
		}
		d.edgeSwipe.mu.Unlock()
	}
}

func (d *Display) armEdgeSwallow() {
	d.edgeSwipe.mu.Lock()
	d.edgeSwipe.swallowAll = true
	d.edgeSwipe.mu.Unlock()
}

// swallowEdgeSwipe suppresses every gesture emitted for the same contact after edgeSwipeContact
// already acted mid-swipe (including follow-mode Hold/Drag/Release on a newly revealed dashboard)
// until a fresh first-finger ContactDown clears swallowAll.
func (d *Display) swallowEdgeSwipe(_ touch.Gesture) bool {
	d.edgeSwipe.mu.Lock()
	defer d.edgeSwipe.mu.Unlock()
	return d.edgeSwipe.swallowAll
}
