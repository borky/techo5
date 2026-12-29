//go:build linux

package gpu

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Fork-only Go client wrappers for techo5-gpu's OP_FX_* / OP_CAPS / OP_VIDEO_SLOT / OP_METRICS
// protocol (tools/gpu/techo5-gpu.c).

const (
	opFXProgram        = 11
	opFXTexture        = 12
	opFXPresent        = 13
	opFXPass           = 14
	opFXItems          = 15
	opCaps             = 20
	opFXAlloc          = 21
	opFXAbort          = 22
	opFXFrame          = 23
	opVideoSlot        = 24
	opPresentVideoSlot = 25
	opMetrics          = 26
	opPostFilter       = 27

	// Exported FX opcodes for structured StatusError attribution checks (e.g. deferred FX errors).
	OpFXProgram uint8 = opFXProgram
	OpFXTexture uint8 = opFXTexture
	OpFXPresent uint8 = opFXPresent
	OpFXPass    uint8 = opFXPass
	OpFXItems   uint8 = opFXItems
	OpFXFrame   uint8 = opFXFrame

	// FXMaxPrograms is the upper bound for v2/v3 helpers (negotiated dynamically via OP_CAPS;
	// pre-v2 helpers report 16 through the legacy shim).
	FXMaxPrograms = 32
	FXMaxTextures = 10
	FXMaxParams   = 32
	FXMaxItemSets = 4
	FXMaxItems    = 4096
	MaxVideoSlots = 16

	// Program kinds for SetFXProgram.
	FXPresent     uint32 = 0
	FXPass        uint32 = 1
	FXItems       uint32 = 2
	FXItemsOpaque uint32 = 3 // opaque quads with 4x4 Bayer lift dithering (CAP_DITHERED_ITEMS)

	// OP_FX_TEXTURE / OP_FX_ALLOC flags.
	fxTexLinear   uint32 = 1 << 0
	fxTexRowsOnly uint32 = 1 << 1
	fxAllocLinear uint32 = 1 << 0
	fxAllocClear  uint32 = 1 << 1

	// OP_FX_PASS flags encoded in a[2]'s top bits.
	fxPassOneShot uint32 = 1 << 30
	fxPassItems   uint32 = 1 << 31

	// OP_FX_FRAME wire magic and flags (must match tools/gpu/techo5-gpu.c).
	fxFrameMagic      uint32 = 0x54354646 // "T5FF"
	fxFrameSkipCanvas uint32 = 1 << 0
	fxFrameAhead      uint32 = 1 << 1
	fxFrameCanvasBand uint32 = 1 << 2
	fxFrameSetUpload  uint32 = 1 << 0
	fxFrameHdrBytes          = 12*4 + FXMaxParams*16 + FXMaxItemSets*(8*4+FXMaxParams*16) // 2736 bytes

	// OP_VIDEO_SLOT flags.
	videoSlotUnreg  uint32 = 1 << 0
	videoSlotDMABuf uint32 = 1 << 1

	// Structured error magic and classes (must match tools/gpu/techo5-gpu.c).
	errMagic uint32 = 0x54354552 // "T5ER"

	ErrClassNone    uint8 = 0
	ErrClassProto   uint8 = 1
	ErrClassShader  uint8 = 2
	ErrClassGL      uint8 = 3
	ErrClassDevice  uint8 = 4
	ErrClassScanout uint8 = 5
)

// IsFXOp reports whether this structured error originated from an FX operation (as opposed to an
// ordinary canvas/frame/video presentation), so callers can safely distinguish deferred FX errors
// from direct non-FX shader or protocol failures.
func (e *StatusError) IsFXOp() bool {
	if e == nil {
		return false
	}
	switch e.ErrOp {
	case OpFXProgram, OpFXTexture, OpFXPresent, OpFXPass, OpFXItems, OpFXFrame:
		return true
	default:
		return false
	}
}

const (
	// Scanout backend telemetry kinds (must match tools/gpu/techo5-gpu.c).
	ScanoutUnknown           uint32 = 0
	ScanoutDRMGBM            uint32 = 1
	ScanoutFBDevImport       uint32 = 2
	ScanoutFBDevReadback     uint32 = 3
	ScanoutFBDevReadbackSwap uint32 = 4
	ScanoutFBTest            uint32 = 5

	// OP_CAPS feature bits (must match tools/gpu/techo5-gpu.c).
	CapPresentsAhead uint32 = 1 << 0
	CapHighPFrag     uint32 = 1 << 1
	CapSafeSelfTime  uint32 = 1 << 2
	CapFXLiftColor   uint32 = 1 << 3
	CapDitheredItems uint32 = 1 << 4
	CapRowsOnlyTex   uint32 = 1 << 5
	CapVideoSkipOver uint32 = 1 << 6
	CapItemsToTex    uint32 = 1 << 7
	CapPrecompileVar uint32 = 1 << 8
	CapFXAlloc       uint32 = 1 << 9
	CapFXAbort       uint32 = 1 << 10
	CapFXFrame       uint32 = 1 << 11
	CapVideoSlots    uint32 = 1 << 12
	CapDMABufVideo   uint32 = 1 << 13
	CapCanvasBands   uint32 = 1 << 14
	CapStructErr     uint32 = 1 << 15
	CapAsyncDRM      uint32 = 1 << 16
	CapCameraGL      uint32 = 1 << 17
	CapMetrics       uint32 = 1 << 18
	CapPostFilter    uint32 = 1 << 19

	// Supported OP_CAPS ABI revisions.
	capsMinABI = 1
	capsMaxABI = 2
)

// Caps describes the active GPU helper's negotiated capabilities and normalized driver quirk
// parameters. Go consumes only these capability flags and numeric limits — never GPU vendor names
// (outside the single legacy fallback shim for pre-OP_CAPS helpers).
type Caps struct {
	// ABI v1 prefix (48 bytes):
	ABIVersion       uint32
	Flags            uint32
	ReplyWaitMs      uint32
	MaxTexSize       uint32
	MaxTexUnits      uint32
	MaxFragUniforms  uint32
	MaxPrograms      uint32
	MaxTextures      uint32
	MaxItemSets      uint32
	RefreshHz        uint32
	PartialUploadPct uint32
	PreferredTileH   uint32
	// ABI v2 extensions (bytes 48..72):
	NV12StrideAlign   uint32
	ScanoutKind       uint32
	VideoSlots        uint32
	CapsFlags2        uint32
	SafetyWaitFloorMs uint32
	GLMajorMinor      uint32
}

func (c Caps) PresentsAhead() bool    { return c.Flags&CapPresentsAhead != 0 }
func (c Caps) HasHighPFrag() bool     { return c.ABIVersion == 0 || c.Flags&CapHighPFrag != 0 }
func (c Caps) SafeSelfTime() bool     { return c.Flags&CapSafeSelfTime != 0 }
func (c Caps) FXLiftColor() bool      { return c.Flags&CapFXLiftColor != 0 }
func (c Caps) DitheredItems() bool    { return c.Flags&CapDitheredItems != 0 }
func (c Caps) RowsOnlyTex() bool      { return c.Flags&CapRowsOnlyTex != 0 }
func (c Caps) VideoSkipOverlay() bool { return c.Flags&CapVideoSkipOver != 0 }
func (c Caps) ItemsToTex() bool       { return c.Flags&CapItemsToTex != 0 }
func (c Caps) PrecompileVar() bool    { return c.Flags&CapPrecompileVar != 0 }
func (c Caps) FXAlloc() bool          { return c.Flags&CapFXAlloc != 0 }
func (c Caps) FXAbort() bool          { return c.Flags&CapFXAbort != 0 }
func (c Caps) FXFrame() bool          { return c.Flags&CapFXFrame != 0 }
func (c Caps) HasVideoSlots() bool    { return c.Flags&CapVideoSlots != 0 && c.VideoSlots > 0 }
func (c Caps) DMABufVideo() bool      { return c.Flags&CapDMABufVideo != 0 }
func (c Caps) CanvasBands() bool      { return c.Flags&CapCanvasBands != 0 }
func (c Caps) StructErr() bool        { return c.Flags&CapStructErr != 0 }
func (c Caps) AsyncDRM() bool         { return c.Flags&CapAsyncDRM != 0 }
func (c Caps) CameraGL() bool         { return c.ABIVersion < 2 || c.Flags&CapCameraGL != 0 }
func (c Caps) HasMetrics() bool       { return c.Flags&CapMetrics != 0 }
func (c Caps) PostFilter() bool       { return c.Flags&CapPostFilter != 0 }
func (c Caps) SlowReadback() bool {
	return c.ScanoutKind == ScanoutFBDevReadback || c.ScanoutKind == ScanoutFBDevReadbackSwap
}

// Metrics holds helper-side presentation, upload, and latency telemetry queried via OP_METRICS.
type Metrics struct {
	FlipCount      uint64
	FlipSeq        uint64
	LastFlipNS     uint64
	SelfRedraws    uint64
	UploadBytes    uint64
	GLEstBytes     uint64
	PresentUsP50   uint32
	PresentUsP95   uint32
	PresentUsP99   uint32
	FlipIntervalUs uint32
	DRMTimeouts    uint32
	FXErrors       uint32
}

// FXFrameItemSet describes one item set inside an atomic OP_FX_FRAME submission.
type FXFrameItemSet struct {
	ProgSlot uint32
	SetIdx   uint32
	Reads    uint32
	Items    [][12]float32
	Params   [][4]float32
	ReuseVBO bool // when true and Items is empty, reuse existing VBO contents
}

// FXFrameSpec describes an atomic single-RPC FX frame submission (OP_FX_FRAME).
type FXFrameSpec struct {
	SkipCanvas bool
	Ahead      bool
	DirtyY0    int // optional canvas dirty band [DirtyY0..DirtyY1) when !SkipCanvas && DirtyY1 > DirtyY0
	DirtyY1    int
	BaseSlot   uint32
	BaseParams [][4]float32
	BaseReads  uint32
	EveryMs    uint32
	UntilMs    uint32
	Sets       []FXFrameItemSet
}

// FXFrameResult returns helper-side serial and flip telemetry from OP_FX_FRAME.
type FXFrameResult struct {
	Serial         uint32
	FlipSeq        uint32
	FlipIntervalUs uint32
}

// ErrSurfaceLost is returned when a rows-only partial texture upload hits a fresh or resized GPU
// texture slot (e.g. after helper restart or slot eviction on a hole-punched memfd), telling the
// caller to repaint the whole surface before retrying.
var ErrSurfaceLost = errors.New("gpu: texture slot lost; full repaint required")

func legacyCaps() Caps {
	waitMs := uint32(3000)
	var floorMs uint32
	var flags uint32 = CapHighPFrag | CapCameraGL
	if kbaseGPU {
		waitMs = 8000
		floorMs = 8000
		flags |= CapPresentsAhead
	}
	return Caps{
		ABIVersion:        0,
		Flags:             flags,
		ReplyWaitMs:       waitMs,
		MaxTexSize:        4096,
		MaxTexUnits:       8,
		MaxFragUniforms:   32,
		MaxPrograms:       16,
		MaxTextures:       FXMaxTextures,
		MaxItemSets:       FXMaxItemSets,
		RefreshHz:         60,
		PartialUploadPct:  50,
		PreferredTileH:    256,
		NV12StrideAlign:   64, // conservative default for unknown / pre-v2 helpers
		SafetyWaitFloorMs: floorMs,
		GLMajorMinor:      0x00020000,
	}
}

func parseCapsBytes(b []byte) (Caps, bool) {
	if len(b) < 48 {
		return Caps{}, false
	}
	abi := binary.LittleEndian.Uint32(b[0:4])
	if abi < capsMinABI {
		return Caps{}, false
	}
	// Accept v1 (48B), v2 (72B), or a compatible v1/v2 prefix of a newer minor revision, while
	// clamping unknown feature bits strictly to the parsed ABI prefix.
	const v1Mask = CapPresentsAhead | CapHighPFrag | CapSafeSelfTime | CapFXLiftColor |
		CapDitheredItems | CapRowsOnlyTex | CapVideoSkipOver | CapItemsToTex | CapPrecompileVar
	const v2Mask = v1Mask | CapFXAlloc | CapFXAbort | CapFXFrame | CapVideoSlots |
		CapDMABufVideo | CapCanvasBands | CapStructErr | CapAsyncDRM | CapCameraGL | CapMetrics | CapPostFilter
	if abi == 2 && len(b) < 72 {
		return Caps{}, false
	}
	hasV2 := abi >= 2 && len(b) >= 72
	flagMask := v1Mask
	if hasV2 {
		flagMask = v2Mask
	}
	c := Caps{
		ABIVersion:       abi,
		Flags:            binary.LittleEndian.Uint32(b[4:8]) & flagMask,
		ReplyWaitMs:      binary.LittleEndian.Uint32(b[8:12]),
		MaxTexSize:       binary.LittleEndian.Uint32(b[12:16]),
		MaxTexUnits:      binary.LittleEndian.Uint32(b[16:20]),
		MaxFragUniforms:  binary.LittleEndian.Uint32(b[20:24]),
		MaxPrograms:      binary.LittleEndian.Uint32(b[24:28]),
		MaxTextures:      binary.LittleEndian.Uint32(b[28:32]),
		MaxItemSets:      binary.LittleEndian.Uint32(b[32:36]),
		RefreshHz:        binary.LittleEndian.Uint32(b[36:40]),
		PartialUploadPct: binary.LittleEndian.Uint32(b[40:44]),
		PreferredTileH:   binary.LittleEndian.Uint32(b[44:48]),
		NV12StrideAlign:  64,
		GLMajorMinor:     0x00020000,
	}
	if hasV2 {
		align := binary.LittleEndian.Uint32(b[48:52])
		// Reject invalid/garbage stride alignments: allow 0, 1, or power-of-two 2..256.
		if align > 256 || (align > 1 && (align&(align-1)) != 0) {
			align = 64
		}
		c.NV12StrideAlign = align
		c.ScanoutKind = binary.LittleEndian.Uint32(b[52:56])
		c.VideoSlots = binary.LittleEndian.Uint32(b[56:60])
		c.CapsFlags2 = binary.LittleEndian.Uint32(b[60:64])
		c.SafetyWaitFloorMs = binary.LittleEndian.Uint32(b[64:68])
		c.GLMajorMinor = binary.LittleEndian.Uint32(b[68:72])
	}
	// Never let a quirk profile accidentally shorten the known kbase 8 s safety timeout floor.
	if kbaseGPU && c.SafetyWaitFloorMs < 8000 {
		c.SafetyWaitFloorMs = 8000
	}
	if c.ReplyWaitMs < c.SafetyWaitFloorMs {
		c.ReplyWaitMs = c.SafetyWaitFloorMs
	}
	if c.MaxPrograms > FXMaxPrograms {
		c.MaxPrograms = FXMaxPrograms
	}
	if c.MaxTextures == 0 || c.MaxTextures > FXMaxTextures {
		c.MaxTextures = FXMaxTextures
	}
	if c.MaxItemSets == 0 || c.MaxItemSets > FXMaxItemSets {
		c.MaxItemSets = FXMaxItemSets
	}
	if c.VideoSlots > MaxVideoSlots {
		c.VideoSlots = MaxVideoSlots
	}
	return c, true
}

func (h *helper) probeCaps() error {
	h.caps = legacyCaps()
	r, err := h.callWait(request{op: opCaps}, nil, replyWait)
	if err != nil {
		// Pre-v2 helpers reply -ENOSYS (StatusError); keep legacyCaps() and keep the helper running.
		// Transport / timeout errors leave the request/reply stream out of step and must drop the helper.
		var st *StatusError
		if errors.As(err, &st) {
			return nil
		}
		return err
	}
	// Clamp unsigned length BEFORE converting to int so a corrupt 32-bit value cannot go negative on ARM.
	n32 := r.wire.a[0]
	if n32 > uint32(len(r.wire.text)) {
		n32 = uint32(len(r.wire.text))
	}
	if c, ok := parseCapsBytes(r.wire.text[:int(n32)]); ok {
		h.caps = c
	}
	return nil
}

func (h *helper) effectiveWait(wait time.Duration) time.Duration {
	d := wait
	if wait == replyWait && h.caps.ReplyWaitMs > 0 && wait >= 3*time.Second {
		d = time.Duration(h.caps.ReplyWaitMs) * time.Millisecond
	}
	if h.caps.SafetyWaitFloorMs > 0 && wait >= liftWait {
		if floor := time.Duration(h.caps.SafetyWaitFloorMs) * time.Millisecond; d < floor {
			d = floor
		}
	}
	if kbaseGPU && wait >= liftWait && d < kbaseWait {
		d = kbaseWait
	}
	return d
}

// Caps returns the negotiated capabilities of the currently running GPU helper (or conservative
// legacy defaults if no helper is open yet).
func (d *Display) Caps() Caps {
	mu.Lock()
	defer mu.Unlock()
	if running != nil {
		return running.caps
	}
	return legacyCaps()
}

// NV12StrideAlign returns the active helper's required linear NV12 width alignment in bytes (0 if
// no extra alignment is needed, defaulting conservatively to 64 when no helper is open).
func NV12StrideAlign() int {
	mu.Lock()
	defer mu.Unlock()
	if running != nil {
		return int(running.caps.NV12StrideAlign)
	}
	return int(legacyCaps().NV12StrideAlign)
}

// Metrics queries helper-side flip, upload, and submission-latency telemetry via OP_METRICS.
func (d *Display) Metrics() (Metrics, error) {
	if !d.Caps().HasMetrics() {
		return Metrics{}, errors.New("gpu: helper does not support OP_METRICS")
	}
	r, _, err := callRunning(request{op: opMetrics}, nil, replyWait)
	if err != nil {
		return Metrics{}, err
	}
	if r.wire.a[0] < 72 {
		return Metrics{}, errors.New("gpu: short OP_METRICS reply")
	}
	b := r.wire.text[:72]
	return Metrics{
		FlipCount:      binary.LittleEndian.Uint64(b[0:8]),
		FlipSeq:        binary.LittleEndian.Uint64(b[8:16]),
		LastFlipNS:     binary.LittleEndian.Uint64(b[16:24]),
		SelfRedraws:    binary.LittleEndian.Uint64(b[24:32]),
		UploadBytes:    binary.LittleEndian.Uint64(b[32:40]),
		GLEstBytes:     binary.LittleEndian.Uint64(b[40:48]),
		PresentUsP50:   binary.LittleEndian.Uint32(b[48:52]),
		PresentUsP95:   binary.LittleEndian.Uint32(b[52:56]),
		PresentUsP99:   binary.LittleEndian.Uint32(b[56:60]),
		FlipIntervalUs: binary.LittleEndian.Uint32(b[60:64]),
		DRMTimeouts:    binary.LittleEndian.Uint32(b[64:68]),
		FXErrors:       binary.LittleEndian.Uint32(b[68:72]),
	}, nil
}

type fxState struct {
	helper           *helper
	gen              uint64
	tex              [FXMaxTextures]*buffer
	texW             [FXMaxTextures]int
	texH             [FXMaxTextures]int
	texGen           [FXMaxTextures]uint64
	texRev           [FXMaxTextures]uint64  // monotonic per-slot content revision (bumped on every upload/rows/alloc/pass/release)
	texHelper        [FXMaxTextures]*helper // helper that owns the GL texture (even without memfd via OP_FX_ALLOC)
	punched          [FXMaxTextures]bool
	backingComplete  [FXMaxTextures]bool // true only when b.mem holds a full unpunched copy of the texture
	budgetOverride   uint64              // tests only
	glBudgetOverride uint64              // tests only
	cpuRetainedBytes uint64
	memAvailBytes    uint64
	memAvailAt       time.Time
	underPressure    bool
	evictor          func(needBytes uint64) uint64
	params           *buffer
	items            [FXMaxItemSets]*buffer
	frameBuf         *buffer
	frameSerial      uint32
	vslotBytes       [MaxVideoSlots]uint64
	mmGLBytes        uint64 // helper g.mm_ytex + g.mm_uvtex estimated GL bytes (independent of staging)
	nvGLBytes        uint64 // helper g.nv_ytex + g.nv_uvtex estimated GL bytes (independent of staging)
	postFilter       *PostFilter
	postBuf          *buffer
}

// PostFilter is an affine color transform applied by the GPU helper's panel shaders
// (out = Matrix * in + Offset * alpha), used to accelerate linear monochrome skins like E-ink
// on both DRM and fbdev without disabling GPU UI shaders or running a CPU per-row filter.
type PostFilter struct {
	Matrix [9]float64
	Offset [3]float64
}

const postFilterSize = (9 + 3) * 4

// SetPostFilter latches f on the active GPU helper for subsequent presentations (nil disables it).
// Returns ErrNoHelper if the helper is not running or syscall.ENOSYS if the helper lacks OP_POST_FILTER.
func (d *Display) SetPostFilter(f *PostFilter) error {
	if err := d.reopen(nil); err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	h := running
	if h == nil {
		return ErrNoHelper
	}
	prev := d.fx.postFilter
	if f != nil {
		cp := *f
		d.fx.postFilter = &cp
	} else {
		d.fx.postFilter = nil
	}
	if err := d.sendPostFilterLocked(h); err != nil {
		d.fx.postFilter = prev
		if broken(err) && !errors.Is(err, syscall.ENOSYS) {
			drop(err)
		}
		return err
	}
	return nil
}

// sendPostFilterLocked transmits d.fx.postFilter to h (mu held).
func (d *Display) sendPostFilterLocked(h *helper) error {
	var flags uint32
	var fds []int
	if pf := d.fx.postFilter; pf != nil {
		flags = 1
		if d.fx.postBuf == nil {
			b, err := newBuffer("techo5-post", postFilterSize)
			if err != nil {
				return err
			}
			d.fx.postBuf = b
		}
		m := d.fx.postBuf.mem
		for i, v := range pf.Matrix {
			binary.LittleEndian.PutUint32(m[i*4:], uint32(int32(math.Round(min(max(v, -32767), 32767)*65536))))
		}
		for i, v := range pf.Offset {
			binary.LittleEndian.PutUint32(m[(9+i)*4:], uint32(int32(math.Round(min(max(v, -32767), 32767)*65536))))
		}
		if d.fx.postBuf.sent != h {
			fds = []int{d.fx.postBuf.fd}
		}
	}
	_, err := h.call(request{op: opPostFilter, a: [7]uint32{flags}}, fds)
	if err != nil {
		return err
	}
	if fds != nil && d.fx.postBuf != nil {
		d.fx.postBuf.given()
	}
	return nil
}

func (f *fxState) resetSent() {
	for i, b := range f.tex {
		if b != nil {
			b.sent = nil
		}
		f.texW[i], f.texH[i] = 0, 0
		f.texHelper[i] = nil
		f.punched[i] = false
		f.backingComplete[i] = false
		f.texGen[i]++
		f.texRev[i]++
	}
	f.vslotBytes = [MaxVideoSlots]uint64{}
	f.mmGLBytes = 0
	f.nvGLBytes = 0
	if f.params != nil {
		f.params.sent = nil
	}
	if f.frameBuf != nil {
		f.frameBuf.sent = nil
	}
	if f.postBuf != nil {
		f.postBuf.sent = nil
	}
	for _, b := range f.items {
		if b != nil {
			b.sent = nil
		}
	}
}

func (f *fxState) close() {
	for i, b := range f.tex {
		if b != nil {
			b.close()
			f.tex[i] = nil
		}
		f.texW[i], f.texH[i] = 0, 0
		f.texHelper[i] = nil
		f.punched[i] = false
		f.backingComplete[i] = false
		f.texGen[i]++
		f.texRev[i]++
	}
	if f.params != nil {
		f.params.close()
		f.params = nil
	}
	if f.frameBuf != nil {
		f.frameBuf.close()
		f.frameBuf = nil
	}
	if f.postBuf != nil {
		f.postBuf.close()
		f.postBuf = nil
	}
	for i, b := range f.items {
		if b != nil {
			b.close()
			f.items[i] = nil
		}
	}
}

// RegisterEvictor registers a callback invoked (without holding gpu.mu) before returning
// ErrSurfaceBudget so display caches can drop optional frozen t3 / Kawase t7-t8 / inactive slots.
func (d *Display) RegisterEvictor(fn func(needBytes uint64) uint64) {
	mu.Lock()
	d.fx.evictor = fn
	mu.Unlock()
}

// ReportCPURetainedBytes updates caller-side retained image cache bytes for unified memory tracking.
func (d *Display) ReportCPURetainedBytes(bytes uint64) {
	mu.Lock()
	d.fx.cpuRetainedBytes = bytes
	mu.Unlock()
}

// MemStats returns a unified breakdown of GL texture payloads, unpunched staging memfds, and
// caller-reported retained CPU image caches.
func (d *Display) MemStats() MemStats {
	mu.Lock()
	defer mu.Unlock()
	return MemStats{
		GLBytes:          d.fxGLBytesLocked(FXMaxTextures),
		StagingBytes:     d.fxResidentBytesLocked(FXMaxTextures),
		CPURetainedBytes: d.fx.cpuRetainedBytes,
		BudgetBytes:      d.fxBudgetLimit(),
		MemAvailable:     d.fx.memAvailBytes,
		UnderPressure:    d.fx.underPressure,
	}
}

func (d *Display) recordVideoGLBytesLocked(linear bool, bufW, bufH int) {
	if bufW <= 0 || bufH <= 0 {
		return
	}
	w := uint64(bufW)
	if linear {
		align := uint64(64)
		if running != nil {
			align = uint64(running.caps.NV12StrideAlign)
		}
		if align > 1 {
			w = ((w + align - 1) / align) * align
		}
		d.fx.nvGLBytes = w * uint64(bufH) * 3 / 2
		return
	}
	d.fx.mmGLBytes = w * uint64(bufH) * 3 / 2
}

func (d *Display) fxGLBytesLocked(excludeSlot uint32) uint64 {
	var total uint64
	if d.w > 0 && d.h > 0 {
		total += uint64(d.w) * uint64(d.h) * 4 // canvas texture
	}
	for i := uint32(0); i < FXMaxTextures; i++ {
		if i == excludeSlot {
			continue
		}
		if d.fx.texW[i] > 1 || d.fx.texH[i] > 1 {
			total += uint64(d.fx.texW[i]) * uint64(d.fx.texH[i]) * 4
		}
	}
	// Mirror helper GL video texture residency (mm_ytex + nv_ytex) independently of staging
	// buffer and persistent slot registration lifetimes.
	total += d.fx.mmGLBytes + d.fx.nvGLBytes
	if d.frame != nil {
		total += uint64(len(d.frame.mem))
	}
	return total
}

func (d *Display) ensureFXBudget(slot uint32, newGLBytes, newStagingBytes uint64) error {
	check := func() (ok bool, need uint64, evictor func(uint64) uint64) {
		mu.Lock()
		defer mu.Unlock()
		stagingLimit := d.fxBudgetLimit()
		otherStaging := d.fxResidentBytesLocked(slot)
		otherGL := d.fxGLBytesLocked(slot)
		if d.fx.budgetOverride > 0 {
			if otherStaging+newStagingBytes > stagingLimit {
				return false, otherStaging + newStagingBytes - stagingLimit, d.fx.evictor
			}
			if d.fx.glBudgetOverride > 0 && otherGL+newGLBytes > d.fx.glBudgetOverride {
				return false, otherGL + newGLBytes - d.fx.glBudgetOverride, d.fx.evictor
			}
			return true, 0, nil
		}
		unifiedLimit := stagingLimit * 2
		overStaging := otherStaging+newStagingBytes > stagingLimit
		overUnified := otherGL+otherStaging+newGLBytes+newStagingBytes+d.fx.cpuRetainedBytes > unifiedLimit
		pressure := d.sampleMemPressureLocked()
		if !overStaging && !overUnified && !pressure {
			return true, 0, nil
		}
		var deficit uint64
		if overStaging {
			deficit = otherStaging + newStagingBytes - stagingLimit
		}
		if overUnified {
			if u := otherGL + otherStaging + newGLBytes + newStagingBytes + d.fx.cpuRetainedBytes - unifiedLimit; u > deficit {
				deficit = u
			}
		}
		if deficit == 0 && pressure {
			deficit = newGLBytes + newStagingBytes
		}
		return false, deficit, d.fx.evictor
	}

	ok, need, evictor := check()
	if ok {
		return nil
	}
	if evictor != nil && need > 0 {
		evictor(need)
		ok, _, _ = check()
		if ok {
			return nil
		}
	}
	// Under soft MemAvailable pressure only (within explicit staging & unified limits), allow
	// active-page allocation after eviction ran.
	mu.Lock()
	stagingLimit := d.fxBudgetLimit()
	otherStaging := d.fxResidentBytesLocked(slot)
	otherGL := d.fxGLBytesLocked(slot)
	override := d.fx.budgetOverride > 0
	glOverride := d.fx.glBudgetOverride
	cpuRet := d.fx.cpuRetainedBytes
	mu.Unlock()
	if override {
		if otherStaging+newStagingBytes > stagingLimit {
			return ErrSurfaceBudget
		}
		if glOverride > 0 && otherGL+newGLBytes > glOverride {
			return ErrSurfaceBudget
		}
		return nil
	}
	if otherStaging+newStagingBytes > stagingLimit ||
		otherGL+otherStaging+newGLBytes+newStagingBytes+cpuRet > stagingLimit*2 {
		return ErrSurfaceBudget
	}
	return nil
}

// sizedGrow ensures *b holds at least size bytes without reallocating when a smaller count arrives,
// avoiding memfd churn for dynamic OP_FX_ITEMS / OP_FX_FRAME batches.
func sizedGrow(b **buffer, name string, size int) error {
	if *b != nil && len((*b).mem) >= size {
		return nil
	}
	if *b != nil {
		(*b).close()
	}
	nb, err := newBuffer(name, size)
	if err != nil {
		*b = nil
		return err
	}
	*b = nb
	return nil
}

// FXTexRevs returns a snapshot of the monotonic per-slot content revision counters, bumped on
// every full/partial texture upload, allocation, offscreen pass write, release, or helper reset.
func (d *Display) FXTexRevs() [FXMaxTextures]uint64 {
	mu.Lock()
	defer mu.Unlock()
	return d.fx.texRev
}

// FXGen returns a non-zero generation number identifying the currently live helper instance (0 when
// no helper is running). When the helper restarts, FXGen advances so callers re-upload shaders and
// persistent textures.
func (d *Display) FXGen() uint64 {
	mu.Lock()
	defer mu.Unlock()
	if running == nil || d.shown == nil || d.shown.sent != running {
		return 0
	}
	if d.fx.helper != running {
		d.fx.helper = running
		d.fx.gen++
	}
	return d.fx.gen
}

// SetFXProgram compiles a GLES 2.0 shader program into slot of kind FXPresent, FXPass, FXItems,
// or FXItemsOpaque (when CAP_DITHERED_ITEMS is negotiated).
func (d *Display) SetFXProgram(slot, kind uint32, src string) error {
	return d.SetFXProgramEx(slot, kind, src, false)
}

// SetFXProgramEx compiles a shader program into slot; when precompileVariants is true on a v2+
// helper, all LIFT/TONE variants are compiled upfront to avoid mid-animation shader hitches.
func (d *Display) SetFXProgramEx(slot, kind uint32, src string, precompileVariants bool) error {
	caps := d.Caps()
	maxProgs := caps.MaxPrograms
	if maxProgs == 0 {
		maxProgs = 16
	}
	maxKind := FXItems
	if caps.DitheredItems() {
		maxKind = FXItemsOpaque
	}
	if slot >= maxProgs || kind > maxKind || len(src) == 0 || len(src) > 1<<20 {
		return errors.New("gpu: invalid FX program arguments")
	}
	if err := d.reopen(nil); err != nil {
		return err
	}
	fd, err := unix.MemfdCreate("techo5-fx-src", unix.MFD_CLOEXEC)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Ftruncate(fd, int64(len(src))); err != nil {
		return err
	}
	mem, err := unix.Mmap(fd, 0, len(src), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return err
	}
	copy(mem, src)
	_ = unix.Munmap(mem)

	var flags uint32
	if precompileVariants && caps.PrecompileVar() {
		flags = 1
	}
	r, err := doRunning(request{op: opFXProgram, a: [7]uint32{slot, kind, flags}}, []int{fd}, helloWait)
	if err != nil {
		if msg := cstring(r.wire.text[:]); msg != "" {
			return fmt.Errorf("gpu: fx program slot %d: %w (%s)", slot, err, msg)
		}
		return err
	}
	return nil
}

// SetFXTexture uploads img (or rows y0..y1 when y1 > y0) into GPU texture slot (0..9).
func (d *Display) SetFXTexture(slot uint32, img *image.RGBA, linear bool, y0, y1 int) error {
	return d.setFXTexture(slot, img, linear, y0, y1, false)
}

// SetFXTextureRowsOnly uploads only rows y0..y1 into an already-live same-size texture slot,
// returning ErrSurfaceLost instead of widening to a full upload (enforcing punch-hole safety).
func (d *Display) SetFXTextureRowsOnly(slot uint32, img *image.RGBA, linear bool, y0, y1 int) error {
	if y1 <= y0 {
		return errors.New("gpu: rows-only upload requires y1 > y0")
	}
	return d.setFXTexture(slot, img, linear, y0, y1, true)
}

// ensureFXTexBuf allocates or resizes slot's shared staging buffer and centrally invalidates
// helper residency/completeness metadata whenever the underlying buffer is replaced.
func (d *Display) ensureFXTexBuf(slot uint32, need int) (*buffer, error) {
	prev := d.fx.tex[slot]
	if err := sized(&d.fx.tex[slot], "techo5-fx-tex", need); err != nil {
		return nil, err
	}
	b := d.fx.tex[slot]
	if b != prev {
		mu.Lock()
		d.fx.texHelper[slot] = nil
		d.fx.texW[slot], d.fx.texH[slot] = 0, 0
		d.fx.punched[slot] = false
		d.fx.backingComplete[slot] = false
		d.fx.texGen[slot]++
		d.fx.texRev[slot]++
		mu.Unlock()
	}
	return b, nil
}

func (d *Display) setFXTexture(slot uint32, img *image.RGBA, linear bool, y0, y1 int, rowsOnly bool) error {
	if slot >= FXMaxTextures || img == nil {
		return errors.New("gpu: invalid FX texture arguments")
	}
	w, h := img.Rect.Dx(), img.Rect.Dy()
	maxTex := int(d.Caps().MaxTexSize)
	if maxTex <= 0 || maxTex > maxSide {
		maxTex = maxSide
	}
	if w <= 0 || h <= 0 || w > maxTex || h > maxTex || y0 < 0 || y1 < y0 || y1 > h {
		return errors.New("gpu: invalid FX texture bounds")
	}
	if rowsOnly && y1 <= y0 {
		return errors.New("gpu: rows-only upload requires y1 > y0")
	}
	if err := d.reopen(nil); err != nil {
		return err
	}
	need := w * h * 4
	if err := d.ensureFXBudget(slot, uint64(need), uint64(need)); err != nil {
		return err
	}
	// Preflight rows-only requests BEFORE resizing/replacing the backing buffer so a mismatched
	// dimensions call fails cleanly without destroying the existing slot's metadata.
	if rowsOnly {
		mu.Lock()
		cur := d.fx.tex[slot]
		sameLive := cur != nil && len(cur.mem) == need && cur.sent != nil && cur.sent == running &&
			d.fx.texW[slot] == w && d.fx.texH[slot] == h
		mu.Unlock()
		if !sameLive {
			return ErrSurfaceLost
		}
	}
	b, err := d.ensureFXTexBuf(slot, need)
	if err != nil {
		return err
	}
	mu.Lock()
	sameLive := b.sent != nil && b.sent == running && d.fx.texW[slot] == w && d.fx.texH[slot] == h
	backingOK := d.fx.backingComplete[slot]
	mu.Unlock()
	if rowsOnly && !sameLive {
		return ErrSurfaceLost
	}
	rowBytes := w * 4
	firstRow, lastRow := 0, h
	if y1 > y0 && sameLive && (backingOK || rowsOnly) {
		firstRow, lastRow = y0, y1
	} else {
		y0, y1 = 0, 0
	}
	if img.Stride == rowBytes && firstRow == 0 && lastRow == h {
		copy(b.mem[:need], img.Pix[:need])
	} else {
		for y := firstRow; y < lastRow; y++ {
			srcOff := y * img.Stride
			dstOff := y * rowBytes
			copy(b.mem[dstOff:dstOff+rowBytes], img.Pix[srcOff:srcOff+rowBytes])
		}
	}
	var flags uint32
	if linear {
		flags |= fxTexLinear
	}
	if rowsOnly && d.Caps().RowsOnlyTex() {
		flags |= fxTexRowsOnly
	}
	mu.Lock()
	fds := b.fdFor()
	mu.Unlock()
	_, hlp, err := callRunning(request{
		op: opFXTexture,
		a:  [7]uint32{slot, uint32(w), uint32(h), flags, uint32(y0), uint32(y1)},
	}, fds, replyWait)
	if err != nil {
		if rowsOnly && errors.Is(err, syscall.ESTALE) {
			return ErrSurfaceLost
		}
		return err
	}
	mu.Lock()
	b.sent = hlp
	d.fx.texHelper[slot] = hlp
	d.fx.texW[slot], d.fx.texH[slot] = w, h
	if !rowsOnly {
		d.fx.punched[slot] = false
		d.fx.backingComplete[slot] = true
		d.fx.texGen[slot]++
	}
	d.fx.texRev[slot]++
	mu.Unlock()
	return nil
}

// AllocFXTexture creates or resizes GPU texture slot (0..9) for OP_FX_PASS render targets.
// On helpers with CAP_FX_ALLOC (abi >= 2), allocates directly via glTexImage2D(..., NULL) with
// zero memfd creation, zero CPU zero-fill, and zero upload traffic.
func (d *Display) AllocFXTexture(slot uint32, w, h int, linear bool) error {
	caps := d.Caps()
	maxTex := int(caps.MaxTexSize)
	if maxTex <= 0 || maxTex > maxSide {
		maxTex = maxSide
	}
	if slot >= FXMaxTextures || w <= 0 || h <= 0 || w > maxTex || h > maxTex {
		return errors.New("gpu: invalid FX texture bounds")
	}
	if err := d.reopen(nil); err != nil {
		return err
	}
	need := uint64(w) * uint64(h) * 4
	if caps.FXAlloc() {
		if err := d.ensureFXBudget(slot, need, 0); err != nil {
			return err
		}
		var flags uint32
		if linear {
			flags |= fxAllocLinear
		}
		_, hlp, err := callRunning(request{
			op: opFXAlloc,
			a:  [7]uint32{slot, uint32(w), uint32(h), flags},
		}, nil, replyWait)
		if err != nil {
			return err
		}
		// Release any old staging memfd previously held for this slot.
		if old := d.fx.tex[slot]; old != nil {
			old.close()
			d.fx.tex[slot] = nil
		}
		mu.Lock()
		d.fx.texHelper[slot] = hlp
		d.fx.texW[slot], d.fx.texH[slot] = w, h
		d.fx.punched[slot] = true
		d.fx.backingComplete[slot] = false
		d.fx.texGen[slot]++
		d.fx.texRev[slot]++
		mu.Unlock()
		return nil
	}
	// Legacy abi < 2 fallback: zero-filled memfd upload + immediate hole punch.
	if err := d.ensureFXBudget(slot, need, need); err != nil {
		return err
	}
	b, err := d.ensureFXTexBuf(slot, int(need))
	if err != nil {
		return err
	}
	mu.Lock()
	d.fx.backingComplete[slot] = false
	mu.Unlock()
	clear(b.mem[:need])
	var flags uint32
	if linear {
		flags = 1
	}
	mu.Lock()
	fds := b.fdFor()
	mu.Unlock()
	_, hlp, err := callRunning(request{
		op: opFXTexture,
		a:  [7]uint32{slot, uint32(w), uint32(h), flags, 0, 0},
	}, fds, replyWait)
	if err != nil {
		return err
	}
	punched := unix.Fallocate(b.fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, int64(len(b.mem))) == nil
	mu.Lock()
	b.sent = hlp
	d.fx.texHelper[slot] = hlp
	d.fx.texW[slot], d.fx.texH[slot] = w, h
	d.fx.punched[slot] = punched
	d.fx.backingComplete[slot] = !punched
	d.fx.texGen[slot]++
	d.fx.texRev[slot]++
	mu.Unlock()
	return nil
}

// ReleaseFXTexture replaces a large GPU texture slot with a 1×1 pixel and closes the old memfd on
// both sides so closed menus/lists immediately return their RAM on memory-tight boards.
func (d *Display) ReleaseFXTexture(slot uint32) {
	if slot >= FXMaxTextures {
		return
	}
	b := d.fx.tex[slot]
	mu.Lock()
	hadGL := d.fx.texW[slot] > 1 || d.fx.texH[slot] > 1
	mu.Unlock()
	if (b == nil || len(b.mem) <= 4) && !hadGL {
		return
	}
	if b != nil {
		b.close()
	}
	mu.Lock()
	d.fx.tex[slot] = nil
	d.fx.texHelper[slot] = nil
	d.fx.texW[slot], d.fx.texH[slot] = 0, 0
	d.fx.punched[slot] = false
	d.fx.backingComplete[slot] = false
	d.fx.texGen[slot]++
	d.fx.texRev[slot]++
	mu.Unlock()
	if err := d.reopen(nil); err != nil {
		return
	}
	if d.Caps().FXAlloc() {
		_, hlp, err := callRunning(request{
			op: opFXAlloc,
			a:  [7]uint32{slot, 1, 1, 0},
		}, nil, replyWait)
		if err == nil {
			mu.Lock()
			d.fx.texHelper[slot] = hlp
			d.fx.texW[slot], d.fx.texH[slot] = 1, 1
			mu.Unlock()
		}
		return
	}
	if err := sized(&d.fx.tex[slot], "techo5-fx-tex", 4); err != nil {
		return
	}
	nb := d.fx.tex[slot]
	clear(nb.mem[:4])
	mu.Lock()
	fds := nb.fdFor()
	mu.Unlock()
	_, hlp, err := callRunning(request{
		op: opFXTexture,
		a:  [7]uint32{slot, 1, 1, 0, 0, 0},
	}, fds, replyWait)
	if err == nil {
		mu.Lock()
		nb.sent = hlp
		d.fx.texHelper[slot] = hlp
		d.fx.texW[slot], d.fx.texH[slot] = 1, 1
		mu.Unlock()
	}
}

// AbortFX cancels any queued FX passes and item sets on the helper cleanly without presenting.
func (d *Display) AbortFX() error {
	if !d.Caps().FXAbort() {
		return nil
	}
	_, _, err := callRunning(request{op: opFXAbort}, nil, replyWait)
	return err
}

// SetFXPass runs a compiled FXPass shader into target texture slot toSlot (optionally restricted to
// rect; empty rect renders the whole texture) and queues it for self-timed FX redraws.
func (d *Display) SetFXPass(progSlot, toSlot uint32, params [][4]float32, reads uint32, rect image.Rectangle) error {
	return d.SetFXPassEx(progSlot, toSlot, params, reads, rect, false, false)
}

// SetFXPassEx runs an offscreen pass into toSlot with optional v2 flags: oneShot prevents replaying
// the pass on self-timed frames, and withItems flattens queued OP_FX_ITEMS sets into toSlot (pass
// progSlot = ^uint32(0) to clear toSlot transparent and draw items only).
func (d *Display) SetFXPassEx(progSlot, toSlot uint32, params [][4]float32, reads uint32, rect image.Rectangle, oneShot, withItems bool) error {
	maxProgs := d.Caps().MaxPrograms
	if maxProgs == 0 {
		maxProgs = 16
	}
	noBase := withItems && progSlot == ^uint32(0)
	if (!noBase && progSlot >= maxProgs) || toSlot >= FXMaxTextures || (reads>>toSlot&1) != 0 || len(params) > FXMaxParams {
		return errors.New("gpu: invalid FX pass arguments")
	}
	if withItems && !d.Caps().ItemsToTex() {
		return errors.New("gpu: helper does not support items-to-texture pass")
	}
	if err := d.reopen(nil); err != nil {
		return err
	}
	pfds, pb, err := d.writeFXParams(params)
	if err != nil {
		return err
	}
	var a4, a5 uint32
	if !rect.Empty() {
		a4 = uint32(rect.Min.X) | uint32(rect.Min.Y)<<16
		a5 = uint32(rect.Max.X) | uint32(rect.Max.Y)<<16
	}
	nWire := uint32(len(params))
	if oneShot && d.Caps().ItemsToTex() {
		nWire |= fxPassOneShot
	}
	if withItems {
		nWire |= fxPassItems
	}
	_, hlp, err := callRunning(request{
		op: opFXPass,
		a:  [7]uint32{progSlot, toSlot, nWire, reads, a4, a5},
	}, pfds, replyWait)
	if err != nil {
		return err
	}
	mu.Lock()
	d.fx.texRev[toSlot]++
	if pb != nil {
		pb.sent = hlp
	}
	mu.Unlock()
	return nil
}

func (d *Display) writeFXParams(params [][4]float32) ([]int, *buffer, error) {
	if len(params) == 0 {
		return nil, nil, nil
	}
	if len(params) > FXMaxParams {
		return nil, nil, errors.New("gpu: too many FX params")
	}
	need := FXMaxParams * 4 * 4
	if err := sized(&d.fx.params, "techo5-fx-params", need); err != nil {
		return nil, nil, err
	}
	b := d.fx.params
	for i, v := range params {
		off := i * 16
		binary.LittleEndian.PutUint32(b.mem[off:], math.Float32bits(v[0]))
		binary.LittleEndian.PutUint32(b.mem[off+4:], math.Float32bits(v[1]))
		binary.LittleEndian.PutUint32(b.mem[off+8:], math.Float32bits(v[2]))
		binary.LittleEndian.PutUint32(b.mem[off+12:], math.Float32bits(v[3]))
	}
	mu.Lock()
	fds := b.fdFor()
	mu.Unlock()
	return fds, b, nil
}

// SetFXItems uploads a batch of instanced quad items (12 floats each) for the next PresentFX.
func (d *Display) SetFXItems(progSlot, set uint32, items [][12]float32, params [][4]float32, reads uint32) error {
	if progSlot >= FXMaxPrograms || set >= FXMaxItemSets || len(items) > FXMaxItems || len(params) > FXMaxParams {
		return errors.New("gpu: invalid FX items arguments")
	}
	if err := d.reopen(nil); err != nil {
		return err
	}
	var fds []int
	var has uint32
	var ib *buffer
	if len(items) > 0 {
		need := len(items) * 12 * 4
		if err := sizedGrow(&d.fx.items[set], "techo5-fx-items", need); err != nil {
			return err
		}
		ib = d.fx.items[set]
		src := unsafe.Slice((*byte)(unsafe.Pointer(&items[0])), need)
		copy(ib.mem[:need], src)
		mu.Lock()
		if ifds := ib.fdFor(); len(ifds) > 0 {
			fds = append(fds, ifds...)
			has |= 1
		}
		mu.Unlock()
	}
	pfds, pb, err := d.writeFXParams(params)
	if err != nil {
		return err
	}
	if len(pfds) > 0 {
		fds = append(fds, pfds...)
		has |= 2
	}
	_, hlp, err := callRunning(request{
		op: opFXItems,
		a:  [7]uint32{progSlot, uint32(len(items)), uint32(len(params)), reads, set, has},
	}, fds, replyWait)
	if err != nil {
		return err
	}
	mu.Lock()
	if ib != nil {
		ib.sent = hlp
	}
	if pb != nil {
		pb.sent = hlp
	}
	mu.Unlock()
	return nil
}

// PresentFX draws through progSlot, optionally skipping canvas re-upload (skipCanvas), answering
// early on the framebuffer path (ahead), and self-redrawing every everyMs ms for up to untilMs ms.
func (d *Display) PresentFX(src *image.RGBA, skipCanvas, ahead bool, progSlot uint32, params [][4]float32, reads, everyMs, untilMs uint32) error {
	if progSlot >= FXMaxPrograms || len(params) > FXMaxParams {
		return errors.New("gpu: invalid FX present arguments")
	}
	if !skipCanvas {
		b, err := d.bufferOf(src)
		if err != nil {
			return err
		}
		if err := d.reopen(b); err != nil {
			return err
		}
	} else {
		if err := d.reopen(nil); err != nil {
			return err
		}
	}
	pfds, pb, err := d.writeFXParams(params)
	if err != nil {
		return err
	}
	var flags uint32
	if skipCanvas {
		flags |= 1
	}
	if ahead {
		flags |= 2
	}
	_, hlp, err := callRunning(request{
		op: opFXPresent,
		a:  [7]uint32{flags, progSlot, uint32(len(params)), reads, everyMs, untilMs},
	}, pfds, replyWait)
	if err != nil {
		return err
	}
	if pb != nil {
		mu.Lock()
		pb.sent = hlp
		mu.Unlock()
	}
	return nil
}

// PresentFXFrame atomically submits base program + params + all item sets + optional dirty-band
// canvas upload in a single SOCK_SEQPACKET RPC (OP_FX_FRAME, abi >= 2).
func (d *Display) PresentFXFrame(src *image.RGBA, spec FXFrameSpec) (FXFrameResult, error) {
	caps := d.Caps()
	if !caps.FXFrame() {
		return FXFrameResult{}, errors.New("gpu: helper does not support OP_FX_FRAME")
	}
	if spec.BaseSlot >= FXMaxPrograms || len(spec.BaseParams) > FXMaxParams || len(spec.Sets) > FXMaxItemSets {
		return FXFrameResult{}, errors.New("gpu: invalid FX frame arguments")
	}
	if !spec.SkipCanvas {
		b, err := d.bufferOf(src)
		if err != nil {
			return FXFrameResult{}, err
		}
		if err := d.reopen(b); err != nil {
			return FXFrameResult{}, err
		}
	} else {
		if err := d.reopen(nil); err != nil {
			return FXFrameResult{}, err
		}
	}
	totalBytes := fxFrameHdrBytes
	for _, s := range spec.Sets {
		if s.ProgSlot >= FXMaxPrograms || s.SetIdx >= FXMaxItemSets || len(s.Items) > FXMaxItems || len(s.Params) > FXMaxParams {
			return FXFrameResult{}, errors.New("gpu: invalid FX frame item set")
		}
		if len(s.Items) > 0 {
			totalBytes += len(s.Items) * 12 * 4
		}
	}
	if err := sizedGrow(&d.fx.frameBuf, "techo5-fx-frame", totalBytes); err != nil {
		return FXFrameResult{}, err
	}
	fb := d.fx.frameBuf
	d.fx.frameSerial++
	if d.fx.frameSerial == 0 {
		d.fx.frameSerial = 1
	}
	serial := d.fx.frameSerial
	var flags uint32
	if spec.SkipCanvas {
		flags |= fxFrameSkipCanvas
	} else if spec.DirtyY1 > spec.DirtyY0 && caps.CanvasBands() {
		flags |= fxFrameCanvasBand
	}
	if spec.Ahead {
		flags |= fxFrameAhead
	}
	buf := fb.mem[:totalBytes]
	clear(buf[:fxFrameHdrBytes])
	binary.LittleEndian.PutUint32(buf[0:4], fxFrameMagic)
	binary.LittleEndian.PutUint32(buf[4:8], serial)
	binary.LittleEndian.PutUint32(buf[8:12], flags)
	binary.LittleEndian.PutUint32(buf[12:16], spec.BaseSlot)
	binary.LittleEndian.PutUint32(buf[16:20], uint32(len(spec.BaseParams)))
	binary.LittleEndian.PutUint32(buf[20:24], spec.BaseReads)
	binary.LittleEndian.PutUint32(buf[24:28], spec.EveryMs)
	binary.LittleEndian.PutUint32(buf[28:32], spec.UntilMs)
	binary.LittleEndian.PutUint32(buf[32:36], uint32(max(spec.DirtyY0, 0)))
	binary.LittleEndian.PutUint32(buf[36:40], uint32(max(spec.DirtyY1, 0)))
	binary.LittleEndian.PutUint32(buf[40:44], uint32(len(spec.Sets)))
	for i, v := range spec.BaseParams {
		off := 48 + i*16
		binary.LittleEndian.PutUint32(buf[off:], math.Float32bits(v[0]))
		binary.LittleEndian.PutUint32(buf[off+4:], math.Float32bits(v[1]))
		binary.LittleEndian.PutUint32(buf[off+8:], math.Float32bits(v[2]))
		binary.LittleEndian.PutUint32(buf[off+12:], math.Float32bits(v[3]))
	}
	itemOff := fxFrameHdrBytes
	const setStride = 8*4 + FXMaxParams*16 // 544 bytes
	for i, s := range spec.Sets {
		base := 48 + FXMaxParams*16 + i*setStride
		var sflags uint32
		if !s.ReuseVBO || len(s.Items) > 0 {
			sflags |= fxFrameSetUpload
		}
		binary.LittleEndian.PutUint32(buf[base+0:], s.ProgSlot)
		binary.LittleEndian.PutUint32(buf[base+4:], s.Reads)
		binary.LittleEndian.PutUint32(buf[base+8:], uint32(len(s.Items)))
		binary.LittleEndian.PutUint32(buf[base+12:], uint32(len(s.Params)))
		binary.LittleEndian.PutUint32(buf[base+16:], s.SetIdx)
		binary.LittleEndian.PutUint32(buf[base+20:], sflags)
		if len(s.Items) > 0 {
			binary.LittleEndian.PutUint32(buf[base+24:], uint32(itemOff))
			nbytes := len(s.Items) * 12 * 4
			srcBytes := unsafe.Slice((*byte)(unsafe.Pointer(&s.Items[0])), nbytes)
			copy(buf[itemOff:itemOff+nbytes], srcBytes)
			itemOff += nbytes
		}
		for pi, pv := range s.Params {
			poff := base + 32 + pi*16
			binary.LittleEndian.PutUint32(buf[poff:], math.Float32bits(pv[0]))
			binary.LittleEndian.PutUint32(buf[poff+4:], math.Float32bits(pv[1]))
			binary.LittleEndian.PutUint32(buf[poff+8:], math.Float32bits(pv[2]))
			binary.LittleEndian.PutUint32(buf[poff+12:], math.Float32bits(pv[3]))
		}
	}
	mu.Lock()
	fds := fb.fdFor()
	mu.Unlock()
	r, hlp, err := callRunning(request{
		op: opFXFrame,
		a:  [7]uint32{serial, uint32(totalBytes)},
	}, fds, replyWait)
	if err != nil {
		return FXFrameResult{Serial: serial}, err
	}
	mu.Lock()
	fb.sent = hlp
	mu.Unlock()
	return FXFrameResult{
		Serial:         r.wire.a[0],
		FlipSeq:        r.wire.a[1],
		FlipIntervalUs: r.wire.a[2],
	}, nil
}

// RegisterVideoSlot maps a persistent shared memfd (or optional DMA-BUF) video slot into techo5-gpu
// once per generation so frames present via PresentVideoSlot with zero CPU frame copies.
func (d *Display) RegisterVideoSlot(slotIdx uint32, fd, size int, gen uint32, dmabuf bool) error {
	caps := d.Caps()
	if !caps.HasVideoSlots() {
		return errors.New("gpu: helper does not support OP_VIDEO_SLOT")
	}
	if slotIdx >= caps.VideoSlots || fd < 0 || size <= 0 {
		return errors.New("gpu: invalid video slot registration")
	}
	if err := d.reopen(nil); err != nil {
		return err
	}
	var flags uint32
	if dmabuf {
		if !caps.DMABufVideo() {
			return errors.New("gpu: helper does not support DMA-BUF video import")
		}
		flags |= videoSlotDMABuf
	}
	_, _, err := callRunning(request{
		op: opVideoSlot,
		a:  [7]uint32{slotIdx, uint32(size), gen, flags},
	}, []int{fd}, replyWait)
	if err == nil {
		mu.Lock()
		d.fx.vslotBytes[slotIdx] = uint64(size)
		mu.Unlock()
	}
	return err
}

// UnregisterVideoSlot closes a previously registered video slot on the GPU helper.
func (d *Display) UnregisterVideoSlot(slotIdx uint32) error {
	caps := d.Caps()
	if !caps.HasVideoSlots() || slotIdx >= caps.VideoSlots {
		return nil
	}
	mu.Lock()
	d.fx.vslotBytes[slotIdx] = 0
	mu.Unlock()
	_, _, err := callRunning(request{
		op: opVideoSlot,
		a:  [7]uint32{slotIdx, 0, 0, videoSlotUnreg},
	}, nil, replyWait)
	return err
}

func pack14(x, y int) uint32 { return uint32(x&0x3fff) | uint32(y&0x3fff)<<14 }

// PresentVideoSlot presents a frame already residing in persistent video slot slotIdx (generation
// gen) without copying frame bytes into d.mm.
func (d *Display) PresentVideoSlot(slotIdx, gen uint32, f MM21, over image.Rectangle, dmabuf bool) error {
	caps := d.Caps()
	if !caps.HasVideoSlots() {
		return errors.New("gpu: helper does not support OP_PRESENT_VIDEO_SLOT")
	}
	if slotIdx >= caps.VideoSlots {
		return errors.New("gpu: invalid video slot index")
	}
	if err := f.valid(); err != nil {
		return err
	}
	dst := f.Dst
	if dst.Dx() <= 0 || dst.Dy() <= 0 || dst.Min.X < 0 || dst.Min.Y < 0 ||
		dst.Max.X > d.w || dst.Max.Y > d.h {
		return fmt.Errorf("gpu: video slot destination %v out of %dx%d", f.Dst, d.w, d.h)
	}
	if err := d.reopen(nil); err != nil {
		return err
	}
	over = over.Intersect(image.Rect(0, 0, d.w, d.h))
	var a [7]uint32
	skipOver := f.SkipOverlay && !over.Empty() && caps.VideoSkipOverlay()
	a[0] = pack14(f.BufW, f.BufH) | b2u(f.BT709)<<28 | b2u(f.FullRange)<<29 | b2u(f.Nearest)<<30 | b2u(skipOver)<<31
	a[1] = pack14(f.Crop.Min.X, f.Crop.Min.Y) | (slotIdx&0xf)<<28
	a[2] = pack14(f.Crop.Dx(), f.Crop.Dy()) | b2u(dmabuf)<<28 | b2u(f.Linear)<<29
	a[3] = pack14(dst.Min.X, dst.Min.Y) | (gen&0xf)<<28
	a[4] = pack14(dst.Max.X, dst.Max.Y) | ((gen>>4)&0xf)<<28
	if !over.Empty() {
		a[5] = pack14(over.Min.X, over.Min.Y)
		a[6] = pack14(over.Max.X, over.Max.Y)
	}
	a[5] |= ((gen >> 8) & 0xf) << 28
	a[6] |= ((gen >> 12) & 0xf) << 28
	_, err := doRunning(request{op: opPresentVideoSlot, a: a}, nil, replyWait)
	if err == nil && !dmabuf {
		mu.Lock()
		d.recordVideoGLBytesLocked(f.Linear, f.BufW, f.BufH)
		mu.Unlock()
	}
	return err
}
