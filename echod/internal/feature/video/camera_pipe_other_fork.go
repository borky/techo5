//go:build dot || panel

package video

import (
	"context"
	"os"
)

func OpenCameraPipe(context.Context, *os.File, int, int, int, int, bool) (*Camera, error) {
	return nil, ErrNotInstalled
}
