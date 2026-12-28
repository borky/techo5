//go:build !dot

package boards

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
)

// Summary is a compact list entry returned by dashboardList.
type Summary struct {
	ID      string   `json:"id"`
	Path    string   `json:"path"`
	Title   string   `json:"title"`
	Icon    string   `json:"icon,omitempty"`
	Rev     string   `json:"rev"`
	Skin    string   `json:"skin"`
	Views   []string `json:"views"`
	Default bool     `json:"default"`
	Synced  bool     `json:"synced,omitempty"`
}

// Execute dispatches a named dashboard command against the unified command registry.
// Both the on-device UI, the web editor SPA, and automation endpoints call through this adapter.
func (f *Feature) Execute(ctx context.Context, name string, params map[string]any) (any, error) {
	if params == nil {
		params = map[string]any{}
	}
	switch name {
	case "dashboardList":
		return f.cmdList(), nil
	case "dashboardGet":
		return f.cmdGet(params)
	case "dashboardRev":
		return f.cmdRev(params)
	case "dashboardPut":
		return f.cmdPut(ctx, params)
	case "dashboardEdit":
		return f.cmdEdit(ctx, params)
	case "dashboardCreate":
		return f.cmdCreate(ctx, params)
	case "dashboardDuplicate":
		return f.cmdDuplicate(ctx, params)
	case "dashboardRename":
		return f.cmdRename(ctx, params)
	case "dashboardDelete":
		return f.cmdDelete(ctx, params)
	case "openNativeDashboard":
		return f.cmdOpen(params)
	case "closeNativeDashboard":
		return f.cmdClose()
	case "editNativeDashboard":
		return f.cmdStartEdit(params)
	case "setDefaultNativeDashboard":
		return f.cmdSetDefault(params)
	case "dashboardEditable":
		ro, reason := f.IsReadOnly()
		return map[string]any{"editable": !ro, "reason": reason}, nil
	case "dashboardExport":
		return f.cmdExport(ctx, params)
	case "dashboardImport":
		return f.cmdImport(ctx, params)
	case "dashboardTemplates":
		return dashdoc.BuiltinTemplates(), nil
	case "dashboardFromTemplate":
		return f.cmdFromTemplate(ctx, params)
	case "dashboardSettings":
		return f.cmdSettings(params)
	case "dashboardSetting":
		return f.cmdApplySetting(ctx, params)
	case "dashboardPreview":
		return f.cmdPreview(ctx, params)
	case "dashboardPluginCards":
		return []any{}, nil
	case "dashboardEntityStates":
		return f.cmdEntityStates(params), nil
	case "dashboardCatalog":
		return f.cmdCatalog(ctx), nil
	case "dashboardSyncStatus":
		ro, reason := f.IsReadOnly()
		return map[string]any{"state": f.store.SyncState(), "read_only": ro, "reason": reason}, nil
	case "dashboardSyncConfigure":
		return f.cmdSyncConfigure(params)
	case "dashboardSyncLeave":
		if err := Sync().LeaveSync(); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "dashboardSoundPref":
		enabled, has := params["enabled"].(bool)
		if has {
			if err := config.Set().Dashboard().MuteSounds(!enabled); err != nil {
				return nil, err
			}
		}
		return map[string]any{"enabled": !config.Get().Dashboard.MuteSounds}, nil
	case "dashboardDirectTest":
		dd, ok := dashdoc.ParseDirectDevice(map[string]any{
			"type":   firstStr(params, "card_type"),
			"entity": firstStr(params, "entity"),
			"direct": map[string]any{
				"protocol":   firstStr(params, "protocol"),
				"url":        firstStr(params, "url"),
				"channel":    intParam(params, "channel", 0),
				"kind":       firstStr(params, "kind"),
				"method":     firstStr(params, "method"),
				"on_path":    firstStr(params, "on_path"),
				"off_path":   firstStr(params, "off_path"),
				"state_path": firstStr(params, "state_path"),
				"token":      firstStr(params, "token"),
			},
		})
		if !ok {
			return nil, errors.New("enter a valid protocol and device URL")
		}
		return f.ProbeDirect(ctx, dd), nil
	default:
		return nil, fmt.Errorf("unknown command %q", name)
	}
}

func (f *Feature) cmdList() map[string]any {
	list := f.store.List()
	defBoard, _, _ := SplitLocalPath(config.Get().Dashboard.Path)
	syncSt := f.store.SyncState()
	synced := map[string]bool{}
	for _, id := range syncSt.SyncedIDs {
		synced[id] = true
	}
	out := make([]Summary, 0, len(list))
	for _, d := range list {
		views := d.Views()
		vpaths := make([]string, len(views))
		for i, v := range views {
			vpaths[i] = v.Path()
		}
		out = append(out, Summary{
			ID:      d.ID(),
			Path:    d.Path(),
			Title:   d.Title(),
			Icon:    d.Icon(),
			Rev:     d.Rev(),
			Skin:    d.Theme().ID,
			Views:   vpaths,
			Default: d.Path() == defBoard,
			Synced:  synced[d.ID()],
		})
	}
	sz := f.ScreenSize()
	return map[string]any{
		"dashboards":   out,
		"screen_size":  sz,
		"unreachable":  f.entities.Unreachable(),
		"connected":    f.entities.Connected(),
		"touch_sounds": !config.Get().Dashboard.MuteSounds,
	}
}

func (f *Feature) cmdGet(params map[string]any) (map[string]any, error) {
	key := firstStr(params, "id", "path")
	if key == "" {
		return nil, errors.New("dashboardGet requires id or path")
	}
	d, ok := f.store.Get(key)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", key)
	}
	return map[string]any{
		"id":  d.ID(),
		"rev": d.Rev(),
		"doc": d.Raw(),
	}, nil
}

func (f *Feature) cmdRev(params map[string]any) (map[string]any, error) {
	key := firstStr(params, "id", "path")
	d, ok := f.store.Get(key)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", key)
	}
	return map[string]any{"id": d.ID(), "rev": d.Rev()}, nil
}

func (f *Feature) cmdPut(ctx context.Context, params map[string]any) (map[string]any, error) {
	rawDoc, ok := params["doc"].(map[string]any)
	if !ok {
		return nil, errors.New("dashboardPut requires doc object")
	}
	doc, err := dashdoc.FromMap(rawDoc)
	if err != nil {
		return nil, err
	}
	baseRev := firstStr(params, "rev", "base")
	immediate, _ := params["immediate"].(bool)
	doc, err = f.saveDoc(ctx, doc, baseRev, immediate)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": doc.ID(), "path": doc.Path(), "rev": doc.Rev(), "doc": doc.Raw()}, nil
}

func (f *Feature) cmdEdit(ctx context.Context, params map[string]any) (map[string]any, error) {
	key := firstStr(params, "id", "path")
	op := firstStr(params, "op")
	baseRev := firstStr(params, "rev", "base")
	if key == "" || op == "" {
		return nil, errors.New("dashboardEdit requires id and op")
	}
	cur, ok := f.store.Get(key)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", key)
	}
	if baseRev == "" || cur.Rev() != baseRev {
		return nil, fmt.Errorf("%w, now %s", ErrStaleRev, cur.Rev())
	}
	next, err := dashdoc.ApplyOp(cur, op, params)
	if err != nil {
		return nil, err
	}
	next, err = f.saveDoc(ctx, next, baseRev, false)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": next.ID(), "rev": next.Rev(), "doc": next.Raw()}, nil
}

func (f *Feature) cmdCreate(ctx context.Context, params map[string]any) (map[string]any, error) {
	title := strings.TrimSpace(firstStr(params, "title", "name"))
	if title == "" {
		title = "Dashboard"
	}
	path := dashdoc.UniquePath(firstStr(params, "path", "title", "name"), f.store.Paths())
	sz := f.ScreenSize()
	doc, err := dashdoc.Blank(title, path, sz.Width, sz.Height)
	if err != nil {
		return nil, err
	}
	if skin := firstStr(params, "skin"); skin != "" {
		if styled, err := dashdoc.ApplySetting(doc, dashdoc.Selection{Kind: "dashboard"}, "theme.id", skin); err == nil {
			doc = styled
		}
	}
	doc, err = f.saveDoc(ctx, doc, "", true)
	if err != nil {
		return nil, err
	}
	if setDef, _ := params["set_default"].(bool); setDef {
		_, _ = f.cmdSetDefault(map[string]any{"path": doc.Path()})
	}
	return map[string]any{"id": doc.ID(), "path": doc.Path(), "rev": doc.Rev(), "doc": doc.Raw()}, nil
}

func (f *Feature) cmdDuplicate(ctx context.Context, params map[string]any) (map[string]any, error) {
	key := firstStr(params, "id", "path")
	src, ok := f.store.Get(key)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", key)
	}
	title := strings.TrimSpace(firstStr(params, "title", "name"))
	if title == "" {
		title = src.Title() + " Copy"
	}
	newPath := dashdoc.UniquePath(title, f.store.Paths())
	raw := src.Raw()
	raw["id"] = newPath
	raw["path"] = newPath
	raw["title"] = title
	doc, err := dashdoc.FromMap(raw)
	if err != nil {
		return nil, err
	}
	doc, err = f.saveDoc(ctx, doc, "", true)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": doc.ID(), "path": doc.Path(), "rev": doc.Rev(), "doc": doc.Raw()}, nil
}

func (f *Feature) cmdRename(ctx context.Context, params map[string]any) (map[string]any, error) {
	key := firstStr(params, "id", "path")
	title := strings.TrimSpace(firstStr(params, "title", "name"))
	if key == "" || title == "" {
		return nil, errors.New("dashboardRename requires id and title")
	}
	cur, ok := f.store.Get(key)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", key)
	}
	baseRev := firstStr(params, "rev", "base")
	if baseRev == "" {
		baseRev = cur.Rev()
	}
	next, err := dashdoc.ApplyOp(cur, "dashboard.set", map[string]any{"field": "title", "value": title})
	if err != nil {
		return nil, err
	}
	next, err = f.saveDoc(ctx, next, baseRev, true)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": next.ID(), "rev": next.Rev(), "doc": next.Raw()}, nil
}

func (f *Feature) cmdDelete(ctx context.Context, params map[string]any) (map[string]any, error) {
	key := firstStr(params, "id", "path")
	cur, ok := f.store.Get(key)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", key)
	}
	if ro, reason := f.IsReadOnly(); ro {
		return nil, errors.New(reason)
	}
	baseRev := firstStr(params, "rev", "base")
	f.mu.Lock()
	syncDel := f.onSyncDelete
	syncChanged := f.onSyncChanged
	f.mu.Unlock()
	if syncDel != nil {
		if err := syncDel(ctx, cur.ID(), baseRev); err != nil {
			return nil, err
		}
	}
	if err := f.store.Delete(cur.ID(), baseRev); err != nil {
		return nil, err
	}
	if ed, edBoard := f.Editing(); ed != nil && edBoard == cur.ID() {
		_ = f.DiscardEdit()
	}
	f.pokeSubs()
	f.publish(Event{Action: "deleted", ID: cur.ID(), Path: cur.Path()})
	f.Changed.Emit(struct{}{})
	if syncChanged != nil {
		go syncChanged()
	}
	return map[string]any{"deleted": cur.ID()}, nil
}

func (f *Feature) cmdOpen(params map[string]any) (map[string]any, error) {
	if ed, _ := f.Editing(); ed != nil {
		return nil, errors.New("cannot open another dashboard while the on-device editor is active")
	}
	key := firstStr(params, "path", "id")
	d, ok := f.store.Get(key)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", key)
	}
	vp := firstStr(params, "view")
	f.SetActive(d.Path(), vp)
	f.mu.Lock()
	fn := f.onOpen
	f.mu.Unlock()
	if fn != nil {
		fn(d.Path(), vp)
	}
	f.publish(Event{Action: "opened", ID: d.ID(), Path: d.Path(), View: vp, Rev: d.Rev()})
	return map[string]any{"opened": d.Path(), "title": d.Title()}, nil
}

func (f *Feature) cmdClose() (map[string]any, error) {
	f.mu.Lock()
	fn := f.onClose
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
	f.publish(Event{Action: "closed"})
	return map[string]any{"closed": true}, nil
}

func (f *Feature) cmdStartEdit(params map[string]any) (map[string]any, error) {
	key := firstStr(params, "id", "path")
	if key == "" {
		if d, _ := f.Active(); d != nil {
			key = d.ID()
		}
	}
	sess, err := f.StartEdit(key)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	fn := f.onOpen
	f.mu.Unlock()
	if fn != nil {
		fn(sess.Doc().Path(), "")
	}
	return map[string]any{"editing": sess.Doc().ID(), "rev": sess.BaseRev()}, nil
}

func (f *Feature) cmdSetDefault(params map[string]any) (map[string]any, error) {
	key := firstStr(params, "path", "id")
	d, ok := f.store.Get(key)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", key)
	}
	lp := LocalPath(d.Path(), "")
	f.mu.Lock()
	fn := f.onSetDefault
	f.mu.Unlock()
	if fn != nil {
		if err := fn(lp); err != nil {
			return nil, err
		}
	} else {
		if err := config.Set().Dashboard().Path(lp); err != nil {
			return nil, err
		}
	}
	f.SetActive(d.Path(), "")
	f.publish(Event{Action: "default_changed", ID: d.ID(), Path: d.Path(), Rev: d.Rev()})
	return map[string]any{"default": d.Path()}, nil
}

func (f *Feature) cmdExport(ctx context.Context, params map[string]any) (map[string]any, error) {
	key := firstStr(params, "id", "path")
	d, ok := f.store.Get(key)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", key)
	}
	includeEnts, _ := params["entities"].(bool)
	if !includeEnts {
		includeEnts, _ = params["include_entities"].(bool)
	}
	catalog, _ := f.FetchCatalog(ctx)
	b, err := dashdoc.Export(d, dashdoc.ExportOptions{
		IncludeEntities: includeEnts,
		AppVersion:      "techo5",
	}, catalog)
	if err != nil {
		return nil, err
	}
	raw, err := dashdoc.MarshalBundle(b)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"filename": d.Path() + ".dashboard.json",
		"bundle":   b,
		"json":     string(raw),
	}, nil
}

func (f *Feature) cmdImport(ctx context.Context, params map[string]any) (map[string]any, error) {
	var raw []byte
	switch v := params["file"].(type) {
	case string:
		raw = []byte(v)
	case map[string]any:
		var err error
		raw, err = json.Marshal(v)
		if err != nil {
			return nil, err
		}
	default:
		if s := firstStr(params, "json"); s != "" {
			raw = []byte(s)
		} else {
			return nil, errors.New("dashboardImport requires file or json")
		}
	}
	title := strings.TrimSpace(firstStr(params, "title", "name"))
	keepIDs, _ := params["keep_entities"].(bool)
	var catalog []dashdoc.CatalogEntity
	if !keepIDs {
		catalog, _ = f.FetchCatalog(ctx)
	}
	sz := f.ScreenSize()
	res, err := dashdoc.Import(raw, dashdoc.FillOptions{
		Title:        title,
		ExistingPath: f.store.Paths(),
		ScreenWidth:  sz.Width,
		ScreenHeight: sz.Height,
	}, keepIDs, catalog, nil)
	if err != nil {
		return nil, err
	}
	res.Doc, err = f.saveDoc(ctx, res.Doc, "", true)
	if err != nil {
		return nil, err
	}
	if setDef, _ := params["set_default"].(bool); setDef {
		_, _ = f.cmdSetDefault(map[string]any{"path": res.Doc.Path()})
	}
	return map[string]any{
		"id":              res.Doc.ID(),
		"path":            res.Doc.Path(),
		"rev":             res.Doc.Rev(),
		"skin":            res.Skin,
		"missing_plugins": res.MissingPlugins,
	}, nil
}

func (f *Feature) cmdFromTemplate(ctx context.Context, params map[string]any) (map[string]any, error) {
	tplID := firstStr(params, "template", "template_id")
	var chosen *dashdoc.Template
	for _, t := range dashdoc.BuiltinTemplates() {
		if t.ID == tplID {
			cp := t
			chosen = &cp
			break
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("template %q not found", tplID)
	}
	title := strings.TrimSpace(firstStr(params, "title", "name"))
	if title == "" {
		title = chosen.Name
	}
	catalog, _ := f.FetchCatalog(ctx)
	sz := f.ScreenSize()
	doc, err := dashdoc.FillTemplate(*chosen, catalog, dashdoc.FillOptions{
		Title:        title,
		ExistingPath: f.store.Paths(),
		ScreenWidth:  sz.Width,
		ScreenHeight: sz.Height,
	})
	if err != nil {
		return nil, err
	}
	doc, err = f.saveDoc(ctx, doc, "", true)
	if err != nil {
		return nil, err
	}
	if setDef, _ := params["set_default"].(bool); setDef {
		_, _ = f.cmdSetDefault(map[string]any{"path": doc.Path()})
	}
	return map[string]any{
		"id":   doc.ID(),
		"path": doc.Path(),
		"rev":  doc.Rev(),
		"skin": chosen.Skin,
		"doc":  doc.Raw(),
	}, nil
}

func (f *Feature) cmdSettings(params map[string]any) (*dashdoc.SettingsPanel, error) {
	key := firstStr(params, "id", "path")
	d, ok := f.store.Get(key)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", key)
	}
	target := parseSelection(params)
	return dashdoc.SettingsFor(d, target)
}

func (f *Feature) cmdApplySetting(ctx context.Context, params map[string]any) (map[string]any, error) {
	key := firstStr(params, "id", "path")
	d, ok := f.store.Get(key)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", key)
	}
	baseRev := firstStr(params, "rev", "base")
	if baseRev == "" || d.Rev() != baseRev {
		return nil, fmt.Errorf("%w, now %s", ErrStaleRev, d.Rev())
	}
	settingKey := firstStr(params, "key", "field")
	if settingKey == "" {
		return nil, errors.New("dashboardSetting requires key")
	}
	target := parseSelection(params)
	next, err := dashdoc.ApplySetting(d, target, settingKey, params["value"])
	if err != nil {
		return nil, err
	}
	next, err = f.saveDoc(ctx, next, baseRev, false)
	if err != nil {
		return nil, err
	}
	panel, _ := dashdoc.SettingsFor(next, target)
	return map[string]any{
		"id":       next.ID(),
		"rev":      next.Rev(),
		"doc":      next.Raw(),
		"settings": panel,
	}, nil
}

func (f *Feature) cmdPreview(ctx context.Context, params map[string]any) (*PreviewResult, error) {
	key := firstStr(params, "id", "path")
	d, ok := f.store.Get(key)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", key)
	}
	req := PreviewRequest{
		ID:       d.ID(),
		View:     firstStr(params, "view"),
		Width:    intParam(params, "width", f.ScreenSize().Width),
		Height:   intParam(params, "height", f.ScreenSize().Height),
		Scroll:   intParam(params, "scroll", 0),
		Ratio:    floatParam(params, "ratio", 1.0),
		Edit:     boolParam(params, "edit", true),
		ClientID: firstStr(params, "client_id"),
	}
	if dv, ok := params["dark"].(bool); ok {
		req.Dark = &dv
	}
	f.SetPreviewTarget(d.ID(), req.View)
	if f.direct != nil {
		f.direct.NotePreview()
	}
	f.mu.Lock()
	handler := f.onPreview
	f.mu.Unlock()
	if handler == nil {
		return nil, errors.New("preview renderer not available")
	}
	return handler(ctx, d, req)
}

func (f *Feature) cmdEntityStates(params map[string]any) map[string]any {
	snap := f.entities.Snapshot()
	if ids, ok := params["entity_ids"].([]any); ok && len(ids) > 0 {
		filtered := map[string]EntityRecord{}
		for _, raw := range ids {
			if id, ok := raw.(string); ok {
				if rec, exists := snap[id]; exists {
					filtered[id] = rec
				}
			}
		}
		return map[string]any{"states": filtered, "connected": f.entities.Connected()}
	}
	return map[string]any{"states": snap, "connected": f.entities.Connected()}
}

func (f *Feature) cmdCatalog(ctx context.Context) map[string]any {
	cat, err := f.FetchCatalog(ctx)
	if err == nil && len(cat) > 0 {
		items := make([]map[string]any, 0, len(cat))
		for _, e := range cat {
			items = append(items, map[string]any{
				"entity_id":     e.EntityID,
				"domain":        e.Domain,
				"friendly_name": e.FriendlyName,
				"state":         e.State,
				"area":          e.AreaName,
			})
		}
		return map[string]any{"entities": items, "connected": true}
	}
	snap := f.entities.Snapshot()
	items := make([]map[string]any, 0, len(snap))
	for id, rec := range snap {
		dom, _, _ := strings.Cut(id, ".")
		fn, _ := rec.Attributes["friendly_name"].(string)
		items = append(items, map[string]any{
			"entity_id":     id,
			"domain":        dom,
			"friendly_name": fn,
			"state":         rec.State,
		})
	}
	return map[string]any{"entities": items, "connected": f.entities.Connected()}
}

func (f *Feature) cmdSyncConfigure(params map[string]any) (map[string]any, error) {
	role := firstStr(params, "role")
	switch role {
	case "leader":
		var followers []string
		if raw, ok := params["followers"].([]any); ok {
			for _, v := range raw {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					followers = append(followers, strings.TrimSpace(s))
				}
			}
		}
		if err := Sync().ConfigureLeader(followers); err != nil {
			return nil, err
		}
		return map[string]any{"state": f.store.SyncState()}, nil
	case "follower":
		leader := firstStr(params, "leader")
		if err := Sync().ConfigureFollower(leader); err != nil {
			return nil, err
		}
		return map[string]any{"state": f.store.SyncState()}, nil
	default:
		return nil, errors.New("role must be leader or follower")
	}
}

func parseSelection(params map[string]any) dashdoc.Selection {
	if tm, ok := params["target"].(map[string]any); ok {
		params = tm
	}
	return dashdoc.Selection{
		Kind:    firstStr(params, "kind"),
		View:    firstStr(params, "view"),
		Band:    firstStr(params, "band"),
		Section: intParam(params, "section", 0),
		Dock:    intParam(params, "dock", 0),
		Index:   intParam(params, "index", 0),
		ID:      firstStr(params, "target_id"),
	}
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func intParam(m map[string]any, key string, def int) int {
	switch v := m[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return def
}

func floatParam(m map[string]any, key string, def float64) float64 {
	switch v := m[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	}
	return def
}

func boolParam(m map[string]any, key string, def bool) bool {
	if b, ok := m[key].(bool); ok {
		return b
	}
	return def
}
