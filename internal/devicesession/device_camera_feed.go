package devicesession

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/revyl/cli/internal/api"
)

// ErrCameraFeedUnsupported reports a device worker that predates camera feeds.
var ErrCameraFeedUnsupported = errors.New("this session's device worker does not support camera feeds yet; once Revyl workers update, start a new iOS simulator session")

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
		return nil, fmt.Errorf("camera feed file is %d bytes; the limit is %d bytes (25 MiB)", info.Size(), api.CameraFeedMaxBytes)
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
