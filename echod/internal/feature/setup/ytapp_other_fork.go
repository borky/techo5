//go:build !dot && !panel && spot

package setup

import "net/http"

// Echo Spot does not include the standalone YouTube app (keeps YouTube Cast only).
func init() {
	tabFor["ytapp"], tabFor["ytapp-remove"], tabFor["ytapp-oauth"] = "screen", "screen", "screen"
	sectionFor["ytapp"], sectionFor["ytapp-remove"], sectionFor["ytapp-oauth"] = "ytcast", "ytcast", "ytcast"
}

func ytappSetupBlock(http.ResponseWriter, string) {}
