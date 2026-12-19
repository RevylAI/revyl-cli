package sessionprofile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/config"
)

// Capabilities the backend lists on its versioned session_profile_starts read
// once every replica takes the pick they name.
const (
	// BackendCapabilityTestRunSessionProfilePicks takes a named or none
	// session_profile, with its project, on a test run.
	BackendCapabilityTestRunSessionProfilePicks = "test_run_session_profile_picks"
	// BackendCapabilityWorkflowRunSessionProfilePicks takes a workflow run's
	// session_profile_by_test_id.
	BackendCapabilityWorkflowRunSessionProfilePicks = "workflow_run_session_profile_picks"
	// BackendCapabilityStoredSessionProfilePicks saves and clears a test's
	// session profile pick.
	BackendCapabilityStoredSessionProfilePicks = "stored_session_profile_picks"
	// BackendCapabilityTestRunCheckoutSessionProfiles runs the session
	// profiles a test or workflow run's checkout sends, with or without its
	// test files.
	BackendCapabilityTestRunCheckoutSessionProfiles = "test_run_checkout_session_profiles"
	// BackendCapabilityExplorationRunSessionProfilePicks takes a named or
	// default session_profile, with its project, on an exploration launch.
	BackendCapabilityExplorationRunSessionProfilePicks = "exploration_run_session_profile_picks"
)

// StartCapabilityLister reads the backend's versioned session_profile_starts
// capability list.
type StartCapabilityLister interface {
	GetSessionProfileStartCapabilities(ctx context.Context) ([]string, error)
}

// StartCapabilitySupported reports whether the backend lists capability on its
// session_profile_starts read. A backend older than that read lists none of
// the start capabilities.
func StartCapabilitySupported(ctx context.Context, backend StartCapabilityLister, capability string) (bool, error) {
	capabilities, err := backend.GetSessionProfileStartCapabilities(ctx)
	var apiErr *api.APIError
	if err != nil && !(errors.As(err, &apiErr) && apiErr.StatusCode == 404) {
		return false, err
	}
	return slices.Contains(capabilities, capability), nil
}

// RequireStartCapability fails unless the backend lists capability, so a pick
// never goes to a backend that would ignore or refuse it. feature names what
// needs it in the error.
func RequireStartCapability(ctx context.Context, backend StartCapabilityLister, capability, feature string) error {
	supported, err := StartCapabilitySupported(ctx, backend, capability)
	if err != nil {
		return fmt.Errorf("%s: could not check whether the Revyl backend supports it: %w", feature, err)
	}
	if !supported {
		return &RefusalError{Code: refusalCodePickNeedsNewerBackend, Detail: feature + " needs a newer Revyl backend"}
	}
	return nil
}

// ResolveRunPick turns a test run's one-off pick into what it sends: none, or
// a session profile name of this directory's project, project.id in the
// .revyl/config.yaml at checkoutConfigPath ("" when the directory is in no
// project, and checkoutConfigErr why revyl couldn't read it). A flag value
// never asks for a project's default, so "default" is just a session profile
// name here.
func ResolveRunPick(pick, checkoutConfigPath string, checkoutConfigErr error) (api.SessionProfilePick, error) {
	pick = strings.TrimSpace(pick)
	if pick == config.NoSessionProfile {
		return api.NoSessionProfilePick, nil
	}
	if !config.ValidSessionProfileName(pick) {
		return api.SessionProfilePick{}, InvalidPickRefusal("session profile %q isn't a session profile name: use 1-64 lowercase letters, digits or hyphens, or none", pick)
	}
	projectID, found, err := directoryProjectID(checkoutConfigPath, checkoutConfigErr)
	if err != nil {
		return api.SessionProfilePick{}, fmt.Errorf("session profile %s names a profile of this directory's project, but %w", pick, err)
	}
	if !found {
		return api.SessionProfilePick{}, InvalidPickRefusal("session profile %s %s", pick, missingDirectoryProjectRefusalReason)
	}
	return api.SessionProfilePick{Name: pick, ProjectID: projectID}, nil
}

const missingDirectoryProjectRefusalReason = "names a profile of this directory's project, but revyl finds no .revyl/config.yaml with project.id from this directory; run it in your app's checkout, or point -C at one"

// directoryProjectID is project.id in the .revyl/config.yaml at
// checkoutConfigPath, and whether the directory is in a project, failing with
// why revyl can't read the config of the one it's in.
func directoryProjectID(checkoutConfigPath string, checkoutConfigErr error) (uuid.UUID, bool, error) {
	if checkoutConfigErr != nil {
		return uuid.Nil, false, fmt.Errorf("revyl can't read this directory's .revyl/config.yaml: %w", checkoutConfigErr)
	}
	if checkoutConfigPath == "" {
		return uuid.Nil, false, nil
	}
	projectID, err := CheckoutProjectID(checkoutConfigPath)
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("revyl can't read project.id in %s: %w", checkoutConfigPath, err)
	}
	return projectID, true, nil
}

// WorkflowTest is one of a workflow's tests, by the ID and name a workflow
// run's one-off picks name it.
type WorkflowTest struct {
	ID   string
	Name string
}

// WorkflowTestPick is a workflow run's one-off pick for one of its tests: the
// test's name, and a session profile name or none.
type WorkflowTestPick struct {
	TestName       string
	SessionProfile string
}

// ResolveWorkflowRunPicks turns a workflow run's one-off picks into the
// session_profile_by_test_id it sends. Each test name matches one of tests
// ignoring case, as Revyl keeps test names unique that way, and a session
// profile name comes from this directory's project, project.id in the
// .revyl/config.yaml at checkoutConfigPath ("" when the directory is in no
// project, and checkoutConfigErr why revyl couldn't read it).
func ResolveWorkflowRunPicks(picks []WorkflowTestPick, tests []WorkflowTest, checkoutConfigPath string, checkoutConfigErr error) (map[string]api.SessionProfilePick, error) {
	directoryProject, hasDirectoryProject, directoryProjectErr := directoryProjectID(checkoutConfigPath, checkoutConfigErr)
	resolved := make(map[string]api.SessionProfilePick, len(picks))
	for _, pick := range picks {
		testName, sessionProfile := strings.TrimSpace(pick.TestName), strings.TrimSpace(pick.SessionProfile)
		index := slices.IndexFunc(tests, func(test WorkflowTest) bool { return strings.EqualFold(test.Name, testName) })
		if index < 0 {
			names := make([]string, 0, len(tests))
			for _, test := range tests {
				names = append(names, test.Name)
			}
			return nil, InvalidPickRefusal("the workflow has no test named %q; its tests are %s", testName, strings.Join(names, ", "))
		}
		test := tests[index]
		if _, picked := resolved[test.ID]; picked {
			return nil, InvalidPickRefusal("test %s has two session profile picks; give each test one", test.Name)
		}
		switch {
		case sessionProfile == config.NoSessionProfile:
			resolved[test.ID] = api.NoSessionProfilePick
		case !config.ValidSessionProfileName(sessionProfile):
			return nil, InvalidPickRefusal("session profile %q for test %s isn't a session profile name: use 1-64 lowercase letters, digits or hyphens, or none", sessionProfile, test.Name)
		case directoryProjectErr != nil:
			return nil, fmt.Errorf("session profile %s for test %s names a profile of this directory's project, but %w", sessionProfile, test.Name, directoryProjectErr)
		case !hasDirectoryProject:
			return nil, InvalidPickRefusal("session profile %s for test %s %s", sessionProfile, test.Name, missingDirectoryProjectRefusalReason)
		default:
			resolved[test.ID] = api.SessionProfilePick{Name: sessionProfile, ProjectID: directoryProject}
		}
	}
	return resolved, nil
}

// PickSourceOfWorkflowRun is the session_profile_pick analytics value of a
// workflow run's one-off picks: explicit when any test picks a session
// profile by name, else none.
func PickSourceOfWorkflowRun(picks map[string]api.SessionProfilePick) PickSource {
	for _, pick := range picks {
		if pick != api.NoSessionProfilePick {
			return PickExplicit
		}
	}
	return PickNone
}

// StartInstruction is the session_profile and session_profile_source a test
// run sends for pick.
func StartInstruction(pick api.SessionProfilePick) (*api.SessionProfileRequest, *api.SessionProfileSource) {
	if pick == api.NoSessionProfilePick {
		return &api.SessionProfileRequest{Instruction: api.SessionProfileInstructionKindNone}, nil
	}
	return &api.SessionProfileRequest{Instruction: api.SessionProfileInstructionKindNamed, Name: pick.Name}, &api.SessionProfileSource{ProjectId: pick.ProjectID}
}

// PickSourceOf is the session_profile_pick analytics value of an explicit pick.
func PickSourceOf(pick api.SessionProfilePick) PickSource {
	if pick == api.NoSessionProfilePick {
		return PickNone
	}
	return PickExplicit
}
