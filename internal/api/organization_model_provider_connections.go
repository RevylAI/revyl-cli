package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	organizationModelProviderConnectionsPath             = "/api/v1/organization-model-provider-connections"
	organizationModelProviderConnectionPathTemplate      = "/api/v1/organization-model-provider-connections/%s"
	organizationModelProviderConnectionCheckPathTemplate = "/api/v1/organization-model-provider-connections/%s/check"
	organizationModelProviderConnectionCheckTimeout      = 60 * time.Second
)

// ListOrganizationModelProviderConnections reads the organization's model
// provider connections, without any API key or header value.
func (c *Client) ListOrganizationModelProviderConnections(ctx context.Context) (*OrganizationModelProviderConnectionList, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, organizationModelProviderConnectionsPath, nil)
	if err != nil {
		return nil, err
	}
	var connections OrganizationModelProviderConnectionList
	if err := parseAgentRunsResponse(resp, &connections); err != nil {
		return nil, err
	}
	return &connections, nil
}

// SaveOrganizationModelProviderConnection creates or replaces the
// organization's connection to one model provider.
func (c *Client) SaveOrganizationModelProviderConnection(ctx context.Context, modelProvider string, request *OrganizationModelProviderConnectionSaveRequest) (*OrganizationModelProviderConnection, error) {
	resp, err := c.doRequest(ctx, http.MethodPut, fmt.Sprintf(organizationModelProviderConnectionPathTemplate, url.PathEscape(modelProvider)), request)
	if err != nil {
		return nil, err
	}
	var connection OrganizationModelProviderConnection
	if err := parseAgentRunsResponse(resp, &connection); err != nil {
		return nil, err
	}
	return &connection, nil
}

// DeleteOrganizationModelProviderConnection removes the organization's
// connection to one model provider.
func (c *Client) DeleteOrganizationModelProviderConnection(ctx context.Context, modelProvider string) error {
	resp, err := c.doRequest(ctx, http.MethodDelete, fmt.Sprintf(organizationModelProviderConnectionPathTemplate, url.PathEscape(modelProvider)), nil)
	if err != nil {
		return err
	}
	return parseAgentRunsResponse(resp, nil)
}

// CheckOrganizationModelProviderConnection lists the endpoint's models with
// the saved connection, or with the fields the request replaces, and says
// which agent models it serves.
func (c *Client) CheckOrganizationModelProviderConnection(ctx context.Context, modelProvider string, request *OrganizationModelProviderConnectionCheckRequest) (*OrganizationModelProviderConnectionCheckResult, error) {
	ctx, cancel := context.WithTimeout(ctx, organizationModelProviderConnectionCheckTimeout)
	defer cancel()
	checkClient := *c.httpClient
	checkClient.Timeout = organizationModelProviderConnectionCheckTimeout
	resp, err := c.doRequestOnceWithClient(ctx, http.MethodPost, fmt.Sprintf(organizationModelProviderConnectionCheckPathTemplate, url.PathEscape(modelProvider)), request, &checkClient)
	if err != nil {
		return nil, err
	}
	responseBody, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("%w: read model provider connection check response: %w", ctxErr, readErr)
		}
		return nil, fmt.Errorf("read model provider connection check response: %w", readErr)
	}
	resp.Body = io.NopCloser(bytes.NewReader(responseBody))
	var connectionCheckResult OrganizationModelProviderConnectionCheckResult
	if err := parseAgentRunsResponse(resp, &connectionCheckResult); err != nil {
		return nil, err
	}
	return &connectionCheckResult, nil
}
