package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/revyl/cli/internal/skillcatalog"
	"github.com/revyl/cli/internal/testutil"
)

func withSkillFamilyFlags(cli bool, mcp bool, fn func()) {
	prevCLI := skillInstallCLI
	prevMCP := skillInstallMCP
	skillInstallCLI = cli
	skillInstallMCP = mcp
	defer func() {
		skillInstallCLI = prevCLI
		skillInstallMCP = prevMCP
	}()
	fn()
}

var authBypassLeafSkillNames = skillcatalog.AuthBypassLeafAliases()

func defaultInstalledSkillNamesForTest() []string {
	return []string{"revyl-cli", "revyl-cli-auth-bypass", "revyl-cli-atlas-review"}
}

func installPublicSkillsForTools(tools []string, global bool, force bool) error {
	return installSkillsToTargets(resolveDirectoriesForScope(tools, global), skillcatalog.Public(), force)
}

func assertInstalledSkills(t *testing.T, baseDir string, names []string) {
	t.Helper()

	for _, name := range names {
		path := filepath.Join(baseDir, name, "SKILL.md")
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected %s to exist: %v", path, err)
		}
	}
}

func TestResolveInstallSkillsRequiresSelection(t *testing.T) {
	withSkillFamilyFlags(false, false, func() {
		selected, err := resolveInstallSkills(nil)
		if err == nil || len(selected) != 0 {
			t.Fatalf("missing selection installed skills: %v, err=%v", selected, err)
		}
	})
}

func TestPublicSkillListIsTheRouterAndExplicitOnlySkills(t *testing.T) {
	public := skillcatalog.Public()
	got := make([]string, 0, len(public))
	for _, sk := range public {
		got = append(got, sk.Name)
	}
	want := []string{"revyl-cli", "revyl-cli-auth-bypass", "revyl-cli-atlas-review"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("public skills = %v, want %v", got, want)
	}
}

func TestResolveInstallSkillsMCPFamilyOnly(t *testing.T) {
	withSkillFamilyFlags(false, true, func() {
		selected, err := resolveInstallSkills(nil)
		if err != nil {
			t.Fatalf("resolveInstallSkills(nil) error = %v", err)
		}
		if len(selected) == 0 {
			t.Fatal("expected at least one MCP skill")
		}
		for _, sk := range selected {
			if !strings.HasPrefix(sk.Name, skillFamilyMCPPrefix) {
				t.Fatalf("expected only MCP family skills, got %q", sk.Name)
			}
		}
	})
}

func TestResolveInstallSkillsBothFamilies(t *testing.T) {
	withSkillFamilyFlags(true, true, func() {
		selected, err := resolveInstallSkills(nil)
		if err != nil {
			t.Fatalf("resolveInstallSkills(nil) error = %v", err)
		}
		got := make([]string, 0, len(selected))
		for _, sk := range selected {
			got = append(got, sk.Name)
		}
		want := []string{"revyl-cli", "revyl-cli-auth-bypass", "revyl-cli-atlas-review", "revyl-mcp", "revyl-mcp-create", "revyl-mcp-analyze", "revyl-mcp-dev-loop", "revyl-mcp-artifacts"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("both families = %v, want %v", got, want)
		}
	})
}

func TestResolveInstallSkillsCLIFamilyIsTheRouterAndExplicitOnlySkills(t *testing.T) {
	withSkillFamilyFlags(true, false, func() {
		selected, err := resolveInstallSkills(nil)
		if err != nil {
			t.Fatalf("resolveInstallSkills(nil) error = %v", err)
		}
		got := make([]string, 0, len(selected))
		for _, sk := range selected {
			got = append(got, sk.Name)
		}
		if strings.Join(got, ",") != "revyl-cli,revyl-cli-auth-bypass,revyl-cli-atlas-review" {
			t.Fatalf("--cli = %v, want the router plus the explicit-only skills", got)
		}
	})
}

func TestResolveInstallSkillsRejectsMixedSelectors(t *testing.T) {
	withSkillFamilyFlags(false, true, func() {
		_, err := resolveInstallSkills([]string{"revyl-cli"})
		if err == nil {
			t.Fatal("expected error when --name is combined with --mcp/--cli selectors")
		}
	})
}

func TestResolveInstallSkillsByName(t *testing.T) {
	withSkillFamilyFlags(false, false, func() {
		selected, err := resolveInstallSkills([]string{"revyl-cli", "revyl-cli-dev-loop", "revyl-cli"})
		if err != nil {
			t.Fatalf("resolveInstallSkills(names) error = %v", err)
		}
		if len(selected) != 2 {
			t.Fatalf("expected duplicate names to be deduped to 2 skills, got %d", len(selected))
		}
	})
}

func TestResolveAtlasReviewLeafByName(t *testing.T) {
	withSkillFamilyFlags(false, false, func() {
		selected, err := resolveInstallSkills([]string{"revyl-cli-atlas-review"})
		if err != nil {
			t.Fatalf("resolveInstallSkills(name) error = %v", err)
		}
		if len(selected) != 1 || selected[0].Name != "revyl-cli-atlas-review" {
			t.Fatalf("selected = %#v", selected)
		}
		if !strings.Contains(selected[0].Content, "explicitly asks") {
			t.Fatal("expected write authorization boundary in embedded skill")
		}
	})
}

func TestResolveInstallSkillsByNameAliasesAuthBypassLeaves(t *testing.T) {
	withSkillFamilyFlags(false, false, func() {
		selected, err := resolveInstallSkills([]string{"revyl-cli-auth-bypass-expo"})
		if err != nil {
			t.Fatalf("resolveInstallSkills(name) error = %v", err)
		}
		if len(selected) != 1 || selected[0].Name != "revyl-cli-auth-bypass" {
			t.Fatalf("selected = %#v, want only revyl-cli-auth-bypass", selected)
		}
		if !strings.Contains(selected[0].Content, "Expo Router") {
			t.Fatal("expected auth bypass skill content to mention Expo Router")
		}

		for _, name := range authBypassLeafSkillNames {
			aliased, err := resolveInstallSkills([]string{name})
			if err != nil {
				t.Fatalf("resolveInstallSkills(%q) error = %v", name, err)
			}
			if len(aliased) != 1 || aliased[0].Name != "revyl-cli-auth-bypass" {
				t.Fatalf("selected = %#v, want revyl-cli-auth-bypass for alias %s", aliased, name)
			}
		}

		deduped, err := resolveInstallSkills(append(authBypassLeafSkillNames, "revyl-cli-auth-bypass"))
		if err != nil {
			t.Fatalf("resolveInstallSkills(aliases+parent) error = %v", err)
		}
		if len(deduped) != 1 || deduped[0].Name != "revyl-cli-auth-bypass" {
			t.Fatalf("selected = %#v, want one parent skill after alias dedupe", deduped)
		}
	})
}

func TestResolveInstallSkillsByNameIncludesAuthBypassParent(t *testing.T) {
	withSkillFamilyFlags(false, false, func() {
		selected, err := resolveInstallSkills([]string{"revyl-cli-auth-bypass"})
		if err != nil {
			t.Fatalf("resolveInstallSkills(name) error = %v", err)
		}
		if len(selected) != 1 || selected[0].Name != "revyl-cli-auth-bypass" {
			t.Fatalf("selected = %#v, want only revyl-cli-auth-bypass", selected)
		}
		if !strings.Contains(selected[0].Content, "Implement for the Detected Stack") {
			t.Fatal("expected parent auth bypass skill to include stack implementation notes")
		}
		for _, name := range authBypassLeafSkillNames {
			if strings.Contains(selected[0].Content, name) {
				t.Fatalf("parent auth bypass skill still mentions retired leaf %s", name)
			}
		}
	})
}

func TestInstallSelectedAuthBypassLeafAliasesWritesParent(t *testing.T) {
	workDir := t.TempDir()
	target := filepath.Join(workDir, ".codex", "skills")

	selected, err := resolveInstallSkills(authBypassLeafSkillNames)
	if err != nil {
		t.Fatalf("resolveInstallSkills(names) error = %v", err)
	}
	if err := installSkillsToTargets([]skillInstallTarget{{tool: "codex", path: target}}, selected, true); err != nil {
		t.Fatalf("installSkillsToTargets() error = %v", err)
	}

	path := filepath.Join(workDir, ".agents", "skills", "revyl-cli-auth-bypass", "SKILL.md")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("expected installed parent skill at %s: %v", path, err)
	}
	if !strings.Contains(string(data), "REVYL_AUTH_BYPASS_TOKEN") {
		t.Fatal("installed parent skill content did not mention REVYL_AUTH_BYPASS_TOKEN")
	}
	for _, name := range authBypassLeafSkillNames {
		leafPath := filepath.Join(target, name, "SKILL.md")
		if _, err := os.Stat(leafPath); !os.IsNotExist(err) {
			t.Fatalf("expected retired leaf %s not to be installed, stat err = %v", name, err)
		}
	}
}

func TestInstallPublicSkillsPreservesAuthBypassLeafDirs(t *testing.T) {
	workDir := t.TempDir()
	withWorkingDir(t, workDir)
	target := filepath.Join(workDir, ".codex", "skills")
	for _, name := range authBypassLeafSkillNames {
		dir := filepath.Join(target, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir leaf dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("retired leaf"), 0o644); err != nil {
			t.Fatalf("write leaf skill: %v", err)
		}
	}

	if err := installPublicSkillsForTools([]string{"codex"}, false, true); err == nil {
		t.Fatal("expected a legacy alias conflict before shared installation")
	}

	if _, err := os.Stat(filepath.Join(workDir, ".agents")); !os.IsNotExist(err) {
		t.Fatalf("legacy conflict created shared storage: %v", err)
	}
	for _, name := range authBypassLeafSkillNames {
		data, err := os.ReadFile(filepath.Join(target, name, "SKILL.md"))
		if err != nil || string(data) != "retired leaf" {
			t.Fatalf("legacy leaf %s was modified, err = %v", name, err)
		}
	}
}

func TestInstallPublicSkillsForToolsWritesDefaultSkills(t *testing.T) {
	cases := []struct {
		tool      string
		skillsDir string
	}{
		{tool: "cursor", skillsDir: filepath.Join(".agents", "skills")},
		{tool: "claude", skillsDir: filepath.Join(".claude", "skills")},
		{tool: "codex", skillsDir: filepath.Join(".agents", "skills")},
	}

	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			workDir := t.TempDir()
			withWorkingDir(t, workDir)

			if err := installPublicSkillsForTools([]string{tc.tool}, false, true); err != nil {
				t.Fatalf("installPublicSkillsForTools() error = %v", err)
			}

			target := filepath.Join(workDir, tc.skillsDir)
			assertInstalledSkills(t, target, defaultInstalledSkillNamesForTest())

			compatPath := filepath.Join(target, "revyl-cli-analyze", "SKILL.md")
			if _, err := os.Stat(compatPath); !os.IsNotExist(err) {
				t.Fatalf("expected compatibility skill not to be installed by default, stat err = %v", err)
			}
		})
	}
}

func TestCursorProjectInstallDoesNotWriteCompanionRule(t *testing.T) {
	workDir := t.TempDir()
	withWorkingDir(t, workDir)

	if err := installPublicSkillsForTools([]string{"cursor"}, false, true); err != nil {
		t.Fatalf("installPublicSkillsForTools() error = %v", err)
	}

	rulePath := filepath.Join(workDir, ".cursor", "rules", cursorRuleFileName)
	if _, err := os.Stat(rulePath); !os.IsNotExist(err) {
		t.Fatalf("skill installation wrote a Cursor rule: %v", err)
	}
}

func TestCursorMCPInstallPreservesExistingCompanionRule(t *testing.T) {
	workDir := t.TempDir()
	withWorkingDir(t, workDir)
	target := skillInstallTarget{
		tool: "cursor",
		path: filepath.Join(workDir, ".cursor", "skills"),
	}

	rulePath := filepath.Join(workDir, ".cursor", "rules", cursorRuleFileName)
	if err := os.MkdirAll(filepath.Dir(rulePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rulePath, []byte("custom routing rule"), 0o644); err != nil {
		t.Fatal(err)
	}

	mcpSkills, err := resolveInstallSkillsByFamily(false, true)
	if err != nil {
		t.Fatalf("resolve MCP skills: %v", err)
	}
	if err := installSkillsToTargets([]skillInstallTarget{target}, mcpSkills, true); err != nil {
		t.Fatalf("install MCP skills: %v", err)
	}
	data, err := os.ReadFile(rulePath)
	if err != nil || string(data) != "custom routing rule" {
		t.Fatalf("MCP installation modified existing guidance: %v", err)
	}
}

func TestCursorGlobalInstallDoesNotWriteCompanionRule(t *testing.T) {
	workDir := t.TempDir()
	homeDir := t.TempDir()
	withWorkingDir(t, workDir)
	testutil.SetHomeDir(t, homeDir)

	if err := installPublicSkillsForTools([]string{"cursor"}, true, true); err != nil {
		t.Fatalf("installPublicSkillsForTools() error = %v", err)
	}

	assertInstalledSkills(t, filepath.Join(homeDir, ".agents", "skills"), defaultInstalledSkillNamesForTest())

	for _, rulePath := range []string{
		filepath.Join(workDir, ".cursor", "rules", cursorRuleFileName),
		filepath.Join(homeDir, ".cursor", "rules", cursorRuleFileName),
	} {
		if _, err := os.Stat(rulePath); !os.IsNotExist(err) {
			t.Fatalf("expected no global Cursor companion rule at %s, stat err = %v", rulePath, err)
		}
	}
}

func TestBrowserOrientedSkillContentIncludesNativeAgentBehavior(t *testing.T) {
	withSkillFamilyFlags(false, false, func() {
		selected, err := resolveInstallSkills([]string{"revyl-cli-atlas", "revyl-cli-create", "revyl-cli-auth-bypass"})
		if err != nil {
			t.Fatalf("resolveInstallSkills(nil) error = %v", err)
		}

		for _, sk := range selected {
			for _, want := range []string{"Native Agent Behavior", "Codex Browser", "Claude Code `.claude/skills`", "Cursor `.cursor/skills`"} {
				if !strings.Contains(sk.Content, want) {
					t.Fatalf("%s content did not contain %q", sk.Name, want)
				}
			}
			if sk.Name == "revyl-cli-atlas" {
				for _, want := range []string{
					"actually opens and reads the image",
					"--screenshot-dir",
					"Do not claim to understand the visible UI",
					"revyl atlas report <screen-or-observation-id>",
					"ffmpeg",
					"exact report that generated that run",
					"Everything present in Atlas originated in observed run evidence",
				} {
					if !strings.Contains(sk.Content, want) {
						t.Fatalf("%s content did not contain %q", sk.Name, want)
					}
				}
				continue
			}
			if sk.Name == "revyl-cli-create" &&
				(!strings.Contains(sk.Content, "never creates or migrates") ||
					!strings.Contains(sk.Content, ".revyl/config.yaml")) {
				t.Fatal("revyl-cli-create does not describe its canonical config prerequisite")
			}
			for _, want := range []string{"open it in the native browser", "revyl device screenshot"} {
				if !strings.Contains(sk.Content, want) {
					t.Fatalf("%s content did not contain %q", sk.Name, want)
				}
			}
		}
	})
}

func withoutExplicitSkillTools(t *testing.T) {
	t.Helper()

	prevCursor, prevClaude, prevCodex, prevOpenCode, prevGlobal := skillInstallCursor, skillInstallClaude, skillInstallCodex, skillInstallOpenCode, skillInstallGlobal
	skillInstallCursor, skillInstallClaude, skillInstallCodex, skillInstallOpenCode, skillInstallGlobal = false, false, false, false, false
	t.Cleanup(func() {
		skillInstallCursor, skillInstallClaude, skillInstallCodex, skillInstallOpenCode, skillInstallGlobal = prevCursor, prevClaude, prevCodex, prevOpenCode, prevGlobal
	})
}

func detectedSkillTools(targets []skillInstallTarget) map[string]bool {
	tools := make(map[string]bool, len(targets))
	for _, target := range targets {
		tools[target.tool] = true
	}
	return tools
}

func TestResolveInstallTargetsDetectsClaudeFromParentDir(t *testing.T) {
	workDir := t.TempDir()
	homeDir := t.TempDir()
	withWorkingDir(t, workDir)
	testutil.SetHomeDir(t, homeDir)
	withoutExplicitSkillTools(t)

	if err := os.MkdirAll(filepath.Join(workDir, ".claude"), 0o755); err != nil {
		t.Fatalf("MkdirAll(.claude) error = %v", err)
	}

	tools := detectedSkillTools(resolveInstallTargets())
	if !tools["claude"] {
		t.Fatalf("expected claude to be auto-detected from .claude/ parent dir, got %v", tools)
	}
	if tools["cursor"] || tools["codex"] {
		t.Fatalf("expected only claude to be detected, got %v", tools)
	}
}

func TestResolveInstallTargetsDetectsToolFromSkillsDir(t *testing.T) {
	workDir := t.TempDir()
	homeDir := t.TempDir()
	withWorkingDir(t, workDir)
	testutil.SetHomeDir(t, homeDir)
	withoutExplicitSkillTools(t)

	if err := os.MkdirAll(filepath.Join(workDir, ".cursor", "skills"), 0o755); err != nil {
		t.Fatalf("MkdirAll(.cursor/skills) error = %v", err)
	}

	tools := detectedSkillTools(resolveInstallTargets())
	if !tools["cursor"] {
		t.Fatalf("expected cursor to be auto-detected from .cursor/skills, got %v", tools)
	}
}

func TestResolveInstallTargetsNoToolsReturnsNil(t *testing.T) {
	workDir := t.TempDir()
	homeDir := t.TempDir()
	withWorkingDir(t, workDir)
	testutil.SetHomeDir(t, homeDir)
	withoutExplicitSkillTools(t)

	if targets := resolveInstallTargets(); targets != nil {
		t.Fatalf("expected no install targets when no tool dirs exist, got %v", targets)
	}
}
