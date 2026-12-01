package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestComputerCreateSendsTheHostPinOnlyWhenAsked(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		wantQuery string
		wantErr   string
	}{
		{"pinned", []string{"--host", "Mac-07"}, "host=Mac-07", "may not pin a computer to a host"},
		{"unpinned", nil, "", "device slot"},
		{"empty", []string{"--host="}, "", "device slot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var queries []string
			_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
				queries = append(queries, r.URL.RawQuery)
				if r.URL.Query().Has("host") {
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(w, `{"detail":"host_pin_forbidden"}`)
					return
				}
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"detail":"computer_limit"}`)
			}, append([]string{"create", "--os", "macos"}, tc.args...)...)
			if len(queries) != 1 || queries[0] != tc.wantQuery {
				t.Fatalf("create sent queries %q, want one %q", queries, tc.wantQuery)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("create returned %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestComputerCreateRefusesAnInvalidHostWithoutARequest(t *testing.T) {
	requests := 0
	_, _, err := runPersistentComputerCommand(t, func(http.ResponseWriter, *http.Request) { requests++ }, "create", "--host", "mac_07")
	if requests != 0 || err == nil || !strings.Contains(err.Error(), "--host must be") {
		t.Fatalf("create with an invalid host sent %d requests: %v", requests, err)
	}
}

func TestComputerStartSendsTheHostPinAndExplainsAnUnavailableHost(t *testing.T) {
	var requests []string
	stdout, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery+" "+string(body))
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"detail":"host_unavailable"}`)
	}, "start", persistentComputerID, "--host", "mac-07", "--json")
	want := "POST /api/v1/computer-runs/" + persistentComputerID + "/start? " + `{"host":"mac-07"}`
	if len(requests) != 1 || requests[0] != want {
		t.Fatalf("start sent %q, want %q", requests, want)
	}
	if err == nil || !strings.Contains(stdout, `"error_code":"host_unavailable"`) || !strings.Contains(stdout, "doesn't fall back to another host") {
		t.Fatalf("start printed %q after %v", stdout, err)
	}
}

func TestComputerHelpHidesTheHostPin(t *testing.T) {
	for _, command := range []string{"create", "start"} {
		stdout, _, err := runPersistentComputerCommand(t, nil, command, "--help")
		if err != nil || strings.Contains(stdout, "--host") {
			t.Fatalf("computer %s --help shows the host pin (%v):\n%s", command, err, stdout)
		}
	}
}

func TestComputerStartExplainsABackendThatCannotPinAStart(t *testing.T) {
	_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"detail":"invalid_request"}`)
	}, "start", persistentComputerID, "--host", "mac-07")
	if err == nil || !strings.Contains(err.Error(), "can't pin a computer start") {
		t.Fatalf("start against a backend without start pins returned %v", err)
	}
}

func TestComputerCreateSaysWhyTheComputerDidNotStart(t *testing.T) {
	_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		var created struct {
			ComputerSessionID string `json:"computer_session_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&created)
		fmt.Fprintf(w, `{"report_id":"22222222-2222-4222-8222-222222222222",
		"computer_session_id":%q,
		"org_id":"44444444-4444-4444-8444-444444444444","os":"macos",
		"created_at":"2026-10-10T00:00:00Z","expires_at":"2026-10-10T01:00:00Z",
		"as_of":"2026-10-10T00:04:00Z","state":"failed","failure_reason":"restore_failed",
		"release":"confirmed","released_at":"2026-10-10T00:03:54Z",
		"evidence_completeness":"complete","steps":[]}`, created.ComputerSessionID)
	}, "create", "--os", "macos")
	want := "computer is failed (release confirmed), not active. Its host couldn't load this computer's saved disk"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("create returned %v, want %q", err, want)
	}
}
