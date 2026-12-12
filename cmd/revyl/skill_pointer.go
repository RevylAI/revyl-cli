package main

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/agentinfo"
	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/commandanalytics"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/skillguide"
)

// skillPointerMoment is a decision point at which a detected agent is pointed
// to the workflow guide for its next step. It is a bounded analytics value.
type skillPointerMoment string

const (
	skillPointerDevReady      skillPointerMoment = "dev_ready"
	skillPointerDevFailed     skillPointerMoment = "dev_failed"
	skillPointerTestAuthoring skillPointerMoment = "test_authoring"
	skillPointerRunFailed     skillPointerMoment = "run_failed"
	skillPointerAtlas         skillPointerMoment = "atlas"
)

// skillPointerGuides is the one table of pointer moments. Commands never print
// their own guide pointers; they name a moment and printAgentSkillPointer
// owns the text, gating, and rate limit.
var skillPointerGuides = map[skillPointerMoment]skillguide.Guide{
	skillPointerDevReady:      skillguide.DevLoop,
	skillPointerDevFailed:     skillguide.DevLoop,
	skillPointerTestAuthoring: skillguide.Create,
	skillPointerRunFailed:     skillguide.Analyze,
	skillPointerAtlas:         skillguide.Atlas,
}

// skillPointerRearm re-arms a guide's pointer for the same conversation, so a
// long dev loop whose guide was compacted out of context sees it again. It
// sits between feedbackHintInterval and agentConversationIdleGap.
const skillPointerRearm = 45 * time.Minute

// maxSkillPointerEntries bounds the remembered conversation-and-guide pairs.
const maxSkillPointerEntries = maxFrictionHintSessions * 4

var claimSkillPointer = func(now time.Time, key string) bool {
	return updateNoticeStateLocked(now, func(state *updateNoticeState) (bool, bool) {
		return skillPointerDue(state, now, key), true
	})
}

// skillPointerDue reports whether key (a conversation and guide) has not seen
// its pointer within skillPointerRearm, and records now for it when due.
func skillPointerDue(state *updateNoticeState, now time.Time, key string) bool {
	for existing, shownAt := range state.SkillPointerShownAt {
		if elapsed := now.Sub(shownAt); elapsed >= skillPointerRearm || elapsed < 0 {
			delete(state.SkillPointerShownAt, existing)
		}
	}
	if _, shown := state.SkillPointerShownAt[key]; shown {
		return false
	}
	if state.SkillPointerShownAt == nil {
		state.SkillPointerShownAt = map[string]time.Time{}
	}
	state.SkillPointerShownAt[key] = now
	for len(state.SkillPointerShownAt) > maxSkillPointerEntries {
		oldest := ""
		for existing, shownAt := range state.SkillPointerShownAt {
			if oldest == "" || shownAt.Before(state.SkillPointerShownAt[oldest]) {
				oldest = existing
			}
		}
		delete(state.SkillPointerShownAt, oldest)
	}
	return true
}

var recordSkillPointerShown = func(cmd *cobra.Command, commandID string, guide skillguide.Guide, moment skillPointerMoment) {
	if analytics.TelemetryWithheld(cmd.Context()) {
		return
	}
	analytics.NewFromEnv(analytics.Config{
		Version:    version,
		Commit:     commit,
		Date:       date,
		BackendURL: config.GetBackendURL(commandDevMode(cmd)),
	}).RecordSkillPointerShown(cmd, commandID, string(guide), string(moment))
}

func skillPointerLine(guide skillguide.Guide) string {
	return fmt.Sprintf("Revyl guide for this step: run `revyl skill show %s` (or read references/%s.md in the installed revyl-cli skill) before your next revyl command.", guide, guide)
}

// printAgentSkillPointer points a detected coding agent to the guide for
// moment on stderr, at most once per guide per conversation every
// skillPointerRearm. People running the CLI themselves, --json and --quiet
// runs, the commands frictionHintSkips, and a detached dev loop (whose stderr
// is its log; the foreground parent prints the pointer instead) never see it.
func printAgentSkillPointer(stderr io.Writer, cmd *cobra.Command, moment skillPointerMoment) {
	guide, known := skillPointerGuides[moment]
	agent := agentinfo.Detect()
	if !known || agent.Name == "" || cmd == nil || isDetachedDevChild() || frictionHintSkips(cmd) || skillPointerSilenced(cmd) {
		return
	}
	if !claimSkillPointer(time.Now(), agent.Name+"/"+agent.SessionID+"|"+string(guide)) {
		return
	}
	fmt.Fprintln(stderr, skillPointerLine(guide))
	commandID := analytics.CommandIDFromContext(cmd.Context())
	if commandID == "" {
		commandID = commandanalytics.LastCommandID()
	}
	recordSkillPointerShown(cmd, commandID, guide, moment)
}

func skillPointerSilenced(cmd *cobra.Command) bool {
	for _, name := range []string{"json", "quiet"} {
		if flag := cmd.Flag(name); flag != nil && flag.Value.String() == "true" {
			return true
		}
	}
	return false
}

// skillPointerMomentAfter maps a finished command and its outcome to a pointer
// moment. Moments reached mid-command, such as skillPointerDevReady, are
// printed where they happen instead.
func skillPointerMomentAfter(cmd *cobra.Command, err error) (skillPointerMoment, bool) {
	if cmd == nil || !commandBodyStarted() {
		return "", false
	}
	var completedErr *analytics.CompletedError
	if errors.As(err, &completedErr) {
		completion := completedErr.Completion()
		if (completion.Domain == "test_run" || completion.Domain == "workflow_run") && completion.DomainStatus == "failed" {
			return skillPointerRunFailed, true
		}
	}
	failed := err != nil && analytics.FailureClassForError(err) != analytics.FailureClassCancelled
	switch path := cmd.CommandPath(); {
	case path == "revyl dev" && failed:
		return skillPointerDevFailed, true
	case path == "revyl test create",
		(path == "revyl test push" || path == "revyl test validate") && failed:
		return skillPointerTestAuthoring, true
	case path == "revyl explore run":
		return skillPointerAtlas, true
	}
	topLevel := cmd
	for topLevel.HasParent() && topLevel.Parent().HasParent() {
		topLevel = topLevel.Parent()
	}
	if topLevel.Name() == "atlas" && topLevel != cmd {
		return skillPointerAtlas, true
	}
	return "", false
}

func printAgentSkillPointerAfter(stderr io.Writer, cmd *cobra.Command, err error) {
	if moment, ok := skillPointerMomentAfter(cmd, err); ok {
		printAgentSkillPointer(stderr, cmd, moment)
	}
}
