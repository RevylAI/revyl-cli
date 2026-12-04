package mcp

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ComputerReportToolInput names the computer and the report format to read.
type ComputerReportToolInput struct {
	ComputerSessionID string `json:"computer_session_id,omitempty" jsonschema:"Computer run UUID to target exactly; give it or computer_name."`
	ComputerName      string `json:"computer_name,omitempty" jsonschema:"A persistent computer's name, in place of computer_session_id: its current run."`
	ReportFormat      string `json:"report_format,omitempty" jsonschema:"json (the default) for the report's evidence, atif for its ATIF trajectory, or performance for CPU, memory, disk, network and fps samples and statistics."`
}

// ComputerReportToolOutput carries the report as the API returned it.
type ComputerReportToolOutput struct {
	Report json.RawMessage `json:"report,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func (s *Server) registerComputerReportTool() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "computer_report",
		Description: "Read a Revyl computer's report, as revyl computer report does, by computer_session_id or a persistent computer's computer_name: its evidence and steps (json), its ATIF trajectory (atif), or its performance samples and whole-run statistics (performance). Starts nothing.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "Computer Report",
			ReadOnlyHint:  true,
			OpenWorldHint: boolPtr(true),
		},
	}, s.handleComputerReport)
}

func (s *Server) handleComputerReport(ctx context.Context, _ *mcp.CallToolRequest, input ComputerReportToolInput) (*mcp.CallToolResult, ComputerReportToolOutput, error) {
	fail := func(err error) (*mcp.CallToolResult, ComputerReportToolOutput, error) {
		return &mcp.CallToolResult{IsError: true}, ComputerReportToolOutput{Error: err.Error()}, nil
	}
	if failure := s.refreshDevAuthentication(); failure != nil {
		return authenticationGateResult(failure), ComputerReportToolOutput{Error: failure.Message}, nil
	}
	id, err := s.computerToolTarget(ctx, ComputerToolInput{ComputerSessionID: input.ComputerSessionID, ComputerName: input.ComputerName})
	if err != nil {
		return fail(err)
	}
	var report any
	switch input.ReportFormat {
	case "", "json":
		report, err = s.apiClient.GetComputerReport(ctx, id)
	case "atif":
		report, err = s.apiClient.GetComputerATIF(ctx, id)
	case "performance":
		report, err = s.apiClient.GetComputerPerformanceReport(ctx, id, 0)
	default:
		return fail(errors.New("report_format must be json, atif or performance"))
	}
	if err != nil {
		return fail(err)
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		return fail(errors.New("computer report could not be encoded"))
	}
	return nil, ComputerReportToolOutput{Report: encoded}, nil
}
