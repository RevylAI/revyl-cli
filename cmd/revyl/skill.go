// Package main provides the skill command for managing Revyl agent skills.
//
// Skills teach AI assistants (Cursor, Claude Code, Codex, OpenCode, VS Code) how to
// use Revyl effectively for screenshot-observe-action execution, dev-loop
// workflows, and turning exploratory sessions into reusable tests.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/skillcatalog"
	"github.com/revyl/cli/internal/ui"
	"github.com/revyl/cli/skills"
)

// Supported skill directory locations for each tool, ordered by preference.
// Project-level directories are listed first, user-level (global) second.
var skillDirectories = map[string][]string{
	"cursor":   {".cursor/skills", "~/.cursor/skills"},
	"claude":   {".claude/skills", "~/.claude/skills"},
	"codex":    {".codex/skills", "~/.codex/skills"},
	"opencode": {".agents/skills", "~/.agents/skills"},
}

// OpenCode reads the shared .agents/skills directory itself, so its presence
// is detected from OpenCode's own configuration directories instead.
var openCodeConfigDirectories = []string{".opencode/skills", "~/.config/opencode/skills"}

// supportedSkillTools are the agents with their own skill directories.
var supportedSkillTools = []string{"cursor", "claude", "codex"}

type skillInstallTarget struct {
	tool   string
	path   string
	global bool
}

var legacySkillNames = append([]string{
	"revyl-device",
	"revyl-dev-loop",
	"revyl-adhoc-to-test",
	"revyl-device-dev-loop",
	"revyl-create",
	"revyl-analyze",
}, skillcatalog.AuthBypassLeafAliases()...)

const (
	skillFamilyMCPPrefix = "revyl-mcp"
	cursorRuleFileName   = "revyl-skills.mdc"
)

// skillCmd is the parent command for agent skill management.
var skillCmd = &cobra.Command{
	Use:   "skill",
	Short: "Manage Revyl agent skills",
	Long: `Manage Revyl agent skills for AI coding tools.

Revyl ships embedded skills. The default install and --cli install three:
- revyl-cli: the one model-invocable Revyl skill. It holds the rules for every
  Revyl task and routes to one guide in references/ per workflow: dev-loop,
  atlas, create, analyze, import-tests, optimize-tests, figma-review,
  cross-platform-review, and artifacts
- revyl-cli-auth-bypass: test-only auth bypass across Web and mobile app stacks,
  loaded only on an explicit request
- revyl-cli-atlas-review: grounded Atlas feedback edits, loaded only on an
  explicit request

revyl skill show <guide> prints any guide from this CLI version. Each guide is
also installable as its own top-level revyl-cli-<guide> skill with --name, and
MCP skills remain available by exact name.

The CLI also embeds revstack (github.com/RevylAI/revstack), seven slash skills
for proving changes on Revyl: proof, verify, chaos, repro, matrix, perf and
explore. revyl skill install revstack installs all seven; name one to install
only it. revyl skill list shows the revstack release this CLI carries.

EXAMPLES:
  revyl skill list
  revyl skill install
  revyl skill install --cursor --global --yes
  revyl skill install --name revyl-cli-dev-loop --cursor
  revyl skill install --name revyl-cli-create --codex
  revyl skill install --name revyl-cli-auth-bypass --claude
  revyl skill install --opencode --yes
  revyl skill install --yes --no-agents-md
  revyl skill show dev-loop
  revyl skill show auth-bypass --reference web
  revyl skill install --name revyl-cli-atlas-review
  revyl skill install --name revyl-artifacts
  revyl skill install revstack --claude --yes
  revyl skill install verify chaos --cursor
  revyl skill show verify
  revyl skill update
  revyl skill update --consolidate
  revyl skill export --name revyl-cli-create -o SKILL.md`,
}

var skillListCmd = &cobra.Command{
	Use:   "list",
	Short: "List first-class Revyl skills",
	Long: `List first-class Revyl skills that can be installed.

EXAMPLES:
  revyl skill list`,
	Args: cobra.NoArgs,
	RunE: runSkillList,
}

// skillShowCmd prints an embedded guide or SKILL.md to stdout.
var skillShowCmd = &cobra.Command{
	Use:   "show [guide]",
	Short: "Print a Revyl guide or skill to stdout",
	Long: `Print a workflow guide, or an embedded SKILL.md, from this CLI version.

A guide name (dev-loop, atlas, create, analyze, import-tests, optimize-tests,
figma-review, cross-platform-review, artifacts, auth-bypass, atlas-review) or
its package name (revyl-cli-<guide>, revyl-artifacts) prints that guide. revyl-cli prints the router skill.
A revstack skill name (proof, verify, chaos, repro, matrix, perf, explore)
prints its SKILL.md.
--reference prints one of a guide's or revstack skill's reference files, such
as auth-bypass's platform recipes or chaos's probes. --name prints a skill
package's SKILL.md.

EXAMPLES:
  revyl skill show dev-loop
  revyl skill show auth-bypass --reference web
  revyl skill show revyl-cli
  revyl skill show chaos --reference probes
  revyl skill show --name revyl-cli-create | pbcopy`,
	Args: cobra.MaximumNArgs(1),
	RunE: runSkillShow,
}

// skillExportCmd writes an embedded SKILL.md to a file.
var skillExportCmd = &cobra.Command{
	Use:   "export --name <skill-name>",
	Short: "Export a skill to a file",
	Long: `Export an embedded SKILL.md to a file on disk.

EXAMPLES:
  revyl skill export --name revyl-cli-dev-loop -o /tmp/revyl-cli-dev-loop-SKILL.md
  revyl skill export --name revyl-cli-create -o SKILL.md`,
	Args: cobra.NoArgs,
	RunE: runSkillExport,
}

var (
	skillShowName        string
	skillShowReference   string
	skillExportName      string
	skillExportOutput    string
	skillInstallNames    []string
	skillInstallCLI      bool
	skillInstallMCP      bool
	skillInstallCursor   bool
	skillInstallClaude   bool
	skillInstallCodex    bool
	skillInstallOpenCode bool
	skillInstallGlobal   bool
	skillInstallForce    bool
)

// skillInstallCmd installs embedded skills to the appropriate directory.
var skillInstallCmd = &cobra.Command{
	Use:   "install [skill-name|revstack...]",
	Short: "Install Revyl agent skills for your AI coding tool",
	Long: `Choose and install Revyl agent skill packages.

Name skills as arguments or with --name. The name revstack selects all seven
revstack skills embedded in this CLI (proof, verify, chaos, repro, matrix,
perf and explore); name one of them to install only it. They install under
their revstack names, so their slash commands stay /proof, /verify and so on.

Without skill selectors, installs the recommended skills listed by
revyl skill list. An interactive terminal opens a picker with them preselected;
--yes, --json, and non-interactive runs install them and name them on stderr.
Choose specific skills with --name (or --skill), a family with --cli or --mcp,
or every CLI and MCP skill with --all. With no agent flag or detected agent directory,
installs for Cursor and Codex.

Packages are shared in .agents/skills, with per-skill Claude compatibility links.
Cursor, Codex, and OpenCode discover the shared directory directly. --copy keeps independent
packages in each selected agent's directory instead. Use --global for user scope.
Existing packages are left unchanged unless --force replaces them;
revyl skill update refreshes the unmodified ones Revyl installed and preserves
local edits. Existing legacy installations are preserved. When they, or missing symlink
support, block shared storage, non-interactive runs continue as with --copy;
move them aside to switch to shared storage.
A project install inside a Git repository also writes a short Revyl skill index
between Revyl markers in the repository root's AGENTS.md, or CLAUDE.md when
that is its only instruction file; --no-agents-md skips it. --global never
writes into a repository, and neither does an install of revstack skills alone.
Cursor Marketplace plugin users do not need this command because the plugin
already bundles its CLI-first skills and routing rule.

EXAMPLES:
  revyl skill install
  revyl skill install --cursor --global --yes
  revyl skill install --name revyl-cli-dev-loop --cursor
  revyl skill install --skill revyl-cli-create --agent codex --yes
  revyl skill install --name revyl-cli-auth-bypass --claude --global
  revyl skill install --opencode --yes
  revyl skill install --all --cursor --yes
  revyl skill install revstack --claude --yes
  revyl skill install --name verify --name chaos --codex`,
	Args: cobra.ArbitraryArgs,
	RunE: runSkillInstall,
}

func init() {
	// show flags
	skillShowCmd.Flags().StringVar(&skillShowName, "name", "", "Skill package whose SKILL.md to print")
	skillShowCmd.Flags().StringVar(&skillShowReference, "reference", "", "Reference file of the guide to print, such as web for auth-bypass")

	// export flags
	skillExportCmd.Flags().StringVar(&skillExportName, "name", "", "Skill name to export (required)")
	skillExportCmd.Flags().StringVarP(&skillExportOutput, "output", "o", "SKILL.md", "Output file path")

	// install flags
	addInstallTargetFlags(skillInstallCmd)
	skillInstallCmd.Flags().StringSliceVar(&skillInstallNames, "name", nil, "Skill name(s) to install, or revstack for every revstack skill (repeatable)")

	// Register subcommands
	skillCmd.AddCommand(skillListCmd)
	skillCmd.AddCommand(skillShowCmd)
	skillCmd.AddCommand(skillExportCmd)
	skillCmd.AddCommand(skillInstallCmd)
	registerSkillShortcutCommands()
}

func runSkillList(cmd *cobra.Command, args []string) error {
	return printSkillCatalog(cmd)
}

// runSkillShow prints a guide, or a selected embedded SKILL.md, to stdout.
func runSkillShow(cmd *cobra.Command, args []string) error {
	if len(args) == 1 {
		if skillShowName != "" {
			return fmt.Errorf("pass a guide name or --name, not both")
		}
		guide, packageName, path, err := guideShowTarget(args[0], skillShowReference)
		if err != nil {
			return err
		}
		content, err := skills.PackageFile(packageName, path)
		if err != nil {
			return fmt.Errorf("%s has no reference %q", args[0], skillShowReference)
		}
		recordSkillShown(cmd, guide)
		_, err = cmd.OutOrStdout().Write(content)
		return err
	}
	if skillShowReference != "" {
		return fmt.Errorf("--reference needs a guide name, such as revyl skill show auth-bypass --reference web")
	}
	selected, err := resolveNamedSkill(skillShowName)
	if err != nil {
		return err
	}
	recordSkillShown(cmd, skillGuideForPackage(selected.Name))
	_, err = fmt.Fprint(cmd.OutOrStdout(), selected.Content)
	return err
}

// runSkillExport writes a selected embedded SKILL.md to a file on disk.
func runSkillExport(cmd *cobra.Command, args []string) error {
	selected, err := resolveNamedSkill(skillExportName)
	if err != nil {
		return err
	}

	outputPath := skillExportOutput

	// Create parent directory if needed
	dir := filepath.Dir(outputPath)
	if dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	if err := os.WriteFile(outputPath, []byte(selected.Content), 0644); err != nil {
		return fmt.Errorf("failed to write skill file: %w", err)
	}

	ui.PrintSuccess("Exported %s to %s", selected.Name, outputPath)
	return nil
}

func runSkillInstall(cmd *cobra.Command, args []string) error {
	names := append(append([]string{}, skillInstallNames...), args...)
	return runSkillInstallSelected(cmd, args, names)
}

func runSkillInstallSelected(cmd *cobra.Command, args []string, selectedNames []string) error {
	return installSelectedSkills(cmd, selectedNames)
}

func installSkillsToTargets(targets []skillInstallTarget, selected []skillcatalog.Skill, force bool) error {
	_, err := applySkillInstall(targets, selected, force, false)
	return err
}

func resolveInstallSkills(selectedNames []string) ([]skillcatalog.Skill, error) {
	if len(selectedNames) > 0 && (skillInstallCLI || skillInstallMCP) {
		return nil, fmt.Errorf("skill names and --name cannot be combined with --cli or --mcp")
	}

	if len(selectedNames) == 0 {
		return resolveInstallSkillsByFamily(skillInstallCLI, skillInstallMCP)
	}

	available := strings.Join(skillcatalog.Names(), ", ") + ", or " + skills.RevstackBundle + " for every revstack skill"
	resolved := make([]skillcatalog.Skill, 0, len(selectedNames))
	seen := make(map[string]struct{}, len(selectedNames))

	for _, raw := range selectedNames {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		selected, isBundle := skillcatalog.Bundle(name)
		if !isBundle && name == skills.RevstackBundle {
			return nil, errRevstackNotEmbedded
		}
		if !isBundle {
			sk, ok := skillcatalog.Get(name)
			if !ok {
				return nil, fmt.Errorf("unknown skill %q. Available skills: %s", name, available)
			}
			selected = []skillcatalog.Skill{sk}
		}
		for _, sk := range selected {
			if _, ok := seen[sk.Name]; ok {
				continue
			}
			resolved = append(resolved, sk)
			seen[sk.Name] = struct{}{}
		}
	}

	if len(resolved) == 0 {
		return nil, fmt.Errorf("no valid skill names provided. Available skills: %s", available)
	}
	return resolved, nil
}

func resolveInstallSkillsByFamily(includeCLI bool, includeMCP bool) ([]skillcatalog.Skill, error) {
	if !includeCLI && !includeMCP {
		return nil, fmt.Errorf("no skill families selected")
	}

	filtered := make([]skillcatalog.Skill, 0)
	if includeCLI {
		filtered = append(filtered, skillcatalog.CLIFamily()...)
	}
	if includeMCP {
		for _, sk := range skillcatalog.All() {
			if strings.HasPrefix(sk.Name, skillFamilyMCPPrefix) {
				filtered = append(filtered, sk)
			}
		}
	}

	if len(filtered) == 0 {
		return nil, fmt.Errorf("no skills matched the selected family filters")
	}
	return filtered, nil
}

func resolveNamedSkill(name string) (skillcatalog.Skill, error) {
	name = strings.TrimSpace(name)
	available := strings.Join(skillcatalog.Names(), ", ")
	if name == "" {
		return skillcatalog.Skill{}, fmt.Errorf("--name is required. Available skills: %s", available)
	}

	selected, ok := skillcatalog.Get(name)
	if !ok {
		return skillcatalog.Skill{}, fmt.Errorf("unknown skill %q. Available skills: %s", name, available)
	}
	return selected, nil
}

func addInstallTargetFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&skillInstallCLI, "cli", false, "Install the CLI skills: the revyl-cli router plus the explicit-only auth-bypass and atlas-review skills")
	cmd.Flags().BoolVar(&skillInstallMCP, "mcp", false, "Install MCP skill family")
	cmd.Flags().BoolVar(&skillInstallCursor, "cursor", false, "Install for Cursor")
	cmd.Flags().BoolVar(&skillInstallClaude, "claude", false, "Install for Claude Code")
	cmd.Flags().BoolVar(&skillInstallCodex, "codex", false, "Install for Codex")
	cmd.Flags().BoolVar(&skillInstallOpenCode, "opencode", false, "Install for OpenCode")
	cmd.Flags().BoolVar(&skillInstallGlobal, "global", false, "Install to user-level (global) directory instead of project-level")
	cmd.Flags().BoolVar(&skillInstallForce, "force", false, "Overwrite existing skill installations")
	cmd.Flags().BoolVar(&skillInstallAll, "all", false, "Explicitly select every CLI and MCP skill (revstack installs by name)")
	cmd.Flags().BoolVarP(&skillInstallYes, "yes", "y", false, "Skip confirmation; without selectors, install the recommended skills")
	cmd.Flags().BoolVar(&skillInstallCopy, "copy", false, "Copy to agent directories instead of using shared storage and links")
	cmd.Flags().BoolVar(&skillInstallJSON, "json", false, "Output structured JSON without interactive prompts")
	cmd.Flags().StringSliceVarP(&skillInstallAgents, "agent", "a", nil, "Agent integration(s): cursor, codex, claude-code, opencode")
}

// errRevstackNotEmbedded reports a build made without make revstack.
var errRevstackNotEmbedded = fmt.Errorf("this revyl build doesn't include the revstack skills; install a released revyl (see revyl upgrade), or build from source with make -C revyl-cli revstack build")

func registerSkillShortcutCommands() {
	for _, sk := range skillcatalog.Revyl() {
		selected := sk
		skillNameCmd := &cobra.Command{
			Use:   selected.Name,
			Short: fmt.Sprintf("Operations for %s", selected.Name),
		}

		installOneCmd := &cobra.Command{
			Use:   "install",
			Short: fmt.Sprintf("Install only %s", selected.Name),
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, args []string) error {
				return runSkillInstallSelected(cmd, args, []string{selected.Name})
			},
		}
		addInstallTargetFlags(installOneCmd)

		skillNameCmd.AddCommand(installOneCmd)
		skillCmd.AddCommand(skillNameCmd)
	}

	bundleCmd := &cobra.Command{
		Use:   skills.RevstackBundle,
		Short: "Operations for the revstack skills",
	}
	installBundleCmd := &cobra.Command{
		Use:   "install",
		Short: "Install every revstack skill",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSkillInstallSelected(cmd, args, []string{skills.RevstackBundle})
		},
	}
	addInstallTargetFlags(installBundleCmd)
	bundleCmd.AddCommand(installBundleCmd)
	skillCmd.AddCommand(bundleCmd)
}

// resolveInstallTargets determines which directories to install the skills to
// based on the provided flags and auto-detection.
func resolveInstallTargets() []skillInstallTarget {
	// If explicit tool flags are set, use those
	explicitTools := make([]string, 0)
	if skillInstallCursor {
		explicitTools = append(explicitTools, "cursor")
	}
	if skillInstallClaude {
		explicitTools = append(explicitTools, "claude")
	}
	if skillInstallCodex {
		explicitTools = append(explicitTools, "codex")
	}
	if skillInstallOpenCode {
		explicitTools = append(explicitTools, "opencode")
	}

	if len(explicitTools) > 0 {
		return resolveDirectories(explicitTools)
	}

	// Auto-detect: check which tool directories exist
	detected := make([]string, 0)
	for _, toolName := range supportedSkillTools {
		if skillToolPresent(skillDirectories[toolName]) {
			detected = append(detected, toolName)
		}
	}
	if skillToolPresent(openCodeConfigDirectories) {
		detected = append(detected, "opencode")
	}

	if len(detected) == 0 {
		return nil
	}

	return resolveDirectories(detected)
}

func skillToolPresent(dirs []string) bool {
	for _, dir := range dirs {
		expanded := expandHome(dir)
		for _, candidate := range []string{expanded, filepath.Dir(expanded)} {
			if info, err := os.Stat(candidate); err == nil && info.IsDir() {
				return true
			}
		}
	}
	return false
}

// resolveDirectories maps tool names to their target install directories,
// respecting the --global flag.
func resolveDirectories(tools []string) []skillInstallTarget {
	return resolveDirectoriesForScope(tools, skillInstallGlobal)
}

func resolveDirectoriesForScope(tools []string, global bool) []skillInstallTarget {
	targets := make([]skillInstallTarget, 0, len(tools))

	for _, toolName := range tools {
		dirs, ok := skillDirectories[toolName]
		if !ok {
			continue
		}

		// dirs[0] = project-level, dirs[1] = user-level (global)
		idx := 0
		if global {
			idx = 1
		}

		if idx < len(dirs) {
			targets = append(targets, skillInstallTarget{
				tool:   toolName,
				path:   expandHome(dirs[idx]),
				global: global,
			})
		}
	}

	return targets
}

// expandHome replaces a leading ~ with the user's home directory.
func expandHome(path string) string {
	if !strings.HasPrefix(path, "~") {
		return path
	}

	home, err := os.UserHomeDir()
	if err != nil {
		// Fallback for edge cases
		if runtime.GOOS == "windows" {
			home = os.Getenv("USERPROFILE")
		} else {
			home = os.Getenv("HOME")
		}
	}

	return filepath.Join(home, path[1:])
}
