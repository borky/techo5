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
