package main

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
)

// computerAudioResult is the stable output of revyl computer audio: playing,
// played or stopped (how the clip ended while the command waited), idle (with
// the last clip and how it ended) or failed.
type computerAudioResult struct {
	ComputerSessionID string   `json:"computer_session_id"`
	State             string   `json:"state"`
	Reason            string   `json:"reason,omitempty"`
	ClipID            string   `json:"clip_id,omitempty"`
	Ended             string   `json:"ended,omitempty"`
	DurationSeconds   *float64 `json:"duration_seconds,omitempty"`
	ElapsedSeconds    *float64 `json:"elapsed_seconds,omitempty"`
	RemotePath        string   `json:"remote_path,omitempty"`
}

const computerAudioUploadDir = ".revyl-audio"

var computerAudioReasons = map[string]string{
	"file_not_found":         "nothing exists at that path in the computer's workspace",
	"unreadable_audio":       "the file is not audio the computer can decode (WAV, AIFF, CAF, MP3, M4A, AAC, FLAC, or the audio track of an MP4 or MOV)",
	"audio_too_long":         fmt.Sprintf("the clip is longer than %d seconds", api.ComputerAudioMaxSeconds),
	"microphone_unavailable": "this computer has no Revyl Microphone; computers started from an older image do not",
}

func newComputerAudioCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "audio",
		Short: "Play an audio file into a Mac computer's microphone",
		Long: `Play an audio file into a Mac computer's microphone, Revyl Microphone, the
guest's default input, so an app recording from it hears the clip as if
someone spoke. A clip plays once, in real time, and replaces any clip still
playing; between clips the microphone records silence. The recording app
needs Microphone access, as with any microphone.`,
		RunE: computerHelp,
	}
	play := &cobra.Command{
		Use:   "play C1 FILE",
		Short: "Play a local audio file into the computer's microphone",
		Long: fmt.Sprintf(`Upload a local audio file to %s/ in the computer's workspace and play it
into the computer's microphone, then wait until the clip has played. FILE may
be WAV, AIFF, CAF, MP3, M4A, AAC, FLAC, or the audio track of an MP4 or MOV, of
at most %d seconds. --in-guest plays a file already in the computer's
workspace instead. --no-wait returns as soon as the clip starts.

played means the whole clip went into the microphone, not that an app heard
it; check the app afterwards. stopped means a stop or a newer clip cut it
short, and failed that it did not start; both exit non-zero.`, computerAudioUploadDir, api.ComputerAudioMaxSeconds),
		Example: `  revyl computer audio play C1 ./prompt.wav
  revyl computer audio play C1 recordings/hello.m4a --in-guest --no-wait`,
		Args: cobra.ExactArgs(2),
	}
	play.Flags().Bool("in-guest", false, "FILE is a path relative to the computer's workspace, not a local file")
	play.Flags().Bool("no-wait", false, "Return once the clip starts instead of when it has played")
	play.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			id, err := resolveComputerID(cmd, invocation, args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = id.String()
			inGuest, _ := cmd.Flags().GetBool("in-guest")
			noWait, _ := cmd.Flags().GetBool("no-wait")
			remotePath := args[1]
			if !inGuest {
				remotePath = computerAudioUploadDir + "/" + uuid.NewString() + "/" + filepath.Base(args[1])
			}
			if err := api.ValidateComputerPath(remotePath); err != nil {
				return nil, err
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			if !inGuest {
				transfer, err := uploadComputerFile(cmd.Context(), client, id, args[1], remotePath, false)
				if err != nil || transfer.State != string(api.ComputerFileTransferStateSucceeded) {
					return transfer, err
				}
			}
			status, err := client.PlayComputerAudio(cmd.Context(), id, remotePath, "cli")
			if err != nil {
				return nil, err
			}
			result := computerAudioOutput(id, status)
			result.RemotePath = remotePath
			if !noWait && status.State == "playing" && status.ClipID != nil {
				ended, err := waitForComputerAudioClip(cmd.Context(), client, id, status)
				if err != nil {
					return nil, err
				}
				result.State, result.ElapsedSeconds = ended, nil
			}
			return result, nil
		})
	}
	stop := &cobra.Command{
		Use:   "stop C1",
		Short: "Stop the clip the computer's microphone is playing",
		Args:  cobra.ExactArgs(1),
	}
	stop.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerAudioRequest(cmd, args[0], func(ctx context.Context, client *api.Client, id uuid.UUID) (*api.ComputerAudioStatus, error) {
			return client.StopComputerAudio(ctx, id, "cli")
		})
	}
	status := &cobra.Command{
		Use:   "status C1",
		Short: "Show what the computer's microphone is playing",
		Args:  cobra.ExactArgs(1),
	}
	status.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerAudioRequest(cmd, args[0], func(ctx context.Context, client *api.Client, id uuid.UUID) (*api.ComputerAudioStatus, error) {
			return client.GetComputerAudio(ctx, id)
		})
	}
	command.AddCommand(play, stop, status)
	return command
}

func runComputerAudioRequest(cmd *cobra.Command, computer string, call func(context.Context, *api.Client, uuid.UUID) (*api.ComputerAudioStatus, error)) error {
	return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
		id, err := resolveComputerID(cmd, invocation, computer)
		if err != nil {
			return nil, err
		}
		invocation.ComputerSessionID = id.String()
		client, err := computerClient(cmd)
		if err != nil {
			return nil, err
		}
		status, err := call(cmd.Context(), client, id)
		if err != nil {
			return nil, err
		}
		return computerAudioOutput(id, status), nil
	})
}

// waitForComputerAudioClip sleeps for what is left of the clip, then reads the
// microphone until that clip has ended, and answers how: played when all of
// it went into the microphone, stopped when a stop or a newer clip cut it
// short.
func waitForComputerAudioClip(ctx context.Context, client *api.Client, id uuid.UUID, status *api.ComputerAudioStatus) (string, error) {
	clipID := *status.ClipID
	for {
		remaining := *status.DurationSeconds
		if status.ElapsedSeconds != nil {
			remaining -= *status.ElapsedSeconds
		}
		timer := time.NewTimer(time.Duration((remaining + 0.3) * float64(time.Second)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
		next, err := client.GetComputerAudio(ctx, id)
		if err != nil {
			return "", err
		}
		sameClip := next.ClipID != nil && *next.ClipID == clipID
		switch {
		case sameClip && next.State == "playing":
			status = next
		case sameClip && next.State == "idle" && next.Ended != nil:
			return *next.Ended, nil
		default:
			return "stopped", nil
		}
	}
}

func computerAudioOutput(id uuid.UUID, status *api.ComputerAudioStatus) *computerAudioResult {
	result := &computerAudioResult{
		ComputerSessionID: id.String(),
		State:             status.State,
		DurationSeconds:   status.DurationSeconds,
		ElapsedSeconds:    status.ElapsedSeconds,
	}
	if status.Reason != nil {
		result.Reason = *status.Reason
	}
	if status.ClipID != nil {
		result.ClipID = *status.ClipID
	}
	if status.Ended != nil {
		result.Ended = *status.Ended
	}
	return result
}

func writeComputerAudio(cmd *cobra.Command, result *computerAudioResult, jsonOutput bool) error {
	if jsonOutput {
		return writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON)
	}
	summary := "audio " + result.State
	if result.Reason != "" {
		summary += " reason=" + result.Reason
	}
	if result.Ended != "" {
		summary += " ended=" + result.Ended
	}
	if result.DurationSeconds != nil {
		summary += fmt.Sprintf(" duration=%.2fs", *result.DurationSeconds)
	}
	if result.ElapsedSeconds != nil {
		summary += fmt.Sprintf(" elapsed=%.2fs", *result.ElapsedSeconds)
	}
	if result.RemotePath != "" {
		summary += " path=" + computerPrintable(result.RemotePath)
	}
	fmt.Fprintln(cmd.OutOrStdout(), summary)
	return nil
}
