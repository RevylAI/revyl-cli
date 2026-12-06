package artifactkit

import (
	"embed"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

//go:embed kit/*/document.html
var shells embed.FS

var shellPolicyPattern = regexp.MustCompile(`<meta http-equiv="Content-Security-Policy" content="([^"]+)">`)
var scriptHashPattern = regexp.MustCompile(`'sha256-[A-Za-z0-9+/=]+'`)

// DocumentShell returns the frame document shell of a released kit version.
func DocumentShell(kitVersion int) (string, error) {
	if !slices.Contains(ReleasedKitVersions, kitVersion) {
		return "", fmt.Errorf("kit version %d is not released in this CLI", kitVersion)
	}
	shell, err := shells.ReadFile(fmt.Sprintf("kit/%d/document.html", kitVersion))
	if err != nil {
		return "", err
	}
	return string(shell), nil
}

// FrameDocument places a frame's HTML at the shell's DocumentBodyMarker.
func FrameDocument(kitVersion int, frameHTML string) (string, error) {
	shell, err := DocumentShell(kitVersion)
	if err != nil {
		return "", err
	}
	return strings.Replace(shell, DocumentBodyMarker, frameHTML, 1), nil
}

// ShellPolicy returns the Content-Security-Policy a kit version's shell
// declares, and the script hash in it that admits the kit runtime.
func ShellPolicy(kitVersion int) (policy, scriptHash string, err error) {
	shell, err := DocumentShell(kitVersion)
	if err != nil {
		return "", "", err
	}
	match := shellPolicyPattern.FindStringSubmatch(shell)
	if match == nil {
		return "", "", fmt.Errorf("kit %d document shell declares no Content-Security-Policy", kitVersion)
	}
	scriptSources := ""
	for _, directive := range strings.Split(match[1], ";") {
		if fields := strings.Fields(directive); len(fields) > 0 && fields[0] == "script-src" {
			scriptSources = directive
		}
	}
	hashes := scriptHashPattern.FindAllString(scriptSources, -1)
	if len(hashes) != 1 {
		return "", "", fmt.Errorf("kit %d document shell admits %d scripts, want exactly the kit runtime", kitVersion, len(hashes))
	}
	return match[1], hashes[0], nil
}
