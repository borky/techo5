//go:build !dot

package display

import (
	"image"
	"image/color"
	"math"
)

// The blend the deck's glass is made of (render_glass.go), which a press is shown with on both panels
// too (press_draw.go).

// glassFill blends c over a rounded rectangle, from aTop at the top to aBottom at the foot.
func (r *paint) glassFill(b image.Rectangle, rad float64, c color.RGBA, aTop, aBottom float64) {
	x0, y0, x1, y1 := rectF(b)
	corner := min(int(math.Ceil(rad))+1, b.Dx()/2)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		a := aTop + (aBottom-aTop)*clamp01((float64(y)-y0)/(y1-y0))
		for x := b.Min.X - 1; x < b.Min.X+corner; x++ {
			r.blendAt(x, y, c, a*clamp01(0.5-rrDist(float64(x)+0.5, float64(y)+0.5, x0, y0, x1, y1, rad)))
		}
		for x := b.Max.X - corner; x <= b.Max.X; x++ {
			r.blendAt(x, y, c, a*clamp01(0.5-rrDist(float64(x)+0.5, float64(y)+0.5, x0, y0, x1, y1, rad)))
		}
		r.blendSpan(y, b.Min.X+corner, b.Max.X-corner, c, a)
	}
}

// blendSpan blends c over a row from x0 to x1 at opacity a, in fixed point.
func (r *paint) blendSpan(y, x0, x1 int, c color.RGBA, a float64) {
	if !(a > 0) || y < r.dst.Rect.Min.Y || y >= r.dst.Rect.Max.Y {
		return
	}
	x0, x1 = max(x0, r.dst.Rect.Min.X), min(x1, r.dst.Rect.Max.X)
	if x0 >= x1 {
		return
	}
	if a >= 1 {
		r.span(y, x0, x1, c)
		return
	}
	k := uint32(a*65536 + 0.5)
	inv := 65536 - k
	cr, cg, cb, ca := uint32(c.R)*k+32768, uint32(c.G)*k+32768, uint32(c.B)*k+32768, 255*k+32768
	row := r.dst.Pix[r.dst.PixOffset(x0, y):r.dst.PixOffset(x1, y)]
	for i := 0; i < len(row); i += 4 {
		row[i] = uint8((uint32(row[i])*inv + cr) >> 16)
		row[i+1] = uint8((uint32(row[i+1])*inv + cg) >> 16)
		row[i+2] = uint8((uint32(row[i+2])*inv + cb) >> 16)
		if row[i+3] != 255 {
			row[i+3] = uint8((uint32(row[i+3])*inv + ca) >> 16)
		}
	}
}

// blendSpanFrom blends pixels from under (a full-screen buffer matching r.dst) over row y from x0
// to x1 at opacity a, so scroll edge fades preserve card gradients and skin-pack textures.
func (r *paint) blendSpanFrom(y, x0, x1 int, under []uint8, a float64) {
	if !(a > 0) || y < r.dst.Rect.Min.Y || y >= r.dst.Rect.Max.Y || len(under) != len(r.dst.Pix) {
		return
	}
	x0, x1 = max(x0, r.dst.Rect.Min.X), min(x1, r.dst.Rect.Max.X)
	if x0 >= x1 {
		return
	}
	start, end := r.dst.PixOffset(x0, y), r.dst.PixOffset(x1, y)
	if a >= 1 {
		copy(r.dst.Pix[start:end], under[start:end])
		return
	}
	k := uint32(a*65536 + 0.5)
	inv := 65536 - k
	dst := r.dst.Pix[start:end]
	src := under[start:end]
	for i := 0; i < len(dst); i += 4 {
		dst[i] = uint8((uint32(dst[i])*inv + uint32(src[i])*k + 32768) >> 16)
		dst[i+1] = uint8((uint32(dst[i+1])*inv + uint32(src[i+1])*k + 32768) >> 16)
		dst[i+2] = uint8((uint32(dst[i+2])*inv + uint32(src[i+2])*k + 32768) >> 16)
		dst[i+3] = uint8((uint32(dst[i+3])*inv + uint32(src[i+3])*k + 32768) >> 16)
	}
}

// glassGlow is a soft light around a rounded rectangle, spread wide, fading out from its edge.
func (r *paint) glassGlow(b image.Rectangle, rad, spread float64, c color.RGBA, a float64) {
	x0, y0, x1, y1 := rectF(b)
	s := int(math.Ceil(spread))
	for y := b.Min.Y - s; y < b.Max.Y+s; y++ {
		inside := y > b.Min.Y+int(rad) && y < b.Max.Y-int(rad)
		for x := b.Min.X - s; x < b.Max.X+s; x++ {
			if inside && x > b.Min.X && x < b.Max.X {
				x = b.Max.X - 1
				continue
			}
			d := rrDist(float64(x)+0.5, float64(y)+0.5, x0, y0, x1, y1, rad)
			if d <= 0 || d >= spread {
				continue
			}
			f := 1 - d/spread
			r.blendAt(x, y, c, a*f*f)
		}
	}
}
