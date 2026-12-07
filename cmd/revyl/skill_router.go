package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/revyl/cli/internal/agentinfo"
	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/skillcatalog"
	"github.com/revyl/cli/internal/skillguide"
	"github.com/revyl/cli/internal/ui"
	"github.com/revyl/cli/skills"
)

// Skill layouts, recorded as the bounded skill_layout analytics value.
const (
	skillLayoutRouter = "router"
	skillLayoutLeaf   = "leaf"
	skillLayoutMixed  = "mixed"
	skillLayoutNone   = "none"
)

var skillReferenceNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// guideShowTarget resolves `revyl skill show <guide>` to the guide and the
// embedded file that holds its text. The router itself resolves to
// skillguide.Router and its SKILL.md; a revstack skill resolves to its own
// package with no guide.
func guideShowTarget(name, reference string) (skillguide.Guide, string, string, error) {
	name = strings.TrimSpace(name)
	if name == skillguide.RouterPackage || name == string(skillguide.Router) {
		if reference != "" {
			return "", "", "", fmt.Errorf("--reference needs a guide name, such as auth-bypass")
		}
		return skillguide.Router, skillguide.RouterPackage, skills.SkillFileName, nil
	}
	if skills.IsRevstackSkill(name) {
		if reference == "" {
			return "", name, skills.SkillFileName, nil
		}
		if !skillReferenceNamePattern.MatchString(reference) {
			return "", "", "", fmt.Errorf("invalid --reference %q; pass a reference name such as report", reference)
		}
		return "", name, skills.RouterReferenceDir + "/" + reference + ".md", nil
	}
	info, ok := skillguide.Lookup(name)
	if !ok {
		return "", "", "", fmt.Errorf("unknown guide %q. Guides: %s; revstack skills: %s", name, strings.Join(guideNames(), ", "), strings.Join(skills.Revstack().SkillNames(), ", "))
	}
	if reference != "" {
		if !skillReferenceNamePattern.MatchString(reference) {
			return "", "", "", fmt.Errorf("invalid --reference %q; pass a reference name such as web", reference)
		}
		packageName := skillguide.RouterPackage
		if info.ExplicitOnly {
			packageName = info.Package
		}
		return info.Guide, packageName, skills.RouterReferenceDir + "/" + reference + ".md", nil
	}
	if info.ExplicitOnly {
		return info.Guide, info.Package, skills.SkillFileName, nil
	}
	return info.Guide, skillguide.RouterPackage, info.ReferencePath(), nil
}

func guideNames() []string {
	names := []string{}
	for _, info := range skillguide.All() {
		names = append(names, string(info.Guide))
	}
	return names
}

// skillGuideForPackage maps a shipped package to its guide for the bounded
// skill_guide property, or "" for packages outside the CLI guide set.
func skillGuideForPackage(name string) skillguide.Guide {
	if name == skillguide.RouterPackage {
		return skillguide.Router
	}
	if info, ok := skillguide.Lookup(name); ok && info.Package == name {
		return info.Guide
	}
	return ""
}

func recordSkillShown(cmd *cobra.Command, guide skillguide.Guide) {
	completion := analytics.CommandCompletion{Domain: "skill_show", DomainStatus: "shown"}
	if guide != "" {
		completion.Properties = map[string]interface{}{"skill_guide": string(guide)}
	}
	analytics.SetCommandCompletion(cmd.Context(), completion)
}

// skillLayoutForNames classifies a set of Revyl skill package names: the
// router, separate top-level guides, both, or neither.
func skillLayoutForNames(names []string, routerHasReferences bool) string {
	router, leaf := false, false
	for _, name := range names {
		switch {
		case name == skillguide.RouterPackage && routerHasReferences:
			router = true
		case name == skillguide.RouterPackage, skillcatalog.IncludedInRouter(name):
			leaf = true
		}
	}
	switch {
	case router && leaf:
		return skillLayoutMixed
	case router:
		return skillLayoutRouter
	case leaf:
		return skillLayoutLeaf
	default:
		return skillLayoutNone
	}
}

// skillScopeHealth describes the Revyl skills installed in one scope.
type skillScopeHealth struct {
	Scope  string
	Layout string
	// Stale reports a Revyl-managed package installed by a different CLI
	// version than this one.
	Stale bool
}

func inspectSkillScope(global bool) (skillScopeHealth, error) {
	health := skillScopeHealth{Scope: "project", Layout: skillLayoutNone}
	if global {
		health.Scope = "global"
	}
	installed, err := installedSkillPaths(global)
	if err != nil {
		return health, err
	}
	names := make([]string, 0, len(installed))
	routerHasReferences := false
	for _, entry := range installed {
		names = append(names, entry.Name)
		if entry.Name == skillguide.RouterPackage {
			if _, err := os.Stat(filepath.Join(entry.Path, skills.RouterReferenceDir)); err == nil {
				routerHasReferences = true
			}
		}
		if state, err := readInstalledSkillState(entry.Path); err == nil && state.CLIVersion != version {
			health.Stale = true
		}
	}
	health.Layout = skillLayoutForNames(names, routerHasReferences)
	return health, nil
}

// skillToolingSummary is one line naming the installed Revyl skill layout per
// scope and the commands that bring each scope up to date, or "" when the
// scopes cannot be read.
func skillToolingSummary() string {
	parts := []string{}
	commands := []string{}
	for _, global := range []bool{false, true} {
		health, err := inspectSkillScope(global)
		if err != nil {
			return ""
		}
		part := health.Scope + "=" + health.Layout
		if health.Stale {
			part += " (older than this CLI)"
		}
		parts = append(parts, part)
		consolidate := health.Layout == skillLayoutLeaf || health.Layout == skillLayoutMixed
		if !consolidate && !health.Stale {
			continue
		}
		command := "revyl skill update"
		if global {
			command += " --global"
		}
		if consolidate {
			command += " --consolidate"
		}
		commands = append(commands, command)
	}
	line := "Revyl skills " + strings.Join(parts, ", ") + "."
	if len(commands) > 0 {
		line += " Run: " + strings.Join(commands, " and ")
	}
	return line
}

// printAgentToolingLine adds the Agent tooling line to `revyl --help` for a
// detected coding agent, on stderr so help text on stdout never changes.
func printAgentToolingLine(stderr io.Writer, cmd *cobra.Command) {
	if cmd == nil || cmd.HasParent() || agentinfo.Detect().Name == "" || skillPointerSilenced(cmd) {
		return
	}
	if summary := skillToolingSummary(); summary != "" {
		fmt.Fprintln(stderr, "Agent tooling: "+summary)
	}
}

func installAgentToolingHelp(root *cobra.Command) {
	defaultHelp := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		defaultHelp(cmd, args)
		printAgentToolingLine(cmd.ErrOrStderr(), cmd)
	})
}

// skillListingChars sums the name and description characters that hosts list
// for the model-invocable Revyl skills installed in a scope.
func skillListingChars(global bool) (int, error) {
	installed, err := installedSkillPaths(global)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, entry := range installed {
		if _, known := skillcatalog.Get(entry.Name); !known {
			continue
		}
		content, err := os.ReadFile(filepath.Join(entry.Path, skills.SkillFileName))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		parts := strings.SplitN(string(content), "---\n", 3)
		if len(parts) != 3 || parts[0] != "" {
			continue
		}
		var frontmatter struct {
			Name                   string `yaml:"name"`
			Description            string `yaml:"description"`
			DisableModelInvocation bool   `yaml:"disable-model-invocation"`
		}
		if yaml.Unmarshal([]byte(parts[1]), &frontmatter) != nil || frontmatter.DisableModelInvocation {
			continue
		}
		total += len(frontmatter.Name) + len(frontmatter.Description)
	}
	return total, nil
}

// consolidateSkills installs the router beside every separately installed
// guide it now carries in a scope, then removes the unmodified Revyl-managed
// copies of those guides. Edited or unmanaged copies are preserved and
// reported, as `skill update` does.
func consolidateSkills(global bool) (skillInstallResult, []error, error) {
	result := skillInstallResult{Skills: []skillInstallEntry{}}
	root, err := os.Getwd()
	if global {
		root, err = os.UserHomeDir()
	}
	if err != nil {
		return result, nil, err
	}
	before, err := skillListingChars(global)
	if err != nil {
		return result, nil, err
	}
	installed, err := installedSkillPaths(global)
	if err != nil {
		return result, nil, err
	}
	router, _ := skillcatalog.Get(skillguide.RouterPackage)
	leavesByBase := map[string][]skillInstallEntry{}
	bases := []string{}
	for _, entry := range installed {
		if !skillcatalog.IncludedInRouter(entry.Name) {
			continue
		}
		base := filepath.Dir(entry.Path)
		if _, seen := leavesByBase[base]; !seen {
			bases = append(bases, base)
		}
		leavesByBase[base] = append(leavesByBase[base], entry)
	}
	agentLinks := resolveAgentSkillLinks(root)
	var failures []error
	removed := map[string]string{}
	for _, base := range bases {
		routerEntry := skillInstallEntry{Name: router.Name, Path: filepath.Join(base, router.Name), Status: "installed"}
		force := false
		if _, statErr := os.Lstat(routerEntry.Path); statErr == nil {
			if err := validateManagedSkill(routerEntry.Path, router.Name); err != nil {
				routerEntry.Status = "preserved"
				routerEntry.Reason = err.Error()
			} else {
				routerEntry.Status = "updated"
				force = true
			}
		}
		if routerEntry.Status != "preserved" {
			if _, _, err := installSkillTo(base, router, force); err != nil {
				routerEntry.Status = "failed"
				routerEntry.Reason = err.Error()
			}
		}
		result.Skills = append(result.Skills, routerEntry)
		ui.PrintInfo("%s: %s (%s)", routerEntry.Name, routerEntry.Status, routerEntry.Path)
		if routerEntry.Status == "preserved" || routerEntry.Status == "failed" {
			failures = append(failures, fmt.Errorf("%s: %s; separately installed guides were kept", router.Name, routerEntry.Reason))
			continue
		}
		for _, leaf := range leavesByBase[base] {
			if err := validateManagedSkill(leaf.Path, leaf.Name); err != nil {
				leaf.Status = "preserved"
				leaf.Reason = err.Error()
				failures = append(failures, fmt.Errorf("%s: %w", leaf.Name, err))
			} else if resolved, err := filepath.EvalSymlinks(leaf.Path); err != nil {
				leaf.Status = "failed"
				leaf.Reason = err.Error()
				failures = append(failures, fmt.Errorf("%s: %w", leaf.Name, err))
			} else if err := os.RemoveAll(leaf.Path); err != nil {
				leaf.Status = "failed"
				leaf.Reason = err.Error()
				failures = append(failures, fmt.Errorf("%s: %w", leaf.Name, err))
			} else {
				leaf.Status = "removed"
				removed[resolved] = filepath.Join(base, router.Name)
			}
			result.Skills = append(result.Skills, leaf)
			ui.PrintInfo("%s: %s", leaf.Name, leaf.Status)
		}
	}
	failures = append(failures, relinkConsolidatedSkills(agentLinks, removed)...)
	after, err := skillListingChars(global)
	if err != nil {
		return result, failures, err
	}
	result.ListingCharsBefore = &before
	result.ListingCharsAfter = &after
	return result, failures, nil
}

// resolveAgentSkillLinks maps each agent directory to its skill links and the
// fully resolved package each reaches, taken before consolidation removes
// anything so links chained through other links still resolve.
func resolveAgentSkillLinks(root string) map[string]map[string]string {
	links := map[string]map[string]string{}
	for _, agentDir := range []string{".cursor", ".claude", ".codex"} {
		dir := filepath.Join(root, agentDir, "skills")
		links[dir] = map[string]string{}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.Type()&os.ModeSymlink == 0 {
				continue
			}
			link := filepath.Join(dir, entry.Name())
			if target, err := filepath.EvalSymlinks(link); err == nil {
				links[dir][link] = target
			}
		}
	}
	return links
}

// relinkConsolidatedSkills removes agent-directory links, under any name, that
// reached a removed guide (keyed by its resolved path) and links the router in
// their place unless the directory already reaches one.
func relinkConsolidatedSkills(agentLinks map[string]map[string]string, removed map[string]string) []error {
	var failures []error
	for dir, links := range agentLinks {
		routerDir := ""
		for link, target := range links {
			router, ok := removed[target]
			if !ok {
				continue
			}
			if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
				continue
			}
			routerDir = router
		}
		if routerDir == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, skillguide.RouterPackage, skills.SkillFileName)); err == nil {
			continue
		}
		if err := linkSkillForTarget(skillInstallTarget{tool: "claude", path: dir}, skillguide.RouterPackage, routerDir); err != nil {
			failures = append(failures, err)
		}
	}
	return failures
}
