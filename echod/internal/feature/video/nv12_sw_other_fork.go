//go:build panel

package video

import "github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"

// NV12For returns nil on panel builds where GPU NV12 presentation is not used.
func NV12For(*Frame) *gpu.MM21 { return nil }
