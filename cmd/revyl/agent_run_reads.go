package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
)

const (
	agentRunsListDefaultLimit = 25
	agentRunsListMaxLimit     = 100
)

var agentEvidenceReferencePattern = regexp.MustCompile(`^revyl:([a-z][a-z_]*)/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`)

func newAgentGetCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "get <agent-run-id>",
		Short: "Read an agent run",
		Long: `Read one agent run: its status, prompt, the model, effort and speed it ran
on, its final message, output and deadline.

It exits 0 whenever the read worked, whatever the run's outcome. To turn a run's
outcome into an exit code, use 'revyl agent wait <agent-run-id> --wait-timeout 0s'.`,
		Example: `  revyl agent get <agent-run-id>
  revyl agent get <agent-run-id> --json`,
		RunE: agentRunsRunE(func(cmd *cobra.Command, args []string) error {
			agentRunID, err := agentRunsSingleID(args)
			if err != nil {
				return err
			}
			client, err := agentRunsClient(cmd)
			if err != nil {
				return err
			}
			run, err := client.GetAgentRun(cmd.Context(), agentRunID)
			if err != nil {
				return agentRunsRequestError("read agent run", err)
			}
			if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
				return writeIndentedJSON(cmd.OutOrStdout(), run)
			}
			printAgentRunSummary(cmd.OutOrStdout(), run, organizationMemberDescriber(cmd.Context(), client))
			printAgentRunContent(cmd.OutOrStdout(), run)
			return nil
		}),
	}
}

func newAgentStopCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "stop <agent-run-id>",
		Short: "Stop an agent run, its subagents and everything they started",
		Long: `Stop an agent run, its subagents and everything they started that is still
active. It returns as soon as Revyl accepts the stop and prints the run, now
stopping; the run reports stopped once its subagents and everything they started
have stopped, so 'revyl agent wait <agent-run-id>' returns when all of it is
down. Stopping a run that already finished changes nothing and exits 0.`,
		Example: `  revyl agent stop <agent-run-id>
  revyl agent stop <agent-run-id> --json`,
		RunE: agentRunsRunE(func(cmd *cobra.Command, args []string) error {
			agentRunID, err := agentRunsSingleID(args)
			if err != nil {
				return err
			}
			client, err := agentRunsClient(cmd)
			if err != nil {
				return err
			}
			run, wasActive, err := client.StopAgentRun(cmd.Context(), agentRunID)
			if err != nil {
				return agentRunsRequestError("stop agent run", err)
			}
			if wasActive {
				fmt.Fprintf(agentRunsProgressWriter(cmd), "Stopping agent run %s, its subagents and everything they started. Wait for it with: revyl agent wait %s\n", agentRunID, agentRunID)
			} else {
				fmt.Fprintf(agentRunsProgressWriter(cmd), "Agent run %s had already finished; nothing was stopped.\n", agentRunID)
			}
			if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
				return writeIndentedJSON(cmd.OutOrStdout(), run)
			}
			printAgentRunSummary(cmd.OutOrStdout(), run, organizationMemberDescriber(cmd.Context(), client))
			return nil
		}),
	}
}

func newAgentListCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "list",
		Short: "List agent runs",
		Long: `List the agent runs you can see, newest first: a conversation's turns, a
turn's run with all its subagents, the subagents a run started directly, or
runs by status or template.

A subagent is an agent run that another run started; its parent_agent_run_id
names that run.`,
		Example: `  revyl agent list
  revyl agent list --conversation-id <agent-conversation-id> --json
  revyl agent list --root-agent-run-id <agent-run-id>
  revyl agent list --agent-run-status running --agent-run-status queued`,
		RunE: agentRunsRunE(runAgentList),
	}
	flags := command.Flags()
	flags.String("conversation-id", "", "Only the turns of this agent conversation")
	flags.String("root-agent-run-id", "", "This turn's run and all its subagents")
	flags.String("parent-agent-run-id", "", "Only the subagents this run started directly")
	flags.StringArray("agent-run-status", nil, "Only runs in this status; repeat for more")
	flags.String("template", "", "Only runs of this agent template")
	flags.Int("limit", agentRunsListDefaultLimit, "Runs per page, 1 to 100")
	flags.String("cursor", "", "The next_cursor of the page before")
	return command
}

func runAgentList(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return usageErrorf("revyl agent list takes no arguments; filter with its flags")
	}
	query, err := agentRunsPageQuery(cmd)
	if err != nil {
		return err
	}
	for flag, key := range map[string]string{"conversation-id": "agent_conversation_id", "root-agent-run-id": "root_agent_run_id", "parent-agent-run-id": "parent_agent_run_id"} {
		if !cmd.Flags().Changed(flag) {
			continue
		}
		value, _ := cmd.Flags().GetString(flag)
		id, err := parseAgentRunsID(value, "--"+flag)
		if err != nil {
			return err
		}
		query.Set(key, id)
	}
	statuses, _ := cmd.Flags().GetStringArray("agent-run-status")
	for _, status := range statuses {
		query.Add("agent_run_status", status)
	}
	if templateName, _ := cmd.Flags().GetString("template"); cmd.Flags().Changed("template") {
		query.Set("agent_template_name", templateName)
	}

	client, err := agentRunsClient(cmd)
	if err != nil {
		return err
	}
	page, err := client.ListAgentRuns(cmd.Context(), query)
	if err != nil {
		return agentRunsRequestError("list agent runs", err)
	}
	if page.AgentRuns == nil {
		page.AgentRuns = []api.AgentRunObject{}
	}
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return writeIndentedJSON(cmd.OutOrStdout(), page)
	}
	if len(page.AgentRuns) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No agent runs found.")
		return nil
	}
	rows := make([][]string, 0, len(page.AgentRuns))
	for _, run := range page.AgentRuns {
		rows = append(rows, []string{
			run.AgentRunId.String(),
			string(run.AgentRunStatus),
			agentRunsTextOrDash(stringValue(run.AgentTemplateName)),
			agentRunsTextOrDash(stringValue(run.RepositoryUrl)),
			formatAutomationTime(run.CreatedAt),
			agentRunsLinePreview(run.Prompt),
		})
	}
	printAutomationTable(cmd.OutOrStdout(), []string{"AGENT RUN ID", "STATUS", "TEMPLATE", "REPOSITORY", "CREATED", "PROMPT"}, rows)
	printAgentRunsNextPage(cmd, page.NextCursor)
	return nil
}

func newAgentEvidenceCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "evidence <reference>",
		Short: "Resolve the resource a revyl: reference names",
		Long: `Resolve the resource a revyl: reference names before you cite it. Two kinds
exist today:

  revyl:report_action/<id>  a report action's screenshot, from the
                            screenshot_reference 'revyl run inspect' returns
  revyl:observation/<id>    an Atlas capture, from the reference an Atlas read
                            returns in a hosted agent run

It prints a download link that lasts an hour, the resource's content type and
size, and the report and device session it came from.`,
		Example: `  revyl agent evidence revyl:report_action/<report-action-id>
  revyl agent evidence revyl:observation/<observation-id> --json`,
		RunE: agentRunsRunE(func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usageErrorf("pass exactly one revyl: reference")
			}
			reference := agentEvidenceReferencePattern.FindStringSubmatch(args[0])
			if reference == nil {
				return usageErrorf("pass a revyl:<kind>/<id> reference, such as revyl:report_action/<id> or revyl:observation/<id>")
			}
			client, err := agentRunsClient(cmd)
			if err != nil {
				return err
			}
			evidence, err := client.GetAgentEvidence(cmd.Context(), reference[1], strings.ToLower(reference[2]))
			if err != nil {
				return agentRunsRequestError("read agent evidence", err)
			}
			if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
				return writeIndentedJSON(cmd.OutOrStdout(), evidence)
			}
			report, session := "-", "-"
			if evidence.ReportId != nil {
				report = evidence.ReportId.String()
			}
			if evidence.DeviceSessionId != nil {
				session = evidence.DeviceSessionId.String()
			}
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "Download:       %s\n", evidence.DownloadUrl)
			fmt.Fprintf(w, "Content type:   %s\n", evidence.ContentType)
			fmt.Fprintf(w, "Size:           %d bytes\n", evidence.SizeBytes)
			fmt.Fprintf(w, "Report:         %s\n", report)
			fmt.Fprintf(w, "Device session: %s\n", session)
			return nil
		}),
	}
}

func newAgentResourcesCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "resources (<agent-run-id> | --conversation-id <agent-conversation-id>)",
		Short: "List what agent runs created",
		Long: `List the subagents and other resources that an agent run and its subagents
created, newest first, or with --conversation-id, what every turn of a
conversation and its subagents created.

Each row names the resource by its type and ID, which that kind's own commands
take, and the run that created it. It lists only what agent runs created, never
every resource in your organization.`,
		Example: `  revyl agent resources <agent-run-id>
  revyl agent resources <agent-run-id> --resource-type test_execution --json
  revyl agent resources "$REVYL_AGENT_RUN_ID" --only-this-run --only-active
  revyl agent resources --conversation-id <agent-conversation-id>`,
		RunE: agentRunsRunE(runAgentResources),
	}
	flags := command.Flags()
	flags.String("conversation-id", "", "Resources of every turn of this agent conversation")
	flags.StringArray("resource-type", nil, "Only this kind, for example test_execution; repeat for more")
	flags.Bool("only-active", false, "Only resources still queued, running or held open")
	flags.Bool("only-this-run", false, "Leave out what its subagents created")
	flags.Int("limit", agentRunsListDefaultLimit, "Rows per page, 1 to 100")
	flags.String("cursor", "", "The next_cursor of the page before")
	return command
}

func runAgentResources(cmd *cobra.Command, args []string) error {
	byConversation := cmd.Flags().Changed("conversation-id")
	if byConversation == (len(args) == 1) || len(args) > 1 {
		return usageErrorf("pass exactly one of an agent run ID and --conversation-id")
	}
	query, err := agentRunsPageQuery(cmd)
	if err != nil {
		return err
	}
	if byConversation {
		value, _ := cmd.Flags().GetString("conversation-id")
		conversationID, err := parseAgentRunsID(value, "--conversation-id")
		if err != nil {
			return err
		}
		query.Set("agent_conversation_id", conversationID)
	} else {
		agentRunID, err := parseAgentRunsID(args[0], "agent run ID")
		if err != nil {
			return err
		}
		query.Set("agent_run_id", agentRunID)
	}
	resourceTypes, _ := cmd.Flags().GetStringArray("resource-type")
	for _, resourceType := range resourceTypes {
		query.Add("resource_type", resourceType)
	}
	if onlyActive, _ := cmd.Flags().GetBool("only-active"); onlyActive {
		query.Set("is_resource_active", "true")
	}
	if onlyThisRun, _ := cmd.Flags().GetBool("only-this-run"); onlyThisRun {
		query.Set("only_this_run", "true")
	}

	client, err := agentRunsClient(cmd)
	if err != nil {
		return err
	}
	page, err := client.ListAgentResources(cmd.Context(), query)
	if err != nil {
		return agentRunsRequestError("list agent resources", err)
	}
	if page.AgentResources == nil {
		page.AgentResources = []api.AgentResourceRow{}
	}
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return writeIndentedJSON(cmd.OutOrStdout(), page)
	}
	if len(page.AgentResources) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No resources found.")
		return nil
	}
	rows := make([][]string, 0, len(page.AgentResources))
	for _, row := range page.AgentResources {
		createdBy, parent := "-", "-"
		if row.AgentRunId != nil {
			createdBy = row.AgentRunId.String()
		}
		if row.ParentResourceId != nil {
			parent = row.ParentResourceId.String()
		}
		rows = append(rows, []string{
			string(row.ResourceType),
			row.ResourceId.String(),
			agentRunsTextOrDash(stringValue(row.ResourceStatus)),
			strconv.FormatBool(row.IsResourceActive),
			createdBy,
			parent,
			agentRunsTextOrDash(agentRunsLinePreview(stringValue(row.ResourceName))),
		})
	}
	printAutomationTable(cmd.OutOrStdout(), []string{"TYPE", "RESOURCE ID", "STATUS", "ACTIVE", "CREATED BY", "PARENT", "NAME"}, rows)
	printAgentRunsNextPage(cmd, page.NextCursor)
	return nil
}

func newAgentTemplatesCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "templates",
		Short: "List the agent templates a run can use",
		Long: `List the agent templates your organization can start with
'revyl agent run --template <agent-template-name>': each one's inputs, output
and maximum duration. Pass inputs with --input key=value; --json has each
template's whole input and output JSON schemas.`,
		Example: `  revyl agent templates
  revyl agent templates --json`,
		RunE: agentRunsRunE(func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageErrorf("revyl agent templates takes no arguments")
			}
			client, err := agentRunsClient(cmd)
			if err != nil {
				return err
			}
			catalog, err := client.ListAgentTemplates(cmd.Context())
			if err != nil {
				return agentRunsRequestError("list agent templates", err)
			}
			if catalog.AgentTemplates == nil {
				catalog.AgentTemplates = []api.AgentTemplateCatalogEntry{}
			}
			if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
				return writeIndentedJSON(cmd.OutOrStdout(), catalog)
			}
			if len(catalog.AgentTemplates) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No agent templates are available to your organization. A run without --template uses Revyl's base agent.")
				return nil
			}
			rows := make([][]string, 0, len(catalog.AgentTemplates))
			for _, template := range catalog.AgentTemplates {
				rows = append(rows, []string{
					template.AgentTemplateName,
					agentTemplateSchemaProperties(template.AgentTemplateInputsJsonSchema, "none"),
					agentTemplateSchemaProperties(template.AgentTemplateOutputJsonSchema, "any JSON object"),
					fmt.Sprintf("%ds", template.MaxDurationSeconds),
					template.AgentTemplateDescription,
				})
			}
			printAutomationTable(cmd.OutOrStdout(), []string{"NAME", "INPUTS", "OUTPUT", "MAX DURATION", "DESCRIPTION"}, rows)
			return nil
		}),
	}
}

func newAgentModelsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "models",
		Short: "List the models, efforts and speeds a run can use",
		Long: `List the models 'revyl agent run --model <model>' can run a turn on: each
one's efforts for --effort and its default effort, whether it offers --fast and
has it on by default, and the model, effort and speed a turn takes when it
names none. When your organization's model provider connection serves a
model, a SERVED BY column says so: its calls use your provider account and no
credits. --json also has each model's provider and context window.`,
		Example: `  revyl agent models
  revyl agent models --json`,
		RunE: agentRunsRunE(func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageErrorf("revyl agent models takes no arguments")
			}
			client, err := agentRunsClient(cmd)
			if err != nil {
				return err
			}
			catalog, err := client.ListAgentModels(cmd.Context())
			var apiErr *api.APIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound && apiErr.Code == "" {
				return &agentRunsCommandError{
					message:  "list agent models: this Revyl server doesn't offer a choice of agent model (HTTP 404)",
					cause:    err,
					nextStep: "Run without --model, --effort, --fast and --no-fast, and the run uses the server's default model",
				}
			}
			if err != nil {
				return agentRunsRequestError("list agent models", err)
			}
			if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
				return writeIndentedJSON(cmd.OutOrStdout(), catalog)
			}
			rows := make([][]string, 0, len(catalog.AgentModels))
			fallback := ""
			isAnyAgentModelServedByOrganizationConnection := slices.ContainsFunc(catalog.AgentModels, func(model api.AgentModelCatalogEntry) bool {
				return model.ServedByOrganizationModelProviderConnection != nil && *model.ServedByOrganizationModelProviderConnection
			})
			for _, model := range catalog.AgentModels {
				efforts := make([]string, 0, len(model.ReasoningEfforts))
				for _, effort := range model.ReasoningEfforts {
					efforts = append(efforts, string(effort))
				}
				fast := "not offered"
				if model.DefaultSpeed == api.AgentModelCatalogEntryDefaultSpeedFast {
					fast = "on by default"
				} else if slices.Contains(model.Speeds, api.AgentModelCatalogEntrySpeedsFast) {
					fast = "off by default"
				}
				row := []string{model.Model, model.ModelDisplayName, strings.Join(efforts, ", "), string(model.DefaultReasoningEffort), fast}
				if isAnyAgentModelServedByOrganizationConnection {
					modelServingAccountLabel := "Revyl's account"
					if model.ServedByOrganizationModelProviderConnection != nil && *model.ServedByOrganizationModelProviderConnection {
						modelServingAccountLabel = "your connection"
					}
					row = append(row, modelServingAccountLabel)
				}
				rows = append(rows, row)
				if model.IsRevylDefault {
					fallback = fmt.Sprintf("Revyl's default, %s at %s effort and %s speed", model.Model, model.DefaultReasoningEffort, model.DefaultSpeed)
				}
			}
			headers := []string{"MODEL", "NAME", "EFFORTS", "DEFAULT EFFORT", "FAST"}
			if isAnyAgentModelServedByOrganizationConnection {
				headers = append(headers, "SERVED BY")
			}
			printAutomationTable(cmd.OutOrStdout(), headers, rows)
			if organizationDefault := catalog.OrganizationAgentModelDefault; organizationDefault.DefaultModel != "" {
				speed := "the model's default speed"
				if organizationDefault.DefaultSpeed != nil {
					speed = string(*organizationDefault.DefaultSpeed) + " speed"
				}
				fallback = fmt.Sprintf("your organization's default, %s at %s effort and %s", organizationDefault.DefaultModel, organizationDefault.DefaultReasoningEffort, speed)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "\nA turn that names no model, effort or speed keeps its conversation's previous turn's, else runs on %s.\n", fallback)
			return nil
		}),
	}
}

// agentTemplateSchemaProperties names a JSON schema's top-level properties for
// the templates table, marking the required ones; --json has the whole schema.
func agentTemplateSchemaProperties(schema *map[string]api.JsonValue, withoutProperties string) string {
	if schema == nil {
		return withoutProperties
	}
	properties, _ := (*schema)["properties"].(map[string]interface{})
	if len(properties) == 0 {
		return withoutProperties
	}
	required := map[string]bool{}
	names, _ := (*schema)["required"].([]interface{})
	for _, name := range names {
		if text, ok := name.(string); ok {
			required[text] = true
		}
	}
	listed := make([]string, 0, len(properties))
	for name := range properties {
		if required[name] {
			name += " (required)"
		}
		listed = append(listed, name)
	}
	sort.Strings(listed)
	return strings.Join(listed, ", ")
}

func agentRunsSingleID(args []string) (string, error) {
	if len(args) != 1 {
		return "", usageErrorf("pass exactly one agent run ID")
	}
	return parseAgentRunsID(args[0], "agent run ID")
}

func agentRunsPageQuery(cmd *cobra.Command) (url.Values, error) {
	limit, _ := cmd.Flags().GetInt("limit")
	if limit < 1 || limit > agentRunsListMaxLimit {
		return nil, usageErrorf("--limit must be 1 to %d", agentRunsListMaxLimit)
	}
	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if cursor, _ := cmd.Flags().GetString("cursor"); cmd.Flags().Changed("cursor") {
		query.Set("cursor", cursor)
	}
	return query, nil
}

func printAgentRunsNextPage(cmd *cobra.Command, nextCursor *string) {
	if nextCursor != nil {
		fmt.Fprintf(agentRunsProgressWriter(cmd), "More on the next page: add --cursor '%s'\n", *nextCursor)
	}
}

func agentRunStartedFromLabel(startedFrom *api.AgentRunAgentRunStartedFrom) string {
	if startedFrom == nil {
		return "unknown"
	}
	switch *startedFrom {
	case api.AgentRunAgentRunStartedFromUi:
		return "web app"
	case api.AgentRunAgentRunStartedFromCli:
		return "CLI"
	case api.AgentRunAgentRunStartedFromMcp:
		return "MCP"
	case api.AgentRunAgentRunStartedFromApi:
		return "API"
	case api.AgentRunAgentRunStartedFromAutomation:
		return "automation"
	case api.AgentRunAgentRunStartedFromAgentRun:
		return "subagent"
	case api.AgentRunAgentRunStartedFromProductPipeline:
		return "Revyl"
	}
	return string(*startedFrom)
}

// agentRunRequesterCredential names the credential with no person of its own
// that asked for a run: its own name with its kind, or its kind alone when it
// has no name, as a dev computer's key doesn't. Empty when none asked.
func agentRunRequesterCredential(run *api.AgentRunObject) string {
	if run.AgentRunRequestedByCredentialKind == nil {
		return stringValue(run.AgentRunRequestedByCredentialDisplayName)
	}
	kind := string(*run.AgentRunRequestedByCredentialKind)
	switch *run.AgentRunRequestedByCredentialKind {
	case api.AgentRunAgentRunRequestedByCredentialKindPartnerConnection:
		kind = "partner connection"
	case api.AgentRunAgentRunRequestedByCredentialKindCiRunner:
		kind = "CI runner"
	case api.AgentRunAgentRunRequestedByCredentialKindAgentOutpost:
		kind = "Agent Outpost"
	case api.AgentRunAgentRunRequestedByCredentialKindDevComputer:
		kind = "dev computer"
	case api.AgentRunAgentRunRequestedByCredentialKindOauthApp:
		kind = "OAuth app"
	}
	if name := stringValue(run.AgentRunRequestedByCredentialDisplayName); name != "" {
		return name + " (" + kind + ")"
	}
	return kind
}

func printAgentRunSummary(w io.Writer, run *api.AgentRunObject, describeMember func(userID string) string) {
	line := func(label, value string) { fmt.Fprintf(w, "%-18s %s\n", label+":", value) }
	line("Agent run", run.AgentRunId.String())
	line("Status", string(run.AgentRunStatus))
	line("Conversation", run.AgentConversationId.String())
	if run.ParentAgentRunId != nil {
		line("Subagent of", run.ParentAgentRunId.String())
	}
	line("Root", run.RootAgentRunId.String())
	line("Template", agentRunsTextOrDash(stringValue(run.AgentTemplateName)))
	if run.Model != nil && run.Speed != nil {
		model := *run.Model + " at "
		if run.ReasoningEffort != nil {
			model += string(*run.ReasoningEffort) + " effort and "
		}
		line("Model", model+string(*run.Speed)+" speed")
	}
	credential := agentRunRequesterCredential(run)
	switch {
	case run.AgentRunRequestedByUserId != nil && credential != "":
		line("Requested by", describeMember(run.AgentRunRequestedByUserId.String())+" through "+credential)
	case run.AgentRunRequestedByUserId != nil:
		line("Requested by", describeMember(run.AgentRunRequestedByUserId.String()))
	case credential != "":
		line("Requested by", credential)
	}
	line("Started from", agentRunStartedFromLabel(run.AgentRunStartedFrom))
	if repositoryURL := stringValue(run.RepositoryUrl); repositoryURL != "" {
		line("Repository URL", repositoryURL)
	}
	if repositoryBranch := stringValue(run.RepositoryBranch); repositoryBranch != "" {
		line("Repository branch", repositoryBranch)
	}
	if repositoryCommitSHA := stringValue(run.RepositoryCommitSha); repositoryCommitSHA != "" {
		line("Repository commit", repositoryCommitSHA)
	}
	line("Created", formatAutomationTime(run.CreatedAt))
	line("Finished", formatOptionalAutomationTime(run.FinishedAt))
	line("Deadline", formatAutomationTime(run.DeadlineAt))
	if code := stringValue(run.AgentRunErrorCode); code != "" {
		if message := stringValue(run.AgentRunErrorMessage); message != "" {
			code += ": " + message
		}
		line("Error", code)
		if nextStep := agentRunsNextSteps[stringValue(run.AgentRunErrorCode)]; nextStep != "" {
			line("Next step", nextStep)
		}
	}
	if runURL := stringValue(run.AgentRunUrl); runURL != "" {
		line("URL", runURL)
	}
}

func printAgentRunRepository(w io.Writer, run *api.AgentRunObject) {
	if repositoryURL := stringValue(run.RepositoryUrl); repositoryURL != "" {
		fmt.Fprintf(w, "Repository URL: %s\n", repositoryURL)
	}
	if repositoryBranch := stringValue(run.RepositoryBranch); repositoryBranch != "" {
		fmt.Fprintf(w, "Repository branch: %s\n", repositoryBranch)
	}
	if repositoryCommitSHA := stringValue(run.RepositoryCommitSha); repositoryCommitSHA != "" {
		fmt.Fprintf(w, "Repository commit: %s\n", repositoryCommitSHA)
	}
}

func printAgentRunContent(w io.Writer, run *api.AgentRunObject) {
	fmt.Fprintf(w, "\nPrompt:\n%s\n", strings.TrimSuffix(run.Prompt, "\n"))
	if message := stringValue(run.FinalMessage); message != "" {
		fmt.Fprintf(w, "\nFinal message:\n%s\n", strings.TrimSuffix(message, "\n"))
	}
	if run.AgentRunOutput != nil {
		if output, err := json.MarshalIndent(run.AgentRunOutput, "", "  "); err == nil {
			fmt.Fprintf(w, "\nOutput:\n%s\n", output)
		}
	}
}

func agentRunsLinePreview(text string) string {
	preview, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if runes := []rune(preview); len(runes) > 60 {
		preview = string(runes[:57]) + "..."
	}
	return preview
}

func agentRunsTextOrDash(value string) string {
	if value == "" {
		return "-"
	}
	return value
}
