package rainbow

import "image"

// GPUFrame describes the current Begin frame's animation parameters so the GPU shader can drive
// the complete Rainbow lifecycle (entry wave -> settled perimeter aura -> exit decay) without
// spawning the 3-core CPU entry blur or CPU glow buffers.
type GPUFrame struct {
	Active     bool    // Begin produced a live frame (entry, settled, or exit)
	On         bool    // voice turn is currently lit
	Entering   bool    // inside the 1.4 s entry wave
	EntryAge   float64 // seconds since entry began
	Vis        float64 // 0..1 perimeter light visibility
	Boost      float64 // 0..1 right-edge entry push
	CardMoving bool    // frosted card is animating, pulsing, or scrolling
	CardUp     bool    // frosted card is currently visible
}

// GPUFrame returns the animation state for the frame most recently prepared by Begin.
func (s *Screen) GPUFrame() GPUFrame {
	fr := s.frame
	return GPUFrame{
		Active:     fr.g != nil,
		On:         fr.on,
		Entering:   fr.entering,
		EntryAge:   fr.a,
		Vis:        s.vis,
		Boost:      s.boost,
		CardMoving: s.card.moving(),
		CardUp:     s.card.up(),
	}
}

// CardNeedsDraw reports whether the current Begin frame needs FinishNoGlow to draw or animate the
// frosted card (appearing, resizing, pulsing thinking dots, scrolling reply, changing text, or
// fading out). When false, the GPU can reuse canvas_tex directly at 0% CPU.
func (s *Screen) CardNeedsDraw() bool {
	fr := s.frame
	if fr.g == nil {
		return false
	}
	t := fr.t
	reply := (t.Phase == "replying" || t.Phase == "lingering") && t.Reply != ""
	has := t.Heard != "" || t.Phase == "thinking" || reply
	want := fr.on && s.vis > 0.6 && fr.a >= cardFrom
	wanted := has && (want || (t.Phase == "lingering" && s.card.shown))
	if wanted != s.card.shown {
		return true
	}
	if s.card.moving() {
		return true
	}
	if s.card.shown && s.card.cur != nil {
		key := t.Heard
		if reply {
			key = t.Heard + "\x00" + t.Reply
		}
		if s.card.cur.key != key {
			return true
		}
	}
	return false
}

// MarkGPUEntering preserves the entry-wave state across an idempotent same-timestamp Begin call
// inside renderer.draw when the GPU path renders the base/card frame via FinishNoGlow.
func (s *Screen) MarkGPUEntering() {
	if s.frame.g != nil {
		s.gpuEntering = s.frame.entering
	}
}

// ConsumeGPUSkip finalizes a Begin frame when the GPU reuses canvas_tex without calling Finish or
// FinishNoGlow, keeping entry state active across skipped frames.
func (s *Screen) ConsumeGPUSkip() {
	fr := s.frame
	s.frame = frame{g: fr.g}
	if fr.g != nil {
		s.gpuEntering = fr.entering
	}
}

// ReadyForGPU reports whether the Rainbow turn's entry wave is finished, the perimeter light is at
// full visibility, and the frosted card has finished moving/resizing — checked BEFORE calling Begin
// so a probe that only handles settled frames never steals the first-frame entry capture (wasLit).
func (s *Screen) ReadyForGPU() bool {
	return s.wasLit && s.vis > 0.98 && s.src == nil && !s.gpuEntering && !s.card.moving()
}

// Settled reports whether the current Begin frame is ready for settled-only GPU perimeter glow.
func (s *Screen) Settled() bool {
	fr := s.frame
	return fr.g != nil && fr.on && fr.glowing && !fr.entering && s.src == nil && s.vis > 0.98 && !s.card.moving()
}

// FinishNoGlow updates the frosted card (if visible) and records GPU entry state while skipping
// CPU entry capture, CPU entry wave, CPU glowEnd and CPU corner darkening so the GPU renders
// entry, perimeter aura, exit decay and rounded corners at 60 fps without baking them into canvas.
func (s *Screen) FinishNoGlow(dst *image.RGBA, f Faces) image.Rectangle {
	fr := s.frame
	s.frame = frame{g: fr.g}
	if fr.g == nil {
		return image.Rectangle{}
	}
	s.gpuEntering = fr.entering
	g := fr.g
	cr := s.card.update(g, fr.now, fr.dt, fr.t, fr.on && s.vis > 0.6 && fr.a >= cardFrom, f)
	if !cr.Empty() {
		s.card.frost(dst, g, cr)
		s.card.draw(dst, g, fr.now)
	}
	return s.card.at
}
