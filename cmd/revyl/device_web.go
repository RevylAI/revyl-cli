package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/billingstatus"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/sessionprofile"
	"github.com/revyl/cli/internal/ui"
	"github.com/spf13/cobra"
)

func parseWebViewport(raw string) (*api.DeviceWebViewport, error) {
	invalid := fmt.Errorf("--viewport must be WIDTH or WIDTHxHEIGHT (width 320–3840, height 240–2160)")
	widthText, heightText, hasHeight := strings.Cut(strings.TrimSpace(raw), "x")
	width, err := strconv.Atoi(widthText)
	if err != nil || width < 320 || width > 3840 {
		return nil, invalid
	}
	viewport := &api.DeviceWebViewport{Width: &width}
	if !hasHeight {
		return viewport, nil
	}
	height, err := strconv.Atoi(heightText)
	if err != nil || height < 240 || height > 2160 {
		return nil, invalid
	}
	viewport.Height = &height
	return viewport, nil
}

func formatWebViewport(viewport api.DeviceWebViewport) string {
	if viewport.Width == nil {
		return "unknown"
	}
	if viewport.Height == nil {
		return strconv.Itoa(*viewport.Width)
	}
	return fmt.Sprintf("%dx%d", *viewport.Width, *viewport.Height)
}

func runWebDeviceStart(cmd *cobra.Command) error {
	for _, name := range []string{"app-url", "app-link", "launch-var", "launch-arg-set", "launch-arg", "no-inherited-launch-vars", "locale", "orientation", "font-size", "bold-text", "display-size", "increase-contrast", "fold-state", "device", "device-model", "os-version", "device-name"} {
		if cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s is not available on platform web", name)
		}
	}
	accessibility, err := webStartAccessibility(cmd)
	if err != nil {
		return err
	}
	appID, _ := cmd.Flags().GetString("app-id")
	app, _ := cmd.Flags().GetString("app")
	if app != "" {
		if appID != "" && appID != app {
			return fmt.Errorf("--app and --app-id must name the same app")
		}
		appID = app
	}
	if strings.TrimSpace(appID) == "" {
		configuredAppID, err := resolveConfiguredWebAppID()
		if err != nil {
			return err
		}
		if configuredAppID != "" {
			appID = configuredAppID
			recordAppliedDefault(cmd, appliedDefault{Flag: "app", Value: appID, Reason: "project_web_profile"})
		}
	}
	buildID, _ := cmd.Flags().GetString("build-version-id")
	webURL, _ := cmd.Flags().GetString("url")
	commit, _ := cmd.Flags().GetString("commit")
	if cmd.Flags().Changed("url") && strings.TrimSpace(webURL) == "" {
		return fmt.Errorf("--url requires a website URL, such as example.com")
	}
	viewportFlag, _ := cmd.Flags().GetString("viewport")
	viewport, err := parseWebViewport(viewportFlag)
	if err != nil {
		return err
	}
	if viewport.Height == nil {
		defaultHeight := 800
		viewport.Height = &defaultHeight
	}
	branchName, _ := cmd.Flags().GetString("branch")
	if cmd.Flags().Changed("branch") && branchName == "" {
		return fmt.Errorf("--branch requires a Revyl branch name")
	}
	buildSelection, _ := cmd.Flags().GetString("build-selection")
	buildSelection, err = resolveCommandAllBranchesSelection(cmd, buildSelection, "branch", "build-version-id", "url")
	if err != nil {
		return err
	}
	computerSessionID := computerSessionIDForStart(cmd)
	var browser api.CognisimSchemasSchemasWebSchemaWebBrowser
	if cmd.Flags().Changed("browser") {
		browserFlag, _ := cmd.Flags().GetString("browser")
		browser = api.CognisimSchemasSchemasWebSchemaWebBrowser(strings.ToLower(strings.TrimSpace(browserFlag)))
		if !browser.Valid() {
			return fmt.Errorf("--browser must be chrome or safari")
		}
		if browser == api.CognisimSchemasSchemasWebSchemaWebBrowserSafari && computerSessionID == "" {
			return fmt.Errorf("--browser safari runs only inside a Mac computer; pass --computer <computer-id>")
		}
	}
	if accessibility != nil && cmd.Flags().Changed("computer") && computerSessionID != "" {
		return errWebAccessibilityInsideComputer
	}
	launchEnv, secretLaunchEnv, err := splitLaunchEnvEntries(getExactStringArrayFlag(cmd, "launch-env"))
	if err != nil {
		return err
	}
	var cookiesState json.RawMessage
	if cookiesFile, _ := cmd.Flags().GetString("cookies-file"); cookiesFile != "" {
		if cookiesState, err = sessionprofile.ReadCookiesFile(cookiesFile); err != nil {
			return err
		}
	}
	inference, _ := cmd.Flags().GetString("inference")
	opts := devicesession.StartSessionOptions{Platform: "web", AppID: strings.TrimSpace(appID), BranchName: branchName, BuildSelection: buildSelection, BuildVersionID: strings.TrimSpace(buildID), WebURL: webURL, WebCommitSHA: strings.TrimSpace(commit), LaunchEnv: launchEnv, Web: &api.DeviceWebOptions{SecretEnvVars: secretLaunchEnv, Viewport: viewport, Browser: browser, Accessibility: accessibility}, ComputerSessionID: computerSessionID, Inference: strings.TrimSpace(inference)}
	if !cmd.Flags().Changed("computer") {
		opts.DefaultComputerSessionID = opts.ComputerSessionID
		opts.ComputerSessionID = ""
	}
	if cookiesState != nil && opts.ComputerSessionID != "" {
		return errCookiesFileInsideComputer
	}
	if err := devicesession.ValidateWebSessionStartOptions(opts); err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	project, err := config.ResolveDeviceConfigContext(cwd)
	if err != nil {
		return actionableLocalConfigError(err)
	}
	sessionConfig, err := project.ReadSession()
	if err != nil {
		return actionableLocalConfigError(err)
	}
	opts.Web.SignIn = devicesession.WebSignInFromSession(&sessionConfig)
	sessionProfilePick, _ := cmd.Flags().GetString("session-profile")
	sessionProfilePick = strings.TrimSpace(sessionProfilePick)
	if err := checkSessionProfilePick(sessionConfig, project.ConfigPath, sessionProfilePick); err != nil {
		return err
	}
	timeout, _ := cmd.Flags().GetInt("timeout")
	if !cmd.Flags().Changed("timeout") {
		timeout = 600
		reason := "platform_default"
		if sessionConfig.IdleTimeoutSeconds != nil {
			timeout = *sessionConfig.IdleTimeoutSeconds
			reason = "project_session"
		}
		recordAppliedDefault(cmd, appliedDefault{Flag: "timeout", Value: strconv.Itoa(timeout), Reason: reason})
	}
	if timeout <= 0 {
		return fmt.Errorf("--timeout must be positive on platform web")
	}
	if !cmd.Flags().Changed("viewport") {
		recordAppliedDefault(cmd, appliedDefault{Flag: "viewport", Value: "1280x800", Reason: "platform_default"})
	}
	opts.IdleTimeout = time.Duration(timeout) * time.Second
	if opts.WebURL != "" {
		if err := devicesession.ValidateComputerSessionStart(opts, "web", computerSessionID); err != nil {
			return err
		}
	}
	mgr, err := newUnsyncedDeviceSessionMgr(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var sessionSync sync.WaitGroup
	sessionSync.Go(func() { syncDeviceSessions(ctx, mgr) })
	artifact, err := mgr.PrepareWebStartArtifact(ctx, opts)
	sessionSync.Wait()
	if err != nil {
		return err
	}
	opts.ResolvedWebArtifact = &artifact
	hostedComputerID := strings.TrimSpace(opts.ComputerSessionID)
	if hostedComputerID == "" && artifact.ArtifactKind != "web_bundle" {
		hostedComputerID = strings.TrimSpace(opts.DefaultComputerSessionID)
	}
	if hostedComputerID != "" {
		if cookiesState != nil {
			return errCookiesFileInsideComputer
		}
		if accessibility != nil {
			return errWebAccessibilityInsideComputer
		}
		if sessionConfig, err = sessionWithoutProfilesInsideComputer(sessionConfig, sessionProfilePick); err != nil {
			return err
		}
	}
	if err := initDevSessionProfile(ctx, project.ProjectRoot, project.ConfigPath, sessionConfig, sessionProfilePick); err != nil {
		return err
	}
	opts = devSessionProfile.prepareStart(ctx, opts)
	if cookiesState != nil {
		if opts.SessionProfile, err = sessionprofile.WithCookiesFile(opts.SessionProfile, cookiesState); err != nil {
			return err
		}
		if err := sessionprofile.RequireBackendCapability(ctx, mgr.APIClient(), sessionprofile.BackendCapabilitySessionProfiles, "--cookies-file"); err != nil {
			return err
		}
	}
	if accessibility != nil {
		if err := sessionprofile.RequireBackendCapability(ctx, mgr.APIClient(), devicesession.BackendCapabilityWebAccessibilitySettings, "--appearance, --reduce-motion and --zoom on platform web"); err != nil {
			return err
		}
	}
	jsonOutput, _ := cmd.Flags().GetBool("json")
	var queueNotice *billingstatus.QueueNotice
	var session *devicesession.DeviceSession
	if jsonOutput {
		opts.OnQueued = func(notice *billingstatus.QueueNotice) {
			queueNotice = notice
			printQueueNotice(notice)
		}
		_, session, err = mgr.StartSession(ctx, opts)
	} else {
		if hostedComputerID != "" {
			opts.OnStartAccepted = func(sessionID string) {
				if sessionID == "" {
					return
				}
				ui.StopSpinner()
				defer ui.StartSpinner("Waiting for web app session inside computer...")
				ui.PrintInfo("Started app session %s inside computer %s; waiting for it to be ready.", sessionID, hostedComputerID)
			}
		}
		_, session, err = startDevSessionWithProgress(ctx, mgr, opts, 30*time.Second, nil)
	}
	if err != nil {
		return err
	}
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
		Domain:       "device_session_start",
		DomainStatus: "web_started",
		Properties:   map[string]interface{}{"entity_id": session.SessionID},
	})
	devSessionProfile.rememberAppliedProfile(mgr.WorkDir(), session.SessionID)
	if jsonOutput {
		output := struct {
			*devicesession.DeviceSession
			ComputerSessionID *string                    `json:"computer_session_id,omitempty"`
			QueueNotice       *billingstatus.QueueNotice `json:"queue_notice,omitempty"`
			SessionProfile    string                     `json:"session_profile,omitempty"`
		}{DeviceSession: session, QueueNotice: queueNotice, SessionProfile: devSessionProfile.appliedProfileName()}
		if hostedComputerID != "" {
			output.ComputerSessionID = &hostedComputerID
		}
		if err := json.NewEncoder(rawCommandStdout(cmd)).Encode(withAppliedDefaults(cmd, output)); err != nil {
			return err
		}
	} else {
		ui.PrintSuccess("Device ready! Session %d (web)", session.Index)
		if hostedComputerID != "" {
			ui.PrintLink("Computer", hostedComputerID)
		}
		ui.PrintLink("Session", session.SessionID)
		ui.PrintLink("Live View", session.ViewerURL)
	}
	openBrowser := deviceStartOpensBrowser(cmd, computerSessionID)
	if openBrowser {
		_ = ui.OpenBrowser(session.ViewerURL)
	}
	return nil
}

func webStartAccessibility(cmd *cobra.Command) (*api.WebAccessibilitySettings, error) {
	if !cmd.Flags().Changed("appearance") && !cmd.Flags().Changed("reduce-motion") && !cmd.Flags().Changed("zoom") {
		return nil, nil
	}
	settings := &api.WebAccessibilitySettings{ReduceMotion: changedBoolFlag(cmd, "reduce-motion")}
	if cmd.Flags().Changed("appearance") {
		raw, _ := cmd.Flags().GetString("appearance")
		appearance, err := api.ParseDeviceAppearance(raw)
		if err != nil {
			return nil, err
		}
		settings.Appearance = (*api.WebAccessibilitySettingsAppearance)(&appearance)
	}
	if cmd.Flags().Changed("zoom") {
		raw, _ := cmd.Flags().GetInt("zoom")
		zoom, err := api.ParseWebZoomPercent(raw)
		if err != nil {
			return nil, err
		}
		settings.ZoomPercent = &zoom
	}
	if settings.Appearance == nil && (settings.ReduceMotion == nil || !*settings.ReduceMotion) && (settings.ZoomPercent == nil || *settings.ZoomPercent == 100) {
		return nil, nil
	}
	if browser, _ := cmd.Flags().GetString("browser"); strings.EqualFold(strings.TrimSpace(browser), "safari") {
		return nil, fmt.Errorf("--appearance, --reduce-motion and --zoom need Chrome; Safari has no emulated appearance, reduced motion or zoom")
	}
	return settings, nil
}

var errCookiesFileInsideComputer = errors.New("--cookies-file can't apply inside a computer; pass --computer none")

var errWebAccessibilityInsideComputer = errors.New("--appearance, --reduce-motion and --zoom need a Chrome session outside a Mac computer; pass --computer none")
