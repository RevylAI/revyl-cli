// Package main provides auth commands for the Revyl CLI.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/agentstart"
	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/billingstatus"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/ui"
)

// AuthExpiredError indicates the browser session has expired and the user
// needs to re-authenticate. Wraps the underlying API error for inspection.
type AuthExpiredError struct {
	// Inner is the original API error that triggered the expired-session detection.
	Inner error
}

// Error returns a user-friendly message instructing re-authentication.
func (e *AuthExpiredError) Error() string {
	return "Session expired. Run 'revyl auth login' to re-authenticate."
}

// Unwrap returns the wrapped error for errors.Is / errors.As chains.
func (e *AuthExpiredError) Unwrap() error {
	return e.Inner
}

// wrapAuthError inspects an error returned by an API call. If it is a 401
// and the stored credentials came from browser auth, it returns a friendly
// AuthExpiredError instead of the raw "Invalid API key" message.
//
// Parameters:
//   - err: The error from an API call (may be nil)
//
// Returns:
//   - error: An AuthExpiredError if the session is expired, otherwise the original error
func wrapAuthError(err error) error {
	if err == nil {
		return nil
	}

	var apiErr *api.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == 401 {
		mgr := auth.NewManager()
		creds, _ := mgr.GetCredentials()
		if creds != nil && auth.IsInteractiveLoginAuthMethod(creds.AuthMethod) {
			return &AuthExpiredError{Inner: err}
		}
	}
	return err
}

// authCmd is the parent command for authentication operations.
var authCmd = &cobra.Command{
	Use:   "auth",
	Short: "Manage authentication",
	Long: `Manage authentication with Revyl.

COMMANDS:
  login              - Authenticate with Revyl (browser approval by default)
  logout             - Remove stored credentials
  status             - Show current authentication status
  token              - Print the active API key for other tools
  persist-cloud-env  - Bridge a hosted Cloud agent's injected REVYL_API_KEY

AUTHENTICATION METHODS:
  Device approval (default): Prints a URL you approve in a browser anywhere,
    so it works the same locally, in a cloud agent, over SSH, or in a container
  API Key (--api-key): Manual API key entry for CI/CD or unattended machines
  Loopback browser (--browser): The previous local-port flow, kept for one release
  Cloud bridge (persist-cloud-env): Reuses a hosted agent's Runtime Secret when
    nobody is present to approve

CREDENTIALS:
  Credentials are stored in ~/.revyl/credentials.json, or in the directory
  named by REVYL_AUTH_DIRECTORY when it is set`,
}

// authLoginCmd handles user authentication.
var authLoginCmd = &cobra.Command{
	Use:   "login",
	Short: "Authenticate with Revyl",
	Long: `Authenticate with Revyl.

By default, prints an approval URL and waits for you to approve the request in a
browser. The browser can be anywhere — this machine, or your laptop while the
CLI runs in a cloud agent, over SSH, or in a container.

DEVICE APPROVAL (default):
  1. The CLI registers a request and prints a URL plus a short code
  2. Open the URL wherever you have a browser and sign in
  3. Confirm the code matches and approve
  4. The CLI receives the credential and saves it

WITHOUT WAITING (--no-wait), for coding agents:
  1. The CLI registers the request, prints the URL and code, and exits
  2. Hand the URL and code to the person, who signs in or signs up and approves
     within 30 minutes
  3. Run 'revyl auth login --resume' to finish; any other revyl command also
     finishes the sign-in once it is approved
  Running --no-wait again while a request is open prints the same request.
  'revyl auth login --resume --no-wait' checks once and exits without waiting.

API KEY AUTHENTICATION (--api-key):
  1. Get your API key from https://app.revyl.ai/settings/api-keys
  2. Enter the API key when prompted, or pipe it on stdin so it stays out of
     the command line and the environment
  3. Credentials are saved to ~/.revyl/credentials.json (or REVYL_AUTH_DIRECTORY)

SEVERAL ORGANIZATIONS (--org):
  'revyl auth login --org <name-or-id>' signs in to one more organization while
  you stay signed in to the others. 'revyl org list' shows them, and
  'revyl org switch' chooses between them.

LOOPBACK BROWSER (--browser):
  The previous flow, which opens a browser on this machine and listens on a
  local port. Kept as an escape hatch for one release.

EXAMPLES:
  revyl auth login            # Device approval (works everywhere)
  revyl auth login --no-wait --json  # Print the approval link and exit
  revyl auth login --resume   # Finish a --no-wait sign-in once approved
  revyl auth login --api-key  # Manual API key entry
  revyl auth login --browser  # Legacy loopback browser login
  revyl auth status           # Check authentication status`,
	Example: `  revyl auth login
  revyl auth login --no-wait --json
  revyl auth login --resume
  revyl auth login --org Acme
  revyl auth login --api-key=revyl_sk_xxx
  revyl auth login --api-key
  printf '%s\n' "$KEY" | revyl auth login --api-key
  revyl auth login --browser
  REVYL_API_KEY=revyl_sk_xxx revyl auth status`,
	RunE: func(cmd *cobra.Command, args []string) error {
		recordSetupRef(cmd)
		ui.PrintBanner(version)

		apiKeyValue, _ := cmd.Flags().GetString("api-key")
		useAPIKey := cmd.Flags().Changed("api-key")
		useLoopbackBrowser, _ := cmd.Flags().GetBool("browser")
		devMode, _ := cmd.Flags().GetBool("dev")
		noWait, _ := cmd.Flags().GetBool("no-wait")
		resume, _ := cmd.Flags().GetBool("resume")
		jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json")
		if (noWait || resume) && (useAPIKey || useLoopbackBrowser) {
			return errors.New("--no-wait and --resume use device approval; they cannot be combined with --api-key or --browser")
		}

		mgr := auth.NewManager()
		organizationReference := ""
		if resume {
			if pending, err := mgr.LoadPendingDeviceAuthorization(time.Now()); err == nil && pending != nil {
				organizationReference = pending.Organization
				if err := checkResumedOrganization(cmd, pending.Organization); err != nil {
					return err
				}
			}
		} else {
			reference, err := loginOrganizationReference(cmd)
			if err != nil {
				return err
			}
			organizationReference = reference
		}
		var organization *organizationLogin
		if organizationReference != "" {
			if !resume && !useAPIKey {
				loggedIn, err := findLoggedInOrganization(cmd, mgr, organizationReference)
				if err != nil {
					return err
				}
				if _, isGiven := organizationFlag(cmd); loggedIn != nil && !isGiven {
					if jsonOutput {
						return printAuthLoginOutput(authLoginOutput{Status: authLoginStatusAuthenticated, OrgID: loggedIn.ID})
					}
					ui.PrintSuccess("Already signed in to %s, which REVYL_ORG_ID chooses in this shell", loggedIn)
					return nil
				}
				if loggedIn != nil {
					if err := mgr.SwitchOrganization(*loggedIn); err != nil {
						return err
					}
					if jsonOutput {
						return printAuthLoginOutput(authLoginOutput{Status: authLoginStatusAuthenticated, OrgID: loggedIn.ID})
					}
					ui.PrintSuccess("Already signed in to %s; now working in it", loggedIn)
					return nil
				}
			}
			prepared, err := newOrganizationLogin(mgr, organizationReference)
			if err != nil {
				return err
			}
			organization = prepared
		}

		creds, err := mgr.GetCredentials()
		if organization == nil && err == nil && creds != nil && creds.HasValidAuth() {
			if creds.AuthMethod != "env" && len(mgr.StoredOrganizations()) > 1 {
				if err := checkActiveLoginOfSeveral(cmd, mgr); err != nil {
					return err
				}
			}
			if jsonOutput && creds.AuthMethod != "env" {
				return printAuthLoginOutput(authLoginOutput{Status: authLoginStatusAuthenticated, Email: creds.Email, OrgID: creds.OrgID})
			}
			if creds.AuthMethod == "env" {
				ui.PrintWarning("REVYL_API_KEY env var is set")
				ui.PrintDim("Browser login will override it for local interactive commands")
				ui.Println()
			} else {
				displayName := creds.GetDisplayName()
				ui.PrintWarning("Already authenticated as %s", displayName)
				if len(mgr.StoredOrganizations()) > 1 {
					ui.PrintInfo("To work in another of your organizations, run 'revyl org switch <name>'")
				} else {
					ui.PrintInfo("Run 'revyl auth logout' first to re-authenticate")
				}
				if creds.OrganizationPinned {
					ui.PrintInfo("To add another organization, run 'revyl auth login --org <name>'")
				}
				return nil
			}
		}

		if useAPIKey {
			return loginWithAPIKey(cmd, mgr, devMode, apiKeyValue, organization)
		}
		if useLoopbackBrowser {
			return loginWithBrowser(cmd, mgr, devMode, organization)
		}
		if resume {
			return resumeDeviceApproval(cmd, mgr, devMode, !noWait, organization)
		}
		if noWait {
			return startDeviceApprovalWithoutWaiting(cmd, mgr, devMode, organization)
		}
		recordLoginMode(cmd, loginModeWait)
		return loginWithDeviceApproval(cmd, mgr, devMode, organization)
	},
}

// setupRefPattern matches the random setup reference that Revyl's hosted
// setup instructions pass as REVYL_SETUP_REF to `auth status` and `auth login`,
// joining a copied setup prompt to the CLI it reached, in analytics only.
var setupRefPattern = regexp.MustCompile(`^[0-9a-f]{24}$`)

// recordSetupRef attaches a well-formed REVYL_SETUP_REF to the command's
// terminal analytics event. Any other value is ignored and never recorded, and
// the reference is never written to local state.
func recordSetupRef(cmd *cobra.Command) {
	setupRef := os.Getenv("REVYL_SETUP_REF")
	if !setupRefPattern.MatchString(setupRef) {
		return
	}
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
		Properties: map[string]interface{}{"setup_ref": setupRef},
	})
}

// authPersistCloudEnvironmentOutput reports which Cloud bootstrap state was stored.
type authPersistCloudEnvironmentOutput struct {
	CloudContextPersisted bool   `json:"cloud_context_persisted"`
	CredentialPersisted   bool   `json:"credential_persisted"`
	Source                string `json:"source,omitempty"`
}

// authPersistCloudEnvCmd imports Cloud context and the injected API key into the shared credential store.
var authPersistCloudEnvCmd = &cobra.Command{
	Use:   "persist-cloud-env",
	Short: "Bridge a hosted agent's injected REVYL_API_KEY into the credential store",
	Long: `Bridge a hosted Cloud agent's injected API key into the credential store.

Hosted agents inject REVYL_API_KEY into the shell environment, but processes
the agent host starts separately, such as revyl mcp serve, may not see it. This
command copies the key from this shell into ~/.revyl. A revyl command picks it
up on its next request; revyl mcp serve reads it when it starts, so restart the
MCP server or the agent after running this.

This command reads an existing secret; it cannot create one. If no key is
present, add REVYL_API_KEY as a Runtime Secret and start a fresh agent, or run
'revyl auth login' on a machine with a browser.`,
	Example: `  revyl auth persist-cloud-env
  revyl auth persist-cloud-env --json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		result, err := persistCloudAuthenticationContext(auth.NewManager())
		if err != nil {
			return err
		}

		jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json")
		if jsonOutput {
			data, err := json.Marshal(result)
			if err != nil {
				return fmt.Errorf("failed to encode Cloud credential result: %w", err)
			}
			fmt.Println(string(data))
			return nil
		}

		ui.PrintSuccess("Bridged the injected API key into the credential store")
		ui.PrintDim("revyl commands pick this up on their next request; restart revyl mcp serve to use it there")
		return nil
	},
}

// persistCloudAuthenticationContext saves the injected key without process arguments.
//
// The command is deliberately environment-agnostic: the only precondition it
// can verify is the one that matters, that REVYL_API_KEY is readable here.
// Refusing to run based on a guess about the host would block the plugin's own
// session hook, which is the caller that makes an agent work unattended.
// Persisting a context without a key would report success for a state that
// still cannot authenticate, so an absent key is a hard failure that names the
// next action.
//
// Parameters:
//   - manager: Credential manager that owns the protected local credential store.
//
// Returns:
//   - authPersistCloudEnvironmentOutput: Secret-free persistence result.
//   - error: A missing-key or persistence error; error text never contains the API key.
func persistCloudAuthenticationContext(manager *auth.Manager) (authPersistCloudEnvironmentOutput, error) {
	apiKey, apiKeyConfigured := auth.EnvironmentAPIKey()
	if auth.IsUnresolvedAPIKeyEnvironmentValue(apiKey) {
		apiKey = ""
		apiKeyConfigured = false
	}
	if !apiKeyConfigured || strings.TrimSpace(apiKey) == "" {
		return authPersistCloudEnvironmentOutput{}, errors.New(
			"REVYL_API_KEY is not present in this shell, so there is no secret to bridge; add REVYL_API_KEY as a Runtime Secret and start a fresh agent, or run 'revyl auth login' on a machine with a browser",
		)
	}
	if err := manager.SaveCloudRuntimeContext(apiKey, true); err != nil {
		return authPersistCloudEnvironmentOutput{}, fmt.Errorf("failed to persist Cloud authentication context: %w", err)
	}
	return authPersistCloudEnvironmentOutput{
		CloudContextPersisted: true,
		CredentialPersisted:   true,
		Source:                "REVYL_API_KEY",
	}, nil
}

// loginWithBrowser performs browser-based OAuth authentication.
//
// Parameters:
//   - cmd: The cobra command (for context)
//   - mgr: The auth manager for storing credentials
//   - devMode: Whether to use local development URLs
//
// Returns:
//   - error: Any error that occurred during authentication
func loginWithBrowser(cmd *cobra.Command, mgr *auth.Manager, devMode bool, organization *organizationLogin) error {
	ui.PrintInfo("Opening browser to authenticate...")
	ui.Println()

	// Get the app URL based on dev mode
	appURL := config.GetAppURL(devMode)
	if devMode {
		ui.PrintInfo("Using local development server: %s", appURL)
	}

	clientInstanceID, err := mgr.GetOrCreateClientInstanceID()
	if err != nil {
		ui.PrintError("Failed to prepare local CLI identity: %v", err)
		return err
	}

	// Create browser auth handler
	browserAuth := auth.NewBrowserAuth(auth.BrowserAuthConfig{
		AppURL:           appURL,
		Timeout:          5 * time.Minute,
		ClientInstanceID: clientInstanceID,
		DeviceLabel:      auth.CurrentDeviceLabel(),
		OrganizationID:   organization.organizationID(),
		Attribution:      auth.SignupAttribution{Command: auth.SignupCommandAuthLogin, Version: version},
	})

	// Create context that can be cancelled
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Show waiting message
	printOrganizationToApprove(organization)
	ui.PrintInfo("Waiting for authentication (press Ctrl+C to cancel)...")

	// Perform browser authentication
	result, err := browserAuth.Authenticate(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			ui.PrintWarning("Authentication cancelled")
			return nil
		}
		ui.PrintError("Authentication failed: %v", err)
		ui.Println()
		ui.PrintInfo("If browser didn't open, try: revyl auth login --api-key")
		return err
	}

	return completeInteractiveLogin(cmd, mgr, devMode, result, organization)
}

// loginWithDeviceApproval authenticates through a server-brokered approval.
//
// Needs no local listening port and no browser on this machine, so it is the
// one path that behaves the same on a laptop, in a cloud agent, over SSH, and
// in a container. The approval URL is opened here when a browser exists and
// always printed, because printing it is what makes the headless case work.
//
// Parameters:
//   - cmd: The cobra command, used for context and next-step output.
//   - mgr: The auth manager for storing credentials.
//   - devMode: Whether to use local development URLs.
//
// Returns:
//   - error: Any error during authorization, denial, or expiry. Cancellation is
//     reported as a warning rather than an error.
func loginWithDeviceApproval(cmd *cobra.Command, mgr *auth.Manager, devMode bool, organization *organizationLogin) error {
	backendURL := config.GetBackendURL(devMode)
	if devMode {
		ui.PrintInfo("Using local development server: %s", backendURL)
	}

	clientInstanceID, err := mgr.GetOrCreateClientInstanceID()
	if err != nil {
		recordLoginOutcome(cmd, "error", nil)
		ui.PrintError("Failed to prepare local CLI identity: %v", err)
		return err
	}

	deviceAuth := auth.NewDeviceAuth(deviceAuthConfig(backendURL, clientInstanceID, false))

	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	authorization, err := deviceAuth.CreateAuthorization(ctx)
	if err != nil {
		recordLoginOutcome(cmd, "error", nil)
		ui.PrintError("Could not start authorization: %v", err)
		ui.Println()
		ui.PrintInfo("For an unattended machine, set REVYL_API_KEY in the environment")
		return err
	}

	approvalURL := deviceApprovalURL(authorization, organization)
	ui.PrintInfo("Open this URL to approve, then confirm the code below:")
	ui.Println()
	ui.PrintInfo("  %s", approvalURL)
	ui.PrintInfo("  Code: %s", authorization.UserCode)
	printOrganizationToApprove(organization)
	ui.Println()
	// Opening the browser is a convenience on a desktop and impossible
	// elsewhere, so a failure here is not a failure of the login.
	_ = ui.OpenBrowser(approvalURL)
	analytics.FlushCommandEventsInBackground(cmd.Context())

	ui.PrintInfo("Waiting for approval (press Ctrl+C to cancel)...")

	waitStartedAt := time.Now()
	result, err := deviceAuth.WaitForApproval(ctx, authorization)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			recordLoginOutcome(cmd, "cancelled", nil)
			ui.PrintWarning("Authentication cancelled")
			return nil
		case errors.Is(err, auth.ErrDeviceAuthorizationDenied):
			recordLoginOutcome(cmd, "denied", nil)
			ui.PrintError("The request was denied")
			return err
		case errors.Is(err, auth.ErrDeviceAuthorizationExpired):
			recordLoginOutcome(cmd, "expired", nil)
			ui.PrintError("The request expired before it was approved")
			ui.PrintInfo("Run 'revyl auth login' again to start a new one")
			return err
		default:
			recordLoginOutcome(cmd, "error", nil)
			ui.PrintError("Authentication failed: %v", err)
			return err
		}
	}
	approvalWaitSeconds := int(time.Since(waitStartedAt).Seconds())

	if err := completeInteractiveLogin(cmd, mgr, devMode, result, organization); err != nil {
		recordLoginOutcome(cmd, "error", nil)
		return err
	}
	recordLoginOutcome(cmd, "approved", map[string]interface{}{
		"approval_wait_seconds": approvalWaitSeconds,
	})
	return nil
}

// completeInteractiveLogin validates, stores, and reports a fresh credential.
//
// Shared by both interactive paths so a device approval and a loopback login
// produce identical stored credentials and identical next steps.
//
// Parameters:
//   - cmd: The cobra command, used for next-step output.
//   - mgr: The auth manager for storing credentials.
//   - devMode: Whether to use local development URLs.
//   - result: The credential the flow obtained.
//
// Returns:
//   - error: A validation or persistence failure.
func completeInteractiveLogin(
	cmd *cobra.Command,
	mgr *auth.Manager,
	devMode bool,
	result *auth.BrowserAuthResult,
	organization *organizationLogin,
) error {
	// Validate the token by making a test request
	ui.PrintInfo("Validating credentials...")

	userInfo, err := mgr.StoreInteractiveLogin(devMode, result)
	if err != nil {
		return err
	}
	chosen, err := organization.finish(cmd, mgr)
	if err != nil {
		return err
	}

	ui.Println()
	if userInfo.Email != "" {
		ui.PrintSuccess("Successfully authenticated as %s", userInfo.Email)
	} else {
		ui.PrintSuccess("Successfully authenticated!")
	}
	printLoginOrganization(mgr, userInfo, chosen)
	printEnvironmentKeyOverridden()
	ui.PrintInfo("Credentials saved to %s", mgr.CredentialsDisplayPath())

	printAuthNextSteps(cmd)

	return nil
}

func printEnvironmentKeyOverridden() {
	if auth.EnvironmentAPIKeyValue() != "" {
		ui.PrintDim("  Browser login is now active (overriding REVYL_API_KEY for local commands)")
	}
}

// loginWithAPIKey performs API key-based authentication.
//
// Parameters:
//   - cmd: The cobra command (for context)
//   - mgr: The auth manager for storing credentials
//   - devMode: Whether to use local development URLs
//   - providedKey: API key value from --api-key=<value>; empty or "prompt" triggers interactive prompt
//
// Returns:
//   - error: Any error that occurred during authentication
func loginWithAPIKey(cmd *cobra.Command, mgr *auth.Manager, devMode bool, providedKey string, organization *organizationLogin) error {
	ui.PrintInfo("Authenticate with API Key")
	ui.Println()

	if devMode {
		ui.PrintInfo("Using local development server")
	}

	apiKey := providedKey
	if apiKey == "" || apiKey == "prompt" {
		var err error
		apiKey, err = ui.Prompt("Enter your API key:")
		if err != nil {
			return err
		}
	}

	if apiKey == "" {
		ui.PrintError("API key cannot be empty")
		return fmt.Errorf("API key cannot be empty")
	}

	// Validate the API key
	ui.PrintInfo("Validating API key...")

	client := api.NewClientWithDevMode(apiKey, devMode)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	userInfo, err := client.ValidateAPIKey(ctx)
	if err != nil {
		var apiErr *api.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == 401 {
			ui.PrintError("Invalid API key")
			ui.PrintInfo("Get your API key from https://app.revyl.ai/settings/api-keys")
			return fmt.Errorf("invalid API key")
		}
		ui.PrintError("Failed to validate API key: %v", err)
		return err
	}

	// Save credentials
	if err := mgr.SaveAPIKeyCredentials(apiKey, userInfo); err != nil {
		ui.PrintError("Failed to save credentials: %v", err)
		return err
	}
	mgr.RecordLoginOrigin(devMode)
	chosen, err := organization.finish(cmd, mgr)
	if err != nil {
		return err
	}

	ui.Println()
	if userInfo.Email != "" {
		ui.PrintSuccess("Successfully authenticated as %s", userInfo.Email)
	} else {
		ui.PrintSuccess("Successfully authenticated!")
	}
	printLoginOrganization(mgr, userInfo, chosen)
	ui.PrintInfo("Credentials saved to %s", mgr.CredentialsDisplayPath())

	printAuthNextSteps(cmd)

	return nil
}

// authLogoutCmd removes stored credentials.
var authLogoutCmd = &cobra.Command{
	Use:   "logout",
	Short: "Remove stored credentials",
	Long: `Remove stored credentials from ~/.revyl/credentials.json (or REVYL_AUTH_DIRECTORY).

Removes every saved login, for all your organizations. To remove only one and
keep the others, name its organization with --org.`,
	Example: `  revyl auth logout
  revyl auth logout --org Acme`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if reference, isGiven := organizationFlag(cmd); isGiven {
			if reference == "" {
				return errors.New("--org needs an organization's name or ID; 'revyl org list' shows yours")
			}
			return auth.NewManager().LogOutOrganization(reference)
		}
		return auth.NewManager().LogOut()
	},
}

// authStatusCmd shows current authentication status.
var authStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show authentication status",
	Long:  `Show current authentication status and user information.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		recordSetupRef(cmd)
		jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json")

		mgr := auth.NewManager()

		resolution, err := mgr.ResolveCredentials()
		creds := resolution.Credentials
		if err != nil || creds == nil || !creds.HasValidAuth() {
			devMode, _ := cmd.Flags().GetBool("dev")
			guidance := notSignedInGuidance(cmd.Context(), devMode, true)
			if jsonOutput {
				return writeIndentedJSON(cmd.OutOrStdout(), guidance)
			}
			fmt.Fprintln(cmd.ErrOrStderr(), guidance.Text())
			return nil
		}

		if !jsonOutput && resolution.Source == auth.CredentialSourceStoredLogin && resolution.APIKeyEnvironment == auth.APIKeyEnvironmentPresent {
			defer ui.PrintInfo("REVYL_API_KEY is set but not used, because you signed in after setting it. To use it: revyl auth logout")
		}

		email := creds.Email
		orgID := creds.OrgID
		orgName := ""
		userID := creds.UserID
		credentialKind := ""
		var apiKeyName *string
		var apiKeyExpiresAtValue *string
		var organizationPinned *bool

		devMode, _ := cmd.Flags().GetBool("dev")
		token, _ := mgr.GetActiveToken()
		ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
		defer cancel()
		api.SetKeyExpiryWarner(nil)
		info, validateErr := api.NewClientWithDevMode(token, devMode).ValidateAPIKey(ctx)
		credentialStatus, credentialFailure := classifyCredentialValidation(validateErr)
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "auth_status", DomainStatus: string(credentialStatus)})
		credentialSource := describeCredentialSource(creds.AuthMethod)
		switch credentialStatus {
		case credentialStatusRejected:
			printRejectedAuthStatus(creds.AuthMethod, credentialSource, credentialFailure, devMode, jsonOutput)
			return nil
		case credentialStatusUnverified:
			if !jsonOutput {
				ui.PrintWarning("Could not verify %s with %s: %s", credentialSource, config.GetBackendURL(devMode), credentialFailure)
				var apiErr *api.APIError
				switch {
				case !errors.As(validateErr, &apiErr):
					ui.PrintInfo("Check network access to the backend, then run 'revyl auth status' again")
				case apiErr.Hint != "":
					ui.PrintInfo("%s", apiErr.Hint)
				}
				return nil
			}
		case credentialStatusValid:
			if info.OrgID != "" || info.OrganizationPinned != nil {
				orgID = info.OrgID
			}
			if info.OrgName != "" {
				orgName = info.OrgName
			}
			if email == "" {
				email = info.Email
			}
			if userID == "" {
				userID = info.UserID
			}
			credentialKind = info.CredentialKind
			apiKeyName = info.APIKeyName
			apiKeyExpiresAtValue = info.APIKeyExpiresAt
			organizationPinned = info.OrganizationPinned
		}

		if jsonOutput {
			result := map[string]interface{}{
				"authenticated":     true,
				"credential_status": credentialStatus,
			}
			if credentialFailure != "" {
				result["error"] = credentialFailure
			}
			if config.HasURLOverride() {
				result["backend_url"] = config.GetBackendURL(devMode)
				result["app_url"] = config.GetAppURL(devMode)
			}
			if email != "" {
				result["email"] = email
			}
			if userID != "" {
				result["user_id"] = userID
			}
			if orgID != "" {
				result["org_id"] = orgID
			}
			if orgName != "" {
				result["org_name"] = orgName
			}
			if creds.AuthMethod != "" {
				result["auth_method"] = creds.AuthMethod
			}
			if credentialKind != "" {
				result["credential_kind"] = credentialKind
			}
			if apiKeyName != nil {
				result["api_key_name"] = *apiKeyName
			}
			if apiKeyExpiresAtValue != nil {
				result["api_key_expires_at"] = *apiKeyExpiresAtValue
			}
			if organizationPinned != nil {
				result["organization_pinned"] = *organizationPinned
			}
			if apiKeyExpiresAt, ok := parseAPIKeyExpiresAt(apiKeyExpiresAtValue); ok {
				remaining := time.Until(apiKeyExpiresAt)
				result["expires_in_seconds"] = int(remaining.Seconds())
				result["expired"] = remaining <= 0
			} else if auth.IsPersistentAPIKeyAuthMethod(creds.AuthMethod) {
				result["expires_in_seconds"] = nil
				result["expired"] = false
			} else if creds.ExpiresAt != nil {
				remaining := time.Until(*creds.ExpiresAt)
				result["expires_in_seconds"] = int(remaining.Seconds())
				result["expired"] = remaining <= 0
			}
			data, _ := json.MarshalIndent(result, "", "  ")
			fmt.Println(string(data))
			return nil
		}

		ui.PrintSuccess("Authenticated")
		if credentialStatus == credentialStatusRestricted {
			ui.PrintWarning("Revyl accepted %s, but it cannot read account details (%s)", credentialSource, credentialFailure)
		}

		// Show custom environment URLs if overrides are active
		if config.HasURLOverride() {
			ui.PrintInfo("Backend: %s", config.GetBackendURL(devMode))
			ui.PrintInfo("App: %s", config.GetAppURL(devMode))
		}

		if email != "" {
			ui.PrintInfo("Email: %s", email)
		}
		if userID != "" {
			ui.PrintInfo("User ID: %s", userID)
		}
		pinnedSuffix := ""
		if organizationPinned != nil && *organizationPinned {
			pinnedSuffix = ", pinned to this key"
		}
		if orgName != "" {
			ui.PrintInfo("Organization: %s (%s%s)", orgName, orgID, pinnedSuffix)
		} else if orgID != "" {
			ui.PrintInfo("Organization: %s%s", orgID, pinnedSuffix)
		} else if credentialStatus == credentialStatusValid {
			ui.PrintInfo("Organization: none chosen. See yours with: revyl org list")
		}
		if credentialKind != "" {
			ui.PrintInfo("Credential: %s", credentialKindLabel(credentialKind))
		}
		if apiKeyName != nil && *apiKeyName != "" {
			ui.PrintInfo("Key name: %s", *apiKeyName)
		}

		// Show auth method
		if creds.AuthMethod != "" {
			displayMethod := creds.AuthMethod
			if creds.AuthMethod == auth.AuthMethodBrowserAPIKey {
				displayMethod = "browser (persistent key)"
			}
			ui.PrintInfo("Auth Method: %s", displayMethod)
		}

		// Show token expiration for browser auth
		if apiKeyExpiresAt, ok := parseAPIKeyExpiresAt(apiKeyExpiresAtValue); ok {
			expiry := fmt.Sprintf("Key expires: %s (%s)", apiKeyExpiresAt.UTC().Format("2006-01-02"), describeTimeUntilKeyExpiry(apiKeyExpiresAt))
			if time.Until(apiKeyExpiresAt) <= apiKeyExpiryWarningWindow {
				ui.PrintWarning("%s", expiry)
			} else {
				ui.PrintInfo("%s", expiry)
			}
		} else if auth.IsPersistentAPIKeyAuthMethod(creds.AuthMethod) {
			ui.PrintInfo("Token expires: never")
		} else if creds.ExpiresAt != nil {
			remaining := time.Until(*creds.ExpiresAt)
			if remaining > 0 {
				ui.PrintInfo("Token expires in: %s", formatDuration(remaining))
			} else {
				ui.PrintWarning("Token expired - run 'revyl auth login' to re-authenticate")
			}
		}

		// Show masked token/key
		if len(token) > 12 {
			maskedToken := maskCredentialForDisplay(token)
			if auth.IsPersistentAPIKeyAuthMethod(creds.AuthMethod) {
				ui.PrintInfo("API Key: %s", maskedToken)
			} else {
				ui.PrintInfo("Token: %s", maskedToken)
			}
		} else if token != "" {
			ui.PrintInfo("Token: ****")
		}

		return nil
	},
}

// authCredentialStatus is the backend's answer to the active credential, reported
// as auth status's credential_status.
type authCredentialStatus string

const (
	credentialStatusValid authCredentialStatus = "valid"
	// credentialStatusRestricted is a credential the backend authenticated but
	// refused account details to, such as a session profile run key.
	credentialStatusRestricted authCredentialStatus = "restricted"
	credentialStatusRejected   authCredentialStatus = "rejected"
	// credentialStatusUnverified means the backend gave no answer about the
	// credential, so it may still work.
	credentialStatusUnverified authCredentialStatus = "unverified"
)

// classifyCredentialValidation reads ValidateAPIKey's result. Only a 401 means
// the backend refused the credential; the API's own 403 comes after it
// authenticated one, and any other failure, Revyl's edge blocking the request
// included, left the credential unchecked.
func classifyCredentialValidation(validateErr error) (authCredentialStatus, string) {
	if validateErr == nil {
		return credentialStatusValid, ""
	}
	var apiErr *api.APIError
	if !errors.As(validateErr, &apiErr) {
		return credentialStatusUnverified, validateErr.Error()
	}
	reason := http.StatusText(apiErr.StatusCode)
	if apiErr.Message != "" {
		reason = apiErr.Message
	} else if apiErr.Detail != "" {
		reason = apiErr.Detail
	}
	failure := fmt.Sprintf("HTTP %d: %s", apiErr.StatusCode, reason)
	switch {
	case apiErr.IsEdgeBlocked():
		return credentialStatusUnverified, failure
	case apiErr.StatusCode == http.StatusUnauthorized:
		return credentialStatusRejected, failure
	case apiErr.StatusCode == http.StatusForbidden:
		return credentialStatusRestricted, failure
	default:
		return credentialStatusUnverified, failure
	}
}

func describeCredentialSource(authMethod string) string {
	if authMethod == auth.AuthMethodEnvironment {
		return "REVYL_API_KEY"
	}
	return "stored credentials"
}

// printRejectedAuthStatus reports a credential the backend refused with a 401,
// for which signing in again, or setting another key, is the fix.
func printRejectedAuthStatus(authMethod, credentialSource, failure string, devMode, jsonOutput bool) {
	if jsonOutput {
		result := map[string]interface{}{
			"authenticated":     false,
			"credential_status": credentialStatusRejected,
			"error":             failure,
		}
		if authMethod != "" {
			result["auth_method"] = authMethod
		}
		if config.HasURLOverride() {
			result["backend_url"] = config.GetBackendURL(devMode)
			result["app_url"] = config.GetAppURL(devMode)
		}
		data, _ := json.MarshalIndent(result, "", "  ")
		fmt.Println(string(data))
		return
	}

	ui.PrintWarning("Not authenticated: Revyl rejected %s (%s)", credentialSource, failure)
	if authMethod == auth.AuthMethodEnvironment {
		ui.PrintInfo("Set REVYL_API_KEY to a valid key, or unset it and run 'revyl auth login'")
	} else if hint := api.RejectedCredentialHint(); hint != "" {
		ui.PrintInfo("%s", hint)
	} else {
		ui.PrintInfo("Run 'revyl auth login' to sign in again")
	}
}

// maskCredentialForDisplay shows a credential's last four characters, after
// the fixed revyl_sk_ prefix when it has one, so a screen share or recording of
// the status shows no more of the secret than that.
func maskCredentialForDisplay(credential string) string {
	masked := "..." + credential[len(credential)-4:]
	if strings.HasPrefix(credential, "revyl_sk_") {
		return "revyl_sk_" + masked
	}
	return masked
}

// formatDuration formats a duration in a human-readable way with proper rounding.
//
// Parameters:
//   - d: The duration to format
//
// Returns:
//   - string: A human-readable duration string (e.g., "1 hour 30 minutes")
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return "less than a minute"
	}
	if d < time.Hour {
		minutes := int(d.Minutes() + 0.5) // Round to nearest minute
		if minutes == 1 {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", minutes)
	}

	// For durations >= 1 hour, show hours and remaining minutes
	totalMinutes := int(d.Minutes() + 0.5) // Round total to nearest minute
	hours := totalMinutes / 60
	minutes := totalMinutes % 60

	if minutes == 0 {
		if hours == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", hours)
	}

	hourStr := "hours"
	if hours == 1 {
		hourStr = "hour"
	}
	minuteStr := "minutes"
	if minutes == 1 {
		minuteStr = "minute"
	}
	return fmt.Sprintf("%d %s %d %s", hours, hourStr, minutes, minuteStr)
}

// printAuthNextSteps prints context-aware next steps after a successful login.
// Checks for project config and suggests the most relevant next action.
// Respects JSON output mode -- suppressed when --json is set.
//
// Parameters:
//   - cmd: The cobra command being executed (used to check --json flag)
func printAuthNextSteps(cmd *cobra.Command) {
	// Guard against JSON output mode per PrintNextSteps contract
	if jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json"); jsonOutput {
		return
	}

	cwd, err := configWorkingDirectory()
	if err != nil {
		return
	}

	projectContext, err := config.ResolveProjectContext(cwd, "")
	if err != nil {
		var configErr *config.ConfigError
		if errors.As(err, &configErr) {
			switch configErr.Code {
			case "legacy_config_requires_migration", "mixed_config_formats":
				ui.PrintNextSteps([]ui.NextStep{{Label: "Migrate configuration:", Command: cliRecoveryCommand("config", "migrate")}})
			case "config_not_found":
				ui.PrintNextSteps([]ui.NextStep{
					{Label: "Restore existing project:", Command: cliRecoveryCommand("config", "pull")},
					{Label: "Or initialize a new project:", Command: cliRecoveryCommand("init", "-y")},
				})
			case "git_worktree_unavailable":
				ui.PrintNextSteps([]ui.NextStep{{Label: "Initialize this repository:", Command: gitRecoveryCommand(cwd, "init") + " && " + cliRecoveryCommand("init", "-y")}})
			default:
				ui.PrintNextSteps([]ui.NextStep{{Label: "Repair configuration:", Command: cliRecoveryCommand("config", "validate")}})
			}
		}
		return
	}

	// Config exists - suggest based on state
	var steps []ui.NextStep

	// If tests exist, suggest running one
	aliases := config.ListLocalTestAliases(projectContext.TestsDir)
	if len(aliases) > 0 {
		steps = append(steps, ui.NextStep{Label: "Run a test:", Command: fmt.Sprintf("revyl test run %s", aliases[0])})
	} else {
		steps = append(steps, ui.NextStep{Label: "Build and upload:", Command: "revyl build"})
		steps = append(steps, ui.NextStep{Label: "Create a test:", Command: "revyl test create <name>"})
	}

	ui.PrintNextSteps(steps)
}

// authTokenOutput is the stable --json result of 'revyl auth token'.
type authTokenOutput struct {
	Token string `json:"token"`
}

// authTokenCmd prints the active credential for tools that take a Revyl key.
var authTokenCmd = &cobra.Command{
	Use:   "token",
	Short: "Print the active API key for other tools",
	Long: `Print the credential revyl commands use, so a tool that takes a Revyl key,
such as agent-device or a CI step, can reuse a sign-in a person approved.

The output is a secret: pass it straight to the tool, and never log, commit,
or paste it. A key from browser approval is revoked everywhere by
'revyl auth logout'; a key entered with --api-key is only forgotten locally,
so revoke it in Settings → API Keys.`,
	Example: `  REVYL_API_KEY="$(revyl auth token)" agent-device connect revyl
  revyl auth token --json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		notSignedIn := fmt.Errorf("%w: set REVYL_API_KEY or run '%s'", agentstart.ErrNotAuthenticated, agentLoginCommand())
		mgr := auth.NewManager()
		creds, err := mgr.GetCredentials()
		if err != nil || creds == nil || !creds.HasValidAuth() {
			return notSignedIn
		}
		token, err := mgr.GetActiveToken()
		if err != nil || token == "" {
			return notSignedIn
		}
		if jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json"); jsonOutput {
			data, err := json.Marshal(authTokenOutput{Token: token})
			if err != nil {
				return fmt.Errorf("failed to encode token: %w", err)
			}
			fmt.Println(string(data))
			return nil
		}
		fmt.Println(token)
		return nil
	},
}

// authBillingCmd opens the billing settings page.
var authBillingCmd = &cobra.Command{
	Use:   "billing",
	Short: "Open billing settings",
	Long: `Open the Revyl billing settings page in your browser.

'revyl billing status' shows usage and rates in the terminal, and
'revyl billing add-card' opens the add-card dialog directly.

EXAMPLES:
  revyl auth billing          # Open billing page
  revyl auth billing --dev    # Open local dev billing page`,
	RunE: func(cmd *cobra.Command, args []string) error {
		devMode, _ := cmd.Flags().GetBool("dev")
		mgr := auth.NewManager()

		// Require authentication first.
		creds, err := mgr.GetCredentials()
		if err != nil || creds == nil || !creds.HasValidAuth() {
			ui.PrintWarning("Not authenticated")
			ui.PrintInfo("Run 'revyl auth login' first, then 'revyl auth billing'")
			return nil
		}

		// Check current plan status.
		token, _ := mgr.GetActiveToken()
		client := api.NewClientWithDevMode(token, devMode)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		plan, err := client.GetBillingPlan(ctx)
		if err != nil {
			// If we can't check the plan, just open the page anyway.
			ui.PrintWarning("Could not check billing status: %v", err)
		} else if plan.Plan == "billing_exempt" {
			ui.PrintSuccess("Plan active: Billing Exempt")
			return nil
		} else if plan.Plan != "none" && plan.Plan != "" {
			ui.PrintSuccess("Plan active: %s", billingstatus.PlanDisplayName(plan.Plan, plan.DisplayName, plan.PaygEnrolled))
			ui.PrintInfo("Opening billing settings to manage your plan...")
		} else {
			ui.PrintInfo("Opening billing page...")
		}

		billingURL := api.BillingSettingsURL(devMode)

		if openErr := ui.OpenBrowser(billingURL); openErr != nil {
			ui.PrintInfo("Open this URL in your browser:")
			ui.PrintInfo("  %s", billingURL)
		} else {
			ui.PrintSuccess("Opened billing page in browser")
		}

		return nil
	},
}

func init() {
	authLoginCmd.Flags().String("api-key", "", "API key for headless auth (omit value to be prompted)")
	authLoginCmd.Flags().Lookup("api-key").NoOptDefVal = "prompt"
	authLoginCmd.Flags().Bool("browser", false, "Use the legacy loopback browser login instead of device approval")
	authLoginCmd.Flags().Bool("no-wait", false, "Print the approval URL and code and exit without waiting; finish later with --resume")
	authLoginCmd.Flags().Bool("resume", false, "Finish a sign-in started with --no-wait, waiting for approval unless --no-wait is also set")

	authCmd.AddCommand(authLoginCmd)
	authCmd.AddCommand(authLogoutCmd)
	authCmd.AddCommand(authStatusCmd)
	authCmd.AddCommand(authTokenCmd)
	authCmd.AddCommand(authBillingCmd)
	authCmd.AddCommand(authPersistCloudEnvCmd)
}
