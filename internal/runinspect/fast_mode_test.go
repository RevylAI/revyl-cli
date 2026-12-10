package runinspect

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/revyl/cli/internal/api"
)

func TestSkippedByFastModeOnlyForSettledFastIOSRunsWithoutSkippedArtifacts(t *testing.T) {
	const settledFastIOS = `"platform":"ios","diagnostics_mode":"fast","completed_at":"2026-12-08T05:01:39Z","session_status":"completed"`
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"settled fast iOS run", settledFastIOS, true},
		{"backend that predates the field", `"platform":"ios","completed_at":"2026-12-08T05:01:39Z","session_status":"completed"`, false},
		{"standard run", `"platform":"ios","diagnostics_mode":"standard","completed_at":"2026-12-08T05:01:39Z","session_status":"completed"`, false},
		{"android run", `"platform":"android","diagnostics_mode":"fast","completed_at":"2026-12-08T05:01:39Z","session_status":"completed"`, false},
		{"run still in progress", `"platform":"ios","diagnostics_mode":"fast","session_status":"running"`, false},
		{"completed run whose session is still active", `"platform":"ios","diagnostics_mode":"fast","completed_at":"2026-12-08T05:01:39Z","session_status":"running"`, false},
		{"worker that ignored fast and uploaded metrics", settledFastIOS + `,"hardware_metrics_url":"https://example.invalid/perf"`, false},
		{"worker that ignored fast and uploaded network", settledFastIOS + `,"network_requests_url":"https://example.invalid/net"`, false},
		{"worker that ignored fast and uploaded device state", settledFastIOS + `,"device_state_url":"https://example.invalid/state"`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"id":"report-fixture","session_id":"session-fixture","steps":[],` + tc.body + `}`
			client := api.NewClientWithBaseURL("fixture", "http://backend.invalid")
			client.SetHTTPClient(&http.Client{Transport: reportFixture(body)})

			report, err := FetchReportReference(context.Background(), client, "session-fixture", "session")

			if err != nil {
				t.Fatal(err)
			}
			if got := report.SkippedByFastMode(); got != tc.want {
				t.Fatalf("SkippedByFastMode() = %v, want %v for %+v", got, tc.want, report)
			}
		})
	}
}

type reportFixture string

func (body reportFixture) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(body))),
	}, nil
}
