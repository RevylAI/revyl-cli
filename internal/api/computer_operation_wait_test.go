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

func execResult(request ComputerCommandRequest, evidence string) computerOperationReply {
	return computerOperationReply{status: http.StatusOK, body: fmt.Sprintf(
		`{"computer_session_id":%q,"operation_id":%q,"evidence":%q,"execution":{"outcome":"succeeded","result":{"kind":"exec","exit_code":0,"stdout":"","stderr":""}}}`,
		request.ComputerSessionId, ComputerOperationID(request.ComputerSessionId, request.RequestId), evidence,
	)}
}

var computerStillRunning = computerOperationReply{status: http.StatusAccepted, body: "null"}

func TestComputerSubmitWaitsForAStillRunningOperationByReadingIt(t *testing.T) {
	request := longExecRequest(t)
	server, counts := serveComputerOperation(t, request, computerStillRunning,
		computerStillRunning,
		computerOperationReply{status: http.StatusServiceUnavailable, body: `{"detail":"evidence_unavailable"}`},
		computerOperationReply{status: http.StatusBadGateway, body: "<html>edge page</html>"},
		execResult(request, "pending"),
		execResult(request, "recorded"),
	)

	result, err := NewClientWithBaseURL("fixture-key", server.URL).SubmitComputerOperation(context.Background(), request)

	if err != nil || result == nil || result.Evidence != "recorded" {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if submits, reads := counts(); submits != 1 || reads != 5 {
		t.Fatalf("submits=%d reads=%d, want 1 submit and 5 reads", submits, reads)
	}
}

func TestComputerSubmitWaitEndsOnARefusalOfTheStartedStepWithItsOutcomeUnknown(t *testing.T) {
	for code, status := range map[string]int{"owner_unavailable": http.StatusConflict, "operation_not_found": http.StatusNotFound, "run_closed": http.StatusConflict} {
		t.Run(code, func(t *testing.T) {
			request := longExecRequest(t)
			server, counts := serveComputerOperation(t, request, computerStillRunning,
				computerOperationReply{status: status, body: fmt.Sprintf(`{"detail":%q}`, code)},
			)

			result, err := NewClientWithBaseURL("fixture-key", server.URL).SubmitComputerOperation(context.Background(), request)

			if result != nil {
				t.Fatalf("result = %+v", result)
			}
			assertComputerOutcomeUnknown(t, err, request, code)
			if submits, reads := counts(); submits != 1 || reads != 1 {
				t.Fatalf("submits=%d reads=%d, want 1 of each", submits, reads)
			}
		})
	}
}

var (
	computerRuntimeUnavailable  = computerOperationReply{status: http.StatusServiceUnavailable, body: `{"detail":"runtime_unavailable"}`}
	computerOutcomeUnknownReply = computerOperationReply{status: http.StatusServiceUnavailable, body: `{"detail":"outcome_unknown","operation_id":"00000000-0000-4000-8000-000000000000"}`}
	computerOperationNotFound   = computerOperationReply{status: http.StatusNotFound, body: `{"detail":"operation_not_found"}`}
)

func boundComputerUnreadableReads(t *testing.T, reads int) {
	t.Helper()
	previous := computerOperationUnreadableReads
	computerOperationUnreadableReads = reads
	t.Cleanup(func() { computerOperationUnreadableReads = previous })
}

func assertComputerOutcomeUnknown(t *testing.T, err error, request ComputerCommandRequest, cause string) {
	t.Helper()
	operationID := ComputerOperationID(request.ComputerSessionId, request.RequestId)
	var apiErr *APIError
	if !errors.Is(err, ErrComputerOutcomeUnconfirmed) || !errors.As(err, &apiErr) || apiErr.Code != "outcome_unknown" {
		t.Fatalf("err = %v, want an unconfirmed outcome_unknown error", err)
	}
	for _, want := range []string{
		fmt.Sprintf("the command may still be running as step %s", operationID),
		fmt.Sprintf("(%s)", cause),
		fmt.Sprintf("revyl computer operation get %s %s", request.ComputerSessionId, operationID),
		fmt.Sprintf("--request-id %s", request.RequestId),
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "refused") {
		t.Fatalf("error %q says refused about a started step", err)
	}
}

func TestComputerSubmitAnsweredOutcomeUnknownReadsTheStartedStepUntilItsResult(t *testing.T) {
	request := longExecRequest(t)
	server, counts := serveComputerOperation(t, request, computerOutcomeUnknownReply,
		computerStillRunning,
		execResult(request, "recorded"),
	)

	result, err := NewClientWithBaseURL("fixture-key", server.URL).SubmitComputerOperation(context.Background(), request)

	if err != nil || result == nil || result.Evidence != "recorded" {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if submits, reads := counts(); submits != 1 || reads != 2 {
		t.Fatalf("submits=%d reads=%d, want 1 submit and 2 reads", submits, reads)
	}
}

func TestComputerSubmitAnsweredRuntimeUnavailableConfirmsTheStepItFindsBeforeWaitingOnIt(t *testing.T) {
	request := longExecRequest(t)
	for name, test := range map[string]struct {
		resubmit computerOperationReply
		reads    []computerOperationReply
		want     int
	}{
		"still_running": {computerStillRunning, []computerOperationReply{computerStillRunning, execResult(request, "recorded")}, 2},
		"finished":      {execResult(request, "recorded"), []computerOperationReply{execResult(request, "recorded")}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			server, counts := serveComputerOperationSubmits(t, request, []computerOperationReply{computerRuntimeUnavailable, test.resubmit}, test.reads...)

			result, err := NewClientWithBaseURL("fixture-key", server.URL).SubmitComputerOperation(context.Background(), request)

			if err != nil || result == nil || result.Evidence != "recorded" {
				t.Fatalf("result = %+v, %v", result, err)
			}
			if submits, reads := counts(); submits != 2 || reads != test.want {
				t.Fatalf("submits=%d reads=%d, want 2 submits and %d reads", submits, reads, test.want)
			}
		})
	}
}

func TestComputerSubmitAnsweredRuntimeUnavailableNeverTakesAnotherInputsStepUnderItsRequestID(t *testing.T) {
	request := longExecRequest(t)
	conflict := computerOperationReply{status: http.StatusConflict, body: `{"detail":"request_conflict"}`}
	server, counts := serveComputerOperationSubmits(t, request, []computerOperationReply{computerRuntimeUnavailable, conflict}, execResult(request, "recorded"))

	result, err := NewClientWithBaseURL("fixture-key", server.URL).SubmitComputerOperation(context.Background(), request)

	var apiErr *APIError
	if result != nil || errors.Is(err, ErrComputerOutcomeUnconfirmed) || !errors.As(err, &apiErr) || apiErr.Code != "request_conflict" {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if submits, reads := counts(); submits != 2 || reads != 1 {
		t.Fatalf("submits=%d reads=%d, want 2 submits and 1 read", submits, reads)
	}
}

func TestComputerSubmitRefusedRuntimeUnavailableForAStepTheComputerNeverSawStaysARefusal(t *testing.T) {
	request := longExecRequest(t)
	server, counts := serveComputerOperation(t, request, computerRuntimeUnavailable, computerOperationNotFound)

	result, err := NewClientWithBaseURL("fixture-key", server.URL).SubmitComputerOperation(context.Background(), request)

	var apiErr *APIError
	if result != nil || errors.Is(err, ErrComputerOutcomeUnconfirmed) || !errors.As(err, &apiErr) || apiErr.Code != "runtime_unavailable" {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if want := fmt.Sprintf("Nothing ran: the computer has no step %s. Retry with --request-id %s", ComputerOperationID(request.ComputerSessionId, request.RequestId), request.RequestId); !strings.Contains(apiErr.Hint, want) {
		t.Fatalf("hint = %q, want %q", apiErr.Hint, want)
	}
	if submits, reads := counts(); submits != 1 || reads != 1 {
		t.Fatalf("submits=%d reads=%d, want 1 of each", submits, reads)
	}
}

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

func TestComputerSubmitWaitRidesOutUnreadableReadsWithinItsBound(t *testing.T) {
	boundComputerUnreadableReads(t, 3)
	request := longExecRequest(t)
	server, counts := serveComputerOperation(t, request, computerStillRunning,
		computerRuntimeUnavailable,
		computerOutcomeUnknownReply,
		computerStillRunning,
		computerRuntimeUnavailable,
		computerOutcomeUnknownReply,
		execResult(request, "recorded"),
	)

	result, err := NewClientWithBaseURL("fixture-key", server.URL).SubmitComputerOperation(context.Background(), request)

	if err != nil || result == nil || result.Evidence != "recorded" {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if submits, reads := counts(); submits != 1 || reads != 6 {
		t.Fatalf("submits=%d reads=%d, want 1 submit and 6 reads", submits, reads)
	}
}

func TestComputerSubmitWaitReportsTheStepOutcomeUnknownOnceUnreadableReadsOutlastTheBound(t *testing.T) {
	for name, submit := range map[string]computerOperationReply{
		"answered_pending":    computerStillRunning,
		"answered_unreadable": computerRuntimeUnavailable,
	} {
		t.Run(name, func(t *testing.T) {
			boundComputerUnreadableReads(t, 3)
			request := longExecRequest(t)
			server, counts := serveComputerOperation(t, request, submit,
				computerRuntimeUnavailable, computerRuntimeUnavailable, computerRuntimeUnavailable, execResult(request, "recorded"),
			)

			result, err := NewClientWithBaseURL("fixture-key", server.URL).SubmitComputerOperation(context.Background(), request)

			if result != nil {
				t.Fatalf("result = %+v", result)
			}
			assertComputerOutcomeUnknown(t, err, request, "runtime_unavailable")
			if submits, reads := counts(); submits != 1 || reads != 3 {
				t.Fatalf("submits=%d reads=%d, want 1 submit and 3 reads", submits, reads)
			}
		})
	}
}

func TestComputerSubmitWaitEndingWhileTheStepIsUnreadableLeavesItsOutcomeUnknown(t *testing.T) {
	boundComputerUnreadableReads(t, 1_000_000)
	request := longExecRequest(t)
	reads := make([]computerOperationReply, 10_000)
	for index := range reads {
		reads[index] = computerOutcomeUnknownReply
	}
	server, _ := serveComputerOperation(t, request, computerStillRunning, reads...)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	result, err := NewClientWithBaseURL("fixture-key", server.URL).SubmitComputerOperation(ctx, request)

	if result != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("result = %+v, %v", result, err)
	}
	assertComputerOutcomeUnknown(t, err, request, "outcome_unknown")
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

func TestComputerSubmitWaitIsBoundedAndLeavesTheOutcomeUnconfirmed(t *testing.T) {
	request := longExecRequest(t)
	server, counts := serveComputerOperation(t, request, computerStillRunning)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	result, err := NewClientWithBaseURL("fixture-key", server.URL).SubmitComputerOperation(ctx, request)

	if result != nil || !errors.Is(err, ErrComputerOutcomeUnconfirmed) {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if submits, reads := counts(); submits != 1 || reads == 0 {
		t.Fatalf("submits=%d reads=%d, want 1 submit and some reads", submits, reads)
	}
}

func TestComputerSubmitWaitReturnsUnrecordedEvidenceAtItsBound(t *testing.T) {
	request := longExecRequest(t)
	unrecorded := execResult(request, "pending")
	reads := make([]computerOperationReply, 10_000)
	for index := range reads {
		reads[index] = unrecorded
	}
	server, _ := serveComputerOperation(t, request, computerStillRunning, reads...)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	result, err := NewClientWithBaseURL("fixture-key", server.URL).SubmitComputerOperation(ctx, request)

	if err != nil || result == nil || result.Evidence != "pending" {
		t.Fatalf("result = %+v, %v", result, err)
	}
}

func TestComputerStartWaitRetriesATransientReadUntilTheComputerIsActive(t *testing.T) {
	previous := computerStartPollInterval
	computerStartPollInterval = time.Millisecond
	t.Cleanup(func() { computerStartPollInterval = previous })
	id := uuid.New()
	report := func(state string) string {
		started := ""
		if state == "active" {
			started = `"execution_started_at":"2026-10-10T00:00:01Z",`
		}
		return fmt.Sprintf(`{"report_id":%q,"computer_session_id":%q,"org_id":%q,"os":"macos","created_at":"2026-10-10T00:00:00Z","expires_at":"2026-10-10T02:00:00Z","as_of":"2026-10-10T00:00:04Z",%s"state":%q,"release":"pending","steps":[]}`, uuid.New(), id, uuid.New(), started, state)
	}
	replies := []computerOperationReply{
		{status: http.StatusServiceUnavailable, body: `{"detail":"evidence_unavailable"}`},
		{status: http.StatusOK, body: report("active")},
	}
	reads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := replies[min(reads, len(replies)-1)]
		reads++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		_, _ = w.Write([]byte(reply.body))
	}))
	t.Cleanup(server.Close)
	var starting ComputerReport
	if err := json.Unmarshal([]byte(report("starting")), &starting); err != nil {
		t.Fatal(err)
	}

	active, err := NewClientWithBaseURL("fixture-key", server.URL).AwaitComputerRunStarted(context.Background(), &starting)

	if err != nil || active == nil || InspectComputerReport(*active).State != "active" || reads != 2 {
		t.Fatalf("report = %+v, err = %v, reads = %d", active, err, reads)
	}
}
