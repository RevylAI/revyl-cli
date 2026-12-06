package devicesession

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/revyl/cli/internal/api"
)

func webReadinessBackend(t *testing.T, screenshotStatuses ...int) (*DeviceSessionManager, *atomic.Int32) {
	t.Helper()
	var screenshots atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/execution/device-sessions/" + startIDSessionID:
			_ = json.NewEncoder(w).Encode(runtimeProjectedSessionDetail(startIDSessionID, "running"))
		case "/api/v1/execution/device-proxy/" + startIDWorkflowRunID + "/screenshot":
			call := int(screenshots.Add(1))
			status := screenshotStatuses[min(call, len(screenshotStatuses))-1]
			if status != http.StatusOK {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"protocol_error"}`))
				return
			}
			w.Header().Set("X-Revyl-Screen-Token", "fixture-runtime-observation")
			_, _ = w.Write(runtimeReadyFixturePNG(t))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(backend.Close)
	return NewDeviceSessionManager(api.NewClientWithBaseURL("fixture-key", backend.URL), t.TempDir()), &screenshots
}

func TestWebReadinessRetriesBadGatewayUntilTheRuntimeAnswers(t *testing.T) {
	manager, screenshots := webReadinessBackend(t, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusOK)
	session := &DeviceSession{Index: UnattachedSessionIndex, SessionID: startIDSessionID, Platform: "web"}
	var warnings []string

	frame, screenToken, err := manager.waitForRuntimeReadyLocked(context.Background(), session, time.Minute, nil, func(warning string) { warnings = append(warnings, warning) })

	if err != nil || len(frame) == 0 || screenToken != "fixture-runtime-observation" {
		t.Fatalf("readiness did not recover from a 502: token=%q err=%v", screenToken, err)
	}
	if got := screenshots.Load(); got != 4 {
		t.Fatalf("screenshot observations = %d, want 4", got)
	}
	if len(warnings) != 1 || warnings[0] != "Web runtime answered HTTP 502; retrying for up to 10s" {
		t.Fatalf("warnings = %q, want one retry notice", warnings)
	}
}

func TestWebReadinessStopsOnPersistentBadGatewayAfterItsTolerance(t *testing.T) {
	previous := webReadinessBadGatewayTolerance
	webReadinessBadGatewayTolerance = 0
	t.Cleanup(func() { webReadinessBadGatewayTolerance = previous })
	manager, screenshots := webReadinessBackend(t, http.StatusBadGateway)
	session := &DeviceSession{Index: UnattachedSessionIndex, SessionID: startIDSessionID, Platform: "web"}

	_, _, err := manager.waitForRuntimeReadyLocked(context.Background(), session, time.Minute, nil, func(string) {})

	var workerErr *WorkerHTTPError
	if !errors.As(err, &workerErr) || workerErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("err = %v, want the runtime's 502", err)
	}
	if got := screenshots.Load(); got != 2 {
		t.Fatalf("screenshot observations = %d, want one retry before giving up", got)
	}
}

func TestWebReadinessEndsAtOnceOnOtherProxyFailures(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGatewayTimeout} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			manager, screenshots := webReadinessBackend(t, status)
			session := &DeviceSession{Index: UnattachedSessionIndex, SessionID: startIDSessionID, Platform: "web"}

			_, _, err := manager.waitForRuntimeReadyLocked(context.Background(), session, time.Minute, nil, func(string) {})

			var workerErr *WorkerHTTPError
			if !errors.As(err, &workerErr) || workerErr.StatusCode != status {
				t.Fatalf("err = %v, want HTTP %d", err, status)
			}
			if got := screenshots.Load(); got != 1 {
				t.Fatalf("screenshot observations = %d, want 1", got)
			}
		})
	}
}
