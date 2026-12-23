package pinnedskills

import (
	_ "embed"
	"regexp"
	"strings"
)

var fencedRevylCommand = regexp.MustCompile(`(^|[\s;&|(])revyl(\s)`)

//go:embed launcher.md
var launcherSection string

// RouteThroughLauncher rewrites the Revyl commands in a skill file's code
// fences to the Codex and Claude Code plugin's bundled launcher and, for
// SKILL.md, adds the section that resolves the launcher after the title.
func RouteThroughLauncher(markdown []byte, skill bool) []byte {
	var lines []string
	inFence := false
	addSection := skill
	for _, line := range strings.Split(string(markdown), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
		} else if inFence {
			line = fencedRevylCommand.ReplaceAllString(line, `${1}"$$LAUNCHER"${2}`)
		}
		lines = append(lines, line)
		if addSection && strings.HasPrefix(line, "# ") {
			lines = append(lines, "", strings.TrimSuffix(launcherSection, "\n"))
			addSection = false
		}
	}
	return []byte(strings.Join(lines, "\n"))
}
