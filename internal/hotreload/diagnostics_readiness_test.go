package hotreload

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitForExpoMetroTransport_CancelsWhileLocalMetroIsWarming(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	localMetro := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer localMetro.Close()

	var relayRequests atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relayRequests.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer relay.Close()

	result, err := WaitForExpoMetroTransport(ctx, serverPort(t, localMetro), relay.URL, time.Second, time.Second)
	if !errors.Is(err, context.Canceled) || result == nil || result.AllPassed {
		t.Fatalf("expected cancellation with failed local readiness, got result=%+v error=%v", result, err)
	}
	if got := relayRequests.Load(); got != 0 {
		t.Fatalf("relay received %d requests during canceled local warm-up", got)
	}
}
