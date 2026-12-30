// Package main provides tests management commands.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/checkoutdefinitions"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/sync"
	"github.com/revyl/cli/internal/ui"
	"github.com/revyl/cli/internal/util"
)

var (
	testsForce      bool
	testsLimit      int
	testsPlatform   string
	testsTag        string
	testsListJSON   bool
	testsRemoteJSON bool
	testsPushDryRun bool
	testsPullDryRun bool
	testsPullAll    bool

	testsPullAppNamesOrIDs []string

	testsPushIncludeModulesAndScripts bool
	testsPullIncludeModulesAndScripts bool

	testDuplicateName  string
	testRestoreVersion int
)

func init() {
	// Configure flags for subcommands
	testsPushCmd.Flags().BoolVar(&testsForce, "force", false, "Overwrite the saved test, even when its version moved on or this file isn't linked to the saved test with its name")
	testsPushCmd.Flags().BoolVar(&testsPushDryRun, "dry-run", false, "Show what would be pushed without pushing")
	testsPushCmd.Flags().BoolVar(&testsPushIncludeModulesAndScripts, "include-modules-and-scripts", false, "Also update the saved modules and scripts the pushed tests use to match their files")

	testsPullCmd.Flags().BoolVar(&testsForce, "force", false, "Force overwrite local")
	testsPullCmd.Flags().BoolVar(&testsPullDryRun, "dry-run", false, "Show what would be pulled without pulling")
	testsPullCmd.Flags().BoolVar(&testsPullAll, "all", false, "Pull all tests from the organization, including those not in local config")
	testsPullCmd.Flags().StringArrayVar(&testsPullAppNamesOrIDs, "app", nil, "With --all, pull only the tests on this `app`, by name or ID; repeat for several apps")
	testsPullCmd.Flags().BoolVar(&testsPullIncludeModulesAndScripts, "include-modules-and-scripts", false, "Also write the saved modules and scripts the pulled tests use to .revyl/modules and .revyl/scripts")

	testsRemoteCmd.Flags().IntVar(&testsLimit, "limit", 50, "Maximum number of tests to return")
	testsRemoteCmd.Flags().StringVar(&testsPlatform, "platform", "", "Filter by platform (android, ios, web)")
	testsRemoteCmd.Flags().StringVar(&testsTag, "tag", "", "Filter by tag name")
	testsRemoteCmd.Flags().BoolVar(&testsRemoteJSON, "json", false, "Output results as JSON")

	testsListCmd.Flags().BoolVar(&testsListJSON, "json", false, "Output results as JSON")

	testDuplicateCmd.Flags().StringVar(&testDuplicateName, "name", "", "Name for the duplicated test")

	testRestoreCmd.Flags().IntVar(&testRestoreVersion, "version", 0, "Version number to restore")
	_ = testRestoreCmd.MarkFlagRequired("version")
}

var testsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List tests with sync status",
	Long: `List all tests showing local and remote versions.

Shows sync status:
  synced      - Local and remote are in sync
  modified    - Local has changes not pushed
  outdated    - Remote has changes not pulled
  local-only  - Test exists only locally
  remote-only - Test exists only on remote`,
	Example: `  revyl test list
  revyl test list --json`,
	RunE: runTestsList,
}

// testsPushCmd pushes local changes to remote.
var testsPushCmd = &cobra.Command{
	Use:   "push [name]",
	Short: "Push local changes to remote",
	Long: `Push local test changes to the Revyl server.

If a test name is provided, only that test is pushed.
Otherwise, all modified tests are pushed.

Before writing any test, the push creates the scripts, then the modules, that
the pushed tests use and that have a file in .revyl/scripts or .revyl/modules
but no saved copy. It updates an existing script or module only with
--include-modules-and-scripts: then it also saves each file that differs from
its saved copy, prints every script and module it changes, and names the other
saved tests that use one.

When .revyl/config.yaml sets run_test_definitions_from_git, runs use the
test files in Git and a push only updates the saved fallback copies. To keep
changes made in Git after turning Run tests from Git off, run
revyl test push --force --include-modules-and-scripts in a checkout that has
them.

Examples:
  revyl test push              # Push all modified tests
  revyl test push login-flow   # Push specific test
  revyl test push --force      # Force overwrite remote
  revyl test push --force --include-modules-and-scripts   # Also update modules and scripts`,
	Example: `  revyl test push
  revyl test push login-flow
  revyl test push login-flow --force
  revyl test push --force --include-modules-and-scripts
  revyl test push --dry-run`,
	RunE: runTestsPush,
}

// testsPullCmd pulls remote changes to local.
var testsPullCmd = &cobra.Command{
	Use:   "pull [name]",
	Short: "Pull remote changes to local",
	Long: `Pull test changes from the Revyl server.

If a test name is provided, only that test is pulled.
Otherwise, pulls all tests that are in your local config.

Use --all to discover and pull ALL tests from your organization,
including those created in the app UI that aren't in local config yet.
Add --app to pull only the tests on that app, by app name or ID, and
repeat it for several apps; revyl app list shows each app's name and ID.

Add --include-modules-and-scripts to also write the saved modules the pulled
tests use, and the scripts those tests and modules use, to .revyl/modules and
.revyl/scripts, the files a run from Git reads. Without it, revyl module pull
and revyl script pull write every saved module and script in the organization.
A module or script file with other content is kept unless --force is set.

Examples:
  revyl test pull                        # Pull all tests in local config
  revyl test pull login-flow             # Pull specific test
  revyl test pull --all                  # Pull all org tests (including remote-only)
  revyl test pull --all --app "My App"   # Pull only the tests on My App
  revyl test pull --all --app "My App" --include-modules-and-scripts   # Plus the modules and scripts they use
  revyl test pull --force                # Force overwrite local`,
	Example: `  revyl test pull
  revyl test pull login-flow
  revyl test pull --all --app "My App" --include-modules-and-scripts
  revyl test pull --all
  revyl test pull --all --app "My App"
  revyl test pull --all --app "My iOS App" --app "My Android App"
  revyl test pull --force`,
	RunE: runTestsPull,
}

// testsDiffCmd shows diff between local and remote.
var testsDiffCmd = &cobra.Command{
	Use:   "diff <name>",
	Short: "Show diff between local and remote",
	Long: `Compare a test's file with the test saved in Revyl, as revyl test pull would
write it: its steps, variables and other settings. Lines that start with - come
from the file, and lines that start with + from the saved test.`,
	Example: `  revyl test diff login-flow`,
	Args:    cobra.ExactArgs(1),
	RunE:    runTestsDiff,
}

// testsRemoteCmd lists all tests in the organization.
var testsRemoteCmd = &cobra.Command{
	Use:   "remote",
	Short: "List all tests in your organization",
	Long: `List all tests available in your Revyl organization.

This shows all tests regardless of local project configuration.
Useful for discovering tests or working without a local .revyl/config.yaml.

When filtering by tag, a TAGS column is included in the output.

Examples:
  revyl test remote                  # List all tests
  revyl test remote --limit 20       # Limit results
  revyl test remote --platform ios   # Filter by platform
  revyl test remote --tag regression # Filter by tag`,
	RunE: runTestsRemote,
}

// runTestsList lists tests with sync status.
func runTestsList(cmd *cobra.Command, args []string) error {
	// Check if --json flag is set (either local or global)
	jsonOutput := testsListJSON
	if globalJSON, _ := cmd.Root().PersistentFlags().GetBool("json"); globalJSON {
		jsonOutput = true
	}

	// Check authentication
	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}

	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current directory: %w", err)
	}

	project, err := config.ResolveProjectContext(cwd, "")
	if err != nil {
		return actionableLocalConfigError(err)
	}

	// Load local tests
	testsDir := project.TestsDir
	localTests, err := config.LoadLocalTests(testsDir)
	if err != nil {
		if !jsonOutput {
			ui.PrintWarning("Could not load local tests: %v", err)
		}
		localTests = make(map[string]*config.LocalTest)
	}

	// Fetch remote test info
	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)
	resolver := sync.NewResolver(client, nil, localTests)

	if !jsonOutput {
		ui.StartSpinner("Fetching test status...")
	}
	statuses, err := resolver.GetAllStatuses(cmd.Context(), testsDir)
	if !jsonOutput {
		ui.StopSpinner()
	}

	if err != nil {
		ui.PrintError("Failed to fetch test status: %v", err)
		return err
	}

	if jsonOutput {
		// Output as JSON
		output := make([]map[string]interface{}, 0, len(statuses))
		for _, s := range statuses {
			item := map[string]interface{}{
				"name":           s.Name,
				"status":         s.Status.String(),
				"local_version":  s.LocalVersion,
				"remote_version": s.RemoteVersion,
				"last_sync":      s.LastSync,
			}
			output = append(output, item)
		}
		data, _ := json.MarshalIndent(output, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	if len(statuses) == 0 {
		if organization := organizationToName(""); organization != "" {
			ui.PrintInfo("No tests found in %s", organization)
		} else {
			ui.PrintInfo("No tests found")
		}
		ui.PrintInfo("Add test aliases to .revyl/config.yaml or run 'revyl test create <name>' to create tests")
		return nil
	}

	ui.Println()

	// Create table with dynamic column widths
	table := ui.NewTable("NAME", "STATUS", "LOCAL", "REMOTE", "LAST SYNC")
	table.SetMinWidth(0, 15) // NAME
	table.SetMinWidth(1, 10) // STATUS

	for _, s := range statuses {
		localVer := "-"
		if s.LocalVersion > 0 {
			localVer = fmt.Sprintf("v%d", s.LocalVersion)
		}
		remoteVer := "-"
		if s.RemoteVersion > 0 {
			remoteVer = fmt.Sprintf("v%d", s.RemoteVersion)
		}
		table.AddRow(s.Name, s.Status.String(), localVer, remoteVer, s.LastSync)
	}

	table.Render()

	ui.PrintNextSteps([]ui.NextStep{
		{Label: "Run a test:", Command: "revyl test run <name>"},
		{Label: "Create a test:", Command: "revyl test create <name>"},
	})

	return nil
}

// runTestsPush pushes local changes to remote.
func runTestsPush(cmd *cobra.Command, args []string) error {
	// Check authentication
	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}

	// Load project config
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current directory: %w", err)
	}

	project, err := resolveSyncProjectFiles(cwd)
	if err != nil {
		ui.PrintError("%v", err)
		return err
	}
	// Load local tests
	testsDir := project.TestsDir
	localTests, err := config.LoadLocalTests(testsDir)
	if err != nil {
		ui.PrintWarning("Could not load local tests: %v", err)
		return err
	}

	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)
	resolver := sync.NewResolver(client, nil, localTests)

	var testName string
	if len(args) > 0 {
		testName = args[0]
	}

	if project.Context.Authored.RunTestDefinitionsFromGit {
		ui.PrintInfo("%s", checkoutdefinitions.SavedCopiesNotice(project.Context, "this push"))
	}
	pushedTestNames := slices.Sorted(maps.Keys(localTests))
	if testName != "" {
		pushedTestNames = []string{testName}
	}

	// Handle dry-run mode
	if testsPushDryRun {
		ui.StartSpinner("Checking what would be pushed...")
		statuses, err := resolver.GetAllStatuses(cmd.Context(), testsDir)
		ui.StopSpinner()

		if err != nil {
			ui.PrintError("Failed to check status: %v", err)
			return err
		}

		ui.Println()
		ui.PrintInfo("Dry-run mode - showing what would be pushed:")
		ui.Println()

		var toPush []sync.TestSyncStatus
		for _, s := range statuses {
			// Filter by name if specified
			if testName != "" && s.Name != testName {
				continue
			}
			// Only show tests that would be pushed (modified or local-only)
			if s.Status == sync.StatusModified || s.Status == sync.StatusLocalOnly {
				toPush = append(toPush, s)
			}
		}

		if len(toPush) == 0 {
			ui.PrintInfo("No tests to push")
		} else {
			for _, s := range toPush {
				ui.PrintInfo("  %s (%s)", s.Name, s.Status.String())
				if s.LocalVersion > 0 {
					ui.PrintDim("    Local version: v%d", s.LocalVersion)
				}
				if s.RemoteVersion > 0 {
					ui.PrintDim("    Remote version: v%d", s.RemoteVersion)
				}
			}
		}
		moduleAndScriptPlan, err := planModuleAndScriptFilePush(cmd.Context(), client, project.Context, localTests, pushedTestNames, testsPushIncludeModulesAndScripts)
		if err != nil {
			ui.PrintError("%v", err)
			return err
		}
		printModuleAndScriptFilePushPlan(moduleAndScriptPlan)

		ui.Println()
		ui.PrintSuccess("Dry-run complete - no changes made")
		return nil
	}

	ui.StartSpinner("Checking test status...")
	statuses, err := resolver.GetAllStatuses(cmd.Context(), testsDir)
	ui.StopSpinner()
	if err != nil {
		ui.PrintError("Failed to check status: %v", err)
		return err
	}

	testsToValidate := make([]string, 0)
	if testName != "" {
		if _, ok := localTests[testName]; !ok {
			return fmt.Errorf("test not found: %s", testName)
		}
		testsToValidate = append(testsToValidate, filepath.Join(testsDir, testName+".yaml"))
	} else {
		for _, s := range statuses {
			if s.Status == sync.StatusModified || s.Status == sync.StatusLocalOnly {
				testsToValidate = append(testsToValidate, filepath.Join(testsDir, s.Name+".yaml"))
			}
		}
	}
	moduleAndScriptPlan, err := planModuleAndScriptFilePush(cmd.Context(), client, project.Context, localTests, pushedTestNames, testsPushIncludeModulesAndScripts)
	if err != nil {
		ui.PrintError("%v", err)
		return err
	}
	pushErr := pushLocalTests(cmd, client, project.Context, resolver, moduleAndScriptPlan, testName, testsToValidate, testsForce)
	if testName != "" {
		return pushErr
	}
	skipped := unreadableLocalTestFiles(testsDir, localTests)
	for _, skipErr := range skipped {
		ui.PrintError("%v", skipErr)
	}
	return errors.Join(append([]error{pushErr}, skipped...)...)
}

// unreadableLocalTestFiles returns an error for each test file in testsDir
// that the loaded tests skipped because it can't be read, so a push of every
// test fails instead of leaving that test's saved copy stale.
func unreadableLocalTestFiles(testsDir string, localTests map[string]*config.LocalTest) []error {
	var skipped []error
	for _, alias := range config.ListLocalTestAliases(testsDir) {
		if _, loaded := localTests[alias]; loaded {
			continue
		}
		if loadErr := config.LocalTestFileLoadError(filepath.Join(testsDir, alias+".yaml")); loadErr != nil {
			skipped = append(skipped, fmt.Errorf(".revyl/tests/%s.yaml can't be read, so the push skipped it: %w", alias, loadErr))
		}
	}
	return skipped
}

// runTestsPull pulls remote changes to local.
func runTestsPull(cmd *cobra.Command, args []string) error {
	if len(testsPullAppNamesOrIDs) > 0 && len(args) > 0 {
		return fmt.Errorf("--app can't be combined with a test name; `revyl test pull %s` pulls that test whatever its app", args[0])
	}
	if len(testsPullAppNamesOrIDs) > 0 && !testsPullAll {
		return fmt.Errorf("--app picks which app's tests --all pulls; run `revyl test pull --all --app <app name or ID>`")
	}

	// Check authentication
	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}

	// Load project config
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current directory: %w", err)
	}

	project, err := resolveSyncProjectFiles(cwd)
	if err != nil {
		return actionableLocalConfigError(err)
	}
	if !testsPullDryRun {
		if err := ensureDefinitionFilesAreGitVisible(project.Context); err != nil {
			return err
		}
	}
	testsDir := project.TestsDir
	localTests, err := config.LoadLocalTests(testsDir)
	if err != nil {
		localTests = make(map[string]*config.LocalTest)
	}

	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)

	pullLocalTests := localTests
	var appIDByRemoteTestID map[string]string

	// If --all flag is set, discover remote-only tests and create local YAML stubs
	if testsPullAll && len(args) == 0 {
		pickedAppNameByID := make(map[string]string, len(testsPullAppNamesOrIDs))
		for _, appNameOrID := range testsPullAppNamesOrIDs {
			appID, appName, err := resolveAppNameOrID(cmd, client, appNameOrID)
			if err != nil {
				return err
			}
			pickedAppNameByID[appID] = appName
		}
		pickedAppNames := slices.Sorted(maps.Values(pickedAppNameByID))

		ui.StartSpinner("Discovering all organization tests...")
		remoteTests, err := client.ListAllOrgTests(cmd.Context(), 200)
		ui.StopSpinner()

		if err != nil && len(pickedAppNameByID) > 0 {
			return fmt.Errorf("list your organization's tests to find the ones on %s: %w", strings.Join(pickedAppNames, ", "), err)
		}
		if err != nil {
			ui.PrintWarning("Failed to fetch remote tests: %v", err)
		} else {
			appIDByRemoteTestID = make(map[string]string, len(remoteTests))
			for _, t := range remoteTests {
				appIDByRemoteTestID[t.ID] = t.AppID
			}
			if len(pickedAppNameByID) > 0 {
				pickedRemoteTests := make([]api.SimpleTest, 0, len(remoteTests))
				for _, t := range remoteTests {
					if _, picked := pickedAppNameByID[t.AppID]; picked {
						pickedRemoteTests = append(pickedRemoteTests, t)
					}
				}
				if len(pickedRemoteTests) == 0 {
					ui.PrintInfo("No tests in your organization are on %s", strings.Join(pickedAppNames, ", "))
					return nil
				}
				remoteTests = pickedRemoteTests
			}

			// Build a set of known remote IDs from local YAML files
			existingIDs := make(map[string]bool)
			for _, local := range localTests {
				if local != nil && local.Meta.RemoteID != "" {
					existingIDs[local.Meta.RemoteID] = true
				}
			}

			// Discover remote-only tests and create local YAML stubs
			newCount := 0
			if mkErr := os.MkdirAll(testsDir, 0755); mkErr != nil {
				ui.PrintWarning("Failed to create tests directory: %v", mkErr)
			} else {
				for _, t := range remoteTests {
					if existingIDs[t.ID] {
						continue
					}
					sanitizedName := util.SanitizeForFilename(t.Name)
					if sanitizedName == "" {
						sanitizedName = fmt.Sprintf("test-%s", truncatePrefix(t.ID, 8))
					}
					// Handle collisions
					finalName := sanitizedName
					for i := 2; localTests[finalName] != nil && localTests[finalName].Meta.RemoteID != t.ID; i++ {
						finalName = fmt.Sprintf("%s-%d", sanitizedName, i)
					}
					localTest := &config.LocalTest{
						Meta: config.TestMeta{RemoteID: t.ID},
					}
					testPath := filepath.Join(testsDir, finalName+".yaml")
					if loadErr := config.LocalTestFileLoadError(testPath); loadErr != nil {
						ui.PrintWarning("Skipped importing %s: .revyl/tests/%s.yaml can't be read: %v; fix the file and pull again", t.Name, finalName, loadErr)
						continue
					}
					if !testsPullDryRun {
						if saveErr := config.SaveLocalTest(testPath, localTest); saveErr != nil {
							ui.PrintWarning("Failed to save %s: %v", finalName, saveErr)
							continue
						}
					}
					localTests[finalName] = localTest
					newCount++
				}
			}

			if newCount > 0 && len(pickedAppNameByID) > 0 {
				ui.PrintInfo("Discovered %d new test(s) on %s", newCount, strings.Join(pickedAppNames, ", "))
			} else if newCount > 0 {
				ui.PrintInfo("Discovered %d new test(s) from organization", newCount)
			}

			if len(pickedAppNameByID) > 0 {
				pullLocalTests = make(map[string]*config.LocalTest)
				for name, local := range localTests {
					if _, picked := pickedAppNameByID[appIDByRemoteTestID[local.Meta.RemoteID]]; picked {
						pullLocalTests[name] = local
					}
				}
			}
		}
	}

	resolver := sync.NewResolver(client, nil, pullLocalTests)

	var testName string
	if len(args) > 0 {
		testName = args[0]
	}

	// Handle dry-run mode
	if testsPullDryRun {
		ui.StartSpinner("Checking what would be pulled...")
		statuses, err := resolver.GetAllStatuses(cmd.Context(), testsDir)
		ui.StopSpinner()

		if err != nil {
			ui.PrintError("Failed to check status: %v", err)
			return err
		}

		ui.Println()
		ui.PrintInfo("Dry-run mode - showing what would be pulled:")
		ui.Println()

		var toPull []sync.TestSyncStatus
		for _, s := range statuses {
			// Filter by name if specified
			if testName != "" && s.Name != testName {
				continue
			}
			// Only show tests that would be pulled (outdated or remote-only)
			if s.Status == sync.StatusOutdated || s.Status == sync.StatusRemoteOnly {
				toPull = append(toPull, s)
			}
		}

		if len(toPull) == 0 {
			ui.PrintInfo("No tests to pull")
		} else {
			for _, s := range toPull {
				ui.PrintInfo("  %s (%s)", s.Name, s.Status.String())
				if s.LocalVersion > 0 {
					ui.PrintDim("    Local version: v%d", s.LocalVersion)
				}
				if s.RemoteVersion > 0 {
					ui.PrintDim("    Remote version: v%d", s.RemoteVersion)
				}
			}
		}
		if testsPullIncludeModulesAndScripts {
			ui.StartSpinner("Reading the tests the pull would write...")
			scriptNames, moduleNames := resolver.FetchNameMappings(cmd.Context())
			blocksByTest := map[string][]config.TestBlock{}
			for _, s := range toPull {
				blocks, err := resolver.RemoteTestBlocks(cmd.Context(), s.RemoteID, scriptNames, moduleNames)
				if err != nil {
					ui.StopSpinner()
					return fmt.Errorf("%s: %w", s.Name, err)
				}
				blocksByTest[s.Name] = blocks
			}
			ui.StopSpinner()
			for name, local := range pullLocalTests {
				if _, pulled := blocksByTest[name]; !pulled && (testName == "" || name == testName) {
					blocksByTest[name] = local.Test.Blocks
				}
			}
			if err := printModuleAndScriptFilesPullWouldWrite(cmd.Context(), client, project.Context, blocksByTest); err != nil {
				return err
			}
		}

		ui.Println()
		ui.PrintSuccess("Dry-run complete - no changes made")
		return nil
	}

	ui.StartSpinner("Pulling tests...")
	results, err := resolver.PullFromRemote(cmd.Context(), testName, testsDir, testsForce)
	ui.StopSpinner()

	if err != nil {
		ui.PrintError("Pull failed: %v", err)
		return err
	}

	ui.Println()
	pulledCount := 0
	pulledPaths := make([]string, 0, len(results))
	for _, r := range results {
		if r.Error != nil {
			ui.PrintError("%s: %v", r.Name, r.Error)
		} else if r.Conflict {
			ui.PrintWarning("%s: local changes would be overwritten (use --force)", r.Name)
		} else {
			ui.PrintSuccess("%s: pulled v%d", r.Name, r.NewVersion)
			pulledCount++
			pulledPaths = append(pulledPaths, filepath.Join(testsDir, r.Name+".yaml"))
		}
	}
	if err := ensureDefinitionFilesAreGitVisible(project.Context, pulledPaths...); err != nil {
		return err
	}
	if testsPullIncludeModulesAndScripts {
		testPaths := make([]string, 0, len(pullLocalTests))
		for name := range pullLocalTests {
			if testName == "" || name == testName {
				testPaths = append(testPaths, filepath.Join(testsDir, name+".yaml"))
			}
		}
		if err := pullModuleAndScriptFilesUsedBy(cmd.Context(), client, project.Context, testPaths, testsForce); err != nil {
			return err
		}
	}

	if len(testsPullAppNamesOrIDs) == 0 && appIDByRemoteTestID != nil {
		pulledAppIDs := make(map[string]bool)
		for _, r := range results {
			if r.Error != nil || r.Conflict {
				continue
			}
			if appID := appIDByRemoteTestID[pullLocalTests[r.Name].Meta.RemoteID]; appID != "" {
				pulledAppIDs[appID] = true
			}
		}
		if len(pulledAppIDs) > 1 {
			ui.Println()
			ui.PrintInfo("These tests are on %d apps. To pull only one app's tests, run `revyl test pull --all --app <app name or ID>` (`revyl app list` shows each app's name and ID).", len(pulledAppIDs))
		}
	}

	// If not using --all, hint about it when there might be more tests
	if !testsPullAll && testName == "" && pulledCount == 0 {
		ui.Println()
		ui.PrintDim("To pull all tests from your organization (including those not in local config):")
		ui.PrintDim("  revyl test pull --all")
	}

	return nil
}

// runTestsDiff shows diff between local and remote.
func runTestsDiff(cmd *cobra.Command, args []string) error {
	testName := args[0]

	// Check authentication
	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}

	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current directory: %w", err)
	}

	project, err := config.ResolveProjectContext(cwd, "")
	if err != nil {
		return actionableLocalConfigError(err)
	}

	testsDir := project.TestsDir
	localTests, err := config.LoadLocalTests(testsDir)
	if err != nil {
		localTests = make(map[string]*config.LocalTest)
	}

	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)
	resolver := sync.NewResolver(client, nil, localTests)

	ui.StartSpinner("Fetching diff...")
	diff, err := resolver.GetDiff(cmd.Context(), testName, testsDir)
	ui.StopSpinner()

	if err != nil {
		ui.PrintError("Failed to get diff: %v", err)
		return err
	}

	if diff == "" {
		ui.PrintInfo("No differences found")
		return nil
	}

	ui.Println()
	ui.PrintDiff(diff)

	return nil
}

// runTestsRemote lists all tests in the organization.
//
// Parameters:
//   - cmd: The cobra command being executed
//   - args: Command line arguments (unused)
//
// Returns:
//   - error: Any error that occurred while listing tests
func runTestsRemote(cmd *cobra.Command, args []string) error {
	// Check if --json flag is set (either local or global)
	jsonOutput := testsRemoteJSON
	if globalJSON, _ := cmd.Root().PersistentFlags().GetBool("json"); globalJSON {
		jsonOutput = true
	}

	// Check authentication
	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}

	// Create API client with dev mode support
	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)

	// When --tag is used, we need the full get_tests endpoint which includes tags
	if testsTag != "" {
		return runTestsRemoteWithTags(cmd, client, jsonOutput)
	}

	if !jsonOutput {
		ui.StartSpinner("Fetching tests from organization...")
	}
	tests, total, err := fetchRemoteTests(cmd.Context(), client, testsPlatform, testsLimit)
	if !jsonOutput {
		ui.StopSpinner()
	}

	if err != nil {
		ui.PrintError("Failed to fetch tests: %v", err)
		return err
	}

	if jsonOutput {
		// Output as JSON
		output := map[string]interface{}{
			"tests": tests,
			"count": len(tests),
			"total": total,
		}
		data, _ := json.MarshalIndent(output, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	if len(tests) == 0 && testsPlatform != "" {
		ui.PrintInfo("No tests found for platform: %s", testsPlatform)
		return nil
	}

	if len(tests) == 0 {
		ui.PrintInfo("No tests found in %s", organizationToName("your organization"))
		ui.PrintInfo("Create tests at %s", config.GetAppURL(devMode))
		return nil
	}

	ui.Println()
	ui.PrintInfo("Tests in your organization (%d total):", total)
	ui.Println()

	// Create table with dynamic column widths
	table := ui.NewTable("NAME", "PLATFORM", "ID")
	table.SetMinWidth(0, 25) // NAME - ensure readable width
	table.SetMinWidth(1, 8)  // PLATFORM
	table.SetMinWidth(2, 36) // ID - UUIDs are 36 chars

	for _, t := range tests {
		table.AddRow(t.Name, t.Platform, t.ID)
	}

	table.Render()

	if total > len(tests) {
		ui.Println()
		ui.PrintDim("Showing %d of %d tests. Use --limit to see more.", len(tests), total)
	}

	ui.PrintNextSteps([]ui.NextStep{
		{Label: "Run a test:", Command: "revyl test run <name>"},
		{Label: "Create a test:", Command: "revyl test create <name>"},
	})

	return nil
}

// fetchRemoteTests returns up to limit of the organization's tests and how
// many there are in all. With a platform, it matches every test's platform
// case-insensitively before applying the limit, since the API returns names
// like "Android" and does not filter by platform.
func fetchRemoteTests(ctx context.Context, client *api.Client, platform string, limit int) ([]api.SimpleTest, int, error) {
	if platform == "" {
		page, err := client.ListOrgTests(ctx, limit, 0)
		if err != nil {
			return nil, 0, err
		}
		return page.Tests, page.Count, nil
	}
	all, err := client.ListAllOrgTests(ctx, 200)
	if err != nil {
		return nil, 0, err
	}
	matching := make([]api.SimpleTest, 0)
	for _, t := range all {
		if strings.EqualFold(t.Platform, platform) {
			matching = append(matching, t)
		}
	}
	if limit > 0 && len(matching) > limit {
		return matching[:limit], len(matching), nil
	}
	return matching, len(matching), nil
}

// runTestsRemoteWithTags lists tests filtered by tag.
// Uses the full get_tests endpoint which returns tag data per test.
func runTestsRemoteWithTags(cmd *cobra.Command, client *api.Client, jsonOutput bool) error {
	if !jsonOutput {
		ui.StartSpinner("Fetching tests with tags...")
	}
	// Fetch all tests since we filter client-side by tag.
	// Backend max limit is 200, so paginate if needed.
	const pageSize = 200
	var allTests []api.TestWithTags
	offset := 0
	for {
		page, fetchErr := client.ListOrgTestsWithTags(cmd.Context(), pageSize, offset)
		if fetchErr != nil {
			if !jsonOutput {
				ui.StopSpinner()
			}
			ui.PrintError("Failed to fetch tests: %v", fetchErr)
			return fetchErr
		}
		allTests = append(allTests, page.Tests...)
		if len(page.Tests) < pageSize {
			break
		}
		offset += pageSize
	}
	result := &api.CLITestListWithTagsResponse{Tests: allTests, Count: len(allTests)}
	if !jsonOutput {
		ui.StopSpinner()
	}

	// Filter by tag (case-insensitive)
	tagFilter := strings.ToLower(testsTag)
	var filtered []api.TestWithTags
	for _, t := range result.Tests {
		for _, tag := range t.Tags {
			if strings.EqualFold(tag.Name, tagFilter) {
				// Also apply platform filter if set
				if testsPlatform == "" || strings.EqualFold(t.Platform, testsPlatform) {
					filtered = append(filtered, t)
				}
				break
			}
		}
	}

	if jsonOutput {
		type jsonTest struct {
			ID       string   `json:"id"`
			Name     string   `json:"name"`
			Platform string   `json:"platform"`
			Tags     []string `json:"tags"`
		}
		tests := make([]jsonTest, 0, len(filtered))
		for _, t := range filtered {
			var tagNames []string
			for _, tag := range t.Tags {
				tagNames = append(tagNames, tag.Name)
			}
			tests = append(tests, jsonTest{
				ID:       t.ID,
				Name:     t.Name,
				Platform: t.Platform,
				Tags:     tagNames,
			})
		}
		output := map[string]interface{}{
			"tests":      tests,
			"count":      len(tests),
			"tag_filter": testsTag,
		}
		data, _ := json.MarshalIndent(output, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	if len(filtered) == 0 {
		ui.PrintInfo("No tests found with tag \"%s\"", testsTag)
		ui.Println()
		ui.PrintNextSteps([]ui.NextStep{
			{Label: "List all tags:", Command: "revyl tag list"},
			{Label: "Tag a test:", Command: "revyl tag set <test> " + testsTag},
		})
		return nil
	}

	ui.Println()
	ui.PrintInfo("Tests with tag \"%s\" (%d):", testsTag, len(filtered))
	ui.Println()

	table := ui.NewTable("NAME", "PLATFORM", "TAGS", "ID")
	table.SetMinWidth(0, 25) // NAME
	table.SetMinWidth(1, 8)  // PLATFORM
	table.SetMinWidth(2, 15) // TAGS
	table.SetMinWidth(3, 36) // ID

	for _, t := range filtered {
		var tagNames []string
		for _, tag := range t.Tags {
			tagNames = append(tagNames, tag.Name)
		}
		table.AddRow(t.Name, t.Platform, strings.Join(tagNames, ", "), t.ID)
	}

	table.Render()

	ui.PrintNextSteps([]ui.NextStep{
		{Label: "Run a test:", Command: "revyl test run <name>"},
		{Label: "List all tags:", Command: "revyl tag list"},
	})

	return nil
}

// testDuplicateCmd creates a copy of an existing test.
var testDuplicateCmd = &cobra.Command{
	Use:   "duplicate <test>",
	Short: "Duplicate an existing test",
	Long: `Create a copy of an existing test with a new ID.

Optionally provide a name for the duplicate with --name.

EXAMPLES:
  revyl test duplicate login-flow
  revyl test duplicate login-flow --name "Copy of login-flow"`,
	Args: cobra.ExactArgs(1),
	RunE: runTestDuplicate,
}

// runTestDuplicate creates a copy of an existing test.
func runTestDuplicate(cmd *cobra.Command, args []string) error {
	nameOrID := args[0]

	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}

	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)

	testID, _, err := resolveTestID(cmd.Context(), nameOrID, nil, client)
	if err != nil {
		ui.PrintError("Failed to resolve test: %v", err)
		return err
	}

	testIDParsed, err := uuid.Parse(testID)
	if err != nil {
		ui.PrintError("Invalid test ID %q: %v", testID, err)
		return err
	}

	ui.StartSpinner("Duplicating test...")
	result, err := client.DuplicateTest(cmd.Context(), &api.DuplicateTestRequest{
		TestId:  testIDParsed,
		NewName: testDuplicateName,
	})
	ui.StopSpinner()

	if err != nil {
		ui.PrintError("Failed to duplicate test: %v", err)
		return err
	}

	displayName := result.Name
	if displayName == "" {
		displayName = testDuplicateName
	}

	ui.Println()
	ui.PrintSuccess("Test duplicated: \"%s\" (id: %s)", displayName, result.TestId)
	ui.PrintKeyValue("Platform:", normalizePlatform(result.Platform))
	ui.PrintKeyValue("Steps:", fmt.Sprintf("%d", result.StepsCount))
	if result.TagsCopied != nil && *result.TagsCopied > 0 {
		ui.PrintKeyValue("Tags copied:", fmt.Sprintf("%d", *result.TagsCopied))
	}
	if result.VariablesCopied != nil && *result.VariablesCopied > 0 {
		ui.PrintKeyValue("Vars copied:", fmt.Sprintf("%d", *result.VariablesCopied))
	}

	ui.Println()
	ui.PrintNextSteps([]ui.NextStep{
		{Label: "Run this test:", Command: fmt.Sprintf("revyl test run %s", displayName)},
		{Label: "Edit in browser:", Command: fmt.Sprintf("revyl test open %s", displayName)},
	})

	return nil
}

// testVersionsCmd lists version history for a test.
var testVersionsCmd = &cobra.Command{
	Use:   "versions <test>",
	Short: "List version history for a test",
	Long: `Show all saved versions for a test.

EXAMPLES:
  revyl test versions login-flow`,
	Args: cobra.ExactArgs(1),
	RunE: runTestVersions,
}

// runTestVersions lists version history for a test.
func runTestVersions(cmd *cobra.Command, args []string) error {
	nameOrID := args[0]

	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}

	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)

	testID, resolvedName, err := resolveTestID(cmd.Context(), nameOrID, nil, client)
	if err != nil {
		ui.PrintError("Failed to resolve test: %v", err)
		return err
	}

	displayName := resolvedName
	if displayName == "" {
		displayName = nameOrID
	}

	ui.StartSpinner("Fetching versions...")
	result, err := client.GetTestVersions(cmd.Context(), testID)
	ui.StopSpinner()

	if err != nil {
		ui.PrintError("Failed to fetch versions: %v", err)
		return err
	}

	jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json")
	if jsonOutput {
		data, _ := json.MarshalIndent(result, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	if len(result.Versions) == 0 {
		ui.PrintInfo("No versions found for test '%s'", displayName)
		return nil
	}

	ui.Println()
	ui.PrintInfo("Versions for '%s' (%d)", displayName, len(result.Versions))
	ui.Println()

	table := ui.NewTable("VERSION", "MODIFIED BY", "MODIFIED AT")
	table.SetMinWidth(0, 8)
	table.SetMinWidth(1, 20)
	table.SetMinWidth(2, 20)

	for _, v := range result.Versions {
		modifiedBy := "-"
		if v.ModifiedByEmail != nil && *v.ModifiedByEmail != "" {
			modifiedBy = *v.ModifiedByEmail
		} else if v.ModifiedBy != nil && *v.ModifiedBy != (uuid.UUID{}) {
			modifiedBy = v.ModifiedBy.String()
		}
		modifiedAt := v.CreatedAt.Format("2006-01-02 15:04")
		table.AddRow(fmt.Sprintf("v%d", v.Version), modifiedBy, modifiedAt)
	}

	table.Render()

	ui.PrintNextSteps([]ui.NextStep{
		{Label: "Restore a version:", Command: fmt.Sprintf("revyl test restore %s --version <n>", displayName)},
	})

	return nil
}

// testRestoreCmd restores a test to a specific version.
var testRestoreCmd = &cobra.Command{
	Use:   "restore <test>",
	Short: "Restore a test to a specific version",
	Long: `Restore a test to a previously saved version.

Requires --version flag specifying the version number.

EXAMPLES:
  revyl test restore login-flow --version 3`,
	Args: cobra.ExactArgs(1),
	RunE: runTestRestore,
}

// runTestRestore restores a test to a specific version.
func runTestRestore(cmd *cobra.Command, args []string) error {
	nameOrID := args[0]

	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}

	devMode, _ := cmd.Flags().GetBool("dev")
	client := api.NewClientWithDevMode(apiKey, devMode)

	testID, resolvedName, err := resolveTestID(cmd.Context(), nameOrID, nil, client)
	if err != nil {
		ui.PrintError("Failed to resolve test: %v", err)
		return err
	}

	displayName := resolvedName
	if displayName == "" {
		displayName = nameOrID
	}

	ui.StartSpinner(fmt.Sprintf("Restoring '%s' to version %d...", displayName, testRestoreVersion))
	err = client.RestoreTestVersion(cmd.Context(), testID, testRestoreVersion)
	ui.StopSpinner()

	if err != nil {
		ui.PrintError("Failed to restore test: %v", err)
		return err
	}

	ui.PrintSuccess("Test '%s' restored to version %d", displayName, testRestoreVersion)
	return nil
}
