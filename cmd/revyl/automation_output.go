package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/revyl/cli/internal/api"
)

// Human output in this file writes with fmt rather than the ui package, whose
// output feeds failure analytics: names, descriptions, filters and event
// payloads are customer content, and an incoming webhook URL is a credential.

func formatAutomationTime(value time.Time) string {
	return value.Local().Format("2006-01-02 15:04:05 MST")
}

func formatOptionalAutomationTime(value *time.Time) string {
	if value == nil {
		return "-"
	}
	return formatAutomationTime(*value)
}

func automationOnOff(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off"
}

func printAutomationTable(w io.Writer, headers []string, rows [][]string) {
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, strings.Join(headers, "\t"))
	for _, row := range rows {
		fmt.Fprintln(table, strings.Join(row, "\t"))
	}
	_ = table.Flush()
}

func describeAutomationAction(actionType string, config any) string {
	if actionType == automationActionTypeRunTest {
		if encoded, err := json.Marshal(config); err == nil {
			var runTestConfig api.RunTestActionConfig
			if err := json.Unmarshal(encoded, &runTestConfig); err == nil {
				return fmt.Sprintf("run_test: starts test %s", runTestConfig.TestId)
			}
		}
	}
	if actionType == automationActionTypeRunAgent {
		if runAgentConfig, ok := runAgentActionConfigOf(config); ok {
			return "Run Revyl agent: " + automationTableValue(runAgentConfig.Prompt)
		}
	}
	return actionType + ": " + automationRawJSON(config)
}

func runAgentActionConfigOf(config any) (api.RunAgentActionConfig, bool) {
	var runAgentConfig api.RunAgentActionConfig
	encoded, err := json.Marshal(config)
	if err != nil {
		return runAgentConfig, false
	}
	return runAgentConfig, json.Unmarshal(encoded, &runAgentConfig) == nil
}

// describeAgentRepository is the repository a run_agent action checks out,
// in the words of the web app's Repository fact.
func describeAgentRepository(config any) string {
	runAgentConfig, ok := runAgentActionConfigOf(config)
	if !ok {
		return automationRawJSON(config)
	}
	if runAgentConfig.RepositoryUrl == nil {
		return "none"
	}
	if runAgentConfig.RepositoryBranch == nil {
		return escapeControlCharacters(*runAgentConfig.RepositoryUrl) + " on its default branch"
	}
	return escapeControlCharacters(*runAgentConfig.RepositoryUrl + " on " + *runAgentConfig.RepositoryBranch)
}

// describeAutomationRunAs names whom a run_agent automation or run acts as.
func describeAutomationRunAs(kind string, userID *uuid.UUID, describeMember func(userID string) string) string {
	if kind == automationRunAsOrganization {
		return "Organization"
	}
	if userID == nil {
		return "you"
	}
	return describeMember(userID.String())
}

// organizationMemberDescriber names members of the caller's organization from
// its current members, as the web app does, looking each one up once.
func organizationMemberDescriber(ctx context.Context, client *api.Client) func(userID string) string {
	described := map[string]string{}
	return func(userID string) string {
		if description, ok := described[userID]; ok {
			return description
		}
		description := describeOrganizationMember(ctx, client, userID)
		described[userID] = description
		return description
	}
}

func describeOrganizationMember(ctx context.Context, client *api.Client, userID string) string {
	members, err := client.ListOrganizationMembers(ctx, userID, 25)
	if err != nil {
		return "user " + userID + " (couldn't look up the organization's members)"
	}
	for _, member := range members.Members {
		if member.UserId != userID {
			continue
		}
		if email := stringValue(member.Email); email != "" {
			return fmt.Sprintf("%s <%s>", member.DisplayName, email)
		}
		return member.DisplayName
	}
	return "a former member"
}

func printAutomationSummary(ctx context.Context, client *api.Client, w io.Writer, automation *api.AutomationResponse) {
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(table, "Automation\t%s\n", automation.Name)
	fmt.Fprintf(table, "ID\t%s\n", automation.Id)
	fmt.Fprintf(table, "Status\t%s\n", automationOnOff(automation.IsEnabled))
	pinned := "no"
	if automation.IsPinned {
		pinned = "yes"
	}
	fmt.Fprintf(table, "Pinned\t%s\n", pinned)
	fmt.Fprintf(table, "Tags\t%s\n", automationTagsSummary(automation.Tags))
	fmt.Fprintf(table, "Action\t%s\n", describeAutomationAction(string(automation.ActionType), automation.ActionConfig))
	if automation.ActionType == api.AutomationResponseActionType(automationActionTypeRunAgent) {
		kind := ""
		if automation.RunAsPrincipalKind != nil {
			kind = string(*automation.RunAsPrincipalKind)
		}
		fmt.Fprintf(table, "Runs as\t%s\n", describeAutomationRunAs(kind, automation.RunAsUserId, organizationMemberDescriber(ctx, client)))
		fmt.Fprintf(table, "Repository\t%s\n", describeAgentRepository(automation.ActionConfig))
	}
	if description := stringValue(automation.Description); description != "" {
		fmt.Fprintf(table, "Description\t%s\n", description)
	}
	if automation.LastRun != nil {
		run := automation.LastRun
		fmt.Fprintf(table, "Last run\t%s, %s, started by %s trigger at %s\n", run.Id, run.RunStatus, run.TriggerType, formatAutomationTime(run.CreatedAt))
	} else {
		fmt.Fprintf(table, "Last run\tnone yet\n")
	}
	_ = table.Flush()

	var triggers []api.AutomationTriggerResponse
	if automation.Triggers != nil {
		triggers = *automation.Triggers
	}
	fmt.Fprintf(w, "\nTriggers (%d)\n", len(triggers))
	for _, trigger := range triggers {
		fmt.Fprintf(w, "  %s  %s\n", trigger.TriggerType, trigger.Id)
		for _, line := range describeAutomationTrigger(trigger) {
			fmt.Fprintf(w, "      %s\n", line)
		}
	}
}

func printAutomationList(w io.Writer, automations []api.AutomationResponse) {
	rows := make([][]string, 0, len(automations))
	for _, automation := range automations {
		pinned := "-"
		if automation.IsPinned {
			pinned = "yes"
		}
		lastRun := "-"
		if automation.LastRun != nil {
			lastRun = fmt.Sprintf("%s %s", automation.LastRun.RunStatus, formatAutomationTime(automation.LastRun.CreatedAt))
		}
		rows = append(rows, []string{pinned, automation.Name, automationOnOff(automation.IsEnabled), automationTagsSummary(automation.Tags), automationTriggerTypesSummary(automation.Triggers), lastRun, automation.Id.String()})
	}
	printAutomationTable(w, []string{"PINNED", "NAME", "STATUS", "TAGS", "TRIGGERS", "LAST RUN", "ID"}, rows)
}

func automationTagsSummary(tags []api.AutomationTagResponse) string {
	if len(tags) == 0 {
		return "-"
	}
	tagNames := make([]string, 0, len(tags))
	for _, tag := range tags {
		tagNames = append(tagNames, escapeControlCharacters(tag.Name))
	}
	return strings.Join(tagNames, ", ")
}

func automationTriggerTypesSummary(triggers *[]api.AutomationTriggerResponse) string {
	if triggers == nil || len(*triggers) == 0 {
		return "-"
	}
	counts := map[string]int{}
	var order []string
	for _, trigger := range *triggers {
		triggerType := string(trigger.TriggerType)
		if counts[triggerType] == 0 {
			order = append(order, triggerType)
		}
		counts[triggerType]++
	}
	parts := make([]string, 0, len(order))
	for _, triggerType := range order {
		if counts[triggerType] > 1 {
			parts = append(parts, fmt.Sprintf("%s x%d", triggerType, counts[triggerType]))
		} else {
			parts = append(parts, triggerType)
		}
	}
	return strings.Join(parts, ", ")
}

// describeAutomationTrigger is a trigger's config and next fire time, one line each.
func describeAutomationTrigger(trigger api.AutomationTriggerResponse) []string {
	var lines []string
	switch trigger.TriggerType {
	case api.AutomationTriggerResponseTriggerTypeSchedule:
		config, err := trigger.TriggerConfig.AsScheduleTriggerConfig()
		if err != nil {
			lines = append(lines, "config: "+automationRawJSON(trigger.TriggerConfig))
			break
		}
		lines = append(lines, fmt.Sprintf("cron %q in %s", config.CronExpression, config.IanaTimezone))
	case api.AutomationTriggerResponseTriggerTypeManual:
		lines = append(lines, "starts a run with 'revyl automation run start', or Run in Revyl")
	case api.AutomationTriggerResponseTriggerTypeIncomingWebhook:
		lines = append(lines, "receives POSTs at its incoming webhook URL, which was printed once when it was added or rotated")
		config, err := trigger.TriggerConfig.AsIncomingWebhookTriggerConfig()
		if err != nil {
			lines = append(lines, "config: "+automationRawJSON(trigger.TriggerConfig))
			break
		}
		lines = append(lines, describeIncomingWebhookFilters(config)...)
		if grouping := config.EventGrouping; grouping != nil {
			var groupBy []string
			if grouping.GroupBy != nil {
				for _, selector := range *grouping.GroupBy {
					header, headerErr := selector.AsIncomingWebhookRequestHeaderSelector()
					pointer, pointerErr := selector.AsIncomingWebhookRequestBodyPointerSelector()
					switch {
					case headerErr == nil && header.RequestHeaderName != "":
						groupBy = append(groupBy, "header:"+header.RequestHeaderName)
					case pointerErr == nil:
						groupBy = append(groupBy, pointer.RequestBodyPointer)
					default:
						groupBy = append(groupBy, automationRawJSON(selector))
					}
				}
			}
			lines = append(lines, describeAutomationEventGrouping(grouping.MaxEventCount, grouping.MaxWaitSeconds, grouping.QuietPeriodSeconds, groupBy))
		}
	case api.AutomationTriggerResponseTriggerTypeGithubPullRequestOpened, api.AutomationTriggerResponseTriggerTypeGithubPullRequestMerged:
		config, err := trigger.TriggerConfig.AsGithubPullRequestTriggerConfig()
		if err != nil {
			lines = append(lines, "config: "+automationRawJSON(trigger.TriggerConfig))
			break
		}
		lines = append(lines, describePullRequestFilters(config)...)
		if grouping := config.EventGrouping; grouping != nil {
			var groupBy []string
			if grouping.GroupBy != nil {
				for _, field := range *grouping.GroupBy {
					groupBy = append(groupBy, string(field))
				}
			}
			lines = append(lines, describeAutomationEventGrouping(grouping.MaxEventCount, grouping.MaxWaitSeconds, grouping.QuietPeriodSeconds, groupBy))
		}
	default:
		lines = append(lines, "config: "+automationRawJSON(trigger.TriggerConfig))
	}
	if trigger.NextFireAt != nil {
		lines = append(lines, "next fires "+formatAutomationTime(*trigger.NextFireAt))
	}
	return lines
}

func describeIncomingWebhookFilters(config api.IncomingWebhookTriggerConfig) []string {
	if config.Filters == nil || len(*config.Filters) == 0 {
		return []string{"no request body filters"}
	}
	lines := make([]string, 0, len(*config.Filters))
	for _, filter := range *config.Filters {
		filterValue, err := filter.ValueByDiscriminator()
		if err != nil {
			lines = append(lines, "filter: "+automationRawJSON(filter))
			continue
		}
		switch filterValue := filterValue.(type) {
		case api.RequestBodyContainsAnyOfFilter:
			lines = append(lines, fmt.Sprintf("request body contains any of (case-insensitive): %q", filterValue.Phrases))
		case api.RequestBodyContainsNoneOfFilter:
			lines = append(lines, fmt.Sprintf("request body contains none of (case-insensitive): %q", filterValue.Phrases))
		case api.RequestBodyMatchesPatternFilter:
			lines = append(lines, fmt.Sprintf("request body matches pattern: %q", filterValue.Pattern))
		}
	}
	return lines
}

func describeAutomationEventGrouping(maxEventCount, maxWaitSeconds int, quietPeriodSeconds *int, groupBy []string) string {
	quietPeriod := "off"
	if quietPeriodSeconds != nil {
		quietPeriod = (time.Duration(*quietPeriodSeconds) * time.Second).String()
	}
	groupByDescription := "all events"
	if len(groupBy) > 0 {
		groupByDescription = escapeControlCharacters(strings.Join(groupBy, ", "))
	}
	return fmt.Sprintf("event grouping: max %d events, max wait %s, quiet period %s, group by %s", maxEventCount, time.Duration(maxWaitSeconds)*time.Second, quietPeriod, groupByDescription)
}

func describePullRequestFilters(config api.GithubPullRequestTriggerConfig) []string {
	if config.Filters == nil || len(*config.Filters) == 0 {
		return []string{"every pull request the GitHub connection delivers"}
	}
	lines := make([]string, 0, len(*config.Filters))
	for _, item := range *config.Filters {
		filterType, values, known := pullRequestFilterValues(item)
		if !known {
			lines = append(lines, "filter: "+automationRawJSON(item))
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: %s", pullRequestFilterLabel(filterType), strings.Join(values, ", ")))
	}
	return lines
}

func automationRawJSON(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("%v", value)
	}
	return string(encoded)
}

// describeJSONSchemaFields names a config's fields from its JSON Schema, and
// the variants of any field that is a list of tagged values, such as a
// trigger's filter types.
func describeJSONSchemaFields(schema map[string]any) string {
	properties, _ := schema["properties"].(map[string]any)
	if len(properties) == 0 {
		return "none"
	}
	required := map[string]bool{}
	if names, ok := schema["required"].([]any); ok {
		for _, name := range names {
			if text, ok := name.(string); ok {
				required[text] = true
			}
		}
	}
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		part := name
		if !required[name] {
			part += " (optional)"
		}
		if variants := jsonSchemaListVariants(properties[name]); len(variants) > 0 {
			part += ": " + strings.Join(variants, ", ")
		}
		if name == "event_grouping" {
			if grouping := describeJSONSchemaEventGrouping(schema, properties[name]); grouping != "" {
				part += ": " + grouping
			}
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

func describeJSONSchemaEventGrouping(schema map[string]any, property any) string {
	grouping := resolveAutomationJSONSchema(schema, property)
	properties, _ := grouping["properties"].(map[string]any)
	if len(properties) == 0 {
		return ""
	}
	names := make([]string, 0, len(properties))
	for name := range properties {
		if name != "group_by" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	groupBy, _ := properties["group_by"].(map[string]any)
	items := resolveAutomationJSONSchema(schema, groupBy["items"])
	var selectors []string
	if values, ok := items["enum"].([]any); ok {
		for _, value := range values {
			if text, ok := value.(string); ok {
				selectors = append(selectors, text)
			}
		}
	}
	if variants, ok := items["anyOf"].([]any); ok {
		for _, variant := range variants {
			selector := resolveAutomationJSONSchema(schema, variant)
			fields, _ := selector["properties"].(map[string]any)
			for name := range fields {
				selectors = append(selectors, name)
			}
		}
	}
	sort.Strings(selectors)
	names = append(names, "group_by ("+strings.Join(selectors, ", ")+")")
	return strings.Join(names, ", ")
}

func resolveAutomationJSONSchema(schema map[string]any, property any) map[string]any {
	fields, _ := property.(map[string]any)
	if variants, ok := fields["anyOf"].([]any); ok {
		nullable := slices.ContainsFunc(variants, func(variant any) bool {
			candidate, _ := variant.(map[string]any)
			return candidate["type"] == "null"
		})
		if nullable {
			for _, variant := range variants {
				candidate, _ := variant.(map[string]any)
				if candidate["type"] != "null" {
					fields = candidate
					break
				}
			}
		}
	}
	if reference, ok := fields["$ref"].(string); ok && strings.HasPrefix(reference, "#/$defs/") {
		definitions, _ := schema["$defs"].(map[string]any)
		fields, _ = definitions[strings.TrimPrefix(reference, "#/$defs/")].(map[string]any)
	}
	return fields
}

func jsonSchemaListVariants(property any) []string {
	fields, _ := property.(map[string]any)
	items, _ := fields["items"].(map[string]any)
	discriminator, _ := items["discriminator"].(map[string]any)
	mapping, _ := discriminator["mapping"].(map[string]any)
	variants := make([]string, 0, len(mapping))
	for variant := range mapping {
		variants = append(variants, variant)
	}
	sort.Strings(variants)
	return variants
}

func printAutomationRunSummary(ctx context.Context, client *api.Client, w io.Writer, run *api.AutomationRunDetailResponse, devMode bool) {
	describeMember := organizationMemberDescriber(ctx, client)
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(table, "Run\t%s\n", run.Id)
	fmt.Fprintf(table, "Automation\t%s (%s)\n", run.AutomationName, run.AutomationId)
	fmt.Fprintf(table, "Status\t%s\n", run.RunStatus)
	trigger := string(run.TriggerType)
	if run.AutomationTriggerId != nil {
		trigger += " " + run.AutomationTriggerId.String()
	} else {
		trigger += " (trigger since removed)"
	}
	fmt.Fprintf(table, "Trigger\t%s\n", trigger)
	fmt.Fprintf(table, "Trigger events\t%d\n", run.TriggerEventCount)
	if run.EventCollectionClosesAt != nil {
		label := "Stopped collecting events at"
		if string(run.RunStatus) == automationRunStatusCollectingEvents {
			label = "Collects events until"
		}
		fmt.Fprintf(table, "%s\t%s\n", label, formatAutomationTime(*run.EventCollectionClosesAt))
	}
	if string(run.RunStatus) == automationRunStatusFilteredOut && run.FilteredOutByFilterType != nil {
		fmt.Fprintf(table, "Filtered out by\t%s\n", escapeControlCharacters(*run.FilteredOutByFilterType))
	}
	if run.TriggerEvents != nil {
		for _, event := range *run.TriggerEvents {
			fmt.Fprintf(table, "Event\t%s\n", automationTableValue(describeAutomationTriggerEvent(event, describeMember)))
		}
	}
	fmt.Fprintf(table, "Action\t%s\n", describeAutomationAction(string(run.ActionType), run.ActionConfig))
	if run.ActionType == api.AutomationRunDetailResponseActionType(automationActionTypeRunAgent) {
		kind := ""
		if run.RunAsPrincipalKind != nil {
			kind = string(*run.RunAsPrincipalKind)
		}
		fmt.Fprintf(table, "Runs as\t%s\n", describeAutomationRunAs(kind, run.RunAsUserId, describeMember))
		fmt.Fprintf(table, "Repository\t%s\n", describeAgentRepository(run.ActionConfig))
	}
	if run.ProducedTestExecutionId != nil {
		fmt.Fprintf(table, "Produced\ttest execution %s\n", run.ProducedTestExecutionId)
		fmt.Fprintf(table, "Report\t%s\n", organizationTestReportLink(devMode, run.ProducedTestExecutionId.String()))
	}
	if run.ProducedAgentRunId != nil {
		fmt.Fprintf(table, "Produced\tagent run %s\n", run.ProducedAgentRunId)
	}
	fmt.Fprintf(table, "Created\t%s\n", formatAutomationTime(run.CreatedAt))
	fmt.Fprintf(table, "Started\t%s\n", formatOptionalAutomationTime(run.StartedAt))
	fmt.Fprintf(table, "Finished\t%s\n", formatOptionalAutomationTime(run.FinishedAt))
	if code, message := stringValue(run.FailureCode), stringValue(run.FailureMessage); code != "" || message != "" {
		fmt.Fprintf(table, "Failure\t%s\n", strings.TrimPrefix(code+": "+message, ": "))
	}
	_ = table.Flush()
}

// automationTableValue lays out text as a tabwriter table value: each line
// after the first starts in the value column, trailing line breaks are
// dropped, and every other control character is escaped.
func automationTableValue(text string) string {
	lines := strings.Split(strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), "\n")
	for index, line := range lines {
		lines[index] = escapeControlCharacters(line)
	}
	return strings.Join(lines, "\n\t")
}

// escapeControlCharacters writes each control character as its Go escape, so
// text a webhook sender or pull request author wrote can't drive the terminal.
func escapeControlCharacters(text string) string {
	var escaped strings.Builder
	for _, character := range text {
		if !unicode.IsControl(character) {
			escaped.WriteRune(character)
			continue
		}
		quoted := strconv.QuoteRune(character)
		escaped.WriteString(quoted[1 : len(quoted)-1])
	}
	return escaped.String()
}

// describeAutomationTriggerEvent is the event that started a run: the schedule
// slot, the webhook request, the pull request, or who started it by hand.
func describeAutomationTriggerEvent(event api.AutomationTriggerEventResponse, describeMember func(userID string) string) string {
	payload, _ := event.EventPayload.(map[string]any)
	text := func(key string) string {
		value, _ := payload[key].(string)
		return value
	}
	switch event.TriggerType {
	case "schedule":
		return "schedule slot " + text("scheduled_for")
	case "manual":
		if user := text("requested_by_user_id"); user != "" {
			return "started by hand by " + describeMember(user)
		}
		return "started by hand with an API key"
	case "incoming_webhook":
		contentType := text("content_type")
		if contentType == "" {
			contentType = "no content type"
		}
		body := text("request_body_text")
		if raw, ok := payload["request_body_json"]; ok {
			body = automationRawJSON(raw)
		}
		const previewBytes = 200
		if len(body) > previewBytes {
			body = body[:previewBytes] + "... (--json has the whole body)"
		}
		return fmt.Sprintf("webhook POST at %s, %s: %s", formatAutomationTime(event.CreatedAt), contentType, body)
	case "github_pull_request_opened", "github_pull_request_merged":
		number, _ := payload["pull_request_number"].(float64)
		return fmt.Sprintf("%s#%d %q by %s, %s into %s: %s", text("repository_full_name"), int(number), text("pull_request_title"), text("author_github_login"), text("head_branch_name"), text("base_branch_name"), text("pull_request_url"))
	default:
		return fmt.Sprintf("%s at %s: %s", event.TriggerType, formatAutomationTime(event.CreatedAt), automationRawJSON(event.EventPayload))
	}
}
