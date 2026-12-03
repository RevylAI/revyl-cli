package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
)

func TestListDeviceSessionsDisplayPreservesJSON(t *testing.T) {
	for _, platform := range []string{"ios", "android", "web", "linux", ""} {
		t.Run(platform, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/entity/users/get_user_uuid":
					_, _ = w.Write([]byte(`{"org_id":"fixture-org","email":"fixture@example.test"}`))
				case "/api/v1/execution/device-sessions/active":
					_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []map[string]any{{"id": "fixture-session", "platform": platform, "app_name": "Example App", "user_email": "fixture@example.test"}}})
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(backend.Close)
			manager := devicesession.NewDeviceSessionManager(api.NewClientWithBaseURL("fixture-key", backend.URL), "")
			manager.SetOrgInfo("fixture-org", "")
			manager.SeedSessionsForTest(0, map[int]*devicesession.DeviceSession{0: {Index: 0, SessionID: "fixture-session", Platform: platform, StartedAt: time.Now().Add(-time.Minute), LastActivity: time.Now().Add(-time.Second), IdleTimeout: time.Minute}})
			srv := &Server{sessionMgr: manager}
			server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "display-test", Version: "test"}, nil)
			mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "list_device_sessions"}, srv.handleListDeviceSessions)
			serverTransport, clientTransport := mcpsdk.NewInMemoryTransports()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			serverSession, err := server.Connect(ctx, serverTransport, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer serverSession.Close()
			client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "display-test", Version: "test"}, nil)
			clientSession, err := client.Connect(ctx, clientTransport, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer clientSession.Close()
			result, err := clientSession.CallTool(ctx, &mcpsdk.CallToolParams{Name: "list_device_sessions", Arguments: map[string]any{}})
			if err != nil || result.IsError {
				t.Fatalf("list result = %+v, %v", result, err)
			}
			var textJSON map[string]any
			if err := json.Unmarshal([]byte(result.Content[0].(*mcpsdk.TextContent).Text), &textJSON); err != nil {
				t.Fatalf("first text content stopped being JSON: %v", err)
			}
			if !reflect.DeepEqual(textJSON, result.StructuredContent) {
				t.Fatal("JSON text differs from structured output")
			}
			item := textJSON["sessions"].([]any)[0].(map[string]any)
			if item["platform"] != platform || len(item) != 8 || len(textJSON) != 3 {
				t.Fatalf("JSON contract changed: %+v", textJSON)
			}
			wantLabel := ""
			if platform == "web" {
				wantLabel = "Session 0: Web · Chrome · Example App"
			} else if platform == "" {
				wantLabel = "Session 0: Unknown"
			}
			if wantLabel == "" {
				if len(result.Content) != 1 {
					t.Fatal("existing phone or unknown-platform content changed")
				}
			} else if len(result.Content) != 2 || result.Content[1].(*mcpsdk.TextContent).Text != wantLabel {
				t.Fatalf("missing display label %q: %+v", wantLabel, result.Content)
			}
			if strings.Contains(result.Content[0].(*mcpsdk.TextContent).Text, "Example App") {
				t.Fatal("app display name leaked into JSON")
			}
		})
	}
}
