package timing

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func readEvents(t *testing.T, path string) []Event {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open timings: %v", err)
	}
	defer file.Close()
	var events []Event
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var event Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatalf("decode timing line: %v", err)
		}
		events = append(events, event)
	}
	return events
}

func TestRouteCollapsesIdentifierSegments(t *testing.T) {
	cases := map[string]string{
		"/api/v1/apps/0b1c6d2e-8a5f-4c1e-9b0a-3f2e1d0c9b8a":   "/api/v1/apps/{id}",
		"/api/v1/atlas/v2/apps/abc123/observations/42":        "/api/v1/atlas/v2/apps/{id}/observations/{id}",
		"/api/v1/reports-v3/reports/by-session/s%20x/context": "/api/v1/reports-v3/reports/by-session/{id}/context",
		"/health_check": "/health_check",
	}
	for path, want := range cases {
		if got := Route(path); got != want {
			t.Errorf("Route(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestTransportIsUnchangedWithoutTimingPath(t *testing.T) {
	t.Setenv(pathEnv, "")
	if Transport(nil) != nil {
		t.Fatal("expected the default transport to stay in place")
	}
}

func TestTransportRecordsOneRequestWithItsResponseSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timings.jsonl")
	t.Setenv(pathEnv, path)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte("hello"))
	}))
	defer server.Close()
	client := &http.Client{Transport: Transport(nil)}
	response, err := client.Get(server.URL + "/api/v1/apps/0b1c6d2e-8a5f-4c1e-9b0a-3f2e1d0c9b8a?secret=x")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	_, _ = io.ReadAll(response.Body)
	_ = response.Body.Close()
	RecordProcess()

	events := readEvents(t, path)
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	request := events[0]
	if request.Event != "request" || request.Method != "GET" || request.Route != "/api/v1/apps/{id}" || request.Status != 200 {
		t.Fatalf("unexpected request event: %+v", request)
	}
	if request.ResponseBytes == nil || *request.ResponseBytes != 5 || request.FirstByteMs == nil || request.EndUnixMs < request.StartUnixMs {
		t.Fatalf("request timing incomplete: %+v", request)
	}
	if events[1].Event != "process" || events[1].EndUnixMs < events[1].StartUnixMs {
		t.Fatalf("unexpected process event: %+v", events[1])
	}
}
