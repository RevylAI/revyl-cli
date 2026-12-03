package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/revyl/cli/internal/api"
)

func TestPhoneKeyWireCompatibility(t *testing.T) {
	for _, platform := range []string{"ios", "android"} {
		for _, tc := range []struct{ raw, key string }{{"enter", "ENTER"}, {" RETURN ", "ENTER"}, {"Backspace", "BACKSPACE"}, {"DELETE", "BACKSPACE"}} {
			t.Run(platform+"/"+tc.raw, func(t *testing.T) {
				calls := 0
				manager, session := runtimeTokenManager(t, func(w http.ResponseWriter, r *http.Request) {
					calls++
					if !strings.HasSuffix(r.URL.Path, "/key") {
						t.Errorf("unexpected path %s", r.URL.Path)
					}
					body, _ := io.ReadAll(r.Body)
					if string(body) != `{"key":"`+tc.key+`"}` {
						t.Errorf("phone body changed: %s", body)
					}
					_, _ = w.Write([]byte(`{"Success":true,"action":"legacy-key"}`))
				})
				session.Platform = platform
				server := &Server{sessionMgr: manager}
				_, output, err := server.handleDeviceKey(context.Background(), nil, DeviceKeyInput{Key: tc.raw})
				if err != nil || !output.Success || output.Key != tc.key || calls != 1 {
					t.Fatalf("phone key = %+v, %v, calls=%d", output, err, calls)
				}
			})
		}
	}
}

func TestWebActionMCPPhoneRefusal(t *testing.T) {
	for _, platform := range []string{"ios", "android"} {
		manager, session := runtimeTokenManager(t, func(w http.ResponseWriter, r *http.Request) {
			t.Error("phone refusal sent an action or grounding request")
		})
		session.Platform = platform
		server := &Server{sessionMgr: manager}
		_, scroll, err := server.handleDeviceScroll(context.Background(), nil, DeviceScrollInput{Direction: "down", Target: "fixture target"})
		if err != nil || scroll.Success || !strings.Contains(scroll.Error, "scroll is not supported on this platform") {
			t.Fatalf("phone scroll=%+v, %v", scroll, err)
		}
		_, selected, err := server.handleDeviceSelect(context.Background(), nil, DeviceSelectInput{OptionLabel: "Valid", Target: "fixture target"})
		if err != nil || selected.Success || !strings.Contains(selected.Error, "select is not supported on this platform") {
			t.Fatalf("phone select=%+v, %v", selected, err)
		}
	}
}

func TestWebViewportScrollPreservesScreenshotAnchor(t *testing.T) {
	calls := 0
	manager, session := runtimeTokenManager(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body api.DeviceScrollRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if body.X != nil || body.Y != nil || body.ScreenToken != "fixture-runtime-token" || body.DY != 600 {
			t.Errorf("viewport scroll lost screenshot anchor: %+v", body)
		}
		_, _ = w.Write([]byte(`{"success":true,"action":"scroll"}`))
	})
	manager.SeedScreenAnchorForTest(session.Index, "screen-0-1", "fixture-runtime-token", session.SessionID)
	server := &Server{sessionMgr: manager}
	_, result, err := server.handleDeviceScroll(context.Background(), nil, DeviceScrollInput{
		Direction: "down", ScreenToken: "screen-0-1", SessionID: session.SessionID,
	})
	if err != nil || !result.Success || calls != 1 {
		t.Fatalf("anchored viewport scroll = %+v, %v, calls=%d", result, err, calls)
	}
}

func TestWebActionMCPHandlers(t *testing.T) {
	zero := 0
	manager, session := runtimeTokenManager(t, func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		action := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if action == "scroll" && request["dy"] != float64(600) {
			t.Errorf("default scroll=%+v", request)
		}
		_, _ = w.Write([]byte(`{"success":true,"action":"` + action + `"}`))
	})
	server := &Server{sessionMgr: manager}
	_, key, err := server.handleDeviceKey(context.Background(), nil, DeviceKeyInput{Key: "Meta+K", SessionID: session.SessionID})
	if err != nil || !key.Success || key.Key != "meta+k" {
		t.Fatalf("key handler=%+v, %v", key, err)
	}
	_, scroll, err := server.handleDeviceScroll(context.Background(), nil, DeviceScrollInput{Direction: "down", SessionID: session.SessionID})
	if err != nil || !scroll.Success {
		t.Fatalf("scroll handler=%+v, %v", scroll, err)
	}
	_, selected, err := server.handleDeviceSelect(context.Background(), nil, DeviceSelectInput{OptionLabel: "Valid", X: &zero, Y: &zero, SessionID: session.SessionID})
	if err != nil || !selected.Success {
		t.Fatalf("select handler=%+v, %v", selected, err)
	}
	_, scroll, err = server.handleDeviceScroll(context.Background(), nil, DeviceScrollInput{Direction: "down", Amount: &zero})
	if err != nil || scroll.Success {
		t.Fatalf("zero scroll handler=%+v, %v", scroll, err)
	}
}

func TestWebActionToolsRegisteredWithBoundedSchemas(t *testing.T) {
	prepareServerAuthTest(t)
	t.Setenv("REVYL_API_KEY", "fixture-key")
	for _, profile := range []Profile{ProfileCore, ProfileFull} {
		t.Run(string(profile), func(t *testing.T) {
			server, err := NewServer("test", false, WithProfile(profile))
			if err != nil {
				t.Fatal(err)
			}
			tools := listServerTools(t, server)
			for _, action := range []string{"key", "scroll", "select"} {
				tool := serverToolByName(t, tools, "device_"+action)
				data, err := json.Marshal(tool.InputSchema)
				if err != nil {
					t.Fatal(err)
				}
				var schema struct {
					Properties map[string]map[string]any `json:"properties"`
					Required   []string                  `json:"required"`
					OneOf      []any                     `json:"oneOf"`
				}
				if err := json.Unmarshal(data, &schema); err != nil {
					t.Fatal(err)
				}
				if schema.Properties["session_id"] == nil || schema.Properties["session_index"] == nil {
					t.Error("missing session selectors")
				}
				if action == "key" {
					if schema.Properties["key"]["maxLength"] != float64(64) || !reflect.DeepEqual(schema.Required, []string{"key"}) {
						t.Errorf("key schema=%s", data)
					}
					continue
				}
				if schema.Properties["x"]["type"] != "integer" || schema.Properties["x"]["maximum"] != float64(11520) || schema.Properties["y"]["maximum"] != float64(6480) {
					t.Errorf("coordinate schema=%s", data)
				}
				if action == "scroll" {
					if schema.Properties["amount"]["minimum"] != float64(1) || schema.Properties["amount"]["maximum"] != float64(16384) || schema.Properties["amount"]["default"] != float64(600) || len(schema.OneOf) != 3 {
						t.Errorf("scroll schema=%s", data)
					}
					if !reflect.DeepEqual(schema.Properties["direction"]["enum"], []any{"up", "down", "left", "right"}) {
						t.Error("missing direction enum")
					}
				} else if schema.Properties["option_label"]["minLength"] != float64(1) || schema.Properties["option_label"]["maxLength"] != float64(256) || len(schema.OneOf) != 2 {
					t.Errorf("select schema=%s", data)
				}
			}
		})
	}
}

func TestWebActionMCPSchemaRejectsInvalidArguments(t *testing.T) {
	prepareServerAuthTest(t)
	t.Setenv("REVYL_API_KEY", "fixture-key")
	server, err := NewServer("test", false, WithProfile(ProfileFull))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	clientTransport, serverTransport := mcpsdk.NewInMemoryTransports()
	serverSession, err := server.mcpServer.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "schema-test", Version: "test"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()
	for _, tc := range []struct{ name, arguments string }{
		{"scroll", `{"direction":"down","amount":0}`},
		{"scroll", `{"direction":"diagonal"}`},
		{"scroll", `{"direction":"down","amount":1.5}`},
		{"scroll", `{"direction":"down","x":0}`},
		{"scroll", `{"direction":"down","x":0,"y":0,"target":"fixture target"}`},
		{"select", `{"option_label":"Valid"}`},
		{"select", `{"option_label":"","x":0,"y":0}`},
		{"select", `{"option_label":"Valid","x":11521,"y":0}`},
		{"key", `{"key":1}`},
	} {
		result, err := clientSession.CallTool(ctx, &mcpsdk.CallToolParams{Name: "device_" + tc.name, Arguments: json.RawMessage(tc.arguments)})
		if err == nil && !result.IsError {
			t.Errorf("schema accepted %s %s", tc.name, tc.arguments)
		}
	}
}
