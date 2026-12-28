//go:build !dot && !spot

package display

import (
	"context"
	"encoding/base64"
	"image"
	"sync"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
)

func TestPreviewHostRenderAndPixelBudget(t *testing.T) {
	doc, err := dashdoc.Blank("Preview Test", "preview-test", 1280, 800)
	if err != nil {
		t.Fatal(err)
	}
	darkTrue := true
	host := newPreviewHost()
	host.pixelCap = 500_000 // force ratio downscaling on large viewport
	res, err := host.Render(context.Background(), doc, boards.PreviewRequest{
		ID:     doc.ID(),
		View:   "main",
		Width:  1920,
		Height: 1080,
		Dark:   &darkTrue,
		Ratio:  1.0,
		Edit:   true,
	})
	if err != nil {
		t.Fatalf("PreviewHost.Render: %v", err)
	}
	if res.MIME != "image/jpeg" || res.Rev != doc.Rev() {
		t.Fatalf("unexpected meta: mime=%q rev=%q", res.MIME, res.Rev)
	}
	if raw, err := base64.StdEncoding.DecodeString(res.ImageBase64); err != nil || len(raw) < 1000 {
		t.Fatalf("bad image payload: len=%d err=%v", len(raw), err)
	}
	if res.Report.Width != 1920 || res.Report.Height != 1080 || len(res.Report.Cards) == 0 {
		t.Fatalf("unexpected report: %+v", res.Report)
	}
}

func TestPreviewHostConcurrentWithScreenRender(t *testing.T) {
	catalog := []dashdoc.CatalogEntity{
		{EntityID: "light.kitchen", Domain: "light", State: "on", FriendlyName: "Kitchen", Attributes: map[string]any{"brightness": 200.0}},
		{EntityID: "climate.living", Domain: "climate", State: "heat", FriendlyName: "Living", Attributes: map[string]any{"temperature": 22.0, "current_temperature": 20.0}},
		{EntityID: "cover.blinds", Domain: "cover", State: "open", FriendlyName: "Blinds", Attributes: map[string]any{"current_position": 60.0}},
	}
	doc, err := dashdoc.FillTemplate(dashdoc.BuiltinTemplates()[1], catalog, dashdoc.FillOptions{Title: "Concurrent", Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	host := newPreviewHost()
	screenImg := image.NewRGBA(image.Rect(0, 0, 960, 480))
	rScreen := newRenderer(screenImg)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 12; i++ {
			if _, err := host.Render(context.Background(), doc, boards.PreviewRequest{
				ID: doc.ID(), View: "overview", Width: 960, Height: 480, Edit: true, Ratio: 1.0,
			}); err != nil {
				t.Errorf("PreviewHost.Render(%d): %v", i, err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 12; i++ {
			rScreen.renderBoard(doc, "overview", screenImg.Rect, boardRenderOpts{
				Now:    time.Now(),
				States: boards.Get().EntitiesStore().Snapshot(),
			})
		}
	}()
	wg.Wait()
}

func TestPreviewHostScrollExposesBelowFoldCards(t *testing.T) {
	cards := make([]any, 0, 12)
	for i := 0; i < 12; i++ {
		cards = append(cards, map[string]any{"type": "tile", "entity": "light.kitchen", "name": "Light"})
	}
	doc, err := dashdoc.FromMap(map[string]any{
		"schema": 1,
		"id":     "tall-preview",
		"path":   "tall-preview",
		"title":  "Tall",
		"views": []any{
			map[string]any{
				"path":     "main",
				"title":    "Main",
				"sections": []any{map[string]any{"cards": cards}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	host := newPreviewHost()
	r0, err := host.Render(context.Background(), doc, boards.PreviewRequest{
		ID: doc.ID(), View: "main", Width: 960, Height: 480, Edit: true, Scroll: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if r0.MaxScroll <= 0 {
		t.Fatalf("expected tall board MaxScroll > 0, got %d", r0.MaxScroll)
	}
	rBot, err := host.Render(context.Background(), doc, boards.PreviewRequest{
		ID: doc.ID(), View: "main", Width: 960, Height: 480, Edit: true, Scroll: r0.MaxScroll,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rBot.Scroll != r0.MaxScroll {
		t.Fatalf("rBot.Scroll = %d, want %d", rBot.Scroll, r0.MaxScroll)
	}
	foundBottomSlot := false
	for _, sl := range rBot.Report.AddSlots {
		if sl.Kind == "add_card" && sl.Rect.Y >= 0 && sl.Rect.Y+sl.Rect.H <= 480 {
			foundBottomSlot = true
		}
	}
	if !foundBottomSlot {
		t.Fatalf("scrolled preview did not bring add_card slot into viewport: %+v", rBot.Report.AddSlots)
	}
}

func TestPreviewHostPerClientNoLivelock(t *testing.T) {
	doc, err := dashdoc.FromMap(map[string]any{
		"schema": 1,
		"id":     "multi-tab",
		"path":   "multi-tab",
		"title":  "Multi",
		"views":  []any{map[string]any{"path": "main", "title": "Main", "sections": []any{map[string]any{"cards": []any{map[string]any{"type": "clock"}}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	host := newPreviewHost()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, cid := range []string{"tab-a", "tab-b"} {
		cid := cid
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := host.Render(context.Background(), doc, boards.PreviewRequest{
				ID: doc.ID(), View: "main", Width: 640, Height: 400, Edit: true, ClientID: cid,
			})
			if err != nil {
				errs <- err
				return
			}
			if res.ImageBase64 == "" {
				errs <- context.DeadlineExceeded
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent distinct clients superseded each other: %v", err)
	}
}
