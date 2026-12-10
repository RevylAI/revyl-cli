package hotreload

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/revyl/cli/internal/api"
)

type relayWriteFailureConn struct {
	net.Conn
	writeErr  error
	failWrite atomic.Bool
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *relayWriteFailureConn) Write(payload []byte) (int, error) {
	if c.failWrite.Load() {
		return 0, c.writeErr
	}
	return c.Conn.Write(payload)
}

func (c *relayWriteFailureConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func newRelayWriteFailureWebSocket(t *testing.T, writeErr error) (*websocket.Conn, *websocket.Conn, *relayWriteFailureConn) {
	t.Helper()
	peerReady := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		peer, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		peerReady <- peer
	}))
	t.Cleanup(server.Close)
	var raw *relayWriteFailureConn
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		raw = &relayWriteFailureConn{Conn: conn, writeErr: writeErr, closed: make(chan struct{})}
		return raw, nil
	}, HandshakeTimeout: time.Second}
	conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	select {
	case peer := <-peerReady:
		t.Cleanup(func() { _ = peer.Close() })
		return conn, peer, raw
	case <-time.After(time.Second):
		t.Fatal("peer did not upgrade")
	}
	return nil, nil, nil
}

func TestRelayTransportWriteFailureTriggersDisconnectCleanup(t *testing.T) {
	for name, writeErr := range map[string]error{"write error": io.ErrClosedPipe, "timeout": os.ErrDeadlineExceeded} {
		t.Run(name, func(t *testing.T) {
			conn, _, raw := newRelayWriteFailureWebSocket(t, writeErr)
			disconnected := make(chan error, 1)
			runtime := newRelayRuntime(context.Background(), freePort(t), conn, nil, nil, func(err error) { disconnected <- err }, nil)
			defer runtime.stop()
			streamCtx, cancel := context.WithCancel(runtime.ctx)
			runtime.wsStreams["pending"] = &relayWSStream{cancel: cancel}
			runtime.start()
			raw.failWrite.Store(true)
			if err := runtime.sendEnvelope(relayEnvelope{Kind: "ping"}); err == nil {
				t.Fatal("expected write failure")
			}
			select {
			case <-disconnected:
			case <-time.After(time.Second):
				t.Fatal("poisoned transport did not trigger disconnect")
			}
			select {
			case <-raw.closed:
			case <-time.After(time.Second):
				t.Fatal("poisoned transport remains open")
			}
			select {
			case <-streamCtx.Done():
			case <-time.After(time.Second):
				t.Fatal("transport failure leaked pending stream context")
			}
		})
	}
}

func TestRelayLocalWebSocketWriteFailureClosesOnlyFailedStream(t *testing.T) {
	for name, writeErr := range map[string]error{"write error": io.ErrClosedPipe, "timeout": os.ErrDeadlineExceeded} {
		t.Run(name, func(t *testing.T) {
			local, _, raw := newRelayWriteFailureWebSocket(t, writeErr)
			transport, peer := newRelayRuntimeTestWebSocket(t)
			defer peer.Close()
			runtime := newRelayRuntime(context.Background(), freePort(t), transport, nil, nil, nil, nil)
			defer runtime.stop()
			streamCtx, cancel := context.WithCancel(runtime.ctx)
			runtime.wsStreams["local"] = &relayWSStream{conn: local, cancel: cancel}
			raw.failWrite.Store(true)
			finished := make(chan struct{})
			go func() {
				runtime.handleWSMessage(relayEnvelope{Kind: "ws.message", StreamID: "local", Text: "hmr"})
				close(finished)
			}()
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("stream cleanup deadlocked")
			}
			select {
			case <-raw.closed:
			case <-time.After(time.Second):
				t.Fatal("failed local socket remains open")
			}
			select {
			case <-streamCtx.Done():
			case <-time.After(time.Second):
				t.Fatal("failed local stream context not cancelled")
			}
			if runtime.ctx.Err() != nil {
				t.Fatal("local failure stopped whole transport")
			}
			if err := runtime.sendEnvelope(relayEnvelope{Kind: "ping"}); err != nil {
				t.Fatal(err)
			}
			_ = peer.SetReadDeadline(time.Now().Add(time.Second))
			var ping relayEnvelope
			if err := peer.ReadJSON(&ping); err != nil || ping.Kind != "ping" {
				t.Fatalf("shared transport no longer works: %+v %v", ping, err)
			}
		})
	}
}

func TestRelayWebSocketSubprotocolAndHMRPaths(t *testing.T) {
	tests := []struct {
		name, path, query, selected string
		offered                     []string
		selectionHeaders            []string
		reject                      bool
	}{
		{name: "vite", path: "/", offered: []string{"vite-hmr"}, selected: "vite-hmr"},
		{name: "second offer", path: "/", offered: []string{"first", "second"}, selected: "second"},
		{name: "unoffered", path: "/", offered: []string{"vite-hmr"}, selected: "other", reject: true},
		{name: "invalid selection", path: "/", offered: []string{"vite-hmr"}, selected: "vite-hmr, other", reject: true},
		{name: "duplicate selection", path: "/", offered: []string{"vite-hmr"}, selectionHeaders: []string{"vite-hmr", "vite-hmr"}, reject: true},
		{name: "empty selection header", path: "/", selectionHeaders: []string{""}, reject: true},
		{name: "selection without offer", path: "/", selected: "vite-hmr", reject: true},
		{name: "no selection", path: "/", offered: []string{"vite-hmr"}},
		{name: "plain", path: "/socket"},
		{name: "metro", path: "/hot", query: "platform=ios&bundleEntry=.%2Findex"},
		{name: "expo", path: "/_expo/devtools/plugin", query: "platform=android"},
		{name: "next webpack", path: "/_next/webpack-hmr", query: "page=%2F"},
		{name: "next turbopack", path: "/_next/webpack-hmr", query: "id=fixture-client"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests := make(chan *http.Request, 1)
			localClosed := make(chan struct{}, 1)
			local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				requests <- req
				upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
				headers := make(http.Header)
				if tt.selected != "" {
					headers.Set("Sec-WebSocket-Protocol", tt.selected)
				}
				if tt.selectionHeaders != nil {
					headers["Sec-WebSocket-Protocol"] = tt.selectionHeaders
				}
				conn, err := upgrader.Upgrade(w, req, headers)
				if err != nil {
					t.Errorf("local upgrade: %v", err)
					return
				}
				defer conn.Close()
				defer func() { localClosed <- struct{}{} }()
				for {
					kind, payload, err := conn.ReadMessage()
					if err != nil {
						return
					}
					if err := conn.WriteMessage(kind, payload); err != nil {
						return
					}
				}
			}))
			defer local.Close()
			localURL, err := url.Parse(local.URL)
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(localURL.Port())
			if err != nil {
				t.Fatal(err)
			}
			clientConn, serverConn := newRelayRuntimeTestWebSocket(t)
			defer serverConn.Close()
			runtime := newRelayRuntime(context.Background(), port, clientConn, nil, nil, nil, nil)
			defer runtime.stop()
			runtime.start()
			if err := serverConn.WriteJSON(relayEnvelope{
				Kind: "ws.start", StreamID: "negotiation", Path: tt.path, Query: tt.query, Subprotocols: tt.offered,
				Headers: map[string][]string{"Sec-WebSocket-Protocol": {"must-not-be-forwarded"}},
			}); err != nil {
				t.Fatal(err)
			}
			_ = serverConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			var opened relayEnvelope
			if err := serverConn.ReadJSON(&opened); err != nil {
				t.Fatal(err)
			}
			req := <-requests
			if req.URL.Path != tt.path || req.URL.RawQuery != tt.query || !reflect.DeepEqual(websocket.Subprotocols(req), tt.offered) {
				t.Fatalf("request path/query/protocols = %s?%s %v", req.URL.Path, req.URL.RawQuery, websocket.Subprotocols(req))
			}
			if tt.reject {
				if opened.Kind != "stream.error" {
					t.Fatalf("got %+v, want stream.error", opened)
				}
			} else {
				if opened.Kind != "ws.opened" || opened.Subprotocol != tt.selected {
					t.Fatalf("opened = %+v", opened)
				}
				text := `{"type":"update"}`
				if strings.HasPrefix(tt.name, "next ") {
					text = `{"event":"client-success","clientId":"fixture-client"}`
				}
				for _, message := range []relayEnvelope{
					{Kind: "ws.message", StreamID: "negotiation", Text: text},
					{Kind: "ws.message", StreamID: "negotiation", Binary: true, BodyChunkB64: "AQID"},
				} {
					if err := serverConn.WriteJSON(message); err != nil {
						t.Fatal(err)
					}
					var echoed relayEnvelope
					if err := serverConn.ReadJSON(&echoed); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(echoed, message) {
						t.Fatalf("echo = %+v, want %+v", echoed, message)
					}
				}
				if err := serverConn.WriteJSON(relayEnvelope{Kind: "ws.close", StreamID: "negotiation", CloseCode: websocket.CloseNormalClosure}); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-localClosed:
			case <-time.After(2 * time.Second):
				t.Fatal("local websocket leaked")
			}
		})
	}
}

func TestRelaySubprotocolTokens(t *testing.T) {
	for _, protocol := range []string{"vite-hmr", "graphql-transport-ws", "!#$%&'*+-.^_`|~"} {
		if !validRelaySubprotocol(protocol) {
			t.Fatalf("valid token %q rejected", protocol)
		}
	}
	for _, protocol := range []string{"", "a b", "a,b", "a/b", "a\tb", "a\r\nb", "é", "\"a\"", "a=b"} {
		if validRelaySubprotocol(protocol) {
			t.Fatalf("invalid token %q accepted", protocol)
		}
	}
}

func TestCheckRelayConnectivity_UsesHealthCheckEndpoint(t *testing.T) {
	var requestedPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedPath = r.URL.Path
		if r.URL.Path != "/health_check" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := api.NewClientWithBaseURL("", srv.URL)

	if err := CheckRelayConnectivity(context.Background(), client); err != nil {
		t.Fatalf("CheckRelayConnectivity() error = %v", err)
	}
	if requestedPath != "/health_check" {
		t.Fatalf("requested path = %q, want /health_check", requestedPath)
	}
}

func TestCheckRelayConnectivity_FailsOnBadStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	client := api.NewClientWithBaseURL("", srv.URL)

	if err := CheckRelayConnectivity(context.Background(), client); err == nil {
		t.Fatal("CheckRelayConnectivity() expected error on 502 response")
	}
}

func TestCreateRelaySessionUsesBackendControlPlane(t *testing.T) {
	var authorization string
	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/hotreload/relays" || r.Method != http.MethodPost {
			t.Fatalf("unexpected backend request: %s %s", r.Method, r.URL.Path)
		}
		authorization = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"relay_id":"a-123abc",
			"public_url":"https://hr-a-123abc-public.relay-a.revyl.ai",
			"connect_url":"wss://relay-a.revyl.ai/api/v1/hotreload/relays/a-123abc/connect",
			"connect_token":"connect-token",
			"transport":"relay",
			"expires_at":"2026-04-10T12:00:00Z"
		}`)
	}))
	defer backendServer.Close()

	backendClient := api.NewClientWithBaseURL("backend-token", backendServer.URL)
	relayBackend := &RelayTunnelBackend{
		client:      backendClient,
		provider:    "expo",
		disconnects: make(chan error, 1),
	}

	session, err := relayBackend.createRelaySession(context.Background())
	if err != nil {
		t.Fatalf("createRelaySession() error = %v", err)
	}
	if session.RelayID != "a-123abc" {
		t.Fatalf("RelayID = %q, want a-123abc", session.RelayID)
	}
	if authorization != "Bearer backend-token" {
		t.Fatalf("Authorization header = %q, want Bearer backend-token", authorization)
	}
}

func TestRelayTunnelBackendReacquireCreatesReplacementSession(t *testing.T) {
	var createCalls int32
	var connectCalls int32
	var revokedOld int32
	connectObserved := make(chan struct{}, 1)

	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	var backendServer *httptest.Server
	backendServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/hotreload/relays" && r.Method == http.MethodPost:
			call := atomic.AddInt32(&createCalls, 1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{
				"relay_id":"a-new-%d",
				"public_url":"https://hr-a-new-%d.relay.example",
				"connect_url":"%s/api/v1/hotreload/relays/a-new-%d/connect",
				"connect_token":"connect-token-%d",
				"transport":"relay",
				"expires_at":"2026-04-10T12:00:00Z"
			}`,
				call,
				call,
				"ws"+strings.TrimPrefix(backendServer.URL, "http"),
				call,
				call,
			)
		case strings.HasSuffix(r.URL.Path, "/connect"):
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Errorf("websocket upgrade: %v", err)
				return
			}
			atomic.AddInt32(&connectCalls, 1)
			select {
			case connectObserved <- struct{}{}:
			default:
			}
			t.Cleanup(func() { _ = conn.Close() })
		case r.URL.Path == "/api/v1/hotreload/relays/a-old" && r.Method == http.MethodDelete:
			atomic.AddInt32(&revokedOld, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"relay_id":"a-old","revoked":true}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/hotreload/relays/a-new-") && r.Method == http.MethodDelete:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"relay_id":"a-new-1","revoked":true}`))
		default:
			t.Errorf("unexpected backend request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(backendServer.Close)

	wsBase := "ws" + strings.TrimPrefix(backendServer.URL, "http")
	relayBackend := &RelayTunnelBackend{
		client: api.NewClientWithBaseURL("backend-token", backendServer.URL),
		session: &api.HotReloadRelaySession{
			RelayID:      "a-old",
			PublicURL:    "https://hr-a-old.relay.example",
			ConnectURL:   wsBase + "/api/v1/hotreload/relays/a-old/connect",
			ConnectToken: "old-token",
			Transport:    "relay",
		},
		localPort:   freePort(t),
		runCtx:      context.Background(),
		failures:    make(chan RuntimeFailure, 1),
		disconnects: make(chan error, 1),
	}

	result, err := relayBackend.Reacquire(context.Background())
	if err != nil {
		t.Fatalf("Reacquire() error = %v", err)
	}
	if result.RelayID != "a-new-1" {
		t.Fatalf("RelayID = %q, want a-new-1", result.RelayID)
	}
	select {
	case <-connectObserved:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for replacement relay connection")
	}
	if got := atomic.LoadInt32(&connectCalls); got != 1 {
		t.Fatalf("connect calls = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&revokedOld); got != 1 {
		t.Fatalf("old revokes = %d, want 1", got)
	}
	if relayBackend.Metadata().RelayID != "a-new-1" {
		t.Fatalf("Metadata().RelayID = %q, want a-new-1", relayBackend.Metadata().RelayID)
	}
	_ = relayBackend.Stop()
}

func TestBoundedRelayResponseWindow(t *testing.T) {
	tests := []struct {
		name  string
		value int
		want  int
	}{
		{name: "negative", value: -1, want: 0},
		{name: "legacy zero", value: 0, want: 0},
		{name: "normal", value: 16, want: 16},
		{name: "maximum", value: maxRelayResponseWindow, want: maxRelayResponseWindow},
		{name: "oversized", value: 1 << 30, want: maxRelayResponseWindow},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := boundedRelayResponseWindow(test.value); got != test.want {
				t.Fatalf("boundedRelayResponseWindow(%d) = %d, want %d", test.value, got, test.want)
			}
		})
	}
}

func TestRelayRuntimeRemoteCloseReportsDisconnect(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	serverConnCh := make(chan *websocket.Conn, 1)
	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Fatalf("websocket upgrade: %v", err)
		}
		serverConnCh <- conn
	}))
	t.Cleanup(wsServer.Close)

	clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsServer.URL, "http"), nil)
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	serverConn := <-serverConnCh
	t.Cleanup(func() { _ = serverConn.Close() })

	disconnects := make(chan error, 1)
	runtime := newRelayRuntime(context.Background(), freePort(t), clientConn, nil, nil, func(err error) {
		disconnects <- err
	}, nil)
	runtime.start()
	_ = serverConn.Close()

	select {
	case <-disconnects:
	case <-time.After(time.Second):
		t.Fatal("remote close did not report disconnect")
	}
	runtime.stop()
}

func TestRelayRuntimeExportsLocalMetroSpanFromEnvelopeTraceparent(t *testing.T) {
	spanCh := make(chan *tracepb.TracesData, 1)
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/telemetry/cli-spans" {
			t.Fatalf("unexpected telemetry path: %s", r.URL.Path)
		}
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read telemetry body: %v", err)
		}
		export := &tracepb.TracesData{}
		if err := proto.Unmarshal(payload, export); err != nil {
			t.Fatalf("decode telemetry body: %v", err)
		}
		spanCh <- export
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(apiServer.Close)

	localServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index.bundle" {
			t.Fatalf("local path = %q, want /index.bundle", r.URL.Path)
		}
		_, _ = w.Write([]byte("console.log('ok');"))
	}))
	t.Cleanup(localServer.Close)
	localURL, err := http.NewRequest(http.MethodGet, localServer.URL, nil)
	if err != nil {
		t.Fatalf("parse local URL: %v", err)
	}
	_, port, err := net.SplitHostPort(localURL.URL.Host)
	if err != nil {
		t.Fatalf("SplitHostPort() error = %v", err)
	}

	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	serverConnCh := make(chan *websocket.Conn, 1)
	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Fatalf("websocket upgrade: %v", err)
		}
		serverConnCh <- conn
	}))
	t.Cleanup(wsServer.Close)
	wsURL := "ws" + strings.TrimPrefix(wsServer.URL, "http")
	clientConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	t.Cleanup(func() { _ = clientConn.Close() })
	serverConn := <-serverConnCh
	t.Cleanup(func() { _ = serverConn.Close() })

	portInt := 0
	if _, err := fmt.Sscanf(port, "%d", &portInt); err != nil {
		t.Fatalf("parse port %q: %v", port, err)
	}
	traceClient := api.NewClientWithBaseURL("api-key", apiServer.URL)
	runtime := newRelayRuntime(context.Background(), portInt, clientConn, traceClient, nil, nil, nil)
	t.Cleanup(runtime.stop)

	streamID := "stream-1"
	runtime.handleHTTPRequestStart(relayEnvelope{
		Kind:         "http.request.start",
		StreamID:     streamID,
		Method:       http.MethodGet,
		Path:         "/index.bundle",
		Query:        "platform=ios",
		Traceparent:  "00-1234567890abcdef1234567890abcdef-1111111111111111-01",
		RequestClass: "bundle",
	})
	runtime.handleHTTPRequestEnd(relayEnvelope{Kind: "http.request.end", StreamID: streamID})

	for {
		_, payload, err := serverConn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage() error = %v", err)
		}
		var env relayEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			t.Fatalf("decode relay envelope: %v", err)
		}
		if env.Kind == "http.response.end" {
			break
		}
	}

	select {
	case export := <-spanCh:
		span := export.ResourceSpans[0].ScopeSpans[0].Spans[0]
		if span.Name != "CLI: hotreload.local_metro_request" {
			t.Fatalf("span name = %q", span.Name)
		}
		if got := fmt.Sprintf("%x", span.TraceId); got != "1234567890abcdef1234567890abcdef" {
			t.Fatalf("trace ID = %q", got)
		}
		if got := fmt.Sprintf("%x", span.ParentSpanId); got != "1111111111111111" {
			t.Fatalf("parent span ID = %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for local Metro span export")
	}
}

func TestRelayReconnectDelayAfterDisconnect(t *testing.T) {
	const restartJitter = 137 * time.Millisecond
	tests := []struct {
		name          string
		dropFirstConn func(*websocket.Conn)
		wantWaits     []time.Duration
	}{
		{
			name: "service restart close reconnects after jitter then backs off",
			dropFirstConn: func(conn *websocket.Conn) {
				_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseServiceRestart, "relay restarting"), time.Now().Add(time.Second))
			},
			wantWaits: []time.Duration{restartJitter, relayReconnectBackoff},
		},
		{
			name: "going away close keeps backoff",
			dropFirstConn: func(conn *websocket.Conn) {
				_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, ""), time.Now().Add(time.Second))
			},
			wantWaits: []time.Duration{relayReconnectBackoff, relayReconnectBackoff},
		},
		{
			name:          "abnormal closure keeps backoff",
			dropFirstConn: func(conn *websocket.Conn) { _ = conn.Close() },
			wantWaits:     []time.Duration{relayReconnectBackoff, relayReconnectBackoff},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			waits := make(chan time.Duration, len(test.wantWaits)+1)
			var attempts int32
			firstConn := make(chan *websocket.Conn, 1)
			reconnected := make(chan struct{})
			var reconnectedOnce sync.Once
			upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
			relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := atomic.AddInt32(&attempts, 1)
				if attempt == 2 {
					http.Error(w, "relay unavailable", http.StatusServiceUnavailable)
					return
				}
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("websocket upgrade: %v", err)
					return
				}
				t.Cleanup(func() { _ = conn.Close() })
				if attempt == 1 {
					firstConn <- conn
					return
				}
				reconnectedOnce.Do(func() { close(reconnected) })
			}))
			t.Cleanup(relayServer.Close)

			relayBackend := &RelayTunnelBackend{
				session: &api.HotReloadRelaySession{
					RelayID:    "a-test",
					ConnectURL: "ws" + strings.TrimPrefix(relayServer.URL, "http") + "/connect",
				},
				localPort:              freePort(t),
				failures:               make(chan RuntimeFailure, 1),
				disconnects:            make(chan error, 1),
				restartReconnectJitter: func() time.Duration { return restartJitter },
				reconnectAfter: func(d time.Duration) <-chan time.Time {
					select {
					case waits <- d:
					default:
					}
					fired := make(chan time.Time, 1)
					fired <- time.Time{}
					return fired
				},
			}
			ctx, cancel := context.WithCancel(context.Background())
			loopDone := make(chan struct{})
			t.Cleanup(func() {
				cancel()
				<-loopDone
				relayBackend.mu.Lock()
				runtime := relayBackend.runtime
				relayBackend.mu.Unlock()
				if runtime != nil {
					runtime.stop()
				}
			})
			if err := relayBackend.connectRuntime(ctx, relayBackend.localPort); err != nil {
				t.Fatalf("connectRuntime() error = %v", err)
			}
			go func() {
				defer close(loopDone)
				relayBackend.reconnectLoop(ctx)
			}()

			test.dropFirstConn(<-firstConn)

			for i, want := range test.wantWaits {
				select {
				case got := <-waits:
					if got != want {
						t.Fatalf("reconnect wait %d = %s, want %s", i+1, got, want)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("timed out waiting for reconnect wait %d", i+1)
				}
			}
			select {
			case <-reconnected:
			case <-time.After(2 * time.Second):
				t.Fatal("relay agent did not reconnect")
			}
		})
	}
}

func TestRelayRuntimeClassifiesLocalWebSocketConnectionRefused(t *testing.T) {
	clientConn, serverConn := newRelayRuntimeTestWebSocket(t)
	failures := make(chan RuntimeFailure, 1)
	runtime := newRelayRuntime(context.Background(), freePort(t), clientConn, nil, nil, nil, func(f RuntimeFailure) {
		failures <- f
	})
	t.Cleanup(runtime.stop)
	t.Cleanup(func() { _ = serverConn.Close() })

	runtime.handleWSStart(relayEnvelope{
		Kind:     "websocket.start",
		StreamID: "ws-1",
		Path:     "/expo-dev-plugins/broadcast",
	})

	failure := readRuntimeFailure(t, failures)
	if failure.Kind != RuntimeFailureLocalDevServerDown {
		t.Fatalf("failure kind = %q, want %q", failure.Kind, RuntimeFailureLocalDevServerDown)
	}
	if !failure.Fatal {
		t.Fatal("expected local websocket refusal to be fatal")
	}
}

func TestRelayRuntimePreservesMediaRangeHeaders(t *testing.T) {
	clientConn, serverConn := newRelayRuntimeTestWebSocket(t)
	localServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/assets/auth-start.mp4" {
			t.Fatalf("local path = %q, want /assets/auth-start.mp4", r.URL.Path)
		}
		if got := r.Header.Get("Range"); got != "bytes=0-1" {
			t.Fatalf("Range = %q, want bytes=0-1", got)
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", "2")
		w.Header().Set("Content-Range", "bytes 0-1/4")
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("ab"))
	}))
	t.Cleanup(localServer.Close)
	req, err := http.NewRequest(http.MethodGet, localServer.URL, nil)
	if err != nil {
		t.Fatalf("parse local URL: %v", err)
	}
	_, port, err := net.SplitHostPort(req.URL.Host)
	if err != nil {
		t.Fatalf("SplitHostPort() error = %v", err)
	}
	var portInt int
	if _, err := fmt.Sscanf(port, "%d", &portInt); err != nil {
		t.Fatalf("parse port %q: %v", port, err)
	}

	runtime := newRelayRuntime(context.Background(), portInt, clientConn, nil, nil, nil, nil)
	t.Cleanup(runtime.stop)
	t.Cleanup(func() { _ = serverConn.Close() })

	runtime.handleHTTPRequestStart(relayEnvelope{
		Kind:         "http.request.start",
		StreamID:     "media-1",
		Method:       http.MethodGet,
		Path:         "/assets/auth-start.mp4",
		Headers:      map[string][]string{"Range": {"bytes=0-1"}, "Content-Length": {"99"}},
		RequestClass: "asset",
	})
	runtime.handleHTTPRequestEnd(relayEnvelope{Kind: "http.request.end", StreamID: "media-1"})

	var start relayEnvelope
	var body []byte
	for {
		_, payload, err := serverConn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage() error = %v", err)
		}
		var env relayEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			t.Fatalf("decode relay envelope: %v", err)
		}
		switch env.Kind {
		case "http.response.start":
			start = env
		case "http.response.body":
			chunk, err := base64.StdEncoding.DecodeString(env.BodyChunkB64)
			if err != nil {
				t.Fatalf("decode body chunk: %v", err)
			}
			body = append(body, chunk...)
		case "http.response.end":
			headers := http.Header(start.Headers)
			if start.Status != http.StatusPartialContent {
				t.Fatalf("response status = %d, want %d", start.Status, http.StatusPartialContent)
			}
			if got := headers.Get("Content-Length"); got != "2" {
				t.Fatalf("Content-Length = %q, want 2", got)
			}
			if got := headers.Get("Content-Range"); got != "bytes 0-1/4" {
				t.Fatalf("Content-Range = %q, want bytes 0-1/4", got)
			}
			if got := headers.Get("Accept-Ranges"); got != "bytes" {
				t.Fatalf("Accept-Ranges = %q, want bytes", got)
			}
			if got := headers.Get("Content-Type"); got != "video/mp4" {
				t.Fatalf("Content-Type = %q, want video/mp4", got)
			}
			if string(body) != "ab" {
				t.Fatalf("body = %q, want ab", string(body))
			}
			return
		}
	}
}

func TestRelayRuntimePreservesMediaHeadHeadersWithoutBody(t *testing.T) {
	clientConn, serverConn := newRelayRuntimeTestWebSocket(t)
	localServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/assets/auth-start.mp4" {
			t.Fatalf("local path = %q, want /assets/auth-start.mp4", r.URL.Path)
		}
		if r.Method != http.MethodHead {
			t.Fatalf("method = %q, want HEAD", r.Method)
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", "4096")
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(localServer.Close)
	req, err := http.NewRequest(http.MethodGet, localServer.URL, nil)
	if err != nil {
		t.Fatalf("parse local URL: %v", err)
	}
	_, port, err := net.SplitHostPort(req.URL.Host)
	if err != nil {
		t.Fatalf("SplitHostPort() error = %v", err)
	}
	var portInt int
	if _, err := fmt.Sscanf(port, "%d", &portInt); err != nil {
		t.Fatalf("parse port %q: %v", port, err)
	}

	runtime := newRelayRuntime(context.Background(), portInt, clientConn, nil, nil, nil, nil)
	t.Cleanup(runtime.stop)
	t.Cleanup(func() { _ = serverConn.Close() })

	runtime.handleHTTPRequestStart(relayEnvelope{
		Kind:         "http.request.start",
		StreamID:     "media-head-1",
		Method:       http.MethodHead,
		Path:         "/assets/auth-start.mp4",
		RequestClass: "asset",
	})
	runtime.handleHTTPRequestEnd(relayEnvelope{Kind: "http.request.end", StreamID: "media-head-1"})

	var start relayEnvelope
	var body []byte
	for {
		_, payload, err := serverConn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage() error = %v", err)
		}
		var env relayEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			t.Fatalf("decode relay envelope: %v", err)
		}
		switch env.Kind {
		case "http.response.start":
			start = env
		case "http.response.body":
			chunk, err := base64.StdEncoding.DecodeString(env.BodyChunkB64)
			if err != nil {
				t.Fatalf("decode body chunk: %v", err)
			}
			body = append(body, chunk...)
		case "http.response.end":
			headers := http.Header(start.Headers)
			if start.Status != http.StatusOK {
				t.Fatalf("response status = %d, want %d", start.Status, http.StatusOK)
			}
			if got := headers.Get("Content-Length"); got != "4096" {
				t.Fatalf("Content-Length = %q, want 4096", got)
			}
			if got := headers.Get("Accept-Ranges"); got != "bytes" {
				t.Fatalf("Accept-Ranges = %q, want bytes", got)
			}
			if got := headers.Get("Content-Type"); got != "video/mp4" {
				t.Fatalf("Content-Type = %q, want video/mp4", got)
			}
			if len(body) != 0 {
				t.Fatalf("HEAD body length = %d, want 0", len(body))
			}
			return
		}
	}
}

func TestRelayRuntimeStripsBundleContentLength(t *testing.T) {
	clientConn, serverConn := newRelayRuntimeTestWebSocket(t)
	body := []byte("console.log('ok');")
	localServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index.bundle" {
			t.Fatalf("local path = %q, want /index.bundle", r.URL.Path)
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.Header().Set("Content-Type", "application/javascript")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	t.Cleanup(localServer.Close)
	req, err := http.NewRequest(http.MethodGet, localServer.URL, nil)
	if err != nil {
		t.Fatalf("parse local URL: %v", err)
	}
	_, port, err := net.SplitHostPort(req.URL.Host)
	if err != nil {
		t.Fatalf("SplitHostPort() error = %v", err)
	}
	var portInt int
	if _, err := fmt.Sscanf(port, "%d", &portInt); err != nil {
		t.Fatalf("parse port %q: %v", port, err)
	}

	runtime := newRelayRuntime(context.Background(), portInt, clientConn, nil, nil, nil, nil)
	t.Cleanup(runtime.stop)
	t.Cleanup(func() { _ = serverConn.Close() })

	runtime.handleHTTPRequestStart(relayEnvelope{
		Kind:         "http.request.start",
		StreamID:     "bundle-1",
		Method:       http.MethodGet,
		Path:         "/index.bundle",
		RequestClass: "bundle",
	})
	runtime.handleHTTPRequestEnd(relayEnvelope{Kind: "http.request.end", StreamID: "bundle-1"})

	for {
		_, payload, err := serverConn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage() error = %v", err)
		}
		var env relayEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			t.Fatalf("decode relay envelope: %v", err)
		}
		if env.Kind == "http.response.start" {
			headers := http.Header(env.Headers)
			if got := headers.Get("Content-Length"); got != "" {
				t.Fatalf("Content-Length = %q, want stripped", got)
			}
			if got := headers.Get("Content-Type"); got != "application/javascript" {
				t.Fatalf("Content-Type = %q, want application/javascript", got)
			}
			return
		}
	}
}

func TestRelayRuntimeClassifiesMetro500AsNonFatal(t *testing.T) {
	clientConn, serverConn := newRelayRuntimeTestWebSocket(t)
	failures := make(chan RuntimeFailure, 1)
	localServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("metro exploded"))
	}))
	t.Cleanup(localServer.Close)
	req, err := http.NewRequest(http.MethodGet, localServer.URL, nil)
	if err != nil {
		t.Fatalf("parse local URL: %v", err)
	}
	_, port, err := net.SplitHostPort(req.URL.Host)
	if err != nil {
		t.Fatalf("SplitHostPort() error = %v", err)
	}
	var portInt int
	if _, err := fmt.Sscanf(port, "%d", &portInt); err != nil {
		t.Fatalf("parse port %q: %v", port, err)
	}

	runtime := newRelayRuntime(context.Background(), portInt, clientConn, nil, nil, nil, func(f RuntimeFailure) {
		failures <- f
	})
	t.Cleanup(runtime.stop)
	t.Cleanup(func() { _ = serverConn.Close() })

	runtime.handleHTTPRequestStart(relayEnvelope{
		Kind:     "http.request.start",
		StreamID: "http-1",
		Method:   http.MethodGet,
		Path:     "/index.bundle",
	})
	runtime.handleHTTPRequestEnd(relayEnvelope{Kind: "http.request.end", StreamID: "http-1"})

	failure := readRuntimeFailure(t, failures)
	if failure.Kind != RuntimeFailureMetro500 {
		t.Fatalf("failure kind = %q, want %q", failure.Kind, RuntimeFailureMetro500)
	}
	if failure.Fatal {
		t.Fatal("expected Metro 500 to be non-fatal")
	}
}

func readRuntimeFailure(t *testing.T, failures <-chan RuntimeFailure) RuntimeFailure {
	t.Helper()
	select {
	case failure := <-failures:
		return failure
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runtime failure")
	}
	return RuntimeFailure{}
}

func newRelayRuntimeTestWebSocket(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	serverConnCh := make(chan *websocket.Conn, 1)
	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Fatalf("websocket upgrade: %v", err)
		}
		serverConnCh <- conn
	}))
	t.Cleanup(wsServer.Close)

	wsURL := "ws" + strings.TrimPrefix(wsServer.URL, "http")
	clientConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	t.Cleanup(func() { _ = clientConn.Close() })

	select {
	case serverConn := <-serverConnCh:
		return clientConn, serverConn
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for relay runtime websocket")
	}
	return nil, nil
}
