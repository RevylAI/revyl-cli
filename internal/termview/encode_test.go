package termview

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func solidImage(width, height int, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

var kittyChunk = regexp.MustCompile("\x1b_G([^;]*);([^\x1b]*)\x1b\\\\")

func TestEncodeKittyImageChunksAPNGThatDecodesToTheFrame(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 300, 400))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 7919 % 251)
		if i%4 == 3 {
			img.Pix[i] = 255
		}
	}

	encoded, err := EncodeKittyImage(img, 2, 30, 20)
	if err != nil {
		t.Fatal(err)
	}

	chunks := kittyChunk.FindAllSubmatch(encoded, -1)
	if len(chunks) < 2 {
		t.Fatalf("got %d chunks, want the payload split into several", len(chunks))
	}
	if first := string(chunks[0][1]); first != "a=T,f=100,t=d,i=2,q=2,C=1,c=30,r=20,m=1" {
		t.Fatalf("first chunk control = %q", first)
	}
	var payload strings.Builder
	for i, chunk := range chunks {
		if len(chunk[2]) > kittyChunkBytes {
			t.Fatalf("chunk %d carries %d bytes, over the %d-byte limit", i, len(chunk[2]), kittyChunkBytes)
		}
		wantMore := "m=1"
		if i == len(chunks)-1 {
			wantMore = "m=0"
		}
		if !strings.HasSuffix(string(chunk[1]), wantMore) {
			t.Fatalf("chunk %d control = %q, want it to end with %s", i, chunk[1], wantMore)
		}
		payload.Write(chunk[2])
	}
	raw, err := base64.StdEncoding.DecodeString(payload.String())
	if err != nil {
		t.Fatalf("payload is not base64: %v", err)
	}
	decoded, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("payload is not a PNG: %v", err)
	}
	if decoded.Bounds().Dx() != 300 || decoded.Bounds().Dy() != 400 {
		t.Fatalf("decoded size = %v, want 300x400", decoded.Bounds())
	}
	if got, want := color.RGBAModel.Convert(decoded.At(17, 33)), img.RGBAAt(17, 33); got != want {
		t.Fatalf("decoded pixel = %v, want the source pixel %v", got, want)
	}
}

func TestEncodeITermImageEmbedsAPNGStretchedOverTheFrameCells(t *testing.T) {
	encoded, err := EncodeITermImage(solidImage(8, 16, color.RGBA{G: 255, A: 255}), 4, 8)
	if err != nil {
		t.Fatal(err)
	}

	text := string(encoded)
	header := "\x1b]1337;File=inline=1;size="
	if !strings.HasPrefix(text, header) || !strings.HasSuffix(text, "\a") {
		t.Fatalf("iTerm escape framing = %q", text)
	}
	params, payload, ok := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(text, "\x1b]1337;File="), "\a"), ":")
	if !ok || !strings.Contains(params, ";width=4;height=8;preserveAspectRatio=0;doNotMoveCursor=1") {
		t.Fatalf("iTerm parameters = %q", params)
	}
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(params, fmt.Sprintf("size=%d;", len(raw))) {
		t.Fatalf("size parameter in %q does not match the %d-byte PNG", params, len(raw))
	}
	if decoded, err := png.Decode(bytes.NewReader(raw)); err != nil || decoded.Bounds().Dx() != 8 {
		t.Fatalf("payload is not the 8x16 PNG: %v", err)
	}
}

func TestKittyDeleteImageFreesTheImageData(t *testing.T) {
	if got := string(KittyDeleteImage(7)); got != "\x1b_Ga=d,d=I,i=7,q=2\x1b\\" {
		t.Fatalf("KittyDeleteImage = %q", got)
	}
}

func TestEncodeSixelDrawsASolidImageAsOneRunPerBand(t *testing.T) {
	encoded := string(EncodeSixel(solidImage(10, 12, color.RGBA{R: 255, A: 255})))

	if !strings.HasPrefix(encoded, "\x1bP0;1;0q\"1;1;10;12") || !strings.HasSuffix(encoded, "\x1b\\") {
		t.Fatalf("sixel framing = %q...%q", encoded[:20], encoded[len(encoded)-4:])
	}
	red := 36 * 5
	if !strings.Contains(encoded, "#180;2;100;0;0") {
		t.Fatalf("palette does not define pure red as color %d", red)
	}
	body := encoded[strings.LastIndex(encoded, "#215;2;100;100;100")+len("#215;2;100;100;100"):]
	if body != "#180!10~-#180!10~-\x1b\\" {
		t.Fatalf("sixel body = %q, want two full bands of a 10-wide red run", body)
	}
}

func TestEncodeFrameKeepsASixelImageInsideItsCellRows(t *testing.T) {
	frame := Rect{Cols: 40, Rows: 43}
	cell := CellSize{WidthPx: 8, HeightPx: 17}

	encoded, err := EncodeFrame(RendererSixel, solidImage(1080, 2400, color.RGBA{B: 255, A: 255}), frame, cell, true, 0)
	if err != nil {
		t.Fatal(err)
	}

	match := regexp.MustCompile(`"1;1;(\d+);(\d+)`).FindStringSubmatch(string(encoded))
	if match == nil {
		t.Fatal("the sixel image has no raster size")
	}
	heightPx, _ := strconv.Atoi(match[2])
	if heightPx > frame.Rows*cell.HeightPx || heightPx%6 != 0 {
		t.Fatalf("sixel height = %dpx, want whole bands within the frame's %dpx", heightPx, frame.Rows*cell.HeightPx)
	}
}

func TestQuantizeLevelKeepsChannelExtremesAndDithersBetweenLevels(t *testing.T) {
	if quantizeLevel(0, 15) != 0 || quantizeLevel(255, 0) != 5 || quantizeLevel(255, 15) != 5 {
		t.Fatal("pure channel values must map to the first and last levels for every threshold")
	}
	low, high := quantizeLevel(242, 0), quantizeLevel(242, 15)
	if low != 4 || high != 5 {
		t.Fatalf("quantizeLevel(242) = %d..%d across thresholds, want dithering between levels 4 and 5", low, high)
	}
}

func TestEncodeBlocksPairsVerticalPixelsIntoHalfBlockCells(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.SetRGBA(0, 0, color.RGBA{255, 0, 0, 255})
	img.SetRGBA(0, 1, color.RGBA{0, 0, 255, 255})
	img.SetRGBA(1, 0, color.RGBA{255, 0, 0, 255})
	img.SetRGBA(1, 1, color.RGBA{0, 0, 255, 255})

	got := string(EncodeBlocks(img, 4, 1, true))

	want := "\x1b[2;5H\x1b[38;2;255;0;0m\x1b[48;2;0;0;255m\u2580\u2580\x1b[0m"
	if got != want {
		t.Fatalf("EncodeBlocks = %q, want %q", got, want)
	}
}

func TestEncodeBlocksFallsBackToThe256ColorCube(t *testing.T) {
	got := string(EncodeBlocks(solidImage(1, 2, color.RGBA{255, 255, 255, 255}), 0, 0, false))
	if !strings.Contains(got, "\x1b[38;5;231m\x1b[48;5;231m") {
		t.Fatalf("EncodeBlocks 256-color = %q, want cube index 231 for white", got)
	}
}

func TestDownscaleAveragesTheSourcePixelsEachTargetPixelCovers(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 2))
	for x := 0; x < 4; x++ {
		c := color.RGBA{A: 255}
		if x%2 == 0 {
			c.R = 200
		}
		img.SetRGBA(x, 0, c)
		img.SetRGBA(x, 1, c)
	}

	scaled := Downscale(img, 2, 1)

	if scaled.Rect.Dx() != 2 || scaled.Rect.Dy() != 1 || scaled.RGBAAt(0, 0).R != 100 || scaled.RGBAAt(1, 0).R != 100 {
		t.Fatalf("Downscale = %v %v, want 2x1 pixels averaging to R=100", scaled.Rect, scaled.Pix)
	}
	if larger := Downscale(img, 40, 20); larger.Rect.Dx() != 4 || larger.Rect.Dy() != 2 {
		t.Fatalf("Downscale to a larger size = %v, want the source size", larger.Rect)
	}
}
