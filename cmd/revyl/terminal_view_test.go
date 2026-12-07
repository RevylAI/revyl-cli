package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/termview"
)

func TestTerminalViewStatusNamesTheRendererAndWhetherInputWasSent(t *testing.T) {
	cases := []struct {
		summary termview.Summary
		want    string
	}{
		{termview.Summary{Renderer: termview.RendererKitty, Inputs: 3}, "terminal_kitty_interacted"},
		{termview.Summary{Renderer: termview.RendererBlocks}, "terminal_blocks_watched"},
		{termview.Summary{}, "terminal_unknown_watched"},
	}
	for _, tc := range cases {
		if got := terminalViewStatus(tc.summary); got != tc.want {
			t.Fatalf("terminalViewStatus(%+v) = %q, want %q", tc.summary, got, tc.want)
		}
	}
}

type recordedWorkerCall struct {
	path string
	body map[string]any
}

func newDeviceViewTargetForTest(t *testing.T, inputStatus func(call int) int) (*deviceViewTarget, func() []recordedWorkerCall) {
	t.Helper()
	withWorkingDirectory(t, t.TempDir())
	t.Setenv("REVYL_API_KEY", "test-key")
	t.Setenv(sessionIDEnvVar, "")
	var mu sync.Mutex
	var calls []recordedWorkerCall
	inputCalls := 0
	proxy := "/api/v1/execution/device-proxy/" + flowWorkflowRunID
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/execution/device-sessions/" + flowSessionID:
			fmt.Fprintf(w, `{"id":%q,"org_id":"org-1","platform":"ios","status":"running","workflow_run_id":%q,"screen_width":402,"screen_height":874}`, flowSessionID, flowWorkflowRunID)
		case proxy + "/tap", proxy + "/input", proxy + "/swipe":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			path := r.URL.Path[len(proxy):]
			mu.Lock()
			calls = append(calls, recordedWorkerCall{path: path, body: body})
			status := http.StatusOK
			if path == "/input" {
				inputCalls++
				status = inputStatus(inputCalls)
			}
			mu.Unlock()
			if status == http.StatusConflict {
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{"detail": "This device cannot check which field has focus: pass x and y", "code": "focused_input_unavailable"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "latency_ms": 5})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	cmd := newStopTestCommand(t, "-s", flowSessionID)
	cmd.SetContext(context.Background())
	mgr, err := getDeviceSessionMgr(cmd)
	if err != nil {
		t.Fatal(err)
	}
	session, err := resolveSessionTarget(cmd, mgr)
	if err != nil {
		t.Fatal(err)
	}
	return &deviceViewTarget{mgr: mgr, session: session, width: 402, height: 874}, func() []recordedWorkerCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedWorkerCall(nil), calls...)
	}
}

func TestDeviceViewTypingFallsBackToTheLastTappedPointWhenFocusCannotBeChecked(t *testing.T) {
	target, calls := newDeviceViewTargetForTest(t, func(call int) int {
		if call == 1 {
			return http.StatusConflict
		}
		return http.StatusOK
	})
	ctx := context.Background()

	if err := target.Tap(ctx, 120, 300); err != nil {
		t.Fatal(err)
	}
	if err := target.TypeText(ctx, "hello"); err != nil {
		t.Fatalf("TypeText error = %v", err)
	}

	got := calls()
	if len(got) != 3 || got[0].path != "/tap" || got[1].path != "/input" || got[2].path != "/input" {
		t.Fatalf("worker calls = %+v, want tap then two inputs", got)
	}
	if _, hasX := got[1].body["x"]; hasX || got[1].body["clear_first"] != false || got[1].body["text"] != "hello" {
		t.Fatalf("first input = %v, want focused input without a point that keeps the field's text", got[1].body)
	}
	if got[2].body["x"] != float64(120) || got[2].body["y"] != float64(300) || got[2].body["clear_first"] != false {
		t.Fatalf("fallback input = %v, want the last tapped point", got[2].body)
	}
}

func TestDeviceViewTypingWithoutATapReportsTheRefusal(t *testing.T) {
	target, calls := newDeviceViewTargetForTest(t, func(int) int { return http.StatusConflict })

	if err := target.TypeText(context.Background(), "hello"); err == nil {
		t.Fatal("TypeText succeeded although the device refused focused input and nothing was tapped")
	}
	if got := calls(); len(got) != 1 {
		t.Fatalf("worker calls = %+v, want the one refused input and no retry", got)
	}
}

func TestDeviceViewScrollSwipesAgainstTheContentDirection(t *testing.T) {
	target, calls := newDeviceViewTargetForTest(t, func(int) int { return http.StatusOK })
	ctx := context.Background()

	if err := target.Scroll(ctx, 200, 400, "down", 3); err != nil {
		t.Fatal(err)
	}
	if err := target.Drag(ctx, 200, 700, 210, 200); err != nil {
		t.Fatal(err)
	}

	got := calls()
	if len(got) != 2 || got[0].body["direction"] != "up" || got[1].body["direction"] != "up" || got[1].body["x"] != float64(200) || got[1].body["y"] != float64(700) {
		t.Fatalf("swipes = %+v, want scroll down and an upward drag to swipe up from the press point", got)
	}
}

func TestComputerViewTreatsAnInaccessibleComputerAsFinalAndNamesTheNextStep(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail":"inaccessible"}`))
	}))
	t.Cleanup(server.Close)
	target := &computerViewTarget{client: api.NewClientWithBaseURL("test-key", server.URL), id: uuid.New()}

	_, err := target.Capture(context.Background())

	if err == nil || !strings.Contains(err.Error(), "revyl computer list") {
		t.Fatalf("Capture error = %v, want a hint to list computers", err)
	}
	if !target.CaptureFailureIsFinal(err) {
		t.Fatal("an inaccessible computer was treated as a transient capture failure")
	}
}

func TestComputerViewRetriesAServerErrorScreenshot(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(server.Close)
	target := &computerViewTarget{client: api.NewClientWithBaseURL("test-key", server.URL), id: uuid.New()}

	_, err := target.Capture(context.Background())

	if err == nil || target.CaptureFailureIsFinal(err) {
		t.Fatalf("Capture error = %v, want a transient failure the viewer retries", err)
	}
}

func TestTmuxFeaturesIncludeSixelOnlyForTheSixelFeature(t *testing.T) {
	cases := map[string]bool{
		"256,bpaste,clipboard,mouse,RGB,sixel,title\n": true,
		"256,bpaste,clipboard,mouse,RGB,title\n":       false,
		"":                                             false,
	}
	for features, want := range cases {
		if got := tmuxFeaturesIncludeSixel(features); got != want {
			t.Errorf("tmuxFeaturesIncludeSixel(%q) = %v, want %v", features, got, want)
		}
	}
}

func TestDeviceViewRefusesAnIOSSessionWithoutAScreenSizeInPoints(t *testing.T) {
	if err := requireDeviceViewInputSize("ios", 0, 0); err == nil || !strings.Contains(err.Error(), "points") {
		t.Fatalf("iOS without a size: error = %v, want a refusal naming points", err)
	}
	if err := requireDeviceViewInputSize("ios", 440, 956); err != nil {
		t.Fatalf("iOS with a size: error = %v", err)
	}
	if err := requireDeviceViewInputSize("android", 0, 0); err != nil {
		t.Fatalf("Android without a size: error = %v, want the pixel fallback allowed", err)
	}
}
