package termview

import (
	"image"
	"image/draw"
)

// Downscale resizes src to widthPx x heightPx by averaging the source pixels
// each destination pixel covers. It only shrinks; a larger target keeps the
// source size.
func Downscale(src image.Image, widthPx, heightPx int) *image.RGBA {
	rgba := toRGBA(src)
	srcW, srcH := rgba.Rect.Dx(), rgba.Rect.Dy()
	if widthPx > srcW {
		widthPx = srcW
	}
	if heightPx > srcH {
		heightPx = srcH
	}
	if widthPx <= 0 || heightPx <= 0 {
		return image.NewRGBA(image.Rect(0, 0, 0, 0))
	}
	if widthPx == srcW && heightPx == srcH {
		return rgba
	}
	dst := image.NewRGBA(image.Rect(0, 0, widthPx, heightPx))
	for dy := 0; dy < heightPx; dy++ {
		y0 := dy * srcH / heightPx
		y1 := maxInt((dy+1)*srcH/heightPx, y0+1)
		for dx := 0; dx < widthPx; dx++ {
			x0 := dx * srcW / widthPx
			x1 := maxInt((dx+1)*srcW/widthPx, x0+1)
			var r, g, b, a, n uint32
			for sy := y0; sy < y1; sy++ {
				row := rgba.Pix[sy*rgba.Stride+x0*4 : sy*rgba.Stride+x1*4]
				for i := 0; i < len(row); i += 4 {
					r += uint32(row[i])
					g += uint32(row[i+1])
					b += uint32(row[i+2])
					a += uint32(row[i+3])
					n++
				}
			}
			o := dy*dst.Stride + dx*4
			dst.Pix[o] = uint8(r / n)
			dst.Pix[o+1] = uint8(g / n)
			dst.Pix[o+2] = uint8(b / n)
			dst.Pix[o+3] = uint8(a / n)
		}
	}
	return dst
}

func toRGBA(src image.Image) *image.RGBA {
	if rgba, ok := src.(*image.RGBA); ok && rgba.Rect.Min == (image.Point{}) {
		return rgba
	}
	bounds := src.Bounds()
	rgba := image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	draw.Draw(rgba, rgba.Rect, src, bounds.Min, draw.Src)
	return rgba
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
