//go:build !dot && !spot && panel

package display

import (
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/touch"
)

// Stubs for Panel (Android native YouTube). Spot uses its own display_spot.go stack and
// never compiles display.go/render.go, so it needs no stubs here.

type ytAppState struct{}
type ytAppView struct{}
type ytAppZones struct{}
type gpuYTAppState struct{}

func (g *gpuUIState) invalidateYTAppSlot(uint32)                       {}
func (g *gpuUIState) resetYTApp(interface{ ReleaseFXTexture(uint32) }) {}
func (d *Display) tryGPUYTApp(scene, time.Time) (time.Duration, bool)  { return 0, false }

func (d *Display) ytappInit()                 {}
func (d *Display) ytappShowing() bool         { return false }
func (d *Display) ytappScene(*scene)          {}
func (d *Display) ytappGesture(touch.Gesture) {}
func (r *renderer) ytappPage(scene)           {}
func (r *renderer) retimeYTAppAnim(time.Time) {}
func (d *Display) openYouTube()               {}
func (d *Display) closeYouTube()              {}
func ytappDrawerTabEnabled() bool             { return false }
