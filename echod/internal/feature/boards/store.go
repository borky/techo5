//go:build !dot

package boards

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
)

const (
	docSuffix      = ".dashboard.json"
	syncMarkerFile = "sync-state.json"

	writeQuietDelay = 2 * time.Second
	writeMaxDelay   = 10 * time.Second
)

// SyncState records which dashboards are governed by dashboard sync and the pinned leader info.
type SyncState struct {
	Enabled   bool     `json:"enabled,omitempty"`
	Role      string   `json:"role,omitempty"`   // "" | "leader" | "follower"
	Leader    string   `json:"leader,omitempty"` // leader device host:port or name
	Followers []string `json:"followers,omitempty"`
	Token     string   `json:"token,omitempty"` // scoped member token
	SyncedIDs []string `json:"ids,omitempty"`
}

// Store persists local dashboard documents atomically with coalesced flash writes to minimize
// eMMC wear while advancing revisions immediately in RAM.
type Store struct {
	dir string

	mu          sync.Mutex
	flushMu     sync.Mutex              // serializes disk flushes so older snapshots never overwrite newer ones
	docs        map[string]*dashdoc.Doc // id -> Doc
	dirty       map[string]bool         // id -> needs write
	deleted     map[string]bool         // id -> needs remove
	firstDirty  time.Time
	flushTimer  *time.Timer
	syncState   SyncState
	flushHook   func(id string) // optional test hook
	writeCount  int
	coalesceOff bool
}

// NewStore opens or creates dir and loads all valid *.dashboard.json files, skipping unparseable
// files with a warning.
func NewStore(dir string) *Store {
	s := &Store{
		dir:     dir,
		docs:    map[string]*dashdoc.Doc{},
		dirty:   map[string]bool{},
		deleted: map[string]bool{},
	}
	s.loadAll()
	return s
}

func (s *Store) loadAll() {
	if s.dir == "" {
		return
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("boards: reading dashboards directory", "dir", s.dir, "err", err)
		}
		return
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), docSuffix) {
			continue
		}
		p := filepath.Join(s.dir, ent.Name())
		raw, err := os.ReadFile(p)
		if err != nil {
			slog.Warn("boards: skipping unreadable dashboard file", "file", ent.Name(), "err", err)
			continue
		}
		doc, err := dashdoc.Parse(raw)
		if err != nil {
			slog.Warn("boards: skipping invalid dashboard file", "file", ent.Name(), "err", err)
			continue
		}
		s.docs[doc.ID()] = doc
	}

	if raw, err := os.ReadFile(filepath.Join(s.dir, syncMarkerFile)); err == nil {
		_ = json.Unmarshal(raw, &s.syncState)
	}
}

// List returns all stored dashboards sorted by title then id.
func (s *Store) List() []*dashdoc.Doc {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*dashdoc.Doc, 0, len(s.docs))
	for _, d := range s.docs {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		ti, tj := strings.ToLower(out[i].Title()), strings.ToLower(out[j].Title())
		if ti != tj {
			return ti < tj
		}
		return out[i].ID() < out[j].ID()
	})
	return out
}

// Paths returns all currently used dashboard paths and IDs (for collision-free slug generation).
func (s *Store) Paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.docs)*2)
	for id, d := range s.docs {
		out = append(out, d.Path())
		if id != d.Path() {
			out = append(out, id)
		}
	}
	return out
}

// Get looks up a dashboard by exact id or path.
func (s *Store) Get(idOrPath string) (*dashdoc.Doc, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.docs[idOrPath]; ok {
		return d, true
	}
	for _, d := range s.docs {
		if d.Path() == idOrPath {
			return d, true
		}
	}
	return nil, false
}

// ErrStaleRev is returned when a mutation's base revision does not match the stored revision.
var ErrStaleRev = errors.New("stale rev")

// Put stores doc in RAM immediately and schedules a coalesced atomic flash write.
// When baseRev is empty, the document must not already exist (preventing accidental overwrites);
// when baseRev is non-empty, it must match the stored revision.
func (s *Store) Put(doc *dashdoc.Doc, baseRev string, immediate bool) error {
	return s.put(doc, baseRev, false, immediate)
}

// PutForce unconditionally stores doc (used by sync apply after conflict resolution).
func (s *Store) PutForce(doc *dashdoc.Doc, immediate bool) error {
	return s.put(doc, "", true, immediate)
}

func (s *Store) put(doc *dashdoc.Doc, baseRev string, force, immediate bool) error {
	if doc == nil {
		return errors.New("nil document")
	}
	s.mu.Lock()
	if cur, exists := s.docs[doc.ID()]; exists {
		if !force {
			if baseRev == "" {
				s.mu.Unlock()
				return fmt.Errorf("dashboard %q already exists", doc.ID())
			}
			if cur.Rev() != baseRev {
				nowRev := cur.Rev()
				s.mu.Unlock()
				return fmt.Errorf("%w, now %s", ErrStaleRev, nowRev)
			}
		}
	} else if !force && baseRev != "" {
		s.mu.Unlock()
		return fmt.Errorf("%w, document does not exist", ErrStaleRev)
	}
	// Reject path collision with a different ID.
	for id, other := range s.docs {
		if id != doc.ID() && other.Path() == doc.Path() {
			s.mu.Unlock()
			return fmt.Errorf("path %q already used by %q", doc.Path(), id)
		}
	}
	s.docs[doc.ID()] = doc
	delete(s.deleted, doc.ID())
	s.dirty[doc.ID()] = true
	if immediate || s.coalesceOff {
		s.mu.Unlock()
		return s.Flush()
	}
	s.scheduleFlushLocked()
	s.mu.Unlock()
	return nil
}

// Delete removes a dashboard by id (checking baseRev if non-empty) and flushes immediately.
func (s *Store) Delete(id, baseRev string) error {
	s.mu.Lock()
	cur, ok := s.docs[id]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("dashboard %q not found", id)
	}
	if baseRev != "" && cur.Rev() != baseRev {
		nowRev := cur.Rev()
		s.mu.Unlock()
		return fmt.Errorf("%w, now %s", ErrStaleRev, nowRev)
	}
	delete(s.docs, id)
	delete(s.dirty, id)
	s.deleted[id] = true
	s.mu.Unlock()
	return s.Flush()
}

// SyncState returns a copy of the stored dashboard sync state.
func (s *Store) SyncState() SyncState {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.syncState
	cp.SyncedIDs = append([]string(nil), s.syncState.SyncedIDs...)
	cp.Followers = append([]string(nil), s.syncState.Followers...)
	return cp
}

// SetSyncState persists the sync state atomically.
func (s *Store) SetSyncState(st SyncState) error {
	s.mu.Lock()
	s.syncState = st
	s.syncState.SyncedIDs = append([]string(nil), st.SyncedIDs...)
	s.syncState.Followers = append([]string(nil), st.Followers...)
	dir := s.dir
	s.mu.Unlock()
	if dir == "" {
		return nil
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(dir, syncMarkerFile), raw, 0o600)
}

func (s *Store) scheduleFlushLocked() {
	now := time.Now()
	if s.firstDirty.IsZero() {
		s.firstDirty = now
	}
	delay := writeQuietDelay
	if rem := writeMaxDelay - now.Sub(s.firstDirty); rem < delay {
		delay = max(rem, 10*time.Millisecond)
	}
	if s.flushTimer != nil {
		s.flushTimer.Stop()
	}
	s.flushTimer = time.AfterFunc(delay, func() {
		if err := s.Flush(); err != nil {
			slog.Warn("boards: coalesced flush failed", "err", err)
		}
	})
}

// Flush atomically writes all dirty documents and removes deleted files, serialized under flushMu.
func (s *Store) Flush() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	s.mu.Lock()
	if s.flushTimer != nil {
		s.flushTimer.Stop()
		s.flushTimer = nil
	}
	s.firstDirty = time.Time{}
	if len(s.dirty) == 0 && len(s.deleted) == 0 {
		s.mu.Unlock()
		return nil
	}
	toWrite := make(map[string]*dashdoc.Doc, len(s.dirty))
	for id := range s.dirty {
		if d, ok := s.docs[id]; ok {
			toWrite[id] = d
		}
	}
	toDel := make([]string, 0, len(s.deleted))
	for id := range s.deleted {
		toDel = append(toDel, id)
	}
	dir := s.dir
	hook := s.flushHook
	s.dirty = map[string]bool{}
	s.deleted = map[string]bool{}
	s.mu.Unlock()

	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.requeueFlush(toWrite, toDel)
		return err
	}

	var firstErr error
	var failedWrites = map[string]*dashdoc.Doc{}
	var failedDels []string
	for id, d := range toWrite {
		raw, err := d.Serialize()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		p := filepath.Join(dir, filenameForID(id))
		if existing, err := os.ReadFile(p); err == nil && bytes.Equal(existing, raw) {
			continue
		}
		if err := atomicWriteFile(p, raw, 0o644); err != nil {
			slog.Warn("boards: write failed", "id", id, "err", err)
			failedWrites[id] = d
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		s.mu.Lock()
		s.writeCount++
		s.mu.Unlock()
		if hook != nil {
			hook(id)
		}
	}
	for _, id := range toDel {
		p := filepath.Join(dir, filenameForID(id))
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			failedDels = append(failedDels, id)
			if firstErr == nil {
				firstErr = err
			}
		} else {
			_ = syncDir(dir)
		}
	}
	if len(failedWrites) > 0 || len(failedDels) > 0 {
		s.requeueFlush(failedWrites, failedDels)
	}
	return firstErr
}

func (s *Store) requeueFlush(writes map[string]*dashdoc.Doc, dels []string) {
	s.mu.Lock()
	for id := range writes {
		if _, exists := s.docs[id]; exists {
			s.dirty[id] = true
		}
	}
	for _, id := range dels {
		if _, exists := s.docs[id]; !exists {
			s.deleted[id] = true
		}
	}
	if len(s.dirty) > 0 || len(s.deleted) > 0 {
		s.scheduleFlushLocked()
	}
	s.mu.Unlock()
}

func filenameForID(id string) string {
	san := sanitizeFileID(id)
	return san + docSuffix
}

// WriteCount returns the number of atomic disk writes performed (for tests & metrics).
func (s *Store) WriteCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeCount
}

// SetDir redirects storage to dir and reloads (used by tests to isolate from /data).
func (s *Store) SetDir(dir string) string {
	s.mu.Lock()
	prev := s.dir
	s.dir = dir
	s.dirty = map[string]bool{}
	s.deleted = map[string]bool{}
	s.mu.Unlock()
	return prev
}

func sanitizeFileID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "dashboard"
	}
	return out
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	_ = syncDir(dir)
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
