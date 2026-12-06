package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
)

func TestDeviceLogsCmdWiring(t *testing.T) {
	t.Parallel()

	if got := deviceLogsCmd.Use; got != "logs" {
		t.Fatalf("deviceLogsCmd.Use = %q, want %q", got, "logs")
	}
	if deviceLogsCmd.Short == "" {
		t.Fatal("deviceLogsCmd.Short is empty")
	}
	if deviceLogsCmd.RunE == nil {
		t.Fatal("deviceLogsCmd.RunE is nil")
	}

	for _, name := range []string{"follow", "no-follow", "interval", "json", "s"} {
		if deviceLogsCmd.Flags().Lookup(name) == nil {
			t.Errorf("deviceLogsCmd missing --%s flag", name)
		}
	}

	if got := deviceLogsCmd.Flags().ShorthandLookup("f"); got == nil {
		t.Error("deviceLogsCmd missing -f shorthand for --follow")
	}
}

func newDeviceCapturePollTestCommand(ctx context.Context) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	cmd.Flags().BoolP("follow", "f", true, "")
	cmd.Flags().Bool("no-follow", false, "")
	cmd.Flags().Duration("since", 0, "")
	cmd.Flags().String("interval", "2s", "")
	cmd.Flags().Bool("json", false, "")
	registerSessionTargetFlags(cmd)
	cmd.Flags().Bool("dev", false, "")
	return cmd
}

func TestDeviceCapturePollNoFollowJSONPrintsOneSnapshot(t *testing.T) {
	const workflowRunID = "wf-capture-1"
	const emptyPage = `{"success":true,"platform":"ios","next_cursor":"7","capture_running":false,"items":[]}`
	tests := []struct {
		name       string
		command    *cobra.Command
		workerPath string
		pages      []string
		wantItems  int
		since      string
		wantError  string
	}{
		{name: "logs with nothing captured", command: deviceLogsCmd, workerPath: "/device_logs", pages: []string{emptyPage}},
		{
			name:       "logs with captured lines",
			command:    deviceLogsCmd,
			workerPath: "/device_logs",
			pages:      []string{`{"success":true,"platform":"ios","next_cursor":"2","capture_running":true,"items":["first","second"]}`, emptyPage},
			wantItems:  2,
		},
		{
			name:       "log window skips an empty scan page",
			command:    deviceLogsCmd,
			workerPath: "/device_logs",
			pages: []string{
				`{"success":true,"platform":"ios","next_cursor":"7","items":[],"window_has_more":true}`,
				`{"success":true,"platform":"ios","next_cursor":"8","capture_running":true,"items":["recent"],"window_has_more":false}`,
			},
			wantItems: 1,
			since:     "30s",
		},
		{
			name:       "log window declines logs from an older worker",
			command:    deviceLogsCmd,
			workerPath: "/device_logs",
			pages:      []string{`{"success":true,"platform":"ios","next_cursor":"7","items":["unfiltered"]}`},
			since:      "30s",
			wantError:  "does not support --since",
		},
		{name: "perf with nothing captured", command: devicePerfCmd, workerPath: "/performance_metrics", pages: []string{emptyPage}},
		{name: "requests with nothing captured", command: deviceRequestsCmd, workerPath: "/network_requests", pages: []string{emptyPage}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			withWorkingDirectory(t, tmpDir)
			writePersistedDeviceSession(t, tmpDir, workflowRunID)
			t.Setenv("REVYL_API_KEY", "test-api-key")

			var pagesServed atomic.Int32
			var cutoff atomic.Value
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/api/v1/entity/users/get_user_uuid":
					_, _ = w.Write([]byte(`{"org_id":"org-1","email":"fixture@example.test"}`))
				case r.URL.Path == "/api/v1/execution/device-sessions/active":
					_, _ = w.Write([]byte(`{"org_id":"org-1","sessions":[{"id":"sess-1","workflow_run_id":"` + workflowRunID + `","platform":"ios","user_email":"fixture@example.test"}]}`))
				case r.URL.Path == "/api/v1/execution/device-proxy/"+workflowRunID+tt.workerPath:
					page := int(pagesServed.Add(1)) - 1
					query := r.URL.Query()
					if tt.since != "" {
						since := query.Get("since_unix_ms")
						if since == "" {
							t.Error("missing time filter in worker request")
						}
						if page == 0 {
							cutoff.Store(since)
						} else if cutoff.Load() != since || query.Get("cursor") != "7" {
							t.Errorf("second page did not preserve the cutoff and advance the cursor: %v", query)
						}
					} else if query.Has("since_unix_ms") {
						t.Error("unfiltered request unexpectedly has a time filter")
					}
					if page >= len(tt.pages) {
						t.Errorf("served %d pages, want at most %d", page+1, len(tt.pages))
						page = len(tt.pages) - 1
					}
					_, _ = w.Write([]byte(tt.pages[page]))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)

			cmd := newDeviceCapturePollTestCommand(context.Background())
			for name, value := range map[string]string{"no-follow": "true", "json": "true"} {
				if err := cmd.Flags().Set(name, value); err != nil {
					t.Fatalf("set %s flag: %v", name, err)
				}
			}
			if tt.since != "" {
				if err := cmd.Flags().Set("since", tt.since); err != nil {
					t.Fatal(err)
				}
			}

			var runErr error
			output := captureStdout(t, func() { runErr = tt.command.RunE(cmd, nil) })

			if tt.wantError != "" {
				if runErr == nil || !strings.Contains(runErr.Error(), tt.wantError) || strings.TrimSpace(output) != "" {
					t.Fatalf("RunE error = %v, stdout = %q; want %q and no output", runErr, output, tt.wantError)
				}
				return
			}
			if runErr != nil {
				t.Fatalf("RunE error = %v", runErr)
			}
			lines := strings.Split(strings.TrimSpace(output), "\n")
			if len(lines) != 1 {
				t.Fatalf("stdout = %q, want exactly one JSON object", output)
			}
			var snapshot struct {
				CaptureRunning *bool             `json:"capture_running"`
				Items          []json.RawMessage `json:"items"`
			}
			if err := json.Unmarshal([]byte(lines[0]), &snapshot); err != nil {
				t.Fatalf("stdout %q is not JSON: %v", lines[0], err)
			}
			if snapshot.CaptureRunning == nil {
				t.Fatalf("stdout %q has no capture_running", lines[0])
			}
			if len(snapshot.Items) != tt.wantItems {
				t.Fatalf("items = %d, want %d", len(snapshot.Items), tt.wantItems)
			}
			if strings.Contains(output, "window_has_more") {
				t.Fatalf("stdout contains worker pagination metadata: %q", output)
			}
		})
	}
}
