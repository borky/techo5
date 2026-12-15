//go:build !dot && !panel

package ytcast

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
