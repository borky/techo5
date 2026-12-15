//go:build !dot && !panel

package ytcast

import (
	"context"
	"errors"
	"fmt"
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
			if r.FormValue("screenIdSecret") != "test+key=" || r.FormValue("enforce_screen_id_secret_validation") != "true" {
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
