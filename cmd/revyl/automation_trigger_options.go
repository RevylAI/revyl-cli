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
	flag             string
	condition        string
	triggerTypes     []api.AutomationTriggerResponseType
	legacyFlag       string
	legacyFilterType string
	usage            string
}

var automationConditionFlags = []automationConditionFlag{
	{flag: "repository", condition: "repositories", triggerTypes: []api.AutomationTriggerResponseType{"github"}, legacyFlag: "pull-request-repository", legacyFilterType: "pull_request_repository_is_any_of", usage: "GitHub: only pull requests in this repository, as owner/name; repeat for several"},
	{flag: "branch", condition: "branches", triggerTypes: []api.AutomationTriggerResponseType{"github"}, legacyFlag: "pull-request-base-branch", legacyFilterType: "pull_request_base_branch_is_any_of", usage: "GitHub: only pull requests into this base branch; repeat for several"},
	{flag: "author", condition: "authors", triggerTypes: []api.AutomationTriggerResponseType{"github"}, legacyFlag: "pull-request-author", legacyFilterType: "pull_request_author_is_any_of", usage: "GitHub: only pull requests opened by this GitHub login; repeat for several"},
	{flag: "label", condition: "labels", triggerTypes: []api.AutomationTriggerResponseType{"github"}, legacyFlag: "pull-request-label", legacyFilterType: "pull_request_has_any_label", usage: "GitHub: only pull requests carrying this label; repeat for several"},
	{flag: "contains", condition: "contains", triggerTypes: []api.AutomationTriggerResponseType{"incoming_webhook"}, legacyFlag: "request-body-contains", legacyFilterType: "request_body_contains_any_of", usage: "Webhook: run only when the raw body contains one of these phrases, in any case; repeat for up to 20 phrases of 1 to 200 characters"},
	{flag: "excludes", condition: "excludes", triggerTypes: []api.AutomationTriggerResponseType{"incoming_webhook"}, legacyFlag: "request-body-excludes", legacyFilterType: "request_body_contains_none_of", usage: "Webhook: skip a request whose raw body contains any of these phrases, in any case; repeat for up to 20 phrases of 1 to 200 characters"},
	{flag: "regex", condition: "regex", triggerTypes: []api.AutomationTriggerResponseType{"incoming_webhook"}, legacyFlag: "request-body-matches", legacyFilterType: "request_body_matches_pattern", usage: "Webhook: run only when the raw body matches this RE2 pattern, case-sensitive unless it opens with (?i); 1 to 1,000 characters"},
}

var eventGroupingFlagNames = []string{"group-events-max-count", "group-events-max-wait", "group-events-quiet-period", "group-events-by"}

var webhookGroupByPointerPattern = regexp.MustCompile(`^(/([^~/]|~[01])*)+$`)
var webhookGroupByHeaderPattern = regexp.MustCompile("^[!#$%&'*+\\-.^_`|~0-9A-Za-z]+$")

func addAutomationTriggerOptionFlags(cmd *cobra.Command, update bool) {
	flags := cmd.Flags()
	var conditionNames []string
	for _, option := range automationConditionFlags {
		conditionNames = append(conditionNames, option.condition)
		if option.condition == "regex" {
			flags.String(option.flag, "", option.usage)
		} else {
			flags.StringArray(option.flag, nil, option.usage)
		}
		if option.legacyFlag != "" {
			flags.Var(flags.Lookup(option.flag).Value, option.legacyFlag, option.usage)
			_ = flags.MarkHidden(option.legacyFlag)
		}
	}
	if update {
		flags.StringArray("remove-condition", nil, "Drop one condition: "+strings.Join(conditionNames, ", ")+"; repeat for several")
		flags.StringArray("remove-filter", nil, "Drop a filter by its legacy name")
		_ = flags.MarkHidden("remove-filter")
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

func changedAutomationConditions(cmd *cobra.Command, triggerType api.AutomationTriggerResponseType, currentJSON json.RawMessage) (map[string]api.JsonValue, error) {
	flags := cmd.Flags()
	removed, _ := flags.GetStringArray("remove-condition")
	legacyRemoved, _ := flags.GetStringArray("remove-filter")
	for _, filterType := range legacyRemoved {
		filterType = strings.TrimSpace(filterType)
		index := slices.IndexFunc(automationConditionFlags, func(option automationConditionFlag) bool {
			return option.legacyFilterType == filterType && filterType != ""
		})
		if index < 0 {
			return nil, usageErrorf("unknown filter: use --remove-condition with a name from 'revyl automation trigger-types'")
		}
		removed = append(removed, automationConditionFlags[index].condition)
	}
	conditions := make(map[string]api.JsonValue)
	for name, condition := range gjson.GetBytes(currentJSON, "conditions").Map() {
		conditions[name] = json.RawMessage(condition.Raw)
	}
	for index, name := range removed {
		name = strings.TrimSpace(name)
		removed[index] = name
		if !slices.ContainsFunc(automationConditionFlags, func(option automationConditionFlag) bool {
			return option.condition == name && slices.Contains(option.triggerTypes, triggerType)
		}) {
			return nil, usageErrorf("--remove-condition needs a condition for this trigger; see 'revyl automation trigger-types'")
		}
		delete(conditions, name)
	}
	changed := len(removed) != 0
	for _, option := range automationConditionFlags {
		if !flags.Changed(option.flag) && !flags.Changed(option.legacyFlag) {
			continue
		}
		if !slices.Contains(option.triggerTypes, triggerType) {
			return nil, usageErrorf("--%s doesn't apply to this trigger; see 'revyl automation trigger-types' for its conditions", option.flag)
		}
		if slices.Contains(removed, option.condition) {
			return nil, usageErrorf("can't set --%s and remove %s at the same time", option.flag, option.condition)
		}
		value, err := option.readCondition(cmd, triggerType)
		if err != nil {
			return nil, err
		}
		conditions[option.condition] = value
		changed = true
	}
	if !changed {
		return nil, nil
	}
	return conditions, nil
}

func (option automationConditionFlag) readCondition(cmd *cobra.Command, triggerType api.AutomationTriggerResponseType) (api.JsonValue, error) {
	if option.condition == "regex" {
		pattern := automationStringFlag(cmd, option.flag)
		if pattern == "" || utf8.RuneCountInString(pattern) > 1000 || strings.ContainsRune(pattern, '\x00') {
			return nil, usageErrorf("--regex needs a pattern of 1 to 1,000 characters without NUL")
		}
		return pattern, nil
	}
	values, _ := cmd.Flags().GetStringArray(option.flag)
	if triggerType == api.AutomationTriggerResponseTypeIncomingWebhook {
		if len(values) < 1 || len(values) > 20 {
			return nil, usageErrorf("--%s takes 1 to 20 phrases", option.flag)
		}
		for _, phrase := range values {
			if strings.TrimSpace(phrase) == "" || utf8.RuneCountInString(phrase) > 200 || strings.ContainsRune(phrase, '\x00') {
				return nil, usageErrorf("--%s needs nonblank phrases of 1 to 200 characters without NUL", option.flag)
			}
		}
		return values, nil
	}
	unique := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, usageErrorf("--%s takes a nonblank value", option.flag)
		}
		if !slices.Contains(unique, value) {
			unique = append(unique, value)
		}
	}
	return unique, nil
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

func applyGithubEventGrouping(cmd *cobra.Command, grouping *api.AutomationTriggerResponse_EventGrouping) (*api.AutomationTriggerConfigUpdateRequest_EventGrouping, error) {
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
	var updated api.AutomationTriggerConfigUpdateRequest_EventGrouping
	if err := updated.FromGithubPullRequestEventGrouping(current); err != nil {
		return nil, err
	}
	return &updated, nil
}

func applyWebhookEventGrouping(cmd *cobra.Command, grouping *api.AutomationTriggerResponse_EventGrouping) (*api.AutomationTriggerConfigUpdateRequest_EventGrouping, error) {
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
	var updated api.AutomationTriggerConfigUpdateRequest_EventGrouping
	if err := updated.FromIncomingWebhookEventGrouping(current); err != nil {
		return nil, err
	}
	return &updated, nil
}
