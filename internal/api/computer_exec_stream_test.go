package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestComputerExecStreamCutBeforeItsResultReadsTheResultByOperationID(t *testing.T) {
	for _, cut := range []struct{ name, rest string }{
		{name: "between_lines"},
		{name: "mid_line", rest: "40\r\n{\"type\":\"heart"},
	} {
		t.Run(cut.name, func(t *testing.T) { testComputerExecStreamCut(t, cut.rest) })
	}
}

func testComputerExecStreamCut(t *testing.T, rest string) {
	previous := computerOperationPollInterval
	computerOperationPollInterval = time.Millisecond
	t.Cleanup(func() { computerOperationPollInterval = previous })
	request := longExecRequest(t)
	reads := []computerOperationReply{computerStillRunning, execResult(request, "recorded")}
	var mu sync.Mutex
	streamCount, readCount := 0, 0
	server := cutExecStreamServer(t, request, rest, &mu, &streamCount, func() computerOperationReply {
		reply := computerStillRunning
		if readCount < len(reads) {
			reply = reads[readCount]
		}
		readCount++
		return reply
	})
	var lines []string

	result, err := NewClientWithBaseURL("fixture-key", server.URL).StreamComputerExec(context.Background(), request, nil, func(event ComputerExecStreamEvent) error {
		lines = append(lines, string(event.Line))
		return nil
	})

	if err != nil {
		t.Fatalf("an exec whose stream was cut must report its result, got %v", err)
	}
	info, _ := InspectComputerExecution(result.Response)
	if info.Outcome != "succeeded" || !result.OutputTruncated {
		t.Fatalf("got outcome %q truncated %v, want succeeded with output marked truncated", info.Outcome, result.OutputTruncated)
	}
	if len(lines) != 2 || !strings.Contains(lines[0], `"output"`) || !strings.HasPrefix(lines[1], `{"type":"result","response":{`) || !strings.HasSuffix(lines[1], `"output_truncated":true}`) {
		t.Fatalf("events %q, want the streamed output then a result line", lines)
	}
	mu.Lock()
	defer mu.Unlock()
	if streamCount != 1 || readCount != 2 {
		t.Fatalf("stream posted %d times and read %d times, want one post and reads until the result", streamCount, readCount)
	}
}

func TestComputerExecStreamCutThenCancelledWhileReadingItsResultStaysUnconfirmed(t *testing.T) {
	previous := computerOperationPollInterval
	computerOperationPollInterval = time.Millisecond
	t.Cleanup(func() { computerOperationPollInterval = previous })
	request := longExecRequest(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	streamCount := 0
	server := cutExecStreamServer(t, request, "", &mu, &streamCount, func() computerOperationReply {
		cancel()
		return computerStillRunning
	})

	_, err := NewClientWithBaseURL("fixture-key", server.URL).StreamComputerExec(ctx, request, nil, func(ComputerExecStreamEvent) error { return nil })

	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrComputerOutcomeUnconfirmed) {
		t.Fatalf("a cancel while reading a cut exec's result must stay a cancelled, unconfirmed outcome, got %v", err)
	}
	if !strings.Contains(err.Error(), "revyl computer operation get") {
		t.Fatalf("error %q must say how to read the operation", err)
	}
}

func cutExecStreamServer(t *testing.T, request ComputerCommandRequest, rest string, mu *sync.Mutex, streamCount *int, read func() computerOperationReply) *httptest.Server {
	t.Helper()
	operationPath := fmt.Sprintf("/api/v1/computer-runs/%s/operations", request.ComputerSessionId)
	readPath := fmt.Sprintf("%s/%s", operationPath, ComputerOperationID(request.ComputerSessionId, request.RequestId))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == operationPath+"/stream":
			*streamCount++
			conn, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			defer conn.Close()
			line := fmt.Sprintf(`{"type":"output","stream":"stdout","data":%q}`+"\n", EncodeComputerBytes([]byte("partial")))
			fmt.Fprintf(buffered, "HTTP/1.1 200 OK\r\nContent-Type: application/x-ndjson\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n%s", len(line), line, rest)
			_ = buffered.Flush()
		case r.Method == http.MethodGet && r.URL.Path == readPath:
			reply := read()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(reply.status)
			_, _ = w.Write([]byte(reply.body))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}
