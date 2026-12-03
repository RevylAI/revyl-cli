package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/ui"
)

const (
	signupTermsNotice      = "By continuing you accept Revyl's Terms of Service (https://revyl.com/terms) and Privacy Policy (https://revyl.com/privacy)."
	signupOrgNameMaxLength = 100
	signupJoinReasonMax    = 2000

	signupStatusCodeSent         = "code_sent"
	signupStatusSignedIn         = "signed_in"
	signupStatusAlreadySignedIn  = "already_signed_in"
	signupStatusTermsNotAccepted = "terms_not_accepted"
	signupStatusEmailRequired    = "email_required"
)

var signupCodePattern = regexp.MustCompile(`^\d{6}$`)

var authSignupCmd = &cobra.Command{
	Use:   "signup",
	Short: "Create an account with an emailed code (no browser)",
	Long: `Create a Revyl account from the terminal, with no browser.

Revyl emails a 6-digit code to the address you give. Enter the code to create
the account, an organization on the Free plan, and a CLI key on this machine.
No account exists until the code checks out.

In a terminal, run it with no flags and answer the prompts.

From a script or agent, run it twice:
  1. revyl auth signup --email <address> --accept-terms
  2. revyl auth signup --code <code>
Step 2 finishes the signup step 1 started on this machine.

Already have an account? Run 'revyl auth login'.`,
	Example: `  revyl auth signup
  revyl auth signup --email ada@example.dev --accept-terms --json
  revyl auth signup --code 482913 --json`,
	Args:          cobra.NoArgs,
	SilenceErrors: true,
	RunE:          runAuthSignup,
}

// authSignupOutput is the stable --json contract: status names the outcome,
// and next_step tells an agent what to do about it.
type authSignupOutput struct {
	Status            string `json:"status"`
	Email             string `json:"email,omitempty"`
	OrgName           string `json:"org_name,omitempty"`
	Plan              string `json:"plan,omitempty"`
	ExpiresIn         int    `json:"expires_in,omitempty"`
	AttemptsRemaining *int   `json:"attempts_remaining,omitempty"`
	RetryAfter        int    `json:"retry_after,omitempty"`
	NextStep          string `json:"next_step,omitempty"`
}

type authSignup struct {
	cmd         *cobra.Command
	mgr         *auth.Manager
	client      *auth.EmailSignupClient
	jsonOutput  bool
	interactive bool
}

func runAuthSignup(cmd *cobra.Command, _ []string) error {
	jsonOutput, _ := cmd.Root().PersistentFlags().GetBool("json")
	devMode, _ := cmd.Flags().GetBool("dev")
	signup := &authSignup{
		cmd:         cmd,
		mgr:         auth.NewManager(),
		client:      &auth.EmailSignupClient{BackendURL: config.GetBackendURL(devMode), CLIVersion: version},
		jsonOutput:  jsonOutput,
		interactive: !jsonOutput && ui.IsInteractive(),
	}

	if creds, err := signup.mgr.GetCredentials(); err == nil && creds != nil && creds.HasValidAuth() && creds.AuthMethod != "env" {
		return signup.refuse(authSignupOutput{
			Status:   signupStatusAlreadySignedIn,
			Email:    creds.Email,
			NextStep: "Run: revyl auth logout, then sign up again.",
		}, fmt.Sprintf("Already signed in as %s. Run 'revyl auth logout' first to create another account.", creds.GetDisplayName()))
	}

	if code, _ := cmd.Flags().GetString("code"); code != "" {
		return signup.verify(code)
	}
	return signup.start()
}

func (s *authSignup) start() error {
	flags := s.cmd.Flags()
	email, _ := flags.GetString("email")
	orgName, _ := flags.GetString("org-name")
	acceptTerms, _ := flags.GetBool("accept-terms")
	joinReasonText, _ := flags.GetString("join-reason")
	declined, _ := flags.GetBool("no-join-reason")
	joinReason := auth.JoinReason{Declined: declined, Text: strings.TrimSpace(joinReasonText)}

	if email == "" && !s.interactive {
		return s.refuse(authSignupOutput{
			Status:   signupStatusEmailRequired,
			NextStep: "Ask the user which email to use, then run: revyl auth signup --email <address> --accept-terms",
		}, "Pass --email <address> to start a signup.")
	}
	if !acceptTerms && !s.interactive {
		return s.refuse(authSignupOutput{
			Status:   signupStatusTermsNotAccepted,
			NextStep: "Tell the user that continuing accepts Revyl's Terms of Service, then add --accept-terms.",
		}, "Pass --accept-terms to accept Revyl's Terms of Service and Privacy Policy.")
	}

	if s.interactive {
		var err error
		if email == "" {
			if email, err = ui.Prompt("Email:"); err != nil {
				return err
			}
		}
		if !flags.Changed("org-name") {
			defaultName := defaultSignupOrgName(email)
			if orgName, err = ui.Prompt(fmt.Sprintf("Organization name [%s]:", defaultName)); err != nil {
				return err
			}
			if strings.TrimSpace(orgName) == "" {
				orgName = defaultName
			}
		}
		if !flags.Changed("join-reason") && !declined {
			answer, err := ui.Prompt("Why are you trying Revyl? (optional, Enter to skip):")
			if err != nil {
				return err
			}
			joinReason = auth.JoinReason{Declined: answer == "", Text: answer}
		}
		if !acceptTerms {
			ui.PrintInfo("%s", signupTermsNotice)
		}
	}
	email = strings.TrimSpace(email)
	orgName = strings.TrimSpace(orgName)
	if len(orgName) > signupOrgNameMaxLength {
		return fmt.Errorf("--org-name is longer than %d characters", signupOrgNameMaxLength)
	}
	if len(joinReason.Text) > signupJoinReasonMax {
		return fmt.Errorf("--join-reason is longer than %d characters", signupJoinReasonMax)
	}

	clientInstanceID, err := s.mgr.GetOrCreateClientInstanceID()
	if err != nil {
		return fmt.Errorf("failed to prepare local CLI identity: %w", err)
	}
	ctx, cancel := context.WithTimeout(s.cmd.Context(), time.Minute)
	defer cancel()
	started, err := s.client.Start(ctx, auth.EmailSignupStart{
		Email:            email,
		OrgName:          orgName,
		JoinReason:       joinReason,
		ClientInstanceID: clientInstanceID,
		DeviceLabel:      auth.CurrentDeviceLabel(),
		ClientSource:     auth.ClientSourceFromEnv(),
		CLIVersion:       version,
	})
	if err != nil {
		return s.refuseSignupError(err, email)
	}
	if err := s.mgr.SavePendingSignup(auth.PendingSignup{
		SignupID:  started.SignupId,
		Email:     email,
		ExpiresAt: time.Now().Add(time.Duration(started.ExpiresIn) * time.Second),
	}); err != nil {
		return err
	}

	minutes := (started.ExpiresIn + 59) / 60
	if s.jsonOutput {
		return printSignupJSON(authSignupOutput{
			Status:    signupStatusCodeSent,
			Email:     email,
			ExpiresIn: started.ExpiresIn,
			NextStep:  fmt.Sprintf("Ask the user for the 6-digit code Revyl emailed to %s, then run: revyl auth signup --code <code>", email),
		})
	}
	ui.PrintSuccess("Sent a 6-digit code to %s. It expires in %d minutes.", email, minutes)
	if !s.interactive {
		ui.PrintInfo("Then run: revyl auth signup --code <code>")
		return nil
	}
	for {
		code, err := ui.Prompt("Code:")
		if err != nil {
			return err
		}
		err = s.verify(code)
		var signupErr *auth.EmailSignupError
		if !errors.As(err, &signupErr) || signupErr.Status != auth.SignupStatusInvalidCode {
			return err
		}
	}
}

func (s *authSignup) verify(code string) error {
	pending, err := s.mgr.LoadPendingSignup()
	if err != nil {
		return err
	}
	if pending == nil {
		return s.refuse(authSignupOutput{
			Status:   auth.SignupStatusNoPendingSignup,
			NextStep: "Start a signup first: revyl auth signup --email <address> --accept-terms",
		}, "No signup is waiting for a code on this machine. Run 'revyl auth signup --email <address>' first.")
	}
	if !time.Now().Before(pending.ExpiresAt) {
		_ = s.mgr.ClearPendingSignup()
		return s.refuseSignupError(&auth.EmailSignupError{Status: auth.SignupStatusExpired}, pending.Email)
	}
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	if !signupCodePattern.MatchString(code) {
		return s.refuseWith(authSignupOutput{
			Status:   auth.SignupStatusInvalidCode,
			NextStep: "Ask the user for the 6-digit code from the email and run: revyl auth signup --code <code>",
		}, "Codes are 6 digits. Enter the one from the email.", &auth.EmailSignupError{Status: auth.SignupStatusInvalidCode})
	}

	ctx, cancel := context.WithTimeout(s.cmd.Context(), 2*time.Minute)
	defer cancel()
	account, err := s.client.Verify(ctx, pending.SignupID, code)
	if err != nil {
		var signupErr *auth.EmailSignupError
		if errors.As(err, &signupErr) && endsSignup(signupErr.Status) {
			_ = s.mgr.ClearPendingSignup()
		}
		return s.refuseSignupError(err, pending.Email)
	}

	if err := s.mgr.SaveBrowserAPIKeyCredentials(&auth.BrowserAuthResult{
		Token:      account.ApiKey,
		Email:      account.Email,
		OrgID:      account.OrgId,
		UserID:     account.UserId,
		APIKeyID:   account.ApiKeyId,
		AuthMethod: "api_key",
	}, account.ApiKeyId); err != nil {
		return fmt.Errorf("account created, but saving its credentials failed: %w", err)
	}
	_ = s.mgr.ClearPendingSignup()
	if os.Getenv("REVYL_API_KEY") != "" {
		if err := s.mgr.SetLocalAuthOverride(); err != nil {
			ui.PrintWarning("Could not persist local auth override: %v", err)
		}
	}

	if s.jsonOutput {
		return printSignupJSON(authSignupOutput{
			Status:  signupStatusSignedIn,
			Email:   account.Email,
			OrgName: account.OrgName,
			Plan:    account.Plan,
		})
	}
	ui.PrintSuccess("Account created. Signed in as %s (%s, Free plan).", account.Email, account.OrgName)
	ui.PrintInfo("  Free plan: up to 1,200 device minutes a month, no card.")
	printAuthNextSteps(s.cmd)
	return nil
}

// refuseSignupError reports a refused signup call in its stable status.
func (s *authSignup) refuseSignupError(err error, email string) error {
	var signupErr *auth.EmailSignupError
	if !errors.As(err, &signupErr) {
		if !s.jsonOutput {
			ui.PrintError("Signup failed: %v", err)
		}
		return err
	}
	output := authSignupOutput{Status: signupErr.Status}
	var message string
	switch signupErr.Status {
	case auth.SignupStatusInvalidCode:
		output.AttemptsRemaining = signupErr.AttemptsRemaining
		output.NextStep = "Ask the user to check the code and run: revyl auth signup --code <code>"
		message = "That code is wrong."
		if remaining := signupErr.AttemptsRemaining; remaining != nil {
			message = fmt.Sprintf("That code is wrong. %d %s left.", *remaining, pluralTries(*remaining))
		}
	case auth.SignupStatusExpired:
		output.NextStep = fmt.Sprintf("Start again: revyl auth signup --email %s --accept-terms", email)
		message = fmt.Sprintf("That code expired or ran out of tries. Run 'revyl auth signup --email %s' for a new one.", email)
	case auth.SignupStatusEmailNotAccepted:
		output.NextStep = "Ask the user for a different email address."
		message = "Revyl can't create an account for that address. Use a different email."
	case auth.SignupStatusRateLimited:
		output.RetryAfter = signupErr.RetryAfterSeconds
		output.NextStep = "Wait a minute, then try again."
		message = "Too many signups from here. Try again in a minute."
	case auth.SignupStatusAccountExists:
		output.NextStep = "The user already has an account. Run: revyl auth login"
		message = fmt.Sprintf("%s already has a Revyl account. Run 'revyl auth login' to sign in.", email)
	case auth.SignupStatusEmailNotSent:
		output.NextStep = fmt.Sprintf("Try again: revyl auth signup --email %s --accept-terms", email)
		message = "Revyl couldn't send the code. Try again."
	case auth.SignupStatusTryAgain:
		output.NextStep = "Run the same command again: revyl auth signup --code <code>"
		message = "Revyl couldn't finish creating the account. Run the same command again."
	case auth.SignupStatusUnavailable:
		output.NextStep = "Run: revyl auth login"
		if !s.jsonOutput {
			ui.PrintInfo("Signup from the terminal isn't available right now. Run 'revyl auth login' to sign up in a browser.")
		}
		return s.refuseWithoutMessage(output, err)
	}
	return s.refuseWith(output, message, err)
}

func (s *authSignup) refuse(output authSignupOutput, message string) error {
	return s.refuseWith(output, message, errors.New(output.Status))
}

func (s *authSignup) refuseWith(output authSignupOutput, message string, err error) error {
	if !s.jsonOutput {
		if output.Status == signupStatusAlreadySignedIn {
			ui.PrintWarning("%s", message)
		} else {
			ui.PrintError("%s", message)
		}
	}
	return s.refuseWithoutMessage(output, err)
}

func (s *authSignup) refuseWithoutMessage(output authSignupOutput, err error) error {
	if s.jsonOutput {
		if printErr := printSignupJSON(output); printErr != nil {
			return printErr
		}
	}
	return err
}

func printSignupJSON(output authSignupOutput) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(output)
}

// endsSignup reports whether a refused verify leaves no signup to retry, so the
// pending file can go. Every other refusal keeps it for the next --code.
func endsSignup(status string) bool {
	switch status {
	case auth.SignupStatusExpired, auth.SignupStatusAccountExists, auth.SignupStatusEmailNotAccepted:
		return true
	}
	return false
}

var (
	signupNonAlphanumeric   = regexp.MustCompile(`[^a-z0-9]`)
	signupLocalNameBreaks   = regexp.MustCompile(`[._+\-0-9]+`)
	signupPersonalEmailHost = map[string]bool{
		"aol": true, "gmail": true, "hotmail": true, "icloud": true, "live": true, "me": true,
		"msn": true, "outlook": true, "proton": true, "protonmail": true, "yahoo": true,
	}
)

// defaultSignupOrgName names the organization as the backend's
// default_organization_name does, so the prompt shows the name the account gets.
func defaultSignupOrgName(email string) string {
	localPart, domain, _ := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	domainName := signupNonAlphanumeric.ReplaceAllString(strings.SplitN(domain, ".", 2)[0], "")
	if domainName != "" && !signupPersonalEmailHost[domainName] {
		return capitalizeASCII(domainName)
	}
	for _, piece := range signupLocalNameBreaks.Split(localPart, -1) {
		if piece == "" {
			continue
		}
		if name := signupNonAlphanumeric.ReplaceAllString(piece, ""); name != "" {
			return capitalizeASCII(name)
		}
		break
	}
	return "My workspace"
}

func capitalizeASCII(value string) string {
	return strings.ToUpper(value[:1]) + value[1:]
}

func pluralTries(count int) string {
	if count == 1 {
		return "try"
	}
	return "tries"
}

func init() {
	authSignupCmd.Flags().String("email", "", "Address to send the code to")
	authSignupCmd.Flags().String("code", "", "The 6-digit code from the email")
	authSignupCmd.Flags().String("org-name", "", "Organization name (default: your work domain, else your name, as in Acme or Ada)")
	authSignupCmd.Flags().String("join-reason", "", "Optional: why you're trying Revyl, in a sentence (at most 280 characters)")
	authSignupCmd.Flags().Bool("no-join-reason", false, "Optional: decline to say why you're trying Revyl")
	authSignupCmd.Flags().Bool("accept-terms", false, "Accept Revyl's Terms of Service and Privacy Policy for the address's owner (required without a terminal)")
	authSignupCmd.MarkFlagsMutuallyExclusive("join-reason", "no-join-reason")
	authSignupCmd.MarkFlagsMutuallyExclusive("code", "email")
	authCmd.AddCommand(authSignupCmd)
}
