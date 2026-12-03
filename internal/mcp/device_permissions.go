package mcp

import (
	"context"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/revyl/cli/internal/devicesession"
)

type DeviceSetPermissionsInput struct {
	BundleID     string            `json:"bundle_id" jsonschema:"Bundle ID or package name of the app whose permissions change (REQUIRED)"`
	Permissions  map[string]string `json:"permissions" jsonschema:"Permission names mapped to allow, deny, or unset, e.g. {\"location\": \"allow\", \"motion\": \"allow\"} (REQUIRED)"`
	SessionIndex *int              `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string            `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceSetPermissionsOutput struct {
	Success     bool                     `json:"success"`
	BundleID    string                   `json:"bundle_id,omitempty"`
	Permissions map[string]string        `json:"permissions,omitempty"`
	Error       string                   `json:"error,omitempty"`
	NextSteps   []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceSetPermissions(ctx context.Context, req *mcp.CallToolRequest, input DeviceSetPermissionsInput) (*mcp.CallToolResult, DeviceSetPermissionsOutput, error) {
	assignments := make([]string, 0, len(input.Permissions))
	for name, value := range input.Permissions {
		assignments = append(assignments, name+"="+value)
	}
	sort.Strings(assignments)
	permissions, err := devicesession.ParseDevicePermissionAssignments(assignments)
	if err != nil {
		return nil, DeviceSetPermissionsOutput{Success: false, BundleID: input.BundleID, Error: err.Error()}, nil
	}
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceSetPermissionsOutput{Success: false, BundleID: input.BundleID, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)
	if err := s.sessionMgr.SetAppPermissions(ctx, session, input.BundleID, permissions); err != nil {
		return nil, DeviceSetPermissionsOutput{Success: false, BundleID: input.BundleID, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	return nil, DeviceSetPermissionsOutput{
		Success:     true,
		BundleID:    strings.TrimSpace(input.BundleID),
		Permissions: permissions,
		NextSteps: []devicesession.NextStep{
			{Tool: "launch_app", Reason: "Launch the app with these permissions in place"},
		},
	}, nil
}
