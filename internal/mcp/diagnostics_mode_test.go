package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/testutil"
)

const (
	diagnosticsBackendWithoutTheCapability = `{"capabilities":[]}`
	inMemoryBackendURL                     = "http://backend.invalid"
)

type handlerTransport struct{ handler http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, r)
	return recorder.Result(), nil
}

// serveInMemory answers every request sent through http.DefaultTransport
// with handler until the test ends; tests using it must not run in parallel.
func serveInMemory(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	previous := http.DefaultTransport
	http.DefaultTransport = handlerTransport{handler: handler}
	t.Cleanup(func() { http.DefaultTransport = previous })
}

func diagnosticsToolServer(t *testing.T, handler http.HandlerFunc) *Server {
	t.Helper()
	testutil.SetHomeDir(t, t.TempDir())
	t.Setenv("REVYL_INHERITED_LAUNCH_ENV_VAR_IDS", "")
	serveInMemory(t, handler)
	t.Setenv("REVYL_BACKEND_URL", inMemoryBackendURL)
	t.Setenv("REVYL_APP_URL", "https://app.example")
	return &Server{apiClient: api.NewClientWithBaseURL("test-api-key", inMemoryBackendURL), workDir: t.TempDir()}
}

func containsWarning(warnings []string, fragment string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, fragment) {
			return true
		}
	}
	return false
}

func TestMCPRunTestRefusesAnUnknownDiagnosticsModeBeforeDispatch(t *testing.T) {
	s := diagnosticsToolServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL.Path)
		http.NotFound(w, r)
	})

	_, out, err := s.handleRunTest(context.Background(), &mcpsdk.CallToolRequest{Params: &mcpsdk.CallToolParamsRaw{}}, RunTestInput{TestName: branchToolTestID, BranchName: "main", DiagnosticsMode: "debug"})

	if err != nil || out.Success || !strings.Contains(out.ErrorMessage, "fast or standard") {
		t.Fatalf("out = %+v, err = %v, want the mode refused", out, err)
	}
}

func TestMCPRunTestForwardsTheDiagnosticsModeAndSurfacesItsWarnings(t *testing.T) {
	var runConfig map[string]any
	s := diagnosticsToolServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/backend-capabilities":
			_, _ = w.Write([]byte(diagnosticsBackendWithoutTheCapability))
		case "/api/v1/execution/api/execute_test_id_async":
			runConfig, _ = decodeBranchToolBody(t, r)["run_config"].(map[string]any)
			w.WriteHeader(http.StatusBadRequest)
			respondBranchToolJSON(t, w, map[string]any{"detail": "dispatch boundary"})
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})

	_, out, err := s.handleRunTest(context.Background(), &mcpsdk.CallToolRequest{Params: &mcpsdk.CallToolParamsRaw{}}, RunTestInput{TestName: branchToolTestID, BranchName: "main", DiagnosticsMode: " Fast "})

	if err != nil {
		t.Fatal(err)
	}
	if runConfig["diagnostics_mode"] != "fast" {
		t.Fatalf("run_config = %v, want diagnostics_mode fast", runConfig)
	}
	if len(out.Warnings) != 1 || !containsWarning(out.Warnings, "predates diagnostics modes") {
		t.Fatalf("warnings = %q, want the backend warning alone", out.Warnings)
	}
}

func TestMCPStartDeviceSessionRefusesAnUnknownDiagnosticsMode(t *testing.T) {
	serveInMemory(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL.Path)
		http.NotFound(w, r)
	})
	mgr := devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("test-key", inMemoryBackendURL), t.TempDir())
	server := &Server{sessionMgr: mgr}

	_, out, err := server.handleStartDeviceSession(context.Background(), nil, StartDeviceSessionInput{Platform: "android", NoOpen: true, DiagnosticsMode: "debug"})

	if err != nil || out.Success || !strings.Contains(out.Error, "fast or standard") {
		t.Fatalf("out = %+v, err = %v, want the mode refused", out, err)
	}
}

func TestMCPStartDeviceSessionForwardsTheDiagnosticsModeAndSurfacesItsWarnings(t *testing.T) {
	var runConfig map[string]any
	serveInMemory(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/backend-capabilities":
			_, _ = w.Write([]byte(diagnosticsBackendWithoutTheCapability))
		case "/api/v1/execution/start_device":
			var body struct {
				RunConfig map[string]any `json:"run_config"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode start_device body: %v", err)
			}
			runConfig = body.RunConfig
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"detail":"dispatch boundary"}`))
		case "/api/v1/telemetry/cli-traces":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	mgr := devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("test-key", inMemoryBackendURL), t.TempDir())
	t.Cleanup(mgr.StopIdleTimersForTest)
	server := &Server{sessionMgr: mgr}

	_, out, err := server.handleStartDeviceSession(context.Background(), nil, StartDeviceSessionInput{Platform: "android", NoOpen: true, DisableInheritedLaunchVars: true, DiagnosticsMode: "fast"})

	if err != nil || out.Success {
		t.Fatalf("out = %+v, err = %v, want the dispatch boundary", out, err)
	}
	if runConfig["diagnostics_mode"] != "fast" {
		t.Fatalf("run_config = %v, want diagnostics_mode fast", runConfig)
	}
	if len(out.Warnings) != 1 || !containsWarning(out.Warnings, "predates diagnostics modes") {
		t.Fatalf("warnings = %q, want the backend warning alone", out.Warnings)
	}
}
