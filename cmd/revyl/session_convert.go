package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/execution"
	"github.com/revyl/cli/internal/ui"
)

const sessionCompilePollInterval = 1500 * time.Millisecond

type sessionConvertResult struct {
	SessionID            string   `json:"session_id"`
	JobID                string   `json:"job_id"`
	TestID               string   `json:"test_id,omitempty"`
	TestName             string   `json:"test_name"`
	TestURL              string   `json:"test_url,omitempty"`
	Platform             string   `json:"platform"`
	BuildID              string   `json:"build_id,omitempty"`
	BranchID             string   `json:"branch_id,omitempty"`
	AppID                string   `json:"app_id,omitempty"`
	BlocksCount          int      `json:"blocks_count"`
	LocalPath            string   `json:"local_path,omitempty"`
	Warnings             []string `json:"warnings,omitempty"`
	DryRun               bool     `json:"dry_run,omitempty"`
	TotalActionsCompiled int      `json:"total_actions_compiled,omitempty"`
}

func runCreateTestFromSession(cmd *cobra.Command, args []string) error {
	sessionID := strings.TrimSpace(createTestFromSession)
	if sessionID == "" {
		return fmt.Errorf("--from-session requires a session id")
	}
	if createTestInteractive {
		return fmt.Errorf("--interactive cannot be combined with --from-session")
	}

	jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json")

	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get current directory: %w", err)
	}
	project, err := config.ResolveProjectContext(cwd, "")
	if err != nil {
		return actionableLocalConfigError(err)
	}

	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}
	devMode, _ := cmd.Root().PersistentFlags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)

	testsDir := project.TestsDir

	session, err := client.GetDeviceSessionByID(cmd.Context(), sessionID)
	if err != nil {
		return fmt.Errorf("failed to load session %s: %w", sessionID, err)
	}

	platform := resolveSessionConvertPlatform(createTestPlatform, session)
	if platform != "ios" && platform != "android" && platform != "web" {
		return fmt.Errorf("could not resolve platform for session %s: pass --platform ios, android, or web", sessionID)
	}

	appID, err := resolveSessionConvertAppID(project.Aggregate, session, platform)
	if err != nil {
		return err
	}
	if appID == "" {
		return fmt.Errorf("app is required for session conversion: pass --app <app-id> or configure a %s app in a build profile", platform)
	}

	appName, err := resolveSessionConvertAppName(cmd.Context(), client, session, appID)
	if err != nil {
		return err
	}
	savedSelection, err := execution.ResolveSavedBuildSelection(cmd.Context(), client, appID, createTestBranch, "", createTestBuildSelection, createTestBuildID)
	if err != nil {
		return err
	}

	if !jsonOutput {
		ui.PrintInfo("Compiling session %s into test steps...", sessionID)
	}

	startResp, err := client.StartRecordingCompile(cmd.Context(), &api.CompileRecordingRequest{
		SourceType: api.CompileSourceTypeSession,
		SourceId:   sessionID,
	})
	if err != nil {
		return fmt.Errorf("failed to start session compilation: %w", err)
	}

	status, err := waitForSessionCompile(cmd.Context(), client, startResp.JobId, time.Duration(createTestCompileTimeout)*time.Second, jsonOutput)
	if err != nil {
		return err
	}
	if status.Result == nil {
		return fmt.Errorf("session compilation finished without a result")
	}
	if status.Result.Blocks == nil || len(*status.Result.Blocks) == 0 {
		return fmt.Errorf("session compilation produced no test blocks")
	}

	blocks := normalizeCompiledBlocksForCreate(*status.Result.Blocks)
	testName := resolveSessionConvertTestName(args, status.Result, appName)
	if err := validateResourceName(testName, "test"); err != nil {
		return err
	}

	if err := ensureSessionConvertLocalPathAvailable(testsDir, testName); err != nil {
		return err
	}

	metadata := map[string]interface{}{
		"name":     testName,
		"platform": platform,
		"app_id":   appID,
	}
	if savedSelection != nil {
		metadata["branch_id"] = savedSelection.BranchID
		metadata["build_selection"] = savedSelection.BuildSelection
		metadata["pinned_build_id"] = savedSelection.PinnedBuildID
	}

	totalActionsCompiled := 0
	if status.Result.TotalActionsCompiled != nil {
		totalActionsCompiled = *status.Result.TotalActionsCompiled
	}
	warnings := []string{}
	if status.Result.Warnings != nil {
		warnings = *status.Result.Warnings
	}

	result := sessionConvertResult{
		SessionID:            sessionID,
		JobID:                startResp.JobId,
		TestName:             testName,
		Platform:             platform,
		AppID:                appID,
		BuildID:              session.BuildID,
		BranchID:             session.BranchID,
		BlocksCount:          len(blocks),
		Warnings:             warnings,
		DryRun:               createTestDryRun,
		TotalActionsCompiled: totalActionsCompiled,
	}

	if createTestDryRun {
		if jsonOutput {
			return printSessionConvertJSON(result)
		}
		ui.PrintSuccess("Compiled %d block(s) from %d action(s)", len(blocks), totalActionsCompiled)
		ui.PrintInfo("Dry-run mode - no test created")
		ui.PrintInfo("Test Name: %s", testName)
		ui.PrintInfo("Platform:  %s", platform)
		ui.PrintInfo("App:       %s (%s)", appName, appID)
		return nil
	}

	if !jsonOutput {
		ui.PrintInfo("Creating test '%s' (%s)...", testName, platform)
	}
	createResp, err := client.CreateTestFromBlocks(cmd.Context(), &api.CreateTestFromBlocksRequest{
		Blocks:   blocks,
		Metadata: metadata,
	})
	if err != nil {
		return fmt.Errorf("failed to create test from session: %w", err)
	}
	if !createResp.Success {
		message := strings.Join(createResp.Errors, "; ")
		if message == "" {
			message = "backend returned success=false"
		}
		return fmt.Errorf("failed to create test from session: %s", message)
	}

	if len(createTestTags) > 0 {
		_, tagErr := client.SyncTestTags(cmd.Context(), createResp.TestID, &api.CLISyncTagsRequest{
			TagNames: createTestTags,
		})
		if tagErr != nil && !jsonOutput {
			ui.PrintWarning("Failed to assign tags: %v", tagErr)
		} else if tagErr == nil && !jsonOutput {
			ui.PrintSuccess("Tagged: %s", strings.Join(createTestTags, ", "))
		}
	}

	localPath, err := saveSessionConvertedLocalTest(testsDir, testName, platform, appName, savedSelection, createResp.TestID, createTestTags, blocks)
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("Failed to save local YAML: %v", err))
		if !jsonOutput {
			ui.PrintWarning("Failed to save local YAML: %v", err)
		}
	}
	if err == nil {
		result.LocalPath = localPath
	}

	testURL := fmt.Sprintf("%s/tests/execute?testUid=%s", config.GetAppURL(devMode), url.QueryEscape(createResp.TestID))
	result.TestID = createResp.TestID
	result.TestURL = testURL

	if jsonOutput {
		return printSessionConvertJSON(result)
	}

	ui.PrintSuccess("Created test: %s (id: %s)", testName, createResp.TestID)
	if localPath != "" {
		ui.PrintSuccess("Saved %s", localPath)
	}
	for _, warning := range warnings {
		ui.PrintWarning("%s", warning)
	}

	ui.Println()
	if !createTestNoOpen {
		ui.PrintInfo("Opening test...")
		ui.PrintLink("Test", testURL)
		if err := ui.OpenBrowser(testURL); err != nil {
			ui.PrintWarning("Could not open browser: %v", err)
			ui.PrintInfo("Open manually: %s", testURL)
		}
	} else {
		ui.PrintInfo("Test URL: %s", testURL)
	}

	return nil
}

func waitForSessionCompile(ctx context.Context, client *api.Client, jobID string, timeout time.Duration, quiet bool) (*api.CompileRecordingStatusResponse, error) {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(sessionCompilePollInterval)
	defer ticker.Stop()

	lastStage := ""
	for {
		status, err := client.GetRecordingCompileStatus(ctx, jobID)
		if err != nil {
			return nil, fmt.Errorf("failed to poll session compilation: %w", err)
		}
		if !quiet && status.Status != lastStage {
			lastStage = status.Status
			ui.PrintInfo("Compile status: %s", status.Status)
		}
		switch status.Status {
		case string(api.CompileJobStatusCompleted):
			return status, nil
		case string(api.CompileJobStatusFailed):
			message := "session compilation failed"
			if status.Error != nil && strings.TrimSpace(*status.Error) != "" {
				message = *status.Error
			}
			return nil, fmt.Errorf("%s", message)
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("session compilation timed out after %s", timeout.Round(time.Second))
		case <-ticker.C:
		}
	}
}

func resolveSessionConvertPlatform(flagValue string, session *api.DeviceSessionDetail) string {
	if platform := strings.ToLower(strings.TrimSpace(flagValue)); platform != "" {
		return platform
	}
	if session != nil && session.Platform != nil {
		return strings.ToLower(strings.TrimSpace(*session.Platform))
	}
	if session != nil {
		return strings.ToLower(strings.TrimSpace(metadataString(session.SourceMetadata, "platform")))
	}
	return ""
}

func resolveSessionConvertAppID(aggregate *config.NormalizedProjectAggregate, session *api.DeviceSessionDetail, platform string) (string, error) {
	if appID := strings.TrimSpace(createTestAppID); appID != "" {
		return appID, nil
	}
	if session != nil {
		if session.AppID != "" {
			return session.AppID, nil
		}
		if appID := metadataString(session.SourceMetadata, "app_id"); appID != "" {
			return appID, nil
		}
	}
	if aggregate == nil {
		return "", nil
	}

	configured := map[string]struct{}{}
	for _, profile := range aggregate.Profiles {
		for _, configuration := range profile.Configurations {
			if configuration.Platform != platform || configuration.AppID == nil {
				continue
			}
			if appID := strings.TrimSpace(*configuration.AppID); appID != "" {
				configured[appID] = struct{}{}
			}
		}
	}
	if len(configured) == 0 {
		return "", nil
	}
	if len(configured) > 1 {
		return "", fmt.Errorf("multiple %s apps are configured; pass --app <app-id> for session conversion", platform)
	}
	for appID := range configured {
		return appID, nil
	}
	return "", nil
}

func resolveSessionConvertAppName(ctx context.Context, client *api.Client, session *api.DeviceSessionDetail, appID string) (string, error) {
	if session != nil && metadataString(session.SourceMetadata, "app_id") == appID && (session.AppID == "" || session.AppID == appID) {
		if name := metadataString(session.SourceMetadata, "app_name"); name != "" {
			return name, nil
		}
	}

	appInfo, err := client.GetApp(ctx, appID)
	if err != nil {
		return "", fmt.Errorf("failed to resolve app %s: %w", appID, err)
	}
	if strings.TrimSpace(appInfo.Name) == "" {
		return "", fmt.Errorf("app %s has no name", appID)
	}
	return appInfo.Name, nil
}

func resolveSessionConvertTestName(args []string, result *api.CompileResult, appName string) string {
	if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
		return strings.TrimSpace(args[0])
	}
	if result != nil && result.SuggestedTitle != nil && strings.TrimSpace(*result.SuggestedTitle) != "" {
		return strings.TrimSpace(*result.SuggestedTitle)
	}
	if appName != "" {
		return appName + " Session Test"
	}
	return "Compiled Session Test"
}

func metadataString(metadata map[string]interface{}, key string) string {
	if metadata == nil {
		return ""
	}
	value, ok := metadata[key]
	if !ok || value == nil {
		return ""
	}
	if str, ok := value.(string); ok {
		return strings.TrimSpace(str)
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func normalizeCompiledBlocksForCreate(blocks []map[string]interface{}) []map[string]interface{} {
	normalized := make([]map[string]interface{}, 0, len(blocks))
	for _, block := range blocks {
		normalized = append(normalized, normalizeCompiledBlockForCreate(block))
	}
	return normalized
}

func normalizeCompiledBlockForCreate(block map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(block)+1)
	for key, value := range block {
		out[key] = value
	}

	switch strings.ToLower(strings.TrimSpace(metadataString(out, "type"))) {
	case "manual", "validation", "extraction", "code_execution", "module_import", "if", "while":
	default:
		out["type"] = "instructions"
	}

	return out
}

func ensureSessionConvertLocalPathAvailable(testsDir, testName string) error {
	path := filepath.Join(testsDir, testName+".yaml")
	if createTestForce {
		if _, err := config.LoadLocalTest(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s can't be read: %w; --force keeps its test.session_profile, so fix or delete the file", path, err)
		}
		return nil
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("test %q already exists locally at %s (use --force to overwrite local YAML)", testName, path)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to inspect local test path %s: %w", path, err)
	}
	return nil
}

func saveSessionConvertedLocalTest(testsDir, testName, platform, appName string, selection *api.SavedBuildSelection, testID string, tags []string, blocks []map[string]interface{}) (string, error) {
	if err := os.MkdirAll(testsDir, 0755); err != nil {
		return "", err
	}

	localBlocks, err := convertCompiledBlocksToLocalBlocks(blocks)
	if err != nil {
		return "", err
	}

	localTest := &config.LocalTest{
		Meta: config.TestMeta{RemoteID: testID},
		Test: config.TestDefinition{
			Metadata: config.TestMetadata{
				Name:     testName,
				Platform: platform,
				Tags:     tags,
			},
			Build: config.TestBuildConfig{
				Name: appName,
			},
			Blocks: localBlocks,
		},
	}

	if selection != nil {
		localTest.Test.Build.BuildSelection = string(selection.BuildSelection)
		if selection.BranchID != nil {
			localTest.Test.Build.BranchID = *selection.BranchID
		}
		if selection.PinnedBuildID != nil {
			localTest.Test.Build.PinnedBuildID = *selection.PinnedBuildID
		}
	}
	path := filepath.Join(testsDir, testName+".yaml")
	existing, err := config.LoadLocalTest(path)
	switch {
	case err == nil:
		localTest.Test.SessionProfile = existing.Test.SessionProfile
	case !errors.Is(err, os.ErrNotExist):
		return "", err
	}
	if err := config.SaveLocalTest(path, localTest); err != nil {
		return "", err
	}
	return path, nil
}

func convertCompiledBlocksToLocalBlocks(blocks []map[string]interface{}) ([]config.TestBlock, error) {
	data, err := json.Marshal(blocks)
	if err != nil {
		return nil, err
	}
	var localBlocks []config.TestBlock
	if err := json.Unmarshal(data, &localBlocks); err != nil {
		return nil, err
	}
	return localBlocks, nil
}

func printSessionConvertJSON(result sessionConvertResult) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}
