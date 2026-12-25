package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/tidwall/gjson"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/ui"
)

const (
	automationAnalyticsDomain        = "automation"
	automationTriggerAnalyticsDomain = "automation_trigger"
	automationRunAnalyticsDomain     = "automation_run"

	automationActionTypeRunTest  = "run_test"
	automationActionTypeRunAgent = "run_agent"
	automationRunAsOrganization  = "organization_runtime_principal"
	automationPromptMaxChars     = 32000
	automationTagNameMaxChars    = 100
	automationMaxTags            = 64
	automationListDefaultLimit   = 25
	automationListMaxLimit       = 100

	automationUnsupportedServerMessage = "this Revyl server doesn't have Automations yet: it answers /api/v1/automations with no such route. Point the CLI at a server that has them, or try again once Automations reaches yours"
)

func newAutomationCommand() *cobra.Command {
	automation := &cobra.Command{
		Use:   "automation",
		Short: "Create automations, add their triggers, and start and follow their runs",
		Long: `Create automations, add their triggers, and start and follow their runs.

An automation takes one action each time it runs (run_test starts a test,
run_agent starts Revyl's agent on a prompt), and a run starts whenever one of
its triggers fires: by hand, on a schedule, on a POST to its incoming webhook
URL, when a GitHub pull request is opened or merged, or on a Slack message,
reaction or new public channel. Every automation has a manual trigger, so it
can run right away.

An automation is addressed by its name, which is unique in your organization,
or by its ID. A trigger and a run are addressed by their ID.`,
		Example: `  # Create an automation that runs a test, then give it a weekday schedule
  revyl automation create --name nightly-smoke --action-type run_test --test login-flow
  revyl automation trigger add nightly-smoke --trigger-type schedule --cron "0 9 * * 1-5" --timezone America/Los_Angeles

  # Start a run now and block until it ends
  revyl automation run start nightly-smoke

  # Keep an automation in Git and apply it from CI
  revyl automation get nightly-smoke --json > nightly-smoke.json
  revyl automation apply nightly-smoke.json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	create := &cobra.Command{
		Use:   "create",
		Short: "Create an automation with its action",
		Long: `Create an automation: a name and the one action each run takes.

It comes with its manual trigger, so it can run right away with
'revyl automation run start'. Add its other triggers with
'revyl automation trigger add', or create it with all of them in one step with
'revyl automation apply'.

run_test starts the test --test names. run_agent starts one agent run on a new
conversation each time, on --prompt followed by the trigger's event as JSON.
Choose a model from 'revyl agent models' with --model, or leave it at the default.
--repository-url checks out a connected repository for schedule, webhook,
Slack and manual runs. A pull request run checks out its own commit. --run-as says
whom each run acts as, you by default: Owners pick anyone or the organization,
Admins the organization or anyone who isn't an Owner, and other members only
themselves.

With --no-enable the automation starts off, so only a manual run starts it until
'revyl automation enable'.

Each --tag puts one of your organization's tags on it, the same tags tests use.
A name your organization doesn't have creates that tag; repeat for several.`,
		Example: `  revyl automation create --name nightly-smoke --action-type run_test --test login-flow
  revyl automation create --name checkout-canary --action-type run_test --test <test-id> --description "Checkout on every merge" --no-enable --json
  revyl automation create --name checkout-triage --action-type run_agent --prompt "Run the checkout tests against the latest staging build and summarize anything that broke." --repository-url https://github.com/acme/shop --repository-branch main
  revyl automation create --name nightly-triage --action-type run_agent --prompt-file triage.md --run-as organization`,
		Args: cobra.NoArgs,
		RunE: runAutomationCreate,
	}
	create.Flags().String("name", "", "The automation's name: 1 to 120 characters, unique in your organization")
	create.Flags().String("action-type", "", "The action each run takes: run_test, which starts the test --test names, or run_agent, which starts the agent on --prompt")
	create.Flags().String("test", "", "With --action-type run_test, the test each run starts: its name or ID")
	create.Flags().String("prompt", "", "With --action-type run_agent, what the agent does on every run: 1 to 32,000 characters")
	create.Flags().String("prompt-file", "", "With --action-type run_agent, read the prompt from a file, or - for stdin")
	create.Flags().String("model", "", "With --action-type run_agent, a model ID from 'revyl agent models'; defaults to your organization's model, then Revyl's")
	create.Flags().String("repository-url", "", "With --action-type run_agent, a connected repository that schedule, webhook, Slack and manual runs check out; a pull request run checks out its own")
	create.Flags().String("repository-branch", "", "With --repository-url, the branch whose newest commit each run checks out; defaults to the default branch")
	create.Flags().String("run-as", "", "With --action-type run_agent, whom each run acts as: a member's email, a user ID, or organization; defaults to you")
	create.Flags().String("description", "", "What the automation is for")
	create.Flags().StringArray("tag", nil, "Put this tag on it; a new name creates the tag in your organization; repeat for several")
	create.Flags().Bool("no-enable", false, "Create it off, so only a manual run starts it until 'revyl automation enable'")
	create.MarkFlagsMutuallyExclusive("prompt", "prompt-file")
	_ = create.MarkFlagRequired("name")
	_ = create.MarkFlagRequired("action-type")

	get := &cobra.Command{
		Use:   "get <automation-name|id>",
		Short: "Read one automation, with its triggers and last run",
		Long: `Read one automation: whether it's on or pinned, its tags, its action, its last
run and each trigger's ID, type, event, conditions, settings and next fire time.

With --json, stdout is the automation object, in the shape
'revyl automation apply' takes back.`,
		Example: `  revyl automation get nightly-smoke
  revyl automation get nightly-smoke --json > nightly-smoke.json`,
		Args: cobra.ExactArgs(1),
		RunE: runAutomationGet,
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "List automations, pinned first, then newest first",
		Long: `List your organization's automations, pinned first, then newest first.

Use --trigger-type to select a source and --trigger-event to narrow it.
Every filter applies before the page is cut, so a page holds up to --limit
matching automations. When there are more, the command prints the cursor that
reads the next page.`,
		Example: `  revyl automation list
  revyl automation list --only-pinned --tag smoke --tag nightly
  revyl automation list --only-enabled --trigger-type github --trigger-event pull_request_opened
  revyl automation list --search smoke --limit 50 --json`,
		Args: cobra.NoArgs,
		RunE: runAutomationList,
	}
	list.Flags().String("search", "", "Only automations whose name contains this text")
	list.Flags().Bool("only-enabled", false, "Only the automations that are on")
	list.Flags().Bool("only-disabled", false, "Only the automations that are off")
	list.Flags().Bool("only-pinned", false, "Only pinned automations")
	list.Flags().StringArray("tag", nil, "Only automations with any of these tags, matched in any case; repeat for several")
	list.Flags().StringArray("trigger-type", nil, "Only automations with a trigger of this type, e.g. github; repeat for any of several")
	list.Flags().StringArray("trigger-event", nil, "Narrow triggers by event, e.g. pull_request_opened; repeat for any of several")
	list.Flags().Int("limit", automationListDefaultLimit, "Page size, 1 to 100")
	list.Flags().String("cursor", "", "The next_cursor from the previous page")
	list.MarkFlagsMutuallyExclusive("only-enabled", "only-disabled")

	update := &cobra.Command{
		Use:   "update <automation-name|id>",
		Short: "Change an automation's name, description, action or tags",
		Long: `Change an automation's name, description, action or tags. Only the values you pass
change.

Runs that already exist keep the action they were created with. An empty
--description clears it. --action-type with --test or a prompt replaces the
action, written as in 'revyl automation create'. On a run_agent automation each
of --prompt, --prompt-file, --model, --repository-url, --repository-branch,
--no-repository and --run-as changes only its own field, and --run-as follows
the same rule as on create.

--add-tag puts a tag on it, creating the tag if your organization doesn't have
that name. --remove-tag takes it off without deleting the tag. Both match names
in any case and can be repeated; a name in both is removed.`,
		Example: `  revyl automation update nightly-smoke --name morning-smoke
  revyl automation update nightly-smoke --description ""
  revyl automation update nightly-smoke --add-tag smoke --remove-tag nightly
  revyl automation update nightly-smoke --action-type run_test --test checkout-flow --json
  revyl automation update checkout-triage --run-as organization`,
		Args: cobra.ExactArgs(1),
		RunE: runAutomationUpdate,
	}
	update.Flags().String("name", "", "The automation's new name: 1 to 120 characters, unique in your organization")
	update.Flags().String("description", "", "The new description; an empty string clears it")
	update.Flags().StringArray("add-tag", nil, "Put this tag on it, creating the tag if your organization has none by that name; repeat for several")
	update.Flags().StringArray("remove-tag", nil, "Take this tag off; the tag itself stays; repeat for several")
	update.Flags().String("action-type", "", "Replace the action: run_test, with the test --test names, or run_agent, with a prompt")
	update.Flags().String("test", "", "With --action-type run_test, the test each new run starts: its name or ID")
	update.Flags().String("prompt", "", "On a run_agent automation, what the agent does on every run: 1 to 32,000 characters")
	update.Flags().String("prompt-file", "", "On a run_agent automation, read the prompt from a file, or - for stdin")
	update.Flags().String("model", "", "On a run_agent automation, a model ID from 'revyl agent models', or default to follow your organization's default again")
	update.Flags().String("repository-url", "", "On a run_agent automation, a connected repository that schedule, webhook, Slack and manual runs check out")
	update.Flags().String("repository-branch", "", "On a run_agent automation, the branch whose newest commit each run checks out")
	update.Flags().Bool("no-repository", false, "On a run_agent automation, check out nothing for schedule, webhook, Slack and manual runs")
	update.Flags().String("run-as", "", "On a run_agent automation, whom new runs act as: a member's email, a user ID, or organization")
	update.MarkFlagsMutuallyExclusive("prompt", "prompt-file")
	update.MarkFlagsMutuallyExclusive("repository-url", "no-repository")

	enable := &cobra.Command{
		Use:   "enable <automation-name|id>",
		Short: "Turn an automation on",
		Long: `Turn an automation on, so its triggers start runs again.

Its schedules count from now, so nothing fires for the time it was off.`,
		Example: "  revyl automation enable nightly-smoke",
		Args:    cobra.ExactArgs(1),
		RunE:    func(cmd *cobra.Command, args []string) error { return runAutomationSetEnabled(cmd, args[0], true) },
	}

	disable := &cobra.Command{
		Use:   "disable <automation-name|id>",
		Short: "Turn an automation off",
		Long: `Turn an automation off: its triggers stop starting runs, its incoming webhook
URLs answer 404, and its collecting and queued runs are cancelled.

Starting a run by hand still works.`,
		Example: "  revyl automation disable nightly-smoke",
		Args:    cobra.ExactArgs(1),
		RunE:    func(cmd *cobra.Command, args []string) error { return runAutomationSetEnabled(cmd, args[0], false) },
	}

	pin := &cobra.Command{
		Use:     "pin <automation-name|id>",
		Short:   "Pin an automation for everyone in the organization",
		Long:    "Pin an automation for everyone in the organization. Pinned automations list first. Pinning an already pinned automation changes nothing.",
		Example: "  revyl automation pin nightly-smoke",
		Args:    cobra.ExactArgs(1),
		RunE:    func(cmd *cobra.Command, args []string) error { return runAutomationSetPinned(cmd, args[0], true) },
	}
	unpin := &cobra.Command{
		Use:     "unpin <automation-name|id>",
		Short:   "Unpin an automation for everyone in the organization",
		Long:    "Unpin an automation for everyone in the organization. Unpinning an automation that isn't pinned changes nothing.",
		Example: "  revyl automation unpin nightly-smoke",
		Args:    cobra.ExactArgs(1),
		RunE:    func(cmd *cobra.Command, args []string) error { return runAutomationSetPinned(cmd, args[0], false) },
	}

	deleteCommand := &cobra.Command{
		Use:   "delete <automation-name|id>",
		Short: "Delete an automation",
		Long: `Delete an automation. Its triggers stop, its collecting and queued runs are
cancelled, and its name is free to use again.

It asks for confirmation first. --yes skips the question, and is required when
no terminal is attached.`,
		Example: `  revyl automation delete nightly-smoke
  revyl automation delete nightly-smoke --yes`,
		Args: cobra.ExactArgs(1),
		RunE: runAutomationDelete,
	}
	deleteCommand.Flags().Bool("yes", false, "Skip the confirmation; required when no terminal is attached")

	automation.AddCommand(
		create,
		get,
		list,
		update,
		enable,
		disable,
		pin,
		unpin,
		deleteCommand,
		newAutomationApplyCommand(),
		newAutomationTriggerCommand(),
		newAutomationRunCommand(),
		newAutomationTriggerTypesCommand(),
		newAutomationActionTypesCommand(),
	)
	recordAnalyticsDomainBeforeEachRun(automation, automationAnalyticsDomain)
	return automation
}

// recordAnalyticsDomainBeforeEachRun makes each command in the group report
// its analytics domain, reads included; a write adds its outcome as it ends.
func recordAnalyticsDomainBeforeEachRun(group *cobra.Command, domain string) {
	for _, command := range group.Commands() {
		if command.HasSubCommands() || command.RunE == nil {
			continue
		}
		command.PreRun = func(cmd *cobra.Command, args []string) {
			analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: domain})
		}
	}
}

// automationProgress is where progress and hints go: stderr, and nowhere at all
// with --json or --quiet, so machine-readable output is never mixed with text.
func automationProgress(cmd *cobra.Command) io.Writer {
	quiet, _ := cmd.Flags().GetBool("quiet")
	if quiet || commandJSONRequested(cmd) {
		return io.Discard
	}
	return cmd.ErrOrStderr()
}

func writeAutomationJSON(cmd *cobra.Command, value any) error {
	encoder := json.NewEncoder(rawCommandStdout(cmd))
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

// recordAutomationOutcome adds the command's bounded outcome to its one
// terminal analytics event. entityID is recorded only when the server issued
// it in this command, never when the caller typed it.
func recordAutomationOutcome(cmd *cobra.Command, domain, status, entityID string) {
	completion := analytics.CommandCompletion{Domain: domain, DomainStatus: status}
	if entityID != "" {
		completion.Properties = map[string]interface{}{"entity_id": entityID}
	}
	analytics.SetCommandCompletion(cmd.Context(), completion)
}

// automationRoutesMissing reports a server that predates Automations: it
// answers 404 with the framework's generic body, or 405 for a path it serves
// with other methods. Every Automations 404 for a missing resource names it.
func automationRoutesMissing(apiErr *api.APIError) bool {
	switch apiErr.StatusCode {
	case http.StatusMethodNotAllowed:
		return true
	case http.StatusNotFound:
		detail := strings.TrimSpace(apiErr.Detail)
		return detail == "" || strings.EqualFold(detail, "Not Found")
	default:
		return false
	}
}

func isAutomationResourceNotFound(err error) bool {
	var apiErr *api.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound && !automationRoutesMissing(apiErr)
}

// automationRequestError is the error a command exits with after a failed
// Automations request. It tells a server without Automations' routes apart
// from every other failure.
func automationRequestError(cmd *cobra.Command, domain, action string, err error) error {
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.Code
		if detailCode := apiErr.DetailString("code"); detailCode != "" {
			code = detailCode
		}
		switch {
		case automationRoutesMissing(apiErr):
			recordAutomationOutcome(cmd, domain, "unsupported_server", "")
			switch action {
			case "pin automation", "unpin automation":
				return usageErrorf("this Revyl server doesn't support pinning yet; try again after it updates")
			case "update automation tags":
				return usageErrorf("this Revyl server doesn't support tags yet; try again after it updates")
			}
			return usageErrorf("%s", automationUnsupportedServerMessage)
		case code == "automation_run_as_not_allowed":
			return usageErrorf("you aren't allowed to choose that automation run-as; use yourself or a member the organization lets you select")
		case code == "automation_edit_forbidden":
			return usageErrorf("you aren't allowed to edit this automation because it runs as another member; ask %s to change it", whoCanEditAutomation(apiErr))
		case code == "agent_runs_api_not_enabled":
			return usageErrorf("the agent isn't turned on for this organization; ask Revyl support to turn it on")
		case code == "automation_run_as_required":
			return usageErrorf("a run_agent automation replacement must include run_as_principal_kind and run_as_user_id, or apply a file from 'revyl automation get --json'")
		case code == "automation_run_as_user_not_member":
			return usageErrorf("the automation's run-as user is no longer an organization member; update it with --run-as <member-email|user-id|organization>")
		case code == "automation_action_config_too_large":
			return usageErrorf("the automation action configuration is too large; shorten the prompt and retry")
		}
	}
	return analytics.WithSafeDiagnostic(fmt.Errorf("%s: %w", action, err), action+" failed")
}

// whoCanEditAutomation names whom to ask, from the roles the refusal says may
// edit the automation: "an Owner or Admin" when the server names none.
func whoCanEditAutomation(apiErr *api.APIError) string {
	roles := apiErr.DetailStrings("org_roles_that_can_edit_automation")
	if len(roles) == 0 {
		return "an Owner or Admin"
	}
	article := "a"
	if strings.ContainsAny(roles[0][:1], "AEIOU") {
		article = "an"
	}
	return article + " " + strings.Join(roles, " or ")
}

// resolveAutomation reads the automation a command argument names: its ID, or
// else its name, matched exactly and ignoring case.
func resolveAutomation(cmd *cobra.Command, client *api.Client, domain, reference string) (*api.AutomationResult[api.AutomationResponse], error) {
	reference = strings.TrimSpace(reference)
	if reference == "" {
		return nil, usageErrorf("pass an automation's name or ID")
	}
	if id, err := uuid.Parse(reference); err == nil {
		automation, err := client.GetAutomation(cmd.Context(), id.String())
		if isAutomationResourceNotFound(err) {
			return nil, usageErrorf("no automation in your organization has ID %s; list them with 'revyl automation list'", id)
		}
		if err != nil {
			return nil, automationRequestError(cmd, domain, "read automation", err)
		}
		return automation, nil
	}
	page, err := client.ListAutomations(cmd.Context(), url.Values{"name": {reference}, "limit": {"1"}})
	if err != nil {
		return nil, automationRequestError(cmd, domain, "find automation", err)
	}
	if page.Value.Items != nil && len(*page.Value.Items) > 0 && strings.EqualFold((*page.Value.Items)[0].Name, reference) {
		return &api.AutomationResult[api.AutomationResponse]{Value: (*page.Value.Items)[0], JSON: json.RawMessage(gjson.GetBytes(page.JSON, "items.0").Raw)}, nil
	}
	return nil, analytics.WithSafeDiagnostic(
		usageErrorf("no automation named %q in your organization; list them with 'revyl automation list'", reference),
		"automation not found",
	)
}

// readAutomationAction reads --action-type and --test into the action they
// name, resolving the test's name to its ID.
type automationActionInput struct {
	actionType string
	runTest    *api.RunTestActionConfig
	runAgent   *api.RunAgentActionConfig
	testName   string
}

func readAutomationPrompt(cmd *cobra.Command) (string, error) {
	inline := cmd.Flags().Changed("prompt")
	fromFile := cmd.Flags().Changed("prompt-file")
	if inline == fromFile {
		return "", usageErrorf("exactly one of --prompt or --prompt-file is required")
	}
	var text string
	if inline {
		text, _ = cmd.Flags().GetString("prompt")
	} else {
		path, _ := cmd.Flags().GetString("prompt-file")
		if strings.TrimSpace(path) == "" {
			return "", usageErrorf("--prompt-file requires a path, or - for stdin")
		}
		var reader io.Reader = cmd.InOrStdin()
		if path != "-" {
			file, err := os.Open(path)
			if err != nil {
				return "", usageErrorf("read --prompt-file: %v; check that the file exists and is readable", err)
			}
			defer file.Close()
			reader = file
		}
		data, err := io.ReadAll(io.LimitReader(reader, int64(automationPromptMaxChars*4)+1))
		if err != nil {
			return "", usageErrorf("read --prompt-file: %v", err)
		}
		text = string(data)
	}
	if !utf8.ValidString(text) {
		return "", usageErrorf("prompt must be valid UTF-8")
	}
	if len([]rune(text)) < 1 || len([]rune(text)) > automationPromptMaxChars {
		return "", usageErrorf("prompt must be 1 to %d characters", automationPromptMaxChars)
	}
	if strings.ContainsRune(text, 0) {
		return "", usageErrorf("prompt contains a NUL character; remove it and retry")
	}
	return text, nil
}

func readAutomationAction(cmd *cobra.Command, client *api.Client, existing *api.AutomationResponse, requireConfig bool) (automationActionInput, error) {
	actionType, _ := cmd.Flags().GetString("action-type")
	testReference, _ := cmd.Flags().GetString("test")
	actionType = strings.TrimSpace(actionType)
	if actionType == "" && existing != nil {
		actionType = string(existing.ActionType)
	}
	if actionType != automationActionTypeRunTest && actionType != automationActionTypeRunAgent {
		return automationActionInput{}, usageErrorf("--action-type %q isn't an action type this CLI knows: use run_test, or run 'revyl upgrade' for newer ones ('revyl automation action-types' lists your organization's)", actionType)
	}
	if actionType == automationActionTypeRunTest {
		if cmd.Flags().Changed("prompt") || cmd.Flags().Changed("prompt-file") || cmd.Flags().Changed("model") || cmd.Flags().Changed("repository-url") || cmd.Flags().Changed("repository-branch") || cmd.Flags().Changed("no-repository") || cmd.Flags().Changed("run-as") {
			return automationActionInput{}, usageErrorf("run_test does not accept run_agent flags such as --prompt, --model, --repository-url or --run-as")
		}
		if strings.TrimSpace(testReference) == "" {
			if existing != nil && string(existing.ActionType) == automationActionTypeRunTest && !requireConfig {
				return automationActionInput{actionType: actionType}, nil
			}
			return automationActionInput{}, usageErrorf("--action-type run_test needs --test <test-name|id>, the test each run starts")
		}
		testID, testName, err := resolveTestID(cmd.Context(), strings.TrimSpace(testReference), nil, client)
		if err != nil {
			return automationActionInput{}, err
		}
		parsed, err := uuid.Parse(testID)
		if err != nil {
			return automationActionInput{}, usageErrorf("--test resolved to %q, which isn't a test ID", testID)
		}
		return automationActionInput{actionType: actionType, runTest: &api.RunTestActionConfig{TestId: parsed}, testName: testName}, nil
	}
	if strings.TrimSpace(testReference) != "" {
		return automationActionInput{}, usageErrorf("--action-type run_agent does not accept --test")
	}
	var agent api.RunAgentActionConfig
	if requireConfig {
		prompt, err := readAutomationPrompt(cmd)
		if err != nil {
			return automationActionInput{}, err
		}
		agent.Prompt = prompt
	} else {
		if existing == nil || string(existing.ActionType) != automationActionTypeRunAgent {
			return automationActionInput{}, usageErrorf("--action-type run_agent needs --prompt or --prompt-file")
		}
		var err error
		agent, err = existing.ActionConfig.AsRunAgentActionConfig()
		if err != nil {
			return automationActionInput{}, usageErrorf("the automation's run_agent action config is invalid: %v", err)
		}
	}
	if cmd.Flags().Changed("model") {
		model, _ := cmd.Flags().GetString("model")
		model = strings.TrimSpace(model)
		switch model {
		case "":
			return automationActionInput{}, usageErrorf("--model needs a model ID from 'revyl agent models' or default")
		case "default":
			agent.Model = nil
		default:
			agent.Model = &model
		}
	}
	return automationActionInput{actionType: actionType, runAgent: &agent}, nil
}

func validateRunAsFlagNotEmpty(cmd *cobra.Command) error {
	value, _ := cmd.Flags().GetString("run-as")
	if cmd.Flags().Changed("run-as") && strings.TrimSpace(value) == "" {
		return usageErrorf("--run-as can't be empty: pass a member email, a user ID or organization")
	}
	return nil
}

func readAutomationRunAs(cmd *cobra.Command, client *api.Client) (string, *uuid.UUID, error) {
	value, _ := cmd.Flags().GetString("run-as")
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil, nil
	}
	if strings.EqualFold(value, "organization") {
		return string(api.AutomationCreateRequestRunAsPrincipalKindOrganizationRuntimePrincipal), nil, nil
	}
	if parsed, err := uuid.Parse(value); err == nil {
		return string(api.AutomationCreateRequestRunAsPrincipalKindUser), &parsed, nil
	}
	choices, err := client.ListAutomationRunAsChoices(cmd.Context(), url.Values{"q": {value}, "limit": {"25"}})
	if err != nil {
		return "", nil, automationRequestError(cmd, automationAnalyticsDomain, "find automation run-as member", err)
	}
	var match *api.AutomationRunAsMemberChoice
	var members []api.AutomationRunAsMemberChoice
	if choices.Value.Members != nil {
		members = *choices.Value.Members
	}
	for index := range members {
		member := &members[index]
		if member.Email != nil && strings.EqualFold(strings.TrimSpace(*member.Email), value) {
			if match != nil {
				return "", nil, usageErrorf("--run-as %q matches more than one member; use the member's user ID", value)
			}
			match = member
		}
	}
	if match == nil {
		return "", nil, usageErrorf("--run-as %q doesn't exactly match a member email you may choose; pass a member email, user ID or organization", value)
	}
	parsed := match.UserId
	return string(api.AutomationCreateRequestRunAsPrincipalKindUser), &parsed, nil
}

func runAutomationCreate(cmd *cobra.Command, _ []string) error {
	if err := validateRunAsFlagNotEmpty(cmd); err != nil {
		return err
	}
	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	name, _ := cmd.Flags().GetString("name")
	description, _ := cmd.Flags().GetString("description")
	noEnable, _ := cmd.Flags().GetBool("no-enable")

	action, err := readAutomationAction(cmd, client, nil, true)
	if err != nil {
		return err
	}
	request := api.AutomationCreateRequest{
		Name:       name,
		ActionType: api.AutomationCreateRequestActionType(action.actionType),
	}
	if action.runTest != nil {
		if err := request.ActionConfig.FromRunTestActionConfig(*action.runTest); err != nil {
			return err
		}
	} else if action.runAgent != nil {
		if branch, _ := cmd.Flags().GetString("repository-branch"); strings.TrimSpace(branch) != "" {
			if url, _ := cmd.Flags().GetString("repository-url"); strings.TrimSpace(url) == "" {
				return usageErrorf("--repository-branch needs --repository-url")
			}
		}
		if url, _ := cmd.Flags().GetString("repository-url"); strings.TrimSpace(url) != "" {
			action.runAgent.RepositoryUrl = &url
		}
		if branch, _ := cmd.Flags().GetString("repository-branch"); strings.TrimSpace(branch) != "" {
			action.runAgent.RepositoryBranch = &branch
		}
		if err := request.ActionConfig.FromRunAgentActionConfig(*action.runAgent); err != nil {
			return err
		}
		kind, userID, err := readAutomationRunAs(cmd, client)
		if err != nil {
			return err
		}
		if kind != "" {
			parsedKind := api.AutomationCreateRequestRunAsPrincipalKind(kind)
			request.RunAsPrincipalKind, request.RunAsUserId = &parsedKind, userID
		}
	}
	if cmd.Flags().Changed("description") {
		request.Description = &description
	}
	if noEnable {
		enabled := false
		request.IsEnabled = &enabled
	}
	if cmd.Flags().Changed("tag") {
		tagNames, _ := cmd.Flags().GetStringArray("tag")
		request.TagNames = &tagNames
	}
	created, err := client.CreateAutomation(cmd.Context(), request)
	if err != nil {
		return automationRequestError(cmd, automationAnalyticsDomain, "create automation", err)
	}
	automation := created.Value.Automation
	recordAutomationOutcome(cmd, automationAnalyticsDomain, "created", automation.Id.String())
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, json.RawMessage(gjson.GetBytes(created.JSON, "automation").Raw))
	}
	printAutomationSummary(cmd.Context(), client, cmd.OutOrStdout(), &automation)
	fmt.Fprintf(automationProgress(cmd), "\nStart a run now: revyl automation run start %s\nAdd a trigger:   revyl automation trigger add %s --trigger-type schedule --cron \"0 9 * * 1-5\" --timezone <iana-timezone>\n", automation.Id, automation.Id)
	return nil
}

func runAutomationGet(cmd *cobra.Command, args []string) error {
	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	automation, err := resolveAutomation(cmd, client, automationAnalyticsDomain, args[0])
	if err != nil {
		return err
	}
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, automation)
	}
	printAutomationSummary(cmd.Context(), client, cmd.OutOrStdout(), &automation.Value)
	return nil
}

func runAutomationList(cmd *cobra.Command, _ []string) error {
	search, _ := cmd.Flags().GetString("search")
	onlyEnabled, _ := cmd.Flags().GetBool("only-enabled")
	onlyDisabled, _ := cmd.Flags().GetBool("only-disabled")
	onlyPinned, _ := cmd.Flags().GetBool("only-pinned")
	tagNames, _ := cmd.Flags().GetStringArray("tag")
	limit, _ := cmd.Flags().GetInt("limit")
	cursor, _ := cmd.Flags().GetString("cursor")
	if limit < 1 || limit > automationListMaxLimit {
		return usageErrorf("--limit must be from 1 to %d", automationListMaxLimit)
	}

	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if strings.TrimSpace(search) != "" {
		query.Set("search", search)
	}
	switch {
	case onlyEnabled:
		query.Set("is_enabled", "true")
	case onlyDisabled:
		query.Set("is_enabled", "false")
	}
	if err := addAutomationTriggerFilters(cmd, query); err != nil {
		return err
	}
	if onlyPinned {
		query.Set("only_pinned", "true")
	}
	for _, tagName := range tagNames {
		query.Add("tag_names", strings.TrimSpace(tagName))
	}
	if strings.TrimSpace(cursor) != "" {
		query.Set("cursor", cursor)
	}

	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	page, err := client.ListAutomations(cmd.Context(), query)
	if err != nil {
		return automationRequestError(cmd, automationAnalyticsDomain, "list automations", err)
	}
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, page)
	}

	var items []api.AutomationResponse
	if page.Value.Items != nil {
		items = *page.Value.Items
	}
	if len(items) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No automations match.")
		return nil
	}
	printAutomationList(cmd.OutOrStdout(), items)
	if nextCursor := stringValue(page.Value.NextCursor); nextCursor != "" {
		fmt.Fprintf(automationProgress(cmd), "\nMore automations: add --cursor '%s'\n", nextCursor)
	}
	return nil
}

func runAutomationUpdate(cmd *cobra.Command, args []string) error {
	flags := cmd.Flags()
	actionFlagsChanged := flags.Changed("action-type") || flags.Changed("test") || flags.Changed("prompt") || flags.Changed("prompt-file") || flags.Changed("model") || flags.Changed("repository-url") || flags.Changed("repository-branch") || flags.Changed("no-repository")
	automationFieldsChanged := flags.Changed("name") || flags.Changed("description") || actionFlagsChanged || flags.Changed("run-as")
	tagsChanged := flags.Changed("add-tag") || flags.Changed("remove-tag")
	if !automationFieldsChanged && !tagsChanged {
		return usageErrorf("nothing to change: pass an automation field such as --name, --description, --prompt, --repository-url, --run-as, --add-tag or --remove-tag")
	}
	if err := validateRunAsFlagNotEmpty(cmd); err != nil {
		return err
	}

	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	automation, err := resolveAutomation(cmd, client, automationAnalyticsDomain, args[0])
	if err != nil {
		return err
	}

	var request api.AutomationPatchRequest
	clearDescription := false
	if flags.Changed("name") {
		name, _ := flags.GetString("name")
		request.Name = &name
	}
	if flags.Changed("description") {
		description, _ := flags.GetString("description")
		if description == "" {
			clearDescription = true
		} else {
			request.Description = &description
		}
	}
	if actionFlagsChanged {
		actionTypeChanged := flags.Changed("action-type")
		actionType := string(automation.Value.ActionType)
		if actionTypeChanged {
			actionType, _ = flags.GetString("action-type")
			actionType = strings.TrimSpace(actionType)
		}
		requireConfig := actionTypeChanged && actionType == automationActionTypeRunAgent && string(automation.Value.ActionType) != automationActionTypeRunAgent
		if actionType == automationActionTypeRunAgent && !actionTypeChanged && (flags.Changed("prompt") || flags.Changed("prompt-file")) {
			requireConfig = false
		}
		action, err := readAutomationAction(cmd, client, &automation.Value, requireConfig)
		if err != nil {
			return err
		}
		if actionType == automationActionTypeRunAgent {
			agent := action.runAgent
			if agent == nil {
				return usageErrorf("the automation's run_agent action config is invalid")
			}
			if !requireConfig && (flags.Changed("prompt") || flags.Changed("prompt-file")) {
				prompt, err := readAutomationPrompt(cmd)
				if err != nil {
					return err
				}
				agent.Prompt = prompt
			}
			if flags.Changed("no-repository") {
				agent.RepositoryUrl = nil
				agent.RepositoryBranch = nil
			} else {
				if flags.Changed("repository-url") {
					urlValue, _ := flags.GetString("repository-url")
					if strings.TrimSpace(urlValue) == "" {
						return usageErrorf("--repository-url cannot be empty; use --no-repository to clear it")
					}
					agent.RepositoryUrl = &urlValue
				}
				if flags.Changed("repository-branch") {
					branch, _ := flags.GetString("repository-branch")
					if strings.TrimSpace(branch) == "" {
						return usageErrorf("--repository-branch cannot be empty")
					}
					if agent.RepositoryUrl == nil || strings.TrimSpace(*agent.RepositoryUrl) == "" {
						return usageErrorf("--repository-branch needs --repository-url or an existing repository")
					}
					agent.RepositoryBranch = &branch
				}
			}
			patchActionType := api.AutomationPatchRequestActionType(action.actionType)
			var patchActionConfig api.AutomationPatchRequest_ActionConfig
			if flags.Changed("model") {
				request.ExpectedUpdatedAt = &automation.Value.UpdatedAt
			}
			if err := patchActionConfig.SetAgentEdit(*agent, flags.Changed("model")); err != nil {
				return err
			}
			request.ActionType = &patchActionType
			request.ActionConfig = &patchActionConfig
		} else {
			if action.runTest == nil {
				return usageErrorf("the automation's run_test action config is invalid")
			}
			patchActionType := api.AutomationPatchRequestActionType(action.actionType)
			var patchActionConfig api.AutomationPatchRequest_ActionConfig
			if err := patchActionConfig.FromRunTestActionConfig(*action.runTest); err != nil {
				return err
			}
			request.ActionType = &patchActionType
			request.ActionConfig = &patchActionConfig
		}
	}
	if flags.Changed("run-as") {
		if string(automation.Value.ActionType) != automationActionTypeRunAgent && !flags.Changed("action-type") {
			return usageErrorf("--run-as applies only to a run_agent automation")
		}
		kind, userID, err := readAutomationRunAs(cmd, client)
		if err != nil {
			return err
		}
		parsedKind := api.AutomationPatchRequestRunAsPrincipalKind(kind)
		request.RunAsPrincipalKind, request.RunAsUserId = &parsedKind, userID
	}

	var tagNames []string
	if tagsChanged {
		addedTagNames, _ := flags.GetStringArray("add-tag")
		removedTagNames, _ := flags.GetStringArray("remove-tag")
		tagNames = make([]string, 0, len(automation.Value.Tags)+len(addedTagNames))
		for _, tag := range automation.Value.Tags {
			tagNames = append(tagNames, tag.Name)
		}
		for _, tagName := range addedTagNames {
			tagName = strings.TrimSpace(tagName)
			if !slices.ContainsFunc(tagNames, func(existing string) bool { return strings.EqualFold(existing, tagName) }) {
				tagNames = append(tagNames, tagName)
			}
		}
		tagNames = slices.DeleteFunc(tagNames, func(tagName string) bool {
			return slices.ContainsFunc(removedTagNames, func(removed string) bool { return strings.EqualFold(tagName, strings.TrimSpace(removed)) })
		})
		if err := checkAutomationTagNames(tagNames); err != nil {
			return err
		}
	}

	updated := automation
	if automationFieldsChanged {
		updated, err = client.PatchAutomation(cmd.Context(), automation.Value.Id.String(), request, clearDescription)
		if err != nil {
			return automationRequestError(cmd, automationAnalyticsDomain, "update automation", err)
		}
	}
	if tagsChanged {
		tagged, err := client.ReplaceAutomationTags(cmd.Context(), automation.Value.Id.String(), api.AutomationTagsReplaceRequest{TagNames: tagNames})
		if err != nil {
			tagErr := automationRequestError(cmd, automationAnalyticsDomain, "update automation tags", err)
			if automationFieldsChanged {
				return fmt.Errorf("updated automation %s, but not its tags: %w; retry them with only --add-tag and --remove-tag", updated.Value.Name, tagErr)
			}
			return tagErr
		}
		updated = tagged
	}
	recordAutomationOutcome(cmd, automationAnalyticsDomain, "updated", "")
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, updated)
	}
	printAutomationSummary(cmd.Context(), client, cmd.OutOrStdout(), &updated.Value)
	return nil
}

// checkAutomationTagNames refuses the tag names Revyl would refuse before any
// write, so a command never saves an automation and then fails on its tags.
func checkAutomationTagNames(tagNames []string) error {
	if len(tagNames) > automationMaxTags {
		return usageErrorf("an automation takes at most %d tags, and this would give it %d", automationMaxTags, len(tagNames))
	}
	for _, tagName := range tagNames {
		if tagName == "" || utf8.RuneCountInString(tagName) > automationTagNameMaxChars || strings.ContainsRune(tagName, 0) {
			return usageErrorf("tag %q isn't a name Revyl accepts: a tag name is 1 to %d characters, with no NUL character", tagName, automationTagNameMaxChars)
		}
	}
	return nil
}

func runAutomationSetPinned(cmd *cobra.Command, reference string, pinned bool) error {
	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	automation, err := resolveAutomation(cmd, client, automationAnalyticsDomain, reference)
	if err != nil {
		return err
	}
	var updated *api.AutomationResult[api.AutomationResponse]
	action, status := "unpin automation", "unpinned"
	if pinned {
		action, status = "pin automation", "pinned"
		updated, err = client.PinAutomation(cmd.Context(), automation.Value.Id.String())
	} else {
		updated, err = client.UnpinAutomation(cmd.Context(), automation.Value.Id.String())
	}
	if err != nil {
		return automationRequestError(cmd, automationAnalyticsDomain, action, err)
	}
	recordAutomationOutcome(cmd, automationAnalyticsDomain, status, "")
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, updated)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Automation %s is %s for everyone in the organization.\n", updated.Value.Name, status)
	return nil
}

func runAutomationSetEnabled(cmd *cobra.Command, reference string, enabled bool) error {
	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	automation, err := resolveAutomation(cmd, client, automationAnalyticsDomain, reference)
	if err != nil {
		return err
	}
	updated, err := client.PatchAutomation(cmd.Context(), automation.Value.Id.String(), api.AutomationPatchRequest{IsEnabled: &enabled}, false)
	if err != nil {
		action := "turn automation off"
		if enabled {
			action = "turn automation on"
		}
		return automationRequestError(cmd, automationAnalyticsDomain, action, err)
	}
	status := "disabled"
	if enabled {
		status = "enabled"
	}
	recordAutomationOutcome(cmd, automationAnalyticsDomain, status, "")
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, updated)
	}
	if enabled {
		fmt.Fprintf(cmd.OutOrStdout(), "Automation %s is on. Its schedules count from now.\n", updated.Value.Name)
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "Automation %s is off: its triggers stop starting runs, its incoming webhook URLs answer 404, and its collecting and queued runs were cancelled. Starting a run by hand still works.\n", updated.Value.Name)
	}
	return nil
}

func runAutomationDelete(cmd *cobra.Command, args []string) error {
	yes, _ := cmd.Flags().GetBool("yes")
	if !yes && !ui.IsInteractive() {
		return usageErrorf("no terminal is attached to confirm the delete: pass --yes")
	}

	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	automation, err := resolveAutomation(cmd, client, automationAnalyticsDomain, args[0])
	if err != nil {
		return err
	}
	if !yes {
		confirmed, err := ui.PromptConfirm(fmt.Sprintf("Delete automation %s? Its triggers stop and its collecting and queued runs are cancelled.", automation.Value.Name), false)
		if err != nil {
			return fmt.Errorf("confirm delete: %w", err)
		}
		if !confirmed {
			recordAutomationOutcome(cmd, automationAnalyticsDomain, "delete_declined", "")
			fmt.Fprintln(cmd.ErrOrStderr(), "Nothing was deleted.")
			return nil
		}
	}
	if err := client.DeleteAutomation(cmd.Context(), automation.Value.Id.String()); err != nil {
		return automationRequestError(cmd, automationAnalyticsDomain, "delete automation", err)
	}
	recordAutomationOutcome(cmd, automationAnalyticsDomain, "deleted", "")
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, automationDeletedOutput{ID: automation.Value.Id.String(), Deleted: true})
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Deleted automation %s (%s). Its name is free to use again.\n", automation.Value.Name, automation.Value.Id)
	return nil
}

// automationDeletedOutput is the --json output of a delete, which has no
// object left to print.
type automationDeletedOutput struct {
	ID      string `json:"id"`
	Deleted bool   `json:"deleted"`
}

func newAutomationActionTypesCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "action-types",
		Short: "List the action types your organization can use",
		Long: `List the action types your organization can use, each with its config fields
and what a run of it produces.

With --json, stdout is the catalog as Revyl serves it, each type's config as a
JSON Schema.`,
		Example: `  revyl automation action-types
  revyl automation action-types --json`,
		Args: cobra.NoArgs,
		RunE: runAutomationActionTypes,
	}
}

func runAutomationActionTypes(cmd *cobra.Command, _ []string) error {
	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	actionTypes, err := client.ListAutomationActionTypes(cmd.Context())
	if err != nil {
		return automationRequestError(cmd, automationAnalyticsDomain, "list action types", err)
	}
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, actionTypes)
	}
	rows := make([][]string, 0, len(actionTypes.Value))
	for _, actionType := range actionTypes.Value {
		rows = append(rows, []string{string(actionType.ActionType), describeJSONSchemaFields(actionType.ActionConfigJsonSchema), strings.ReplaceAll(string(actionType.ProducedResourceType), "_", " ")})
	}
	printAutomationTable(cmd.OutOrStdout(), []string{"ACTION TYPE", "CONFIG", "A RUN PRODUCES"}, rows)
	return nil
}
