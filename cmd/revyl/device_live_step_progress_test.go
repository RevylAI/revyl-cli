package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/ui"
)

func TestDeviceInstructionCommand_JSONStdoutIsOneDocumentWithNoProgressLineForAFastStep(t *testing.T) {
	const stepID = "step-fast-1"
	proxyPrefix := "/api/v1/execution/device-proxy/" + flowWorkflowRunID
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/entity/users/get_user_uuid":
			_, _ = w.Write([]byte(`{"user_id":"user-1","org_id":"org-1","email":"test@example.com","concurrency_limit":1}`))
		case "/api/v1/execution/device-sessions/" + flowSessionID:
			_, _ = fmt.Fprintf(w, `{"id":%q,"org_id":"org-1","platform":"ios","status":"running","workflow_run_id":%q,"started_at":"2026-02-19T00:00:00Z"}`, flowSessionID, flowWorkflowRunID)
		case "/api/v1/execution/streaming/worker-connection/" + flowWorkflowRunID:
			_, _ = w.Write([]byte(`{"status":"ready","workflow_run_id":"` + flowWorkflowRunID + `","worker_ws_url":"ws://` + r.Host + `/ws/stream?token=test"}`))
		case proxyPrefix + "/health":
			_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
		case proxyPrefix + "/execute_step":
			_, _ = w.Write([]byte(`{"step_id":"` + stepID + `","status":"accepted"}`))
		case proxyPrefix + "/step_status/" + stepID:
			_, _ = fmt.Fprintf(w, `{"step_id":%q,"status":"completed","result":{"success":true,"step_type":"instruction","step_id":%q,"step_output":{"status":"success"}}}`, stepID, stepID)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	withWorkingDirectory(t, t.TempDir())
	t.Setenv("REVYL_API_KEY", "test-api-key")
	t.Setenv(sessionIDEnvVar, flowSessionID)
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	wasQuiet := ui.IsQuietMode()
	ui.SetQuietMode(true)
	t.Cleanup(func() { ui.SetQuietMode(wasQuiet) })
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.Flags().Bool("json", true, "")
	cmd.Flags().Bool("quiet", false, "")
	cmd.Flags().Bool("dev", false, "")
	registerSessionTargetFlags(cmd)

	var runErr error
	stdout, stderr := captureStdoutAndStderrSeparate(t, func() {
		runErr = deviceInstructionCmd.RunE(cmd, []string{"open", "the", "checkout", "screen"})
	})

	if runErr != nil {
		t.Fatalf("device instruction error = %v, want exit 0", runErr)
	}
	decoder := json.NewDecoder(strings.NewReader(stdout))
	var result struct {
		Success    bool `json:"success"`
		StepOutput struct {
			Status string `json:"status"`
		} `json:"step_output"`
	}
	if err := decoder.Decode(&result); err != nil {
		t.Fatalf("stdout is not a JSON document: %v\n%s", err, stdout)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		t.Fatalf("stdout holds more than one JSON document:\n%s", stdout)
	}
	if !result.Success || result.StepOutput.Status != "success" {
		t.Fatalf("stdout = %s, want success=true step_output.status=success", stdout)
	}
	if strings.Contains(stderr, "running for") {
		t.Fatalf("stderr = %q, want no progress line for a step under 30 s", stderr)
	}
}
