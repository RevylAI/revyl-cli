package skills

import (
	"bytes"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/revyl/cli/internal/skillguide"
)

func TestRouterReferencesMatchTheirLeafGuides(t *testing.T) {
	want, err := RenderRouterReferences(os.DirFS("."))
	if err != nil {
		t.Fatal(err)
	}
	files, err := Files(RevylCLIName)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]byte{}
	for _, file := range files {
		if strings.HasPrefix(file.Path, RouterReferenceDir+"/") {
			got[file.Path] = file.Content
		}
	}
	if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want))) {
		t.Fatalf("router references = %v, want %v; run make sync-router-references", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
	for name, content := range want {
		if !bytes.Equal(got[name], content) {
			t.Errorf("%s is stale; run make sync-router-references", name)
		}
	}
	for _, info := range skillguide.All() {
		if info.ExplicitOnly {
			continue
		}
		if !strings.Contains(RevylCLIContent, "`"+info.ReferencePath()+"`") {
			t.Errorf("the router table does not route to %s", info.ReferencePath())
		}
	}
}

func TestRouterBodyStaysWithinItsBudgetAndKeepsCannotMissRules(t *testing.T) {
	lines := strings.Count(RevylCLIContent, "\n")
	if lines > 150 || len(RevylCLIContent) > 20_000 {
		t.Errorf("router SKILL.md has %d lines and %d bytes; keep it under 150 lines and about 5,000 tokens", lines, len(RevylCLIContent))
	}
	for _, rule := range []string{
		"viewer_url", "revyl dev stop", "--intent", "REVYL_CALLER=skill:revyl-cli/", "revyl skill show <guide>",
		"revyl-cli-auth-bypass", "revyl-cli-atlas-review", "unless the user asked for exactly that",
		"billing_url", "revyl --help",
	} {
		if !strings.Contains(RevylCLIContent, rule) {
			t.Errorf("router SKILL.md must keep %q inline", rule)
		}
	}
	if strings.Contains(RevylCLIContent, "internal: true") {
		t.Error("the router is the first-class CLI skill and must not be marked internal")
	}
}

func TestRenderRouterReferencesStripsFrontmatterAndKeepsNestedReferencesOneLevelDeep(t *testing.T) {
	source := fstest.MapFS{}
	for _, info := range skillguide.All() {
		source[info.Package+"/SKILL.md"] = &fstest.MapFile{Data: []byte("---\nname: " + info.Package + "\n---\n\n# " + string(info.Guide) + "\n")}
	}
	source["revyl-cli-import-tests/references/web-e2e.md"] = &fstest.MapFile{Data: []byte("web")}
	files, err := RenderRouterReferences(source)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(files["references/dev-loop.md"]); got != "# dev-loop\n" {
		t.Errorf("dev-loop reference = %q", got)
	}
	if got := string(files["references/web-e2e.md"]); got != "web" {
		t.Errorf("nested reference = %q", got)
	}
	if _, ok := files["references/auth-bypass.md"]; ok {
		t.Error("explicit-only guides must not be copied into the router")
	}
	source["revyl-cli-atlas/references/web-e2e.md"] = &fstest.MapFile{Data: []byte("collision")}
	if _, err := RenderRouterReferences(source); err == nil {
		t.Error("a reference produced twice must fail")
	}
}

func TestRouterPackageLocalLinksResolve(t *testing.T) {
	files, err := Files(RevylCLIName)
	if err != nil {
		t.Fatal(err)
	}
	present := map[string]bool{}
	for _, file := range files {
		present[file.Path] = true
	}
	link := regexp.MustCompile(`\]\(([^)#\s]+\.md)\)`)
	for _, file := range files {
		for _, match := range link.FindAllSubmatch(file.Content, -1) {
			target := string(match[1])
			if strings.Contains(target, "://") {
				continue
			}
			resolved := path.Join(path.Dir(file.Path), target)
			if !present[resolved] {
				t.Errorf("%s links to %s, which resolves to missing %s", file.Path, target, resolved)
			}
		}
	}
}
