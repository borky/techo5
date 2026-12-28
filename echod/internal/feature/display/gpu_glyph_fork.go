//go:build !dot && !spot

package display

import (
	"image"
	"image/color"
	"image/draw"

	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

// Fork-only GPU Glyph / Text Atlas:
// Packs antialiased glyphs for a font.Face + color into a compact horizontal RGBA strip that can
// be embedded directly below an existing cached texture (t4 or t6) — requiring zero new shader
// slots and zero extra texture units. Renders crisp 60 fps live numeric/text readouts (slider %,
// Kelvin values, volume %, elapsed media time) via existing fxProgQuadT4 / fxProgQuadT6 quads
// with zero CPU repaints during animation or dragging.

const (
	gpuGlyphDigitsCharset = "0123456789%K°.:/-+ ·—"
	gpuGlyphFullCharset   = "0123456789%K°.:/-+ ·—ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

type gpuGlyphMetrics struct {
	srcX     int
	srcY     int
	w        int
	h        int
	bearingX int // offset from pen X to glyph left edge
	bearingY int // offset from baseline Y to glyph top edge (typically negative)
	advance  int // horizontal pen advance in pixels
}

type gpuGlyphAtlas struct {
	face    font.Face
	col     color.RGBA
	ascent  int
	descent int
	lineH   int
	texW    int
	texH    int
	glyphs  map[rune]gpuGlyphMetrics
}

// buildGPUGlyphAtlas lays out every unique rune in charset into rows of width <= maxW with 2 px
// padding between cells so GL sampling never bleeds across neighboring glyphs.
func buildGPUGlyphAtlas(face font.Face, col color.RGBA, maxW int, charset string) *gpuGlyphAtlas {
	if face == nil {
		return nil
	}
	if maxW < 64 {
		maxW = 256
	}
	if charset == "" {
		charset = gpuGlyphDigitsCharset
	}
	met := face.Metrics()
	asc := met.Ascent.Ceil()
	desc := met.Descent.Ceil()
	lineH := max(1, asc+desc)

	a := &gpuGlyphAtlas{
		face:    face,
		col:     col,
		ascent:  asc,
		descent: desc,
		lineH:   lineH,
		glyphs:  make(map[rune]gpuGlyphMetrics, len(charset)),
	}

	const pad = 2
	curX, curY, rowH := pad, pad, 0
	usedW := 0

	for _, rn := range charset {
		if _, dup := a.glyphs[rn]; dup {
			continue
		}
		bounds, adv, ok := face.GlyphBounds(rn)
		if !ok {
			if a2, ok2 := face.GlyphAdvance(rn); ok2 {
				adv = a2
			} else {
				continue
			}
		}
		advPx := adv.Round()
		minX := bounds.Min.X.Floor()
		minY := bounds.Min.Y.Floor()
		maxX := bounds.Max.X.Ceil()
		maxY := bounds.Max.Y.Ceil()
		gw := max(0, maxX-minX)
		gh := max(0, maxY-minY)
		if gw == 0 || gh == 0 {
			// Whitespace glyph: track advance only, no pixels needed.
			a.glyphs[rn] = gpuGlyphMetrics{advance: advPx}
			continue
		}
		if curX+gw+pad > maxW && curX > pad {
			curX = pad
			curY += rowH + pad
			rowH = 0
		}
		a.glyphs[rn] = gpuGlyphMetrics{
			srcX:     curX,
			srcY:     curY,
			w:        gw,
			h:        gh,
			bearingX: minX,
			bearingY: minY,
			advance:  advPx,
		}
		if curX+gw+pad > usedW {
			usedW = curX + gw + pad
		}
		if gh > rowH {
			rowH = gh
		}
		curX += gw + pad
	}

	a.texW = min(maxW, max(pad*2, usedW))
	a.texH = max(pad*2, curY+rowH+pad)
	return a
}

// paintInto rasterizes all packed glyphs into dst starting at row originY using premultiplied RGBA
// matching fxTexQuadShader's GL_ONE / GL_ONE_MINUS_SRC_ALPHA blend mode.
func (a *gpuGlyphAtlas) paintInto(dst *image.RGBA, originY int) {
	if a == nil || dst == nil || a.face == nil {
		return
	}
	src := image.NewUniform(a.col)
	for rn, gm := range a.glyphs {
		if gm.w <= 0 || gm.h <= 0 {
			continue
		}
		cell := image.Rect(
			dst.Rect.Min.X+gm.srcX,
			dst.Rect.Min.Y+originY+gm.srcY,
			dst.Rect.Min.X+gm.srcX+gm.w,
			dst.Rect.Min.Y+originY+gm.srcY+gm.h,
		).Intersect(dst.Rect)
		if cell.Empty() {
			continue
		}
		sub := dst.SubImage(cell).(*image.RGBA)
		draw.Draw(sub, cell, image.Transparent, image.Point{}, draw.Src)
		d := font.Drawer{
			Dst:  sub,
			Src:  src,
			Face: a.face,
			Dot:  fixed.P(cell.Min.X-gm.bearingX, cell.Min.Y-gm.bearingY),
		}
		d.DrawString(string(rn))
	}
}

// measure returns the exact horizontal advance width in pixels of s.
func (a *gpuGlyphAtlas) measure(s string) int {
	if a == nil || s == "" {
		return 0
	}
	w := 0
	for _, rn := range s {
		if gm, ok := a.glyphs[rn]; ok {
			w += gm.advance
		}
	}
	return w
}

// emitQuads appends fxTexQuadShader quads ([dstX0, dstY0, dstX1, dstY1, srcX0, srcY0, srcX1, srcY1, 0, alpha, 0, 0])
// for every visible rune in s, optionally clipped to clip.
func (a *gpuGlyphAtlas) emitQuads(s string, x, baselineY, originY int, clip image.Rectangle, alpha float32, dst [][12]float32) [][12]float32 {
	if a == nil || s == "" || alpha <= 0.002 {
		return dst
	}
	penX := x
	for _, rn := range s {
		gm, ok := a.glyphs[rn]
		if !ok {
			continue
		}
		if gm.w > 0 && gm.h > 0 {
			dx0 := float32(penX + gm.bearingX)
			dy0 := float32(baselineY + gm.bearingY)
			dx1 := dx0 + float32(gm.w)
			dy1 := dy0 + float32(gm.h)
			sx0 := float32(gm.srcX)
			sy0 := float32(originY + gm.srcY)
			sx1 := sx0 + float32(gm.w)
			sy1 := sy0 + float32(gm.h)

			if !clip.Empty() {
				cx0 := max(dx0, float32(clip.Min.X))
				cy0 := max(dy0, float32(clip.Min.Y))
				cx1 := min(dx1, float32(clip.Max.X))
				cy1 := min(dy1, float32(clip.Max.Y))
				if cx1 <= cx0 || cy1 <= cy0 {
					penX += gm.advance
					continue
				}
				sx0 += cx0 - dx0
				sy0 += cy0 - dy0
				sx1 -= dx1 - cx1
				sy1 -= dy1 - cy1
				dx0, dy0, dx1, dy1 = cx0, cy0, cx1, cy1
			}
			dst = append(dst, [12]float32{
				dx0, dy0, dx1, dy1,
				sx0, sy0, sx1, sy1,
				0, alpha, 0, 0,
			})
		}
		penX += gm.advance
	}
	return dst
}

// emitRightAlignedQuads renders s right-aligned to rightX.
func (a *gpuGlyphAtlas) emitRightAlignedQuads(s string, rightX, baselineY, originY int, clip image.Rectangle, alpha float32, dst [][12]float32) [][12]float32 {
	if a == nil || s == "" {
		return dst
	}
	return a.emitQuads(s, rightX-a.measure(s), baselineY, originY, clip, alpha, dst)
}

// emitCenteredQuads renders s horizontally centered around centerX.
func (a *gpuGlyphAtlas) emitCenteredQuads(s string, centerX, baselineY, originY int, clip image.Rectangle, alpha float32, dst [][12]float32) [][12]float32 {
	if a == nil || s == "" {
		return dst
	}
	return a.emitQuads(s, centerX-a.measure(s)/2, baselineY, originY, clip, alpha, dst)
}
