// Package termview draws a device screen inside a terminal pane and turns
// mouse reports on that pane into device coordinates.
package termview

// CellSize is the size of one terminal cell in image pixels.
type CellSize struct {
	WidthPx  int
	HeightPx int
}

// FallbackCellSize is used when the terminal reports no pixel size; most
// monospace fonts are about twice as tall as they are wide.
var FallbackCellSize = CellSize{WidthPx: 10, HeightPx: 20}

// blockCellSize treats each cell as two vertically stacked pixels, the
// resolution of the half-block renderer.
var blockCellSize = CellSize{WidthPx: 1, HeightPx: 2}

// Rect is a 0-based rectangle of terminal cells.
type Rect struct {
	Col  int
	Row  int
	Cols int
	Rows int
}

// Empty reports whether the rectangle covers no cells.
func (r Rect) Empty() bool { return r.Cols <= 0 || r.Rows <= 0 }

// Contains reports whether the 0-based cell lies inside the rectangle.
func (r Rect) Contains(col, row int) bool {
	return col >= r.Col && row >= r.Row && col < r.Col+r.Cols && row < r.Row+r.Rows
}

// FitFrame returns the largest cell rectangle inside a paneCols x paneRows
// area that shows an imageWidthPx x imageHeightPx frame without distortion,
// centered in the pane.
func FitFrame(imageWidthPx, imageHeightPx, paneCols, paneRows int, cell CellSize) Rect {
	if imageWidthPx <= 0 || imageHeightPx <= 0 || paneCols <= 0 || paneRows <= 0 {
		return Rect{}
	}
	if cell.WidthPx <= 0 || cell.HeightPx <= 0 {
		cell = FallbackCellSize
	}
	paneWidthPx := float64(paneCols * cell.WidthPx)
	paneHeightPx := float64(paneRows * cell.HeightPx)
	scale := paneWidthPx / float64(imageWidthPx)
	if heightScale := paneHeightPx / float64(imageHeightPx); heightScale < scale {
		scale = heightScale
	}
	cols := clampInt(roundInt(float64(imageWidthPx)*scale/float64(cell.WidthPx)), 1, paneCols)
	rows := clampInt(roundInt(float64(imageHeightPx)*scale/float64(cell.HeightPx)), 1, paneRows)
	return Rect{Col: (paneCols - cols) / 2, Row: (paneRows - rows) / 2, Cols: cols, Rows: rows}
}

// DevicePoint maps the 0-based cell (col, row) inside frame to device
// coordinates on a deviceWidth x deviceHeight screen, aiming at the center of
// the cell. ok is false when the cell lies outside the frame.
func DevicePoint(frame Rect, col, row, deviceWidth, deviceHeight int) (x, y int, ok bool) {
	if frame.Empty() || deviceWidth <= 0 || deviceHeight <= 0 || !frame.Contains(col, row) {
		return 0, 0, false
	}
	x = int((float64(col-frame.Col) + 0.5) * float64(deviceWidth) / float64(frame.Cols))
	y = int((float64(row-frame.Row) + 0.5) * float64(deviceHeight) / float64(frame.Rows))
	return clampInt(x, 0, deviceWidth-1), clampInt(y, 0, deviceHeight-1), true
}

// ClampToFrame moves a 0-based cell outside frame to the nearest cell inside.
func ClampToFrame(frame Rect, col, row int) (int, int) {
	return clampInt(col, frame.Col, frame.Col+frame.Cols-1), clampInt(row, frame.Row, frame.Row+frame.Rows-1)
}

// InputSpace is where a target takes input for one frame. Width x Height is
// the screen in device units, in the frame's own orientation. NativeAxes is
// set when the frame shows the device turned a quarter counterclockwise while
// input stays in the device's unturned axes, as Android takes it in
// landscape; the unturned screen is then Height wide and Width tall.
type InputSpace struct {
	Width, Height int
	NativeAxes    bool
}

// ToInput maps a point in the frame's orientation to where the target takes
// it.
func (s InputSpace) ToInput(x, y int) (int, int) {
	if !s.NativeAxes {
		return x, y
	}
	return clampInt(s.Height-1-y, 0, s.Height-1), x
}

// ToInputDirection turns up, down, left or right in the frame's orientation
// the same way ToInput turns a point.
func (s InputSpace) ToInputDirection(direction string) string {
	if !s.NativeAxes {
		return direction
	}
	switch direction {
	case "up":
		return "right"
	case "down":
		return "left"
	case "left":
		return "up"
	}
	return "down"
}

// OrientInputSpace fits a recorded device size to the frame's orientation,
// which differs from it after the device rotates. inputInNativeAxes is set
// for a device that keeps taking input in its unturned axes after rotating.
// Without a device size it uses the frame's pixels, which only a target whose
// input is in screenshot pixels, such as Android, may rely on.
func OrientInputSpace(deviceWidth, deviceHeight, frameWidthPx, frameHeightPx int, inputInNativeAxes bool) InputSpace {
	if deviceWidth <= 0 || deviceHeight <= 0 {
		return InputSpace{Width: frameWidthPx, Height: frameHeightPx}
	}
	if (deviceWidth > deviceHeight) != (frameWidthPx > frameHeightPx) && frameWidthPx != frameHeightPx {
		return InputSpace{Width: deviceHeight, Height: deviceWidth, NativeAxes: inputInNativeAxes}
	}
	return InputSpace{Width: deviceWidth, Height: deviceHeight}
}

// DragDirection names the dominant direction of a drag from (fromX, fromY)
// to (toX, toY): up, down, left or right.
func DragDirection(fromX, fromY, toX, toY int) string {
	dx, dy := toX-fromX, toY-fromY
	if absInt(dx) > absInt(dy) {
		if dx < 0 {
			return "left"
		}
		return "right"
	}
	if dy < 0 {
		return "up"
	}
	return "down"
}

func roundInt(v float64) int { return int(v + 0.5) }

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
