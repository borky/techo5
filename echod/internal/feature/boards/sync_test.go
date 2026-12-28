//go:build !dot

package boards

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
)

func TestSyncLeaderFollowerConflictReplayAndLeave(t *testing.T) {
	const hw = "secret-house-word"
	leaderFeat := NewFeature(t.TempDir())
	leaderSync := NewSyncManager(leaderFeat, func() string { return hw })
	leaderSrv := httptest.NewServer(leaderSync)
	defer leaderSrv.Close()

	followerFeat := NewFeature(t.TempDir())
	followerSync := NewSyncManager(followerFeat, func() string { return hw })
	followerSrv := httptest.NewServer(followerSync)
	defer followerSrv.Close()

	if err := leaderSync.ConfigureLeader([]string{followerSrv.URL}); err != nil {
		t.Fatal(err)
	}
	if err := followerSync.ConfigureFollower(leaderSrv.URL); err != nil {
		t.Fatal(err)
	}

	// 1. Leader creates dashboard and pushes to follower.
	ctx := context.Background()
	res, err := leaderFeat.Execute(ctx, "dashboardCreate", map[string]any{"title": "Hallway"})
	if err != nil {
		t.Fatal(err)
	}
	rev1 := res.(map[string]any)["rev"].(string)
	leaderSync.PushToFollowers(ctx)

	got, ok := followerFeat.Store().Get("hallway")
	if !ok || got.Rev() != rev1 {
		t.Fatalf("follower did not receive pushed doc: ok=%v got=%v", ok, got)
	}

	// 2. Follower edits with valid base rev -> succeeds on leader!
	if _, err := followerFeat.Execute(ctx, "dashboardRename", map[string]any{"id": "hallway", "rev": rev1, "title": "Entryway"}); err != nil {
		t.Fatalf("follower write-through failed: %v", err)
	}
	// 3. Stale concurrent edit with old rev1 -> leader rejects with 409 sync_changed!
	if _, err := followerFeat.Execute(ctx, "dashboardRename", map[string]any{"id": "hallway", "rev": rev1, "title": "Clobber"}); err == nil || !strings.Contains(err.Error(), "sync_changed") {
		t.Fatalf("expected sync_changed 409 conflict, got %v", err)
	}

	// 4. Replay of signed request is rejected (401).
	hdr := signSyncHeader(hw, http.MethodGet, "/boards-sync/dashboards", nil, time.Now())
	req1, _ := http.NewRequest(http.MethodGet, leaderSrv.URL+"/boards-sync/dashboards", nil)
	req1.Header.Set(syncHeader, hdr)
	r1, _ := http.DefaultClient.Do(req1)
	r1.Body.Close()
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("first signed GET = %d, want 200", r1.StatusCode)
	}
	req2, _ := http.NewRequest(http.MethodGet, leaderSrv.URL+"/boards-sync/dashboards", nil)
	req2.Header.Set(syncHeader, hdr)
	r2, _ := http.DefaultClient.Do(req2)
	r2.Body.Close()
	if r2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed signed GET = %d, want 401", r2.StatusCode)
	}

	// 5. Oversized payload (>1 MiB) rejected with 413.
	big := bytes.Repeat([]byte("x"), syncMaxBody+128)
	reqBig, _ := http.NewRequest(http.MethodPost, leaderSrv.URL+"/boards-sync/dashboards", bytes.NewReader(big))
	rBig, _ := http.DefaultClient.Do(reqBig)
	rBig.Body.Close()
	if rBig.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized sync body = %d, want 413", rBig.StatusCode)
	}

	// 6. Unreachable leader makes follower read-only; leaving sync keeps local copy writable!
	leaderSrv.Close()
	followerSync.ProbeLeader(ctx)
	if ro, _ := followerFeat.IsReadOnly(); !ro {
		t.Fatal("follower should be read-only while leader is unreachable")
	}
	if err := followerSync.LeaveSync(); err != nil {
		t.Fatal(err)
	}
	if ro, _ := followerFeat.IsReadOnly(); ro {
		t.Fatal("leaving sync must restore local write access")
	}
	if _, ok := followerFeat.Store().Get("hallway"); !ok {
		t.Fatal("leaving sync must retain local dashboards")
	}
	_ = dashdoc.SchemaVersion
}

func TestSyncJoinPreservesLocalBoardAndFutureReplayWindow(t *testing.T) {
	const hw = "secret-house-word"
	leaderFeat := NewFeature(t.TempDir())
	leaderSync := NewSyncManager(leaderFeat, func() string { return hw })
	leaderSrv := httptest.NewServer(leaderSync)
	defer leaderSrv.Close()

	followerFeat := NewFeature(t.TempDir())
	followerSync := NewSyncManager(followerFeat, func() string { return hw })
	followerSrv := httptest.NewServer(followerSync)
	defer followerSrv.Close()

	// Both leader and follower independently created a dashboard with id/path "home".
	ctx := context.Background()
	if _, err := leaderFeat.Execute(ctx, "dashboardCreate", map[string]any{"title": "Home"}); err != nil {
		t.Fatal(err)
	}
	if _, err := followerFeat.Execute(ctx, "dashboardCreate", map[string]any{"title": "Home"}); err != nil {
		t.Fatal(err)
	}
	// Modify follower's local copy so it has a distinct title.
	fLocal, _ := followerFeat.Store().Get("home")
	if _, err := followerFeat.Execute(ctx, "dashboardRename", map[string]any{"id": fLocal.ID(), "rev": fLocal.Rev(), "title": "My Local Home"}); err != nil {
		t.Fatal(err)
	}

	if err := leaderSync.ConfigureLeader([]string{followerSrv.URL}); err != nil {
		t.Fatal(err)
	}
	if err := followerSync.ConfigureFollower(leaderSrv.URL); err != nil {
		t.Fatal(err)
	}
	leaderSync.PushToFollowers(ctx)

	// Follower must keep BOTH the synced "home" AND its preserved pre-sync local board!
	docs := followerFeat.Store().List()
	if len(docs) != 2 {
		t.Fatalf("expected 2 dashboards after join (synced + preserved local), got %d", len(docs))
	}
	foundLocal := false
	for _, d := range docs {
		if d.Title() == "My Local Home" {
			foundLocal = true
		}
	}
	if !foundLocal {
		t.Fatal("follower's pre-sync local board was overwritten instead of preserved")
	}

	// Future-dated signed request (+100s) must stay rejected across the full ts+skew window.
	now := time.Now()
	futureTS := now.Add(100 * time.Second)
	hdr := signSyncHeader(hw, http.MethodGet, "/boards-sync/dashboards", nil, futureTS)
	if err := leaderSync.verifyRequest(hw, hdr, http.MethodGet, "/boards-sync/dashboards", nil, now); err != nil {
		t.Fatalf("initial future-within-skew request should verify: %v", err)
	}
	if err := leaderSync.verifyRequest(hw, hdr, http.MethodGet, "/boards-sync/dashboards", nil, now.Add(125*time.Second)); err == nil {
		t.Fatal("replayed future-dated request must remain rejected until ts+skew")
	}
}

func TestSyncProbeConvergesAndLocalBoardsStayEditable(t *testing.T) {
	const hw = "secret-house-word"
	leaderFeat := NewFeature(t.TempDir())
	leaderSync := NewSyncManager(leaderFeat, func() string { return hw })
	leaderSrv := httptest.NewServer(leaderSync)
	defer leaderSrv.Close()

	followerFeat := NewFeature(t.TempDir())
	followerSync := NewSyncManager(followerFeat, func() string { return hw })

	ctx := context.Background()
	// Leader already has a board; follower has its own separate local board before joining.
	if _, err := leaderFeat.Execute(ctx, "dashboardCreate", map[string]any{"title": "Leader Room"}); err != nil {
		t.Fatal(err)
	}
	if _, err := followerFeat.Execute(ctx, "dashboardCreate", map[string]any{"title": "Follower Only"}); err != nil {
		t.Fatal(err)
	}

	if err := leaderSync.ConfigureLeader(nil); err != nil {
		t.Fatal(err)
	}
	// ConfigureFollower probes the leader and MUST immediately pull "leader-room" without any push!
	if err := followerSync.ConfigureFollower(leaderSrv.URL); err != nil {
		t.Fatal(err)
	}
	if _, ok := followerFeat.Store().Get("leader-room"); !ok {
		t.Fatal("ConfigureFollower/ProbeLeader did not pull existing leader dashboard")
	}

	// Leader modifies "leader-room" while follower missed push -> next ProbeLeader converges it!
	ld, _ := leaderFeat.Store().Get("leader-room")
	if _, err := leaderFeat.Execute(ctx, "dashboardRename", map[string]any{"id": ld.ID(), "rev": ld.Rev(), "title": "Leader Room v2"}); err != nil {
		t.Fatal(err)
	}
	followerSync.ProbeLeader(ctx)
	fd, ok := followerFeat.Store().Get("leader-room")
	if !ok || fd.Title() != "Leader Room v2" {
		t.Fatalf("ProbeLeader did not converge updated dashboard: ok=%v got=%v", ok, fd)
	}

	// Follower's own unsynced local board MUST remain editable and deletable while synced!
	own, ok := followerFeat.Store().Get("follower-only")
	if !ok {
		t.Fatal("follower's own local board disappeared")
	}
	edRes, err := followerFeat.Execute(ctx, "dashboardRename", map[string]any{"id": own.ID(), "rev": own.Rev(), "title": "Follower Edited"})
	if err != nil {
		t.Fatalf("editing follower's own local board while synced failed: %v", err)
	}
	newRev := edRes.(map[string]any)["rev"].(string)
	if _, err := followerFeat.Execute(ctx, "dashboardDelete", map[string]any{"id": own.ID(), "rev": newRev}); err != nil {
		t.Fatalf("deleting follower's own local board while synced failed: %v", err)
	}
}
