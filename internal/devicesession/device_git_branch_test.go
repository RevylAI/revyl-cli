package devicesession

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/revyl/cli/internal/api"
)

func TestTestBackedDeviceStartForwardsHintWithoutResolvingSavedChoice(t *testing.T) {
	var body map[string]any
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/telemetry/cli-traces" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path != "/api/v1/execution/start_device" {
			t.Errorf("client tried to resolve server-owned saved choice: %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"detail":"validation-only boundary"}`))
	}))
	defer backend.Close()
	manager := NewDeviceSessionManager(api.NewClientWithBaseURL("test", backend.URL), "")
	_, _, err := manager.StartSession(context.Background(), StartSessionOptions{Platform: "android", TestID: "test", GitBranchName: "feature/context"})
	if err == nil || body["git_branch_name"] != "feature/context" || body["test_id"] != "test" {
		t.Fatalf("body=%#v err=%v", body, err)
	}
}
