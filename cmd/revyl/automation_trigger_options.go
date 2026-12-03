package main

import (
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
)

var requestBodyFilterFlags = []automationTriggerFilterFlag{
	{flag: "request-body-contains", filterType: "request_body_contains_any_of", usage: "Webhook: run only when the body contains one of these phrases, in any case; repeat for up to 20 phrases of 1 to 200 characters"},
	{flag: "request-body-excludes", filterType: "request_body_contains_none_of", usage: "Webhook: filter out a request whose body contains any of these phrases, in any case; repeat for up to 20 phrases of 1 to 200 characters"},
	{flag: "request-body-matches", filterType: "request_body_matches_pattern", usage: "Webhook: run only when the body matches this RE2 pattern, case-sensitive unless it opens with (?i); 1 to 1,000 characters"},
}

var eventGroupingFlagNames = []string{"group-events-max-count", "group-events-max-wait", "group-events-quiet-period", "group-events-by"}

var webhookGroupByPointerPattern = regexp.MustCompile(`^(/([^~/]|~[01])*)+$`)
var webhookGroupByHeaderPattern = regexp.MustCompile("^[!#$%&'*+\\-.^_`|~0-9A-Za-z]+$")

func addAutomationTriggerOptionFlags(cmd *cobra.Command, update bool) {
	for _, filter := range requestBodyFilterFlags {
		if filter.flag == "request-body-matches" {
			cmd.Flags().String(filter.flag, "", filter.usage)
		} else {
			cmd.Flags().StringArray(filter.flag, nil, filter.usage)
		}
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

func changedRequestBodyFilters(cmd *cobra.Command) (map[string]api.IncomingWebhookTriggerConfig_Filters_Item, error) {
	filters := map[string]api.IncomingWebhookTriggerConfig_Filters_Item{}
	for _, filter := range requestBodyFilterFlags {
		if !cmd.Flags().Changed(filter.flag) {
			continue
		}
		var item api.IncomingWebhookTriggerConfig_Filters_Item
		var err error
		if filter.flag == "request-body-matches" {
			pattern := automationStringFlag(cmd, filter.flag)
			if utf8.RuneCountInString(pattern) < 1 || utf8.RuneCountInString(pattern) > 1000 || strings.ContainsRune(pattern, '\x00') {
				return nil, usageErrorf("--request-body-matches needs a pattern of 1 to 1,000 characters without NUL")
			}
			err = item.FromRequestBodyMatchesPatternFilter(api.RequestBodyMatchesPatternFilter{Pattern: pattern})
		} else {
			phrases, _ := cmd.Flags().GetStringArray(filter.flag)
			if len(phrases) < 1 || len(phrases) > 20 {
				return nil, usageErrorf("--%s takes 1 to 20 phrases", filter.flag)
			}
			for _, phrase := range phrases {
				if strings.TrimSpace(phrase) == "" || utf8.RuneCountInString(phrase) > 200 || strings.ContainsRune(phrase, '\x00') {
					return nil, usageErrorf("--%s needs nonblank phrases of 1 to 200 characters without NUL", filter.flag)
				}
			}
			if filter.flag == "request-body-contains" {
				err = item.FromRequestBodyContainsAnyOfFilter(api.RequestBodyContainsAnyOfFilter{Phrases: phrases})
			} else {
				err = item.FromRequestBodyContainsNoneOfFilter(api.RequestBodyContainsNoneOfFilter{Phrases: phrases})
			}
		}
		if err != nil {
			return nil, err
		}
		filters[filter.filterType] = item
	}
	return filters, nil
}

func mergeRequestBodyFilters(current api.IncomingWebhookTriggerConfig, replaced map[string]api.IncomingWebhookTriggerConfig_Filters_Item, removed []string) (api.IncomingWebhookTriggerConfig, error) {
	if len(replaced) == 0 && len(removed) == 0 {
		return current, nil
	}
	var existing []api.IncomingWebhookTriggerConfig_Filters_Item
	if current.Filters != nil {
		existing = *current.Filters
	}
	for _, filterType := range removed {
		if _, alsoReplaced := replaced[filterType]; alsoReplaced {
			return current, usageErrorf("--remove-filter drops a filter its own flag sets: pass one or the other")
		}
		onTrigger := slices.ContainsFunc(existing, func(item api.IncomingWebhookTriggerConfig_Filters_Item) bool {
			itemType, _ := item.Discriminator()
			return itemType == filterType
		})
		if !onTrigger && !slices.ContainsFunc(requestBodyFilterFlags, func(filter automationTriggerFilterFlag) bool { return filter.filterType == filterType }) {
			return current, usageErrorf("--remove-filter needs a webhook filter type: request_body_contains_any_of, request_body_contains_none_of or request_body_matches_pattern")
		}
	}
	merged := make([]api.IncomingWebhookTriggerConfig_Filters_Item, 0, len(existing)+len(replaced))
	placed := map[string]bool{}
	for _, item := range existing {
		filterType, _ := item.Discriminator()
		if slices.Contains(removed, filterType) {
			continue
		}
		if replacement, ok := replaced[filterType]; ok {
			item = replacement
			placed[filterType] = true
		}
		merged = append(merged, item)
	}
	for _, filter := range requestBodyFilterFlags {
		if item, ok := replaced[filter.filterType]; ok && !placed[filter.filterType] {
			merged = append(merged, item)
		}
	}
	current.Filters = &merged
	return current, nil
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

func applyGithubEventGrouping(cmd *cobra.Command, current *api.GithubPullRequestEventGrouping) (*api.GithubPullRequestEventGrouping, error) {
	if disabled, _ := cmd.Flags().GetBool("no-group-events"); disabled {
		return nil, nil
	}
	if !eventGroupingFlagsChanged(cmd) {
		return current, nil
	}
	if current == nil {
		current = &api.GithubPullRequestEventGrouping{}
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
	return current, nil
}

func applyWebhookEventGrouping(cmd *cobra.Command, current *api.IncomingWebhookEventGrouping) (*api.IncomingWebhookEventGrouping, error) {
	if disabled, _ := cmd.Flags().GetBool("no-group-events"); disabled {
		return nil, nil
	}
	if !eventGroupingFlagsChanged(cmd) {
		return current, nil
	}
	if current == nil {
		current = &api.IncomingWebhookEventGrouping{}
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
	return current, nil
}
