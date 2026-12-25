package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/skillcatalog"
	"github.com/revyl/cli/internal/ui"
	"github.com/revyl/cli/skills"
)

var (
	skillInstallAll        bool
	skillInstallYes        bool
	skillInstallCopy       bool
	skillInstallJSON       bool
	skillInstallAgents     []string
	skillListAll           bool
	skillListInstalled     bool
	skillListJSON          bool
	skillUpdateGlobal      bool
	skillUpdateJSON        bool
	skillUpdateConsolidate bool
	skillInstallAgentsMD   bool
	skillInstallNoAgentsMD bool
	skillUpdateNoAgentsMD  bool
	skillInputIsTTY        = ui.IsInteractive
	selectAgentSkills      = ui.MultiSelect
	confirmSkillPlan       = ui.PromptConfirm
)

type skillInstallEntry struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	// Source is the repository and commit a vendored package came from,
	// such as RevylAI/revstack@<commit>.
	Source string `json:"source,omitempty"`
}

type skillInstallResult struct {
	Skills    []skillInstallEntry `json:"skills"`
	Selection string              `json:"selection,omitempty"`
	// Set only by `skill update --consolidate`: the name and description
	// characters hosts list for the scope's model-invocable Revyl skills.
	ListingCharsBefore *int `json:"listing_chars_before,omitempty"`
	ListingCharsAfter  *int `json:"listing_chars_after,omitempty"`
}

const skillSelectionDefault = "default"

var errSharedSkillStorageUnavailable = errors.New("shared skill storage is unavailable")

var skillUpdateCmd = &cobra.Command{
	Use:   "update [skill-name...]",
	Short: "Update installed Revyl-managed skills without overwriting local edits",
	Long: `Update installed, unmodified Revyl skill packages from this CLI version.
Unmanaged packages and local edits are preserved. No additional skills are
installed. In project scope it refreshes the Revyl skill index in the
repository root's AGENTS.md (or CLAUDE.md), and adds it when Revyl skills are
installed; --no-agents-md skips both.

--consolidate installs the revyl-cli router wherever separately installed
revyl-cli-<guide> skills it now carries are present, then removes the
unmodified Revyl-managed copies of those skills, and then refreshes every other
installed package as plain update does. Edited copies are preserved and
reported. It prints the listing size of the scope's Revyl skills before and
after.

EXAMPLES:
  revyl skill update
  revyl skill update --consolidate
  revyl skill update --consolidate --global`,
	RunE: runSkillUpdate,
}

func init() {
	skillInstallCmd.Aliases = []string{"add"}
	skillInstallCmd.Flags().Var(skillInstallCmd.Flags().Lookup("name").Value, "skill", "Skill name(s) to install (alias of --name)")
	skillListCmd.Flags().BoolVar(&skillListAll, "all", false, "Include optional and compatibility skills")
	skillListCmd.Flags().BoolVar(&skillListInstalled, "installed", false, "List installed project and global skills")
	skillListCmd.Flags().BoolVar(&skillListJSON, "json", false, "Output structured JSON")
	skillUpdateCmd.Flags().BoolVar(&skillUpdateGlobal, "global", false, "Update global skills instead of project skills")
	skillUpdateCmd.Flags().BoolVar(&skillUpdateJSON, "json", false, "Output structured JSON")
	skillUpdateCmd.Flags().BoolVar(&skillUpdateConsolidate, "consolidate", false, "Install the revyl-cli router and remove unmodified separate copies of the guides it carries")
	skillInstallCmd.Flags().BoolVar(&skillInstallNoAgentsMD, "no-agents-md", false, "Do not write the short Revyl skill index into the repository root's AGENTS.md (or CLAUDE.md when that is its only instruction file)")
	skillInstallCmd.Flags().BoolVar(&skillInstallAgentsMD, "agents-md", false, "Write the Revyl skill index into the repository root's instruction file (the default for project installs)")
	_ = skillInstallCmd.Flags().MarkHidden("agents-md")
	skillUpdateCmd.Flags().BoolVar(&skillUpdateNoAgentsMD, "no-agents-md", false, "Do not add or refresh the Revyl skill index in the repository root's AGENTS.md (or CLAUDE.md)")
	skillCmd.AddCommand(skillUpdateCmd)
}

func chooseInstallSkills(names []string) (selected []skillcatalog.Skill, usedDefault bool, err error) {
	if skillInstallAll {
		if len(names) > 0 || skillInstallCLI || skillInstallMCP {
			return nil, false, fmt.Errorf("--all cannot be combined with --name, --skill, --cli, or --mcp")
		}
		return skillcatalog.Revyl(), false, nil
	}
	if len(names) > 0 || skillInstallCLI || skillInstallMCP {
		selected, err = resolveInstallSkills(names)
		return selected, false, err
	}
	if skillInstallYes || skillInstallJSON || !skillInputIsTTY() {
		return skillcatalog.DefaultInstall(), true, nil
	}
	selected, err = promptSkillSelection()
	return selected, false, err
}

func promptSkillSelection() ([]skillcatalog.Skill, error) {
	options := make([]ui.SelectOption, 0, len(skillcatalog.All()))
	recommended := make(map[string]bool)
	defaults := make([]string, 0, len(skillcatalog.DefaultInstall()))
	for _, skill := range skillcatalog.DefaultInstall() {
		recommended[skill.Name] = true
		defaults = append(defaults, skill.Name)
		options = append(options, ui.SelectOption{Label: skill.Name, Value: skill.Name, Description: skill.Description})
	}
	if revstack, ok := skillcatalog.Bundle(skills.RevstackBundle); ok {
		options = append(options, ui.SelectOption{Label: skills.RevstackBundle + " (optional)", Value: skills.RevstackBundle, Description: fmt.Sprintf("All %d revstack slash skills for proving changes on Revyl: %s", len(revstack), strings.Join(skillNames(revstack), ", "))})
	}
	for _, skill := range skillcatalog.All() {
		if !recommended[skill.Name] {
			options = append(options, ui.SelectOption{Label: skill.Name + " (optional)", Value: skill.Name, Description: skill.Description})
		}
	}
	selected, err := selectAgentSkills("Choose skills to install (recommended skills are preselected; none selected skips installation)", options, defaults)
	if err != nil || len(selected) == 0 {
		return nil, err
	}
	result := make([]skillcatalog.Skill, 0, len(selected))
	seen := make(map[string]bool, len(selected))
	for _, name := range selected {
		chosen, isBundle := skillcatalog.Bundle(name)
		if !isBundle {
			skill, ok := skillcatalog.Get(name)
			if !ok {
				return nil, fmt.Errorf("unknown selected skill %q", name)
			}
			chosen = []skillcatalog.Skill{skill}
		}
		for _, skill := range chosen {
			if !seen[skill.Name] {
				seen[skill.Name] = true
				result = append(result, skill)
			}
		}
	}
	return result, nil
}

func skillNames(selected []skillcatalog.Skill) []string {
	names := make([]string, 0, len(selected))
	for _, skill := range selected {
		names = append(names, skill.Name)
	}
	return names
}

func chooseSkillTargets() ([]skillInstallTarget, error) {
	explicitFlag := skillInstallCursor || skillInstallClaude || skillInstallCodex || skillInstallOpenCode
	explicit := explicitFlag || len(skillInstallAgents) > 0
	tools := make([]string, 0, 3)
	for _, agent := range skillInstallAgents {
		switch agent {
		case "cursor", "codex", "opencode":
			tools = append(tools, agent)
		case "claude", "claude-code":
			tools = append(tools, "claude")
		default:
			return nil, fmt.Errorf("unknown agent %q; choose cursor, codex, claude-code, or opencode", agent)
		}
	}
	targets := resolveInstallTargets()
	if explicit {
		if explicitFlag {
			for _, target := range targets {
				tools = append(tools, target.tool)
			}
		}
	} else {
		for _, target := range targets {
			tools = append(tools, target.tool)
		}
		interactive := skillInputIsTTY() && !skillInstallYes && !skillInstallJSON
		if len(tools) == 0 {
			tools = []string{"codex", "cursor"}
			if !interactive {
				ui.PrintInfo("No agent directory detected; installing for Cursor and Codex. Pass --agent cursor, codex, claude-code, or opencode to choose.")
			}
		}
		if interactive {
			options := []ui.SelectOption{
				{Label: "Cursor", Value: "cursor", Description: "Discovers the shared .agents/skills directory"},
				{Label: "Claude Code", Value: "claude", Description: "Uses per-skill compatibility links in .claude/skills"},
				{Label: "Codex", Value: "codex", Description: "Discovers the shared .agents/skills directory"},
				{Label: "OpenCode", Value: "opencode", Description: "Discovers the shared .agents/skills directory"},
			}
			var err error
			tools, err = selectAgentSkills("Choose agent integrations", options, tools)
			if err != nil {
				return nil, err
			}
		}
	}
	if len(tools) == 0 {
		return nil, fmt.Errorf("no agent selected or detected; pass --agent cursor, --agent codex, --agent claude-code, or --agent opencode")
	}
	sort.Strings(tools)
	unique := tools[:0]
	for _, tool := range tools {
		if len(unique) == 0 || unique[len(unique)-1] != tool {
			unique = append(unique, tool)
		}
	}
	return resolveDirectoriesForScope(unique, skillInstallGlobal), nil
}

func installSelectedSkills(cmd *cobra.Command, names []string) (returnErr error) {
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "skill_install", DomainStatus: "failed"})
	defer func() {
		if errors.Is(returnErr, ui.ErrSelectionCancelled) {
			completion := analytics.CommandCompletion{ExitCode: 1, Domain: "skill_install", DomainStatus: "cancelled"}
			analytics.SetCommandCompletion(cmd.Context(), completion)
			returnErr = analytics.CompletedWithExitCode(returnErr, completion)
		}
	}()
	if skillInstallAgentsMD && skillInstallNoAgentsMD {
		return fmt.Errorf("--agents-md and --no-agents-md cannot be combined")
	}
	selected, usedDefault, err := chooseInstallSkills(names)
	if err != nil {
		return err
	}
	if len(selected) == 0 {
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "skill_install", DomainStatus: "skipped"})
		ui.PrintInfo("No skills selected; nothing changed.")
		return nil
	}
	if usedDefault {
		selectedNames := make([]string, 0, len(selected))
		for _, skill := range selected {
			selectedNames = append(selectedNames, skill.Name)
		}
		ui.PrintInfo("No skills selected; installing the recommended set: %s. Use --name <skill> to choose specific skills, revstack for the revstack skills, or --all for every CLI and MCP skill.", strings.Join(selectedNames, ", "))
	}
	targets, err := chooseSkillTargets()
	if err != nil {
		return err
	}
	confirmPlan := skillInputIsTTY() && !skillInstallYes && !skillInstallJSON
	if confirmPlan {
		for _, selectedSkill := range selected {
			ui.PrintInfo("  %s", selectedSkill.Name)
		}
		if skillInstallCopy {
			ui.PrintInfo("Copy packages to the selected agent directories.")
		} else {
			ui.PrintInfo("Shared packages: %s", skillCanonicalBase(targets[0]))
			ui.PrintDim("Other agents that read .agents/skills can also discover these packages.")
		}
		for _, target := range targets {
			ui.PrintDim("  Agent: %s", target.tool)
		}
		if !skillInstallGlobal && !skillInstallNoAgentsMD && revstackSkillCount(selected) < len(selected) {
			if root, name, _, err := skillIndexLocation(); err == nil && root != "" {
				ui.PrintDim("Revyl skill index: %s (--no-agents-md skips it)", filepath.Join(root, name))
			}
		}
		if skillInstallForce {
			ui.PrintWarning("--force replaces the selected existing packages, including local edits.")
		}
		confirmed, confirmErr := confirmSkillPlan("Install the selected skills?", true)
		if confirmErr != nil {
			return confirmErr
		}
		if !confirmed {
			analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "skill_install", DomainStatus: "skipped"})
			return nil
		}
	}
	result, installErr := applySkillInstall(targets, selected, skillInstallForce, skillInstallCopy)
	if errors.Is(installErr, errSharedSkillStorageUnavailable) && !confirmPlan && existingSkillLink(targets, selected) == "" {
		ui.PrintWarning("%v; continuing with --copy", installErr)
		result, installErr = applySkillInstall(targets, selected, skillInstallForce, true)
	}
	if usedDefault {
		result.Selection = skillSelectionDefault
	}
	if skillInstallJSON {
		if err := json.NewEncoder(rawCommandStdout(cmd)).Encode(result); err != nil {
			return err
		}
	}
	onlyRevstack := revstackSkillCount(selected) == len(selected)
	if installErr == nil && !skillInstallGlobal && !skillInstallNoAgentsMD && !onlyRevstack {
		path, err := writeSkillIndex(true, skillInstallForce)
		reportSkillIndexWrite(path, err, skillInstallJSON)
	}
	if installErr == nil {
		status := "unchanged"
		for _, entry := range result.Skills {
			if entry.Status == "installed" {
				status = "installed"
			}
		}
		completion := analytics.CommandCompletion{Domain: "skill_install", DomainStatus: status, Properties: map[string]interface{}{}}
		if health, err := inspectSkillScope(skillInstallGlobal); err == nil && health.Layout != skillLayoutNone {
			completion.Properties["skill_layout"] = health.Layout
		}
		if count := revstackSkillCount(selected); count > 0 {
			completion.Properties["revstack_skill_count"] = count
		}
		if len(completion.Properties) == 0 {
			completion.Properties = nil
		}
		analytics.SetCommandCompletion(cmd.Context(), completion)
	}
	return installErr
}

// revstackSkillCount is the bounded revstack_skill_count analytics value: how
// many of the selected skills are revstack skills.
func revstackSkillCount(selected []skillcatalog.Skill) int {
	count := 0
	for _, skill := range selected {
		if skill.Bundle == skills.RevstackBundle {
			count++
		}
	}
	return count
}

// reportSkillIndexWrite prints the one stderr line for a skill index write;
// --json and --quiet silence it. A failed write warns without failing the
// command, since the skills themselves are installed.
func reportSkillIndexWrite(path string, err error, jsonOutput bool) {
	if err != nil {
		ui.PrintWarning("Could not write the Revyl skill index: %v", err)
		return
	}
	if path != "" && !jsonOutput {
		ui.PrintInfo("Wrote the Revyl skill index to %s; pass --no-agents-md to skip it.", path)
	}
}

func existingSkillLink(targets []skillInstallTarget, selected []skillcatalog.Skill) string {
	for _, target := range targets {
		for _, skill := range selected {
			path := filepath.Join(target.path, skill.Name)
			if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
				return path
			}
		}
	}
	return ""
}

func legacySkillConflictError(conflicts []string, link string) error {
	listed := strings.Join(conflicts, ", ")
	if link == "" {
		return fmt.Errorf("%w: existing installation at %s is preserved; move it aside before shared installation, or use --copy to keep its current location", errSharedSkillStorageUnavailable, listed)
	}
	moves := make([]string, 0, len(conflicts))
	for _, conflict := range conflicts {
		preserved := filepath.Join(filepath.Dir(filepath.Dir(conflict)), filepath.Base(conflict)+".backup")
		moves = append(moves, "mv "+quoteCLIRecoveryArgument(conflict)+" "+quoteCLIRecoveryArgument(preserved))
	}
	return fmt.Errorf("%w: existing installation at %s is preserved, and --copy cannot replace the shared link at %s; move the preserved packages out of their skills directories (%s), then rerun this command", errSharedSkillStorageUnavailable, listed, link, strings.Join(moves, "; "))
}

func applySkillInstall(targets []skillInstallTarget, selected []skillcatalog.Skill, force, copyMode bool) (skillInstallResult, error) {
	result := skillInstallResult{Skills: []skillInstallEntry{}}
	if len(targets) == 0 || len(selected) == 0 {
		return result, fmt.Errorf("an installation requires at least one skill and one target")
	}
	for _, target := range targets {
		root := filepath.Dir(filepath.Dir(target.path))
		if err := validateSkillDestination(target.path, root); err != nil {
			return result, err
		}
		if !copyMode {
			if err := validateSkillDestination(skillCanonicalBase(target), root); err != nil {
				return result, err
			}
		}
	}
	if copyMode {
		if link := existingSkillLink(targets, selected); link != "" {
			return result, fmt.Errorf("%s links to shared skill storage, which --copy cannot replace; rerun without --copy to update the shared packages", link)
		}
	} else {
		var conflicts []string
		seenConflicts := make(map[string]bool)
		for _, target := range targets {
			for _, skill := range selected {
				legacyNames := []string{skill.Name}
				if skill.Name == "revyl-cli-auth-bypass" {
					legacyNames = append(legacyNames, skillcatalog.AuthBypassLeafAliases()...)
				}
				for _, agentDir := range []string{".cursor", ".claude", ".codex"} {
					for _, name := range legacyNames {
						legacy := filepath.Join(filepath.Dir(filepath.Dir(target.path)), agentDir, "skills", name)
						if _, err := os.Lstat(legacy); errors.Is(err, os.ErrNotExist) {
							continue
						} else if err != nil {
							return result, err
						}
						actual, actualErr := filepath.EvalSymlinks(legacy)
						canonical, canonicalErr := filepath.EvalSymlinks(filepath.Join(skillCanonicalBase(target), skill.Name))
						if (actualErr != nil || canonicalErr != nil || actual != canonical) && !seenConflicts[legacy] {
							seenConflicts[legacy] = true
							conflicts = append(conflicts, legacy)
						}
					}
				}
			}
		}
		if len(conflicts) > 0 {
			return result, legacySkillConflictError(conflicts, existingSkillLink(targets, selected))
		}
		for _, target := range targets {
			if err := validateSkillLinkSupport(target, selected); err != nil {
				return result, err
			}
		}
	}
	seen := make(map[string]bool)
	var failures []error
	for _, target := range targets {
		base := skillCanonicalBase(target)
		if copyMode {
			base = target.path
		}
		for _, skill := range selected {
			dir := filepath.Join(base, skill.Name)
			key, err := filepath.Abs(dir)
			if err != nil {
				failures = append(failures, err)
				continue
			}
			if !seen[key] {
				path, wrote, err := installSkillTo(base, skill, force)
				status := "unchanged"
				if wrote {
					status = "installed"
				}
				if err != nil {
					status = "failed"
					failures = append(failures, fmt.Errorf("%s: %w", skill.Name, err))
				}
				entry := skillInstallEntry{Name: skill.Name, Path: filepath.Dir(path), Status: status}
				if err != nil {
					entry.Reason = err.Error()
				}
				result.Skills = append(result.Skills, entry)
				if err != nil {
					continue
				}
				seen[key] = true
				ui.PrintInfo("%s: %s (%s)", skill.Name, status, path)
			}
			if !copyMode {
				if err := linkSkillForTarget(target, skill.Name, dir); err != nil {
					failures = append(failures, err)
					result.Skills = append(result.Skills, skillInstallEntry{Name: skill.Name, Path: filepath.Join(target.path, skill.Name), Status: "failed", Reason: err.Error()})
				}
			}
		}
	}
	if len(failures) == 0 {
		ui.PrintDim("Reload your agent's skills or restart it if the new skills do not appear.")
	}
	return result, errors.Join(failures...)
}

func installedSkillPaths(global bool) ([]skillInstallEntry, error) {
	root, err := os.Getwd()
	if global {
		root, err = os.UserHomeDir()
	}
	if err != nil {
		return nil, err
	}
	result := []skillInstallEntry{}
	seen := make(map[string]bool)
	for _, toolDir := range []string{".agents", ".cursor", ".claude", ".codex"} {
		base := filepath.Join(root, toolDir, "skills")
		entries, err := os.ReadDir(base)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
				continue
			}
			path := filepath.Join(base, entry.Name())
			if err := validateSkillDestination(path, root); err != nil {
				return nil, err
			}
			realPath, err := filepath.EvalSymlinks(path)
			if err != nil {
				return nil, fmt.Errorf("resolve installed skill %s: %w", path, err)
			}
			if seen[realPath] {
				continue
			}
			skill, known := skillcatalog.Get(entry.Name())
			skillName := skill.Name
			state, stateErr := readInstalledSkillState(realPath)
			if known && skill.Bundle != "" && (stateErr != nil || state.Name != skill.Name) {
				continue
			}
			if !known {
				if errors.Is(stateErr, os.ErrNotExist) {
					continue
				}
				if source, ok := retiredRevstackSkill(realPath, entry.Name()); stateErr != nil && ok {
					stateErr, state = nil, installedSkillState{Name: entry.Name(), Source: source}
				}
				if stateErr != nil {
					return nil, fmt.Errorf("read installed skill %s: %w", path, stateErr)
				}
				skillName = state.Name
			}
			if _, err := os.Stat(filepath.Join(realPath, skillcatalog.SkillFileName)); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return nil, err
				}
				if _, stateErr := os.Lstat(filepath.Join(realPath, skillInstallStateFile)); errors.Is(stateErr, os.ErrNotExist) {
					continue
				} else if stateErr != nil {
					return nil, stateErr
				}
			}
			seen[realPath] = true
			installed := skillInstallEntry{Name: skillName, Path: realPath, Status: "installed"}
			if stateErr == nil {
				installed.Source = state.Source
			}
			result = append(result, installed)
		}
	}
	return result, nil
}

func runSkillUpdate(cmd *cobra.Command, names []string) error {
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "skill_update", DomainStatus: "failed"})
	if skillUpdateConsolidate && len(names) > 0 {
		return fmt.Errorf("--consolidate updates the whole scope and takes no skill names")
	}
	requested := make(map[string]bool, len(names))
	for _, name := range names {
		skill, ok := skillcatalog.Get(name)
		if !ok {
			return fmt.Errorf("unknown skill %q", name)
		}
		requested[skill.Name] = true
	}
	installed, err := installedSkillPaths(skillUpdateGlobal)
	if err != nil {
		return err
	}
	for name := range requested {
		found := false
		for _, entry := range installed {
			found = found || entry.Name == name
		}
		if !found {
			return fmt.Errorf("%s is not installed in this scope", name)
		}
	}
	if !skillUpdateGlobal && !skillUpdateNoAgentsMD {
		path, err := writeSkillIndex(len(installed) > 0, false)
		reportSkillIndexWrite(path, err, skillUpdateJSON)
	}
	if skillUpdateConsolidate {
		return runSkillConsolidate(cmd)
	}
	result, failures, err := refreshInstalledSkills(skillUpdateGlobal, requested, nil)
	if err != nil {
		return err
	}
	if len(result.Skills) == 0 && len(failures) == 0 {
		ui.PrintInfo("No installed skills in this scope; nothing changed.")
	}
	if skillUpdateJSON {
		if err := json.NewEncoder(rawCommandStdout(cmd)).Encode(result); err != nil {
			return err
		}
	}
	if len(failures) == 0 {
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "skill_update", DomainStatus: "completed"})
	}
	return errors.Join(failures...)
}

// retiredRevstackSkill reports whether skillDir holds a revstack skill Revyl
// installed that this build no longer embeds, and the source it came from.
func retiredRevstackSkill(skillDir, name string) (string, bool) {
	root, err := os.OpenRoot(skillDir)
	if err != nil {
		return "", false
	}
	defer root.Close()
	data, err := root.ReadFile(skillInstallStateFile)
	if err != nil || len(data) > 1024*1024 {
		return "", false
	}
	var record installedSkillState
	if json.Unmarshal(data, &record) != nil || record.Name != name {
		return "", false
	}
	prefix := skills.Revstack().Manifest.Repository + "@"
	return record.Source, strings.HasPrefix(record.Source, prefix)
}

// refreshInstalledSkills updates every installed, unmodified Revyl-managed
// package in a scope from this CLI version, limited to requested names when
// any are given and skipping the paths in skip. Edited or unmanaged packages
// are preserved and reported as failures.
func refreshInstalledSkills(global bool, requested, skip map[string]bool) (skillInstallResult, []error, error) {
	result := skillInstallResult{Skills: []skillInstallEntry{}}
	installed, err := installedSkillPaths(global)
	if err != nil {
		return result, nil, err
	}
	var failures []error
	for _, entry := range installed {
		if (len(requested) > 0 && !requested[entry.Name]) || skip[entry.Path] {
			continue
		}
		if _, known := skillcatalog.Get(entry.Name); !known {
			entry.Status = "preserved"
			entry.Reason = "no longer in the revstack skills this revyl build embeds; remove it if you no longer use it"
		} else if err := validateManagedSkill(entry.Path, entry.Name); err != nil {
			entry.Status = "preserved"
			entry.Reason = err.Error()
			failures = append(failures, fmt.Errorf("%s: %w", entry.Name, err))
		} else {
			skill, _ := skillcatalog.Get(entry.Name)
			_, _, err := installSkillTo(filepath.Dir(entry.Path), skill, true)
			entry.Status = "updated"
			if err != nil {
				entry.Status = "failed"
				entry.Reason = err.Error()
				failures = append(failures, fmt.Errorf("%s: %w", entry.Name, err))
			}
		}
		result.Skills = append(result.Skills, entry)
		ui.PrintInfo("%s: %s", entry.Name, entry.Status)
	}
	return result, failures, nil
}

// runSkillConsolidate replaces separate guides with the router, then
// refreshes every other package in the scope as plain skill update does, so
// one command brings the scope fully up to date.
func runSkillConsolidate(cmd *cobra.Command) error {
	result, failures, err := consolidateSkills(skillUpdateGlobal)
	if err != nil {
		return err
	}
	if len(result.Skills) == 0 {
		ui.PrintInfo("No separately installed Revyl guides in this scope; nothing to consolidate.")
	}
	handled := map[string]bool{}
	for _, entry := range result.Skills {
		handled[entry.Path] = true
	}
	refreshed, refreshFailures, err := refreshInstalledSkills(skillUpdateGlobal, nil, handled)
	if err != nil {
		return err
	}
	result.Skills = append(result.Skills, refreshed.Skills...)
	failures = append(failures, refreshFailures...)
	if result.ListingCharsAfter != nil {
		if after, err := skillListingChars(skillUpdateGlobal); err == nil {
			result.ListingCharsAfter = &after
		}
	}
	if result.ListingCharsBefore != nil && result.ListingCharsAfter != nil {
		ui.PrintInfo("Revyl skill listing: %d characters before, %d after (names and descriptions of model-invocable Revyl skills).", *result.ListingCharsBefore, *result.ListingCharsAfter)
	}
	if len(failures) == 0 && len(result.Skills) > 0 {
		ui.PrintDim("Reload your agent's skills or restart it if the change does not appear.")
	}
	if skillUpdateJSON {
		if err := json.NewEncoder(rawCommandStdout(cmd)).Encode(result); err != nil {
			return err
		}
	}
	if len(failures) == 0 {
		completion := analytics.CommandCompletion{Domain: "skill_update", DomainStatus: "completed"}
		if health, err := inspectSkillScope(skillUpdateGlobal); err == nil && health.Layout != skillLayoutNone {
			completion.Properties = map[string]interface{}{"skill_layout": health.Layout}
		}
		analytics.SetCommandCompletion(cmd.Context(), completion)
	}
	return errors.Join(failures...)
}

// skillBundleEntry is one bundled skill set in revyl skill list --json.
// Version and SHA256 describe what this build embeds; Embedded is false, with
// an empty skill list, for a build made without its bundle.
type skillBundleEntry struct {
	Name       string   `json:"name"`
	Repository string   `json:"repository"`
	Version    string   `json:"version,omitempty"`
	SHA256     string   `json:"sha256,omitempty"`
	Source     string   `json:"source,omitempty"`
	Embedded   bool     `json:"embedded"`
	Unpinned   bool     `json:"unpinned,omitempty"`
	Skills     []string `json:"skills"`
}

func revstackBundleEntry() skillBundleEntry {
	state := skills.Revstack()
	entry := skillBundleEntry{Name: skills.RevstackBundle, Repository: state.Manifest.Repository, Skills: state.SkillNames()}
	if stamp := state.Stamp; stamp != nil {
		entry.Version, entry.SHA256, entry.Source, entry.Embedded, entry.Unpinned = stamp.Version, stamp.SHA256, stamp.Source(), true, stamp.Unpinned
	}
	return entry
}

func printSkillCatalog(cmd *cobra.Command) error {
	if skillListInstalled {
		entries := []skillInstallEntry{}
		seen := make(map[string]bool)
		for _, global := range []bool{false, true} {
			installed, err := installedSkillPaths(global)
			if err != nil {
				return err
			}
			for _, entry := range installed {
				if !seen[entry.Path] {
					entries = append(entries, entry)
					seen[entry.Path] = true
				}
			}
		}
		if skillListJSON {
			return json.NewEncoder(rawCommandStdout(cmd)).Encode(skillInstallResult{Skills: entries})
		}
		for _, entry := range entries {
			line := entry.Name + "\t" + entry.Path
			if entry.Source != "" {
				line += "\t" + entry.Source
			}
			fmt.Fprintln(cmd.OutOrStdout(), line)
		}
		return nil
	}
	catalog := skillcatalog.Listed()
	if skillListAll {
		catalog = skillcatalog.All()
	}
	type catalogEntry struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		IncludedIn  string `json:"included_in,omitempty"`
		Optional    bool   `json:"optional,omitempty"`
	}
	recommended := map[string]bool{}
	for _, skill := range skillcatalog.DefaultInstall() {
		recommended[skill.Name] = true
	}
	entries := make([]catalogEntry, 0, len(catalog))
	for _, skill := range catalog {
		entry := catalogEntry{Name: skill.Name, Description: skill.Description, Optional: !recommended[skill.Name]}
		if skillcatalog.IncludedInRouter(skill.Name) {
			entry.IncludedIn = skillcatalog.CLIFamily()[0].Name
		}
		entries = append(entries, entry)
	}
	bundles := []skillBundleEntry{revstackBundleEntry()}
	if skillListJSON {
		return json.NewEncoder(rawCommandStdout(cmd)).Encode(struct {
			Skills  []catalogEntry     `json:"skills"`
			Bundles []skillBundleEntry `json:"bundles"`
		}{Skills: entries, Bundles: bundles})
	}
	for _, entry := range entries {
		name := entry.Name
		if entry.IncludedIn != "" {
			name += " (also inside " + entry.IncludedIn + ")"
		}
		if entry.Optional && entry.IncludedIn == "" {
			fmt.Fprintf(cmd.OutOrStdout(), "%s — %s Optional; install with revyl skill install --name %s\n", name, entry.Description, entry.Name)
			continue
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s — %s\n", name, entry.Description)
	}
	for _, bundle := range bundles {
		if !bundle.Embedded {
			ui.PrintDim("%s: not in this build of revyl (built without make revstack).", bundle.Name)
			continue
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s — %s from %s; install with revyl skill install %s\n", bundle.Name, strings.Join(bundle.Skills, ", "), bundle.Source, bundle.Name)
	}
	ui.PrintDim("revyl skill install installs the recommended skills, those not marked optional, unless you pass --name <skill> or --all. Use list --all for every optional skill.")
	if summary := skillToolingSummary(); summary != "" {
		ui.PrintInfo("Installed: %s", summary)
	}
	return nil
}
