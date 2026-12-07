package termview

import (
	"bytes"
	"fmt"
	"image"
)

// sixelLevels is the number of levels per channel in the fixed sixel palette,
// a 6x6x6 color cube.
const sixelLevels = 6

// sixelBandPx is the height of one sixel row of pixels.
const sixelBandPx = 6

var bayer4 = [4][4]int{{0, 8, 2, 10}, {12, 4, 14, 6}, {3, 11, 1, 9}, {15, 7, 13, 5}}

// EncodeSixel returns a DEC sixel image of img using a 216-color cube with
// ordered dithering. The image is drawn at its pixel size from the cursor.
func EncodeSixel(img *image.RGBA) []byte {
	width, height := img.Rect.Dx(), img.Rect.Dy()
	var out bytes.Buffer
	if width == 0 || height == 0 {
		return nil
	}
	out.WriteString("\x1bP0;1;0q")
	fmt.Fprintf(&out, "\"1;1;%d;%d", width, height)
	for i := 0; i < sixelLevels*sixelLevels*sixelLevels; i++ {
		r, g, b := i/36, (i/6)%6, i%6
		fmt.Fprintf(&out, "#%d;2;%d;%d;%d", i, r*100/5, g*100/5, b*100/5)
	}
	indices := make([]uint8, width*height)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			o := y*img.Stride + x*4
			threshold := bayer4[y&3][x&3]
			indices[y*width+x] = uint8(36*quantizeLevel(img.Pix[o], threshold) + 6*quantizeLevel(img.Pix[o+1], threshold) + quantizeLevel(img.Pix[o+2], threshold))
		}
	}
	bands := make([]byte, width)
	for top := 0; top < height; top += sixelBandPx {
		var used [216]bool
		bottom := top + sixelBandPx
		if bottom > height {
			bottom = height
		}
		for y := top; y < bottom; y++ {
			for _, c := range indices[y*width : (y+1)*width] {
				used[c] = true
			}
		}
		first := true
		for color := 0; color < len(used); color++ {
			if !used[color] {
				continue
			}
			for x := range bands {
				var bits byte
				for y := top; y < bottom; y++ {
					if int(indices[y*width+x]) == color {
						bits |= 1 << uint(y-top)
					}
				}
				bands[x] = bits
			}
			if !first {
				out.WriteByte('$')
			}
			first = false
			fmt.Fprintf(&out, "#%d", color)
			writeSixelRuns(&out, bands)
		}
		out.WriteByte('-')
	}
	out.WriteString("\x1b\\")
	return out.Bytes()
}

func quantizeLevel(channel uint8, threshold int) int {
	level := (int(channel)*(sixelLevels-1)*16 + threshold*255) / (255 * 16)
	if level > sixelLevels-1 {
		return sixelLevels - 1
	}
	return level
}

func writeSixelRuns(out *bytes.Buffer, bands []byte) {
	for i := 0; i < len(bands); {
		j := i + 1
		for j < len(bands) && bands[j] == bands[i] {
			j++
		}
		char := byte(63 + bands[i])
		if run := j - i; run > 3 {
			fmt.Fprintf(out, "!%d%c", run, char)
		} else {
			for k := 0; k < run; k++ {
				out.WriteByte(char)
			}
		}
		i = j
	}
}
