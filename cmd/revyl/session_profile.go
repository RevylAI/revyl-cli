package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/sessionprofile"
	"github.com/revyl/cli/internal/ui"
	"github.com/spf13/cobra"
)

const sessionProfileFlagUsage = "Session profile from .revyl/config.yaml for Revyl to run before the session is ready (waits until it finishes), or none to skip the project's default_profile"

const exploreSessionProfileFlagUsage = "Session profile from .revyl/config.yaml for Revyl to run on every explorer before it explores (Revyl reads it from Git, without uncommitted changes), or none to skip the project's default_profile, which --auth-instructions also skips"

const runSessionProfileFlagUsage = "Session profile this run starts with, by name from this directory's project (-C points at another), or none to start without one; replaces the test's own pick for this run only and can't go with --cookies-file"

const workflowRunSessionProfileFlagUsage = "One test's session profile for this run only, never saved, as <test-name>=<session-profile-name> from this directory's project (-C points at another), or <test-name>=none to run that test with none (repeatable, once per test); a test left out keeps its own pick"

// resolveRunSessionProfilePick resolves a test run's --session-profile into
// the pick it sends, a name from this directory's project, fails before the
// run when the backend doesn't list capability, and records the pick's
// session_profile_pick analytics value. Errors reach analytics as a fixed
// diagnostic, since profile names are customer-authored.
func resolveRunSessionProfilePick(cmd *cobra.Command, backend sessionprofile.StartCapabilityLister, pick, capability, feature string) (api.SessionProfilePick, error) {
	checkoutConfigPath, checkoutConfigErr := currentCheckoutConfigPath()
	resolved, err := sessionprofile.ResolveRunPick(pick, checkoutConfigPath, checkoutConfigErr)
	if err != nil {
		return api.SessionProfilePick{}, analytics.WithSafeDiagnostic(err, "session profile pick is not usable")
	}
	if err := sessionprofile.RequireStartCapability(cmd.Context(), backend, capability, feature); err != nil {
		return api.SessionProfilePick{}, err
	}
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Properties: map[string]any{"session_profile_pick": string(sessionprofile.PickSourceOf(resolved))}})
	return resolved, nil
}

// resolveWorkflowRunSessionProfilePicks resolves workflow run's repeated
// --session-profile <test-name>=(<session-profile-name> | none) into the
// session_profile_by_test_id it sends, fails before the run when the backend
// doesn't list workflow run picks, and records the picks' session_profile_pick
// analytics value. Errors reach analytics as a fixed diagnostic, since test
// and session profile names are customer-authored.
func resolveWorkflowRunSessionProfilePicks(cmd *cobra.Command, client *api.Client, workflowID string, values []string) (map[string]api.SessionProfilePick, error) {
	picks := make([]sessionprofile.WorkflowTestPick, 0, len(values))
	for _, value := range values {
		separator := strings.LastIndex(value, "=")
		if separator <= 0 {
			return nil, analytics.WithSafeDiagnostic(sessionprofile.InvalidPickRefusal("--session-profile takes <test-name>=<session-profile-name> or <test-name>=none, not %q", value), "session profile pick is not usable")
		}
		picks = append(picks, sessionprofile.WorkflowTestPick{TestName: value[:separator], SessionProfile: value[separator+1:]})
	}
	workflowInfo, err := client.GetWorkflowInfo(cmd.Context(), workflowID)
	if err != nil {
		return nil, analytics.WithSafeDiagnostic(fmt.Errorf("read workflow tests: %w", err), lookupFailureDiagnostic("workflow", err))
	}
	tests := make([]sessionprofile.WorkflowTest, 0, len(workflowInfo.TestInfo))
	for _, test := range workflowInfo.TestInfo {
		tests = append(tests, sessionprofile.WorkflowTest{ID: test.ID, Name: test.Name})
	}
	checkoutConfigPath, checkoutConfigErr := currentCheckoutConfigPath()
	resolved, err := sessionprofile.ResolveWorkflowRunPicks(picks, tests, checkoutConfigPath, checkoutConfigErr)
	if err != nil {
		return nil, analytics.WithSafeDiagnostic(err, "session profile pick is not usable")
	}
	if err := sessionprofile.RequireStartCapability(cmd.Context(), client, sessionprofile.BackendCapabilityWorkflowRunSessionProfilePicks, "--session-profile on revyl workflow run"); err != nil {
		return nil, err
	}
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Properties: map[string]any{"session_profile_pick": string(sessionprofile.PickSourceOfWorkflowRun(resolved))}})
	return resolved, nil
}

// currentCheckoutConfigPath is the .revyl/config.yaml of the checkout the
// command runs in, "" outside one, or why revyl can't read it.
func currentCheckoutConfigPath() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	project, err := config.ResolveProjectContext(cwd, "")
	var configErr *config.ConfigError
	if errors.As(err, &configErr) && (configErr.Code == "config_not_found" || configErr.Code == "git_worktree_unavailable") {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return project.ConfigPath, nil
}

// A detached dev loop writes one of these to its claim while it is in a phase
// with its own time limit, so the detach parent starts its readiness wait only
// after that phase finishes.
const (
	devLoopWaitingForSessionProfile = "session_profile_running"
	devLoopInstallingApp            = "app_installing"
)

// sessionProfileRuntime sends a project's session profile with the device
// sessions this invocation starts, reports how Revyl's hosted run of it goes,
// and remembers which profile a started or reused session has.
type sessionProfileRuntime struct {
	start        sessionprofile.Start
	projectRoot  string
	explicitPick string

	mu                 sync.Mutex
	applied            string
	firstLaunchPending bool
}

// devSessionProfile is the active runtime for the current command invocation,
// nil when its starts send no session profile.
var devSessionProfile *sessionProfileRuntime

// initDevSessionProfile resolves the session profile this invocation's starts
// send from the checkout: the explicit pick, else session.default_profile, by
// name with its definition and script. A pick the project doesn't define
// fails; analytics gets a fixed diagnostic, since profile names are
// customer-authored.
func initDevSessionProfile(ctx context.Context, projectRoot, configPath string, session config.AuthoredSession, explicitPick string) error {
	devSessionProfile = nil
	start, err := sessionprofile.ResolveStart(ctx, sessionprofile.StartOptions{
		Session:      session,
		ProjectRoot:  projectRoot,
		ConfigPath:   configPath,
		Pick:         explicitPick,
		FromCheckout: true,
		Asked:        explicitPick != "" && explicitPick != config.NoSessionProfile,
	})
	if err != nil {
		return analytics.WithSafeDiagnostic(err, "session profile is not usable")
	}
	if start.Instruction == nil && explicitPick == "" {
		return nil
	}
	devSessionProfile = &sessionProfileRuntime{start: start, projectRoot: projectRoot, explicitPick: explicitPick}
	return nil
}

// checkSessionProfilePick fails a pick the project doesn't define. The error
// lists the project's profiles for the person, while analytics gets a fixed
// diagnostic, since profile names are customer-authored.
func checkSessionProfilePick(session config.AuthoredSession, configPath, explicitPick string) error {
	_, err := sessionprofile.ResolvePick(session, configPath, explicitPick)
	return analytics.WithSafeDiagnostic(err, "session profile is not defined")
}

// sessionWithoutProfilesInsideComputer drops the project's profiles for a start
// inside a computer, where no session profile runs, and fails an explicit pick
// there.
func sessionWithoutProfilesInsideComputer(session config.AuthoredSession, explicitPick string) (config.AuthoredSession, error) {
	if explicitPick != "" && explicitPick != config.NoSessionProfile {
		return session, fmt.Errorf("session profile %q can't run inside a computer; pass --session-profile none or --computer none", explicitPick)
	}
	session.DefaultProfile, session.Profiles = nil, nil
	return session, nil
}

// prepareStart puts the session profile on a new session's start and reports
// each status of Revyl's run of it.
func (r *sessionProfileRuntime) prepareStart(ctx context.Context, opts devicesession.StartSessionOptions) devicesession.StartSessionOptions {
	if r == nil {
		return opts
	}
	r.mu.Lock()
	r.applied, r.firstLaunchPending = "", false
	r.mu.Unlock()
	opts.SessionProfile = r.start
	opts.OnSessionProfile = func(report api.SessionProfileReport) { r.observe(ctx, report) }
	return opts
}

func (r *sessionProfileRuntime) observe(ctx context.Context, report api.SessionProfileReport) {
	waiting := report.Status == api.SessionProfileReportStatusPending || report.Status == api.SessionProfileReportStatusRunning
	if waiting {
		markDetachedDevLoopPhase(r.projectRoot, devLoopWaitingForSessionProfile)
	} else {
		markDetachedDevLoopPhase(r.projectRoot, "")
	}
	ui.StopSpinner()
	switch report.Status {
	case api.SessionProfileReportStatusPending:
		ui.PrintInfo("Session profile %s is waiting for Revyl's hosted runner...", report.Name)
	case api.SessionProfileReportStatusRunning:
		ui.PrintInfo("Running session profile %s on Revyl...", report.Name)
	case api.SessionProfileReportStatusSucceeded:
		r.mu.Lock()
		r.applied, r.firstLaunchPending = report.Name, true
		r.mu.Unlock()
		ui.PrintDim("Applied session profile %s", report.Name)
		analytics.SetCommandCompletion(ctx, analytics.CommandCompletion{Properties: map[string]any{"session_profile_pick": string(r.start.Pick), "session_profile_script_sent": r.start.SendsScript()}})
	}
}

// rememberAppliedProfile records the profile a new session started with, so
// reuse and auth refresh know it. A failed record leaves the running session
// in place and warns that later commands won't know its profile.
func (r *sessionProfileRuntime) rememberAppliedProfile(workDir, sessionID string) {
	name := r.appliedProfileName()
	if name == "" {
		return
	}
	if err := sessionprofile.SaveAppliedProfile(workDir, sessionID, sessionprofile.AppliedProfile{Name: name}); err != nil {
		ui.PrintWarning("Couldn't record that this session started with session profile %s (%v), so reusing it and `revyl dev auth refresh` won't know its profile; stop it and start a new one to fix that", name, err)
	}
}

// adoptReusedSession loads the profile a reused session started with and
// fails an explicit pick that only a fresh session could honor.
func (r *sessionProfileRuntime) adoptReusedSession(workDir, sessionID string) error {
	if r == nil {
		return nil
	}
	applied, err := r.loadSessionAppliedProfile(workDir, sessionID)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.applied, r.firstLaunchPending = "", false
	if applied != nil {
		r.applied = applied.Name
	}
	r.mu.Unlock()
	return nil
}

// takeFirstLaunch reports the profile that ran on the session this invocation
// started when the app has yet to launch there, and marks that launch taken.
// The worker opens the profile's deep link on that launch, so the launch
// failing means the profile's sign-in never reached the app.
func (r *sessionProfileRuntime) takeFirstLaunch() (string, bool) {
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.firstLaunchPending {
		return "", false
	}
	r.firstLaunchPending = false
	return r.applied, true
}

// pendingFirstLaunch reports what takeFirstLaunch would without taking it,
// for a launch that is skipped.
func (r *sessionProfileRuntime) pendingFirstLaunch() (string, bool) {
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.applied, r.firstLaunchPending
}

// refusePickForRunningSession fails an explicit pick that a session already
// running in a dev context didn't start with, before the command shows that
// session instead of starting one.
func (r *sessionProfileRuntime) refusePickForRunningSession(workDir, sessionID string) error {
	if r == nil {
		return nil
	}
	_, err := r.loadSessionAppliedProfile(workDir, sessionID)
	return err
}

// loadSessionAppliedProfile returns the profile an existing session started
// with, failing an explicit pick that only a fresh session could honor.
func (r *sessionProfileRuntime) loadSessionAppliedProfile(workDir, sessionID string) (*sessionprofile.AppliedProfile, error) {
	applied, err := sessionprofile.LoadAppliedProfile(workDir, sessionID)
	if err != nil {
		return nil, err
	}
	if r.explicitPick == "" {
		return applied, nil
	}
	startedWith := config.NoSessionProfile
	if applied != nil {
		startedWith = applied.Name
	}
	if r.explicitPick != startedWith {
		return nil, fmt.Errorf("session profile %s requires a fresh device session, since this one started with %s; stop the existing loop (`stop_dev_loop` in MCP or `revyl dev stop` in the CLI), then retry", r.explicitPick, startedWith)
	}
	return applied, nil
}

// appliedProfileName is the profile the current session started with.
func (r *sessionProfileRuntime) appliedProfileName() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.applied
}

// refreshSessionProfileDeepLink answers `revyl dev auth refresh` for a project
// with session profiles. Revyl's hosted runner opens a profile's deep link
// once, when the session starts, and the CLI never holds the profile's
// outputs, so only a fresh session runs the profile again.
func refreshSessionProfileDeepLink(cmd *cobra.Command) error {
	deviceMgr, err := getDeviceSessionMgr(cmd)
	if err != nil {
		return err
	}
	fail := func(code, message, action string) error {
		return analytics.WithSafeDiagnostic(devAuthRefreshError(cmd, code, message, action), fmt.Sprintf("session profile deep link refresh failed (%s)", code))
	}
	session, err := resolveSessionTarget(cmd, deviceMgr)
	if err != nil {
		return fail("no_session",
			fmt.Sprintf("no active device session: %v", err),
			"start one with `revyl dev` or `revyl device start`")
	}
	restartAction := "restart_session: run `revyl dev stop` then `revyl dev` so the session profile runs again at boot"
	applied, err := sessionprofile.LoadAppliedProfile(deviceMgr.WorkDir(), session.SessionID)
	if err != nil {
		return fail("session_profile_load_failed", err.Error(), restartAction)
	}
	if applied == nil {
		return fail("no_session_profile", "this session started without a session profile", restartAction)
	}
	return fail("no_deep_link", fmt.Sprintf("session profile %s ran on Revyl's hosted runner, which applies its outputs, deep link included, only when the session starts", applied.Name), restartAction)
}

func markDetachedDevLoopPhase(repoRoot, phase string) {
	if !isDetachedDevChild() {
		return
	}
	_ = writeManagedRuntimeFile(devActiveLoopPath(repoRoot, os.Getpid()), []byte(phase))
}
