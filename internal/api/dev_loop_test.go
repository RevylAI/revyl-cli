package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPublishDevLoopSnapshotPatchesTheSessionsDevLoopMetadata(t *testing.T) {
	var method, path string
	var body map[string]map[string]map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"id":"s-1","message":"ok","success":true}`))
	}))
	defer server.Close()

	err := NewClientWithBaseURL("key", server.URL).PublishDevLoopSnapshot(
		context.Background(), "s-1", map[string]string{"state": "running"},
	)

	if err != nil {
		t.Fatalf("PublishDevLoopSnapshot: %v", err)
	}
	if method != http.MethodPatch || path != "/api/v1/execution/device-sessions/s-1" {
		t.Fatalf("sent %s %s", method, path)
	}
	if body["source_metadata_patch"]["dev_loop"]["state"] != "running" {
		t.Fatalf("body = %v", body)
	}
}

func TestSendDevLoopHeartbeatPostsTheLaunchTargetAndReadsTheAnswer(t *testing.T) {
	var method, path string
	var body map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"rebuild_requested":true,"requested_at":"2026-11-27T10:00:00Z"}`))
	}))
	defer server.Close()

	answer, err := NewClientWithBaseURL("key", server.URL).SendDevLoopHeartbeat(
		context.Background(), "s-1", map[string]string{"deep_link_url": "exp+shop://x"},
	)

	if err != nil || !answer.RebuildRequested {
		t.Fatalf("answer = %+v, err = %v", answer, err)
	}
	if method != http.MethodPost || path != "/api/v1/execution/device-sessions/s-1/dev-loop/heartbeats" {
		t.Fatalf("sent %s %s", method, path)
	}
	if body["deep_link_url"] != "exp+shop://x" {
		t.Fatalf("body = %v", body)
	}
}

func TestSendDevLoopHeartbeatToAnOldBackendIsANotFoundAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail":"Not Found"}`))
	}))
	defer server.Close()

	_, err := NewClientWithBaseURL("key", server.URL).SendDevLoopHeartbeat(context.Background(), "s-1", map[string]string{})

	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("err = %v", err)
	}
}
