package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/termview"
	"github.com/revyl/cli/internal/ui"
)

const (
	deviceViewAnalyticsDomain   = "device_view"
	computerViewAnalyticsDomain = "computer_view"
	terminalViewControls        = `In the terminal: click to tap or click, drag to swipe or drag, use the scroll
wheel to scroll, press i to type into the focused field (Esc stops typing), and
press q or Ctrl+C to quit. The terminal is restored on exit.

Rendering uses the kitty graphics protocol where the terminal supports it
(kitty, Ghostty, WezTerm and other kitty-protocol terminals), iTerm2's inline
images in iTerm2, then sixel, then colored half-block characters. --renderer
picks one explicitly.`
)

var deviceViewCmd = &cobra.Command{
	Use:   "view",
	Short: "Open the session's live viewer, or draw the screen in this terminal with --terminal",
	Long: `Open the device session's live viewer in the browser, or with --terminal draw the
device screen inside this terminal pane and drive it with the mouse and keyboard.

` + terminalViewControls,
	Example: `  revyl device view
  revyl device view --terminal
  revyl device view --terminal -s 1 --fps 4
  revyl device view --terminal --renderer blocks`,
	Args: cobra.NoArgs,
	RunE: runDeviceView,
}

func init() {
	addTerminalViewFlags(deviceViewCmd)
	deviceViewCmd.Flags().Bool("json", false, "Output the viewer link as JSON (without --terminal)")
	registerSessionTargetFlags(deviceViewCmd)
	deviceCmd.AddCommand(deviceViewCmd)
}

func addTerminalViewFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("terminal", false, "Draw the live screen in this terminal pane, with click-to-tap")
	cmd.Flags().Int("fps", termview.DefaultFPS, fmt.Sprintf("Most frames per second to request (%d-%d); the screenshot round trip usually sets the real rate", termview.MinFPS, termview.MaxFPS))
	cmd.Flags().String("renderer", string(termview.RendererAuto), "Terminal image renderer: auto, kitty, iterm, sixel, or blocks")
	cmd.Flags().Int("max-cols", 0, "Widest the screen may be drawn, in terminal columns (0 fits the pane)")
	cmd.Flags().Int("max-rows", 0, "Tallest the screen may be drawn, in terminal rows (0 fits the pane)")
}

func runDeviceView(cmd *cobra.Command, args []string) error {
	mgr, err := getDeviceSessionMgr(cmd)
	if err != nil {
		return err
	}
	session, err := resolveSessionTarget(cmd, mgr)
	if err != nil {
		return err
	}
	terminal, _ := cmd.Flags().GetBool("terminal")
	if !terminal {
		return openDeviceViewer(cmd, session)
	}
	if session.Platform != "ios" && session.Platform != "android" {
		return fmt.Errorf("revyl device view --terminal supports iOS and Android sessions; this session is %s, so run 'revyl device view' to open its viewer in the browser", session.Platform)
	}
	options, err := terminalViewOptions(cmd)
	if err != nil {
		return err
	}
	target := &deviceViewTarget{mgr: mgr, session: session}
	target.width, target.height = deviceViewScreenSize(cmd.Context(), mgr, session)
	if err := requireDeviceViewInputSize(session.Platform, target.width, target.height); err != nil {
		return err
	}
	return runTerminalView(cmd, deviceViewAnalyticsDomain, session.SessionID, target, options)
}

func openDeviceViewer(cmd *cobra.Command, session *devicesession.DeviceSession) error {
	if session.ViewerURL == "" {
		return fmt.Errorf("this session reports no viewer link; run 'revyl device view --terminal' to draw its screen in this terminal")
	}
	opened := false
	if browserOpensUnasked() {
		opened = ui.OpenBrowser(session.ViewerURL) == nil
	}
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
		Domain:       deviceViewAnalyticsDomain,
		DomainStatus: "browser",
		Properties:   map[string]interface{}{"entity_id": session.SessionID},
	})
	message := "Viewer: " + session.ViewerURL
	if opened {
		message = "Opened the viewer in your browser: " + session.ViewerURL
	}
	jsonOrPrint(cmd, map[string]interface{}{"session_id": session.SessionID, "viewer_url": session.ViewerURL, "opened": opened}, message)
	return nil
}

func terminalViewOptions(cmd *cobra.Command) (termview.Options, error) {
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return termview.Options{}, errors.New("--terminal draws in this terminal and has no JSON output; drop --json")
	}
	rawRenderer, _ := cmd.Flags().GetString("renderer")
	renderer, err := termview.ParseRenderer(rawRenderer)
	if err != nil {
		return termview.Options{}, err
	}
	fps, _ := cmd.Flags().GetInt("fps")
	if fps < termview.MinFPS || fps > termview.MaxFPS {
		return termview.Options{}, fmt.Errorf("--fps must be between %d and %d", termview.MinFPS, termview.MaxFPS)
	}
	maxCols, _ := cmd.Flags().GetInt("max-cols")
	maxRows, _ := cmd.Flags().GetInt("max-rows")
	if maxCols < 0 || maxRows < 0 {
		return termview.Options{}, errors.New("--max-cols and --max-rows must be 0 or more")
	}
	return termview.Options{
		Renderer:         renderer,
		FPS:              fps,
		MaxCols:          maxCols,
		MaxRows:          maxRows,
		TrueColor:        os.Getenv("TERM_PROGRAM") != "Apple_Terminal",
		Getenv:           os.Getenv,
		SixelUnavailable: os.Getenv("TMUX") != "" && !tmuxClientDrawsSixel(cmd.Context()),
	}, nil
}

// tmuxClientDrawsSixel asks tmux whether the terminal attached to it draws
// sixel; tmux itself always claims sixel support when it was built with it.
func tmuxClientDrawsSixel(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "tmux", "display-message", "-p", "#{client_termfeatures}").Output()
	return err == nil && tmuxFeaturesIncludeSixel(string(output))
}

func tmuxFeaturesIncludeSixel(features string) bool {
	for _, feature := range strings.Split(strings.TrimSpace(features), ",") {
		if feature == "sixel" {
			return true
		}
	}
	return false
}

// runTerminalView draws target in this terminal until the person quits and
// records one bounded completion: the renderer used and whether any input
// reached the screen.
func runTerminalView(cmd *cobra.Command, domain, entityID string, target termview.Target, options termview.Options) error {
	if !termview.IsInteractive() {
		return fmt.Errorf("%w; run it in an interactive terminal, or use 'revyl device screenshot' or 'revyl computer screenshot' from scripts", termview.ErrNotTerminal)
	}
	firstFrame, err := target.Capture(cmd.Context())
	if err != nil {
		return fmt.Errorf("could not read the screen to start the terminal viewer: %w", err)
	}
	options.InitialFrame = firstFrame
	tty, err := termview.OpenTTY()
	if err != nil {
		if errors.Is(err, termview.ErrNotTerminal) {
			return fmt.Errorf("%w; run it in an interactive terminal, or use 'revyl device screenshot' or 'revyl computer screenshot' from scripts", err)
		}
		return fmt.Errorf("could not put the terminal in raw mode: %w", err)
	}
	defer func() { _ = tty.Close() }()
	ctx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stopSignals()
	summary, runErr := termview.Run(ctx, tty, target, options)
	if restoreErr := tty.Close(); restoreErr != nil && runErr == nil {
		runErr = fmt.Errorf("could not restore the terminal mode: %w", restoreErr)
	}
	completion := analytics.CommandCompletion{
		Domain:       domain,
		DomainStatus: terminalViewStatus(summary),
		Properties:   map[string]interface{}{},
	}
	if entityID != "" {
		completion.Properties["entity_id"] = entityID
	}
	analytics.SetCommandCompletion(cmd.Context(), completion)
	if runErr != nil {
		if ctx.Err() != nil && cmd.Context().Err() == nil {
			return fmt.Errorf("terminal viewer stopped by a signal: %w", context.Canceled)
		}
		if errors.Is(runErr, termview.ErrCaptureFailed) {
			return fmt.Errorf("%w; check the session with 'revyl device doctor' or the computer with 'revyl computer get'", runErr)
		}
		return fmt.Errorf("terminal viewer stopped: %w", runErr)
	}
	ui.PrintInfo("Closed the terminal viewer after %d frames and %d inputs (%s).", summary.Frames, summary.Inputs, summary.Renderer)
	return nil
}

// terminalViewStatus is the bounded analytics status of a terminal view:
// "terminal_<renderer>_<interacted|watched>".
func terminalViewStatus(summary termview.Summary) string {
	renderer := string(summary.Renderer)
	if renderer == "" || renderer == string(termview.RendererAuto) {
		renderer = "unknown"
	}
	engagement := "watched"
	if summary.Inputs > 0 {
		engagement = "interacted"
	}
	return fmt.Sprintf("terminal_%s_%s", renderer, engagement)
}

func deviceViewScreenSize(ctx context.Context, mgr *devicesession.DeviceSessionManager, session *devicesession.DeviceSession) (int, int) {
	if session.ScreenWidth > 0 && session.ScreenHeight > 0 {
		return session.ScreenWidth, session.ScreenHeight
	}
	body, err := mgr.WorkerRequestOnSession(ctx, session, "/health", nil)
	if err != nil {
		return 0, 0
	}
	var health struct {
		ScreenWidth  int `json:"screen_width"`
		ScreenHeight int `json:"screen_height"`
	}
	if json.Unmarshal(body, &health) != nil {
		return 0, 0
	}
	return health.ScreenWidth, health.ScreenHeight
}

// requireDeviceViewInputSize refuses an iOS session whose screen size in
// points is unknown: iOS input is in points, and screenshot pixels are two
// or three times larger, so clicks would land far from where they point.
// Android input is in screenshot pixels, so it needs no recorded size.
func requireDeviceViewInputSize(platform string, width, height int) error {
	if platform != "ios" || width > 0 && height > 0 {
		return nil
	}
	return errors.New("could not read this iOS session's screen size in points, which clicks need; check the session with 'revyl device doctor' and retry")
}

type deviceViewTarget struct {
	mgr           *devicesession.DeviceSessionManager
	session       *devicesession.DeviceSession
	width, height int
	lastTap       *[2]int
}

func (t *deviceViewTarget) Describe() string {
	parts := []string{}
	for _, part := range []string{t.session.DeviceModel, t.session.OsVersion} {
		if part = strings.TrimSpace(part); part != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		return t.session.Platform
	}
	return strings.Join(parts, " · ")
}

func (t *deviceViewTarget) Capture(ctx context.Context) ([]byte, error) {
	return t.mgr.ScreenshotOnSession(ctx, t.session)
}

// CaptureFailureIsFinal is true once the session has ended or the worker no
// longer knows it.
func (t *deviceViewTarget) CaptureFailureIsFinal(err error) bool {
	var workerErr *devicesession.WorkerHTTPError
	return analytics.FailureClassForError(err) == analytics.FailureClassSessionEnded ||
		errors.As(err, &workerErr) && workerErr.StatusCode == http.StatusNotFound
}

// InputSpace is the device screen in device units (iOS points, Android
// pixels), turned to match the frame after a rotation. Android keeps taking
// input in its unturned axes in landscape. A session that reports no size
// falls back to the frame's pixels, which are Android's units.
func (t *deviceViewTarget) InputSpace(frameWidthPx, frameHeightPx int) termview.InputSpace {
	return termview.OrientInputSpace(t.width, t.height, frameWidthPx, frameHeightPx, t.session.Platform == "android")
}

func (t *deviceViewTarget) action(ctx context.Context, name, path string, body interface{}) error {
	respBody, err := t.mgr.WorkerRequestOnSession(ctx, t.session, path, body)
	if err != nil {
		return err
	}
	return requireActionSuccess(buildActionResult(name, 0, 0, "", respBody))
}

func (t *deviceViewTarget) Tap(ctx context.Context, x, y int) error {
	if err := t.action(ctx, "tap", "/tap", map[string]interface{}{"x": x, "y": y}); err != nil {
		return err
	}
	t.lastTap = &[2]int{x, y}
	return nil
}

// Drag swipes from the press point in the drag's dominant direction; a swipe
// scrolls and pages reliably on both platforms, where a raw drag holds first.
func (t *deviceViewTarget) Drag(ctx context.Context, fromX, fromY, toX, toY int) error {
	return t.swipe(ctx, fromX, fromY, termview.DragDirection(fromX, fromY, toX, toY))
}

// Scroll swipes against the requested content direction: showing more
// content below means swiping up.
func (t *deviceViewTarget) Scroll(ctx context.Context, x, y int, direction string, _ int) error {
	swipe := map[string]string{"up": "down", "down": "up", "left": "right", "right": "left"}[direction]
	return t.swipe(ctx, x, y, swipe)
}

func (t *deviceViewTarget) swipe(ctx context.Context, x, y int, direction string) error {
	return t.action(ctx, "swipe", "/swipe", map[string]interface{}{"x": x, "y": y, "direction": direction, "duration_ms": 300})
}

// TypeText types into the focused field. A device that cannot find or check
// the focused field refuses with 409 before typing anything, so the text is
// then sent to the last tapped point, which the device taps to focus.
func (t *deviceViewTarget) TypeText(ctx context.Context, text string) error {
	err := t.action(ctx, "type", "/input", map[string]interface{}{"text": text, "clear_first": false})
	var workerErr *devicesession.WorkerHTTPError
	if err == nil || t.lastTap == nil || !errors.As(err, &workerErr) || workerErr.StatusCode != http.StatusConflict {
		return err
	}
	return t.action(ctx, "type", "/input", map[string]interface{}{"x": t.lastTap[0], "y": t.lastTap[1], "text": text, "clear_first": false})
}

func (t *deviceViewTarget) PressKey(ctx context.Context, key termview.Key) error {
	_, err := t.mgr.PressKeyOnSession(ctx, t.session, strings.ToUpper(string(key)))
	return err
}

func addComputerViewCommand(parent *cobra.Command) {
	command := &cobra.Command{
		Use:   "view C1 --terminal",
		Short: "Draw a computer's live screen in this terminal and drive it with the mouse",
		Long: `Draw a running computer's screen inside this terminal pane and drive it with the
mouse and keyboard. --terminal is required.

` + terminalViewControls,
		Example: "  revyl computer view C1 --terminal\n  revyl computer view build-mac --terminal --renderer sixel",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if terminal, _ := cmd.Flags().GetBool("terminal"); !terminal {
				return errors.New("revyl computer view draws the screen in this terminal; pass --terminal, for example 'revyl computer view C1 --terminal'")
			}
			options, err := terminalViewOptions(cmd)
			if err != nil {
				return err
			}
			id, err := resolveComputerID(cmd, &computerInvocation{}, args[0])
			if err != nil {
				return err
			}
			client, err := computerClient(cmd)
			if err != nil {
				return err
			}
			target := &computerViewTarget{client: client, id: id}
			return runTerminalView(cmd, computerViewAnalyticsDomain, id.String(), target, options)
		},
	}
	addTerminalViewFlags(command)
	parent.AddCommand(command)
}

// computerTypeChunkRunes keeps each type action under the computer API's
// 500-character and 1,500-byte limits.
const computerTypeChunkRunes = 300

type computerViewTarget struct {
	client *api.Client
	id     uuid.UUID
}

func (t *computerViewTarget) Describe() string {
	return "Computer " + t.id.String()[:8]
}

// CaptureFailureIsFinal is true when Revyl refuses the screenshot for a
// reason retrying cannot fix: the computer is gone, has stopped, or the key
// cannot read it.
func (t *computerViewTarget) CaptureFailureIsFinal(err error) bool {
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusGone:
		return true
	}
	return false
}

func (t *computerViewTarget) Capture(ctx context.Context) ([]byte, error) {
	screenshot, err := t.client.GetComputerScreenshot(ctx, t.id, nil, "cli")
	var refusal *api.APIError
	if errors.As(err, &refusal) && refusal.Code == "inaccessible" && refusal.Hint == "" {
		refusal.Hint = "Check the computer with 'revyl computer list'; it may have been deleted or belong to another organization."
	}
	if err != nil {
		return nil, err
	}
	return screenshot.DecodePNG()
}

// InputSpace is the frame itself: computer coordinates are screenshot
// pixels.
func (t *computerViewTarget) InputSpace(frameWidthPx, frameHeightPx int) termview.InputSpace {
	return termview.InputSpace{Width: frameWidthPx, Height: frameHeightPx}
}

func (t *computerViewTarget) act(ctx context.Context, action api.ComputerScreenAction) error {
	_, err := t.client.PerformComputerScreenAction(ctx, t.id, api.ComputerScreenActionRequest{Action: action, Via: "cli"})
	return err
}

func (t *computerViewTarget) Tap(ctx context.Context, x, y int) error {
	count := 1
	return t.act(ctx, api.ComputerScreenAction{Action: "click", X: &x, Y: &y, Button: "left", Count: &count})
}

func (t *computerViewTarget) Drag(ctx context.Context, fromX, fromY, toX, toY int) error {
	return t.act(ctx, api.ComputerScreenAction{Action: "drag", StartX: &fromX, StartY: &fromY, EndX: &toX, EndY: &toY})
}

func (t *computerViewTarget) Scroll(ctx context.Context, x, y int, direction string, steps int) error {
	amount := steps * 2
	if amount > 20 {
		amount = 20
	}
	return t.act(ctx, api.ComputerScreenAction{Action: "scroll", X: &x, Y: &y, Direction: direction, Amount: &amount})
}

func (t *computerViewTarget) TypeText(ctx context.Context, text string) error {
	for text != "" {
		chunk := text
		if utf8.RuneCountInString(chunk) > computerTypeChunkRunes {
			chunk = string([]rune(chunk)[:computerTypeChunkRunes])
		}
		if err := t.act(ctx, api.ComputerScreenAction{Action: "type", Text: chunk}); err != nil {
			return err
		}
		text = text[len(chunk):]
	}
	return nil
}

func (t *computerViewTarget) PressKey(ctx context.Context, key termview.Key) error {
	return t.act(ctx, api.ComputerScreenAction{Action: "key", Keys: string(key)})
}
