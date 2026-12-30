package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/revyl/cli/internal/agentstart"
	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/billingstatus"
	"github.com/revyl/cli/internal/buildselection"
	"github.com/revyl/cli/internal/config"
	startdevice "github.com/revyl/cli/internal/device"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/devicetargets"
	"github.com/revyl/cli/internal/diagnosticsmode"
	"github.com/revyl/cli/internal/launcharguments"
	"github.com/revyl/cli/internal/orgchoice"
	"github.com/revyl/cli/internal/runinspect"
	statusutil "github.com/revyl/cli/internal/status"
	"github.com/revyl/cli/internal/ui"
)

// getDeviceSessionMgr creates an authenticated DeviceSessionManager for CLI use.
//
// When the command targets a single session by durable ID, the manager skips
// the backend sync and local session cache entirely. That path does not need
// device-sessions.json, and skipping it keeps parallel CLI processes in one
// worktree from contending on the shared file. Inventory teardown (`--all`)
// still hydrates, because StopAllSessions only walks the in-memory map.
//
// Parameters:
//   - cmd: The running command, used for credentials, dev mode, and target.
//
// Returns:
//   - *devicesession.DeviceSessionManager: A manager ready to resolve the target.
//   - error: Authentication or project-context failure.
func getDeviceSessionMgr(cmd *cobra.Command) (*devicesession.DeviceSessionManager, error) {
	sessionMgr, err := newUnsyncedDeviceSessionMgr(cmd)
	if err != nil {
		return nil, err
	}

	// A single-session durable-ID target resolves straight from the backend, so
	// neither the sync nor the local cache is needed and both are skipped to
	// keep parallel batches from racing on device-sessions.json. `--all` still
	// hydrates: it is inventory teardown, not a single-session resolve.
	if !commandNeedsSessionInventory(cmd) {
		if target, targetErr := sessionTargetFromCommand(cmd); targetErr == nil && target.ByDurableID() {
			sessionMgr.DisablePersistence()
			return sessionMgr, nil
		}
	}

	if syncErr := sessionMgr.SyncSessions(cmd.Context()); syncErr != nil {
		var unconfirmed *orgchoice.MismatchError
		if api.IsOrganizationRefusal(syncErr) || errors.As(syncErr, &unconfirmed) {
			return nil, syncErr
		}
		ui.PrintDebug("session sync: %v", syncErr)
	}
	return sessionMgr, nil
}

// newUnsyncedDeviceSessionMgr creates an authenticated DeviceSessionManager
// for CLI use without syncing it with the backend; the caller syncs it with
// syncDeviceSessions before reading or changing session inventory.
func newUnsyncedDeviceSessionMgr(cmd *cobra.Command) (*devicesession.DeviceSessionManager, error) {
	client, err := newDeviceAPIClient(cmd)
	if err != nil {
		return nil, err
	}

	workDir, _ := os.Getwd()
	project, projectErr := config.ResolveDeviceConfigContext(workDir)
	if projectErr != nil {
		return nil, actionableLocalConfigError(projectErr)
	}

	devMode, _ := cmd.Flags().GetBool("dev")
	sessionMgr := devicesession.NewDeviceSessionManager(client, project.ProjectRoot)
	sessionMgr.SetDevMode(devMode)
	sessionMgr.SetErrorSurface(devicesession.ErrorSurfaceCLI)
	return sessionMgr, nil
}

func syncDeviceSessions(ctx context.Context, sessionMgr *devicesession.DeviceSessionManager) {
	if syncErr := sessionMgr.SyncSessions(ctx); syncErr != nil {
		ui.PrintDebug("session sync: %v", syncErr)
	}
}

func newDeviceAPIClient(cmd *cobra.Command) (*api.Client, error) {
	creds, err := auth.NewManager().GetCredentials()
	var noLogin *auth.NoLoginForOrganizationError
	if errors.As(err, &noLogin) {
		return nil, noLogin
	}
	if err != nil || creds == nil || creds.APIKey == "" {
		return nil, fmt.Errorf("%w: set REVYL_API_KEY or run '%s'", agentstart.ErrNotAuthenticated, agentLoginCommand())
	}
	devMode, _ := cmd.Flags().GetBool("dev")
	api.SetDefaultVersion(version)
	return api.NewClientWithDevMode(creds.APIKey, devMode), nil
}

// inferDeviceStartPlatform infers the platform of a start that names an app,
// build or artifact URL without --platform. A Web build named alone also sets
// --app-id to its app, which the Web start requires.
func inferDeviceStartPlatform(cmd *cobra.Command) (string, error) {
	appID, _ := cmd.Flags().GetString("app-id")
	appID = strings.TrimSpace(appID)
	if appID == "" {
		app, _ := cmd.Flags().GetString("app")
		appID = strings.TrimSpace(app)
	}
	buildVersionID, _ := cmd.Flags().GetString("build-version-id")
	buildVersionID = strings.TrimSpace(buildVersionID)
	appURL, _ := cmd.Flags().GetString("app-url")
	appURL = strings.TrimSpace(appURL)
	if appID == "" && buildVersionID == "" && appURL == "" {
		return "", nil
	}
	if err := checkDeviceStartArtifactSelectors(appID, buildVersionID, appURL); err != nil {
		return "", err
	}
	buildSelection, _ := cmd.Flags().GetString("build-selection")
	if _, err := resolveCommandAllBranchesSelection(cmd, buildSelection, "branch", "build-version-id"); err != nil {
		return "", err
	}
	client, err := newDeviceAPIClient(cmd)
	if err != nil {
		return "", err
	}
	platform, err := startdevice.InferPlatform(cmd.Context(), client, startdevice.StartArtifactOptions{
		AppID:          appID,
		BuildVersionID: buildVersionID,
		AppURL:         appURL,
	})
	if err != nil || platform == "" {
		return platform, err
	}
	if jsonOutput, _ := cmd.Flags().GetBool("json"); !jsonOutput {
		ui.PrintDim("Inferred platform: %s", platform)
	}
	if platform == "web" && appID == "" && buildVersionID != "" {
		detail, err := client.GetBuildVersionDetail(cmd.Context(), buildVersionID, false)
		if err != nil {
			return "", fmt.Errorf("failed to resolve the app of Web build %s: %w", buildVersionID, err)
		}
		if err := cmd.Flags().Set("app-id", detail.AppID); err != nil {
			return "", err
		}
	}
	return platform, nil
}

func computerSessionIDForStart(cmd *cobra.Command) string {
	computerID := strings.TrimSpace(os.Getenv("REVYL_COMPUTER_ID"))
	if cmd.Flags().Changed("computer") {
		computerID, _ = cmd.Flags().GetString("computer")
		computerID = strings.TrimSpace(computerID)
		if computerID == "none" {
			return ""
		}
	}
	return computerID
}

// resolveComputerFlagName replaces a persistent computer's name given to
// --computer with its current run's ID, which the hosting preflight and the
// start route both read.
func resolveComputerFlagName(cmd *cobra.Command) error {
	if !cmd.Flags().Changed("computer") {
		return nil
	}
	value := computerSessionIDForStart(cmd)
	if value == "" || looksLikeUUID(value) {
		return nil
	}
	if !api.ValidComputerName(value) {
		return fmt.Errorf("--computer takes a computer ID, a persistent computer's name, or none")
	}
	client, err := newDeviceAPIClient(cmd)
	if err != nil {
		return err
	}
	list, err := client.FindPersistentComputers(cmd.Context(), 1, 0, value, nil)
	if err != nil {
		return err
	}
	if len(list.Computers) == 0 {
		return fmt.Errorf("no persistent computer named %q is in this organization; list them with revyl computer list --persistent", value)
	}
	return cmd.Flags().Set("computer", list.Computers[0].RunSessionId.String())
}

// sessionConfigForComputer keeps the project's auth bypass and before_script
// for an iOS or Android session an explicit --computer places in a computer whose host
// delivers launch values to its apps. Any other session inside a computer,
// including the implicit REVYL_COMPUTER_ID default, launches with the app's
// defaults, so neither runs.
func sessionConfigForComputer(ctx context.Context, cmd *cobra.Command, client *api.Client, computerSessionID, platform string, session config.AuthoredSession) (config.AuthoredSession, error) {
	if computerSessionID == "" {
		return session, nil
	}
	explicit := cmd.Flags().Changed("computer")
	if session.AuthBypass == nil && session.BeforeScript == nil {
		if !explicit {
			ui.PrintInfo("Starting on computer %s because REVYL_COMPUTER_ID is set; --computer=none starts a separate device.", computerSessionID)
		}
		return session, nil
	}
	if !explicit {
		ui.PrintWarning("Starting on computer %s because REVYL_COMPUTER_ID is set, so the project's session.before_script and session.auth_bypass don't run; --computer=none starts a separate device that runs them", computerSessionID)
	}
	if explicit && (platform == "ios" || platform == "android") {
		id, err := uuid.Parse(computerSessionID)
		if err != nil {
			return session, fmt.Errorf("--computer must be a computer ID or none")
		}
		hosting, err := client.GetComputerHosting(ctx, id)
		if err != nil {
			return session, fmt.Errorf("read what computer %s can host: %w; check it with `revyl computer get %s`, or pass --computer=none for a standalone device", computerSessionID, err, computerSessionID)
		}
		if !slices.Contains(hosting.Platforms, api.ComputerHostingCapabilityPlatforms(platform)) {
			return session, fmt.Errorf("computer %s can't host %s devices right now; pass --computer=none for a standalone device", computerSessionID, platform)
		}
		if hosting.LaunchValues != nil && *hosting.LaunchValues {
			return session, nil
		}
		ui.PrintWarning("Computer %s can't deliver launch values to its apps yet, so the project's session.before_script and session.auth_bypass don't run; pass --computer=none to use them", computerSessionID)
	}
	session.AuthBypass = nil
	session.BeforeScript = nil
	return session, nil
}

// deviceStartOutput is the device start --json contract: the session plus the
// computer it runs inside, or null for a standalone device.
type deviceStartOutput struct {
	*devicesession.DeviceSession
	ComputerSessionID *string                    `json:"computer_session_id"`
	UsageNotice       *api.UsageNotice           `json:"billing_notice,omitempty"`
	QueueNotice       *billingstatus.QueueNotice `json:"queue_notice,omitempty"`
	SessionProfile    string                     `json:"session_profile,omitempty"`
}

func deviceStartOpensBrowser(cmd *cobra.Command, computerSessionID string) bool {
	if noOpen, _ := cmd.Flags().GetBool("no-open"); noOpen {
		return false
	}
	openBrowser, _ := cmd.Flags().GetBool("open")
	if cmd.Flags().Changed("open") {
		return openBrowser
	}
	return openBrowser && computerSessionID == "" && browserOpensUnasked()
}

// resolveTargetOrCoords checks whether --target was provided or --x/--y were
// explicitly set. Uses cobra's Changed() to distinguish "not provided" from 0.
func resolveTargetOrCoords(cmd *cobra.Command, mgr *devicesession.DeviceSessionManager, session *devicesession.DeviceSession) (int, int, string, error) {
	target, _ := cmd.Flags().GetString("target")
	xChanged := cmd.Flags().Changed("x")
	yChanged := cmd.Flags().Changed("y")

	if target != "" && (xChanged || yChanged) {
		return 0, 0, "", fmt.Errorf("provide --target OR --x/--y, not both")
	}
	if target == "" && !xChanged && !yChanged {
		return 0, 0, "", fmt.Errorf("provide --target (element description) or --x/--y (coordinates)")
	}
	if (xChanged && !yChanged) || (!xChanged && yChanged) {
		return 0, 0, "", fmt.Errorf("both --x and --y are required when using coordinates")
	}

	if target != "" {
		resolved, err := mgr.ResolveTargetOnSession(cmd.Context(), session, target)
		if err != nil {
			return 0, 0, "", err
		}
		jsonOutput, _ := cmd.Flags().GetBool("json")
		if !jsonOutput {
			ui.PrintInfo("Resolved '%s' -> (%d, %d)", target, resolved.X, resolved.Y)
		}
		return resolved.X, resolved.Y, resolved.ScreenToken, nil
	}

	x, _ := cmd.Flags().GetInt("x")
	y, _ := cmd.Flags().GetInt("y")
	unchecked, err := mgr.RequireCoordsOnScreen(cmd.Context(), session, x, y)
	if err != nil {
		return 0, 0, "", err
	}
	if unchecked {
		ui.PrintWarning("(%d, %d) was not checked against the screen: this session reports no screen size", x, y)
	}
	return x, y, "", nil
}

// deviceScreenCenter returns the center of the session's screen in device
// coordinates. The worker's current report wins over the size recorded at
// session start, which can be stale after a rotation.
func deviceScreenCenter(ctx context.Context, mgr *devicesession.DeviceSessionManager, session *devicesession.DeviceSession) (int, int, error) {
	width, height := session.ScreenWidth, session.ScreenHeight
	respBytes, err := mgr.WorkerRequestOnSession(ctx, session, "/health", nil)
	if err != nil && (width <= 0 || height <= 0) {
		return 0, 0, fmt.Errorf("could not read the screen size to start the swipe at the screen center: %w", err)
	}
	var health struct {
		ScreenWidth  int `json:"screen_width"`
		ScreenHeight int `json:"screen_height"`
	}
	if err == nil && json.Unmarshal(respBytes, &health) == nil && health.ScreenWidth > 0 && health.ScreenHeight > 0 {
		width, height = health.ScreenWidth, health.ScreenHeight
	}
	if width <= 0 || height <= 0 {
		return 0, 0, fmt.Errorf("device swipe could not start at the screen center because the device did not report its screen size; pass --x/--y, for example 'revyl device swipe up --x 200 --y 600'")
	}
	return width / 2, height / 2, nil
}

// jsonOrPrint outputs result as JSON if --json flag is set, otherwise prints the message.
type targetNotFoundJSON struct {
	Success   bool   `json:"success"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	ErrorCode string `json:"error_code"`
	Error     string `json:"error"`
	NextStep  string `json:"next_step"`
}

// writeTargetNotFoundJSON writes a grounded action's target_not_found failure
// to stdout when the command ran with --json, so agents parsing stdout get
// success:false and a stable code instead of an empty stdout.
func writeTargetNotFoundJSON(w io.Writer, cmd *cobra.Command, err error) {
	if cmd == nil || err == nil {
		return
	}
	if jsonOutput, _ := cmd.Flags().GetBool("json"); !jsonOutput {
		return
	}
	var notFound *devicesession.TargetNotFoundError
	if !errors.As(err, &notFound) {
		return
	}
	_ = writeIndentedJSON(w, targetNotFoundJSON{
		Action:    cmd.Name(),
		Target:    notFound.Target,
		ErrorCode: devicesession.TargetNotFoundCode,
		Error:     notFound.Error(),
		NextStep:  notFound.NextStep,
	})
}

func jsonOrPrint(cmd *cobra.Command, v interface{}, fallbackMsg string) {
	jsonOutput, _ := cmd.Flags().GetBool("json")
	if jsonOutput {
		data, _ := json.MarshalIndent(withAppliedDefaults(cmd, v), "", "  ")
		fmt.Println(string(data))
	} else {
		ui.PrintInfo("%s", fallbackMsg)
	}
}

var liveStepImageFields = map[string]struct{}{
	"grounding_crop_base64":    {},
	"image":                    {},
	"image_base64":             {},
	"post_action_image":        {},
	"post_action_image_base64": {},
	"post_action_tagged_image": {},
	"screenshot_base64":        {},
	"tagged_image":             {},
	"tagged_image_base64":      {},
}

func compactLiveStepResponseForOutput(response *devicesession.LiveStepResponse) *devicesession.LiveStepResponse {
	if response == nil || len(response.StepOutput) == 0 {
		return response
	}
	var stepOutput any
	if err := json.Unmarshal(response.StepOutput, &stepOutput); err != nil {
		return response
	}
	removeLiveStepImageFields(stepOutput)
	compacted, err := json.Marshal(stepOutput)
	if err != nil {
		return response
	}
	copy := *response
	copy.StepOutput = compacted
	return &copy
}

func removeLiveStepImageFields(value any) {
	switch typed := value.(type) {
	case map[string]any:
		for key, nested := range typed {
			if _, remove := liveStepImageFields[key]; remove {
				delete(typed, key)
				continue
			}
			removeLiveStepImageFields(nested)
		}
	case []any:
		for _, nested := range typed {
			removeLiveStepImageFields(nested)
		}
	}
}

const (
	deviceXUsage = "X coordinate in device units: iOS points, Android and Web pixels. Android points are always those of the upright screen, even while it is turned sideways"
	deviceYUsage = "Y coordinate in device units: iOS points, Android and Web pixels. Android points are always those of the upright screen, even while it is turned sideways"
)

const deviceStartPostLaunchCleanupTimeout = 15 * time.Second

type deviceStartSessionIdentity struct {
	Index         int    `json:"index"`
	SessionID     string `json:"session_id,omitempty"`
	WorkflowRunID string `json:"workflow_run_id"`
}

type deviceStartPostLaunchCleanup struct {
	Attempted bool   `json:"attempted"`
	Succeeded bool   `json:"succeeded"`
	Action    string `json:"action,omitempty"`
}

// deviceStartPostLaunchFailure is the stable --json error contract when the
// device became ready but the requested post-launch navigation failed.
type deviceStartPostLaunchFailure struct {
	OK      bool                         `json:"ok"`
	Code    string                       `json:"code"`
	Message string                       `json:"message"`
	Session deviceStartSessionIdentity   `json:"session"`
	Cleanup deviceStartPostLaunchCleanup `json:"cleanup"`
}

func handleDeviceStartPostLaunchFailure(
	cmd *cobra.Command,
	mgr *devicesession.DeviceSessionManager,
	session *devicesession.DeviceSession,
	postLaunchErr error,
) error {
	cleanupCtx, cleanupCancel := context.WithTimeout(
		context.Background(),
		deviceStartPostLaunchCleanupTimeout,
	)
	defer cleanupCancel()

	cleanupErr := mgr.StopSession(cleanupCtx, session.Index)
	stopAction := fmt.Sprintf(
		"%s device stop -s %d",
		deviceCommandPrefix(cmd),
		session.Index,
	)
	message := "post-launch navigation failed; device session was stopped"
	cleanup := deviceStartPostLaunchCleanup{
		Attempted: true,
		Succeeded: cleanupErr == nil,
	}
	if cleanupErr != nil {
		message = "post-launch navigation failed; automatic device session cleanup failed"
		cleanup.Action = stopAction
	}

	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		data, _ := json.MarshalIndent(deviceStartPostLaunchFailure{
			OK:      false,
			Code:    "post_launch_navigation_failed",
			Message: message,
			Session: deviceStartSessionIdentity{
				Index:         session.Index,
				SessionID:     session.SessionID,
				WorkflowRunID: session.WorkflowRunID,
			},
			Cleanup: cleanup,
		}, "", "  ")
		fmt.Println(string(data))
	}

	if cleanupErr == nil {
		return fmt.Errorf("%s: %w", message, postLaunchErr)
	}
	return fmt.Errorf(
		"%s for session_id=%q workflow_run_id=%q index=%d (%v); retry with %q: %w",
		message,
		session.SessionID,
		session.WorkflowRunID,
		session.Index,
		cleanupErr,
		stopAction,
		postLaunchErr,
	)
}

func validateLiveNetworkPlatform(platform string) error {
	normalized := strings.ToLower(strings.TrimSpace(platform))
	if normalized == "ios" || normalized == "android" || normalized == "web" {
		return nil
	}
	if normalized == "" {
		return fmt.Errorf("live network requests are supported only for iOS, Android, and Web sessions")
	}
	return fmt.Errorf(
		"live network requests are supported only for iOS, Android, and Web sessions (got %s)",
		platform,
	)
}

// ActionResult is the enriched JSON output for device action commands (tap,
// double-tap, long-press, type, swipe, etc.). It includes the resolved
// coordinates, the target description (when AI-grounded), and worker-reported
// success/latency so that downstream consumers like Trailblaze can render
// click overlays without additional round-trips.
type ActionResult struct {
	Action                    string      `json:"action"`
	X                         int         `json:"x"`
	Y                         int         `json:"y"`
	Target                    string      `json:"target,omitempty"`
	Success                   bool        `json:"success"`
	Error                     string      `json:"error,omitempty"`
	LatencyMs                 json.Number `json:"latency_ms,omitempty"`
	DurationMs                int         `json:"duration_ms,omitempty"`
	Text                      string      `json:"text,omitempty"`
	Direction                 string      `json:"direction,omitempty"`
	Scale                     float64     `json:"scale,omitempty"`
	EndX                      int         `json:"end_x,omitempty"`
	EndY                      int         `json:"end_y,omitempty"`
	GroundingBundleDurationMs json.Number `json:"grounding_bundle_duration_ms,omitempty"`
	InputDurationMs           json.Number `json:"input_duration_ms,omitempty"`
	SettleDurationMs          json.Number `json:"settle_duration_ms,omitempty"`
}

// workerActionResponseFull extends the base workerActionResponse (in dev.go)
// with the latency field returned by the worker's ActionResponse.
type workerActionResponseFull struct {
	Success   *bool       `json:"success"`
	LatencyMs json.Number `json:"latency_ms"`
	X         *int        `json:"x"`
	Y         *int        `json:"y"`
	Target    string      `json:"target,omitempty"`
	Error     string      `json:"error,omitempty"`
}

// buildActionResult creates an ActionResult by merging locally-known fields
// (coordinates, target, action name) with the worker's response body.
// If the worker body cannot be parsed, success defaults to true (the request
// did not error) to preserve the existing coordinate-action contract.
func buildActionResult(action string, x, y int, target string, workerBody []byte) ActionResult {
	result := ActionResult{
		Action:  action,
		X:       x,
		Y:       y,
		Target:  target,
		Success: true,
	}
	var wr workerActionResponseFull
	if err := json.Unmarshal(workerBody, &wr); err == nil {
		if wr.Success != nil {
			result.Success = *wr.Success
		}
		result.LatencyMs = wr.LatencyMs
		if wr.X != nil {
			result.X = *wr.X
		}
		if wr.Y != nil {
			result.Y = *wr.Y
		}
		if wr.Target != "" {
			result.Target = wr.Target
		}
		result.Error = wr.Error
	}
	timing := api.ParseWorkerActionTiming(workerBody)
	result.GroundingBundleDurationMs = timing.GroundingBundleDurationMs
	result.InputDurationMs = timing.InputDurationMs
	result.SettleDurationMs = timing.SettleDurationMs
	return result
}

func requireActionSuccess(result ActionResult) error {
	if result.Success {
		return nil
	}
	actionName := strings.ReplaceAll(result.Action, "_", "-")
	if result.Error != "" {
		return fmt.Errorf("device %s failed: %s", actionName, result.Error)
	}
	return fmt.Errorf("device %s failed", actionName)
}

// requestDeviceAction fails when the device reports success: false, which the
// worker answers with HTTP 200.
func requestDeviceAction(ctx context.Context, mgr *devicesession.DeviceSessionManager, session *devicesession.DeviceSession, action, path string, body any) error {
	response, err := mgr.WorkerRequestOnSession(ctx, session, path, body)
	if err != nil {
		return err
	}
	failure := requireActionSuccess(buildActionResult(action, 0, 0, "", response))
	return analytics.WithSafeDiagnostic(failure, "device "+strings.ReplaceAll(action, "_", "-")+" failed")
}

func buildGroundedTapActionResult(x, y int, target string, workerBody []byte) (ActionResult, error) {
	result := buildActionResult("tap", x, y, "", workerBody)
	result.X = x
	result.Y = y
	result.Target = target

	var workerResponse workerActionResponseFull
	if err := json.Unmarshal(workerBody, &workerResponse); err != nil {
		result.Success = false
		result.Error = "tap returned an invalid worker response"
		return result, fmt.Errorf("%s", result.Error)
	}
	if workerResponse.Success == nil {
		result.Success = false
		result.Error = "tap response did not confirm success"
		return result, fmt.Errorf("%s", result.Error)
	}
	if *workerResponse.Success {
		return result, nil
	}
	if result.Error != "" {
		return result, fmt.Errorf("%s", result.Error)
	}
	result.Error = "tap failed"
	return result, fmt.Errorf("%s", result.Error)
}

type liveStepOutputSummary struct {
	Status           string                `json:"status"`
	StatusReason     string                `json:"status_reason"`
	ValidationResult *bool                 `json:"validation_result,omitempty"`
	VariableName     string                `json:"variable_name,omitempty"`
	VariableValue    *string               `json:"variable_value,omitempty"`
	Variables        map[string]string     `json:"variables,omitempty"`
	ExtractedData    *extractedDataSummary `json:"extracted_data,omitempty"`
	Metadata         map[string]any        `json:"metadata,omitempty"`
}

type extractedDataSummary struct {
	Information *string `json:"information,omitempty"`
}

func formatLiveStepFallback(stepLabel string, request devicesession.LiveStepRequest, response *devicesession.LiveStepResponse) string {
	if response == nil {
		return fmt.Sprintf("%s step completed", stepLabel)
	}

	summary := liveStepOutputSummary{}
	if len(response.StepOutput) > 0 {
		_ = json.Unmarshal(response.StepOutput, &summary)
	}

	status := strings.TrimSpace(summary.Status)
	if status == "" {
		if response.Success {
			status = "success"
		} else {
			status = "failed"
		}
	}

	if devicesession.EvaluateLiveStepOutcome(response, request.StepType) != nil {
		status = "failed"
	}
	if summary.ValidationResult != nil {
		status = fmt.Sprintf("%s (validation=%t)", status, *summary.ValidationResult)
	}
	if strings.TrimSpace(summary.StatusReason) != "" && !response.Success {
		return fmt.Sprintf("%s step %s: %s", stepLabel, status, summary.StatusReason)
	}
	if stepLabel == "Local var" {
		return formatLocalVarFallback(stepLabel, request, summary, status)
	}
	if stepLabel == "Extract" {
		return formatExtractFallback(stepLabel, request, summary, status)
	}
	if stepLabel == "Code execution" {
		return formatCodeExecutionFallback(stepLabel, request, summary, status)
	}
	return fmt.Sprintf("%s step %s", stepLabel, status)
}

func formatLocalVarFallback(stepLabel string, request devicesession.LiveStepRequest, summary liveStepOutputSummary, status string) string {
	operation, _ := request.Metadata["operation"].(string)
	switch strings.TrimSpace(strings.ToLower(operation)) {
	case "list":
		if len(summary.Variables) == 0 {
			return "No local vars set"
		}
		names := make([]string, 0, len(summary.Variables))
		for name := range summary.Variables {
			names = append(names, name)
		}
		sort.Strings(names)
		lines := make([]string, 0, len(names)+1)
		lines = append(lines, "Local vars:")
		for _, name := range names {
			lines = append(lines, fmt.Sprintf("%s=%s", name, summary.Variables[name]))
		}
		return strings.Join(lines, "\n")
	case "get", "set":
		if summary.VariableName != "" && summary.VariableValue != nil {
			return fmt.Sprintf("%s=%s", summary.VariableName, *summary.VariableValue)
		}
	case "delete":
		if summary.VariableName != "" && summary.VariableValue != nil {
			return fmt.Sprintf("Deleted %s (was %s)", summary.VariableName, *summary.VariableValue)
		}
		if summary.VariableName != "" {
			return fmt.Sprintf("Deleted %s", summary.VariableName)
		}
	}
	return fmt.Sprintf("%s step %s", stepLabel, status)
}

func formatExtractFallback(stepLabel string, request devicesession.LiveStepRequest, summary liveStepOutputSummary, status string) string {
	if summary.ExtractedData != nil && summary.ExtractedData.Information != nil {
		value := *summary.ExtractedData.Information
		if variableName, _ := request.Metadata["variable_name"].(string); strings.TrimSpace(variableName) != "" {
			return fmt.Sprintf("%s=%s", strings.TrimSpace(variableName), value)
		}
		return value
	}
	return fmt.Sprintf("%s step %s", stepLabel, status)
}

func formatCodeExecutionFallback(stepLabel string, request devicesession.LiveStepRequest, summary liveStepOutputSummary, status string) string {
	stdoutValue, _ := summary.Metadata["stdout"].(string)
	if strings.TrimSpace(stdoutValue) != "" {
		if variableName, _ := request.Metadata["variable_name"].(string); strings.TrimSpace(variableName) != "" {
			return fmt.Sprintf("%s=%s", strings.TrimSpace(variableName), stdoutValue)
		}
		return stdoutValue
	}
	return fmt.Sprintf("%s step %s", stepLabel, status)
}

func formatDeviceInfoFallback(session *devicesession.DeviceSession) string {
	if session == nil {
		return "No active device session."
	}

	lines := []string{
		fmt.Sprintf("Session %s", sessionDisplayLabel(session)),
		fmt.Sprintf("Platform: %s", session.Platform),
		fmt.Sprintf("Viewer: %s", session.ViewerURL),
	}
	if session.ScreenWidth > 0 && session.ScreenHeight > 0 {
		lines = append(lines, fmt.Sprintf("Screen: %dx%d", session.ScreenWidth, session.ScreenHeight))
	}
	if session.WhepURL != nil && strings.TrimSpace(*session.WhepURL) != "" {
		lines = append(lines, fmt.Sprintf("WHEP: %s", strings.TrimSpace(*session.WhepURL)))
	}
	lines = append(lines, fmt.Sprintf("Uptime: %.0fs", time.Since(session.StartedAt).Seconds()))
	return strings.Join(lines, "\n")
}

func executeLiveStepCommand(cmd *cobra.Command, request devicesession.LiveStepRequest, stepLabel string) error {
	mgr, err := getDeviceSessionMgr(cmd)
	if err != nil {
		return err
	}
	session, err := resolveSessionTarget(cmd, mgr)
	if err != nil {
		return err
	}

	// Two-tap ^C: first interrupt cancels the step (the manager's
	// pollStepUntilDone catches ctx.Done() and POSTs /step_cancel/{id}
	// before returning); second interrupt force-exits. Reuses the same
	// helper as `revyl run` so the UX is consistent.
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigChan)

	nounLower := strings.ToLower(stepLabel)
	interruptState := newRunInterruptState()
	stopInterruptHandler := startRunInterruptHandler(ctx, cancel, sigChan, interruptState, runInterruptOptions{
		nounLower: nounLower,
		nounTitle: stepLabel,
		// requestCancel intentionally nil: the cancel POST is fired from
		// inside pollStepUntilDone, which has the step_id naturally. We
		// don't need to surface the step_id up to this layer.
	})
	defer stopInterruptHandler()

	stopHeartbeat := startLiveStepHeartbeatForCommand(cmd, request, stepLabel)
	response, err := mgr.ExecuteLiveStepOnSession(ctx, session, request)
	stopHeartbeat()

	if interruptState.Cancelled() {
		ui.Println()
		ui.PrintWarning("%s cancelled by user", stepLabel)
		return fmt.Errorf("%s cancelled", nounLower)
	}
	if err != nil {
		return err
	}
	if status := liveStepEngineStatus(response); status != "" {
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
			Domain:       "device_live_step",
			DomainStatus: status,
		})
	}
	outcomeErr := devicesession.EvaluateLiveStepOutcome(response, request.StepType)
	if outcomeErr != nil && response != nil {
		response.Success = false
	}
	jsonOrPrint(cmd, compactLiveStepResponseForOutput(response), formatLiveStepFallback(stepLabel, request, response))
	return outcomeErr
}

// startLiveStepHeartbeatForCommand reports progress only for instruction steps,
// the one live step type that routinely runs for minutes, and not under --quiet.
func startLiveStepHeartbeatForCommand(cmd *cobra.Command, request devicesession.LiveStepRequest, stepLabel string) (stop func()) {
	if quiet, _ := cmd.Flags().GetBool("quiet"); quiet || request.StepType != "instruction" {
		return func() {}
	}
	return startLiveStepHeartbeat(stepLabel)
}

// liveStepEngineStatus names who answered a step of a session started with
// --inference local: "local", "hosted" when the computer's model was not asked,
// or "hosted_after_local_<outcome>" when it was asked and the hosted model
// answered instead. It is empty for any other session.
func liveStepEngineStatus(response *devicesession.LiveStepResponse) string {
	if response == nil {
		return ""
	}
	var output struct {
		Engine       string `json:"engine"`
		LocalOutcome string `json:"local_outcome"`
	}
	if json.Unmarshal(response.StepOutput, &output) != nil {
		return ""
	}
	switch {
	case output.Engine == "local":
		return "local"
	case output.Engine != "hosted":
		return ""
	case slices.Contains([]string{"passed", "failed", "uncertain", "unavailable"}, output.LocalOutcome):
		return "hosted_after_local_" + output.LocalOutcome
	default:
		return "hosted"
	}
}

func buildCodeExecutionLiveStepRequest(scriptID, variableName string) devicesession.LiveStepRequest {
	request := devicesession.LiveStepRequest{
		StepType:        "code_execution",
		StepDescription: strings.TrimSpace(scriptID),
	}
	if strings.TrimSpace(variableName) != "" {
		request.Metadata = map[string]any{
			"variable_name": strings.TrimSpace(variableName),
		}
	}
	return request
}

func buildLocalVarLiveStepRequest(operation, variableName, variableValue string) devicesession.LiveStepRequest {
	request := devicesession.LiveStepRequest{
		StepType:        "local_var",
		StepDescription: fmt.Sprintf("local-var %s", strings.TrimSpace(operation)),
		Metadata: map[string]any{
			"operation": strings.TrimSpace(operation),
		},
	}
	if strings.TrimSpace(variableName) != "" {
		request.Metadata["variable_name"] = strings.TrimSpace(variableName)
	}
	if strings.TrimSpace(operation) == "set" {
		request.Metadata["variable_value"] = variableValue
	}
	return request
}

func normalizeDeviceStartPlatform(raw string) (string, error) {
	platform := strings.ToLower(strings.TrimSpace(raw))
	if platform == "" {
		return "ios", nil
	}
	if platform != "ios" && platform != "android" {
		return "", fmt.Errorf("platform must be 'ios' or 'android'")
	}
	return platform, nil
}

// normalizeOptionalDeviceFlagValue trims a CLI flag value and preserves empties.
func normalizeOptionalDeviceFlagValue(raw string) string {
	return strings.TrimSpace(raw)
}

// normalizeDeviceStartArtifactFlags trims device-start artifact selectors and
// ensures callers choose exactly zero or one of them.
func normalizeDeviceStartArtifactFlags(appID, buildVersionID, appURL string) (string, string, string, error) {
	normalizedAppID := normalizeOptionalDeviceFlagValue(appID)
	normalizedBuildVersionID := normalizeOptionalDeviceFlagValue(buildVersionID)
	normalizedAppURL := normalizeOptionalDeviceFlagValue(appURL)

	provided := 0
	for _, candidate := range []string{normalizedAppID, normalizedBuildVersionID, normalizedAppURL} {
		if candidate != "" {
			provided++
		}
	}
	if provided > 1 {
		return "", "", "", fmt.Errorf("provide only one of --app-id, --build-version-id, or --app-url")
	}
	return normalizedAppID, normalizedBuildVersionID, normalizedAppURL, nil
}

// checkDeviceStartArtifactSelectors rejects artifact selectors that can never
// name the same artifact. --app-url installs the file at that URL, so it
// conflicts with any stored-build selector. --app-id with --build-version-id
// may agree and is checked against the backend by confirmBuildVersionApp.
func checkDeviceStartArtifactSelectors(appID, buildVersionID, appURL string) error {
	if appURL == "" || (appID == "" && buildVersionID == "") {
		return nil
	}
	other, installs := "--app-id", "that app's selected branch build"
	if buildVersionID != "" {
		other, installs = "--build-version-id", "that stored build"
	}
	return fmt.Errorf(
		"--app-url and %s conflict: --app-url installs the file at that URL, while %s installs %s. Pass one of them, for example 'revyl device start %s <value>'",
		other, other, installs, other,
	)
}

// confirmBuildVersionApp accepts --app-id together with --build-version-id
// when the build version belongs to that app, and names the conflict when it
// belongs to another app.
func confirmBuildVersionApp(ctx context.Context, client startdevice.BuildVersionGetter, appID, buildVersionID string) error {
	detail, err := client.GetBuildVersionDownloadURL(ctx, buildVersionID)
	if err != nil {
		return fmt.Errorf("could not check that --build-version-id %s belongs to --app-id %s: %w", buildVersionID, appID, err)
	}
	owner := ""
	if detail != nil {
		owner = strings.TrimSpace(detail.AppID)
	}
	if owner == "" {
		return fmt.Errorf("could not check that --build-version-id %s belongs to --app-id %s: Revyl did not report its app. Pass only --build-version-id to start that build", buildVersionID, appID)
	}
	if !strings.EqualFold(owner, appID) {
		return fmt.Errorf(
			"--build-version-id %s belongs to app %s, not --app-id %s. Pass only --build-version-id to start that build, or only --app-id to start the default build of %s",
			buildVersionID, owner, appID, appID,
		)
	}
	return nil
}

// normalizeRequiredDeviceURLFlag trims a required URL flag and returns a
// user-facing error when the resulting value is empty.
func normalizeRequiredDeviceURLFlag(rawValue, flagName, usage string) (string, error) {
	value := normalizeOptionalDeviceFlagValue(rawValue)
	if value != "" {
		return value, nil
	}
	if usage == "" {
		return "", fmt.Errorf("%s is required", flagName)
	}
	return "", fmt.Errorf("%s is required (%s)", flagName, usage)
}

// deviceCommandPrefix returns the public CLI prefix used in device command hints.
//
// Parameters:
//   - _: Command context; backend-selection flags intentionally do not affect hints
//
// Returns:
//   - string: Public Revyl command prefix
func deviceCommandPrefix(_ *cobra.Command) string {
	return "revyl"
}

// humanizeDeviceSessionResolveError rewrites a session-resolution failure into
// CLI guidance that names the next useful action.
//
// Parameters:
//   - cmd: The running command, used to derive the public command prefix.
//   - err: The underlying resolution failure, which may be nil.
//
// Returns:
//   - error: A user-facing error, or nil when err was nil.
func humanizeDeviceSessionResolveError(cmd *cobra.Command, err error) error {
	if err == nil {
		return nil
	}

	msg := strings.TrimSpace(err.Error())
	cmdPrefix := deviceCommandPrefix(cmd)
	listAction := fmt.Sprintf("run '%s device list --json' to see active sessions and their IDs", cmdPrefix)

	// Durable-ID resolution failures. Each names why the ID is unusable so the
	// caller can tell "wrong ID" apart from "right ID, wrong time". Local index
	// lookups already carry CLI guidance from the CLI-surface session manager.
	switch {
	case strings.Contains(msg, "session not found or not accessible"):
		return fmt.Errorf("%s. The session ID may be wrong or owned by another organization; %s", msg, listAction)
	case strings.Contains(msg, "is in terminal state"):
		return fmt.Errorf("%w. Start a new session with '%s device start', or read results with '%s device report --session-id <id>'",
			err, cmdPrefix, cmdPrefix)
	case strings.Contains(msg, "has no workflow run ID"):
		return fmt.Errorf("%s. Wait for the device to finish provisioning, then retry; %s", msg, listAction)
	}
	return err
}

// isNoActiveDeviceSessionError reports whether a resolve failure is the genuine
// empty-session case, as opposed to a targeted ID or index that could not be
// used.
//
// Parameters:
//   - err: The resolution failure, which may already be humanized.
//
// Returns:
//   - bool: True only when the message is the empty-session diagnostic.
func isNoActiveDeviceSessionError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "no active device sessions")
}

var deviceCmd = &cobra.Command{
	Use:   "device",
	Short: "Cloud device sessions and actions (start, tap, type, screenshot, etc.)",
	Long: `Provision cloud-hosted Android and iOS devices and Web (browser) sessions, and interact with them directly.

Device sessions are the foundation for all device interaction. Use 'revyl dev'
to layer a local development loop (hot reload, rebuild, tunnel) on top of a
device session.

Examples:
  revyl device start --platform android --open
  revyl device start --platform web --app-id <id> --url <public-https-address>
  revyl device tap --target "Sign In"
  revyl device screenshot --out screen.png
  revyl device instruction "log in with test@example.com and verify the dashboard loads"`,
}

const startFontSizeFlagUsage = "Initial text size: on an iOS simulator a content size code (xs, s, m, l, xl, xxl, xxxl, ax-m to ax-xxxl; l is the default, and no code is exactly 200%: ax-l puts body text at about 194% of the default and ax-xl at about 235%), on an Android emulator a scale from 0.5 to 2.0 (1.0 is the default, 2.0 is exactly 200% and the largest). For a 200% text-size check, use 2.0 on Android; on iOS ax-xl is the first code at or above 200% for body text, and ax-l is just under"

// parseStartOrientation checks an --orientation a device starts in; empty
// stays empty.
func parseStartOrientation(value string) (string, error) {
	orientation := strings.TrimSpace(strings.ToLower(value))
	if orientation != "" && orientation != "portrait" && orientation != "landscape" {
		return "", fmt.Errorf("invalid --orientation value %q: must be 'portrait' or 'landscape'", orientation)
	}
	return orientation, nil
}

var deviceStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Start a device session",
	Long: `Start a device session. Select an app with --app-id or an exact build
with --build-version-id; otherwise use the project's configured app.

--file uploads a build file from this machine first, such as an APK you just
built, and starts the device with that build. It goes to --app, else to the
project's app, and sets the platform.

Inside a computer, REVYL_COMPUTER_ID supplies --computer. Use --computer=none
for a standalone device, or unset REVYL_COMPUTER_ID to disable computer defaults.
A session inside a computer adds no compute charge or device slot and ends
when the computer stops; a standalone device is billed and counted on its own.
Explicit --app-id and --build-version-id override the configured app selection.

For iOS sessions inside a computer, --device-model (and optionally --os-version)
selects a model such as iPhone Air; the start is refused when the computer's
image does not support it.

` + runtimeBuildSelectionHelp + `

Web sessions (--platform web) without --build-version-id or --url open the
newest Web build on --branch, or on the app's default branch. They don't read
your Git branch or a branch's pin. Managed Web bundles keep running standalone
when REVYL_COMPUTER_ID is set; only URL builds use that default computer.
--url refuses localhost; inside a computer, start on a public page and run
revyl device navigate http://localhost:PORT to reach a server on the computer.
Chrome web sessions take --appearance, --reduce-motion and --zoom (100 to 400
percent); Safari refuses them. --zoom is browser zoom: the page lays out at the
viewport divided by the zoom and must stay at least 320 CSS pixels wide.
--viewport 320 starts at the WCAG reflow width with the default height.`,
	Example: `  revyl device start --platform ios
  revyl device start --file app/build/outputs/apk/debug/app-debug.apk --app "My App"
  revyl device start --platform android --branch staging
  revyl device start --platform ios --all-branches
  revyl device start --platform android --app-url https://example.com/app.apk
  revyl device start --platform ios --json
  revyl device start --platform ios --font-size ax-xxxl --appearance dark
  revyl device start --platform android --font-size 2.0 --appearance dark
  revyl device start --platform android --bold-text --reduce-motion --display-size largest --increase-contrast
  revyl device start --platform web --url https://example.com --appearance dark --reduce-motion --zoom 400
  revyl device start --platform web --url https://example.com --viewport 320 --appearance dark
  revyl device start --platform ios --open=false`,
	RunE: func(cmd *cobra.Command, args []string) error {
		recordSetupRef(cmd)
		if err := resolveComputerFlagName(cmd); err != nil {
			return err
		}
		platform, _ := cmd.Flags().GetString("platform")
		initialFontSize, _ := cmd.Flags().GetString("font-size")
		if strings.TrimSpace(initialFontSize) != "" {
			parsed, err := api.ParseDeviceFontSize(initialFontSize, platform)
			if err != nil {
				return err
			}
			initialFontSize = parsed
		}
		initialAppearance, _ := cmd.Flags().GetString("appearance")
		if strings.TrimSpace(initialAppearance) != "" {
			parsed, err := api.ParseDeviceAppearance(initialAppearance)
			if err != nil {
				return err
			}
			initialAppearance = parsed
		}
		initialBoldText := changedBoolFlag(cmd, "bold-text")
		initialReduceMotion := changedBoolFlag(cmd, "reduce-motion")
		initialIncreaseContrast := changedBoolFlag(cmd, "increase-contrast")
		initialDisplaySize, _ := cmd.Flags().GetString("display-size")
		if strings.TrimSpace(initialDisplaySize) != "" {
			parsed, err := api.ParseDeviceDisplaySize(initialDisplaySize)
			if err != nil {
				return err
			}
			initialDisplaySize = parsed
		}
		if err := api.CheckDeviceAccessibilitySettingsPlatform(platform, initialBoldText != nil, initialReduceMotion != nil, initialDisplaySize); err != nil {
			return err
		}
		if appName, _ := cmd.Flags().GetString("app"); strings.TrimSpace(appName) != "" && !looksLikeUUID(strings.TrimSpace(appName)) {
			if explicitAppID, _ := cmd.Flags().GetString("app-id"); strings.TrimSpace(explicitAppID) == "" {
				client, err := newDeviceAPIClient(cmd)
				if err != nil {
					return err
				}
				appID, _, err := resolveAppNameOrID(cmd, client, strings.TrimSpace(appName))
				if err != nil {
					return err
				}
				if err := cmd.Flags().Set("app", appID); err != nil {
					return err
				}
			}
		}
		localBuild, localBuildPlatform, err := deviceLocalBuild(cmd)
		if err != nil {
			return err
		}
		if localBuild != "" && cmd.Flags().Changed("platform") && !strings.EqualFold(strings.TrimSpace(platform), localBuildPlatform) {
			return usageErrorf("--file %s is an %s build, so it can't start with --platform %s", localBuild, localBuildPlatform, platform)
		}
		if localBuild != "" {
			platform = localBuildPlatform
		} else if !cmd.Flags().Changed("platform") {
			inferred, err := inferDeviceStartPlatform(cmd)
			if err != nil {
				return err
			}
			if inferred != "" {
				platform = inferred
			}
		}
		if strings.EqualFold(strings.TrimSpace(platform), "web") {
			return runWebDeviceStart(cmd)
		}
		for _, name := range []string{"url", "commit", "viewport", "browser", "cookies-file", "zoom"} {
			if cmd.Flags().Changed(name) {
				return fmt.Errorf("--%s is only available on platform web; pass --platform web", name)
			}
		}
		app, _ := cmd.Flags().GetString("app")
		if cmd.Flags().Changed("app") {
			appID, _ := cmd.Flags().GetString("app-id")
			if appID != "" && appID != app {
				return fmt.Errorf("--app and --app-id must name the same app")
			}
			if err := cmd.Flags().Set("app-id", app); err != nil {
				return err
			}
		}
		computerSessionID := computerSessionIDForStart(cmd)
		if deviceName, _ := cmd.Flags().GetString("device-name"); strings.TrimSpace(initialFontSize) != "" && deviceName == "" && computerSessionID == "" {
			if startPlatform, err := normalizeDeviceStartPlatform(platform); err == nil {
				if _, err := api.ParseDeviceFontSize(initialFontSize, startPlatform); err != nil {
					return err
				}
			}
		}
		if deviceName, _ := cmd.Flags().GetString("device-name"); deviceName == "" && computerSessionID == "" {
			if startPlatform, err := normalizeDeviceStartPlatform(platform); err == nil {
				if err := api.CheckDeviceAccessibilitySettingsPlatform(startPlatform, initialBoldText != nil, initialReduceMotion != nil, initialDisplaySize); err != nil {
					return err
				}
			}
		}
		inference, _ := cmd.Flags().GetString("inference")
		inference = strings.TrimSpace(inference)
		timeout, _ := cmd.Flags().GetInt("timeout")
		openBrowser := deviceStartOpensBrowser(cmd, computerSessionID)
		appID, _ := cmd.Flags().GetString("app-id")
		buildVersionID, _ := cmd.Flags().GetString("build-version-id")
		branchName, _ := cmd.Flags().GetString("branch")
		buildSelection, _ := cmd.Flags().GetString("build-selection")
		buildSelection, selectionErr := resolveCommandAllBranchesSelection(cmd, buildSelection, "branch", "build-version-id")
		if selectionErr != nil {
			return selectionErr
		}
		appURL, _ := cmd.Flags().GetString("app-url")
		appLink, _ := cmd.Flags().GetString("app-link")
		launchVars := getExactStringArrayFlag(cmd, "launch-var")
		launchArgSets := getExactStringArrayFlag(cmd, "launch-arg-set")
		launchArguments := getExactStringArrayFlag(cmd, "launch-arg")
		if err := launcharguments.Validate(launchArguments); err != nil {
			return err
		}
		disableInheritedLaunchVars, _ := cmd.Flags().GetBool("no-inherited-launch-vars")
		launchEnv := getExactStringArrayFlag(cmd, "launch-env")
		launchEnvVars, secretLaunchEnvKeys, err := parseLaunchEnvWithSecrets(launchEnv)
		if err != nil {
			return err
		}
		initialLocale, _ := cmd.Flags().GetString("locale")
		initialLocale = strings.TrimSpace(initialLocale)
		initialOrientation, _ := cmd.Flags().GetString("orientation")
		if initialOrientation, err = parseStartOrientation(initialOrientation); err != nil {
			return err
		}
		initialFoldState, _ := cmd.Flags().GetString("fold-state")
		fastDiagnostics, _ := cmd.Flags().GetBool(diagnosticsmode.FastFlagName)
		jsonOutput, _ := cmd.Flags().GetBool("json")
		appID = normalizeOptionalDeviceFlagValue(appID)
		buildVersionID = normalizeOptionalDeviceFlagValue(buildVersionID)
		appURL = normalizeOptionalDeviceFlagValue(appURL)
		if err := checkDeviceStartArtifactSelectors(appID, buildVersionID, appURL); err != nil {
			return err
		}
		appLink = normalizeOptionalDeviceFlagValue(appLink)
		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("failed to get current directory: %w", err)
		}
		project, err := config.ResolveDeviceConfigContext(cwd)
		if err != nil {
			return actionableLocalConfigError(err)
		}
		sessionConfig, err := project.ReadSession()
		if err != nil {
			return actionableLocalConfigError(err)
		}
		if !cmd.Flags().Changed("timeout") && sessionConfig.IdleTimeoutSeconds != nil {
			timeout = *sessionConfig.IdleTimeoutSeconds
		}
		sessionProfilePick, _ := cmd.Flags().GetString("session-profile")
		sessionProfilePick = strings.TrimSpace(sessionProfilePick)
		if computerSessionID != "" {
			if sessionConfig, err = sessionWithoutProfilesInsideComputer(sessionConfig, sessionProfilePick); err != nil {
				return err
			}
		}

		mgr, err := newUnsyncedDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		var sessionSync sync.WaitGroup
		sessionSync.Go(func() { syncDeviceSessions(cmd.Context(), mgr) })
		defer sessionSync.Wait()
		if err := initDevSessionProfile(cmd.Context(), project.ProjectRoot, project.ConfigPath, sessionConfig, sessionProfilePick); err != nil {
			return err
		}

		buildVersionClient := startdevice.NewBuildVersionDetailMemo(mgr.APIClient())
		if localBuild != "" {
			if preset, _ := cmd.Flags().GetString("device-name"); preset != "" {
				presetPlatform, _, _, err := loadCommandDeviceTargetCatalog(cmd.Context(), cmd).ResolvePreset(preset)
				if err != nil {
					return err
				}
				if !strings.EqualFold(presetPlatform, localBuildPlatform) {
					return usageErrorf("--file %s is an %s build, but --device-name %s is an %s device", localBuild, localBuildPlatform, preset, presetPlatform)
				}
			}
			if buildVersionID, err = uploadDeviceLocalBuild(cmd.Context(), cmd, mgr.APIClient(), localBuild, localBuildPlatform, appID, "--app"); err != nil {
				return err
			}
		} else if appID != "" && buildVersionID != "" {
			if err := confirmBuildVersionApp(cmd.Context(), buildVersionClient, appID, buildVersionID); err != nil {
				return err
			}
			ui.PrintInfo("Starting build version %s, which belongs to --app-id %s.", buildVersionID, appID)
		}

		if computerSessionID != "" && appID == "" && buildVersionID == "" && appURL == "" {
			platform, appID, err = resolveComputerConfiguredMobileStart(project, platform)
			if err != nil {
				return fmt.Errorf("resolve configured app for device start; pass --app-id to select an app: %w", err)
			}
		}
		platform, err = normalizeDeviceStartPlatform(platform)
		if err != nil {
			return err
		}

		deviceNameFlag, _ := cmd.Flags().GetString("device-name")
		deviceSelectFlag, _ := cmd.Flags().GetBool("device")
		deviceModelFlag, _ := cmd.Flags().GetString("device-model")
		osVersionFlag, _ := cmd.Flags().GetString("os-version")

		var selectedDeviceModel, selectedOsVersion string
		if deviceNameFlag != "" {
			targetCatalog := loadCommandDeviceTargetCatalog(cmd.Context(), cmd)
			presetPlatform, presetModel, presetRuntime, presetErr := targetCatalog.ResolvePreset(deviceNameFlag)
			if presetErr != nil {
				return presetErr
			}
			platform = presetPlatform
			selectedDeviceModel = presetModel
			selectedOsVersion = presetRuntime
		} else if deviceModelFlag != "" || osVersionFlag != "" {
			if deviceModelFlag == "" {
				return fmt.Errorf("--device-model and --os-version must both be provided")
			}
			osVersionFlag, err = resolveDeviceOSVersion(cmd, loadCommandDeviceTargetCatalog(cmd.Context(), cmd), platform, deviceModelFlag, osVersionFlag)
			if err != nil {
				return err
			}
			selectedDeviceModel = deviceModelFlag
			selectedOsVersion = osVersionFlag
		} else if deviceSelectFlag {
			targetCatalog := loadCommandDeviceTargetCatalog(cmd.Context(), cmd)
			pairs, pairsErr := targetCatalog.GetAvailableTargetPairs(platform)
			if pairsErr != nil {
				return pairsErr
			}
			defaultPair, _ := targetCatalog.GetDefaultPair(platform)
			options := make([]ui.SelectOption, 0, len(pairs)+1)
			options = append(options, ui.SelectOption{
				Label:       fmt.Sprintf("Auto (%s)", devicetargets.FormatPairLabel(defaultPair)),
				Value:       "auto",
				Description: "Use platform default",
			})
			for _, p := range pairs {
				options = append(options, ui.SelectOption{
					Label: devicetargets.FormatPairLabel(p),
					Value: fmt.Sprintf("%s|%s", p.Model, p.Runtime),
				})
			}
			_, selected, selectErr := ui.Select("Select device:", options, 0)
			if selectErr != nil {
				return fmt.Errorf("device selection failed: %w", selectErr)
			}
			if selected != "auto" {
				parts := strings.SplitN(selected, "|", 2)
				if len(parts) != 2 {
					return fmt.Errorf("unexpected device selection value: %q", selected)
				}
				selectedDeviceModel = parts[0]
				selectedOsVersion = parts[1]
			}
		}
		if strings.TrimSpace(initialFontSize) != "" {
			if _, err := api.ParseDeviceFontSize(initialFontSize, platform); err != nil {
				return err
			}
		}
		if err := api.CheckDeviceAccessibilitySettingsPlatform(platform, initialBoldText != nil, initialReduceMotion != nil, initialDisplaySize); err != nil {
			return err
		}
		if selectedDeviceModel != "" && !jsonOutput {
			ui.PrintInfo("Device: %s", devicetargets.FormatPairLabel(devicetargets.DevicePair{
				Model: selectedDeviceModel, Runtime: selectedOsVersion,
			}))
		}

		// Create a cancellable context so Ctrl+C during provisioning triggers
		// cleanup (CancelDevice on the backend) instead of orphaning the device.
		ctx, cancel := context.WithCancel(cmd.Context())
		defer cancel()

		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(sigChan)

		go func() {
			select {
			case <-sigChan:
				if !jsonOutput {
					ui.StopSpinner()
					ui.PrintWarning("Cancelling device provisioning...")
				}
				cancel()
			case <-ctx.Done():
			}
		}()

		gitBranchName := ""
		if appID != "" && buildVersionID == "" && appURL == "" && branchName == "" && api.BuildSelectionMode(buildSelection) != api.BuildSelectionModeLatestAllBranches {
			gitBranch, detectErr := buildselection.DetectGitBranch(ctx, buildselection.GitBranchOptions{WorkDir: mgr.WorkDir()})
			if detectErr != nil {
				return detectErr
			}
			gitBranchName = gitBranch.Name
		}
		computerSessionConfig, err := sessionConfigForComputer(ctx, cmd, mgr.APIClient(), computerSessionID, platform, sessionConfig)
		if err != nil {
			return err
		}
		initDevSession(project.ProjectRoot, computerSessionConfig)
		startOpts, prepErr := prepareSessionStartOptions(ctx, devicesession.StartSessionOptions{
			Platform:       platform,
			AppID:          appID,
			BuildVersionID: buildVersionID,
			BranchName:     branchName, BuildSelection: buildSelection,
			BuildVersionDetail:         buildVersionClient.RememberedDetail(buildVersionID),
			GitBranchName:              gitBranchName,
			AppURL:                     appURL,
			LaunchVars:                 launchVars,
			LaunchArgSets:              launchArgSets,
			DisableInheritedLaunchVars: disableInheritedLaunchVars,
			LaunchEnv:                  launchEnvVars,
			SecretLaunchEnvKeys:        secretLaunchEnvKeys,
			LaunchArguments:            launchArguments,
			InitialLocale:              initialLocale,
			InitialOrientation:         initialOrientation,
			InitialFontSize:            initialFontSize,
			InitialAppearance:          initialAppearance,
			InitialBoldText:            initialBoldText,
			InitialReduceMotion:        initialReduceMotion,
			InitialDisplaySize:         initialDisplaySize,
			InitialIncreaseContrast:    initialIncreaseContrast,
			InitialFoldState:           initialFoldState,
			DiagnosticsMode:            diagnosticsmode.FromFlag(fastDiagnostics),
			IdleTimeout:                time.Duration(timeout) * time.Second,
			DeviceModel:                selectedDeviceModel,
			OsVersion:                  selectedOsVersion,
			ComputerSessionID:          computerSessionID,
			Inference:                  inference,
		})
		if prepErr != nil {
			return prepErr
		}
		cmdPrefix := deviceCommandPrefix(cmd)
		validateComputerID := strings.TrimSpace(startOpts.ComputerSessionID)
		if validateComputerID == "" {
			validateComputerID = strings.TrimSpace(startOpts.DefaultComputerSessionID)
		}
		startOpts.OnStartAccepted = func(sessionID string) {
			if sessionID == "" {
				return
			}
			if !jsonOutput {
				ui.StopSpinner()
				if validateComputerID != "" {
					defer ui.StartSpinner(fmt.Sprintf("Waiting for %s app session inside computer...", platform))
				} else {
					defer ui.StartSpinner("Waiting for the device to be ready...")
				}
			}
			if validateComputerID != "" {
				ui.PrintInfo("Started app session %s inside computer %s; waiting for it to be ready.", sessionID, validateComputerID)
			} else {
				ui.PrintInfo("Started session %s; waiting for its device. Run '%s device list' to check on it.", sessionID, cmdPrefix)
			}
		}

		if err := devicesession.ValidateComputerSessionStart(startOpts, platform, validateComputerID); err != nil {
			return err
		}
		if strings.TrimSpace(startOpts.TestID) == "" && (startOpts.AppID != "" || startOpts.BuildVersionID != "") {
			artifact, resolveErr := startdevice.ResolveStartArtifact(ctx, buildVersionClient, startdevice.StartArtifactOptions{
				AppID: startOpts.AppID, BuildVersionID: startOpts.BuildVersionID,
				AppURL: startOpts.AppURL, AppPackage: startOpts.AppPackage,
				BranchID: startOpts.BranchID, BranchName: startOpts.BranchName,
				BuildSelection: startOpts.BuildSelection, GitBranchName: startOpts.GitBranchName,
				HostedStart: validateComputerID != "",
			})
			if resolveErr != nil {
				return resolveErr
			}
			startOpts.ResolvedMobileArtifact = &artifact
		}

		sessionSync.Wait()
		var session *devicesession.DeviceSession
		var queueNotice *billingstatus.QueueNotice
		if jsonOutput {
			startOpts.OnQueued = func(notice *billingstatus.QueueNotice) {
				queueNotice = notice
				printQueueNotice(notice)
			}
			_, session, err = mgr.StartSession(ctx, startOpts)
			if err == nil {
				printBillingNotice(session.UsageNotice)
			}
		} else {
			_, session, err = startDevSessionWithProgress(
				ctx,
				mgr,
				startOpts,
				30*time.Second,
				nil,
			)
		}
		if err != nil {
			return err
		}
		rememberBeforeSessionBootValues(mgr.WorkDir(), session.SessionID)
		devSessionProfile.rememberAppliedProfile(mgr.WorkDir(), session.SessionID)
		if notice := ui.BranchSelectionNotice(session.GitBranchName, session.BranchName, string(session.BranchSource), session.AutoGitBranchEnabled); notice != "" {
			ui.PrintWarning("%s", notice)
		}

		var postLaunchErr error
		if appLink != "" {
			postLaunchErr = openURLAfterLaunch(ctx, mgr, session, appLink)
		} else if devAuthBypass != nil {
			postLaunchErr = devAuthBypass.FireDeepLink(ctx, mgr, session)
		}
		if postLaunchErr != nil {
			return handleDeviceStartPostLaunchFailure(cmd, mgr, session, postLaunchErr)
		}

		if jsonOutput {
			output := deviceStartOutput{DeviceSession: session, UsageNotice: session.UsageNotice, QueueNotice: queueNotice, SessionProfile: devSessionProfile.appliedProfileName()}
			if computerSessionID != "" {
				output.ComputerSessionID = &computerSessionID
			}
			data, _ := json.MarshalIndent(withAppliedDefaults(cmd, output), "", "  ")
			fmt.Println(string(data))
		} else {
			devMode, _ := cmd.Flags().GetBool("dev")
			reportURL := fmt.Sprintf(
				"%s/tests/report?sessionId=%s",
				config.GetAppURL(devMode),
				session.SessionID,
			)
			reportDeviceReadiness(cmd, session, fmt.Sprintf("Device ready! Session %d (%s)", session.Index, platform))
			if label := buildFromBranchLabel(session.BuildID, session.BranchName); label != "" {
				ui.PrintInfo("Build: %s", label)
			}
			if validateComputerID != "" {
				ui.PrintLink("Computer", validateComputerID)
			}
			ui.PrintLink("Session", session.SessionID)
			ui.PrintLink("Live View", reportURL)
			ui.PrintNextSteps([]ui.NextStep{
				{Label: "Take a screenshot", Command: fmt.Sprintf("%s device screenshot --out screen.png", cmdPrefix)},
				{Label: "Stop when done", Command: fmt.Sprintf("%s device stop -s %d", cmdPrefix, session.Index)},
			})
		}

		if openBrowser {
			devMode, _ := cmd.Flags().GetBool("dev")
			reportURL := fmt.Sprintf("%s/tests/report?sessionId=%s",
				config.GetAppURL(devMode), session.SessionID)
			_ = ui.OpenBrowser(reportURL)
		}
		return nil
	},
}

func resolveComputerConfiguredMobileStart(project config.DeviceConfigContext, platform string) (string, string, error) {
	if project.ConfigPath == "" {
		platform, err := normalizeDeviceStartPlatform(platform)
		return platform, "", err
	}
	aggregate, err := project.Compile()
	if err != nil {
		return "", "", err
	}
	platforms := map[string]struct{}{}
	for _, profile := range aggregate.Profiles {
		for _, configuration := range profile.Configurations {
			if (configuration.Platform == "ios" || configuration.Platform == "android") && configuration.AppID != nil && strings.TrimSpace(*configuration.AppID) != "" {
				platforms[configuration.Platform] = struct{}{}
			}
		}
	}
	if platform == "" && len(platforms) == 1 {
		for candidate := range platforms {
			platform = candidate
		}
	}
	platform, err = normalizeDeviceStartPlatform(platform)
	if err != nil {
		return "", "", err
	}
	configured := map[string]struct{}{}
	for _, profile := range aggregate.Profiles {
		for _, configuration := range profile.Configurations {
			if configuration.Platform == platform && configuration.AppID != nil && strings.TrimSpace(*configuration.AppID) != "" {
				configured[strings.TrimSpace(*configuration.AppID)] = struct{}{}
			}
		}
	}
	if len(configured) > 1 {
		return "", "", fmt.Errorf("multiple app IDs are configured for %s build profiles; pass --app <name-or-id>", platform)
	}
	for configuredAppID := range configured {
		return platform, configuredAppID, nil
	}
	return platform, "", nil
}

// getExactStringArrayFlag bypasses pflag's CSV round trip, which collapses a
// single explicit empty value (for example, --launch-arg=) into an empty slice.
// The underlying SliceValue retains every token exactly as the user supplied it.
func getExactStringArrayFlag(cmd *cobra.Command, name string) []string {
	flag := cmd.Flags().Lookup(name)
	if flag != nil {
		if value, ok := flag.Value.(interface{ GetSlice() []string }); ok {
			return value.GetSlice()
		}
	}
	values, _ := cmd.Flags().GetStringArray(name)
	return values
}

var deviceStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop a device session (-s <index or session ID> or --all)",
	Long: `Stop a device session and release its device.

The stop returns once Revyl accepts the request, and --json says how it went
in status:

  stopped          the session ended and its device is released
  stopping         the stop was accepted and the device is still being
                   released, usually within 10 seconds; this is not a
                   failure and needs nothing more
  failed           the stop request failed (exit 1)
  already_stopped  there was no live session to stop

stopped and stop_requested keep their meaning, so an accepted stop whose device
is still being released reports stopped: false with stop_requested: true and
status: stopping. With --wait it instead waits up to 30 seconds for the session
to settle and release its device, asking again every 2 seconds, and reports
stopping only if the device is still being released after that.

--all reports one status for every session it stops. It is failed when a stop
request failed, and also, with exit 0 as before, when your session list could
not be read from Revyl. A live session it could not reach, such as one still
starting, is left running and listed in unreachable_session_ids without failing
the batch, since another agent sharing your API key may have started it.

Without -s, --session-id, REVYL_SESSION_ID, or --all, it stops your only live
session. When several sessions are live it stops the one this directory last
started or selected, which other device commands here act on too. When none
of them belongs to this directory it stops nothing and lists each one with the
command that stops it, since another agent may still be using it.

device list shows every live session on your account, but -s <index>, a stop
that names no session, and --all stop only sessions started in this directory
or selected here with device attach or device use. Another agent sharing your
API key can own the rest, so stop one of those only by --session-id.`,
	Example: `  revyl device stop
  revyl device stop --all
  revyl device stop -s 1 --wait`,
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}

		settleTimeout := deviceStopSettleTimeoutFromFlags(cmd)
		stillReleasing := "usually within 10 seconds; this is not a failure and needs nothing more. Pass --wait to wait for the release."
		if settleTimeout > 0 {
			stillReleasing = "after 30 seconds; this is not a failure, and Revyl finishes the release on its own. Check 'revyl device list --json' or run the stop again."
		}

		all, _ := cmd.Flags().GetBool("all")
		if all {
			result, stopErr := stopAllDeviceSessionsUntilSettled(cmd.Context(), mgr, settleTimeout)
			output := map[string]interface{}{
				"stopped_all":     result.SessionSettled && result.DeviceReleased,
				"stop_requested":  result.RequestAccepted,
				"session_settled": result.SessionSettled,
				"device_released": result.DeviceReleased,
				"results":         result.Results,
			}
			if others := result.NotStartedHereSessionIDs; len(others) > 0 {
				output["not_started_here_session_ids"] = others
				ui.PrintWarning("%d live session(s) on your account were not started or selected in this directory and were left running, since another agent sharing your API key may be using them (%s); stop one that is yours with 'revyl device stop --session-id %s'",
					len(others), strings.Join(others, ", "), others[0])
			}
			if stopErr == nil && len(result.Results) == 0 && nothingToStopBlocker(mgr) == nil {
				message := "No active device sessions to stop; nothing to do."
				if len(result.NotStartedHereSessionIDs) > 0 {
					message = "No device session started or selected in this directory to stop."
				}
				output["status"] = deviceStopStatusAlreadyStopped
				reportNothingToStop(cmd, "device_session_stop", message, output)
				return nil
			}
			message := "All sessions stopped."
			status := deviceStopStatusStopped
			if stopErr != nil {
				output["error"] = stopErr.Error()
				message = "Some device stop requests failed; check results and retry the remaining sessions."
				status = deviceStopStatusFailed
			} else if len(result.Results) == 0 && !mgr.InventoryConfirmed() {
				message = "Could not read your device sessions from Revyl, so nothing was stopped; retry 'revyl device stop --all', or stop a session by ID with 'revyl device stop -s <session-id>'."
				status = deviceStopStatusFailed
				output["stopped_all"] = false
			} else if !result.SessionSettled || !result.DeviceReleased {
				message = "Every stop was accepted. Their devices are still being released, " + stillReleasing
				status = deviceStopStatusStopping
			}
			if unreachable := mgr.UnreachableSessionIDs(); len(unreachable) > 0 {
				output["stopped_all"] = false
				output["unreachable_session_ids"] = unreachable
				ui.PrintWarning("%d live session(s) still starting or failing health checks were not stopped (%s); stop one by ID with 'revyl device stop -s %s'",
					len(unreachable), strings.Join(unreachable, ", "), unreachable[0])
				switch {
				case stopErr == nil && len(result.Results) == 0:
					message = "No reachable device session to stop."
					status = deviceStopStatusAlreadyStopped
				case stopErr == nil && result.SessionSettled && result.DeviceReleased:
					message = "Stopped every reachable session."
				case stopErr == nil:
					message = "Every reachable stop was accepted and its device is still being released, which needs nothing more; the sessions listed above were left running."
				}
			}
			output["status"] = status
			jsonOrPrint(cmd, output, message)
			return stopErr
		}

		target, err := sessionTargetFromCommand(cmd)
		if err != nil {
			return err
		}
		var session *devicesession.DeviceSession
		if target.SessionID != "" {
			session = &devicesession.DeviceSession{SessionID: target.SessionID, Index: devicesession.UnattachedSessionIndex}
		} else {
			if target.Index < 0 {
				session, err = untargetedStopSession(cmd, mgr)
				if err != nil {
					return err
				}
				if live := mgr.ListSessions(); session == nil && len(live) == 1 {
					session = live[0]
				}
			}
			if session == nil {
				session, err = resolveExactSessionTarget(cmd, mgr)
			}
			if err != nil {
				var lookupErr *devicesession.SessionLookupError
				if !errors.As(err, &lookupErr) || lookupErr.Reason == devicesession.SessionLookupNoneStartedHere || lookupErr.Reason == devicesession.SessionLookupOnOtherBackend {
					return err
				}
				if blocker := nothingToStopBlocker(mgr); blocker != nil {
					return blocker
				}
				notice := "No active device session to stop; nothing to do."
				if lookupErr.Reason == devicesession.SessionLookupIndexNotFound {
					notice = fmt.Sprintf("No active device session at index %d to stop; nothing to do.", lookupErr.Index)
				}
				reportNothingToStop(cmd, "device_session_stop", notice, map[string]interface{}{"stopped": false, "status": deviceStopStatusAlreadyStopped})
				return nil
			}
			if !mgr.StartedOrSelectedHere(session) {
				analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
					Domain:       "device_session_stop",
					DomainStatus: "refused_not_started_here",
				})
				return fmt.Errorf("session %s was not started or selected in this directory; it matches your account, so another agent sharing your API key may be using it. If it is yours, stop it by ID: revyl device stop --session-id %s",
					sessionDisplayLabel(session), session.SessionID)
			}
		}
		jsonOutput, _ := cmd.Flags().GetBool("json")
		if !jsonOutput {
			ui.PrintInfo("Stopping session %s...", sessionDisplayLabel(session))
		}

		var cancelErr error
		waitForDeviceStopToSettle(cmd.Context(), settleTimeout, func() bool {
			cancelErr = mgr.StopResolvedSession(cmd.Context(), session)
			var pending *api.DeviceSessionStopPendingError
			return errors.As(cancelErr, &pending)
		})
		if cancelErr != nil {
			var pending *api.DeviceSessionStopPendingError
			if errors.As(cancelErr, &pending) {
				jsonOrPrint(cmd, map[string]interface{}{
					"stopped":         false,
					"stop_requested":  true,
					"status":          deviceStopStatusStopping,
					"session_settled": pending.Response.SessionSettled != nil && *pending.Response.SessionSettled,
					"device_released": pending.Response.DeviceReleased != nil && *pending.Response.DeviceReleased,
					"session_id":      session.SessionID,
				}, fmt.Sprintf("Stop accepted for session %s. Its device is still being released, %s", sessionDisplayLabel(session), stillReleasing))
				return nil
			}
			jsonOrPrint(cmd, map[string]interface{}{"stopped": false, "status": deviceStopStatusFailed, "error": cancelErr.Error(), "session_id": session.SessionID}, "Device stop request failed; the session remains available for retry.")
			return cancelErr
		}
		jsonOrPrint(cmd, map[string]interface{}{"stopped": true, "status": deviceStopStatusStopped, "session_id": session.SessionID}, "Device session stopped.")
		return nil
	},
}

const (
	deviceStopSettleTimeout      = 30 * time.Second
	deviceStopSettlePollInterval = 2 * time.Second
)

// The status values `revyl device stop --json` reports. `stopped: false` covers
// both a failed stop and an accepted one whose device is still being released,
// so status is what tells them apart.
const (
	deviceStopStatusStopped        = "stopped"
	deviceStopStatusStopping       = "stopping"
	deviceStopStatusFailed         = "failed"
	deviceStopStatusAlreadyStopped = "already_stopped"
)

// deviceStopSettleTimeoutFromFlags returns how long a device stop waits for
// its session to settle: the whole settle timeout with --wait, else none, so
// the stop returns once Revyl accepts the request.
func deviceStopSettleTimeoutFromFlags(cmd *cobra.Command) time.Duration {
	if wait, _ := cmd.Flags().GetBool("wait"); wait {
		return deviceStopSettleTimeout
	}
	return 0
}

var (
	deviceStopNow   = time.Now
	deviceStopSleep = func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
)

// waitForDeviceStopToSettle asks a stop again while it reports cleanup still
// pending, within settleTimeout; a zero settleTimeout asks once. A device
// session settles only once its run has ended, and asking again reuses the
// recorded stop request.
func waitForDeviceStopToSettle(ctx context.Context, settleTimeout time.Duration, stopIsPending func() bool) {
	settleBy := deviceStopNow().Add(settleTimeout)
	for stopIsPending() {
		remaining := settleBy.Sub(deviceStopNow())
		if remaining <= 0 || deviceStopSleep(ctx, min(deviceStopSettlePollInterval, remaining)) != nil {
			return
		}
	}
}

// stopAllDeviceSessionsUntilSettled re-stops the sessions StopAllSessions
// retained as pending and reports each session's latest outcome.
func stopAllDeviceSessionsUntilSettled(ctx context.Context, mgr *devicesession.DeviceSessionManager, settleTimeout time.Duration) (devicesession.DeviceSessionStopBatchResult, error) {
	outcomes := []devicesession.DeviceSessionStopResult{}
	positionByIndex := map[int]int{}
	var stopErr error
	var notStartedHere []string
	waitForDeviceStopToSettle(ctx, settleTimeout, func() bool {
		var batch devicesession.DeviceSessionStopBatchResult
		batch, stopErr = mgr.StopAllSessions(ctx)
		notStartedHere = batch.NotStartedHereSessionIDs
		for _, outcome := range batch.Results {
			if position, seen := positionByIndex[outcome.SessionIndex]; seen {
				outcomes[position] = outcome
				continue
			}
			positionByIndex[outcome.SessionIndex] = len(outcomes)
			outcomes = append(outcomes, outcome)
		}
		return stopErr == nil && !(batch.SessionSettled && batch.DeviceReleased)
	})
	result := devicesession.DeviceSessionStopBatchResult{RequestAccepted: true, SessionSettled: true, DeviceReleased: true, Results: outcomes, NotStartedHereSessionIDs: notStartedHere}
	for _, outcome := range outcomes {
		result.RequestAccepted = result.RequestAccepted && outcome.RequestAccepted
		result.SessionSettled = result.SessionSettled && outcome.SessionSettled
		result.DeviceReleased = result.DeviceReleased && outcome.DeviceReleased
	}
	return result, stopErr
}

// untargetedStopSession picks the session a stop that names none ends while
// several are live: the one this directory last started or selected, or the
// only live one it started, which other untargeted device commands here act on
// too. Parallel agents sharing one account each see the others' sessions, so
// with no such session it stops nothing and lists each one. It returns nil and
// no error when at most one session is live.
func untargetedStopSession(cmd *cobra.Command, mgr *devicesession.DeviceSessionManager) (*devicesession.DeviceSession, error) {
	live := mgr.ListSessions()
	for _, unreachable := range mgr.UnreachableSessions() {
		live = append(live, &unreachable)
	}
	if len(live) < 2 {
		return nil, nil
	}
	if mgr.InventoryConfirmed() {
		choice, err := mgr.ResolveUntargetedSession()
		if err == nil && (choice.Rule == devicesession.UntargetedSelected || (choice.Rule == devicesession.UntargetedStartedHere && choice.StartedHere == 1)) {
			analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
				Domain:       "device_session_stop",
				DomainStatus: string(choice.Rule),
			})
			ui.PrintInfo("%d device sessions are live; stopping session %d, %s %s, the one started or selected in this directory. Pass -s <index or session ID> to stop another.",
				len(live), choice.Session.Index, choice.Session.Platform, truncatePrefix(choice.Session.SessionID, 8))
			return choice.Session, nil
		}
	}
	status, lead := "multiple_live_sessions", "multiple device sessions are live and none was started or selected in this directory"
	if !mgr.InventoryConfirmed() {
		status = "multiple_cached_sessions"
		lead = fmt.Sprintf("could not read your live sessions from Revyl and %d sessions are cached here", len(live))
	}
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
		Domain:       "device_session_stop",
		DomainStatus: status,
	})

	var list strings.Builder
	for _, session := range live {
		selector := session.SessionID
		if selector == "" {
			selector = strconv.Itoa(session.Index)
		}
		age := "age unknown"
		if !session.StartedAt.IsZero() {
			age = "started " + devicesession.FormatAge(time.Since(session.StartedAt)) + " ago"
		}
		if session.Index == devicesession.UnattachedSessionIndex {
			age = "still starting"
		}
		fmt.Fprintf(&list, "\n  %-8s  %-7s  %-16s  revyl device stop -s %s",
			truncatePrefix(session.SessionID, 8), session.Platform, age, selector)
	}
	return nil, fmt.Errorf(
		"%s, so 'revyl device stop' did not pick one. Stop the one you started by its ID:%s",
		lead, list.String(),
	)
}

// nothingToStopBlocker explains why a stop that found no local session can't
// claim there is nothing to stop: the session list could not be read from
// Revyl, or Revyl lists live sessions this CLI could not reach yet.
//
// Parameters:
//   - mgr: The synced device session manager.
//
// Returns:
//   - error: nil when the empty session list is authoritative.
func nothingToStopBlocker(mgr *devicesession.DeviceSessionManager) error {
	if !mgr.InventoryConfirmed() {
		return fmt.Errorf("could not read your device sessions from Revyl, so nothing was stopped; retry 'revyl device stop', or stop a session by ID with 'revyl device stop -s <session-id>'")
	}
	if unreachable := mgr.UnreachableSessionIDs(); len(unreachable) > 0 {
		return fmt.Errorf(
			"no reachable device session to stop, but Revyl lists %d live session(s) still starting or failing health checks (%s); stop one by ID with 'revyl device stop -s %s'",
			len(unreachable), strings.Join(unreachable, ", "), unreachable[0],
		)
	}
	return nil
}

// reportNothingToStop reports an idempotent stop whose target was already
// gone: one stderr notice, a JSON document carrying the additive
// already_stopped key under --json, and a bounded analytics outcome.
//
// Parameters:
//   - cmd: The running stop command.
//   - analyticsDomain: Bounded analytics domain for the stop command.
//   - notice: The stderr line explaining that nothing was stopped.
//   - payload: The command's usual JSON keys; already_stopped is added.
func reportNothingToStop(cmd *cobra.Command, analyticsDomain, notice string, payload map[string]interface{}) {
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
		Domain:       analyticsDomain,
		DomainStatus: "already_stopped",
	})
	ui.PrintInfo("%s", notice)
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		payload["already_stopped"] = true
		data, _ := json.MarshalIndent(payload, "", "  ")
		fmt.Println(string(data))
	}
}

var deviceScreenshotCmd = &cobra.Command{
	Use:   "screenshot",
	Short: "Capture device screenshot",
	Example: `  revyl device screenshot
  revyl device screenshot --out before.png`,
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		imgBytes, err := mgr.ScreenshotOnSession(cmd.Context(), session)
		if err != nil {
			return err
		}
		screenToken := ""
		if session.Platform == "web" {
			screenToken = mgr.MarkScreenshotAnchorWithImage(session.Index, imgBytes)
			if _, err := mgr.PersistAnchorImage(session.Index, screenToken, imgBytes); err != nil {
				return fmt.Errorf("persist runtime screenshot anchor: %w", err)
			}
		}
		out, _ := cmd.Flags().GetString("out")
		if out != "" {
			if err := writePrivateRuntimeFile(out, imgBytes); err != nil {
				return err
			}
			output := map[string]string{"path": out, "bytes": fmt.Sprintf("%d", len(imgBytes))}
			if screenToken != "" {
				output["screen_token"] = screenToken
			}
			jsonOrPrint(cmd, output, fmt.Sprintf("Screenshot saved: %s", out))
		} else {
			output := map[string]interface{}{"bytes": len(imgBytes)}
			if screenToken != "" {
				output["screen_token"] = screenToken
			}
			jsonOrPrint(cmd, output, fmt.Sprintf("Screenshot captured (%d bytes). Use --out <path> to save.", len(imgBytes)))
		}
		return nil
	},
}

var deviceHierarchyCmd = &cobra.Command{
	Use:   "hierarchy",
	Short: "Dump the device UI hierarchy (Android XML / iOS JSON)",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		respBytes, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/hierarchy", nil)
		if err != nil {
			return err
		}
		out, _ := cmd.Flags().GetString("out")
		if out != "" {
			if err := writePrivateRuntimeFile(out, respBytes); err != nil {
				return err
			}
			jsonOrPrint(cmd, map[string]string{"path": out, "bytes": fmt.Sprintf("%d", len(respBytes))}, fmt.Sprintf("Hierarchy saved: %s (%d bytes)", out, len(respBytes)))
		} else {
			wantJSON, _ := cmd.Flags().GetBool("json")
			if wantJSON {
				envelope := map[string]interface{}{
					"hierarchy": string(respBytes),
					"bytes":     len(respBytes),
				}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(envelope)
			}
			fmt.Println(string(respBytes))
		}
		return nil
	},
}

var deviceTapCmd = &cobra.Command{
	Use:   "tap",
	Short: "Tap an element (--target or --x/--y)",
	Example: `  revyl device tap --target "Sign In button"
  revyl device tap --x 200 --y 450
  revyl device tap --target "Submit" --json`,
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		target, _ := cmd.Flags().GetString("target")
		xChanged := cmd.Flags().Changed("x")
		yChanged := cmd.Flags().Changed("y")
		if target != "" {
			if xChanged || yChanged {
				return fmt.Errorf("provide --target OR --x/--y, not both")
			}
			resolved, err := mgr.ResolveTargetOnSession(cmd.Context(), session, target)
			if err != nil {
				return err
			}
			body := map[string]interface{}{"x": resolved.X, "y": resolved.Y, "target": target}
			if resolved.ScreenToken != "" {
				body["screen_token"] = resolved.ScreenToken
			}
			respBody, err := mgr.WorkerRequestOnSession(
				cmd.Context(),
				session,
				"/tap",
				body,
			)
			if err != nil {
				return err
			}
			result, resultErr := buildGroundedTapActionResult(
				resolved.X,
				resolved.Y,
				target,
				respBody,
			)
			if resultErr != nil {
				return resultErr
			}
			jsonOrPrint(cmd, result, fmt.Sprintf("Tapped (%d, %d)", result.X, result.Y))
			return nil
		}

		x, y, screenToken, err := resolveTargetOrCoords(cmd, mgr, session)
		if err != nil {
			return err
		}
		body := map[string]interface{}{"x": x, "y": y}
		if screenToken != "" {
			body["screen_token"] = screenToken
		}
		if target != "" {
			body["target"] = target
		}
		respBody, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/tap", body)
		if err != nil {
			return err
		}
		result := buildActionResult("tap", x, y, target, respBody)
		jsonOrPrint(cmd, result, fmt.Sprintf("Tapped (%d, %d)", x, y))
		return nil
	},
}

var deviceDoubleTapCmd = &cobra.Command{
	Use:   "double-tap",
	Short: "Double-tap an element (--target or --x/--y)",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		x, y, screenToken, err := resolveTargetOrCoords(cmd, mgr, session)
		if err != nil {
			return err
		}
		target, _ := cmd.Flags().GetString("target")
		body := map[string]interface{}{"x": x, "y": y}
		if screenToken != "" {
			body["screen_token"] = screenToken
		}
		if target != "" {
			body["target"] = target
		}
		respBody, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/double_tap", body)
		if err != nil {
			return err
		}
		result := buildActionResult("double_tap", x, y, target, respBody)
		jsonOrPrint(cmd, result, fmt.Sprintf("Double-tapped (%d, %d)", x, y))
		return nil
	},
}

var deviceLongPressCmd = &cobra.Command{
	Use:   "long-press",
	Short: "Long press an element (--target or --x/--y, --duration)",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		x, y, screenToken, err := resolveTargetOrCoords(cmd, mgr, session)
		if err != nil {
			return err
		}
		dur, _ := cmd.Flags().GetInt("duration")
		if dur == 0 {
			dur = 1500
		}
		target, _ := cmd.Flags().GetString("target")
		body := map[string]interface{}{"x": x, "y": y, "duration_ms": dur}
		if screenToken != "" {
			body["screen_token"] = screenToken
		}
		if target != "" {
			body["target"] = target
		}
		respBody, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/longpress", body)
		if err != nil {
			return err
		}
		result := buildActionResult("long_press", x, y, target, respBody)
		result.DurationMs = dur
		jsonOrPrint(cmd, result, fmt.Sprintf("Long-pressed (%d, %d) for %dms", x, y, dur))
		return nil
	},
}

var deviceTypeCmd = &cobra.Command{
	Use:   "type",
	Short: "Type text (--target or --x/--y, plus --text or --text-env)",
	Example: `  revyl device type --target "email field" --text "user@example.com"
  revyl device type --target "password field" --text-env TEST_PASSWORD
  revyl device type --x 200 --y 300 --text "hello"`,
	RunE: func(cmd *cobra.Command, args []string) error {
		text, _ := cmd.Flags().GetString("text")
		textEnv, _ := cmd.Flags().GetString("text-env")
		if cmd.Flags().Changed("text") && cmd.Flags().Changed("text-env") {
			return fmt.Errorf("--text and --text-env are mutually exclusive")
		}
		if cmd.Flags().Changed("text-env") && textEnv == "" {
			return fmt.Errorf("--text-env requires an environment variable name")
		}
		text, err := devicesession.ResolveDeviceTypeText(text, textEnv)
		if err != nil {
			return err
		}
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		target, _ := cmd.Flags().GetString("target")
		if target == "" && !cmd.Flags().Changed("x") && !cmd.Flags().Changed("y") {
			return fmt.Errorf(
				"device type needs the field to type into: the device focuses a field by tapping it, so pass --target or --x/--y, for example 'revyl device type --target \"email field\" --text \"<text>\"'",
			)
		}
		x, y, screenToken, err := resolveTargetOrCoords(cmd, mgr, session)
		if err != nil {
			return err
		}
		clearFirst, _ := cmd.Flags().GetBool("clear-first")
		body := map[string]interface{}{"x": x, "y": y, "text": text, "clear_first": clearFirst}
		if textEnv != "" {
			if session.Platform == "web" {
				body["password_only"] = true
			} else {
				body["redact_text"] = true
			}
		}
		if screenToken != "" {
			body["screen_token"] = screenToken
		}
		if target != "" {
			body["target"] = target
		}
		respBody, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/input", body)
		if err != nil {
			if textEnv != "" && session.Platform != "web" {
				return fmt.Errorf("device text input failed; run 'revyl device doctor' to inspect the session")
			}
			return err
		}
		result := buildActionResult("type", x, y, target, respBody)
		message := fmt.Sprintf("Typed text at (%d, %d)", x, y)
		if session.Platform != "web" && textEnv == "" {
			result.Text = text
			message = fmt.Sprintf("Typed '%s' at (%d, %d)", text, x, y)
		} else {
			result.Target = target
			result.Error = ""
			if !result.Success {
				result.Error = "text input failed; inspect the session with device doctor"
			}
		}
		if err := requireActionSuccess(result); err != nil {
			if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
				jsonOrPrint(cmd, result, "")
			}
			return err
		}
		jsonOrPrint(cmd, result, message)
		return nil
	},
}

var deviceSwipeCmd = &cobra.Command{
	Use:   "swipe [direction]",
	Short: "Swipe from --target, --x/--y, or the screen center",
	Example: `  revyl device swipe down
  revyl device swipe up --target "product list"
  revyl device swipe --direction down --x 200 --y 400`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		direction, _ := cmd.Flags().GetString("direction")
		if len(args) > 0 && args[0] != "" {
			direction = args[0]
		}
		if direction == "" {
			return fmt.Errorf("direction is required: revyl device swipe <up|down|left|right>")
		}
		target, _ := cmd.Flags().GetString("target")
		var x, y int
		var screenToken string
		if target == "" && !cmd.Flags().Changed("x") && !cmd.Flags().Changed("y") {
			x, y, err = deviceScreenCenter(cmd.Context(), mgr, session)
			if err != nil {
				return err
			}
			ui.PrintInfo("Using the screen center (%d, %d) as the swipe start (no --target or --x/--y given). Pass --target or --x/--y to choose another.", x, y)
			recordAppliedDefault(cmd, appliedDefault{Flag: "x", Value: strconv.Itoa(x), Reason: "screen_center"})
			recordAppliedDefault(cmd, appliedDefault{Flag: "y", Value: strconv.Itoa(y), Reason: "screen_center"})
		} else {
			x, y, screenToken, err = resolveTargetOrCoords(cmd, mgr, session)
			if err != nil {
				return err
			}
		}
		dur, _ := cmd.Flags().GetInt("duration")
		if dur == 0 {
			dur = 500
		}
		body := map[string]interface{}{"x": x, "y": y, "direction": direction, "duration_ms": dur}
		if screenToken != "" {
			body["screen_token"] = screenToken
		}
		if target != "" {
			body["target"] = target
		} else if session.Platform == "android" {
			body["direction_as_seen"] = true
		}
		respBody, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/swipe", body)
		if err != nil {
			return err
		}
		result := buildActionResult("swipe", x, y, target, respBody)
		result.Direction = direction
		result.DurationMs = dur
		jsonOrPrint(cmd, result, fmt.Sprintf("Swiped %s from (%d, %d)", direction, x, y))
		return nil
	},
}

var deviceDragCmd = &cobra.Command{
	Use:   "drag",
	Short: "Drag from one point to another (--start-x/--start-y/--end-x/--end-y)",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		sx, _ := cmd.Flags().GetInt("start-x")
		sy, _ := cmd.Flags().GetInt("start-y")
		ex, _ := cmd.Flags().GetInt("end-x")
		ey, _ := cmd.Flags().GetInt("end-y")
		body := map[string]int{"start_x": sx, "start_y": sy, "end_x": ex, "end_y": ey}
		respBody, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/drag", body)
		if err != nil {
			return err
		}
		result := buildActionResult("drag", sx, sy, "", respBody)
		result.EndX = ex
		result.EndY = ey
		jsonOrPrint(cmd, result, fmt.Sprintf("Dragged (%d,%d) -> (%d,%d)", sx, sy, ex, ey))
		return nil
	},
}

var deviceWaitCmd = &cobra.Command{
	Use:   "wait",
	Short: "Wait for a fixed duration on the device session",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		durationMs, _ := cmd.Flags().GetInt("duration-ms")
		if durationMs < 0 {
			return fmt.Errorf("--duration-ms must be >= 0")
		}
		body := map[string]int{"duration_ms": durationMs}
		if err := requestDeviceAction(cmd.Context(), mgr, session, "wait", "/wait", body); err != nil {
			return err
		}
		jsonOrPrint(cmd, body, fmt.Sprintf("Waited %dms", durationMs))
		return nil
	},
}

var devicePinchCmd = &cobra.Command{
	Use:   "pinch",
	Short: "Pinch/zoom an element (--target or --x/--y, plus --scale)",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		x, y, screenToken, err := resolveTargetOrCoords(cmd, mgr, session)
		if err != nil {
			return err
		}
		scale, _ := cmd.Flags().GetFloat64("scale")
		durationMs, _ := cmd.Flags().GetInt("duration")
		if durationMs <= 0 {
			durationMs = 300
		}
		body := map[string]interface{}{
			"x":           x,
			"y":           y,
			"scale":       scale,
			"duration_ms": durationMs,
		}
		if screenToken != "" {
			body["screen_token"] = screenToken
		}
		respBody, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/pinch", body)
		if err != nil {
			return err
		}
		result := buildActionResult("pinch", x, y, "", respBody)
		result.Scale = scale
		result.DurationMs = durationMs
		jsonOrPrint(cmd, result, fmt.Sprintf("Pinched (%d, %d) scale=%.2f", x, y, scale))
		return nil
	},
}

var deviceClearTextCmd = &cobra.Command{
	Use:   "clear-text",
	Short: "Clear text in an element (--target or --x/--y)",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		x, y, screenToken, err := resolveTargetOrCoords(cmd, mgr, session)
		if err != nil {
			return err
		}
		body := map[string]interface{}{"x": x, "y": y}
		if screenToken != "" {
			body["screen_token"] = screenToken
		}
		respBody, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/clear_text", body)
		if err != nil {
			return err
		}
		result := buildActionResult("clear_text", x, y, "", respBody)
		if err := requireActionSuccess(result); err != nil {
			if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
				jsonOrPrint(cmd, result, "")
			}
			return err
		}
		jsonOrPrint(cmd, result, fmt.Sprintf("Cleared text at (%d, %d)", x, y))
		return nil
	},
}

var deviceBackCmd = &cobra.Command{
	Use:   "back",
	Short: "Press Android back button",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		respBody, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/back", nil)
		if err != nil {
			return err
		}
		result := buildActionResult("back", 0, 0, "", respBody)
		jsonOrPrint(cmd, result, "Pressed back button")
		return nil
	},
}

var deviceKeyCmd = &cobra.Command{
	Use:   "key [key]",
	Short: "Press a key or keyboard shortcut",
	Example: `  revyl device key ENTER
  revyl device key BACKSPACE
  revyl device key --key ENTER
  revyl device key Escape
  revyl device key ArrowLeft
  revyl device key "Meta+K"
  revyl device key "Alt+Backspace"`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		rawKey, _ := cmd.Flags().GetString("key")
		if len(args) > 0 && args[0] != "" {
			rawKey = args[0]
		}
		if rawKey == "" {
			return fmt.Errorf("key is required: revyl device key <key-or-chord>")
		}
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		respBody, err := mgr.PressKeyOnSession(cmd.Context(), session, rawKey)
		if err != nil {
			return err
		}
		result := buildActionResult("key", 0, 0, "", respBody)
		message := "Pressed key"
		if session.Platform != "web" {
			key, _ := devicesession.ParseDeviceKey(rawKey, session.Platform)
			message = fmt.Sprintf("Sent key %s", strings.Join(append(key.Modifiers, key.Key), "+"))
		}
		jsonOrPrint(cmd, result, message)
		return nil
	},
}

var deviceShakeCmd = &cobra.Command{
	Use:   "shake",
	Short: "Trigger shake gesture",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		if err := requestDeviceAction(cmd.Context(), mgr, session, "shake", "/shake", nil); err != nil {
			return err
		}
		jsonOrPrint(cmd, map[string]bool{"success": true}, "Triggered shake gesture")
		return nil
	},
}

var deviceInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "Install an app from a build file, URL, build version ID, or app ID",
	Long: `Install an app in an existing session using --file, --app-id,
--build-version-id, or --app-url.

--file uploads a build file from this machine first, such as an APK you just
built, and installs that build. It goes to --app-id, else to the project's app.

An install over an installed copy keeps the app's data. --clean uninstalls the
app first (--bundle-id, or the package the build reports), so it starts with
fresh data; on iOS the simulator keychain is reset too. On a device whose
worker predates uninstall, or when the bundle ID is only known after install,
--clean clears the installed app's data instead and reports clean_method
"clear_data".

` + runtimeBuildSelectionHelp,
	Example: `  revyl device install --file app/build/outputs/apk/debug/app-debug.apk
  revyl device install --app-id <app-id>
  revyl device install --app-url https://example.com/app.apk`,
	RunE: func(cmd *cobra.Command, args []string) error {
		appID, _ := cmd.Flags().GetString("app-id")
		appURL, _ := cmd.Flags().GetString("app-url")
		buildVersionID, _ := cmd.Flags().GetString("build-version-id")
		branchName, _ := cmd.Flags().GetString("branch")
		buildSelection, _ := cmd.Flags().GetString("build-selection")
		buildSelection, selectionErr := resolveCommandAllBranchesSelection(cmd, buildSelection, "branch", "build-version-id")
		if selectionErr != nil {
			return selectionErr
		}
		bundleID, _ := cmd.Flags().GetString("bundle-id")

		appID, buildVersionID, appURL, err := normalizeDeviceStartArtifactFlags(appID, buildVersionID, appURL)
		if err != nil {
			return err
		}
		bundleID = normalizeOptionalDeviceFlagValue(bundleID)

		localBuild, localBuildPlatform, err := deviceLocalBuild(cmd)
		if err != nil {
			return err
		}
		if localBuild == "" && appID == "" && buildVersionID == "" && appURL == "" {
			return fmt.Errorf("--app-url, --build-version-id, or --app-id is required")
		}

		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		if localBuild != "" {
			session, err := resolveSessionTarget(cmd, mgr)
			if err != nil {
				return err
			}
			if !strings.EqualFold(session.Platform, localBuildPlatform) {
				return usageErrorf("--file %s is an %s build, but session %s runs %s", localBuild, localBuildPlatform, session.SessionID, session.Platform)
			}
			if buildVersionID, err = uploadDeviceLocalBuild(cmd.Context(), cmd, mgr.APIClient(), localBuild, localBuildPlatform, appID, "--app-id"); err != nil {
				return err
			}
			appID = ""
		}

		gitBranchName := ""
		if appID != "" && buildVersionID == "" && appURL == "" && branchName == "" && api.BuildSelectionMode(buildSelection) != api.BuildSelectionModeLatestAllBranches {
			gitBranch, detectErr := buildselection.DetectGitBranch(cmd.Context(), buildselection.GitBranchOptions{WorkDir: mgr.WorkDir()})
			if detectErr != nil {
				return detectErr
			}
			gitBranchName = gitBranch.Name
		}
		resolved, err := startdevice.ResolveStartArtifact(cmd.Context(), mgr.APIClient(), startdevice.StartArtifactOptions{
			AppID:          appID,
			BuildVersionID: buildVersionID,
			BranchName:     branchName, BuildSelection: buildSelection,
			GitBranchName: gitBranchName,
			AppURL:        appURL,
		})
		if err != nil {
			return err
		}
		appURL = resolved.AppURL
		if notice := ui.BranchSelectionNotice(resolved.GitBranchName, resolved.BranchName, string(resolved.BranchSource), resolved.AutoGitBranchEnabled); notice != "" {
			ui.PrintWarning("%s", notice)
		}
		if bundleID == "" && resolved.AppPackage != "" {
			bundleID = resolved.AppPackage
		}

		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		request := devicesession.DeviceInstallRequest{AppURL: appURL, BuildID: resolved.BuildID, BundleID: bundleID}
		detectedBundleID := ""
		runInstall := func() (string, error) {
			var installErr error
			detectedBundleID, installErr = installAppWithSpinner(ctx, mgr, session, request, "Installing app on device...")
			return detectedBundleID, installErr
		}
		clean, _ := cmd.Flags().GetBool("clean")
		var cleanOutcome *devicesession.CleanInstallOutcome
		if clean {
			cleanOutcome, err = mgr.CleanInstallOnSession(ctx, session, bundleID, runInstall)
		} else {
			_, err = runInstall()
		}
		if err != nil {
			if !clean && isReplaceableInstallConflict(err) {
				err = fmt.Errorf("%w\nThe device already has a newer or differently signed copy of this app. Rerun with --clean to uninstall it first (this clears the app's data), or start a new session with this build", err)
			}
			return reportDeviceAppActionFailure(cmd, session, "install", err)
		}

		payload := map[string]interface{}{"app_url": appURL, "status": "installed", "build_id": resolved.BuildID, "branch_id": resolved.BranchID, "branch_name": resolved.BranchName}
		if cleanOutcome != nil {
			payload["clean_method"] = cleanOutcome.Method
			payload["previous_install_removed"] = cleanOutcome.PreviousInstallRemoved
			analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "device_install_clean", DomainStatus: cleanOutcome.Method})
		}
		if resolved.AutoGitBranchEnabled != nil {
			payload["auto_git_branch_enabled"] = *resolved.AutoGitBranchEnabled
		}
		if resolved.BranchSource != "" {
			payload["branch_source"] = resolved.BranchSource
		}
		if resolved.GitBranchName != "" {
			payload["git_branch_name"] = resolved.GitBranchName
		}
		message := "Installed app"
		if detectedBundleID != "" {
			payload["bundle_id"] = detectedBundleID
			message = "Installed " + detectedBundleID
		}
		if label := buildFromBranchLabel(resolved.BuildID, resolved.BranchName); label != "" {
			message += " (build " + label + ")"
		} else {
			message += " from --app-url"
		}
		if ui.IsDebugMode() {
			message += " from " + appURL
		}
		if cleanOutcome != nil {
			message += " with fresh data"
		}

		jsonOrPrint(cmd, payload, message)
		return nil
	},
}

var deviceUninstallCmd = &cobra.Command{
	Use:   "uninstall [bundle-id]",
	Short: "Uninstall an app and delete its data (defaults to the app this session installed)",
	Long: `Uninstall an app from the session's device and delete its data. On iOS the
simulator keychain is reset too, since keychain items outlive app data there.

The bundle ID is optional. Omitted, the worker removes the app this session
installed. An app that is not installed succeeds with was_installed=false.

To reinstall with fresh data in one step, use 'revyl device install --clean'.`,
	Example: `  revyl device uninstall
  revyl device uninstall com.example.app
  revyl device uninstall --bundle-id com.example.app --json`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		bundleID, _ := cmd.Flags().GetString("bundle-id")
		if len(args) > 0 && args[0] != "" {
			bundleID = args[0]
		}
		result, err := mgr.UninstallAppOnSession(cmd.Context(), session, bundleID)
		if errors.Is(err, devicesession.ErrUninstallUnsupported) {
			analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "device_uninstall", DomainStatus: "unsupported_worker"})
		}
		if err != nil {
			return reportDeviceAppActionFailure(cmd, session, "uninstall", err)
		}
		status, message := "uninstalled", "Uninstalled "+result.BundleID+" and deleted its data"
		if !result.WasInstalled {
			status, message = "not_installed", result.BundleID+" was not installed"
		}
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "device_uninstall", DomainStatus: status})
		jsonOrPrint(cmd, map[string]interface{}{"bundle_id": result.BundleID, "status": status, "was_installed": result.WasInstalled}, message)
		return nil
	},
}

var deviceLaunchCmd = &cobra.Command{
	Use:   "launch [bundle-id]",
	Short: "Launch an app (defaults to the app this session installed)",
	Long: `Launch an app on the session's device.

The bundle ID is optional. Omitted, the worker launches the app this session
installed — which is what you want when attaching to a running "revyl dev"
session, where the installed bundle ID is not something you can know from the
outside. A bundle ID the device does not have is rejected immediately, listing
the apps that are installed.

On iOS, launching an app that is already running terminates it and starts a
new process, so in-memory app state is lost. To bring a running app forward
without restarting it, go to the home screen and tap its icon.

--launch-env and --launch-arg restart the app with launch values for this
launch only. --launch-env merges over the session's launch environment by key,
and --launch-arg appends iOS argument tokens after the session's. The next
launch without them restarts the app with the session's own values.

--launch-env KEY=VALUE passes a plain value. --launch-env NAME with no '='
passes a secret: the CLI reads the value from the local environment variable
NAME, so it never appears on the command line or in output.`,
	Example: `  revyl device launch
  revyl device launch com.example.app
  revyl device launch --bundle-id com.example.app
  revyl device launch --launch-env FEATURE_FLAG=on --launch-env API_ENV=staging
  revyl device launch --launch-env API_TOKEN
  revyl device launch --launch-arg=-onboardingComplete --launch-arg=YES`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		bundleID, _ := cmd.Flags().GetString("bundle-id")
		if len(args) > 0 && args[0] != "" {
			bundleID = args[0]
		}
		bundleID = strings.TrimSpace(bundleID)
		launchEnvVars, _, err := parseLaunchEnvWithSecrets(getExactStringArrayFlag(cmd, "launch-env"))
		if err != nil {
			return err
		}
		request := api.DeviceLaunchRequest{
			BundleID:        bundleID,
			LaunchEnvVars:   launchEnvVars,
			LaunchArguments: getExactStringArrayFlag(cmd, "launch-arg"),
		}
		respBody, err := mgr.LaunchAppOnSession(cmd.Context(), session, request)
		if err == nil {
			err = ensureWorkerActionSucceeded(respBody, "launch")
		}
		if err != nil {
			return reportDeviceAppActionFailure(cmd, session, "launch", err)
		}
		launched := launchedBundleID(cmd.Context(), mgr, session, bundleID, respBody)
		launchedLabel := launched
		if launchedLabel == "" {
			launchedLabel = "session app"
		}
		jsonOrPrint(cmd, map[string]string{"bundle_id": launched, "status": "launched"}, fmt.Sprintf("Launched %s", launchedLabel))
		return nil
	},
}

// launchedBundleID names the app a launch started: the worker's answer, else
// the requested bundle ID, else the app the session was started with, since
// workers that predate the launch response's bundle_id omit it.
func launchedBundleID(ctx context.Context, mgr *devicesession.DeviceSessionManager, session *devicesession.DeviceSession, requested string, respBody []byte) string {
	if launched := extractInstallBundleID(respBody); launched != "" {
		return launched
	}
	if requested != "" {
		return requested
	}
	client := mgr.APIClient()
	if client == nil {
		return ""
	}
	detail, err := client.GetDeviceSessionByID(ctx, session.SessionID)
	if err != nil {
		return ""
	}
	appPackage, _ := detail.SourceMetadata["app_package"].(string)
	return strings.TrimSpace(appPackage)
}

// reportDeviceAppActionFailure prints an install or launch failure as JSON,
// with the session it targeted, when --json is set. A gateway timeout leaves
// the action possibly still running on the device, so it adds a hint to check
// the session before retrying.
//
// Parameters:
//   - cmd: The running command.
//   - session: The session the action targeted.
//   - action: "install" or "launch".
//   - err: The action's failure.
//
// Returns:
//   - error: The failure, with the hint appended when one applies.
func reportDeviceAppActionFailure(cmd *cobra.Command, session *devicesession.DeviceSession, action string, err error) error {
	payload := map[string]string{"status": "failed", "error": err.Error(), "session_id": session.SessionID}
	if isGatewayTimeoutError(err) || devicesession.IsInstallUnconfirmed(err) {
		hint := fmt.Sprintf("the %s may still be running; check 'revyl device info --session-id %s' or 'revyl device report --session-id %s' before retrying", action, session.SessionID, session.SessionID)
		payload["hint"] = hint
		err = fmt.Errorf("%w; %s", err, hint)
	}
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		jsonOrPrint(cmd, payload, "")
	}
	return err
}

// installAppWithSpinner starts an install, unless the device is busy, waits for its result however long it takes, and returns the installed bundle ID.
func installAppWithSpinner(ctx context.Context, mgr *devicesession.DeviceSessionManager, session *devicesession.DeviceSession, request devicesession.DeviceInstallRequest, message string) (string, error) {
	ui.StartSpinner(message)
	defer ui.StopSpinner()
	result, err := mgr.InstallAppUnlessBusy(ctx, session, request)
	if err != nil {
		return "", err
	}
	if !result.Success {
		if result.Error == "" {
			return "", errors.New("device action install failed")
		}
		return "", errors.New(result.Error)
	}
	return result.BundleID, nil
}

// installFirstDevBuild installs a dev loop's first build and keeps the parent of a detached loop waiting until it ends.
func installFirstDevBuild(ctx context.Context, projectRoot string, mgr *devicesession.DeviceSessionManager, session *devicesession.DeviceSession, request devicesession.DeviceInstallRequest, message string) (string, error) {
	markDetachedDevLoopPhase(projectRoot, devLoopInstallingApp)
	defer markDetachedDevLoopPhase(projectRoot, "")
	return installAppWithSpinner(ctx, mgr, session, request, message)
}

func isGatewayTimeoutError(err error) bool {
	statusCode := 0
	var workerErr *devicesession.WorkerHTTPError
	var apiErr *api.APIError
	switch {
	case errors.As(err, &workerErr):
		statusCode = workerErr.StatusCode
	case errors.As(err, &apiErr):
		statusCode = apiErr.StatusCode
	}
	return statusCode == http.StatusGatewayTimeout || statusCode == cloudflareOriginTimeoutStatus
}

const cloudflareOriginTimeoutStatus = 524

var deviceHomeCmd = &cobra.Command{
	Use:   "home",
	Short: "Go to device home screen",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		if err := requestDeviceAction(cmd.Context(), mgr, session, "home", "/go_home", nil); err != nil {
			return err
		}
		jsonOrPrint(cmd, map[string]bool{"success": true}, "Returned to home screen")
		return nil
	},
}

var deviceKillAppCmd = &cobra.Command{
	Use:   "kill-app",
	Short: "Kill the installed app",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		if err := requestDeviceAction(cmd.Context(), mgr, session, "kill_app", "/kill_app", nil); err != nil {
			return err
		}
		jsonOrPrint(cmd, map[string]bool{"success": true}, "Killed installed app")
		return nil
	},
}

var deviceOpenAppCmd = &cobra.Command{
	Use:   "open-app [app]",
	Short: "Open a system app by name (e.g. settings, safari, chrome)",
	Example: `  revyl device open-app settings
  revyl device open-app --app safari`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		appName, _ := cmd.Flags().GetString("app")
		if len(args) > 0 && args[0] != "" {
			appName = args[0]
		}
		if appName == "" {
			return fmt.Errorf("app name is required: revyl device open-app <name> (e.g. 'settings', 'safari', or a raw bundle ID)")
		}
		bundleID := devicesession.ResolveSystemApp(session.Platform, appName)
		body := map[string]string{"bundle_id": bundleID}
		if err := requestDeviceAction(cmd.Context(), mgr, session, "open_app", "/launch", body); err != nil {
			return err
		}
		if bundleID != appName {
			jsonOrPrint(cmd, map[string]string{"app": appName, "bundle_id": bundleID, "status": "opened"},
				fmt.Sprintf("Opened %s (%s)", appName, bundleID))
		} else {
			jsonOrPrint(cmd, map[string]string{"bundle_id": bundleID, "status": "opened"},
				fmt.Sprintf("Opened %s", bundleID))
		}
		return nil
	},
}

var deviceNavigateCmd = &cobra.Command{
	Use:   "navigate [url]",
	Short: "Open a URL or deep link on device",
	Example: `  revyl device navigate https://example.com
  revyl device navigate --url https://example.com`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		url, _ := cmd.Flags().GetString("url")
		if len(args) > 0 && args[0] != "" {
			url = args[0]
		}
		if url == "" {
			return fmt.Errorf("URL is required: revyl device navigate <url>")
		}
		statusCode, err := navigateDeviceResult(cmd.Context(), mgr, session, url)
		if err != nil {
			return err
		}
		output := map[string]interface{}{"url": url, "status": "opened"}
		if statusCode != nil {
			output["status_code"] = *statusCode
		}
		jsonOrPrint(cmd, output, fmt.Sprintf("Opened %s", url))
		return nil
	},
}

func navigateDevice(ctx context.Context, requester workerSessionRequester, session *devicesession.DeviceSession, url string) error {
	_, err := navigateDeviceResult(ctx, requester, session, url)
	return err
}

func navigateDeviceResult(ctx context.Context, requester workerSessionRequester, session *devicesession.DeviceSession, url string) (*int, error) {
	respBody, err := requester.WorkerRequestOnSession(
		ctx,
		session,
		"/open_url",
		map[string]string{"url": url},
	)
	if err != nil {
		return nil, err
	}
	if err := devicesession.EnsureWorkerNavigationSucceeded(respBody, session.Platform); err != nil {
		return nil, err
	}
	return devicesession.WorkerNavigationStatusCode(respBody, session.Platform), nil
}

var deviceSetLocationCmd = &cobra.Command{
	Use:   "set-location",
	Short: "Set device GPS location",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		lat, _ := cmd.Flags().GetFloat64("lat")
		lon, _ := cmd.Flags().GetFloat64("lon")
		if lat < -90 || lat > 90 {
			return fmt.Errorf("--lat must be between -90 and 90, got %f", lat)
		}
		if lon < -180 || lon > 180 {
			return fmt.Errorf("--lon must be between -180 and 180, got %f", lon)
		}
		body := map[string]float64{"latitude": lat, "longitude": lon}
		if err := requestDeviceAction(cmd.Context(), mgr, session, "set_location", "/set_location", body); err != nil {
			return err
		}
		jsonOrPrint(cmd, map[string]interface{}{"latitude": lat, "longitude": lon, "status": "set"},
			fmt.Sprintf("Location set to (%g, %g)", lat, lon))
		return nil
	},
}

var deviceDownloadFileCmd = &cobra.Command{
	Use:   "download-file [url]",
	Short: "Download a file to device from URL",
	Example: `  revyl device download-file https://example.com/file.pdf
  revyl device download-file --url https://example.com/file.pdf --filename report.pdf`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		url, _ := cmd.Flags().GetString("url")
		if len(args) > 0 && args[0] != "" {
			url = args[0]
		}
		url, err := normalizeRequiredDeviceURLFlag(url, "--url", "")
		if err != nil {
			return err
		}
		filename, _ := cmd.Flags().GetString("filename")
		filename = normalizeOptionalDeviceFlagValue(filename)

		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		response, err := mgr.DownloadFileOnSession(
			cmd.Context(),
			session,
			devicesession.DeviceDownloadFileRequest{
				URL:      url,
				Filename: filename,
			},
		)
		if err != nil {
			return err
		}
		if response == nil {
			return fmt.Errorf("download_file failed on the device")
		}
		if !response.Success {
			errMsg := strings.TrimSpace(response.Error)
			if errMsg == "" {
				errMsg = "download_file failed on the device"
			}
			return fmt.Errorf("%s", errMsg)
		}

		fallback := fmt.Sprintf("Downloaded from %s", url)
		if response != nil && strings.TrimSpace(response.DevicePath) != "" {
			fallback = fmt.Sprintf("Downloaded %s to %s", url, response.DevicePath)
		}
		jsonOrPrint(cmd, response, fallback)
		return nil
	},
}

var deviceReportCmd = &cobra.Command{
	Use:   "report",
	Short: "View the report for a device session",
	Long: `View the report for a device session. By default uses the active session.

Use --session-id (or -s with a session ID) to fetch a report by session ID
directly without needing to attach first.

With --json the report includes launch_start_settings: the settings the session
started with, such as locale, text size, appearance and accessibility settings,
each with its kind, key, label and value. --no-steps keeps launch_start_settings;
it leaves out only the steps and their actions. Artifact links in --json carry
no download signature; print or download one with --artifact perf, network or
trace.

	Examples:
	  revyl device report                                          # active session
	  revyl device report --session-id e2b927a6-723f-4ddb-...      # by ID
	  revyl device report -s e2b927a6-723f-4ddb-...                # same, shorthand
	  revyl device report --session-id e2b927a6-723f-... --json    # JSON output
	  revyl device report --artifact perf                          # print perf artifact URL
	  revyl device report --artifact network --download            # download network artifact`,
	RunE: func(cmd *cobra.Command, args []string) error {
		target, targetErr := sessionTargetFromCommand(cmd)
		if targetErr != nil {
			return targetErr
		}
		artifactKind, _ := cmd.Flags().GetString("artifact")
		artifactKind = strings.ToLower(strings.TrimSpace(artifactKind))
		download, _ := cmd.Flags().GetBool("download")
		outputPath, _ := cmd.Flags().GetString("output")
		outputPath = strings.TrimSpace(outputPath)

		if outputPath != "" && !download {
			return fmt.Errorf("--output requires --download")
		}
		if artifactKind == "" && (download || outputPath != "") {
			return fmt.Errorf("--artifact is required when using --download or --output")
		}

		// A report is a pure backend read, so a durable ID skips session
		// resolution entirely and works for already-finished sessions.
		var targetSessionID string
		if target.ByDurableID() {
			targetSessionID = target.SessionID
		} else {
			mgr, err := getDeviceSessionMgr(cmd)
			if err != nil {
				return err
			}
			session, err := resolveSessionTarget(cmd, mgr)
			if err != nil {
				return fmt.Errorf("could not choose a session to report on (use --session-id to specify one directly): %w", err)
			}
			targetSessionID = session.SessionID
		}

		apiKey := auth.EnvironmentAPIKeyValue()
		if apiKey == "" {
			creds, credErr := auth.NewManager().GetCredentials()
			if credErr != nil || creds == nil || creds.APIKey == "" {
				return fmt.Errorf("%w: set REVYL_API_KEY or run '%s'", agentstart.ErrNotAuthenticated, agentLoginCommand())
			}
			apiKey = creds.APIKey
		}
		devMode, _ := cmd.Flags().GetBool("dev")
		client := api.NewClientWithDevMode(apiKey, devMode)

		noSteps, _ := cmd.Flags().GetBool("no-steps")
		noActions, _ := cmd.Flags().GetBool("no-actions")
		envelope, err := client.GetReportBySession(cmd.Context(), targetSessionID, !noSteps, !noSteps && !noActions, false)
		if isNotFoundResponse(err) && artifactKind == "" {
			if detail, detailErr := client.GetDeviceSessionByID(cmd.Context(), targetSessionID); detailErr == nil {
				payload := map[string]string{"session_id": targetSessionID, "status": "no_report", "session_status": detail.Status}
				message := fmt.Sprintf("No report available for this session (%s).", detail.Status)
				if reason := detail.FailureReason(); reason != "" {
					payload["error"] = reason
					message += " " + reason
				}
				jsonOrPrint(cmd, payload, message)
				return nil
			}
		}
		if err != nil {
			return fmt.Errorf("failed to fetch session report: %w", err)
		}
		if envelope.Report == nil {
			jsonOrPrint(cmd, map[string]string{"session_id": targetSessionID, "status": "no_report"}, "No report available for this session yet.")
			return nil
		}
		if artifactKind != "" {
			artifactURL, defaultFilename, err := resolveReportArtifact(envelope.Report, artifactKind)
			if err != nil {
				return err
			}
			if download {
				if outputPath == "" {
					outputPath = defaultFilename
				}
				if err := client.DownloadFileFromURL(cmd.Context(), artifactURL, outputPath); err != nil {
					return fmt.Errorf("failed to download %s artifact: %w", artifactKind, err)
				}
				jsonOrPrint(
					cmd,
					map[string]string{
						"session_id":    targetSessionID,
						"artifact":      artifactKind,
						"url":           artifactURL,
						"downloaded_to": outputPath,
					},
					fmt.Sprintf("Downloaded %s artifact to %s", artifactKind, outputPath),
				)
				return nil
			}
			jsonOrPrint(
				cmd,
				map[string]string{
					"session_id": targetSessionID,
					"artifact":   artifactKind,
					"url":        artifactURL,
				},
				artifactURL,
			)
			return nil
		}
		reportJSON, err := runinspect.LabelReportActionScreenshots(envelope.Raw)
		if err == nil {
			reportJSON, err = withoutArtifactURLSignatures(reportJSON)
		}
		if err != nil {
			return fmt.Errorf("failed to read session report: %w", err)
		}
		jsonOrPrint(cmd, reportJSON, formatSessionReportFallback(envelope.Report, targetSessionID))
		return nil
	},
}

func formatSessionReportFallback(r *api.ReportContextResponse, sessionID string) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("Session Report: %s\n", sessionID))
	if r.SessionStatus != nil {
		b.WriteString(fmt.Sprintf("  Status:   %s\n", *r.SessionStatus))
	}
	if r.Platform != nil {
		b.WriteString(fmt.Sprintf("  Platform: %s\n", *r.Platform))
	}
	if r.DeviceModel != nil {
		b.WriteString(fmt.Sprintf("  Device:   %s\n", *r.DeviceModel))
	}
	if r.TotalSteps != nil {
		b.WriteString(fmt.Sprintf("  Steps:    %d\n", *r.TotalSteps))
	}
	if r.VideoUrl != nil {
		b.WriteString(fmt.Sprintf("  Video:    %s\n", *r.VideoUrl))
	}
	if r.ReportUrl != nil {
		b.WriteString(fmt.Sprintf("  Report:   %s\n", *r.ReportUrl))
	}
	return b.String()
}

// withoutArtifactURLSignatures drops the query from each artifact link in a
// report, since it carries a signature that grants download access to whoever
// reads the output. --artifact prints or downloads one signed link on request.
func withoutArtifactURLSignatures(report json.RawMessage) (json.RawMessage, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(report, &root); err != nil {
		return nil, fmt.Errorf("invalid report")
	}
	for _, field := range []string{"hardware_metrics_url", "network_requests_url", "perfetto_trace_url"} {
		var link string
		if json.Unmarshal(root[field], &link) != nil || link == "" {
			continue
		}
		parsed, err := url.Parse(link)
		if err != nil {
			delete(root, field)
			continue
		}
		parsed.RawQuery, parsed.Fragment = "", ""
		root[field], _ = json.Marshal(parsed.String())
	}
	return json.Marshal(root)
}

func reportSkippedByFastMode(r *api.ReportContextResponse) bool {
	absent := func(url *string) bool { return url == nil || strings.TrimSpace(*url) == "" }
	return r.DiagnosticsMode != nil && *r.DiagnosticsMode == api.DiagnosticsModeFast &&
		r.Platform != nil && strings.EqualFold(*r.Platform, "ios") &&
		r.CompletedAt != nil &&
		(r.SessionStatus == nil || !statusutil.IsActive(strings.ToLower(strings.TrimSpace(*r.SessionStatus)))) &&
		absent(r.DeviceStateUrl) && absent(r.NetworkRequestsUrl) && absent(r.HardwareMetricsUrl)
}

func resolveReportArtifact(r *api.ReportContextResponse, kind string) (string, string, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "perf", "performance", "hardware", "hardware_metrics":
		if r.HardwareMetricsUrl == nil || strings.TrimSpace(*r.HardwareMetricsUrl) == "" {
			if reportSkippedByFastMode(r) {
				return "", "", runinspect.NotCapturedInFastMode("hardware metrics")
			}
			return "", "", fmt.Errorf("performance artifact not available for this session")
		}
		return strings.TrimSpace(*r.HardwareMetricsUrl), "hardware_metrics.json.gz", nil
	case "network", "requests", "network_requests":
		if r.NetworkRequestsUrl == nil || strings.TrimSpace(*r.NetworkRequestsUrl) == "" {
			if reportSkippedByFastMode(r) {
				return "", "", runinspect.NotCapturedInFastMode("network capture")
			}
			return "", "", fmt.Errorf("network artifact not available for this session")
		}
		return strings.TrimSpace(*r.NetworkRequestsUrl), "network_requests.json.gz", nil
	case "trace", "perfetto":
		if r.PerfettoTraceUrl == nil || strings.TrimSpace(*r.PerfettoTraceUrl) == "" {
			return "", "", fmt.Errorf("trace artifact not available for this session")
		}
		return strings.TrimSpace(*r.PerfettoTraceUrl), "perfetto_trace.pb", nil
	default:
		return "", "", fmt.Errorf("unsupported artifact %q (expected perf, network, or trace)", kind)
	}
}

var deviceTargetsCmd = &cobra.Command{
	Use:   "targets",
	Short: "List available device models and OS versions",
	Long:  `List available device models and OS versions for each platform.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		platform, _ := cmd.Flags().GetString("platform")
		jsonOutput, _ := cmd.Flags().GetBool("json")
		targetCatalog := loadCommandDeviceTargetCatalog(cmd.Context(), cmd)

		platforms := []string{"ios", "android"}
		if platform != "" {
			p, err := normalizeDeviceStartPlatform(platform)
			if err != nil {
				return err
			}
			platforms = []string{p}
		}

		if jsonOutput {
			allPairs := make(map[string][]devicetargets.DevicePair, len(platforms))
			for _, p := range platforms {
				pairs, err := targetCatalog.GetAvailableTargetPairs(p)
				if err != nil {
					return err
				}
				allPairs[p] = pairs
			}
			data, _ := json.MarshalIndent(allPairs, "", "  ")
			fmt.Println(string(data))
			return nil
		}

		for i, p := range platforms {
			pairs, err := targetCatalog.GetAvailableTargetPairs(p)
			if err != nil {
				return err
			}
			defaultPair, _ := targetCatalog.GetDefaultPair(p)

			if i > 0 {
				ui.Println()
			}
			ui.PrintInfo("%s (%d targets)", strings.ToUpper(p), len(pairs))
			ui.Println()

			table := ui.NewTable("MODEL", "OS VERSION", "DEFAULT")
			for _, pair := range pairs {
				isDefault := ""
				if pair.Model == defaultPair.Model && pair.Runtime == defaultPair.Runtime {
					isDefault = "*"
				}
				table.AddRow(pair.Model, pair.Runtime, isDefault)
			}
			table.Render()
		}
		return nil
	},
}

var deviceHistoryCmd = &cobra.Command{
	Use:   "history",
	Short: "Show device session history",
	Long:  `Show recent device session history from the server.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		apiKey, err := getAPIKey()
		if err != nil {
			return err
		}

		devMode, _ := cmd.Flags().GetBool("dev")
		client := api.NewClientWithDevMode(apiKey, devMode)

		limit, _ := cmd.Flags().GetInt("limit")
		appID, _ := cmd.Flags().GetString("app-id")
		branchName, _ := cmd.Flags().GetString("branch")
		gitCommitSHA, _ := cmd.Flags().GetString("git-commit-sha")
		jsonOutput, _ := cmd.Flags().GetBool("json")

		if !jsonOutput {
			ui.StartSpinner("Fetching session history...")
		}
		offset, _ := cmd.Flags().GetInt("offset")
		if limit < 1 || limit > 100 || offset < 0 {
			return fmt.Errorf("limit must be 1-100 and offset nonnegative")
		}
		filters := url.Values{"limit": {fmt.Sprint(limit)}, "offset": {fmt.Sprint(offset)}}
		for flag, parameter := range map[string]string{"app": "app_id", "build": "build_id", "from": "created_from", "to": "created_to", "source": "source", "status": "status", "platform": "platform"} {
			value, _ := cmd.Flags().GetString(flag)
			if value != "" {
				filters.Set(parameter, value)
			}
		}
		if appID != "" {
			filters.Set("app_id", appID)
		}
		if branchName != "" {
			filters.Set("run_branch_name", branchName)
		}
		if gitCommitSHA != "" {
			filters.Set("git_commit_sha", gitCommitSHA)
		}
		result, err := client.QueryDeviceSessionHistory(cmd.Context(), filters)
		matchedBuildBranchOnly := false
		if errors.Is(err, api.ErrRunBranchAndGitCommitFiltersUnsupported) && gitCommitSHA == "" && filters.Get("app_id") != "" {
			filters.Del("run_branch_name")
			filters.Set("branch_name", branchName)
			result, err = client.QueryDeviceSessionHistory(cmd.Context(), filters)
			matchedBuildBranchOnly = err == nil
		}
		if !jsonOutput {
			ui.StopSpinner()
		}

		if errors.Is(err, api.ErrRunBranchAndGitCommitFiltersUnsupported) && gitCommitSHA == "" {
			err = fmt.Errorf("%w; add --app-id to list only sessions whose build came from Revyl branch %q", err, branchName)
		}
		if err != nil {
			return fmt.Errorf("failed to fetch session history: %w", err)
		}
		if matchedBuildBranchOnly {
			ui.PrintWarning("This Revyl server can't match Git branches yet, so --branch listed only sessions whose build came from Revyl branch %q.", branchName)
		}

		if jsonOutput {
			output := newDeviceHistoryJSONOutput(result)
			output.BranchMatchedRevylBuildBranchOnly = matchedBuildBranchOnly
			data, _ := json.MarshalIndent(output, "", "  ")
			fmt.Println(string(data))
			return nil
		}

		if len(result.Sessions) == 0 {
			ui.PrintInfo("No device session history found.")
			return nil
		}

		ui.Println()
		ui.PrintInfo("Device Sessions (%d total)", result.Total)
		ui.Println()

		table := ui.NewTable("ID", "PLATFORM", "REVYL BRANCH", "GIT BRANCH", "GIT COMMIT", "BUILD", "STATUS", "CREATED", "DURATION")
		table.SetMinWidth(0, 12)
		for _, s := range result.Sessions {
			idShort := truncatePrefix(s.ID, 8)
			duration := "-"
			if s.Duration > 0 {
				duration = fmt.Sprintf("%.0fs", s.Duration)
			}
			buildID := ""
			if s.BuildID != nil {
				buildID = *s.BuildID
			}
			commitSHA := ""
			if s.GitCommitSHA != "" {
				commitSHA = truncatePrefix(s.GitCommitSHA, 12)
			}
			table.AddRow(idShort, s.Platform, s.BranchName, s.GitBranchName, commitSHA, buildID, s.Status, s.CreatedAt, duration)
		}
		table.Render()
		failureLines := []string{}
		for _, s := range result.Sessions {
			if reason := s.FailureReason(); reason != "" {
				failureLines = append(failureLines, fmt.Sprintf("Session %s %s: %s", truncatePrefix(s.ID, 8), s.Status, reason))
			}
		}
		printRunNoteLines(failureLines)
		printRunNoteLines(runListNoteLines(len(result.Sessions), func(index int) string {
			return "Session " + truncatePrefix(result.Sessions[index].ID, 8)
		}, "Every session", func(index int, runLabel string) []string {
			session := result.Sessions[index]
			return runNoteLines(runLabel, deviceSessionRunBranches(session), session.HasUncommittedDefinitionChanges, session.GitCommitSHA)
		}))
		return nil
	},
}

// deviceHistoryJSONSession is a session row as `revyl device history --json`
// prints it: the API row plus whether its tests and build came from different
// branches, left out when either branch is unknown.
type deviceHistoryJSONSession struct {
	api.CLIDeviceSessionHistoryItem
	TestsAndBuildFromDifferentBranches *bool `json:"tests_and_build_from_different_branches,omitempty"`
}

type deviceHistoryJSONOutput struct {
	Sessions                          []deviceHistoryJSONSession `json:"sessions"`
	Total                             int                        `json:"total"`
	Limit                             int                        `json:"limit"`
	Offset                            int                        `json:"offset"`
	BranchMatchedRevylBuildBranchOnly bool                       `json:"branch_matched_revyl_build_branch_only,omitempty"`
}

func newDeviceHistoryJSONOutput(result *api.CLIDeviceSessionHistoryResponse) deviceHistoryJSONOutput {
	output := deviceHistoryJSONOutput{
		Sessions: make([]deviceHistoryJSONSession, 0, len(result.Sessions)),
		Total:    result.Total,
		Limit:    result.Limit,
		Offset:   result.Offset,
	}
	for _, session := range result.Sessions {
		row := deviceHistoryJSONSession{CLIDeviceSessionHistoryItem: session}
		if differ, known := deviceSessionRunBranches(session).testsAndBuildFromDifferentBranches(); known {
			row.TestsAndBuildFromDifferentBranches = &differ
		}
		output.Sessions = append(output.Sessions, row)
	}
	return output
}

var deviceInstructionCmd = &cobra.Command{
	Use:   "instruction <description>",
	Short: "Run one instruction step on the active device",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		description := strings.TrimSpace(strings.Join(args, " "))
		if description == "" {
			return fmt.Errorf("instruction description is required")
		}
		return executeLiveStepCommand(
			cmd,
			devicesession.LiveStepRequest{
				StepType:        "instruction",
				StepDescription: description,
			},
			"Instruction",
		)
	},
}

var deviceValidationCmd = &cobra.Command{
	Use:   "validation <description>",
	Short: "Run one validation step on the active device",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		description := strings.TrimSpace(strings.Join(args, " "))
		if description == "" {
			return fmt.Errorf("validation description is required")
		}
		return executeLiveStepCommand(
			cmd,
			devicesession.LiveStepRequest{
				StepType:        "validation",
				StepDescription: description,
			},
			"Validation",
		)
	},
}

var deviceExtractCmd = &cobra.Command{
	Use:   "extract <description>",
	Short: "Run one extract step on the active device",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		description := strings.TrimSpace(strings.Join(args, " "))
		if description == "" {
			return fmt.Errorf("extract description is required")
		}

		request := devicesession.LiveStepRequest{
			StepType:        "extract",
			StepDescription: description,
		}
		variableName, _ := cmd.Flags().GetString("variable-name")
		if strings.TrimSpace(variableName) != "" {
			request.Metadata = map[string]any{
				"variable_name": strings.TrimSpace(variableName),
			}
		}

		return executeLiveStepCommand(cmd, request, "Extract")
	},
}

var deviceCodeExecutionCmd = &cobra.Command{
	Use:   "code-execution [script-id]",
	Short: "Run one code_execution step on the active device",
	Long: `Run a code execution step on the active device session.

Three modes:
  1. By script ID:    revyl device code-execution <script-id>
  2. From local file: revyl device code-execution --file ./script.py --runtime python
  3. Inline code:     revyl device code-execution --code "print('hello')" --runtime python

Modes 2 and 3 create an ephemeral script on the backend, execute it, then clean up.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		codeExecFile, _ := cmd.Flags().GetString("file")
		codeExecInline, _ := cmd.Flags().GetString("code")
		codeExecRuntime, _ := cmd.Flags().GetString("runtime")
		variableName, _ := cmd.Flags().GetString("variable-name")

		hasScriptID := len(args) > 0 && strings.TrimSpace(args[0]) != ""
		hasFile := codeExecFile != ""
		hasInline := codeExecInline != ""

		modeCount := 0
		if hasScriptID {
			modeCount++
		}
		if hasFile {
			modeCount++
		}
		if hasInline {
			modeCount++
		}

		if modeCount == 0 {
			return fmt.Errorf("provide a script ID, --file, or --code")
		}
		if modeCount > 1 {
			return fmt.Errorf("use only one of: script ID, --file, or --code")
		}

		if hasScriptID {
			return executeLiveStepCommand(
				cmd,
				buildCodeExecutionLiveStepRequest(args[0], variableName),
				"Code execution",
			)
		}

		if codeExecRuntime == "" {
			return fmt.Errorf("--runtime is required when using --file or --code")
		}

		var code string
		if hasFile {
			data, err := os.ReadFile(codeExecFile)
			if err != nil {
				return fmt.Errorf("failed to read file: %w", err)
			}
			code = string(data)
		} else {
			code = codeExecInline
		}

		apiKey, err := getAPIKey()
		if err != nil {
			return err
		}
		devMode, _ := cmd.Flags().GetBool("dev")
		client := api.NewClientWithDevMode(apiKey, devMode)

		ephemeralName := fmt.Sprintf("_ephemeral_%d", time.Now().UnixMilli())
		created, err := client.CreateScript(cmd.Context(), &api.CLICreateScriptRequest{
			Name:    ephemeralName,
			Code:    code,
			Runtime: codeExecRuntime,
		})
		if err != nil {
			return fmt.Errorf("failed to create ephemeral script: %w", err)
		}

		execErr := executeLiveStepCommand(
			cmd,
			buildCodeExecutionLiveStepRequest(created.ID, variableName),
			"Code execution",
		)

		_ = client.DeleteScript(cmd.Context(), created.ID)

		return execErr
	},
}

var deviceLocalVarCmd = &cobra.Command{
	Use:   "local-var",
	Short: "Manage runtime local variables on the active device session",
}

var deviceLocalVarSetCmd = &cobra.Command{
	Use:   "set",
	Short: "Create or update a runtime local variable",
	RunE: func(cmd *cobra.Command, args []string) error {
		variableName, _ := cmd.Flags().GetString("variable-name")
		variableValue, _ := cmd.Flags().GetString("value")
		if strings.TrimSpace(variableName) == "" {
			return fmt.Errorf("--variable-name is required")
		}
		return executeLiveStepCommand(
			cmd,
			buildLocalVarLiveStepRequest("set", variableName, variableValue),
			"Local var",
		)
	},
}

var deviceLocalVarGetCmd = &cobra.Command{
	Use:   "get",
	Short: "Read a runtime local variable",
	RunE: func(cmd *cobra.Command, args []string) error {
		variableName, _ := cmd.Flags().GetString("variable-name")
		if strings.TrimSpace(variableName) == "" {
			return fmt.Errorf("--variable-name is required")
		}
		return executeLiveStepCommand(
			cmd,
			buildLocalVarLiveStepRequest("get", variableName, ""),
			"Local var",
		)
	},
}

var deviceLocalVarListCmd = &cobra.Command{
	Use:   "list",
	Short: "List runtime local variables",
	RunE: func(cmd *cobra.Command, args []string) error {
		return executeLiveStepCommand(
			cmd,
			buildLocalVarLiveStepRequest("list", "", ""),
			"Local var",
		)
	},
}

var deviceLocalVarDeleteCmd = &cobra.Command{
	Use:   "delete",
	Short: "Delete a runtime local variable",
	RunE: func(cmd *cobra.Command, args []string) error {
		variableName, _ := cmd.Flags().GetString("variable-name")
		if strings.TrimSpace(variableName) == "" {
			return fmt.Errorf("--variable-name is required")
		}
		return executeLiveStepCommand(
			cmd,
			buildLocalVarLiveStepRequest("delete", variableName, ""),
			"Local var",
		)
	},
}

var deviceInfoCmd = &cobra.Command{
	Use:   "info",
	Short: "Show session info (-s <index or session ID> for a specific session)",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			if isNoActiveDeviceSessionError(err) {
				jsonOrPrint(cmd, map[string]interface{}{"active": false, "total_sessions": mgr.SessionCount()}, "No active device session.")
				return nil
			}
			return err
		}
		info := *session
		info.ScreenWidth, info.ScreenHeight = mgr.ScreenDimensionsForInfo(cmd.Context(), session)
		jsonOrPrint(cmd, &info, formatDeviceInfoFallback(&info))
		return nil
	},
}

var deviceDoctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Run diagnostics on auth, session, worker, and device health",
	RunE: func(cmd *cobra.Command, args []string) error {
		var checks []devicesession.DiagnosticCheck
		allPassed := true

		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			checks = append(checks, devicesession.DiagnosticCheck{Name: "auth", Status: "fail", Detail: err.Error(), Fix: "Set REVYL_API_KEY or run 'revyl auth login'"})
			allPassed = false
			output := devicesession.DeviceDoctorOutput{Checks: checks, AllPassed: false}
			jsonOrPrint(cmd, output, "Auth check: FAIL ("+err.Error()+")")
			return nil
		}
		checks = append(checks, devicesession.DiagnosticCheck{Name: "auth", Status: "pass"})

		session, resolveErr := resolveSessionTarget(cmd, mgr)
		if resolveErr != nil || session == nil {
			total := mgr.SessionCount()
			detail := "No active session"
			status := "none"
			if resolveErr != nil && !isNoActiveDeviceSessionError(resolveErr) {
				status = "fail"
				detail = resolveErr.Error()
				if total > 0 {
					detail = fmt.Sprintf("could not resolve (%s). %d session(s) exist", resolveErr.Error(), total)
				}
			}
			checks = append(checks, devicesession.DiagnosticCheck{Name: "session", Status: status, Detail: detail, Fix: "Start a session with 'revyl device start'"})
			allPassed = false
		} else {
			sessionDetail := fmt.Sprintf("platform=%s, uptime=%.0fs", session.Platform, time.Since(session.StartedAt).Seconds())
			checks = append(checks, devicesession.DiagnosticCheck{Name: "session", Status: "pass", Detail: sessionDetail})

			respBytes, werr := mgr.WorkerRequestOnSession(cmd.Context(), session, "/health", nil)
			if werr != nil {
				checks = append(checks, devicesession.DiagnosticCheck{Name: "worker", Status: "fail", Detail: werr.Error(), Fix: "Stop and start a new session"})
				allPassed = false
			} else {
				checks = append(checks, devicesession.DiagnosticCheck{Name: "worker", Status: "pass"})
				status, detail := devicesession.DoctorDeviceHealth(session.Platform, respBytes)
				deviceCheck := devicesession.DiagnosticCheck{Name: "device", Status: status, Detail: detail}
				switch status {
				case "fail":
					deviceCheck.Fix = "Wait a few seconds or stop and start a new session"
					allPassed = false
				case "unknown":
					deviceCheck.Fix = "Run 'revyl device screenshot --out screen.png' to confirm the device responds"
				}
				checks = append(checks, deviceCheck)
			}
		}

		output := devicesession.DeviceDoctorOutput{Checks: checks, AllPassed: allPassed}

		jsonOutput, _ := cmd.Flags().GetBool("json")
		if jsonOutput {
			data, _ := json.MarshalIndent(withAppliedDefaults(cmd, output), "", "  ")
			fmt.Println(string(data))
			return nil
		}

		for _, c := range checks {
			status := strings.ToUpper(c.Status)
			if c.Detail != "" {
				ui.PrintInfo("%s: %s (%s)", c.Name, status, c.Detail)
			} else {
				ui.PrintInfo("%s: %s", c.Name, status)
			}
		}

		sessions := mgr.ListSessions()
		if len(sessions) > 0 {
			ui.PrintInfo("Active sessions: %d", len(sessions))
			for _, s := range sessions {
				marker := " "
				if s.Index == mgr.ActiveIndex() {
					marker = "*"
				}
				ui.PrintInfo("  %s%d  %s  %s  %.0fs", marker, s.Index, s.Platform, truncatePrefix(s.SessionID, 8), time.Since(s.StartedAt).Seconds())
			}
		}

		return nil
	},
}

var deviceListCmd = &cobra.Command{
	Use:   "list",
	Short: "List your active device sessions",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}

		entries := deviceListEntries(mgr, mgr.ListSessions(), mgr.UnreachableSessions())
		if len(entries) == 0 && !mgr.InventoryConfirmed() {
			return errors.New("could not read your device sessions from Revyl, so some may still be running; check 'revyl auth status', then run this again")
		}
		jsonOutput, _ := cmd.Flags().GetBool("json")

		if jsonOutput {
			data, _ := json.MarshalIndent(entries, "", "  ")
			fmt.Println(string(data))
			return nil
		}

		if len(entries) == 0 {
			ui.PrintInfo("No active device sessions.")
			return nil
		}

		activeIdx := mgr.ActiveIndex()
		fmt.Printf("  %-3s %-10s %-10s %-12s %s\n", "#", "PLATFORM", "STATUS", "SESSION ID", "UPTIME")
		var notReady, notHere *deviceListEntry
		for i, s := range entries {
			marker := " "
			index := strconv.Itoa(s.Index)
			switch {
			case s.Index == devicesession.UnattachedSessionIndex:
				index = "-"
				if notReady == nil {
					notReady = &entries[i]
				}
			case s.Index == activeIdx:
				marker = "*"
			}
			idShort := truncatePrefix(s.SessionID, 8)
			uptime := time.Since(s.StartedAt).Round(time.Second)
			label := devicesession.SessionDisplayLabel(s.DeviceSession)
			status := s.Status
			if status == "" {
				status = "running"
			}
			here := ""
			if s.ComputerSessionID != "" {
				here = "  in computer " + s.ComputerSessionID
			}
			if !s.StartedOrSelectedHere {
				here += "  not started here"
				if notHere == nil {
					notHere = &entries[i]
				}
			}
			fmt.Printf("%s %-3s %-10s %-10s %-12s %s%s\n",
				marker, index, ui.CleanTerminalCell(label), ui.CleanTerminalCell(status), ui.CleanTerminalCell(idShort), uptime, ui.CleanTerminalCell(here))
		}
		if notReady != nil {
			ui.PrintDim("Sessions without a # have no ready device yet; target one by ID, e.g. -s %s.", notReady.SessionID)
		}
		if notHere != nil {
			ui.PrintDim("Sessions marked not started here match your account but were not started or selected in this directory; another agent sharing your API key may be using them. Stop one only by ID, e.g. revyl device stop --session-id %s.", notHere.SessionID)
		}
		return nil
	},
}

// deviceListEntry is one `revyl device list` row: a session with its status.
// Sessions whose device is not ready yet carry no local index (-1) and the
// backend's status, such as "queued" or "starting".
type deviceListEntry struct {
	*devicesession.DeviceSession
	Status                string `json:"status,omitempty"`
	StartedOrSelectedHere bool   `json:"started_or_selected_here"`
}

func deviceListEntries(mgr *devicesession.DeviceSessionManager, attached []*devicesession.DeviceSession, notReady []devicesession.DeviceSession) []deviceListEntry {
	entries := make([]deviceListEntry, 0, len(attached)+len(notReady))
	for _, session := range attached {
		entries = append(entries, deviceListEntry{DeviceSession: session, StartedOrSelectedHere: mgr.StartedOrSelectedHere(session)})
	}
	for i := range notReady {
		session := &notReady[i]
		status := session.BackendStatus
		if status == "" {
			status = "starting"
		}
		entries = append(entries, deviceListEntry{DeviceSession: session, Status: status, StartedOrSelectedHere: mgr.StartedOrSelectedHere(session)})
	}
	return entries
}

var deviceUseCmd = &cobra.Command{
	Use:   "use <index>",
	Short: "Use the session at the given index for commands in this directory that name no session",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}

		var idx int
		if _, parseErr := fmt.Sscanf(args[0], "%d", &idx); parseErr != nil {
			return fmt.Errorf("invalid session index: %s (must be an integer)", args[0])
		}

		if err := mgr.SetActive(idx); err != nil {
			return err
		}

		session := mgr.GetSession(idx)
		if session != nil {
			ui.PrintSuccess("Switched to session %d (%s)", idx, session.Platform)
		} else {
			ui.PrintSuccess("Switched to session %d", idx)
		}
		return nil
	},
}

var deviceAttachCmd = &cobra.Command{
	Use:   "attach <session-id>",
	Short: "Attach to an existing session by ID",
	Long: `Attach to a running device session using its session ID.

This bypasses normal session discovery and directly connects to the specified
session, making it your active session. All subsequent device commands will
target this session.

The session ID can be found in the browser session viewer (Connect button)
or from the sessions API.

Examples:
  revyl device attach e2b927a6-723f-4ddb-b9a3-ff8f652d4c58
  revyl device attach e2b927a6    # prefix match (at least 8 chars)`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		sessionID := args[0]

		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}

		idx, session, err := mgr.AttachBySessionID(cmd.Context(), sessionID)
		if err != nil {
			return fmt.Errorf("failed to attach: %w", err)
		}

		ui.PrintSuccess("Attached to session %d (%s)", idx, session.Platform)

		deviceLabel := session.Platform
		if session.ViewerURL != "" {
			ui.PrintInfo("Viewer:    %s", session.ViewerURL)
		}
		ui.PrintInfo("Session:   %s", session.SessionID)
		ui.PrintDim("")
		if session.DeviceReady != nil && !*session.DeviceReady {
			ui.PrintWarning("This session's device was not confirmed connected when it started; commands can fail until it attaches.")
		}
		ui.PrintDim("Run commands against this %s session:", deviceLabel)
		ui.PrintDim("  revyl device screenshot")
		ui.PrintDim("  revyl device tap --x 200 --y 400")
		ui.PrintDim("  revyl device instruction \"tap the login button\"")

		return nil
	},
}

const deviceCaptureHelp = `By default, stream to a terminal until Ctrl-C. With --json or when stdout
is piped or redirected, print a snapshot and exit. Use --follow to stream
in any mode or --no-follow to force a snapshot.`

func deviceCaptureFollows(cmd *cobra.Command, jsonOutput bool) bool {
	flags := cmd.Flags()
	if noFollow, _ := flags.GetBool("no-follow"); noFollow {
		return false
	}
	if flags.Changed("follow") {
		follow, _ := flags.GetBool("follow")
		return follow
	}
	stdout, ok := ui.UnwrapWriter(cmd.OutOrStdout()).(*os.File)
	return !jsonOutput && ok && term.IsTerminal(int(stdout.Fd()))
}

var devicePerfCmd = &cobra.Command{
	Use:   "perf",
	Short: "Poll live performance metrics (CPU%, RSS, FPS) from an active session",
	Long: `Stream live performance metrics from a device session.

` + deviceCaptureHelp + `

Columns adapt to the platform:
  Android: TIME  CPU%  RSS  SYS MEM
  iOS:     TIME  CPU%  RSS  FPS`,
	Example: `  revyl device perf
  revyl device perf --no-follow
  revyl device perf --follow --interval 5s --json
  revyl device perf -s 0 -f --json`,
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}

		jsonOutput, _ := cmd.Flags().GetBool("json")
		follow := deviceCaptureFollows(cmd, jsonOutput)
		intervalStr, _ := cmd.Flags().GetString("interval")
		interval, parseErr := time.ParseDuration(intervalStr)
		if parseErr != nil {
			interval = 2 * time.Second
		}

		ctx, cancel := context.WithCancel(cmd.Context())
		defer cancel()

		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			<-sigCh
			cancel()
		}()

		cursor := "0"
		headerPrinted := false
		platform := session.Platform

		if !jsonOutput {
			ui.PrintInfo("Polling session %s (%s)...", sessionDisplayLabel(session), platform)
		}

		for poll := 1; ; poll++ {
			resp, pollErr := pollPerfWithRetry(ctx, mgr, session, cursor, 100, poll > 1)
			if pollErr != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("failed to poll performance metrics: %w", pollErr)
			}
			cursor = resp.NextCursor

			if jsonOutput && (len(resp.Items) > 0 || !follow) {
				data, _ := json.Marshal(resp)
				fmt.Println(string(data))
			} else if len(resp.Items) > 0 {
				if !headerPrinted {
					printPerfHeader(platform)
					headerPrinted = true
				}
				printPerfSamples(resp, platform)
			}

			if !follow {
				if !jsonOutput && len(resp.Items) == 0 {
					printNothingCapturedNotice("performance samples", resp.CaptureRunning)
				}
				return nil
			}

			if !resp.CaptureRunning && len(resp.Items) == 0 {
				if !jsonOutput {
					ui.PrintDim("  Capture not running, waiting...")
				}
			}

			select {
			case <-ctx.Done():
				return nil
			case <-time.After(interval):
			}
		}
	},
}

var deviceRequestsCmd = &cobra.Command{
	Use:   "requests",
	Short: "Poll live network requests from an active session (iOS, Android, and Web)",
	Long: `Stream live network requests from a device session (iOS, Android, and Web).

` + deviceCaptureHelp + `

Each row shows one request:
method, status, timing and URL on iOS and Android; method, status, outcome,
origin and route on Web. A Web route keeps the path's literal segments and
replaces IDs, UUIDs, emails and tokens with :id, :uuid, :email, :token or
:segment, and never shows the query or fragment; a session on an older worker
shows its redacted route pattern and no method. A Web request that fails or is
blocked before a response gets a row with outcome failed or blocked. Android
captures a debuggable app launched with the session. On Web a snapshot
shows the newest 100 requests, oldest first.`,
	Example: `  revyl device requests
  revyl device requests --no-follow
  revyl device requests --follow --interval 5s --json
  revyl device requests -s 0 -f --json`,
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}

		jsonOutput, _ := cmd.Flags().GetBool("json")
		follow := deviceCaptureFollows(cmd, jsonOutput)
		intervalStr, _ := cmd.Flags().GetString("interval")
		interval, parseErr := time.ParseDuration(intervalStr)
		if parseErr != nil {
			interval = 2 * time.Second
		}

		ctx, cancel := context.WithCancel(cmd.Context())
		defer cancel()

		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			<-sigCh
			cancel()
		}()

		cursor := "0"
		headerPrinted := false
		platform := session.Platform
		if err := validateLiveNetworkPlatform(platform); err != nil {
			return err
		}

		if !jsonOutput {
			ui.PrintInfo("Polling session %s (%s)...", sessionDisplayLabel(session), platform)
		}

		for poll := 1; ; poll++ {
			resp, pollErr := pollRequestsWithRetry(ctx, func() (*devicesession.NetworkPollResponse, error) {
				if !follow && platform == "web" {
					return mgr.ReadNewestWebRequestsOnSession(ctx, session, 100)
				}
				return mgr.PollNetworkRequestsOnSession(ctx, session, cursor, 100, 262144, poll > 1)
			})
			if pollErr != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("failed to poll network requests: %w", pollErr)
			}
			cursor = resp.NextCursor
			switch {
			case resp.RuntimeSummary != nil && jsonOutput:
				data, err := json.Marshal(resp.RuntimeSummary)
				if err != nil {
					return err
				}
				fmt.Println(string(data))
			case resp.RuntimeSummary != nil && len(resp.RuntimeSummary.Entries) > 0:
				if !headerPrinted {
					fmt.Printf("%-7s  %-6s  %-10s  %s\n", "METHOD", "STATUS", "OUTCOME", "URL")
					headerPrinted = true
				}
				printWebRequestEntries(resp.RuntimeSummary.Entries)
			case jsonOutput && (len(resp.Items) > 0 || !follow):
				data, _ := json.Marshal(resp)
				fmt.Println(string(data))
			case len(resp.Items) > 0:
				if !headerPrinted {
					printRequestsHeader()
					headerPrinted = true
				}
				printRequestItems(resp)
			}

			if !follow {
				if !jsonOutput && len(resp.Items) == 0 && (resp.RuntimeSummary == nil || len(resp.RuntimeSummary.Entries) == 0) {
					printNothingCapturedNotice("network requests", resp.CaptureRunning)
				}
				return nil
			}

			if resp.RuntimeSummary == nil && !resp.CaptureRunning && len(resp.Items) == 0 {
				if !jsonOutput {
					ui.PrintDim("  Capture not running, waiting...")
				}
			}

			select {
			case <-ctx.Done():
				return nil
			case <-time.After(interval):
			}
		}
	},
}

const (
	mobileLogPageSize       = 2000
	mobileLogWindowPageSize = 500
	maxNoFollowPages        = 500
)

func printDeviceLogPage(resp *devicesession.DeviceLogsPollResponse, jsonOutput bool) {
	if jsonOutput {
		data, _ := json.Marshal(resp)
		fmt.Println(string(data))
		return
	}
	for _, line := range resp.Items {
		fields := strings.Split(line, "\t")
		for i := range fields {
			fields[i] = escapeControlCharacters(fields[i])
		}
		fmt.Println(strings.Join(fields, "\t"))
	}
}

func showSavedDeviceLogs(cmd *cobra.Command, client *api.Client, sessionID string) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	status := "unavailable"
	defer func() {
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "saved_device_logs", DomainStatus: status})
	}()
	envelope, err := client.GetReportBySession(ctx, sessionID, false, false, false)
	if err != nil || envelope.Report == nil {
		return fmt.Errorf("session ended; could not verify its report. Check '%s device report --session-id %s'", deviceCommandPrefix(cmd), sessionID)
	}
	report := envelope.Report
	if report.SessionId == nil || !strings.EqualFold(*report.SessionId, sessionID) || !sessionUUIDPattern.MatchString(report.Id) {
		return fmt.Errorf("session ended; could not confirm that the report belongs to this session")
	}
	if report.Platform == nil || (*report.Platform != "ios" && *report.Platform != "android") {
		return fmt.Errorf("session ended; saved log snapshots require an iOS or Android report")
	}
	logs, err := runinspect.ResolveDeviceLogsURL(ctx, client, report.Id)
	if errors.Is(err, runinspect.ErrArtifactNotAvailable) {
		status = "missing"
		return fmt.Errorf("session ended; saved logs are unavailable. If the session just ended, retry the snapshot shortly")
	}
	if err != nil {
		return fmt.Errorf("session ended; could not access saved logs. Check your access to the session report")
	}
	if (logs.Partial != nil && *logs.Partial) || runinspect.IsLiveURL(logs.DownloadUrl) {
		status = "partial"
		return fmt.Errorf("session ended; only partial logs are available. Retry the snapshot after upload finishes")
	}
	raw, err := runinspect.FetchArtifactBytes(ctx, logs.DownloadUrl, http.DefaultClient, "", "", "", logs.Compressed)
	if err != nil {
		status = "download_failed"
		return fmt.Errorf("session ended; could not download saved logs. Retry the snapshot")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		status = "empty"
		return fmt.Errorf("session ended; the saved log is empty")
	}
	jsonOutput, _ := cmd.Flags().GetBool("json")
	if !jsonOutput {
		ui.PrintInfo("Session ended. Showing saved logs for %s.", sessionID)
	}
	page := devicesession.DeviceLogsPollResponse{Success: true, Platform: *report.Platform, SessionID: sessionID}
	count := 0
	for i := 0; i < maxNoFollowPages && len(raw) > 0; i++ {
		page.Items = page.Items[:0]
		for len(page.Items) < mobileLogPageSize && len(raw) > 0 {
			line, rest, _ := bytes.Cut(raw, []byte("\n"))
			page.Items = append(page.Items, strings.TrimSuffix(string(line), "\r"))
			raw = rest
		}
		count += len(page.Items)
		page.NextCursor = strconv.Itoa(count)
		printDeviceLogPage(&page, jsonOutput)
	}
	status = "recovered"
	if len(raw) > 0 {
		ui.PrintWarning("Stopped after %d lines. For the full log, run '%s run logs %s --id-kind=session --download'", count, deviceCommandPrefix(cmd), sessionID)
		status = "truncated"
	}
	return nil
}

var deviceLogsCmd = &cobra.Command{
	Use:   "logs",
	Short: "Stream live device logs or read a saved mobile snapshot",
	Long: `Stream live device logs from a device session.

` + deviceCaptureHelp + `

Print one captured log line per entry
(logcat on Android, OSLog/NSLog on iOS; debug level and above on both). On Web,
each line is the page's console, exception or failed-request line, redacted, as
the session's Logs panel shows it.
For an ended iOS or Android session, pass its session ID and --no-follow
without --since to read the saved log after upload finishes.
On iOS and Android, add --since to return only timestamped lines from a recent window.`,
	Example: `  revyl device logs
  revyl device logs --no-follow
  revyl device logs --no-follow --since 30s
  revyl device logs --follow --interval 5s --json
  revyl device logs -s 0 -f --json`,
	RunE: func(cmd *cobra.Command, args []string) error {
		jsonOutput, _ := cmd.Flags().GetBool("json")
		follow := deviceCaptureFollows(cmd, jsonOutput)

		var sinceUnixMs *int64
		if cmd.Flags().Changed("since") {
			since, _ := cmd.Flags().GetDuration("since")
			if since <= 0 {
				return fmt.Errorf("--since must be a positive duration, for example 30s")
			}
			if follow {
				return fmt.Errorf("--since requires snapshot mode; pass --no-follow")
			}
			cutoff := time.Now().Add(-since).UnixMilli()
			if cutoff < 0 {
				return fmt.Errorf("--since is too large; pass a duration such as 30s or 5m")
			}
			sinceUnixMs = &cutoff
		}
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			if follow || analytics.FailureClassForError(err) != analytics.FailureClassSessionEnded {
				return err
			}
			target, targetErr := sessionTargetFromCommand(cmd)
			if targetErr != nil || !sessionUUIDPattern.MatchString(target.SessionID) {
				return err
			}
			if sinceUnixMs != nil {
				return fmt.Errorf("session ended; --since requires a live worker. Omit --since to request the entire saved log")
			}
			return showSavedDeviceLogs(cmd, mgr.APIClient(), target.SessionID)
		}

		if sinceUnixMs != nil && session.Platform != "ios" && session.Platform != "android" {
			return fmt.Errorf("--since is only supported for iOS and Android sessions; omit it to read this session's logs")
		}
		intervalStr, _ := cmd.Flags().GetString("interval")
		interval, parseErr := time.ParseDuration(intervalStr)
		if parseErr != nil {
			interval = 2 * time.Second
		}

		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()

		cursor := "0"
		limit := mobileLogPageSize
		if session.Platform == "web" {
			limit = 100
		} else if sinceUnixMs != nil {
			limit = mobileLogWindowPageSize
		}
		if !jsonOutput {
			ui.PrintInfo("Polling session %s (%s)...", sessionDisplayLabel(session), session.Platform)
		}

		linesPrinted := 0
		var pageLinesDropped int64
		for page := 1; ; page++ {
			resp, pollErr := pollLogsWithRetry(ctx, mgr, session, cursor, limit, sinceUnixMs, page > 1)
			if pollErr != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("failed to poll device logs: %w", pollErr)
			}
			hasMore := len(resp.Items) > 0
			if sinceUnixMs != nil {
				if resp.WindowHasMore == nil {
					return fmt.Errorf("this device worker does not support --since; omit the flag or use a session on an updated worker")
				}
				hasMore = *resp.WindowHasMore
				if hasMore && cursor == resp.NextCursor {
					return fmt.Errorf("device log window did not advance; retry the snapshot")
				}
			}
			cursor = resp.NextCursor
			linesPrinted += len(resp.Items)

			if resp.PageLogs != nil && resp.PageLogs.DroppedLines > pageLinesDropped {
				ui.PrintWarning("The page logged faster than the session keeps; %d lines were dropped", resp.PageLogs.DroppedLines-pageLinesDropped)
				pageLinesDropped = resp.PageLogs.DroppedLines
			}
			nothingCaptured := !follow && !hasMore && linesPrinted == 0
			if len(resp.Items) > 0 || nothingCaptured {
				printDeviceLogPage(resp, jsonOutput)
			}

			if !follow {
				if nothingCaptured && !jsonOutput {
					if sinceUnixMs != nil {
						ui.PrintInfo("No timestamped log lines in the requested window")
					} else {
						printNothingCapturedNotice("log lines", resp.CaptureRunning)
					}
				}
				if !hasMore {
					return nil
				}
				if page >= maxNoFollowPages {
					ui.PrintWarning("Stopped after %d log lines because the app was still logging; use --follow to stream continuously", linesPrinted)
					return nil
				}
				continue
			}

			if !resp.CaptureRunning && len(resp.Items) == 0 {
				if !jsonOutput {
					ui.PrintDim("  Capture not running, waiting...")
				}
			}

			select {
			case <-ctx.Done():
				return nil
			case <-time.After(interval):
			}
		}
	},
}

func pollPerfWithRetry(
	ctx context.Context,
	mgr *devicesession.DeviceSessionManager,
	session *devicesession.DeviceSession,
	cursor string,
	limit int,
	passive bool,
) (*devicesession.PerfPollResponse, error) {
	backoffs := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}
	var lastErr error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		resp, err := mgr.PollPerformanceMetricsOnSession(ctx, session, cursor, limit, passive)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if attempt < len(backoffs) {
			ui.PrintDim("  reconnecting...")
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoffs[attempt]):
			}
		}
	}
	return nil, lastErr
}

func pollRequestsWithRetry(
	ctx context.Context,
	poll func() (*devicesession.NetworkPollResponse, error),
) (*devicesession.NetworkPollResponse, error) {
	backoffs := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}
	var lastErr error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		resp, err := poll()
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if attempt < len(backoffs) {
			ui.PrintDim("  reconnecting...")
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoffs[attempt]):
			}
		}
	}
	return nil, lastErr
}

func printNothingCapturedNotice(captureKind string, captureRunning bool) {
	if captureRunning {
		ui.PrintInfo("No %s captured yet", captureKind)
		return
	}
	ui.PrintInfo("No %s captured: capture is not running on this session", captureKind)
}

func pollLogsWithRetry(
	ctx context.Context,
	mgr *devicesession.DeviceSessionManager,
	session *devicesession.DeviceSession,
	cursor string,
	limit int,
	sinceUnixMs *int64,
	passive bool,
) (*devicesession.DeviceLogsPollResponse, error) {
	backoffs := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}
	var lastErr error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		resp, err := mgr.PollDeviceLogsOnSession(ctx, session, cursor, limit, sinceUnixMs, passive)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if attempt < len(backoffs) {
			ui.PrintDim("  reconnecting...")
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoffs[attempt]):
			}
		}
	}
	return nil, lastErr
}

func printPerfHeader(platform string) {
	switch strings.ToLower(platform) {
	case "android":
		fmt.Printf("%-10s  %7s  %10s  %-20s  %s\n", "TIME", "CPU%", "RSS", "SYS MEM", "[samples]")
	case "ios":
		fmt.Printf("%-10s  %7s  %10s  %6s  %s\n", "TIME", "CPU%", "RSS", "FPS", "[samples]")
	default:
		fmt.Printf("%-10s  %7s  %10s  %s\n", "TIME", "CPU%", "RSS", "[samples]")
	}
}

func printPerfSamples(resp *devicesession.PerfPollResponse, platform string) {
	if resp.Summary == nil || len(resp.Items) == 0 {
		return
	}

	ts := time.Now().Format("15:04:05")
	sampleCount := len(resp.Items)

	var cpuStr string
	if resp.Summary.AvgCPUPercent != nil {
		cpuStr = fmt.Sprintf("%.1f%%", *resp.Summary.AvgCPUPercent)
	} else {
		cpuStr = "--"
	}

	var rssStr string
	if resp.Summary.AvgRSSMB != nil {
		cpuStr2 := *resp.Summary.AvgRSSMB
		if cpuStr2 >= 1024 {
			rssStr = fmt.Sprintf("%.1f GB", cpuStr2/1024)
		} else {
			rssStr = fmt.Sprintf("%.1f MB", cpuStr2)
		}
	} else {
		rssStr = "--"
	}

	switch strings.ToLower(platform) {
	case "android":
		sysMemStr := "--"
		last := resp.Items[len(resp.Items)-1]
		if last.MemorySystem != nil {
			totalKB, tok := last.MemorySystem["total_kb"]
			availKB, aok := last.MemorySystem["available_kb"]
			usedPct, pok := last.MemorySystem["used_percent"]
			if tok && aok && pok {
				totalGB := totalKB.(float64) / (1024 * 1024)
				availGB := availKB.(float64) / (1024 * 1024)
				sysMemStr = fmt.Sprintf("%.1f/%.1f GB %.0f%%", availGB, totalGB, usedPct.(float64))
			}
		}
		fmt.Printf("%-10s  %7s  %10s  %-20s  [%d]\n", ts, cpuStr, rssStr, sysMemStr, sampleCount)

	case "ios":
		fpsStr := "--"
		if resp.Summary.AvgFPS != nil {
			fpsStr = fmt.Sprintf("%.1f", *resp.Summary.AvgFPS)
		}
		fmt.Printf("%-10s  %7s  %10s  %6s  [%d]\n", ts, cpuStr, rssStr, fpsStr, sampleCount)

	default:
		fmt.Printf("%-10s  %7s  %10s  [%d]\n", ts, cpuStr, rssStr, sampleCount)
	}
}

func printRequestsHeader() {
	fmt.Printf("%-8s  %-6s  %-6s  %-8s  %-8s  %-7s  %s\n", "START", "METHOD", "STATUS", "DUR", "SIZE", "TYPE", "URL")
}

func printWebRequestEntries(entries []api.RuntimeLiveSummary) {
	for _, entry := range entries {
		status := "-"
		if entry.StatusCode != nil {
			status = strconv.Itoa(*entry.StatusCode)
		}
		method := "-"
		if entry.Method != nil {
			method = *entry.Method
		}
		url := ""
		if entry.URLOrigin != nil {
			url = *entry.URLOrigin
		}
		if entry.RouteTemplate != nil {
			url += *entry.RouteTemplate
		} else if entry.RoutePattern != nil {
			url += *entry.RoutePattern
		}
		fmt.Printf("%-7s  %-6s  %-10s  %s\n", ui.CleanTerminalCell(method), ui.CleanTerminalCell(status), ui.CleanTerminalCell(entry.Outcome), ui.CleanTerminalCell(truncateLiveRequestURL(url, 96)))
	}
}

func printRequestItems(resp *devicesession.NetworkPollResponse) {
	for _, item := range resp.Items {
		status := liveRequestStatus(item)
		dur := fmt.Sprintf("%.0fms", item.DurationMs)
		size := formatLiveRequestBytes(item.ResponseBodySize)
		reqType := classifyLiveRequestType(item)
		url := truncateLiveRequestURL(item.URL, 72)
		fmt.Printf(
			"%-8s  %-6s  %-6s  %-8s  %-8s  %-7s  %s\n",
			ui.CleanTerminalCell(formatLiveRequestStart(item)),
			ui.CleanTerminalCell(truncatePrefix(strings.ToUpper(item.Method), 6)),
			ui.CleanTerminalCell(status),
			dur,
			size,
			ui.CleanTerminalCell(reqType),
			ui.CleanTerminalCell(url),
		)
	}
}

func formatLiveRequestStart(item devicesession.LiveNetworkRequestItem) string {
	offset := item.StartTimeS
	if item.VideoRelativeS != nil {
		offset = *item.VideoRelativeS
	}
	return fmt.Sprintf("+%.1fs", offset)
}

func liveRequestStatus(item devicesession.LiveNetworkRequestItem) string {
	if item.Error != nil && strings.TrimSpace(*item.Error) != "" {
		return "ERR"
	}
	if item.StatusCode == 0 {
		return "--"
	}
	return fmt.Sprintf("%d", item.StatusCode)
}

func formatLiveRequestBytes(bytes int) string {
	if bytes <= 0 {
		return "0B"
	}
	if bytes < 1024 {
		return fmt.Sprintf("%dB", bytes)
	}
	if bytes < 1024*1024 {
		return fmt.Sprintf("%.1fKB", float64(bytes)/1024)
	}
	return fmt.Sprintf("%.1fMB", float64(bytes)/(1024*1024))
}

func classifyLiveRequestType(item devicesession.LiveNetworkRequestItem) string {
	if item.IsAuth {
		return "auth"
	}
	ct := ""
	if item.ContentType != nil {
		ct = strings.ToLower(strings.TrimSpace(*item.ContentType))
	}
	urlLower := strings.ToLower(item.URL)
	switch {
	case strings.Contains(ct, "json"), strings.Contains(ct, "xml"), strings.Contains(ct, "grpc"):
		return "api"
	case strings.HasPrefix(ct, "image/"), strings.Contains(urlLower, ".png"), strings.Contains(urlLower, ".jpg"), strings.Contains(urlLower, ".jpeg"), strings.Contains(urlLower, ".gif"), strings.Contains(urlLower, ".webp"), strings.Contains(urlLower, ".svg"):
		return "img"
	case strings.Contains(ct, "javascript"), strings.Contains(urlLower, ".js"):
		return "script"
	case strings.Contains(ct, "css"), strings.Contains(urlLower, ".css"):
		return "css"
	case strings.Contains(ct, "font"), strings.Contains(urlLower, ".woff"), strings.Contains(urlLower, ".woff2"), strings.Contains(urlLower, ".ttf"), strings.Contains(urlLower, ".otf"):
		return "font"
	case strings.HasPrefix(ct, "video/"), strings.HasPrefix(ct, "audio/"):
		return "media"
	case strings.Contains(ct, "html"):
		return "doc"
	case strings.HasPrefix(strings.ToLower(item.Method), "ws"):
		return "ws"
	default:
		return "other"
	}
}

func truncateLiveRequestURL(s string, max int) string {
	if max <= 0 || s == "" {
		return ""
	}
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}

func init() {
	// Session targeting (-s / --session-id) for all action commands.
	sessionFlag := registerSessionTargetFlags

	// Start
	deviceStartCmd.Flags().String("platform", "", "Platform: ios, android, or web (inferred from --app-id or --build-version-id when omitted)")
	deviceStartCmd.Flags().String("app", "", "App name or ID (alias for --app-id); required for Web")
	deviceStartCmd.Flags().String("url", "", "Create or reuse a URL build for this website before starting Web, such as example.com; on --app, or without one on the Web app named after the URL's host")
	deviceStartCmd.Flags().String("commit", "", "Commit SHA identity for --url on platform web")
	deviceStartCmd.Flags().String("viewport", "1280x800", "Web viewport WIDTH or WIDTHxHEIGHT (width 320–3840, height 240–2160); a bare width uses height 800")
	deviceStartCmd.Flags().String("browser", "chrome", "Web browser: chrome, or safari inside a Mac computer (--computer)")
	deviceStartCmd.Flags().String("cookies-file", "", "Web only: Playwright storage state or a JSON array of cookies the browser holds before it opens the app")
	deviceStartCmd.Flags().Int("timeout", 900, "Idle timeout in seconds; when omitted, the project's session idle timeout, else 600 on Web and 900 on Android and iOS")
	deviceStartCmd.Flags().Bool("open", true, "Open viewer in browser after device is ready")
	deviceStartCmd.Flags().Bool("no-open", false, "Do not open the viewer in a browser (same as --open=false; wins over --open)")
	deviceStartCmd.Flags().String("app-id", "", "App ID to resolve using the selected branch's default build")
	deviceStartCmd.Flags().String("branch", "", "Revyl branch (default: Git branch when enabled in app settings, else app default)")
	deviceStartCmd.Flags().String("build-selection", "", "inherit (Automatic), latest (ignore the branch pin), or pinned with --build-version-id")
	deviceStartCmd.Flags().Bool(allBranchesFlagName, false, allBranchesFlagUsage)
	deviceStartCmd.Flags().String("build-version-id", "", "Build version ID to install")
	deviceStartCmd.Flags().String("file", "", "Build file on this machine to upload and start with (.apk, simulator .app or .app.zip)")
	deviceStartCmd.Flags().String("app-url", "", "Direct app artifact URL (.apk/.ipa/.zip)")
	deviceStartCmd.Flags().String("app-link", "", "Deep link to launch after app start (replaces the session profile's deep link)")
	deviceStartCmd.Flags().String("session-profile", "", sessionProfileFlagUsage)
	deviceStartCmd.Flags().StringArray("launch-var", nil, "Org launch variable key or ID to apply to a raw session (repeatable)")
	deviceStartCmd.Flags().StringArray("launch-arg-set", nil, "Stored iOS argument-set name or ID to apply (repeatable)")
	deviceStartCmd.Flags().StringArray("launch-arg", nil, "Inline non-secret iOS app argument token (repeatable; order preserved)")
	deviceStartCmd.Flags().Bool("no-inherited-launch-vars", false, "Ignore REVYL_INHERITED_LAUNCH_ENV_VAR_IDS entirely; explicit launch variables still apply")
	deviceStartCmd.Flags().StringArray("launch-env", nil, "Inline launch environment variable as KEY=VALUE applied to the app launch (repeatable; overrides --launch-var). NAME alone sends the local environment variable NAME as a secret, which reports record by key only")
	deviceStartCmd.Flags().String("locale", "", "Initial device locale identifier (e.g. en_US, fr_FR)")
	deviceStartCmd.Flags().String("orientation", "", "Initial device orientation (portrait or landscape)")
	deviceStartCmd.Flags().String("font-size", "", startFontSizeFlagUsage)
	deviceStartCmd.Flags().String("appearance", "", "Initial appearance on an iOS simulator, Android emulator or Chrome web session (light or dark)")
	deviceStartCmd.Flags().Bool("bold-text", false, "Start an Android 12 (API 31) or later emulator with bold text on; iOS simulators refuse it")
	deviceStartCmd.Flags().Bool("reduce-motion", false, "Start an Android emulator with animations removed (all three animation scales at 0), or a Chrome web session with prefers-reduced-motion: reduce; iOS simulators refuse it")
	deviceStartCmd.Flags().Int("zoom", 100, "Start a Chrome web session at this browser zoom percent, from 100 to 400; the page lays out at the viewport divided by the zoom")
	deviceStartCmd.Flags().String("display-size", "", "Initial Android display size, one of Android's own steps: small, default, large or largest; iOS simulators refuse it")
	deviceStartCmd.Flags().Bool("increase-contrast", false, "Start with Increase Contrast on an iOS simulator, or high contrast text on an Android emulator")
	deviceStartCmd.Flags().String("fold-state", "", "Start a foldable iPhone Duo folded or unfolded, before the app launches (folded or unfolded)")
	deviceStartCmd.Flags().Bool(diagnosticsmode.FastFlagName, false, "Start sooner without hardware metrics, network traffic, app data state or runtime diagnostics; keeps the video, step timeline and device logs. iOS simulators only (diagnostics mode fast)")
	deviceStartCmd.Flags().Bool("json", false, "Output as JSON")
	deviceStartCmd.Flags().Bool("device", false, "Interactively select device model and OS version")
	deviceStartCmd.Flags().String("device-model", "", "Target device model (e.g. \"iPhone 16\")")
	deviceStartCmd.Flags().String("os-version", "", "Target OS version (e.g. \"iOS 18.5\"); defaults to the Android default runtime when --device-model runs it, otherwise the newest runtime it supports")
	deviceStartCmd.Flags().String("device-name", "", "Named device preset (e.g. \"revyl-android-phone\", \"revyl-ios-iphone\")")
	deviceStartCmd.Flags().String("computer", "", "Run inside a computer, by ID or persistent computer name (default: REVYL_COMPUTER_ID); use none for a standalone device")
	deviceStartCmd.Flags().String("inference", "", "local: an iOS or Web session inside a computer finds tap points and checks validations on the computer's own model first, falling back to Revyl's hosted model")

	// Stop
	deviceStopCmd.Flags().Bool("json", false, "Output as JSON")
	deviceStopCmd.Flags().Bool("all", false, "Stop every session started or selected in this directory")
	deviceStopCmd.Flags().Bool("wait", false, "Wait up to 30 seconds for each stopped session to settle and release its device")
	sessionFlag(deviceStopCmd)

	// Screenshot
	deviceScreenshotCmd.Flags().String("out", "", "Output file path")
	deviceScreenshotCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceScreenshotCmd)

	// Hierarchy
	deviceHierarchyCmd.Flags().String("out", "", "Output file path (write raw hierarchy to file)")
	deviceHierarchyCmd.Flags().Bool("json", false, "Wrap output in a JSON envelope")
	sessionFlag(deviceHierarchyCmd)

	// Tap
	deviceTapCmd.Flags().String("target", "", "Element description (grounded)")
	deviceTapCmd.Flags().Int("x", 0, deviceXUsage)
	deviceTapCmd.Flags().Int("y", 0, deviceYUsage)
	deviceTapCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceTapCmd)

	// Double Tap
	deviceDoubleTapCmd.Flags().String("target", "", "Element description (grounded)")
	deviceDoubleTapCmd.Flags().Int("x", 0, deviceXUsage)
	deviceDoubleTapCmd.Flags().Int("y", 0, deviceYUsage)
	deviceDoubleTapCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceDoubleTapCmd)

	// Long Press
	deviceLongPressCmd.Flags().String("target", "", "Element description (grounded)")
	deviceLongPressCmd.Flags().Int("x", 0, deviceXUsage)
	deviceLongPressCmd.Flags().Int("y", 0, deviceYUsage)
	deviceLongPressCmd.Flags().Int("duration", 1500, "Press duration in ms")
	deviceLongPressCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceLongPressCmd)

	// Type
	deviceTypeCmd.Flags().String("target", "", "Element description (grounded)")
	deviceTypeCmd.Flags().Int("x", 0, deviceXUsage)
	deviceTypeCmd.Flags().Int("y", 0, deviceYUsage)
	deviceTypeCmd.Flags().String("text", "", "Text to type (mutually exclusive with --text-env)")
	deviceTypeCmd.Flags().String("text-env", "", "Local environment variable name containing text to type; never pass its value. On web sessions, only types into a focused password field")
	deviceTypeCmd.Flags().Bool("clear-first", true, "Clear field before typing")
	deviceTypeCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceTypeCmd)

	// Swipe
	deviceSwipeCmd.Flags().String("target", "", "Element description (grounded)")
	deviceSwipeCmd.Flags().Int("x", 0, deviceXUsage)
	deviceSwipeCmd.Flags().Int("y", 0, deviceYUsage)
	deviceSwipeCmd.Flags().String("direction", "", "Direction the finger moves as you see the screen, even while it is turned sideways: up, down, left, right (required)")
	deviceSwipeCmd.Flags().Int("duration", 500, "Swipe duration in ms")
	deviceSwipeCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceSwipeCmd)

	// Drag
	deviceDragCmd.Flags().Int("start-x", 0, "Starting X coordinate")
	deviceDragCmd.Flags().Int("start-y", 0, "Starting Y coordinate")
	deviceDragCmd.Flags().Int("end-x", 0, "Ending X coordinate")
	deviceDragCmd.Flags().Int("end-y", 0, "Ending Y coordinate")
	deviceDragCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceDragCmd)

	// Wait
	deviceWaitCmd.Flags().Int("duration-ms", 1000, "Wait duration in milliseconds")
	deviceWaitCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceWaitCmd)

	// Pinch
	devicePinchCmd.Flags().String("target", "", "Element description (grounded)")
	devicePinchCmd.Flags().Int("x", 0, deviceXUsage)
	devicePinchCmd.Flags().Int("y", 0, deviceYUsage)
	devicePinchCmd.Flags().Float64("scale", 2.0, "Zoom scale (>1 zoom in, <1 zoom out)")
	devicePinchCmd.Flags().Int("duration", 300, "Pinch duration in ms")
	devicePinchCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(devicePinchCmd)

	// Clear Text
	deviceClearTextCmd.Flags().String("target", "", "Element description (grounded)")
	deviceClearTextCmd.Flags().Int("x", 0, deviceXUsage)
	deviceClearTextCmd.Flags().Int("y", 0, deviceYUsage)
	deviceClearTextCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceClearTextCmd)

	// Back
	deviceBackCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceBackCmd)

	// Key
	deviceKeyCmd.Flags().String("key", "", "Key or chord (Escape, Tab, ArrowLeft, Meta+K); physical iPhones support only ENTER/BACKSPACE")
	deviceKeyCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceKeyCmd)

	// Shake
	deviceShakeCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceShakeCmd)

	// Install
	deviceInstallCmd.Flags().String("app-id", "", "App ID to resolve using the selected branch's default build")
	deviceInstallCmd.Flags().String("branch", "", "Revyl branch (default: Git branch when enabled in app settings, else app default)")
	deviceInstallCmd.Flags().String("build-selection", "", "inherit (Automatic), latest (ignore the branch pin), or pinned with --build-version-id")
	deviceInstallCmd.Flags().Bool(allBranchesFlagName, false, allBranchesFlagUsage)
	deviceInstallCmd.Flags().String("build-version-id", "", "Build version ID from a previous upload; download URL is resolved automatically")
	deviceInstallCmd.Flags().String("file", "", "Build file on this machine to upload and install (.apk, simulator .app or .app.zip)")
	deviceInstallCmd.Flags().String("app-url", "", "URL to download app from (.apk or .ipa)")
	deviceInstallCmd.Flags().String("bundle-id", "", "Bundle ID (optional, auto-detected)")
	deviceInstallCmd.Flags().Bool("clean", false, "Uninstall the app first so it starts with fresh data")
	deviceInstallCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceInstallCmd)

	deviceUninstallCmd.Flags().String("bundle-id", "", "App bundle ID to uninstall (default: the app this session installed)")
	deviceUninstallCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceUninstallCmd)

	// Launch
	deviceLaunchCmd.Flags().String("bundle-id", "", "App bundle ID to launch (default: the app this session installed)")
	deviceLaunchCmd.Flags().StringArray("launch-env", nil, "Launch environment variable as KEY=VALUE for this launch only, merged over the session's (repeatable). NAME alone sends the local environment variable NAME as a secret")
	deviceLaunchCmd.Flags().StringArray("launch-arg", nil, "Non-secret iOS app argument token for this launch only, appended after the session's (repeatable; order preserved)")
	deviceLaunchCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceLaunchCmd)

	// Home
	deviceHomeCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceHomeCmd)

	// Kill App
	deviceKillAppCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceKillAppCmd)

	// Open App
	deviceOpenAppCmd.Flags().String("app", "", "App name (e.g. settings, safari) or raw bundle ID (required)")
	deviceOpenAppCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceOpenAppCmd)

	// Navigate
	deviceNavigateCmd.Flags().String("url", "", "URL or deep link to open (required)")
	deviceNavigateCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceNavigateCmd)

	// Set Location
	deviceSetLocationCmd.Flags().Float64("lat", 0, "Latitude (-90 to 90, required)")
	deviceSetLocationCmd.Flags().Float64("lon", 0, "Longitude (-180 to 180, required)")
	deviceSetLocationCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceSetLocationCmd)

	// Download File
	deviceDownloadFileCmd.Flags().String("url", "", "URL to download from (required)")
	deviceDownloadFileCmd.Flags().String("filename", "", "Optional destination filename on the device")
	deviceDownloadFileCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceDownloadFileCmd)

	// Live high-level steps
	deviceInstructionCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceInstructionCmd)

	deviceValidationCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceValidationCmd)

	deviceExtractCmd.Flags().String("variable-name", "", "Optional variable name to store extracted data under")
	deviceExtractCmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if strings.HasPrefix(err.Error(), "unknown flag: ") {
			return fmt.Errorf("%w; say what to extract as the argument, for example: revyl device extract \"the order total\"", err)
		}
		return err
	})
	deviceExtractCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceExtractCmd)

	deviceCodeExecutionCmd.Flags().Bool("json", false, "Output as JSON")
	deviceCodeExecutionCmd.Flags().String("file", "", "Run code from a local file (creates ephemeral script)")
	deviceCodeExecutionCmd.Flags().String("code", "", "Run inline code string (creates ephemeral script)")
	deviceCodeExecutionCmd.Flags().String("runtime", "python", "Script runtime for --file/--code (python, javascript, typescript, bash)")
	deviceCodeExecutionCmd.Flags().String("variable-name", "", "Optional variable name to store code execution stdout under")
	sessionFlag(deviceCodeExecutionCmd)

	deviceLocalVarSetCmd.Flags().String("variable-name", "", "Runtime local variable name")
	deviceLocalVarSetCmd.Flags().String("value", "", "Runtime local variable value")
	deviceLocalVarSetCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceLocalVarSetCmd)

	deviceLocalVarGetCmd.Flags().String("variable-name", "", "Runtime local variable name")
	deviceLocalVarGetCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceLocalVarGetCmd)

	deviceLocalVarListCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceLocalVarListCmd)

	deviceLocalVarDeleteCmd.Flags().String("variable-name", "", "Runtime local variable name")
	deviceLocalVarDeleteCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceLocalVarDeleteCmd)

	// Info
	deviceInfoCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceInfoCmd)

	// Doctor
	deviceDoctorCmd.Flags().Bool("json", false, "Output as JSON")
	sessionFlag(deviceDoctorCmd)

	// List
	deviceListCmd.Flags().Bool("json", false, "Output as JSON")

	// Targets
	deviceTargetsCmd.Flags().String("platform", "", "Filter to a specific platform (ios or android)")
	deviceTargetsCmd.Flags().Bool("json", false, "Output as JSON")

	// History
	deviceHistoryCmd.Flags().Int("offset", 0, "Sessions to skip after server-side filtering")
	deviceHistoryCmd.Flags().String("app", "", "Exact app UUID; includes Explore sessions")
	deviceHistoryCmd.Flags().String("build", "", "Exact build UUID")
	deviceHistoryCmd.Flags().String("from", "", "Inclusive creation timestamp (RFC3339)")
	deviceHistoryCmd.Flags().String("to", "", "Exclusive creation timestamp (RFC3339)")
	deviceHistoryCmd.Flags().String("source", "", "Session source: explore, ui, cli, api, ci_cd, workflow")
	deviceHistoryCmd.Flags().String("status", "", "Session status; defaults to terminal sessions; all includes every status; running selects active sessions")
	deviceHistoryCmd.Flags().String("platform", "", "Platform: ios, android, or web")
	deviceHistoryCmd.Flags().String("app-id", "", "Filter session history to an app")
	deviceHistoryCmd.Flags().String("branch", "", "Filter history to runs that used this branch for their tests from Git or for their Revyl build")
	deviceHistoryCmd.Flags().String("git-commit-sha", "", "Filter history to runs whose test definition came from this exact lowercase hexadecimal Git commit SHA")
	deviceHistoryCmd.MarkFlagsMutuallyExclusive("app", "app-id")
	deviceHistoryCmd.Flags().Int("limit", 20, "Maximum number of sessions to show")
	deviceHistoryCmd.Flags().Bool("json", false, "Output as JSON")

	// Register subcommands
	deviceCmd.AddCommand(deviceStartCmd)
	deviceCmd.AddCommand(deviceStopCmd)
	deviceCmd.AddCommand(deviceScreenshotCmd)
	deviceCmd.AddCommand(deviceHierarchyCmd)
	deviceCmd.AddCommand(deviceTapCmd)
	deviceCmd.AddCommand(deviceDoubleTapCmd)
	deviceCmd.AddCommand(deviceLongPressCmd)
	deviceCmd.AddCommand(deviceTypeCmd)
	deviceCmd.AddCommand(deviceSwipeCmd)
	deviceCmd.AddCommand(deviceDragCmd)
	deviceCmd.AddCommand(deviceWaitCmd)
	deviceCmd.AddCommand(devicePinchCmd)
	deviceCmd.AddCommand(deviceClearTextCmd)
	deviceCmd.AddCommand(deviceBackCmd)
	deviceCmd.AddCommand(deviceKeyCmd)
	deviceCmd.AddCommand(deviceShakeCmd)
	deviceCmd.AddCommand(deviceInstallCmd)
	deviceCmd.AddCommand(deviceUninstallCmd)
	deviceCmd.AddCommand(deviceLaunchCmd)
	deviceCmd.AddCommand(deviceHomeCmd)
	deviceCmd.AddCommand(deviceKillAppCmd)
	deviceCmd.AddCommand(deviceOpenAppCmd)
	deviceCmd.AddCommand(deviceNavigateCmd)
	deviceCmd.AddCommand(deviceSetLocationCmd)
	deviceCmd.AddCommand(deviceDownloadFileCmd)
	deviceCmd.AddCommand(deviceInstructionCmd)
	deviceCmd.AddCommand(deviceValidationCmd)
	deviceCmd.AddCommand(deviceExtractCmd)
	deviceCmd.AddCommand(deviceCodeExecutionCmd)
	deviceLocalVarCmd.AddCommand(deviceLocalVarSetCmd)
	deviceLocalVarCmd.AddCommand(deviceLocalVarGetCmd)
	deviceLocalVarCmd.AddCommand(deviceLocalVarListCmd)
	deviceLocalVarCmd.AddCommand(deviceLocalVarDeleteCmd)
	deviceCmd.AddCommand(deviceLocalVarCmd)
	deviceCmd.AddCommand(deviceInfoCmd)
	deviceCmd.AddCommand(deviceDoctorCmd)
	deviceCmd.AddCommand(deviceListCmd)
	deviceCmd.AddCommand(deviceUseCmd)
	deviceCmd.AddCommand(deviceAttachCmd)
	deviceCmd.AddCommand(deviceReportCmd)
	sessionFlag(deviceReportCmd)
	deviceReportCmd.Flags().Bool("json", false, "Output as JSON")
	deviceReportCmd.Flags().Bool("no-steps", false, "Read report summary without step details; launch_start_settings stays")
	deviceReportCmd.Flags().Bool("no-actions", false, "Read step outcomes without individual action payloads")
	deviceReportCmd.Flags().String("artifact", "", "Artifact to fetch: perf, network, or trace")
	deviceReportCmd.Flags().Bool("download", false, "Download the selected artifact to a local file")
	deviceReportCmd.Flags().String("output", "", "Local output path for --download (defaults to a sensible filename)")
	deviceCmd.AddCommand(deviceTargetsCmd)
	deviceCmd.AddCommand(deviceHistoryCmd)

	for _, cmd := range []*cobra.Command{devicePerfCmd, deviceRequestsCmd, deviceLogsCmd} {
		deviceCmd.AddCommand(cmd)
		sessionFlag(cmd)
		cmd.Flags().BoolP("follow", "f", false, "Poll continuously (default when stdout is a terminal without --json)")
		cmd.Flags().Bool("no-follow", false, "Take a snapshot and exit")
		cmd.Flags().String("interval", "2s", "Poll interval (e.g. 1s, 500ms)")
		cmd.Flags().Bool("json", false, "Output raw JSON per poll; add --follow to stream")
	}
	deviceLogsCmd.Flags().Duration("since", 0, "Only include iOS or Android log lines from this duration (e.g. 30s); snapshot mode only")

	devicePushCmd.Flags().String("title", "", "Notification title")
	devicePushCmd.Flags().String("body", "", "Notification body")
	devicePushCmd.Flags().Int("badge", 0, "Badge count")
	devicePushCmd.PersistentFlags().String("bundle-id", "", "Target app bundle id")
	devicePushCmd.PersistentFlags().Bool("json", false, "Output as JSON")
	sessionFlag(devicePushCmd)
	sessionFlag(devicePushApnsCmd)
	devicePushCmd.AddCommand(devicePushApnsCmd)
	deviceCmd.AddCommand(devicePushCmd)
}

// resolveDeviceOSVersion validates --device-model and --os-version against the
// device-target catalog. Without --os-version it uses the runtime
// ResolveRuntime picks for the model and announces the choice.
func resolveDeviceOSVersion(cmd *cobra.Command, catalog *devicetargets.Catalog, platform, model, osVersion string) (string, error) {
	runtime, reason, err := catalog.ResolveRuntime(platform, model, osVersion)
	if err != nil || reason == devicetargets.RuntimeNamed {
		return runtime, err
	}
	why := "the newest runtime it supports"
	if reason == devicetargets.DefaultRuntimeForModel {
		why = "the default Android runtime"
	}
	ui.PrintInfo("Using %s for --device-model %q (%s). Pass --os-version to choose another.", runtime, model, why)
	recordAppliedDefault(cmd, appliedDefault{Flag: "os-version", Value: runtime, Reason: string(reason)})
	return runtime, nil
}

func reportDeviceReadiness(cmd *cobra.Command, session *devicesession.DeviceSession, readyMessage string) {
	if session.DeviceConnectionConfirmed() {
		ui.PrintSuccess("%s", readyMessage)
		return
	}
	cmdPrefix := deviceCommandPrefix(cmd)
	ui.PrintWarning(
		"Session %s was accepted, but its device is not confirmed connected yet; commands can fail until it attaches. Check with '%s device list' or stop it with '%s device stop -s %d'.",
		session.SessionID, cmdPrefix, cmdPrefix, session.Index,
	)
}
