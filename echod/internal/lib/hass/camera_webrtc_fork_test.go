package hass

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestOpenCameraWebRTCUnsupportedCommand(t *testing.T) {
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteJSON(map[string]string{"type": "auth_required"})
		var auth map[string]any
		if c.ReadJSON(&auth) != nil {
			return
		}
		_ = c.WriteJSON(map[string]string{"type": "auth_ok"})
		var cmd map[string]any
		if c.ReadJSON(&cmd) != nil {
			return
		}
		_ = c.WriteJSON(map[string]any{
			"id":      cmd["id"],
			"type":    "result",
			"success": false,
			"error":   map[string]string{"code": "unknown_command", "message": "Unknown command."},
		})
	}))
	defer srv.Close()

	c := &Client{acc: access{URL: srv.URL, Token: "test-token"}}
	sess, _, err := c.OpenCameraWebRTC(context.Background(), "camera.front")
	if err == nil {
		sess.Close()
		t.Fatal("expected error for unsupported camera/webrtc/get_client_config")
	}
}

func TestOpenCameraWebRTCClientConfigSignalingAndClose(t *testing.T) {
	up := websocket.Upgrader{}
	var (
		mu          sync.Mutex
		gotOffer    bool
		gotCand     bool
		unsubSubID  float64
		offerSubID  float64
		unsubSignal = make(chan struct{}, 1)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteJSON(map[string]string{"type": "auth_required"})
		var auth map[string]any
		if c.ReadJSON(&auth) != nil {
			return
		}
		_ = c.WriteJSON(map[string]string{"type": "auth_ok"})

		for {
			var cmd map[string]any
			if c.ReadJSON(&cmd) != nil {
				return
			}
			id := cmd["id"]
			switch cmd["type"] {
			case "camera/webrtc/get_client_config":
				_ = c.WriteJSON(map[string]any{
					"id":      id,
					"type":    "result",
					"success": true,
					"result": map[string]any{
						"configuration": map[string]any{
							"iceServers": []map[string]any{
								{"urls": "stun:192.168.1.10:3478"},
								{"urls": []string{"turn:192.168.1.10:3478?transport=udp", "turns:192.168.1.10:5349"}, "username": "u", "credential": "p"},
							},
						},
						"dataChannel": "ha-data",
					},
				})
			case "camera/webrtc/offer":
				mu.Lock()
				gotOffer = true
				if f, ok := id.(float64); ok {
					offerSubID = f
				}
				mu.Unlock()
				_ = c.WriteJSON(map[string]any{"id": id, "type": "result", "success": true, "result": nil})
				_ = c.WriteJSON(map[string]any{
					"id":    id,
					"type":  "event",
					"event": map[string]any{"type": "session", "session_id": "sess-42"},
				})
				_ = c.WriteJSON(map[string]any{
					"id":   id,
					"type": "event",
					"event": map[string]any{
						"type":      "candidate",
						"candidate": map[string]any{"candidate": "candidate:1 1 UDP 1 192.168.1.20 50000 typ host"},
					},
				})
				_ = c.WriteJSON(map[string]any{
					"id":    id,
					"type":  "event",
					"event": map[string]any{"type": "answer", "answer": "v=0\r\ns=-\r\n"},
				})
			case "camera/webrtc/candidate":
				mu.Lock()
				gotCand = cmd["session_id"] == "sess-42"
				mu.Unlock()
				_ = c.WriteJSON(map[string]any{"id": id, "type": "result", "success": true, "result": nil})
				mu.Lock()
				oid := offerSubID
				mu.Unlock()
				_ = c.WriteJSON(map[string]any{
					"id":    oid,
					"type":  "event",
					"event": map[string]any{"type": "error", "code": "stream_ended", "message": "ended"},
				})
			case "unsubscribe_events":
				mu.Lock()
				if f, ok := cmd["subscription"].(float64); ok {
					unsubSubID = f
				}
				mu.Unlock()
				select {
				case unsubSignal <- struct{}{}:
				default:
				}
			}
		}
	}))
	defer srv.Close()

	c := &Client{acc: access{URL: srv.URL, Token: "test-token"}}
	sess, cfg, err := c.OpenCameraWebRTC(context.Background(), "camera.front")
	if err != nil {
		t.Fatalf("OpenCameraWebRTC failed: %v", err)
	}
	if cfg.DataChannel != "ha-data" {
		t.Fatalf("DataChannel = %q, want ha-data", cfg.DataChannel)
	}
	if len(cfg.ICEServers) != 2 || len(cfg.ICEServers[0].URLs) != 1 || len(cfg.ICEServers[1].URLs) != 2 {
		t.Fatalf("unexpected ICE servers parsed: %+v", cfg.ICEServers)
	}

	if err := sess.SendOffer(context.Background(), "v=0\r\n"); err != nil {
		sess.Close()
		t.Fatalf("SendOffer failed: %v", err)
	}

	readEvent := func(wantType string) WebRTCEvent {
		t.Helper()
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatalf("Events closed early while waiting for %q", wantType)
			}
			if ev.Type != wantType {
				t.Fatalf("event type = %q, want %q (%+v)", ev.Type, wantType, ev)
			}
			return ev
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %q event", wantType)
			return WebRTCEvent{}
		}
	}

	evSess := readEvent("session")
	if evSess.SessionID != "sess-42" {
		t.Fatalf("session_id = %q, want sess-42", evSess.SessionID)
	}
	evCand := readEvent("candidate")
	if evCand.Candidate == nil || evCand.Candidate.Candidate == "" {
		t.Fatalf("empty remote candidate event: %+v", evCand)
	}
	evAns := readEvent("answer")
	if evAns.Answer != "v=0\r\ns=-\r\n" {
		t.Fatalf("unexpected answer: %q", evAns.Answer)
	}

	if err := sess.SendCandidate(context.Background(), evSess.SessionID, WebRTCCandidateInit{
		Candidate: "candidate:2 1 UDP 1 192.168.1.30 50001 typ host",
	}); err != nil {
		t.Fatalf("SendCandidate failed: %v", err)
	}
	evErr := readEvent("error")
	if evErr.Code != "stream_ended" {
		t.Fatalf("error code = %q, want stream_ended", evErr.Code)
	}

	sess.Close()
	sess.Close()

	select {
	case _, ok := <-sess.Events():
		if ok {
			t.Fatal("expected Events channel closed after Close()")
		}
	case <-time.After(time.Second):
		t.Fatal("Events channel did not close after Close()")
	}

	select {
	case <-unsubSignal:
	case <-time.After(time.Second):
		t.Fatal("Close() did not send unsubscribe_events")
	}

	mu.Lock()
	defer mu.Unlock()
	if !gotOffer || !gotCand {
		t.Fatalf("server missing offer=%v cand=%v", gotOffer, gotCand)
	}
	if unsubSubID != offerSubID || offerSubID == 0 {
		t.Fatalf("unsubscribe subscription = %v, want offer subscription %v", unsubSubID, offerSubID)
	}
}

func TestWebRTCSessionOfferRejectedAndCloseWithoutOffer(t *testing.T) {
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteJSON(map[string]string{"type": "auth_required"})
		var auth map[string]any
		if c.ReadJSON(&auth) != nil {
			return
		}
		_ = c.WriteJSON(map[string]string{"type": "auth_ok"})
		for {
			var cmd map[string]any
			if c.ReadJSON(&cmd) != nil {
				return
			}
			switch cmd["type"] {
			case "camera/webrtc/get_client_config":
				_ = c.WriteJSON(map[string]any{"id": cmd["id"], "type": "result", "success": true, "result": map[string]any{}})
			case "camera/webrtc/offer":
				_ = c.WriteJSON(map[string]any{
					"id":      cmd["id"],
					"type":    "result",
					"success": false,
					"error":   map[string]string{"code": "webrtc_not_supported", "message": "not supported"},
				})
			}
		}
	}))
	defer srv.Close()

	c := &Client{acc: access{URL: srv.URL, Token: "test-token"}}

	s1, _, err := c.OpenCameraWebRTC(context.Background(), "camera.a")
	if err != nil {
		t.Fatalf("OpenCameraWebRTC s1 failed: %v", err)
	}
	done := make(chan struct{})
	go func() {
		s1.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() deadlocked when SendOffer was never called")
	}

	s2, _, err := c.OpenCameraWebRTC(context.Background(), "camera.b")
	if err != nil {
		t.Fatalf("OpenCameraWebRTC s2 failed: %v", err)
	}
	if err := s2.SendOffer(context.Background(), "v=0\r\n"); err == nil {
		t.Fatal("expected error on rejected offer")
	}
	s2.Close()
}

func TestOpenCameraWebRTCCancelInterruptsConfigReadAndEventHeadroom(t *testing.T) {
	up := websocket.Upgrader{}
	configReceived := make(chan struct{}, 1)
	releaseServer := make(chan struct{})
	defer close(releaseServer)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteJSON(map[string]string{"type": "auth_required"})
		var auth map[string]any
		if c.ReadJSON(&auth) != nil {
			return
		}
		_ = c.WriteJSON(map[string]string{"type": "auth_ok"})
		var cmd map[string]any
		if c.ReadJSON(&cmd) != nil {
			return
		}
		if cmd["entity_id"] == "camera.hang" {
			select {
			case configReceived <- struct{}{}:
			default:
			}
			// Never reply until client cancels and closes the socket.
			<-releaseServer
			return
		}
		// Flood candidate events BEFORE sending answer and result ACK to verify reserved headroom.
		_ = c.WriteJSON(map[string]any{"id": cmd["id"], "type": "result", "success": true, "result": map[string]any{}})
		if c.ReadJSON(&cmd) != nil {
			return
		}
		oid := cmd["id"]
		for i := 0; i < webrtcEventBuf*2; i++ {
			_ = c.WriteJSON(map[string]any{
				"id":   oid,
				"type": "event",
				"event": map[string]any{
					"type":      "candidate",
					"candidate": map[string]any{"candidate": "candidate:1 1 UDP 1 192.168.1.20 50000 typ host"},
				},
			})
		}
		_ = c.WriteJSON(map[string]any{
			"id":    oid,
			"type":  "event",
			"event": map[string]any{"type": "answer", "answer": strings.Repeat("a", webrtcMaxSDPBytes+10)},
		})
		_ = c.WriteJSON(map[string]any{"id": oid, "type": "result", "success": true, "result": nil})
		<-releaseServer
	}))
	defer srv.Close()

	c := &Client{acc: access{URL: srv.URL, Token: "test-token"}}

	// 1. Canceling ctx during a hung get_client_config must return promptly without waiting 30 s.
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, _, err := c.OpenCameraWebRTC(ctx, "camera.hang")
		errCh <- err
	}()
	select {
	case <-configReceived:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("server never received get_client_config")
	}
	cancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected error after canceling hung get_client_config")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OpenCameraWebRTC did not unblock promptly on context cancellation")
	}

	// 2. Candidate flood must not block SendOffer's result ACK, and oversized answer converts to error.
	sess, _, err := c.OpenCameraWebRTC(context.Background(), "camera.flood")
	if err != nil {
		t.Fatalf("OpenCameraWebRTC flood: %v", err)
	}
	defer sess.Close()
	if err := sess.SendOffer(context.Background(), "v=0\r\n"); err != nil {
		t.Fatalf("SendOffer blocked or failed under candidate flood: %v", err)
	}
	sawOversizedErr := false
	deadline := time.After(2 * time.Second)
	for !sawOversizedErr {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatal("Events closed before oversized answer error")
			}
			if ev.Type == "error" && ev.Code == "sdp_too_large" {
				sawOversizedErr = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for sdp_too_large event under candidate flood")
		}
	}

	// 3. Canceling ctx during a hung WebSocket authentication read (before auth_required) must unblock promptly.
	authUp := websocket.Upgrader{}
	authConnected := make(chan struct{}, 1)
	authRelease := make(chan struct{})
	defer close(authRelease)
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := authUp.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		select {
		case authConnected <- struct{}{}:
		default:
		}
		<-authRelease
	}))
	defer authSrv.Close()

	cAuth := &Client{acc: access{URL: authSrv.URL, Token: "test-token"}}
	authCtx, authCancel := context.WithCancel(context.Background())
	authErrCh := make(chan error, 1)
	go func() {
		_, _, err := cAuth.OpenCameraWebRTC(authCtx, "camera.auth_hang")
		authErrCh <- err
	}()
	select {
	case <-authConnected:
	case <-time.After(2 * time.Second):
		authCancel()
		t.Fatal("auth hang server never received upgrade")
	}
	authCancel()
	select {
	case err := <-authErrCh:
		if err == nil {
			t.Fatal("expected error after canceling hung auth read")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OpenCameraWebRTC did not unblock promptly when canceled during auth")
	}

	// 4. Oversized candidate metadata (SDPMid / UsernameFragment) must be rejected by validWebRTCCandidate.
	bigMid := strings.Repeat("x", webrtcMaxCandMetaBytes+1)
	if validWebRTCCandidate(WebRTCCandidateInit{Candidate: "candidate:1", SDPMid: &bigMid}) {
		t.Fatal("validWebRTCCandidate accepted oversized SDPMid")
	}
	if validWebRTCCandidate(WebRTCCandidateInit{Candidate: "candidate:1", UsernameFragment: &bigMid}) {
		t.Fatal("validWebRTCCandidate accepted oversized UsernameFragment")
	}
}
