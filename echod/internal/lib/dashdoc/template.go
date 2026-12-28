package dashdoc

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// CatalogEntity describes a Home Assistant entity for template slot filling and export/import.
type CatalogEntity struct {
	EntityID         string         `json:"entity_id"`
	Domain           string         `json:"domain"`
	State            string         `json:"state"`
	FriendlyName     string         `json:"friendly_name"`
	DeviceClass      string         `json:"device_class,omitempty"`
	Numeric          bool           `json:"numeric,omitempty"`
	AreaID           string         `json:"area_id,omitempty"`
	AreaName         string         `json:"area_name,omitempty"`
	Category         string         `json:"category,omitempty"` // "" | "diagnostic" | "config"
	Hidden           bool           `json:"hidden,omitempty"`
	UnavailableSince *time.Time     `json:"unavailable_since,omitempty"`
	LastTriggered    *time.Time     `json:"last_triggered,omitempty"`
	Attributes       map[string]any `json:"attributes,omitempty"`
}

// SlotSpec describes what kind of entities a template slot wants.
type SlotSpec struct {
	Domain      []string `json:"domain"`
	DeviceClass string   `json:"device_class,omitempty"`
	Numeric     *bool    `json:"numeric,omitempty"`
	Count       int      `json:"count,omitempty"`      // 1..48 (default 1)
	Prefer      []string `json:"prefer,omitempty"`     // words boosting score
	Demote      []string `json:"demote,omitempty"`     // words penalizing score on entity_id/friendly_name
	Avoid       []string `json:"avoid,omitempty"`      // words penalizing/filtering
	Match       []string `json:"match,omitempty"`      // required substring words (any)
	Recent      bool     `json:"recent,omitempty"`     // prefer recently triggered/used
	Diagnostic  bool     `json:"diagnostic,omitempty"` // include diagnostic/config entities
	Unique      bool     `json:"unique,omitempty"`     // do not reuse across unique slots
}

// Template is a dashboard template with entity slot definitions.
type Template struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	Description  string              `json:"description"`
	ScreenWidth  int                 `json:"screen_width"`
	ScreenHeight int                 `json:"screen_height"`
	Skin         string              `json:"skin,omitempty"`
	Slots        map[string]SlotSpec `json:"slots"`
	Document     map[string]any      `json:"document"`
}

// FillOptions controls template instantiation.
type FillOptions struct {
	Title        string
	Path         string
	ExistingPath []string
	ScreenWidth  int
	ScreenHeight int
	Now          time.Time
}

const unavailableTolerance = 15 * time.Minute

// FillTemplate instantiates tpl against catalog into a validated Doc.
func FillTemplate(tpl Template, catalog []CatalogEntity, opts FillOptions) (*Doc, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	w := opts.ScreenWidth
	if w <= 0 {
		w = tpl.ScreenWidth
	}
	if w <= 0 {
		w = 1280
	}
	h := opts.ScreenHeight
	if h <= 0 {
		h = tpl.ScreenHeight
	}
	if h <= 0 {
		h = 800
	}

	byID := make(map[string]CatalogEntity, len(catalog))
	for _, e := range catalog {
		if e.Domain == "" {
			if dom, _, ok := strings.Cut(e.EntityID, "."); ok {
				e.Domain = dom
			}
		}
		byID[e.EntityID] = e
	}

	filled := resolveSlots(tpl.Slots, catalog, now)

	docMap := deepCloneMap(tpl.Document)
	docMap["schema"] = SchemaVersion
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = tpl.Name
	}
	if title == "" {
		title = "Home"
	}
	path := opts.Path
	if !ValidSlug(path) {
		path = UniquePath(title, opts.ExistingPath)
	}
	docMap["id"] = path
	docMap["path"] = path
	docMap["title"] = title
	docMap["created_size"] = map[string]any{"width": w, "height": h}
	if _, hasTheme := docMap["theme"]; !hasTheme {
		skin := tpl.Skin
		if skin == "" {
			skin = "default"
		}
		docMap["theme"] = map[string]any{"id": skin}
	}

	// Expand views & prune empty cards/sections/views.
	rawViews, _ := docMap["views"].([]any)
	var outViews []any
	for _, rv := range rawViews {
		vm, ok := rv.(map[string]any)
		if !ok {
			continue
		}
		expanded := expandView(vm, filled, byID, w, h)
		if expanded != nil {
			outViews = append(outViews, expanded)
		}
	}
	if len(outViews) == 0 {
		// Fall back to a valid blank view if the home had zero matching entities.
		outViews = []any{
			map[string]any{
				"path":  "main",
				"title": title,
				"sections": []any{
					map[string]any{
						"cards": []any{
							map[string]any{"type": "heading", "heading": title},
						},
					},
				},
			},
		}
	}
	docMap["views"] = outViews

	// Expand docks & sync navigation cards to surviving views.
	if rawDocks, ok := docMap["docks"].([]any); ok {
		var outDocks []any
		for _, rd := range rawDocks {
			dm, ok := rd.(map[string]any)
			if !ok {
				continue
			}
			cards, _ := dm["cards"].([]any)
			expCards := expandCards(cards, filled, byID, nil)
			if len(expCards) > 0 {
				dm["cards"] = expCards
				outDocks = append(outDocks, dm)
			}
		}
		if len(outDocks) > 0 {
			docMap["docks"] = outDocks
		} else {
			delete(docMap, "docks")
		}
	}
	pruneNavToExistingViews(docMap)
	return FromMap(docMap)
}

func resolveSlots(slots map[string]SlotSpec, catalog []CatalogEntity, now time.Time) map[string][]string {
	keys := make([]string, 0, len(slots))
	for k := range slots {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	usedUnique := map[string]bool{}
	out := make(map[string][]string, len(slots))

	for _, name := range keys {
		spec := slots[name]
		count := spec.Count
		if count <= 0 {
			count = 1
		}
		if count > 48 {
			count = 48
		}

		type scored struct {
			ent   CatalogEntity
			score int
		}
		var cands []scored
		for _, e := range catalog {
			if e.Hidden {
				continue
			}
			if !spec.Diagnostic && (e.Category == "diagnostic" || e.Category == "config") {
				continue
			}
			if spec.Unique && usedUnique[e.EntityID] {
				continue
			}
			if !matchesDomain(e, spec.Domain) {
				continue
			}
			if spec.DeviceClass != "" && !strings.EqualFold(e.DeviceClass, spec.DeviceClass) {
				continue
			}
			if spec.Numeric != nil && e.Numeric != *spec.Numeric {
				continue
			}
			if isLongUnavailable(e, now) {
				continue
			}
			hay := strings.ToLower(e.EntityID + " " + e.FriendlyName + " " + e.AreaName)
			if len(spec.Match) > 0 && !containsAny(hay, spec.Match) {
				continue
			}
			if containsAny(hay, spec.Avoid) {
				continue
			}

			sc := 0
			for _, p := range spec.Prefer {
				if p != "" && strings.Contains(hay, strings.ToLower(p)) {
					sc += 100
				}
			}
			idNameHay := strings.ToLower(e.EntityID + " " + e.FriendlyName)
			for _, dm := range spec.Demote {
				if dm != "" && strings.Contains(idNameHay, strings.ToLower(dm)) {
					sc -= 200
				}
			}
			if e.AreaName != "" || e.AreaID != "" {
				sc += 40
			}
			if spec.Recent {
				if ts := entityRecency(e); !ts.IsZero() {
					ageHrs := int(now.Sub(ts).Hours())
					if ageHrs < 0 {
						ageHrs = 0
					}
					if ageHrs < 720 {
						sc += 80 - min(79, ageHrs/10)
					}
				}
			}
			if e.State != "unavailable" && e.State != "unknown" {
				sc += 10
			}
			cands = append(cands, scored{ent: e, score: sc})
		}

		sort.SliceStable(cands, func(i, j int) bool {
			if cands[i].score != cands[j].score {
				return cands[i].score > cands[j].score
			}
			if cands[i].ent.AreaName != cands[j].ent.AreaName {
				return strings.ToLower(cands[i].ent.AreaName) < strings.ToLower(cands[j].ent.AreaName)
			}
			return strings.ToLower(cands[i].ent.FriendlyName) < strings.ToLower(cands[j].ent.FriendlyName)
		})

		n := min(count, len(cands))
		picked := make([]string, 0, n)
		for i := 0; i < n; i++ {
			id := cands[i].ent.EntityID
			picked = append(picked, id)
			if spec.Unique {
				usedUnique[id] = true
			}
		}
		out[name] = picked
	}
	return out
}

func matchesDomain(e CatalogEntity, domains []string) bool {
	if len(domains) == 0 {
		return true
	}
	dom := e.Domain
	if dom == "" {
		dom, _, _ = strings.Cut(e.EntityID, ".")
	}
	for _, d := range domains {
		if strings.EqualFold(dom, d) {
			return true
		}
	}
	return false
}

func isLongUnavailable(e CatalogEntity, now time.Time) bool {
	if e.State != "unavailable" {
		return false
	}
	if e.UnavailableSince == nil {
		return false
	}
	return now.Sub(*e.UnavailableSince) > unavailableTolerance
}

func entityRecency(e CatalogEntity) time.Time {
	if e.LastTriggered != nil {
		return *e.LastTriggered
	}
	if e.Domain == "scene" {
		if t, err := time.Parse(time.RFC3339, e.State); err == nil {
			return t
		}
	}
	return time.Time{}
}

func containsAny(hay string, words []string) bool {
	for _, w := range words {
		if w != "" && strings.Contains(hay, strings.ToLower(w)) {
			return true
		}
	}
	return false
}

func expandView(vm map[string]any, filled map[string][]string, byID map[string]CatalogEntity, w, h int) map[string]any {
	out := deepCloneMap(vm)
	if mc, ok := out["max_columns"].(string); ok && mc == "auto" {
		if w <= 1024 {
			out["max_columns"] = 2
		} else {
			out["max_columns"] = 3
		}
	}
	fit, _ := out["fit"].(bool)
	delete(out, "fit")

	if hdr, ok := out["header"].([]any); ok {
		if exp := expandCards(hdr, filled, byID, nil); len(exp) > 0 {
			out["header"] = exp
		} else {
			delete(out, "header")
		}
	}
	if ftr, ok := out["footer"].([]any); ok {
		if exp := expandCards(ftr, filled, byID, nil); len(exp) > 0 {
			out["footer"] = exp
		} else {
			delete(out, "footer")
		}
	}

	rawSecs, _ := out["sections"].([]any)
	var outSecs []any
	for _, rs := range rawSecs {
		sm, ok := rs.(map[string]any)
		if !ok {
			continue
		}
		outSecs = append(outSecs, expandSection(sm, filled, byID)...)
	}

	if fit && len(outSecs) > 0 {
		outSecs = fitSectionsToScreen(outSecs, w, h)
	}

	if len(outSecs) == 0 && len(mapSlice(out["header"])) == 0 && len(mapSlice(out["footer"])) == 0 {
		return nil
	}
	out["sections"] = outSecs
	return out
}

func expandSection(sm map[string]any, filled map[string][]string, byID map[string]CatalogEntity) []any {
	if fe, ok := sm["for_each"].(map[string]any); ok {
		return expandSectionForEach(sm, fe, filled, byID)
	}
	rawCards, _ := sm["cards"].([]any)
	cards := expandCards(rawCards, filled, byID, nil)
	if !sectionHasContent(cards) {
		return nil
	}
	sec := deepCloneMap(sm)
	sec["cards"] = cards
	return []any{sec}
}

func expandSectionForEach(sm, fe map[string]any, filled map[string][]string, byID map[string]CatalogEntity) []any {
	slotRef := strings.TrimPrefix(strField(fe, "slot"), "@")
	ids := sliceRange(filled[slotRef], fe)
	groupBy := strField(fe, "group_by")
	baseSec := deepCloneMap(sm)
	delete(baseSec, "for_each")

	if groupBy == "area" {
		type areaGroup struct {
			name string
			ids  []string
		}
		order := []string{}
		groups := map[string]*areaGroup{}
		for _, id := range ids {
			an := byID[id].AreaName
			if an == "" {
				an = "Other"
			}
			if _, ok := groups[an]; !ok {
				order = append(order, an)
				groups[an] = &areaGroup{name: an}
			}
			groups[an].ids = append(groups[an].ids, id)
		}
		var out []any
		for _, an := range order {
			g := groups[an]
			vars := map[string]any{
				"@area":  g.name,
				"@group": g.ids,
				"@name":  g.name,
			}
			rawCards, _ := baseSec["cards"].([]any)
			cards := expandCards(rawCards, filled, byID, vars)
			if !sectionHasContent(cards) {
				continue
			}
			sec := deepCloneMap(baseSec)
			sec["cards"] = cards
			out = append(out, sec)
		}
		return out
	}

	var out []any
	for _, id := range ids {
		e := byID[id]
		vars := map[string]any{
			"@item": id,
			"@name": firstNonEmpty(e.FriendlyName, id),
			"@area": e.AreaName,
		}
		rawCards, _ := baseSec["cards"].([]any)
		cards := expandCards(rawCards, filled, byID, vars)
		if !sectionHasContent(cards) {
			continue
		}
		sec := deepCloneMap(baseSec)
		sec["cards"] = cards
		out = append(out, sec)
	}
	return out
}

func expandCards(rawCards []any, filled map[string][]string, byID map[string]CatalogEntity, vars map[string]any) []any {
	var out []any
	for _, rc := range rawCards {
		cm, ok := rc.(map[string]any)
		if !ok {
			continue
		}
		if fe, ok := cm["for_each"].(map[string]any); ok {
			slotRef := strings.TrimPrefix(strField(fe, "slot"), "@")
			var ids []string
			if slotRef == "group" && vars != nil {
				if g, ok := vars["@group"].([]string); ok {
					ids = sliceRange(g, fe)
				}
			} else {
				ids = sliceRange(filled[slotRef], fe)
			}
			tplCard := deepCloneMap(cm)
			delete(tplCard, "for_each")
			for _, id := range ids {
				e := byID[id]
				itemVars := copyVars(vars)
				itemVars["@item"] = id
				itemVars["@name"] = firstNonEmpty(e.FriendlyName, id)
				itemVars["@area"] = e.AreaName
				if resolved, keep := resolveValue(tplCard, filled, itemVars); keep {
					if m, ok := resolved.(map[string]any); ok {
						out = append(out, m)
					}
				}
			}
			continue
		}
		if resolved, keep := resolveValue(cm, filled, vars); keep {
			if m, ok := resolved.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

func resolveValue(v any, filled map[string][]string, vars map[string]any) (any, bool) {
	switch tv := v.(type) {
	case string:
		if strings.HasPrefix(tv, "@") {
			if vars != nil {
				if val, ok := vars[tv]; ok {
					switch sv := val.(type) {
					case string:
						if sv == "" {
							return nil, false
						}
						return sv, true
					case []string:
						if len(sv) == 0 {
							return nil, false
						}
						res := make([]any, len(sv))
						for i, s := range sv {
							res[i] = s
						}
						return res, true
					default:
						return val, true
					}
				}
			}
			ref := tv[1:]
			if slotName, idxStr, hasDot := strings.Cut(ref, "."); hasDot {
				idx, err := strconv.Atoi(idxStr)
				if err != nil {
					return tv, true
				}
				list := filled[slotName]
				if idx < 0 || idx >= len(list) {
					return nil, false
				}
				return list[idx], true
			}
			list, exists := filled[ref]
			if !exists || len(list) == 0 {
				return nil, false
			}
			res := make([]any, len(list))
			for i, s := range list {
				res[i] = s
			}
			return res, true
		}
		return tv, true
	case []any:
		var out []any
		hadRef := false
		for _, elem := range tv {
			if s, ok := elem.(string); ok && strings.HasPrefix(s, "@") {
				hadRef = true
			}
			rv, ok := resolveValue(elem, filled, vars)
			if !ok {
				continue
			}
			if slice, isSlice := rv.([]any); isSlice {
				out = append(out, slice...)
			} else {
				out = append(out, rv)
			}
		}
		if hadRef && len(out) == 0 {
			return nil, false
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			rv, ok := resolveValue(val, filled, vars)
			if !ok {
				// A card/object referencing a missing slot is dropped unless the field is optional.
				if isOptionalRefKey(k) {
					continue
				}
				return nil, false
			}
			out[k] = rv
		}
		return out, true
	default:
		return tv, true
	}
}

func isOptionalRefKey(k string) bool {
	return k == "temperature_sensor" || k == "image_entity" || k == "toggle_entity"
}

func sectionHasContent(cards []any) bool {
	if len(cards) == 0 {
		return false
	}
	for _, rc := range cards {
		if cm, ok := rc.(map[string]any); ok && strField(cm, "type") != "heading" {
			return true
		}
	}
	return false
}

func fitSectionsToScreen(secs []any, w, h int) []any {
	// Estimate row budget (~64px per grid row + dock/margin allowance) and trim excess cards.
	maxRows := max(4, (h-96)/56)
	var out []any
	for _, rs := range secs {
		sm, _ := rs.(map[string]any)
		cards, _ := sm["cards"].([]any)
		var kept []any
		colUsed, rowsUsed, rowH := 0, 0, 0
		for _, rc := range cards {
			cm, _ := rc.(map[string]any)
			spec := CardGrid(cm)
			r := max(1, spec.Rows)
			if colUsed+spec.Columns > 12 {
				rowsUsed += rowH
				colUsed, rowH = 0, 0
			}
			if rowsUsed+max(rowH, r) > maxRows && len(kept) > 0 {
				break
			}
			kept = append(kept, cm)
			colUsed += spec.Columns
			if r > rowH {
				rowH = r
			}
			if colUsed >= 12 {
				rowsUsed += rowH
				colUsed, rowH = 0, 0
			}
		}
		if sectionHasContent(kept) {
			next := deepCloneMap(sm)
			next["cards"] = kept
			out = append(out, next)
		}
	}
	return out
}

func pruneNavToExistingViews(docMap map[string]any) {
	views := mapSlice(docMap["views"])
	valid := make(map[string]bool, len(views))
	for _, v := range views {
		valid[strField(v, "path")] = true
	}
	cleanCards := func(raw any) {
		list, _ := raw.([]any)
		for _, rc := range list {
			cm, ok := rc.(map[string]any)
			if !ok || strField(cm, "type") != "navigation" {
				continue
			}
			items, ok := cm["views"].([]any)
			if !ok {
				continue
			}
			kept := []any{}
			for _, it := range items {
				switch tv := it.(type) {
				case string:
					if valid[tv] {
						kept = append(kept, tv)
					}
				case map[string]any:
					if valid[strField(tv, "path")] || valid[strField(tv, "view")] {
						kept = append(kept, tv)
					}
				}
			}
			cm["views"] = kept
		}
	}
	for _, v := range views {
		cleanCards(v["header"])
		cleanCards(v["footer"])
		for _, s := range mapSlice(v["sections"]) {
			cleanCards(s["cards"])
		}
	}
	for _, dk := range mapSlice(docMap["docks"]) {
		cleanCards(dk["cards"])
	}
}

func sliceRange(ids []string, fe map[string]any) []string {
	skip := 0
	if n, ok := asIntStrict(fe["skip"]); ok && n > 0 {
		skip = n
	}
	if skip >= len(ids) {
		return nil
	}
	out := ids[skip:]
	if limit, ok := asIntStrict(fe["limit"]); ok && limit > 0 && limit < len(out) {
		out = out[:limit]
	}
	return out
}

func copyVars(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+4)
	for k, v := range m {
		out[k] = v
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func boolPtr(b bool) *bool { return &b }

// SharedSlots returns the default home-wide entity slot vocabulary used by built-in templates.
func SharedSlots() map[string]SlotSpec {
	return map[string]SlotSpec{
		"weather":  {Domain: []string{"weather"}, Count: 1},
		"climates": {Domain: []string{"climate"}, Count: 2, Unique: true},
		"temps": {
			Domain:      []string{"sensor"},
			DeviceClass: "temperature",
			Numeric:     boolPtr(true),
			Count:       2,
			Prefer:      []string{"temperature"},
			Demote:      []string{"dew", "apparent", "feels", "wind chill", "heat index", "cpu", "processor", "battery", "setpoint"},
			Unique:      true,
		},
		"humidity": {Domain: []string{"sensor"}, DeviceClass: "humidity", Numeric: boolPtr(true), Count: 2, Unique: true},
		"scenes":   {Domain: []string{"scene", "script"}, Count: 6, Recent: true, Unique: true},
		"lights":   {Domain: []string{"light"}, Count: 12, Avoid: []string{"backlight", "screen", "led_ring", "status_led"}, Unique: true},
		"fans":     {Domain: []string{"fan"}, Count: 4, Unique: true},
		"covers":   {Domain: []string{"cover"}, Count: 4, Unique: true},
		"camera":   {Domain: []string{"camera"}, Count: 1, Prefer: []string{"door", "front", "porch", "entry"}, Unique: true},
		"locks":    {Domain: []string{"lock"}, Count: 2, Unique: true},
		"people":   {Domain: []string{"person"}, Count: 3, Unique: true},
	}
}

// BuiltinTemplates returns the three built-in templates tailored to tablet, small (8"), and extra-small (5") screens.
func BuiltinTemplates() []Template {
	return []Template{
		makeBuiltinTemplate("tablet", "Wall Tablet", "Overview, Lights, and Climate for 1280x720+ wall panels", 1280, 720, "glass", 3, false),
		makeBuiltinTemplate("small", "Show 8 / Compact", "Balanced layout for 1280x800 smart displays", 1280, 800, "glass", 2, false),
		makeBuiltinTemplate("extra-small", "Show 5 / Small Screen", "Compact layout tuned for 960x480 screens", 960, 480, "default", 2, true),
	}
}

func makeBuiltinTemplate(id, name, desc string, w, h int, skin string, maxCols int, fit bool) Template {
	overviewSections := []any{
		map[string]any{
			"column": 1,
			"cards": []any{
				map[string]any{
					"type":   "clock-weather",
					"entity": "@weather.0",
				},
				map[string]any{
					"type":     "badges",
					"entities": "@people",
				},
				map[string]any{
					"type": "mini-media-player",
				},
			},
		},
		map[string]any{
			"column": 2,
			"cards": []any{
				map[string]any{"type": "heading", "heading": "Quick Controls"},
				map[string]any{
					"for_each": map[string]any{"slot": "lights", "limit": 4},
					"type":     "tile",
					"entity":   "@item",
					"features": []any{map[string]any{"type": "light-brightness"}},
				},
				map[string]any{
					"for_each": map[string]any{"slot": "scenes", "limit": 3},
					"type":     "button",
					"entity":   "@item",
					"name":     "@name",
				},
				map[string]any{
					"for_each": map[string]any{"slot": "locks", "limit": 2},
					"type":     "tile",
					"entity":   "@item",
				},
			},
		},
	}
	if maxCols >= 3 {
		overviewSections = append(overviewSections, map[string]any{
			"column": 3,
			"cards": []any{
				map[string]any{"type": "heading", "heading": "Home"},
				map[string]any{
					"type":   "picture-entity",
					"entity": "@camera.0",
				},
				map[string]any{
					"type":   "thermostat",
					"entity": "@climates.0",
				},
			},
		})
	}

	lightsSections := []any{
		map[string]any{
			"for_each": map[string]any{"slot": "lights", "group_by": "area"},
			"cards": []any{
				map[string]any{"type": "heading", "heading": "@area"},
				map[string]any{
					"for_each": map[string]any{"slot": "group"},
					"type":     "light",
					"entity":   "@item",
				},
			},
		},
	}

	climateSections := []any{
		map[string]any{
			"column": 1,
			"cards": []any{
				map[string]any{"type": "heading", "heading": "Climate"},
				map[string]any{
					"for_each": map[string]any{"slot": "climates"},
					"type":     "thermostat",
					"entity":   "@item",
				},
				map[string]any{
					"for_each": map[string]any{"slot": "fans"},
					"type":     "tile",
					"entity":   "@item",
				},
			},
		},
		map[string]any{
			"column": 2,
			"cards": []any{
				map[string]any{"type": "heading", "heading": "Sensors & Covers"},
				map[string]any{
					"for_each": map[string]any{"slot": "temps"},
					"type":     "mini-graph",
					"entity":   "@item",
				},
				map[string]any{
					"for_each": map[string]any{"slot": "humidity"},
					"type":     "sensor",
					"entity":   "@item",
				},
				map[string]any{
					"for_each": map[string]any{"slot": "covers"},
					"type":     "cover",
					"entity":   "@item",
				},
			},
		},
	}

	overview := map[string]any{
		"path":        "overview",
		"title":       "Overview",
		"icon":        "mdi:home",
		"max_columns": maxCols,
		"sections":    overviewSections,
	}
	if fit {
		overview["fit"] = true
	}

	doc := map[string]any{
		"schema": SchemaVersion,
		"theme":  map[string]any{"id": skin},
		"views": []any{
			overview,
			map[string]any{
				"path":        "lights",
				"title":       "Lights",
				"icon":        "mdi:lightbulb-group",
				"max_columns": "auto",
				"sections":    lightsSections,
			},
			map[string]any{
				"path":        "climate",
				"title":       "Climate",
				"icon":        "mdi:thermostat",
				"max_columns": "auto",
				"sections":    climateSections,
			},
		},
		"docks": []any{
			map[string]any{
				"edge":  "bottom",
				"size":  56,
				"style": "floating",
				"cards": []any{
					map[string]any{
						"type": "navigation",
						"views": []any{
							map[string]any{"path": "overview", "title": "Overview", "icon": "mdi:home"},
							map[string]any{"path": "lights", "title": "Lights", "icon": "mdi:lightbulb"},
							map[string]any{"path": "climate", "title": "Climate", "icon": "mdi:thermostat"},
						},
					},
				},
			},
		},
	}
	return Template{
		ID:           id,
		Name:         name,
		Description:  desc,
		ScreenWidth:  w,
		ScreenHeight: h,
		Skin:         skin,
		Slots:        SharedSlots(),
		Document:     doc,
	}
}

// Helper for Go <1.21 compatibility isn't needed (Go 1.27), just ensure math is used cleanly.
var _ = math.Abs
var _ = fmt.Sprint
