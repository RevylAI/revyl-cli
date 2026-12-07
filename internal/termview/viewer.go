package termview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Target is the screen a viewer shows and the input it can send there.
// Coordinates and directions are in the target's own units and axes, as
// InputSpace reports them.
type Target interface {
	// Describe names the target for the status line.
	Describe() string
	// Capture returns the current screen as a PNG.
	Capture(ctx context.Context) ([]byte, error)
	// CaptureFailureIsFinal reports whether a Capture error means the screen
	// is gone for good, such as an ended session, so retrying cannot help.
	CaptureFailureIsFinal(err error) bool
	// InputSpace returns where input lands for a frame of the given pixel
	// size.
	InputSpace(frameWidthPx, frameHeightPx int) InputSpace
	Tap(ctx context.Context, x, y int) error
	Drag(ctx context.Context, fromX, fromY, toX, toY int) error
	// Scroll moves the content so more of it shows in direction ("up",
	// "down", "left" or "right"), steps times.
	Scroll(ctx context.Context, x, y int, direction string, steps int) error
	TypeText(ctx context.Context, text string) error
	PressKey(ctx context.Context, key Key) error
}

// Terminal is the pane the viewer draws into, already in raw mode.
type Terminal interface {
	io.Writer
	// Input delivers raw bytes typed or reported by the terminal.
	Input() <-chan []byte
	// Size returns the pane size in cells and, when known, the cell size in
	// pixels.
	Size() (cols, rows int, cell CellSize, err error)
	// Resized signals that Size may have changed.
	Resized() <-chan struct{}
}

// Options configure a viewer run.
type Options struct {
	Renderer  Renderer
	FPS       int
	MaxCols   int
	MaxRows   int
	TrueColor bool
	Getenv    func(string) string
	// InitialFrame is a PNG already captured, drawn before the first capture
	// from the loop returns.
	InitialFrame []byte
	// CaptureRetryFor bounds how long captures may keep failing before Run
	// gives up; zero means DefaultCaptureRetryFor.
	CaptureRetryFor time.Duration
	// CaptureTimeout bounds one screenshot request; zero means
	// DefaultCaptureTimeout.
	CaptureTimeout time.Duration
	// SixelUnavailable is set when the terminal answers that it draws sixel
	// but the screen behind it cannot, as tmux answers on a terminal without
	// sixel.
	SixelUnavailable bool
}

// Summary describes a finished viewer run.
type Summary struct {
	Renderer Renderer
	Frames   int
	Inputs   int
}

const (
	MinFPS                   = 1
	MaxFPS                   = 30
	DefaultFPS               = 8
	probeTimeout             = 1500 * time.Millisecond
	captureConcurrency       = 2
	DefaultCaptureRetryFor   = 30 * time.Second
	DefaultCaptureTimeout    = 10 * time.Second
	staleFrameAfter          = 3 * time.Second
	captureRetryBackoffStart = 250 * time.Millisecond
	captureRetryBackoffMax   = 2 * time.Second
	wheelSettle              = 150 * time.Millisecond
	typeSettle               = 400 * time.Millisecond
	escapeSettle             = 50 * time.Millisecond
	actionDrainTimeout       = 5 * time.Second
	maxQueuedActions         = 16
	maxWheelSteps            = 10
)

// ErrCaptureFailed wraps the last capture error after repeated failures.
var ErrCaptureFailed = errors.New("screen capture kept failing")

// ErrInputNotDelivered means the viewer quit before input it had accepted
// reached the screen.
var ErrInputNotDelivered = errors.New("quit before all input reached the screen")

type capturedFrame struct {
	sequence  int
	startedAt time.Time
	image     image.Image
	err       error
}

type actionResult struct {
	label string
	err   error
}

type queuedAction struct {
	label string
	run   func(context.Context) error
}

type viewer struct {
	term     Terminal
	target   Target
	opts     Options
	renderer Renderer
	cell     CellSize
	parser   InputParser

	cols, rows   int
	frame        Rect
	lastImage    image.Image
	kittyImageID uint32
	shownSeq     int
	frameTimes   []time.Time
	frameAge     time.Duration
	lastFrameAt  time.Time
	waitingShown bool

	typing     bool
	typeBuffer strings.Builder
	pressed    bool
	pressCol   int
	pressRow   int
	wheelDir   string
	wheelSteps int
	wheelCol   int
	wheelRow   int
	status     string
	actions    chan queuedAction
	summary    Summary
	sequence   atomic.Int64
}

func (v *viewer) nextSequence() int { return int(v.sequence.Add(1)) }

// Run shows target in term until the person quits, ctx ends, or capture
// keeps failing. It restores the screen modes it changed before returning.
func Run(ctx context.Context, term Terminal, target Target, opts Options) (Summary, error) {
	if opts.FPS < MinFPS || opts.FPS > MaxFPS {
		return Summary{}, fmt.Errorf("--fps must be between %d and %d", MinFPS, MaxFPS)
	}
	if opts.Getenv == nil {
		opts.Getenv = func(string) string { return "" }
	}
	if opts.CaptureRetryFor <= 0 {
		opts.CaptureRetryFor = DefaultCaptureRetryFor
	}
	if opts.CaptureTimeout <= 0 {
		opts.CaptureTimeout = DefaultCaptureTimeout
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	v := &viewer{term: term, target: target, opts: opts, actions: make(chan queuedAction, maxQueuedActions)}
	if _, err := io.WriteString(term, enterScreen); err != nil {
		return Summary{}, err
	}
	defer func() {
		teardown := leaveScreen
		if v.renderer == RendererKitty {
			teardown = kittyDeleteAll + teardown
		}
		_, _ = io.WriteString(term, teardown)
	}()

	probed := v.probe(ctx)
	caps := ParseProbeReplies(probed)
	if opts.SixelUnavailable {
		caps.Sixel = false
	}
	v.renderer = ChooseRenderer(opts.Renderer, caps, opts.Getenv)
	v.summary.Renderer = v.renderer
	if caps.Cell.WidthPx > 0 {
		v.cell = caps.Cell
	}
	if err := v.measure(); err != nil {
		return v.summary, err
	}
	for _, event := range v.parser.Feed(probed) {
		if v.handle(event) {
			return v.summary, nil
		}
	}
	v.status = "Loading the screen..."
	v.drawStatus()
	if len(opts.InitialFrame) > 0 {
		if img, err := png.Decode(bytes.NewReader(opts.InitialFrame)); err == nil {
			v.lastImage = img
			if err := v.render(time.Time{}); err != nil {
				return v.summary, err
			}
		}
	}

	frames := make(chan capturedFrame, captureConcurrency)
	refresh := make(chan struct{}, captureConcurrency)
	for worker := 0; worker < captureConcurrency; worker++ {
		go v.captureLoop(ctx, worker, frames, refresh)
	}
	results := make(chan actionResult, maxQueuedActions)
	drained := make(chan struct{})
	go v.actionLoop(ctx, results, refresh, drained)
	quit := func() (Summary, error) {
		v.flushWheel()
		v.flushTyping()
		return v.summary, v.drainActions(drained)
	}

	var wheelTimer, typeTimer, escapeTimer <-chan time.Time
	if v.parser.PendingEscape() {
		escapeTimer = time.After(escapeSettle)
	}
	// readInput applies one chunk of input and reports whether it quit.
	readInput := func(chunk []byte) bool {
		for _, event := range v.parser.Feed(chunk) {
			if v.handle(event) {
				return true
			}
		}
		escapeTimer = nil
		if v.parser.PendingEscape() {
			escapeTimer = time.After(escapeSettle)
		}
		if v.wheelSteps > 0 {
			wheelTimer = time.After(wheelSettle)
		}
		if v.typeBuffer.Len() > 0 {
			typeTimer = time.After(typeSettle)
		}
		v.drawStatus()
		return false
	}
	var failingSince time.Time
	var lastFailure string
	staleCheck := time.NewTicker(time.Second)
	defer staleCheck.Stop()
	for {
		select {
		case <-ctx.Done():
			return v.summary, ctx.Err()
		case frame := <-frames:
			if frame.sequence < v.shownSeq {
				continue
			}
			if frame.err != nil {
				if ctx.Err() != nil {
					return v.summary, ctx.Err()
				}
				if target.CaptureFailureIsFinal(frame.err) {
					return v.summary, frame.err
				}
				if failingSince.IsZero() {
					failingSince = time.Now()
				}
				if time.Since(failingSince) >= opts.CaptureRetryFor {
					return v.summary, fmt.Errorf("%w for %s: %v", ErrCaptureFailed, opts.CaptureRetryFor, frame.err)
				}
				lastFailure = firstLine(frame.err.Error())
				v.status = reconnectingStatus(failingSince, lastFailure)
				v.drawStatus()
				continue
			}
			if !failingSince.IsZero() {
				failingSince = time.Time{}
				v.status = "Reconnected"
			} else if v.waitingShown {
				v.status = ""
			}
			v.waitingShown = false
			v.shownSeq = frame.sequence
			v.lastImage = frame.image
			if err := v.render(frame.startedAt); err != nil {
				return v.summary, err
			}
		case <-staleCheck.C:
			since := time.Since(v.lastFrameAt)
			switch {
			case !failingSince.IsZero():
				v.status = reconnectingStatus(failingSince, lastFailure)
			case !v.lastFrameAt.IsZero() && since >= staleFrameAfter:
				v.status = fmt.Sprintf("Waiting for the screen (%ds)", int(since.Seconds()))
				v.waitingShown = true
			default:
				continue
			}
			v.drawStatus()
		case <-term.Resized():
			if err := v.measure(); err != nil {
				return v.summary, err
			}
			v.frame = Rect{}
			if err := v.render(time.Time{}); err != nil {
				return v.summary, err
			}
		case chunk, ok := <-term.Input():
			if !ok {
				return v.summary, nil
			}
			if readInput(chunk) {
				return quit()
			}
		case <-escapeTimer:
			escapeTimer = nil
			select {
			case chunk, ok := <-term.Input():
				// Input that arrived while the viewer was busy may finish the
				// sequence the ESC started, so it is read before ESC is a key.
				if !ok {
					return v.summary, nil
				}
				if readInput(chunk) {
					return quit()
				}
				continue
			default:
			}
			for _, event := range v.parser.FlushEscape() {
				if v.handle(event) {
					return quit()
				}
			}
			v.drawStatus()
		case <-wheelTimer:
			wheelTimer = nil
			v.flushWheel()
			v.drawStatus()
		case <-typeTimer:
			typeTimer = nil
			v.flushTyping()
			v.drawStatus()
		case result := <-results:
			if result.err != nil {
				v.status = fmt.Sprintf("%s failed: %s", result.label, firstLine(result.err.Error()))
			} else {
				v.status = result.label
			}
			v.drawStatus()
		}
	}
}

const (
	enterScreen    = "\x1b[?1049h\x1b[?25l\x1b[2J\x1b[?1000h\x1b[?1006h"
	leaveScreen    = "\x1b[?1006l\x1b[?1000l\x1b[0m\x1b[2J\x1b[?25h\x1b[?1049l"
	kittyDeleteAll = "\x1b_Ga=d,d=A,q=2\x1b\\"
	clearScreen    = "\x1b[2J"
)

func (v *viewer) probe(ctx context.Context) []byte {
	// tmux takes the kitty query for a window title and cannot pass kitty
	// images through anyway.
	if v.opts.Renderer != RendererAuto && v.opts.Renderer != "" || v.opts.Getenv("TMUX") != "" {
		if _, err := io.WriteString(v.term, "\x1b[16t\x1b[c"); err != nil {
			return nil
		}
	} else if _, err := io.WriteString(v.term, ProbeQueries); err != nil {
		return nil
	}
	var replies []byte
	deadline := time.After(probeTimeout)
	for {
		select {
		case chunk, ok := <-v.term.Input():
			if !ok {
				return replies
			}
			replies = append(replies, chunk...)
			if ParseProbeReplies(replies).Answered {
				return replies
			}
		case <-deadline:
			return replies
		case <-ctx.Done():
			return replies
		}
	}
}

func (v *viewer) measure() error {
	cols, rows, cell, err := v.term.Size()
	if err != nil {
		return fmt.Errorf("read the terminal size: %w", err)
	}
	v.cols, v.rows = cols, rows
	if cell.WidthPx > 0 && cell.HeightPx > 0 {
		v.cell = cell
	}
	_, err = io.WriteString(v.term, clearScreen)
	return err
}

func (v *viewer) paneSize() (int, int) {
	cols, rows := v.cols, v.rows-1
	if v.opts.MaxCols > 0 && cols > v.opts.MaxCols {
		cols = v.opts.MaxCols
	}
	if v.opts.MaxRows > 0 && rows > v.opts.MaxRows {
		rows = v.opts.MaxRows
	}
	return cols, rows
}

// render draws the last frame. capturedAt is when its capture started, or
// zero for a redraw of a frame already shown.
func (v *viewer) render(capturedAt time.Time) error {
	if v.lastImage == nil {
		return nil
	}
	bounds := v.lastImage.Bounds()
	paneCols, paneRows := v.paneSize()
	if v.renderer == RendererSixel {
		paneCols, paneRows = SixelPaneLimit(bounds.Dx(), bounds.Dy(), paneCols, paneRows, FrameCellSize(v.renderer, v.cell))
	}
	frame := FitFrame(bounds.Dx(), bounds.Dy(), paneCols, paneRows, FrameCellSize(v.renderer, v.cell))
	frame.Col = (v.cols - frame.Cols) / 2
	var out bytes.Buffer
	if frame != v.frame {
		if v.renderer == RendererKitty {
			out.WriteString(kittyDeleteAll)
		}
		out.WriteString(clearScreen)
		v.frame = frame
	}
	previousID := v.kittyImageID
	v.kittyImageID = 1 + v.kittyImageID%2
	encoded, err := EncodeFrame(v.renderer, v.lastImage, frame, v.cell, v.opts.TrueColor, v.kittyImageID)
	if err != nil {
		return err
	}
	out.Write(encoded)
	if v.renderer == RendererKitty && previousID != 0 {
		out.Write(KittyDeleteImage(previousID))
	}
	v.summary.Frames++
	now := time.Now()
	if !capturedAt.IsZero() {
		v.frameAge = now.Sub(capturedAt)
	}
	if !capturedAt.IsZero() || v.lastFrameAt.IsZero() {
		v.lastFrameAt = now
	}
	v.frameTimes = append(v.frameTimes, now)
	for len(v.frameTimes) > 1 && now.Sub(v.frameTimes[0]) > 3*time.Second {
		v.frameTimes = v.frameTimes[1:]
	}
	if v.status == "Loading the screen..." {
		v.status = ""
	}
	out.WriteString(v.statusLine())
	_, err = v.term.Write(out.Bytes())
	return err
}

func (v *viewer) fps() float64 {
	if len(v.frameTimes) < 2 {
		return 0
	}
	span := v.frameTimes[len(v.frameTimes)-1].Sub(v.frameTimes[0]).Seconds()
	if span <= 0 {
		return 0
	}
	return float64(len(v.frameTimes)-1) / span
}

func (v *viewer) statusLine() string {
	line := fmt.Sprintf(" %s · %s · %.1f fps · %d ms", v.target.Describe(), v.renderer, v.fps(), v.frameAge.Milliseconds())
	if v.status != "" {
		line += " │ " + v.status
	}
	if v.typing {
		line += " │ TYPING: keys go to the screen · Esc stop typing · Ctrl+C quit"
	} else {
		line += " │ click tap · drag swipe · wheel scroll · i type · q quit"
	}
	line = truncateRunes(line, v.cols)
	return fmt.Sprintf("\x1b[%d;1H\x1b[2K\x1b[7m%s\x1b[0m", v.rows, line)
}

func (v *viewer) drawStatus() {
	_, _ = io.WriteString(v.term, v.statusLine())
}

// handle applies one input event and reports whether the person quit.
func (v *viewer) handle(event Event) bool {
	switch event.Kind {
	case EventKey:
		switch event.Key {
		case KeyCtrlC, KeyCtrlQ:
			return true
		case KeyEscape:
			if v.typing {
				v.flushTyping()
				v.typing = false
			}
			return false
		}
		if v.typing {
			v.flushTyping()
			key := event.Key
			v.enqueue("Pressed "+string(key), func(ctx context.Context) error { return v.target.PressKey(ctx, key) })
		}
	case EventRune:
		if v.typing {
			v.typeBuffer.WriteRune(event.Rune)
			return false
		}
		switch event.Rune {
		case 'q', 'Q':
			return true
		case 'i', 'I':
			v.typing = true
		}
	case EventMousePress:
		if event.Button != 0 {
			return false
		}
		v.flushTyping()
		v.pressed = v.frame.Contains(event.Col, event.Row)
		v.pressCol, v.pressRow = event.Col, event.Row
	case EventMouseRelease:
		if !v.pressed {
			return false
		}
		v.pressed = false
		v.gesture(event.Col, event.Row)
	case EventWheel:
		if !v.frame.Contains(event.Col, event.Row) {
			return false
		}
		if v.wheelDir != event.Wheel {
			v.flushWheel()
			v.wheelDir = event.Wheel
		}
		v.wheelCol, v.wheelRow = event.Col, event.Row
		if v.wheelSteps < maxWheelSteps {
			v.wheelSteps++
		}
	}
	return false
}

func (v *viewer) inputSpace() InputSpace {
	if v.lastImage == nil {
		return InputSpace{}
	}
	bounds := v.lastImage.Bounds()
	return v.target.InputSpace(bounds.Dx(), bounds.Dy())
}

// inputPoint maps the cell (col, row) to where the target takes input.
func (v *viewer) inputPoint(space InputSpace, col, row int) (int, int, bool) {
	x, y, ok := DevicePoint(v.frame, col, row, space.Width, space.Height)
	if !ok {
		return 0, 0, false
	}
	x, y = space.ToInput(x, y)
	return x, y, true
}

func (v *viewer) gesture(releaseCol, releaseRow int) {
	space := v.inputSpace()
	fromX, fromY, ok := v.inputPoint(space, v.pressCol, v.pressRow)
	if !ok {
		return
	}
	releaseCol, releaseRow = ClampToFrame(v.frame, releaseCol, releaseRow)
	if absInt(releaseCol-v.pressCol) <= 1 && absInt(releaseRow-v.pressRow) <= 1 {
		v.enqueue(fmt.Sprintf("Tapped (%d, %d)", fromX, fromY), func(ctx context.Context) error { return v.target.Tap(ctx, fromX, fromY) })
		return
	}
	toX, toY, _ := v.inputPoint(space, releaseCol, releaseRow)
	v.enqueue(fmt.Sprintf("Dragged (%d, %d) to (%d, %d)", fromX, fromY, toX, toY), func(ctx context.Context) error {
		return v.target.Drag(ctx, fromX, fromY, toX, toY)
	})
}

func (v *viewer) flushWheel() {
	if v.wheelSteps == 0 {
		return
	}
	direction, steps := v.wheelDir, v.wheelSteps
	v.wheelSteps = 0
	space := v.inputSpace()
	x, y, ok := v.inputPoint(space, v.wheelCol, v.wheelRow)
	if !ok {
		return
	}
	inputDirection := space.ToInputDirection(direction)
	v.enqueue(fmt.Sprintf("Scrolled %s", direction), func(ctx context.Context) error {
		return v.target.Scroll(ctx, x, y, inputDirection, steps)
	})
}

func (v *viewer) flushTyping() {
	if v.typeBuffer.Len() == 0 {
		return
	}
	text := v.typeBuffer.String()
	v.typeBuffer.Reset()
	v.enqueue(fmt.Sprintf("Typed %d characters", utf8.RuneCountInString(text)), func(ctx context.Context) error {
		return v.target.TypeText(ctx, text)
	})
}

func (v *viewer) enqueue(label string, run func(context.Context) error) {
	select {
	case v.actions <- queuedAction{label: label, run: run}:
		v.summary.Inputs++
		v.status = label + "..."
	default:
		v.status = "Busy; dropped " + strings.ToLower(label[:1]) + label[1:]
	}
}

// drainActions lets input the viewer already accepted reach the screen
// before Run returns, for at most actionDrainTimeout.
func (v *viewer) drainActions(drained <-chan struct{}) error {
	close(v.actions)
	select {
	case <-drained:
		return nil
	case <-time.After(actionDrainTimeout):
		return fmt.Errorf("%w: input was still being sent after %s", ErrInputNotDelivered, actionDrainTimeout)
	}
}

func (v *viewer) actionLoop(ctx context.Context, results chan<- actionResult, refresh chan<- struct{}, drained chan<- struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case action, ok := <-v.actions:
			if !ok {
				close(drained)
				return
			}
			err := action.run(ctx)
			for i := 0; i < captureConcurrency; i++ {
				select {
				case refresh <- struct{}{}:
				default:
				}
			}
			select {
			case results <- actionResult{label: action.label, err: err}:
			case <-ctx.Done():
				return
			default:
			}
		}
	}
}

func reconnectingStatus(failingSince time.Time, failure string) string {
	return fmt.Sprintf("Reconnecting (%ds): %s", int(time.Since(failingSince).Seconds()), failure)
}

// captureOnce bounds one screenshot so a request stuck on a dead connection
// counts as a failure instead of freezing the frame.
func (v *viewer) captureOnce(ctx context.Context) ([]byte, error) {
	captureCtx, cancel := context.WithTimeout(ctx, v.opts.CaptureTimeout)
	defer cancel()
	data, err := v.target.Capture(captureCtx)
	if err != nil && ctx.Err() == nil && errors.Is(captureCtx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("no screenshot within %s", v.opts.CaptureTimeout)
	}
	return data, err
}

func (v *viewer) captureLoop(ctx context.Context, worker int, frames chan<- capturedFrame, refresh <-chan struct{}) {
	interval := time.Duration(captureConcurrency) * time.Second / time.Duration(v.opts.FPS)
	if worker > 0 {
		select {
		case <-time.After(interval / time.Duration(captureConcurrency) * time.Duration(worker)):
		case <-ctx.Done():
			return
		}
	}
	backoff := time.Duration(0)
	for {
		started := time.Now()
		sequence := v.nextSequence()
		frame := capturedFrame{sequence: sequence, startedAt: started}
		data, err := v.captureOnce(ctx)
		if err == nil {
			frame.image, err = png.Decode(bytes.NewReader(data))
			if err != nil {
				err = fmt.Errorf("decode screenshot: %w", err)
			}
		}
		frame.err = err
		select {
		case frames <- frame:
		case <-ctx.Done():
			return
		}
		wait := interval - time.Since(started)
		if err != nil {
			backoff = nextCaptureBackoff(backoff)
			wait = backoff
		} else {
			backoff = 0
		}
		if wait <= 0 {
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-refresh:
			timer.Stop()
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

func nextCaptureBackoff(previous time.Duration) time.Duration {
	if previous <= 0 {
		return captureRetryBackoffStart
	}
	if next := previous * 2; next < captureRetryBackoffMax {
		return next
	}
	return captureRetryBackoffMax
}

func firstLine(text string) string {
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		return text[:i]
	}
	return text
}

func truncateRunes(text string, width int) string {
	if width <= 0 {
		return ""
	}
	if utf8.RuneCountInString(text) <= width {
		return text + strings.Repeat(" ", width-utf8.RuneCountInString(text))
	}
	runes := []rune(text)
	return string(runes[:width-1]) + "…"
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
