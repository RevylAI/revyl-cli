// Package skillguide names the workflow guides of the revyl-cli router skill.
//
// It is the single typed list of guides that the skill catalog, `revyl skill
// show`, the agent guide pointer, and the REVYL_CALLER provenance stamp share.
// It has no dependencies so agentinfo can import it without an import cycle.
package skillguide

import (
	"regexp"
	"strings"
)

// Guide is one workflow guide name, such as "dev-loop".
type Guide string

const (
	DevLoop             Guide = "dev-loop"
	Atlas               Guide = "atlas"
	Create              Guide = "create"
	Analyze             Guide = "analyze"
	ImportTests         Guide = "import-tests"
	OptimizeTests       Guide = "optimize-tests"
	FigmaReview         Guide = "figma-review"
	CrossPlatformReview Guide = "cross-platform-review"
	Artifacts           Guide = "artifacts"
	AuthBypass          Guide = "auth-bypass"
	AtlasReview         Guide = "atlas-review"
)

// Router is the guide an agent declares in REVYL_CALLER when it follows the
// router skill itself and no workflow guide applies.
const Router Guide = "router"

// Invalid is recorded for a REVYL_CALLER value that does not match the stamp
// format, so the raw value never reaches analytics.
const Invalid Guide = "invalid"

// RouterPackage is the router skill's package name.
const RouterPackage = "revyl-cli"

// Info describes where one guide's text lives.
type Info struct {
	Guide Guide
	// Package is the shipped top-level skill that carries the same guide.
	Package string
	// ExplicitOnly guides stay separate skills that load only on an explicit
	// user request, so the router carries no reference copy of them.
	ExplicitOnly bool
}

// ReferencePath is the guide's file inside the router package, or "" for an
// explicit-only guide.
func (info Info) ReferencePath() string {
	if info.ExplicitOnly {
		return ""
	}
	return "references/" + string(info.Guide) + ".md"
}

var all = []Info{
	{Guide: DevLoop, Package: "revyl-cli-dev-loop"},
	{Guide: Atlas, Package: "revyl-cli-atlas"},
	{Guide: Create, Package: "revyl-cli-create"},
	{Guide: Analyze, Package: "revyl-cli-analyze"},
	{Guide: ImportTests, Package: "revyl-cli-import-tests"},
	{Guide: OptimizeTests, Package: "revyl-cli-optimize-tests"},
	{Guide: FigmaReview, Package: "revyl-cli-figma-review"},
	{Guide: CrossPlatformReview, Package: "revyl-cli-cross-platform-review"},
	{Guide: Artifacts, Package: "revyl-artifacts"},
	{Guide: AuthBypass, Package: "revyl-cli-auth-bypass", ExplicitOnly: true},
	{Guide: AtlasReview, Package: "revyl-cli-atlas-review", ExplicitOnly: true},
}

// All returns every guide in routing-table order.
func All() []Info {
	out := make([]Info, len(all))
	copy(out, all)
	return out
}

// Lookup resolves a guide name ("dev-loop") or its shipped package name
// ("revyl-cli-dev-loop").
func Lookup(name string) (Info, bool) {
	name = strings.TrimSpace(name)
	for _, info := range all {
		if string(info.Guide) == name || info.Package == name {
			return info, true
		}
	}
	return Info{}, false
}

// InRouter reports whether the router package carries packageName's guide as a
// reference, which makes that top-level package redundant beside the router.
func InRouter(packageName string) bool {
	for _, info := range all {
		if info.Package == packageName {
			return !info.ExplicitOnly
		}
	}
	return false
}

// CallerEnvVar is the variable a skill sets so the CLI can attribute a command
// to the guide that drove it.
const CallerEnvVar = "REVYL_CALLER"

var callerPattern = regexp.MustCompile(`^skill:revyl-cli/([a-z-]{1,40})@([0-9A-Za-z][0-9A-Za-z.+-]{0,19})$`)

// ParseCaller maps a REVYL_CALLER value to a bounded guide and version. An
// empty value returns empty results; any value other than
// `skill:revyl-cli/<guide>@<version>` with a known guide name returns Invalid
// and no version.
func ParseCaller(value string) (Guide, string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", ""
	}
	match := callerPattern.FindStringSubmatch(value)
	if match == nil {
		return Invalid, ""
	}
	guide := Guide(match[1])
	if guide == Router {
		return Router, match[2]
	}
	for _, info := range all {
		if info.Guide == guide {
			return guide, match[2]
		}
	}
	return Invalid, ""
}
