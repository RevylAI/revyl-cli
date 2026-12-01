// Package main provides the upgrade command for CLI self-update.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/skillcatalog"
	"github.com/revyl/cli/internal/ui"
)

const (
	// GitHubOwner is the GitHub organization/user that owns the CLI repo.
	GitHubOwner = "RevylAI"

	// GitHubRepo is the GitHub repository name.
	GitHubRepo = "revyl-cli"

	// GitHubAPIURL is the base URL for GitHub API.
	GitHubAPIURL = "https://api.github.com"

	// GitHubWebURL is the base URL for github.com pages, whose latest-release
	// redirect is not subject to the unauthenticated REST API rate limit.
	GitHubWebURL = "https://github.com"

	// GitHubReleasesURL is the URL for downloading releases.
	GitHubReleasesURL = "https://github.com/RevylAI/revyl-cli/releases/download"
)

// GitHubRelease represents a GitHub release from the API.
type GitHubRelease struct {
	TagName     string    `json:"tag_name"`
	Name        string    `json:"name"`
	Prerelease  bool      `json:"prerelease"`
	Draft       bool      `json:"draft"`
	PublishedAt time.Time `json:"published_at"`
	HTMLURL     string    `json:"html_url"`
}

type gitHubAPIErrorResponse struct {
	Message          string `json:"message"`
	DocumentationURL string `json:"documentation_url"`
}

// UpgradeResult contains the result of an upgrade check or operation.
type UpgradeResult struct {
	// CurrentVersion is the currently installed version.
	CurrentVersion string `json:"current_version"`

	// LatestVersion is the latest available version.
	LatestVersion string `json:"latest_version"`

	// UpdateAvailable is true if a newer version exists.
	UpdateAvailable bool `json:"update_available"`

	// InstallMethod describes how the CLI was installed.
	InstallMethod string `json:"install_method"`

	// UpgradeCommand is the command to run to upgrade (for package managers).
	UpgradeCommand string `json:"upgrade_command,omitempty"`

	// Message is a human-readable status message.
	Message string `json:"message"`
}

var (
	upgradeCheckOnly  bool
	upgradeForce      bool
	upgradeOutputJSON bool
	upgradePrerelease bool

	gitHubAPIBaseURL      = GitHubAPIURL
	gitHubWebBaseURL      = GitHubWebURL
	gitHubReleasesBaseURL = GitHubReleasesURL
	gitHubMaxRetries      = 2
	gitHubRetryBaseDelay  = 500 * time.Millisecond
	gitHubRetryMaxDelay   = 5 * time.Second

	// brewCommandRunner creates exec.Cmd instances for brew commands.
	// Overridden in tests to avoid running actual brew.
	brewCommandRunner = exec.Command

	// detectInstallMethodFn resolves the install method. Overridden in tests to
	// force a deterministic upgrade path without depending on the test binary's
	// location on disk.
	detectInstallMethodFn = detectInstallMethod

	// performSelfUpdateFn downloads and installs a new version. Overridden in
	// tests to avoid replacing the running binary and to inspect the context
	// handed to the download phase.
	performSelfUpdateFn = performSelfUpdate

	upgradeExecutablePathFn = os.Executable
)

// upgradeCmd checks for and installs CLI updates.
var upgradeCmd = &cobra.Command{
	Use:   "upgrade",
	Short: "Upgrade Revyl CLI to the latest version",
	Long: `Check for and install updates to the Revyl CLI.

BEHAVIOR:
  - Detects how the CLI was installed (Homebrew, npm, pip, pipx, uv, install
    script or direct download)
  - Homebrew: runs brew update && brew upgrade revyl automatically
  - npm/npx/pip/pipx/uv/older Python packages: shows the upgrade command to run
  - Install script and direct downloads: downloads and replaces the binary
  - A binary this user cannot replace (for example a root-owned directory)
    shows: sudo revyl upgrade. One provided by an image, agent outpost,
    read-only filesystem or Nix store shows that its image or package owns
    updates. Neither downloads anything, and both exit 0
  - Resolves the latest release from the github.com release redirect, which
    is not subject to the GitHub API rate limit
  - Updates only the CLI; existing agent skills are left unchanged
  - Run revyl skill update separately to update installed skills

FLAGS:
  --check       Only check for updates, don't install
  --force       Force upgrade even if already on latest version
  --prerelease  Include pre-release versions

EXAMPLES:
  revyl upgrade              # Check and upgrade
  revyl upgrade --check      # Only check for updates
  revyl upgrade --force      # Force reinstall
  revyl upgrade --prerelease # Include beta versions`,
	Aliases: []string{"update"},
	RunE:    runUpgrade,
}

func init() {
	upgradeCmd.Flags().BoolVar(&upgradeCheckOnly, "check", false, "Only check for updates, don't install")
	upgradeCmd.Flags().BoolVar(&upgradeForce, "force", false, "Force upgrade even if on latest version")
	upgradeCmd.Flags().BoolVar(&upgradeOutputJSON, "json", false, "Output results as JSON")
	upgradeCmd.Flags().BoolVar(&upgradePrerelease, "prerelease", false, "Include pre-release versions")
}

// runUpgrade checks for and installs updates.
//
// Parameters:
//   - cmd: The cobra command being executed
//   - args: Command line arguments (unused)
//
// Returns:
//   - error: Any error that occurred.
func runUpgrade(cmd *cobra.Command, args []string) error {
	// Check if --json flag is set (either local or global)
	jsonOutput := upgradeOutputJSON
	if globalJSON, _ := cmd.Root().PersistentFlags().GetBool("json"); globalJSON {
		jsonOutput = true
	}

	result := UpgradeResult{
		CurrentVersion: version,
	}

	// Detect installation method
	result.InstallMethod = detectInstallMethodFn()

	if !jsonOutput {
		ui.PrintBanner(version)
		ui.PrintInfo("Checking for updates...")
		ui.Println()
	}

	// Resolve the latest release. The short timeout is scoped to the release
	// check only; the binary download phase uses its own (longer) per-request
	// HTTP client timeouts and must not inherit this deadline.
	fetchCtx, fetchCancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	release, err := fetchLatestRelease(fetchCtx, upgradePrerelease)
	fetchCancel()
	if err != nil {
		if jsonOutput {
			result.Message = fmt.Sprintf("Failed to check for updates: %v", err)
			outputJSON(result)
		} else {
			ui.PrintError("Failed to check for updates: %v", err)
		}
		return err
	}

	result.LatestVersion = release.TagName

	// Compare versions
	currentClean := strings.TrimPrefix(version, "v")
	latestClean := strings.TrimPrefix(release.TagName, "v")

	if currentClean == latestClean && !upgradeForce {
		result.UpdateAvailable = false
		result.Message = "Already on the latest version"

		if jsonOutput {
			outputJSON(result)
		} else {
			ui.PrintSuccess("Already on the latest version (%s)", release.TagName)
		}
		return nil
	}

	result.UpdateAvailable = true

	// Handle based on installation method
	switch result.InstallMethod {
	case "homebrew":
		result.UpgradeCommand = upgradeCommandForInstallMethod(result.InstallMethod)
		result.Message = "Update available via Homebrew"

		if jsonOutput {
			outputJSON(result)
			return nil
		}

		ui.PrintInfo("Current version: %s", version)
		ui.PrintInfo("Latest version:  %s", release.TagName)
		ui.Println()

		if upgradeCheckOnly {
			ui.PrintSuccess("Update available: %s -> %s", version, release.TagName)
			ui.PrintDim("  Run: revyl upgrade")
			return nil
		}

		if err := performBrewUpgrade(); err != nil {
			return err
		}
		printPostUpgradeSkillGuidance()
		printUpgradeNextSteps()
		return nil

	case "npm", "npx", "pipx", "uv", "pip":
		recordManagedInstallUpgrade(cmd)
		result.UpgradeCommand = upgradeCommandForInstallMethod(result.InstallMethod)
		result.Message = "Update available via " + result.InstallMethod

		if jsonOutput {
			outputJSON(result)
		} else {
			ui.PrintInfo("Current version: %s", version)
			ui.PrintInfo("Latest version:  %s", release.TagName)
			ui.Println()
			ui.PrintWarning("Installed via %s. Run:", result.InstallMethod)
			ui.PrintDim("  %s", result.UpgradeCommand)
		}
		return nil

	case "python":
		recordManagedInstallUpgrade(cmd)
		result.UpgradeCommand = upgradeCommandForInstallMethod(result.InstallMethod)
		result.Message = "Update available via the revyl Python package"

		if jsonOutput {
			outputJSON(result)
		} else {
			ui.PrintInfo("Current version: %s", version)
			ui.PrintInfo("Latest version:  %s", release.TagName)
			ui.Println()
			ui.PrintWarning("Installed by the revyl Python package. Run the command for the tool that installed revyl:")
			for _, command := range legacyPythonPackageUpgradeCommands {
				ui.PrintDim("  %s", command)
			}
		}
		return nil

	case installMethodReadOnly, installMethodManaged:
		recordManagedInstallUpgrade(cmd)
		result.UpgradeCommand = upgradeCommandForInstallMethod(result.InstallMethod)
		if execPath, err := upgradeExecutablePathFn(); result.InstallMethod == installMethodReadOnly && err == nil && !strings.ContainsAny(execPath, " '\"\\$`") {
			result.UpgradeCommand = "sudo " + execPath + " upgrade"
		}
		result.Message = managedInstallMessage(result.InstallMethod)

		if jsonOutput {
			outputJSON(result)
		} else {
			ui.PrintInfo("Current version: %s", version)
			ui.PrintInfo("Latest version:  %s", release.TagName)
			ui.Println()
			ui.PrintWarning("%s. Update with: %s", result.Message, result.UpgradeCommand)
		}
		return nil

	default:
		// Direct download - can self-update
		if jsonOutput {
			result.Message = "Update available"
			outputJSON(result)
			return nil
		}

		ui.PrintInfo("Current version: %s", version)
		ui.PrintInfo("Latest version:  %s", release.TagName)
		ui.Println()

		if upgradeCheckOnly {
			ui.PrintSuccess("Update available: %s -> %s", version, release.TagName)
			ui.PrintInfo("Run 'revyl upgrade' to install")
			return nil
		}

		// Perform self-update. Use the root context (no short deadline) so the
		// download is governed by downloadBinary's own 5-minute client timeout.
		_, err := performSelfUpdateFn(cmd.Context(), release.TagName)
		if err != nil {
			return err
		}
		printPostUpgradeSkillGuidance()
		printUpgradeNextSteps()
		return nil
	}
}

// upgradeCommandForInstallMethod returns the command that upgrades a CLI
// installed through installMethod. Install-script and direct-download binaries
// (and any location that cannot be classified) self-update in place through
// revyl upgrade.
func upgradeCommandForInstallMethod(installMethod string) string {
	switch installMethod {
	case "homebrew":
		return "brew upgrade revyl"
	case "npm":
		return "npm update -g @revyl/cli"
	case "npx":
		return "npx -y @revyl/cli@latest"
	case installMethodReadOnly:
		return "sudo revyl upgrade"
	case installMethodManaged:
		return "update the image or package that provides revyl"
	case "pipx":
		return "pipx upgrade revyl"
	case "uv":
		return "uv tool upgrade revyl"
	case "pip":
		return "pip install --upgrade revyl"
	case "python":
		return strings.Join(legacyPythonPackageUpgradeCommands, ", ") + " (use whichever one installed revyl)"
	default:
		return "revyl upgrade"
	}
}

// detectInstallMethod determines how the CLI was installed.
//
// Returns:
//   - string: The installation method (homebrew, npm, pipx, uv, pip, python, direct)
func detectInstallMethod() string {
	execPath, err := os.Executable()
	if err != nil {
		return "direct"
	}

	resolvedExecPath, err := filepath.EvalSymlinks(execPath)
	if err == nil {
		execPath = resolvedExecPath
	}

	method := detectInstallMethodForExecutable(execPath)
	if method != "direct" {
		return method
	}
	return classifyDirectInstall(execPath)
}

const (
	// installMethodReadOnly is a direct install whose binary this user cannot
	// replace, such as a root-owned /usr/local/bin.
	installMethodReadOnly = "read_only"

	// installMethodManaged is a binary that an image, agent outpost, read-only
	// filesystem or Nix store provides, so updates come from its owner.
	installMethodManaged = "managed"
)

// classifyDirectInstall reports whether revyl upgrade can replace the direct
// install at execPath in place, before anything is downloaded.
func classifyDirectInstall(execPath string) string {
	normalizedPath := filepath.ToSlash(execPath)
	if strings.HasPrefix(normalizedPath, "/opt/revyl/overlay/") || strings.HasPrefix(normalizedPath, "/nix/store/") {
		return installMethodManaged
	}
	err := executableReplaceBlocker(execPath)
	switch {
	case err == nil:
		return "direct"
	case errors.Is(err, syscall.EROFS):
		return installMethodManaged
	case errors.Is(err, fs.ErrPermission):
		return installMethodReadOnly
	default:
		return "direct"
	}
}

func managedInstallMessage(installMethod string) string {
	if installMethod == installMethodManaged {
		return "This Revyl CLI is managed by the image or package that installed it, so revyl upgrade cannot replace it"
	}
	return "This user cannot replace the installed Revyl CLI"
}

// recordManagedInstallUpgrade classifies an upgrade that the installation's
// own manager must perform as a completed command, not a failure.
func recordManagedInstallUpgrade(cmd *cobra.Command) {
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
		Domain:       "cli_upgrade",
		DomainStatus: "managed_install",
	})
}

// detectInstallMethodForExecutable classifies an installed executable by its
// path, then recognizes uv tool environments that UV_TOOL_DIR moved away from
// the default uv/tools/ location by the uv-receipt.toml at their root.
func detectInstallMethodForExecutable(execPath string) string {
	method := detectInstallMethodFromPath(execPath)
	if method != "pip" {
		return method
	}
	dir := filepath.Dir(execPath)
	for range 6 {
		if _, err := os.Stat(filepath.Join(dir, "uv-receipt.toml")); err == nil {
			return "uv"
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return method
}

var legacyPythonPackageUpgradeCommands = []string{"uv tool upgrade revyl", "pipx upgrade revyl", "pip install --upgrade revyl"}

var pythonPackageDownloadedBinaryName = regexp.MustCompile(`^revyl-(darwin|linux|windows)-(amd64|arm64)(\.exe)?$`)

// detectInstallMethodFromPath classifies install method from executable path.
func detectInstallMethodFromPath(execPath string) string {
	normalizedPath := strings.ToLower(filepath.ToSlash(execPath))

	// Check for Homebrew
	if strings.Contains(normalizedPath, "homebrew") || strings.Contains(normalizedPath, "cellar") {
		return "homebrew"
	}

	if strings.Contains(normalizedPath, "/_npx/") {
		return "npx"
	}

	// Check for npm
	if strings.Contains(normalizedPath, "node_modules") || strings.Contains(normalizedPath, "npm") {
		return "npm"
	}

	// Check for pipx (isolated Python env)
	if strings.Contains(normalizedPath, "pipx/venvs") {
		return "pipx"
	}

	if strings.Contains(normalizedPath, "uv/tools/") {
		return "uv"
	}

	if strings.Contains(normalizedPath, "site-packages") || strings.Contains(normalizedPath, "dist-packages") {
		return "pip"
	}

	// Older revyl Python packages downloaded the binary into ~/.revyl/bin and
	// trust it only while it matches the checksum they recorded. Replacing it in
	// place makes those launchers fall back to a PATH search that can find and
	// spawn themselves forever, so only a package upgrade may update it. The
	// path does not say whether pip, pipx or uv installed that package.
	if strings.Contains(normalizedPath, "/.revyl/bin/") && pythonPackageDownloadedBinaryName.MatchString(path.Base(normalizedPath)) {
		return "python"
	}

	return "direct"
}

// fetchLatestRelease resolves the newest release.
//
// Stable releases come from the github.com latest-release redirect, which is
// not subject to the 60-requests-per-hour unauthenticated REST API limit that
// shared CI and agent hosts exhaust. Only --prerelease needs the REST API,
// because the redirect never points at a pre-release.
//
// Parameters:
//   - ctx: Context for cancellation
//   - includePrerelease: Whether to include pre-release versions
//
// Returns:
//   - *GitHubRelease: The latest release (only TagName is set for stable releases)
//   - error: Any error that occurred
func fetchLatestRelease(ctx context.Context, includePrerelease bool) (*GitHubRelease, error) {
	if includePrerelease {
		return fetchNewestReleaseFromAPI(ctx)
	}
	tagName, err := resolveLatestReleaseTag(ctx)
	if err != nil {
		return nil, err
	}
	return &GitHubRelease{TagName: tagName}, nil
}

// resolveLatestReleaseTag reads the tag that github.com/<repo>/releases/latest
// redirects to, without following the redirect.
func resolveLatestReleaseTag(ctx context.Context) (string, error) {
	url := fmt.Sprintf("%s/%s/%s/releases/latest", gitHubWebBaseURL, GitHubOwner, GitHubRepo)
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	attempts := max(gitHubMaxRetries+1, 1)
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
		if err != nil {
			return "", fmt.Errorf("failed to create request: %w", err)
		}
		req.Header.Set("User-Agent", "revyl-cli/"+version)

		resp, err := client.Do(req)
		if err != nil {
			if attempt == attempts-1 {
				return "", fmt.Errorf("failed to resolve the latest release: %w", err)
			}
			if err := waitForGitHubRetry(ctx, nil, attempt); err != nil {
				return "", err
			}
			continue
		}
		resp.Body.Close()

		if isRetryableGitHubStatus(resp.StatusCode) && attempt < attempts-1 {
			if err := waitForGitHubRetry(ctx, resp, attempt); err != nil {
				return "", err
			}
			continue
		}
		return latestReleaseTagFromRedirect(resp)
	}

	return "", fmt.Errorf("failed to resolve the latest release: retry loop ended unexpectedly")
}

// latestReleaseTagFromRedirect validates that a latest-release response
// redirects to a semver release tag of the CLI repository.
func latestReleaseTagFromRedirect(resp *http.Response) (string, error) {
	if resp.StatusCode < http.StatusMultipleChoices || resp.StatusCode >= http.StatusBadRequest {
		return "", fmt.Errorf("github.com returned status %d for the latest release", resp.StatusCode)
	}
	location, err := resp.Location()
	if err != nil {
		return "", fmt.Errorf("github.com returned a latest-release redirect without a location: %w", err)
	}
	tagPrefix := fmt.Sprintf("/%s/%s/releases/tag/", GitHubOwner, GitHubRepo)
	tagName, found := strings.CutPrefix(location.Path, tagPrefix)
	if !found {
		return "", fmt.Errorf("no published Revyl CLI release was found")
	}
	if _, err := semver.StrictNewVersion(strings.TrimPrefix(tagName, "v")); err != nil {
		return "", fmt.Errorf("the latest release tag %q is not a valid version", tagName)
	}
	return tagName, nil
}

// fetchNewestReleaseFromAPI returns the newest non-draft release, including
// pre-releases, from the GitHub REST API.
func fetchNewestReleaseFromAPI(ctx context.Context) (*GitHubRelease, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/releases", gitHubAPIBaseURL, GitHubOwner, GitHubRepo)

	attempts := gitHubMaxRetries + 1
	if attempts < 1 {
		attempts = 1
	}

	client := &http.Client{Timeout: 30 * time.Second}

	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}

		req.Header.Set("Accept", "application/vnd.github.v3+json")
		req.Header.Set("User-Agent", "revyl-cli/"+version)

		if token := gitHubAuthToken(); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		resp, err := client.Do(req)
		if err != nil {
			if attempt == attempts-1 {
				return nil, fmt.Errorf("failed to fetch releases: %w", err)
			}
			if err := waitForGitHubRetry(ctx, nil, attempt); err != nil {
				return nil, err
			}
			continue
		}

		if resp.StatusCode != http.StatusOK {
			if isRetryableGitHubStatus(resp.StatusCode) && attempt < attempts-1 {
				retryErr := waitForGitHubRetry(ctx, resp, attempt)
				resp.Body.Close()
				if retryErr != nil {
					return nil, retryErr
				}
				continue
			}

			apiErr := formatGitHubAPIError(resp)
			resp.Body.Close()
			return nil, apiErr
		}

		release, err := parseGitHubReleaseList(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}

		return release, nil
	}

	return nil, fmt.Errorf("failed to fetch releases: retry loop ended unexpectedly")
}

func gitHubAuthToken() string {
	if token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
		return token
	}

	return strings.TrimSpace(os.Getenv("GH_TOKEN"))
}

func isRetryableGitHubStatus(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests || statusCode >= http.StatusInternalServerError
}

func waitForGitHubRetry(ctx context.Context, resp *http.Response, attempt int) error {
	delay := gitHubRetryDelay(resp, attempt)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

func gitHubRetryDelay(resp *http.Response, attempt int) time.Duration {
	if resp != nil {
		if retryAfter := api.ParseRetryAfter(resp.Header.Get("Retry-After")); retryAfter > 0 {
			return retryAfter
		}
	}

	delay := gitHubRetryBaseDelay * time.Duration(1<<uint(attempt))
	if delay > gitHubRetryMaxDelay {
		return gitHubRetryMaxDelay
	}
	return delay
}

func formatGitHubAPIError(resp *http.Response) error {
	statusCode := resp.StatusCode

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("GitHub API returned status %d", statusCode)
	}

	var apiErr gitHubAPIErrorResponse
	if err := json.Unmarshal(body, &apiErr); err == nil && apiErr.Message != "" {
		if isGitHubRateLimitError(statusCode, apiErr.Message) {
			return formatGitHubRateLimitError(resp.Header.Get("X-RateLimit-Reset"), apiErr.Message)
		}
		return fmt.Errorf("GitHub API returned status %d: %s", statusCode, apiErr.Message)
	}

	return fmt.Errorf("GitHub API returned status %d", statusCode)
}

func isGitHubRateLimitError(statusCode int, message string) bool {
	if statusCode == http.StatusTooManyRequests {
		return true
	}

	if statusCode != http.StatusForbidden {
		return false
	}

	lowerMessage := strings.ToLower(message)
	return strings.Contains(lowerMessage, "rate limit exceeded") || strings.Contains(lowerMessage, "secondary rate limit")
}

func formatGitHubRateLimitError(resetHeader, message string) error {
	message = strings.TrimSpace(message)
	if message == "" {
		message = "GitHub API rate limit exceeded"
	}

	if resetAt := parseGitHubRateLimitReset(resetHeader); resetAt != "" {
		return fmt.Errorf("%s (resets at %s). Set GITHUB_TOKEN or GH_TOKEN to increase the limit", message, resetAt)
	}

	return fmt.Errorf("%s. Set GITHUB_TOKEN or GH_TOKEN to increase the limit", message)
}

func parseGitHubRateLimitReset(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}

	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return ""
	}

	return time.Unix(seconds, 0).UTC().Format(time.RFC3339)
}

func parseGitHubReleaseList(body io.Reader) (*GitHubRelease, error) {
	var releases []GitHubRelease
	if err := json.NewDecoder(body).Decode(&releases); err != nil {
		return nil, fmt.Errorf("failed to parse releases: %w", err)
	}

	for _, r := range releases {
		if !r.Draft {
			return &r, nil
		}
	}
	return nil, fmt.Errorf("no releases found")
}

// ensureUpgradeInstallDirWritable fails before any download when the directory
// holding execPath cannot take the backup rename and the new binary.
func ensureUpgradeInstallDirWritable(execPath string) error {
	installDir := filepath.Dir(execPath)
	probe, err := os.CreateTemp(installDir, ".revyl-upgrade-check-*")
	if err == nil {
		probeName := probe.Name()
		_ = probe.Close()
		return os.Remove(probeName)
	}
	return fmt.Errorf("cannot upgrade %s: its directory %s is not writable (%w). "+
		"Reinstall into a writable directory with: curl -fsSL https://revyl.com/install.sh | REVYL_INSTALL_DIR=\"$HOME/.revyl/bin\" sh, "+
		"then put that directory first on PATH: export PATH=\"$HOME/.revyl/bin:$PATH\". "+
		"If a managed image or agent outpost provides this install, its image owner updates it", execPath, installDir, err)
}

// performSelfUpdate downloads and installs the new version.
//
// Parameters:
//   - ctx: Context for cancellation
//   - tagName: The release tag to download
//
// Returns:
//   - string: Path to the upgraded binary.
//   - error: Any error that occurred.
func performSelfUpdate(ctx context.Context, tagName string) (string, error) {
	// Determine binary name for this platform
	binaryName := fmt.Sprintf("revyl-%s-%s", runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}

	// Download URLs
	binaryURL := fmt.Sprintf("%s/%s/%s", gitHubReleasesBaseURL, tagName, binaryName)
	checksumURL := fmt.Sprintf("%s/%s/checksums.txt", gitHubReleasesBaseURL, tagName)

	execPath, err := upgradeExecutablePathFn()
	if err != nil {
		ui.PrintError("Failed to get executable path: %v", err)
		return "", err
	}
	execPath, err = filepath.EvalSymlinks(execPath)
	if err != nil {
		ui.PrintError("Failed to resolve executable path: %v", err)
		return "", err
	}
	if err := ensureUpgradeInstallDirWritable(execPath); err != nil {
		return "", err
	}

	ui.PrintInfo("Downloading %s...", binaryName)

	checksums, err := downloadChecksums(ctx, checksumURL)
	if err != nil {
		ui.PrintError("Could not download checksums: %v", err)
		return "", fmt.Errorf("upgrade aborted: checksum file unavailable (possible tampering or network issue): %w", err)
	}

	expectedChecksum := checksums[binaryName]
	if expectedChecksum == "" {
		return "", fmt.Errorf("upgrade aborted: no checksum found for %s in checksums.txt", binaryName)
	}

	tempFile, err := downloadBinary(ctx, binaryURL)
	if err != nil {
		ui.PrintError("Failed to download binary: %v", err)
		return "", err
	}
	defer os.Remove(tempFile)

	ui.PrintInfo("Verifying checksum...")
	actualChecksum, err := calculateChecksum(tempFile)
	if err != nil {
		ui.PrintError("Failed to calculate checksum: %v", err)
		return "", err
	}

	if actualChecksum != expectedChecksum {
		ui.PrintError("Checksum mismatch (possible tampering)!")
		ui.PrintError("Expected: %s", expectedChecksum)
		ui.PrintError("Got:      %s", actualChecksum)
		ui.PrintError("Report this to security@revyl.ai")
		return "", fmt.Errorf("checksum verification failed")
	}
	ui.PrintSuccess("Checksum verified")

	// Create backup
	backupPath := execPath + ".old"
	ui.PrintInfo("Creating backup at %s", backupPath)

	if err := os.Rename(execPath, backupPath); err != nil {
		ui.PrintError("Failed to create backup: %v", err)
		ui.PrintError("You may need to run with elevated permissions (sudo)")
		return "", err
	}

	// Copy new binary
	ui.PrintInfo("Installing new version...")

	if err := copyFile(tempFile, execPath); err != nil {
		// Restore backup on failure
		os.Rename(backupPath, execPath)
		ui.PrintError("Failed to install new version: %v", err)
		return "", err
	}

	// Make executable
	if err := os.Chmod(execPath, 0755); err != nil {
		// Restore backup on failure
		os.Remove(execPath)
		os.Rename(backupPath, execPath)
		ui.PrintError("Failed to set permissions: %v", err)
		return "", err
	}

	// Remove backup
	os.Remove(backupPath)

	ui.Println()
	ui.PrintSuccess("Successfully upgraded to %s", tagName)

	return execPath, nil
}

// performBrewUpgrade runs `brew update` followed by `brew upgrade revyl`,
// streaming output to the terminal. If either command fails, a fallback
// message with the manual command is printed.
//
// Returns:
//   - error: Non-nil when a brew command exits with a non-zero status.
func performBrewUpgrade() error {
	return performBrewUpgradeWithContext(context.Background())
}

func performBrewUpgradeWithContext(ctx context.Context) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	ui.PrintInfo("Updating Homebrew tap...")

	updateCmd := brewCommandRunner("brew", "update")
	updateCmd.Stdout = os.Stderr
	updateCmd.Stderr = os.Stderr

	if err := runUpgradeProcess(ctx, updateCmd); err != nil {
		ui.PrintWarning("brew update failed: %v", err)
		ui.PrintDim("  You can try manually: brew update && brew upgrade revyl")
		return fmt.Errorf("brew update failed: %w", err)
	}

	ui.Println()
	ui.PrintInfo("Upgrading revyl...")

	upgradeCmd := brewCommandRunner("brew", "upgrade", "revyl")
	upgradeCmd.Stdout = os.Stderr
	upgradeCmd.Stderr = os.Stderr

	if err := runUpgradeProcess(ctx, upgradeCmd); err != nil {
		ui.PrintWarning("brew upgrade failed: %v", err)
		ui.PrintDim("  You can try manually: brew upgrade revyl")
		return fmt.Errorf("brew upgrade revyl failed: %w", err)
	}

	ui.Println()
	ui.PrintSuccess("Successfully upgraded via Homebrew")

	return nil
}

func printUpgradeNextSteps() {
	ui.PrintNextSteps([]ui.NextStep{
		{Label: "Verify version:", Command: "revyl version"},
	})
}

func printPostUpgradeSkillGuidance() {
	if os.Getenv("REVYL_NO_POST_UPGRADE_SKILL_INSTALL") != "" {
		return
	}

	if len(discoverPostUpgradeSkillTargets()) == 0 {
		return
	}

	ui.Println()
	ui.PrintInfo("Existing Revyl agent skills were left unchanged.")
	ui.PrintDim("  To update installed skills, run: revyl skill update (add --consolidate to replace separate revyl-cli-* guides with the one revyl-cli skill)")
}

func discoverPostUpgradeSkillTargets() []skillInstallTarget {
	targets := make([]skillInstallTarget, 0, (len(supportedSkillTools)+1)*2)
	seenPaths := make(map[string]struct{})
	knownNames := append(skillcatalog.Names(), legacySkillNames...)

	addTarget := func(toolName string, rawPath string, global bool) {
		expanded := filepath.Clean(expandHome(rawPath))
		hasRevylSkill := false
		for _, name := range knownNames {
			info, err := os.Stat(filepath.Join(expanded, name, skillcatalog.SkillFileName))
			if err == nil && info.Mode().IsRegular() {
				hasRevylSkill = true
				break
			}
		}
		if !hasRevylSkill {
			return
		}

		key := expanded
		if abs, err := filepath.Abs(expanded); err == nil {
			key = abs
		}
		if realPath, err := filepath.EvalSymlinks(key); err == nil {
			key = realPath
		}
		key = toolName + "\x00" + key
		if _, ok := seenPaths[key]; ok {
			return
		}
		seenPaths[key] = struct{}{}

		targets = append(targets, skillInstallTarget{
			tool:   toolName,
			path:   expanded,
			global: global,
		})
	}

	for _, global := range []bool{true, false} {
		directoryIndex := 0
		sharedPath := ".agents/skills"
		if global {
			directoryIndex = 1
			sharedPath = "~/.agents/skills"
		}
		addTarget("shared", sharedPath, global)
		for _, toolName := range supportedSkillTools {
			dirs := skillDirectories[toolName]
			if directoryIndex < len(dirs) {
				addTarget(toolName, dirs[directoryIndex], global)
			}
		}
	}

	return targets
}

// downloadChecksums downloads and parses the checksums file.
//
// Parameters:
//   - ctx: Context for cancellation
//   - url: URL to the checksums file
//
// Returns:
//   - map[string]string: Map of filename to checksum
//   - error: Any error that occurred
func downloadChecksums(ctx context.Context, url string) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	checksums := make(map[string]string)
	lines := strings.Split(string(body), "\n")
	for _, line := range lines {
		parts := strings.Fields(line)
		if len(parts) == 2 {
			checksums[parts[1]] = parts[0]
		}
	}

	return checksums, nil
}

// downloadBinary downloads the binary to a temporary file.
//
// Parameters:
//   - ctx: Context for cancellation
//   - url: URL to download
//
// Returns:
//   - string: Path to the temporary file
//   - error: Any error that occurred
func downloadBinary(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return "", err
	}

	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	// Create temp file
	tempFile, err := os.CreateTemp("", "revyl-upgrade-*")
	if err != nil {
		return "", err
	}
	defer tempFile.Close()

	// Copy with progress (simplified - no progress bar for now)
	_, err = io.Copy(tempFile, resp.Body)
	if err != nil {
		os.Remove(tempFile.Name())
		return "", err
	}

	return tempFile.Name(), nil
}

// calculateChecksum calculates the SHA256 checksum of a file.
//
// Parameters:
//   - path: Path to the file
//
// Returns:
//   - string: Hex-encoded SHA256 checksum
//   - error: Any error that occurred
func calculateChecksum(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// copyFile copies a file from src to dst.
//
// Parameters:
//   - src: Source file path
//   - dst: Destination file path
//
// Returns:
//   - error: Any error that occurred
func copyFile(src, dst string) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	dstFile, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	_, err = io.Copy(dstFile, srcFile)
	return err
}

// outputJSON outputs the result as JSON.
//
// Parameters:
//   - result: The result to output
func outputJSON(result UpgradeResult) {
	data, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(data))
}
