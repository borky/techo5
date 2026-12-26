//go:build !dot && !spot && !panel

package ytapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/video"
)

// freshFeature is a Feature whose ytapp.json lives in a temporary directory the test owns, so no
// test reads or writes the device's real state file (or another test's).
func freshFeature(t *testing.T) *Feature {
	t.Helper()
	old := stateFile
	stateFile = filepath.Join(t.TempDir(), "ytapp.json")
	t.Cleanup(func() { stateFile = old })
	return &Feature{tokens: map[string]cachedToken{}, revoked: map[string]bool{}}
}

// The state file holds refresh tokens, so it must be private (0600), and the profile lifecycle
// (add, dedup, switch, remove, guest fallback) and the custom OAuth credentials behave as the UI
// and feature/ytcast expect.
func TestStateStorePrivacyAndProfileLifecycle(t *testing.T) {
	f := freshFeature(t)

	if f.Enabled() {
		t.Fatal("a fresh state must start with the app disabled")
	}
	if err := f.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if !f.Enabled() {
		t.Fatal("SetEnabled(true) not reflected")
	}
	fi, err := os.Stat(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("ytapp.json mode = %o, want 0600 (refresh tokens are private)", perm)
	}
	if err := f.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if f.Enabled() {
		t.Fatal("SetEnabled(false) not reflected")
	}

	a, err := f.upsertProfile("Alice", "@alice", "https://avatar/a", "gaia-alice", "refresh-a1", "access-a1", 3600)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.upsertProfile("Bob", "@bob", "", "gaia-bob", "refresh-b1", "access-b1", 3600)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Profiles()) != 2 {
		t.Fatalf("profiles = %+v, want two", f.Profiles())
	}
	if active, ok := f.ActiveProfile(); !ok || active.ID != b.ID {
		t.Fatalf("active = %+v, %v, want the just-added profile %s", active, ok, b.ID)
	}

	// Upserting the same GaiaID updates the saved profile in place instead of adding a second one.
	a2, err := f.upsertProfile("Alice Renewed", "@alice", "https://avatar/a2", "gaia-alice", "refresh-a2", "access-a2", 3600)
	if err != nil {
		t.Fatal(err)
	}
	if a2.ID != a.ID {
		t.Errorf("dedup by GaiaID kept a new id %q for the old profile %q", a2.ID, a.ID)
	}
	if len(f.Profiles()) != 2 {
		t.Fatalf("profiles after dedup = %+v, want still two", f.Profiles())
	}
	f.mu.Lock()
	var savedA Profile
	for _, p := range f.state.Profiles {
		if p.ID == a.ID {
			savedA = p
		}
	}
	f.mu.Unlock()
	if savedA.RefreshToken != "refresh-a2" || savedA.Name != "Alice Renewed" {
		t.Errorf("dedup did not update the saved profile: %+v", savedA)
	}

	// SwitchProfile moves the active profile, ignores unknown ids, and "" returns to Guest.
	if err := f.SwitchProfile(a.ID); err != nil {
		t.Fatal(err)
	}
	if active, ok := f.ActiveProfile(); !ok || active.ID != a.ID {
		t.Fatalf("active after switch = %+v, %v, want %s", active, ok, a.ID)
	}
	if err := f.SwitchProfile("no-such-profile"); err != nil {
		t.Fatal(err)
	}
	if active, ok := f.ActiveProfile(); !ok || active.ID != a.ID {
		t.Fatalf("switching to an unknown id changed the active profile: %+v, %v", active, ok)
	}
	if err := f.SwitchProfile(""); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.ActiveProfile(); ok {
		t.Fatal("Guest mode must have no active profile")
	}

	// RemoveProfile re-activates the next saved profile, or falls back to Guest when none is left.
	if err := f.SwitchProfile(a.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveProfile(a.ID); err != nil {
		t.Fatal(err)
	}
	if active, ok := f.ActiveProfile(); !ok || active.ID != b.ID {
		t.Fatalf("active after removing the active profile = %+v, %v, want %s", active, ok, b.ID)
	}
	if err := f.RemoveProfile(b.ID); err != nil {
		t.Fatal(err)
	}
	if len(f.Profiles()) != 0 {
		t.Fatalf("profiles after removing all = %+v, want none", f.Profiles())
	}
	if _, ok := f.ActiveProfile(); ok {
		t.Fatal("removing the last profile must fall back to Guest")
	}

	// Custom OAuth credentials are stored trimmed and never exposed, only reported as present.
	if f.HasCustomOAuth() {
		t.Fatal("no credentials saved yet")
	}
	if err := f.SetCustomOAuth("  client-id  ", "  client-secret  "); err != nil {
		t.Fatal(err)
	}
	if !f.HasCustomOAuth() {
		t.Fatal("credentials not saved")
	}
	f.mu.Lock()
	cid, csec := f.state.ClientID, f.state.ClientSecret
	f.mu.Unlock()
	if cid != "client-id" || csec != "client-secret" {
		t.Errorf("credentials not stored trimmed: %q, %q", cid, csec)
	}
	if err := f.SetCustomOAuth("", ""); err != nil {
		t.Fatal(err)
	}
	if f.HasCustomOAuth() {
		t.Fatal("clearing the credentials failed")
	}
}

// The device code flow, the account_menu lookup and the token cache/refresh/revocation all run
// against a local server; nothing touches the real YouTube.
func TestOAuthDeviceFlowAndTokenRefresh(t *testing.T) {
	f := freshFeature(t)
	ctx := context.Background()

	var tokenCalls atomic.Int32
	var revokeMode atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tv":
			fmt.Fprint(w, `<html><head><script id="base-js" src="/s/tv-base"></script></head></html>`)
		case "/s/tv-base":
			fmt.Fprint(w, `var data = {clientId:"tv-client-id",secret:"tv-test-s",page:"ad"};`)
		case "/o/oauth2/device/code":
			var req struct {
				ClientID string `json:"client_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.ClientID != "tv-client-id" {
				t.Errorf("device code asked for client_id %q, want the discovered one", req.ClientID)
			}
			fmt.Fprint(w, `{"device_code":"device-code-1","user_code":"ABCD-EFGH",`+
				`"verification_url":"https://www.google.com/device",`+
				`"verification_url_complete":"https://www.google.com/device?user_code=ABCD-EFGH",`+
				`"expires_in":1800,"interval":5}`)
		case "/o/oauth2/token":
			tokenCalls.Add(1)
			if revokeMode.Load() {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"invalid_grant"}`)
				return
			}
			if tokenCalls.Load() == 1 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"authorization_pending"}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"access-1","refresh_token":"refresh-1","expires_in":3600}`)
		case "/account_menu":
			if got := r.Header.Get("Authorization"); got != "Bearer access-1" {
				t.Errorf("account_menu Authorization = %q, want the Bearer token", got)
			}
			fmt.Fprint(w, `{"header":{"activeAccountHeaderRenderer":{`+
				`"accountName":{"simpleText":"Menu User"},`+
				`"channelHandle":{"simpleText":"@menu"},`+
				`"accountPhoto":{"sources":[{"url":"https://avatar/menu","width":100}]}}},`+
				`"item":{"accountItem":{"isSelected":true,`+
				`"serviceEndpoint":{"selectActiveIdentityEndpoint":{"supportedTokens":[`+
				`{"datasyncIdToken":{"datasyncIdToken":"111111111111111111111||sig"}}]}}}}}`)
		default:
			t.Errorf("unexpected request path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	oldBase, oldDevice, oldToken, oldMenu := ytBaseURL, oauthDeviceURL, oauthTokenURL, accountMenuURL
	ytBaseURL = srv.URL
	oauthDeviceURL = srv.URL + "/o/oauth2/device/code"
	oauthTokenURL = srv.URL + "/o/oauth2/token"
	accountMenuURL = srv.URL + "/account_menu"
	t.Cleanup(func() {
		ytBaseURL, oauthDeviceURL, oauthTokenURL, accountMenuURL = oldBase, oldDevice, oldToken, oldMenu
	})

	// The TV client is discovered from youtube.com/tv's base-js bundle.
	id, secret, err := discoverTVClient(ctx)
	if err != nil || id != "tv-client-id" || secret != "tv-test-s" {
		t.Fatalf("discoverTVClient = %q, %q, %v", id, secret, err)
	}

	// The device code comes back with the user code, and polling answers authorization_pending
	// once before the tokens.
	dc, err := requestDeviceCode(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if dc.UserCode != "ABCD-EFGH" || dc.DeviceCode != "device-code-1" || dc.Interval != 5 || dc.ExpiresIn != 1800 {
		t.Fatalf("device code = %+v", dc)
	}
	if _, code, err := pollDeviceToken(ctx, id, secret, dc.DeviceCode); err != nil || code != "authorization_pending" {
		t.Fatalf("first poll = %q, %v, want authorization_pending", code, err)
	}
	tok, code, err := pollDeviceToken(ctx, id, secret, dc.DeviceCode)
	if err != nil || code != "" || tok.AccessToken != "access-1" || tok.RefreshToken != "refresh-1" || tok.ExpiresIn != 3600 {
		t.Fatalf("second poll = %+v, %q, %v", tok, code, err)
	}

	// account_menu reads who signed in, carrying the Bearer token.
	name, handle, avatar, gaia := fetchAccountInfo(ctx, "access-1")
	if name != "Menu User" || handle != "@menu" || avatar != "https://avatar/menu" || gaia != "111111111111111111111" {
		t.Fatalf("fetchAccountInfo = %q, %q, %q, %q", name, handle, avatar, gaia)
	}

	// parseAccountMenu finds the GaiaID from obfuscatedGaiaId, from the datasyncId head as a
	// fallback, and ignores a datasyncId too short to be one.
	var root any
	parse := func(doc string) string {
		t.Helper()
		if err := json.Unmarshal([]byte(doc), &root); err != nil {
			t.Fatal(err)
		}
		_, _, _, g := parseAccountMenu(root)
		return g
	}
	if g := parse(`{"a":{"obfuscatedGaiaId":"gaia-direct","datasyncId":"999999999999999999999||x"}}`); g != "gaia-direct" {
		t.Errorf("parseAccountMenu gaia = %q, want obfuscatedGaiaId", g)
	}
	if g := parse(`{"a":{"datasyncId":"222222222222222222222||sig"}}`); g != "222222222222222222222" {
		t.Errorf("parseAccountMenu gaia = %q, want the datasyncId head", g)
	}
	if g := parse(`{"a":{"datasyncId":"123||x"}}`); g != "" {
		t.Errorf("parseAccountMenu gaia = %q, want a short datasyncId ignored", g)
	}

	// The token cache: a valid cached token is reused, forceRefresh mints a new one, and an
	// invalid_grant revokes the profile (NeedsAuth) until the user signs in again.
	if err := f.SetCustomOAuth("cid", "csec"); err != nil {
		t.Fatal(err)
	}
	prof, err := f.upsertProfile("Alice", "@alice", "", "gaia-alice", "refresh-a", "access-cached", 3600)
	if err != nil {
		t.Fatal(err)
	}
	before := tokenCalls.Load()
	gotTok, gotGaia, err := f.accessToken(ctx, prof.ID, false)
	if err != nil || gotTok != "access-cached" || gotGaia != "gaia-alice" {
		t.Fatalf("cached accessToken = %q, %q, %v", gotTok, gotGaia, err)
	}
	if tokenCalls.Load() != before {
		t.Fatal("a valid cached token must not trigger a refresh")
	}
	gotTok, _, err = f.accessToken(ctx, prof.ID, true)
	if err != nil || gotTok != "access-1" {
		t.Fatalf("forced refresh = %q, %v, want access-1", gotTok, err)
	}
	if tokenCalls.Load() != before+1 {
		t.Fatalf("forceRefresh made %d token calls, want exactly 1", tokenCalls.Load()-before)
	}

	revokeMode.Store(true)
	if _, _, err := f.accessToken(ctx, prof.ID, true); !errors.Is(err, errAuthRevoked) {
		t.Fatalf("revoked refresh = %v, want errAuthRevoked", err)
	}
	if _, _, err := f.accessToken(ctx, prof.ID, false); !errors.Is(err, errAuthRevoked) {
		t.Fatalf("accessToken after revocation = %v, want errAuthRevoked", err)
	}
	profiles := f.Profiles()
	if len(profiles) != 1 || !profiles[0].NeedsAuth {
		t.Fatalf("profile must be marked NeedsAuth after invalid_grant: %+v", profiles)
	}
}

const lockupFeed = `{
 "shelf": {"lockupViewModel": {
   "contentType": "LOCKUP_CONTENT_TYPE_VIDEO",
   "contentId": "lockupvid01",
   "metadata": {"lockupMetadataViewModel": {
     "title": {"content": "Lockup Video"},
     "metadata": {"contentMetadataViewModel": {"metadataRows": [
        {"metadataParts": [{"text": {"content": "Channel One"}}]},
        {"metadataParts": [{"text": {"content": "12K views"}}, {"text": {"content": "2 days ago"}}]}
     ]}}
   }},
   "contentImage": {"thumbnailViewModel": {
     "image": {"sources": [{"url": "//i.ytimg.com/vi/lockupvid01/hqdefault.jpg", "width": 480}]},
     "overlays": [{"thumbnailOverlayTimeStatusRenderer": {"text": {"simpleText": "12:34"}}}]
   }}
 }},
 "playlist": {"lockupViewModel": {"contentType": "LOCKUP_CONTENT_TYPE_PLAYLIST", "contentId": "playlistid1"}},
 "tile": {"tileRenderer": {
   "contentId": "tilevid0001",
   "header": {"tileHeaderRenderer": {
     "thumbnail": {"sources": [{"url": "https://i.ytimg.com/vi/tilevid0001/mqdefault.jpg", "width": 336}]},
     "thumbnailOverlays": [{"thumbnailOverlayTimeStatusRenderer": {"text": {"simpleText": "LIVE"}}}]
   }},
   "metadata": {"tileMetadataRenderer": {
     "title": {"simpleText": "Tile Video"},
     "lines": [
        {"lineRenderer": {"items": [{"lineItemRenderer": {"text": {"simpleText": "Channel Two"}}}]}},
        {"lineRenderer": {"items": [{"lineItemRenderer": {"text": {"simpleText": "watching now"}}}]}}
     ]
   }}
 }},
 "classic": {"videoRenderer": {
   "videoId": "classicvid1",
   "title": {"runs": [{"text": "Classic "}, {"text": "Video"}]},
   "ownerText": {"simpleText": "Channel Three"},
   "lengthText": {"simpleText": "3:21"},
   "shortViewCountText": {"simpleText": "1M views"},
   "publishedTimeText": {"simpleText": "1 year ago"},
   "thumbnail": {"thumbnails": [{"url": "https://i.ytimg.com/vi/classicvid1/default.jpg", "width": 120}]}
 }},
 "next": {"nextContinuationData": {"continuation": "NEXTCONT0123456789abcdef"}}
}`

// parseFeedResponse handles the 2026 lockupViewModel and the classic renderers alike, skips
// playlists, deduplicates by video id, reads duration badges, and extracts continuation tokens.
func TestParseFeedResponseLockupAndClassic(t *testing.T) {
	ctx := context.Background()
	var root any
	if err := json.Unmarshal([]byte(lockupFeed), &root); err != nil {
		t.Fatal(err)
	}
	items, nextCont := parseFeedResponse(root)
	if len(items) != 3 {
		t.Fatalf("items = %+v, want the 3 videos (playlist skipped)", items)
	}
	byID := map[string]VideoItem{}
	for _, it := range items {
		byID[it.ID] = it
	}
	lockup := byID["lockupvid01"]
	if lockup.Title != "Lockup Video" || lockup.Channel != "Channel One" ||
		lockup.Meta != "12K views · 2 days ago" || lockup.Duration != "12:34" ||
		lockup.ThumbURL != "https://i.ytimg.com/vi/lockupvid01/hqdefault.jpg" {
		t.Errorf("lockup item = %+v", lockup)
	}
	tile := byID["tilevid0001"]
	if tile.Title != "Tile Video" || tile.Channel != "Channel Two" || tile.Meta != "watching now" ||
		tile.Duration != "LIVE" || tile.ThumbURL != "https://i.ytimg.com/vi/tilevid0001/mqdefault.jpg" {
		t.Errorf("tile item = %+v", tile)
	}
	classic := byID["classicvid1"]
	if classic.Title != "Classic Video" || classic.Channel != "Channel Three" ||
		classic.Meta != "1M views · 1 year ago" || classic.Duration != "3:21" {
		t.Errorf("classic item = %+v", classic)
	}
	if _, ok := byID["playlistid1"]; ok {
		t.Error("a playlist lockup must be skipped")
	}
	if nextCont != "NEXTCONT0123456789abcdef" {
		t.Errorf("nextContinuationData token = %q", nextCont)
	}

	// The same video from two renderers is kept once.
	dup := `{"one":{"lockupViewModel":{"contentId":"dupvid00001","metadata":{"lockupMetadataViewModel":{"title":{"content":"Lockup dup"}}}}},` +
		`"two":{"videoRenderer":{"videoId":"dupvid00001","title":{"simpleText":"Classic dup"}}}}`
	if err := json.Unmarshal([]byte(dup), &root); err != nil {
		t.Fatal(err)
	}
	if items, _ := parseFeedResponse(root); len(items) != 1 || items[0].ID != "dupvid00001" {
		t.Errorf("dedup items = %+v, want exactly one dupvid00001", items)
	}

	// A continuationCommand token is found when there is no nextContinuationData.
	cont := `{"c":{"continuationCommand":{"token":"COMMCONT0123456789abcdef"}}}`
	if err := json.Unmarshal([]byte(cont), &root); err != nil {
		t.Fatal(err)
	}
	if _, nextCont := parseFeedResponse(root); nextCont != "COMMCONT0123456789abcdef" {
		t.Errorf("continuationCommand token = %q", nextCont)
	}

	// Signed out: Browse asks for a sign-in without a network round trip.
	f := freshFeature(t)
	page, err := f.Browse(ctx, TabHome, "")
	if err != nil || page == nil || !page.NeedsSignIn || len(page.Items) != 0 {
		t.Fatalf("signed-out Browse = %+v, %v, want NeedsSignIn", page, err)
	}

	// Search works in Guest mode, anonymously.
	var sawAuth bool
	searchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization") != ""
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["query"] != "kittens" {
			t.Errorf("search query = %v, want kittens", body["query"])
		}
		fmt.Fprint(w, `{"items":[{"videoRenderer":{"videoId":"searchvid01",`+
			`"title":{"simpleText":"Search Hit"},"ownerText":{"simpleText":"Channel S"},`+
			`"lengthText":{"simpleText":"0:59"}}}]}`)
	}))
	defer searchSrv.Close()
	oldSearch := searchEndpointURL
	searchEndpointURL = searchSrv.URL
	t.Cleanup(func() { searchEndpointURL = oldSearch })

	page, err = f.Search(ctx, "kittens", "")
	if err != nil || page == nil || page.NeedsSignIn {
		t.Fatalf("guest Search = %+v, %v", page, err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "searchvid01" || page.Items[0].Title != "Search Hit" {
		t.Errorf("guest Search items = %+v", page.Items)
	}
	if sawAuth {
		t.Error("a Guest search must carry no Authorization header")
	}
}

// ActiveAuth is the gate feature/ytcast uses: no credentials while the app is disabled, even with
// a profile active; the cached token and GaiaID once enabled.
func TestActiveAuthGatedByEnabled(t *testing.T) {
	f := freshFeature(t)
	ctx := context.Background()

	prof, err := f.upsertProfile("Alice", "@alice", "", "gaia-alice", "refresh-a", "access-a", 3600)
	if err != nil {
		t.Fatal(err)
	}
	if active, ok := f.ActiveProfile(); !ok || active.ID != prof.ID {
		t.Fatalf("upsert must activate the profile: %+v, %v", active, ok)
	}

	if tok, gaia, ok := f.ActiveAuth(ctx); ok || tok != "" || gaia != "" {
		t.Fatalf("ActiveAuth while disabled = %q, %q, %v, want nothing", tok, gaia, ok)
	}
	if _, _, ok := f.ForceRefreshAuth(ctx); ok {
		t.Fatal("ForceRefreshAuth while disabled must be refused")
	}

	if err := f.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	tok, gaia, ok := f.ActiveAuth(ctx)
	if !ok || tok != "access-a" || gaia != "gaia-alice" {
		t.Fatalf("ActiveAuth while enabled = %q, %q, %v, want the cached token", tok, gaia, ok)
	}
}

// accountsListTVHTML5 is what YouTube's TVHTML5 InnerTube really answers for account/accounts_list
// in 2026: an accountSectionListRenderer whose accountItemSectionRenderer lists a managed child
// persona (told apart only by its personaIdToken) ahead of the core account, and not one item of
// them carries isSelected. Picking the first item, or the one marked selected, signs the device in
// as the child and loses the GaiaID feature/ytcast binds Lounge with.
const accountsListTVHTML5 = `{
 "response": {"accountSectionListRenderer": {"accountItemSectionRenderer": {"contents": [
   {"accountItem": {
      "accountName": {"simpleText": "Lofi Kid"},
      "accountByline": {"simpleText": "@lofikid"},
      "accountPhoto": {"sources": [{"url": "https://avatar/child", "width": 96}]},
      "serviceEndpoint": {"selectActiveIdentityEndpoint": {"supportedTokens": [
         {"personaIdToken": {"personaIdToken": "child-persona-token"}}]}}}},
   {"accountItem": {
      "accountName": {"simpleText": "Alex Rivera"},
      "accountByline": {"simpleText": "@alexrivera"},
      "accountPhoto": {"sources": [{"url": "https://avatar/core", "width": 400}]},
      "serviceEndpoint": {"selectActiveIdentityEndpoint": {"supportedTokens": [
         {"datasyncIdToken": {"datasyncIdToken": "108765432109876543210||"}}]}}}}
 ]}}}}`

// accountMenuFallback is the older account/account_menu shape, answered only when accounts_list
// refuses the request outright.
const accountMenuFallback = `{"header":{"activeAccountHeaderRenderer":{` +
	`"accountName":{"simpleText":"Menu User"},` +
	`"channelHandle":{"simpleText":"@menu"},` +
	`"accountPhoto":{"sources":[{"url":"https://avatar/menu","width":100}]}}},` +
	`"item":{"accountItem":{"isSelected":true,` +
	`"serviceEndpoint":{"selectActiveIdentityEndpoint":{"supportedTokens":[` +
	`{"datasyncIdToken":{"datasyncIdToken":"111111111111111111111||sig"}}]}}}}}`

// accounts_list is TVHTML5's identity endpoint, and it must be read the way YouTube sends it: the
// child persona skipped, the core account's name, handle, avatar and datasyncId taken, and the old
// account_menu asked only when accounts_list refuses. backfillIncompleteProfiles then has to put
// what it learned into ytapp.json and tell the UI and ytcast, or an account signed in before the
// parsing was fixed stays "YouTube user" with no GaiaID forever.
func TestAccountsListParsingAndBackfill(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	var listCalls, menuCalls, tokenCalls int
	listStatus := http.StatusOK
	var lastAuth, lastClientName string
	var lastListBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/account/accounts_list":
			listCalls++
			if listStatus != http.StatusOK {
				w.WriteHeader(listStatus)
				fmt.Fprint(w, `{"error":"badRequest"}`)
				return
			}
			lastAuth = r.Header.Get("Authorization")
			lastClientName = r.Header.Get("X-Youtube-Client-Name")
			lastListBody = nil
			_ = json.NewDecoder(r.Body).Decode(&lastListBody)
			fmt.Fprint(w, accountsListTVHTML5)
		case "/account/account_menu":
			menuCalls++
			fmt.Fprint(w, accountMenuFallback)
		case "/o/oauth2/token":
			tokenCalls++
			fmt.Fprint(w, `{"access_token":"access-backfill","expires_in":3600}`)
		default:
			t.Errorf("unexpected request path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	oldList, oldMenu, oldToken := accountsListURL, accountMenuURL, oauthTokenURL
	accountsListURL = srv.URL + "/account/accounts_list"
	accountMenuURL = srv.URL + "/account/account_menu"
	oauthTokenURL = srv.URL + "/o/oauth2/token"
	t.Cleanup(func() { accountsListURL, accountMenuURL, oauthTokenURL = oldList, oldMenu, oldToken })

	// --- accounts_list, answered the way TVHTML5 answers it ---
	name, handle, avatar, gaia := fetchAccountInfo(ctx, "access-1")
	mu.Lock()
	gotList, gotMenu := listCalls, menuCalls
	gotAuth, gotClientName, gotBody := lastAuth, lastClientName, lastListBody
	mu.Unlock()
	if name != "Alex Rivera" || handle != "@alexrivera" || avatar != "https://avatar/core" || gaia != "108765432109876543210" {
		t.Errorf("fetchAccountInfo = %q, %q, %q, %q; want the core account Alex Rivera, @alexrivera, "+
			"https://avatar/core and 108765432109876543210 (the personaIdToken child skipped)",
			name, handle, avatar, gaia)
	}
	if gotList != 1 {
		t.Errorf("accounts_list calls = %d, want 1", gotList)
	}
	if gotMenu != 0 {
		t.Errorf("account_menu was called %d time(s); a good accounts_list must not fall back", gotMenu)
	}
	if gotAuth != "Bearer access-1" {
		t.Errorf("accounts_list Authorization = %q, want the Bearer token", gotAuth)
	}
	if gotClientName != tvClientNum {
		t.Errorf("accounts_list X-Youtube-Client-Name = %q, want %q", gotClientName, tvClientNum)
	}
	// The TVHTML5 client context and the owner read mask are what YouTube keys the answer on.
	clientCtx, _ := gotBody["context"].(map[string]any)
	client, _ := clientCtx["client"].(map[string]any)
	if client == nil || client["clientName"] != tvClientName {
		t.Errorf("accounts_list context.client = %v, want clientName %q", clientCtx, tvClientName)
	}
	mask, _ := gotBody["accountReadMask"].(map[string]any)
	if owner, _ := mask["returnOwner"].(bool); !owner {
		t.Errorf("accounts_list accountReadMask = %v, want returnOwner true", mask)
	}

	// --- accounts_list refusing (HTTP 400) falls back to account_menu ---
	mu.Lock()
	listStatus, listCalls, menuCalls = http.StatusBadRequest, 0, 0
	mu.Unlock()
	name, handle, avatar, gaia = fetchAccountInfo(ctx, "access-1")
	mu.Lock()
	gotList, gotMenu = listCalls, menuCalls
	mu.Unlock()
	if name != "Menu User" || handle != "@menu" || avatar != "https://avatar/menu" || gaia != "111111111111111111111" {
		t.Errorf("after a 400 from accounts_list, fetchAccountInfo = %q, %q, %q, %q; want the "+
			"account_menu answer Menu User, @menu, https://avatar/menu, 111111111111111111111",
			name, handle, avatar, gaia)
	}
	if gotList != 1 || gotMenu != 1 {
		t.Errorf("after a 400: accounts_list calls = %d, account_menu calls = %d; want 1 and 1", gotList, gotMenu)
	}

	// --- backfillIncompleteProfiles repairs a saved profile and persists it ---
	mu.Lock()
	listStatus = http.StatusOK
	mu.Unlock()

	path := filepath.Join(t.TempDir(), "ytapp.json")
	seed := savedState{
		Enabled: true,
		// Active, so the backfilled GaiaID is the one ytcast binds Lounge with.
		ActiveID: "p-seed",
		Profiles: []Profile{{
			ID: "p-seed", Name: "YouTube user", RefreshToken: "rt-1",
		}},
		// Custom TV OAuth credentials, so accessToken never has to discover a client over the network.
		ClientID:     "cid-test",
		ClientSecret: "csec-test",
	}
	b, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetStateFileForTest(path))

	f := Get()
	// The singleton outlives the test, so a second run of this test would find the first run's
	// cached access token and never refresh: start from no token at all.
	f.mu.Lock()
	delete(f.tokens, "p-seed")
	delete(f.revoked, "p-seed")
	f.mu.Unlock()
	var changes, authChanges atomic.Int32
	f.OnChange(func() { changes.Add(1) })
	f.OnAuthChange(func() { authChanges.Add(1) })

	mu.Lock()
	before := tokenCalls
	mu.Unlock()
	f.backfillIncompleteProfiles(ctx)

	mu.Lock()
	after := tokenCalls
	mu.Unlock()
	if after != before+1 {
		t.Errorf("backfill made %d token call(s), want exactly 1 (the refresh before the lookup)", after-before)
	}

	// The repaired profile is in memory ...
	profiles := f.Profiles()
	if len(profiles) != 1 {
		t.Fatalf("profiles = %+v, want the one seeded", profiles)
	}
	if profiles[0].Name != "Alex Rivera" {
		t.Errorf("backfilled name = %q, want Alex Rivera", profiles[0].Name)
	}
	if profiles[0].Handle != "@alexrivera" || profiles[0].AvatarURL != "https://avatar/core" {
		t.Errorf("backfilled profile = %+v, want handle @alexrivera and avatar https://avatar/core", profiles[0])
	}
	f.mu.Lock()
	savedGaia := f.state.Profiles[0].GaiaID
	f.mu.Unlock()
	if savedGaia != "108765432109876543210" {
		t.Errorf("backfilled GaiaID = %q, want 108765432109876543210", savedGaia)
	}

	// ... and on disk, so the next boot does not have to do it again.
	onDisk := loadState()
	if len(onDisk.Profiles) != 1 || onDisk.Profiles[0].Name != "Alex Rivera" ||
		onDisk.Profiles[0].GaiaID != "108765432109876543210" || onDisk.Profiles[0].RefreshToken != "rt-1" {
		t.Errorf("ytapp.json after backfill = %+v, want Alex Rivera with the GaiaID and the refresh token kept", onDisk.Profiles)
	}

	if changes.Load() == 0 {
		t.Error("backfill did not fire OnChange; the account UI would keep showing \"YouTube user\"")
	}
	if authChanges.Load() == 0 {
		t.Error("backfill did not fire OnAuthChange; ytcast would keep the Lounge bound without a GaiaID")
	}
}

// parseSuggestions must survive YouTube's two autocomplete shapes and never hand the UI a blank,
// a duplicate in another case, or more chips than fit above the keyboard.
func TestSearchSuggestionsParsingAndEndpoint(t *testing.T) {
	// YouTube's JSONP, with a duplicate in another case, a blank and far more than six entries.
	got := parseSuggestions([]byte(`window.google.ac.h(["lofi",[["lofi beats",0,[512]],` +
		`["LOFI BEATS",0],["lofi study",0],["",0],["a",0],["b",0],["c",0],["d",0],["e",0]]])`))
	want := []string{"lofi beats", "lofi study", "a", "b", "c", "d"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseSuggestions(JSONP) = %q, want %q (deduplicated case-insensitively, blanks skipped, capped at 6)", got, want)
	}

	// The plain JSON shape, entries as bare strings.
	got = parseSuggestions([]byte(`["q",["one","two"]]`))
	if !reflect.DeepEqual(got, []string{"one", "two"}) {
		t.Errorf("parseSuggestions(plain JSON) = %q, want [one two]", got)
	}
	// Surrounding whitespace and padding are trimmed away (the JSON escape, not a raw control byte).
	got = parseSuggestions([]byte(`  ["q",[["  padded  ",0],["\ttabbed",0]]]  `))
	if !reflect.DeepEqual(got, []string{"padded", "tabbed"}) {
		t.Errorf("parseSuggestions trims = %q, want [padded tabbed]", got)
	}

	// Malformed, empty and short answers give nothing rather than a panic or a stray chip.
	for _, bad := range [][]byte{
		nil,
		{},
		[]byte(""),
		[]byte("   "),
		[]byte("not json at all"),
		[]byte(`["q"]`),            // no suggestion list at all
		[]byte(`["q","notalist"]`), // the second element is not a list
		[]byte(`[["lofi beats",0]]`),
		[]byte(`[[["lofi beats",0],[["lofi study",0]]]]`),
	} {
		if s := parseSuggestions(bad); len(s) != 0 {
			t.Errorf("parseSuggestions(%q) = %q, want nothing", bad, s)
		}
	}

	// Feature.Suggest reaches the endpoint with the query and parses whatever comes back.
	f := freshFeature(t)
	ctx := context.Background()
	var gotQ, gotClient, gotDS string
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		q := r.URL.Query()
		gotQ, gotClient, gotDS = q.Get("q"), q.Get("client"), q.Get("ds")
		fmt.Fprint(w, `window.google.ac.h(["lofi",[["lofi beats",0],["lofi study",0]]])`)
	}))
	t.Cleanup(srv.Close)
	old := suggestEndpointURL
	suggestEndpointURL = srv.URL
	t.Cleanup(func() { suggestEndpointURL = old })

	sugs, err := f.Suggest(ctx, "lofi")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sugs, []string{"lofi beats", "lofi study"}) {
		t.Errorf("Suggest = %q, want [lofi beats lofi study]", sugs)
	}
	if hits.Load() != 1 {
		t.Fatalf("suggest endpoint hits = %d, want 1", hits.Load())
	}
	if gotQ != "lofi" || gotClient != "youtube" || gotDS != "yt" {
		t.Errorf("suggest query = q:%q client:%q ds:%q, want q:lofi client:youtube ds:yt", gotQ, gotClient, gotDS)
	}

	// An empty query is answered locally, without touching the network.
	if sugs, err := f.Suggest(ctx, "   "); err != nil || len(sugs) != 0 {
		t.Errorf("Suggest(blank) = %q, %v, want nothing", sugs, err)
	}
	if hits.Load() != 1 {
		t.Errorf("suggest endpoint hits = %d after a blank query, want still 1", hits.Load())
	}

	// A refusal is an error, not a silent empty list the UI would read as "no suggestions".
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(bad.Close)
	suggestEndpointURL = bad.URL
	if _, err := f.Suggest(ctx, "lofi"); err == nil {
		t.Error("Suggest against a failing endpoint = nil error, want one")
	}
}

func TestSearchMusicAndShortsLockups(t *testing.T) {
	makeLockup := func(ct, id, title string) map[string]any {
		return map[string]any{
			"lockupViewModel": map[string]any{
				"contentType": ct,
				"contentId":   id,
				"metadata": map[string]any{
					"lockupMetadataViewModel": map[string]any{
						"title": map[string]any{"content": title},
					},
				},
			},
		}
	}
	doc := map[string]any{
		"contents": []any{
			makeLockup("LOCKUP_CONTENT_TYPE_VIDEO", "vid11111111", "Standard Video"),
			makeLockup("LOCKUP_CONTENT_TYPE_MUSIC", "mus22222222", "Colind Song"),
			makeLockup("LOCKUP_CONTENT_TYPE_SHORT", "shr33333333", "Short Clip"),
			makeLockup("LOCKUP_CONTENT_TYPE_LIVESTREAM", "liv44444444", "Live Stream"),
			makeLockup("LOCKUP_CONTENT_TYPE_PODCAST_EPISODE", "pod55555555", "Podcast Ep"),
			makeLockup("LOCKUP_CONTENT_TYPE_PLAYLIST", "PL666666666", "Excluded Playlist"),
			makeLockup("LOCKUP_CONTENT_TYPE_CHANNEL", "ch777777777", "Excluded Channel"),
			makeLockup("LOCKUP_CONTENT_TYPE_ALBUM", "alb88888888", "Excluded Album"),
		},
	}
	items, _ := parseFeedResponse(doc)
	if len(items) != 5 {
		t.Fatalf("got %d playable items (%+v), want 5 (video/music/short/livestream/podcast)", len(items), items)
	}
	wantIDs := []string{"vid11111111", "mus22222222", "shr33333333", "liv44444444", "pod55555555"}
	for i, id := range wantIDs {
		if items[i].ID != id {
			t.Errorf("items[%d].ID = %q, want %q", i, items[i].ID, id)
		}
	}
}

func TestAdBlockFeedAndPlaylistFiltering(t *testing.T) {
	f := freshFeature(t)
	if !f.AdBlockEnabled() {
		t.Fatal("AdBlock must default to enabled")
	}
	if err := f.SetAdBlock(false); err != nil {
		t.Fatalf("SetAdBlock(false): %v", err)
	}
	if f.AdBlockEnabled() || !loadState().AdBlockOff {
		t.Fatal("SetAdBlock(false) did not persist")
	}
	if err := f.SetAdBlock(true); err != nil {
		t.Fatalf("SetAdBlock(true): %v", err)
	}

	doc := map[string]any{
		"contents": []any{
			map[string]any{
				"adSlotRenderer": map[string]any{
					"fulfillmentContent": map[string]any{
						"videoRenderer": map[string]any{
							"videoId": "adslot11111",
							"title":   map[string]any{"simpleText": "Promoted Ad Inside Slot"},
						},
					},
				},
			},
			map[string]any{
				"promotedVideoRenderer": map[string]any{
					"videoRenderer": map[string]any{
						"videoId": "promo222222",
						"title":   map[string]any{"simpleText": "Promoted Video"},
					},
				},
			},
			map[string]any{
				"lockupViewModel": map[string]any{
					"contentType": "LOCKUP_CONTENT_TYPE_VIDEO",
					"contentId":   "spons333333",
					"metadata": map[string]any{
						"lockupMetadataViewModel": map[string]any{
							"title": map[string]any{"content": "Sponsored Lockup"},
						},
					},
					"badges": []any{
						map[string]any{"badgeViewModel": map[string]any{"label": "Sponsored"}},
					},
				},
			},
			map[string]any{
				"videoRenderer": map[string]any{
					"videoId":         "adctx444444",
					"title":           map[string]any{"simpleText": "Ad Context Video"},
					"adBadgeRenderer": map[string]any{},
				},
			},
			map[string]any{
				"videoRenderer": map[string]any{
					"videoId": "clean555555",
					"title":   map[string]any{"simpleText": "Real Organic Video"},
				},
			},
		},
	}

	blocked, _ := parseFeedResponseWithOpts(doc, true)
	if len(blocked) != 1 || blocked[0].ID != "clean555555" {
		t.Fatalf("with AdBlock on got %+v, want only clean555555", blocked)
	}
	unblocked, _ := parseFeedResponseWithOpts(doc, false)
	if len(unblocked) < 4 {
		t.Fatalf("with AdBlock off got %d items, want promoted items unfiltered", len(unblocked))
	}

	plDoc := map[string]any{
		"contents": []any{
			map[string]any{
				"adSlotRenderer": map[string]any{
					"gridPlaylistRenderer": map[string]any{
						"playlistId": "PLad123",
						"title":      map[string]any{"simpleText": "Ad Playlist"},
					},
				},
			},
			map[string]any{
				"gridPlaylistRenderer": map[string]any{
					"playlistId": "PLreal456",
					"title":      map[string]any{"simpleText": "My Favorites"},
				},
			},
		},
	}
	pls := parsePlaylistResponse(plDoc)
	if len(pls) != 1 || pls[0].ID != "PLreal456" {
		t.Fatalf("playlists with AdBlock = %+v, want only PLreal456", pls)
	}
}

func TestPlaylistsParsingAndBrowse(t *testing.T) {
	f := freshFeature(t)
	_ = f.SetEnabled(true)

	// Signed out -> NeedsSignIn without network.
	page, err := f.BrowsePlaylists(context.Background())
	if err != nil || !page.NeedsSignIn {
		t.Fatalf("signed-out BrowsePlaylists = (%+v, %v), want NeedsSignIn", page, err)
	}

	// Sign in a profile with a valid cached token so BrowsePlaylists and BrowsePlaylistVideos hit mock server.
	_, err = f.upsertProfile("Alice", "@alice", "", "gaia123456789012345", "rt-1", "tok-1", 3600)
	if err != nil {
		t.Fatalf("upsertProfile: %v", err)
	}

	var gotBrowseIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			BrowseID string `json:"browseId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotBrowseIDs = append(gotBrowseIDs, body.BrowseID)
		w.Header().Set("Content-Type", "application/json")
		switch body.BrowseID {
		case "FEplaylist_aggregation":
			_, _ = w.Write([]byte(`{"contents":{}}`)) // empty -> falls back to FElibrary
		case "FElibrary":
			_, _ = w.Write([]byte(`{"contents":[
				{"lockupViewModel":{
					"contentType":"LOCKUP_CONTENT_TYPE_PLAYLIST",
					"contentId":"PLlockup1",
					"metadata":{"lockupMetadataViewModel":{"title":{"content":"Chill Mix"}}},
					"contentImage":{"collectionThumbnailViewModel":{"primaryThumbnail":{"thumbnailViewModel":{
						"image":{"sources":[{"url":"https://img/1.jpg","width":320}]},
						"overlays":[{"thumbnailBottomOverlayViewModel":{"badges":[{"thumbnailBadgeViewModel":{"text":"12 videos"}}]}}]
					}}}}
				}},
				{"tileRenderer":{
					"contentType":"TILE_CONTENT_TYPE_PLAYLIST",
					"onSelectCommand":{"browseEndpoint":{"browseId":"VLPLtile2"}},
					"metadata":{"tileMetadataRenderer":{"title":{"simpleText":"Workout"}}}
				}},
				{"gridPlaylistRenderer":{
					"playlistId":"PLclassic3",
					"title":{"simpleText":"Carols"},
					"videoCountShortText":{"simpleText":"8"}
				}}
			]}`))
		case "VLPLlockup1":
			_, _ = w.Write([]byte(`{"contents":[
				{"playlistVideoRenderer":{"videoId":"plvid111111","title":{"simpleText":"Track One"}}}
			]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldBrowse := browseEndpointURL
	browseEndpointURL = srv.URL
	t.Cleanup(func() { browseEndpointURL = oldBrowse })

	plPage, err := f.BrowsePlaylists(context.Background())
	if err != nil {
		t.Fatalf("BrowsePlaylists: %v", err)
	}
	if len(plPage.Items) != 3 {
		t.Fatalf("got %d playlists (%+v), want 3", len(plPage.Items), plPage.Items)
	}
	if plPage.Items[0].ID != "PLlockup1" || plPage.Items[0].Count != "12 videos" {
		t.Errorf("playlist[0] = %+v", plPage.Items[0])
	}
	if plPage.Items[1].ID != "PLtile2" || plPage.Items[2].ID != "PLclassic3" {
		t.Errorf("playlists[1..2] = %+v", plPage.Items[1:])
	}

	vids, err := f.BrowsePlaylistVideos(context.Background(), "PLlockup1", "")
	if err != nil {
		t.Fatalf("BrowsePlaylistVideos: %v", err)
	}
	if len(vids.Items) != 1 || vids.Items[0].ID != "plvid111111" {
		t.Fatalf("playlist videos = %+v", vids.Items)
	}
	wantCalls := []string{"FEplaylist_aggregation", "FElibrary", "VLPLlockup1"}
	if !reflect.DeepEqual(gotBrowseIDs, wantCalls) {
		t.Errorf("browseIds = %v, want %v", gotBrowseIDs, wantCalls)
	}
}

func TestSponsorBlockAndDeArrow(t *testing.T) {
	f := freshFeature(t)
	_ = f.SetEnabled(true)

	const vid = "dQw4w9WgXcQ"
	pref := sha256Prefix4(vid)
	if len(pref) != 4 {
		t.Fatalf("sha256Prefix4 len = %d, want 4", len(pref))
	}

	var sbPaths, daPaths []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if strings.HasPrefix(r.URL.Path, "/sb/") {
			sbPaths = append(sbPaths, r.URL.Path)
		} else if strings.HasPrefix(r.URL.Path, "/da/") {
			daPaths = append(daPaths, r.URL.Path)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sb/" + pref:
			fmt.Fprintf(w, `[
				{"videoID":"other111111","segments":[{"UUID":"u0","category":"sponsor","actionType":"skip","segment":[1,20]}]},
				{"videoID":%q,"segments":[
					{"UUID":"short","category":"sponsor","actionType":"skip","segment":[5.0,5.2]},
					{"UUID":"mute","category":"sponsor","actionType":"mute","segment":[6.0,15.0]},
					{"UUID":"u2","category":"outro","actionType":"skip","segment":[120.0,135.0]},
					{"UUID":"u1","category":"sponsor","actionType":"skip","segment":[10.0,30.0]}
				]}
			]`, vid)
		case "/da/" + pref:
			fmt.Fprintf(w, `{%q:{"titles":[
				{"title":"Original Clickbait","original":true,"votes":99,"locked":false},
				{"title":"Low Vote Title","original":false,"votes":1,"locked":false},
				{"title":"Clean >YouTube >TV Review","original":false,"votes":5,"locked":true}
			]}}`, vid)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldSB, oldDA, oldSeek, oldState, oldPoll := sponsorBlockURL, deArrowURL, sbSeekVideo, sbVideoState, sbPollInterval
	sponsorBlockURL = srv.URL + "/sb"
	deArrowURL = srv.URL + "/da"
	sbPollInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		f.stopSponsorWatch()
		sponsorBlockURL, deArrowURL, sbSeekVideo, sbVideoState, sbPollInterval = oldSB, oldDA, oldSeek, oldState, oldPoll
	})

	// fetchSponsorSegments: hash-prefix only, sorted, skips <500ms & non-skip & other videos.
	segs, err := fetchSponsorSegments(context.Background(), vid)
	if err != nil {
		t.Fatalf("fetchSponsorSegments: %v", err)
	}
	if len(segs) != 2 || segs[0].UUID != "u1" || segs[1].UUID != "u2" {
		t.Fatalf("segs = %+v, want [u1, u2] sorted", segs)
	}
	if strings.Contains(sbPaths[0], vid) {
		t.Fatalf("SponsorBlock path %q leaked full video ID", sbPaths[0])
	}

	// WatchVideoForSponsorBlock skips u1 exactly once and sets SkipNotice.
	var seekCount atomic.Int32
	var seekTo atomic.Int64
	sbVideoState = func() video.State {
		return video.State{ID: 42, Phase: video.Playing, Pos: 15 * time.Second, Dur: 180 * time.Second}
	}
	sbSeekVideo = func(id uint64, to time.Duration) error {
		if id == 42 {
			seekCount.Add(1)
			seekTo.Store(int64(to))
		}
		return nil
	}
	f.WatchVideoForSponsorBlock(vid, 42)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && seekCount.Load() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // verify same segment is not re-skipped on subsequent ticks
	f.stopSponsorWatch()

	if seekCount.Load() != 1 {
		t.Fatalf("seekCount = %d, want 1", seekCount.Load())
	}
	if got := time.Duration(seekTo.Load()); got != 30*time.Second {
		t.Errorf("seek target = %v, want 30s", got)
	}
	if notice := f.SkipNotice(); notice != "Skipped sponsor" {
		t.Errorf("SkipNotice = %q, want %q", notice, "Skipped sponsor")
	}

	// ApplyDeArrow picks locked title, strips `>` markers, caches results, and respects toggle.
	items := []VideoItem{{ID: vid, Title: "SHOCKING CLICKBAIT!!!"}}
	updated, changed := f.ApplyDeArrow(context.Background(), items)
	if !changed || updated[0].Title != "Clean YouTube TV Review" {
		t.Fatalf("ApplyDeArrow = (%+v, %v), want Clean YouTube TV Review", updated, changed)
	}
	if len(daPaths) != 1 || strings.Contains(daPaths[0], vid) {
		t.Fatalf("DeArrow paths = %v, want single 4-char hash prefix", daPaths)
	}
	// Second call hits cache with zero extra network calls.
	_, _ = f.ApplyDeArrow(context.Background(), items)
	if len(daPaths) != 1 {
		t.Errorf("DeArrow cache missed: %d requests", len(daPaths))
	}

	// Toggling off persists and disables both.
	if err := f.SetSponsorBlock(false); err != nil || f.SponsorBlockEnabled() || !loadState().SponsorBlockOff {
		t.Fatalf("SetSponsorBlock(false) failed: err=%v enabled=%v", err, f.SponsorBlockEnabled())
	}
	if err := f.SetDeArrow(false); err != nil || f.DeArrowEnabled() || !loadState().DeArrowOff {
		t.Fatalf("SetDeArrow(false) failed: err=%v enabled=%v", err, f.DeArrowEnabled())
	}
	if _, ch := f.ApplyDeArrow(context.Background(), items); ch {
		t.Error("ApplyDeArrow modified titles while disabled")
	}

	// Transient DeArrow HTTP 500 error must NOT be cached (retry succeeds once server recovers).
	_ = f.SetDeArrow(true)
	const vid2 = "9bZkp7q19f0"
	pref2 := sha256Prefix4(vid2)
	var failFirst atomic.Bool
	failFirst.Store(true)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+pref2 {
			if failFirst.Swap(false) {
				http.Error(w, "busy", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{%q:{"titles":[{"title":"Recovered Clean Title","votes":2}]}}`, vid2)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv2.Close()
	deArrowURL = srv2.URL
	items2 := []VideoItem{{ID: vid2, Title: "Clickbait 2"}}
	if _, ch := f.ApplyDeArrow(context.Background(), items2); ch {
		t.Fatal("first DeArrow call should not modify on HTTP 500")
	}
	up2, ch2 := f.ApplyDeArrow(context.Background(), items2)
	if !ch2 || up2[0].Title != "Recovered Clean Title" {
		t.Fatalf("DeArrow retry after HTTP 500 = (%+v, %v), want Recovered Clean Title (error must not be cached)", up2, ch2)
	}
}
