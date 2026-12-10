package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type computerOperationReply struct {
	status int
	body   string
}

func serveComputerOperation(t *testing.T, request ComputerCommandRequest, submit computerOperationReply, reads ...computerOperationReply) (*httptest.Server, func() (int, int)) {
	t.Helper()
	return serveComputerOperationSubmits(t, request, []computerOperationReply{submit}, reads...)
}

// serveComputerOperationSubmits answers the nth submit with submits[n], the
// last one repeating, and the nth read with reads[n], then still running.
func serveComputerOperationSubmits(t *testing.T, request ComputerCommandRequest, submits []computerOperationReply, reads ...computerOperationReply) (*httptest.Server, func() (int, int)) {
	t.Helper()
	previous := computerOperationPollInterval
	computerOperationPollInterval = time.Millisecond
	t.Cleanup(func() { computerOperationPollInterval = previous })
	operationPath := fmt.Sprintf("/api/v1/computer-runs/%s/operations", request.ComputerSessionId)
	readPath := fmt.Sprintf("%s/%s", operationPath, ComputerOperationID(request.ComputerSessionId, request.RequestId))
	var mu sync.Mutex
	submitCount, readCount := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reply := computerOperationReply{status: http.StatusAccepted, body: "null"}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == operationPath:
			reply = submits[min(submitCount, len(submits)-1)]
			submitCount++
			if r.Header.Get("Prefer") != "respond-async" {
				t.Error("operation submit did not opt in to an async answer")
			}
		case r.Method == http.MethodGet && r.URL.Path == readPath:
			if readCount < len(reads) {
				reply = reads[readCount]
			}
			readCount++
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			reply = computerOperationReply{status: http.StatusNotFound, body: `{"detail":"operation_not_found"}`}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		_, _ = w.Write([]byte(reply.body))
	}))
	t.Cleanup(server.Close)
	return server, func() (int, int) {
		mu.Lock()
		defer mu.Unlock()
		return submitCount, readCount
	}
}

func longExecRequest(t *testing.T) ComputerCommandRequest {
	t.Helper()
	request := ComputerCommandRequest{ComputerSessionId: uuid.New(), RequestId: uuid.New()}
	if err := json.Unmarshal([]byte(`{"kind":"exec","argv":["sleep","135"],"timeout_ms":180000}`), &request.Command); err != nil {
		t.Fatal(err)
	}
	return request
}

var computerStillRunning = computerOperationReply{status: http.StatusAccepted, body: "null"}

var (
	computerOutcomeUnknownReply = computerOperationReply{status: http.StatusServiceUnavailable, body: `{"detail":"outcome_unknown","operation_id":"00000000-0000-4000-8000-000000000000"}`}
)

func TestComputerSubmitCapacityRefusalIsNotReadAsAStartedStep(t *testing.T) {
	request := longExecRequest(t)
	server, counts := serveComputerOperation(t, request, computerOperationReply{status: http.StatusServiceUnavailable, body: `{"detail":"runtime_unavailable","reason":"no_computer_host"}`})

	_, err := NewClientWithBaseURL("fixture-key", server.URL).SubmitComputerOperation(context.Background(), request)

	var apiErr *APIError
	if errors.Is(err, ErrComputerOutcomeUnconfirmed) || !errors.As(err, &apiErr) || apiErr.RefusalReason != ComputerNoHostReason {
		t.Fatalf("err = %v", err)
	}
	if _, reads := counts(); reads != 0 {
		t.Fatalf("reads = %d, want none", reads)
	}
}

func TestComputerOperationGetNamesAnUnreadableStepWithoutSayingRefused(t *testing.T) {
	request := longExecRequest(t)
	server, _ := serveComputerOperation(t, request, computerStillRunning, computerOutcomeUnknownReply)

	_, err := NewClientWithBaseURL("fixture-key", server.URL).GetComputerOperation(context.Background(), request.ComputerSessionId, ComputerOperationID(request.ComputerSessionId, request.RequestId))

	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "outcome_unknown" || strings.Contains(err.Error(), "refused") || !strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("err = %v", err)
	}
}
