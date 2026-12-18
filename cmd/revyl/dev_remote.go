package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/build"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/devloop"
	"github.com/revyl/cli/internal/sigutil"
	"github.com/revyl/cli/internal/ui"
)

type remoteDevBuildResult struct {
	jobID     string
	versionID string
	version   string
	duration  time.Duration
}

// remoteDevInstaller installs an artifact onto a specific device session.
type remoteDevInstaller interface {
	InstallAppForSession(
		ctx context.Context,
		index int,
		req devicesession.DeviceInstallRequest,
	) (*devicesession.WorkerActionResponse, error)
}

// remoteDevBuildDetailResolver resolves a completed remote build artifact.
type remoteDevBuildDetailResolver interface {
	GetBuildVersionDownloadURL(ctx context.Context, versionID string) (*api.BuildVersionDetail, error)
}

// remoteDevInstallLauncher installs and launches an app on a device session.
type remoteDevInstallLauncher interface {
	remoteDevInstaller
	workerSessionRequester
}

func validateRemoteDevStartFlags() error {
	if devStartNoBuild {
		return fmt.Errorf("use either --remote or --no-build, not both")
	}
	if strings.TrimSpace(devStartTunnelURL) != "" {
		return fmt.Errorf("use either --remote or --tunnel, not both")
	}
	// --build-version-id is allowed with --remote: it names the build to seed
	// (install immediately) while the fresh source builds remotely.
	return nil
}

// seedRequested reports whether the remote dev loop should install an existing
// build immediately (before the fresh remote build lands). Seeding is opt-in:
// either --seed-latest (latest build in the selected branch) or an
// explicit --build-version-id (that specific build) turns it on.
func seedRequested() bool {
	return devStartSeedLatest || strings.TrimSpace(devStartBuildVerID) != ""
}

// runDevRemoteRebuildOnly starts a native dev loop where all builds run on
// Revyl's remote build runner and the active device session only handles
// install, launch, streaming, and interaction.
func runDevRemoteRebuildOnly(cmd *cobra.Command, invocation projectDevInvocation, apiKey, ctxName string) error {
	if err := validateRemoteDevStartFlags(); err != nil {
		return err
	}
	cwd := invocation.ProjectRoot
	platformKey := invocation.Platform
	devicePlatform := invocation.Platform
	if strings.TrimSpace(invocation.AppID) == "" {
		return fmt.Errorf("app_id is required for remote development profile %s/%s", invocation.Profile, invocation.Platform)
	}

	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)

	computer := resolveDevComputerTarget(cmd)
	ctxName, err := resolveDevStartContextName(cwd, getDevContextFlag(cmd), devicePlatform)
	if err != nil {
		return err
	}
	if running, err := printIfDevStartContextAlreadyRunning(cwd, ctxName, invocation, computer.SessionID); err != nil {
		return err
	} else if running {
		return nil
	}

	timeout := devIdleTimeoutSeconds(cmd, invocation)

	openBrowser := effectiveDevOpenBrowser(cmd, invocation.ConfigPath)

	ui.PrintBanner(version)
	ui.Println()
	ui.PrintInfo("Remote dev loop (%s / %s/%s)", invocation.Recipe.Framework, invocation.Profile, invocation.Platform)
	ui.PrintDim("Builds run on a Revyl build runner; this session keeps the device session alive.")
	ui.Println()

	appID := strings.TrimSpace(invocation.AppID)
	buildCaches := append([]config.BuildCache(nil), invocation.Recipe.Caches...)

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

	// Kick off the remote build (package + upload + enqueue) concurrently with
	// device boot + optional seed install so time-to-app-open is not gated on
	// the source upload. Validate any reusable session first so rejected launch
	// settings never enqueue a build.
	triggerCh := make(chan remoteDevBuildTrigger, 1)
	go func() {
		job, triggerErr := triggerRemoteDevBuild(ctx, client, invocation, nil)
		triggerCh <- remoteDevBuildTrigger{job: job, err: triggerErr}
	}()

	startedHere := session == nil
	if session == nil {
		ui.PrintInfo("Starting cloud device session (build continues in background)...")
		startOpts, prepErr := withDevStartLaunchVars(ctx, computer.startOptions(devicesession.StartSessionOptions{
			Platform:    devicePlatform,
			IdleTimeout: time.Duration(timeout) * time.Second,
		}))
		if prepErr != nil {
			return prepErr
		}
		// No app is installed at boot; the post-install launch fires the auth
		// deep link instead of a boot-time app link.
		startOpts.AppLink = ""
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
		Provider:          "remote-xcode",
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

	// Publish the session with the build still running so `revyl dev status`,
	// `--detach`, and the cockpit see it immediately. The build job id is not
	// known yet (the trigger runs concurrently), so it is filled in later.
	statusPath := devCtxStatusPath(cwd, ctxName)
	defer startDevHostedLoop(client, session.SessionID, devHostedStatic{
		Framework:        invocation.Recipe.Framework,
		Platform:         devicePlatform,
		Loop:             devHostedLoopRemoteRebuild,
		RebuildAvailable: true,
	}).stop()
	writeDevStatusRemoteBuildRunning(statusPath, session, viewerURL, devicePlatform, platformKey, "", buildCaches, "", false)
	setDevStatusSelection(statusPath, invocation)
	adoptTriggeredBranch := func(job remoteDevBuildJob) {
		invocation = invocation.withResolvedBranch(job.branchID, "")
		devCtx.BranchID, devCtx.BranchName = invocation.BranchID, invocation.BranchName
		_ = saveDevContext(cwd, devCtx)
		setDevStatusSelection(statusPath, invocation)
	}
	registeredTriggerCh := make(chan remoteDevBuildTrigger, 1)
	go func() {
		trigger := <-triggerCh
		if trigger.err == nil {
			setDevStatusRemoteJobID(statusPath, trigger.job.jobID)
		}
		registeredTriggerCh <- trigger
	}()

	cockpitRebuilds := make(chan struct{}, 1)
	cockpit, cockpitErr := startDevCockpitForContext(ctx, cwd, ctxName, viewerURL, true, cockpitRebuilds, stopper.RequestStop)
	cockpitURL := ""
	if cockpitErr != nil {
		ui.PrintWarning("Local cockpit unavailable: %v", cockpitErr)
	} else {
		cockpitURL = cockpit.URL
		defer cockpit.Close(context.Background())
	}

	ui.Println()
	if startedHere {
		reportDeviceReadiness(cmd, session, "Device ready — remote build in progress")
	} else {
		ui.PrintSuccess("Reusing the existing device session — remote build in progress")
	}
	printDevBrowserLinks(cockpitURL, viewerURL)
	ui.PrintDim("Watch the build: revyl dev logs --build --follow")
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

	// Seed an existing build immediately (opt-in) so the app is interactive and
	// authenticated within seconds while the fresh source builds remotely. The
	// bundle id from the seed is reused for the later hot-swap.
	bundleID := ""
	if seedRequested() && invocation.branchAwaitsFirstUpload() {
		ui.PrintInfo("No existing build to seed; device stays on the home screen until the fresh build lands.")
	} else if seedRequested() {
		seededBundleID, seededVersion, seedErr := seedLatestDevBuild(
			ctx, client, deviceMgr, session, devicePlatform, appID,
			strings.TrimSpace(devStartBuildVerID), devBuildSelection(invocation),
		)
		if seedErr != nil {
			if stopper.IsUserCanceled(seedErr) {
				return nil
			}
			if errors.As(seedErr, new(*sessionProfileFirstLaunchError)) {
				return seedErr
			}
			ui.PrintWarning("Seed install skipped: %v", seedErr)
		} else if seededBundleID != "" {
			bundleID = seededBundleID
			setDevStatusSeedInstalled(statusPath, seededVersion)
			ui.PrintSuccess("Seeded build on device (%s) — hot-swap when the fresh build lands", seededVersion)
		} else {
			ui.PrintInfo("No existing build to seed; device stays on the home screen until the fresh build lands.")
		}
	}

	// Join the concurrent build trigger, then wait for it to complete and
	// install + launch (hot-swap). A failed initial build keeps the simulator
	// alive so a fix + rebuild reuses this device (a seeded build stays on
	// screen in the meantime).
	trigger := <-registeredTriggerCh
	if trigger.err != nil {
		if stopper.IsUserCanceled(trigger.err) {
			return nil
		}
		failResult := devRebuildResult{
			buildMode: "remote",
			buildErr:  trigger.err,
		}
		writeDevStatus(statusPath, session, viewerURL, "", "", "", devicePlatform, 0, false, failResult)
		ui.PrintWarning("Failed to start remote build: %v", trigger.err)
		ui.PrintInfo("Device session stays alive — fix the issue and trigger a rebuild.")
	} else {
		buildJob := trigger.job
		adoptTriggeredBranch(buildJob)
		progressSink := newDevStatusRemoteBuildProgressSink(statusPath)
		remoteBuild, buildErr := waitRemoteDevBuild(ctx, client, buildJob, cwd, progressSink)
		if buildErr != nil {
			if stopper.IsUserCanceled(buildErr) {
				return nil
			}
			failResult := devRebuildResult{
				buildMode:   "remote",
				buildErr:    buildErr,
				elapsed:     time.Since(buildJob.started),
				remoteJobID: buildJob.jobID,
			}
			writeDevStatus(statusPath, session, viewerURL, "", "", "", devicePlatform, 0, false, failResult)
			ui.PrintWarning("Initial remote build failed: %v", buildErr)
			ui.PrintInfo("Device session stays alive — fix the issue and trigger a rebuild.")
		} else {
			installErr := installAndLaunchRemoteDevBuild(
				ctx,
				client,
				deviceMgr,
				session,
				devicePlatform,
				remoteBuild,
				&bundleID,
				statusPath,
				viewerURL,
				progressSink,
			)
			if installErr != nil {
				if stopper.IsUserCanceled(installErr) {
					return nil
				}
				if errors.As(installErr, new(*sessionProfileFirstLaunchError)) {
					return installErr
				}
				ui.PrintWarning("%v", installErr)
				ui.PrintInfo("Device session stays alive — fix the issue and trigger a rebuild.")
			}
		}
	}

	stdinKeys, restoreTerminal, keybindsEnabled := readStdinKeys(ctx, stopper.RequestStop)
	defer restoreTerminal()
	ticker := time.NewTicker(defaultDevSessionPollInterval)
	defer ticker.Stop()

	printRebuildLoopControls(keybindsEnabled, false)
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
		rebuildStart := time.Now()
		result := devRebuildResult{buildMode: "remote"}

		// Publish "running" before any work so `revyl dev status` and
		// `rebuild --wait` never see the prior rebuild's result as current.
		writeDevStatusRebuildStarted(statusPath, session, viewerURL, "", "", "", devicePlatform, rebuildCount, false, platformKey)
		progressSink := newDevStatusRemoteBuildProgressSink(statusPath)

		buildJob, buildErr := triggerRemoteDevBuild(ctx, client, invocation, progressSink)
		if buildErr == nil {
			adoptTriggeredBranch(buildJob)
			// Surface the live job id while the runner builds.
			setDevStatusRemoteJobID(statusPath, buildJob.jobID)
			var remoteBuild remoteDevBuildResult
			remoteBuild, buildErr = waitRemoteDevBuild(ctx, client, buildJob, cwd, progressSink)
			if buildErr == nil {
				result.remoteJobID = remoteBuild.jobID
				result.remoteVersionID = remoteBuild.versionID
				result.remoteVersion = remoteBuild.version
				result.buildDuration = remoteBuild.duration
			} else {
				result.remoteJobID = buildJob.jobID
			}
		}
		if buildErr != nil {
			if stopper.IsUserCanceled(buildErr) {
				return nil
			}
			result.buildErr = buildErr
			result.elapsed = time.Since(rebuildStart)
			writeDevStatus(statusPath, session, viewerURL, "", "", "", devicePlatform, rebuildCount, false, result)
			ui.PrintWarning("Remote rebuild failed: %v", buildErr)
			printRebuildLoopControls(keybindsEnabled, true)
			continue
		}
		remoteBuild := remoteDevBuildResult{
			jobID:     result.remoteJobID,
			versionID: result.remoteVersionID,
			version:   result.remoteVersion,
			duration:  result.buildDuration,
		}

		buildDetail, detailErr := client.GetBuildVersionDownloadURL(ctx, remoteBuild.versionID)
		if detailErr != nil {
			if stopper.IsUserCanceled(detailErr) {
				return nil
			}
			result.pushErr = fmt.Errorf("could not resolve remote build download URL: %w", detailErr)
			result.elapsed = time.Since(rebuildStart)
			writeDevStatus(statusPath, session, viewerURL, "", "", "", devicePlatform, rebuildCount, false, result)
			ui.PrintWarning("Remote rebuild failed: %v", result.pushErr)
			printRebuildLoopControls(keybindsEnabled, true)
			continue
		}

		publishRemoteDevBuildProgress(progressSink, remoteDevBuildProgress{
			State: devloop.BuildStateInstalling, Phase: "device_install", Message: "Installing remote build on device",
		})
		var installedBundleID string
		var installDuration time.Duration
		var installErr error
		if clean {
			installStart := time.Now()
			var outcome *devicesession.CleanInstallOutcome
			outcome, installErr = deviceMgr.CleanInstallOnSession(ctx, session, bundleID, func() (string, error) {
				var err error
				installedBundleID, _, err = installRemoteDevBuild(ctx, deviceMgr, session, buildDetail, bundleID)
				return installedBundleID, err
			})
			installDuration = time.Since(installStart)
			if installErr == nil {
				appendDevStatusRebuildLog(statusPath, newDevRebuildLog("info", "Clean install: app data reset ("+outcome.Method+")"), 16)
			}
		} else {
			installedBundleID, installDuration, installErr = installRemoteDevBuild(ctx, deviceMgr, session, buildDetail, bundleID)
		}
		result.pushDuration = installDuration
		if installErr != nil {
			if stopper.IsUserCanceled(installErr) {
				return nil
			}
			result.pushErr = installErr
			result.elapsed = time.Since(rebuildStart)
			writeDevStatus(statusPath, session, viewerURL, "", "", "", devicePlatform, rebuildCount, false, result)
			ui.PrintWarning("Install failed: %v", installErr)
			printRebuildLoopControls(keybindsEnabled, true)
			continue
		}
		if installedBundleID != "" {
			bundleID = installedBundleID
			result.newBundleID = installedBundleID
		}

		publishRemoteDevBuildProgress(progressSink, remoteDevBuildProgress{
			State: devloop.BuildStateLaunching, Phase: "app_launch", Message: "Launching rebuilt app",
		})
		if err := tryLaunchInstalledApp(ctx, deviceMgr, session, devicePlatform, bundleID, "", ""); err != nil {
			return err
		}
		result.elapsed = time.Since(rebuildStart)
		writeDevStatus(statusPath, session, viewerURL, "", "", "", devicePlatform, rebuildCount, false, result)

		if drainStdinKeys(stdinKeys) {
			stopper.RequestStop()
			return nil
		}

		ui.PrintSuccess("Remote rebuilt + reinstalled (%s) - build: %s, device update: %s",
			formatProgressDuration(result.elapsed),
			formatProgressDuration(result.buildDuration),
			formatProgressDuration(result.pushDuration),
		)
		ui.Println()
		printRebuildLoopControls(keybindsEnabled, false)
	}
}

// remoteDevBuildJob identifies a triggered remote build that has not
// completed yet.
type remoteDevBuildJob struct {
	jobID string
	// branchID is the branch the build uploads to, resolved when the job was
	// accepted; a branch named for the first time is created then.
	branchID string
	started  time.Time
}

// remoteDevBuildProgress describes one remote build phase published to status consumers.
type remoteDevBuildProgress struct {
	State   devloop.BuildState
	Phase   string
	Message string
}

// remoteDevBuildProgressSink receives typed remote build progress.
type remoteDevBuildProgressSink func(remoteDevBuildProgress)

// newDevStatusRemoteBuildProgressSink returns a sink that atomically updates dev status.
//
// Parameters:
//   - statusPath: Dev status snapshot to update.
//
// Returns:
//   - remoteDevBuildProgressSink: Sink that persists typed progress.
func newDevStatusRemoteBuildProgressSink(statusPath privateRuntimePath) remoteDevBuildProgressSink {
	return func(progress remoteDevBuildProgress) {
		setDevStatusBuildProgress(statusPath, progress.State, progress.Phase, progress.Message)
	}
}

// publishRemoteDevBuildProgress delivers one update when a sink is configured.
//
// Parameters:
//   - sink: Optional progress destination.
//   - progress: Typed remote build update.
func publishRemoteDevBuildProgress(sink remoteDevBuildProgressSink, progress remoteDevBuildProgress) {
	if sink != nil {
		sink(progress)
	}
}

// remoteDevBuildTrigger carries the result of an asynchronous
// triggerRemoteDevBuild call back to the dev loop, so the build can be
// packaged and enqueued concurrently with device boot and seed install.
type remoteDevBuildTrigger struct {
	job remoteDevBuildJob
	err error
}

// seedLatestDevBuild installs an existing build on the session's device
// immediately so the app is interactive (and, with auth bypass configured,
// authenticated) within seconds while the fresh source builds remotely.
//
// Parameters:
//   - explicitVersionID: a specific build version to seed; when empty the
//     selected branch policy is resolved.
//
// Returns the installed bundle id and a human-readable version label, or
// ("", "", nil) when there is no existing build to seed (a clean no-op so the
// loop falls back to the blank-device experience). A non-nil error means the
// resolve or install failed and should be surfaced as a warning.
func seedLatestDevBuild(
	ctx context.Context,
	client *api.Client,
	deviceMgr *devicesession.DeviceSessionManager,
	session *devicesession.DeviceSession,
	devicePlatform string,
	appID string,
	explicitVersionID string,
	selections ...api.BuildSelection,
) (string, string, error) {
	selection := api.BuildSelection{Mode: "latest", BuildID: strings.TrimSpace(explicitVersionID)}
	if len(selections) > 0 {
		selection = selections[0]
	}
	if selection.BuildID != "" {
		selection.Mode = "pinned"
	}
	buildDetail, err := client.ResolveBuildSelection(ctx, appID, selection)
	if errors.Is(err, api.ErrBranchHasNoBuilds) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("could not resolve seed build: %w", err)
	}
	ui.PrintInfo("Seeding selected branch build on device...")

	bundleID := strings.TrimSpace(buildDetail.PackageName)
	installedBundleID, _, err := installRemoteDevBuild(ctx, deviceMgr, session, buildDetail, bundleID)
	if err != nil {
		return "", "", err
	}
	if installedBundleID != "" {
		bundleID = installedBundleID
	}

	// Launch fires the auth bypass deep link (fireAuthBypassAfterLaunch) so the
	// seeded app lands authenticated without waiting on the fresh build.
	if err := tryLaunchInstalledApp(ctx, deviceMgr, session, devicePlatform, bundleID, "", ""); err != nil {
		return "", "", err
	}

	return bundleID, strings.TrimSpace(buildDetail.Version), nil
}

// triggerRemoteDevBuild packages the working tree, uploads it, and enqueues a
// remote build. It returns as soon as the job is accepted so the caller can do
// other work (e.g. boot a device) while the runner builds.
//
// Parameters:
//   - ctx: Remote build cancellation context.
//   - client: Revyl API client.
//   - platCfg: Selected remote build platform configuration.
//   - buildCaches: Cache configuration sent to the remote runner.
//   - platformKey: Project build-platform key.
//   - devicePlatform: Device platform targeted by the artifact.
//   - appID: Revyl app identifier.
//   - cwd: Working tree to package.
//   - progressSink: Optional typed progress destination.
//
// Returns:
//   - remoteDevBuildJob: Accepted remote job metadata.
//   - error: Packaging, upload, validation, or admission failure.
func triggerRemoteDevBuild(
	ctx context.Context,
	client *api.Client,
	invocation projectDevInvocation,
	progressSink remoteDevBuildProgressSink,
) (remoteDevBuildJob, error) {
	start := time.Now()
	parsedAppID, err := uuid.Parse(strings.TrimSpace(invocation.AppID))
	if err != nil {
		return remoteDevBuildJob{}, fmt.Errorf("app id must be a valid UUID: %w", err)
	}
	ui.Println()
	ui.PrintInfo("Remote building %s/%s...", invocation.Profile, invocation.Platform)
	ui.PrintInfo("Packaging current working tree...")
	includeGit := includeGitInSourceArchive(invocation.Recipe.Env)
	archiveRoot := invocation.ProjectRoot
	if includeGit {
		archiveRoot = invocation.WorktreeRoot
		if archiveRoot == "" {
			return remoteDevBuildJob{}, fmt.Errorf("REVYL_INCLUDE_GIT requires a Git worktree")
		}
	} else {
		ui.PrintDim("  Run from the app subdirectory when using a large monorepo.")
	}
	publishRemoteDevBuildProgress(progressSink, remoteDevBuildProgress{
		State: devloop.BuildStatePreparing, Phase: "packaging", Message: "Packaging current working tree",
	})

	headBeforePackaging := committedArchiveHead(ctx, archiveRoot, true, includeGit)
	archivePath, err := packageWorkingTree(ctx, archiveRoot, invocation.ProjectRoot, includeGit, includeGit)
	if err != nil {
		return remoteDevBuildJob{}, fmt.Errorf("failed to package current working tree: %w", err)
	}
	defer os.Remove(archivePath)
	var sourceCommitSHA string
	if headBeforePackaging != "" && committedArchiveHead(ctx, archiveRoot, true, includeGit) == headBeforePackaging {
		sourceCommitSHA = headBeforePackaging
	}

	archiveInfo, err := os.Stat(archivePath)
	if err != nil {
		return remoteDevBuildJob{}, fmt.Errorf("failed to stat source archive: %w", err)
	}
	sizeMB := float64(archiveInfo.Size()) / (1024 * 1024)
	ui.PrintDim("  Source snapshot: %.1f MB", sizeMB)
	if sizeMB > maxSourceArchiveMB {
		return remoteDevBuildJob{}, sourceArchiveTooLargeError(archivePath, sizeMB)
	}

	publishRemoteDevBuildProgress(progressSink, remoteDevBuildProgress{
		State: devloop.BuildStatePreparing, Phase: "uploading", Message: "Uploading source snapshot",
	})
	uploadResp, err := client.GetRemoteBuildUploadURL(ctx, parsedAppID, "source.tar.gz", archiveInfo.Size())
	if err != nil {
		return remoteDevBuildJob{}, fmt.Errorf("failed to get remote build upload URL: %w", err)
	}

	var uploadFields map[string]string
	if uploadResp.UploadFields != nil {
		uploadFields = *uploadResp.UploadFields
	}
	if err := client.UploadFileToPresignedPost(ctx, uploadResp.UploadUrl, uploadFields, archivePath); err != nil {
		return remoteDevBuildJob{}, fmt.Errorf("failed to upload source snapshot: %w", err)
	}

	versionStr := build.GenerateVersionStringForWorkDir(invocation.ProjectRoot)
	triggerReq, err := remoteDevTriggerRequestFromProject(parsedAppID, uploadResp.SourceKey, sourceCommitSHA, versionStr, invocation)
	if err != nil {
		return remoteDevBuildJob{}, err
	}
	publishRemoteDevBuildProgress(progressSink, remoteDevBuildProgress{
		State: devloop.BuildStatePreparing, Phase: "admission", Message: "Submitting remote build",
	})
	triggerResp, err := client.TriggerRemoteBuild(ctx, triggerReq, invocation.Recipe.TimeoutSeconds)
	if err != nil {
		return remoteDevBuildJob{}, fmt.Errorf("failed to trigger remote build: %w", err)
	}

	job := remoteDevBuildJob{jobID: triggerResp.BuildJobId, started: start}
	if triggerResp.BranchId != nil {
		job.branchID = triggerResp.BranchId.String()
	}
	return job, nil
}

// waitRemoteDevBuild blocks until a triggered remote build completes and
// resolves its build version.
//
// Parameters:
//   - ctx: Remote build cancellation context.
//   - client: Revyl API client.
//   - job: Accepted remote job metadata.
//   - cwd: Packaged working directory.
//   - progressSink: Optional typed progress destination.
//
// Returns:
//   - remoteDevBuildResult: Terminal job and version metadata.
//   - error: Polling or terminal remote build failure.
func waitRemoteDevBuild(
	ctx context.Context,
	client *api.Client,
	job remoteDevBuildJob,
	cwd string,
	progressSink remoteDevBuildProgressSink,
) (remoteDevBuildResult, error) {
	status, err := pollRemoteBuildStatusResultWithProgress(ctx, client, job.jobID, false, ui.IsQuietMode(), progressSink)
	if err != nil {
		return remoteDevBuildResult{jobID: job.jobID, duration: time.Since(job.started)}, err
	}
	if status.VersionId == nil || strings.TrimSpace(*status.VersionId) == "" {
		return remoteDevBuildResult{jobID: job.jobID, duration: time.Since(job.started)}, fmt.Errorf("remote build succeeded but returned no build version ID")
	}
	version := ""
	if status.Version != nil {
		version = strings.TrimSpace(*status.Version)
	}

	return remoteDevBuildResult{
		jobID:     job.jobID,
		versionID: strings.TrimSpace(*status.VersionId),
		version:   version,
		duration:  time.Since(job.started),
	}, nil
}

func runRemoteDevBuild(
	ctx context.Context,
	client *api.Client,
	platCfg config.BuildPlatform,
	buildCaches []config.BuildCache,
	platformKey string,
	devicePlatform string,
	appID string,
	cwd string,
) (remoteDevBuildResult, error) {
	framework := "xcode"
	if devicePlatform == "android" {
		framework = "gradle"
	}
	invocation := projectDevInvocation{
		ProjectRoot: cwd,
		Platform:    devicePlatform,
		AppID:       appID,
		Recipe: config.EffectiveBuildRecipe{
			BuildCommands: config.CommandStepItems(platCfg.BuildCommands()), SetupCommands: config.CommandStepItems([]string{strings.TrimSpace(platCfg.Setup)}),
			OutputPath: &platCfg.Output, Framework: framework, Caches: buildCaches,
		},
	}
	job, err := triggerRemoteDevBuild(ctx, client, invocation, nil)
	if err != nil {
		return remoteDevBuildResult{}, err
	}
	return waitRemoteDevBuild(ctx, client, job, cwd, nil)
}

func remoteDevTriggerRequestFromProject(
	appID uuid.UUID,
	sourceKey string,
	sourceCommitSHA string,
	version string,
	invocation projectDevInvocation,
) (*api.RemoteBuildRequest, error) {
	source, err := remoteBuildRequestSource(nil, sourceKey, "", sourceCommitSHA)
	if err != nil {
		return nil, err
	}
	resolved := remoteBuildPlatformConfigFromProject(projectBuildInvocationFromDev(invocation))
	if includeGitInSourceArchive(resolved.Env) {
		resolved.SourceSubdir = invocation.Recipe.ExecutionDirectory
	}
	recipe, err := remoteBuildRecipeFromResolved(appID, resolved)
	if err != nil {
		return nil, err
	}
	request := &api.RemoteBuildRequest{
		Source: source, Recipe: &recipe,
		Version:             stringPtrOrNil(version),
		BuildDefinitionHash: stringPtrOrNil(invocation.BuildDefinitionHash),
	}
	branchID, branchName, gitBranchName := invocation.uploadDestination()
	if branchID != "" {
		parsedBranchID, err := uuid.Parse(branchID)
		if err != nil {
			return nil, fmt.Errorf("invalid development branch ID: %w", err)
		}
		request.BranchId = &parsedBranchID
	}
	request.BranchName, request.GitBranchName = stringPtrOrNil(branchName), stringPtrOrNil(gitBranchName)
	return request, nil
}

// writeDevStatusRemoteBuildRunning publishes a live session whose initial
// remote build is still running, so status consumers (agents, cockpit,
// --detach handshakes) can see the device and the build job immediately.
func writeDevStatusRemoteBuildRunning(
	statusPath privateRuntimePath,
	session *devicesession.DeviceSession,
	viewerURL string,
	platform string,
	platformKey string,
	buildJobID string,
	caches []config.BuildCache,
	seededVersion string,
	installedSeed bool,
) {
	buildJobID = strings.TrimSpace(buildJobID)
	runningMsg := fmt.Sprintf("Remote build running for %s", platformKey)
	if buildJobID != "" {
		runningMsg = fmt.Sprintf("%s (job %s)", runningMsg, buildJobID)
	}
	logs := []devRebuildLogEntry{
		newDevRebuildLog("info", runningMsg),
	}
	if installedSeed {
		logs = append(logs, newDevRebuildLog("info", fmt.Sprintf("Seeded existing build %s on device; hot-swap pending", strings.TrimSpace(seededVersion))))
	}
	for _, cache := range caches {
		logs = append(logs, newDevRebuildLog("info", fmt.Sprintf("Cache configured: %s (%s)", cache.Key, strings.Join(cache.Paths, ", "))))
	}
	buildState := devloop.BuildStatePreparing
	if buildJobID != "" {
		buildState = devloop.BuildStateBuilding
	}
	ds := devStatus{
		State:         "building",
		PID:           os.Getpid(),
		Platform:      strings.TrimSpace(platform),
		BuildMode:     "remote",
		ViewerURL:     strings.TrimSpace(viewerURL),
		RebuildCount:  0,
		SeededVersion: strings.TrimSpace(seededVersion),
		InstalledSeed: installedSeed,
		Build: &devloop.BuildStatus{
			State:         buildState,
			RemoteJobID:   buildJobID,
			SeededVersion: strings.TrimSpace(seededVersion),
		},
		LastRebuild: &devRebuildInfo{
			StartedAt:   time.Now().UTC().Format(time.RFC3339Nano),
			Seq:         0,
			Status:      "running",
			PushMode:    "pending",
			RemoteJobID: buildJobID,
			BuildErrors: []build.BuildError{},
			Logs:        logs,
		},
	}
	if session != nil {
		ds.SessionID = session.SessionID
	}
	writeDevStatusSnapshot(statusPath, ds)
}

// installAndLaunchRemoteDevBuild installs and launches a completed remote build.
//
// Parameters:
//   - ctx: Context controlling artifact resolution and device operations.
//   - resolver: Client used to resolve the completed build artifact.
//   - deviceMgr: Device operations used to install and launch the artifact.
//   - session: Device session receiving the artifact.
//   - devicePlatform: Normalized target platform.
//   - remoteBuild: Completed remote build metadata.
//   - bundleID: App identifier updated from artifact or install metadata.
//   - statusPath: Dev status snapshot updated on completion or failure.
//   - viewerURL: Device viewer URL retained in the status snapshot.
//   - progressSink: Optional destination for install and launch transitions.
//
// Returns:
//   - error: Artifact resolution or installation failure.
func installAndLaunchRemoteDevBuild(
	ctx context.Context,
	resolver remoteDevBuildDetailResolver,
	deviceMgr remoteDevInstallLauncher,
	session *devicesession.DeviceSession,
	devicePlatform string,
	remoteBuild remoteDevBuildResult,
	bundleID *string,
	statusPath privateRuntimePath,
	viewerURL string,
	progressSink remoteDevBuildProgressSink,
) error {
	buildDetail, err := resolver.GetBuildVersionDownloadURL(ctx, remoteBuild.versionID)
	if err != nil {
		writeDevStatus(statusPath, session, viewerURL, "", "", "", devicePlatform, 0, false, devRebuildResult{
			buildMode:   "remote",
			pushErr:     err,
			elapsed:     remoteBuild.duration,
			remoteJobID: remoteBuild.jobID,
		})
		return fmt.Errorf("could not resolve remote build download URL: %w", err)
	}
	if *bundleID == "" {
		*bundleID = strings.TrimSpace(buildDetail.PackageName)
	}

	publishRemoteDevBuildProgress(progressSink, remoteDevBuildProgress{
		State: devloop.BuildStateInstalling, Phase: "device_install", Message: "Installing remote build on device",
	})
	installedBundleID, installDuration, err := installRemoteDevBuild(ctx, deviceMgr, session, buildDetail, *bundleID)
	if err != nil {
		writeDevStatus(statusPath, session, viewerURL, "", "", "", devicePlatform, 0, false, devRebuildResult{
			buildMode:   "remote",
			pushErr:     err,
			elapsed:     remoteBuild.duration + installDuration,
			remoteJobID: remoteBuild.jobID,
		})
		return err
	}
	if installedBundleID != "" {
		*bundleID = installedBundleID
	}
	publishRemoteDevBuildProgress(progressSink, remoteDevBuildProgress{
		State: devloop.BuildStateLaunching, Phase: "app_launch", Message: "Launching remote build",
	})
	if err := tryLaunchInstalledApp(ctx, deviceMgr, session, devicePlatform, *bundleID, "", ""); err != nil {
		writeDevStatus(statusPath, session, viewerURL, "", "", "", devicePlatform, 0, false, devRebuildResult{
			buildMode:   "remote",
			pushErr:     err,
			elapsed:     remoteBuild.duration + installDuration,
			remoteJobID: remoteBuild.jobID,
		})
		return err
	}

	writeDevStatus(statusPath, session, viewerURL, "", "", "", devicePlatform, 0, false, devRebuildResult{
		buildMode:       "remote",
		buildDuration:   remoteBuild.duration,
		pushDuration:    installDuration,
		elapsed:         remoteBuild.duration + installDuration,
		newBundleID:     *bundleID,
		remoteJobID:     remoteBuild.jobID,
		remoteVersionID: remoteBuild.versionID,
		remoteVersion:   remoteBuild.version,
	})

	ui.Println()
	ui.PrintSuccess("Remote dev loop ready")
	ui.PrintInfo("Installed remote build: %s", strings.TrimSpace(buildDetail.Version))
	if identifier := formatInstalledAppIdentifier(devicePlatform, *bundleID); identifier != "" {
		ui.PrintInfo("Installed app: %s", identifier)
	}
	ui.Println()
	return nil
}

func remoteDevTriggerRequest(appID uuid.UUID, sourceKey, platform, version string, platCfg config.BuildPlatform, buildCaches []config.BuildCache) (*api.RemoteBuildRequest, error) {
	source, err := remoteBuildRequestSource(nil, sourceKey, "", "")
	if err != nil {
		return nil, err
	}
	resolved := remoteBuildPlatformConfig{
		Platform: platform,
		Setup:    strings.TrimSpace(platCfg.Setup),
		Commands: config.CommandStepItems(platCfg.BuildCommands()),
		Output:   strings.TrimSpace(platCfg.Output),
		Image:    strings.TrimSpace(platCfg.Image),
		Scheme:   strings.TrimSpace(platCfg.Scheme),
		Env:      platCfg.Env,
		Caches:   buildCaches,
	}
	recipe, err := remoteBuildRecipeFromResolved(appID, resolved)
	if err != nil {
		return nil, err
	}
	return &api.RemoteBuildRequest{
		Source:  source,
		Recipe:  &recipe,
		Version: stringPtrOrNil(version),
	}, nil
}

func pollRemoteBuildStatusResult(ctx context.Context, client *api.Client, jobID string, jsonMode, quiet bool) (*api.RemoteBuildStatusResponse, error) {
	return pollRemoteBuildStatusResultWithProgress(ctx, client, jobID, jsonMode, quiet, nil)
}

// pollRemoteBuildStatusResultWithProgress waits for a remote build and publishes status transitions.
//
// Parameters:
//   - ctx: Polling cancellation context.
//   - client: Revyl API client.
//   - jobID: Remote build job identifier.
//   - jsonMode: Whether interruption errors should follow JSON-mode semantics.
//   - progressSink: Optional typed progress destination.
//
// Returns:
//   - *api.RemoteBuildStatusResponse: Terminal remote build status.
//   - error: Polling interruption or terminal remote build failure.
func pollRemoteBuildStatusResultWithProgress(
	ctx context.Context,
	client *api.Client,
	jobID string,
	jsonMode, quiet bool,
	progressSink remoteDevBuildProgressSink,
) (*api.RemoteBuildStatusResponse, error) {
	ticker := time.NewTicker(remoteBuildPollInterval)
	defer ticker.Stop()

	lastDisplayKey := ""
	lastProgressKey := ""
	logCursor := "0-0"
	logFormatter := &remoteBuildLogFormatter{}
	startTime := time.Now()
	if !ui.IsDebugMode() {
		ui.StartSpinner("Build queued")
		defer ui.StopSpinner()
	}

	for {
		select {
		case <-ctx.Done():
			if !ui.IsDebugMode() {
				ui.StopSpinner()
			}
			return nil, remoteBuildPollingInterruptedError(jobID, jsonMode)
		case <-ticker.C:
			status, err := client.GetRemoteBuildStatus(ctx, jobID)
			if err != nil {
				ui.PrintDebug("failed to poll remote build status: %v", err)
				continue
			}

			progress := remoteBuildProgressFromStatus(status)
			progressKey := string(progress.State) + "\x00" + progress.Phase
			if progressKey != lastProgressKey {
				publishRemoteDevBuildProgress(progressSink, progress)
				lastProgressKey = progressKey
			}
			displayKey := remoteBuildDisplayKey(status)
			if displayKey != lastDisplayKey {
				if ui.IsDebugMode() {
					elapsed := time.Since(startTime).Round(time.Second)
					ui.PrintInfo("[%s] Remote build status: %s", elapsed, status.Status)
				} else {
					ui.StopSpinner()
					switch status.Status {
					case "queued", "pending":
						ui.StartSpinner("Build queued")
					case "building", "running":
						ui.StartSpinner("Build in progress")
					case "success", "failed", "cancelled", "timeout":
					default:
						ui.StartSpinner("Build " + status.Status)
					}
				}
				lastDisplayKey = displayKey
			}

			if ui.IsDebugMode() {
				logs, err := client.GetRemoteBuildLogs(ctx, jobID, logCursor)
				if err != nil {
					ui.PrintDebug("failed to poll build logs: %v", err)
				} else {
					if logs.Events != nil {
						for _, event := range *logs.Events {
							logFormatter.Print(event)
						}
					}
					if logs.NextCursor != nil && *logs.NextCursor != "" {
						logCursor = *logs.NextCursor
					}
				}
			}

			switch status.Status {
			case "success":
				if !ui.IsDebugMode() {
					ui.StopSpinner()
				}
				if status.VersionId == nil || strings.TrimSpace(*status.VersionId) == "" {
					return status, fmt.Errorf("remote build succeeded but returned no build version ID")
				}
				ui.PrintSuccess("Remote build completed in %s", formatBuildProgressDuration(time.Since(startTime)))
				printRemoteBuildPhaseTimings(status.PhaseTimings)
				return status, nil
			case "failed":
				if !ui.IsDebugMode() {
					ui.StopSpinner()
				}
				printRemoteBuildLogTail(ctx, client, jobID)
				if status.Error != nil && *status.Error != "" {
					return status, fmt.Errorf("remote build failed: %s", *status.Error)
				}
				return status, fmt.Errorf("remote build failed")
			case "cancelled":
				if !ui.IsDebugMode() {
					ui.StopSpinner()
				}
				printRemoteBuildLogTail(ctx, client, jobID)
				if status.Error != nil && *status.Error != "" {
					return status, fmt.Errorf("remote build cancelled: %s", *status.Error)
				}
				return status, fmt.Errorf("remote build cancelled")
			case "timeout":
				if !ui.IsDebugMode() {
					ui.StopSpinner()
				}
				printRemoteBuildLogTail(ctx, client, jobID)
				if status.Error != nil && *status.Error != "" {
					return status, fmt.Errorf("remote build timed out: %s", *status.Error)
				}
				return status, fmt.Errorf("remote build timed out")
			}
		}
	}
}

func remoteBuildDisplayKey(status *api.RemoteBuildStatusResponse) string {
	if status == nil {
		return ""
	}
	state := strings.ToLower(strings.TrimSpace(status.Status))
	return state
}

// remoteBuildProgressFromStatus maps a backend build status to the stable dev lifecycle.
//
// Parameters:
//   - status: Backend remote build status.
//
// Returns:
//   - remoteDevBuildProgress: Stable state, detailed phase, and display message.
func remoteBuildProgressFromStatus(status *api.RemoteBuildStatusResponse) remoteDevBuildProgress {
	if status == nil {
		return remoteDevBuildProgress{}
	}
	phase := strings.TrimSpace(status.Status)
	if status.Phase != nil && strings.TrimSpace(*status.Phase) != "" {
		phase = strings.TrimSpace(*status.Phase)
	}
	progress := remoteDevBuildProgress{
		State:   devloop.BuildStateBuilding,
		Phase:   phase,
		Message: "Remote build " + strings.TrimSpace(status.Status),
	}
	switch strings.ToLower(strings.TrimSpace(status.Status)) {
	case "pending", "queued":
		progress.State = devloop.BuildStateQueued
	case "success":
		progress.State = devloop.BuildStateInstalling
		progress.Message = "Remote build completed"
	case "failed":
		progress.State = devloop.BuildStateFailed
		progress.Message = "Remote build failed"
	case "timeout":
		progress.State = devloop.BuildStateFailed
		progress.Message = "Remote build timed out"
	case "cancelled", "canceled":
		progress.State = devloop.BuildStateCancelled
		progress.Message = "Remote build cancelled"
	}
	return progress
}

func installRemoteDevBuild(
	ctx context.Context,
	deviceMgr remoteDevInstaller,
	session *devicesession.DeviceSession,
	buildDetail *api.BuildVersionDetail,
	bundleID string,
) (string, time.Duration, error) {
	start := time.Now()
	request := devicesession.DeviceInstallRequest{
		AppURL:      strings.TrimSpace(buildDetail.DownloadURL),
		BuildID:     buildDetail.ID,
		BundleID:    strings.TrimSpace(bundleID),
		InstallMode: devicesession.DeviceInstallModeFast,
	}

	ui.PrintInfo("Installing remote build on device...")
	result, err := deviceMgr.InstallAppForSession(ctx, session.Index, request)
	if err != nil {
		return "", time.Since(start), fmt.Errorf("install failed: %w", err)
	}
	if result == nil {
		return "", time.Since(start), fmt.Errorf("install failed: worker returned no result")
	}
	if !result.Success {
		message := strings.TrimSpace(result.Error)
		if message == "" {
			message = "worker reported an unsuccessful install"
		}
		return "", time.Since(start), fmt.Errorf("install failed: %s", message)
	}
	if installedBundleID := strings.TrimSpace(result.BundleID); installedBundleID != "" {
		bundleID = installedBundleID
	}
	return bundleID, time.Since(start), nil
}
