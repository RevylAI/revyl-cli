package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func stoppedComputerReportJSON(release, expiresAt string) string {
	releasedAt := ""
	if release == "confirmed" {
		releasedAt = `"released_at":"2026-10-10T00:00:03Z","evidence_completeness":"complete",`
	}
	return fmt.Sprintf(`{"report_id":"22222222-2222-4222-8222-222222222222","computer_session_id":%q,
		"org_id":"44444444-4444-4444-8444-444444444444","os":"macos","created_at":"2026-10-10T00:00:00Z",
		"expires_at":%q,"as_of":"2026-10-10T00:00:04Z","execution_started_at":"2026-10-10T00:00:00Z",
		"execution_ended_at":"2026-10-10T00:00:02Z",%s"state":"stopped","release":%q,"steps":[]}`, persistentComputerID, expiresAt, releasedAt, release)
}

func TestComputerStopTreatsAReleaseItsOwnerStillRetriesAsPending(t *testing.T) {
	computerStopReleaseWait = 1500 * time.Millisecond
	t.Cleanup(func() { computerStopReleaseWait = time.Minute })
	for _, tc := range []struct {
		name, expiresAt, readRelease string
		wantCode, wantRequests       int
	}{
		{"confirmed while stop waits", "2099-01-01T00:00:00Z", "confirmed", 0, 2},
		{"still settling when stop's wait ends", "2099-01-01T00:00:00Z", "unknown", 75, 2},
		{"unconfirmed past the computer's lifetime", "2026-10-10T01:00:00Z", "unknown", 125, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.Method == http.MethodPost {
					fmt.Fprint(w, stoppedComputerReportJSON("unknown", tc.expiresAt))
					return
				}
				fmt.Fprint(w, stoppedComputerReportJSON(tc.readRelease, tc.expiresAt))
			}, "stop", persistentComputerID, "--json")
			code := 0
			var exit *commandExitError
			if errors.As(err, &exit) {
				code = exit.code
			} else if err != nil {
				t.Fatalf("stop failed: %v", err)
			}
			if code != tc.wantCode || requests != tc.wantRequests {
				t.Fatalf("stop exited %d after %d requests (%v), want %d after %d", code, requests, err, tc.wantCode, tc.wantRequests)
			}
			if code == 75 && !strings.Contains(err.Error(), "revyl computer stop "+persistentComputerID+" again") {
				t.Fatalf("pending stop said %q", err)
			}
		})
	}
}
