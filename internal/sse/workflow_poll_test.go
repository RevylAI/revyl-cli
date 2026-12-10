package sse

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWorkflowPollUsesReportLabelsButLiveExecutionResults(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workflows/status/run":
			fmt.Fprint(w, `{"status":"running","total_tests":2,"child_tasks":[
				{"id":"a","test_id":"one","status":"completed","success":true},
				{"id":"b","test_id":"two","status":"queued"}]}`)
		case "/api/v1/workflows/share/unified-report":
			fmt.Fprint(w, `{"child_tasks":[
				{"task_id":"b","test_name":"Search","platform":"Android","success":true},
				{"task_id":"a","test_name":"Login","platform":"iOS"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	monitor := Monitor{backendURL: server.URL, timeout: 5}
	snapshot, _ := monitor.MonitorWorkflowWithMode(ctx, "run", "definition", MonitoringModePolling, func(*WorkflowStatus) { cancel() })
	if snapshot == nil || len(snapshot.ChildTests) != 2 {
		t.Fatalf("missing progress: %+v", snapshot)
	}
	login, search := snapshot.ChildTests[0], snapshot.ChildTests[1]
	if login.TestName != "Login" || login.Platform != "iOS" || login.Success == nil || !*login.Success ||
		search.TestName != "Search" || search.Status != "queued" || search.Success != nil {
		t.Fatalf("mixed progress snapshots: %+v", snapshot.ChildTests)
	}
}
