package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/spf13/cobra"
)

var deviceSetCameraFeedCmd = newDeviceSetCameraFeedCommand()

func newDeviceSetCameraFeedCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set-camera-feed [file]",
		Short: "Play an image or looping video as an iOS simulator's camera",
		Long: `Play an image or a looping video as the camera of an iOS simulator session.
Apps that use AVFoundation or UIImagePickerController see it as a live camera:
preview, video frames, photo capture and QR or barcode scanning.

Accepts .jpg, .jpeg, .png, .mp4, .mov and .m4v files up to 500 MiB. A file over
25 MiB is uploaded to Revyl storage and fetched by the session's worker, which
needs an up-to-date worker. Videos loop and are cut to their first 30 seconds. A running app sees the new feed at
once; an app that already decided there was no camera sees it after it
reopens its camera view or relaunches. --clear removes the feed.`,
		Example: `  revyl device set-camera-feed receipt.jpg
  revyl device set-camera-feed scan.mp4 -s 0 --json
  revyl device set-camera-feed --clear`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			clearFeed, _ := cmd.Flags().GetBool("clear")
			if clearFeed == (len(args) == 1) {
				return fmt.Errorf("pass an image or video file, or --clear")
			}
			mgr, err := getDeviceSessionMgr(cmd)
			if err != nil {
				return err
			}
			session, err := resolveSessionTarget(cmd, mgr)
			if err != nil {
				return err
			}
			var resp *api.DeviceCameraFeedResponse
			transport := ""
			if clearFeed {
				resp, err = mgr.ClearCameraFeedOnSession(cmd.Context(), session)
			} else {
				if info, statErr := os.Stat(args[0]); statErr == nil {
					transport = devicesession.CameraFeedTransport(info.Size())
				}
				resp, err = mgr.SetCameraFeedOnSession(cmd.Context(), session, args[0])
			}
			switch {
			case errors.Is(err, devicesession.ErrCameraFeedUnsupported):
				analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "device_camera_feed", DomainStatus: "unsupported_worker"})
			case errors.Is(err, devicesession.ErrCameraFeedLargeUnsupported):
				analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "device_camera_feed", DomainStatus: "upload_unsupported_worker", Properties: map[string]interface{}{"transport": transport}})
			}
			if err != nil {
				return err
			}
			status := "cleared"
			if !clearFeed {
				status = "set_" + resp.Kind
			}
			properties := map[string]interface{}{"applied_to_running_app": resp.AppliedToRunningApp, "truncated": resp.Truncated}
			if transport != "" {
				properties["transport"] = transport
			}
			analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
				Domain:       "device_camera_feed",
				DomainStatus: status,
				Properties:   properties,
			})
			jsonOrPrint(cmd, resp, cameraFeedSummary(resp))
			return nil
		},
	}
	cmd.Flags().Bool("clear", false, "Remove the camera feed; apps see no camera again")
	cmd.Flags().Bool("json", false, "Output as JSON")
	registerSessionTargetFlags(cmd)
	return cmd
}

func cameraFeedSummary(resp *api.DeviceCameraFeedResponse) string {
	when := "it applies when the app next opens its camera or launches"
	if resp.AppliedToRunningApp {
		when = "the running app sees it now"
	}
	if resp.Action == "clear_camera_feed" {
		return "Camera feed cleared"
	}
	summary := fmt.Sprintf("Camera feed set (%s", resp.Kind)
	if resp.Width != nil && resp.Height != nil {
		summary += fmt.Sprintf(", %dx%d", *resp.Width, *resp.Height)
	}
	if resp.Kind == "video" && resp.FrameCount != nil && resp.DurationSeconds != nil {
		summary += fmt.Sprintf(", %d frames looping every %.1fs", *resp.FrameCount, *resp.DurationSeconds)
	}
	summary += "); " + when
	if resp.Truncated {
		summary += "; the video was cut to its first 30 seconds"
	}
	return summary
}

func init() {
	deviceCmd.AddCommand(deviceSetCameraFeedCmd)
}
