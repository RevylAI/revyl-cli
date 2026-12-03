package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/execution"
)

const resultListsTestID = "11111111-1111-4111-8111-111111111111"

func newEmptyResultListsServer(t *testing.T) *Server {
	t.Helper()
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/tests/tags/tests/"+resultListsTestID:
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/api/v1/tests/tags/tests/"+resultListsTestID+"/sync":
			_, _ = w.Write([]byte(`{"test_id":"` + resultListsTestID + `","tags":[]}`))
		case r.URL.Path == "/api/v1/variables/custom/read_variables":
			_, _ = w.Write([]byte(`{"message":"ok","result":[]}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(apiServer.Close)
	return &Server{apiClient: api.NewClientWithBaseURL("test-api-key", apiServer.URL), workDir: t.TempDir()}
}

func marshalToolOutput(t *testing.T, output any, err error) string {
	t.Helper()
	if err != nil {
		t.Fatalf("tool error: %v", err)
	}
	data, marshalErr := json.Marshal(output)
	if marshalErr != nil {
		t.Fatalf("marshal output: %v", marshalErr)
	}
	return string(data)
}

func TestTestTagAndVariableToolsReturnEmptyListsAsEmptyArrays(t *testing.T) {
	s := newEmptyResultListsServer(t)
	ctx := context.Background()

	cases := []struct {
		name string
		run  func() string
		want string
	}{
		{"get_test_tags", func() string {
			_, out, err := s.handleGetTestTags(ctx, nil, GetTestTagsInput{TestNameOrID: resultListsTestID})
			return marshalToolOutput(t, out, err)
		}, `"tags":[]`},
		{"set_test_tags", func() string {
			_, out, err := s.handleSetTestTags(ctx, nil, SetTestTagsInput{TestNameOrID: resultListsTestID, TagNames: []string{"smoke"}})
			return marshalToolOutput(t, out, err)
		}, `"tags":[]`},
		{"list_variables", func() string {
			_, out, err := s.handleListVariables(ctx, nil, ListVariablesInput{TestNameOrID: resultListsTestID})
			return marshalToolOutput(t, out, err)
		}, `"variables":[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.run()

			if !strings.Contains(got, `"success":true`) || !strings.Contains(got, tc.want) {
				t.Fatalf("output = %s, want success with %s", got, tc.want)
			}
		})
	}
}

func TestGetSessionReportWithoutStepsReturnsAnEmptyStepsArray(t *testing.T) {
	srv, _ := newSessionIDToolServer(t)

	_, output, err := srv.handleGetSessionReport(context.Background(), nil, GetSessionReportInput{SessionID: targetSessionID})
	got := marshalToolOutput(t, output, err)

	if !strings.Contains(got, `"steps":[]`) {
		t.Fatalf("output = %s, want steps as an empty array", got)
	}
}

func TestResultListsKeepEmptyArraysAndOmitListsThatDoNotApply(t *testing.T) {
	cases := []struct {
		name    string
		output  any
		want    []string
		without []string
	}{
		{
			name:   "workflow with no tests",
			output: RunWorkflowOutput{Success: true, Status: "completed", Tests: []execution.WorkflowTestResult{}},
			want:   []string{`"tests":[]`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := marshalToolOutput(t, tc.output, nil)

			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("output = %s, want %s", got, want)
				}
			}
			for _, unwanted := range tc.without {
				if strings.Contains(got, unwanted) {
					t.Errorf("output = %s, want no %s", got, unwanted)
				}
			}
		})
	}
}

func TestDeviceStateQueryListsColumnsAndRowsOnlyForAQueryThatRan(t *testing.T) {
	cases := []struct {
		name       string
		input      DeviceStateQueryInput
		workerBody string
		want       []string
		without    []string
	}{
		{
			name:       "sqlite query with no rows",
			input:      DeviceStateQueryInput{Target: "sqlite", DBPath: "app.db", SQL: "SELECT id FROM users"},
			workerBody: `{"success":true,"platform":"android","cols":["id"],"rows":[],"truncated":false}`,
			want:       []string{`"cols":["id"]`, `"rows":[]`},
		},
		{
			name:       "failed sqlite query",
			input:      DeviceStateQueryInput{Target: "sqlite", DBPath: "app.db", SQL: "SELECT id FROM users"},
			workerBody: `{"success":false,"platform":"ios","cols":[],"rows":[],"truncated":false,"error":"device_state sampler not running"}`,
			without:    []string{`"cols"`, `"rows"`},
		},
		{
			name:       "userdefaults read",
			input:      DeviceStateQueryInput{Target: "userdefaults", PlistPath: "Library/Preferences/app.plist"},
			workerBody: `{"success":true,"platform":"ios","value":1,"found":true}`,
			without:    []string{`"cols"`, `"rows"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.workerBody))
			}))
			defer worker.Close()
			srv := &Server{sessionMgr: seededManager(api.NewClientWithBaseURL("test-api-key", worker.URL), "", 0, map[int]*devicesession.DeviceSession{
				0: {Index: 0, SessionID: "session-1", WorkflowRunID: "wf-1", Platform: "ios"},
			})}

			_, output, err := srv.handleDeviceStateQuery(context.Background(), nil, tc.input)
			got := marshalToolOutput(t, output, err)

			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("output = %s, want %s", got, want)
				}
			}
			for _, unwanted := range tc.without {
				if strings.Contains(got, unwanted) {
					t.Errorf("output = %s, want no %s", got, unwanted)
				}
			}
		})
	}
}
