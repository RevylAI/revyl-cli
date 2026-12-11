package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/revyl/cli/internal/api"
)

const (
	agentRunsWaitDefaultTimeoutSeconds = 30
	agentRunsWaitMaxTimeoutSeconds     = 55
	agentRunsPollInterval              = 5 * time.Second
	// A wait's reads end this long after its timeout, so the whole call stays
	// under the 60 seconds a caller gives one tool call.
	agentRunsWaitReadGrace    = 4 * time.Second
	agentRunsListDefaultLimit = 25
	agentRunsListMaxLimit     = 100
)

func (s *Server) registerAgentRunTools() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name: "run_agent",
		Description: `Hand Revyl's agent a turn of work. It returns the run as soon as Revyl accepts it and never waits: wait for it with wait_for_agent_runs, read it with get_agent_run, stop it with stop_agent_run.

Without agent_conversation_id it starts a new conversation; with one it adds a follow-up turn, which needs a prompt and keeps the conversation's template and repository checkout. A run with no template needs a prompt. A template from list_agent_templates can write the first turn's message from agent_template_inputs, and a prompt sent with it is direction on top of the template's task. repository_url clones a repository the organization connected to Revyl into the sandbox before the agent starts. model, reasoning_effort and speed choose the turn's model, effort and speed from list_agent_models. A turn that leaves one out keeps its conversation's previous turn's, else the organization's default, else the model's.

The same idempotency_key with the same request returns the run already accepted instead of starting another.`,
		InputSchema: agentRunsInputSchema(nil, map[string]any{
			"prompt":                map[string]any{"type": "string", "minLength": 1, "description": "The turn's message, at most 256 KiB of UTF-8. Required unless agent_template_name names a template that writes it from its inputs."},
			"agent_conversation_id": agentRunsStringProperty("Add a follow-up turn to this conversation: the agent_conversation_id of one of its runs. Omit it to start a new conversation."),
			"agent_template_name":   agentRunsStringProperty("Start the new conversation on this template, one that list_agent_templates returns. Omit it for Revyl's base agent. Not accepted on a follow-up."),
			"agent_template_inputs": map[string]any{"type": "object", "description": "The template's inputs as one JSON object, matching its agent_template_inputs_json_schema, at most 256 KiB as JSON. Not accepted on a follow-up."},
			"repository_url":        map[string]any{"type": "string", "minLength": 1, "maxLength": 2048, "description": "Clone this repository into the sandbox before the agent starts, for example https://github.com/acme/notes. It must be a repository the organization connected to Revyl. Accepted only when a conversation starts, and not with a template that picks its own checkout, such as proof."},
			"repository_branch":     map[string]any{"type": "string", "minLength": 1, "maxLength": 255, "description": "Check out this branch's newest commit, resolved once when Revyl accepts the run. Needs repository_url. With neither this nor repository_commit_sha, the repository's default branch."},
			"repository_commit_sha": map[string]any{"type": "string", "pattern": "^[0-9a-f]{40}$", "description": "Check out exactly this commit, 40 lowercase hexadecimal characters. Needs repository_url, and can't be combined with repository_branch."},
			"model":                 agentRunsStringProperty("Run the turn on this model, one that list_agent_models returns, for example claude-opus-5-5. A subagent can't name one: it runs on the model of the run that started it."),
			"reasoning_effort":      agentRunsStringProperty("How hard the model reasons on the turn, one of its reasoning_efforts in list_agent_models, for example high. A subagent can't name one: it runs on the effort of the run that started it."),
			"speed":                 map[string]any{"type": "string", "enum": []string{"standard", "fast"}, "description": "How fast the model's provider serves the turn, one of its speeds in list_agent_models; fast uses 2x compute credits. A subagent can't name one: it runs at the speed of the run that started it."},
			"max_duration_seconds":  map[string]any{"type": "integer", "description": "End the run after this many seconds. It can only shorten the template's limit or the root run's deadline."},
			"idempotency_key":       map[string]any{"type": "string", "minLength": 1, "maxLength": 255, "description": "Makes a retry safe: the same key with the same request returns the run already accepted instead of starting another. Without one, every call starts a new run."},
		}),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Run Agent",
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleRunAgent)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "wait_for_agent_runs",
		Description: "Wait for agent runs to finish, for at most wait_timeout_seconds, then return { wait_timed_out, agent_runs } with every run as it stands. A run has finished exactly when finished_at is set: agent_run_status says how it ended (completed, stopped or failed), final_message holds the agent's last message and agent_run_output its structured output. wait_timed_out: true is an ordinary result, not a failure: the runs are still going and nothing was stopped, so call it again with the same agent_run_ids. It never stops a run.",
		InputSchema: agentRunsInputSchema([]string{"agent_run_ids"}, map[string]any{
			"agent_run_ids": map[string]any{
				"type": "array", "minItems": 1,
				"items":       map[string]any{"type": "string"},
				"description": "The agent_run_id of every run to wait for.",
			},
			"wait_timeout_seconds": map[string]any{
				"type": "integer", "minimum": 0, "maximum": agentRunsWaitMaxTimeoutSeconds, "default": agentRunsWaitDefaultTimeoutSeconds,
				"description": "Return after this many seconds even if runs are still going, 0 to 55. 0 checks once.",
			},
		}),
		Annotations: &mcp.ToolAnnotations{
			Title:         "Wait For Agent Runs",
			ReadOnlyHint:  true,
			OpenWorldHint: boolPtr(true),
		},
	}, s.handleWaitForAgentRuns)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "get_agent_run",
		Description: "Read one agent run: its status, prompt, the model, reasoning effort and speed it ran on, its final message, output, limits and link. A run has finished exactly when finished_at is set.",
		InputSchema: agentRunsInputSchema([]string{"agent_run_id"}, map[string]any{
			"agent_run_id": agentRunsStringProperty("The agent_run_id of the run to read."),
		}),
		Annotations: &mcp.ToolAnnotations{
			Title:         "Get Agent Run",
			ReadOnlyHint:  true,
			OpenWorldHint: boolPtr(true),
		},
	}, s.handleGetAgentRun)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_agent_runs",
		Description: "List the agent runs you can see, newest first: a conversation's turns, a whole tree, a run's direct subagents, or runs by status or template. Returns { agent_runs, next_cursor }; pass next_cursor as cursor for the next page.",
		InputSchema: agentRunsInputSchema(nil, agentRunsPageProperties(map[string]any{
			"agent_conversation_id": agentRunsStringProperty("Only the turns of this agent conversation."),
			"root_agent_run_id":     agentRunsStringProperty("Every run in this run's tree, the root included."),
			"parent_agent_run_id":   agentRunsStringProperty("Only the direct subagents of this run."),
			"agent_run_statuses": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Only runs in these statuses: queued, running, stopping, completed, stopped or failed.",
			},
			"agent_template_name": agentRunsStringProperty("Only runs of this agent template."),
		})),
		Annotations: &mcp.ToolAnnotations{
			Title:         "List Agent Runs",
			ReadOnlyHint:  true,
			OpenWorldHint: boolPtr(true),
		},
	}, s.handleListAgentRuns)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "stop_agent_run",
		Description: "Stop an agent run, every subagent under it, and everything those runs started that is still active. It returns the run as soon as Revyl accepts the stop, now stopping; the run reports stopped once everything under it has stopped, which wait_for_agent_runs shows. Stopping a run that already finished changes nothing and returns it as it is.",
		InputSchema: agentRunsInputSchema([]string{"agent_run_id"}, map[string]any{
			"agent_run_id": agentRunsStringProperty("The agent_run_id of the run to stop."),
		}),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Stop Agent Run",
			DestructiveHint: boolPtr(true),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleStopAgentRun)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_agent_resources",
		Description: "List what agent runs created, newest first: subagents, test and workflow executions, device and computer sessions, builds, tests, reports and more. Pass exactly one of agent_run_id, for that run and every subagent under it (a root run shows its whole tree), and agent_conversation_id, for every turn of that conversation and everything under them. Each row names the resource by resource_type and resource_id, which that kind's own tools take, and the agent_run_id that created it. Returns { agent_resources, next_cursor }; pass next_cursor as cursor for the next page.",
		InputSchema: agentRunsInputSchema(nil, agentRunsPageProperties(map[string]any{
			"agent_run_id":          agentRunsStringProperty("Resources this run and every subagent under it created. Pass this or agent_conversation_id, not both."),
			"agent_conversation_id": agentRunsStringProperty("Resources of every turn of this conversation and every subagent under them. Pass this or agent_run_id, not both."),
			"resource_types": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Only these kinds, for example agent_run, test_execution, workflow_execution, device_session or build_job.",
			},
			"is_resource_active": map[string]any{"type": "boolean", "description": "true lists only resources still queued, running or held open."},
			"only_this_run":      map[string]any{"type": "boolean", "description": "true leaves out what the subagents under agent_run_id created."},
		})),
		Annotations: &mcp.ToolAnnotations{
			Title:         "List Agent Resources",
			ReadOnlyHint:  true,
			OpenWorldHint: boolPtr(true),
		},
	}, s.handleListAgentResources)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_agent_templates",
		Description: "List the agent templates your organization can start with run_agent's agent_template_name: each one's description, input and output JSON schemas, and limits. Returns { agent_templates }. A run without a template uses Revyl's base agent.",
		InputSchema: agentRunsInputSchema(nil, map[string]any{}),
		Annotations: &mcp.ToolAnnotations{
			Title:         "List Agent Templates",
			ReadOnlyHint:  true,
			OpenWorldHint: boolPtr(true),
		},
	}, s.handleListAgentTemplates)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_agent_models",
		Description: "List the models run_agent's model can name: each one's reasoning efforts and default effort, speeds and default speed, provider and context window. Returns { agent_models, organization_agent_model_default }, the organization's default model, effort and speed, null when it has none. A turn that names no model keeps its conversation's previous turn's, else takes the organization's default, else the model with is_revyl_default.",
		InputSchema: agentRunsInputSchema(nil, map[string]any{}),
		Annotations: &mcp.ToolAnnotations{
			Title:         "List Agent Models",
			ReadOnlyHint:  true,
			OpenWorldHint: boolPtr(true),
		},
	}, s.handleListAgentModels)
}

func agentRunsInputSchema(required []string, properties map[string]any) map[string]any {
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func agentRunsStringProperty(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func agentRunsPageProperties(properties map[string]any) map[string]any {
	properties["limit"] = map[string]any{
		"type": "integer", "minimum": 1, "maximum": agentRunsListMaxLimit, "default": agentRunsListDefaultLimit,
		"description": "Rows per page, 1 to 100.",
	}
	properties["cursor"] = agentRunsStringProperty("The next_cursor of the page before. Omit it for the first page.")
	return properties
}

type RunAgentInput struct {
	Prompt              *string                   `json:"prompt,omitempty"`
	AgentConversationID *string                   `json:"agent_conversation_id,omitempty"`
	AgentTemplateName   *string                   `json:"agent_template_name,omitempty"`
	AgentTemplateInputs *map[string]api.JsonValue `json:"agent_template_inputs,omitempty"`
	RepositoryURL       *string                   `json:"repository_url,omitempty"`
	RepositoryBranch    *string                   `json:"repository_branch,omitempty"`
	RepositoryCommitSHA *string                   `json:"repository_commit_sha,omitempty"`
	Model               *string                   `json:"model,omitempty"`
	ReasoningEffort     *string                   `json:"reasoning_effort,omitempty"`
	Speed               *string                   `json:"speed,omitempty"`
	MaxDurationSeconds  *int                      `json:"max_duration_seconds,omitempty"`
	IdempotencyKey      string                    `json:"idempotency_key,omitempty"`
}

func (s *Server) handleRunAgent(ctx context.Context, _ *mcp.CallToolRequest, input RunAgentInput) (*mcp.CallToolResult, any, error) {
	request := &api.AgentRunCreateRequest{
		Prompt:              input.Prompt,
		AgentTemplateName:   input.AgentTemplateName,
		AgentTemplateInputs: input.AgentTemplateInputs,
		RepositoryUrl:       input.RepositoryURL,
		RepositoryBranch:    input.RepositoryBranch,
		RepositoryCommitSha: input.RepositoryCommitSHA,
		Model:               input.Model,
		MaxDurationSeconds:  input.MaxDurationSeconds,
	}
	if input.ReasoningEffort != nil {
		reasoningEffort := api.AgentRunCreateRequestReasoningEffort(*input.ReasoningEffort)
		request.ReasoningEffort = &reasoningEffort
	}
	if input.Speed != nil {
		speed := api.AgentRunCreateRequestSpeed(*input.Speed)
		request.Speed = &speed
	}
	if input.AgentConversationID != nil {
		conversationID, err := uuid.Parse(strings.TrimSpace(*input.AgentConversationID))
		if err != nil {
			return agentRunsFailure(errors.New("agent_conversation_id must be an agent conversation ID (a UUID), the agent_conversation_id of a run"), nil)
		}
		request.AgentConversationId = &conversationID
	}
	idempotencyKey := input.IdempotencyKey
	if idempotencyKey == "" {
		idempotencyKey = uuid.NewString()
	}
	// Only this call reports mcp; the server's other requests keep cli, so
	// sessions, tests and workflows it starts read as they did (#7904).
	run, _, err := s.apiClient.CreateAgentRun(ctx, request, idempotencyKey, "mcp")
	if err == nil {
		return nil, run, nil
	}
	if api.AgentRunNotStarted(err) {
		return agentRunsFailure(err, nil)
	}
	return agentRunsFailure(err, map[string]any{
		"idempotency_key": idempotencyKey,
		"next_step":       "Revyl may have accepted the run anyway. To get it without starting a second one, call run_agent again with the same arguments and this idempotency_key.",
	})
}

type WaitForAgentRunsInput struct {
	AgentRunIDs        []string `json:"agent_run_ids"`
	WaitTimeoutSeconds int      `json:"wait_timeout_seconds"`
}

type waitForAgentRunsOutput struct {
	WaitTimedOut bool                 `json:"wait_timed_out"`
	AgentRuns    []api.AgentRunObject `json:"agent_runs"`
}

func (s *Server) handleWaitForAgentRuns(ctx context.Context, _ *mcp.CallToolRequest, input WaitForAgentRunsInput) (*mcp.CallToolResult, any, error) {
	agentRunIDs := make([]string, 0, len(input.AgentRunIDs))
	for _, value := range input.AgentRunIDs {
		agentRunID, err := parseAgentRunsID(value, "every agent_run_ids entry")
		if err != nil {
			return agentRunsFailure(err, nil)
		}
		if !slices.Contains(agentRunIDs, agentRunID) {
			agentRunIDs = append(agentRunIDs, agentRunID)
		}
	}
	deadline := time.Now().Add(time.Duration(input.WaitTimeoutSeconds) * time.Second)
	readCtx, cancel := context.WithDeadline(ctx, deadline.Add(agentRunsWaitReadGrace))
	defer cancel()

	runs := make(map[string]api.AgentRunObject, len(agentRunIDs))
	for {
		var failedID string
		var readErr error
		for _, agentRunID := range agentRunIDs {
			if run, read := runs[agentRunID]; read && run.FinishedAt != nil {
				continue
			}
			run, err := s.apiClient.GetAgentRun(readCtx, agentRunID)
			if err != nil {
				failedID, readErr = agentRunID, err
				break
			}
			runs[agentRunID] = *run
		}
		timedOut := !time.Now().Before(deadline)
		switch {
		case ctx.Err() != nil:
			return nil, nil, ctx.Err()
		case readErr != nil && !agentRunsRequestMayRecover(readErr):
			return agentRunsFailure(readErr, map[string]any{"agent_run_id": failedID})
		case readErr != nil && timedOut:
			return agentRunsFailure(readErr, map[string]any{
				"agent_run_id": failedID,
				"next_step":    "Revyl couldn't be read before wait_timeout_seconds passed, and nothing was stopped. Call wait_for_agent_runs again with the same agent_run_ids.",
			})
		case readErr == nil:
			output := waitForAgentRunsOutput{AgentRuns: make([]api.AgentRunObject, 0, len(agentRunIDs))}
			finished := true
			for _, agentRunID := range agentRunIDs {
				output.AgentRuns = append(output.AgentRuns, runs[agentRunID])
				finished = finished && runs[agentRunID].FinishedAt != nil
			}
			if finished || timedOut {
				output.WaitTimedOut = !finished
				return nil, output, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(min(agentRunsPollInterval, time.Until(deadline))):
		}
	}
}

type GetAgentRunInput struct {
	AgentRunID string `json:"agent_run_id"`
}

func (s *Server) handleGetAgentRun(ctx context.Context, _ *mcp.CallToolRequest, input GetAgentRunInput) (*mcp.CallToolResult, any, error) {
	agentRunID, err := parseAgentRunsID(input.AgentRunID, "agent_run_id")
	if err != nil {
		return agentRunsFailure(err, nil)
	}
	run, err := s.apiClient.GetAgentRun(ctx, agentRunID)
	if err != nil {
		return agentRunsFailure(err, nil)
	}
	return nil, run, nil
}

type ListAgentRunsInput struct {
	AgentConversationID *string  `json:"agent_conversation_id,omitempty"`
	RootAgentRunID      *string  `json:"root_agent_run_id,omitempty"`
	ParentAgentRunID    *string  `json:"parent_agent_run_id,omitempty"`
	AgentRunStatuses    []string `json:"agent_run_statuses,omitempty"`
	AgentTemplateName   *string  `json:"agent_template_name,omitempty"`
	Limit               int      `json:"limit"`
	Cursor              *string  `json:"cursor,omitempty"`
}

func (s *Server) handleListAgentRuns(ctx context.Context, _ *mcp.CallToolRequest, input ListAgentRunsInput) (*mcp.CallToolResult, any, error) {
	query := agentRunsPageQuery(input.Limit, input.Cursor)
	for key, value := range map[string]*string{
		"agent_conversation_id": input.AgentConversationID,
		"root_agent_run_id":     input.RootAgentRunID,
		"parent_agent_run_id":   input.ParentAgentRunID,
	} {
		if value == nil {
			continue
		}
		id, err := parseAgentRunsID(*value, key)
		if err != nil {
			return agentRunsFailure(err, nil)
		}
		query.Set(key, id)
	}
	for _, status := range input.AgentRunStatuses {
		query.Add("agent_run_status", status)
	}
	if input.AgentTemplateName != nil {
		query.Set("agent_template_name", *input.AgentTemplateName)
	}
	page, err := s.apiClient.ListAgentRuns(ctx, query)
	if err != nil {
		return agentRunsFailure(err, nil)
	}
	if page.AgentRuns == nil {
		page.AgentRuns = []api.AgentRunObject{}
	}
	return nil, page, nil
}

type StopAgentRunInput struct {
	AgentRunID string `json:"agent_run_id"`
}

func (s *Server) handleStopAgentRun(ctx context.Context, _ *mcp.CallToolRequest, input StopAgentRunInput) (*mcp.CallToolResult, any, error) {
	agentRunID, err := parseAgentRunsID(input.AgentRunID, "agent_run_id")
	if err != nil {
		return agentRunsFailure(err, nil)
	}
	run, _, err := s.apiClient.StopAgentRun(ctx, agentRunID)
	if err != nil {
		return agentRunsFailure(err, nil)
	}
	return nil, run, nil
}

type ListAgentResourcesInput struct {
	AgentRunID          *string  `json:"agent_run_id,omitempty"`
	AgentConversationID *string  `json:"agent_conversation_id,omitempty"`
	ResourceTypes       []string `json:"resource_types,omitempty"`
	IsResourceActive    bool     `json:"is_resource_active,omitempty"`
	OnlyThisRun         bool     `json:"only_this_run,omitempty"`
	Limit               int      `json:"limit"`
	Cursor              *string  `json:"cursor,omitempty"`
}

func (s *Server) handleListAgentResources(ctx context.Context, _ *mcp.CallToolRequest, input ListAgentResourcesInput) (*mcp.CallToolResult, any, error) {
	if (input.AgentRunID == nil) == (input.AgentConversationID == nil) {
		return agentRunsFailure(errors.New("pass exactly one of agent_run_id and agent_conversation_id"), nil)
	}
	query := agentRunsPageQuery(input.Limit, input.Cursor)
	key, value := "agent_run_id", input.AgentRunID
	if input.AgentConversationID != nil {
		key, value = "agent_conversation_id", input.AgentConversationID
	}
	id, err := parseAgentRunsID(*value, key)
	if err != nil {
		return agentRunsFailure(err, nil)
	}
	query.Set(key, id)
	for _, resourceType := range input.ResourceTypes {
		query.Add("resource_type", resourceType)
	}
	if input.IsResourceActive {
		query.Set("is_resource_active", "true")
	}
	if input.OnlyThisRun {
		query.Set("only_this_run", "true")
	}
	page, err := s.apiClient.ListAgentResources(ctx, query)
	if err != nil {
		return agentRunsFailure(err, nil)
	}
	if page.AgentResources == nil {
		page.AgentResources = []api.AgentResourceRow{}
	}
	return nil, page, nil
}

type ListAgentTemplatesInput struct{}

func (s *Server) handleListAgentTemplates(ctx context.Context, _ *mcp.CallToolRequest, _ ListAgentTemplatesInput) (*mcp.CallToolResult, any, error) {
	catalog, err := s.apiClient.ListAgentTemplates(ctx)
	if err != nil {
		return agentRunsFailure(err, nil)
	}
	if catalog.AgentTemplates == nil {
		catalog.AgentTemplates = []api.AgentTemplateCatalogEntry{}
	}
	return nil, catalog, nil
}

type ListAgentModelsInput struct{}

func (s *Server) handleListAgentModels(ctx context.Context, _ *mcp.CallToolRequest, _ ListAgentModelsInput) (*mcp.CallToolResult, any, error) {
	catalog, err := s.apiClient.ListAgentModels(ctx)
	if err != nil {
		return agentRunsFailure(err, nil)
	}
	return nil, catalog, nil
}

func parseAgentRunsID(value, argument string) (string, error) {
	id, err := uuid.Parse(strings.TrimSpace(value))
	if err != nil {
		return "", errors.New(argument + " must be a UUID")
	}
	return id.String(), nil
}

func agentRunsPageQuery(limit int, cursor *string) url.Values {
	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if cursor != nil {
		query.Set("cursor", *cursor)
	}
	return query
}

// agentRunsRequestMayRecover reports whether a failed request can succeed
// unchanged: transport errors, 5xx and 429.
func agentRunsRequestMayRecover(err error) bool {
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) {
		return true
	}
	return apiErr.StatusCode >= http.StatusInternalServerError || apiErr.StatusCode == http.StatusTooManyRequests
}

// agentRunsFailure is a tool error that carries the agent runs API's refusal
// as it came, its code, message and detail, as 'revyl agent --json' prints it.
func agentRunsFailure(err error, fields map[string]any) (*mcp.CallToolResult, any, error) {
	failure := map[string]any{"code": nil, "error": err.Error(), "status_code": nil}
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		failure["status_code"] = apiErr.StatusCode
		if apiErr.Code != "" {
			failure["code"] = apiErr.Code
		}
	}
	var refusal *api.AgentRunsAPIError
	if errors.As(err, &refusal) {
		for key, value := range refusal.Body {
			failure[key] = value
		}
		failure["status_code"] = refusal.StatusCode
	}
	for key, value := range fields {
		failure[key] = value
	}
	return &mcp.CallToolResult{IsError: true}, failure, nil
}
