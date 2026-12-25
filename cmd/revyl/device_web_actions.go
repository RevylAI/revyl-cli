package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/ui"
)

type webActionResult struct {
	Action    string      `json:"action"`
	Success   bool        `json:"success"`
	LatencyMs json.Number `json:"latency_ms,omitempty"`
	Direction string      `json:"direction,omitempty"`
	Amount    int         `json:"amount,omitempty"`
	Bytes     *int        `json:"bytes,omitempty"`
}

const webFileUploadAnalyticsDomain = "web_file_upload"

var deviceScrollCmd = &cobra.Command{
	Use:   "scroll [direction]",
	Short: "Scroll a Web page by pixels, optionally at an element or coordinate",
	Example: `  revyl device scroll down --amount 600
  revyl device scroll up --amount 300 --target "Results list"
  revyl device scroll right --amount 200 --x 400 --y 300`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		direction, _ := cmd.Flags().GetString("direction")
		if len(args) > 0 {
			if cmd.Flags().Changed("direction") {
				return fmt.Errorf("provide direction as an argument or --direction, not both")
			}
			direction = args[0]
		}
		amount, _ := cmd.Flags().GetInt("amount")
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		target, x, y := webActionTarget(cmd)
		response, err := mgr.ScrollOnSession(cmd.Context(), session, direction, amount, target, x, y, "")
		if err != nil {
			return err
		}
		result := buildActionResult("scroll", 0, 0, "", response)
		jsonOrPrint(cmd, webActionResult{Action: "scroll", Success: result.Success, LatencyMs: result.LatencyMs, Direction: direction, Amount: amount}, "Scrolled Web page")
		return nil
	},
}

var deviceSelectCmd = &cobra.Command{
	Use:   "select <option-label>",
	Short: "Choose an option by its exact label in a native Web select element",
	Example: `  revyl device select "Canada" --target "Country"
  revyl device select "Newest" --x 400 --y 300 --json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		target, x, y := webActionTarget(cmd)
		response, err := mgr.SelectOnSession(cmd.Context(), session, args[0], target, x, y, "")
		if err != nil {
			return err
		}
		result := buildActionResult("select", 0, 0, "", response)
		jsonOrPrint(cmd, webActionResult{Action: "select", Success: result.Success, LatencyMs: result.LatencyMs}, "Selected Web option")
		return nil
	},
}

var deviceUploadFileCmd = &cobra.Command{
	Use:   "upload-file",
	Short: "Pick a local file into a Web page's file input",
	Long: `Click the control that opens a Web page's file chooser and hand the chooser one
local file, the way a person picks a file. Target the upload button, its label,
or a visible file input; a hidden input opened by a button is reached through
that button. The file must be a regular file (not a symbolic link) of at most
10 MiB. It travels only to the session's browser and is not stored in the
session report.`,
	Example: `  revyl device upload-file --file ./avatar.png --target "Upload avatar button"
  revyl device upload-file --file ./config.yaml --x 420 --y 310 --json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		path, _ := cmd.Flags().GetString("file")
		mgr, err := getDeviceSessionMgr(cmd)
		if err != nil {
			return err
		}
		session, err := resolveSessionTarget(cmd, mgr)
		if err != nil {
			return err
		}
		target, x, y := webActionTarget(cmd)
		response, size, err := mgr.UploadFileOnSession(cmd.Context(), session, path, target, x, y, "")
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: webFileUploadAnalyticsDomain, DomainStatus: webFileUploadOutcome(err)})
		if err != nil {
			return err
		}
		result := buildActionResult("upload_file", 0, 0, "", response)
		jsonOrPrint(cmd, webActionResult{Action: "upload_file", Success: result.Success, LatencyMs: result.LatencyMs, Bytes: &size}, "Uploaded file to the Web page")
		return nil
	},
}

func webFileUploadOutcome(err error) string {
	if err == nil {
		return "uploaded"
	}
	if errors.Is(err, devicesession.ErrUploadFileTooLarge) {
		return "file_too_large"
	}
	if errors.Is(err, devicesession.ErrUploadFileRejected) {
		return "local_file_rejected"
	}
	var workerErr *devicesession.WorkerHTTPError
	var apiErr *api.APIError
	switch {
	case errors.As(err, &workerErr) && workerErr.Code == "target_not_found":
		return "no_file_chooser"
	case errors.As(err, &workerErr) && workerErr.Code == "not_available_on_platform",
		errors.As(err, &apiErr) && apiErr.Code == "not_available_on_platform":
		return "not_available"
	}
	return "failed"
}

func webActionTarget(cmd *cobra.Command) (string, *int, *int) {
	target, _ := cmd.Flags().GetString("target")
	var x, y *int
	if cmd.Flags().Changed("x") {
		value, _ := cmd.Flags().GetInt("x")
		x = &value
	}
	if cmd.Flags().Changed("y") {
		value, _ := cmd.Flags().GetInt("y")
		y = &value
	}
	return target, x, y
}

type webTabsResult struct {
	ActiveTabID string           `json:"active_tab_id,omitempty"`
	Tabs        []api.RuntimeTab `json:"tabs"`
}

type webTabActionResult struct {
	Action      string           `json:"action"`
	Success     bool             `json:"success"`
	LatencyMs   json.Number      `json:"latency_ms,omitempty"`
	TabID       string           `json:"tab_id,omitempty"`
	ActiveTabID string           `json:"active_tab_id,omitempty"`
	Tabs        []api.RuntimeTab `json:"tabs"`
}

var deviceTabCmd = &cobra.Command{
	Use:   "tab",
	Short: "List, open, switch and close the tabs of a Web session",
	Long: `List, open, switch and close the tabs of a Web session.

Every tab shares the session's cookies and storage. A tab the page opens
itself (window.open, a target="_blank" link) becomes the active tab as soon as
it appears, so the command that opened it usually ends on the new tab. When the
active tab closes, the tab the page opened it from becomes active if it is
still open, otherwise the most recently opened remaining tab. A session holds
at most 5 tabs.`,
	Example: `  revyl device tab list
  revyl device tab open https://example.com/settings
  revyl device tab switch 3F2A
  revyl device tab close 3F2A --json`,
}

var deviceTabListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the session's tabs; the active one is marked",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, session, err := resolveWebTabSession(cmd)
		if err != nil {
			return err
		}
		tabs, err := mgr.TabsOnSession(cmd.Context(), session)
		if err != nil {
			return err
		}
		if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
			jsonOrPrint(cmd, webTabsResult{ActiveTabID: activeTabID(tabs), Tabs: tabs}, "")
			return nil
		}
		printWebTabs(tabs)
		return nil
	},
}

var deviceTabOpenCmd = &cobra.Command{
	Use:   "open [url]",
	Short: "Open a tab, blank or at a URL, and make it active",
	Example: `  revyl device tab open
  revyl device tab open https://example.com/settings
  revyl device tab open /settings`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		url, _ := cmd.Flags().GetString("url")
		if len(args) > 0 {
			if cmd.Flags().Changed("url") {
				return fmt.Errorf("provide the URL as an argument or --url, not both")
			}
			url = args[0]
		}
		mgr, session, err := resolveWebTabSession(cmd)
		if err != nil {
			return err
		}
		before, err := mgr.TabsOnSession(cmd.Context(), session)
		if err != nil {
			return err
		}
		if len(before) >= devicesession.WebTabLimit {
			return fmt.Errorf("this session already has %d tabs, the most it holds; close one first: revyl device tab close <tab-id>", len(before))
		}
		response, err := mgr.OpenTabOnSession(cmd.Context(), session, url)
		if err != nil {
			return err
		}
		return printWebTabAction(cmd, mgr, session, "tab_open", "", response)
	},
}

var deviceTabSwitchCmd = &cobra.Command{
	Use:   "switch <tab-id>",
	Short: "Make a tab active, by its ID or a unique prefix of at least 4 characters",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runWebTabChange(cmd, "tab_switch", args[0])
	},
}

var deviceTabCloseCmd = &cobra.Command{
	Use:   "close <tab-id>",
	Short: "Close a tab, by its ID or a unique prefix; the last tab cannot be closed",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runWebTabChange(cmd, "tab_close", args[0])
	},
}

func resolveWebTabSession(cmd *cobra.Command) (*devicesession.DeviceSessionManager, *devicesession.DeviceSession, error) {
	mgr, err := getDeviceSessionMgr(cmd)
	if err != nil {
		return nil, nil, err
	}
	session, err := resolveSessionTarget(cmd, mgr)
	if err != nil {
		return nil, nil, err
	}
	return mgr, session, nil
}

func runWebTabChange(cmd *cobra.Command, action string, ref string) error {
	mgr, session, err := resolveWebTabSession(cmd)
	if err != nil {
		return err
	}
	tabs, err := mgr.TabsOnSession(cmd.Context(), session)
	if err != nil {
		return err
	}
	tabID, err := devicesession.ResolveTabID(tabs, ref)
	if err != nil {
		return err
	}
	if action == "tab_close" && len(tabs) == 1 {
		return fmt.Errorf("tab %s is the session's only tab; open another before closing it, or stop the session", shortTabID(tabID))
	}
	var response []byte
	if action == "tab_close" {
		response, err = mgr.CloseTabOnSession(cmd.Context(), session, tabID)
	} else {
		response, err = mgr.SwitchTabOnSession(cmd.Context(), session, tabID)
	}
	if err != nil {
		return err
	}
	return printWebTabAction(cmd, mgr, session, action, tabID, response)
}

func printWebTabAction(cmd *cobra.Command, mgr *devicesession.DeviceSessionManager, session *devicesession.DeviceSession, action string, tabID string, response []byte) error {
	result := buildActionResult(action, 0, 0, "", response)
	tabs, err := mgr.TabsOnSession(cmd.Context(), session)
	if err != nil {
		return fmt.Errorf("%s succeeded, but listing the tabs afterwards failed: %w", action, err)
	}
	active := activeTabID(tabs)
	if action == "tab_open" {
		tabID = active
	}
	output := webTabActionResult{Action: action, Success: result.Success, LatencyMs: result.LatencyMs, TabID: tabID, ActiveTabID: active, Tabs: tabs}
	message := map[string]string{
		"tab_open":   "Opened tab %s; it is now active",
		"tab_switch": "Switched to tab %s",
		"tab_close":  "Closed tab %s",
	}[action]
	jsonOrPrint(cmd, output, fmt.Sprintf(message, shortTabID(tabID)))
	if jsonOutput, _ := cmd.Flags().GetBool("json"); !jsonOutput {
		printWebTabs(tabs)
	}
	return nil
}

func activeTabID(tabs []api.RuntimeTab) string {
	for _, tab := range tabs {
		if tab.Active {
			return tab.TabID
		}
	}
	return ""
}

func shortTabID(tabID string) string {
	if len(tabID) > 8 {
		return tabID[:8]
	}
	return tabID
}

func printWebTabs(tabs []api.RuntimeTab) {
	fmt.Printf("%-6s  %-8s  %-32s  %s\n", "ACTIVE", "TAB", "TITLE", "URL")
	for _, tab := range tabs {
		active := ""
		if tab.Active {
			active = "*"
		}
		location := tab.URLOrigin + tab.RoutePattern
		if tab.URLPath != nil {
			location = tab.URLOrigin + *tab.URLPath
		}
		fmt.Printf("%-6s  %-8s  %-32s  %s\n", active, ui.CleanTerminalCell(shortTabID(tab.TabID)), ui.CleanTerminalCell(truncatePrefix(tab.Title, 32)), ui.CleanTerminalCell(truncateLiveRequestURL(location, 96)))
	}
}

func init() {
	for _, cmd := range []*cobra.Command{deviceTabListCmd, deviceTabOpenCmd, deviceTabSwitchCmd, deviceTabCloseCmd} {
		cmd.Flags().Bool("json", false, "Output as JSON")
		registerSessionTargetFlags(cmd)
		deviceTabCmd.AddCommand(cmd)
	}
	deviceTabOpenCmd.Flags().String("url", "", "URL to load in the new tab; a path resolves against the session's app URL")
	deviceCmd.AddCommand(deviceTabCmd)
}

func init() {
	for _, cmd := range []*cobra.Command{deviceScrollCmd, deviceSelectCmd, deviceUploadFileCmd} {
		cmd.Flags().String("target", "", "Element description (grounded); mutually exclusive with --x/--y")
		cmd.Flags().Int("x", 0, "X coordinate in pixels (requires --y)")
		cmd.Flags().Int("y", 0, "Y coordinate in pixels (requires --x)")
		cmd.Flags().Bool("json", false, "Output as JSON")
		registerSessionTargetFlags(cmd)
		deviceCmd.AddCommand(cmd)
	}
	deviceScrollCmd.Flags().String("direction", "", "Scroll direction: up, down, left, right")
	deviceScrollCmd.Flags().Int("amount", 600, "Scroll distance in pixels (1–16384)")
	deviceUploadFileCmd.Flags().String("file", "", "Local regular file to upload, at most 10 MiB")
	_ = deviceUploadFileCmd.MarkFlagRequired("file")
}
