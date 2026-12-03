package mcp

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
)

type DeviceSetOrientationInput struct {
	Orientation  string `json:"orientation" jsonschema:"portrait or landscape; Android devices that support exact rotation also take landscape_left, landscape_right or upside_down"`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID; never falls back to the active session. If session_index is also supplied, both must identify the same session."`
}

type DeviceSetOrientationOutput struct {
	Success     bool                     `json:"success"`
	Orientation string                   `json:"orientation,omitempty"`
	Error       string                   `json:"error,omitempty"`
	NextSteps   []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) registerDeviceSetOrientationTool() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "device_set_orientation",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"orientation":   map[string]any{"type": "string", "enum": api.DeviceOrientations},
				"session_index": map[string]any{"type": "integer", "description": "Session index to target. Omit for active session."},
				"session_id":    map[string]any{"type": "string", "description": "Server-issued session ID; never falls back to the active session. If session_index is also supplied, both must identify the same session."},
			},
			"required":             []string{"orientation"},
			"additionalProperties": false,
		},
		Description: "Rotate a running iOS or Android device to portrait or landscape without restarting the session; the app keeps its state. Android devices that support exact rotation also take landscape_left, landscape_right and upside_down. On an iPhone Duo, unfolded portrait shows the inner display wide and landscape stands it upright. The screen size changes, so take a new screenshot before tapping by coordinates.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Set Orientation",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceSetOrientation)
}

func (s *Server) handleDeviceSetOrientation(ctx context.Context, req *mcp.CallToolRequest, input DeviceSetOrientationInput) (*mcp.CallToolResult, DeviceSetOrientationOutput, error) {
	orientation, err := api.ParseDeviceOrientation(input.Orientation, "")
	if err != nil {
		return nil, DeviceSetOrientationOutput{Error: err.Error()}, nil
	}
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err == nil {
		_, err = api.ParseDeviceOrientation(orientation, session.Platform)
	}
	if err == nil {
		var body []byte
		body, err = s.sessionMgr.WorkerRequestOnSession(ctx, session, "/set_orientation", api.DeviceSetOrientationRequest{Orientation: orientation})
		if err == nil {
			err = devicesession.EnsureWorkerActionSucceeded(body, "set_orientation")
		}
	}
	if err != nil {
		return nil, DeviceSetOrientationOutput{Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	screenshotTarget := fmt.Sprintf("session_id=%q", session.SessionID)
	if session.SessionID == "" {
		screenshotTarget = fmt.Sprintf("session_index=%d", session.Index)
	}
	return nil, DeviceSetOrientationOutput{
		Success: true, Orientation: orientation,
		NextSteps: []devicesession.NextStep{{Tool: "screenshot", Params: screenshotTarget, Reason: "Inspect the rotated screen; its size changed"}},
	}, nil
}
