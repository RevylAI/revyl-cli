package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
)

const ComputerMaxStreamStdinBytes = 1_048_576

const (
	computerExecStreamIdleTimeout = 60 * time.Second
	computerExecStreamMaxLine     = 1 << 20
	computerExecStreamMaxChunk    = 65_536
)

// ErrComputerExecStreamUnsupported means the backend or the computer's host
// cannot stream exec output, and nothing ran.
var ErrComputerExecStreamUnsupported = errors.New("this Revyl backend or computer can't stream exec output yet")

var errComputerExecStreamIdle = errors.New("computer exec stream went quiet")

// ComputerExecStreamEvent is one event line of an exec stream. Line holds the
// JSON exactly as the backend sent it; Stream and Data are set for output.
type ComputerExecStreamEvent struct {
	Line   []byte
	Stream string
	Data   []byte
}

type ComputerExecStreamResult struct {
	Response        ComputerCommandResponse
	OutputTruncated bool
}

// StreamComputerExec runs one exec whose output streams back while it runs,
// passing every event to onEvent as it arrives, and returns its result.
func (c *Client) StreamComputerExec(ctx context.Context, request ComputerCommandRequest, stdin []byte, onEvent func(ComputerExecStreamEvent) error) (*ComputerExecStreamResult, error) {
	if err := ValidateComputerCommand(request); err != nil {
		return nil, err
	}
	if len(stdin) > ComputerMaxStreamStdinBytes {
		return nil, fmt.Errorf("computer exec stdin exceeds %d bytes", ComputerMaxStreamStdinBytes)
	}
	wire, err := encodeComputerOperationRequest(request)
	if err != nil {
		return nil, err
	}
	exec, err := wire.Command.AsComputerExecRequest()
	if kind, _ := request.Command.Discriminator(); err != nil || kind != "exec" || exec.Stdin != nil && *exec.Stdin != "" {
		return nil, errors.New("computer exec stream takes an exec whose stdin is passed separately")
	}
	body := ComputerExecStreamRequest{ComputerSessionId: request.ComputerSessionId, RequestId: request.RequestId, Command: exec}
	if len(stdin) > 0 {
		encoded := EncodeComputerBytes(stdin)
		body.Stdin = &encoded
	}
	wait := computerOperationWaitFor(request)
	ctx, cancelTimeout := context.WithTimeout(ctx, wait)
	defer cancelTimeout()
	streamCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	response, err := c.doComputerMutationOnce(streamCtx, fmt.Sprintf("/api/v1/computer-runs/%s/operations/stream", request.ComputerSessionId), body, request.RequestId.String(), wait)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		_, err := readComputerBody(response, nil)
		var refusal *APIError
		if errors.As(err, &refusal) && (refusal.Code == "exec_stream_unsupported" || refusal.Code == "" && (refusal.StatusCode == http.StatusNotFound || refusal.StatusCode == http.StatusMethodNotAllowed)) {
			return nil, fmt.Errorf("%w: %w", ErrComputerExecStreamUnsupported, err)
		}
		if refusal != nil && refusal.Code == "" && refusal.StatusCode >= http.StatusInternalServerError {
			refusal.Hint = fmt.Sprintf("The command may have started; read its outcome with revyl computer operation get %s %s before you retry.", request.ComputerSessionId, ComputerOperationID(request.ComputerSessionId, request.RequestId))
		}
		if err == nil {
			err = errComputerResponse
		}
		return nil, err
	}
	defer response.Body.Close()
	idle := time.AfterFunc(computerExecStreamIdleTimeout, func() { cancel(errComputerExecStreamIdle) })
	defer idle.Stop()
	operationID := ComputerOperationID(request.ComputerSessionId, request.RequestId)
	ended := &APIError{
		Code:    "owner_unavailable",
		Message: "computer exec stream ended before its result",
		Hint:    fmt.Sprintf("The command may have run or still be running; read its outcome with revyl computer operation get %s %s", request.ComputerSessionId, operationID),
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), computerExecStreamMaxLine)
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if atEOF && bytes.IndexByte(data, '\n') < 0 {
			return 0, nil, nil
		}
		return bufio.ScanLines(data, atEOF)
	})
	for scanner.Scan() {
		idle.Reset(computerExecStreamIdleTimeout)
		event := ComputerExecStreamEvent{Line: scanner.Bytes()}
		var envelope struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(event.Line, &envelope) != nil {
			return nil, errComputerResponse
		}
		switch envelope.Type {
		case "output":
			var output ComputerExecOutputEvent
			if decodeComputerJSON(event.Line, &output, "stream", "data") != nil || output.Stream != "stdout" && output.Stream != "stderr" {
				return nil, errComputerResponse
			}
			event.Stream = string(output.Stream)
			if event.Data, err = DecodeComputerBytes(output.Data, computerExecStreamMaxChunk); err != nil || len(event.Data) == 0 {
				return nil, errComputerResponse
			}
		case "result":
			var final struct {
				Response        json.RawMessage `json:"response"`
				OutputTruncated bool            `json:"output_truncated"`
			}
			if validateComputerResponseSchema(event.Line, "ComputerExecStreamEventLine") != nil || json.Unmarshal(event.Line, &final) != nil {
				return nil, errComputerResponse
			}
			result, err := decodeComputerOperation(final.Response, request.ComputerSessionId, operationID)
			if err != nil {
				return nil, err
			}
			if info, _ := InspectComputerExecution(*result); info.Kind != "" && info.Kind != "exec" {
				return nil, errComputerResponse
			}
			if err := onEvent(event); err != nil {
				return nil, err
			}
			return &ComputerExecStreamResult{Response: *result, OutputTruncated: final.OutputTruncated}, nil
		case "error":
			var failure ComputerExecErrorEvent
			if validateComputerResponseSchema(event.Line, "ComputerExecStreamEventLine") != nil || decodeComputerJSON(event.Line, &failure, "detail") != nil {
				return nil, errComputerResponse
			}
			if err := onEvent(event); err != nil {
				return nil, err
			}
			ended.Code, ended.Message = string(failure.Detail), "computer exec stream ended: "+string(failure.Detail)
			return nil, ended
		}
		if err := onEvent(event); err != nil {
			return nil, err
		}
	}
	if ctx.Err() != nil {
		return nil, safeComputerTransportError(ctx.Err())
	}
	if errors.Is(scanner.Err(), bufio.ErrTooLong) {
		return nil, errComputerResponse
	}
	return c.awaitInterruptedComputerExec(ctx, request, operationID, ended, onEvent)
}

// awaitInterruptedComputerExec reads the result of an exec whose stream broke
// before its result, as when a backend restarts. The exec runs on, so its
// result arrives by operation ID; output after the break is not delivered.
func (c *Client) awaitInterruptedComputerExec(ctx context.Context, request ComputerCommandRequest, operationID uuid.UUID, ended *APIError, onEvent func(ComputerExecStreamEvent) error) (*ComputerExecStreamResult, error) {
	result, err := c.awaitComputerOperation(ctx, request, operationID, nil, nil)
	if err != nil {
		if ctx.Err() != nil {
			return nil, computerOutcomeUnknown(request, operationID, ended, err)
		}
		return nil, err
	}
	if info, _ := InspectComputerExecution(*result); info.Kind != "" && info.Kind != "exec" {
		return nil, errComputerResponse
	}
	line, err := json.Marshal(struct {
		Type            string                  `json:"type"`
		Response        ComputerCommandResponse `json:"response"`
		OutputTruncated bool                    `json:"output_truncated"`
	}{"result", *result, true})
	if err != nil {
		return nil, errComputerResponse
	}
	if err := onEvent(ComputerExecStreamEvent{Line: line}); err != nil {
		return nil, err
	}
	return &ComputerExecStreamResult{Response: *result, OutputTruncated: true}, nil
}
