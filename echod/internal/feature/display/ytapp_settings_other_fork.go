//go:build !dot && (spot || panel)

package display

// Settings-sheet stubs for Spot and Panel (sheet.go compiles under !dot).
func ytappSettingsRows() []settingRow { return nil }
func (d *Display) ytappRowTap(string) {}
