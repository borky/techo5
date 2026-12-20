//go:build !dot && !spot

package display

// Canonical role-based GPU texture slot assignment (t0..t9) per gpu_cpu_architecture.md.
//
// Separating Drawer (t4/t5) and Modal/Keyboard (t6) from primary page slots (t0..t2) ensures
// opening a Drawer or Modal over YouTube, Dashboard, or Settings never evicts the page's cached
// textures — closing returns immediately with zero CPU re-rasterization.
//
// Note: t0..t6 fit within GLES 2.0's guaranteed 8 texture units (unit 0 = canvas, units 1..7 =
// t0..t6) even on stock pre-v2 helpers; v2 helpers bind active samplers compactly so t7..t9 also
// work on 8-unit GPUs.
const (
	fxSlotPage      uint32 = 0 // t0: primary page chrome / static backdrop (== fxTexChrome)
	fxSlotStrip     uint32 = 1 // t1: tiled scroll ring / primary content strip (== fxTexList)
	fxSlotPageExtra uint32 = 2 // t2: secondary page layer / static handle / under-backdrop (== fxTexOverlay)
	fxSlotFrozen    uint32 = 3 // t3: frozen outgoing page snapshot for transitions
	fxSlotDrawer    uint32 = 4 // t4: drawer panel chrome (shadow + card + close + tabs)
	fxSlotDrawerRow uint32 = 5 // t5: drawer row strip / tiled scroll ring
	fxSlotModal     uint32 = 6 // t6: active modal / picker / bottom keyboard / options
	fxSlotBlurA     uint32 = 7 // t7: 1/4-res Kawase blur ping
	fxSlotBlurB     uint32 = 8 // t8: 1/4-res Kawase blur pong
	fxSlotAux       uint32 = 9 // t9: auxiliary transient texture
)
