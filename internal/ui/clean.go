package ui

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// CleanTerminalText escapes control, bidi-override, and invisible format runes
// in text while preserving '\n' and '\t', and replaces invalid UTF-8 bytes with
// U+FFFD, so server-returned strings do not emit raw terminal control sequences.
func CleanTerminalText(text string) string {
	if !needsTerminalCleaning(text, true) {
		return text
	}
	return escapeTerminalControls(text, true)
}

// CleanTerminalCell escapes every control, bidi-override, and invisible format
// rune, including newlines and tabs, and replaces invalid UTF-8 bytes with U+FFFD,
// for single-line cells such as table columns and status rows.
func CleanTerminalCell(text string) string {
	if !needsTerminalCleaning(text, false) {
		return text
	}
	return escapeTerminalControls(text, false)
}

func isHiddenOrBidiFormatRune(r rune) bool {
	return unicode.Is(unicode.Cf, r)
}

func shouldEscapeJSONTerminalRune(r rune) bool {
	return (r >= 0x7f && r <= 0x9f) || isHiddenOrBidiFormatRune(r)
}

// NewJSONSafeWriter wraps w and rewrites non-ASCII-safe terminal control and
// Unicode format runes (U+007F..U+009F and category Cf, including bidi and
// tag characters) as standard JSON \uXXXX escape sequences (or UTF-16 surrogate
// pairs for runes > U+FFFF). These runes can only appear inside JSON string
// literals, so the resulting JSON remains valid and semantically identical
// while preventing raw C1 CSI/OSC or bidi controls from reaching a terminal.
func NewJSONSafeWriter(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	return &jsonSafeWriter{w: UnwrapWriter(w)}
}

type jsonSafeWriter struct {
	w       io.Writer
	mu      sync.Mutex
	pending []byte
}

func (j *jsonSafeWriter) Flush() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.pending) == 0 {
		return nil
	}
	raw := j.pending
	j.pending = j.pending[:0]
	_, err := j.w.Write(raw)
	return err
}

func (j *jsonSafeWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	var data []byte
	if len(j.pending) > 0 {
		data = append(j.pending, p...)
		j.pending = nil
	} else {
		data = p
	}
	tail := incompleteUTF8TailLen(data)
	if tail > 0 {
		j.pending = append([]byte(nil), data[len(data)-tail:]...)
		data = data[:len(data)-tail]
	}
	if len(data) == 0 {
		return len(p), nil
	}
	text := string(data)
	needsEscape := false
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if !(r == utf8.RuneError && size == 1) && shouldEscapeJSONTerminalRune(r) {
			needsEscape = true
			break
		}
		i += size
	}
	if !needsEscape {
		if _, err := j.w.Write(data); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	var b strings.Builder
	b.Grow(len(text) + 16)
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteByte(text[i])
			i++
			continue
		}
		if !shouldEscapeJSONTerminalRune(r) {
			b.WriteString(text[i : i+size])
			i += size
			continue
		}
		if r <= 0xFFFF {
			fmt.Fprintf(&b, "\\u%04x", r)
		} else {
			r1, r2 := utf16.EncodeRune(r)
			fmt.Fprintf(&b, "\\u%04x\\u%04x", r1, r2)
		}
		i += size
	}
	if _, err := io.WriteString(j.w, b.String()); err != nil {
		return 0, err
	}
	return len(p), nil
}

func shouldEscapeTerminalRune(r rune, keepWhitespace bool) bool {
	if keepWhitespace && (r == '\n' || r == '\t') {
		return false
	}
	return unicode.IsControl(r) || isHiddenOrBidiFormatRune(r)
}

func needsTerminalCleaning(text string, keepWhitespace bool) bool {
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && size == 1 {
			return true
		}
		if shouldEscapeTerminalRune(r, keepWhitespace) {
			return true
		}
		i += size
	}
	return false
}

func escapeTerminalControls(text string, keepWhitespace bool) string {
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
			i++
			continue
		}
		if !shouldEscapeTerminalRune(r, keepWhitespace) {
			b.WriteString(text[i : i+size])
			i += size
			continue
		}
		quoted := strconv.QuoteRune(r)
		b.WriteString(quoted[1 : len(quoted)-1])
		i += size
	}
	return b.String()
}

// CleanWriter wraps an io.Writer and escapes control, bidi, and invisible runes
// (preserving '\n' and '\t') across Write boundaries so split multi-byte UTF-8
// sequences cannot bypass cleaning and invalid UTF-8 bytes become U+FFFD.
type CleanWriter struct {
	w           io.Writer
	passthrough func() bool
	mu          sync.Mutex
	pending     []byte
}

// NewCleanWriter returns a CleanWriter wrapping w. If w is already a *CleanWriter,
// it is returned as-is.
func NewCleanWriter(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	if _, ok := w.(*CleanWriter); ok {
		return w
	}
	return &CleanWriter{w: w}
}

// NewConditionalCleanWriter wraps w and passes writes through unchanged whenever
// passthrough returns true (for example, when --json mode is active).
func NewConditionalCleanWriter(w io.Writer, passthrough func() bool) io.Writer {
	if w == nil {
		return nil
	}
	return &CleanWriter{w: UnwrapWriter(w), passthrough: passthrough}
}

// Unwrap returns the underlying writer wrapped by CleanWriter.
func (c *CleanWriter) Unwrap() io.Writer {
	return c.w
}

// UnwrapWriter unwraps any *CleanWriter or *jsonSafeWriter layers to recover
// the underlying writer (for example, to check terminal file descriptors or
// write raw customer bytes).
func UnwrapWriter(w io.Writer) io.Writer {
	for {
		switch wrapped := w.(type) {
		case *CleanWriter:
			w = wrapped.w
		case *jsonSafeWriter:
			w = wrapped.w
		default:
			return w
		}
	}
}

// Flush writes any buffered trailing incomplete UTF-8 bytes as replacement
// characters so partial bytes at stream end are never dropped.
func (c *CleanWriter) Flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) == 0 {
		return nil
	}
	cleaned := escapeTerminalControls(string(c.pending), true)
	c.pending = c.pending[:0]
	_, err := io.WriteString(c.w, cleaned)
	return err
}

// FlushWriter flushes w if it is a *CleanWriter or *jsonSafeWriter.
func FlushWriter(w io.Writer) error {
	switch flusher := w.(type) {
	case *CleanWriter:
		return flusher.Flush()
	case *jsonSafeWriter:
		return flusher.Flush()
	default:
		return nil
	}
}

// incompleteUTF8TailLen returns the number of trailing bytes (0..3) that form
// a valid prefix of a multi-byte UTF-8 sequence not yet terminated.
func incompleteUTF8TailLen(data []byte) int {
	n := len(data)
	for tail := 1; tail <= 3 && tail <= n; tail++ {
		start := n - tail
		b := data[start]
		if b < 0x80 {
			return 0
		}
		if b&0xC0 == 0x80 {
			continue
		}
		var expected int
		switch {
		case b >= 0xC2 && b <= 0xDF:
			expected = 2
		case b >= 0xE0 && b <= 0xEF:
			expected = 3
		case b >= 0xF0 && b <= 0xF4:
			expected = 4
		default:
			return 0
		}
		if tail >= expected {
			return 0
		}
		// Reject overlong or out-of-range second bytes immediately rather than buffering them.
		if tail >= 2 {
			b2 := data[start+1]
			if b == 0xE0 && b2 < 0xA0 {
				return 0
			}
			if b == 0xED && b2 >= 0xA0 {
				return 0
			}
			if b == 0xF0 && b2 < 0x90 {
				return 0
			}
			if b == 0xF4 && b2 >= 0x90 {
				return 0
			}
		}
		return tail
	}
	return 0
}

// Write cleans control runes in p before writing to the underlying writer,
// reporting len(p) on success to satisfy io.Writer.
func (c *CleanWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.passthrough != nil && c.passthrough() {
		if len(c.pending) > 0 {
			if _, err := c.w.Write(c.pending); err != nil {
				return 0, err
			}
			c.pending = c.pending[:0]
		}
		return c.w.Write(p)
	}
	var data []byte
	if len(c.pending) > 0 {
		data = append(c.pending, p...)
		c.pending = nil
	} else {
		data = p
	}
	tail := incompleteUTF8TailLen(data)
	if tail > 0 {
		c.pending = append([]byte(nil), data[len(data)-tail:]...)
		data = data[:len(data)-tail]
	}
	if len(data) == 0 {
		return len(p), nil
	}
	text := string(data)
	if !needsTerminalCleaning(text, true) {
		if _, err := c.w.Write(data); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	cleaned := escapeTerminalControls(text, true)
	if _, err := io.WriteString(c.w, cleaned); err != nil {
		return 0, err
	}
	return len(p), nil
}

// CleanPreservingSGR cleans text that may already contain lipgloss SGR
// color escapes (`ESC [ <digits;...> m`) while escaping all other control,
// bidi, and invisible format runes (including OSC, CSI non-SGR, BEL, CR, NUL,
// C1 controls, and bare ESC) and replacing invalid UTF-8 bytes with U+FFFD.
func CleanPreservingSGR(text string) string {
	if !needsTerminalCleaning(text, true) {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		if text[i] == 0x1b && i+1 < len(text) && text[i+1] == '[' {
			if end, ok := matchSGRSequence(text, i); ok {
				b.WriteString(text[i:end])
				i = end
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
			i++
			continue
		}
		if !shouldEscapeTerminalRune(r, true) {
			b.WriteString(text[i : i+size])
		} else {
			quoted := strconv.QuoteRune(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		}
		i += size
	}
	return b.String()
}

func matchSGRSequence(s string, start int) (int, bool) {
	j := start + 2
	limit := min(len(s), start+64)
	for j < limit {
		c := s[j]
		if c == 'm' {
			return j + 1, true
		}
		if (c >= '0' && c <= '9') || c == ';' || c == ':' {
			j++
			continue
		}
		return 0, false
	}
	return 0, false
}
