package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
)

const (
	targetSessionID     = "9f3c1a2b-4d5e-4f60-8a71-b2c3d4e5f607"
	targetWorkflowRunID = "33333333-3333-3333-3333-333333333333"

	targetScreenWidth  = 440
	targetScreenHeight = 956
)

const (
	startIDWorkflowRunID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb1"
	startIDSessionID     = "cccccccc-cccc-4ccc-8ccc-ccccccccccc1"
)

type startIDCallCounts struct {
	active atomic.Int32
	lookup atomic.Int32
}

func newStartSessionIDServer(t *testing.T, startBody string, counts *startIDCallCounts) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/start_device":
			_, _ = w.Write([]byte(startBody))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/streaming/worker-connection/"+startIDWorkflowRunID:
			_, _ = w.Write([]byte(`{"status":"ready","workflow_run_id":"` + startIDWorkflowRunID + `","worker_ws_url":"ws://` + r.Host + `/ws/stream?token=test"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/device-proxy/"+startIDWorkflowRunID+"/health":
			_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/device-sessions/active":
			counts.active.Add(1)
			_, _ = w.Write([]byte(`{"org_id":"org-1","sessions":[]}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/execution/device-sessions/by-workflow-run/"):
			counts.lookup.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
}

type storedSessionRegistry struct {
	Sessions []*devicesession.DeviceSession `json:"sessions"`
}

func readStoreTestState(t *testing.T, workDir string) storedSessionRegistry {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(workDir, ".revyl", "device-sessions.json"))
	if err != nil {
		t.Fatalf("read device-sessions.json: %v", err)
	}
	var state storedSessionRegistry
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("unmarshal device-sessions.json: %v", err)
	}
	return state
}

func seededManager(apiClient *api.Client, workDir string, active int, sessions map[int]*devicesession.DeviceSession) *devicesession.DeviceSessionManager {
	manager := devicesession.NewDeviceSessionManager(apiClient, workDir)
	manager.SeedSessionsForTest(active, sessions)
	return manager
}
