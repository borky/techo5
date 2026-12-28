package hass

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestEntityWatchMakeBeforeBreakAndNoOp(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var mu sync.Mutex
	var subCalls [][]string
	var unsubIDs []int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteJSON(map[string]any{"type": "auth_required"})
		var auth map[string]any
		if err := c.ReadJSON(&auth); err != nil {
			return
		}
		_ = c.WriteJSON(map[string]any{"type": "auth_ok"})

		for {
			var msg struct {
				ID           int      `json:"id"`
				Type         string   `json:"type"`
				EntityIDs    []string `json:"entity_ids"`
				Subscription int      `json:"subscription"`
			}
			if err := c.ReadJSON(&msg); err != nil {
				return
			}
			switch msg.Type {
			case "subscribe_entities":
				mu.Lock()
				subCalls = append(subCalls, append([]string(nil), msg.EntityIDs...))
				mu.Unlock()
				_ = c.WriteJSON(map[string]any{"id": msg.ID, "type": "result", "success": true, "result": nil})
				added := map[string]any{}
				for _, id := range msg.EntityIDs {
					added[id] = map[string]any{"s": "on", "a": map[string]any{"friendly_name": id}}
				}
				_ = c.WriteJSON(map[string]any{
					"id":   msg.ID,
					"type": "event",
					"event": map[string]any{
						"a": added,
					},
				})
			case "unsubscribe_events":
				mu.Lock()
				unsubIDs = append(unsubIDs, msg.Subscription)
				mu.Unlock()
				_ = c.WriteJSON(map[string]any{"id": msg.ID, "type": "result", "success": true, "result": nil})
			}
		}
	}))
	defer srv.Close()

	cl := newClient(srv.URL, "tok")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	live, err := cl.OpenLive(ctx)
	if err != nil {
		t.Fatalf("OpenLive: %v", err)
	}
	defer live.Close()

	var gotMu sync.Mutex
	got := map[string]string{}
	watch := NewEntityWatch(live, func(e LiveEntity) {
		gotMu.Lock()
		got[e.ID] = e.State
		gotMu.Unlock()
	}, nil)
	defer watch.Close()

	if err := watch.Set(ctx, []string{"light.b", "light.a", "light.a"}); err != nil {
		t.Fatalf("Set 1: %v", err)
	}
	// Identical set in different order must be a no-op.
	if err := watch.Set(ctx, []string{"light.a", "light.b"}); err != nil {
		t.Fatalf("Set 2 (no-op): %v", err)
	}
	// New set must subscribe first, then unsubscribe the old one.
	if err := watch.Set(ctx, []string{"light.c"}); err != nil {
		t.Fatalf("Set 3: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(subCalls) != 2 {
		t.Fatalf("subCalls = %d (%v), want 2", len(subCalls), subCalls)
	}
	if !slices.Equal(subCalls[0], []string{"light.a", "light.b"}) {
		t.Errorf("first set = %v", subCalls[0])
	}
	if !slices.Equal(subCalls[1], []string{"light.c"}) {
		t.Errorf("second set = %v", subCalls[1])
	}
	if len(unsubIDs) != 1 || unsubIDs[0] != 1 {
		t.Errorf("unsubIDs = %v, want [1]", unsubIDs)
	}

	gotMu.Lock()
	defer gotMu.Unlock()
	if got["light.a"] != "on" || got["light.c"] != "on" {
		t.Errorf("missing states: %v", got)
	}
	_ = json.Marshal
}

func TestEntityWatchRefusedSubscribeKeepsExistingAlive(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteJSON(map[string]any{"type": "auth_required"})
		var auth map[string]any
		if err := c.ReadJSON(&auth); err != nil {
			return
		}
		_ = c.WriteJSON(map[string]any{"type": "auth_ok"})

		var firstSubID int
		for {
			var msg struct {
				ID        int      `json:"id"`
				Type      string   `json:"type"`
				EntityIDs []string `json:"entity_ids"`
			}
			if err := c.ReadJSON(&msg); err != nil {
				return
			}
			if msg.Type == "subscribe_entities" {
				if firstSubID == 0 {
					firstSubID = msg.ID
					_ = c.WriteJSON(map[string]any{"id": msg.ID, "type": "result", "success": true, "result": nil})
					_ = c.WriteJSON(map[string]any{
						"id":   msg.ID,
						"type": "event",
						"event": map[string]any{
							"a": map[string]any{"light.a": map[string]any{"s": "off"}},
						},
					})
				} else {
					// Refuse second subscribe, then push a live update on the first subscription!
					_ = c.WriteJSON(map[string]any{
						"id":      msg.ID,
						"type":    "result",
						"success": false,
						"error":   map[string]any{"code": "invalid_format", "message": "bad entity"},
					})
					_ = c.WriteJSON(map[string]any{
						"id":   firstSubID,
						"type": "event",
						"event": map[string]any{
							"c": map[string]any{"light.a": map[string]any{"+": map[string]any{"s": "on"}}},
						},
					})
				}
			}
		}
	}))
	defer srv.Close()

	cl := newClient(srv.URL, "tok")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	live, err := cl.OpenLive(ctx)
	if err != nil {
		t.Fatalf("OpenLive: %v", err)
	}
	defer live.Close()

	updated := make(chan string, 4)
	watch := NewEntityWatch(live, func(e LiveEntity) {
		if e.ID == "light.a" {
			updated <- e.State
		}
	}, nil)
	defer watch.Close()

	if err := watch.Set(ctx, []string{"light.a"}); err != nil {
		t.Fatalf("Set 1: %v", err)
	}
	if st := <-updated; st != "off" {
		t.Fatalf("initial state = %q, want off", st)
	}
	if err := watch.Set(ctx, []string{"bad.entity"}); err == nil {
		t.Fatal("expected Set 2 to return subscribe error")
	}
	select {
	case st := <-updated:
		if st != "on" {
			t.Fatalf("state after refused Set = %q, want on", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("refused subscribe permanently froze existing live updates")
	}
}
