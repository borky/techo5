//go:build !dot

package boards

import (
	"errors"
	"fmt"
	"strings"
)

// DeepLink is a parsed techo5:// action URL.
type DeepLink struct {
	Kind string   // dashboard, alarms, timers, weather, radar, library, camera, now-playing, intercom, screensaver, hold
	Args []string // case-preserving path segments after Kind
}

// ParseLink parses a techo5: or techo5:// link. Query strings and fragments are rejected,
// and IDs keep their original case.
func ParseLink(raw string) (DeepLink, error) {
	s := strings.TrimSpace(raw)
	var rest string
	switch {
	case strings.HasPrefix(s, "techo5://"):
		rest = s[len("techo5://"):]
	case strings.HasPrefix(s, "techo5:"):
		rest = s[len("techo5:"):]
	default:
		return DeepLink{}, errors.New("not a techo5 link")
	}
	if strings.ContainsAny(rest, "?#") {
		return DeepLink{}, errors.New("techo5 links may not contain query strings or fragments")
	}
	rest = strings.Trim(rest, "/")
	if rest == "" {
		return DeepLink{}, errors.New("empty techo5 link")
	}
	parts := strings.Split(rest, "/")
	kind := strings.ToLower(parts[0])
	args := parts[1:]

	switch kind {
	case "dashboard":
		if len(args) == 0 || args[0] == "" {
			return DeepLink{}, errors.New("dashboard link requires path")
		}
		return DeepLink{Kind: "dashboard", Args: args}, nil
	case "alarms", "timers", "weather", "radar", "library", "camera", "now-playing", "player",
		"music-assistant", "music-library", "intercom", "screensaver", "hold", "calendar", "voice":
		return DeepLink{Kind: kind, Args: args}, nil
	case "exit", "restart", "settings":
		return DeepLink{}, fmt.Errorf("route %q is not permitted via deep links", kind)
	default:
		return DeepLink{}, fmt.Errorf("unknown techo5 link route %q", kind)
	}
}

// IsLocalPath reports whether a dashboard path refers to a local board ("local:<path>" or "techo5://dashboard/<path>").
func IsLocalPath(path string) bool {
	return strings.HasPrefix(path, "local:") || strings.HasPrefix(path, "techo5://dashboard/") || strings.HasPrefix(path, "techo5:dashboard/")
}

// SplitLocalPath extracts the dashboard path and optional view path from a local path or techo5://dashboard link.
func SplitLocalPath(path string) (boardPath, viewPath string, ok bool) {
	var rest string
	switch {
	case strings.HasPrefix(path, "local:"):
		rest = strings.TrimPrefix(path, "local:")
	case strings.HasPrefix(path, "techo5://dashboard/"):
		rest = strings.TrimPrefix(path, "techo5://dashboard/")
	case strings.HasPrefix(path, "techo5:dashboard/"):
		rest = strings.TrimPrefix(path, "techo5:dashboard/")
	default:
		return "", "", false
	}
	rest = strings.Trim(rest, "/")
	if rest == "" {
		return "", "", false
	}
	boardPath, viewPath, _ = strings.Cut(rest, "/")
	return boardPath, viewPath, true
}

// LocalPath formats a board path (and optional view) as the internal local path key.
func LocalPath(boardPath, viewPath string) string {
	if viewPath == "" {
		return "local:" + boardPath
	}
	return "local:" + boardPath + "/" + viewPath
}
