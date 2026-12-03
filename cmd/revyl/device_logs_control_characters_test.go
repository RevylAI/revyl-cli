package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDeviceLogsShowsPageControlCharactersAsTextOnlyInHumanOutput(t *testing.T) {
	const pageText = "before\x1b[2Jafter\u009b31m\x07\tcolumn\x7f"
	for _, tc := range []struct {
		name       string
		jsonOutput bool
		want       string
		refused    []string
	}{
		{"human", false, `I/console: before\x1b[2Jafter\u009b31m\a` + "\t" + `column\x7f`, []string{"\x1b", "\u009b", "\x07", "\x7f"}},
		{"json", true, `"text":"before\u001b[2Jafter` + "\u009b" + `31m\u0007\tcolumn` + "\x7f" + `"`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withWorkingDirectory(t, t.TempDir())
			t.Setenv("REVYL_API_KEY", "fixture-key")
			t.Setenv(sessionIDEnvVar, "")
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/execution/device-sessions/" + flowSessionID:
					fmt.Fprintf(w, `{"id":%q,"org_id":"fixture-org","platform":"web","viewer_kind":"whep","status":"running","workflow_run_id":%q}`, flowSessionID, flowWorkflowRunID)
				case "/api/v1/execution/device-proxy/" + flowWorkflowRunID + "/page_logs":
					if r.URL.Query().Get("cursor") != "0" {
						fmt.Fprint(w, `{"entries":[],"next_cursor":1,"dropped_lines":0,"truncated_lines":0}`)
						return
					}
					text, _ := json.Marshal(pageText)
					fmt.Fprintf(w, `{"entries":[{"sequence":1,"logged_at":"12:00:00","level":"I","source":"console","text":%s}],"next_cursor":1,"dropped_lines":0,"truncated_lines":0}`, text)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(backend.Close)
			t.Setenv("REVYL_BACKEND_URL", backend.URL)
			args := []string{"-s", flowSessionID, "--no-follow"}
			if tc.jsonOutput {
				args = append(args, "--json")
			}
			cmd := newStopTestCommand(t)
			cmd.Flags().Bool("follow", false, "")
			cmd.Flags().Bool("no-follow", false, "")
			cmd.Flags().String("interval", "2s", "")
			if err := cmd.ParseFlags(args); err != nil {
				t.Fatal(err)
			}

			var err error
			stdout, _ := captureStdoutAndStderrSeparate(t, func() { err = deviceLogsCmd.RunE(cmd, nil) })

			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stdout, tc.want) {
				t.Fatalf("stdout = %q, want it to contain %q", stdout, tc.want)
			}
			for _, raw := range tc.refused {
				if strings.Contains(stdout, raw) {
					t.Fatalf("stdout = %q still carries the raw control character %q", stdout, raw)
				}
			}
		})
	}
}
