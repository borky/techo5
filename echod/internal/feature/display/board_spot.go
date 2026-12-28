//go:build spot

package display

import (
	"image"
	"time"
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

// boardSystemDark reports that the round Echo Spot uses a dark theme.
func boardSystemDark() bool { return true }
