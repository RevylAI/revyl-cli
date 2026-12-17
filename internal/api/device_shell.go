package api

import "time"

// DeviceShellMaxTimeout is the longest a device shell command may run.
const DeviceShellMaxTimeout = 120 * time.Second

// DeviceShellProxyTimeout bounds one device shell request: the longest command
// plus the round trip through the backend and the worker.
const DeviceShellProxyTimeout = DeviceShellMaxTimeout + 45*time.Second

// DeviceShellRequest is the device-proxy /device_shell body.
type DeviceShellRequest struct {
	Command        string `json:"command"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// DeviceShellResponse is one command's result. ExitCode is nil when the
// timeout stopped the command.
type DeviceShellResponse struct {
	ExitCode        *int   `json:"exit_code"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
	TimedOut        bool   `json:"timed_out"`
	DurationMs      int    `json:"duration_ms"`
}
