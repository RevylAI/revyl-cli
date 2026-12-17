package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/tidwall/gjson"

	"github.com/revyl/cli/internal/api"
)

type automationConditionFlag struct {
	flag         string
	condition    string
	triggerTypes []api.AutomationTriggerResponseType
	slackEvents  []api.AutomationTriggerResponseEvent
	usage        string
}

func (option automationConditionFlag) appliesTo(triggerType api.AutomationTriggerResponseType, event api.AutomationTriggerResponseEvent) bool {
	return slices.Contains(option.triggerTypes, triggerType) ||
		(triggerType == api.AutomationTriggerResponseTypeSlack && slices.Contains(option.slackEvents, event))
}

var automationConditionFlags = []automationConditionFlag{
	{flag: "repository", condition: "repositories", triggerTypes: []api.AutomationTriggerResponseType{"github"}, usage: "GitHub: only pull requests in this repository, as owner/name; repeat for several"},
	{flag: "branch", condition: "branches", triggerTypes: []api.AutomationTriggerResponseType{"github"}, usage: "GitHub: only pull requests into this base branch; repeat for several"},
	{flag: "author", condition: "authors", triggerTypes: []api.AutomationTriggerResponseType{"github"}, usage: "GitHub: only pull requests opened by this GitHub login; repeat for several"},
	{flag: "label", condition: "labels", triggerTypes: []api.AutomationTriggerResponseType{"github"}, usage: "GitHub: only pull requests carrying this label; repeat for several"},
	{flag: "slack-workspace", condition: "workspaces", triggerTypes: []api.AutomationTriggerResponseType{api.AutomationTriggerResponseTypeSlack}, usage: "Slack: only events in your connected workspace, by its ID (T...); leaving it out does the same, and a save refuses any other workspace"},
	{flag: "channel", condition: "channels", slackEvents: slackMessageAndReactionEvents, usage: "Slack: only events in this channel, as its ID (C...) or link; repeat for any of several"},
	{flag: "thread", condition: "threads", slackEvents: slackMessageAndReactionEvents, usage: "Slack: only replies in this thread, as a link to a message in it or its parent message's ts; a link also adds its channel to --channel; repeat for any of several"},
	{flag: "slack-user", condition: "users", triggerTypes: []api.AutomationTriggerResponseType{api.AutomationTriggerResponseTypeSlack}, usage: "Slack: only messages this person posted, reactions they added or channels they created, as their member ID (U...); repeat for any of several"},
	{flag: "actor", condition: "actors", triggerTypes: []api.AutomationTriggerResponseType{api.AutomationTriggerResponseTypeSlack}, usage: "Slack: only events this person set off, as their member ID (U...); repeat for any of several"},
	{flag: "reaction", condition: "reactions", slackEvents: slackReactionEventsOnly, usage: "Slack reaction: only this emoji, by name, such as eyes or :white_check_mark:; repeat for any of several"},
	{flag: "reacted-message", condition: "messages", slackEvents: slackReactionEventsOnly, usage: "Slack reaction: only reactions on this message, as its link, or its ts with --channel; a link also adds its channel to --channel; repeat for any of several"},
	{flag: "message-placement", condition: "message_placements", slackEvents: slackMessageAndReactionEvents, usage: "Slack: only top_level messages, or only reply messages in threads"},
	{flag: "message-type", condition: "message_types", slackEvents: slackMessageAndReactionEvents, usage: "Slack: only human messages, or only bot messages, which needs --include-bots"},
	{flag: "include-bots", condition: "include_bots", triggerTypes: []api.AutomationTriggerResponseType{api.AutomationTriggerResponseTypeSlack}, usage: "Slack: let bots' events start runs too, which they don't by default; Revyl's own never do"},
	{flag: "grouping-window", condition: "grouping_window_seconds", slackEvents: slackMessageEventsOnly, usage: "Slack message: group one person's matching messages per channel or thread until this long passes without a match, up to 5m, or at 20 messages; a match from another author or one that would exceed 100 KiB starts a new group"},
	{flag: "contains", condition: "contains", triggerTypes: []api.AutomationTriggerResponseType{"incoming_webhook"}, slackEvents: slackMessageAndReactionEvents, usage: "Webhook (the raw body) or Slack (the message's text): run only when it contains one of these phrases, in any case; repeat for up to 20 phrases of 1 to 200 characters, 250 on Slack"},
	{flag: "excludes", condition: "excludes", triggerTypes: []api.AutomationTriggerResponseType{"incoming_webhook"}, slackEvents: slackMessageAndReactionEvents, usage: "Webhook (the raw body) or Slack (the message's text): skip an event that contains any of these phrases, in any case; repeat for up to 20 phrases of 1 to 200 characters, 250 on Slack"},
	{flag: "regex", condition: "regex", triggerTypes: []api.AutomationTriggerResponseType{"incoming_webhook"}, slackEvents: slackMessageAndReactionEvents, usage: "Webhook (the raw body) or Slack (the message's text): run only when it matches this RE2 pattern, case-sensitive unless it opens with (?i); 1 to 1,000 characters"},
}

var eventGroupingFlagNames = []string{"group-events-max-count", "group-events-max-wait", "group-events-quiet-period", "group-events-by"}

var webhookGroupByPointerPattern = regexp.MustCompile(`^(/([^~/]|~[01])*)+$`)
var webhookGroupByHeaderPattern = regexp.MustCompile("^[!#$%&'*+\\-.^_`|~0-9A-Za-z]+$")

func addAutomationTriggerOptionFlags(cmd *cobra.Command, update bool) {
	flags := cmd.Flags()
	var conditionNames []string
	for _, option := range automationConditionFlags {
		conditionNames = append(conditionNames, option.condition)
		switch option.condition {
		case "regex":
			flags.String(option.flag, "", option.usage)
		case "grouping_window_seconds":
			usage := option.usage
			if update {
				usage += "; 0s turns it off"
			}
			flags.String(option.flag, "", usage)
		case "include_bots":
			usage := option.usage
			if update {
				usage += "; =false leaves bots' events out again"
			}
			flags.Bool(option.flag, false, usage)
		default:
			flags.StringArray(option.flag, nil, option.usage)
		}
	}
	flags.String("ack-reaction", "", "Slack message: the reaction Revyl adds to each top-level message the trigger matches, by emoji name, such as eyes")
	if update {
		flags.Bool("no-ack-reaction", false, "Slack message: stop reacting to the messages the trigger matches")
		flags.StringArray("remove-condition", nil, "Drop one condition: "+strings.Join(conditionNames, ", ")+"; repeat for several")
	}
	cmd.Flags().Int("group-events-max-count", 0, "Turn grouping on and close a batch at this many events, 2 to 100")
	cmd.Flags().String("group-events-max-wait", "", "Close a batch this long after its first event, 10s to 1h; required when turning grouping on")
	quietUsage := "Also close once no event arrives for this long, 10s up to the max wait"
	groupUsage := "One batch per value, up to 4; GitHub: repository_full_name, base_branch_name, author_github_login or pull_request_number; webhook: /json/pointer or header:<name>; repeat for several"
	if update {
		quietUsage += "; 0s removes the quiet period"
		groupUsage += "; replaces the whole list, or use all to put every event in one batch"
		cmd.Flags().Bool("no-group-events", false, "Turn grouping off; can't be used with any other --group-events-* flag")
	}
	cmd.Flags().String("group-events-quiet-period", "", quietUsage)
	cmd.Flags().StringArray("group-events-by", nil, groupUsage)
}

func changedAutomationConditions(cmd *cobra.Command, triggerType api.AutomationTriggerResponseType, event api.AutomationTriggerResponseEvent, currentJSON json.RawMessage) (map[string]api.JsonValue, error) {
	flags := cmd.Flags()
	removed, _ := flags.GetStringArray("remove-condition")
	conditions := make(map[string]api.JsonValue)
	for name, condition := range gjson.GetBytes(currentJSON, "conditions").Map() {
		conditions[name] = json.RawMessage(condition.Raw)
	}
	for index, name := range removed {
		name = strings.TrimSpace(name)
		removed[index] = name
		if !slices.ContainsFunc(automationConditionFlags, func(option automationConditionFlag) bool {
			return option.condition == name && option.appliesTo(triggerType, event)
		}) {
			return nil, usageErrorf("--remove-condition needs a condition for this trigger; see 'revyl automation trigger-types'")
		}
		delete(conditions, name)
	}
	changed := len(removed) != 0
	var linkedChannelIDs []string
	for _, option := range automationConditionFlags {
		if !flags.Changed(option.flag) {
			continue
		}
		if !option.appliesTo(triggerType, event) {
			return nil, usageErrorf("--%s doesn't apply to %s triggers; see 'revyl automation trigger-types' for its conditions", option.flag, describeTriggerTypeAndEvent(triggerType, stringPtrOrNil(string(event))))
		}
		if slices.Contains(removed, option.condition) {
			return nil, usageErrorf("can't set --%s and remove %s at the same time", option.flag, option.condition)
		}
		value, channelIDs, err := option.readCondition(cmd, triggerType)
		if err != nil {
			return nil, err
		}
		conditions[option.condition] = value
		linkedChannelIDs = append(linkedChannelIDs, channelIDs...)
		changed = true
	}
	if !changed {
		return nil, nil
	}
	if triggerType == api.AutomationTriggerResponseTypeSlack {
		if err := normalizeSlackTriggerConditions(conditions, linkedChannelIDs, removed); err != nil {
			return nil, err
		}
	}
	return conditions, nil
}

func (option automationConditionFlag) readCondition(cmd *cobra.Command, triggerType api.AutomationTriggerResponseType) (api.JsonValue, []string, error) {
	switch option.condition {
	case "regex":
		pattern := automationStringFlag(cmd, option.flag)
		if pattern == "" || utf8.RuneCountInString(pattern) > 1000 || strings.ContainsRune(pattern, '\x00') {
			return nil, nil, usageErrorf("--regex needs a pattern of 1 to 1,000 characters without NUL")
		}
		return pattern, nil, nil
	case "include_bots":
		includeBots, _ := cmd.Flags().GetBool(option.flag)
		return includeBots, nil, nil
	case "grouping_window_seconds":
		seconds, err := slackGroupingWindowSeconds(cmd, option.flag)
		return seconds, nil, err
	}
	values, _ := cmd.Flags().GetStringArray(option.flag)
	if option.condition == "threads" || option.condition == "messages" {
		return parseSlackTriggerMessageReferences(option, values)
	}
	if option.condition == "contains" || option.condition == "excludes" {
		maxCharacters := 200
		if triggerType == api.AutomationTriggerResponseTypeSlack {
			maxCharacters = 250
		}
		if len(values) < 1 || len(values) > 20 {
			return nil, nil, usageErrorf("--%s takes 1 to 20 phrases", option.flag)
		}
		for _, phrase := range values {
			if strings.TrimSpace(phrase) == "" || utf8.RuneCountInString(phrase) > maxCharacters || strings.ContainsRune(phrase, '\x00') {
				return nil, nil, usageErrorf("--%s needs nonblank phrases of 1 to %d characters without NUL", option.flag, maxCharacters)
			}
		}
		if triggerType == api.AutomationTriggerResponseTypeSlack {
			values = mergeUnique(nil, values)
		}
		return values, nil, nil
	}
	unique := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, nil, usageErrorf("--%s takes a nonblank value", option.flag)
		}
		if triggerType == api.AutomationTriggerResponseTypeSlack {
			var err error
			if value, err = slackConditionValue(option, value); err != nil {
				return nil, nil, err
			}
		}
		unique = appendUnique(unique, value)
	}
	return unique, nil, nil
}

func eventGroupingFlagsChanged(cmd *cobra.Command) bool {
	return slices.ContainsFunc(eventGroupingFlagNames, cmd.Flags().Changed)
}

func eventGroupingDurationSeconds(cmd *cobra.Command, flag string, allowZero bool) (int, error) {
	duration, err := time.ParseDuration(automationStringFlag(cmd, flag))
	if err != nil || duration%time.Second != 0 {
		return 0, usageErrorf("--%s needs a duration in whole seconds, e.g. 30s, 5m or 1h", flag)
	}
	if allowZero && duration == 0 {
		return 0, nil
	}
	if duration < 10*time.Second || duration > time.Hour {
		return 0, usageErrorf("--%s must be between 10s and 1h", flag)
	}
	return int(duration / time.Second), nil
}

func validateEventGroupingFlags(cmd *cobra.Command, update bool) error {
	if update && cmd.Flags().Changed("no-group-events") && eventGroupingFlagsChanged(cmd) {
		return usageErrorf("--no-group-events can't be used with any --group-events-* flag")
	}
	if cmd.Flags().Changed("group-events-max-count") {
		count, _ := cmd.Flags().GetInt("group-events-max-count")
		if count < 2 || count > 100 {
			return usageErrorf("--group-events-max-count must be between 2 and 100")
		}
	}
	for _, flag := range []string{"group-events-max-wait", "group-events-quiet-period"} {
		if cmd.Flags().Changed(flag) {
			if _, err := eventGroupingDurationSeconds(cmd, flag, update && flag == "group-events-quiet-period"); err != nil {
				return err
			}
		}
	}
	groupBy, _ := cmd.Flags().GetStringArray("group-events-by")
	if len(groupBy) > 4 {
		return usageErrorf("--group-events-by takes up to 4 unique fields")
	}
	seen := map[string]bool{}
	for _, field := range groupBy {
		key := field
		if strings.HasPrefix(field, "header:") {
			key = strings.ToLower(field)
		}
		if seen[key] {
			return usageErrorf("--group-events-by takes unique fields")
		}
		seen[key] = true
		switch {
		case field == "all" && update && len(groupBy) == 1:
		case isGithubEventGroupByField(field):
		case utf8.RuneCountInString(field) <= 512 && webhookGroupByPointerPattern.MatchString(field):
		case strings.HasPrefix(field, "header:") && len(strings.TrimPrefix(field, "header:")) <= 256 && webhookGroupByHeaderPattern.MatchString(strings.TrimPrefix(field, "header:")):
		default:
			return usageErrorf("--group-events-by needs repository_full_name, base_branch_name, author_github_login or pull_request_number for GitHub; /json/pointer or header:<name> for webhook; use all alone on update to reset the list")
		}
	}
	return nil
}

func isGithubEventGroupByField(field string) bool {
	return slices.Contains([]string{"repository_full_name", "base_branch_name", "author_github_login", "pull_request_number"}, field)
}

func applyEventGroupingLimits(cmd *cobra.Command, maxEventCount, maxWaitSeconds *int, quietPeriodSeconds **int) error {
	if *maxEventCount == 0 && (!cmd.Flags().Changed("group-events-max-count") || !cmd.Flags().Changed("group-events-max-wait")) {
		return usageErrorf("turning grouping on needs both --group-events-max-count and --group-events-max-wait")
	}
	if cmd.Flags().Changed("group-events-max-count") {
		*maxEventCount, _ = cmd.Flags().GetInt("group-events-max-count")
	}
	if cmd.Flags().Changed("group-events-max-wait") {
		*maxWaitSeconds, _ = eventGroupingDurationSeconds(cmd, "group-events-max-wait", false)
	}
	if cmd.Flags().Changed("group-events-quiet-period") {
		seconds, _ := eventGroupingDurationSeconds(cmd, "group-events-quiet-period", true)
		*quietPeriodSeconds = nil
		if seconds != 0 {
			*quietPeriodSeconds = &seconds
		}
	}
	if *quietPeriodSeconds != nil && **quietPeriodSeconds > *maxWaitSeconds {
		return usageErrorf("--group-events-quiet-period can't be longer than --group-events-max-wait")
	}
	return nil
}

func applyGithubEventGrouping(cmd *cobra.Command, grouping *api.AutomationTriggerResponse_EventGrouping) (*api.AutomationTriggerPatchRequest_EventGrouping, error) {
	var current api.GithubPullRequestEventGrouping
	if grouping != nil {
		var err error
		current, err = grouping.AsGithubPullRequestEventGrouping()
		if err != nil {
			return nil, fmt.Errorf("read event grouping: %w", err)
		}
	}
	if err := applyEventGroupingLimits(cmd, &current.MaxEventCount, &current.MaxWaitSeconds, &current.QuietPeriodSeconds); err != nil {
		return nil, err
	}
	if cmd.Flags().Changed("group-events-by") {
		fields, _ := cmd.Flags().GetStringArray("group-events-by")
		groupBy := []api.GithubPullRequestEventGroupingGroupBy{}
		for _, field := range fields {
			if field == "all" {
				continue
			}
			if !isGithubEventGroupByField(field) {
				return nil, usageErrorf("GitHub --group-events-by needs repository_full_name, base_branch_name, author_github_login or pull_request_number")
			}
			groupBy = append(groupBy, api.GithubPullRequestEventGroupingGroupBy(field))
		}
		current.GroupBy = &groupBy
	}
	var updated api.AutomationTriggerPatchRequest_EventGrouping
	if err := updated.FromGithubPullRequestEventGrouping(current); err != nil {
		return nil, err
	}
	return &updated, nil
}

func applyWebhookEventGrouping(cmd *cobra.Command, grouping *api.AutomationTriggerResponse_EventGrouping) (*api.AutomationTriggerPatchRequest_EventGrouping, error) {
	var current api.IncomingWebhookEventGrouping
	if grouping != nil {
		var err error
		current, err = grouping.AsIncomingWebhookEventGrouping()
		if err != nil {
			return nil, fmt.Errorf("read event grouping: %w", err)
		}
	}
	if err := applyEventGroupingLimits(cmd, &current.MaxEventCount, &current.MaxWaitSeconds, &current.QuietPeriodSeconds); err != nil {
		return nil, err
	}
	if cmd.Flags().Changed("group-events-by") {
		fields, _ := cmd.Flags().GetStringArray("group-events-by")
		groupBy := []api.IncomingWebhookEventGrouping_GroupBy_Item{}
		for _, field := range fields {
			var selector api.IncomingWebhookEventGrouping_GroupBy_Item
			var err error
			switch {
			case field == "all":
				continue
			case strings.HasPrefix(field, "/"):
				err = selector.FromIncomingWebhookRequestBodyPointerSelector(api.IncomingWebhookRequestBodyPointerSelector{RequestBodyPointer: field})
			case strings.HasPrefix(field, "header:"):
				err = selector.FromIncomingWebhookRequestHeaderSelector(api.IncomingWebhookRequestHeaderSelector{RequestHeaderName: strings.TrimPrefix(field, "header:")})
			default:
				return nil, usageErrorf("webhook --group-events-by needs /json/pointer or header:<name>")
			}
			if err != nil {
				return nil, err
			}
			groupBy = append(groupBy, selector)
		}
		current.GroupBy = &groupBy
	}
	var updated api.AutomationTriggerPatchRequest_EventGrouping
	if err := updated.FromIncomingWebhookEventGrouping(current); err != nil {
		return nil, err
	}
	return &updated, nil
}
