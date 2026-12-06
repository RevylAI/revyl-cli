package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTestQueryCarriesTheTestsPageCountsAndEachRowsLatestStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/tests/get_tests" {
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tests":[{"id":"t1","name":"Checkout","platform":"ios","tags":[],"last_status":"cancelled","last_execution_time":"2026-10-06T19:54:00Z","last_execution_id":"e1"},{"id":"t2","name":"Login","platform":"ios","tags":[],"last_status":null}],"count":2,"total_count":2,"status_counts":{"total":40,"passing":19,"failing":11,"not_run":10,"running":0}}`))
	}))
	defer server.Close()
	t.Setenv("REVYL_API_KEY", "test-key")
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	cmd := newTestsQueryCommand()
	cmd.SetContext(context.Background())
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--json"})

	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	var result struct {
		StatusCounts *struct{ Total, Passing, Failing int } `json:"status_counts"`
		Tests        []struct {
			LastStatus        *string `json:"last_status"`
			LastExecutionTime *string `json:"last_execution_time"`
			LastExecutionID   *string `json:"last_execution_id"`
		} `json:"tests"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, stdout.String())
	}
	if result.StatusCounts == nil || result.StatusCounts.Total != 40 || result.StatusCounts.Passing != 19 || result.StatusCounts.Failing != 11 {
		t.Fatalf("status_counts = %+v, want the page's 40/19/11", result.StatusCounts)
	}
	if len(result.Tests) != 2 || result.Tests[0].LastStatus == nil || *result.Tests[0].LastStatus != "cancelled" || result.Tests[0].LastExecutionID == nil || result.Tests[1].LastStatus != nil {
		t.Fatalf("rows lost their latest status: %s", stdout.String())
	}
}
