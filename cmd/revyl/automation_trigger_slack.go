package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
)

const slackGroupingWindowMax = 5 * time.Minute

var (
	slackMessageAndReactionEvents = []api.AutomationTriggerResponseEvent{api.AutomationTriggerResponseEventMessage, api.AutomationTriggerResponseEventReaction}
	slackMessageEventsOnly        = []api.AutomationTriggerResponseEvent{api.AutomationTriggerResponseEventMessage}
	slackReactionEventsOnly       = []api.AutomationTriggerResponseEvent{api.AutomationTriggerResponseEventReaction}

	slackTriggerChannelIDPattern = regexp.MustCompile(`^[CG][A-Z0-9]{2,30}$`)
	slackUserIDPattern           = regexp.MustCompile(`^[UWB][A-Z0-9]{2,30}$`)
	slackWorkspaceIDPattern      = regexp.MustCompile(`^[TE][A-Z0-9]{2,30}$`)
)

func slackConditionValue(option automationConditionFlag, value string) (string, error) {
	switch option.condition {
	case "workspaces":
		if !slackWorkspaceIDPattern.MatchString(value) {
			return "", usageErrorf("--%s takes a Slack workspace ID, such as T0123ABCD: open Slack in a browser, and it's the T... part of app.slack.com/client/T.../", option.flag)
		}
	case "channels":
		return slackChannelID(option.flag, value)
	case "users", "actors":
		if strings.HasPrefix(value, "@") {
			return "", usageErrorf("--%s takes a Slack member ID, not an @name: in Slack, open the person's profile, choose More, then Copy member ID", option.flag)
		}
		if !slackUserIDPattern.MatchString(value) {
			return "", usageErrorf("--%s takes a Slack member ID, such as U0123ABCD: in Slack, open the person's profile, choose More, then Copy member ID", option.flag)
		}
	case "reactions":
		return slackEmojiName(option.flag, value, 100)
	case "message_placements":
		if !api.SlackTriggerConditionsMessagePlacements(value).Valid() {
			return "", usageErrorf("--%s takes top_level or reply", option.flag)
		}
	case "message_types":
		if !api.SlackTriggerConditionsMessageTypes(value).Valid() {
			return "", usageErrorf("--%s takes human or bot", option.flag)
		}
	}
	return value, nil
}

func slackChannelID(flag, value string) (string, error) {
	switch {
	case strings.HasPrefix(value, "#"):
		return "", usageErrorf("--%s takes a channel's ID or link, not its #name: in Slack, the channel's details show its ID (C...) at the bottom of About", flag)
	case slackTriggerChannelIDPattern.MatchString(value):
		return value, nil
	}
	if link, ok := parseSlackLink(value, slackTriggerChannelIDPattern); ok {
		return link.channelID, nil
	}
	return "", usageErrorf("--%s takes a Slack channel ID or link, such as C0123ABCD or https://<workspace>.slack.com/archives/C0123ABCD", flag)
}

func parseSlackTriggerMessageReferences(option automationConditionFlag, references []string) (timestamps, linkedChannelIDs []string, err error) {
	for _, reference := range references {
		timestamp := strings.TrimSpace(reference)
		if !slackMessageTimestampPattern.MatchString(timestamp) {
			link, ok := parseSlackLink(timestamp, slackTriggerChannelIDPattern)
			if !ok || link.messageTimestamp == "" {
				if option.condition == "messages" {
					return nil, nil, usageErrorf("--%s takes the message's link (in Slack: Copy link) or its ts, such as 1765760000.123456, with --channel naming its channel", option.flag)
				}
				return nil, nil, usageErrorf("--%s takes a link to a message in the thread (in Slack: Copy link) or its parent message's ts, such as 1765760000.123456", option.flag)
			}
			timestamp = link.messageTimestamp
			if option.condition == "threads" && link.threadParentTimestamp != "" {
				timestamp = link.threadParentTimestamp
			}
			linkedChannelIDs = appendUnique(linkedChannelIDs, link.channelID)
		}
		timestamps = appendUnique(timestamps, timestamp)
	}
	return timestamps, linkedChannelIDs, nil
}

func slackEmojiName(flag, value string, maxCharacters int) (string, error) {
	name := strings.Trim(strings.TrimSpace(value), ":")
	if base, _, found := strings.Cut(name, "::skin-tone-"); found {
		name = base
	}
	if name == "" || strings.ContainsAny(name, ":\x00") || strings.ContainsFunc(name, unicode.IsSpace) || utf8.RuneCountInString(name) > maxCharacters {
		return "", usageErrorf("--%s takes an emoji's name of up to %d characters, such as eyes or :white_check_mark:; a custom emoji is its name", flag, maxCharacters)
	}
	return name, nil
}

func slackGroupingWindowSeconds(cmd *cobra.Command, flag string) (int, error) {
	window, err := time.ParseDuration(strings.TrimSpace(automationStringFlag(cmd, flag)))
	if err != nil || window%time.Second != 0 || window < 0 || window > slackGroupingWindowMax {
		return 0, usageErrorf("--%s needs whole seconds up to 5m, such as 30s or 2m; 0s turns grouping off", flag)
	}
	return int(window / time.Second), nil
}

func normalizeSlackTriggerConditions(conditions map[string]api.JsonValue, linkedChannelIDs, removed []string) error {
	encoded, err := json.Marshal(conditions)
	if err != nil {
		return fmt.Errorf("encode Slack trigger conditions: %w", err)
	}
	var slack api.SlackTriggerConditions
	if err := json.Unmarshal(encoded, &slack); err != nil {
		return fmt.Errorf("read Slack trigger conditions: %w", err)
	}
	if len(linkedChannelIDs) > 0 {
		if slices.Contains(removed, "channels") {
			return usageErrorf("--remove-condition channels can't drop the channel a --thread or --reacted-message link names: Slack matches a message within its channel")
		}
		var channelIDs []string
		if slack.Channels != nil {
			channelIDs = *slack.Channels
		}
		conditions["channels"] = mergeUnique(channelIDs, linkedChannelIDs)
	} else if slack.Messages != nil && slack.Channels == nil {
		return usageErrorf("--reacted-message needs each message's channel: pass the message's link, or name its channel with --channel")
	}
	if intValue(slack.GroupingWindowSeconds) == 0 {
		delete(conditions, "grouping_window_seconds")
	}
	if slack.IncludeBots == nil || !*slack.IncludeBots {
		if slack.MessageTypes != nil && slices.Contains(*slack.MessageTypes, api.SlackTriggerConditionsMessageTypesBot) {
			return usageErrorf("--message-type bot needs --include-bots: a Slack trigger leaves bots' events out unless it's set")
		}
		delete(conditions, "include_bots")
	}
	return nil
}

func readAckReaction(cmd *cobra.Command, triggerType api.AutomationTriggerResponseType, event api.AutomationTriggerResponseEvent) (json.RawMessage, error) {
	flags := cmd.Flags()
	remove := false
	if flags.Lookup("no-ack-reaction") != nil {
		remove, _ = flags.GetBool("no-ack-reaction")
	}
	if !flags.Changed("ack-reaction") && !remove {
		return nil, nil
	}
	if triggerType != api.AutomationTriggerResponseTypeSlack || event != api.AutomationTriggerResponseEventMessage {
		return nil, usageErrorf("--ack-reaction and --no-ack-reaction configure only a Slack message trigger")
	}
	if flags.Changed("ack-reaction") && remove {
		return nil, usageErrorf("--ack-reaction sets the reaction and --no-ack-reaction removes it: pass one or the other")
	}
	if remove {
		return json.RawMessage("null"), nil
	}
	name, err := slackEmojiName("ack-reaction", automationStringFlag(cmd, "ack-reaction"), 64)
	if err != nil {
		return nil, err
	}
	return json.Marshal(name)
}

func printSlackChannelAccess(cmd *cobra.Command, accesses *[]api.SlackChannelAccess) {
	if accesses == nil || len(*accesses) == 0 {
		return
	}
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "\nSlack channel access:")
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	var nextSteps []string
	for _, access := range *accesses {
		channelID := escapeControlCharacters(access.ChannelId)
		named := channelID
		channel := channelID
		if name := stringValue(access.ChannelName); name != "" {
			named = "#" + escapeControlCharacters(name)
			channel = fmt.Sprintf("%s (%s)", named, channelID)
		}
		var meaning string
		switch access.State {
		case api.SlackChannelAccessStateMember:
			meaning = "the Revyl app is in it"
		case api.SlackChannelAccessStateJoined:
			meaning = "the Revyl app joined it just now"
		case api.SlackChannelAccessStateNeedsInvite:
			meaning = "the Revyl app can't join on its own"
			nextSteps = append(nextSteps, fmt.Sprintf("Run /invite @Revyl in %s: the Revyl app gets messages and reactions only from channels it's in.", named))
		case api.SlackChannelAccessStateNotFound:
			meaning = "Slack doesn't show it to the Revyl app"
			nextSteps = append(nextSteps, fmt.Sprintf("Check %s: if it's private, run /invite @Revyl in it; if the ID is wrong, point the trigger at the right channel.", named))
		case api.SlackChannelAccessStateArchived:
			meaning = "archived"
			nextSteps = append(nextSteps, fmt.Sprintf("Unarchive %s in Slack, or point the trigger at another channel.", named))
		case api.SlackChannelAccessStateError:
			meaning = "Revyl couldn't check it"
			nextSteps = append(nextSteps, fmt.Sprintf("Save the trigger again to check %s again; it gets events once the Revyl app is in it.", named))
		default:
			meaning = "see --json"
		}
		fmt.Fprintf(table, "  %s\t%s\t%s\n", channel, escapeControlCharacters(string(access.State)), meaning)
	}
	_ = table.Flush()
	progress := automationProgress(cmd)
	for _, step := range nextSteps {
		fmt.Fprintln(progress, step)
	}
}
