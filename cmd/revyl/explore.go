package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/buildselection"
	"github.com/revyl/cli/internal/config"
	startdevice "github.com/revyl/cli/internal/device"
	"github.com/revyl/cli/internal/devicetargets"
	"github.com/revyl/cli/internal/execution"
	"github.com/revyl/cli/internal/launchvars"
	"github.com/revyl/cli/internal/sessionprofile"
	"github.com/revyl/cli/internal/ui"
)

const (
	defaultExplorePollInterval = 3 * time.Second
	defaultExploreTimeout      = 45 * time.Minute
)

type appLookupAPI interface {
	GetApp(context.Context, string) (*api.App, error)
	SearchApps(context.Context, string, string, int) (*api.CLIPaginatedAppsResponse, error)
}

type exploreAPI interface {
	GetApp(context.Context, string) (*api.App, error)
	SearchApps(context.Context, string, string, int) (*api.CLIPaginatedAppsResponse, error)
	ListOrgLaunchVariables(context.Context) (*api.OrgLaunchVariablesResponse, error)
	GetSessionProfileStartCapabilities(context.Context) ([]string, error)
	LaunchExploration(context.Context, string, *api.ExplorationLaunchRequest) (*api.ExplorationLaunchResponse, error)
	GetExploration(context.Context, string) (*api.ExplorationRunResponse, error)
	GetExplorationReport(context.Context, string) (*api.ExplorationRunReportResponse, error)
	CancelExploration(context.Context, string) (*api.ExplorationCancelResponse, error)
}

var (
	exploreNewClient = func(apiKey string, devMode bool) exploreAPI {
		return api.NewClientWithDevMode(apiKey, devMode)
	}
	explorePollInterval = defaultExplorePollInterval
	exploreSignals      = func() (<-chan os.Signal, func()) {
		ch := make(chan os.Signal, 2)
		signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
		return ch, func() { signal.Stop(ch) }
	}
)

var exploreCmd = &cobra.Command{
	Use:   "explore",
	Short: "Explore an app and build its Atlas map",
}

var exploreRunCmd = &cobra.Command{
	Use:   "run [app-name|app-id]",
	Short: "Start an app exploration",
	Long: `Start an app exploration. Omit the app to use the project's configured app.
Use --platform when the project maps more than one app.

--orientation, --fold-state, --locale and --font-size set the state every
explorer's device starts in before the app launches, as revyl device start does.
--fold-state needs --device-model "iPhone Duo". These flags are iOS and Android only.

` + runtimeBuildSelectionHelp,
	Example: `  revyl explore run "My App"
  revyl explore run "My App" --all-branches
  revyl explore run "My App" --branch staging
  revyl explore run "My App" --orientation landscape --locale fr_FR --font-size ax-xl
  revyl explore run "My App" --device-model "iPhone Duo" --fold-state unfolded
  revyl explore run "My App" --session-profile signed-in`,
	Args: cobra.MaximumNArgs(1),
	RunE: runExploreRun,
}

var exploreStatusCmd = &cobra.Command{
	Use:   "status <run-id>",
	Short: "Show exploration progress",
	Args:  cobra.ExactArgs(1),
	RunE:  runExploreStatus,
}

var exploreCancelCmd = &cobra.Command{
	Use:   "cancel <run-id>",
	Short: "Cancel an exploration",
	Args:  cobra.ExactArgs(1),
	RunE:  runExploreCancel,
}

var (
	exploreBranchName            string
	exploreBuildSelection        string
	exploreAllBranches           bool
	exploreBuildID               string
	explorePlatform              string
	exploreExplorerCount         int
	exploreStrategy              string
	exploreInstructions          string
	exploreAuthInstructions      string
	exploreInstructionsFile      string
	exploreLaunchVars            []string
	exploreLaunchEnv             []string
	exploreNoInheritedLaunchVars bool
	exploreSessionProfile        string
	exploreDeviceModel           string
	exploreOSVersion             string
	exploreOrientation           string
	exploreFoldState             string
	exploreLocale                string
	exploreFontSize              string
	exploreMaxDuration           time.Duration
	exploreIdleTimeout           time.Duration
	exploreTimeout               time.Duration
	exploreNoWait                bool
	exploreOpen                  bool
)

func init() {
	exploreCmd.AddCommand(exploreRunCmd, exploreStatusCmd, exploreCancelCmd)
	configureExploreRunFlags(exploreRunCmd)

	for _, flag := range []string{
		"build-id", "build-selection", allBranchesFlagName, "platform", "explorers", "strategy", "instructions",
		"auth-instructions", "launch-var", "launch-env", "no-inherited-launch-vars",
		"device-model", "os-version", "max-duration", "idle-timeout", "timeout",
		"no-wait", "open",
	} {
		analytics.MarkFlagValue(exploreRunCmd, flag)
	}
}

func configureExploreRunFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&exploreBuildID, "build-id", "", "Explore an exact build ID (otherwise follows the selected branch's default build)")
	cmd.Flags().StringVar(&exploreBranchName, "branch", "", "Revyl branch to explore (default: Git branch when enabled in app settings, else app default)")
	cmd.Flags().StringVar(&exploreBuildSelection, "build-selection", "", "inherit (Automatic) or latest (ignore the branch pin); exact build: --build-id")
	cmd.Flags().BoolVar(&exploreAllBranches, allBranchesFlagName, false, allBranchesFlagUsage)
	cmd.Flags().StringVar(&explorePlatform, "platform", "", "Configured platform mapping: ios, android, or web")
	cmd.Flags().IntVar(&exploreExplorerCount, "explorers", 3, "Number of parallel explorers")
	cmd.Flags().StringVar(&exploreStrategy, "strategy", "balanced", "Exploration strategy: balanced, surface-sweep, journey-focus, or hard-edges")
	cmd.Flags().StringVar(&exploreInstructions, "instructions", "", "Instructions shared by every explorer (max 4000 characters)")
	cmd.Flags().StringVar(&exploreInstructionsFile, "instructions-file", "", "Read --instructions from a file, or - for stdin (max 4000 characters)")
	cmd.Flags().StringVar(&exploreAuthInstructions, "auth-instructions", "", "Authentication guidance shared by every explorer (max 4000 characters)")
	cmd.Flags().StringArrayVar(&exploreLaunchVars, "launch-var", nil, "Stored launch variable key or ID (repeatable)")
	cmd.Flags().StringArrayVar(&exploreLaunchEnv, "launch-env", nil, "Inline launch variable KEY=VALUE (repeatable; avoid secrets)")
	cmd.Flags().BoolVar(&exploreNoInheritedLaunchVars, "no-inherited-launch-vars", false, "Ignore inherited launch variables")
	cmd.Flags().StringVar(&exploreSessionProfile, "session-profile", "", exploreSessionProfileFlagUsage)
	cmd.Flags().StringVar(&exploreDeviceModel, "device-model", "", "Device model target")
	cmd.Flags().StringVar(&exploreOSVersion, "os-version", "", "Target OS version (e.g. \"iOS 18.5\" or 18.5)")
	cmd.Flags().StringVar(&exploreOrientation, "orientation", "", "Orientation every explorer's device starts in, before the app launches (portrait or landscape)")
	cmd.Flags().StringVar(&exploreFoldState, "fold-state", "", "Start every explorer's foldable iPhone Duo folded or unfolded, before the app launches (needs --device-model \"iPhone Duo\")")
	cmd.Flags().StringVar(&exploreLocale, "locale", "", "Locale every explorer's device starts in (e.g. en_US, fr_FR)")
	cmd.Flags().StringVar(&exploreFontSize, "font-size", "", startFontSizeFlagUsage)
	cmd.Flags().DurationVar(&exploreMaxDuration, "max-duration", 30*time.Minute, "Maximum exploration duration (at most 90m; web: at most 30m)")
	cmd.Flags().DurationVar(&exploreIdleTimeout, "idle-timeout", 15*time.Minute, "Stop an idle explorer after this duration (web: at most 60m)")
	cmd.Flags().DurationVar(&exploreTimeout, "timeout", defaultExploreTimeout, "Maximum time to wait locally")
	cmd.Flags().BoolVar(&exploreNoWait, "no-wait", false, "Return after the exploration is queued")
	cmd.Flags().BoolVar(&exploreOpen, "open", false, "Open the report in a browser")
}

type exploreOutput struct {
	AutoGitBranchEnabled *bool                    `json:"auto_git_branch_enabled,omitempty"`
	BranchSource         api.BranchSource         `json:"branch_source,omitempty"`
	GitBranchName        string                   `json:"git_branch_name,omitempty"`
	RunID                string                   `json:"run_id"`
	AppID                string                   `json:"app_id"`
	BuildID              string                   `json:"build_id"`
	BranchID             string                   `json:"branch_id,omitempty"`
	BranchName           string                   `json:"branch_name,omitempty"`
	ExecutionStatus      string                   `json:"execution_status"`
	AtlasStatus          string                   `json:"atlas_status"`
	CustomerStatus       string                   `json:"customer_status"`
	Outcome              string                   `json:"outcome"`
	BlockedReason        string                   `json:"blocked_reason,omitempty"`
	FailureReason        string                   `json:"failure_reason,omitempty"`
	ReportURL            string                   `json:"report_url"`
	ExplorersRequested   int                      `json:"explorers_requested"`
	ExplorersLaunched    int                      `json:"explorers_launched"`
	CompletedExplorers   int                      `json:"completed_explorers"`
	TotalExplorers       int                      `json:"total_explorers"`
	ExplorerSessions     []exploreExplorerSession `json:"explorer_sessions,omitempty"`
	FindingsCount        int                      `json:"findings_count"`
	Success              bool                     `json:"success"`
}

type exploreExplorerSession struct {
	DeviceSessionID string `json:"device_session_id"`
	SessionStatus   string `json:"session_status"`
	ReportURL       string `json:"report_url"`
	ErrorMessage    string `json:"error_message,omitempty"`
}

type exploreProgress struct {
	ExecutionStatus string
	AtlasStatus     string
	Completed       int
	Total           int
}

func runExploreRun(cmd *cobra.Command, args []string) error {
	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}
	devMode, _ := cmd.Flags().GetBool("dev")
	jsonOutput, _ := cmd.Flags().GetBool("json")
	quiet, _ := cmd.Flags().GetBool("quiet")
	client := exploreNewClient(apiKey, devMode)

	request, app, err := buildExploreLaunchRequest(cmd, client, args)
	if err != nil {
		return err
	}

	if !jsonOutput && !quiet {
		fmt.Fprintf(cmd.ErrOrStderr(), "Starting exploration of %s with %d explorers...\n", app.Name, exploreExplorerCount)
		if request.SessionProfile != nil && request.SessionProfile.Name != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Every explorer starts with session profile %s\n", *request.SessionProfile.Name)
		}
	}
	launch, err := client.LaunchExploration(cmd.Context(), app.ID, request)
	if err != nil {
		return fmt.Errorf("launch exploration: %w", err)
	}

	output := exploreOutputFromRun(
		launch.Run,
		nil,
		launch.ReportUrl,
		exploreExplorerCount,
		devMode,
	)
	if notice := ui.BranchSelectionNotice(output.GitBranchName, output.BranchName, string(output.BranchSource), output.AutoGitBranchEnabled); notice != "" && !quiet {
		fmt.Fprintln(cmd.ErrOrStderr(), notice)
	}
	if !quiet && exploreConcurrencyWasTrimmed(output) {
		if exploreRunIsFree(launch.Run) {
			fmt.Fprintf(
				cmd.ErrOrStderr(),
				"Your free first exploration runs %d explorers.\n",
				output.ExplorersLaunched,
			)
		} else {
			fmt.Fprintf(
				cmd.ErrOrStderr(),
				"Warning: available concurrency trimmed explorers from %d to %d.\n",
				output.ExplorersRequested,
				output.ExplorersLaunched,
			)
			fmt.Fprintln(cmd.ErrOrStderr(), api.ConcurrencyUpgradeHint)
		}
	}

	if exploreOpen && strings.TrimSpace(launch.ReportUrl) != "" {
		if err := runOpenBrowserFn(launch.ReportUrl); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not open report: %v\n", err)
		}
	}

	if exploreNoWait {
		output.Outcome = "queued"
		return writeExploreOutput(cmd, output, jsonOutput)
	}

	monitorCtx, cancel := context.WithTimeout(cmd.Context(), exploreTimeout)
	defer cancel()

	report, monitorErr := monitorExploration(
		monitorCtx,
		client,
		launch.Run.Id,
		cmd.ErrOrStderr(),
		!quiet,
	)
	if report != nil {
		output = exploreOutputFromRun(
			report.Run,
			report,
			launch.ReportUrl,
			exploreExplorerCount,
			devMode,
		)
	}
	if monitorErr != nil {
		if monitorCtx.Err() == context.DeadlineExceeded {
			output.Outcome = "timeout"
			output.Success = false
		}
		_ = writeExploreOutput(cmd, output, jsonOutput)
		return completedExploreError(output, monitorErr)
	}

	if err := writeExploreOutput(cmd, output, jsonOutput); err != nil {
		return err
	}
	if !output.Success {
		return completedExploreError(output, fmt.Errorf("exploration ended with outcome %s", output.Outcome))
	}
	return nil
}

func runExploreStatus(cmd *cobra.Command, args []string) error {
	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}
	if _, err := uuid.Parse(args[0]); err != nil {
		return fmt.Errorf("invalid run ID %q", args[0])
	}
	devMode, _ := cmd.Flags().GetBool("dev")
	jsonOutput, _ := cmd.Flags().GetBool("json")
	client := exploreNewClient(apiKey, devMode)
	report, err := client.GetExplorationReport(cmd.Context(), args[0])
	if err != nil {
		return fmt.Errorf("get exploration status: %w", err)
	}
	output := exploreOutputFromRun(
		report.Run,
		report,
		exploreReportURL(devMode, report.Run.Id),
		exploreConfiguredLaneCount(report.Run),
		devMode,
	)
	if err := writeExploreOutput(cmd, output, jsonOutput); err != nil {
		return err
	}
	if isExploreTerminal(report.Run) && !output.Success {
		return completedExploreError(output, fmt.Errorf("exploration ended with outcome %s", output.Outcome))
	}
	return nil
}

func runExploreCancel(cmd *cobra.Command, args []string) error {
	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}
	if _, err := uuid.Parse(args[0]); err != nil {
		return fmt.Errorf("invalid run ID %q", args[0])
	}
	devMode, _ := cmd.Flags().GetBool("dev")
	jsonOutput, _ := cmd.Flags().GetBool("json")
	client := exploreNewClient(apiKey, devMode)
	result, err := client.CancelExploration(cmd.Context(), args[0])
	if err != nil {
		return fmt.Errorf("cancel exploration: %w", err)
	}
	output := exploreCancelOutput(result, devMode)
	return writeExploreOutput(cmd, output, jsonOutput)
}

func exploreCancelOutput(result *api.ExplorationCancelResponse, devMode bool) exploreOutput {
	return exploreOutput{
		RunID:           result.RunId,
		ExecutionStatus: result.ExecutionStatus,
		Outcome:         strings.ToLower(strings.TrimSpace(result.ExecutionStatus)),
		ReportURL:       exploreReportURL(devMode, result.RunId),
	}
}

func buildExploreLaunchRequest(
	cmd *cobra.Command,
	client exploreAPI,
	args []string,
) (*api.ExplorationLaunchRequest, *api.App, error) {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	buildSelection, err := resolveAllBranchesSelection(allBranchesFlagName, exploreAllBranches, "build-selection", exploreBuildSelection,
		allBranchesConflict{flag: "--branch", set: exploreBranchName != ""},
		allBranchesConflict{flag: "--build-id", set: strings.TrimSpace(exploreBuildID) != ""},
	)
	if err != nil {
		return nil, nil, err
	}
	if err := execution.ValidateRuntimeBuildSelection("", exploreBranchName, buildSelection, exploreBuildID); err != nil {
		return nil, nil, err
	}
	platform, err := normalizeExplorePlatform(explorePlatform)
	if err != nil {
		return nil, nil, err
	}
	strategy, err := normalizeExploreStrategy(exploreStrategy)
	if err != nil {
		return nil, nil, err
	}
	if exploreExplorerCount < 1 || exploreExplorerCount > 100 {
		return nil, nil, fmt.Errorf("--explorers must be between 1 and 100")
	}
	if exploreTimeout <= 0 {
		return nil, nil, fmt.Errorf("--timeout must be greater than zero")
	}
	instructions, instructionsFlag, err := readExploreInstructions(cmd)
	if err != nil {
		return nil, nil, err
	}
	if err := validateExploreInstructionsLength(instructionsFlag, instructions); err != nil {
		return nil, nil, err
	}
	authInstructions := strings.TrimSpace(exploreAuthInstructions)
	if err := validateExploreInstructionsLength("--auth-instructions", authInstructions); err != nil {
		return nil, nil, err
	}

	app, err := resolveExploreApp(ctx, client, args, platform)
	if err != nil {
		return nil, nil, err
	}
	appPlatform, err := normalizeExplorePlatform(app.Platform)
	if err != nil {
		return nil, nil, fmt.Errorf("app %s has unsupported platform %q", app.ID, app.Platform)
	}
	if platform != "" && platform != appPlatform {
		return nil, nil, fmt.Errorf("--platform %s does not match app platform %s", platform, appPlatform)
	}
	platform = appPlatform
	maxDuration, maxIdleTimeout := 90*time.Minute, 2*time.Hour
	if platform == "web" {
		for _, name := range []string{"device-model", "os-version", "launch-var", "launch-env", "no-inherited-launch-vars", "orientation", "fold-state", "locale", "font-size"} {
			if cmd.Flags().Changed(name) {
				return nil, nil, fmt.Errorf("--%s is not available on platform web", name)
			}
		}
		maxDuration, maxIdleTimeout = 30*time.Minute, time.Hour
	}
	if err := validateExploreDuration("--max-duration", exploreMaxDuration, time.Minute, maxDuration); err != nil {
		return nil, nil, err
	}
	if err := validateExploreDuration("--idle-timeout", exploreIdleTimeout, time.Minute, maxIdleTimeout); err != nil {
		return nil, nil, err
	}

	request := &api.ExplorationLaunchRequest{
		Platform:           stringPointer(platform),
		LaneCount:          intPointer(exploreExplorerCount),
		SwarmStrategy:      stringPointer(strategy),
		MaxDurationSeconds: intPointer(int(exploreMaxDuration.Seconds())),
		IdleTimeoutSeconds: intPointer(int(exploreIdleTimeout.Seconds())),
	}
	if instructions != "" {
		request.SeedInstructions = &instructions
	}
	if authInstructions != "" {
		request.AuthInstructions = &authInstructions
	}
	profile, err := resolveExploreSessionProfile(cmd, client, authInstructions != "")
	if err != nil {
		return nil, nil, err
	}
	if profile.Instruction != nil {
		name := profile.Instruction.Name
		request.SessionProfile = &api.SessionProfileInstruction{Instruction: profile.Instruction.Instruction, Name: &name}
		request.SessionProfileSource = profile.Source
	}
	if exploreBranchName != "" {
		request.BranchName = &exploreBranchName
	}
	if buildSelection != "" {
		mode := api.BuildSelectionMode(buildSelection)
		request.BuildSelection = &mode
	}
	if value := strings.TrimSpace(exploreBuildID); value != "" {
		parsed, parseErr := uuid.Parse(value)
		if parseErr != nil {
			return nil, nil, fmt.Errorf("invalid --build-id %q", value)
		}
		request.BuildId = &parsed
	}
	if platform == "web" {
		return request, app, nil
	}

	inlineEnv, err := parseLaunchEnvVars(exploreLaunchEnv)
	if err != nil {
		return nil, nil, err
	}
	inheritedIDs, err := launchvars.LoadInheritedIDs(exploreNoInheritedLaunchVars)
	if err != nil {
		return nil, nil, fmt.Errorf("load inherited launch variables: %w", err)
	}
	launchIDs, err := startdevice.ResolveLaunchConfigurationSelection(
		ctx,
		client,
		inheritedIDs,
		exploreLaunchVars,
		nil,
	)
	if err != nil {
		return nil, nil, err
	}
	typedLaunchIDs := make([]uuid.UUID, 0, len(launchIDs))
	for _, id := range launchIDs {
		parsed, parseErr := uuid.Parse(id)
		if parseErr != nil {
			return nil, nil, fmt.Errorf("invalid launch variable ID %q: %w", id, parseErr)
		}
		typedLaunchIDs = append(typedLaunchIDs, parsed)
	}
	deviceModel := strings.TrimSpace(exploreDeviceModel)
	if deviceModel != "" {
		request.DeviceModel = &deviceModel
	}
	startState, err := exploreStartDeviceState(platform, deviceModel)
	if err != nil {
		return nil, nil, err
	}
	if startState != nil {
		request.RunConfig = &api.TestRunConfig{ExecutionMode: startState}
	}
	if value := strings.TrimSpace(exploreOSVersion); value != "" {
		if devicetargets.IsBareRuntime(value) {
			targetsClient, _ := client.(devicetargets.LiveTargetsClient)
			value = devicetargets.LoadCatalog(ctx, targetsClient).NormalizeRuntime(platform, value)
		}
		request.OsVersion = &value
	}
	if len(typedLaunchIDs) > 0 {
		request.LaunchEnvVarIds = &typedLaunchIDs
	}
	if len(inlineEnv) > 0 {
		request.EnvVars = &inlineEnv
	}
	if exploreBranchName == "" && exploreBuildID == "" && api.BuildSelectionMode(buildSelection) != api.BuildSelectionModeLatestAllBranches {
		workDir, err := os.Getwd()
		if err != nil {
			return nil, nil, fmt.Errorf("get exploration source directory: %w", err)
		}
		gitBranch, err := buildselection.DetectGitBranch(ctx, buildselection.GitBranchOptions{WorkDir: workDir})
		if err != nil {
			return nil, nil, fmt.Errorf("detect Git branch for exploration: %w", err)
		}
		if gitBranch.Name != "" {
			request.GitBranchName = &gitBranch.Name
		}
	}

	return request, app, nil
}

// resolveExploreSessionProfile resolves the session profile every explorer
// starts with the way device starts resolve theirs: --session-profile, else
// the checkout's session.default_profile, sent by name with the checkout's
// project and Git branch for Revyl to read from Git, since a launch carries no
// checkout files. Outside a checkout an omitted pick sends nothing. The
// implicit default is skipped beside --auth-instructions, which Revyl refuses
// a profile with, and on a backend that doesn't take exploration picks yet.
// It records the session_profile_pick analytics value of what it resolves.
func resolveExploreSessionProfile(cmd *cobra.Command, backend sessionprofile.StartCapabilityLister, hasAuthInstructions bool) (sessionprofile.Start, error) {
	start, err := resolveExploreSessionProfilePick(cmd, backend, hasAuthInstructions)
	if err == nil && start.Pick != "" {
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Properties: map[string]any{"session_profile_pick": string(start.Pick)}})
	}
	return start, err
}

func resolveExploreSessionProfilePick(cmd *cobra.Command, backend sessionprofile.StartCapabilityLister, hasAuthInstructions bool) (sessionprofile.Start, error) {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	quiet, _ := cmd.Flags().GetBool("quiet")
	pick := strings.TrimSpace(exploreSessionProfile)
	if pick == config.NoSessionProfile {
		return sessionprofile.Start{Pick: sessionprofile.PickNone}, nil
	}
	explicit := pick != ""
	if explicit && !config.ValidSessionProfileName(pick) {
		return sessionprofile.Start{}, analytics.WithSafeDiagnostic(sessionprofile.InvalidPickRefusal("--session-profile %q isn't a session profile name: use 1-64 lowercase letters, digits or hyphens, or none", pick), "session profile pick is not usable")
	}
	project, err := resolveLocalProjectConfiguration()
	if err != nil {
		if explicit {
			return sessionprofile.Start{}, actionableLocalConfigError(err)
		}
		return sessionprofile.Start{}, nil
	}
	var session config.AuthoredSession
	if project.Authored.Session != nil {
		session = *project.Authored.Session
	}
	resolved, err := sessionprofile.ResolvePick(session, project.ConfigPath, pick)
	if err != nil {
		return sessionprofile.Start{}, analytics.WithSafeDiagnostic(err, "session profile is not defined")
	}
	if resolved.Name == "" {
		return sessionprofile.Start{Pick: sessionprofile.PickNone}, nil
	}
	if !explicit {
		skipReason := ""
		if hasAuthInstructions {
			skipReason = "--auth-instructions signs the explorers in instead"
		} else if supported, err := sessionprofile.StartCapabilitySupported(ctx, backend, sessionprofile.BackendCapabilityExplorationRunSessionProfilePicks); err != nil {
			return sessionprofile.Start{}, fmt.Errorf("session.default_profile %s: could not check whether the Revyl backend runs session profiles on explorations: %w", resolved.Name, err)
		} else if !supported {
			skipReason = "this Revyl backend doesn't run session profiles on explorations yet"
		}
		if skipReason != "" {
			if !quiet {
				fmt.Fprintf(cmd.ErrOrStderr(), "Not running session.default_profile %s: %s; pass --session-profile none to skip it without this notice\n", resolved.Name, skipReason)
			}
			return sessionprofile.Start{Pick: sessionprofile.PickNone}, nil
		}
	} else if err := sessionprofile.RequireStartCapability(ctx, backend, sessionprofile.BackendCapabilityExplorationRunSessionProfilePicks, "--session-profile on revyl explore run"); err != nil {
		return sessionprofile.Start{}, err
	}
	start, err := sessionprofile.ResolveStart(ctx, sessionprofile.StartOptions{
		Session:     session,
		ProjectRoot: project.ProjectRoot,
		ConfigPath:  project.ConfigPath,
		Pick:        resolved.Name,
		Asked:       explicit,
	})
	if err != nil {
		return sessionprofile.Start{}, analytics.WithSafeDiagnostic(err, "session profile is not usable")
	}
	start.Pick = resolved.Source
	return start, nil
}

func resolveExploreApp(
	ctx context.Context,
	client appLookupAPI,
	args []string,
	platform string,
) (*api.App, error) {
	if len(args) == 1 {
		app, err := resolveExploreAppNameOrID(ctx, client, args[0])
		if err != nil {
			return nil, err
		}
		return app, nil
	}

	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("get working directory: %w", err)
	}
	project, err := config.ResolveProjectContext(cwd, "")
	if err != nil {
		return nil, actionableLocalConfigError(err)
	}
	return resolveCanonicalConfiguredExploreApp(ctx, client, project, platform)
}

func resolveCanonicalConfiguredExploreApp(
	ctx context.Context,
	client appLookupAPI,
	project *config.ProjectContext,
	platform string,
) (*api.App, error) {
	configured := make(map[string]struct{})
	for _, profile := range project.Aggregate.Profiles {
		for _, recipe := range profile.Configurations {
			if platform != "" && recipe.Platform != platform {
				continue
			}
			if recipe.AppID != nil && strings.TrimSpace(*recipe.AppID) != "" {
				configured[strings.TrimSpace(*recipe.AppID)] = struct{}{}
			}
		}
	}
	if len(configured) == 0 {
		if platform != "" {
			return nil, fmt.Errorf("no configured app for platform %s; pass an app name or ID", platform)
		}
		return nil, fmt.Errorf("no configured app found; pass an app name or ID")
	}
	if len(configured) > 1 {
		if platform != "" {
			return nil, fmt.Errorf("multiple %s apps are configured across build profiles; pass an explicit app name or ID", platform)
		}
		return nil, fmt.Errorf("multiple configured apps found; pass --platform ios|android|web or an app name or ID")
	}
	appID := ""
	for configuredAppID := range configured {
		appID = configuredAppID
	}

	app, err := client.GetApp(ctx, appID)
	if err != nil {
		return nil, fmt.Errorf("resolve configured app %s: %w", appID, err)
	}
	return app, nil
}

func resolveConfiguredExploreApp(
	ctx context.Context,
	client exploreAPI,
	cfg *config.ProjectConfig,
	platform string,
) (*api.App, error) {
	appID := ""
	if platform != "" {
		appID = execution.ResolveConfiguredAppID(cfg, platform)
		if appID == "" {
			return nil, fmt.Errorf("no configured app for platform %s; pass an app name or ID", platform)
		}
	} else {
		configured := make(map[string]struct{})
		for _, platformConfig := range cfg.Build.Platforms {
			if id := strings.TrimSpace(platformConfig.AppID); id != "" {
				configured[id] = struct{}{}
			}
		}
		if len(configured) == 0 {
			return nil, fmt.Errorf("no configured app found; pass an app name or ID")
		}
		if len(configured) > 1 {
			return nil, fmt.Errorf("multiple configured apps found; pass --platform ios|android|web or an app name or ID")
		}
		for id := range configured {
			appID = id
		}
	}

	app, err := client.GetApp(ctx, appID)
	if err != nil {
		return nil, fmt.Errorf("resolve configured app %s: %w", appID, err)
	}
	return app, nil
}

func resolveExploreAppNameOrID(ctx context.Context, client appLookupAPI, nameOrID string) (*api.App, error) {
	needle := strings.TrimSpace(nameOrID)
	if needle == "" {
		return nil, fmt.Errorf("app name or ID cannot be empty")
	}
	if _, err := uuid.Parse(needle); err == nil {
		app, getErr := client.GetApp(ctx, needle)
		if getErr != nil {
			return nil, fmt.Errorf("resolve app %s: %w", needle, getErr)
		}
		return app, nil
	}

	result, err := client.SearchApps(ctx, needle, "", 20)
	if err != nil {
		return nil, fmt.Errorf("search apps: %w", err)
	}
	match, err := selectExactNameApp(result.Items, needle)
	if err != nil {
		return nil, err
	}
	return &match, nil
}

func monitorExploration(
	ctx context.Context,
	client exploreAPI,
	runID string,
	progressWriter io.Writer,
	showProgress bool,
) (*api.ExplorationRunReportResponse, error) {
	ticker := time.NewTicker(explorePollInterval)
	defer ticker.Stop()

	sigCh, stopSignals := exploreSignals()
	defer stopSignals()

	var last exploreProgress
	first := true
	for {
		report, err := client.GetExplorationReport(ctx, runID)
		if err != nil {
			return nil, fmt.Errorf("monitor exploration: %w", err)
		}
		current := exploreProgressFromReport(report)
		if showProgress && (first || current != last) {
			fmt.Fprintf(
				progressWriter,
				"Explore %s · Atlas %s · explorers %d/%d complete\n",
				current.ExecutionStatus,
				current.AtlasStatus,
				current.Completed,
				current.Total,
			)
		}
		last = current
		first = false
		if isExploreTerminal(report.Run) {
			return report, nil
		}

		select {
		case <-ctx.Done():
			return report, fmt.Errorf("stopped waiting for exploration %s: %w", runID, ctx.Err())
		case <-ticker.C:
			continue
		case <-sigCh:
			fmt.Fprintln(progressWriter, "Cancelling exploration... Press Ctrl-C again to stop waiting.")
			cancelResult := make(chan error, 1)
			go func() {
				cancelCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				_, cancelErr := client.CancelExploration(cancelCtx, runID)
				cancelResult <- cancelErr
			}()
			select {
			case cancelErr := <-cancelResult:
				if cancelErr != nil {
					return report, fmt.Errorf("cancel exploration: %w", cancelErr)
				}
				refreshCtx, refreshCancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer refreshCancel()
				return client.GetExplorationReport(refreshCtx, runID)
			case <-sigCh:
				return report, fmt.Errorf("forced stop while cancellation was in progress")
			case <-ctx.Done():
				return report, fmt.Errorf("stopped waiting for cancellation: %w", ctx.Err())
			}
		}
	}
}

func exploreProgressFromReport(report *api.ExplorationRunReportResponse) exploreProgress {
	return exploreProgress{
		ExecutionStatus: report.Run.ExecutionStatus,
		AtlasStatus:     report.Run.AtlasStatus,
		Completed:       pointerInt(report.CompletedChildren),
		Total:           pointerInt(report.TotalChildren),
	}
}

func exploreOutputFromRun(
	run api.ExplorationRunResponse,
	report *api.ExplorationRunReportResponse,
	reportURL string,
	requested int,
	devMode bool,
) exploreOutput {
	configured := exploreConfiguredLaneCount(run)
	total := configured
	completed := terminalExploreSessionCount(run)
	if report != nil {
		if value := pointerInt(report.TotalChildren); value > 0 {
			total = value
		}
		completed = pointerInt(report.CompletedChildren)
	}
	buildID := ""
	if run.BuildId != nil {
		buildID = *run.BuildId
	}
	findingsCount := 0
	if run.Findings != nil {
		findingsCount = len(*run.Findings)
	}
	var branchSource api.BranchSource
	var autoGitBranchEnabled *bool
	gitBranchName := ""
	if run.Config != nil {
		if value, ok := (*run.Config)["branch_source"].(string); ok && api.BranchSource(value).Valid() {
			branchSource = api.BranchSource(value)
		}
		gitBranchName, _ = (*run.Config)["git_branch_name"].(string)
		if value, ok := (*run.Config)["auto_git_branch_enabled"].(bool); ok {
			autoGitBranchEnabled = &value
		}
	}
	errorMessagesByDeviceSessionID := map[string]string{}
	if report != nil && report.Children != nil {
		for _, child := range *report.Children {
			if errorMessage := stringValue(child.ErrorMessage); errorMessage != "" {
				errorMessagesByDeviceSessionID[stringValue(child.SessionId)] = errorMessage
			}
		}
	}
	var explorerSessions []exploreExplorerSession
	for _, session := range pointerSessions(run.Sessions) {
		deviceSessionID := stringValue(session.SessionId)
		if deviceSessionID == "" {
			continue
		}
		explorerSessions = append(explorerSessions, exploreExplorerSession{
			DeviceSessionID: deviceSessionID,
			SessionStatus:   stringValue(session.SessionStatus),
			ReportURL:       organizationSessionLink(devMode, deviceSessionID),
			ErrorMessage:    errorMessagesByDeviceSessionID[deviceSessionID],
		})
	}
	outcome, success := exploreOutcome(run)
	failureReason := ""
	if !success && isExploreTerminal(run) {
		failureReason = exploreFailureReason(run, report)
	}
	return exploreOutput{
		BranchSource:         branchSource,
		AutoGitBranchEnabled: autoGitBranchEnabled,
		GitBranchName:        gitBranchName,
		RunID:                run.Id,
		AppID:                run.AppId,
		BuildID:              buildID,
		BranchID:             stringValue(run.BranchId),
		BranchName:           stringValue(run.BranchName),
		ExecutionStatus:      run.ExecutionStatus,
		AtlasStatus:          run.AtlasStatus,
		CustomerStatus:       run.CustomerStatus,
		Outcome:              outcome,
		BlockedReason:        exploreBlockedReason(run),
		FailureReason:        failureReason,
		ReportURL:            reportURL,
		ExplorersRequested:   requested,
		ExplorersLaunched:    configured,
		CompletedExplorers:   completed,
		TotalExplorers:       total,
		ExplorerSessions:     explorerSessions,
		FindingsCount:        findingsCount,
		Success:              success,
	}
}

func exploreFailureReason(
	run api.ExplorationRunResponse,
	report *api.ExplorationRunReportResponse,
) string {
	if run.Summary != nil {
		for _, key := range []string{"dispatch_error", "parent_workflow_error"} {
			if reason, ok := (*run.Summary)[key].(string); ok && strings.TrimSpace(reason) != "" {
				return strings.TrimSpace(reason)
			}
		}
	}
	if report == nil || report.Children == nil {
		return ""
	}
	for _, child := range *report.Children {
		if reason := strings.TrimSpace(stringValue(child.ErrorMessage)); reason != "" {
			return reason
		}
		if child.Outcome != nil {
			if reason := strings.TrimSpace(stringValue(child.Outcome.Detail)); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func exploreOutcome(run api.ExplorationRunResponse) (string, bool) {
	executionStatus := strings.ToLower(strings.TrimSpace(run.ExecutionStatus))
	atlasStatus := strings.ToLower(strings.TrimSpace(run.AtlasStatus))
	mapReady := strings.EqualFold(strings.TrimSpace(run.CustomerStatus), "ready")

	if !mapReady && exploreBlockedReason(run) != "" && isExploreTerminal(run) {
		return "blocked", false
	}
	if executionStatus == "cancelled" {
		return "cancelled", false
	}
	if !isExploreTerminal(run) {
		return executionStatus, false
	}
	if mapReady {
		if atlasStatus == "partial" {
			return "partial", true
		}
		if hasBlockedSetupFinding(run) {
			return "blocked", true
		}
		return "completed", true
	}
	if executionStatus == "failed" {
		return "failed", false
	}
	if executionStatus == "completed" && (atlasStatus == "failed" || atlasStatus == "partial") {
		return "no-map", false
	}
	return executionStatus, false
}

func exploreBlockedReason(run api.ExplorationRunResponse) string {
	if run.BlockedReason == nil {
		return ""
	}
	return string(*run.BlockedReason)
}

func exploreConcurrencyWasTrimmed(output exploreOutput) bool {
	return output.ExplorersLaunched > 0 && output.ExplorersLaunched < output.ExplorersRequested
}

// A free exploration's explorer count is capped by the backend, not by concurrency.
func exploreRunIsFree(run api.ExplorationRunResponse) bool {
	if run.Config == nil {
		return false
	}
	reason, _ := (*run.Config)["free_reason"].(string)
	return reason != ""
}

func hasBlockedSetupFinding(run api.ExplorationRunResponse) bool {
	if run.Findings == nil {
		return false
	}
	for _, finding := range *run.Findings {
		kind, _ := finding["kind"].(string)
		if strings.EqualFold(strings.TrimSpace(kind), "blocked_setup") {
			return true
		}
	}
	return false
}

func isExploreTerminal(run api.ExplorationRunResponse) bool {
	executionStatus := strings.ToLower(strings.TrimSpace(run.ExecutionStatus))
	if executionStatus == "cancelled" {
		return true
	}
	if executionStatus != "completed" && executionStatus != "failed" {
		return false
	}
	atlasStatus := strings.ToLower(strings.TrimSpace(run.AtlasStatus))
	if executionStatus == "failed" && atlasStatus == "not_started" {
		return true
	}
	switch atlasStatus {
	case "completed", "partial", "failed":
		return true
	default:
		return false
	}
}

func exploreConfiguredLaneCount(run api.ExplorationRunResponse) int {
	if run.Config == nil {
		return len(pointerSessions(run.Sessions))
	}
	value, ok := (*run.Config)["lane_count"]
	if !ok {
		return len(pointerSessions(run.Sessions))
	}
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case int:
		return typed
	case json.Number:
		parsed, _ := typed.Int64()
		return int(parsed)
	default:
		return len(pointerSessions(run.Sessions))
	}
}

func terminalExploreSessionCount(run api.ExplorationRunResponse) int {
	count := 0
	for _, session := range pointerSessions(run.Sessions) {
		if session.SessionStatus == nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(*session.SessionStatus)) {
		case "completed", "failed", "cancelled", "timeout":
			count++
		}
	}
	return count
}

func pointerSessions(value *[]api.ExplorationSessionResponse) []api.ExplorationSessionResponse {
	if value == nil {
		return nil
	}
	return *value
}

func writeExploreOutput(cmd *cobra.Command, output exploreOutput, jsonOutput bool) error {
	if jsonOutput {
		encoder := json.NewEncoder(rawCommandStdout(cmd))
		encoder.SetEscapeHTML(false)
		return encoder.Encode(output)
	}

	statusLine := fmt.Sprintf("Exploration %s", output.Outcome)
	switch {
	case output.Success:
		fmt.Fprintf(cmd.OutOrStdout(), "%s: usable Atlas map ready.\n", statusLine)
	case output.BlockedReason == string(api.ExplorationBlockedReasonAuthWall):
		fmt.Fprintf(cmd.OutOrStdout(), "%s: the app needs sign-in details.\n", statusLine)
	case output.BlockedReason == string(api.ExplorationBlockedReasonBotChallenge):
		fmt.Fprintf(cmd.OutOrStdout(), "%s: a bot challenge stopped the explorers.\n", statusLine)
	default:
		fmt.Fprintf(cmd.OutOrStdout(), "%s.\n", statusLine)
	}
	if output.FailureReason != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "Reason: %s\n", output.FailureReason)
	}
	if output.RunID != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "Run: %s\n", output.RunID)
	}
	if output.BranchName != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "Branch: %s\n", output.BranchName)
	}
	if output.BuildID != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "Build: %s\n", output.BuildID)
	}
	if output.TotalExplorers > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "Explorers: %d/%d complete\n", output.CompletedExplorers, output.TotalExplorers)
	}
	for _, session := range output.ExplorerSessions {
		sessionStatus := session.SessionStatus
		if session.ErrorMessage != "" {
			sessionStatus += ": " + session.ErrorMessage
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Explorer session: %s (%s)\n", session.ReportURL, sessionStatus)
	}
	if output.FindingsCount > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "Findings: %d\n", output.FindingsCount)
	}
	if output.ReportURL != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "Report: %s\n", output.ReportURL)
	}
	if output.Outcome == "partial" {
		fmt.Fprintln(cmd.ErrOrStderr(), "Warning: Explore produced a usable partial map; some explorers did not finish mapping.")
	}
	if output.Outcome == "blocked" && output.Success {
		fmt.Fprintln(cmd.ErrOrStderr(), "Warning: Explore produced a usable map and reported a setup blocker.")
	}
	return nil
}

func completedExploreError(output exploreOutput, err error) error {
	return analytics.CompletedWithExitCode(err, analytics.CommandCompletion{
		ExitCode:     1,
		Domain:       "exploration",
		DomainStatus: output.Outcome,
		Properties: map[string]interface{}{
			"exploration_run_id":           output.RunID,
			"exploration_execution_status": output.ExecutionStatus,
			"exploration_atlas_status":     output.AtlasStatus,
			"exploration_customer_status":  output.CustomerStatus,
			"exploration_success":          output.Success,
		},
	})
}

func exploreReportURL(devMode bool, runID string) string {
	return fmt.Sprintf(
		"%s/explorations/report?runId=%s",
		strings.TrimRight(config.GetAppURL(devMode), "/"),
		runID,
	)
}

// exploreStartDeviceState is the device state every explorer starts in, as
// revyl device start sends it; nil when no flag sets one.
func exploreStartDeviceState(platform, deviceModel string) (*api.ExecutionModeConfig, error) {
	var state api.ExecutionModeConfig
	set := false
	if strings.TrimSpace(exploreOrientation) != "" {
		orientation, err := parseStartOrientation(exploreOrientation)
		if err != nil {
			return nil, err
		}
		state.InitialOrientation, set = &orientation, true
	}
	if value := strings.TrimSpace(exploreFoldState); value != "" {
		foldState, err := api.ParseDeviceFoldState(strings.ToLower(value))
		if err != nil {
			return nil, err
		}
		if err := api.CheckInitialFoldStateTarget(platform, deviceModel); err != nil {
			return nil, err
		}
		state.InitialFoldState, set = &foldState, true
	}
	if locale := strings.TrimSpace(exploreLocale); locale != "" {
		state.InitialLocale, set = &locale, true
	}
	if strings.TrimSpace(exploreFontSize) != "" {
		fontSize, err := api.ParseDeviceFontSize(exploreFontSize, platform)
		if err != nil {
			return nil, err
		}
		state.InitialFontSize, set = &fontSize, true
	}
	if !set {
		return nil, nil
	}
	return &state, nil
}

func normalizeExplorePlatform(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || value == "ios" || value == "android" || value == "web" {
		return value, nil
	}
	return "", fmt.Errorf("invalid --platform %q: expected ios, android, or web", value)
}

func normalizeExploreStrategy(value string) (string, error) {
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "-", "_")
	valid := []string{"balanced", "hard_edges", "journey_focus", "surface_sweep"}
	for _, candidate := range valid {
		if normalized == candidate {
			return normalized, nil
		}
	}
	return "", fmt.Errorf("invalid --strategy %q: expected balanced, surface-sweep, journey-focus, or hard-edges", value)
}

const maxExploreInstructionsCharacters = 4000

func readExploreInstructions(cmd *cobra.Command) (string, string, error) {
	if !cmd.Flags().Changed("instructions-file") {
		return strings.TrimSpace(exploreInstructions), "--instructions", nil
	}
	if cmd.Flags().Changed("instructions") {
		return "", "", fmt.Errorf("--instructions and --instructions-file cannot be used together")
	}
	path := strings.TrimSpace(exploreInstructionsFile)
	if path == "" {
		return "", "", fmt.Errorf("--instructions-file requires a path, or - for stdin")
	}
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(cmd.InOrStdin())
	} else {
		// #nosec G304 -- the caller explicitly selects this local file with --instructions-file.
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return "", "", fmt.Errorf("read --instructions-file: %w", err)
	}
	return strings.TrimSpace(string(data)), "--instructions-file", nil
}

func validateExploreInstructionsLength(flagName, value string) error {
	if count := utf8.RuneCountInString(value); count > maxExploreInstructionsCharacters {
		return fmt.Errorf("%s cannot exceed %d characters (got %d); shorten the text and retry", flagName, maxExploreInstructionsCharacters, count)
	}
	return nil
}

func validateExploreDuration(name string, value, minimum, maximum time.Duration) error {
	if value < minimum || value > maximum {
		return fmt.Errorf("%s must be between %s and %s", name, minimum, maximum)
	}
	if value%time.Second != 0 {
		return fmt.Errorf("%s must use whole seconds", name)
	}
	return nil
}

func intPointer(value int) *int          { return &value }
func stringPointer(value string) *string { return &value }

func pointerInt(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}
