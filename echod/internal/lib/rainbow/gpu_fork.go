package rainbow

import "image"

// ReadyForGPU reports whether the Rainbow turn's entry wave is finished, the perimeter light is at
// full visibility, and the frosted card has finished moving/resizing — checked BEFORE calling Begin
// so a GPU probe never steals the first-frame entry capture (wasLit).
func (s *Screen) ReadyForGPU() bool {
	return s.wasLit && s.vis > 0.98 && s.src == nil && !s.card.moving()
}

// Settled reports whether the current Begin frame is ready for GPU perimeter glow rendering.
func (s *Screen) Settled() bool {
	fr := s.frame
	return fr.g != nil && fr.on && fr.glowing && !fr.entering && s.src == nil && s.vis > 0.98 && !s.card.moving()
}

// FinishNoGlow runs the same card frost, rounded corners and card text steps as Finish, but skips
// s.glowEnd so the caller can drive the animated perimeter glow directly on the GPU without
// double-drawing it over a frozen CPU glow.
func (s *Screen) FinishNoGlow(dst *image.RGBA, f Faces) image.Rectangle {
	fr := s.frame
	s.frame = frame{g: fr.g}
	if fr.g == nil {
		return image.Rectangle{}
	}
	g := fr.g
	cr := s.card.update(g, fr.now, fr.dt, fr.t, fr.on && s.vis > 0.6 && fr.a >= cardFrom, f)
	if !cr.Empty() {
		s.card.frost(dst, g, cr)
	}
	corners(dst, g, min(1, 5*s.vis))
	if !cr.Empty() {
		s.card.draw(dst, g, fr.now)
	}
	return s.card.at
}
