package termview

import (
	"bytes"
	"fmt"
	"image"
)

// EncodeBlocks draws img with upper-half-block characters, one cell per two
// vertically stacked pixels, starting at the 0-based cell (col, row). img must
// be cols x 2*rows pixels. trueColor selects 24-bit SGR colors over the
// 256-color cube.
func EncodeBlocks(img *image.RGBA, col, row int, trueColor bool) []byte {
	cols, pixelRows := img.Rect.Dx(), img.Rect.Dy()
	var out bytes.Buffer
	for cellRow := 0; cellRow*2 < pixelRows; cellRow++ {
		fmt.Fprintf(&out, "\x1b[%d;%dH", row+cellRow+1, col+1)
		lastFg, lastBg := [3]uint8{}, [3]uint8{}
		haveColors := false
		for x := 0; x < cols; x++ {
			fg := pixelAt(img, x, cellRow*2)
			bg := fg
			if cellRow*2+1 < pixelRows {
				bg = pixelAt(img, x, cellRow*2+1)
			}
			if !haveColors || fg != lastFg {
				writeColor(&out, 38, fg, trueColor)
			}
			if !haveColors || bg != lastBg {
				writeColor(&out, 48, bg, trueColor)
			}
			lastFg, lastBg, haveColors = fg, bg, true
			out.WriteString("\u2580")
		}
		out.WriteString("\x1b[0m")
	}
	return out.Bytes()
}

func pixelAt(img *image.RGBA, x, y int) [3]uint8 {
	o := y*img.Stride + x*4
	return [3]uint8{img.Pix[o], img.Pix[o+1], img.Pix[o+2]}
}

func writeColor(out *bytes.Buffer, layer int, c [3]uint8, trueColor bool) {
	if trueColor {
		fmt.Fprintf(out, "\x1b[%d;2;%d;%d;%dm", layer, c[0], c[1], c[2])
		return
	}
	fmt.Fprintf(out, "\x1b[%d;5;%dm", layer, cube256(c))
}

func cube256(c [3]uint8) int {
	level := func(v uint8) int { return (int(v)*5 + 127) / 255 }
	return 16 + 36*level(c[0]) + 6*level(c[1]) + level(c[2])
}
