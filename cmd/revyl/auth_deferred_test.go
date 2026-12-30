package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/revyl/cli/internal/auth"
)

// TestNoWaitLoginHandsOutOneResumableRequestWithoutTheDeviceCode guards the
// agent-facing contract of 'revyl auth login --no-wait --json': the approval
// link and code are data, the device code that redeems the credential never
// leaves the owner-only store, and running it again reuses the open request.
func TestNoWaitLoginHandsOutOneResumableRequestWithoutTheDeviceCode(t *testing.T) {
	const deviceCode = "device-code-secret-sentinel-0123456789abcdef"
	var creates atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["resumable"] != true {
			t.Errorf("create request resumable = %v, want true", body["resumable"])
		}
		creates.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code":               deviceCode,
			"user_code":                 "ABCD-2345",
			"verification_uri":          "https://app.example/cli/device",
			"verification_uri_complete": "https://app.example/cli/device?code=ABCD-2345",
			"expires_in":                1800,
			"interval":                  5,
		})
	}))
	defer server.Close()

	homeDirectory := t.TempDir()
	t.Setenv("HOME", homeDirectory)
	t.Setenv("REVYL_AUTH_DIRECTORY", t.TempDir())
	t.Setenv("REVYL_API_KEY", "")
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	t.Setenv("REVYL_APP_URL", "https://app.example")
	if err := rootCmd.PersistentFlags().Set("json", "true"); err != nil {
		t.Fatalf("set JSON output: %v", err)
	}
	t.Cleanup(func() { _ = rootCmd.PersistentFlags().Set("json", "false") })
	authLoginCmd.SetContext(context.Background())

	run := func() authLoginOutput {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatalf("create output pipe: %v", err)
		}
		originalStdout := os.Stdout
		os.Stdout = writer
		runErr := startDeviceApprovalWithoutWaiting(authLoginCmd, auth.NewManager(), false, nil)
		_ = writer.Close()
		os.Stdout = originalStdout
		output, _ := io.ReadAll(reader)
		_ = reader.Close()
		if runErr != nil {
			t.Fatalf("--no-wait error = %v", runErr)
		}
		if strings.Contains(string(output), deviceCode) {
			t.Fatal("--no-wait output exposed the device code")
		}
		if strings.Contains(string(output), `\u0026`) {
			t.Fatal("--no-wait output escaped the approval URL's query separators")
		}
		var result authLoginOutput
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatalf("decode --no-wait output %q: %v", output, err)
		}
		return result
	}

	first := run()
	if first.Status != authLoginStatusPending || first.UserCode != "ABCD-2345" ||
		!strings.Contains(first.ApprovalURL, "code=ABCD-2345") || first.ResumeCommand != authResumeCommand {
		t.Fatalf("--no-wait result = %+v", first)
	}
	second := run()
	if second.UserCode != first.UserCode || creates.Load() != 1 {
		t.Fatalf("second --no-wait created %d requests and returned %q, want the open request reused", creates.Load(), second.UserCode)
	}
}
