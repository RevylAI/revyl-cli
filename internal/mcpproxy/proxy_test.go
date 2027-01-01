package mcpproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recordedRequest struct {
	body    string
	headers http.Header
}

type fakeEndpoint struct {
	mu       sync.Mutex
	requests []recordedRequest
	handle   func(w http.ResponseWriter, r *http.Request, body []byte)
}

// The fake endpoint authenticates as the hosted endpoint does
// (cognisim_backend/app/services/mcp/authentication.py): a personal revyl_sk_
// key passes; a revyl_sk_ key with no person behind it, or one Revyl does not
// know, gets 403; anything else, such as a browser access token, gets 401.
const (
	personalAPIKey   = "revyl_sk_personal"
	personlessAPIKey = "revyl_sk_personless"
)

func hostedAuthRefusal(authorization string) (status int, body string) {
	token, _ := strings.CutPrefix(authorization, "Bearer ")
	switch {
	case token == personalAPIKey:
		return 0, ""
	case token == "":
		return http.StatusUnauthorized, `{"detail":{"error":"Authorization Error","message":"No authentication provided"}}`
	case token == personlessAPIKey:
		return http.StatusForbidden, `{"detail":{"error":"Authorization Error","message":"Use a personal Revyl API key or sign in with OAuth"}}`
	case strings.HasPrefix(token, "revyl_sk_"):
		return http.StatusForbidden, `{"detail":{"error":"Authorization Error","message":"Revyl rejected this API key."}}`
	}
	return http.StatusUnauthorized, `{"detail":{"error":"Authorization Error","message":"Invalid access token"}}`
}

func (f *fakeEndpoint) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, recordedRequest{body: string(body), headers: r.Header.Clone()})
		f.mu.Unlock()
		if status, refusal := hostedAuthRefusal(r.Header.Get("Authorization")); status != 0 {
			if status == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="https://example.test/.well-known"`)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(refusal))
			return
		}
		f.handle(w, r, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func (f *fakeEndpoint) recorded() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.requests...)
}

func runPump(t *testing.T, endpoint string, stdin io.Reader, mutate func(*Config)) (Outcome, []map[string]any, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cfg := Config{Endpoint: endpoint, Token: personalAPIKey, UserAgent: "revyl-cli/test", Stdin: stdin, Stdout: &stdout, Stderr: &stderr}
	if mutate != nil {
		mutate(&cfg)
	}
	outcome, err := Run(context.Background(), cfg)
	rejected := outcome == OutcomeCredentialRejected || outcome == OutcomeCredentialTypeRefused
	if rejected && !errors.Is(err, ErrCredentialRejected) || !rejected && err != nil {
		t.Fatalf("Run: outcome %q, error %v", outcome, err)
	}
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		if line == "" {
			continue
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(line), &decoded); err != nil {
			t.Fatalf("stdout line is not one JSON message: %q", line)
		}
		lines = append(lines, decoded)
	}
	return outcome, lines, stderr.String()
}

func TestRunForwardsMessagesUntouchedAndCarriesNegotiatedProtocolVersion(t *testing.T) {
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, body []byte) {
		var message incomingMessage
		_ = json.Unmarshal(body, &message)
		switch message.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{\n  \"jsonrpc\": \"2.0\",\n  \"id\": 1,\n  \"result\": {\"protocolVersion\": \"2025-06-18\"}\n}"))
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}`))
		}
	}}
	server := endpoint.serve(t)
	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"claude-code","version":"9"}}}`
	stdin := strings.NewReader(initialize + "\n" + `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")
	outcome, lines, _ := runPump(t, server.URL, stdin, nil)

	if outcome != OutcomeCompleted {
		t.Fatalf("outcome = %q", outcome)
	}
	if len(lines) != 1 || lines[0]["id"] != float64(1) {
		t.Fatalf("stdout = %v, want only the initialize result", lines)
	}
	requests := endpoint.recorded()
	if len(requests) != 2 {
		t.Fatalf("forwarded %d messages, want 2", len(requests))
	}
	first := requests[0]
	if first.body != initialize {
		t.Fatalf("initialize body changed: %s", first.body)
	}
	for header, want := range map[string]string{
		"Authorization":  "Bearer " + personalAPIKey,
		"X-Revyl-Client": "revyl-mcp-serve",
		"Content-Type":   "application/json",
		"Accept":         "application/json, text/event-stream",
	} {
		if got := first.headers.Get(header); got != want {
			t.Fatalf("%s = %q, want %q", header, got, want)
		}
	}
	if got := first.headers.Get("MCP-Protocol-Version"); got != "" {
		t.Fatalf("initialize carried MCP-Protocol-Version %q before negotiation", got)
	}
	if got := requests[1].headers.Get("MCP-Protocol-Version"); got != "2025-06-18" {
		t.Fatalf("later MCP-Protocol-Version = %q, want the negotiated 2025-06-18", got)
	}
}

func TestRunSendsTheSessionIDIssuedOnInitializeOnEveryLaterRequest(t *testing.T) {
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, body []byte) {
		var message incomingMessage
		_ = json.Unmarshal(body, &message)
		w.Header().Set("Content-Type", "application/json")
		switch message.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "session-from-initialize")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}`))
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			w.Header().Set("Mcp-Session-Id", "session-from-a-later-response")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(message.ID) + `,"result":{}}`))
		}
	}}
	server := endpoint.serve(t)
	stdin := strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_device_sessions"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"list_device_sessions"}}`,
	}, "\n") + "\n")
	runPump(t, server.URL, stdin, nil)

	requests := endpoint.recorded()
	if len(requests) != 5 {
		t.Fatalf("forwarded %d messages, want 5", len(requests))
	}
	if got := requests[0].headers.Values("Mcp-Session-Id"); len(got) != 0 {
		t.Fatalf("initialize carried Mcp-Session-Id %q before the server issued one", got)
	}
	for _, request := range requests[1:] {
		if got := request.headers.Values("Mcp-Session-Id"); len(got) != 1 || got[0] != "session-from-initialize" {
			t.Fatalf("request %s carried Mcp-Session-Id %q, want the one initialize issued", request.body, got)
		}
	}
}

func TestRunSendsTheHostNameOnEveryRequestAsOneSanitizedHeader(t *testing.T) {
	cases := []struct {
		name       string
		clientName string
		want       string
	}{
		{"plain name", "claude-code", "claude-code"},
		{"spaces and punctuation", "Visual Studio Code - Insiders", "Visual-Studio-Code---Insiders"},
		{"header injection", "Cursor\r\nX-Injected: 1", "Cursor-X-Injected-1"},
		{"long name", strings.Repeat("a", 100), strings.Repeat("a", 64)},
		{"nothing allowed", "日本", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				w.WriteHeader(http.StatusAccepted)
			}}
			server := endpoint.serve(t)
			clientName, _ := json.Marshal(tc.clientName)
			stdin := strings.NewReader(`{"jsonrpc":"2.0","method":"initialize","params":{"clientInfo":{"name":` + string(clientName) + `}}}` + "\n" +
				`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")
			runPump(t, server.URL, stdin, nil)

			for i, request := range endpoint.recorded() {
				if got := request.headers.Values(RelayHostHeader); tc.want == "" && len(got) != 0 || tc.want != "" && (len(got) != 1 || got[0] != tc.want) {
					t.Fatalf("request %d %s = %q, want %q", i, RelayHostHeader, got, tc.want)
				}
			}
		})
	}
}

func TestRunTakesTheHostNameFromPerRequestClientInfo(t *testing.T) {
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.WriteHeader(http.StatusAccepted)
	}}
	server := endpoint.serve(t)
	stdin := strings.NewReader(`{"jsonrpc":"2.0","method":"initialize","params":{"clientInfo":{"name":"claude-code"}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/progress","params":{"_meta":{"io.modelcontextprotocol/clientInfo":{"name":"Cursor","version":"3"}}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")
	runPump(t, server.URL, stdin, nil)

	var got []string
	for _, request := range endpoint.recorded() {
		got = append(got, request.headers.Get(RelayHostHeader))
	}
	if strings.Join(got, ",") != "claude-code,Cursor,Cursor" {
		t.Fatalf("%s per request = %q, want claude-code then Cursor", RelayHostHeader, got)
	}
}

func TestRunWritesEachServerSentEventAsOneLine(t *testing.T) {
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\ndata: \"id\":7,\"result\":{}}\n\n"))
	}}
	server := endpoint.serve(t)
	_, lines, _ := runPump(t, server.URL, strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`+"\n"), nil)
	if len(lines) != 1 || lines[0]["id"] != float64(7) {
		t.Fatalf("stdout = %v", lines)
	}
}

func TestRunTurnsCredentialsTheHostedEndpointRefusesIntoJSONRPCErrorsNamingLogin(t *testing.T) {
	cases := []struct {
		name        string
		token       string
		wantOutcome Outcome
		wantText    string
	}{
		{"unknown API key", "revyl_sk_revoked", OutcomeCredentialRejected, "Revyl rejected this credential (HTTP 403)"},
		{"browser access token", "header.payload.signature", OutcomeCredentialRejected, "Revyl rejected this credential (HTTP 401)"},
		{"key with no person", personlessAPIKey, OutcomeCredentialTypeRefused, "does not accept this credential type yet"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := &fakeEndpoint{handle: func(http.ResponseWriter, *http.Request, []byte) {
				t.Errorf("the endpoint served a request authenticated with %q", tc.token)
			}}
			server := endpoint.serve(t)
			outcome, lines, stderr := runPump(t, server.URL, strings.NewReader(`{"jsonrpc":"2.0","id":"a","method":"tools/list"}`+"\n"), func(cfg *Config) {
				cfg.Token = tc.token
			})
			if outcome != tc.wantOutcome {
				t.Fatalf("outcome = %q, want %q", outcome, tc.wantOutcome)
			}
			if len(lines) != 1 || lines[0]["id"] != "a" {
				t.Fatalf("stdout = %v, want one error for request a", lines)
			}
			rpcError, _ := lines[0]["error"].(map[string]any)
			message, _ := rpcError["message"].(string)
			if rpcError["code"] != float64(authErrorCode) || !strings.Contains(message, tc.wantText) || !strings.Contains(message, "revyl auth login") {
				t.Fatalf("error = %v", rpcError)
			}
			if !strings.Contains(stderr, "revyl auth login") {
				t.Fatalf("stderr = %q, want the login hint", stderr)
			}
			if len(endpoint.recorded()) != 1 {
				t.Fatalf("an auth failure was retried or followed")
			}
		})
	}
}

func TestRunNeverRetriesAToolCallAndReportsUpstreamFailure(t *testing.T) {
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("upstream unavailable"))
	}}
	server := endpoint.serve(t)
	_, lines, _ := runPump(t, server.URL, strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"start_device_session"}}`+"\n"), nil)
	if got := len(endpoint.recorded()); got != 1 {
		t.Fatalf("tools/call sent %d times, want 1", got)
	}
	rpcError, _ := lines[0]["error"].(map[string]any)
	if message, _ := rpcError["message"].(string); !strings.Contains(message, "HTTP 502") {
		t.Fatalf("error = %v", rpcError)
	}
}

func TestRunPassesThroughAJSONRPCErrorBodyOnAnErrorStatus(t *testing.T) {
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":4,"error":{"code":-32602,"message":"bad params"}}`))
	}}
	server := endpoint.serve(t)
	_, lines, _ := runPump(t, server.URL, strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"tools/call"}`+"\n"), nil)
	rpcError, _ := lines[0]["error"].(map[string]any)
	if rpcError["code"] != float64(-32602) {
		t.Fatalf("error = %v, want the server's own error", rpcError)
	}
}

func TestRunAbortsTheHTTPRequestOnCancellationAndWritesNoResponse(t *testing.T) {
	t.Run("number", func(t *testing.T) {
		checkCancellation(t, "9", "9")
	})
	t.Run("escaped request", func(t *testing.T) {
		checkCancellation(t, `"\u0061"`, `"a"`)
	})
	t.Run("escaped cancellation", func(t *testing.T) {
		checkCancellation(t, `"a"`, `"\u0061"`)
	})
}

func checkCancellation(t *testing.T, id, cancelID string) {
	t.Helper()
	aborted := make(chan struct{})
	var forwardedCancels atomic.Int32
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, r *http.Request, body []byte) {
		if strings.Contains(string(body), "notifications/cancelled") {
			forwardedCancels.Add(1)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		select {
		case <-r.Context().Done():
			close(aborted)
		case <-time.After(10 * time.Second):
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + id + `,"result":{}}`))
		}
	}}
	server := endpoint.serve(t)
	stdinReader, stdinWriter := io.Pipe()
	var stdout, stderr bytes.Buffer
	done := make(chan Outcome, 1)
	t.Cleanup(func() { _ = stdinWriter.Close() })
	go func() {
		outcome, _ := Run(context.Background(), Config{Endpoint: server.URL, Token: personalAPIKey, Stdin: stdinReader, Stdout: &stdout, Stderr: &stderr})
		done <- outcome
	}()
	_, _ = stdinWriter.Write([]byte(`{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"screenshot"}}` + "\n"))
	for len(endpoint.recorded()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	_, _ = stdinWriter.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":` + cancelID + `}}` + "\n"))
	select {
	case <-aborted:
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled tools/call kept running")
	}
	_ = stdinWriter.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after stdin closed")
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want nothing for a cancelled request", stdout.String())
	}
	if forwardedCancels.Load() != 1 {
		t.Fatalf("notifications/cancelled forwarded %d times, want 1", forwardedCancels.Load())
	}
}

func TestRunWaitsForInFlightRequestsWhenStdinCloses(t *testing.T) {
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		time.Sleep(50 * time.Millisecond)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":5,"result":{}}`))
	}}
	server := endpoint.serve(t)
	_, lines, _ := runPump(t, server.URL, strings.NewReader(`{"jsonrpc":"2.0","id":5,"method":"ping"}`), nil)
	if len(lines) != 1 || lines[0]["id"] != float64(5) {
		t.Fatalf("stdout = %v, want the response that was in flight at EOF", lines)
	}
}

func TestRunWithoutACredentialAnswersRequestsUpToInitializeNamingLoginAndSendsNothing(t *testing.T) {
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.WriteHeader(http.StatusOK)
	}}
	server := endpoint.serve(t)
	var stdout, stderr bytes.Buffer
	stdin := strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":6,\"method\":\"server/discover\"}\n{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n{\"jsonrpc\":\"2.0\",\"id\":7,\"method\":\"initialize\",\"params\":{}}\n{\"jsonrpc\":\"2.0\",\"id\":8,\"method\":\"tools/list\"}\n")

	outcome, err := Run(context.Background(), Config{Endpoint: server.URL, Stdin: stdin, Stdout: &stdout, Stderr: &stderr})

	if !errors.Is(err, ErrNoCredential) || outcome != OutcomeNoCredential {
		t.Fatalf("outcome = %q err = %v, want %q and ErrNoCredential", outcome, err, OutcomeNoCredential)
	}
	if got := endpoint.recorded(); len(got) != 0 {
		t.Fatalf("sent %d requests upstream without a credential", len(got))
	}
	var reply struct {
		ID    int `json:"id"`
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 || json.Unmarshal([]byte(lines[1]), &reply) != nil {
		t.Fatalf("stdout = %q, want errors for ids 6 and 7 only", stdout.String())
	}
	if reply.ID != 7 || reply.Error.Code != authErrorCode || !strings.Contains(reply.Error.Message, "revyl auth login") {
		t.Fatalf("reply = %+v, want an auth error for id 7 naming revyl auth login", reply)
	}
}

func TestRunRecognizesAPersonalKeyRefusalByItsCodeBeforeItsWording(t *testing.T) {
	cases := []struct {
		name        string
		detail      string
		wantOutcome Outcome
	}{
		{"code", `{"code":"personal_api_key_required","message":"Reworded refusal"}`, OutcomeCredentialTypeRefused},
		{"another code with the old wording", `{"code":"api_key_rejected","message":"Use a personal Revyl API key or sign in with OAuth"}`, OutcomeCredentialRejected},
		{"wording from a backend without codes", `{"message":"Use a personal Revyl API key or sign in with OAuth"}`, OutcomeCredentialTypeRefused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"detail":` + tc.detail + `}`))
			}))
			t.Cleanup(server.Close)

			outcome, lines, _ := runPump(t, server.URL, strings.NewReader(`{"jsonrpc":"2.0","id":"a","method":"tools/list"}`+"\n"), nil)

			if outcome != tc.wantOutcome {
				t.Fatalf("outcome = %q, want %q", outcome, tc.wantOutcome)
			}
			if len(lines) != 1 || lines[0]["error"] == nil {
				t.Fatalf("stdout = %v, want one error", lines)
			}
		})
	}
}

func TestRunWithARefusalAnswersRequestsUpToInitializeWithItAndSendsNothing(t *testing.T) {
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.WriteHeader(http.StatusOK)
	}}
	server := endpoint.serve(t)
	var stdout, stderr bytes.Buffer
	stdin := strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":7,\"method\":\"initialize\",\"params\":{}}\n{\"jsonrpc\":\"2.0\",\"id\":8,\"method\":\"tools/list\"}\n")
	refusal := "REVYL_BACKEND_URL must use https unless it names this computer (localhost)."

	outcome, err := Run(context.Background(), Config{Endpoint: server.URL, Token: personalAPIKey, Refusal: refusal, Stdin: stdin, Stdout: &stdout, Stderr: &stderr})

	if err == nil || err.Error() != refusal || outcome != OutcomeRefused {
		t.Fatalf("outcome = %q err = %v, want %q and the refusal", outcome, err, OutcomeRefused)
	}
	if got := endpoint.recorded(); len(got) != 0 {
		t.Fatalf("sent %d requests upstream despite the refusal", len(got))
	}
	var reply struct {
		ID    int `json:"id"`
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &reply); err != nil {
		t.Fatalf("stdout = %q, want one error for initialize only", stdout.String())
	}
	if reply.ID != 7 || reply.Error.Code != authErrorCode || reply.Error.Message != refusal {
		t.Fatalf("reply = %+v, want the refusal for id 7", reply)
	}
}

func TestRunAnswersANonJSONRPCErrorBodyWithAnErrorForTheRequestOnly(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		contentType string
		body        string
		wantText    string
	}{
		{name: "version cutover", status: http.StatusUpgradeRequired, contentType: "application/json", body: `{"code":"cli_upgrade_required","message":"Bearer fixture-secret"}`, wantText: "Update the Revyl CLI"},
		{name: "rate limit", status: http.StatusTooManyRequests, contentType: "application/json", body: `{"detail":"Bearer fixture-secret"}`, wantText: "HTTP 429"},
		{name: "outage with nested detail", status: http.StatusServiceUnavailable, contentType: "application/json", body: `{"detail":{"message":"Bearer fixture-secret"}}`, wantText: "HTTP 503"},
		{name: "envelope without a message", status: http.StatusServiceUnavailable, contentType: "application/json", body: `{"jsonrpc":"2.0","detail":"Bearer fixture-secret"}`, wantText: "HTTP 503"},
		{name: "plain text", status: http.StatusBadGateway, contentType: "text/plain", body: "echo Authorization: Bearer fixture-secret", wantText: "HTTP 502"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}}
			server := endpoint.serve(t)
			stdin := strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" + `{"jsonrpc":"2.0","id":5,"method":"tools/list"}` + "\n")

			outcome, lines, _ := runPump(t, server.URL, stdin, nil)

			if outcome != OutcomeUpstreamError {
				t.Fatalf("outcome = %q, want %q", outcome, OutcomeUpstreamError)
			}
			if len(lines) != 1 || lines[0]["jsonrpc"] != "2.0" || lines[0]["id"] != float64(5) {
				t.Fatalf("stdout = %v, want one JSON-RPC error for id 5", lines)
			}
			rpcError, _ := lines[0]["error"].(map[string]any)
			message, _ := rpcError["message"].(string)
			if !strings.Contains(message, tc.wantText) {
				t.Fatalf("error message = %q, want %q", message, tc.wantText)
			}
			if strings.Contains(message, "fixture-secret") {
				t.Fatalf("error message relayed upstream text: %q", message)
			}
		})
	}
}

func TestRunDoesNotFollowARedirectWithTheMessageBody(t *testing.T) {
	endpoint := &fakeEndpoint{}
	server := endpoint.serve(t)
	endpoint.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.URL.Path != "/redirected" {
			http.Redirect(w, r, server.URL+"/redirected", http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":{}}`))
	}

	_, lines, _ := runPump(t, server.URL+"/api/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"tools/call"}`+"\n"), nil)

	if got := len(endpoint.recorded()); got != 1 {
		t.Fatalf("sent %d requests, want 1", got)
	}
	if len(lines) != 1 || lines[0]["error"] == nil {
		t.Fatalf("stdout = %v, want one JSON-RPC error", lines)
	}
}

type signalingWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	written chan struct{}
	once    sync.Once
}

func (w *signalingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	defer w.once.Do(func() { close(w.written) })
	return w.buf.Write(p)
}

func TestRunWritesEachServerSentEventBeforeTheStreamCloses(t *testing.T) {
	stdout := &signalingWriter{written: make(chan struct{})}
	sawFirstLine := make(chan bool, 1)
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n"))
		w.(http.Flusher).Flush()
		select {
		case <-stdout.written:
			sawFirstLine <- true
		case <-time.After(5 * time.Second):
			sawFirstLine <- false
		}
		_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"id\":3,\"result\":{}}\n\n"))
	}}
	server := endpoint.serve(t)

	_, err := Run(context.Background(), Config{Endpoint: server.URL, Token: personalAPIKey, Stdin: strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call"}` + "\n"), Stdout: stdout, Stderr: io.Discard})

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !<-sawFirstLine {
		t.Fatal("the first event reached stdout only after the stream closed")
	}
	if got := strings.Count(stdout.buf.String(), "\n"); got != 2 {
		t.Fatalf("stdout = %q, want two lines", stdout.buf.String())
	}
}

func TestRunAnswersARequestWhoseEventStreamEndsWithoutAResponse(t *testing.T) {
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n"))
	}}
	server := endpoint.serve(t)

	outcome, lines, _ := runPump(t, server.URL, strings.NewReader(`{"jsonrpc":"2.0","id":11,"method":"tools/call"}`+"\n"), nil)

	if len(lines) != 2 || lines[0]["method"] != "notifications/progress" {
		t.Fatalf("stdout = %v, want the progress notification then an error", lines)
	}
	if lines[1]["id"] != float64(11) || lines[1]["error"] == nil {
		t.Fatalf("second line = %v, want an error answering id 11", lines[1])
	}
	if outcome != OutcomeUpstreamError {
		t.Fatalf("outcome = %q, want %q", outcome, OutcomeUpstreamError)
	}
}

func TestRunNamesOnlyTheEndpointHostWhenItIsUnreachable(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	endpoint := strings.Replace(server.URL, "http://", "http://fixture-user:fixture-secret@", 1) + "/api/v1/mcp"
	server.Close()

	_, lines, _ := runPump(t, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":12,"method":"tools/list"}`+"\n"), nil)

	rpcError, _ := lines[0]["error"].(map[string]any)
	message, _ := rpcError["message"].(string)
	if !strings.Contains(message, "Could not reach the Revyl cloud MCP") || strings.Contains(message, "fixture-secret") || strings.Contains(message, "fixture-user") {
		t.Fatalf("error message = %q, want the host without credentials", message)
	}
}

func TestRunAnswersARequestWhoseOnlyResponseIsForAnotherID(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "json result for another id", contentType: "application/json", body: `{"jsonrpc":"2.0","id":9,"result":{}}`},
		{name: "json result without an id", contentType: "application/json", body: `{"jsonrpc":"2.0","result":{}}`},
		{name: "event stream result for another id", contentType: "text/event-stream", body: "data: {\"jsonrpc\":\"2.0\",\"id\":9,\"result\":{}}\n\n"},
		{name: "json result for an id that rounds to the same float", contentType: "application/json", body: `{"jsonrpc":"2.0","id":9007199254740993,"result":{}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = w.Write([]byte(tc.body))
			}}
			server := endpoint.serve(t)

			requestID := "2"
			if strings.Contains(tc.body, "9007199254740993") {
				requestID = "9007199254740992"
			}
			var stdout bytes.Buffer
			_, err := Run(context.Background(), Config{Endpoint: server.URL, Token: personalAPIKey, Stdin: strings.NewReader(`{"jsonrpc":"2.0","id":` + requestID + `,"method":"tools/call"}` + "\n"), Stdout: &stdout, Stderr: io.Discard})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}

			lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
			if len(lines) != 1 || !strings.Contains(lines[0], `"id":`+requestID+`,`) || !strings.Contains(lines[0], `"error"`) {
				t.Fatalf("stdout = %q, want only an error answering id %s", stdout.String(), requestID)
			}
		})
	}
}

func TestRunNeverEchoesAnInvalidEndpointURL(t *testing.T) {
	_, lines, _ := runPump(t, "http://fixture-user:fixture-secret@127.0.0.1/%zz", strings.NewReader(`{"jsonrpc":"2.0","id":13,"method":"tools/list"}`+"\n"), nil)

	rpcError, _ := lines[0]["error"].(map[string]any)
	message, _ := rpcError["message"].(string)
	if !strings.Contains(message, "REVYL_BACKEND_URL") || strings.Contains(message, "fixture-secret") {
		t.Fatalf("error message = %q, want the setting to check without the URL", message)
	}
}

func TestRunMatchesAResponseIDByValueNotSpelling(t *testing.T) {
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"a","result":{}}`))
	}}
	server := endpoint.serve(t)

	_, lines, _ := runPump(t, server.URL, strings.NewReader(`{"jsonrpc":"2.0","id":"\u0061","method":"tools/list"}`+"\n"), nil)

	if len(lines) != 1 || lines[0]["error"] != nil {
		t.Fatalf("stdout = %v, want only the server's result", lines)
	}
}

func TestRunAnswersARequestWithAnUnsupportedIDWithoutPanicking(t *testing.T) {
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":[1],"result":{}}`))
	}}
	server := endpoint.serve(t)

	_, lines, _ := runPump(t, server.URL, strings.NewReader(`{"jsonrpc":"2.0","id":[1],"method":"tools/list"}`+"\n"), nil)

	if len(lines) != 1 || lines[0]["error"] == nil {
		t.Fatalf("stdout = %v, want one error", lines)
	}
}

func TestRunReturnsPromptlyWhenCancelledWhileStdinIsIdle(t *testing.T) {
	stdinReader, stdinWriter := io.Pipe()
	t.Cleanup(func() { _ = stdinWriter.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, Config{Endpoint: "http://127.0.0.1:1", Token: personalAPIKey, Stdin: stdinReader, Stdout: io.Discard, Stderr: io.Discard})
		done <- err
	}()

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run kept waiting on idle stdin after cancellation")
	}
}

func TestRunKeepsAtMostSixteenRequestsInFlight(t *testing.T) {
	release := make(chan struct{})
	var inFlight, peak atomic.Int32
	endpoint := &fakeEndpoint{handle: func(w http.ResponseWriter, _ *http.Request, body []byte) {
		if now := inFlight.Add(1); now > peak.Load() {
			peak.Store(now)
		}
		<-release
		inFlight.Add(-1)
		var message incomingMessage
		_ = json.Unmarshal(body, &message)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(message.ID) + `,"result":{}}`))
	}}
	server := endpoint.serve(t)
	var stdin strings.Builder
	for id := 1; id <= 40; id++ {
		stdin.WriteString(`{"jsonrpc":"2.0","id":` + strconv.Itoa(id) + `,"method":"tools/list"}` + "\n")
	}
	go func() {
		for len(endpoint.recorded()) < maxInFlightRequests {
			time.Sleep(time.Millisecond)
		}
		close(release)
	}()

	_, lines, _ := runPump(t, server.URL, strings.NewReader(stdin.String()), nil)

	if got := peak.Load(); got > maxInFlightRequests {
		t.Fatalf("peak in-flight requests = %d, want at most %d", got, maxInFlightRequests)
	}
	if len(lines) != 40 {
		t.Fatalf("got %d responses, want 40", len(lines))
	}
}

func TestCleanupKeepsCancellationForReusedID(t *testing.T) {
	p := &pump{inFlight: make(map[string]*trackedRequest)}
	first := requestKey(json.RawMessage(`"\u0061"`))
	second := requestKey(json.RawMessage(`"a"`))
	_, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	ctx, cancelSecond := context.WithCancel(context.Background())
	defer cancelSecond()

	old := p.track(first, cancelFirst)
	current := p.track(second, cancelSecond)
	p.untrack(old)
	p.cancelRequest(json.RawMessage(`{"requestId":"a"}`))
	if ctx.Err() != context.Canceled {
		t.Fatal("old request cleanup removed the new cancellation")
	}
	p.untrack(current)
	if len(p.inFlight) != 0 {
		t.Fatal("completed request was not removed")
	}
}
