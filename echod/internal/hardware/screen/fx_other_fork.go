//go:build panel

package screen

import (
	"errors"
	"image"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// Stubs for TECHO5 Panel (Android) where techo5-gpu is not used.

var errNoPanelGPU = errors.New("screen: the GPU is not drawing the panel")

func (d *Device) GPUFXGen() uint64  { return 0 }
func (d *Device) CanvasSeq() uint64 { return 0 }
func (d *Device) LiftBusy() bool    { return false }
func (d *Device) GPUCaps() gpu.Caps { return gpu.Caps{} }

func (d *Device) SetFXProgram(slot, kind uint32, src string) error { return errNoPanelGPU }
func (d *Device) SetFXProgramEx(slot, kind uint32, src string, precompileVariants bool) error {
	return errNoPanelGPU
}
func (d *Device) SetFXTexture(slot uint32, img *image.RGBA, linear bool, y0, y1 int) error {
	return errNoPanelGPU
}
func (d *Device) SetFXTextureRowsOnly(slot uint32, img *image.RGBA, linear bool, y0, y1 int) error {
	return errNoPanelGPU
}
func (d *Device) PaintFXSurface(slot uint32, w, h int, rect image.Rectangle, linear, punchAfter bool, paint func(dst *image.RGBA) (int, int, bool)) (gpu.FXSurface, error) {
	return gpu.FXSurface{}, errNoPanelGPU
}
func (d *Device) PaintFXSurfaceRows(slot uint32, w, h int, rect image.Rectangle, linear, punchAfter bool, paint func(dst *image.RGBA) (int, int, bool)) (gpu.FXSurface, error) {
	return gpu.FXSurface{}, errNoPanelGPU
}
func (d *Device) FXTexResidentBytes() uint64                              { return 0 }
func (d *Device) FXTexBudgetBytes() uint64                                { return 0 }
func (d *Device) AllocFXTexture(slot uint32, w, h int, linear bool) error { return errNoPanelGPU }
func (d *Device) ReleaseFXTexture(slot uint32)                            {}
func (d *Device) SetFXPass(progSlot, toSlot uint32, params [][4]float32, reads uint32, rect image.Rectangle) error {
	return errNoPanelGPU
}
func (d *Device) SetFXPassEx(progSlot, toSlot uint32, params [][4]float32, reads uint32, rect image.Rectangle, oneShot, withItems bool) error {
	return errNoPanelGPU
}
func (d *Device) SetFXItems(progSlot, set uint32, items [][12]float32, params [][4]float32, reads uint32) error {
	return errNoPanelGPU
}
func (d *Device) PresentFX(skipCanvas bool, progSlot uint32, params [][4]float32, reads, everyMs, untilMs uint32, top int) bool {
	return false
}
func NewTestGPUDevice(w, h int) (*Device, error) { return nil, errNoPanelGPU }
