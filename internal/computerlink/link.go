// Package computerlink carries one connection to a running computer. This
// machine waits at a private relay lease and the computer dials out to it, so
// neither side opens a port to the internet.
package computerlink

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	streamPath        = "/_revyl/connection/v1"
	streamSubprotocol = "revyl-connection.v1"
	// endOfStream is the text message the computer sends once its side has
	// finished, which tells a finished connection from a dropped one.
	endOfStream      = "end"
	handshakeTimeout = 30 * time.Second
	writeTimeout     = 30 * time.Second
	maxChunkBytes    = 32 * 1024
	maxMessageBytes  = 16 * 1024 * 1024
)

// ErrDropped ends a connection the computer did not finish itself.
var ErrDropped = errors.New("the connection to the computer dropped")

type envelope struct {
	Kind         string   `json:"kind"`
	StreamID     string   `json:"stream_id,omitempty"`
	Path         string   `json:"path,omitempty"`
	Message      string   `json:"message,omitempty"`
	BodyChunkB64 string   `json:"body_chunk_b64,omitempty"`
	Text         string   `json:"text,omitempty"`
	Binary       bool     `json:"binary,omitempty"`
	CloseCode    int      `json:"close_code,omitempty"`
	Subprotocols []string `json:"subprotocols,omitempty"`
	Subprotocol  string   `json:"subprotocol,omitempty"`
}

// Link is the byte stream between this machine and the computer. Read returns
// io.EOF once the computer finishes it and ErrDropped when it is lost.
type Link struct {
	conn     *websocket.Conn
	streamID string
	unread   []byte
	writeMu  sync.Mutex
}

// Accept attaches to a connection's relay lease and waits for the computer to
// open its stream.
func Accept(ctx context.Context, connectURL, connectToken string) (*Link, error) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	dialer := websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: handshakeTimeout}
	instance := uuid.New()
	conn, response, err := dialer.DialContext(ctx, connectURL, http.Header{
		"Authorization":          {"Bearer " + connectToken},
		"User-Agent":             {"revyl-cli-computer"},
		"X-Relay-Agent-Instance": {hex.EncodeToString(instance[:])},
	})
	if err != nil {
		if response != nil {
			return nil, fmt.Errorf("couldn't reach Revyl's relay (HTTP %d)", response.StatusCode)
		}
		return nil, fmt.Errorf("couldn't reach Revyl's relay; check this network's proxy and firewall: %w", err)
	}
	conn.SetReadLimit(maxMessageBytes)
	link := &Link{conn: conn}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	for {
		message, err := link.receive()
		if err != nil {
			_ = conn.Close()
			if ctx.Err() != nil {
				return nil, errors.New("the computer didn't answer in time")
			}
			return nil, ErrDropped
		}
		if message.Kind != "ws.start" {
			continue
		}
		if message.Path != streamPath || !slices.Contains(message.Subprotocols, streamSubprotocol) {
			if err := link.refuse(message.StreamID); err != nil {
				_ = conn.Close()
				return nil, ErrDropped
			}
			continue
		}
		link.streamID = message.StreamID
		if !stop() || link.send(envelope{Kind: "ws.opened", StreamID: link.streamID, Subprotocol: streamSubprotocol}) != nil {
			_ = conn.Close()
			return nil, ErrDropped
		}
		return link, nil
	}
}

func (l *Link) receive() (envelope, error) {
	for {
		var message envelope
		if err := l.conn.ReadJSON(&message); err != nil {
			return envelope{}, err
		}
		if message.Kind != "ping" {
			return message, nil
		}
		if err := l.send(envelope{Kind: "pong"}); err != nil {
			return envelope{}, err
		}
	}
}

func (l *Link) refuse(streamID string) error {
	return l.send(envelope{Kind: "stream.error", StreamID: streamID, Message: "this relay carries one computer connection"})
}

func (l *Link) send(message envelope) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	if err := l.conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return err
	}
	return l.conn.WriteJSON(message)
}

func (l *Link) Read(buffer []byte) (int, error) {
	for len(l.unread) == 0 {
		message, err := l.receive()
		if err != nil {
			return 0, ErrDropped
		}
		if message.StreamID != l.streamID {
			if message.Kind == "ws.start" || message.Kind == "http.request.start" {
				if err := l.refuse(message.StreamID); err != nil {
					return 0, ErrDropped
				}
			}
			continue
		}
		switch {
		case message.Kind == "ws.message" && message.Binary:
			if l.unread, err = base64.StdEncoding.DecodeString(message.BodyChunkB64); err != nil {
				return 0, ErrDropped
			}
		case message.Kind == "ws.message" && message.Text == endOfStream:
			return 0, io.EOF
		case message.Kind == "ws.close", message.Kind == "stream.error":
			return 0, ErrDropped
		}
	}
	n := copy(buffer, l.unread)
	l.unread = l.unread[n:]
	return n, nil
}

func (l *Link) Write(data []byte) (int, error) {
	for chunk := range slices.Chunk(data, maxChunkBytes) {
		message := envelope{Kind: "ws.message", StreamID: l.streamID, Binary: true, BodyChunkB64: base64.StdEncoding.EncodeToString(chunk)}
		if err := l.send(message); err != nil {
			return 0, ErrDropped
		}
	}
	return len(data), nil
}

// Close ends the connection; the computer closes its side when it sees it.
func (l *Link) Close() error {
	_ = l.send(envelope{Kind: "ws.close", StreamID: l.streamID, CloseCode: websocket.CloseNormalClosure})
	_ = l.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	return l.conn.Close()
}
