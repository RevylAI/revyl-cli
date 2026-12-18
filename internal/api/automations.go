package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

type AutomationResult[Response any] struct {
	Value Response
	JSON  json.RawMessage
}

func (result AutomationResult[Response]) MarshalJSON() ([]byte, error) {
	return result.JSON.MarshalJSON()
}

type AutomationTriggerChanges struct {
	AutomationTriggerPatchRequest
	Conditions map[string]JsonValue `json:"conditions,omitzero"`
	// AckReaction is a Slack message trigger's ack reaction as JSON: an emoji
	// name sets it, null removes it, and nil leaves it as it is.
	AckReaction json.RawMessage `json:"ack_reaction,omitempty"`
}

type AutomationTriggerAddition struct {
	Type  AutomationTriggerResponseType  `json:"type"`
	Event AutomationTriggerResponseEvent `json:"event,omitempty"`
	AutomationTriggerChanges
}

func (c *Client) ListAutomations(ctx context.Context, query url.Values) (*AutomationResult[AutomationListResponse], error) {
	return automationRequest[AutomationListResponse](ctx, c, http.MethodGet, "/api/v1/automations/?"+query.Encode(), nil, nil)
}

func (c *Client) CreateAutomation(ctx context.Context, request AutomationCreateRequest) (*AutomationResult[AutomationCreateResponse], error) {
	return automationRequest[AutomationCreateResponse](ctx, c, http.MethodPost, "/api/v1/automations/", request, nil)
}

func (c *Client) GetAutomation(ctx context.Context, automationID string) (*AutomationResult[AutomationResponse], error) {
	return automationRequest[AutomationResponse](ctx, c, http.MethodGet, fmt.Sprintf("/api/v1/automations/%s", url.PathEscape(automationID)), nil, nil)
}

func (t *AutomationPatchRequest_ActionConfig) SetAgentEdit(config RunAgentActionConfig, changeModel bool) error {
	if !changeModel {
		config.Model = nil
		return t.FromRunAgentActionConfig(config)
	}
	encoded, err := json.Marshal(struct {
		RunAgentActionConfig
		Model *string `json:"model"`
	}{config, config.Model})
	t.union = encoded
	return err
}

// PatchAutomation changes only the fields request sets. The generated model
// omits a nil description, so clearDescription sends the explicit null that
// clears one.
func (c *Client) PatchAutomation(ctx context.Context, automationID string, request AutomationPatchRequest, clearDescription bool) (*AutomationResult[AutomationResponse], error) {
	return c.patchAutomation(ctx, automationID, request, clearDescription)
}

func (c *Client) patchAutomation(ctx context.Context, automationID string, request AutomationPatchRequest, clearDescription bool) (*AutomationResult[AutomationResponse], error) {
	var body any = request
	if clearDescription {
		encoded, err := json.Marshal(request)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal request body: %w", err)
		}
		fields := map[string]any{}
		if err := json.Unmarshal(encoded, &fields); err != nil {
			return nil, fmt.Errorf("failed to marshal request body: %w", err)
		}
		fields["description"] = nil
		body = fields
	}
	return automationRequest[AutomationResponse](ctx, c, http.MethodPatch, fmt.Sprintf("/api/v1/automations/%s", url.PathEscape(automationID)), body, nil)
}

func (c *Client) ReplaceAutomation(ctx context.Context, automationID string, request AutomationUpdateRequest) (*AutomationResult[AutomationUpdateResponse], error) {
	return automationRequest[AutomationUpdateResponse](ctx, c, http.MethodPut, fmt.Sprintf("/api/v1/automations/%s", url.PathEscape(automationID)), request, nil)
}

func (c *Client) DeleteAutomation(ctx context.Context, automationID string) error {
	return automationDelete(ctx, c, fmt.Sprintf("/api/v1/automations/%s", url.PathEscape(automationID)))
}

func (c *Client) PinAutomation(ctx context.Context, automationID string) (*AutomationResult[AutomationResponse], error) {
	return automationRequest[AutomationResponse](ctx, c, http.MethodPut, fmt.Sprintf("/api/v1/automations/%s/pin", url.PathEscape(automationID)), nil, nil)
}

func (c *Client) UnpinAutomation(ctx context.Context, automationID string) (*AutomationResult[AutomationResponse], error) {
	return automationRequest[AutomationResponse](ctx, c, http.MethodDelete, fmt.Sprintf("/api/v1/automations/%s/pin", url.PathEscape(automationID)), nil, nil)
}

// ReplaceAutomationTags makes the automation's tags exactly request's names.
func (c *Client) ReplaceAutomationTags(ctx context.Context, automationID string, request AutomationTagsReplaceRequest) (*AutomationResult[AutomationResponse], error) {
	return automationRequest[AutomationResponse](ctx, c, http.MethodPut, fmt.Sprintf("/api/v1/automations/%s/tags", url.PathEscape(automationID)), request, nil)
}

func (c *Client) AddAutomationTrigger(ctx context.Context, automationID string, request AutomationTriggerAddition) (*AutomationResult[AutomationTriggerMutationResponse], error) {
	return automationRequest[AutomationTriggerMutationResponse](ctx, c, http.MethodPost, fmt.Sprintf("/api/v1/automations/%s/triggers", url.PathEscape(automationID)), request, nil)
}

// Trigger omits the one-time webhook URL and channel access from a mutation.
func (r AutomationTriggerMutationResponse) Trigger() AutomationTriggerResponse {
	return AutomationTriggerResponse{
		AckReaction:    r.AckReaction,
		AutomationId:   r.AutomationId,
		Conditions:     r.Conditions,
		CreatedAt:      r.CreatedAt,
		CronExpression: r.CronExpression,
		Event:          (*AutomationTriggerResponseEvent)(r.Event),
		EventGrouping:  (*AutomationTriggerResponse_EventGrouping)(r.EventGrouping),
		IanaTimezone:   r.IanaTimezone,
		Id:             r.Id,
		NextFireAt:     r.NextFireAt,
		OrgId:          r.OrgId,
		Type:           AutomationTriggerResponseType(r.Type),
		UpdatedAt:      r.UpdatedAt,
	}
}

func (c *Client) GetAutomationTrigger(ctx context.Context, triggerID string) (*AutomationResult[AutomationTriggerResponse], error) {
	return automationRequest[AutomationTriggerResponse](ctx, c, http.MethodGet, fmt.Sprintf("/api/v1/automations/triggers/%s", url.PathEscape(triggerID)), nil, nil)
}

func (c *Client) UpdateAutomationTrigger(ctx context.Context, triggerID string, request AutomationTriggerChanges) (*AutomationResult[AutomationTriggerMutationResponse], error) {
	return automationRequest[AutomationTriggerMutationResponse](ctx, c, http.MethodPatch, fmt.Sprintf("/api/v1/automations/triggers/%s", url.PathEscape(triggerID)), request, nil)
}

func (c *Client) RemoveAutomationTrigger(ctx context.Context, triggerID string) error {
	return automationDelete(ctx, c, fmt.Sprintf("/api/v1/automations/triggers/%s", url.PathEscape(triggerID)))
}

func (c *Client) RotateAutomationIncomingWebhookURL(ctx context.Context, triggerID string) (*AutomationResult[AutomationTriggerMutationResponse], error) {
	return automationRequest[AutomationTriggerMutationResponse](ctx, c, http.MethodPost, fmt.Sprintf("/api/v1/automations/triggers/%s/rotate-incoming-webhook-url", url.PathEscape(triggerID)), nil, nil)
}

// StartAutomationRun starts a run through the automation's manual trigger. Like
// every write here it is sent once and never retried, since a retry without an
// idempotency key could start a second run.
func (c *Client) StartAutomationRun(ctx context.Context, automationID, idempotencyKey string) (*AutomationResult[AutomationManualRunResponse], error) {
	var headers map[string]string
	if idempotencyKey != "" {
		headers = map[string]string{"Idempotency-Key": idempotencyKey}
	}
	return automationRequest[AutomationManualRunResponse](ctx, c, http.MethodPost, fmt.Sprintf("/api/v1/automations/%s/runs", url.PathEscape(automationID)), nil, headers)
}

func (c *Client) GetAutomationRun(ctx context.Context, runID string) (*AutomationResult[AutomationRunDetailResponse], error) {
	return automationRequest[AutomationRunDetailResponse](ctx, c, http.MethodGet, fmt.Sprintf("/api/v1/automations/runs/%s", url.PathEscape(runID)), nil, nil)
}

// GetAutomationRunOnce reads a run with a single request, for a caller that
// retries failed reads on its own schedule.
func (c *Client) GetAutomationRunOnce(ctx context.Context, runID string) (*AutomationResult[AutomationRunDetailResponse], error) {
	response, err := c.doRequestOnce(ctx, http.MethodGet, fmt.Sprintf("/api/v1/automations/runs/%s", url.PathEscape(runID)), nil)
	if err != nil {
		return nil, err
	}
	return decodeAutomationResponse[AutomationRunDetailResponse](response)
}

func (c *Client) ListAutomationRuns(ctx context.Context, query url.Values) (*AutomationResult[AutomationRunListResponse], error) {
	return automationRequest[AutomationRunListResponse](ctx, c, http.MethodGet, "/api/v1/automations/runs?"+query.Encode(), nil, nil)
}

func (c *Client) CancelAutomationRun(ctx context.Context, runID string) (*AutomationResult[AutomationRunDetailResponse], error) {
	return automationRequest[AutomationRunDetailResponse](ctx, c, http.MethodPost, fmt.Sprintf("/api/v1/automations/runs/%s/cancel", url.PathEscape(runID)), nil, nil)
}

func (c *Client) CloseAutomationRunEventCollection(ctx context.Context, runID string) (*AutomationResult[AutomationRunDetailResponse], error) {
	return automationRequest[AutomationRunDetailResponse](ctx, c, http.MethodPost, fmt.Sprintf("/api/v1/automations/runs/%s/close-event-collection", url.PathEscape(runID)), nil, nil)
}

func (c *Client) ListAutomationTriggerTypes(ctx context.Context) (*AutomationResult[[]AutomationTriggerTypeAvailability], error) {
	return automationRequest[[]AutomationTriggerTypeAvailability](ctx, c, http.MethodGet, "/api/v1/automations/trigger-types", nil, nil)
}

func (c *Client) ListAutomationActionTypes(ctx context.Context) (*AutomationResult[[]AutomationActionTypeResponse], error) {
	return automationRequest[[]AutomationActionTypeResponse](ctx, c, http.MethodGet, "/api/v1/automations/action-types", nil, nil)
}

func (c *Client) ListAutomationRunAsChoices(ctx context.Context, query url.Values) (*AutomationResult[AutomationRunAsChoicesResponse], error) {
	return automationRequest[AutomationRunAsChoicesResponse](ctx, c, http.MethodGet, "/api/v1/automations/run-as-choices?"+query.Encode(), nil, nil)
}

// automationRequest retries a read's transient failures and sends a write once.
func automationRequest[Result any](ctx context.Context, c *Client, method, path string, body any, headers map[string]string) (*AutomationResult[Result], error) {
	var (
		response *http.Response
		err      error
	)
	if method == http.MethodGet {
		response, err = c.doRequestWithRetry(ctx, method, path, body)
	} else {
		response, err = c.doRequestOnce(ctx, method, path, body, headers)
	}
	if err != nil {
		return nil, err
	}
	return decodeAutomationResponse[Result](response)
}

func decodeAutomationResponse[Result any](response *http.Response) (*AutomationResult[Result], error) {
	var decoded Result
	body, err := parseResponseWithRaw(response, &decoded)
	if err != nil {
		return nil, err
	}
	return &AutomationResult[Result]{Value: decoded, JSON: body}, nil
}

func automationDelete(ctx context.Context, c *Client, path string) error {
	response, err := c.doRequestOnce(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	return parseResponse(response, nil)
}
