package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
)

func runtimeTokenManager(t *testing.T, handler http.HandlerFunc) (*devicesession.DeviceSessionManager, *devicesession.DeviceSession) {
	t.Helper()
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)
	manager := devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("fixture-key", backend.URL), t.TempDir())
	session := &devicesession.DeviceSession{Index: 0, SessionID: "fixture-session", WorkflowRunID: "fixture-workflow", Platform: "web", IdleTimeout: 10 * time.Minute}
	manager.SeedSessionsForTest(0, map[int]*devicesession.DeviceSession{0: session})
	manager.StopIdleTimer(0)
	return manager, session
}

func TestRuntimeResolvedTokenFlowsThroughMCPInputBodies(t *testing.T) {
	for _, action := range []string{"tap", "double_tap", "longpress", "input", "swipe", "clear_text"} {
		t.Run(action, func(t *testing.T) {
			inputs := 0
			manager, _ := runtimeTokenManager(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/resolve_target") {
					_, _ = w.Write([]byte(`{"found":true,"x":12,"y":34,"screen_token":"fixture-runtime-observation"}`))
					return
				}
				if !strings.HasSuffix(r.URL.Path, "/"+action) {
					t.Errorf("unexpected action path %s", r.URL.Path)
				}
				var body map[string]any
				if json.NewDecoder(r.Body).Decode(&body) != nil || body["screen_token"] != "fixture-runtime-observation" || body["x"] != float64(12) || body["y"] != float64(34) {
					t.Error("action lost its immutable resolved observation")
				}
				inputs++
				_, _ = w.Write([]byte(`{"success":true}`))
			})
			server := &Server{sessionMgr: manager}
			ctx := context.Background()
			switch action {
			case "tap":
				_, _, _ = server.handleDeviceTap(ctx, nil, DeviceTapInput{Target: "fixture target"})
			case "double_tap":
				_, _, _ = server.handleDeviceDoubleTap(ctx, nil, DeviceDoubleTapInput{Target: "fixture target"})
			case "longpress":
				_, _, _ = server.handleDeviceLongPress(ctx, nil, DeviceLongPressInput{Target: "fixture target"})
			case "input":
				_, _, _ = server.handleDeviceType(ctx, nil, DeviceTypeInput{Target: "fixture target", Text: "fixture input"})
			case "swipe":
				_, _, _ = server.handleDeviceSwipe(ctx, nil, DeviceSwipeInput{Target: "fixture target", Direction: "up"})
			case "clear_text":
				_, _, _ = server.handleDeviceClearText(ctx, nil, DeviceClearTextInput{Target: "fixture target"})
			}
			if inputs != 1 {
				t.Fatalf("physical action requests = %d, want one", inputs)
			}
		})
	}
}

func runtimeReadyFixturePNG(t *testing.T) []byte {
	t.Helper()
	var output bytes.Buffer
	if err := png.Encode(&output, image.NewRGBA(image.Rect(0, 0, 1280, 800))); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

const webFixtureAppID = "11111111-1111-4111-8111-111111111111"
const webFixtureBuildID = "22222222-2222-4222-8222-222222222222"

func runtimeProjectedSessionDetail(sessionID, status string) map[string]any {
	detail := map[string]any{"id": sessionID, "org_id": "fixture-org", "platform": "web", "status": status, "build_id": webFixtureBuildID}
	if status == "running" {
		detail["viewer_kind"] = string(api.DeviceSessionDetailResponseViewerKindWhep)
		detail["workflow_run_id"] = startIDWorkflowRunID
	}
	return detail
}

func serveWebFixtureBuild(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/api/v1/apps/" + webFixtureAppID:
		_ = json.NewEncoder(w).Encode(map[string]any{"id": webFixtureAppID, "platform": "Web", "versions_count": 1, "latest_version": "1", "current_version": "1"})
	case "/api/v1/apps/builds/" + webFixtureBuildID:
		_ = json.NewEncoder(w).Encode(map[string]any{"id": webFixtureBuildID, "app_id": webFixtureAppID, "artifact_kind": "web_external"})
	default:
		return false
	}
	return true
}
