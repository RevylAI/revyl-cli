package api

import (
	"context"
	"net/http"
	"time"
)

// CameraFeedMaxBytes is the largest image or video a camera feed accepts.
const CameraFeedMaxBytes = 500 * 1024 * 1024

// CameraFeedInlineMaxBytes is the largest file sent inline through the device
// proxy, which every worker accepts; larger files go through storage.
const CameraFeedInlineMaxBytes = 25 * 1024 * 1024

// CameraFeedSetTimeout bounds an inline set_camera_feed request, which uploads
// the file and converts a video into looping frames on the worker.
const CameraFeedSetTimeout = 5 * time.Minute

// CameraFeedUploadTimeout bounds one attempt at uploading a camera feed file
// to storage, enough for 500 MiB over a slow uplink.
const CameraFeedUploadTimeout = 60 * time.Minute

// CameraFeedExtensions are the file extensions a camera feed accepts.
var CameraFeedExtensions = []string{".jpg", ".jpeg", ".png", ".mp4", ".mov", ".m4v"}

// DeviceSetCameraFeedRequest is the worker's /set_camera_feed body.
type DeviceSetCameraFeedRequest struct {
	Name          string `json:"name"`
	ContentBase64 string `json:"content_base64"`
}

// CameraFeedUploadRequest asks the backend for a storage upload link.
type CameraFeedUploadRequest struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
}

// CameraFeedSignedLink is one presigned request for the uploaded file.
type CameraFeedSignedLink struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers"`
}

// CameraFeedUploadResponse is where to PUT the file and the id that plays it.
type CameraFeedUploadResponse struct {
	UploadID string               `json:"upload_id"`
	Upload   CameraFeedSignedLink `json:"upload"`
}

// DeviceSetCameraFeedFromUploadRequest plays an uploaded camera feed file.
type DeviceSetCameraFeedFromUploadRequest struct {
	UploadID string `json:"upload_id"`
	Name     string `json:"name"`
}

// DeviceCameraFeedJobResponse is the progress of a camera feed the worker
// fetches from storage and converts in the background.
type DeviceCameraFeedJobResponse struct {
	FeedID string                    `json:"feed_id"`
	Status string                    `json:"status"`
	Result *DeviceCameraFeedResponse `json:"result,omitempty"`
}

// DeviceCameraFeedResponse is the worker's /set_camera_feed and /clear_camera_feed reply.
type DeviceCameraFeedResponse struct {
	Success             bool     `json:"success"`
	Action              string   `json:"action"`
	Error               string   `json:"error,omitempty"`
	Kind                string   `json:"kind,omitempty"`
	FrameCount          *int     `json:"frame_count,omitempty"`
	Width               *int     `json:"width,omitempty"`
	Height              *int     `json:"height,omitempty"`
	DurationSeconds     *float64 `json:"duration_seconds,omitempty"`
	Truncated           bool     `json:"truncated"`
	AppliedToRunningApp bool     `json:"applied_to_running_app"`
}

// UploadCameraFeedFile PUTs a camera feed file to the link the backend minted.
func (c *Client) UploadCameraFeedFile(ctx context.Context, link CameraFeedSignedLink, filePath string, fileSize int64) error {
	client := &http.Client{Timeout: CameraFeedUploadTimeout}
	return c.uploadFileWithClientAndRetry(ctx, client, link.URL, link.Headers, filePath, fileSize)
}
