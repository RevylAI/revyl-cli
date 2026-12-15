package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"time"
)

const (
	agentRunsPath             = "/api/v1/agent-runs"
	agentRunPathTemplate      = "/api/v1/agent-runs/%s"
	agentRunStopPathTemplate  = "/api/v1/agent-runs/%s/stop"
	agentResourcesPath        = "/api/v1/agent-resources"
	agentTemplatesPath        = "/api/v1/agent-templates"
	agentModelsPath           = "/api/v1/agent-models"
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

// AgentModelCatalogObject is the model catalog as the backend sent it,
// marshalled back the same way as AgentRunObject, so an organization without
// a default model reads as null rather than as empty strings.
type AgentModelCatalogObject struct {
	AgentModelCatalog
	raw json.RawMessage
}

func (catalog *AgentModelCatalogObject) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &catalog.AgentModelCatalog); err != nil {
		return err
	}
	catalog.raw = append(json.RawMessage(nil), data...)
	return nil
}

func (catalog AgentModelCatalogObject) MarshalJSON() ([]byte, error) {
	if catalog.raw != nil {
		return catalog.raw, nil
	}
	return json.Marshal(catalog.AgentModelCatalog)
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

// AgentRunNotStarted reports whether a failed start's answer proves Revyl
// started no run: a refusal other than a 429, or a 429 or 5xx whose code says
// the run wasn't started. Any other failure may have started it, and the same
// idempotency key gets that run back.
func AgentRunNotStarted(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if AgentRunNotStartedCode(apiErr.Code) {
		return true
	}
	return apiErr.StatusCode < http.StatusInternalServerError && apiErr.StatusCode != http.StatusTooManyRequests
}

// AgentRunNotStartedCode reports whether a 429 or 5xx answer's code says the
// run wasn't started, so the failure is a refusal rather than an unknown
// outcome.
func AgentRunNotStartedCode(code string) bool {
	switch AgentApiErrorCode(code) {
	case AgentApiErrorCodeCreditCheckUnavailable, AgentApiErrorCodeRepositoryProviderUnavailable, AgentApiErrorCodeApiKeyValidationUnavailable, AgentApiErrorCodeOrganizationRolesUnavailable,
		AgentApiErrorCodeAgentTemplateStartRateLimited, AgentApiErrorCodeAgentTemplateStartUnavailable:
		return true
	}
	return false
}

// agentTemplateStartRefusal reports whether a code is a template's refusal of
// a start, which sending the same request again at once won't change.
func agentTemplateStartRefusal(code string) bool {
	switch AgentApiErrorCode(code) {
	case AgentApiErrorCodeAgentTemplateStartRefused, AgentApiErrorCodeAgentTemplateStartForbidden, AgentApiErrorCodeAgentTemplateStartRateLimited, AgentApiErrorCodeAgentTemplateStartUnavailable:
		return true
	}
	return false
}

// agentRunStartRetryAfterLongest bounds detail.retry_after_seconds so the
// conversion to a duration can't overflow; any wait this long ends a waiting
// start anyway.
const agentRunStartRetryAfterLongest = 24 * time.Hour

// AgentRunStartRetryAfter reads how long a refused start says to wait before
// asking again with the same request and key: its detail.retry_after_seconds,
// which only a refusal that clears on its own carries.
func AgentRunStartRetryAfter(err error) (time.Duration, bool) {
	var refusal *AgentRunsAPIError
	if !errors.As(err, &refusal) || !AgentRunNotStarted(err) {
		return 0, false
	}
	seconds, ok := refusal.DetailObject["retry_after_seconds"].(float64)
	if !ok || seconds < 0 {
		return 0, false
	}
	seconds = math.Ceil(min(seconds, agentRunStartRetryAfterLongest.Seconds()))
	return time.Duration(seconds) * time.Second, true
}

// CreateAgentRun starts an agent run. Network failures and 429 and 5xx answers
// are retried under the same idempotency key, so a retry returns the run Revyl
// already accepted instead of starting another, except a template's refusal,
// which is returned at once; replayed reports a run that already existed. A
// non-empty revylClient replaces the client surface the run records as
// started_from, which is otherwise cli. A non-zero retryUntil sends no retry
// from that time on and returns the last answer instead.
func (c *Client) CreateAgentRun(ctx context.Context, request *AgentRunCreateRequest, idempotencyKey, revylClient string, retryUntil time.Time) (*AgentRunObject, bool, error) {
	httpClient := *c.httpClient
	attempts := &agentRunStartAttempts{next: httpClient.Transport}
	if attempts.next == nil {
		attempts.next = http.DefaultTransport
	}
	httpClient.Transport = attempts
	resp, err := c.doRequestWithRetryClientUntil(ctx, http.MethodPost, agentRunsPath, request, &httpClient, func(*http.Response) bool { return attempts.lastRefusedByTemplate }, retryUntil, map[string]string{"Idempotency-Key": idempotencyKey, "X-Revyl-Client": revylClient})
	if err != nil {
		return nil, false, err
	}
	replayed := resp.StatusCode == http.StatusOK
	var run AgentRunObject
	if err := parseAgentRunsResponse(resp, &run); err != nil {
		if attempts.mayHaveStarted && AgentRunNotStarted(err) {
			return nil, false, &agentRunStartUnconfirmedError{last: err}
		}
		return nil, false, err
	}
	return &run, replayed, nil
}

// agentRunStartAttempts records whether any attempt at a start got an answer,
// or none, that doesn't prove Revyl started no run, and whether the last
// answer was a template's refusal. It sends each attempt without GetBody, so
// the transport can't resend a start whose answer it lost on a reused
// connection: that loss reaches CreateAgentRun's own retries, which see every
// answer and keep the idempotency key.
type agentRunStartAttempts struct {
	next                  http.RoundTripper
	mayHaveStarted        bool
	lastRefusedByTemplate bool
}

func (a *agentRunStartAttempts) RoundTrip(req *http.Request) (*http.Response, error) {
	a.lastRefusedByTemplate = false
	req = req.Clone(req.Context())
	req.GetBody = nil
	resp, err := a.next.RoundTrip(req)
	if err != nil {
		a.mayHaveStarted = true
		return nil, err
	}
	if resp.StatusCode < http.StatusBadRequest {
		return resp, nil
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		a.mayHaveStarted = true
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	answer := parseAPIErrorBody(resp.StatusCode, body)
	a.lastRefusedByTemplate = agentTemplateStartRefusal(answer.Code)
	if !AgentRunNotStarted(answer) {
		a.mayHaveStarted = true
	}
	return resp, nil
}

// agentRunStartUnconfirmedError is a start whose last answer proves only that
// attempt started no run, after an earlier attempt may have started one. It
// carries no API error, so the start reads as unconfirmed rather than refused.
type agentRunStartUnconfirmedError struct{ last error }

func (e *agentRunStartUnconfirmedError) Error() string {
	return fmt.Sprintf("an earlier attempt may have started the run before the last one answered: %v", e.last)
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

func (c *Client) ListAgentModels(ctx context.Context) (*AgentModelCatalogObject, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, agentModelsPath, nil)
	if err != nil {
		return nil, err
	}
	var catalog AgentModelCatalogObject
	if err := parseAgentRunsResponse(resp, &catalog); err != nil {
		return nil, err
	}
	return &catalog, nil
}
