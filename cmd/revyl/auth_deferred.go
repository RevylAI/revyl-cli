package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/agentinfo"
	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/gitremote"
	"github.com/revyl/cli/internal/ui"
)

const (
	authLoginStatusPending       = "pending"
	authLoginStatusAuthenticated = "authenticated"

	authResumeCommand = "revyl auth login --resume"

	loginModeWait        = "wait"
	loginModeNoWait      = "no_wait"
	loginModeResume      = "resume"
	loginModeResumeCheck = "resume_check"

	// minimumReusablePendingWindow keeps --no-wait from handing out a link
	// that would expire before a person could plausibly act on it.
	minimumReusablePendingWindow = 5 * time.Minute

	// pendingApprovalCheckTimeout bounds the one poll another command makes
	// on its way to its own work.
	pendingApprovalCheckTimeout = 10 * time.Second
)

const authLoginPendingInstructions = "A person must open approval_url, sign in or sign up, check that the page shows user_code, and approve. " +
	"Give them the link and code, then run resume_command; any other revyl command also finishes the sign-in once it is approved."

// authLoginOutput is the stable --json result of 'revyl auth login' with
// --no-wait or --resume. The device code never appears in it.
type authLoginOutput struct {
	Status           string `json:"status"`
	ApprovalURL      string `json:"approval_url,omitempty"`
	UserCode         string `json:"user_code,omitempty"`
	ExpiresAt        string `json:"expires_at,omitempty"`
	ExpiresInSeconds int    `json:"expires_in_seconds,omitempty"`
	ResumeCommand    string `json:"resume_command,omitempty"`
	Instructions     string `json:"instructions,omitempty"`
	Email            string `json:"email,omitempty"`
	OrgID            string `json:"org_id,omitempty"`
}

// printAuthLoginOutput writes the result without HTML escaping, so an agent
// that relays approval_url verbatim never hands its person "\u0026".
func printAuthLoginOutput(output authLoginOutput) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(output); err != nil {
		return fmt.Errorf("failed to encode login result: %w", err)
	}
	return nil
}

// deviceApprovalURL is the link a person opens, with the organization to
// approve preselected: by ID when it is known, otherwise by name.
func deviceApprovalURL(authorization *auth.DeviceAuthorization, organization *organizationLogin) string {
	approvalURL := auth.WithSignupAttribution(
		authorization.VerificationUriComplete,
		auth.SignupFlowDeviceApproval,
		auth.SignupAttribution{Command: auth.SignupCommandAuthLogin, Version: version},
	)
	parsed, err := url.Parse(approvalURL)
	if err != nil || organization == nil {
		return approvalURL
	}
	query := parsed.Query()
	if organization.id != "" {
		query.Set("organization_id", organization.id)
	} else {
		query.Set("organization", organization.reference)
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func pendingLoginOutput(pending *auth.PendingDeviceAuthorization, now time.Time) authLoginOutput {
	return authLoginOutput{
		Status:           authLoginStatusPending,
		ApprovalURL:      pending.ApprovalURL,
		UserCode:         pending.UserCode,
		ExpiresAt:        pending.ExpiresAt.UTC().Format(time.RFC3339),
		ExpiresInSeconds: int(pending.RemainingAt(now).Seconds()),
		ResumeCommand:    authResumeCommand,
		Instructions:     pendingLoginInstructions(pending),
	}
}

func pendingLoginInstructions(pending *auth.PendingDeviceAuthorization) string {
	if pending.Organization == "" {
		return authLoginPendingInstructions
	}
	return "A person must open approval_url, sign in, check that the page shows user_code, choose the organization " + strconv.Quote(pending.Organization) + ", and approve. " +
		"Give them the link, code and organization, then run resume_command."
}

// recordLoginMode attaches which login shape ran, and later its outcome, to
// the command's terminal analytics event, so approvals can be measured per
// agent host without recording any flag value.
func recordLoginMode(cmd *cobra.Command, mode string) {
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
		Domain:     "auth.login",
		Properties: map[string]interface{}{"login_mode": mode},
	})
}

func recordLoginOutcome(cmd *cobra.Command, outcome string, properties map[string]interface{}) {
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
		Domain:       "auth.login",
		DomainStatus: outcome,
		Properties:   properties,
	})
}

// deviceAuthConfig describes this install to the approval page.
func deviceAuthConfig(backendURL, clientInstanceID string, resumable bool) auth.DeviceAuthConfig {
	return auth.DeviceAuthConfig{
		BackendURL:       backendURL,
		ClientInstanceID: clientInstanceID,
		DeviceLabel:      auth.CurrentDeviceLabel(),
		ClientSource:     auth.ClientSourceFromEnv(),
		Resumable:        resumable,
		AgentHost:        agentinfo.Detect().Name,
		Repository:       currentRepositoryLabel(),
	}
}

var repositoryLabelDisallowed = regexp.MustCompile(`[^A-Za-z0-9._/-]+`)

// currentRepositoryLabel names the repository the CLI runs in, as the
// origin's owner/name or else the checkout's directory name, reduced to the
// characters the backend accepts. It is empty outside a Git checkout.
func currentRepositoryLabel() string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// #nosec G204 -- fixed git arguments, no shell.
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return ""
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return ""
	}
	label := filepath.Base(root)
	if reference, err := gitremote.ResolveRepository(root); err == nil && reference.Name != "" {
		label = reference.Name
		if reference.Namespace != "" {
			label = reference.Namespace + "/" + reference.Name
		}
	}
	label = strings.Trim(repositoryLabelDisallowed.ReplaceAllString(label, "-"), "-")
	if len(label) > 100 {
		label = label[len(label)-100:]
	}
	return label
}

func currentBackendOrigin(devMode bool) (string, error) {
	return config.BackendOrigin(config.GetBackendURL(devMode))
}

// startDeviceApprovalWithoutWaiting registers a resumable authorization,
// stores it for a later invocation, prints the approval link, and exits.
// While an earlier request is still open for this backend it is printed
// again instead, so an agent that runs this twice hands its person one link.
func startDeviceApprovalWithoutWaiting(cmd *cobra.Command, mgr *auth.Manager, devMode bool, organization *organizationLogin) error {
	recordLoginMode(cmd, loginModeNoWait)
	jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json")
	now := time.Now()

	backendURL := config.GetBackendURL(devMode)
	origin, err := config.BackendOrigin(backendURL)
	if err != nil {
		return fmt.Errorf("could not resolve the Revyl backend: %w", err)
	}

	pending, err := mgr.LoadPendingDeviceAuthorization(now)
	if err != nil {
		return err
	}
	reference := ""
	if organization != nil {
		reference = organization.reference
	}
	if pending == nil || pending.BackendOrigin != origin || pending.Organization != reference || pending.RemainingAt(now) < minimumReusablePendingWindow {
		pending, err = createPendingDeviceAuthorization(cmd.Context(), mgr, backendURL, origin, now, organization)
		if err != nil {
			ui.PrintError("Could not start authorization: %v", err)
			ui.PrintInfo("For an unattended machine, set REVYL_API_KEY in the environment")
			return err
		}
	}
	recordLoginOutcome(cmd, authLoginStatusPending, nil)

	if jsonOutput {
		return printAuthLoginOutput(pendingLoginOutput(pending, now))
	}
	ui.PrintInfo("A person needs to approve this sign-in. Open this URL, sign in or sign up, and confirm the code:")
	ui.Println()
	ui.PrintInfo("  %s", pending.ApprovalURL)
	ui.PrintInfo("  Code: %s", pending.UserCode)
	ui.PrintInfo("  Expires in: %s", formatDuration(pending.RemainingAt(now)))
	printOrganizationToApprove(organization)
	ui.Println()
	ui.PrintInfo("Then run: %s", authResumeCommand)
	if !isSignedIn() {
		ui.PrintDim("Any other revyl command also finishes the sign-in once it is approved.")
	}
	return nil
}

func createPendingDeviceAuthorization(
	ctx context.Context,
	mgr *auth.Manager,
	backendURL, origin string,
	now time.Time,
	organization *organizationLogin,
) (*auth.PendingDeviceAuthorization, error) {
	clientInstanceID, err := mgr.GetOrCreateClientInstanceID()
	if err != nil {
		return nil, fmt.Errorf("failed to prepare local CLI identity: %w", err)
	}
	authorization, err := auth.NewDeviceAuth(deviceAuthConfig(backendURL, clientInstanceID, true)).CreateAuthorization(ctx)
	if err != nil {
		return nil, err
	}
	pending := &auth.PendingDeviceAuthorization{
		DeviceCode:    authorization.DeviceCode,
		UserCode:      authorization.UserCode,
		ApprovalURL:   deviceApprovalURL(authorization, organization),
		BackendOrigin: origin,
		Interval:      authorization.Interval,
		CreatedAt:     now,
		ExpiresAt:     auth.PollDeadline(authorization, now),
	}
	if organization != nil {
		pending.Organization = organization.reference
	}
	if err := mgr.SavePendingDeviceAuthorization(pending); err != nil {
		return nil, err
	}
	return pending, nil
}

// resumeDeviceApproval finishes a sign-in started with --no-wait: it waits for
// the decision when wait is true, and otherwise checks once.
func resumeDeviceApproval(cmd *cobra.Command, mgr *auth.Manager, devMode, wait bool, organization *organizationLogin) error {
	mode := loginModeResume
	if !wait {
		mode = loginModeResumeCheck
	}
	recordLoginMode(cmd, mode)
	jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json")
	now := time.Now()

	pending, err := mgr.LoadPendingDeviceAuthorization(now)
	if err != nil {
		return err
	}
	origin, err := currentBackendOrigin(devMode)
	if err != nil {
		return fmt.Errorf("could not resolve the Revyl backend: %w", err)
	}
	if pending == nil || pending.BackendOrigin != origin {
		recordLoginOutcome(cmd, "no_pending", nil)
		return errors.New("no sign-in is waiting for approval on this machine (it may have expired); run 'revyl auth login --no-wait' to start one")
	}

	deviceAuth := auth.NewDeviceAuth(auth.DeviceAuthConfig{BackendURL: config.GetBackendURL(devMode)})
	var result *auth.BrowserAuthResult
	if wait {
		ui.PrintInfo("Waiting for approval at %s (code %s, press Ctrl+C to stop waiting)...", pending.ApprovalURL, pending.UserCode)
		result, err = deviceAuth.WaitForApproval(cmd.Context(), &auth.DeviceAuthorization{
			DeviceCode: pending.DeviceCode,
			Interval:   pending.Interval,
			ExpiresIn:  int(pending.RemainingAt(now).Seconds()),
		})
	} else {
		result, err = deviceAuth.CheckApproval(cmd.Context(), pending.DeviceCode)
	}
	if err != nil {
		return finishFailedResume(cmd, mgr, err)
	}
	if result == nil {
		recordLoginOutcome(cmd, authLoginStatusPending, nil)
		if jsonOutput {
			return printAuthLoginOutput(pendingLoginOutput(pending, now))
		}
		ui.PrintWarning("Still waiting for a person to approve this sign-in")
		ui.PrintInfo("  %s", pending.ApprovalURL)
		ui.PrintInfo("  Code: %s", pending.UserCode)
		return nil
	}

	userInfo, err := mgr.StoreInteractiveLogin(devMode, result)
	if err != nil {
		return err
	}
	if err := mgr.ClearPendingDeviceAuthorization(); err != nil {
		ui.PrintWarning("%v", err)
	}
	chosen, err := organization.finish(cmd, mgr)
	if err != nil {
		return err
	}
	recordLoginOutcome(cmd, "approved", map[string]interface{}{
		"approval_wait_seconds": int(time.Since(pending.CreatedAt).Seconds()),
	})
	if jsonOutput {
		output := authLoginOutput{Status: authLoginStatusAuthenticated, Email: userInfo.Email, OrgID: userInfo.OrgID}
		if chosen != nil {
			output.OrgID = chosen.ID
		}
		return printAuthLoginOutput(output)
	}
	if userInfo.Email != "" {
		ui.PrintSuccess("Successfully authenticated as %s", userInfo.Email)
	} else {
		ui.PrintSuccess("Successfully authenticated!")
	}
	if chosen != nil || userInfo.OrganizationPinned != nil && *userInfo.OrganizationPinned {
		printLoginOrganization(mgr, userInfo, chosen)
	}
	printEnvironmentKeyOverridden()
	ui.PrintInfo("Credentials saved to %s", mgr.CredentialsDisplayPath())
	printAuthNextSteps(cmd)
	return nil
}

func finishFailedResume(cmd *cobra.Command, mgr *auth.Manager, err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		recordLoginOutcome(cmd, "cancelled", nil)
		ui.PrintWarning("Stopped waiting; the sign-in is still open. Run '%s' again to finish it", authResumeCommand)
		return nil
	case errors.Is(err, auth.ErrDeviceAuthorizationDenied):
		recordLoginOutcome(cmd, "denied", nil)
		_ = mgr.ClearPendingDeviceAuthorization()
		return errors.New("the sign-in was denied in the browser; run 'revyl auth login --no-wait' to start a new one")
	case errors.Is(err, auth.ErrDeviceAuthorizationExpired):
		recordLoginOutcome(cmd, "expired", nil)
		_ = mgr.ClearPendingDeviceAuthorization()
		return errors.New("the sign-in expired before it was approved; run 'revyl auth login --no-wait' to start a new one")
	default:
		recordLoginOutcome(cmd, "error", nil)
		return fmt.Errorf("could not check the sign-in: %w", err)
	}
}

// finishPendingDeviceApproval lets any command complete a --no-wait sign-in
// that a person has approved since, so an agent need not know to resume. It
// does nothing when credentials already exist or nothing is pending, never
// waits, and never fails the command it runs before.
func finishPendingDeviceApproval(cmd *cobra.Command) {
	switch cmd.CommandPath() {
	case "revyl auth login", "revyl auth logout":
		return
	}
	mgr := auth.NewManager()
	now := time.Now()
	pending, err := mgr.LoadPendingDeviceAuthorization(now)
	if err != nil || pending == nil {
		return
	}
	if creds, err := mgr.GetCredentials(); err == nil && creds != nil && creds.HasValidAuth() {
		return
	}
	devMode, _ := cmd.Flags().GetBool("dev")
	if origin, err := currentBackendOrigin(devMode); err != nil || origin != pending.BackendOrigin {
		return
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), pendingApprovalCheckTimeout)
	defer cancel()
	result, err := auth.NewDeviceAuth(auth.DeviceAuthConfig{BackendURL: config.GetBackendURL(devMode)}).CheckApproval(ctx, pending.DeviceCode)
	switch {
	case errors.Is(err, auth.ErrDeviceAuthorizationDenied), errors.Is(err, auth.ErrDeviceAuthorizationExpired):
		_ = mgr.ClearPendingDeviceAuthorization()
		ui.PrintWarning("The pending sign-in was denied or expired; run 'revyl auth login --no-wait' to start a new one")
		return
	case err != nil:
		return
	case result == nil:
		ui.PrintWarning("Sign-in is still waiting for approval: %s (code %s)", pending.ApprovalURL, pending.UserCode)
		return
	}

	var organization *organizationLogin
	if pending.Organization != "" {
		if organization, err = newOrganizationLogin(mgr, pending.Organization); err != nil {
			return
		}
	}
	userInfo, err := mgr.StoreInteractiveLogin(devMode, result)
	if err != nil {
		return
	}
	_ = mgr.ClearPendingDeviceAuthorization()
	chosen, err := organization.finish(cmd, mgr)
	var notApproved *auth.OrganizationNotApprovedError
	if errors.As(err, &notApproved) && !notApproved.IsPreviousKept {
		ui.PrintWarning("Signed in as %s, but not to %q, the organization the sign-in asked for", userInfo.Email, notApproved.Requested)
		return
	}
	ui.PrintSuccess("Signed in as %s after browser approval", userInfo.Email)
	if err != nil {
		ui.PrintWarning("%v", err)
		return
	}
	printLoginOrganization(mgr, userInfo, chosen)
}
