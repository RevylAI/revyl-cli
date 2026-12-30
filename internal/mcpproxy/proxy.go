// Package mcpproxy relays an MCP host's stdio JSON-RPC messages to Revyl's
// hosted MCP endpoint, one HTTP POST per message, without answering any
// message itself.
package mcpproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/revyl/cli/internal/orgchoice"
)

// ClientHeaderValue identifies pump traffic to the hosted endpoint, so it can
// be counted apart from direct HTTP clients and the CLI's own API calls.
const ClientHeaderValue = "revyl-mcp-serve"

// RelayHostHeader carries the MCP host's self-reported name on every relayed
// request, because the hosted endpoint is stateless and sees initialize's
// clientInfo only once. It is unauthenticated and for analytics only.
const RelayHostHeader = "X-Revyl-Relay-Host"

const (
	maxRelayHostLength = 64
	clientInfoMetaKey  = "io.modelcontextprotocol/clientInfo"
)

const (
	maxMessageBytes         = 64 << 20
	maxInFlightRequests     = 16
	defaultRequestTimeout   = 10 * time.Minute
	authErrorCode           = -32001
	upstreamErrorCode       = -32603
	personalKeyRefusalText  = "personal Revyl API key"
	personalKeyRequiredCode = "personal_api_key_required"
	loginHint               = "Run `revyl auth login --no-wait --json` and post its approval_url to your user; a person must approve, and someone new to Revyl signs up on that page. After they approve, run `revyl auth login --resume` and restart this MCP server. Or set REVYL_API_KEY to a current personal Revyl API key."
)

// Outcome is the bounded result of one pump run, recorded in analytics.
type Outcome string

const (
	OutcomeCompleted             Outcome = "completed"
	OutcomeCredentialRejected    Outcome = "credential_rejected"
	OutcomeCredentialTypeRefused Outcome = "credential_type_refused"
	OutcomeNoCredential          Outcome = "no_credential"
	OutcomeRefused               Outcome = "refused"
	OutcomeUpstreamError         Outcome = "upstream_error"
)

// ErrNoCredential is returned by Run when Config.Token is empty, once the
// host's initialize request, or stdin, has ended.
var ErrNoCredential = errors.New("no Revyl credential found: run `revyl auth login`, or set REVYL_API_KEY")

// ErrCredentialRejected is returned by Run, once stdin has ended, when Revyl
// rejected the credential on any request.
var ErrCredentialRejected = errors.New("Revyl rejected the credential: run `revyl auth login`, or set REVYL_API_KEY to a current personal Revyl API key")

// ErrOrganizationRefused is returned by Run, once stdin has ended, when Revyl
// refused the organization of any request rather than its credential.
var ErrOrganizationRefused = errors.New("Revyl refused the organization, not the credential: fix it as the message above says, then restart this MCP server")

// ErrOrganizationRefusedForEnvironmentKey is ErrOrganizationRefused when an API
// key from the environment was sent with a chosen organization.
var ErrOrganizationRefusedForEnvironmentKey = errors.New("Revyl refused the organization for this API key: remove or correct --org or REVYL_ORG_ID in this MCP entry, then restart this MCP server")

// Config describes one pump run.
type Config struct {
	// Endpoint is the hosted MCP URL, such as https://backend.revyl.ai/api/v1/mcp.
	Endpoint string
	// Token is sent as `Authorization: Bearer <Token>` on every request. When
	// it is empty nothing is sent upstream: every request up to initialize
	// is answered with an error naming `revyl auth login` and Run returns
	// ErrNoCredential, so hosts show the fix instead of a closed connection.
	Token string
	// Refusal, when set, is why nothing may be sent upstream: every request up
	// to initialize is answered with it as an MCP error, and Run returns it.
	Refusal    string
	UserAgent  string
	HTTPClient *http.Client
	// RequestTimeout bounds each forwarded message; zero means ten minutes.
	RequestTimeout time.Duration
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
}

type incomingMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (m incomingMessage) isRequest() bool {
	return len(m.ID) > 0 && m.Method != ""
}

type trackedRequest struct {
	key    string
	cancel context.CancelFunc
}

type pump struct {
	cfg Config

	writeMu sync.Mutex

	stateMu         sync.Mutex
	protocolVersion string
	sessionID       string
	relayHost       string
	inFlight        map[string]*trackedRequest
	outcome         Outcome
	rejection       error
}

// Run pumps messages, at most maxInFlightRequests at a time, until stdin
// closes, then waits for in-flight requests; when ctx is cancelled it returns
// at once and abandons them. initialize is forwarded before the next message
// is read, so every later request carries the protocol version it negotiated.
func Run(ctx context.Context, cfg Config) (Outcome, error) {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	client := *cfg.HTTPClient
	client.Transport = orgchoice.Transport(client.Transport, backendURL(cfg.Endpoint))
	cfg.HTTPClient = &client
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultRequestTimeout
	}
	p := &pump{cfg: cfg, inFlight: map[string]*trackedRequest{}, outcome: OutcomeCompleted}

	readCtx, stopReading := context.WithCancel(ctx)
	defer stopReading()
	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(cfg.Stdin)
		scanner.Buffer(make([]byte, 0, 64<<10), maxMessageBytes)
		for scanner.Scan() {
			select {
			case lines <- append([]byte(nil), scanner.Bytes()...):
			case <-readCtx.Done():
				return
			}
		}
		readErr <- scanner.Err()
		close(lines)
	}()

	var wg sync.WaitGroup
	slots := make(chan struct{}, maxInFlightRequests)
read:
	for {
		var raw []byte
		select {
		case <-ctx.Done():
			break read
		case line, open := <-lines:
			if !open {
				break read
			}
			raw = line
		}
		body := bytes.TrimSpace(raw)
		if len(body) == 0 {
			continue
		}
		var message incomingMessage
		_ = json.Unmarshal(body, &message)
		if cfg.Refusal != "" || cfg.Token == "" {
			text := cfg.Refusal
			if text == "" {
				text = "No Revyl credential found. " + loginHint
			}
			p.replyError(message, authErrorCode, text, nil)
			if message.Method == "initialize" {
				break
			}
			continue
		}
		p.rememberRelayHost(message)
		if message.Method == "notifications/cancelled" {
			p.cancelRequest(message.Params)
		}
		requestCtx, cancel := context.WithCancel(ctx)
		var request *trackedRequest
		if message.isRequest() {
			request = p.track(requestKey(message.ID), cancel)
		}
		forwardOne := func() {
			defer cancel()
			if request != nil {
				defer p.untrack(request)
			}
			timedCtx, stopTimer := context.WithTimeout(requestCtx, cfg.RequestTimeout)
			defer stopTimer()
			p.forward(timedCtx, body, message)
		}
		if message.Method == "initialize" {
			forwardOne()
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			cancel()
			break read
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			forwardOne()
		}()
	}
	wg.Wait()
	if cfg.Refusal != "" {
		return OutcomeRefused, errors.New(cfg.Refusal)
	}
	if cfg.Token == "" {
		return OutcomeNoCredential, ErrNoCredential
	}
	if rejection := p.rejectionError(); rejection != nil {
		return p.currentOutcome(), rejection
	}
	if ctx.Err() != nil {
		return p.currentOutcome(), nil
	}
	if err := <-readErr; err != nil {
		return p.currentOutcome(), fmt.Errorf("reading MCP messages from stdin: %w", err)
	}
	return p.currentOutcome(), nil
}

// rememberRelayHost keeps the host name from initialize's clientInfo, or from
// the per-request clientInfo that stateless protocol versions put in _meta.
func (p *pump) rememberRelayHost(message incomingMessage) {
	var params struct {
		ClientInfo struct {
			Name string `json:"name"`
		} `json:"clientInfo"`
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if json.Unmarshal(message.Params, &params) != nil {
		return
	}
	name := ""
	if message.Method == "initialize" {
		name = params.ClientInfo.Name
	}
	var metaClientInfo struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(params.Meta[clientInfoMetaKey], &metaClientInfo) == nil && metaClientInfo.Name != "" {
		name = metaClientInfo.Name
	}
	host := sanitizeRelayHost(name)
	if host == "" {
		return
	}
	p.stateMu.Lock()
	p.relayHost = host
	p.stateMu.Unlock()
}

// sanitizeRelayHost keeps ASCII letters, digits, dashes and underscores,
// turns each run of other characters into one dash, and caps the length.
func sanitizeRelayHost(name string) string {
	var host strings.Builder
	pendingDash := false
	for _, r := range name {
		allowed := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_'
		if !allowed {
			pendingDash = host.Len() > 0
			continue
		}
		if pendingDash {
			host.WriteByte('-')
			pendingDash = false
		}
		host.WriteRune(r)
	}
	value := host.String()
	if len(value) > maxRelayHostLength {
		value = strings.TrimRight(value[:maxRelayHostLength], "-")
	}
	return value
}

// A cancellation can spell the same string ID with different JSON escapes.
// Keep strings quoted so "9" and 9 stay distinct, and never round numeric IDs.
func requestKey(raw json.RawMessage) string {
	if len(raw) > 0 && raw[0] == '"' {
		var id string
		if json.Unmarshal(raw, &id) == nil {
			return strconv.Quote(id)
		}
	}
	return string(raw)
}

func (p *pump) track(key string, cancel context.CancelFunc) *trackedRequest {
	request := &trackedRequest{key: key, cancel: cancel}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	p.inFlight[key] = request
	return request
}

func (p *pump) untrack(request *trackedRequest) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	// The client may have reused the ID after reading the response.
	if p.inFlight[request.key] == request {
		delete(p.inFlight, request.key)
	}
}

func (p *pump) cancelRequest(params json.RawMessage) {
	var cancelled struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(params, &cancelled) != nil || len(cancelled.RequestID) == 0 {
		return
	}
	key := requestKey(cancelled.RequestID)
	p.stateMu.Lock()
	request := p.inFlight[key]
	p.stateMu.Unlock()
	if request != nil {
		request.cancel()
	}
}

func (p *pump) currentOutcome() Outcome {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.outcome
}

func (p *pump) rejectionError() error {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.rejection
}

func (p *pump) recordOutcome(outcome Outcome) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if p.outcome == OutcomeCompleted || outcome == OutcomeCredentialTypeRefused {
		p.outcome = outcome
	}
}

func (p *pump) forward(ctx context.Context, body []byte, message incomingMessage) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		p.replyUpstreamError(message, "The Revyl backend URL is not valid; check REVYL_BACKEND_URL.", nil)
		return
	}
	request.Header.Set("Authorization", "Bearer "+p.cfg.Token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("X-Revyl-Client", ClientHeaderValue)
	if p.cfg.UserAgent != "" {
		request.Header.Set("User-Agent", p.cfg.UserAgent)
	}
	p.stateMu.Lock()
	if p.protocolVersion != "" {
		request.Header.Set("MCP-Protocol-Version", p.protocolVersion)
	}
	if p.sessionID != "" && message.Method != "initialize" {
		request.Header.Set("Mcp-Session-Id", p.sessionID)
	}
	if p.relayHost != "" {
		request.Header.Set(RelayHostHeader, p.relayHost)
	}
	p.stateMu.Unlock()

	response, err := p.cfg.HTTPClient.Do(request)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		var mismatch *orgchoice.MismatchError
		if errors.As(err, &mismatch) {
			fmt.Fprintln(p.cfg.Stderr, "revyl mcp serve: "+mismatch.Error())
			p.replyUpstreamError(message, "Nothing was relayed: "+mismatch.Error()+".", nil)
			return
		}
		p.replyUpstreamError(message, fmt.Sprintf("Could not reach the Revyl cloud MCP at %s: %v", p.endpointHost(), err), nil)
		return
	}
	defer response.Body.Close()
	if message.Method == "initialize" {
		p.stateMu.Lock()
		p.sessionID = response.Header.Get("Mcp-Session-Id")
		p.stateMu.Unlock()
	}

	if strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		answered, err := p.relayEventStream(response.Body, message)
		switch {
		case answered || errors.Is(ctx.Err(), context.Canceled):
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			p.replyUpstreamError(message, "The Revyl cloud MCP did not answer within the request time limit.", nil)
		case err != nil:
			p.replyUpstreamError(message, fmt.Sprintf("Reading the Revyl cloud MCP event stream failed: %v", err), nil)
		default:
			p.replyUpstreamError(message, fmt.Sprintf("The Revyl cloud MCP event stream (HTTP %d) ended before answering.", response.StatusCode), map[string]any{"http_status": response.StatusCode})
		}
		return
	}

	payload, err := io.ReadAll(io.LimitReader(response.Body, maxMessageBytes))
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		p.replyUpstreamError(message, fmt.Sprintf("Reading the Revyl cloud MCP response failed: %v", err), nil)
		return
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		p.rejectCredential(message, response.StatusCode, payload)
		return
	}
	relayed, answered := p.relayMessage(payload, message)
	switch {
	case answered || (relayed && !message.isRequest()):
	case relayed:
		p.replyUpstreamError(message, fmt.Sprintf("The Revyl cloud MCP (HTTP %d) did not answer this request.", response.StatusCode), map[string]any{"http_status": response.StatusCode})
	default:
		p.replyUpstreamError(message, upstreamStatusText(response.StatusCode), map[string]any{"http_status": response.StatusCode})
	}
}

// upstreamStatusText describes a status without the response's own text,
// which is not written for the person and may echo request data.
func upstreamStatusText(status int) string {
	switch {
	case status == http.StatusUpgradeRequired:
		return "This Revyl CLI version is too old for the Revyl cloud MCP (HTTP 426). Update the Revyl CLI, then restart the MCP server."
	case status == http.StatusTooManyRequests:
		return "The Revyl cloud MCP is rate limiting requests (HTTP 429). Wait a moment and try again."
	case status >= 500:
		return fmt.Sprintf("The Revyl cloud MCP is unavailable (HTTP %d). Try again shortly.", status)
	}
	return fmt.Sprintf("The Revyl cloud MCP answered HTTP %d without a JSON-RPC response.", status)
}

// sameID compares JSON-RPC IDs by value, keeping integers exact, since the
// hosted endpoint may respell an ID it parses and reserializes.
func sameID(a, b json.RawMessage) bool {
	decode := func(raw json.RawMessage) (any, bool) {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		return value, decoder.Decode(&value) == nil
	}
	valueA, okA := decode(a)
	valueB, okB := decode(b)
	if !okA || !okB {
		return false
	}
	switch valueA.(type) {
	case string, json.Number:
		return valueA == valueB
	}
	return false
}

func backendURL(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

func (p *pump) endpointHost() string {
	endpoint, err := url.Parse(p.cfg.Endpoint)
	if err != nil {
		return "the configured endpoint"
	}
	return endpoint.Scheme + "://" + endpoint.Host
}

// relayMessage writes raw as one stdout line when it is a JSON-RPC request,
// notification or response, so an error body such as a rate limit never
// reaches the host as one. answered reports a response to message itself.
func (p *pump) relayMessage(raw []byte, message incomingMessage) (relayed, answered bool) {
	var envelope struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.JSONRPC != "2.0" {
		return false, false
	}
	isResponse := len(envelope.ID) > 0 && (len(envelope.Result) > 0 || len(envelope.Error) > 0)
	if envelope.Method == "" && !isResponse {
		return false, false
	}
	answered = isResponse && message.isRequest() && sameID(envelope.ID, message.ID)
	if isResponse && !answered {
		return false, false
	}
	var compact bytes.Buffer
	if json.Compact(&compact, raw) != nil {
		return false, false
	}
	if message.Method == "initialize" {
		p.rememberProtocolVersion(compact.Bytes())
	}
	p.writeLine(compact.Bytes())
	return true, answered
}

// relayEventStream writes each SSE event's data as soon as the event ends,
// so a long tool call's earlier messages are not held until the stream
// closes. It reports whether any event answered the request.
func (p *pump) relayEventStream(body io.Reader, message incomingMessage) (bool, error) {
	answered := false
	var data []string
	eventBytes := 0
	flush := func() {
		if len(data) > 0 {
			if _, isAnswer := p.relayMessage([]byte(strings.Join(data, "\n")), message); isAnswer {
				answered = true
			}
		}
		data, eventBytes = nil, 0
	}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), maxMessageBytes)
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "data:"):
			eventBytes += len(line)
			if eventBytes > maxMessageBytes {
				return answered, fmt.Errorf("an event is larger than %d bytes", maxMessageBytes)
			}
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	flush()
	return answered, scanner.Err()
}

func (p *pump) replyUpstreamError(message incomingMessage, text string, data map[string]any) {
	if !message.isRequest() {
		return
	}
	p.recordOutcome(OutcomeUpstreamError)
	p.replyError(message, upstreamErrorCode, text, data)
}

func (p *pump) rememberProtocolVersion(result []byte) {
	var initialized struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if json.Unmarshal(result, &initialized) != nil || initialized.Result.ProtocolVersion == "" {
		return
	}
	p.stateMu.Lock()
	p.protocolVersion = initialized.Result.ProtocolVersion
	p.stateMu.Unlock()
}

func (p *pump) rejectCredential(message incomingMessage, status int, payload []byte) {
	outcome, rejection := OutcomeCredentialRejected, ErrCredentialRejected
	text := fmt.Sprintf("Revyl rejected this credential (HTTP %d). %s", status, loginHint)
	if message := organizationRefusal(payload); message != "" {
		text, rejection = message, ErrOrganizationRefused
		if _, isChosen := orgchoice.Chosen(); isChosen && orgchoice.IsEnvironmentKey() {
			rejection = ErrOrganizationRefusedForEnvironmentKey
		}
	} else if personalKeyRefused(payload) {
		outcome = OutcomeCredentialTypeRefused
		text = "The Revyl cloud MCP does not accept this credential type yet: it needs a personal Revyl API key, and keys with no person behind them are refused. " + loginHint
	}
	p.recordOutcome(outcome)
	p.stateMu.Lock()
	p.rejection = rejection
	p.stateMu.Unlock()
	if message.isRequest() {
		fmt.Fprintln(p.cfg.Stderr, "revyl mcp serve: "+text)
	}
	p.replyError(message, authErrorCode, text, map[string]any{"http_status": status})
}

func (p *pump) replyError(message incomingMessage, code int, text string, data map[string]any) {
	if !message.isRequest() {
		return
	}
	errorBody := map[string]any{"code": code, "message": text}
	if data != nil {
		errorBody["data"] = data
	}
	encoded, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": message.ID, "error": errorBody})
	if err != nil {
		return
	}
	p.writeLine(encoded)
}

func (p *pump) writeLine(line []byte) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, _ = p.cfg.Stdout.Write(append(line, '\n'))
}

// organizationRefusal returns the hosted endpoint's own explanation when it
// refused the organization the request named, or its absence, rather than the
// credential.
func organizationRefusal(payload []byte) string {
	var body struct {
		Detail struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			// Organizations is absent from backends that name them only in Message.
			Organizations []orgchoice.Organization `json:"organizations"`
		} `json:"detail"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return ""
	}
	if _, isChosen := orgchoice.Chosen(); isChosen && orgchoice.IsRefusedByOldServer(body.Detail.Code) {
		return "This Revyl server is too old to choose an organization. " + orgchoice.ClearHint + " Then restart this MCP server."
	}
	switch body.Detail.Code {
	case "organization_required":
		return organizationRequiredText(body.Detail.Organizations)
	case "organization_not_member", "organization_mismatch":
		return body.Detail.Message + " Then restart this MCP server."
	}
	return ""
}

// organizationRequiredText leads with the fix, since hosts cut long errors short.
func organizationRequiredText(organizations []orgchoice.Organization) string {
	text := "You belong to several organizations. Run `revyl org switch <name>`, or add --org <name> before `mcp serve` in this server's config, then restart it."
	if orgchoice.IsEnvironmentKey() {
		text = "This key works in several organizations. Add --org <name> before `mcp serve` in this server's config, or set REVYL_ORG_ID, then restart it."
	}
	if len(organizations) == 0 {
		return text + " `revyl org list` shows their names and IDs."
	}
	listed := make([]string, len(organizations))
	for index, organization := range organizations {
		listed[index] = organization.ID
		if organization.Name != "" {
			listed[index] = fmt.Sprintf("%q (%s)", organization.Name, organization.ID)
		}
	}
	return text + " Yours: " + strings.Join(listed, ", ") + "."
}

// personalKeyRefused reports the hosted endpoint's refusal of a key with no
// person behind it, which FastAPI nests under detail. It goes by the refusal's
// code, and by its wording only when a backend sends no code.
func personalKeyRefused(payload []byte) bool {
	var body struct {
		Detail struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"detail"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return false
	}
	if body.Detail.Code != "" {
		return body.Detail.Code == personalKeyRequiredCode
	}
	return strings.Contains(body.Detail.Message, personalKeyRefusalText)
}
