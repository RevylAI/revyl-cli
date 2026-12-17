package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/revyl/cli/internal/devicesession"
	"github.com/spf13/cobra"
)

func TestNavigateDevicePreservesURLAndSurfacesWorkerFailure(t *testing.T) {
	const deepLink = "bug-bazaar://auth?token=long-value&user_id=123"
	requester := &fakeWorkerSessionRequester{
		resp: []byte(`{"success":false,"action":"open_url","error":"device rejected deep link"}`),
	}

	err := navigateDevice(context.Background(), requester, testSession(2), deepLink)
	if err == nil || err.Error() != "device rejected deep link" {
		t.Fatalf("navigateDevice() error = %v, want worker failure", err)
	}
	if requester.sessionIndex != 2 || requester.path != "/open_url" {
		t.Fatalf("request target = session %d path %s, want session 2 /open_url", requester.sessionIndex, requester.path)
	}
	if requester.body["url"] != deepLink {
		t.Fatalf("navigate URL = %q, want %q", requester.body["url"], deepLink)
	}
}

func newDeviceTestCommand(t *testing.T, devMode bool) *cobra.Command {
	t.Helper()

	cmd := &cobra.Command{Use: "device"}
	cmd.Flags().Bool("dev", false, "")
	if devMode {
		if err := cmd.Flags().Set("dev", "true"); err != nil {
			t.Fatalf("set --dev flag: %v", err)
		}
	}
	return cmd
}

func TestDeviceCommandPrefix(t *testing.T) {
	t.Parallel()

	cmd := newDeviceTestCommand(t, false)
	if got := deviceCommandPrefix(cmd); got != "revyl" {
		t.Fatalf("deviceCommandPrefix() = %q, want %q", got, "revyl")
	}

	devCmd := newDeviceTestCommand(t, true)
	if got := deviceCommandPrefix(devCmd); got != "revyl" {
		t.Fatalf("deviceCommandPrefix() with --dev = %q, want %q", got, "revyl")
	}
}

// cliSurfaceLookupError returns the ResolveSession failure a CLI command sees
// for the given index against a local cache holding sessionCount sessions and
// no active session.
func cliSurfaceLookupError(t *testing.T, sessionCount, index int) error {
	t.Helper()

	dir := t.TempDir()
	sessions := make([]map[string]interface{}, 0, sessionCount)
	for i := 0; i < sessionCount; i++ {
		sessions = append(sessions, map[string]interface{}{
			"index":           i + 5,
			"session_id":      fmt.Sprintf("session-%d", i),
			"workflow_run_id": fmt.Sprintf("run-%d", i),
			"platform":        "ios",
		})
	}
	state, err := json.Marshal(map[string]interface{}{"active": -1, "next_index": 5 + sessionCount, "sessions": sessions})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".revyl"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".revyl", "device-sessions.json"), state, 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := devicesession.NewDeviceSessionManager(nil, dir)
	mgr.SetErrorSurface(devicesession.ErrorSurfaceCLI)
	mgr.LoadPersistedSession()
	_, lookupErr := mgr.ResolveSession(index)
	if lookupErr == nil {
		t.Fatalf("ResolveSession(%d) with %d sessions succeeded, want a lookup error", index, sessionCount)
	}
	return lookupErr
}

func TestHumanizeDeviceSessionResolveError_NoSessionAtIndex(t *testing.T) {
	t.Parallel()

	cmd := newDeviceTestCommand(t, false)
	inputErr := cliSurfaceLookupError(t, 1, 0)

	err := humanizeDeviceSessionResolveError(cmd, inputErr)
	if err == nil {
		t.Fatal("humanizeDeviceSessionResolveError() error = nil, want non-nil")
	}
	got := err.Error()
	if !strings.Contains(got, "no session at index 0") || !strings.Contains(got, "Run 'revyl device list' to see active sessions") {
		t.Fatalf("error = %q, want CLI list guidance", got)
	}
	if strings.Contains(got, "list_device_sessions()") {
		t.Fatalf("error = %q, should not contain MCP function names", got)
	}
}

func TestIsNoActiveDeviceSessionError(t *testing.T) {
	t.Parallel()

	if isNoActiveDeviceSessionError(nil) {
		t.Fatal("isNoActiveDeviceSessionError(nil) = true, want false")
	}
	if !isNoActiveDeviceSessionError(fmt.Errorf("no active device sessions. Start one with 'revyl device start'")) {
		t.Fatal("empty-session error was not recognized")
	}
	if isNoActiveDeviceSessionError(fmt.Errorf("session %s is in terminal state: completed", flowSessionID)) {
		t.Fatal("terminal-state error was treated as an empty session")
	}
}

func TestHumanizeDeviceSessionResolveError_NoActiveSessions(t *testing.T) {
	t.Parallel()

	cmd := newDeviceTestCommand(t, false)
	inputErr := cliSurfaceLookupError(t, 0, -1)

	err := humanizeDeviceSessionResolveError(cmd, inputErr)
	if err == nil {
		t.Fatal("humanizeDeviceSessionResolveError() error = nil, want non-nil")
	}
	got := err.Error()
	if !strings.Contains(got, "Start one with 'revyl device start'") {
		t.Fatalf("error = %q, want CLI start guidance", got)
	}
	if strings.Contains(got, "start_device_session(") {
		t.Fatalf("error = %q, should not contain MCP function names", got)
	}
	if !isNoActiveDeviceSessionError(err) {
		t.Fatalf("error = %q, want the empty-session diagnostic preserved", got)
	}
}

func TestHumanizeDeviceSessionResolveError_MultipleSessions(t *testing.T) {
	t.Parallel()

	cmd := newDeviceTestCommand(t, false)
	inputErr := cliSurfaceLookupError(t, 2, -1)

	err := humanizeDeviceSessionResolveError(cmd, inputErr)
	if err == nil {
		t.Fatal("humanizeDeviceSessionResolveError() error = nil, want non-nil")
	}
	got := err.Error()
	if !strings.Contains(got, "Pass -s <session ID> for a session you started, adopt one here with 'revyl device attach <session ID>'") {
		t.Fatalf("error = %q, want CLI multi-session guidance", got)
	}
	if strings.Contains(got, "session_index") || strings.Contains(got, "list_device_sessions()") {
		t.Fatalf("error = %q, should not contain MCP wording", got)
	}
}

func TestHumanizeDeviceSessionResolveError_DevModeCommandPrefix(t *testing.T) {
	t.Parallel()

	cmd := newDeviceTestCommand(t, true)
	inputErr := cliSurfaceLookupError(t, 1, 2)

	err := humanizeDeviceSessionResolveError(cmd, inputErr)
	if err == nil {
		t.Fatal("humanizeDeviceSessionResolveError() error = nil, want non-nil")
	}
	got := err.Error()
	if !strings.Contains(got, "Run 'revyl device list' to see active sessions") {
		t.Fatalf("error = %q, want public CLI guidance", got)
	}
}

func TestBuildActionResult_UsesTapTargetCoordinates(t *testing.T) {
	t.Parallel()

	result := buildActionResult(
		"tap",
		0,
		0,
		"Continue button",
		[]byte(`{"success":true,"found":true,"x":120,"y":240,"target":"Continue button","latency_ms":52.5}`),
	)

	if !result.Success {
		t.Fatal("success = false, want true")
	}
	if result.X != 120 || result.Y != 240 {
		t.Fatalf("coords = (%d, %d), want (120, 240)", result.X, result.Y)
	}
	if result.Target != "Continue button" {
		t.Fatalf("target = %q, want Continue button", result.Target)
	}
	if result.LatencyMs.String() != "52.5" {
		t.Fatalf("latency = %q, want 52.5", result.LatencyMs.String())
	}
}

func TestRequireActionSuccess_RejectsWorkerFailure(t *testing.T) {
	t.Parallel()

	for _, action := range []string{"type", "clear_text"} {
		result := buildActionResult(
			action,
			10,
			20,
			"",
			[]byte(`{"success":false,"error":"clear remained populated"}`),
		)

		err := requireActionSuccess(result)
		if err == nil {
			t.Fatalf("requireActionSuccess(%s) error = nil, want non-nil", action)
		}
		want := "device " + strings.ReplaceAll(action, "_", "-") + " failed: clear remained populated"
		if got := err.Error(); got != want {
			t.Fatalf("requireActionSuccess(%s) = %q, want %q", action, got, want)
		}
	}
}

func TestGroundedTapActionSuccessPreservesResolvedCoordinates(t *testing.T) {
	t.Parallel()

	result, err := buildGroundedTapActionResult(
		120,
		240,
		"Continue button",
		[]byte(`{"success":true,"action":"tap","x":3,"y":4,"latency_ms":12.5}`),
	)

	if err != nil {
		t.Fatalf("buildGroundedTapActionResult() error = %v", err)
	}
	if !result.Success {
		t.Fatal("success = false, want true")
	}
	if result.X != 120 || result.Y != 240 {
		t.Fatalf("coords = (%d, %d), want (120, 240)", result.X, result.Y)
	}
	if result.Target != "Continue button" {
		t.Fatalf("target = %q, want Continue button", result.Target)
	}
}

func TestGroundedTapActionFailureReturnsCommandError(t *testing.T) {
	t.Parallel()

	result, err := buildGroundedTapActionResult(
		120,
		240,
		"Continue button",
		[]byte(`{"success":false,"error":"device tap failed"}`),
	)

	if result.Success {
		t.Fatal("success = true, want false when worker reports tap failure")
	}
	if err == nil {
		t.Fatal("buildGroundedTapActionResult() error = nil, want command error")
	}
	if !strings.Contains(err.Error(), "device tap failed") {
		t.Fatalf("error = %q, want worker tap failure", err)
	}
}

func TestGroundedTapActionRequiresExplicitSuccess(t *testing.T) {
	t.Parallel()

	result, err := buildGroundedTapActionResult(
		120,
		240,
		"Remember Me switch",
		[]byte(`{"action":"tap"}`),
	)

	if result.Success {
		t.Fatal("success = true, want false without explicit worker success")
	}
	if err == nil || !strings.Contains(err.Error(), "did not confirm success") {
		t.Fatalf("error = %v, want missing-success error", err)
	}
}

func TestGroundedTapActionMalformedWorkerResponseReturnsCommandError(t *testing.T) {
	t.Parallel()

	result, err := buildGroundedTapActionResult(
		120,
		240,
		"Remember Me switch",
		[]byte(`not-json`),
	)

	if result.Success {
		t.Fatal("success = true, want false for malformed worker response")
	}
	if err == nil || !strings.Contains(err.Error(), "invalid worker response") {
		t.Fatalf("error = %v, want invalid-response error", err)
	}
}

func TestCoordinateTapResponseFallbackIsUnchanged(t *testing.T) {
	t.Parallel()

	result := buildActionResult("tap", 12, 34, "", []byte(`not-json`))

	if !result.Success {
		t.Fatal("success = false, want coordinate tap request-success fallback")
	}
	if result.X != 12 || result.Y != 34 {
		t.Fatalf("coords = (%d, %d), want (12, 34)", result.X, result.Y)
	}
}

func TestBuildCodeExecutionLiveStepRequest(t *testing.T) {
	t.Parallel()

	got := buildCodeExecutionLiveStepRequest("  script-123  ", "")
	want := devicesession.LiveStepRequest{
		StepType:        "code_execution",
		StepDescription: "script-123",
	}

	if got.StepType != want.StepType {
		t.Fatalf("step type = %q, want %q", got.StepType, want.StepType)
	}
	if got.StepDescription != want.StepDescription {
		t.Fatalf("step description = %q, want %q", got.StepDescription, want.StepDescription)
	}
	if got.Metadata != nil {
		t.Fatalf("metadata = %#v, want nil", got.Metadata)
	}
}

func TestBuildCodeExecutionLiveStepRequest_WithVariableName(t *testing.T) {
	t.Parallel()

	got := buildCodeExecutionLiveStepRequest("  script-123  ", "  capture  ")
	if got.StepType != "code_execution" {
		t.Fatalf("step type = %q, want %q", got.StepType, "code_execution")
	}
	if got.StepDescription != "script-123" {
		t.Fatalf("step description = %q, want %q", got.StepDescription, "script-123")
	}
	if got.Metadata["variable_name"] != "capture" {
		t.Fatalf("variable_name = %#v, want %q", got.Metadata["variable_name"], "capture")
	}
}

func TestBuildLocalVarLiveStepRequest_Set(t *testing.T) {
	t.Parallel()

	got := buildLocalVarLiveStepRequest("set", "  capture  ", "  42  ")
	if got.StepType != "local_var" {
		t.Fatalf("step type = %q, want %q", got.StepType, "local_var")
	}
	if got.StepDescription != "local-var set" {
		t.Fatalf("step description = %q, want %q", got.StepDescription, "local-var set")
	}
	if got.Metadata["variable_name"] != "capture" {
		t.Fatalf("variable_name = %#v, want %q", got.Metadata["variable_name"], "capture")
	}
	if got.Metadata["variable_value"] != "  42  " {
		t.Fatalf("variable_value = %#v, want %q", got.Metadata["variable_value"], "  42  ")
	}
	if got.Metadata["operation"] != "set" {
		t.Fatalf("operation = %#v, want %q", got.Metadata["operation"], "set")
	}
}

func TestBuildLocalVarLiveStepRequest_List(t *testing.T) {
	t.Parallel()

	got := buildLocalVarLiveStepRequest("list", "", "")
	if got.StepType != "local_var" {
		t.Fatalf("step type = %q, want %q", got.StepType, "local_var")
	}
	if got.Metadata["operation"] != "list" {
		t.Fatalf("operation = %#v, want %q", got.Metadata["operation"], "list")
	}
	if _, ok := got.Metadata["variable_name"]; ok {
		t.Fatalf("variable_name present for list request: %#v", got.Metadata)
	}
	if _, ok := got.Metadata["variable_value"]; ok {
		t.Fatalf("variable_value present for list request: %#v", got.Metadata)
	}
}

func TestDeviceLocalVarFlagsRegistered(t *testing.T) {
	t.Parallel()

	if flag := deviceCodeExecutionCmd.Flags().Lookup("variable-name"); flag == nil {
		t.Fatal("expected --variable-name flag on device code-execution command")
	}
	if flag := deviceLocalVarSetCmd.Flags().Lookup("variable-name"); flag == nil {
		t.Fatal("expected --variable-name flag on device local-var set command")
	}
	if flag := deviceLocalVarSetCmd.Flags().Lookup("value"); flag == nil {
		t.Fatal("expected --value flag on device local-var set command")
	}
	if flag := deviceLocalVarGetCmd.Flags().Lookup("variable-name"); flag == nil {
		t.Fatal("expected --variable-name flag on device local-var get command")
	}
	if flag := deviceLocalVarDeleteCmd.Flags().Lookup("variable-name"); flag == nil {
		t.Fatal("expected --variable-name flag on device local-var delete command")
	}
}

func TestFormatLiveStepFallback_ValidationFalseIsFailure(t *testing.T) {
	t.Parallel()

	response := &devicesession.LiveStepResponse{
		Success:    true,
		StepType:   "validation",
		StepOutput: json.RawMessage(`{"status":"success","validation_result":false}`),
	}

	got := formatLiveStepFallback(
		"Validation",
		devicesession.LiveStepRequest{StepType: "validation"},
		response,
	)

	if got != "Validation step failed (validation=false)" {
		t.Fatalf("formatLiveStepFallback() = %q", got)
	}
}

func TestCompactLiveStepResponseForOutputRemovesNestedImages(t *testing.T) {
	t.Parallel()

	response := &devicesession.LiveStepResponse{
		Success:  true,
		StepType: "instruction",
		StepOutput: json.RawMessage(
			`{"status":"success","image":"top-level","action_history":[{"action_output":{"image":"nested","label":"kept"}}]}`,
		),
	}

	compacted := compactLiveStepResponseForOutput(response)
	if strings.Contains(string(compacted.StepOutput), "top-level") || strings.Contains(string(compacted.StepOutput), "nested") {
		t.Fatalf("compacted step output still contains image payloads: %s", compacted.StepOutput)
	}
	if !strings.Contains(string(compacted.StepOutput), `"label":"kept"`) {
		t.Fatalf("compacted step output lost non-image data: %s", compacted.StepOutput)
	}
	if !strings.Contains(string(response.StepOutput), "top-level") {
		t.Fatal("compactLiveStepResponseForOutput mutated the canonical response")
	}
}

func TestFormatLiveStepFallback_LocalVarList(t *testing.T) {
	t.Parallel()

	response := &devicesession.LiveStepResponse{
		Success:  true,
		StepType: "local_var",
		StepID:   "step-1",
		StepOutput: json.RawMessage(
			`{"status":"success","variables":{"zeta":"3","account_label":"blank"}}`,
		),
	}

	got := formatLiveStepFallback(
		"Local var",
		devicesession.LiveStepRequest{
			StepType: "local_var",
			Metadata: map[string]any{"operation": "list"},
		},
		response,
	)

	want := "Local vars:\naccount_label=blank\nzeta=3"
	if got != want {
		t.Fatalf("formatLiveStepFallback() = %q, want %q", got, want)
	}
}

func TestFormatLiveStepFallback_LocalVarGet(t *testing.T) {
	t.Parallel()

	response := &devicesession.LiveStepResponse{
		Success:  true,
		StepType: "local_var",
		StepID:   "step-1",
		StepOutput: json.RawMessage(
			`{"status":"success","variable_name":"account_label","variable_value":"blank"}`,
		),
	}

	got := formatLiveStepFallback(
		"Local var",
		devicesession.LiveStepRequest{
			StepType: "local_var",
			Metadata: map[string]any{"operation": "get"},
		},
		response,
	)

	if got != "account_label=blank" {
		t.Fatalf("formatLiveStepFallback() = %q, want %q", got, "account_label=blank")
	}
}

func TestFormatLiveStepFallback_LocalVarDelete(t *testing.T) {
	t.Parallel()

	response := &devicesession.LiveStepResponse{
		Success:  true,
		StepType: "local_var",
		StepID:   "step-1",
		StepOutput: json.RawMessage(
			`{"status":"success","variable_name":"account_label","variable_value":"blank"}`,
		),
	}

	got := formatLiveStepFallback(
		"Local var",
		devicesession.LiveStepRequest{
			StepType: "local_var",
			Metadata: map[string]any{"operation": "delete"},
		},
		response,
	)

	if got != "Deleted account_label (was blank)" {
		t.Fatalf("formatLiveStepFallback() = %q, want %q", got, "Deleted account_label (was blank)")
	}
}

func TestFormatLiveStepFallback_ExtractWithoutVariableName(t *testing.T) {
	t.Parallel()

	response := &devicesession.LiveStepResponse{
		Success:  true,
		StepType: "extract",
		StepID:   "step-1",
		StepOutput: json.RawMessage(
			`{"status":"success","extracted_data":{"information":"blank"}}`,
		),
	}

	got := formatLiveStepFallback(
		"Extract",
		devicesession.LiveStepRequest{
			StepType: "extract",
		},
		response,
	)

	if got != "blank" {
		t.Fatalf("formatLiveStepFallback() = %q, want %q", got, "blank")
	}
}

func TestFormatLiveStepFallback_ExtractWithVariableName(t *testing.T) {
	t.Parallel()

	response := &devicesession.LiveStepResponse{
		Success:  true,
		StepType: "extract",
		StepID:   "step-1",
		StepOutput: json.RawMessage(
			`{"status":"success","extracted_data":{"information":"blank"}}`,
		),
	}

	got := formatLiveStepFallback(
		"Extract",
		devicesession.LiveStepRequest{
			StepType: "extract",
			Metadata: map[string]any{"variable_name": "account_label"},
		},
		response,
	)

	if got != "account_label=blank" {
		t.Fatalf("formatLiveStepFallback() = %q, want %q", got, "account_label=blank")
	}
}

func TestFormatLiveStepFallback_CodeExecutionWithoutVariableName(t *testing.T) {
	t.Parallel()

	response := &devicesession.LiveStepResponse{
		Success:  true,
		StepType: "code_execution",
		StepID:   "step-1",
		StepOutput: json.RawMessage(
			`{"status":"success","metadata":{"stdout":"blank\n"}}`,
		),
	}

	got := formatLiveStepFallback(
		"Code execution",
		devicesession.LiveStepRequest{
			StepType: "code_execution",
		},
		response,
	)

	if got != "blank\n" {
		t.Fatalf("formatLiveStepFallback() = %q, want %q", got, "blank\n")
	}
}

func TestFormatLiveStepFallback_CodeExecutionWithVariableName(t *testing.T) {
	t.Parallel()

	response := &devicesession.LiveStepResponse{
		Success:  true,
		StepType: "code_execution",
		StepID:   "step-1",
		StepOutput: json.RawMessage(
			`{"status":"success","metadata":{"stdout":"blank\n"}}`,
		),
	}

	got := formatLiveStepFallback(
		"Code execution",
		devicesession.LiveStepRequest{
			StepType: "code_execution",
			Metadata: map[string]any{"variable_name": "account_label"},
		},
		response,
	)

	if got != "account_label=blank\n" {
		t.Fatalf("formatLiveStepFallback() = %q, want %q", got, "account_label=blank\n")
	}
}
