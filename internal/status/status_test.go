// Package status provides shared status constants and helpers for test/workflow execution.
package status

import (
	"testing"
)

func TestIsTerminal(t *testing.T) {
	tests := []struct {
		status   string
		expected bool
	}{
		{"completed", true},
		{"failed", true},
		{"cancelled", true},
		{"timeout", true},
		{"success", true},
		{"failure", true},
		{"COMPLETED", true}, // Case insensitive
		{"Failed", true},
		{"queued", false},
		{"running", false},
		{"starting", false},
		{"verifying", false},
		{"stopping", false},
		{"unknown", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.status, func(t *testing.T) {
			result := IsTerminal(tt.status)
			if result != tt.expected {
				t.Errorf("IsTerminal(%q) = %v, want %v", tt.status, result, tt.expected)
			}
		})
	}
}

func TestIsActive(t *testing.T) {
	tests := []struct {
		status   string
		expected bool
	}{
		{"queued", true},
		{"starting", true},
		{"running", true},
		{"verifying", true},
		{"stopping", true},
		{"setup", true},
		{"RUNNING", true}, // Case insensitive
		{"completed", false},
		{"failed", false},
		{"cancelled", false},
		{"timeout", false},
		{"unknown", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.status, func(t *testing.T) {
			result := IsActive(tt.status)
			if result != tt.expected {
				t.Errorf("IsActive(%q) = %v, want %v", tt.status, result, tt.expected)
			}
		})
	}
}

func TestIsSuccess(t *testing.T) {
	trueVal := true
	falseVal := false

	tests := []struct {
		name         string
		status       string
		success      *bool
		errorMessage string
		expected     bool
	}{
		{"success field true", "completed", &trueVal, "", true},
		{"success field false", "completed", &falseVal, "", false},
		{"completed no error", "completed", nil, "", true},
		{"completed with error", "completed", nil, "some error", false},
		{"success status", "success", nil, "", true},
		{"failed status", "failed", nil, "", false},
		{"timeout status", "timeout", nil, "", false},
		{"cancelled status", "cancelled", nil, "", false},
		{"failure status", "failure", nil, "", false},
		{"unknown status", "unknown", nil, "", false},
		{"empty status", "", nil, "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsSuccess(tt.status, tt.success, tt.errorMessage)
			if result != tt.expected {
				t.Errorf("IsSuccess(%q, %v, %q) = %v, want %v", tt.status, tt.success, tt.errorMessage, result, tt.expected)
			}
		})
	}
}

func TestIsWorkflowSuccess(t *testing.T) {
	tests := []struct {
		name        string
		status      string
		failedTests int
		expected    bool
	}{
		{"completed no failures", "completed", 0, true},
		{"completed with failures", "completed", 1, false},
		{"success no failures", "success", 0, true},
		{"success with failures", "success", 2, false},
		{"failed status", "failed", 0, false},
		{"running status", "running", 0, false},
		{"cancelled status", "cancelled", 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsWorkflowSuccess(tt.status, tt.failedTests)
			if result != tt.expected {
				t.Errorf("IsWorkflowSuccess(%q, %d) = %v, want %v", tt.status, tt.failedTests, result, tt.expected)
			}
		})
	}
}

func TestRunResultReportsInProgressRunsAsTheirStateNeverPassed(t *testing.T) {
	passed, failed := true, false
	tests := []struct {
		name          string
		success       *bool
		sessionStatus string
		errorMessage  string
		failedSteps   int
		want          string
	}{
		{"queued with no steps", nil, "queued", "", 0, "queued"},
		{"starting with no steps", nil, "starting", "", 0, "starting"},
		{"running with no steps", nil, "running", "", 0, "running"},
		{"running after a failed step", nil, "running", "", 1, "running"},
		{"no session status yet", nil, "", "", 0, "pending"},
		{"finished with zero steps", &passed, "completed", "", 0, "passed"},
		{"completed without a recorded verdict", nil, "completed", "", 0, "unknown"},
		{"completed with an error", nil, "completed", "boom", 0, "failed"},
		{"verdict passed with a failed step", &passed, "completed", "", 1, "failed"},
		{"verdict failed", &failed, "failed", "", 0, "failed"},
		{"cancelled", &failed, "cancelled", "", 0, "cancelled"},
		{"timed out", nil, "timeout", "", 0, "timeout"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RunResult(tt.success, tt.sessionStatus, tt.errorMessage, tt.failedSteps); got != tt.want {
				t.Errorf("RunResult() = %q, want %q", got, tt.want)
			}
		})
	}
}
