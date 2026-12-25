package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/sessionprofile"
	"github.com/revyl/cli/internal/ui"
	"github.com/spf13/cobra"
)

var deviceA11yCmd = &cobra.Command{
	Use:   "a11y",
	Short: "Read, change or reset accessibility settings on a running simulator, emulator or Chrome web session",
	Long: `Read, change or reset a running session's accessibility settings without
opening the Settings app.

Text size and appearance work on iOS simulators and Android emulators. Increase
contrast is Increase Contrast on iOS and high contrast text on Android. Bold
text (Android 12, API 31, or later), reduce motion and display size are Android
settings; an iOS simulator refuses them because simctl has no option for them.

A Chrome web session takes appearance, reduce motion, browser zoom from 100 to
400 percent and a viewport size, such as a 320 CSS pixel wide viewport for the
WCAG reflow check. Safari web sessions refuse them.`,
}

var deviceA11ySetCmd = &cobra.Command{
	Use:   "set",
	Short: "Change accessibility settings on a running simulator, emulator or Chrome web session",
	Long: `Change one or more accessibility settings; the ones you do not name stay as
they are. Pass a boolean setting as --bold-text to turn it on or --bold-text=false
to turn it off.

--font-size takes an iOS content size code (xs, s, m, l, xl, xxl, xxxl, ax-m to
ax-xxxl; l is the default) or an Android scale from 0.5 to 2.0 (1.0 is the
default, 2.0 is exactly 200% and the largest). No iOS code is exactly 200%: ax-l
puts body text at about 194% of the default and ax-xl at about 235%. For a 200% text-size check, use 2.0 on Android; on iOS ax-xl is the first code at or above 200% for body text, and ax-l is just under.

--display-size takes one of Android's own display size steps: small, default,
large or largest. Display size scales everything on screen, not only text, and
which steps exist depends on the screen.

--zoom and --viewport are Chrome web session settings. --zoom takes a browser
zoom from 100 to 400 percent; the page lays out at the viewport divided by the
zoom, so 400% on a 1280 pixel wide viewport lays out at 320 CSS pixels.
--viewport resizes the session's viewport to WIDTHxHEIGHT, or to WIDTH with the
current height, so --viewport 320 is the WCAG 1.4.10 reflow width. Both apply in
one step, and a combination that would lay the page out under 320 CSS pixels
is refused without changing anything.

The CLI looks up the session first, then refuses any setting its platform
cannot apply before it contacts the device.`,
	Example: `  revyl device a11y set --font-size 2.0 --bold-text --display-size largest --session-id <android-session-id>
  revyl device a11y set --reduce-motion=false --display-size default -s 0
  revyl device a11y set --font-size ax-xxxl --appearance dark --increase-contrast --session-id <ios-session-id> --json
  revyl device a11y set --appearance dark --reduce-motion --zoom 200 --session-id <web-session-id>
  revyl device a11y set --viewport 320 --zoom 100 --session-id <web-session-id>
  revyl device a11y set --viewport 1280x800 --zoom 400 --session-id <web-session-id>`,
	Args: cobra.NoArgs,
	RunE: runDeviceA11ySet,
}

var deviceA11yGetCmd = &cobra.Command{
	Use:   "get",
	Short: "Read the accessibility settings a running simulator, emulator or Chrome web session holds now",
	Long: `Read the settings back from the device itself. A setting the platform does
not have, such as bold text on an iOS simulator, is null in --json output.

A Chrome web session reports the settings Revyl applied: appearance (null when
the browser default), reduce_motion, zoom_percent and the viewport before zoom.`,
	Example: `  revyl device a11y get --session-id <session-id> --json
  revyl device a11y get -s 0`,
	Args: cobra.NoArgs,
	RunE: runDeviceA11yGet,
}

var deviceA11yResetCmd = &cobra.Command{
	Use:   "reset",
	Short: "Return text size, appearance and every accessibility setting to the defaults",
	Long: `Return text size, appearance and every accessibility setting to the defaults.
A Chrome web session also returns to the viewport it started with.`,
	Example: `  revyl device a11y reset --session-id <session-id>
  revyl device a11y reset -s 0 --json`,
	Args: cobra.NoArgs,
	RunE: runDeviceA11yReset,
}

type deviceA11ySetOutput struct {
	Status           string  `json:"status"`
	FontSize         *string `json:"font_size,omitempty"`
	Appearance       *string `json:"appearance,omitempty"`
	BoldText         *bool   `json:"bold_text,omitempty"`
	ReduceMotion     *bool   `json:"reduce_motion,omitempty"`
	DisplaySize      *string `json:"display_size,omitempty"`
	IncreaseContrast *bool   `json:"increase_contrast,omitempty"`
	ZoomPercent      *int    `json:"zoom_percent,omitempty"`
	Viewport         *string `json:"viewport,omitempty"`
}

func changedBoolFlag(cmd *cobra.Command, name string) *bool {
	if !cmd.Flags().Changed(name) {
		return nil
	}
	value, _ := cmd.Flags().GetBool(name)
	return &value
}

func runDeviceA11ySet(cmd *cobra.Command, _ []string) error {
	output := deviceA11ySetOutput{
		Status:           "set",
		BoldText:         changedBoolFlag(cmd, "bold-text"),
		ReduceMotion:     changedBoolFlag(cmd, "reduce-motion"),
		IncreaseContrast: changedBoolFlag(cmd, "increase-contrast"),
	}
	if cmd.Flags().Changed("zoom") {
		raw, _ := cmd.Flags().GetInt("zoom")
		zoom, err := api.ParseWebZoomPercent(raw)
		if err != nil {
			return err
		}
		output.ZoomPercent = &zoom
	}
	var viewport *api.DeviceWebViewport
	if cmd.Flags().Changed("viewport") {
		raw, _ := cmd.Flags().GetString("viewport")
		parsed, err := parseWebViewport(raw)
		if err != nil {
			return err
		}
		viewport = parsed
		size := formatWebViewport(*parsed)
		output.Viewport = &size
	}
	if cmd.Flags().Changed("font-size") {
		raw, _ := cmd.Flags().GetString("font-size")
		fontSize, err := api.ParseDeviceFontSize(raw, "")
		if err != nil {
			return err
		}
		output.FontSize = &fontSize
	}
	if cmd.Flags().Changed("appearance") {
		raw, _ := cmd.Flags().GetString("appearance")
		appearance, err := api.ParseDeviceAppearance(raw)
		if err != nil {
			return err
		}
		output.Appearance = &appearance
	}
	if cmd.Flags().Changed("display-size") {
		raw, _ := cmd.Flags().GetString("display-size")
		displaySize, err := api.ParseDeviceDisplaySize(raw)
		if err != nil {
			return err
		}
		output.DisplaySize = &displaySize
	}
	accessibility := api.DeviceAccessibilitySettingsRequest{
		BoldText:         output.BoldText,
		ReduceMotion:     output.ReduceMotion,
		IncreaseContrast: output.IncreaseContrast,
	}
	if output.DisplaySize != nil {
		accessibility.DisplaySize = *output.DisplaySize
	}
	setsAccessibility := accessibility.BoldText != nil || accessibility.ReduceMotion != nil || accessibility.DisplaySize != "" || accessibility.IncreaseContrast != nil
	if output.FontSize == nil && output.Appearance == nil && !setsAccessibility && output.ZoomPercent == nil && viewport == nil {
		return fmt.Errorf("name at least one setting to change: --font-size, --appearance, --bold-text, --reduce-motion, --display-size, --increase-contrast, --zoom or --viewport")
	}

	mgr, session, err := resolveDeviceA11ySession(cmd)
	if err != nil {
		return err
	}
	if isWebA11ySession(session) {
		return setWebA11ySettings(cmd, mgr, session, output, viewport)
	}
	for _, name := range []string{"zoom", "viewport"} {
		if cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s is a Chrome web session setting; it is not available on platform %s", name, session.Platform)
		}
	}
	if output.FontSize != nil {
		if _, err := api.ParseDeviceFontSize(*output.FontSize, session.Platform); err != nil {
			return err
		}
	}
	if err := api.CheckDeviceAccessibilitySettingsPlatform(session.Platform, accessibility.BoldText != nil, accessibility.ReduceMotion != nil, accessibility.DisplaySize); err != nil {
		return err
	}

	var applied, failures []string
	apply := func(label, action string, request any) {
		body, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/"+action, request)
		if err == nil {
			err = devicesession.EnsureWorkerActionSucceeded(body, action)
		}
		if err != nil {
			failures = append(failures, fmt.Sprintf("setting %s failed: %v", label, explainDeviceA11yWorkerError(err)))
			return
		}
		applied = append(applied, label)
	}
	if output.FontSize != nil {
		apply("the font size", "set_font_size", api.DeviceSetFontSizeRequest{Scale: *output.FontSize})
	}
	if output.Appearance != nil {
		apply("the appearance", "set_appearance", api.DeviceSetAppearanceRequest{Appearance: *output.Appearance})
	}
	if setsAccessibility {
		apply("the accessibility settings", "set_accessibility_settings", accessibility)
	}
	if len(failures) > 0 {
		failed := strings.Join(failures, ", and ")
		if len(applied) > 0 {
			return fmt.Errorf("set %s, but %s", strings.Join(applied, " and "), failed)
		}
		return errors.New(failed)
	}
	jsonOrPrint(cmd, output, "Accessibility settings set: "+describeDeviceA11ySet(output))
	return nil
}

func describeDeviceA11ySet(output deviceA11ySetOutput) string {
	onOff := func(value bool) string {
		if value {
			return "on"
		}
		return "off"
	}
	var parts []string
	if output.FontSize != nil {
		parts = append(parts, "font size "+*output.FontSize)
	}
	if output.Appearance != nil {
		parts = append(parts, "appearance "+*output.Appearance)
	}
	if output.BoldText != nil {
		parts = append(parts, "bold text "+onOff(*output.BoldText))
	}
	if output.ReduceMotion != nil {
		parts = append(parts, "reduce motion "+onOff(*output.ReduceMotion))
	}
	if output.DisplaySize != nil {
		parts = append(parts, "display size "+*output.DisplaySize)
	}
	if output.IncreaseContrast != nil {
		parts = append(parts, "increase contrast "+onOff(*output.IncreaseContrast))
	}
	if output.ZoomPercent != nil {
		parts = append(parts, fmt.Sprintf("zoom %d%%", *output.ZoomPercent))
	}
	if output.Viewport != nil {
		parts = append(parts, "viewport "+*output.Viewport)
	}
	return strings.Join(parts, ", ")
}

func isWebA11ySession(session *devicesession.DeviceSession) bool {
	return strings.EqualFold(session.Platform, "web")
}

func setWebA11ySettings(cmd *cobra.Command, mgr *devicesession.DeviceSessionManager, session *devicesession.DeviceSession, output deviceA11ySetOutput, viewport *api.DeviceWebViewport) error {
	for _, name := range []string{"font-size", "bold-text", "display-size", "increase-contrast"} {
		if cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s is not available on a web session; a Chrome web session takes --appearance, --reduce-motion, --zoom and --viewport", name)
		}
	}
	if err := requireWebA11yBackend(cmd, mgr); err != nil {
		return err
	}
	change := api.WebAccessibilityChange{Appearance: output.Appearance, ReduceMotion: output.ReduceMotion, ZoomPercent: output.ZoomPercent, Viewport: viewport}
	if _, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/set_accessibility_settings", change); err != nil {
		return fmt.Errorf("setting the accessibility settings failed: %w", explainDeviceA11yWorkerError(err))
	}
	jsonOrPrint(cmd, output, "Accessibility settings set: "+describeDeviceA11ySet(output))
	return nil
}

func requireWebA11yBackend(cmd *cobra.Command, mgr *devicesession.DeviceSessionManager) error {
	return sessionprofile.RequireBackendCapability(cmd.Context(), mgr.APIClient(), devicesession.BackendCapabilityWebAccessibilitySettings, "revyl device a11y on platform web")
}

func runDeviceA11yGet(cmd *cobra.Command, _ []string) error {
	mgr, session, err := resolveDeviceA11ySession(cmd)
	if err != nil {
		return err
	}
	if isWebA11ySession(session) {
		if err := requireWebA11yBackend(cmd, mgr); err != nil {
			return err
		}
	}
	body, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/accessibility_settings", nil)
	if err != nil {
		return fmt.Errorf("reading the accessibility settings failed: %w", explainDeviceA11yWorkerError(err))
	}
	if isWebA11ySession(session) {
		var settings api.WebAccessibilityState
		if err := json.Unmarshal(body, &settings); err != nil {
			return fmt.Errorf("failed to parse the web session's accessibility settings: %w", err)
		}
		if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
			jsonOrPrint(cmd, settings, "")
			return nil
		}
		fmt.Println(ui.CleanTerminalText(describeWebA11ySettings(settings)))
		return nil
	}
	var settings api.DeviceAccessibilitySettings
	if err := json.Unmarshal(body, &settings); err != nil {
		return fmt.Errorf("failed to parse the worker's accessibility settings: %w", err)
	}
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		jsonOrPrint(cmd, settings, "")
		return nil
	}
	fmt.Println(ui.CleanTerminalText(describeDeviceA11ySettings(settings)))
	return nil
}

func describeDeviceA11ySettings(settings api.DeviceAccessibilitySettings) string {
	optionalBool := func(value *bool) string {
		switch {
		case value == nil:
			return "not available"
		case *value:
			return "on"
		default:
			return "off"
		}
	}
	onOff := func(value bool) string { return optionalBool(&value) }
	displaySize := "not available"
	if settings.DisplaySize != nil {
		displaySize = *settings.DisplaySize
	} else if settings.DisplayDensityDPI != nil {
		displaySize = "custom"
	}
	if settings.DisplayDensityDPI != nil {
		displaySize = fmt.Sprintf("%s (%d dpi)", displaySize, *settings.DisplayDensityDPI)
	}
	return strings.Join([]string{
		"Font size:         " + settings.FontSize,
		"Appearance:        " + settings.Appearance,
		"Bold text:         " + optionalBool(settings.BoldText),
		"Reduce motion:     " + optionalBool(settings.ReduceMotion),
		"Display size:      " + displaySize,
		"Increase contrast: " + onOff(settings.IncreaseContrast),
	}, "\n")
}

func describeWebA11ySettings(settings api.WebAccessibilityState) string {
	appearance := "browser default"
	if settings.Appearance != nil {
		appearance = *settings.Appearance
	}
	reduceMotion := "off"
	if settings.ReduceMotion {
		reduceMotion = "on"
	}
	return strings.Join([]string{
		"Appearance:    " + appearance,
		"Reduce motion: " + reduceMotion,
		fmt.Sprintf("Zoom:          %d%%", settings.ZoomPercent),
		"Viewport:      " + formatWebViewport(settings.Viewport),
	}, "\n")
}

func runDeviceA11yReset(cmd *cobra.Command, _ []string) error {
	mgr, session, err := resolveDeviceA11ySession(cmd)
	if err != nil {
		return err
	}
	const action = "reset_accessibility_settings"
	if isWebA11ySession(session) {
		if err := requireWebA11yBackend(cmd, mgr); err != nil {
			return err
		}
	}
	body, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/"+action, struct{}{})
	if err == nil && !isWebA11ySession(session) {
		err = devicesession.EnsureWorkerActionSucceeded(body, action)
	}
	if err != nil {
		return fmt.Errorf("resetting the accessibility settings failed: %w", explainDeviceA11yWorkerError(err))
	}
	jsonOrPrint(cmd, struct {
		Status string `json:"status"`
	}{Status: "reset"}, "Accessibility settings reset to the defaults")
	return nil
}

func resolveDeviceA11ySession(cmd *cobra.Command) (*devicesession.DeviceSessionManager, *devicesession.DeviceSession, error) {
	mgr, err := getDeviceSessionMgr(cmd)
	if err != nil {
		return nil, nil, err
	}
	session, err := resolveSessionTarget(cmd, mgr)
	if err != nil {
		return nil, nil, err
	}
	if platform := strings.ToLower(session.Platform); platform != "ios" && platform != "android" && platform != "web" {
		return nil, nil, fmt.Errorf("revyl device a11y is not available on platform %s; it needs an iOS simulator, Android emulator or Chrome web session", session.Platform)
	}
	return mgr, session, nil
}

func explainDeviceA11yWorkerError(err error) error {
	var workerErr *devicesession.WorkerHTTPError
	if !errors.As(err, &workerErr) {
		return err
	}
	switch {
	case workerErr.StatusCode == http.StatusNotFound && strings.Contains(workerErr.Body, `"detail":"Not Found"`):
		return fmt.Errorf("this session's device worker predates accessibility settings; start a new session to use revyl device a11y")
	case workerErr.StatusCode == http.StatusNotFound && workerErr.Code == "invalid_request":
		return fmt.Errorf("this web session's browser worker predates accessibility settings; start a new web session to use revyl device a11y")
	case workerErr.StatusCode == http.StatusBadRequest && workerErr.Code == "invalid_action":
		return fmt.Errorf("the zoom does not fit this web session's viewport: the page must stay at least 320 CSS pixels wide; use a lower --zoom or a wider --viewport")
	case workerErr.StatusCode == http.StatusNotImplemented && workerErr.Code == "not_available_on_platform" && strings.Contains(workerErr.Path, "accessibility_settings"):
		return fmt.Errorf("this web session's browser has no accessibility settings; they need Chrome, and Safari web sessions refuse them")
	case workerErr.StatusCode == http.StatusNotImplemented:
		return fmt.Errorf("this device has no accessibility settings to change; they need an iOS simulator or Android emulator, not a physical device")
	}
	return err
}

func init() {
	deviceA11ySetCmd.Flags().String("font-size", "", "Text size: on an iOS simulator a content size code (xs to xxxl, ax-m to ax-xxxl; l is the default, and no code is exactly 200%: ax-l puts body text at about 194% of the default and ax-xl at about 235%), on an Android emulator a scale from 0.5 to 2.0 (1.0 is the default, 2.0 is exactly 200% and the largest). For a 200% text-size check, use 2.0 on Android; on iOS ax-xl is the first code at or above 200% for body text, and ax-l is just under")
	deviceA11ySetCmd.Flags().String("appearance", "", "Appearance: light or dark")
	deviceA11ySetCmd.Flags().Int("zoom", 100, "Chrome web session browser zoom, from 100 to 400 percent")
	deviceA11ySetCmd.Flags().String("viewport", "", "Chrome web session viewport WIDTH or WIDTHxHEIGHT (width 320–3840, height 240–2160); a bare width such as 320, the WCAG reflow width, keeps the current height")
	deviceA11ySetCmd.Flags().Bool("bold-text", false, "Bold text on, or off with --bold-text=false (Android 12, API 31, or later)")
	deviceA11ySetCmd.Flags().Bool("reduce-motion", false, "Remove animations on, or off with --reduce-motion=false (Android, or prefers-reduced-motion on a Chrome web session)")
	deviceA11ySetCmd.Flags().String("display-size", "", "Android display size: small, default, large or largest")
	deviceA11ySetCmd.Flags().Bool("increase-contrast", false, "Increase Contrast on iOS or high contrast text on Android; off with --increase-contrast=false")
	for _, cmd := range []*cobra.Command{deviceA11ySetCmd, deviceA11yGetCmd, deviceA11yResetCmd} {
		cmd.Flags().Bool("json", false, "Output as JSON")
		registerSessionTargetFlags(cmd)
		deviceA11yCmd.AddCommand(cmd)
	}
	deviceCmd.AddCommand(deviceA11yCmd)
}
