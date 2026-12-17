package main

import (
	"net/url"
	"regexp"
	"strings"
)

var (
	slackMessageTimestampPattern   = regexp.MustCompile(`^[0-9]{1,12}\.[0-9]{1,8}$`)
	slackPermalinkTimestampPattern = regexp.MustCompile(`^p([0-9]{1,12})([0-9]{6})$`)
)

type slackLink struct {
	channelID             string
	messageTimestamp      string
	threadParentTimestamp string
}

func parseSlackLink(reference string, channelIDPattern *regexp.Regexp) (slackLink, bool) {
	parsed, err := url.Parse(reference)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return slackLink{}, false
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "slack.com" && !strings.HasSuffix(host, ".slack.com") {
		return slackLink{}, false
	}
	var link slackLink
	segments := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	switch {
	case len(segments) >= 2 && segments[0] == "archives":
		link.channelID = segments[1]
		if len(segments) >= 3 {
			match := slackPermalinkTimestampPattern.FindStringSubmatch(segments[2])
			if match == nil {
				return slackLink{}, false
			}
			link.messageTimestamp = match[1] + "." + match[2]
		}
	case len(segments) >= 3 && segments[0] == "client":
		link.channelID = segments[2]
	default:
		return slackLink{}, false
	}
	if !channelIDPattern.MatchString(link.channelID) {
		return slackLink{}, false
	}
	if threadParent := parsed.Query().Get("thread_ts"); threadParent != "" {
		if !slackMessageTimestampPattern.MatchString(threadParent) {
			return slackLink{}, false
		}
		link.threadParentTimestamp = threadParent
	}
	return link, true
}
