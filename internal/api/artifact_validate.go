package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// ArtifactCheckAttemptHeader carries how many checks in a row an artifact
// folder has needed so far.
const ArtifactCheckAttemptHeader = "X-Revyl-Check-Attempt"

// ArtifactValidateTimeout bounds one validation, which runs every declared
// query on the server before it lints the frames.
const ArtifactValidateTimeout = 3 * time.Minute

// ErrArtifactValidationUnavailable reports a backend that cannot validate
// right now: its validator is off or unreachable (503), or it predates the
// validate route (404).
var ErrArtifactValidationUnavailable = errors.New("artifact validation is unavailable on this Revyl backend")

// ValidateArtifact lints frames against the artifact kit after the server
// captures their declared queries, and returns the raw response body beside
// the decoded one. attempt > 0 is sent as ArtifactCheckAttemptHeader. The
// request is sent once because it runs every declared query.
func (c *Client) ValidateArtifact(ctx context.Context, request *ArtifactValidateRequest, attempt int) (*ArtifactValidateResponse, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, ArtifactValidateTimeout)
	defer cancel()
	validateClient := *c.httpClient
	validateClient.Timeout = ArtifactValidateTimeout
	headers := map[string]string{}
	if attempt > 0 {
		headers[ArtifactCheckAttemptHeader] = strconv.Itoa(attempt)
	}
	resp, err := c.doRequestOnceWithClient(ctx, http.MethodPost, "/api/v1/artifacts/validate", request, &validateClient, headers)
	if err != nil {
		return nil, nil, err
	}
	var raw json.RawMessage
	err = parseResponse(resp, &raw)
	var apiErr *APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusServiceUnavailable || apiErr.StatusCode == http.StatusNotFound) {
		return nil, nil, errors.Join(ErrArtifactValidationUnavailable, err)
	}
	if err != nil {
		return nil, nil, err
	}
	var response ArtifactValidateResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, nil, fmt.Errorf("failed to parse the validate response: %w", err)
	}
	return &response, raw, nil
}
