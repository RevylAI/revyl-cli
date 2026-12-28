package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/build"
	"github.com/revyl/cli/internal/ui"
)

// deviceLocalBuild returns the build file --file names and the platform its
// extension implies, or an empty path without --file.
func deviceLocalBuild(cmd *cobra.Command) (path, platform string, err error) {
	file, _ := cmd.Flags().GetString("file")
	if file = strings.TrimSpace(file); file == "" {
		return "", "", nil
	}
	for _, other := range []string{"build-version-id", "app-url", "build-selection", allBranchesFlagName} {
		if cmd.Flags().Changed(other) {
			return "", "", usageErrorf("--file uploads a new build and installs that one, so it can't be combined with --%s", other)
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", fmt.Errorf("failed to get current directory: %w", err)
	}
	path, err = build.ResolveArtifactPath(cwd, file)
	if err != nil {
		return "", "", usageErrorf("--file: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", "", fmt.Errorf("cannot read --file %s: %w", path, err)
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ipa":
		return "", "", usageErrorf("--file %s is a build for real iPhones; pass a simulator .app or a zipped .app.zip", file)
	case ".aab":
		return "", "", usageErrorf("--file %s is an Android App Bundle, which can't be installed; pass an .apk", file)
	}
	if platform = build.PlatformFromFilePath(path); platform == "" || (info.IsDir() && !build.IsAppBundle(path)) {
		return "", "", usageErrorf("--file %s is not an app build; pass an .apk, a simulator .app or a zipped .app.zip", file)
	}
	return path, platform, nil
}

// uploadDeviceLocalBuild uploads a build file to appRef, or to the project's
// app without one, and returns the new build's version ID. appFlag is the flag
// that names the app on this command.
func uploadDeviceLocalBuild(ctx context.Context, cmd *cobra.Command, client *api.Client, path, platform, appRef, appFlag string) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get current directory: %w", err)
	}
	jsonOutput, _ := cmd.Flags().GetBool("json")
	appID, err := resolveUploadApp(cmd, client, cwd, platform, appRef, appFlag, ui.IsInteractive() && !jsonOutput)
	if err != nil {
		return "", err
	}
	gitBranchName, err := commandGitBranch(cmd, cwd)
	if err != nil {
		return "", err
	}
	if !jsonOutput {
		ui.StartSpinner(fmt.Sprintf("Uploading %s...", filepath.Base(path)))
		defer ui.StopSpinner()
	}
	_, _, uploaded, err := uploadExistingArtifactWithMetadata(ctx, client, path, appID, cwd,
		build.CollectMetadataWithContext(ctx, cwd, "", platform, 0),
		projectDevInvocation{BranchName: commandBuildBranch(cmd), GitBranchName: gitBranchName})
	if err != nil {
		return "", err
	}
	return uploaded.VersionID, nil
}
