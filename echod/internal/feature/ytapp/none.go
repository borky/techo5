//go:build dot || spot || panel

// Package ytapp is the standalone YouTube app for rectangular touchscreen TECHO5 devices
// (Show 5/8, ThinkSmart, Skylight). Excluded on Dot (no screen), Spot (round screen, no keyboard),
// and Panel (Android has native YouTube and a single-URL video player).
package ytapp

// Here is whether this build includes the standalone YouTube app.
const Here = false

// Enabled is always false on builds without the standalone YouTube app.
func Enabled() bool { return false }

// SkipNotice is always empty on builds without the standalone YouTube app.
func SkipNotice() string { return "" }
