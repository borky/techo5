//go:build dot || panel

package setup

import "net/http"

// ytcastSection is the YouTube cast card (ytcast_show.go): a Dot or a Panel has no receiver.
func init() {
	tabFor["ytcast"], tabFor["ytcast-forget"] = "screen", "screen"
	sectionFor["ytcast-forget"] = "ytcast"
	tabFor["ytapp"], tabFor["ytapp-remove"], tabFor["ytapp-oauth"] = "screen", "screen", "screen"
	sectionFor["ytapp"], sectionFor["ytapp-remove"], sectionFor["ytapp-oauth"] = "ytcast", "ytcast", "ytcast"
}

func ytcastSection(http.ResponseWriter, string) {}
