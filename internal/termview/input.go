package termview

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// EventKind classifies one decoded terminal input event.
type EventKind int

const (
	EventRune EventKind = iota
	EventKey
	EventMousePress
	EventMouseRelease
	EventWheel
)

// Key names the non-printing keys the viewer understands.
type Key string

const (
	KeyEnter      Key = "enter"
	KeyBackspace  Key = "backspace"
	KeyTab        Key = "tab"
	KeyEscape     Key = "escape"
	KeyArrowUp    Key = "arrowup"
	KeyArrowDown  Key = "arrowdown"
	KeyArrowLeft  Key = "arrowleft"
	KeyArrowRight Key = "arrowright"
	KeyCtrlC      Key = "ctrl+c"
	KeyCtrlQ      Key = "ctrl+q"
)

// Event is one decoded input event. Col and Row are 0-based cells for mouse
// events. Button is 0 for the primary button; Wheel is "up" or "down".
type Event struct {
	Kind   EventKind
	Rune   rune
	Key    Key
	Col    int
	Row    int
	Button int
	Wheel  string
}

// InputParser decodes raw-mode terminal input with SGR (1006) mouse reports.
// It keeps an incomplete escape sequence until the next Feed, including a
// lone ESC, which may start a sequence split across reads; FlushEscape turns
// a lone ESC that nothing followed into the Escape key.
type InputParser struct {
	pending []byte
}

// Feed decodes chunk, returning the complete events it finished.
func (p *InputParser) Feed(chunk []byte) []Event {
	data := append(p.pending, chunk...)
	p.pending = nil
	var events []Event
	for i := 0; i < len(data); {
		b := data[i]
		switch {
		case b == 0x1b:
			consumed, event, ok, incomplete := parseEscape(data[i:])
			if incomplete {
				p.pending = append([]byte(nil), data[i:]...)
				return events
			}
			if ok {
				events = append(events, event)
			}
			i += consumed
		case b == 0x03:
			events = append(events, Event{Kind: EventKey, Key: KeyCtrlC})
			i++
		case b == 0x11:
			events = append(events, Event{Kind: EventKey, Key: KeyCtrlQ})
			i++
		case b == '\r' || b == '\n':
			events = append(events, Event{Kind: EventKey, Key: KeyEnter})
			i++
		case b == 0x7f || b == 0x08:
			events = append(events, Event{Kind: EventKey, Key: KeyBackspace})
			i++
		case b == '\t':
			events = append(events, Event{Kind: EventKey, Key: KeyTab})
			i++
		case b < 0x20:
			i++
		default:
			if !utf8.FullRune(data[i:]) {
				p.pending = append([]byte(nil), data[i:]...)
				return events
			}
			r, size := utf8.DecodeRune(data[i:])
			if r != utf8.RuneError {
				events = append(events, Event{Kind: EventRune, Rune: r})
			}
			i += size
		}
	}
	return events
}

// PendingEscape reports whether the input so far ends in a lone ESC.
func (p *InputParser) PendingEscape() bool {
	return len(p.pending) == 1 && p.pending[0] == 0x1b
}

// FlushEscape returns the Escape key for a lone ESC that no more input
// followed, and nothing otherwise.
func (p *InputParser) FlushEscape() []Event {
	if !p.PendingEscape() {
		return nil
	}
	p.pending = nil
	return []Event{{Kind: EventKey, Key: KeyEscape}}
}

// parseEscape decodes one sequence starting with ESC. incomplete means the
// sequence may continue in the next chunk; ok=false with consumed>0 means a
// complete sequence the viewer ignores, such as a terminal's reply.
func parseEscape(data []byte) (consumed int, event Event, ok bool, incomplete bool) {
	if len(data) < 2 {
		return 0, Event{}, false, true
	}
	switch data[1] {
	case '[':
		end := 2
		for end < len(data) && (data[end] < 0x40 || data[end] > 0x7e) {
			end++
		}
		if end == len(data) {
			return 0, Event{}, false, true
		}
		params, final := string(data[2:end]), data[end]
		event, ok = decodeCSI(params, final)
		return end + 1, event, ok, false
	case '_', 'P', ']':
		for end := 2; end < len(data); end++ {
			if data[end] == 0x07 {
				return end + 1, Event{}, false, false
			}
			if data[end] == 0x1b && end+1 < len(data) && data[end+1] == '\\' {
				return end + 2, Event{}, false, false
			}
		}
		return 0, Event{}, false, true
	case 'O':
		if len(data) < 3 {
			return 0, Event{}, false, true
		}
		event, ok = arrowKey(data[2])
		return 3, event, ok, false
	case 0x1b:
		return 1, Event{Kind: EventKey, Key: KeyEscape}, true, false
	default:
		return 1, Event{Kind: EventKey, Key: KeyEscape}, true, false
	}
}

func decodeCSI(params string, final byte) (Event, bool) {
	if strings.HasPrefix(params, "<") && (final == 'M' || final == 'm') {
		fields := strings.Split(params[1:], ";")
		if len(fields) != 3 {
			return Event{}, false
		}
		code, errCode := strconv.Atoi(fields[0])
		col, errCol := strconv.Atoi(fields[1])
		row, errRow := strconv.Atoi(fields[2])
		if errCode != nil || errCol != nil || errRow != nil || col < 1 || row < 1 {
			return Event{}, false
		}
		event := Event{Col: col - 1, Row: row - 1, Button: code & 0b11}
		switch {
		case code&64 != 0:
			if final == 'm' || code&0b11 > 1 {
				return Event{}, false
			}
			event.Kind = EventWheel
			event.Wheel = "up"
			if code&1 == 1 {
				event.Wheel = "down"
			}
		case code&32 != 0:
			return Event{}, false
		case final == 'M':
			event.Kind = EventMousePress
		default:
			event.Kind = EventMouseRelease
		}
		return event, true
	}
	if params == "" || params == "1" || strings.HasPrefix(params, "1;") {
		return arrowKey(final)
	}
	return Event{}, false
}

func arrowKey(final byte) (Event, bool) {
	keys := map[byte]Key{'A': KeyArrowUp, 'B': KeyArrowDown, 'C': KeyArrowRight, 'D': KeyArrowLeft}
	if key, ok := keys[final]; ok {
		return Event{Kind: EventKey, Key: key}, true
	}
	return Event{}, false
}
