// Package main provides shared helper functions for CLI commands.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/orgguard"
	"github.com/revyl/cli/internal/ui"
	"github.com/revyl/cli/internal/util"
	"github.com/revyl/cli/internal/workflowref"
)

// maxResourceNameLen is the maximum allowed length for test/workflow names.
const maxResourceNameLen = 128

// reservedNames are subcommand names that cannot be used as test/workflow names
// because they collide with Cobra's command resolution.
var reservedNames = map[string]bool{
	"run": true, "create": true, "delete": true, "open": true, "cancel": true,
	"list": true, "remote": true, "push": true, "pull": true, "sync": true, "diff": true, "rename": true,
	"validate": true, "setup": true, "help": true,
	"status": true, "history": true, "report": true, "share": true,
}

// usageErrorf reports an invocation the command cannot act on, such as an
// invalid flag combination or a missing artifact, as a usage failure.
func usageErrorf(format string, args ...any) error {
	return analytics.WithFailureClass(fmt.Errorf(format, args...), analytics.FailureClassUsage)
}

func newCommandAPIClient(cmd *cobra.Command) (*api.Client, error) {
	apiKey, err := getAPIKey()
	if err != nil {
		return nil, err
	}
	return api.NewClientWithDevMode(apiKey, commandDevMode(cmd)), nil
}

func commandJSONRequested(cmd *cobra.Command) bool {
	jsonOutput, _ := cmd.Flags().GetBool("json")
	return jsonOutput
}

// detectOrgMismatchForCurrentProject checks whether the current auth org
// mismatches the cwd project's bound org_id.
func detectOrgMismatchForCurrentProject(cmd *cobra.Command) *orgguard.MismatchError {
	if cmd == nil {
		return nil
	}

	cwd, err := os.Getwd()
	if err != nil {
		return nil
	}

	devMode, _ := cmd.Root().PersistentFlags().GetBool("dev")
	result := orgguard.Check(cmd.Context(), cwd, devMode)
	if result == nil {
		return nil
	}
	return result.Mismatch
}

// enforceOrgBindingMatch blocks scoped commands when project/auth org mismatch is detected.
func enforceOrgBindingMatch(cmd *cobra.Command, args []string) error {
	if cmd.Name() == "sync" {
		// Sync performs its preflight inside the analytics-wrapped RunE. Keeping
		// the inherited guard inert here also lets local-only bootstrap avoid auth.
		return nil
	}
	if mismatch := detectOrgMismatchForCurrentProject(cmd); mismatch != nil {
		return mismatch
	}
	return nil
}

// printOrgMismatchWarning renders a standardized warning block for post-login UX.
func printOrgMismatchWarning(mismatch *orgguard.MismatchError) {
	if mismatch == nil {
		return
	}

	ui.Println()
	ui.PrintWarning("Project/account mismatch detected")
	for _, line := range strings.Split(mismatch.UserMessage(), "\n") {
		ui.PrintDim("  %s", line)
	}
}

// warnIfOrgMismatchAfterLogin performs a best-effort post-login mismatch check.
func warnIfOrgMismatchAfterLogin(cmd *cobra.Command) {
	printOrgMismatchWarning(detectOrgMismatchForCurrentProject(cmd))
}

// validateResourceName checks that a test, workflow, or module name is valid.
//
// The backend is the source of truth for display names and accepts spaces,
// parentheses, and other characters. This validation only rejects names that
// are dangerous (path separators), ambiguous (file extensions), or would
// collide with CLI subcommands.
//
// For local config aliases and filenames, callers should use
// util.SanitizeForFilename(name) separately.
//
// Rules:
//   - Must be non-empty
//   - Max 128 characters
//   - Cannot look like a file path (contains / or \)
//   - Cannot end with a known extension (.yaml, .yml, .json)
//   - Sanitized form cannot collide with a reserved subcommand name
//
// Parameters:
//   - name: The name to validate
//   - kind: A human-readable kind label for error messages (e.g. "test", "workflow")
//
// Returns:
//   - error: A descriptive error if validation fails, nil otherwise
func validateResourceName(name, kind string) error {
	if name == "" {
		return fmt.Errorf("%s name cannot be empty", kind)
	}

	if len(name) > maxResourceNameLen {
		return fmt.Errorf("%s name too long (%d chars, max %d)", kind, len(name), maxResourceNameLen)
	}

	// Check for path separators (security)
	if strings.ContainsAny(name, "/\\") {
		return fmt.Errorf("%s name cannot contain path separators — use a plain name (e.g. 'login-flow')", kind)
	}

	// Check for file extensions (common mistake)
	lower := strings.ToLower(name)
	for _, ext := range []string{".yaml", ".yml", ".json"} {
		if strings.HasSuffix(lower, ext) {
			return fmt.Errorf("%s name should not include a file extension (got '%s')", kind, name)
		}
	}

	// Check reserved words against the sanitized form
	// (e.g. "run" or "Run" or "  run  " would all sanitize to "run")
	sanitized := sanitizeNameForAlias(name)
	if reservedNames[sanitized] {
		return fmt.Errorf("'%s' is a reserved command name and cannot be used as a %s name", name, kind)
	}

	return nil
}

// sanitizeNameForAlias converts a display name into a CLI-safe alias suitable
// for config keys and filenames. Mirrors util.SanitizeForFilename logic inline
// to avoid a circular import.
func sanitizeNameForAlias(name string) string {
	s := strings.ToLower(name)
	s = strings.ReplaceAll(s, " ", "-")
	// Strip characters not in [a-z0-9-_]
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	s = b.String()
	// Collapse consecutive hyphens
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	s = strings.Trim(s, "-")
	return s
}

// capitalizeFirst uppercases the first character of a string.
// Replaces deprecated strings.Title for single-word status values.
func capitalizeFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// truncatePrefix returns at most the first max characters of s.
// Safe for short and empty strings.
func truncatePrefix(s string, max int) string {
	if max <= 0 || s == "" {
		return ""
	}
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// looksLikeUUID checks if a string is a syntactically valid UUID.
//
// Parameters:
//   - s: The string to check
//
// Returns:
//   - bool: True if the string has UUID-like structure
func looksLikeUUID(s string) bool {
	return workflowref.IsUUID(s)
}

// parseExpirationFlag parses a human-friendly --expires value into a number of
// hours for the share endpoints. Accepts forms like "24h", "30d", "4w", or
// "never" (case-insensitive). An empty string, "never", or "0" yields nil,
// meaning the link never expires (the backend default).
func parseExpirationFlag(s string) (*int, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" || s == "never" || s == "0" {
		return nil, nil
	}

	var perUnitHours int
	switch s[len(s)-1] {
	case 'h':
		perUnitHours = 1
	case 'd':
		perUnitHours = 24
	case 'w':
		perUnitHours = 24 * 7
	default:
		return nil, fmt.Errorf("invalid --expires value %q (use e.g. 24h, 30d, 4w, or never)", s)
	}

	n, err := strconv.Atoi(s[:len(s)-1])
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("invalid --expires value %q (use e.g. 24h, 30d, 4w, or never)", s)
	}

	hours := n * perUnitHours
	return &hours, nil
}

// Share link access levels reported in `share --json` output.
const (
	// shareAccessPublic is a token-bearing link anyone can open without signing in.
	shareAccessPublic = "public"
	// shareAccessOrganization is the in-app link; the recipient must sign in to
	// the owning Revyl organization, and no public token is ever minted.
	shareAccessOrganization = "organization"
)

// validatePrivateShareFlags rejects flag combinations that only make sense for
// a public token link, so `--private` never silently ignores `--expires`.
func validatePrivateShareFlags(private bool, expires string) error {
	if private && strings.TrimSpace(expires) != "" {
		return fmt.Errorf("--expires applies only to public links; drop it or omit --private")
	}
	return nil
}

// organizationTestReportLink is the signed-in test report page for an execution.
func organizationTestReportLink(devMode bool, taskID string) string {
	return fmt.Sprintf("%s/tests/report?taskId=%s", config.GetAppURL(devMode), url.QueryEscape(taskID))
}

// organizationSessionLink is the signed-in session page for a device session.
func organizationSessionLink(devMode bool, sessionID string) string {
	return fmt.Sprintf("%s/sessions/%s", config.GetAppURL(devMode), url.PathEscape(sessionID))
}

// organizationWorkflowReportLink is the signed-in workflow report page for an execution.
func organizationWorkflowReportLink(devMode bool, taskID string) string {
	return fmt.Sprintf("%s/workflows/report?taskId=%s", config.GetAppURL(devMode), url.QueryEscape(taskID))
}

// printOrganizationShareLink renders a private share result for humans.
func printOrganizationShareLink(link string, openInBrowser bool) {
	ui.Println()
	ui.PrintSuccess("Organization link ready")
	ui.Println()
	ui.PrintLink("Link", link)
	ui.PrintInfo("Only members of your Revyl organization can open it; no public link was created.")
	if !openInBrowser {
		return
	}
	if err := ui.OpenBrowser(link); err != nil {
		ui.PrintWarning("Could not open browser: %v", err)
	}
}

// resolveTestID resolves a test name or ID to a test UUID and display name.
// Resolution chain: local YAML _meta.remote_id → UUID format check → API search by name.
//
// Parameters:
//   - ctx: Context for cancellation
//   - nameOrID: The test name, alias, or UUID
//   - cfg: The project config (may be nil; unused, kept for call-site compatibility during migration)
//   - client: The API client
//
// Returns:
//   - testID: The resolved test UUID
//   - testName: The display name (alias or API name)
//   - error: Any error that occurred
func resolveTestID(ctx context.Context, nameOrID string, _ *config.ProjectConfig, client *api.Client) (string, string, error) {
	return resolveTestIDWithCache(ctx, nameOrID, client, &testLookupCache{})
}

type testLookupCache struct {
	tests  []api.SimpleTest
	loaded bool
}

// unreadableLocalTestFileError refuses to look a test up by name when its
// local file exists but can't be read, since that file may link a different
// test than the one with that name.
func unreadableLocalTestFileError(alias string, loadErr error) error {
	return fmt.Errorf(".revyl/tests/%s.yaml can't be read, so the test it links wasn't looked up by name instead: %w; fix the file and run this again", util.SanitizeForFilename(alias), loadErr)
}

func resolveTestIDWithCache(ctx context.Context, nameOrID string, client *api.Client, cache *testLookupCache) (string, string, error) {
	// UUIDs are an explicitly remote identifier and do not consume project
	// configuration.
	if looksLikeUUID(nameOrID) {
		return nameOrID, "", nil
	}

	// A discovered but invalid project configuration is fatal; falling through
	// could resolve a same-named test in the active organization.
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", fmt.Errorf("failed to get current directory: %w", err)
	}
	projectContext, projectErr := config.ResolveProjectContext(cwd, "")
	if projectErr == nil {
		remoteID, err := config.GetLocalTestRemoteID(projectContext.TestsDir, nameOrID)
		if err != nil {
			return "", "", unreadableLocalTestFileError(nameOrID, err)
		}
		if remoteID != "" {
			return remoteID, nameOrID, nil
		}
	} else {
		var configErr *config.ConfigError
		if !errors.As(projectErr, &configErr) || (configErr.Code != "git_worktree_unavailable" && configErr.Code != "config_not_found") {
			return "", "", actionableLocalConfigError(projectErr)
		}
	}

	// Search via API by name across all pages for larger orgs.
	if !cache.loaded {
		ui.StartSpinner("Searching for test...")
		var err error
		cache.tests, err = client.ListAllOrgTests(ctx, 200)
		ui.StopSpinner()
		if err != nil {
			return "", "", fmt.Errorf("failed to search for test: %w", err)
		}
		cache.loaded = true
	}

	var matchingTestIDs []string
	for _, t := range cache.tests {
		if t.Name == nameOrID {
			matchingTestIDs = append(matchingTestIDs, t.ID)
		}
	}
	if len(matchingTestIDs) > 1 {
		return "", "", fmt.Errorf("test name %q matches multiple tests; use a test ID instead: %s", nameOrID, strings.Join(matchingTestIDs, ", "))
	}
	if len(matchingTestIDs) == 1 {
		return matchingTestIDs[0], nameOrID, nil
	}

	// Not found - build helpful error message from local YAML files
	var availableTests []string
	if projectContext != nil {
		availableTests = config.ListLocalTestAliases(projectContext.TestsDir)
	}
	errMsg := fmt.Sprintf("test '%s' not found", nameOrID)
	if len(availableTests) > 0 {
		errMsg += fmt.Sprintf(". Available tests: %v", availableTests)
	}
	if similar := similarTestNames(cache.tests, nameOrID); len(similar) > 0 {
		errMsg += fmt.Sprintf("\nClosest available tests: %s", strings.Join(similar, ", "))
	}
	errMsg += "\n\nTest names match exactly, including case and spaces."
	if projectContext == nil {
		errMsg += " No .revyl/config.yaml was found from this directory, so local test aliases were not checked."
	}
	errMsg += "\nHint: Run 'revyl test remote' to see all available tests."
	return "", "", &testNameNotFoundError{message: errMsg}
}

const maxSimilarTestNames = 10

func similarTestNames(tests []api.SimpleTest, nameOrID string) []string {
	wanted := normalizeTestNameForSuggestion(nameOrID)
	if wanted == "" {
		return nil
	}
	var exact, partial []string
	for _, t := range tests {
		candidate := normalizeTestNameForSuggestion(t.Name)
		if candidate == "" {
			continue
		}
		label := fmt.Sprintf("%q (%s)", t.Name, t.ID)
		switch {
		case candidate == wanted:
			exact = append(exact, label)
		case strings.Contains(candidate, wanted):
			partial = append(partial, label)
		}
	}
	similar := append(exact, partial...)
	if len(similar) > maxSimilarTestNames {
		similar = similar[:maxSimilarTestNames]
	}
	return similar
}

func normalizeTestNameForSuggestion(name string) string {
	var normalized strings.Builder
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			normalized.WriteRune(r)
		}
	}
	return normalized.String()
}

// testNameNotFoundError marks a completed search that found no matching test,
// so callers can tell a missing test apart from a lookup that failed.
type testNameNotFoundError struct {
	message string
}

func (e *testNameNotFoundError) Error() string {
	return e.message
}

// testLookupFailure prints a resolveTestID failure and returns the command
// error. Only a completed search without a match becomes "test not found";
// configuration and API failures keep their own actionable error.
func testLookupFailure(err error) error {
	ui.PrintError("%v", err)
	var notFound *testNameNotFoundError
	if errors.As(err, &notFound) {
		fmt.Fprintln(os.Stderr, "  Run: revyl test list")
		return errors.New("test not found")
	}
	var safeErr *analytics.SafeDiagnosticError
	if errors.As(err, &safeErr) {
		return err
	}
	return analytics.WithSafeDiagnostic(err, lookupFailureDiagnostic("test", err))
}

// lookupFailureDiagnostic names only the HTTP status because API error text can
// carry server exception detail that analytics must not capture.
func lookupFailureDiagnostic(resource string, err error) string {
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		return fmt.Sprintf("%s lookup failed (HTTP %d)", resource, apiErr.StatusCode)
	}
	return resource + " lookup failed"
}

// resolveLatestTaskID resolves the latest execution task ID for a test.
//
// Parameters:
//   - ctx: Context for cancellation
//   - client: The API client
//   - testID: The test UUID
//
// Returns:
//   - taskID: The latest task/execution ID
//   - error: Any error that occurred
func resolveLatestTaskID(ctx context.Context, client *api.Client, testID string) (string, error) {
	history, err := client.GetTestEnhancedHistory(ctx, testID, 1, 0)
	if err != nil {
		return "", fmt.Errorf("failed to get test history: %w", err)
	}

	if len(history.Items) == 0 {
		return "", fmt.Errorf("no executions found for this test")
	}

	item := history.Items[0]
	if item.EnhancedTask != nil {
		return item.EnhancedTask.ID, nil
	}
	return item.ID, nil
}

// formatDurationSecs formats a duration in seconds to a compact human-readable string.
//
// Parameters:
//   - seconds: The duration in seconds
//
// Returns:
//   - string: Formatted duration (e.g., "<1s", "32s", "2m 30s", "1h 5m")
func formatDurationSecs(seconds float64) string {
	if seconds < 1 {
		return "<1s"
	}
	d := time.Duration(seconds * float64(time.Second))
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	s := int(d.Seconds()) % 60

	if h > 0 {
		if m > 0 {
			return fmt.Sprintf("%dh %dm", h, m)
		}
		return fmt.Sprintf("%dh", h)
	}
	if m > 0 {
		if s > 0 {
			return fmt.Sprintf("%dm %ds", m, s)
		}
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%ds", s)
}

// formatAbsoluteTime parses an ISO 8601 timestamp and returns a short local time string.
//
// Parameters:
//   - isoTimestamp: An ISO 8601 timestamp string
//
// Returns:
//   - string: Formatted time (e.g., "Jan 15, 14:30") or the original string if parsing fails
func formatAbsoluteTime(isoTimestamp string) string {
	if isoTimestamp == "" {
		return "-"
	}

	// Try common ISO 8601 formats
	formats := []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02T15:04:05",
		"2006-01-02T15:04:05.000000",
		"2006-01-02 15:04:05",
	}

	for _, format := range formats {
		t, err := time.Parse(format, isoTimestamp)
		if err == nil {
			return t.Local().Format("Jan 02, 15:04")
		}
	}

	// Fallback: return as-is but truncated
	if len(isoTimestamp) > 16 {
		return isoTimestamp[:16]
	}
	return isoTimestamp
}

// loadConfigAndClient is a compatibility wrapper that authenticates and creates
// an API client. Project-local resolution is owned by the operation that needs
// it; ordinary runtime code must not load the retired ProjectConfig contract.
//
// Parameters:
//   - devMode: Whether dev mode is enabled
//
// Returns:
//   - apiKey: The API key
//   - cfg: The project config (may be nil if not initialized)
//   - client: The API client
//   - error: Any error that occurred
var loadConfigAndClient = func(devMode bool) (string, *config.ProjectConfig, *api.Client, error) {
	apiKey, err := getAPIKey()
	if err != nil {
		return "", nil, nil, err
	}

	client := api.NewClientWithDevMode(apiKey, devMode)
	return apiKey, nil, client, nil
}

// resolveWorkflowID resolves a workflow name or ID to a workflow UUID and display name.
// Resolution chain: valid UUID lookup → exact API search by name.
func resolveWorkflowID(ctx context.Context, nameOrID string, _ *config.ProjectConfig, client *api.Client) (string, string, error) {
	ui.StartSpinner("Searching for workflow...")
	resolved, err := workflowref.Resolve(ctx, client, nameOrID)
	ui.StopSpinner()
	if err != nil {
		return "", "", err
	}

	return resolved.ID, resolved.Name, nil
}

// resolveLatestWorkflowTaskID resolves the latest execution task ID for a workflow.
func resolveLatestWorkflowTaskID(ctx context.Context, client *api.Client, workflowID string) (string, error) {
	history, err := client.GetWorkflowHistory(ctx, workflowID, 1, 0)
	if err != nil {
		return "", fmt.Errorf("failed to get workflow history: %w", err)
	}

	if len(history.Executions) == 0 {
		return "", fmt.Errorf("no executions found for this workflow")
	}

	execID := history.Executions[0].ExecutionID
	if execID == "" {
		return "", fmt.Errorf("execution ID not available in history response")
	}
	return execID, nil
}
