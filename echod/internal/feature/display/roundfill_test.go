//go:build !dot

package display

import (
	"bytes"
	"image"
	"image/color"
	"math"
	"math/rand/v2"
	"testing"
)

// roundFillEveryRow is roundFill as it was before it kept the coverage of the rows between its corners'
// curves. Uses r.blendAt so the fork's premultiplied-alpha fixed-point blend is compared identically.
func (r *paint) roundFillEveryRow(b image.Rectangle, rad float64, top, bottom color.RGBA) {
	x0, y0, x1, y1 := rectF(b)
	corner := min(int(math.Ceil(rad))+1, b.Dx()/2)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		c := lerp(top, bottom, clamp01((float64(y)-y0)/(y1-y0)))
		for x := b.Min.X - 1; x < b.Min.X+corner; x++ {
			r.blendAt(x, y, c, clamp01(0.5-rrDist(float64(x)+0.5, float64(y)+0.5, x0, y0, x1, y1, rad)))
		}
		for x := b.Max.X - corner; x <= b.Max.X; x++ {
			r.blendAt(x, y, c, clamp01(0.5-rrDist(float64(x)+0.5, float64(y)+0.5, x0, y0, x1, y1, rad)))
		}
		r.span(y, b.Min.X+corner, b.Max.X-corner, c)
	}
}

// roundFill draws exactly what it did when it worked every row's corners out: cards, pills and
// circles, radii under half a pixel and past what it keeps, gradients, and shapes off the canvas.
func TestRoundFillSameAsEveryRow(t *testing.T) {
	rng := rand.New(rand.NewPCG(2, 1063))
	type tc struct {
		b         image.Rectangle
		rad       float64
		top, bott color.RGBA
	}
	cases := []tc{
		{image.Rect(40, 100, 330, 250), 16, color.RGBA{30, 32, 36, 255}, color.RGBA{24, 26, 30, 255}},  // a card
		{image.Rect(200, 300, 240, 340), 20, color.RGBA{60, 60, 60, 255}, color.RGBA{60, 60, 60, 255}}, // a badge
		{image.Rect(10, 10, 300, 60), 25, color.RGBA{200, 100, 0, 255}, color.RGBA{0, 100, 200, 255}},  // a pill
		{image.Rect(0, 0, 50, 50), 0.3, color.RGBA{255, 255, 255, 255}, color.RGBA{0, 0, 0, 255}},
		{image.Rect(-20, 400, 460, 520), 90, color.RGBA{1, 2, 3, 255}, color.RGBA{250, 2, 3, 255}}, // past the keep
	}
	for range 400 {
		x, y := rng.IntN(560)-40, rng.IntN(560)-40
		b := image.Rect(x, y, x+rng.IntN(300)+1, y+rng.IntN(300)+1)
		cases = append(cases, tc{b, rng.Float64() * 80, color.RGBA{uint8(rng.IntN(256)), uint8(rng.IntN(256)), uint8(rng.IntN(256)), 255},
			color.RGBA{uint8(rng.IntN(256)), uint8(rng.IntN(256)), uint8(rng.IntN(256)), 255}})
	}
	for _, c := range cases {
		want := &paint{dst: image.NewRGBA(image.Rect(0, 0, 480, 480)), w: 480, h: 480}
		got := &paint{dst: image.NewRGBA(want.dst.Rect), w: 480, h: 480}
		for i := range want.dst.Pix {
			want.dst.Pix[i] = uint8(i * 13)
		}
		copy(got.dst.Pix, want.dst.Pix)
		want.roundFillEveryRow(c.b, c.rad, c.top, c.bott)
		got.roundFill(c.b, c.rad, c.top, c.bott)
		if !bytes.Equal(want.dst.Pix, got.dst.Pix) {
			t.Fatalf("roundFill(%v, %v) differs from working every row out", c.b, c.rad)
		}
	}
}
