package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/skillcatalog"
	"github.com/revyl/cli/internal/skillguide"
	"github.com/revyl/cli/internal/ui"
	"github.com/revyl/cli/skills"
)

func TestSkillShowPrintsGuidesByShortOrFullName(t *testing.T) {
	devLoopReference, err := skills.PackageFile("revyl-cli", "references/dev-loop.md")
	if err != nil {
		t.Fatal(err)
	}
	authBypass, _ := skillcatalog.Get("revyl-cli-auth-bypass")
	webReference, err := skills.PackageFile("revyl-cli-auth-bypass", "references/web.md")
	if err != nil {
		t.Fatal(err)
	}
	router, _ := skillcatalog.Get("revyl-cli")
	cases := []struct {
		args      []string
		reference string
		want      string
	}{
		{[]string{"dev-loop"}, "", string(devLoopReference)},
		{[]string{"revyl-cli-dev-loop"}, "", string(devLoopReference)},
		{[]string{"auth-bypass"}, "", authBypass.Content},
		{[]string{"auth-bypass"}, "web", string(webReference)},
		{[]string{"revyl-cli"}, "", router.Content},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " ")+" "+tc.reference, func(t *testing.T) {
			skillShowName, skillShowReference = "", tc.reference
			t.Cleanup(func() { skillShowName, skillShowReference = "", "" })
			cmd := &cobra.Command{}
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			if err := runSkillShow(cmd, tc.args); err != nil {
				t.Fatal(err)
			}
			if stdout.String() != tc.want {
				t.Fatalf("printed %d bytes, want the %d-byte guide", stdout.Len(), len(tc.want))
			}
		})
	}
}

func TestSkillShowRejectsUnknownGuidesAndReferences(t *testing.T) {
	t.Cleanup(func() { skillShowName, skillShowReference = "", "" })
	for _, tc := range []struct {
		args      []string
		name      string
		reference string
	}{
		{args: []string{"bogus"}},
		{args: []string{"revyl-mcp-create"}},
		{args: []string{"auth-bypass"}, reference: "../SKILL"},
		{args: []string{"auth-bypass"}, reference: "missing"},
		{args: []string{"dev-loop"}, name: "revyl-cli-create"},
		{reference: "web"},
	} {
		skillShowName, skillShowReference = tc.name, tc.reference
		if err := runSkillShow(&cobra.Command{}, tc.args); err == nil {
			t.Errorf("runSkillShow(%v, --name %q, --reference %q) succeeded", tc.args, tc.name, tc.reference)
		}
	}
}

func TestSkillLayoutClassifiesRouterLeavesAndMixedInstalls(t *testing.T) {
	cases := []struct {
		names               []string
		routerHasReferences bool
		want                string
	}{
		{nil, false, skillLayoutNone},
		{[]string{"revyl-cli-auth-bypass", "revyl-cli-atlas-review"}, false, skillLayoutNone},
		{[]string{"revyl-cli", "revyl-cli-auth-bypass"}, true, skillLayoutRouter},
		{[]string{"revyl-cli", "revyl-cli-dev-loop"}, true, skillLayoutMixed},
		{[]string{"revyl-cli", "revyl-cli-dev-loop"}, false, skillLayoutLeaf},
		{[]string{"revyl-cli-create"}, false, skillLayoutLeaf},
	}
	for _, tc := range cases {
		if got := skillLayoutForNames(tc.names, tc.routerHasReferences); got != tc.want {
			t.Errorf("skillLayoutForNames(%v, %v) = %q, want %q", tc.names, tc.routerHasReferences, got, tc.want)
		}
	}
}

func installTestSkill(t *testing.T, base, name string) string {
	t.Helper()
	skill, ok := skillcatalog.Get(name)
	if !ok {
		t.Fatalf("unknown skill %s", name)
	}
	path, _, err := installSkillTo(base, skill, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := linkSkillForTarget(skillInstallTarget{tool: "claude", path: filepath.Join(filepath.Dir(filepath.Dir(base)), ".claude", "skills")}, name, filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(path)
}

func TestConsolidateReplacesUnmodifiedLeavesWithTheRouterAndPreservesEdits(t *testing.T) {
	workDir := t.TempDir()
	withWorkingDir(t, workDir)
	base := filepath.Join(workDir, ".agents", "skills")
	for _, name := range []string{"revyl-cli-dev-loop", "revyl-cli-create", "revyl-cli-atlas", "revyl-cli-auth-bypass"} {
		installTestSkill(t, base, name)
	}
	edited := filepath.Join(base, "revyl-cli-atlas", "SKILL.md")
	if err := os.WriteFile(edited, []byte("my notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	result, failures, err := consolidateSkills(false)
	if err != nil {
		t.Fatal(err)
	}

	statuses := map[string]string{}
	for _, entry := range result.Skills {
		statuses[entry.Name] = entry.Status
	}
	want := map[string]string{"revyl-cli": "installed", "revyl-cli-dev-loop": "removed", "revyl-cli-create": "removed", "revyl-cli-atlas": "preserved"}
	for name, status := range want {
		if statuses[name] != status {
			t.Errorf("%s status = %q, want %q (all: %v)", name, statuses[name], status, statuses)
		}
	}
	if _, ok := statuses["revyl-cli-auth-bypass"]; ok {
		t.Error("explicit-only skills must be left alone")
	}
	if len(failures) != 1 || !strings.Contains(failures[0].Error(), "revyl-cli-atlas") {
		t.Errorf("failures = %v, want only the edited atlas copy reported", failures)
	}
	if data, err := os.ReadFile(edited); err != nil || string(data) != "my notes\n" {
		t.Errorf("edited copy changed: %q, %v", data, err)
	}
	for _, name := range []string{"revyl-cli-dev-loop", "revyl-cli-create"} {
		if _, err := os.Lstat(filepath.Join(base, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was not removed: %v", name, err)
		}
		if _, err := os.Lstat(filepath.Join(workDir, ".claude", "skills", name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("dangling Claude link for %s was kept: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(workDir, ".claude", "skills", "revyl-cli", "references", "dev-loop.md")); err != nil {
		t.Errorf("Claude does not reach the router's guides: %v", err)
	}
	if result.ListingCharsBefore == nil || result.ListingCharsAfter == nil {
		t.Fatal("consolidate must report the listing size before and after")
	}
	health, err := inspectSkillScope(false)
	if err != nil || health.Layout != skillLayoutMixed {
		t.Errorf("layout after consolidation with an edited leaf = %+v, %v; want mixed", health, err)
	}
}

func TestConsolidateKeepsLeavesWhenTheRouterHasLocalEdits(t *testing.T) {
	workDir := t.TempDir()
	withWorkingDir(t, workDir)
	base := filepath.Join(workDir, ".agents", "skills")
	installTestSkill(t, base, "revyl-cli-dev-loop")
	routerDir := installTestSkill(t, base, "revyl-cli")
	if err := os.WriteFile(filepath.Join(routerDir, "SKILL.md"), []byte("custom router\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, failures, err := consolidateSkills(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) == 0 {
		t.Fatal("an edited router must be reported")
	}
	if _, err := os.Stat(filepath.Join(base, "revyl-cli-dev-loop", "SKILL.md")); err != nil {
		t.Fatalf("the dev-loop guide was removed without a router to carry it: %v", err)
	}
}

func TestSkillUpdateWithoutConsolidateNeverRemovesLeaves(t *testing.T) {
	workDir := t.TempDir()
	withWorkingDir(t, workDir)
	base := filepath.Join(workDir, ".agents", "skills")
	installTestSkill(t, base, "revyl-cli-dev-loop")
	skillUpdateConsolidate, skillUpdateJSON, skillUpdateGlobal = false, false, false

	if err := runSkillUpdate(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base, "revyl-cli-dev-loop", "SKILL.md")); err != nil {
		t.Fatalf("plain update removed a leaf: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(base, "revyl-cli")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plain update installed the router: %v", err)
	}
}

func TestAgentToolingLineReachesOnlyAgentsOnRootHelp(t *testing.T) {
	clearAgentEnvironment(t)
	workDir := t.TempDir()
	withWorkingDir(t, workDir)
	setTestHomeDir(t, t.TempDir())
	installTestSkill(t, filepath.Join(workDir, ".agents", "skills"), "revyl-cli-dev-loop")
	root := &cobra.Command{Use: "revyl"}
	root.PersistentFlags().Bool("json", false, "")
	child := &cobra.Command{Use: "dev", Run: func(*cobra.Command, []string) {}}
	root.AddCommand(child)

	var stderr bytes.Buffer
	printAgentToolingLine(&stderr, root)
	if stderr.Len() != 0 {
		t.Fatalf("a person saw %q", stderr.String())
	}
	t.Setenv("CODEX_THREAD_ID", "thread-1")
	printAgentToolingLine(&stderr, child)
	if stderr.Len() != 0 {
		t.Fatalf("subcommand help printed %q", stderr.String())
	}
	printAgentToolingLine(&stderr, root)
	line := stderr.String()
	if !strings.HasPrefix(line, "Agent tooling: Revyl skills project=leaf") || !strings.Contains(line, "Run: revyl skill update --consolidate\n") || strings.Count(line, "\n") != 1 {
		t.Fatalf("tooling line = %q", line)
	}
}

func newSkillIndexRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func skillIndexBlockOf(t *testing.T, content string) string {
	t.Helper()
	r := markedBlockRange(content, agentsMDSkillIndexStartMarker, agentsMDSkillIndexEndMarker)
	if r == nil {
		t.Fatalf("no skill index block in %q", content)
	}
	return content[r[0]:r[1]]
}

func TestSkillIndexIsWrittenAtTheGitRootFromASubdirectory(t *testing.T) {
	root := newSkillIndexRepo(t, map[string]string{"AGENTS.md": "# Team rules\n\nKeep this.\n"})
	sub := filepath.Join(root, "src", "screens")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	withWorkingDir(t, sub)

	if _, err := writeSkillIndex(true, false); err != nil {
		t.Fatal(err)
	}

	content := readFileString(t, filepath.Join(root, "AGENTS.md"))
	if !strings.HasPrefix(content, "# Team rules\n\nKeep this.\n") {
		t.Fatalf("content outside the markers changed: %q", content)
	}
	block := skillIndexBlockOf(t, content)
	if lines := strings.Count(strings.TrimSpace(block), "\n") + 1; lines > 10 {
		t.Errorf("index block has %d lines, want at most 10", lines)
	}
	for _, info := range skillguide.All() {
		if !strings.Contains(block, string(info.Guide)) {
			t.Errorf("index does not name guide %s", info.Guide)
		}
	}
	if _, err := os.Stat(filepath.Join(sub, "AGENTS.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("index was written in the subdirectory: %v", err)
	}
}

func TestSkillIndexTreatsAGitFileAsAWorktreeRootAndHasNoRootOutsideARepository(t *testing.T) {
	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(worktree, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := gitRoot(filepath.Join(worktree, "app")); got != worktree {
		t.Errorf("worktree root = %s, want %s", got, worktree)
	}
	plain := filepath.Join(t.TempDir(), "plain")
	if err := os.Mkdir(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := gitRoot(plain); got != "" {
		t.Errorf("outside a repository root = %q, want none", got)
	}
	withWorkingDir(t, plain)
	if path, err := writeSkillIndex(true, false); err != nil || path != "" {
		t.Errorf("writeSkillIndex outside a repository = %q, %v", path, err)
	}
	if entries, _ := os.ReadDir(plain); len(entries) != 0 {
		t.Errorf("wrote %d files outside a repository", len(entries))
	}
}

func TestSkillIndexPicksTheInstructionFileAtTheRoot(t *testing.T) {
	cases := []struct {
		name       string
		files      map[string]string
		wantTarget string
		wantAbsent string
	}{
		{"agents file exists", map[string]string{"AGENTS.md": "# a\n", "CLAUDE.md": "# c\n"}, "AGENTS.md", ""},
		{"claude file imports agents", map[string]string{"CLAUDE.md": "@AGENTS.md\n"}, "AGENTS.md", ""},
		{"claude file only", map[string]string{"CLAUDE.md": "# Claude rules\n"}, "CLAUDE.md", "AGENTS.md"},
		{"no instruction file", nil, "AGENTS.md", "CLAUDE.md"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newSkillIndexRepo(t, tc.files)
			withWorkingDir(t, root)

			if _, err := writeSkillIndex(true, false); err != nil {
				t.Fatal(err)
			}

			skillIndexBlockOf(t, readFileString(t, filepath.Join(root, tc.wantTarget)))
			if tc.wantAbsent != "" {
				if _, err := os.Stat(filepath.Join(root, tc.wantAbsent)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s was created: %v", tc.wantAbsent, err)
				}
			}
			if before, ok := tc.files["CLAUDE.md"]; ok && tc.wantTarget != "CLAUDE.md" {
				if got := readFileString(t, filepath.Join(root, "CLAUDE.md")); got != before {
					t.Errorf("CLAUDE.md changed to %q", got)
				}
			}
		})
	}
}

func TestSkillIndexNamesTheNestedRevylProjectWhenTheRootHasNone(t *testing.T) {
	config := "build: {}\n"
	cases := []struct {
		name    string
		files   map[string]string
		cwd     string
		wantDir string
	}{
		{"cwd inside a multi-level app", map[string]string{"apps/mobile/.revyl/config.yaml": config, "web/.revyl/config.yaml": config}, "apps/mobile/src", "apps/mobile"},
		{"cwd at the root with one app below", map[string]string{"mobile/.revyl/config.yaml": config}, "", "mobile"},
		{"root is the Revyl project", map[string]string{".revyl/config.yaml": config, "mobile/.revyl/config.yaml": config}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newSkillIndexRepo(t, tc.files)
			cwd := filepath.Join(root, filepath.FromSlash(tc.cwd))
			if err := os.MkdirAll(cwd, 0o755); err != nil {
				t.Fatal(err)
			}
			withWorkingDir(t, cwd)

			if _, err := writeSkillIndex(true, false); err != nil {
				t.Fatal(err)
			}

			block := skillIndexBlockOf(t, readFileString(t, filepath.Join(root, "AGENTS.md")))
			hasNote := strings.Contains(block, "-C <dir>")
			if tc.wantDir == "" {
				if hasNote {
					t.Fatalf("root project got a location note: %q", block)
				}
				return
			}
			if !hasNote || !strings.Contains(block, "`"+tc.wantDir+"/`") {
				t.Fatalf("block does not name %s: %q", tc.wantDir, block)
			}
			if lines := strings.Count(strings.TrimSpace(block), "\n") + 1; lines > 10 {
				t.Errorf("index block with a note has %d lines, want at most 10", lines)
			}
		})
	}
}

func TestSkillUpdateRefreshesOnlyAnExistingSkillIndex(t *testing.T) {
	resetSkillInstallFlags(t)
	stale := agentsMDSkillIndexStartMarker + "\nold index\n" + agentsMDSkillIndexEndMarker + "\n"
	root := newSkillIndexRepo(t, map[string]string{"AGENTS.md": "# Rules\n\n" + stale + "\nAfter.\n"})
	withWorkingDir(t, root)
	setTestHomeDir(t, t.TempDir())

	if err := runSkillUpdate(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}

	content := readFileString(t, filepath.Join(root, "AGENTS.md"))
	if block := skillIndexBlockOf(t, content); block+"\n" != renderAgentsMDSkillIndex(root, root) {
		t.Errorf("index was not refreshed: %q", block)
	}
	if !strings.HasPrefix(content, "# Rules\n\n") || !strings.HasSuffix(content, "After.\n") {
		t.Errorf("content outside the index changed: %q", content)
	}

	empty := newSkillIndexRepo(t, map[string]string{"AGENTS.md": "# Rules\n"})
	withWorkingDir(t, empty)
	if err := runSkillUpdate(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}
	if got := readFileString(t, filepath.Join(empty, "AGENTS.md")); got != "# Rules\n" {
		t.Errorf("skill update added an index: %q", got)
	}
	bare := newSkillIndexRepo(t, nil)
	withWorkingDir(t, bare)
	if err := runSkillUpdate(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bare, "AGENTS.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("skill update created AGENTS.md: %v", err)
	}
}

func TestSkillIndexKeepsADevLoopBlockUnlessForced(t *testing.T) {
	resetSkillInstallFlags(t)
	devLoop := agentsMDStartMarker + "\nmy dev loop notes\n" + agentsMDEndMarker + "\n"
	root := newSkillIndexRepo(t, map[string]string{"AGENTS.md": "# Rules\n\n" + devLoop})
	withWorkingDir(t, root)
	setTestHomeDir(t, t.TempDir())

	if err := runSkillUpdate(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := writeSkillIndex(true, false); err != nil {
		t.Fatal(err)
	}
	if got := readFileString(t, filepath.Join(root, "AGENTS.md")); got != "# Rules\n\n"+devLoop {
		t.Fatalf("dev-loop block changed without --force: %q", got)
	}

	if _, err := writeSkillIndex(true, true); err != nil {
		t.Fatal(err)
	}
	content := readFileString(t, filepath.Join(root, "AGENTS.md"))
	skillIndexBlockOf(t, content)
	if strings.Contains(content, agentsMDStartMarker) || strings.Count(content, "## Revyl") != 1 {
		t.Errorf("--force left two Revyl blocks: %q", content)
	}
}

func TestSkillInstallWritesTheIndexByDefaultAndKeepsJSONOutputParseable(t *testing.T) {
	resetSkillInstallFlags(t)
	root := newSkillIndexRepo(t, nil)
	withWorkingDir(t, root)
	setTestHomeDir(t, t.TempDir())
	skillInstallAgents = []string{"codex"}
	skillInstallJSON = true
	var stdout bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)

	if err := installSelectedSkills(cmd, nil); err != nil {
		t.Fatal(err)
	}

	var result skillInstallResult
	decoder := json.NewDecoder(&stdout)
	if err := decoder.Decode(&result); err != nil || decoder.More() {
		t.Fatalf("stdout is not one JSON document: %v (%q)", err, stdout.String())
	}
	skillIndexBlockOf(t, readFileString(t, filepath.Join(root, "AGENTS.md")))
}

func TestSkillInstallSkipsTheIndexWhenOptedOutOrGlobal(t *testing.T) {
	cases := []struct {
		name  string
		setup func()
	}{
		{"--no-agents-md", func() { skillInstallNoAgentsMD = true }},
		{"--global", func() { skillInstallGlobal = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetSkillInstallFlags(t)
			root := newSkillIndexRepo(t, map[string]string{"CLAUDE.md": "# Claude rules\n"})
			withWorkingDir(t, root)
			setTestHomeDir(t, t.TempDir())
			skillInstallAgents = []string{"codex"}
			skillInstallYes = true
			tc.setup()

			if err := installSelectedSkills(&cobra.Command{}, nil); err != nil {
				t.Fatal(err)
			}

			if _, err := os.Stat(filepath.Join(root, "AGENTS.md")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("AGENTS.md was written: %v", err)
			}
			if got := readFileString(t, filepath.Join(root, "CLAUDE.md")); got != "# Claude rules\n" {
				t.Errorf("CLAUDE.md changed to %q", got)
			}
		})
	}
}

func TestSkillUpdateAddsTheIndexOnlyWhenProjectSkillsAreInstalled(t *testing.T) {
	resetSkillInstallFlags(t)
	root := newSkillIndexRepo(t, nil)
	withWorkingDir(t, root)
	setTestHomeDir(t, t.TempDir())
	installTestSkill(t, filepath.Join(root, ".agents", "skills"), "revyl-cli")

	skillUpdateNoAgentsMD = true
	if err := runSkillUpdate(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "AGENTS.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("--no-agents-md wrote AGENTS.md: %v", err)
	}

	skillUpdateNoAgentsMD = false
	if err := runSkillUpdate(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}
	skillIndexBlockOf(t, readFileString(t, filepath.Join(root, "AGENTS.md")))
}

func TestConsolidateRemovesLinksToRemovedGuidesUnderAnyName(t *testing.T) {
	workDir := t.TempDir()
	withWorkingDir(t, workDir)
	leaf := installTestSkill(t, filepath.Join(workDir, ".agents", "skills"), "revyl-cli-dev-loop")
	alias := filepath.Join(workDir, ".claude", "skills", "my-dev-loop")
	if err := os.Symlink(filepath.Join("..", "..", ".agents", "skills", filepath.Base(leaf)), alias); err != nil {
		t.Fatal(err)
	}
	chained := filepath.Join(workDir, ".claude", "skills", "dev-loop-alias")
	if err := os.Symlink("revyl-cli-dev-loop", chained); err != nil {
		t.Fatal(err)
	}

	_, failures, err := consolidateSkills(false)
	if err != nil || len(failures) != 0 {
		t.Fatalf("consolidate = %v, %v", failures, err)
	}
	for _, link := range []string{alias, chained} {
		if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("link %s to the removed guide was kept: %v", link, err)
		}
	}
	if _, err := installedSkillPaths(false); err != nil {
		t.Errorf("skill listing broke after consolidation: %v", err)
	}
}

func TestConsolidateKeepsAnAgentLinkThatAlreadyReachesARouter(t *testing.T) {
	workDir := t.TempDir()
	withWorkingDir(t, workDir)
	installTestSkill(t, filepath.Join(workDir, ".cursor", "skills"), "revyl-cli-dev-loop")
	installTestSkill(t, filepath.Join(workDir, ".cursor", "skills"), "revyl-cli")
	codexBase := filepath.Join(workDir, ".codex", "skills")
	if _, _, err := installSkillTo(codexBase, mustCatalogSkill(t, "revyl-cli-dev-loop"), false); err != nil {
		t.Fatal(err)
	}

	_, failures, err := consolidateSkills(false)
	if err != nil || len(failures) != 0 {
		t.Fatalf("consolidate = %v, %v", failures, err)
	}
	for _, base := range []string{filepath.Join(workDir, ".cursor", "skills"), codexBase} {
		if _, err := os.Lstat(filepath.Join(base, "revyl-cli-dev-loop")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still holds the dev-loop guide: %v", base, err)
		}
	}
	if _, err := os.Stat(filepath.Join(workDir, ".claude", "skills", "revyl-cli", "references", "dev-loop.md")); err != nil {
		t.Errorf("Claude no longer reaches the router: %v", err)
	}
}

func TestAgentToolingLineNamesTheGlobalCommandForGlobalGuides(t *testing.T) {
	clearAgentEnvironment(t)
	withWorkingDir(t, t.TempDir())
	home := t.TempDir()
	setTestHomeDir(t, home)
	installTestSkill(t, filepath.Join(home, ".agents", "skills"), "revyl-cli-dev-loop")

	line := skillToolingSummary()
	if !strings.HasSuffix(line, "Run: revyl skill update --global --consolidate") {
		t.Fatalf("summary = %q, want the global consolidate command only", line)
	}
	if _, failures, err := consolidateSkills(true); err != nil || len(failures) != 0 {
		t.Fatalf("global consolidate = %v, %v", failures, err)
	}
	if line := skillToolingSummary(); strings.Contains(line, "Run:") {
		t.Fatalf("summary after the suggested command = %q, want nothing left to run", line)
	}
}

func mustCatalogSkill(t *testing.T, name string) skillcatalog.Skill {
	t.Helper()
	skill, ok := skillcatalog.Get(name)
	if !ok {
		t.Fatalf("unknown skill %s", name)
	}
	return skill
}

func TestSkillInstallJSONNeverPrintsTheIndexLine(t *testing.T) {
	resetSkillInstallFlags(t)
	root := newSkillIndexRepo(t, nil)
	withWorkingDir(t, root)
	setTestHomeDir(t, t.TempDir())
	skillInstallAgents = []string{"codex"}
	skillInstallJSON = true
	var messages []string
	ui.SetOutputObserver(func(_ string, message string) { messages = append(messages, message) })
	t.Cleanup(func() { ui.SetOutputObserver(nil) })
	cmd := &cobra.Command{}
	cmd.SetOut(io.Discard)

	if err := installSelectedSkills(cmd, nil); err != nil {
		t.Fatal(err)
	}

	skillIndexBlockOf(t, readFileString(t, filepath.Join(root, "AGENTS.md")))
	for _, message := range messages {
		if strings.Contains(message, "skill index") {
			t.Fatalf("--json printed %q", message)
		}
	}
}

func TestSkillUpdateThatFailsValidationNeverTouchesTheIndex(t *testing.T) {
	stale := "# Rules\n\n" + agentsMDSkillIndexStartMarker + "\nold index\n" + agentsMDSkillIndexEndMarker + "\n"
	cases := []struct {
		name        string
		consolidate bool
		args        []string
	}{
		{"--consolidate with names", true, []string{"revyl-cli"}},
		{"unknown skill", false, []string{"no-such-skill"}},
		{"skill not installed", false, []string{"revyl-cli-atlas-review"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetSkillInstallFlags(t)
			root := newSkillIndexRepo(t, map[string]string{"AGENTS.md": stale})
			withWorkingDir(t, root)
			setTestHomeDir(t, t.TempDir())
			skillUpdateConsolidate = tc.consolidate
			t.Cleanup(func() { skillUpdateConsolidate = false })

			if err := runSkillUpdate(&cobra.Command{}, tc.args); err == nil {
				t.Fatal("update succeeded")
			}
			if got := readFileString(t, filepath.Join(root, "AGENTS.md")); got != stale {
				t.Fatalf("a failed update changed AGENTS.md to %q", got)
			}
		})
	}
}

func TestSkillInstallReportsTheResultingScopeLayout(t *testing.T) {
	cases := []struct {
		name     string
		existing []string
		names    []string
		want     string
	}{
		{"router beside a leftover guide", []string{"revyl-cli-dev-loop"}, nil, skillLayoutMixed},
		{"one guide beside a router", []string{"revyl-cli"}, []string{"revyl-cli-create"}, skillLayoutMixed},
		{"router alone", nil, nil, skillLayoutRouter},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetSkillInstallFlags(t)
			workDir := t.TempDir()
			withWorkingDir(t, workDir)
			setTestHomeDir(t, t.TempDir())
			for _, name := range tc.existing {
				installTestSkill(t, filepath.Join(workDir, ".agents", "skills"), name)
			}
			skillInstallAgents = []string{"codex"}
			skillInstallYes, skillInstallNoAgentsMD = true, true
			var captured analytics.TelemetryPayload
			recorder := analytics.NewWithFlusher(analytics.Config{}, func(payload analytics.TelemetryPayload) {
				captured.Events = append(captured.Events, payload.Events...)
			})
			cmd := &cobra.Command{Use: "install"}
			run := recorder.StartCommand(cmd, nil)
			cmd.SetContext(analytics.ContextWithCommandRun(context.Background(), run))

			if err := installSelectedSkills(cmd, tc.names); err != nil {
				t.Fatal(err)
			}
			run.Complete(nil)
			run.Flush()

			terminal := captured.Events[len(captured.Events)-1]
			if got := terminal.Properties["skill_layout"]; got != tc.want {
				t.Fatalf("skill_layout = %v, want %s", got, tc.want)
			}
		})
	}
}

func setInstalledSkillVersion(t *testing.T, dir, cliVersion string, dropPrefix string) {
	t.Helper()
	statePath := filepath.Join(dir, skillInstallStateFile)
	var state installedSkillState
	if err := json.Unmarshal([]byte(readFileString(t, statePath)), &state); err != nil {
		t.Fatal(err)
	}
	state.CLIVersion = cliVersion
	for file := range state.Files {
		if dropPrefix != "" && strings.HasPrefix(file, dropPrefix) {
			delete(state.Files, file)
		}
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestConsolidateAlsoRefreshesThePackagesItKeeps(t *testing.T) {
	resetSkillInstallFlags(t)
	workDir := t.TempDir()
	withWorkingDir(t, workDir)
	setTestHomeDir(t, t.TempDir())
	base := filepath.Join(workDir, ".agents", "skills")
	installTestSkill(t, base, "revyl-cli-dev-loop")
	authBypass := installTestSkill(t, base, "revyl-cli-auth-bypass")
	setInstalledSkillVersion(t, authBypass, "0.0.1", "")
	skillUpdateConsolidate = true
	t.Cleanup(func() { skillUpdateConsolidate = false })

	if err := runSkillUpdate(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}

	state, err := readInstalledSkillState(authBypass)
	if err != nil || state.CLIVersion != version {
		t.Fatalf("auth-bypass state = %+v, %v; want CLI version %s", state, err, version)
	}
	if health, err := inspectSkillScope(false); err != nil || health.Layout != skillLayoutRouter || health.Stale {
		t.Fatalf("scope after consolidate = %+v, %v", health, err)
	}
}

func TestConsolidateUpgradesARouterWithoutReferences(t *testing.T) {
	resetSkillInstallFlags(t)
	clearAgentEnvironment(t)
	workDir := t.TempDir()
	withWorkingDir(t, workDir)
	setTestHomeDir(t, t.TempDir())
	router := installTestSkill(t, filepath.Join(workDir, ".agents", "skills"), "revyl-cli")
	if err := os.RemoveAll(filepath.Join(router, skills.RouterReferenceDir)); err != nil {
		t.Fatal(err)
	}
	setInstalledSkillVersion(t, router, "0.0.1", skills.RouterReferenceDir+"/")
	if summary := skillToolingSummary(); !strings.Contains(summary, "revyl skill update --consolidate") {
		t.Fatalf("summary = %q", summary)
	}
	skillUpdateConsolidate = true
	t.Cleanup(func() { skillUpdateConsolidate = false })

	if err := runSkillUpdate(&cobra.Command{}, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(router, skills.RouterReferenceDir, "dev-loop.md")); err != nil {
		t.Fatalf("the recommended command left the old router without references: %v", err)
	}
	if summary := skillToolingSummary(); strings.Contains(summary, "Run:") {
		t.Fatalf("summary still recommends a command: %q", summary)
	}
}
