package runinspect

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/revyl/cli/internal/api"
	statusutil "github.com/revyl/cli/internal/status"
)

// Report is a thin facade over the backend's context-report response —
// just the fields the run-inspector cares about. Other callers can
// continue to use the full “api.ReportContextResponse“.
type Report struct {
	TaskID             string
	ReportID           string // backend report row id; required for the dedicated device-logs endpoint
	SessionID          string
	TestID             string
	TestName           string
	Platform           string
	StartedAt          string
	CompletedAt        string
	Success            *bool
	DurationSeconds    *float64
	TotalSteps         int
	FailedSteps        int
	Steps              []ReportStep
	DeviceStateURL     string
	NetworkRequestsURL string
	HardwareMetricsURL string
	PerfettoTraceURL   string
	// The report's partial flags describe live availability, not parser selection.
	DeviceStatePartial     bool
	NetworkRequestsPartial bool
	HardwareMetricsPartial bool
	RuntimeCheckerFindings []api.IOSRuntimeCheckerFindingSummary
	// DiagnosticsMode is the run's non-standard capture level ("fast", on
	// iOS only), or empty for standard and for backends that predate the
	// field.
	DiagnosticsMode string
	SessionStatus   string
}

// SkippedByFastMode reports a settled fast iOS run that has none of the
// artifacts fast mode skips. A run that asked for fast but uploaded any of
// them ran on a worker that ignored the mode, so its gaps keep the
// ordinary explanation.
func (r *Report) SkippedByFastMode() bool {
	return r.DiagnosticsMode == string(api.DiagnosticsModeFast) &&
		strings.EqualFold(r.Platform, "ios") &&
		r.CompletedAt != "" &&
		!statusutil.IsActive(strings.ToLower(strings.TrimSpace(r.SessionStatus))) &&
		r.DeviceStateURL == "" &&
		r.NetworkRequestsURL == "" &&
		r.HardwareMetricsURL == ""
}

// NotCapturedInFastMode explains an artifact a fast run never captures, so
// neither waiting nor retrying will produce it.
func NotCapturedInFastMode(kind string) error {
	return fmt.Errorf("Not captured in fast mode: fast mode skips %s. Read the run's logs or video, or start a new run without fast mode.", kind)
}

// ReportStep is the subset of a context-step record the inspector
// surfaces to callers. The full record stays accessible via the
// backend's raw envelope when needed.
type ReportStep struct {
	StepID         string
	ExecutionOrder int // 1-indexed within the report
	StepType       string
	Description    string
	Status         string // "passed" | "warning" | "failed" | "running" | "pending"
	StatusReason   string
	TimeoutSeconds *int
}

func FetchReportReference(ctx context.Context, client *api.Client, taskID, kind string) (*Report, error) {
	var envelope *api.CLIReportContextEnvelope
	var err error
	switch kind {
	case "execution":
		envelope, err = client.GetReportContextByExecution(ctx, taskID, true, false, false)
	case "session":
		envelope, err = client.GetReportBySession(ctx, taskID, true, false, false)
	default:
		return nil, fmt.Errorf("id-kind must be execution or session")
	}
	if err != nil {
		if isNotFound(err) {
			return nil, ErrReportNotFound
		}
		return nil, fmt.Errorf("fetch report for task %s: %w", taskID, err)
	}
	if envelope == nil || envelope.Report == nil {
		return nil, fmt.Errorf("backend returned empty report for task %s", taskID)
	}
	src := envelope.Report
	out := &Report{
		TaskID:    taskID,
		ReportID:  src.Id,
		SessionID: strDeref(src.SessionId),
		TestID:    strDeref(src.TestId),
		TestName:  strDeref(src.TestName),
		Platform:  strDeref(src.Platform),
		StartedAt: timeToRFC3339(src.StartedAt),
		Success:   src.Success,
	}
	if src.CompletedAt != nil {
		out.CompletedAt = src.CompletedAt.Format(time.RFC3339)
	}
	if src.TotalSteps != nil {
		out.TotalSteps = *src.TotalSteps
	}
	if src.FailedSteps != nil {
		out.FailedSteps = *src.FailedSteps
	}
	if src.DeviceStateUrl != nil {
		out.DeviceStateURL = *src.DeviceStateUrl
	}
	if src.NetworkRequestsUrl != nil {
		out.NetworkRequestsURL = *src.NetworkRequestsUrl
	}
	if src.HardwareMetricsUrl != nil {
		out.HardwareMetricsURL = *src.HardwareMetricsUrl
	}
	if src.PerfettoTraceUrl != nil {
		out.PerfettoTraceURL = *src.PerfettoTraceUrl
	}
	if src.DeviceStatePartial != nil {
		out.DeviceStatePartial = *src.DeviceStatePartial
	}
	if src.NetworkRequestsPartial != nil {
		out.NetworkRequestsPartial = *src.NetworkRequestsPartial
	}
	if src.HardwareMetricsPartial != nil {
		out.HardwareMetricsPartial = *src.HardwareMetricsPartial
	}
	if src.RuntimeCheckerFindings != nil {
		out.RuntimeCheckerFindings = *src.RuntimeCheckerFindings
	}
	if src.DiagnosticsMode != nil {
		out.DiagnosticsMode = string(*src.DiagnosticsMode)
	}
	if src.SessionStatus != nil {
		out.SessionStatus = *src.SessionStatus
	}
	if out.StartedAt != "" && out.CompletedAt != "" {
		if s, err := time.Parse(time.RFC3339, out.StartedAt); err == nil {
			if c, err := time.Parse(time.RFC3339, out.CompletedAt); err == nil {
				secs := c.Sub(s).Seconds()
				out.DurationSeconds = &secs
			}
		}
	}
	if src.Steps != nil {
		for _, s := range *src.Steps {
			out.Steps = append(out.Steps, ReportStep{
				StepID:         s.Id,
				ExecutionOrder: s.ExecutionOrder,
				StepType:       s.StepType,
				Description:    strDeref(s.StepDescription),
				Status:         strDeref(s.EffectiveStatus),
				StatusReason:   strDeref(s.EffectiveStatusReason),
				TimeoutSeconds: s.RecordedCodeExecutionTimeoutSeconds(),
			})
		}
	}
	return out, nil
}

// ErrReportNotFound signals "no report exists for this task_id yet" —
// either the run is still in progress, was cancelled before any
// artifact was uploaded, or the caller has the wrong ID.
var ErrReportNotFound = errors.New("report not found")

// ErrNoDeviceStateArtifact indicates the report has no device-state URL.
var ErrNoDeviceStateArtifact = errors.New("device state artifact not present on this report")

// FetchDeviceStateLines downloads the presigned device_state.jsonl.gz
// for the report, decompresses it, and returns one parsed line per
// JSONL entry. Malformed lines are skipped silently (matches the
// sampler's own resilience to partial-write corruption).
//
// Cache: writes a copy to “<cacheDir>/<taskID>/device_state.jsonl“
// the first time it's fetched. Subsequent calls within the same
// session re-read from disk. “cacheDir“ is created if missing.
func FetchDeviceStateLines(
	ctx context.Context,
	report *Report,
	httpClient *http.Client,
	cacheDir string,
) ([]DeviceStateLine, error) {
	if report == nil {
		return nil, errors.New("nil report")
	}
	if report.DeviceStateURL == "" {
		return nil, ErrNoDeviceStateArtifact
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if IsLiveURL(report.DeviceStateURL) {
		cacheDir = ""
	}

	if cached, ok := readCachedJSONL(cacheDir, report.TaskID); ok {
		return parseJSONLLines(cached)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, report.DeviceStateURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download artifact: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf(
			"download artifact: HTTP %d (presigned URL may have expired — re-fetch report)",
			resp.StatusCode,
		)
	}

	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("gunzip: %w", err)
	}
	defer gz.Close()

	// Hard ceiling on the decompressed artifact to bound RAM use against
	// malicious or runaway sampler output. 256 MiB is well above any
	// observed run (most are <10 MiB) and matches the largest plist+sqlite
	// budget the worker is willing to emit per step × max step count.
	const maxDecompressedBytes = 256 * 1024 * 1024
	limited := io.LimitReader(gz, maxDecompressedBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read decompressed: %w", err)
	}
	if int64(len(raw)) > maxDecompressedBytes {
		return nil, fmt.Errorf(
			"decompressed artifact exceeds %d byte ceiling — likely corrupt or unexpectedly large",
			maxDecompressedBytes,
		)
	}
	writeCachedJSONL(cacheDir, report.TaskID, raw)
	return parseJSONLLines(raw)
}

// parseJSONLLines skips malformed records, including incomplete sampler writes.
func parseJSONLLines(text []byte) ([]DeviceStateLine, error) {
	scanner := bufio.NewScanner(strings.NewReader(string(text)))
	// Plist XML can be sizable — give the scanner a generous line cap.
	scanner.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	var out []DeviceStateLine
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var parsed DeviceStateLine
		if err := json.Unmarshal([]byte(line), &parsed); err != nil {
			continue
		}
		out = append(out, parsed)
	}
	if err := scanner.Err(); err != nil {
		return out, fmt.Errorf("scan jsonl: %w", err)
	}
	return out, nil
}

func readCachedJSONL(cacheDir, taskID string) ([]byte, bool) {
	return readRunCacheFile(cacheDir, taskID, "device_state.jsonl")
}

func writeCachedJSONL(cacheDir, taskID string, data []byte) {
	writeRunCacheFile(cacheDir, taskID, "device_state.jsonl", data)
}

// DefaultCacheDir returns “~/.revyl/run-cache“ (or empty if HOME
// isn't resolvable, in which case the caller will skip caching).
func DefaultCacheDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".revyl", "run-cache")
}

func strDeref[Text ~string](s *Text) string {
	if s == nil {
		return ""
	}
	return string(*s)
}

func timeToRFC3339(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.RFC3339)
}

// isNotFound matches a typed backend 404, not text in a transport error.
func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusNotFound
	}
	return false
}
