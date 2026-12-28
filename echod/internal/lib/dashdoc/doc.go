// Package dashdoc defines the local dashboard JSON document model, canonical revision hashing,
// pure copy-on-write edit operations, undo/redo editor sessions, template slot-filling,
// export/import bundles, and shared edit-canvas geometry reports.
//
// It has zero UI, network, or filesystem dependencies so every board operation is deterministic
// and unit-testable on every build target.
package dashdoc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// SchemaVersion is the newest document schema this build understands.
const SchemaVersion = 1

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Doc is an immutable-by-convention local dashboard document backed by its parsed raw JSON map.
// Unknown fields are preserved verbatim on serialization so older builds never drop fields written
// by newer builds.
type Doc struct {
	raw map[string]any
	rev string
}

// Size is a logical pixel dimension (created_size).
type Size struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Margins is per-view outer padding in logical pixels.
type Margins struct {
	Top    int `json:"top"`
	Right  int `json:"right"`
	Bottom int `json:"bottom"`
	Left   int `json:"left"`
}

// ThemeConfig describes a dashboard's skin and visual overrides.
type ThemeConfig struct {
	ID         string  `json:"id"`
	Mode       string  `json:"mode,omitempty"`       // "" (auto) | "dark" | "light"
	Background string  `json:"background,omitempty"` // "" (skin default) | "color" | "image" | "url"
	Color      string  `json:"color,omitempty"`      // hex/css color when Background == "color"
	Image      string  `json:"image,omitempty"`      // local image path or URL
	UIScale    float64 `json:"ui_scale,omitempty"`   // 0 => 1.0
	TextScale  float64 `json:"text_scale,omitempty"` // 0 => 1.0
}

// Parse parses and validates a JSON dashboard document while preserving all unknown keys.
func Parse(data []byte) (*Doc, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("invalid json: %w", err)
	}
	if m == nil {
		return nil, errors.New("document must be a JSON object")
	}
	return FromMap(normalizeNumbers(m).(map[string]any))
}

// FromMap validates and wraps a raw map into a Doc (cloning it so callers cannot mutate the Doc).
func FromMap(m map[string]any) (*Doc, error) {
	if m == nil {
		return nil, errors.New("document must be a JSON object")
	}
	cloned := deepCloneMap(m)
	if err := Validate(cloned); err != nil {
		return nil, err
	}
	rev, err := computeRev(cloned)
	if err != nil {
		return nil, err
	}
	return &Doc{raw: cloned, rev: rev}, nil
}

// Validate checks hard schema rules and returns a short, user-readable reason on failure.
func Validate(m map[string]any) error {
	rawSchema, ok := m["schema"]
	if !ok {
		return errors.New("schema missing")
	}
	sv, ok := asIntStrict(rawSchema)
	if !ok {
		return errors.New("schema must be an integer")
	}
	if sv < 1 {
		return errors.New("schema must be at least 1")
	}
	if sv > SchemaVersion {
		return fmt.Errorf("schema %d is newer than supported version %d", sv, SchemaVersion)
	}

	id, _ := m["id"].(string)
	if !ValidSlug(id) {
		return errors.New("id must be lowercase letters, digits and hyphens (1 to 64 chars)")
	}
	path, _ := m["path"].(string)
	if !ValidSlug(path) {
		return errors.New("path must be lowercase letters, digits and hyphens")
	}
	title, _ := m["title"].(string)
	if strings.TrimSpace(title) == "" {
		return errors.New("title missing")
	}

	views, ok := m["views"].([]any)
	if !ok || len(views) == 0 {
		return errors.New("views must contain at least one view")
	}
	seenViews := make(map[string]bool, len(views))
	for i, item := range views {
		vm, ok := item.(map[string]any)
		if !ok {
			return fmt.Errorf("view %d must be an object", i)
		}
		vp, _ := vm["path"].(string)
		if !ValidSlug(vp) {
			return fmt.Errorf("view %d path must be lowercase letters, digits and hyphens", i)
		}
		if seenViews[vp] {
			return fmt.Errorf("duplicate view path %q", vp)
		}
		seenViews[vp] = true

		if mc, exists := vm["max_columns"]; exists && mc != nil {
			if s, isStr := mc.(string); isStr {
				if s != "auto" {
					return fmt.Errorf("view %q max_columns must be 1 to 4 or auto", vp)
				}
			} else if n, ok := asIntStrict(mc); !ok || n < 1 || n > 4 {
				return fmt.Errorf("view %q max_columns must be 1 to 4", vp)
			}
		}

		if secs, exists := vm["sections"]; exists && secs != nil {
			secList, ok := secs.([]any)
			if !ok {
				return fmt.Errorf("view %q sections must be a list", vp)
			}
			for si, sitem := range secList {
				sm, ok := sitem.(map[string]any)
				if !ok {
					return fmt.Errorf("view %q section %d must be an object", vp, si)
				}
				if col, ok := sm["column"]; ok && col != nil {
					if n, ok := asIntStrict(col); !ok || n < 1 || n > 4 {
						return fmt.Errorf("view %q section %d column must be 1 to 4", vp, si)
					}
				}
				if span, ok := sm["column_span"]; ok && span != nil {
					if n, ok := asIntStrict(span); !ok || n < 1 || n > 4 {
						return fmt.Errorf("view %q section %d column_span must be 1 to 4", vp, si)
					}
				}
				if cards, ok := sm["cards"]; ok && cards != nil {
					if err := validateCardList(cards, fmt.Sprintf("view %q section %d", vp, si)); err != nil {
						return err
					}
				}
			}
		}
		if hdr, exists := vm["header"]; exists && hdr != nil {
			if err := validateCardList(hdr, fmt.Sprintf("view %q header", vp)); err != nil {
				return err
			}
		}
		if ftr, exists := vm["footer"]; exists && ftr != nil {
			if err := validateCardList(ftr, fmt.Sprintf("view %q footer", vp)); err != nil {
				return err
			}
		}
	}

	if docks, exists := m["docks"]; exists && docks != nil {
		dockList, ok := docks.([]any)
		if !ok {
			return errors.New("docks must be a list")
		}
		for di, ditem := range dockList {
			dm, ok := ditem.(map[string]any)
			if !ok {
				return fmt.Errorf("dock %d must be an object", di)
			}
			edge, _ := dm["edge"].(string)
			switch edge {
			case "left", "right", "top", "bottom":
			default:
				return fmt.Errorf("dock %d edge must be left, right, top or bottom", di)
			}
			if style, ok := dm["style"].(string); ok && style != "" && style != "floating" && style != "flat" {
				return fmt.Errorf("dock %d style must be floating or flat", di)
			}
			if sz, ok := dm["size"]; ok && sz != nil {
				if n, ok := asFloat(sz); !ok || n <= 0 || n > 600 {
					return fmt.Errorf("dock %d size must be positive", di)
				}
			}
			if cards, ok := dm["cards"]; ok && cards != nil {
				if err := validateCardList(cards, fmt.Sprintf("dock %d", di)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validateCardList(v any, where string) error {
	list, ok := v.([]any)
	if !ok {
		return fmt.Errorf("%s cards must be a list", where)
	}
	for i, c := range list {
		cm, ok := c.(map[string]any)
		if !ok {
			return fmt.Errorf("%s card %d must be an object", where, i)
		}
		if tp, _ := cm["type"].(string); strings.TrimSpace(tp) == "" {
			return fmt.Errorf("%s card %d missing type", where, i)
		}
	}
	return nil
}

// ValidSlug reports whether s is a valid dashboard or view path slug.
func ValidSlug(s string) bool {
	return slugRe.MatchString(s)
}

// Raw returns a deep copy of the document's raw JSON map.
func (d *Doc) Raw() map[string]any {
	if d == nil {
		return nil
	}
	return deepCloneMap(d.raw)
}

// Rev returns the 12-hex-character SHA-1 revision of the canonical document.
func (d *Doc) Rev() string {
	if d == nil {
		return ""
	}
	return d.rev
}

// Serialize encodes the document as formatted JSON preserving all fields verbatim.
func (d *Doc) Serialize() ([]byte, error) {
	if d == nil {
		return nil, errors.New("nil document")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(d.raw); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (d *Doc) Schema() int {
	n, _ := asIntStrict(d.raw["schema"])
	return n
}

func (d *Doc) ID() string    { return strField(d.raw, "id") }
func (d *Doc) Path() string  { return strField(d.raw, "path") }
func (d *Doc) Title() string { return strField(d.raw, "title") }
func (d *Doc) Icon() string  { return strField(d.raw, "icon") }

// Theme returns the parsed ThemeConfig (supporting both plain string and object forms).
func (d *Doc) Theme() ThemeConfig {
	tc := ThemeConfig{ID: "default"}
	switch tv := d.raw["theme"].(type) {
	case string:
		if tv != "" {
			tc.ID = tv
		}
	case map[string]any:
		if id := strField(tv, "id"); id != "" {
			tc.ID = id
		}
		tc.Mode = strField(tv, "mode")
		tc.Background = strField(tv, "background")
		tc.Color = strField(tv, "color")
		tc.Image = strField(tv, "image")
		if v, ok := asFloat(tv["ui_scale"]); ok && v > 0 {
			tc.UIScale = v
		}
		if v, ok := asFloat(tv["text_scale"]); ok && v > 0 {
			tc.TextScale = v
		}
	}
	return tc
}

// CreatedSize returns the logical screen size recorded when the dashboard was created.
func (d *Doc) CreatedSize() (Size, bool) {
	m, ok := d.raw["created_size"].(map[string]any)
	if !ok {
		return Size{}, false
	}
	w, okW := asIntStrict(m["width"])
	h, okH := asIntStrict(m["height"])
	if !okW || !okH || w <= 0 || h <= 0 {
		return Size{}, false
	}
	return Size{Width: w, Height: h}, true
}

// ViewRef is a read-only view accessor over the raw view map.
type ViewRef struct {
	Index int
	Raw   map[string]any
}

func (v ViewRef) Path() string  { return strField(v.Raw, "path") }
func (v ViewRef) Title() string { return strField(v.Raw, "title") }
func (v ViewRef) Icon() string  { return strField(v.Raw, "icon") }

// MaxColumns resolves max_columns for a given viewport width (handling "auto": 2 <= 1024 px, 3 above).
func (v ViewRef) MaxColumns(viewportW int) int {
	switch mc := v.Raw["max_columns"].(type) {
	case string:
		if mc == "auto" {
			if viewportW <= 1024 {
				return 2
			}
			return 3
		}
	default:
		if n, ok := asIntStrict(mc); ok && n >= 1 && n <= 4 {
			return n
		}
	}
	return 4
}

// ColumnWeights returns normalized positive column weights summing to 1.0 of length cols.
// When saved column_widths has a different length than the effective column count (e.g. a 2-column
// saved split viewed at 3 columns or collapsed to 1), falls back to equal weights instead of distorting.
func (v ViewRef) ColumnWeights(cols int) []float64 {
	if cols < 1 {
		cols = 1
	}
	out := make([]float64, cols)
	rawW, _ := v.Raw["column_widths"].([]any)
	if len(rawW) != cols {
		for i := range out {
			out[i] = 1.0 / float64(cols)
		}
		return out
	}
	var sum float64
	for i := 0; i < cols; i++ {
		w := 1.0
		if f, ok := asFloat(rawW[i]); ok && f > 0 {
			w = f
		}
		out[i] = w
		sum += w
	}
	if sum <= 0 {
		for i := range out {
			out[i] = 1.0 / float64(cols)
		}
		return out
	}
	for i := range out {
		out[i] /= sum
	}
	return out
}

// Margins returns view margins (default 8 on all sides).
func (v ViewRef) Margins() Margins {
	m := Margins{Top: 8, Right: 8, Bottom: 8, Left: 8}
	rm, ok := v.Raw["margins"].(map[string]any)
	if !ok {
		return m
	}
	if n, ok := asIntStrict(rm["top"]); ok && n >= 0 {
		m.Top = n
	}
	if n, ok := asIntStrict(rm["right"]); ok && n >= 0 {
		m.Right = n
	}
	if n, ok := asIntStrict(rm["bottom"]); ok && n >= 0 {
		m.Bottom = n
	}
	if n, ok := asIntStrict(rm["left"]); ok && n >= 0 {
		m.Left = n
	}
	return m
}

func (v ViewRef) Header() []map[string]any { return mapSlice(v.Raw["header"]) }
func (v ViewRef) Footer() []map[string]any { return mapSlice(v.Raw["footer"]) }
func (v ViewRef) Visibility() []any        { list, _ := v.Raw["visibility"].([]any); return list }

// SectionRef is a read-only accessor over a view section.
type SectionRef struct {
	ViewPath string
	Index    int
	Raw      map[string]any
}

func (s SectionRef) ID() string {
	if id := strField(s.Raw, "id"); id != "" {
		return id
	}
	return fmt.Sprintf("%s/s%d", s.ViewPath, s.Index)
}

func (s SectionRef) Column() int {
	if n, ok := asIntStrict(s.Raw["column"]); ok && n >= 1 && n <= 4 {
		return n
	}
	return 0 // auto placement
}

func (s SectionRef) ColumnSpan() int {
	if n, ok := asIntStrict(s.Raw["column_span"]); ok && n >= 1 && n <= 4 {
		return n
	}
	return 1
}

func (s SectionRef) Cards() []map[string]any { return mapSlice(s.Raw["cards"]) }
func (s SectionRef) Visibility() []any       { list, _ := s.Raw["visibility"].([]any); return list }

// Sections returns the view's sections.
func (v ViewRef) Sections() []SectionRef {
	raws := mapSlice(v.Raw["sections"])
	out := make([]SectionRef, len(raws))
	vp := v.Path()
	for i, rm := range raws {
		out[i] = SectionRef{ViewPath: vp, Index: i, Raw: rm}
	}
	return out
}

// DockRef is a read-only accessor over a dashboard dock.
type DockRef struct {
	Index int
	Raw   map[string]any
}

func (dk DockRef) ID() string {
	if id := strField(dk.Raw, "id"); id != "" {
		return id
	}
	return fmt.Sprintf("dock%d", dk.Index)
}

func (dk DockRef) Edge() string { return strField(dk.Raw, "edge") }

func (dk DockRef) Size() int {
	if n, ok := asIntStrict(dk.Raw["size"]); ok && n > 0 {
		return n
	}
	return 64
}

func (dk DockRef) Style() string {
	if s := strField(dk.Raw, "style"); s == "flat" {
		return "flat"
	}
	return "floating"
}

func (dk DockRef) Cards() []map[string]any { return mapSlice(dk.Raw["cards"]) }

// Views returns all views in document order.
func (d *Doc) Views() []ViewRef {
	raws := mapSlice(d.raw["views"])
	out := make([]ViewRef, len(raws))
	for i, rm := range raws {
		out[i] = ViewRef{Index: i, Raw: rm}
	}
	return out
}

// View finds a view by path or decimal index string; empty path returns the first view.
func (d *Doc) View(path string) (ViewRef, bool) {
	views := d.Views()
	if len(views) == 0 {
		return ViewRef{}, false
	}
	if path == "" {
		return views[0], true
	}
	for i, v := range views {
		if v.Path() == path || strconv.Itoa(i) == path {
			return v, true
		}
	}
	return ViewRef{}, false
}

// Docks returns all docks in document order.
func (d *Doc) Docks() []DockRef {
	raws := mapSlice(d.raw["docks"])
	out := make([]DockRef, len(raws))
	for i, rm := range raws {
		out[i] = DockRef{Index: i, Raw: rm}
	}
	return out
}

// CardID returns a card's explicit id or a deterministic positional fallback.
func CardID(containerPrefix string, idx int, card map[string]any) string {
	if id := strField(card, "id"); id != "" {
		return id
	}
	return fmt.Sprintf("%s/%d", containerPrefix, idx)
}

// Blank builds a valid blank dashboard whose only card is a heading carrying the title.
func Blank(title, path string, width, height int) (*Doc, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "Dashboard"
	}
	if !ValidSlug(path) {
		path = Slug(title)
	}
	m := map[string]any{
		"schema": SchemaVersion,
		"id":     path,
		"path":   path,
		"title":  title,
		"theme":  map[string]any{"id": "default"},
		"views": []any{
			map[string]any{
				"path":  "main",
				"title": title,
				"sections": []any{
					map[string]any{
						"cards": []any{
							map[string]any{
								"type":    "heading",
								"heading": title,
							},
						},
					},
				},
			},
		},
	}
	if width > 0 && height > 0 {
		m["created_size"] = map[string]any{"width": width, "height": height}
	}
	return FromMap(m)
}

// ReferencedEntities returns the deduplicated sorted set of HA entity IDs referenced anywhere in
// the document (cards, visibility conditions, docks, and hardcoded sun.sun for clock-weather).
func (d *Doc) ReferencedEntities() []string {
	if d == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, v := range d.Views() {
		collectViewEntities(v, seen)
	}
	for _, dk := range d.Docks() {
		for _, c := range dk.Cards() {
			collectCardEntities(c, seen)
		}
	}
	return sortedKeys(seen)
}

// ViewEntities returns the deduplicated sorted entity IDs needed by one view plus all docks.
func (d *Doc) ViewEntities(viewPath string) []string {
	if d == nil {
		return nil
	}
	seen := map[string]bool{}
	if v, ok := d.View(viewPath); ok {
		collectViewEntities(v, seen)
	}
	for _, dk := range d.Docks() {
		for _, c := range dk.Cards() {
			collectCardEntities(c, seen)
		}
	}
	return sortedKeys(seen)
}

func collectViewEntities(v ViewRef, seen map[string]bool) {
	collectVisibilityEntities(v.Visibility(), "", seen)
	for _, c := range v.Header() {
		collectCardEntities(c, seen)
	}
	for _, c := range v.Footer() {
		collectCardEntities(c, seen)
	}
	for _, s := range v.Sections() {
		collectVisibilityEntities(s.Visibility(), "", seen)
		for _, c := range s.Cards() {
			collectCardEntities(c, seen)
		}
	}
}

func collectCardEntities(c map[string]any, seen map[string]bool) {
	add := func(id string) {
		id = strings.TrimSpace(id)
		if isStrictEntityID(id) {
			seen[id] = true
		}
	}
	own := strField(c, "entity")
	add(own)
	add(strField(c, "image_entity"))
	add(strField(c, "toggle_entity"))
	add(strField(c, "temperature_sensor"))
	if strField(c, "type") == "clock-weather" {
		seen["sun.sun"] = true
	}
	if scenes, ok := c["scenes"].([]any); ok {
		for _, s := range scenes {
			if id, ok := s.(string); ok {
				add(id)
			} else if sm, ok := s.(map[string]any); ok {
				add(strField(sm, "entity"))
			}
		}
	}
	if rows, ok := c["entities"].([]any); ok {
		for _, r := range rows {
			switch rv := r.(type) {
			case string:
				add(rv)
			case map[string]any:
				add(strField(rv, "entity"))
				add(strField(rv, "entity_id"))
			}
		}
	}
	if badges, ok := c["badges"].([]any); ok {
		for _, b := range badges {
			switch bv := b.(type) {
			case string:
				add(bv)
			case map[string]any:
				add(strField(bv, "entity"))
				if vis, ok := bv["visibility"].([]any); ok {
					collectVisibilityEntities(vis, strField(bv, "entity"), seen)
				}
			}
		}
	}
	if vis, ok := c["visibility"].([]any); ok {
		collectVisibilityEntities(vis, own, seen)
	}
	if cards, ok := c["cards"].([]any); ok {
		for _, sub := range cards {
			if sm, ok := sub.(map[string]any); ok {
				collectCardEntities(sm, seen)
			}
		}
	}
}

func collectVisibilityEntities(conds []any, ownEntity string, seen map[string]bool) {
	for _, raw := range conds {
		cm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if e := strField(cm, "entity"); isStrictEntityID(e) {
			seen[e] = true
		} else if e := strField(cm, "entity_id"); isStrictEntityID(e) {
			seen[e] = true
		} else if isStrictEntityID(ownEntity) {
			cond := strField(cm, "condition")
			if cond == "state" || cond == "numeric_state" {
				seen[ownEntity] = true
			}
		}
		if nested, ok := cm["conditions"].([]any); ok {
			collectVisibilityEntities(nested, ownEntity, seen)
		}
	}
}

// Slug transliterates Latin diacritics and Cyrillic scripts into a valid dashboard slug.
func Slug(s string) string {
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if tr, ok := translitTable[r]; ok {
			for _, cr := range tr {
				if (cr >= 'a' && cr <= 'z') || (cr >= '0' && cr <= '9') {
					b.WriteRune(cr)
					prevDash = false
				}
			}
			continue
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if unicode.IsSpace(r) || r == '-' || r == '_' || r == '/' || r == '.' {
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "dashboard"
	}
	if len(out) > 64 {
		out = strings.TrimRight(out[:64], "-")
		if out == "" {
			return "dashboard"
		}
	}
	return out
}

// UniquePath returns a slug not present in existing, appending -2, -3, ... on collision.
func UniquePath(base string, existing []string) string {
	slug := Slug(base)
	taken := make(map[string]bool, len(existing))
	for _, e := range existing {
		taken[strings.ToLower(e)] = true
	}
	if !taken[slug] {
		return slug
	}
	for n := 2; ; n++ {
		suffix := "-" + strconv.Itoa(n)
		prefix := slug
		if len(prefix)+len(suffix) > 64 {
			prefix = strings.TrimRight(prefix[:64-len(suffix)], "-")
		}
		cand := prefix + suffix
		if !taken[cand] {
			return cand
		}
	}
}

var translitTable = map[rune]string{
	// Latin diacritics
	'á': "a", 'à': "a", 'â': "a", 'ä': "a", 'ã': "a", 'å': "a", 'ā': "a", 'ă': "a", 'ą': "a",
	'æ': "ae", 'ç': "c", 'ć': "c", 'ĉ': "c", 'č': "c", 'ď': "d", 'đ': "d",
	'é': "e", 'è': "e", 'ê': "e", 'ë': "e", 'ē': "e", 'ĕ': "e", 'ė': "e", 'ę': "e", 'ě': "e",
	'ğ': "g", 'ĝ': "g", 'ġ': "g", 'ģ': "g", 'ĥ': "h", 'ħ': "h",
	'í': "i", 'ì': "i", 'î': "i", 'ï': "i", 'ĩ': "i", 'ī': "i", 'į': "i", 'ı': "i",
	'ĵ': "j", 'ķ': "k", 'ĺ': "l", 'ļ': "l", 'ľ': "l", 'ł': "l",
	'ñ': "n", 'ń': "n", 'ņ': "n", 'ň': "n",
	'ó': "o", 'ò': "o", 'ô': "o", 'ö': "o", 'õ': "o", 'ø': "o", 'ō': "o", 'ő': "o", 'œ': "oe",
	'ŕ': "r", 'ŗ': "r", 'ř': "r",
	'ś': "s", 'ŝ': "s", 'ş': "s", 'š': "s", 'ș': "s", 'ß': "ss",
	'ţ': "t", 'ť': "t", 'ŧ': "t", 'ț': "t",
	'ú': "u", 'ù': "u", 'û': "u", 'ü': "u", 'ũ': "u", 'ū': "u", 'ŭ': "u", 'ů': "u", 'ű': "u", 'ų': "u",
	'ŵ': "w", 'ý': "y", 'ÿ': "y", 'ŷ': "y",
	'ź': "z", 'ż': "z", 'ž': "z",
	// Cyrillic
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "yo", 'ж': "zh",
	'з': "z", 'и': "i", 'й': "y", 'к': "k", 'л': "l", 'м': "m", 'н': "n", 'о': "o",
	'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u", 'ф': "f", 'х': "kh", 'ц': "ts",
	'ч': "ch", 'ш': "sh", 'щ': "shch", 'ъ': "", 'ы': "y", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya",
	'є': "ye", 'і': "i", 'ї': "yi", 'ґ': "g", 'ў': "u",
}

// Helper utilities

func strField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func mapSlice(v any) []map[string]any {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func asIntStrict(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		if n < math.MinInt32 || n > math.MaxInt32 {
			return 0, false
		}
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < math.MinInt32 || n > math.MaxInt32 {
			return 0, false
		}
		return int(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			if i < math.MinInt32 || i > math.MaxInt32 {
				return 0, false
			}
			return int(i), true
		}
		if f, err := n.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f && f >= math.MinInt32 && f <= math.MaxInt32 {
			return int(f), true
		}
	}
	return 0, false
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

func deepCloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCloneValue(v)
	}
	return out
}

func deepCloneSlice(s []any) []any {
	if len(s) == 0 {
		return []any{}
	}
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = deepCloneValue(v)
	}
	return out
}

func deepCloneValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return deepCloneMap(tv)
	case []any:
		return deepCloneSlice(tv)
	case json.Number:
		return normalizeNumber(tv)
	case float64:
		return normalizeFloat(tv)
	default:
		return tv
	}
}

func normalizeNumbers(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[k] = normalizeNumbers(val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, val := range tv {
			out[i] = normalizeNumbers(val)
		}
		return out
	case json.Number:
		return normalizeNumber(tv)
	case float64:
		return normalizeFloat(tv)
	default:
		return tv
	}
}

func normalizeNumber(n json.Number) any {
	if i, err := n.Int64(); err == nil {
		if i >= math.MinInt32 && i <= math.MaxInt32 {
			return int(i)
		}
		return i
	}
	if f, err := n.Float64(); err == nil {
		return normalizeFloat(f)
	}
	return n.String()
}

func normalizeFloat(f float64) any {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	if f == 0 {
		return 0
	}
	if math.Trunc(f) == f {
		if f >= math.MinInt32 && f <= math.MaxInt32 {
			return int(f)
		}
		if f >= -9007199254740992 && f <= 9007199254740992 {
			return int64(f)
		}
	}
	return f
}

func isStrictEntityID(s string) bool {
	return entityIDRe.MatchString(s)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
