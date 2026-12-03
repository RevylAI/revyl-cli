package devicesession

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/revyl/cli/internal/api"
)

func TestSessionStartedWithOrientationOrFoldStateIsStoppableFromThisDirectory(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts StartSessionOptions
	}{
		{"landscape android", StartSessionOptions{Platform: "android", InitialOrientation: "landscape"}},
		{"folded iPhone Duo", StartSessionOptions{Platform: "ios", DeviceModel: "iPhone Duo", InitialFoldState: "folded", InitialOrientation: "portrait"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stops atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/start_device":
					_, _ = w.Write([]byte(`{"workflow_run_id":"` + startIDWorkflowRunID + `","session_id":"` + startIDSessionID + `"}`))
				case r.URL.Path == "/api/v1/execution/streaming/worker-connection/"+startIDWorkflowRunID:
					_, _ = w.Write([]byte(`{"status":"ready","workflow_run_id":"` + startIDWorkflowRunID + `","worker_ws_url":"ws://` + r.Host + `/ws/stream?token=test"}`))
				case r.URL.Path == "/api/v1/execution/device-proxy/"+startIDWorkflowRunID+"/health":
					_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
				case r.URL.Path == "/api/v1/execution/device/status/cancel/"+startIDWorkflowRunID:
					stops.Add(1)
					_, _ = w.Write([]byte(`{"success":true,"session_settled":true,"device_released":true}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			dir := t.TempDir()
			client := api.NewClientWithBaseURL("test-key", server.URL)
			mgr := NewDeviceSessionManager(client, dir)
			index, session, err := mgr.StartSession(context.Background(), tc.opts)
			if err != nil {
				t.Fatalf("StartSession() error = %v", err)
			}
			mgr.StopIdleTimer(index)

			reloaded := NewDeviceSessionManager(client, dir)
			reloaded.loadLocalCache()
			if !mgr.StartedOrSelectedHere(session) || !reloaded.StartedOrSelectedHere(reloaded.GetSession(index)) {
				t.Fatal("a session started here is not marked started here")
			}
			result, err := reloaded.StopAllSessions(context.Background())
			if err != nil || len(result.Results) != 1 || len(result.NotStartedHereSessionIDs) != 0 || stops.Load() != 1 {
				t.Fatalf("stop-all = %+v, %v with %d stops; want the started session stopped", result, err, stops.Load())
			}
		})
	}
}
