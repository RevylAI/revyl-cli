package termview

import "testing"

func TestParseProbeRepliesReadsKittySixelAndCellSize(t *testing.T) {
	caps := ParseProbeReplies([]byte("\x1b_Gi=31;OK\x1b\\\x1b[6;18;9t\x1b[?62;4;22c"))

	if !caps.Kitty || !caps.Sixel || !caps.Answered || caps.Cell != (CellSize{WidthPx: 9, HeightPx: 18}) {
		t.Fatalf("caps = %+v", caps)
	}
}

func TestParseProbeRepliesWithoutKittyOrSixel(t *testing.T) {
	caps := ParseProbeReplies([]byte("\x1b[?1;2c"))
	if caps.Kitty || caps.Sixel || !caps.Answered {
		t.Fatalf("caps = %+v, want an answered probe with neither protocol", caps)
	}
}

func TestChooseRendererPrefersKittyThenSixelThenBlocks(t *testing.T) {
	noEnv := func(string) string { return "" }
	kittyEnv := func(name string) string {
		if name == "TERM_PROGRAM" {
			return "WezTerm"
		}
		return ""
	}
	iTermEnv := func(name string) string {
		if name == "LC_TERMINAL" {
			return "iTerm2"
		}
		return ""
	}
	tmuxKittyEnv := func(name string) string {
		switch name {
		case "TERM":
			return "xterm-kitty"
		case "TMUX":
			return "/tmp/tmux-1/default,1,0"
		}
		return ""
	}
	cases := []struct {
		name      string
		requested Renderer
		caps      Capabilities
		getenv    func(string) string
		want      Renderer
	}{
		{"kitty reply", RendererAuto, Capabilities{Kitty: true, Sixel: true, Answered: true}, noEnv, RendererKitty},
		{"sixel attribute", RendererAuto, Capabilities{Sixel: true, Answered: true}, kittyEnv, RendererSixel},
		{"answered without either", RendererAuto, Capabilities{Answered: true}, kittyEnv, RendererBlocks},
		{"silent kitty-family terminal", RendererAuto, Capabilities{}, kittyEnv, RendererKitty},
		{"silent terminal inside tmux", RendererAuto, Capabilities{}, tmuxKittyEnv, RendererBlocks},
		{"iTerm2 over its sixel answer", RendererAuto, Capabilities{Sixel: true, Answered: true}, iTermEnv, RendererITerm},
		{"explicit choice wins", RendererSixel, Capabilities{Kitty: true, Answered: true}, noEnv, RendererSixel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ChooseRenderer(tc.requested, tc.caps, tc.getenv); got != tc.want {
				t.Fatalf("ChooseRenderer = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestSixelPaneLimitKeepsTheFrameWithinTheImagePixels(t *testing.T) {
	cell := CellSize{WidthPx: 10, HeightPx: 20}
	cols, rows := SixelPaneLimit(1280, 720, 200, 80, cell)
	frame := FitFrame(1280, 720, cols, rows, cell)

	if frame.Cols*cell.WidthPx > 1280 || frame.Rows*cell.HeightPx > 720 {
		t.Fatalf("frame %+v needs more pixels than the 1280x720 image", frame)
	}
	if cols, rows := SixelPaneLimit(1080, 2400, 40, 43, cell); cols != 40 || rows != 43 {
		t.Fatalf("a pane smaller than the image was limited to %dx%d", cols, rows)
	}
}

func TestParseRendererRejectsUnknownNames(t *testing.T) {
	if _, err := ParseRenderer("kitty2"); err == nil {
		t.Fatal("ParseRenderer(iterm) accepted an unsupported renderer")
	}
	if got, err := ParseRenderer(" Kitty "); err != nil || got != RendererKitty {
		t.Fatalf("ParseRenderer(Kitty) = %s, %v", got, err)
	}
}
