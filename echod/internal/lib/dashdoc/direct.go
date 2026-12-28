package dashdoc

import (
	"crypto/sha1"
	"encoding/hex"
	"strings"
)

// DirectDevice describes a direct local-network HTTP device binding on a light or switch card
// so the dashboard can monitor and control the device even when Home Assistant is offline.
type DirectDevice struct {
	Protocol  string `json:"protocol"`             // "wled" | "shelly" | "tasmota" | "http"
	URL       string `json:"url"`                  // e.g. "http://192.168.1.50"
	Channel   int    `json:"channel,omitempty"`    // segment (WLED) or channel/relay index (0-based)
	Kind      string `json:"kind,omitempty"`       // "light" | "switch" (auto-inferred if blank)
	Name      string `json:"name,omitempty"`       // optional display name
	Method    string `json:"method,omitempty"`     // generic HTTP method (GET/POST/PUT)
	OnPath    string `json:"on_path,omitempty"`    // generic HTTP on endpoint path
	OffPath   string `json:"off_path,omitempty"`   // generic HTTP off endpoint path
	StatePath string `json:"state_path,omitempty"` // generic HTTP state JSON path
	Token     string `json:"token,omitempty"`      // optional bearer token (stripped on export)
}

// ParseDirectDevice extracts a direct HTTP device config from a card map if present and configured.
func ParseDirectDevice(card map[string]any) (DirectDevice, bool) {
	if card == nil {
		return DirectDevice{}, false
	}
	raw, ok := card["direct"].(map[string]any)
	if !ok {
		return DirectDevice{}, false
	}
	proto := strings.ToLower(strings.TrimSpace(strField(raw, "protocol")))
	urlStr := strings.TrimSpace(strField(raw, "url"))
	if proto == "" || proto == "none" || urlStr == "" {
		return DirectDevice{}, false
	}
	switch proto {
	case "wled", "shelly", "tasmota", "http":
	default:
		return DirectDevice{}, false
	}
	kind := strings.ToLower(strings.TrimSpace(strField(raw, "kind")))
	if kind != "light" && kind != "switch" {
		ct := strField(card, "type")
		ent := strings.TrimSpace(strField(card, "entity"))
		switch {
		case strings.HasPrefix(ent, "switch."):
			kind = "switch"
		case strings.HasPrefix(ent, "light."):
			kind = "light"
		case ct == "light" || proto == "wled":
			kind = "light"
		default:
			kind = "switch"
		}
	}
	ch := intFieldDefault(raw, "channel", 0)
	if ch < 0 {
		ch = 0
	}
	if ch > 16 {
		ch = 16
	}
	name := strings.TrimSpace(strField(raw, "name"))
	if name == "" {
		name = strings.TrimSpace(strField(card, "name"))
	}
	return DirectDevice{
		Protocol:  proto,
		URL:       urlStr,
		Channel:   ch,
		Kind:      kind,
		Name:      name,
		Method:    strings.ToUpper(strings.TrimSpace(strField(raw, "method"))),
		OnPath:    strings.TrimSpace(strField(raw, "on_path")),
		OffPath:   strings.TrimSpace(strField(raw, "off_path")),
		StatePath: strings.TrimSpace(strField(raw, "state_path")),
		Token:     strings.TrimSpace(strField(raw, "token")),
	}, true
}

// DirectEntityID returns the deterministic virtual entity ID for a standalone direct device.
func (d DirectDevice) VirtualEntityID() string {
	kind := d.Kind
	if kind != "light" && kind != "switch" {
		kind = "switch"
	}
	sum := sha1.Sum([]byte(d.Protocol + "|" + strings.TrimRight(strings.ToLower(d.URL), "/") + "|" + string(rune('0'+d.Channel)) + "|" + kind))
	return kind + ".direct_" + hex.EncodeToString(sum[:4])
}

// IsDirectVirtualEntity reports whether id is a standalone virtual direct-device entity ID.
func IsDirectVirtualEntity(id string) bool {
	return strings.HasPrefix(id, "light.direct_") || strings.HasPrefix(id, "switch.direct_")
}

// CardEntityID returns the card's explicit entity ID, or its virtual direct entity ID if the card
// is configured as a standalone direct HTTP light or switch without a Home Assistant entity.
func CardEntityID(card map[string]any) string {
	if card == nil {
		return ""
	}
	if e := strings.TrimSpace(strField(card, "entity")); e != "" {
		return e
	}
	if dd, ok := ParseDirectDevice(card); ok {
		return dd.VirtualEntityID()
	}
	return ""
}

// DirectDevices returns every card-bound direct HTTP device in the document, keyed by its active
// entity ID (either the card's HA entity ID for fallback/hybrid mode, or its virtual direct ID).
func (d *Doc) DirectDevices() map[string]DirectDevice {
	if d == nil {
		return nil
	}
	out := map[string]DirectDevice{}
	walk := func(cards []map[string]any) {
		for _, c := range cards {
			if dd, ok := ParseDirectDevice(c); ok {
				id := CardEntityID(c)
				if id != "" {
					out[id] = dd
				}
			}
		}
	}
	for _, v := range d.Views() {
		walk(v.Header())
		walk(v.Footer())
		for _, s := range v.Sections() {
			walk(s.Cards())
		}
	}
	for _, dk := range d.Docks() {
		walk(dk.Cards())
	}
	return out
}

// HasHAOnlyEntities reports whether the document references any Home Assistant entity that does not
// have a direct HTTP binding (used to suppress "Home Assistant unreachable" on 100%-direct boards).
func (d *Doc) HasHAOnlyEntities() bool {
	if d == nil {
		return false
	}
	directs := d.DirectDevices()
	for _, id := range d.ReferencedEntities() {
		if IsDirectVirtualEntity(id) {
			continue
		}
		if _, hasDirect := directs[id]; hasDirect {
			continue
		}
		return true
	}
	return false
}
