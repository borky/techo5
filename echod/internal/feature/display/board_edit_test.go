//go:build !dot && !spot

package display

import (
	"image"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/feature/dashboard"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
)

func TestOnDeviceBoardEditorSelectAddUndoAndRevConflict(t *testing.T) {
	b := boards.Get()
	prevDir := b.Store().SetDir(t.TempDir())
	t.Cleanup(func() { b.Store().SetDir(prevDir) })
	doc, err := dashdoc.Blank("EditTest", "edittest-local", 960, 480)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Store().Put(doc, "", true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = b.DiscardEdit()
		_ = b.Store().Delete(doc.ID(), "")
	})

	sess, err := b.StartEdit(doc.ID())
	if err != nil {
		t.Fatalf("StartEdit: %v", err)
	}
	// Activate this local dashboard on dashboard.Get() so boardEditing() recognizes it as visible.
	_ = dashboard.Get()
	if err := b.ExecuteLink("techo5://dashboard/" + doc.Path()); err != nil {
		t.Fatalf("ExecuteLink: %v", err)
	}
	t.Cleanup(func() { dashboard.Get().Hide() })

	img := image.NewRGBA(image.Rect(0, 0, 960, 480))
	r := newRenderer(img)
	d := &Display{r: r}
	plan, _ := r.renderBoard(sess.Doc(), "main", img.Rect, boardRenderOpts{EditMode: true, Now: time.Now()})
	r.setBoardPlan(plan)

	// Tap card 0 to select it.
	if len(plan.Report.Cards) == 0 {
		t.Fatal("expected heading card in blank board")
	}
	c0 := plan.Report.Cards[0].Rect
	if !d.boardEditTap(c0.X+c0.W/2, c0.Y+c0.H/2) {
		t.Fatal("boardEditTap did not consume card tap")
	}
	if sess.Selection().Kind != "card" || sess.Selection().ID != plan.Report.Cards[0].ID {
		t.Fatalf("selection = %+v", sess.Selection())
	}

	// Tap "+ Add card" slot.
	var addCard dashdoc.Rect
	for _, sl := range plan.Report.AddSlots {
		if sl.Kind == "add_card" {
			addCard = sl.Rect
			break
		}
	}
	if addCard.W == 0 {
		t.Fatal("missing add_card slot")
	}
	if !d.boardEditTap(addCard.X+addCard.W/2, addCard.Y+addCard.H/2) {
		t.Fatal("boardEditTap did not consume add_card slot")
	}
	if len(sess.Doc().Views()[0].Sections()[0].Cards()) != 2 {
		t.Fatalf("card count = %d, want 2", len(sess.Doc().Views()[0].Sections()[0].Cards()))
	}

	// Simulate an external edit while on-device editor is open -> Done must refuse clobbering!
	ext, _ := dashdoc.ApplyOp(doc, "dashboard.set", map[string]any{"field": "title", "value": "Changed Elsewhere"})
	if err := b.Store().Put(ext, doc.Rev(), true); err != nil {
		t.Fatal(err)
	}
	if err := b.FinishEdit(t.Context()); err == nil {
		t.Fatal("expected FinishEdit conflict error when doc changed elsewhere")
	}
	got, _ := b.Store().Get(doc.ID())
	if got.Title() != "Changed Elsewhere" {
		t.Fatalf("FinishEdit clobbered external change: title=%q", got.Title())
	}

	// Opening another dashboard must stop boardEditTap from intercepting taps on that other dashboard.
	otherDoc, err := dashdoc.Blank("Other", "other-local", 960, 480)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Store().Put(otherDoc, "", true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Store().Delete(otherDoc.ID(), "") })
	if err := b.ExecuteLink("techo5://dashboard/" + otherDoc.Path()); err != nil {
		t.Fatal(err)
	}
	if d.boardEditTap(c0.X+c0.W/2, c0.Y+c0.H/2) {
		t.Fatal("boardEditTap must not intercept taps when another dashboard is displayed")
	}
}

func TestLoadSafeBoardImageRejectsUnsafePaths(t *testing.T) {
	if _, ok := loadSafeBoardImage("/etc/passwd"); ok {
		t.Fatal("loadSafeBoardImage must reject /etc/passwd")
	}
	if _, ok := loadSafeBoardImage("/dev/zero"); ok {
		t.Fatal("loadSafeBoardImage must reject /dev/zero")
	}
	if _, ok := loadSafeBoardImage("../../../etc/passwd"); ok {
		t.Fatal("loadSafeBoardImage must reject path traversal")
	}
	tmp := filepath.Join(t.TempDir(), "escape.png")
	_ = os.WriteFile(tmp, []byte("not an image"), 0o600)
	if _, ok := loadSafeBoardImage(tmp); ok {
		t.Fatal("loadSafeBoardImage must reject paths outside dashboards/images")
	}
}

func TestOnDeviceBoardEditorMoveUpdatesSelectionAndDragDoesNotScroll(t *testing.T) {
	b := boards.Get()
	prevDir := b.Store().SetDir(t.TempDir())
	t.Cleanup(func() { b.Store().SetDir(prevDir) })

	doc, err := dashdoc.FromMap(map[string]any{
		"schema": 1,
		"id":     "move-test",
		"path":   "move-test",
		"title":  "Move Test",
		"views": []any{
			map[string]any{
				"path":  "main",
				"title": "Main",
				"sections": []any{
					map[string]any{
						"cards": []any{
							map[string]any{"type": "button", "name": "B0"},
							map[string]any{"type": "button", "name": "B1"},
							map[string]any{"type": "button", "name": "B2"},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Store().Put(doc, "", true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = b.DiscardEdit()
		dashboard.Get().Hide()
		_ = b.Store().Delete(doc.ID(), "")
	})
	sess, err := b.StartEdit(doc.ID())
	if err != nil {
		t.Fatal(err)
	}
	_ = dashboard.Get()
	if err := b.ExecuteLink("techo5://dashboard/" + doc.Path()); err != nil {
		t.Fatal(err)
	}

	img := image.NewRGBA(image.Rect(0, 0, 960, 480))
	r := newRenderer(img)
	d := &Display{r: r, dashScroll: 200}
	plan, _ := r.renderBoard(sess.Doc(), "main", img.Rect, boardRenderOpts{EditMode: true, Now: time.Now()})
	r.setBoardPlan(plan)

	// Select B0 (index 0) and tap ">" (Move +1), then "Remove" via the shared floating selection capsule!
	c0 := plan.Report.Cards[0]
	sess.Select(dashdoc.Selection{Kind: "card", ID: c0.ID, View: c0.View, Section: c0.Section, Index: 0})
	m := newBoardMetrics(plan.Area, plan.Theme)
	tb, ok := selectedToolbarLayout(plan, sess.Selection(), 0, m)
	if !ok || len(tb.buttons) != 4 {
		t.Fatalf("selectedToolbarLayout = ok:%v len:%d", ok, len(tb.buttons))
	}

	// Tap Move +1 (button 1) via boardEditTap!
	mvBtn := tb.buttons[1].rect
	d.dashScroll = 0
	if !d.boardEditTap(mvBtn.Min.X+mvBtn.Dx()/2, mvBtn.Min.Y+mvBtn.Dy()/2) {
		t.Fatal("toolbar Move +1 not handled")
	}
	if gotIdx := sess.Selection().Index; gotIdx != 1 {
		t.Fatalf("selection index after Move +1 = %d, want 1", gotIdx)
	}
	// Tap Remove (button 3) using the updated selection -> must remove B0 (now at index 1), leaving B1 and B2!
	planMoved, _ := r.renderBoard(sess.Doc(), "main", img.Rect, boardRenderOpts{EditMode: true, OnDeviceEditBar: true, Selected: sess.Selection(), Now: time.Now()})
	r.setBoardPlan(planMoved)
	tb2, ok := selectedToolbarLayout(planMoved, sess.Selection(), 0, m)
	if !ok {
		t.Fatal("missing toolbar after move")
	}
	rmBtn := tb2.buttons[3].rect
	if !d.boardEditTap(rmBtn.Min.X+rmBtn.Dx()/2, rmBtn.Min.Y+rmBtn.Dy()/2) {
		t.Fatal("toolbar Remove not handled")
	}
	remaining := sess.Doc().Views()[0].Sections()[0].Cards()
	if len(remaining) != 2 || remaining[0]["name"] != "B1" || remaining[1]["name"] != "B2" {
		t.Fatalf("unexpected cards after Move+Remove: %+v", remaining)
	}

	// Verify slow press / small wander on bottom bar "+ Card" rescues into a real add-card tap!
	plan2, _ := r.renderBoard(sess.Doc(), "main", img.Rect, boardRenderOpts{EditMode: true, OnDeviceEditBar: true, Now: time.Now()})
	r.setBoardPlan(plan2)
	_, barBtns := editBarLayout(plan2, m)
	addCardBtn := barBtns[0].rect
	d.boardEditHoldMoved(addCardBtn.Min.X+addCardBtn.Dx()/2, addCardBtn.Min.Y+addCardBtn.Dy()/2, true)
	d.boardEditRelease(addCardBtn.Min.X+addCardBtn.Dx()/2+10, addCardBtn.Min.Y+addCardBtn.Dy()/2+8)
	if got := len(sess.Doc().Views()[0].Sections()[0].Cards()); got != 3 {
		t.Fatalf("slow/wandering press on Add card bar button: got %d cards, want 3", got)
	}

	// Add an empty bottom dock, tap it to select, drag a card into it, then select & remove the dock!
	if _, err := sess.ApplyOp("dock.add", map[string]any{"edge": "bottom", "style": "floating", "size": 56}, ""); err != nil {
		t.Fatal(err)
	}
	plan3, _ := r.renderBoard(sess.Doc(), "main", img.Rect, boardRenderOpts{EditMode: true, OnDeviceEditBar: true, Now: time.Now()})
	r.setBoardPlan(plan3)
	if len(plan3.Report.Docks) != 1 {
		t.Fatalf("expected 1 dock, got %d", len(plan3.Report.Docks))
	}
	dkR := plan3.Report.Docks[0].Rect
	// Tap empty dock center -> selects dock (never leaks through to hidden cards behind dock!).
	d.boardEditTap(dkR.X+dkR.W/2, dkR.Y+dkR.H/2)
	if sess.Selection().Kind != "dock" || sess.Selection().Dock != 0 {
		t.Fatalf("tapping empty dock selected %+v, want dock 0", sess.Selection())
	}
	// Tap Remove on dock floating capsule -> removes dock!
	tbDock, ok := selectedToolbarLayout(plan3, sess.Selection(), 0, m)
	if !ok {
		t.Fatal("missing floating toolbar for selected dock")
	}
	dkRm := tbDock.buttons[len(tbDock.buttons)-1].rect
	d.boardEditTap(dkRm.Min.X+dkRm.Dx()/2, dkRm.Min.Y+dkRm.Dy()/2)
	if len(sess.Doc().Docks()) != 0 {
		t.Fatalf("dock not removed: count=%d", len(sess.Doc().Docks()))
	}

	// Verify dragging a selected card does NOT scroll the page via drawnMove!
	plan4, _ := r.renderBoard(sess.Doc(), "main", img.Rect, boardRenderOpts{EditMode: true, OnDeviceEditBar: true, Now: time.Now()})
	r.setBoardPlan(plan4)
	r.setDash(nil, 1200)
	c := plan4.Report.Cards[0]
	sess.Select(dashdoc.Selection{Kind: "card", ID: c.ID, View: c.View, Section: c.Section, Index: 0})
	d.dashScroll = 0
	if !d.boardEditHold(c.Rect.X+c.Rect.W/2, c.Rect.Y+c.Rect.H/2) {
		t.Fatal("boardEditHold did not start drag")
	}
	d.dashScroll = 200
	d.drawnMove(c.Rect.X+c.Rect.W/2, c.Rect.Y+c.Rect.H/2+120)
	if d.dashScroll != 200 {
		t.Fatalf("drawnMove scrolled page during card drag: dashScroll=%d, want 200", d.dashScroll)
	}
	d.boardEditRelease(c.Rect.X+c.Rect.W/2, c.Rect.Y+c.Rect.H/2)

	// Verify wobble/drop inside source card cancels cleanly instead of appending to enclosing section!
	d.dashScroll = 0
	plan5, _ := r.renderBoard(sess.Doc(), "main", img.Rect, boardRenderOpts{EditMode: true, OnDeviceEditBar: true, Now: time.Now()})
	r.setBoardPlan(plan5)
	cFirst := plan5.Report.Cards[0]
	beforeOrder := len(sess.Doc().Views()[0].Sections()[0].Cards())
	firstName := sess.Doc().Views()[0].Sections()[0].Cards()[0]["name"]
	d.boardEditHoldMoved(cFirst.Rect.X+cFirst.Rect.W/2, cFirst.Rect.Y+cFirst.Rect.H/2, false)
	d.boardEditMove(cFirst.Rect.X+cFirst.Rect.W/2+18, cFirst.Rect.Y+cFirst.Rect.H/2+4)
	d.boardEditRelease(cFirst.Rect.X+cFirst.Rect.W/2+18, cFirst.Rect.Y+cFirst.Rect.H/2+4)
	afterCards := sess.Doc().Views()[0].Sections()[0].Cards()
	if len(afterCards) != beforeOrder || afterCards[0]["name"] != firstName {
		t.Fatalf("small wobble inside source card reordered cards: got %+v", afterCards)
	}

	// Verify slow press on floating selection capsule Remove hits Remove, NOT the card underneath!
	sess.Select(dashdoc.Selection{Kind: "card", ID: plan5.Report.Cards[1].ID, View: "main", Section: 0, Index: 1})
	tbRem, ok := selectedToolbarLayout(plan5, sess.Selection(), 0, m)
	if !ok {
		t.Fatal("expected toolbar for card 1")
	}
	rmR := tbRem.buttons[3].rect
	if d.boardEditHoldMoved(rmR.Min.X+rmR.Dx()/2, rmR.Min.Y+rmR.Dy()/2, false) {
		t.Fatalf("boardEditHoldMoved on floating toolbar must not start card drag underneath")
	}
	d.boardEditRelease(rmR.Min.X+rmR.Dx()/2+4, rmR.Min.Y+rmR.Dy()/2+4)
	if got := len(sess.Doc().Views()[0].Sections()[0].Cards()); got != beforeOrder-1 {
		t.Fatalf("slow press on floating toolbar Remove failed: got %d cards, want %d", got, beforeOrder-1)
	}
}
