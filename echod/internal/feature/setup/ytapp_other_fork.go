//go:build !dot && !panel && spot

package setup

import "net/http"

// Echo Spot does not include the standalone YouTube app (keeps YouTube Cast only).
func ytappSetupBlock(http.ResponseWriter, string) {}
