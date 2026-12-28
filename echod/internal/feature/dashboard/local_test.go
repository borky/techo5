//go:build !dot

package dashboard

import (
	"slices"
	"testing"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
)

func TestLocalBoardsPickerGroupingAndCollisionSuffix(t *testing.T) {
	b := boards.Get()
	prevDir := b.Store().SetDir(t.TempDir())
	t.Cleanup(func() { b.Store().SetDir(prevDir) })
	doc1, _ := dashdoc.Blank("Kitchen", "test-kitchen-local", 1280, 800)
	doc2, _ := dashdoc.Blank("Office", "test-office-local", 1280, 800)
	_ = b.Store().Put(doc1, "", false)
	_ = b.Store().Put(doc2, "", false)
	t.Cleanup(func() {
		_ = b.Store().Delete(doc1.ID(), "")
		_ = b.Store().Delete(doc2.ID(), "")
	})

	known := []config.DashboardChoice{
		{Label: "Kitchen", Path: "lovelace/kitchen"},
		{Label: "Energy (streamed only)", Path: "energy", Streamed: true},
	}
	all := allBoardChoices(known)
	labels := make([]string, len(all))
	for i, c := range all {
		labels[i] = c.Label
	}
	if !slices.Contains(labels, "Kitchen (local)") {
		t.Errorf("expected colliding local board to be suffixed, got %v", labels)
	}
	if !slices.Contains(labels, "Office") {
		t.Errorf("expected non-colliding local board Office, got %v", labels)
	}
	if boardGroupKey("local:test-kitchen-local/lights") == boardGroupKey("local:test-office-local/main") {
		t.Fatal("distinct local boards collapsed to same fitBoards group key")
	}
	if boardGroupKey("techo5://dashboard/test-kitchen-local/lights") != "local:test-kitchen-local" {
		t.Fatalf("unexpected group key: %q", boardGroupKey("techo5://dashboard/test-kitchen-local/lights"))
	}

	// drawnLocal resolves active local board without opening HA websocket.
	d, ok := drawnLocal("local:test-kitchen-local")
	if !ok || d.Local == nil || d.Local.Doc.ID() != "test-kitchen-local" {
		t.Fatalf("drawnLocal failed: ok=%v local=%+v", ok, d.Local)
	}
}
