package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
)

func (c *Client) ListFeatureFlagCatalog(ctx context.Context) (*FeatureFlagCatalog, json.RawMessage, error) {
	return sendFeatureFlagRequest[FeatureFlagCatalog](ctx, c, http.MethodGet, "/api/v1/feature-flags/catalog", nil)
}

func (c *Client) GetFeatureFlagCatalogEntry(ctx context.Context, key string) (*FeatureFlagCatalogEntryResponse, json.RawMessage, error) {
	path := fmt.Sprintf("/api/v1/feature-flags/catalog/%s", url.PathEscape(key))
	return sendFeatureFlagRequest[FeatureFlagCatalogEntryResponse](ctx, c, http.MethodGet, path, nil)
}

func (c *Client) SetFeatureFlagOrganizationSetting(ctx context.Context, key string, enabled bool) (*FeatureFlagCustomerChangeResponse, json.RawMessage, error) {
	request := FeatureFlagOrganizationSettingRequest{
		OrganizationSettingState: "off",
		ClientSurface:            new(FeatureFlagOrganizationSettingRequestClientSurfaceRevylCli),
	}
	if enabled {
		request.OrganizationSettingState = "on"
	}
	path := fmt.Sprintf("/api/v1/feature-flags/catalog/%s/organization-setting", url.PathEscape(key))
	return sendFeatureFlagRequest[FeatureFlagCustomerChangeResponse](ctx, c, http.MethodPut, path, request)
}

func (c *Client) RequestFeatureFlagAccess(ctx context.Context, key string, note *string) (*FeatureFlagCustomerChangeResponse, json.RawMessage, error) {
	request := FeatureFlagAccessRequestCreate{
		AccessRequestId: uuid.New(),
		RequestNote:     note,
		ClientSurface:   new(FeatureFlagAccessRequestCreateClientSurfaceRevylCli),
	}
	path := fmt.Sprintf("/api/v1/feature-flags/catalog/%s/access-requests", url.PathEscape(key))
	change, raw, err := sendFeatureFlagRequest[FeatureFlagCustomerChangeResponse](ctx, c, http.MethodPost, path, request)
	if !isTransientTransportError(err) || ctx.Err() != nil {
		return change, raw, err
	}
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-time.After(calculateBackoff(0, c.retryBaseDelay, c.retryMaxDelay)):
		return sendFeatureFlagRequest[FeatureFlagCustomerChangeResponse](ctx, c, http.MethodPost, path, request)
	}
}

func (c *Client) WithdrawFeatureFlagAccess(ctx context.Context, key string, accessRequestID uuid.UUID) (*FeatureFlagCustomerChangeResponse, json.RawMessage, error) {
	path := fmt.Sprintf("/api/v1/feature-flags/catalog/%s/access-requests/%s?client_surface=revyl_cli", url.PathEscape(key), accessRequestID)
	return sendFeatureFlagRequest[FeatureFlagCustomerChangeResponse](ctx, c, http.MethodDelete, path, nil)
}

func sendFeatureFlagRequest[Response any](ctx context.Context, client *Client, method, path string, body any) (*Response, json.RawMessage, error) {
	response, err := client.doRequestOnce(ctx, method, path, body)
	if err != nil {
		return nil, nil, err
	}
	if response.StatusCode != http.StatusOK && !(method == http.MethodPost && response.StatusCode == http.StatusCreated) {
		defer response.Body.Close()
		var refusal ProductApiErrorResponse
		if err := json.NewDecoder(response.Body).Decode(&refusal); err != nil {
			return nil, nil, &APIError{StatusCode: response.StatusCode}
		}
		return nil, nil, &APIError{StatusCode: response.StatusCode, Code: string(refusal.Code)}
	}
	var decoded *Response
	raw, err := parseResponseWithRaw(response, &decoded)
	if err != nil {
		return nil, nil, err
	}
	if decoded == nil {
		return nil, nil, errors.New("empty Experiments response")
	}
	return decoded, raw, nil
}
