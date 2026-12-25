// Package main provides the remote build command for the Revyl CLI.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/buildselection"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/ui"
)

var remoteBuildPollInterval = 3 * time.Second

const sourceArchiveGitTimeout = 15 * time.Minute

type remoteBuildOptions struct {
	BranchID            string
	BranchName          string
	GitBranchName       string
	Profile             string
	ProjectRoot         string
	WorktreeRoot        string
	Resolved            *remoteBuildPlatformConfig
	Platform            string
	AppID               string
	Version             string
	Image               string
	Env                 map[string]string
	Secrets             []string
	Pin                 bool
	Clean               bool
	JSON                bool
	Wait                bool
	IncludeDirty        bool
	CommittedOnly       bool
	LegacyUpload        bool
	TimeoutSeconds      *int
	BuildDefinitionHash string
	SetFailureStage     func(string)
}

var errRemoteBuildPollingInterrupted = fmt.Errorf("interrupted while waiting for remote build")

func (opts remoteBuildOptions) markFailureStage(stage string) {
	if opts.SetFailureStage != nil {
		opts.SetFailureStage(stage)
	}
}

type remoteBuildPlatformConfig struct {
	Profile       string
	Platform      string
	PlatformKey   string
	Command       string
	Commands      []config.BuildStepItem
	Setup         string
	SetupCommands []config.BuildStepItem
	Output        string
	Image         string
	Scheme        string
	AppID         string
	Source        config.BuildSource
	SourceSubdir  string
	Env           map[string]string
	Secrets       []string
	Caches        []config.BuildCache
	Framework     string
	Run           *config.AuthoredWebRun
	// TimeoutSeconds is the optional build.platforms.<PlatformKey>.timeout, nil
	// when unset so the trigger request omits it and the server default applies.
	TimeoutSeconds *int
}

func runRemoteBuildWithOptions(cmd *cobra.Command, apiKey string, opts remoteBuildOptions) error {
	ctx := cmd.Context()
	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)
	debugOutput := ui.IsDebugMode()
	interactiveOutput := !opts.JSON

	projectRoot := strings.TrimSpace(opts.ProjectRoot)
	if projectRoot == "" {
		return fmt.Errorf("remote build requires a resolved project root")
	}
	worktreeRoot := strings.TrimSpace(opts.WorktreeRoot)
	if worktreeRoot == "" {
		return fmt.Errorf("remote build requires a resolved Git worktree root")
	}

	opts.markFailureStage("configuration")
	if opts.Resolved == nil {
		return fmt.Errorf("remote build requires a resolved project profile and platform")
	}
	resolved := *opts.Resolved
	var webSourceCommitSHA string
	if resolved.Platform == "web" && !remoteBuildUsesGitSource(resolved.Source) {
		var err error
		webSourceCommitSHA, err = webBuildSourceCommitSHA(ctx, worktreeRoot)
		if err != nil {
			return err
		}
	}
	var err error
	resolved.Env = mergeRemoteBuildEnv(resolved.Env, opts.Env)
	resolved.Secrets, err = mergeBuildSecretRefs(resolved.Secrets, opts.Secrets)
	if err != nil {
		return err
	}
	if err := validateBuildEnvSecretCollisions(resolved.Env, resolved.Secrets); err != nil {
		return err
	}
	// --timeout (opts.TimeoutSeconds) wins over the resolved platform key's
	// build.platforms.<key>.timeout; both nil means the server default applies.
	if opts.TimeoutSeconds == nil {
		opts.TimeoutSeconds = resolved.TimeoutSeconds
	}
	if image := strings.TrimSpace(opts.Image); image != "" {
		resolved.Image = image
	}
	if opts.Clean {
		resolved.Caches = nil
	}
	if opts.BranchID == "" && opts.BranchName == "" && opts.GitBranchName == "" {
		contextOptions := buildselection.GitBranchOptions{WorkDir: projectRoot}
		if remoteBuildUsesGitSource(resolved.Source) {
			source := normalizeRemoteGitSource(resolved.Source)
			contextOptions.SourceGit = &buildselection.GitSourceContext{RepositoryURL: source.RepoURL, Ref: source.Ref}
		}
		gitBranch, err := buildselection.DetectGitBranch(ctx, contextOptions)
		if err != nil {
			return err
		}
		opts.GitBranchName = gitBranch.Name
	}
	appID, err := uuid.Parse(strings.TrimSpace(resolved.AppID))
	if err != nil {
		return fmt.Errorf("app id must be a valid UUID: %w", err)
	}
	opts.markFailureStage("app_resolution")
	app, err := client.GetApp(ctx, appID.String())
	if err != nil {
		return fmt.Errorf("validate remote build app: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(app.Platform), resolved.Platform) {
		return fmt.Errorf("app platform %q does not match build platform %q; run 'revyl app list --platform %s' and update the recipe's app_id", app.Platform, resolved.Platform, resolved.Platform)
	}
	// Remote builds run on a shared pool of Revyl sandbox build runners. There
	// is no org-scoped capacity to pre-flight; the enqueue call is authoritative
	// and surfaces a clear error if the pool is full or unavailable.
	if debugOutput {
		ui.PrintInfo("Starting remote %s build for app %s", resolved.Platform, resolved.AppID)
	} else if interactiveOutput {
		ui.PrintInfo("Creating remote %s build for app %s", resolved.Platform, resolved.AppID)
		ui.Println()
	}

	var uploadResp *api.RemoteBuildSourceUploadResponse
	var repoSource *config.BuildSource
	var sourcePatchKey string
	var archiveCommitSHA string
	var sourceCommit api.SourceCommit
	if remoteBuildUsesGitSource(resolved.Source) {
		opts.markFailureStage("source_archive")
		normalized := normalizeRemoteGitSource(resolved.Source)
		repoSource = &normalized
		if debugOutput {
			ui.PrintInfo("Using repo-backed Git source: %s", normalized.RepoURL)
		}
		if debugOutput && normalized.Ref != "" {
			ui.PrintInfo("Git ref: %s", normalized.Ref)
		}
		if debugOutput && normalized.Subdir != "" {
			ui.PrintInfo("Git subdir: %s", normalized.Subdir)
		}
		if dirty, count := checkDirtyTree(worktreeRoot); dirty {
			if opts.CommittedOnly || !opts.IncludeDirty {
				ui.PrintWarning("%d file(s) have uncommitted changes and will NOT be included in the remote build.", count)
			} else {
				patchPath, empty, err := createRepoBackedSourcePatch(worktreeRoot)
				if err != nil {
					return fmt.Errorf("failed to create repo-backed source patch: %w", err)
				}
				defer os.Remove(patchPath)
				if empty {
					ui.PrintWarning("Working tree is dirty, but no tracked diff was found for the repo-backed source patch.")
				} else {
					opts.markFailureStage("source_upload")
					patchResp, err := uploadRemoteBuildSourceFile(ctx, client, appID, "source.patch", patchPath)
					if err != nil {
						return fmt.Errorf("failed to upload repo-backed source patch: %w", err)
					}
					sourcePatchKey = patchResp.SourceKey
					if interactiveOutput {
						ui.PrintSuccess("Uploaded source patch to Revyl")
					}
				}
			}
		}
	} else {
		opts.markFailureStage("source_archive")
		// ── 4. Package source via git archive ────────────────────────
		if debugOutput {
			ui.PrintInfo("Packaging source code…")
		}

		if dirty, count := checkDirtyTree(worktreeRoot); dirty {
			if opts.CommittedOnly || !opts.IncludeDirty {
				ui.PrintWarning("%d file(s) have uncommitted changes and will NOT be included in the remote build.", count)
				if opts.LegacyUpload {
					ui.PrintWarning("Commit your changes first, or use --include-dirty to proceed anyway.")
				}
			}
			if opts.LegacyUpload && !opts.IncludeDirty {
				return fmt.Errorf("uncommitted changes detected; commit or pass --include-dirty")
			}
		}

		includeGit := includeGitInSourceArchive(resolved.Env)
		if !debugOutput && interactiveOutput {
			ui.StartSpinner("Compressing project files")
		}

		var archivePath string
		compressStart := time.Now()
		archiveIncludesWorkingTree := opts.IncludeDirty && !opts.CommittedOnly
		sourceCommit = headSourceCommit(ctx, worktreeRoot)
		var headBeforePackaging string
		if resolved.Platform != "web" {
			headBeforePackaging = committedArchiveHead(ctx, worktreeRoot, archiveIncludesWorkingTree, includeGit)
		}
		if archiveIncludesWorkingTree {
			archivePath, err = packageWorkingTree(ctx, worktreeRoot, projectRoot, true, includeGit)
		} else {
			archivePath, err = createSourceArchive(worktreeRoot, projectRoot)
		}
		if !debugOutput && interactiveOutput {
			ui.StopSpinner()
		}
		if err != nil {
			return fmt.Errorf("failed to package source: %w", err)
		}
		defer os.Remove(archivePath)
		if headBeforePackaging != "" && committedArchiveHead(ctx, worktreeRoot, archiveIncludesWorkingTree, includeGit) == headBeforePackaging {
			archiveCommitSHA = headBeforePackaging
		}

		archiveInfo, err := os.Stat(archivePath)
		if err != nil {
			return fmt.Errorf("failed to inspect source archive: %w", err)
		}
		sizeMB := float64(archiveInfo.Size()) / (1024 * 1024)
		if debugOutput {
			ui.PrintInfo("Source archive: %.1f MB", sizeMB)
		} else if interactiveOutput {
			ui.PrintSuccess("Compressed project files %s (%.1f MB)", formatBuildProgressDuration(time.Since(compressStart)), sizeMB)
		}

		if sizeMB > maxSourceArchiveMB {
			return sourceArchiveTooLargeError(archivePath, sizeMB)
		}

		// ── 5. Get presigned upload URL ──────────────────────────────
		if debugOutput {
			ui.PrintInfo("Uploading source to Revyl…")
		} else if interactiveOutput {
			ui.StartSpinner("Uploading to Revyl")
		}
		uploadStart := time.Now()
		opts.markFailureStage("source_upload")
		uploadResp, err = client.GetRemoteBuildUploadURL(ctx, appID, "source.tar.gz", archiveInfo.Size())
		if err != nil {
			if !debugOutput && interactiveOutput {
				ui.StopSpinner()
			}
			return fmt.Errorf("failed to get upload URL: %w", err)
		}

		// ── 6. Upload source archive to S3 via presigned POST ────────
		var uploadFields map[string]string
		if uploadResp.UploadFields != nil {
			uploadFields = *uploadResp.UploadFields
		}
		if err := client.UploadFileToPresignedPost(ctx, uploadResp.UploadUrl, uploadFields, archivePath); err != nil {
			if !debugOutput && interactiveOutput {
				ui.StopSpinner()
			}
			return fmt.Errorf("failed to upload source: %w", err)
		}

		if !debugOutput && interactiveOutput {
			ui.StopSpinner()
			ui.PrintSuccess("Uploaded to Revyl %s", formatBuildProgressDuration(time.Since(uploadStart)))
		} else if debugOutput {
			ui.PrintSuccess("Source uploaded")
		}
	}

	// ── 7. Trigger remote build ──────────────────────────────────
	if debugOutput {
		ui.PrintInfo("Triggering remote build…")
	} else if interactiveOutput {
		ui.StartSpinner("Triggering remote build job")
	}
	source, err := remoteBuildRequestSource(repoSource, uploadedSourceKey(uploadResp), sourcePatchKey, archiveCommitSHA)
	if err != nil {
		return err
	}
	opts.markFailureStage("enqueue")
	triggerReq, err := newRemoteBuildTriggerRequest(source, appID, resolved, opts)
	if err != nil {
		return err
	}
	triggerCtx := api.WithSourceCommit(ctx, sourceCommit)
	var triggerResp *api.RemoteBuildTriggerResponse
	if resolved.Platform == "web" {
		triggerResp, err = client.TriggerManagedWebBuild(triggerCtx, triggerReq, managedWebRun(resolved.Run), webSourceCommitSHA, opts.TimeoutSeconds)
	} else {
		triggerResp, err = client.TriggerRemoteBuild(triggerCtx, triggerReq, opts.TimeoutSeconds)
	}
	if !debugOutput && interactiveOutput {
		ui.StopSpinner()
	}
	if err != nil {
		return fmt.Errorf("failed to trigger build: %w", err)
	}

	branchID := ""
	if triggerResp.BranchId != nil {
		branchID = triggerResp.BranchId.String()
	}
	jobID := triggerResp.BuildJobId
	if quiet, _ := cmd.Flags().GetBool("quiet"); opts.JSON && opts.Wait && !quiet {
		fmt.Fprintf(os.Stderr, "Remote build queued: job %s (%s); follow with: revyl build status %s --follow\n",
			ui.CleanTerminalCell(jobID), ui.CleanTerminalCell(remoteBuildDashboardURL(devMode, appID.String(), jobID)), ui.CleanTerminalCell(jobID))
	}
	if interactiveOutput {
		if !debugOutput {
			ui.Println()
		}
		printRemoteBuildStarted(devMode, appID.String(), jobID)
		if !debugOutput && opts.Wait {
			ui.Println()
		}
	}

	if !opts.Wait {
		if opts.JSON {
			printRemoteBuildJSON(remoteBuildJSONResult{
				Status:       "pending",
				BranchID:     branchID,
				Profile:      opts.Profile,
				BuildProfile: opts.Profile,
				Platform:     resolved.Platform,
				BuildJobID:   jobID,
				AppID:        resolved.AppID,
			})
		} else {
			printRemoteBuildQueuedNextSteps(jobID)
		}
		return nil
	}

	// ── 8. Poll for status ───────────────────────────────────────
	waitCtx, stopWaitSignals := interruptibleBuildWaitContext(ctx)
	defer stopWaitSignals()
	opts.markFailureStage("poll")
	quiet, _ := cmd.Flags().GetBool("quiet")
	status, err := pollRemoteBuildStatusResult(waitCtx, client, jobID, opts.JSON, quiet)
	if err != nil {
		if opts.JSON {
			result := remoteBuildFailureJSON(resolved, jobID, status, err)
			result.Profile = opts.Profile
			result.BuildProfile = opts.Profile
			result.LogEvents = fetchRemoteBuildLogEvents(ctx, client, jobID)
			if remoteBuildStatusFailed(status) {
				result.ErrorExcerpt = fetchRemoteBuildFailureExcerpt(ctx, client, jobID)
			}
			printRemoteBuildJSON(result)
		}
		return completedRemoteBuildError(resolved, jobID, status, err)
	}
	if opts.JSON {
		result := remoteBuildSuccessJSON(resolved, jobID, status)
		result.Profile = opts.Profile
		result.BuildProfile = opts.Profile
		result.LogEvents = fetchRemoteBuildLogEvents(ctx, client, jobID)
		printRemoteBuildJSON(result)
	}

	if !opts.JSON {
		if status.BranchName != nil {
			branchID := ""
			if status.BranchId != nil {
				branchID = status.BranchId.String()
			}
			printUploadedBuildBranch(ctx, client, "Branch: %s", uploadedBuild{
				AppID: appID.String(), BranchID: branchID, BranchName: *status.BranchName,
				BuildID: stringValue(status.VersionId), BuildVersion: stringValue(status.Version), DefaultBuildChanged: opts.Pin,
			})
		}
		testsDir := filepath.Join(projectRoot, ".revyl", "tests")
		var steps []ui.NextStep
		steps = append(steps, ui.NextStep{
			Label:   "Start a device with this build:",
			Command: remoteBuildStartDeviceCommand(resolved, status),
		})
		if aliases := config.ListLocalTestAliases(testsDir); len(aliases) > 0 {
			steps = append(steps, ui.NextStep{
				Label:   "Run a test:",
				Command: fmt.Sprintf("revyl test run %s", aliases[0]),
			})
		} else {
			steps = append(steps, ui.NextStep{
				Label:   "Create a test:",
				Command: "revyl test create <name>",
			})
		}
		ui.PrintNextSteps(steps)
	}

	return nil
}

func newRemoteBuildTriggerRequest(source api.RemoteBuildRequest_Source, appID uuid.UUID, resolved remoteBuildPlatformConfig, opts remoteBuildOptions) (*api.RemoteBuildRequest, error) {
	recipe, err := remoteBuildRecipeFromResolved(appID, resolved)
	if err != nil {
		return nil, err
	}
	if err := (api.BuildSelection{BranchID: opts.BranchID, BranchName: opts.BranchName, GitBranchName: opts.GitBranchName}).Validate(); err != nil {
		return nil, err
	}
	var branchID *uuid.UUID
	if opts.BranchID != "" {
		parsed, err := uuid.Parse(opts.BranchID)
		if err != nil {
			return nil, err
		}
		branchID = &parsed
	}
	var gitBranchName *string
	if opts.GitBranchName != "" {
		gitBranchName = &opts.GitBranchName
	}
	return &api.RemoteBuildRequest{
		BranchId: branchID, BranchName: stringPtrOrNil(opts.BranchName),
		GitBranchName:       gitBranchName,
		BuildDefinitionHash: stringPtrOrNil(opts.BuildDefinitionHash),
		Source:              source,
		Recipe:              &recipe,
		CleanBuild:          boolPtrOrNil(opts.Clean),
		Version:             stringPtrOrNil(opts.Version),
		Image:               stringPtrOrNil(resolved.Image),
		Pin:                 boolPtrOrNil(opts.Pin),
	}, nil
}

// parseRemoteBuildEnvOverrides parses repeatable --env KEY=VALUE flags into a
// map. Only the first '=' splits, so values may contain '='.
func parseRemoteBuildEnvOverrides(flags []string) (map[string]string, error) {
	if len(flags) == 0 {
		return nil, nil
	}

	out := make(map[string]string, len(flags))
	for _, raw := range flags {
		key, value, ok := strings.Cut(raw, "=")
		if !ok {
			return nil, fmt.Errorf("invalid --env %q: expected KEY=VALUE", raw)
		}
		key = strings.TrimSpace(key)
		if !isValidRemoteBuildEnvKey(key) {
			return nil, fmt.Errorf("invalid --env %q: key %q must match [A-Za-z_][A-Za-z0-9_]*", raw, key)
		}
		out[key] = value
	}
	return out, nil
}

func isValidRemoteBuildEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		if i == 0 {
			if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_' {
				continue
			}
			return false
		}
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			continue
		}
		return false
	}
	return true
}

func mergeRemoteBuildEnv(base, overrides map[string]string) map[string]string {
	if len(base) == 0 && len(overrides) == 0 {
		return nil
	}
	merged := make(map[string]string, len(base)+len(overrides))
	for key, value := range base {
		merged[key] = value
	}
	for key, value := range overrides {
		merged[key] = value
	}
	return merged
}

// mergeBuildSecretRefs validates, de-duplicates, and combines configured and
// command-line build secret names.
func mergeBuildSecretRefs(base, overrides []string) ([]string, error) {
	merged := make([]string, 0, len(base)+len(overrides))
	seen := make(map[string]struct{}, len(base)+len(overrides))
	for _, raw := range append(append([]string(nil), base...), overrides...) {
		name := strings.TrimSpace(raw)
		if !isValidRemoteBuildEnvKey(name) {
			return nil, fmt.Errorf(
				"invalid build secret %q: name must match [A-Za-z_][A-Za-z0-9_]*",
				raw,
			)
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		merged = append(merged, name)
	}
	return merged, nil
}

// validateBuildEnvSecretCollisions prevents a secret value from being
// accidentally duplicated in the plaintext build environment.
func validateBuildEnvSecretCollisions(env map[string]string, secrets []string) error {
	var collisions []string
	for _, name := range secrets {
		if _, exists := env[name]; exists {
			collisions = append(collisions, name)
		}
	}
	if len(collisions) == 0 {
		return nil
	}
	sort.Strings(collisions)
	return fmt.Errorf(
		"build variables cannot be both plaintext env and encrypted secrets: %s",
		strings.Join(collisions, ", "),
	)
}

// remoteBuildTimeoutFlagSeconds validates the --timeout flag value for a
// remote build trigger. Returns nil when the flag was not set so config or
// server defaults apply.
func remoteBuildTimeoutFlagSeconds(flagSeconds int, flagChanged bool) (*int, error) {
	if !flagChanged {
		return nil, nil
	}
	if flagSeconds <= 0 {
		return nil, fmt.Errorf("--timeout must be a positive number of seconds")
	}
	return &flagSeconds, nil
}

// buildPlatformTimeoutSeconds returns the optional per-platform remote build
// timeout configured at build.platforms.<key>.timeout, or nil when unset so
// the trigger request omits timeout_seconds and the server default applies.
// The key must be the resolved platform key actually used for the build (which
// may be non-canonical, e.g. ios-release), not the raw device platform.
func buildPlatformTimeoutSeconds(platCfg config.BuildPlatform, key string) (*int, error) {
	if platCfg.Timeout == 0 {
		return nil, nil
	}
	if platCfg.Timeout < 0 {
		return nil, fmt.Errorf(
			"build.platforms.%s.timeout in .revyl/config.yaml must be a positive number of seconds",
			key,
		)
	}
	seconds := platCfg.Timeout
	return &seconds, nil
}

// interruptibleBuildWaitContext wires SIGINT/SIGTERM into a remote-build wait.
// Ctrl-C detaches from the build rather than cancelling it; cancelling the
// polling context lets the interrupted path say so ("remote build continues
// in the cloud") instead of the process dying silently. A second Ctrl-C
// force-exits as usual once stop() restores the default disposition.
func interruptibleBuildWaitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
}

func remoteBuildPollingInterruptedError(jobID string, jsonMode bool) error {
	if !jsonMode && !ui.IsQuietMode() {
		ui.PrintWarning("Stopped waiting; remote build continues in the cloud.")
		ui.PrintNextSteps([]ui.NextStep{
			{
				Label:   "Follow build:",
				Command: fmt.Sprintf("revyl build status %s --follow", jobID),
			},
			{
				Label:   "Cancel build:",
				Command: fmt.Sprintf("revyl build cancel %s", jobID),
			},
		})
	}
	return errRemoteBuildPollingInterrupted
}

func printRemoteBuildQueuedNextSteps(jobID string) {
	ui.PrintNextSteps([]ui.NextStep{
		{
			Label:   "Follow build:",
			Command: fmt.Sprintf("revyl build status %s --follow", jobID),
		},
		{
			Label:   "Cancel build:",
			Command: fmt.Sprintf("revyl build cancel %s", jobID),
		},
	})
}

func printRemoteBuildStarted(devMode bool, appID, jobID string) {
	ui.PrintSuccess("Build started")
	ui.PrintLink("  View logs", remoteBuildDashboardURL(devMode, appID, jobID))
}

func remoteBuildDashboardURL(devMode bool, appID, jobID string) string {
	base := strings.TrimRight(config.GetAppURL(devMode), "/")
	return fmt.Sprintf("%s/apps/%s/builds/%s#logs", base, appID, jobID)
}

func runBuildStatus(cmd *cobra.Command, args []string) error {
	cmd.SilenceUsage = true
	if v, _ := cmd.Flags().GetBool("json"); v {
		buildStatusJSON = true
	}
	if v, _ := cmd.Root().PersistentFlags().GetBool("json"); v {
		buildStatusJSON = true
	}
	if buildStatusJSON {
		ui.SetQuietMode(true)
		defer ui.SetQuietMode(false)
	}

	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}
	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)
	jobID := strings.TrimSpace(args[0])
	quiet, _ := cmd.Flags().GetBool("quiet")

	var status *api.RemoteBuildStatusResponse
	if buildStatusFollow {
		followCtx, stopFollowSignals := interruptibleBuildWaitContext(cmd.Context())
		defer stopFollowSignals()
		status, err = pollRemoteBuildStatusResult(followCtx, client, jobID, buildStatusJSON, quiet)
	} else {
		status, err = client.GetRemoteBuildStatus(cmd.Context(), jobID)
	}
	if buildStatusJSON {
		if status != nil {
			output := remoteBuildStatusJSON{RemoteBuildStatusResponse: status}
			if remoteBuildStatusFailed(status) {
				output.ErrorExcerpt = fetchRemoteBuildFailureExcerpt(cmd.Context(), client, jobID)
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(output)
		}
		if buildStatusFollow {
			return completedRemoteBuildStatusError(jobID, status, err)
		}
		return err
	}
	if status != nil && !buildStatusFollow {
		printRemoteBuildStatusSummary(cmd.Context(), client, jobID, status)
	}
	if buildStatusFollow {
		return completedRemoteBuildStatusError(jobID, status, err)
	}
	return err
}

type remoteBuildStatusJSON struct {
	*api.RemoteBuildStatusResponse
	ErrorExcerpt []string `json:"error_excerpt,omitzero"`
}

func printRemoteBuildStatusSummary(ctx context.Context, client *api.Client, jobID string, status *api.RemoteBuildStatusResponse) {
	events := fetchRemoteBuildLogEvents(ctx, client, jobID)
	if len(events) > 0 {
		ui.PrintDim("Recent logs:")
		formatter := &remoteBuildLogFormatter{}
		for _, event := range events {
			formatter.Print(event)
		}
	}
	var excerpt []string
	if remoteBuildStatusFailed(status) {
		excerpt = fetchRemoteBuildFailureExcerpt(ctx, client, jobID)
		printBuildFailureExcerpt(excerpt)
	}
	if len(events) > 0 || len(excerpt) > 0 {
		ui.PrintDim("Full log: revyl build logs %s", jobID)
		ui.Println()
	}
	if status.Platform != nil && strings.TrimSpace(*status.Platform) != "" {
		ui.PrintKeyValue("Platform:", strings.TrimSpace(*status.Platform))
	}
	if status.StartedAt != nil && !status.StartedAt.IsZero() {
		ui.PrintKeyValue("Started:", formatAbsoluteTime(status.StartedAt.Format(time.RFC3339Nano)))
	}
	if status.CompletedAt != nil && !status.CompletedAt.IsZero() {
		ui.PrintKeyValue("Completed:", formatAbsoluteTime(status.CompletedAt.Format(time.RFC3339Nano)))
	}
	if status.DurationMs != nil {
		ui.PrintKeyValue("Duration:", (time.Duration(*status.DurationMs) * time.Millisecond).Round(time.Second).String())
	}
	printRemoteBuildPhaseTimings(status.PhaseTimings)
	if status.Error != nil && strings.TrimSpace(*status.Error) != "" {
		ui.PrintKeyValue("Error:", strings.TrimSpace(*status.Error))
	}
	if status.VersionId != nil && strings.TrimSpace(*status.VersionId) != "" {
		ui.PrintKeyValue("Version ID:", strings.TrimSpace(*status.VersionId))
	}
	ui.PrintKeyValue("Status:", status.Status)
}

func printRemoteBuildPhaseTimings(timings *[]api.RemoteBuildPhaseTiming) {
	if timings == nil || len(*timings) == 0 {
		return
	}
	ui.Println()
	ui.PrintDim("Phase timings:")
	for _, timing := range *timings {
		phase := strings.TrimSpace(timing.Phase)
		if phase == "" {
			continue
		}
		duration := "unknown"
		if timing.DurationMs != nil {
			duration = (time.Duration(*timing.DurationMs) * time.Millisecond).Round(time.Millisecond).String()
		}
		fmt.Fprintf(os.Stderr, "  %-14s %s\n", ui.CleanTerminalCell(phase)+":", duration)
	}
}

type remoteBuildLogFormatter struct {
	currentStep    string
	currentCommand string
	printedAny     bool
}

func (f *remoteBuildLogFormatter) Print(event api.RemoteBuildLogEvent) {
	message := strings.TrimRight(event.Message, "\r\n")
	if strings.TrimSpace(message) == "" {
		return
	}

	switch {
	case strings.HasPrefix(message, "step:start "):
		f.currentStep = strings.TrimSpace(strings.TrimPrefix(message, "step:start "))
		f.currentCommand = ""
		return
	case message == "source:download":
		f.printPlain("Downloading source")
		return
	case message == "source:extract":
		f.printPlain("Extracting source")
		return
	case strings.HasPrefix(message, "command "), strings.HasPrefix(message, "running "):
		_, command, _ := strings.Cut(message, " ")
		command = strings.TrimSpace(command)
		if _, revylStep := revylBuildStepLabels[f.currentStep]; revylStep {
			return
		}
		f.currentCommand = command
		if f.printedAny {
			fmt.Fprintln(os.Stderr)
		}
		f.printPlain(command)
		return
	case strings.HasPrefix(message, "step:end "):
		label := ui.CleanTerminalCell(f.completionLabel(message))
		fmt.Fprintf(os.Stderr, "%s\n", ui.SuccessStyle.Render("✓ "+label+" completed"+durationSuffix(message)))
		f.currentCommand = ""
		f.printedAny = true
		return
	case strings.HasPrefix(message, "step:skipped "):
		fmt.Fprintf(os.Stderr, "%s\n", ui.DimStyle.Render("- Build command skipped: reusing the fingerprint-matched build"))
		f.printedAny = true
		return
	case strings.HasPrefix(message, "fingerprint:match "):
		f.printPlain("Fingerprint matches an earlier build; reusing its native app")
		return
	case message == "fingerprint:new":
		return
	case strings.HasPrefix(message, "step:failed "):
		label := ui.CleanTerminalCell(f.completionLabel(message))
		fmt.Fprintf(os.Stderr, "%s\n", ui.ErrorStyle.Render("✗ "+label+" failed"+durationSuffix(message)))
		f.currentCommand = ""
		f.printedAny = true
		return
	}

	indent := ""
	if f.currentCommand != "" {
		indent = "  "
	}
	level := "info"
	if event.Level != nil {
		level = strings.ToLower(strings.TrimSpace(*event.Level))
	}
	cleanMessage := ui.CleanTerminalText(message)
	switch level {
	case "warning", "warn":
		fmt.Fprintf(os.Stderr, "%s%s\n", indent, ui.WarningStyle.Render(cleanMessage))
	case "error":
		fmt.Fprintf(os.Stderr, "%s%s\n", indent, ui.ErrorStyle.Render(cleanMessage))
	default:
		fmt.Fprintf(os.Stderr, "%s%s\n", indent, cleanMessage)
	}
	f.printedAny = true
}

func (f *remoteBuildLogFormatter) printPlain(message string) {
	fmt.Fprintln(os.Stderr, ui.CleanTerminalText(message))
	f.printedAny = true
}

// revylBuildStepLabels names the steps Revyl adds around a recipe's commands.
var revylBuildStepLabels = map[string]string{
	"checkout":        "Checkout",
	"fingerprint":     "Fingerprint",
	"upload_artifact": "Upload",
}

func (f *remoteBuildLogFormatter) completionLabel(message string) string {
	if label, ok := revylBuildStepLabels[f.currentStep]; ok {
		return label
	}
	if f.currentCommand != "" {
		return commandCompletionLabel(f.currentCommand)
	}
	fields := strings.Fields(message)
	if len(fields) >= 2 {
		return strings.TrimPrefix(fields[1], "build-")
	}
	return "Step"
}

func commandCompletionLabel(command string) string {
	for _, marker := range []string{" --", " -"} {
		if idx := strings.Index(command, marker); idx > 0 {
			return strings.TrimSpace(command[:idx])
		}
	}
	return command
}

func durationSuffix(message string) string {
	for _, field := range strings.Fields(message) {
		raw, ok := strings.CutPrefix(field, "duration_ms=")
		if !ok {
			continue
		}
		ms, err := strconv.Atoi(raw)
		if err != nil {
			break
		}
		return fmt.Sprintf(" in %.1fs", float64(ms)/1000)
	}
	return ""
}

func printRemoteBuildLogTail(ctx context.Context, client *api.Client, jobID string) {
	events := fetchRemoteBuildLogEvents(ctx, client, jobID)
	if len(events) == 0 {
		return
	}
	fmt.Fprintln(os.Stderr, "\n--- Build log tail ---")
	formatter := &remoteBuildLogFormatter{}
	for _, event := range events {
		formatter.Print(event)
	}
	printBuildFailureExcerpt(fetchRemoteBuildFailureExcerpt(ctx, client, jobID))
	fmt.Fprintf(os.Stderr, "Full log: revyl build logs %s\n", ui.CleanTerminalCell(jobID))
}

// fetchRemoteBuildLogEvents returns the latest structured log events for a
// build job, or nil when logs are unavailable — log display is best-effort.
func fetchRemoteBuildLogEvents(ctx context.Context, client *api.Client, jobID string) []api.RemoteBuildLogEvent {
	logs, err := client.GetRemoteBuildLogs(ctx, jobID, "")
	if err != nil || logs == nil || logs.Events == nil {
		return nil
	}
	return *logs.Events
}

func resolveRemoteBuildScheme(platform, configured string) string {
	if platform != "ios" {
		return ""
	}
	if strings.TrimSpace(uploadSchemeFlag) != "" {
		return strings.TrimSpace(uploadSchemeFlag)
	}
	return strings.TrimSpace(configured)
}

func remoteBuildUsesGitSource(source config.BuildSource) bool {
	return strings.EqualFold(strings.TrimSpace(source.Type), "git") && strings.TrimSpace(source.RepoURL) != ""
}

func normalizeRemoteGitSource(source config.BuildSource) config.BuildSource {
	source.Type = strings.ToLower(strings.TrimSpace(source.Type))
	source.RepoURL = strings.TrimSpace(source.RepoURL)
	source.Ref = strings.TrimSpace(source.Ref)
	source.Subdir = strings.Trim(strings.TrimSpace(source.Subdir), "/")
	return source
}

func defaultRemoteArtifactType(platform string) string {
	if platform == "web" {
		return "web_bundle"
	}
	if platform == "android" {
		return "apk"
	}
	return "app"
}

type remoteBuildJSONResult struct {
	BranchName         string                       `json:"branch_name,omitempty"`
	BranchID           string                       `json:"branch_id,omitempty"`
	Status             string                       `json:"status"`
	Profile            string                       `json:"profile,omitempty"`
	BuildProfile       string                       `json:"build_profile,omitempty"`
	Platform           string                       `json:"platform,omitempty"`
	BuildJobID         string                       `json:"build_job_id,omitempty"`
	BuildVersionID     string                       `json:"build_version_id,omitempty"`
	Version            string                       `json:"version,omitempty"`
	ArtifactType       string                       `json:"artifact_type,omitempty"`
	PackageID          string                       `json:"package_id,omitempty"`
	AppID              string                       `json:"app_id,omitempty"`
	LogEvents          []api.RemoteBuildLogEvent    `json:"log_events,omitzero"`
	ErrorExcerpt       []string                     `json:"error_excerpt,omitzero"`
	Phase              string                       `json:"phase,omitempty"`
	PhaseTimings       []api.RemoteBuildPhaseTiming `json:"phase_timings,omitzero"`
	Error              string                       `json:"error,omitempty"`
	SuggestedFix       string                       `json:"suggested_fix,omitempty"`
	CandidateArtifacts []string                     `json:"candidate_artifacts,omitempty"`
}

func remoteBuildSuccessJSON(resolved remoteBuildPlatformConfig, jobID string, status *api.RemoteBuildStatusResponse) remoteBuildJSONResult {
	result := remoteBuildJSONResult{
		Status:       "success",
		Platform:     resolved.Platform,
		BuildJobID:   jobID,
		ArtifactType: defaultRemoteArtifactType(resolved.Platform),
		AppID:        resolved.AppID,
	}
	if status == nil {
		return result
	}
	if status.BranchName != nil {
		result.BranchName = *status.BranchName
	}
	if status.BranchId != nil {
		result.BranchID = status.BranchId.String()
	}
	if status.VersionId != nil {
		result.BuildVersionID = strings.TrimSpace(*status.VersionId)
	}
	if status.Version != nil {
		result.Version = strings.TrimSpace(*status.Version)
	}
	if status.ArtifactType != nil && strings.TrimSpace(*status.ArtifactType) != "" {
		result.ArtifactType = strings.TrimSpace(*status.ArtifactType)
	}
	if status.PackageId != nil {
		result.PackageID = strings.TrimSpace(*status.PackageId)
	}
	if status.AppId != nil && strings.TrimSpace(*status.AppId) != "" {
		result.AppID = strings.TrimSpace(*status.AppId)
	}
	result.PhaseTimings = remoteBuildPhaseTimings(status)
	return result
}

func remoteBuildFailureJSON(resolved remoteBuildPlatformConfig, jobID string, status *api.RemoteBuildStatusResponse, err error) remoteBuildJSONResult {
	result := remoteBuildJSONResult{
		Status:     "failed",
		Platform:   resolved.Platform,
		BuildJobID: jobID,
		AppID:      resolved.AppID,
		Error:      err.Error(),
	}
	if status == nil {
		return result
	}
	if status.Status == "cancelled" {
		result.Status = "cancelled"
	} else if status.Status == "timeout" {
		result.Status = "timeout"
	}
	if status.Error != nil && strings.TrimSpace(*status.Error) != "" {
		result.Error = strings.TrimSpace(*status.Error)
	}
	if status.Phase != nil {
		result.Phase = strings.TrimSpace(*status.Phase)
	}
	if status.SuggestedFix != nil {
		result.SuggestedFix = strings.TrimSpace(*status.SuggestedFix)
	}
	if status.CandidateArtifacts != nil {
		result.CandidateArtifacts = append([]string(nil), (*status.CandidateArtifacts)...)
	}
	if status.ArtifactType != nil {
		result.ArtifactType = strings.TrimSpace(*status.ArtifactType)
	}
	if status.PackageId != nil {
		result.PackageID = strings.TrimSpace(*status.PackageId)
	}
	if status.VersionId != nil {
		result.BuildVersionID = strings.TrimSpace(*status.VersionId)
	}
	if status.Version != nil {
		result.Version = strings.TrimSpace(*status.Version)
	}
	result.PhaseTimings = remoteBuildPhaseTimings(status)
	return result
}

func completedRemoteBuildError(resolved remoteBuildPlatformConfig, jobID string, status *api.RemoteBuildStatusResponse, err error) error {
	if err == nil {
		return nil
	}
	completion, ok := remoteBuildCompletion(jobID, status)
	if !ok {
		return err
	}
	if resolved.Platform != "" {
		completion.Properties["remote_build_platform"] = resolved.Platform
	}
	if resolved.AppID != "" {
		completion.Properties["remote_build_app_id"] = resolved.AppID
	}
	return analytics.CompletedWithExitCode(err, completion)
}

func completedRemoteBuildStatusError(jobID string, status *api.RemoteBuildStatusResponse, err error) error {
	if err == nil {
		return nil
	}
	completion, ok := remoteBuildCompletion(jobID, status)
	if !ok {
		return err
	}
	return analytics.CompletedWithExitCode(err, completion)
}

func remoteBuildCompletion(jobID string, status *api.RemoteBuildStatusResponse) (analytics.CommandCompletion, bool) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" || status == nil {
		return analytics.CommandCompletion{}, false
	}
	statusText := strings.TrimSpace(status.Status)
	switch statusText {
	case "failed", "cancelled":
	default:
		return analytics.CommandCompletion{}, false
	}

	props := map[string]interface{}{
		"remote_build_job_id": jobID,
		"remote_build_status": statusText,
	}
	if status.Phase != nil && strings.TrimSpace(*status.Phase) != "" {
		props["remote_build_phase"] = strings.TrimSpace(*status.Phase)
	}
	if status.VersionId != nil && strings.TrimSpace(*status.VersionId) != "" {
		props["remote_build_version_id"] = strings.TrimSpace(*status.VersionId)
	}
	if status.AppId != nil && strings.TrimSpace(*status.AppId) != "" {
		props["remote_build_app_id"] = strings.TrimSpace(*status.AppId)
	}
	if status.Platform != nil && strings.TrimSpace(*status.Platform) != "" {
		props["remote_build_platform"] = strings.TrimSpace(*status.Platform)
	}

	return analytics.CommandCompletion{
		ExitCode:     1,
		Domain:       "remote_build",
		DomainStatus: statusText,
		Properties:   props,
	}, true
}

func remoteBuildPhaseTimings(status *api.RemoteBuildStatusResponse) []api.RemoteBuildPhaseTiming {
	if status == nil || status.PhaseTimings == nil {
		return nil
	}
	return append([]api.RemoteBuildPhaseTiming{}, (*status.PhaseTimings)...)
}

func printRemoteBuildJSON(result remoteBuildJSONResult) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(result)
}

const maxSourceArchiveMB = 1024

func includeGitInSourceArchive(env map[string]string) bool {
	return env["REVYL_INCLUDE_GIT"] == "1"
}

func sourceArchiveTooLargeError(archivePath string, sizeMB float64) error {
	message := fmt.Sprintf(
		"source archive too large (%.0f MB, max %d MB); exclude paths the build does not need in .revylignore (gitignore syntax) at the project root, then retry",
		sizeMB, maxSourceArchiveMB,
	)
	if largest := largestSourceArchivePaths(archivePath, 5); len(largest) > 0 {
		message += "; largest top-level paths (uncompressed): " + strings.Join(largest, ", ")
	}
	return fmt.Errorf("%s", message)
}

func largestSourceArchivePaths(archivePath string, limit int) []string {
	// #nosec G304 -- archivePath is the source archive this command just created.
	file, err := os.Open(archivePath)
	if err != nil {
		return nil
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return nil
	}
	defer gzipReader.Close()
	sizeBytesByPath := map[string]int64{}
	reader := tar.NewReader(gzipReader)
	for {
		header, err := reader.Next()
		if err != nil {
			break
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		top, rest, nested := strings.Cut(strings.TrimPrefix(header.Name, "./"), "/")
		if nested && rest != "" {
			top += "/"
		}
		sizeBytesByPath[top] += header.Size
	}
	paths := make([]string, 0, len(sizeBytesByPath))
	for path := range sizeBytesByPath {
		paths = append(paths, path)
	}
	sort.Slice(paths, func(i, j int) bool {
		if sizeBytesByPath[paths[i]] != sizeBytesByPath[paths[j]] {
			return sizeBytesByPath[paths[i]] > sizeBytesByPath[paths[j]]
		}
		return paths[i] < paths[j]
	})
	if len(paths) > limit {
		paths = paths[:limit]
	}
	for index, path := range paths {
		paths[index] = fmt.Sprintf("%s (%s)", path, formatArchiveSize(sizeBytesByPath[path]))
	}
	return paths
}

func formatArchiveSize(sizeBytes int64) string {
	switch {
	case sizeBytes >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(sizeBytes)/(1<<30))
	case sizeBytes >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(sizeBytes)/(1<<20))
	default:
		return fmt.Sprintf("%.0f KB", float64(sizeBytes)/(1<<10))
	}
}

func createSourceArchive(worktreeRoot, projectRoot string) (string, error) {
	ignoredFiles, err := listRevylIgnoredFiles(worktreeRoot, projectRoot, true)
	if err != nil {
		return "", err
	}
	tmpFile, err := os.CreateTemp("", "revyl-source-*.tar.gz")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}
	if len(ignoredFiles) > 0 {
		err = writeFilteredGitArchive(worktreeRoot, tmpFile, ignoredFiles)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), sourceArchiveGitTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", "archive", "--format=tar.gz", "HEAD")
		cmd.Dir = worktreeRoot
		cmd.Stdout = tmpFile
		err = cmd.Run()
	}
	closeErr := tmpFile.Close()
	if err != nil {
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("git archive failed: %w", err)
	}
	if closeErr != nil {
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("failed to close source archive: %w", closeErr)
	}

	info, err := os.Stat(tmpFile.Name())
	if err != nil {
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("failed to stat archive: %w", err)
	}
	if info.Size() < 100 {
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("git archive produced an empty or near-empty archive (%d bytes); ensure project files are committed", info.Size())
	}

	return tmpFile.Name(), nil
}

func writeFilteredGitArchive(worktreeRoot string, output *os.File, ignoredFiles map[string]bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), sourceArchiveGitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "archive", "--format=tar", "HEAD")
	cmd.Dir = worktreeRoot
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	archive := tar.NewReader(stdout)
	compressed := gzip.NewWriter(output)
	filtered := tar.NewWriter(compressed)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeDir {
			continue
		}
		if ignoredFiles[strings.TrimSuffix(header.Name, "/")] {
			continue
		}
		if err := filtered.WriteHeader(header); err != nil {
			return err
		}
		// #nosec G110 -- this is an uncompressed stream from local git archive, copied incrementally.
		if _, err := io.Copy(filtered, archive); err != nil {
			return err
		}
	}
	if _, err := io.Copy(io.Discard, stdout); err != nil {
		return err
	}
	if err := cmd.Wait(); err != nil {
		return err
	}
	if err := filtered.Close(); err != nil {
		return err
	}
	return compressed.Close()
}

func listRevylIgnoredFiles(worktreeRoot, projectRoot string, committed bool) (map[string]bool, error) {
	projectRelativePath, err := filepath.Rel(worktreeRoot, projectRoot)
	if err != nil || projectRelativePath == ".." || strings.HasPrefix(projectRelativePath, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("project root must be inside the Git worktree")
	}
	ignorePaths := []string{filepath.ToSlash(filepath.Join(projectRelativePath, ".revylignore"))}
	if projectRelativePath != "." {
		ignorePaths = append(ignorePaths, ".revylignore")
	}
	ctx, cancel := context.WithTimeout(context.Background(), sourceArchiveGitTimeout)
	defer cancel()

	var selectedPath string
	for _, path := range ignorePaths {
		if committed {
			// #nosec G204 -- Git receives a fixed command and a worktree-relative path as argv, without a shell.
			check := exec.CommandContext(ctx, "git", "ls-tree", "--name-only", "HEAD", "--", path)
			check.Dir = worktreeRoot
			found, err := check.Output()
			if err != nil {
				return nil, fmt.Errorf("failed to inspect committed .revylignore: %w", err)
			}
			if len(found) > 0 {
				selectedPath = path
				break
			}
			continue
		}
		if _, err := os.Stat(filepath.Join(worktreeRoot, filepath.FromSlash(path))); err == nil {
			selectedPath = path
			break
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to inspect .revylignore: %w", err)
		}
	}
	if selectedPath == "" {
		return nil, nil
	}
	ignorePath := filepath.Join(worktreeRoot, filepath.FromSlash(selectedPath))
	var indexPath string
	if committed {
		indexDir, err := os.MkdirTemp("", "revyl-source-index-*")
		if err != nil {
			return nil, fmt.Errorf("failed to create temporary Git index: %w", err)
		}
		defer os.RemoveAll(indexDir)
		// #nosec G204 -- Git receives a fixed command and a worktree-relative path as argv, without a shell.
		show := exec.CommandContext(ctx, "git", "show", "HEAD:"+selectedPath)
		show.Dir = worktreeRoot
		rules, err := show.Output()
		if err != nil {
			return nil, fmt.Errorf("failed to read committed .revylignore: %w", err)
		}
		ignorePath = filepath.Join(indexDir, ".revylignore")
		if err := os.WriteFile(ignorePath, rules, 0o600); err != nil {
			return nil, fmt.Errorf("failed to prepare committed .revylignore: %w", err)
		}
		indexPath = filepath.Join(indexDir, "index")
		cmd := exec.CommandContext(ctx, "git", "read-tree", "HEAD")
		cmd.Dir = worktreeRoot
		cmd.Env = append(cmd.Environ(), "GIT_INDEX_FILE="+indexPath)
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("failed to read committed source tree for .revylignore: %w", err)
		}
	}

	args := []string{"ls-files", "-z", "--cached", "--ignored", "--exclude-from=" + ignorePath}
	if !committed {
		args = append(args, "--others")
	}
	// #nosec G204 -- Git receives a fixed flag set and a single ignore-file path, without a shell.
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = worktreeRoot
	if committed {
		cmd.Env = append(cmd.Environ(), "GIT_INDEX_FILE="+indexPath)
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("failed to match .revylignore against source files: %w", err)
	}
	ignoredFiles := make(map[string]bool)
	for _, raw := range bytes.Split(out, []byte{0}) {
		if len(raw) > 0 {
			ignoredFiles[string(raw)] = true
		}
	}
	return ignoredFiles, nil
}

func createRepoBackedSourcePatch(cwd string) (string, bool, error) {
	tmpFile, err := os.CreateTemp("", "revyl-source-patch-*.patch")
	if err != nil {
		return "", false, fmt.Errorf("failed to create temp patch: %w", err)
	}
	defer tmpFile.Close()

	cmd := exec.Command("git", "diff", "--binary", "HEAD")
	cmd.Dir = cwd
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		os.Remove(tmpFile.Name())
		return "", false, fmt.Errorf("git diff failed: %w\n%s", err, stderr.String())
	}
	if _, err := tmpFile.Write(out); err != nil {
		os.Remove(tmpFile.Name())
		return "", false, fmt.Errorf("failed to write patch: %w", err)
	}
	return tmpFile.Name(), len(bytes.TrimSpace(out)) == 0, nil
}

func uploadRemoteBuildSourceFile(ctx context.Context, client *api.Client, appID uuid.UUID, filename, path string) (*api.RemoteBuildSourceUploadResponse, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("failed to stat %s: %w", filename, err)
	}
	resp, err := client.GetRemoteBuildUploadURL(ctx, appID, filename, info.Size())
	if err != nil {
		return nil, err
	}
	var fields map[string]string
	if resp.UploadFields != nil {
		fields = *resp.UploadFields
	}
	if err := client.UploadFileToPresignedPost(ctx, resp.UploadUrl, fields, path); err != nil {
		return nil, err
	}
	return resp, nil
}

func createSourceArchiveIncludingWorkingTree(cwd, projectRoot string, applyRevylIgnore bool) (string, error) {
	return packageWorkingTree(context.Background(), cwd, projectRoot, applyRevylIgnore, false)
}

func packageWorkingTree(ctx context.Context, cwd, projectRoot string, applyRevylIgnore, includeGit bool) (string, error) {
	files, err := listWorkingTreeSnapshotFiles(cwd)
	if err != nil {
		return "", err
	}
	var clone string
	if includeGit {
		ctx, cancel := context.WithTimeout(ctx, sourceArchiveGitTimeout)
		defer cancel()
		submodules, err := listSubmoduleFiles(ctx, cwd)
		if err != nil {
			return "", err
		}
		ignored, err := listRevylIgnoredExtraFiles(cwd, projectRoot, append(submodules, ".git/"))
		if err != nil {
			return "", err
		}
		for _, name := range submodules {
			if !ignored[name] {
				files = append(files, name)
			}
		}
		if !ignored[".git/"] {
			clone, err = os.MkdirTemp("", "revyl-shallow-*")
			if err != nil {
				return "", err
			}
			defer os.RemoveAll(clone)
			if err := prepareArchiveGit(ctx, cwd, clone); err != nil {
				return "", err
			}
		}
	}
	if applyRevylIgnore {
		ignoredFiles, err := listRevylIgnoredFiles(cwd, projectRoot, false)
		if err != nil {
			return "", err
		}
		if len(ignoredFiles) > 0 {
			if clone != "" {
				ui.PrintWarning("The uploaded Git commit can still contain tracked files excluded by .revylignore. Add .git/ to .revylignore to omit Git metadata.")
			}
			includedFiles := files[:0]
			for _, file := range files {
				if !ignoredFiles[filepath.ToSlash(file)] {
					includedFiles = append(includedFiles, file)
				}
			}
			files = includedFiles
		}
	}
	if len(files) == 0 {
		return "", fmt.Errorf("no source files found to archive")
	}

	tmpFile, err := os.CreateTemp("", "revyl-dev-source-*.tar.gz")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}
	defer tmpFile.Close()

	gz := gzip.NewWriter(tmpFile)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()

	if clone != "" {
		if err := tw.AddFS(os.DirFS(clone)); err != nil {
			os.Remove(tmpFile.Name())
			return "", fmt.Errorf("archive shallow Git metadata: %w", err)
		}
	}
	for _, rel := range files {
		fullPath := filepath.Join(cwd, rel)
		info, statErr := os.Lstat(fullPath)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				continue
			}
			os.Remove(tmpFile.Name())
			return "", fmt.Errorf("failed to stat %s: %w", rel, statErr)
		}
		if info.IsDir() {
			continue
		}

		linkTarget := ""
		if info.Mode()&os.ModeSymlink != 0 {
			target, readErr := os.Readlink(fullPath)
			if readErr != nil {
				os.Remove(tmpFile.Name())
				return "", fmt.Errorf("failed to read symlink %s: %w", rel, readErr)
			}
			linkTarget = target
		}

		header, headerErr := tar.FileInfoHeader(info, linkTarget)
		if headerErr != nil {
			os.Remove(tmpFile.Name())
			return "", fmt.Errorf("failed to create tar header for %s: %w", rel, headerErr)
		}
		header.Name = filepath.ToSlash(rel)
		if writeErr := tw.WriteHeader(header); writeErr != nil {
			os.Remove(tmpFile.Name())
			return "", fmt.Errorf("failed to write tar header for %s: %w", rel, writeErr)
		}

		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		f, openErr := os.Open(fullPath)
		if openErr != nil {
			os.Remove(tmpFile.Name())
			return "", fmt.Errorf("failed to open %s: %w", rel, openErr)
		}
		_, copyErr := io.Copy(tw, f)
		closeErr := f.Close()
		if copyErr != nil {
			os.Remove(tmpFile.Name())
			return "", fmt.Errorf("failed to archive %s: %w", rel, copyErr)
		}
		if closeErr != nil {
			os.Remove(tmpFile.Name())
			return "", fmt.Errorf("failed to close %s: %w", rel, closeErr)
		}
	}

	if err := tw.Close(); err != nil {
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("failed to close tar archive: %w", err)
	}
	if err := gz.Close(); err != nil {
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("failed to close gzip archive: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("failed to close source archive: %w", err)
	}

	info, err := os.Stat(tmpFile.Name())
	if err != nil {
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("failed to stat archive: %w", err)
	}
	if info.Size() < 100 {
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("working tree archive produced an empty or near-empty archive (%d bytes)", info.Size())
	}

	return tmpFile.Name(), nil
}

func listWorkingTreeSnapshotFiles(cwd string) ([]string, error) {
	cmd := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = cwd
	out, err := cmd.Output()
	if err != nil {
		files, fallbackErr := listStandaloneSourceFiles(cwd)
		if fallbackErr != nil {
			return nil, fmt.Errorf("failed to list git-tracked source files: %w", err)
		}
		return files, nil
	}

	seen := map[string]bool{}
	files := []string{}
	for _, raw := range bytes.Split(out, []byte{0}) {
		rel := strings.TrimSpace(string(raw))
		if rel == "" || seen[rel] {
			continue
		}
		if filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
			return nil, fmt.Errorf("unsafe source path from git: %s", rel)
		}
		fullPath := filepath.Join(cwd, rel)
		info, statErr := os.Lstat(fullPath)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				continue
			}
			return nil, fmt.Errorf("failed to inspect %s: %w", rel, statErr)
		}
		if info.IsDir() {
			continue
		}
		seen[rel] = true
		files = append(files, rel)
	}
	sort.Strings(files)
	if len(files) == 0 {
		return listStandaloneSourceFiles(cwd)
	}
	return files, nil
}

func prepareArchiveGit(ctx context.Context, root, clone string) error {
	env := []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	// #nosec G204 -- Both paths are local directories after Git's option terminator.
	cmd := exec.CommandContext(ctx, "git", "clone", "--template=", "--no-local", "--depth=1", "--no-checkout", "--no-tags", "--", root, clone)
	cmd.Env = env
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("create shallow Git archive: %w; check that the worktree has a commit", err)
	}
	remove := exec.CommandContext(ctx, "git", "remote", "remove", "origin")
	remove.Env = env
	remove.Dir = clone
	if err := remove.Run(); err != nil {
		return fmt.Errorf("remove local Git origin: %w", err)
	}
	if err := os.RemoveAll(filepath.Join(clone, ".git", "logs")); err != nil {
		return fmt.Errorf("remove local Git reflogs: %w", err)
	}
	index := exec.CommandContext(ctx, "git", "read-tree", "HEAD")
	index.Env = env
	index.Dir = clone
	if err := index.Run(); err != nil {
		return fmt.Errorf("index uploaded Git commit: %w", err)
	}
	return nil
}

func listSubmoduleFiles(ctx context.Context, root string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "submodule", "foreach", "--quiet", "--recursive", `printf '%s\0' "$displaypath"`)
	cmd.Dir = root
	paths, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list checked-out submodules: %w", err)
	}
	var files []string
	for _, path := range strings.Split(string(paths), "\x00") {
		if path == "" {
			continue
		}
		ls := exec.CommandContext(ctx, "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
		ls.Dir = filepath.Join(root, path)
		out, err := ls.Output()
		if err != nil {
			return nil, fmt.Errorf("list files in submodule %s: %w", path, err)
		}
		for _, name := range strings.Split(string(out), "\x00") {
			if name != "" {
				files = append(files, path+"/"+name)
			}
		}
	}
	return files, nil
}

func listRevylIgnoredExtraFiles(worktreeRoot, projectRoot string, files []string) (map[string]bool, error) {
	ignorePath, err := workingTreeRevylIgnorePath(worktreeRoot, projectRoot)
	if err != nil || ignorePath == "" {
		return nil, err
	}
	gitDir, err := os.MkdirTemp("", "revyl-submodule-ignore-*")
	if err != nil {
		return nil, fmt.Errorf("failed to match .revylignore against submodule files: %w", err)
	}
	defer os.RemoveAll(gitDir)
	ctx, cancel := context.WithTimeout(context.Background(), sourceArchiveGitTimeout)
	defer cancel()
	// #nosec G204 -- Git receives a fixed command and a temporary directory path as argv, without a shell.
	if err := exec.CommandContext(ctx, "git", "init", "-q", "--bare", filepath.Join(gitDir, "repo.git")).Run(); err != nil {
		return nil, fmt.Errorf("failed to match .revylignore against submodule files: %w", err)
	}
	emptyWorkTree := filepath.Join(gitDir, "work-tree")
	if err := os.Mkdir(emptyWorkTree, 0o700); err != nil {
		return nil, fmt.Errorf("failed to match .revylignore against submodule files: %w", err)
	}
	// #nosec G204 -- Git receives a fixed flag set and local paths as argv, without a shell.
	cmd := exec.CommandContext(ctx, "git", "--git-dir="+filepath.Join(gitDir, "repo.git"), "--work-tree="+emptyWorkTree,
		"-c", "core.excludesFile="+ignorePath, "check-ignore", "--no-index", "--verbose", "-z", "--stdin")
	cmd.Dir = emptyWorkTree
	cmd.Stdin = strings.NewReader(strings.Join(files, "\x00") + "\x00")
	out, err := cmd.Output()
	var exitErr *exec.ExitError
	if err != nil && !(errors.As(err, &exitErr) && exitErr.ExitCode() == 1) {
		return nil, fmt.Errorf("failed to match .revylignore against submodule files: %w", err)
	}
	ignored := make(map[string]bool)
	fields := bytes.Split(out, []byte{0})
	for i := 0; i+3 < len(fields); i += 4 {
		source, pattern, path := string(fields[i]), string(fields[i+2]), string(fields[i+3])
		if filepath.Clean(source) == filepath.Clean(ignorePath) && !strings.HasPrefix(pattern, "!") {
			ignored[path] = true
		}
	}
	return ignored, nil
}

func workingTreeRevylIgnorePath(worktreeRoot, projectRoot string) (string, error) {
	projectRelativePath, err := filepath.Rel(worktreeRoot, projectRoot)
	if err != nil || projectRelativePath == ".." || strings.HasPrefix(projectRelativePath, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("project root must be inside the Git worktree")
	}
	for _, path := range []string{filepath.Join(projectRelativePath, ".revylignore"), ".revylignore"} {
		fullPath := filepath.Join(worktreeRoot, path)
		if _, err := os.Stat(fullPath); err == nil {
			return fullPath, nil
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("failed to inspect .revylignore: %w", err)
		}
	}
	return "", nil
}

func listStandaloneSourceFiles(cwd string) ([]string, error) {
	files := []string{}
	err := filepath.WalkDir(cwd, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		rel, err := filepath.Rel(cwd, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)

		if shouldSkipStandaloneSourcePath(rel, entry) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list standalone source files: %w", err)
	}
	sort.Strings(files)
	return files, nil
}

func shouldSkipStandaloneSourcePath(rel string, entry os.DirEntry) bool {
	base := pathBase(rel)
	if base == ".DS_Store" || base == "MODULE.bazel.lock" {
		return true
	}
	if strings.HasSuffix(rel, ".xcuserstate") {
		return true
	}

	if entry.IsDir() {
		switch base {
		case ".git", ".gradle", ".kotlin", ".dart_tool", ".expo", ".next", "build", "DerivedData", "dist", "node_modules", "Pods":
			return true
		}
		if strings.HasSuffix(rel, ".xcuserdata") {
			return true
		}
	}

	switch rel {
	case ".revyl/.dev-push-manifest.json",
		".revyl/.dev-status.json",
		".revyl/applied-session-profiles.json",
		".revyl/applied-session-profiles.lock",
		".revyl/before-session-values.json",
		".revyl/device-sessions.json":
		return true
	}
	return strings.HasPrefix(rel, ".revyl/dev-sessions/") ||
		strings.HasPrefix(rel, ".revyl/.applied-session-profiles-")
}

func pathBase(rel string) string {
	if idx := strings.LastIndex(rel, "/"); idx >= 0 {
		return rel[idx+1:]
	}
	return rel
}

// stringPtrOrNil returns a pointer to s if non-empty, or nil.
func stringPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// boolPtrOrNil returns a pointer to b if true, or nil (omit from JSON).
func boolPtrOrNil(b bool) *bool {
	if !b {
		return nil
	}
	return &b
}

func remoteBuildRequestSource(repoSource *config.BuildSource, sourceKey string, patchKey string, archiveCommitSHA string) (api.RemoteBuildRequest_Source, error) {
	var source api.RemoteBuildRequest_Source
	if repoSource != nil {
		lfs := repoSource.LFS
		if err := source.FromRemoteBuildGitSource(api.RemoteBuildGitSource{
			RepoUrl:  repoSource.RepoURL,
			Ref:      stringPtrOrNil(repoSource.Ref),
			Lfs:      &lfs,
			PatchKey: stringPtrOrNil(patchKey),
		}); err != nil {
			return source, err
		}
		return source, nil
	}

	sourceKey = strings.TrimSpace(sourceKey)
	if sourceKey == "" {
		return source, fmt.Errorf("remote build source is required")
	}
	if err := source.FromRemoteBuildArchiveSource(api.RemoteBuildArchiveSource{
		Key:       sourceKey,
		CommitSha: stringPtrOrNil(archiveCommitSHA),
	}); err != nil {
		return source, err
	}
	return source, nil
}

func uploadedSourceKey(resp *api.RemoteBuildSourceUploadResponse) string {
	if resp == nil {
		return ""
	}
	return strings.TrimSpace(resp.SourceKey)
}

// headSourceCommit reads HEAD's hash and subject at root, to show beside a
// build of an uploaded source archive. Callers read it before packaging, so it
// names the commit the archive started from. It is empty outside a Git
// checkout, and is recorded even when the archive also holds uncommitted
// changes.
func headSourceCommit(ctx context.Context, root string) api.SourceCommit {
	commitSHA, err := resolveHeadCommitSHA(ctx, root)
	if err != nil {
		return api.SourceCommit{}
	}
	gitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	command := exec.CommandContext(gitCtx, "git", "log", "-1", "--format=%s")
	command.Dir = root
	subject, err := command.Output()
	if err != nil {
		return api.SourceCommit{SHA: commitSHA}
	}
	return api.SourceCommit{SHA: commitSHA, Subject: strings.TrimSpace(string(subject))}
}

// committedArchiveHead returns HEAD's full commit SHA when an archive packaged
// from root holds exactly HEAD's committed files, and "" when it may hold
// uncommitted changes, came from a folder Git does not track, or HEAD cannot be
// resolved. Native builds never require a source commit, so an unknown
// revision is omitted rather than failing. Callers compare the result before
// and after packaging so a checkout during packaging records nothing.
func committedArchiveHead(ctx context.Context, root string, archiveIncludesWorkingTree, includeGit bool) string {
	if archiveIncludesWorkingTree {
		gitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		tracked := exec.CommandContext(gitCtx, "git", "ls-files", "--cached", "--", ".")
		tracked.Dir = root
		trackedFiles, err := tracked.Output()
		if err != nil || len(bytes.TrimSpace(trackedFiles)) == 0 {
			return ""
		}
		status := exec.CommandContext(gitCtx, "git", "status", "--porcelain", "--untracked-files=all")
		if includeGit {
			status.Args = append(status.Args, "--ignore-submodules=none")
		}
		status.Args = append(status.Args, "--", ".")
		status.Dir = root
		changes, err := status.Output()
		if err != nil || len(bytes.TrimSpace(changes)) > 0 {
			return ""
		}
	}
	commitSHA, err := resolveHeadCommitSHA(ctx, root)
	if err != nil {
		return ""
	}
	return commitSHA
}

// checkDirtyTree reports whether the git working tree has uncommitted
// (modified, staged, or untracked) files.  Returns false on any git
// error so the build can proceed optimistically.
//
// Parameters:
//   - cwd: Directory inside the git repo.
//
// Returns:
//   - dirty: true if uncommitted changes exist.
//   - count: number of dirty files detected.
func checkDirtyTree(cwd string) (bool, int) {
	cmd := exec.Command("git", "status", "--porcelain", ".")
	cmd.Dir = cwd
	out, err := cmd.Output()
	if err != nil {
		return false, 0
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return false, 0
	}
	lines := strings.Split(trimmed, "\n")
	return true, len(lines)
}

func remoteBuildStartDeviceCommand(resolved remoteBuildPlatformConfig, status *api.RemoteBuildStatusResponse) string {
	command := fmt.Sprintf("revyl device start --platform %s --app-id %s", resolved.Platform, resolved.AppID)
	if status != nil && status.VersionId != nil && *status.VersionId != "" {
		return command + " --build-version-id " + *status.VersionId
	}
	return command
}
