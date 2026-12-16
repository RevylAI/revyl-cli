package sync

import (
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/config"
)

// ResolveTestFileSessionProfilePick returns the pick a test file's
// test.session_profile names as the API carries it, resolving a bare name to
// the project of the checkout at testsDir, as a push does.
func ResolveTestFileSessionProfilePick(pick *config.TestSessionProfilePick, testsDir string) (*api.SessionProfilePick, error) {
	return apiSessionProfilePick("test.session_profile", pick, testsDir)
}
