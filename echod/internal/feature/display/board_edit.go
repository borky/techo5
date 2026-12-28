//go:build !dot

package display

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/safe"
)

// On-device touch editor: edits the active local dashboard in place over the shared
// EditCanvasReport, DashboardOps, and EditorSession without drawing a separate screen.

type boardEditUIState struct {
	mu             sync.Mutex
	discardArmedAt time.Time
	pressActive    bool
	pressStart     image.Point
	pressScroll    int
	pressSelected  bool
	dragCard       *dashdoc.CardRect
	dragPt         image.Point
	dragMoved      bool
	toast          string
	toastUntil     time.Time

	// Post-slide/scroll touch bounce guard (suppresses accidental tap bounce within 250ms & 32px).
	lastLiftAt time.Time
	lastLiftPt image.Point
}

var boardEditUI boardEditUIState

func boardEditDragging() bool {
	boardEditUI.mu.Lock()
	defer boardEditUI.mu.Unlock()
	return boardEditUI.dragCard != nil && boardEditUI.dragMoved
}

func boardEditToast(now time.Time) string {
	msg, _ := boardEditToastRemaining(now)
	return msg
}

func boardEditToastRemaining(now time.Time) (string, time.Duration) {
	boardEditUI.mu.Lock()
	defer boardEditUI.mu.Unlock()
	if boardEditUI.toast != "" && now.Before(boardEditUI.toastUntil) {
		return boardEditUI.toast, boardEditUI.toastUntil.Sub(now)
	}
	return "", 0
}

func setBoardEditToast(msg string, dur time.Duration) {
	boardEditUI.mu.Lock()
	boardEditUI.toast = msg
	boardEditUI.toastUntil = time.Now().Add(dur)
	boardEditUI.mu.Unlock()
}

func boardEditDragOverlay() (*dashdoc.CardRect, image.Point, bool) {
	boardEditUI.mu.Lock()
	defer boardEditUI.mu.Unlock()
	if boardEditUI.dragCard == nil || !boardEditUI.dragMoved {
		return nil, image.Point{}, false
	}
	cp := *boardEditUI.dragCard
	return &cp, boardEditUI.dragPt, true
}

func (d *Display) recordBoardSlideLift(x, y int) {
	boardEditUI.mu.Lock()
	boardEditUI.lastLiftAt = time.Now()
	boardEditUI.lastLiftPt = image.Pt(x, y)
	boardEditUI.mu.Unlock()
}

func (d *Display) boardSlideBounced(x, y int) bool {
	boardEditUI.mu.Lock()
	at, pt := boardEditUI.lastLiftAt, boardEditUI.lastLiftPt
	boardEditUI.mu.Unlock()
	if at.IsZero() || time.Since(at) > 250*time.Millisecond {
		return false
	}
	return abs(x-pt.X) <= 32 && abs(y-pt.Y) <= 32
}

func (d *Display) wireBoardHooks() {
	b := boards.Get()
	if d.dev != nil {
		if w, h := d.dev.Size(); w > 0 && h > 0 {
			b.SetScreenSize(w, h)
		}
	}
	b.SetOpenLinkHook(func(dl boards.DeepLink) bool {
		switch dl.Kind {
		case "alarms", "timers":
			d.tileAction(&dashTile{action: &dashboard.Action{View: dashboard.AlarmsPath}})
			return true
		case "weather":
			d.tileAction(&dashTile{action: &dashboard.Action{View: dashboard.WeatherPath}})
			return true
		case "radar":
			d.tileAction(&dashTile{action: &dashboard.Action{View: dashboard.RadarPath}})
			return true
		case "library":
			d.tileAction(&dashTile{action: &dashboard.Action{View: dashboard.LibraryPath}})
			return true
		case "player":
			act := ""
			if len(dl.Args) > 0 {
				act = dl.Args[0]
			}
			switch act {
			case "toggle":
				sendTransport(media.TransportToggle)
			case "next":
				sendTransport(media.TransportNext)
			case "previous":
				sendTransport(media.TransportPrevious)
			default:
				return false
			}
			return true
		}
		return false
	})
}

func (d *Display) boardIsEditing() bool {
	sess, _ := d.boardEditing()
	return sess != nil
}

func (d *Display) boardEditing() (*dashdoc.EditorSession, *boardPlan) {
	sess, edBoard := boards.Get().Editing()
	if sess == nil {
		return nil, nil
	}
	// Only intercept taps when the currently displayed dashboard is the board being edited.
	bp, _, ok := boards.SplitLocalPath(dashboard.Get().ActivePath())
	if !ok {
		return nil, nil
	}
	doc, exists := boards.Get().Store().Get(bp)
	if !exists || doc.ID() != edBoard {
		return nil, nil
	}
	return sess, lastBoardPlan()
}

// boardEditTap handles taps while the on-device editor is active, in strict visual z-order:
// 1. Floating bottom action bar
// 2. Floating contextual selection capsule (card, dock, or section)
// 3. Pinned dock controls (add button, dock identity chip, dock cards, dock background)
// 4. Strictly inside ContentRect: add slots, scroll cards, section headers & backgrounds
// 5. Empty background deselection
func (d *Display) boardEditTap(x, y int) bool {
	sess, plan := d.boardEditing()
	if sess == nil || plan == nil {
		return false
	}
	m := newBoardMetrics(plan.Area, plan.Theme)
	pt := image.Pt(x, y)

	// 1. Floating bottom action dock.
	dockR, barBtns := editBarLayout(plan, m)
	if pt.In(dockR) {
		for _, bt := range barBtns {
			if pt.In(bt.rect) {
				if !bt.disabled {
					boardSoundButton()
					triggerBoardPulse(bt.rect, float64(m.sc(12)), color.RGBA{255, 255, 255, 255}, boardTapPulseDur)
					d.handleBoardEditBar(sess, plan, bt.id)
					d.wake()
				}
				return true
			}
		}
		return true
	}

	d.mu.Lock()
	scroll := d.dashScroll
	d.mu.Unlock()

	// 2. Elevated floating selection capsule (card, dock, or section).
	sel := sess.Selection()
	if tb, ok := selectedToolbarLayout(plan, sel, scroll, m); ok && pt.In(tb.capsule) {
		for _, bt := range tb.buttons {
			if pt.In(bt.rect) {
				if !bt.disabled {
					boardSoundButton()
					triggerBoardPulse(bt.rect, float64(m.sc(14)), color.RGBA{255, 255, 255, 255}, boardTapPulseDur)
					d.handleSelectedToolbarAction(sess, plan, sel, bt.id)
					d.wake()
				}
				return true
			}
		}
		return true
	}

	// 3. Pinned docks (always above scrolled content — never let taps leak through empty docks!).
	for _, dk := range plan.Report.Docks {
		dr := image.Rect(dk.Rect.X, dk.Rect.Y, dk.Rect.X+dk.Rect.W, dk.Rect.Y+dk.Rect.H)
		if !pt.In(dr) {
			continue
		}
		addR := image.Rect(dk.AddRect.X, dk.AddRect.Y, dk.AddRect.X+dk.AddRect.W, dk.AddRect.Y+dk.AddRect.H)
		setR := image.Rect(dk.SettingsRect.X, dk.SettingsRect.Y, dk.SettingsRect.X+dk.SettingsRect.W, dk.SettingsRect.Y+dk.SettingsRect.H)
		if pt.In(addR) {
			d.editAddCardInDock(sess, dk.Index)
			d.wake()
			return true
		}
		if pt.In(setR) {
			sess.Select(dashdoc.Selection{Kind: "dock", ID: dk.ID, Dock: dk.Index})
			boards.Get().Changed.Emit(struct{}{})
			d.wake()
			return true
		}
		// Check cards inside this dock.
		for _, c := range plan.Report.Cards {
			if !c.InDock || c.Dock != dk.Index {
				continue
			}
			cr := image.Rect(c.Rect.X, c.Rect.Y, c.Rect.X+c.Rect.W, c.Rect.Y+c.Rect.H)
			if pt.In(cr) {
				sess.Select(dashdoc.Selection{
					Kind: "card", ID: c.ID, Band: "dock", Dock: c.Dock, Index: c.Index,
				})
				boards.Get().Changed.Emit(struct{}{})
				d.wake()
				return true
			}
		}
		// Tapping empty dock background selects the dock itself so it can be edited or removed!
		sess.Select(dashdoc.Selection{Kind: "dock", ID: dk.ID, Dock: dk.Index})
		boards.Get().Changed.Emit(struct{}{})
		d.wake()
		return true
	}

	// 4. Scrollable content — ONLY hit-test points strictly inside ContentRect!
	if pt.In(plan.ContentRect) {
		// 4a. Add card / Add section slots.
		for _, sl := range plan.Report.AddSlots {
			if sl.InDock {
				continue
			}
			sr := image.Rect(sl.Rect.X, sl.Rect.Y-scroll, sl.Rect.X+sl.Rect.W, sl.Rect.Y+sl.Rect.H-scroll).Intersect(plan.ContentRect)
			if !pt.In(sr) {
				continue
			}
			if sl.Kind == "add_section" {
				if d.editApply(sess, "section.add", map[string]any{"view": sl.View, "column": sl.Column}, tr("board_toast_sec_added")) {
					if v, ok := sess.Doc().View(sl.View); ok && len(v.Sections()) > 0 {
						last := v.Sections()[len(v.Sections())-1]
						sess.Select(dashdoc.Selection{Kind: "section", ID: last.ID(), View: sl.View, Section: last.Index})
					}
					d.scrollToSelection(sess, plan)
				}
			} else {
				d.editAddCardInSection(sess, plan, sl.View, sl.Section)
			}
			d.wake()
			return true
		}

		// 4b. Scrollable cards.
		for _, c := range plan.Report.Cards {
			if c.InDock {
				continue
			}
			cr := image.Rect(c.Rect.X, c.Rect.Y-scroll, c.Rect.X+c.Rect.W, c.Rect.Y+c.Rect.H-scroll).Intersect(plan.ContentRect)
			if pt.In(cr) {
				sess.Select(dashdoc.Selection{
					Kind:    "card",
					ID:      c.ID,
					View:    c.View,
					Band:    c.Band,
					Section: c.Section,
					Index:   c.Index,
				})
				boards.Get().Changed.Emit(struct{}{})
				d.wake()
				return true
			}
		}

		// 4c. Section header or section background selects the section!
		for _, sec := range plan.Report.Sections {
			tr := image.Rect(sec.TabRect.X, sec.TabRect.Y-scroll, sec.TabRect.X+sec.TabRect.W, sec.TabRect.Y+sec.TabRect.H-scroll).Intersect(plan.ContentRect)
			sr := image.Rect(sec.Rect.X, sec.Rect.Y-scroll, sec.Rect.X+sec.Rect.W, sec.Rect.Y+sec.Rect.H-scroll).Intersect(plan.ContentRect)
			if pt.In(tr) || pt.In(sr) {
				sess.Select(dashdoc.Selection{Kind: "section", ID: sec.ID, View: sec.View, Section: sec.Index})
				boards.Get().Changed.Emit(struct{}{})
				d.wake()
				return true
			}
		}
	}

	// 5. Clear selection on empty background tap.
	sess.Select(dashdoc.Selection{})
	boards.Get().Changed.Emit(struct{}{})
	d.wake()
	return true
}

func (d *Display) editApply(sess *dashdoc.EditorSession, op string, params map[string]any, okToast string) bool {
	if _, err := sess.ApplyOp(op, params, ""); err != nil {
		setBoardEditToast(err.Error(), 3*time.Second)
		boards.Get().Changed.Emit(struct{}{})
		return false
	}
	if okToast != "" {
		setBoardEditToast(okToast, 2500*time.Millisecond)
	}
	boards.Get().Changed.Emit(struct{}{})
	return true
}

func (d *Display) editAddCardInSection(sess *dashdoc.EditorSession, plan *boardPlan, viewPath string, secIdx int) {
	// Ensure view has at least one section if adding into an empty view.
	if v, ok := sess.Doc().View(viewPath); ok && len(v.Sections()) == 0 {
		if !d.editApply(sess, "section.add", map[string]any{"view": viewPath}, "") {
			return
		}
		secIdx = 0
	}
	if !d.editApply(sess, "card.add", map[string]any{"view": viewPath, "section": secIdx, "type": "tile"}, tr("board_toast_card_added")) {
		return
	}
	if v, ok := sess.Doc().View(viewPath); ok && secIdx >= 0 && secIdx < len(v.Sections()) {
		cards := v.Sections()[secIdx].Cards()
		idx := max(0, len(cards)-1)
		nextSel := dashdoc.Selection{Kind: "card", View: viewPath, Section: secIdx, Index: idx}
		nextSel.ID = cardIDAtSelection(sess.Doc(), nextSel)
		sess.Select(nextSel)
		d.scrollToSelection(sess, plan)
	}
}

func (d *Display) editAddCardInDock(sess *dashdoc.EditorSession, dockIdx int) {
	if !d.editApply(sess, "card.add", map[string]any{"dock": dockIdx, "type": "button"}, tr("board_toast_card_added")) {
		return
	}
	docks := sess.Doc().Docks()
	if dockIdx >= 0 && dockIdx < len(docks) {
		idx := max(0, len(docks[dockIdx].Cards())-1)
		nextSel := dashdoc.Selection{Kind: "card", Band: "dock", Dock: dockIdx, Index: idx}
		nextSel.ID = cardIDAtSelection(sess.Doc(), nextSel)
		sess.Select(nextSel)
	}
}

// scrollToSelection recomputes layout for the updated doc and scrolls so the newly added/selected
// item is visibly inside plan.ContentRect.
func (d *Display) scrollToSelection(sess *dashdoc.EditorSession, oldPlan *boardPlan) {
	if oldPlan == nil || sess == nil {
		return
	}
	sel := sess.Selection()
	newPlan := layoutBoard(sess.Doc(), oldPlan.ViewPath, oldPlan.Area, oldPlan.Theme, nil, boards.Get().EntitiesStore().Snapshot(), true, true, time.Now())
	if newPlan == nil {
		return
	}
	var targetY0, targetY1 int
	found := false
	if sel.Kind == "card" && sel.Band != "dock" {
		for _, c := range newPlan.Report.Cards {
			if !c.InDock && c.View == sel.View && c.Band == sel.Band && c.Section == sel.Section && c.Index == sel.Index {
				targetY0, targetY1, found = c.Rect.Y, c.Rect.Y+c.Rect.H, true
				break
			}
		}
	} else if sel.Kind == "section" {
		for _, s := range newPlan.Report.Sections {
			if s.View == sel.View && s.Index == sel.Section {
				targetY0, targetY1, found = s.Rect.Y, s.Rect.Y+s.Rect.H, true
				break
			}
		}
	}
	if !found {
		return
	}
	maxScroll := max(newPlan.ContentH-newPlan.ContentRect.Dy(), 0)
	d.mu.Lock()
	cur := d.dashScroll
	if targetY1-cur > newPlan.ContentRect.Max.Y {
		cur = min(maxScroll, targetY1-newPlan.ContentRect.Max.Y+24)
	} else if targetY0-cur < newPlan.ContentRect.Min.Y {
		cur = max(0, targetY0-newPlan.ContentRect.Min.Y-24)
	}
	d.dashScroll = cur
	d.mu.Unlock()
}

func (d *Display) handleBoardEditBar(sess *dashdoc.EditorSession, plan *boardPlan, id string) {
	switch id {
	case "add_card":
		sel := sess.Selection()
		if sel.Kind == "dock" || (sel.Kind == "card" && sel.Band == "dock") {
			d.editAddCardInDock(sess, sel.Dock)
			return
		}
		if sel.Kind == "card" && (sel.Band == "header" || sel.Band == "footer") {
			if d.editApply(sess, "card.add", map[string]any{"view": plan.ViewPath, "band": sel.Band, "type": "tile"}, tr("board_toast_card_added")) {
				nextSel := dashdoc.Selection{Kind: "card", View: plan.ViewPath, Band: sel.Band, Section: 0}
				cards := boardCardListForSelection(sess.Doc(), nextSel)
				nextSel.Index = max(0, len(cards)-1)
				nextSel.ID = cardIDAtSelection(sess.Doc(), nextSel)
				sess.Select(nextSel)
				d.scrollToSelection(sess, plan)
			}
			return
		}
		sec := 0
		if sel.Kind == "card" || sel.Kind == "section" {
			sec = sel.Section
		}
		d.editAddCardInSection(sess, plan, plan.ViewPath, sec)
	case "add_section":
		if d.editApply(sess, "section.add", map[string]any{"view": plan.ViewPath}, tr("board_toast_sec_added")) {
			if v, ok := sess.Doc().View(plan.ViewPath); ok && len(v.Sections()) > 0 {
				last := v.Sections()[len(v.Sections())-1]
				sess.Select(dashdoc.Selection{Kind: "section", ID: last.ID(), View: plan.ViewPath, Section: last.Index})
			}
			d.scrollToSelection(sess, plan)
		}
	case "next_view":
		views := sess.Doc().Views()
		if len(views) > 1 {
			nextIdx := 0
			for i, v := range views {
				if v.Path() == plan.ViewPath {
					nextIdx = (i + 1) % len(views)
					break
				}
			}
			nv := views[nextIdx]
			boards.Get().SetActive(sess.Doc().Path(), nv.Path())
			sess.Select(dashdoc.Selection{})
			d.mu.Lock()
			d.dashScroll = 0
			d.mu.Unlock()
			setBoardEditToast(fmt.Sprintf(tr("board_toast_view"), nv.Title()), 2*time.Second)
			boards.Get().Changed.Emit(struct{}{})
		}
	case "undo":
		if sess.Undo() {
			sess.Select(dashdoc.Selection{})
			setBoardEditToast(tr("board_toast_undone"), 1500*time.Millisecond)
			boards.Get().Changed.Emit(struct{}{})
		}
	case "redo":
		if sess.Redo() {
			sess.Select(dashdoc.Selection{})
			setBoardEditToast(tr("board_toast_redone"), 1500*time.Millisecond)
			boards.Get().Changed.Emit(struct{}{})
		}
	case "discard":
		now := time.Now()
		boardEditUI.mu.Lock()
		armed := !sess.Changed() || now.Sub(boardEditUI.discardArmedAt) < 4*time.Second
		if armed {
			boardEditUI.discardArmedAt = time.Time{}
			boardEditUI.toast = ""
		} else {
			boardEditUI.discardArmedAt = now
			boardEditUI.toast = tr("board_toast_discard_arm")
			boardEditUI.toastUntil = now.Add(4 * time.Second)
		}
		boardEditUI.mu.Unlock()
		if armed {
			if err := boards.Get().DiscardEdit(); err != nil {
				slog.Warn("boards: discard refused", "err", err)
			}
		} else {
			boards.Get().Changed.Emit(struct{}{})
		}
	case "done":
		safe.Go("boards finish edit", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := boards.Get().FinishEdit(ctx); err != nil {
				slog.Warn("boards: finish edit failed", "err", err)
				setBoardEditToast(err.Error(), 4*time.Second)
			}
			d.wake()
		})
	}
}

func (d *Display) handleSelectedToolbarAction(sess *dashdoc.EditorSession, plan *boardPlan, sel dashdoc.Selection, actionID string) {
	switch actionID {
	case "move_prev", "move_next":
		delta := -1
		if actionID == "move_next" {
			delta = 1
		}
		base := cardOpBase(sel)
		base["delta"] = delta
		if d.editApply(sess, "card.move", base, "") {
			nextSel := sel
			nextSel.Index = clampMovedCardIndex(sess.Doc(), sel, sel.Index+delta)
			nextSel.ID = cardIDAtSelection(sess.Doc(), nextSel)
			sess.Select(nextSel)
		}
	case "duplicate":
		base := cardOpBase(sel)
		if d.editApply(sess, "card.duplicate", base, tr("board_toast_card_dup")) {
			nextSel := sel
			nextSel.Index = clampMovedCardIndex(sess.Doc(), sel, sel.Index+1)
			nextSel.ID = cardIDAtSelection(sess.Doc(), nextSel)
			sess.Select(nextSel)
		}
	case "remove":
		base := cardOpBase(sel)
		if d.editApply(sess, "card.remove", base, tr("board_toast_card_removed")) {
			sess.Select(dashdoc.Selection{})
		}
	case "dock_add":
		d.editAddCardInDock(sess, sel.Dock)
	case "dock_edge":
		docks := sess.Doc().Docks()
		if sel.Dock >= 0 && sel.Dock < len(docks) {
			nextEdge := map[string]string{"bottom": "top", "top": "left", "left": "right", "right": "bottom"}[docks[sel.Dock].Edge()]
			if nextEdge == "" {
				nextEdge = "bottom"
			}
			d.editApply(sess, "dock.set", map[string]any{"dock": sel.Dock, "field": "edge", "value": nextEdge}, fmt.Sprintf(tr("board_toast_dock_moved"), nextEdge))
		}
	case "dock_style":
		docks := sess.Doc().Docks()
		if sel.Dock >= 0 && sel.Dock < len(docks) {
			nextStyle := "flat"
			if docks[sel.Dock].Style() == "flat" {
				nextStyle = "floating"
			}
			d.editApply(sess, "dock.set", map[string]any{"dock": sel.Dock, "field": "style", "value": nextStyle}, fmt.Sprintf(tr("board_toast_dock_style"), nextStyle))
		}
	case "dock_remove":
		if d.editApply(sess, "dock.remove", map[string]any{"dock": sel.Dock}, tr("board_toast_dock_removed")) {
			sess.Select(dashdoc.Selection{})
		}
	case "sec_add":
		d.editAddCardInSection(sess, plan, sel.View, sel.Section)
	case "sec_dup":
		d.editApply(sess, "section.duplicate", map[string]any{"view": sel.View, "section": sel.Section}, tr("board_toast_sec_dup"))
	case "sec_remove":
		if d.editApply(sess, "section.remove", map[string]any{"view": sel.View, "section": sel.Section}, tr("board_toast_sec_removed")) {
			sess.Select(dashdoc.Selection{})
		}
	}
}

func cardOpBase(sel dashdoc.Selection) map[string]any {
	if sel.Band == "dock" {
		return map[string]any{"dock": sel.Dock, "index": sel.Index}
	}
	return map[string]any{"view": sel.View, "section": sel.Section, "band": sel.Band, "index": sel.Index}
}

func findSelectedCardRect(plan *boardPlan, sel dashdoc.Selection, scroll int) (image.Rectangle, bool, bool) {
	for _, c := range plan.Report.Cards {
		match := false
		if sel.Band == "dock" {
			match = c.InDock && c.Dock == sel.Dock && c.Index == sel.Index
		} else {
			match = !c.InDock && c.View == sel.View && c.Band == sel.Band && c.Section == sel.Section && c.Index == sel.Index
		}
		if match {
			y := c.Rect.Y
			if !c.InDock {
				y -= scroll
			}
			return image.Rect(c.Rect.X, y, c.Rect.X+c.Rect.W, y+c.Rect.H), c.InDock, true
		}
	}
	return image.Rectangle{}, false, false
}

func boardCardListForSelection(doc *dashdoc.Doc, sel dashdoc.Selection) []map[string]any {
	if doc == nil {
		return nil
	}
	if sel.Band == "dock" {
		docks := doc.Docks()
		if sel.Dock >= 0 && sel.Dock < len(docks) {
			return docks[sel.Dock].Cards()
		}
		return nil
	}
	v, ok := doc.View(sel.View)
	if !ok {
		return nil
	}
	switch sel.Band {
	case "header":
		return v.Header()
	case "footer":
		return v.Footer()
	default:
		secs := v.Sections()
		if sel.Section >= 0 && sel.Section < len(secs) {
			return secs[sel.Section].Cards()
		}
	}
	return nil
}

func clampMovedCardIndex(doc *dashdoc.Doc, sel dashdoc.Selection, want int) int {
	cards := boardCardListForSelection(doc, sel)
	if len(cards) == 0 {
		return 0
	}
	return min(max(want, 0), len(cards)-1)
}

func cardIDAtSelection(doc *dashdoc.Doc, sel dashdoc.Selection) string {
	cards := boardCardListForSelection(doc, sel)
	var cm map[string]any
	if sel.Index >= 0 && sel.Index < len(cards) {
		cm = cards[sel.Index]
	}
	if sel.Band == "dock" {
		docks := doc.Docks()
		if sel.Dock >= 0 && sel.Dock < len(docks) {
			return dashdoc.CardID(docks[sel.Dock].ID(), sel.Index, cm)
		}
		return ""
	}
	prefix := sel.View
	if sel.Band != "" {
		prefix += "/" + sel.Band
	} else if sel.Section >= 0 {
		prefix += "/s" + strconv.Itoa(sel.Section)
	}
	return dashdoc.CardID(prefix, sel.Index, cm)
}

// boardEditHold preserves compatibility with existing callers/tests (treated as still hold).
func (d *Display) boardEditHold(x, y int) bool {
	return d.boardEditHoldMoved(x, y, false)
}

// boardEditHoldMoved handles finger Hold in edit mode:
// - Always records pressStart & pressScroll so slow presses (>450ms) and small-wander presses rescue cleanly into boardEditTap on Release.
// - A still hold (!moved) on ANY card selects it immediately and starts a drag-and-drop!
// - A moving hold on the already-selected card also drags it; moving elsewhere scrolls normally.
func (d *Display) boardEditHoldMoved(x, y int, moved bool) bool {
	sess, plan := d.boardEditing()
	if sess == nil || plan == nil {
		return false
	}
	d.mu.Lock()
	scroll := d.dashScroll
	d.dashDrag.at = image.Pt(x, y)
	d.dashDrag.startScroll = scroll
	d.dashDrag.down = true
	d.mu.Unlock()

	pt := image.Pt(x, y)
	var dragCandidate *dashdoc.CardRect
	newlySelected := false
	// Never select/drag a card when pressing on the floating bottom bar or the active selection capsule
	// so slow or slightly wandering presses on toolbar buttons always rescue cleanly to boardEditTap.
	m := newBoardMetrics(plan.Area, plan.Theme)
	dockBar, _ := editBarLayout(plan, m)
	sel := sess.Selection()
	onToolbar := false
	if tb, ok := selectedToolbarLayout(plan, sel, scroll, m); ok && pt.In(tb.capsule) {
		onToolbar = true
	}
	if !pt.In(dockBar) && !onToolbar {
		for i := range plan.Report.Cards {
			c := plan.Report.Cards[i]
			var cr image.Rectangle
			if c.InDock {
				cr = image.Rect(c.Rect.X, c.Rect.Y, c.Rect.X+c.Rect.W, c.Rect.Y+c.Rect.H)
			} else {
				if !pt.In(plan.ContentRect) {
					continue
				}
				cr = image.Rect(c.Rect.X, c.Rect.Y-scroll, c.Rect.X+c.Rect.W, c.Rect.Y+c.Rect.H-scroll).Intersect(plan.ContentRect)
			}
			if !pt.In(cr) {
				continue
			}
			isSel := sel.Kind == "card" && ((c.InDock && sel.Band == "dock" && sel.Dock == c.Dock && sel.Index == c.Index) ||
				(!c.InDock && sel.Band != "dock" && sel.View == c.View && sel.Band == c.Band && sel.Section == c.Section && sel.Index == c.Index))
			if !moved || isSel {
				cp := c
				dragCandidate = &cp
				if !isSel {
					band := c.Band
					if c.InDock {
						band = "dock"
					}
					sess.Select(dashdoc.Selection{Kind: "card", ID: c.ID, View: c.View, Band: band, Section: c.Section, Dock: c.Dock, Index: c.Index})
					newlySelected = true
					boards.Get().Changed.Emit(struct{}{})
					d.wake()
				}
				break
			}
		}
	}

	boardEditUI.mu.Lock()
	boardEditUI.pressActive = true
	boardEditUI.pressStart = pt
	boardEditUI.pressScroll = scroll
	boardEditUI.pressSelected = newlySelected
	boardEditUI.dragCard = dragCandidate
	boardEditUI.dragPt = pt
	boardEditUI.dragMoved = false
	boardEditUI.mu.Unlock()
	return dragCandidate != nil
}

// boardEditMove tracks live card dragging (suppressing page scroll while dragging a card).
func (d *Display) boardEditMove(x, y int) bool {
	boardEditUI.mu.Lock()
	if boardEditUI.dragCard == nil {
		boardEditUI.mu.Unlock()
		return false
	}
	boardEditUI.dragPt = image.Pt(x, y)
	thresh := 24
	if d.r != nil {
		thresh = max(24, d.r.s(28))
	}
	startedDrag := false
	if !boardEditUI.dragMoved && (abs(x-boardEditUI.pressStart.X) > thresh || abs(y-boardEditUI.pressStart.Y) > thresh) {
		boardEditUI.dragMoved = true
		startedDrag = true
	}
	boardEditUI.mu.Unlock()
	if startedDrag {
		markBoardDragLift()
		boardSoundDragPick()
	}
	d.wake()
	return true
}

type boardDropTarget struct {
	rect      image.Rectangle
	toDock    int
	inDock    bool
	toView    string
	toBand    string
	toSection int
	toIndex   int // -1 means append
}

func findBoardDropTarget(plan *boardPlan, src *dashdoc.CardRect, x, y, scroll int) (boardDropTarget, bool) {
	pt := image.Pt(x, y)
	// Dropping back inside the source card itself cancels the drag cleanly instead of falling through
	// to its enclosing section or dock and accidentally reordering it.
	if src != nil {
		var srcR image.Rectangle
		if src.InDock {
			srcR = image.Rect(src.Rect.X, src.Rect.Y, src.Rect.X+src.Rect.W, src.Rect.Y+src.Rect.H)
		} else {
			srcR = image.Rect(src.Rect.X, src.Rect.Y-scroll, src.Rect.X+src.Rect.W, src.Rect.Y+src.Rect.H-scroll).Intersect(plan.ContentRect)
		}
		if pt.In(srcR) {
			return boardDropTarget{}, false
		}
	}
	// 1. Cards in docks or visible ContentRect.
	for _, dst := range plan.Report.Cards {
		if src != nil && dst.InDock == src.InDock && dst.Dock == src.Dock && dst.View == src.View && dst.Band == src.Band && dst.Section == src.Section && dst.Index == src.Index {
			continue
		}
		var cr image.Rectangle
		if dst.InDock {
			cr = image.Rect(dst.Rect.X, dst.Rect.Y, dst.Rect.X+dst.Rect.W, dst.Rect.Y+dst.Rect.H)
		} else {
			if !pt.In(plan.ContentRect) {
				continue
			}
			cr = image.Rect(dst.Rect.X, dst.Rect.Y-scroll, dst.Rect.X+dst.Rect.W, dst.Rect.Y+dst.Rect.H-scroll).Intersect(plan.ContentRect)
		}
		if pt.In(cr) {
			return boardDropTarget{
				rect:      cr,
				toDock:    dst.Dock,
				inDock:    dst.InDock,
				toView:    dst.View,
				toBand:    dst.Band,
				toSection: dst.Section,
				toIndex:   dst.Index,
			}, true
		}
	}
	// 2. Pinned dock backgrounds (append to dock, including empty docks!).
	for _, dk := range plan.Report.Docks {
		dr := image.Rect(dk.Rect.X, dk.Rect.Y, dk.Rect.X+dk.Rect.W, dk.Rect.Y+dk.Rect.H)
		if pt.In(dr) {
			return boardDropTarget{rect: dr, toDock: dk.Index, inDock: true, toIndex: -1}, true
		}
	}
	// 3. Scrollable add-card slots & section containers (append to section!).
	if pt.In(plan.ContentRect) {
		for _, sl := range plan.Report.AddSlots {
			if sl.InDock || sl.Kind != "add_card" {
				continue
			}
			sr := image.Rect(sl.Rect.X, sl.Rect.Y-scroll, sl.Rect.X+sl.Rect.W, sl.Rect.Y+sl.Rect.H-scroll).Intersect(plan.ContentRect)
			if pt.In(sr) {
				return boardDropTarget{rect: sr, toView: sl.View, toBand: sl.Band, toSection: sl.Section, toIndex: -1}, true
			}
		}
		for _, sec := range plan.Report.Sections {
			sr := image.Rect(sec.Rect.X, sec.Rect.Y-scroll, sec.Rect.X+sec.Rect.W, sec.Rect.Y+sec.Rect.H-scroll).Intersect(plan.ContentRect)
			if pt.In(sr) {
				return boardDropTarget{rect: sr, toView: sec.View, toSection: sec.Index, toIndex: -1}, true
			}
		}
	}
	return boardDropTarget{}, false
}

func (d *Display) boardEditRelease(x, y int) bool {
	boardEditUI.mu.Lock()
	active := boardEditUI.pressActive
	start := boardEditUI.pressStart
	startScroll := boardEditUI.pressScroll
	justSelected := boardEditUI.pressSelected
	src := boardEditUI.dragCard
	movedDrag := boardEditUI.dragMoved
	boardEditUI.pressActive = false
	boardEditUI.pressSelected = false
	boardEditUI.dragCard = nil
	boardEditUI.dragMoved = false
	boardEditUI.mu.Unlock()

	if !active && src == nil {
		return false
	}
	sess, plan := d.boardEditing()
	if sess == nil || plan == nil {
		return false
	}
	d.mu.Lock()
	scroll := d.dashScroll
	d.mu.Unlock()

	// Rescue slow presses (>450ms) and small-wander presses (<= tapWander) as taps on pressStart.
	wander := 24
	if d.r != nil {
		wander = max(24, d.r.s(28))
	}

	// If dragging a card and finger moved past drag threshold -> execute drop!
	if src != nil && (movedDrag || abs(x-start.X) > wander || abs(y-start.Y) > wander) {
		if tgt, ok := findBoardDropTarget(plan, src, x, y, scroll); ok {
			params := map[string]any{
				"view":    src.View,
				"section": src.Section,
				"band":    src.Band,
				"index":   src.Index,
			}
			if src.InDock {
				delete(params, "view")
				delete(params, "section")
				delete(params, "band")
				params["dock"] = src.Dock
			}
			if tgt.inDock {
				params["to_dock"] = tgt.toDock
			} else {
				params["to_view"] = tgt.toView
				params["to_section"] = tgt.toSection
				params["to_band"] = tgt.toBand
			}
			if tgt.toIndex >= 0 {
				params["to_index"] = tgt.toIndex
			}
			if d.editApply(sess, "card.place", params, tr("board_toast_card_moved")) {
				boardSoundDragDrop()
				if !tgt.rect.Empty() {
					triggerBoardPulse(tgt.rect, float64(scaleBoardPx(16, plan.Area, plan.Theme.UIScale)), plan.Theme.Accent, boardDropPulseDur)
				}
				nextSel := dashdoc.Selection{
					Kind:    "card",
					View:    tgt.toView,
					Band:    tgt.toBand,
					Section: tgt.toSection,
					Dock:    tgt.toDock,
					Index:   tgt.toIndex,
				}
				if tgt.inDock {
					nextSel.Band = "dock"
				}
				if nextSel.Index < 0 {
					nextSel.Index = len(boardCardListForSelection(sess.Doc(), nextSel)) - 1
				}
				nextSel.Index = clampMovedCardIndex(sess.Doc(), nextSel, nextSel.Index)
				nextSel.ID = cardIDAtSelection(sess.Doc(), nextSel)
				sess.Select(nextSel)
			}
		}
		d.wake()
		return true
	}

	// If this press just selected a card on Hold, do not replay boardEditTap on Release: on tall
	// cards the newly-appeared floating toolbar could sit under the finger and trigger Remove/Copy.
	if justSelected {
		return true
	}

	if abs(x-start.X) <= wander && abs(y-start.Y) <= wander {
		d.mu.Lock()
		d.dashScroll = startScroll
		d.mu.Unlock()
		return d.boardEditTap(start.X, start.Y)
	}
	return false
}

// boardShowEntityInfoToast displays a non-destructive status toast for entities whose default tap
// is more-info without a dedicated modal sheet (e.g., covers and locks).
func (d *Display) boardShowEntityInfoToast(entity, name string) {
	if entity == "" {
		return
	}
	states := boards.Get().EntitiesStore().Snapshot()
	if name == "" {
		name = boardEntityName(nil, entity, states)
	}
	st := boardEntityStateText(entity, states)
	msg := name
	if st != "" {
		msg += " · " + st
	}
	setBoardEditToast(msg, 2500*time.Millisecond)
	d.wake()
}

// handleBoardDeepLink routes techo5:// links through boards.ExecuteLink (which invokes the wired screen hooks).
func (d *Display) handleBoardDeepLink(raw string) bool {
	if !strings.HasPrefix(raw, "techo5:") {
		return false
	}
	return boards.Get().ExecuteLink(raw) == nil
}
