package dashdoc

import (
	"errors"
	"fmt"
	"strings"
)

// CardGridSpec describes a card's default or explicit sizing on the 12-column grid.
type CardGridSpec struct {
	Columns  int
	Rows     int
	AutoRows bool
}

// DefaultGrid returns the default 12-column grid sizing for a built-in card type.
func DefaultGrid(cardType string) CardGridSpec {
	switch cardType {
	case "heading":
		return CardGridSpec{Columns: 12, Rows: 1, AutoRows: true}
	case "button":
		return CardGridSpec{Columns: 4, Rows: 2}
	case "sensor", "tile", "cover":
		return CardGridSpec{Columns: 6, Rows: 2}
	case "light":
		return CardGridSpec{Columns: 6, Rows: 3}
	case "thermostat":
		return CardGridSpec{Columns: 6, Rows: 4}
	case "mini-graph":
		return CardGridSpec{Columns: 12, Rows: 3}
	case "clock-weather":
		return CardGridSpec{Columns: 12, Rows: 3}
	case "clock":
		return CardGridSpec{Columns: 6, Rows: 2}
	case "picture-entity", "picture":
		return CardGridSpec{Columns: 12, Rows: 4}
	case "mini-media-player":
		return CardGridSpec{Columns: 12, Rows: 3}
	case "entities", "glance", "markdown", "template":
		return CardGridSpec{Columns: 12, Rows: 3, AutoRows: true}
	case "navigation", "badges":
		return CardGridSpec{Columns: 12, Rows: 1, AutoRows: true}
	default:
		return CardGridSpec{Columns: 6, Rows: 2}
	}
}

// CardGrid resolves a card's grid_options against its type defaults.
func CardGrid(card map[string]any) CardGridSpec {
	spec := DefaultGrid(strField(card, "type"))
	goMap, ok := card["grid_options"].(map[string]any)
	if !ok {
		return spec
	}
	if c, ok := goMap["columns"]; ok {
		if s, ok := c.(string); ok && s == "full" {
			spec.Columns = 12
		} else if n, ok := asIntStrict(c); ok && n >= 1 && n <= 12 {
			spec.Columns = n
		}
	}
	if r, ok := goMap["rows"]; ok {
		if s, ok := r.(string); ok && (s == "auto" || s == "0") {
			spec.AutoRows = true
		} else if n, ok := asIntStrict(r); ok {
			if n == 0 {
				spec.AutoRows = true
			} else if n >= 1 && n <= 12 {
				spec.Rows = n
				spec.AutoRows = false
			}
		}
	}
	return spec
}

// NewCard creates a sensible default card map for a given built-in card type.
func NewCard(cardType string) map[string]any {
	switch cardType {
	case "heading":
		return map[string]any{"type": "heading", "heading": "Section"}
	case "button":
		return map[string]any{"type": "button", "name": "Button", "icon": "mdi:gesture-tap-button"}
	case "tile":
		return map[string]any{"type": "tile", "entity": ""}
	case "sensor":
		return map[string]any{"type": "sensor", "entity": ""}
	case "light":
		return map[string]any{"type": "light", "entity": ""}
	case "thermostat":
		return map[string]any{"type": "thermostat", "entity": ""}
	case "cover":
		return map[string]any{"type": "cover", "entity": ""}
	case "entities":
		return map[string]any{"type": "entities", "title": "Entities", "entities": []any{}}
	case "glance":
		return map[string]any{"type": "glance", "entities": []any{}}
	case "mini-graph":
		return map[string]any{"type": "mini-graph", "entity": "", "hours_to_show": 24}
	case "clock-weather":
		return map[string]any{"type": "clock-weather", "entity": ""}
	case "clock":
		return map[string]any{"type": "clock"}
	case "picture-entity":
		return map[string]any{"type": "picture-entity", "entity": ""}
	case "picture":
		return map[string]any{"type": "picture", "image": ""}
	case "navigation":
		return map[string]any{"type": "navigation", "views": []any{}}
	case "badges":
		return map[string]any{"type": "badges", "entities": []any{}}
	case "mini-media-player":
		return map[string]any{"type": "mini-media-player"}
	case "markdown":
		return map[string]any{"type": "markdown", "content": "Text"}
	case "template":
		return map[string]any{"type": "template", "primary": "Title", "secondary": ""}
	default:
		return map[string]any{"type": cardType}
	}
}

// DefaultTapAction returns the default Home Assistant tap_action for an entity ID.
func DefaultTapAction(entityID string) map[string]any {
	domain, _, ok := strings.Cut(entityID, ".")
	if !ok {
		return map[string]any{"action": "none"}
	}
	switch domain {
	case "light", "switch", "fan", "input_boolean", "automation", "remote", "media_player":
		return map[string]any{"action": "toggle"}
	case "scene":
		return map[string]any{"action": "call-service", "service": "scene.turn_on", "target": map[string]any{"entity_id": entityID}}
	case "script":
		return map[string]any{"action": "call-service", "service": "script.turn_on", "target": map[string]any{"entity_id": entityID}}
	case "button", "input_button":
		return map[string]any{"action": "call-service", "service": domain + ".press", "target": map[string]any{"entity_id": entityID}}
	default:
		return map[string]any{"action": "more-info"}
	}
}

// ApplyOp executes a named copy-on-write operation against doc, returning a validated new Doc.
// Supported ops:
//   - doc
//   - dashboard.set
//   - card.add, card.remove, card.duplicate, card.move, card.place, card.set
//   - section.add, section.place, section.remove, section.duplicate, section.set
//   - dock.add, dock.move, dock.remove, dock.set
//   - view.add, view.remove, view.move, view.order, view.columns, view.set
func ApplyOp(doc *Doc, op string, params map[string]any) (*Doc, error) {
	if doc == nil {
		return nil, errors.New("nil document")
	}
	if op == "doc" {
		rawDoc, ok := params["doc"].(map[string]any)
		if !ok {
			return nil, errors.New("doc op requires doc object")
		}
		return FromMap(rawDoc)
	}

	root := doc.Raw()
	switch op {
	case "dashboard.set":
		if err := opDashboardSet(root, params); err != nil {
			return nil, err
		}
	case "card.add":
		if err := opCardAdd(root, params); err != nil {
			return nil, err
		}
	case "card.remove":
		if err := opCardRemove(root, params); err != nil {
			return nil, err
		}
	case "card.duplicate":
		if err := opCardDuplicate(root, params); err != nil {
			return nil, err
		}
	case "card.move":
		if err := opCardMove(root, params); err != nil {
			return nil, err
		}
	case "card.place":
		if err := opCardPlace(root, params); err != nil {
			return nil, err
		}
	case "card.set":
		if err := opCardSet(root, params); err != nil {
			return nil, err
		}
	case "section.add":
		if err := opSectionAdd(root, params); err != nil {
			return nil, err
		}
	case "section.remove":
		if err := opSectionRemove(root, params); err != nil {
			return nil, err
		}
	case "section.duplicate":
		if err := opSectionDuplicate(root, params); err != nil {
			return nil, err
		}
	case "section.move":
		if err := opSectionMove(root, params); err != nil {
			return nil, err
		}
	case "section.place":
		if err := opSectionPlace(root, params); err != nil {
			return nil, err
		}
	case "section.set":
		if err := opSectionSet(root, params); err != nil {
			return nil, err
		}
	case "dock.add":
		if err := opDockAdd(root, params); err != nil {
			return nil, err
		}
	case "dock.move":
		if err := opDockMove(root, params); err != nil {
			return nil, err
		}
	case "dock.remove":
		if err := opDockRemove(root, params); err != nil {
			return nil, err
		}
	case "dock.set":
		if err := opDockSet(root, params); err != nil {
			return nil, err
		}
	case "view.add":
		if err := opViewAdd(root, params); err != nil {
			return nil, err
		}
	case "view.remove":
		if err := opViewRemove(root, params); err != nil {
			return nil, err
		}
	case "view.move":
		if err := opViewMove(root, params); err != nil {
			return nil, err
		}
	case "view.order":
		if err := opViewOrder(root, params); err != nil {
			return nil, err
		}
	case "view.columns":
		if err := opViewColumns(root, params); err != nil {
			return nil, err
		}
	case "view.set":
		if err := opViewSet(root, params); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown op %q", op)
	}
	return FromMap(root)
}

func opDashboardSet(root, params map[string]any) error {
	if fields, ok := params["fields"].(map[string]any); ok {
		for k, v := range fields {
			if k == "schema" || k == "views" || k == "docks" {
				continue
			}
			if v == nil {
				delete(root, k)
			} else {
				root[k] = deepCloneValue(v)
			}
		}
		return nil
	}
	field := strField(params, "field")
	if field == "" {
		return errors.New("dashboard.set requires field or fields")
	}
	if field == "schema" {
		return errors.New("cannot overwrite schema")
	}
	if v, ok := params["value"]; !ok || v == nil {
		delete(root, field)
	} else {
		root[field] = deepCloneValue(v)
	}
	return nil
}

// resolveCardContainer returns the parent map, the cards key ("cards", "header", "footer"), and the slice.
func resolveCardContainer(root, params map[string]any, viewKey, secKey, dockKey, bandKey string) (map[string]any, string, []any, error) {
	if dkIdx, ok := asIntStrict(params[dockKey]); ok {
		docks, _ := root["docks"].([]any)
		if dkIdx < 0 || dkIdx >= len(docks) {
			return nil, "", nil, fmt.Errorf("dock %d out of range", dkIdx)
		}
		dm, _ := docks[dkIdx].(map[string]any)
		cards, _ := dm["cards"].([]any)
		return dm, "cards", cards, nil
	}
	vm, err := findViewMap(root, strField(params, viewKey))
	if err != nil {
		return nil, "", nil, err
	}
	band := strField(params, bandKey)
	if band == "header" || band == "footer" {
		cards, _ := vm[band].([]any)
		return vm, band, cards, nil
	}
	secIdx, ok := asIntStrict(params[secKey])
	if !ok {
		secIdx = 0
	}
	secs, _ := vm["sections"].([]any)
	if secIdx < 0 || secIdx >= len(secs) {
		return nil, "", nil, fmt.Errorf("section %d out of range", secIdx)
	}
	sm, _ := secs[secIdx].(map[string]any)
	cards, _ := sm["cards"].([]any)
	return sm, "cards", cards, nil
}

func findViewMap(root map[string]any, viewPath string) (map[string]any, error) {
	views, _ := root["views"].([]any)
	if len(views) == 0 {
		return nil, errors.New("document has no views")
	}
	if viewPath == "" {
		vm, _ := views[0].(map[string]any)
		return vm, nil
	}
	for i, item := range views {
		vm, _ := item.(map[string]any)
		if strField(vm, "path") == viewPath || fmt.Sprintf("%d", i) == viewPath {
			return vm, nil
		}
	}
	return nil, fmt.Errorf("view %q not found", viewPath)
}

func opCardAdd(root, params map[string]any) error {
	parent, key, cards, err := resolveCardContainer(root, params, "view", "section", "dock", "band")
	if err != nil {
		return err
	}
	var card map[string]any
	if cm, ok := params["card"].(map[string]any); ok {
		card = deepCloneMap(cm)
	} else if ct := strField(params, "type"); ct != "" {
		card = NewCard(ct)
	} else {
		return errors.New("card.add requires card or type")
	}
	idx := len(cards)
	if i, ok := asIntStrict(params["index"]); ok {
		idx = clampInt(i, 0, len(cards))
	}
	cards = insertAt(cards, idx, card)
	parent[key] = cards
	return nil
}

func opCardRemove(root, params map[string]any) error {
	parent, key, cards, err := resolveCardContainer(root, params, "view", "section", "dock", "band")
	if err != nil {
		return err
	}
	idx, ok := asIntStrict(params["index"])
	if !ok || idx < 0 || idx >= len(cards) {
		return fmt.Errorf("card index %v out of range", params["index"])
	}
	parent[key] = removeAt(cards, idx)
	return nil
}

func opCardDuplicate(root, params map[string]any) error {
	parent, key, cards, err := resolveCardContainer(root, params, "view", "section", "dock", "band")
	if err != nil {
		return err
	}
	idx, ok := asIntStrict(params["index"])
	if !ok || idx < 0 || idx >= len(cards) {
		return fmt.Errorf("card index %v out of range", params["index"])
	}
	dup := deepCloneMap(cards[idx].(map[string]any))
	delete(dup, "id")
	parent[key] = insertAt(cards, idx+1, dup)
	return nil
}

func opCardMove(root, params map[string]any) error {
	parent, key, cards, err := resolveCardContainer(root, params, "view", "section", "dock", "band")
	if err != nil {
		return err
	}
	idx, ok := asIntStrict(params["index"])
	if !ok || idx < 0 || idx >= len(cards) {
		return fmt.Errorf("card index %v out of range", params["index"])
	}
	var dst int
	if delta, ok := asIntStrict(params["delta"]); ok {
		dst = clampInt(idx+delta, 0, len(cards)-1)
	} else if to, ok := asIntStrict(params["to"]); ok {
		dst = clampInt(to, 0, len(cards)-1)
	} else {
		return errors.New("card.move requires delta or to")
	}
	if dst == idx {
		return nil
	}
	item := cards[idx]
	cards = removeAt(cards, idx)
	cards = insertAt(cards, dst, item)
	parent[key] = cards
	return nil
}

func opCardPlace(root, params map[string]any) error {
	srcParent, srcKey, srcCards, err := resolveCardContainer(root, params, "view", "section", "dock", "band")
	if err != nil {
		return err
	}
	srcIdx, ok := asIntStrict(params["index"])
	if !ok || srcIdx < 0 || srcIdx >= len(srcCards) {
		return fmt.Errorf("source card index %v out of range", params["index"])
	}
	// Default target view to source view if omitted.
	dstParams := deepCloneMap(params)
	if strField(dstParams, "to_view") == "" && strField(dstParams, "view") != "" {
		dstParams["to_view"] = dstParams["view"]
	}
	item := srcCards[srcIdx]
	srcParent[srcKey] = removeAt(srcCards, srcIdx)

	dstParent, dstKey, dstCards, err := resolveCardContainer(root, dstParams, "to_view", "to_section", "to_dock", "to_band")
	if err != nil {
		return err
	}
	dstIdx := len(dstCards)
	if i, ok := asIntStrict(params["to_index"]); ok {
		dstIdx = clampInt(i, 0, len(dstCards))
	}
	dstParent[dstKey] = insertAt(dstCards, dstIdx, item)
	return nil
}

func opCardSet(root, params map[string]any) error {
	_, _, cards, err := resolveCardContainer(root, params, "view", "section", "dock", "band")
	if err != nil {
		return err
	}
	idx, ok := asIntStrict(params["index"])
	if !ok || idx < 0 || idx >= len(cards) {
		return fmt.Errorf("card index %v out of range", params["index"])
	}
	cm, _ := cards[idx].(map[string]any)
	if replace, ok := params["card"].(map[string]any); ok {
		cards[idx] = deepCloneMap(replace)
		return nil
	}
	if fields, ok := params["fields"].(map[string]any); ok {
		for k, v := range fields {
			setPathField(cm, k, v)
		}
		return nil
	}
	field := strField(params, "field")
	if field == "" {
		return errors.New("card.set requires field, fields, or card")
	}
	setPathField(cm, field, params["value"])
	return nil
}

// setPathField supports dotted paths such as "grid_options.columns" or "tap_action.action".
func setPathField(m map[string]any, field string, val any) {
	parts := strings.Split(field, ".")
	cur := m
	for i := 0; i < len(parts)-1; i++ {
		next, ok := cur[parts[i]].(map[string]any)
		if !ok {
			if val == nil {
				return
			}
			next = map[string]any{}
			cur[parts[i]] = next
		}
		cur = next
	}
	last := parts[len(parts)-1]
	if val == nil {
		delete(cur, last)
	} else {
		cur[last] = deepCloneValue(val)
	}
}

func opSectionAdd(root, params map[string]any) error {
	vm, err := findViewMap(root, strField(params, "view"))
	if err != nil {
		return err
	}
	secs, _ := vm["sections"].([]any)
	sec := map[string]any{"cards": []any{}}
	if sm, ok := params["section"].(map[string]any); ok {
		sec = deepCloneMap(sm)
		if _, has := sec["cards"]; !has {
			sec["cards"] = []any{}
		}
	}
	if col, ok := asIntStrict(params["column"]); ok && col >= 1 && col <= 4 {
		sec["column"] = col
	}
	if span, ok := asIntStrict(params["column_span"]); ok && span >= 1 && span <= 4 {
		sec["column_span"] = span
	}
	idx := len(secs)
	if i, ok := asIntStrict(params["index"]); ok {
		idx = clampInt(i, 0, len(secs))
	}
	vm["sections"] = insertAt(secs, idx, sec)
	return nil
}

func opSectionRemove(root, params map[string]any) error {
	vm, err := findViewMap(root, strField(params, "view"))
	if err != nil {
		return err
	}
	secs, _ := vm["sections"].([]any)
	idx, ok := asIntStrict(params["section"])
	if !ok {
		idx, ok = asIntStrict(params["index"])
	}
	if !ok || idx < 0 || idx >= len(secs) {
		return errors.New("section index out of range")
	}
	vm["sections"] = removeAt(secs, idx)
	return nil
}

func opSectionDuplicate(root, params map[string]any) error {
	vm, err := findViewMap(root, strField(params, "view"))
	if err != nil {
		return err
	}
	secs, _ := vm["sections"].([]any)
	idx, ok := asIntStrict(params["section"])
	if !ok {
		idx, ok = asIntStrict(params["index"])
	}
	if !ok || idx < 0 || idx >= len(secs) {
		return errors.New("section index out of range")
	}
	dup := deepCloneMap(secs[idx].(map[string]any))
	delete(dup, "id")
	vm["sections"] = insertAt(secs, idx+1, dup)
	return nil
}

func opSectionMove(root, params map[string]any) error {
	vm, err := findViewMap(root, strField(params, "view"))
	if err != nil {
		return err
	}
	secs, _ := vm["sections"].([]any)
	idx, ok := asIntStrict(params["section"])
	if !ok {
		idx, ok = asIntStrict(params["index"])
	}
	if !ok || idx < 0 || idx >= len(secs) {
		return errors.New("section index out of range")
	}
	var dst int
	if delta, ok := asIntStrict(params["delta"]); ok {
		dst = clampInt(idx+delta, 0, len(secs)-1)
	} else if to, ok := asIntStrict(params["to"]); ok {
		dst = clampInt(to, 0, len(secs)-1)
	} else {
		return errors.New("section.move requires delta or to")
	}
	item := secs[idx]
	secs = removeAt(secs, idx)
	vm["sections"] = insertAt(secs, dst, item)
	return nil
}

func opSectionPlace(root, params map[string]any) error {
	vm, err := findViewMap(root, strField(params, "view"))
	if err != nil {
		return err
	}
	secs, _ := vm["sections"].([]any)
	idx, ok := asIntStrict(params["section"])
	if !ok {
		idx, ok = asIntStrict(params["index"])
	}
	if !ok || idx < 0 || idx >= len(secs) {
		return errors.New("section index out of range")
	}
	sm, _ := secs[idx].(map[string]any)
	if col, ok := asIntStrict(params["column"]); ok && col >= 1 && col <= 4 {
		sm["column"] = col
	}
	if span, ok := asIntStrict(params["column_span"]); ok && span >= 1 && span <= 4 {
		sm["column_span"] = span
	}
	if to, ok := asIntStrict(params["to_index"]); ok {
		item := secs[idx]
		secs = removeAt(secs, idx)
		to = clampInt(to, 0, len(secs))
		vm["sections"] = insertAt(secs, to, item)
	}
	return nil
}

func opSectionSet(root, params map[string]any) error {
	vm, err := findViewMap(root, strField(params, "view"))
	if err != nil {
		return err
	}
	secs, _ := vm["sections"].([]any)
	idx, ok := asIntStrict(params["section"])
	if !ok {
		idx, ok = asIntStrict(params["index"])
	}
	if !ok || idx < 0 || idx >= len(secs) {
		return errors.New("section index out of range")
	}
	sm, _ := secs[idx].(map[string]any)
	if fields, ok := params["fields"].(map[string]any); ok {
		for k, v := range fields {
			setPathField(sm, k, v)
		}
		return nil
	}
	field := strField(params, "field")
	if field == "" {
		return errors.New("section.set requires field or fields")
	}
	setPathField(sm, field, params["value"])
	return nil
}

func opDockAdd(root, params map[string]any) error {
	docks, _ := root["docks"].([]any)
	edge := strField(params, "edge")
	if edge == "" {
		edge = "bottom"
	}
	style := strField(params, "style")
	if style == "" {
		style = "floating"
	}
	size := 64
	if sz, ok := asIntStrict(params["size"]); ok && sz > 0 {
		size = sz
	}
	dk := map[string]any{
		"edge":  edge,
		"size":  size,
		"style": style,
		"cards": []any{},
	}
	if dm, ok := params["dock"].(map[string]any); ok {
		dk = deepCloneMap(dm)
		if _, has := dk["cards"]; !has {
			dk["cards"] = []any{}
		}
	}
	root["docks"] = append(docks, dk)
	return nil
}

func opDockMove(root, params map[string]any) error {
	docks, _ := root["docks"].([]any)
	idx, ok := asIntStrict(params["dock"])
	if !ok {
		idx, ok = asIntStrict(params["index"])
	}
	if !ok || idx < 0 || idx >= len(docks) {
		return errors.New("dock index out of range")
	}
	dm, _ := docks[idx].(map[string]any)
	if edge := strField(params, "edge"); edge != "" {
		dm["edge"] = edge
	}
	if to, ok := asIntStrict(params["to"]); ok {
		item := docks[idx]
		docks = removeAt(docks, idx)
		to = clampInt(to, 0, len(docks))
		root["docks"] = insertAt(docks, to, item)
	}
	return nil
}

func opDockRemove(root, params map[string]any) error {
	docks, _ := root["docks"].([]any)
	idx, ok := asIntStrict(params["dock"])
	if !ok {
		idx, ok = asIntStrict(params["index"])
	}
	if !ok || idx < 0 || idx >= len(docks) {
		return errors.New("dock index out of range")
	}
	next := removeAt(docks, idx)
	if len(next) == 0 {
		delete(root, "docks")
	} else {
		root["docks"] = next
	}
	return nil
}

func opDockSet(root, params map[string]any) error {
	docks, _ := root["docks"].([]any)
	idx, ok := asIntStrict(params["dock"])
	if !ok {
		idx, ok = asIntStrict(params["index"])
	}
	if !ok || idx < 0 || idx >= len(docks) {
		return errors.New("dock index out of range")
	}
	dm, _ := docks[idx].(map[string]any)
	if fields, ok := params["fields"].(map[string]any); ok {
		for k, v := range fields {
			setPathField(dm, k, v)
		}
		return nil
	}
	field := strField(params, "field")
	if field == "" {
		return errors.New("dock.set requires field or fields")
	}
	setPathField(dm, field, params["value"])
	return nil
}

func opViewAdd(root, params map[string]any) error {
	views, _ := root["views"].([]any)
	existing := make([]string, 0, len(views))
	for _, item := range views {
		if vm, ok := item.(map[string]any); ok {
			existing = append(existing, strField(vm, "path"))
		}
	}
	title := strings.TrimSpace(strField(params, "title"))
	if title == "" {
		title = fmt.Sprintf("View %d", len(views)+1)
	}
	vp := strField(params, "path")
	if vp == "" {
		vp = UniquePath(title, existing)
	} else {
		vp = UniquePath(vp, existing)
	}
	vm := map[string]any{
		"path":  vp,
		"title": title,
		"sections": []any{
			map[string]any{
				"cards": []any{
					map[string]any{"type": "heading", "heading": title},
				},
			},
		},
	}
	if icon := strField(params, "icon"); icon != "" {
		vm["icon"] = icon
	}
	root["views"] = append(views, vm)
	return nil
}

func opViewRemove(root, params map[string]any) error {
	views, _ := root["views"].([]any)
	if len(views) <= 1 {
		return errors.New("cannot remove the last view")
	}
	vp := strField(params, "view")
	idx := -1
	for i, item := range views {
		if vm, ok := item.(map[string]any); ok && strField(vm, "path") == vp {
			idx = i
			break
		}
	}
	if idx < 0 {
		if i, ok := asIntStrict(params["index"]); ok && i >= 0 && i < len(views) {
			idx = i
		}
	}
	if idx < 0 {
		return fmt.Errorf("view %q not found", vp)
	}
	root["views"] = removeAt(views, idx)
	return nil
}

func opViewMove(root, params map[string]any) error {
	views, _ := root["views"].([]any)
	vp := strField(params, "view")
	idx := -1
	for i, item := range views {
		if vm, ok := item.(map[string]any); ok && strField(vm, "path") == vp {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("view %q not found", vp)
	}
	var dst int
	if delta, ok := asIntStrict(params["delta"]); ok {
		dst = clampInt(idx+delta, 0, len(views)-1)
	} else if to, ok := asIntStrict(params["to"]); ok {
		dst = clampInt(to, 0, len(views)-1)
	} else {
		return errors.New("view.move requires delta or to")
	}
	item := views[idx]
	views = removeAt(views, idx)
	views = insertAt(views, dst, item)
	root["views"] = views
	syncNavigationOrder(root)
	return nil
}

func opViewOrder(root, params map[string]any) error {
	views, _ := root["views"].([]any)
	rawOrder, ok := params["order"].([]any)
	if !ok || len(rawOrder) != len(views) {
		return errors.New("view.order requires order list matching all views")
	}
	byPath := make(map[string]map[string]any, len(views))
	for _, item := range views {
		vm, _ := item.(map[string]any)
		byPath[strField(vm, "path")] = vm
	}
	next := make([]any, 0, len(views))
	seen := make(map[string]bool, len(views))
	for _, rawP := range rawOrder {
		p, _ := rawP.(string)
		vm, exists := byPath[p]
		if !exists || seen[p] {
			return fmt.Errorf("invalid view path %q in order", p)
		}
		seen[p] = true
		next = append(next, vm)
	}
	root["views"] = next
	syncNavigationOrder(root)
	return nil
}

// syncNavigationOrder reorders explicit items in every navigation card to follow the document's
// view order so navigation bars stay aligned after view.order / view.move.
func syncNavigationOrder(root map[string]any) {
	views, _ := root["views"].([]any)
	rank := make(map[string]int, len(views))
	for i, item := range views {
		if vm, ok := item.(map[string]any); ok {
			rank[strField(vm, "path")] = i
		}
	}
	reorderCard := func(c map[string]any) {
		if strField(c, "type") != "navigation" {
			return
		}
		for _, key := range []string{"views", "items", "buttons"} {
			list, ok := c[key].([]any)
			if !ok || len(list) <= 1 {
				continue
			}
			// Stable insertion sort by view rank; items not referencing a local view keep relative order at end.
			itemRank := func(it any) int {
				var target string
				switch tv := it.(type) {
				case string:
					target = tv
				case map[string]any:
					target = strField(tv, "view")
					if target == "" {
						target = strField(tv, "path")
					}
					if target == "" {
						nav := strField(tv, "navigation_path")
						if idx := strings.LastIndex(nav, "/"); idx >= 0 {
							target = nav[idx+1:]
						}
					}
				}
				if r, ok := rank[target]; ok {
					return r
				}
				return len(views) + 100
			}
			for i := 1; i < len(list); i++ {
				cur := list[i]
				cr := itemRank(cur)
				j := i - 1
				for j >= 0 && itemRank(list[j]) > cr {
					list[j+1] = list[j]
					j--
				}
				list[j+1] = cur
			}
			c[key] = list
		}
	}
	visitCards := func(raw any) {
		list, _ := raw.([]any)
		for _, item := range list {
			if cm, ok := item.(map[string]any); ok {
				reorderCard(cm)
			}
		}
	}
	for _, v := range views {
		vm, _ := v.(map[string]any)
		visitCards(vm["header"])
		visitCards(vm["footer"])
		secs, _ := vm["sections"].([]any)
		for _, s := range secs {
			sm, _ := s.(map[string]any)
			visitCards(sm["cards"])
		}
	}
	docks, _ := root["docks"].([]any)
	for _, dk := range docks {
		dm, _ := dk.(map[string]any)
		visitCards(dm["cards"])
	}
}

func opViewColumns(root, params map[string]any) error {
	vm, err := findViewMap(root, strField(params, "view"))
	if err != nil {
		return err
	}
	if mc, ok := params["max_columns"]; ok {
		vm["max_columns"] = deepCloneValue(mc)
	}
	if cw, ok := params["column_widths"].([]any); ok {
		if len(cw) == 0 {
			delete(vm, "column_widths")
		} else {
			vm["column_widths"] = deepCloneSlice(cw)
		}
	}
	return nil
}

func opViewSet(root, params map[string]any) error {
	vm, err := findViewMap(root, strField(params, "view"))
	if err != nil {
		return err
	}
	if fields, ok := params["fields"].(map[string]any); ok {
		for k, v := range fields {
			setPathField(vm, k, v)
		}
		return nil
	}
	field := strField(params, "field")
	if field == "" {
		return errors.New("view.set requires field or fields")
	}
	setPathField(vm, field, params["value"])
	return nil
}

func insertAt(s []any, idx int, v any) []any {
	out := make([]any, 0, len(s)+1)
	out = append(out, s[:idx]...)
	out = append(out, v)
	out = append(out, s[idx:]...)
	return out
}

func removeAt(s []any, idx int) []any {
	out := make([]any, 0, len(s)-1)
	out = append(out, s[:idx]...)
	out = append(out, s[idx+1:]...)
	return out
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
