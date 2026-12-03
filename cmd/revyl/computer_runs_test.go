package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/testutil"
)

func TestComputerCommandLifecycleFactsAndPrivacy(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	id, requestID := uuid.New(), uuid.New()
	const outputCanary = "private-output-canary"
	for _, outcome := range []string{"succeeded", "failed", "http_failure", "pending"} {
		t.Run(outcome, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if outcome == "pending" {
					w.WriteHeader(202)
					fmt.Fprint(w, "null")
					return
				}
				if outcome == "http_failure" {
					w.WriteHeader(503)
					fmt.Fprint(w, `{"detail":"private-error-canary"}`)
					return
				}
				execution := fmt.Sprintf(`{"outcome":%q,"result":{"kind":"exec","exit_code":0,"stdout":%q,"stderr":""}}`, outcome, api.EncodeComputerBytes([]byte(outputCanary)))
				if outcome == "failed" {
					execution = fmt.Sprintf(`{"outcome":"failed","error_code":"exec_nonzero","result":{"kind":"exec","exit_code":7,"stdout":%q,"stderr":""}}`, api.EncodeComputerBytes([]byte(outputCanary)))
				}
				fmt.Fprintf(w, `{"computer_session_id":%q,"operation_id":%q,"evidence":"recorded","execution":%s}`, id, api.ComputerOperationID(id, requestID), execution)
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			t.Setenv("REVYL_API_KEY", "fixture-key")
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			args := []string{"computer", "exec", id.String(), "--request-id", requestID.String(), "--json", "--", "private-argv-canary"}
			if outcome == "pending" {
				args = []string{"computer", "operation", "get", id.String(), api.ComputerOperationID(id, requestID).String(), "--json"}
			}
			leaf, _, err := root.Find(args)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("REVYL_API_KEY", "")
			var payloads []analytics.TelemetryPayload
			recorder := analytics.NewWithFlusher(analytics.Config{}, func(payload analytics.TelemetryPayload) { payloads = append(payloads, payload) })
			run := recorder.StartCommand(leaf, []string{"private-argv-canary"})
			root.SetContext(analytics.ContextWithCommandRun(context.Background(), run))
			t.Setenv("REVYL_API_KEY", "fixture-key")
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			root.SetArgs(args)
			err = root.Execute()
			run.Complete(err)
			run.Flush()
			if outcome == "succeeded" && err != nil {
				t.Fatal(err)
			}
			if outcome != "succeeded" && err == nil {
				t.Fatal("non-success command returned success")
			}
			encoded, _ := json.Marshal(payloads)
			for _, canary := range []string{outputCanary, "private-argv-canary", "private-error-canary", "fixture-key", api.EncodeComputerBytes([]byte(outputCanary))} {
				if bytes.Contains(encoded, []byte(canary)) {
					t.Fatal("command content leaked into analytics")
				}
			}
			if len(payloads) != 1 || len(payloads[0].Events) != 2 {
				t.Fatal("expected one start and one terminal event")
			}
			props := payloads[0].Events[1].Properties
			if props["domain"] != "computer" || props["entity_id"] != id.String() {
				t.Fatal("missing terminal correlation")
			}
			if outcome == "succeeded" || outcome == "failed" {
				if props["computer_outcome"] != outcome || props["computer_evidence_write_status"] != "recorded" {
					t.Fatal("missing observed outcome facts")
				}
			} else if _, exists := props["computer_outcome"]; exists {
				t.Fatal("invented outcome without response")
			}
			if !json.Valid(stdout.Bytes()) {
				t.Fatal("stdout is not pure JSON")
			}
			if strings.Contains(stderr.String(), outputCanary) {
				t.Fatal("JSON mode wrote response bytes to stderr")
			}
		})
	}
}

func TestComputerCommandsReportTheGuestOutcomeInPlainWords(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	id, requestID := uuid.New(), uuid.New()
	for _, test := range []struct {
		name, execution, evidence, message string
		code                               int
		args                               []string
	}{
		{"file_missing", `{"outcome":"failed","error_code":"not_found"}`, "recorded", "Command failed: not_found: nothing exists at that path in the computer's workspace", 1, []string{"files", "stat", id.String(), "notes.txt", "--request-id", requestID.String()}},
		{"nonzero", `{"outcome":"failed","error_code":"exec_nonzero","result":{"kind":"exec","exit_code":7,"stdout":"","stderr":""}}`, "recorded", "Command exited with code 7", 7, nil},
		{"signalled", `{"outcome":"failed","error_code":"exec_nonzero","result":{"kind":"exec","exit_code":-9,"stdout":"","stderr":""}}`, "recorded", "Command exited with code -9", 1, nil},
		{"nonzero_unrecorded", `{"outcome":"failed","error_code":"exec_nonzero","result":{"kind":"exec","exit_code":3,"stdout":"","stderr":""}}`, "pending", "Command exited with code 3", 3, nil},
		{"exec_missing", `{"outcome":"failed","error_code":"not_found"}`, "recorded", "Command failed: not_found: the program, or the --cwd directory, doesn't exist in the computer", 1, nil},
		{"timed_out", `{"outcome":"timed_out","termination":"confirmed"}`, "recorded", "Command timed out", 124, nil},
		{"queued", `{"outcome":"timed_out","termination":"confirmed","queued":true}`, "recorded", "Command never started: the computer stayed busy with its running commands for the whole --timeout, so nothing ran; retry with a longer --timeout or once they end", 124, nil},
		{"unknown", `{"outcome":"unknown","error_code":"lost_ack"}`, "recorded", "computer command did not confirm a successful recorded outcome; inspect the original run or operation", 125, nil},
		{"unrecorded", `{"outcome":"succeeded","result":{"kind":"exec","exit_code":0,"stdout":"","stderr":""}}`, "pending", "computer command did not confirm a successful recorded outcome; inspect the original run or operation", 74, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"computer_session_id":%q,"operation_id":%q,"evidence":%q,"execution":%s}`, id, api.ComputerOperationID(id, requestID), test.evidence, test.execution)
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			t.Setenv("REVYL_API_KEY", "fixture-key")
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			var stdout bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&bytes.Buffer{})
			args := test.args
			if args == nil {
				args = []string{"exec", id.String(), "--request-id", requestID.String(), "--", "false"}
			}
			root.SetArgs(append([]string{"computer"}, args...))

			var exitErr *commandExitError
			if err := root.Execute(); !errors.As(err, &exitErr) {
				t.Fatalf("expected a computer exit, got %v", err)
			}
			if exitErr.Error() != test.message || exitErr.code != test.code {
				t.Fatalf("got %q exit %d, want %q exit %d", exitErr.Error(), exitErr.code, test.message, test.code)
			}
			if test.args == nil && stdout.Len() != 0 {
				t.Fatalf("human exec output wrote the operation response to stdout: %q", stdout.String())
			}
		})
	}
}

func TestComputerExecHumanOutputNoticesExactLimit(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	id, requestID := uuid.New(), uuid.New()
	notice := "revyl: output reached the 1 MiB limit; the rest was dropped (pipe through head or redirect to a file)\n"
	for _, test := range []struct {
		name       string
		kind       string
		stdoutLen  int
		stderrLen  int
		exitCode   int
		json       bool
		wantNotice bool
		counts     string
		notice     string
	}{
		{"exact", "exec", api.ComputerMaxOutputBytes - 1, 1, 0, false, true, "", ""},
		{"stdout_only", "exec", api.ComputerMaxOutputBytes, 0, 0, false, true, "", ""},
		{"stderr_only", "exec", 0, api.ComputerMaxOutputBytes, 0, false, true, "", ""},
		{"under", "exec", api.ComputerMaxOutputBytes - 1, 0, 0, false, false, "", ""},
		{"nonzero", "exec", api.ComputerMaxOutputBytes - 1, 1, 7, false, true, "", ""},
		{"json", "exec", api.ComputerMaxOutputBytes - 1, 1, 0, true, false, "", ""},
		{"json_nonzero", "exec", api.ComputerMaxOutputBytes - 1, 1, 7, true, false, "", ""},
		{"counted_truncated", "exec", api.ComputerMaxOutputBytes - 1, 1, 0, false, true, `,"output_truncated":true,"stdout_byte_count":5000000,"stderr_byte_count":1`, "revyl: output reached the 1 MiB limit; the rest of the 5000000 stdout and 1 stderr bytes the command wrote was dropped (pipe through head or redirect to a file)\n"},
		{"counted_whole", "exec", api.ComputerMaxOutputBytes, 0, 0, false, false, `,"stdout_byte_count":1048576,"stderr_byte_count":0`, ""},
		{"counted_json", "exec", 1, 0, 0, true, false, `,"output_truncated":true,"stdout_byte_count":5000000,"stderr_byte_count":0`, ""},
		{"dropped_in_transit", "exec", 10, 0, 0, false, true, `,"output_truncated":true`, "revyl: some output was dropped on its way back (write it to a file in the computer and read that)\n"},
		{"file_read", "file_read", api.ComputerMaxOutputBytes, 0, 0, false, true, "", ""},
		{"file_read_under", "file_read", api.ComputerMaxOutputBytes - 1, 0, 0, false, false, "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			stdoutData := bytes.Repeat([]byte{'o'}, test.stdoutLen)
			stderrData := bytes.Repeat([]byte{'e'}, test.stderrLen)
			outcome := "succeeded"
			result := fmt.Sprintf(`{"kind":"exec","exit_code":%d,"stdout":%q,"stderr":%q%s}`, test.exitCode, api.EncodeComputerBytes(stdoutData), api.EncodeComputerBytes(stderrData), test.counts)
			if test.kind == "file_read" {
				result = fmt.Sprintf(`{"kind":"file_read","data":%q}`, api.EncodeComputerBytes(stdoutData))
			}
			execution := fmt.Sprintf(`{"outcome":"succeeded","result":%s}`, result)
			if test.exitCode != 0 {
				outcome = "failed"
				execution = fmt.Sprintf(`{"outcome":"failed","error_code":"exec_nonzero","result":%s}`, result)
			}
			body := fmt.Sprintf(`{"computer_session_id":%q,"evidence":"recorded","execution":%s,"operation_id":%q}`, id, execution, api.ComputerOperationID(id, requestID))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			t.Setenv("REVYL_API_KEY", "fixture-key")
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			var stdout, stderr, combined bytes.Buffer
			root.SetOut(io.MultiWriter(&stdout, &combined))
			root.SetErr(io.MultiWriter(&stderr, &combined))
			args := []string{"computer", "exec", id.String(), "--request-id", requestID.String()}
			if test.kind == "file_read" {
				args = []string{"computer", "files", "read", id.String(), "file", "--request-id", requestID.String()}
			}
			if test.json {
				args = append(args, "--json")
			}
			if test.kind == "exec" {
				args = append(args, "--", "printf")
			}
			root.SetArgs(args)
			err := root.Execute()
			var exitErr *commandExitError
			if test.exitCode != 0 && (!errors.As(err, &exitErr) || exitErr.code != test.exitCode) {
				t.Fatalf("guest exit code changed: %v", err)
			} else if test.exitCode == 0 && err != nil {
				t.Fatal(err)
			}
			prefix := fmt.Sprintf("computer_session_id=%s request_id=%s operation_id=%s\n", id, requestID, api.ComputerOperationID(id, requestID))
			if test.json {
				var response api.ComputerCommandResponse
				if err := json.Unmarshal([]byte(body), &response); err != nil {
					t.Fatal(err)
				}
				wantJSON, err := json.Marshal(response)
				if err != nil {
					t.Fatal(err)
				}
				if stdout.String() != string(wantJSON)+"\n" || stderr.String() != prefix {
					t.Fatal("JSON output or its stderr changed")
				}
				if test.counts != "" && !strings.Contains(stdout.String(), test.counts[1:]) {
					t.Fatalf("JSON output dropped the truncation fields: %s", stdout.String())
				}
				return
			}
			wantStderr := prefix + string(stderrData)
			if test.wantNotice && test.kind == "file_read" {
				wantStderr += fmt.Sprintf("revyl: the read stopped at the %d-byte --max-bytes limit, so the file may be longer; revyl computer download copies a whole file\n", api.ComputerMaxOutputBytes)
			} else if test.wantNotice && test.notice != "" {
				wantStderr += test.notice
			} else if test.wantNotice {
				wantStderr += notice
			}
			wantStderr += fmt.Sprintf("\noperation_id=%s outcome=%s evidence=recorded\n", api.ComputerOperationID(id, requestID), outcome)
			if !bytes.Equal(stdout.Bytes(), stdoutData) || stderr.String() != wantStderr {
				t.Fatal("human output changed or notice was not exactly once before the operation summary")
			}
			if combined.String() != prefix+string(stdoutData)+strings.TrimPrefix(wantStderr, prefix) {
				t.Fatal("notice was not written after both output streams")
			}
		})
	}
}

func TestComputerFileReadThatFillsItsLimitReportsTheFileSize(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	id, requestID := uuid.New(), uuid.New()
	data := []byte("12345678")
	for _, jsonOutput := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%t", jsonOutput), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var sent struct {
					RequestID uuid.UUID `json:"request_id"`
					Command   struct {
						Kind string `json:"kind"`
					} `json:"command"`
				}
				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
					t.Error(err)
				}
				result := fmt.Sprintf(`{"kind":"file_read","data":%q}`, api.EncodeComputerBytes(data))
				if sent.Command.Kind == "file_stat" {
					result = `{"kind":"file_stat","file_kind":"file","size_bytes":20}`
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"computer_session_id":%q,"operation_id":%q,"evidence":"recorded","execution":{"outcome":"succeeded","result":%s}}`, id, api.ComputerOperationID(id, sent.RequestID), result)
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			t.Setenv("REVYL_API_KEY", "fixture-key")
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			args := []string{"computer", "files", "read", id.String(), "file", "--max-bytes", "8", "--request-id", requestID.String()}
			if jsonOutput {
				args = append(args, "--json")
			}
			root.SetArgs(args)

			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}

			if !jsonOutput {
				if stdout.String() != string(data) || !strings.Contains(stderr.String(), "revyl: read only the first 8 of the file's 20 bytes; revyl computer download copies a whole file\n") {
					t.Fatalf("human read didn't report the file's size: %q", stderr.String())
				}
				return
			}
			var read struct {
				OperationID uuid.UUID `json:"operation_id"`
				Truncated   bool      `json:"truncated"`
				SizeBytes   int       `json:"size_bytes"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &read); err != nil {
				t.Fatal(err)
			}
			if read.OperationID != api.ComputerOperationID(id, requestID) || !read.Truncated || read.SizeBytes != 20 {
				t.Fatalf("JSON read didn't report the file's size: %s", stdout.String())
			}
		})
	}
}

func TestComputerReadHelpUsesSchemaOutputLimit(t *testing.T) {
	root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newComputerCommand())
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&output)
	root.SetArgs([]string{"computer", "files", "read", "--help"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Maximum bytes returned (1-1048576)") {
		t.Fatalf("read help omitted schema output limit: %s", output.String())
	}
}

func TestComputerFileWriteLocalInputUsesSchemaLimit(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	id, requestID := uuid.New(), uuid.New()
	input := t.TempDir() + "/input"
	if err := os.WriteFile(input, bytes.Repeat([]byte{'x'}, api.ComputerMaxWriteBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newComputerCommand())
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"computer", "files", "write", id.String(), "file", "--from", input, "--request-id", requestID.String()})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "computer input exceeds the byte limit") {
		t.Fatalf("oversize local write input returned %v", err)
	}
}

func TestComputerCommandSurfaceIsExplicit(t *testing.T) {
	for _, args := range [][]string{{"computer", "list", "11111111-1111-4111-8111-111111111111"}, {"computer", "list", "--state", "active"}, {"computer", "create", "--image", "anything"}, {"computer", "exec", "--cwd", "repo"}} {
		root := &cobra.Command{Use: "revyl", SilenceErrors: true, SilenceUsage: true}
		root.AddCommand(newComputerCommand())
		root.SetArgs(args)
		root.SetOut(&bytes.Buffer{})
		root.SetErr(&bytes.Buffer{})
		if err := root.Execute(); err == nil {
			t.Fatal("unsupported computer surface accepted")
		}
	}
	for _, value := range []string{"0", "C1", "", "11111111111141118111111111111111", "00000000-0000-0000-0000-000000000000"} {
		if _, err := parseComputerUUID(value); err == nil {
			t.Fatal("noncanonical computer target accepted")
		}
	}
}

func TestComputerGetPrintsActiveDetailWithFailedOperations(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	id := "11111111-1111-4111-8111-111111111111"
	body := `{
		"report_id":"22222222-2222-4222-8222-222222222222",
		"computer_session_id":"11111111-1111-4111-8111-111111111111",
		"org_id":"44444444-4444-4444-8444-444444444444","os":"macos",
		"created_at":"2026-10-10T00:00:00Z","expires_at":"2026-10-10T01:00:00Z",
		"as_of":"2026-10-10T00:00:04Z","execution_started_at":"2026-10-10T00:00:00Z",
		"state":"active","release":"pending","steps":[
			{"step_id":"33333333-3333-4333-8333-333333333333","execution_order":1,
			"kind":"exec","started_at":"2026-10-10T00:00:01Z","completed_at":"2026-10-10T00:00:02Z",
			"outcome":"failed","error_code":"exec_nonzero","command_display":"private-command-canary",
			"summary":{"kind":"exec","exit_code":1,"stdout_byte_count":0,"stderr_byte_count":12}},
			{"step_id":"55555555-5555-4555-8555-555555555555","execution_order":2,
			"kind":"exec","started_at":"2026-10-10T00:00:02Z","completed_at":"2026-10-10T00:00:03Z",
			"outcome":"failed","error_code":"not_found","summary":null,"command_display":null}
		]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/computer-runs/"+id {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	t.Setenv("REVYL_API_KEY", "fixture-key")
	for _, jsonOutput := range []bool{false, true} {
		t.Run(fmt.Sprint(jsonOutput), func(t *testing.T) {
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			args := []string{"computer", "get", id}
			if jsonOutput {
				args = append(args, "--json")
			}
			var output bytes.Buffer
			root.SetOut(&output)
			root.SetErr(&bytes.Buffer{})
			root.SetArgs(args)
			leaf, _, err := root.Find(args)
			if err != nil {
				t.Fatal(err)
			}
			var payloads []analytics.TelemetryPayload
			t.Setenv("REVYL_API_KEY", "")
			recorder := analytics.NewWithFlusher(analytics.Config{}, func(payload analytics.TelemetryPayload) { payloads = append(payloads, payload) })
			run := recorder.StartCommand(leaf, nil)
			root.SetContext(analytics.ContextWithCommandRun(context.Background(), run))
			t.Setenv("REVYL_API_KEY", "fixture-key")
			err = root.Execute()
			run.Complete(err)
			run.Flush()
			if err != nil {
				t.Fatalf("computer get rejected valid detail: %v", err)
			}
			if jsonOutput {
				var detail api.ComputerReportDetail
				if err := json.Unmarshal(output.Bytes(), &detail); err != nil {
					t.Fatal(err)
				}
				if detail.Steps == nil || len(*detail.Steps) != 2 || (*detail.Steps)[0].CommandDisplay == nil || *(*detail.Steps)[0].CommandDisplay != "private-command-canary" {
					t.Fatal("computer get lost operation details")
				}
			} else if want := `Computer  11111111-1111-4111-8111-111111111111
OS        macos
State     active
Hardware  unknown
Created   2026-10-10 00:00:00 UTC
Started   2026-10-10 00:00:00 UTC
Expires   2026-10-10 01:00:00 UTC

Steps (2: 2 failed)
#  KIND  RESULT             STARTED   TOOK  COMMAND
1  exec  exit 1             00:00:01  1s    private-command-canary
2  exec  failed: not_found  00:00:02  1s
`; output.String() != want {
				t.Fatalf("computer get printed\n%s\nwant\n%s", output.String(), want)
			}
			if len(payloads) != 1 || len(payloads[0].Events) != 2 {
				t.Fatal("expected one start and one terminal event")
			}
			props := payloads[0].Events[1].Properties
			if props["domain_status"] != "active" || props["computer_release"] != "pending" || props["computer_evidence_write_status"] != "recorded" {
				t.Fatal("missing computer detail lifecycle facts")
			}
			encoded, err := json.Marshal(payloads)
			if err != nil || bytes.Contains(encoded, []byte("private-command-canary")) {
				t.Fatal("command display entered analytics")
			}
		})
	}
}

func TestComputerListShowsTheNewestComputers(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	body := `{"computers":[
		{"computer_session_id":"11111111-1111-4111-8111-111111111111","os":"macos",
		"created_at":"2026-10-10T00:05:00Z","expires_at":"2026-10-10T01:05:00Z","state":"active",
		"release":"pending","released_at":null,"execution_started_at":"2026-10-10T00:05:30Z",
		"execution_ended_at":null,"evidence_write_status":"recorded","evidence_completeness":"complete",
		"host_sku":"m4-pro-24gb"},
		{"computer_session_id":"22222222-2222-4222-8222-222222222222","os":"macos",
		"created_at":"2026-10-10T00:00:00Z","expires_at":"2026-10-10T01:00:00Z","state":"stopped",
		"release":"unknown","released_at":null,"execution_started_at":"2026-10-10T00:00:30Z",
		"execution_ended_at":"2026-10-10T00:04:00Z","evidence_write_status":"recorded","evidence_completeness":"complete"}
	],"total":3,"limit":2,"offset":0}`
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/computer-runs" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		queries = append(queries, r.URL.RawQuery)
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	t.Setenv("REVYL_API_KEY", "fixture-key")
	run := func(args ...string) (string, error) {
		root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
		root.AddCommand(newComputerCommand())
		var output bytes.Buffer
		root.SetOut(&output)
		root.SetErr(&bytes.Buffer{})
		root.SetArgs(append([]string{"computer", "list"}, args...))
		err := root.Execute()
		return output.String(), err
	}

	printed, err := run("--limit", "2")
	if err != nil {
		t.Fatalf("computer list rejected a valid page: %v", err)
	}
	want := `COMPUTER                              OS     HARDWARE     STATE                     CREATED
11111111-1111-4111-8111-111111111111  macos  m4-pro-24gb  active                    2026-10-10 00:05:00 UTC
22222222-2222-4222-8222-222222222222  macos  unknown      stopped, cleanup unknown  2026-10-10 00:00:00 UTC
Newest 2 of 3 computers: 1 active, 1 stopped; use --limit (up to 100) for more.
`
	if printed != want {
		t.Fatalf("computer list printed\n%s\nwant\n%s", printed, want)
	}
	printed, err = run("--limit", "2", "--json")
	var list api.ComputerRunListResponse
	if err != nil || json.Unmarshal([]byte(printed), &list) != nil || len(list.Computers) != 2 || list.Total != 3 {
		t.Fatalf("computer list --json lost the page: %v", err)
	}
	if _, err := run(); err == nil {
		t.Fatal("computer list accepted a page larger than it asked for")
	}
	for _, limit := range []string{"0", "101"} {
		if _, err := run("--limit", limit); err == nil {
			t.Fatalf("computer list accepted --limit %s", limit)
		}
	}
	if strings.Join(queries, ",") != "limit=2,limit=2,limit=25" {
		t.Fatalf("computer list sent %v", queries)
	}
}

func TestComputerHostingAndSessionsShowWhatRunsInside(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	id := "11111111-1111-4111-8111-111111111111"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/computer-runs/" + id + "/hosting":
			fmt.Fprint(w, `{"platforms":["web","ios"],"max_children":2,"max_children_by_platform":{"web":1,"ios":1}}`)
		case "/api/v1/computer-runs/" + id + "/sessions":
			if r.URL.Query().Get("limit") != "2" {
				t.Errorf("sessions query = %q", r.URL.RawQuery)
			}
			fmt.Fprint(w, `{"total":3,"limit":2,"offset":0,"sessions":[{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa01","app_id":null,"app_name":"Demo","platform":"ios","status":"running","created_at":"2026-10-10T00:00:02Z","ended_at":null,"duration_seconds":null,"report_id":null}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	t.Setenv("REVYL_API_KEY", "fixture-key")
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"hosting", id}, []string{"Platforms: web (1 at a time), ios (1 at a time)", "Max app sessions: 2"}},
		{[]string{"hosting", id, "--json"}, []string{`"platforms":["web","ios"]`}},
		{[]string{"sessions", id, "--limit", "2"}, []string{"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa01", "ios", "running", "Demo", "Showing the newest 1 of 3 sessions"}},
		{[]string{"sessions", id, "--limit", "2", "--json"}, []string{`"total":3`}},
	} {
		root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
		root.AddCommand(newComputerCommand())
		var output bytes.Buffer
		root.SetOut(&output)
		root.SetErr(&bytes.Buffer{})
		root.SetArgs(append([]string{"computer"}, tc.args...))
		if err := root.Execute(); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		for _, want := range tc.want {
			if !strings.Contains(output.String(), want) {
				t.Fatalf("%v output %q lacks %q", tc.args, output.String(), want)
			}
		}
	}
}

func TestComputerGetSaysWhyAStartFailed(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	id := "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		reason     string
		jsonOutput bool
		said       string
		inference  bool
	}{
		{"no_host", false, "No Mac was free to start this computer", false},
		{"no_host", true, "", false},
		{"no_host", false, "No Mac with its own vision model was free to start this computer. Enterprise gets dedicated local inference capacity: " + api.EnterpriseContactURL, true},
		{"device_limit", false, "All of your organization's device slots were in use, so this computer didn't start", false},
		{"restore_failed", false, "Its host couldn't load this computer's saved disk. Start it again; contact support if this keeps happening", false},
		{"retried", false, "Revyl started this computer again in a new session, so this one never ran. Your computer isn't affected", false},
		{"host_start_failed", false, "Its host couldn't start this computer. Start it again; contact support if this keeps happening", false},
		{"host_unavailable", false, "Its host stopped answering while this computer ran, so Revyl ended it. Start it again; contact support if this keeps happening", false},
		{"disk_not_saved", false, "Its host couldn't save this computer's disk when it stopped, so the computer is back on its last save without this session's changes", false},
		{"added_later", false, "added_later", false},
	} {
		inference := ""
		if tc.inference {
			inference = `"inference":"unknown",`
		}
		body := `{` + inference + `
		"report_id":"22222222-2222-4222-8222-222222222222",
		"computer_session_id":"11111111-1111-4111-8111-111111111111",
		"org_id":"44444444-4444-4444-8444-444444444444","os":"macos",
		"created_at":"2026-10-10T00:00:00Z","expires_at":"2026-10-10T01:00:00Z",
		"as_of":"2026-10-10T00:02:04Z","state":"failed","failure_reason":"` + tc.reason + `",
		"release":"confirmed","released_at":"2026-10-10T00:02:03Z",
		"evidence_completeness":"complete","steps":[],"added_later":{"kind":"new"}}`
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, body)
		}))
		defer server.Close()
		t.Setenv("REVYL_BACKEND_URL", server.URL)
		t.Setenv("REVYL_API_KEY", "fixture-key")
		jsonOutput := tc.jsonOutput
		t.Run(tc.reason+fmt.Sprint(jsonOutput), func(t *testing.T) {
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			args := []string{"computer", "get", id}
			if jsonOutput {
				args = append(args, "--json")
			}
			var output bytes.Buffer
			root.SetOut(&output)
			root.SetErr(&bytes.Buffer{})
			root.SetArgs(args)
			if err := root.Execute(); err != nil {
				t.Fatalf("computer get rejected a failed start: %v", err)
			}
			if jsonOutput {
				if !strings.Contains(output.String(), `"failure_reason":"`+tc.reason+`"`) {
					t.Fatalf("computer get --json dropped the failure reason: %s", output.String())
				}
				return
			}
			if tc.inference {
				if !strings.Contains(output.String(), "\nReason     "+tc.said+"\n") {
					t.Fatalf("computer get output = %q, want reason %q", output.String(), tc.said)
				}
				return
			}
			if want := `Computer  11111111-1111-4111-8111-111111111111
OS        macos
State     failed
Reason    ` + tc.said + `
Created   2026-10-10 00:00:00 UTC
Expires   2026-10-10 01:00:00 UTC
Released  2026-10-10 00:02:03 UTC

No steps yet.
`; output.String() != want {
				t.Fatalf("computer get output = %q, want %q", output.String(), want)
			}
		})
	}
}

func TestComputerCreateSendsTheRequestedDisplaySize(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		name       string
		display    string
		want       string
		refused    bool
		wantPreset string
		wantSize   string
	}{
		{"omitted", "", "", false, "default", "1280x800"},
		{"standard", "1280x1024", `{"height":1024,"width":1280}`, false, "custom", "1280x1024"},
		{"wide", "1440x900", `{"height":900,"width":1440}`, false, "custom", "other"},
		{"odd", "1441x900", "", true, "", ""},
		{"too_large", "2560x1440", "", true, "", ""},
		{"malformed", "1440x900px", "", true, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bodies []map[string]json.RawMessage
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&body)
				bodies = append(bodies, body)
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"detail":"computer_limit"}`)
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			args := []string{"computer", "create", "--os", "macos", "--json"}
			if tc.display != "" {
				args = append(args, "--display", tc.display)
			}
			root.SetOut(&bytes.Buffer{})
			root.SetErr(&bytes.Buffer{})
			root.SetArgs(args)
			leaf, _, err := root.Find(args)
			if err != nil {
				t.Fatal(err)
			}
			var payloads []analytics.TelemetryPayload
			t.Setenv("REVYL_API_KEY", "")
			recorder := analytics.NewWithFlusher(analytics.Config{}, func(payload analytics.TelemetryPayload) { payloads = append(payloads, payload) })
			run := recorder.StartCommand(leaf, nil)
			root.SetContext(analytics.ContextWithCommandRun(context.Background(), run))
			t.Setenv("REVYL_API_KEY", "fixture-key")
			err = root.Execute()
			run.Complete(err)
			run.Flush()
			if len(payloads) != 1 || len(payloads[0].Events) != 2 {
				t.Fatal("expected one start and one terminal event")
			}
			props := payloads[0].Events[1].Properties
			if tc.wantPreset == "" {
				for _, key := range []string{"computer_display_preset", "computer_display_size"} {
					if _, exists := props[key]; exists {
						t.Fatalf("rejected --display %s recorded %s", tc.display, key)
					}
				}
			} else if props["computer_display_preset"] != tc.wantPreset || props["computer_display_size"] != tc.wantSize {
				t.Fatalf("computer create recorded display %v/%v, want %s/%s", props["computer_display_preset"], props["computer_display_size"], tc.wantPreset, tc.wantSize)
			}
			if _, exists := payloads[0].Events[0].Properties["computer_display_size"]; exists {
				t.Fatal("display fact entered the start event")
			}
			if tc.refused {
				if len(bodies) != 0 {
					t.Fatalf("computer create --display %s sent %d requests, want none", tc.display, len(bodies))
				}
				return
			}
			if len(bodies) != 1 {
				t.Fatalf("computer create sent %d requests, want 1", len(bodies))
			}
			if got := string(bodies[0]["display"]); got != tc.want {
				t.Fatalf("computer create sent display %q, want %q", got, tc.want)
			}
		})
	}
}

func TestComputerCreateAtTheDeviceLimitNamesTheStepForMoreDevices(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	t.Chdir(t.TempDir())
	const billingURL = "https://app.revyl.ai/settings/billing?add_card=1&organization_id=org"
	const contactURL = "https://cal.com/landseer-enga/book-a-demo"
	const limit = "Every device slot a computer can use is busy with other computers, phone sessions or builds. Stop one, then try again."
	for _, tc := range []struct {
		name       string
		offer      string
		jsonOutput bool
		wantError  string
		wantJSON   map[string]string
	}{
		{"free_owner_text", `{"action":"add_card","billing_url":"` + billingURL + `","message":"Upgrade to Pro to run 10 at once ($20 credit, charged when you add a card)"}`, false, limit + "\nUpgrade to Pro to run 10 at once ($20 credit, charged when you add a card): " + billingURL, nil},
		{"free_member_text", `{"action":"request_access","billing_url":"` + billingURL + `","message":"Ask an owner or admin to upgrade to Pro to run 10 at once"}`, false, limit + "\nAsk an owner or admin to upgrade to Pro to run 10 at once: " + billingURL, nil},
		{"pro_text", `{"action":"contact_sales","billing_url":"` + contactURL + `","message":"Need more than 10? Talk to us"}`, false, limit + "\nNeed more than 10? Talk to us: " + contactURL, nil},
		{"pro_json", `{"action":"contact_sales","billing_url":"` + contactURL + `","message":"Need more than 10? Talk to us"}`, true, "", map[string]string{
			"billing_url":    contactURL,
			"billing_action": "contact_sales",
			"next_step":      "Agents: stop. Tell the person every device is in use, and that they can talk to Revyl at the link to run more at once. Do not retry or work around it.",
		}},
		{"unsafe_link_ignored", `{"action":"contact_sales","billing_url":"javascript:alert(1)","message":"Talk to us"}`, false, limit, nil},
		{"unknown_action_ignored", `{"action":"buy_now","billing_url":"` + billingURL + `","message":"Talk to us"}`, false, limit, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprintf(w, `{"detail":"computer_limit","offer":%s}`, tc.offer)
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			t.Setenv("REVYL_API_KEY", "fixture-key")
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			args := []string{"computer", "create", "--os", "macos"}
			if tc.jsonOutput {
				args = append(args, "--json")
			}
			var output, guidance bytes.Buffer
			root.SetOut(&output)
			root.SetErr(&bytes.Buffer{})
			root.SetArgs(args)

			cmd, err := root.ExecuteC()
			writeBillingErrorJSON(&output, cmd, err)
			printBillingRefusalGuidance(&guidance, cmd, err)

			if err == nil {
				t.Fatal("computer create succeeded at the device limit")
			}
			if tc.jsonOutput {
				var payload map[string]any
				if decodeErr := json.Unmarshal(output.Bytes(), &payload); decodeErr != nil {
					t.Fatalf("stdout is not one JSON document: %v\n%s", decodeErr, output.String())
				}
				for key, want := range tc.wantJSON {
					if payload[key] != want {
						t.Fatalf("%s = %v, want %q", key, payload[key], want)
					}
				}
				return
			}
			if err.Error() != tc.wantError {
				t.Fatalf("computer create said\n%s\nwant\n%s", err.Error(), tc.wantError)
			}
			wantsGuidance := tc.wantError != limit
			if got := strings.Contains(guidance.String(), "Agents: stop."); got != wantsGuidance {
				t.Fatalf("agent guidance printed = %v, want %v: %q", got, wantsGuidance, guidance.String())
			}
		})
	}
}

func TestComputerCreateExplainsTheComputerLimitLikeTheUI(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		name       string
		jsonOutput bool
		osName     string
		code       string
		status     int
		extra      string
		message    string
	}{
		{"text", false, "macos", "computer_limit", http.StatusTooManyRequests, "", "Every device slot a computer can use is busy with other computers, phone sessions or builds. Stop one, then try again."},
		{"json", true, "macos", "computer_limit", http.StatusTooManyRequests, "", ""},
		{"not_enabled_unlocks_with_card_text", false, "macos", "computer_not_enabled", http.StatusForbidden, `,"unlocks_with_card":true`, "macOS computers come with Pro. Add a card to unlock them; your free minutes still cover macOS.\nAdd one with: revyl billing add-card"},
		{"not_enabled_needs_support_text", false, "macos", "computer_not_enabled", http.StatusForbidden, `,"unlocks_with_card":false`, "Contact support@revyl.ai to turn computers on for this organization."},
		{"not_enabled_older_backend_text", false, "macos", "computer_not_enabled", http.StatusForbidden, "", "Contact support@revyl.ai to turn computers on for this organization."},
		{"not_enabled_linux_text", false, "linux", "computer_not_enabled", http.StatusForbidden, "", "Linux computers are available on request: contact support@revyl.ai."},
		{"not_enabled_json", true, "macos", "computer_not_enabled", http.StatusForbidden, `,"unlocks_with_card":true`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/api/v1/computer-runs" {
					w.WriteHeader(tc.status)
					fmt.Fprintf(w, `{"detail":%q%s}`, tc.code, tc.extra)
					return
				}
				reads++
				w.WriteHeader(http.StatusForbidden)
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			t.Setenv("REVYL_API_KEY", "fixture-key")
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			args := []string{"computer", "create", "--os", tc.osName}
			if tc.jsonOutput {
				args = append(args, "--json")
			}
			var output bytes.Buffer
			root.SetOut(&output)
			root.SetErr(&bytes.Buffer{})
			root.SetArgs(args)
			err := root.Execute()
			if tc.jsonOutput {
				if err == nil || reads != 0 || !strings.Contains(output.String(), `"error":"computer request refused: `+tc.code+`"`) {
					t.Fatalf("computer create --json = %q, %v after %d reads; want the refusal code and no extra read", output.String(), err, reads)
				}
				return
			}
			if err == nil || err.Error() != tc.message || reads != 0 {
				t.Fatalf("computer create said %v after %d reads, want %q and no extra read", err, reads, tc.message)
			}
		})
	}
}

func TestComputerCreateNamesAComputerOnlyWhenOneMayExist(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	t.Chdir(t.TempDir())
	id := uuid.MustParse(persistentComputerID)
	for _, tc := range []struct {
		name          string
		jsonOutput    bool
		acceptsCreate bool
		status        int
		body          string
		wantID        bool
	}{
		{"no_free_host_text", false, false, http.StatusServiceUnavailable, `{"detail":"runtime_unavailable"}`, false},
		{"no_free_host_json", true, false, http.StatusServiceUnavailable, `{"detail":"runtime_unavailable"}`, false},
		{"limit_json", true, false, http.StatusTooManyRequests, `{"detail":"computer_limit"}`, false},
		{"recorded_but_not_started_json", true, false, http.StatusServiceUnavailable, `{"detail":"start_failed"}`, true},
		{"unknown_failure_json", true, false, http.StatusBadGateway, `<html>bad gateway</html>`, true},
		{"accepted_then_refused_while_waiting_json", true, true, http.StatusServiceUnavailable, `{"detail":"runtime_unavailable"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.acceptsCreate && r.Method == http.MethodPost {
					fmt.Fprint(w, strings.NewReplacer(`"state":"active"`, `"state":"starting"`, `"execution_started_at":"2026-10-10T00:00:00Z",`, ``).Replace(persistentComputerReportJSON("false")))
					return
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			t.Setenv("REVYL_API_KEY", "fixture-key")
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			args := []string{"computer", "create", "--os", "macos", "--id", id.String()}
			if tc.jsonOutput {
				args = append(args, "--json")
			}
			if tc.acceptsCreate {
				args = append(args, "--wait")
			}
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			root.SetArgs(args)
			err := root.Execute()
			if err == nil {
				t.Fatal("computer create succeeded against a refusing server")
			}
			if got := strings.Contains(stdout.String(), id.String()) || !tc.jsonOutput && strings.Contains(stderr.String(), id.String()); got != tc.wantID {
				t.Fatalf("computer create named the requested ID = %v, want %v; stdout %q stderr %q", got, tc.wantID, stdout.String(), stderr.String())
			}
			if tc.name == "no_free_host_text" && err.Error() != computerNoCapacityMessage+"\n"+computerNoCapacityNextStep {
				t.Fatalf("computer create said %q, want the capacity message and its next step", err.Error())
			}
			if tc.name == "no_free_host_json" {
				var payload map[string]any
				if decodeErr := json.Unmarshal(stdout.Bytes(), &payload); decodeErr != nil || payload["error_code"] != "runtime_unavailable" || payload["next_step"] != computerNoCapacityNextStep {
					t.Fatalf("computer create --json = %q (%v), want runtime_unavailable with its next step", stdout.String(), decodeErr)
				}
			}
		})
	}
}

func TestComputerCreateInferenceAsksForAHostModelAndNamesItsRefusal(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		name      string
		osName    string
		wantSent  bool
		wantError string
	}{
		{"macos", "macos", true, "no computer host with its own vision model is up right now, so no computer was created"},
		{"linux", "linux", false, "--inference requires --os macos"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bodies []map[string]json.RawMessage
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&body)
				bodies = append(bodies, body)
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"detail":"inference_unavailable"}`)
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			t.Setenv("REVYL_API_KEY", "fixture-key")
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			root.SetOut(&bytes.Buffer{})
			root.SetErr(&bytes.Buffer{})
			root.SetArgs([]string{"computer", "create", "--os", tc.osName, "--inference"})

			err := root.Execute()

			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("computer create --inference said %v, want %q", err, tc.wantError)
			}
			if !tc.wantSent {
				if len(bodies) != 0 {
					t.Fatalf("computer create --inference sent %d requests, want none", len(bodies))
				}
				return
			}
			if len(bodies) != 1 || string(bodies[0]["inference"]) != "true" {
				t.Fatalf("computer create --inference sent %v, want inference true", bodies)
			}
		})
	}
}

func TestComputerCreateInferenceNamesAnOrganizationWithoutLocalInference(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	t.Chdir(t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"detail":"inference_not_enabled","message":"Local inference needs a paid plan. Upgrade this organization's plan to use it."}`)
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	t.Setenv("REVYL_API_KEY", "fixture-key")
	root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newComputerCommand())
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"computer", "create", "--os", "macos", "--inference"})

	err := root.Execute()

	want := "local inference needs a paid plan, so no computer was created"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("computer create --inference said %v, want %q", err, want)
	}
	if strings.Contains(err.Error(), "vision model is up") {
		t.Fatalf("computer create --inference said %v, which names host availability", err)
	}
}

func TestComputerExecWarnsWhenALaunchAgentMissesTheAccountHome(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	id, requestID := uuid.New(), uuid.New()
	warning := "revyl: exec runs with HOME=/Users/computer/workspace, but macOS loads LaunchAgents at login only from /Users/computer/Library/LaunchAgents\n"
	for _, test := range []struct {
		name        string
		argv        []string
		wantWarning bool
	}{
		{"exec_home", []string{"sh", "-c", "cp agent.plist $HOME/Library/LaunchAgents/"}, true},
		{"account_home", []string{"cp", "agent.plist", "/Users/computer/Library/LaunchAgents/"}, false},
		{"unrelated", []string{"uname", "-a"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"computer_session_id":%q,"operation_id":%q,"evidence":"recorded","execution":{"outcome":"succeeded","result":{"kind":"exec","exit_code":0,"stdout":"","stderr":""}}}`, id, api.ComputerOperationID(id, requestID))
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			t.Setenv("REVYL_API_KEY", "fixture-key")
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			var stderr bytes.Buffer
			root.SetOut(&bytes.Buffer{})
			root.SetErr(&stderr)
			root.SetArgs(append([]string{"computer", "exec", id.String(), "--request-id", requestID.String(), "--"}, test.argv...))

			if err := root.Execute(); err != nil {
				t.Fatalf("exec failed: %v", err)
			}

			if got := strings.Contains(stderr.String(), warning); got != test.wantWarning {
				t.Fatalf("warning shown %v, want %v; stderr %q", got, test.wantWarning, stderr.String())
			}
		})
	}
}

func TestComputerCreateInferenceRefusedForCapacityNamesEnterprise(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	t.Chdir(t.TempDir())
	const contactURL = "https://cal.com/landseer-enga/book-a-demo"
	const upsell = "Enterprise gets dedicated local inference capacity: " + contactURL
	for _, tc := range []struct {
		name       string
		status     int
		code       string
		jsonOutput bool
	}{
		{"unavailable_text", http.StatusConflict, "inference_unavailable", false},
		{"unavailable_json", http.StatusConflict, "inference_unavailable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"detail":%q,"offer":{"action":"contact_sales","billing_url":%q,"message":"Enterprise gets dedicated local inference capacity"}}`, tc.code, contactURL)
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			t.Setenv("REVYL_API_KEY", "fixture-key")
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			args := []string{"computer", "create", "--os", "macos", "--inference"}
			if tc.jsonOutput {
				args = append(args, "--json")
			}
			var output bytes.Buffer
			root.SetOut(&output)
			root.SetErr(&bytes.Buffer{})
			root.SetArgs(args)

			err := root.Execute()

			var refusal *api.APIError
			if !errors.As(err, &refusal) || refusal.Code != tc.code {
				t.Fatalf("computer create --inference said %v, want a %s refusal", err, tc.code)
			}
			if _, billing := api.AsBillingRefusal(err); billing {
				t.Fatalf("an inference capacity refusal read as a billing refusal: %v", err)
			}
			if tc.jsonOutput {
				var payload map[string]any
				if decodeErr := json.Unmarshal(output.Bytes(), &payload); decodeErr != nil {
					t.Fatalf("stdout is not one JSON document: %v\n%s", decodeErr, output.String())
				}
				if payload["billing_url"] != contactURL || payload["billing_action"] != "contact_sales" {
					t.Fatalf("--json carried %v, want the Enterprise link", payload)
				}
				return
			}
			if !strings.HasSuffix(refusal.Hint, " "+upsell) {
				t.Fatalf("hint = %q, want it to end with %q", refusal.Hint, upsell)
			}
		})
	}
}
