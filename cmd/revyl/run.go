// Package main provides run commands for executing tests and workflows.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/agentinfo"
	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/billingstatus"
	"github.com/revyl/cli/internal/buildselection"
	"github.com/revyl/cli/internal/checkoutdefinitions"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/devicetargets"
	"github.com/revyl/cli/internal/diagnosticsmode"
	"github.com/revyl/cli/internal/execution"
	"github.com/revyl/cli/internal/launchenv"
	"github.com/revyl/cli/internal/sessionprofile"
	"github.com/revyl/cli/internal/sse"
	"github.com/revyl/cli/internal/ui"
)

var (
	runRetries                    int
	runBranchName                 string
	runBuildSelection             string
	runAllBranches                bool
	runWorkflowIOSBuildID         string
	runWorkflowAndroidBuildID     string
	runBuildID                    string
	runNoWait                     bool
	runOpen                       bool
	runNoOpen                     bool
	runTimeout                    int
	runOutputJSON                 bool
	runGitHubActions              bool
	runVerbose                    bool
	runTestBuild                  bool
	runTestProfile                string
	runTestPlatform               string
	runWorkflowBuild              bool
	runWorkflowProfile            string
	runWorkflowPlatform           string
	runWorkflowIOSAppID           string
	runWorkflowAndroidAppID       string
	runWorkflowIOSBuild           string
	runWorkflowAndroidBuild       string
	runLocation                   string
	runDeviceSelect               bool
	runDeviceModel                string
	runOsVersion                  string
	runOrientation                string
	runFailFast                   bool
	runFastDiagnostics            bool
	runLaunchEnv                  []string
	runLaunchVars                 []string
	runLaunchArgSets              []string
	runLaunchArguments            []string
	runCookiesFile                string
	runSessionProfile             string
	runWorkflowSessionProfiles    []string
	runDisableInheritedLaunchVars bool
	runVars                       []string
	runFromCheckout               bool
)

const (
	minRetries = execution.MinRetries
	maxRetries = execution.MaxRetries
)

const (
	runCancelRequestTimeout = 10 * time.Second
	runForceExitCode        = 130
)

const workflowBuildVersionValidationMaxPages = 500

// headlessCloudEnvironmentSignal is the provider-neutral Revyl Cloud process marker.
const headlessCloudEnvironmentSignal = "REVYL_HEADLESS_CLOUD"

var runInterruptExit = os.Exit
var runTestExecution = execution.RunTest
var runWorkflowExecution = execution.RunWorkflow
var runOpenBrowserFn = ui.OpenBrowser
var runReportBrowserSupportedFn = runReportBrowserSupported

func warnDeprecatedWholeTestRetries(cmd *cobra.Command) {
	if cmd.Flags().Changed("retries") {
		fmt.Fprintln(cmd.ErrOrStderr(), "Whole-test retries are no longer supported; each test runs once")
	}
}

// resolveRunOpen determines whether a completed report should auto-open.
// Reports open by default only for blocking runs a person started at a
// terminal. Explicit --no-open wins over --open, and machine/headless
// invocations never open.
func resolveRunOpen(cmd *cobra.Command, flagValue bool) bool {
	if runNoWait || runOutputJSON || runGitHubActions || !runReportBrowserSupportedFn() {
		return false
	}
	if runNoOpen {
		return false
	}
	if cmd != nil && cmd.Flags().Changed("open") {
		return flagValue
	}
	return browserOpensUnasked()
}

// browserOpensUnasked reports whether a command may open a browser its caller
// did not ask for with --open: only for a person at a terminal that can show
// one, never for a coding agent, CI or a headless machine.
func browserOpensUnasked() bool {
	return runReportBrowserSupportedFn() && agentinfo.Detect().Name == ""
}

func runReportBrowserSupported() bool {
	if !ui.IsInputTTY() || os.Getenv(headlessCloudEnvironmentSignal) == "1" || os.Getenv("CI") != "" || os.Getenv("SSH_CONNECTION") != "" {
		return false
	}
	if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return false
	}
	return true
}

func openCompletedRunReport(reportURL string) {
	reportURL = strings.TrimSpace(reportURL)
	if reportURL == "" {
		return
	}
	ui.PrintInfo("Opening report in browser...")
	if err := runOpenBrowserFn(reportURL); err != nil {
		ui.PrintWarning("Could not open browser: %v", err)
	}
}

// resolveRunTimeout determines the effective test/workflow execution timeout.
// Project defaults.timeout is reserved for CLI/device session timeouts.
func resolveRunTimeout(cmd *cobra.Command, cfg *config.ProjectConfig, flagValue int) int {
	return flagValue
}

// resolveRunTestProjectContext returns canonical local context when a named test
// may refer to project YAML. Explicit UUIDs and exact server-name runs remain
// genuinely configless, but a present malformed or legacy config fails closed.
func resolveRunTestProjectContext(cwd, nameOrID string) (*config.ProjectContext, error) {
	if looksLikeUUID(nameOrID) {
		return nil, nil
	}

	project, err := config.ResolveProjectContext(cwd, "")
	if err == nil {
		return project, nil
	}
	var configErr *config.ConfigError
	if errors.As(err, &configErr) && (configErr.Code == "git_worktree_unavailable" || configErr.Code == "config_not_found") {
		return nil, nil
	}
	return nil, actionableLocalConfigError(err)
}

type runInterruptState struct {
	taskIDMu  sync.RWMutex
	taskID    string
	cancelled atomic.Bool
}

func newRunInterruptState() *runInterruptState {
	return &runInterruptState{}
}

func (s *runInterruptState) SetTaskID(id string) {
	s.taskIDMu.Lock()
	s.taskID = strings.TrimSpace(id)
	s.taskIDMu.Unlock()
}

func (s *runInterruptState) TaskID() string {
	s.taskIDMu.RLock()
	defer s.taskIDMu.RUnlock()
	return s.taskID
}

func (s *runInterruptState) MarkCancelled() {
	s.cancelled.Store(true)
}

func (s *runInterruptState) Cancelled() bool {
	return s.cancelled.Load()
}

type runInterruptOptions struct {
	nounLower     string
	nounTitle     string
	requestCancel func(context.Context, string) error
	exitFunc      func(int)
}

func startRunInterruptHandler(
	ctx context.Context,
	cancel context.CancelFunc,
	sigChan <-chan os.Signal,
	state *runInterruptState,
	opts runInterruptOptions,
) func() {
	if state == nil {
		state = newRunInterruptState()
	}

	exitFunc := opts.exitFunc
	if exitFunc == nil {
		exitFunc = runInterruptExit
	}

	stopCh := make(chan struct{})
	var stopOnce sync.Once

	go func() {
		ctxDone := ctx.Done()
		interruptCount := 0
		for {
			select {
			case <-stopCh:
				return
			case <-ctxDone:
				// After first interrupt we intentionally keep listening for a second
				// interrupt to allow immediate force-exit while cancellation propagates.
				if state.Cancelled() {
					ctxDone = nil
					continue
				}
				return
			case _, ok := <-sigChan:
				if !ok {
					return
				}

				interruptCount++
				if interruptCount == 1 {
					ui.StopSpinner()
					ui.Println()
					ui.PrintWarning("Cancelling %s... (^C again to force-exit)", opts.nounLower)
					state.MarkCancelled()
					cancel()

					taskID := state.TaskID()
					if taskID != "" && opts.requestCancel != nil {
						go func(taskID string) {
							cancelCtx, cancelFn := context.WithTimeout(context.Background(), runCancelRequestTimeout)
							defer cancelFn()

							if err := opts.requestCancel(cancelCtx, taskID); err != nil {
								ui.PrintError("Failed to cancel %s: %v", opts.nounLower, err)
								return
							}
							ui.PrintInfo("%s cancellation requested", opts.nounTitle)
						}(taskID)
					}
					continue
				}

				ui.Println()
				ui.PrintWarning("Force exiting %s...", opts.nounLower)
				exitFunc(runForceExitCode)
				return
			}
		}
	}()

	return func() {
		stopOnce.Do(func() {
			close(stopCh)
		})
	}
}

// runTestExec executes a test using the shared execution package.
//
// Parameters:
//   - cmd: The cobra command being executed
//   - args: Command line arguments (test name or ID)
//
// Returns:
//   - error: Any error that occurred, or nil on success
func runTestExec(cmd *cobra.Command, args []string) error {
	warnDeprecatedWholeTestRetries(cmd)
	if strings.TrimSpace(runTestProfile) != "" && !runTestBuild {
		return fmt.Errorf("--build-profile requires --build")
	}
	if strings.TrimSpace(runTestPlatform) != "" && !runTestBuild {
		return fmt.Errorf("--platform requires --build")
	}
	buildSelection, err := resolveCommandAllBranchesSelection(cmd, runBuildSelection, "branch", "build-id", "build")
	if err != nil {
		return err
	}
	if runTestBuild && buildSelection != "" {
		return fmt.Errorf("--build cannot be used with --build-selection; the uploaded build is used exactly")
	}
	if runTestBuild && strings.TrimSpace(runBuildID) != "" {
		return fmt.Errorf("--build cannot be used with --build-id")
	}

	if err := execution.ValidateRuntimeBuildSelection("", runBranchName, buildSelection, runBuildID); err != nil {
		return err
	}

	// Honor global --json (root persistent) and local --json
	if v, _ := cmd.Flags().GetBool("json"); v {
		runOutputJSON = true
	}
	if v, _ := cmd.Root().PersistentFlags().GetBool("json"); v {
		runOutputJSON = true
	}
	testNameOrID := args[0]
	detectGitBranch := runBranchName == "" && runBuildID == "" && !runTestBuild && api.BuildSelectionMode(buildSelection) != api.BuildSelectionModeLatestAllBranches
	cwd := ""
	if !looksLikeUUID(testNameOrID) || runTestBuild || detectGitBranch {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("get current directory: %w", err)
		}
	}
	project, err := resolveRunTestProjectContext(cwd, testNameOrID)
	if err != nil {
		ui.PrintError("%v", err)
		return err
	}
	checkoutProject, err := resolveCheckoutProject(cmd)
	if err != nil {
		ui.PrintError("%v", err)
		return err
	}
	effectiveOpen := resolveRunOpen(cmd, runOpen)
	effectiveTimeout := resolveRunTimeout(cmd, nil, runTimeout)

	// Check authentication
	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}

	// Get dev mode flag
	devMode, _ := cmd.Flags().GetBool("dev")

	validationClient := api.NewClientWithDevMode(apiKey, devMode)
	definitionProject, err := checkoutdefinitions.RunProject(checkoutProject, fromCheckoutChoice(cmd))
	if err != nil {
		return err
	}
	if definitionProject != nil && !looksLikeUUID(testNameOrID) {
		if err := ensureCheckoutTestFileLinked(cmd, validationClient, definitionProject, testNameOrID); err != nil {
			ui.PrintError("%v", err)
			return err
		}
	}
	testID, resolvedTestName, err := resolveTestID(cmd.Context(), testNameOrID, nil, validationClient)
	if err != nil {
		return testLookupFailure(err)
	}
	var validatedTest *api.TestSummary
	if looksLikeUUID(testNameOrID) {
		if validatedTest, err = validationClient.GetTest(cmd.Context(), testID); err != nil {
			var apiErr *api.APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
				ui.PrintError("could not look up test '%s': %v", testNameOrID, err)
				return analytics.WithSafeDiagnostic(fmt.Errorf("look up test: %w", err), lookupFailureDiagnostic("test", err))
			}
			ui.PrintError("test '%s' not found: %v", testNameOrID, err)
			fmt.Fprintln(os.Stderr, "  Run: revyl test list")
			return fmt.Errorf("test not found")
		}
	}

	ui.PrintBanner(version)
	ui.PrintInfo("Running Test")
	ui.Println()
	ui.PrintInfo("Test ID: %s", testID)
	if runBuildID != "" {
		ui.PrintInfo("Build Version: %s", runBuildID)
	}
	if len(runLaunchVars) > 0 {
		ui.PrintInfo("Launch Vars: %s", strings.Join(runLaunchVars, ", "))
	}

	// Parse --location flag
	var hasLocation bool
	var lat, lng float64
	if runLocation != "" {
		var parseErr error
		lat, lng, parseErr = parseLocation(runLocation)
		if parseErr != nil {
			return parseErr
		}
		hasLocation = true
		ui.PrintInfo("Location: %.6f, %.6f", lat, lng)
	}

	// Resolve device selection (--device, --device-model, --os-version)
	var deviceModel, osVersion string
	if runDeviceModel != "" || runOsVersion != "" || runDeviceSelect {
		deviceModel, osVersion, err = resolveDeviceSelectionForTest(cmd, testID, validatedTest, validationClient, runDeviceSelect, runDeviceModel, runOsVersion)
		if err != nil {
			return err
		}
		if deviceModel != "" {
			ui.PrintInfo("Device: %s", devicetargets.FormatPairLabel(devicetargets.DevicePair{Model: deviceModel, Runtime: osVersion}))
		}
	}

	// Validate --orientation flag
	if runOrientation != "" && runOrientation != "portrait" && runOrientation != "landscape" {
		return fmt.Errorf("invalid --orientation value %q: must be 'portrait' or 'landscape'", runOrientation)
	}

	launchEnvVars, secretLaunchEnvKeys, err := parseLaunchEnvWithSecrets(runLaunchEnv)
	if err != nil {
		return err
	}
	if len(launchEnvVars) > 0 {
		ui.PrintInfo("Launch env vars: %d", len(launchEnvVars))
	}
	var sessionProfile *api.SessionProfileRequest
	var sessionProfileSource *api.SessionProfileSource
	sessionProfilePicked := cmd.Flags().Changed("session-profile")
	if runCookiesFile != "" {
		if sessionProfilePicked {
			return fmt.Errorf("--cookies-file starts the browser with its own cookies instead of a session profile, so it can't go with --session-profile; pass one or the other")
		}
		cookiesState, err := sessionprofile.ReadCookiesFile(runCookiesFile)
		if err != nil {
			return err
		}
		if err := sessionprofile.RequireBackendCapability(cmd.Context(), validationClient, sessionprofile.BackendCapabilityWebTestSessionProfiles, "--cookies-file"); err != nil {
			return err
		}
		sessionProfile = sessionprofile.CookiesFileProfile(cookiesState)
	}
	if sessionProfilePicked {
		pick, err := resolveRunSessionProfilePick(cmd, validationClient, runSessionProfile, sessionprofile.BackendCapabilityTestRunSessionProfilePicks, "--session-profile on revyl test run")
		if err != nil {
			return err
		}
		sessionProfile, sessionProfileSource = sessionprofile.StartInstruction(pick)
	}

	variableOverrides, err := parseRuntimeVars(runVars)
	if err != nil {
		return err
	}
	if len(variableOverrides) > 0 {
		ui.PrintInfo("Runtime Vars: %d", len(variableOverrides))
	}

	if devMode {
		ui.PrintInfo("Mode: Development (localhost)")
	}
	ui.Println()

	checkoutUpload, err := collectRunCheckoutUpload(cmd, validationClient, checkoutProject, []string{testID})
	if err != nil {
		ui.PrintError("%v", err)
		return err
	}

	effectiveBuildVersionID := strings.TrimSpace(runBuildID)
	effectiveBranchID, effectiveBranchName := "", runBranchName

	// Handle --build flag: build and upload before running test
	if runTestBuild {
		invocation, err := resolveBuildContinuation(cwd, runTestProfile, runTestPlatform, runOutputJSON || runGitHubActions)
		if err != nil {
			return err
		}
		buildResult, err := runBuildContinuation(cmd, invocation, apiKey, runOutputJSON || runGitHubActions)
		if err != nil {
			return err
		}
		if buildResult.Upload == nil || strings.TrimSpace(buildResult.Upload.VersionID) == "" {
			return fmt.Errorf("uploaded build did not return a build version ID")
		}
		effectiveBuildVersionID = strings.TrimSpace(buildResult.Upload.VersionID)
		effectiveBranchID, effectiveBranchName = buildResult.Upload.BranchID, ""
	}
	gitBranchName := ""
	if detectGitBranch {
		workDir := cwd
		if project != nil {
			workDir = project.EffectiveDirectory
		}
		gitBranch, err := buildselection.DetectGitBranch(cmd.Context(), buildselection.GitBranchOptions{WorkDir: workDir})
		if err != nil {
			return fmt.Errorf("detect Git branch for test: %w", err)
		}
		gitBranchName = gitBranch.Name
	} else if checkoutUpload != nil {
		gitBranchName = checkoutUpload.GitBranchName
	}

	// Use shared execution logic with CLI-specific progress callback
	ui.StartSpinner("Starting test execution...")

	// Track if we've shown the report link yet
	reportLinkShown := false

	// Set up signal handling for graceful cancellation
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)

	interruptState := newRunInterruptState()
	stopInterruptHandler := startRunInterruptHandler(ctx, cancel, sigChan, interruptState, runInterruptOptions{
		nounLower: "test",
		nounTitle: "Test",
		requestCancel: func(cancelCtx context.Context, taskID string) error {
			cancelClient := api.NewClientWithDevMode(apiKey, devMode)
			_, err := cancelClient.CancelTest(cancelCtx, taskID)
			return err
		},
	})
	defer stopInterruptHandler()

	var failFastPtr *bool
	if cmd.Flags().Changed("fail-fast") {
		v := runFailFast
		failFastPtr = &v
		ui.PrintInfo("Fail Fast: %v", v)
	}
	diagnosticsMode := diagnosticsmode.FromFlag(runFastDiagnostics)
	if diagnosticsMode != "" {
		ui.PrintInfo("Diagnostics Mode: %s", diagnosticsMode)
	}

	testsDir := ""
	if project != nil {
		testsDir = project.TestsDir
	}
	testDefinitionGitBranchName := ""
	printRunWarning := func(warning string) {
		ui.StopSpinner()
		ui.PrintWarning("%s", warning)
		if !(runOutputJSON || runGitHubActions) {
			ui.StartSpinner("Starting test execution...")
		}
	}
	result, err := runTestExecution(ctx, apiKey, nil, execution.RunTestParams{
		TestNameOrID:               testID,
		TestsDir:                   testsDir,
		Retries:                    1,
		BuildVersionID:             effectiveBuildVersionID,
		BranchName:                 effectiveBranchName,
		GitBranchName:              gitBranchName,
		BranchID:                   effectiveBranchID,
		BuildSelection:             buildSelection,
		Timeout:                    effectiveTimeout,
		DevMode:                    devMode,
		NoWait:                     runNoWait,
		MonitoringMode:             sse.MonitoringModePolling,
		Latitude:                   lat,
		Longitude:                  lng,
		HasLocation:                hasLocation,
		DeviceModel:                deviceModel,
		OsVersion:                  osVersion,
		Orientation:                runOrientation,
		FailFast:                   failFastPtr,
		DiagnosticsMode:            diagnosticsMode,
		OnWarning:                  printRunWarning,
		LaunchEnvVars:              launchEnvVars,
		SecretLaunchEnvKeys:        secretLaunchEnvKeys,
		VariableOverrides:          variableOverrides,
		LaunchVars:                 append([]string(nil), runLaunchVars...),
		LaunchArgSets:              append([]string(nil), runLaunchArgSets...),
		LaunchArguments:            append([]string(nil), runLaunchArguments...),
		SessionProfile:             sessionProfile,
		SessionProfileSource:       sessionProfileSource,
		DisableInheritedLaunchVars: runDisableInheritedLaunchVars,
		TestDefinitionFiles:        checkoutUpload.RequestFiles(),
		OnTestDefinitionGitRead: func(read api.TestDefinitionGitRead) {
			testDefinitionGitBranchName = read.TestDefinitionGitBranchName
		},
		OnBranchSelection: func(gitBranchName, branchName string, source api.BranchSource, enabled *bool) {
			if notice := ui.NoticeWithTestDefinitionGitBranch(ui.BranchSelectionNotice(gitBranchName, branchName, string(source), enabled), testDefinitionGitBranchName); notice != "" {
				ui.PrintWarning("%s", notice)
			}
		},
		OnTaskStarted: func(id string) {
			interruptState.SetTaskID(id)
		},
		OnQueued: func(notice *billingstatus.QueueNotice) {
			ui.StopSpinner()
			printQueueNotice(notice)
		},
		OnProgress: func(status *sse.TestStatus) {
			ui.StopSpinner() // Stop spinner on first progress update

			// Show report link on first progress update (when we have the task ID)
			if !reportLinkShown && status.TaskID != "" {
				reportURL := fmt.Sprintf("%s/tests/report?taskId=%s", config.GetAppURL(devMode), status.TaskID)
				ui.PrintLink("Report", reportURL)
				ui.Println()
				reportLinkShown = true
			}

			if runVerbose {
				ui.PrintVerboseStatus(status.Status, status.Progress, status.CurrentStep,
					status.CompletedSteps, status.TotalSteps, status.Duration)
			} else {
				ui.PrintBasicStatus(status.Status, status.Progress, status.CurrentStep, status.CompletedSteps, status.TotalSteps)
			}
		},
	})
	ui.StopSpinner()

	// Handle cancellation
	if interruptState.Cancelled() {
		ui.Println()
		ui.PrintWarning("Test cancelled by user")
		return fmt.Errorf("test cancelled")
	}

	if err != nil {
		ui.PrintError("Test execution failed: %v", err)
		return err
	}
	if strings.TrimSpace(result.TestName) == "" {
		result.TestName = resolvedTestName
	}
	printSessionProfileLines(cmd, api.SessionProfileLines(false, result.SessionProfile))
	printRunWarnings(cmd, result.Warnings)
	if result.TestDefinitionSource != "" {
		testCountByFallbackReason := map[api.TestDefinitionFallbackReason]int{}
		if result.TestDefinitionFallbackReason != "" {
			testCountByFallbackReason[result.TestDefinitionFallbackReason] = 1
		}
		printDefinitionLine(cmd, checkoutUpload, map[api.TestDefinitionSource]int{result.TestDefinitionSource: 1}, testCountByFallbackReason, result.TestDefinitionGitRead)
		printRunTestDefinitionsFromGitMismatch(cmd, validationClient, checkoutProject)
	}
	if result.TaskID == "" && result.ErrorMessage != "" {
		if runOutputJSON || runGitHubActions {
			outputTestResultJSON(cmd, result, false)
		}
		return runNotStartedError(result.ErrorMessage, &api.BillingRefusal{BillingURL: result.BillingURL, BillingAction: result.BillingAction, UpgradeBenefits: result.UpgradeBenefits, NoFreeMinutes: result.NoFreeMinutes})
	}
	printBillingNotice(result.UsageNotice)

	ui.Println()

	// Handle no-wait mode (result will have TaskID but may not be complete)
	if runNoWait && result.TaskID != "" {
		if runOutputJSON || runGitHubActions {
			outputTestResultJSON(cmd, result, true)
			return nil
		}
		ui.PrintSuccess("Test queued successfully")
		ui.PrintInfo("Task ID: %s", result.TaskID)
		ui.PrintLink("Report", result.ReportURL)
		return nil
	}

	if !(runOutputJSON || runGitHubActions) {
		if label := buildFromBranchLabel(cmp.Or(result.BuildVersion, result.BuildID), result.BranchName); label != "" {
			ui.PrintInfo("Build: %s", label)
		}
	}

	// Show final result
	switch {
	case result.Success:
		if runOutputJSON || runGitHubActions {
			outputTestResultJSON(cmd, result, true)
		} else {
			ui.PrintTestResult(result.TestName, "passed", result.ReportURL, "")
			ui.Println()
			ui.PrintSuccess("Test completed successfully!")
			ui.PrintNextSteps([]ui.NextStep{
				{Label: "View report:", Command: fmt.Sprintf("revyl test report %s", testNameOrID)},
				{Label: "View history:", Command: fmt.Sprintf("revyl test history %s", testNameOrID)},
			})
		}
	case result.Status == "cancelled":
		if runOutputJSON || runGitHubActions {
			outputTestResultJSON(cmd, result, false)
		} else {
			ui.PrintTestResult(result.TestName, "cancelled", result.ReportURL, "")
			ui.Println()
			ui.PrintWarning("Test was cancelled")
		}
	case result.Status == "timeout":
		if runOutputJSON || runGitHubActions {
			outputTestResultJSON(cmd, result, false)
		} else {
			ui.PrintTestResult(result.TestName, "timeout", result.ReportURL, result.ErrorMessage)
			ui.Println()
			ui.PrintWarning("Test timed out")
			ui.PrintNextSteps([]ui.NextStep{
				{Label: "Re-run with verbose:", Command: fmt.Sprintf("revyl test run %s -v", testNameOrID)},
			})
		}
	default:
		if runOutputJSON || runGitHubActions {
			outputTestResultJSON(cmd, result, false)
		} else {
			ui.PrintTestResult(result.TestName, "failed", result.ReportURL, result.ErrorMessage)
			ui.Println()
			ui.PrintError("Test failed")
			ui.PrintNextSteps([]ui.NextStep{
				{Label: "View report:", Command: fmt.Sprintf("revyl test report %s", testNameOrID)},
				{Label: "Re-run with verbose:", Command: fmt.Sprintf("revyl test run %s -v", testNameOrID)},
			})
		}
	}

	if effectiveOpen {
		openCompletedRunReport(result.ReportURL)
	}

	if !result.Success {
		switch result.Status {
		case "cancelled":
			return completedTestRunError(result, fmt.Errorf("test was cancelled"))
		case "timeout":
			return completedTestRunError(result, fmt.Errorf("test timed out"))
		default:
			return completedTestRunError(result, fmt.Errorf("test failed"))
		}
	}

	return completedTestRunError(result, nil)
}

// buildFromBranchLabel names a build and the branch it came from, such as
// "v1.2.3 from branch main"; empty when neither is known.
func buildFromBranchLabel(build, branchName string) string {
	switch {
	case build != "" && branchName != "":
		return build + " from branch " + branchName
	case build != "":
		return build
	case branchName != "":
		return "a build from branch " + branchName
	default:
		return ""
	}
}

// printWorkflowRunBuilds prints each distinct build a workflow run's tests
// used, per platform, with the branch it came from.
func printWorkflowRunBuilds(tests []execution.WorkflowTestResult) {
	printed := map[string]bool{}
	for _, test := range tests {
		label := buildFromBranchLabel(cmp.Or(test.BuildVersion, test.BuildID), test.BranchName)
		line := fmt.Sprintf("Build (%s): %s", test.Platform, label)
		if label == "" || printed[line] {
			continue
		}
		printed[line] = true
		ui.PrintInfo("%s", line)
	}
}

// outputTestResultJSON outputs test results as JSON for CI/CD integration.
// defaults_applied is added only when the command succeeds, so the JSON a
// failed run writes stays unchanged.
func outputTestResultJSON(cmd *cobra.Command, result *execution.RunTestResult, commandSucceeded bool) {
	output := map[string]interface{}{
		"success":     result.Success,
		"task_id":     result.TaskID,
		"test_id":     result.TestID,
		"test_name":   result.TestName,
		"status":      result.Status,
		"report_link": result.ReportURL,
		"duration":    result.Duration,
		"error":       result.ErrorMessage,
	}
	addBillingFields(output, &api.BillingRefusal{BillingURL: result.BillingURL, BillingAction: result.BillingAction, UpgradeBenefits: result.UpgradeBenefits, NoFreeMinutes: result.NoFreeMinutes}, result.UsageNotice)
	if result.QueueNotice != nil {
		output["queue_notice"] = result.QueueNotice
	}
	output["branch_name"] = result.BranchName
	output["build_version"] = result.BuildVersion
	output["build_id"] = result.BuildID
	if result.AutoGitBranchEnabled != nil {
		output["auto_git_branch_enabled"] = *result.AutoGitBranchEnabled
	}
	if result.BranchSource != "" {
		output["branch_source"] = result.BranchSource
	}
	if result.GitBranchName != "" {
		output["git_branch_name"] = result.GitBranchName
	}
	if result.SessionProfile != nil {
		output["session_profile"] = result.SessionProfile
	}
	if result.TestDefinitionSource != "" {
		output["test_definition_source"] = result.TestDefinitionSource
		var fallbackReason *api.TestDefinitionFallbackReason
		if result.TestDefinitionFallbackReason != "" {
			fallbackReason = &result.TestDefinitionFallbackReason
		}
		output["test_definition_fallback_reason"] = fallbackReason
		addTestDefinitionGitRead(output, result.TestDefinitionGitRead)
	}

	var payload interface{} = output
	if commandSucceeded {
		payload = withAppliedDefaults(cmd, output)
	}
	data, _ := marshalPrettyJSON(payload)
	fmt.Println(string(data))
}

type workflowBuildVersionLookup struct {
	appID         string
	version       string
	platformLabel string
	found         bool
	recentSamples []string
	err           error
}

// lookupWorkflowBuildVersion pages the app's builds looking for version without
// printing anything, so lookups for several platforms can run concurrently.
func lookupWorkflowBuildVersion(ctx context.Context, client *api.Client, appID, version, platformLabel string) workflowBuildVersionLookup {
	const pageSize = 100

	lookup := workflowBuildVersionLookup{appID: appID, version: version, platformLabel: platformLabel}
	for page := 1; page <= workflowBuildVersionValidationMaxPages; page++ {
		resp, err := client.ListBuildVersionsPage(ctx, appID, page, pageSize)
		if err != nil {
			lookup.err = err
			return lookup
		}
		for _, v := range resp.Items {
			if v.Version == version {
				lookup.found = true
				return lookup
			}
			if len(lookup.recentSamples) < 5 {
				lookup.recentSamples = append(lookup.recentSamples, v.Version)
			}
		}
		if !hasNextWorkflowBuildVersionsPage(resp, page) {
			break
		}
	}
	return lookup
}

// validate reports a missing build version, listing recent versions when the
// app has any.
func (l workflowBuildVersionLookup) validate() error {
	if l.err != nil {
		return fmt.Errorf("failed to look up %s builds for app %s: %w", l.platformLabel, l.appID, l.err)
	}
	if l.found {
		return nil
	}
	if len(l.recentSamples) > 0 {
		ui.PrintError("%s build version %q not found for app %s (recent versions: %s)", l.platformLabel, l.version, l.appID, strings.Join(l.recentSamples, ", "))
	} else {
		ui.PrintError("%s build version %q not found for app %s (app has no builds)", l.platformLabel, l.version, l.appID)
	}
	return fmt.Errorf("invalid --%s-build version", strings.ToLower(l.platformLabel))
}

func hasNextWorkflowBuildVersionsPage(resp *api.BuildVersionsPage, requestedPage int) bool {
	if resp == nil || len(resp.Items) == 0 {
		return false
	}
	if resp.HasNext {
		return true
	}
	if resp.TotalPages > 0 && requestedPage < resp.TotalPages {
		return true
	}
	return false
}

func queueWorkflowExecution(ctx context.Context, apiKey, workflowName string, params execution.RunWorkflowParams) (*execution.RunWorkflowResult, error) {
	params.NoWait = true
	result, err := execution.RunWorkflow(ctx, apiKey, nil, params)
	if err != nil {
		return nil, err
	}
	result.WorkflowName = workflowName
	return result, nil
}

// workflowRunNotStarted returns the server's reason when it refused to start a
// workflow run, after writing the JSON result when JSON output was requested.
func workflowRunNotStarted(result *execution.RunWorkflowResult) error {
	if result.TaskID != "" || result.ErrorMessage == "" {
		return nil
	}
	if runOutputJSON || runGitHubActions {
		outputWorkflowResultJSON(result)
	}
	return runNotStartedError(result.ErrorMessage, &api.BillingRefusal{BillingURL: result.BillingURL, BillingAction: result.BillingAction, UpgradeBenefits: result.UpgradeBenefits, NoFreeMinutes: result.NoFreeMinutes})
}

// runNotStartedError carries the server's refusal as the command error.
// Analytics gets a fixed diagnostic: the refusal can name customer apps and
// branches. A refusal with a billing link counts as a billing failure.
func runNotStartedError(serverMessage string, refusal *api.BillingRefusal) error {
	if refusal.BillingURL == "" {
		return analytics.WithSafeDiagnostic(errors.New(serverMessage), "run was not started")
	}
	refusal.Message = serverMessage
	refusal.Reported = runOutputJSON || runGitHubActions
	return analytics.WithFailureClass(analytics.WithSafeDiagnostic(refusal, "run was not started"), analytics.FailureClassBilling)
}

// workflowRunGenericFailure is what the workflow worker records when it knows
// no reason for a failed run.
const workflowRunGenericFailure = "Workflow failed"

// workflowFailedError says why a workflow run failed without a failed test:
// the reason the run recorded, or only its status when it recorded none.
// Analytics gets a fixed diagnostic: the reason can name customer branches.
func workflowFailedError(result *execution.RunWorkflowResult) error {
	reason := strings.TrimSpace(result.ErrorMessage)
	if reason == "" || strings.EqualFold(reason, workflowRunGenericFailure) {
		return fmt.Errorf("workflow failed with status: %s", result.Status)
	}
	return analytics.WithSafeDiagnostic(fmt.Errorf("workflow failed: %s", reason), "workflow failed")
}

func validateWorkflowBuildSelectorConflicts(platform, iosAppID, androidAppID, iosBuild, androidBuild string) error {
	var conflicts []string
	switch platform {
	case "ios":
		if iosAppID != "" {
			conflicts = append(conflicts, "--ios-app")
		}
		if iosBuild != "" {
			conflicts = append(conflicts, "--ios-build")
		}
	case "android":
		if androidAppID != "" {
			conflicts = append(conflicts, "--android-app")
		}
		if androidBuild != "" {
			conflicts = append(conflicts, "--android-build")
		}
	default:
		return fmt.Errorf("configured build returned unsupported platform %q", platform)
	}
	if len(conflicts) == 0 {
		return nil
	}
	return fmt.Errorf("--build for %s cannot be combined with %s", platform, strings.Join(conflicts, " or "))
}

// runWorkflowExec executes a workflow using the shared execution package.
//
// Parameters:
//   - cmd: The cobra command being executed
//   - args: Command line arguments (workflow name or ID)
//
// Returns:
//   - error: Any error that occurred, or nil on success
func runWorkflowExec(cmd *cobra.Command, args []string) error {
	warnDeprecatedWholeTestRetries(cmd)
	var concurrencyLimitOverride *int
	if cmd.Flags().Changed("concurrency") {
		concurrency, err := cmd.Flags().GetInt("concurrency")
		if err != nil {
			return err
		}
		if concurrency < 0 || int64(concurrency) > 2147483647 {
			return usageErrorf("--concurrency must be between 0 and 2147483647 (0 removes the workflow cap for this run)")
		}
		concurrencyLimitOverride = &concurrency
	}
	buildSelection, err := resolveCommandAllBranchesSelection(cmd, runBuildSelection, "branch", "build", "ios-build-id", "android-build-id", "ios-build", "android-build")
	if err != nil {
		return err
	}
	if runWorkflowBuild && buildSelection != "" {
		return fmt.Errorf("--build cannot be used with --build-selection; the uploaded build is used exactly")
	}
	if err := execution.ValidateRuntimeBuildSelection("", runBranchName, buildSelection, ""); err != nil {
		return err
	}
	if runWorkflowIOSBuildID != "" && (runWorkflowIOSAppID == "" || runWorkflowIOSBuild != "") {
		return fmt.Errorf("--ios-build-id requires --ios-app and cannot be combined with --ios-build")
	}
	if runWorkflowAndroidBuildID != "" && (runWorkflowAndroidAppID == "" || runWorkflowAndroidBuild != "") {
		return fmt.Errorf("--android-build-id requires --android-app and cannot be combined with --android-build")
	}
	if strings.TrimSpace(runWorkflowProfile) != "" && !runWorkflowBuild {
		return fmt.Errorf("--build-profile requires --build")
	}
	if strings.TrimSpace(runWorkflowPlatform) != "" && !runWorkflowBuild {
		return fmt.Errorf("--platform requires --build")
	}
	effectiveIOSAppID := strings.TrimSpace(runWorkflowIOSAppID)
	effectiveAndroidAppID := strings.TrimSpace(runWorkflowAndroidAppID)
	effectiveIOSBuildID := runWorkflowIOSBuildID
	effectiveAndroidBuildID := runWorkflowAndroidBuildID
	effectiveIOSBranchID, effectiveAndroidBranchID := "", ""
	effectiveWorkflowBranchName := runBranchName
	effectiveIOSBuild := strings.TrimSpace(runWorkflowIOSBuild)
	effectiveAndroidBuild := strings.TrimSpace(runWorkflowAndroidBuild)

	// Honor global --json (root persistent) and local --json
	if v, _ := cmd.Flags().GetBool("json"); v {
		runOutputJSON = true
	}
	if v, _ := cmd.Root().PersistentFlags().GetBool("json"); v {
		runOutputJSON = true
	}
	if runOutputJSON || runGitHubActions {
		ui.SetQuietMode(true)
		defer ui.SetQuietMode(false)
	}
	workflowNameOrID := args[0]

	// Check authentication
	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}

	cwd := ""
	detectGitBranch := runBranchName == "" && !runWorkflowBuild && api.BuildSelectionMode(buildSelection) != api.BuildSelectionModeLatestAllBranches
	if runWorkflowBuild || detectGitBranch {
		cwd, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("get current directory: %w", err)
		}
	}
	effectiveOpen := resolveRunOpen(cmd, runOpen)
	effectiveTimeout := resolveRunTimeout(cmd, nil, runTimeout)

	// Get dev mode flag
	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)

	// Resolve workflow name or UUID via API
	workflowID, workflowName, err := resolveWorkflowID(cmd.Context(), workflowNameOrID, nil, client)
	if err != nil {
		ui.PrintError("%v", err)
		return err
	}
	workflowDisplayName := workflowName
	if workflowDisplayName == "" {
		workflowDisplayName = workflowNameOrID
	}

	// Validate workflow exists before building (fail fast)
	if runWorkflowBuild {
		if _, err := client.GetWorkflow(cmd.Context(), workflowID); err != nil {
			var apiErr *api.APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
				ui.PrintError("could not look up workflow '%s': %v", workflowNameOrID, err)
				return analytics.WithSafeDiagnostic(fmt.Errorf("look up workflow: %w", err), lookupFailureDiagnostic("workflow", err))
			}
			ui.PrintError("workflow '%s' not found: %v", workflowNameOrID, err)
			return fmt.Errorf("workflow not found")
		}
	}

	checkoutProject, err := resolveCheckoutProject(cmd)
	if err != nil {
		ui.PrintError("%v", err)
		return err
	}
	definitionProject, err := checkoutdefinitions.RunProject(checkoutProject, fromCheckoutChoice(cmd))
	if err != nil {
		return err
	}
	var testIDs []string
	if definitionProject != nil {
		workflowInfo, err := client.GetWorkflowInfo(cmd.Context(), workflowID)
		if err != nil {
			ui.PrintError("could not read workflow '%s' tests: %v", workflowNameOrID, err)
			return analytics.WithSafeDiagnostic(fmt.Errorf("read workflow tests: %w", err), lookupFailureDiagnostic("workflow", err))
		}
		testIDs = make([]string, 0, len(workflowInfo.TestInfo))
		for _, test := range workflowInfo.TestInfo {
			testIDs = append(testIDs, test.ID)
		}
	}
	checkoutUpload, err := collectRunCheckoutUpload(cmd, client, checkoutProject, testIDs)
	if err != nil {
		ui.PrintError("%v", err)
		return err
	}
	var sessionProfileByTestID map[string]api.SessionProfilePick
	if len(runWorkflowSessionProfiles) > 0 {
		if sessionProfileByTestID, err = resolveWorkflowRunSessionProfilePicks(cmd, client, workflowID, runWorkflowSessionProfiles); err != nil {
			return err
		}
	}

	var buildInvocation *projectBuildInvocation
	if runWorkflowBuild {
		invocation, err := resolveBuildContinuation(cwd, runWorkflowProfile, runWorkflowPlatform, runOutputJSON || runGitHubActions)
		if err != nil {
			return err
		}
		if err := validateWorkflowBuildSelectorConflicts(invocation.Platform, effectiveIOSAppID, effectiveAndroidAppID, effectiveIOSBuild, effectiveAndroidBuild); err != nil {
			return err
		}
		buildInvocation = &invocation
	}

	// Validate app IDs and their app-scoped build-version overrides before running.
	var iosAppErr, androidAppErr error
	var iosBuildLookup, androidBuildLookup workflowBuildVersionLookup
	if effectiveIOSAppID != "" || effectiveAndroidAppID != "" {
		overrideClient := api.NewClientWithDevMode(apiKey, devMode)
		var overrideWG sync.WaitGroup
		runOverrideCheck := func(check func()) {
			overrideWG.Add(1)
			go func() {
				defer overrideWG.Done()
				check()
			}()
		}
		if effectiveIOSAppID != "" {
			runOverrideCheck(func() { _, iosAppErr = overrideClient.GetApp(cmd.Context(), effectiveIOSAppID) })
			if effectiveIOSBuild != "" {
				runOverrideCheck(func() {
					iosBuildLookup = lookupWorkflowBuildVersion(cmd.Context(), overrideClient, effectiveIOSAppID, effectiveIOSBuild, "iOS")
				})
			}
		}
		if effectiveAndroidAppID != "" {
			runOverrideCheck(func() { _, androidAppErr = overrideClient.GetApp(cmd.Context(), effectiveAndroidAppID) })
			if effectiveAndroidBuild != "" {
				runOverrideCheck(func() {
					androidBuildLookup = lookupWorkflowBuildVersion(cmd.Context(), overrideClient, effectiveAndroidAppID, effectiveAndroidBuild, "Android")
				})
			}
		}
		ui.StartSpinner("Validating app overrides...")
		overrideWG.Wait()
		ui.StopSpinner()
	}
	if iosAppErr != nil {
		ui.PrintError("iOS app '%s' not found", effectiveIOSAppID)
		return fmt.Errorf("invalid --ios-app ID")
	}
	if androidAppErr != nil {
		ui.PrintError("Android app '%s' not found", effectiveAndroidAppID)
		return fmt.Errorf("invalid --android-app ID")
	}
	if effectiveIOSBuild != "" {
		if effectiveIOSAppID == "" {
			ui.PrintError("--ios-build requires --ios-app")
			return fmt.Errorf("--ios-build requires --ios-app")
		}
		if err := iosBuildLookup.validate(); err != nil {
			return err
		}
	}
	if effectiveAndroidBuild != "" {
		if effectiveAndroidAppID == "" {
			ui.PrintError("--android-build requires --android-app")
			return fmt.Errorf("--android-build requires --android-app")
		}
		if err := androidBuildLookup.validate(); err != nil {
			return err
		}
	}

	ui.PrintBanner(version)
	ui.PrintInfo("Running Workflow")
	ui.Println()
	ui.PrintInfo("Workflow ID: %s", workflowID)
	if effectiveIOSAppID != "" {
		ui.PrintInfo("iOS App Override: %s", effectiveIOSAppID)
	}
	if effectiveAndroidAppID != "" {
		ui.PrintInfo("Android App Override: %s", effectiveAndroidAppID)
	}
	if effectiveIOSBuild != "" {
		ui.PrintInfo("iOS Build Override: %s", effectiveIOSBuild)
	}
	if effectiveAndroidBuild != "" {
		ui.PrintInfo("Android Build Override: %s", effectiveAndroidBuild)
	}

	variableOverrides, err := parseRuntimeVars(runVars)
	if err != nil {
		return err
	}
	if len(variableOverrides) > 0 {
		ui.PrintInfo("Runtime Vars: %d", len(variableOverrides))
	}
	launchEnvVars, secretLaunchEnvKeys, err := parseLaunchEnvWithSecrets(runLaunchEnv)
	if err != nil {
		return err
	}
	if len(runLaunchVars) > 0 {
		ui.PrintInfo("Stored Launch Vars: %d", len(runLaunchVars))
	}
	if len(launchEnvVars) > 0 {
		ui.PrintInfo("Inline Launch Vars: %d", len(launchEnvVars))
	}

	// Parse --location flag for workflow
	var wfHasLocation bool
	var wfLat, wfLng float64
	if runLocation != "" {
		var parseErr error
		wfLat, wfLng, parseErr = parseLocation(runLocation)
		if parseErr != nil {
			return parseErr
		}
		wfHasLocation = true
		ui.PrintInfo("Location Override: %.6f, %.6f", wfLat, wfLng)
	}

	if devMode {
		ui.PrintInfo("Mode: Development (localhost)")
	}
	ui.Println()

	// Handle --build flag: build and upload before running workflow
	if runWorkflowBuild {
		buildResult, err := runBuildContinuation(cmd, *buildInvocation, apiKey, runOutputJSON || runGitHubActions)
		if err != nil {
			return err
		}
		if buildResult.Upload == nil || strings.TrimSpace(buildResult.Invocation.AppID) == "" || strings.TrimSpace(buildResult.Upload.VersionID) == "" {
			return fmt.Errorf("uploaded %s build did not return an app ID and exact build ID", buildResult.Invocation.Platform)
		}
		effectiveWorkflowBranchName = ""
		switch buildResult.Invocation.Platform {
		case "ios":
			effectiveIOSAppID = strings.TrimSpace(buildResult.Invocation.AppID)
			effectiveIOSBuildID = strings.TrimSpace(buildResult.Upload.VersionID)
			effectiveIOSBranchID = buildResult.Upload.BranchID
		case "android":
			effectiveAndroidAppID = strings.TrimSpace(buildResult.Invocation.AppID)
			effectiveAndroidBuildID = strings.TrimSpace(buildResult.Upload.VersionID)
			effectiveAndroidBranchID = buildResult.Upload.BranchID
		default:
			return fmt.Errorf("uploaded build returned unsupported platform %q", buildResult.Invocation.Platform)
		}
	}

	gitBranchName := ""
	if detectGitBranch {
		gitBranch, err := buildselection.DetectGitBranch(cmd.Context(), buildselection.GitBranchOptions{WorkDir: cwd})
		if err != nil {
			return fmt.Errorf("detect Git branch for workflow: %w", err)
		}
		gitBranchName = gitBranch.Name
	} else if checkoutUpload != nil {
		gitBranchName = checkoutUpload.GitBranchName
	}

	if runNoWait {
		queuedResult, err := queueWorkflowExecution(cmd.Context(), apiKey, workflowDisplayName, execution.RunWorkflowParams{
			ConcurrencyLimitOverride:   concurrencyLimitOverride,
			WorkflowNameOrID:           workflowID,
			Retries:                    1,
			DevMode:                    devMode,
			IOSAppID:                   effectiveIOSAppID,
			AndroidAppID:               effectiveAndroidAppID,
			IOSBuild:                   effectiveIOSBuild,
			AndroidBuild:               effectiveAndroidBuild,
			IOSBuildID:                 effectiveIOSBuildID,
			IOSBranchID:                effectiveIOSBranchID,
			AndroidBranchID:            effectiveAndroidBranchID,
			AndroidBuildID:             effectiveAndroidBuildID,
			BranchName:                 effectiveWorkflowBranchName,
			GitBranchName:              gitBranchName,
			BuildSelection:             buildSelection,
			HasLocation:                wfHasLocation,
			Latitude:                   wfLat,
			Longitude:                  wfLng,
			VariableOverrides:          variableOverrides,
			LaunchVars:                 runLaunchVars,
			LaunchArgSets:              runLaunchArgSets,
			DisableInheritedLaunchVars: runDisableInheritedLaunchVars,
			LaunchEnvVars:              launchEnvVars,
			SecretLaunchEnvKeys:        secretLaunchEnvKeys,
			LaunchArguments:            runLaunchArguments,
			TestDefinitionFiles:        checkoutUpload.RequestFiles(),
			SessionProfileByTestID:     sessionProfileByTestID,
		})
		if err != nil {
			ui.PrintError("Failed to queue workflow: %v", err)
			return err
		}
		if err := workflowRunNotStarted(queuedResult); err != nil {
			return err
		}
		printBillingNotice(queuedResult.UsageNotice)
		printDefinitionLine(cmd, checkoutUpload, queuedResult.TestCountByDefinitionSource, queuedResult.TestCountByDefinitionFallbackReason, queuedResult.TestDefinitionGitRead)
		printSessionProfileLines(cmd, workflowSessionProfileLines(queuedResult))
		printRunWarnings(cmd, queuedResult.Warnings)

		ui.Println()
		if runOutputJSON || runGitHubActions {
			outputWorkflowResultJSON(queuedResult)
		} else {
			ui.PrintSuccess("Workflow queued successfully")
			ui.PrintInfo("Task ID: %s", queuedResult.TaskID)
			ui.PrintLink("Report", queuedResult.ReportURL)
		}
		return nil
	}

	ui.StartSpinner("Starting workflow execution...")

	// Track if we've shown the report link yet
	reportLinkShown := false
	fallbackNotices := &ui.BranchFallbackNotices{}

	// Set up signal handling for graceful cancellation
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)

	interruptState := newRunInterruptState()
	stopInterruptHandler := startRunInterruptHandler(ctx, cancel, sigChan, interruptState, runInterruptOptions{
		nounLower: "workflow",
		nounTitle: "Workflow",
		requestCancel: func(cancelCtx context.Context, taskID string) error {
			cancelClient := api.NewClientWithDevMode(apiKey, devMode)
			_, err := cancelClient.CancelWorkflow(cancelCtx, taskID)
			return err
		},
	})
	defer stopInterruptHandler()

	result, err := runWorkflowExecution(ctx, apiKey, nil, execution.RunWorkflowParams{
		ConcurrencyLimitOverride:   concurrencyLimitOverride,
		WorkflowNameOrID:           workflowID,
		Retries:                    1,
		Timeout:                    effectiveTimeout,
		DevMode:                    devMode,
		MonitoringMode:             sse.MonitoringModePolling,
		IOSAppID:                   effectiveIOSAppID,
		AndroidAppID:               effectiveAndroidAppID,
		IOSBuild:                   effectiveIOSBuild,
		AndroidBuild:               effectiveAndroidBuild,
		IOSBuildID:                 effectiveIOSBuildID,
		IOSBranchID:                effectiveIOSBranchID,
		AndroidBranchID:            effectiveAndroidBranchID,
		AndroidBuildID:             effectiveAndroidBuildID,
		BranchName:                 effectiveWorkflowBranchName,
		GitBranchName:              gitBranchName,
		BuildSelection:             buildSelection,
		Latitude:                   wfLat,
		Longitude:                  wfLng,
		HasLocation:                wfHasLocation,
		VariableOverrides:          variableOverrides,
		LaunchVars:                 runLaunchVars,
		LaunchArgSets:              runLaunchArgSets,
		DisableInheritedLaunchVars: runDisableInheritedLaunchVars,
		LaunchEnvVars:              launchEnvVars,
		SecretLaunchEnvKeys:        secretLaunchEnvKeys,
		LaunchArguments:            runLaunchArguments,
		TestDefinitionFiles:        checkoutUpload.RequestFiles(),
		SessionProfileByTestID:     sessionProfileByTestID,
		OnTaskStarted: func(id string) {
			interruptState.SetTaskID(id)
		},
		OnTestDefinitionGitRead: func(read api.TestDefinitionGitRead) {
			fallbackNotices.TestDefinitionGitBranchName = read.TestDefinitionGitBranchName
		},
		OnProgress: func(status *sse.WorkflowStatus) {
			printWorkflowBranchFallbacks(fallbackNotices, status.ChildTasks)
			ui.StopSpinner() // Stop spinner on first progress update

			// Show report link on first progress update (when we have the task ID)
			if !reportLinkShown && status.TaskID != "" {
				reportURL := fmt.Sprintf("%s/workflows/report?taskId=%s", config.GetAppURL(devMode), status.TaskID)
				ui.PrintLink("Report", reportURL)
				ui.Println()
				reportLinkShown = true
			}

			var childInfo []ui.ChildTestInfo
			for _, ct := range status.ChildTests {
				childInfo = append(childInfo, ui.ChildTestInfo{
					TestName: ct.TestName,
					Platform: ct.Platform,
					Status:   ct.Status,
					Success:  ct.Success,
					Duration: ct.Duration,
				})
			}

			if runVerbose {
				ui.PrintVerboseWorkflowStatus(status.Status, status.CompletedTests, status.TotalTests,
					status.PassedTests, status.FailedTests, status.Duration, childInfo)
			} else {
				ui.PrintBasicWorkflowStatus(status.Status, status.CompletedTests, status.TotalTests, childInfo)
			}
		},
	})
	ui.StopSpinner()

	// Handle cancellation
	if interruptState.Cancelled() {
		ui.Println()
		ui.PrintWarning("Workflow cancelled by user")
		return fmt.Errorf("workflow cancelled")
	}

	if err != nil {
		ui.PrintError("Workflow execution failed: %v", err)
		return err
	}
	for _, child := range result.Tests {
		if notice := fallbackNotices.SelectionNotice(child.AppID, child.AppName, child.BranchID, child.BranchName, child.GitBranchName, string(child.BranchSource), child.AutoGitBranchEnabled); notice != "" {
			ui.PrintWarning("%s", notice)
		}
	}
	if result != nil && result.WorkflowName == "" {
		result.WorkflowName = workflowDisplayName
	}
	if err := workflowRunNotStarted(result); err != nil {
		return err
	}
	printBillingNotice(result.UsageNotice)
	printDefinitionLine(cmd, checkoutUpload, result.TestCountByDefinitionSource, result.TestCountByDefinitionFallbackReason, result.TestDefinitionGitRead)
	printSessionProfileLines(cmd, workflowSessionProfileLines(result))
	printRunWarnings(cmd, result.Warnings)

	ui.Println()

	// Show final result
	if !(runOutputJSON || runGitHubActions) {
		printWorkflowRunBuilds(result.Tests)
	}
	if runOutputJSON || runGitHubActions {
		outputWorkflowResultJSON(result)
	} else if result.Success {
		ui.PrintSuccess("Workflow completed: %d/%d tests passed", result.PassedTests, result.TotalTests)
	} else {
		// Show appropriate message based on status
		switch result.Status {
		case "cancelled":
			ui.PrintWarning("Workflow cancelled: %s", workflowTestCounts(result.PassedTests, result.FailedTests, result.CancelledTests))
		case "timeout":
			ui.PrintWarning("Workflow timed out: %s", workflowTestCounts(result.PassedTests, result.FailedTests, result.CancelledTests))
		default:
			ui.PrintError("Workflow finished: %s", workflowTestCounts(result.PassedTests, result.FailedTests, result.CancelledTests))
		}
	}

	ui.PrintLink("Report", result.ReportURL)

	if !(runOutputJSON || runGitHubActions) {
		if result.Success {
			ui.PrintNextSteps([]ui.NextStep{
				{Label: "View report:", Command: fmt.Sprintf("revyl workflow open %s", workflowNameOrID)},
			})
		} else {
			ui.PrintNextSteps([]ui.NextStep{
				{Label: "Re-run workflow:", Command: fmt.Sprintf("revyl workflow run %s", workflowNameOrID)},
				{Label: "Run verbose:", Command: fmt.Sprintf("revyl workflow run %s -v", workflowNameOrID)},
			})
		}
	}

	if effectiveOpen {
		openCompletedRunReport(result.ReportURL)
	}

	if !result.Success {
		// Return appropriate error based on status
		switch result.Status {
		case "cancelled":
			return completedWorkflowRunError(result, fmt.Errorf("workflow was cancelled"))
		case "timeout":
			return completedWorkflowRunError(result, fmt.Errorf("workflow timed out"))
		default:
			if result.FailedTests > 0 {
				return completedWorkflowRunError(result, fmt.Errorf("workflow had %d failed tests", result.FailedTests))
			}
			return completedWorkflowRunError(result, workflowFailedError(result))
		}
	}

	return completedWorkflowRunError(result, nil)
}

func workflowTestCounts(passed, failed, cancelled int) string {
	counts := fmt.Sprintf("%d passed, %d failed", passed, failed)
	if cancelled > 0 {
		counts += fmt.Sprintf(", %d cancelled", cancelled)
	}
	return counts
}

// outputWorkflowResultJSON outputs workflow results as JSON for CI/CD integration.
//
// Parameters:
//   - result: The workflow execution result
func outputWorkflowResultJSON(result *execution.RunWorkflowResult) {
	output := map[string]interface{}{
		"success":         result.Success,
		"task_id":         result.TaskID,
		"workflow_id":     result.WorkflowID,
		"workflow_name":   result.WorkflowName,
		"status":          result.Status,
		"report_link":     result.ReportURL,
		"total_tests":     result.TotalTests,
		"completed_tests": result.CompletedTests,
		"passed_tests":    result.PassedTests,
		"failed_tests":    result.FailedTests,
		"cancelled_tests": result.CancelledTests,
		"duration":        result.Duration,
		"error":           result.ErrorMessage,
	}
	addBillingFields(output, &api.BillingRefusal{BillingURL: result.BillingURL, BillingAction: result.BillingAction, UpgradeBenefits: result.UpgradeBenefits, NoFreeMinutes: result.NoFreeMinutes}, result.UsageNotice)
	if result.Status == "queued" {
		output["queued"] = true
	}
	if result.TestCountByDefinitionSource != nil {
		testCountByFallbackReason := result.TestCountByDefinitionFallbackReason
		if testCountByFallbackReason == nil {
			testCountByFallbackReason = map[api.TestDefinitionFallbackReason]int{}
		}
		output["test_count_by_definition_source"] = result.TestCountByDefinitionSource
		output["test_count_by_definition_fallback_reason"] = testCountByFallbackReason
		addTestDefinitionGitRead(output, result.TestDefinitionGitRead)
	}
	if result.TestsWithSessionProfiles != nil {
		output["tests_with_session_profiles"] = result.TestsWithSessionProfiles
	}

	tests := make([]map[string]interface{}, 0, len(result.Tests))
	for _, t := range result.Tests {
		entry := map[string]interface{}{
			"test_name":     t.TestName,
			"platform":      t.Platform,
			"status":        t.Status,
			"success":       t.Success,
			"duration":      t.Duration,
			"error_message": t.ErrorMessage,
			"branch_name":   t.BranchName,
			"build_version": t.BuildVersion,
			"build_id":      t.BuildID,
		}
		if t.BranchID != "" {
			entry["branch_id"] = t.BranchID
		}
		addWorkflowAppIdentity(entry, t.AppID, t.AppName, t.BranchSource, t.GitBranchName, t.AutoGitBranchEnabled)
		if t.TaskID != "" {
			entry["task_id"] = t.TaskID
		}
		tests = append(tests, entry)
	}
	output["tests"] = tests

	data, _ := marshalPrettyJSON(output)
	fmt.Println(string(data))
}

func completedTestRunError(result *execution.RunTestResult, err error) error {
	if err == nil {
		return nil
	}
	if result == nil || strings.TrimSpace(result.TaskID) == "" {
		return err
	}

	return analytics.CompletedWithExitCode(err, analytics.CommandCompletion{
		ExitCode:     1,
		Domain:       "test_run",
		DomainStatus: failedDomainStatus(result.Status),
		Properties: map[string]interface{}{
			"test_task_id": result.TaskID,
			"test_id":      result.TestID,
			"test_status":  strings.TrimSpace(result.Status),
			"test_success": result.Success,
		},
	})
}

func completedWorkflowRunError(result *execution.RunWorkflowResult, err error) error {
	if err == nil {
		return nil
	}
	if result == nil || strings.TrimSpace(result.TaskID) == "" {
		return err
	}

	return analytics.CompletedWithExitCode(err, analytics.CommandCompletion{
		ExitCode:     1,
		Domain:       "workflow_run",
		DomainStatus: failedDomainStatus(result.Status),
		Properties: map[string]interface{}{
			"workflow_task_id":         result.TaskID,
			"workflow_id":              result.WorkflowID,
			"workflow_status":          strings.TrimSpace(result.Status),
			"workflow_success":         result.Success,
			"workflow_total_tests":     result.TotalTests,
			"workflow_completed_tests": result.CompletedTests,
			"workflow_passed_tests":    result.PassedTests,
			"workflow_failed_tests":    result.FailedTests,
		},
	})
}

func failedDomainStatus(status string) string {
	status = strings.TrimSpace(status)
	if status == "" || status == "completed" {
		return "failed"
	}
	return status
}

// resolveDeviceSelection resolves the target device pair from flags or an
// interactive picker. When interactive is true it fetches the test's platform
// via the API and presents a bubbletea selection menu. When deviceModel and
// osVersion are provided directly they are validated against the target matrix;
// a deviceModel without osVersion gets the runtime ResolveRuntime picks for it.
//
// Parameters:
//   - cmd: cobra command (used for context)
//   - testID: resolved test UUID (needed to look up platform for interactive mode)
//   - client: API client for fetching test info
//   - interactive: whether to show the interactive device picker
//   - deviceModel: explicit device model flag value (may be empty)
//   - osVersion: explicit OS version flag value (may be empty)
//
// Returns:
//   - model: resolved device model (empty string means use default)
//   - runtime: resolved OS runtime
//   - error: validation or selection error
func resolveDeviceSelection(
	cmd *cobra.Command,
	testID string,
	client *api.Client,
	interactive bool,
	deviceModel string,
	osVersion string,
) (string, string, error) {
	return resolveDeviceSelectionForTest(cmd, testID, nil, client, interactive, deviceModel, osVersion)
}

// resolveDeviceSelectionForTest is resolveDeviceSelection for a caller that
// may already hold the test; a nil knownTest is fetched.
func resolveDeviceSelectionForTest(
	cmd *cobra.Command,
	testID string,
	knownTest *api.TestSummary,
	client *api.Client,
	interactive bool,
	deviceModel string,
	osVersion string,
) (string, string, error) {
	// Non-interactive: validate the explicit pair
	if !interactive {
		if deviceModel == "" && osVersion == "" {
			return "", "", nil
		}
		if deviceModel == "" {
			return "", "", fmt.Errorf("--device-model and --os-version must both be provided")
		}
	}

	// Fetch the test once to determine the target platform.
	test := knownTest
	var err error
	if test == nil {
		test, err = client.GetTest(cmd.Context(), testID)
		if err != nil {
			if interactive {
				return "", "", fmt.Errorf("failed to fetch test for device selection: %w", err)
			}
			return "", "", fmt.Errorf("failed to fetch test for device validation: %w", err)
		}
	}
	if strings.EqualFold(strings.TrimSpace(test.Platform), "web") {
		return "", "", fmt.Errorf("test %s is a Web test, which runs in a desktop browser: drop --device-model, --os-version, and --device", testID)
	}

	targetCatalog := devicetargets.LoadCatalog(cmd.Context(), client)
	if !interactive {
		osVersion, err = resolveDeviceOSVersion(cmd, targetCatalog, test.Platform, deviceModel, osVersion)
		if err != nil {
			return "", "", err
		}
		return deviceModel, osVersion, nil
	}

	pairs, err := targetCatalog.GetAvailableTargetPairs(test.Platform)
	if err != nil {
		return "", "", err
	}
	defaultPair, _ := targetCatalog.GetDefaultPair(test.Platform)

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

	_, selected, err := ui.Select("Select device:", options, 0)
	if err != nil {
		return "", "", fmt.Errorf("device selection failed: %w", err)
	}
	if selected == "auto" {
		return "", "", nil
	}

	parts := strings.SplitN(selected, "|", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("unexpected device selection value: %q", selected)
	}
	return parts[0], parts[1], nil
}

// parseRuntimeVars parses repeatable --var KEY=VALUE flags into a map.
// Values may contain '='; empty values are allowed.
func parseRuntimeVars(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(pairs))
	for _, raw := range pairs {
		kv := strings.SplitN(raw, "=", 2)
		if len(kv) != 2 {
			return nil, fmt.Errorf("invalid --var %q: expected KEY=VALUE", raw)
		}
		key := strings.TrimSpace(kv[0])
		if key == "" {
			return nil, fmt.Errorf("invalid --var %q: empty key", raw)
		}
		if !isValidVariableName(key) {
			return nil, fmt.Errorf(
				"invalid --var %q: key %q must use letters, numbers, hyphens, or underscores; "+
					"hyphens and underscores cannot be first, last, or adjacent",
				raw,
				key,
			)
		}
		out[key] = kv[1]
	}
	return out, nil
}

// parseLaunchEnvVars parses repeatable --launch-env KEY=VALUE flags into a map.
// Only the first '=' splits, so values may contain '='; empty input returns nil.
func parseLaunchEnvVars(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(pairs))
	for _, raw := range pairs {
		kv := strings.SplitN(raw, "=", 2)
		if len(kv) != 2 {
			return nil, fmt.Errorf("invalid --launch-env %q: expected KEY=VALUE", raw)
		}
		key := strings.TrimSpace(kv[0])
		if err := launchenv.KeyError(key); err != nil {
			return nil, fmt.Errorf("invalid --launch-env %q: %w", raw, err)
		}
		out[key] = kv[1]
	}
	return out, nil
}

// splitLaunchEnvEntries splits --launch-env entries into plain KEY=VALUE values
// and secret NAME values, read from the local environment variable NAME so
// they never appear on argv or in output.
func splitLaunchEnvEntries(entries []string) (map[string]string, map[string]string, error) {
	var plainEntries []string
	secret := map[string]string{}
	for _, entry := range entries {
		if strings.Contains(entry, "=") {
			plainEntries = append(plainEntries, entry)
			continue
		}
		name := strings.TrimSpace(entry)
		value, ok := os.LookupEnv(name)
		if !ok || value == "" {
			return nil, nil, fmt.Errorf("--launch-env %s reads the local environment variable %s, which is unset or empty", name, name)
		}
		secret[name] = value
	}
	plain, err := parseLaunchEnvVars(plainEntries)
	if err != nil {
		return nil, nil, err
	}
	if len(secret) == 0 {
		secret = nil
	}
	return plain, secret, nil
}

// parseLaunchEnvWithSecrets parses --launch-env entries into every value by key
// and the sorted keys whose values are secret, which reports and run logs then
// record by key only.
func parseLaunchEnvWithSecrets(entries []string) (map[string]string, []string, error) {
	values, secret, err := splitLaunchEnvEntries(entries)
	if err != nil || len(secret) == 0 {
		return values, nil, err
	}
	if values == nil {
		values = make(map[string]string, len(secret))
	}
	secretKeys := make([]string, 0, len(secret))
	for name, value := range secret {
		if err := launchenv.KeyError(name); err != nil {
			return nil, nil, fmt.Errorf("invalid --launch-env %q: %w", name, err)
		}
		if _, isPlain := values[name]; isPlain {
			return nil, nil, fmt.Errorf("--launch-env %s is given both as %s=VALUE and as a secret name; pass it once", name, name)
		}
		values[name] = value
		secretKeys = append(secretKeys, name)
	}
	slices.Sort(secretKeys)
	return values, secretKeys, nil
}

// parseLocation parses a "lat,lng" string into float64 values.
// Validates that latitude is in [-90, 90] and longitude is in [-180, 180].
func parseLocation(s string) (float64, float64, error) {
	parts := strings.SplitN(s, ",", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid --location format: expected lat,lng (e.g. 37.7749,-122.4194)")
	}

	lat, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid latitude: %v", err)
	}

	lng, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid longitude: %v", err)
	}

	if lat < -90 || lat > 90 {
		return 0, 0, fmt.Errorf("latitude must be between -90 and 90 (got %.6f)", lat)
	}
	if lng < -180 || lng > 180 {
		return 0, 0, fmt.Errorf("longitude must be between -180 and 180 (got %.6f)", lng)
	}

	return lat, lng, nil
}
