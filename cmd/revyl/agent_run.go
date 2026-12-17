package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
)

const (
	agentRunTemplateInputsMaxBytes = 256 * 1024
	agentRunAskAgainTimeout        = 90 * time.Minute
)

func newAgentRunCommands() []*cobra.Command {
	commands := []*cobra.Command{
		newAgentRunCommand(),
		newAgentWaitCommand(),
		newAgentGetCommand(),
		newAgentListCommand(),
		newAgentStopCommand(),
		newAgentResourcesCommand(),
		newAgentEvidenceCommand(),
		newAgentTemplatesCommand(),
		newAgentModelsCommand(),
	}
	for _, command := range commands {
		command.SetFlagErrorFunc(agentRunsFlagError)
	}
	return commands
}

func newAgentRunCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "run",
		Short: "Start an agent run and wait for it",
		Long: `Start a turn of Revyl's agent and wait for it to end. Without
--conversation-id it starts a new conversation; with one it adds a follow-up
turn to it.

A run with no template needs a prompt, and so does a follow-up. A template can
write the first turn's message from its inputs; a prompt you send with it is
direction on top of the template's task. 'revyl agent templates --json' has
each template's input schema. The proof template proves a change on a device: give it a
pull or merge request with --input pull_or_merge_request_url=<url>, an exact
build with --input build_id=<build-id>, or an app's current build with
--input app=<app-id>, and the change in --prompt-file. The run completes
whatever the proof found; its verdict is agent_run_output.change_verdict in
--json.

--model, --effort and --fast or --no-fast choose the turn's model, how hard it
reasons and whether its provider serves it fast;
'revyl agent models' lists what each model offers. A turn that leaves one out
keeps its conversation's previous turn's, else takes your organization's
default, else the model's. They apply only to a run the command starts: a run
that already existed, which the command returns instead, keeps its own. A
subagent can't set them: it runs on the model, effort and speed of the run that
started it or, started on a template, on what a new conversation on that
template would take.

The new run's IDs go to stderr as soon as Revyl accepts it. Waiting, stdout has
only the agent's final message, or the run object with --json. With --no-wait,
stdout has the run's ID, or the run object with --json.

A retry with the same --idempotency-key and the same request returns the run
Revyl already accepted instead of starting another. A template may answer a
start with a run already going instead, which records no key, so a retry of
that start asks the template again. The CLI makes up a key when you leave it out
and reuses it only for the command's own retries, after a network failure or a
refusal, so running the command again starts a new run.

Waiting, a refusal that clears on its own, which carries
detail.retry_after_seconds, is asked again with the same request and key after
that long, with each refusal's sentence on stderr, until --wait-timeout runs
out, or 90 minutes after the first request without it. A refusal still standing
then ends the command with exit 1. With --no-wait a refusal returns at once.

Ctrl-C stops waiting and leaves the run going; stop a run with
'revyl agent stop <agent-run-id>'.

Exit codes when it waits:
  0    the run completed
  1    the command failed or Revyl refused the start, for example a busy conversation
  2    the run was stopped
  3    the run failed
  124  --wait-timeout passed first; the run keeps going
  130  interrupted; the run keeps going`,
		Example: `  revyl agent run --prompt "Which tests failed on last night's staging build, and why?"
  revyl agent run --prompt-file prompt.md --json
  revyl agent run --model claude-opus-5-5 --effort high --fast --prompt "Why did checkout fail on Android last night?"
  revyl agent run --template proof --input build_id=<build-id> --prompt-file prompt.md --json
  git diff | revyl agent run --prompt-file - --no-wait
  revyl agent run --repository-url https://github.com/acme/notes --repository-branch fix/note-title --prompt "Why does the note title test fail on this branch?"
  revyl agent run --conversation-id <agent-conversation-id> --prompt "Now check it on iOS."`,
		RunE: agentRunsRunE(runAgentRun),
	}
	flags := command.Flags()
	flags.String("prompt", "", "The turn's message, at most 256 KiB of UTF-8")
	flags.String("prompt-file", "", "Read the turn's message from this file, or from stdin with -")
	flags.String("conversation-id", "", "Add a follow-up turn to this agent conversation")
	flags.String("template", "", "Start the new conversation on this agent template, such as proof; 'revyl agent templates' lists them")
	flags.StringArray("input", nil, "A template input as key=value; repeat for more")
	flags.String("inputs-file", "", "Template inputs as one JSON object, from this file or stdin with -; --input wins for a key both set")
	flags.String("repository-url", "", "Clones this repository into the sandbox before the agent starts, for example https://github.com/acme/notes. It must be a repository the organization connected to Revyl. Accepted only when a conversation starts, and not with a template that picks its own checkout, such as proof.")
	flags.String("repository-branch", "", "Checks out this branch's newest commit, resolved once when Revyl accepts the run. A branch name such as fix/note-title. Needs --repository-url. With neither this nor --repository-commit-sha, the repository's default branch.")
	flags.String("repository-commit-sha", "", "Checks out exactly this commit, 40 hex characters. Needs --repository-url, and can't be combined with --repository-branch.")
	flags.String("model", "", "Run the turn on this model, one that 'revyl agent models' lists, for example claude-opus-5-5 (default: the conversation's previous turn's model, else your organization's default, else Revyl's); a run that already existed keeps its own")
	flags.String("effort", "", "How hard the model reasons on the turn, one of its efforts in 'revyl agent models', for example high (default: the previous turn's effort, else your organization's default, when the model accepts it, else the model's default)")
	flags.Bool("fast", false, "Have the model's provider serve the turn fast, using 2x compute credits, on a model 'revyl agent models' shows offers it; --fast=false serves it at standard speed, as --no-fast does (default: the previous turn's speed, else your organization's default, when the model offers it, else standard)")
	flags.Bool("no-fast", false, "Serve the turn at standard speed")
	flags.Duration("max-duration", 0, "End the run after this long, for example 45m; it can only shorten the template's limit or, for a subagent, the limit of the run that started it")
	flags.String("idempotency-key", "", "Makes a retry safe: the same key and request return the run already accepted; the command's own retries use it too (default: a key made up for this command)")
	flags.Bool("no-wait", false, "Return as soon as Revyl accepts the run, or with its refusal without asking again")
	command.MarkFlagsMutuallyExclusive("fast", "no-fast")
	flags.Duration("wait-timeout", 0, "Stop waiting after this long, counted from the first request, and exit 124, cutting off a read still going, or exit 1 if Revyl still refuses the start; the first read and the one when it runs out get up to 30s, so 0s checks once, and the run keeps going (default: until it ends, or 110m inside an agent sandbox, and a refused start is asked again for up to 90m)")
	return command
}

func runAgentRun(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return usageErrorf("revyl agent run takes no arguments; pass the message with --prompt or --prompt-file")
	}
	request, err := readAgentRunCreateRequest(cmd)
	if err != nil {
		return err
	}
	idempotencyKey, _ := cmd.Flags().GetString("idempotency-key")
	keyGiven := cmd.Flags().Changed("idempotency-key")
	if keyGiven && strings.TrimSpace(idempotencyKey) == "" {
		return usageErrorf("--idempotency-key can't be empty")
	}
	if !keyGiven {
		idempotencyKey = uuid.NewString()
	}
	noWait, _ := cmd.Flags().GetBool("no-wait")
	if noWait && cmd.Flags().Changed("wait-timeout") {
		return usageErrorf("--wait-timeout has no effect with --no-wait; pass one of them")
	}
	waitLimit, err := readAgentRunWaitLimit(cmd)
	if err != nil {
		return err
	}
	waitTimeoutGiven := cmd.Flags().Changed("wait-timeout")
	jsonOutput, _ := cmd.Flags().GetBool("json")
	client, err := agentRunsClient(cmd)
	if err != nil {
		return err
	}
	progress := agentRunsProgressWriter(cmd)
	if noWait && jsonOutput {
		progress = io.Discard
	}

	ctx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	firstRequestAt := time.Now()
	deadline := waitLimit.deadlineFrom(firstRequestAt)
	askAgainUntil := firstRequestAt.Add(agentRunAskAgainTimeout)
	if waitTimeoutGiven {
		askAgainUntil = deadline
	}
	run, replayed, err := client.CreateAgentRun(ctx, request, idempotencyKey, "", time.Time{})
	for !noWait && err != nil && ctx.Err() == nil {
		retryAfter, clearsOnItsOwn := api.AgentRunStartRetryAfter(err)
		if !clearsOnItsOwn {
			break
		}
		if time.Now().Add(retryAfter).After(askAgainUntil) {
			return agentRunAskingAgainEndedError(err, retryAfter, waitTimeoutGiven)
		}
		fmt.Fprintf(progress, "%s Asking again in %.0fs.\n", agentRunRefusalSentence(err), retryAfter.Seconds())
		select {
		case <-ctx.Done():
			completion := analytics.CommandCompletion{Domain: agentRunAnalyticsDomain, DomainStatus: string(agentRunsWaitInterrupted), ExitCode: agentRunExitInterrupted}
			interrupted := &agentRunsCommandError{
				message:  fmt.Sprintf("start agent run: interrupted while waiting to ask again; Revyl's last answer: %v", err),
				cause:    analytics.WithSafeDiagnostic(err, "start agent run interrupted while waiting to ask again"),
				nextStep: "No run was started; run the command again to ask again",
			}
			return &commandExitError{code: agentRunExitInterrupted, err: analytics.CompletedWithExitCode(interrupted, completion)}
		case <-time.After(retryAfter):
		}
		if !time.Now().Before(askAgainUntil) {
			return agentRunAskingAgainEndedError(err, 0, waitTimeoutGiven)
		}
		run, replayed, err = client.CreateAgentRun(ctx, request, idempotencyKey, "", askAgainUntil)
	}
	if err != nil && ctx.Err() != nil {
		completion := analytics.CommandCompletion{Domain: agentRunAnalyticsDomain, DomainStatus: string(agentRunsWaitInterrupted), ExitCode: agentRunExitInterrupted}
		interrupted := agentRunCreateError(errors.New("interrupted before Revyl answered"), idempotencyKey, keyGiven)
		return &commandExitError{code: agentRunExitInterrupted, err: analytics.CompletedWithExitCode(interrupted, completion)}
	}
	if err != nil && agentRunModelChoiceUnsupported(err) {
		retry := "run the command again with the same --idempotency-key"
		if !keyGiven {
			retry = "run the command again with --idempotency-key " + idempotencyKey
		}
		return &agentRunsCommandError{
			message:  "start agent run: this Revyl server can't choose a turn's model, effort or speed yet",
			cause:    err,
			nextStep: "Leave out --model, --effort, --fast and --no-fast and " + retry + ". The turn runs on the server's default model, and if an earlier attempt already started the run, Revyl refuses the key instead of starting a second one",
		}
	}
	if err != nil {
		return agentRunCreateError(err, idempotencyKey, keyGiven)
	}
	agentRunID := run.AgentRunId.String()
	if replayed {
		fmt.Fprintf(progress, "Agent run %s already existed, in conversation %s.\n", agentRunID, run.AgentConversationId)
	} else {
		fmt.Fprintf(progress, "Agent run %s started in conversation %s.\n", agentRunID, run.AgentConversationId)
	}
	if runURL := stringValue(run.AgentRunUrl); runURL != "" {
		fmt.Fprintf(progress, "URL: %s\n", runURL)
	}
	printAgentRunRepository(progress, run)

	if noWait {
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
			Domain:       agentRunAnalyticsDomain,
			DomainStatus: "accepted",
			Properties:   map[string]interface{}{"entity_id": agentRunID},
		})
		if jsonOutput {
			return writeIndentedJSON(cmd.OutOrStdout(), run)
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), agentRunID)
		return err
	}

	output := agentRunsWaitOutput{AgentRuns: []api.AgentRunObject{*run}, AgentResources: []api.AgentResourceRow{}}
	reattach := "revyl agent wait " + agentRunID
	end := agentRunsWaitInterrupted
	var readErr error
	if ctx.Err() == nil {
		output, end, readErr = waitForAgentRuns(ctx, output, readAgentRunsByID(client, []string{agentRunID}), agentRunsWaitOptions{
			deadline:  deadline,
			reattach:  reattach,
			readFirst: true,
			progress:  progress,
		})
	}
	waited := output.AgentRuns[0]
	if end == agentRunsWaitFinished && waited.AgentRunStatus == api.AgentRunAgentRunStatusCompleted {
		fmt.Fprintf(progress, "Agent run %s completed.\n", agentRunID)
	}
	return finishAgentRunsWait(cmd, output, end, readErr, reattach, agentRunID, func() error {
		if jsonOutput {
			return writeIndentedJSON(cmd.OutOrStdout(), waited)
		}
		message := stringValue(waited.FinalMessage)
		if message == "" {
			return nil
		}
		if !strings.HasSuffix(message, "\n") {
			message += "\n"
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), message)
		return err
	})
}

func readAgentRunCreateRequest(cmd *cobra.Command) (*api.AgentRunCreateRequest, error) {
	flags := cmd.Flags()
	request := &api.AgentRunCreateRequest{}
	if flags.Changed("conversation-id") && (flags.Changed("repository-url") || flags.Changed("repository-branch") || flags.Changed("repository-commit-sha")) {
		return nil, usageErrorf("--repository-url, --repository-branch and --repository-commit-sha can't be used with --conversation-id; a follow-up copies the conversation's checkout")
	}
	if flags.Changed("repository-branch") && flags.Changed("repository-commit-sha") {
		return nil, usageErrorf("--repository-branch and --repository-commit-sha can't be used together")
	}
	if flags.Changed("repository-branch") && !flags.Changed("repository-url") {
		return nil, usageErrorf("--repository-branch requires --repository-url")
	}
	if flags.Changed("repository-commit-sha") && !flags.Changed("repository-url") {
		return nil, usageErrorf("--repository-commit-sha requires --repository-url")
	}
	if flags.Changed("repository-url") {
		repositoryURL, _ := flags.GetString("repository-url")
		if length := len([]rune(repositoryURL)); length < 1 || length > 2048 {
			return nil, usageErrorf("--repository-url must be 1 to 2048 characters")
		}
		request.RepositoryUrl = &repositoryURL
	}
	if flags.Changed("repository-branch") {
		repositoryBranch, _ := flags.GetString("repository-branch")
		if length := len([]rune(repositoryBranch)); length < 1 || length > 255 {
			return nil, usageErrorf("--repository-branch must be 1 to 255 characters")
		}
		request.RepositoryBranch = &repositoryBranch
	}
	if flags.Changed("repository-commit-sha") {
		repositoryCommitSHA, _ := flags.GetString("repository-commit-sha")
		if !isLowerHexSHA(repositoryCommitSHA) {
			return nil, usageErrorf("--repository-commit-sha must be exactly 40 lowercase hexadecimal characters")
		}
		request.RepositoryCommitSha = &repositoryCommitSHA
	}
	inline, fromFile := flags.Changed("prompt"), flags.Changed("prompt-file")
	if inline && fromFile {
		return nil, usageErrorf("pass at most one of --prompt and --prompt-file")
	}
	if inline || fromFile {
		prompt, err := readPromptFlag(cmd, inline, func() error {
			return &agentRunsCommandError{
				message: fmt.Sprintf("prompt exceeds %d bytes of UTF-8", agentProofPromptMaxBytes),
				code:    "agent_prompt_too_large",
				cause:   usageErrorf("prompt too large"),
			}
		})
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(prompt) == "" {
			return nil, usageErrorf("prompt cannot be empty; pass the turn's message with --prompt or --prompt-file")
		}
		request.Prompt = &prompt
	}
	if flags.Changed("conversation-id") {
		value, _ := flags.GetString("conversation-id")
		conversationID, err := uuid.Parse(strings.TrimSpace(value))
		if err != nil {
			return nil, usageErrorf("--conversation-id must be an agent conversation ID (a UUID), the agent_conversation_id of a run")
		}
		request.AgentConversationId = &conversationID
	}
	if flags.Changed("template") {
		templateName, _ := flags.GetString("template")
		request.AgentTemplateName = &templateName
	}
	if flags.Changed("model") {
		model, _ := flags.GetString("model")
		if strings.TrimSpace(model) == "" {
			return nil, usageErrorf("--model can't be empty; list the models with: revyl agent models")
		}
		request.Model = &model
	}
	if flags.Changed("effort") {
		effort, _ := flags.GetString("effort")
		if strings.TrimSpace(effort) == "" {
			return nil, usageErrorf("--effort can't be empty; list each model's efforts with: revyl agent models")
		}
		reasoningEffort := api.AgentRunCreateRequestReasoningEffort(effort)
		request.ReasoningEffort = &reasoningEffort
	}
	if flags.Changed("fast") {
		speed := api.AgentRunCreateRequestSpeedStandard
		if fast, _ := flags.GetBool("fast"); fast {
			speed = api.AgentRunCreateRequestSpeedFast
		}
		request.Speed = &speed
	}
	if flags.Changed("no-fast") {
		if noFast, _ := flags.GetBool("no-fast"); !noFast {
			return nil, usageErrorf("--no-fast=false is ambiguous; pass --fast to serve the turn fast, --no-fast for standard speed, or neither to keep the previous turn's speed")
		}
		speed := api.AgentRunCreateRequestSpeedStandard
		request.Speed = &speed
	}
	inputs, err := readAgentRunTemplateInputs(cmd)
	if err != nil {
		return nil, err
	}
	request.AgentTemplateInputs = inputs
	if flags.Changed("max-duration") {
		maxDuration, _ := flags.GetDuration("max-duration")
		seconds := int(maxDuration.Seconds())
		request.MaxDurationSeconds = &seconds
	}
	return request, nil
}

// agentRunModelChoiceUnsupported reports a server from before a turn could
// choose its model, which refuses the model, reasoning_effort and speed fields
// as unknown.
func agentRunModelChoiceUnsupported(err error) bool {
	var refusal *api.AgentRunsAPIError
	if !errors.As(err, &refusal) || refusal.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	var fieldErrors []struct {
		Field string `json:"field"`
		Type  string `json:"type"`
	}
	_ = json.Unmarshal(refusal.Body["errors"], &fieldErrors)
	for _, fieldError := range fieldErrors {
		if fieldError.Type == "extra_forbidden" && (fieldError.Field == "body.model" || fieldError.Field == "body.reasoning_effort" || fieldError.Field == "body.speed") {
			return true
		}
	}
	return false
}

func isLowerHexSHA(value string) bool {
	if len(value) != 40 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func readAgentRunTemplateInputs(cmd *cobra.Command) (*map[string]api.JsonValue, error) {
	pairs, _ := cmd.Flags().GetStringArray("input")
	fromFile := cmd.Flags().Changed("inputs-file")
	if len(pairs) == 0 && !fromFile {
		return nil, nil
	}
	inputs := map[string]api.JsonValue{}
	if fromFile {
		path, _ := cmd.Flags().GetString("inputs-file")
		if path == "-" && cmd.Flags().Changed("prompt-file") {
			if promptPath, _ := cmd.Flags().GetString("prompt-file"); promptPath == "-" {
				return nil, usageErrorf("--prompt-file and --inputs-file can't both read stdin")
			}
		}
		data, err := readLimitedInput(cmd, path, agentRunTemplateInputsMaxBytes+1)
		if err != nil {
			return nil, usageErrorf("read --inputs-file: %v; check that the file exists and is readable", err)
		}
		if len(data) > agentRunTemplateInputsMaxBytes {
			return nil, &agentRunsCommandError{
				message: fmt.Sprintf("--inputs-file is over %d bytes", agentRunTemplateInputsMaxBytes),
				code:    "agent_template_inputs_too_large",
				cause:   usageErrorf("template inputs too large"),
			}
		}
		if err := json.Unmarshal(data, &inputs); err != nil || inputs == nil {
			return nil, usageErrorf("--inputs-file must hold one JSON object, such as {\"pull_request_url\": \"...\"}")
		}
	}
	for _, pair := range pairs {
		key, value, found := strings.Cut(pair, "=")
		if !found || strings.TrimSpace(key) == "" {
			return nil, usageErrorf("--input takes key=value, such as --input pull_request_url=https://...")
		}
		inputs[key] = value
	}
	return &inputs, nil
}

// agentRunCreateError explains a start that has no run to show. A failure
// whose answer doesn't prove the run wasn't started may still have started it,
// and the same idempotency key gets that run back without starting another.
func agentRunCreateError(err error, idempotencyKey string, keyGiven bool) error {
	if api.AgentRunNotStarted(err) {
		return agentRunsRequestError("start agent run", err)
	}
	retry := "run the command again with the same --idempotency-key"
	if !keyGiven {
		retry = "run the command again with --idempotency-key " + idempotencyKey
	}
	return &agentRunsCommandError{
		message:  fmt.Sprintf("start agent run: %v", err),
		cause:    analytics.WithSafeDiagnostic(err, "start agent run failed"),
		nextStep: "Revyl may have accepted the run anyway. To get it without starting a second one, " + retry,
	}
}

// agentRunRefusalSentence is a refused start's sentence, which says why
// Revyl hasn't started the run yet.
func agentRunRefusalSentence(err error) string {
	var refusal *api.AgentRunsAPIError
	if errors.As(err, &refusal) && refusal.Message != "" {
		return refusal.Message
	}
	return err.Error()
}

// agentRunAskingAgainEndedError ends a waiting start that Revyl still refused
// when asking again would come too late.
func agentRunAskingAgainEndedError(err error, retryAfter time.Duration, waitTimeoutGiven bool) error {
	limit := "90 minutes from the first request"
	nextStep := "Run the command again to keep asking"
	if waitTimeoutGiven {
		limit = "--wait-timeout"
		nextStep += ", with a longer --wait-timeout"
	}
	diagnostic := "start agent run refused until the wait ran out"
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		diagnostic = fmt.Sprintf("%s (HTTP %d %s)", diagnostic, apiErr.StatusCode, apiErr.Code)
	}
	askingAgain := fmt.Sprintf("in %.0fs", retryAfter.Seconds())
	if retryAfter <= 0 {
		askingAgain = "now"
	}
	return &agentRunsCommandError{
		message:  fmt.Sprintf("start agent run: %v\nAsking again %s would pass %s, so the wait ends with no run started", err, askingAgain, limit),
		cause:    analytics.WithSafeDiagnostic(err, diagnostic),
		nextStep: nextStep,
	}
}

func agentRunsClient(cmd *cobra.Command) (*api.Client, error) {
	apiKey, err := getAPIKey()
	if err != nil {
		return nil, &agentRunsCommandError{message: "not authenticated", cause: err, nextStep: notSignedInNextStep(cmd.Context(), err)}
	}
	devMode, _ := cmd.Flags().GetBool("dev")
	return api.NewClientWithDevMode(apiKey, devMode), nil
}

func parseAgentRunsID(value, name string) (string, error) {
	id, err := uuid.Parse(strings.TrimSpace(value))
	if err != nil {
		return "", usageErrorf("invalid %s: expected a UUID", name)
	}
	return id.String(), nil
}
