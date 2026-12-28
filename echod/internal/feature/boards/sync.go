//go:build !dot

package boards

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/web"
	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
)

// Dashboard Sync (§11): optional leader/follower synchronization of local dashboards over a
// dedicated house-word-signed endpoint (off by default, separate from feature/share).
//
// Leader holds the master copy, serializes member writes one at a time with strict base-rev
// optimistic concurrency (409 sync_changed on conflict), and pushes manifests + changed docs
// within ~1 s of any edit. Followers pin their leader explicitly (never trusting mDNS), route
// writes to the leader first, become read-only while the leader is unreachable, and retain all
// dashboards locally upon leaving sync.

const (
	syncEndpointPrefix = "/boards-sync/"
	syncHeader         = "X-Techo5-BoardSync"
	syncSalt           = "techo5-boards-sync v1"
	syncMaxBody        = 1 << 20 // 1 MiB
	syncMaxSkew        = 2 * time.Minute
	syncMaxNonces      = 512
)

// SyncManager coordinates leader/follower dashboard synchronization for a Feature.
type SyncManager struct {
	f *Feature

	mu                sync.Mutex
	leaderMu          sync.Mutex // serializes member writes on leader
	followers         map[string]string
	leaderReachable   bool
	lastPushHash      string
	pushTimer         *time.Timer
	seenNonces        map[string]time.Time
	httpClient        *http.Client
	houseWordProvider func() string
}

// NewSyncManager constructs a SyncManager bound to f and wires its write/delete/read-only hooks.
func NewSyncManager(f *Feature, houseWord func() string) *SyncManager {
	if houseWord == nil {
		houseWord = func() string { return config.Get().Home.HouseWord }
	}
	sm := &SyncManager{
		f:          f,
		followers:  map[string]string{},
		seenNonces: map[string]time.Time{},
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		houseWordProvider: houseWord,
	}
	for _, addr := range f.Store().SyncState().Followers {
		if addr != "" {
			sm.followers[addr] = addr
		}
	}
	f.SetSyncHooks(sm.writeThrough, sm.deleteThrough, sm.schedulePush, sm.readOnlyGate, sm.ProbeLeader)
	return sm
}

var (
	syncOnce   sync.Once
	sharedSync *SyncManager
)

// Sync returns the shared dashboard sync manager.
func Sync() *SyncManager {
	syncOnce.Do(func() {
		sharedSync = NewSyncManager(Get(), nil)
		web.Handle(syncEndpointPrefix, "", sharedSync.endpointOpen, sharedSync.ServeHTTP)
	})
	return sharedSync
}

func (sm *SyncManager) endpointOpen() bool {
	st := sm.f.Store().SyncState()
	return st.Enabled && sm.houseWordProvider() != ""
}

// ConfigureLeader enables leader mode on this device and persists its follower list.
func (sm *SyncManager) ConfigureLeader(followers []string) error {
	if sm.houseWordProvider() == "" {
		return errors.New("dashboard sync requires a house word")
	}
	cleaned := make([]string, 0, len(followers))
	sm.mu.Lock()
	sm.followers = map[string]string{}
	for _, addr := range followers {
		addr = strings.TrimRight(strings.TrimSpace(addr), "/")
		if addr != "" {
			sm.followers[addr] = addr
			cleaned = append(cleaned, addr)
		}
	}
	sm.mu.Unlock()
	if err := sm.f.Store().SetSyncState(SyncState{Enabled: true, Role: "leader", Followers: cleaned}); err != nil {
		return err
	}
	sm.schedulePush()
	return nil
}

// ConfigureFollower pins an explicit leader URL (e.g. "http://192.168.1.20:8181").
func (sm *SyncManager) ConfigureFollower(leaderURL string) error {
	if sm.houseWordProvider() == "" {
		return errors.New("dashboard sync requires a house word")
	}
	leaderURL = strings.TrimRight(strings.TrimSpace(leaderURL), "/")
	if leaderURL == "" {
		return errors.New("leader address required")
	}
	if err := sm.f.Store().SetSyncState(SyncState{Enabled: true, Role: "follower", Leader: leaderURL}); err != nil {
		return err
	}
	sm.ProbeLeader(context.Background())
	return nil
}

// LeaveSync turns off sync while keeping every dashboard as this device's own local copy.
func (sm *SyncManager) LeaveSync() error {
	sm.mu.Lock()
	sm.leaderReachable = false
	if sm.pushTimer != nil {
		sm.pushTimer.Stop()
		sm.pushTimer = nil
	}
	sm.mu.Unlock()
	return sm.f.Store().SetSyncState(SyncState{Enabled: false})
}

// ProbeLeader checks leader reachability via GET /boards-sync/dashboards and pulls any
// missing or updated dashboards so followers converge after joining or missing pushes.
func (sm *SyncManager) ProbeLeader(ctx context.Context) bool {
	st := sm.f.Store().SyncState()
	if !st.Enabled || st.Role != "follower" || st.Leader == "" {
		return false
	}
	code, body, err := sm.signedCall(ctx, http.MethodGet, st.Leader+syncEndpointPrefix+"dashboards", nil)
	ok := err == nil && code == http.StatusOK
	sm.mu.Lock()
	sm.leaderReachable = ok
	sm.mu.Unlock()
	if !ok {
		return false
	}
	var resp struct {
		Manifest map[string]string `json:"manifest"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.Manifest == nil {
		return true
	}
	// Compare leader manifest with our local store & SyncedIDs.
	syncedSet := make(map[string]bool, len(st.SyncedIDs))
	for _, id := range st.SyncedIDs {
		syncedSet[id] = true
	}
	var wanted []string
	for id, rev := range resp.Manifest {
		cur, exists := sm.f.Store().Get(id)
		if !exists || cur.Rev() != rev || !syncedSet[id] {
			wanted = append(wanted, id)
		}
	}
	hasDeletions := false
	for id := range syncedSet {
		if _, inManifest := resp.Manifest[id]; !inManifest {
			hasDeletions = true
			break
		}
	}
	if len(wanted) == 0 && !hasDeletions {
		return true
	}
	var pulled []map[string]any
	if len(wanted) > 0 {
		pullReq, _ := json.Marshal(map[string]any{"ids": wanted})
		pCode, pBody, pErr := sm.signedCall(ctx, http.MethodPost, st.Leader+syncEndpointPrefix+"pull", pullReq)
		if pErr != nil || pCode != http.StatusOK {
			return true
		}
		var pResp struct {
			Manifest   map[string]string `json:"manifest"`
			Dashboards []map[string]any  `json:"dashboards"`
		}
		if json.Unmarshal(pBody, &pResp) != nil {
			return true
		}
		if pResp.Manifest != nil {
			resp.Manifest = pResp.Manifest
		}
		pulled = pResp.Dashboards
	}
	sm.applySyncedPayload(resp.Manifest, pulled)
	return true
}

func (sm *SyncManager) readOnlyGate() (bool, string) {
	st := sm.f.Store().SyncState()
	if !st.Enabled || st.Role != "follower" {
		return false, ""
	}
	sm.mu.Lock()
	up := sm.leaderReachable
	sm.mu.Unlock()
	if !up {
		return true, "dashboard sync leader is unreachable (read-only)"
	}
	return false, ""
}

func isSyncedID(st SyncState, id string) bool {
	for _, s := range st.SyncedIDs {
		if s == id {
			return true
		}
	}
	return false
}

func (sm *SyncManager) writeThrough(ctx context.Context, doc *dashdoc.Doc, baseRev string) (*dashdoc.Doc, error) {
	st := sm.f.Store().SyncState()
	if !st.Enabled || st.Role != "follower" {
		return doc, nil
	}
	// Follower's own unsynced local boards (including preserved -local copies) stay editable locally!
	// Only newly created boards (baseRev == "") and IDs in SyncedIDs write through to the leader.
	if baseRev != "" && !isSyncedID(st, doc.ID()) {
		return doc, nil
	}
	payload, _ := json.Marshal(map[string]any{"doc": doc.Raw(), "base": baseRev})
	code, body, err := sm.signedCall(ctx, http.MethodPost, st.Leader+syncEndpointPrefix+"dashboards", payload)
	if err != nil {
		sm.mu.Lock()
		sm.leaderReachable = false
		sm.mu.Unlock()
		return nil, fmt.Errorf("sync leader unreachable: %w", err)
	}
	if code == http.StatusConflict {
		return nil, fmt.Errorf("sync_changed: %s", strings.TrimSpace(string(body)))
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("sync leader refused write (%d): %s", code, strings.TrimSpace(string(body)))
	}
	// Adopt any leader-resolved id/path for newly created dashboards so follower stays in step.
	outDoc := doc
	var resp struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	if json.Unmarshal(body, &resp) == nil && resp.ID != "" && (resp.ID != doc.ID() || resp.Path != doc.Path()) {
		raw := doc.Raw()
		raw["id"] = resp.ID
		if resp.Path != "" {
			raw["path"] = resp.Path
		}
		if adopted, err := dashdoc.FromMap(raw); err == nil {
			outDoc = adopted
		}
	}
	if !isSyncedID(st, outDoc.ID()) {
		st.SyncedIDs = append(st.SyncedIDs, outDoc.ID())
		_ = sm.f.Store().SetSyncState(st)
	}
	return outDoc, nil
}

func (sm *SyncManager) deleteThrough(ctx context.Context, id, baseRev string) error {
	st := sm.f.Store().SyncState()
	if !st.Enabled || st.Role != "follower" {
		return nil
	}
	// Follower's own unsynced local boards delete locally without calling the leader.
	if !isSyncedID(st, id) {
		return nil
	}
	payload, _ := json.Marshal(map[string]any{"id": id, "base": baseRev})
	code, body, err := sm.signedCall(ctx, http.MethodPost, st.Leader+syncEndpointPrefix+"dashboards/delete", payload)
	if err != nil {
		sm.mu.Lock()
		sm.leaderReachable = false
		sm.mu.Unlock()
		return fmt.Errorf("sync leader unreachable: %w", err)
	}
	if code == http.StatusConflict {
		return fmt.Errorf("sync_changed: %s", strings.TrimSpace(string(body)))
	}
	if code != http.StatusOK {
		return fmt.Errorf("sync leader refused delete (%d): %s", code, strings.TrimSpace(string(body)))
	}
	filtered := make([]string, 0, len(st.SyncedIDs))
	for _, s := range st.SyncedIDs {
		if s != id {
			filtered = append(filtered, s)
		}
	}
	st.SyncedIDs = filtered
	_ = sm.f.Store().SetSyncState(st)
	return nil
}

func (sm *SyncManager) schedulePush() {
	st := sm.f.Store().SyncState()
	if !st.Enabled || st.Role != "leader" {
		return
	}
	sm.mu.Lock()
	if sm.pushTimer != nil {
		sm.pushTimer.Stop()
	}
	sm.pushTimer = time.AfterFunc(time.Second, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		sm.PushToFollowers(ctx)
	})
	sm.mu.Unlock()
}

// PushToFollowers pushes the leader's manifest + documents to all configured followers.
func (sm *SyncManager) PushToFollowers(ctx context.Context) {
	docs := sm.f.Store().List()
	manifest := make(map[string]string, len(docs))
	rawDocs := make([]map[string]any, 0, len(docs))
	var fp strings.Builder
	for _, d := range docs {
		manifest[d.ID()] = d.Rev()
		rawDocs = append(rawDocs, d.Raw())
		fp.WriteString(d.ID() + ":" + d.Rev() + ";")
	}
	sm.mu.Lock()
	if sm.lastPushHash == fp.String() && len(sm.followers) == 0 {
		sm.mu.Unlock()
		return
	}
	sm.lastPushHash = fp.String()
	targets := make([]string, 0, len(sm.followers))
	for addr := range sm.followers {
		targets = append(targets, addr)
	}
	sm.mu.Unlock()

	payload, err := json.Marshal(map[string]any{
		"manifest":   manifest,
		"dashboards": rawDocs,
	})
	if err != nil {
		return
	}
	if len(payload) > syncMaxBody {
		slog.Warn("boards sync: skipping push exceeding 1 MiB limit", "bytes", len(payload))
		return
	}
	for _, addr := range targets {
		fCtx, fCancel := context.WithTimeout(ctx, 10*time.Second)
		code, _, err := sm.signedCall(fCtx, http.MethodPost, addr+syncEndpointPrefix+"apply", payload)
		fCancel()
		if err != nil || code != http.StatusOK {
			slog.Warn("boards sync: follower push failed", "follower", addr, "code", code, "err", err)
		}
	}
}

// ServeHTTP handles leader and follower dashboard sync requests under /boards-sync/.
func (sm *SyncManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hw := sm.houseWordProvider()
	if hw == "" {
		http.Error(w, "sync not configured", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, syncMaxBody+1))
	if err != nil {
		http.Error(w, "read failed", http.StatusBadRequest)
		return
	}
	if len(body) > syncMaxBody {
		http.Error(w, "payload exceeds 1 MiB limit", http.StatusRequestEntityTooLarge)
		return
	}
	if err := sm.verifyRequest(hw, r.Header.Get(syncHeader), r.Method, r.URL.RequestURI(), body, time.Now()); err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}

	sub := strings.TrimPrefix(r.URL.Path, syncEndpointPrefix)
	st := sm.f.Store().SyncState()
	switch {
	case sub == "dashboards" && r.Method == http.MethodGet:
		manifest := map[string]string{}
		for _, d := range sm.f.Store().List() {
			manifest[d.ID()] = d.Rev()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "role": st.Role, "manifest": manifest})

	case sub == "dashboards" && r.Method == http.MethodPost:
		if st.Role != "leader" {
			http.Error(w, "not sync leader", http.StatusForbidden)
			return
		}
		sm.handleLeaderSave(w, body)

	case sub == "dashboards/delete" && r.Method == http.MethodPost:
		if st.Role != "leader" {
			http.Error(w, "not sync leader", http.StatusForbidden)
			return
		}
		sm.handleLeaderDelete(w, body)

	case sub == "pull" && r.Method == http.MethodPost:
		if st.Role != "leader" {
			http.Error(w, "not sync leader", http.StatusForbidden)
			return
		}
		sm.handleLeaderPull(w, body)

	case sub == "apply" && r.Method == http.MethodPost:
		if st.Role != "follower" {
			http.Error(w, "not sync follower", http.StatusForbidden)
			return
		}
		sm.handleFollowerApply(w, body)

	default:
		http.NotFound(w, r)
	}
}

func (sm *SyncManager) handleLeaderSave(w http.ResponseWriter, body []byte) {
	sm.leaderMu.Lock()
	defer sm.leaderMu.Unlock()

	var req struct {
		Doc  map[string]any `json:"doc"`
		Base string         `json:"base"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Doc == nil {
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}
	doc, err := dashdoc.FromMap(req.Doc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if cur, exists := sm.f.Store().Get(doc.ID()); exists {
		if req.Base == "" || cur.Rev() != req.Base {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "sync_changed: rev is now " + cur.Rev()})
			return
		}
	} else {
		// New dashboard: auto-resolve path clashes to a free path.
		if _, clash := sm.f.Store().Get(doc.Path()); clash {
			free := dashdoc.UniquePath(doc.Path(), sm.f.Store().Paths())
			raw := doc.Raw()
			raw["id"] = free
			raw["path"] = free
			doc, err = dashdoc.FromMap(raw)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
	}
	if err := sm.f.Store().Put(doc, req.Base, true); err != nil {
		if errors.Is(err, ErrStaleRev) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "sync_changed: " + err.Error()})
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sm.f.pokeSubs()
	sm.f.publish(Event{Action: "updated", ID: doc.ID(), Path: doc.Path(), Rev: doc.Rev()})
	sm.f.Changed.Emit(struct{}{})
	sm.schedulePush()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": doc.ID(), "path": doc.Path(), "rev": doc.Rev()})
}

func (sm *SyncManager) handleLeaderDelete(w http.ResponseWriter, body []byte) {
	sm.leaderMu.Lock()
	defer sm.leaderMu.Unlock()

	var req struct {
		ID   string `json:"id"`
		Base string `json:"base"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.ID == "" {
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}
	if err := sm.f.Store().Delete(req.ID, req.Base); err != nil {
		if errors.Is(err, ErrStaleRev) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "sync_changed: " + err.Error()})
			return
		}
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if ed, edBoard := sm.f.Editing(); ed != nil && edBoard == req.ID {
		_ = sm.f.DiscardEdit()
	}
	sm.f.pokeSubs()
	sm.f.publish(Event{Action: "deleted", ID: req.ID})
	sm.f.Changed.Emit(struct{}{})
	sm.schedulePush()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (sm *SyncManager) handleLeaderPull(w http.ResponseWriter, body []byte) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}
	wanted := make(map[string]bool, len(req.IDs))
	for _, id := range req.IDs {
		wanted[id] = true
	}
	docs := sm.f.Store().List()
	manifest := make(map[string]string, len(docs))
	outDocs := make([]map[string]any, 0, len(wanted))
	for _, d := range docs {
		manifest[d.ID()] = d.Rev()
		if len(wanted) == 0 || wanted[d.ID()] {
			outDocs = append(outDocs, d.Raw())
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "manifest": manifest, "dashboards": outDocs})
}

func (sm *SyncManager) handleFollowerApply(w http.ResponseWriter, body []byte) {
	var req struct {
		Manifest   map[string]string `json:"manifest"`
		Dashboards []map[string]any  `json:"dashboards"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}
	applied := sm.applySyncedPayload(req.Manifest, req.Dashboards)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "applied": applied})
}

func (sm *SyncManager) applySyncedPayload(manifest map[string]string, dashboards []map[string]any) int {
	st := sm.f.Store().SyncState()
	prevSynced := map[string]bool{}
	for _, id := range st.SyncedIDs {
		prevSynced[id] = true
	}

	nextSynced := map[string]bool{}
	for id := range manifest {
		nextSynced[id] = true
	}
	for _, rm := range dashboards {
		doc, err := dashdoc.FromMap(rm)
		if err != nil {
			continue
		}
		nextSynced[doc.ID()] = true
		if cur, ok := sm.f.Store().Get(doc.ID()); ok {
			if cur.Rev() == doc.Rev() {
				continue
			}
			// If an unrelated pre-sync local dashboard holds this same ID, preserve it under a free ID/path!
			if !prevSynced[doc.ID()] {
				free := dashdoc.UniquePath(cur.Path()+"-local", sm.f.Store().Paths())
				raw := cur.Raw()
				raw["id"] = free
				raw["path"] = free
				if moved, err := dashdoc.FromMap(raw); err == nil {
					_ = sm.f.Store().Put(moved, "", true)
				}
			}
		}
		// Rename any unrelated local dashboard occupying the same path.
		for _, existing := range sm.f.Store().List() {
			if existing.ID() != doc.ID() && existing.Path() == doc.Path() {
				free := dashdoc.UniquePath(existing.Path()+"-local", sm.f.Store().Paths())
				raw := existing.Raw()
				raw["path"] = free
				if moved, err := dashdoc.FromMap(raw); err == nil {
					_ = sm.f.Store().Put(moved, existing.Rev(), true)
				}
			}
		}
		_ = sm.f.Store().PutForce(doc, true)
	}
	// Remove previously synced dashboards only when explicitly absent from a valid manifest
	// (preserving newer-schema docs that failed local parsing while still listed in manifest).
	if manifest != nil {
		for id := range prevSynced {
			if _, inManifest := manifest[id]; !inManifest {
				_ = sm.f.Store().Delete(id, "")
				if ed, edBoard := sm.f.Editing(); ed != nil && edBoard == id {
					_ = sm.f.DiscardEdit()
				}
			}
		}
	}
	ids := make([]string, 0, len(nextSynced))
	for id := range nextSynced {
		ids = append(ids, id)
	}
	st.SyncedIDs = ids
	_ = sm.f.Store().SetSyncState(st)
	sm.mu.Lock()
	sm.leaderReachable = true
	sm.mu.Unlock()
	sm.f.pokeSubs()
	sm.f.publish(Event{Action: "sync_applied"})
	sm.f.Changed.Emit(struct{}{})
	return len(ids)
}

// HMAC-SHA256 signing & replay verification using dedicated syncSalt.

func syncKey(houseWord string) []byte {
	mac := hmac.New(sha256.New, []byte(syncSalt))
	mac.Write([]byte(houseWord))
	return mac.Sum(nil)
}

func signSyncHeader(houseWord, method, reqURI string, body []byte, now time.Time) string {
	var nb [12]byte
	_, _ = rand.Read(nb[:])
	nonce := hex.EncodeToString(nb[:])
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := computeSyncSig(houseWord, ts, nonce, method, reqURI, body)
	return ts + "." + nonce + "." + sig
}

func computeSyncSig(houseWord, ts, nonce, method, reqURI string, body []byte) string {
	bh := sha256.Sum256(body)
	mac := hmac.New(sha256.New, syncKey(houseWord))
	mac.Write([]byte(ts + "\n" + nonce + "\n" + method + "\n" + reqURI + "\n" + hex.EncodeToString(bh[:])))
	return hex.EncodeToString(mac.Sum(nil))
}

func (sm *SyncManager) verifyRequest(houseWord, hdr, method, reqURI string, body []byte, now time.Time) error {
	parts := strings.Split(hdr, ".")
	if len(parts) != 3 {
		return errors.New("missing or malformed sync signature")
	}
	ts, nonce, sig := parts[0], parts[1], parts[2]
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return errors.New("bad sync timestamp")
	}
	delta := now.Sub(time.Unix(sec, 0))
	if delta < -syncMaxSkew || delta > syncMaxSkew {
		return errors.New("stale sync timestamp")
	}
	want := computeSyncSig(houseWord, ts, nonce, method, reqURI, body)
	if !hmac.Equal([]byte(sig), []byte(want)) {
		return errors.New("invalid sync signature")
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for k, exp := range sm.seenNonces {
		if now.After(exp) {
			delete(sm.seenNonces, k)
		}
	}
	if _, replay := sm.seenNonces[nonce]; replay {
		return errors.New("replayed sync nonce")
	}
	if len(sm.seenNonces) >= syncMaxNonces {
		return errors.New("sync replay window full; retry shortly")
	}
	// Expire strictly at signed timestamp + skew so future-dated messages cannot replay inside the window.
	sm.seenNonces[nonce] = time.Unix(sec, 0).Add(syncMaxSkew)
	return nil
}

func (sm *SyncManager) signedCall(ctx context.Context, method, fullURL string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, fullURL, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(syncHeader, signSyncHeader(sm.houseWordProvider(), method, req.URL.RequestURI(), body, time.Now()))
	resp, err := sm.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, syncMaxBody))
	return resp.StatusCode, out, nil
}
