package mcp

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/devicesession"
)

type DeviceRecordStartInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID; never falls back to the active session. If session_index is also supplied, both must identify the same session."`
}

type DeviceRecordStartOutput struct {
	Success     bool                     `json:"success"`
	RecordingID string                   `json:"recording_id,omitempty"`
	SessionID   string                   `json:"session_id,omitempty"`
	MaxSeconds  int                      `json:"max_seconds,omitempty"`
	MaxBytes    int                      `json:"max_bytes,omitempty"`
	Error       string                   `json:"error,omitempty"`
	NextSteps   []devicesession.NextStep `json:"next_steps,omitempty"`
}

type DeviceRecordStopInput struct {
	RecordingID  string `json:"recording_id,omitempty" jsonschema:"ID that device_record_start returned. Omit to stop the recording last started from this directory on the session."`
	OutputPath   string `json:"output_path,omitempty" jsonschema:"File or existing directory to write the MP4 to. Omit to save it under .revyl/mcp/recordings in the working directory."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID; never falls back to the active session. If session_index is also supplied, both must identify the same session."`
}

type DeviceRecordStopOutput struct {
	Success         bool                     `json:"success"`
	RecordingID     string                   `json:"recording_id,omitempty"`
	SessionID       string                   `json:"session_id,omitempty"`
	Path            string                   `json:"path,omitempty"`
	SizeBytes       int                      `json:"size_bytes,omitempty"`
	DurationSeconds float64                  `json:"duration_seconds,omitempty"`
	LimitReached    bool                     `json:"limit_reached,omitempty"`
	Warning         string                   `json:"warning,omitempty"`
	Error           string                   `json:"error,omitempty"`
	NextSteps       []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) registerDeviceRecordTools() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_record_start",
		Description: "Start an on-demand screen recording of a running iOS or Android session, separate from the full-session recording, which is unchanged. One recording at a time per session; it stops on its own after 180 seconds or about 160 MiB (the busiest iOS screens reach the size limit after about a minute). Call device_record_stop to save the MP4; stopping the session first discards it. Not available on Web sessions.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Start Screen Recording",
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceRecordStart)
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_record_stop",
		Description: "Stop the on-demand screen recording that device_record_start began and save just that span as an MP4 on this machine within seconds. The session keeps running, so you can start another recording. Returns the file path, size, duration and limit_reached (true when the recording hit its time or size limit and stopped early).",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Stop Screen Recording",
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceRecordStop)
}

func (s *Server) handleDeviceRecordStart(ctx context.Context, req *mcp.CallToolRequest, input DeviceRecordStartInput) (*mcp.CallToolResult, DeviceRecordStartOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID, "start_screen_recording")
	var start devicesession.ScreenRecordingStart
	if err == nil {
		start, err = s.sessionMgr.StartScreenRecording(ctx, session)
	}
	if err != nil {
		recordScreenRecordingToolOutcome(ctx, session, devicesession.ScreenRecordingFailureStatus(err))
		return nil, DeviceRecordStartOutput{Error: err.Error(), RecordingID: start.RecordingID, NextSteps: errorNextSteps(err)}, nil
	}
	recordScreenRecordingToolOutcome(ctx, session, "started")
	return nil, DeviceRecordStartOutput{
		Success: true, RecordingID: start.RecordingID, SessionID: start.SessionID,
		MaxSeconds: start.MaxSeconds, MaxBytes: start.MaxBytes,
		NextSteps: []devicesession.NextStep{{Tool: "device_record_stop", Params: fmt.Sprintf("recording_id=%q", start.RecordingID), Reason: "Save the recording as an MP4 once the steps you want on video are done"}},
	}, nil
}

func (s *Server) handleDeviceRecordStop(ctx context.Context, req *mcp.CallToolRequest, input DeviceRecordStopInput) (*mcp.CallToolResult, DeviceRecordStopOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID, "stop_screen_recording")
	var clip devicesession.ScreenRecordingClip
	if err == nil {
		clip, err = s.sessionMgr.StopScreenRecording(ctx, session, input.RecordingID, input.OutputPath)
	}
	if err != nil {
		recordScreenRecordingToolOutcome(ctx, session, devicesession.ScreenRecordingFailureStatus(err))
		return nil, DeviceRecordStopOutput{Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	recordScreenRecordingToolOutcome(ctx, session, devicesession.ScreenRecordingSavedStatus(clip))
	return nil, DeviceRecordStopOutput{
		Success: true, RecordingID: clip.RecordingID, SessionID: clip.SessionID, Path: clip.Path,
		SizeBytes: clip.SizeBytes, DurationSeconds: clip.DurationSeconds, LimitReached: clip.LimitReached, Warning: clip.Warning,
	}, nil
}

func recordScreenRecordingToolOutcome(ctx context.Context, session *devicesession.DeviceSession, status string) {
	properties := map[string]interface{}{"domain": devicesession.ScreenRecordingAnalyticsDomain, "domain_status": status}
	if session != nil && session.SessionID != "" {
		properties["entity_id"] = session.SessionID
	}
	analytics.SetMCPToolCallProperties(ctx, properties)
}
