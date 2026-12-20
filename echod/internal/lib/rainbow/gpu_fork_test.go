package rainbow

import (
	"image"
	"image/color"
	"testing"
	"time"
)

// TestReadyForGPUAndSettled pins the two gates the GPU perimeter glow checks around a Rainbow turn:
// ReadyForGPU, asked BEFORE Begin so a GPU probe never steals the first lit frame's entry capture
// (wasLit), and Settled, asked after Begin for the frame in hand.
func TestReadyForGPUAndSettled(t *testing.T) {
	// A freshly constructed Screen has never been lit: the GPU must not take the first frame's
	// entry capture.
	var s Screen
	if s.ReadyForGPU() {
		t.Fatal("fresh Screen reports ReadyForGPU")
	}

	// Without wasLit, even full visibility is not ready: the first lit frame's entry wave belongs
	// to the CPU.
	var fresh Screen
	fresh.vis = 1.0
	if fresh.ReadyForGPU() {
		t.Fatal("ReadyForGPU without wasLit")
	}

	// The light is coming on but not yet fully up (vis <= 0.98): still the entry wave's time.
	s.wasLit = true
	s.vis = 0.5
	if s.ReadyForGPU() {
		t.Fatal("ReadyForGPU with the light half up")
	}
	s.vis = 0.98
	if s.ReadyForGPU() {
		t.Fatal("ReadyForGPU at vis 0.98 (the gate is strictly above 0.98)")
	}

	// Fully lit, but the entry wave is still up (src != nil): wait for it to finish.
	s.vis = 1.0
	s.src = &entrySrc{}
	if s.ReadyForGPU() {
		t.Fatal("ReadyForGPU while the entry wave is still up")
	}

	// Entry over, but the frosted card is still moving or resizing: wait for it to settle.
	s.src = nil
	s.card = card{shown: true} // up, but not settled: alpha < 1
	if !s.card.moving() {
		t.Fatal("test setup: an up card at alpha 0 should be moving")
	}
	if s.ReadyForGPU() {
		t.Fatal("ReadyForGPU while the card is moving")
	}
	s.card = card{}

	// Everything settled: ReadyForGPU. Settled also wants Begin's frame, which is not there yet.
	if !s.ReadyForGPU() {
		t.Fatal("settled Screen not ReadyForGPU")
	}
	if s.Settled() {
		t.Fatal("Settled before any Begin frame")
	}
	s.frame = frame{g: newGeometry(showW, showH), on: true, glowing: true}
	if !s.Settled() {
		t.Fatal("a settled, glowing, non-entering frame is not Settled")
	}

	// A frame still entering (the entry wave drawing) is not settled, however else it stands.
	s.frame.entering = true
	if s.Settled() {
		t.Fatal("Settled during the entry")
	}
	s.frame.entering = false

	// The entry capture reappearing takes both gates down again, frame and all.
	s.src = &entrySrc{}
	if s.ReadyForGPU() {
		t.Fatal("ReadyForGPU while src is set again")
	}
	if s.Settled() {
		t.Fatal("Settled while src is set again")
	}
	s.src = nil
	if !s.ReadyForGPU() || !s.Settled() {
		t.Fatal("not ready/settled again once src is cleared")
	}
}

func TestRainbowDotPremultipliedAlpha(t *testing.T) {
	trans := image.NewRGBA(image.Rect(0, 0, 48, 48))
	dot(trans, 24, 24, 10, 0.7)

	nonZero := 0
	for y := 0; y < 48; y++ {
		for x := 0; x < 48; x++ {
			i := trans.PixOffset(x, y)
			r, g, b, a := trans.Pix[i], trans.Pix[i+1], trans.Pix[i+2], trans.Pix[i+3]
			if r > a || g > a || b > a {
				t.Fatalf("non-premultiplied pixel at (%d,%d): RGBA(%d,%d,%d,%d)", x, y, r, g, b, a)
			}
			if a > 0 {
				nonZero++
			}
		}
	}
	if nonZero == 0 {
		t.Fatal("dot wrote no alpha onto transparent canvas")
	}

	bg := color.RGBA{40, 80, 120, 255}
	opaque := image.NewRGBA(image.Rect(0, 0, 48, 48))
	for i := 0; i+3 < len(opaque.Pix); i += 4 {
		opaque.Pix[i], opaque.Pix[i+1], opaque.Pix[i+2], opaque.Pix[i+3] = bg.R, bg.G, bg.B, 255
	}
	dot(opaque, 24, 24, 10, 0.7)

	for y := 0; y < 48; y++ {
		for x := 0; x < 48; x++ {
			i := trans.PixOffset(x, y)
			sr, sg, sb, sa := uint32(trans.Pix[i]), uint32(trans.Pix[i+1]), uint32(trans.Pix[i+2]), uint32(trans.Pix[i+3])
			inv := 255 - sa
			cr := int(sr + (uint32(bg.R)*inv+127)/255)
			cg := int(sg + (uint32(bg.G)*inv+127)/255)
			cb := int(sb + (uint32(bg.B)*inv+127)/255)
			for _, d := range []int{cr - int(opaque.Pix[i]), cg - int(opaque.Pix[i+1]), cb - int(opaque.Pix[i+2])} {
				if d < -2 || d > 2 {
					t.Fatalf("pixel (%d,%d) diff %d exceeds tolerance", x, y, d)
				}
			}
		}
	}
}

func TestGPURainbowFullLifecycleAndFallback(t *testing.T) {
	var s Screen
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	dst := image.NewRGBA(image.Rect(0, 0, 320, 160))

	// Frame 0: turn starts -> entry begins without allocating CPU entrySrc.
	s.Begin(320, 160, t0, Turn{Phase: "listening", Level: 0.4})
	gf := s.GPUFrame()
	if !gf.Active || !gf.On || !gf.Entering || gf.EntryAge != 0 {
		t.Fatalf("frame 0 GPUFrame = %+v, want Active/On/Entering at age 0", gf)
	}
	if s.CardNeedsDraw() {
		t.Fatal("frame 0 should not need card draw before cardFrom")
	}
	// MarkGPUEntering makes a second same-timestamp Begin idempotent (as in renderer.draw).
	s.MarkGPUEntering()
	s.Begin(320, 160, t0, Turn{Phase: "listening", Level: 0.4})
	if !s.GPUFrame().Entering {
		t.Fatal("second same-timestamp Begin dropped Entering")
	}
	s.FinishNoGlow(dst, Faces{})
	if s.src != nil {
		t.Fatal("FinishNoGlow must not allocate CPU entrySrc")
	}
	if !s.Busy() {
		t.Fatal("Screen must report Busy during GPU entry")
	}

	// Mid-entry (0.5 s): GPU skip preserves gpuEntering and ramps vis.
	for i := 1; i <= 10; i++ {
		s.Begin(320, 160, t0.Add(time.Duration(i)*50*time.Millisecond), Turn{Phase: "listening", Level: 0.5})
		gf = s.GPUFrame()
		s.ConsumeGPUSkip()
	}
	if !gf.Entering || gf.Vis <= 0.2 || s.src != nil {
		t.Fatalf("mid-entry state unexpected: %+v src=%v", gf, s.src)
	}

	// Past entryEnd (1.6 s): entry ends, vis settles near 1.0, gpuEntering clears.
	for i := 11; i <= 32; i++ {
		s.Begin(320, 160, t0.Add(time.Duration(i)*50*time.Millisecond), Turn{Phase: "listening", Level: 0.5})
		gf = s.GPUFrame()
		s.ConsumeGPUSkip()
	}
	if gf.Entering || gf.Vis < 0.98 || s.gpuEntering {
		t.Fatalf("settled state unexpected: %+v gpuEntering=%v", gf, s.gpuEntering)
	}

	// Exit: turn ends -> Active stays true while vis decays smoothly to 0.
	exited := false
	for i := 33; i <= 120; i++ {
		s.Begin(320, 160, t0.Add(time.Duration(i)*50*time.Millisecond), Turn{Phase: ""})
		gf = s.GPUFrame()
		if !gf.Active {
			exited = true
			break
		}
		if gf.On {
			t.Fatalf("exit frame %d still On", i)
		}
		s.ConsumeGPUSkip()
	}
	if !exited || s.Busy() {
		t.Fatalf("exit did not settle cleanly: exited=%v busy=%v vis=%v", exited, s.Busy(), s.vis)
	}

	// Fallback safety: if CPU Finish runs mid-GPU-entry (s.src == nil), it captures safely without panic.
	var fb Screen
	fb.Begin(320, 160, t0, Turn{Phase: "listening", Level: 0.3})
	fb.FinishNoGlow(dst, Faces{})
	fb.Begin(320, 160, t0.Add(100*time.Millisecond), Turn{Phase: "listening", Level: 0.3})
	fb.Finish(dst, Faces{})
	if fb.src == nil {
		t.Fatal("CPU Finish fallback mid-GPU-entry did not capture entrySrc")
	}
	if fb.src.made != nil {
		<-fb.src.made
	}
}

// TestGPURainbowCardGrowsAndScrollsAcrossDoubleBegin pins Opus Must-Fix #2: calling Begin twice
// with the same timestamp (once in tryGPURainbow, then again inside renderer.draw) must remain
// idempotent so frame.dt is preserved and the frosted card's height spring and reply scroll work.
func TestGPURainbowCardGrowsAndScrollsAcrossDoubleBegin(t *testing.T) {
	var s Screen
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	dst := image.NewRGBA(image.Rect(0, 0, showW, showH))
	f := Faces{Heard: face(t, 26), Reply: face(t, 34)}
	longReply := "One two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen sixteen seventeen eighteen nineteen twenty twenty-one twenty-two twenty-three twenty-four twenty-five twenty-six twenty-seven twenty-eight twenty-nine thirty thirty-one thirty-two."

	for i := 0; i <= 50; i++ {
		now := t0.Add(time.Duration(i) * 50 * time.Millisecond)
		said := 0.0
		if i >= 24 {
			said = min(float64(i-24)/20.0, 1.0)
		}
		turn := Turn{Phase: "replying", Level: 0.4, Heard: "Tell me a long story", Reply: longReply, Said: said}
		s.Begin(showW, showH, now, turn)
		s.MarkGPUEntering()
		// Second Begin with identical timestamp (mirrors renderer.draw calling rainbowBegin).
		s.Begin(showW, showH, now, turn)
		s.FinishNoGlow(dst, f)
	}
	if !s.card.shown || s.card.cur == nil {
		t.Fatal("expected frosted card to be shown with reply words")
	}
	if s.card.h < s.card.cur.height-4 {
		t.Fatalf("card height stuck at %.2f, want convergence near %.2f", s.card.h, s.card.cur.height)
	}
	if !s.card.cur.scrolls() {
		t.Fatal("test setup: longReply should require scrolling")
	}
	if s.card.cur.scroll <= 0.5 {
		t.Fatalf("card reply scroll stuck at %.3f, want advancement > 0.5 lines", s.card.cur.scroll)
	}
}
