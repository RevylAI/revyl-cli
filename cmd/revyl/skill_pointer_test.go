package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/skillguide"
	"github.com/revyl/cli/skills"
)

func TestEverySkillPointerMomentResolvesToAnEmbeddedGuide(t *testing.T) {
	for moment, guide := range skillPointerGuides {
		info, ok := skillguide.Lookup(string(guide))
		if !ok || info.Guide != guide {
			t.Errorf("%s points to unknown guide %q", moment, guide)
			continue
		}
		resolved, packageName, path, err := guideShowTarget(string(guide), "")
		if err != nil || resolved != guide {
			t.Errorf("%s: revyl skill show %s does not resolve: %v", moment, guide, err)
			continue
		}
		content, err := skills.PackageFile(packageName, path)
		if err != nil || len(content) == 0 {
			t.Errorf("%s: guide %s has no embedded text at %s/%s: %v", moment, guide, packageName, path, err)
		}
		if !strings.Contains(skillPointerLine(guide), "revyl skill show "+string(guide)) {
			t.Errorf("%s: pointer line does not name revyl skill show %s", moment, guide)
		}
	}
}

func TestSkillPointerShowsOncePerGuideAndConversationUntilRearmed(t *testing.T) {
	clearAgentEnvironment(t)
	setTestHomeDir(t, t.TempDir())
	start := time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)
	steps := []struct {
		name string
		at   time.Duration
		key  string
		want bool
	}{
		{"first dev-loop pointer", 0, "claude_code/|dev-loop", true},
		{"same guide in the same conversation", 10 * time.Minute, "claude_code/|dev-loop", false},
		{"another guide in the same conversation", 11 * time.Minute, "claude_code/|create", true},
		{"same guide in another conversation", 12 * time.Minute, "codex/thread-b|dev-loop", true},
		{"still inside the re-arm window", 44 * time.Minute, "claude_code/|dev-loop", false},
		{"re-armed after compaction-length gap", skillPointerRearm, "claude_code/|dev-loop", true},
		{"clock moved backwards", 5 * time.Minute, "claude_code/|create", true},
	}
	for _, step := range steps {
		if got := claimSkillPointer(start.Add(step.at), step.key); got != step.want {
			t.Fatalf("%s: claim = %v, want %v", step.name, got, step.want)
		}
	}
}

func TestSkillPointerStateStaysBounded(t *testing.T) {
	state := &updateNoticeState{}
	now := time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)
	for i := 0; i < maxSkillPointerEntries*3; i++ {
		skillPointerDue(state, now.Add(time.Duration(i)*time.Second), "conversation-"+string(rune('a'+i%26))+string(rune('a'+i/26))+"|dev-loop")
	}
	if len(state.SkillPointerShownAt) != maxSkillPointerEntries {
		t.Fatalf("remembered %d pointers, want %d", len(state.SkillPointerShownAt), maxSkillPointerEntries)
	}
}

type recordedPointer struct {
	commandID string
	guide     skillguide.Guide
	moment    skillPointerMoment
}

func pointerTestCommand(t *testing.T, path ...string) *cobra.Command {
	t.Helper()
	root := &cobra.Command{Use: "revyl"}
	root.PersistentFlags().Bool("json", false, "")
	root.PersistentFlags().Bool("quiet", false, "")
	parent := root
	for _, name := range path {
		child := &cobra.Command{Use: name, Run: func(*cobra.Command, []string) {}}
		parent.AddCommand(child)
		parent = child
	}
	return parent
}

func captureSkillPointers(t *testing.T) *[]recordedPointer {
	t.Helper()
	var recorded []recordedPointer
	original := recordSkillPointerShown
	recordSkillPointerShown = func(_ *cobra.Command, commandID string, guide skillguide.Guide, moment skillPointerMoment) {
		recorded = append(recorded, recordedPointer{commandID, guide, moment})
	}
	t.Cleanup(func() { recordSkillPointerShown = original })
	return &recorded
}

func TestSkillPointerReachesOnlyDetectedAgentsOutsideJSON(t *testing.T) {
	clearAgentEnvironment(t)
	setTestHomeDir(t, t.TempDir())
	recorded := captureSkillPointers(t)
	cmd := pointerTestCommand(t, "dev")

	var stderr bytes.Buffer
	printAgentSkillPointer(&stderr, cmd, skillPointerDevReady)
	if stderr.Len() != 0 || len(*recorded) != 0 {
		t.Fatalf("a person running the CLI saw %q", stderr.String())
	}

	t.Setenv("CLAUDECODE", "1")
	if err := cmd.Root().PersistentFlags().Set("json", "true"); err != nil {
		t.Fatal(err)
	}
	printAgentSkillPointer(&stderr, cmd, skillPointerDevReady)
	if stderr.Len() != 0 {
		t.Fatalf("--json output got a pointer: %q", stderr.String())
	}

	if err := cmd.Root().PersistentFlags().Set("json", "false"); err != nil {
		t.Fatal(err)
	}
	printAgentSkillPointer(&stderr, cmd, skillPointerDevReady)
	printAgentSkillPointer(&stderr, cmd, skillPointerDevFailed)
	if got := strings.Count(stderr.String(), "revyl skill show dev-loop"); got != 1 {
		t.Fatalf("pointer printed %d times, want once per guide: %q", got, stderr.String())
	}
	if len(*recorded) != 1 || (*recorded)[0].guide != skillguide.DevLoop || (*recorded)[0].moment != skillPointerDevReady {
		t.Fatalf("recorded = %+v, want one dev-loop pointer at dev_ready", *recorded)
	}
}

func TestSkillPointerMomentAfterMapsCommandOutcomes(t *testing.T) {
	clearAgentEnvironment(t)
	failedRun := analytics.CompletedWithExitCode(errors.New("failed"), analytics.CommandCompletion{ExitCode: 1, Domain: "test_run", DomainStatus: "failed"})
	cases := []struct {
		path   []string
		err    error
		want   skillPointerMoment
		wantOK bool
	}{
		{[]string{"dev"}, errors.New("boom"), skillPointerDevFailed, true},
		{[]string{"dev"}, nil, "", false},
		{[]string{"test", "create"}, nil, skillPointerTestAuthoring, true},
		{[]string{"test", "push"}, nil, "", false},
		{[]string{"test", "push"}, errors.New("invalid yaml"), skillPointerTestAuthoring, true},
		{[]string{"test", "run"}, failedRun, skillPointerRunFailed, true},
		{[]string{"workflow", "run"}, nil, "", false},
		{[]string{"atlas", "search"}, nil, skillPointerAtlas, true},
		{[]string{"explore", "run"}, nil, skillPointerAtlas, true},
		{[]string{"atlas"}, nil, "", false},
		{[]string{"app", "list"}, nil, "", false},
	}
	for _, tc := range cases {
		got, ok := skillPointerMomentAfter(pointerTestCommand(t, tc.path...), tc.err)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("%v (err %v) = %q, %v; want %q, %v", tc.path, tc.err, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestDetachedDevLoopNeverPrintsOrClaimsThePointer(t *testing.T) {
	clearAgentEnvironment(t)
	setTestHomeDir(t, t.TempDir())
	t.Setenv("CLAUDECODE", "1")
	t.Setenv(devDetachedEnv, "1")
	recorded := captureSkillPointers(t)
	original := claimSkillPointer
	claimed := false
	claimSkillPointer = func(time.Time, string) bool { claimed = true; return true }
	t.Cleanup(func() { claimSkillPointer = original })

	var stderr bytes.Buffer
	printAgentSkillPointer(&stderr, pointerTestCommand(t, "dev"), skillPointerDevReady)

	if stderr.Len() != 0 || claimed || len(*recorded) != 0 {
		t.Fatalf("detached child printed %q, claimed=%v, recorded=%d", stderr.String(), claimed, len(*recorded))
	}
}
