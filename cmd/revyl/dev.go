package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/billingstatus"
	"github.com/revyl/cli/internal/build"
	"github.com/revyl/cli/internal/buildselection"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/devloop"
	"github.com/revyl/cli/internal/devpush"
	"github.com/revyl/cli/internal/hotreload"
	_ "github.com/revyl/cli/internal/hotreload/providers" // Register providers
	"github.com/revyl/cli/internal/launcharguments"
	"github.com/revyl/cli/internal/launchvars"
	"github.com/revyl/cli/internal/sigutil"
	"github.com/revyl/cli/internal/ui"
)

var (
	devStartProfile               string
	devStartSessionProfile        string
	devStartPlatform              string
	devStartPlatformKey           string
	devStartAppID                 string
	devStartBuildVerID            string
	devStartBuild                 bool
	devStartNoBuild               bool
	devStartRemote                bool
	devStartSeedLatest            bool
	devStartBranch                string
	devStartBranchID              string
	devStartBuildSelection        string
	devStartTunnelURL             string
	devStartLaunchVars            []string
	devStartLaunchArgSets         []string
	devStartLaunchArguments       []string
	devDisableInheritedLaunchVars bool
	devStartDeviceRunnerID        string
	devStartPort                  int
	devStartTimeout               int
	devStartReadyTimeout          int
	devStartPrewarmTimeout        int
	devStartOpen                  bool
	devStartNoOpen                bool
	devStartForceHotReload        bool
	devStartDetach                bool
	devStartJSON                  bool
)

var (
	renameDevStatusFile          = (*os.Root).Rename
	removeDevStatusFile          = (*os.Root).Remove
	devRecipeQuietPeriodInterval = 10 * time.Second
)

func shouldAttemptHotReloadAutoSetup(cfg *config.ProjectConfig) bool {
	if cfg == nil || cfg.HotReload.IsConfigured() {
		return false
	}
	if len(cfg.Build.Platforms) == 0 {
		return true
	}
	return !isRebuildOnlyBuildSystem(cfg.Build.System)
}

var devCmd = &cobra.Command{
	Use: "dev",
	// Runtime failures (device provisioning, remote builds) are not usage
	// errors; don't bury them under the flag reference.
	SilenceUsage: true,
	Short:        "Start or attach a dev loop on a cloud device session",
	Long: `Start and manage local development loops backed by cloud device sessions.

Auto-detects your project type (Expo, React Native, Swift, Android),
starts hot reload, provisions a cloud device, installs the selected branch's
dev build, and opens a live viewer.

Inside a computer, REVYL_COMPUTER_ID supplies --computer: the device runs in
that computer, and an iOS device reaches the dev server over its localhost,
with no tunnel.
Use --computer=none for a standalone cloud device.

Run revyl dev for the common path. Dev contexts are worktree-local:
separate worktrees can each use the default context automatically. Use
--context only when intentionally targeting a specific named loop.

When the app calls a backend on this machine's localhost, pass
--tunnel-port for each port: revyl dev --tunnel-port 3000 makes localhost:3000
in the app reach port 3000 here, from before the app's first launch until the
loop stops.

After starting, interact with the device using revyl device commands:
  revyl device screenshot
  revyl device tap --target "Login button"

See also: revyl device tunnel`,
	Example: `  revyl dev
  revyl dev --platform ios
  revyl dev --platform ios --tunnel-port 3000
  revyl dev --platform android --no-open
  revyl dev --context ios-main --platform ios
  revyl dev attach active
  revyl dev list`,
	RunE: runDevStart,
}

var devStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Start a hot reload device loop",
	RunE:  runDevStart,
}

var (
	rebuildWait    bool
	rebuildClean   bool
	rebuildTimeout int
	rebuildJSON    bool
)

var (
	devRebuildPollInterval   = 500 * time.Millisecond
	errDevRebuildWaitTimeout = errors.New("timed out waiting for dev rebuild")
	errDevRebuildSuperseded  = errors.New("rebuild handle was superseded")
)

const devRebuildHistoryLimit = 16

var devRebuildCmd = &cobra.Command{
	Use:   "rebuild",
	Short: "Trigger a rebuild in a running dev session",
	Long: `Send a rebuild signal to a running revyl dev process.
For use by agents, automation, and MCP tools.

With --wait, blocks until the rebuild completes and reports the result.
With --json, outputs machine-readable status (implies --wait).
With --clean, the rebuild installs the full build after uninstalling the app,
so it starts with fresh data, even when no native files changed. Rebuilds
otherwise keep the app's data.`,
	Example: `  revyl dev rebuild
  revyl dev rebuild --clean --wait
  revyl dev rebuild --wait
  revyl dev rebuild --wait --json
  revyl dev rebuild --wait --timeout 60`,
	RunE: runDevRebuild,
}

var devStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Check dev session state",
	Long:  "Report whether a dev session is running and its current state.\nAlways outputs JSON.",
	Example: `  revyl dev status
  revyl dev status | jq .running
  revyl dev status | jq .last_rebuild_status`,
	RunE: runDevStatus,
}

func init() {
	devCmd.PersistentFlags().String("context", "", "Explicit dev context to target (optional; defaults are worktree-local)")

	registerDevStartFlags(devCmd)
	registerDevStartFlags(devStartCmd)

	devCmd.AddCommand(devStartCmd)
	devCmd.AddCommand(devRebuildCmd)
	devCmd.AddCommand(devStatusCmd)
	devCmd.AddCommand(devAttachCmd)
	devCmd.AddCommand(devListCmd)
	devCmd.AddCommand(devContextUseCmd)
	devCmd.AddCommand(devStopCmd)

	devStopCmd.Flags().BoolVar(&devStopAll, "all", false, "Stop all dev contexts in the current worktree")
	devStopCmd.Flags().Bool("json", false, "Output result as JSON")

	devRebuildCmd.Flags().BoolVar(&rebuildWait, "wait", false, "Block until rebuild completes")
	devRebuildCmd.Flags().IntVar(&rebuildTimeout, "timeout", 120, "Timeout in seconds (with --wait)")
	devRebuildCmd.Flags().BoolVar(&rebuildJSON, "json", false, "Output result as JSON (implies --wait)")
	devRebuildCmd.Flags().BoolVar(&rebuildClean, "clean", false, "Reinstall with fresh app data: uninstall the app before installing the new build")

	devStatusCmd.Flags().Bool("wait-ready", false, "Block until the dev loop has a live device session")
	devStatusCmd.Flags().Int("timeout", 300, "Timeout in seconds (with --wait-ready)")
}

func registerDevStartFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&devStartBranch, "branch", "", "Revyl branch for initial build/rebuilds (default: Git branch when enabled in app settings, else app default)")
	cmd.Flags().StringVar(&devStartBranchID, "branch-id", "", "Stable Revyl branch ID for continuation")
	_ = cmd.Flags().MarkHidden("branch-id")
	cmd.Flags().StringVar(&devStartBuildSelection, "build-selection", "", "Initial build: inherit (Automatic), latest, or pinned with --build-version-id")
	registerRenamedStringFlag(cmd.Flags(), &devStartProfile, "build-profile", "profile", "Named build profile to use")
	cmd.Flags().StringVar(&devStartSessionProfile, "session-profile", "", sessionProfileFlagUsage)
	cmd.Flags().StringVar(&devStartPlatform, "platform", "", "Device platform to start (ios or android)")
	cmd.Flags().StringVar(&devStartAppID, "app-id", "", "App ID to resolve the initial build from")
	cmd.Flags().StringVar(&devStartBuildVerID, "build-version-id", "", "Specific build version ID to use")
	cmd.Flags().BoolVar(&devStartBuild, "build", false, "Force build+upload before starting")
	cmd.Flags().BoolVar(&devStartNoBuild, "no-build", false, "Never run build commands; require a pre-existing build")
	cmd.Flags().BoolVar(&devStartRemote, "remote", false, "Build native iOS changes on a remote Revyl build runner")
	cmd.Flags().BoolVar(&devStartSeedLatest, "seed-latest", false, "With --remote, install latest from the selected branch immediately (seed) so the app is interactive within seconds, then hot-swap the fresh build when it lands")
	cmd.Flags().StringVar(&devStartTunnelURL, "tunnel", "", "Use an external Expo tunnel URL or dev-client deep link instead of the Revyl relay")
	cmd.Flags().StringArrayVar(&devStartTunnelPorts, "tunnel-port", nil, "Route the app's connections to this localhost port, or HOST:PORT, through this machine for the life of the loop, as revyl device tunnel does (repeatable)")
	cmd.Flags().StringArrayVar(&devStartLaunchVars, "launch-var", nil, "Org launch variable key or ID to apply when starting the device session (repeatable)")
	cmd.Flags().StringArrayVar(&devStartLaunchArgSets, "launch-arg-set", nil, "Stored iOS argument-set name or ID to apply when starting the session (repeatable)")
	cmd.Flags().StringArrayVar(&devStartLaunchArguments, "launch-arg", nil, "Inline non-secret iOS app argument token (repeatable; order preserved)")
	cmd.Flags().BoolVar(&devDisableInheritedLaunchVars, "no-inherited-launch-vars", false, "Ignore REVYL_INHERITED_LAUNCH_ENV_VAR_IDS entirely; explicit launch variables still apply")
	cmd.Flags().StringVar(&devStartDeviceRunnerID, "device-runner", "", "Target a specific device runner ID")
	cmd.Flags().String("computer", "", "Run the device inside a computer (default: REVYL_COMPUTER_ID); use none for a standalone device")
	cmd.Flags().IntVar(&devStartPort, "port", 8081, "Port for local dev server")
	cmd.Flags().IntVar(&devStartTimeout, "timeout", 300, "Device idle timeout in seconds")
	cmd.Flags().IntVar(&devStartReadyTimeout, "ready-timeout",
		int(hotreload.DefaultMetroReadyTimeout/time.Second),
		"Seconds to wait for the dev-server relay to become reachable (env: REVYL_READY_TIMEOUT)")
	cmd.Flags().IntVar(&devStartPrewarmTimeout, "prewarm-timeout",
		int(hotreload.DefaultExpoBundlePrewarmTimeout/time.Second),
		"Seconds to wait for a cold Expo bundle prewarm (env: REVYL_PREWARM_TIMEOUT)")
	cmd.Flags().BoolVar(&devStartOpen, "open", true, "Open live device viewer in browser")
	cmd.Flags().BoolVar(&devStartNoOpen, "no-open", false, "Do not open the live device viewer in browser")
	cmd.Flags().BoolVar(&devStartForceHotReload, "force-hot-reload", false, "Diagnostic launch after Expo relay transport, even if manifest readiness cannot be proven")
	cmd.Flags().BoolVar(&devStartDetach, "detach", false, "Run the dev loop in the background and return once the device session is ready")
	cmd.Flags().BoolVar(&devStartJSON, "json", false, "With --detach, print a machine-readable handshake once the session is ready")
}

// effectiveDevOpenBrowser resolves whether a dev loop should open the live viewer.
//
// Parameters:
//   - cmd: Active dev command containing explicit flag state
//   - configPath: Project configuration path used to detect an explicit default
//
// Returns:
//   - bool: Whether the caller should open the viewer
func effectiveDevOpenBrowser(cmd *cobra.Command, _ string) bool {
	if devStartNoOpen {
		return false
	}
	if cmd.Flags().Changed("open") {
		return devStartOpen
	}
	return computerSessionIDForStart(cmd) == ""
}

// withDevStartLaunchVars applies --launch-var overrides and then runs the
// before_session script and auth_bypass defaults for a dev-loop session start.
//
// Parameters:
//   - ctx: Cancellation scope for the before_session script run.
//   - opts: Session start options assembled by the dev loop.
//
// Returns:
//   - devicesession.StartSessionOptions: Options ready to pass to StartSession.
//   - error: A setup failure that must abort the dev loop.
func withDevStartLaunchVars(
	ctx context.Context,
	opts devicesession.StartSessionOptions,
) (devicesession.StartSessionOptions, error) {
	opts.DisableInheritedLaunchVars = devDisableInheritedLaunchVars
	if len(devStartLaunchVars) > 0 {
		opts.LaunchVars = append([]string(nil), devStartLaunchVars...)
	}
	opts.LaunchArgSets = append([]string(nil), devStartLaunchArgSets...)
	opts.LaunchArguments = append([]string(nil), devStartLaunchArguments...)
	return prepareSessionStartOptions(ctx, opts)
}

func warnInheritedLaunchSettingsIgnoredForReusedDevSession() {
	if !launchvars.HasInherited(devDisableInheritedLaunchVars) {
		return
	}
	ui.PrintWarning("Ignoring inherited launch configurations because revyl dev reused an existing device session. Run `revyl dev stop` and rerun to apply them.")
}

func validateLaunchSettingsForSessionReuse(
	explicitLaunchVars []string,
	explicitLaunchArgSets []string,
	inlineLaunchArguments []string,
	disableInheritedLaunchVars bool,
) error {
	if len(explicitLaunchVars) == 0 &&
		len(explicitLaunchArgSets) == 0 &&
		len(inlineLaunchArguments) == 0 &&
		!disableInheritedLaunchVars {
		return nil
	}
	return fmt.Errorf(
		"requested launch settings require a fresh device session; stop the existing loop (`stop_dev_loop` in MCP or `revyl dev stop` in the CLI), then retry",
	)
}

const devServerAutoPortSearchSpan = 20

type devServerPortResolution struct {
	OriginalPort int
	Port         int
	Changed      bool
}

func resolveDevServerPort(providerCfg *config.ProviderConfig, providerName string, explicitPort bool, requestedPort int) (devServerPortResolution, error) {
	if providerCfg == nil {
		providerCfg = &config.ProviderConfig{}
	}

	port := providerCfg.GetPort(providerName)
	if explicitPort {
		port = requestedPort
	}
	if port <= 0 {
		port = 8081
	}

	if isPortAvailable(port) {
		return devServerPortResolution{OriginalPort: port, Port: port}, nil
	}

	if explicitPort {
		return devServerPortResolution{}, fmt.Errorf("port %d is already in use. Stop the existing process or pass a different --port", port)
	}

	nextPort := findAvailablePort(port+1, port+devServerAutoPortSearchSpan)
	if nextPort == 0 {
		return devServerPortResolution{}, fmt.Errorf(
			"port %d is already in use and no free port was found in %d-%d. Stop an existing dev server or pass --port",
			port,
			port+1,
			port+devServerAutoPortSearchSpan,
		)
	}

	return devServerPortResolution{
		OriginalPort: port,
		Port:         nextPort,
		Changed:      true,
	}, nil
}

func devContextPortFromStartResult(startResult *hotreload.StartResult, fallback int) int {
	if startResult != nil && startResult.DevServerPort > 0 {
		return startResult.DevServerPort
	}
	return fallback
}

func formatDevActionDebugPayload(body map[string]string) string {
	if len(body) == 0 {
		return ""
	}
	keys := make([]string, 0, len(body))
	for key := range body {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		value := body[key]
		if key == "app_url" {
			value = maskPresignedURL(value)
		}
		parts = append(parts, fmt.Sprintf("%s=%s", key, value))
	}
	return " " + strings.Join(parts, " ")
}

func debugDevActionRequest(action string, sessionIndex int, body map[string]string) time.Time {
	started := time.Now()
	ui.PrintDebug(
		"dev action %s request ts=%s session=%d%s",
		action,
		started.Format(time.RFC3339Nano),
		sessionIndex,
		formatDevActionDebugPayload(body),
	)
	return started
}

func debugDevActionResult(action string, sessionIndex int, started time.Time, respBody []byte, err error) {
	elapsedMs := time.Since(started).Milliseconds()
	now := time.Now().Format(time.RFC3339Nano)
	if err != nil {
		ui.PrintDebug(
			"dev action %s error ts=%s session=%d duration_ms=%d error=%v",
			action,
			now,
			sessionIndex,
			elapsedMs,
			err,
		)
		return
	}
	ui.PrintDebug(
		"dev action %s ack ts=%s session=%d duration_ms=%d response=%s",
		action,
		now,
		sessionIndex,
		elapsedMs,
		strings.TrimSpace(string(respBody)),
	)
}

type externalTunnelInput struct {
	tunnelURL    string
	deepLinkURL  string
	fromDeepLink bool
}

func parseExternalTunnelInput(raw string) (externalTunnelInput, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return externalTunnelInput{}, nil
	}

	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" {
		return externalTunnelInput{}, fmt.Errorf("--tunnel must be an https:// tunnel URL or an Expo dev-client deep link")
	}

	scheme := strings.ToLower(parsed.Scheme)
	if scheme == "http" || scheme == "https" {
		if parsed.Host == "" {
			return externalTunnelInput{}, fmt.Errorf("--tunnel URL must include a host")
		}
		return externalTunnelInput{tunnelURL: value}, nil
	}

	nestedTunnelURL := strings.TrimSpace(parsed.Query().Get("url"))
	if nestedTunnelURL == "" {
		return externalTunnelInput{}, fmt.Errorf("--tunnel deep link must include a url=<https://...> parameter")
	}
	nested, err := url.Parse(nestedTunnelURL)
	if err != nil || nested.Host == "" || (nested.Scheme != "http" && nested.Scheme != "https") {
		return externalTunnelInput{}, fmt.Errorf("--tunnel deep link url parameter must be an http(s) tunnel URL")
	}

	return externalTunnelInput{
		tunnelURL:    nestedTunnelURL,
		deepLinkURL:  value,
		fromDeepLink: true,
	}, nil
}

func runDevStart(cmd *cobra.Command, args []string) (returnErr error) {
	analyticsProperties := map[string]interface{}{
		"build_mode": map[bool]string{true: "remote", false: "local"}[devStartRemote],
	}
	defer func() {
		completion := analytics.CommandCompletion{
			Domain:       "dev",
			DomainStatus: devDomainStatus(returnErr),
			Properties:   analyticsProperties,
		}
		if returnErr != nil {
			completion.ExitCode = 1
		}
		analytics.SetCommandCompletion(cmd.Context(), completion)
		if returnErr != nil {
			var completedErr *analytics.CompletedError
			if errors.As(returnErr, &completedErr) {
				returnErr = analytics.CompletedWithExitCode(returnErr, completion)
			}
			var diagnostic *analytics.SafeDiagnosticError
			if !errors.As(returnErr, &diagnostic) {
				returnErr = analytics.WithSafeDiagnostic(returnErr, "dev command failed")
			}
		}
	}()
	if len(args) > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(args, " "))
	}
	if err := launcharguments.Validate(devStartLaunchArguments); err != nil {
		return err
	}
	if isCIEnvironment() {
		return fmt.Errorf("`revyl dev` is for local development loops. In CI, use `revyl test run` or `revyl device start`")
	}

	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}

	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current directory: %w", err)
	}
	interactive := ui.IsInteractive() && !devStartJSON
	invocation, err := resolveDevInvocation(
		cwd,
		"", // Root PersistentPreRun already applied -C before command execution.
		strings.TrimSpace(devStartProfile),
		strings.TrimSpace(devStartPlatform),
		interactive,
		ui.Select,
	)
	if err != nil {
		return actionableLocalConfigError(err)
	}
	analyticsProperties["build_platform"] = invocation.Platform
	analyticsProperties["selection_source"] = invocation.SelectionSource
	cwd = invocation.ProjectRoot
	releaseDevLoop, err := claimDevLoop(cwd, getDevContextFlag(cmd))
	if err != nil {
		return err
	}
	defer releaseDevLoop()

	if devStartNoBuild && devStartBuild {
		return fmt.Errorf("use either --no-build or --build, not both")
	}
	if devStartRemote {
		if err := validateRemoteDevStartFlags(); err != nil {
			return err
		}
	}
	if !devStartRemote && devStartBuild && strings.TrimSpace(devStartBuildVerID) != "" {
		return fmt.Errorf("use either --build-version-id or --build, not both")
	}
	if devStartSeedLatest && strings.TrimSpace(devStartBuildVerID) != "" {
		return fmt.Errorf("use either --seed-latest or --build-version-id, not both")
	}
	if devStartSeedLatest && devStartBuildSelection != "" && devStartBuildSelection != "latest" {
		return fmt.Errorf("--seed-latest requires latest build selection")
	}
	if err := rejectAllBranchesSelection(devStartBuildSelection, "a dev loop follows one branch, which its rebuilds upload to; pass --branch to choose it"); err != nil {
		return err
	}
	if appID := strings.TrimSpace(devStartAppID); appID != "" {
		invocation = invocation.withAppID(appID)
	}
	selectionDevMode, _ := cmd.Flags().GetBool("dev")
	selectionClient := api.NewClientWithDevMode(apiKey, selectionDevMode)
	computer := resolveDevComputerTarget(cmd)
	if err := validateDevTunnelPorts(computer.SessionID); err != nil {
		return err
	}
	sessionProfilePick := strings.TrimSpace(devStartSessionProfile)
	profileSession := invocation.Session
	if computer.SessionID != "" {
		if err := devicesession.ValidateComputerSessionStart(devicesession.StartSessionOptions{
			LaunchVars:      devStartLaunchVars,
			LaunchArgSets:   devStartLaunchArgSets,
			LaunchArguments: devStartLaunchArguments,
			DeviceRunnerID:  devStartDeviceRunnerID,
		}, invocation.Platform, computer.SessionID); err != nil {
			return err
		}
		carriesLaunchValues := len(devStartLaunchVars) > 0 || len(devStartLaunchArgSets) > 0 || len(devStartLaunchArguments) > 0
		if err := requireDevComputerHosts(cmd.Context(), selectionClient, computer.SessionID, invocation.Platform, carriesLaunchValues); err != nil {
			return err
		}
		if profileSession, err = sessionWithoutProfilesInsideComputer(profileSession, sessionProfilePick); err != nil {
			return err
		}
	}
	if err := initDevSessionProfile(cmd.Context(), invocation.ProjectRoot, invocation.ConfigPath, profileSession, sessionProfilePick); err != nil {
		return err
	}
	if invocation.AppID == "" && strings.TrimSpace(devStartBuildVerID) == "" {
		if devStartRemote {
			return fmt.Errorf("app_id is required for this development profile")
		}
		invocation, err = ensureDevApp(cmd, selectionClient, invocation)
		if err != nil {
			return err
		}
	}
	branchMode := devStartBuildSelection
	if devStartSeedLatest {
		branchMode = string(api.BuildSelectionModeLatest)
	}
	invocation, err = resolveDevDestination(cmd.Context(), selectionClient, invocation, devStartBranchID, devStartBranch, strings.TrimSpace(devStartBuildVerID), branchMode, !devStartNoBuild)
	if err != nil {
		return err
	}

	if devStartDetach && !isDetachedDevChild() {
		return spawnDetachedProjectDevLoop(cmd, invocation)
	}

	ctxName := getDevContextFlag(cmd)
	configPath := invocation.ConfigPath
	computerSessionConfig, err := sessionConfigForComputer(cmd.Context(), cmd, selectionClient, computer.SessionID, invocation.Platform, invocation.Session)
	if err != nil {
		return err
	}
	initDevSession(invocation.ProjectRoot, computerSessionConfig)

	externalTunnel, err := parseExternalTunnelInput(devStartTunnelURL)
	if err != nil {
		return err
	}

	if devStartNoBuild && devStartBuild {
		return fmt.Errorf("use either --no-build or --build, not both")
	}
	if devStartRemote {
		if appIDOverride := strings.TrimSpace(devStartAppID); appIDOverride != "" {
			invocation = invocation.withAppID(appIDOverride)
		}
		return runDevRemoteRebuildOnly(cmd, invocation, apiKey, ctxName)
	}

	noBuild := devStartNoBuild

	// When --tunnel is provided, the customer manages their own dev server and
	// tunnel. Skip hot reload auto-setup and the rebuild-only loop entirely.
	providerName := devHotReloadProvider(invocation.Recipe.Framework)
	var provider hotreload.Provider
	var providerCfg *config.ProviderConfig
	useRebuildOnlyLoop := devUsesRebuildLoop(invocation.Recipe.Framework)

	if externalTunnel.tunnelURL != "" {
		if providerName != "expo" {
			return fmt.Errorf("--tunnel is only supported for Expo development profiles")
		}
		registry := hotreload.DefaultRegistry()
		provider, err = registry.GetProvider("expo")
		if err != nil {
			return fmt.Errorf("--tunnel requires Expo support: %w", err)
		}
	} else {
		if !useRebuildOnlyLoop {
			registry := hotreload.DefaultRegistry()
			provider, err = registry.GetProvider(providerName)
			if err != nil {
				return fmt.Errorf("%s dev mode is not available: %w", providerName, err)
			}
			if !provider.IsSupported() {
				return fmt.Errorf("%s dev mode is not supported", provider.DisplayName())
			}
		}
	}

	if useRebuildOnlyLoop {
		return runDevRebuildOnly(cmd, invocation, apiKey, ctxName)
	}

	requestedPlatform := invocation.Platform
	appIDOverride := strings.TrimSpace(devStartAppID)
	buildVersionID := strings.TrimSpace(devStartBuildVerID)
	if buildVersionID != "" && devStartBuild {
		return fmt.Errorf("use either --build-version-id or --build, not both")
	}
	if appIDOverride != "" && devStartBuild {
		return fmt.Errorf("use either --app-id or --build, not both")
	}
	if appIDOverride != "" && buildVersionID != "" {
		return fmt.Errorf("use either --app-id or --build-version-id, not both")
	}

	devicePlatform := requestedPlatform
	platformKey := invocation.Platform

	ctxName, err = resolveDevStartContextName(cwd, getDevContextFlag(cmd), devicePlatform)
	if err != nil {
		return err
	}
	if running, err := printIfDevStartContextAlreadyRunning(cwd, ctxName, invocation, computer.SessionID); err != nil {
		return err
	} else if running {
		return nil
	}
	previousContext, _ := loadDevContext(cwd, ctxName)
	branchChanged := previousContext == nil || previousContext.BranchID != invocation.BranchID
	if branchChanged {
		if err := removeManagedRuntimeFile(devCtxManifestPath(cwd, ctxName)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("clear native cache for changed branch: %w", err)
		}
	}

	timeout := devIdleTimeoutSeconds(cmd, invocation)

	openBrowser := effectiveDevOpenBrowser(cmd, configPath)

	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)

	if appIDOverride != "" {
		invocation = invocation.withAppID(appIDOverride)
	}
	selectedAppID := invocation.AppID
	buildSelectionSource := ""
	var selectedVersion *api.BuildVersion
	var selectedDetail *api.BuildVersionDetail
	if buildVersionID == "" && !devStartBuild {
		if selectedAppID == "" {
			invocation, err = ensureDevApp(cmd, client, invocation)
			if err != nil {
				return err
			}
			selectedAppID = invocation.AppID
		}

		var source string
		var warnings []string
		var latestErr error
		selectedDetail, source, warnings, latestErr = selectDevStartBuild(cmd.Context(), client, selectedAppID, invocation)
		if latestErr != nil {
			return fmt.Errorf("failed to resolve branch build for app %s: %w", selectedAppID, latestErr)
		}
		for _, warning := range warnings {
			ui.PrintWarning("%s", warning)
		}
		if selectedDetail != nil {
			selectedVersion = selectedDetail.BuildVersion()
			buildVersionID = selectedVersion.ID
			buildSelectionSource = source
			invocation = invocation.withResolvedBranch(selectedVersion.BranchID, selectedVersion.BranchName)
		}
	}

	needsDevBuild := devStartBuild || buildVersionID == ""

	if noBuild {
		needsDevBuild = false
		if buildVersionID == "" {
			return fmt.Errorf(
				"no existing build found and --no-build is active; " +
					"build and upload first (revyl build) or pass --build-version-id",
			)
		}
	}

	// When no uploaded build was found and --build was NOT explicitly requested,
	// try to find a local Xcode simulator .app from DerivedData. This avoids
	// running the full configured build when the developer already built in Xcode.
	var localSimBuildPath string
	if needsDevBuild && !devStartBuild && build.IsIOSPlatformKey(requestedPlatform) && canUseDevPreexistingSimulatorArtifact(invocation) {
		simBuild := build.FindSimulatorBuild(cwd)
		if simBuild != nil {
			if selectedAppID != "" {
				localAppID := selectedAppID
				ui.PrintInfo("Found local simulator build: %s", filepath.Base(simBuild.Path))
				if simBuild.IsStale(4 * time.Hour) {
					ui.PrintWarning("Local simulator build is %s old (built %s)",
						formatBuildAge(simBuild.Age()), simBuild.ModTime.Format("Mon Jan 2 15:04"))
				}
				ui.StartSpinner("Uploading local simulator build...")
				uploadResult, uploadErr := performLocalArtifactUpload(cmd, projectBuildInvocationFromDev(invocation.withAppID(localAppID)), simBuild.Path, 0, client, false, false)
				ui.StopSpinner()
				if uploadErr == nil {
					needsDevBuild = false
					selectedAppID = localAppID
					localSimBuildPath = simBuild.Path
					ui.PrintSuccess("Uploaded local simulator build")
					buildVersionID = uploadResult.VersionID
					invocation = invocation.withResolvedBranch(uploadResult.BranchID, uploadResult.BranchName)
				} else {
					ui.PrintDebug("local simulator upload failed, falling back to configured build: %v", uploadErr)
				}
			}
		}
	}

	if needsDevBuild {
		if appIDOverride != "" {
			return fmt.Errorf("no builds found for app %s; provide --build-version-id or use config-backed dev flow", appIDOverride)
		}
		ui.PrintInfo("Building and uploading dev client (%s/%s)...", invocation.Profile, invocation.Platform)
		buildResult, buildErr := performLocalBuild(cmd, projectBuildInvocationFromDev(invocation), apiKey, false, interactive, false, &buildProgress{})
		if buildErr != nil {
			return buildErr
		}
		invocation = invocation.withAppID(buildResult.Invocation.AppID).withResolvedBranch(buildResult.Upload.BranchID, buildResult.Upload.BranchName)
		selectedAppID = invocation.AppID
		buildVersionID = buildResult.Upload.VersionID
	}

	buildDetail := selectedDetail
	if buildDetail == nil || buildDetail.ID != buildVersionID {
		buildDetail, err = client.GetBuildVersionDownloadURL(cmd.Context(), buildVersionID)
		if err != nil {
			return fmt.Errorf("failed to resolve build download URL: %w", err)
		}
	}
	ui.PrintDebug(
		"resolved dev build artifact: version=%s package=%s",
		buildVersionID,
		strings.TrimSpace(buildDetail.PackageName),
	)

	packagerHostLaunch := devLaunchesWithPackagerHost(provider.Name(), cwd, externalTunnel.tunnelURL != "")
	if packagerHostLaunch && provider.Name() == "expo" && devicePlatform != "ios" {
		return fmt.Errorf("hot reload for Expo apps without expo-dev-client supports iOS only; add it with npx expo install expo-dev-client, rebuild, and rerun revyl dev")
	}
	providerCfg = &config.ProviderConfig{}
	if provider.Name() == "expo" && !externalTunnel.fromDeepLink && !packagerHostLaunch {
		providerCfg, err = expoProviderConfigFromBuildVersionDetail(buildDetail)
		if err != nil {
			return fmt.Errorf("read selected build's Expo metadata: %w", err)
		}
		if providerCfg == nil {
			return fmt.Errorf("selected build does not contain Expo dev-client metadata; if another branch has a dev-client build, rerun with --branch <name> ('revyl build list --app %s' lists builds by branch), or rerun with --build to create a compatible build", selectedAppID)
		}
	}
	if externalTunnel.tunnelURL == "" {
		explicitPort := cmd.Flags().Changed("port") && devStartPort > 0
		portResolution, portErr := resolveDevServerPort(providerCfg, provider.Name(), explicitPort, devStartPort)
		if portErr != nil {
			return portErr
		}
		providerCfg.Port = portResolution.Port
		if portResolution.Changed {
			ui.PrintInfo("Port %d is busy; using %d for this dev loop.", portResolution.OriginalPort, portResolution.Port)
		}
	}

	ui.PrintBanner(version)
	ui.Println()

	buildMeta := map[string]interface{}(nil)
	if selectedVersion != nil {
		buildMeta = selectedVersion.Metadata
	}
	if buildMeta == nil && buildDetail.Metadata != nil {
		buildMeta = buildDetail.Metadata
	}
	printDevPreflight(
		provider.DisplayName(),
		devicePlatform,
		platformKey,
		buildVersionID,
		buildSelectionSource,
		selectedVersion,
		buildMeta,
		provider.Name(),
		cwd,
	)
	ui.Println()

	var managerProviderName string
	if externalTunnel.tunnelURL != "" {
		managerProviderName = "expo"
	} else {
		managerProviderName = provider.Name()
	}
	manager := hotreload.NewManager(managerProviderName, providerCfg, cwd)
	manager.SetAPIClient(client)
	manager.SetTargetPlatform(devicePlatform)
	manager.SetForceHotReload(devStartForceHotReload)
	manager.SetPackagerHostLaunch(packagerHostLaunch)
	hostsMetroHere := devicePlatform == "ios" && computer.SessionID != "" && externalTunnel.tunnelURL == ""
	metroThroughComputer := hostsMetroHere && packagerHostLaunch && !computer.Local
	if metroThroughComputer || (hostsMetroHere && computer.Local) {
		manager.SetTransportPreference(hotreload.TransportLocal)
	}
	if cmd.Flags().Changed("ready-timeout") {
		if devStartReadyTimeout > 0 {
			manager.SetReadyTimeout(time.Duration(devStartReadyTimeout) * time.Second)
		} else {
			ui.PrintWarning("--ready-timeout must be a positive number of seconds; using default")
		}
	}
	if cmd.Flags().Changed("prewarm-timeout") {
		maxSeconds := int(hotreload.MaxExpoBundlePrewarmTimeout / time.Second)
		if devStartPrewarmTimeout > 0 && devStartPrewarmTimeout <= maxSeconds {
			manager.SetBundlePrewarmTimeout(time.Duration(devStartPrewarmTimeout) * time.Second)
		} else {
			ui.PrintWarning("--prewarm-timeout must be between 1 and %d seconds; using the configured or default value", maxSeconds)
		}
	}
	if externalTunnel.tunnelURL != "" {
		manager.SetExternalTunnelURL(externalTunnel.tunnelURL)
		if externalTunnel.deepLinkURL != "" {
			manager.SetExternalDeepLinkURL(externalTunnel.deepLinkURL)
		}
	}
	manager.SetLogCallback(func(msg string) {
		ui.PrintDim("  %s", msg)
	})
	debugEnabled, _ := cmd.Flags().GetBool("debug")
	manager.SetDebugMode(debugEnabled)
	if debugEnabled {
		manager.SetDevServerOutputCallback(func(output hotreload.DevServerOutput) {
			line := strings.TrimSpace(output.Line)
			if line == "" {
				return
			}
			if output.Stream == hotreload.DevServerOutputStderr {
				ui.PrintWarning("[expo][stderr] %s", line)
				return
			}
			ui.PrintDim("  [expo][stdout] %s", line)
		})
	}

	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	var interrupted int32
	stopper := newDevLoopStopper(cwd, ctxName, cancel, &interrupted)

	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)
	stopSignalHandler := startDevLoopSignalHandler(sigChan, stopper)
	defer stopSignalHandler()

	isUserCanceled := func(err error) bool {
		return stopper.IsUserCanceled(err)
	}

	if externalTunnel.tunnelURL == "" {
		if handoff, traceErr := client.ExportDevTraceHandoff(ctx); traceErr == nil {
			ctx = api.WithTraceHandoff(ctx, handoff)
			ui.PrintDebug("created dev-loop trace context: trace_id=%s", handoff.TraceID)
		} else {
			ui.PrintDebug("continuing without dev-loop trace context: %v", traceErr)
		}
	}

	ui.PrintInfo("Starting hot reload...")
	startResult, err := manager.Start(ctx)
	if err != nil {
		if isUserCanceled(err) {
			return nil
		}
		return fmt.Errorf("failed to start hot reload: %w", err)
	}
	defer manager.Stop()

	printHotReloadReady(provider.DisplayName(), startResult)
	deviceMgr, err := getDeviceSessionMgr(cmd)
	if err != nil {
		return err
	}

	var session *devicesession.DeviceSession
	sessionOwned := true
	if savedCtx, _ := loadDevContext(cwd, ctxName); savedCtx != nil && savedCtx.SessionID != "" {
		reuse := tryReuseDevContextSession(ctx, deviceMgr, savedCtx, devicePlatform, computer.SessionID)
		if reuse != nil {
			if err := validateLaunchSettingsForSessionReuse(
				devStartLaunchVars,
				devStartLaunchArgSets,
				devStartLaunchArguments,
				devDisableInheritedLaunchVars,
			); err != nil {
				return err
			}
			if err := devSessionProfile.adoptReusedSession(deviceMgr.WorkDir(), reuse.Session.SessionID); err != nil {
				return err
			}
			session = reuse.Session
			sessionOwned = reuse.SessionOwned
			warnInheritedLaunchSettingsIgnoredForReusedDevSession()
		}
	}

	if session == nil {
		printDevDeviceStart(computer)
		startOpts, prepErr := withDevStartLaunchVars(ctx, computer.startOptions(devicesession.StartSessionOptions{
			Platform:       devicePlatform,
			AppID:          selectedAppID,
			BuildVersionID: buildVersionID,
			AppURL:         strings.TrimSpace(buildDetail.DownloadURL),
			AppPackage:     strings.TrimSpace(buildDetail.PackageName),
			AppLink:        startResult.DeepLinkURL,
			IdleTimeout:    time.Duration(timeout) * time.Second,
			DeviceRunnerID: strings.TrimSpace(devStartDeviceRunnerID),
			SkipAppInstall: true,
		}))
		if prepErr != nil {
			return prepErr
		}
		_, session, err = startDevSessionWithProgress(
			ctx,
			deviceMgr,
			startOpts,
			30*time.Second,
			nil,
		)
		if err != nil {
			if isUserCanceled(err) {
				return nil
			}
			return err
		}
		rememberBeforeSessionBootValues(deviceMgr.WorkDir(), session.SessionID)
		devSessionProfile.rememberAppliedProfile(deviceMgr.WorkDir(), session.SessionID)
		reportDeviceReadiness(cmd, session, "Device session ready")
	}

	if sessionOwned {
		defer func() {
			if stopErr := deviceMgr.StopSession(context.Background(), session.Index); stopErr != nil {
				if isNoSessionAtIndexError(stopErr, session.Index) {
					return
				}
				ui.PrintWarning("Failed to stop device session %d: %v", session.Index, stopErr)
			}
		}()
	}

	devTunnel, err := startDevLoopTunnel(ctx, cmd, deviceMgr, session)
	if err != nil {
		if isUserCanceled(err) {
			return nil
		}
		return err
	}
	defer devTunnel.stop(cmd)
	var metroTunnel *devLoopTunnel
	defer func() { metroTunnel.stop(cmd) }()
	if metroThroughComputer {
		metroTunnel, err = startDevComputerMetroTunnel(ctx, cmd, client, computer.SessionID, startResult.DevServerPort)
		if err != nil {
			if isUserCanceled(err) {
				return nil
			}
			return err
		}
	}

	// Explicitly install the dev build via worker endpoint so dev loop behavior
	// is deterministic even if backend start-device flows skip installation.
	// Use install_mode=fast to avoid the streaming APK install path and seed the
	// worker dev cache for later delta installs.
	installBody := map[string]string{
		"app_url":      strings.TrimSpace(buildDetail.DownloadURL),
		"build_id":     buildDetail.ID,
		"install_mode": "fast",
	}
	if bundleID := strings.TrimSpace(buildDetail.PackageName); bundleID != "" {
		installBody["bundle_id"] = bundleID
	}
	ui.PrintInfo("Installing dev build on device...")
	ui.PrintDebug("install payload: app_url=%s bundle_id=%s", maskPresignedURL(installBody["app_url"]), installBody["bundle_id"])
	var installRespBody []byte
	const maxInstallRetries = 3
	for attempt := 0; attempt <= maxInstallRetries; attempt++ {
		installStarted := debugDevActionRequest("install", session.Index, installBody)
		installRespBody, err = deviceMgr.WorkerRequestForSession(ctx, session.Index, "/install", installBody)
		debugDevActionResult("install", session.Index, installStarted, installRespBody, err)
		if err == nil {
			break
		}
		var workerErr *devicesession.WorkerHTTPError
		failureClass := analytics.FailureClassForError(err)
		isDeviceNotReady := errors.As(err, &workerErr) && workerErr.StatusCode == 503 &&
			failureClass != analytics.FailureClassDeviceNotReady && failureClass != analytics.FailureClassSessionEnded
		if !isDeviceNotReady || attempt == maxInstallRetries {
			if isUserCanceled(err) {
				return nil
			}
			return fmt.Errorf("device started but app install failed: %w\nhint: try re-running with --build to force a fresh build+upload", err)
		}
		backoff := time.Duration(1<<uint(attempt)) * time.Second // 1s, 2s, 4s
		ui.PrintDebug("device not ready, retrying install in %s (attempt %d/%d)", backoff, attempt+1, maxInstallRetries)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			if isUserCanceled(ctx.Err()) {
				return nil
			}
			return ctx.Err()
		}
	}
	ui.PrintDebug("install worker response: %s", string(installRespBody))
	if err := ensureWorkerActionSucceeded(installRespBody, "install"); err != nil {
		return fmt.Errorf("device started but app install failed: %w\nhint: try re-running with --build to force a fresh build+upload", err)
	}

	bundleID := strings.TrimSpace(buildDetail.PackageName)
	if bundleID == "" {
		bundleID = extractInstallBundleID(installRespBody)
	}
	if bundleID != "" {
		devSessionProfile.takeFirstLaunch()
		ui.PrintInfo("Launching dev client app...")
		launchPayload := map[string]string{
			"bundle_id": bundleID,
		}
		if packagerHostLaunch && devicePlatform == "ios" {
			if host, scheme := metroPackagerAddressFromTunnelURL(startResult.TunnelURL); host != "" {
				launchPayload["packager_host"] = host
				launchPayload["packager_scheme"] = scheme
			}
		}
		launchStarted := debugDevActionRequest("launch", session.Index, launchPayload)
		launchRespBody, err := deviceMgr.WorkerRequestForSession(ctx, session.Index, "/launch", launchPayload)
		debugDevActionResult("launch", session.Index, launchStarted, launchRespBody, err)
		if err != nil {
			if isUserCanceled(err) {
				return nil
			}
			return fmt.Errorf("app install succeeded but app launch failed: %w", err)
		}
		if err := ensureWorkerActionSucceeded(launchRespBody, "launch"); err != nil {
			return fmt.Errorf("app install succeeded but app launch failed: %w", err)
		}
	} else {
		ui.PrintWarning("Build metadata has no package_name and worker did not return bundle_id; skipping explicit launch and opening deep link directly")
		if profileName, firstProfileLaunch := devSessionProfile.pendingFirstLaunch(); firstProfileLaunch {
			ui.PrintWarning("Session profile %s's deep link opens on the app's first launch, so it didn't open; launch the app to sign in", profileName)
		}
	}

	deepLinkURL := strings.TrimSpace(startResult.DeepLinkURL)
	manualDeepLinkRequired := false
	if packagerHostLaunch {
		// Without a dev client there is no deep link to open. On iOS the
		// packager host was injected into NSUserDefaults via the /launch
		// packager_host parameter. On Android the relay tunnel handles port
		// forwarding. Skip the open_url step.
		ui.PrintInfo("Metro tunnel: %s", startResult.TunnelURL)
		ui.PrintDim("  Hot reload is active. The app loads its JS bundle from the Metro")
		ui.PrintDim("  server via the relay tunnel.")
	} else {
		deepLinkFailureHint := "hint: verify hotreload.providers.expo.app_scheme and try hotreload.providers.expo.use_exp_prefix: true"
		if externalTunnel.fromDeepLink {
			deepLinkFailureHint = "hint: verify the Expo dev-client link matches the installed build; if the scheme or native config changed, rebuild the dev client"
		}
		if deepLinkURL == "" {
			return fmt.Errorf("hot reload started but deep link URL is empty")
		}
		ui.PrintInfo("Opening hot reload deep link...")
		openURLPayload := map[string]string{
			"url": deepLinkURL,
		}
		openURLStarted := debugDevActionRequest("open_url", session.Index, openURLPayload)
		openURLRespBody, err := deviceMgr.WorkerRequestForSession(ctx, session.Index, "/open_url", openURLPayload)
		debugDevActionResult("open_url", session.Index, openURLStarted, openURLRespBody, err)
		if err != nil {
			if isUserCanceled(err) {
				return nil
			}
			if isUnsupportedWorkerRoute(err, "/open_url") {
				manualDeepLinkRequired = true
				ui.PrintWarning("Device does not support /open_url; automatic deep-link navigation is unavailable for this session")
				ui.PrintInfo("Manual step: open this deep link on device: %s", deepLinkURL)
			} else {
				return fmt.Errorf(
					"deep-link navigation failed: %w\n%s",
					err,
					deepLinkFailureHint,
				)
			}
		} else {
			if err := ensureWorkerActionSucceeded(openURLRespBody, "open_url"); err != nil {
				return fmt.Errorf(
					"deep-link navigation failed: %w\n%s",
					err,
					deepLinkFailureHint,
				)
			}
		}
	}

	// The dev-client link must open first; then authenticate the running app.
	if !manualDeepLinkRequired {
		fireAuthBypassAfterLaunch(ctx, deviceMgr, session)
	}

	viewerURL := devSessionViewerURL(session, devMode)

	// Compute packager host once for the rebuild loop. Only bare RN on iOS
	// needs this — the worker writes RCT_jsLocation to NSUserDefaults so the
	// app fetches its JS bundle from the relay tunnel instead of localhost.
	hrPackagerHost := ""
	hrPackagerScheme := ""
	if packagerHostLaunch && devicePlatform == "ios" {
		hrPackagerHost, hrPackagerScheme = metroPackagerAddressFromTunnelURL(startResult.TunnelURL)
	}

	pidPath := devCtxPIDPath(cwd, ctxName)
	pidRoot, err := pidPath.openOrCreateDirectory(true)
	if err != nil {
		return fmt.Errorf("failed to create dev context directory: %w", err)
	}
	defer func() { _ = pidRoot.Close() }()
	startNonce := time.Now().UnixNano()
	if err := writeDevCtxPIDFileInRoot(pidRoot, devContextPIDFileName, os.Getpid(), startNonce); err != nil {
		return err
	}
	defer func() { _ = pidRoot.Remove(devContextPIDFileName) }()

	devCtx := &DevContext{
		Name:              ctxName,
		Profile:           invocation.Profile,
		BranchID:          invocation.BranchID,
		BranchName:        invocation.BranchName,
		Platform:          devicePlatform,
		PlatformKey:       platformKey,
		Provider:          provider.Name(),
		SessionID:         session.SessionID,
		SessionIndex:      session.Index,
		SessionOwned:      sessionOwned,
		ComputerSessionID: computer.SessionID,
		ViewerURL:         viewerURL,
		TunnelURL:         startResult.TunnelURL,
		DeepLinkURL:       startResult.DeepLinkURL,
		Transport:         startResult.Transport,
		RelayID:           startResult.RelayID,
		PID:               os.Getpid(),
		StartedAtNano:     startNonce,
		State:             devContextStateRunning,
		Port:              devContextPortFromStartResult(startResult, providerCfg.GetPort(provider.Name())),
		CreatedAt:         time.Now(),
		LastActivity:      time.Now(),
	}
	_ = saveDevContext(cwd, devCtx)
	_ = setCurrentDevContext(cwd, ctxName)
	defer func() {
		devCtx.State = devContextStateStopped
		devCtx.PID = 0
		devCtx.TunnelURL = ""
		devCtx.DeepLinkURL = ""
		devCtx.Transport = ""
		devCtx.RelayID = ""
		if sessionOwned {
			devCtx.SessionID = ""
			devCtx.SessionIndex = 0
			devCtx.ViewerURL = ""
		}
		_ = saveDevContext(cwd, devCtx)
	}()

	hrStatusPath := devCtxStatusPath(cwd, ctxName)
	defer startDevHostedLoop(client, session.SessionID, devHostedStatic{
		Framework:          invocation.Recipe.Framework,
		Platform:           devicePlatform,
		Loop:               devHostedLoopHotReload,
		BundleID:           bundleID,
		PackagerHostLaunch: packagerHostLaunch && devicePlatform == "ios",
		RebuildAvailable:   !noBuild,
	}).stop()
	writeDevStatusIdle(hrStatusPath, session, viewerURL, startResult.TunnelURL, startResult.DeepLinkURL, startResult.Transport, devicePlatform, false)
	setDevStatusSelection(hrStatusPath, invocation)

	cockpitRebuilds := make(chan struct{}, 1)
	cockpit, cockpitErr := startDevCockpitForContext(context.Background(), cwd, ctxName, viewerURL, !noBuild && strings.TrimSpace(platformKey) != "", cockpitRebuilds, stopper.RequestStop)
	cockpitURL := ""
	if cockpitErr != nil {
		ui.PrintWarning("Local cockpit unavailable: %v", cockpitErr)
	} else {
		cockpitURL = cockpit.URL
		defer cockpit.Close(context.Background())
	}

	printDevReadyFooter(cockpitURL, viewerURL, startResult.DeepLinkURL, manualDeepLinkRequired, packagerHostLaunch, noBuild, ctxName, session.Index)
	printAgentSkillPointer(cmd.ErrOrStderr(), cmd, skillPointerDevReady)

	if openBrowser {
		_ = ui.OpenBrowser(devBrowserOpenTarget(cockpitURL, viewerURL))
	}

	sigusr1 := make(chan os.Signal, 1)
	if sigutil.RebuildSignal != nil {
		signal.Notify(sigusr1, sigutil.RebuildSignal)
	}
	defer signal.Stop(sigusr1)

	deviceMgr.StopIdleTimer(session.Index)

	hrTransport := devpush.NewTransport(client, deviceMgr)
	hrManifestPath := devCtxManifestPath(cwd, ctxName)
	hrCachedManifest, manifestLoadErr := build.LoadManifest(hrManifestPath.trustedRoot, hrManifestPath.relativePath)
	if branchChanged {
		hrCachedManifest = nil
	}
	if manifestLoadErr != nil {
		ui.PrintDim("  Could not load cached manifest: %v", manifestLoadErr)
	}
	// When the initial build came from DerivedData and no manifest exists on
	// disk, seed it from the DerivedData .app so the first [r] rebuild can
	// use delta pushes instead of a full upload.
	if hrCachedManifest == nil && localSimBuildPath != "" {
		if m, mErr := build.BuildManifest(localSimBuildPath); mErr == nil {
			hrCachedManifest = m
			_ = build.SaveManifest(m, hrManifestPath.trustedRoot, hrManifestPath.relativePath)
			ui.PrintDebug("seeded delta manifest from DerivedData build")
		}
	}
	writeDevStatusIdle(hrStatusPath, session, viewerURL, startResult.TunnelURL, startResult.DeepLinkURL, startResult.Transport, devicePlatform, hrCachedManifest != nil)
	var hrBgUploadCancel context.CancelFunc
	defer func() {
		if hrBgUploadCancel != nil {
			hrBgUploadCancel()
		}
	}()
	hrRebuildCount := 0

	// Event loop: session liveness + [r]/SIGUSR1 rebuild + [q]/Ctrl+C quit.
	stdinKeys, restoreTerminal, keybindsEnabled := readStdinKeys(ctx, stopper.RequestStop)
	defer restoreTerminal()
	ticker := time.NewTicker(defaultDevSessionPollInterval)
	defer ticker.Stop()
	sessionEnded := func() bool {
		checkCtx, checkCancel := context.WithTimeout(ctx, 5*time.Second)
		defer checkCancel()
		alive, reason := deviceMgr.CheckSessionAlive(checkCtx, session)
		if !alive {
			ui.PrintWarning("%s", formatHotReloadRuntimeFailure(hotreload.RuntimeFailure{
				Kind:   hotreload.RuntimeFailureDeviceSessionEnded,
				Detail: reason,
				Fatal:  false,
			}))
		}
		return !alive
	}
	runtimeFailures := manager.Failures()

	var lastRebuildStart time.Time
	for {
		var doRebuild bool
		select {
		case <-ctx.Done():
			return nil
		case failure := <-runtimeFailures:
			if failure.Fatal {
				if failure.Kind == hotreload.RuntimeFailureRelayLeaseExpired {
					recovered, recoverErr := recoverHotReloadRelayForDevLoop(
						ctx,
						manager,
						deviceMgr,
						session,
						packagerHostLaunch,
						devicePlatform,
						bundleID,
					)
					if recoverErr == nil {
						startResult = recovered
						devCtx.TunnelURL = recovered.TunnelURL
						devCtx.DeepLinkURL = recovered.DeepLinkURL
						devCtx.Transport = recovered.Transport
						devCtx.RelayID = recovered.RelayID
						devCtx.Port = recovered.DevServerPort
						devCtx.LastActivity = time.Now()
						_ = saveDevContext(cwd, devCtx)
						updateDevStatusHotReloadURLs(hrStatusPath, recovered)
						if packagerHostLaunch && devicePlatform == "ios" {
							hrPackagerHost, hrPackagerScheme = metroPackagerAddressFromTunnelURL(recovered.TunnelURL)
						}
						ui.PrintSuccess("Hot reload relay recovered")
						continue
					}
					failure.Detail = appendRuntimeFailureDetail(failure.Detail, fmt.Sprintf("relay recovery failed: %v", recoverErr))
				}
				msg := formatHotReloadRuntimeFailure(failure)
				cancel()
				if !failure.ProcessExited {
					return fmt.Errorf("%s", msg)
				}
				if len(failure.StderrTail) > 0 {
					ui.PrintWarning("Last %s stderr lines before it exited:", failure.Provider)
					for _, line := range failure.StderrTail {
						ui.PrintDim("  %s", line)
					}
				}
				if failure.ExitCode >= 0 && failure.ExitCode <= 255 {
					analytics.SetCommandCompletion(ctx, analytics.CommandCompletion{
						Properties: map[string]interface{}{"dev_server_exit_code": failure.ExitCode},
					})
				}
				return analytics.WithFailureClass(fmt.Errorf("%s", msg), analytics.FailureClassMetroExited)
			}
			msg := formatHotReloadRuntimeFailure(failure)
			ui.PrintWarning("%s", msg)
			continue
		case tunnelErr := <-metroTunnel.failures():
			if sessionEnded() {
				cancel()
				return nil
			}
			return fmt.Errorf("the tunnel between computer %s and Metro on this machine died, so the app can't load changes: %w. Run revyl dev again", computer.SessionID, tunnelErr)
		case <-ticker.C:
			if sessionEnded() {
				cancel()
				return nil
			}
			if devHosted.rebuildRequested() && !noBuild {
				ui.PrintInfo("Rebuild requested by a hosted Revyl tool")
				doRebuild = true
			}
		case <-sigusr1:
			if noBuild {
				ui.PrintWarning("Rebuild disabled (--no-build). Use your local dev server to reload.")
				continue
			}
			doRebuild = true
		case <-cockpitRebuilds:
			if noBuild {
				ui.PrintWarning("Rebuild disabled (--no-build). Use your local dev server to reload.")
				continue
			}
			doRebuild = true
		case key := <-stdinKeys:
			switch key {
			case 'r':
				if noBuild {
					ui.PrintWarning("Rebuild disabled (--no-build). Use your local dev server to reload.")
					continue
				}
				doRebuild = true
			case 'q':
				stopper.RequestStop()
				return nil
			}
		}

		if !doRebuild {
			continue
		}

		clean := consumeDevCleanRebuildRequest(devCtxCleanRebuildPath(cwd, ctxName), startNonce)
		if !clean && !lastRebuildStart.IsZero() && time.Since(lastRebuildStart) < rebuildCooldown {
			if drainStdinKeys(stdinKeys) {
				stopper.RequestStop()
				return nil
			}
			continue
		}
		lastRebuildStart = time.Now()

		hrRebuildCount++
		writeDevStatusRebuildStarted(
			hrStatusPath,
			session,
			viewerURL,
			startResult.TunnelURL,
			startResult.DeepLinkURL,
			startResult.Transport,
			devicePlatform,
			hrRebuildCount,
			hrCachedManifest != nil,
			platformKey,
		)
		result := devBuildAndDeltaPush(ctx, cancel, invocation, devicePlatform,
			bundleID, session, deviceMgr, client, hrTransport, hrCachedManifest, hrManifestPath, cwd, hrPackagerHost, hrPackagerScheme,
			func(entry devRebuildLogEntry) {
				appendDevStatusRebuildLog(hrStatusPath, entry, 16)
			}, clean)

		if drainStdinKeys(stdinKeys) {
			stopper.RequestStop()
			return nil
		}
		if isUserCanceled(result.buildErr) || isUserCanceled(result.pushErr) {
			return nil
		}

		writeDevStatus(
			hrStatusPath,
			session,
			viewerURL,
			startResult.TunnelURL,
			startResult.DeepLinkURL,
			startResult.Transport,
			devicePlatform,
			hrRebuildCount,
			hrCachedManifest != nil,
			result,
		)

		if result.buildErr != nil {
			ui.PrintWarning("Rebuild failed: %v", result.buildErr)
			if keybindsEnabled {
				ui.PrintDim("  [r] retry rebuild    [q]/Ctrl+C quit")
			}
			continue
		}
		if result.pushErr != nil {
			ui.PrintWarning("Push failed: %v", result.pushErr)
			if keybindsEnabled {
				ui.PrintDim("  [r] retry rebuild    [q]/Ctrl+C quit")
			}
			continue
		}

		if result.skipped {
			ui.PrintInfo("No changes detected — skipping push")
			if keybindsEnabled {
				ui.PrintDim("  [r] rebuild    [q]/Ctrl+C quit")
			}
			continue
		}

		hrCachedManifest = result.manifest
		if result.newBundleID != "" {
			bundleID = result.newBundleID
		}

		elapsed := formatProgressDuration(result.elapsed)
		timingSummary := formatRebuildTimingSummary(result)
		if result.dataPreserved {
			ui.PrintSuccess("Rebuilt (%s) - %s", elapsed, timingSummary)
			ui.PrintDim("  App data preserved")
		} else {
			ui.PrintSuccess("Rebuilt + reinstalled (%s) - %s", elapsed, timingSummary)
			if devicePlatform == "ios" {
				ui.PrintDim("  Note: iOS reinstalls clear app data")
			}
		}

		if result.usedDelta {
			ui.PrintDim("  ↻ Background: build uploaded to cloud")
			if hrBgUploadCancel != nil {
				hrBgUploadCancel()
			}
			bgCtx, bgCancel := context.WithCancel(context.Background())
			hrBgUploadCancel = bgCancel
			go backgroundUploadBuild(bgCtx, client, invocation, hrStatusPath)
		}

		ui.Println()
		if keybindsEnabled {
			ui.PrintDim("  [r] rebuild    [q]/Ctrl+C quit")
		}
	}
}

func canUseDevPreexistingSimulatorArtifact(invocation projectDevInvocation) bool {
	return strings.TrimSpace(invocation.Recipe.Framework) != "expo"
}

func devDomainStatus(err error) string {
	if err == nil {
		return "completed"
	}
	var completedErr *analytics.CompletedError
	if errors.As(err, &completedErr) {
		switch completedErr.Completion().DomainStatus {
		case "cancelled", "failed", "interrupted", "timed_out":
			return completedErr.Completion().DomainStatus
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed_out"
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	return "failed"
}

func isCIEnvironment() bool {
	return strings.TrimSpace(os.Getenv("CI")) != "" ||
		strings.TrimSpace(os.Getenv("GITHUB_ACTIONS")) != ""
}

// devSessionViewerURL returns the canonical session viewer route for the active
// device session, preferring `/sessions/<session_id>` over legacy viewer paths.
func devSessionViewerURL(session *devicesession.DeviceSession, devMode bool) string {
	if session == nil {
		return ""
	}

	appURL := strings.TrimRight(config.GetAppURL(devMode), "/")
	sessionID := strings.TrimSpace(session.SessionID)
	if sessionID != "" && appURL != "" {
		return fmt.Sprintf("%s/sessions/%s", appURL, url.PathEscape(sessionID))
	}

	viewerURL := strings.TrimSpace(session.ViewerURL)
	if devMode && appURL != "" {
		viewerURL = strings.Replace(viewerURL, "https://app.revyl.ai", appURL, 1)
	}
	return viewerURL
}

func printDevReadyFooter(cockpitURL, viewerURL, deepLinkURL string, manualDeepLinkRequired, isBareRN, noBuild bool, ctxName string, sessionIndex int) {
	ui.Println()
	ui.PrintSuccess("Dev loop ready")
	printDevBrowserLinks(cockpitURL, viewerURL)
	if isBareRN {
		ui.PrintInfo("Tunnel URL: %s", deepLinkURL)
	} else {
		ui.PrintInfo("Deep Link: %s", deepLinkURL)
		if manualDeepLinkRequired {
			ui.PrintWarning("Deep link was not opened automatically on this worker. Use the Deep Link above in the device browser/dev client.")
		}
	}
	ui.Println()
	if noBuild {
		ui.PrintDim("  [q]/Ctrl+C quit")
	} else {
		ui.PrintDim("  [r] rebuild native + reinstall    [q]/Ctrl+C quit")
	}
	ui.Println()
	ui.PrintInfo("Context: %s", ctxName)
	ui.PrintDim("  Starting another loop here? Run revyl dev again; Revyl will pick a safe context name.")
	ui.Println()
	printNewTerminalHints(ctxName, sessionIndex)
}

func printDevBrowserLinks(cockpitURL, viewerURL string) {
	if strings.TrimSpace(cockpitURL) != "" {
		ui.PrintLink("Local cockpit", cockpitURL)
	}
	ui.PrintLink("Hosted viewer", viewerURL)
}

func devBrowserOpenTarget(cockpitURL, viewerURL string) string {
	if strings.TrimSpace(cockpitURL) != "" {
		return cockpitURL
	}
	return viewerURL
}

func printHotReloadReady(providerDisplay string, startResult *hotreload.StartResult) {
	if startResult != nil && startResult.Transport == hotreload.TransportLocal {
		ui.PrintSuccess("Hot reload ready: %s server is running at %s; the device reaches it over this computer's localhost, with no tunnel", providerDisplay, startResult.TunnelURL)
		return
	}
	ui.PrintSuccess("Hot reload ready: %s server and tunnel are running", providerDisplay)
	if startResult == nil {
		return
	}
	if startResult.RelayID != "" {
		ui.PrintDebug("  relay: %s", startResult.RelayID)
	}
	if startResult.TunnelURL != "" {
		ui.PrintDebug("  tunnel: %s", startResult.TunnelURL)
	}
}

func formatHotReloadRuntimeFailure(f hotreload.RuntimeFailure) string {
	parts := []string{f.Message()}
	if strings.TrimSpace(f.Detail) != "" {
		parts = append(parts, f.Detail)
	}
	if strings.TrimSpace(f.Provider) != "" {
		parts = append(parts, "provider="+f.Provider)
	}
	if f.Port > 0 {
		parts = append(parts, fmt.Sprintf("port=%d", f.Port))
	}
	if strings.TrimSpace(f.RelayID) != "" {
		parts = append(parts, "relay="+f.RelayID)
	}
	if hint := strings.TrimSpace(f.Hint()); hint != "" {
		parts = append(parts, "hint: "+hint)
	}
	return strings.Join(parts, " | ")
}

func appendRuntimeFailureDetail(existing string, detail string) string {
	existing = strings.TrimSpace(existing)
	detail = strings.TrimSpace(detail)
	if existing == "" {
		return detail
	}
	if detail == "" || strings.Contains(existing, detail) {
		return existing
	}
	return existing + "; " + detail
}

func metroPackagerAddressFromTunnelURL(rawURL string) (string, string) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", ""
	}
	host := parsed.Hostname()
	if host == "" {
		return "", ""
	}
	port := parsed.Port()
	if port == "" && parsed.Scheme == "https" {
		port = "443"
	} else if port == "" {
		port = "80"
	}
	scheme := parsed.Scheme
	if scheme == "" {
		scheme = "https"
	}
	return host + ":" + port, scheme
}

func recoverHotReloadRelayForDevLoop(
	ctx context.Context,
	manager *hotreload.Manager,
	requester workerSessionRequester,
	session *devicesession.DeviceSession,
	packagerHostLaunch bool,
	devicePlatform string,
	bundleID string,
) (*hotreload.StartResult, error) {
	recovered, err := manager.RecoverRelay(ctx)
	if err != nil {
		return nil, err
	}
	if err := retargetHotReloadDevice(ctx, requester, session, packagerHostLaunch, devicePlatform, bundleID, recovered); err != nil {
		return nil, err
	}
	return recovered, nil
}

// retargetHotReloadDevice points the running app at a replacement relay: a
// dev client opens the new deep link, and an app launched with a packager host
// relaunches with the new one.
func retargetHotReloadDevice(
	ctx context.Context,
	requester workerSessionRequester,
	session *devicesession.DeviceSession,
	packagerHostLaunch bool,
	devicePlatform string,
	bundleID string,
	recovered *hotreload.StartResult,
) error {
	if recovered == nil {
		return fmt.Errorf("replacement relay result is empty")
	}
	if !packagerHostLaunch {
		deepLink := strings.TrimSpace(recovered.DeepLinkURL)
		if deepLink == "" {
			return fmt.Errorf("replacement Expo deep link is empty")
		}
		resp, err := requester.WorkerRequestOnSession(ctx, session, "/open_url", map[string]string{"url": deepLink})
		if err != nil {
			return err
		}
		return ensureWorkerActionSucceeded(resp, "open_url")
	}
	if strings.TrimSpace(devicePlatform) != "ios" {
		return fmt.Errorf("relay re-acquire without a dev client currently supports iOS only")
	}
	identifier := strings.TrimSpace(bundleID)
	if identifier == "" {
		return fmt.Errorf("bundle id is required to relaunch the app after relay recovery")
	}
	packagerHost, packagerScheme := metroPackagerAddressFromTunnelURL(recovered.TunnelURL)
	if packagerHost == "" {
		return fmt.Errorf("replacement relay URL is not a valid Metro packager host")
	}
	resp, err := requester.WorkerRequestOnSession(ctx, session, "/launch", map[string]string{
		"bundle_id":       identifier,
		"packager_host":   packagerHost,
		"packager_scheme": packagerScheme,
	})
	if err != nil {
		return err
	}
	return ensureWorkerActionSucceeded(resp, "launch")
}

// printNewTerminalHints prints session management and device interaction commands
// the user can run from a separate terminal. Includes the session index (-s
// flag) so device commands work with multiple sessions.
//
// Parameters:
//   - ctxName: the dev context name (e.g. "default") for attach/status commands
//   - sessionIndex: the device session index for -s flags on device commands
func printNewTerminalHints(ctxName string, sessionIndex int) {
	ui.PrintInfo("In a new terminal:")
	ui.Println()
	ui.PrintDim("  Manage the session:")
	ui.PrintDim("    revyl dev status                # session state + rebuild history")
	ui.PrintDim("    revyl dev rebuild               # trigger native rebuild + reinstall")
	ui.PrintDim("    revyl dev list                  # show named contexts")
	ui.Println()
	ui.PrintDim("  Interact with the device:")
	ui.PrintDim("    revyl device tap --target \"Login button\" -s %d    # AI-grounded tap", sessionIndex)
	ui.PrintDim("    revyl device instruction \"log in and verify\" -s %d  # multi-step AI instruction", sessionIndex)
	ui.PrintDim("    revyl device screenshot -s %d                       # save a screenshot locally", sessionIndex)
	ui.PrintDim("    revyl device validation -s %d \"expected outcome\"    # verify a user-visible outcome", sessionIndex)
	ui.Println()
	ui.PrintDim("  Promote a verified flow:")
	ui.PrintDim("    revyl test create <name> --from-session <id>")
	ui.PrintDim("    revyl test run <name>")
}

// printDevPreflight renders the structured pre-flight checklist box showing
// build classification, compatibility verdict, and actionable fix commands.
//
// Parameters:
//   - providerDisplay: human-readable provider name (e.g. "Expo")
//   - devicePlatform: target platform (e.g. "ios", "android")
//   - platformKey: build platform key (e.g. "ios-dev")
//   - buildVersionID: the resolved build version ID
//   - source: how the build was selected ("branch:...", "latest", "explicit")
//   - ver: the full BuildVersion if available (nil for explicit --build-version-id)
//   - metadata: build metadata for classification
//   - providerName: provider identifier for heuristics (e.g. "expo")
//   - cwd: working directory for branch detection
func printDevPreflight(
	providerDisplay, devicePlatform, platformKey, buildVersionID, source string,
	ver *api.BuildVersion,
	metadata map[string]interface{},
	providerName, cwd string,
) {
	var rows []ui.PreflightRow

	platformDisplay := devicePlatform
	if platformKey != "" {
		platformDisplay = fmt.Sprintf("%s (%s)", devicePlatform, platformKey)
	}
	rows = append(rows,
		ui.PreflightRow{Key: "Provider:", Value: providerDisplay},
		ui.PreflightRow{Key: "Platform:", Value: platformDisplay},
	)

	buildLabel := buildVersionID
	if ver != nil && ver.Version != "" {
		buildLabel = ver.Version
	}
	rows = append(rows, ui.PreflightRow{Key: "Build:", Value: buildLabel})

	buildBranch := ""
	if ver != nil {
		buildBranch = buildselection.ExtractBranch(ver.Metadata)
		if ver.BranchName != "" {
			rows = append(rows, ui.PreflightRow{Key: "Revyl branch:", Value: ver.BranchName})
		}
	}
	currentBranch := buildselection.CurrentBranch(cwd)
	branchRow := buildBranchRow(buildBranch, currentBranch)
	if branchRow != nil {
		rows = append(rows, *branchRow)
	}

	preflight := buildselection.ClassifyBuild(metadata, providerName, platformKey)

	typeIcon := ""
	switch preflight.Compatible {
	case buildselection.CompatibleYes:
		typeIcon = "✓"
	case buildselection.CompatibleNo:
		typeIcon = "✗"
	case buildselection.CompatibleUnknown:
		typeIcon = "⚠"
	}
	rows = append(rows, ui.PreflightRow{Key: "Build type:", Value: string(preflight.Class), Icon: typeIcon})

	if ver != nil && ver.UploadedAt != "" {
		rows = append(rows, ui.PreflightRow{Key: "Uploaded:", Value: ver.UploadedAt})
	}

	var verdict ui.PreflightVerdict
	var verdictText string
	switch preflight.Compatible {
	case buildselection.CompatibleYes:
		verdict = ui.PreflightPass
		verdictText = "Build is compatible with hot reload"
	case buildselection.CompatibleNo:
		verdict = ui.PreflightFail
		verdictText = "This build will NOT work with hot reload"
	default:
		verdict = ui.PreflightWarn
		verdictText = "Could not verify hot-reload compatibility"
	}

	fixHeader := ""
	if preflight.Compatible == buildselection.CompatibleNo {
		fixHeader = "To fix, upload a dev client build:"
	}

	ui.PrintPreflightBox(ui.PreflightBoxInput{
		Rows:        rows,
		Verdict:     verdict,
		VerdictText: verdictText,
		Explanation: preflight.Reason,
		FixHeader:   fixHeader,
		FixCommands: preflight.FixCommands,
		Warnings:    preflight.Warnings,
	})
}

// buildBranchRow creates the "Source Git:" row for the pre-flight box.
// Returns nil if no meaningful branch info is available.
func buildBranchRow(buildBranch, currentBranch string) *ui.PreflightRow {
	if buildBranch != "" && buildBranch == currentBranch {
		return &ui.PreflightRow{Key: "Source Git:", Value: buildBranch + " (matches current)", Icon: "✓"}
	}

	if currentBranch != "" && buildBranch != "" {
		return &ui.PreflightRow{Key: "Source Git:", Value: buildBranch + " (no match for " + currentBranch + ")", Icon: "⚠"}
	}

	if buildBranch != "" {
		return &ui.PreflightRow{Key: "Source Git:", Value: buildBranch}
	}

	return nil
}

type devSessionStarter interface {
	StartSession(ctx context.Context, opts devicesession.StartSessionOptions) (int, *devicesession.DeviceSession, error)
}

type devSessionProgressHooks struct {
	startSpinner func(message string)
	stopSpinner  func()
	printInfo    func(format string, args ...interface{})
	printWarning func(format string, args ...interface{})
}

type devSessionStartResult struct {
	index   int
	session *devicesession.DeviceSession
	err     error
}

func defaultDevSessionProgressHooks() devSessionProgressHooks {
	return devSessionProgressHooks{
		startSpinner: ui.StartSpinner,
		stopSpinner:  ui.StopSpinner,
		printInfo:    ui.PrintInfo,
		printWarning: ui.PrintWarning,
	}
}

func startDevSessionWithProgress(
	ctx context.Context,
	starter devSessionStarter,
	opts devicesession.StartSessionOptions,
	hintEvery time.Duration,
	hooks *devSessionProgressHooks,
) (int, *devicesession.DeviceSession, error) {
	if starter == nil {
		return -1, nil, fmt.Errorf("device session starter is required")
	}

	resolvedHooks := defaultDevSessionProgressHooks()
	if hooks != nil {
		if hooks.startSpinner != nil {
			resolvedHooks.startSpinner = hooks.startSpinner
		}
		if hooks.stopSpinner != nil {
			resolvedHooks.stopSpinner = hooks.stopSpinner
		}
		if hooks.printInfo != nil {
			resolvedHooks.printInfo = hooks.printInfo
		}
		if hooks.printWarning != nil {
			resolvedHooks.printWarning = hooks.printWarning
		}
	}

	if hintEvery <= 0 {
		hintEvery = 30 * time.Second
	}

	platform := strings.TrimSpace(opts.Platform)
	if platform == "" {
		platform = "cloud"
	}
	hostedComputerID := strings.TrimSpace(opts.ComputerSessionID)
	if hostedComputerID == "" {
		hostedComputerID = strings.TrimSpace(opts.DefaultComputerSessionID)
	}
	spinnerMessage := fmt.Sprintf("Provisioning %s device...", platform)
	if hostedComputerID != "" {
		spinnerMessage = fmt.Sprintf("Starting %s app session inside computer...", platform)
	}
	if opts.OnQueued == nil {
		opts.OnQueued = func(notice *billingstatus.QueueNotice) {
			resolvedHooks.stopSpinner()
			printQueueNotice(notice)
			resolvedHooks.startSpinner("Waiting for a free device...")
		}
	}
	if opts.OnWarning == nil && (opts.DiagnosticsMode != "" || hostedComputerID != "") {
		opts.OnWarning = func(warning string) {
			resolvedHooks.stopSpinner()
			resolvedHooks.printWarning("%s", warning)
			resolvedHooks.startSpinner(spinnerMessage)
		}
	}
	resolvedHooks.startSpinner(spinnerMessage)
	defer resolvedHooks.stopSpinner()

	resultCh := make(chan devSessionStartResult, 1)
	go func() {
		index, session, err := starter.StartSession(ctx, opts)
		resultCh <- devSessionStartResult{index: index, session: session, err: err}
	}()

	startedAt := time.Now()
	ticker := time.NewTicker(hintEvery)
	defer ticker.Stop()

	for {
		select {
		case result := <-resultCh:
			if result.err == nil && result.session != nil && result.session.UsageNotice.Text() != "" {
				resolvedHooks.stopSpinner()
				printBillingNotice(result.session.UsageNotice)
				devStatusWriteMu.Lock()
				devBillingNotice = result.session.UsageNotice
				devStatusWriteMu.Unlock()
			}
			return result.index, result.session, result.err
		case <-ticker.C:
			elapsed := time.Since(startedAt).Round(time.Second)
			if elapsed < time.Second {
				elapsed = time.Second
			}
			resolvedHooks.stopSpinner()
			if hostedComputerID != "" {
				resolvedHooks.printInfo("Still starting %s session inside computer... (%s elapsed). Waiting for simulator/browser readiness (cold or restoring computers can take a minute).", platform, elapsed)
			} else {
				resolvedHooks.printInfo("Still provisioning device... (%s elapsed). Waiting for worker + device readiness.", elapsed)
			}
			resolvedHooks.startSpinner(spinnerMessage)
		}
	}
}

func isContextCanceledError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "context canceled")
}

func ensureWorkerActionSucceeded(respBody []byte, expectedAction string) error {
	return devicesession.EnsureWorkerActionSucceeded(respBody, expectedAction)
}

type workerInstallMetadata struct {
	BundleID    string `json:"bundle_id"`
	PackageName string `json:"package_name"`
	AppPackage  string `json:"app_package"`
}

func extractInstallBundleID(respBody []byte) string {
	var meta workerInstallMetadata
	if err := json.Unmarshal(respBody, &meta); err != nil {
		return ""
	}
	for _, candidate := range []string{meta.BundleID, meta.PackageName, meta.AppPackage} {
		if value := strings.TrimSpace(candidate); value != "" {
			return value
		}
	}
	return ""
}

func isReplaceableInstallConflict(err error) bool {
	message := err.Error()
	return strings.Contains(message, "INSTALL_FAILED_VERSION_DOWNGRADE") ||
		strings.Contains(message, "INSTALL_FAILED_UPDATE_INCOMPATIBLE")
}

func isUnsupportedWorkerRoute(err error, path string) bool {
	var workerErr *devicesession.WorkerHTTPError
	if !errors.As(err, &workerErr) {
		return false
	}
	return workerErr.StatusCode == 404 && strings.TrimSpace(workerErr.Path) == strings.TrimSpace(path)
}

// defaultDevSessionPollInterval is the interval between backend status checks
// in the dev loop. Overridden in tests for fast execution.
var defaultDevSessionPollInterval = 10 * time.Second

func isNoSessionAtIndexError(err error, index int) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), fmt.Sprintf("no session at index %d", index))
}

func resolveRebuildLoopPlatform(
	cfg *config.ProjectConfig,
	requestedPlatform string,
	explicitPlatformKey string,
	platformFlagExplicit bool,
) (string, string, error) {
	if cfg == nil || len(cfg.Build.Platforms) == 0 {
		return "", "", fmt.Errorf("no build platforms configured in .revyl/config.yaml")
	}

	normalizedPlatform, err := normalizeMobilePlatform(requestedPlatform, "ios")
	if err != nil {
		return "", "", err
	}

	keys := make([]string, 0, len(cfg.Build.Platforms))
	for key := range cfg.Build.Platforms {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	buildableKeys := buildablePlatformKeys(cfg)
	if len(buildableKeys) == 0 {
		return "", "", fmt.Errorf("no buildable platforms configured in .revyl/config.yaml")
	}

	if explicitPlatformKey != "" {
		platformCfg, ok := cfg.Build.Platforms[explicitPlatformKey]
		if !ok {
			return "", "", fmt.Errorf("build.platforms.%s not found", explicitPlatformKey)
		}
		if !isRunnableBuildPlatform(platformCfg) {
			return "", "", buildPlatformNeedsSetupError(explicitPlatformKey)
		}

		devicePlatform := platformFromKey(explicitPlatformKey)
		if devicePlatform == "" {
			if !platformFlagExplicit {
				return "", "", fmt.Errorf(
					"build.platforms.%s does not indicate ios or android; pass --platform ios|android alongside --platform-key or rename the key",
					explicitPlatformKey,
				)
			}
			devicePlatform = normalizedPlatform
		}
		if platformFlagExplicit && devicePlatform != normalizedPlatform {
			return "", "", fmt.Errorf(
				"build.platforms.%s is an %s build, but --platform %s was requested",
				explicitPlatformKey,
				devicePlatform,
				normalizedPlatform,
			)
		}
		return explicitPlatformKey, devicePlatform, nil
	}

	if platformKey := pickBestBuildPlatformKey(cfg, normalizedPlatform); platformKey != "" {
		return platformKey, normalizedPlatform, nil
	}

	if len(buildableKeys) == 1 {
		devicePlatform := platformFromKey(buildableKeys[0])
		if devicePlatform == "" {
			if !platformFlagExplicit {
				return "", "", fmt.Errorf(
					"build.platforms.%s does not indicate ios or android; pass --platform ios|android or rename the key",
					buildableKeys[0],
				)
			}
			devicePlatform = normalizedPlatform
		}
		return buildableKeys[0], devicePlatform, nil
	}

	return "", "", fmt.Errorf(
		"could not infer a build.platforms key for %s. Available keys: %s. Use --platform-key to choose one",
		normalizedPlatform,
		strings.Join(buildableKeys, ", "),
	)
}

func printRebuildLoopControls(keybindsEnabled bool, retry bool) {
	if keybindsEnabled {
		if retry {
			ui.PrintDim("  [r] retry rebuild    [q]/Ctrl+C quit")
			return
		}
		ui.PrintDim("  [r] rebuild + reinstall    [q]/Ctrl+C quit")
		return
	}

	ui.PrintDim("  Trigger rebuild: revyl dev rebuild")
	ui.PrintDim("  Stop session:    Ctrl+C")
}

func formatBuildVersionLabel(version *api.BuildVersion) string {
	if version == nil {
		return "unknown"
	}

	buildVersion := strings.TrimSpace(version.Version)
	buildID := strings.TrimSpace(version.ID)
	switch {
	case buildVersion != "" && buildID != "" && buildVersion != buildID:
		return fmt.Sprintf("%s (%s)", buildVersion, buildID)
	case buildVersion != "":
		return buildVersion
	case buildID != "":
		return buildID
	default:
		return "unknown"
	}
}

func appIdentifierLabel(devicePlatform string) string {
	if strings.EqualFold(devicePlatform, "ios") {
		return "Bundle ID"
	}
	if strings.EqualFold(devicePlatform, "android") {
		return "Package name"
	}
	return "App identifier"
}

func formatInstalledAppIdentifier(devicePlatform, identifier string) string {
	value := strings.TrimSpace(identifier)
	if value == "" {
		return ""
	}
	return fmt.Sprintf("%s %s", appIdentifierLabel(devicePlatform), value)
}

// workerSessionRequester issues worker actions against an already-resolved
// session. Taking the session rather than its local index lets these helpers
// serve sessions targeted by durable ID, which carry no local index.
type workerSessionRequester interface {
	WorkerRequestOnSession(ctx context.Context, session *devicesession.DeviceSession, path string, body interface{}) ([]byte, error)
}

func tryLaunchInstalledApp(
	ctx context.Context,
	requester workerSessionRequester,
	session *devicesession.DeviceSession,
	devicePlatform string,
	appIdentifier string,
	packagerHost string,
	packagerScheme string,
) error {
	identifier := strings.TrimSpace(appIdentifier)
	takeLaunch := devSessionProfile.takeFirstLaunch
	if identifier == "" {
		takeLaunch = devSessionProfile.pendingFirstLaunch
	}
	profileName, firstProfileLaunch := takeLaunch()
	err := launchInstalledApp(
		ctx,
		requester,
		session,
		appIdentifier,
		packagerHost,
		packagerScheme,
	)
	if err == nil {
		return nil
	}
	if identifier == "" {
		ui.PrintWarning(
			"App install succeeded, but no %s was returned. Skipping explicit launch.",
			strings.ToLower(appIdentifierLabel(devicePlatform)),
		)
		if firstProfileLaunch {
			ui.PrintWarning("Session profile %s's deep link opens on the app's first launch, so it didn't open; launch the app to sign in", profileName)
		}
		return nil
	}
	if firstProfileLaunch && ctx.Err() == nil {
		return &sessionProfileFirstLaunchError{profile: profileName, app: formatInstalledAppIdentifier(devicePlatform, identifier), err: err}
	}
	ui.PrintWarning(
		"App install succeeded, but launch failed (%s): %v",
		formatInstalledAppIdentifier(devicePlatform, identifier),
		err,
	)
	return nil
}

// sessionProfileFirstLaunchError is the app's first launch failing on a
// session whose profile ran, which leaves the profile's deep link unopened.
type sessionProfileFirstLaunchError struct {
	profile string
	app     string
	err     error
}

func (e *sessionProfileFirstLaunchError) Error() string {
	return fmt.Sprintf("session profile %s: the app's first launch failed (%s), so its deep link didn't open: %v", e.profile, e.app, e.err)
}

func (e *sessionProfileFirstLaunchError) Unwrap() error { return e.err }

func launchInstalledApp(
	ctx context.Context,
	requester workerSessionRequester,
	session *devicesession.DeviceSession,
	appIdentifier string,
	packagerHost string,
	packagerScheme string,
) error {
	identifier := strings.TrimSpace(appIdentifier)
	if identifier == "" {
		return fmt.Errorf("app identifier is required to launch the installed app")
	}

	payload := map[string]string{"bundle_id": identifier}
	if packagerHost != "" {
		payload["packager_host"] = packagerHost
	}
	if packagerScheme != "" {
		payload["packager_scheme"] = packagerScheme
	}

	launchResp, err := requester.WorkerRequestOnSession(
		ctx,
		session,
		"/launch",
		payload,
	)
	if err != nil {
		return err
	}
	if err := ensureWorkerActionSucceeded(launchResp, "launch"); err != nil {
		return err
	}

	// A (re)launch starts a fresh app process, so re-authenticate it.
	fireAuthBypassAfterLaunch(ctx, requester, session)
	return nil
}

func launchIOSAppAfterDeltaInstall(
	ctx context.Context,
	requester workerSessionRequester,
	session *devicesession.DeviceSession,
	devicePlatform string,
	installedBundleID string,
	fallbackBundleID string,
	packagerHost string,
	packagerScheme string,
) error {
	if !strings.EqualFold(strings.TrimSpace(devicePlatform), "ios") {
		return nil
	}
	launchID := strings.TrimSpace(installedBundleID)
	if launchID == "" {
		launchID = strings.TrimSpace(fallbackBundleID)
	}
	return launchInstalledApp(
		ctx,
		requester,
		session,
		launchID,
		packagerHost,
		packagerScheme,
	)
}

// maskPresignedURL redacts the query string from presigned S3/GCS URLs to
// prevent leaking time-limited auth tokens in logs or CI output.
func maskPresignedURL(rawURL string) string {
	if idx := strings.Index(rawURL, "?"); idx > 0 {
		return rawURL[:idx] + "?<redacted>"
	}
	return rawURL
}

type devRebuildBuildResolver interface {
	ResolveBuildSelection(ctx context.Context, appID string, selection api.BuildSelection) (*api.BuildVersionDetail, error)
	GetBuildVersionDownloadURL(ctx context.Context, versionID string) (*api.BuildVersionDetail, error)
}

func resolveDevRebuildInitialBuild(
	ctx context.Context,
	resolver devRebuildBuildResolver,
	appID string,
	uploadedVersionID string,
	selections ...api.BuildSelection,
) (*api.BuildVersion, *api.BuildVersionDetail, error) {
	versionID := strings.TrimSpace(uploadedVersionID)
	selectedVersion := &api.BuildVersion{ID: versionID}
	if versionID == "" {
		selection := api.BuildSelection{}
		if len(selections) > 0 {
			selection = selections[0]
		}
		detail, err := resolver.ResolveBuildSelection(ctx, appID, selection)
		if err != nil {
			return nil, nil, fmt.Errorf("could not resolve branch build: %w", err)
		}
		if detail == nil {
			return nil, nil, fmt.Errorf("no builds found for app %s", appID)
		}
		return &api.BuildVersion{ID: detail.ID, Version: detail.Version, BranchID: detail.BranchID, BranchName: detail.BranchName}, detail, nil
	}

	buildDetail, err := resolver.GetBuildVersionDownloadURL(ctx, versionID)
	if err != nil {
		return nil, nil, fmt.Errorf("could not resolve build download URL: %w", err)
	}
	if strings.TrimSpace(selectedVersion.Version) == "" {
		selectedVersion.Version = buildDetail.Version
	}
	return selectedVersion, buildDetail, nil
}

// runDevRebuildOnly implements a rebuild-based dev loop for native projects
// (Gradle, Xcode, Swift) that lack hot reload support. The loop provisions a
// cloud device, builds and installs the app, then waits for the user to press
// [r] to rebuild+reinstall or [q]/Ctrl+C to quit.
func runDevRebuildOnly(cmd *cobra.Command, invocation projectDevInvocation, apiKey, ctxName string) error {
	computer := resolveDevComputerTarget(cmd)
	cwd := invocation.ProjectRoot
	noBuild := devStartNoBuild
	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)

	platformKey := invocation.Platform
	devicePlatform := invocation.Platform

	ctxName, err := resolveDevStartContextName(cwd, getDevContextFlag(cmd), devicePlatform)
	if err != nil {
		return err
	}
	if running, err := printIfDevStartContextAlreadyRunning(cwd, ctxName, invocation, computer.SessionID); err != nil {
		return err
	} else if running {
		return nil
	}
	previousContext, _ := loadDevContext(cwd, ctxName)
	branchChanged := previousContext == nil || previousContext.BranchID != invocation.BranchID
	if branchChanged {
		if err := removeManagedRuntimeFile(devCtxManifestPath(cwd, ctxName)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("clear native cache for changed branch: %w", err)
		}
	}

	timeout := devIdleTimeoutSeconds(cmd, invocation)

	openBrowser := effectiveDevOpenBrowser(cmd, invocation.ConfigPath)

	ui.PrintBanner(version)
	ui.Println()
	ui.PrintInfo("Dev loop (%s / %s/%s)", invocation.Recipe.Framework, invocation.Profile, invocation.Platform)
	if !noBuild {
		ui.PrintDim("Press [r] to rebuild + reinstall once the device is ready")
	}
	ui.Println()

	// Ensure the platform has an app linked.
	if strings.TrimSpace(invocation.AppID) == "" {
		invocation, err = ensureDevApp(cmd, client, invocation)
		if err != nil {
			return err
		}
	}

	appID := strings.TrimSpace(invocation.AppID)
	uploadedVersionID := strings.TrimSpace(devStartBuildVerID)
	needsBuild := devStartBuild || invocation.branchAwaitsFirstUpload()
	var existingDetail *api.BuildVersionDetail
	if !needsBuild {
		existing, resolveErr := client.ResolveBuildSelection(cmd.Context(), appID, devBuildSelection(invocation))
		if resolveErr != nil && !devResolveErrorNeedsBuild(invocation, resolveErr) {
			return resolveErr
		}
		if resolveErr == nil {
			existingDetail = existing
			uploadedVersionID = existing.ID
			invocation = invocation.withResolvedBranch(existing.BranchID, existing.BranchName)
		} else {
			needsBuild = true
		}
	}

	if noBuild {
		needsBuild = false
		if uploadedVersionID == "" {
			return fmt.Errorf("no existing build found and --no-build is active; build and upload first (revyl build) or pass --build-version-id")
		}
	}

	// When a build is needed but --build was NOT explicitly requested, try to
	// find and upload a local Xcode simulator .app from DerivedData first.
	// This bootstraps the initial install so native iOS developers can build
	// in Xcode and run `revyl dev` without a separate build command.
	usedLocalSimBuild := false
	var localSimBuildPath string
	if needsBuild && !devStartBuild && build.IsIOSPlatformKey(devicePlatform) {
		simBuild := build.FindSimulatorBuild(cwd)
		if simBuild != nil {
			ui.PrintInfo("Found local simulator build: %s", filepath.Base(simBuild.Path))
			if simBuild.IsStale(4 * time.Hour) {
				ui.PrintWarning("Local simulator build is %s old (built %s)",
					formatBuildAge(simBuild.Age()), simBuild.ModTime.Format("Mon Jan 2 15:04"))
			}
			ui.StartSpinner("Uploading local simulator build...")
			_, _, uploaded, uploadErr := uploadExistingArtifact(cmd.Context(), client, simBuild.Path, appID, cwd, invocation)
			ui.StopSpinner()
			if uploadErr == nil {
				uploadedVersionID = uploaded.VersionID
				invocation = invocation.withResolvedBranch(uploaded.BranchID, uploaded.BranchName)
				needsBuild = false
				usedLocalSimBuild = true
				localSimBuildPath = simBuild.Path
				ui.PrintSuccess("Uploaded local simulator build from DerivedData")
			} else {
				ui.PrintDebug("local simulator upload failed, falling back to configured build: %v", uploadErr)
			}
		}
	}

	if needsBuild {
		ui.PrintInfo("Building %s...", platformKey)
		buildResult, buildErr := performLocalBuild(cmd, projectBuildInvocationFromDev(invocation), apiKey, false, ui.IsInteractive(), false, &buildProgress{})
		if buildErr != nil {
			return fmt.Errorf("build failed: %w", buildErr)
		}
		invocation = invocation.withAppID(buildResult.Invocation.AppID).withResolvedBranch(buildResult.Upload.BranchID, buildResult.Upload.BranchName)
		appID = strings.TrimSpace(invocation.AppID)
		uploadedVersionID = buildResult.Upload.VersionID
	} else if usedLocalSimBuild {
		ui.PrintDim("Using local simulator build for initial install")
	} else if !devStartBuild {
		ui.PrintDim("Using selected branch build (pass --build to force rebuild)")
	}

	var selectedVersion *api.BuildVersion
	var buildDetail *api.BuildVersionDetail
	if existingDetail != nil && strings.TrimSpace(existingDetail.ID) == strings.TrimSpace(uploadedVersionID) {
		selectedVersion = &api.BuildVersion{ID: strings.TrimSpace(existingDetail.ID), Version: existingDetail.Version}
		buildDetail = existingDetail
	} else {
		selectedVersion, buildDetail, err = resolveDevRebuildInitialBuild(
			cmd.Context(), client, appID, uploadedVersionID, devBuildSelection(invocation),
		)
		if err != nil {
			return err
		}
	}

	// Provision device.
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	var interrupted int32
	stopper := newDevLoopStopper(cwd, ctxName, cancel, &interrupted)

	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)
	stopSigHandler := startDevLoopSignalHandler(sigChan, stopper)
	defer stopSigHandler()

	deviceMgr, err := getDeviceSessionMgr(cmd)
	if err != nil {
		return err
	}

	bundleID := strings.TrimSpace(buildDetail.PackageName)
	var session *devicesession.DeviceSession
	sessionOwned := true
	if savedCtx, _ := loadDevContext(cwd, ctxName); savedCtx != nil && savedCtx.SessionID != "" {
		reuse := tryReuseDevContextSession(ctx, deviceMgr, savedCtx, devicePlatform, computer.SessionID)
		if reuse != nil {
			if err := validateLaunchSettingsForSessionReuse(
				devStartLaunchVars,
				devStartLaunchArgSets,
				devStartLaunchArguments,
				devDisableInheritedLaunchVars,
			); err != nil {
				return err
			}
			if err := devSessionProfile.adoptReusedSession(deviceMgr.WorkDir(), reuse.Session.SessionID); err != nil {
				return err
			}
			session = reuse.Session
			sessionOwned = reuse.SessionOwned
			warnInheritedLaunchSettingsIgnoredForReusedDevSession()
		}
	}

	if session == nil {
		printDevDeviceStart(computer)
		startOpts, prepErr := withDevStartLaunchVars(ctx, computer.startOptions(devicesession.StartSessionOptions{
			Platform:       devicePlatform,
			AppID:          appID,
			BuildVersionID: selectedVersion.ID,
			AppURL:         strings.TrimSpace(buildDetail.DownloadURL),
			AppPackage:     bundleID,
			IdleTimeout:    time.Duration(timeout) * time.Second,
			DeviceRunnerID: strings.TrimSpace(devStartDeviceRunnerID),
			SkipAppInstall: true,
		}))
		if prepErr != nil {
			return prepErr
		}
		_, session, err = startDevSessionWithProgress(
			ctx,
			deviceMgr,
			startOpts,
			30*time.Second,
			nil,
		)
		if err != nil {
			if stopper.IsUserCanceled(err) {
				return nil
			}
			return err
		}
		rememberBeforeSessionBootValues(deviceMgr.WorkDir(), session.SessionID)
		devSessionProfile.rememberAppliedProfile(deviceMgr.WorkDir(), session.SessionID)
	}

	if sessionOwned {
		defer func() {
			if stopErr := deviceMgr.StopSession(context.Background(), session.Index); stopErr != nil {
				if !isNoSessionAtIndexError(stopErr, session.Index) {
					ui.PrintWarning("Failed to stop device session: %v", stopErr)
				}
			}
		}()
	}

	devTunnel, err := startDevLoopTunnel(ctx, cmd, deviceMgr, session)
	if err != nil {
		if stopper.IsUserCanceled(err) {
			return nil
		}
		return err
	}
	defer devTunnel.stop(cmd)

	// Install + launch. Use install_mode=fast to seed the worker's dev cache
	// so that subsequent delta pushes have a cached .app to patch.
	// Retry with backoff because the worker may still be attaching the device
	// after the session reaches "running" status.
	ui.PrintInfo("Installing app on device...")
	installBody := map[string]string{
		"app_url":      strings.TrimSpace(buildDetail.DownloadURL),
		"build_id":     buildDetail.ID,
		"install_mode": "fast",
	}
	if bundleID != "" {
		installBody["bundle_id"] = bundleID
	}
	var installResp []byte
	const maxInstallRetries = 3
	for attempt := 0; attempt <= maxInstallRetries; attempt++ {
		installResp, err = deviceMgr.WorkerRequestForSession(ctx, session.Index, "/install", installBody)
		if err == nil {
			break
		}
		var workerErr *devicesession.WorkerHTTPError
		failureClass := analytics.FailureClassForError(err)
		isDeviceNotReady := errors.As(err, &workerErr) && workerErr.StatusCode == 503 &&
			failureClass != analytics.FailureClassDeviceNotReady && failureClass != analytics.FailureClassSessionEnded
		if !isDeviceNotReady || attempt == maxInstallRetries {
			if stopper.IsUserCanceled(err) {
				return nil
			}
			return fmt.Errorf("install failed: %w\nhint: try re-running with --build to force a fresh build+upload", err)
		}
		backoff := time.Duration(1<<uint(attempt)) * time.Second // 1s, 2s, 4s
		ui.PrintDebug("device not ready, retrying install in %s (attempt %d/%d)", backoff, attempt+1, maxInstallRetries)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			if stopper.IsUserCanceled(ctx.Err()) {
				return nil
			}
			return ctx.Err()
		}
	}
	if err := ensureWorkerActionSucceeded(installResp, "install"); err != nil {
		return fmt.Errorf("install failed: %w\nhint: try re-running with --build to force a fresh build+upload", err)
	}
	if bundleID == "" {
		bundleID = extractInstallBundleID(installResp)
	}
	if err := tryLaunchInstalledApp(ctx, deviceMgr, session, devicePlatform, bundleID, "", ""); err != nil {
		return err
	}

	deviceMgr.StopIdleTimer(session.Index)

	viewerURL := devSessionViewerURL(session, devMode)

	pidPath := devCtxPIDPath(cwd, ctxName)
	pidRoot, err := pidPath.openOrCreateDirectory(true)
	if err != nil {
		return fmt.Errorf("failed to create dev context directory: %w", err)
	}
	defer func() { _ = pidRoot.Close() }()
	startNonce := time.Now().UnixNano()
	if err := writeDevCtxPIDFileInRoot(pidRoot, devContextPIDFileName, os.Getpid(), startNonce); err != nil {
		return err
	}
	defer func() { _ = pidRoot.Remove(devContextPIDFileName) }()

	devCtx := &DevContext{
		Name:              ctxName,
		Profile:           invocation.Profile,
		BranchID:          invocation.BranchID,
		BranchName:        invocation.BranchName,
		Platform:          devicePlatform,
		PlatformKey:       platformKey,
		Provider:          devContextProvider(invocation.Recipe.Framework),
		SessionID:         session.SessionID,
		SessionIndex:      session.Index,
		SessionOwned:      sessionOwned,
		ComputerSessionID: computer.SessionID,
		ViewerURL:         viewerURL,
		PID:               os.Getpid(),
		StartedAtNano:     startNonce,
		State:             devContextStateRunning,
		CreatedAt:         time.Now(),
		LastActivity:      time.Now(),
	}
	_ = saveDevContext(cwd, devCtx)
	_ = setCurrentDevContext(cwd, ctxName)
	defer func() {
		devCtx.State = devContextStateStopped
		devCtx.PID = 0
		if sessionOwned {
			devCtx.SessionID = ""
			devCtx.SessionIndex = 0
			devCtx.ViewerURL = ""
		}
		_ = saveDevContext(cwd, devCtx)
	}()

	statusPath := devCtxStatusPath(cwd, ctxName)
	defer startDevHostedLoop(client, session.SessionID, devHostedStatic{
		Framework:        invocation.Recipe.Framework,
		Platform:         devicePlatform,
		Loop:             devHostedLoopLocalRebuild,
		RebuildAvailable: !noBuild,
	}).stop()
	writeDevStatusIdle(statusPath, session, viewerURL, "", "", "", devicePlatform, false)
	setDevStatusSelection(statusPath, invocation)

	cockpitRebuilds := make(chan struct{}, 1)
	cockpit, cockpitErr := startDevCockpitForContext(context.Background(), cwd, ctxName, viewerURL, !noBuild && strings.TrimSpace(platformKey) != "", cockpitRebuilds, stopper.RequestStop)
	cockpitURL := ""
	if cockpitErr != nil {
		ui.PrintWarning("Local cockpit unavailable: %v", cockpitErr)
	} else {
		cockpitURL = cockpit.URL
		defer cockpit.Close(context.Background())
	}

	ui.Println()
	ui.PrintSuccess("Dev loop ready")
	printDevBrowserLinks(cockpitURL, viewerURL)
	printAgentSkillPointer(cmd.ErrOrStderr(), cmd, skillPointerDevReady)
	ui.PrintInfo("Installed build: %s", formatBuildVersionLabel(selectedVersion))
	if identifier := formatInstalledAppIdentifier(devicePlatform, bundleID); identifier != "" {
		ui.PrintInfo("Installed app: %s", identifier)
	}
	ui.Println()
	printNewTerminalHints(ctxName, session.Index)
	ui.Println()

	sigusr1 := make(chan os.Signal, 1)
	if sigutil.RebuildSignal != nil {
		signal.Notify(sigusr1, sigutil.RebuildSignal)
	}
	defer signal.Stop(sigusr1)

	if openBrowser {
		_ = ui.OpenBrowser(devBrowserOpenTarget(cockpitURL, viewerURL))
	}

	transport := devpush.NewTransport(client, deviceMgr)
	manifestPath := devCtxManifestPath(cwd, ctxName)
	cachedManifest, cachedManifestErr := build.LoadManifest(manifestPath.trustedRoot, manifestPath.relativePath)
	if branchChanged {
		cachedManifest = nil
	}
	if cachedManifestErr != nil {
		ui.PrintDim("  Could not load cached manifest: %v", cachedManifestErr)
	}
	if cachedManifest == nil && (!branchChanged || needsBuild) {
		outputPath := ""
		if invocation.Recipe.OutputPath != nil {
			outputPath = strings.TrimSpace(*invocation.Recipe.OutputPath)
		}
		if artPath, artErr := build.ResolveArtifactPath(cwd, outputPath); artErr == nil {
			if m, mErr := build.BuildManifest(artPath); mErr == nil {
				cachedManifest = m
				_ = build.SaveManifest(m, manifestPath.trustedRoot, manifestPath.relativePath)
			}
		}
	}
	// When the initial build came from DerivedData and the configured output
	// path didn't produce a manifest, seed it from the DerivedData .app so
	// the first [r] rebuild can use delta pushes.
	if cachedManifest == nil && localSimBuildPath != "" {
		if m, mErr := build.BuildManifest(localSimBuildPath); mErr == nil {
			cachedManifest = m
			_ = build.SaveManifest(m, manifestPath.trustedRoot, manifestPath.relativePath)
			ui.PrintDebug("seeded delta manifest from DerivedData build")
		}
	}

	var bgUploadCancel context.CancelFunc
	defer func() {
		if bgUploadCancel != nil {
			bgUploadCancel()
		}
	}()

	// Interactive event loop: poll session liveness + [r]/SIGUSR1 rebuild + [q]/Ctrl+C quit.
	stdinKeys, restoreTerminal, keybindsEnabled := readStdinKeys(ctx, stopper.RequestStop)
	defer restoreTerminal()
	ticker := time.NewTicker(defaultDevSessionPollInterval)
	defer ticker.Stop()

	// Start file watcher for Flutter projects so Dart file saves auto-trigger rebuilds.
	isFlutter := invocation.Recipe.Framework == "flutter"
	var fileWatchCh <-chan hotreload.FileChangeEvent
	if isFlutter && !noBuild {
		fw, fwErr := hotreload.NewFileWatcher(cwd, hotreload.FlutterWatchConfig())
		if fwErr == nil {
			if startErr := fw.Start(ctx); startErr == nil {
				defer fw.Stop()
				fileWatchCh = fw.Changes()
				ui.PrintDim("  Watching .dart files — saves auto-trigger rebuild")
			} else {
				ui.PrintDebug("file watcher start failed: %v", startErr)
			}
		} else {
			ui.PrintDebug("file watcher init failed: %v", fwErr)
		}
	}

	if noBuild {
		ui.PrintDim("Rebuild disabled (--no-build). Press [q] or Ctrl+C to quit.")
	} else {
		printRebuildLoopControls(keybindsEnabled, false)
	}
	ui.Println()

	rebuildCount := 0
	var lastRebuildStart time.Time
	for {
		var doRebuild bool
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			checkCtx, checkCancel := context.WithTimeout(ctx, 5*time.Second)
			alive, reason := deviceMgr.CheckSessionAlive(checkCtx, session)
			checkCancel()
			if !alive {
				ui.PrintWarning("Device session ended (%s).", reason)
				cancel()
				return nil
			}
			if devHosted.rebuildRequested() {
				ui.PrintInfo("Rebuild requested by a hosted Revyl tool")
				doRebuild = true
			}
		case <-sigusr1:
			doRebuild = true
		case <-cockpitRebuilds:
			doRebuild = true
		case event := <-fileWatchCh:
			label := formatChangedFiles(event.Files)
			ui.PrintInfo("File changed: %s — rebuilding...", label)
			doRebuild = true
		case key := <-stdinKeys:
			switch key {
			case 'r':
				doRebuild = true
			case 'q':
				stopper.RequestStop()
				return nil
			}
		}

		if !doRebuild {
			continue
		}
		if noBuild {
			ui.PrintWarning("Rebuild disabled (--no-build).")
			continue
		}

		clean := consumeDevCleanRebuildRequest(devCtxCleanRebuildPath(cwd, ctxName), startNonce)
		if !clean && !lastRebuildStart.IsZero() && time.Since(lastRebuildStart) < rebuildCooldown {
			if drainStdinKeys(stdinKeys) {
				stopper.RequestStop()
				return nil
			}
			continue
		}
		lastRebuildStart = time.Now()

		rebuildCount++
		writeDevStatusRebuildStarted(statusPath, session, viewerURL, "", "", "", devicePlatform, rebuildCount, cachedManifest != nil, platformKey)
		result := devBuildAndDeltaPush(ctx, cancel, invocation, devicePlatform,
			bundleID, session, deviceMgr, client, transport, cachedManifest, manifestPath, cwd, "", "",
			func(entry devRebuildLogEntry) {
				appendDevStatusRebuildLog(statusPath, entry, 16)
			}, clean)

		if drainStdinKeys(stdinKeys) {
			stopper.RequestStop()
			return nil
		}
		if stopper.IsUserCanceled(result.buildErr) || stopper.IsUserCanceled(result.pushErr) {
			return nil
		}

		writeDevStatus(statusPath, session, viewerURL, "", "", "", devicePlatform, rebuildCount, cachedManifest != nil, result)

		if result.buildErr != nil {
			ui.PrintWarning("Rebuild failed: %v", result.buildErr)
			printRebuildLoopControls(keybindsEnabled, true)
			continue
		}
		if result.pushErr != nil {
			ui.PrintWarning("Push failed: %v", result.pushErr)
			printRebuildLoopControls(keybindsEnabled, true)
			continue
		}

		if result.skipped {
			ui.PrintInfo("No changes detected — skipping push")
			printRebuildLoopControls(keybindsEnabled, false)
			continue
		}

		cachedManifest = result.manifest
		if result.newBundleID != "" {
			bundleID = result.newBundleID
		}

		elapsed := formatProgressDuration(result.elapsed)
		timingSummary := formatRebuildTimingSummary(result)
		if result.dataPreserved {
			ui.PrintSuccess("Rebuilt (%s) - %s", elapsed, timingSummary)
			ui.PrintDim("  App data preserved")
		} else {
			ui.PrintSuccess("Rebuilt + reinstalled (%s) - %s", elapsed, timingSummary)
			if devicePlatform == "ios" {
				ui.PrintDim("  Note: iOS reinstalls clear app data")
			}
		}

		if result.usedDelta {
			ui.PrintDim("  ↻ Background: build uploaded to cloud")
			if bgUploadCancel != nil {
				bgUploadCancel()
			}
			bgCtx, bgCancel := context.WithCancel(context.Background())
			bgUploadCancel = bgCancel
			go backgroundUploadBuild(bgCtx, client, invocation, statusPath)
		}

		ui.Println()
		printRebuildLoopControls(keybindsEnabled, false)
	}
}

// readStdinKeys reads single keypresses from stdin in a goroutine and sends
// them to the returned channel. When stdin is a TTY, raw mode is enabled so
// keypresses are received immediately without waiting for Enter. The caller
// must defer the returned restore function to reset the terminal on exit.
// Ctrl+C is delivered as byte 0x03 in raw mode, so it calls onInterrupt
// directly instead of relying on SIGINT delivery.
//
// When stdin is not a TTY (piped, /dev/null, CI), the goroutine is never
// started and keybinds are silently disabled.
//
// Non-interrupt keys stop when ctx is cancelled or stdin reaches EOF. Ctrl+C
// remains handled directly so a second raw-mode Ctrl+C can force-exit even
// while cleanup or a rebuild is still blocking.
func readStdinKeys(ctx context.Context, onInterrupt func()) (keys <-chan byte, restore func(), enabled bool) {
	ch := make(chan byte, 1)
	noop := func() {}

	if !ui.IsInputTTY() {
		return ch, noop, false
	}

	oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return ch, noop, false
	}
	ui.SetRawMode(true)
	restoreFn := func() {
		ui.SetRawMode(false)
		_ = term.Restore(int(os.Stdin.Fd()), oldState)
	}

	go func() {
		buf := make([]byte, 1)
		for {
			n, readErr := os.Stdin.Read(buf)
			if readErr != nil || n == 0 {
				return
			}
			if isDevLoopInterruptKey(buf[0]) {
				if onInterrupt != nil {
					onInterrupt()
				}
				continue
			}
			select {
			case ch <- buf[0]:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, restoreFn, true
}

// rebuildCooldown is the minimum interval between consecutive rebuild triggers
// to prevent accidental key-repeat from cascading into back-to-back rebuilds.
const rebuildCooldown = 1 * time.Second

const (
	devLoopCtrlCKey      byte = 0x03
	devLoopForceExitCode      = 130
)

type devLoopStopper struct {
	cancel       context.CancelFunc
	cwd          string
	ctxName      string
	interrupted  *int32
	forceCleanup func(cwd, ctxName string)
	exitFunc     func(code int)
}

func newDevLoopStopper(cwd, ctxName string, cancel context.CancelFunc, interrupted *int32) *devLoopStopper {
	return &devLoopStopper{
		cancel:       cancel,
		cwd:          cwd,
		ctxName:      ctxName,
		interrupted:  interrupted,
		forceCleanup: forceCleanupDevContext,
		exitFunc:     os.Exit,
	}
}

func (s *devLoopStopper) RequestStop() {
	if s == nil {
		return
	}
	count := int32(1)
	if s.interrupted != nil {
		count = atomic.AddInt32(s.interrupted, 1)
	}
	if count == 1 {
		ui.Println()
		ui.PrintInfo("Stopping dev session...")
		if s.cancel != nil {
			s.cancel()
		}
		return
	}

	ui.Println()
	ui.PrintWarning("Force exiting — device session may not be released immediately")
	if s.forceCleanup != nil {
		s.forceCleanup(s.cwd, s.ctxName)
	}
	if s.exitFunc != nil {
		s.exitFunc(devLoopForceExitCode)
	}
}

func (s *devLoopStopper) IsUserCanceled(err error) bool {
	if s == nil || s.interrupted == nil || atomic.LoadInt32(s.interrupted) == 0 {
		return false
	}
	return isContextCanceledError(err)
}

func startDevLoopSignalHandler(sigChan <-chan os.Signal, stopper *devLoopStopper) func() {
	stop := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-sigChan:
				stopper.RequestStop()
			}
		}
	}()
	return func() {
		stopOnce.Do(func() {
			close(stop)
		})
	}
}

func isDevLoopInterruptKey(key byte) bool {
	return key == devLoopCtrlCKey
}

func isDevLoopStopKey(key byte) bool {
	return key == 'q' || isDevLoopInterruptKey(key)
}

// drainStdinKeys discards buffered keypresses from the channel so that
// keys accumulated during a long-running rebuild don't trigger follow-up
// rebuilds immediately. Returns true if a quit keypress was found among the
// drained keys, so the caller can honour it.
func drainStdinKeys(ch <-chan byte) bool {
	sawQuit := false
	for {
		select {
		case key := <-ch:
			if isDevLoopStopKey(key) {
				sawQuit = true
			}
		default:
			return sawQuit
		}
	}
}

// monitorSessionDuringRebuild polls session liveness in the background while
// a blocking rebuild is in progress. If the session dies (idle timeout,
// cancellation, or worker failure), it cancels the parent context so the
// rebuild handler can detect the dead session promptly instead of waiting
// for the build to complete.
//
// The caller must cancel rebuildCtx when the rebuild finishes to stop polling.
func monitorSessionDuringRebuild(
	rebuildCtx context.Context,
	deviceMgr *devicesession.DeviceSessionManager,
	session *devicesession.DeviceSession,
	cancelParent context.CancelFunc,
) {
	t := time.NewTicker(defaultDevSessionPollInterval)
	defer t.Stop()
	for {
		select {
		case <-rebuildCtx.Done():
			return
		case <-t.C:
			checkCtx, checkCancel := context.WithTimeout(rebuildCtx, 5*time.Second)
			alive, reason := deviceMgr.CheckSessionAlive(checkCtx, session)
			checkCancel()
			if !alive {
				ui.Println()
				ui.PrintWarning("Device session ended during rebuild (%s)", reason)
				cancelParent()
				return
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Delta push rebuild + status infrastructure
// ---------------------------------------------------------------------------

const maxDeltaSizeBytes = 20 * 1024 * 1024 // 20 MB

// devRebuildResult collects the outcome of a single rebuild iteration.
type devRebuildResult struct {
	buildErr        error
	pushErr         error
	buildMode       string
	buildOutput     string
	buildErrors     []build.BuildError
	logs            []devRebuildLogEntry
	elapsed         time.Duration
	buildDuration   time.Duration
	pushDuration    time.Duration
	manifest        *build.AppManifest
	newBundleID     string
	usedDelta       bool
	dataPreserved   bool
	skipped         bool
	filesChanged    int
	remoteJobID     string
	remoteVersionID string
	remoteVersion   string
}

type devRebuildLogSink func(devRebuildLogEntry)

func newDevRebuildLog(kind, message string) devRebuildLogEntry {
	return devRebuildLogEntry{
		At:      time.Now().UTC().Format(time.RFC3339Nano),
		Kind:    strings.TrimSpace(kind),
		Message: sanitizeDevRebuildLogMessage(message),
	}
}

func sanitizeDevRebuildLogMessage(message string) string {
	message = strings.TrimSpace(message)
	if message == "" {
		return ""
	}

	var b strings.Builder
	for i := 0; i < len(message); i++ {
		c := message[i]
		if c == 0x1b {
			b.WriteByte(' ')
			if i+1 < len(message) && message[i+1] == '[' {
				i += 2
				for i < len(message) && (message[i] < 0x40 || message[i] > 0x7e) {
					i++
				}
			} else if i+1 < len(message) && message[i+1] == ']' {
				i += 2
				for i < len(message) {
					if message[i] == 0x07 {
						break
					}
					if message[i] == 0x1b && i+1 < len(message) && message[i+1] == '\\' {
						i++
						break
					}
					i++
				}
			}
			continue
		}
		if c < 0x20 || c == 0x7f {
			if c == '\n' || c == '\r' || c == '\t' {
				b.WriteByte(' ')
			}
			continue
		}
		b.WriteByte(c)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func appendDevRebuildLog(result *devRebuildResult, kind, format string, args ...interface{}) devRebuildLogEntry {
	if result == nil {
		return devRebuildLogEntry{}
	}
	message := sanitizeDevRebuildLogMessage(fmt.Sprintf(format, args...))
	if message == "" {
		return devRebuildLogEntry{}
	}
	entry := newDevRebuildLog(kind, message)
	result.logs = append(result.logs, entry)
	return entry
}

func appendAndPublishDevRebuildLog(result *devRebuildResult, publish devRebuildLogSink, kind, format string, args ...interface{}) {
	entry := appendDevRebuildLog(result, kind, format, args...)
	if publish != nil && strings.TrimSpace(entry.Message) != "" {
		publish(entry)
	}
}

// formatProgressDuration formats a duration for user-facing rebuild status messages.
// Sub-second durations are rounded to 100ms; longer durations are rounded to 1s.
//
// Parameters:
//   - d: The duration to format.
//
// Returns:
//   - string: Human-readable duration string (e.g. "8s", "200ms").
func formatProgressDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d < time.Second {
		return d.Round(100 * time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

// formatBuildAge returns a human-readable age string like "2h30m" or "3d".
//
// Parameters:
//   - d: Duration since the build was last modified
//
// formatChangedFiles returns a short human-readable summary of changed files
// for display in the rebuild trigger message.
//
// Parameters:
//   - files: List of relative file paths that changed
//
// Returns:
//   - string: Summary like "lib/main.dart" or "3 files"
func formatChangedFiles(files []string) string {
	if len(files) == 0 {
		return "unknown"
	}
	if len(files) == 1 {
		return files[0]
	}
	if len(files) <= 3 {
		return strings.Join(files, ", ")
	}
	return fmt.Sprintf("%s + %d more", files[0], len(files)-1)
}

// formatBuildAge formats a time.Duration into a human-readable age string.
//
// Returns:
//   - string: Human-readable age
func formatBuildAge(d time.Duration) string {
	if d < time.Hour {
		return d.Round(time.Minute).String()
	}
	hours := int(d.Hours())
	if hours < 24 {
		minutes := int(d.Minutes()) % 60
		if minutes > 0 {
			return fmt.Sprintf("%dh%dm", hours, minutes)
		}
		return fmt.Sprintf("%dh", hours)
	}
	days := hours / 24
	remainingHours := hours % 24
	if remainingHours > 0 {
		return fmt.Sprintf("%dd%dh", days, remainingHours)
	}
	return fmt.Sprintf("%dd", days)
}

// formatRebuildTimingSummary returns a concise phase breakdown for a completed rebuild
// (e.g. "build: 8s, device update: 4s").
//
// Parameters:
//   - result: The rebuild result containing phase durations.
//
// Returns:
//   - string: Comma-separated phase timing summary.
func formatRebuildTimingSummary(result devRebuildResult) string {
	parts := []string{fmt.Sprintf("build: %s", formatProgressDuration(result.buildDuration))}
	if result.pushDuration > 0 {
		parts = append(parts, fmt.Sprintf("device update: %s", formatProgressDuration(result.pushDuration)))
	}
	return strings.Join(parts, ", ")
}

func runDevRecipeWithHooks(ctx context.Context, invocation projectDevInvocation, hooks *BuildProgressHooks) BuildProgressResult {
	result := BuildProgressResult{}
	started := time.Now()
	if err := validateLocalSecretEnvironment(invocation.Recipe.SecretRefs); err != nil {
		result.Err = err
		result.Duration = time.Since(started)
		return result
	}
	recipeCtx := ctx
	cancel := func() {}
	if invocation.Recipe.TimeoutSeconds != nil {
		recipeCtx, cancel = context.WithTimeout(ctx, time.Duration(*invocation.Recipe.TimeoutSeconds)*time.Second)
	}
	defer cancel()

	runner := build.NewRunner(invocation.ProjectRoot)
	runner.FilterOutput = !ui.IsDebugMode()
	runCommands := func(stage string, commands []string) error {
		for index, command := range commands {
			ui.PrintDim("[%s/%s] %s command %d/%d", invocation.Profile, invocation.Platform, stage, index+1, len(commands))
			var outputMu sync.Mutex
			var hookMu sync.Mutex
			recentLines := make([]string, 0, 5)
			quietDone := make(chan struct{})
			quietStopped := make(chan struct{})
			if hooks != nil && hooks.OnQuietPeriod != nil && devRecipeQuietPeriodInterval > 0 {
				go func() {
					defer close(quietStopped)
					ticker := time.NewTicker(devRecipeQuietPeriodInterval)
					defer ticker.Stop()
					for {
						select {
						case <-quietDone:
							return
						case <-recipeCtx.Done():
							return
						case <-ticker.C:
							outputMu.Lock()
							lineCount := result.LineCount
							snapshot := append([]string(nil), recentLines...)
							outputMu.Unlock()
							hookMu.Lock()
							hooks.OnQuietPeriod(lineCount, time.Since(started), snapshot)
							hookMu.Unlock()
						}
					}
				}()
			} else {
				close(quietStopped)
			}
			err := runner.RunContext(recipeCtx, command, build.RunOptions{Environment: invocation.Recipe.Env}, func(line string) {
				outputMu.Lock()
				result.Output += line + "\n"
				result.LineCount++
				recentLines = appendBuildLine(recentLines, line, 5)
				outputMu.Unlock()
				if hooks != nil && hooks.OnLine != nil {
					hookMu.Lock()
					hooks.OnLine(line)
					hookMu.Unlock()
				}
				ui.PrintDim("  %s", line)
			})
			close(quietDone)
			<-quietStopped
			if err != nil {
				if errors.Is(recipeCtx.Err(), context.DeadlineExceeded) {
					return fmt.Errorf("development recipe timed out: %w", context.DeadlineExceeded)
				}
				return fmt.Errorf("%s command %d failed: %w", stage, index+1, err)
			}
		}
		return nil
	}
	setupCommands, setupErr := config.CommandStrings(invocation.Recipe.SetupCommands)
	buildCommands, buildErr := config.CommandStrings(invocation.Recipe.BuildCommands)
	if setupErr != nil {
		result.Err = setupErr
	} else if buildErr != nil {
		result.Err = buildErr
	} else if err := runCommands("setup", setupCommands); err != nil {
		result.Err = err
	} else {
		result.Err = runCommands("build", buildCommands)
	}
	result.Duration = time.Since(started)
	return result
}

// devBuildAndDeltaPush runs the build, diffs the manifest, and either pushes
// a delta or falls back to the full S3 upload path. Returns a structured result
// so the caller can update UI and status files.
func devBuildAndDeltaPush(
	ctx context.Context,
	cancelParent context.CancelFunc,
	invocation projectDevInvocation,
	devicePlatform, bundleID string,
	session *devicesession.DeviceSession,
	deviceMgr *devicesession.DeviceSessionManager,
	client *api.Client,
	transport devpush.WorkerTransport,
	cachedManifest *build.AppManifest,
	manifestPath privateRuntimePath, cwd string,
	packagerHost string,
	packagerScheme string,
	publishLog devRebuildLogSink,
	clean bool,
) devRebuildResult {
	result := devRebuildResult{}
	rebuildStart := time.Now()
	platformKey := invocation.Platform

	ui.Println()
	ui.PrintInfo("Rebuilding %s...", platformKey)
	appendAndPublishDevRebuildLog(&result, publishLog, "info", "Rebuild started for %s", platformKey)

	rebuildCtx, rebuildCancel := context.WithCancel(ctx)
	go monitorSessionDuringRebuild(rebuildCtx, deviceMgr, session, cancelParent)

	if invocation.Recipe.OutputPath == nil || strings.TrimSpace(*invocation.Recipe.OutputPath) == "" {
		rebuildCancel()
		result.buildErr = fmt.Errorf("output_path is required to execute local development recipe %s/%s", invocation.Profile, invocation.Platform)
		appendAndPublishDevRebuildLog(&result, publishLog, "error", "%v", result.buildErr)
		result.elapsed = time.Since(rebuildStart)
		return result
	}

	appendAndPublishDevRebuildLog(&result, publishLog, "info", "Executing immutable recipe for %s/%s", invocation.Profile, invocation.Platform)
	progress := runDevRecipeWithHooks(ctx, invocation, &BuildProgressHooks{
		OnLine: func(line string) {
			appendAndPublishDevRebuildLog(&result, publishLog, "info", "Build: %s", line)
		},
		OnQuietPeriod: func(_ int, elapsed time.Duration, _ []string) {
			appendAndPublishDevRebuildLog(&result, publishLog, "info", "Build still running (%s elapsed)", formatBuildProgressDuration(elapsed))
		},
	})

	result.buildDuration = progress.Duration
	result.buildOutput = progress.Output
	buildErr := progress.Err
	buildLineCount := progress.LineCount

	if buildErr != nil {
		ui.PrintDim("  Build failed after %s", formatProgressDuration(result.buildDuration))
		appendAndPublishDevRebuildLog(&result, publishLog, "error", "Build failed after %s: %v", formatProgressDuration(result.buildDuration), buildErr)
	} else if buildLineCount > 0 {
		ui.PrintDim("  Build completed in %s (%d updates)", formatProgressDuration(result.buildDuration), buildLineCount)
		appendAndPublishDevRebuildLog(&result, publishLog, "success", "Build completed in %s (%d updates)", formatProgressDuration(result.buildDuration), buildLineCount)
	} else {
		ui.PrintDim("  Build completed in %s", formatProgressDuration(result.buildDuration))
		appendAndPublishDevRebuildLog(&result, publishLog, "success", "Build completed in %s", formatProgressDuration(result.buildDuration))
	}

	rebuildCancel()

	if buildErr != nil {
		result.buildErr = buildErr
		result.buildErrors = build.ParseXcodeBuildErrors(result.buildOutput)
		if len(result.buildErrors) == 0 {
			result.buildErrors = build.ParseGradleBuildErrors(result.buildOutput)
		}
		result.elapsed = time.Since(rebuildStart)
		return result
	}

	if ctx.Err() != nil {
		result.buildErr = ctx.Err()
		appendAndPublishDevRebuildLog(&result, publishLog, "error", "Rebuild canceled: %v", result.buildErr)
		result.elapsed = time.Since(rebuildStart)
		return result
	}

	artifactPath, artErr := build.ResolveArtifactPath(cwd, strings.TrimSpace(*invocation.Recipe.OutputPath))
	if artErr != nil {
		result.buildErr = fmt.Errorf("artifact not found after build: %w", artErr)
		appendAndPublishDevRebuildLog(&result, publishLog, "error", "%v", result.buildErr)
		result.elapsed = time.Since(rebuildStart)
		return result
	}
	ui.PrintDebug("artifact: %s", artifactPath)

	newManifest, manErr := build.BuildManifest(artifactPath)
	if manErr != nil {
		result.buildErr = fmt.Errorf("failed to build manifest: %w", manErr)
		appendAndPublishDevRebuildLog(&result, publishLog, "error", "%v", result.buildErr)
		result.elapsed = time.Since(rebuildStart)
		return result
	}
	ui.PrintDebug("manifest: %d files, hash=%s", len(newManifest.Files), newManifest.Hash[:12])
	if cachedManifest != nil {
		ui.PrintDebug("cached:   %d files, hash=%s", len(cachedManifest.Files), cachedManifest.Hash[:12])
	} else {
		ui.PrintDebug("cached:   nil (first build)")
	}

	diff := build.DiffManifest(cachedManifest, newManifest)
	ui.PrintDebug("diff: %d changed, %d deleted", len(diff.Changed), len(diff.Deleted))
	for _, f := range diff.Changed {
		ui.PrintDebug("  changed: %s", f)
	}

	if !clean && len(diff.Changed) == 0 && len(diff.Deleted) == 0 && cachedManifest != nil {
		result.skipped = true
		result.manifest = newManifest
		result.elapsed = time.Since(rebuildStart)
		appendAndPublishDevRebuildLog(&result, publishLog, "info", "No native file changes detected; skipping device push")
		_ = build.SaveManifest(newManifest, manifestPath.trustedRoot, manifestPath.relativePath)
		return result
	}

	deltaSize := build.DeltaSize(artifactPath, diff.Changed)

	// Single-file artifacts (e.g. Android APKs) can't benefit from delta
	// pushes -- the "delta" would be the entire file. Skip to full upload.
	isSingleFileArtifact := len(newManifest.Files) <= 1

	if !clean && cachedManifest != nil && deltaSize < maxDeltaSizeBytes && !isSingleFileArtifact {
		changedCount := len(diff.Changed) + len(diff.Deleted)
		ui.PrintInfo("Pushing changes to device...")
		ui.PrintDim("  %d files changed (%.1f MB)", changedCount, float64(deltaSize)/(1024*1024))
		appendAndPublishDevRebuildLog(&result, publishLog, "info", "%d files changed (%.1f MB delta)", changedCount, float64(deltaSize)/(1024*1024))

		deltaZip, zipErr := build.CreateDeltaZip(artifactPath, diff.Changed)
		if zipErr != nil {
			result.pushErr = fmt.Errorf("failed to create delta zip: %w", zipErr)
			appendAndPublishDevRebuildLog(&result, publishLog, "error", "%v", result.pushErr)
			result.elapsed = time.Since(rebuildStart)
			return result
		}

		pushStart := time.Now()
		ui.StartSpinner("Uploading delta to device...")
		appendAndPublishDevRebuildLog(&result, publishLog, "info", "Uploading delta to device")
		ref, pushErr := transport.PushArtifact(ctx, session, deltaZip)
		ui.StopSpinner()
		if pushErr != nil {
			result.pushErr = fmt.Errorf("failed to push delta: %w", pushErr)
			appendAndPublishDevRebuildLog(&result, publishLog, "error", "%v", result.pushErr)
			result.elapsed = time.Since(rebuildStart)
			return result
		}

		ui.StartSpinner("Installing delta on device...")
		appendAndPublishDevRebuildLog(&result, publishLog, "info", "Installing delta on device")
		installResult, installErr := transport.SendInstall(ctx, session, ref, devpush.InstallOpts{
			Mode:         "delta",
			BundleID:     bundleID,
			Platform:     devicePlatform,
			DeletedFiles: diff.Deleted,
		})
		ui.StopSpinner()
		result.pushDuration = time.Since(pushStart)

		if installErr != nil {
			// Delta failed (e.g. worker cache empty) — fall through to full
			// upload path instead of surfacing the error to the user.
			ui.PrintDim("  Delta push failed (%v), falling back to full install...", installErr)
			appendAndPublishDevRebuildLog(&result, publishLog, "warning", "Delta install failed; falling back to full install: %v", installErr)
		} else {
			result.usedDelta = true
			result.dataPreserved = installResult.DataPreserved
			result.newBundleID = installResult.BundleID
			result.filesChanged = len(diff.Changed) + len(diff.Deleted)
			result.manifest = newManifest
			if strings.EqualFold(strings.TrimSpace(devicePlatform), "ios") {
				ui.StartSpinner("Launching app...")
				appendAndPublishDevRebuildLog(&result, publishLog, "info", "Launching app after delta install")
				launchErr := launchIOSAppAfterDeltaInstall(
					ctx,
					deviceMgr,
					session,
					devicePlatform,
					installResult.BundleID,
					bundleID,
					packagerHost,
					packagerScheme,
				)
				ui.StopSpinner()
				if launchErr != nil {
					result.pushErr = fmt.Errorf(
						"delta installed but app launch failed: %w",
						launchErr,
					)
					result.elapsed = time.Since(rebuildStart)
					appendAndPublishDevRebuildLog(
						&result,
						publishLog,
						"error",
						"%v",
						result.pushErr,
					)
					return result
				}
			}
			result.elapsed = time.Since(rebuildStart)
			if result.dataPreserved {
				appendAndPublishDevRebuildLog(&result, publishLog, "success", "Delta installed; app data preserved")
			} else {
				appendAndPublishDevRebuildLog(&result, publishLog, "success", "Delta installed")
			}
			_ = build.SaveManifest(newManifest, manifestPath.trustedRoot, manifestPath.relativePath)
			return result
		}
	}

	// Fall back to full S3 upload path — upload the already-built artifact
	// instead of rebuilding from scratch.
	appID := strings.TrimSpace(invocation.AppID)
	ui.PrintInfo("Uploading full artifact to cloud...")
	pushStart := time.Now()
	appendAndPublishDevRebuildLog(&result, publishLog, "info", "Uploading full artifact to cloud")
	metadata := build.CollectMetadata(invocation.ProjectRoot, config.CommandSummary(invocation.Recipe.BuildCommands), invocation.Platform, result.buildDuration)
	if expoMetadata, metadataErr := deriveExpoBuildMetadata(ctx, invocation.ProjectRoot, invocation.Recipe.Framework, invocation.Recipe.Env); metadataErr != nil {
		result.pushErr = fmt.Errorf("resolve build artifact metadata: %w", metadataErr)
		result.elapsed = time.Since(rebuildStart)
		return result
	} else if expoMetadata != nil {
		if metadataErr := expoMetadata.attachTo(metadata); metadataErr != nil {
			result.pushErr = fmt.Errorf("attach build artifact metadata: %w", metadataErr)
			result.elapsed = time.Since(rebuildStart)
			return result
		}
	}
	ui.StartSpinner("Uploading full artifact to cloud...")
	downloadURL, detectedBID, uploaded, uploadErr := uploadExistingArtifactWithMetadata(ctx, client, artifactPath, appID, cwd, metadata, invocation)
	ui.StopSpinner()
	if uploadErr != nil {
		result.pushErr = fmt.Errorf("full artifact upload failed: %w", uploadErr)
		appendAndPublishDevRebuildLog(&result, publishLog, "error", "%v", result.pushErr)
		result.elapsed = time.Since(rebuildStart)
		return result
	}
	uploadedBuildID := uploaded.VersionID
	if detectedBID != "" && bundleID == "" {
		bundleID = detectedBID
	}

	installReq := devicesession.DeviceInstallRequest{
		AppURL:      downloadURL,
		BuildID:     uploadedBuildID,
		Platform:    devicePlatform,
		InstallMode: devicesession.DeviceInstallModeFast,
	}
	if bundleID != "" {
		installReq.BundleID = bundleID
	}
	ui.StartSpinner("Installing full build on device...")
	appendAndPublishDevRebuildLog(&result, publishLog, "info", "Installing full build on device")
	// Async install (submit + poll) so a large app never exceeds the
	// device-proxy gateway timeout; surface each status change as progress.
	var installResp *devicesession.WorkerActionResponse
	runInstall := func() (string, error) {
		var err error
		installResp, err = deviceMgr.InstallAppForSessionWithProgress(
			ctx, session.Index, installReq,
			func(status string) {
				ui.StopSpinner()
				ui.StartSpinner(fmt.Sprintf("Installing full build on device (%s)...", status))
				appendAndPublishDevRebuildLog(&result, publishLog, "info", "Install status: %s", status)
			},
		)
		if err != nil {
			return "", err
		}
		if !installResp.Success {
			msg := installResp.Error
			if msg == "" {
				msg = "install action failed"
			}
			return "", errors.New(msg)
		}
		return installResp.BundleID, nil
	}
	var installErr error
	if clean {
		var outcome *devicesession.CleanInstallOutcome
		outcome, installErr = deviceMgr.CleanInstallOnSession(ctx, session, bundleID, runInstall)
		if installErr == nil {
			appendAndPublishDevRebuildLog(&result, publishLog, "info", "Clean install: app data reset (%s)", outcome.Method)
		}
	} else {
		_, installErr = runInstall()
	}
	ui.StopSpinner()
	if installErr != nil {
		result.pushErr = fmt.Errorf("reinstall failed: %w", installErr)
		appendAndPublishDevRebuildLog(&result, publishLog, "error", "%v", result.pushErr)
		result.elapsed = time.Since(rebuildStart)
		return result
	}
	result.pushDuration = time.Since(pushStart)
	if installResp.BundleID != "" {
		result.newBundleID = installResp.BundleID
	}
	launchID := bundleID
	if result.newBundleID != "" {
		launchID = result.newBundleID
	}
	ui.StartSpinner("Launching app...")
	appendAndPublishDevRebuildLog(&result, publishLog, "info", "Launching app")
	launchErr := tryLaunchInstalledApp(ctx, deviceMgr, session, devicePlatform, launchID, packagerHost, packagerScheme)
	ui.StopSpinner()
	if launchErr != nil {
		result.pushErr = launchErr
		appendAndPublishDevRebuildLog(&result, publishLog, "error", "%v", result.pushErr)
		result.elapsed = time.Since(rebuildStart)
		return result
	}

	result.manifest = newManifest
	result.filesChanged = len(diff.Changed) + len(diff.Deleted)
	result.elapsed = time.Since(rebuildStart)
	appendAndPublishDevRebuildLog(&result, publishLog, "success", "Full build installed; app data may have been reset")
	_ = build.SaveManifest(newManifest, manifestPath.trustedRoot, manifestPath.relativePath)
	return result
}

// backgroundUploadBuild uploads the already-built artifact to S3 in a
// background goroutine so the build version is tracked without blocking the
// dev loop. It does NOT rebuild — only zips and uploads the existing artifact.
// Updates the dev status file on completion or failure.
//
// Parameters:
//   - ctx: cancellation context (cancelled when the next rebuild starts)
//   - client: API client for UploadBuild
//   - cfg: project config for platform output path and app ID
//   - platformKey: build platform key (e.g. "ios")
//   - cwd: working directory for artifact resolution
//   - statusPath: path to .dev-status.json for updating background_upload_status
func backgroundUploadBuild(ctx context.Context, client *api.Client, invocation projectDevInvocation, statusPath privateRuntimePath) {
	if invocation.Recipe.OutputPath == nil || strings.TrimSpace(*invocation.Recipe.OutputPath) == "" {
		ui.PrintDim("  ✗ Background upload skipped: output_path is not configured")
		return
	}

	artifactPath, err := build.ResolveArtifactPath(invocation.ProjectRoot, strings.TrimSpace(*invocation.Recipe.OutputPath))
	if err != nil {
		ui.PrintDim("  ✗ Background upload skipped: artifact not found")
		return
	}

	if ctx.Err() != nil {
		return
	}

	uploadPath := artifactPath
	var tmpZip string
	if build.IsAppBundle(artifactPath) {
		zipped, zipErr := build.ZipAppBundle(artifactPath)
		if zipErr != nil {
			ui.PrintDim("  ✗ Background upload failed: %v", zipErr)
			return
		}
		tmpZip = zipped
		uploadPath = zipped
	}
	if tmpZip != "" {
		defer os.Remove(tmpZip)
	}

	if ctx.Err() != nil {
		return
	}

	appID := strings.TrimSpace(invocation.AppID)
	if appID == "" {
		ui.PrintDim("  ✗ Background upload skipped: no app_id configured")
		return
	}

	versionStr := build.GenerateVersionStringForWorkDir(invocation.ProjectRoot)
	metadata := build.CollectMetadata(invocation.ProjectRoot, config.CommandSummary(invocation.Recipe.BuildCommands), invocation.Platform, 0)
	if expoMetadata, metadataErr := deriveExpoBuildMetadata(ctx, invocation.ProjectRoot, invocation.Recipe.Framework, invocation.Recipe.Env); metadataErr != nil {
		ui.PrintDim("  ✗ Background upload failed: %v", metadataErr)
		updateBgUploadStatus(statusPath, "failed")
		return
	} else if expoMetadata != nil {
		if metadataErr := expoMetadata.attachTo(metadata); metadataErr != nil {
			ui.PrintDim("  ✗ Background upload failed: %v", metadataErr)
			updateBgUploadStatus(statusPath, "failed")
			return
		}
	}
	request := &api.UploadBuildRequest{AppID: appID, Version: versionStr, FilePath: uploadPath, Metadata: metadata}
	request.BranchID, request.BranchName, request.GitBranchName = invocation.uploadDestination()
	_, uploadErr := client.UploadBuild(ctx, request)
	if uploadErr != nil {
		if ctx.Err() != nil {
			return
		}
		ui.PrintDim("  ✗ Background upload failed: %v", uploadErr)
		updateBgUploadStatus(statusPath, "failed")
		return
	}
	ui.PrintDim("  ✓ Background: build uploaded to cloud")
	updateBgUploadStatus(statusPath, "completed")
}

// updateBgUploadStatus patches the background_upload_status field in the
// dev status file without rewriting other fields.
func updateBgUploadStatus(statusPath privateRuntimePath, status string) {
	data, err := readDevStatusFile(statusPath)
	if err != nil {
		return
	}
	var ds devStatus
	if err := json.Unmarshal(data, &ds); err != nil || ds.LastRebuild == nil {
		return
	}
	ds.LastRebuild.BackgroundUpload = status
	out, err := json.MarshalIndent(ds, "", "  ")
	if err != nil {
		return
	}
	if err := writeDevStatusFile(statusPath, out); err != nil {
		ui.PrintDim("  Failed to update background upload status: %v", err)
	}
}

// uploadExistingArtifact uploads an already-built artifact to S3 without
// rebuilding. Returns the download URL for the uploaded build, or an error.
//
// Parameters:
//   - ctx: cancellation context
//   - client: API client for UploadBuild
//   - artifactPath: resolved path to the built artifact (.app, .apk, or .tar.gz)
//   - appID: application ID for the upload
//   - cwd: working directory for version string generation
//   - invocation: dev loop whose branch receives the upload
//
// Returns:
//   - downloadURL: presigned URL the worker can fetch from
//   - bundleID: package name from the uploaded build (may be empty)
//   - uploaded: the build the upload created and the branch it landed on
//   - error: upload or resolution failure
func uploadExistingArtifact(ctx context.Context, client *api.Client, artifactPath, appID, cwd string, invocation projectDevInvocation) (downloadURL, bundleID string, uploaded *api.UploadBuildResponse, err error) {
	return uploadExistingArtifactWithMetadata(ctx, client, artifactPath, appID, cwd, nil, invocation)
}

func uploadExistingArtifactWithMetadata(ctx context.Context, client *api.Client, artifactPath, appID, cwd string, metadata map[string]interface{}, invocation projectDevInvocation) (downloadURL, bundleID string, uploaded *api.UploadBuildResponse, err error) {
	uploadPath := artifactPath
	var tmpZip string
	if build.IsTarGz(artifactPath) {
		zipped, extractErr := build.ExtractAppFromTarGz(artifactPath)
		if extractErr != nil {
			return "", "", nil, fmt.Errorf("failed to extract app from archive: %w", extractErr)
		}
		tmpZip = zipped
		uploadPath = zipped
	} else if build.IsAppBundle(artifactPath) {
		zipped, zipErr := build.ZipAppBundle(artifactPath)
		if zipErr != nil {
			return "", "", nil, fmt.Errorf("failed to zip artifact: %w", zipErr)
		}
		tmpZip = zipped
		uploadPath = zipped
	}
	if tmpZip != "" {
		defer os.Remove(tmpZip)
	}

	request := &api.UploadBuildRequest{AppID: appID, Version: build.GenerateVersionStringForWorkDir(cwd), FilePath: uploadPath, Metadata: metadata}
	request.BranchID, request.BranchName, request.GitBranchName = invocation.uploadDestination()
	uploadResp, uploadErr := client.UploadBuild(ctx, request)
	if uploadErr != nil {
		return "", "", nil, fmt.Errorf("upload failed: %w", uploadErr)
	}

	uploadResp.VersionID = strings.TrimSpace(uploadResp.VersionID)
	if uploadResp.VersionID == "" {
		return "", "", nil, fmt.Errorf("upload succeeded but no build version ID was returned for app %s", appID)
	}
	bd, bdErr := client.GetBuildVersionDownloadURL(ctx, uploadResp.VersionID)
	if bdErr != nil {
		return "", "", nil, fmt.Errorf("could not get download URL: %w", bdErr)
	}
	return strings.TrimSpace(bd.DownloadURL), strings.TrimSpace(bd.PackageName), uploadResp, nil
}

// ---------------------------------------------------------------------------
// Status file
// ---------------------------------------------------------------------------

type devStatus struct {
	BranchID            string               `json:"branch_id,omitempty"`
	BranchName          string               `json:"branch_name,omitempty"`
	State               string               `json:"state"`
	PID                 int                  `json:"pid"`
	Profile             string               `json:"profile,omitempty"`
	BuildProfile        string               `json:"build_profile,omitempty"`
	Platform            string               `json:"platform"`
	BuildDefinitionHash string               `json:"build_definition_hash,omitempty"`
	BuildMode           string               `json:"build_mode,omitempty"`
	SessionID           string               `json:"session_id,omitempty"`
	ViewerURL           string               `json:"viewer_url,omitempty"`
	TunnelURL           string               `json:"tunnel_url,omitempty"`
	DeepLinkURL         string               `json:"deep_link_url,omitempty"`
	Transport           string               `json:"transport,omitempty"`
	RelayID             string               `json:"relay_id,omitempty"`
	DeltaCacheWarm      bool                 `json:"delta_cache_warm"`
	RebuildCount        int                  `json:"rebuild_count"`
	LastRebuild         *devRebuildInfo      `json:"last_rebuild,omitempty"`
	RecentRebuilds      []devRebuildInfo     `json:"recent_rebuilds,omitempty"`
	Build               *devloop.BuildStatus `json:"build,omitempty"`
	AuthBypass          *authBypassStatus    `json:"auth_bypass,omitempty"`
	BeforeSession       *beforeSessionStatus `json:"before_session,omitempty"`
	// SessionProfile is the session profile the device session started with.
	SessionProfile string `json:"session_profile,omitempty"`
	// SeededVersion / InstalledSeed describe a prior build installed
	// immediately (revyl dev --remote --seed-latest) so the app is interactive
	// while the fresh remote build is still compiling.
	SeededVersion string           `json:"seeded_version,omitempty"`
	InstalledSeed bool             `json:"installed_seed,omitempty"`
	BillingNotice *api.UsageNotice `json:"billing_notice,omitempty"`
}

type devRebuildLogEntry struct {
	At      string `json:"at"`
	Message string `json:"message"`
	Kind    string `json:"kind,omitempty"`
}

type devRebuildInfo struct {
	StartedAt        string               `json:"started_at,omitempty"`
	CompletedAt      string               `json:"completed_at"`
	Seq              int                  `json:"seq"`
	Status           string               `json:"status"`
	DurationMs       int64                `json:"duration_ms"`
	BuildDurationMs  int64                `json:"build_duration_ms"`
	PushMode         string               `json:"push_mode"`
	PushDurationMs   int64                `json:"push_duration_ms"`
	FilesChanged     int                  `json:"files_changed"`
	DataPreserved    bool                 `json:"data_preserved"`
	BackgroundUpload string               `json:"background_upload_status,omitempty"`
	RemoteJobID      string               `json:"remote_job_id,omitempty"`
	RemoteVersionID  string               `json:"remote_build_version_id,omitempty"`
	RemoteVersion    string               `json:"remote_build_version,omitempty"`
	Error            string               `json:"error,omitempty"`
	BuildErrors      []build.BuildError   `json:"build_errors"`
	Logs             []devRebuildLogEntry `json:"logs,omitempty"`
}

var devStatusWriteMu sync.Mutex

// devBillingNotice is the usage notice from this dev loop's session start. It
// is kept in the status file because a detached loop's own output goes to its
// log, where the agent that started it never reads it.
var devBillingNotice *api.UsageNotice

func writeDevStatusIdle(
	statusPath privateRuntimePath,
	session *devicesession.DeviceSession,
	viewerURL string,
	tunnelURL string,
	deepLinkURL string,
	transport string,
	platform string,
	cacheWarm bool,
) {
	ds := devStatus{
		State:          "idle",
		PID:            os.Getpid(),
		Platform:       strings.TrimSpace(platform),
		ViewerURL:      strings.TrimSpace(viewerURL),
		TunnelURL:      strings.TrimSpace(tunnelURL),
		DeepLinkURL:    strings.TrimSpace(deepLinkURL),
		Transport:      strings.TrimSpace(transport),
		DeltaCacheWarm: cacheWarm,
		RebuildCount:   0,
	}
	if session != nil {
		ds.SessionID = session.SessionID
	}
	writeDevStatusSnapshot(statusPath, ds)
}

func writeDevStatusRebuildStarted(
	statusPath privateRuntimePath,
	session *devicesession.DeviceSession,
	viewerURL string,
	tunnelURL string,
	deepLinkURL string,
	transport string,
	platform string,
	rebuildCount int,
	cacheWarm bool,
	platformKey string,
) {
	platformKey = strings.TrimSpace(platformKey)
	if platformKey == "" {
		platformKey = strings.TrimSpace(platform)
	}
	logs := []devRebuildLogEntry{
		newDevRebuildLog("info", "Rebuild requested"),
	}
	if platformKey != "" {
		logs = append(logs, newDevRebuildLog("info", fmt.Sprintf("Build command starting for %s", platformKey)))
	}
	ds := devStatus{
		State:          "building",
		PID:            os.Getpid(),
		Platform:       strings.TrimSpace(platform),
		ViewerURL:      strings.TrimSpace(viewerURL),
		TunnelURL:      strings.TrimSpace(tunnelURL),
		DeepLinkURL:    strings.TrimSpace(deepLinkURL),
		Transport:      strings.TrimSpace(transport),
		DeltaCacheWarm: cacheWarm,
		RebuildCount:   rebuildCount,
		Build: &devloop.BuildStatus{
			State: devloop.BuildStateBuilding,
		},
		LastRebuild: &devRebuildInfo{
			StartedAt:     time.Now().UTC().Format(time.RFC3339Nano),
			Seq:           rebuildCount,
			Status:        "running",
			PushMode:      "pending",
			DataPreserved: cacheWarm,
			BuildErrors:   []build.BuildError{},
			Logs:          logs,
		},
	}
	if session != nil {
		ds.SessionID = session.SessionID
	}
	writeDevStatusSnapshot(statusPath, ds)
}

func appendDevStatusRebuildLog(statusPath privateRuntimePath, entry devRebuildLogEntry, maxEntries int) {
	if strings.TrimSpace(statusPath.relativePath) == "" || strings.TrimSpace(entry.Message) == "" {
		return
	}
	if maxEntries <= 0 {
		maxEntries = 16
	}
	data, err := readDevStatusFile(statusPath)
	if err != nil {
		return
	}
	var ds devStatus
	if err := json.Unmarshal(data, &ds); err != nil || ds.LastRebuild == nil {
		return
	}
	if !devCockpitRebuildRunningStatus(ds.LastRebuild.Status) {
		return
	}
	logs := ds.LastRebuild.Logs
	if len(logs) > 0 {
		last := logs[len(logs)-1]
		if strings.TrimSpace(last.Message) == strings.TrimSpace(entry.Message) && strings.TrimSpace(last.Kind) == strings.TrimSpace(entry.Kind) {
			return
		}
	}
	logs = append(logs, entry)
	if len(logs) > maxEntries {
		logs = logs[len(logs)-maxEntries:]
	}
	ds.LastRebuild.Logs = logs
	writeDevStatusSnapshot(statusPath, ds)
}

func writeDevStatus(
	statusPath privateRuntimePath,
	session *devicesession.DeviceSession,
	viewerURL string,
	tunnelURL string,
	deepLinkURL string,
	transport string,
	platform string,
	rebuildCount int,
	cacheWarm bool,
	result devRebuildResult,
) {
	status := "success"
	if result.buildErr != nil {
		status = "build_failed"
	} else if result.pushErr != nil {
		status = "push_failed"
	} else if result.skipped {
		status = "skipped"
	}

	pushMode := "full"
	if result.usedDelta {
		pushMode = "delta"
	}
	if result.skipped {
		pushMode = "none"
	}

	bgUpload := ""
	if result.usedDelta {
		bgUpload = "in_progress"
	}

	errs := result.buildErrors
	if errs == nil {
		errs = []build.BuildError{}
	}
	lastErr := ""
	if result.buildErr != nil {
		lastErr = result.buildErr.Error()
	} else if result.pushErr != nil {
		lastErr = result.pushErr.Error()
	}
	buildState := devloop.BuildStateSuccess
	retryable := false
	if strings.Contains(strings.ToLower(lastErr), "capacity") {
		buildState = devloop.BuildStateCapacityBlocked
		retryable = true
	} else if result.buildErr != nil || result.pushErr != nil {
		buildState = devloop.BuildStateFailed
	} else if result.skipped {
		buildState = devloop.BuildStateSuccess
	}
	logs := result.logs
	if len(logs) == 0 {
		if buildState == devloop.BuildStateCapacityBlocked {
			logs = []devRebuildLogEntry{newDevRebuildLog("warning", devCockpitDisplayValue(lastErr, "Build capacity unavailable"))}
		} else {
			switch status {
			case "build_failed", "push_failed":
				logs = []devRebuildLogEntry{newDevRebuildLog("error", devCockpitDisplayValue(lastErr, "Rebuild failed"))}
			case "skipped":
				logs = []devRebuildLogEntry{newDevRebuildLog("info", "No native file changes detected; skipping device push")}
			default:
				logs = []devRebuildLogEntry{newDevRebuildLog("success", "Rebuild completed")}
			}
		}
	}

	ds := devStatus{
		State:          "idle",
		PID:            os.Getpid(),
		Platform:       platform,
		BuildMode:      strings.TrimSpace(result.buildMode),
		TunnelURL:      strings.TrimSpace(tunnelURL),
		DeepLinkURL:    strings.TrimSpace(deepLinkURL),
		Transport:      strings.TrimSpace(transport),
		DeltaCacheWarm: cacheWarm || result.manifest != nil,
		RebuildCount:   rebuildCount,
		Build: &devloop.BuildStatus{
			State:             buildState,
			RemoteJobID:       strings.TrimSpace(result.remoteJobID),
			FreshBuildApplied: buildState == devloop.BuildStateSuccess && strings.TrimSpace(result.remoteVersionID) != "",
			BuiltVersion:      firstNonEmptyDevValue(result.remoteVersion, result.remoteVersionID),
			Retryable:         retryable,
			Reason:            lastErr,
		},
		LastRebuild: &devRebuildInfo{
			CompletedAt:      time.Now().UTC().Format(time.RFC3339Nano),
			Seq:              rebuildCount,
			Status:           status,
			DurationMs:       result.elapsed.Milliseconds(),
			BuildDurationMs:  result.buildDuration.Milliseconds(),
			PushMode:         pushMode,
			PushDurationMs:   result.pushDuration.Milliseconds(),
			FilesChanged:     result.filesChanged,
			DataPreserved:    result.dataPreserved,
			BackgroundUpload: bgUpload,
			RemoteJobID:      strings.TrimSpace(result.remoteJobID),
			RemoteVersionID:  strings.TrimSpace(result.remoteVersionID),
			RemoteVersion:    strings.TrimSpace(result.remoteVersion),
			Error:            lastErr,
			BuildErrors:      errs,
			Logs:             logs,
		},
	}

	if session != nil {
		ds.SessionID = session.SessionID
	}
	ds.ViewerURL = strings.TrimSpace(viewerURL)
	writeDevStatusSnapshot(statusPath, ds)
}

// firstNonEmptyDevValue returns the first non-empty dev status value.
func firstNonEmptyDevValue(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func writeDevStatusSnapshot(statusPath privateRuntimePath, ds devStatus) {
	devStatusWriteMu.Lock()
	defer devStatusWriteMu.Unlock()

	writeDevStatusSnapshotLocked(statusPath, ds)
}

// writeDevStatusSnapshotLocked persists one status snapshot while the caller
// holds devStatusWriteMu.
//
// Parameters:
//   - statusPath: Destination status file path
//   - ds: Status snapshot to persist
func writeDevStatusSnapshotLocked(statusPath privateRuntimePath, ds devStatus) {
	preserveDevStatusMetadata(statusPath, &ds)
	if ds.AuthBypass == nil {
		ds.AuthBypass = devAuthBypass.Status()
	}
	if ds.BeforeSession == nil {
		ds.BeforeSession = devBeforeSession.Status()
	}
	if ds.SessionProfile == "" {
		ds.SessionProfile = devSessionProfile.appliedProfileName()
	}
	ds.BuildProfile = ds.Profile
	if ds.BillingNotice == nil {
		ds.BillingNotice = devBillingNotice
	}
	data, err := json.MarshalIndent(ds, "", "  ")
	if err != nil {
		ui.PrintDim("  Failed to marshal dev status: %v", err)
		return
	}
	if err := writeDevStatusFile(statusPath, data); err != nil {
		ui.PrintDim("  Failed to write dev status: %v", err)
	}
	devHosted.publish(ds)
}

func writeDevStatusFile(statusPath privateRuntimePath, data []byte) error {
	root, err := statusPath.openOrCreateDirectory(true)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return writeDevStatusFileInRoot(root, filepath.Base(statusPath.relativePath), data)
}

func writeDevStatusFileInRoot(root *os.Root, name string, data []byte) error {
	tmpName := name + "." + rand.Text() + ".tmp"
	tmp, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = removeDevStatusFile(root, tmpName) }()
	if err := writeAndClosePrivateFile(tmp, data); err != nil {
		return err
	}
	return replaceDevStatusFile(root, tmpName, name)
}

func replaceDevStatusFile(root *os.Root, tmp, name string) error {
	if err := renameDevStatusFile(root, tmp, name); err == nil {
		return nil
	}
	backupName, err := reserveDevStatusBackupPath(root, name)
	if err != nil {
		return err
	}
	defer func() { _ = removeDevStatusFile(root, backupName) }()
	movedExisting := false
	if err := renameDevStatusFile(root, name, backupName); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		movedExisting = true
	}
	if err := renameDevStatusFile(root, tmp, name); err != nil {
		if movedExisting {
			_ = renameDevStatusFile(root, backupName, name)
		}
		return err
	}
	return nil
}

func reserveDevStatusBackupPath(root *os.Root, name string) (string, error) {
	backupName := name + "." + rand.Text() + ".bak"
	backup, err := root.OpenFile(backupName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	if err := backup.Close(); err != nil {
		_ = removeDevStatusFile(root, backupName)
		return "", err
	}
	if err := removeDevStatusFile(root, backupName); err != nil {
		return "", err
	}
	return backupName, nil
}

// updateDevStatusSnapshot atomically mutates the latest persisted status.
//
// Parameters:
//   - statusPath: Existing status file path
//   - update: Mutation applied while status reads and writes are serialized
//
// Edge cases:
//   - Missing or malformed snapshots are left unchanged.
//   - Returning false from update skips the write.
func updateDevStatusSnapshot(statusPath privateRuntimePath, update func(*devStatus) bool) {
	if strings.TrimSpace(statusPath.relativePath) == "" || update == nil {
		return
	}

	devStatusWriteMu.Lock()
	defer devStatusWriteMu.Unlock()

	data, err := readDevStatusFile(statusPath)
	if err != nil {
		return
	}
	var ds devStatus
	if err := json.Unmarshal(data, &ds); err != nil {
		return
	}
	if !update(&ds) {
		return
	}
	writeDevStatusSnapshotLocked(statusPath, ds)
}

func setDevStatusSelection(statusPath privateRuntimePath, invocation projectDevInvocation) {
	updateDevStatusSnapshot(statusPath, func(status *devStatus) bool {
		status.Profile = strings.TrimSpace(invocation.Profile)
		status.BranchID, status.BranchName = invocation.BranchID, invocation.BranchName
		status.BuildDefinitionHash = strings.TrimSpace(invocation.BuildDefinitionHash)
		return true
	})
}

// preserveDevStatusMetadata carries runtime metadata across writes in the same dev loop.
//
// Parameters:
//   - statusPath: Existing status file path
//   - next: New snapshot to enrich in place
//
// Edge cases:
//   - Metadata is not copied across different processes or device sessions.
func preserveDevStatusMetadata(statusPath privateRuntimePath, next *devStatus) {
	if next == nil {
		return
	}

	data, err := readDevStatusFile(statusPath)
	if err != nil {
		return
	}
	var current devStatus
	if err := json.Unmarshal(data, &current); err != nil {
		return
	}
	if current.PID == 0 || next.PID == 0 || current.PID != next.PID {
		return
	}
	if strings.TrimSpace(current.SessionID) == "" || current.SessionID != next.SessionID {
		return
	}

	if !next.InstalledSeed && strings.TrimSpace(next.SeededVersion) == "" && current.InstalledSeed {
		next.InstalledSeed = true
		next.SeededVersion = strings.TrimSpace(current.SeededVersion)
	}
	if strings.TrimSpace(next.BuildMode) == "" {
		next.BuildMode = strings.TrimSpace(current.BuildMode)
	}
	if strings.TrimSpace(next.Profile) == "" {
		next.Profile = strings.TrimSpace(current.Profile)
	}
	if strings.TrimSpace(next.BuildDefinitionHash) == "" {
		next.BuildDefinitionHash = strings.TrimSpace(current.BuildDefinitionHash)
	}
	if next.BranchID == "" {
		next.BranchID, next.BranchName = current.BranchID, current.BranchName
	}
	preserveRecentDevRebuilds(current, next)
	if next.LastRebuild != nil &&
		current.LastRebuild != nil &&
		strings.TrimSpace(next.LastRebuild.RemoteJobID) == "" &&
		strings.TrimSpace(current.LastRebuild.RemoteJobID) != "" &&
		next.LastRebuild.Seq == current.LastRebuild.Seq &&
		devCockpitRebuildRunningStatus(current.LastRebuild.Status) &&
		devCockpitRebuildRunningStatus(next.LastRebuild.Status) {
		next.LastRebuild.RemoteJobID = strings.TrimSpace(current.LastRebuild.RemoteJobID)
	}
}

// preserveRecentDevRebuilds retains bounded terminal results for exact-sequence waiters.
//
// Parameters:
//   - current: Previously persisted status from the same dev-loop session.
//   - next: New status snapshot to enrich in place.
//
// Edge cases:
//   - Running or incomplete rebuilds are excluded.
//   - Duplicate sequences keep the most recently observed terminal snapshot.
func preserveRecentDevRebuilds(current devStatus, next *devStatus) {
	if next == nil {
		return
	}

	rebuildsBySequence := make(map[int]devRebuildInfo, len(current.RecentRebuilds)+len(next.RecentRebuilds)+2)
	retain := func(rebuild devRebuildInfo) {
		if !devRebuildTerminal(rebuild) {
			return
		}
		rebuildsBySequence[rebuild.Seq] = rebuild
	}
	for _, rebuild := range current.RecentRebuilds {
		retain(rebuild)
	}
	if current.LastRebuild != nil {
		retain(*current.LastRebuild)
	}
	for _, rebuild := range next.RecentRebuilds {
		retain(rebuild)
	}
	if next.LastRebuild != nil {
		retain(*next.LastRebuild)
	}

	sequences := make([]int, 0, len(rebuildsBySequence))
	for sequence := range rebuildsBySequence {
		sequences = append(sequences, sequence)
	}
	sort.Ints(sequences)
	if len(sequences) > devRebuildHistoryLimit {
		sequences = sequences[len(sequences)-devRebuildHistoryLimit:]
	}

	next.RecentRebuilds = make([]devRebuildInfo, 0, len(sequences))
	for _, sequence := range sequences {
		next.RecentRebuilds = append(next.RecentRebuilds, rebuildsBySequence[sequence])
	}
}

// devRebuildTerminal reports whether a rebuild snapshot is complete and no longer running.
//
// Parameters:
//   - rebuild: Rebuild snapshot to classify.
//
// Returns:
//   - bool: True when the snapshot contains a terminal result.
func devRebuildTerminal(rebuild devRebuildInfo) bool {
	return !devCockpitRebuildRunningStatus(rebuild.Status) && strings.TrimSpace(rebuild.CompletedAt) != ""
}

// setDevStatusRemoteJobID publishes a registered remote job without replacing status metadata.
//
// Parameters:
//   - statusPath: Dev status file to update
//   - jobID: Registered remote build job identifier
//
// Edge cases:
//   - Missing, malformed, or terminal status snapshots are left unchanged.
func setDevStatusRemoteJobID(statusPath privateRuntimePath, jobID string) {
	jobID = strings.TrimSpace(jobID)
	if strings.TrimSpace(statusPath.relativePath) == "" || jobID == "" {
		return
	}

	updateDevStatusSnapshot(statusPath, func(ds *devStatus) bool {
		if ds.LastRebuild == nil || !devCockpitRebuildRunningStatus(ds.LastRebuild.Status) {
			return false
		}

		ds.LastRebuild.RemoteJobID = jobID
		ds.LastRebuild.Status = "running"
		if ds.Build == nil {
			ds.Build = &devloop.BuildStatus{}
		}
		ds.Build.State = devloop.BuildStateQueued
		ds.Build.Phase = "remote_queue"
		ds.Build.RemoteJobID = jobID
		entry := newDevRebuildLog("info", fmt.Sprintf("Remote build job %s queued", jobID))
		if len(ds.LastRebuild.Logs) == 0 || ds.LastRebuild.Logs[len(ds.LastRebuild.Logs)-1].Message != entry.Message {
			ds.LastRebuild.Logs = append(ds.LastRebuild.Logs, entry)
			if len(ds.LastRebuild.Logs) > 16 {
				ds.LastRebuild.Logs = ds.LastRebuild.Logs[len(ds.LastRebuild.Logs)-16:]
			}
		}
		return true
	})
}

// setDevStatusBuildProgress publishes one active build phase without replacing rebuild metadata.
//
// Parameters:
//   - statusPath: Dev status file to update.
//   - state: Stable build lifecycle state.
//   - phase: Detailed local or remote build phase.
//   - message: Sanitized progress message appended to the rebuild log.
//
// Edge cases:
//   - Missing, malformed, or terminal status snapshots are left unchanged.
func setDevStatusBuildProgress(
	statusPath privateRuntimePath,
	state devloop.BuildState,
	phase string,
	message string,
) {
	phase = strings.TrimSpace(phase)
	message = sanitizeDevRebuildLogMessage(message)
	updateDevStatusSnapshot(statusPath, func(ds *devStatus) bool {
		if ds.LastRebuild == nil || !devCockpitRebuildRunningStatus(ds.LastRebuild.Status) {
			return false
		}
		if ds.Build == nil {
			ds.Build = &devloop.BuildStatus{}
		}
		ds.Build.State = state
		ds.Build.Phase = phase
		if message == "" {
			return true
		}
		entry := newDevRebuildLog("info", message)
		if len(ds.LastRebuild.Logs) > 0 && ds.LastRebuild.Logs[len(ds.LastRebuild.Logs)-1].Message == entry.Message {
			return true
		}
		ds.LastRebuild.Logs = append(ds.LastRebuild.Logs, entry)
		if len(ds.LastRebuild.Logs) > 16 {
			ds.LastRebuild.Logs = ds.LastRebuild.Logs[len(ds.LastRebuild.Logs)-16:]
		}
		return true
	})
}

// setDevStatusSeedInstalled records a seeded build without replacing rebuild state.
//
// Parameters:
//   - statusPath: Dev status file to update
//   - seededVersion: Human-readable version installed before the fresh build
//
// Edge cases:
//   - Missing or malformed status snapshots are left unchanged.
//   - Seed metadata is retained even when no running rebuild entry is available.
func setDevStatusSeedInstalled(statusPath privateRuntimePath, seededVersion string) {
	seededVersion = strings.TrimSpace(seededVersion)
	updateDevStatusSnapshot(statusPath, func(ds *devStatus) bool {
		ds.InstalledSeed = true
		ds.SeededVersion = seededVersion
		if ds.Build == nil {
			ds.Build = &devloop.BuildStatus{}
		}
		ds.Build.SeededVersion = seededVersion
		if ds.LastRebuild == nil || !devCockpitRebuildRunningStatus(ds.LastRebuild.Status) {
			return true
		}

		message := "Seeded existing build on device; hot-swap pending"
		if seededVersion != "" {
			message = fmt.Sprintf("Seeded existing build %s on device; hot-swap pending", seededVersion)
		}
		entry := newDevRebuildLog("info", message)
		if len(ds.LastRebuild.Logs) == 0 || ds.LastRebuild.Logs[len(ds.LastRebuild.Logs)-1].Message != entry.Message {
			ds.LastRebuild.Logs = append(ds.LastRebuild.Logs, entry)
			if len(ds.LastRebuild.Logs) > 16 {
				ds.LastRebuild.Logs = ds.LastRebuild.Logs[len(ds.LastRebuild.Logs)-16:]
			}
		}
		return true
	})
}

func updateDevStatusHotReloadURLs(statusPath privateRuntimePath, result *hotreload.StartResult) {
	if strings.TrimSpace(statusPath.relativePath) == "" || result == nil {
		return
	}
	devStatusWriteMu.Lock()
	defer devStatusWriteMu.Unlock()
	data, err := readDevStatusFile(statusPath)
	if err != nil {
		return
	}
	var ds devStatus
	if err := json.Unmarshal(data, &ds); err != nil {
		ui.PrintDim("  Failed to update dev status after relay recovery: %v", err)
		return
	}
	ds.TunnelURL = strings.TrimSpace(result.TunnelURL)
	ds.DeepLinkURL = strings.TrimSpace(result.DeepLinkURL)
	ds.Transport = strings.TrimSpace(result.Transport)
	ds.RelayID = strings.TrimSpace(result.RelayID)
	out, err := json.MarshalIndent(ds, "", "  ")
	if err != nil {
		ui.PrintDim("  Failed to marshal dev status after relay recovery: %v", err)
		return
	}
	if err := writeDevStatusFile(statusPath, out); err != nil {
		ui.PrintDim("  Failed to write dev status after relay recovery: %v", err)
	}
	devHosted.publish(ds)
}

// ---------------------------------------------------------------------------
// revyl dev rebuild (with --wait / --json)
// ---------------------------------------------------------------------------

// runDevRebuild sends SIGUSR1 to a running `revyl dev` process to trigger a
// rebuild. With --wait it polls .dev-status.json until the rebuild completes.
// With --json it outputs the structured rebuild result.
//
// Returns:
//   - error: if no dev session is running or the signal cannot be delivered
func runDevRebuild(cmd *cobra.Command, args []string) error {
	cwd, err := resolveDevCwd()
	if err != nil {
		return err
	}

	ctxName, err := resolveDevContextName(cwd, getDevContextFlag(cmd))
	if err != nil {
		return err
	}
	controlMode := strings.TrimSpace(os.Getenv(devloop.RebuildControlEnvironment))
	var waitHandle *devloop.RebuildHandle
	if controlMode == devloop.RebuildControlWaitMode {
		handle, decodeErr := decodeInternalRebuildHandle()
		if decodeErr != nil {
			return decodeErr
		}
		waitHandle = &handle
	}

	pidPath := devCtxPIDPath(cwd, ctxName)
	pid, pidNonce := readDevCtxPIDFile(pidPath)
	if pid == 0 {
		if rebuildJSON {
			fmt.Println(`{"status":"no_session","error":"no dev session running"}`)
			return nil
		}
		return fmt.Errorf("no dev session running (missing %s)", pidPath)
	}

	ctxMeta, _ := loadDevContext(cwd, ctxName)
	expectedNonce := pidNonce
	if ctxMeta != nil {
		expectedNonce = ctxMeta.StartedAtNano
	}
	alive, _ := isDevCtxProcessAlive(pid, expectedNonce, pidPath)
	if !alive {
		if rebuildJSON {
			fmt.Printf(`{"status":"no_session","error":"dev session (PID %d) is not running"}`, pid)
			fmt.Println()
			return nil
		}
		return fmt.Errorf("dev session (PID %d) is not running", pid)
	}

	statusPath := devCtxStatusPath(cwd, ctxName)
	priorSeq := readLastRebuildSeq(statusPath)
	if waitHandle != nil {
		if err := validateInternalRebuildHandle(*waitHandle, cwd, ctxName, pid, expectedNonce); err != nil {
			return err
		}
		return waitForInternalRebuildHandle(cmd, statusPath, *waitHandle)
	}

	proc, err := os.FindProcess(pid)
	if err != nil {
		if rebuildJSON {
			fmt.Printf(`{"status":"no_session","error":"process %d not found"}`, pid)
			fmt.Println()
			return nil
		}
		return fmt.Errorf("process %d not found", pid)
	}
	if sigutil.RebuildSignal == nil {
		return fmt.Errorf("signal-based rebuild is not supported on this platform")
	}
	cleanPath := devCtxCleanRebuildPath(cwd, ctxName)
	if rebuildClean {
		if err := writePrivateRuntimeFile(cleanPath.String(), []byte(strconv.FormatInt(expectedNonce, 10))); err != nil {
			return fmt.Errorf("request a clean rebuild: %w", err)
		}
	}
	if err := proc.Signal(sigutil.RebuildSignal); err != nil {
		_ = os.Remove(cleanPath.String())
		if rebuildJSON {
			fmt.Printf(`{"status":"no_session","error":"dev session (PID %d) is not running"}`, pid)
			fmt.Println()
			return nil
		}
		return fmt.Errorf("dev session (PID %d) is not running: %w", pid, err)
	}
	if controlMode == devloop.RebuildControlTriggerMode {
		handle := devloop.RebuildHandle{
			ProjectDir:           filepath.Clean(cwd),
			Context:              ctxName,
			BaselineSequence:     priorSeq,
			ExpectedSequence:     priorSeq + 1,
			ProcessID:            pid,
			ProcessStartedAtNano: expectedNonce,
			ProcessGeneration:    internalRebuildProcessGeneration(expectedNonce),
			RequestedAt:          time.Now().UTC().Format(time.RFC3339Nano),
		}
		encoded, encodeErr := json.Marshal(handle)
		if encodeErr != nil {
			return fmt.Errorf("encode rebuild handle: %w", encodeErr)
		}
		fmt.Println(string(encoded))
		return nil
	}

	if !rebuildWait && !rebuildJSON {
		ui.PrintSuccess("Rebuild triggered (PID %d)", pid)
		return nil
	}

	timeout := time.Duration(rebuildTimeout) * time.Second
	var onProgress func(devloop.RebuildProgressEvent)
	if os.Getenv(devloop.RebuildProgressEnvironment) == devloop.RebuildProgressJSONLMode {
		onProgress = func(event devloop.RebuildProgressEvent) {
			writeDevRebuildProgressEvent(os.Stderr, event)
		}
	}
	rb, waitErr := waitForDevRebuildCompletionWithProgress(cmd.Context(), statusPath, priorSeq, timeout, onProgress)
	if waitErr != nil {
		if errors.Is(waitErr, errDevRebuildWaitTimeout) {
			if rebuildJSON {
				fmt.Printf(`{"status":"timeout","error":"rebuild did not complete within %ds"}`, rebuildTimeout)
				fmt.Println()
			} else {
				ui.PrintWarning("Rebuild did not complete within %ds", rebuildTimeout)
			}
			return fmt.Errorf("rebuild did not complete within %ds", rebuildTimeout)
		}
		return waitErr
	}

	resultErr := devRebuildTerminalError(rb)
	if rebuildClean && resultErr == nil {
		if _, statErr := os.Stat(cleanPath.String()); statErr == nil {
			_ = os.Remove(cleanPath.String())
			rb.Status = "failed"
			rb.Error = "the running dev loop predates --clean, so the rebuild kept the app's data; restart 'revyl dev' and rebuild again"
			resultErr = errors.New(rb.Error)
		}
	}
	if rebuildJSON {
		out, _ := json.MarshalIndent(rb, "", "  ")
		fmt.Println(string(out))
		return resultErr
	}

	if resultErr == nil {
		ui.PrintSuccess("Rebuild %s (%dms)", rb.Status, rb.DurationMs)
		ui.PrintDim("  push_mode=%s files_changed=%d data_preserved=%v", rb.PushMode, rb.FilesChanged, rb.DataPreserved)
		return nil
	}

	ui.PrintError("Rebuild %s (%dms)", rb.Status, rb.DurationMs)
	if strings.TrimSpace(rb.Error) != "" {
		ui.PrintDim("  %s", strings.TrimSpace(rb.Error))
	}
	for _, be := range rb.BuildErrors {
		ui.PrintDim("  %s:%d:%d: %s: %s", be.File, be.Line, be.Column, be.Severity, be.Message)
	}
	return resultErr
}

// decodeInternalRebuildHandle decodes the private wait-only handle environment.
//
// Returns:
//   - devloop.RebuildHandle: Decoded asynchronous rebuild handle.
//   - error: Missing or malformed handle error.
func decodeInternalRebuildHandle() (devloop.RebuildHandle, error) {
	var handle devloop.RebuildHandle
	encoded := strings.TrimSpace(os.Getenv(devloop.RebuildHandleEnvironment))
	if encoded == "" {
		return handle, fmt.Errorf("%s is required for wait-only rebuild mode", devloop.RebuildHandleEnvironment)
	}
	if err := json.Unmarshal([]byte(encoded), &handle); err != nil {
		return handle, fmt.Errorf("decode rebuild handle: %w", err)
	}
	return handle, nil
}

// internalRebuildProcessGeneration returns an exact JSON-safe process generation token.
func internalRebuildProcessGeneration(processStartedAtNano int64) string {
	if processStartedAtNano == 0 {
		return ""
	}
	return fmt.Sprintf("%d", processStartedAtNano)
}

// validateInternalRebuildHandle ensures a wait still targets the triggering dev loop.
//
// Parameters:
//   - handle: Asynchronous rebuild handle.
//   - projectDir: Resolved current project directory.
//   - contextName: Resolved current dev context.
//   - processID: Current dev-loop process ID.
//   - processStartedAtNano: Current dev-loop process generation.
//
// Returns:
//   - error: Correlation mismatch or invalid sequence.
func validateInternalRebuildHandle(
	handle devloop.RebuildHandle,
	projectDir string,
	contextName string,
	processID int,
	processStartedAtNano int64,
) error {
	if filepath.Clean(handle.ProjectDir) != filepath.Clean(projectDir) {
		return fmt.Errorf("rebuild handle project %q does not match %q", handle.ProjectDir, projectDir)
	}
	if strings.TrimSpace(handle.Context) != strings.TrimSpace(contextName) {
		return fmt.Errorf("rebuild handle context %q does not match %q", handle.Context, contextName)
	}
	if handle.ExpectedSequence <= handle.BaselineSequence ||
		handle.ExpectedSequence != handle.BaselineSequence+1 {
		return fmt.Errorf(
			"rebuild handle sequence is invalid: baseline=%d expected=%d",
			handle.BaselineSequence,
			handle.ExpectedSequence,
		)
	}
	if handle.ProcessID != processID {
		return fmt.Errorf(
			"rebuild handle process %d does not match current dev loop %d",
			handle.ProcessID,
			processID,
		)
	}
	if handle.ProcessGeneration != "" &&
		processStartedAtNano != 0 &&
		handle.ProcessGeneration != internalRebuildProcessGeneration(processStartedAtNano) {
		return fmt.Errorf("rebuild handle belongs to a previous dev-loop process generation")
	}
	if handle.ProcessGeneration == "" &&
		handle.ProcessStartedAtNano != 0 &&
		processStartedAtNano != 0 &&
		handle.ProcessStartedAtNano != processStartedAtNano {
		return fmt.Errorf("rebuild handle belongs to a previous dev-loop process generation")
	}
	return nil
}

// waitForInternalRebuildHandle waits without signaling and writes the private terminal JSON contract.
//
// Parameters:
//   - cmd: Cobra command carrying cancellation.
//   - statusPath: Active dev-loop status path.
//   - handle: Validated asynchronous rebuild handle.
//
// Returns:
//   - error: Timeout, cancellation, supersession, or terminal rebuild failure.
func waitForInternalRebuildHandle(
	cmd *cobra.Command,
	statusPath privateRuntimePath,
	handle devloop.RebuildHandle,
) error {
	timeout := time.Duration(rebuildTimeout) * time.Second
	var onProgress func(devloop.RebuildProgressEvent)
	if os.Getenv(devloop.RebuildProgressEnvironment) == devloop.RebuildProgressJSONLMode {
		onProgress = func(event devloop.RebuildProgressEvent) {
			writeDevRebuildProgressEvent(os.Stderr, event)
		}
	}
	rb, waitErr := waitForExpectedDevRebuildCompletion(
		cmd.Context(),
		statusPath,
		handle.ExpectedSequence,
		timeout,
		onProgress,
	)
	if waitErr != nil {
		status := "wait_failed"
		if errors.Is(waitErr, errDevRebuildWaitTimeout) {
			status = "timeout"
		} else if errors.Is(waitErr, errDevRebuildSuperseded) {
			status = "superseded"
		}
		encoded, _ := json.Marshal(struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}{
			Status: status,
			Error:  waitErr.Error(),
		})
		fmt.Println(string(encoded))
		return waitErr
	}
	encoded, _ := json.MarshalIndent(rb, "", "  ")
	fmt.Println(string(encoded))
	return devRebuildTerminalError(rb)
}

// waitForDevRebuildCompletion waits for a newer rebuild to reach a terminal status.
//
// Parameters:
//   - ctx: Cancellation context
//   - statusPath: Dev status file to poll
//   - priorSeq: Rebuild sequence observed before signaling
//   - timeout: Maximum wait duration
//
// Returns:
//   - *devRebuildInfo: New terminal rebuild snapshot
//   - error: Cancellation or errDevRebuildWaitTimeout
func waitForDevRebuildCompletion(ctx context.Context, statusPath privateRuntimePath, priorSeq int, timeout time.Duration) (*devRebuildInfo, error) {
	return waitForDevRebuildCompletionWithProgress(ctx, statusPath, priorSeq, timeout, nil)
}

// waitForDevRebuildCompletionWithProgress waits for completion and publishes changed snapshots.
//
// Parameters:
//   - ctx: Cancellation context.
//   - statusPath: Dev status file to poll.
//   - priorSeq: Rebuild sequence observed before signaling.
//   - timeout: Maximum wait duration.
//   - onProgress: Optional ordered progress callback.
//
// Returns:
//   - *devRebuildInfo: New terminal rebuild snapshot.
//   - error: Cancellation or errDevRebuildWaitTimeout.
func waitForDevRebuildCompletionWithProgress(
	ctx context.Context,
	statusPath privateRuntimePath,
	priorSeq int,
	timeout time.Duration,
	onProgress func(devloop.RebuildProgressEvent),
) (*devRebuildInfo, error) {
	return waitForDevRebuildSequence(ctx, statusPath, priorSeq, 0, timeout, onProgress)
}

// waitForExpectedDevRebuildCompletion waits for one exact asynchronous rebuild sequence.
//
// Parameters:
//   - ctx: Cancellation context.
//   - statusPath: Dev status file to poll.
//   - expectedSequence: Exact rebuild sequence represented by the handle.
//   - timeout: Maximum wait duration.
//   - onProgress: Optional ordered progress callback.
//
// Returns:
//   - *devRebuildInfo: Exact terminal rebuild snapshot.
//   - error: Cancellation, timeout, or supersession.
func waitForExpectedDevRebuildCompletion(
	ctx context.Context,
	statusPath privateRuntimePath,
	expectedSequence int,
	timeout time.Duration,
	onProgress func(devloop.RebuildProgressEvent),
) (*devRebuildInfo, error) {
	return waitForDevRebuildSequence(
		ctx,
		statusPath,
		expectedSequence-1,
		expectedSequence,
		timeout,
		onProgress,
	)
}

// waitForDevRebuildSequence polls until a newer or exact rebuild reaches terminal state.
func waitForDevRebuildSequence(
	ctx context.Context,
	statusPath privateRuntimePath,
	priorSeq int,
	expectedSequence int,
	timeout time.Duration,
	onProgress func(devloop.RebuildProgressEvent),
) (*devRebuildInfo, error) {
	timeoutTimer := time.NewTimer(timeout)
	defer timeoutTimer.Stop()

	pollTicker := time.NewTicker(devRebuildPollInterval)
	defer pollTicker.Stop()
	progressTracker := newDevRebuildProgressTracker()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeoutTimer.C:
			return nil, errDevRebuildWaitTimeout
		case <-pollTicker.C:
			snapshot := readDevStatusSnapshot(statusPath)
			if snapshot == nil {
				continue
			}
			if expectedSequence > 0 {
				if retained := retainedDevRebuild(snapshot, expectedSequence); retained != nil {
					return retained, nil
				}
			}
			rb := snapshot.LastRebuild
			if rb == nil || rb.Seq <= priorSeq {
				continue
			}
			if expectedSequence > 0 {
				if rb.Seq > expectedSequence {
					return nil, fmt.Errorf(
						"%w: expected sequence %d, observed %d",
						errDevRebuildSuperseded,
						expectedSequence,
						rb.Seq,
					)
				}
				if rb.Seq < expectedSequence {
					continue
				}
			}
			if onProgress != nil {
				for _, event := range progressTracker.events(snapshot) {
					onProgress(event)
				}
			}
			if devCockpitRebuildRunningStatus(rb.Status) || strings.TrimSpace(rb.CompletedAt) == "" {
				continue
			}
			return rb, nil
		}
	}
}

// retainedDevRebuild returns a retained terminal result for one exact sequence.
//
// Parameters:
//   - snapshot: Latest persisted dev-loop status.
//   - expectedSequence: Exact rebuild sequence represented by a wait handle.
//
// Returns:
//   - *devRebuildInfo: Retained terminal result, or nil when it is unavailable.
func retainedDevRebuild(snapshot *devStatus, expectedSequence int) *devRebuildInfo {
	if snapshot == nil || expectedSequence <= 0 {
		return nil
	}
	for index := len(snapshot.RecentRebuilds) - 1; index >= 0; index-- {
		rebuild := &snapshot.RecentRebuilds[index]
		if rebuild.Seq == expectedSequence && devRebuildTerminal(*rebuild) {
			return rebuild
		}
	}
	return nil
}

// devRebuildProgressTracker deduplicates lifecycle and log events from status snapshots.
type devRebuildProgressTracker struct {
	lastLifecycleKey string
	seenLogs         map[string]struct{}
}

// newDevRebuildProgressTracker creates an empty per-rebuild event tracker.
//
// Returns:
//   - *devRebuildProgressTracker: Empty event tracker.
func newDevRebuildProgressTracker() *devRebuildProgressTracker {
	return &devRebuildProgressTracker{seenLogs: make(map[string]struct{})}
}

// events returns lifecycle and log updates not emitted for earlier snapshots.
//
// Parameters:
//   - snapshot: Latest persisted dev-loop status.
//
// Returns:
//   - []devloop.RebuildProgressEvent: Ordered new progress events.
func (t *devRebuildProgressTracker) events(snapshot *devStatus) []devloop.RebuildProgressEvent {
	if t == nil || snapshot == nil || snapshot.LastRebuild == nil {
		return nil
	}
	rebuild := snapshot.LastRebuild
	state := devloop.BuildState("")
	phase := ""
	remoteJobID := strings.TrimSpace(rebuild.RemoteJobID)
	if snapshot.Build != nil {
		state = snapshot.Build.State
		phase = strings.TrimSpace(snapshot.Build.Phase)
		if remoteJobID == "" {
			remoteJobID = strings.TrimSpace(snapshot.Build.RemoteJobID)
		}
	}
	base := devloop.RebuildProgressEvent{
		Sequence:    rebuild.Seq,
		Status:      strings.TrimSpace(rebuild.Status),
		State:       state,
		Phase:       phase,
		RemoteJobID: remoteJobID,
	}
	lifecycleKey := fmt.Sprintf("%d\x00%s\x00%s\x00%s", base.Sequence, base.Status, base.State, base.Phase)
	events := make([]devloop.RebuildProgressEvent, 0, len(rebuild.Logs)+1)
	if lifecycleKey != t.lastLifecycleKey {
		events = append(events, base)
		t.lastLifecycleKey = lifecycleKey
	}
	for _, entry := range rebuild.Logs {
		logKey := entry.At + "\x00" + entry.Kind + "\x00" + entry.Message
		if _, seen := t.seenLogs[logKey]; seen || strings.TrimSpace(entry.Message) == "" {
			continue
		}
		t.seenLogs[logKey] = struct{}{}
		event := base
		event.Message = strings.TrimSpace(entry.Message)
		event.Kind = strings.TrimSpace(entry.Kind)
		events = append(events, event)
	}
	return events
}

// writeDevRebuildProgressEvent writes one fixed-prefix JSONL record to stderr.
//
// Parameters:
//   - writer: Progress stream destination.
//   - event: Typed rebuild progress event.
//
// Edge cases:
//   - Encoding or write failures are intentionally ignored so progress cannot alter rebuild semantics.
func writeDevRebuildProgressEvent(writer io.Writer, event devloop.RebuildProgressEvent) {
	if writer == nil {
		return
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(writer, "%s%s\n", devloop.RebuildProgressPrefix, encoded)
}

// devRebuildTerminalError reports whether a completed rebuild failed.
//
// Parameters:
//   - rb: Completed rebuild snapshot
//
// Returns:
//   - error: Failure details, or nil for success and skipped rebuilds
func devRebuildTerminalError(rb *devRebuildInfo) error {
	if rb == nil {
		return errors.New("rebuild completed without a result")
	}
	if !devCockpitFailureStatus(rb.Status) {
		return nil
	}
	if message := strings.TrimSpace(rb.Error); message != "" {
		return fmt.Errorf("rebuild %s: %s", rb.Status, message)
	}
	return fmt.Errorf("rebuild %s", rb.Status)
}

func readLastRebuildSeq(statusPath privateRuntimePath) int {
	rb := readLastRebuildInfo(statusPath)
	if rb == nil {
		return 0
	}
	return rb.Seq
}

// readLastRebuildInfo reads the latest rebuild snapshot from a dev status file.
//
// Parameters:
//   - statusPath: Dev status file path
//
// Returns:
//   - *devRebuildInfo: Latest snapshot, or nil when unavailable or malformed
func readLastRebuildInfo(statusPath privateRuntimePath) *devRebuildInfo {
	snapshot := readDevStatusSnapshot(statusPath)
	if snapshot == nil {
		return nil
	}
	return snapshot.LastRebuild
}

// readDevStatusSnapshot reads one complete atomic dev status snapshot.
//
// Parameters:
//   - statusPath: Dev status file path.
//
// Returns:
//   - *devStatus: Latest snapshot, or nil when unavailable or malformed.
func readDevStatusSnapshot(statusPath privateRuntimePath) *devStatus {
	data, err := readDevStatusFile(statusPath)
	if err != nil {
		return nil
	}
	var ds devStatus
	if err := json.Unmarshal(data, &ds); err != nil || ds.LastRebuild == nil {
		return nil
	}
	return &ds
}

// ---------------------------------------------------------------------------
// revyl dev status
// ---------------------------------------------------------------------------

func runDevStatus(cmd *cobra.Command, args []string) error {
	cwd, err := resolveDevCwd()
	if err != nil {
		return err
	}

	ctxName, err := resolveDevContextName(cwd, getDevContextFlag(cmd))
	if err != nil {
		return err
	}

	waitReady, _ := cmd.Flags().GetBool("wait-ready")
	if waitReady {
		waitTimeout, _ := cmd.Flags().GetInt("timeout")
		if waitTimeout <= 0 {
			waitTimeout = 300
		}
		deadline := time.Now().Add(time.Duration(waitTimeout) * time.Second)
		for {
			out := collectDevStatusOutput(cwd, ctxName)
			if devStatusOutputReady(out) {
				data, _ := json.MarshalIndent(out, "", "  ")
				fmt.Println(string(data))
				return nil
			}
			if time.Now().After(deadline) {
				data, _ := json.MarshalIndent(out, "", "  ")
				fmt.Println(string(data))
				return fmt.Errorf("dev session not ready after %ds", waitTimeout)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}

	out := collectDevStatusOutput(cwd, ctxName)
	data, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(data))
	return nil
}

// collectDevStatusOutput gathers the status JSON for a dev context.
func collectDevStatusOutput(cwd, ctxName string) map[string]interface{} {
	pidPath := devCtxPIDPath(cwd, ctxName)
	statusPath := devCtxStatusPath(cwd, ctxName)

	pid, nonce := readDevCtxPIDFile(pidPath)
	if pid == 0 {
		return map[string]interface{}{"running": false}
	}

	ctxMeta, _ := loadDevContext(cwd, ctxName)
	expectedNonce := nonce
	if ctxMeta != nil {
		expectedNonce = ctxMeta.StartedAtNano
	}
	running, _ := isDevCtxProcessAlive(pid, expectedNonce, pidPath)
	if !running {
		return map[string]interface{}{"running": false}
	}

	statusData, statusErr := readDevStatusFile(statusPath)
	if statusErr != nil {
		return buildDevStatusOutput(ctxName, pid, ctxMeta, nil)
	}

	var ds devStatus
	if err := json.Unmarshal(statusData, &ds); err != nil {
		return buildDevStatusOutput(ctxName, pid, ctxMeta, nil)
	}
	return buildDevStatusOutput(ctxName, pid, ctxMeta, &ds)
}

// devStatusOutputReady reports whether a status snapshot represents a live
// loop with a usable device session (build may still be running).
func devStatusOutputReady(out map[string]interface{}) bool {
	if running, _ := out["running"].(bool); !running {
		return false
	}
	sessionID, _ := out["session_id"].(string)
	return strings.TrimSpace(sessionID) != ""
}

func buildDevStatusOutput(ctxName string, pid int, ctxMeta *DevContext, ds *devStatus) map[string]interface{} {
	branchID, branchName := "", ""
	if ctxMeta != nil {
		branchID, branchName = ctxMeta.BranchID, ctxMeta.BranchName
	}
	if ds != nil && ds.BranchID != "" {
		branchID, branchName = ds.BranchID, ds.BranchName
	}

	sessionOwned := true
	if ctxMeta != nil {
		sessionOwned = ctxMeta.SessionOwned
	}

	platform := ""
	sessionID := ""
	viewerURL := ""
	tunnelURL := ""
	deepLinkURL := ""
	transport := ""
	relayID := ""
	buildMode := ""
	profile := ""
	buildDefinitionHash := ""
	state := devContextStateRunning
	deltaCacheWarm := false
	rebuildCount := 0
	remoteJobID := ""
	remoteVersionID := ""
	lastRebuildError := ""
	seededVersion := ""
	installedSeed := false
	var lastRebuild *devRebuildInfo
	var buildStatus *devloop.BuildStatus

	if ctxMeta != nil {
		profile = strings.TrimSpace(ctxMeta.Profile)
		platform = strings.TrimSpace(ctxMeta.Platform)
		sessionID = strings.TrimSpace(ctxMeta.SessionID)
		viewerURL = strings.TrimSpace(ctxMeta.ViewerURL)
		tunnelURL = strings.TrimSpace(ctxMeta.TunnelURL)
		deepLinkURL = strings.TrimSpace(ctxMeta.DeepLinkURL)
		transport = strings.TrimSpace(ctxMeta.Transport)
		relayID = strings.TrimSpace(ctxMeta.RelayID)
		if strings.TrimSpace(ctxMeta.State) != "" {
			state = ctxMeta.State
		}
	}

	if ds != nil {
		if strings.TrimSpace(ds.Profile) != "" {
			profile = strings.TrimSpace(ds.Profile)
		}
		if strings.TrimSpace(ds.BuildDefinitionHash) != "" {
			buildDefinitionHash = strings.TrimSpace(ds.BuildDefinitionHash)
		}
		if strings.TrimSpace(ds.Platform) != "" {
			platform = strings.TrimSpace(ds.Platform)
		}
		if strings.TrimSpace(ds.SessionID) != "" {
			sessionID = strings.TrimSpace(ds.SessionID)
		}
		if strings.TrimSpace(ds.ViewerURL) != "" {
			viewerURL = strings.TrimSpace(ds.ViewerURL)
		}
		if strings.TrimSpace(ds.TunnelURL) != "" {
			tunnelURL = strings.TrimSpace(ds.TunnelURL)
		}
		if strings.TrimSpace(ds.DeepLinkURL) != "" {
			deepLinkURL = strings.TrimSpace(ds.DeepLinkURL)
		}
		if strings.TrimSpace(ds.Transport) != "" {
			transport = strings.TrimSpace(ds.Transport)
		}
		if strings.TrimSpace(ds.RelayID) != "" {
			relayID = strings.TrimSpace(ds.RelayID)
		}
		if strings.TrimSpace(ds.BuildMode) != "" {
			buildMode = strings.TrimSpace(ds.BuildMode)
		}
		if strings.TrimSpace(ds.State) != "" {
			state = ds.State
		}
		deltaCacheWarm = ds.DeltaCacheWarm
		rebuildCount = ds.RebuildCount
		seededVersion = strings.TrimSpace(ds.SeededVersion)
		installedSeed = ds.InstalledSeed
		lastRebuild = ds.LastRebuild
		buildStatus = ds.Build
		if lastRebuild != nil {
			remoteJobID = strings.TrimSpace(lastRebuild.RemoteJobID)
			remoteVersionID = strings.TrimSpace(lastRebuild.RemoteVersionID)
			lastRebuildError = strings.TrimSpace(lastRebuild.Error)
		}
		if buildStatus != nil && buildStatus.SeededVersion == "" {
			buildStatus.SeededVersion = seededVersion
		}
	}

	output := map[string]interface{}{
		"running":                  true,
		"pid":                      pid,
		"context":                  ctxName,
		"profile":                  profile,
		"build_profile":            profile,
		"platform":                 platform,
		"build_definition_hash":    buildDefinitionHash,
		"session_id":               sessionID,
		"session_owned":            sessionOwned,
		"viewer_url":               viewerURL,
		"tunnel_url":               tunnelURL,
		"deep_link_url":            deepLinkURL,
		"transport":                transport,
		"relay_id":                 relayID,
		"build_mode":               buildMode,
		"state":                    state,
		"delta_cache_warm":         deltaCacheWarm,
		"rebuild_count":            rebuildCount,
		"remote_job_id":            remoteJobID,
		"remote_build_version_id":  remoteVersionID,
		"last_rebuild_error":       lastRebuildError,
		"last_rebuild_status":      safeLastRebuildField(lastRebuild, "status"),
		"last_rebuild_duration_ms": safeLastRebuildDuration(lastRebuild),
		"last_rebuild":             lastRebuild,
		"auth_bypass":              devStatusAuthBypass(ds),
		"seeded_version":           seededVersion,
		"branch_id":                branchID,
		"branch_name":              branchName,
		"installed_seed":           installedSeed,
		"build":                    buildStatus,
	}
	if ds != nil && ds.BillingNotice != nil {
		output["billing_notice"] = ds.BillingNotice
	}
	if ds != nil && ds.SessionProfile != "" {
		output["session_profile"] = ds.SessionProfile
	}
	return output
}

func devStatusAuthBypass(ds *devStatus) *authBypassStatus {
	if ds == nil {
		return nil
	}
	return ds.AuthBypass
}

func safeLastRebuildField(rb *devRebuildInfo, field string) string {
	if rb == nil {
		return ""
	}
	switch field {
	case "status":
		return rb.Status
	default:
		return ""
	}
}

func safeLastRebuildDuration(rb *devRebuildInfo) int64 {
	if rb == nil {
		return 0
	}
	return rb.DurationMs
}
