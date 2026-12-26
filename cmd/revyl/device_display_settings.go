package main

import (
	"fmt"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/spf13/cobra"
)

var deviceSetFontSizeCmd = &cobra.Command{
	Use:   "set-font-size <size-code|scale>",
	Short: "Set the text size of a running iOS simulator or Android emulator",
	Long: `Set the system text size without opening the Settings app.

On iOS pass a content size code: xs, s, m, l, xl, xxl, xxxl, ax-m, ax-l, ax-xl,
ax-xxl or ax-xxxl, where l is the default size and ax-xxxl the largest. No iOS
code is exactly 200%: ax-l puts body text at about 194% of the default and
ax-xl at about 235%. On Android pass a scale from 0.5 to 2.0, where 1.0 is the
default size and 2.0 is exactly 200% and the largest. For a 200% text-size check, use 2.0 on Android; on iOS ax-xl is the first code at or above 200% for body text, and ax-l is just under.
Each platform refuses the other's form.`,
	Example: `  revyl device set-font-size ax-xxxl --session-id <ios-session-id> --json
  revyl device set-font-size 1.3 --session-id <android-session-id>`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		fontSize, err := api.ParseDeviceFontSize(args[0], "")
		if err != nil {
			return err
		}
		if err := applyDeviceDisplaySetting(cmd, "set_font_size", func(platform string) (any, error) {
			_, err := api.ParseDeviceFontSize(fontSize, platform)
			return api.DeviceSetFontSizeRequest{Scale: fontSize}, err
		}); err != nil {
			return err
		}
		jsonOrPrint(cmd, struct {
			FontSize string `json:"font_size"`
			Status   string `json:"status"`
		}{FontSize: fontSize, Status: "set"}, fmt.Sprintf("Font size set to %s", fontSize))
		return nil
	},
}

var deviceSetAppearanceCmd = &cobra.Command{
	Use:   "set-appearance <light|dark>",
	Short: "Switch a running iOS simulator or Android emulator between light and dark appearance",
	Example: `  revyl device set-appearance dark -s 0
  revyl device set-appearance light --session-id <session-id> --json`,
	Args:      cobra.ExactArgs(1),
	ValidArgs: []string{"light", "dark"},
	RunE: func(cmd *cobra.Command, args []string) error {
		appearance, err := api.ParseDeviceAppearance(args[0])
		if err != nil {
			return err
		}
		if err := applyDeviceDisplaySetting(cmd, "set_appearance", func(string) (any, error) {
			return api.DeviceSetAppearanceRequest{Appearance: appearance}, nil
		}); err != nil {
			return err
		}
		jsonOrPrint(cmd, struct {
			Appearance string `json:"appearance"`
			Status     string `json:"status"`
		}{Appearance: appearance, Status: "set"}, fmt.Sprintf("Appearance set to %s", appearance))
		return nil
	},
}

var deviceSetOrientationCmd = &cobra.Command{
	Use:   "set-orientation <portrait|landscape>",
	Short: "Rotate a running iOS or Android device without restarting the session",
	Long: `Rotate the device in a running session. The session, app and app state stay
as they are. On iOS the screen size changes, so take a new screenshot before you
tap by coordinates. Android points stay those of the upright screen, so on a
turned Android screen tap by --target instead.

An iOS device rotates to portrait or landscape. An Android device that supports
exact rotation also takes landscape_left, landscape_right and upside_down;
others refuse them.

On an iPhone Duo the orientation is the device's own: unfolded in portrait, the
inner display is wider than it is tall, and landscape stands it upright.`,
	Example: `  revyl device set-orientation landscape -s 0
  revyl device set-orientation portrait --session-id <session-id> --json`,
	Args:      cobra.ExactArgs(1),
	ValidArgs: api.DeviceOrientations,
	RunE: func(cmd *cobra.Command, args []string) error {
		orientation, err := api.ParseDeviceOrientation(args[0], "")
		if err != nil {
			return err
		}
		if err := applyDeviceDisplaySetting(cmd, "set_orientation", func(platform string) (any, error) {
			_, err := api.ParseDeviceOrientation(orientation, platform)
			return api.DeviceSetOrientationRequest{Orientation: orientation}, err
		}); err != nil {
			return err
		}
		jsonOrPrint(cmd, struct {
			Orientation string `json:"orientation"`
			Status      string `json:"status"`
		}{Orientation: orientation, Status: "set"}, fmt.Sprintf("Orientation set to %s", orientation))
		return nil
	},
}

func applyDeviceDisplaySetting(cmd *cobra.Command, action string, requestFor func(platform string) (any, error)) error {
	mgr, err := getDeviceSessionMgr(cmd)
	if err != nil {
		return err
	}
	session, err := resolveSessionTarget(cmd, mgr)
	if err != nil {
		return err
	}
	request, err := requestFor(session.Platform)
	if err != nil {
		return err
	}
	body, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/"+action, request)
	if err != nil {
		return err
	}
	return devicesession.EnsureWorkerActionSucceeded(body, action)
}

func init() {
	for _, cmd := range []*cobra.Command{deviceSetFontSizeCmd, deviceSetAppearanceCmd, deviceSetOrientationCmd} {
		cmd.Flags().Bool("json", false, "Output as JSON")
		registerSessionTargetFlags(cmd)
		deviceCmd.AddCommand(cmd)
	}
}
