//go:build !dot

// Package boards manages local on-device dashboards: atomic JSON storage, persistent live HA
// subscriptions with offline caching, unified command execution, deep-link routing, and optional
// multi-device sync.
package boards

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	esphome "github.com/ygelfand/go-esphome-device"

	"github.com/HuskerMinion/techo5/echod/internal/component"
	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/layout"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hook"
	"github.com/HuskerMinion/techo5/echod/internal/lib/safe"
)

func init() {
	component.Register(component.Device, Get(), component.Order(38))
	_ = Sync()
}

// Event is published on the "dashboards" topic whenever any dashboard or active view changes.
type Event struct {
	Topic  string `json:"topic"`
	Action string `json:"action"` // created, updated, deleted, opened, closed, edit_opened, edit_closed, default_changed, sync_applied
	ID     string `json:"id,omitempty"`
	Path   string `json:"path,omitempty"`
	View   string `json:"view,omitempty"`
	Rev    string `json:"rev,omitempty"`
}

// PreviewRequest asks the registered PreviewHost to render an offscreen JPEG + EditCanvasReport.
type PreviewRequest struct {
	ID       string  `json:"id"`
	View     string  `json:"view,omitempty"`
	Width    int     `json:"width"`
	Height   int     `json:"height"`
	Scroll   int     `json:"scroll,omitempty"`
	Dark     *bool   `json:"dark,omitempty"`
	Ratio    float64 `json:"ratio,omitempty"`
	Edit     bool    `json:"edit,omitempty"`
	ClientID string  `json:"client_id,omitempty"`
}

// PreviewResult is returned by dashboardPreview.
type PreviewResult struct {
	ImageBase64 string                   `json:"image"`
	MIME        string                   `json:"mime"`
	Rev         string                   `json:"rev"`
	Scroll      int                      `json:"scroll"`
	MaxScroll   int                      `json:"max_scroll"`
	Report      dashdoc.EditCanvasReport `json:"report"`
}

// HistoryPoint is one sampled numeric value for a mini-graph card.
type HistoryPoint struct {
	At    time.Time
	Value float64
}

// Feature is the singleton local dashboards manager.
type Feature struct {
	// Changed fires when the displayed dashboard or its entity states update.
	Changed hook.Hook[struct{}]
	// Events publishes structured dashboard topic updates for remote clients and listeners.
	Events hook.Hook[Event]

	store    *Store
	entities *EntityStore
	direct   *directHub

	mu           sync.Mutex
	activeID     string
	activeView   string
	recentViews  []string // ring of up to 3 recently visited "board/view" keys
	previewID    string
	previewView  string
	editor       *dashdoc.EditorSession
	editorBoard  string
	screenSize   dashdoc.Size
	live         *hass.Live
	watch        *hass.EntityWatch
	subDirty     chan struct{}
	retryNowCh   chan struct{}
	history      map[string]historyEntry
	forecasts    map[string]forecastEntry
	templatesSub map[string]bool

	// Hooks wired by display / dashboard / sync without circular imports.
	onOpen        func(boardPath, viewPath string)
	onClose       func()
	onSetDefault  func(localPath string) error
	onOpenLink    func(dl DeepLink) bool
	onPreview     func(ctx context.Context, doc *dashdoc.Doc, req PreviewRequest) (*PreviewResult, error)
	onScreenShot  func(ctx context.Context) ([]byte, error)
	onSyncWrite   func(ctx context.Context, doc *dashdoc.Doc, baseRev string) (*dashdoc.Doc, error)
	onSyncDelete  func(ctx context.Context, id, baseRev string) error
	onSyncChanged func()
	syncReadOnly  func() (bool, string)
	syncProbe     func(ctx context.Context) bool
}

type historyEntry struct {
	points []HistoryPoint
	at     time.Time
	hours  int
}

type forecastEntry struct {
	days []hass.Day
	at   time.Time
}

var (
	once   sync.Once
	shared *Feature
)

// Get returns the shared local dashboards manager.
func Get() *Feature {
	once.Do(func() {
		dir := filepath.Join(layout.StateDir, "dashboards")
		shared = NewFeature(dir)
	})
	return shared
}

// NewFeature builds an isolated Feature rooted at dir (useful for tests).
func NewFeature(dir string) *Feature {
	st := NewStore(dir)
	es := NewEntityStore(dir)
	es.Seed()
	f := &Feature{
		store:        st,
		entities:     es,
		screenSize:   dashdoc.Size{Width: 1280, Height: 800},
		subDirty:     make(chan struct{}, 1),
		retryNowCh:   make(chan struct{}, 1),
		history:      map[string]historyEntry{},
		forecasts:    map[string]forecastEntry{},
		templatesSub: map[string]bool{},
	}
	f.direct = newDirectHub(es, func() {
		f.Changed.Emit(struct{}{})
	})
	es.WatchAny(func(string) {
		f.Changed.Emit(struct{}{})
	})
	return f
}

func (f *Feature) Name() string { return "boards" }

// Entities returns no additional ESPHome entities; local boards integrate cleanly into
// feature/dashboard's existing Dashboard and Dashboard to show selects.
func (f *Feature) Entities() []esphome.Entity { return nil }

func (f *Feature) Restore(config.Config) {}

// Run maintains the persistent Home Assistant WebSocket session for local dashboards with
// exponential backoff, protocol keepalive, and dynamic exact-set entity subscriptions.
func (f *Feature) Run(ctx context.Context) error {
	defer f.shutdown()
	f.syncDirectBindings()
	go f.direct.Run(ctx)

	// Periodically probe sync leader reachability when running as a follower.
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				f.mu.Lock()
				probe := f.syncProbe
				f.mu.Unlock()
				if probe != nil {
					pCtx, pCancel := context.WithTimeout(ctx, 10*time.Second)
					probe(pCtx)
					pCancel()
				}
			}
		}
	}()

	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !hass.Get().Ready() || len(f.store.List()) == 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-f.subDirty:
			case <-f.retryNowCh:
			case <-time.After(15 * time.Second):
			}
			continue
		}

		// Connection-lifetime context: OpenLive ties the socket lifetime to this context, so we
		// only cancel it on dial timeout (>10s) or when the connection loop exits!
		connCtx, connCancel := context.WithCancel(ctx)
		dialTimer := time.AfterFunc(10*time.Second, connCancel)
		live, err := hass.Get().OpenLive(connCtx)
		dialTimer.Stop()
		if err != nil {
			connCancel()
			f.entities.SetConnected(false)
			f.Changed.Emit(struct{}{})
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-f.retryNowCh:
				backoff = time.Second
			case <-time.After(backoff):
				backoff = min(backoff*2, 10*time.Second)
			}
			continue
		}

		connStarted := time.Now()
		live.Keepalive(connCtx, 10*time.Second, 25*time.Second)
		watch := hass.NewEntityWatch(live, func(e hass.LiveEntity) {
			f.entities.Update(e)
		}, func(id string) {
			f.entities.Remove(id)
			f.entities.MarkHAUnavailable(id)
			if f.direct != nil {
				f.direct.poke()
			}
		})
		watch.OnMissing(func(ids []string) {
			for _, id := range ids {
				f.entities.MarkHAUnavailable(id)
			}
			if len(ids) > 0 && f.direct != nil {
				f.direct.poke()
			}
		})

		f.mu.Lock()
		f.live = live
		f.watch = watch
		f.templatesSub = map[string]bool{}
		f.mu.Unlock()
		f.entities.SetConnected(true)
		f.Changed.Emit(struct{}{})

		f.syncSubscriptions(connCtx, live, watch)

		histTick := time.NewTicker(2 * time.Minute)
		alive := true
		for alive {
			select {
			case <-ctx.Done():
				alive = false
			case <-live.Done():
				alive = false
			case <-f.subDirty:
				f.syncSubscriptions(connCtx, live, watch)
			case <-histTick.C:
				f.refreshExtras(connCtx, live)
			}
		}
		histTick.Stop()
		watch.Close()
		live.Close()
		connCancel()

		f.mu.Lock()
		if f.live == live {
			f.live = nil
			f.watch = nil
		}
		f.mu.Unlock()
		f.entities.SetConnected(false)
		f.Changed.Emit(struct{}{})
		time.AfterFunc(unreachableGrace+100*time.Millisecond, func() {
			f.Changed.Emit(struct{}{})
		})

		// Reset backoff only after a healthy session (>=10s); otherwise back off to avoid tight loops.
		if time.Since(connStarted) >= 10*time.Second {
			backoff = time.Second
		} else {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-f.retryNowCh:
				backoff = time.Second
			case <-time.After(backoff):
				backoff = min(backoff*2, 10*time.Second)
			}
		}
	}
}

func (f *Feature) shutdown() {
	_ = f.store.Flush()
	f.entities.Flush(f.allReferencedEntities(), true)
}

// RetryNow wakes the HA connection loop immediately (e.g., on network-up).
func (f *Feature) RetryNow() {
	select {
	case f.retryNowCh <- struct{}{}:
	default:
	}
}

func (f *Feature) pokeSubs() {
	f.syncDirectBindings()
	select {
	case f.subDirty <- struct{}{}:
	default:
	}
}

func (f *Feature) syncDirectBindings() {
	if f.direct == nil {
		return
	}
	merged := map[string]dashdoc.DirectDevice{}
	collect := func(id string) {
		if id == "" {
			return
		}
		if d, ok := f.store.Get(id); ok {
			for eid, dd := range d.DirectDevices() {
				merged[eid] = dd
			}
		}
	}
	f.mu.Lock()
	activeID, previewID, ed := f.activeID, f.previewID, f.editor
	f.mu.Unlock()
	collect(activeID)
	collect(previewID)
	if ed != nil && ed.Doc() != nil {
		for eid, dd := range ed.Doc().DirectDevices() {
			merged[eid] = dd
		}
	}
	// If no active board has been selected yet, bind direct devices from the first stored board so
	// cold-start opening has live states ready immediately.
	if len(merged) == 0 {
		for _, d := range f.store.List() {
			for eid, dd := range d.DirectDevices() {
				merged[eid] = dd
			}
		}
	}
	f.direct.SetBindings(merged)
}

// ProbeDirect tests a direct LAN HTTP device configuration and returns discovered capabilities.
func (f *Feature) ProbeDirect(ctx context.Context, dd dashdoc.DirectDevice) DirectProbeResult {
	if f.direct == nil {
		return DirectProbeResult{Protocol: dd.Protocol, Kind: dd.Kind, Error: "direct hub unavailable"}
	}
	return f.direct.Probe(ctx, dd)
}

// DirectBindingFor returns the direct HTTP device binding for entityID, if any.
func (f *Feature) DirectBindingFor(entityID string) (dashdoc.DirectDevice, bool) {
	if f.direct == nil {
		return dashdoc.DirectDevice{}, false
	}
	return f.direct.Get(entityID)
}

// SetBoardVisible informs the direct-device poller whether a local dashboard is currently visible
// on screen so LAN polling pauses completely when the clock or another page is up.
func (f *Feature) SetBoardVisible(visible bool) {
	if f.direct != nil {
		f.direct.SetVisible(visible)
	}
}

func (f *Feature) Store() *Store               { return f.store }
func (f *Feature) EntitiesStore() *EntityStore { return f.entities }

// SetScreenSize records the device's logical screen size for blank/template created_size.
func (f *Feature) SetScreenSize(w, h int) {
	if w <= 0 || h <= 0 {
		return
	}
	f.mu.Lock()
	f.screenSize = dashdoc.Size{Width: w, Height: h}
	f.mu.Unlock()
}

// ScreenSize returns the recorded logical screen size.
func (f *Feature) ScreenSize() dashdoc.Size {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.screenSize
}

// Hook registration methods used by display, dashboard, and sync packages.
func (f *Feature) SetHooks(open func(boardPath, viewPath string), closeFn func(), setDefault func(string) error, openLink func(DeepLink) bool) {
	f.mu.Lock()
	f.onOpen, f.onClose, f.onSetDefault, f.onOpenLink = open, closeFn, setDefault, openLink
	f.mu.Unlock()
}

func (f *Feature) SetPreviewHandler(fn func(ctx context.Context, doc *dashdoc.Doc, req PreviewRequest) (*PreviewResult, error)) {
	f.mu.Lock()
	f.onPreview = fn
	f.mu.Unlock()
}

// SetScreenShotHook registers the display screenshot provider for /dashboards/api/screen.png.
func (f *Feature) SetScreenShotHook(fn func(ctx context.Context) ([]byte, error)) {
	f.mu.Lock()
	f.onScreenShot = fn
	f.mu.Unlock()
}

// ScreenShot captures a PNG of the device's current screen if a screenshot hook is wired.
func (f *Feature) ScreenShot(ctx context.Context) ([]byte, error) {
	f.mu.Lock()
	fn := f.onScreenShot
	f.mu.Unlock()
	if fn == nil {
		return nil, errors.New("screen capture unavailable on this device")
	}
	return fn(ctx)
}

func (f *Feature) SetSyncHooks(write func(context.Context, *dashdoc.Doc, string) (*dashdoc.Doc, error), del func(context.Context, string, string) error, changed func(), readOnly func() (bool, string), probe func(context.Context) bool) {
	f.mu.Lock()
	f.onSyncWrite, f.onSyncDelete, f.onSyncChanged, f.syncReadOnly, f.syncProbe = write, del, changed, readOnly, probe
	f.mu.Unlock()
}

// SetOpenLinkHook registers the device screen opener for non-dashboard techo5:// deep links.
func (f *Feature) SetOpenLinkHook(fn func(DeepLink) bool) {
	f.mu.Lock()
	f.onOpenLink = fn
	f.mu.Unlock()
}

// SetActive records which local board & view is currently visible (purely in RAM — no flash write).
func (f *Feature) SetActive(boardPath, viewPath string) {
	doc, ok := f.store.Get(boardPath)
	if !ok {
		return
	}
	if viewPath == "" {
		if vs := doc.Views(); len(vs) > 0 {
			viewPath = vs[0].Path()
		}
	}
	f.mu.Lock()
	changed := f.activeID != doc.ID() || f.activeView != viewPath
	f.activeID = doc.ID()
	f.activeView = viewPath
	key := doc.ID() + "/" + viewPath
	// Keep last 3 visited views in recentViews for instant switching.
	next := []string{key}
	for _, r := range f.recentViews {
		if r != key && len(next) < 3 {
			next = append(next, r)
		}
	}
	f.recentViews = next
	f.mu.Unlock()
	if changed {
		f.pokeSubs()
		f.Changed.Emit(struct{}{})
	}
}

// Active returns the currently active local Doc and view path (or working copy when editing).
func (f *Feature) Active() (*dashdoc.Doc, string) {
	f.mu.Lock()
	id, vp := f.activeID, f.activeView
	ed, edBoard := f.editor, f.editorBoard
	f.mu.Unlock()
	if ed != nil && edBoard == id {
		return ed.Doc(), vp
	}
	if id != "" {
		if d, ok := f.store.Get(id); ok {
			return d, vp
		}
	}
	return nil, ""
}

// ActiveViewFor returns the active view path for a boardPath (defaulting to its first view).
func (f *Feature) ActiveViewFor(boardPath string) string {
	doc, ok := f.store.Get(boardPath)
	if !ok {
		return ""
	}
	f.mu.Lock()
	if f.activeID == doc.ID() && f.activeView != "" {
		vp := f.activeView
		f.mu.Unlock()
		if _, ok := doc.View(vp); ok {
			return vp
		}
	} else {
		f.mu.Unlock()
	}
	if vs := doc.Views(); len(vs) > 0 {
		return vs[0].Path()
	}
	return ""
}

// NavigateView switches to viewPath within the current board (in RAM only, zero flash writes).
func (f *Feature) NavigateView(viewPath string) bool {
	f.mu.Lock()
	id := f.activeID
	f.mu.Unlock()
	doc, ok := f.store.Get(id)
	if !ok {
		return false
	}
	v, ok := doc.View(viewPath)
	if !ok {
		return false
	}
	f.SetActive(doc.Path(), v.Path())
	return true
}

// SetPreviewTarget adds a previewed board/view to the entity subscription plan.
func (f *Feature) SetPreviewTarget(id, viewPath string) {
	f.mu.Lock()
	changed := f.previewID != id || f.previewView != viewPath
	f.previewID, f.previewView = id, viewPath
	f.mu.Unlock()
	if changed {
		f.pokeSubs()
	}
}

// Editing reports whether the on-device editor session is open, and for which board.
func (f *Feature) Editing() (*dashdoc.EditorSession, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.editor, f.editorBoard
}

// StartEdit opens an on-device editor session for idOrPath (checking platform and sync read-only gate).
func (f *Feature) StartEdit(idOrPath string) (*dashdoc.EditorSession, error) {
	if !supportsOnDeviceEdit {
		return nil, errors.New("on-device editor is not available on this screen")
	}
	if ro, reason := f.IsReadOnly(); ro {
		return nil, errors.New(reason)
	}
	doc, ok := f.store.Get(idOrPath)
	if !ok {
		return nil, fmt.Errorf("dashboard %q not found", idOrPath)
	}
	f.mu.Lock()
	if f.editor != nil {
		if f.editorBoard == doc.ID() {
			existing := f.editor
			f.mu.Unlock()
			return existing, nil
		}
		other := f.editorBoard
		f.mu.Unlock()
		return nil, fmt.Errorf("another dashboard (%q) is already being edited on device", other)
	}
	sess := dashdoc.NewEditorSession(doc)
	f.editor = sess
	f.editorBoard = doc.ID()
	f.activeID = doc.ID()
	if f.activeView == "" {
		if vs := doc.Views(); len(vs) > 0 {
			f.activeView = vs[0].Path()
		}
	}
	f.mu.Unlock()
	f.pokeSubs()
	f.publish(Event{Action: "edit_opened", ID: doc.ID(), Path: doc.Path(), Rev: doc.Rev()})
	f.Changed.Emit(struct{}{})
	return sess, nil
}

// FinishEdit saves the on-device editor's working copy with strict rev check; keeps edit mode
// open on transient save failure (e.g. leader unreachable) and refuses clobbering on stale rev.
func (f *Feature) FinishEdit(ctx context.Context) error {
	f.mu.Lock()
	sess, id := f.editor, f.editorBoard
	f.mu.Unlock()
	if sess == nil {
		return nil
	}
	if sess.Changed() {
		doc := sess.Doc()
		baseRev := sess.BaseRev()
		if cur, ok := f.store.Get(id); !ok || cur.Rev() != baseRev {
			// Changed elsewhere while edited: discard and refuse clobber.
			f.mu.Lock()
			f.editor = nil
			f.editorBoard = ""
			f.mu.Unlock()
			f.publish(Event{Action: "edit_closed", ID: id})
			f.Changed.Emit(struct{}{})
			return errors.New("changed elsewhere while it was edited")
		}
		if _, err := f.saveDoc(ctx, doc, baseRev, true); err != nil {
			// Transient failure (e.g. sync leader unreachable): keep edit mode & edits intact!
			return err
		}
	}
	f.mu.Lock()
	f.editor = nil
	f.editorBoard = ""
	f.mu.Unlock()
	f.pokeSubs()
	f.publish(Event{Action: "edit_closed", ID: id})
	f.Changed.Emit(struct{}{})
	return nil
}

// DiscardEdit closes edit mode without saving. Discarding drops local edits and is always safe
// even if the dashboard changed elsewhere while editing.
func (f *Feature) DiscardEdit() error {
	f.mu.Lock()
	sess, id := f.editor, f.editorBoard
	if sess == nil {
		f.mu.Unlock()
		return nil
	}
	f.editor = nil
	f.editorBoard = ""
	f.mu.Unlock()
	f.pokeSubs()
	f.publish(Event{Action: "edit_closed", ID: id})
	f.Changed.Emit(struct{}{})
	return nil
}

// IsReadOnly returns whether edits are currently blocked (e.g., sync follower whose leader is unreachable).
func (f *Feature) IsReadOnly() (bool, string) {
	f.mu.Lock()
	fn := f.syncReadOnly
	f.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return false, ""
}

// CallService invokes a Home Assistant service without queuing on failure, transparently routing
// direct-bound lights and switches to their local HTTP endpoint when standalone or when HA is down.
func (f *Feature) CallService(ctx context.Context, domain, service string, data map[string]any) error {
	entityID, _ := data["entity_id"].(string)
	hasDirect := false
	if entityID != "" && f.direct != nil {
		_, hasDirect = f.direct.Get(entityID)
	}
	directOnly := hasDirect && (dashdoc.IsDirectVirtualEntity(entityID) || data["preset_id"] != nil || data["preset"] != nil)

	f.mu.Lock()
	live := f.live
	f.mu.Unlock()

	if directOnly || (hasDirect && (live == nil || !f.entities.Connected() || f.entities.IsHAUnavailable(entityID))) {
		stalledOnly := !directOnly && live != nil && f.entities.Connected() && f.entities.IsHAStalledOnly(entityID)
		err := f.direct.Call(ctx, entityID, domain, service, data)
		if err == nil || !stalledOnly {
			return err
		}
		// Direct LAN failed while we only skipped HA because of a prior stall; clear the stall
		// mark and fall through to try Home Assistant again.
		f.entities.ClearHAStalled(entityID)
	}
	if live == nil {
		f.entities.RecordTapFailure()
		f.Changed.Emit(struct{}{})
		return errors.New("Home Assistant unreachable")
	}
	// When a direct LAN fallback exists, resolve toggle into explicit turn_on/turn_off before
	// calling HA (so a slow HA that actually acted is never reversed by a fallback toggle) and give
	// HA a short 3s budget so the fallback still has a fresh context to reach the LAN device.
	haService := service
	haTimeout := 15 * time.Second
	if hasDirect {
		haTimeout = 3 * time.Second
		if service == "toggle" {
			cur, _ := f.entities.Get(entityID)
			if cur.State == "on" {
				haService = "turn_off"
			} else {
				haService = "turn_on"
			}
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, haTimeout)
	defer cancel()
	if err := live.CallService(callCtx, domain, haService, data); err != nil {
		// Only mark Home Assistant unreachable when the socket itself is down or failed to send,
		// never on HA service/validation errors or long-running script timeouts.
		socketDown := false
		select {
		case <-live.Done():
			socketDown = true
		default:
		}
		errMsg := strings.ToLower(err.Error())
		isConnErr := socketDown || strings.Contains(errMsg, "connection ended") || strings.Contains(errMsg, "closed") || strings.Contains(errMsg, "broken pipe")
		isTimeout := errors.Is(err, context.DeadlineExceeded) || strings.Contains(errMsg, "deadline exceeded")
		if hasDirect && (isConnErr || isTimeout) {
			// Flag stalled BEFORE calling direct.Call so the async post-call poll updates displayed
			// state when direct.Call succeeds. Clear the stall mark if the LAN fallback itself
			// fails so a dead LAN IP never locks out a healthy Home Assistant!
			f.entities.MarkHAStalled(entityID)
			fbCtx, fbCancel := context.WithTimeout(context.Background(), 4*time.Second)
			derr := f.direct.Call(fbCtx, entityID, domain, haService, data)
			fbCancel()
			if derr == nil {
				return nil
			}
			f.entities.ClearHAStalled(entityID)
		}
		if isConnErr {
			f.entities.RecordTapFailure()
			f.Changed.Emit(struct{}{})
		}
		return err
	}
	if f.entities.ClearTapFailure() {
		f.Changed.Emit(struct{}{})
	}
	return nil
}

// ExecuteLink handles a techo5:// deep link.
func (f *Feature) ExecuteLink(raw string) error {
	dl, err := ParseLink(raw)
	if err != nil {
		return err
	}
	if dl.Kind == "dashboard" {
		bp := dl.Args[0]
		vp := ""
		if len(dl.Args) > 1 {
			vp = dl.Args[1]
		}
		if _, ok := f.store.Get(bp); !ok {
			return fmt.Errorf("dashboard %q not found", bp)
		}
		f.SetActive(bp, vp)
		f.mu.Lock()
		openFn := f.onOpen
		f.mu.Unlock()
		if openFn != nil {
			openFn(bp, vp)
		}
		return nil
	}
	f.mu.Lock()
	fn := f.onOpenLink
	f.mu.Unlock()
	if fn != nil && fn(dl) {
		return nil
	}
	return fmt.Errorf("route %q is not available on this device", dl.Kind)
}

// History returns cached numeric history points for entityID (empty when offline/not yet fetched).
func (f *Feature) History(entityID string) []HistoryPoint {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.history[entityID].points
}

// Forecast returns cached weather forecast days for entityID.
func (f *Feature) Forecast(entityID string) []hass.Day {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.forecasts[entityID].days
}

func (f *Feature) saveDoc(ctx context.Context, doc *dashdoc.Doc, baseRev string, immediate bool) (*dashdoc.Doc, error) {
	if ro, reason := f.IsReadOnly(); ro {
		return nil, errors.New(reason)
	}
	f.mu.Lock()
	syncWrite := f.onSyncWrite
	syncChanged := f.onSyncChanged
	f.mu.Unlock()

	if syncWrite != nil {
		adopted, err := syncWrite(ctx, doc, baseRev)
		if err != nil {
			return nil, err
		}
		if adopted != nil {
			doc = adopted
		}
	}
	_, existed := f.store.Get(doc.ID())
	if err := f.store.Put(doc, baseRev, immediate); err != nil {
		return nil, err
	}
	f.pokeSubs()
	action := "updated"
	if !existed {
		action = "created"
	}
	f.publish(Event{Action: action, ID: doc.ID(), Path: doc.Path(), Rev: doc.Rev()})
	f.Changed.Emit(struct{}{})
	if syncChanged != nil {
		safe.Go("boards sync push", syncChanged)
	}
	return doc, nil
}

func (f *Feature) publish(ev Event) {
	ev.Topic = "dashboards"
	f.Events.Emit(ev)
}

// computeSubscriptionSet returns the union of entity IDs needed by:
// active view + docks, default board's first view, recently visited views (last 3),
// preview target, and unsaved editor working copy.
func (f *Feature) computeSubscriptionSet() []string {
	seen := map[string]bool{}
	addDocView := func(doc *dashdoc.Doc, vp string) {
		if doc == nil {
			return
		}
		for _, id := range doc.ViewEntities(vp) {
			seen[id] = true
		}
	}

	f.mu.Lock()
	activeID, activeView := f.activeID, f.activeView
	recent := append([]string(nil), f.recentViews...)
	prevID, prevView := f.previewID, f.previewView
	ed := f.editor
	f.mu.Unlock()

	if activeID != "" {
		if d, ok := f.store.Get(activeID); ok {
			addDocView(d, activeView)
		}
	}
	if defPath, defView, ok := SplitLocalPath(config.Get().Dashboard.Path); ok {
		if d, ok := f.store.Get(defPath); ok {
			addDocView(d, defView)
		}
	}
	for _, key := range recent {
		bid, vp, _ := strings.Cut(key, "/")
		if d, ok := f.store.Get(bid); ok {
			addDocView(d, vp)
		}
	}
	if prevID != "" {
		if d, ok := f.store.Get(prevID); ok {
			addDocView(d, prevView)
		}
	}
	if ed != nil {
		for _, id := range ed.Doc().ReferencedEntities() {
			seen[id] = true
		}
	}
	// If nothing active yet, subscribe first board's first view so cold start warms immediately.
	if len(seen) == 0 {
		if list := f.store.List(); len(list) > 0 {
			addDocView(list[0], "")
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	return out
}

func (f *Feature) allReferencedEntities() map[string]bool {
	seen := map[string]bool{}
	for _, d := range f.store.List() {
		for _, id := range d.ReferencedEntities() {
			seen[id] = true
		}
	}
	return seen
}

func (f *Feature) syncSubscriptions(ctx context.Context, live *hass.Live, watch *hass.EntityWatch) {
	ids := f.computeSubscriptionSet()
	if err := watch.Set(ctx, ids); err != nil {
		slog.Warn("boards: entity subscription update failed", "err", err)
	}
	f.refreshExtras(ctx, live)
}

func (f *Feature) refreshExtras(ctx context.Context, live *hass.Live) {
	doc, vp := f.Active()
	if doc == nil {
		return
	}
	v, ok := doc.View(vp)
	if !ok {
		return
	}
	now := time.Now()
	var needHist []struct {
		entity string
		hours  int
	}
	var needWeather []string
	var needTemplates []string

	inspect := func(c map[string]any) {
		ct, _ := c["type"].(string)
		ent, _ := c["entity"].(string)
		switch ct {
		case "mini-graph", "sensor":
			if ent != "" {
				hrs := 24
				if n, ok := c["hours_to_show"].(int); ok && n > 0 {
					hrs = n
				}
				needHist = append(needHist, struct {
					entity string
					hours  int
				}{ent, hrs})
			}
		case "clock-weather":
			if ent != "" {
				needWeather = append(needWeather, ent)
			}
		case "template", "markdown":
			for _, k := range []string{"primary", "secondary", "content"} {
				if s, ok := c[k].(string); ok && (strings.Contains(s, "{{") || strings.Contains(s, "{%")) {
					needTemplates = append(needTemplates, s)
				}
			}
		}
	}
	for _, c := range v.Header() {
		inspect(c)
	}
	for _, c := range v.Footer() {
		inspect(c)
	}
	for _, s := range v.Sections() {
		for _, c := range s.Cards() {
			inspect(c)
		}
	}

	for _, nh := range needHist {
		f.mu.Lock()
		he := f.history[nh.entity]
		fresh := !he.at.IsZero() && now.Sub(he.at) < 2*time.Minute && he.hours == nh.hours
		f.mu.Unlock()
		if fresh {
			continue
		}
		f.fetchHistory(ctx, live, nh.entity, nh.hours)
	}
	for _, wEnt := range needWeather {
		f.mu.Lock()
		fe := f.forecasts[wEnt]
		fresh := !fe.at.IsZero() && now.Sub(fe.at) < 10*time.Minute
		f.mu.Unlock()
		if fresh {
			continue
		}
		f.fetchWeatherForecast(ctx, live, wEnt)
	}
	for _, tpl := range needTemplates {
		f.mu.Lock()
		already := f.templatesSub[tpl]
		if !already {
			f.templatesSub[tpl] = true
		}
		f.mu.Unlock()
		if already {
			continue
		}
		tplKey := tpl
		_ = live.RenderTemplate(ctx, tplKey, nil, func(res string) {
			f.entities.SetTemplate(tplKey, strings.TrimSpace(res))
			f.Changed.Emit(struct{}{})
		})
	}
}

func (f *Feature) fetchHistory(ctx context.Context, live *hass.Live, entityID string, hours int) {
	if hours <= 0 {
		hours = 24
	}
	end := time.Now().UTC()
	start := end.Add(-time.Duration(hours) * time.Hour)
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := live.Call(reqCtx, map[string]any{
		"type":                     "history/history_during_period",
		"start_time":               start.Format(time.RFC3339),
		"end_time":                 end.Format(time.RFC3339),
		"entity_ids":               []string{entityID},
		"minimal_response":         true,
		"no_attributes":            true,
		"significant_changes_only": false,
	})
	if err != nil {
		return
	}
	var resp map[string][]struct {
		S  string  `json:"s"`
		LU float64 `json:"lu"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return
	}
	rows := resp[entityID]
	pts := make([]HistoryPoint, 0, len(rows))
	for _, r := range rows {
		var v float64
		if _, err := fmt.Sscanf(r.S, "%f", &v); err == nil {
			pts = append(pts, HistoryPoint{
				At:    time.Unix(int64(r.LU), 0),
				Value: v,
			})
		}
	}
	f.mu.Lock()
	f.history[entityID] = historyEntry{points: pts, at: time.Now(), hours: hours}
	f.mu.Unlock()
	f.Changed.Emit(struct{}{})
}

func (f *Feature) fetchWeatherForecast(ctx context.Context, live *hass.Live, entityID string) {
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	days, err := live.GetForecast(reqCtx, entityID, "daily")
	if err != nil || len(days) == 0 {
		return
	}
	f.mu.Lock()
	f.forecasts[entityID] = forecastEntry{days: days, at: time.Now()}
	f.mu.Unlock()
	f.Changed.Emit(struct{}{})
}

// FetchCatalog returns the live Home Assistant catalog converted to dashdoc.CatalogEntity.
func (f *Feature) FetchCatalog(ctx context.Context) ([]dashdoc.CatalogEntity, error) {
	f.mu.Lock()
	live := f.live
	f.mu.Unlock()
	var ownLive *hass.Live
	if live == nil {
		if !hass.Get().Ready() {
			return nil, errors.New("Home Assistant not connected")
		}
		var err error
		ownLive, err = hass.Get().OpenLive(ctx)
		if err != nil {
			return nil, err
		}
		defer ownLive.Close()
		live = ownLive
	}
	entries, err := live.FetchCatalog(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]dashdoc.CatalogEntity, 0, len(entries))
	for _, e := range entries {
		var unavail *time.Time
		if e.State == "unavailable" && !e.LastChanged.IsZero() {
			lc := e.LastChanged
			unavail = &lc
		}
		out = append(out, dashdoc.CatalogEntity{
			EntityID:         e.EntityID,
			Domain:           e.Domain,
			State:            e.State,
			FriendlyName:     e.FriendlyName,
			DeviceClass:      e.DeviceClass,
			Numeric:          e.Numeric,
			AreaID:           e.AreaID,
			AreaName:         e.AreaName,
			Category:         e.Category,
			Hidden:           e.Hidden,
			UnavailableSince: unavail,
			LastTriggered:    e.LastTriggered,
			Attributes:       e.Attributes,
		})
	}
	return out, nil
}
