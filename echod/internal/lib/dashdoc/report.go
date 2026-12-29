package dashdoc

import (
	"errors"
	"fmt"
)

// Rect is an integer pixel rectangle in logical canvas coordinates.
type Rect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// Contains reports whether (px, py) lies inside r.
func (r Rect) Contains(px, py int) bool {
	return px >= r.X && px < r.X+r.W && py >= r.Y && py < r.Y+r.H
}

// CardRect describes a rendered card's hit box and address.
type CardRect struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	View    string `json:"view"`
	Band    string `json:"band,omitempty"` // "" | "header" | "footer" | "dock"
	Section int    `json:"section"`
	Dock    int    `json:"dock"`
	InDock  bool   `json:"in_dock,omitempty"`
	Index   int    `json:"index"`
	Rect    Rect   `json:"rect"`
}

// SlotRect is an interactive "+ Add card" or "+ Add section" drop target.
type SlotRect struct {
	Kind    string `json:"kind"` // "add_card" | "add_section"
	View    string `json:"view"`
	Band    string `json:"band,omitempty"`
	Section int    `json:"section"`
	Column  int    `json:"column,omitempty"` // 1-based for add_section
	Dock    int    `json:"dock"`
	InDock  bool   `json:"in_dock,omitempty"`
	Rect    Rect   `json:"rect"`
}

// SectionRect describes a section's outline and draggable corner handle.
type SectionRect struct {
	ID         string `json:"id"`
	View       string `json:"view"`
	Index      int    `json:"index"`
	Column     int    `json:"column"`
	ColumnSpan int    `json:"column_span"`
	Rect       Rect   `json:"rect"`
	TabRect    Rect   `json:"tab_rect"`
}

// GapGrip describes a column-resize divider between column Left and Left+1.
type GapGrip struct {
	View string `json:"view"`
	Left int    `json:"left"` // 0-based left column index
	Rect Rect   `json:"rect"`
}

// BandRect describes a header or footer band outline.
type BandRect struct {
	Band string `json:"band"` // "header" | "footer"
	View string `json:"view"`
	Rect Rect   `json:"rect"`
}

// DockRect describes a dock region and its add/settings controls.
type DockRect struct {
	ID           string `json:"id"`
	Index        int    `json:"index"`
	Edge         string `json:"edge"`
	Style        string `json:"style"`
	Rect         Rect   `json:"rect"`
	AddRect      Rect   `json:"add_rect"`
	SettingsRect Rect   `json:"settings_rect"`
}

// EditCanvasReport is emitted identically by both the on-device edit renderer and the offscreen
// PreviewHost so browser overlays align pixel-for-pixel with device rendering.
type EditCanvasReport struct {
	Width         int           `json:"width"`
	Height        int           `json:"height"`
	ContentH      int           `json:"content_height"`
	View          string        `json:"view"`
	ColumnShares  []float64     `json:"column_shares"`
	ColumnsInnerW int           `json:"columns_inner_w,omitempty"`
	ContentRect   Rect          `json:"content_rect"`
	Cards         []CardRect    `json:"cards"`
	AddSlots      []SlotRect    `json:"add_slots"`
	Sections      []SectionRect `json:"sections"`
	GapGrips      []GapGrip     `json:"gap_grips"`
	Bands         []BandRect    `json:"bands"`
	Docks         []DockRect    `json:"docks"`
}

// SettingOption is one choice in a select setting row.
type SettingOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// SettingRow describes one editable field for a card, section, view, dock, or dashboard.
// Both the browser SPA and on-device settings sheets consume this exact schema.
type SettingRow struct {
	Key     string          `json:"key"`
	Label   string          `json:"label"`
	Kind    string          `json:"kind"` // "text" | "number" | "bool" | "select" | "entity" | "color" | "textarea"
	Value   any             `json:"value"`
	Min     *float64        `json:"min,omitempty"`
	Max     *float64        `json:"max,omitempty"`
	Step    *float64        `json:"step,omitempty"`
	Options []SettingOption `json:"options,omitempty"`
	Domain  string          `json:"domain,omitempty"` // optional entity domain filter
}

// SettingsPanel is returned by the dashboardSettings command.
type SettingsPanel struct {
	Title  string       `json:"title"`
	Target Selection    `json:"target"`
	Rows   []SettingRow `json:"rows"`
}

func fptr(v float64) *float64 { return &v }

// SettingsFor builds the editable rows for a target selection in doc.
func SettingsFor(doc *Doc, target Selection) (*SettingsPanel, error) {
	if doc == nil {
		return nil, errors.New("nil document")
	}
	switch target.Kind {
	case "dashboard", "":
		th := doc.Theme()
		uiScale := th.UIScale
		if uiScale <= 0 {
			uiScale = 1
		}
		textScale := th.TextScale
		if textScale <= 0 {
			textScale = 1
		}
		return &SettingsPanel{
			Title:  "Dashboard settings",
			Target: Selection{Kind: "dashboard"},
			Rows: []SettingRow{
				{Key: "title", Label: "Title", Kind: "text", Value: doc.Title()},
				{Key: "icon", Label: "Icon", Kind: "text", Value: doc.Icon()},
				{Key: "theme.id", Label: "Skin", Kind: "select", Value: th.ID, Options: []SettingOption{
					{Value: "default", Label: "Default"},
					{Value: "glass", Label: "Glass"},
					{Value: "techo5", Label: "TECHO5 Theme"},
					{Value: "techo5-glass", Label: "TECHO5 Glass"},
				}},
				{Key: "theme.mode", Label: "Color mode", Kind: "select", Value: th.Mode, Options: []SettingOption{
					{Value: "", Label: "Auto"},
					{Value: "dark", Label: "Dark"},
					{Value: "light", Label: "Light"},
				}},
				{Key: "theme.background", Label: "Background", Kind: "select", Value: th.Background, Options: []SettingOption{
					{Value: "", Label: "Skin default"},
					{Value: "color", Label: "Solid color"},
					{Value: "image", Label: "Local image"},
				}},
				{Key: "theme.color", Label: "Background color", Kind: "color", Value: th.Color},
				{Key: "theme.image", Label: "Background image", Kind: "text", Value: th.Image},
				{Key: "theme.ui_scale", Label: "UI scale", Kind: "number", Value: uiScale, Min: fptr(0.6), Max: fptr(1.8), Step: fptr(0.05)},
				{Key: "theme.text_scale", Label: "Text scale", Kind: "number", Value: textScale, Min: fptr(0.7), Max: fptr(1.6), Step: fptr(0.05)},
			},
		}, nil

	case "view":
		v, ok := doc.View(target.View)
		if !ok {
			return nil, fmt.Errorf("view %q not found", target.View)
		}
		mc := v.Raw["max_columns"]
		if mc == nil {
			mc = 4
		}
		m := v.Margins()
		return &SettingsPanel{
			Title:  "View settings",
			Target: target,
			Rows: []SettingRow{
				{Key: "title", Label: "Title", Kind: "text", Value: v.Title()},
				{Key: "icon", Label: "Icon", Kind: "text", Value: v.Icon()},
				{Key: "max_columns", Label: "Max columns", Kind: "select", Value: fmt.Sprint(mc), Options: []SettingOption{
					{Value: "1", Label: "1 column"},
					{Value: "2", Label: "2 columns"},
					{Value: "3", Label: "3 columns"},
					{Value: "4", Label: "4 columns"},
					{Value: "auto", Label: "Auto"},
				}},
				{Key: "margins.top", Label: "Top margin", Kind: "number", Value: m.Top, Min: fptr(0), Max: fptr(64), Step: fptr(2)},
				{Key: "margins.bottom", Label: "Bottom margin", Kind: "number", Value: m.Bottom, Min: fptr(0), Max: fptr(64), Step: fptr(2)},
				{Key: "margins.left", Label: "Left margin", Kind: "number", Value: m.Left, Min: fptr(0), Max: fptr(64), Step: fptr(2)},
				{Key: "margins.right", Label: "Right margin", Kind: "number", Value: m.Right, Min: fptr(0), Max: fptr(64), Step: fptr(2)},
			},
		}, nil

	case "section":
		v, ok := doc.View(target.View)
		if !ok {
			return nil, fmt.Errorf("view %q not found", target.View)
		}
		secs := v.Sections()
		if target.Section < 0 || target.Section >= len(secs) {
			return nil, errors.New("section out of range")
		}
		s := secs[target.Section]
		col := s.Column()
		if col == 0 {
			col = 1
		}
		return &SettingsPanel{
			Title:  "Section settings",
			Target: target,
			Rows: []SettingRow{
				{Key: "column", Label: "Start column", Kind: "number", Value: col, Min: fptr(1), Max: fptr(4), Step: fptr(1)},
				{Key: "column_span", Label: "Column span", Kind: "number", Value: s.ColumnSpan(), Min: fptr(1), Max: fptr(4), Step: fptr(1)},
			},
		}, nil

	case "dock":
		docks := doc.Docks()
		if target.Dock < 0 || target.Dock >= len(docks) {
			return nil, errors.New("dock out of range")
		}
		dk := docks[target.Dock]
		return &SettingsPanel{
			Title:  "Dock settings",
			Target: target,
			Rows: []SettingRow{
				{Key: "edge", Label: "Edge", Kind: "select", Value: dk.Edge(), Options: []SettingOption{
					{Value: "bottom", Label: "Bottom"},
					{Value: "top", Label: "Top"},
					{Value: "left", Label: "Left"},
					{Value: "right", Label: "Right"},
				}},
				{Key: "style", Label: "Style", Kind: "select", Value: dk.Style(), Options: []SettingOption{
					{Value: "floating", Label: "Floating"},
					{Value: "flat", Label: "Flat"},
				}},
				{Key: "size", Label: "Size (px)", Kind: "number", Value: dk.Size(), Min: fptr(36), Max: fptr(240), Step: fptr(4)},
			},
		}, nil

	case "card":
		cm, err := lookupCard(doc, target)
		if err != nil {
			return nil, err
		}
		return buildCardSettings(cm, target), nil
	default:
		return nil, fmt.Errorf("unsupported settings target %q", target.Kind)
	}
}

func lookupCard(doc *Doc, target Selection) (map[string]any, error) {
	if target.Dock >= 0 && target.View == "" && target.Band == "" && target.ID != "" {
		// Fall through to explicit check below.
	}
	if target.Band == "dock" || (target.View == "" && target.Dock >= 0 && target.Dock < len(doc.Docks())) {
		if target.Band == "dock" {
			docks := doc.Docks()
			if target.Dock < 0 || target.Dock >= len(docks) {
				return nil, errors.New("dock out of range")
			}
			cards := docks[target.Dock].Cards()
			if target.Index < 0 || target.Index >= len(cards) {
				return nil, errors.New("card out of range")
			}
			return cards[target.Index], nil
		}
	}
	v, ok := doc.View(target.View)
	if !ok {
		return nil, fmt.Errorf("view %q not found", target.View)
	}
	var cards []map[string]any
	switch target.Band {
	case "header":
		cards = v.Header()
	case "footer":
		cards = v.Footer()
	default:
		secs := v.Sections()
		if target.Section < 0 || target.Section >= len(secs) {
			return nil, errors.New("section out of range")
		}
		cards = secs[target.Section].Cards()
	}
	if target.Index < 0 || target.Index >= len(cards) {
		return nil, errors.New("card out of range")
	}
	return cards[target.Index], nil
}

func buildCardSettings(cm map[string]any, target Selection) *SettingsPanel {
	ct := strField(cm, "type")
	spec := CardGrid(cm)
	rows := []SettingRow{}

	switch ct {
	case "heading":
		rows = append(rows,
			SettingRow{Key: "heading", Label: "Heading", Kind: "text", Value: strField(cm, "heading")},
			SettingRow{Key: "subtitle", Label: "Subtitle", Kind: "text", Value: strField(cm, "subtitle")},
			SettingRow{Key: "icon", Label: "Icon", Kind: "text", Value: strField(cm, "icon")},
			SettingRow{Key: "color", Label: "Color", Kind: "color", Value: strField(cm, "color")},
		)
	case "markdown":
		rows = append(rows,
			SettingRow{Key: "title", Label: "Title", Kind: "text", Value: strField(cm, "title")},
			SettingRow{Key: "content", Label: "Content", Kind: "textarea", Value: strField(cm, "content")},
			SettingRow{Key: "color", Label: "Color", Kind: "color", Value: strField(cm, "color")},
		)
	case "clock":
		rows = append(rows,
			SettingRow{Key: "show_seconds", Label: "Show seconds", Kind: "bool", Value: boolField(cm, "show_seconds")},
			SettingRow{Key: "show_date", Label: "Show date", Kind: "bool", Value: boolFieldDefault(cm, "show_date", true)},
		)
	case "clock-weather":
		rows = append(rows,
			SettingRow{Key: "entity", Label: "Weather entity", Kind: "entity", Value: strField(cm, "entity"), Domain: "weather"},
			SettingRow{Key: "temperature_sensor", Label: "Temperature sensor", Kind: "entity", Value: strField(cm, "temperature_sensor"), Domain: "sensor"},
			SettingRow{Key: "forecast_rows", Label: "Forecast days", Kind: "number", Value: intFieldDefault(cm, "forecast_rows", 4), Min: fptr(0), Max: fptr(7), Step: fptr(1)},
		)
	case "mini-media-player":
		rows = append(rows,
			SettingRow{Key: "entity", Label: "Media player (blank = this device)", Kind: "entity", Value: strField(cm, "entity"), Domain: "media_player"},
			SettingRow{Key: "name", Label: "Custom label", Kind: "text", Value: strField(cm, "name")},
		)
	case "navigation":
		viewsList, _ := cm["views"].([]any)
		if viewsList == nil {
			viewsList = []any{}
		}
		rows = append(rows,
			SettingRow{Key: "views", Label: "Navigation destinations", Kind: "view_list", Value: viewsList},
		)
	case "entities", "glance", "badges":
		if ct != "badges" {
			rows = append(rows, SettingRow{Key: "title", Label: "Title", Kind: "text", Value: strField(cm, "title")})
		}
		entList, _ := cm["entities"].([]any)
		if entList == nil {
			entList = []any{}
		}
		rows = append(rows,
			SettingRow{Key: "entities", Label: "Entities", Kind: "entity_list", Value: entList},
		)
	case "picture":
		rows = append(rows,
			SettingRow{Key: "image", Label: "Image URL", Kind: "text", Value: strField(cm, "image")},
			SettingRow{Key: "tap_action.navigation_path", Label: "Tap navigate", Kind: "text", Value: nestedStr(cm, "tap_action", "navigation_path")},
		)
	case "template":
		rows = append(rows,
			SettingRow{Key: "primary", Label: "Primary text", Kind: "text", Value: strField(cm, "primary")},
			SettingRow{Key: "secondary", Label: "Secondary text", Kind: "text", Value: strField(cm, "secondary")},
			SettingRow{Key: "icon", Label: "Icon", Kind: "text", Value: strField(cm, "icon")},
			SettingRow{Key: "color", Label: "Color", Kind: "color", Value: strField(cm, "color")},
			SettingRow{Key: "entity", Label: "Entity (optional)", Kind: "entity", Value: strField(cm, "entity")},
		)
	default:
		rows = append(rows,
			SettingRow{Key: "entity", Label: "Entity", Kind: "entity", Value: strField(cm, "entity")},
			SettingRow{Key: "name", Label: "Name", Kind: "text", Value: strField(cm, "name")},
			SettingRow{Key: "icon", Label: "Icon", Kind: "text", Value: strField(cm, "icon")},
			SettingRow{Key: "color", Label: "Color", Kind: "color", Value: strField(cm, "color")},
		)
		if ct == "tile" {
			rows = append(rows,
				SettingRow{Key: "vertical", Label: "Vertical layout", Kind: "bool", Value: boolField(cm, "vertical")},
			)
		}
		if ct == "mini-graph" || ct == "sensor" {
			rows = append(rows,
				SettingRow{Key: "hours_to_show", Label: "Hours to show", Kind: "number", Value: intFieldDefault(cm, "hours_to_show", 24), Min: fptr(1), Max: fptr(168), Step: fptr(1)},
			)
		}
		if ct == "button" {
			rows = append(rows,
				SettingRow{Key: "tap_action.action", Label: "Tap action", Kind: "select", Value: nestedStr(cm, "tap_action", "action"), Options: []SettingOption{
					{Value: "", Label: "Default"},
					{Value: "toggle", Label: "Toggle"},
					{Value: "more-info", Label: "More info"},
					{Value: "navigate", Label: "Navigate"},
					{Value: "none", Label: "None"},
				}},
				SettingRow{Key: "tap_action.navigation_path", Label: "Navigation path", Kind: "text", Value: nestedStr(cm, "tap_action", "navigation_path")},
			)
		}
		if ct == "light" || ct == "tile" || ct == "button" {
			dProto := nestedStr(cm, "direct", "protocol")
			rows = append(rows,
				SettingRow{Key: "direct.protocol", Label: "Direct link (works without HA)", Kind: "select", Value: dProto, Options: []SettingOption{
					{Value: "", Label: "None (HA only)"},
					{Value: "wled", Label: "WLED"},
					{Value: "shelly", Label: "Shelly"},
					{Value: "tasmota", Label: "Tasmota"},
					{Value: "http", Label: "HTTP"},
				}},
			)
			if dProto != "" && dProto != "none" {
				rows = append(rows,
					SettingRow{Key: "direct.url", Label: "Device URL (e.g. http://192.168.1.50)", Kind: "direct_url", Value: nestedStr(cm, "direct", "url")},
					SettingRow{Key: "direct.kind", Label: "Direct device type", Kind: "select", Value: nestedStr(cm, "direct", "kind"), Options: []SettingOption{
						{Value: "", Label: "Auto"},
						{Value: "light", Label: "Light"},
						{Value: "switch", Label: "Switch"},
					}},
					SettingRow{Key: "direct.channel", Label: "Channel / Segment", Kind: "number", Value: nestedInt(cm, "direct", "channel", 0), Min: fptr(0), Max: fptr(16), Step: fptr(1)},
				)
				if dProto == "http" {
					rows = append(rows,
						SettingRow{Key: "direct.method", Label: "HTTP method", Kind: "select", Value: nestedStr(cm, "direct", "method"), Options: []SettingOption{
							{Value: "", Label: "POST"},
							{Value: "GET", Label: "GET"},
							{Value: "PUT", Label: "PUT"},
						}},
						SettingRow{Key: "direct.on_path", Label: "On path (optional)", Kind: "text", Value: nestedStr(cm, "direct", "on_path")},
						SettingRow{Key: "direct.off_path", Label: "Off path (optional)", Kind: "text", Value: nestedStr(cm, "direct", "off_path")},
						SettingRow{Key: "direct.state_path", Label: "State JSON path (optional)", Kind: "text", Value: nestedStr(cm, "direct", "state_path")},
						SettingRow{Key: "direct.token", Label: "Bearer token (optional)", Kind: "password", Value: nestedStr(cm, "direct", "token")},
					)
				}
			}
		}
	}

	if target.Band != "dock" {
		rowsVal := spec.Rows
		if spec.AutoRows {
			rowsVal = 0
		}
		rows = append(rows,
			SettingRow{Key: "grid_options.columns", Label: "Width (columns / 12)", Kind: "number", Value: spec.Columns, Min: fptr(1), Max: fptr(12), Step: fptr(1)},
			SettingRow{Key: "grid_options.rows", Label: "Height (0 = Auto)", Kind: "number", Value: rowsVal, Min: fptr(0), Max: fptr(12), Step: fptr(1)},
		)
	}
	return &SettingsPanel{
		Title:  fmt.Sprintf("%s card", ct),
		Target: target,
		Rows:   rows,
	}
}

// ApplySetting applies a single setting write (from dashboardSetting) to doc.
func ApplySetting(doc *Doc, target Selection, key string, value any) (*Doc, error) {
	switch target.Kind {
	case "dashboard", "":
		root := doc.Raw()
		if key == "schema" {
			return nil, errors.New("cannot edit schema")
		}
		if len(key) > 6 && key[:6] == "theme." {
			// Ensure theme is a map if it was previously a plain string.
			if s, ok := root["theme"].(string); ok {
				root["theme"] = map[string]any{"id": s}
			} else if _, ok := root["theme"].(map[string]any); !ok {
				root["theme"] = map[string]any{"id": "default"}
			}
		}
		setPathField(root, key, value)
		return FromMap(root)
	case "view":
		if key == "max_columns" {
			if s, ok := value.(string); ok && s != "auto" {
				var n int
				if _, err := fmt.Sscanf(s, "%d", &n); err == nil {
					value = n
				}
			}
		}
		return ApplyOp(doc, "view.set", map[string]any{"view": target.View, "field": key, "value": value})
	case "section":
		return ApplyOp(doc, "section.set", map[string]any{"view": target.View, "section": target.Section, "field": key, "value": value})
	case "dock":
		return ApplyOp(doc, "dock.set", map[string]any{"dock": target.Dock, "field": key, "value": value})
	case "card":
		if key == "grid_options.rows" {
			if n, ok := asIntStrict(value); ok && n == 0 {
				value = "auto"
			} else if s, ok := value.(string); ok && (s == "0" || s == "") {
				value = "auto"
			}
		}
		params := map[string]any{
			"view":    target.View,
			"section": target.Section,
			"index":   target.Index,
			"field":   key,
			"value":   value,
		}
		if target.Band == "header" || target.Band == "footer" {
			params["band"] = target.Band
		} else if target.Band == "dock" {
			delete(params, "view")
			delete(params, "section")
			params["dock"] = target.Dock
		}
		return ApplyOp(doc, "card.set", params)
	default:
		return nil, fmt.Errorf("unsupported setting target %q", target.Kind)
	}
}

func boolField(m map[string]any, key string) bool {
	b, _ := m[key].(bool)
	return b
}

func boolFieldDefault(m map[string]any, key string, def bool) bool {
	b, ok := m[key].(bool)
	if !ok {
		return def
	}
	return b
}

func intFieldDefault(m map[string]any, key string, def int) int {
	if n, ok := asIntStrict(m[key]); ok {
		return n
	}
	return def
}

func nestedStr(m map[string]any, k1, k2 string) string {
	sub, ok := m[k1].(map[string]any)
	if !ok {
		return ""
	}
	return strField(sub, k2)
}

func nestedInt(m map[string]any, k1, k2 string, def int) int {
	sub, ok := m[k1].(map[string]any)
	if !ok {
		return def
	}
	return intFieldDefault(sub, k2, def)
}
