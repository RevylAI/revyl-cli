package devicesession

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/revyl/cli/internal/api"
)

func TestDeviceSessionManager_StopAcknowledgementPreservesUnsettledIdentity(t *testing.T) {
	for _, tc := range []struct {
		name         string
		body         string
		wantPending  bool
		wantRetained bool
	}{
		{"rejected", `{"success":false,"message":"stop rejected"}`, false, true},
		{"accepted", `{"success":true,"request_accepted":true,"session_settled":false,"device_released":false}`, true, true},
		{"legacy", `{"success":true,"db_updated":true}`, true, true},
		{"released", `{"success":true,"request_accepted":true,"session_settled":true,"device_released":true}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			manager := NewDeviceSessionManager(api.NewClientWithBaseURL("test-key", server.URL), t.TempDir())
			_, err := manager.RegisterStartedSession(&DeviceSession{
				SessionID: "session-1", WorkflowRunID: "workflow-1", Platform: "ios",
				StartedAt: time.Now(), LastActivity: time.Now(), IdleTimeout: time.Hour,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { manager.StopIdleTimer(0) })
			err = manager.StopSession(context.Background(), 0)
			var pending *api.DeviceSessionStopPendingError
			if errors.As(err, &pending) != tc.wantPending {
				t.Fatalf("stop error = %v, want pending %v", err, tc.wantPending)
			}
			if (err != nil) != tc.wantRetained {
				t.Fatalf("stop error = %v, want error %v", err, tc.wantRetained)
			}
			if (manager.GetSession(0) != nil) != tc.wantRetained {
				t.Fatalf("session retained = %v, want %v", manager.GetSession(0) != nil, tc.wantRetained)
			}
			reloaded := NewDeviceSessionManager(manager.apiClient, manager.workDir)
			reloaded.LoadPersistedSession()
			t.Cleanup(func() { reloaded.StopIdleTimer(0) })
			if (reloaded.GetSession(0) != nil) != tc.wantRetained {
				t.Fatalf("persisted session retained = %v, want %v", reloaded.GetSession(0) != nil, tc.wantRetained)
			}
		})
	}
}

func TestSyncSessionsRequiresSettlementAndReleaseBeforePruning(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		body         string
		wantRetained bool
		wantError    bool
	}{
		{"stopping", 200, `{"status":"stopping"}`, true, false},
		{"terminal_without_release", 200, `{"status":"completed"}`, true, false},
		{"malformed_release", 200, `{"status":"completed","source_metadata":{"device_released_at":"unknown"}}`, true, false},
		{"released", 200, `{"status":"completed","source_metadata":{"device_released_at":"2026-09-10T12:00:00Z"}}`, false, false},
		{"unavailable", 503, `{"detail":"unavailable"}`, true, true},
		{"inaccessible", 403, `{"detail":"inaccessible"}`, true, true},
		{"missing", 404, `{"detail":"missing"}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/entity/users/get_user_uuid":
					_, _ = w.Write([]byte(`{"user_id":"user-1","org_id":"org-1","email":"test@example.test"}`))
				case "/api/v1/execution/device-sessions/active":
					_, _ = w.Write([]byte(`{"org_id":"org-1","sessions":[]}`))
				case "/api/v1/execution/device-sessions/session-1":
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			manager := NewDeviceSessionManager(api.NewClientWithBaseURL("test-key", server.URL), t.TempDir())
			manager.orgID = "org-1"
			manager.userEmail = "test@example.test"
			_, err := manager.RegisterStartedSession(&DeviceSession{SessionID: "session-1", WorkflowRunID: "workflow-1", Platform: "ios", StartedAt: time.Now(), LastActivity: time.Now(), IdleTimeout: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { manager.StopIdleTimer(0) })
			if err := manager.SyncSessions(context.Background()); (err != nil) != tc.wantError {
				t.Fatalf("sync error = %v, want error %v", err, tc.wantError)
			}
			if (manager.GetSession(0) != nil) != tc.wantRetained {
				t.Fatalf("retained = %v, want %v", manager.GetSession(0) != nil, tc.wantRetained)
			}
		})
	}
}
