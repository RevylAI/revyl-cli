package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/devicesession"
)

func TestWebStartResolvesOnlyURLBuildsAndSendsCanonicalRequest(t *testing.T) {
	for _, mode := range []string{"latest", "explicit", "url", "reused", "sign-in", "latest_bundle", "explicit_bundle"} {
		t.Run(mode, func(t *testing.T) {
			kind := "web_external"
			if strings.HasSuffix(mode, "_bundle") {
				kind = "web_bundle"
			}
			latest := strings.HasPrefix(mode, "latest")
			var sessionID string
			var resolved, created, started int
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/apps/builds/"+webFixtureBuildID {
					_ = json.NewEncoder(w).Encode(map[string]any{"id": webFixtureBuildID, "app_id": webFixtureAppID, "artifact_kind": kind})
					return
				}
				if serveWebFixtureBuild(w, r) {
					return
				}
				switch r.URL.Path {
				case "/api/v1/apps/resolve":
					resolved++
					if r.Method != http.MethodPost || r.URL.Query().Get("include_download_url") != "false" {
						t.Errorf("incorrect Web resolver request: %s %s", r.Method, r.URL.String())
					}
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
					if body["build_var_id"] != webFixtureAppID || body["build_selection"] != "latest" {
						t.Errorf("incorrect Web resolver selection: %#v", body)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"build_var_id": webFixtureAppID, "version_id": webFixtureBuildID, "platform": "web", "artifact_kind": kind, "resolution_status": "resolved"})
				case "/api/v1/apps/" + webFixtureAppID + "/builds/external":
					created++
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
					if r.Method != http.MethodPost || len(body) != 2 || body["url"] != "https://example.test:8443/private-path%2F/" || body["commit_sha"] != "abcdef1" {
						t.Errorf("incorrect URL build request: %#v", body)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"id": webFixtureBuildID, "app_id": webFixtureAppID, "artifact_kind": "web_external", "was_reused": mode == "reused"})
				case "/api/v1/telemetry/cli-traces":
					w.WriteHeader(http.StatusNoContent)
				case "/api/v1/execution/start_device":
					started++
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
					sessionID, _ = body["session_id"].(string)
					if body["app_id"] != webFixtureAppID || body["build_id"] != webFixtureBuildID || sessionID == "" || body["platform"] != "web" {
						t.Errorf("missing app/build/session binding: %#v", body)
					}
					for _, key := range []string{"url", "app_url", "project_id", "parent_session_id", "is_simulation"} {
						if _, ok := body[key]; ok {
							t.Errorf("start included forbidden %s", key)
						}
					}
					web, ok := body["web"].(map[string]any)
					if mode == "sign-in" {
						want := map[string]any{"path": "/__e2e__/login", "secret_name": "REVYL_SIGN_IN_SECRET"}
						if !ok || len(web) != 2 || !reflect.DeepEqual(web["sign_in"], want) {
							t.Errorf("web options missing project sign-in: %#v", web)
						}
					} else if !ok || len(web) != 1 || web["viewport"] == nil {
						t.Errorf("web options not viewport-only: %#v", web)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"session_id": sessionID, "workflow_run_id": startIDWorkflowRunID})
				case "/api/v1/execution/device-sessions/" + sessionID:
					_ = json.NewEncoder(w).Encode(runtimeProjectedSessionDetail(sessionID, "running"))
				case "/api/v1/execution/device-proxy/" + startIDWorkflowRunID + "/screenshot":
					w.Header().Set("X-Revyl-Screen-Token", "fixture-token")
					_, _ = w.Write(runtimeReadyFixturePNG(t))
				default:
					t.Errorf("unexpected endpoint: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(backend.Close)
			manager := devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("fixture-key", backend.URL), t.TempDir())
			server := &Server{sessionMgr: manager}
			if mode == "sign-in" {
				server.project = &config.ProjectContext{Authored: &config.AuthoredConfig{Session: &config.AuthoredSession{AuthBypass: &config.AuthoredAuthBypass{SignIn: &config.AuthoredSignIn{Path: new("/__e2e__/login"), Secret: new("REVYL_SIGN_IN_SECRET")}}}}}
			}
			input := StartDeviceSessionInput{Platform: "web", AppID: webFixtureAppID, NoOpen: true, Viewport: &api.DeviceWebViewport{Width: new(1280), Height: new(800), DeviceScaleFactor: new(1.0)}}
			if strings.HasPrefix(mode, "explicit") || mode == "sign-in" {
				input.BuildVersionID = webFixtureBuildID
			}
			if mode == "url" || mode == "reused" {
				input.URL = "https://EXAMPLE.test:8443/private-path%2F/"
				input.Commit = "abcdef1"
			}
			_, output, err := server.handleStartDeviceSession(context.Background(), nil, input)
			if err != nil || !output.Success || output.SessionID != sessionID || output.BuildID != webFixtureBuildID || started != 1 {
				t.Fatalf("start failed: %#v %v", output, err)
			}
			manager.StopIdleTimer(output.SessionIndex)
			if latest && resolved != 1 || !latest && resolved != 0 || (mode == "url" || mode == "reused") && created != 1 {
				t.Fatal("incorrect build selection path")
			}
			encoded, _ := json.Marshal(output)
			if strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "parent_session") {
				t.Fatal("start leaked URL or extra identity")
			}
			for _, step := range output.NextSteps {
				if step.Tool == "install_app" {
					t.Fatal("Web suggests phone installation")
				}
			}
		})
	}
}
