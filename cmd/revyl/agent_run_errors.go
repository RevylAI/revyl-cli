package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
)

const agentRunAnalyticsDomain = "agent_run"

// agentRunsCommandError is a failure the CLI words itself, with the code
// --json reports when the contract names one, and the step that resolves it.
type agentRunsCommandError struct {
	message  string
	cause    error
	code     string
	nextStep string
}

func (e *agentRunsCommandError) Error() string { return e.message }
func (e *agentRunsCommandError) Unwrap() error { return e.cause }

// agentRunsOutputWrittenError marks a failure whose result is already on
// stdout, such as a wait that ended with a failed run, so no --json error
// object follows it.
type agentRunsOutputWrittenError struct{ err error }

func (e *agentRunsOutputWrittenError) Error() string { return e.err.Error() }
func (e *agentRunsOutputWrittenError) Unwrap() error { return e.err }

// agentRunsFailure is what a failed command exits with: its error with the
// next step under it.
type agentRunsFailure struct {
	err  error
	text string
}

func (e *agentRunsFailure) Error() string { return e.text }
func (e *agentRunsFailure) Unwrap() error { return e.err }

var agentRunsNextSteps = map[string]string{
	"agent_run_not_found":                                                "Check the agent run ID, and that your API key belongs to the organization that started the run; list runs with: revyl agent list",
	"agent_conversation_not_found":                                       "Check the conversation ID; it's the agent_conversation_id that 'revyl agent get <agent-run-id>' prints",
	"agent_conversation_write_forbidden":                                 "Start a new conversation instead by leaving out --conversation-id",
	"agent_run_write_forbidden":                                          "Do the work in this run instead: it wasn't started with permission to start agent runs",
	"automation_no_longer_runs_agent":                                    "Start a new conversation instead by leaving out --conversation-id",
	"automation_run_as_user_not_member":                                  "Ask an Owner or Admin to pick another run-as for the automation, then send the turn again",
	"automation_run_as_changed":                                          "Send the turn again: it acts as the automation's run-as as it is now",
	"agent_template_not_found":                                           "List the templates your organization can use with: revyl agent templates",
	"agent_template_not_available_through_agent_runs_api":                "Leave out --template to run the base agent, or pick a template from: revyl agent templates",
	"agent_template_fixed_for_conversation":                              "Leave out --template, --input and --inputs-file on a follow-up; a different template needs a new conversation, without --conversation-id",
	"agent_template_input_invalid":                                       "Fix each input listed under errors: a run without --template takes none, and a template's agent_template_inputs_json_schema in 'revyl agent templates' says what it takes",
	"agent_template_inputs_too_large":                                    "Send at most 256 KiB of template inputs as JSON",
	"agent_template_start_refused":                                       "detail.reason says why. When detail has retry_after_seconds, the refusal clears on its own: run the command again after that long, or without --no-wait so it asks again itself",
	"agent_template_start_forbidden":                                     "Start it as a member this template admits, or with their API key; check which account you're using with: revyl auth status",
	"agent_template_start_rate_limited":                                  "Run the command again later: your organization has started as many runs of this template as it can for now",
	"agent_template_start_unavailable":                                   "Run the command again later; if Revyl keeps refusing it, contact Revyl support",
	"model_not_offered":                                                  "List the models a run can use with: revyl agent models",
	"reasoning_effort_not_accepted":                                      "Pick one of the model's efforts from: revyl agent models",
	"speed_not_offered":                                                  "Leave out --fast: this model is served at standard speed only, as revyl agent models shows",
	"model_selection_fixed_by_parent_run":                                "Leave out --model, --effort, --fast and --no-fast: a subagent runs on the model, effort and speed of the run that started it, or its template's",
	"agent_prompt_required":                                              "Pass the turn's message with --prompt or --prompt-file",
	"agent_prompt_too_large":                                             "Shorten the prompt to at most 256 KiB of UTF-8",
	"repository_not_connected":                                           "Connect the repository to your Revyl organization, then run the command again",
	"repository_branch_not_found":                                        "Check the repository branch name, or leave out --repository-branch to use the default branch",
	"repository_commit_not_found":                                        "Check the repository commit SHA and run the command again",
	"repository_provider_unavailable":                                    "Try the command again",
	"agent_runs_api_organization_required":                               "Sign in to your Revyl organization or use an API key from it; check which with: revyl auth status",
	"repository_checkout_fixed_for_conversation":                         "Leave out the repository checkout flags on a follow-up; it copies the conversation's checkout",
	"repository_checkout_failed":                                         "Check that the repository is still connected to Revyl, then run it again",
	"idempotency_key_reused_with_different_input":                        "Pass a new --idempotency-key, or send exactly the request that first used this one",
	"invalid_agent_run_cursor":                                           "Pass the next_cursor of the page before unchanged, or leave out --cursor to start from the first page",
	"invalid_resource_cursor":                                            "Pass the next_cursor of the page before unchanged, or leave out --cursor to start from the first page",
	"agent_evidence_not_found":                                           "Check the reference against the screenshot_reference or reference the tool returned",
	"organization_model_provider_connection_write_forbidden":             "Ask an Owner or Admin of your organization to make the change; check which account you're using with: revyl auth status",
	"organization_model_provider_connection_not_found":                   "List your organization's connections with: revyl agent model-provider-connection list",
	"organization_model_provider_connection_changed":                     "Run the command again: it reads the connection as it is now",
	"organization_model_provider_connection_api_key_required":            "Run the command again and enter the API key at the prompt, or pipe it on stdin",
	"organization_model_provider_connection_request_headers_required":    "Pass every header again with --header <name>=<value>, or --header <name> to enter its value at a prompt",
	"organization_model_provider_connection_base_url_refused":            "Pass --base-url an https URL whose host resolves to a public address, such as https://api.anthropic.com/v1, or an empty --base-url \"\" for the provider's own",
	"organization_model_provider_connection_served_agent_models_invalid": "Pass --models all, or a comma-separated list of the provider's agent models from: revyl agent models",
	"organization_model_provider_connection_unavailable":                 "Nothing changed; run the command again shortly",
}

// agentRunsRunE gives an agent runs command its analytics domain and its
// error output: the next step under the error and, with --json, one error
// object on stdout that carries the backend's refusal as it came.
func agentRunsRunE(runE func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: agentRunAnalyticsDomain})
		return agentRunsFailureFor(cmd, runE(cmd, args))
	}
}

// agentRunsFlagError gives a flag the command could not parse the same error
// output, since cobra rejects it before the command runs.
func agentRunsFlagError(cmd *cobra.Command, err error) error {
	return agentRunsFailureFor(cmd, usageErrorf("%v; see: %s --help", err, cmd.CommandPath()))
}

func agentRunsFailureFor(cmd *cobra.Command, err error) error {
	var written *agentRunsOutputWrittenError
	if err == nil || errors.As(err, &written) {
		return err
	}
	text, envelope := describeAgentRunsFailure(err)
	_, billingRefusal := api.AsBillingRefusal(err)
	if agentRunsJSONRequested(cmd) && !billingRefusal {
		_ = writeIndentedJSON(cmd.OutOrStdout(), envelope)
	}
	return &agentRunsFailure{err: err, text: text}
}

func agentRunsJSONRequested(cmd *cobra.Command) bool {
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return true
	}
	return slices.Contains(os.Args[1:], "--json")
}

func describeAgentRunsFailure(err error) (string, map[string]any) {
	envelope := map[string]any{"code": nil, "error": err.Error(), "status_code": nil, "detail": nil, "errors": nil, "next_step": nil}
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		envelope["status_code"] = apiErr.StatusCode
		if apiErr.Code != "" {
			envelope["code"] = apiErr.Code
		}
	}
	var refusal *api.AgentRunsAPIError
	if errors.As(err, &refusal) {
		for key, value := range refusal.Body {
			envelope[key] = value
		}
		envelope["status_code"] = refusal.StatusCode
	}
	var commandErr *agentRunsCommandError
	if errors.As(err, &commandErr) {
		envelope["error"] = commandErr.message
		if commandErr.code != "" {
			envelope["code"] = commandErr.code
		}
	}

	text := err.Error()
	nextStep := agentRunsNextStep(apiErr, commandErr)
	if nextStep != "" {
		envelope["next_step"] = nextStep
		if !strings.Contains(text, nextStep) {
			text += "\n" + nextStep
		}
	}
	return text, envelope
}

func agentRunsNextStep(apiErr *api.APIError, commandErr *agentRunsCommandError) string {
	if commandErr != nil && commandErr.nextStep != "" {
		return commandErr.nextStep
	}
	if apiErr == nil {
		return ""
	}
	switch apiErr.Code {
	case "agent_conversation_busy":
		if active := apiErr.DetailString("active_agent_run_id"); active != "" {
			return fmt.Sprintf("Wait for it with: revyl agent wait %s, then send the turn again. Or stop it with: revyl agent stop %s", active, active)
		}
	case "automation_run_as_user_not_member":
		if automationID := apiErr.DetailString("automation_id"); automationID != "" {
			return fmt.Sprintf("Ask an Owner or Admin to pick another run-as with: revyl automation update %s --run-as <member-email|organization>, then send the turn again", automationID)
		}
	case "agent_run_not_found":
		if strings.Contains(apiErr.Message, "revyl agent ") {
			return ""
		}
	case "organization_model_provider_connection_served_agent_models_invalid":
		if offeredAgentModels := apiErr.DetailStrings("agent_models"); len(offeredAgentModels) > 0 {
			return "Pass --models all, or a comma-separated list of: " + strings.Join(offeredAgentModels, ", ")
		}
	}
	if nextStep, ok := agentRunsNextSteps[apiErr.Code]; ok {
		return nextStep
	}
	return apiErr.Hint
}

// agentRunsRequestError explains a failed request. A server without the agent
// runs routes, and one that keeps them closed to the caller's organization,
// both answer like a path that does not exist: 404 with no code, or 405.
func agentRunsRequestError(action string, err error) error {
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) {
		return analytics.WithSafeDiagnostic(fmt.Errorf("%s: %w", action, err), action+" failed")
	}
	detail := strings.TrimSpace(apiErr.Detail)
	routesMissing := apiErr.StatusCode == http.StatusMethodNotAllowed ||
		(apiErr.StatusCode == http.StatusNotFound && apiErr.Code == "" && (detail == "" || strings.EqualFold(detail, "Not Found")))
	if routesMissing {
		return &agentRunsCommandError{
			message:  fmt.Sprintf("%s: agent runs are not available to your organization on this Revyl server (HTTP %d)", action, apiErr.StatusCode),
			cause:    err,
			nextStep: "Check that you are using the Revyl server and organization you meant with: revyl auth status",
		}
	}
	return analytics.WithSafeDiagnostic(fmt.Errorf("%s: %w", action, err), fmt.Sprintf("%s failed (HTTP %d %s)", action, apiErr.StatusCode, apiErr.Code))
}
