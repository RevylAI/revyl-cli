package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
)

// SlackAppUploadMaxBytes is the largest file the Revyl Slack app uploads.
const SlackAppUploadMaxBytes = 50 * 1024 * 1024

// SlackAppNotSentCode reports whether a 5xx answer's code says the request
// never reached Slack, so a write is a refusal rather than an unknown outcome.
func SlackAppNotSentCode(code string) bool {
	return code == "slack_unreachable"
}

// GetSlackAppStatus reads whether the organization connected Slack, its
// workspace, and which operations the Revyl app's permissions allow.
func (c *Client) GetSlackAppStatus(ctx context.Context) (*SlackAppStatus, error) {
	resp, err := c.doRequestOnce(ctx, http.MethodGet, "/api/v1/integrations/slack/app/status", nil)
	if err != nil {
		return nil, err
	}
	var status SlackAppStatus
	if err := parseResponse(resp, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// SlackAppChannelListOptions filters and pages the channels the Revyl app can see.
type SlackAppChannelListOptions struct {
	NameContains    string
	AppMemberOnly   bool
	IncludeArchived bool
	Limit           int
	Cursor          string
}

// ListSlackAppChannels lists every public channel and the private channels
// the Revyl app was invited to.
func (c *Client) ListSlackAppChannels(ctx context.Context, options SlackAppChannelListOptions) (*SlackAppChannelPage, error) {
	values := url.Values{}
	if options.NameContains != "" {
		values.Set("name_contains", options.NameContains)
	}
	if options.AppMemberOnly {
		values.Set("app_member_only", "true")
	}
	if options.IncludeArchived {
		values.Set("include_archived", "true")
	}
	if options.Limit > 0 {
		values.Set("limit", strconv.Itoa(options.Limit))
	}
	if options.Cursor != "" {
		values.Set("cursor", options.Cursor)
	}
	resp, err := c.doRequestOnce(ctx, http.MethodGet, slackAppPathWithQuery("/api/v1/integrations/slack/app/channels", values), nil)
	if err != nil {
		return nil, err
	}
	var page SlackAppChannelPage
	if err := parseResponse(resp, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// PostSlackAppMessage posts a message as the Revyl app, sent to Slack once.
func (c *Client) PostSlackAppMessage(ctx context.Context, request *SlackAppPostMessageRequest) (*SlackAppMessageReference, error) {
	resp, err := c.doRequest(ctx, http.MethodPost, "/api/v1/integrations/slack/app/messages", request)
	if err != nil {
		return nil, err
	}
	var reference SlackAppMessageReference
	if err := parseResponse(resp, &reference); err != nil {
		return nil, err
	}
	return &reference, nil
}

// EditSlackAppMessage replaces the text of a message the Revyl app posted.
func (c *Client) EditSlackAppMessage(ctx context.Context, slackChannelID, messageTS string, request *SlackAppEditMessageRequest) (*SlackAppMessageReference, error) {
	path := fmt.Sprintf("/api/v1/integrations/slack/app/messages/%s/%s", url.PathEscape(slackChannelID), url.PathEscape(messageTS))
	resp, err := c.doRequest(ctx, http.MethodPatch, path, request)
	if err != nil {
		return nil, err
	}
	var reference SlackAppMessageReference
	if err := parseResponse(resp, &reference); err != nil {
		return nil, err
	}
	return &reference, nil
}

// DeleteSlackAppMessage deletes a message the Revyl app posted.
func (c *Client) DeleteSlackAppMessage(ctx context.Context, slackChannelID, messageTS string) error {
	path := fmt.Sprintf("/api/v1/integrations/slack/app/messages/%s/%s", url.PathEscape(slackChannelID), url.PathEscape(messageTS))
	resp, err := c.doRequest(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	return parseResponse(resp, nil)
}

// SlackAppMessageReadOptions names a channel or a thread to read, and the page.
type SlackAppMessageReadOptions struct {
	Channel       string
	ThreadMessage string
	Limit         int
	Cursor        string
}

// ReadSlackAppMessages reads a channel's latest messages or one thread.
func (c *Client) ReadSlackAppMessages(ctx context.Context, options SlackAppMessageReadOptions) (*SlackAppMessagePage, error) {
	values := url.Values{}
	if options.Channel != "" {
		values.Set("channel", options.Channel)
	}
	if options.ThreadMessage != "" {
		values.Set("thread_message", options.ThreadMessage)
	}
	if options.Limit > 0 {
		values.Set("limit", strconv.Itoa(options.Limit))
	}
	if options.Cursor != "" {
		values.Set("cursor", options.Cursor)
	}
	resp, err := c.doRequestOnce(ctx, http.MethodGet, slackAppPathWithQuery("/api/v1/integrations/slack/app/messages", values), nil)
	if err != nil {
		return nil, err
	}
	var page SlackAppMessagePage
	if err := parseResponse(resp, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// SetSlackAppReaction adds the Revyl app's emoji reaction to a message, or
// takes it back when remove is set.
func (c *Client) SetSlackAppReaction(ctx context.Context, slackChannelID, messageTS, emojiName string, remove bool) error {
	method := http.MethodPut
	if remove {
		method = http.MethodDelete
	}
	path := fmt.Sprintf("/api/v1/integrations/slack/app/messages/%s/%s/reactions/%s", url.PathEscape(slackChannelID), url.PathEscape(messageTS), url.PathEscape(emojiName))
	resp, err := c.doRequest(ctx, method, path, nil)
	if err != nil {
		return err
	}
	return parseResponse(resp, nil)
}

// SlackAppUserFindOptions finds people by part of their name or by exact email.
type SlackAppUserFindOptions struct {
	NameContains string
	Email        string
	Limit        int
	Cursor       string
}

// FindSlackAppUsers finds people in the workspace to mention or message.
func (c *Client) FindSlackAppUsers(ctx context.Context, options SlackAppUserFindOptions) (*SlackAppUserPage, error) {
	values := url.Values{}
	if options.NameContains != "" {
		values.Set("name_contains", options.NameContains)
	}
	if options.Email != "" {
		values.Set("email", options.Email)
	}
	if options.Limit > 0 {
		values.Set("limit", strconv.Itoa(options.Limit))
	}
	if options.Cursor != "" {
		values.Set("cursor", options.Cursor)
	}
	resp, err := c.doRequestOnce(ctx, http.MethodGet, slackAppPathWithQuery("/api/v1/integrations/slack/app/users", values), nil)
	if err != nil {
		return nil, err
	}
	var page SlackAppUserPage
	if err := parseResponse(resp, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// SlackAppFileUpload is one local file to share in a channel or thread.
type SlackAppFileUpload struct {
	FilePath      string
	Channel       string
	ThreadMessage string
	MarkdownText  string
}

// UploadSlackAppFile uploads a local file as the Revyl app, sent to Slack once.
func (c *Client) UploadSlackAppFile(ctx context.Context, upload SlackAppFileUpload) (*SlackAppUploadedFile, error) {
	file, err := os.Open(upload.FilePath)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", upload.FilePath, err)
	}
	defer file.Close()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, field := range [][2]string{
		{"channel", upload.Channel},
		{"thread_message", upload.ThreadMessage},
		{"markdown_text", upload.MarkdownText},
	} {
		if field[1] == "" {
			continue
		}
		if err := writer.WriteField(field[0], field[1]); err != nil {
			return nil, fmt.Errorf("create upload form: %w", err)
		}
	}
	part, err := writer.CreateFormFile("file", filepath.Base(upload.FilePath))
	if err != nil {
		return nil, fmt.Errorf("create upload form: %w", err)
	}
	if _, err := io.Copy(part, file); err != nil {
		return nil, fmt.Errorf("read %s: %w", upload.FilePath, err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("finalize upload form: %w", err)
	}

	client := c.uploadClient
	if client == nil {
		client = c.httpClient
	}
	resp, err := c.doRequestOnceWithClient(ctx, http.MethodPost, "/api/v1/integrations/slack/app/files", body.Bytes(), client,
		map[string]string{"Content-Type": writer.FormDataContentType()})
	if err != nil {
		return nil, fmt.Errorf("upload to Slack: %w", err)
	}
	var uploaded SlackAppUploadedFile
	if err := parseResponse(resp, &uploaded); err != nil {
		return nil, err
	}
	return &uploaded, nil
}

func slackAppPathWithQuery(path string, values url.Values) string {
	if encoded := values.Encode(); encoded != "" {
		return path + "?" + encoded
	}
	return path
}
