//go:build !dot

package boards

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
)

const (
	tmpfsEntityCache  = "/run/techo5/boards-entities.json"
	flashEntityCache  = "entity-cache.json"
	cacheDebounce     = 5 * time.Second
	flashFlushEvery   = 6 * time.Hour
	unreachableGrace  = 5 * time.Second
	maxTemplateCached = 100
)

// EntityRecord is one entity's reactive state, distinguishing cached startup values from live HA confirmations.
type EntityRecord struct {
	EntityID    string         `json:"entity_id"`
	State       string         `json:"state"`
	Attributes  map[string]any `json:"attributes,omitempty"`
	LastChanged time.Time      `json:"last_changed,omitempty"`
	Confirmed   bool           `json:"-"`
}

// EntityStore holds live and cached HA entity states with per-entity notification, cold-start
// seeding without clobbering confirmed states, eMMC-safe caching, and reachability tracking.
type EntityStore struct {
	flashPath string
	tmpPath   string

	mu            sync.RWMutex
	states        map[string]EntityRecord
	directMeta    map[string]map[string]any // direct-device metadata (e.g. WLED presets) merged on read/update
	haUnavailable map[string]bool           // true when HA itself reported this entity unavailable/unknown/missing/removed
	haStalled     map[string]bool           // true after an HA timeout/conn fallback succeeded; cleared on LAN failure or HA Update
	haLastState   map[string]string         // last non-unavailable state reported by HA (seeds HTTP assumed state)
	haLastAt      map[string]time.Time      // timestamp of haLastState so HA recovery supersedes stale assumed state
	templates     map[string]string
	templateOrder []string
	listeners     map[string]map[uint64]func(EntityRecord)
	anyListeners  map[uint64]func(string)
	nextListener  uint64

	connected    bool
	disconnectAt time.Time
	failedTapAt  time.Time

	dirtyTimer  *time.Timer
	lastTmpRaw  []byte
	lastFlash   []byte
	lastFlashAt time.Time
	now         func() time.Time
}

// NewEntityStore constructs a store with flashDir for cold-boot persistence.
func NewEntityStore(flashDir string) *EntityStore {
	fp := ""
	if flashDir != "" {
		fp = filepath.Join(flashDir, flashEntityCache)
	}
	return &EntityStore{
		flashPath:     fp,
		tmpPath:       tmpfsEntityCache,
		states:        map[string]EntityRecord{},
		directMeta:    map[string]map[string]any{},
		haUnavailable: map[string]bool{},
		haStalled:     map[string]bool{},
		haLastState:   map[string]string{},
		haLastAt:      map[string]time.Time{},
		templates:     map[string]string{},
		listeners:     map[string]map[uint64]func(EntityRecord){},
		anyListeners:  map[uint64]func(string){},
		now:           time.Now,
	}
}

type persistedCache struct {
	Entities  map[string]EntityRecord `json:"entities"`
	Templates map[string]string       `json:"templates,omitempty"`
}

// Seed loads cached states from tmpfs first, falling back to flash, without overwriting any
// already-confirmed live state.
func (es *EntityStore) Seed() {
	var raw []byte
	var err error
	if es.tmpPath != "" {
		raw, err = os.ReadFile(es.tmpPath)
	}
	if err != nil && es.flashPath != "" {
		raw, err = os.ReadFile(es.flashPath)
	}
	if err != nil || len(raw) == 0 {
		return
	}
	var pc persistedCache
	if err := json.Unmarshal(raw, &pc); err != nil {
		slog.Warn("boards: entity cache unreadable", "err", err)
		return
	}
	es.mu.Lock()
	for id, rec := range pc.Entities {
		if cur, ok := es.states[id]; ok && cur.Confirmed {
			continue
		}
		rec.EntityID = id
		rec.Confirmed = false
		if rec.Attributes == nil {
			rec.Attributes = map[string]any{}
		}
		es.states[id] = rec
	}
	for k, v := range pc.Templates {
		if _, ok := es.templates[k]; !ok && len(es.templates) < maxTemplateCached {
			es.templates[k] = v
			es.templateOrder = append(es.templateOrder, k)
		}
	}
	es.mu.Unlock()
}

// Get returns the current state record for entityID (with any direct metadata merged).
func (es *EntityStore) Get(entityID string) (EntityRecord, bool) {
	es.mu.RLock()
	defer es.mu.RUnlock()
	r, ok := es.states[entityID]
	if !ok {
		return EntityRecord{}, false
	}
	return es.withDirectMetaLocked(r), true
}

// Snapshot returns a shallow copy of all currently known entity records (with direct metadata merged).
func (es *EntityStore) Snapshot() map[string]EntityRecord {
	es.mu.RLock()
	defer es.mu.RUnlock()
	out := make(map[string]EntityRecord, len(es.states))
	for k, v := range es.states {
		out[k] = es.withDirectMetaLocked(v)
	}
	return out
}

func (es *EntityStore) withDirectMetaLocked(r EntityRecord) EntityRecord {
	meta := es.directMeta[r.EntityID]
	if len(meta) == 0 {
		return r
	}
	merged := make(map[string]any, len(r.Attributes)+len(meta))
	for k, v := range r.Attributes {
		merged[k] = v
	}
	for k, v := range meta {
		merged[k] = v
	}
	r.Attributes = merged
	return r
}

// IsHAUnavailable reports whether Home Assistant itself reported entityID unavailable/unknown/missing
// or a recent HA call for entityID stalled and fell back to the LAN device.
func (es *EntityStore) IsHAUnavailable(entityID string) bool {
	es.mu.RLock()
	defer es.mu.RUnlock()
	return es.haUnavailable[entityID] || es.haStalled[entityID]
}

// IsHAStalledOnly reports whether entityID is currently routed to direct LAN solely due to a prior
// HA call timeout/stall (as opposed to HA explicitly reporting the entity unavailable or missing).
func (es *EntityStore) IsHAStalledOnly(entityID string) bool {
	es.mu.RLock()
	defer es.mu.RUnlock()
	return es.haStalled[entityID] && !es.haUnavailable[entityID]
}

// MarkHAUnavailable flags entityID as unavailable/missing in Home Assistant so hybrid direct
// bindings route, poll, and display from the LAN device until HA sends a fresh healthy Update.
func (es *EntityStore) MarkHAUnavailable(entityID string) {
	if entityID == "" {
		return
	}
	es.mu.Lock()
	if es.haUnavailable == nil {
		es.haUnavailable = map[string]bool{}
	}
	es.haUnavailable[entityID] = true
	es.mu.Unlock()
}

// MarkHAStalled flags entityID as temporarily stalled on Home Assistant so a LAN fallback and its
// post-call poll take over without locking out HA if the LAN endpoint later fails.
func (es *EntityStore) MarkHAStalled(entityID string) {
	if entityID == "" {
		return
	}
	es.mu.Lock()
	if es.haStalled == nil {
		es.haStalled = map[string]bool{}
	}
	es.haStalled[entityID] = true
	es.mu.Unlock()
}

// ClearHAStalled clears a temporary HA stall mark for entityID.
func (es *EntityStore) ClearHAStalled(entityID string) {
	if entityID == "" {
		return
	}
	es.mu.Lock()
	delete(es.haStalled, entityID)
	es.mu.Unlock()
}

// HALastState returns the last non-unavailable state reported by Home Assistant for entityID.
func (es *EntityStore) HALastState(entityID string) string {
	es.mu.RLock()
	defer es.mu.RUnlock()
	return es.haLastState[entityID]
}

// HALastStateAt returns the last non-unavailable HA state and its recorded timestamp.
func (es *EntityStore) HALastStateAt(entityID string) (string, time.Time) {
	es.mu.RLock()
	defer es.mu.RUnlock()
	return es.haLastState[entityID], es.haLastAt[entityID]
}

// Update stores a live confirmed state from Home Assistant and notifies listeners.
func (es *EntityStore) Update(e hass.LiveEntity) {
	rec := EntityRecord{
		EntityID:    e.ID,
		State:       e.State,
		Attributes:  e.Attrs,
		LastChanged: es.now(),
		Confirmed:   true,
	}
	if rec.Attributes == nil {
		rec.Attributes = map[string]any{}
	}
	isUnavail := e.State == "unavailable" || e.State == "unknown"
	es.mu.Lock()
	es.haUnavailable[e.ID] = isUnavail
	delete(es.haStalled, e.ID)
	if !isUnavail && e.State != "" {
		es.haLastState[e.ID] = e.State
		if es.haLastAt == nil {
			es.haLastAt = map[string]time.Time{}
		}
		es.haLastAt[e.ID] = rec.LastChanged
	}
	es.states[e.ID] = rec
	// A live state update from HA proves the connection is healthy; clear any prior tap-failure pill.
	es.connected = true
	es.disconnectAt = time.Time{}
	es.failedTapAt = time.Time{}
	emitRec := es.withDirectMetaLocked(rec)
	entCbs := make([]func(EntityRecord), 0, len(es.listeners[e.ID]))
	for _, fn := range es.listeners[e.ID] {
		entCbs = append(entCbs, fn)
	}
	anyCbs := make([]func(string), 0, len(es.anyListeners))
	for _, fn := range es.anyListeners {
		anyCbs = append(anyCbs, fn)
	}
	es.scheduleTmpFlushLocked()
	es.mu.Unlock()

	for _, fn := range entCbs {
		fn(emitRec)
	}
	for _, fn := range anyCbs {
		fn(e.ID)
	}
}

// UpdateDirect stores a live state polled from a direct LAN HTTP device without altering Home
// Assistant's connection status. Returns true if the stored state or attributes changed.
func (es *EntityStore) UpdateDirect(rec EntityRecord) bool {
	if rec.EntityID == "" {
		return false
	}
	if rec.Attributes == nil {
		rec.Attributes = map[string]any{}
	}
	rec.LastChanged = es.now()
	rec.Confirmed = true
	es.mu.Lock()
	prev, existed := es.states[rec.EntityID]
	// Refresh directMeta from the fresh direct poll so stale preset/metadata overlay never hides
	// newer direct attributes during an HA outage, while staying fresh if HA recovers right after.
	var newMeta map[string]any
	for _, k := range []string{"direct_protocol", "direct_online", "preset_list", "preset", "preset_id"} {
		if v, ok := rec.Attributes[k]; ok {
			if newMeta == nil {
				newMeta = make(map[string]any, 5)
			}
			newMeta[k] = v
		}
	}
	prevMeta := es.directMeta[rec.EntityID]
	metaChanged := !equalAttrJSON(prevMeta, newMeta)
	if len(newMeta) == 0 {
		delete(es.directMeta, rec.EntityID)
	} else {
		if es.directMeta == nil {
			es.directMeta = map[string]map[string]any{}
		}
		es.directMeta[rec.EntityID] = newMeta
	}
	changed := !existed || prev.State != rec.State || !equalAttrJSON(prev.Attributes, rec.Attributes) || metaChanged
	es.states[rec.EntityID] = rec
	if !changed {
		es.mu.Unlock()
		return false
	}
	entCbs := make([]func(EntityRecord), 0, len(es.listeners[rec.EntityID]))
	for _, fn := range es.listeners[rec.EntityID] {
		entCbs = append(entCbs, fn)
	}
	anyCbs := make([]func(string), 0, len(es.anyListeners))
	for _, fn := range es.anyListeners {
		anyCbs = append(anyCbs, fn)
	}
	es.scheduleTmpFlushLocked()
	es.mu.Unlock()

	for _, fn := range entCbs {
		fn(rec)
	}
	for _, fn := range anyCbs {
		fn(rec.EntityID)
	}
	return true
}

func equalAttrJSON(a, b map[string]any) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	ra, err1 := json.Marshal(a)
	rb, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(ra, rb)
}

// MergeDirectAttrs stores direct-device metadata (such as WLED presets) in a dedicated overlay
// map merged on read/update so subsequent HA state updates never erase direct presets.
// Returns true if the stored metadata changed.
func (es *EntityStore) MergeDirectAttrs(entityID string, extra map[string]any) bool {
	if entityID == "" || len(extra) == 0 {
		return false
	}
	es.mu.Lock()
	if es.directMeta == nil {
		es.directMeta = map[string]map[string]any{}
	}
	if equalAttrJSON(es.directMeta[entityID], extra) {
		es.mu.Unlock()
		return false
	}
	cp := make(map[string]any, len(extra))
	for k, v := range extra {
		cp[k] = v
	}
	es.directMeta[entityID] = cp
	es.mu.Unlock()
	return true
}

// Remove deletes an entity reported removed by HA.
func (es *EntityStore) Remove(id string) {
	es.mu.Lock()
	delete(es.states, id)
	anyCbs := make([]func(string), 0, len(es.anyListeners))
	for _, fn := range es.anyListeners {
		anyCbs = append(anyCbs, fn)
	}
	es.mu.Unlock()
	for _, fn := range anyCbs {
		fn(id)
	}
}

// SetTemplate caches a rendered template result (capped at maxTemplateCached).
func (es *EntityStore) SetTemplate(key, val string) {
	es.mu.Lock()
	defer es.mu.Unlock()
	if _, exists := es.templates[key]; !exists {
		if len(es.templateOrder) >= maxTemplateCached {
			evict := es.templateOrder[0]
			es.templateOrder = es.templateOrder[1:]
			delete(es.templates, evict)
		}
		es.templateOrder = append(es.templateOrder, key)
	}
	es.templates[key] = val
}

// Template returns a cached template result.
func (es *EntityStore) Template(key string) (string, bool) {
	es.mu.RLock()
	defer es.mu.RUnlock()
	v, ok := es.templates[key]
	return v, ok
}

// WatchEntity registers a per-entity state callback and returns an unsubscribe function.
func (es *EntityStore) WatchEntity(id string, fn func(EntityRecord)) func() {
	es.mu.Lock()
	es.nextListener++
	lid := es.nextListener
	if es.listeners[id] == nil {
		es.listeners[id] = map[uint64]func(EntityRecord){}
	}
	es.listeners[id][lid] = fn
	es.mu.Unlock()
	return func() {
		es.mu.Lock()
		delete(es.listeners[id], lid)
		if len(es.listeners[id]) == 0 {
			delete(es.listeners, id)
		}
		es.mu.Unlock()
	}
}

// WatchAny registers a callback fired on any entity update.
func (es *EntityStore) WatchAny(fn func(string)) func() {
	es.mu.Lock()
	es.nextListener++
	lid := es.nextListener
	es.anyListeners[lid] = fn
	es.mu.Unlock()
	return func() {
		es.mu.Lock()
		delete(es.anyListeners, lid)
		es.mu.Unlock()
	}
}

// SetConnected updates HA reachability state.
func (es *EntityStore) SetConnected(ok bool) {
	es.mu.Lock()
	defer es.mu.Unlock()
	if ok {
		es.connected = true
		es.disconnectAt = time.Time{}
		es.failedTapAt = time.Time{}
		clear(es.haStalled)
		return
	}
	if es.connected || es.disconnectAt.IsZero() {
		es.connected = false
		es.disconnectAt = es.now()
	}
}

// RecordTapFailure marks HA immediately unreachable after a transport/socket tap failure.
func (es *EntityStore) RecordTapFailure() {
	es.mu.Lock()
	es.failedTapAt = es.now()
	es.connected = false
	if es.disconnectAt.IsZero() {
		es.disconnectAt = es.failedTapAt
	}
	es.mu.Unlock()
}

// ClearTapFailure clears a prior tap failure after a successful service call.
// Returns true if the store transitioned from unreachable back to reachable.
func (es *EntityStore) ClearTapFailure() bool {
	es.mu.Lock()
	wasDown := !es.connected || !es.failedTapAt.IsZero()
	es.connected = true
	es.disconnectAt = time.Time{}
	es.failedTapAt = time.Time{}
	es.mu.Unlock()
	return wasDown
}

// Connected reports whether the live HA socket is currently up.
func (es *EntityStore) Connected() bool {
	es.mu.RLock()
	defer es.mu.RUnlock()
	return es.connected
}

// Unreachable reports whether the UI should display the "Home Assistant unreachable" pill:
// true after 5 seconds disconnected, or immediately after a failed tap.
func (es *EntityStore) Unreachable() bool {
	es.mu.RLock()
	defer es.mu.RUnlock()
	if es.connected {
		return false
	}
	if !es.failedTapAt.IsZero() {
		return true
	}
	if es.disconnectAt.IsZero() {
		return false
	}
	return es.now().Sub(es.disconnectAt) >= unreachableGrace
}

func (es *EntityStore) scheduleTmpFlushLocked() {
	if es.dirtyTimer != nil {
		return
	}
	es.dirtyTimer = time.AfterFunc(cacheDebounce, func() {
		es.mu.Lock()
		es.dirtyTimer = nil
		es.mu.Unlock()
		es.Flush(nil, false)
	})
}

// Flush writes confirmed states (pruned to referenced if non-nil) to tmpfs, and writes to flash
// only when forceFlash is true or flashFlushEvery has elapsed and content changed.
func (es *EntityStore) Flush(referenced map[string]bool, forceFlash bool) {
	es.mu.Lock()
	pc := persistedCache{
		Entities:  map[string]EntityRecord{},
		Templates: map[string]string{},
	}
	for id, rec := range es.states {
		if referenced != nil && !referenced[id] {
			continue
		}
		pc.Entities[id] = rec
	}
	for k, v := range es.templates {
		pc.Templates[k] = v
	}
	tmpPath := es.tmpPath
	flashPath := es.flashPath
	lastTmp := es.lastTmpRaw
	lastFlash := es.lastFlash
	lastFlashAt := es.lastFlashAt
	now := es.now()
	es.mu.Unlock()

	if len(pc.Entities) == 0 && len(pc.Templates) == 0 {
		return
	}
	raw, err := json.Marshal(pc)
	if err != nil {
		return
	}

	if tmpPath != "" && !bytes.Equal(raw, lastTmp) {
		if err := atomicWriteFile(tmpPath, raw, 0o600); err == nil {
			es.mu.Lock()
			es.lastTmpRaw = raw
			es.mu.Unlock()
		}
	}

	shouldFlash := forceFlash || lastFlashAt.IsZero() || now.Sub(lastFlashAt) >= flashFlushEvery
	if shouldFlash && flashPath != "" && !bytes.Equal(raw, lastFlash) {
		if err := atomicWriteFile(flashPath, raw, 0o600); err == nil {
			es.mu.Lock()
			es.lastFlash = raw
			es.lastFlashAt = now
			es.mu.Unlock()
		}
	}
}
