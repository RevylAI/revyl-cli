package mcp

import (
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/revyl/cli/internal/api"
)

func TestGetRunSummaryFailureReachesTheAgent(t *testing.T) {
	s := &Server{apiClient: api.NewClientWithBaseURL("test-api-key", "http://127.0.0.1:1"), workDir: t.TempDir()}
	s.mcpServer = mcpsdk.NewServer(&mcpsdk.Implementation{Name: "test", Version: "test"}, nil)
	s.registerRunInspectTools()

	result := callServerTool(t, s, "get_run_summary", map[string]any{"task_id": ""})

	if text := persistentComputerErrorText(result); !result.IsError || !strings.Contains(text, "task_id is required") {
		t.Fatalf("result = error %v %q, want the tool's own failure", result.IsError, text)
	}
}
