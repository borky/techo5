//go:build !dot

package display

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/speaker"
)

// Tactile visual pulse animations and subtle synthesized click/drag sounds for Local Dashboards.
// Respects both config.Dashboard.MuteSounds and config.Quiet().

const (
	boardTapPulseDur  = 160 * time.Millisecond
	boardDropPulseDur = 220 * time.Millisecond
	boardDragLiftDur  = 140 * time.Millisecond
	boardViewSlideDur = 220 * time.Millisecond
	boardLevelAnimDur = 180 * time.Millisecond
	boardSoundMinGap  = 35 * time.Millisecond
)

type boardLevelAnimEntry struct {
	from   float64
	target float64
	at     time.Time
}

var boardFeedback struct {
	mu          sync.Mutex
	pulseRect   image.Rectangle
	pulseRad    float64
	pulseCol    color.RGBA
	pulseStart  time.Time
	pulseDur    time.Duration
	dragLiftAt  time.Time
	lastSoundAt time.Time

	// CPU view transition state (smooth directional glide when switching views).
	viewDocID string
	viewPath  string
	viewIdx   int
	viewAt    time.Time
	viewDir   float64

	// Smooth entity brightness/level fill bar interpolation + optimistic post-drag hold.
	levels    map[string]boardLevelAnimEntry
	optLevels map[string]boardOptLevelEntry
}

type boardOptLevelEntry struct {
	val   float64
	until time.Time
}

// boardSoundsEnabled reports whether tactile dashboard sounds should play right now.
func boardSoundsEnabled() bool {
	return !config.Get().Dashboard.MuteSounds && !config.Quiet()
}

func playBoardNotes(notes []speaker.Note) {
	if !boardSoundsEnabled() || len(notes) == 0 {
		return
	}
	now := time.Now()
	boardFeedback.mu.Lock()
	if now.Sub(boardFeedback.lastSoundAt) < boardSoundMinGap {
		boardFeedback.mu.Unlock()
		return
	}
	boardFeedback.lastSoundAt = now
	boardFeedback.mu.Unlock()
	speaker.Sound().Chime(notes)
}

// boardSoundTap plays a soft tactile click when tapping a card.
func boardSoundTap() {
	playBoardNotes([]speaker.Note{{Freq: 820, Ms: 16}})
}

// boardSoundButton plays a crisp click when tapping an inline control or edit button.
func boardSoundButton() {
	playBoardNotes([]speaker.Note{{Freq: 1060, Ms: 14}})
}

// boardSoundDragPick plays a gentle rising tone when picking up a card to drag.
func boardSoundDragPick() {
	playBoardNotes([]speaker.Note{{Freq: 540, Ms: 16}, {Freq: 760, Ms: 18}})
}

// boardSoundDragDrop plays a soft settling tone when dropping a card in place.
func boardSoundDragDrop() {
	playBoardNotes([]speaker.Note{{Freq: 720, Ms: 16}, {Freq: 540, Ms: 22}})
}

// triggerBoardPulse starts a smooth ease-out visual press/drop highlight pulse over rect.
func triggerBoardPulse(rect image.Rectangle, rad float64, col color.RGBA, dur time.Duration) {
	if rect.Empty() {
		return
	}
	if dur <= 0 {
		dur = boardTapPulseDur
	}
	if col.A == 0 {
		col = color.RGBA{255, 255, 255, 255}
	}
	boardFeedback.mu.Lock()
	boardFeedback.pulseRect = rect
	boardFeedback.pulseRad = rad
	boardFeedback.pulseCol = col
	boardFeedback.pulseStart = time.Now()
	boardFeedback.pulseDur = dur
	boardFeedback.mu.Unlock()
}

// markBoardDragLift records the start time of a card drag for smooth lift-in animation.
func markBoardDragLift() {
	boardFeedback.mu.Lock()
	boardFeedback.dragLiftAt = time.Now()
	boardFeedback.mu.Unlock()
}

// boardDragLiftProgress returns 0..1 ease-out progress for the active drag pill animation.
func boardDragLiftProgress(now time.Time) float64 {
	boardFeedback.mu.Lock()
	at := boardFeedback.dragLiftAt
	boardFeedback.mu.Unlock()
	if at.IsZero() {
		return 1
	}
	t := float64(now.Sub(at)) / float64(boardDragLiftDur)
	if t <= 0 {
		return 0
	}
	if t >= 1 {
		return 1
	}
	// Cubic ease-out.
	inv := 1 - t
	return 1 - inv*inv*inv
}

// boardPulseState returns the current active tap/drop pulse highlight (alpha == 0 when idle).
func boardPulseState(now time.Time) (rect image.Rectangle, rad float64, col color.RGBA, alpha float64, rem time.Duration) {
	boardFeedback.mu.Lock()
	r := boardFeedback.pulseRect
	rd := boardFeedback.pulseRad
	c := boardFeedback.pulseCol
	start := boardFeedback.pulseStart
	dur := boardFeedback.pulseDur
	boardFeedback.mu.Unlock()

	if r.Empty() || dur <= 0 || start.IsZero() {
		return image.Rectangle{}, 0, color.RGBA{}, 0, 0
	}
	elapsed := now.Sub(start)
	if elapsed < 0 || elapsed >= dur {
		return image.Rectangle{}, 0, color.RGBA{}, 0, 0
	}
	t := float64(elapsed) / float64(dur)
	// Fast ease-out decay from 0.24 down to 0.
	alpha = 0.24 * math.Pow(1-t, 1.8)
	return r, rd, c, alpha, dur - elapsed
}

// boardFeedbackAnimating reports whether any local dashboard tap/drop pulse, drag lift, active
// edit drag, popup open/close/drag, view slide, or card level interpolation needs smooth frame pacing.
func boardFeedbackAnimating(now time.Time) bool {
	if !boards.IsLocalPath(dashboard.Get().ActivePath()) {
		return false
	}
	if boardPopupAnimating(now) {
		return true
	}
	if _, _, _, _, rem := boardPulseState(now); rem > 0 {
		return true
	}
	if boardEditDragging() {
		return true
	}
	if boardViewTransAnimating(now) || boardAnyLevelAnimating(now) {
		return true
	}
	boardFeedback.mu.Lock()
	at := boardFeedback.dragLiftAt
	boardFeedback.mu.Unlock()
	elapsed := now.Sub(at)
	return !at.IsZero() && elapsed >= 0 && elapsed < boardDragLiftDur
}

// boardSyncViewTracker keeps the CPU view tracker aligned with GPU frames so opening a popup
// after a GPU view switch never replays a false CPU view slide.
func boardSyncViewTracker(docID, viewPath string, viewIdx int) {
	boardFeedback.mu.Lock()
	boardFeedback.viewDocID = docID
	boardFeedback.viewPath = viewPath
	boardFeedback.viewIdx = viewIdx
	boardFeedback.viewAt = time.Time{}
	boardFeedback.viewDir = 0
	boardFeedback.mu.Unlock()
}

// boardSetOptimisticLevel holds a card's released slider value briefly (~1.5s) until HA or a
// direct device confirms it, preventing the brightness bar from bouncing back to the old value.
func boardSetOptimisticLevel(ent string, val float64) {
	if ent == "" {
		return
	}
	boardFeedback.mu.Lock()
	if boardFeedback.optLevels == nil {
		boardFeedback.optLevels = make(map[string]boardOptLevelEntry, 16)
	}
	if len(boardFeedback.optLevels) >= 64 {
		clear(boardFeedback.optLevels)
	}
	boardFeedback.optLevels[ent] = boardOptLevelEntry{val: val, until: time.Now().Add(1500 * time.Millisecond)}
	if boardFeedback.levels == nil {
		boardFeedback.levels = make(map[string]boardLevelAnimEntry, 32)
	}
	boardFeedback.levels[ent] = boardLevelAnimEntry{from: val, target: val}
	boardFeedback.mu.Unlock()
}

func boardOptimisticLevel(ent string, liveTarget float64, now time.Time) (float64, bool) {
	boardFeedback.mu.Lock()
	defer boardFeedback.mu.Unlock()
	opt, ok := boardFeedback.optLevels[ent]
	if !ok {
		return 0, false
	}
	if now.After(opt.until) || math.Abs(liveTarget-opt.val) < 0.03 {
		delete(boardFeedback.optLevels, ent)
		return 0, false
	}
	return opt.val, true
}

// boardViewSlideOffset detects same-board view switches on CPU and returns the smooth ease-out X
// offset (pixels) for incoming cards.
func boardViewSlideOffset(docID, viewPath string, viewIdx int, now time.Time) (int, bool) {
	boardFeedback.mu.Lock()
	defer boardFeedback.mu.Unlock()
	if boardFeedback.viewDocID != docID {
		boardFeedback.viewDocID = docID
		boardFeedback.viewPath = viewPath
		boardFeedback.viewIdx = viewIdx
		boardFeedback.viewAt = time.Time{}
		boardFeedback.viewDir = 0
		return 0, false
	}
	if boardFeedback.viewPath != "" && boardFeedback.viewPath != viewPath {
		dir := 1.0
		if viewIdx < boardFeedback.viewIdx {
			dir = -1.0
		}
		boardFeedback.viewPath = viewPath
		boardFeedback.viewIdx = viewIdx
		boardFeedback.viewAt = now
		boardFeedback.viewDir = dir
	} else {
		boardFeedback.viewPath = viewPath
		boardFeedback.viewIdx = viewIdx
	}
	if boardFeedback.viewAt.IsZero() {
		return 0, false
	}
	elapsed := now.Sub(boardFeedback.viewAt)
	if elapsed < 0 || elapsed >= boardViewSlideDur {
		boardFeedback.viewAt = time.Time{}
		return 0, false
	}
	t := float64(elapsed) / float64(boardViewSlideDur)
	inv := 1 - t
	rem := inv * inv * inv
	return int(math.Round(boardFeedback.viewDir * 48.0 * rem)), true
}

func boardViewTransAnimating(now time.Time) bool {
	boardFeedback.mu.Lock()
	at := boardFeedback.viewAt
	boardFeedback.mu.Unlock()
	elapsed := now.Sub(at)
	return !at.IsZero() && elapsed >= 0 && elapsed < boardViewSlideDur
}

// boardAnimLevel smoothly eases an entity's fill bar (0..1) over 180 ms when toggled or updated
// remotely, snapping immediately while the user drags a slider directly.
func boardAnimLevel(ent string, target float64, now time.Time, immediate bool) float64 {
	if ent == "" {
		return target
	}
	boardFeedback.mu.Lock()
	defer boardFeedback.mu.Unlock()
	if boardFeedback.levels == nil {
		boardFeedback.levels = make(map[string]boardLevelAnimEntry, 32)
	}
	cur, ok := boardFeedback.levels[ent]
	if !ok || immediate {
		if len(boardFeedback.levels) >= 128 {
			clear(boardFeedback.levels)
		}
		boardFeedback.levels[ent] = boardLevelAnimEntry{from: target, target: target}
		return target
	}
	curVal := evalLevelAnim(cur, now)
	if math.Abs(cur.target-target) > 0.005 {
		boardFeedback.levels[ent] = boardLevelAnimEntry{from: curVal, target: target, at: now}
		return curVal
	}
	return curVal
}

func evalLevelAnim(e boardLevelAnimEntry, now time.Time) float64 {
	if e.at.IsZero() || math.Abs(e.target-e.from) < 0.002 {
		return e.target
	}
	elapsed := now.Sub(e.at)
	if elapsed <= 0 {
		return e.from
	}
	if elapsed >= boardLevelAnimDur {
		return e.target
	}
	t := float64(elapsed) / float64(boardLevelAnimDur)
	inv := 1 - t
	ease := 1 - inv*inv*inv
	return e.from + (e.target-e.from)*ease
}

func boardAnyLevelAnimating(now time.Time) bool {
	boardFeedback.mu.Lock()
	defer boardFeedback.mu.Unlock()
	for _, e := range boardFeedback.levels {
		if !e.at.IsZero() {
			if elapsed := now.Sub(e.at); elapsed >= 0 && elapsed < boardLevelAnimDur {
				return true
			}
		}
	}
	return false
}

func boardOptimisticLevelRemaining(now time.Time) time.Duration {
	boardFeedback.mu.Lock()
	defer boardFeedback.mu.Unlock()
	var earliest time.Duration
	for _, opt := range boardFeedback.optLevels {
		if now.Before(opt.until) {
			rem := opt.until.Sub(now)
			if earliest == 0 || rem < earliest {
				earliest = rem
			}
		}
	}
	return earliest
}

// boardOptimisticLevelKey returns a deterministic fingerprint of unexpired optimistic card levels
// so GPU ring tile keys invalidate immediately when an optimistic drag level expires.
func boardOptimisticLevelKey(now time.Time) string {
	boardFeedback.mu.Lock()
	defer boardFeedback.mu.Unlock()
	if len(boardFeedback.optLevels) == 0 {
		return ""
	}
	var keys []string
	for ent, opt := range boardFeedback.optLevels {
		if now.Before(opt.until) {
			keys = append(keys, ent)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("|opt:")
	for i, ent := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%s=%.2f", ent, boardFeedback.optLevels[ent].val)
	}
	return b.String()
}

// boardOptimisticLevelFor returns the unexpired optimistic drag value for one entity, if any.
func boardOptimisticLevelFor(ent string, now time.Time) (float64, bool) {
	if ent == "" {
		return 0, false
	}
	boardFeedback.mu.Lock()
	defer boardFeedback.mu.Unlock()
	opt, ok := boardFeedback.optLevels[ent]
	if !ok || !now.Before(opt.until) {
		return 0, false
	}
	return opt.val, true
}

// boardTapFeedback triggers tactile visual pulse + sound when tapping a local dashboard tile/button.
func (d *Display) boardTapFeedback(t *dashTile) {
	if t == nil || !boards.IsLocalPath(dashboard.Get().ActivePath()) {
		return
	}
	if t.action != nil && (strings.HasPrefix(t.action.View, "techo5:") || strings.HasPrefix(t.action.Service, "cover.") || strings.HasPrefix(t.action.Service, "climate.") || strings.HasPrefix(t.action.Service, "media_player.")) {
		boardSoundButton()
	} else {
		boardSoundTap()
	}
	triggerBoardPulse(t.r, 16, color.RGBA{255, 255, 255, 255}, boardTapPulseDur)
	d.wake()
}
