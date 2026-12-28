//go:build !dot

package boards

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hass"
	"github.com/gorilla/websocket"
)

func TestDirectSSRFBlockingAndExportStripping(t *testing.T) {
	directAllowLoopbackForTest.Store(false)
	for _, bad := range []string{
		"http://127.0.0.1:8181",
		"http://localhost:8181",
		"http://[::1]:8181",
		"http://169.254.169.254/latest/meta-data",
		"http://[fe80::1]/",
		"http://[fd00:ec2::254]/latest/meta-data",
		"http://[64:ff9b::169.254.169.254]/",
		"http://8.8.8.8/",
		"http://1.1.1.1/",
		"ftp://192.168.1.50",
		"http://0.0.0.0",
	} {
		if _, err := normalizeDirectBaseURL(bad); err == nil {
			t.Errorf("normalizeDirectBaseURL(%q) succeeded, want rejection", bad)
		}
	}
	for _, good := range []string{"192.168.1.50/", "http://10.0.0.25", "http://172.16.4.10:8080", "http://[fd12:3456:789a::1]"} {
		if _, err := normalizeDirectBaseURL(good); err != nil {
			t.Fatalf("normalizeDirectBaseURL(%q) failed: %v", good, err)
		}
	}

	doc, err := dashdoc.FromMap(map[string]any{
		"schema": 1,
		"id":     "direct-sec",
		"path":   "direct-sec",
		"title":  "Direct",
		"views": []any{map[string]any{
			"path": "main", "title": "Main",
			"sections": []any{map[string]any{
				"cards": []any{map[string]any{
					"type": "light",
					"name": "WLED Strip",
					"direct": map[string]any{
						"protocol": "http",
						"url":      "admin:topsecret@192.168.1.50",
						"on_path":  "/on?password=my-query-secret#frag-secret",
						"token":    "super-secret-token",
					},
				}, map[string]any{
					"type": "light",
					"name": "NoScheme Query",
					"direct": map[string]any{
						"protocol": "http",
						"url":      "192.168.1.50:8080/x?token=query-tok#frag-tok",
					},
				}, map[string]any{
					"type": "light",
					"name": "Frag Secret",
					"direct": map[string]any{
						"protocol": "http",
						"url":      "http://192.168.1.50/#hash-secret",
					},
				}},
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if doc.HasHAOnlyEntities() {
		t.Fatal("direct-only board should report HasHAOnlyEntities() == false")
	}
	bKeep, err := dashdoc.Export(doc, dashdoc.ExportOptions{IncludeEntities: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rawKeep, _ := dashdoc.MarshalBundle(bKeep)
	for _, secret := range []string{"super-secret-token", "topsecret", "my-query-secret", "frag-secret", "query-tok", "frag-tok", "hash-secret"} {
		if strings.Contains(string(rawKeep), secret) {
			t.Fatalf("IncludeEntities export leaked credential %q in %s", secret, string(rawKeep))
		}
	}
	bAnon, err := dashdoc.Export(doc, dashdoc.ExportOptions{IncludeEntities: false}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rawAnon, _ := dashdoc.MarshalBundle(bAnon)
	if strings.Contains(string(rawAnon), "192.168.1.50") {
		t.Fatal("anonymized export leaked direct LAN URL")
	}
}

func TestDirectWLEDWorksWithoutHomeAssistant(t *testing.T) {
	directAllowLoopbackForTest.Store(true)
	t.Cleanup(func() { directAllowLoopbackForTest.Store(false) })

	var mu sync.Mutex
	on := true
	bri := 180
	rgb := []int{255, 120, 40}
	fx := 1
	ps := 2

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/json/info":
			// Real WLED 0.14.4 / 0.15.0 firmware sends leds.cct as an integer bitmask (e.g. 4), not a bool!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": "Desk WLED",
				"leds": map[string]any{"cct": 4},
			})
		case "/json/eff":
			_ = json.NewEncoder(w).Encode([]string{"Solid", "Rainbow", "Fireworks"})
		case "/presets.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"1": map[string]any{"n": "Warm Cozy"},
				"2": map[string]any{"n": "Gaming Glow"},
			})
		case "/json/state":
			if r.Method == http.MethodPost {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if v, ok := body["on"].(bool); ok {
					on = v
				}
				if v, ok := body["bri"].(float64); ok {
					bri = int(v)
				}
				if v, ok := body["ps"].(float64); ok {
					ps = int(v)
				}
				if segs, ok := body["seg"].([]any); ok && len(segs) > 0 {
					if sm, ok := segs[0].(map[string]any); ok {
						if f, ok := sm["fx"].(float64); ok {
							fx = int(f)
						}
						if cols, ok := sm["col"].([]any); ok && len(cols) > 0 {
							if c0, ok := cols[0].([]any); ok && len(c0) >= 3 {
								rgb = []int{int(c0[0].(float64)), int(c0[1].(float64)), int(c0[2].(float64))}
							}
						}
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"on":  on,
				"bri": bri,
				"ps":  ps,
				"seg": []any{map[string]any{"id": 0, "fx": fx, "cct": 128, "col": [][]int{rgb}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := NewFeature(t.TempDir())
	dd := dashdoc.DirectDevice{Protocol: "wled", URL: srv.URL, Kind: "light"}
	eid := dd.VirtualEntityID()
	f.direct.SetBindings(map[string]dashdoc.DirectDevice{eid: dd})

	probe := f.ProbeDirect(context.Background(), dd)
	if !probe.Online || probe.Name != "Desk WLED" || probe.Presets != 2 || probe.Effects != 3 {
		t.Fatalf("unexpected probe (numeric cct=4): %+v", probe)
	}
	hasCT := false
	for _, m := range probe.ColorMode {
		if m == "color_temp" {
			hasCT = true
		}
	}
	if !hasCT {
		t.Fatalf("WLED numeric cct=4 did not enable color_temp: %+v", probe.ColorMode)
	}

	f.direct.pollAll(context.Background())
	rec, ok := f.EntitiesStore().Get(eid)
	if !ok || rec.State != "on" {
		t.Fatalf("polled record = %+v, ok=%v", rec, ok)
	}
	if f.EntitiesStore().Connected() {
		t.Fatal("direct poll must not mark Home Assistant connected")
	}

	// Control light while Home Assistant live socket is nil (completely offline!).
	if err := f.CallService(context.Background(), "light", "turn_on", map[string]any{
		"entity_id":  eid,
		"brightness": 220,
		"hs_color":   []float64{180, 100},
		"effect":     "Fireworks",
		"preset_id":  1,
	}); err != nil {
		t.Fatalf("offline WLED CallService failed: %v", err)
	}
	mu.Lock()
	gotBri, gotFX, gotPS, gotRGB := bri, fx, ps, append([]int(nil), rgb...)
	mu.Unlock()
	if gotBri != 220 || gotFX != 2 || gotPS != 1 || gotRGB[0] != 0 || gotRGB[1] != 255 || gotRGB[2] != 255 {
		t.Fatalf("WLED state after CallService: bri=%d fx=%d ps=%d rgb=%v", gotBri, gotFX, gotPS, gotRGB)
	}

	if err := f.CallService(context.Background(), "light", "turn_off", map[string]any{"entity_id": eid}); err != nil {
		t.Fatalf("WLED turn_off failed: %v", err)
	}
	mu.Lock()
	stillOn := on
	mu.Unlock()
	if stillOn {
		t.Fatal("WLED should be off after turn_off")
	}
}

func TestDirectShellyRGBWGen1RelayAndHTTPAssumedToggle(t *testing.T) {
	directAllowLoopbackForTest.Store(true)
	t.Cleanup(func() { directAllowLoopbackForTest.Store(false) })

	// 1. Shelly Gen2 RGBW component must control via RGBW.Set (not Light.Set or RGB.Set).
	var rgbwCalls int
	var rgbwOn bool
	var mu sync.Mutex
	rgbwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/rpc/Shelly.GetStatus":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rgbw:0": map[string]any{"output": rgbwOn, "brightness": 80, "rgb": []int{255, 100, 50}},
			})
		case "/rpc/RGBW.Set":
			rgbwCalls++
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			rgbwOn, _ = body["on"].(bool)
			_ = json.NewEncoder(w).Encode(map[string]any{"was_on": !rgbwOn})
		default:
			http.NotFound(w, r)
		}
	}))
	defer rgbwSrv.Close()

	f := NewFeature(t.TempDir())
	ddRGBW := dashdoc.DirectDevice{Protocol: "shelly", URL: rgbwSrv.URL, Kind: "light"}
	eidRGBW := ddRGBW.VirtualEntityID()
	f.direct.SetBindings(map[string]dashdoc.DirectDevice{eidRGBW: ddRGBW})
	f.direct.pollAll(context.Background())
	if err := f.CallService(context.Background(), "light", "turn_on", map[string]any{"entity_id": eidRGBW, "brightness": 200}); err != nil {
		t.Fatalf("Shelly RGBW.Set failed: %v", err)
	}
	mu.Lock()
	gotCalls, gotOn := rgbwCalls, rgbwOn
	mu.Unlock()
	if gotCalls == 0 || !gotOn {
		t.Fatalf("expected RGBW.Set call and on=true, got calls=%d on=%v", gotCalls, gotOn)
	}

	// 2. Shelly Gen1 relay bound as a light must control via /relay/0 (not /light/0).
	var gen1RelayHits int
	gen1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{"relays": []any{map[string]any{"ison": false}}})
		case "/relay/0":
			gen1RelayHits++
			_ = json.NewEncoder(w).Encode(map[string]any{"ison": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer gen1Srv.Close()

	ddGen1 := dashdoc.DirectDevice{Protocol: "shelly", URL: gen1Srv.URL, Kind: "light"}
	eidGen1 := ddGen1.VirtualEntityID()
	f.direct.SetBindings(map[string]dashdoc.DirectDevice{eidGen1: ddGen1})
	f.direct.pollAll(context.Background())
	if err := f.CallService(context.Background(), "light", "turn_on", map[string]any{"entity_id": eidGen1}); err != nil {
		t.Fatalf("Shelly Gen1 relay-as-light failed: %v", err)
	}
	mu.Lock()
	hits := gen1RelayHits
	mu.Unlock()
	if hits == 0 {
		t.Fatal("Shelly Gen1 relay-as-light did not call /relay/0")
	}

	// 3. Generic HTTP device with on_path/off_path and NO state_path must alternate /on and /off.
	var seq []string
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seq = append(seq, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer httpSrv.Close()

	ddHTTP := dashdoc.DirectDevice{Protocol: "http", URL: httpSrv.URL, Kind: "switch", OnPath: "/on", OffPath: "/off"}
	eidHTTP := ddHTTP.VirtualEntityID()
	f.direct.SetBindings(map[string]dashdoc.DirectDevice{eidHTTP: ddHTTP})
	f.direct.pollAll(context.Background())
	for i := 0; i < 3; i++ {
		if err := f.CallService(context.Background(), "switch", "toggle", map[string]any{"entity_id": eidHTTP}); err != nil {
			t.Fatalf("HTTP toggle %d failed: %v", i, err)
		}
	}
	mu.Lock()
	gotSeq := append([]string(nil), seq...)
	mu.Unlock()
	if len(gotSeq) != 3 || gotSeq[0] != "/on" || gotSeq[1] != "/off" || gotSeq[2] != "/on" {
		t.Fatalf("generic HTTP toggle sequence = %v, want [/on /off /on]", gotSeq)
	}
}

func TestHybridHADirectFallbackTimeoutUnavailablePresetsAndUnprobedShelly(t *testing.T) {
	directAllowLoopbackForTest.Store(true)
	t.Cleanup(func() { directAllowLoopbackForTest.Store(false) })

	// Fake HA WebSocket server: authenticates, then accepts call_service without replying (blackhole outage)
	// or replies OK depending on dropCalls toggle.
	var haMu sync.Mutex
	dropCalls := false
	haCalls := 0
	var lastHASvc string

	upgrader := websocket.Upgrader{}
	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"auth_required"}`))
		_, _, _ = conn.ReadMessage()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"auth_ok"}`))
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			id, _ := msg["id"].(float64)
			typ, _ := msg["type"].(string)
			if typ == "call_service" {
				haMu.Lock()
				haCalls++
				lastHASvc, _ = msg["service"].(string)
				drop := dropCalls
				haMu.Unlock()
				if drop {
					continue // simulate blackholed HA host!
				}
			}
			resp, _ := json.Marshal(map[string]any{"id": int(id), "type": "result", "success": true, "result": map[string]any{}})
			_ = conn.WriteMessage(websocket.TextMessage, resp)
		}
	}))
	defer haSrv.Close()

	liveCtx, liveCancel := context.WithCancel(context.Background())
	defer liveCancel()
	hc := &hass.Client{}
	_ = hc.Set(haSrv.URL, "tok")
	live, err := hc.OpenLive(liveCtx)
	if err != nil {
		t.Fatalf("OpenLive: %v", err)
	}
	defer live.Close()

	// Direct WLED mock for hybrid light.desk
	var wMu sync.Mutex
	wOn := true
	wDirectHits := 0
	wledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wMu.Lock()
		defer wMu.Unlock()
		switch r.URL.Path {
		case "/json/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "WLED", "leds": map[string]any{"cct": 4}})
		case "/json/eff":
			_ = json.NewEncoder(w).Encode([]string{"Solid", "Rainbow"})
		case "/presets.json":
			_ = json.NewEncoder(w).Encode(map[string]any{"1": map[string]any{"n": "Cozy"}})
		case "/json/state":
			if r.Method == http.MethodPost {
				wDirectHits++
				var b map[string]any
				_ = json.NewDecoder(r.Body).Decode(&b)
				if v, ok := b["on"].(bool); ok {
					wOn = v
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"on": wOn, "bri": 180, "ps": 1, "seg": []any{map[string]any{"id": 0, "fx": 0, "col": [][]int{{255, 180, 90}}}}})
		}
	}))
	defer wledSrv.Close()

	// Unprobed Shelly Gen1 relay bound as a hybrid light
	var gen1Hits int
	gen1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wMu.Lock()
		defer wMu.Unlock()
		switch r.URL.Path {
		case "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{"relays": []any{map[string]any{"ison": true}}})
		case "/relay/0":
			gen1Hits++
			_ = json.NewEncoder(w).Encode(map[string]any{"ison": false})
		default:
			http.NotFound(w, r)
		}
	}))
	defer gen1Srv.Close()

	// Hybrid HTTP switch with no state_path (must seed assumed state from HA's last "on"!)
	var httpLastPath string
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wMu.Lock()
		httpLastPath = r.URL.Path
		wMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer httpSrv.Close()

	f := NewFeature(t.TempDir())
	f.mu.Lock()
	f.live = live
	f.mu.Unlock()
	f.direct.SetBindings(map[string]dashdoc.DirectDevice{
		"light.desk":   {Protocol: "wled", URL: wledSrv.URL, Kind: "light"},
		"light.relay":  {Protocol: "shelly", URL: gen1Srv.URL, Kind: "light"},
		"switch.plug1": {Protocol: "http", URL: httpSrv.URL, Kind: "switch", OnPath: "/on", OffPath: "/off"},
	})

	// Seed healthy HA states first.
	f.entities.Update(hass.LiveEntity{ID: "light.desk", State: "on", Attrs: map[string]any{"friendly_name": "Shelf", "supported_features": float64(44)}})
	f.entities.Update(hass.LiveEntity{ID: "light.relay", State: "on", Attrs: map[string]any{"friendly_name": "Ceiling"}})
	f.entities.Update(hass.LiveEntity{ID: "switch.plug1", State: "on", Attrs: map[string]any{"friendly_name": "Plug"}})

	// SF2/SF3: Poll WLED metadata, then apply a new HA update — presets MUST survive AND friendly_name stays "Shelf"!
	f.direct.pollAll(context.Background())
	f.entities.Update(hass.LiveEntity{ID: "light.desk", State: "on", Attrs: map[string]any{"friendly_name": "Shelf", "brightness": float64(200), "supported_features": float64(44)}})
	rec, _ := f.entities.Get("light.desk")
	if rec.Attributes["friendly_name"] != "Shelf" || rec.Attributes["preset_list"] == nil {
		t.Fatalf("WLED presets did not survive HA update or clobbered friendly_name: %+v", rec.Attributes)
	}

	// MF2: HA reports light.desk unavailable -> poll updates displayed state to "on", yet IsHAUnavailable stays true
	// and CallService MUST route directly to WLED (NOT HA!).
	f.entities.Update(hass.LiveEntity{ID: "light.desk", State: "unavailable"})
	f.direct.pollAll(context.Background())
	rec, _ = f.entities.Get("light.desk")
	if rec.State != "on" || !f.entities.IsHAUnavailable("light.desk") {
		t.Fatalf("after unavailable+poll: state=%q haUnavail=%v", rec.State, f.entities.IsHAUnavailable("light.desk"))
	}
	haMu.Lock()
	beforeHA := haCalls
	haMu.Unlock()
	if err := f.CallService(context.Background(), "light", "turn_off", map[string]any{"entity_id": "light.desk"}); err != nil {
		t.Fatalf("direct call on HA-unavailable entity failed: %v", err)
	}
	haMu.Lock()
	afterHA := haCalls
	haMu.Unlock()
	wMu.Lock()
	hits := wDirectHits
	wMu.Unlock()
	if afterHA != beforeHA || hits == 0 {
		t.Fatalf("HA-unavailable entity routed wrong: haCalls %d->%d, directHits=%d", beforeHA, afterHA, hits)
	}

	// MF1 + SF5: Blackhole HA (accepts call, never replies) with 10s parent ctx -> must time out at 3s
	// and fall back on a fresh context to unprobed Gen1 Shelly relay (probing & calling /relay/0!).
	haMu.Lock()
	dropCalls = true
	haMu.Unlock()
	callCtx, callCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer callCancel()
	start := time.Now()
	if err := f.CallService(callCtx, "light", "toggle", map[string]any{"entity_id": "light.relay"}); err != nil {
		t.Fatalf("blackholed-HA fallback to unprobed Shelly Gen1 failed: %v", err)
	}
	if time.Since(start) > 7*time.Second {
		t.Fatalf("blackholed-HA fallback took too long: %v", time.Since(start))
	}
	haMu.Lock()
	gotSvc := lastHASvc
	haMu.Unlock()
	wMu.Lock()
	g1 := gen1Hits
	wMu.Unlock()
	if gotSvc != "turn_off" || g1 == 0 {
		t.Fatalf("expected toggle->turn_off and Gen1 /relay/0 hit, got haSvc=%q gen1Hits=%d", gotSvc, g1)
	}

	// SF4: Hybrid HTTP switch with no state_path whose last HA state was "on" -> when HA is disconnected,
	// first toggle MUST send /off (not /on!).
	f.mu.Lock()
	f.live = nil
	f.mu.Unlock()
	if err := f.CallService(context.Background(), "switch", "toggle", map[string]any{"entity_id": "switch.plug1"}); err != nil {
		t.Fatalf("offline HTTP switch toggle failed: %v", err)
	}
	wMu.Lock()
	lp := httpLastPath
	wMu.Unlock()
	if lp != "/off" {
		t.Fatalf("HTTP hybrid switch seeded from HA on sent %q, want /off", lp)
	}
}

func TestHybridStalledTwoTogglesOutagePresetsAndMultiOutageAssumed(t *testing.T) {
	directAllowLoopbackForTest.Store(true)
	defer directAllowLoopbackForTest.Store(false)

	// Fake HA that accepts calls and never replies (stalled socket).
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteJSON(map[string]any{"type": "auth_required"})
		var auth map[string]any
		if err := conn.ReadJSON(&auth); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "auth_ok"})
		for {
			var msg map[string]any
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			// Intentionally never reply to call_service so HA looks stalled.
		}
	}))
	defer haSrv.Close()

	liveCtx, liveCancel := context.WithCancel(context.Background())
	defer liveCancel()
	hc := &hass.Client{}
	_ = hc.Set(haSrv.URL, "tok")
	live, err := hc.OpenLive(liveCtx)
	if err != nil {
		t.Fatalf("OpenLive: %v", err)
	}
	defer live.Close()

	// Stateful WLED with 2 presets: Cozy (1) and Party (2).
	var wMu sync.Mutex
	wOn := true
	wPs := 1
	wledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wMu.Lock()
		defer wMu.Unlock()
		switch r.URL.Path {
		case "/json/state":
			if r.Method == http.MethodPost {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if v, ok := body["on"].(bool); ok {
					wOn = v
				}
				if ps, ok := body["ps"].(float64); ok {
					wPs = int(ps)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"on": wOn, "bri": 180, "ps": wPs,
				"seg": []any{map[string]any{"col": []any{[]any{255, 200, 120}}}},
			})
		case "/json/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "Desk", "leds": map[string]any{"cct": 0}})
		case "/json/eff":
			_ = json.NewEncoder(w).Encode([]string{"Solid"})
		case "/presets.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"1": map[string]any{"n": "Cozy"},
				"2": map[string]any{"n": "Party"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer wledSrv.Close()

	// HTTP switch with separate /on and /off paths, no state_path.
	var httpPaths []string
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wMu.Lock()
		httpPaths = append(httpPaths, r.URL.Path)
		wMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer httpSrv.Close()

	f := NewFeature(t.TempDir())
	var changedCount atomic.Int32
	f.Changed.Listen(func(struct{}) { changedCount.Add(1) })
	f.mu.Lock()
	f.live = live
	f.mu.Unlock()
	f.direct.SetBindings(map[string]dashdoc.DirectDevice{
		"light.desk":   {Protocol: "wled", URL: wledSrv.URL, Kind: "light"},
		"switch.plug1": {Protocol: "http", URL: httpSrv.URL, Kind: "switch", OnPath: "/on", OffPath: "/off"},
	})

	// Seed healthy HA states.
	f.entities.Update(hass.LiveEntity{ID: "light.desk", State: "on", Attrs: map[string]any{"friendly_name": "Desk"}})
	f.entities.Update(hass.LiveEntity{ID: "switch.plug1", State: "on", Attrs: map[string]any{"friendly_name": "Plug"}})

	// Nit 5: First healthy-HA preset refresh MUST emit Changed so presets appear immediately.
	beforeChange := changedCount.Load()
	f.direct.pollAll(context.Background())
	if changedCount.Load() <= beforeChange {
		t.Fatalf("Nit 5: pollAll preset metadata refresh did not emit Changed")
	}

	// SF-A: Tap 1 while HA is stalled turns light OFF via timeout fallback and marks HA-unavailable
	// so post-call poll updates displayed state to "off". Tap 2 immediately toggles it back ON!
	if err := f.CallService(context.Background(), "light", "toggle", map[string]any{"entity_id": "light.desk"}); err != nil {
		t.Fatalf("SF-A tap 1 failed: %v", err)
	}
	// Wait briefly for the async post-call poll to land.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r, ok := f.entities.Get("light.desk"); ok && r.State == "off" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if r, _ := f.entities.Get("light.desk"); r.State != "off" {
		t.Fatalf("SF-A: after tap 1 fallback, displayed state=%q, want off", r.State)
	}
	tap2Start := time.Now()
	if err := f.CallService(context.Background(), "light", "toggle", map[string]any{"entity_id": "light.desk"}); err != nil {
		t.Fatalf("SF-A tap 2 failed: %v", err)
	}
	if time.Since(tap2Start) > time.Second {
		t.Fatalf("SF-A: tap 2 took %v (should route directly without waiting 3s on stalled HA)", time.Since(tap2Start))
	}
	wMu.Lock()
	gotOn := wOn
	wMu.Unlock()
	if !gotOn {
		t.Fatalf("SF-A: tap 2 did not turn WLED back on")
	}

	// SF-B: During the outage, switching WLED preset from 1 (Cozy) to 2 (Party) MUST NOT be masked
	// by stale directMeta cached before the outage!
	if err := f.CallService(context.Background(), "light", "turn_on", map[string]any{"entity_id": "light.desk", "preset_id": 2}); err != nil {
		t.Fatalf("SF-B preset 2 call failed: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r, ok := f.entities.Get("light.desk"); ok && r.Attributes["preset"] == "Party" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if r, _ := f.entities.Get("light.desk"); r.Attributes["preset"] != "Party" || r.Attributes["preset_id"] != 2 {
		t.Fatalf("SF-B: stale directMeta hid preset 2 during outage: preset=%v preset_id=%v", r.Attributes["preset"], r.Attributes["preset_id"])
	}

	// SF-C: Multi-outage HTTP assumed state:
	// Outage 1 -> toggle sends /off (assumed="off"); HA recovers and reports "on";
	// Outage 2 -> poll & toggle MUST see "on" and send /off (not stale "off" -> /on!).
	f.entities.SetConnected(false)
	if err := f.CallService(context.Background(), "switch", "toggle", map[string]any{"entity_id": "switch.plug1"}); err != nil {
		t.Fatalf("SF-C outage 1 toggle failed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	// HA recovers and turns plug1 back on.
	f.entities.Update(hass.LiveEntity{ID: "switch.plug1", State: "on", Attrs: map[string]any{"friendly_name": "Plug"}})
	// Outage 2 begins.
	f.entities.SetConnected(false)
	f.direct.pollAll(context.Background())
	if r, _ := f.entities.Get("switch.plug1"); r.State != "on" {
		t.Fatalf("SF-C: outage 2 poll flipped state to %q, want on (from newer HA state)", r.State)
	}
	if err := f.CallService(context.Background(), "switch", "toggle", map[string]any{"entity_id": "switch.plug1"}); err != nil {
		t.Fatalf("SF-C outage 2 toggle failed: %v", err)
	}
	wMu.Lock()
	paths := append([]string(nil), httpPaths...)
	wMu.Unlock()
	if len(paths) != 2 || paths[0] != "/off" || paths[1] != "/off" {
		t.Fatalf("SF-C: expected [/off /off] across two outages separated by HA=on, got %v", paths)
	}
}

func TestHybridSlowHADeadLANRecoveryAndMissingRemovedWatch(t *testing.T) {
	directAllowLoopbackForTest.Store(true)
	defer directAllowLoopbackForTest.Store(false)

	// SF-1 Probe 1 + 2:
	// First HA call takes 3.4s (exceeds 3s direct-fallback budget), then HA responds immediately.
	// With a dead LAN address, taps 2-4 MUST still reach HA and succeed (4 of 4 HA calls).
	// Also test a live LAN that later dies while marked stalled -> clears stall and falls back to HA!
	var haMu sync.Mutex
	var haCallCount int
	delayFirst := true
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteJSON(map[string]any{"type": "auth_required"})
		var auth map[string]any
		if err := conn.ReadJSON(&auth); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "auth_ok"})
		for {
			var msg map[string]any
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			id, _ := msg["id"].(float64)
			typ, _ := msg["type"].(string)
			switch typ {
			case "call_service":
				haMu.Lock()
				haCallCount++
				slow := delayFirst
				delayFirst = false
				haMu.Unlock()
				if slow {
					time.Sleep(3400 * time.Millisecond)
				}
				_ = conn.WriteJSON(map[string]any{"id": int(id), "type": "result", "success": true, "result": map[string]any{}})
			case "subscribe_entities":
				_ = conn.WriteJSON(map[string]any{"id": int(id), "type": "result", "success": true, "result": nil})
				// Return only light.present (light.missing is intentionally absent from HA).
				_ = conn.WriteJSON(map[string]any{
					"id":   int(id),
					"type": "event",
					"event": map[string]any{
						"a": map[string]any{
							"light.present": map[string]any{"s": "on", "a": map[string]any{"friendly_name": "Present"}},
						},
					},
				})
			default:
				_ = conn.WriteJSON(map[string]any{"id": int(id), "type": "result", "success": true, "result": map[string]any{}})
			}
		}
	}))
	defer haSrv.Close()

	// Closed httptest server simulates a dead/stale LAN IP (immediate connection refused).
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close()

	// Live WLED server for the missing/removed entity watch check.
	var directHits atomic.Int32
	wledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/state":
			if r.Method == http.MethodPost {
				directHits.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"on": true, "bri": 180})
		case "/json/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "LAN", "leds": map[string]any{"cct": 0}})
		case "/json/eff":
			_ = json.NewEncoder(w).Encode([]string{"Solid"})
		case "/presets.json":
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer wledSrv.Close()

	liveCtx, liveCancel := context.WithCancel(context.Background())
	defer liveCancel()
	hc := &hass.Client{}
	_ = hc.Set(haSrv.URL, "tok")
	live, err := hc.OpenLive(liveCtx)
	if err != nil {
		t.Fatalf("OpenLive: %v", err)
	}
	defer live.Close()

	f := NewFeature(t.TempDir())
	f.mu.Lock()
	f.live = live
	f.mu.Unlock()
	f.entities.SetConnected(true)
	f.direct.SetBindings(map[string]dashdoc.DirectDevice{
		"light.deadlan": {Protocol: "wled", URL: deadURL, Kind: "light"},
		"light.missing": {Protocol: "wled", URL: wledSrv.URL, Kind: "light"},
		"light.present": {Protocol: "wled", URL: wledSrv.URL, Kind: "light"},
	})
	f.entities.Update(hass.LiveEntity{ID: "light.deadlan", State: "on"})

	// Tap 1: slow HA (3.4s) times out at 3s, dead LAN fallback fails, MUST clear stall mark!
	if err := f.CallService(context.Background(), "light", "turn_off", map[string]any{"entity_id": "light.deadlan"}); err == nil {
		t.Fatalf("SF-1 tap 1: expected error when HA timed out and LAN was dead")
	}
	// Taps 2-4: HA is healthy -> MUST go to HA and succeed (never locked onto dead LAN!).
	for i := 2; i <= 4; i++ {
		if err := f.CallService(context.Background(), "light", "turn_off", map[string]any{"entity_id": "light.deadlan"}); err != nil {
			t.Fatalf("SF-1 tap %d failed after dead-LAN fallback: %v", i, err)
		}
	}
	haMu.Lock()
	gotHA := haCallCount
	haMu.Unlock()
	if gotHA != 4 {
		t.Fatalf("SF-1: expected 4/4 calls to reach HA, got %d", gotHA)
	}

	// SF-1 stalled-then-LAN-dies: explicitly mark stalled (as if an earlier fallback succeeded),
	// then call when LAN is dead -> MUST clear stall and fall through to HA!
	f.entities.MarkHAStalled("light.deadlan")
	if err := f.CallService(context.Background(), "light", "turn_on", map[string]any{"entity_id": "light.deadlan"}); err != nil {
		t.Fatalf("SF-1 stalled-then-LAN-dies did not fall through to HA: %v", err)
	}
	if f.entities.IsHAUnavailable("light.deadlan") {
		t.Fatalf("SF-1: stall mark should be cleared after falling through to HA")
	}

	// N-1: Wire EntityWatch with the same callbacks as manager.Run and verify missing, removed,
	// and recovered entities route cleanly to LAN and back to HA.
	watch := hass.NewEntityWatch(live, func(e hass.LiveEntity) {
		f.entities.Update(e)
	}, func(id string) {
		f.entities.Remove(id)
		f.entities.MarkHAUnavailable(id)
	})
	watch.OnMissing(func(ids []string) {
		for _, id := range ids {
			f.entities.MarkHAUnavailable(id)
		}
	})
	defer watch.Close()
	if err := watch.Set(liveCtx, []string{"light.present", "light.missing"}); err != nil {
		t.Fatalf("watch.Set: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if f.entities.IsHAUnavailable("light.missing") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !f.entities.IsHAUnavailable("light.missing") {
		t.Fatalf("N-1: missing HA entity was not marked HA-unavailable")
	}
	if f.entities.IsHAUnavailable("light.present") {
		t.Fatalf("N-1: present HA entity was falsely marked HA-unavailable")
	}
	beforeDirect := directHits.Load()
	if err := f.CallService(context.Background(), "light", "turn_off", map[string]any{"entity_id": "light.missing"}); err != nil {
		t.Fatalf("N-1: direct call on missing entity failed: %v", err)
	}
	if directHits.Load() <= beforeDirect {
		t.Fatalf("N-1: missing entity did not route to direct LAN")
	}
	// Recovery: when HA reports light.missing back online, HA unavailability clears.
	f.entities.Update(hass.LiveEntity{ID: "light.missing", State: "on"})
	if f.entities.IsHAUnavailable("light.missing") {
		t.Fatalf("N-1: recovered entity stayed marked HA-unavailable")
	}
}
