package mcp

import (
	"context"
	"errors"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/revyl/cli/internal/api"
)

// ComputerStepToolInput is one plain-language step, wait or open on a computer.
type ComputerStepToolInput struct {
	ComputerSessionID string  `json:"computer_session_id,omitempty" jsonschema:"Computer run UUID to target exactly; give it or computer_name."`
	ComputerName      string  `json:"computer_name,omitempty" jsonschema:"A persistent computer's name, in place of computer_session_id: its current run."`
	Action            string  `json:"action" jsonschema:"required,One of instruction, validation, extract, wait or open."`
	Description       string  `json:"description,omitempty" jsonschema:"instruction: what to click, double-click, right-click or type into, in plain language. validation and wait: the statement to check. extract: the value to read."`
	App               string  `json:"app,omitempty" jsonschema:"open: an application's name, such as Safari or Google Chrome."`
	URL               string  `json:"url,omitempty" jsonschema:"open: an http or https page, opened in app, or in Safari when app is empty."`
	TimeoutSeconds    float64 `json:"timeout_seconds,omitempty" jsonschema:"wait: seconds to keep checking, 1-120 (default 30). open: seconds to wait for the app to be frontmost, 1-60 (default 15)."`
	Engine            string  `json:"engine,omitempty" jsonschema:"instruction, validation and extract only: who answers: local (the computer's own vision model), hosted (Revyl's hosted grounding), or auto (local first, hosted as the fallback; the default)."`
}

// ComputerStepToolOutput is the hosted MCP computer_step result: the fields its
// action fills, the rest left out.
type ComputerStepToolOutput struct {
	Action           string                  `json:"action,omitempty"`
	ComputerID       string                  `json:"computer_id,omitempty"`
	Status           string                  `json:"status,omitempty"`
	Success          bool                    `json:"success"`
	StatusReason     *string                 `json:"status_reason,omitempty"`
	ValidationResult *bool                   `json:"validation_result,omitempty"`
	Extracted        *string                 `json:"extracted,omitempty"`
	Point            []int                   `json:"point,omitempty"`
	Reason           *string                 `json:"reason,omitempty"`
	App              string                  `json:"app,omitempty"`
	FrontmostApp     *string                 `json:"frontmost_app,omitempty"`
	Last             *api.ComputerStepResult `json:"last,omitempty"`
	Engine           string                  `json:"engine,omitempty"`
	Attempts         int                     `json:"attempts"`
	Seconds          float64                 `json:"seconds"`
	Message          string                  `json:"message,omitempty"`
	Error            string                  `json:"error,omitempty"`
}

const computerStepUncertainMessage = "Revyl could not confirm this step, so it is not a pass; input may already have been sent. Take a screenshot before acting again."

func (s *Server) registerComputerStepTool() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "computer_step",
		Description: `Plain-language actions on a Revyl computer, by computer_session_id or a persistent computer's computer_name. Actions:
  instruction - click the one thing description names; "double-click report.pdf", "right-click the file" and "type refund into the Search field" send that click, or click the field and type the text
  validation  - check description against the screen once
  extract     - read the value description names off the screen
  wait        - check description against the screen until it holds or timeout_seconds pass, with a growing pause and never a blind sleep; status passed or timed_out
  open        - open app, a url, or url in app on a Mac computer and return once the app is frontmost; status opened, failed or timed_out. opened does not mean a page finished loading: follow with wait on its content
Prefer these to computer's coordinates: each checks the screen itself and answers passed, failed or uncertain, except an instruction hosted grounding answered, which is not checked after its click. engine (instruction, validation and extract only) picks who answers: auto, local or hosted. The result has the hosted Revyl MCP computer_step's fields. Never repeat an instruction that came back uncertain; take a screenshot first.`,
		Annotations: &mcp.ToolAnnotations{
			Title:           "Computer Step",
			OpenWorldHint:   boolPtr(true),
			DestructiveHint: boolPtr(true),
		},
	}, s.handleComputerStep)
}

func (s *Server) handleComputerStep(ctx context.Context, _ *mcp.CallToolRequest, input ComputerStepToolInput) (*mcp.CallToolResult, ComputerStepToolOutput, error) {
	fail := func(err error) (*mcp.CallToolResult, ComputerStepToolOutput, error) {
		return &mcp.CallToolResult{IsError: true}, ComputerStepToolOutput{Error: err.Error()}, nil
	}
	if failure := s.refreshDevAuthentication(); failure != nil {
		return authenticationGateResult(failure), ComputerStepToolOutput{Error: failure.Message}, nil
	}
	isOpen := input.Action == "open"
	if !isOpen && (input.App != "" || input.URL != "") {
		return fail(errors.New("app and url are only valid for open"))
	}
	if isOpen && strings.TrimSpace(input.Description) != "" {
		return fail(errors.New("description is not valid for open; give app, url or both"))
	}
	if input.TimeoutSeconds != 0 && input.Action != "wait" && !isOpen {
		return fail(errors.New("timeout_seconds is only valid for wait or open"))
	}
	if input.Engine != "" && (input.Action == "wait" || isOpen) {
		return fail(errors.New("engine applies to instruction, validation and extract"))
	}
	id, err := s.computerToolTarget(ctx, ComputerToolInput{ComputerSessionID: input.ComputerSessionID, ComputerName: input.ComputerName})
	if err != nil {
		return fail(err)
	}
	output := ComputerStepToolOutput{Action: input.Action, ComputerID: id.String()}
	switch input.Action {
	case "instruction", "validation", "extract":
		engine := input.Engine
		if engine == "" {
			engine = "auto"
		}
		var step *api.ComputerStepResult
		step, err = s.apiClient.RunComputerStep(ctx, id, api.ComputerStepRequest{StepType: input.Action, Description: input.Description, Engine: engine, Via: "mcp"})
		if step != nil {
			output.Status, output.Success, output.StatusReason, output.ValidationResult = step.Status, step.Success, step.StatusReason, step.ValidationResult
			output.Engine, output.Attempts, output.Seconds = step.Engine, step.Attempts, step.Seconds
			if step.ExtractedData != nil {
				output.Extracted = &step.ExtractedData.Information
			}
			if step.Point != nil {
				output.Point = []int{step.Point.X, step.Point.Y}
			}
			if step.Status == "uncertain" {
				output.Message = computerStepUncertainMessage
			}
		}
	case "wait":
		timeout := input.TimeoutSeconds
		if timeout == 0 {
			timeout = api.ComputerWaitDefaultSeconds
		}
		var wait *api.ComputerWaitResult
		wait, err = s.apiClient.WaitForComputerStatement(ctx, id, api.ComputerWaitRequest{Statement: input.Description, TimeoutSeconds: timeout, Via: "mcp"})
		if wait != nil {
			output.Status, output.Success, output.Last = wait.Status, wait.Status == "passed", wait.Last
			output.Attempts, output.Seconds = wait.Attempts, wait.Seconds
		}
	case "open":
		timeout := input.TimeoutSeconds
		if timeout == 0 {
			timeout = api.ComputerAppOpenDefaultSeconds
		}
		var open *api.ComputerAppOpenResult
		open, err = s.apiClient.OpenComputerApp(ctx, id, api.ComputerAppOpenRequest{App: input.App, URL: input.URL, TimeoutSeconds: timeout, Via: "mcp"})
		if open != nil {
			output.Status, output.Success, output.Reason, output.App, output.FrontmostApp = open.Status, open.Status == "opened", open.Reason, open.App, open.FrontmostApp
			output.Attempts, output.Seconds = open.Attempts, open.Seconds
		}
	default:
		return fail(errors.New("action must be instruction, validation, extract, wait or open"))
	}
	if err != nil {
		return fail(err)
	}
	return nil, output, nil
}
