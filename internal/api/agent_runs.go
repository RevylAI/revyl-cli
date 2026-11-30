package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

const (
	agentRunsPath             = "/api/v1/agent-runs"
	agentRunPathTemplate      = "/api/v1/agent-runs/%s"
	agentRunStopPathTemplate  = "/api/v1/agent-runs/%s/stop"
	agentResourcesPath        = "/api/v1/agent-resources"
	agentTemplatesPath        = "/api/v1/agent-templates"
	agentEvidencePathTemplate = "/api/v1/agent-evidence/%s/%s"
)

// AgentRunObject is an agent run as the backend sent it. It marshals back to
// the backend's JSON, so fields this CLI version does not know still reach
// whoever reads the output.
type AgentRunObject struct {
	AgentRun
	raw json.RawMessage
}

func (run *AgentRunObject) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &run.AgentRun); err != nil {
		return err
	}
	run.raw = append(json.RawMessage(nil), data...)
	return nil
}

func (run AgentRunObject) MarshalJSON() ([]byte, error) {
	if run.raw != nil {
		return run.raw, nil
	}
	return json.Marshal(run.AgentRun)
}

// AgentResourceRow is a resource row as the backend sent it, marshalled back
// the same way as AgentRunObject.
type AgentResourceRow struct {
	AgentResource
	raw json.RawMessage
}

func (row *AgentResourceRow) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &row.AgentResource); err != nil {
		return err
	}
	row.raw = append(json.RawMessage(nil), data...)
	return nil
}

func (row AgentResourceRow) MarshalJSON() ([]byte, error) {
	if row.raw != nil {
		return row.raw, nil
	}
	return json.Marshal(row.AgentResource)
}

type AgentRunObjectPage struct {
	AgentRuns  []AgentRunObject `json:"agent_runs"`
	NextCursor *string          `json:"next_cursor"`
}

type AgentResourceRowPage struct {
	AgentResources []AgentResourceRow `json:"agent_resources"`
	NextCursor     *string            `json:"next_cursor"`
}

// AgentRunsAPIError is a refusal from the agent runs API together with the
// JSON object it answered with, which --json output passes through.
type AgentRunsAPIError struct {
	*APIError
	Body map[string]json.RawMessage
}

func (e *AgentRunsAPIError) Unwrap() error { return e.APIError }

func (e *AgentRunsAPIError) Error() string {
	if e.Code == "" {
		return e.APIError.Error()
	}
	text := fmt.Sprintf("%s (HTTP %d, %s)", e.Message, e.StatusCode, e.Code)
	var inputErrors []AgentInputError
	_ = json.Unmarshal(e.Body["errors"], &inputErrors)
	for _, inputError := range inputErrors {
		if inputError.JsonPointer == "" {
			text += "\n  " + inputError.Message
		} else {
			text += "\n  " + inputError.JsonPointer + ": " + inputError.Message
		}
	}
	return text
}

func parseAgentRunsResponse(resp *http.Response, target any) error {
	if resp.StatusCode < http.StatusBadRequest {
		return parseResponse(resp, target)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		return &APIError{StatusCode: resp.StatusCode, Message: "failed to read error response body", Detail: readErr.Error()}
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	err := parseResponse(resp, target)
	var apiErr *APIError
	var envelope map[string]json.RawMessage
	if !errors.As(err, &apiErr) || json.Unmarshal(body, &envelope) != nil || envelope == nil {
		return err
	}
	return &AgentRunsAPIError{APIError: apiErr, Body: envelope}
}

// CreateAgentRun starts an agent run. Network failures and 5xx answers are
// retried under the same idempotency key, so a retry returns the run Revyl
// already accepted instead of starting another; replayed reports that answer.
// CreateAgentRun starts a run. A non-empty revylClient replaces the client
// surface the run records as started_from, which is otherwise cli.
func (c *Client) CreateAgentRun(ctx context.Context, request *AgentRunCreateRequest, idempotencyKey, revylClient string) (*AgentRunObject, bool, error) {
	resp, err := c.doRequestWithRetry(ctx, http.MethodPost, agentRunsPath, request, map[string]string{"Idempotency-Key": idempotencyKey, "X-Revyl-Client": revylClient})
	if err != nil {
		return nil, false, err
	}
	replayed := resp.StatusCode == http.StatusOK
	var run AgentRunObject
	if err := parseAgentRunsResponse(resp, &run); err != nil {
		return nil, false, err
	}
	return &run, replayed, nil
}

func (c *Client) GetAgentRun(ctx context.Context, agentRunID string) (*AgentRunObject, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, fmt.Sprintf(agentRunPathTemplate, url.PathEscape(agentRunID)), nil)
	if err != nil {
		return nil, err
	}
	var run AgentRunObject
	if err := parseAgentRunsResponse(resp, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// GetAgentEvidence reads the resource a revyl:<evidence_kind>/<evidence_id>
// reference names, with a download link that lasts an hour.
func (c *Client) GetAgentEvidence(ctx context.Context, evidenceKind, evidenceID string) (*AgentEvidence, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, fmt.Sprintf(agentEvidencePathTemplate, url.PathEscape(evidenceKind), url.PathEscape(evidenceID)), nil)
	if err != nil {
		return nil, err
	}
	var evidence AgentEvidence
	if err := parseAgentRunsResponse(resp, &evidence); err != nil {
		return nil, err
	}
	return &evidence, nil
}

func (c *Client) ListAgentRuns(ctx context.Context, query url.Values) (*AgentRunObjectPage, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, agentRunsPath+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var page AgentRunObjectPage
	if err := parseAgentRunsResponse(resp, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// StopAgentRun stops a run and everything under it. A stop is safe to repeat,
// so failed requests are retried; wasActive is false when the run had already
// finished and nothing was stopped.
func (c *Client) StopAgentRun(ctx context.Context, agentRunID string) (*AgentRunObject, bool, error) {
	resp, err := c.doRequestWithRetry(ctx, http.MethodPost, fmt.Sprintf(agentRunStopPathTemplate, url.PathEscape(agentRunID)), nil)
	if err != nil {
		return nil, false, err
	}
	wasActive := resp.StatusCode == http.StatusAccepted
	var run AgentRunObject
	if err := parseAgentRunsResponse(resp, &run); err != nil {
		return nil, false, err
	}
	return &run, wasActive, nil
}

func (c *Client) ListAgentResources(ctx context.Context, query url.Values) (*AgentResourceRowPage, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, agentResourcesPath+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var page AgentResourceRowPage
	if err := parseAgentRunsResponse(resp, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

func (c *Client) ListAgentTemplates(ctx context.Context) (*AgentTemplateCatalog, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, agentTemplatesPath, nil)
	if err != nil {
		return nil, err
	}
	var catalog AgentTemplateCatalog
	if err := parseAgentRunsResponse(resp, &catalog); err != nil {
		return nil, err
	}
	return &catalog, nil
}
