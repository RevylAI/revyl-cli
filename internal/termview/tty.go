package termview

import (
	"errors"
	"io"
	"os"
	"sync"

	"golang.org/x/term"
)

// ErrNotTerminal means standard input or output is not an interactive terminal.
var ErrNotTerminal = errors.New("the terminal viewer needs an interactive terminal on standard input and output")

// TTY is the process's controlling terminal in raw mode.
type TTY struct {
	in       *os.File
	out      *os.File
	state    *term.State
	input    chan []byte
	resized  chan struct{}
	stopSize func()
	closed   sync.Once
	closeErr error
}

// IsInteractive reports whether standard input and output are terminals.
func IsInteractive() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

// OpenTTY puts standard input in raw mode and starts reading it. Close
// restores the previous mode.
func OpenTTY() (*TTY, error) {
	in, out := os.Stdin, os.Stdout
	if !IsInteractive() {
		return nil, ErrNotTerminal
	}
	state, err := term.MakeRaw(int(in.Fd()))
	if err != nil {
		return nil, err
	}
	t := &TTY{in: in, out: out, state: state, input: make(chan []byte, 64), resized: make(chan struct{}, 1)}
	t.stopSize = watchResize(t.out, t.resized)
	go t.readInput()
	return t, nil
}

func (t *TTY) readInput() {
	buffer := make([]byte, 4096)
	for {
		n, err := t.in.Read(buffer)
		if n > 0 {
			t.input <- append([]byte(nil), buffer[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				close(t.input)
			}
			return
		}
	}
}

func (t *TTY) Write(p []byte) (int, error) { return t.out.Write(p) }

// Input delivers raw input bytes.
func (t *TTY) Input() <-chan []byte { return t.input }

// Resized signals a change of the pane size.
func (t *TTY) Resized() <-chan struct{} { return t.resized }

// Size returns the pane size in cells and the cell size in pixels when the
// terminal reports it.
func (t *TTY) Size() (int, int, CellSize, error) {
	cols, rows, err := term.GetSize(int(t.out.Fd()))
	if err != nil {
		return 0, 0, CellSize{}, err
	}
	return cols, rows, cellSize(t.out, cols, rows), nil
}

// Close restores the terminal mode OpenTTY changed. Later calls return the
// first call's result.
func (t *TTY) Close() error {
	t.closed.Do(func() {
		t.stopSize()
		t.closeErr = term.Restore(int(t.in.Fd()), t.state)
	})
	return t.closeErr
}
