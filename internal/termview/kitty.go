package termview

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
)

const kittyChunkBytes = 4096

// EncodeKittyImage returns the kitty graphics protocol escapes that transmit
// img as PNG under imageID and place it at the cursor, scaled into cols x rows
// cells, without moving the cursor. Responses are suppressed (q=2).
func EncodeKittyImage(img image.Image, imageID uint32, cols, rows int) ([]byte, error) {
	var encoded bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := encoder.Encode(&encoded, img); err != nil {
		return nil, fmt.Errorf("encode frame as PNG: %w", err)
	}
	payload := base64.StdEncoding.EncodeToString(encoded.Bytes())
	var out bytes.Buffer
	out.Grow(len(payload) + len(payload)/kittyChunkBytes*16 + 64)
	for start := 0; start < len(payload) || start == 0; start += kittyChunkBytes {
		end := start + kittyChunkBytes
		if end > len(payload) {
			end = len(payload)
		}
		more := 0
		if end < len(payload) {
			more = 1
		}
		if start == 0 {
			fmt.Fprintf(&out, "\x1b_Ga=T,f=100,t=d,i=%d,q=2,C=1,c=%d,r=%d,m=%d;", imageID, cols, rows, more)
		} else {
			fmt.Fprintf(&out, "\x1b_Gm=%d;", more)
		}
		out.WriteString(payload[start:end])
		out.WriteString("\x1b\\")
		if end == len(payload) {
			break
		}
	}
	return out.Bytes(), nil
}

// KittyDeleteImage returns the escape that deletes imageID and frees its data.
func KittyDeleteImage(imageID uint32) []byte {
	return []byte(fmt.Sprintf("\x1b_Ga=d,d=I,i=%d,q=2\x1b\\", imageID))
}

// kittyQuery asks whether the terminal accepts kitty graphics; a supporting
// terminal answers with an APC carrying i=31 and OK.
const kittyQuery = "\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\"
