package artifactkit

import (
	"crypto/sha256"
	"encoding/base64"
	"regexp"
	"strings"
	"testing"
)

var inlineScriptPattern = regexp.MustCompile(`(?s)<script>(.*?)</script>`)

func TestEveryReleasedShellAdmitsOnlyItsKitScriptAndTakesTheFrameAtTheMarker(t *testing.T) {
	for _, version := range ReleasedKitVersions {
		shell, err := DocumentShell(version)
		if err != nil {
			t.Fatalf("kit %d: %v", version, err)
		}
		if strings.Count(shell, DocumentBodyMarker) != 1 {
			t.Fatalf("kit %d shell has %d body markers, want 1", version, strings.Count(shell, DocumentBodyMarker))
		}
		policy, scriptHash, err := ShellPolicy(version)
		if err != nil {
			t.Fatalf("kit %d: %v", version, err)
		}
		scripts := inlineScriptPattern.FindAllStringSubmatch(shell, -1)
		if len(scripts) != 1 {
			t.Fatalf("kit %d shell has %d inline scripts, want the kit runtime alone", version, len(scripts))
		}
		sum := sha256.Sum256([]byte(scripts[0][1]))
		if want := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"; scriptHash != want {
			t.Errorf("kit %d policy admits %s, want the kit runtime's hash %s", version, scriptHash, want)
		}
		for _, directive := range []string{"default-src 'none'", "connect-src 'none'", "frame-src 'none'", "form-action 'none'"} {
			if !strings.Contains(policy, directive) {
				t.Errorf("kit %d policy lacks %q: %s", version, directive, policy)
			}
		}

		frame := "<h1>Frame</h1>" + DocumentBodyMarker
		document, err := FrameDocument(version, frame)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(document, "</head><body>\n"+frame+"\n</body></html>") || !strings.HasPrefix(document, shell[:strings.Index(shell, DocumentBodyMarker)]) {
			t.Errorf("kit %d frame is not placed at the marker inside the unchanged shell", version)
		}
	}
}

func TestUnreleasedKitVersionsAreRefused(t *testing.T) {
	for _, version := range []int{0, KitVersion + 1} {
		if _, err := DocumentShell(version); err == nil {
			t.Errorf("DocumentShell(%d) succeeded for an unreleased kit", version)
		}
	}
}
