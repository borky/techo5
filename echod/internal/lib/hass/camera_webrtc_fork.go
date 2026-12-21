package hass

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// WebRTCICEServer matches an RTCIceServer entry from Home Assistant's camera/webrtc/get_client_config.
// Home Assistant / WebRTC allows "urls" to be either a single string or a JSON array of strings.
type WebRTCICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

func (s *WebRTCICEServer) UnmarshalJSON(b []byte) error {
	var raw struct {
		URLs       json.RawMessage `json:"urls"`
		Username   string          `json:"username"`
		Credential string          `json:"credential"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	s.Username = raw.Username
	s.Credential = raw.Credential
	if len(raw.URLs) == 0 || string(raw.URLs) == "null" {
		s.URLs = nil
		return nil
	}
	var single string
	if err := json.Unmarshal(raw.URLs, &single); err == nil {
		if single != "" {
			s.URLs = []string{single}
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(raw.URLs, &many); err != nil {
		return err
	}
	s.URLs = many
	return nil
}

// WebRTCClientConfig is Home Assistant's response to camera/webrtc/get_client_config.
type WebRTCClientConfig struct {
	ICEServers  []WebRTCICEServer
	DataChannel string
}

// WebRTCCandidateInit matches RTCIceCandidateInit exchanged via camera/webrtc/candidate and
// subscription candidate events.
type WebRTCCandidateInit struct {
	Candidate        string  `json:"candidate"`
	SDPMid           *string `json:"sdpMid,omitempty"`
	SDPMLineIndex    *uint16 `json:"sdpMLineIndex,omitempty"`
	UsernameFragment *string `json:"usernameFragment,omitempty"`
}

// WebRTCEvent is one asynchronous event delivered on a camera/webrtc/offer subscription.
type WebRTCEvent struct {
	Type      string               `json:"type"` // "session", "answer", "candidate", "error"
	SessionID string               `json:"session_id,omitempty"`
	Answer    string               `json:"answer,omitempty"`
	Candidate *WebRTCCandidateInit `json:"candidate,omitempty"`
	Code      string               `json:"code,omitempty"`
	Message   string               `json:"message,omitempty"`
}

const (
	webrtcWSReadLimit      = 256 << 10 // 256 KiB cap per signaling frame (far below browse's 16 MiB)
	webrtcMaxSDPBytes      = 64 << 10
	webrtcMaxCandBytes     = 2 << 10
	webrtcMaxCandMetaBytes = 256
	webrtcWSWriteWait      = 5 * time.Second
	webrtcWSPingEvery      = 25 * time.Second
	webrtcWSPongWait       = 60 * time.Second
	webrtcEventBuf         = 32
	webrtcEventReserve     = 8 // headroom reserved for session/answer/error events over candidate spam
	webrtcUnsubWait        = 200 * time.Millisecond
)

func validWebRTCCandidate(c WebRTCCandidateInit) bool {
	if c.Candidate == "" || len(c.Candidate) > webrtcMaxCandBytes {
		return false
	}
	if c.SDPMid != nil && len(*c.SDPMid) > webrtcMaxCandMetaBytes {
		return false
	}
	if c.UsernameFragment != nil && len(*c.UsernameFragment) > webrtcMaxCandMetaBytes {
		return false
	}
	return true
}

// WebRTCSession owns one dedicated Home Assistant WebSocket connection for a camera WebRTC
// subscription. Keeping it open for the life of the stream ensures HA tears down its server-side
// go2rtc/camera WebRTC session immediately when Close() unsubscribes and closes the socket.
type WebRTCSession struct {
	conn   *websocket.Conn
	entity string

	writeMu     sync.Mutex
	nextID      int
	offerID     int
	readStarted bool
	closed      atomic.Bool

	events   chan WebRTCEvent
	offerRes chan error
	readDone chan struct{}
	pingDone chan struct{}
	stopPing chan struct{}

	startOnce sync.Once
	closeOnce sync.Once
}

// OpenCameraWebRTC dials an authenticated Home Assistant WebSocket, queries
// camera/webrtc/get_client_config for entity, and clears inherited handshake deadlines so the
// session can stay alive for the full camera view.
//
// If the Home Assistant instance or camera entity does not support WebRTC, OpenCameraWebRTC closes
// the socket and returns an error immediately so callers can fall back cleanly to HLS.
func (c *Client) OpenCameraWebRTC(ctx context.Context, entity string) (*WebRTCSession, WebRTCClientConfig, error) {
	s, err := c.wsOpen(ctx)
	if err != nil {
		return nil, WebRTCClientConfig{}, err
	}
	s.conn.SetReadLimit(webrtcWSReadLimit)

	// Interrupt an in-flight get_client_config ReadJSON immediately if the view is canceled.
	stopCancel := context.AfterFunc(ctx, func() {
		_ = s.conn.Close()
	})
	raw, err := s.call(map[string]any{
		"type":      "camera/webrtc/get_client_config",
		"entity_id": entity,
	})
	if !stopCancel() || ctx.Err() != nil {
		_ = s.conn.Close()
		if ctx.Err() != nil {
			return nil, WebRTCClientConfig{}, ctx.Err()
		}
		return nil, WebRTCClientConfig{}, err
	}
	if err != nil {
		_ = s.conn.Close()
		return nil, WebRTCClientConfig{}, err
	}
	var parsed struct {
		Configuration struct {
			ICEServers []WebRTCICEServer `json:"iceServers"`
		} `json:"configuration"`
		DataChannel string `json:"dataChannel"`
	}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			_ = s.conn.Close()
			return nil, WebRTCClientConfig{}, fmt.Errorf("hass: camera webrtc config: %w", err)
		}
	}
	// Clear deadlines inherited from wsOpen/s.call so an established view is never killed at 30 s.
	_ = s.conn.SetReadDeadline(time.Time{})
	_ = s.conn.SetWriteDeadline(time.Time{})
	w := &WebRTCSession{
		conn:     s.conn,
		entity:   entity,
		nextID:   s.next,
		events:   make(chan WebRTCEvent, webrtcEventBuf),
		offerRes: make(chan error, 1),
		readDone: make(chan struct{}),
		pingDone: make(chan struct{}),
		stopPing: make(chan struct{}),
	}
	return w, WebRTCClientConfig{
		ICEServers:  parsed.Configuration.ICEServers,
		DataChannel: parsed.DataChannel,
	}, nil
}

// Events returns the channel of asynchronous WebRTC signaling events ("session", "answer",
// "candidate", "error"). Closed when the signaling WebSocket ends.
func (w *WebRTCSession) Events() <-chan WebRTCEvent { return w.events }

// SendOffer subscribes with camera/webrtc/offer, launches the single dedicated reader/keepalive
// goroutines, and waits for Home Assistant's subscription result ACK (or ctx cancellation).
func (w *WebRTCSession) SendOffer(ctx context.Context, offerSDP string) error {
	var started bool
	w.startOnce.Do(func() { started = true })
	if !started {
		return errors.New("hass: camera webrtc offer already sent")
	}
	if ctx.Err() != nil {
		w.Close()
		return ctx.Err()
	}

	w.writeMu.Lock()
	if w.closed.Load() || ctx.Err() != nil {
		w.writeMu.Unlock()
		w.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("hass: camera webrtc session closed")
	}
	w.nextID++
	id := w.nextID
	w.offerID = id
	dl := time.Now().Add(webrtcWSWriteWait)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = w.conn.SetWriteDeadline(dl)
	err := w.conn.WriteJSON(map[string]any{
		"id":        id,
		"type":      "camera/webrtc/offer",
		"entity_id": w.entity,
		"offer":     offerSDP,
	})
	_ = w.conn.SetWriteDeadline(time.Time{})
	if err != nil {
		w.writeMu.Unlock()
		w.Close()
		return fmt.Errorf("hass: camera webrtc offer write: %w", err)
	}
	w.conn.SetPongHandler(func(string) error {
		_ = w.conn.SetReadDeadline(time.Now().Add(webrtcWSPongWait))
		return nil
	})
	_ = w.conn.SetReadDeadline(time.Now().Add(webrtcWSPongWait))
	w.readStarted = true
	go w.readLoop(id)
	go w.pingLoop()
	w.writeMu.Unlock()

	select {
	case err := <-w.offerRes:
		if err != nil {
			w.Close()
			return err
		}
		return nil
	case <-ctx.Done():
		w.Close()
		return ctx.Err()
	}
}

// SendCandidate trickles one local ICE candidate to Home Assistant without touching the reader
// goroutine (candidate result ACKs are consumed silently by readLoop so events are never lost).
func (w *WebRTCSession) SendCandidate(ctx context.Context, sessionID string, cand WebRTCCandidateInit) error {
	if sessionID == "" || !validWebRTCCandidate(cand) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.closed.Load() {
		return errors.New("hass: camera webrtc session closed")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	w.nextID++
	id := w.nextID
	dl := time.Now().Add(webrtcWSWriteWait)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = w.conn.SetWriteDeadline(dl)
	err := w.conn.WriteJSON(map[string]any{
		"id":         id,
		"type":       "camera/webrtc/candidate",
		"entity_id":  w.entity,
		"session_id": sessionID,
		"candidate":  cand,
	})
	_ = w.conn.SetWriteDeadline(time.Time{})
	if err != nil {
		return fmt.Errorf("hass: camera webrtc candidate write: %w", err)
	}
	return nil
}

// Close unsubscribes best-effort without blocking behind a stuck network write, closes the
// signaling WebSocket (so Home Assistant immediately invokes close_webrtc_session), and joins
// both background reader and keepalive goroutines.
func (w *WebRTCSession) Close() {
	if w == nil {
		return
	}
	w.closeOnce.Do(func() {
		w.closed.Store(true)
		close(w.stopPing)

		// Best-effort unsubscribe only when writeMu is immediately free; if a candidate or ping
		// write is currently blocked on network I/O, close the socket right away to interrupt it.
		var readStarted bool
		if w.writeMu.TryLock() {
			offerID := w.offerID
			readStarted = w.readStarted
			if readStarted && offerID > 0 {
				w.nextID++
				_ = w.conn.SetWriteDeadline(time.Now().Add(webrtcUnsubWait))
				_ = w.conn.WriteJSON(map[string]any{
					"id":           w.nextID,
					"type":         "unsubscribe_events",
					"subscription": offerID,
				})
			}
			_ = w.conn.Close()
			w.writeMu.Unlock()
		} else {
			// Interrupt any blocked WriteJSON immediately, then observe readStarted under writeMu.
			_ = w.conn.Close()
			w.writeMu.Lock()
			readStarted = w.readStarted
			w.writeMu.Unlock()
		}

		if readStarted {
			<-w.readDone
			<-w.pingDone
		} else {
			close(w.events)
		}
	})
}

func (w *WebRTCSession) pingLoop() {
	defer close(w.pingDone)
	t := time.NewTicker(webrtcWSPingEvery)
	defer t.Stop()
	for {
		select {
		case <-w.stopPing:
			return
		case <-w.readDone:
			return
		case <-t.C:
			if w.closed.Load() {
				return
			}
			w.writeMu.Lock()
			if w.closed.Load() {
				w.writeMu.Unlock()
				return
			}
			w.nextID++
			pingID := w.nextID
			_ = w.conn.SetWriteDeadline(time.Now().Add(webrtcWSWriteWait))
			err := w.conn.WriteJSON(map[string]any{"id": pingID, "type": "ping"})
			_ = w.conn.SetWriteDeadline(time.Time{})
			w.writeMu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

func (w *WebRTCSession) readLoop(offerID int) {
	defer close(w.readDone)
	defer close(w.events)
	offerAcked := false
	sendOfferRes := func(err error) {
		if offerAcked {
			return
		}
		offerAcked = true
		w.offerRes <- err
	}
	defer func() {
		sendOfferRes(errors.New("hass: camera webrtc socket closed before offer ack"))
	}()

	for {
		var msg struct {
			ID      int             `json:"id"`
			Type    string          `json:"type"`
			Success bool            `json:"success"`
			Event   json.RawMessage `json:"event"`
			Error   *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := w.conn.ReadJSON(&msg); err != nil {
			return
		}
		_ = w.conn.SetReadDeadline(time.Now().Add(webrtcWSPongWait))

		switch msg.Type {
		case "result":
			if msg.ID == offerID {
				if !msg.Success {
					code := "webrtc_offer_rejected"
					if msg.Error != nil && msg.Error.Code != "" {
						code = msg.Error.Code
					}
					sendOfferRes(&CommandError{Command: "camera/webrtc/offer", Code: code})
					return
				}
				sendOfferRes(nil)
			}
			// Candidate ACKs (msg.ID != offerID) are intentionally ignored here so interleaved
			// events on offerID are never discarded.
		case "event":
			if msg.ID != offerID || len(msg.Event) == 0 {
				continue
			}
			var ev WebRTCEvent
			if err := json.Unmarshal(msg.Event, &ev); err != nil {
				continue
			}
			// Bound SDP and candidate field sizes to keep constrained-device memory strictly capped.
			switch ev.Type {
			case "answer":
				if len(ev.Answer) > webrtcMaxSDPBytes {
					ev = WebRTCEvent{Type: "error", Code: "sdp_too_large"}
				}
			case "candidate":
				if ev.Candidate == nil || !validWebRTCCandidate(*ev.Candidate) {
					continue
				}
				// Reserve queue headroom for session/answer/error so candidate bursts cannot stall
				// or block offer acknowledgment.
				if len(w.events) >= cap(w.events)-webrtcEventReserve {
					continue
				}
				select {
				case w.events <- ev:
				default:
				}
				continue
			}
			select {
			case w.events <- ev:
			case <-w.stopPing:
				return
			}
		}
	}
}
