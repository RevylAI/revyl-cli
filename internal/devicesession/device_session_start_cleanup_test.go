package devicesession

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/revyl/cli/internal/api"
)

func TestFailedWebStartCleanupReportsWhatTheStopActuallyDid(t *testing.T) {
	previousTimeout := failedStartCleanupTimeout
	failedStartCleanupTimeout = 50 * time.Millisecond
	t.Cleanup(func() { failedStartCleanupTimeout = previousTimeout })

	for _, tc := range []struct {
		name    string
		answer  func(http.ResponseWriter, *http.Request)
		want    string
		notWant string
	}{
		{
			name: "confirmed",
			answer: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"success":true,"session_settled":true,"device_released":true}`))
			},
			notWant: "revyl device stop",
		},
		{
			name: "accepted but unconfirmed",
			answer: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"success":true,"request_accepted":true,"session_settled":false}`))
			},
			want:    "Revyl accepted the stop of session web-1 but hasn't confirmed its cleanup",
			notWant: "cleanup request failed",
		},
		{
			name:    "slower than the cleanup timeout",
			answer:  func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
			want:    "the stop of session web-1 was requested but not confirmed within 50ms",
			notWant: "cleanup request failed",
		},
		{
			name: "refused",
			answer: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"detail":"bad request"}`))
			},
			want: "cleanup request failed; run 'revyl device stop -s web-1'",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/execution/device/sessions/web-1/stop" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				tc.answer(w, r)
			}))
			defer server.Close()
			startErr := errors.New("worker not_ready on /screenshot")
			mgr := NewDeviceSessionManager(api.NewClientWithBaseURL("test-key", server.URL), t.TempDir())
			mgr.DisablePersistence()

			for _, err := range []error{
				mgr.requestRuntimeStartCleanup("web-1", startErr),
				mgr.settleAfterSessionProfileError("web", "web-1", "", startErr),
			} {
				if !errors.Is(err, startErr) {
					t.Fatalf("cleanup error %v does not wrap the start error", err)
				}
				if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("cleanup error = %q, want %q", err, tc.want)
				}
				if tc.notWant != "" && strings.Contains(err.Error(), tc.notWant) {
					t.Fatalf("cleanup error = %q, must not say %q", err, tc.notWant)
				}
			}
		})
	}
}
