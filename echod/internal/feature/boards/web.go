//go:build !dot

package boards

import (
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/web"
	"github.com/HuskerMinion/techo5/echod/internal/lib/locale"
)

//go:embed web_spa.html
var webSPAHTML []byte

const (
	webPrefix        = "/dashboards"
	webMaxBody       = 2 << 20 // 2 MiB (supports importing dashboard bundles)
	webMaxSockets    = 8
	webMaxInFlight   = 8
	webOutQueueDepth = 32
)

var (
	webSetupOpenMu sync.RWMutex
	webSetupOpen   = func() bool { return false }
	webSetupTouch  = func() {}
	webOpenSockets atomic.Int32
)

// BindWebAuth wires the setup-page availability check so /dashboards/ opens and closes in lockstep
// with the device's press-to-open setup session on :8181.
func BindWebAuth(open func() bool) {
	webSetupOpenMu.Lock()
	if open != nil {
		webSetupOpen = open
	}
	webSetupOpenMu.Unlock()
}

// BindWebActivity wires the setup-page idle-timer extender so active editing in /dashboards/
// keeps the 7-minute idle window alive without extending it on background pings or screen polls.
func BindWebActivity(touch func()) {
	webSetupOpenMu.Lock()
	if touch != nil {
		webSetupTouch = touch
	}
	webSetupOpenMu.Unlock()
}

func isWebOpen() bool {
	webSetupOpenMu.RLock()
	fn := webSetupOpen
	webSetupOpenMu.RUnlock()
	return fn()
}

func touchWebActivity() {
	webSetupOpenMu.RLock()
	fn := webSetupTouch
	webSetupOpenMu.RUnlock()
	fn()
}

func isInteractiveWebCmd(name string, params map[string]any) bool {
	switch name {
	case "dashboardCreate", "dashboardEdit", "dashboardPut", "dashboardSetting",
		"dashboardRename", "dashboardDuplicate", "dashboardDelete",
		"dashboardImport", "dashboardFromTemplate", "dashboardSetDefault",
		"dashboardExport", "dashboardSoundPref", "dashboardDirectTest",
		"openNativeDashboard", "editNativeDashboard", "closeDashboard":
		return true
	case "dashboardPreview", "dashboardGet", "dashboardSettings":
		if p, _ := params["passive"].(bool); p {
			return false
		}
		return true
	default:
		return false
	}
}

func init() {
	f := Get()
	web.Handle(webPrefix, "Dashboards", isWebOpen, f.serveWeb)
	web.Handle(webPrefix+"/", "", isWebOpen, f.serveWeb)
	web.Closed(webPrefix, f.serveWebClosed)
	web.Closed(webPrefix+"/", f.serveWebClosed)
}

func (f *Feature) serveWebClosed(w http.ResponseWriter, r *http.Request) {
	web.EndRead(w)
	if strings.HasPrefix(r.URL.Path, webPrefix+"/api/") {
		writeJSONErr(w, http.StatusUnauthorized, "session expired — re-open Setup on the device")
		return
	}
	http.Redirect(w, r, "/setup", http.StatusSeeOther)
}

func (f *Feature) serveWeb(w http.ResponseWriter, r *http.Request) {
	if !web.LetIn(r) {
		web.EndRead(w)
		if strings.HasPrefix(r.URL.Path, webPrefix+"/api/") {
			writeJSONErr(w, http.StatusUnauthorized, "session expired; authorize on the device")
			return
		}
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}

	sub := strings.TrimPrefix(r.URL.Path, webPrefix)
	switch {
	case sub == "" || sub == "/":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		wsOrigin := "ws://" + r.Host + " wss://" + r.Host
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; connect-src 'self' "+wsOrigin)
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		lang := config.Get().Screen.Language
		tJSON, _ := json.Marshal(locale.BoardsStrings(lang))
		langJSON, _ := json.Marshal(lang)
		inject := `<script>window.__LANG=` + string(langJSON) + `;window.__T=` + string(tJSON) + `;</script></head>`
		page := strings.Replace(string(webSPAHTML), "</head>", inject, 1)
		_, _ = io.WriteString(w, page)
	case sub == "/api/ws":
		f.serveWebWS(w, r)
	case sub == "/api/screen.png":
		// Authenticated live screen preview for Dashboard Studio; intentionally does NOT call
		// touchWebActivity so 5s live-polling never keeps the setup session open indefinitely.
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		pngBytes, err := f.ScreenShot(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(pngBytes)
	case strings.HasPrefix(sub, "/api/commands/"):
		f.serveWebCommand(w, r, strings.TrimPrefix(sub, "/api/commands/"))
	default:
		http.NotFound(w, r)
	}
}

func sameOrigin(r *http.Request) bool {
	orig := r.Header.Get("Origin")
	if orig == "" {
		return true
	}
	u, err := url.Parse(orig)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func (f *Feature) serveWebCommand(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPost {
		web.EndRead(w)
		writeJSONErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	if !sameOrigin(r) || r.Header.Get("X-Requested-With") == "" {
		web.EndRead(w)
		writeJSONErr(w, http.StatusForbidden, "origin or CSRF check failed")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, webMaxBody+1))
	if err != nil {
		writeJSONErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	if len(body) > webMaxBody {
		writeJSONErr(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	var params map[string]any
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &params); err != nil {
			writeJSONErr(w, http.StatusBadRequest, "invalid JSON")
			return
		}
	}
	if isInteractiveWebCmd(name, params) {
		touchWebActivity()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	data, err := f.Execute(ctx, name, params)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": data})
}

var webUpgrader = websocket.Upgrader{
	ReadBufferSize:  8192,
	WriteBufferSize: 65536,
	CheckOrigin:     sameOrigin,
}

func (f *Feature) serveWebWS(w http.ResponseWriter, r *http.Request) {
	if webOpenSockets.Add(1) > webMaxSockets {
		webOpenSockets.Add(-1)
		writeJSONErr(w, http.StatusTooManyRequests, "too many open dashboard editor connections")
		return
	}
	defer webOpenSockets.Add(-1)

	conn, err := webUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetReadLimit(webMaxBody)

	// Dedicated bounded writer goroutine so slow browsers can never stall synchronous event hooks.
	outCh := make(chan any, webOutQueueDepth)
	done := make(chan struct{})
	defer close(done)

	enqueue := func(v any) bool {
		select {
		case outCh <- v:
			return true
		case <-done:
			return false
		default:
			// Drop slow client cleanly instead of blocking device event loop.
			return false
		}
	}

	go func() {
		for {
			select {
			case <-done:
				return
			case msg := <-outCh:
				_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if err := conn.WriteJSON(msg); err != nil {
					slog.Debug("boards web ws write failed", "err", err)
					_ = conn.Close()
					return
				}
			}
		}
	}()

	var subMu sync.Mutex
	topics := map[string]bool{}

	unsub := f.Events.Listen(func(ev Event) {
		subMu.Lock()
		want := topics[ev.Topic]
		subMu.Unlock()
		if !want {
			return
		}
		if !enqueue(map[string]any{
			"type":  "update",
			"topic": ev.Topic,
			"event": ev,
		}) {
			_ = conn.Close()
		}
	})
	defer unsub()

	sessionValid := func() bool {
		return isWebOpen() && web.LetIn(r)
	}

	// Terminate the WebSocket immediately when setup closes or this browser's session expires.
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if !sessionValid() {
					enqueue(map[string]any{"type": "session_expired"})
					time.Sleep(50 * time.Millisecond)
					_ = conn.Close()
					return
				}
			}
		}
	}()

	sem := make(chan struct{}, webMaxInFlight)
	for {
		var msg struct {
			Type   string         `json:"type"`
			ID     string         `json:"id"`
			Name   string         `json:"name"`
			Params map[string]any `json:"params"`
			Topics []string       `json:"topics"`
		}
		if err := conn.ReadJSON(&msg); err != nil {
			return
		}
		if !sessionValid() {
			enqueue(map[string]any{"type": "session_expired"})
			time.Sleep(50 * time.Millisecond)
			return
		}
		switch msg.Type {
		case "subscribe":
			subMu.Lock()
			topics = map[string]bool{}
			for _, tp := range msg.Topics {
				topics[tp] = true
			}
			subMu.Unlock()
		case "ping":
			enqueue(map[string]any{"type": "pong"})
		case "command":
			if isInteractiveWebCmd(msg.Name, msg.Params) {
				touchWebActivity()
			}
			select {
			case sem <- struct{}{}:
			default:
				enqueue(map[string]any{"type": "result", "id": msg.ID, "ok": false, "error": "too many concurrent commands"})
				continue
			}
			reqID, cmdName, params := msg.ID, msg.Name, msg.Params
			go func() {
				defer func() {
					if rec := recover(); rec != nil {
						slog.Error("boards: ws command panic", "cmd", cmdName, "panic", rec)
						enqueue(map[string]any{"type": "result", "id": reqID, "ok": false, "error": "internal error"})
					}
					<-sem
				}()
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				res, err := f.Execute(ctx, cmdName, params)
				if err != nil {
					enqueue(map[string]any{"type": "result", "id": reqID, "ok": false, "error": err.Error()})
					return
				}
				enqueue(map[string]any{"type": "result", "id": reqID, "ok": true, "data": res})
			}()
		}
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": msg})
}
