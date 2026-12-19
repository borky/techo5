package rainbow

import "testing"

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
