package api

import "time"

// CameraFeedMaxBytes is the largest image or video the worker accepts as a camera feed.
const CameraFeedMaxBytes = 25 * 1024 * 1024

// CameraFeedSetTimeout bounds a set_camera_feed request, which uploads the
// file and converts a video into looping frames on the worker.
const CameraFeedSetTimeout = 5 * time.Minute

// CameraFeedExtensions are the file extensions a camera feed accepts.
var CameraFeedExtensions = []string{".jpg", ".jpeg", ".png", ".mp4", ".mov", ".m4v"}

// DeviceSetCameraFeedRequest is the worker's /set_camera_feed body.
type DeviceSetCameraFeedRequest struct {
	Name          string `json:"name"`
	ContentBase64 string `json:"content_base64"`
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
