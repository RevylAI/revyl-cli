package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/agentstart"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/auth"
)

const livePlanReadTimeout = 2 * time.Second

// signInCommand is set in init, after package variables, because the root
// command's own help reaches it and authLoginCmd reaches the root command.
var signInCommand func() *cobra.Command

func init() {
	signInCommand = func() *cobra.Command { return authLoginCmd }
}

// agentLoginCommand is the sign-in command an agent should run: the one that
// returns the approval link and exits when this build has it.
func agentLoginCommand() string {
	if signInCommand().Flags().Lookup("no-wait") != nil {
		return "revyl auth login --no-wait --json"
	}
	return "revyl auth login"
}

func isSignedIn() bool {
	token, err := auth.NewManager().GetActiveToken()
	return err == nil && token != ""
}

// notSignedInGuidance is what the CLI tells an agent before it signs in. With
// readLivePlan it states the Free plan from the billing catalog, which needs
// no sign-in, and falls back to the built-in line when that read fails.
func notSignedInGuidance(ctx context.Context, devMode, readLivePlan bool) agentstart.NotSignedIn {
	freePlan := ""
	if readLivePlan {
		freePlan = readLiveFreePlan(ctx, devMode)
	}
	return agentstart.New(agentLoginCommand(), freePlan)
}

func readLiveFreePlan(ctx context.Context, devMode bool) string {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, livePlanReadTimeout)
	defer cancel()
	plans, err := api.NewClientWithDevMode("", devMode).PublicBillingPlans(ctx)
	if err != nil {
		return ""
	}
	if plans.Plans == nil {
		return ""
	}
	for _, plan := range *plans.Plans {
		if plan.Id == api.PublicBillingPlanIdFree {
			return plan.Summary
		}
	}
	return ""
}

// notSignedInErrorJSON is the --json stdout of a command that stopped because
// it is not signed in.
type notSignedInErrorJSON struct {
	Error string `json:"error"`
	agentstart.NotSignedIn
}

// stdoutJSONErrorWritten marks a failure whose command already wrote its own
// --json error envelope to stdout, so stdout stays one JSON document.
type stdoutJSONErrorWritten struct{ error }

func (e stdoutJSONErrorWritten) Unwrap() error { return e.error }

// notSignedInNextStep is the sign-in step for a command's own --json error
// envelope, or "" when err is not a missing credential.
func notSignedInNextStep(ctx context.Context, err error) string {
	if !errors.Is(err, agentstart.ErrNotAuthenticated) {
		return ""
	}
	return notSignedInGuidance(ctx, false, false).SignInStep()
}

// writeNotSignedInGuidance follows a command that needed a credential and had
// none with what Revyl gives an agent and how a person signs it in: as JSON on
// stdout with --json, else on stderr after the error line.
func writeNotSignedInGuidance(stdout, stderr io.Writer, cmd *cobra.Command, err error) {
	if cmd == nil || !errors.Is(err, agentstart.ErrNotAuthenticated) {
		return
	}
	devMode, _ := cmd.Flags().GetBool("dev")
	guidance := notSignedInGuidance(cmd.Context(), devMode, true)
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		var ownJSONError *agentRunsCommandError
		var writtenJSONError stdoutJSONErrorWritten
		if errors.As(err, &ownJSONError) || errors.As(err, &writtenJSONError) {
			return
		}
		_ = writeIndentedJSON(stdout, notSignedInErrorJSON{Error: err.Error(), NotSignedIn: guidance})
		return
	}
	fmt.Fprintf(stderr, "\n%s\n", guidance.Text())
}

// installNotSignedInHelp adds the agent guidance to `revyl --help` while the
// CLI is not signed in.
func installNotSignedInHelp(root *cobra.Command) {
	defaultHelp := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		defaultHelp(cmd, args)
		if cmd == root && !isSignedIn() {
			fmt.Fprintf(cmd.OutOrStdout(), "\n%s\n", notSignedInGuidance(cmd.Context(), false, false).Text())
		}
	})
}
