// Package main provides the entry point for the Revyl CLI.
//
// The Revyl CLI is an AI-powered app testing tool that enables
// developers to run tests, manage builds, and create tests interactively.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/revyl/cli/internal/timing"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/log"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.opentelemetry.io/otel"

	"github.com/revyl/cli/internal/agentstart"
	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/tui"
	"github.com/revyl/cli/internal/ui"
)

// Version information set at build time via ldflags.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// rootCmd represents the base command when called without any subcommands.
var rootCmd = &cobra.Command{
	Use:   "revyl",
	Short: ui.Tagline,
	Long:  ui.GetHelpText(),
	// Never dump usage/help after a runtime error: agents parse output, and a
	// help dump buries the actual error. `revyl <cmd> --help` still works.
	SilenceUsage: true,
	// Run handles the no-args case. When running in an interactive TTY
	// (no --json, no --quiet, stdout is a terminal), launches the Bubble Tea TUI hub.
	// Otherwise falls back to the condensed cheat-sheet for agents, CI, and pipes.
	Run: func(cmd *cobra.Command, args []string) {
		jsonOutput, _ := cmd.Flags().GetBool("json")
		quiet, _ := cmd.Flags().GetBool("quiet")
		devMode, _ := cmd.Flags().GetBool("dev")

		if tui.ShouldRunTUI(jsonOutput, quiet) {
			if err := tui.RunHub(version, devMode); err != nil {
				fmt.Fprintf(os.Stderr, "TUI error: %s\n", ui.CleanTerminalText(err.Error()))
				os.Exit(1)
			}
			return
		}

		fmt.Print(ui.GetCondensedHelp())
		if !isSignedIn() {
			fmt.Printf("\n%s\n", ui.CleanTerminalText(notSignedInGuidance(cmd.Context(), devMode, false).Text()))
		}
	},
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		// Honor -C/--chdir before anything reads the working directory, so
		// agents can target a project without relying on shell cd (which is
		// easily lost between tool calls).
		if chdir, _ := cmd.Flags().GetString("chdir"); strings.TrimSpace(chdir) != "" {
			if err := os.Chdir(chdir); err != nil {
				fmt.Fprintf(os.Stderr, "Error: --chdir %s: %s\n", ui.CleanTerminalCell(chdir), ui.CleanTerminalText(err.Error()))
				os.Exit(1)
			}
		}

		debug, _ := cmd.Flags().GetBool("debug")
		if debug {
			log.SetLevel(log.DebugLevel)
			log.Debug("Debug logging enabled")
		}

		// Set debug mode for UI package
		ui.SetDebugMode(debug)

		// Set quiet mode from the global flag, and force it whenever the
		// invoked command runs with --json: machine-readable output must never
		// be preceded by spinner or progress text (agents pipe stdout+stderr
		// to JSON parsers).
		quiet, _ := cmd.Flags().GetBool("quiet")
		jsonFlag, _ := cmd.Flags().GetBool("json")
		ui.SetQuietMode(quiet || jsonFlag)
		configureHumanOutputCleaning(cmd, jsonFlag)

		// Propagate CLI version to the API package so every client
		// automatically sends the correct User-Agent header.
		api.SetDefaultVersion(version)

		// Route api-package debug output (multipart upload part counts,
		// per-part retries) through the UI debug printer.
		api.SetDebugLogger(ui.PrintDebug)

		if !quiet && cmd.HasParent() {
			api.SetKeyExpiryWarner(printAPIKeyExpiryWarning)
			api.SetComputerOperationsLeftWarner(printComputerOperationsLeftWarning)
		}
		finishPendingDeviceApproval(cmd)
		if err := chooseOrganization(cmd); err != nil {
			if cmd != mcpServeCmd {
				fmt.Fprintf(os.Stderr, "Error: %s\n", ui.CleanTerminalText(err.Error()))
				os.Exit(1)
			}
			organizationChoiceError = err
		} else if cmd.HasParent() && cmd.Parent() != authCmd && cmd != mcpServeCmd {
			announceOrganizationOfWrites(cmd)
		}

		if !shouldSkipVersionCheck(cmd) {
			startVersionCheck(version)
		}
		if root := cmd.Root(); !root.SilenceErrors {
			root.SilenceErrors, isErrorPrintedHere = true, true
		}
	},
}

// Execute adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
//
// This function also handles "did you mean" suggestions when users type
// commands in the wrong order (e.g., "revyl open test" instead of "revyl test open").
func Execute() {
	installAnalytics(rootCmd)
	acceptAppIDForAppFlags(rootCmd)
	installAgentToolingHelp(rootCmd)
	installNotSignedInHelp(rootCmd)

	err := executeWithNotices(rootCmd)
	timing.RecordProcess()
	if err != nil {
		recordToolCallAPIError(err)
		// Check if this is an unknown command error and provide suggestions
		errStr := err.Error()
		if strings.Contains(errStr, "unknown command") {
			// Extract the unknown command from the error message
			// Error format: unknown command "open" for "revyl"
			if start := strings.Index(errStr, `unknown command "`); start != -1 {
				start += len(`unknown command "`)
				if end := strings.Index(errStr[start:], `"`); end != -1 {
					unknownCmd := errStr[start : start+end]

					// Get the original args (skip program name)
					args := os.Args[1:]

					// Try to suggest a correct command
					if suggestion, found := suggestCorrectCommand(unknownCmd, args, rootCmd); found {
						printCommandSuggestion(suggestion)
					}
				}
			}
		}
		var exitErr *commandExitError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.code)
		}
		os.Exit(1)
	}
}

// acceptAppIDForAppFlags lets each command whose --app names an app also take
// --app-id, the spelling device start and dev use. The alias is a normalized
// flag name, so help and revyl schema still list only --app. device open-app is
// skipped because its --app names a system app or bundle ID. Naming two
// different apps through the two spellings is refused rather than letting the
// last one win.
func acceptAppIDForAppFlags(cmd *cobra.Command) {
	appFlag := cmd.Flags().Lookup("app")
	if cmd != deviceOpenAppCmd && appFlag != nil && cmd.Flags().Lookup("app-id") == nil {
		cmd.Flags().SetNormalizeFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
			if name == "app-id" {
				return "app"
			}
			return pflag.NormalizedName(name)
		})
		if _, wrapped := appFlag.Value.(singleAppValue); !wrapped && appFlag.Value.Type() == "string" {
			appFlag.Value = singleAppValue{Value: appFlag.Value, flag: appFlag}
		}
	}
	for _, child := range cmd.Commands() {
		acceptAppIDForAppFlags(child)
	}
}

// singleAppValue refuses a second, different app once --app or --app-id has
// named one. Resetting to the default stays allowed for callers that clear
// parsed flags.
type singleAppValue struct {
	pflag.Value
	flag *pflag.Flag
}

func (v singleAppValue) Set(value string) error {
	current := v.Value.String()
	if v.flag.Changed && value != current && value != v.flag.DefValue {
		return fmt.Errorf("--app and --app-id must name the same app; got %q and %q", current, value)
	}
	return v.Value.Set(value)
}

// recordToolCallAPIError writes the API error a command failed with to the file
// `revyl tools call` named, so the tool can return the API's own refusal.
func recordToolCallAPIError(err error) {
	path := os.Getenv(toolCallAPIErrorPathEnvVarName)
	var apiErr *api.APIError
	if path == "" || !errors.As(err, &apiErr) {
		return
	}
	record, _ := json.Marshal(map[string]any{"status_code": apiErr.StatusCode, "message": strings.ReplaceAll(apiErr.Error(), "\n", " ")})
	_ = os.WriteFile(path, record, 0o600)
}

// commandExitError ends the CLI with code instead of 1, for an outcome a command
// reports through its exit code.
type commandExitError struct {
	err  error
	code int
}

func (e *commandExitError) Error() string { return e.err.Error() }
func (e *commandExitError) Unwrap() error { return e.err }

// isErrorPrintedHere means the command got as far as running, so
// executeWithNotices prints its error instead of cobra, unless the command
// already did.
var isErrorPrintedHere bool

func executeWithNotices(root *cobra.Command) error {
	origOut := root.OutOrStdout()
	origErr := root.ErrOrStderr()
	root.SetErr(ui.NewCleanWriter(origErr))
	defer func() {
		_ = ui.FlushWriter(root.OutOrStdout())
		_ = ui.FlushWriter(root.ErrOrStderr())
		root.SetOut(origOut)
		root.SetErr(origErr)
	}()

	isRootSilent := root.SilenceErrors
	cmd, err := root.ExecuteC()
	if isErrorPrintedHere {
		root.SilenceErrors, isErrorPrintedHere = isRootSilent, false
		if err != nil && !cmd.SilenceErrors && !ui.HasJustPrintedError(err.Error()) {
			root.PrintErrln("Error:", err.Error())
		}
	}
	writeBillingErrorJSON(origOut, cmd, err)
	writeTargetNotFoundJSON(origOut, cmd, err)
	printBillingRefusalGuidance(root.ErrOrStderr(), cmd, err)
	writeNotSignedInGuidance(origOut, root.ErrOrStderr(), cmd, err)
	printVersionWarning(cmd)
	printUncommittedConfigMigrationReminder(cmd)
	printAgentFrictionHint(root.ErrOrStderr(), cmd)
	printAgentFeedbackHint(root.ErrOrStderr(), cmd, err)
	printAgentSkillPointerAfter(root.ErrOrStderr(), cmd, err)
	return err
}

func rawCommandStdout(cmd *cobra.Command) io.Writer {
	return ui.NewJSONSafeWriter(cmd.OutOrStdout())
}

func configureHumanOutputCleaning(cmd *cobra.Command, jsonFlag bool) {
	if cmd == nil {
		return
	}
	root := cmd.Root()
	root.SetErr(ui.NewCleanWriter(root.ErrOrStderr()))
	if jsonFlag || !shouldCleanCommandStdout(cmd) {
		root.SetOut(ui.UnwrapWriter(root.OutOrStdout()))
		return
	}
	root.SetOut(ui.NewConditionalCleanWriter(root.OutOrStdout(), func() bool {
		if v, err := cmd.Flags().GetBool("json"); err == nil && v {
			return true
		}
		v, _ := root.PersistentFlags().GetBool("json")
		return v
	}))
}

func shouldCleanCommandStdout(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	for c := cmd; c != nil; c = c.Parent() {
		switch c.Name() {
		case "tools", "completion":
			return false
		}
	}
	return true
}

func init() {
	cobra.EnableCommandSorting = false

	// Prefer linker-injected version metadata, but fall back to local VERSION
	// file hints for source/dev builds.
	version = resolveCLIVersion(version)

	// Enable --version / -v on the root command (cobra built-in).
	// Set here rather than in the struct literal so the ldflags-injected
	// value of `version` is guaranteed to be resolved.
	rootCmd.Version = version
	rootCmd.SetVersionTemplate("revyl version {{.Version}}\n")

	// Global flags
	rootCmd.PersistentFlags().Bool("debug", false, "Enable debug logging")
	rootCmd.PersistentFlags().Bool("dev", false, "Use local development servers (reads PORT from .env files)")
	rootCmd.PersistentFlags().Bool("json", false, "Output results as JSON (where supported)")
	rootCmd.PersistentFlags().BoolP("quiet", "q", false, "Suppress non-essential output")
	rootCmd.PersistentFlags().StringP("chdir", "C", "", "Run as if started in this directory (the project dir containing .revyl/)")
	rootCmd.PersistentFlags().String("org", "", "Act in this organization, by name or ID, for this command only; 'revyl org list' shows yours")
	rootCmd.PersistentFlags().String("intent", "", "What you are trying to do with this command, in plain words; recommended for agents (max 500 chars). Recorded with the command's usage analytics")

	_ = rootCmd.PersistentFlags().MarkHidden("dev")

	// Add subcommands
	rootCmd.AddCommand(versionCmd)
	rootCmd.AddCommand(authCmd)
	rootCmd.AddCommand(newOrgCommand())
	rootCmd.AddCommand(billingCmd)
	rootCmd.AddCommand(newFeatureFlagCommand())
	rootCmd.AddCommand(initCmd)
	rootCmd.AddCommand(appCmd)
	rootCmd.AddCommand(exploreCmd)
	rootCmd.AddCommand(atlasCmd)
	rootCmd.AddCommand(newArtifactCommand())
	atlasCmd.AddCommand(newAtlasReportsCommand(), newAtlasCompareCommand(), newAtlasDiffCommand())
	rootCmd.AddCommand(buildCmd)
	buildCmd.AddCommand(newBuildRunsCommand())
	rootCmd.AddCommand(cacheCmd)
	rootCmd.AddCommand(testCmd)
	testCmd.AddCommand(newTestsQueryCommand())
	testCmd.AddCommand(newTestInspectCommand())
	rootCmd.AddCommand(workflowCmd)
	rootCmd.AddCommand(sessionCmd)
	rootCmd.AddCommand(newReportCommand())
	rootCmd.AddCommand(proofCmd)
	rootCmd.AddCommand(newAgentCommand())
	rootCmd.AddCommand(newAutomationCommand())
	rootCmd.AddCommand(newSlackCommand())
	rootCmd.AddCommand(configCmd)
	rootCmd.AddCommand(githubCmd)
	rootCmd.AddCommand(gitlabCmd)
	rootCmd.AddCommand(globalCmd)
	rootCmd.AddCommand(syncCmd)
	rootCmd.AddCommand(moduleCmd)
	rootCmd.AddCommand(scriptCmd)
	rootCmd.AddCommand(tagCmd)
	rootCmd.AddCommand(fileCmd)
	rootCmd.AddCommand(newShiptokCommand())
	rootCmd.AddCommand(docsCmd)
	rootCmd.AddCommand(mcpCmd)
	rootCmd.AddCommand(schemaCmd)
	rootCmd.AddCommand(newToolsCommand())
	rootCmd.AddCommand(doctorCmd)
	rootCmd.AddCommand(pingCmd)
	rootCmd.AddCommand(newFeedbackCommand())
	rootCmd.AddCommand(newSetupCommand())
	rootCmd.AddCommand(upgradeCmd)

	// Shell completion (built-in Cobra support for bash, zsh, fish, powershell)
	rootCmd.AddCommand(completionCmd)

	// Device interaction commands
	rootCmd.AddCommand(deviceCmd)
	rootCmd.AddCommand(newComputerCommand())
	rootCmd.AddCommand(devCmd)

	// Finished-run inspection (device state, trace hints, …)
	rootCmd.AddCommand(runCmd)

	// Agent skill management
	rootCmd.AddCommand(skillCmd)
}

func resolveCLIVersion(current string) string {
	return resolveCLIVersionFromCandidates(current, versionFileCandidates())
}

func resolveCLIVersionFromCandidates(current string, candidates []string) string {
	normalized := strings.TrimSpace(current)
	if normalized != "" && normalized != "dev" {
		return normalized
	}

	for _, candidate := range candidates {
		b, err := os.ReadFile(candidate)
		if err != nil {
			continue
		}

		fileVersion := strings.TrimSpace(string(b))
		if fileVersion != "" {
			return fileVersion
		}
	}

	if normalized == "" {
		return "dev"
	}
	return normalized
}

func versionFileCandidates() []string {
	candidates := []string{
		"VERSION",
		filepath.Join("..", "..", "VERSION"),
		filepath.Join("revyl-cli", "VERSION"),
	}

	if len(os.Args) > 0 && strings.TrimSpace(os.Args[0]) != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(os.Args[0]), "VERSION"))
	}

	if execPath, err := os.Executable(); err == nil && strings.TrimSpace(execPath) != "" {
		execDir := filepath.Dir(execPath)
		candidates = append(candidates,
			filepath.Join(execDir, "VERSION"),
			filepath.Join(execDir, "..", "VERSION"),
		)
	}

	seen := make(map[string]struct{}, len(candidates))
	unique := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		cleaned := filepath.Clean(strings.TrimSpace(candidate))
		if cleaned == "" {
			continue
		}
		if _, ok := seen[cleaned]; ok {
			continue
		}
		seen[cleaned] = struct{}{}
		unique = append(unique, cleaned)
	}
	return unique
}

// completionCmd generates shell completion scripts.
var completionCmd = &cobra.Command{
	Use:   "completion [bash|zsh|fish|powershell]",
	Short: "Generate shell completion scripts",
	Long: `Generate shell completion scripts for bash, zsh, fish, or powershell.

EXAMPLES:
  # Bash (add to ~/.bashrc):
  source <(revyl completion bash)

  # Zsh (add to ~/.zshrc):
  source <(revyl completion zsh)

  # Fish:
  revyl completion fish | source

  # PowerShell:
  revyl completion powershell | Out-String | Invoke-Expression`,
	ValidArgs:             []string{"bash", "zsh", "fish", "powershell"},
	Args:                  cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
	DisableFlagsInUseLine: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		switch args[0] {
		case "bash":
			return rootCmd.GenBashCompletion(os.Stdout)
		case "zsh":
			return rootCmd.GenZshCompletion(os.Stdout)
		case "fish":
			return rootCmd.GenFishCompletion(os.Stdout, true)
		case "powershell":
			return rootCmd.GenPowerShellCompletionWithDesc(os.Stdout)
		default:
			return nil
		}
	},
}

// versionCmd shows version information.
var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Show version information",
	RunE: func(cmd *cobra.Command, args []string) error {
		jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json")
		devMode, _ := cmd.Flags().GetBool("dev")
		signedIn := isSignedIn()
		if jsonOutput {
			output := versionOutput{Version: version, Commit: commit, Date: date}
			if !signedIn {
				guidance := notSignedInGuidance(cmd.Context(), devMode, false)
				output.NotSignedIn = &guidance
			}
			return writeIndentedJSON(cmd.OutOrStdout(), output)
		}

		ui.PrintBanner(version)
		fmt.Fprintf(cmd.OutOrStdout(), "revyl version %s\n", version)
		ui.PrintInfo("Commit: %s", commit)
		ui.PrintInfo("Built: %s", date)
		if !signedIn {
			fmt.Fprintf(cmd.ErrOrStderr(), "\n%s\n", notSignedInGuidance(cmd.Context(), devMode, false).Text())
		}
		return nil
	},
}

// versionOutput is the stable --json contract of revyl version. While the CLI
// is not signed in it also carries the guidance an agent needs to sign in.
type versionOutput struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
	*agentstart.NotSignedIn
}

// docsCmd opens the documentation in the browser.
var docsCmd = &cobra.Command{
	Use:   "docs",
	Short: "Open Revyl documentation in browser",
	Run: func(cmd *cobra.Command, args []string) {
		docsURL := ui.DocsURL
		ui.PrintInfo("Opening documentation: %s", docsURL)
		if err := ui.OpenBrowser(docsURL); err != nil {
			ui.PrintError("Failed to open browser: %v", err)
		}
	},
}

func main() {
	auth.ReadInheritedAPIKey()
	if err := concealAPIKeyBeforeRepositoryCode(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "Error: "+ui.CleanTerminalText(err.Error()))
		os.Exit(1)
	}
	if analytics.IsTelemetryHelper() {
		analytics.RunTelemetryHelper(os.Stdin)
		return
	}
	// CLI telemetry is best-effort: route OTel export failures (e.g. the
	// trace-handoff POST timing out) to debug output instead of letting the
	// default handler write raw stdlib-log lines into command output.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		ui.PrintDebug("telemetry export failed: %v", err)
	}))
	Execute()
}
