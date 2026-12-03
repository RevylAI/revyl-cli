package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/testutil"
)

const persistentComputerID = "11111111-1111-4111-8111-111111111111"

func runPersistentComputerCommand(t *testing.T, handler http.HandlerFunc, args ...string) (string, string, error) {
	t.Helper()
	testutil.SetHomeDir(t, t.TempDir())
	t.Chdir(t.TempDir())
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	t.Setenv("REVYL_API_KEY", "fixture-key")
	root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newComputerCommand())
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(append([]string{"computer"}, args...))
	err := root.Execute()
	return stdout.String(), stderr.String(), err
}

func persistentComputerStatusJSON(state string) string {
	return fmt.Sprintf(`{"computer_id":%q,"state":%q,"run_session_id":%q,"saved_at":null,"durable":false,"created_at":"2026-10-10T00:00:00Z"}`, persistentComputerID, state, persistentComputerID)
}

func TestComputerCreateSendsPersistentOnlyWhenAskedAndOnlyForMacs(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"persistent", []string{"--os", "macos", "--persistent"}, "true"},
		{"ordinary", []string{"--os", "macos"}, ""},
		{"linux", []string{"--os", "linux", "--persistent"}, "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bodies []map[string]json.RawMessage
			_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&body)
				bodies = append(bodies, body)
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"detail":"computer_limit"}`)
			}, append([]string{"create", "--json"}, tc.args...)...)
			if err == nil {
				t.Fatal("refused create returned success")
			}
			if tc.want == "refused" {
				if len(bodies) != 0 || !strings.Contains(err.Error(), "--persistent requires --os macos") {
					t.Fatalf("linux --persistent sent %d requests: %v", len(bodies), err)
				}
				return
			}
			if len(bodies) != 1 || string(bodies[0]["persistent"]) != tc.want {
				t.Fatalf("create sent persistent %q, want %q", bodies[0]["persistent"], tc.want)
			}
		})
	}
}

func TestComputerStartWaitExitsByTheStateTheComputerReached(t *testing.T) {
	for _, tc := range []struct {
		state string
		code  int
	}{{"running", 0}, {"stopped", 1}} {
		t.Run(tc.state, func(t *testing.T) {
			stdout, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/computer-runs/"+persistentComputerID+"/start" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				fmt.Fprint(w, persistentComputerStatusJSON(tc.state))
			}, "start", persistentComputerID, "--wait", "--json")
			var exit *commandExitError
			if tc.code == 0 && err != nil || tc.code != 0 && (!errors.As(err, &exit) || exit.code != tc.code || !strings.Contains(err.Error(), "stopped again")) {
				t.Fatalf("start reaching %s returned %v, want exit %d", tc.state, err, tc.code)
			}
			if !json.Valid([]byte(stdout)) || !strings.Contains(stdout, `"state":"`+tc.state+`"`) {
				t.Fatalf("start printed %q", stdout)
			}
		})
	}
}

func persistentComputerReportJSON(persistent string) string {
	return fmt.Sprintf(`{"report_id":"22222222-2222-4222-8222-222222222222","computer_session_id":%q,
		"org_id":"44444444-4444-4444-8444-444444444444","os":"macos","created_at":"2026-10-10T00:00:00Z",
		"expires_at":"2026-10-10T01:00:00Z","as_of":"2026-10-10T00:00:04Z","execution_started_at":"2026-10-10T00:00:00Z",
		"state":"active","release":"pending","steps":[],"persistent":%s}`, persistentComputerID, persistent)
}

func TestComputerStopOfAPersistentComputerPrintsItsStatus(t *testing.T) {
	var requests []string
	stdout, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		fmt.Fprint(w, persistentComputerReportJSON(persistentComputerStatusJSON("stopping")))
	}, "stop", persistentComputerID)
	want := fmt.Sprintf("computer_id=%s state=stopping run_session_id=%s\n", persistentComputerID, persistentComputerID)
	if err != nil || stdout != want || len(requests) != 1 || requests[0] != "POST /api/v1/computer-runs/"+persistentComputerID+"/stop" {
		t.Fatalf("stop printed %q after %v: %v", stdout, requests, err)
	}
}

func TestComputerStopWaitSaysTheDiskIsHeldWhenTheSaveIsUnconfirmed(t *testing.T) {
	_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, persistentComputerReportJSON(persistentComputerStatusJSON("stopping")))
	}, "stop", persistentComputerID, "--wait", "--wait-timeout", "1s")
	var exit *commandExitError
	if !errors.As(err, &exit) || exit.code != 124 || !strings.Contains(err.Error(), "disk stays on its Mac for recovery") {
		t.Fatalf("unconfirmed stop returned %v", err)
	}
}

func TestComputerStopWaitKeepsWaitingWhileTheStopEndsAStart(t *testing.T) {
	for _, tc := range []struct {
		name, settledState, waitTimeout string
		code                            int
	}{
		{"start_ends", "stopped", "10s", 0},
		{"still_ending_at_timeout", "starting", "1s", 124},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			stdout, stderr, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				state := "starting"
				if r.Method == http.MethodGet {
					state = tc.settledState
				}
				fmt.Fprint(w, persistentComputerReportJSON(persistentComputerStatusJSON(state)))
			}, "stop", persistentComputerID, "--wait", "--wait-timeout", tc.waitTimeout)
			var exit *commandExitError
			if tc.code == 0 && err != nil || tc.code != 0 && (!errors.As(err, &exit) || exit.code != tc.code || !strings.Contains(err.Error(), "still ending its start")) {
				t.Fatalf("stop of a starting computer returned %v, want exit %d", err, tc.code)
			}
			if !strings.Contains(stderr, "waiting for the computer's start to end") || !strings.Contains(stdout, "state="+tc.settledState+" ") {
				t.Fatalf("stop printed %q and %q", stdout, stderr)
			}
			if requests[0] != "POST /api/v1/computer-runs/"+persistentComputerID+"/stop" {
				t.Fatalf("stop sent %v", requests)
			}
		})
	}
}

func TestComputerDeleteNeedsConfirmationAndReportsTheDeletion(t *testing.T) {
	var requests []string
	handler := func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}
	if _, _, err := runPersistentComputerCommand(t, handler, "delete", persistentComputerID); err == nil || !strings.Contains(err.Error(), "--yes") || len(requests) != 0 {
		t.Fatalf("unconfirmed delete returned %v after %v", err, requests)
	}
	stdout, _, err := runPersistentComputerCommand(t, handler, "delete", persistentComputerID, "--yes", "--json")
	if err != nil || strings.TrimSpace(stdout) != fmt.Sprintf(`{"computer_id":%q,"state":"deleted"}`, persistentComputerID) {
		t.Fatalf("delete printed %q: %v", stdout, err)
	}
	if len(requests) != 1 || requests[0] != "DELETE /api/v1/computer-runs/"+persistentComputerID {
		t.Fatalf("delete sent %v", requests)
	}
}

func stoppedComputerJSON(id string, durable bool) string {
	return fmt.Sprintf(`{"computer_id":%q,"state":"stopped","run_session_id":"33333333-3333-4333-8333-333333333333","saved_at":"2026-10-11T08:00:00Z","durable":%t,"created_at":"2026-10-09T00:00:00Z","saved_disk_expires_at":"2036-10-08T08:00:00Z"}`, id, durable)
}

func TestComputerListPersistentShowsWhereEachSaveIs(t *testing.T) {
	stdout, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/computer-runs/persistent" || r.URL.RawQuery != "limit=25" {
			t.Errorf("unexpected request: %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		named := strings.Replace(stoppedComputerJSON("44444444-4444-4444-8444-444444444444", true), `"state"`, `"name":"build-mac","labels":{"owner":"e2e"},"state"`, 1)
		fmt.Fprintf(w, `{"computers":[%s,%s,%s],"total":3,"limit":25,"offset":0}`, persistentComputerStatusJSON("running"), stoppedComputerJSON("22222222-2222-4222-8222-222222222222", false), named)
	}, "list", "--persistent")
	want := `ID                                    NAME       STATE                     SAVED                    SAVE EXPIRES             CREATED
11111111-1111-4111-8111-111111111111  -          running                   -                        -                        2026-10-10 00:00:00 UTC
22222222-2222-4222-8222-222222222222  -          stopped (saved on host)   2026-10-11 08:00:00 UTC  2036-10-08 08:00:00 UTC  2026-10-09 00:00:00 UTC
44444444-4444-4444-8444-444444444444  build-mac  stopped (saved off host)  2026-10-11 08:00:00 UTC  2036-10-08 08:00:00 UTC  2026-10-09 00:00:00 UTC
`
	if err != nil || stdout != want {
		t.Fatalf("list --persistent printed\n%s\nwant\n%s(%v)", stdout, want, err)
	}
}

func TestComputerGetShowsAStartedComputersSavedDisk(t *testing.T) {
	stdout, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"report_id":"22222222-2222-4222-8222-222222222222","computer_session_id":%q,
			"org_id":"44444444-4444-4444-8444-444444444444","os":"macos","created_at":"2026-10-10T00:00:00Z",
			"expires_at":"2026-10-10T01:00:00Z","as_of":"2026-10-10T00:00:04Z","execution_started_at":"2026-10-10T00:00:00Z",
			"state":"active","release":"pending","steps":[],
			"persistent":{"computer_id":%q,"state":"running","run_session_id":"33333333-3333-4333-8333-333333333333","saved_at":"2026-10-09T23:00:00Z","durable":true,"created_at":"2026-10-09T00:00:00Z"}}`,
			persistentComputerID, persistentComputerID)
	}, "get", persistentComputerID)
	if err != nil || !strings.Contains(stdout, "Persistent  running (saved 2026-10-09 23:00:00 UTC)\n") {
		t.Fatalf("get printed\n%s(%v)", stdout, err)
	}
}

func TestComputerGetSaysWhetherAStoppedComputersSaveIsOffItsHost(t *testing.T) {
	for _, tc := range []struct {
		durable bool
		want    string
	}{{false, "saved on host"}, {true, "saved off host"}} {
		t.Run(tc.want, func(t *testing.T) {
			stdout, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"report_id":"22222222-2222-4222-8222-222222222222","computer_session_id":%q,
					"org_id":"44444444-4444-4444-8444-444444444444","os":"macos","created_at":"2026-10-10T00:00:00Z",
					"expires_at":"2026-10-10T01:00:00Z","as_of":"2026-10-10T00:00:04Z","execution_started_at":"2026-10-10T00:00:00Z",
					"state":"active","release":"pending","steps":[],"persistent":%s}`, persistentComputerID, stoppedComputerJSON(persistentComputerID, tc.durable))
			}, "get", persistentComputerID)
			if err != nil || !strings.Contains(stdout, "Persistent    stopped ("+tc.want+" 2026-10-11 08:00:00 UTC)\n") || !strings.Contains(stdout, "Save expires  2036-10-08 08:00:00 UTC\n") {
				t.Fatalf("get printed\n%s(%v)", stdout, err)
			}
		})
	}
}

func TestComputerHelpShowsPersistentComputerCommandsAndFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"--help"}, []string{"  start ", "  delete ", "  snapshot "}},
		{[]string{"create", "--help"}, []string{"--persistent", "--from-snapshot"}},
		{[]string{"list", "--help"}, []string{"--persistent"}},
		{[]string{"stop", "--help"}, []string{"--wait ", "--wait-timeout"}},
	} {
		stdout, _, err := runPersistentComputerCommand(t, http.NotFound, tc.args...)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		for _, want := range tc.want {
			if !strings.Contains(stdout, want) {
				t.Fatalf("%v help is missing %q:\n%s", tc.args, want, stdout)
			}
		}
		if strings.Contains(strings.ToLower(stdout), "preview") {
			t.Fatalf("%v help calls persistence a preview:\n%s", tc.args, stdout)
		}
	}
}

func TestComputerStartSendsADisplayAndLifetimeOnlyWhenAsked(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"defaults", nil, ""},
		{"display_and_lifetime", []string{"--display", "1920x1080", "--timeout", "1h"}, `{"display":{"height":1080,"width":1920},"timeout_seconds":3600}`},
		{"without_inference", []string{"--no-inference"}, `{"without_inference":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bodies []string
			_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(body))
				fmt.Fprint(w, persistentComputerStatusJSON("starting"))
			}, append([]string{"start", persistentComputerID, "--json"}, tc.args...)...)
			if err != nil || len(bodies) != 1 || bodies[0] != tc.want {
				t.Fatalf("start sent %q: %v, want %q", bodies, err, tc.want)
			}
		})
	}
}

func TestComputerStartTooShortForItsSaveSaysTheMinimum(t *testing.T) {
	_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"detail":"invalid_request","message":"A persistent computer stops to save its disk 180 seconds before its lifetime ends, after a start that can take 210 seconds, so it needs timeout_seconds of at least 390 (6.5 minutes); see min_timeout_seconds.","min_timeout_seconds":390}`)
	}, "start", persistentComputerID, "--json", "--timeout", "5m")
	if err == nil || !strings.Contains(err.Error(), "needs a timeout of at least 6m30s") {
		t.Fatalf("too-short start returned %v", err)
	}
}

func TestComputerStartHeldForItsLastRunsSaveSaysWhy(t *testing.T) {
	_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"detail":"run_conflict"}`)
	}, "start", persistentComputerID)
	if err == nil || !strings.Contains(err.Error(), "may still be recording the disk its Mac saved") {
		t.Fatalf("held start returned %v", err)
	}
}

func TestComputerStartWaitRetriesWhileTheLastStopSettles(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		retryAfter string
		conflicts  int
		requests   int
		started    bool
	}{
		{"wait outlasts the settle", []string{"--wait"}, "", 2, 3, true},
		{"wait retries until its own timeout, not the settle window", []string{"--wait"}, "", 20, 21, true},
		{"retry lands past the wait timeout", []string{"--wait", "--wait-timeout", "1s"}, "5", 2, 1, false},
		{"no wait", nil, "", 2, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			window, interval := computerStartSettleWindow, computerStartSettleInterval
			computerStartSettleWindow, computerStartSettleInterval = 0, time.Millisecond
			t.Cleanup(func() { computerStartSettleWindow, computerStartSettleInterval = window, interval })
			requests := 0
			_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					requests++
					if requests <= tc.conflicts {
						if tc.retryAfter != "" {
							w.Header().Set("Retry-After", tc.retryAfter)
						}
						w.WriteHeader(http.StatusConflict)
						fmt.Fprint(w, `{"detail":"run_conflict","reason":"previous_run_settling"}`)
						return
					}
				}
				fmt.Fprint(w, persistentComputerStatusJSON("running"))
			}, append([]string{"start", persistentComputerID, "--json"}, tc.args...)...)
			if requests != tc.requests || (err == nil) != tc.started {
				t.Fatalf("start sent %d requests and returned %v, want %d requests, started %v", requests, err, tc.requests, tc.started)
			}
		})
	}
}

func TestComputerStartRefusesALifetimeCreateWouldRefuse(t *testing.T) {
	requests := 0
	_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
	}, "start", persistentComputerID, "--timeout", "30s")
	if err == nil || requests != 0 || !strings.Contains(err.Error(), "--timeout must be whole seconds, at least 1m") {
		t.Fatalf("start with a 30s lifetime sent %d requests: %v", requests, err)
	}
}

func namedComputerStatusJSON(name string) string {
	return strings.Replace(persistentComputerStatusJSON("stopped"), `"state"`, fmt.Sprintf(`"name":%q,"labels":{"owner":"e2e"},"state"`, name), 1)
}

func TestComputerCreateSendsANameAndLabelsOnlyForAPersistentComputer(t *testing.T) {
	var body map[string]json.RawMessage
	_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusTooManyRequests)
	}, "create", "--persistent", "--name", "build-mac", "--label", "owner=e2e", "--label", "run=41")
	if err == nil || string(body["name"]) != `"build-mac"` || string(body["labels"]) != `{"owner":"e2e","run":"41"}` {
		t.Fatalf("create sent name %s labels %s (%v)", body["name"], body["labels"], err)
	}
	for _, args := range [][]string{
		{"create", "--name", "build-mac"},
		{"create", "--persistent", "--name", persistentComputerID},
		{"create", "--persistent", "--label", "owner"},
		{"create", "--persistent", "--label", "owner=a", "--label", "owner=b"},
	} {
		reached := false
		_, _, err := runPersistentComputerCommand(t, func(http.ResponseWriter, *http.Request) { reached = true }, args...)
		if err == nil || reached {
			t.Errorf("%v reached the backend or succeeded (%v)", args, err)
		}
	}
}

func TestComputerStartAndDeleteByNameAddressTheNamedComputer(t *testing.T) {
	var paths []string
	stdout, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		fmt.Fprint(w, strings.Replace(namedComputerStatusJSON("build-mac"), `"stopped"`, `"starting"`, 1))
	}, "start", "build-mac")
	if err != nil || !strings.Contains(stdout, "name=build-mac") {
		t.Fatalf("start printed %q (%v)", stdout, err)
	}
	stdout, _, err = runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}, "delete", "build-mac", "--yes")
	if err != nil || stdout != "name=build-mac state=deleted\n" {
		t.Fatalf("delete printed %q (%v)", stdout, err)
	}
	want := []string{"POST /api/v1/computer-runs/build-mac/start", "DELETE /api/v1/computer-runs/build-mac"}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("requests %v, want %v", paths, want)
	}
}

func TestComputerStartByNameRefusesAnAnswerForAnotherComputer(t *testing.T) {
	_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, namedComputerStatusJSON("someone-else"))
	}, "start", "build-mac")
	if err == nil {
		t.Fatal("start accepted the status of a computer with another name")
	}
}

func TestComputerCommandsByNameResolveTheNameAndAddressThatComputer(t *testing.T) {
	for _, args := range [][]string{
		{"get", "build-mac"},
		{"exec", "build-mac", "--", "true"},
		{"files", "stat", "build-mac", "notes.txt"},
		{"screenshot", "build-mac"},
		{"extend", "build-mac", "--timeout", "1h"},
		{"snapshot", "save", "build-mac", "--name", "golden"},
	} {
		t.Run(args[0], func(t *testing.T) {
			var paths []string
			_, _, _ = runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				if r.URL.Path == "/api/v1/computer-runs/persistent" {
					if r.URL.Query().Get("name") != "build-mac" {
						t.Errorf("lookup query %q", r.URL.RawQuery)
					}
					fmt.Fprintf(w, `{"computers":[%s],"total":1,"limit":1,"offset":0}`, namedComputerStatusJSON("build-mac"))
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}, args...)
			if len(paths) != 2 || paths[0] != "/api/v1/computer-runs/persistent" || !strings.HasPrefix(paths[1], "/api/v1/computer-runs/"+persistentComputerID) {
				t.Fatalf("requests %v, want the name lookup and then a request for %s", paths, persistentComputerID)
			}
		})
	}
}

func TestComputerNameLookupRefusesABackendThatIgnoresTheNameFilter(t *testing.T) {
	reads := 0
	_, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		reads++
		fmt.Fprintf(w, `{"computers":[%s],"total":7,"limit":1,"offset":0}`, persistentComputerStatusJSON("stopped"))
	}, "stop", "build-mac")
	if err == nil || !strings.Contains(err.Error(), "doesn't filter") || reads != 1 {
		t.Fatalf("stop by name on an old backend: %v after %d reads", err, reads)
	}
}

func TestComputerListFiltersByNameAndLabels(t *testing.T) {
	var query string
	stdout, _, err := runPersistentComputerCommand(t, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		fmt.Fprintf(w, `{"computers":[%s],"total":1,"limit":25,"offset":0}`, namedComputerStatusJSON("build-mac"))
	}, "list", "--persistent", "--name", "build-mac", "--label", "owner=e2e", "--json")
	if err != nil || query != "limit=25&label=owner%3De2e&name=build-mac" || !strings.Contains(stdout, `"labels"`) {
		t.Fatalf("list sent %q and printed %q (%v)", query, stdout, err)
	}
	if _, _, err := runPersistentComputerCommand(t, func(http.ResponseWriter, *http.Request) {}, "list", "--label", "owner=e2e"); err == nil {
		t.Fatal("list accepted --label without --persistent")
	}
}

func TestComputerRenameSetsAndClearsTheName(t *testing.T) {
	var bodies []string
	handler := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			bodies = append(bodies, r.Method+" "+r.URL.Path+" "+string(raw))
			if name == "" {
				fmt.Fprint(w, persistentComputerStatusJSON("stopped"))
				return
			}
			fmt.Fprint(w, namedComputerStatusJSON(name))
		}
	}
	if _, _, err := runPersistentComputerCommand(t, handler("ci-mac"), "rename", "build-mac", "ci-mac"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runPersistentComputerCommand(t, handler(""), "rename", persistentComputerID, "--clear"); err != nil {
		t.Fatal(err)
	}
	want := []string{`PATCH /api/v1/computer-runs/build-mac {"name":"ci-mac"}`, `PATCH /api/v1/computer-runs/` + persistentComputerID + ` {"name":null}`}
	if strings.Join(bodies, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rename sent\n%s\nwant\n%s", strings.Join(bodies, "\n"), strings.Join(want, "\n"))
	}
	if _, _, err := runPersistentComputerCommand(t, handler("x"), "rename", "build-mac", persistentComputerID); err == nil {
		t.Fatal("rename accepted a UUID as a name")
	}
}

func TestComputerTunnelToAnUnknownNameRecordsTheNameAddressedFailure(t *testing.T) {
	testutil.SetHomeDir(t, t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"computers":[],"total":0,"limit":1,"offset":0}`)
	}))
	t.Cleanup(server.Close)
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	t.Setenv("REVYL_API_KEY", "fixture-key")
	root := &cobra.Command{Use: "revyl", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newComputerCommand())
	args := []string{"computer", "tunnel", "gone-mac", "3000"}
	leaf, _, err := root.Find(args)
	if err != nil {
		t.Fatal(err)
	}
	var payload analytics.TelemetryPayload
	run := analytics.NewWithFlusher(analytics.Config{}, func(got analytics.TelemetryPayload) { payload = got }).StartCommand(leaf, args[2:])
	root.SetContext(analytics.ContextWithCommandRun(context.Background(), run))
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs(args)
	err = root.Execute()
	run.Complete(err)
	run.Flush()
	if err == nil || len(payload.Events) == 0 {
		t.Fatalf("tunnel to an unknown name: %v with %d events", err, len(payload.Events))
	}
	terminal := payload.Events[len(payload.Events)-1]
	if terminal.Event != analytics.CliCommandFailedEvent || terminal.Properties["computer_addressed_by"] != "name" {
		t.Fatalf("terminal event %s lost name addressing: %+v", terminal.Event, terminal.Properties)
	}
}
