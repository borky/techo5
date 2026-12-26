package hass

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// When Home Assistant answers /api/states with a 500, which one entity it cannot put into JSON causes for
// the whole list, the weather sources and Music Assistant's player are still found through a template
// over the websocket that reads only their domain and the attributes the device uses (#985).
func TestEntitiesWhenTheStatesListFails(t *testing.T) {
	render := `[{"entity_id":"weather.forecast_home","attributes":{"friendly_name":"Forecast Home"}},` +
		`{"entity_id":"weather.dwd_berlin","attributes":{"friendly_name":"DWD Berlin"}}]`
	f := newFakeAdminHA(t, nil, render)
	defer f.Close()
	c := newClient(f.URL, "user")

	list, err := c.Entities("weather")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[1].ID != "weather.dwd_berlin" || list[1].Name != "DWD Berlin" {
		t.Errorf("listed %+v", list)
	}
	if !strings.Contains(f.template, "states.weather") || !strings.Contains(f.template, `"friendly_name"`) {
		t.Errorf("template %q", f.template)
	}
	if f.times("GET /api/states") != 1 || f.times("ws render_template") != 1 {
		t.Errorf("states %d, rendered %d", f.times("GET /api/states"), f.times("ws render_template"))
	}
}

func TestMusicAssistantForWhenTheStatesListFails(t *testing.T) {
	render := `[{"entity_id":"media_player.office_ma","attributes":{"app_id":"music_assistant",` +
		`"active_queue":"media_player.office","friendly_name":"Office","mass_player_type":"player"}}]`
	f := newFakeAdminHA(t, nil, render)
	defer f.Close()
	c := newClient(f.URL, "user")

	got, err := c.MusicAssistantFor("media_player.office", "Office", "")
	if err != nil {
		t.Fatal(err)
	}
	if got != "media_player.office_ma" {
		t.Errorf("found %q", got)
	}
	for _, a := range []string{"app_id", "active_queue", "mass_player_type"} {
		if !strings.Contains(f.template, `"`+a+`"`) {
			t.Errorf("template has no %s: %q", a, f.template)
		}
	}
}

// A domain that is not a plain name is never put into a template.
func TestDomainTemplateTakesOnlyPlainDomains(t *testing.T) {
	f := newFakeAdminHA(t, nil, "[]")
	defer f.Close()
	c := newClient(f.URL, "user")
	if _, err := c.Entities("weather %}{{ x"); err == nil {
		t.Error("an odd domain was rendered")
	}
	if f.times("ws render_template") != 0 {
		t.Error("rendered a template for an odd domain")
	}
}

func newFakeLargeStatesHA(t *testing.T, statesBody, render string) (*httptest.Server, *int, *int) {
	t.Helper()
	var statesHits, wsHits int
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/websocket" {
			c, err := up.Upgrade(w, r, nil)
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
				var cmd map[string]any
				if err := c.ReadJSON(&cmd); err != nil {
					return
				}
				if cmd["type"] == "render_template" {
					wsHits++
					_ = c.WriteJSON(map[string]any{"id": cmd["id"], "type": "result", "success": true, "result": nil})
					_ = c.WriteJSON(map[string]any{"id": cmd["id"], "type": "event",
						"event": map[string]any{"result": render, "listeners": map[string]any{"all": true}}})
				}
			}
		}
		if r.Method == "GET" && r.URL.Path == "/api/states" {
			statesHits++
			_, _ = w.Write([]byte(statesBody))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &statesHits, &wsHits
}

// A /api/states reply larger than maxReplyBytes is reported as ErrReplyTooLarge rather than silently
// truncated, and DomainStates / Entities fall back to the websocket template.
func TestDomainStatesFallsBackWhenStatesReplyExceedsLimit(t *testing.T) {
	saved := maxReplyBytes
	maxReplyBytes = 128
	t.Cleanup(func() { maxReplyBytes = saved })

	big := `[{"entity_id":"sensor.pad","state":"` + strings.Repeat("x", 256) + `"}]`
	render := `[{"entity_id":"media_player.den","state":"playing","attributes":{"friendly_name":"Den","mass_player_type":null,"supported_features":524288,"volume_level":0.4,"group_members":["media_player.den"]}}]`
	srv, statesHits, wsHits := newFakeLargeStatesHA(t, big, render)
	c := newClient(srv.URL, "user")

	if _, err := c.Fetch("/api/states"); !errors.Is(err, ErrReplyTooLarge) {
		t.Fatalf("Fetch oversized err = %v, want ErrReplyTooLarge", err)
	}

	got, err := c.DomainStates("media_player", "friendly_name", "mass_player_type", "supported_features", "volume_level", "group_members")
	if err != nil {
		t.Fatalf("DomainStates: %v", err)
	}
	if len(got) != 1 || got[0].ID != "media_player.den" || got[0].State != "playing" {
		t.Fatalf("got %+v", got)
	}
	if got[0].Attrs["friendly_name"] != "Den" || got[0].Attrs["volume_level"] != 0.4 {
		t.Errorf("attrs = %+v", got[0].Attrs)
	}
	if _, hasNil := got[0].Attrs["mass_player_type"]; hasNil {
		t.Errorf("nil attribute mass_player_type was kept: %+v", got[0].Attrs)
	}
	if *statesHits != 2 || *wsHits != 1 {
		t.Errorf("statesHits=%d wsHits=%d, want 2 and 1", *statesHits, *wsHits)
	}
}

// domainTemplate guards against Decimal (rejected by tojson) and NaN/Inf (rejected by encoding/json)
// by checking integer and finite float explicitly rather than Jinja's broad "is number".
func TestDomainTemplateGuardsNonJSONNumbers(t *testing.T) {
	tmpl := domainTemplate("media_player", []string{"volume_level", "group_members"})
	for _, want := range []string{`"state": s.state | string`, `is boolean`, `is integer`, `is float`, `(v0 - v0) == 0`, `is sequence`} {
		if !strings.Contains(tmpl, want) {
			t.Errorf("template missing %q: %s", want, tmpl)
		}
	}
	if strings.Contains(tmpl, "is number") {
		t.Errorf("template uses unsafe 'is number': %s", tmpl)
	}
}

// Truncated or corrupt JSON under maxReplyBytes also falls back to the websocket template.
func TestDomainStatesFallsBackOnTruncatedJSON(t *testing.T) {
	render := `[{"entity_id":"weather.home","state":"sunny","attributes":{"friendly_name":"Home"}}]`
	srv, statesHits, wsHits := newFakeLargeStatesHA(t, `[{"entity_id":"weather.home"`, render)
	c := newClient(srv.URL, "user")

	list, err := c.Entities("weather")
	if err != nil {
		t.Fatalf("Entities: %v", err)
	}
	if len(list) != 1 || list[0].ID != "weather.home" || list[0].Name != "Home" {
		t.Errorf("got %+v", list)
	}
	if *statesHits != 1 || *wsHits != 1 {
		t.Errorf("statesHits=%d wsHits=%d, want 1 and 1", *statesHits, *wsHits)
	}
}

// A reply of exactly maxReplyBytes is accepted without triggering ErrReplyTooLarge.
func TestReadBoundedAllowsExactLimit(t *testing.T) {
	saved := maxReplyBytes
	maxReplyBytes = 40
	t.Cleanup(func() { maxReplyBytes = saved })

	exact := `[{"entity_id":"weather.a","state":"ok"}]` // 40 bytes
	if int64(len(exact)) != maxReplyBytes {
		t.Fatalf("test fixture len = %d, want %d", len(exact), maxReplyBytes)
	}
	srv, _, wsHits := newFakeLargeStatesHA(t, exact, "[]")
	c := newClient(srv.URL, "user")

	list, err := c.Entities("weather")
	if err != nil {
		t.Fatalf("Entities: %v", err)
	}
	if len(list) != 1 || list[0].ID != "weather.a" {
		t.Errorf("got %+v", list)
	}
	if *wsHits != 0 {
		t.Errorf("unexpected fallback wsHits=%d", *wsHits)
	}
}
