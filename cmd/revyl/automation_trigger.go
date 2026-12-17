package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"text/tabwriter"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
)

func parseAutomationRecordID(kind, reference string) (string, error) {
	id, err := uuid.Parse(strings.TrimSpace(reference))
	if err != nil {
		return "", usageErrorf("%q isn't an automation %s ID: pass the ID that 'revyl automation get' or 'revyl automation run list' prints", reference, kind)
	}
	return id.String(), nil
}

func automationTriggerNotFound(triggerID string) error {
	return usageErrorf("no trigger in your organization has ID %s; 'revyl automation get <automation>' lists an automation's triggers", triggerID)
}

func newAutomationTriggerCommand() *cobra.Command {
	trigger := &cobra.Command{
		Use:   "trigger",
		Short: "Add, read, change and remove an automation's triggers",
		Long: `Add, read, change and remove an automation's triggers.

A trigger starts a run of its automation: on a schedule, on a POST to its
incoming webhook URL, when a GitHub pull request is opened or merged, or on a
Slack message, reaction or new public channel. Every automation also has one
manual trigger, which 'revyl automation run start' uses. A trigger is addressed
by its ID, which 'revyl automation get' prints.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	add := &cobra.Command{
		Use:   "add <automation-name|id> --trigger-type <trigger-type>",
		Short: "Add a trigger to an automation",
		Long: `Add a trigger to an automation. --trigger-type says which, and its own flags
configure it:

  schedule          Starts a run when its cron expression comes due.
                    Both --cron and --timezone are required.
  incoming_webhook  Receives POSTs at its own URL (any body up to 256 KiB,
                    optional Idempotency-Key header). The URL is printed only
                    once: it holds a secret token.
  github            Requires --trigger-event pull_request_opened or
                    pull_request_merged and a GitHub connection
                    ('revyl github connect'). Narrow the pull requests with
                    --repository, --branch, --author and --label.
  slack             Requires --trigger-event message, reaction or
                    channel_created and Slack connected in Revyl
                    (Integrations, then Slack). Narrow the events with
                    --channel, --thread, --slack-user, --actor, --reaction,
                    --reacted-message, --message-placement, --message-type,
                    --include-bots and --slack-workspace. Use a channel ID
                    or link, a message timestamp or link, and a member ID
                    (U...) for a person.

Every condition you set must match. For a webhook, the raw body must contain
one of the --contains phrases, contain none of the --excludes phrases and
match the --regex pattern you set; for Slack, the message's text must. Phrase
matching ignores case; RE2 patterns are case-sensitive unless they open with
(?i).

Webhook and GitHub triggers can group events into one run. A batch closes at
the event count, the max wait after its first event, or the quiet period,
whichever comes first. --group-events-by keeps one batch per value. A Slack
message trigger groups with --grouping-window instead: one person's matching
messages in a channel or thread share one run until the window passes without
another match or the group holds 20 messages. A matching message from someone
else or one that would take the group's event data over 100 KiB closes the
group and starts another. --ack-reaction has Revyl react to each top-level
message the trigger matches.

By default, only Slack events Revyl can attribute to a person start runs.
The Revyl app gets messages and reactions only from channels it's in.
channel_created covers new public channels across the workspace. Saving a
trigger checks the channels it names, tries to join them and says which
need /invite @Revyl.

'revyl automation trigger-types' lists every type with what it takes.`,
		Example: `  revyl automation trigger add nightly-smoke --trigger-type schedule --cron "0 9 * * 1-5" --timezone America/Los_Angeles
  revyl automation trigger add nightly-smoke --trigger-type incoming_webhook --contains production --excludes dry_run
  revyl automation trigger add nightly-smoke --trigger-type github --trigger-event pull_request_merged \
    --repository acme/mobile-app --branch main \
    --group-events-max-count 10 --group-events-max-wait 5m \
    --group-events-by repository_full_name --group-events-by base_branch_name
  revyl automation trigger add bug-triage --trigger-type slack --trigger-event message \
    --channel C0123ABCD --message-placement top_level --grouping-window 30s --ack-reaction eyes
  revyl automation trigger add bug-triage --trigger-type slack --trigger-event reaction \
    --channel C0123ABCD --reaction bug`,
		Args: cobra.ExactArgs(1),
		RunE: runAutomationTriggerAdd,
	}
	add.Flags().String("trigger-type", "", "schedule, incoming_webhook, github or slack")
	add.Flags().String("trigger-event", "", "GitHub: pull_request_opened or pull_request_merged; Slack: message, reaction or channel_created (required for both)")
	add.Flags().String("cron", "", "Schedule: five fields (minute, hour, day of month, month, day of week), e.g. \"0 9 * * 1-5\"")
	add.Flags().String("timezone", "", "Schedule: the IANA timezone the cron is read in, e.g. America/Los_Angeles")
	addAutomationTriggerOptionFlags(add, false)
	_ = add.MarkFlagRequired("trigger-type")

	get := &cobra.Command{
		Use:   "get <automation-trigger-id>",
		Short: "Read one trigger",
		Long: `Read one trigger: its type, event, conditions, settings, next fire time and
the automation it belongs to.`,
		Example: "  revyl automation trigger get <automation-trigger-id> --json",
		Args:    cobra.ExactArgs(1),
		RunE:    runAutomationTriggerGet,
	}

	update := &cobra.Command{
		Use:   "update <automation-trigger-id>",
		Short: "Change a trigger in place",
		Long: `Change a trigger in place. It keeps its ID, so its past runs still point at it,
and its type and event can't change. Each flag replaces only the value it names.

On a schedule trigger, pass --cron, --timezone or both. On a GitHub, webhook or
Slack trigger, each condition flag replaces that condition's whole list or
pattern, and --remove-condition drops a condition. On a Slack message trigger,
--grouping-window 0s turns grouping off and --no-ack-reaction stops the
reaction. The manual trigger can't change.

Webhook and GitHub triggers can group events into one run. Turning grouping on
needs --group-events-max-count and --group-events-max-wait. Each grouping flag
changes only what it names; --group-events-quiet-period 0s removes the quiet
period, --group-events-by all puts every event in one batch again, and
--no-group-events turns grouping off. Any change closes a batch the trigger is
collecting, which then runs.`,
		Example: `  revyl automation trigger update <automation-trigger-id> --cron "30 8 * * 1-5"
  revyl automation trigger update <automation-trigger-id> --label ready-for-qa --remove-condition authors
  revyl automation trigger update <automation-trigger-id> --channel C0123ABCD --channel C0456EFGH --no-ack-reaction
  revyl automation trigger update <automation-trigger-id> \
    --contains production --excludes dry_run \
    --group-events-max-count 50 --group-events-max-wait 10m --group-events-quiet-period 30s \
    --group-events-by header:X-Deploy-Source`,
		Args: cobra.ExactArgs(1),
		RunE: runAutomationTriggerUpdate,
	}
	update.Flags().String("cron", "", "Schedule: the new cron expression")
	update.Flags().String("timezone", "", "Schedule: the new IANA timezone")
	addAutomationTriggerOptionFlags(update, true)

	remove := &cobra.Command{
		Use:   "remove <automation-trigger-id>",
		Short: "Remove a trigger",
		Long: `Remove a trigger. Its past runs keep their trigger type and event but no longer point at a
trigger, and an incoming webhook trigger's URL stops working at once. The
manual trigger can't be removed.`,
		Example: "  revyl automation trigger remove <automation-trigger-id>",
		Args:    cobra.ExactArgs(1),
		RunE:    runAutomationTriggerRemove,
	}

	rotate := &cobra.Command{
		Use:   "rotate-incoming-webhook-url <automation-trigger-id>",
		Short: "Give an incoming webhook trigger a new URL",
		Long: `Give an incoming webhook trigger a new URL. The old URL stops working at once,
the new one is printed once, and the trigger keeps its ID.`,
		Example: "  revyl automation trigger rotate-incoming-webhook-url <automation-trigger-id>",
		Args:    cobra.ExactArgs(1),
		RunE:    runAutomationTriggerRotateIncomingWebhookURL,
	}

	trigger.AddCommand(add, get, update, remove, rotate)
	recordAnalyticsDomainBeforeEachRun(trigger, automationTriggerAnalyticsDomain)
	return trigger
}

func addAutomationTriggerFilters(cmd *cobra.Command, query url.Values) error {
	triggerTypes, _ := cmd.Flags().GetStringArray("trigger-type")
	for _, triggerType := range triggerTypes {
		triggerType = strings.TrimSpace(triggerType)
		if !api.AutomationTriggerResponseType(triggerType).Valid() {
			return usageErrorf("--trigger-type needs a type from 'revyl automation trigger-types'; use --trigger-event to narrow it")
		}
		query.Add("trigger_type", triggerType)
	}
	events, _ := cmd.Flags().GetStringArray("trigger-event")
	for _, event := range events {
		query.Add("trigger_event", strings.TrimSpace(event))
	}
	return nil
}

func readAutomationTriggerChanges(cmd *cobra.Command, triggerType api.AutomationTriggerResponseType, event api.AutomationTriggerResponseEvent, current *api.AutomationResult[api.AutomationTriggerResponse]) (api.AutomationTriggerChanges, error) {
	flags := cmd.Flags()
	var changes api.AutomationTriggerChanges
	var currentJSON json.RawMessage
	var grouping *api.AutomationTriggerResponse_EventGrouping
	if current != nil {
		currentJSON = current.JSON
		grouping = current.Value.EventGrouping
	}
	if triggerType == api.AutomationTriggerResponseTypeManual {
		return changes, usageErrorf("the manual trigger has nothing to change")
	}
	if !triggerType.Valid() {
		return changes, usageErrorf("unknown trigger type: see 'revyl automation trigger-types' or run 'revyl upgrade'")
	}
	conditions, err := changedAutomationConditions(cmd, triggerType, event, currentJSON)
	if err != nil {
		return changes, err
	}
	changes.Conditions = conditions
	if changes.AckReaction, err = readAckReaction(cmd, triggerType, event); err != nil {
		return changes, err
	}
	if flags.Changed("cron") || flags.Changed("timezone") {
		if triggerType != api.AutomationTriggerResponseTypeSchedule {
			return changes, usageErrorf("--cron and --timezone configure only a schedule trigger")
		}
		if flags.Changed("cron") {
			cron := strings.TrimSpace(automationStringFlag(cmd, "cron"))
			changes.CronExpression = &cron
		}
		if flags.Changed("timezone") {
			timezone := strings.TrimSpace(automationStringFlag(cmd, "timezone"))
			changes.IanaTimezone = &timezone
		}
	}
	if triggerType == api.AutomationTriggerResponseTypeSchedule && current == nil && (stringValue(changes.CronExpression) == "" || stringValue(changes.IanaTimezone) == "") {
		return changes, usageErrorf("a schedule trigger needs --cron and --timezone, e.g. --cron \"0 9 * * 1-5\" --timezone America/Los_Angeles")
	}
	if err := validateEventGroupingFlags(cmd, current != nil); err != nil {
		return changes, err
	}
	disableGrouping, _ := flags.GetBool("no-group-events")
	if !disableGrouping && !eventGroupingFlagsChanged(cmd) {
		if current != nil && changes.Conditions == nil && changes.CronExpression == nil && changes.IanaTimezone == nil && changes.AckReaction == nil {
			return changes, usageErrorf("nothing to change: pass schedule, condition, event grouping or ack reaction flags")
		}
		return changes, nil
	}
	if triggerType == api.AutomationTriggerResponseTypeSlack {
		return changes, usageErrorf("a Slack trigger doesn't take --group-events-* or --no-group-events: a Slack message trigger groups with --grouping-window")
	}
	if triggerType != api.AutomationTriggerResponseTypeGithub && triggerType != api.AutomationTriggerResponseTypeIncomingWebhook {
		return changes, usageErrorf("only GitHub and webhook triggers can group events")
	}
	switch {
	case disableGrouping:
		changes.EventGrouping = new(api.AutomationTriggerPatchRequest_EventGrouping)
	case triggerType == api.AutomationTriggerResponseTypeGithub:
		changes.EventGrouping, err = applyGithubEventGrouping(cmd, grouping)
	default:
		changes.EventGrouping, err = applyWebhookEventGrouping(cmd, grouping)
	}
	return changes, err
}

func runAutomationTriggerAdd(cmd *cobra.Command, args []string) error {
	triggerType := api.AutomationTriggerResponseType(strings.TrimSpace(automationStringFlag(cmd, "trigger-type")))
	event := api.AutomationTriggerResponseEvent(strings.TrimSpace(automationStringFlag(cmd, "trigger-event")))
	switch triggerType {
	case api.AutomationTriggerResponseTypeManual:
		return usageErrorf("every automation already has its one manual trigger: start a run with 'revyl automation run start <automation-name|id>'")
	case api.AutomationTriggerResponseTypeGithub:
		if !api.GithubTriggerEvent(event).Valid() {
			return usageErrorf("--trigger-type github needs --trigger-event pull_request_opened or pull_request_merged")
		}
	case api.AutomationTriggerResponseTypeSlack:
		if !api.SlackTriggerEvent(event).Valid() {
			return usageErrorf("--trigger-type slack needs --trigger-event message, reaction or channel_created")
		}
	case api.AutomationTriggerResponseTypeSchedule, api.AutomationTriggerResponseTypeIncomingWebhook:
		if cmd.Flags().Changed("trigger-event") {
			return usageErrorf("--trigger-event is only for a GitHub or Slack trigger")
		}
	default:
		return usageErrorf("--trigger-type needs schedule, incoming_webhook, github or slack; see 'revyl automation trigger-types' or run 'revyl upgrade'")
	}
	changes, err := readAutomationTriggerChanges(cmd, triggerType, event, nil)
	if err != nil {
		return err
	}
	request := api.AutomationTriggerAddition{Type: triggerType, Event: event, AutomationTriggerChanges: changes}

	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	automation, err := resolveAutomation(cmd, client, automationTriggerAnalyticsDomain, args[0])
	if err != nil {
		return err
	}
	added, err := client.AddAutomationTrigger(cmd.Context(), automation.Value.Id.String(), request)
	if err != nil {
		return automationRequestError(cmd, automationTriggerAnalyticsDomain, "add trigger", err)
	}
	recordAutomationOutcome(cmd, automationTriggerAnalyticsDomain, "added", added.Value.Id.String())
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, added)
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Added %s trigger %s to automation %s.\n", describeTriggerTypeAndEvent(added.Value.Type, added.Value.Event), added.Value.Id, automation.Value.Name)
	for _, line := range describeAutomationTrigger(added.Value.Trigger()) {
		fmt.Fprintf(out, "  %s\n", line)
	}
	printSlackChannelAccess(cmd, added.Value.SlackChannelAccess)
	if webhookURL := stringValue(added.Value.IncomingWebhookUrl); webhookURL != "" {
		fmt.Fprintf(out, "\nIncoming webhook URL:\n%s\n", webhookURL)
		fmt.Fprintf(automationProgress(cmd), "\nThis is the only time Revyl shows this URL: it holds a secret token, so keep it like a password. Matching POSTs start a run or join a collecting batch.\nIf it leaks, replace it with: revyl automation trigger rotate-incoming-webhook-url %s\n", added.Value.Id)
	}
	return nil
}

func readAutomationTrigger(cmd *cobra.Command, client *api.Client, reference string) (*api.AutomationResult[api.AutomationTriggerResponse], error) {
	triggerID, err := parseAutomationRecordID("trigger", reference)
	if err != nil {
		return nil, err
	}
	trigger, err := client.GetAutomationTrigger(cmd.Context(), triggerID)
	if isAutomationResourceNotFound(err) {
		return nil, automationTriggerNotFound(triggerID)
	}
	if err != nil {
		return nil, automationRequestError(cmd, automationTriggerAnalyticsDomain, "read trigger", err)
	}
	return trigger, nil
}

func printAutomationTrigger(cmd *cobra.Command, trigger *api.AutomationTriggerResponse, automationName string) {
	table := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintf(table, "Trigger\t%s\n", trigger.Id)
	fmt.Fprintf(table, "Type\t%s\n", trigger.Type)
	if trigger.Event != nil {
		fmt.Fprintf(table, "Event\t%s\n", *trigger.Event)
	}
	if automationName != "" {
		fmt.Fprintf(table, "Automation\t%s (%s)\n", automationName, trigger.AutomationId)
	} else {
		fmt.Fprintf(table, "Automation\t%s\n", trigger.AutomationId)
	}
	printAutomationTriggerLines(table, "Conditions", describeAutomationTriggerConditions(*trigger))
	printAutomationTriggerLines(table, "Settings", describeAutomationTriggerSettings(*trigger))
	fmt.Fprintf(table, "Added\t%s\n", formatAutomationTime(trigger.CreatedAt))
	_ = table.Flush()
}

func printAutomationTriggerLines(table io.Writer, label string, lines []string) {
	for index, line := range lines {
		if index > 0 {
			label = ""
		}
		fmt.Fprintf(table, "%s\t%s\n", label, line)
	}
}

func runAutomationTriggerGet(cmd *cobra.Command, args []string) error {
	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	trigger, err := readAutomationTrigger(cmd, client, args[0])
	if err != nil {
		return err
	}
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, trigger)
	}
	automation, err := client.GetAutomation(cmd.Context(), trigger.Value.AutomationId.String())
	if err != nil {
		return automationRequestError(cmd, automationTriggerAnalyticsDomain, "read the trigger's automation", err)
	}
	printAutomationTrigger(cmd, &trigger.Value, automation.Value.Name)
	return nil
}

func runAutomationTriggerUpdate(cmd *cobra.Command, args []string) error {
	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	trigger, err := readAutomationTrigger(cmd, client, args[0])
	if err != nil {
		return err
	}
	changes, err := readAutomationTriggerChanges(cmd, trigger.Value.Type, api.AutomationTriggerResponseEvent(stringValue(trigger.Value.Event)), trigger)
	if err != nil {
		return err
	}
	updated, err := client.UpdateAutomationTrigger(cmd.Context(), trigger.Value.Id.String(), changes)
	if err != nil {
		return automationRequestError(cmd, automationTriggerAnalyticsDomain, "update trigger", err)
	}
	recordAutomationOutcome(cmd, automationTriggerAnalyticsDomain, "updated", "")
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, updated)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Updated %s trigger %s.\n", describeTriggerTypeAndEvent(updated.Value.Type, updated.Value.Event), updated.Value.Id)
	for _, line := range describeAutomationTrigger(updated.Value.Trigger()) {
		fmt.Fprintf(cmd.OutOrStdout(), "  %s\n", line)
	}
	printSlackChannelAccess(cmd, updated.Value.SlackChannelAccess)
	return nil
}

func runAutomationTriggerRemove(cmd *cobra.Command, args []string) error {
	triggerID, err := parseAutomationRecordID("trigger", args[0])
	if err != nil {
		return err
	}
	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	err = client.RemoveAutomationTrigger(cmd.Context(), triggerID)
	if isAutomationResourceNotFound(err) {
		return automationTriggerNotFound(triggerID)
	}
	if err != nil {
		return automationRequestError(cmd, automationTriggerAnalyticsDomain, "remove trigger", err)
	}
	recordAutomationOutcome(cmd, automationTriggerAnalyticsDomain, "removed", "")
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, automationTriggerRemovedOutput{ID: triggerID, Removed: true})
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Removed trigger %s. Its past runs keep their trigger type and event, and any incoming webhook URL it had no longer works.\n", triggerID)
	return nil
}

// automationTriggerRemovedOutput is the --json output of trigger remove, which
// has no object left to print.
type automationTriggerRemovedOutput struct {
	ID      string `json:"id"`
	Removed bool   `json:"removed"`
}

func runAutomationTriggerRotateIncomingWebhookURL(cmd *cobra.Command, args []string) error {
	triggerID, err := parseAutomationRecordID("trigger", args[0])
	if err != nil {
		return err
	}
	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	rotated, err := client.RotateAutomationIncomingWebhookURL(cmd.Context(), triggerID)
	if isAutomationResourceNotFound(err) {
		return automationTriggerNotFound(triggerID)
	}
	if err != nil {
		return automationRequestError(cmd, automationTriggerAnalyticsDomain, "rotate incoming webhook URL", err)
	}
	recordAutomationOutcome(cmd, automationTriggerAnalyticsDomain, "incoming_webhook_url_rotated", "")
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, rotated)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Trigger %s has a new incoming webhook URL, and its old one stopped working:\n%s\n", rotated.Value.Id, stringValue(rotated.Value.IncomingWebhookUrl))
	fmt.Fprintln(automationProgress(cmd), "\nThis is the only time Revyl shows this URL: it holds a secret token, so keep it like a password.")
	return nil
}

func newAutomationTriggerTypesCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "trigger-types",
		Short: "List trigger types, events, availability and conditions",
		Long: `List every trigger type and event with its conditions and settings, whether
your organization can use it, and what an unavailable one needs first.

With --json, stdout is the catalog as Revyl serves it, with a JSON Schema
for each trigger.`,
		Example: `  revyl automation trigger-types
  revyl automation trigger-types --json`,
		Args: cobra.NoArgs,
		RunE: runAutomationTriggerTypes,
	}
}

func runAutomationTriggerTypes(cmd *cobra.Command, _ []string) error {
	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return err
	}
	triggerTypes, err := client.ListAutomationTriggerTypes(cmd.Context())
	if err != nil {
		return automationRequestError(cmd, automationTriggerAnalyticsDomain, "list trigger types", err)
	}
	if commandJSONRequested(cmd) {
		return writeAutomationJSON(cmd, triggerTypes)
	}
	rows := make([][]string, 0, len(triggerTypes.Value))
	for _, triggerType := range triggerTypes.Value {
		available := "yes"
		if !triggerType.IsAvailable {
			available = "no"
			if reason := stringValue(triggerType.UnavailableReason); reason != "" {
				available += ": " + reason
			}
		}
		rows = append(rows, []string{string(triggerType.Type), stringValue(triggerType.Event), available, describeJSONSchemaFields(triggerType.TriggerJsonSchema, "type", "event")})
	}
	printAutomationTable(cmd.OutOrStdout(), []string{"TRIGGER TYPE", "EVENT", "AVAILABLE", "SETTINGS"}, rows)
	return nil
}

func automationStringFlag(cmd *cobra.Command, name string) string {
	value, _ := cmd.Flags().GetString(name)
	return value
}
