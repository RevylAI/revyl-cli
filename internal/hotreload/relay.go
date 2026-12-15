package hotreload

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/backendheaders"
)

const relayChunkSize = 32 * 1024

var (
	relayHeartbeatEvery               = 30 * time.Second
	relayHeartbeatFailuresBeforeFatal = 5
	relayReconnectFailureTimeout      = 90 * time.Second
)

const (
	relayRestartReconnectJitterMax = 250 * time.Millisecond
	relayReconnectBackoffMin       = 250 * time.Millisecond
	relayReconnectBackoffMax       = 2 * time.Second
)

// A relay pod that is draining sends relayDrainHintKind to agents that list
// relayDrainHintCapability in relayAgentCapabilitiesHeader; the agent then
// reattaches through another pod while the old connection finishes its
// in-flight streams. The relay pings an agent that lists
// relayLivenessCapability and closes it after 20 s with nothing received, so
// the read loop must never block on one stream.
const (
	relayAgentCapabilitiesHeader = "X-Relay-Agent-Capabilities"
	relayDrainHintCapability     = "drain-hint"
	relayLivenessCapability      = "liveness"
	relayDrainHintKind           = "relay.drain"
)

// relayRequestBodyQueueChunks bounds one stream's undelivered request body:
// 16 MiB at the relay's 32 KiB chunks.
const relayRequestBodyQueueChunks = 512

var errRelayDrainHint = errors.New("relay pod is draining and asked this agent to reattach")

var relayHopByHopHeaders = map[string]bool{
	"connection":               true,
	"keep-alive":               true,
	"proxy-authenticate":       true,
	"proxy-authorization":      true,
	"te":                       true,
	"trailer":                  true,
	"transfer-encoding":        true,
	"upgrade":                  true,
	"host":                     true,
	"sec-websocket-accept":     true,
	"sec-websocket-extensions": true,
	"sec-websocket-key":        true,
	"sec-websocket-version":    true,
	"sec-websocket-protocol":   true,
}

var relayRequestManagedHeaders = map[string]bool{
	"content-length": true,
}

// CheckRelayConnectivity verifies the Revyl backend /health_check endpoint responds with < 400.
func CheckRelayConnectivity(ctx context.Context, apiClient *api.Client) error {
	if apiClient == nil {
		return fmt.Errorf("relay requires an authenticated API client")
	}

	healthURL := strings.TrimRight(apiClient.BaseURL(), "/") + "/health_check"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
	if err != nil {
		return fmt.Errorf("failed to create relay health check request: %w", err)
	}
	backendheaders.SetCloudAgentConversationContext(req)

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach Revyl backend relay: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("relay health check returned HTTP %d", resp.StatusCode)
	}
	return nil
}

type relayEnvelope struct {
	Kind           string              `json:"kind"`
	StreamID       string              `json:"stream_id,omitempty"`
	Method         string              `json:"method,omitempty"`
	Path           string              `json:"path,omitempty"`
	Query          string              `json:"query,omitempty"`
	Headers        map[string][]string `json:"headers,omitempty"`
	Traceparent    string              `json:"traceparent,omitempty"`
	RequestClass   string              `json:"request_class,omitempty"`
	ResponseWindow int                 `json:"response_window,omitempty"`
	Status         int                 `json:"status,omitempty"`
	Message        string              `json:"message,omitempty"`
	BodyChunkB64   string              `json:"body_chunk_b64,omitempty"`
	Text           string              `json:"text,omitempty"`
	Binary         bool                `json:"binary,omitempty"`
	CloseCode      int                 `json:"close_code,omitempty"`
	Subprotocols   []string            `json:"subprotocols,omitempty"`
	Subprotocol    string              `json:"subprotocol,omitempty"`
}

const maxRelayResponseWindow = 64

func boundedRelayResponseWindow(responseWindow int) int {
	if responseWindow <= 0 {
		return 0
	}
	if responseWindow > maxRelayResponseWindow {
		return maxRelayResponseWindow
	}
	return responseWindow
}

type relayHTTPStream struct {
	bodyWriter *io.PipeWriter
	// body and bodyDone are touched only by the read loop.
	body            chan []byte
	bodyDone        bool
	cancel          context.CancelFunc
	responseCredits chan struct{}
}

type relayWSStream struct {
	conn   *websocket.Conn
	mu     sync.Mutex
	cancel context.CancelFunc
}

func (s *relayWSStream) close(closeCode int) {
	s.cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return
	}
	if closeCode != 0 {
		_ = s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(wireSafeCloseCode(closeCode), ""), time.Now().Add(2*time.Second))
	}
	_ = s.conn.Close()
}

// wireSafeCloseCode maps close codes that RFC 6455 reserves for local
// reporting, such as 1006 for a connection dropped without a close frame, to
// codes a peer accepts. Node's ws treats a reserved code as a protocol error.
func wireSafeCloseCode(code int) int {
	switch {
	case code == websocket.CloseNoStatusReceived:
		return websocket.CloseNormalClosure
	case code >= 1000 && code <= 1014 && code != 1004 && code != 1005 && code != 1006, code >= 3000 && code <= 4999:
		return code
	default:
		return websocket.CloseGoingAway
	}
}

type relayRuntime struct {
	ctx         context.Context
	cancel      context.CancelFunc
	localPort   int
	conn        *websocket.Conn
	httpClient  *http.Client
	traceClient *api.Client
	onLog       func(string)

	writeMu  sync.Mutex
	streamMu sync.Mutex

	httpStreams map[string]*relayHTTPStream
	wsStreams   map[string]*relayWSStream
	tcpStreams  map[string]*relayTCPStream
	tcpBridge   *TCPBridge

	disconnectOnce  sync.Once
	intentionalStop atomic.Bool
	drainHinted     atomic.Bool
	onDisconnect    func(error)
	onFailure       func(RuntimeFailure)
}

func newRelayRuntime(
	parent context.Context,
	localPort int,
	conn *websocket.Conn,
	traceClient *api.Client,
	onLog func(string),
	onDisconnect func(error),
	onFailure func(RuntimeFailure),
) *relayRuntime {
	ctx, cancel := context.WithCancel(parent)
	return &relayRuntime{
		ctx:          ctx,
		cancel:       cancel,
		localPort:    localPort,
		conn:         conn,
		traceClient:  traceClient,
		onLog:        onLog,
		onDisconnect: onDisconnect,
		onFailure:    onFailure,
		httpClient: &http.Client{
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
				DisableCompression:  false,
				DialContext: (&net.Dialer{
					Timeout:   10 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
			},
		},
		httpStreams: make(map[string]*relayHTTPStream),
		wsStreams:   make(map[string]*relayWSStream),
		tcpStreams:  make(map[string]*relayTCPStream),
	}
}

func (r *relayRuntime) log(format string, args ...interface{}) {
	if r.onLog != nil {
		r.onLog(fmt.Sprintf(format, args...))
	}
}

func (r *relayRuntime) start() {
	go r.readLoop()
}

func (r *relayRuntime) stop() {
	r.intentionalStop.Store(true)
	r.cancel()
	_ = r.conn.Close()

	r.streamMu.Lock()
	httpStreams := r.httpStreams
	wsStreams := r.wsStreams
	tcpStreams := r.tcpStreams
	r.httpStreams = make(map[string]*relayHTTPStream)
	r.wsStreams = make(map[string]*relayWSStream)
	r.tcpStreams = make(map[string]*relayTCPStream)
	r.streamMu.Unlock()

	for _, stream := range tcpStreams {
		stream.close()
	}

	for _, stream := range httpStreams {
		stream.cancel()
		_ = stream.bodyWriter.Close()
	}
	for _, stream := range wsStreams {
		stream.close(0)
	}
}

func (r *relayRuntime) readLoop() {
	defer r.stop()
	for {
		_, message, err := r.conn.ReadMessage()
		if err != nil {
			r.signalDisconnect(fmt.Errorf("relay websocket disconnected: %w", err))
			return
		}
		var env relayEnvelope
		if err := json.Unmarshal(message, &env); err != nil {
			r.log("[relay] failed to decode upstream message: %v", err)
			continue
		}
		r.handleEnvelope(env)
	}
}

func (r *relayRuntime) signalDisconnect(err error) {
	if r.intentionalStop.Load() {
		return
	}
	r.disconnectOnce.Do(func() {
		if r.onDisconnect != nil {
			r.onDisconnect(err)
		}
	})
}

func (r *relayRuntime) signalFailure(f RuntimeFailure) {
	if r.onFailure == nil {
		return
	}
	if f.Port == 0 {
		f.Port = r.localPort
	}
	r.onFailure(f)
}

func (r *relayRuntime) sendEnvelope(env relayEnvelope) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()

	payload, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("failed to encode relay message: %w", err)
	}
	if err := r.conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		_ = r.conn.Close()
		return err
	}
	if err := r.conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		_ = r.conn.Close()
		return err
	}
	return nil
}

func (r *relayRuntime) handleEnvelope(env relayEnvelope) {
	if env.Kind == relayDrainHintKind {
		r.drainHinted.Store(true)
		r.signalDisconnect(errRelayDrainHint)
		return
	}
	if r.tcpBridge != nil {
		r.handleTunnelEnvelope(env)
		return
	}
	switch env.Kind {
	case "http.request.start":
		r.handleHTTPRequestStart(env)
	case "http.request.body":
		r.handleHTTPRequestBody(env)
	case "http.request.end":
		r.handleHTTPRequestEnd(env)
	case "http.response.credit":
		r.handleHTTPResponseCredit(env)
	case "ws.start":
		r.handleWSStart(env)
	case "ws.message":
		r.handleWSMessage(env)
	case "ws.close":
		r.handleWSClose(env)
	case "stream.error":
		r.handleStreamError(env)
	case "ping":
		_ = r.sendEnvelope(relayEnvelope{Kind: "pong"})
	}
}

// handleTunnelEnvelope serves a destination tunnel's relay, which carries
// only tunnel streams: anything else is refused.
func (r *relayRuntime) handleTunnelEnvelope(env relayEnvelope) {
	switch env.Kind {
	case "ws.start":
		r.handleTCPStart(env)
	case "ws.message", "ws.close", "stream.error":
		r.deliverTCP(env)
	case "http.request.start":
		_ = r.sendEnvelope(relayEnvelope{Kind: "stream.error", StreamID: env.StreamID, Message: "this relay carries a tunnel only"})
	case "ping":
		_ = r.sendEnvelope(relayEnvelope{Kind: "pong"})
	}
}

func (r *relayRuntime) handleHTTPRequestStart(env relayEnvelope) {
	startedAt := time.Now()
	targetURL := url.URL{
		Scheme:   "http",
		Host:     fmt.Sprintf("127.0.0.1:%d", r.localPort),
		Path:     env.Path,
		RawQuery: env.Query,
	}

	ctx, cancel := context.WithCancel(r.ctx)
	bodyReader, bodyWriter := io.Pipe()
	context.AfterFunc(ctx, func() { _ = bodyReader.CloseWithError(context.Canceled) })
	req, err := http.NewRequestWithContext(ctx, env.Method, targetURL.String(), bodyReader)
	if err != nil {
		cancel()
		r.exportLocalMetroTrace(env, 0, nil, startedAt, time.Now(), 0, 0, err.Error())
		_ = r.sendEnvelope(relayEnvelope{
			Kind:     "stream.error",
			StreamID: env.StreamID,
			Message:  fmt.Sprintf("failed to create local request: %v", err),
		})
		return
	}
	req.Header = relayHeadersToHTTP(env.Headers)

	responseWindow := boundedRelayResponseWindow(env.ResponseWindow)
	var responseCredits chan struct{}
	if responseWindow > 0 {
		responseCredits = make(chan struct{}, responseWindow)
		for range responseWindow {
			responseCredits <- struct{}{}
		}
	}
	r.streamMu.Lock()
	stream := &relayHTTPStream{bodyWriter: bodyWriter, body: make(chan []byte, relayRequestBodyQueueChunks), cancel: cancel, responseCredits: responseCredits}
	r.httpStreams[env.StreamID] = stream
	r.streamMu.Unlock()
	go pumpRelayRequestBody(ctx, stream.body, bodyWriter)

	go func() {
		statusCode := 0
		var ttfb time.Duration
		var firstBodyByte time.Duration
		var responseHeaders http.Header
		errorMessage := ""
		defer func() {
			r.streamMu.Lock()
			delete(r.httpStreams, env.StreamID)
			r.streamMu.Unlock()
			r.exportLocalMetroTrace(env, statusCode, responseHeaders, startedAt, time.Now(), ttfb, firstBodyByte, errorMessage)
			cancel()
		}()

		resp, err := r.httpClient.Do(req)
		if err != nil {
			errorMessage = fmt.Sprintf("local dev server request failed: %v", err)
			if isLocalConnectionRefused(err) {
				r.signalFailure(RuntimeFailure{
					Kind:   RuntimeFailureLocalDevServerDown,
					Port:   r.localPort,
					Detail: errorMessage,
					Fatal:  true,
					Err:    err,
				})
			}
			if ctx.Err() == nil {
				_ = r.sendEnvelope(relayEnvelope{
					Kind:     "stream.error",
					StreamID: env.StreamID,
					Message:  fmt.Sprintf("local dev server request failed: %v", err),
				})
			}
			return
		}
		defer resp.Body.Close()
		statusCode = resp.StatusCode
		responseHeaders = responseHeaderSnapshot(resp, env)
		ttfb = time.Since(startedAt)
		if resp.StatusCode >= http.StatusInternalServerError {
			r.signalFailure(RuntimeFailure{
				Kind:   RuntimeFailureMetro500,
				Port:   r.localPort,
				Detail: fmt.Sprintf("Metro returned HTTP %d for %s", resp.StatusCode, env.Path),
				Fatal:  false,
			})
		}

		if err := r.sendEnvelope(relayEnvelope{
			Kind:     "http.response.start",
			StreamID: env.StreamID,
			Status:   resp.StatusCode,
			Headers:  relayHeadersFromHTTP(responseHeaders),
		}); err != nil {
			return
		}

		buf := make([]byte, relayChunkSize)
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				if responseCredits != nil {
					select {
					case <-responseCredits:
					case <-ctx.Done():
						return
					}
				}
				if firstBodyByte == 0 {
					firstBodyByte = time.Since(startedAt)
				}
				chunk := base64.StdEncoding.EncodeToString(buf[:n])
				if err := r.sendEnvelope(relayEnvelope{
					Kind:         "http.response.body",
					StreamID:     env.StreamID,
					BodyChunkB64: chunk,
				}); err != nil {
					return
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				errorMessage = fmt.Sprintf("failed reading local response body: %v", readErr)
				_ = r.sendEnvelope(relayEnvelope{
					Kind:     "stream.error",
					StreamID: env.StreamID,
					Message:  fmt.Sprintf("failed reading local response body: %v", readErr),
				})
				return
			}
		}

		_ = r.sendEnvelope(relayEnvelope{
			Kind:     "http.response.end",
			StreamID: env.StreamID,
		})
	}()
}

func (r *relayRuntime) exportLocalMetroTrace(env relayEnvelope, statusCode int, responseHeaders http.Header, startedAt time.Time, endedAt time.Time, ttfb time.Duration, firstBodyByte time.Duration, errorMessage string) {
	if r.traceClient == nil || strings.TrimSpace(env.Traceparent) == "" {
		return
	}
	input := api.HotReloadLocalMetroSpanInput{
		ParentTraceparent: env.Traceparent,
		Method:            env.Method,
		Path:              env.Path,
		RequestClass:      env.RequestClass,
		Platform:          relayEnvelopePlatform(env),
		StatusCode:        statusCode,
		StartedAt:         startedAt,
		EndedAt:           endedAt,
		TTFB:              ttfb,
		FirstBodyByte:     firstBodyByte,
		Error:             errorMessage,
	}
	input.RangePresent = headerPresent(http.Header(env.Headers), "Range")
	input.ResponseContentType = sanitizedHeaderValue(responseHeaders.Get("Content-Type"))
	input.ResponseContentLengthPresent = headerPresent(responseHeaders, "Content-Length")
	input.ResponseContentRangePresent = headerPresent(responseHeaders, "Content-Range")
	input.ResponseAcceptRangesPresent = headerPresent(responseHeaders, "Accept-Ranges")
	go func() {
		ctx, cancel := context.WithTimeout(r.ctx, time.Second)
		defer cancel()
		_ = r.traceClient.ExportHotReloadLocalMetroSpan(ctx, input)
	}()
}

func relayEnvelopePlatform(env relayEnvelope) string {
	if query, err := url.ParseQuery(env.Query); err == nil {
		if platform := strings.TrimSpace(query.Get("platform")); platform != "" {
			return platform
		}
	}
	return strings.TrimSpace(http.Header(env.Headers).Get("expo-platform"))
}

func pumpRelayRequestBody(ctx context.Context, body <-chan []byte, writer *io.PipeWriter) {
	for {
		select {
		case <-ctx.Done():
			_ = writer.CloseWithError(ctx.Err())
			return
		case chunk, ok := <-body:
			if !ok {
				_ = writer.Close()
				return
			}
			if _, err := writer.Write(chunk); err != nil {
				return
			}
		}
	}
}

func (r *relayRuntime) handleHTTPRequestBody(env relayEnvelope) {
	r.streamMu.Lock()
	stream := r.httpStreams[env.StreamID]
	r.streamMu.Unlock()
	if stream == nil || stream.bodyDone {
		return
	}
	chunk, err := base64.StdEncoding.DecodeString(env.BodyChunkB64)
	if err != nil {
		r.failHTTPRequestBody(env.StreamID, stream, "invalid request body chunk")
		return
	}
	select {
	case stream.body <- chunk:
	default:
		r.failHTTPRequestBody(env.StreamID, stream, "local dev server is not reading the request body")
	}
}

func (r *relayRuntime) failHTTPRequestBody(streamID string, stream *relayHTTPStream, message string) {
	stream.bodyDone = true
	stream.cancel()
	r.log("[relay] request failed: %s", message)
	go func() { _ = r.sendEnvelope(relayEnvelope{Kind: "stream.error", StreamID: streamID, Message: message}) }()
}

func (r *relayRuntime) handleHTTPRequestEnd(env relayEnvelope) {
	r.streamMu.Lock()
	stream := r.httpStreams[env.StreamID]
	r.streamMu.Unlock()
	if stream == nil || stream.bodyDone {
		return
	}
	stream.bodyDone = true
	close(stream.body)
}

func (r *relayRuntime) handleHTTPResponseCredit(env relayEnvelope) {
	r.streamMu.Lock()
	stream := r.httpStreams[env.StreamID]
	r.streamMu.Unlock()
	if stream == nil || stream.responseCredits == nil {
		return
	}
	select {
	case stream.responseCredits <- struct{}{}:
	default:
	}
}

func (r *relayRuntime) handleWSStart(env relayEnvelope) {
	ctx, cancel := context.WithCancel(r.ctx)
	stream := &relayWSStream{cancel: cancel}
	r.streamMu.Lock()
	r.wsStreams[env.StreamID] = stream
	r.streamMu.Unlock()
	go r.runWSStream(ctx, stream, env)
}

func (r *relayRuntime) runWSStream(ctx context.Context, stream *relayWSStream, env relayEnvelope) {
	defer func() {
		stream.close(0)
		r.streamMu.Lock()
		delete(r.wsStreams, env.StreamID)
		r.streamMu.Unlock()
	}()
	for _, protocol := range env.Subprotocols {
		if !validRelaySubprotocol(protocol) {
			_ = r.sendEnvelope(relayEnvelope{Kind: "stream.error", StreamID: env.StreamID, Message: "invalid websocket subprotocol offer"})
			return
		}
	}
	targetURL := url.URL{
		Scheme:   "ws",
		Host:     fmt.Sprintf("127.0.0.1:%d", r.localPort),
		Path:     env.Path,
		RawQuery: env.Query,
	}

	dialer := websocket.Dialer{HandshakeTimeout: 30 * time.Second, Subprotocols: env.Subprotocols}
	stopDialCancellation := func() bool { return false }
	defer func() { stopDialCancellation() }()
	dialer.NetDialContext = func(dialCtx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(dialCtx, network, address)
		if err == nil {
			stopDialCancellation = context.AfterFunc(ctx, func() { _ = conn.Close() })
		}
		return conn, err
	}
	localConn, response, err := dialer.DialContext(ctx, targetURL.String(), relayHeadersToHTTP(env.Headers))
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if isLocalConnectionRefused(err) {
			r.signalFailure(RuntimeFailure{
				Kind:   RuntimeFailureLocalDevServerDown,
				Port:   r.localPort,
				Detail: fmt.Sprintf("failed to connect to local websocket: %v", err),
				Fatal:  true,
				Err:    err,
			})
		}
		_ = r.sendEnvelope(relayEnvelope{
			Kind:     "stream.error",
			StreamID: env.StreamID,
			Message:  fmt.Sprintf("failed to connect to local websocket: %v", err),
		})
		return
	}

	stream.mu.Lock()
	if ctx.Err() != nil {
		stream.mu.Unlock()
		_ = localConn.Close()
		return
	}
	stream.conn = localConn
	stream.mu.Unlock()
	selected := localConn.Subprotocol()
	selectionValid := len(response.Header.Values("Sec-WebSocket-Protocol")) == 0
	if selected != "" && len(response.Header.Values("Sec-WebSocket-Protocol")) == 1 {
		offered := false
		for _, protocol := range env.Subprotocols {
			offered = offered || protocol == selected
		}
		selectionValid = validRelaySubprotocol(selected) && offered
	}
	if !selectionValid {
		_ = r.sendEnvelope(relayEnvelope{Kind: "stream.error", StreamID: env.StreamID, Message: "invalid upstream websocket subprotocol selection"})
		return
	}

	if err := r.sendEnvelope(relayEnvelope{
		Kind:        "ws.opened",
		StreamID:    env.StreamID,
		Subprotocol: selected,
	}); err != nil {
		return
	}

	for {
		messageType, payload, err := localConn.ReadMessage()
		if err != nil {
			closeCode := websocket.CloseNormalClosure
			if ce, ok := err.(*websocket.CloseError); ok {
				closeCode = ce.Code
			}
			_ = r.sendEnvelope(relayEnvelope{
				Kind:      "ws.close",
				StreamID:  env.StreamID,
				CloseCode: wireSafeCloseCode(closeCode),
			})
			return
		}

		msg := relayEnvelope{
			Kind:     "ws.message",
			StreamID: env.StreamID,
			Binary:   messageType == websocket.BinaryMessage,
		}
		if msg.Binary {
			msg.BodyChunkB64 = base64.StdEncoding.EncodeToString(payload)
		} else {
			msg.Text = string(payload)
		}
		if err := r.sendEnvelope(msg); err != nil {
			return
		}
	}
}

func validRelaySubprotocol(protocol string) bool {
	return protocol != "" && strings.IndexFunc(protocol, func(c rune) bool {
		return c <= 32 || c >= 127 || strings.ContainsRune("()<>@,;:\\\"/[]?={}", c)
	}) == -1
}

func (r *relayRuntime) handleWSMessage(env relayEnvelope) {
	r.streamMu.Lock()
	stream := r.wsStreams[env.StreamID]
	r.streamMu.Unlock()
	if stream == nil {
		return
	}

	messageType := websocket.TextMessage
	data := []byte(env.Text)
	if env.Binary {
		messageType = websocket.BinaryMessage
		decoded, err := base64.StdEncoding.DecodeString(env.BodyChunkB64)
		if err != nil {
			_ = r.sendEnvelope(relayEnvelope{
				Kind:     "stream.error",
				StreamID: env.StreamID,
				Message:  fmt.Sprintf("failed to decode websocket payload: %v", err),
			})
			return
		}
		data = decoded
	}

	stream.mu.Lock()
	if stream.conn == nil {
		stream.mu.Unlock()
		return
	}
	err := stream.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err == nil {
		err = stream.conn.WriteMessage(messageType, data)
	}
	stream.mu.Unlock()
	if err != nil {
		stream.close(0)
	}
}

func (r *relayRuntime) handleWSClose(env relayEnvelope) {
	r.streamMu.Lock()
	stream := r.wsStreams[env.StreamID]
	r.streamMu.Unlock()
	if stream == nil {
		return
	}
	stream.close(env.CloseCode)
}

func (r *relayRuntime) handleStreamError(env relayEnvelope) {
	r.streamMu.Lock()
	httpStream := r.httpStreams[env.StreamID]
	wsStream := r.wsStreams[env.StreamID]
	r.streamMu.Unlock()

	if httpStream != nil {
		httpStream.cancel()
		_ = httpStream.bodyWriter.CloseWithError(fmt.Errorf("%s", env.Message))
	}
	if wsStream != nil {
		wsStream.close(0)
	}
}

func responseHeaderSnapshot(resp *http.Response, env relayEnvelope) http.Header {
	headers := make(http.Header)
	if resp == nil {
		return headers
	}
	for key, values := range resp.Header {
		copied := append([]string(nil), values...)
		headers[key] = copied
	}
	preserveContentLength := shouldPreserveResponseContentLength(env.RequestClass, env.Method, headerPresent(http.Header(env.Headers), "Range"), resp.StatusCode)
	if !preserveContentLength {
		headers.Del("Content-Length")
		return headers
	}
	if resp.ContentLength >= 0 && !headerPresent(headers, "Content-Length") {
		headers.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	return headers
}

func shouldPreserveResponseContentLength(requestClass string, method string, rangePresent bool, status int) bool {
	return strings.TrimSpace(requestClass) == "asset" ||
		strings.EqualFold(method, http.MethodHead) ||
		rangePresent ||
		status == http.StatusPartialContent
}

func headerPresent(headers http.Header, key string) bool {
	return strings.TrimSpace(headers.Get(key)) != ""
}

func sanitizedHeaderValue(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 120 {
		return value[:120]
	}
	return value
}

func relayHeadersToHTTP(raw map[string][]string) http.Header {
	headers := make(http.Header)
	for key, values := range raw {
		headerKey := strings.ToLower(key)
		if relayHopByHopHeaders[headerKey] || relayRequestManagedHeaders[headerKey] {
			continue
		}
		for _, value := range values {
			headers.Add(key, value)
		}
	}
	return headers
}

func relayHeadersFromHTTP(raw http.Header) map[string][]string {
	headers := make(map[string][]string, len(raw))
	for key, values := range raw {
		if relayHopByHopHeaders[strings.ToLower(key)] {
			continue
		}
		copied := make([]string, len(values))
		copy(copied, values)
		headers[key] = copied
	}
	return headers
}

// RelayTunnelBackend exposes the local dev server through the backend-owned relay.
type RelayTunnelBackend struct {
	client   *api.Client
	provider string

	mu              sync.Mutex
	connectMu       sync.Mutex
	session         *api.HotReloadRelaySession
	runtime         *relayRuntime
	localPort       int
	runCtx          context.Context
	cancel          context.CancelFunc
	healthCtx       context.Context
	healthCancel    context.CancelFunc
	heartbeatCancel context.CancelFunc
	onLog           func(string)
	failures        chan RuntimeFailure
	stopped         bool
	disconnects     chan error
	tcpBridge       *TCPBridge

	reconnectJitter func(n time.Duration) time.Duration
	reconnectAfter  func(time.Duration) <-chan time.Time
}

func NewRelayTunnelBackend(client *api.Client, provider string) TunnelBackend {
	return &RelayTunnelBackend{
		client:      client,
		provider:    provider,
		disconnects: make(chan error, 4),
		failures:    make(chan RuntimeFailure, 16),
	}
}

// NewRelayTCPTunnelBackend serves a destination tunnel: its relay carries
// only streams that bridge accepts, and no local dev server.
func NewRelayTCPTunnelBackend(client *api.Client, bridge *TCPBridge) *RelayTunnelBackend {
	backend := NewRelayTunnelBackend(client, "tunnel").(*RelayTunnelBackend)
	backend.tcpBridge = bridge
	return backend
}

func (r *RelayTunnelBackend) SetLogCallback(cb func(string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onLog = cb
}

func (r *RelayTunnelBackend) log(format string, args ...interface{}) {
	r.mu.Lock()
	cb := r.onLog
	r.mu.Unlock()
	if cb != nil {
		cb(fmt.Sprintf(format, args...))
	}
}

func (r *RelayTunnelBackend) Failures() <-chan RuntimeFailure {
	return r.failures
}

func (r *RelayTunnelBackend) emitFailure(f RuntimeFailure) {
	r.mu.Lock()
	provider := r.provider
	localPort := r.localPort
	relayID := ""
	if r.session != nil {
		relayID = r.session.RelayID
	}
	r.mu.Unlock()

	f = f.WithDefaults(provider, localPort, relayID)
	if f.Kind == "" {
		return
	}
	select {
	case r.failures <- f:
	default:
	}
}

func (r *RelayTunnelBackend) Metadata() TunnelBackendInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	info := TunnelBackendInfo{Transport: "relay"}
	if r.session != nil {
		info.RelayID = r.session.RelayID
	}
	return info
}

// Start provisions the relay session and connects the CLI websocket.
func (r *RelayTunnelBackend) Start(ctx context.Context, localPort int) (string, error) {
	if r.client == nil {
		return "", fmt.Errorf("relay transport requires an authenticated API client")
	}

	r.mu.Lock()
	if r.stopped {
		r.stopped = false
	}
	r.localPort = localPort
	r.mu.Unlock()

	session, err := r.createRelaySession(ctx)
	if err != nil {
		return "", err
	}

	r.mu.Lock()
	r.session = session
	runCtx, cancel := context.WithCancel(ctx)
	r.runCtx = runCtx
	r.cancel = cancel
	r.mu.Unlock()

	r.log("[relay] reserved relay session id=%s transport=relay", session.RelayID)
	if err := r.connectRuntime(runCtx, localPort); err != nil {
		_ = r.revokeRelaySession(context.Background(), session.RelayID)
		r.mu.Lock()
		r.session = nil
		r.runCtx = nil
		r.cancel = nil
		r.mu.Unlock()
		return "", err
	}
	return session.PublicURL, nil
}

func (r *RelayTunnelBackend) createRelaySession(
	ctx context.Context,
) (*api.HotReloadRelaySession, error) {
	session, err := r.client.CreateHotReloadRelay(ctx, api.HotReloadRelayCreateParams{
		Provider: strings.TrimSpace(r.provider),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create relay session: %w", err)
	}
	return session, nil
}

func (r *RelayTunnelBackend) heartbeatRelaySession(
	ctx context.Context,
	relayID string,
) (*api.HotReloadRelayHeartbeatStatus, error) {
	resp, err := r.client.HeartbeatHotReloadRelay(ctx, relayID)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (r *RelayTunnelBackend) revokeRelaySession(ctx context.Context, relayID string) error {
	return r.client.RevokeHotReloadRelay(ctx, relayID)
}

func (r *RelayTunnelBackend) connectRuntime(ctx context.Context, localPort int) error {
	r.connectMu.Lock()
	defer r.connectMu.Unlock()

	r.mu.Lock()
	session := r.session
	r.mu.Unlock()
	if session == nil {
		return fmt.Errorf("relay session is not initialized")
	}

	wsURL, err := session.ConnectWebSocketURL()
	if err != nil {
		return err
	}
	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: 30 * time.Second,
	}
	headers := http.Header{
		"User-Agent": []string{"revyl-cli-relay"},
	}
	if authHeader := session.ConnectAuthHeader(); authHeader != "" {
		headers.Set("Authorization", authHeader)
	}
	headers.Set(relayAgentCapabilitiesHeader, relayDrainHintCapability+","+relayLivenessCapability)
	conn, _, err := dialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		return fmt.Errorf("failed to connect relay websocket; check sandbox network permissions, HTTP_PROXY/HTTPS_PROXY, and trusted CA certificates: %w", err)
	}

	runtime := newRelayRuntime(ctx, localPort, conn, r.client, func(msg string) {
		r.log("%s", msg)
	}, func(err error) {
		select {
		case r.disconnects <- err:
		default:
		}
	}, func(f RuntimeFailure) {
		r.emitFailure(f)
	})
	runtime.tcpBridge = r.tcpBridge
	runtime.start()

	r.mu.Lock()
	oldRuntime := r.runtime
	r.runtime = runtime
	r.mu.Unlock()

	switch {
	case oldRuntime == nil:
	case oldRuntime.drainHinted.Load():
		// The draining relay closes it once its in-flight streams end.
		context.AfterFunc(oldRuntime.ctx, oldRuntime.stop)
	default:
		oldRuntime.stop()
	}
	return nil
}

// Reacquire creates and connects a replacement relay session for the same local port.
func (r *RelayTunnelBackend) Reacquire(ctx context.Context) (*RelayReacquireResult, error) {
	r.mu.Lock()
	oldSession := r.session
	localPort := r.localPort
	runCtx := r.runCtx
	stopped := r.stopped
	r.mu.Unlock()

	if stopped {
		return nil, fmt.Errorf("relay backend is stopped")
	}
	if oldSession == nil {
		return nil, fmt.Errorf("relay session is not initialized")
	}
	if localPort <= 0 {
		return nil, fmt.Errorf("local dev server port is not configured")
	}

	session, err := r.createRelaySession(ctx)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		_ = r.revokeRelaySession(context.Background(), session.RelayID)
		return nil, fmt.Errorf("relay backend stopped during recovery")
	}
	r.session = session
	if runCtx == nil {
		runCtx = ctx
		r.runCtx = ctx
	}
	r.mu.Unlock()

	if err := r.connectRuntime(runCtx, localPort); err != nil {
		_ = r.revokeRelaySession(context.Background(), session.RelayID)
		r.mu.Lock()
		r.session = oldSession
		r.mu.Unlock()
		return nil, fmt.Errorf("failed to connect replacement relay websocket: %w", err)
	}

	r.restartHeartbeatMonitor()
	if oldSession != nil && strings.TrimSpace(oldSession.RelayID) != "" && oldSession.RelayID != session.RelayID {
		if err := r.revokeRelaySession(context.Background(), oldSession.RelayID); err != nil {
			r.log("[relay] old relay revoke skipped after recovery: %v", err)
		}
	}

	transport := strings.TrimSpace(session.Transport)
	if transport == "" {
		transport = "relay"
	}
	return &RelayReacquireResult{
		TunnelURL: session.PublicURL,
		RelayID:   session.RelayID,
		Transport: transport,
	}, nil
}

// StartHealthMonitor starts relay heartbeat and reconnect monitors.
func (r *RelayTunnelBackend) StartHealthMonitor(ctx context.Context) {
	r.mu.Lock()
	if r.healthCancel != nil {
		r.mu.Unlock()
		return
	}
	monitorCtx, cancel := context.WithCancel(ctx)
	heartbeatCtx, heartbeatCancel := context.WithCancel(monitorCtx)
	r.healthCtx = monitorCtx
	r.healthCancel = cancel
	r.heartbeatCancel = heartbeatCancel
	r.mu.Unlock()

	go r.heartbeatLoop(heartbeatCtx)
	go r.reconnectLoop(monitorCtx)
}

func (r *RelayTunnelBackend) restartHeartbeatMonitor() {
	r.mu.Lock()
	monitorCtx := r.healthCtx
	stopped := r.stopped
	hasSession := r.session != nil
	if r.heartbeatCancel != nil {
		r.heartbeatCancel()
		r.heartbeatCancel = nil
	}
	if monitorCtx == nil || stopped || !hasSession {
		r.mu.Unlock()
		return
	}
	heartbeatCtx, heartbeatCancel := context.WithCancel(monitorCtx)
	r.heartbeatCancel = heartbeatCancel
	r.mu.Unlock()

	go r.heartbeatLoop(heartbeatCtx)
}

func (r *RelayTunnelBackend) heartbeatLoop(ctx context.Context) {
	ticker := time.NewTicker(relayHeartbeatEvery)
	defer ticker.Stop()

	consecutiveFailures := 0
	var inactiveSince time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.mu.Lock()
			session := r.session
			stopped := r.stopped
			r.mu.Unlock()
			if stopped || session == nil {
				return
			}
			status, err := r.heartbeatRelaySession(ctx, session.RelayID)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				r.log("[relay] heartbeat failed: %v", err)
				consecutiveFailures++
				if isRelayNotFoundError(err) {
					r.emitFailure(RuntimeFailure{
						Kind:    RuntimeFailureRelayLeaseExpired,
						RelayID: session.RelayID,
						Detail:  fmt.Sprintf("relay %s no longer exists", session.RelayID),
						Fatal:   true,
						Err:     err,
					})
					return
				}
				if consecutiveFailures >= relayHeartbeatFailuresBeforeFatal {
					r.emitFailure(RuntimeFailure{
						Kind:    RuntimeFailureRelayUnreachable,
						RelayID: session.RelayID,
						Detail:  fmt.Sprintf("relay heartbeat failed %d times in a row: %v", consecutiveFailures, err),
						Fatal:   true,
						Err:     err,
					})
					return
				}
				continue
			}
			consecutiveFailures = 0
			if status != nil && !status.Active {
				if inactiveSince.IsZero() {
					inactiveSince = time.Now()
					continue
				}
				if time.Since(inactiveSince) >= relayReconnectFailureTimeout {
					r.emitFailure(RuntimeFailure{
						Kind:    RuntimeFailureRelayUnreachable,
						RelayID: session.RelayID,
						Detail:  fmt.Sprintf("relay %s has no active CLI connection", session.RelayID),
						Fatal:   true,
					})
					return
				}
				continue
			}
			inactiveSince = time.Time{}
		}
	}
}

func (r *RelayTunnelBackend) reconnectLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case err := <-r.disconnects:
			r.mu.Lock()
			session := r.session
			localPort := r.localPort
			stopped := r.stopped
			r.mu.Unlock()
			if stopped || session == nil {
				return
			}
			relayID := session.RelayID
			r.log("[relay] connection lost: %v", err)
			reconnectStarted := time.Now()
			reconnectAfter := r.reconnectAfter
			if reconnectAfter == nil {
				reconnectAfter = time.After
			}
			failedAttempts := 0
			reconnectDelay := r.reconnectBackoff(failedAttempts)
			if isRelayServiceRestart(err) {
				reconnectDelay = r.drawReconnectJitter(relayRestartReconnectJitterMax)
			}
			for {
				select {
				case <-ctx.Done():
					return
				case <-reconnectAfter(reconnectDelay):
				}
				if !r.currentRelayMatches(relayID) {
					r.log("[relay] skipping stale reconnect for relay id=%s", relayID)
					break
				}
				if err := r.connectRuntime(ctx, localPort); err != nil {
					if ctx.Err() != nil {
						return
					}
					if !r.currentRelayMatches(relayID) {
						r.log("[relay] skipping stale reconnect failure for relay id=%s", relayID)
						break
					}
					r.log("[relay] reconnect failed: %v", err)
					if time.Since(reconnectStarted) >= relayReconnectFailureTimeout {
						r.emitFailure(RuntimeFailure{
							Kind:    RuntimeFailureRelayUnreachable,
							RelayID: relayID,
							Detail:  fmt.Sprintf("relay reconnect failed for %s: %v", relayReconnectFailureTimeout, err),
							Fatal:   true,
							Err:     err,
						})
						return
					}
					failedAttempts++
					reconnectDelay = r.reconnectBackoff(failedAttempts)
					continue
				}
				currentRelayID := r.currentRelayID()
				if currentRelayID == "" {
					currentRelayID = relayID
				}
				r.log("[relay] reconnected to backend relay id=%s transport=relay", currentRelayID)
				break
			}
		}
	}
}

// reconnectBackoff draws uniformly from [ceiling/2, ceiling], where the
// ceiling doubles from 250 ms to 2 s as failed redials accumulate, as
// relay-agent does, so agents dropped together by a relay crash stay spread out.
func (r *RelayTunnelBackend) reconnectBackoff(failedAttempts int) time.Duration {
	ceiling := min(relayReconnectBackoffMin<<min(failedAttempts, 3), relayReconnectBackoffMax)
	return ceiling/2 + r.drawReconnectJitter(ceiling/2+1)
}

func (r *RelayTunnelBackend) drawReconnectJitter(n time.Duration) time.Duration {
	if r.reconnectJitter != nil {
		return r.reconnectJitter(n)
	}
	return rand.N(n) // #nosec G404 -- jitter only spreads reconnect timing; it is not a security value
}

func (r *RelayTunnelBackend) currentRelayID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session == nil {
		return ""
	}
	return r.session.RelayID
}

func (r *RelayTunnelBackend) currentRelayMatches(relayID string) bool {
	return r.currentRelayID() == relayID
}

func (r *RelayTunnelBackend) Stop() error {
	r.mu.Lock()
	r.stopped = true
	runtime := r.runtime
	session := r.session
	cancel := r.cancel
	healthCancel := r.healthCancel
	heartbeatCancel := r.heartbeatCancel
	r.runtime = nil
	r.session = nil
	r.runCtx = nil
	r.cancel = nil
	r.healthCtx = nil
	r.healthCancel = nil
	r.heartbeatCancel = nil
	r.mu.Unlock()

	if heartbeatCancel != nil {
		heartbeatCancel()
	}
	if healthCancel != nil {
		healthCancel()
	}
	if cancel != nil {
		cancel()
	}
	if runtime != nil {
		runtime.stop()
	}
	if session != nil {
		if err := r.revokeRelaySession(context.Background(), session.RelayID); err != nil {
			return err
		}
	}
	return nil
}

func isRelayServiceRestart(err error) bool {
	var closeErr *websocket.CloseError
	return errors.Is(err, errRelayDrainHint) || (errors.As(err, &closeErr) && closeErr.Code == websocket.CloseServiceRestart)
}

func isRelayNotFoundError(err error) bool {
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusNotFound
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "404")
}

func (r *RelayTunnelBackend) PublicURL() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session == nil {
		return ""
	}
	return r.session.PublicURL
}
