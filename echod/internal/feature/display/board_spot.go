//go:build spot

package display

import (
	"image"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/lib/palette"
)

// Spot has no modal popup sheets; more-info taps on non-climate/alarm entities are no-ops.
type popupSliderSpec struct{}

func (d *Display) boardMoreInfoTap(t *dashTile)            {}
func (d *Display) openBoardPopup(entity, name string) bool { return false }
func (d *Display) boardPopupTap(x, y int) bool             { return false }
func (d *Display) boardPopupHold(x, y int) bool            { return false }
func (d *Display) boardPopupMove(x, y int) bool            { return false }
func (d *Display) boardPopupRelease(x, y int) bool         { return false }
func resetBoardPopup()                                     {}
func boardPopupBoardID() string                            { return "" }
func boardPopupVisible(time.Time) bool                     { return false }
func boardPopupAnimating(time.Time) bool                   { return false }
func boardPopupUseCachedBackdrop(string, *image.RGBA) bool { return false }
func boardPopupSaveBackdrop(string, *image.RGBA)           {}
func (r *paint) drawBoardPopup(image.Rectangle, *image.RGBA, boardTheme, boardMetrics, boardRenderOpts) {
}

// boardDeviceTheme returns Echo Spot's round palette (or Paper when a light preview is forced).
func boardDeviceTheme(darkOverride *bool) theme {
	if darkOverride != nil && !*darkOverride {
		p := palette.Named("Paper")
		return preset(p.Name, p.Ground, p.Accent, p.Text, p.Dim, p.Rules)
	}
	p := palette.Round
	return preset(p.Name, p.Ground, p.Accent, p.Text, p.Dim, p.Rules)
}

// boardSystemDark reports that the round Echo Spot uses a dark theme.
func boardSystemDark() bool { return true }
