// Package main provides the init command as a guided onboarding wizard.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/agentinfo"
	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/build"
	"github.com/revyl/cli/internal/buildselection"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/hotreload"
	_ "github.com/revyl/cli/internal/hotreload/providers" // Register providers
	"github.com/revyl/cli/internal/orgchoice"
	syncpkg "github.com/revyl/cli/internal/sync"
	"github.com/revyl/cli/internal/ui"
	"github.com/revyl/cli/internal/util"
)

// initCmd initializes a Revyl project in the current directory via a guided wizard.
var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Initialize Revyl project configuration",
	Long: `Initialize a Revyl project in the current directory.

Detects your build system, writes .revyl/config.yaml, then optionally
walks you through authentication, app creation, agent skills, and first build.
You can exit at any point — the config is saved after each step.

Web projects require manual configuration; no framework or preview host is guessed.
Run revyl setup detect to find Web apps. See https://docs.revyl.com/remote-builds/configuration#web-recipes.

Use -y to skip all prompts and just create the config file.`,
	Example: `  revyl init                    # Detect, create config, continue setup
  revyl init -y                 # Non-interactive: detect + create config only
  revyl init --project ID       # Link to existing Revyl project
  revyl init --detect           # Re-run build system detection
  revyl init --force            # Overwrite existing configuration`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return withConfigDiagnostic(actionableLocalConfigMessage(runInit(cmd, args)))
	},
}

var (
	initProjectID            string
	initDetect               bool
	initForce                bool
	initNonInteractive       bool
	initXcodeSchemeOverrides []string
	initAuthenticationWizard = wizardAuth
	initOrganization         *organizationLogin
	initHasLocalCredentials  = hasLocalRevylCredentials
	continueInitWithGithub   = runGithubSetupAfterInit
	selectInitAgentTool      = ui.Select
)

// hasLocalRevylCredentials reports whether stored credentials or REVYL_API_KEY
// are available, without contacting Revyl.
func hasLocalRevylCredentials() bool {
	creds, err := auth.NewManager().GetCredentials()
	return err == nil && creds != nil && creds.HasValidAuth()
}

var initBuildBranch string

func init() {
	initCmd.Flags().StringVar(&initBuildBranch, "branch", "", "Revyl destination branch for initial builds (default: Git branch when enabled in app settings, else app default)")
	initCmd.Flags().StringVar(&initProjectID, "project", "", "Link to existing Revyl project ID")
	initCmd.Flags().BoolVar(&initDetect, "detect", false, "Re-run build system detection")
	initCmd.Flags().BoolVar(&initForce, "force", false, "Overwrite existing configuration")
	initCmd.Flags().BoolVarP(&initNonInteractive, "non-interactive", "y", false, "Skip wizard prompts, just create config")
	initCmd.Flags().StringSliceVar(&initXcodeSchemeOverrides, "xcode-scheme", nil, "Override Xcode scheme by build platform key (format: key=Scheme, repeatable)")
	analytics.MarkFlagValue(initCmd, "detect")
	analytics.MarkFlagValue(initCmd, "force")
	analytics.MarkFlagValue(initCmd, "non-interactive")
}

// ---------------------------------------------------------------------------
// Main entry point
// ---------------------------------------------------------------------------

// runInit executes the init wizard.
// initStdinIsTTY reports whether stdin is interactive. Overridable in tests
// that simulate menu input through a piped stdin.
var initStdinIsTTY = ui.IsInputTTY

type initConfigWriteState struct {
	expectedBytes     []byte
	backupBeforeWrite bool
	preserve          *config.AuthoredConfig
	writeErr          error
}

// initConfigDraft is the wizard's canonical-authoring draft. Detection keeps
// its transient build and hot-reload hints here, but ordinary runtime config
// DTOs and legacy translation never participate in init persistence.
type initConfigDraft struct {
	Project      initProjectDraft
	Build        initBuildDraft
	uploadBranch initUploadBranchSelection
	// HotReload is transient wizard state used to preserve the established
	// onboarding UX. Its effective commands are materialized into Build before
	// the authored canonical document is persisted.
	HotReload          initHotReloadDraft
	IdleTimeoutSeconds int
}

type initUploadBranchSelection struct {
	name        string
	contextName string
}

func detectInitUploadBranch(ctx context.Context, cwd, explicitBranch string) (initUploadBranchSelection, error) {
	if explicitBranch != "" {
		return initUploadBranchSelection{name: explicitBranch}, nil
	}
	gitBranch, err := buildselection.DetectGitBranch(ctx, buildselection.GitBranchOptions{WorkDir: cwd})
	if err != nil {
		return initUploadBranchSelection{}, err
	}
	return initUploadBranchSelection{contextName: gitBranch.Name}, nil
}

type initProjectDraft struct {
	ID    string
	Name  string
	OrgID string
}

// initBuildDraft is canonical authoring state indexed by the wizard's
// user-facing stream keys. Profile and platform identify where each recipe is
// written in AuthoredBuild.Profiles; the remaining fields mirror canonical
// AuthoredBuild and AuthoredBuildRecipe fields.
type initBuildDraft struct {
	Framework      string
	DetectedSystem build.BuildSystem
	DefaultCommand string
	DefaultOutput  string
	Env            map[string]string
	Secrets        []string
	Caches         []config.BuildCache
	Recipes        map[string]initBuildRecipeDraft
}

type initBuildRecipeDraft struct {
	Profile                       string
	Platform                      string
	AppID                         string
	SetupCommands                 []string
	BuildCommands                 []string
	IncompleteDetectorPlaceholder bool
	OutputPath                    string
	Image                         string
	TimeoutSeconds                int
	Env                           map[string]string
	Secrets                       []string
	Caches                        []config.BuildCache
	// Scheme is transient prompt state already reflected in BuildCommands.
	Scheme string
}

func (r initBuildRecipeDraft) primaryBuildCommand() string {
	for _, command := range r.BuildCommands {
		if trimmed := strings.TrimSpace(command); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (r *initBuildRecipeDraft) setPrimaryBuildCommand(command string) {
	if r == nil {
		return
	}
	trimmed := strings.TrimSpace(command)
	if r.primaryBuildCommand() != trimmed {
		r.IncompleteDetectorPlaceholder = false
	}
	if len(r.BuildCommands) == 0 {
		if trimmed != "" {
			r.BuildCommands = []string{trimmed}
		}
		return
	}
	r.BuildCommands[0] = trimmed
}

func isRunnableInitBuildRecipe(recipe initBuildRecipeDraft) bool {
	return recipe.primaryBuildCommand() != "" && strings.TrimSpace(recipe.OutputPath) != ""
}

func hasRunnableInitBuild(buildDraft initBuildDraft) bool {
	for _, recipe := range buildDraft.Recipes {
		if isRunnableInitBuildRecipe(recipe) {
			return true
		}
	}
	return false
}

func buildableInitRecipeKeys(buildDraft initBuildDraft) []string {
	keys := make([]string, 0, len(buildDraft.Recipes))
	for key, recipe := range buildDraft.Recipes {
		if isRunnableInitBuildRecipe(recipe) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func inferInitHotReloadRecipeKeys(buildDraft initBuildDraft) map[string]string {
	result := make(map[string]string)
	for _, platform := range []string{"ios", "android"} {
		if key := pickBestInitRecipeKey(buildDraft, platform); key != "" {
			result[platform] = key
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

func pickBestInitRecipeKey(buildDraft initBuildDraft, runtimePlatform string) string {
	type candidate struct {
		key  string
		rank int
	}
	candidates := make([]candidate, 0)
	for key, recipe := range buildDraft.Recipes {
		platform := strings.ToLower(strings.TrimSpace(recipe.Platform))
		if platform == "" {
			platform = initRuntimePlatform(key)
		}
		if !isRunnableInitBuildRecipe(recipe) || platform != runtimePlatform {
			continue
		}
		lower := strings.ToLower(key)
		rank := 3
		switch {
		case strings.Contains(lower, "dev") || strings.Contains(lower, "development"):
			rank = 0
		case lower == runtimePlatform:
			rank = 1
		case strings.HasPrefix(lower, runtimePlatform+"-"):
			rank = 2
		}
		candidates = append(candidates, candidate{key: key, rank: rank})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].rank != candidates[j].rank {
			return candidates[i].rank < candidates[j].rank
		}
		return candidates[i].key < candidates[j].key
	})
	if len(candidates) == 0 {
		return ""
	}
	return candidates[0].key
}

type initHotReloadDraft struct {
	Default   string
	Transport string
	Providers map[string]*initProviderDraft
}

func (d initHotReloadDraft) isConfigured() bool { return len(d.Providers) > 0 }

func (d initHotReloadDraft) provider(name string) *initProviderDraft {
	return d.Providers[name]
}

type initProviderDraft struct {
	Port          int
	AppScheme     string
	PlatformKeys  map[string]string
	UseExpPrefix  bool
	BundleID      string
	InjectionPath string
	ProjectPath   string
	PackageName   string
}

func (d *initProviderDraft) portOrDefault() int {
	if d != nil && d.Port > 0 {
		return d.Port
	}
	return 8081
}

var activeInitConfigWriteState *initConfigWriteState

func runInit(cmd *cobra.Command, args []string) error {
	ui.PrintBanner(version)

	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current directory: %w", err)
	}
	if strings.TrimSpace(initProjectID) != "" {
		parsedProjectID, parseErr := uuid.Parse(strings.TrimSpace(initProjectID))
		if parseErr != nil {
			return fmt.Errorf("--project must be a UUID")
		}
		initProjectID = parsedProjectID.String()
	}
	cwd, worktreeRoot, err := config.ResolveGitWorktreeRoot(cwd, "")
	if err != nil {
		return fmt.Errorf("revyl init requires an active Git worktree before it can write project files: %w", err)
	}

	overrideOpts, err := newInitOverrideOptions(initXcodeSchemeOverrides, "", !initNonInteractive)
	if err != nil {
		return err
	}
	revylDir := filepath.Join(cwd, ".revyl")
	configPath := filepath.Join(revylDir, "config.yaml")
	configExists := false
	if _, err := os.Stat(configPath); err == nil {
		configExists = true
	}

	var existingCanonical *config.AuthoredConfig
	var existingBytes []byte
	if configExists {
		existingBytes, err = config.ReadConfigFile(configPath)
		if err != nil {
			return &os.PathError{Op: "read", Path: configPath, Err: err}
		}
		config.RecordConfigFileRead(worktreeRoot, configPath, existingBytes)
		existingCanonical, err = config.ParseAuthoredConfig(existingBytes)
		if err != nil {
			var configErr *config.ConfigError
			if errors.As(err, &configErr) && configErr.Code == "legacy_config_requires_migration" {
				return fmt.Errorf("existing %q uses the legacy format; run revyl config migrate before revyl init", configPath)
			}
			return &os.PathError{Op: "validate", Path: configPath, Err: err}
		}
		if !initForce && !initDetect {
			ui.PrintWarning("Project already initialized")
			ui.PrintInfo("Use --force to overwrite or --detect to re-run detection")
			return nil
		}
	}

	projectIDGenerated := false
	if strings.TrimSpace(initProjectID) == "" && existingCanonical != nil {
		initProjectID = existingCanonical.Project.ID
	} else if strings.TrimSpace(initProjectID) == "" {
		initProjectID = uuid.NewString()
		projectIDGenerated = true
	}

	writeState := &initConfigWriteState{
		expectedBytes:     existingBytes,
		backupBeforeWrite: configExists,
	}
	if initDetect && existingCanonical != nil {
		writeState.preserve = existingCanonical
	}
	activeInitConfigWriteState = writeState
	defer func() { activeInitConfigWriteState = nil }()

	// Never open interactive menus when stdin is not a TTY (agents, CI):
	// fall back to non-interactive config creation instead of hanging on a
	// selection prompt.
	if !initNonInteractive && !initStdinIsTTY() {
		ui.PrintDim("Non-interactive shell detected; running init without prompts.")
		initNonInteractive = true
	}

	// Monorepo guard: don't scaffold a duplicate project at a repo root when
	// the app project already lives in a subdirectory.
	if !configExists && !initForce {
		nested, findErr := config.FindNestedProjectRoots(cwd)
		if findErr != nil {
			return fmt.Errorf("find nested Revyl projects: %w", findErr)
		}
		if len(nested) > 0 {
			ui.PrintError("Revyl projects already exist below this directory:")
			for _, projectRoot := range nested {
				ui.PrintInfo("  revyl -C %s config path", quoteCLIRecoveryArgument(projectRoot))
			}
			ui.PrintDim("Use --force to initialize a separate project here anyway.")
			return fmt.Errorf("nested Revyl project found in %s; not initializing at %s", nested[0], cwd)
		}
	}

	devMode, _ := cmd.Flags().GetBool("dev")

	ui.PrintSectionHeader("Project Setup")

	cfg, err := wizardProjectSetup(cwd, revylDir, configPath, overrideOpts)
	if err != nil {
		return err
	}

	// In non-interactive mode we stop after creating the config.
	if initNonInteractive {
		ui.PrintDim("You can edit settings anytime in .revyl/config.yaml")
		printCreatedFiles(cmd, cfg.Project.ID, projectIDGenerated)
		printHotReloadInfo(cwd, cfg)
		printInitNextSteps(cfg, !initHasLocalCredentials())
		return nil
	}

	// Progressive menu: continue, edit, or exit.
	continueToAuth := false
	agentSkillTool := ""
	agentSkillsInstalled := false
	for {
		options := []string{
			"Continue to authentication and setup",
			"Edit build settings",
			"Skip build setup for now",
			"Install AI agent skills",
			"Finish setup",
		}
		selection, selErr := ui.PromptSelect("What would you like to do?", options)
		if selErr != nil {
			break
		}

		switch selection {
		case 0:
			continueToAuth = true
		case 1:
			ui.Println()
			promptBuildSetupReview(cfg)
			promptForXcodeSchemeEdits(cfg)
			if writeErr := writeInitProjectConfig(configPath, cfg); writeErr != nil {
				return writeErr
			} else {
				ui.PrintSuccess("Saved to .revyl/config.yaml")
			}
			ui.Println()
			continue
		case 2:
			ui.Println()
			placeholderKeys, changed := skipBuildSetupForNow(cfg)
			if writeErr := writeInitProjectConfig(configPath, cfg); writeErr != nil {
				return writeErr
			} else if changed {
				ui.PrintSuccess("Skipped build setup for now")
			} else {
				ui.PrintSuccess("Build setup is already skipped for now")
			}
			if len(placeholderKeys) > 0 {
				ui.PrintDim("Kept placeholder platforms: %s", strings.Join(placeholderKeys, ", "))
			}
			ui.PrintDim("Revyl will skip build-specific onboarding until build command and artifact path are configured.")
			ui.PrintDim("You can finish this later in .revyl/config.yaml or by re-running revyl init --detect.")
			ui.Println()
			continue
		case 3:
			ui.Println()
			agentSkillTool, agentSkillsInstalled = wizardAgentSkillsSetup()
			ui.Println()
			continue
		}
		break
	}

	if !continueToAuth {
		printInitSummary(cfg)
		printCreatedFiles(cmd, cfg.Project.ID, projectIDGenerated)
		printHotReloadInfo(cwd, cfg)
		printInitNextSteps(cfg, !initHasLocalCredentials())
		return nil
	}

	// ── Authentication ───────────────────────────────────────────────────
	ui.PrintSectionHeader("Authentication")

	organizationReference, err := loginOrganizationReference(cmd)
	if err != nil {
		return err
	}
	initOrganization = nil
	if organizationReference != "" {
		initOrganization, err = newOrganizationLogin(auth.NewManager(), organizationReference)
		if err != nil {
			return err
		}
	}

	ctx := cmd.Context()
	client, userInfo, authOK := initAuthenticationWizard(ctx, devMode, cfg.Project.OrgID)

	if !authOK {
		ui.Println()
		ui.PrintWarning("Skipping remaining steps (require authentication)")
		ui.Println()
		printCreatedFiles(cmd, cfg.Project.ID, projectIDGenerated)
		printHotReloadInfo(cwd, cfg)
		printInitNextSteps(cfg, true)
		return nil
	}

	// A new sign-in forgets the chosen organization, so confirm the approval was
	// for it before anything is written; saved credentials still name it.
	if _, isStillChosen := orgchoice.Chosen(); initOrganization != nil && !isStillChosen {
		approved, err := initOrganization.finish(cmd, auth.NewManager())
		if err != nil {
			return err
		}
		orgchoice.Choose(*approved)
		if userInfo != nil {
			userInfo.OrgID, userInfo.OrgName = approved.ID, approved.Name
		}
	}

	// Bind the project to the authenticated organization when available.
	// When the org changes, clear stale app_ids that belong to the previous
	// org so wizardCreateApps re-creates them under the correct org.
	if userInfo != nil {
		orgID := strings.TrimSpace(userInfo.OrgID)
		if orgID != "" && cfg.Project.OrgID != orgID {
			previousOrgID := cfg.Project.OrgID
			cfg.Project.OrgID = orgID
			if previousOrgID != "" {
				cleared := 0
				for key, plat := range cfg.Build.Recipes {
					if plat.AppID != "" {
						plat.AppID = ""
						cfg.Build.Recipes[key] = plat
						cleared++
					}
				}
				if cleared > 0 {
					ui.PrintInfo("Org changed (%s → %s) — cleared %d stale app link(s)", previousOrgID, orgID, cleared)
				}
			}
			if err := writeInitProjectConfig(configPath, cfg); err != nil {
				return err
			}
		}
	}

	// ── Create Apps ──────────────────────────────────────────────────────
	ui.PrintSectionHeader("Create Apps")

	wizardCreateApps(ctx, client, cfg, configPath)
	if err := currentInitConfigWriteError(); err != nil {
		return err
	}

	// ── Dev Loop ─────────────────────────────────────────────────────────
	ui.PrintSectionHeader("Dev Loop")
	devLoopReady, devLoopDetail := describeDevLoop(cwd, cfg)
	ui.PrintDim("Dev-loop provider and profile selection are resolved when revyl dev starts; no active provider is stored in config.")

	// ── AI Agent Skills ──────────────────────────────────────────────────
	ui.PrintSectionHeader("AI Agent Skills")
	if agentSkillTool == "" {
		agentSkillTool, agentSkillsInstalled = wizardAgentSkillsSetup()
	} else if agentSkillsInstalled {
		ui.PrintDim("Agent skills already installed for %s", agentSkillTool)
	} else {
		ui.PrintDim("Agent skill setup already skipped")
	}

	// Determine if any apps were linked.
	appsLinked := false
	for _, plat := range cfg.Build.Recipes {
		if plat.AppID != "" {
			appsLinked = true
			break
		}
	}

	// ── First Build ──────────────────────────────────────────────────────
	ui.PrintSectionHeader("First Build")
	cfg.uploadBranch, err = detectInitUploadBranch(ctx, cwd, initBuildBranch)
	if err != nil {
		return fmt.Errorf("resolve initial build branch: %w", err)
	}
	buildOutcome := &firstBuildOutcome{}
	wizardFirstBuild(ctx, client, cfg, configPath, buildOutcome)
	if err := currentInitConfigWriteError(); err != nil {
		return err
	}

	// ── What's Next ──────────────────────────────────────────────────────
	ui.PrintSectionHeader("What's Next")

	var testID, testName string
	launchDevice := false
	configureGithub := false

	if cfg.Project.Name != "" {
		ui.PrintDim("Project: %s", cfg.Project.Name)
	}

	// Gate live dev on session-level build success, not just config readiness.
	// A build command+output in config is necessary but not sufficient: the
	// build must have actually succeeded during this init session for a live
	// dev session to be useful.
	canStartLiveDev := hasRunnableInitBuild(cfg.Build) && (!buildOutcome.WasAttempted() || buildOutcome.HasSucceeded())
	hasFailedBuilds := buildOutcome.HasFailed()

	for {
		skipDescription := "Finish setup; run revyl dev or revyl test create later"
		if !canStartLiveDev {
			skipDescription = "Finish setup; configure build settings or create a test later"
		}

		whatsNextOptions := []ui.SelectOption{
			{
				Label:       "Create a test",
				Value:       "test",
				Description: "Write a test in natural language that Revyl runs automatically",
			},
			{
				Label:       "Configure GitHub pull request automation",
				Value:       "github",
				Description: "Connect GitHub and configure pull request automation for this project",
			},
			{
				Label:       "Skip for now",
				Value:       "skip",
				Description: skipDescription,
			},
		}
		if canStartLiveDev {
			whatsNextOptions = append([]ui.SelectOption{{
				Label:       "Start a live dev session",
				Value:       "dev",
				Description: "Opens a cloud device with your app installed and streams it to your browser",
			}}, whatsNextOptions...)
		}
		if hasFailedBuilds {
			whatsNextOptions = append([]ui.SelectOption{{
				Label:       "Retry failed builds",
				Value:       "retry",
				Description: fmt.Sprintf("Re-run the build for: %s", strings.Join(buildOutcome.Failed, ", ")),
			}}, whatsNextOptions...)
		}

		_, selection, err := ui.Select("What would you like to do?", whatsNextOptions, 0)
		if err != nil {
			break
		}
		switch selection {
		case "retry":
			wizardFirstBuild(ctx, client, cfg, configPath, buildOutcome)
			if err := currentInitConfigWriteError(); err != nil {
				return err
			}
			canStartLiveDev = hasRunnableInitBuild(cfg.Build) && (!buildOutcome.WasAttempted() || buildOutcome.HasSucceeded())
			hasFailedBuilds = buildOutcome.HasFailed()
			continue
		case "dev":
			launchDevice = true
		case "test":
			testID, testName = wizardCreateTest(ctx, client, cfg, configPath, devMode, userInfo)
		case "github":
			configureGithub = true
		default:
			ui.PrintDim("You can always run these later:")
			if canStartLiveDev {
				ui.PrintDim("  revyl dev              — start a live device")
			}
			ui.PrintDim("  revyl test create      — create a test")
		}
		break
	}

	// ── Summary ──────────────────────────────────────────────────────────
	if err := writeInitProjectConfig(configPath, cfg); err != nil {
		return err
	}
	if configureGithub {
		ui.Println()
		ui.PrintSectionHeader("GitHub Pull Request Automation")
		recordGithubSetupOutcome(cmd, "failed")
		if handoffErr := continueInitWithGithub(cmd, client); handoffErr != nil {
			return analytics.CompletedWithExitCode(
				handoffErr,
				analytics.CommandCompletion{Domain: "github_setup", ExitCode: 1},
			)
		}
	}

	ui.Println()

	// Build summary of what was accomplished.
	summaryItems := []ui.WizardSummaryItem{
		{Title: "Project Setup", OK: true, Detail: ".revyl/config.yaml"},
		{Title: "Authentication", OK: authOK},
		{Title: "Create Apps", OK: appsLinked},
		{Title: "Dev Loop", OK: devLoopReady, Detail: devLoopDetail},
		{Title: "Agent Skills", OK: agentSkillsInstalled, Detail: agentSkillTool},
		{Title: "Create Test", OK: testID != "", Detail: testName},
	}
	if userInfo != nil {
		summaryItems[1].Detail = userInfo.Email
	}
	ui.PrintWizardSummary(summaryItems)
	ui.Println()
	printInitProjectState(cmd, cfg.Project.ID, projectIDGenerated && !configureGithub)
	ui.Println()

	printHotReloadInfo(cwd, cfg)
	printDynamicNextSteps(cfg, authOK, testID)

	// Launch live device session if selected (after summary so user sees it)
	if launchDevice {
		ui.Println()
		ui.PrintInfo("Starting live device session...")
		ui.Println()
		wizardLaunchDevice(ctx, cfg, devMode)
	}

	return nil
}

func runGithubSetupAfterInit(cmd *cobra.Command, client *api.Client) error {
	local, err := resolveLocalProjectConfiguration()
	if err != nil {
		return err
	}
	resolved, err := resolveConnectedProjectConfiguration(local)
	if err != nil {
		return err
	}
	return runGithubSetupForProject(cmd, client, local, resolved)
}

func writeInitProjectConfig(configPath string, draft *initConfigDraft) (err error) {
	state := activeInitConfigWriteState
	if state != nil {
		if state.writeErr != nil {
			return state.writeErr
		}
		defer func() {
			if err != nil && state.writeErr == nil {
				state.writeErr = err
			}
		}()
	}
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "write", Path: configPath, Err: err}
		}
	}()
	if draft == nil {
		return fmt.Errorf("init config is nil")
	}
	if strings.TrimSpace(draft.Project.ID) == "" {
		draft.Project.ID = uuid.NewString()
	}

	authored, err := draft.canonicalAuthoredConfig()
	if err != nil {
		return err
	}
	if state != nil && state.preserve != nil {
		if err := mergeExistingCanonicalInitConfig(authored, state.preserve, draft); err != nil {
			return err
		}
	}
	canonicalBytes, err := config.MarshalCanonicalConfig(*authored)
	if err != nil {
		return err
	}

	if state == nil {
		if _, statErr := os.Lstat(configPath); errors.Is(statErr, os.ErrNotExist) {
			return config.CreateConfigIfAbsent(configPath, canonicalBytes, 0o644)
		}
		currentBytes, readErr := config.ReadConfigFile(configPath)
		if readErr != nil {
			return readErr
		}
		return config.ReplaceConfigAtomically(configPath, canonicalBytes, currentBytes)
	}

	if state.expectedBytes == nil {
		if err := config.CreateConfigIfAbsent(configPath, canonicalBytes, 0o644); err != nil {
			return err
		}
	} else if state.backupBeforeWrite {
		backupPath, replaceErr := config.BackupAndReplaceConfig(configPath, canonicalBytes, state.expectedBytes)
		if replaceErr != nil {
			if backupPath != "" {
				return fmt.Errorf("replace project configuration after creating backup at %s: %w", backupPath, replaceErr)
			}
			return replaceErr
		}
		state.backupBeforeWrite = false
	} else if err := config.ReplaceConfigAtomically(configPath, canonicalBytes, state.expectedBytes); err != nil {
		return err
	}
	state.expectedBytes = append(state.expectedBytes[:0], canonicalBytes...)
	return nil
}

func (draft *initConfigDraft) canonicalAuthoredConfig() (*config.AuthoredConfig, error) {
	if draft == nil {
		return nil, fmt.Errorf("init config is nil")
	}
	authored := &config.AuthoredConfig{Project: config.AuthoredProject{ID: strings.TrimSpace(draft.Project.ID)}}
	timeout := draft.IdleTimeoutSeconds
	if timeout <= 0 {
		timeout = config.DefaultTimeoutSeconds
	}
	authored.Session = &config.AuthoredSession{IdleTimeoutSeconds: &timeout}

	framework := draft.Build.Framework
	profiles := make(map[string]config.AuthoredBuildProfile)
	for platformKey, platformDraft := range draft.Build.Recipes {
		platform := platformDraft.Platform
		if platform == "" {
			platform = initRuntimePlatform(platformKey)
		}
		if platform == "" {
			continue
		}
		profileName := platformDraft.Profile
		if profileName == "" {
			profileName = initProfileName(platformKey, platform)
		}
		profile := profiles[profileName]
		commands := config.CommandStepItems(platformDraft.BuildCommands)
		recipe := &config.AuthoredBuildRecipe{
			BuildCommands: &commands,
			Env:           cloneInitStringMap(platformDraft.Env),
			Secrets:       append([]string(nil), platformDraft.Secrets...),
			Caches:        append([]config.BuildCache(nil), platformDraft.Caches...),
		}
		recipe.SetupCommands = config.CommandStepItems(platformDraft.SetupCommands)
		if output := strings.TrimSpace(platformDraft.OutputPath); output != "" {
			recipe.OutputPath = &output
		}
		if image := strings.TrimSpace(platformDraft.Image); image != "" {
			recipe.Image = &image
		}
		if appID := strings.TrimSpace(platformDraft.AppID); appID != "" {
			recipe.AppID = &appID
		}
		if platformDraft.TimeoutSeconds > 0 {
			timeoutSeconds := platformDraft.TimeoutSeconds
			recipe.TimeoutSeconds = &timeoutSeconds
		}
		switch platform {
		case "ios":
			if profile.IOS != nil {
				return nil, fmt.Errorf("detected build entries map more than once to profile %q iOS", profileName)
			}
			profile.IOS = recipe
		case "android":
			if profile.Android != nil {
				return nil, fmt.Errorf("detected build entries map more than once to profile %q Android", profileName)
			}
			profile.Android = recipe
		default:
			return nil, fmt.Errorf("init build recipe %q has unsupported platform %q", platformKey, platform)
		}
		profiles[profileName] = profile
	}
	if len(profiles) > 0 {
		// A project with both native platforms, such as Kotlin Multiplatform,
		// uses "ios"; each recipe still builds as its own platform.
		if framework == "" {
			framework = "android"
			for _, profile := range profiles {
				if profile.IOS != nil {
					framework = "ios"
				}
			}
		}
		authored.Build = &config.AuthoredBuild{
			Framework: framework,
			Env:       cloneInitStringMap(draft.Build.Env),
			Secrets:   append([]string(nil), draft.Build.Secrets...),
			Caches:    append([]config.BuildCache(nil), draft.Build.Caches...),
			Profiles:  profiles,
		}
	}
	if err := authored.ValidateContract(); err != nil {
		return nil, err
	}
	return authored, nil
}

func initCanonicalFramework(system build.BuildSystem) string {
	switch system {
	case build.SystemExpo:
		return "expo"
	case build.SystemReactNative:
		return "react_native"
	case build.SystemFlutter:
		return "flutter"
	case build.SystemXcode, build.SystemSwift:
		return "ios"
	case build.SystemGradle:
		return "android"
	default:
		return ""
	}
}

func initRuntimePlatform(platformKey string) string {
	lowered := strings.ToLower(platformKey)
	ios := strings.Contains(lowered, "ios")
	android := strings.Contains(lowered, "android")
	if ios == android {
		return ""
	}
	if ios {
		return "ios"
	}
	return "android"
}

func initProfileName(platformKey, platform string) string {
	parts := strings.FieldsFunc(platformKey, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	remaining := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" && !strings.EqualFold(part, platform) {
			remaining = append(remaining, part)
		}
	}
	if len(remaining) == 0 {
		return "development"
	}
	return strings.Join(remaining, "-")
}

func cloneInitStringMap(input map[string]string) map[string]string {
	if len(input) == 0 {
		return nil
	}
	output := make(map[string]string, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

func nonblankInitCommands(commands ...string) []string {
	result := make([]string, 0, len(commands))
	for _, command := range commands {
		if trimmed := strings.TrimSpace(command); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

// mergeExistingCanonicalInitConfig overlays fields authored by the current
// detection pass while retaining canonical state that init does not own. This
// keeps --detect from erasing build defaults, app bindings, custom profiles,
// session setup, review policy, or the run-tests-from-Git switch.
func mergeExistingCanonicalInitConfig(authored, existing *config.AuthoredConfig, draft *initConfigDraft) error {
	if authored == nil || existing == nil {
		return nil
	}
	if err := preserveManagedReviewProfile(authored, existing); err != nil {
		return err
	}

	authored.RunTestDefinitionsFromGit = existing.RunTestDefinitionsFromGit
	authored.Session = existing.Session
	authored.Build = mergeExistingCanonicalInitBuild(existing.Build, authored.Build, draft)
	authored.PRReview = existing.PRReview
	return authored.ValidateContract()
}

func mergeExistingCanonicalInitBuild(existing, detected *config.AuthoredBuild, draft *initConfigDraft) *config.AuthoredBuild {
	if existing == nil {
		return detected
	}
	if detected == nil {
		return existing
	}

	merged := *existing
	if detected.Framework != "" {
		merged.Framework = detected.Framework
	}
	if detected.Env != nil {
		merged.Env = detected.Env
	}
	if detected.Secrets != nil {
		merged.Secrets = detected.Secrets
	}
	if detected.Caches != nil {
		merged.Caches = detected.Caches
	}
	merged.Profiles = make(map[string]config.AuthoredBuildProfile, len(existing.Profiles)+len(detected.Profiles))
	for profileName, profile := range existing.Profiles {
		merged.Profiles[profileName] = profile
	}
	for profileName, detectedProfile := range detected.Profiles {
		profile := merged.Profiles[profileName]
		profile.IOS = mergeExistingCanonicalInitRecipe(profile.IOS, detectedProfile.IOS, shouldPreserveIncompleteDetectedBuildCommands(draft, profileName, "ios"))
		profile.Android = mergeExistingCanonicalInitRecipe(profile.Android, detectedProfile.Android, shouldPreserveIncompleteDetectedBuildCommands(draft, profileName, "android"))
		merged.Profiles[profileName] = profile
	}
	return &merged
}

func shouldPreserveIncompleteDetectedBuildCommands(draft *initConfigDraft, profileName, platform string) bool {
	if draft == nil {
		return false
	}
	for key, recipe := range draft.Build.Recipes {
		recipePlatform := recipe.Platform
		if recipePlatform == "" {
			recipePlatform = initRuntimePlatform(key)
		}
		recipeProfile := recipe.Profile
		if recipeProfile == "" {
			recipeProfile = initProfileName(key, recipePlatform)
		}
		if recipeProfile == profileName && recipePlatform == platform {
			return recipe.IncompleteDetectorPlaceholder
		}
	}
	return false
}

func mergeExistingCanonicalInitRecipe(existing, detected *config.AuthoredBuildRecipe, preserveExistingBuildCommands bool) *config.AuthoredBuildRecipe {
	if existing == nil {
		return detected
	}
	if detected == nil {
		return existing
	}

	merged := *existing
	if detected.AppID != nil {
		merged.AppID = detected.AppID
	}
	if detected.SetupCommands != nil {
		merged.SetupCommands = detected.SetupCommands
	}
	if detected.BuildCommands != nil && !(preserveExistingBuildCommands && existing.BuildCommands != nil) {
		merged.BuildCommands = detected.BuildCommands
	}
	if detected.OutputPath != nil {
		merged.OutputPath = detected.OutputPath
	}
	if detected.Image != nil {
		merged.Image = detected.Image
	}
	if detected.TimeoutSeconds != nil {
		merged.TimeoutSeconds = detected.TimeoutSeconds
	}
	if detected.Env != nil {
		merged.Env = detected.Env
	}
	if detected.Secrets != nil {
		merged.Secrets = detected.Secrets
	}
	if detected.Caches != nil {
		merged.Caches = detected.Caches
	}
	return &merged
}

// preserveManagedReviewProfile keeps --detect from invalidating an existing
// managed PR-review policy when build detection does not regenerate the
// policy's specifically named profile. The newly detected profiles remain the
// source of truth for normal local development.
func preserveManagedReviewProfile(authored, existing *config.AuthoredConfig) error {
	if authored == nil || existing == nil || existing.PRReview == nil || existing.PRReview.Build == nil || existing.PRReview.Build.Kind != "revyl" || existing.PRReview.Build.Profile == nil || existing.Build == nil {
		return nil
	}
	profileName := *existing.PRReview.Build.Profile
	profile, ok := existing.Build.Profiles[profileName]
	if !ok {
		return nil
	}
	if authored.Build == nil {
		authored.Build = &config.AuthoredBuild{
			Framework: existing.Build.Framework,
			Env:       existing.Build.Env,
			Secrets:   existing.Build.Secrets,
			Caches:    existing.Build.Caches,
			Profiles:  map[string]config.AuthoredBuildProfile{profileName: profile},
		}
		return nil
	}
	if _, regenerated := authored.Build.Profiles[profileName]; regenerated {
		return nil
	}
	if authored.Build.Framework != existing.Build.Framework {
		return fmt.Errorf("cannot preserve managed PR-review profile %q after build framework changed from %q to %q; update pr_review or use revyl init --force to replace the existing configuration", profileName, existing.Build.Framework, authored.Build.Framework)
	}
	if authored.Build.Profiles == nil {
		authored.Build.Profiles = make(map[string]config.AuthoredBuildProfile)
	}
	authored.Build.Profiles[profileName] = profile
	return nil
}

func currentInitConfigWriteError() error {
	if activeInitConfigWriteState == nil {
		return nil
	}
	return activeInitConfigWriteState.writeErr
}

// ---------------------------------------------------------------------------
// Step 1: Project Setup
// ---------------------------------------------------------------------------

// wizardProjectSetup detects the build system, creates .revyl/ directory, and
// writes the initial config.yaml.
func wizardProjectSetup(cwd, revylDir, configPath string, overrideOpts *initOverrideOptions) (*initConfigDraft, error) {
	ui.PrintInfo("Initializing Revyl project in %s", cwd)
	ui.Println()

	// Detect build system
	ui.StartSpinner("Detecting build system...")
	detected, err := build.Detect(cwd)
	ui.StopSpinner()

	if err != nil {
		ui.PrintWarning("Could not auto-detect build system: %v", err)
		detected = &build.DetectedBuild{
			System: build.SystemUnknown,
		}
	}

	if detected.System != build.SystemUnknown {
		if overrideOpts != nil {
			for platformKey, scheme := range overrideOpts.XcodeSchemeOverrides {
				if platform, ok := detected.Platforms[platformKey]; ok && platform.Command != "" {
					platform.Command = setBuildPlatformScheme(initBuildRecipeDraft{BuildCommands: []string{platform.Command}}, scheme).primaryBuildCommand()
					detected.Platforms[platformKey] = platform
				}
			}
		}
		ui.PrintSuccess("Detected: %s", detected.System.String())
		if len(detected.Platforms) > 0 {
			var platNames []string
			for k := range detected.Platforms {
				platNames = append(platNames, k)
			}
			sort.Strings(platNames)
			ui.PrintInfo("  Platforms: %s", strings.Join(platNames, ", "))
			ui.Println()
			ui.PrintDim("  Inferred build settings from your project:")
			for _, name := range platNames {
				bp := detected.Platforms[name]
				if strings.TrimSpace(bp.IncompleteReason) != "" {
					ui.PrintDim("  %s: placeholder", name)
					ui.PrintDim("  %s note: %s", name, bp.IncompleteReason)
					continue
				}
				for _, setupCommand := range bp.SetupCommands {
					ui.PrintDim("  %s setup command: %s", name, setupCommand)
				}
				ui.PrintDim("  %s build command: %s", name, bp.Command)
				if bp.Output != "" {
					ui.PrintDim("  %s artifact path: %s", name, bp.Output)
				}
				if bp.Note != "" {
					ui.PrintDim("  %s note: %s", name, bp.Note)
				}
			}
		} else if detected.Command != "" {
			ui.PrintInfo("  Inferred build command: %s", detected.Command)
			if detected.Output != "" {
				ui.PrintInfo("  Inferred artifact path: %s", detected.Output)
			}
		}
		printBuildSystemHints(detected)
	} else {
		if err := reportNoAppDetected(cwd, initForce || initDetect); err != nil {
			return nil, err
		}
	}

	ui.Println()

	projectName := util.SanitizeForFilename(filepath.Base(cwd))
	if projectName == "" {
		projectName = "my-project"
	}

	cfg := &initConfigDraft{
		Project: initProjectDraft{
			ID:   initProjectID,
			Name: projectName,
		},
		Build: initBuildDraft{
			Framework:      initCanonicalFramework(detected.System),
			DetectedSystem: detected.System,
			DefaultCommand: detected.Command,
			DefaultOutput:  detected.Output,
		},
		IdleTimeoutSeconds: config.DefaultTimeoutSeconds,
	}

	// Add platforms if detected
	if len(detected.Platforms) > 0 {
		cfg.Build.Recipes = make(map[string]initBuildRecipeDraft)
		type incompleteDetectedPlatform struct {
			key    string
			reason string
		}
		incompletePlatforms := make([]incompleteDetectedPlatform, 0)
		for name, platform := range detected.Platforms {
			runtimePlatform := initRuntimePlatform(name)
			incompleteDetection := strings.TrimSpace(platform.IncompleteReason) != ""
			cfg.Build.Recipes[name] = initBuildRecipeDraft{
				Profile:                       initProfileName(name, runtimePlatform),
				Platform:                      runtimePlatform,
				SetupCommands:                 platform.SetupCommands,
				BuildCommands:                 nonblankInitCommands(platform.Command),
				IncompleteDetectorPlaceholder: incompleteDetection,
				OutputPath:                    strings.TrimSpace(platform.Output),
			}
			if incompleteDetection {
				incompletePlatforms = append(incompletePlatforms, incompleteDetectedPlatform{
					key:    name,
					reason: platform.IncompleteReason,
				})
			}
		}
		for _, platform := range incompletePlatforms {
			ui.PrintWarning("Detected %s, but its native build setup is incomplete", platform.key)
			ui.PrintDim("  %s", platform.reason)
			ui.PrintDim("  Revyl added a %s build recipe placeholder and will skip build-specific onboarding until build commands and an artifact path are configured.", platform.key)
		}
	}
	if len(cfg.Build.Recipes) == 0 && strings.TrimSpace(detected.Command) != "" {
		runtimePlatform := strings.ToLower(strings.TrimSpace(detected.Platform))
		if runtimePlatform == "" && (cfg.Build.Framework == "ios" || cfg.Build.Framework == "android") {
			runtimePlatform = cfg.Build.Framework
		}
		if runtimePlatform == "ios" || runtimePlatform == "android" {
			cfg.Build.Recipes = map[string]initBuildRecipeDraft{
				runtimePlatform: {
					Profile:       "development",
					Platform:      runtimePlatform,
					BuildCommands: nonblankInitCommands(detected.Command),
					OutputPath:    strings.TrimSpace(detected.Output),
				},
			}
		}
	}

	// For Xcode/React Native iOS platforms with -scheme *, prompt user to pick a scheme
	for platformKey, platformCfg := range cfg.Build.Recipes {
		if shouldPromptForXcodeScheme(platformCfg) {
			allowPrompts := true
			if overrideOpts != nil {
				allowPrompts = overrideOpts.AllowInteractivePrompts
			}

			scheme := promptXcodeScheme(cwd, platformKey, allowPrompts)
			if scheme != "" {
				platformCfg = setBuildPlatformScheme(platformCfg, scheme)
				cfg.Build.Recipes[platformKey] = platformCfg
			}
		}
	}

	validateAndFixEASProfiles(cfg, cwd)

	if overrideOpts != nil {
		if err := applyXcodeSchemeOverrides(cfg, overrideOpts.XcodeSchemeOverrides); err != nil {
			return nil, err
		}
	}

	// Create .revyl directory
	if err := os.MkdirAll(revylDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create .revyl directory: %w", err)
	}

	// Create tests directory
	testsDir := filepath.Join(revylDir, "tests")
	if err := os.MkdirAll(testsDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create tests directory: %w", err)
	}

	// Write config file
	if err := writeInitProjectConfig(configPath, cfg); err != nil {
		return nil, fmt.Errorf("failed to write config: %w", err)
	}

	// Create .gitignore for .revyl directory (allowlist approach: ignore
	// everything by default, then unignore only the shared project files).
	gitignorePath := filepath.Join(revylDir, ".gitignore")
	// #nosec G306 -- .revyl/.gitignore is a committed project file with no secrets, readable like the rest of the checkout.
	if err := os.WriteFile(gitignorePath, []byte(revylDefinitionGitignoreContent), 0644); err != nil {
		ui.PrintWarning("Failed to create .gitignore: %v", err)
	}

	ui.PrintSuccess("Project config created: .revyl/config.yaml")

	return cfg, nil
}

// ---------------------------------------------------------------------------
// Step 2: Authentication
// ---------------------------------------------------------------------------

// wizardAuth checks for existing credentials and, if missing, walks the user
// through browser-based login. Returns an API client, validated user info,
// and a boolean indicating whether auth succeeded.
//
// Parameters:
//   - ctx: Context for cancellation and API calls
//   - devMode: Whether to use local development servers
//   - configOrgID: The org_id from the existing project config (may be empty for new projects)
func wizardAuth(ctx context.Context, devMode bool, configOrgID string) (*api.Client, *api.ValidateAPIKeyResponse, bool) {
	mgr := auth.NewManager()

	// Track whether we have a validated fallback from existing credentials.
	var fallbackClient *api.Client
	var fallbackUserInfo *api.ValidateAPIKeyResponse
	wantsSwitch := false

	// Check existing credentials first.
	token, _ := mgr.GetActiveToken()
	if token != "" {
		ui.PrintDim("Found existing credentials, validating...")
		client := api.NewClientWithDevMode(token, devMode)
		userInfo, err := client.ValidateAPIKey(ctx)
		if err == nil {
			envOverride := auth.EnvironmentAPIKeyValue() != ""
			orgMismatch := configOrgID != "" && userInfo.OrgID != "" && configOrgID != userInfo.OrgID

			if orgMismatch {
				ui.Println()
				if envOverride {
					ui.PrintWarning("REVYL_API_KEY env var is set — it overrides stored credentials")
				} else {
					ui.PrintWarning("Org mismatch: credentials belong to a different org than this project")
				}
				ui.PrintDim("  Authenticated org:  %s (%s)", userInfo.OrgName, userInfo.OrgID)
				ui.PrintDim("  Config org:         %s", configOrgID)
				ui.PrintDim("  Continuing will rebind this project and clear existing app links.")
				ui.Println()
			}

			ui.PrintSuccess("Authenticated as %s", userInfo.Email)
			if envOverride {
				ui.PrintDim("  Auth source: REVYL_API_KEY environment variable")
			}
			options := []string{
				fmt.Sprintf("Continue as %s", userInfo.Email),
				"Switch to a different account",
			}
			selection, selErr := ui.PromptSelect("", options)
			if selErr != nil || selection == 0 {
				return client, userInfo, true
			}
			fallbackClient = client
			fallbackUserInfo = userInfo
			wantsSwitch = true
			ui.PrintDim("Opening browser to log in with a different account...")
		} else {
			ui.PrintWarning("Existing credentials invalid, need to re-authenticate")
		}
	}

	// Only prompt for confirmation when the user hasn't already expressed
	// intent to switch. "Switch to a different account" implies browser login.
	if !wantsSwitch {
		proceed, err := ui.PromptConfirm("Log in via browser?", true)
		if err != nil || !proceed {
			ui.PrintWarning("Authentication skipped")
			return nil, nil, false
		}
	}

	printOrganizationToApprove(initOrganization)
	ui.StartSpinner("Waiting for browser authentication...")

	clientInstanceID, err := mgr.GetOrCreateClientInstanceID()
	if err != nil {
		ui.StopSpinner()
		ui.PrintWarning("Failed to prepare local CLI identity: %v", err)
		if fallbackClient != nil {
			return wizardAuthFallback(fallbackClient, fallbackUserInfo)
		}
		return nil, nil, false
	}

	browserAuth := auth.NewBrowserAuth(auth.BrowserAuthConfig{
		AppURL:           config.GetAppURL(devMode),
		Timeout:          5 * time.Minute,
		ClientInstanceID: clientInstanceID,
		DeviceLabel:      auth.CurrentDeviceLabel(),
		OrganizationID:   initOrganization.organizationID(),
		Attribution:      auth.SignupAttribution{Command: auth.SignupCommandInit, Version: version},
	})

	result, err := browserAuth.Authenticate(ctx)
	ui.StopSpinner()

	if err != nil {
		ui.PrintWarning("Authentication failed: %v", err)
		if fallbackClient != nil {
			return wizardAuthFallback(fallbackClient, fallbackUserInfo)
		}
		return nil, nil, false
	}

	if result.Error != "" {
		ui.PrintWarning("Authentication error: %s", result.Error)
		if fallbackClient != nil {
			return wizardAuthFallback(fallbackClient, fallbackUserInfo)
		}
		return nil, nil, false
	}

	orgchoice.Forget()

	// Save credentials.
	isPersistentKey := result.AuthMethod == "api_key" && result.APIKeyID != ""
	if isPersistentKey {
		err = mgr.SaveBrowserAPIKeyCredentials(result, result.APIKeyID)
	} else {
		err = mgr.SaveBrowserCredentials(result, auth.DefaultTokenExpiration)
	}
	if err != nil {
		ui.PrintWarning("Failed to save credentials: %v", err)
		// Continue anyway — the token is still usable this session.
	} else {
		mgr.RecordLoginOrigin(devMode)
	}

	// Validate and enrich credentials.
	client := api.NewClientWithDevMode(result.Token, devMode)
	userInfo, err := client.ValidateAPIKey(ctx)
	if err != nil {
		ui.PrintWarning("Could not validate token: %v", err)
		// Still partially usable.
		ui.PrintSuccess("Authenticated (could not fetch user details)")
		return client, nil, true
	}

	// Re-save with validated info.
	if isPersistentKey {
		_ = mgr.SaveBrowserAPIKeyCredentials(
			&auth.BrowserAuthResult{
				Token:      result.Token,
				Email:      userInfo.Email,
				OrgID:      userInfo.OrgID,
				UserID:     userInfo.UserID,
				APIKeyID:   result.APIKeyID,
				AuthMethod: result.AuthMethod,

				OrgName:            userInfo.OrgName,
				OrganizationPinned: userInfo.OrganizationPinned != nil && *userInfo.OrganizationPinned,
			},
			result.APIKeyID,
		)
	} else {
		_ = mgr.SaveBrowserCredentials(&auth.BrowserAuthResult{
			Token:  result.Token,
			Email:  userInfo.Email,
			OrgID:  userInfo.OrgID,
			UserID: userInfo.UserID,
		}, auth.DefaultTokenExpiration)
	}
	mgr.RecordLoginOrigin(devMode)

	ui.PrintSuccess("Authenticated as %s", userInfo.Email)

	// Persist the local override so subsequent commands (e.g. revyl dev
	// launched via syscall.Exec) resolve the browser account, not the env var.
	if auth.EnvironmentAPIKeyValue() != "" {
		if overrideErr := mgr.SetLocalAuthOverride(); overrideErr != nil {
			ui.PrintWarning("Could not persist local auth override: %v", overrideErr)
		}
	}

	return client, userInfo, true
}

// wizardAuthFallback prompts the user to fall back to previously validated
// credentials after a browser login attempt fails.
//
// Parameters:
//   - client: The already-validated API client from existing credentials
//   - userInfo: The validated user info from existing credentials
//
// Returns:
//   - The original client/userInfo/true if the user chooses to fall back,
//     or nil/nil/false if they choose to skip authentication
func wizardAuthFallback(client *api.Client, userInfo *api.ValidateAPIKeyResponse) (*api.Client, *api.ValidateAPIKeyResponse, bool) {
	options := []string{
		fmt.Sprintf("Continue as %s", userInfo.Email),
		"Skip authentication",
	}
	selection, selErr := ui.PromptSelect("Fall back to existing credentials?", options)
	if selErr != nil {
		ui.PrintDim("Falling back to %s (prompt interrupted)", userInfo.Email)
		return client, userInfo, true
	}
	if selection == 0 {
		ui.PrintSuccess("Continuing as %s", userInfo.Email)
		return client, userInfo, true
	}
	ui.PrintWarning("Authentication skipped")
	return nil, nil, false
}

// ---------------------------------------------------------------------------
// Step 3: Create Apps
// ---------------------------------------------------------------------------

// wizardCreateApps iterates over detected platforms and lets the user create
// or select an app for each one, saving the AppID back into the config.
func wizardCreateApps(ctx context.Context, client *api.Client, cfg *initConfigDraft, configPath string) {
	if len(cfg.Build.Recipes) == 0 {
		ui.PrintDim("No platforms detected — skipping app creation")
		ui.PrintDim("You can add platforms manually in .revyl/config.yaml")
		return
	}

	if isExpoBuildSystem(cfg.Build.DetectedSystem.String()) {
		wizardCreateExpoAppStreams(ctx, client, cfg, configPath)
		return
	}

	for _, platformKey := range platformKeys(cfg) {
		plat := cfg.Build.Recipes[platformKey]
		if plat.AppID != "" {
			ui.PrintDim("Platform %s already linked to app %s", platformKey, plat.AppID)
			continue
		}
		if !isRunnableInitBuildRecipe(plat) {
			ui.PrintDim("Skipping %s — build command/artifact path are not configured yet", platformKey)
			continue
		}

		platform := mobilePlatformForBuildKey(platformKey)
		if platform == "" {
			ui.PrintWarning("Skipping %s: could not infer platform (ios/android)", platformKey)
			continue
		}

		fmt.Println(ui.TitleStyle.Render(fmt.Sprintf("Platform: %s", platformKey)))

		// Fetch existing apps for this platform.
		appsResp, err := client.ListApps(ctx, platform, 1, 10)
		if err != nil {
			ui.PrintWarning("Could not list apps for %s: %v", platformKey, err)
			continue
		}

		var appID string

		if len(appsResp.Items) > 0 {
			// Paginated selection loop: shows apps page-by-page with "Show more" option.
			allApps := make([]api.App, 0, len(appsResp.Items))
			allApps = append(allApps, appsResp.Items...)
			page := 1
			hasMore := appsResp.HasNext

			for {
				// Build selection options: accumulated apps + Show more (if available) + Create new + Skip.
				selectOptions := make([]ui.SelectOption, 0, len(allApps)+3)
				for _, app := range allApps {
					selectOptions = append(selectOptions, ui.SelectOption{
						Label: fmt.Sprintf("%s (id: %s)", app.Name, app.ID),
					})
				}

				showMoreIdx := -1
				if hasMore {
					showMoreIdx = len(selectOptions)
					selectOptions = append(selectOptions, ui.SelectOption{Label: "Show more..."})
				}

				createNewIdx := len(selectOptions)
				selectOptions = append(selectOptions, ui.SelectOption{Label: "Create new app"})
				selectOptions = append(selectOptions, ui.SelectOption{Label: "Skip"})

				skipIdx := len(selectOptions) - 1

				idx, _, selErr := ui.Select(fmt.Sprintf("Select app for %s:", platformKey), selectOptions, createNewIdx)
				if selErr != nil {
					ui.PrintWarning("Selection failed: %v", selErr)
					break
				}

				if hasMore && idx == showMoreIdx {
					// Fetch the next page and append results.
					page++
					nextResp, nextErr := client.ListApps(ctx, platform, page, 10)
					if nextErr != nil {
						ui.PrintWarning("Could not fetch more apps: %v", nextErr)
						continue
					}
					allApps = append(allApps, nextResp.Items...)
					hasMore = nextResp.HasNext
					continue
				}

				if idx == createNewIdx {
					appID = createAppInteractive(ctx, client, cfg, platform)
				} else if idx == skipIdx {
					// Skip — no action.
				} else if idx < len(allApps) {
					appID = allApps[idx].ID
					ui.PrintSuccess("Linked %s to app %s", platformKey, allApps[idx].Name)
				}
				break
			}
		} else {
			// No existing apps — offer to create one.
			proceed, err := ui.PromptConfirm(fmt.Sprintf("No apps found for %s. Create one?", platformKey), true)
			if err != nil || !proceed {
				continue
			}
			appID = createAppInteractive(ctx, client, cfg, platform)
		}

		if appID != "" {
			plat.AppID = appID
			cfg.Build.Recipes[platformKey] = plat
			if err := writeInitProjectConfig(configPath, cfg); err != nil {
				ui.PrintWarning("Could not persist app link: %v", err)
				return
			}
		}
	}
}

func wizardAgentSkillsSetup() (string, bool) {
	options := []ui.SelectOption{
		{
			Label:       "Cursor",
			Value:       "cursor",
			Description: "Choose Revyl skills in shared .agents/skills storage",
		},
		{
			Label:       "Codex",
			Value:       "codex",
			Description: "Choose Revyl skills in shared .agents/skills storage",
		},
		{
			Label:       "OpenCode",
			Value:       "opencode",
			Description: "Choose Revyl skills in shared .agents/skills storage",
		},
		{
			Label:       "Claude Code",
			Value:       "claude",
			Description: "Choose shared Revyl skills with .claude/skills compatibility links",
		},
		{
			Label:       "Claude Code (copy mode)",
			Value:       "claude-copy",
			Description: "Use independent .claude/skills packages without symlink permissions",
		},
		{
			Label:       "Skip for now",
			Value:       "skip",
			Description: "Run revyl skill install later",
		},
	}

	_, selected, err := selectInitAgentTool("Which AI coding tool should Revyl set up?", options, 0)
	if err != nil {
		ui.PrintDim("Skipped agent skill setup")
		ui.PrintDim("Run later: revyl skill install")
		return "skipped", false
	}
	if selected == "skip" {
		ui.PrintDim("Skipped agent skill setup")
		ui.PrintDim("Run later: revyl skill install")
		return "skipped", false
	}

	copyMode := selected == "claude-copy"
	if copyMode {
		selected = "claude"
	}
	label := agentSkillToolLabel(selected)
	skills, err := promptSkillSelection()
	if err != nil || len(skills) == 0 {
		ui.PrintDim("Skipped agent skill setup; run revyl skill install later.")
		return "skipped", false
	}
	ui.PrintInfo("Installing selected Revyl skills for %s...", label)
	if _, err := applySkillInstall(resolveDirectoriesForScope([]string{selected}, false), skills, false, copyMode); err != nil {
		ui.PrintWarning("Could not install agent skills for %s: %v", label, err)
		retryCommand := "revyl skill install --" + selected
		if copyMode {
			retryCommand += " --copy"
		}
		ui.PrintDim("Run manually: %s", retryCommand)
		return label, false
	}
	return label, true
}

func agentSkillToolLabel(tool string) string {
	switch tool {
	case "cursor":
		return "Cursor"
	case "codex":
		return "Codex"
	case "claude":
		return "Claude Code"
	case "opencode":
		return "OpenCode"
	default:
		return tool
	}
}

// createAppInteractive prompts for a name and creates an app via the API.
// Returns the new app ID or empty string on failure.
func createAppInteractive(ctx context.Context, client *api.Client, cfg *initConfigDraft, platform string) string {
	defaultName := cfg.Project.Name
	name, err := ui.Prompt(fmt.Sprintf("App name [%s-%s]:", defaultName, platform))
	if err != nil {
		ui.PrintWarning("Input error: %v", err)
		return ""
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = fmt.Sprintf("%s-%s", defaultName, platform)
	}

	ui.StartSpinner("Creating app...")
	result, err := createOrLinkAppByName(ctx, client, name, platform)
	ui.StopSpinner()

	if err != nil {
		ui.PrintWarning("Failed to create app: %v", err)
		return ""
	}

	if result.LinkedExisting {
		ui.PrintSuccess("Linked to existing app %s (id: %s)", strings.TrimSpace(result.Name), result.ID)
		return result.ID
	}

	ui.PrintSuccess("Created app %s (id: %s)", result.Name, result.ID)
	printNewAppDefaultBranchRule(result.Name)
	return result.ID
}

func printNewAppDefaultBranchRule(appName string) {
	ui.PrintDim("The first build you upload to %s sets its default branch", appName)
}

// promptXcodeScheme attempts to discover Xcode schemes and lets the user pick one.
// Returns the selected scheme name, or empty string if none was selected.
func promptXcodeScheme(cwd, platformKey string, allowPrompt bool) string {
	// Try discovering schemes in cwd first, then ios/ subdirectory (React Native layout)
	var schemes []string
	var err error

	schemes, err = build.ListXcodeSchemes(cwd)
	if err != nil || len(schemes) == 0 {
		iosDir := filepath.Join(cwd, "ios")
		if build.DirExists(iosDir) {
			schemes, _ = build.ListXcodeSchemes(iosDir)
		}
	}

	if len(schemes) == 0 {
		if !allowPrompt {
			return ""
		}
		// Discovery failed — fall back to manual input
		ui.PrintWarning("Could not auto-detect Xcode schemes for %s", platformKey)
		name, err := ui.Prompt("Enter scheme name (or press Enter to skip):")
		if err != nil || strings.TrimSpace(name) == "" {
			return ""
		}
		return strings.TrimSpace(name)
	}

	if len(schemes) == 1 {
		ui.PrintSuccess("Auto-selected Xcode scheme: %s", schemes[0])
		return schemes[0]
	}

	if !allowPrompt {
		ui.PrintDim("Multiple Xcode schemes found for %s; defaulting to %s in non-interactive mode", platformKey, schemes[0])
		return schemes[0]
	}

	// Multiple schemes — let user pick
	ui.PrintInfo("Multiple Xcode schemes found for %s:", platformKey)
	idx, err := ui.PromptSelect("Select scheme:", schemes)
	if err != nil {
		return ""
	}
	return schemes[idx]
}

// shouldPromptForXcodeScheme returns true when a platform is buildable and still needs scheme resolution.
//
// Parameters:
//   - platformCfg: The platform configuration to inspect
//
// Returns:
//   - bool: True when scheme prompting should run for this platform
func shouldPromptForXcodeScheme(platformCfg initBuildRecipeDraft) bool {
	return isRunnableInitBuildRecipe(platformCfg) && strings.Contains(platformCfg.primaryBuildCommand(), "-scheme *")
}

func skipBuildSetupForNow(cfg *initConfigDraft) ([]string, bool) {
	if cfg == nil {
		return nil, false
	}

	changed := strings.TrimSpace(cfg.Build.DefaultCommand) != "" || strings.TrimSpace(cfg.Build.DefaultOutput) != ""
	cfg.Build.DefaultCommand = ""
	cfg.Build.DefaultOutput = ""

	placeholderKeys := make([]string, 0, len(cfg.Build.Recipes))
	for key, platformCfg := range cfg.Build.Recipes {
		placeholderKeys = append(placeholderKeys, key)
		if strings.TrimSpace(platformCfg.primaryBuildCommand()) != "" ||
			len(platformCfg.SetupCommands) > 0 ||
			strings.TrimSpace(platformCfg.OutputPath) != "" ||
			strings.TrimSpace(platformCfg.Scheme) != "" ||
			strings.TrimSpace(platformCfg.AppID) != "" {
			changed = true
		}
		platformCfg.SetupCommands = nil
		platformCfg.BuildCommands = []string{}
		platformCfg.IncompleteDetectorPlaceholder = false
		platformCfg.OutputPath = ""
		platformCfg.Scheme = ""
		platformCfg.AppID = ""
		cfg.Build.Recipes[key] = platformCfg
	}
	sort.Strings(placeholderKeys)

	return placeholderKeys, changed
}

func isExpoBuildSystem(system string) bool {
	return build.ParseBuildSystem(system) == build.SystemExpo
}

// isReactNativeBuildSystem returns true when the build system is bare React Native (not Expo).
func isReactNativeBuildSystem(system string) bool {
	return build.ParseBuildSystem(system) == build.SystemReactNative
}

// isFlutterBuildSystem returns true when the build system is Flutter.
func isFlutterBuildSystem(system string) bool {
	return build.ParseBuildSystem(system) == build.SystemFlutter
}

// isRebuildOnlyBuildSystem returns true for build systems that use a rebuild-based
// dev loop (no hot-reload dev server). Includes Flutter, Xcode, Gradle, and Swift.
func isRebuildOnlyBuildSystem(system string) bool {
	return build.ParseBuildSystem(system).IsRebuildOnly()
}

func normalizeExpoBuildCommand(system, command string) (string, bool) {
	if !isExpoBuildSystem(system) {
		return command, false
	}
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return command, false
	}
	if strings.Contains(trimmed, "npx --yes eas-cli build") {
		return command, false
	}
	if strings.Contains(trimmed, "npx eas-cli build") {
		normalized := strings.ReplaceAll(trimmed, "npx eas-cli build", "npx --yes eas-cli build")
		return normalized, normalized != command
	}
	if strings.Contains(trimmed, "npx eas build") {
		normalized := strings.ReplaceAll(trimmed, "npx eas build", "npx --yes eas-cli build")
		return normalized, normalized != command
	}
	if !strings.Contains(trimmed, "eas build") {
		return command, false
	}
	normalized := strings.ReplaceAll(trimmed, "eas build", "npx --yes eas-cli build")
	return normalized, normalized != command
}

// validateAndFixEASProfiles checks each iOS platform command for simulator profile
// correctness and prompts the user to switch if a better profile is available.
func validateAndFixEASProfiles(cfg *initConfigDraft, cwd string) {
	if cfg == nil || !isExpoBuildSystem(cfg.Build.DetectedSystem.String()) {
		return
	}

	easCfg, err := build.LoadEASConfig(cwd)
	if err != nil {
		ui.PrintWarning("Could not read eas.json: %v (skipping profile validation)", err)
		return
	}
	if easCfg == nil {
		return // No eas.json, skip silently
	}

	for key, platformCfg := range cfg.Build.Recipes {
		if !build.IsIOSPlatformKey(key) {
			continue
		}

		result := build.ValidateEASSimulatorProfile(easCfg, platformCfg.primaryBuildCommand())
		if result.Valid || result.NoEASConfig || result.ProfileNotFound {
			continue
		}

		// Profile doesn't produce a simulator build
		ui.Println()
		ui.PrintWarning("Profile %q is not a simulator build for %s (Revyl requires simulator builds for iOS).", result.ProfileName, key)

		if len(result.Alternatives) > 0 {
			ui.Println()
			useAlt, err := ui.PromptConfirm(fmt.Sprintf("Switch to %q?", result.Alternatives[0]), true)
			if err == nil && useAlt {
				platformCfg.setPrimaryBuildCommand(build.ReplaceProfileInCommand(platformCfg.primaryBuildCommand(), result.Alternatives[0]))
				cfg.Build.Recipes[key] = platformCfg
				ui.PrintSuccess("Updated %s to use profile %q", key, result.Alternatives[0])
			}
		} else {
			// No alternatives — auto-create revyl-build profile
			ui.PrintInfo("Adding \"revyl-build\" simulator profile to eas.json...")
			if err := build.AddRevylBuildProfile(cwd, result.ProfileName); err != nil {
				ui.PrintWarning("Could not update eas.json: %v", err)
			} else {
				platformCfg.setPrimaryBuildCommand(build.ReplaceProfileInCommand(platformCfg.primaryBuildCommand(), "revyl-build"))
				cfg.Build.Recipes[key] = platformCfg
				ui.PrintSuccess("Added \"revyl-build\" to eas.json and updated %s", key)
			}
		}
	}
}

func mobilePlatformForBuildKey(platformKey string) string {
	key := strings.ToLower(strings.TrimSpace(platformKey))
	switch {
	case key == "ios", strings.Contains(key, "ios"):
		return "ios"
	case key == "android", strings.Contains(key, "android"):
		return "android"
	default:
		return ""
	}
}

func isDevBuildPlatformKey(platformKey string) bool {
	key := strings.ToLower(strings.TrimSpace(platformKey))
	return strings.Contains(key, "dev") || strings.Contains(key, "development")
}

func orderedExpoPlatformKeys(cfg *initConfigDraft) []string {
	keys := platformKeys(cfg)
	rank := func(key string) int {
		lower := strings.ToLower(strings.TrimSpace(key))
		switch {
		case lower == "ios":
			return 0
		case lower == "android":
			return 1
		case lower == "ios-dev":
			return 2
		case lower == "android-dev":
			return 3
		case lower == "ios-ci":
			return 4
		case lower == "android-ci":
			return 5
		case strings.Contains(lower, "ios") && strings.Contains(lower, "dev"):
			return 6
		case strings.Contains(lower, "android") && strings.Contains(lower, "dev"):
			return 7
		case strings.Contains(lower, "ios"):
			return 8
		case strings.Contains(lower, "android"):
			return 9
		default:
			return 10
		}
	}

	sort.Slice(keys, func(i, j int) bool {
		if rank(keys[i]) != rank(keys[j]) {
			return rank(keys[i]) < rank(keys[j])
		}
		return keys[i] < keys[j]
	})
	return keys
}

func findAppIDByName(ctx context.Context, client *api.Client, platform, name string) (string, error) {
	target := canonicalAppName(name)
	if target == "" {
		return "", nil
	}

	page := 1
	for {
		appsResp, err := client.ListApps(ctx, platform, page, 100)
		if err != nil {
			return "", err
		}
		for _, app := range appsResp.Items {
			if canonicalAppName(app.Name) == target {
				return app.ID, nil
			}
		}
		if !appsResp.HasNext {
			break
		}
		page++
	}
	return "", nil
}

func canonicalAppName(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return ""
	}

	// Treat common separators as equivalent so conflict recovery can match
	// backend duplicate-name normalization.
	normalized := strings.NewReplacer("_", " ", "-", " ", ".", " ").Replace(lower)

	var b strings.Builder
	lastWasSpace := false
	for _, r := range normalized {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
			lastWasSpace = false
		case r >= '0' && r <= '9':
			b.WriteRune(r)
			lastWasSpace = false
		case r == ' ':
			if b.Len() > 0 && !lastWasSpace {
				b.WriteRune(' ')
				lastWasSpace = true
			}
		default:
			// Convert punctuation/noise into a single separator.
			if b.Len() > 0 && !lastWasSpace {
				b.WriteRune(' ')
				lastWasSpace = true
			}
		}
	}

	return strings.TrimSpace(b.String())
}

type createOrLinkAppResult struct {
	ID             string
	Name           string
	LinkedExisting bool
}

func isAppAlreadyExistsError(err error) bool {
	if err == nil {
		return false
	}

	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		errText := strings.ToLower(apiErr.Error())
		if apiErr.IsConflict() {
			return true
		}
		if apiErr.StatusCode == 500 && strings.Contains(errText, "already exists") {
			return true
		}
	}

	return strings.Contains(strings.ToLower(err.Error()), "already exists")
}

func createOrLinkAppByName(ctx context.Context, client *api.Client, name, platform string) (*createOrLinkAppResult, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("app name cannot be empty")
	}

	resp, err := client.CreateApp(ctx, &api.CreateAppRequest{
		Name:     name,
		Platform: platform,
	})
	if err == nil {
		return &createOrLinkAppResult{
			ID:             resp.ID,
			Name:           strings.TrimSpace(resp.Name),
			LinkedExisting: false,
		}, nil
	}

	if !isAppAlreadyExistsError(err) {
		return nil, err
	}

	existingID, findErr := findAppIDByName(ctx, client, platform, name)
	if findErr != nil {
		return nil, fmt.Errorf("app already exists but lookup failed: %w", findErr)
	}
	if existingID == "" {
		return nil, err
	}

	return &createOrLinkAppResult{
		ID:             existingID,
		Name:           name,
		LinkedExisting: true,
	}, nil
}

func ensureNamedApp(ctx context.Context, client *api.Client, name, platform string) (appID string, created bool, err error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false, fmt.Errorf("app name cannot be empty")
	}

	if existingID, err := findAppIDByName(ctx, client, platform, name); err == nil && existingID != "" {
		return existingID, false, nil
	}

	result, err := createOrLinkAppByName(ctx, client, name, platform)
	if err != nil {
		return "", false, err
	}
	return result.ID, !result.LinkedExisting, nil
}

func wizardCreateExpoAppStreams(ctx context.Context, client *api.Client, cfg *initConfigDraft, configPath string) {
	keys := orderedExpoPlatformKeys(cfg)
	if len(keys) == 0 {
		ui.PrintDim("No Expo build platforms detected — skipping app creation")
		return
	}

	// Collect platforms that still need apps.
	type pendingApp struct {
		key      string
		platform string
		appName  string
	}
	var pending []pendingApp
	for _, platformKey := range keys {
		plat := cfg.Build.Recipes[platformKey]
		if strings.TrimSpace(plat.AppID) != "" {
			ui.PrintDim("Platform %s already linked to app %s", platformKey, plat.AppID)
			continue
		}
		platform := mobilePlatformForBuildKey(platformKey)
		if platform == "" {
			ui.PrintWarning("Skipping %s: could not infer platform (ios/android)", platformKey)
			continue
		}
		pending = append(pending, pendingApp{
			key:      platformKey,
			platform: platform,
			appName:  fmt.Sprintf("%s-%s", cfg.Project.Name, platformKey),
		})
	}
	if len(pending) == 0 {
		return
	}

	// Show what will be created and ask for confirmation.
	ui.Println()
	ui.PrintInfo("Creating apps to store your builds:")
	ui.Println()
	for i, p := range pending {
		ui.PrintInfo("  %d. %s  (%s)", i+1, p.appName, p.platform)
	}
	ui.Println()

	confirmed, err := ui.PromptConfirm("Create these apps?", true)
	if err != nil || !confirmed {
		ui.PrintDim("Skipped app creation. You can create apps later with: revyl build")
		return
	}

	for _, p := range pending {
		appID, created, err := ensureNamedApp(ctx, client, p.appName, p.platform)
		if err != nil {
			ui.PrintWarning("Failed to link/create app for %s: %v", p.key, err)
			continue
		}

		plat := cfg.Build.Recipes[p.key]
		plat.AppID = appID
		cfg.Build.Recipes[p.key] = plat
		if err := writeInitProjectConfig(configPath, cfg); err != nil {
			ui.PrintWarning("Could not persist app link: %v", err)
			return
		}
		ui.PrintSuccess("Linked %s -> %s (%s)", p.key, p.appName, appID)
		if created {
			printNewAppDefaultBranchRule(p.appName)
		}
	}
}

// ---------------------------------------------------------------------------
// Step 5: First Build
// ---------------------------------------------------------------------------

// wizardFirstBuild iterates over configured platforms and offers to build and
// upload each one. Errors are non-fatal — a failed build/upload prints a
// warning and continues to the next platform (or next wizard step).
//
// Parameters:
//   - ctx: Context for cancellation and API calls
//   - client: Authenticated API client for uploading builds
//   - cfg: Current project configuration (platforms, app IDs)
//   - configPath: Path to .revyl/config.yaml for potential updates
func wizardFirstBuild(ctx context.Context, client *api.Client, cfg *initConfigDraft, configPath string, outcome *firstBuildOutcome) {
	platforms := platformKeys(cfg)
	if len(platforms) == 0 {
		ui.PrintDim("No platforms configured — skipping build step")
		return
	}

	cwd, err := os.Getwd()
	if err != nil {
		ui.PrintWarning("Could not determine working directory: %v", err)
		return
	}

	if isExpoBuildSystem(cfg.Build.DetectedSystem.String()) {
		devPlatforms := make([]string, 0, len(platforms))
		for _, key := range platforms {
			if isDevBuildPlatformKey(key) || isDevBuildPlatformKey(cfg.Build.Recipes[key].Profile) {
				devPlatforms = append(devPlatforms, key)
			}
		}
		if len(devPlatforms) == 0 {
			devPlatforms = platforms
		}
		ui.PrintDim("Expo detected: focusing first build on dev streams (%s)", strings.Join(devPlatforms, ", "))
		if len(platforms) > len(devPlatforms) {
			ui.PrintDim("Other platforms can be built and uploaded later with: revyl build --platform <platform>")
		}
		wizardFirstBuildExpo(ctx, client, cfg, configPath, cwd, devPlatforms, outcome)
		return
	}

	if isReactNativeBuildSystem(cfg.Build.DetectedSystem.String()) {
		buildable := buildableInitRecipeKeys(cfg.Build)
		if len(buildable) > 0 {
			ui.PrintDim("React Native detected: focusing first build on one platform")
			wizardFirstBuildReactNative(ctx, client, cfg, configPath, cwd, buildable, outcome)
			return
		}
	}

	wizardFirstBuildSequential(ctx, client, cfg, configPath, cwd, platforms, outcome)
}

type wizardBuildResult struct {
	BranchName       string
	BranchSummary    string
	BranchSummaryErr error
	Platform         string
	AppID            string
	Version          string
	VersionID        string
	Err              error
	RetryLater       string
}

// firstBuildOutcome tracks which platforms were attempted and whether they
// succeeded during the current revyl init session. This session-level state
// lets the "What's Next" menu make smarter decisions than the config-only
// check (hasRunnableBuildPlatforms) which cannot distinguish "config exists
// but the build just failed" from "build succeeded and is ready to use".
type firstBuildOutcome struct {
	Attempted []string
	Succeeded []string
	Failed    []string
}

// HasSucceeded returns true when at least one platform built and uploaded
// successfully during this init session.
func (o *firstBuildOutcome) HasSucceeded() bool {
	return len(o.Succeeded) > 0
}

// HasFailed returns true when at least one platform was attempted but failed
// during this init session, regardless of whether other platforms succeeded.
func (o *firstBuildOutcome) HasFailed() bool {
	return len(o.Failed) > 0
}

// WasAttempted returns true when the wizard tried to build at least one
// platform (regardless of outcome).
func (o *firstBuildOutcome) WasAttempted() bool {
	return len(o.Attempted) > 0
}

// RecordSuccess marks a platform as successfully built and uploaded.
// If the platform was previously recorded as failed, it is removed from
// the Failed list so retry outcomes are reflected accurately.
func (o *firstBuildOutcome) RecordSuccess(platform string) {
	o.Attempted = appendUnique(o.Attempted, platform)
	o.Succeeded = appendUnique(o.Succeeded, platform)
	o.Failed = removeString(o.Failed, platform)
}

// RecordFailure marks a platform as attempted but failed.
// If the platform was previously recorded as succeeded (unlikely but
// defensive), it is removed from the Succeeded list.
func (o *firstBuildOutcome) RecordFailure(platform string) {
	o.Attempted = appendUnique(o.Attempted, platform)
	o.Failed = appendUnique(o.Failed, platform)
	o.Succeeded = removeString(o.Succeeded, platform)
}

func appendUnique(slice []string, val string) []string {
	for _, s := range slice {
		if s == val {
			return slice
		}
	}
	return append(slice, val)
}

func removeString(slice []string, val string) []string {
	for i, s := range slice {
		if s == val {
			return append(slice[:i], slice[i+1:]...)
		}
	}
	return slice
}

func wizardFirstBuildExpo(
	ctx context.Context,
	client *api.Client,
	cfg *initConfigDraft,
	configPath string,
	cwd string,
	platforms []string,
	outcome *firstBuildOutcome,
) {
	eligible := make([]string, 0, len(platforms))
	for _, platform := range platforms {
		platformCfg, ok := cfg.Build.Recipes[platform]
		if !ok {
			continue
		}
		if normalized, changed := normalizeExpoBuildCommand(cfg.Build.DetectedSystem.String(), platformCfg.primaryBuildCommand()); changed {
			platformCfg.setPrimaryBuildCommand(normalized)
			cfg.Build.Recipes[platform] = platformCfg
			if err := writeInitProjectConfig(configPath, cfg); err != nil {
				ui.PrintWarning("Could not persist normalized build command: %v", err)
				return
			}
			ui.PrintDim("Updated %s build command to use npx eas", platform)
		}
		if strings.TrimSpace(platformCfg.AppID) == "" {
			mobPlatform := mobilePlatformForBuildKey(platform)
			if mobPlatform == "" {
				ui.PrintDim("Skipping %s — could not infer platform", platform)
				continue
			}
			ui.PrintWarning("No app linked for %s", platform)
			proceed, _ := ui.PromptConfirm(fmt.Sprintf("Create an app for %s now?", platform), true)
			if !proceed {
				ui.PrintDim("Skipping %s — run revyl build --platform %s later", platform, platform)
				continue
			}
			appID := createAppInteractive(ctx, client, cfg, mobPlatform)
			if appID == "" {
				continue
			}
			platformCfg.AppID = appID
			cfg.Build.Recipes[platform] = platformCfg
			if err := writeInitProjectConfig(configPath, cfg); err != nil {
				ui.PrintWarning("Could not persist app link: %v", err)
				return
			}
		}
		if strings.TrimSpace(platformCfg.OutputPath) == "" {
			ui.PrintDim("Skipping %s — no artifact path configured in .revyl/config.yaml", platform)
			continue
		}
		eligible = append(eligible, platform)
	}

	if len(eligible) == 0 {
		ui.PrintDim("No Expo dev streams are ready to build yet")
		return
	}

	if err := ensureInitExpoDevClientScheme(cwd, cfg); err != nil {
		printExpoSchemePreflightError(err)
		for _, platform := range eligible {
			if outcome != nil {
				outcome.RecordFailure(platform)
			}
		}
		return
	}

	defaultTargets := defaultExpoDevBuildTargets(eligible)
	defaultTarget := ""
	if len(defaultTargets) > 0 {
		defaultTarget = defaultTargets[0]
	}
	iosTarget := bestExpoDevPlatformForMobile(eligible, "ios")
	androidTarget := bestExpoDevPlatformForMobile(eligible, "android")

	options := []ui.SelectOption{
		{
			Label:       fmt.Sprintf("Build and upload default dev stream (fastest: %s)", defaultTarget),
			Value:       "default",
			Description: "Builds one platform so you can start testing quickly",
		},
	}
	if iosTarget != "" {
		options = append(options, ui.SelectOption{
			Label:       fmt.Sprintf("Build and upload iOS dev stream only (%s)", iosTarget),
			Value:       "ios",
			Description: "Builds a Debug iOS simulator app that loads JavaScript from Metro",
		})
	}
	if androidTarget != "" {
		options = append(options, ui.SelectOption{
			Label:       fmt.Sprintf("Build and upload Android dev stream only (%s)", androidTarget),
			Value:       "android",
			Description: "Builds a Debug Android APK that loads JavaScript from Metro",
		})
	}
	if iosTarget != "" && androidTarget != "" && iosTarget != androidTarget {
		options = append(options, ui.SelectOption{
			Label:       "Build and upload both dev streams (parallel)",
			Value:       "both",
			Description: "Builds iOS and Android concurrently — takes longer but covers both",
		})
	}
	options = append(options,
		ui.SelectOption{
			Label:       "Upload existing artifact(s)",
			Value:       "upload",
			Description: "Skip building — upload a .app/.apk you already have on disk",
		},
		ui.SelectOption{
			Label:       "Skip for now",
			Value:       "skip",
			Description: "Continue without a build; run revyl build later",
		},
	)

	_, selection, err := ui.Select("How would you like to handle dev streams?", options, 0)
	if err != nil || selection == "skip" {
		for _, platform := range eligible {
			ui.PrintDim("  Run later: revyl build --platform %s", platform)
		}
		return
	}

	uploadOnly := selection == "upload"
	selectedTargets := make([]string, 0, len(eligible))
	switch selection {
	case "default":
		selectedTargets = append(selectedTargets, defaultTargets...)
	case "ios":
		if iosTarget != "" {
			selectedTargets = append(selectedTargets, iosTarget)
		}
	case "android":
		if androidTarget != "" {
			selectedTargets = append(selectedTargets, androidTarget)
		}
	case "both":
		if iosTarget != "" {
			selectedTargets = append(selectedTargets, iosTarget)
		}
		if androidTarget != "" && androidTarget != iosTarget {
			selectedTargets = append(selectedTargets, androidTarget)
		}
	case "upload":
		selectedTargets = append(selectedTargets, eligible...)
	}
	if len(selectedTargets) == 0 {
		ui.PrintDim("No Expo dev streams selected")
		return
	}

	pending := append([]string(nil), selectedTargets...)
	primaryTarget := selectedTargets[0]

	for {
		if !uploadOnly && initRecipesUseEASBuild(cfg, pending) {
			if ready := ensureExpoEASAuth(cwd); !ready {
				recoveryOptions := []ui.SelectOption{
					{Label: "Retry EAS auth check now"},
					{Label: "Continue onboarding and fix later"},
				}
				choice, _, choiceErr := ui.Select("Could not verify EAS login. What next?", recoveryOptions, 0)
				if choiceErr != nil || choice == 1 {
					for _, platform := range pending {
						ui.PrintDim("  Retry later: revyl build --platform %s", platform)
					}
					return
				}
				continue
			}
		}

		var batchResults []wizardBuildResult
		if uploadOnly {
			artifactPaths, prepResults := collectWizardUploadArtifacts(cwd, cfg, pending)
			targets := make([]string, 0, len(artifactPaths))
			for _, platform := range pending {
				if _, ok := artifactPaths[platform]; ok {
					targets = append(targets, platform)
				}
			}
			uploadResults := runWizardBuildBatch(ctx, client, cfg, cwd, targets, true, artifactPaths)
			batchResults = orderWizardBuildResults(append(prepResults, uploadResults...), pending)
		} else {
			batchResults = runWizardBuildBatch(ctx, client, cfg, cwd, pending, false, nil)
		}

		failed := printWizardBuildResults(batchResults)
		recordBatchOutcome(outcome, batchResults)
		if len(failed) == 0 {
			if !uploadOnly {
				printExpoDeferredDevBuildHint(eligible, primaryTarget)
			}
			return
		}

		recoveryOptions := []ui.SelectOption{
			{Label: "Retry failed dev streams now"},
			{Label: "Continue onboarding and fix later"},
		}
		choice, _, choiceErr := ui.Select("Some dev streams failed. What next?", recoveryOptions, 0)
		if choiceErr != nil || choice == 1 {
			for _, platform := range failed {
				ui.PrintDim("  Retry later: revyl build --platform %s", platform)
			}
			return
		}
		pending = failed
	}
}

func initRecipesUseEASBuild(cfg *initConfigDraft, platformKeys []string) bool {
	for _, platformKey := range platformKeys {
		if build.UsesEASBuild(cfg.Build.Recipes[platformKey].BuildCommands...) {
			return true
		}
	}
	return false
}

// ensureInitExpoDevClientScheme checks the URL scheme revyl dev opens the dev
// client with. Apps without expo-dev-client need none: revyl dev tells their
// Debug build where Metro is at launch.
func ensureInitExpoDevClientScheme(cwd string, cfg *initConfigDraft) error {
	if cfg == nil || !isExpoBuildSystem(cfg.Build.DetectedSystem.String()) || !build.HasExpoDevClient(cwd) {
		return nil
	}
	native, err := detectExpoNativeScheme(cwd)
	if err != nil {
		return err
	}
	expoCfg := cfg.HotReload.provider("expo")
	revylScheme := ""
	if expoCfg != nil {
		revylScheme = strings.TrimSpace(expoCfg.AppScheme)
	}
	if native.scheme != "" {
		if revylScheme != "" && revylScheme != native.scheme {
			return newExpoSchemeMismatchError(native.scheme, revylScheme)
		}
		if revylScheme == "" {
			if cfg.HotReload.Providers == nil {
				cfg.HotReload.Providers = make(map[string]*initProviderDraft)
			}
			if expoCfg == nil {
				expoCfg = &initProviderDraft{}
			}
			expoCfg.AppScheme = native.scheme
			expoCfg.UseExpPrefix = native.useExpPrefix
			cfg.HotReload.Providers["expo"] = expoCfg
			if strings.TrimSpace(cfg.HotReload.Default) == "" {
				cfg.HotReload.Default = "expo"
			}
			if native.useExpPrefix {
				ui.PrintDim("Detected generated Expo dev-client scheme %q from app.json slug; using it for this init run.", "exp+"+native.scheme)
			} else {
				ui.PrintDim("Detected Expo scheme %q from app.json; using it for this init run.", native.scheme)
			}
			return nil
		}
		if native.useExpPrefix && expoCfg != nil && !expoCfg.UseExpPrefix {
			expoCfg.UseExpPrefix = true
			ui.PrintDim("Detected generated Expo dev-client scheme %q; using its exp+ prefix for this init run.", "exp+"+native.scheme)
			return nil
		}
		return nil
	}
	if revylScheme != "" {
		if native.hasDynamicConfig {
			ui.PrintDim("Using Expo scheme %q detected for this init run; make sure app.config.js/ts exports the same scheme before building.", revylScheme)
		}
		return nil
	}
	return newMissingExpoSchemeError(native)
}

// recordBatchOutcome feeds wizardBuildResult slices into a firstBuildOutcome.
func recordBatchOutcome(outcome *firstBuildOutcome, results []wizardBuildResult) {
	if outcome == nil {
		return
	}
	for _, r := range results {
		if r.Err != nil {
			outcome.RecordFailure(r.Platform)
		} else {
			outcome.RecordSuccess(r.Platform)
		}
	}
}

// offerBuildRetry presents a retry/skip prompt after a build failure.
// Returns true when the user chose to retry, false to skip.
//
// Parameters:
//   - platform: The platform key whose build failed (for display)
//
// Returns:
//   - bool: True if user wants to retry the build immediately
func offerBuildRetry(platform string) bool {
	recoveryOptions := []ui.SelectOption{
		{Label: "Retry build now"},
		{Label: "Continue onboarding and fix later"},
	}
	choice, _, choiceErr := ui.Select(
		fmt.Sprintf("Build failed for %s. What next?", platform),
		recoveryOptions, 0,
	)
	if choiceErr != nil || choice == 1 {
		ui.PrintDim("  You can retry later: revyl build --platform %s", platform)
		return false
	}
	return true
}

func bestExpoDevPlatformForMobile(platforms []string, mobile string) string {
	mobile = strings.ToLower(strings.TrimSpace(mobile))
	if mobile != "ios" && mobile != "android" {
		return ""
	}

	keys := append([]string(nil), platforms...)
	sort.Strings(keys)

	type candidate struct {
		key  string
		rank int
	}
	candidates := make([]candidate, 0, len(keys))
	for _, key := range keys {
		lower := strings.ToLower(strings.TrimSpace(key))
		if mobilePlatformForBuildKey(lower) != mobile {
			continue
		}

		rank := 50
		switch {
		case lower == mobile+"-dev":
			rank = 0
		case lower == mobile+"-development":
			rank = 1
		case strings.Contains(lower, mobile) && isDevBuildPlatformKey(lower):
			rank = 2
		case lower == mobile:
			rank = 3
		case strings.Contains(lower, mobile):
			rank = 4
		}
		candidates = append(candidates, candidate{key: key, rank: rank})
	}
	if len(candidates) == 0 {
		return ""
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].rank != candidates[j].rank {
			return candidates[i].rank < candidates[j].rank
		}
		return candidates[i].key < candidates[j].key
	})

	return candidates[0].key
}

func defaultExpoDevBuildTargetsForHost(platforms []string, hostOS string) []string {
	if len(platforms) == 0 {
		return nil
	}

	preferredMobile := "android"
	if strings.EqualFold(hostOS, "darwin") {
		preferredMobile = "ios"
	}

	if preferred := bestExpoDevPlatformForMobile(platforms, preferredMobile); preferred != "" {
		return []string{preferred}
	}

	secondaryMobile := "ios"
	if preferredMobile == "ios" {
		secondaryMobile = "android"
	}
	if fallback := bestExpoDevPlatformForMobile(platforms, secondaryMobile); fallback != "" {
		return []string{fallback}
	}

	ordered := append([]string(nil), platforms...)
	sort.Strings(ordered)
	return []string{ordered[0]}
}

func defaultExpoDevBuildTargets(platforms []string) []string {
	return defaultExpoDevBuildTargetsForHost(platforms, runtime.GOOS)
}

func printExpoDeferredDevBuildHint(eligible []string, builtPlatform string) {
	currentMobile := mobilePlatformForBuildKey(builtPlatform)
	if currentMobile == "" {
		return
	}

	nextMobile := "ios"
	if currentMobile == "ios" {
		nextMobile = "android"
	}
	nextPlatformKey := bestExpoDevPlatformForMobile(eligible, nextMobile)
	if nextPlatformKey == "" {
		return
	}

	ui.Println()
	ui.PrintDim("Optional next: revyl build --platform %s", nextPlatformKey)
}

// ---------------------------------------------------------------------------
// React Native first-build helpers
// ---------------------------------------------------------------------------

// defaultRNBuildTargetForHost picks the preferred platform for a bare React
// Native first build based on the host OS. On macOS, iOS is preferred because
// simulator builds are fast; everywhere else Android wins.
//
// Parameters:
//   - platforms: sorted list of buildable platform keys
//   - hostOS: runtime.GOOS value
//
// Returns:
//   - string: the chosen platform key, or "" if none match
func defaultRNBuildTargetForHost(platforms []string, hostOS string) string {
	if len(platforms) == 0 {
		return ""
	}
	preferred := "android"
	if strings.EqualFold(hostOS, "darwin") {
		preferred = "ios"
	}
	for _, p := range platforms {
		if mobilePlatformForBuildKey(p) == preferred {
			return p
		}
	}
	secondary := "ios"
	if preferred == "ios" {
		secondary = "android"
	}
	for _, p := range platforms {
		if mobilePlatformForBuildKey(p) == secondary {
			return p
		}
	}
	return platforms[0]
}

// defaultRNBuildTarget wraps defaultRNBuildTargetForHost with runtime.GOOS.
func defaultRNBuildTarget(platforms []string) string {
	return defaultRNBuildTargetForHost(platforms, runtime.GOOS)
}

// rnPrerequisiteIssue describes a missing dependency that blocks a bare RN build.
type rnPrerequisiteIssue struct {
	// Short human-readable description of what is missing.
	Problem string
	// Shell command that will fix it (offered to user).
	BootstrapCmd string
}

// detectRNPrerequisiteIssues checks a React Native project directory for common
// missing prerequisites that would cause a build failure.
//
// Parameters:
//   - cwd: the project root directory
//   - platform: "ios" or "android"
//
// Returns:
//   - []rnPrerequisiteIssue: zero or more issues found, in bootstrap order
func detectRNPrerequisiteIssues(cwd, platform string) []rnPrerequisiteIssue {
	var issues []rnPrerequisiteIssue

	if !build.DirExists(filepath.Join(cwd, "node_modules")) {
		issues = append(issues, rnPrerequisiteIssue{
			Problem:      "node_modules/ is missing — JavaScript dependencies are not installed",
			BootstrapCmd: build.LocalJSInstallCommand(cwd),
		})
	}

	if platform == "ios" {
		iosDir := filepath.Join(cwd, "ios")
		hasPods := build.DirExists(filepath.Join(iosDir, "Pods"))
		if !hasPods && fileExists(filepath.Join(iosDir, "Podfile")) {
			cmd := "pod install"
			if fileExists(filepath.Join(cwd, "Gemfile")) {
				cmd = "bundle exec pod install"
			}
			issues = append(issues, rnPrerequisiteIssue{
				Problem:      "ios/Pods/ is missing — CocoaPods dependencies are not installed",
				BootstrapCmd: fmt.Sprintf("cd ios && %s", cmd),
			})
		}
	}

	return issues
}

// offerRNBootstrap presents detected prerequisite issues and optionally runs
// the bootstrap commands. Returns true when all bootstrap commands succeeded or
// none were needed.
//
// Parameters:
//   - cwd: project root directory
//   - platform: "ios" or "android"
//
// Returns:
//   - bool: true if the project is ready to build (issues fixed or none found)
func offerRNBootstrap(cwd, platform string) bool {
	issues := detectRNPrerequisiteIssues(cwd, platform)
	if len(issues) == 0 {
		return true
	}

	ui.Println()
	ui.PrintWarning("Missing prerequisites for %s build:", platform)
	for i, issue := range issues {
		ui.PrintDim("  %d. %s", i+1, issue.Problem)
	}
	ui.Println()

	options := []ui.SelectOption{
		{Label: "Install missing dependencies now", Value: "install", Description: "Runs the commands below to fix the issues"},
		{Label: "Skip and build anyway", Value: "skip"},
	}
	_, selection, err := ui.Select("What would you like to do?", options, 0)
	if err != nil || selection == "skip" {
		return true
	}

	allOK := true
	for _, issue := range issues {
		ui.PrintInfo("Running: %s", issue.BootstrapCmd)
		runner := build.NewRunner(cwd)
		runner.Interactive = true
		if runErr := runner.Run(issue.BootstrapCmd, func(line string) {
			ui.PrintDim("  %s", line)
		}); runErr != nil {
			ui.PrintWarning("  Failed: %v", runErr)
			allOK = false
		} else {
			ui.PrintSuccess("  Done")
		}
	}
	return allOK
}

// printRNDeferredBuildHint prints a hint for the other platform after a
// successful single-platform RN build.
//
// Parameters:
//   - eligible: list of all buildable platform keys
//   - builtPlatform: the key that was just built
func printRNDeferredBuildHint(eligible []string, builtPlatform string) {
	currentMobile := mobilePlatformForBuildKey(builtPlatform)
	if currentMobile == "" {
		return
	}
	nextMobile := "ios"
	if currentMobile == "ios" {
		nextMobile = "android"
	}
	for _, key := range eligible {
		if mobilePlatformForBuildKey(key) == nextMobile {
			ui.Println()
			ui.PrintDim("Optional next: revyl build --platform %s", key)
			return
		}
	}
}

// classifyRNBuildFailure inspects a build error and generates a concise
// likely-cause summary for bare React Native projects.
//
// Parameters:
//   - buildErr: the error returned by the build runner
//   - platform: "ios" or "android"
//   - cwd: the project root directory
//
// Returns:
//   - string: a human-readable explanation (empty if no known cause matched)
//   - string: a suggested fix command (empty if no specific fix is known)
func classifyRNBuildFailure(buildErr error, platform, cwd string) (string, string) {
	msg := buildErr.Error()

	if strings.Contains(msg, "node_modules") || strings.Contains(msg, "Cannot find module") {
		cmd := "npm install"
		if fileExists(filepath.Join(cwd, "yarn.lock")) {
			cmd = "yarn install"
		} else if fileExists(filepath.Join(cwd, "pnpm-lock.yaml")) {
			cmd = "pnpm install"
		}
		return "JavaScript dependencies are not installed (node_modules/ missing)", cmd
	}

	if platform == "android" {
		if strings.Contains(msg, "gradle-plugin") || strings.Contains(msg, "@react-native/gradle-plugin") {
			return "React Native Gradle plugin not found — run npm install first", "npm install"
		}
		if strings.Contains(msg, "gradlew") && strings.Contains(msg, "permission denied") {
			return "Gradle wrapper is not executable", "chmod +x android/gradlew"
		}
	}

	if platform == "ios" {
		if strings.Contains(msg, "Unable to find a target named") || strings.Contains(msg, "No such module") {
			return "CocoaPods dependencies may not be installed", "cd ios && pod install"
		}
	}

	return "", ""
}

func wizardFirstBuildReactNative(
	ctx context.Context,
	client *api.Client,
	cfg *initConfigDraft,
	configPath string,
	cwd string,
	platforms []string,
	outcome *firstBuildOutcome,
) {
	eligible := make([]string, 0, len(platforms))
	for _, platform := range platforms {
		platformCfg, ok := cfg.Build.Recipes[platform]
		if !ok {
			continue
		}
		if !isRunnableInitBuildRecipe(platformCfg) {
			ui.PrintDim("Skipping %s — build command/artifact path are not configured yet", platform)
			continue
		}
		if platformCfg.AppID == "" {
			mobPlatform := mobilePlatformForBuildKey(platform)
			if mobPlatform == "" {
				ui.PrintDim("Skipping %s — could not infer platform", platform)
				continue
			}
			ui.PrintWarning("No app linked for %s", platform)
			proceed, _ := ui.PromptConfirm(fmt.Sprintf("Create an app for %s now?", platform), true)
			if !proceed {
				ui.PrintDim("Skipping %s — run revyl build --platform %s later", platform, platform)
				continue
			}
			appID := createAppInteractive(ctx, client, cfg, mobPlatform)
			if appID == "" {
				continue
			}
			platformCfg.AppID = appID
			cfg.Build.Recipes[platform] = platformCfg
			if err := writeInitProjectConfig(configPath, cfg); err != nil {
				ui.PrintWarning("Could not persist app link: %v", err)
				return
			}
		}
		eligible = append(eligible, platform)
	}

	if len(eligible) == 0 {
		ui.PrintDim("No React Native platforms are ready to build yet")
		return
	}

	defaultTarget := defaultRNBuildTarget(eligible)

	iosTarget := ""
	androidTarget := ""
	for _, key := range eligible {
		switch mobilePlatformForBuildKey(key) {
		case "ios":
			if iosTarget == "" {
				iosTarget = key
			}
		case "android":
			if androidTarget == "" {
				androidTarget = key
			}
		}
	}

	options := []ui.SelectOption{
		{
			Label:       fmt.Sprintf("Build and upload fastest platform (%s)", defaultTarget),
			Value:       "default",
			Description: "Builds one platform so you can start testing quickly",
		},
	}
	if iosTarget != "" && iosTarget != defaultTarget {
		options = append(options, ui.SelectOption{
			Label:       fmt.Sprintf("Build and upload iOS only (%s)", iosTarget),
			Value:       "ios",
			Description: "Builds an iOS simulator .app via xcodebuild",
		})
	}
	if androidTarget != "" && androidTarget != defaultTarget {
		options = append(options, ui.SelectOption{
			Label:       fmt.Sprintf("Build and upload Android only (%s)", androidTarget),
			Value:       "android",
			Description: "Builds a debug APK via Gradle",
		})
	}
	if iosTarget != "" && androidTarget != "" {
		options = append(options, ui.SelectOption{
			Label:       "Build and upload both platforms",
			Value:       "both",
			Description: "Builds iOS and Android sequentially — takes longer but covers both",
		})
	}
	options = append(options,
		ui.SelectOption{
			Label:       "Upload existing artifact(s)",
			Value:       "upload",
			Description: "Skip building — upload a .app/.apk you already have on disk",
		},
		ui.SelectOption{
			Label:       "Skip for now",
			Value:       "skip",
			Description: "Continue without a build; run revyl build later",
		},
	)

	_, selection, err := ui.Select("How would you like to handle the first build?", options, 0)
	if err != nil || selection == "skip" {
		for _, platform := range eligible {
			ui.PrintDim("  Run later: revyl build --platform %s", platform)
		}
		return
	}

	if selection == "upload" {
		wizardFirstBuildSequential(ctx, client, cfg, configPath, cwd, eligible, outcome)
		return
	}

	var selected []string
	switch selection {
	case "default":
		selected = []string{defaultTarget}
	case "ios":
		if iosTarget != "" {
			selected = []string{iosTarget}
		}
	case "android":
		if androidTarget != "" {
			selected = []string{androidTarget}
		}
	case "both":
		if iosTarget != "" {
			selected = append(selected, iosTarget)
		}
		if androidTarget != "" {
			selected = append(selected, androidTarget)
		}
	}
	if len(selected) == 0 {
		ui.PrintDim("No platforms selected")
		return
	}

	for _, platform := range selected {
		platformCfg := cfg.Build.Recipes[platform]
		mobile := mobilePlatformForBuildKey(platform)

		offerRNBootstrap(cwd, mobile)

		for {
			buildCommand := platformCfg.primaryBuildCommand()
			ui.PrintInfo("Building with: %s", buildCommand)
			ui.Println()

			startTime := time.Now()
			runner := build.NewRunner(cwd)
			runner.Interactive = true

			buildErr := runner.Run(buildCommand, func(line string) {
				ui.PrintDim("  %s", line)
			})

			buildDuration := time.Since(startTime)

			if buildErr != nil {
				ui.Println()
				ui.PrintWarning("Build failed for %s", platform)

				cause, fix := classifyRNBuildFailure(buildErr, mobile, cwd)
				if cause != "" {
					ui.Println()
					ui.PrintInfo("Likely cause: %s", cause)
					if fix != "" {
						ui.PrintDim("  Fix: %s", fix)
					}
				}

				if offerBuildRetry(platform) {
					continue
				}
				outcome.RecordFailure(platform)
				break
			}

			ui.Println()
			ui.PrintSuccess("Build completed in %s", buildDuration.Round(time.Second))

			artifactPath, resolveErr := build.ResolveArtifactPath(cwd, platformCfg.OutputPath)
			if resolveErr != nil {
				ui.PrintWarning("Artifact not found at %s", platformCfg.OutputPath)
				customPath, customErr := ui.Prompt(fmt.Sprintf("Enter path to %s artifact (or press Enter to skip):", platform))
				if customErr != nil || customPath == "" {
					outcome.RecordFailure(platform)
					break
				}
				artifactPath, resolveErr = build.ResolveArtifactPath(cwd, customPath)
				if resolveErr != nil {
					ui.PrintWarning("Artifact not found: %s", customPath)
					outcome.RecordFailure(platform)
					break
				}
			}

			if build.IsAppBundle(artifactPath) {
				ui.StartSpinner("Zipping .app bundle...")
				zipPath, zipErr := build.ZipAppBundle(artifactPath)
				ui.StopSpinner()
				if zipErr != nil {
					ui.PrintWarning("Failed to zip .app bundle: %v", zipErr)
					outcome.RecordFailure(platform)
					break
				}
				defer os.Remove(zipPath)
				artifactPath = zipPath
				ui.PrintSuccess("Created: %s", filepath.Base(zipPath))
			}

			metadata := build.CollectMetadata(cwd, buildCommand, platform, buildDuration)
			versionStr := build.GenerateVersionString()

			ui.Println()
			ui.PrintInfo("Uploading: %s", filepath.Base(artifactPath))
			ui.PrintInfo("Build Version: %s", versionStr)
			ui.Println()

			ui.StartSpinner("Uploading artifact...")
			result, uploadErr := client.UploadBuild(ctx, &api.UploadBuildRequest{
				BranchName:    cfg.uploadBranch.name,
				GitBranchName: cfg.uploadBranch.contextName,
				AppID:         platformCfg.AppID,
				Version:       versionStr,
				FilePath:      artifactPath,
				Metadata:      metadata,
			})
			ui.StopSpinner()

			if uploadErr != nil {
				ui.PrintWarning("Upload failed for %s: %v", platform, uploadErr)
				outcome.RecordFailure(platform)
				break
			}

			outcome.RecordSuccess(platform)
			ui.Println()
			ui.PrintSuccess("Upload complete!")
			ui.PrintKeyValue("App:", platformCfg.AppID)
			ui.PrintKeyValue("Build Version:", result.Version)
			printInitUploadBranch(ctx, client, platformCfg.AppID, result)
			if result.VersionID != "" {
				ui.PrintKeyValue("Build ID:", result.VersionID)
			}
			break
		}
	}

	if len(selected) == 1 {
		printRNDeferredBuildHint(eligible, selected[0])
	}
}

func wizardFirstBuildSequential(
	ctx context.Context,
	client *api.Client,
	cfg *initConfigDraft,
	configPath string,
	cwd string,
	platforms []string,
	outcome *firstBuildOutcome,
) {
	for _, platform := range platforms {
		platformCfg, ok := cfg.Build.Recipes[platform]
		if !ok {
			continue
		}
		if !isRunnableInitBuildRecipe(platformCfg) {
			ui.PrintDim("Skipping %s — build command/artifact path are not configured yet", platform)
			continue
		}
		buildCommand := platformCfg.primaryBuildCommand()
		if normalized, changed := normalizeExpoBuildCommand(cfg.Build.DetectedSystem.String(), platformCfg.primaryBuildCommand()); changed {
			buildCommand = normalized
			platformCfg.setPrimaryBuildCommand(normalized)
			cfg.Build.Recipes[platform] = platformCfg
			if err := writeInitProjectConfig(configPath, cfg); err != nil {
				ui.PrintWarning("Could not persist normalized build command: %v", err)
				return
			}
			ui.PrintDim("Updated %s build command to use npx eas", platform)
		}

		// Check prerequisite: app ID must be set from Step 3.
		if platformCfg.AppID == "" {
			mobPlatform := mobilePlatformForBuildKey(platform)
			if mobPlatform == "" {
				ui.PrintDim("Skipping %s — could not infer platform", platform)
				continue
			}
			ui.PrintWarning("No app linked for %s", platform)
			proceed, _ := ui.PromptConfirm(fmt.Sprintf("Create an app for %s now?", platform), true)
			if !proceed {
				ui.PrintDim("Skipping %s — run revyl build --platform %s later", platform, platform)
				continue
			}
			appID := createAppInteractive(ctx, client, cfg, mobPlatform)
			if appID == "" {
				continue
			}
			platformCfg.AppID = appID
			cfg.Build.Recipes[platform] = platformCfg
			if err := writeInitProjectConfig(configPath, cfg); err != nil {
				ui.PrintWarning("Could not persist app link: %v", err)
				return
			}
		}

		// Check prerequisite: artifact path must be configured.
		if platformCfg.OutputPath == "" {
			ui.PrintDim("Skipping %s — no artifact path configured in .revyl/config.yaml", platform)
			continue
		}

		// Ask user what to do for this platform.
		buildOptions := []ui.SelectOption{
			{Label: "Build and upload"},
			{Label: "Upload existing artifact"},
			{Label: "Skip"},
		}
		idx, _, promptErr := ui.Select(fmt.Sprintf("What would you like to do for %s?", platform), buildOptions, 0)
		if promptErr != nil || idx == 2 {
			ui.PrintDim("  Run later: revyl build --platform %s", platform)
			continue
		}
		skipBuild := idx == 1

		sequentialBuildAndUpload(ctx, client, cfg, cwd, platform, platformCfg, buildCommand, skipBuild, outcome)
	}
}

// sequentialBuildAndUpload runs a single-platform build+upload cycle with an
// inline retry loop on build failure. Extracted from wizardFirstBuildSequential
// so each platform gets its own retry affordance.
func sequentialBuildAndUpload(
	ctx context.Context,
	client *api.Client,
	cfg *initConfigDraft,
	cwd string,
	platform string,
	platformCfg initBuildRecipeDraft,
	buildCommand string,
	skipBuild bool,
	outcome *firstBuildOutcome,
) {
	for {
		var buildDuration time.Duration
		if !skipBuild {
			ui.PrintInfo("Building with: %s", buildCommand)
			ui.Println()

			startTime := time.Now()
			runner := build.NewRunner(cwd)
			runner.Interactive = true

			buildErr := runner.Run(buildCommand, func(line string) {
				ui.PrintDim("  %s", line)
			})

			buildDuration = time.Since(startTime)

			if buildErr != nil {
				ui.Println()
				ui.PrintWarning("Build failed for %s: %v", platform, buildErr)
				var toolErr *build.BuildToolError
				if errors.As(buildErr, &toolErr) {
					ui.Println()
					ui.PrintInfo("How to fix:")
					ui.Println()
					for _, line := range strings.Split(strings.TrimSpace(toolErr.Guidance), "\n") {
						ui.PrintDim("  %s", line)
					}
				}

				if strings.Contains(platformCfg.primaryBuildCommand(), "eas build") && !strings.Contains(platformCfg.primaryBuildCommand(), "npx eas") {
					ui.Println()
					ui.PrintInfo("Tip: use npx to avoid requiring global EAS CLI:")
					ui.PrintDim("  npx --yes eas-cli build ...")
					ui.PrintDim("  revyl build --platform %s", platform)
				}

				if offerBuildRetry(platform) {
					continue
				}
				outcome.RecordFailure(platform)
				return
			}

			ui.Println()
			ui.PrintSuccess("Build completed in %s", buildDuration.Round(time.Second))
		} else {
			ui.PrintInfo("Skipping build step — uploading existing artifact")
		}

		// Resolve artifact path.
		artifactPath, resolveErr := build.ResolveArtifactPath(cwd, platformCfg.OutputPath)
		if resolveErr != nil {
			ui.PrintWarning("Artifact not found at default location: %s", platformCfg.OutputPath)
			customPath, customErr := ui.Prompt(fmt.Sprintf("Enter path to %s artifact (or press Enter to skip):", platform))
			if customErr != nil || customPath == "" {
				outcome.RecordFailure(platform)
				return
			}
			artifactPath, resolveErr = build.ResolveArtifactPath(cwd, customPath)
			if resolveErr != nil {
				ui.PrintWarning("Artifact not found: %s", customPath)
				outcome.RecordFailure(platform)
				return
			}
		}

		if build.IsTarGz(artifactPath) {
			ui.StartSpinner("Extracting .app from archive...")
			zipPath, extractErr := build.ExtractAppFromTarGz(artifactPath)
			ui.StopSpinner()
			if extractErr != nil {
				ui.PrintWarning("Failed to extract .app from archive: %v", extractErr)
				outcome.RecordFailure(platform)
				return
			}
			defer os.Remove(zipPath)
			artifactPath = zipPath
			ui.PrintSuccess("Converted to: %s", filepath.Base(zipPath))
		} else if build.IsAppBundle(artifactPath) {
			ui.StartSpinner("Zipping .app bundle...")
			zipPath, zipErr := build.ZipAppBundle(artifactPath)
			ui.StopSpinner()
			if zipErr != nil {
				ui.PrintWarning("Failed to zip .app bundle: %v", zipErr)
				outcome.RecordFailure(platform)
				return
			}
			defer os.Remove(zipPath)
			artifactPath = zipPath
			ui.PrintSuccess("Created: %s", filepath.Base(zipPath))
		}

		// Collect build metadata and generate version.
		metadata := build.CollectMetadata(cwd, buildCommand, platform, buildDuration)
		versionStr := build.GenerateVersionString()

		ui.Println()
		ui.PrintInfo("Uploading: %s", filepath.Base(artifactPath))
		ui.PrintInfo("Build Version: %s", versionStr)
		ui.Println()

		ui.StartSpinner("Uploading artifact...")
		result, uploadErr := client.UploadBuild(ctx, &api.UploadBuildRequest{
			BranchName:    cfg.uploadBranch.name,
			GitBranchName: cfg.uploadBranch.contextName,
			AppID:         platformCfg.AppID,
			Version:       versionStr,
			FilePath:      artifactPath,
			Metadata:      metadata,
		})
		ui.StopSpinner()

		if uploadErr != nil {
			ui.PrintWarning("Upload failed for %s: %v", platform, uploadErr)
			var apiErr *api.APIError
			if errors.As(uploadErr, &apiErr) {
				if apiErr.StatusCode == 401 && auth.EnvironmentAPIKeyValue() != "" {
					ui.PrintDim("  REVYL_API_KEY env var is set — it may point to the wrong org or be revoked.")
					ui.PrintDim("  Try: unset REVYL_API_KEY && revyl auth login")
				} else if apiErr.StatusCode == 404 && strings.Contains(apiErr.Detail, "App not found") {
					ui.PrintDim("  If it's in none of them, run 'revyl init --force' to rebind.")
				}
			}
			outcome.RecordFailure(platform)
			return
		}

		outcome.RecordSuccess(platform)
		ui.Println()
		ui.PrintSuccess("Upload complete!")
		ui.PrintKeyValue("App:", platformCfg.AppID)
		ui.PrintKeyValue("Build Version:", result.Version)
		printInitUploadBranch(ctx, client, platformCfg.AppID, result)
		if result.VersionID != "" {
			ui.PrintKeyValue("Build ID:", result.VersionID)
		}
		return
	}
}

func collectWizardUploadArtifacts(cwd string, cfg *initConfigDraft, platforms []string) (map[string]string, []wizardBuildResult) {
	artifactPaths := make(map[string]string, len(platforms))
	prepResults := make([]wizardBuildResult, 0, len(platforms))

	for _, platform := range platforms {
		platformCfg, ok := cfg.Build.Recipes[platform]
		if !ok {
			prepResults = append(prepResults, wizardBuildResult{
				Platform:   platform,
				Err:        fmt.Errorf("platform %s is not configured", platform),
				RetryLater: fmt.Sprintf("revyl build --platform %s", platform),
			})
			continue
		}

		artifactPath, err := build.ResolveArtifactPath(cwd, platformCfg.OutputPath)
		if err != nil {
			ui.PrintWarning("Artifact not found for %s at %s", platform, platformCfg.OutputPath)
			customPath, promptErr := ui.Prompt(fmt.Sprintf("Enter path to %s artifact (or press Enter to skip):", platform))
			if promptErr != nil || strings.TrimSpace(customPath) == "" {
				prepResults = append(prepResults, wizardBuildResult{
					Platform:   platform,
					Err:        fmt.Errorf("artifact path not provided"),
					RetryLater: fmt.Sprintf("revyl build upload --file <artifact-path> --platform %s", platform),
				})
				continue
			}

			artifactPath, err = build.ResolveArtifactPath(cwd, customPath)
			if err != nil {
				ui.PrintWarning("Artifact not found: %s", customPath)
				prepResults = append(prepResults, wizardBuildResult{
					Platform:   platform,
					Err:        fmt.Errorf("artifact not found: %s", customPath),
					RetryLater: fmt.Sprintf("revyl build upload --file <artifact-path> --platform %s", platform),
				})
				continue
			}
		}

		artifactPaths[platform] = artifactPath
	}

	return artifactPaths, prepResults
}

func runWizardBuildBatch(
	ctx context.Context,
	client *api.Client,
	cfg *initConfigDraft,
	cwd string,
	platforms []string,
	skipBuild bool,
	artifactPaths map[string]string,
) []wizardBuildResult {
	if len(platforms) == 0 {
		return nil
	}

	type indexedResult struct {
		index  int
		result wizardBuildResult
	}

	resultsCh := make(chan indexedResult, len(platforms))
	var wg sync.WaitGroup
	var outputMu sync.Mutex

	for i, platform := range platforms {
		platformCfg, ok := cfg.Build.Recipes[platform]
		if !ok {
			resultsCh <- indexedResult{
				index: i,
				result: wizardBuildResult{
					Platform:   platform,
					Err:        fmt.Errorf("platform %s is not configured", platform),
					RetryLater: fmt.Sprintf("revyl build --platform %s", platform),
				},
			}
			continue
		}

		providedArtifactPath := ""
		if artifactPaths != nil {
			providedArtifactPath = strings.TrimSpace(artifactPaths[platform])
		}

		wg.Add(1)
		go func(resultIndex int, platform string, platformCfg initBuildRecipeDraft, artifactPath string) {
			defer wg.Done()
			resultsCh <- indexedResult{
				index:  resultIndex,
				result: runWizardBuildForPlatform(ctx, client, cwd, platform, platformCfg, skipBuild, artifactPath, cfg.uploadBranch, &outputMu),
			}
		}(i, platform, platformCfg, providedArtifactPath)
	}

	go func() {
		wg.Wait()
		close(resultsCh)
	}()

	ordered := make([]wizardBuildResult, len(platforms))
	for item := range resultsCh {
		ordered[item.index] = item.result
	}

	return ordered
}

func runWizardBuildForPlatform(
	ctx context.Context,
	client *api.Client,
	cwd string,
	platform string,
	platformCfg initBuildRecipeDraft,
	skipBuild bool,
	preResolvedArtifactPath string,
	branchSelection initUploadBranchSelection,
	outputMu *sync.Mutex,
) wizardBuildResult {
	result := wizardBuildResult{
		Platform:   platform,
		AppID:      strings.TrimSpace(platformCfg.AppID),
		RetryLater: fmt.Sprintf("revyl build --platform %s", platform),
	}

	if result.AppID == "" {
		result.Err = fmt.Errorf("no app linked for %s", platform)
		return result
	}

	buildCommand := strings.TrimSpace(platformCfg.primaryBuildCommand())
	var buildDuration time.Duration
	if !skipBuild {
		if buildCommand == "" {
			result.Err = fmt.Errorf("no build command configured for %s", platform)
			return result
		}

		outputMu.Lock()
		ui.PrintInfo("[%s] Building with: %s", platform, buildCommand)
		outputMu.Unlock()

		startTime := time.Now()
		runner := build.NewRunner(cwd)
		runner.Interactive = true
		err := runner.Run(buildCommand, func(line string) {
			outputMu.Lock()
			ui.PrintDim("  [%s] %s", platform, line)
			outputMu.Unlock()
		})
		buildDuration = time.Since(startTime)

		if err != nil {
			result.Err = err
			return result
		}

		outputMu.Lock()
		ui.PrintSuccess("[%s] Build completed in %s", platform, buildDuration.Round(time.Second))
		outputMu.Unlock()
	}

	artifactPath := strings.TrimSpace(preResolvedArtifactPath)
	if artifactPath == "" {
		resolved, err := build.ResolveArtifactPath(cwd, platformCfg.OutputPath)
		if err != nil {
			result.Err = fmt.Errorf("artifact not found for %s: %w", platform, err)
			return result
		}
		artifactPath = resolved
	}

	if build.IsTarGz(artifactPath) {
		outputMu.Lock()
		ui.PrintInfo("[%s] Extracting .app from archive...", platform)
		outputMu.Unlock()
		zipPath, err := build.ExtractAppFromTarGz(artifactPath)
		if err != nil {
			result.Err = fmt.Errorf("failed to extract .app from archive: %w", err)
			return result
		}
		defer os.Remove(zipPath)
		artifactPath = zipPath
		outputMu.Lock()
		ui.PrintSuccess("[%s] Converted to: %s", platform, filepath.Base(zipPath))
		outputMu.Unlock()
	} else if build.IsAppBundle(artifactPath) {
		outputMu.Lock()
		ui.PrintInfo("[%s] Zipping .app bundle...", platform)
		outputMu.Unlock()
		zipPath, err := build.ZipAppBundle(artifactPath)
		if err != nil {
			result.Err = fmt.Errorf("failed to zip .app bundle: %w", err)
			return result
		}
		defer os.Remove(zipPath)
		artifactPath = zipPath
		outputMu.Lock()
		ui.PrintSuccess("[%s] Created: %s", platform, filepath.Base(zipPath))
		outputMu.Unlock()
	}

	versionStr := build.GenerateVersionString()
	metadata := build.CollectMetadata(cwd, buildCommand, platform, buildDuration)

	outputMu.Lock()
	ui.PrintInfo("[%s] Uploading: %s", platform, filepath.Base(artifactPath))
	ui.PrintInfo("[%s] Build Version: %s", platform, versionStr)
	outputMu.Unlock()

	uploadResult, err := client.UploadBuild(ctx, &api.UploadBuildRequest{
		BranchName:    branchSelection.name,
		GitBranchName: branchSelection.contextName,
		AppID:         result.AppID,
		Version:       versionStr,
		FilePath:      artifactPath,
		Metadata:      metadata,
	})
	if err != nil {
		result.Err = fmt.Errorf("upload failed: %w", err)
		return result
	}

	result.Version = uploadResult.Version
	result.VersionID = uploadResult.VersionID
	result.BranchName = uploadResult.BranchName
	if result.BranchName != "" {
		result.BranchSummary, result.BranchSummaryErr = uploadedBuildBranchSummary(ctx, client, uploadedBuild{
			AppID: result.AppID, BranchID: uploadResult.BranchID, BranchName: uploadResult.BranchName,
			BuildID: uploadResult.VersionID, BuildVersion: uploadResult.Version,
		})
	}
	return result
}

func orderWizardBuildResults(results []wizardBuildResult, order []string) []wizardBuildResult {
	if len(results) == 0 || len(order) == 0 {
		return results
	}

	byPlatform := make(map[string]wizardBuildResult, len(results))
	for _, result := range results {
		byPlatform[result.Platform] = result
	}

	ordered := make([]wizardBuildResult, 0, len(results))
	for _, platform := range order {
		if result, ok := byPlatform[platform]; ok {
			ordered = append(ordered, result)
			delete(byPlatform, platform)
		}
	}
	if len(byPlatform) > 0 {
		remaining := make([]string, 0, len(byPlatform))
		for platform := range byPlatform {
			remaining = append(remaining, platform)
		}
		sort.Strings(remaining)
		for _, platform := range remaining {
			ordered = append(ordered, byPlatform[platform])
		}
	}

	return ordered
}

// printInitUploadBranch prints the branch an init upload landed on and which
// build a plain run on it uses; init uploads never change a branch's pin.
func printInitUploadBranch(ctx context.Context, client *api.Client, appID string, result *api.UploadBuildResponse) {
	reportUploadedBuildBranch(ctx, client, uploadedBuild{
		AppID: appID, BranchID: result.BranchID, BranchName: result.BranchName,
		BuildID: result.VersionID, BuildVersion: result.Version,
	}, func(summary string) { ui.PrintKeyValue("Branch:", summary) })
}

func printWizardBuildResults(results []wizardBuildResult) []string {
	ui.Println()
	ui.PrintInfo("Dev stream build results:")
	ui.Println()

	failed := make([]string, 0)
	for _, result := range results {
		if result.Err != nil {
			ui.PrintWarning("[%s] Failed: %v", result.Platform, result.Err)

			var apiErr *api.APIError
			if errors.As(result.Err, &apiErr) {
				if apiErr.StatusCode == 401 {
					if auth.EnvironmentAPIKeyValue() != "" {
						ui.PrintDim("  REVYL_API_KEY env var is set — it may point to the wrong org or be revoked.")
						ui.PrintDim("  Try: unset REVYL_API_KEY && revyl auth login")
					}
				} else if apiErr.StatusCode == 404 && strings.Contains(apiErr.Detail, "App not found") {
					ui.PrintDim("  If it's in none of them, run 'revyl init --force' to rebind apps to this organization.")
				}
			}

			var toolErr *build.BuildToolError
			if errors.As(result.Err, &toolErr) {
				ui.PrintInfo("  Fix suggestion:")
				for _, line := range strings.Split(strings.TrimSpace(toolErr.Guidance), "\n") {
					ui.PrintDim("    %s", line)
				}
			}
			if result.RetryLater != "" {
				ui.PrintDim("  %s", result.RetryLater)
			}
			failed = append(failed, result.Platform)
			continue
		}

		ui.PrintSuccess("[%s] Upload complete", result.Platform)
		if result.BranchSummary != "" {
			ui.PrintInfo("  Branch: %s", result.BranchSummary)
		}
		if result.BranchSummaryErr != nil {
			ui.PrintWarning("Couldn't check which build runs on %s: %v", result.BranchName, result.BranchSummaryErr)
		}
		if result.AppID != "" {
			ui.PrintInfo("  App: %s", result.AppID)
		}
		if result.Version != "" {
			ui.PrintInfo("  Build Version: %s", result.Version)
		}
		if result.VersionID != "" {
			ui.PrintInfo("  Build ID: %s", result.VersionID)
		}
	}

	return failed
}

// ---------------------------------------------------------------------------
// Step 6: Create First Test
// ---------------------------------------------------------------------------

// wizardLaunchDevice launches an interactive device session via `revyl dev`.
func wizardLaunchDevice(ctx context.Context, cfg *initConfigDraft, devMode bool) {
	platforms := linkedRuntimePlatforms(cfg)
	if len(platforms) == 0 {
		ui.PrintWarning("No platforms with linked apps available for a live session")
		ui.PrintDim("Link an app first: revyl init --force")
		return
	}

	platform := platforms[0]
	if len(platforms) > 1 {
		idx, err := ui.PromptSelect("Select platform:", platforms)
		if err != nil {
			ui.PrintWarning("Selection error: %v", err)
			return
		}
		platform = platforms[idx]
	}

	// Build the command args
	args := []string{"dev", "--platform", platform}
	if devMode {
		args = append(args, "--dev")
	}

	ui.PrintInfo("Running: revyl %s", strings.Join(args, " "))
	ui.Println()

	exe, err := os.Executable()
	if err != nil {
		ui.PrintWarning("Could not find revyl binary: %v", err)
		ui.PrintInfo("Run manually: revyl %s", strings.Join(args, " "))
		return
	}

	// Replace the current process with `revyl dev`
	env, releaseAPIKey, err := auth.ExecEnvironmentWithAPIKey(os.Environ())
	if err != nil {
		ui.PrintWarning("Could not pass the Revyl API key to the device session: %v", err)
		ui.PrintInfo("Run manually: revyl %s", strings.Join(args, " "))
		return
	}
	if err := syscall.Exec(exe, append([]string{"revyl"}, args...), env); err != nil {
		releaseAPIKey()
		ui.PrintWarning("Could not launch device session: %v", err)
		ui.PrintInfo("Run manually: revyl %s", strings.Join(args, " "))
	}
}

// wizardCreateTest offers to create a test, saves it in the config, and opens
// it in the browser. Returns the created test ID and name (both empty if
// skipped/failed).
func wizardCreateTest(
	ctx context.Context,
	client *api.Client,
	cfg *initConfigDraft,
	configPath string,
	devMode bool,
	userInfo *api.ValidateAPIKeyResponse,
) (string, string) {
	proceed, err := ui.PromptConfirm("Create your first test?", true)
	if err != nil || !proceed {
		ui.PrintDim("Skipped test creation")
		return "", ""
	}

	// Prompt for test name.
	testName, err := ui.Prompt("Test name [login]:")
	if err != nil {
		ui.PrintWarning("Input error: %v", err)
		return "", ""
	}
	if testName == "" {
		testName = "login"
	}

	// Select runtime platform (ios/android) from configured build keys.
	platforms := selectableRuntimePlatforms(cfg)
	var platform string

	switch len(platforms) {
	case 0:
		// No platforms detected; ask the user directly.
		idx, err := ui.PromptSelect("Select platform:", []string{"ios", "android"})
		if err != nil {
			ui.PrintWarning("Selection error: %v", err)
			return "", ""
		}
		if idx == 0 {
			platform = "ios"
		} else {
			platform = "android"
		}
	case 1:
		platform = platforms[0]
		ui.PrintDim("Using platform: %s", platform)
	default:
		idx, err := ui.PromptSelect("Select platform:", platforms)
		if err != nil {
			ui.PrintWarning("Selection error: %v", err)
			return "", ""
		}
		platform = platforms[idx]
	}

	appID := resolveAppIDForRuntimePlatform(cfg, platform)

	// Create the test (with retry loop for conflict resolution).
	for {
		ui.StartSpinner("Creating test...")
		resp, err := client.CreateTest(ctx, &api.CreateTestRequest{
			Name:     testName,
			Platform: platform,
			Tasks:    []interface{}{}, // empty tasks — user will add later
			AppID:    appID,
		})
		ui.StopSpinner()

		if err != nil {
			// Detect conflict: 409 from backend, 500 wrapping "already exists",
			// or raw error string containing "already exists" (fallback).
			isConflict := false
			var apiErr *api.APIError
			if errors.As(err, &apiErr) {
				isConflict = apiErr.IsConflict() ||
					(apiErr.StatusCode == 500 && strings.Contains(apiErr.Error(), "already exists"))
			}
			if !isConflict {
				isConflict = strings.Contains(err.Error(), "already exists")
			}

			if isConflict {
				ui.PrintWarning("A test named \"%s\" already exists.", testName)
				conflictOptions := []ui.SelectOption{
					{Label: "Link to existing test"},
					{Label: "Rename and create new"},
					{Label: "Skip"},
				}
				idx, _, selErr := ui.Select("What would you like to do?", conflictOptions, 0)
				if selErr != nil || idx == 2 {
					ui.PrintDim("Skipped test creation")
					return "", ""
				}

				if idx == 0 {
					// Link to existing test by looking it up by name.
					listResp, listErr := client.ListOrgTests(ctx, 100, 0)
					if listErr == nil {
						for _, t := range listResp.Tests {
							if t.Name == testName {
								ui.PrintSuccess("Linked to existing test \"%s\" (id: %s)", t.Name, t.ID)
								testsDir := filepath.Join(filepath.Dir(configPath), "tests")
								if mkErr := os.MkdirAll(testsDir, 0755); mkErr == nil {
									_, _ = config.LinkLocalTestToRemote(filepath.Join(testsDir, testName+".yaml"), t.ID)
								}
								syncInitTestYAML(ctx, client, cfg, testName)
								return t.ID, testName
							}
						}
					}
					ui.PrintWarning("Could not find existing test \"%s\"", testName)
					return "", ""
				}

				if idx == 1 {
					// Rename: prompt for a new name and retry.
					newName, promptErr := ui.Prompt(fmt.Sprintf("New test name [%s]:", testName))
					if promptErr != nil {
						ui.PrintWarning("Input error: %v", promptErr)
						return "", ""
					}
					if newName == "" {
						ui.PrintDim("No name entered, skipping test creation")
						return "", ""
					}
					testName = newName
					continue // retry with new name
				}
			}

			ui.PrintWarning("Failed to create test: %v", err)
			return "", ""
		}

		ui.PrintSuccess("Created test \"%s\" (id: %s)", testName, resp.ID)

		// Save local YAML file
		testsDir := filepath.Join(filepath.Dir(configPath), "tests")
		if mkErr := os.MkdirAll(testsDir, 0755); mkErr == nil {
			_, _ = config.LinkLocalTestToRemote(filepath.Join(testsDir, testName+".yaml"), resp.ID)
		}
		syncInitTestYAML(ctx, client, cfg, testName)

		// Open in browser.
		appURL := config.GetAppURL(devMode)
		testURL := fmt.Sprintf(
			"%s/tests/execute?testUid=%s",
			appURL,
			url.QueryEscape(resp.ID),
		)
		if openErr := ui.OpenBrowser(testURL); openErr == nil {
			ui.PrintDim("Opened in browser: %s", testURL)
		} else {
			ui.PrintDim("View your test: %s", testURL)
		}

		return resp.ID, testName
	}
}

// ---------------------------------------------------------------------------
// Step 4: Dev Loop
// ---------------------------------------------------------------------------

// printBuildSystemHints prints stack-specific onboarding context after detection.
// Helps users understand what Revyl detected and what the next steps are for
// non-standard build systems like Bazel and KMP.
//
// Parameters:
//   - system: The detected build system type
func printBuildSystemHints(detected *build.DetectedBuild) {
	if detected == nil {
		return
	}

	switch detected.System {
	case build.SystemBazel:
		if hasConcreteBuildPlatforms(detected.Platforms) {
			var concreteNames []string
			for name, p := range detected.Platforms {
				if strings.TrimSpace(p.Command) != "" && strings.TrimSpace(p.Output) != "" {
					concreteNames = append(concreteNames, name)
				}
			}
			sort.Strings(concreteNames)
			ui.Println()
			if len(concreteNames) >= 2 {
				ui.PrintDim("  Bazel workspace detected with concrete %s targets.", strings.Join(concreteNames, " and "))
			} else {
				missing := "iOS"
				if concreteNames[0] == "ios" {
					missing = "Android"
				}
				ui.PrintDim("  Bazel workspace detected with a concrete %s target.", concreteNames[0])
				ui.PrintDim("  Configure a separate %s-oriented Revyl project if this workspace has a native %s app too.", missing, missing)
			}
			return
		}
		ui.Println()
		ui.PrintDim("  Revyl detected a Bazel workspace but cannot infer build targets automatically.")
		ui.PrintDim("  Configure a platform-oriented build.framework and named build.profiles recipe")
		ui.PrintDim("  with your Bazel build command and output artifact path.")
		ui.PrintDim("  Example: bazel build //ios:MyApp -c dbg")
	case build.SystemKMP:
		ui.Println()
		ui.PrintDim("  Kotlin Multiplatform detected: shared KMP logic compiles into native iOS/Android binaries.")
		ui.PrintDim("  The dev loop uses native build commands (Xcode for iOS, Gradle for Android) underneath.")
		ui.PrintDim("  No separate KMP hot reload runtime is needed.")
	}
}

func hasConcreteBuildPlatforms(platforms map[string]build.BuildPlatform) bool {
	for _, platform := range platforms {
		if strings.TrimSpace(platform.Command) != "" && strings.TrimSpace(platform.Output) != "" {
			return true
		}
	}
	return false
}

type nestedAppHint struct {
	RelativePath string
	System       build.BuildSystem
}

// maxNestedAppHints caps how many apps below the current folder init suggests.
const maxNestedAppHints = 3

// reportNoAppDetected explains that init found no app in cwd and suggests the
// folders below it that hold one, each with the command that sets it up. When
// it finds one and setUpHere is false, it returns an error so init writes no
// config here; with no app anywhere below, init writes a config without build
// profiles, which Web projects complete by hand.
func reportNoAppDetected(cwd string, setUpHere bool) error {
	hints := findNestedAppHints(cwd)
	if len(hints) == 0 {
		ui.PrintWarning("No mobile app found in this folder, so no build profiles were added")
		ui.PrintInfo("Run revyl init from your mobile app's folder: the one with app.json, pubspec.yaml, an .xcodeproj, or build.gradle.")
		ui.PrintInfo("For a Web app, run revyl setup detect to find it. init writes no Web recipe: https://docs.revyl.com/remote-builds/configuration#web-recipes")
		return nil
	}

	if setUpHere {
		ui.PrintWarning("No app found in this folder, so no build profiles were added")
	} else {
		ui.PrintWarning("No app found in this folder")
	}
	ui.PrintInfo("Found an app in a subfolder. Run revyl init there:")
	for i, hint := range hints {
		if i == maxNestedAppHints {
			ui.PrintDim("  …and %d more", len(hints)-maxNestedAppHints)
			break
		}
		ui.PrintDim("  cd %s && revyl init    (%s)", quoteCLIRecoveryArgument(hint.RelativePath), hint.System.String())
	}
	if setUpHere {
		return nil
	}
	ui.PrintDim("Use --force to set up this folder anyway.")
	return errors.New("no app in this folder; run revyl init from the app's folder")
}

// findNestedAppHints returns the apps build detection recognizes in folders up
// to three levels below cwd, shallowest first. It skips dependency, build, and
// hidden folders, does not look inside a found app, and leaves out folders
// with no buildable platform, such as shared packages and Swift packages.
func findNestedAppHints(cwd string) []nestedAppHint {
	const maxDepth = 3
	skippedDirs := map[string]bool{"node_modules": true, "Pods": true, "build": true, "DerivedData": true, "vendor": true, "dist": true}
	var hints []nestedAppHint
	_ = filepath.WalkDir(cwd, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() || path == cwd {
			return nil
		}
		name := entry.Name()
		relative, _ := filepath.Rel(cwd, path)
		depth := strings.Count(filepath.ToSlash(relative), "/") + 1
		if skippedDirs[name] || strings.HasPrefix(name, ".") || depth > maxDepth {
			return filepath.SkipDir
		}
		detected, detectErr := build.Detect(path)
		if detectErr != nil || len(detected.Platforms) == 0 {
			return nil
		}
		hints = append(hints, nestedAppHint{RelativePath: filepath.ToSlash(relative), System: detected.System})
		return filepath.SkipDir
	})
	sort.SliceStable(hints, func(i, j int) bool {
		return strings.Count(hints[i].RelativePath, "/") < strings.Count(hints[j].RelativePath, "/")
	})
	return hints
}

// selectHotReloadDetection chooses which detected provider to configure.
func selectHotReloadDetection(detections []hotreload.ProviderDetection, defaultProvider string) (hotreload.ProviderDetection, bool) {
	if defaultProvider != "" {
		for _, d := range detections {
			if d.Provider.Name() == defaultProvider && d.Provider.IsSupported() {
				return d, true
			}
		}
	}

	for _, d := range detections {
		if d.Provider.IsSupported() {
			return d, true
		}
	}

	return hotreload.ProviderDetection{}, false
}

// tryFallbackProvider checks for Expo or React Native indicators that auto-detection
// may have missed (common in monorepos where dependencies are hoisted). Returns a
// ProviderDetection if a supported fallback is found, nil otherwise.
func tryFallbackProvider(cwd string, registry *hotreload.Registry) *hotreload.ProviderDetection {
	hasExpoDep := false
	if data, err := os.ReadFile(filepath.Join(cwd, "package.json")); err == nil {
		hasExpoDep = strings.Contains(string(data), "\"expo\"")
	}

	if hasExpoDep {
		provider, err := registry.GetProvider("expo")
		if err != nil {
			return nil
		}
		var indicators []string
		indicators = append(indicators, "expo in package.json")
		for _, name := range []string{".expo", "eas.json", "app.config.js", "app.config.ts"} {
			if _, err := os.Stat(filepath.Join(cwd, name)); err == nil {
				indicators = append(indicators, name)
			}
		}
		ui.PrintDim("Auto-detected Expo indicators (%s)", strings.Join(indicators, ", "))
		return &hotreload.ProviderDetection{
			Provider: provider,
			Detection: &hotreload.DetectionResult{
				Provider:   "expo",
				Confidence: 0.8,
				Platform:   "cross-platform",
				Indicators: indicators,
			},
		}
	}

	hasRNDep := false
	if data, err := os.ReadFile(filepath.Join(cwd, "package.json")); err == nil {
		hasRNDep = strings.Contains(string(data), "\"react-native\"")
	}
	if hasRNDep {
		provider, err := registry.GetProvider("react-native")
		if err != nil {
			return nil
		}
		return &hotreload.ProviderDetection{
			Provider: provider,
			Detection: &hotreload.DetectionResult{
				Provider:   "react-native",
				Confidence: 0.7,
				Platform:   "cross-platform",
				Indicators: []string{"react-native in package.json"},
			},
		}
	}

	return nil
}

// confirmHotReloadProvider shows the detected provider and lets the user confirm
// or pick a different one. Skipped in non-interactive mode.
//
// Parameters:
//   - selected: the auto-selected provider detection
//   - all: all detected providers (for display context)
//   - registry: provider registry for alternative lookups
//
// Returns:
//   - ProviderDetection: the confirmed or changed selection
//   - bool: false if user cancelled
func confirmHotReloadProvider(selected hotreload.ProviderDetection, all []hotreload.ProviderDetection, registry *hotreload.Registry) (hotreload.ProviderDetection, bool) {
	ui.Println()
	ui.PrintDim("Detected dev loop provider: %s", selected.Provider.DisplayName())
	if selected.Detection != nil && len(selected.Detection.Indicators) > 0 {
		ui.PrintDim("  Indicators: %s", strings.Join(selected.Detection.Indicators, ", "))
	}
	ui.PrintDim("revyl dev uses this provider to push code changes to cloud devices in real time.")

	confirmed, err := ui.PromptConfirm(fmt.Sprintf("Use %s for the dev loop?", selected.Provider.DisplayName()), true)
	if err != nil {
		return selected, true
	}
	if confirmed {
		return selected, true
	}

	supported := registry.SupportedProviders()
	if len(supported) == 0 {
		ui.PrintDim("No supported providers available.")
		return hotreload.ProviderDetection{}, false
	}

	options := make([]ui.SelectOption, len(supported))
	for i, p := range supported {
		options[i] = ui.SelectOption{
			Label: p.DisplayName(),
			Value: p.Name(),
		}
	}

	idx, providerName, selectErr := ui.Select("Select hot reload provider:", options, 0)
	if selectErr != nil || idx < 0 {
		return hotreload.ProviderDetection{}, false
	}

	provider, getErr := registry.GetProvider(providerName)
	if getErr != nil {
		return hotreload.ProviderDetection{}, false
	}

	det, _ := provider.Detect("")
	if det == nil {
		det = &hotreload.DetectionResult{
			Provider:   providerName,
			Confidence: 0.5,
			Platform:   "unknown",
			Indicators: []string{"manually selected"},
		}
	}

	return hotreload.ProviderDetection{Provider: provider, Detection: det}, true
}

// isPortAvailable checks if a TCP port can be bound on any local interface.
func isPortAvailable(port int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// findAvailablePort returns the first available port in [start, end], or 0.
func findAvailablePort(start, end int) int {
	for p := start; p <= end; p++ {
		if isPortAvailable(p) {
			return p
		}
	}
	return 0
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// platformKeys returns the platform keys from the config (e.g. ["ios", "android"]).
func platformKeys(cfg *initConfigDraft) []string {
	if len(cfg.Build.Recipes) == 0 {
		return nil
	}
	keys := make([]string, 0, len(cfg.Build.Recipes))
	for k := range cfg.Build.Recipes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func selectableRuntimePlatforms(cfg *initConfigDraft) []string {
	if cfg == nil {
		return nil
	}
	set := make(map[string]struct{})
	for key := range cfg.Build.Recipes {
		if platform := mobilePlatformForBuildKey(key); platform != "" {
			set[platform] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil
	}
	platforms := make([]string, 0, len(set))
	for _, preferred := range []string{"ios", "android"} {
		if _, ok := set[preferred]; ok {
			platforms = append(platforms, preferred)
			delete(set, preferred)
		}
	}
	if len(set) > 0 {
		rest := make([]string, 0, len(set))
		for platform := range set {
			rest = append(rest, platform)
		}
		sort.Strings(rest)
		platforms = append(platforms, rest...)
	}
	return platforms
}

// linkedRuntimePlatforms returns runtime platforms that have at least one
// build.platforms entry with a non-empty AppID. Use this (instead of
// selectableRuntimePlatforms) when only platforms with a linked app are valid,
// e.g. launching a live dev session or creating a test after init.
func linkedRuntimePlatforms(cfg *initConfigDraft) []string {
	if cfg == nil {
		return nil
	}
	set := make(map[string]struct{})
	for key, platCfg := range cfg.Build.Recipes {
		if strings.TrimSpace(platCfg.AppID) == "" {
			continue
		}
		if platform := mobilePlatformForBuildKey(key); platform != "" {
			set[platform] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil
	}
	platforms := make([]string, 0, len(set))
	for _, preferred := range []string{"ios", "android"} {
		if _, ok := set[preferred]; ok {
			platforms = append(platforms, preferred)
			delete(set, preferred)
		}
	}
	if len(set) > 0 {
		rest := make([]string, 0, len(set))
		for platform := range set {
			rest = append(rest, platform)
		}
		sort.Strings(rest)
		platforms = append(platforms, rest...)
	}
	return platforms
}

func resolveAppIDForRuntimePlatform(cfg *initConfigDraft, runtimePlatform string) string {
	if cfg == nil {
		return ""
	}
	runtimePlatform = strings.ToLower(strings.TrimSpace(runtimePlatform))
	if runtimePlatform == "" {
		return ""
	}

	// Prefer explicit hotreload platform mapping when present.
	if expoCfg := cfg.HotReload.provider("expo"); expoCfg != nil {
		if mappedKey := strings.TrimSpace(expoCfg.PlatformKeys[runtimePlatform]); mappedKey != "" {
			if mapped, ok := cfg.Build.Recipes[mappedKey]; ok && strings.TrimSpace(mapped.AppID) != "" {
				return strings.TrimSpace(mapped.AppID)
			}
		}
	}

	// Fallback to best matching build key (prefers *-dev).
	if bestKey := pickBestInitRecipeKey(cfg.Build, runtimePlatform); bestKey != "" {
		if platformCfg, ok := cfg.Build.Recipes[bestKey]; ok && strings.TrimSpace(platformCfg.AppID) != "" {
			return strings.TrimSpace(platformCfg.AppID)
		}
	}

	// Final fallback to direct key match.
	if platformCfg, ok := cfg.Build.Recipes[runtimePlatform]; ok {
		return strings.TrimSpace(platformCfg.AppID)
	}

	return ""
}

// printInitSummary prints a concise detection summary after lightweight init.
func printInitSummary(cfg *initConfigDraft) {
	ui.Println()
	system := cfg.Build.DetectedSystem.String()
	if cfg.Build.DetectedSystem == build.SystemUnknown {
		system = "Unknown"
	}
	ui.PrintSuccess("Detected: %s", system)

	if len(cfg.Build.Recipes) > 0 {
		keys := platformKeys(cfg)
		ui.PrintInfo("  Platforms: %s", strings.Join(keys, ", "))
	}

	for _, key := range platformKeys(cfg) {
		plat := cfg.Build.Recipes[key]
		if plat.primaryBuildCommand() != "" {
			ui.PrintDim("  %s build command: %s", key, plat.primaryBuildCommand())
		}
		if plat.OutputPath != "" {
			ui.PrintDim("  %s artifact path: %s", key, plat.OutputPath)
		}
		if strings.TrimSpace(plat.primaryBuildCommand()) == "" && strings.TrimSpace(plat.OutputPath) == "" {
			ui.PrintDim("  %s build setup: skipped for now", key)
		}
	}
	ui.Println()

	if hasOnlyPlaceholderInitBuildPlatforms(cfg) {
		printHotReloadDeferredUntilBuildSetup()
		return
	}

	printBuildSystemExplanation(cfg.Build.DetectedSystem.String())
	if hasAndroidPlatform(cfg) {
		printAndroidBuildRequirements()
	}
}

// hasAndroidPlatform reports whether the config has an android build target.
func hasAndroidPlatform(cfg *initConfigDraft) bool {
	for _, key := range platformKeys(cfg) {
		if strings.EqualFold(key, "android") {
			return true
		}
	}
	return false
}

func hasOnlyPlaceholderInitBuildPlatforms(cfg *initConfigDraft) bool {
	return cfg != nil && len(cfg.Build.Recipes) > 0 && !hasRunnableInitBuild(cfg.Build)
}

// printAndroidBuildRequirements points users at the canonical artifact
// requirements doc rather than restating the rules inline. The full ruleset
// (x86_64 ABI, debuggable, release-build trade-offs) lives at docs.revyl.com.
func printAndroidBuildRequirements() {
	ui.PrintDim("Android: APK must include x86_64 and be debuggable. https://docs.revyl.com/builds/artifact-requirements")
	ui.Println()
}

// printBuildSystemExplanation prints a contextual explanation of how Revyl
// works for the detected build system, including dev loop instructions.
func printBuildSystemExplanation(system string) {
	switch build.ParseBuildSystem(system) {
	case build.SystemExpo:
		ui.PrintDim("How it works:")
		ui.PrintDim("  The \"preview\" profile runs expo prebuild, then Xcode or Gradle, to build")
		ui.PrintDim("  a standalone simulator .app and APK for revyl build, test runs, and pull")
		ui.PrintDim("  requests. It needs no Metro server or Expo credentials.")
		ui.PrintDim("")
		ui.PrintDim("  The \"development\" profile makes the same build in Debug, which loads")
		ui.PrintDim("  JavaScript from Metro for hot reload (revyl dev), where JS/TS changes")
		ui.PrintDim("  reflect instantly on a cloud device.")
		ui.PrintDim("")
		ui.PrintDim("  Dev loop:  revyl dev             JS changes hot reload instantly")
		ui.PrintDim("             press [r]             rebuild native code + reinstall")

	case build.SystemReactNative:
		ui.PrintDim("How it works:")
		ui.PrintDim("  Debug builds connect to your local Metro bundler via hot reload.")
		ui.PrintDim("  JS/TS changes reflect instantly on the cloud device.")
		ui.PrintDim("")
		ui.PrintDim("  Dev loop:  revyl dev             JS changes hot reload via Metro")
		ui.PrintDim("             press [r]             rebuild native code + reinstall")

	case build.SystemFlutter:
		ui.PrintDim("How it works:")
		ui.PrintDim("  Builds a debug APK (Android) or simulator .app (iOS) using Flutter.")
		ui.PrintDim("  The artifact is uploaded to a cloud device where tests run against it.")
		ui.PrintDim("")
		ui.PrintDim("  Dart file changes are watched and auto-trigger rebuild + reinstall.")
		ui.PrintDim("")
		ui.PrintDim("  Dev loop:  revyl dev             watch .dart files, auto-rebuild on save")
		ui.PrintDim("             press [r]             force manual rebuild + reinstall")

	case build.SystemGradle:
		ui.PrintDim("How it works:")
		ui.PrintDim("  Builds a debug APK using ./gradlew assembleDebug. The APK is uploaded")
		ui.PrintDim("  to a cloud device where tests run against it.")
		ui.PrintDim("")
		ui.PrintDim("  No hot reload for native Android — use the rebuild dev loop instead.")
		ui.PrintDim("")
		ui.PrintDim("  Dev loop:  revyl dev             build, upload, install on device")
		ui.PrintDim("             press [r]             rebuild + reinstall (~30-90s)")

	case build.SystemXcode, build.SystemSwift:
		ui.PrintDim("How it works:")
		ui.PrintDim("  Builds a simulator .app using xcodebuild with Debug configuration.")
		ui.PrintDim("  The .app is uploaded to a cloud simulator where tests run against it.")
		ui.PrintDim("")
		ui.PrintDim("  No hot reload for native iOS — use the rebuild dev loop instead.")
		ui.PrintDim("  Note: iOS reinstalls clear app data (login state, preferences).")
		ui.PrintDim("")
		ui.PrintDim("  Dev loop:  revyl dev             build, upload, install on device")
		ui.PrintDim("             press [r]             rebuild + reinstall (~20-60s)")

	default:
		ui.PrintDim("How Revyl works:")
		ui.PrintDim("  Revyl runs tests on cloud devices. Your app binary needs to be")
		ui.PrintDim("  uploaded so the device can install it.")
		ui.PrintDim("")
		ui.PrintDim("  \"App\"   = a named container that holds versions of your build")
		ui.PrintDim("  \"Build\" = an uploaded binary (.apk or .app) installed on devices")
	}
	ui.Println()
}

// printInitNextSteps prints the setup flow that follows init: link apps to the
// build profile, publish the configuration, build remotely, and launch the app.
func printInitNextSteps(cfg *initConfigDraft, includeAuthLogin bool) {
	profile, platforms := initNextStepsProfile(cfg)
	platformArgument := "<ios|android>"
	if len(platforms) == 1 {
		platformArgument = platforms[0]
	}

	ui.PrintInfo("Next steps:")
	step := 0
	printStep := func(format string, args ...interface{}) {
		step++
		ui.PrintInfo("  %d. %s", step, fmt.Sprintf(format, args...))
	}
	if includeAuthLogin {
		printStep("%s", cliRecoveryCommand("auth", "login"))
	}
	if len(platforms) == 0 {
		printStep("Add build_commands and output_path to build.profiles.%s.<ios|android> in .revyl/config.yaml", profile)
		ui.PrintInfo("       Web app: init writes no Web recipe. Run revyl setup detect to find it, then follow https://docs.revyl.com/remote-builds/configuration#web-recipes")
	}
	printStep("Create an app per platform and put its ID in build.profiles.%s.<platform>.app_id:", profile)
	if len(platforms) == 0 {
		ui.PrintInfo("       %s", cliRecoveryCommand("app", "create", "--name", "\"<name> <platform>\"", "--platform", "<ios|android|web>"))
	}
	for _, platform := range platforms {
		appName := cfg.Project.Name + " " + map[string]string{"ios": "iOS", "android": "Android"}[platform]
		ui.PrintInfo("       %s", cliRecoveryCommand("app", "create", "--name", quoteCLIRecoveryArgument(appName), "--platform", platform))
	}
	printStep("%s", cliRecoveryCommand("config", "validate"))
	printStep("%s   # if GitHub is not connected: %s", cliRecoveryCommand("github", "status"), cliRecoveryCommand("github", "connect"))
	printStep("%s", cliRecoveryCommand("build", "--build-profile", profile, "--platform", platformArgument, "--remote"))
	printStep("%s   # only after the build succeeds", cliRecoveryCommand("config", "push"))
	printStep("%s", cliRecoveryCommand("device", "start", "--app-id", "<app-id>"))
	if agentinfo.Detect().Name != "" {
		ui.PrintInfo("If a setup step fails, report it with `revyl feedback --type bug`; if it works but is harder than it should be, use `revyl feedback --type friction`. Name the step and what blocked it.")
	}
}

// initNextStepsProfile selects the profile the setup flow builds and publishes:
// preview when it has a runnable recipe, otherwise the first profile with one;
// when nothing is runnable yet, preview if declared, otherwise the first
// placeholder profile. It also returns that profile's runnable platforms, iOS
// first.
func initNextStepsProfile(cfg *initConfigDraft) (string, []string) {
	declaredProfiles := map[string]bool{}
	runnablePlatforms := map[string]map[string]bool{}
	for key, recipe := range cfg.Build.Recipes {
		platform := recipe.Platform
		if platform == "" {
			platform = initRuntimePlatform(key)
		}
		profile := recipe.Profile
		if profile == "" {
			profile = initProfileName(key, platform)
		}
		declaredProfiles[profile] = true
		if !isRunnableInitBuildRecipe(recipe) {
			continue
		}
		if runnablePlatforms[profile] == nil {
			runnablePlatforms[profile] = map[string]bool{}
		}
		runnablePlatforms[profile][platform] = true
	}

	candidates := make([]string, 0, len(declaredProfiles))
	for name := range declaredProfiles {
		if len(runnablePlatforms) == 0 || runnablePlatforms[name] != nil {
			candidates = append(candidates, name)
		}
	}
	sort.Strings(candidates)
	profile := "preview"
	previewSelectable := runnablePlatforms[profile] != nil || (len(runnablePlatforms) == 0 && declaredProfiles[profile])
	if !previewSelectable && len(candidates) > 0 {
		profile = candidates[0]
	}
	platforms := []string{}
	for _, platform := range []string{"ios", "android"} {
		if runnablePlatforms[profile][platform] {
			platforms = append(platforms, platform)
		}
	}
	return profile, platforms
}

// syncTestYAML pulls a test definition from the server and saves it to .revyl/tests/<name>.yaml.
// Logs a dim message on success or a fallback hint on failure. Non-fatal.
//
// Parameters:
//   - ctx: Context for cancellation
//   - client: Authenticated API client
//   - cfg: Project configuration
//   - testName: Name of the test to sync
func syncTestYAML(ctx context.Context, client *api.Client, cfg *config.ProjectConfig, testName string) {
	cwd, err := os.Getwd()
	if err != nil {
		ui.PrintDim("  Run 'revyl test pull %s' to sync test definition", testName)
		return
	}
	testsDir := filepath.Join(cwd, ".revyl", "tests")
	localTests, _ := config.LoadLocalTests(testsDir)
	if localTests == nil {
		localTests = make(map[string]*config.LocalTest)
	}
	resolver := syncpkg.NewResolver(client, cfg, localTests)
	results, pullErr := resolver.PullFromRemote(ctx, testName, testsDir, true)
	if pullErr == nil && len(results) > 0 && results[0].Error == nil {
		if project, resolveErr := config.ResolveProjectContext(cwd, ""); resolveErr == nil {
			if visibilityErr := ensureDefinitionFilesAreGitVisible(project, filepath.Join(testsDir, results[0].Name+".yaml")); visibilityErr != nil {
				ui.PrintWarning("Could not check Git visibility for definition files: %v", visibilityErr)
			}
		}
		cfg.MarkSynced()
		// Persist the updated LastSyncedAt timestamp to disk.
		cwd2, _ := os.Getwd()
		if cwd2 != "" {
			configPath := filepath.Join(cwd2, ".revyl", "config.yaml")
			_ = config.WriteProjectConfig(configPath, cfg)
		}
		ui.PrintDim("  Synced to .revyl/tests/%s.yaml", testName)
	} else {
		ui.PrintDim("  Run 'revyl test pull %s' to sync test definition", testName)
	}
}

func printCreatedFiles(cmd *cobra.Command, projectID string, projectIDGenerated bool) {
	ui.PrintSuccess("Wrote local project files:")
	ui.PrintInfo("  .revyl/config.yaml    - Project configuration (project.id %s)", projectID)
	ui.PrintInfo("  .revyl/tests/         - Local test definitions")
	ui.PrintInfo("  .revyl/.gitignore     - Git ignore rules")
	ui.Println()
	printInitProjectState(cmd, projectID, projectIDGenerated)
	ui.Println()
	ui.PrintDim("Commit .revyl/config.yaml, .revyl/tests/, .revyl/modules/ and .revyl/scripts/; other .revyl files are local-only.")
	ui.Println()
}

// printInitProjectState says whether Revyl has the project that
// .revyl/config.yaml names, reading it from Revyl unless init just generated
// the project.id, and how to create it when Revyl has none.
func printInitProjectState(cmd *cobra.Command, projectID string, projectIDGenerated bool) {
	createLead := "Create it with"
	if projectIDGenerated {
		ui.PrintWarning("project.id %s is new and exists only in .revyl/config.yaml; Revyl has no project with it yet", projectID)
	} else {
		present, err := readInitProjectPresence(cmd)
		switch {
		case err != nil:
			ui.PrintWarning("Could not confirm that Revyl has project %s: %v", projectID, err)
			ui.PrintInfo("  Check with: %s", cliRecoveryCommand("config", "validate"))
			createLead = "If Revyl has no such project, create it with"
		case present:
			ui.PrintSuccess("Linked to Revyl project %s", projectID)
			return
		default:
			ui.PrintWarning("Revyl has no project with project.id %s yet", projectID)
		}
	}
	push := cliRecoveryCommand("config", "push")
	if !initHasLocalCredentials() {
		push = cliRecoveryCommand("auth", "login") + ", then " + push
	}
	ui.PrintInfo("  %s: %s (the repository must be connected to Revyl: %s, or %s for GitLab)",
		createLead,
		push,
		cliRecoveryCommand("github", "connect"),
		cliRecoveryCommand("gitlab", "connect"),
	)
	ui.PrintDim("  Pushing .revyl/config.yaml to the default branch of a connected repository also creates it.")
	ui.PrintDim("  Until it exists, project features such as session profiles fail with project_not_found.")
}

func readInitProjectPresence(cmd *cobra.Command) (bool, error) {
	token, err := readActiveConfigToken()
	if err != nil {
		return false, fmt.Errorf("Revyl authentication could not be read; run %q", cliRecoveryCommand("auth", "status"))
	}
	if strings.TrimSpace(token) == "" {
		return false, fmt.Errorf("not signed in; run %q", cliRecoveryCommand("auth", "login"))
	}
	resolved, err := resolveProjectConfiguration()
	if err != nil {
		return false, err
	}
	client := projectConfigurationClientForCommand(cmd, token)
	current, err := readRemoteProjectConfiguration(cmd, client, resolved)
	if err != nil {
		return false, actionableProjectConfigurationAPIError(
			cmd.Context(),
			client,
			resolved.locator,
			resolved.local.Authored.Project.ID,
			err,
			cliRecoveryCommand("config", "validate"),
			resolved.local,
		)
	}
	return current.State == api.ProjectConfigurationReadResponseStatePresent, nil
}

func printHotReloadDeferredUntilBuildSetup() {
	ui.PrintDim("Hot reload and live dev setup are deferred until at least one build platform has a build command and artifact path.")
	ui.PrintDim("Finish native setup in .revyl/config.yaml or re-run: revyl init --detect")
	ui.Println()
}

func describeDevLoop(cwd string, cfg *initConfigDraft) (bool, string) {
	if hasOnlyPlaceholderInitBuildPlatforms(cfg) {
		return false, "build setup incomplete"
	}
	for _, detection := range hotreload.DefaultRegistry().DetectAllProviders(cwd) {
		if detection.Provider.IsSupported() {
			return true, detection.Provider.DisplayName() + " detected"
		}
	}
	if cfg != nil && isRebuildOnlyBuildSystem(cfg.Build.DetectedSystem.String()) {
		return true, "rebuild loop"
	}
	return false, "not detected"
}

// printHotReloadInfo checks for hot-reload-compatible providers and prints info.
func printHotReloadInfo(cwd string, cfg *initConfigDraft) {
	if cfg == nil || len(cfg.Build.Recipes) == 0 {
		return
	}
	registry := hotreload.DefaultRegistry()
	detections := registry.DetectAllProviders(cwd)

	if len(detections) == 0 {
		return
	}

	var supportedDetections []hotreload.ProviderDetection
	for _, d := range detections {
		if d.Provider.IsSupported() {
			supportedDetections = append(supportedDetections, d)
		}
	}

	if len(supportedDetections) > 0 {
		if hasOnlyPlaceholderInitBuildPlatforms(cfg) {
			printHotReloadDeferredUntilBuildSetup()
			return
		}
		ui.PrintInfo("Found compatible hot reload provider(s):")
		for _, d := range supportedDetections {
			ui.PrintInfo("  • %s (fully supported)", d.Provider.DisplayName())
		}

		for _, d := range detections {
			if !d.Provider.IsSupported() {
				ui.PrintDim("  • %s (rebuild dev loop via revyl dev)", d.Provider.DisplayName())
			}
		}
		ui.Println()
		ui.PrintDim("revyl dev resolves a compatible provider and named build profile when it starts.")
		ui.Println()
	}
}

// printDynamicNextSteps prints next-step suggestions based on what was completed.
func printDynamicNextSteps(cfg *initConfigDraft, authOK bool, testID string) {
	var steps []ui.NextStep

	if !authOK {
		steps = append(steps, ui.NextStep{Label: "Authenticate:", Command: "revyl auth login"})
	}

	// Check if any platform still needs an app.
	hasApps := false
	for _, plat := range cfg.Build.Recipes {
		if plat.AppID != "" {
			hasApps = true
			break
		}
	}
	if !hasApps && len(cfg.Build.Recipes) > 0 {
		steps = append(steps, ui.NextStep{Label: "Create an app:", Command: "revyl app create --name <name> --platform <ios|android|web>"})
	}

	// Build upload is always a useful next step.
	platforms := platformKeys(cfg)
	if len(platforms) > 0 {
		steps = append(steps, ui.NextStep{Label: "Build and upload:", Command: fmt.Sprintf("revyl build --platform %s", platforms[0])})
	} else {
		steps = append(steps, ui.NextStep{Label: "Build and upload:", Command: "revyl build --platform <ios|android>"})
	}

	if testID == "" {
		steps = append(steps, ui.NextStep{Label: "Create a test:", Command: "revyl test create <name> --platform <ios|android|web>"})
	}

	if testID != "" {
		// Test exists, suggest running it.
		testAlias := ""
		if cwd, cwdErr := os.Getwd(); cwdErr == nil {
			localAliases := config.ListLocalTestAliases(filepath.Join(cwd, ".revyl", "tests"))
			if len(localAliases) > 0 {
				testAlias = localAliases[0]
				steps = append(steps, ui.NextStep{Label: "Run your test:", Command: fmt.Sprintf("revyl test run %s", testAlias)})
			}
		}
		if cfg.HotReload.isConfigured() && hasRunnableInitBuild(cfg.Build) {
			steps = append(steps, ui.NextStep{Label: "Start dev loop:", Command: "revyl dev"})
		}
	} else {
		steps = append(steps, ui.NextStep{Label: "Run a test:", Command: "revyl test run <name>"})
	}

	ui.PrintNextSteps(steps)
}

func syncInitTestYAML(ctx context.Context, client *api.Client, cfg *initConfigDraft, testName string) {
	cwd, err := os.Getwd()
	if err != nil {
		ui.PrintDim("  Run 'revyl test pull %s' to sync test definition", testName)
		return
	}
	testsDir := filepath.Join(cwd, ".revyl", "tests")
	localTests, _ := config.LoadLocalTests(testsDir)
	if localTests == nil {
		localTests = make(map[string]*config.LocalTest)
	}
	resolver := syncpkg.NewResolver(client, nil, localTests)
	results, pullErr := resolver.PullFromRemote(ctx, testName, testsDir, true)
	if pullErr == nil && len(results) > 0 && results[0].Error == nil {
		if project, resolveErr := config.ResolveProjectContext(cwd, ""); resolveErr == nil {
			if visibilityErr := ensureDefinitionFilesAreGitVisible(project, filepath.Join(testsDir, results[0].Name+".yaml")); visibilityErr != nil {
				ui.PrintWarning("Could not check Git visibility for definition files: %v", visibilityErr)
			}
		}
		// The canonical contract does not author synchronization timestamps. Only
		// persist other in-memory changes while this helper is running in init.
		cwd2, _ := os.Getwd()
		if activeInitConfigWriteState != nil && cwd2 != "" {
			configPath := filepath.Join(cwd2, ".revyl", "config.yaml")
			if err := writeInitProjectConfig(configPath, cfg); err != nil {
				ui.PrintWarning("Could not persist synchronized test state: %v", err)
				return
			}
		}
		ui.PrintDim("  Synced to .revyl/tests/%s.yaml", testName)
	} else {
		ui.PrintDim("  Run 'revyl test pull %s' to sync test definition", testName)
	}
}
