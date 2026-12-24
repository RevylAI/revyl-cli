package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const computerOperationWait = 310 * time.Second

const computerOperationWaitMargin = 30 * time.Second

var ErrComputerExportCutOff = errors.New("computer export was cut off")

var computerOperationPollInterval = 2 * time.Second

// computerOperationUnreadableReads bounds consecutive reads of a started
// operation that can't reach its outcome, about a minute at the poll interval.
var computerOperationUnreadableReads = 30

var computerStartPollInterval = 250 * time.Millisecond

const (
	computerStartWaitSeconds   = 10
	computerStartWaitQuery     = "?wait_seconds=10"
	computerCreateWaitHeadroom = 5 * time.Second
)

var computerSessionProfilePollInterval = 2 * time.Second

var computerReleasePollInterval = time.Second

var computerPersistentPollInterval = 250 * time.Millisecond

// computerPersistentRestartGrace covers an older backend that stops a computer
// for a moment while it replaces a start that waited for its host with a
// restore, before the restore makes the computer starting again.
var computerPersistentRestartGrace = 5 * time.Second

func (c *Client) CreateComputerRun(ctx context.Context, request ComputerRunCreate) (*ComputerReport, error) {
	return c.CreateComputerRunOnHost(ctx, request, "")
}

// CreateComputerRunOnHost pins the computer to host unless it is empty; only the server decides who may pin.
func (c *Client) CreateComputerRunOnHost(ctx context.Context, request ComputerRunCreate, host string) (*ComputerReport, error) {
	return c.CreateComputerRunOnHostWaiting(ctx, request, host, 0)
}

// CreateComputerRunOnHostWaiting creates the computer and, with a positive wait,
// asks the server to hold the response up to that duration until the start
// settles. When ctx carries a deadline, wait_seconds leaves headroom for
// admission and response delivery so a starting computer returns its committed
// report before the caller's deadline cancels the POST. An older backend ignores
// wait_seconds and returns starting at once.
func (c *Client) CreateComputerRunOnHostWaiting(ctx context.Context, request ComputerRunCreate, host string, wait time.Duration) (*ComputerReport, error) {
	if request.ComputerSessionId == uuid.Nil || request.Os != "macos" && request.Os != "linux" {
		return nil, fmt.Errorf("computer creation requires a nonzero UUID and a supported OS")
	}
	if deadline, ok := ctx.Deadline(); ok && wait > 0 {
		budget := time.Until(deadline) - computerCreateWaitHeadroom
		if budget < time.Second {
			wait = 0
		} else if budget < wait {
			wait = budget
		}
	}
	waitSeconds := computerCreateWaitSeconds(wait)
	timeout := DefaultTimeout
	if waitSeconds > 0 {
		timeout = max(timeout, time.Duration(waitSeconds)*time.Second+DefaultTimeout)
	}
	warmComputerResponseSchema("ComputerReport")
	response, err := c.doComputerMutationOnce(ctx, computerCreatePath("/api/v1/computer-runs", host, waitSeconds), request, request.ComputerSessionId.String(), timeout)
	return readComputerReport(response, err, request.ComputerSessionId)
}

var computerHostLabelPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,40}$`)

const ComputerHostLabelRule = "1-40 letters, digits or hyphens"

func ValidComputerHostLabel(host string) bool {
	return computerHostLabelPattern.MatchString(host)
}

func computerCreateWaitSeconds(wait time.Duration) int {
	if wait <= 0 {
		return 0
	}
	seconds := int(wait / time.Second)
	if seconds < 1 {
		return 1
	}
	return min(seconds, computerStartWaitSeconds)
}

func computerCreatePath(path, host string, waitSeconds int) string {
	query := url.Values{}
	if host != "" {
		query.Set("host", host)
	}
	if waitSeconds > 0 {
		query.Set("wait_seconds", strconv.Itoa(waitSeconds))
	}
	if len(query) == 0 {
		return path
	}
	return path + "?" + query.Encode()
}

func (c *Client) GetComputerRun(ctx context.Context, id uuid.UUID) (*ComputerReportDetail, error) {
	response, err := c.doComputerRead(ctx, fmt.Sprintf("/api/v1/computer-runs/%s", id))
	return readComputerReportDetail(response, err, id)
}

// GetComputerRunSummary reads one computer as the list shows it. Unlike the
// list, the key a computer's own guest holds may read it for that computer.
func (c *Client) GetComputerRunSummary(ctx context.Context, id uuid.UUID) (*ComputerRunSummary, error) {
	response, err := c.doComputerRead(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/summary", id))
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, err
	}
	var summary ComputerRunSummary
	if response.StatusCode != http.StatusOK || validateComputerResponseSchema(body, "ComputerRunSummary") != nil || decodeComputerJSON(body, &summary, "computer_session_id", "state") != nil || summary.ComputerSessionId != id {
		return nil, errComputerResponse
	}
	return &summary, nil
}

func (c *Client) AwaitComputerRunStarted(ctx context.Context, report *ComputerReport) (*ComputerReport, error) {
	report, err := c.awaitComputerRun(ctx, report, computerStartPollInterval, computerStartWaitQuery, func(report ComputerReport) bool {
		return InspectComputerReport(report).State == "starting"
	})
	if err != nil {
		return nil, err
	}
	return c.awaitComputerRun(ctx, report, computerSessionProfilePollInterval, "", func(report ComputerReport) bool {
		return InspectComputerReport(report).State == "active" && ComputerSessionProfileUnsettled(report.SessionProfile)
	})
}

// ComputerSessionProfileUnsettled reports whether the computer's session
// profile has yet to end; until it ends, the computer refuses commands.
func ComputerSessionProfileUnsettled(profile *ComputerSessionProfile) bool {
	return profile != nil && (profile.Status == ComputerSessionProfileStatusPending || profile.Status == ComputerSessionProfileStatusRunning)
}

func (c *Client) AwaitComputerRunSettled(ctx context.Context, report *ComputerReport) (*ComputerReport, error) {
	return c.awaitComputerRun(ctx, report, computerReleasePollInterval, "", func(report ComputerReport) bool {
		return ComputerRunUnsettled(report)
	})
}

func ComputerRunUnsettled(report ComputerReport) bool {
	status := InspectComputerReport(report)
	return status.Release == "pending" || status.Evidence == "pending" || ComputerReleaseSettling(report)
}

// ComputerReleaseSettling reports a stopped computer whose release is not
// confirmed yet while its owner still retries it, which it does until the
// computer's lifetime ends.
func ComputerReleaseSettling(report ComputerReport) bool {
	status := InspectComputerReport(report)
	return status.State == "stopped" && status.Release == "unknown" && time.Now().Before(report.ExpiresAt)
}

// awaitComputerRun reads the computer at most once per interval while it is
// waiting. A query that makes the backend hold the read until the computer
// changes also skips the wait before the first read; an older backend ignores
// it and answers at once.
func (c *Client) awaitComputerRun(ctx context.Context, report *ComputerReport, interval time.Duration, query string, waiting func(ComputerReport) bool) (*ComputerReport, error) {
	id := report.ComputerSessionId
	readAt := time.Now()
	if query != "" {
		readAt = time.Time{}
	}
	for waiting(*report) {
		select {
		case <-ctx.Done():
			return report, nil
		case <-time.After(interval - time.Since(readAt)):
		}
		readAt = time.Now()
		response, err := c.doComputerRead(ctx, fmt.Sprintf("/api/v1/computer-runs/%s", id)+query)
		_, next, err := readComputerReportDetailAndReport(response, err, id)
		var apiErr *APIError
		switch {
		case err == nil:
			report = next
		case ctx.Err() != nil:
			return report, nil
		case errors.Is(err, errComputerReadFailed), errors.As(err, &apiErr) && (apiErr.Code == "evidence_unavailable" || apiErr.Code == "" && apiErr.StatusCode >= 500):
		default:
			return nil, err
		}
	}
	return report, nil
}

func (c *Client) ExportComputerHarbor(ctx context.Context, id uuid.UUID, destination io.Writer) error {
	if destination == nil {
		return errors.New("computer export requires a destination writer")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	client := *c.httpClient
	client.Timeout = 0
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := c.doRequestOnceWithClient(ctx, http.MethodGet, fmt.Sprintf("/api/v1/computer-runs/%s/export/harbor", id), nil, &client)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errComputerReadFailed
	}
	if response.StatusCode != http.StatusOK {
		_, readErr := readComputerBody(response, nil)
		if readErr != nil {
			return readErr
		}
		return errComputerResponse
	}
	defer response.Body.Close()
	if _, err := io.Copy(destination, response.Body); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return ErrComputerExportCutOff
		}
		return errors.New("computer export download or write failed; check the destination and retry")
	}
	return nil
}

const ComputerListMaxLimit = 100

func (c *Client) ListComputerRuns(ctx context.Context, limit int) (*ComputerRunListResponse, error) {
	if limit < 1 || limit > ComputerListMaxLimit {
		return nil, fmt.Errorf("computer list limit must be from 1 to %d", ComputerListMaxLimit)
	}
	response, err := c.doComputerRead(ctx, fmt.Sprintf("/api/v1/computer-runs?limit=%d", limit))
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, err
	}
	var list ComputerRunListResponse
	if response.StatusCode != http.StatusOK || validateComputerResponseSchema(body, "ComputerRunListResponse") != nil || decodeComputerJSON(body, &list, "computers") != nil || list.Limit != limit || list.Offset != 0 || len(list.Computers) > limit || list.Total < len(list.Computers) {
		return nil, errComputerResponse
	}
	return &list, nil
}

// ComputerSkuRule is what a computer SKU looks like, such as m5-pro-48gb or m5-pro-48gb-inference.
const ComputerSkuRule = "a chip and memory such as m5-pro-48gb, with -inference for a host running its own vision model"

var computerSkuPattern = regexp.MustCompile(`^m[1-9][0-9]?(?:-(?:pro|max|ultra))?-[1-9][0-9]{0,3}gb(?:-inference)?$`)

func ValidComputerSku(sku string) bool {
	return len(sku) <= 34 && computerSkuPattern.MatchString(sku)
}

// ListComputerSkus returns the macOS host SKUs computers can be created on now, smallest guest memory first.
func (c *Client) ListComputerSkus(ctx context.Context) (*ComputerSkuListResponse, error) {
	response, err := c.doComputerRead(ctx, "/api/v1/computer-skus?os=macos")
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, err
	}
	var list ComputerSkuListResponse
	if response.StatusCode != http.StatusOK || validateComputerResponseSchema(body, "ComputerSkuListResponse") != nil || decodeComputerJSON(body, &list, "skus") != nil {
		return nil, errComputerResponse
	}
	if list.Skus == nil {
		list.Skus = []ComputerSkuOffer{}
	}
	return &list, nil
}

func (c *Client) GetComputerHosting(ctx context.Context, id uuid.UUID) (*ComputerHostingCapability, error) {
	return c.readComputerHosting(ctx, id, "")
}

// GetComputerHostingInUse also reads how many app sessions of each platform
// the computer holds now.
func (c *Client) GetComputerHostingInUse(ctx context.Context, id uuid.UUID) (*ComputerHostingCapability, error) {
	return c.readComputerHosting(ctx, id, "&in_use=true")
}

func (c *Client) readComputerHosting(ctx context.Context, id uuid.UUID, extraQuery string) (*ComputerHostingCapability, error) {
	response, err := c.doComputerRead(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/hosting?launch_values=true&ios_simulators=true%s", id, extraQuery))
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, err
	}
	var hosting ComputerHostingCapability
	if response.StatusCode != http.StatusOK || validateComputerResponseSchema(body, "ComputerHostingCapability") != nil || decodeComputerJSON(body, &hosting, "platforms", "max_children") != nil {
		return nil, errComputerResponse
	}
	return &hosting, nil
}

func (c *Client) OpenComputerInferenceEndpoint(ctx context.Context, id uuid.UUID) (*ComputerInferenceEndpoint, error) {
	response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/inference/endpoint", id), nil, id.String(), DefaultTimeout)
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, err
	}
	var endpoint ComputerInferenceEndpoint
	if response.StatusCode != http.StatusOK || validateComputerResponseSchema(body, "ComputerInferenceEndpoint") != nil || decodeComputerJSON(body, &endpoint, "available") != nil ||
		endpoint.Available != (endpoint.BaseUrl != nil && endpoint.ApiKey != nil && endpoint.Model != nil) || endpoint.Available == (endpoint.Reason != nil) {
		return nil, errComputerResponse
	}
	return &endpoint, nil
}

func (c *Client) ListComputerSessions(ctx context.Context, id uuid.UUID, limit int) (*ComputerRelatedSessionListResponse, error) {
	if limit < 1 || limit > ComputerListMaxLimit {
		return nil, fmt.Errorf("computer session list limit must be from 1 to %d", ComputerListMaxLimit)
	}
	response, err := c.doComputerRead(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/sessions?limit=%d", id, limit))
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, err
	}
	var list ComputerRelatedSessionListResponse
	if response.StatusCode != http.StatusOK || validateComputerResponseSchema(body, "ComputerRelatedSessionListResponse") != nil || decodeComputerJSON(body, &list, "sessions") != nil || list.Limit != limit || list.Offset != 0 || len(list.Sessions) > limit || list.Total < len(list.Sessions) {
		return nil, errComputerResponse
	}
	return &list, nil
}

func (c *Client) GetComputerReport(ctx context.Context, id uuid.UUID) (*ComputerReport, error) {
	response, err := c.doComputerRead(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/report", id))
	return readComputerReport(response, err, id)
}

func (c *Client) GetComputerATIF(ctx context.Context, id uuid.UUID) (*ComputerATIFTrajectory, error) {
	response, err := c.doComputerRead(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/report/atif", id))
	return readComputerATIF(response, err, id)
}

const ComputerPerformanceMaxSamples = 2048

type ComputerPerformancePage struct {
	ComputerPerformanceReport
	json json.RawMessage
}

func (p ComputerPerformancePage) MarshalJSON() ([]byte, error) {
	return p.json, nil
}

func (c *Client) GetComputerPerformanceReport(ctx context.Context, id uuid.UUID, cursor int) (*ComputerPerformancePage, error) {
	if id == uuid.Nil || cursor < 0 || cursor > ComputerPerformanceMaxSamples {
		return nil, errors.New("computer performance requires a nonzero UUID and cursor from 0 to 2048")
	}
	response, err := c.doComputerRead(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/report/performance?cursor=%d&limit=%d", id, cursor, ComputerPerformanceMaxSamples))
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, err
	}
	var page ComputerPerformancePage
	if response.StatusCode != http.StatusOK || validateComputerResponseSchema(body, "ComputerPerformanceReport") != nil || decodeComputerJSON(body, &page.ComputerPerformanceReport) != nil || page.ComputerSessionId != id {
		return nil, errComputerResponse
	}
	next, err := strconv.Atoi(page.NextCursor)
	itemCount := 0
	if page.Items != nil {
		itemCount = len(*page.Items)
	}
	if err != nil || next < cursor || next > ComputerPerformanceMaxSamples || itemCount != next-cursor || page.Source != "none" && next > page.Summary.SampleCount {
		return nil, errComputerResponse
	}
	page.json = body
	return &page, nil
}

func (c *Client) StopComputerRun(ctx context.Context, id uuid.UUID) (*ComputerReport, *PersistentComputerStatus, error) {
	response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/stop", id), nil, id.String(), 310*time.Second)
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, nil, err
	}
	var fields map[string]json.RawMessage
	if response.StatusCode != http.StatusOK || json.Unmarshal(body, &fields) != nil {
		return nil, nil, errComputerResponse
	}
	persistentBody, persistent := fields["persistent"]
	delete(fields, "persistent")
	reportBody, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, errComputerResponse
	}
	report, err := decodeComputerReport(reportBody, id)
	if err != nil || !persistent {
		return report, nil, err
	}
	var status PersistentComputerStatus
	if validateComputerResponseSchema(persistentBody, "PersistentComputerStatus") != nil || decodeComputerJSON(persistentBody, &status) != nil || status.ComputerId != id {
		return nil, nil, errComputerResponse
	}
	return report, &status, nil
}

func (c *Client) ExtendComputerRun(ctx context.Context, id uuid.UUID, timeoutSeconds int) (*ComputerReport, error) {
	response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/extend", id), ComputerRunExtend{TimeoutSeconds: timeoutSeconds}, id.String(), DefaultTimeout)
	return readComputerReport(response, err, id)
}

type PersistentComputerStartRequest struct {
	Display          *ComputerDisplaySize `json:"display,omitempty"`
	TimeoutSeconds   *int                 `json:"timeout_seconds,omitempty"`
	WithoutInference bool                 `json:"without_inference,omitempty"`
}

var computerNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ComputerMaxLabels is how many labels a persistent computer may carry.
const ComputerMaxLabels = 16

// ValidComputerLabelText reports whether a label key or value is well formed.
func ValidComputerLabelText(value string) bool {
	return computerNamePattern.MatchString(value)
}

// ComputerNameRule is the rule ValidComputerName checks, worded for errors.
const ComputerNameRule = "1-64 letters, digits, '.', '_' or '-', starting with a letter or digit, not a UUID, and not persistent or snapshots"

// ValidComputerName reports whether name can name a persistent computer: a
// name never parses as a UUID or shadows a static computer route.
func ValidComputerName(name string) bool {
	if _, err := uuid.Parse(name); err == nil || name == "persistent" || name == "snapshots" {
		return false
	}
	return computerNamePattern.MatchString(name)
}

// ComputerReference is a persistent computer's ID or name, as a path names it.
type ComputerReference struct {
	ID   uuid.UUID
	Name string
}

func (r ComputerReference) String() string {
	if r.Name != "" {
		return r.Name
	}
	return r.ID.String()
}

func (r ComputerReference) names(status PersistentComputerStatus) bool {
	if r.Name != "" {
		return status.Name != nil && *status.Name == r.Name
	}
	return status.ComputerId == r.ID
}

func (c *Client) StartComputer(ctx context.Context, id uuid.UUID, request PersistentComputerStartRequest) (*PersistentComputerStatus, error) {
	return c.StartComputerByReference(ctx, ComputerReference{ID: id}, request)
}

func (c *Client) StartComputerByReference(ctx context.Context, reference ComputerReference, request PersistentComputerStartRequest) (*PersistentComputerStatus, error) {
	return c.StartComputerByReferenceOnHost(ctx, reference, request, "")
}

// StartComputerByReferenceOnHost pins the start to host unless it is empty. The pin
// travels in the body, which a backend that cannot honor it refuses instead of ignoring.
func (c *Client) StartComputerByReferenceOnHost(ctx context.Context, reference ComputerReference, request PersistentComputerStartRequest, host string) (*PersistentComputerStatus, error) {
	var body any
	if host != "" {
		body = struct {
			PersistentComputerStartRequest
			Host string `json:"host"`
		}{request, host}
	} else if request.Display != nil || request.TimeoutSeconds != nil || request.WithoutInference {
		body = request
	}
	response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/start", reference), body, reference.String(), DefaultTimeout)
	status, err := readPersistentComputerStatus(response, err, reference)
	var refusal *APIError
	if host != "" && errors.As(err, &refusal) && refusal.Code == "invalid_request" {
		refusal.Hint = "Nothing was started. If this Revyl API can't pin a computer start to a host yet, that is why; retry without --host."
	}
	return status, nameUnsupported(reference, err)
}

// RenameComputer sets a persistent computer's name, or removes it when name is nil.
func (c *Client) RenameComputer(ctx context.Context, reference ComputerReference, name *string) (*PersistentComputerStatus, error) {
	if name != nil && !ValidComputerName(*name) {
		return nil, errors.New("computer name must be " + ComputerNameRule)
	}
	response, err := c.doComputerRequestOnce(ctx, http.MethodPatch, fmt.Sprintf("/api/v1/computer-runs/%s", reference), map[string]*string{"name": name}, reference.String(), DefaultTimeout)
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, nameUnsupported(reference, err)
	}
	var status PersistentComputerStatus
	if response.StatusCode != http.StatusOK || validateComputerResponseSchema(body, "PersistentComputerStatus") != nil || decodeComputerJSON(body, &status) != nil || reference.Name == "" && status.ComputerId != reference.ID || (name == nil) != (status.Name == nil) || name != nil && *status.Name != *name {
		return nil, errComputerResponse
	}
	return &status, nil
}

// nameUnsupported explains the refusal a backend that predates computer names
// gives a name where it expects an ID.
func nameUnsupported(reference ComputerReference, err error) error {
	var refusal *APIError
	if reference.Name != "" && errors.As(err, &refusal) && (refusal.Code == "invalid_request" || refusal.StatusCode == http.StatusMethodNotAllowed) {
		refusal.Hint = "This Revyl API doesn't take computer names yet; use the computer's ID."
	}
	return err
}

func (c *Client) DeleteComputer(ctx context.Context, id uuid.UUID) error {
	return c.DeleteComputerByReference(ctx, ComputerReference{ID: id})
}

func (c *Client) DeleteComputerByReference(ctx context.Context, reference ComputerReference) error {
	response, err := c.doComputerRequestOnce(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/computer-runs/%s", reference), nil, reference.String(), 310*time.Second)
	if err == nil && response.StatusCode == http.StatusNoContent {
		response.Body.Close()
		return nil
	}
	if _, err = readComputerBody(response, err); err != nil {
		return nameUnsupported(reference, err)
	}
	return errComputerResponse
}

func (c *Client) AwaitPersistentComputer(ctx context.Context, status *PersistentComputerStatus, waiting ...PersistentComputerStatusState) (*PersistentComputerStatus, error) {
	for slices.Contains(waiting, status.State) {
		select {
		case <-ctx.Done():
			return status, nil
		case <-time.After(computerPersistentPollInterval):
		}
		read, err := c.readPersistentComputer(ctx, status)
		switch {
		case read != nil:
			status = read
		case err != nil:
			return nil, err
		case ctx.Err() != nil:
			return status, nil
		}
	}
	return status, nil
}

// ComputerNeverStartedError says a persistent computer's first run failed
// before it got a Mac, so Revyl deleted the computer and freed its name.
type ComputerNeverStartedError struct {
	Run *ComputerReportDetail
}

func (e *ComputerNeverStartedError) Error() string {
	return "computer never got a Mac, so there is nothing to start and its name is free; create it again later"
}

// readPersistentComputer reads a persistent computer's status once after last,
// returning neither a status nor an error when the read failed transiently.
func (c *Client) readPersistentComputer(ctx context.Context, last *PersistentComputerStatus) (*PersistentComputerStatus, error) {
	id := last.ComputerId
	detail, err := c.GetComputerRun(ctx, id)
	var apiErr *APIError
	switch {
	case err == nil && detail.Persistent != nil && detail.Persistent.ComputerId == id:
		return detail.Persistent, nil
	case err == nil && detail.Persistent == nil && detail.ComputerSessionId == id && last.RunSessionId == id && detail.FailureReason != nil && (*detail.FailureReason == "no_host" || *detail.FailureReason == "device_limit"):
		return nil, &ComputerNeverStartedError{Run: detail}
	case err == nil:
		return nil, errComputerResponse
	case ctx.Err() != nil, errors.Is(err, errComputerReadFailed), errors.As(err, &apiErr) && (apiErr.Code == "evidence_unavailable" || apiErr.Code == "" && apiErr.StatusCode >= 500):
		return nil, nil
	default:
		return nil, err
	}
}

// AwaitPersistentComputerStart waits until ctx ends while a persistent computer
// is starting, following it onto any run that replaces its start. A starting
// computer that then reads stopped is read again after
// computerPersistentRestartGrace and waited on again when it is starting once
// more; when ctx ends before that read, the stop is unconfirmed and the
// computer's last starting status is returned.
func (c *Client) AwaitPersistentComputerStart(ctx context.Context, status *PersistentComputerStatus) (*PersistentComputerStatus, error) {
	for status.State == PersistentComputerStatusStateStarting {
		starting := status
		stopped, err := c.AwaitPersistentComputer(ctx, status, PersistentComputerStatusStateStarting)
		if err != nil || stopped.State != PersistentComputerStatusStateStopped {
			return stopped, err
		}
		status = nil
		for wait := computerPersistentRestartGrace; status == nil; wait = computerPersistentPollInterval {
			select {
			case <-ctx.Done():
				return starting, nil
			case <-time.After(wait):
			}
			if status, err = c.readPersistentComputer(ctx, stopped); err != nil {
				return nil, err
			}
		}
	}
	return status, nil
}

type PersistentComputerListResponse struct {
	Computers []PersistentComputerStatus `json:"computers"`
	Limit     int                        `json:"limit"`
	Offset    int                        `json:"offset"`
	Total     int                        `json:"total"`
}

func (c *Client) ListPersistentComputers(ctx context.Context, limit, offset int) (*PersistentComputerListResponse, error) {
	return c.FindPersistentComputers(ctx, limit, offset, "", nil)
}

// FindPersistentComputers lists persistent computers, only the one named name
// when it is set, and only those carrying every label in labels.
func (c *Client) FindPersistentComputers(ctx context.Context, limit, offset int, name string, labels map[string]string) (*PersistentComputerListResponse, error) {
	if limit < 1 || limit > ComputerListMaxLimit {
		return nil, fmt.Errorf("computer list limit must be from 1 to %d", ComputerListMaxLimit)
	}
	if offset < 0 {
		return nil, errors.New("computer list offset must not be negative")
	}
	if name != "" && !ValidComputerName(name) {
		return nil, errors.New("computer name must be " + ComputerNameRule)
	}
	query := url.Values{}
	if name != "" {
		query.Set("name", name)
	}
	for _, key := range slices.Sorted(maps.Keys(labels)) {
		if !ValidComputerLabelText(key) || !ValidComputerLabelText(labels[key]) {
			return nil, errors.New("computer labels must be KEY=VALUE, each 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit")
		}
		query.Add("label", key+"="+labels[key])
	}
	path := computerPageQuery("/api/v1/computer-runs/persistent", limit, offset)
	if len(query) > 0 {
		path += "&" + query.Encode()
	}
	response, err := c.doComputerRead(ctx, path)
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, err
	}
	var list PersistentComputerListResponse
	var items struct {
		Computers []json.RawMessage `json:"computers"`
	}
	if response.StatusCode != http.StatusOK || decodeComputerJSON(body, &list, "computers", "total", "limit", "offset") != nil || json.Unmarshal(body, &items) != nil || list.Limit != limit || list.Offset != offset || len(list.Computers) > limit || list.Total < len(list.Computers) {
		return nil, errComputerResponse
	}
	for _, item := range items.Computers {
		if validateComputerResponseSchema(item, "PersistentComputerStatus") != nil {
			return nil, errComputerResponse
		}
	}
	for _, computer := range list.Computers {
		if name != "" && (computer.Name == nil || *computer.Name != name) || !carriesLabels(computer, labels) {
			return nil, errors.New("this Revyl API doesn't filter computers by name or label yet")
		}
	}
	return &list, nil
}

func carriesLabels(computer PersistentComputerStatus, labels map[string]string) bool {
	for key, value := range labels {
		if computer.Labels == nil || (*computer.Labels)[key] != value {
			return false
		}
	}
	return true
}

// ResolvePersistentComputer is the ID of the live persistent computer a
// reference names: the ID itself, or the computer with that name.
func (c *Client) ResolvePersistentComputer(ctx context.Context, reference string) (uuid.UUID, error) {
	if id, err := uuid.Parse(reference); err == nil {
		return id, nil
	}
	if !ValidComputerName(reference) {
		return uuid.Nil, errors.New("a computer is named by its UUID or its name: " + ComputerNameRule)
	}
	list, err := c.FindPersistentComputers(ctx, 1, 0, reference, nil)
	if err != nil {
		return uuid.Nil, err
	}
	if len(list.Computers) == 0 {
		return uuid.Nil, &APIError{StatusCode: http.StatusNotFound, Code: "inaccessible", Message: fmt.Sprintf("no persistent computer named %q is in this organization", reference), Hint: "List them with revyl computer list --persistent."}
	}
	return list.Computers[0].ComputerId, nil
}

type ComputerSnapshot struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	// Description is null for a snapshot saved without one, and from backends
	// that predate descriptions.
	Description *string    `json:"description"`
	ComputerID  uuid.UUID  `json:"computer_id"`
	SavedAt     time.Time  `json:"saved_at"`
	ExpiresAt   *time.Time `json:"expires_at"`
	// SavedDiskExpiresAt is when a create from this snapshot starts answering
	// snapshot_expired; absent from backends that predate it.
	SavedDiskExpiresAt *time.Time `json:"saved_disk_expires_at,omitempty"`
}

type ComputerSnapshotListResponse struct {
	Snapshots []ComputerSnapshot `json:"snapshots"`
	Limit     int                `json:"limit"`
	Offset    int                `json:"offset"`
	Total     int                `json:"total"`
}

var computerSnapshotReferencePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func ValidComputerSnapshotReference(value string) bool {
	return computerSnapshotReferencePattern.MatchString(value)
}

const ComputerSnapshotDescriptionMaxChars = 500

func (c *Client) SaveComputerSnapshot(ctx context.Context, computerID uuid.UUID, name, description string) (*ComputerSnapshot, error) {
	if _, err := uuid.Parse(name); err == nil || !ValidComputerSnapshotReference(name) {
		return nil, errors.New("snapshot name must be 1-64 letters, digits, '.', '_' or '-', start with a letter or digit, and not be a UUID")
	}
	request := map[string]string{"name": name}
	if description = strings.TrimSpace(description); description != "" {
		if utf8.RuneCountInString(description) > ComputerSnapshotDescriptionMaxChars {
			return nil, fmt.Errorf("snapshot description must be at most %d characters", ComputerSnapshotDescriptionMaxChars)
		}
		request["description"] = description
	}
	response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/snapshots", computerID), request, computerID.String(), DefaultTimeout)
	snapshot, err := readComputerSnapshot(response, err)
	if err != nil {
		return nil, err
	}
	if snapshot.ComputerID != computerID || snapshot.Name != name {
		return nil, errComputerResponse
	}
	return snapshot, nil
}

func (c *Client) ListComputerSnapshots(ctx context.Context, limit, offset int) (*ComputerSnapshotListResponse, error) {
	if limit < 1 || limit > ComputerListMaxLimit {
		return nil, fmt.Errorf("snapshot list limit must be from 1 to %d", ComputerListMaxLimit)
	}
	if offset < 0 {
		return nil, errors.New("snapshot list offset must not be negative")
	}
	response, err := c.doComputerRead(ctx, computerPageQuery("/api/v1/computer-runs/snapshots", limit, offset))
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, err
	}
	var list ComputerSnapshotListResponse
	var items struct {
		Snapshots []json.RawMessage `json:"snapshots"`
	}
	if response.StatusCode != http.StatusOK || decodeComputerJSON(body, &list, "snapshots", "total", "limit", "offset") != nil || json.Unmarshal(body, &items) != nil || list.Limit != limit || list.Offset != offset || len(list.Snapshots) > limit || list.Total < len(list.Snapshots) {
		return nil, errComputerResponse
	}
	for _, item := range items.Snapshots {
		var snapshot ComputerSnapshot
		if decodeComputerSnapshot(item, &snapshot) != nil {
			return nil, errComputerResponse
		}
	}
	return &list, nil
}

func (c *Client) GetComputerSnapshot(ctx context.Context, reference string) (*ComputerSnapshot, error) {
	if !ValidComputerSnapshotReference(reference) {
		return nil, errors.New("computer snapshot requires a snapshot ID or name")
	}
	response, err := c.doComputerRead(ctx, fmt.Sprintf("/api/v1/computer-runs/snapshots/%s", reference))
	snapshot, err := readComputerSnapshot(response, err)
	if err != nil {
		return nil, err
	}
	if snapshot.ID.String() != strings.ToLower(reference) && snapshot.Name != reference {
		return nil, errComputerResponse
	}
	return snapshot, nil
}

func (c *Client) DeleteComputerSnapshot(ctx context.Context, reference string) error {
	if !ValidComputerSnapshotReference(reference) {
		return errors.New("computer snapshot requires a snapshot ID or name")
	}
	response, err := c.doComputerRequestOnce(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/computer-runs/snapshots/%s", reference), nil, reference, DefaultTimeout)
	if err == nil && response.StatusCode == http.StatusNoContent {
		response.Body.Close()
		return nil
	}
	if _, err = readComputerBody(response, err); err != nil {
		return err
	}
	return errComputerResponse
}

func readComputerSnapshot(response *http.Response, requestErr error) (*ComputerSnapshot, error) {
	body, err := readComputerBody(response, requestErr)
	if err != nil {
		return nil, err
	}
	var snapshot ComputerSnapshot
	if response.StatusCode != http.StatusOK || decodeComputerSnapshot(body, &snapshot) != nil {
		return nil, errComputerResponse
	}
	return &snapshot, nil
}

func decodeComputerSnapshot(body []byte, snapshot *ComputerSnapshot) error {
	if err := decodeComputerJSON(body, snapshot, "id", "name", "computer_id", "saved_at"); err != nil {
		return err
	}
	if snapshot.ID == uuid.Nil || snapshot.ComputerID == uuid.Nil || !ValidComputerSnapshotReference(snapshot.Name) {
		return errComputerResponse
	}
	return nil
}

func readPersistentComputerStatus(response *http.Response, requestErr error, reference ComputerReference) (*PersistentComputerStatus, error) {
	body, err := readComputerBody(response, requestErr)
	if err != nil {
		return nil, err
	}
	var status PersistentComputerStatus
	if response.StatusCode != http.StatusOK || validateComputerResponseSchema(body, "PersistentComputerStatus") != nil || decodeComputerJSON(body, &status) != nil || !reference.names(status) {
		return nil, errComputerResponse
	}
	return &status, nil
}

func (c *Client) SubmitComputerOperation(ctx context.Context, request ComputerCommandRequest) (*ComputerCommandResponse, error) {
	if err := ValidateComputerCommand(request); err != nil {
		return nil, err
	}
	wireRequest, err := encodeComputerOperationRequest(request)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, computerOperationWaitFor(request))
	defer cancel()
	operationID := ComputerOperationID(request.ComputerSessionId, request.RequestId)
	submit := func() (*ComputerCommandResponse, error) {
		response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/operations", request.ComputerSessionId), wireRequest, request.RequestId.String(), computerOperationWait, map[string]string{"Prefer": "respond-async"})
		return readComputerOperation(response, err, request.ComputerSessionId, operationID, true)
	}
	result, err := submit()
	var refusal *APIError
	switch {
	case err == nil && result == nil:
		result, err = c.awaitComputerOperation(ctx, request, operationID, nil, nil)
	case errors.As(err, &refusal) && computerOutcomeUnreadable(refusal):
		result, err = c.awaitComputerOperation(ctx, request, operationID, refusal, submit)
	}
	if err != nil {
		return nil, err
	}
	info, err := InspectComputerExecution(*result)
	kind, _ := request.Command.Discriminator()
	if err != nil || info.Kind != "" && info.Kind != kind {
		return nil, errComputerResponse
	}
	if info.Outcome == "timed_out" && kind != "exec" {
		timedOut, err := result.Execution.AsComputerTimedOut()
		if err != nil || timedOut.ObservedExitCode != nil {
			return nil, errComputerResponse
		}
	}
	if info.Outcome == "succeeded" {
		succeeded, _ := result.Execution.AsComputerSucceeded()
		command, _ := request.Command.ValueByDiscriminator()
		switch command := command.(type) {
		case ComputerFileRead:
			limit := ComputerMaxOutputBytes
			if command.MaxBytes != nil {
				limit = *command.MaxBytes
			}
			if len(info.Data) > limit {
				return nil, errComputerResponse
			}
		case ComputerFileWrite:
			data, err := DecodeComputerBytes(command.Data, ComputerMaxWriteBytes)
			written, resultErr := succeeded.Result.AsComputerFileWriteResult()
			if err != nil || resultErr != nil || written.ByteCount != len(data) {
				return nil, errComputerResponse
			}
		case ComputerProcessList:
			limit := ComputerMaxItems
			if command.MaxItems != nil {
				limit = *command.MaxItems
			}
			processes, _ := succeeded.Result.AsComputerProcessListResult()
			if len(processes.Processes) > limit {
				return nil, errComputerResponse
			}
		case ComputerProcessInspect:
			process, _ := succeeded.Result.AsComputerProcessInspectResult()
			if process.Process.Handle != command.Handle {
				return nil, errComputerResponse
			}
		}
	}
	return result, nil
}

func computerOperationWaitFor(request ComputerCommandRequest) time.Duration {
	wait := computerOperationWait
	if command, _ := request.Command.ValueByDiscriminator(); command != nil {
		if exec, ok := command.(ComputerExec); ok && exec.TimeoutMs != nil {
			wait = max(wait, time.Duration(*exec.TimeoutMs)*time.Millisecond+computerOperationWaitMargin)
		}
	}
	return wait
}

func (c *Client) GetComputerOperation(ctx context.Context, id, operationID uuid.UUID) (*ComputerCommandResponse, error) {
	response, err := c.doComputerRead(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/operations/%s", id, operationID))
	return readComputerOperation(response, err, id, operationID, true)
}

// awaitComputerOperation reads a submitted operation by ID until its
// evidence settles. submitRefusal is the submit's own unreadable refusal, if
// any: a runtime_unavailable submit may not have reached the computer, so an
// operation the computer never saw answers that refusal, since nothing ran.
// An operation it did see may be another input sent earlier under the same
// request ID, which a read by ID can't tell apart, so the identical request is
// resubmitted once the step is known to exist: the computer keys submits by
// request ID and compares their input, so it returns that step or refuses
// request_conflict, and never starts a second one. Any other refusal comes
// after the operation was started and leaves its outcome unknown, as does a
// read that stays unreadable past its bound.
func (c *Client) awaitComputerOperation(ctx context.Context, request ComputerCommandRequest, operationID uuid.UUID, submitRefusal *APIError, resubmit func() (*ComputerCommandResponse, error)) (*ComputerCommandResponse, error) {
	id := request.ComputerSessionId
	var unrecorded *ComputerCommandResponse
	unreadable, unreadableReads := submitRefusal, 0
	confirmed := submitRefusal == nil || submitRefusal.Code == "outcome_unknown"
	seen := confirmed
	for {
		select {
		case <-ctx.Done():
			if unrecorded != nil {
				return unrecorded, nil
			}
			if unreadable != nil {
				return nil, computerOutcomeUnknown(request, operationID, unreadable, safeComputerTransportError(ctx.Err()))
			}
			return nil, safeComputerTransportError(ctx.Err())
		case <-time.After(computerOperationPollInterval):
		}
		result, err := c.GetComputerOperation(ctx, id, operationID)
		if err == nil && !confirmed {
			seen = true
			if result, err = resubmit(); err == nil {
				confirmed = true
			}
		}
		var apiErr *APIError
		refusal := errors.As(err, &apiErr)
		switch {
		case err == nil && result != nil && result.Evidence != "pending":
			return result, nil
		case err == nil:
			seen, unreadable, unreadableReads = true, nil, 0
			unrecorded = cmp.Or(result, unrecorded)
		case ctx.Err() != nil, errors.Is(err, errComputerReadFailed),
			refusal && (apiErr.Code == "evidence_unavailable" || apiErr.Code == "" && apiErr.StatusCode >= 500):
		case refusal && computerOutcomeUnreadable(apiErr):
			unreadable, unreadableReads = apiErr, unreadableReads+1
			if unreadableReads >= computerOperationUnreadableReads {
				return nil, computerOutcomeUnknown(request, operationID, apiErr, nil)
			}
		case refusal && apiErr.Code == "operation_not_found" && !seen:
			submitRefusal.Hint = fmt.Sprintf("Nothing ran: the computer has no step %s. Retry with --request-id %s, so a retry can never run it twice.", operationID, request.RequestId)
			return nil, submitRefusal
		case refusal && apiErr.Code == "request_conflict" && !confirmed:
			return nil, err
		case refusal:
			return nil, computerOutcomeUnknown(request, operationID, apiErr, nil)
		default:
			return nil, err
		}
	}
}

// computerOutcomeUnreadable says whether a refusal means Revyl couldn't read
// or reach an operation that may already be running, rather than refusing it.
// A server error with no code is one: Revyl's API, or the edge in front of
// it, may have failed after the step reached the computer.
func computerOutcomeUnreadable(refusal *APIError) bool {
	return refusal.Code == "outcome_unknown" || refusal.Code == "runtime_unavailable" && refusal.RefusalReason == "" || refusal.Code == "" && refusal.StatusCode >= http.StatusInternalServerError
}

// computerOutcomeUnknownError is a started operation whose outcome Revyl
// couldn't confirm. It matches ErrComputerOutcomeUnconfirmed and its
// outcome_unknown APIError, and prints only that error.
type computerOutcomeUnknownError struct {
	refusal *APIError
	cause   error
}

func (e *computerOutcomeUnknownError) Error() string { return e.refusal.Error() }

func (e *computerOutcomeUnknownError) Unwrap() []error {
	return []error{ErrComputerOutcomeUnconfirmed, e.refusal, e.cause}
}

func computerOutcomeUnknown(request ComputerCommandRequest, operationID uuid.UUID, last *APIError, cause error) error {
	reason := last.Code
	if reason == "" {
		reason = fmt.Sprintf("HTTP %d", last.StatusCode)
	}
	return &computerOutcomeUnknownError{
		refusal: &APIError{
			StatusCode: last.StatusCode,
			Code:       "outcome_unknown",
			Message:    fmt.Sprintf("the command may still be running as step %s: Revyl couldn't confirm its outcome (%s); check `revyl computer operation get %s %s` before retrying", operationID, reason, request.ComputerSessionId, operationID),
			Hint:       fmt.Sprintf("To wait for it without running it twice, rerun the same command with --request-id %s.", request.RequestId),
		},
		cause: cause,
	}
}

func ComputerOperationID(id, requestID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(id, []byte(requestID.String()))
}

func (c *Client) doComputerRead(ctx context.Context, path string) (*http.Response, error) {
	client := *c.httpClient
	client.Timeout = DefaultTimeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c.doRequestOnceWithClient(ctx, http.MethodGet, path, nil, &client)
}

func computerPageQuery(path string, limit, offset int) string {
	if offset == 0 {
		return fmt.Sprintf("%s?limit=%d", path, limit)
	}
	return fmt.Sprintf("%s?limit=%d&offset=%d", path, limit, offset)
}
