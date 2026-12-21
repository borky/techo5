//go:build dot || spot || panel

package video

import (
	"context"
	"image"
	"os"
	"time"
)

// CameraNV12Frame is a stub on builds without the Show GPU NV12 camera compositor.
type CameraNV12Frame struct {
	BufW      int
	BufH      int
	CropW     int
	CropH     int
	DispW     int
	DispH     int
	BT709     bool
	FullRange bool
}

func (*CameraNV12Frame) HasSlot() bool             { return false }
func (*CameraNV12Frame) ReadPix(func([]byte)) bool { return false }
func (*CameraNV12Frame) WithSlot(func(uint32, uint32, int, func() (int, bool)) error) (bool, error) {
	return false, nil
}

func NewCameraNV12FrameForTest([]byte, int, int, int, int, int, int, bool, bool) *CameraNV12Frame {
	return nil
}

func NewCameraNV12SlotFrameForTest([]byte, int, int, int, int, int, int, bool, bool) (*CameraNV12Frame, func(), error) {
	return nil, nil, ErrNotInstalled
}

type CameraNV12 struct{}

func CameraNV12Ready() bool { return false }

func OpenCameraNV12(context.Context, string, int, int, bool) (*CameraNV12, error) {
	return nil, ErrNotInstalled
}
func OpenCameraRTSPNV12(context.Context, string, string, string, int, int, bool) (*CameraNV12, error) {
	return nil, ErrNotInstalled
}
func OpenCameraPipeNV12(context.Context, *os.File, int, int, int, int, bool, bool, bool) (*CameraNV12, error) {
	return nil, ErrNotInstalled
}
func (*CameraNV12) Next(time.Duration) (*CameraNV12Frame, error) { return nil, ErrNotInstalled }
func (*CameraNV12) Close()                                       {}
func NV12ToRGBA([]byte, int, int, int, int, bool, bool, int, int) *image.RGBA {
	return nil
}
