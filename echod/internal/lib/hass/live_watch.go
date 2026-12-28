package hass

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Keepalive sends protocol-level WebSocket pings every pingEvery and enforces a rolling read
// deadline of readTimeout refreshed on every pong or incoming frame, closing the connection when
// a half-open link goes silent.
func (l *Live) Keepalive(ctx context.Context, pingEvery, readTimeout time.Duration) {
	if pingEvery <= 0 {
		pingEvery = 10 * time.Second
	}
	if readTimeout <= pingEvery {
		readTimeout = 25 * time.Second
	}
	_ = l.s.conn.SetReadDeadline(time.Now().Add(readTimeout))
	l.s.conn.SetPongHandler(func(string) error {
		return l.s.conn.SetReadDeadline(time.Now().Add(readTimeout))
	})

	go func() {
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-l.done:
				return
			case <-t.C:
				l.writeMu.Lock()
				err := l.s.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
				l.writeMu.Unlock()
				if err != nil {
					l.Close()
					return
				}
			}
		}
	}()
}

// EntityWatch maintains an exact-set subscribe_entities subscription on a Live connection using
// make-before-break replacement: a new subscription is established and receives its initial state
// burst before the previous subscription is unsubscribed.
type EntityWatch struct {
	live    *Live
	changed func(LiveEntity)
	removed func(string)
	missing func([]string)

	mu          sync.Mutex
	currentIDs  []string
	subID       int
	activeToken uint64 // token of the currently active subscription; promoted ONLY on success
	nextToken   uint64
	have        map[string]*LiveEntity
	debounce    *time.Timer
	pendingIDs  []string
	closed      bool
}

// NewEntityWatch constructs an EntityWatch bound to live.
func NewEntityWatch(live *Live, changed func(LiveEntity), removed func(string)) *EntityWatch {
	return &EntityWatch{
		live:    live,
		changed: changed,
		removed: removed,
		have:    map[string]*LiveEntity{},
	}
}

// OnMissing registers an optional callback invoked with entity IDs that were requested in the
// exact set but absent from Home Assistant's initial state burst.
func (w *EntityWatch) OnMissing(fn func([]string)) {
	w.mu.Lock()
	w.missing = fn
	w.mu.Unlock()
}

// SetDebounced coalesces rapid subscription updates over delay (default 120 ms) before calling Set.
func (w *EntityWatch) SetDebounced(ctx context.Context, ids []string, delay time.Duration) {
	if delay <= 0 {
		delay = 120 * time.Millisecond
	}
	norm := normalizeEntityIDs(ids)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || slices.Equal(norm, w.currentIDs) {
		return
	}
	w.pendingIDs = norm
	if w.debounce != nil {
		w.debounce.Stop()
	}
	w.debounce = time.AfterFunc(delay, func() {
		w.mu.Lock()
		next := w.pendingIDs
		w.pendingIDs = nil
		closed := w.closed
		w.mu.Unlock()
		if !closed {
			_ = w.Set(ctx, next)
		}
	})
}

// Set updates the exact subscribed entity set. Identical sorted sets are a no-op.
func (w *EntityWatch) Set(ctx context.Context, ids []string) error {
	norm := normalizeEntityIDs(ids)

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return errors.New("hass: entity watch closed")
	}
	if slices.Equal(norm, w.currentIDs) && (w.subID != 0 || len(norm) == 0) {
		w.mu.Unlock()
		return nil
	}
	oldSub := w.subID
	w.nextToken++
	tok := w.nextToken
	w.mu.Unlock()

	if len(norm) == 0 {
		w.unsubscribe(ctx, oldSub)
		w.mu.Lock()
		w.activeToken = tok
		w.currentIDs = nil
		w.subID = 0
		w.have = map[string]*LiveEntity{}
		w.mu.Unlock()
		return nil
	}

	first := make(chan struct{})
	var firstOnce sync.Once
	localHave := map[string]*LiveEntity{}
	var localMu sync.Mutex

	handle := func(raw json.RawMessage) {
		// Refresh read deadline on active traffic when Keepalive is in use.
		_ = w.live.s.conn.SetReadDeadline(time.Now().Add(25 * time.Second))

		w.mu.Lock()
		// Accept events from this token while it is either pending promotion (activeToken < tok) or active (activeToken == tok).
		stale := w.closed || w.activeToken > tok
		w.mu.Unlock()
		if stale {
			return
		}

		var ev struct {
			Added   map[string]json.RawMessage `json:"a"`
			Changed map[string]json.RawMessage `json:"c"`
			Removed []string                   `json:"r"`
		}
		if err := json.Unmarshal(raw, &ev); err != nil {
			slog.Warn("hass: entity watch event unreadable", "err", err)
			return
		}

		var out []LiveEntity
		localMu.Lock()
		for id, r := range ev.Added {
			var a struct {
				S string         `json:"s"`
				A map[string]any `json:"a"`
			}
			if json.Unmarshal(r, &a) != nil {
				continue
			}
			e := &LiveEntity{ID: id, State: a.S, Attrs: a.A}
			if e.Attrs == nil {
				e.Attrs = map[string]any{}
			}
			localHave[id] = e
			out = append(out, copyEntity(e))
		}
		for id, r := range ev.Changed {
			var c struct {
				Plus *struct {
					S *string        `json:"s"`
					A map[string]any `json:"a"`
				} `json:"+"`
			}
			var minus struct {
				A []string `json:"a"`
			}
			var keys map[string]json.RawMessage
			if json.Unmarshal(r, &c) != nil || json.Unmarshal(r, &keys) != nil {
				continue
			}
			if m, ok := keys["-"]; ok && json.Unmarshal(m, &minus) != nil {
				continue
			}
			e := localHave[id]
			if e == nil {
				e = &LiveEntity{ID: id, Attrs: map[string]any{}}
				localHave[id] = e
			}
			if c.Plus != nil {
				if c.Plus.S != nil {
					e.State = *c.Plus.S
				}
				for k, v := range c.Plus.A {
					e.Attrs[k] = v
				}
			}
			for _, k := range minus.A {
				delete(e.Attrs, k)
			}
			out = append(out, copyEntity(e))
		}
		for _, id := range ev.Removed {
			delete(localHave, id)
		}
		localMu.Unlock()

		var missingIDs []string
		firstOnce.Do(func() {
			localMu.Lock()
			for _, id := range norm {
				if localHave[id] == nil {
					missingIDs = append(missingIDs, id)
				}
			}
			localMu.Unlock()
			close(first)
		})

		for _, e := range out {
			if w.changed != nil {
				w.changed(e)
			}
		}
		for _, id := range ev.Removed {
			if w.removed != nil {
				w.removed(id)
			}
		}
		if len(missingIDs) > 0 {
			w.mu.Lock()
			fn := w.missing
			w.mu.Unlock()
			if fn != nil {
				fn(missingIDs)
			}
		}
	}

	newSubID, ch, err := w.live.send(map[string]any{
		"type":       "subscribe_entities",
		"entity_ids": norm,
	}, handle)
	if err != nil {
		return err
	}

	select {
	case r := <-ch:
		if r.err != nil {
			w.dropSubHandler(newSubID)
			return r.err
		}
	case <-ctx.Done():
		w.dropSubHandler(newSubID)
		return ctx.Err()
	case <-w.live.done:
		return errors.New("hass: the connection ended")
	}

	// Wait briefly for the first burst before unsubscribing the old set (make-before-break),
	// falling back to get_states if HA doesn't deliver the initial event within firstStatesWait.
	go func() {
		w.live.firstStatesOrRead(ctx, first, firstStatesWait, norm, func(list []LiveEntity) {
			w.mu.Lock()
			stale := w.closed || w.activeToken != tok
			w.mu.Unlock()
			if stale {
				return
			}
			localMu.Lock()
			defer localMu.Unlock()
			for _, e := range list {
				if localHave[e.ID] != nil {
					continue
				}
				cp := e
				localHave[e.ID] = &cp
				if w.changed != nil {
					w.changed(copyEntity(&cp))
				}
			}
		})
	}()

	select {
	case <-first:
	case <-time.After(2 * time.Second):
	case <-ctx.Done():
	case <-w.live.done:
	}

	w.mu.Lock()
	if !w.closed && tok > w.activeToken {
		w.activeToken = tok
		w.currentIDs = norm
		w.subID = newSubID
		w.have = localHave
		w.mu.Unlock()
		if oldSub != 0 && oldSub != newSubID {
			w.unsubscribe(ctx, oldSub)
		}
	} else {
		w.mu.Unlock()
		w.unsubscribe(ctx, newSubID)
	}
	return nil
}

// Close unsubscribes the active subscription and stops pending debounced updates.
func (w *EntityWatch) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	if w.debounce != nil {
		w.debounce.Stop()
	}
	sub := w.subID
	w.subID = 0
	w.mu.Unlock()
	if sub != 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		w.unsubscribe(ctx, sub)
	}
}

func (w *EntityWatch) unsubscribe(ctx context.Context, subID int) {
	if subID == 0 {
		return
	}
	w.dropSubHandler(subID)
	_, _ = w.live.Call(ctx, map[string]any{
		"type":         "unsubscribe_events",
		"subscription": subID,
	})
}

func (w *EntityWatch) dropSubHandler(subID int) {
	w.live.mu.Lock()
	delete(w.live.subs, subID)
	w.live.mu.Unlock()
}

func normalizeEntityIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// CatalogEntry holds combined state + display-registry + area metadata for an HA entity.
type CatalogEntry struct {
	EntityID      string
	Domain        string
	State         string
	FriendlyName  string
	DeviceClass   string
	Numeric       bool
	AreaID        string
	AreaName      string
	Category      string
	Hidden        bool
	LastChanged   time.Time
	LastTriggered *time.Time
	Attributes    map[string]any
}

// FetchCatalog queries states, entity display registry, devices, and areas over live.
func (l *Live) FetchCatalog(ctx context.Context) ([]CatalogEntry, error) {
	rawStates, err := l.Call(ctx, map[string]any{"type": "get_states"})
	if err != nil {
		return nil, err
	}
	var states []struct {
		ID          string         `json:"entity_id"`
		State       string         `json:"state"`
		LastChanged string         `json:"last_changed"`
		Attrs       map[string]any `json:"attributes"`
	}
	if err := json.Unmarshal(rawStates, &states); err != nil {
		return nil, err
	}

	areaNames := map[string]string{}
	if rawAreas, err := l.Call(ctx, map[string]any{"type": "config/area_registry/list"}); err == nil {
		var areas []struct {
			ID   string `json:"area_id"`
			Name string `json:"name"`
		}
		if json.Unmarshal(rawAreas, &areas) == nil {
			for _, a := range areas {
				areaNames[a.ID] = a.Name
			}
		}
	}

	devArea := map[string]string{}
	if rawDevs, err := l.Call(ctx, map[string]any{"type": "config/device_registry/list"}); err == nil {
		var devs []struct {
			ID     string `json:"id"`
			AreaID string `json:"area_id"`
		}
		if json.Unmarshal(rawDevs, &devs) == nil {
			for _, d := range devs {
				if d.AreaID != "" {
					devArea[d.ID] = d.AreaID
				}
			}
		}
	}

	type regInfo struct {
		areaID   string
		category string
		hidden   bool
	}
	regMap := map[string]regInfo{}
	if rawReg, err := l.Call(ctx, map[string]any{"type": "config/entity_registry/list_for_display"}); err == nil {
		var disp struct {
			Entities []struct {
				ID       string `json:"ei"`
				AreaID   string `json:"ai"`
				DeviceID string `json:"di"`
				Category *int   `json:"ec"` // 0=config, 1=diagnostic in HA display registry
				Hidden   bool   `json:"hb"`
			} `json:"entities"`
		}
		if json.Unmarshal(rawReg, &disp) == nil {
			for _, e := range disp.Entities {
				aid := e.AreaID
				if aid == "" && e.DeviceID != "" {
					aid = devArea[e.DeviceID]
				}
				cat := ""
				if e.Category != nil {
					switch *e.Category {
					case 0:
						cat = "config"
					case 1:
						cat = "diagnostic"
					}
				}
				regMap[e.ID] = regInfo{areaID: aid, category: cat, hidden: e.Hidden}
			}
		}
	}

	out := make([]CatalogEntry, 0, len(states))
	for _, st := range states {
		dom, _, _ := strings.Cut(st.ID, ".")
		name, _ := st.Attrs["friendly_name"].(string)
		if name == "" {
			name = st.ID
		}
		dc, _ := st.Attrs["device_class"].(string)
		_, hasUnit := st.Attrs["unit_of_measurement"]
		_, numErr := strconv.ParseFloat(st.State, 64)
		numeric := hasUnit || numErr == nil
		ri := regMap[st.ID]
		var lc time.Time
		if st.LastChanged != "" {
			lc, _ = time.Parse(time.RFC3339, st.LastChanged)
		}
		var lt *time.Time
		if s, ok := st.Attrs["last_triggered"].(string); ok && s != "" {
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				lt = &t
			}
		}
		out = append(out, CatalogEntry{
			EntityID:      st.ID,
			Domain:        dom,
			State:         st.State,
			FriendlyName:  name,
			DeviceClass:   dc,
			Numeric:       numeric,
			AreaID:        ri.areaID,
			AreaName:      areaNames[ri.areaID],
			Category:      ri.category,
			Hidden:        ri.hidden,
			LastChanged:   lc,
			LastTriggered: lt,
			Attributes:    st.Attrs,
		})
	}
	return out, nil
}
