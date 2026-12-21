//go:build !dot && !spot && unix

package display

import (
	"os"
	"syscall"
)

// openGPUProfFileNoFollow refuses symlinks and uses O_NONBLOCK so a FIFO at the log path fails
// immediately instead of blocking the display goroutine before descriptor validation runs.
func openGPUProfFileNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
}
