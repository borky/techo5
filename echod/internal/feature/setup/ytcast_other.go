//go:build dot || panel

package setup

import "net/http"

// ytcastSection is the YouTube cast card (ytcast_show.go): a Dot or a Panel has no receiver.
func ytcastSection(http.ResponseWriter, string) {}
