//go:build !dot && !panel

package ytcast

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestScreenUpgrade(t *testing.T) {
	oldURL, oldState := loungeURL, stateFile
	defer func() { loungeURL, stateFile = oldURL, oldState }()
	stateFile = filepath.Join(t.TempDir(), "cast.json")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pairing/generate_screen_id":
			if r.URL.Query().Get("enable_screen_id_secret_generation") != "true" {
				t.Error("did not request a screen secret")
			}
			if requests.Add(1) == 1 {
				fmt.Fprint(w, `{"screenId":"incomplete"}`)
				return
			}
			fmt.Fprint(w, `{"screenId":"new","screenIdSecret":"test+key="}`)
		case "/pairing/get_lounge_token_batch":
			if r.FormValue("screen_ids") != "new" || r.FormValue("screenIdSecret") != "" {
				t.Error("bad token request")
			}
			fmt.Fprint(w, `{"screens":[{"screenId":"new","loungeToken":"test"}]}`)
		case "/bc/bind", "/pairing/register_pairing_code":
			values := r.URL.Query()
			if r.URL.Path == "/pairing/register_pairing_code" {
				if r.ParseForm() != nil || values.Has("screenIdSecret") {
					t.Error("registration must use POST form")
				}
				values = r.PostForm
			}
			if values.Get("screenIdSecret") != "test+key=" || values.Get("enforce_screen_id_secret_validation") != "true" {
				t.Error("missing authentication")
			}
			fmt.Fprint(w, `[[0,["c","session"]],[1,["S","global"]]]`)
		default:
			t.Error("unexpected request")
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	loungeURL = server.URL
	legacy := saved{On: true, KeepPlaying: true, DeviceID: "device", ScreenID: "legacy"}
	f := &Feature{state: legacy}
	if err := f.saveLocked(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, stage, err := f.open(ctx); err == nil || stage != "screen id" || load() != legacy {
		t.Fatal("incomplete credentials replaced previous screen")
	}
	for range 2 {
		s, stage, err := f.open(ctx)
		if err != nil {
			t.Fatal(stage, failure(err))
		}
		if err := s.register(ctx, "pair"); err != nil {
			t.Fatal(failure(err))
		}
		for _, kind := range []string{"send", "poll"} {
			v := s.params(kind)
			if v.Get("screenIdSecret") != "test+key=" || v.Get("enforce_screen_id_secret_validation") != "true" {
				t.Fatal(kind)
			}
		}
		f.state = load()
	}
	legacy.ScreenID, legacy.ScreenSecret = "new", "test+key="
	if requests.Load() != 2 || f.state != legacy {
		t.Fatal("pair not reused or preferences lost")
	}
	if fi, err := os.Stat(stateFile); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatal("screen file must be private")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestPollRefusalBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		old, oldPoll := loungeClient, pollClient
		defer func() { loungeClient, pollClient = old, oldPoll }()
		start := time.Now()
		var times []time.Duration
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			status, body := 200, `[[0,["c","session"]],[1,["S","global"]]]`
			if strings.Contains(r.URL.Path, "token_batch") {
				body = `{"screens":[{"screenId":"screen","loungeToken":"test"}]}`
			} else if r.Method == "GET" {
				times = append(times, time.Since(start))
				status = 429
				if len(times) == 3 {
					cancel()
				}
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		loungeClient, pollClient = client, client
		f := &Feature{state: saved{On: true, DeviceID: "device", ScreenID: "screen", ScreenSecret: "test"}}
		f.lounge(ctx)
		if len(times) != 3 || times[1] != 2*time.Second || times[2] != 6*time.Second {
			t.Fatal(times)
		}
	})
}

func TestLoungeDoesNotFollowRedirect(t *testing.T) {
	dest := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("redirect followed") }))
	defer dest.Close()
	src := httptest.NewServer(http.RedirectHandler(dest.URL, 307))
	defer src.Close()
	old := loungeURL
	loungeURL = src.URL
	defer func() { loungeURL = old }()
	s := &session{secret: "private"}
	_, pollErr := s.poll(t.Context())
	for _, err := range []error{s.register(t.Context(), "test"), s.bind(t.Context()), pollErr} {
		if failure(err) != "http 307" {
			t.Fatal(failure(err))
		}
	}
}

func TestForgetDuringLaunch(t *testing.T) {
	old := stateFile
	defer func() { stateFile = old }()
	stateFile = filepath.Join(t.TempDir(), "cast.json")
	f := &Feature{state: saved{On: true}, launched: make(chan string, 1)}
	reader, writer := io.Pipe()
	defer reader.Close()
	done := make(chan struct{})
	w := httptest.NewRecorder()
	go func() { defer close(done); f.serve(w, httptest.NewRequest("POST", appPath, reader)) }()
	if _, err := io.WriteString(writer, "pairingCode=old"); err != nil {
		t.Fatal(err)
	}
	if err := f.Forget(); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.restart = false
	f.mu.Unlock()
	writer.Close()
	<-done
	if w.Code != 409 || len(f.launched) != 0 {
		t.Fatal("stale launch accepted")
	}
}

func TestLaunchWakesBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &Feature{state: saved{On: true}, launched: make(chan string, 1), retry: make(chan struct{}, 1)}
		for _, code := range []string{"old", "new"} {
			f.serve(httptest.NewRecorder(), httptest.NewRequest("POST", appPath, strings.NewReader("pairingCode="+code)))
		}
		start := time.Now()
		if !f.waitForRetry(t.Context(), time.Minute, statusErr(503, nil)) || time.Since(start) != 2*time.Second || <-f.launched != "new" {
			t.Fatal("launch did not shorten backoff or preserve latest code")
		}
		for _, code := range []int{401, 403, 429} {
			start = time.Now()
			select {
			case f.retry <- struct{}{}:
			default:
			}
			if !f.waitForRetry(t.Context(), time.Minute, statusErr(code, nil)) || time.Since(start) != time.Minute {
				t.Fatal("refusal retried too early")
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if f.waitForRetry(ctx, time.Minute, context.Canceled) {
			t.Fatal("ignored cancellation")
		}
	})
}

func TestLoungeFailurePrivacy(t *testing.T) {
	err := statusErr(403, []byte("Invalid or missing screen id secret: private"))
	if failure(fmt.Errorf("private: %w", err)) != "http 403: screen credentials rejected" || !errors.Is(statusErr(401, nil), errToken) || !errors.Is(statusErr(410, nil), errGone) {
		t.Fatal("unexpected failure mapping")
	}
}

// The DIAL status carries the screen id in additionalData when the screen has one, offers the run
// link only while the app is up, and a launch answers 201 the first time and 200 once it is up.
func TestDIALStatusXMLAndRelaunchStatus(t *testing.T) {
	old := stateFile
	defer func() { stateFile = old }()
	stateFile = filepath.Join(t.TempDir(), "cast.json")

	f := &Feature{
		state:    saved{On: true, DeviceID: "device", ScreenID: "screen123"},
		launched: make(chan string, 1),
		retry:    make(chan struct{}, 1),
	}
	get := func() string {
		w := httptest.NewRecorder()
		f.serve(w, httptest.NewRequest(http.MethodGet, appPath, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", appPath, w.Code)
		}
		return w.Body.String()
	}
	post := func() int {
		w := httptest.NewRecorder()
		f.serve(w, httptest.NewRequest(http.MethodPost, appPath, strings.NewReader("pairingCode=test")))
		return w.Code
	}

	body := get()
	if !strings.Contains(body, "<state>stopped</state>") {
		t.Errorf("stopped state not reported: %s", body)
	}
	if strings.Contains(body, `<link rel="run" href="run"/>`) {
		t.Errorf("run link offered while stopped: %s", body)
	}
	if !strings.Contains(body, "<additionalData>") || !strings.Contains(body, "<screenId>screen123</screenId>") {
		t.Errorf("screen id not carried in additionalData: %s", body)
	}

	f.state.ScreenID = ""
	if body := get(); strings.Contains(body, "<additionalData>") || strings.Contains(body, "<screenId>") {
		t.Errorf("screen id carried when there is none: %s", body)
	}
	f.state.ScreenID = "screen123"

	if code := post(); code != http.StatusCreated {
		t.Fatalf("first launch answered %d, want 201", code)
	}
	body = get()
	if !strings.Contains(body, "<state>running</state>") || !strings.Contains(body, `<link rel="run" href="run"/>`) {
		t.Errorf("running state not reported: %s", body)
	}
	if code := post(); code != http.StatusOK {
		t.Fatalf("launch while running answered %d, want 200", code)
	}
}

// A video both the authenticated TVHTML5 client and the anonymous clients can play: a muxed
// progressive H.264/AAC MP4.
const muxedResolveAnswer = `{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Auth video","lengthSeconds":"42"},` +
	`"streamingData":{"formats":[{"url":"https://example.invalid/muxed.mp4",` +
	`"mimeType":"video/mp4; codecs=\"avc1.42001E, mp4a.40.2\"","height":360,"fps":30,"bitrate":800000}]}}`

// fakeAuth is feature/ytapp's AuthProvider for the tests: fixed credentials feature/ytcast
// attaches to Lounge and to the stream resolver.
type fakeAuth struct {
	token, gaia string
	ok          bool
}

func (a *fakeAuth) ActiveAuth(context.Context) (string, string, bool) { return a.token, a.gaia, a.ok }

func (a *fakeAuth) ForceRefreshAuth(context.Context) (string, string, bool) {
	return a.token, a.gaia, a.ok
}

func (a *fakeAuth) OnAuthChange(fn func()) {}

// With an account signed in, the Lounge requests carry the Bearer token and the GaiaID, and the
// stream resolver tries the authenticated TVHTML5 client first, falling back to the anonymous
// clients when YouTube refuses it.
func TestAuthenticatedLoungeAndResolve(t *testing.T) {
	t.Cleanup(func() { RegisterAuth(nil) })

	// --- Lounge: open, bind and register all carry the credentials.
	oldState := stateFile
	stateFile = filepath.Join(t.TempDir(), "cast.json")
	t.Cleanup(func() { stateFile = oldState })

	RegisterAuth(&fakeAuth{token: "lounge-tok", gaia: "gaia-1", ok: true})

	oldLounge := loungeURL
	loungeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer lounge-tok" {
			t.Errorf("%s: Authorization = %q, want the Bearer token", r.URL.Path, got)
		}
		switch r.URL.Path {
		case "/pairing/get_lounge_token_batch":
			fmt.Fprint(w, `{"screens":[{"screenId":"screen","loungeToken":"ltok"}]}`)
		case "/bc/bind":
			if got := r.URL.Query().Get("obfuscatedGaiaId"); got != "gaia-1" {
				t.Errorf("bind obfuscatedGaiaId = %q, want gaia-1", got)
			}
			fmt.Fprint(w, `[[0,["c","session"]],[1,["S","global"]]]`)
		case "/pairing/register_pairing_code":
			fmt.Fprint(w, `{}`)
		default:
			t.Errorf("unexpected request path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer loungeSrv.Close()
	loungeURL = loungeSrv.URL
	t.Cleanup(func() { loungeURL = oldLounge })

	f := &Feature{state: saved{On: true, DeviceID: "device", ScreenID: "screen", ScreenSecret: "secret"}}
	s, stage, err := f.open(t.Context())
	if err != nil {
		t.Fatal(stage, failure(err))
	}
	if !s.signedIn || s.gaia != "gaia-1" || s.token != "ltok" {
		t.Fatalf("session signedIn = %v, gaia = %q, token = %q", s.signedIn, s.gaia, s.token)
	}
	if err := s.register(t.Context(), "pair"); err != nil {
		t.Fatal(failure(err))
	}
	if v := s.params("bind"); v.Get("obfuscatedGaiaId") != "gaia-1" {
		t.Fatalf("params obfuscatedGaiaId = %q, want gaia-1", v.Get("obfuscatedGaiaId"))
	}

	// --- Resolve: the authenticated TVHTML5 client (client number 7) goes first.
	oldPlayer := playerURL
	var mu sync.Mutex
	var clientsSeen, authSeen []string
	unplayableTV := new(atomic.Bool)
	resolveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, authz := r.Header.Get("X-Youtube-Client-Name"), r.Header.Get("Authorization")
		mu.Lock()
		clientsSeen = append(clientsSeen, name)
		authSeen = append(authSeen, authz)
		mu.Unlock()
		switch name {
		case "7": // TVHTML5: only ever tried with the account's Bearer token.
			if authz != "Bearer yt-token" {
				t.Errorf("TVHTML5 Authorization = %q, want the Bearer token", authz)
			}
			if unplayableTV.Load() {
				fmt.Fprint(w, `{"playabilityStatus":{"status":"UNPLAYABLE","reason":"no"}}`)
				return
			}
			fmt.Fprint(w, muxedResolveAnswer)
		case "92": // IOS_PRODUCER: anonymous.
			if authz != "" {
				t.Errorf("anonymous IOS_PRODUCER carried Authorization %q", authz)
			}
			fmt.Fprint(w, muxedResolveAnswer)
		default:
			t.Errorf("unexpected client %q asked", name)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer resolveSrv.Close()
	playerURL = resolveSrv.URL
	t.Cleanup(func() { playerURL = oldPlayer })

	RegisterAuth(&fakeAuth{token: "yt-token", gaia: "gaia-2", ok: true})
	st, err := resolve(t.Context(), "abcdefghijk")
	if err != nil {
		t.Fatal(err)
	}
	if st.url != "https://example.invalid/muxed.mp4" || st.title != "Auth video" || st.dur != 42*time.Second {
		t.Fatalf("resolve = %+v", st)
	}
	mu.Lock()
	if len(clientsSeen) != 1 || clientsSeen[0] != "7" || len(authSeen) != 1 || authSeen[0] != "Bearer yt-token" {
		t.Fatalf("authenticated resolve tried clients %v with %v, want TVHTML5 alone, authenticated", clientsSeen, authSeen)
	}
	mu.Unlock()

	// UNPLAYABLE on TVHTML5 hands over to the anonymous IOS_PRODUCER.
	unplayableTV.Store(true)
	mu.Lock()
	clientsSeen, authSeen = nil, nil
	mu.Unlock()
	st, err = resolve(t.Context(), "abcdefghijk")
	if err != nil {
		t.Fatal(err)
	}
	if st.url != "https://example.invalid/muxed.mp4" {
		t.Fatalf("fallback resolve = %+v", st)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(clientsSeen, []string{"7", "92"}) {
		t.Fatalf("fallback resolve clients = %v, want TVHTML5 then IOS_PRODUCER", clientsSeen)
	}
	if authSeen[0] != "Bearer yt-token" || authSeen[1] != "" {
		t.Fatalf("fallback resolve auth = %v, want the first authenticated and the second anonymous", authSeen)
	}
}

// A loungeStatus listing phones sends the connect state once; the remoteConnected that follows it
// does not repeat that burst, and one listing no phones stops the video without one.
func TestLoungeStatusDeduplicatesConnectAndSkipsZero(t *testing.T) {
	screen := &testScreen{}
	f, s := telling(t, screen)

	s.handle(message{name: "loungeStatus", args: []json.RawMessage{json.RawMessage(`{"devices":"[{\"type\":\"REMOTE_CONTROL\"}]"}`)}})
	out := told(s)
	var names []string
	for _, m := range out {
		names = append(names, m.name)
	}
	want := []string{"onAutoplayModeChanged", "onPlaylistModeChanged", "onHasPreviousNextChanged", "nowPlaying", "onVolumeChanged"}
	if !slices.Equal(names, want) {
		t.Fatalf("connect burst = %v, want %v", names, want)
	}
	if out[0].fields["autoplayMode"] != "UNSUPPORTED" || out[1].fields["shuffleEnabled"] != "false" || out[1].fields["loopEnabled"] != "false" {
		t.Errorf("connect fields wrong: %v %v", out[0].fields, out[1].fields)
	}

	// The remoteConnected arriving right after the status must not tell the phones again.
	s.handle(message{name: "remoteConnected"})
	if out := told(s); len(out) != 0 {
		t.Fatalf("connect burst repeated after remoteConnected: %v", out)
	}

	// A video is up; the last phone leaves: playback stops, and no connect burst goes out.
	start(f, "only")
	told(s)
	s.handle(message{name: "loungeStatus", args: []json.RawMessage{json.RawMessage(`{"devices":"[{\"type\":\"LOUNGE_SCREEN\"}]"}`)}})
	out = told(s)
	if len(out) != 1 || out[0].name != "nowPlaying" || len(out[0].fields) != 0 {
		t.Fatalf("with no phones left, told %v", out)
	}
	if f.pb.id != "" || screen.state.Active() {
		t.Fatalf("video still up: %q, screen %+v", f.pb.id, screen.state)
	}
}

// Opus protocol fixes: messages carried in the initial bind() response (such as getDiscoveryDeviceId
// and loungeStatus) are dispatched once run() starts, getDiscoveryDeviceId answers with
// setDiscoveryDeviceId, and inspectLoungeDevices extracts only privacy-safe status values.
func TestBindMessagesAndDiscoveryDeviceId(t *testing.T) {
	screen := &testScreen{}
	f, s := telling(t, screen)
	s.device = "dev-uuid-123"

	s.handle(message{name: "getDiscoveryDeviceId"})
	out := told(s)
	if len(out) != 1 || out[0].name != "setDiscoveryDeviceId" || out[0].fields["discoveryDeviceId"] != "dev-uuid-123" {
		t.Fatalf("getDiscoveryDeviceId reply = %+v, want setDiscoveryDeviceId=dev-uuid-123", out)
	}

	// inspectLoungeDevices returns sanitized statuses and never echoes raw unknown strings.
	raw := `[{"type":"REMOTE_CONTROL","name":"PrivatePhone","receiverIdentityMatchStatus":"MATCHES_RECEIVER","connectionEventDetails":"{\"ui\":false}"},{"type":"REMOTE_CONTROL","deviceInfo":"{\"receiverIdentityMatchStatus\":\"SECRET_RAW\"}","connectionEventDetails":"{\"ui\":\"weird\"}"}]`
	n, match, ui := inspectLoungeDevices(raw)
	if n != 2 {
		t.Errorf("remotes = %d, want 2", n)
	}
	if match != "MATCHES_RECEIVER,other" {
		t.Errorf("match = %q, want MATCHES_RECEIVER,other", match)
	}
	if ui != "false" {
		t.Errorf("ui = %q, want false", ui)
	}
	if sanitizeConnUI(`{"ui":true}`) != "true" || sanitizeConnUI(`{"ui":"unexpected"}`) != "other" {
		t.Errorf("sanitizeConnUI unexpected results")
	}
	if sanitizeMatchStatus("IS_RECEIVER") != "IS_RECEIVER" || sanitizeUIValue("true") != "true" || sanitizeUIValue("false") != "false" || sanitizeUIValue("secret") != "other" {
		t.Errorf("sanitizeMatchStatus / sanitizeUIValue unexpected results")
	}

	// Non-string diagnostic fields (JSON objects or booleans) must not fail remote counting.
	rawObj := `[{"type":"LOUNGE_SCREEN","deviceInfo":{"receiverIdentityMatchStatus":"IS_RECEIVER"}},{"type":"REMOTE_CONTROL","receiverIdentityMatchStatus":true,"connectionEventDetails":{"ui":false}}]`
	n, match, ui = inspectLoungeDevices(rawObj)
	if n != 1 || match != "IS_RECEIVER" || ui != "false" {
		t.Errorf("object-typed diagnostic fields: got (%d, %q, %q), want (1, IS_RECEIVER, false)", n, match, ui)
	}
	_ = f
}
