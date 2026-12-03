package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/spf13/cobra"
)

const fixtureSessionTraceID = "1234567890abcdef1234567890abcdef"

type runtimeDiagnosticTransport func(*http.Request) (*http.Response, error)

func (transport runtimeDiagnosticTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func runtimeDiagnosticManager(t *testing.T, transport runtimeDiagnosticTransport) (*devicesession.DeviceSessionManager, *devicesession.DeviceSession) {
	t.Helper()
	client := api.NewClientWithBaseURL("fixture-key", "https://fixture.test")
	client.SetHTTPClient(&http.Client{Timeout: api.DefaultTimeout, Transport: transport})
	manager := devicesession.NewDeviceSessionManager(client, "")
	session := &devicesession.DeviceSession{Index: devicesession.UnattachedSessionIndex, SessionID: "fixture-session", WorkflowRunID: "fixture-workflow", Platform: "web", TraceID: fixtureSessionTraceID}
	return manager, session
}

func TestRuntimeLiveStepUnavailableIsTypedAndActionable(t *testing.T) {
	calls := 0
	manager, session := runtimeDiagnosticManager(t, func(request *http.Request) (*http.Response, error) {
		calls++
		body := `{"error":"step_output_not_available"}`
		return &http.Response{
			StatusCode: http.StatusNotImplemented,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	_, err := manager.ExecuteLiveStepOnSession(
		context.Background(),
		session,
		devicesession.LiveStepRequest{StepType: "validation", StepDescription: "private step description"},
	)
	var workerErr *devicesession.WorkerHTTPError
	if !errors.As(err, &workerErr) || workerErr.StatusCode != http.StatusNotImplemented || workerErr.Code != "step_output_not_available" || calls != 1 {
		t.Fatalf("live-step error = %v, want one typed 501 response", err)
	}
	if got := analytics.FailureClassForError(err); got != analytics.FailureClassUsage {
		t.Fatalf("failure class = %q, want %q", got, analytics.FailureClassUsage)
	}
	message := err.Error()
	for _, want := range []string{"not available on this Web session", "screenshot", "failure_class=usage", "session_trace_id=" + fixtureSessionTraceID} {
		if !strings.Contains(message, want) {
			t.Fatalf("error = %q, want %q", message, want)
		}
	}
	for _, forbidden := range []string{"/worker_request", "failure_class=server", "private step description", "execution_uncertain", "validation"} {
		if strings.Contains(message, forbidden) {
			t.Fatalf("error = %q, must not contain %q", message, forbidden)
		}
	}
	nextSteps := errorNextSteps(err)
	if len(nextSteps) != 1 || nextSteps[0].Tool != "screenshot" {
		t.Fatalf("next steps = %#v, want screenshot", nextSteps)
	}
}

func TestRuntimeProxyDiagnosticsTimeoutDispatchFactsAndNoReplayReceipts(t *testing.T) {
	for _, tc := range []struct {
		name               string
		path               string
		failure            api.RuntimeWorkerFailure
		wantUncertain      bool
		wantDelivered      bool
		wantDispatchMarker string
	}{
		{name: "grounding zero dispatch", failure: api.RuntimeWorkerFailure{Error: "request_timeout", FailureStage: "grounding", InputDispatched: boolPtr(false)}, wantDispatchMarker: "input_dispatched=false"},
		{name: "publication after delivered input", failure: api.RuntimeWorkerFailure{Error: "request_timeout", FailureStage: "publication", InputDispatched: boolPtr(true), ActionApplied: boolPtr(true), Recorded: boolPtr(false)}, wantDelivered: true, wantDispatchMarker: "input_dispatched=true"},
		{name: "settle after delivered input", failure: api.RuntimeWorkerFailure{Error: "request_timeout", FailureStage: "settle", InputDispatched: boolPtr(true), ActionApplied: boolPtr(true)}, wantDelivered: true, wantDispatchMarker: "input_dispatched=true"},
		{name: "mid-input uncertain", path: "/input", failure: api.RuntimeWorkerFailure{Error: "request_timeout", FailureStage: "input", InputDispatched: boolPtr(true), ExecutionUncertain: true}, wantUncertain: true, wantDispatchMarker: "input_dispatched=true"},
		{name: "dispatched without applied fact", failure: api.RuntimeWorkerFailure{Error: "request_timeout", FailureStage: "input", InputDispatched: boolPtr(true)}, wantUncertain: true, wantDispatchMarker: "input_dispatched=true"},
		{name: "explicit uncertainty stays", failure: api.RuntimeWorkerFailure{Error: "request_timeout", FailureStage: "input", InputDispatched: boolPtr(true), ActionApplied: boolPtr(true), ExecutionUncertain: true}, wantUncertain: true, wantDispatchMarker: "input_dispatched=true"},
		{name: "contradictory zero dispatch", failure: api.RuntimeWorkerFailure{Error: "request_timeout", FailureStage: "input", InputDispatched: boolPtr(false), ActionApplied: boolPtr(true)}, wantUncertain: true, wantDispatchMarker: "input_dispatched=false"},
		{name: "old server missing dispatch", failure: api.RuntimeWorkerFailure{Error: "request_timeout", FailureStage: "publication"}, wantUncertain: true},
		{name: "non-timeout ignores dispatch", failure: api.RuntimeWorkerFailure{Error: "connection_closed", FailureStage: "publication", InputDispatched: boolPtr(true), ActionApplied: boolPtr(true)}, wantUncertain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			path := tc.path
			if path == "" {
				path = "/tap_target"
			}
			manager, session := runtimeDiagnosticManager(t, func(request *http.Request) (*http.Response, error) {
				calls++
				if !strings.HasSuffix(request.URL.Path, path) {
					t.Fatal("timeout triggered a fallback input")
				}
				body, err := json.Marshal(tc.failure)
				if err != nil {
					t.Fatal(err)
				}
				return &http.Response{StatusCode: http.StatusGatewayTimeout, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			})
			_, err := manager.WorkerRequestOnSession(context.Background(), session, path, map[string]any{"target": "fixture target"})
			var workerErr *devicesession.WorkerHTTPError
			var safeDiagnostic *analytics.SafeDiagnosticError
			if !errors.As(err, &workerErr) || !errors.As(err, &safeDiagnostic) || workerErr.ExecutionUncertain != tc.wantUncertain || calls != 1 {
				t.Fatalf("dispatch uncertainty lost or timeout replayed: calls=%d err=%v", calls, err)
			}
			message := err.Error()
			var statusCause *api.APIError
			if !errors.As(err, &statusCause) || statusCause.StatusCode != http.StatusGatewayTimeout || !strings.Contains(message, "session_trace_id="+fixtureSessionTraceID) {
				t.Fatalf("JSON-only timeout lost its status cause or trace: %q", message)
			}
			if tc.failure.Error == "request_timeout" && (!strings.Contains(message, "failure_stage="+tc.failure.FailureStage) || !strings.Contains(message, "failure_class=timeout")) {
				t.Fatalf("JSON-only timeout lost attribution: %q", message)
			}
			if strings.Contains(message, "input was delivered") != tc.wantDelivered || strings.Contains(message, "execution_uncertain:") != tc.wantUncertain {
				t.Fatalf("timeout overstated input outcome: %q", message)
			}
			if tc.wantDispatchMarker == "" && strings.Contains(message, "input_dispatched=") || tc.wantDispatchMarker != "" && !strings.Contains(message, tc.wantDispatchMarker) {
				t.Fatalf("missing or invented dispatch fact: %q", message)
			}
			if tc.wantDelivered && !strings.Contains(message, "only "+tc.failure.FailureStage+" timed out") {
				t.Fatalf("delivered input was reported as a failed action: %q", message)
			}
			if (tc.wantDelivered || tc.wantUncertain) && !strings.Contains(message, "do not repeat") {
				t.Fatalf("timeout invited a replay: %q", message)
			}
			_, receipt, receiptErr := wrapDevProfileAction("tap", nil, DeviceTapOutput{Success: false, Error: message}, nil)
			if receiptErr != nil || receipt.Outcome.Retryable || receipt.Outcome.Reason != message || receipt.Result["error"] != message {
				t.Fatalf("receipt lost no-replay outcome: %+v err=%v", receipt, receiptErr)
			}
		})
	}
}

func TestRuntimeProxyDiagnosticsMCPReceiptAndFailureAnalytics(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("REVYL_API_KEY", "")
	t.Setenv("REVYL_ANALYTICS", "1")
	calls := 0
	manager, session := runtimeDiagnosticManager(t, func(request *http.Request) (*http.Response, error) {
		calls++
		return nil, fmt.Errorf("private customer text https://fixture.test/?token=private-secret-token: %w", context.DeadlineExceeded)
	})
	manager.SeedSessionsForTest(manager.ActiveIndex(), map[int]*devicesession.DeviceSession{0: session})
	session.Index = 0
	manager.SeedSessionsForTest(0, nil)
	manager.StopIdleTimer(0)
	server := &Server{sessionMgr: manager}
	_, receipt, err := server.handleDeviceTap(context.Background(), nil, DeviceTapInput{SessionID: session.SessionID, Target: "private customer target"})
	if err != nil || receipt.Success || calls != 1 {
		t.Fatalf("failed target resolution was replayed or lost: calls=%d receipt=%+v err=%v", calls, receipt, err)
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "failure_class=timeout") || !strings.Contains(string(encoded), "session_trace_id="+fixtureSessionTraceID) || strings.Contains(string(encoded), "private") {
		t.Fatalf("unsafe or uncorrelated MCP receipt: %s", encoded)
	}
	_, compactReceipt, err := wrapDevProfileAction("tap", nil, receipt, nil)
	if err != nil || compactReceipt.Outcome.OperationStatus != "failed" || compactReceipt.Result["error"] != receipt.Error {
		t.Fatalf("compact receipt lost the safe failure: %+v err=%v", compactReceipt, err)
	}
	_, failure := manager.ResolveTargetOnSession(context.Background(), session, "private customer target")
	var payload analytics.TelemetryPayload
	recorder := analytics.NewWithFlusher(analytics.Config{}, func(value analytics.TelemetryPayload) { payload.Events = append(payload.Events, value.Events...) })
	run := recorder.StartCommand(&cobra.Command{Use: "tap"}, nil)
	run.ObserveOutput("error", "private customer output")
	run.Complete(failure)
	recorder.Flush()
	for _, event := range payload.Events {
		if event.Event != analytics.CliCommandFailedEvent {
			continue
		}
		if event.Properties["failure_class"] != "timeout" || event.Properties["error_message"] != failure.Error() {
			t.Fatalf("failure analytics lost bounded diagnosis: %#v", event.Properties)
		}
		if _, exists := event.Properties["output_tail"]; exists {
			t.Fatal("failure analytics retained customer output")
		}
		return
	}
	t.Fatal("missing terminal failure analytics event")
}
