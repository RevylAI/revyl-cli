package api

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (c *Client) ListOrganizationMembers(
	ctx context.Context,
	query string,
	limit int,
) (*OrganizationMembersResponse, error) {
	values := url.Values{}
	if strings.TrimSpace(query) != "" {
		values.Set("q", strings.TrimSpace(query))
	}
	values.Set("limit", strconv.Itoa(limit))
	path := "/api/v1/entity/orgs/members?" + values.Encode()
	resp, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var result OrganizationMembersResponse
	if err := parseResponse(resp, &result); err != nil {
		return nil, err
	}
	return &result, nil
}
