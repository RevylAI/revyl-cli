package termview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const viewerTestTimeout = 5 * time.Second

type fakeTerminal struct {
	mu       sync.Mutex
	out      bytes.Buffer
	input    chan []byte
	resized  chan struct{}
	rendered chan struct{}
}

func newFakeTerminal() *fakeTerminal {
	return &fakeTerminal{input: make(chan []byte, 16), resized: make(chan struct{}), rendered: make(chan struct{}, 64)}
}

func (f *fakeTerminal) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.out.Write(p)
	if bytes.Contains(p, []byte("\x1b_Ga=T")) {
		select {
		case f.rendered <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func (f *fakeTerminal) Input() <-chan []byte     { return f.input }
func (f *fakeTerminal) Resized() <-chan struct{} { return f.resized }
func (f *fakeTerminal) Size() (int, int, CellSize, error) {
	return 100, 41, CellSize{WidthPx: 10, HeightPx: 20}, nil
}

func (f *fakeTerminal) output() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.String()
}

type fakeTarget struct {
	frame      []byte
	mu         sync.Mutex
	captureErr error
	finalErr   error
	captures   int
	nativeAxes bool
	actions    chan string
}

func newFakeTarget(t *testing.T) *fakeTarget {
	t.Helper()
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 200, 400))); err != nil {
		t.Fatal(err)
	}
	return &fakeTarget{frame: encoded.Bytes(), actions: make(chan string, 16)}
}

func (f *fakeTarget) Describe() string { return "Test phone" }
func (f *fakeTarget) Capture(context.Context) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.captures++
	if f.captureErr != nil {
		return nil, f.captureErr
	}
	return f.frame, nil
}
func (f *fakeTarget) setCaptureErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.captureErr = err
}
func (f *fakeTarget) CaptureFailureIsFinal(err error) bool {
	return f.finalErr != nil && errors.Is(err, f.finalErr)
}
func (f *fakeTarget) InputSpace(int, int) InputSpace {
	if f.nativeAxes {
		return InputSpace{Width: 400, Height: 800, NativeAxes: true}
	}
	return InputSpace{Width: 400, Height: 800}
}
func (f *fakeTarget) Tap(_ context.Context, x, y int) error {
	f.actions <- fmt.Sprintf("tap %d,%d", x, y)
	return nil
}
func (f *fakeTarget) Drag(_ context.Context, fromX, fromY, toX, toY int) error {
	f.actions <- fmt.Sprintf("drag %d,%d -> %d,%d", fromX, fromY, toX, toY)
	return nil
}
func (f *fakeTarget) Scroll(_ context.Context, x, y int, direction string, steps int) error {
	f.actions <- fmt.Sprintf("scroll %s x%d at %d,%d", direction, steps, x, y)
	return nil
}
func (f *fakeTarget) TypeText(_ context.Context, text string) error {
	f.actions <- "type " + text
	return nil
}
func (f *fakeTarget) PressKey(_ context.Context, key Key) error {
	f.actions <- "key " + string(key)
	return nil
}

type viewerRun struct {
	summary Summary
	err     error
}

func startViewer(t *testing.T, term *fakeTerminal, target *fakeTarget) <-chan viewerRun {
	t.Helper()
	return startViewerWith(t, term, target, Options{}, "")
}

func startViewerWith(t *testing.T, term *fakeTerminal, target *fakeTarget, opts Options, afterProbe string) <-chan viewerRun {
	t.Helper()
	done := make(chan viewerRun, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	opts.Renderer, opts.FPS, opts.TrueColor = RendererAuto, MaxFPS, true
	go func() {
		summary, err := Run(ctx, term, target, opts)
		done <- viewerRun{summary, err}
	}()
	term.input <- []byte("\x1b_Gi=31;OK\x1b\\\x1b[?62;4c" + afterProbe)
	return done
}

func waitFor[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(viewerTestTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

func TestRunSendsClicksDragsWheelAndTypingToTheTargetThenRestoresTheScreen(t *testing.T) {
	term, target := newFakeTerminal(), newFakeTarget(t)
	done := startViewer(t, term, target)
	waitFor(t, term.rendered, "the first frame")

	term.input <- []byte("\x1b[<0;51;21M\x1b[<0;51;21m")
	if got := waitFor(t, target.actions, "the tap"); got != "tap 205,410" {
		t.Fatalf("click = %q, want tap 205,410 at the center of cell (50, 20)", got)
	}
	term.input <- []byte("\x1b[<0;35;5M\x1b[<0;35;30m")
	if got := waitFor(t, target.actions, "the drag"); got != "drag 45,90 -> 45,590" {
		t.Fatalf("drag = %q", got)
	}
	term.input <- []byte("\x1b[<65;51;21M\x1b[<65;51;21M")
	if got := waitFor(t, target.actions, "the scroll"); got != "scroll down x2 at 205,410" {
		t.Fatalf("wheel = %q, want two coalesced steps", got)
	}
	term.input <- []byte("iqhi\r")
	if got := waitFor(t, target.actions, "the typed text"); got != "type qhi" {
		t.Fatalf("typing = %q, want q typed rather than quitting", got)
	}
	if got := waitFor(t, target.actions, "the enter key"); got != "key enter" {
		t.Fatalf("key = %q", got)
	}
	term.input <- []byte{0x1b}
	term.input <- []byte("q")

	run := waitFor(t, done, "the viewer to quit")
	if run.err != nil {
		t.Fatalf("Run error = %v", run.err)
	}
	if run.summary.Renderer != RendererKitty || run.summary.Inputs != 5 || run.summary.Frames == 0 {
		t.Fatalf("summary = %+v, want kitty with 5 inputs and frames shown", run.summary)
	}
	output := term.output()
	if !strings.HasPrefix(output, enterScreen) || !strings.HasSuffix(output, kittyDeleteAll+leaveScreen) {
		t.Fatalf("output does not enter and then restore the screen modes")
	}
}

func TestRunDeliversTextTypedRightBeforeQuitting(t *testing.T) {
	term, target := newFakeTerminal(), newFakeTarget(t)
	done := startViewer(t, term, target)
	waitFor(t, term.rendered, "the first frame")

	term.input <- []byte("ihello\x1bq")

	if run := waitFor(t, done, "the viewer to quit"); run.err != nil {
		t.Fatalf("Run error = %v", run.err)
	}
	select {
	case got := <-target.actions:
		if got != "type hello" {
			t.Fatalf("action = %q, want the typed text", got)
		}
	default:
		t.Fatal("Run returned before the typed text reached the target")
	}
}

func TestRunJoinsAClickSplitRightAfterItsEscape(t *testing.T) {
	term, target := newFakeTerminal(), newFakeTarget(t)
	done := startViewer(t, term, target)
	waitFor(t, term.rendered, "the first frame")

	term.input <- []byte{0x1b}
	term.input <- []byte("[<0;51;21M\x1b[<0;51;21m")

	if got := waitFor(t, target.actions, "the tap"); got != "tap 205,410" {
		t.Fatalf("split click = %q, want tap 205,410", got)
	}
	term.input <- []byte("q")
	waitFor(t, done, "the viewer to quit")
}

func TestRunIgnoresClicksOutsideTheFrame(t *testing.T) {
	term, target := newFakeTerminal(), newFakeTarget(t)
	done := startViewer(t, term, target)
	waitFor(t, term.rendered, "the first frame")

	term.input <- []byte("\x1b[<0;5;5M\x1b[<0;5;5m")
	term.input <- []byte("\x03")

	run := waitFor(t, done, "the viewer to quit")
	if run.err != nil || run.summary.Inputs != 0 {
		t.Fatalf("Run = %+v, %v; want a clean quit with no input sent", run.summary, run.err)
	}
	select {
	case action := <-target.actions:
		t.Fatalf("a click outside the frame sent %q", action)
	default:
	}
}

func TestRunGivesUpWhenCapturesKeepFailingPastTheRetryWindow(t *testing.T) {
	term, target := newFakeTerminal(), newFakeTarget(t)
	target.captureErr = errors.New("worker unreachable")
	done := startViewerWith(t, term, target, Options{CaptureRetryFor: time.Millisecond}, "")

	run := waitFor(t, done, "the viewer to give up")
	if !errors.Is(run.err, ErrCaptureFailed) || !strings.Contains(run.err.Error(), "worker unreachable") {
		t.Fatalf("Run error = %v, want ErrCaptureFailed with the last cause", run.err)
	}
	if !strings.HasSuffix(term.output(), leaveScreen) {
		t.Fatal("the screen modes were not restored after the failure")
	}
}

func TestRunKeepsViewingThroughATransientCaptureFailure(t *testing.T) {
	term, target := newFakeTerminal(), newFakeTarget(t)
	target.captureErr = errors.New("connection reset")
	done := startViewer(t, term, target)

	deadline := time.After(viewerTestTimeout)
	for !strings.Contains(term.output(), "Reconnecting") {
		select {
		case <-deadline:
			t.Fatal("the viewer never reported that it was reconnecting")
		case <-time.After(5 * time.Millisecond):
		}
	}
	target.setCaptureErr(nil)
	waitFor(t, term.rendered, "a frame after the failure cleared")
	term.input <- []byte("q")

	if run := waitFor(t, done, "the viewer to quit"); run.err != nil {
		t.Fatalf("Run error = %v, want a clean quit after reconnecting", run.err)
	}
}

type stuckTarget struct{ *fakeTarget }

func (s stuckTarget) Capture(ctx context.Context) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestRunReportsAScreenshotStuckPastItsTimeoutAsReconnecting(t *testing.T) {
	term, target := newFakeTerminal(), newFakeTarget(t)
	done := make(chan viewerRun, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		summary, err := Run(ctx, term, stuckTarget{target}, Options{Renderer: RendererAuto, FPS: MaxFPS, TrueColor: true, CaptureTimeout: 20 * time.Millisecond})
		done <- viewerRun{summary, err}
	}()
	term.input <- []byte("\x1b_Gi=31;OK\x1b\\\x1b[?62;4c")

	deadline := time.After(viewerTestTimeout)
	for !strings.Contains(term.output(), "Reconnecting") || !strings.Contains(term.output(), "no screenshot within 20ms") {
		select {
		case <-deadline:
			t.Fatal("a stuck screenshot was never reported as a failure")
		case <-time.After(5 * time.Millisecond):
		}
	}
	term.input <- []byte("q")
	if run := waitFor(t, done, "the viewer to quit"); run.err != nil {
		t.Fatalf("Run error = %v, want a clean quit", run.err)
	}
}

// orderedTarget answers its first capture, with a final error, only once
// release is closed after a later capture is on screen, as a slow request
// that timed out on a worker that later recovered would. Later captures
// succeed, so the worker that returned the error draws a frame only after Run
// has handled it.
type orderedTarget struct {
	*fakeTarget
	calls   atomic.Int32
	release chan struct{}
	ended   error
}

func (o *orderedTarget) Capture(ctx context.Context) ([]byte, error) {
	if o.calls.Add(1) == 1 {
		select {
		case <-o.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return nil, o.ended
	}
	return o.fakeTarget.Capture(ctx)
}

func (o *orderedTarget) CaptureFailureIsFinal(err error) bool { return errors.Is(err, o.ended) }

func TestRunIgnoresAnErrorFromACaptureOlderThanTheFrameOnScreen(t *testing.T) {
	term := newFakeTerminal()
	target := &orderedTarget{fakeTarget: newFakeTarget(t), release: make(chan struct{}), ended: errors.New("session ended")}
	done := make(chan viewerRun, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		summary, err := Run(ctx, term, target, Options{Renderer: RendererAuto, FPS: 1, TrueColor: true})
		done <- viewerRun{summary, err}
	}()
	term.input <- []byte("\x1b_Gi=31;OK\x1b\\\x1b[?62;4c")

	waitFor(t, term.rendered, "the newer frame")
	close(target.release)
	deadline := time.After(viewerTestTimeout)
	for strings.Count(term.output(), "\x1b_Ga=T") < 2 {
		select {
		case run := <-done:
			t.Fatalf("Run stopped on the older capture's error: %v", run.err)
		case <-deadline:
			t.Fatal("the worker that returned the older error never drew its next frame")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if strings.Contains(term.output(), "Reconnecting") {
		t.Fatal("the older capture's error was shown over the newer frame")
	}
	term.input <- []byte("q")
	if run := waitFor(t, done, "the viewer to quit"); run.err != nil {
		t.Fatalf("Run error = %v, want a clean quit", run.err)
	}
}

func TestRunStopsAtOnceWhenTheScreenIsGone(t *testing.T) {
	term, target := newFakeTerminal(), newFakeTarget(t)
	ended := errors.New("session ended")
	target.captureErr, target.finalErr = ended, ended
	done := startViewer(t, term, target)

	run := waitFor(t, done, "the viewer to stop")
	if !errors.Is(run.err, ended) || errors.Is(run.err, ErrCaptureFailed) {
		t.Fatalf("Run error = %v, want the final capture error itself", run.err)
	}
	if !strings.HasSuffix(term.output(), leaveScreen) {
		t.Fatal("the screen modes were not restored")
	}
}

func TestRunQuitsOnCtrlCTypedWhileTheTerminalWasBeingProbed(t *testing.T) {
	term, target := newFakeTerminal(), newFakeTarget(t)
	done := startViewerWith(t, term, target, Options{}, "\x03")

	if run := waitFor(t, done, "the viewer to quit"); run.err != nil {
		t.Fatalf("Run error = %v, want a clean quit", run.err)
	}
}

func TestRunDrawsTheInitialFrameBeforeAnyCapture(t *testing.T) {
	term, target := newFakeTerminal(), newFakeTarget(t)
	target.captureErr = errors.New("slow worker")
	done := startViewerWith(t, term, target, Options{InitialFrame: target.frame}, "")

	waitFor(t, term.rendered, "the initial frame")
	term.input <- []byte("q")
	if run := waitFor(t, done, "the viewer to quit"); run.err != nil || run.summary.Frames == 0 {
		t.Fatalf("Run = %+v, %v; want the initial frame drawn and a clean quit", run.summary, run.err)
	}
}

func TestRunInsideTmuxLeavesTheKittyQueryOut(t *testing.T) {
	term, target := newFakeTerminal(), newFakeTarget(t)
	tmuxEnv := func(name string) string {
		if name == "TMUX" {
			return "/tmp/tmux-1000/default,1,0"
		}
		return ""
	}
	done := startViewerWith(t, term, target, Options{Getenv: tmuxEnv}, "")

	waitFor(t, term.rendered, "a frame")
	term.input <- []byte("q")
	waitFor(t, done, "the viewer to quit")
	if strings.Contains(term.output(), "a=q") {
		t.Fatal("the kitty graphics query was sent inside tmux")
	}
}

func TestRunFallsBackToBlocksWhenTheSixelAnswerCannotBeDrawn(t *testing.T) {
	term, target := newFakeTerminal(), newFakeTarget(t)
	done := make(chan viewerRun, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		summary, err := Run(ctx, term, target, Options{Renderer: RendererAuto, FPS: MaxFPS, TrueColor: true, SixelUnavailable: true})
		done <- viewerRun{summary, err}
	}()
	term.input <- []byte("\x1b[?62;4c")
	term.input <- []byte("q")

	if run := waitFor(t, done, "the viewer to quit"); run.summary.Renderer != RendererBlocks {
		t.Fatalf("renderer = %s, want blocks", run.summary.Renderer)
	}
}

func TestRunRejectsAnFPSOutsideItsBounds(t *testing.T) {
	_, err := Run(context.Background(), newFakeTerminal(), newFakeTarget(t), Options{FPS: MaxFPS + 1})
	if err == nil {
		t.Fatal("Run accepted an FPS above the maximum")
	}
}
