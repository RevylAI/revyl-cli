package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/ui"
)

type persistedDeviceSessionState struct {
	Active   int                      `json:"active"`
	NextIdx  int                      `json:"next_index"`
	Sessions []persistedDeviceSession `json:"sessions"`
	// StartedHere names the sessions this directory started.
	StartedHere []map[string]string `json:"started_here,omitempty"`
}

type persistedDeviceSession struct {
	Index         int           `json:"index"`
	SessionID     string        `json:"session_id"`
	WorkflowRunID string        `json:"workflow_run_id"`
	WorkerBaseURL string        `json:"worker_base_url"`
	ViewerURL     string        `json:"viewer_url"`
	Platform      string        `json:"platform"`
	StartedAt     time.Time     `json:"started_at"`
	LastActivity  time.Time     `json:"last_activity"`
	IdleTimeout   time.Duration `json:"idle_timeout"`
	DeviceModel   string        `json:"device_model,omitempty"`
	OsVersion     string        `json:"os_version,omitempty"`
}

// withWorkingDirectory switches the process working directory for one test.
func withWorkingDirectory(t *testing.T, dir string) {
	t.Helper()

	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd() error = %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir(%q) error = %v", dir, err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(oldWD)
	})
}

// writePersistedDeviceSession writes a minimal .revyl/device-sessions.json cache
// holding one session this directory started, so CLI tests can resolve it as
// the default without live backend sync.
func writePersistedDeviceSession(t *testing.T, dir, workflowRunID string) {
	t.Helper()

	now := time.Unix(1_700_000_000, 0).UTC()
	state := persistedDeviceSessionState{
		Active:  0,
		NextIdx: 1,
		Sessions: []persistedDeviceSession{
			{
				Index:         0,
				SessionID:     "sess-1",
				WorkflowRunID: workflowRunID,
				WorkerBaseURL: "https://worker.example",
				ViewerURL:     "https://app.revyl.ai/sessions/sess-1",
				Platform:      "ios",
				StartedAt:     now,
				LastActivity:  now,
				IdleTimeout:   5 * time.Minute,
			},
		},
		StartedHere: []map[string]string{{"session_id": "sess-1", "workflow_run_id": workflowRunID}},
	}

	data, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal persisted state: %v", err)
	}
	revylDir := filepath.Join(dir, ".revyl")
	if err := os.MkdirAll(revylDir, 0o755); err != nil {
		t.Fatalf("mkdir .revyl: %v", err)
	}
	if err := os.WriteFile(filepath.Join(revylDir, "device-sessions.json"), data, 0o644); err != nil {
		t.Fatalf("write device-sessions.json: %v", err)
	}
}

// newDeviceStartTestCommand builds a fresh command with just the flags that
// device start consumes, so tests can invoke the real RunE without mutating
// global Cobra state.
func newDeviceStartTestCommand(ctx context.Context) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	cmd.Flags().String("platform", "ios", "")
	cmd.Flags().Int("timeout", 300, "")
	cmd.Flags().Bool("open", false, "")
	cmd.Flags().String("app-id", "", "")
	cmd.Flags().String("build-version-id", "", "")
	cmd.Flags().String("app-url", "", "")
	cmd.Flags().String("app-link", "", "")
	cmd.Flags().StringArray("launch-var", nil, "")
	cmd.Flags().String("device-name", "", "")
	cmd.Flags().Bool("device", false, "")
	cmd.Flags().String("device-model", "", "")
	cmd.Flags().String("os-version", "", "")
	cmd.Flags().Bool("json", false, "")
	cmd.Flags().Bool("dev", false, "")
	return cmd
}

// newDeviceTargetsTestCommand builds a fresh command for exercising device
// target listing without mutating global Cobra state.
func newDeviceTargetsTestCommand(ctx context.Context) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	cmd.Flags().String("platform", "", "")
	cmd.Flags().Bool("json", false, "")
	cmd.Flags().Bool("dev", false, "")
	return cmd
}

// newDeviceInstallTestCommand builds a fresh command for exercising device install.
func newDeviceInstallTestCommand(ctx context.Context) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	cmd.Flags().String("app-id", "", "")
	cmd.Flags().String("build-version-id", "", "")
	cmd.Flags().String("app-url", "", "")
	cmd.Flags().String("bundle-id", "", "")
	cmd.Flags().Bool("json", false, "")
	registerSessionTargetFlags(cmd)
	cmd.Flags().Bool("dev", false, "")
	return cmd
}

// newDeviceDownloadFileTestCommand builds a fresh command for download-file tests.
func newDeviceDownloadFileTestCommand(ctx context.Context) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	cmd.Flags().String("url", "", "")
	cmd.Flags().String("filename", "", "")
	cmd.Flags().Bool("json", false, "")
	registerSessionTargetFlags(cmd)
	cmd.Flags().Bool("dev", false, "")
	return cmd
}

func newDeviceReportTestCommand(ctx context.Context) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	cmd.Flags().Bool("json", false, "")
	cmd.Flags().String("artifact", "", "")
	cmd.Flags().Bool("download", false, "")
	cmd.Flags().String("output", "", "")
	registerSessionTargetFlags(cmd)
	cmd.Flags().Bool("dev", false, "")
	return cmd
}

func TestDeviceStartCommand_RejectsMultipleArtifactFlags(t *testing.T) {
	cmd := newDeviceStartTestCommand(context.Background())
	if err := cmd.Flags().Set("app-id", "app-1"); err != nil {
		t.Fatalf("set app-id flag: %v", err)
	}
	if err := cmd.Flags().Set("app-url", "https://artifact.example/app.ipa"); err != nil {
		t.Fatalf("set app-url flag: %v", err)
	}

	err := deviceStartCmd.RunE(cmd, nil)
	if err == nil {
		t.Fatal("device start error = nil, want artifact conflict")
	}
	if got := err.Error(); got != "--app-url and --app-id conflict: --app-url installs the file at that URL, while --app-id installs that app's selected branch build. Pass one of them, for example 'revyl device start --app-id <value>'" {
		t.Fatalf("device start error = %q, want conflict guidance", got)
	}
}

func TestDeviceInstallCommand_RejectsWhitespaceAppURL(t *testing.T) {
	cmd := newDeviceInstallTestCommand(context.Background())
	if err := cmd.Flags().Set("app-url", "   "); err != nil {
		t.Fatalf("set app-url flag: %v", err)
	}

	err := deviceInstallCmd.RunE(cmd, nil)
	if err == nil {
		t.Fatal("device install error = nil, want required artifact selector")
	}
	if got := err.Error(); got != "--app-url, --build-version-id, or --app-id is required" {
		t.Fatalf("device install error = %q, want required artifact message", got)
	}
}

func TestDeviceInstallCommand_RejectsMultipleArtifactFlags(t *testing.T) {
	cmd := newDeviceInstallTestCommand(context.Background())
	if err := cmd.Flags().Set("app-id", "app-1"); err != nil {
		t.Fatalf("set app-id flag: %v", err)
	}
	if err := cmd.Flags().Set("app-url", "https://artifact.example/app.ipa"); err != nil {
		t.Fatalf("set app-url flag: %v", err)
	}

	err := deviceInstallCmd.RunE(cmd, nil)
	if err == nil {
		t.Fatal("device install error = nil, want artifact conflict")
	}
	if got := err.Error(); got != "provide only one of --app-id, --build-version-id, or --app-url" {
		t.Fatalf("device install error = %q, want conflict guidance", got)
	}
}

func TestDeviceDownloadFileCommand_RejectsWhitespaceURL(t *testing.T) {
	cmd := newDeviceDownloadFileTestCommand(context.Background())
	if err := cmd.Flags().Set("url", "   "); err != nil {
		t.Fatalf("set url flag: %v", err)
	}

	err := deviceDownloadFileCmd.RunE(cmd, nil)
	if err == nil {
		t.Fatal("device download-file error = nil, want required url")
	}
	if got := err.Error(); got != "--url is required" {
		t.Fatalf("device download-file error = %q, want required url message", got)
	}
}

func TestDeviceReportCommand_BoundedDetailFlagsReachBackend(t *testing.T) {
	t.Setenv("REVYL_API_KEY", "test-api-key")
	for _, summaryOnly := range []bool{false, true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("include_actions") != "false" {
				t.Error("action payloads were requested despite no-actions")
			}
			if (r.URL.Query().Get("include_steps") == "false") != summaryOnly {
				t.Error("summary selection was not applied on the backend read")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"report-1","org_id":"org-1","total_steps":120}`))
		}))
		t.Setenv("REVYL_BACKEND_URL", server.URL)
		cmd := newDeviceReportTestCommand(context.Background())
		cmd.Flags().Bool("no-actions", true, "")
		cmd.Flags().Bool("no-steps", summaryOnly, "")
		if err := cmd.Flags().Set("session-id", "sess-report"); err != nil {
			t.Fatal(err)
		}
		captureStdout(t, func() {
			if err := deviceReportCmd.RunE(cmd, nil); err != nil {
				t.Fatal(err)
			}
		})
		server.Close()
	}
}

func TestDeviceReportCommand_JSONListsStartSettingsOnlyWhenTheReportHasThem(t *testing.T) {
	t.Setenv("REVYL_API_KEY", "test-api-key")
	recordedStartSettings := `[{"kind":"font_size","key":"initial_font_size","label":"Font size","value":"2.0"},{"kind":"device_setting","key":"initial_appearance","label":"Appearance","value":"dark"}]`
	for _, tc := range []struct {
		name              string
		report            string
		wantStartSettings string
	}{
		{
			name:              "started with a text size and an appearance",
			report:            `{"id":"report-1","org_id":"org-1","launch_start_settings":` + recordedStartSettings + `}`,
			wantStartSettings: recordedStartSettings,
		},
		{
			name:   "started with no settings",
			report: `{"id":"report-1","org_id":"org-1"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.report))
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			cmd := newDeviceReportTestCommand(context.Background())
			for flag, value := range map[string]string{"session-id": "sess-report", "json": "true"} {
				if err := cmd.Flags().Set(flag, value); err != nil {
					t.Fatalf("set %s flag: %v", flag, err)
				}
			}

			output := captureStdout(t, func() {
				if err := deviceReportCmd.RunE(cmd, nil); err != nil {
					t.Fatalf("device report error = %v", err)
				}
			})

			var printed map[string]json.RawMessage
			if err := json.Unmarshal([]byte(output), &printed); err != nil {
				t.Fatalf("unmarshal output: %v\noutput=%s", err, output)
			}
			startSettings, listed := printed["launch_start_settings"]
			if tc.wantStartSettings == "" {
				if listed {
					t.Fatalf("launch_start_settings = %s, want the key omitted", startSettings)
				}
				return
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, startSettings); err != nil {
				t.Fatalf("compact launch_start_settings: %v", err)
			}
			if compact.String() != tc.wantStartSettings {
				t.Fatalf("launch_start_settings = %s, want %s", compact.String(), tc.wantStartSettings)
			}
		})
	}
}

func TestDeviceReportCommand_JSONLeavesOutArtifactLinkSignatures(t *testing.T) {
	t.Setenv("REVYL_API_KEY", "test-api-key")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "report-1",
			"org_id": "org-1",
			"total_steps": 3,
			"hardware_metrics_url": "https://bucket.example/s/hardware_metrics.json.gz?X-Amz-Credential=cred&X-Amz-Signature=sig",
			"network_requests_url": "https://bucket.example/s/network_requests.json.gz?X-Amz-Signature=sig#part",
			"perfetto_trace_url": null
		}`))
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	cmd := newDeviceReportTestCommand(context.Background())
	for flag, value := range map[string]string{"session-id": "sess-report", "json": "true"} {
		if err := cmd.Flags().Set(flag, value); err != nil {
			t.Fatalf("set %s flag: %v", flag, err)
		}
	}

	output := captureStdout(t, func() {
		if err := deviceReportCmd.RunE(cmd, nil); err != nil {
			t.Fatalf("device report error = %v", err)
		}
	})

	var printed map[string]any
	if err := json.Unmarshal([]byte(output), &printed); err != nil {
		t.Fatalf("unmarshal output: %v\noutput=%s", err, output)
	}
	if strings.Contains(output, "X-Amz-") || strings.Contains(output, "#part") {
		t.Fatalf("report output kept a link signature:\n%s", output)
	}
	if printed["hardware_metrics_url"] != "https://bucket.example/s/hardware_metrics.json.gz" ||
		printed["network_requests_url"] != "https://bucket.example/s/network_requests.json.gz" ||
		printed["perfetto_trace_url"] != nil || printed["total_steps"] != float64(3) {
		t.Fatalf("report output = %s, want the links without their queries and the rest unchanged", output)
	}
}

func TestDeviceReportCommand_ArtifactJSONOutput(t *testing.T) {
	t.Setenv("REVYL_API_KEY", "test-api-key")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/reports-v3/reports/by-session/sess-report/context" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "report-1",
			"org_id": "org-1",
			"network_requests_url": "https://artifact.example/network_requests.json.gz"
		}`))
	}))
	defer server.Close()

	t.Setenv("REVYL_BACKEND_URL", server.URL)

	cmd := newDeviceReportTestCommand(context.Background())
	if err := cmd.Flags().Set("session-id", "sess-report"); err != nil {
		t.Fatalf("set session-id flag: %v", err)
	}
	if err := cmd.Flags().Set("artifact", "network"); err != nil {
		t.Fatalf("set artifact flag: %v", err)
	}
	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatalf("set json flag: %v", err)
	}

	output := captureStdout(t, func() {
		if err := deviceReportCmd.RunE(cmd, nil); err != nil {
			t.Fatalf("device report error = %v", err)
		}
	})

	var payload map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &payload); err != nil {
		t.Fatalf("unmarshal output: %v\noutput=%s", err, output)
	}
	if payload["artifact"] != "network" {
		t.Fatalf("artifact = %q, want network", payload["artifact"])
	}
	if payload["session_id"] != "sess-report" {
		t.Fatalf("session_id = %q, want sess-report", payload["session_id"])
	}
	if payload["url"] != "https://artifact.example/network_requests.json.gz" {
		t.Fatalf("url = %q, want network artifact url", payload["url"])
	}
}

func TestDeviceReportCommand_DownloadsArtifact(t *testing.T) {
	t.Setenv("REVYL_API_KEY", "test-api-key")

	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "network_requests.json.gz")
	artifactURL := ""

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/reports-v3/reports/by-session/sess-report/context":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": "report-1",
				"org_id": "org-1",
				"network_requests_url": "` + artifactURL + `"
			}`))
		case "/artifacts/network_requests.json.gz":
			_, _ = w.Write([]byte("network-artifact-bytes"))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	artifactURL = server.URL + "/artifacts/network_requests.json.gz"

	t.Setenv("REVYL_BACKEND_URL", server.URL)

	cmd := newDeviceReportTestCommand(context.Background())
	if err := cmd.Flags().Set("session-id", "sess-report"); err != nil {
		t.Fatalf("set session-id flag: %v", err)
	}
	if err := cmd.Flags().Set("artifact", "network"); err != nil {
		t.Fatalf("set artifact flag: %v", err)
	}
	if err := cmd.Flags().Set("download", "true"); err != nil {
		t.Fatalf("set download flag: %v", err)
	}
	if err := cmd.Flags().Set("output", destPath); err != nil {
		t.Fatalf("set output flag: %v", err)
	}

	if err := deviceReportCmd.RunE(cmd, nil); err != nil {
		t.Fatalf("device report error = %v", err)
	}

	data, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("read downloaded artifact: %v", err)
	}
	if string(data) != "network-artifact-bytes" {
		t.Fatalf("downloaded artifact = %q, want network-artifact-bytes", string(data))
	}
}

func TestDeviceStartCommand_PropagatesAppURLToStartDevice(t *testing.T) {
	tmpDir := t.TempDir()
	withWorkingDirectory(t, tmpDir)
	t.Setenv("REVYL_API_KEY", "test-api-key")

	const expectedAppURL = "https://artifact.example/trimmed-app.ipa"
	const workflowRunID = "00000000-0000-0000-0000-000000000001"
	const sessionID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa01"

	var capturedStartReq struct {
		AppURL string `json:"app_url"`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/start_device":
			if err := json.NewDecoder(r.Body).Decode(&capturedStartReq); err != nil {
				t.Fatalf("decode start_device request: %v", err)
			}
			_, _ = w.Write([]byte(`{"workflow_run_id":"` + workflowRunID + `","session_id":"` + sessionID + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/streaming/worker-connection/"+workflowRunID:
			_, _ = w.Write([]byte(`{"status":"ready","workflow_run_id":"` + workflowRunID + `","worker_ws_url":"ws://` + r.Host + `/ws/stream?token=test"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/device-proxy/"+workflowRunID+"/health":
			_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)

	cmd := newDeviceStartTestCommand(context.Background())
	if err := cmd.Flags().Set("platform", "ios"); err != nil {
		t.Fatalf("set platform flag: %v", err)
	}
	if err := cmd.Flags().Set("app-url", "  "+expectedAppURL+"  "); err != nil {
		t.Fatalf("set app-url flag: %v", err)
	}
	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatalf("set json flag: %v", err)
	}

	if err := deviceStartCmd.RunE(cmd, nil); err != nil {
		t.Fatalf("device start returned error: %v", err)
	}
	if capturedStartReq.AppURL != expectedAppURL {
		t.Fatalf("start_device app_url = %q, want %q", capturedStartReq.AppURL, expectedAppURL)
	}
}

type deviceStartPostLaunchTestResult struct {
	RunErr         error
	Output         string
	CancelRequests int32
	Persisted      persistedDeviceSessionState
}

func runDeviceStartPostLaunchFailureTest(
	t *testing.T,
	useAuthBypass bool,
	cancelStatus int,
) deviceStartPostLaunchTestResult {
	t.Helper()

	tmpDir := t.TempDir()
	withWorkingDirectory(t, tmpDir)
	t.Setenv("REVYL_API_KEY", "test-api-key")
	previousAuthBypass := devAuthBypass
	devAuthBypass = nil
	t.Cleanup(func() { devAuthBypass = previousAuthBypass })

	if useAuthBypass {
		if output, err := exec.Command("git", "init", "--quiet", tmpDir).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v: %s", err, output)
		}
		revylDir := filepath.Join(tmpDir, ".revyl")
		if err := os.MkdirAll(revylDir, 0o755); err != nil {
			t.Fatalf("mkdir .revyl: %v", err)
		}
		configYAML := `project:
  id: 11111111-1111-4111-8111-111111111111
session:
  auth_bypass:
    deep_link: "revyl-test://auth?token=${REVYL_AUTH_BYPASS_TOKEN}"
`
		if err := os.WriteFile(filepath.Join(revylDir, "config.yaml"), []byte(configYAML), 0o600); err != nil {
			t.Fatalf("write config.yaml: %v", err)
		}
	}

	const workflowRunID = "00000000-0000-0000-0000-000000000009"
	const sessionID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa09"
	const userEmail = "cli-test@example.com"

	var startCalled atomic.Bool
	var cancelRequests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/entity/users/get_user_uuid":
			_, _ = w.Write([]byte(`{"user_id":"user-1","org_id":"org-1","email":"` + userEmail + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/device-sessions/active":
			if !startCalled.Load() {
				_, _ = w.Write([]byte(`{"org_id":"org-1","sessions":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"org_id":"org-1","sessions":[{"id":"` + sessionID + `","org_id":"org-1","platform":"ios","source":"cli","status":"running","user_email":"` + userEmail + `","workflow_run_id":"` + workflowRunID + `"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/start_device":
			startCalled.Store(true)
			_, _ = w.Write([]byte(`{"workflow_run_id":"` + workflowRunID + `","session_id":"` + sessionID + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/streaming/worker-connection/"+workflowRunID:
			_, _ = w.Write([]byte(`{"status":"ready","workflow_run_id":"` + workflowRunID + `","worker_ws_url":"ws://` + r.Host + `/ws/stream?token=test"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/device-proxy/"+workflowRunID+"/health":
			_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/execution/device-proxy/"+workflowRunID+"/open_url"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"success":false,"action":"open_url","error":"bad link"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/device/status/cancel/"+workflowRunID:
			cancelRequests.Add(1)
			if cancelStatus != 0 && cancelStatus != http.StatusOK {
				w.WriteHeader(cancelStatus)
				_, _ = w.Write([]byte(`{"detail":"cancel unavailable"}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"request_accepted":true,"session_settled":true,"device_released":true,"message":"cancelled","workflow_run_id":"` + workflowRunID + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)

	cmd := newDeviceStartTestCommand(context.Background())
	if err := cmd.Flags().Set("platform", "ios"); err != nil {
		t.Fatalf("set platform flag: %v", err)
	}
	if !useAuthBypass {
		if err := cmd.Flags().Set("app-link", "revyl-test://bad-link"); err != nil {
			t.Fatalf("set app-link flag: %v", err)
		}
	}
	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatalf("set json flag: %v", err)
	}

	var runErr error
	output := captureStdout(t, func() {
		runErr = deviceStartCmd.RunE(cmd, nil)
	})

	var persisted persistedDeviceSessionState
	persistedData, err := os.ReadFile(filepath.Join(tmpDir, ".revyl", "device-sessions.json"))
	if err != nil {
		t.Fatalf("read persisted sessions: %v", err)
	}
	if err := json.Unmarshal(persistedData, &persisted); err != nil {
		t.Fatalf("unmarshal persisted sessions: %v", err)
	}

	return deviceStartPostLaunchTestResult{
		RunErr:         runErr,
		Output:         output,
		CancelRequests: cancelRequests.Load(),
		Persisted:      persisted,
	}
}

func TestDeviceStartCommand_PostLaunchFailureCleansSessionAndEmitsJSONContract(t *testing.T) {
	testCases := []struct {
		name          string
		authBypass    bool
		workflowRunID string
	}{
		{name: "app link", authBypass: false, workflowRunID: "00000000-0000-0000-0000-000000000009"},
		{name: "auth bypass", authBypass: true, workflowRunID: "00000000-0000-0000-0000-000000000009"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := runDeviceStartPostLaunchFailureTest(t, tc.authBypass, http.StatusOK)
			if result.RunErr == nil || !strings.Contains(result.RunErr.Error(), "device session was stopped") {
				t.Fatalf("device start error = %v, want stopped-session failure", result.RunErr)
			}
			if result.CancelRequests != 1 {
				t.Fatalf("cancel requests = %d, want 1", result.CancelRequests)
			}
			if len(result.Persisted.Sessions) != 0 {
				t.Fatalf("persisted sessions = %+v, want none after cleanup", result.Persisted.Sessions)
			}

			var payload deviceStartPostLaunchFailure
			if err := json.Unmarshal([]byte(result.Output), &payload); err != nil {
				t.Fatalf("device start stdout is not pure JSON: %v\n%s", err, result.Output)
			}
			if payload.OK || payload.Code != "post_launch_navigation_failed" {
				t.Fatalf("unexpected failure payload: %+v", payload)
			}
			if payload.Session.SessionID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa09" || payload.Session.WorkflowRunID != tc.workflowRunID || payload.Session.Index != 0 {
				t.Fatalf("session identity = %+v, want cleanup identifiers", payload.Session)
			}
			if !payload.Cleanup.Attempted || !payload.Cleanup.Succeeded || payload.Cleanup.Action != "" {
				t.Fatalf("cleanup result = %+v, want successful cleanup", payload.Cleanup)
			}
		})
	}
}

func TestDeviceStartCommand_PostLaunchCleanupFailureReturnsSessionForRetry(t *testing.T) {
	result := runDeviceStartPostLaunchFailureTest(t, false, http.StatusServiceUnavailable)
	if result.RunErr == nil || !strings.Contains(result.RunErr.Error(), "automatic device session cleanup failed") {
		t.Fatalf("device start error = %v, want cleanup failure", result.RunErr)
	}
	for _, identifier := range []string{
		`session_id="aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa09"`,
		`workflow_run_id="00000000-0000-0000-0000-000000000009"`,
		"index=0",
	} {
		if !strings.Contains(result.RunErr.Error(), identifier) {
			t.Fatalf("device start error = %q, want %q", result.RunErr, identifier)
		}
	}
	if result.CancelRequests < 1 {
		t.Fatalf("cancel requests = %d, want at least 1", result.CancelRequests)
	}
	if len(result.Persisted.Sessions) != 1 || result.Persisted.Sessions[0].SessionID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa09" {
		t.Fatalf("persisted sessions = %+v, want failed-cleanup session retained", result.Persisted.Sessions)
	}

	var payload deviceStartPostLaunchFailure
	if err := json.Unmarshal([]byte(result.Output), &payload); err != nil {
		t.Fatalf("device start stdout is not pure JSON: %v\n%s", err, result.Output)
	}
	if payload.Cleanup.Succeeded || !payload.Cleanup.Attempted {
		t.Fatalf("cleanup result = %+v, want attempted failure", payload.Cleanup)
	}
	if payload.Cleanup.Action != "revyl device stop -s 0" {
		t.Fatalf("cleanup action = %q, want retry command", payload.Cleanup.Action)
	}
	if payload.Session.SessionID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa09" || payload.Session.WorkflowRunID == "" {
		t.Fatalf("session identity = %+v, want cleanup identifiers", payload.Session)
	}
}

func TestDeviceTargetsCommand_UsesLiveCatalogWhenAvailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/device-targets":
			_, _ = w.Write([]byte(`{"platforms":{"ios":{"default_pair":{"model":"iPhone 17 Pro Max","runtime":"iOS 26.3.1"},"available_runtimes":["iOS 26.3.1"],"available_models":["iPhone 17 Pro Max"],"compatible_runtimes":{"iPhone 17 Pro Max":["iOS 26.3.1"]}},"android":{"default_pair":{"model":"Pixel 7","runtime":"Android 14"},"available_runtimes":["Android 14"],"available_models":["Pixel 7"],"compatible_runtimes":{"Pixel 7":["Android 14"]}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)

	cmd := newDeviceTargetsTestCommand(context.Background())
	if err := cmd.Flags().Set("platform", "ios"); err != nil {
		t.Fatalf("set platform flag: %v", err)
	}
	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatalf("set json flag: %v", err)
	}

	output := captureStdout(t, func() {
		if err := deviceTargetsCmd.RunE(cmd, nil); err != nil {
			t.Fatalf("device targets returned error: %v", err)
		}
	})

	if !strings.Contains(output, "iOS 26.3.1") {
		t.Fatalf("device targets output = %q, want live runtime", output)
	}
	if strings.Contains(output, "iOS 26.2") {
		t.Fatalf("device targets output = %q, should not fall back to embedded runtime", output)
	}
}

func TestDeviceStartCommand_UsesLiveCatalogForValidation(t *testing.T) {
	tmpDir := t.TempDir()
	withWorkingDirectory(t, tmpDir)
	t.Setenv("REVYL_API_KEY", "test-api-key")

	const workflowRunID = "00000000-0000-0000-0000-000000000002"
	const sessionID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa02"
	const expectedDeviceModel = "iPhone 17 Pro Max"
	const expectedRuntime = "iOS 26.3.1"

	var capturedStartReq struct {
		DeviceModel string `json:"device_model"`
		OsVersion   string `json:"os_version"`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/device-targets":
			_, _ = w.Write([]byte(`{"platforms":{"ios":{"default_pair":{"model":"iPhone 17 Pro Max","runtime":"iOS 26.3.1"},"available_runtimes":["iOS 26.3.1"],"available_models":["iPhone 17 Pro Max"],"compatible_runtimes":{"iPhone 17 Pro Max":["iOS 26.3.1"]}},"android":{"default_pair":{"model":"Pixel 7","runtime":"Android 14"},"available_runtimes":["Android 14"],"available_models":["Pixel 7"],"compatible_runtimes":{"Pixel 7":["Android 14"]}}}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/start_device":
			if err := json.NewDecoder(r.Body).Decode(&capturedStartReq); err != nil {
				t.Fatalf("decode start_device request: %v", err)
			}
			_, _ = w.Write([]byte(`{"workflow_run_id":"` + workflowRunID + `","session_id":"` + sessionID + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/streaming/worker-connection/"+workflowRunID:
			_, _ = w.Write([]byte(`{"status":"ready","workflow_run_id":"` + workflowRunID + `","worker_ws_url":"ws://` + r.Host + `/ws/stream?token=test"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/device-proxy/"+workflowRunID+"/health":
			_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)

	cmd := newDeviceStartTestCommand(context.Background())
	if err := cmd.Flags().Set("platform", "ios"); err != nil {
		t.Fatalf("set platform flag: %v", err)
	}
	if err := cmd.Flags().Set("device-model", expectedDeviceModel); err != nil {
		t.Fatalf("set device-model flag: %v", err)
	}
	if err := cmd.Flags().Set("os-version", expectedRuntime); err != nil {
		t.Fatalf("set os-version flag: %v", err)
	}
	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatalf("set json flag: %v", err)
	}

	if err := deviceStartCmd.RunE(cmd, nil); err != nil {
		t.Fatalf("device start returned error: %v", err)
	}
	if capturedStartReq.DeviceModel != expectedDeviceModel {
		t.Fatalf("start_device device_model = %q, want %q", capturedStartReq.DeviceModel, expectedDeviceModel)
	}
	if capturedStartReq.OsVersion != expectedRuntime {
		t.Fatalf("start_device os_version = %q, want %q", capturedStartReq.OsVersion, expectedRuntime)
	}
}

func TestDeviceStartCommand_ResolvesLaunchVarsAndSendsIDs(t *testing.T) {
	tmpDir := t.TempDir()
	withWorkingDirectory(t, tmpDir)
	t.Setenv("REVYL_API_KEY", "test-api-key")

	const workflowRunID = "88888888-8888-8888-8888-888888888888"
	const sessionID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa88"

	var capturedStartReq struct {
		LaunchEnvVarIds []string `json:"launch_env_var_ids"`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/variables/org_launch_env":
			_, _ = w.Write([]byte(`{"result":[{"id":"launch-1","key":"API_URL","value":"https://staging.example"},{"id":"launch-2","key":"FEATURE_X","value":"true"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/start_device":
			if err := json.NewDecoder(r.Body).Decode(&capturedStartReq); err != nil {
				t.Fatalf("decode start_device request: %v", err)
			}
			_, _ = w.Write([]byte(`{"workflow_run_id":"` + workflowRunID + `","session_id":"` + sessionID + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/streaming/worker-connection/"+workflowRunID:
			_, _ = w.Write([]byte(`{"status":"ready","workflow_run_id":"` + workflowRunID + `","worker_ws_url":"ws://` + r.Host + `/ws/stream?token=test"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/device-proxy/"+workflowRunID+"/health":
			_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)

	cmd := newDeviceStartTestCommand(context.Background())
	if err := cmd.Flags().Set("platform", "ios"); err != nil {
		t.Fatalf("set platform flag: %v", err)
	}
	if err := cmd.Flags().Set("launch-var", "API_URL"); err != nil {
		t.Fatalf("set launch-var flag: %v", err)
	}
	if err := cmd.Flags().Set("launch-var", "launch-2"); err != nil {
		t.Fatalf("set launch-var flag by ID: %v", err)
	}
	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatalf("set json flag: %v", err)
	}

	if err := deviceStartCmd.RunE(cmd, nil); err != nil {
		t.Fatalf("device start returned error: %v", err)
	}
	if len(capturedStartReq.LaunchEnvVarIds) != 2 {
		t.Fatalf("start_device launch_env_var_ids = %v, want 2 IDs", capturedStartReq.LaunchEnvVarIds)
	}
	if capturedStartReq.LaunchEnvVarIds[0] != "launch-1" || capturedStartReq.LaunchEnvVarIds[1] != "launch-2" {
		t.Fatalf("start_device launch_env_var_ids = %v, want [launch-1 launch-2]", capturedStartReq.LaunchEnvVarIds)
	}
}

func TestDeviceInstallCommand_FailsWhenWorkerReportsFailure(t *testing.T) {
	tmpDir := t.TempDir()
	withWorkingDirectory(t, tmpDir)
	writePersistedDeviceSession(t, tmpDir, "wf-install-1")
	t.Setenv("REVYL_API_KEY", "test-api-key")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/entity/users/get_user_uuid":
			_, _ = w.Write([]byte(`{"org_id":"org-1","email":"fixture@example.test"}`))
		case r.URL.Path == "/api/v1/execution/device-sessions/active":
			_, _ = w.Write([]byte(`{"org_id":"org-1","sessions":[{"id":"sess-existing","workflow_run_id":"wf-install-1","platform":"ios","user_email":"fixture@example.test"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/device-proxy/wf-install-1/install_async":
			_, _ = w.Write([]byte(`{"install_id":"install-1","status":"accepted"}`))
		case r.URL.Path == "/api/v1/execution/device-proxy/wf-install-1/install_status/install-1":
			_, _ = w.Write([]byte(`{"install_id":"install-1","status":"failed","result":{"success":false,"action":"install","error":"install failed"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)

	cmd := newDeviceInstallTestCommand(context.Background())
	if err := cmd.Flags().Set("app-url", "https://artifact.example/app.ipa"); err != nil {
		t.Fatalf("set app-url flag: %v", err)
	}

	err := deviceInstallCmd.RunE(cmd, nil)
	if err == nil {
		t.Fatal("device install error = nil, want worker failure")
	}
	if got := err.Error(); !strings.Contains(got, "install failed") {
		t.Fatalf("device install error = %q, want worker failure", got)
	}
}

func TestDeviceDownloadFileCommand_FailsWhenWorkerReportsFailure(t *testing.T) {
	tmpDir := t.TempDir()
	withWorkingDirectory(t, tmpDir)
	writePersistedDeviceSession(t, tmpDir, "wf-download-1")
	t.Setenv("REVYL_API_KEY", "test-api-key")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/entity/users/get_user_uuid":
			_, _ = w.Write([]byte(`{"org_id":"org-1","email":"fixture@example.test"}`))
		case r.URL.Path == "/api/v1/execution/device-sessions/active":
			_, _ = w.Write([]byte(`{"org_id":"org-1","sessions":[{"id":"sess-existing","workflow_run_id":"wf-download-1","platform":"ios","user_email":"fixture@example.test"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/device-proxy/wf-download-1/download_file":
			_, _ = w.Write([]byte(`{"success":false,"action":"download_file","error":"download failed"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)

	cmd := newDeviceDownloadFileTestCommand(context.Background())
	if err := cmd.Flags().Set("url", "https://example.com/file.pdf"); err != nil {
		t.Fatalf("set url flag: %v", err)
	}

	err := deviceDownloadFileCmd.RunE(cmd, nil)
	if err == nil {
		t.Fatal("device download-file error = nil, want worker failure")
	}
	if got := err.Error(); !strings.Contains(got, "download failed") {
		t.Fatalf("device download-file error = %q, want worker failure", got)
	}
}

func TestDeviceInstallCommand_HumanOutputOmitsArtifactURLUnlessDebug(t *testing.T) {
	const signedURL = "https://artifact.example/app.ipa?X-Amz-Signature=fixture-signature"
	tests := []struct {
		name       string
		jsonOutput bool
		debug      bool
	}{
		{name: "human"},
		{name: "human debug", debug: true},
		{name: "json", jsonOutput: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			withWorkingDirectory(t, tmpDir)
			writePersistedDeviceSession(t, tmpDir, "wf-install-ok")
			t.Setenv("REVYL_API_KEY", "test-api-key")
			ui.SetDebugMode(tt.debug)
			t.Cleanup(func() { ui.SetDebugMode(false) })

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/api/v1/entity/users/get_user_uuid":
					_, _ = w.Write([]byte(`{"org_id":"org-1","email":"fixture@example.test"}`))
				case r.URL.Path == "/api/v1/execution/device-sessions/active":
					_, _ = w.Write([]byte(`{"org_id":"org-1","sessions":[{"id":"sess-existing","workflow_run_id":"wf-install-ok","platform":"ios","user_email":"fixture@example.test"}]}`))
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/device-proxy/wf-install-ok/install_async":
					_, _ = w.Write([]byte(`{"install_id":"install-1","status":"accepted"}`))
				case r.URL.Path == "/api/v1/execution/device-proxy/wf-install-ok/install_status/install-1":
					_, _ = w.Write([]byte(`{"install_id":"install-1","status":"completed","result":{"success":true,"action":"install","bundle_id":"com.example.app"}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)

			cmd := newDeviceInstallTestCommand(context.Background())
			if err := cmd.Flags().Set("app-url", signedURL); err != nil {
				t.Fatalf("set app-url flag: %v", err)
			}
			if err := cmd.Flags().Set("json", strconv.FormatBool(tt.jsonOutput)); err != nil {
				t.Fatalf("set json flag: %v", err)
			}
			stdout, stderr := captureStdoutAndStderrSeparate(t, func() {
				if err := deviceInstallCmd.RunE(cmd, nil); err != nil {
					t.Fatalf("device install: %v", err)
				}
			})

			if tt.jsonOutput {
				assertJSONString(t, parseJSON(t, stdout), "app_url", signedURL)
				return
			}
			if !strings.Contains(stderr, "Installed com.example.app from --app-url") {
				t.Fatalf("human output lost the install summary: %q", stderr)
			}
			if got := strings.Contains(stdout+stderr, "X-Amz-Signature"); got != tt.debug {
				t.Fatalf("artifact URL shown = %t, want %t (debug); output %q", got, tt.debug, stdout+stderr)
			}
		})
	}
}

func TestDeviceStartCommand_JSONReportsTheDeviceRevylChose(t *testing.T) {
	tmpDir := t.TempDir()
	withWorkingDirectory(t, tmpDir)
	t.Setenv("REVYL_API_KEY", "test-api-key")

	const workflowRunID = "00000000-0000-0000-0000-000000000011"
	const sessionID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa11"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/start_device":
			_, _ = w.Write([]byte(`{"workflow_run_id":"` + workflowRunID + `","session_id":"` + sessionID + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/streaming/worker-connection/"+workflowRunID:
			_, _ = w.Write([]byte(`{"status":"ready","workflow_run_id":"` + workflowRunID + `","worker_ws_url":"ws://` + r.Host + `/ws/stream?token=test"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/device-proxy/"+workflowRunID+"/health":
			_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/device-sessions/"+sessionID:
			_, _ = w.Write([]byte(`{"id":"` + sessionID + `","org_id":"org-1","platform":"android","status":"running","device_model":"Pixel 7","os_version":"Android 14","workflow_run_id":"` + workflowRunID + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)

	cmd := newDeviceStartTestCommand(context.Background())
	for name, value := range map[string]string{"platform": "android", "app-url": "https://artifact.example/app.apk", "json": "true"} {
		if err := cmd.Flags().Set(name, value); err != nil {
			t.Fatalf("set %s flag: %v", name, err)
		}
	}

	var runErr error
	output := captureStdout(t, func() { runErr = deviceStartCmd.RunE(cmd, nil) })

	if runErr != nil {
		t.Fatalf("device start returned error: %v", runErr)
	}
	var started struct {
		DeviceModel string `json:"device_model"`
		OsVersion   string `json:"os_version"`
	}
	if err := json.Unmarshal([]byte(output), &started); err != nil {
		t.Fatalf("device start stdout %q is not JSON: %v", output, err)
	}
	if started.DeviceModel != "Pixel 7" || started.OsVersion != "Android 14" {
		t.Fatalf("device start reported %q on %q, want Revyl's default Pixel 7 on Android 14", started.DeviceModel, started.OsVersion)
	}
}
