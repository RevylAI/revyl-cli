package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/testutil"
)

const computerCurrentTestID = "22222222-2222-4222-8222-222222222222"

const computerCurrentSummary = `{"computer_session_id":"` + computerCurrentTestID + `","os":"macos","created_at":"2026-12-08T21:01:00Z","expires_at":"2026-12-08T23:01:00Z","state":"active","release":"pending","released_at":null,"execution_started_at":"2026-12-08T21:01:30Z","execution_ended_at":null,"evidence_write_status":"recorded","evidence_completeness":"complete"}`

func runComputerCurrent(t *testing.T, computerID string, status int, answer string, args ...string) (string, int, error) {
	t.Helper()
	testutil.SetHomeDir(t, t.TempDir())
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/computer-runs/"+computerCurrentTestID+"/summary" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		fmt.Fprint(w, answer)
	}))
	t.Cleanup(server.Close)
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	t.Setenv("REVYL_APP_URL", "https://app.example.test")
	t.Setenv("REVYL_API_KEY", "fixture-key")
	t.Setenv("REVYL_COMPUTER_ID", computerID)
	root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newComputerCommand())
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs(append([]string{"computer", "current"}, args...))
	err := root.Execute()
	return output.String(), requests, err
}

func TestComputerCurrentJSONReportsItsComputerAndSessionPage(t *testing.T) {
	printed, _, err := runComputerCurrent(t, computerCurrentTestID, http.StatusOK, computerCurrentSummary, "--json")

	if err != nil {
		t.Fatalf("computer current failed: %v", err)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(printed), &result); err != nil {
		t.Fatalf("--json printed %q: %v", printed, err)
	}
	if result["computer_session_id"] != computerCurrentTestID || result["state"] != "active" || result["expires_at"] != "2026-12-08T23:01:00Z" {
		t.Fatalf("--json printed %v", result)
	}
	if result["viewer_url"] != "https://app.example.test/sessions/"+computerCurrentTestID {
		t.Fatalf("viewer_url = %v", result["viewer_url"])
	}
	if _, ok := result["whep_url"]; ok {
		t.Fatalf("--json printed a stream URL: %v", result)
	}
}

func TestComputerCurrentHumanOutputNamesTheSessionPage(t *testing.T) {
	printed, _, err := runComputerCurrent(t, computerCurrentTestID, http.StatusOK, computerCurrentSummary)

	want := "Computer: " + computerCurrentTestID + "\nState: active\nExpires: 2026-12-08T23:01:00Z\nSession page: https://app.example.test/sessions/" + computerCurrentTestID + "\n"
	if err != nil || printed != want {
		t.Fatalf("printed\n%s\nwant\n%s (%v)", printed, want, err)
	}
}

func TestComputerCurrentOnAnOlderServerFailsNamingTheComputerAndItsPage(t *testing.T) {
	_, _, err := runComputerCurrent(t, computerCurrentTestID, http.StatusNotFound, `{"detail":"Not Found"}`)

	if err == nil || !strings.Contains(err.Error(), "doesn't report a computer to its own guest yet") || !strings.Contains(err.Error(), "https://app.example.test/sessions/"+computerCurrentTestID) {
		t.Fatalf("older server returned %v", err)
	}
}

func TestComputerCurrentKeepsAServerRefusal(t *testing.T) {
	for _, refusal := range []struct {
		status int
		code   string
	}{{http.StatusForbidden, "forbidden"}, {http.StatusNotFound, "inaccessible"}} {
		printed, _, err := runComputerCurrent(t, computerCurrentTestID, refusal.status, `{"detail":"`+refusal.code+`"}`, "--json")

		if err == nil || !strings.Contains(err.Error(), refusal.code) || strings.Contains(err.Error(), "/sessions/") {
			t.Fatalf("%s refusal returned %v", refusal.code, err)
		}
		if strings.Contains(printed, "viewer_url") || strings.Contains(printed, "/sessions/") {
			t.Fatalf("%s refusal printed %q", refusal.code, printed)
		}
	}
}

func TestComputerCurrentOutsideAComputerSendsNoRequest(t *testing.T) {
	_, requests, err := runComputerCurrent(t, "", http.StatusOK, computerCurrentSummary)

	if err == nil || !strings.Contains(err.Error(), "REVYL_COMPUTER_ID") || requests != 0 {
		t.Fatalf("outside a computer returned %v after %d requests", err, requests)
	}
}
