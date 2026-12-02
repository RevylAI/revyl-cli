//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type deviceTargetPair struct {
	Model   string `json:"Model"`
	Runtime string `json:"Runtime"`
}

type deviceModelStartResponse struct {
	SessionID       string `json:"session_id"`
	DefaultsApplied []struct {
		Flag  string `json:"flag"`
		Value string `json:"value"`
	} `json:"defaults_applied"`
}

// TestDeviceStartWithDeviceModelOnly starts a device by model alone through
// `revyl device start` and the local MCP server's start_device_session, and
// checks both refuse a model the live device-target catalog doesn't offer.
//
// Gated by REVYL_E2E_DEVICE=true because it starts two device sessions.
func TestDeviceStartWithDeviceModelOnly(t *testing.T) {
	if os.Getenv("REVYL_E2E_DEVICE") != "true" {
		t.Skip("REVYL_E2E_DEVICE not set; skipping device tests (slow/expensive)")
	}
	platform := os.Getenv("REVYL_E2E_DEVICE_PLATFORM")
	if platform == "" {
		platform = "ios"
	}
	projectDir := t.TempDir()
	const unknownModel = "Revyl E2E Unknown Model"

	pairs := runCLIJSON[map[string][]deviceTargetPair](t, "device", "targets", "--json")[platform]
	if len(pairs) == 0 {
		t.Fatalf("device targets lists no %s pairs", platform)
	}
	model := pairs[0].Model
	var modelRuntimes []string
	for _, pair := range pairs {
		if pair.Model == model {
			modelRuntimes = append(modelRuntimes, pair.Runtime)
		}
	}

	step(t, "cli_refuses_unknown_model", func(st *testing.T) {
		result := runCLIExpectFail(st, "-C", projectDir, "device", "start", "--platform", platform, "--device-model", unknownModel, "--no-open", "--json")
		if !strings.Contains(result.Stderr, "unsupported") {
			st.Fatalf("refusal does not name the unsupported model: %s", result.Stderr)
		}
	})

	step(t, "cli_model_only_start_uses_a_runtime_the_model_supports", func(st *testing.T) {
		started := runCLIJSON[deviceModelStartResponse](st, "-C", projectDir, "device", "start", "--platform", platform, "--device-model", model, "--no-open", "--json")
		t.Cleanup(func() { _ = runCLI(t, "-C", projectDir, "device", "stop", "-s", started.SessionID) })
		if len(started.DefaultsApplied) != 1 || started.DefaultsApplied[0].Flag != "os-version" || !slices.Contains(modelRuntimes, started.DefaultsApplied[0].Value) {
			st.Fatalf("defaults_applied = %+v, want one os-version default from %v", started.DefaultsApplied, modelRuntimes)
		}
		if result := runCLI(t, "-C", projectDir, "device", "stop", "-s", started.SessionID); result.ExitCode != 0 {
			st.Fatalf("device stop failed: %s\n%s", result.Stdout, result.Stderr)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	server := exec.CommandContext(ctx, revylBin, "-C", projectDir, "mcp", "serve")
	server.Env = append(os.Environ(), "REVYL_BACKEND_URL="+backendURL, "REVYL_API_KEY="+apiKey, "NO_COLOR=1")
	session, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "revyl-e2e", Version: "0"}, nil).Connect(ctx, &mcpsdk.CommandTransport{Command: server}, nil)
	if err != nil {
		t.Fatalf("connect to revyl mcp serve: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	startDeviceSession := func(st *testing.T, arguments map[string]any) map[string]any {
		st.Helper()
		result, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "start_device_session", Arguments: arguments})
		if err != nil {
			st.Fatalf("start_device_session: %v", err)
		}
		output, ok := result.StructuredContent.(map[string]any)
		if !ok {
			st.Fatalf("start_device_session returned no structured output: %+v", result)
		}
		return output
	}

	step(t, "mcp_refuses_unknown_model", func(st *testing.T) {
		output := startDeviceSession(st, map[string]any{"platform": platform, "device_model": unknownModel})
		if output["success"] != false || !strings.Contains(output["error"].(string), "unsupported") {
			st.Fatalf("start_device_session = %v, want an unsupported-model refusal", output)
		}
	})

	step(t, "mcp_model_only_start_warns_with_a_runtime_the_model_supports", func(st *testing.T) {
		output := startDeviceSession(st, map[string]any{"platform": platform, "device_model": model})
		sessionID, _ := output["session_id"].(string)
		stopDeviceSession := func() (*mcpsdk.CallToolResult, error) {
			return session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "stop_device_session", Arguments: map[string]any{"session_id": sessionID}})
		}
		if sessionID != "" {
			t.Cleanup(func() { _, _ = stopDeviceSession() })
		}
		if output["success"] != true {
			st.Fatalf("start_device_session = %v, want success", output)
		}
		warnings, _ := output["warnings"].([]any)
		if !slices.ContainsFunc(warnings, func(warning any) bool {
			text, _ := warning.(string)
			return slices.ContainsFunc(modelRuntimes, func(runtime string) bool { return strings.Contains(text, "Using "+runtime+" for device_model") })
		}) {
			st.Fatalf("warnings = %v, want one naming a runtime from %v", warnings, modelRuntimes)
		}
		stopped, err := stopDeviceSession()
		if err != nil {
			st.Fatalf("stop_device_session: %v", err)
		}
		if stopOutput, _ := stopped.StructuredContent.(map[string]any); stopOutput["success"] != true {
			st.Fatalf("stop_device_session = %v, want success", stopOutput)
		}
	})
}
