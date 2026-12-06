// Package timing appends phase timings of one CLI process to a JSON Lines
// file named by REVYL_TIMING_PATH, so the agent runtime that launched the
// process can trace where its time went. Without that variable it does nothing.
package timing

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const pathEnv = "REVYL_TIMING_PATH"

var (
	processStarted = time.Now()
	writeMu        sync.Mutex
	plainSegment   = regexp.MustCompile(`^[a-z][a-z_\-.]{0,46}[0-9]?$`)
)

// Event is one timed phase, written as one JSON line.
type Event struct {
	Event            string   `json:"event"`
	StartUnixMs      float64  `json:"start_unix_ms"`
	EndUnixMs        float64  `json:"end_unix_ms"`
	Method           string   `json:"method,omitempty"`
	Route            string   `json:"route,omitempty"`
	Status           int      `json:"status,omitempty"`
	ResponseBytes    *int64   `json:"response_bytes,omitempty"`
	DNSMs            *float64 `json:"dns_ms,omitempty"`
	ConnectMs        *float64 `json:"connect_ms,omitempty"`
	TLSMs            *float64 `json:"tls_ms,omitempty"`
	FirstByteMs      *float64 `json:"first_byte_ms,omitempty"`
	ReusedConnection *bool    `json:"reused_connection,omitempty"`
}

func enabled() bool { return os.Getenv(pathEnv) != "" }

func unixMs(t time.Time) float64 { return float64(t.UnixMicro()) / 1000 }

func record(event Event) {
	path := os.Getenv(pathEnv)
	if path == "" {
		return
	}
	line, err := json.Marshal(event)
	if err != nil {
		return
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	// #nosec G304 -- the caller explicitly names this timing log through the environment.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	_, _ = file.Write(append(line, '\n'))
}

// RecordProcess records this process from Go runtime start until now.
func RecordProcess() {
	record(Event{Event: "process", StartUnixMs: unixMs(processStarted), EndUnixMs: unixMs(time.Now())})
}

// RecordChild records one child process that ran from started until now.
func RecordChild(started time.Time) {
	record(Event{Event: "child", StartUnixMs: unixMs(started), EndUnixMs: unixMs(time.Now())})
}

// Route reduces a request path to its fixed segments, replacing every
// identifier or value segment with {id}.
func Route(path string) string {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	for index, segment := range segments {
		if !plainSegment.MatchString(segment) {
			segments[index] = "{id}"
		}
	}
	route := "/" + strings.Join(segments, "/")
	if len(route) > 200 {
		route = route[:200]
	}
	return route
}

// Transport wraps base so every request is timed when REVYL_TIMING_PATH is
// set, and returns base unchanged otherwise. A nil base means the default.
func Transport(base http.RoundTripper) http.RoundTripper {
	if !enabled() {
		return base
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return timedTransport{base: base}
}

type timedTransport struct{ base http.RoundTripper }

func (t timedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	started := time.Now()
	event := Event{Event: "request", StartUnixMs: unixMs(started), Method: request.Method, Route: Route(request.URL.Path)}
	var dnsStart, connectStart, tlsStart time.Time
	since := func(from time.Time) *float64 {
		value := float64(time.Since(from).Microseconds()) / 1000
		return &value
	}
	trace := &httptrace.ClientTrace{
		DNSStart:          func(httptrace.DNSStartInfo) { dnsStart = time.Now() },
		DNSDone:           func(httptrace.DNSDoneInfo) { event.DNSMs = since(dnsStart) },
		ConnectStart:      func(string, string) { connectStart = time.Now() },
		ConnectDone:       func(string, string, error) { event.ConnectMs = since(connectStart) },
		TLSHandshakeStart: func() { tlsStart = time.Now() },
		TLSHandshakeDone:  func(tls.ConnectionState, error) { event.TLSMs = since(tlsStart) },
		GotConn: func(info httptrace.GotConnInfo) {
			reused := info.Reused
			event.ReusedConnection = &reused
		},
		GotFirstResponseByte: func() { event.FirstByteMs = since(started) },
	}
	response, err := t.base.RoundTrip(request.WithContext(httptrace.WithClientTrace(request.Context(), trace)))
	if err != nil {
		event.EndUnixMs = unixMs(time.Now())
		record(event)
		return nil, err
	}
	event.Status = response.StatusCode
	response.Body = &timedBody{ReadCloser: response.Body, event: event}
	return response, nil
}

type timedBody struct {
	io.ReadCloser
	event Event
	bytes int64
	once  sync.Once
}

func (b *timedBody) Read(buffer []byte) (int, error) {
	count, err := b.ReadCloser.Read(buffer)
	b.bytes += int64(count)
	if err == io.EOF {
		b.finish()
	}
	return count, err
}

func (b *timedBody) Close() error {
	b.finish()
	return b.ReadCloser.Close()
}

func (b *timedBody) finish() {
	b.once.Do(func() {
		b.event.EndUnixMs = unixMs(time.Now())
		size := b.bytes
		b.event.ResponseBytes = &size
		record(b.event)
	})
}
