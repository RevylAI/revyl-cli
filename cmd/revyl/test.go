// Package main provides the test command for test management.
package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/diagnosticsmode"
	"github.com/revyl/cli/internal/execution"
)

// testCmd is the parent command for test management operations.
var testCmd = &cobra.Command{
	Use:   "test",
	Short: "Manage test definitions",
	Long: `Manage local and remote test definitions.

Use 'revyl test run <name>' to run a test, optionally with --build to build first.

COMMANDS:
  list      - List tests with sync status
  remote    - List all tests in your organization
  push      - Push local test changes to remote
  pull      - Pull remote test changes to local
  sync      - Reconcile local and remote tests
  diff      - Show diff between local and remote
  rename    - Rename a test while preserving history
  run       - Run a test (optionally with --build)
  cancel    - Cancel a running test
  create    - Create a new test
  delete    - Delete a test
  open      - Open a test in the browser
  status    - Show latest execution status
  history   - Show execution history
  report    - Show detailed test report
  share     - Generate shareable report link
  env       - Manage app launch environment variables
  duplicate - Duplicate an existing test
  versions  - List version history for a test
  restore   - Restore a test to a specific version

EXAMPLES:
  revyl test run login-flow          # Run a test
  revyl test run login-flow --build  # Build then run
  revyl test list                    # List tests with sync status
  revyl test status login-flow       # Check latest execution status
  revyl test status --branch main    # Check each test's newest run on a branch
  revyl test report login-flow       # View detailed step report`,
	Example: `  revyl test run login-flow
  revyl test list
  revyl test status login-flow --json
  revyl test report login-flow --json`,
}

// testRunCmd runs a single test (run-only by default; use --build to build first).
var testRunCmd = &cobra.Command{
	Use:   "run <name|id>",
	Short: "Run a test by name or ID",
	Long: `Run a test by local YAML name or UUID, not a file path.
Selection flags override saved choices for this run only. Use --build to
build, upload, and run the resulting artifact.

` + runtimeBuildSelectionHelp,
	Example: `  revyl test run login-flow
  revyl test run login-flow --branch staging
  revyl test run login-flow --all-branches
  revyl test run login-flow --build
  revyl test run login-flow --from-checkout
  revyl test run login-flow --session-profile signed-in-admin
  revyl test run login-flow --session-profile none
  revyl -C ../web-app test run login-flow --session-profile signed-in-admin
  revyl test run login-flow --json --no-wait`,
	Args: func(cmd *cobra.Command, args []string) error {
		switch {
		case len(args) == 0:
			return fmt.Errorf("name the test to run, for example 'revyl test run login-flow'; 'revyl test list' shows your tests")
		case len(args) > 1:
			return fmt.Errorf("revyl test run takes one test, got %d; run each with its own 'revyl test run', or add them to a workflow and run 'revyl workflow run <workflow>'", len(args))
		}
		return nil
	},
	RunE: runTestExec,
}

// testCancelCmd cancels a running test.
var testCancelCmd = &cobra.Command{
	Use:   "cancel <task_id>",
	Short: "Cancel a running test",
	Long: `Cancel a running test execution by its task ID.

Task ID is shown when you start a test or in the report URL.`,
	Example: `  revyl test cancel <task-id>`,
	Args:    cobra.ExactArgs(1),
	RunE:    runCancelTest,
}

// testCreateCmd creates a new test.
var testCreateCmd = &cobra.Command{
	Use:   "create [name]",
	Short: "Create a new test",
	Long: `Create a new test and open the editor.

When --from-file is used, the name is optional and will be inferred from
the YAML file's test.metadata.name field.
When --from-session is used, the name is optional and will be inferred from
the compiled session title. An agent run can't compile a session yet: inside
one, write the test as Revyl test YAML and pass it with --from-file.

EXAMPLES:
  revyl test create login-flow --platform android
  revyl test create checkout --platform ios
  revyl test create --from-file ./my-test.yaml
  revyl test create --from-session <session-id> checkout-regression --app <app-id>`,
	Example: `  revyl test create login-flow --platform android
  revyl test create checkout --platform ios
  revyl test create --from-file ./my-test.yaml
  revyl test create --from-session <session-id> checkout-regression --app <app-id>
  revyl test create login --platform ios --module login-module --tag smoke`,
	Args: func(cmd *cobra.Command, args []string) error {
		fromFile, _ := cmd.Flags().GetString("from-file")
		fromSession, _ := cmd.Flags().GetString("from-session")
		if fromFile != "" && fromSession != "" {
			return fmt.Errorf("provide --from-file or --from-session, not both")
		}
		if fromFile != "" || fromSession != "" {
			return cobra.RangeArgs(0, 1)(cmd, args)
		}
		return cobra.ExactArgs(1)(cmd, args)
	},
	RunE: runCreateTest,
}

// testRenameCmd renames a test while preserving history.
var testRenameCmd = &cobra.Command{
	Use:   "rename [old-name|id] [new-name]",
	Short: "Rename a test without recreating it",
	Long: `Rename a test while keeping the same remote test ID and execution history.

When called with no args in a TTY, this command prompts for test selection
and the new name.

EXAMPLES:
  revyl test rename CLI-0-onboard-a cli-0-onboard-a
  revyl test rename login-flow smoke-login
  revyl test rename`,
	Example: `  revyl test rename old-name new-name
  revyl test rename old-name new-name --non-interactive`,
	Args: cobra.MaximumNArgs(2),
	RunE: runRenameTest,
}

// testDeleteCmd deletes a test.
var testDeleteCmd = &cobra.Command{
	Use:   "delete <name|id>",
	Short: "Delete a test",
	Long: `Delete a test from Revyl and remove local files.

By default removes from remote, local .revyl/tests/<name>.yaml, and config alias.
Use --remote-only or --local-only to limit scope.`,
	Example: `  revyl test delete login-flow
  revyl test delete login-flow --force
  revyl test delete login-flow --remote-only`,
	Args: cobra.ExactArgs(1),
	RunE: runDeleteTest,
}

// testOpenCmd opens a test in the browser.
var testOpenCmd = &cobra.Command{
	Use:   "open <name>",
	Short: "Open a test in the browser",
	Long: `Open a test in your default browser editor.

EXAMPLES:
  revyl test open login-flow`,
	Example: `  revyl test open login-flow`,
	Args:    cobra.ExactArgs(1),
	RunE:    runOpenTest,
}

func init() {
	// Add management subcommands
	testCmd.AddCommand(testsListCmd)
	testCmd.AddCommand(testsRemoteCmd)
	testCmd.AddCommand(testsPushCmd)
	testCmd.AddCommand(testsPullCmd)
	testCmd.AddCommand(testsDiffCmd)
	testCmd.AddCommand(testSyncCmd)
	testCmd.AddCommand(testValidateCmd)
	// Add action subcommands (noun-first)
	testCmd.AddCommand(testRunCmd)
	testCmd.AddCommand(testCancelCmd)
	testCmd.AddCommand(testCreateCmd)
	testCmd.AddCommand(testConfigCmd)
	testCmd.AddCommand(testLaunchVarCmd)
	testCmd.AddCommand(testStoreKitCmd)
	testCmd.AddCommand(testRenameCmd)
	testCmd.AddCommand(testDeleteCmd)
	testCmd.AddCommand(testOpenCmd)
	// Add status/history/report subcommands
	testCmd.AddCommand(testStatusCmd)
	testCmd.AddCommand(testHistoryCmd)
	testCmd.AddCommand(testReportCmd)
	testCmd.AddCommand(testShareCmd)
	// Add test variable management
	testCmd.AddCommand(testVarCmd)
	// Add duplication and versioning
	testCmd.AddCommand(testDuplicateCmd)
	testCmd.AddCommand(testVersionsCmd)
	testCmd.AddCommand(testRestoreCmd)

	testRunCmd.Flags().StringVar(&runBranchName, "branch", "", "Branch this run takes its build and, for a test in Git, its file from (overrides the saved branch; default: your Git branch when the app follows Git branches, else the app's default branch)")
	testRunCmd.Flags().StringVar(&runBuildSelection, "build-selection", "", "inherit (Automatic) or latest (ignore the branch pin); exact build: --build-id")
	testRunCmd.Flags().BoolVar(&runAllBranches, allBranchesFlagName, false, allBranchesFlagUsage)
	testCreateCmd.Flags().StringVar(&createTestBranch, "branch", "", "Save this Revyl branch for future runs")
	testCreateCmd.Flags().StringVar(&createTestBuildSelection, "build-selection", "", "Save: inherit (Automatic), latest, or pinned")
	testCreateCmd.Flags().StringVar(&createTestBuildID, "build-id", "", "Save an exact build")
	testCreateCmd.Flags().BoolVar(&createTestAllBranches, allBranchesFlagName, false, "Save All branches · Latest build: each run uses the newest build across all of the app's branches")
	// test run flags
	testRunCmd.Flags().IntVarP(&runRetries, "retries", "r", 1, "Deprecated: whole-test retries are no longer supported")
	_ = testRunCmd.Flags().MarkHidden("retries")
	testRunCmd.Flags().StringVarP(&runBuildID, "build-id", "b", "", "Specific build version ID")
	testRunCmd.Flags().BoolVar(&runNoWait, "no-wait", false, "Exit after test starts without waiting")
	testRunCmd.Flags().BoolVar(&runOpen, "open", false, "Open report in browser when complete (default in interactive terminals)")
	testRunCmd.Flags().BoolVar(&runNoOpen, "no-open", false, "Do not open report in browser when complete")
	testRunCmd.Flags().IntVarP(&runTimeout, "timeout", "t", execution.DefaultRunTimeoutSeconds, "Timeout in seconds")
	testRunCmd.Flags().BoolVar(&runOutputJSON, "json", false, "Output results as JSON")
	testRunCmd.Flags().BoolVar(&runGitHubActions, "github-actions", false, "Format output for GitHub Actions")
	testRunCmd.Flags().BoolVarP(&runVerbose, "verbose", "v", false, "Show detailed monitoring output")
	testRunCmd.Flags().BoolVar(&runTestBuild, "build", false, "Build and upload before running test")
	registerRenamedStringFlag(testRunCmd.Flags(), &runTestProfile, "build-profile", "profile", "Named build profile (requires --build)")
	testRunCmd.Flags().StringVar(&runTestPlatform, "platform", "", "Build platform: ios, android, or web (requires --build)")
	testRunCmd.Flags().StringVar(&runLocation, "location", "", "Initial GPS location as lat,lng (e.g. 37.7749,-122.4194)")
	testRunCmd.Flags().BoolVar(&runDeviceSelect, "device", false, "Interactively select device model and OS version")
	testRunCmd.Flags().StringVar(&runDeviceModel, "device-model", "", "Target device model (e.g. \"iPhone 16\")")
	testRunCmd.Flags().StringVar(&runOsVersion, "os-version", "", "Target OS version (e.g. \"iOS 18.5\"); defaults to the Android default runtime when --device-model runs it, otherwise the newest runtime it supports")
	testRunCmd.Flags().StringVar(&runOrientation, "orientation", "", "Initial device orientation (portrait or landscape)")
	testRunCmd.Flags().BoolVar(&runFailFast, "fail-fast", false, "Halt the run on the first failed step or validation (overrides the test's stored run_config for this run)")
	testRunCmd.Flags().BoolVar(&runFastDiagnostics, diagnosticsmode.FastFlagName, false, "Start sooner without hardware metrics, network traffic, app data state or runtime diagnostics; keeps the video, step timeline and device logs. iOS simulators only (diagnostics mode fast)")
	testRunCmd.Flags().StringArrayVar(&runLaunchEnv, "launch-env", nil, "Inline launch environment variable as KEY=VALUE applied to the app launch (repeatable; overrides attached launch vars). NAME alone sends the local environment variable NAME as a secret, which reports record by key only")
	testRunCmd.Flags().StringArrayVar(&runLaunchVars, "launch-var", nil, "Org launch variable key or ID to apply to this run (repeatable)")
	testRunCmd.Flags().StringArrayVar(&runLaunchArgSets, "launch-arg-set", nil, "Stored iOS argument-set name or ID to apply to this run (repeatable)")
	testRunCmd.Flags().StringArrayVar(&runLaunchArguments, "launch-arg", nil, "Inline non-secret iOS app argument token (repeatable; order preserved)")
	testRunCmd.Flags().StringVar(&runCookiesFile, "cookies-file", "", "Web tests only: Playwright storage state or a JSON array of cookies the browser holds before it opens the app")
	testRunCmd.Flags().StringVar(&runSessionProfile, "session-profile", "", runSessionProfileFlagUsage)
	testRunCmd.Flags().BoolVar(&runDisableInheritedLaunchVars, "no-inherited-launch-vars", false, "Ignore REVYL_INHERITED_LAUNCH_ENV_VAR_IDS entirely; explicit launch variables still apply")
	testRunCmd.Flags().StringArrayVar(&runVars, "var", nil, "Runtime variable override as key=value (repeatable, referenced as {{key}})")
	testRunCmd.Flags().BoolVar(&runFromCheckout, fromCheckoutFlagName, false, fromCheckoutFlagUsage)
	analytics.MarkFlagValue(testRunCmd, fromCheckoutFlagName)
	analytics.MarkFlagValue(testRunCmd, "retries")
	analytics.MarkFlagValue(testRunCmd, "no-wait")
	analytics.MarkFlagValue(testRunCmd, "open")
	analytics.MarkFlagValue(testRunCmd, "no-open")
	analytics.MarkFlagValue(testRunCmd, "timeout")
	analytics.MarkFlagValue(testRunCmd, "json")
	analytics.MarkFlagValue(testRunCmd, "github-actions")
	analytics.MarkFlagValue(testRunCmd, "verbose")
	analytics.MarkFlagValue(testRunCmd, "build")
	analytics.MarkFlagValue(testRunCmd, allBranchesFlagName)
	analytics.MarkFlagValue(testRunCmd, "build-profile")
	analytics.MarkFlagValue(testRunCmd, "platform")
	analytics.MarkFlagValue(testRunCmd, "device")
	analytics.MarkFlagValue(testRunCmd, "orientation")
	analytics.MarkFlagValue(testRunCmd, "fail-fast")
	analytics.MarkFlagValue(testRunCmd, "launch-var")
	analytics.MarkFlagValue(testRunCmd, "no-inherited-launch-vars")
	analytics.MarkFlagValue(testRunCmd, "var")

	// test cancel flags (inherits global --json)

	// test create flags
	testCreateCmd.Flags().StringVar(&createTestPlatform, "platform", "", "Target platform (android, ios, web)")
	testCreateCmd.Flags().StringVar(&createTestAppID, "app", "", "App ID to associate with the test")
	testCreateCmd.Flags().BoolVar(&createTestNoOpen, "no-open", false, "Skip opening browser to test editor")
	testCreateCmd.Flags().BoolVar(&createTestForce, "force", false, "Update existing test if name already exists")
	testCreateCmd.Flags().BoolVar(&createTestDryRun, "dry-run", false, "Show what would be created without creating")
	testCreateCmd.Flags().StringVar(&createTestFromFile, "from-file", "", "Create test from YAML file (copies to .revyl/tests/ and pushes)")
	testCreateCmd.Flags().StringVar(&createTestFromSession, "from-session", "", "Create test from a completed device session (not inside an agent run)")
	testCreateCmd.Flags().IntVar(&createTestCompileTimeout, "compile-timeout", 120, "Seconds to wait while compiling a session")
	testCreateCmd.Flags().BoolVar(&createTestInteractive, "interactive", false, "Create test interactively with real-time device feedback")
	testCreateCmd.Flags().StringSliceVar(&createTestModules, "module", nil, "Module name or ID to insert as module_import block (can be repeated)")
	testCreateCmd.Flags().StringSliceVar(&createTestTags, "tag", nil, "Tag to assign after creation (can be repeated)")
	analytics.MarkFlagValue(testCreateCmd, "platform")
	analytics.MarkFlagValue(testCreateCmd, "no-open")
	analytics.MarkFlagValue(testCreateCmd, "force")
	analytics.MarkFlagValue(testCreateCmd, "dry-run")
	analytics.MarkFlagValue(testCreateCmd, "compile-timeout")
	analytics.MarkFlagValue(testCreateCmd, "interactive")

	// test rename flags
	testRenameCmd.Flags().BoolVar(&renameNonInteractive, "non-interactive", false, "Disable prompts; requires both positional args")
	testRenameCmd.Flags().BoolVarP(&renameYes, "yes", "y", false, "Auto-accept default rename prompts")

	// test delete flags
	testDeleteCmd.Flags().BoolVarP(&deleteForce, "force", "f", false, "Skip confirmation prompt")
	testDeleteCmd.Flags().BoolVar(&deleteRemoteOnly, "remote-only", false, "Only delete from remote, keep local files")
	testDeleteCmd.Flags().BoolVar(&deleteLocalOnly, "local-only", false, "Only delete local files, keep remote")

	// test open flags
	testOpenCmd.Flags().BoolVar(&openTestInteractive, "interactive", false, "Edit test interactively with real-time device feedback")
	testOpenCmd.Flags().BoolVar(&openTestNoOpen, "no-open", false, "Skip opening browser (with --interactive: output URL and wait for Ctrl+C)")
}
