package dashdoc

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestParsePreservesUnknownFieldsAndRefusesNewerSchema(t *testing.T) {
	raw := `{
		"schema": 1,
		"id": "kitchen",
		"path": "kitchen",
		"title": "Kitchen",
		"future_top": {"nested": [1, true, "keep-me"]},
		"views": [{
			"path": "main",
			"title": "Kitchen",
			"future_view_flag": 42,
			"sections": [{
				"cards": [{
					"type": "plugin:acme/custom-widget",
					"entity": "light.kitchen",
					"future_card_opt": "hello"
				}]
			}]
		}]
	}`
	doc, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	out, err := doc.Serialize()
	if err != nil {
		t.Fatalf("Serialize failed: %v", err)
	}
	for _, want := range []string{"future_top", "keep-me", "future_view_flag", "future_card_opt", "plugin:acme/custom-widget"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("serialized doc lost unknown field %q:\n%s", want, string(out))
		}
	}

	// Missing schema, schema 0, newer schema all rejected with short reasons.
	for _, bad := range []struct {
		json string
		want string
	}{
		{`{"id":"a","path":"a","title":"A","views":[{"path":"m"}]}`, "schema missing"},
		{`{"schema":0,"id":"a","path":"a","title":"A","views":[{"path":"m"}]}`, "at least 1"},
		{`{"schema":2,"id":"a","path":"a","title":"A","views":[{"path":"m"}]}`, "newer"},
		{`{"schema":1,"id":"a","path":"Bad Path!","title":"A","views":[{"path":"m"}]}`, "lowercase"},
	} {
		if _, err := Parse([]byte(bad.json)); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("Parse(%s) err=%v, want containing %q", bad.json, err, bad.want)
		}
	}
}

func TestCanonicalRevStableAcrossNumberFormsAndKeyOrder(t *testing.T) {
	a := `{"schema":1,"id":"k","path":"k","title":"A & B","views":[{"path":"main","title":"Main","column_widths":[1.0,2.0],"sections":[{"cards":[{"type":"heading","heading":"Hi"}]}]}]}`
	b := `{"views":[{"sections":[{"cards":[{"heading":"Hi","type":"heading"}]}],"column_widths":[1,2],"title":"Main","path":"main"}],"title":"A & B","path":"k","id":"k","schema":1}`
	da, err := Parse([]byte(a))
	if err != nil {
		t.Fatalf("Parse a: %v", err)
	}
	db, err := Parse([]byte(b))
	if err != nil {
		t.Fatalf("Parse b: %v", err)
	}
	if da.Rev() != db.Rev() || len(da.Rev()) != 12 {
		t.Fatalf("revs differ or bad length: %q vs %q", da.Rev(), db.Rev())
	}
}

func TestSlugAndUniquePath(t *testing.T) {
	if got := Slug("Café Küche"); got != "cafe-kuche" {
		t.Errorf("Slug Latin = %q", got)
	}
	if got := Slug("Кухня 1"); got != "kukhnya-1" {
		t.Errorf("Slug Cyrillic = %q", got)
	}
	if got := UniquePath("Kitchen", []string{"kitchen", "kitchen-2"}); got != "kitchen-3" {
		t.Errorf("UniquePath = %q, want kitchen-3", got)
	}
}

func TestOpsAndEditorSessionCoalescing(t *testing.T) {
	doc, err := Blank("Kitchen", "kitchen", 1280, 800)
	if err != nil {
		t.Fatalf("Blank: %v", err)
	}
	sess := NewEditorSession(doc)

	// Consecutive edits with same merge key produce one undo step.
	if _, err := sess.ApplyOp("dashboard.set", map[string]any{"field": "title", "value": "Kit"}, "title"); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.ApplyOp("dashboard.set", map[string]any{"field": "title", "value": "Kitchen Main"}, "title"); err != nil {
		t.Fatal(err)
	}
	if sess.Doc().Title() != "Kitchen Main" {
		t.Fatalf("title = %q", sess.Doc().Title())
	}
	if !sess.Undo() || sess.Doc().Title() != "Kitchen" {
		t.Fatalf("Undo should revert coalesced edits in one step, got %q", sess.Doc().Title())
	}
	if sess.Changed() {
		t.Fatal("Changed should be false after undoing all edits")
	}
	if !sess.Redo() || sess.Doc().Title() != "Kitchen Main" {
		t.Fatalf("Redo failed: %q", sess.Doc().Title())
	}

	// Cannot remove last view.
	if _, err := sess.ApplyOp("view.remove", map[string]any{"view": "main"}, ""); err == nil {
		t.Fatal("expected error removing last view")
	}

	// Add second view, add dock with navigation card, reorder views -> navigation card syncs!
	if _, err := sess.ApplyOp("view.add", map[string]any{"title": "Lights", "path": "lights"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.ApplyOp("dock.add", map[string]any{"edge": "bottom", "size": 60, "style": "floating"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.ApplyOp("card.add", map[string]any{
		"dock": 0,
		"card": map[string]any{
			"type": "navigation",
			"views": []any{
				map[string]any{"path": "main", "title": "Main"},
				map[string]any{"path": "lights", "title": "Lights"},
			},
		},
	}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.ApplyOp("view.order", map[string]any{"order": []any{"lights", "main"}}, ""); err != nil {
		t.Fatal(err)
	}
	navViews := sess.Doc().Docks()[0].Cards()[0]["views"].([]any)
	firstPath := navViews[0].(map[string]any)["path"].(string)
	if firstPath != "lights" {
		t.Fatalf("navigation card did not reorder with view.order: first=%q", firstPath)
	}
}

func TestTemplateFillAndPruning(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	longAgo := now.Add(-2 * time.Hour)
	recent := now.Add(-5 * time.Minute)
	catalog := []CatalogEntity{
		{EntityID: "weather.home", Domain: "weather", State: "sunny", FriendlyName: "Home Weather"},
		{EntityID: "light.kitchen_ceiling", Domain: "light", State: "on", FriendlyName: "Kitchen Ceiling", AreaName: "Kitchen"},
		{EntityID: "light.echo_backlight", Domain: "light", State: "on", FriendlyName: "Echo Backlight", AreaName: "Kitchen"},
		{EntityID: "light.dead_bulb", Domain: "light", State: "unavailable", UnavailableSince: &longAgo, FriendlyName: "Dead Bulb", AreaName: "Garage"},
		{EntityID: "light.hallway", Domain: "light", State: "unavailable", UnavailableSince: &recent, FriendlyName: "Hallway", AreaName: "Hall"},
		{EntityID: "sensor.living_temp", Domain: "sensor", DeviceClass: "temperature", Numeric: true, State: "21.5", FriendlyName: "Living Temp", AreaName: "Living"},
		{EntityID: "climate.main", Domain: "climate", State: "heat", FriendlyName: "Main Thermostat", AreaName: "Living"},
		{EntityID: "person.alex", Domain: "person", State: "home", FriendlyName: "Alex"},
	}

	tpl := BuiltinTemplates()[1] // small (1280x800)
	doc, err := FillTemplate(tpl, catalog, FillOptions{Title: "My Home", Now: now})
	if err != nil {
		t.Fatalf("FillTemplate: %v", err)
	}
	refs := doc.ReferencedEntities()
	joined := strings.Join(refs, ",")
	if !strings.Contains(joined, "light.kitchen_ceiling") {
		t.Errorf("missing kitchen light in %v", refs)
	}
	if strings.Contains(joined, "light.echo_backlight") {
		t.Errorf("avoided backlight light should not be picked: %v", refs)
	}
	if strings.Contains(joined, "light.dead_bulb") {
		t.Errorf("long-unavailable entity should not be picked: %v", refs)
	}
	if !strings.Contains(joined, "light.hallway") {
		t.Errorf("briefly-unavailable (<=15m) entity should be tolerated: %v", refs)
	}
	if !strings.Contains(joined, "sun.sun") {
		t.Errorf("clock-weather should include sun.sun: %v", refs)
	}
}

func TestExportAndImportWithoutEntities(t *testing.T) {
	doc, err := FromMap(map[string]any{
		"schema": 1,
		"id":     "living",
		"path":   "living",
		"title":  "Living Room",
		"theme":  map[string]any{"id": "glass"},
		"views": []any{
			map[string]any{
				"path":  "main",
				"title": "Main",
				"sections": []any{
					map[string]any{
						"cards": []any{
							map[string]any{
								"type":   "tile",
								"entity": "light.living_lamp",
								"visibility": []any{
									map[string]any{"condition": "this_device"},
								},
							},
							map[string]any{
								"type": "button",
								"name": "Movie",
								"tap_action": map[string]any{
									"action":  "call-service",
									"service": "script.movie_time",
								},
							},
							map[string]any{
								"type":   "picture-entity",
								"entity": "camera.local_device",
							},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	catalog := []CatalogEntity{
		{EntityID: "light.living_lamp", Domain: "light", State: "on", FriendlyName: "Lamp"},
		{EntityID: "script.movie_time", Domain: "script", State: "off", FriendlyName: "Movie Time"},
	}
	bundle, err := Export(doc, ExportOptions{
		IncludeEntities: false,
		AppVersion:      "1.6.88",
		OwnCameraIDs:    map[string]bool{"camera.local_device": true},
	}, catalog)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	raw, err := MarshalBundle(bundle)
	if err != nil {
		t.Fatalf("MarshalBundle: %v", err)
	}
	if strings.Contains(string(raw), "light.living_lamp") || strings.Contains(string(raw), "camera.local_device") || strings.Contains(string(raw), "this_device") {
		t.Fatalf("shareable export leaked home-specific entity/condition:\n%s", string(raw))
	}
	if !strings.Contains(string(raw), `"script.turn_on"`) {
		t.Fatalf("script action was not rewritten to script.turn_on:\n%s", string(raw))
	}

	// Import into another home with different entity IDs.
	otherHome := []CatalogEntity{
		{EntityID: "light.bedroom_lamp", Domain: "light", State: "off", FriendlyName: "Bedroom Lamp"},
		{EntityID: "script.goodnight", Domain: "script", State: "off", FriendlyName: "Goodnight"},
	}
	res, err := Import(raw, FillOptions{Title: "Bedroom"}, false, otherHome, nil)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	refs := strings.Join(res.Doc.ReferencedEntities(), ",")
	if !strings.Contains(refs, "light.bedroom_lamp") {
		t.Errorf("refilled import missing new home's light: %v", refs)
	}
	if res.Skin != "glass" {
		t.Errorf("skin = %q, want glass", res.Skin)
	}
	// Verify valid JSON serialization round-trip.
	var check map[string]any
	outBytes, _ := res.Doc.Serialize()
	if err := json.Unmarshal(outBytes, &check); err != nil {
		t.Fatalf("imported doc invalid JSON: %v", err)
	}
}

func TestLargeInt64NilSliceRevAndSlugValidation(t *testing.T) {
	// Large int64 must survive canonical JSON intact (even on 32-bit targets).
	raw := []byte(`{
		"schema": 1,
		"id": "ts-test",
		"path": "ts-test",
		"title": "TS",
		"updated_ms": 1766850000123,
		"views": [{"path": "main", "title": "Main", "sections": [{"cards": []}]}]
	}`)
	doc, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	out, err := doc.Serialize()
	if err != nil {
		t.Fatalf("Serialize: %v", err)
	}
	if !strings.Contains(string(out), "1766850000123") {
		t.Fatalf("large int64 corrupted: %s", string(out))
	}

	// Empty / nil slice cloned through deepCloneSlice must keep identical rev across reload.
	var nilSlice []any
	cloned := deepCloneSlice(nilSlice)
	if cloned == nil {
		t.Fatal("deepCloneSlice(nil) returned nil; want non-nil empty slice")
	}

	// Non-slug id like "a.b" must be rejected by Validate so two IDs cannot collide on disk.
	bad := []byte(`{
		"schema": 1,
		"id": "a.b",
		"path": "a-b",
		"title": "Bad",
		"views": [{"path": "main", "title": "Main", "sections": []}]
	}`)
	if _, err := Parse(bad); err == nil {
		t.Fatal("expected Parse to reject non-slug id a.b")
	}

	// Invalid entity strings (e.g. filenames or sentences with dots) must not be collected as entity refs.
	doc2, err := FromMap(map[string]any{
		"schema": 1,
		"id":     "refs-test",
		"path":   "refs-test",
		"title":  "Refs",
		"views": []any{
			map[string]any{
				"path":  "main",
				"title": "Main",
				"sections": []any{
					map[string]any{
						"cards": []any{
							map[string]any{"type": "tile", "entity": "light.kitchen"},
							map[string]any{"type": "tile", "entity": "not a valid.entity!"},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("FromMap: %v", err)
	}
	refs := doc2.ReferencedEntities()
	if len(refs) != 1 || refs[0] != "light.kitchen" {
		t.Fatalf("ReferencedEntities = %v, want [light.kitchen]", refs)
	}

	// clock-weather leaves temperature_sensor unset so outdoor weather temp is used by default;
	// @temps slot in climate view still prefers true temperature over alphabetically-earlier dew point!
	cat := []CatalogEntity{
		{EntityID: "weather.home", Domain: "weather", State: "sunny", FriendlyName: "Home"},
		{EntityID: "sensor.office_dew_point", Domain: "sensor", DeviceClass: "temperature", Numeric: true, State: "12.0", FriendlyName: "Dew Point"},
		{EntityID: "sensor.office_temperature", Domain: "sensor", DeviceClass: "temperature", Numeric: true, State: "21.5", FriendlyName: "Office Temperature"},
	}
	tplDoc, err := FillTemplate(BuiltinTemplates()[1], cat, FillOptions{Title: "TempPref"})
	if err != nil {
		t.Fatalf("FillTemplate: %v", err)
	}
	cw := tplDoc.Views()[0].Sections()[0].Cards()[0]
	if got := cw["temperature_sensor"]; got != nil && got != "" {
		t.Fatalf("clock-weather temperature_sensor = %v, want unset so weather outdoor temp is used", got)
	}
	var firstTemp string
	for _, v := range tplDoc.Views() {
		if v.Path() != "climate" {
			continue
		}
		for _, sec := range v.Sections() {
			for _, card := range sec.Cards() {
				if card["type"] == "mini-graph" && firstTemp == "" {
					firstTemp, _ = card["entity"].(string)
				}
			}
		}
	}
	if firstTemp != "sensor.office_temperature" {
		t.Fatalf("first climate sensor entity = %q, want sensor.office_temperature (not dew point)", firstTemp)
	}
}

func TestDashboardSettingsIncludesTecho5Skins(t *testing.T) {
	doc, err := FromMap(map[string]any{
		"schema": 1,
		"id":     "skin-test",
		"path":   "skin-test",
		"title":  "Skin Test",
		"views":  []any{map[string]any{"path": "main", "title": "Main", "sections": []any{}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	panel, err := SettingsFor(doc, Selection{Kind: "dashboard"})
	if err != nil {
		t.Fatal(err)
	}
	var skinRow *SettingRow
	for i := range panel.Rows {
		if panel.Rows[i].Key == "theme.id" {
			skinRow = &panel.Rows[i]
			break
		}
	}
	if skinRow == nil {
		t.Fatal("theme.id row missing from dashboard settings")
	}
	got := map[string]bool{}
	for _, opt := range skinRow.Options {
		got[opt.Value] = true
	}
	for _, want := range []string{"default", "glass", "techo5", "techo5-glass"} {
		if !got[want] {
			t.Errorf("theme.id missing skin option %q (options=%+v)", want, skinRow.Options)
		}
	}
	for _, id := range []string{"techo5", "techo5-glass"} {
		updated, err := ApplySetting(doc, Selection{Kind: "dashboard"}, "theme.id", id)
		if err != nil {
			t.Fatalf("ApplySetting theme.id=%q: %v", id, err)
		}
		if updated.Theme().ID != id {
			t.Fatalf("Theme().ID = %q, want %q", updated.Theme().ID, id)
		}
	}
}
