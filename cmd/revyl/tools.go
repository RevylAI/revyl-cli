package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/revyl/cli/internal/timing"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/sessionprofile"
	"github.com/revyl/cli/internal/toolcatalog"
	"github.com/spf13/cobra"
)

const (
	toolInputLimitBytes            = 256 * 1024
	toolOutputLimitBytes           = 120000
	toolSearchSchemaLimit          = 6
	toolCallAPIErrorPathEnvVarName = "REVYL_TOOL_CALL_API_ERROR_PATH"
)

func newToolsCommand() *cobra.Command {
	command := &cobra.Command{Use: "tools", Short: "Discover and call composable investigation tools", Long: "Discover tools, inspect their schemas, then call with a JSON object. Use '-' to read private arguments from stdin. Results preserve the underlying CLI JSON contract. No shell code is accepted."}
	command.AddCommand(&cobra.Command{Use: "search [words]", Short: "Find tools by intent (JSON)", Long: "Find tools whose name and description contain every word. When at most 6 tools match, each result includes its input_schema, so a narrow search replaces a separate describe call.", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		catalog, err := toolcatalog.Build(cmd.Root(), investigationToolSpecs())
		if err != nil {
			return err
		}
		query := ""
		if len(args) > 0 {
			query = args[0]
		}
		matches := searchInvestigationTools(catalog, query)
		if len(matches) == 0 {
			cmd.PrintErrln("No tool matches. tools search finds tools by what they do, not your app's data; to find screens, call atlas.search.")
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(matches)
	}})
	command.AddCommand(&cobra.Command{Use: "describe <tool>", Short: "Read a tool's input schema and command mapping", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		tool, err := findInvestigationTool(cmd, args[0])
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(tool)
	}})
	call := &cobra.Command{Use: "call <tool> <json|->", Short: "Execute a validated tool call; '-' reads JSON from stdin", Args: cobra.ExactArgs(2), RunE: runInvestigationTool}
	call.Flags().Int("max-output-bytes", toolOutputLimitBytes, "Maximum result bytes (4096..120000); lower for a model context budget")
	call.Flags().Bool("read-only", false, "Reject tools that change remote state")
	call.Flags().Bool("view", false, "Return data with a replayable native view recipe")
	command.AddCommand(call)
	command.AddCommand(&cobra.Command{Use: "cookbook [name]", Short: "Read reusable investigation workflows and evidence boundaries", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(toolcatalog.Cookbooks())
		}
		for _, cookbook := range toolcatalog.Cookbooks() {
			if cookbook.Name == args[0] {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(cookbook)
			}
		}
		return fmt.Errorf("unknown cookbook; run revyl tools cookbook")
	}})
	command.AddCommand(&cobra.Command{Use: "hydrate <view-json|->", Short: "Re-run a read-only native view recipe using current authorization", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		raw, err := readToolInput(cmd, args[0])
		if err != nil {
			return err
		}
		var view toolcatalog.View
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		decoder.DisallowUnknownFields()
		if err = decoder.Decode(&view); err != nil {
			return fmt.Errorf("invalid native view recipe")
		}
		if decoder.Decode(new(any)) != io.EOF {
			return fmt.Errorf("expected one native view recipe")
		}
		tool, err := findInvestigationTool(cmd, view.Query.Tool)
		if err != nil {
			return err
		}
		if err = tool.ValidateView(view); err != nil {
			return err
		}
		return executeInvestigationTool(cmd, tool, view.Query.Arguments, &view)
	}})
	for _, child := range command.Commands() {
		run := child.RunE
		child.RunE = func(cmd *cobra.Command, args []string) error {
			err := run(cmd, args)
			if err != nil && (cmd.Name() == "call" || cmd.Name() == "describe" || cmd.Name() == "hydrate") {
				var failure *investigationError
				if !errors.As(err, &failure) {
					failure = &investigationError{Code: "invalid_arguments", Message: "Invalid tool call. Use tools search and tools describe to check the operation, required arguments, and read-only policy.", Recovery: []toolRecovery{}}
				}
				if encodeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
					SchemaVersion int                 `json:"schema_version"`
					Error         *investigationError `json:"error"`
				}{1, failure}); encodeErr != nil {
					return encodeErr
				}
			}
			return analytics.WithSafeDiagnostic(err, "investigation command failed")
		}
	}
	return command
}

type investigationToolSummary struct {
	Name        string                   `json:"name"`
	Description string                   `json:"description"`
	ReadOnly    bool                     `json:"read_only"`
	InputSchema *toolcatalog.InputSchema `json:"input_schema,omitempty"`
}

func searchInvestigationTools(catalog []toolcatalog.Definition, query string) []investigationToolSummary {
	words := strings.Fields(strings.ToLower(query))
	matched := []toolcatalog.Definition{}
	for _, tool := range catalog {
		match := true
		for _, word := range words {
			if !strings.Contains(strings.ToLower(tool.Name+" "+tool.Description), word) {
				match = false
			}
		}
		if match {
			matched = append(matched, tool)
		}
	}
	matches := make([]investigationToolSummary, len(matched))
	for index, tool := range matched {
		matches[index] = investigationToolSummary{Name: tool.Name, Description: tool.Description, ReadOnly: tool.ReadOnly}
		if len(matched) <= toolSearchSchemaLimit {
			schema := tool.InputSchema
			matches[index].InputSchema = &schema
		}
	}
	return matches
}

func findInvestigationTool(cmd *cobra.Command, name string) (toolcatalog.Definition, error) {
	catalog, err := toolcatalog.Build(cmd.Root(), investigationToolSpecs())
	if err != nil {
		return toolcatalog.Definition{}, err
	}
	for _, tool := range catalog {
		if tool.Name == name {
			return tool, nil
		}
	}
	return toolcatalog.Definition{}, &investigationError{Code: "invalid_arguments", Message: "No tool has that name; revyl tools search lists them. Any other Revyl command, such as creating a test, runs as a revyl command in a shell.", Recovery: []toolRecovery{}}
}

func runInvestigationTool(cmd *cobra.Command, args []string) error {
	tool, err := findInvestigationTool(cmd, args[0])
	if err != nil {
		return err
	}
	readOnly, _ := cmd.Flags().GetBool("read-only")
	if readOnly && !tool.ReadOnly {
		return fmt.Errorf("this tool writes data and is unavailable in read-only mode")
	}
	raw, err := readToolInput(cmd, args[1])
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var input map[string]any
	if err = decoder.Decode(&input); err != nil || input == nil {
		return fmt.Errorf("tool arguments must be a JSON object")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("tool arguments must contain exactly one JSON object")
	}
	var view *toolcatalog.View
	withView, _ := cmd.Flags().GetBool("view")
	if withView {
		recipe, err := tool.View(input)
		if err != nil {
			return err
		}
		view = &recipe
	}
	return executeInvestigationTool(cmd, tool, input, view)
}

func readToolInput(cmd *cobra.Command, value string) ([]byte, error) {
	var reader io.Reader = strings.NewReader(value)
	if value == "-" {
		reader = cmd.InOrStdin()
	}
	raw, err := io.ReadAll(io.LimitReader(reader, toolInputLimitBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read tool arguments: %w", err)
	}
	if len(raw) > toolInputLimitBytes {
		return nil, fmt.Errorf("tool arguments exceed %d bytes", toolInputLimitBytes)
	}
	return raw, nil
}

func executeInvestigationTool(cmd *cobra.Command, tool toolcatalog.Definition, input map[string]any, view *toolcatalog.View) error {
	outputLimit := toolOutputLimitBytes
	if cmd.Flags().Lookup("max-output-bytes") != nil {
		outputLimit, _ = cmd.Flags().GetInt("max-output-bytes")
	}
	if outputLimit < 4096 || outputLimit > toolOutputLimitBytes {
		return fmt.Errorf("max-output-bytes must be 4096..120000")
	}
	argumentInput := input
	if _, present := input["idempotency_key"]; tool.Name == "agents.run" && !present {
		argumentInput = maps.Clone(input)
		argumentInput["idempotency_key"] = uuid.NewString()
	}
	argv, err := tool.Arguments(argumentInput)
	if err != nil {
		failure := toolFailure(tool, input, "invalid_arguments", "Invalid arguments: "+err.Error()+". Use tools describe "+tool.Name+" to check parameter names, types, and limits.")
		var parameterErr *toolcatalog.ParameterError
		if name, ok := input["app"].(string); ok && errors.As(err, &parameterErr) && parameterErr.Parameter == "app" && strings.TrimSpace(name) != "" && len(name) <= 120 {
			failure.Message = "Invalid arguments: app takes an app id (UUID) from an apps.list result, not a name. Call apps.list with search set to the name, then pass the id it returns."
			failure.Recovery = append(failure.Recovery, toolRecovery{Tool: "apps.list", Arguments: map[string]any{"search": name}})
		}
		return failure
	}
	devMode, _ := cmd.Flags().GetBool("dev")
	if devMode {
		argv = append([]string{"--dev"}, argv...)
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, executable, argv...)
	for _, key := range []string{"body", "text"} {
		value, ok := input[key].(string)
		if !ok {
			continue
		}
		for index, arg := range child.Args {
			if strings.HasPrefix(arg, "--"+key+"=") {
				child.Args[index] = "--" + key + "-file=-"
			}
		}
		child.Stdin = strings.NewReader(value)
	}
	if lines, ok := toolcatalog.LaunchStdin(input); ok {
		child.Stdin = strings.NewReader(lines)
	}
	child.WaitDelay = 2 * time.Second
	apiErrorFile, err := os.CreateTemp("", "revyl-tool-call-api-error-*.json")
	if err != nil {
		return err
	}
	apiErrorFile.Close()
	defer os.Remove(apiErrorFile.Name())
	child.Env = append(os.Environ(), "REVYL_TELEMETRY_DISABLED=1", toolCallAPIErrorPathEnvVarName+"="+apiErrorFile.Name())
	stdout := &boundedToolOutput{limit: outputLimit, cancel: cancel}
	stderr := &boundedToolOutput{limit: 16000, cancel: cancel}
	child.Stdout, child.Stderr = stdout, stderr
	argumentNames := make([]string, 0, len(input))
	for key := range input {
		argumentNames = append(argumentNames, key)
	}
	sort.Strings(argumentNames)
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "investigation." + tool.Name, DomainStatus: "attempted", Properties: map[string]interface{}{"argument_names": argumentNames}})
	releaseAPIKey, err := auth.PassEnvironmentAPIKey(child)
	if err != nil {
		return err
	}
	defer releaseAPIKey()
	childStarted := time.Now()
	err = child.Run()
	timing.RecordChild(childStarted)
	var exitErr *exec.ExitError
	if tool.ReadOnly && errors.As(err, &exitErr) && ctx.Err() == nil {
		var result map[string]json.RawMessage
		if json.Unmarshal(stdout.Bytes(), &result) == nil && result["error"] == nil {
			err = nil
		}
	}
	if err != nil {
		var refusal struct {
			Code       string                `json:"code"`
			Error      string                `json:"error"`
			Errors     []api.AgentInputError `json:"errors"`
			StatusCode int                   `json:"status_code"`
			NextStep   string                `json:"next_step"`
		}
		parsed := json.Unmarshal(stdout.Bytes(), &refusal) == nil && refusal.Error != ""
		clientError := refusal.StatusCode >= http.StatusBadRequest && refusal.StatusCode < http.StatusInternalServerError && refusal.StatusCode != http.StatusTooManyRequests
		rateLimited := refusal.StatusCode == http.StatusTooManyRequests && refusal.Code != ""
		namedReadRefusal := tool.ReadOnly && refusal.Code != "" && (clientError || rateLimited || refusal.StatusCode == 0)
		writeRefused := clientError || rateLimited || tool.Name == "agents.run" && api.AgentRunNotStartedCode(refusal.Code) || strings.HasPrefix(tool.Name, "slack.") && api.SlackAppNotSentCode(refusal.Code)
		if parsed && (namedReadRefusal || !tool.ReadOnly && writeRefused) {
			code := refusal.Code
			if code == "" {
				code = "write_refused"
			}
			sentences := []string{refusal.Error}
			for _, inputError := range refusal.Errors {
				sentences = append(sentences, strings.TrimPrefix(inputError.JsonPointer+": "+inputError.Message, ": "))
			}
			if refusal.NextStep != "" {
				sentences = append(sentences, refusal.NextStep)
			}
			for index, sentence := range sentences {
				sentences[index] = strings.TrimSuffix(sentence, ".")
			}
			return toolFailure(tool, input, code, strings.Join(sentences, ". ")+".")
		}
		var apiError struct {
			StatusCode int    `json:"status_code"`
			Message    string `json:"message"`
		}
		if recorded, readErr := os.ReadFile(apiErrorFile.Name()); readErr == nil && json.Unmarshal(recorded, &apiError) == nil && (apiError.StatusCode == http.StatusBadRequest || apiError.StatusCode == http.StatusUnprocessableEntity) {
			return toolFailure(tool, input, "invalid_arguments", apiError.Message)
		}
		if !tool.ReadOnly {
			if refusal, refused := sessionprofile.RefusalFromOutput(stderr.String()); refused {
				// Atlas Chat takes only the codes in agents/atlas-chat-runtime/src/chat/cliFailure.ts, so the refusal's own code rides in its message.
				return toolFailure(tool, input, "invalid_arguments", refusal.Error())
			}
			if code, message := classifyInvestigationFailure(stderr.String()); code == "invalid_arguments" {
				return toolFailure(tool, input, code, message)
			}
			if tool.Name == "agents.run" {
				failure := toolFailure(tool, input, "write_outcome_unknown", "Revyl may have accepted the run anyway. To get it without starting a second one, call agents.run again with the recovery arguments, which keep its idempotency_key.")
				failure.Recovery = append(failure.Recovery, toolRecovery{Tool: tool.Name, Arguments: argumentInput})
				return failure
			}
			return toolFailure(tool, input, "write_outcome_unknown", "The write did not return a confirmed result and may have completed. Inspect existing results before retrying; preserve client_request_id when supported.")
		}
		if stdout.exceeded || stderr.exceeded {
			failure := toolFailure(tool, input, "result_too_large", "")
			failure.LimitBytes = outputLimit
			return failure
		}
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return toolFailure(tool, input, "cancelled", "Tool cancelled; no result was accepted.")
			}
			return toolFailure(tool, input, "timeout", "Tool exceeded 60 seconds; narrow the query or use another evidence source.")
		}
		if tool.Name == "reports.inspect" {
			var envelope struct {
				SchemaVersion int                 `json:"schema_version"`
				Error         *investigationError `json:"error"`
			}
			if json.Unmarshal(stdout.Bytes(), &envelope) == nil && envelope.SchemaVersion == 1 && envelope.Error != nil && envelope.Error.Tool == tool.Name {
				return envelope.Error
			}
		}
		return readFailure(tool, input, apiError.StatusCode, stderr.String())
	}
	if !json.Valid(stdout.Bytes()) {
		return toolFailure(tool, input, "invalid_response", "Tool returned invalid JSON; no result was accepted.")
	}
	payload := stdout.Bytes()
	if view != nil {
		viewPayload, marshalErr := json.Marshal(struct {
			View *toolcatalog.View `json:"view"`
			Data json.RawMessage   `json:"data"`
		}{view, stdout.Bytes()})
		if marshalErr != nil {
			return marshalErr
		}
		if len(viewPayload)+1 > outputLimit {
			failure := toolFailure(tool, input, "result_too_large", "")
			failure.LimitBytes = outputLimit
			return failure
		}
		payload = append(viewPayload, '\n')
	}
	_, err = cmd.OutOrStdout().Write(payload)
	if err == nil {
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "investigation." + tool.Name, DomainStatus: "completed"})
	}
	return err
}

func investigationFailureHint(stderr string) string {
	message := strings.ToLower(stderr)
	switch {
	case strings.Contains(message, "not captured in fast mode"):
		return "this diagnostic was not captured in fast mode; read the run's logs or video, or start a new run without fast mode"
	case strings.Contains(message, "context deadline"), strings.Contains(message, "timed out"), strings.Contains(message, "timeout"):
		return "query timed out; scope to a build, report, or smaller time window before retrying"
	case strings.Contains(message, "500"), strings.Contains(message, "502"), strings.Contains(message, "503"), strings.Contains(message, "504"):
		return "backend read failed; try a smaller scope or another evidence source"
	case strings.Contains(message, "no such host"), strings.Contains(message, "connection refused"), strings.Contains(message, "dial tcp"), strings.Contains(message, "tls handshake timeout"):
		return "backend unavailable; check the configured backend connection before retrying"
	case strings.Contains(message, "not authenticated"), strings.Contains(message, "auth login"), strings.Contains(message, "401"):
		return "authentication unavailable; authenticate the CLI for the selected environment"
	case strings.Contains(message, "no device logs"), strings.Contains(message, "not yet available"), strings.Contains(message, "no hardware metrics"), strings.Contains(message, "no network"), strings.Contains(message, "no device state"):
		return "this diagnostic was not captured or is not available yet; inspect report capture availability"
	case strings.Contains(message, "403"), strings.Contains(message, "404"), strings.Contains(message, "not found"):
		return "resource unavailable; verify the exact identifier and organization"
	default:
		return "the underlying read failed; narrow the query or inspect the command shown by tools describe"
	}
}

type boundedToolOutput struct {
	buffer   bytes.Buffer
	limit    int
	exceeded bool
	cancel   context.CancelFunc
}

func (b *boundedToolOutput) Len() int       { return b.buffer.Len() }
func (b *boundedToolOutput) Bytes() []byte  { return b.buffer.Bytes() }
func (b *boundedToolOutput) String() string { return b.buffer.String() }

func (b *boundedToolOutput) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		b.exceeded = true
		b.cancel()
		return 0, fmt.Errorf("tool output budget exceeded")
	}
	return b.buffer.Write(p)
}
