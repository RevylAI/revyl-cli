package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// ComputerAudioPlayRequest plays a guest file into a Mac computer's microphone.
type ComputerAudioPlayRequest struct {
	PathB64 string `json:"path_b64"`
	Via     string `json:"via"`
}

// ComputerAudioStatus is what a Mac computer's microphone, Revyl Microphone,
// is playing: playing with the clip's ID, length and progress; idle, after a
// clip with its ID and whether it ended played or stopped; or failed with the
// reason a play did not start.
type ComputerAudioStatus struct {
	State           string   `json:"state"`
	Reason          *string  `json:"reason"`
	ClipID          *string  `json:"clip_id"`
	Ended           *string  `json:"ended"`
	DurationSeconds *float64 `json:"duration_seconds"`
	ElapsedSeconds  *float64 `json:"elapsed_seconds"`
}

const (
	// ComputerAudioMaxSeconds is the longest clip a computer's microphone plays.
	ComputerAudioMaxSeconds = 600
	computerAudioTimeout    = 60 * time.Second
)

// PlayComputerAudio plays the audio file at a guest-relative path into the
// computer's microphone and answers once it plays or failed to start.
func (c *Client) PlayComputerAudio(ctx context.Context, id uuid.UUID, path, via string) (*ComputerAudioStatus, error) {
	if id == uuid.Nil {
		return nil, errors.New("computer audio request is invalid")
	}
	if err := ValidateComputerPath(path); err != nil {
		return nil, err
	}
	request := ComputerAudioPlayRequest{PathB64: EncodeComputerBytes([]byte(path)), Via: via}
	response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/audio", id), request, uuid.NewString(), computerAudioTimeout)
	return computerAudioAnswer(response, err)
}

// StopComputerAudio stops the clip the computer's microphone is playing, if any.
func (c *Client) StopComputerAudio(ctx context.Context, id uuid.UUID, via string) (*ComputerAudioStatus, error) {
	if id == uuid.Nil {
		return nil, errors.New("computer audio request is invalid")
	}
	response, err := c.doComputerRequestOnce(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/computer-runs/%s/audio?via=%s", id, via), nil, uuid.NewString(), computerAudioTimeout)
	return computerAudioAnswer(response, err)
}

// GetComputerAudio reads what the computer's microphone is playing.
func (c *Client) GetComputerAudio(ctx context.Context, id uuid.UUID) (*ComputerAudioStatus, error) {
	if id == uuid.Nil {
		return nil, errors.New("computer audio request is invalid")
	}
	response, err := c.doComputerRequestOnce(ctx, http.MethodGet, fmt.Sprintf("/api/v1/computer-runs/%s/audio", id), nil, uuid.NewString(), computerAudioTimeout)
	return computerAudioAnswer(response, err)
}

func computerAudioAnswer(response *http.Response, requestErr error) (*ComputerAudioStatus, error) {
	body, err := readComputerBody(response, requestErr)
	if err != nil {
		return nil, unsupportedComputerRoute(err, "audio")
	}
	var status ComputerAudioStatus
	if response.StatusCode != http.StatusOK || decodeComputerJSON(body, &status, "state") != nil || !validComputerAudioStatus(status) {
		return nil, errComputerResponse
	}
	return &status, nil
}

func validComputerAudioStatus(status ComputerAudioStatus) bool {
	bounded := func(seconds *float64) bool {
		return seconds == nil || *seconds >= 0 && *seconds <= ComputerAudioMaxSeconds
	}
	switch status.State {
	case "playing":
		return status.Reason == nil && status.Ended == nil && status.DurationSeconds != nil && bounded(status.DurationSeconds) && bounded(status.ElapsedSeconds)
	case "idle":
		return status.Reason == nil && (status.Ended == nil || *status.Ended == "played" || *status.Ended == "stopped")
	case "failed":
		return status.Reason != nil
	}
	return false
}
