package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestDeviceStateListFailsWhenTheDeviceReportsFailure(t *testing.T) {
	const failedBody = `{"success":false,"error":"app container not found"}`
	for _, jsonOutput := range []bool{false, true} {
		t.Run(map[bool]string{false: "pretty", true: "json"}[jsonOutput], func(t *testing.T) {
			dir := t.TempDir()
			withWorkingDirectory(t, dir)
			writePersistedDeviceSession(t, dir, "wf-state-1")
			t.Setenv("REVYL_API_KEY", "test-api-key")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/entity/users/get_user_uuid":
					_, _ = w.Write([]byte(`{"org_id":"org-1","email":"fixture@example.test"}`))
				case "/api/v1/execution/device-sessions/active":
					_, _ = w.Write([]byte(`{"org_id":"org-1","sessions":[{"id":"sess-existing","workflow_run_id":"wf-state-1","platform":"ios","user_email":"fixture@example.test"}]}`))
				case "/api/v1/execution/device-proxy/wf-state-1/device_state/list":
					_, _ = w.Write([]byte(failedBody))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			cmd.Flags().Bool("json", jsonOutput, "")
			cmd.Flags().Bool("dev", false, "")
			registerSessionTargetFlags(cmd)
			var stdout strings.Builder
			cmd.SetOut(&stdout)

			err := deviceStateListCmd.RunE(cmd, nil)

			if err == nil || err.Error() != "list failed: app container not found" {
				t.Fatalf("device state list error = %v, want the device's failure", err)
			}
			wantStdout := map[bool]string{false: "", true: failedBody}[jsonOutput]
			if stdout.String() != wantStdout {
				t.Fatalf("stdout = %q, want %q", stdout.String(), wantStdout)
			}
		})
	}
}
