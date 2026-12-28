//go:build !dot

package boards

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/HuskerMinion/techo5/echod/internal/feature/web"
)

func TestWebSecurityAuthOriginCSRFBodyLimitAndWS(t *testing.T) {
	f := NewFeature(t.TempDir())
	letIn := false
	web.Guard(func(*http.Request) bool { return letIn })
	BindWebAuth(func() bool { return true })
	t.Cleanup(func() {
		web.Guard(nil)
		BindWebAuth(func() bool { return false })
	})

	srv := httptest.NewServer(http.HandlerFunc(f.serveWeb))
	defer srv.Close()

	// 1. Unauthenticated API call returns 401; HTML redirects to /setup.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/dashboards/api/commands/dashboardList", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth API = %d, want 401", resp.StatusCode)
	}

	// 2. Authorized: missing CSRF header or cross-origin is forbidden (403).
	letIn = true
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/dashboards/api/commands/dashboardList", strings.NewReader("{}"))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing CSRF header = %d, want 403", resp.StatusCode)
	}

	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/dashboards/api/commands/dashboardList", strings.NewReader("{}"))
	req.Header.Set("X-Requested-With", "techo5")
	req.Header.Set("Origin", "http://evil.example")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST = %d, want 403", resp.StatusCode)
	}

	// 3. Oversized body (>2 MiB) returns 413.
	big := bytes.Repeat([]byte("a"), webMaxBody+64)
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/dashboards/api/commands/dashboardImport", bytes.NewReader(big))
	req.Header.Set("X-Requested-With", "techo5")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d, want 413", resp.StatusCode)
	}

	// 4. Valid POST succeeds; SPA sets CSP header.
	resp, err = http.Get(srv.URL + "/dashboards/")
	if err != nil {
		t.Fatal(err)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	resp.Body.Close()
	if !strings.Contains(csp, "default-src 'self'") {
		t.Fatalf("missing CSP header: %q", csp)
	}

	// 5. WebSocket cross-origin rejected; same-origin command multiplexing works.
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/dashboards/api/ws"
	if _, r, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": {"http://evil.example"}}); err == nil {
		t.Fatalf("cross-origin WS upgrade succeeded (status %v)", r.StatusCode)
	}
	c, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": {srv.URL}})
	if err != nil {
		t.Fatalf("same-origin WS dial: %v", err)
	}
	defer c.Close()
	_ = c.WriteJSON(map[string]any{"type": "command", "id": "1", "name": "dashboardCreate", "params": map[string]any{"title": "Study"}})
	var reply struct {
		Type string          `json:"type"`
		ID   string          `json:"id"`
		OK   bool            `json:"ok"`
		Data json.RawMessage `json:"data"`
	}
	if err := c.ReadJSON(&reply); err != nil {
		t.Fatalf("WS read: %v", err)
	}
	if reply.Type != "result" || reply.ID != "1" || !reply.OK {
		t.Fatalf("unexpected WS reply: %+v", reply)
	}

	// 6. Verify SPA uses exact server transport contracts (HTTP path/CSRF, string WS IDs, update event).
	html := string(webSPAHTML)
	for _, want := range []string{
		"/dashboards/api/commands/",
		"X-Requested-With",
		"String(nextId++)",
		"m.type === 'update'",
		"handleEvent(m.event)",
		"entities: true",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("web_spa.html missing expected contract token %q", want)
		}
	}

	// 7. Verify dashboardSetting returns updated doc for consecutive Inspector edits, and
	// deleting a board being edited on-device clears the edit session cleanly.
	var created struct {
		ID  string `json:"id"`
		Rev string `json:"rev"`
	}
	if err := json.Unmarshal(reply.Data, &created); err != nil || created.ID == "" {
		t.Fatalf("decode created: %v (%s)", err, string(reply.Data))
	}
	res1, err := f.Execute(t.Context(), "dashboardSetting", map[string]any{
		"id":     created.ID,
		"rev":    created.Rev,
		"target": map[string]any{"kind": "dashboard"},
		"key":    "title",
		"value":  "Study Renamed",
	})
	if err != nil {
		t.Fatalf("dashboardSetting 1: %v", err)
	}
	m1, ok := res1.(map[string]any)
	if !ok || m1["doc"] == nil || m1["rev"] == "" {
		t.Fatalf("dashboardSetting must return doc and rev, got %#v", res1)
	}
	if supportsOnDeviceEdit {
		if _, err := f.StartEdit(created.ID); err != nil {
			t.Fatalf("StartEdit: %v", err)
		}
	}
	if _, err := f.Execute(t.Context(), "dashboardDelete", map[string]any{"id": created.ID}); err != nil {
		t.Fatalf("dashboardDelete while editing: %v", err)
	}
	if ed, _ := f.Editing(); ed != nil {
		t.Fatalf("edit session was not cleared after deleting edited dashboard")
	}

	// 8. Verify /dashboards/api/screen.png requires auth, serves PNG, and does NOT bump keepalive,
	// whereas interactive commands bump keepalive and passive commands do not.
	var touches int
	BindWebActivity(func() { touches++ })
	t.Cleanup(func() { BindWebActivity(func() {}) })

	f.SetScreenShotHook(func(ctx context.Context) ([]byte, error) {
		return []byte("\x89PNG\r\n\x1a\ntest"), nil
	})
	t.Cleanup(func() { f.SetScreenShotHook(nil) })

	resp, err = http.Get(srv.URL + "/dashboards/api/screen.png")
	if err != nil {
		t.Fatal(err)
	}
	gotBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.HasPrefix(gotBody, []byte("\x89PNG")) {
		t.Fatalf("screen.png status=%d len=%d", resp.StatusCode, len(gotBody))
	}
	if touches != 0 {
		t.Fatalf("screen.png must not extend setup idle timer, touches=%d", touches)
	}

	// Passive command (dashboardRev / unknown) must not extend setup idle timer; interactive command must.
	postCmd := func(name, body string) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/dashboards/api/commands/"+name, strings.NewReader(body))
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	_ = postCmd("dashboardList", `{}`)
	_ = postCmd("nonexistentCmd", `{}`)
	_ = postCmd("dashboardPreview", `{"passive":true}`)
	if touches != 0 {
		t.Fatalf("passive/unknown commands must not extend setup idle timer, touches=%d", touches)
	}
	_ = postCmd("dashboardCreate", `{"title":"KeepaliveCheck"}`)
	if touches != 1 {
		t.Fatalf("interactive command should extend setup idle timer once, touches=%d", touches)
	}

	// Closed setup handler returns 401 JSON for /api/* and redirects HTML to /setup.
	rec := httptest.NewRecorder()
	f.serveWebClosed(rec, httptest.NewRequest(http.MethodPost, "/dashboards/api/commands/dashboardEdit", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("serveWebClosed API code=%d, want 401", rec.Code)
	}
	recHTML := httptest.NewRecorder()
	f.serveWebClosed(recHTML, httptest.NewRequest(http.MethodGet, "/dashboards/", nil))
	if recHTML.Code != http.StatusSeeOther {
		t.Fatalf("serveWebClosed HTML code=%d, want 303", recHTML.Code)
	}
}
