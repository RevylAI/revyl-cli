package devicesession

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/revyl/cli/internal/api"
)

// ErrCameraFeedUnsupported reports a device worker that predates camera feeds.
var ErrCameraFeedUnsupported = errors.New("this session's device worker does not support camera feeds yet; once Revyl workers update, start a new iOS simulator session")

// ErrCameraFeedLargeUnsupported reports a worker or backend that takes camera
// feeds only inline, up to api.CameraFeedInlineMaxBytes.
var ErrCameraFeedLargeUnsupported = errors.New("this session's device worker accepts camera feed files only up to 25 MiB; use a smaller file, or start a new iOS simulator session once Revyl workers update")

// cameraFeedPollInterval is how often a background camera feed's progress is read.
const cameraFeedPollInterval = 2 * time.Second

// cameraFeedUploadKeepAliveInterval is how often a running storage upload
// reports session activity, well inside the shortest session idle timeout.
const cameraFeedUploadKeepAliveInterval = time.Minute

// cameraFeedMaxFailedPolls is how many status reads in a row may fail before
// waiting on a background camera feed gives up.
const cameraFeedMaxFailedPolls = 5

// cameraFeedJobTimeout bounds waiting for the worker to fetch and convert a
// stored camera feed; the worker gives up after 20 minutes.
const cameraFeedJobTimeout = 21 * time.Minute

// CameraFeedTransport says how a file of sizeBytes reaches the worker:
// "inline" through the device proxy, or "upload" through storage.
func CameraFeedTransport(sizeBytes int64) string {
	if sizeBytes <= api.CameraFeedInlineMaxBytes {
		return "inline"
	}
	return "upload"
}

// ErrCameraFeedNotEnabled reports an organization Revyl has not enabled camera feeds for.
var ErrCameraFeedNotEnabled = errors.New("camera feed is not enabled for your organization; contact Revyl support to request access")

func isCameraFeedNotEnabled(err error) bool {
	var workerErr *WorkerHTTPError
	if !errors.As(err, &workerErr) || workerErr.StatusCode != http.StatusForbidden {
		return false
	}
	code, _ := proxyFailureSummary([]byte(workerErr.Body))
	return code == "feature_not_enabled"
}

func requireCameraFeedSession(session *DeviceSession, action string) error {
	if session == nil {
		return fmt.Errorf("no session resolved for %s", action)
	}
	if session.Platform != "ios" {
		return &api.APIError{StatusCode: 501, Code: "not_available_on_platform", Message: fmt.Sprintf("%s is only available on iOS simulator sessions, not platform %s", action, session.Platform)}
	}
	return nil
}

// SetCameraFeedOnSession makes the image or video at path the session's
// simulator camera, looping a video.
func (m *DeviceSessionManager) SetCameraFeedOnSession(ctx context.Context, session *DeviceSession, path string) (*api.DeviceCameraFeedResponse, error) {
	if err := requireCameraFeedSession(session, "set_camera_feed"); err != nil {
		return nil, err
	}
	extension := strings.ToLower(filepath.Ext(path))
	if !slices.Contains(api.CameraFeedExtensions, extension) {
		return nil, fmt.Errorf("camera feed must be a %s file", strings.Join(api.CameraFeedExtensions, ", "))
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("read camera feed file: %w", err)
	}
	if info.Size() > api.CameraFeedMaxBytes {
		return nil, fmt.Errorf("camera feed file is %d bytes; the limit is %d bytes (500 MiB)", info.Size(), api.CameraFeedMaxBytes)
	}
	if CameraFeedTransport(info.Size()) == "upload" {
		return m.setCameraFeedFromUpload(ctx, session, path, "camera-feed"+extension, info.Size())
	}
	content, err := os.ReadFile(path) // #nosec G304 -- the caller names a local file of their own to upload; it is read with their permissions.
	if err != nil {
		return nil, fmt.Errorf("read camera feed file: %w", err)
	}
	return m.cameraFeedRequest(ctx, session, "set_camera_feed", api.DeviceSetCameraFeedRequest{
		Name:          "camera-feed" + extension,
		ContentBase64: base64.StdEncoding.EncodeToString(content),
	})
}

// setCameraFeedFromUpload uploads the file to storage, has the worker fetch and
// convert it in the background, and waits for the outcome.
func (m *DeviceSessionManager) setCameraFeedFromUpload(ctx context.Context, session *DeviceSession, path, name string, sizeBytes int64) (*api.DeviceCameraFeedResponse, error) {
	if m.apiClient == nil {
		return nil, fmt.Errorf("set_camera_feed needs a Revyl API client")
	}
	healthBody, err := m.WorkerRequestOnSession(ctx, session, "/health", nil)
	if err != nil {
		return nil, err
	}
	var health workerHealthResponse
	if err := json.Unmarshal(healthBody, &health); err != nil {
		return nil, fmt.Errorf("worker health response is not valid JSON: %w", err)
	}
	if !health.SupportsCameraFeedDownloads {
		return nil, ErrCameraFeedLargeUnsupported
	}

	uploadBody, err := m.cameraFeedProxyRequest(ctx, session, "/camera_feed_uploads", api.CameraFeedUploadRequest{Name: name, SizeBytes: sizeBytes})
	if err != nil {
		return nil, err
	}
	var upload api.CameraFeedUploadResponse
	if err := json.Unmarshal(uploadBody, &upload); err != nil || upload.UploadID == "" || upload.Upload.URL == "" {
		return nil, fmt.Errorf("camera_feed_uploads returned an unexpected response")
	}
	stopKeepingActive := m.keepSessionActive(ctx, session)
	err = m.apiClient.UploadCameraFeedFile(ctx, upload.Upload, path, sizeBytes)
	stopKeepingActive()
	if err != nil {
		return nil, fmt.Errorf("upload camera feed file: %w", err)
	}

	jobBody, err := m.cameraFeedProxyRequest(ctx, session, "/set_camera_feed_async", api.DeviceSetCameraFeedFromUploadRequest{UploadID: upload.UploadID, Name: name})
	if err != nil {
		return nil, err
	}
	job, err := parseCameraFeedJob(jobBody)
	if err != nil {
		return nil, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, cameraFeedJobTimeout)
	defer cancel()
	statusPath := "/camera_feed_status/" + url.PathEscape(job.FeedID)
	failedPolls := 0
	for job.Status == "running" {
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("the worker did not finish preparing the camera feed within %s; check the session and try again", cameraFeedJobTimeout)
		case <-time.After(cameraFeedPollInterval):
		}
		statusBody, err := m.cameraFeedProxyRequest(waitCtx, session, statusPath, nil)
		if err != nil {
			if isTransientCameraFeedPollError(err) && failedPolls < cameraFeedMaxFailedPolls && waitCtx.Err() == nil {
				failedPolls++
				continue
			}
			return nil, err
		}
		failedPolls = 0
		if job, err = parseCameraFeedJob(statusBody); err != nil {
			return nil, err
		}
	}
	if job.Result == nil {
		return nil, fmt.Errorf("set_camera_feed_async finished without a result")
	}
	if !job.Result.Success {
		message := strings.TrimSpace(job.Result.Error)
		if message == "" {
			message = "the worker could not set the camera feed"
		}
		return nil, fmt.Errorf("device action set_camera_feed failed: %s", message)
	}
	return job.Result, nil
}

// keepSessionActive reports session activity until the returned stop is
// called, so a long storage upload does not reach the session's idle timeout.
// A screenshot is the lightest request every worker counts as activity.
func (m *DeviceSessionManager) keepSessionActive(ctx context.Context, session *DeviceSession) (stop func()) {
	keepAliveCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(cameraFeedUploadKeepAliveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-keepAliveCtx.Done():
				return
			case <-ticker.C:
				_, _ = m.WorkerRequestOnSession(keepAliveCtx, session, "/screenshot", nil)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// isTransientCameraFeedPollError reports a status read that failed in transit
// or on a busy server, which a later poll can still answer.
func isTransientCameraFeedPollError(err error) bool {
	var workerErr *WorkerHTTPError
	if !errors.As(err, &workerErr) {
		return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
	}
	return workerErr.StatusCode == http.StatusTooManyRequests || workerErr.StatusCode >= http.StatusInternalServerError
}

func parseCameraFeedJob(body []byte) (*api.DeviceCameraFeedJobResponse, error) {
	var job api.DeviceCameraFeedJobResponse
	if err := json.Unmarshal(body, &job); err != nil || job.FeedID == "" {
		return nil, fmt.Errorf("set_camera_feed_async returned an unexpected response")
	}
	switch job.Status {
	case "running", "succeeded", "failed":
		return &job, nil
	}
	return nil, fmt.Errorf("set_camera_feed_async returned an unknown status %q", job.Status)
}

// cameraFeedProxyRequest sends a large-feed request, mapping a backend or
// worker without the storage path to ErrCameraFeedLargeUnsupported.
func (m *DeviceSessionManager) cameraFeedProxyRequest(ctx context.Context, session *DeviceSession, path string, body interface{}) ([]byte, error) {
	respBody, err := m.WorkerRequestOnSession(ctx, session, path, body)
	if err != nil {
		if isWorkerRouteMissing(err) {
			return nil, ErrCameraFeedLargeUnsupported
		}
		if isCameraFeedNotEnabled(err) {
			return nil, ErrCameraFeedNotEnabled
		}
		return nil, err
	}
	return respBody, nil
}

// ClearCameraFeedOnSession stops the session's simulator camera feed.
func (m *DeviceSessionManager) ClearCameraFeedOnSession(ctx context.Context, session *DeviceSession) (*api.DeviceCameraFeedResponse, error) {
	if err := requireCameraFeedSession(session, "clear_camera_feed"); err != nil {
		return nil, err
	}
	return m.cameraFeedRequest(ctx, session, "clear_camera_feed", nil)
}

func (m *DeviceSessionManager) cameraFeedRequest(ctx context.Context, session *DeviceSession, action string, body interface{}) (*api.DeviceCameraFeedResponse, error) {
	respBody, err := m.WorkerRequestOnSession(ctx, session, "/"+action, body)
	if err != nil {
		if isWorkerRouteMissing(err) {
			return nil, ErrCameraFeedUnsupported
		}
		if isCameraFeedNotEnabled(err) {
			return nil, ErrCameraFeedNotEnabled
		}
		return nil, err
	}
	if err := EnsureWorkerActionSucceeded(respBody, action); err != nil {
		return nil, err
	}
	var resp api.DeviceCameraFeedResponse
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return nil, fmt.Errorf("device action %s returned an unexpected response", action)
	}
	return &resp, nil
}
