package devicesession

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/revyl/cli/internal/api"
)

type handlerTransport struct{ handler http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, r)
	return recorder.Result(), nil
}

func startDiagnosticsModeSession(t *testing.T, capabilities string, opts StartSessionOptions) (map[string]json.RawMessage, []string, []string) {
	t.Helper()
	var started map[string]json.RawMessage
	var paths []string
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/backend-capabilities":
			if capabilities == "" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(capabilities))
		case "/api/v1/execution/start_device":
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &started); err != nil {
				t.Errorf("start body: %v", err)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"detail":"stop here"}`))
		case "/api/v1/apps/" + webFixtureAppID:
			_, _ = w.Write([]byte(`{"id":"` + webFixtureAppID + `","platform":"Web"}`))
		case "/api/v1/apps/builds/" + webFixtureBuildID:
			_, _ = w.Write([]byte(`{"id":"` + webFixtureBuildID + `","app_id":"` + webFixtureAppID + `","artifact_kind":"web_external"}`))
		default:
			http.NotFound(w, r)
		}
	})
	client := api.NewClientWithBaseURL("test-key", "http://backend.invalid")
	client.SetHTTPClient(&http.Client{Transport: handlerTransport{handler: backend}})
	mgr := NewDeviceSessionManager(client, t.TempDir())
	var warnings []string
	opts.DisableInheritedLaunchVars = opts.Platform != "web"
	opts.OnWarning = func(warning string) { warnings = append(warnings, warning) }

	_, _, startErr := mgr.StartSession(context.Background(), opts)

	if started == nil {
		t.Fatalf("no start request (%v); requests = %q", startErr, paths)
	}
	return started, warnings, paths
}

func TestDeviceStartSendsDiagnosticsModeOnlyWhenRequested(t *testing.T) {
	const current = `{"capabilities":["diagnostics_mode"]}`
	started, warnings, paths := startDiagnosticsModeSession(t, current, StartSessionOptions{Platform: "ios"})
	if _, ok := started["run_config"]; ok || len(warnings) != 0 {
		t.Fatalf("start without a mode sent run_config %s, warned %q", started["run_config"], warnings)
	}
	for _, path := range paths {
		if path == "/api/v1/backend-capabilities" {
			t.Fatalf("start without a mode checked capabilities: %q", paths)
		}
	}

	for _, mode := range []api.DiagnosticsMode{api.DiagnosticsModeFast, api.DiagnosticsModeStandard} {
		started, warnings, _ = startDiagnosticsModeSession(t, current, StartSessionOptions{Platform: "ios", DiagnosticsMode: mode})
		if got := string(started["run_config"]); got != `{"diagnostics_mode":"`+string(mode)+`"}` || len(warnings) != 0 {
			t.Fatalf("run_config = %s, warnings = %q; want diagnostics_mode %s alone and no warning", got, warnings, mode)
		}
	}

	started, _, _ = startDiagnosticsModeSession(t, current, StartSessionOptions{Platform: "ios", DiagnosticsMode: api.DiagnosticsModeFast, InitialOrientation: "landscape"})
	if got := string(started["run_config"]); got != `{"execution_mode":{"initial_orientation":"landscape"},"diagnostics_mode":"fast"}` {
		t.Fatalf("run_config = %s, want orientation kept beside diagnostics_mode", got)
	}
}

func TestDeviceStartWarnsWhenTheModeIsNotHonored(t *testing.T) {
	for _, tc := range []struct {
		name, platform, capabilities, want string
		mode                               api.DiagnosticsMode
	}{
		{name: "fast on an older backend", platform: "ios", capabilities: `{"capabilities":["session_profiles"]}`, mode: api.DiagnosticsModeFast, want: "ignores fast mode"},
		{name: "fast on a backend without the capability route", platform: "android", mode: api.DiagnosticsModeFast, want: "may start without fast mode's shorter setup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, warnings, _ := startDiagnosticsModeSession(t, tc.capabilities, StartSessionOptions{Platform: tc.platform, DiagnosticsMode: tc.mode})

			if len(warnings) != 1 || !strings.Contains(warnings[0], tc.want) {
				t.Fatalf("warnings = %q, want one containing %q", warnings, tc.want)
			}
			if got := string(started["run_config"]); got != `{"diagnostics_mode":"`+string(tc.mode)+`"}` {
				t.Fatalf("run_config = %s, want the request sent anyway", got)
			}
		})
	}
}

func TestDiagnosticsModeIsRefusedInsideAComputer(t *testing.T) {
	err := ValidateComputerSessionStart(StartSessionOptions{Platform: "ios", DiagnosticsMode: api.DiagnosticsModeFast}, "ios", localInferenceTestComputerID)

	if err == nil || !strings.Contains(err.Error(), "diagnostics mode") {
		t.Fatalf("err = %v, want diagnostics mode refused inside a computer", err)
	}
}

func TestWebDeviceStartLeavesTheDiagnosticsModeOut(t *testing.T) {
	started, warnings, paths := startDiagnosticsModeSession(t, `{"capabilities":["diagnostics_mode"]}`, StartSessionOptions{Platform: "web", AppID: webFixtureAppID, BuildVersionID: webFixtureBuildID, DiagnosticsMode: api.DiagnosticsModeFast})

	if _, ok := started["run_config"]; ok || len(warnings) != 0 {
		t.Fatalf("web start sent run_config %s, warned %q; want neither", started["run_config"], warnings)
	}
	for _, path := range paths {
		if path == "/api/v1/backend-capabilities" {
			t.Fatalf("web start checked capabilities: %q", paths)
		}
	}
}
