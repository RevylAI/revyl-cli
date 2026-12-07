package termview

import "testing"

func TestFitFrameCentersAPortraitPhoneInAWidePaneWithoutDistortion(t *testing.T) {
	frame := FitFrame(1320, 2868, 160, 47, CellSize{WidthPx: 10, HeightPx: 20})

	if frame.Rows != 47 {
		t.Fatalf("rows = %d, want the full pane height 47", frame.Rows)
	}
	wantCols := 43
	if frame.Cols != wantCols {
		t.Fatalf("cols = %d, want %d to keep the 1320x2868 aspect with 10x20 cells", frame.Cols, wantCols)
	}
	if frame.Col != (160-wantCols)/2 || frame.Row != 0 {
		t.Fatalf("origin = (%d, %d), want the frame centered horizontally", frame.Col, frame.Row)
	}
}

func TestFitFrameFillsTheWidthForALandscapeScreenInATallPane(t *testing.T) {
	frame := FitFrame(1280, 800, 80, 60, CellSize{WidthPx: 8, HeightPx: 16})

	if frame.Cols != 80 || frame.Rows != 25 || frame.Row != 17 {
		t.Fatalf("frame = %+v, want 80x25 cells centered vertically", frame)
	}
}

func TestFitFrameUsesTheFallbackCellWhenTheTerminalReportsNoPixels(t *testing.T) {
	if got, want := FitFrame(100, 200, 50, 50, CellSize{}), FitFrame(100, 200, 50, 50, FallbackCellSize); got != want {
		t.Fatalf("FitFrame with no cell size = %+v, want %+v", got, want)
	}
}

func TestDevicePointMapsCellsToTheCentersOfTheirDeviceAreas(t *testing.T) {
	frame := Rect{Col: 10, Row: 2, Cols: 40, Rows: 80}
	cases := []struct {
		name     string
		col, row int
		x, y     int
	}{
		{"top left cell", 10, 2, 5, 5},
		{"middle", 30, 42, 225, 483},
		{"bottom right cell", 49, 81, 434, 950},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x, y, ok := DevicePoint(frame, tc.col, tc.row, 440, 956)
			if !ok || x != tc.x || y != tc.y {
				t.Fatalf("DevicePoint(%d, %d) = (%d, %d, %v), want (%d, %d, true)", tc.col, tc.row, x, y, ok, tc.x, tc.y)
			}
		})
	}
}

func TestDevicePointRefusesCellsOutsideTheFrame(t *testing.T) {
	frame := Rect{Col: 10, Row: 2, Cols: 40, Rows: 80}
	for _, cell := range [][2]int{{9, 10}, {50, 10}, {20, 1}, {20, 82}} {
		if _, _, ok := DevicePoint(frame, cell[0], cell[1], 440, 956); ok {
			t.Fatalf("DevicePoint(%d, %d) mapped a cell outside %+v", cell[0], cell[1], frame)
		}
	}
}

func TestClampToFrameMovesAReleaseOutsideTheFrameToItsEdge(t *testing.T) {
	col, row := ClampToFrame(Rect{Col: 10, Row: 2, Cols: 40, Rows: 80}, 0, 100)
	if col != 10 || row != 81 {
		t.Fatalf("ClampToFrame = (%d, %d), want (10, 81)", col, row)
	}
}

func TestOrientInputSpaceFollowsTheFrameAfterARotation(t *testing.T) {
	cases := []struct {
		name             string
		deviceW, deviceH int
		frameW, frameH   int
		nativeAxes       bool
		want             InputSpace
	}{
		{"portrait frame keeps the size", 440, 956, 1320, 2868, false, InputSpace{Width: 440, Height: 956}},
		{"landscape frame swaps it", 440, 956, 2868, 1320, false, InputSpace{Width: 956, Height: 440}},
		{"landscape frame of a native-axes device keeps its axes", 1080, 2400, 2400, 1080, true, InputSpace{Width: 2400, Height: 1080, NativeAxes: true}},
		{"portrait frame of a native-axes device needs no turn", 1080, 2400, 1080, 2400, true, InputSpace{Width: 1080, Height: 2400}},
		{"unknown size uses the frame pixels", 0, 0, 1080, 2400, true, InputSpace{Width: 1080, Height: 2400}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := OrientInputSpace(tc.deviceW, tc.deviceH, tc.frameW, tc.frameH, tc.nativeAxes); got != tc.want {
				t.Fatalf("OrientInputSpace = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestInputSpaceTurnsLandscapePointsAndDirectionsIntoNativeAxes(t *testing.T) {
	space := InputSpace{Width: 2400, Height: 1080, NativeAxes: true}

	cases := []struct{ frameX, frameY, wantX, wantY int }{
		{0, 0, 1079, 0},
		{2399, 0, 1079, 2399},
		{0, 1079, 0, 0},
		{2399, 1079, 0, 2399},
		{1966, 417, 662, 1966},
	}
	for _, tc := range cases {
		if x, y := space.ToInput(tc.frameX, tc.frameY); x != tc.wantX || y != tc.wantY {
			t.Errorf("ToInput(%d, %d) = (%d, %d), want (%d, %d)", tc.frameX, tc.frameY, x, y, tc.wantX, tc.wantY)
		}
	}
	for frame, want := range map[string]string{"up": "right", "down": "left", "left": "up", "right": "down"} {
		if got := space.ToInputDirection(frame); got != want {
			t.Errorf("ToInputDirection(%s) = %s, want %s", frame, got, want)
		}
	}
	if x, y := (InputSpace{Width: 1080, Height: 2400}).ToInput(5, 7); x != 5 || y != 7 {
		t.Errorf("an unturned space moved the point to (%d, %d)", x, y)
	}
}

func TestDragDirectionNamesTheDominantAxis(t *testing.T) {
	cases := map[string][4]int{
		"up":    {100, 500, 110, 100},
		"down":  {100, 100, 90, 500},
		"left":  {300, 100, 20, 150},
		"right": {20, 100, 300, 50},
	}
	for want, points := range cases {
		if got := DragDirection(points[0], points[1], points[2], points[3]); got != want {
			t.Fatalf("DragDirection(%v) = %s, want %s", points, got, want)
		}
	}
}
