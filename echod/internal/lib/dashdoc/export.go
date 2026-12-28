package dashdoc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

const (
	BundleFormat  = "techo5-dashboard"
	BundleVersion = 1
)

// EntityKind records the device class and numeric nature of an entity in an export bundle.
type EntityKind struct {
	DeviceClass string `json:"device_class,omitempty"`
	Numeric     bool   `json:"numeric,omitempty"`
}

// Bundle is the shareable dashboard export/import file format.
type Bundle struct {
	Format    string                `json:"format"`
	Version   int                   `json:"version"`
	App       string                `json:"app,omitempty"`
	Entities  bool                  `json:"entities"`
	Skin      string                `json:"skin,omitempty"`
	Plugins   []string              `json:"plugins,omitempty"`
	Kinds     map[string]EntityKind `json:"kinds,omitempty"`
	Slots     map[string]SlotSpec   `json:"slots,omitempty"`
	Dashboard map[string]any        `json:"dashboard"`
}

// ExportOptions configures dashboard export.
type ExportOptions struct {
	IncludeEntities bool
	AppVersion      string
	OwnCameraIDs    map[string]bool // stripped when IncludeEntities == false
}

// ImportResult describes an imported dashboard plus any advisory notices.
type ImportResult struct {
	Doc            *Doc
	Skin           string
	MissingPlugins []string
}

var entityIDRe = regexp.MustCompile(`^[a-z][a-z0-9_]*\.[a-z0-9_]+$`)

// entityDomainAllowlist lists the ~50 standard HA entity domains eligible for automatic slotting.
var entityDomainAllowlist = map[string]bool{
	"alarm_control_panel": true, "assist_satellite": true, "automation": true,
	"binary_sensor": true, "button": true, "calendar": true, "camera": true,
	"climate": true, "conversation": true, "counter": true, "cover": true,
	"date": true, "datetime": true, "device_tracker": true, "event": true,
	"fan": true, "geo_location": true, "group": true, "humidifier": true,
	"image": true, "input_boolean": true, "input_button": true, "input_datetime": true,
	"input_number": true, "input_select": true, "input_text": true, "lawn_mower": true,
	"light": true, "lock": true, "media_player": true, "notify": true, "number": true,
	"person": true, "plant": true, "remote": true, "scene": true, "schedule": true,
	"script": true, "select": true, "sensor": true, "siren": true, "stt": true,
	"sun": true, "switch": true, "text": true, "time": true, "timer": true,
	"todo": true, "tts": true, "update": true, "vacuum": true, "valve": true,
	"water_heater": true, "weather": true, "zone": true,
}

// nonEntityKeys are JSON field keys whose values may contain dots but are never entity IDs.
var nonEntityKeys = map[string]bool{
	"icon": true, "url": true, "image": true, "perform_action": true, "service": true,
	"action": true, "navigation_path": true, "type": true, "id": true, "path": true,
	"title": true, "name": true, "heading": true, "subtitle": true, "content": true,
	"primary": true, "secondary": true, "format": true, "skin": true, "color": true,
	"protocol": true, "on_path": true, "off_path": true, "state_path": true, "token": true,
}

// Export builds a shareable Bundle from doc.
func Export(doc *Doc, opts ExportOptions, catalog []CatalogEntity) (*Bundle, error) {
	if doc == nil {
		return nil, errors.New("nil document")
	}
	byID := make(map[string]CatalogEntity, len(catalog))
	for _, e := range catalog {
		byID[e.EntityID] = e
	}

	dash := doc.Raw()
	delete(dash, "id")
	delete(dash, "path")
	delete(dash, "created_on")

	plugins := collectPluginIDs(dash)
	skin := doc.Theme().ID
	if skin == "default" {
		skin = ""
	}

	b := &Bundle{
		Format:   BundleFormat,
		Version:  BundleVersion,
		App:      opts.AppVersion,
		Entities: opts.IncludeEntities,
		Skin:     skin,
		Plugins:  plugins,
	}

	if opts.IncludeEntities {
		stripDirectTokens(dash)
		kinds := map[string]EntityKind{}
		for _, id := range doc.ReferencedEntities() {
			if e, ok := byID[id]; ok {
				if e.DeviceClass != "" || e.Numeric {
					kinds[id] = EntityKind{DeviceClass: e.DeviceClass, Numeric: e.Numeric}
				}
			}
		}
		if len(kinds) > 0 {
			b.Kinds = kinds
		}
		b.Dashboard = dash
		return b, nil
	}

	// Shareable export without entity IDs: strip device-local content, direct endpoints, rewrite script actions,
	// and replace entity IDs with slot references (@eN.0).
	stripDirectDevices(dash)
	stripHomeOnlyContent(dash, opts.OwnCameraIDs)
	rewriteScriptActions(dash)
	slots := map[string]SlotSpec{}
	assigned := map[string]string{} // entityID -> slotName
	slotNum := 0
	slotted := replaceEntitiesWithSlots("", dash, byID, assigned, slots, &slotNum).(map[string]any)
	b.Slots = slots
	b.Dashboard = slotted
	return b, nil
}

// MarshalBundle encodes a bundle as pretty JSON without HTML escaping.
func MarshalBundle(b *Bundle) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(b); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Import loads a dashboard export bundle either verbatim (keepIDs=true when bundle has entities)
// or by refilling slots against catalog via the template engine.
func Import(raw []byte, opts FillOptions, keepIDs bool, catalog []CatalogEntity, installedPlugins map[string]bool) (*ImportResult, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var b Bundle
	if err := dec.Decode(&b); err != nil {
		return nil, fmt.Errorf("invalid dashboard file: %w", err)
	}
	if b.Format != BundleFormat {
		return nil, fmt.Errorf("unsupported dashboard file format %q", b.Format)
	}
	if b.Version < 1 {
		return nil, errors.New("dashboard file version missing")
	}
	if b.Version > BundleVersion {
		return nil, fmt.Errorf("dashboard file version %d is newer than supported version %d", b.Version, BundleVersion)
	}
	if b.Dashboard == nil {
		return nil, errors.New("dashboard file missing dashboard payload")
	}

	b.Dashboard = normalizeNumbers(b.Dashboard).(map[string]any)

	var missing []string
	for _, pid := range b.Plugins {
		if installedPlugins == nil || !installedPlugins[pid] {
			missing = append(missing, pid)
		}
	}
	sort.Strings(missing)

	if keepIDs && b.Entities {
		dm := deepCloneMap(b.Dashboard)
		title := strings.TrimSpace(opts.Title)
		if title == "" {
			title = strField(dm, "title")
		}
		if title == "" {
			title = "Imported Dashboard"
		}
		path := opts.Path
		if !ValidSlug(path) {
			path = UniquePath(title, opts.ExistingPath)
		}
		dm["schema"] = SchemaVersion
		dm["id"] = path
		dm["path"] = path
		dm["title"] = title
		if opts.ScreenWidth > 0 && opts.ScreenHeight > 0 {
			if _, has := dm["created_size"]; !has {
				dm["created_size"] = map[string]any{"width": opts.ScreenWidth, "height": opts.ScreenHeight}
			}
		}
		doc, err := FromMap(dm)
		if err != nil {
			return nil, err
		}
		return &ImportResult{Doc: doc, Skin: b.Skin, MissingPlugins: missing}, nil
	}

	// Refill against this home's catalog.
	slots := b.Slots
	docMap := deepCloneMap(b.Dashboard)
	if len(slots) == 0 && b.Entities {
		// Convert entity-bearing export into slots using its Kinds map so user can pick from this home.
		slots = map[string]SlotSpec{}
		assigned := map[string]string{}
		byID := map[string]CatalogEntity{}
		for id, k := range b.Kinds {
			dom, _, _ := strings.Cut(id, ".")
			byID[id] = CatalogEntity{EntityID: id, Domain: dom, DeviceClass: k.DeviceClass, Numeric: k.Numeric}
		}
		n := 0
		docMap = replaceEntitiesWithSlots("", docMap, byID, assigned, slots, &n).(map[string]any)
	}

	tpl := Template{
		ID:           "import",
		Name:         firstNonEmpty(opts.Title, strField(docMap, "title"), "Imported Dashboard"),
		ScreenWidth:  opts.ScreenWidth,
		ScreenHeight: opts.ScreenHeight,
		Skin:         b.Skin,
		Slots:        slots,
		Document:     docMap,
	}
	doc, err := FillTemplate(tpl, catalog, opts)
	if err != nil {
		return nil, err
	}
	return &ImportResult{Doc: doc, Skin: b.Skin, MissingPlugins: missing}, nil
}

func collectPluginIDs(dash map[string]any) []string {
	seen := map[string]bool{}
	if tv, ok := dash["theme"].(map[string]any); ok {
		if id := strField(tv, "id"); strings.HasPrefix(id, "plugin:") {
			if rest := strings.TrimPrefix(id, "plugin:"); rest != "" {
				pid, _, _ := strings.Cut(rest, "/")
				seen[pid] = true
			}
		}
	}
	var walk func(v any)
	walk = func(v any) {
		switch tv := v.(type) {
		case map[string]any:
			if ct := strField(tv, "type"); strings.HasPrefix(ct, "plugin:") {
				rest := strings.TrimPrefix(ct, "plugin:")
				pid, _, _ := strings.Cut(rest, "/")
				if pid != "" {
					seen[pid] = true
				}
			}
			for _, val := range tv {
				walk(val)
			}
		case []any:
			for _, elem := range tv {
				walk(elem)
			}
		}
	}
	walk(dash)
	return sortedKeys(seen)
}

func stripHomeOnlyContent(dash map[string]any, ownCameras map[string]bool) {
	if th, ok := dash["theme"].(map[string]any); ok {
		if strField(th, "image") != "" {
			delete(th, "image")
			if strField(th, "background") == "image" {
				delete(th, "background")
			}
		}
	}
	var cleanConds func(raw any) []any
	cleanConds = func(raw any) []any {
		list, ok := raw.([]any)
		if !ok {
			return nil
		}
		var out []any
		for _, item := range list {
			cm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			cond := strField(cm, "condition")
			if cond == "this_device" {
				continue
			}
			if nested, ok := cm["conditions"]; ok {
				cleaned := cleanConds(nested)
				if len(cleaned) == 0 {
					continue
				}
				cm["conditions"] = cleaned
			}
			out = append(out, cm)
		}
		return out
	}
	cleanCardList := func(raw any) []any {
		list, ok := raw.([]any)
		if !ok {
			return nil
		}
		var out []any
		for _, item := range list {
			cm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if len(ownCameras) > 0 && (strField(cm, "type") == "picture-entity" || strField(cm, "type") == "picture") {
				if ownCameras[strField(cm, "entity")] {
					continue
				}
			}
			if vis, ok := cm["visibility"]; ok {
				cleaned := cleanConds(vis)
				if len(cleaned) == 0 {
					delete(cm, "visibility")
				} else {
					cm["visibility"] = cleaned
				}
			}
			out = append(out, cm)
		}
		return out
	}

	views, _ := dash["views"].([]any)
	for _, rv := range views {
		vm, ok := rv.(map[string]any)
		if !ok {
			continue
		}
		if vis, ok := vm["visibility"]; ok {
			if cleaned := cleanConds(vis); len(cleaned) == 0 {
				delete(vm, "visibility")
			} else {
				vm["visibility"] = cleaned
			}
		}
		if _, ok := vm["header"]; ok {
			vm["header"] = cleanCardList(vm["header"])
		}
		if _, ok := vm["footer"]; ok {
			vm["footer"] = cleanCardList(vm["footer"])
		}
		secs, _ := vm["sections"].([]any)
		for _, rs := range secs {
			sm, ok := rs.(map[string]any)
			if !ok {
				continue
			}
			if vis, ok := sm["visibility"]; ok {
				if cleaned := cleanConds(vis); len(cleaned) == 0 {
					delete(sm, "visibility")
				} else {
					sm["visibility"] = cleaned
				}
			}
			sm["cards"] = cleanCardList(sm["cards"])
		}
	}
	if docks, ok := dash["docks"].([]any); ok {
		for _, rd := range docks {
			if dm, ok := rd.(map[string]any); ok {
				dm["cards"] = cleanCardList(dm["cards"])
			}
		}
	}
}

// rewriteScriptActions converts service/perform_action "script.<name>" into "script.turn_on"
// with target.entity_id = "script.<name>" so scripts can be slotted cleanly on export.
func rewriteScriptActions(v any) {
	switch tv := v.(type) {
	case map[string]any:
		for _, key := range []string{"service", "perform_action"} {
			if svc, ok := tv[key].(string); ok && strings.HasPrefix(svc, "script.") && svc != "script.turn_on" && svc != "script.turn_off" && svc != "script.toggle" && svc != "script.reload" {
				tv[key] = "script.turn_on"
				target, _ := tv["target"].(map[string]any)
				if target == nil {
					target = map[string]any{}
				}
				target["entity_id"] = svc
				tv["target"] = target
			}
		}
		for _, val := range tv {
			rewriteScriptActions(val)
		}
	case []any:
		for _, elem := range tv {
			rewriteScriptActions(elem)
		}
	}
}

func replaceEntitiesWithSlots(key string, v any, byID map[string]CatalogEntity, assigned map[string]string, slots map[string]SlotSpec, slotNum *int) any {
	switch tv := v.(type) {
	case string:
		if nonEntityKeys[key] || !looksLikeEntityID(tv) {
			return tv
		}
		if slotName, ok := assigned[tv]; ok {
			return "@" + slotName + ".0"
		}
		*slotNum++
		slotName := fmt.Sprintf("e%d", *slotNum)
		dom, _, _ := strings.Cut(tv, ".")
		spec := SlotSpec{Domain: []string{dom}, Count: 1, Unique: true}
		if e, ok := byID[tv]; ok {
			spec.DeviceClass = e.DeviceClass
			if e.Numeric {
				spec.Numeric = boolPtr(true)
			}
		}
		assigned[tv] = slotName
		slots[slotName] = spec
		return "@" + slotName + ".0"
	case map[string]any:
		out := make(map[string]any, len(tv))
		// Deterministic key iteration so slot numbers are stable.
		keys := make([]string, 0, len(tv))
		for k := range tv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out[k] = replaceEntitiesWithSlots(k, tv[k], byID, assigned, slots, slotNum)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, elem := range tv {
			out[i] = replaceEntitiesWithSlots(key, elem, byID, assigned, slots, slotNum)
		}
		return out
	default:
		return tv
	}
}

func looksLikeEntityID(s string) bool {
	if !entityIDRe.MatchString(s) {
		return false
	}
	dom, _, ok := strings.Cut(s, ".")
	return ok && entityDomainAllowlist[dom]
}

// stripDirectTokens removes bearer tokens, URL userinfo credentials, query strings, and fragments
// from direct-device configs on entity-preserving exports.
func stripDirectTokens(v any) {
	switch tv := v.(type) {
	case map[string]any:
		if dm, ok := tv["direct"].(map[string]any); ok {
			delete(dm, "token")
			if rawURL, ok := dm["url"].(string); ok && strings.TrimSpace(rawURL) != "" {
				parseTarget := strings.TrimSpace(rawURL)
				if !strings.Contains(parseTarget, "://") {
					parseTarget = "http://" + parseTarget
				}
				if u, err := url.Parse(parseTarget); err == nil && u.Hostname() != "" {
					u.User = nil
					u.RawQuery = ""
					u.Fragment = ""
					cleaned := u.String()
					if strings.Contains(cleaned, "@") {
						delete(dm, "url")
					} else {
						dm["url"] = cleaned
					}
				} else {
					delete(dm, "url")
				}
			}
			for _, pk := range []string{"on_path", "off_path", "state_path"} {
				if p, ok := dm[pk].(string); ok {
					if i := strings.IndexAny(p, "?#"); i >= 0 {
						dm[pk] = p[:i]
					}
				}
			}
		}
		for _, child := range tv {
			stripDirectTokens(child)
		}
	case []any:
		for _, elem := range tv {
			stripDirectTokens(elem)
		}
	}
}

// stripDirectDevices removes local LAN direct endpoints on anonymized shareable exports.
func stripDirectDevices(v any) {
	switch tv := v.(type) {
	case map[string]any:
		delete(tv, "direct")
		for _, child := range tv {
			stripDirectDevices(child)
		}
	case []any:
		for _, elem := range tv {
			stripDirectDevices(elem)
		}
	}
}
