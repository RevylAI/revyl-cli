package execution

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/revyl/cli/internal/api"
)

type diagnosticsModeBackend struct {
	mu           sync.Mutex
	paths        []string
	executeBody  []byte
	capabilities string
}

type handlerTransport struct{ handler http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, r)
	return recorder.Result(), nil
}

// serve answers every request RunTest sends through http.DefaultTransport
// until the test ends; tests using it must not run in parallel.
func (b *diagnosticsModeBackend) serve(t *testing.T) {
	t.Helper()
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.paths = append(b.paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/execution/api/execute_test_id_async":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read execute-test request: %v", err)
			}
			b.executeBody = body
			_, _ = w.Write([]byte(`{"id":"execution-1","task_id":"task-1","status":"queued"}`))
		case "/api/v1/backend-capabilities":
			if b.capabilities == "" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(b.capabilities))
		default:
			http.NotFound(w, r)
		}
	})
	previous := http.DefaultTransport
	http.DefaultTransport = handlerTransport{handler: backend}
	t.Cleanup(func() { http.DefaultTransport = previous })
	t.Setenv("REVYL_BACKEND_URL", "http://backend.invalid")
	t.Setenv("REVYL_APP_URL", "https://app.example")
}

func runDiagnosticsModeTest(t *testing.T, params RunTestParams) {
	t.Helper()
	params.TestNameOrID = "test-id"
	params.NoWait = true
	params.DisableInheritedLaunchVars = true
	if _, err := RunTest(context.Background(), "runtime-key", nil, params); err != nil {
		t.Fatalf("RunTest() error = %v", err)
	}
}

func TestRunTestSendsDiagnosticsModeOnlyWhenRequested(t *testing.T) {
	failFast := true
	for _, tc := range []struct {
		name      string
		params    RunTestParams
		runConfig string
	}{
		{name: "no mode", params: RunTestParams{}},
		{name: "no mode beside fail-fast", params: RunTestParams{FailFast: &failFast}, runConfig: `{"fail_fast":true}`},
		{name: "fast", params: RunTestParams{DiagnosticsMode: api.DiagnosticsModeFast}, runConfig: `{"diagnostics_mode":"fast"}`},
		{name: "standard", params: RunTestParams{DiagnosticsMode: api.DiagnosticsModeStandard}, runConfig: `{"diagnostics_mode":"standard"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &diagnosticsModeBackend{capabilities: `{"capabilities":["diagnostics_mode"]}`}
			backend.serve(t)

			runDiagnosticsModeTest(t, tc.params)

			var request map[string]json.RawMessage
			if err := json.Unmarshal(backend.executeBody, &request); err != nil {
				t.Fatalf("decode execute-test request: %v", err)
			}
			if got := string(request["run_config"]); got != tc.runConfig {
				t.Fatalf("run_config = %q, want %q in %s", got, tc.runConfig, backend.executeBody)
			}
			if tc.params.DiagnosticsMode == "" && strings.Contains(string(backend.executeBody), "diagnostics_mode") {
				t.Fatalf("request without a mode mentions diagnostics_mode: %s", backend.executeBody)
			}
		})
	}
}

func TestRunTestWithoutAModeMakesNoExtraRequests(t *testing.T) {
	for _, mode := range []api.DiagnosticsMode{"", api.DiagnosticsModeStandard} {
		backend := &diagnosticsModeBackend{}
		backend.serve(t)
		var warnings []string

		runDiagnosticsModeTest(t, RunTestParams{DiagnosticsMode: mode, OnWarning: func(warning string) { warnings = append(warnings, warning) }})

		if len(warnings) != 0 {
			t.Fatalf("mode %q: warnings = %q, want none", mode, warnings)
		}
		for _, path := range backend.paths {
			if path != "/api/v1/execution/api/execute_test_id_async" {
				t.Fatalf("mode %q: requests = %q, want only the execute request", mode, backend.paths)
			}
		}
	}
}

func TestRunTestWarnsWhenTheModeIsNotHonoredAndStillRuns(t *testing.T) {
	for _, tc := range []struct {
		name, capabilities string
		mode               api.DiagnosticsMode
		want               []string
	}{
		{name: "fast on a current backend", capabilities: `{"capabilities":["diagnostics_mode"]}`, mode: api.DiagnosticsModeFast},
		{name: "fast on a backend predating the capability", capabilities: `{"capabilities":["session_profiles"]}`, mode: api.DiagnosticsModeFast, want: []string{"ignores fast mode"}},
		{name: "fast on a backend predating the capability route", mode: api.DiagnosticsModeFast, want: []string{"may start without fast mode's shorter setup"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &diagnosticsModeBackend{capabilities: tc.capabilities}
			backend.serve(t)
			var warnings []string

			runDiagnosticsModeTest(t, RunTestParams{DiagnosticsMode: tc.mode, OnWarning: func(warning string) { warnings = append(warnings, warning) }})

			if len(warnings) != len(tc.want) {
				t.Fatalf("warnings = %q, want %q", warnings, tc.want)
			}
			for i, want := range tc.want {
				if !strings.Contains(warnings[i], want) {
					t.Fatalf("warning %q, want %q", warnings[i], want)
				}
			}
			if backend.executeBody == nil {
				t.Fatal("run was not started")
			}
		})
	}
}
