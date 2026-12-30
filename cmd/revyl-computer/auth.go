package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/agentinfo"
	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/ui"
)

const signInHint = "Run 'revyl-computer auth login' or set REVYL_API_KEY"

var authCmd = &cobra.Command{
	Use:   "auth",
	Short: "Sign in to and out of Revyl",
	Long: `Sign in to and out of Revyl.

'revyl-computer auth login' signs in through a browser approval, so no API key
has to be created or exported. Credentials are stored in
~/.revyl/credentials.json, or in the directory named by REVYL_AUTH_DIRECTORY,
and are shared with the revyl CLI: signing in or out with either one applies to
both. On an unattended machine, set REVYL_API_KEY instead.`,
}

var authLoginCmd = &cobra.Command{
	Use:   "login",
	Args:  cobra.NoArgs,
	Short: "Sign in with your Revyl account",
	Long: `Sign in to Revyl by approving this machine in a browser.

  1. The CLI prints a URL and a short code, and opens the URL when it can
  2. Open the URL wherever you have a browser and sign in
  3. Confirm the code matches and approve
  4. The CLI receives the credential and saves it

The browser can be on another machine, so this works the same over SSH and in
a container. On an unattended machine, set REVYL_API_KEY instead.

EXAMPLES:
  revyl-computer auth login
  revyl-computer auth logout`,
	RunE: func(cmd *cobra.Command, args []string) error {
		devMode, _ := cmd.Flags().GetBool("dev")

		mgr := auth.NewManager()
		if creds, err := mgr.GetCredentials(); err == nil && creds != nil && creds.HasValidAuth() {
			if creds.AuthMethod != auth.AuthMethodEnvironment {
				ui.PrintWarning("Already authenticated as %s", creds.GetDisplayName())
				ui.PrintInfo("Run 'revyl-computer auth logout' first to sign in again")
				return nil
			}
			ui.PrintWarning("REVYL_API_KEY env var is set")
			ui.PrintDim("Signing in will override it for commands on this machine")
			ui.Println()
		}

		clientInstanceID, err := mgr.GetOrCreateClientInstanceID()
		if err != nil {
			recordLoginOutcome(cmd, "error", nil)
			return fmt.Errorf("failed to prepare the local CLI identity: %w", err)
		}
		deviceAuth := auth.NewDeviceAuth(auth.DeviceAuthConfig{
			BackendURL:       config.GetBackendURL(devMode),
			ClientInstanceID: clientInstanceID,
			DeviceLabel:      auth.CurrentDeviceLabel(),
			AgentHost:        agentinfo.Detect().Name,
		})

		ctx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stopSignals()

		authorization, err := deviceAuth.CreateAuthorization(ctx)
		if err != nil {
			recordLoginOutcome(cmd, "error", nil)
			return fmt.Errorf("could not start the sign-in: %w; on an unattended machine, set REVYL_API_KEY instead", err)
		}

		ui.PrintInfo("Open this URL to approve, then confirm the code below:")
		ui.Println()
		ui.PrintInfo("  %s", authorization.VerificationUriComplete)
		ui.PrintInfo("  Code: %s", authorization.UserCode)
		ui.Println()
		_ = ui.OpenBrowser(authorization.VerificationUriComplete)
		analytics.FlushCommandEventsInBackground(cmd.Context())

		ui.PrintInfo("Waiting for approval (press Ctrl+C to cancel)...")
		waitStartedAt := time.Now()
		result, err := deviceAuth.WaitForApproval(ctx, authorization)
		switch {
		case errors.Is(err, context.Canceled):
			recordLoginOutcome(cmd, "cancelled", nil)
			return errors.New("sign-in cancelled before it was approved")
		case errors.Is(err, auth.ErrDeviceAuthorizationDenied):
			recordLoginOutcome(cmd, "denied", nil)
			return errors.New("the sign-in was denied in the browser; run 'revyl-computer auth login' to start a new one")
		case errors.Is(err, auth.ErrDeviceAuthorizationExpired):
			recordLoginOutcome(cmd, "expired", nil)
			return errors.New("the sign-in expired before it was approved; run 'revyl-computer auth login' to start a new one")
		case err != nil:
			recordLoginOutcome(cmd, "error", nil)
			return fmt.Errorf("could not complete the sign-in: %w", err)
		}
		approvalWaitSeconds := int(time.Since(waitStartedAt).Seconds())

		userInfo, err := mgr.StoreInteractiveLogin(devMode, result)
		if err != nil {
			recordLoginOutcome(cmd, "error", nil)
			return fmt.Errorf("could not save the sign-in: %w", err)
		}
		recordLoginOutcome(cmd, "approved", map[string]interface{}{
			"approval_wait_seconds": approvalWaitSeconds,
		})

		ui.Println()
		if userInfo.Email != "" {
			ui.PrintSuccess("Signed in as %s", userInfo.Email)
		} else {
			ui.PrintSuccess("Signed in")
		}
		if userInfo.OrgID != "" {
			ui.PrintInfo("Organization: %s", userInfo.OrgID)
		}
		if auth.EnvironmentAPIKeyValue() != "" {
			ui.PrintDim("  This sign-in now overrides REVYL_API_KEY for commands on this machine")
		}
		ui.PrintInfo("Credentials saved to %s", mgr.CredentialsDisplayPath())
		ui.PrintInfo("Run 'revyl-computer list' to see your computers, or 'revyl-computer ssh' to open a shell")
		return nil
	},
}

var authLogoutCmd = &cobra.Command{
	Use:   "logout",
	Args:  cobra.NoArgs,
	Short: "Sign out and remove stored credentials",
	Long: `Remove the stored credentials from ~/.revyl/credentials.json (or
REVYL_AUTH_DIRECTORY) and revoke the key that 'auth login' created. The revyl
CLI shares these credentials, so this signs it out too.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		devMode, _ := cmd.Flags().GetBool("dev")
		return auth.NewManager().LogOut(devMode)
	},
}

func recordLoginOutcome(cmd *cobra.Command, outcome string, properties map[string]interface{}) {
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
		Domain:       "auth.login",
		DomainStatus: outcome,
		Properties:   properties,
	})
}

func init() {
	authCmd.AddCommand(authLoginCmd)
	authCmd.AddCommand(authLogoutCmd)
	rootCmd.AddCommand(authCmd)
}
