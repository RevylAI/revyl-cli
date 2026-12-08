package sse

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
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

func TestWorkflowPollLabelsChildrenFirstSeenAtCompletion(t *testing.T) {
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workflows/status/run":
			if polls.Add(1) == 1 {
				fmt.Fprint(w, `{"status":"queued","total_tests":1}`)
				return
			}
			fmt.Fprint(w, `{"status":"completed","total_tests":1,"child_tasks":[{"id":"a","test_id":"one","success":true}]}`)
		case "/api/v1/workflows/share/unified-report":
			fmt.Fprint(w, `{"child_tasks":[{"task_id":"a","test_name":"Login","platform":"iOS"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	monitor := Monitor{backendURL: server.URL, timeout: 10}
	final, err := monitor.MonitorWorkflowWithMode(t.Context(), "run", "definition", MonitoringModePolling, nil)
	if err != nil || final == nil || len(final.ChildTests) != 1 {
		t.Fatalf("final status = %+v, err = %v", final, err)
	}
	if child := final.ChildTests[0]; child.TestName != "Login" || child.Platform != "iOS" {
		t.Fatalf("missing final test labels: %+v", child)
	}
}
