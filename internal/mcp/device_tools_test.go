package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
)

func TestResolveCoords_Validation(t *testing.T) {
	mgr := seededManager(nil, "", 0, make(map[int]*devicesession.DeviceSession))
	mgr.SeedSessionsForTest(mgr.ActiveIndex(), map[int]*devicesession.DeviceSession{0: {
		Index: 0, SessionID: "test", Platform: "android",
		IdleTimeout: 5 * time.Minute, StartedAt: time.Now(), LastActivity: time.Now(),
	}})
	srv := &Server{
		sessionMgr: mgr,
	}

	intPtr := func(v int) *int { return &v }

	tests := []struct {
		name    string
		target  string
		x       *int
		y       *int
		wantErr string
		wantX   int
		wantY   int
	}{
		{
			name:    "both target and x+y returns error",
			target:  "Sign In button",
			x:       intPtr(100),
			y:       intPtr(200),
			wantErr: "provide either target OR x+y, not both",
		},
		{
			name:    "neither target nor x+y returns error",
			target:  "",
			x:       nil,
			y:       nil,
			wantErr: "provide target (element description) or x+y (device coordinates)",
		},
		{
			name:    "only x without y returns error",
			target:  "",
			x:       intPtr(100),
			y:       nil,
			wantErr: "provide target (element description) or x+y (device coordinates)",
		},
		{
			name:    "only y without x returns error",
			target:  "",
			x:       nil,
			y:       intPtr(200),
			wantErr: "provide target (element description) or x+y (device coordinates)",
		},
		{
			name:   "raw coords pass through",
			target: "",
			x:      intPtr(500),
			y:      intPtr(700),
			wantX:  500,
			wantY:  700,
		},
		{
			name:   "zero coords are valid raw coords",
			target: "",
			x:      intPtr(0),
			y:      intPtr(0),
			wantX:  0,
			wantY:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rc, err := srv.resolveCoords(context.Background(), tt.target, tt.x, tt.y, nil, "")

			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error %q, got nil", tt.wantErr)
				}
				if err.Error() != tt.wantErr {
					t.Fatalf("expected error %q, got %q", tt.wantErr, err.Error())
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if rc.X != tt.wantX {
				t.Errorf("x = %d, want %d", rc.X, tt.wantX)
			}
			if rc.Y != tt.wantY {
				t.Errorf("y = %d, want %d", rc.Y, tt.wantY)
			}
		})
	}
}

func TestMaskEnv(t *testing.T) {
	const key = "REVYL_TEST_MASK_ENV"

	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset env: %v", err)
	}
	if got := maskEnv(key); got != "(not set)" {
		t.Fatalf("maskEnv unset = %q, want %q", got, "(not set)")
	}

	secret := "sk_live_1234567890abcdef"
	t.Setenv(key, secret)
	got := maskEnv(key)
	if got != "(set)" {
		t.Fatalf("maskEnv set = %q, want %q", got, "(set)")
	}
	if strings.Contains(got, "1234") || strings.Contains(got, "abcd") || strings.Contains(got, secret) {
		t.Fatalf("maskEnv leaked secret content: %q", got)
	}
}

func TestHandleDeviceNavigatePreservesURLAndSurfacesWorkerFailure(t *testing.T) {
	const deepLink = "bug-bazaar://auth?token=long-value&user_id=123"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/execution/device-proxy/wf-1/open_url" {
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode navigate body: %v", err)
		}
		if body["url"] != deepLink {
			t.Fatalf("navigate URL = %q, want %q", body["url"], deepLink)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":false,"action":"open_url","error":"device rejected deep link"}`))
	}))
	defer server.Close()

	mgr := seededManager(api.NewClientWithBaseURL("test-api-key", server.URL), "", 0, map[int]*devicesession.DeviceSession{
		0: {
			Index:         0,
			SessionID:     "session-1",
			WorkflowRunID: "wf-1",
			Platform:      "android",
		},
	})
	srv := &Server{sessionMgr: mgr}

	_, output, err := srv.handleDeviceNavigate(
		context.Background(),
		nil,
		DeviceNavigateInput{URL: deepLink},
	)
	if err != nil {
		t.Fatalf("handleDeviceNavigate returned error: %v", err)
	}
	if output.Success {
		t.Fatal("navigate success = true, want false")
	}
	if output.URL != deepLink {
		t.Fatalf("output URL = %q, want %q", output.URL, deepLink)
	}
	if output.Error != "device rejected deep link" {
		t.Fatalf("navigate error = %q, want worker failure", output.Error)
	}
}

func TestResolveCoords_TargetRequiresSession(t *testing.T) {
	srv := &Server{
		sessionMgr: seededManager(nil, "", -1, make(map[int]*devicesession.DeviceSession)),
	}

	_, err := srv.resolveCoords(context.Background(), "Sign In button", nil, nil, nil, "")
	if err == nil {
		t.Fatal("expected error when using target without active session")
	}
	if got := err.Error(); got == "" {
		t.Fatal("error message should not be empty")
	}
}

func newSessionSyncTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/entity/users/get_user_uuid":
			_, _ = w.Write([]byte(`{"user_id":"user-1","org_id":"org-1","email":"test@example.com","concurrency_limit":1}`))
		case r.URL.Path == "/api/v1/execution/device-sessions/active":
			if got := r.URL.Query().Get("org_id"); got != "org-1" {
				t.Errorf("expected org_id=org-1, got %q", got)
			}
			_, _ = w.Write([]byte(`{
				"org_id":"org-1",
				"sessions":[
					{
						"id":"sess-1",
						"org_id":"org-1",
						"platform":"ios",
						"source":"cli",
						"status":"running",
						"workflow_run_id":"55555555-5555-5555-5555-555555555555",
						"whep_url":"https://stream.revyl.ai/whep/55555555-5555-5555-5555-555555555555",
						"user_email":"test@example.com",
						"created_at":"2026-02-19T00:00:00Z",
						"started_at":"2026-02-19T00:00:00Z"
					}
				]
			}`))
		case r.URL.Path == "/api/v1/execution/streaming/worker-connection/55555555-5555-5555-5555-555555555555":
			_, _ = w.Write([]byte(fmt.Sprintf(`{"status":"ready","workflow_run_id":"55555555-5555-5555-5555-555555555555","worker_ws_url":"ws://%s/ws/stream?token=test"}`, r.Host)))
		case r.URL.Path == "/api/v1/execution/device-proxy/55555555-5555-5555-5555-555555555555/health":
			_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestHandleStopDeviceSession_RefusesAnIndexForASessionNotStartedHere(t *testing.T) {
	apiServer := newSessionSyncTestServer(t)
	defer apiServer.Close()
	mgr := devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("test-api-key", apiServer.URL), t.TempDir())
	srv := &Server{sessionMgr: mgr}
	index := 0

	_, output, err := srv.handleStopDeviceSession(context.Background(), nil, StopDeviceSessionInput{SessionIndex: &index})

	if err != nil {
		t.Fatalf("handleStopDeviceSession(index) error = %v", err)
	}
	if output.Success || !strings.Contains(output.Error, "stop it with session_id sess-1") {
		t.Fatalf("handleStopDeviceSession(index) = %+v, want a refusal that names the session_id", output)
	}
}

func TestHandleStopDeviceSession_AllHydratesFromBackend(t *testing.T) {
	var cancelCalls atomic.Int32
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/entity/users/get_user_uuid":
			_, _ = w.Write([]byte(`{"user_id":"user-1","org_id":"org-1","email":"test@example.com","concurrency_limit":1}`))
		case r.URL.Path == "/api/v1/execution/device-sessions/active":
			_, _ = w.Write([]byte(`{
				"org_id":"org-1",
				"sessions":[
					{
						"id":"sess-1",
						"org_id":"org-1",
						"platform":"ios",
						"source":"cli",
						"status":"running",
						"workflow_run_id":"55555555-5555-5555-5555-555555555555",
						"whep_url":"https://stream.revyl.ai/whep/55555555-5555-5555-5555-555555555555",
						"user_email":"test@example.com",
						"created_at":"2026-02-19T00:00:00Z",
						"started_at":"2026-02-19T00:00:00Z"
					}
				]
			}`))
		case r.URL.Path == "/api/v1/execution/streaming/worker-connection/55555555-5555-5555-5555-555555555555":
			_, _ = w.Write([]byte(fmt.Sprintf(`{"status":"ready","workflow_run_id":"55555555-5555-5555-5555-555555555555","worker_ws_url":"ws://%s/ws/stream?token=test"}`, r.Host)))
		case r.URL.Path == "/api/v1/execution/device-proxy/55555555-5555-5555-5555-555555555555/health":
			_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
		case r.URL.Path == "/api/v1/execution/device/status/cancel/55555555-5555-5555-5555-555555555555":
			cancelCalls.Add(1)
			_, _ = w.Write([]byte(`{"success":true,"request_accepted":true,"session_settled":true,"device_released":true,"message":"cancelled","workflow_run_id":"55555555-5555-5555-5555-555555555555"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".revyl"), 0o700); err != nil {
		t.Fatal(err)
	}
	startedHere := `{"active":-1,"next_index":0,"sessions":[],"started_here":[{"session_id":"sess-1"}]}`
	if err := os.WriteFile(filepath.Join(dir, ".revyl", "device-sessions.json"), []byte(startedHere), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr := devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("test-api-key", apiServer.URL), dir)
	srv := &Server{sessionMgr: mgr}

	_, output, err := srv.handleStopDeviceSession(context.Background(), nil, StopDeviceSessionInput{All: true})
	if err != nil {
		t.Fatalf("handleStopDeviceSession(all) error = %v", err)
	}
	if !output.Success {
		t.Fatalf("handleStopDeviceSession(all) success = false, error = %q", output.Error)
	}
	if cancelCalls.Load() != 1 {
		t.Fatalf("cancel calls = %d, want 1 after hydrating an empty in-memory map", cancelCalls.Load())
	}
	if mgr.SessionCount() != 0 {
		t.Fatalf("session count after stop-all = %d, want 0", mgr.SessionCount())
	}
}

func TestHandleListDeviceSessions_SyncsFromBackend(t *testing.T) {
	apiServer := newSessionSyncTestServer(t)
	defer apiServer.Close()

	mgr := devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("test-api-key", apiServer.URL), t.TempDir())
	srv := &Server{sessionMgr: mgr}

	_, output, err := srv.handleListDeviceSessions(context.Background(), nil, ListDeviceSessionsInput{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(output.Sessions) != 1 {
		t.Fatalf("expected 1 session after sync, got %d", len(output.Sessions))
	}
	if output.ActiveIndex != 0 {
		t.Fatalf("expected active index 0, got %d", output.ActiveIndex)
	}
	if output.Sessions[0].Platform != "ios" {
		t.Fatalf("expected ios platform, got %q", output.Sessions[0].Platform)
	}
	if output.Sessions[0].WhepURL != "https://stream.revyl.ai/whep/55555555-5555-5555-5555-555555555555" {
		t.Fatalf("expected whep URL to be synced, got %q", output.Sessions[0].WhepURL)
	}
}

func TestHandleListDeviceSessions_FallsBackToPersistedCache(t *testing.T) {
	tmpDir := t.TempDir()
	now := time.Now()
	type persistedSessionRef struct {
		SessionID     string `json:"session_id,omitempty"`
		WorkflowRunID string `json:"workflow_run_id,omitempty"`
	}
	state := struct {
		Active   int                            `json:"active"`
		NextIdx  int                            `json:"next_index"`
		Selected *persistedSessionRef           `json:"selected,omitempty"`
		Sessions []*devicesession.DeviceSession `json:"sessions"`
	}{
		Active:   0,
		NextIdx:  1,
		Selected: &persistedSessionRef{SessionID: "persisted-sess-1", WorkflowRunID: "wf-persisted"},
		Sessions: []*devicesession.DeviceSession{
			{
				Index:         0,
				SessionID:     "persisted-sess-1",
				WorkflowRunID: "wf-persisted",
				WorkerBaseURL: "http://localhost:1234",
				ViewerURL:     "https://app.revyl.ai/sessions/persisted-sess-1",
				Platform:      "android",
				StartedAt:     now,
				LastActivity:  now,
				IdleTimeout:   5 * time.Minute,
			},
		},
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal persisted state: %v", err)
	}
	revylDir := filepath.Join(tmpDir, ".revyl")
	if mkErr := os.MkdirAll(revylDir, 0o755); mkErr != nil {
		t.Fatalf("mkdir .revyl: %v", mkErr)
	}
	if writeErr := os.WriteFile(filepath.Join(revylDir, "device-sessions.json"), data, 0o644); writeErr != nil {
		t.Fatalf("write persisted session file: %v", writeErr)
	}

	mgr := devicesession.NewDeviceSessionManager(nil, tmpDir)
	srv := &Server{sessionMgr: mgr}

	_, output, callErr := srv.handleListDeviceSessions(context.Background(), nil, ListDeviceSessionsInput{})
	if callErr != nil {
		t.Fatalf("unexpected error: %v", callErr)
	}
	if len(output.Sessions) != 1 {
		t.Fatalf("expected 1 cached session, got %d", len(output.Sessions))
	}
	if output.Sessions[0].Platform != "android" {
		t.Fatalf("expected android platform from cache, got %q", output.Sessions[0].Platform)
	}
}

func TestHandleGetSessionInfo_SyncsBeforeResolve(t *testing.T) {
	apiServer := newSessionSyncTestServer(t)
	defer apiServer.Close()

	mgr := devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("test-api-key", apiServer.URL), t.TempDir())
	srv := &Server{sessionMgr: mgr}

	_, output, err := srv.handleGetSessionInfo(context.Background(), nil, GetSessionInfoInput{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !output.Active {
		t.Fatalf("expected active=true after sync")
	}
	if output.Platform != "ios" {
		t.Fatalf("expected ios platform, got %q", output.Platform)
	}
	if output.TotalSessions != 1 {
		t.Fatalf("expected total_sessions=1, got %d", output.TotalSessions)
	}
	if output.WhepURL != "https://stream.revyl.ai/whep/55555555-5555-5555-5555-555555555555" {
		t.Fatalf("expected whep URL to be present, got %q", output.WhepURL)
	}
}

func TestHandleGetSessionInfo_NoSessionAfterSyncFallback(t *testing.T) {
	mgr := devicesession.NewDeviceSessionManager(nil, t.TempDir())
	srv := &Server{sessionMgr: mgr}

	_, output, err := srv.handleGetSessionInfo(context.Background(), nil, GetSessionInfoInput{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if output.Active {
		t.Fatalf("expected active=false when no session exists")
	}
	if output.TotalSessions != 0 {
		t.Fatalf("expected total_sessions=0, got %d", output.TotalSessions)
	}
	if len(output.NextSteps) == 0 || output.NextSteps[0].Tool != "start_device_session" {
		t.Fatalf("expected next step to start a device session, got %+v", output.NextSteps)
	}
}

func TestHandleDeviceDoctor_IncludesMCPRuntimeChecks(t *testing.T) {
	apiServer := newSessionSyncTestServer(t)
	defer apiServer.Close()

	srv := &Server{
		apiClient:  api.NewClientWithBaseURL("test-api-key", apiServer.URL),
		sessionMgr: devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("test-api-key", apiServer.URL), t.TempDir()),
		version:    "dev",
		devMode:    true,
		workDir:    t.TempDir(),
	}

	_, output, err := srv.handleDeviceDoctor(context.Background(), nil, DeviceDoctorInput{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	seen := map[string]bool{}
	for _, check := range output.Checks {
		seen[check.Name] = true
	}

	for _, required := range []string{"mcp_dev_mode", "mcp_backend_url", "mcp_workdir", "mcp_binary"} {
		if !seen[required] {
			t.Fatalf("missing diagnostic check %q", required)
		}
	}
}

func TestDevLoopActionGuard_DoesNotGateActionsWhenActive(t *testing.T) {
	now := time.Now()
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/execution/device-proxy/wf-1/tap_target":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"found":true,"x":120,"y":240,"latency_ms":42.5}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	mgr := seededManager(api.NewClientWithBaseURL("test-api-key", apiServer.URL), "", 0, map[int]*devicesession.DeviceSession{
		0: {
			Index:         0,
			SessionID:     "sess-1",
			WorkflowRunID: "wf-1",
			WorkerBaseURL: "https://worker.example",
			Platform:      "ios",
			StartedAt:     now,
			LastActivity:  now,
			IdleTimeout:   5 * time.Minute,
		},
	})
	srv := &Server{sessionMgr: mgr}

	_, output, err := srv.handleDeviceTap(context.Background(), nil, DeviceTapInput{Target: "Continue button"})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if !output.Success {
		t.Fatalf("expected tap success without preflight checks, got: %+v", output)
	}
}

func TestHandleDeviceTap_CoordinatesUseTapEndpoint(t *testing.T) {
	now := time.Now()
	var sawTap bool
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/execution/device-proxy/wf-coords/tap":
			sawTap = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/v1/execution/device-proxy/wf-coords/tap_target":
			t.Fatalf("coordinate tap should not call tap_target")
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	mgr := seededManager(api.NewClientWithBaseURL("test-api-key", apiServer.URL), "", 0, map[int]*devicesession.DeviceSession{
		0: {
			Index:         0,
			SessionID:     "sess-coords",
			WorkflowRunID: "wf-coords",
			WorkerBaseURL: "https://worker.example",
			Platform:      "ios",
			StartedAt:     now,
			LastActivity:  now,
			IdleTimeout:   5 * time.Minute,
		},
	})
	srv := &Server{sessionMgr: mgr}
	x, y := 120, 240

	_, output, err := srv.handleDeviceTap(context.Background(), nil, DeviceTapInput{X: &x, Y: &y})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if !output.Success {
		t.Fatalf("expected coordinate tap success, got: %+v", output)
	}
	if output.X != 120 || output.Y != 240 {
		t.Fatalf("coords = (%d, %d), want (120, 240)", output.X, output.Y)
	}
	if !sawTap {
		t.Fatal("expected /tap endpoint to be called")
	}
}

func TestDevLoopActionGuard_InactiveDevLoopDoesNotGateActions(t *testing.T) {
	now := time.Now()
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/execution/device-proxy/wf-3/tap_target":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"found":true,"x":120,"y":240,"latency_ms":42.5}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	mgr := seededManager(api.NewClientWithBaseURL("test-api-key", apiServer.URL), "", 0, map[int]*devicesession.DeviceSession{
		0: {
			Index:         0,
			SessionID:     "sess-3",
			WorkflowRunID: "wf-3",
			WorkerBaseURL: "https://worker.example",
			Platform:      "ios",
			StartedAt:     now,
			LastActivity:  now,
			IdleTimeout:   5 * time.Minute,
		},
	})
	srv := &Server{sessionMgr: mgr}

	_, output, err := srv.handleDeviceTap(context.Background(), nil, DeviceTapInput{Target: "Continue button"})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if !output.Success {
		t.Fatalf("expected tap success outside dev-loop strict mode, got: %+v", output)
	}
}

func TestInputValidation_StartDeviceSession(t *testing.T) {
	srv := &Server{
		sessionMgr: seededManager(nil, "", 0, nil),
	}

	tests := []struct {
		name      string
		input     StartDeviceSessionInput
		wantError string
	}{
		{
			name:      "empty platform",
			input:     StartDeviceSessionInput{Platform: ""},
			wantError: "platform is required (ios, android, or web)",
		},
		{
			name:      "invalid platform",
			input:     StartDeviceSessionInput{Platform: "desktop"},
			wantError: "platform must be 'ios', 'android', or 'web'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, output, err := srv.handleStartDeviceSession(context.Background(), nil, tt.input)
			if err != nil {
				t.Fatalf("unexpected Go error: %v", err)
			}
			if output.Success {
				t.Fatal("expected Success=false")
			}
			if output.Error != tt.wantError {
				t.Errorf("error = %q, want %q", output.Error, tt.wantError)
			}
		})
	}
}

func TestStartDeviceSessionBrowserPolicy(t *testing.T) {
	const workflowID = "00000000-0000-0000-0000-000000000003"
	const sessionID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa03"
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/execution/start_device":
			_, _ = fmt.Fprintf(w, `{"workflow_run_id":%q,"session_id":%q}`, workflowID, sessionID)
		case "/api/v1/execution/streaming/worker-connection/" + workflowID:
			_, _ = fmt.Fprintf(w, `{"status":"ready","workflow_run_id":%q,"worker_ws_url":%q}`, workflowID, "ws://"+r.Host+"/ws/stream")
		case "/api/v1/execution/device-proxy/" + workflowID + "/health":
			_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
		case "/api/v1/execution/device-sessions/" + sessionID:
			_, _ = fmt.Fprintf(w, `{"id":%q,"org_id":"org-1","platform":"android","status":"running","device_model":"Pixel 7","os_version":"Android 14"}`, sessionID)
		case "/api/v1/telemetry/cli-traces":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected API call: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()
	previous := openDeviceSessionBrowser
	t.Cleanup(func() { openDeviceSessionBrowser = previous })
	for _, tc := range []struct {
		name      string
		workspace bool
		noOpen    bool
		wantOpens int
	}{
		{"default opens browser", false, false, 1},
		{"explicit opt out", false, true, 0},
		{"workspace suppresses default", true, false, 0},
		{"workspace with opt out", true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opened []string
			openDeviceSessionBrowser = func(url string) error {
				opened = append(opened, url)
				return nil
			}
			mgr := devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("test-key", apiServer.URL), t.TempDir())
			t.Cleanup(func() {
				mgr.StopIdleTimersForTest()
			})
			server := &Server{sessionMgr: mgr, experimentalWorkspace: tc.workspace}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, result, err := server.handleStartDeviceSession(ctx, nil, StartDeviceSessionInput{
				Platform: "android", NoOpen: tc.noOpen, DisableInheritedLaunchVars: true,
			})
			if err != nil || !result.Success || result.SessionID != sessionID || result.DeviceModel != "Pixel 7" || result.OsVersion != "Android 14" {
				t.Fatalf("start result = %+v, %v; want session %s on Revyl's default Pixel 7 with Android 14", result, err, sessionID)
			}
			if len(opened) != tc.wantOpens {
				t.Fatalf("opened %d browsers, want %d", len(opened), tc.wantOpens)
			}
		})
	}
}

func TestStartDeviceSessionSendsLaunchEnv(t *testing.T) {
	const workflowID = "00000000-0000-0000-0000-000000000004"
	const sessionID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa04"
	var sentEnv map[string]string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/execution/start_device":
			var body struct {
				EnvVars map[string]string `json:"env_vars"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode start_device body: %v", err)
			}
			sentEnv = body.EnvVars
			_, _ = fmt.Fprintf(w, `{"workflow_run_id":%q,"session_id":%q}`, workflowID, sessionID)
		case "/api/v1/execution/streaming/worker-connection/" + workflowID:
			_, _ = fmt.Fprintf(w, `{"status":"ready","workflow_run_id":%q,"worker_ws_url":%q}`, workflowID, "ws://"+r.Host+"/ws/stream")
		case "/api/v1/execution/device-proxy/" + workflowID + "/health":
			_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
		case "/api/v1/execution/device-sessions/" + sessionID:
			_, _ = fmt.Fprintf(w, `{"id":%q,"org_id":"org-1","platform":"android","status":"running","device_model":"Pixel 7","os_version":"Android 14"}`, sessionID)
		case "/api/v1/telemetry/cli-traces":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected API call: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()
	mgr := devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("test-key", apiServer.URL), t.TempDir())
	t.Cleanup(func() {
		mgr.StopIdleTimersForTest()
	})
	server := &Server{sessionMgr: mgr}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	want := map[string]string{"API_URL": "https://staging.example.com", "hp-skip-onboarding": "true"}
	_, result, err := server.handleStartDeviceSession(ctx, nil, StartDeviceSessionInput{
		Platform: "android", NoOpen: true, DisableInheritedLaunchVars: true, LaunchEnv: want,
	})
	if err != nil || !result.Success {
		t.Fatalf("start result = %+v, %v", result, err)
	}
	if !maps.Equal(sentEnv, want) {
		t.Fatalf("start_device env_vars = %v, want %v", sentEnv, want)
	}
}

func TestStartDeviceSessionSendsTheRequestedDeviceModelAndOSVersion(t *testing.T) {
	const workflowID = "00000000-0000-0000-0000-000000000005"
	const sessionID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa05"
	const catalog = `{"platforms":{"ios":{"default_pair":{"model":"iPhone 16","runtime":"iOS 26.5"},"available_runtimes":["iOS 26.5","iOS 27.0"],"available_models":["iPhone 16","iPhone Air"],"compatible_runtimes":{"iPhone 16":["iOS 26.5","iOS 27.0"],"iPhone Air":["iOS 27.0"]}}}}`
	for _, tc := range []struct {
		name          string
		input         StartDeviceSessionInput
		wantModel     string
		wantOSVersion string
		wantWarnings  []string
		wantError     string
	}{
		{name: "explicit pair", input: StartDeviceSessionInput{DeviceModel: "iPhone 16", OsVersion: "iOS 26.5"}, wantModel: "iPhone 16", wantOSVersion: "iOS 26.5"},
		{
			name:  "model alone takes its newest runtime",
			input: StartDeviceSessionInput{DeviceModel: "iPhone 16"}, wantModel: "iPhone 16", wantOSVersion: "iOS 27.0",
			wantWarnings: []string{`Using iOS 27.0 for device_model "iPhone 16" (the newest runtime it supports); pass os_version to choose another.`},
		},
		{name: "os version without a model", input: StartDeviceSessionInput{OsVersion: "iOS 27.0"}, wantError: "os_version needs device_model"},
		{name: "incompatible pair", input: StartDeviceSessionInput{DeviceModel: "iPhone Air", OsVersion: "iOS 26.5"}, wantError: `incompatible ios target "iPhone Air" / "iOS 26.5"`},
		{name: "unknown model", input: StartDeviceSessionInput{DeviceModel: "iPhone 99"}, wantError: `unsupported ios device model "iPhone 99"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var started []api.StartDeviceRequest
			apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/execution/device-targets":
					_, _ = w.Write([]byte(catalog))
				case "/api/v1/execution/start_device":
					var body api.StartDeviceRequest
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode start_device body: %v", err)
					}
					started = append(started, body)
					_, _ = fmt.Fprintf(w, `{"workflow_run_id":%q,"session_id":%q}`, workflowID, sessionID)
				case "/api/v1/execution/streaming/worker-connection/" + workflowID:
					_, _ = fmt.Fprintf(w, `{"status":"ready","workflow_run_id":%q,"worker_ws_url":%q}`, workflowID, "ws://"+r.Host+"/ws/stream")
				case "/api/v1/execution/device-proxy/" + workflowID + "/health":
					_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
				case "/api/v1/telemetry/cli-traces":
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected API call: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer apiServer.Close()
			mgr := devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("test-key", apiServer.URL), t.TempDir())
			t.Cleanup(func() {
				mgr.StopIdleTimersForTest()
			})
			server := &Server{sessionMgr: mgr}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			input := tc.input
			input.Platform, input.NoOpen, input.DisableInheritedLaunchVars = "ios", true, true

			_, result, err := server.handleStartDeviceSession(ctx, nil, input)

			if err != nil {
				t.Fatalf("unexpected Go error: %v", err)
			}
			if tc.wantError != "" {
				if result.Success || !strings.Contains(result.Error, tc.wantError) || len(started) != 0 {
					t.Fatalf("result = %+v after %d starts, want refusal containing %q and no start", result, len(started), tc.wantError)
				}
				return
			}
			if !result.Success || len(started) != 1 {
				t.Fatalf("result = %+v after %d starts, want one successful start", result, len(started))
			}
			if started[0].DeviceModel != tc.wantModel || started[0].OsVersion != tc.wantOSVersion {
				t.Fatalf("start_device = %q on %q, want %q on %q", started[0].DeviceModel, started[0].OsVersion, tc.wantModel, tc.wantOSVersion)
			}
			if !slices.Equal(result.Warnings, tc.wantWarnings) {
				t.Fatalf("warnings = %q, want %q", result.Warnings, tc.wantWarnings)
			}
		})
	}
}

func TestInputValidation_StartDeviceSession_RejectsConflictingArtifactInputs(t *testing.T) {
	srv := &Server{
		sessionMgr: seededManager(nil, "", 0, nil),
	}

	_, output, err := srv.handleStartDeviceSession(context.Background(), nil, StartDeviceSessionInput{
		Platform: "ios",
		AppID:    "app-1",
		AppURL:   "https://artifact.example/app.ipa",
	})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if output.Success {
		t.Fatal("expected Success=false for conflicting artifact inputs")
	}
	if got := output.Error; got != "provide only one of app_id, build_version_id, or app_url" {
		t.Fatalf("error = %q, want artifact conflict guidance", got)
	}
}

func TestInputValidation_DeviceType_TextRequired(t *testing.T) {
	srv := &Server{
		sessionMgr: seededManager(nil, "", 0, nil),
	}

	_, output, err := srv.handleDeviceType(context.Background(), nil, DeviceTypeInput{
		Text: "",
		X:    intPtrHelper(100),
		Y:    intPtrHelper(200),
	})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if output.Success {
		t.Fatal("expected Success=false when text is empty")
	}
	if !strings.Contains(output.Error, "text is required") {
		t.Errorf("error = %q, want 'text is required'", output.Error)
	}
}

func TestInputValidation_DeviceSwipe_DirectionRequired(t *testing.T) {
	srv := &Server{
		sessionMgr: seededManager(nil, "", 0, nil),
	}

	_, output, err := srv.handleDeviceSwipe(context.Background(), nil, DeviceSwipeInput{
		Direction: "",
		X:         intPtrHelper(100),
		Y:         intPtrHelper(200),
	})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if output.Success {
		t.Fatal("expected Success=false when direction is empty")
	}
	if output.Error != "direction is required (up, down, left, right)" {
		t.Errorf("error = %q, want direction error", output.Error)
	}
}

func TestInputValidation_InstallApp_RequiresInput(t *testing.T) {
	srv := &Server{
		sessionMgr: seededManager(nil, "", 0, nil),
	}

	_, output, err := srv.handleInstallApp(context.Background(), nil, InstallAppInput{
		AppURL: "",
	})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if output.Success {
		t.Fatal("expected Success=false when app_url is empty")
	}
	if !strings.Contains(output.Error, "either app_url or build_version_id is required") {
		t.Errorf("error = %q, want missing app_url/build_version_id validation", output.Error)
	}
}

func TestInputValidation_InstallApp_RejectsConflictingInputs(t *testing.T) {
	srv := &Server{
		sessionMgr: seededManager(nil, "", 0, nil),
	}

	_, output, err := srv.handleInstallApp(context.Background(), nil, InstallAppInput{
		AppURL:         "https://artifact.example/app.ipa",
		BuildVersionID: "build-1",
	})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if output.Success {
		t.Fatal("expected Success=false for conflicting install sources")
	}
	if got := output.Error; got != "provide only one of app_url or build_version_id" {
		t.Fatalf("error = %q, want install source conflict guidance", got)
	}
}

func TestHandleInstallApp_ResolvesBuildVersionAndTrimsBundleHint(t *testing.T) {
	const (
		buildVersionID = "build-123"
		downloadURL    = "https://artifact.example/dev-client.ipa"
		packageName    = "com.example.devclient"
	)

	now := time.Now()
	var capturedInstallReq struct {
		AppURL   string `json:"app_url"`
		BundleID string `json:"bundle_id"`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/apps/builds/"+buildVersionID:
			_, _ = w.Write([]byte(`{"id":"` + buildVersionID + `","version":"1","download_url":"` + downloadURL + `","package_name":"` + packageName + `"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/device-proxy/wf-install-1/install":
			if err := json.NewDecoder(r.Body).Decode(&capturedInstallReq); err != nil {
				t.Fatalf("decode install request: %v", err)
			}
			_, _ = w.Write([]byte(`{"Success":true,"package_name":"` + packageName + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	mgr := seededManager(api.NewClientWithBaseURL("test-api-key", server.URL), "", 0, map[int]*devicesession.DeviceSession{
		0: {
			Index:         0,
			SessionID:     "sess-install-1",
			WorkflowRunID: "wf-install-1",
			WorkerBaseURL: "https://worker.example",
			Platform:      "ios",
			StartedAt:     now,
			LastActivity:  now,
			IdleTimeout:   5 * time.Minute,
		},
	})
	srv := &Server{
		apiClient:  api.NewClientWithBaseURL("test-api-key", server.URL),
		sessionMgr: mgr,
	}

	_, output, err := srv.handleInstallApp(context.Background(), nil, InstallAppInput{
		BuildVersionID: "  " + buildVersionID + "  ",
		BundleID:       "   ",
	})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if !output.Success {
		t.Fatalf("expected Success=true, got %+v", output)
	}
	if capturedInstallReq.AppURL != downloadURL {
		t.Fatalf("install request app_url = %q, want %q", capturedInstallReq.AppURL, downloadURL)
	}
	if capturedInstallReq.BundleID != packageName {
		t.Fatalf("install request bundle_id = %q, want %q", capturedInstallReq.BundleID, packageName)
	}
	if output.BundleID != packageName {
		t.Fatalf("output bundle_id = %q, want %q", output.BundleID, packageName)
	}
}

func TestInputValidation_DeviceDownloadFile_RequiresTrimmedURL(t *testing.T) {
	srv := &Server{
		sessionMgr: seededManager(nil, "", 0, nil),
	}

	_, output, err := srv.handleDeviceDownloadFile(context.Background(), nil, DeviceDownloadFileInput{
		URL: "   ",
	})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if output.Success {
		t.Fatal("expected Success=false when url is only whitespace")
	}
	if got := output.Error; got != "url is required" {
		t.Fatalf("error = %q, want required url guidance", got)
	}
}

func TestHandleDeviceDownloadFile_TrimsURLAndFilename(t *testing.T) {
	now := time.Now()
	var capturedDownloadReq devicesession.DeviceDownloadFileRequest

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/device-proxy/wf-download-1/download_file":
			if err := json.NewDecoder(r.Body).Decode(&capturedDownloadReq); err != nil {
				t.Fatalf("decode download_file request: %v", err)
			}
			_, _ = w.Write([]byte(`{"success":true,"action":"download_file","device_path":"/sdcard/Download/report.pdf"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	mgr := seededManager(api.NewClientWithBaseURL("test-api-key", server.URL), "", 0, map[int]*devicesession.DeviceSession{
		0: {
			Index:         0,
			SessionID:     "sess-download-1",
			WorkflowRunID: "wf-download-1",
			WorkerBaseURL: "https://worker.example",
			Platform:      "android",
			StartedAt:     now,
			LastActivity:  now,
			IdleTimeout:   5 * time.Minute,
		},
	})
	srv := &Server{sessionMgr: mgr}

	_, output, err := srv.handleDeviceDownloadFile(context.Background(), nil, DeviceDownloadFileInput{
		URL:      "  https://example.com/report.pdf  ",
		Filename: "  report.pdf  ",
	})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if !output.Success {
		t.Fatalf("expected Success=true, got %+v", output)
	}
	if capturedDownloadReq.URL != "https://example.com/report.pdf" {
		t.Fatalf("download_file request url = %q, want trimmed URL", capturedDownloadReq.URL)
	}
	if capturedDownloadReq.Filename != "report.pdf" {
		t.Fatalf("download_file request filename = %q, want trimmed filename", capturedDownloadReq.Filename)
	}
	if output.URL != "https://example.com/report.pdf" {
		t.Fatalf("output url = %q, want trimmed URL", output.URL)
	}
	if output.Filename != "report.pdf" {
		t.Fatalf("output filename = %q, want trimmed filename", output.Filename)
	}
}

func TestInputValidation_LaunchApp_EmptyBundleIDResolvesSession(t *testing.T) {
	srv := &Server{
		sessionMgr: seededManager(nil, "", 0, nil),
	}

	_, output, err := srv.handleLaunchApp(context.Background(), nil, LaunchAppInput{
		BundleID: "",
	})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if output.Success {
		t.Fatal("expected Success=false with no active session")
	}
	if strings.Contains(output.Error, "bundle_id is required") {
		t.Errorf("bundle_id must no longer be required, got %q", output.Error)
	}
	if !strings.Contains(output.Error, "no active device sessions") {
		t.Errorf("error = %q, want the missing-session error", output.Error)
	}
}

func intPtrHelper(v int) *int {
	return &v
}
