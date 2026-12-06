package skillcatalog

import (
	"strings"

	"github.com/revyl/cli/internal/skillguide"
	"github.com/revyl/cli/skills"
)

const SkillFileName = skills.SkillFileName

// Skill describes one installable agent skill.
type Skill struct {
	Name        string
	Description string
	Content     string
}

func (s Skill) Files() ([]skills.File, error) {
	return skills.Files(s.Name)
}

var catalog = []Skill{
	{
		Name:        skills.RevylCLIName,
		Description: "The Revyl CLI skill: rules for every Revyl task and a router to one workflow guide each for the dev loop, Atlas, test authoring, run triage, test import and optimization, and Figma and iOS-vs-Android reviews.",
		Content:     skills.RevylCLIContent,
	},
	{
		Name:        skills.RevylCLICreateName,
		Description: "Create stable Revyl E2E tests using CLI commands and convert exploratory sessions into regressions.",
		Content:     skills.RevylCLICreateContent,
	},
	{
		Name:        skills.RevylCLIAnalyzeName,
		Description: "Analyze failed Revyl test, workflow, and device-session reports, including auth/setup failures.",
		Content:     skills.RevylCLIAnalyzeContent,
	},
	{
		Name:        skills.RevylCLIOptimizeName,
		Description: "Optimize existing Revyl tests by merging granular button-press steps into intent-driven instructions.",
		Content:     skills.RevylCLIOptimizeContent,
	},
	{
		Name:        skills.RevylCLIImportTestsName,
		Description: "Import an existing test suite in any format into Revyl tests, then validate, push, run, and iterate.",
		Content:     skills.RevylCLIImportTestsContent,
	},
	{
		Name:        skills.RevylCLIDevLoopName,
		Description: "CLI-first dev loop for mobile devices and Web browsers: starting sessions, exploring flows, and converting successful paths into tests.",
		Content:     skills.RevylCLIDevLoopContent,
	},
	{
		Name:        skills.RevylCLIAtlasName,
		Description: "Explore an app bottom-up through observed screenshots, transition clips, and originating reports.",
		Content:     skills.RevylCLIAtlasContent,
	},
	{
		Name:        skills.RevylCLIAtlasReviewName,
		Description: "Manage grounded Atlas annotation feedback after an explicit user request.",
		Content:     skills.RevylCLIAtlasReviewContent,
	},
	{
		Name:        skills.RevylCLIFigmaReviewName,
		Description: "Review Figma frames or components against Atlas evidence, with chat, local reports, or requested annotations.",
		Content:     skills.RevylCLIFigmaReviewContent,
	},
	{
		Name:        skills.RevylCLICrossPlatformReviewName,
		Description: "Find actionable differences within confidently matched iOS and Android Atlas states, without missing-screen claims.",
		Content:     skills.RevylCLICrossPlatformReviewContent,
	},
	{
		Name:        skills.RevylCLIAuthBypassName,
		Description: "Set up test-only auth bypass across Web and mobile app stacks using Revyl launch variables and device verification.",
		Content:     skills.RevylCLIAuthBypassContent,
	},
	{
		Name:        skills.RevylArtifactsName,
		Description: "Author Revyl artifacts (pages and boards) with the Revyl kit, then check, preview and push them with the CLI.",
		Content:     skills.RevylArtifactsContent,
	},
	{
		Name:        skills.RevylMCPName,
		Description: "Base MCP skill for Revyl tool orchestration. Routes to MCP create/analyze/dev-loop skills.",
		Content:     skills.RevylMCPContent,
	},
	{
		Name:        skills.RevylMCPCreateName,
		Description: "Author tests via MCP tools: validate YAML, create/update tests, execute, and iterate.",
		Content:     skills.RevylMCPCreateContent,
	},
	{
		Name:        skills.RevylMCPAnalyzeName,
		Description: "Analyze failed MCP-driven test executions and produce concrete remediation actions.",
		Content:     skills.RevylMCPAnalyzeContent,
	},
	{
		Name:        skills.RevylMCPDevLoopName,
		Description: "MCP dev loop with screenshot-observe-action cycles, grounded interaction, and re-anchoring.",
		Content:     skills.RevylMCPDevLoopContent,
	},
}

var publicSkillNames = []string{
	skills.RevylCLIName,
	skills.RevylCLIAuthBypassName,
	skills.RevylCLIAtlasReviewName,
}

var authBypassLeafAliases = []string{
	"revyl-cli-auth-bypass-expo",
	"revyl-cli-auth-bypass-react-native",
	"revyl-cli-auth-bypass-ios",
	"revyl-cli-auth-bypass-android",
	"revyl-cli-auth-bypass-flutter",
}

// All returns a copy of all embedded skills in deterministic install order.
func All() []Skill {
	out := make([]Skill, len(catalog))
	copy(out, catalog)
	return out
}

// Public returns the first-class customer-facing skills in display/install order.
func Public() []Skill {
	return skillsByName(publicSkillNames)
}

// DefaultInstall returns the recommended skill set that `skill install` uses
// when no selector is given: non-interactive runs install it and the
// interactive picker preselects it.
func DefaultInstall() []Skill {
	return Public()
}

// CLIFamily returns the skills `skill install --cli` selects: the router,
// which carries every model-invocable CLI guide, plus the explicit-only CLI
// skills that stay separate so their hosts keep enforcing explicit requests.
func CLIFamily() []Skill {
	return Public()
}

// IncludedInRouter reports whether the router carries name's guide, making a
// separately installed copy of it redundant.
func IncludedInRouter(name string) bool {
	return skillguide.InRouter(name)
}

// AuthBypassLeafAliases returns retired platform recipe names that resolve to
// revyl-cli-auth-bypass.
func AuthBypassLeafAliases() []string {
	out := make([]string, len(authBypassLeafAliases))
	copy(out, authBypassLeafAliases)
	return out
}

func skillsByName(names []string) []Skill {
	out := make([]Skill, 0, len(names))
	for _, name := range names {
		if sk, ok := Get(name); ok {
			out = append(out, sk)
		}
	}
	return out
}

// Names returns all valid skill names in deterministic order.
func Names() []string {
	names := make([]string, 0, len(catalog))
	for _, sk := range catalog {
		names = append(names, sk.Name)
	}
	return names
}

// canonicalSkillName maps a retired alias to the shipped skill name.
//
// Parameters:
//   - name: Requested skill name, which may be an alias.
//
// Returns:
//   - string: Catalog name to look up.
func canonicalSkillName(name string) string {
	for _, alias := range authBypassLeafAliases {
		if name == alias {
			return skills.RevylCLIAuthBypassName
		}
	}
	return name
}

// Get returns one skill by exact name or retired auth-bypass leaf alias.
//
// Parameters:
//   - name: Requested skill name.
//
// Returns:
//   - Skill: Matching catalog entry.
//   - bool: Whether the name or alias resolved.
func Get(name string) (Skill, bool) {
	name = canonicalSkillName(strings.TrimSpace(name))
	for _, sk := range catalog {
		if sk.Name == name {
			return sk, true
		}
	}
	return Skill{}, false
}
