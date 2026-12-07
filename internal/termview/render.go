package termview

import (
	"bytes"
	"fmt"
	"image"
	"regexp"
	"strconv"
	"strings"
)

// Renderer names a way of drawing images in a terminal.
type Renderer string

const (
	RendererAuto   Renderer = "auto"
	RendererKitty  Renderer = "kitty"
	RendererITerm  Renderer = "iterm"
	RendererSixel  Renderer = "sixel"
	RendererBlocks Renderer = "blocks"
)

// ParseRenderer validates a --renderer value.
func ParseRenderer(value string) (Renderer, error) {
	switch renderer := Renderer(strings.ToLower(strings.TrimSpace(value))); renderer {
	case "", RendererAuto:
		return RendererAuto, nil
	case RendererKitty, RendererITerm, RendererSixel, RendererBlocks:
		return renderer, nil
	}
	return "", fmt.Errorf("unknown renderer %q: use auto, kitty, iterm, sixel or blocks", value)
}

// Capabilities is what the terminal reported about itself.
type Capabilities struct {
	Kitty bool
	Sixel bool
	Cell  CellSize
	// Answered is true once the terminal replied to the primary device
	// attributes query, which every probe ends with.
	Answered bool
}

// ProbeQueries asks for kitty graphics support, the cell size in pixels and
// the primary device attributes. Terminals answer in order, so the device
// attributes reply marks the end of the answers.
const ProbeQueries = kittyQuery + "\x1b[16t" + "\x1b[c"

var (
	deviceAttributesReply = regexp.MustCompile(`\x1b\[\?([0-9;]*)c`)
	cellSizeReply         = regexp.MustCompile(`\x1b\[6;([0-9]+);([0-9]+)t`)
)

// ParseProbeReplies reads the terminal's answers to ProbeQueries.
func ParseProbeReplies(data []byte) Capabilities {
	var caps Capabilities
	caps.Kitty = bytes.Contains(data, []byte("\x1b_Gi=31;OK"))
	if match := cellSizeReply.FindSubmatch(data); match != nil {
		height, _ := strconv.Atoi(string(match[1]))
		width, _ := strconv.Atoi(string(match[2]))
		if width > 0 && height > 0 {
			caps.Cell = CellSize{WidthPx: width, HeightPx: height}
		}
	}
	if match := deviceAttributesReply.FindSubmatch(data); match != nil {
		caps.Answered = true
		for _, attribute := range strings.Split(string(match[1]), ";") {
			if attribute == "4" {
				caps.Sixel = true
			}
		}
	}
	return caps
}

// ChooseRenderer resolves auto to the best renderer the terminal supports.
// iTerm2 answers no graphics query, so its environment selects its inline
// image protocol. When the terminal did not answer the probe, getenv also
// supplies hints from the terminals known to support kitty graphics.
func ChooseRenderer(requested Renderer, caps Capabilities, getenv func(string) string) Renderer {
	if requested != RendererAuto && requested != "" {
		return requested
	}
	switch {
	case caps.Kitty:
		return RendererKitty
	case iTermByEnvironment(getenv):
		return RendererITerm
	case caps.Sixel:
		return RendererSixel
	case !caps.Answered && kittyByEnvironment(getenv):
		return RendererKitty
	}
	return RendererBlocks
}

func iTermByEnvironment(getenv func(string) string) bool {
	if getenv("TMUX") != "" {
		return false
	}
	return getenv("TERM_PROGRAM") == "iTerm.app" || getenv("LC_TERMINAL") == "iTerm2"
}

func kittyByEnvironment(getenv func(string) string) bool {
	if getenv("TMUX") != "" {
		return false
	}
	term := strings.ToLower(getenv("TERM"))
	program := strings.ToLower(getenv("TERM_PROGRAM"))
	return strings.Contains(term, "kitty") || strings.Contains(term, "ghostty") || getenv("KITTY_WINDOW_ID") != "" || program == "wezterm" || program == "ghostty"
}

// FrameCellSize is the pixel size of one cell as the renderer draws it.
func FrameCellSize(renderer Renderer, cell CellSize) CellSize {
	if renderer == RendererBlocks {
		return blockCellSize
	}
	if cell.WidthPx <= 0 || cell.HeightPx <= 0 {
		return FallbackCellSize
	}
	return cell
}

// SixelPaneLimit shrinks the pane so a sixel frame never needs more pixels
// than the image has: sixel draws pixels one to one, so a frame larger than
// the image would be drawn smaller than the cells the clicks map over.
func SixelPaneLimit(imageWidthPx, imageHeightPx, paneCols, paneRows int, cell CellSize) (int, int) {
	if cell.WidthPx <= 0 || cell.HeightPx <= 0 {
		return paneCols, paneRows
	}
	return clampInt(imageWidthPx/cell.WidthPx, 1, paneCols), clampInt(imageHeightPx/cell.HeightPx, 1, paneRows)
}

// EncodeFrame returns the escapes that draw img into frame. kittyImageID
// names the kitty image to transmit; the other renderers ignore it.
func EncodeFrame(renderer Renderer, img image.Image, frame Rect, cell CellSize, trueColor bool, kittyImageID uint32) ([]byte, error) {
	if frame.Empty() {
		return nil, nil
	}
	cell = FrameCellSize(renderer, cell)
	heightPx := frame.Rows * cell.HeightPx
	if renderer == RendererSixel && heightPx >= sixelBandPx {
		// A sixel image grows in whole bands, and tmux drops an image once
		// text is written into any row it reaches, such as the status line.
		heightPx -= heightPx % sixelBandPx
	}
	scaled := Downscale(img, frame.Cols*cell.WidthPx, heightPx)
	switch renderer {
	case RendererBlocks:
		return EncodeBlocks(scaled, frame.Col, frame.Row, trueColor), nil
	case RendererSixel:
		return append(moveCursor(frame.Col, frame.Row), EncodeSixel(scaled)...), nil
	case RendererITerm:
		encoded, err := EncodeITermImage(scaled, frame.Cols, frame.Rows)
		if err != nil {
			return nil, err
		}
		return append(moveCursor(frame.Col, frame.Row), encoded...), nil
	default:
		encoded, err := EncodeKittyImage(scaled, kittyImageID, frame.Cols, frame.Rows)
		if err != nil {
			return nil, err
		}
		return append(moveCursor(frame.Col, frame.Row), encoded...), nil
	}
}

func moveCursor(col, row int) []byte {
	return []byte(fmt.Sprintf("\x1b[%d;%dH", row+1, col+1))
}
