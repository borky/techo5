//go:build panel

package video

import (
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// VideoStats exposes video playback telemetry (stubbed on panel builds).
type VideoStats struct {
	Decoded     int
	Dequeued    int
	Presented   int
	Dropped     int
	DarkDropped int
	AVErr       time.Duration
}

// NV12For returns nil on panel builds where GPU NV12 presentation is not used.
func NV12For(*Frame) *gpu.MM21 { return nil }
func (fr *Frame) SharedSlot() (uint32, uint32, int, func() (int, bool), bool) {
	return 0, 0, 0, nil, false
}
func FrameReady() <-chan struct{}                   { return nil }
func (f *Feature) RecordPresent(*Frame, bool, bool) {}
func (f *Feature) Stats() VideoStats                { return VideoStats{} }
