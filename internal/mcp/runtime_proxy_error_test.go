package mcp

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/revyl/cli/internal/devicesession"
)

func TestRuntimeProxyResponseValidationMCPFailureDoesNotInviteReplay(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("REVYL_API_KEY", "")
	calls := 0
	manager, session := runtimeDiagnosticManager(t, func(request *http.Request) (*http.Response, error) {
		calls++
		body := `{"error":"protocol_error","failure_stage":"response_validation","execution_uncertain":true,"detail":"private upstream body"}`
		return &http.Response{StatusCode: http.StatusBadGateway, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	manager.SeedSessionsForTest(manager.ActiveIndex(), map[int]*devicesession.DeviceSession{0: session})
	session.Index = 0
	manager.SeedSessionsForTest(0, nil)
	t.Cleanup(func() { manager.StopIdleTimer(0) })
	server := &Server{sessionMgr: manager}
	_, receipt, err := server.handleDeviceNavigate(context.Background(), nil, DeviceNavigateInput{SessionID: session.SessionID, URL: "https://example.test"})
	if err != nil || receipt.Success || calls != 1 {
		t.Fatalf("MCP failure lost or replayed: calls=%d receipt=%+v err=%v", calls, receipt, err)
	}
	for _, marker := range []string{"protocol_error", "failure_stage=response_validation", "execution_uncertain:", "do not repeat"} {
		if !strings.Contains(receipt.Error, marker) {
			t.Fatalf("MCP failure lost %q: %s", marker, receipt.Error)
		}
	}
	if strings.Contains(receipt.Error, "private") || strings.Contains(receipt.Error, "input_dispatched=") {
		t.Fatalf("MCP failure exposed body or invented dispatch: %s", receipt.Error)
	}
	_, compact, err := wrapDevProfileAction("navigate", nil, receipt, nil)
	if err != nil || compact.Outcome.OperationStatus != "failed" || compact.Outcome.Retryable || compact.Outcome.Reason != receipt.Error || compact.Result["error"] != receipt.Error {
		t.Fatalf("compact MCP failure lost no-replay guidance: %+v err=%v", compact, err)
	}
}
