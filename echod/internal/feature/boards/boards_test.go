//go:build !dot

package boards

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

func TestStoreAtomicCoalescedWritesAndCorruptSkip(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "broken.dashboard.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	st := NewStore(dir)
	if len(st.List()) != 0 {
		t.Fatalf("expected 0 valid dashboards, got %d", len(st.List()))
	}

	doc, err := dashdoc.Blank("Kitchen", "kitchen", 1280, 800)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(doc, "", false); err != nil {
		t.Fatal(err)
	}
	// Multiple rapid edits coalesce into one flush when Flush() is invoked.
	cur := doc
	for _, title := range []string{"Kitchen 1", "Kitchen 2", "Kitchen 3"} {
		next, err := dashdoc.ApplyOp(cur, "dashboard.set", map[string]any{"field": "title", "value": title})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Put(next, cur.Rev(), false); err != nil {
			t.Fatal(err)
		}
		cur = next
	}
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	if st.WriteCount() != 1 {
		t.Fatalf("expected 1 coalesced write, got %d", st.WriteCount())
	}

	// Stale rev must be rejected.
	if err := st.Put(doc, "000000000000", true); !errors.Is(err, ErrStaleRev) {
		t.Fatalf("expected ErrStaleRev, got %v", err)
	}
	// Empty baseRev on an existing ID must also be refused so creates cannot silently overwrite.
	if err := st.Put(doc, "", true); err == nil {
		t.Fatal("expected error for empty baseRev on existing id, got nil")
	}
	// Reload from disk.
	st2 := NewStore(dir)
	got, ok := st2.Get("kitchen")
	if !ok || got.Title() != "Kitchen 3" || got.Rev() != cur.Rev() {
		t.Fatalf("reloaded doc mismatch: ok=%v got=%v", ok, got)
	}
}

func TestEntityStoreColdStartSeedAndUnreachableTiming(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	es := NewEntityStore(dir)
	es.tmpPath = filepath.Join(dir, "tmp-cache.json")
	es.now = func() time.Time { return now }
	es.Update(hass.LiveEntity{ID: "light.kitchen", State: "on", Attrs: map[string]any{"brightness": 200}})
	es.Flush(map[string]bool{"light.kitchen": true}, true)

	// New store seeds cached state as unconfirmed, then confirmed update wins, and a second Seed never clobbers confirmed.
	es2 := NewEntityStore(dir)
	es2.tmpPath = filepath.Join(dir, "tmp-cache.json")
	es2.now = func() time.Time { return now }
	es2.Seed()
	rec, ok := es2.Get("light.kitchen")
	if !ok || rec.State != "on" || rec.Confirmed {
		t.Fatalf("seeded record = %+v, want state=on confirmed=false", rec)
	}
	es2.Update(hass.LiveEntity{ID: "light.kitchen", State: "off"})
	es2.Seed()
	rec, _ = es2.Get("light.kitchen")
	if rec.State != "off" || !rec.Confirmed {
		t.Fatalf("Seed clobbered confirmed state: %+v", rec)
	}

	// 5s grace before unreachable pill; immediate on tap failure.
	es2.SetConnected(true)
	if es2.Unreachable() {
		t.Fatal("should be reachable when connected")
	}
	es2.SetConnected(false)
	now = now.Add(4 * time.Second)
	if es2.Unreachable() {
		t.Fatal("should stay within 5s grace")
	}
	now = now.Add(2 * time.Second)
	if !es2.Unreachable() {
		t.Fatal("should be unreachable after 5s grace")
	}
	es2.SetConnected(true)
	es2.RecordTapFailure()
	if !es2.Unreachable() {
		t.Fatal("tap failure must mark unreachable immediately")
	}
	// Receiving a live state update or ClearTapFailure must immediately recover reachability.
	es2.Update(hass.LiveEntity{ID: "light.kitchen", State: "on"})
	if es2.Unreachable() {
		t.Fatal("live state update must clear prior tap failure")
	}
	es2.RecordTapFailure()
	if !es2.ClearTapFailure() || es2.Unreachable() {
		t.Fatal("ClearTapFailure must restore reachable state")
	}
}

func TestParseLinkAndCommands(t *testing.T) {
	dl, err := ParseLink("techo5://dashboard/Kitchen-Main/Lights")
	if err != nil || dl.Kind != "dashboard" || dl.Args[0] != "Kitchen-Main" || dl.Args[1] != "Lights" {
		t.Fatalf("ParseLink = %+v err=%v", dl, err)
	}
	if _, err := ParseLink("techo5://dashboard/a?foo=1"); err == nil {
		t.Fatal("expected query string rejection")
	}
	if _, err := ParseLink("techo5://settings"); err == nil {
		t.Fatal("expected settings route rejection")
	}

	f := NewFeature(t.TempDir())
	ctx := context.Background()
	res, err := f.Execute(ctx, "dashboardCreate", map[string]any{"title": "Office"})
	if err != nil {
		t.Fatalf("dashboardCreate: %v", err)
	}
	created := res.(map[string]any)
	rev := created["rev"].(string)

	// Stale rev edit refused.
	if _, err := f.Execute(ctx, "dashboardEdit", map[string]any{
		"id": "office", "rev": "deadbeef0000", "op": "view.add", "title": "Lights",
	}); !errors.Is(err, ErrStaleRev) {
		t.Fatalf("expected ErrStaleRev, got %v", err)
	}

	// Valid edit succeeds and advances rev.
	edRes, err := f.Execute(ctx, "dashboardEdit", map[string]any{
		"id": "office", "rev": rev, "op": "view.add", "title": "Lights",
	})
	if err != nil {
		t.Fatalf("dashboardEdit: %v", err)
	}
	if edRes.(map[string]any)["rev"].(string) == rev {
		t.Fatal("rev did not advance")
	}
}
