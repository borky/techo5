//go:build !dot

package dashboard

import (
	"strings"
	"sync/atomic"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
)

// LocalBoard carries the live state of a local dashboard rendered directly by display/board_*.go.
type LocalBoard struct {
	Doc         *dashdoc.Doc
	ViewPath    string
	Editing     bool
	Session     *dashdoc.EditorSession
	Unreachable bool
	Connected   bool
}

var localVersion atomic.Uint64

func wireLocalBoards(f *Feature) {
	b := boards.Get()
	b.Changed.Listen(func(struct{}) {
		localVersion.Add(1)
		f.Changed.Emit(struct{}{})
	})
	b.Events.Listen(func(ev boards.Event) {
		switch ev.Action {
		case "created", "updated", "deleted", "sync_applied", "default_changed":
			localVersion.Add(1)
			f.listBoards(config.Get().Dashboard)
			f.Changed.Emit(struct{}{})
		}
	})
	b.SetHooks(
		func(boardPath, viewPath string) {
			lp := boards.LocalPath(boardPath, viewPath)
			f.mu.Lock()
			f.tempActive, f.tempMode, f.tempPath, f.tempPathSet = true, config.DashboardDrawn, lp, true
			f.mu.Unlock()
			localVersion.Add(1)
			f.Asked.Emit(true)
			f.Changed.Emit(struct{}{})
		},
		func() {
			f.Hide()
		},
		func(localPath string) error {
			if err := config.Set().Dashboard().Path(localPath); err != nil {
				return err
			}
			if f.Mode() == config.DashboardOff {
				_ = config.Set().Dashboard().Mode(config.DashboardDrawn)
				f.mode.Set(config.DashboardDrawn.Label())
			}
			f.listBoards(config.Get().Dashboard)
			f.Changed.Emit(struct{}{})
			return nil
		},
		nil,
	)
}

// allBoardChoices returns local boards first (never persisted in config.Dashboard.Known), followed
// by Home Assistant's known boards. Colliding titles get a " (local)" suffix so chooseBoard stays
// unambiguous.
func allBoardChoices(known []config.DashboardChoice) []config.DashboardChoice {
	docs := boards.Get().Store().List()
	if len(docs) == 0 {
		return known
	}
	haLabels := make(map[string]bool, len(known))
	for _, k := range known {
		haLabels[strings.ToLower(k.Label)] = true
	}
	out := make([]config.DashboardChoice, 0, len(docs)+len(known))
	for _, d := range docs {
		label := d.Title()
		if haLabels[strings.ToLower(label)] {
			label += " (local)"
		}
		out = append(out, config.DashboardChoice{
			Label: label,
			Path:  boards.LocalPath(d.Path(), ""),
		})
	}
	return append(out, known...)
}

// boardGroupKey returns the dashboard-level grouping key used by fitBoards so each local board
// ("local:<path>" or "techo5://dashboard/<path>") gets its own first-view slot instead of
// collapsing under "local:" or "techo5:".
func boardGroupKey(p string) string {
	if bp, _, ok := boards.SplitLocalPath(p); ok {
		return "local:" + bp
	}
	dash, _, _ := strings.Cut(p, "/")
	return dash
}

func drawnLocal(path string) (Drawn, bool) {
	bp, vp, ok := boards.SplitLocalPath(path)
	if !ok {
		return Drawn{}, false
	}
	b := boards.Get()
	doc, exists := b.Store().Get(bp)
	if !exists {
		return Drawn{Problem: "Local dashboard not found."}, true
	}
	ed, edBoard := b.Editing()
	editing := ed != nil && edBoard == doc.ID()
	if editing {
		doc = ed.Doc()
		// While editing, view switching lives in the boards manager; do not let an explicit
		// open path overwrite the switched view on the next redraw.
		if av := b.ActiveViewFor(bp); av != "" {
			vp = av
		}
	}
	if vp == "" {
		vp = b.ActiveViewFor(bp)
	}
	b.SetActive(bp, vp)
	return Drawn{
		Local: &LocalBoard{
			Doc:         doc,
			ViewPath:    vp,
			Editing:     editing,
			Session:     ed,
			Unreachable: b.EntitiesStore().Unreachable() && doc.HasHAOnlyEntities(),
			Connected:   b.EntitiesStore().Connected(),
		},
		Version: localVersion.Load() + 1,
	}, true
}

// LocalPathNormalized preserves techo5:// and local: paths intact without stripping slashes incorrectly.
func navPathNormalized(p string) string {
	s := strings.TrimSpace(p)
	if boards.IsLocalPath(s) {
		if bp, vp, ok := boards.SplitLocalPath(s); ok {
			return boards.LocalPath(bp, vp)
		}
	}
	return ""
}
