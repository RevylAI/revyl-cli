package mcp

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
)

type DeviceScrollInput struct {
	Direction    string `json:"direction" jsonschema:"Scroll direction: up, down, left, or right."`
	Amount       *int   `json:"amount,omitempty" jsonschema:"Scroll distance in pixels, 1–16384; defaults to 600."`
	Target       string `json:"target,omitempty" jsonschema:"Scrollable element description; omit for the viewport. Mutually exclusive with x+y."`
	X            *int   `json:"x,omitempty" jsonschema:"Raw X pixel coordinate; requires y."`
	Y            *int   `json:"y,omitempty" jsonschema:"Raw Y pixel coordinate; requires x."`
	ScreenToken  string `json:"screen_token,omitempty" jsonschema:"Local screenshot anchor for this session."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID. Wins over session_index and never falls back to the active session."`
}

type DeviceSelectInput struct {
	OptionLabel  string `json:"option_label" jsonschema:"Exact visible label of the native select option, 1–256 Unicode characters."`
	Target       string `json:"target,omitempty" jsonschema:"Native select element description; mutually exclusive with x+y."`
	X            *int   `json:"x,omitempty" jsonschema:"Raw X pixel coordinate; requires y."`
	Y            *int   `json:"y,omitempty" jsonschema:"Raw Y pixel coordinate; requires x."`
	ScreenToken  string `json:"screen_token,omitempty" jsonschema:"Local screenshot anchor for this session."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID. Wins over session_index and never falls back to the active session."`
}

type DeviceUploadFileInput struct {
	FilePath     string `json:"file_path" jsonschema:"Local regular file to upload, at most 10 MiB; symbolic links are refused."`
	Target       string `json:"target,omitempty" jsonschema:"Upload button, label, or visible file input description; mutually exclusive with x+y."`
	X            *int   `json:"x,omitempty" jsonschema:"Raw X pixel coordinate; requires y."`
	Y            *int   `json:"y,omitempty" jsonschema:"Raw Y pixel coordinate; requires x."`
	ScreenToken  string `json:"screen_token,omitempty" jsonschema:"Local screenshot anchor for this session."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID. Wins over session_index and never falls back to the active session."`
}

type DeviceWebActionOutput struct {
	Success   bool                     `json:"success"`
	LatencyMs float64                  `json:"latency_ms"`
	Bytes     *int                     `json:"bytes,omitempty"`
	Error     string                   `json:"error,omitempty"`
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceScroll(ctx context.Context, req *mcp.CallToolRequest, input DeviceScrollInput) (*mcp.CallToolResult, DeviceWebActionOutput, error) {
	start := time.Now()
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID, "scroll")
	if err == nil {
		amount := 600
		if input.Amount != nil {
			amount = *input.Amount
		}
		_, err = s.sessionMgr.ScrollOnSession(ctx, session, input.Direction, amount, input.Target, input.X, input.Y, input.ScreenToken)
	}
	output := DeviceWebActionOutput{Success: err == nil, LatencyMs: float64(time.Since(start).Milliseconds())}
	if err != nil {
		output.Error, output.NextSteps = err.Error(), errorNextSteps(err)
	}
	return nil, output, nil
}

func (s *Server) handleDeviceSelect(ctx context.Context, req *mcp.CallToolRequest, input DeviceSelectInput) (*mcp.CallToolResult, DeviceWebActionOutput, error) {
	start := time.Now()
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID, "select")
	if err == nil {
		_, err = s.sessionMgr.SelectOnSession(ctx, session, input.OptionLabel, input.Target, input.X, input.Y, input.ScreenToken)
	}
	output := DeviceWebActionOutput{Success: err == nil, LatencyMs: float64(time.Since(start).Milliseconds())}
	if err != nil {
		output.Error, output.NextSteps = err.Error(), errorNextSteps(err)
	}
	return nil, output, nil
}

func (s *Server) handleDeviceUploadFile(ctx context.Context, req *mcp.CallToolRequest, input DeviceUploadFileInput) (*mcp.CallToolResult, DeviceWebActionOutput, error) {
	start := time.Now()
	size := 0
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID, "upload_file")
	if err == nil {
		_, size, err = s.sessionMgr.UploadFileOnSession(ctx, session, input.FilePath, input.Target, input.X, input.Y, input.ScreenToken)
	}
	output := DeviceWebActionOutput{Success: err == nil, LatencyMs: float64(time.Since(start).Milliseconds())}
	if err != nil {
		output.Error, output.NextSteps = err.Error(), errorNextSteps(err)
	} else {
		output.Bytes = &size
	}
	return nil, output, nil
}

func deviceActionInputSchema(action string) map[string]any {
	properties := map[string]any{
		"session_index": map[string]any{"type": "integer", "minimum": 0, "description": "Session index; omit for the active session."},
		"session_id":    map[string]any{"type": "string", "minLength": 1, "maxLength": 256, "description": "Server-issued session ID; never falls back to the active session."},
	}
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if action == "key" {
		properties["key"] = map[string]any{"type": "string", "minLength": 1, "maxLength": 64, "description": "Enter, Backspace, Tab, Escape (Esc), Delete, Space, ArrowUp/Down/Left/Right, Home, End, PageUp/Down; Ctrl/Alt/Meta/Shift chords also accept ASCII letters/digits. RETURN aliases Enter; on phones a bare Delete aliases Backspace. No F keys. Physical iPhones accept only Enter and Backspace."}
		schema["required"] = []string{"key"}
		return schema
	}
	properties["target"] = map[string]any{"type": "string", "minLength": 1, "maxLength": 1000, "description": "Element description; mutually exclusive with x+y."}
	properties["x"] = map[string]any{"type": "integer", "minimum": 0, "maximum": 11520}
	properties["y"] = map[string]any{"type": "integer", "minimum": 0, "maximum": 6480}
	properties["screen_token"] = map[string]any{"type": "string", "minLength": 1, "maxLength": 8192, "description": "Local screenshot anchor for this session."}
	noTarget := map[string]any{"not": map[string]any{"required": []string{"target"}}}
	noCoordinates := map[string]any{"not": map[string]any{"anyOf": []any{map[string]any{"required": []string{"x"}}, map[string]any{"required": []string{"y"}}}}}
	locations := []any{
		map[string]any{"required": []string{"target"}, "allOf": []any{noCoordinates}},
		map[string]any{"required": []string{"x", "y"}, "allOf": []any{noTarget}},
	}
	if action == "scroll" {
		properties["direction"] = map[string]any{"type": "string", "enum": []string{"up", "down", "left", "right"}}
		properties["amount"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 16384, "default": 600}
		schema["required"] = []string{"direction"}
		locations = append(locations, map[string]any{"allOf": []any{noTarget, noCoordinates}})
	} else if action == "upload_file" {
		properties["target"] = map[string]any{"type": "string", "minLength": 1, "maxLength": 1000, "description": "Upload button, label, or visible file input; mutually exclusive with x+y."}
		properties["file_path"] = map[string]any{"type": "string", "minLength": 1, "maxLength": 4096, "description": "Local regular file, at most 10 MiB; symlinks refused."}
		schema["required"] = []string{"file_path"}
	} else {
		properties["option_label"] = map[string]any{"type": "string", "minLength": 1, "maxLength": 256, "description": "Exact visible option label, not its value attribute."}
		schema["required"] = []string{"option_label"}
	}
	schema["oneOf"] = locations
	return schema
}

type DeviceTabInput struct {
	Action       string `json:"action" jsonschema:"list, open, switch or close."`
	URL          string `json:"url,omitempty" jsonschema:"For open: the URL or app path to load; omit for a blank tab."`
	TabID        string `json:"tab_id,omitempty" jsonschema:"For switch and close: the tab's ID from list, or a unique prefix of at least 4 characters."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID. Wins over session_index and never falls back to the active session."`
}

type DeviceTabOutput struct {
	Success     bool                     `json:"success"`
	TabID       string                   `json:"tab_id,omitempty"`
	ActiveTabID string                   `json:"active_tab_id,omitempty"`
	Tabs        []api.RuntimeTab         `json:"tabs,omitzero"`
	Error       string                   `json:"error,omitempty"`
	NextSteps   []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceTab(ctx context.Context, req *mcp.CallToolRequest, input DeviceTabInput) (*mcp.CallToolResult, DeviceTabOutput, error) {
	output, err := s.deviceTab(ctx, input)
	if err != nil {
		output = DeviceTabOutput{Error: err.Error(), NextSteps: errorNextSteps(err)}
	}
	return nil, output, nil
}

func (s *Server) deviceTab(ctx context.Context, input DeviceTabInput) (DeviceTabOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID, "tabs")
	if err != nil {
		return DeviceTabOutput{}, err
	}
	tabs, err := s.sessionMgr.TabsOnSession(ctx, session)
	if err != nil {
		return DeviceTabOutput{}, err
	}
	tabID := ""
	switch input.Action {
	case "list":
	case "open":
		if len(tabs) >= devicesession.WebTabLimit {
			return DeviceTabOutput{}, fmt.Errorf("this session already has %d tabs, the most it holds; close one first", len(tabs))
		}
		_, err = s.sessionMgr.OpenTabOnSession(ctx, session, input.URL)
	case "switch", "close":
		tabID, err = devicesession.ResolveTabID(tabs, input.TabID)
		if err != nil {
			return DeviceTabOutput{}, err
		}
		if input.Action == "close" {
			_, err = s.sessionMgr.CloseTabOnSession(ctx, session, tabID)
		} else {
			_, err = s.sessionMgr.SwitchTabOnSession(ctx, session, tabID)
		}
	default:
		return DeviceTabOutput{}, fmt.Errorf("action must be list, open, switch or close")
	}
	if err != nil {
		return DeviceTabOutput{}, err
	}
	if input.Action != "list" {
		if tabs, err = s.sessionMgr.TabsOnSession(ctx, session); err != nil {
			return DeviceTabOutput{}, fmt.Errorf("tab %s succeeded, but listing the tabs afterwards failed: %w", input.Action, err)
		}
	}
	output := DeviceTabOutput{Success: true, TabID: tabID, Tabs: tabs}
	for _, tab := range tabs {
		if tab.Active {
			output.ActiveTabID = tab.TabID
		}
	}
	if input.Action == "open" {
		output.TabID = output.ActiveTabID
	}
	return output, nil
}

func deviceTabInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":        map[string]any{"type": "string", "enum": []string{"list", "open", "switch", "close"}},
			"url":           map[string]any{"type": "string", "minLength": 1, "maxLength": 8192, "description": "For open: URL or app path; omit for a blank tab."},
			"tab_id":        map[string]any{"type": "string", "minLength": 4, "maxLength": 256, "description": "For switch and close: tab ID from list, or a unique prefix."},
			"session_index": map[string]any{"type": "integer", "minimum": 0, "description": "Session index; omit for the active session."},
			"session_id":    map[string]any{"type": "string", "minLength": 1, "maxLength": 256, "description": "Server-issued session ID; never falls back to the active session."},
		},
		"required":             []string{"action"},
		"additionalProperties": false,
	}
}
