package tui

import (
	"context"
	"strings"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/checkoutdefinitions"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/sessionprofile"
)

func collectCheckoutUpload(ctx context.Context, client *api.Client, project *config.ProjectContext, testIDs []string) (*checkoutdefinitions.Upload, error) {
	return sessionprofile.CollectRunUpload(ctx, client, project, nil, testIDs, "run it with revyl test run --from-checkout=false")
}

func noticeWithTestDefinition(notice string, upload *checkoutdefinitions.Upload, testCountBySource map[api.TestDefinitionSource]int, testCountByFallbackReason map[api.TestDefinitionFallbackReason]int, gitRead api.TestDefinitionGitRead) string {
	lines := []string{}
	if notice != "" {
		lines = append(lines, notice)
	}
	if upload != nil {
		lines = append(lines, upload.Warnings...)
	}
	if len(testCountBySource) > 0 {
		lines = append(lines, "Definition: "+upload.DefinitionLine(testCountBySource, testCountByFallbackReason, gitRead))
	}
	return strings.Join(lines, "\n")
}

// noticeWithSessionProfiles adds to notice, beside its Definition: line, which
// session profile the run's tests start with and where Revyl read it, then
// the run's session profile warnings.
func noticeWithSessionProfiles(notice string, sessionProfileLines, warnings []string) string {
	lines := make([]string, 0, len(sessionProfileLines)+len(warnings))
	for _, line := range sessionProfileLines {
		lines = append(lines, "Session profile: "+line)
	}
	return noticeWithWarnings(notice, append(lines, warnings...))
}

func noticeWithWarnings(notice string, warnings []string) string {
	if notice == "" {
		return strings.Join(warnings, "\n")
	}
	return strings.Join(append([]string{notice}, warnings...), "\n")
}
