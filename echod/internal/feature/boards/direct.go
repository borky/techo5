//go:build !dot

package boards

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/lib/dashdoc"
	"github.com/HuskerMinion/techo5/echod/internal/lib/safe"
)

const (
	directHTTPTimeout    = 2500 * time.Millisecond
	directMaxBody        = 64 * 1024
	directPresetsMaxBody = 256 * 1024
	directPollEvery      = 3 * time.Second
	directMetaTTL        = 60 * time.Second
	directPreviewWindow  = 30 * time.Second
)

// directAllowLoopbackForTest is flipped only by unit tests driving httptest.NewServer on 127.0.0.1.
var directAllowLoopbackForTest atomic.Bool

// directHub manages direct local-network HTTP light and switch bindings so local dashboards work
// seamlessly even when Home Assistant is down.
type directHub struct {
	mu           sync.Mutex
	bindings     map[string]dashdoc.DirectDevice // entityID -> direct config
	wledMeta     map[string]*wledCachedMeta      // baseURL -> cached effects/presets/info
	shellyV      map[string]int                  // baseURL -> 2 (Gen2 RPC) or 1 (Gen1)
	shellyComp   map[string]string               // baseURL+"#ch" -> "rgbw"|"rgb"|"light"|"switch"|"gen1-light"|"gen1-relay"
	assumedState map[string]string               // entityID -> "on"|"off" for HTTP devices without state_path
	assumedAt    map[string]time.Time            // timestamp when assumedState was recorded
	hybridAt     map[string]time.Time            // entityID -> last hybrid meta refresh while HA is healthy
	visible      bool
	previewUntil time.Time
	pokeCh       chan struct{}
	client       *http.Client
	store        *EntityStore
	onChange     func()
}

type wledCachedMeta struct {
	fetchedAt time.Time
	name      string
	hasCCT    bool
	effects   []string
	presets   []wledPreset
}

type wledPreset struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// DirectProbeResult summarizes a live direct-device probe for Browser Studio's Test button.
type DirectProbeResult struct {
	Online    bool     `json:"online"`
	Protocol  string   `json:"protocol"`
	Kind      string   `json:"kind"`
	Name      string   `json:"name,omitempty"`
	State     string   `json:"state,omitempty"`
	Effects   int      `json:"effects,omitempty"`
	Presets   int      `json:"presets,omitempty"`
	ColorMode []string `json:"color_modes,omitempty"`
	Error     string   `json:"error,omitempty"`
}

func newDirectHub(store *EntityStore, onChange func()) *directHub {
	dialer := &net.Dialer{Timeout: 1800 * time.Millisecond, KeepAlive: 15 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			// Filter to allowed private LAN IPs rather than rejecting the whole host when a .local
			// or LAN hostname returns both a private IPv4 and a link-local fe80:: / global IPv6.
			var allowed []net.IP
			var blockErr error
			for _, ip := range ips {
				if cerr := checkDirectIP(ip.IP); cerr == nil {
					allowed = append(allowed, ip.IP)
				} else if blockErr == nil {
					blockErr = cerr
				}
			}
			if len(allowed) == 0 {
				if blockErr != nil {
					return nil, blockErr
				}
				return nil, errors.New("direct device host resolved to no allowed LAN IP")
			}
			var lastErr error
			for _, ip := range allowed {
				conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if derr == nil {
					return conn, nil
				}
				lastErr = derr
			}
			return nil, lastErr
		},
		MaxIdleConns:        8,
		IdleConnTimeout:     20 * time.Second,
		DisableCompression:  false,
		TLSHandshakeTimeout: 2 * time.Second,
	}
	return &directHub{
		bindings:     map[string]dashdoc.DirectDevice{},
		wledMeta:     map[string]*wledCachedMeta{},
		shellyV:      map[string]int{},
		shellyComp:   map[string]string{},
		assumedState: map[string]string{},
		assumedAt:    map[string]time.Time{},
		hybridAt:     map[string]time.Time{},
		pokeCh:       make(chan struct{}, 1),
		client: &http.Client{
			Timeout:   directHTTPTimeout,
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		store:    store,
		onChange: onChange,
	}
}

// checkDirectIP strictly allows only private LAN addresses (RFC 1918 IPv4 and IPv6 ULA excluding
// cloud metadata fd00:ec2::254), blocking public IPs, link-local, loopback, NAT64, and multicast.
func checkDirectIP(ip net.IP) error {
	if ip == nil {
		return errors.New("invalid direct device IP")
	}
	if ip.IsLoopback() {
		if directAllowLoopbackForTest.Load() {
			return nil
		}
		return errors.New("loopback address is not allowed for direct devices")
	}
	if ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return errors.New("direct device address is not allowed")
	}
	if ip4 := ip.To4(); ip4 != nil {
		// Strictly allow RFC 1918 private LAN ranges only: 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16.
		if ip4[0] == 10 ||
			(ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31) ||
			(ip4[0] == 192 && ip4[1] == 168) {
			return nil
		}
		return errors.New("direct devices must use a private LAN address")
	}
	// IPv6: allow only ULA (fc00::/7), explicitly blocking AWS IPv6 metadata (fd00:ec2::254).
	if len(ip) == net.IPv6len && (ip[0]&0xfe) == 0xfc {
		if ip[0] == 0xfd && ip[1] == 0x00 && ip[2] == 0x0e && ip[3] == 0xc2 {
			return errors.New("cloud metadata address is not allowed")
		}
		return nil
	}
	return errors.New("direct devices must use a private LAN address")
}

func normalizeDirectBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("direct device URL is required")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid direct URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("direct URL must use http:// or https://")
	}
	host := u.Hostname()
	if host == "" {
		return "", errors.New("direct URL missing host")
	}
	if ip := net.ParseIP(host); ip != nil {
		if err := checkDirectIP(ip); err != nil {
			return "", err
		}
	} else {
		low := strings.ToLower(host)
		if (low == "localhost" || strings.HasSuffix(low, ".localhost")) && !directAllowLoopbackForTest.Load() {
			return "", errors.New("localhost is not allowed for direct devices")
		}
	}
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}

// SetBindings replaces the active direct-device bindings and pokes the poller if non-empty.
func (h *directHub) SetBindings(m map[string]dashdoc.DirectDevice) {
	h.mu.Lock()
	changed := len(m) != len(h.bindings)
	if !changed {
		for k, v := range m {
			if cur, ok := h.bindings[k]; !ok || cur != v {
				changed = true
				break
			}
		}
	}
	next := make(map[string]dashdoc.DirectDevice, len(m))
	for k, v := range m {
		next[k] = v
	}
	h.bindings = next
	h.mu.Unlock()
	if changed && len(next) > 0 {
		h.poke()
	}
}

func (h *directHub) Get(entityID string) (dashdoc.DirectDevice, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	d, ok := h.bindings[entityID]
	return d, ok
}

func (h *directHub) HasAny() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.bindings) > 0
}

func (h *directHub) SetVisible(v bool) {
	h.mu.Lock()
	was := h.visible
	h.visible = v
	has := len(h.bindings) > 0
	h.mu.Unlock()
	if v && !was && has {
		h.poke()
	}
}

func (h *directHub) NotePreview() {
	h.mu.Lock()
	h.previewUntil = time.Now().Add(directPreviewWindow)
	has := len(h.bindings) > 0
	h.mu.Unlock()
	if has {
		h.poke()
	}
}

func (h *directHub) shouldPoll() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.bindings) == 0 {
		return false
	}
	return h.visible || time.Now().Before(h.previewUntil)
}

func (h *directHub) poke() {
	select {
	case h.pokeCh <- struct{}{}:
	default:
	}
}

// Run polls active direct devices only while a local dashboard is visible on screen or recently
// previewed in Browser Studio, sleeping with zero network traffic while hidden.
func (h *directHub) Run(ctx context.Context) {
	ticker := time.NewTicker(directPollEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.pokeCh:
			if h.shouldPoll() {
				h.pollAll(ctx)
			}
		case <-ticker.C:
			if h.shouldPoll() {
				h.pollAll(ctx)
			}
		}
	}
}

func (h *directHub) pollAll(ctx context.Context) {
	h.mu.Lock()
	snap := make(map[string]dashdoc.DirectDevice, len(h.bindings))
	for k, v := range h.bindings {
		snap[k] = v
	}
	h.mu.Unlock()
	if len(snap) == 0 {
		return
	}
	// Limit concurrent polls to 4 so a board with many direct devices doesn't spike RAM/sockets.
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	var anyChanged bool
	var chMu sync.Mutex
	for eid, dd := range snap {
		eid, dd := eid, dd
		wg.Add(1)
		sem <- struct{}{}
		safe.Go("direct device poll", func() {
			defer wg.Done()
			defer func() { <-sem }()
			// For hybrid HA+direct entities while HA itself is connected and reporting this entity
			// healthy (not HA-unavailable), skip frequent 3s LAN polling and only refresh WLED
			// presets metadata once every 60s.
			haHealthy := !dashdoc.IsDirectVirtualEntity(eid) && h.store.Connected() && !h.store.IsHAUnavailable(eid)
			if haHealthy {
				if prev, ok := h.store.Get(eid); ok && prev.Confirmed {
					if dd.Protocol != "wled" {
						return
					}
					h.mu.Lock()
					last := h.hybridAt[eid]
					if !last.IsZero() && time.Since(last) < directMetaTTL {
						h.mu.Unlock()
						return
					}
					h.hybridAt[eid] = time.Now()
					h.mu.Unlock()
				}
			}
			rec, err := h.pollOne(ctx, eid, dd)
			if err != nil {
				// Only mark unavailable for standalone direct entities; HA-backed fallbacks keep HA state.
				if dashdoc.IsDirectVirtualEntity(eid) {
					prev, existed := h.store.Get(eid)
					if !existed || prev.State != "unavailable" {
						attrs := map[string]any{
							"direct_protocol": dd.Protocol,
							"direct_online":   false,
						}
						if dd.Name != "" {
							attrs["friendly_name"] = dd.Name
						}
						h.store.UpdateDirect(EntityRecord{
							EntityID:   eid,
							State:      "unavailable",
							Attributes: attrs,
						})
						chMu.Lock()
						anyChanged = true
						chMu.Unlock()
					}
				}
				return
			}
			// If HA is currently connected and healthy for this entity, store direct WLED metadata
			// in EntityStore's separate overlay map without overwriting HA state/attributes.
			if !dashdoc.IsDirectVirtualEntity(eid) && h.store.Connected() && !h.store.IsHAUnavailable(eid) {
				if prev, ok := h.store.Get(eid); ok && prev.Confirmed {
					if h.mergeDirectMetadata(eid, dd, rec) {
						chMu.Lock()
						anyChanged = true
						chMu.Unlock()
					}
					return
				}
			}
			if h.store.UpdateDirect(rec) {
				chMu.Lock()
				anyChanged = true
				chMu.Unlock()
			}
		})
	}
	wg.Wait()
	if anyChanged && h.onChange != nil {
		h.onChange()
	}
}

// Call dispatches a Home Assistant-style light/switch service directly to the bound LAN device.
func (h *directHub) Call(ctx context.Context, entityID, domain, service string, data map[string]any) error {
	dd, ok := h.Get(entityID)
	if !ok {
		return errors.New("no direct device binding for " + entityID)
	}
	base, err := normalizeDirectBaseURL(dd.URL)
	if err != nil {
		return err
	}
	cur, _ := h.store.Get(entityID)
	switch dd.Protocol {
	case "wled":
		err = h.callWLED(ctx, base, dd, cur, service, data)
	case "shelly":
		err = h.callShelly(ctx, base, dd, cur, service, data)
	case "tasmota":
		err = h.callTasmota(ctx, base, dd, cur, service, data)
	case "http":
		err = h.callGenericHTTP(ctx, entityID, base, dd, cur, service, data)
	default:
		return fmt.Errorf("unsupported direct protocol %q", dd.Protocol)
	}
	if err != nil {
		return err
	}
	// Immediately refresh live state from the device so the UI snaps into sync.
	safe.Go("direct post-call poll", func() {
		pctx, cancel := context.WithTimeout(context.Background(), directHTTPTimeout)
		defer cancel()
		if rec, perr := h.pollOne(pctx, entityID, dd); perr == nil {
			// When HA is connected and healthy for this hybrid entity (e.g. direct WLED preset tap
			// while HA manages the entity), merge only direct metadata so HA's friendly_name and
			// supported_features are preserved intact.
			if !dashdoc.IsDirectVirtualEntity(entityID) && h.store.Connected() && !h.store.IsHAUnavailable(entityID) {
				if prev, ok := h.store.Get(entityID); ok && prev.Confirmed {
					h.mergeDirectMetadata(entityID, dd, rec)
					if h.onChange != nil {
						h.onChange()
					}
					return
				}
			}
			h.store.UpdateDirect(rec)
			if h.onChange != nil {
				h.onChange()
			}
		}
	})
	return nil
}

func (h *directHub) mergeDirectMetadata(eid string, dd dashdoc.DirectDevice, rec EntityRecord) bool {
	extra := map[string]any{
		"direct_protocol": dd.Protocol,
		"direct_online":   true,
	}
	if pl, ok := rec.Attributes["preset_list"]; ok {
		extra["preset_list"] = pl
	}
	if ps, ok := rec.Attributes["preset"]; ok {
		extra["preset"] = ps
	}
	if pid, ok := rec.Attributes["preset_id"]; ok {
		extra["preset_id"] = pid
	}
	return h.store.MergeDirectAttrs(eid, extra)
}

// Probe tests a direct device URL and returns discovered capabilities for Browser Studio.
func (h *directHub) Probe(ctx context.Context, dd dashdoc.DirectDevice) DirectProbeResult {
	res := DirectProbeResult{Protocol: dd.Protocol, Kind: dd.Kind}
	rec, err := h.pollOne(ctx, dd.VirtualEntityID(), dd)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Online = true
	res.State = rec.State
	if name, _ := rec.Attributes["friendly_name"].(string); name != "" {
		res.Name = name
	}
	if modes, ok := rec.Attributes["supported_color_modes"].([]any); ok {
		for _, m := range modes {
			if s, ok := m.(string); ok {
				res.ColorMode = append(res.ColorMode, s)
			}
		}
	}
	if effs, ok := rec.Attributes["effect_list"].([]any); ok {
		res.Effects = len(effs)
	}
	if ps, ok := rec.Attributes["preset_list"].([]any); ok {
		res.Presets = len(ps)
	}
	return res
}

func (h *directHub) pollOne(ctx context.Context, entityID string, dd dashdoc.DirectDevice) (EntityRecord, error) {
	base, err := normalizeDirectBaseURL(dd.URL)
	if err != nil {
		return EntityRecord{}, err
	}
	switch dd.Protocol {
	case "wled":
		return h.pollWLED(ctx, entityID, base, dd)
	case "shelly":
		return h.pollShelly(ctx, entityID, base, dd)
	case "tasmota":
		return h.pollTasmota(ctx, entityID, base, dd)
	case "http":
		return h.pollGenericHTTP(ctx, entityID, base, dd)
	default:
		return EntityRecord{}, fmt.Errorf("unsupported protocol %q", dd.Protocol)
	}
}

func (h *directHub) doJSON(ctx context.Context, method, fullURL, token string, body any) ([]byte, int, error) {
	return h.doJSONLimit(ctx, method, fullURL, token, body, directMaxBody)
}

func (h *directHub) doJSONLimit(ctx context.Context, method, fullURL, token string, body any, maxBytes int64) ([]byte, int, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, rdr)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		return data, resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return data, resp.StatusCode, nil
}

// --- WLED Driver (/json/state, /json/info, /json/eff, /presets.json) ---

func (h *directHub) ensureWLEDMeta(ctx context.Context, base, token string) *wledCachedMeta {
	h.mu.Lock()
	meta := h.wledMeta[base]
	if meta != nil && time.Since(meta.fetchedAt) < directMetaTTL {
		h.mu.Unlock()
		return meta
	}
	h.mu.Unlock()

	fresh := &wledCachedMeta{fetchedAt: time.Now()}
	if raw, _, err := h.doJSON(ctx, http.MethodGet, base+"/json/info", token, nil); err == nil {
		var info struct {
			Name string `json:"name"`
			LEDs struct {
				CCT any `json:"cct"` // WLED 0.14+/0.15 sends numeric bitmask (0 or 1/4); older builds may send bool
			} `json:"leds"`
		}
		if json.Unmarshal(raw, &info) == nil {
			fresh.name = info.Name
			switch cv := info.LEDs.CCT.(type) {
			case bool:
				fresh.hasCCT = cv
			case float64:
				fresh.hasCCT = cv > 0
			}
		}
	}
	if raw, _, err := h.doJSON(ctx, http.MethodGet, base+"/json/eff", token, nil); err == nil {
		var effs []string
		if json.Unmarshal(raw, &effs) == nil {
			fresh.effects = effs
		}
	}
	if raw, _, err := h.doJSONLimit(ctx, http.MethodGet, base+"/presets.json", token, nil, directPresetsMaxBody); err == nil {
		var pm map[string]map[string]any
		if json.Unmarshal(raw, &pm) == nil {
			for k, v := range pm {
				id, err := strconv.Atoi(k)
				if err != nil || id <= 0 {
					continue
				}
				name, _ := v["n"].(string)
				name = strings.TrimSpace(name)
				if name == "" {
					name = fmt.Sprintf("Preset %d", id)
				}
				fresh.presets = append(fresh.presets, wledPreset{ID: id, Name: name})
			}
			sort.Slice(fresh.presets, func(i, j int) bool { return fresh.presets[i].ID < fresh.presets[j].ID })
		}
	}
	h.mu.Lock()
	h.wledMeta[base] = fresh
	h.mu.Unlock()
	return fresh
}

func (h *directHub) pollWLED(ctx context.Context, entityID, base string, dd dashdoc.DirectDevice) (EntityRecord, error) {
	raw, _, err := h.doJSON(ctx, http.MethodGet, base+"/json/state", dd.Token, nil)
	if err != nil {
		return EntityRecord{}, err
	}
	var st struct {
		On  bool `json:"on"`
		Bri int  `json:"bri"`
		PS  int  `json:"ps"`
		Seg []struct {
			ID  int     `json:"id"`
			On  *bool   `json:"on"`
			Bri *int    `json:"bri"`
			FX  int     `json:"fx"`
			CCT int     `json:"cct"`
			Col [][]int `json:"col"`
		} `json:"seg"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return EntityRecord{}, err
	}
	meta := h.ensureWLEDMeta(ctx, base, dd.Token)

	on := st.On
	bri := st.Bri
	fxIdx := 0
	cct := -1
	var rgb []int
	// Look up segment by its explicit WLED segment ID (WLED omits inactive segments from the array).
	matchedSeg := -1
	for i := range st.Seg {
		if st.Seg[i].ID == dd.Channel {
			matchedSeg = i
			break
		}
	}
	if matchedSeg < 0 && dd.Channel == 0 && len(st.Seg) > 0 {
		matchedSeg = 0
	}
	if matchedSeg >= 0 {
		seg := st.Seg[matchedSeg]
		if seg.On != nil && dd.Channel > 0 {
			on = st.On && *seg.On
		}
		if seg.Bri != nil && dd.Channel > 0 {
			bri = *seg.Bri
		}
		fxIdx = seg.FX
		if seg.CCT >= 0 {
			cct = seg.CCT
		}
		if len(seg.Col) > 0 && len(seg.Col[0]) >= 3 {
			rgb = seg.Col[0][:3]
		}
	}

	stateStr := "off"
	if on {
		stateStr = "on"
	}
	name := dd.Name
	if name == "" && meta != nil && meta.name != "" {
		name = meta.name
	}
	if name == "" {
		name = "WLED"
	}

	modes := []any{"rgb"}
	if meta != nil && meta.hasCCT {
		modes = append(modes, "color_temp")
	}
	attrs := map[string]any{
		"friendly_name":         name,
		"brightness":            bri,
		"supported_color_modes": modes,
		"direct_protocol":       "wled",
		"direct_online":         true,
	}
	if len(rgb) == 3 {
		attrs["rgb_color"] = []any{rgb[0], rgb[1], rgb[2]}
		hue, sat := rgbToHS(rgb[0], rgb[1], rgb[2])
		attrs["hs_color"] = []any{hue, sat}
	}
	if meta != nil && meta.hasCCT {
		attrs["min_color_temp_kelvin"] = 2000
		attrs["max_color_temp_kelvin"] = 6500
		if cct >= 0 {
			k := 2000 + int(math.Round(float64(min(max(cct, 0), 255))/255.0*4500.0))
			attrs["color_temp_kelvin"] = k
		}
	}
	if meta != nil && len(meta.effects) > 0 {
		if fxIdx >= 0 && fxIdx < len(meta.effects) {
			attrs["effect"] = meta.effects[fxIdx]
		}
		// Keep a responsive list of effects (up to 32) for the popup chip picker.
		lim := min(len(meta.effects), 32)
		el := make([]any, 0, lim)
		for i := 0; i < lim; i++ {
			el = append(el, meta.effects[i])
		}
		attrs["effect_list"] = el
	}
	if meta != nil && len(meta.presets) > 0 {
		pl := make([]any, 0, len(meta.presets))
		for _, p := range meta.presets {
			pl = append(pl, map[string]any{"id": p.ID, "name": p.Name})
			if p.ID == st.PS {
				attrs["preset"] = p.Name
				attrs["preset_id"] = p.ID
			}
		}
		attrs["preset_list"] = pl
	}
	return EntityRecord{
		EntityID:   entityID,
		State:      stateStr,
		Attributes: attrs,
	}, nil
}

func (h *directHub) callWLED(ctx context.Context, base string, dd dashdoc.DirectDevice, cur EntityRecord, service string, data map[string]any) error {
	payload := map[string]any{}
	seg := map[string]any{"id": dd.Channel}
	segDirty := false

	switch service {
	case "turn_off":
		if dd.Channel > 0 {
			seg["on"] = false
			segDirty = true
		} else {
			payload["on"] = false
		}
	case "toggle":
		nextOn := cur.State != "on"
		if dd.Channel > 0 {
			seg["on"] = nextOn
			segDirty = true
		} else {
			payload["on"] = nextOn
		}
	case "turn_on":
		payload["on"] = true
		if dd.Channel > 0 {
			seg["on"] = true
			segDirty = true
		}
		if bri, ok := directIntParam(data, "brightness"); ok {
			bri = min(max(bri, 0), 255)
			if dd.Channel > 0 {
				seg["bri"] = bri
				segDirty = true
			} else {
				payload["bri"] = bri
			}
		} else if pct, ok := directFloatParam(data, "brightness_pct"); ok {
			bri := min(max(int(math.Round(pct*2.55)), 0), 255)
			if dd.Channel > 0 {
				seg["bri"] = bri
				segDirty = true
			} else {
				payload["bri"] = bri
			}
		}
		if rgb, ok := directRGBParam(data); ok {
			seg["col"] = [][]int{{rgb[0], rgb[1], rgb[2]}}
			segDirty = true
		} else if hs, ok := directHSParam(data); ok {
			r, g, b := hsToRGBInt(hs[0], hs[1])
			seg["col"] = [][]int{{r, g, b}}
			segDirty = true
		}
		if k, ok := directFloatParam(data, "color_temp_kelvin"); ok && k > 0 {
			frac := clampFloat((k-2000.0)/4500.0, 0, 1)
			seg["cct"] = int(math.Round(frac * 255.0))
			// Also set approximate warm/cool RGB so non-CCT RGB strips respond smoothly too!
			r, g, b := kelvinToRGBInt(k)
			seg["col"] = [][]int{{r, g, b}}
			segDirty = true
		}
		if eff, ok := data["effect"].(string); ok && eff != "" {
			meta := h.ensureWLEDMeta(ctx, base, dd.Token)
			if meta != nil {
				for idx, name := range meta.effects {
					if strings.EqualFold(name, eff) {
						seg["fx"] = idx
						segDirty = true
						break
					}
				}
			}
		}
		if pid, ok := directIntParam(data, "preset_id"); ok && pid > 0 {
			payload["ps"] = pid
		} else if pname, ok := data["preset"].(string); ok && pname != "" {
			meta := h.ensureWLEDMeta(ctx, base, dd.Token)
			if meta != nil {
				for _, p := range meta.presets {
					if strings.EqualFold(p.Name, pname) {
						payload["ps"] = p.ID
						break
					}
				}
			}
		}
	default:
		return fmt.Errorf("wled: unsupported service %q", service)
	}
	if segDirty {
		payload["seg"] = []any{seg}
	}
	_, _, err := h.doJSON(ctx, http.MethodPost, base+"/json/state", dd.Token, payload)
	return err
}

// --- Shelly Driver (Gen2+/Plus/Pro RPC with automatic Gen1 fallback) ---

func (h *directHub) pollShelly(ctx context.Context, entityID, base string, dd dashdoc.DirectDevice) (EntityRecord, error) {
	h.mu.Lock()
	ver := h.shellyV[base]
	h.mu.Unlock()

	if ver != 1 {
		if rec, err := h.pollShellyGen2(ctx, entityID, base, dd); err == nil {
			h.mu.Lock()
			h.shellyV[base] = 2
			h.mu.Unlock()
			return rec, nil
		}
	}
	rec, err := h.pollShellyGen1(ctx, entityID, base, dd)
	if err == nil {
		h.mu.Lock()
		h.shellyV[base] = 1
		h.mu.Unlock()
		return rec, nil
	}
	return EntityRecord{}, err
}

func (h *directHub) pollShellyGen2(ctx context.Context, entityID, base string, dd dashdoc.DirectDevice) (EntityRecord, error) {
	raw, _, err := h.doJSON(ctx, http.MethodGet, base+"/rpc/Shelly.GetStatus", dd.Token, nil)
	if err != nil {
		return EntityRecord{}, err
	}
	var status map[string]map[string]any
	if err := json.Unmarshal(raw, &status); err != nil {
		return EntityRecord{}, err
	}
	ch := dd.Channel
	candidates := []string{fmt.Sprintf("light:%d", ch), fmt.Sprintf("rgb:%d", ch), fmt.Sprintf("rgbw:%d", ch), fmt.Sprintf("switch:%d", ch)}
	if dd.Kind == "switch" {
		candidates = []string{fmt.Sprintf("switch:%d", ch), fmt.Sprintf("light:%d", ch)}
	}
	var comp map[string]any
	compKind := ""
	for _, k := range candidates {
		if m, ok := status[k]; ok {
			comp = m
			compKind = strings.SplitN(k, ":", 2)[0]
			break
		}
	}
	if comp == nil {
		return EntityRecord{}, errors.New("shelly gen2 component not found")
	}
	compKey := fmt.Sprintf("%s#%d", base, ch)
	h.mu.Lock()
	h.shellyComp[compKey] = compKind
	h.mu.Unlock()
	on, _ := comp["output"].(bool)
	state := "off"
	if on {
		state = "on"
	}
	name := dd.Name
	if name == "" {
		name = fmt.Sprintf("Shelly %s %d", compKind, ch)
	}
	attrs := map[string]any{
		"friendly_name":   name,
		"direct_protocol": "shelly",
		"direct_online":   true,
	}
	if p, ok := asFloatAny(comp["apower"]); ok {
		attrs["power_w"] = math.Round(p*10) / 10
	}
	var modes []any
	if briPct, ok := asFloatAny(comp["brightness"]); ok {
		attrs["brightness"] = min(max(int(math.Round(briPct*2.55)), 0), 255)
		modes = append(modes, "brightness")
	}
	if rgbRaw, ok := comp["rgb"].([]any); ok && len(rgbRaw) >= 3 {
		r, _ := asFloatAny(rgbRaw[0])
		g, _ := asFloatAny(rgbRaw[1])
		b, _ := asFloatAny(rgbRaw[2])
		attrs["rgb_color"] = []any{int(r), int(g), int(b)}
		hue, sat := rgbToHS(int(r), int(g), int(b))
		attrs["hs_color"] = []any{hue, sat}
		modes = []any{"rgb"}
	}
	if len(modes) > 0 {
		attrs["supported_color_modes"] = modes
	}
	return EntityRecord{EntityID: entityID, State: state, Attributes: attrs}, nil
}

func (h *directHub) pollShellyGen1(ctx context.Context, entityID, base string, dd dashdoc.DirectDevice) (EntityRecord, error) {
	raw, _, err := h.doJSON(ctx, http.MethodGet, base+"/status", dd.Token, nil)
	if err != nil {
		return EntityRecord{}, err
	}
	var st struct {
		Lights []struct {
			IsOn       bool `json:"ison"`
			Brightness int  `json:"brightness"`
			Red        int  `json:"red"`
			Green      int  `json:"green"`
			Blue       int  `json:"blue"`
			Temp       int  `json:"temp"`
			Mode       string
		} `json:"lights"`
		Relays []struct {
			IsOn bool `json:"ison"`
		} `json:"relays"`
		Meters []struct {
			Power float64 `json:"power"`
		} `json:"meters"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return EntityRecord{}, err
	}
	name := dd.Name
	if name == "" {
		name = "Shelly"
	}
	attrs := map[string]any{
		"friendly_name":   name,
		"direct_protocol": "shelly",
		"direct_online":   true,
	}
	if dd.Channel < len(st.Meters) {
		attrs["power_w"] = math.Round(st.Meters[dd.Channel].Power*10) / 10
	}
	compKey := fmt.Sprintf("%s#%d", base, dd.Channel)
	if dd.Kind != "switch" && dd.Channel < len(st.Lights) {
		h.mu.Lock()
		h.shellyComp[compKey] = "gen1-light"
		h.mu.Unlock()
		l := st.Lights[dd.Channel]
		state := "off"
		if l.IsOn {
			state = "on"
		}
		attrs["brightness"] = min(max(int(math.Round(float64(l.Brightness)*2.55)), 0), 255)
		modes := []any{"brightness"}
		if l.Red > 0 || l.Green > 0 || l.Blue > 0 || l.Mode == "color" {
			attrs["rgb_color"] = []any{l.Red, l.Green, l.Blue}
			hue, sat := rgbToHS(l.Red, l.Green, l.Blue)
			attrs["hs_color"] = []any{hue, sat}
			modes = []any{"rgb"}
		}
		if l.Temp > 0 {
			attrs["color_temp_kelvin"] = l.Temp
			attrs["min_color_temp_kelvin"] = 2700
			attrs["max_color_temp_kelvin"] = 6500
			modes = append(modes, "color_temp")
		}
		attrs["supported_color_modes"] = modes
		return EntityRecord{EntityID: entityID, State: state, Attributes: attrs}, nil
	}
	if dd.Channel < len(st.Relays) {
		h.mu.Lock()
		h.shellyComp[compKey] = "gen1-relay"
		h.mu.Unlock()
		state := "off"
		if st.Relays[dd.Channel].IsOn {
			state = "on"
		}
		return EntityRecord{EntityID: entityID, State: state, Attributes: attrs}, nil
	}
	return EntityRecord{}, errors.New("shelly channel not found")
}

func (h *directHub) callShelly(ctx context.Context, base string, dd dashdoc.DirectDevice, cur EntityRecord, service string, data map[string]any) error {
	compKey := fmt.Sprintf("%s#%d", base, dd.Channel)
	h.mu.Lock()
	ver := h.shellyV[base]
	compKind := h.shellyComp[compKey]
	h.mu.Unlock()
	// If Shelly generation/component has never been probed (e.g., hybrid HA entity whose first
	// fallback tap fires after HA drops), probe once now so Gen2 RGBW and Gen1 relays route right.
	if compKind == "" {
		_, _ = h.pollShelly(ctx, "", base, dd)
		h.mu.Lock()
		ver = h.shellyV[base]
		compKind = h.shellyComp[compKey]
		h.mu.Unlock()
	}
	nextOn := service == "turn_on" || (service == "toggle" && cur.State != "on")

	if ver != 1 {
		method := "Switch.Set"
		switch compKind {
		case "rgbw":
			method = "RGBW.Set"
		case "rgb":
			method = "RGB.Set"
		case "light":
			method = "Light.Set"
		case "switch":
			method = "Switch.Set"
		default:
			if dd.Kind == "light" {
				if _, hasRGB := directRGBParam(data); hasRGB {
					method = "RGB.Set"
				} else if _, hasHS := directHSParam(data); hasHS {
					method = "RGB.Set"
				} else {
					method = "Light.Set"
				}
			}
		}
		body := map[string]any{"id": dd.Channel, "on": nextOn}
		if method != "Switch.Set" {
			if bri, ok := directIntParam(data, "brightness"); ok {
				body["brightness"] = min(max(int(math.Round(float64(bri)/2.55)), 0), 100)
			} else if pct, ok := directFloatParam(data, "brightness_pct"); ok {
				body["brightness"] = min(max(int(math.Round(pct)), 0), 100)
			}
			if method == "RGB.Set" || method == "RGBW.Set" {
				if rgb, ok := directRGBParam(data); ok {
					body["rgb"] = []int{rgb[0], rgb[1], rgb[2]}
				} else if hs, ok := directHSParam(data); ok {
					r, g, b := hsToRGBInt(hs[0], hs[1])
					body["rgb"] = []int{r, g, b}
				}
			}
		}
		if _, _, err := h.doJSON(ctx, http.MethodPost, base+"/rpc/"+method, dd.Token, body); err == nil {
			return nil
		} else if method == "Light.Set" {
			// Many Shelly plugs/relays expose Switch.Set even when mapped as a light tile.
			if _, _, err2 := h.doJSON(ctx, http.MethodPost, base+"/rpc/Switch.Set", dd.Token, map[string]any{"id": dd.Channel, "on": nextOn}); err2 == nil {
				return nil
			}
		}
	}

	// Gen1 fallback — respect the discovered component kind (relay vs light) so Gen1 relays bound as
	// lights hit /relay/N instead of 404ing on /light/N.
	turn := "off"
	if nextOn {
		turn = "on"
	}
	q := url.Values{"turn": {turn}}
	useLight := compKind == "gen1-light" || (compKind == "" && dd.Kind == "light")
	path := fmt.Sprintf("/relay/%d", dd.Channel)
	if useLight {
		path = fmt.Sprintf("/light/%d", dd.Channel)
		if bri, ok := directIntParam(data, "brightness"); ok {
			q.Set("brightness", strconv.Itoa(min(max(int(math.Round(float64(bri)/2.55)), 0), 100)))
		}
		if rgb, ok := directRGBParam(data); ok {
			q.Set("red", strconv.Itoa(rgb[0]))
			q.Set("green", strconv.Itoa(rgb[1]))
			q.Set("blue", strconv.Itoa(rgb[2]))
		} else if hs, ok := directHSParam(data); ok {
			r, g, b := hsToRGBInt(hs[0], hs[1])
			q.Set("red", strconv.Itoa(r))
			q.Set("green", strconv.Itoa(g))
			q.Set("blue", strconv.Itoa(b))
		}
		if k, ok := directFloatParam(data, "color_temp_kelvin"); ok && k > 0 {
			q.Set("temp", strconv.Itoa(int(math.Round(k))))
		}
	}
	_, _, err := h.doJSON(ctx, http.MethodGet, base+path+"?"+q.Encode(), dd.Token, nil)
	return err
}

// --- Tasmota Driver (/cm?cmnd=...) ---

func (h *directHub) pollTasmota(ctx context.Context, entityID, base string, dd dashdoc.DirectDevice) (EntityRecord, error) {
	raw, _, err := h.doJSON(ctx, http.MethodGet, base+"/cm?cmnd=Status%2011", dd.Token, nil)
	if err != nil {
		return EntityRecord{}, err
	}
	var resp struct {
		STS map[string]any `json:"StatusSTS"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.STS == nil {
		return EntityRecord{}, errors.New("tasmota status unreadable")
	}
	pwrKey := "POWER"
	if dd.Channel > 0 {
		pwrKey = fmt.Sprintf("POWER%d", dd.Channel+1)
	}
	pwr, _ := resp.STS[pwrKey].(string)
	if pwr == "" {
		pwr, _ = resp.STS["POWER1"].(string)
	}
	state := "off"
	if strings.EqualFold(pwr, "ON") {
		state = "on"
	}
	name := dd.Name
	if name == "" {
		name = "Tasmota"
	}
	attrs := map[string]any{
		"friendly_name":   name,
		"direct_protocol": "tasmota",
		"direct_online":   true,
	}
	var modes []any
	if dim, ok := asFloatAny(resp.STS["Dimmer"]); ok {
		attrs["brightness"] = min(max(int(math.Round(dim*2.55)), 0), 255)
		modes = append(modes, "brightness")
	}
	if colHex, ok := resp.STS["Color"].(string); ok && len(colHex) >= 6 {
		if r, g, b, ok := parseHexRGB(colHex[:6]); ok {
			attrs["rgb_color"] = []any{r, g, b}
			hue, sat := rgbToHS(r, g, b)
			attrs["hs_color"] = []any{hue, sat}
			modes = []any{"rgb"}
		}
	}
	if ct, ok := asFloatAny(resp.STS["CT"]); ok && ct >= 153 && ct <= 500 {
		attrs["color_temp_kelvin"] = int(math.Round(1_000_000.0 / ct))
		attrs["min_color_temp_kelvin"] = 2000
		attrs["max_color_temp_kelvin"] = 6500
		modes = append(modes, "color_temp")
	}
	if len(modes) > 0 {
		attrs["supported_color_modes"] = modes
	}
	return EntityRecord{EntityID: entityID, State: state, Attributes: attrs}, nil
}

func (h *directHub) callTasmota(ctx context.Context, base string, dd dashdoc.DirectDevice, cur EntityRecord, service string, data map[string]any) error {
	chSuffix := ""
	if dd.Channel > 0 {
		chSuffix = strconv.Itoa(dd.Channel + 1)
	}
	var cmds []string
	switch service {
	case "turn_off":
		cmds = append(cmds, "Power"+chSuffix+" OFF")
	case "toggle":
		cmds = append(cmds, "Power"+chSuffix+" TOGGLE")
	case "turn_on":
		cmds = append(cmds, "Power"+chSuffix+" ON")
		if bri, ok := directIntParam(data, "brightness"); ok {
			cmds = append(cmds, fmt.Sprintf("Dimmer %d", min(max(int(math.Round(float64(bri)/2.55)), 0), 100)))
		} else if pct, ok := directFloatParam(data, "brightness_pct"); ok {
			cmds = append(cmds, fmt.Sprintf("Dimmer %d", min(max(int(math.Round(pct)), 0), 100)))
		}
		if rgb, ok := directRGBParam(data); ok {
			// Color2 updates RGB without resetting Tasmota's current Dimmer brightness.
			cmds = append(cmds, fmt.Sprintf("Color2 #%02X%02X%02X", rgb[0], rgb[1], rgb[2]))
		} else if hs, ok := directHSParam(data); ok {
			r, g, b := hsToRGBInt(hs[0], hs[1])
			cmds = append(cmds, fmt.Sprintf("Color2 #%02X%02X%02X", r, g, b))
		}
		if k, ok := directFloatParam(data, "color_temp_kelvin"); ok && k >= 2000 && k <= 6500 {
			mired := min(max(int(math.Round(1_000_000.0/k)), 153), 500)
			cmds = append(cmds, fmt.Sprintf("CT %d", mired))
		}
	default:
		return fmt.Errorf("tasmota: unsupported service %q", service)
	}
	cmnd := cmds[0]
	if len(cmds) > 1 {
		cmnd = "Backlog " + strings.Join(cmds, "; ")
	}
	_, _, err := h.doJSON(ctx, http.MethodGet, base+"/cm?cmnd="+url.QueryEscape(cmnd), dd.Token, nil)
	return err
}

// --- Generic HTTP JSON/Endpoint Driver ---

// resolveAssumedState returns the freshest assumed on/off state for an HTTP device without a
// readable state endpoint, preferring HA's last confirmed state whenever HA reported more
// recently than our last direct HTTP call (preventing stale assumed state across outages).
func (h *directHub) resolveAssumedState(entityID string) string {
	haSt, haAt := h.store.HALastStateAt(entityID)
	h.mu.Lock()
	assumed := h.assumedState[entityID]
	aAt := h.assumedAt[entityID]
	if (haSt == "on" || haSt == "off") && !haAt.IsZero() && (assumed == "" || haAt.After(aAt)) {
		delete(h.assumedState, entityID)
		delete(h.assumedAt, entityID)
		h.mu.Unlock()
		return haSt
	}
	h.mu.Unlock()
	if assumed != "" {
		return assumed
	}
	if haSt == "on" || haSt == "off" {
		return haSt
	}
	return ""
}

func (h *directHub) pollGenericHTTP(ctx context.Context, entityID, base string, dd dashdoc.DirectDevice) (EntityRecord, error) {
	name := dd.Name
	if name == "" {
		name = "HTTP Device"
	}
	attrs := map[string]any{
		"friendly_name":   name,
		"direct_protocol": "http",
		"direct_online":   true,
	}
	// When no state_path is configured and the device uses separate on/off paths, preserve assumed state
	// (seeded from the freshest HA state on hybrid entities) so toggles cleanly alternate /on and /off.
	if dd.StatePath == "" && (dd.OnPath != "" || dd.OffPath != "") {
		st := h.resolveAssumedState(entityID)
		if st == "" {
			st = "off"
		}
		attrs["assumed_state"] = true
		return EntityRecord{EntityID: entityID, State: st, Attributes: attrs}, nil
	}
	target := base
	if dd.StatePath != "" {
		if strings.HasPrefix(dd.StatePath, "/") {
			target = base + dd.StatePath
		} else {
			target = base + "/" + dd.StatePath
		}
	}
	raw, _, err := h.doJSON(ctx, http.MethodGet, target, dd.Token, nil)
	if err != nil {
		return EntityRecord{}, err
	}
	var m map[string]any
	state := ""
	if json.Unmarshal(raw, &m) == nil && m != nil {
		if on, ok := m["on"].(bool); ok {
			if on {
				state = "on"
			} else {
				state = "off"
			}
		} else if s, ok := m["state"].(string); ok {
			if strings.EqualFold(s, "on") || s == "1" || strings.EqualFold(s, "true") {
				state = "on"
			} else if strings.EqualFold(s, "off") || s == "0" || strings.EqualFold(s, "false") {
				state = "off"
			}
		} else if p, ok := m["power"].(bool); ok {
			if p {
				state = "on"
			} else {
				state = "off"
			}
		}
		if bri, ok := asFloatAny(m["brightness"]); ok {
			attrs["brightness"] = min(max(int(math.Round(bri)), 0), 255)
			attrs["supported_color_modes"] = []any{"brightness"}
		} else if bri, ok := asFloatAny(m["bri"]); ok {
			attrs["brightness"] = min(max(int(math.Round(bri)), 0), 255)
			attrs["supported_color_modes"] = []any{"brightness"}
		}
	} else {
		txt := strings.TrimSpace(strings.ToLower(string(raw)))
		if txt == "on" || txt == "1" || txt == "true" {
			state = "on"
		} else if txt == "off" || txt == "0" || txt == "false" {
			state = "off"
		}
	}
	if state == "" {
		state = h.resolveAssumedState(entityID)
		if state == "" {
			state = "off"
		}
	}
	return EntityRecord{EntityID: entityID, State: state, Attributes: attrs}, nil
}

func (h *directHub) callGenericHTTP(ctx context.Context, entityID, base string, dd dashdoc.DirectDevice, cur EntityRecord, service string, data map[string]any) error {
	curSt := cur.State
	if dd.StatePath == "" {
		if st := h.resolveAssumedState(entityID); st != "" {
			curSt = st
		}
	} else if curSt != "on" && curSt != "off" {
		if st := h.resolveAssumedState(entityID); st != "" {
			curSt = st
		}
	}

	nextOn := service == "turn_on" || (service == "toggle" && curSt != "on")
	nextStateStr := "off"
	if nextOn {
		nextStateStr = "on"
	}
	method := dd.Method
	if method != http.MethodGet && method != http.MethodPost && method != http.MethodPut {
		method = http.MethodPost
	}
	var err error
	if nextOn && dd.OnPath != "" {
		p := dd.OnPath
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		_, _, err = h.doJSON(ctx, method, base+p, dd.Token, nil)
	} else if !nextOn && dd.OffPath != "" {
		p := dd.OffPath
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		_, _, err = h.doJSON(ctx, method, base+p, dd.Token, nil)
	} else {
		body := map[string]any{"on": nextOn}
		if bri, ok := directIntParam(data, "brightness"); ok {
			body["brightness"] = bri
		}
		if rgb, ok := directRGBParam(data); ok {
			body["rgb_color"] = []int{rgb[0], rgb[1], rgb[2]}
		} else if hs, ok := directHSParam(data); ok {
			r, g, b := hsToRGBInt(hs[0], hs[1])
			body["rgb_color"] = []int{r, g, b}
		}
		_, _, err = h.doJSON(ctx, method, base, dd.Token, body)
	}
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.assumedState[entityID] = nextStateStr
	h.assumedAt[entityID] = h.store.now()
	h.mu.Unlock()
	if dd.StatePath == "" {
		attrs := copyAttrMap(cur.Attributes)
		attrs["direct_protocol"] = "http"
		attrs["direct_online"] = true
		attrs["assumed_state"] = true
		h.store.UpdateDirect(EntityRecord{EntityID: entityID, State: nextStateStr, Attributes: attrs})
		if h.onChange != nil {
			h.onChange()
		}
	}
	return nil
}

// --- Parameter & Color Helpers ---

func copyAttrMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+4)
	for k, v := range m {
		out[k] = v
	}
	return out
}

func asFloatAny(v any) (float64, bool) {
	switch tv := v.(type) {
	case float64:
		return tv, true
	case int:
		return float64(tv), true
	case int64:
		return float64(tv), true
	case json.Number:
		f, err := tv.Float64()
		return f, err == nil
	}
	return 0, false
}

func directIntParam(data map[string]any, key string) (int, bool) {
	if data == nil {
		return 0, false
	}
	f, ok := asFloatAny(data[key])
	if !ok {
		return 0, false
	}
	return int(math.Round(f)), true
}

func directFloatParam(data map[string]any, key string) (float64, bool) {
	if data == nil {
		return 0, false
	}
	return asFloatAny(data[key])
}

func directRGBParam(data map[string]any) ([3]int, bool) {
	if data == nil {
		return [3]int{}, false
	}
	switch v := data["rgb_color"].(type) {
	case []int:
		if len(v) >= 3 {
			return [3]int{min(max(v[0], 0), 255), min(max(v[1], 0), 255), min(max(v[2], 0), 255)}, true
		}
	case []any:
		if len(v) >= 3 {
			r, ok1 := asFloatAny(v[0])
			g, ok2 := asFloatAny(v[1])
			b, ok3 := asFloatAny(v[2])
			if ok1 && ok2 && ok3 {
				return [3]int{min(max(int(r), 0), 255), min(max(int(g), 0), 255), min(max(int(b), 0), 255)}, true
			}
		}
	}
	return [3]int{}, false
}

func directHSParam(data map[string]any) ([2]float64, bool) {
	if data == nil {
		return [2]float64{}, false
	}
	switch v := data["hs_color"].(type) {
	case []float64:
		if len(v) >= 2 {
			return [2]float64{v[0], v[1]}, true
		}
	case []any:
		if len(v) >= 2 {
			h, ok1 := asFloatAny(v[0])
			s, ok2 := asFloatAny(v[1])
			if ok1 && ok2 {
				return [2]float64{h, s}, true
			}
		}
	}
	return [2]float64{}, false
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func rgbToHS(r, g, b int) (float64, float64) {
	rf, gf, bf := float64(r)/255, float64(g)/255, float64(b)/255
	mx := math.Max(rf, math.Max(gf, bf))
	mn := math.Min(rf, math.Min(gf, bf))
	d := mx - mn
	var h float64
	if d > 1e-6 {
		switch mx {
		case rf:
			h = 60 * math.Mod((gf-bf)/d, 6)
		case gf:
			h = 60 * ((bf-rf)/d + 2)
		case bf:
			h = 60 * ((rf-gf)/d + 4)
		}
		if h < 0 {
			h += 360
		}
	}
	var s float64
	if mx > 1e-6 {
		s = (d / mx) * 100
	}
	return math.Round(h*10) / 10, math.Round(s*10) / 10
}

func hsToRGBInt(h, s float64) (int, int, int) {
	h = math.Mod(h, 360)
	if h < 0 {
		h += 360
	}
	sf := clampFloat(s/100.0, 0, 1)
	c := sf
	x := c * (1 - math.Abs(math.Mod(h/60.0, 2)-1))
	m := 1 - c
	var rf, gf, bf float64
	switch {
	case h < 60:
		rf, gf, bf = c, x, 0
	case h < 120:
		rf, gf, bf = x, c, 0
	case h < 180:
		rf, gf, bf = 0, c, x
	case h < 240:
		rf, gf, bf = 0, x, c
	case h < 300:
		rf, gf, bf = x, 0, c
	default:
		rf, gf, bf = c, 0, x
	}
	return int(math.Round((rf + m) * 255)), int(math.Round((gf + m) * 255)), int(math.Round((bf + m) * 255))
}

func kelvinToRGBInt(k float64) (int, int, int) {
	t := clampFloat(k, 1800, 7000) / 100.0
	var r, g, b float64
	if t <= 66 {
		r = 255
		g = 99.4708025861*math.Log(t) - 161.1195681661
		if t <= 19 {
			b = 0
		} else {
			b = 138.5177312231*math.Log(t-10) - 305.0447927307
		}
	} else {
		r = 329.698727446 * math.Pow(t-60, -0.1332047592)
		g = 288.1221695283 * math.Pow(t-60, -0.0755148492)
		b = 255
	}
	return int(clampFloat(math.Round(r), 0, 255)), int(clampFloat(math.Round(g), 0, 255)), int(clampFloat(math.Round(b), 0, 255))
}

func parseHexRGB(s string) (int, int, int, bool) {
	if len(s) < 6 {
		return 0, 0, 0, false
	}
	r, e1 := strconv.ParseInt(s[0:2], 16, 32)
	g, e2 := strconv.ParseInt(s[2:4], 16, 32)
	b, e3 := strconv.ParseInt(s[4:6], 16, 32)
	if e1 != nil || e2 != nil || e3 != nil {
		return 0, 0, 0, false
	}
	return int(r), int(g), int(b), true
}
