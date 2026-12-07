package termview

import (
	"reflect"
	"testing"
)

func TestInputParserDecodesSGRMouseReports(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  Event
	}{
		{"left press", "\x1b[<0;12;7M", Event{Kind: EventMousePress, Col: 11, Row: 6}},
		{"left release", "\x1b[<0;40;30m", Event{Kind: EventMouseRelease, Col: 39, Row: 29}},
		{"right press", "\x1b[<2;5;5M", Event{Kind: EventMousePress, Col: 4, Row: 4, Button: 2}},
		{"wheel up", "\x1b[<64;9;9M", Event{Kind: EventWheel, Col: 8, Row: 8, Wheel: "up"}},
		{"wheel down", "\x1b[<65;9;9M", Event{Kind: EventWheel, Col: 8, Row: 8, Button: 1, Wheel: "down"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var parser InputParser
			got := parser.Feed([]byte(tc.input))
			if !reflect.DeepEqual(got, []Event{tc.want}) {
				t.Fatalf("Feed(%q) = %+v, want %+v", tc.input, got, tc.want)
			}
		})
	}
}

func TestInputParserIgnoresMotionAndTerminalReplies(t *testing.T) {
	var parser InputParser
	got := parser.Feed([]byte("\x1b[<32;3;3M\x1b[?62;4c\x1b[6;20;10t\x1b_Gi=31;OK\x1b\\"))
	if len(got) != 0 {
		t.Fatalf("Feed = %+v, want motion and replies ignored", got)
	}
}

func TestInputParserJoinsSequencesSplitAcrossReads(t *testing.T) {
	var parser InputParser
	if got := parser.Feed([]byte("\x1b[<0;1")); len(got) != 0 {
		t.Fatalf("first half = %+v, want nothing yet", got)
	}
	got := parser.Feed([]byte("0;20M"))
	if !reflect.DeepEqual(got, []Event{{Kind: EventMousePress, Col: 9, Row: 19}}) {
		t.Fatalf("joined = %+v", got)
	}
	if got := parser.Feed([]byte{0xc3}); len(got) != 0 {
		t.Fatalf("half a rune = %+v, want nothing yet", got)
	}
	if got := parser.Feed([]byte{0xa9}); !reflect.DeepEqual(got, []Event{{Kind: EventRune, Rune: 'é'}}) {
		t.Fatalf("joined rune = %+v", got)
	}
}

func TestInputParserDecodesKeys(t *testing.T) {
	var parser InputParser
	got := parser.Feed([]byte("q\r\x7f\t\x03\x11\x1b[A\x1bOD"))
	want := []Event{
		{Kind: EventRune, Rune: 'q'},
		{Kind: EventKey, Key: KeyEnter},
		{Kind: EventKey, Key: KeyBackspace},
		{Kind: EventKey, Key: KeyTab},
		{Kind: EventKey, Key: KeyCtrlC},
		{Kind: EventKey, Key: KeyCtrlQ},
		{Kind: EventKey, Key: KeyArrowUp},
		{Kind: EventKey, Key: KeyArrowLeft},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Feed = %+v, want %+v", got, want)
	}
}

func TestInputParserReadsALoneEscapeAsTheEscapeKeyOnceFlushed(t *testing.T) {
	var parser InputParser
	if got := parser.Feed([]byte{0x1b}); len(got) != 0 || !parser.PendingEscape() {
		t.Fatalf("Feed(ESC) = %+v, want it held until more input or a flush", got)
	}
	if got := parser.FlushEscape(); !reflect.DeepEqual(got, []Event{{Kind: EventKey, Key: KeyEscape}}) {
		t.Fatalf("FlushEscape = %+v", got)
	}
	if parser.PendingEscape() || parser.FlushEscape() != nil {
		t.Fatal("the flushed ESC was kept")
	}
}

func TestInputParserJoinsASequenceSplitRightAfterItsEscape(t *testing.T) {
	var parser InputParser
	first := parser.Feed([]byte{0x1b})
	second := parser.Feed([]byte("[<0;12;7M"))

	want := []Event{{Kind: EventMousePress, Col: 11, Row: 6}}
	if len(first) != 0 || !reflect.DeepEqual(second, want) {
		t.Fatalf("Feed split SGR press = %+v then %+v, want nothing then %+v", first, second, want)
	}
}
