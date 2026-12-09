package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/testutil"
)

func TestComputerExecStreamsOutputAndFallsBackWhenStreamingIsUnsupported(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	id, requestID := uuid.New(), uuid.New()
	operationID := api.ComputerOperationID(id, requestID)
	response := func(stdout string) string {
		return fmt.Sprintf(`{"computer_session_id":%q,"operation_id":%q,"evidence":"recorded","execution":{"outcome":"failed","error_code":"exec_nonzero","result":{"kind":"exec","exit_code":3,"stdout":%q,"stderr":""}}}`, id, operationID, api.EncodeComputerBytes([]byte(stdout)))
	}
	output := func(stream, data string) string {
		return fmt.Sprintf(`{"type":"output","stream":%q,"data":%q}`, stream, api.EncodeComputerBytes([]byte(data)))
	}
	streamed := []string{
		output("stdout", "hello "),
		output("stderr", "warn"),
		`{"type":"heartbeat"}`,
		output("stdout", "world"),
		`{"type":"result","response":` + response("") + `,"output_truncated":true}`,
	}
	prefix := fmt.Sprintf("computer_session_id=%s request_id=%s operation_id=%s\n", id, requestID, operationID)
	trailer := fmt.Sprintf("\noperation_id=%s outcome=failed evidence=recorded\n", operationID)
	largeStdin := bytes.Repeat([]byte{'i'}, api.ComputerMaxCommandBytes+1)
	for _, test := range []struct {
		name         string
		args         []string
		stdin        []byte
		streamStatus int
		streamBody   string
		wantBuffered bool
		wantStdout   string
		wantStderr   string
		wantCode     int
		wantError    string
	}{
		{
			name: "chunks_reach_their_streams", args: []string{"--stream"}, stdin: largeStdin,
			streamStatus: 200, streamBody: strings.Join(streamed, "\n") + "\n",
			wantStdout: "hello world",
			wantStderr: prefix + "warn" + "revyl: some output was dropped: past 64 MiB, or more than this connection kept up with (write it to a file in the computer and read that)\n" + trailer,
			wantCode:   3,
		},
		{
			name: "json_passes_events_through", args: []string{"--stream", "--json"},
			streamStatus: 200, streamBody: strings.Join(streamed, "\n") + "\n",
			wantStdout: strings.Join(streamed, "\n") + "\n", wantStderr: prefix, wantCode: 3,
		},
		{
			name: "old_backend_falls_back", args: []string{"--stream"}, stdin: []byte("in"),
			streamStatus: 404, streamBody: `{"detail":"Not Found"}`, wantBuffered: true,
			wantStdout: "buffered", wantStderr: prefix + computerExecStreamFallbackNotice + "\n" + trailer, wantCode: 3,
		},
		{
			name: "owner_without_streaming_falls_back", args: []string{"--stream"}, stdin: []byte("in"),
			streamStatus: 409, streamBody: `{"detail":"exec_stream_unsupported"}`, wantBuffered: true,
			wantStdout: "buffered", wantStderr: prefix + computerExecStreamFallbackNotice + "\n" + trailer, wantCode: 3,
		},
		{
			name: "large_stdin_cannot_fall_back", args: []string{"--stream"}, stdin: largeStdin,
			streamStatus: 409, streamBody: `{"detail":"exec_stream_unsupported"}`,
			wantError: "without streaming exec takes at most 16384 bytes",
		},
		{
			name: "stream_ending_without_a_result_points_at_the_operation", args: []string{"--stream"},
			streamStatus: 200, streamBody: output("stdout", "partial") + "\n",
			wantError: "revyl computer operation get " + id.String() + " " + operationID.String(),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var streamRequest api.ComputerExecStreamRequest
			var bufferedRequest api.ComputerOperationRequest
			buffered := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/computer-runs/" + id.String() + "/operations/stream":
					if err := json.NewDecoder(r.Body).Decode(&streamRequest); err != nil {
						t.Errorf("stream request: %v", err)
					}
					if test.streamStatus == 200 {
						w.Header().Set("Content-Type", "application/x-ndjson")
					} else {
						w.Header().Set("Content-Type", "application/json")
					}
					w.WriteHeader(test.streamStatus)
					fmt.Fprint(w, test.streamBody)
				case "/api/v1/computer-runs/" + id.String() + "/operations":
					buffered = true
					if err := json.NewDecoder(r.Body).Decode(&bufferedRequest); err != nil {
						t.Errorf("buffered request: %v", err)
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, response("buffered"))
				case "/api/v1/computer-runs/" + id.String() + "/operations/" + operationID.String():
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(404)
					fmt.Fprint(w, `{"detail":"operation_not_found"}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(500)
				}
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			t.Setenv("REVYL_API_KEY", "fixture-key")
			args := append([]string{"computer", "exec", id.String(), "--request-id", requestID.String()}, test.args...)
			if test.stdin != nil {
				path := filepath.Join(t.TempDir(), "stdin")
				if err := os.WriteFile(path, test.stdin, 0o600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--stdin", path)
			}
			root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(newComputerCommand())
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			root.SetArgs(append(args, "--", "tool"))

			err := root.Execute()

			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("got error %v, want one containing %q", err, test.wantError)
				}
				if buffered {
					t.Fatal("a refused or interrupted stream must not be resubmitted")
				}
				return
			}
			var exitErr *commandExitError
			if !errors.As(err, &exitErr) || exitErr.code != test.wantCode {
				t.Fatalf("got %v, want exit %d", err, test.wantCode)
			}
			if stdout.String() != test.wantStdout || stderr.String() != test.wantStderr {
				t.Fatalf("stdout %q stderr %q", stdout.String(), stderr.String())
			}
			if buffered != test.wantBuffered {
				t.Fatalf("buffered call made %v, want %v", buffered, test.wantBuffered)
			}
			if streamRequest.RequestId != requestID || streamRequest.Command.Stdin != nil && *streamRequest.Command.Stdin != "" {
				t.Fatal("stream request must carry the request ID and keep stdin out of the command")
			}
			if test.stdin != nil && !test.wantBuffered && (streamRequest.Stdin == nil || *streamRequest.Stdin != api.EncodeComputerBytes(test.stdin)) {
				t.Fatal("stream request lost its stdin")
			}
			if test.wantBuffered {
				exec, _ := bufferedRequest.Command.AsComputerExecRequest()
				if bufferedRequest.RequestId != requestID || exec.Stdin == nil || *exec.Stdin != api.EncodeComputerBytes(test.stdin) {
					t.Fatal("fallback must resend the same request with stdin in the command")
				}
			}
		})
	}
}
