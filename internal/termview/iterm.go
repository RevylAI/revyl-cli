package termview

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
)

// EncodeITermImage returns iTerm2's inline image escape (OSC 1337) that draws
// img as PNG at the cursor, stretched over cols x rows cells, without moving
// the cursor.
func EncodeITermImage(img image.Image, cols, rows int) ([]byte, error) {
	var encoded bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := encoder.Encode(&encoded, img); err != nil {
		return nil, fmt.Errorf("encode frame as PNG: %w", err)
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "\x1b]1337;File=inline=1;size=%d;width=%d;height=%d;preserveAspectRatio=0;doNotMoveCursor=1:", encoded.Len(), cols, rows)
	out.WriteString(base64.StdEncoding.EncodeToString(encoded.Bytes()))
	out.WriteByte('\a')
	return out.Bytes(), nil
}
