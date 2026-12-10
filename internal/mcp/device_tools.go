package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/billingstatus"
	"github.com/revyl/cli/internal/config"
	startdevice "github.com/revyl/cli/internal/device"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/devicetargets"
	"github.com/revyl/cli/internal/diagnosticsmode"
	"github.com/revyl/cli/internal/sessionprofile"
	"github.com/revyl/cli/internal/ui"
)

func boolPtr(b bool) *bool { return &b }

func (s *Server) syncSessionsBestEffort(ctx context.Context) {
	if s == nil || s.sessionMgr == nil {
		return
	}
	if err := s.sessionMgr.SyncSessions(ctx); err != nil {
		ui.PrintDebug("session sync failed: %v", err)
	}
}

func shouldRetryResolveAfterSync(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "no active device sessions") ||
		strings.Contains(msg, "no session at index")
}

func (s *Server) resolveSessionWithHydration(ctx context.Context, index int) (*devicesession.DeviceSession, error) {
	session, err := s.sessionMgr.ResolveSession(index)
	if err == nil || !shouldRetryResolveAfterSync(err) {
		return session, err
	}
	s.syncSessionsBestEffort(ctx)
	return s.sessionMgr.ResolveSession(index)
}

func (s *Server) resolveToolSession(ctx context.Context, sessionIndex *int, sessionID string, actions ...string) (*devicesession.DeviceSession, error) {
	session, err := s.resolveToolSessionUnchecked(ctx, sessionIndex, sessionID)
	if err != nil {
		return nil, err
	}
	for _, action := range actions {
		if err := devicesession.CheckDeviceActionPlatform(session, action); err != nil {
			return nil, err
		}
	}
	return session, nil
}

func (s *Server) resolveToolSessionUnchecked(ctx context.Context, sessionIndex *int, sessionID string) (*devicesession.DeviceSession, error) {
	s.recordSessionTargetMode(ctx, sessionIndex, sessionID)
	id := strings.TrimSpace(sessionID)
	if id == "" {
		index := -1
		if sessionIndex != nil {
			index = *sessionIndex
		}
		return s.resolveSessionWithHydration(ctx, index)
	}
	if sessionIndex != nil {
		indexed, err := s.resolveSessionWithHydration(ctx, *sessionIndex)
		if err != nil || !strings.EqualFold(indexed.SessionID, id) {
			atIndex := "no live session"
			if err == nil {
				atIndex = fmt.Sprintf("session %q", indexed.SessionID)
			}
			return nil, fmt.Errorf(
				"conflicting session targets: session_id %s and session_index %d name different sessions (session_index %d is %s). Pass session_id alone",
				id, *sessionIndex, *sessionIndex, atIndex,
			)
		}
		return indexed, nil
	}
	if tracked := s.trackedSessionByID(id); tracked != nil {
		return tracked, nil
	}
	session, err := s.sessionMgr.ResolveSessionByID(ctx, id)
	if err != nil {
		return nil, explainSessionIDResolveError(err)
	}
	return session, nil
}

func (s *Server) trackedSessionByID(sessionID string) *devicesession.DeviceSession {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return nil
	}
	for _, session := range s.sessionMgr.ListSessions() {
		if strings.EqualFold(session.SessionID, id) {
			return session
		}
	}
	return nil
}

func explainSessionIDResolveError(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "session not found or not accessible"):
		return fmt.Errorf("%s. Check the session_id, or call list_device_sessions() to see live sessions and their IDs", msg)
	case strings.Contains(msg, "is in terminal state"):
		return fmt.Errorf("%w. Start a new one with start_device_session(), or read its results with get_session_report(session_id=...)", err)
	case strings.Contains(msg, "has no workflow run ID"):
		return fmt.Errorf("%s. Wait a few seconds for the device to finish provisioning, then retry", msg)
	}
	return err
}

func pinnedSessionTarget(session *devicesession.DeviceSession) (*int, string) {
	if session.SessionID != "" {
		return nil, session.SessionID
	}
	index := session.Index
	return &index, ""
}

type pinnedSessionContextKey struct{}

func withPinnedSession(ctx context.Context) context.Context {
	return context.WithValue(ctx, pinnedSessionContextKey{}, true)
}

func (s *Server) recordSessionTargetMode(ctx context.Context, sessionIndex *int, sessionID string) {
	if pinned, _ := ctx.Value(pinnedSessionContextKey{}).(bool); pinned {
		return
	}
	mode, rank := "active", 1
	switch {
	case strings.TrimSpace(sessionID) != "":
		mode, rank = "session_id", 3
	case sessionIndex != nil:
		mode, rank = "session_index", 2
	}
	s.sessionTargetMu.Lock()
	defer s.sessionTargetMu.Unlock()
	if rank <= s.sessionTargetRank {
		return
	}
	s.sessionTargetRank = rank
	analytics.SetCommandCompletion(ctx, analytics.CommandCompletion{Domain: "mcp_session_target", DomainStatus: mode})
}

func (s *Server) registerScreenshotTool() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Meta:        screenshotAppToolMeta(),
		Name:        "screenshot",
		Description: "Capture the current device screen as a PNG image. Returns the image natively for rendering.",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Take Screenshot",
			ReadOnlyHint: true,
		},
	}, s.handleScreenshot)
}

func (s *Server) registerDeviceNavigateTool() {
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_navigate",
		Description: "Open a URL or deep link on the device.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Navigate to URL",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceNavigate)
}

func (s *Server) registerDeviceTools() {
	if s.experimentalComputer {
		s.registerComputerTool()
		s.registerComputerStepTool()
		s.registerComputerReportTool()
	}
	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "start_device_session",
		Meta:        s.workspaceToolMeta(),
		Description: "Provision a cloud-hosted Android, iOS, or Web session. Web takes app_id, url, or both: app_id alone uses its latest URL build; url creates or reuses a URL build on app_id, or without app_id on the organization's Web app named after the URL's host. device_model and os_version pick an Android or iOS device, as revyl device start --device-model does. Returns session_id and viewer_url. Pass session_id to later device tools whenever several sessions may be live. When every device is busy the start waits for one and returns queue_notice. This tool always starts a standalone device, billed on its own; on a Revyl computer, run `revyl device start` there to start one inside it.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Start Device Session",
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleStartDeviceSession)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "stop_device_session",
		Description: "Release a device session and stop billing. Pass session_id to stop that exact session; without it the active session is stopped.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Stop Device Session",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleStopDeviceSession)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_tap",
		Description: "Tap an element by description (grounded) or coordinates (raw). Provide target OR x+y.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Tap Element",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceTap)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_double_tap",
		Description: "Double-tap an element by description (grounded) or coordinates (raw). Provide target OR x+y.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Double Tap Element",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceDoubleTap)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_long_press",
		Description: "Long press an element by description (grounded) or coordinates (raw). Provide target OR x+y.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Long Press Element",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceLongPress)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_type",
		Description: "Type text into an element by description (grounded) or coordinates (raw). Provide target OR x+y, plus text.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Type Text",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceType)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_swipe",
		Description: "Swipe from an element. direction='up' moves finger up (scrolls content down). Provide target OR x+y, plus direction.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Swipe on Device",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceSwipe)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_drag",
		Description: "Drag from one point to another using raw coordinates.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Drag on Device",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceDrag)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_pinch",
		Description: "Pinch/zoom at an element by description (grounded) or coordinates (raw). Provide target OR x+y. Use scale>1 to zoom in, <1 to zoom out.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Pinch/Zoom",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDevicePinch)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_clear_text",
		Description: "Clear text from an input by description (grounded) or coordinates (raw). Provide target OR x+y.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Clear Text",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceClearText)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_wait",
		Description: "Pause for duration_ms before continuing. Useful for explicit UI settle windows.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Wait",
			DestructiveHint: boolPtr(false),
		},
	}, s.handleDeviceWait)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_back",
		Description: "Press the Android back button (returns an error on unsupported platforms).",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Back Button",
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceBack)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_key",
		Description: "Press a key or keyboard shortcut: named keys and Ctrl/Alt/Meta/Shift chords such as Meta+K or Alt+ArrowLeft. Physical iPhones support only ENTER/BACKSPACE.",
		InputSchema: deviceActionInputSchema("key"),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Send Key",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceKey)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_scroll",
		Description: "Scroll a Web session by pixels (default 600). Provide target OR x+y for a scrollable element, or neither for the viewport. Not supported on phones.",
		InputSchema: deviceActionInputSchema("scroll"),
		Annotations: &mcp.ToolAnnotations{Title: "Scroll Web Page", DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	}, s.handleDeviceScroll)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_select",
		Description: "Choose an option by its exact visible label in a native Web select element. Provide target OR x+y. Not supported on phones.",
		InputSchema: deviceActionInputSchema("select"),
		Annotations: &mcp.ToolAnnotations{Title: "Select Web Option", DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	}, s.handleDeviceSelect)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_upload_file",
		Description: "Pick a local file (at most 10 MiB) into a Web page's file input: clicks the target or x+y and hands the file chooser it opens that file. Target the upload button, its label, or a visible file input. The file goes only to the session's browser. Not supported on phones.",
		InputSchema: deviceActionInputSchema("upload_file"),
		Annotations: &mcp.ToolAnnotations{Title: "Upload File to Web Page", DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	}, s.handleDeviceUploadFile)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_tab",
		Description: "List, open, switch or close a Web session's tabs (at most 5; all share the session's cookies and storage). A tab the page opens becomes active as soon as it appears, so the action that opened it usually ends on the new tab. Not supported on phones.",
		InputSchema: deviceTabInputSchema(),
		Annotations: &mcp.ToolAnnotations{Title: "Web Tabs", DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	}, s.handleDeviceTab)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_shake",
		Description: "Trigger a shake gesture on the device.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Shake Device",
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceShake)

	s.registerScreenshotTool()

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "install_app",
		Description: "Install an app on the device. Provide either app_url (direct URL to .apk/.ipa) or build_version_id (from a previous upload_build). Returns the detected bundle_id for use with launch_app.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Install App",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleInstallApp)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_uninstall_app",
		Description: "Uninstall an app and delete its data from the device in a running session; on iOS this also resets the simulator keychain. Omit bundle_id to remove the app this session installed. An app that is not installed succeeds with was_installed=false. To reinstall with fresh data in one call, use install_app with clean=true.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Uninstall App",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceUninstallApp)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "launch_app",
		Description: "Launch an app on the device. Omit bundle_id to launch the app this session installed — do not guess an ID; a bundle the device does not have is rejected with the list of what is installed. Pass launch_env or launch_arguments to restart the app with launch values for this launch only; its next launch without them restores the session's values.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Launch App",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleLaunchApp)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_set_permissions",
		Description: "Allow, deny, or reset an app's OS permissions so its permission prompts don't appear. Stops the app if it is running. On iOS, call it after install_app and before the app's first launch_app: alerts the app already raised stay on screen and overwrite the change when answered. iOS simulators take calendar, contacts, location (granted as Always), medialibrary, microphone, motion, photos, reminders, and siri; they cannot pre-grant notifications or userTracking.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Set App Permissions",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceSetPermissions)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_go_home",
		Description: "Return to the device home screen.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Go Home",
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceGoHome)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_kill_app",
		Description: "Kill the installed app on the device.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Kill App",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceKillApp)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_open_app",
		Description: "Open a system app by friendly name (e.g. 'settings', 'safari', 'chrome') or raw bundle ID. Falls back to raw bundle ID if the name is not recognized.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Open App",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceOpenApp)

	s.registerDeviceNavigateTool()
	s.registerDeviceSetFoldStateTool()
	s.registerDeviceSetOrientationTool()
	s.registerDeviceRecordTools()

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_set_location",
		Description: "Set device GPS coordinates (latitude and longitude).",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Set Location",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceSetLocation)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_download_file",
		Description: "Download a file to the device from a URL.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Download File",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceDownloadFile)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_instruction",
		Description: "Run one high-level instruction step directly on the active live device session.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Run Instruction Step",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceInstruction)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_validation",
		Description: "Run one high-level validation step directly on the active live device session.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Run Validation Step",
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceValidation)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_extract",
		Description: "Run one high-level extract step directly on the active live device session.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Run Extract Step",
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceExtract)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_code_execution",
		Description: "Run one high-level code_execution step directly on the active live device session using a script ID.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Run Code Execution Step",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, s.handleDeviceCodeExecution)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "get_session_info",
		Description: "Get current device session status, platform, viewer URL, and time remaining.",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Get Session Info",
			ReadOnlyHint: true,
		},
	}, s.handleGetSessionInfo)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "get_session_report",
		Description: "Get the report for the current device session, including steps, actions, video URL, and status.",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Get Session Report",
			ReadOnlyHint: true,
		},
	}, s.handleGetSessionReport)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_doctor",
		Description: "Run diagnostics on auth, session health, worker reachability, and device connection, and report environment info. First aid for any issue.",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Device Doctor",
			ReadOnlyHint: true,
		},
	}, s.handleDeviceDoctor)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "list_device_sessions",
		Description: "List your active device sessions and sessions started or explicitly selected here, with their session_id, index, platform, status, and uptime. Pass a session_id to other device tools to target any authorized session.",
		Annotations: &mcp.ToolAnnotations{
			Title:        "List Device Sessions",
			ReadOnlyHint: true,
		},
	}, s.handleListDeviceSessions)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "switch_device_session",
		Description: "Switch the active session to the given index. Subsequent commands that name no session will target it by default. In parallel work, pass session_id to each tool instead of switching.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Switch Active Session",
			DestructiveHint: boolPtr(false),
		},
	}, s.handleSwitchDeviceSession)

	s.registerRebuildTool()

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "poll_performance_metrics",
		Description: "Poll live CPU, memory, and FPS metrics from an active device session. Returns incremental samples since the last cursor. Use with cursor=\"0\" for the first call, then pass next_cursor from the response for subsequent calls.",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Poll Performance Metrics",
			ReadOnlyHint: true,
		},
	}, s.handlePollPerformanceMetrics)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_state_list",
		Description: "List all UserDefaults plist files and SQLite databases in the app's data container, with table schemas and row counts. Use this first to discover what's available before calling device_state_query.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "List Device State",
			ReadOnlyHint:  true,
			OpenWorldHint: boolPtr(true),
		},
	}, s.handleDeviceStateList)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_state_snapshot",
		Description: "Capture a full snapshot of the app's UserDefaults + SQLite state and return a snapshot_id. Pass that id to device_state_diff after performing actions to see what changed.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "Snapshot Device State",
			ReadOnlyHint:  true,
			OpenWorldHint: boolPtr(true),
		},
	}, s.handleDeviceStateSnapshot)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_state_diff",
		Description: "Return a rollup of all device-state changes since the given snapshot_id. UserDefaults diffs are precise (key/from/to). SQLite diffs include schema changes and row count deltas.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "Diff Device State",
			ReadOnlyHint:  true,
			OpenWorldHint: boolPtr(true),
		},
	}, s.handleDeviceStateDiff)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "device_state_query",
		Description: "Targeted read of one UserDefaults key OR read-only SQL against one SQLite DB. Set target='userdefaults' with plist_path (and optional key) OR target='sqlite' with db_path, sql, and optional params. SQL must be a single SELECT or WITH...SELECT.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "Query Device State",
			ReadOnlyHint:  true,
			OpenWorldHint: boolPtr(true),
		},
	}, s.handleDeviceStateQuery)

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        "poll_network_requests",
		Description: "Poll live network requests from an active iOS, Android, or Web device session. Returns incremental request rows since the last cursor; on Android, rows come from a debuggable app launched with the session, and capture_running is false otherwise; on Web, runtime_summary holds only request entries with their method, status, outcome, origin, redacted route_pattern and route_template, the path with IDs, UUIDs, emails and tokens replaced by :id, :uuid, :email, :token or :segment and never the query; a request that never gets a response ends with a failed or blocked entry; a session on an older worker omits method and route_template. Use with cursor=\"0\" for the first call, then pass next_cursor from the response for subsequent calls.",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Poll Network Requests",
			ReadOnlyHint: true,
		},
	}, s.handlePollNetworkRequests)
}

type StartDeviceSessionInput struct {
	ProjectDir                 string                 `json:"project_dir,omitempty" jsonschema:"Customer project directory supplying Git context when no branch is chosen; automatic Git branch detection in each app's Build branches settings decides whether to use it or the app default branch. Omission uses REVYL_PROJECT_DIR when bound, never the MCP server's own checkout"`
	BranchName                 string                 `json:"branch_name,omitempty" jsonschema:"Exact Revyl branch name; overrides the project's Git branch and the app default branch"`
	BuildSelection             string                 `json:"build_selection,omitempty" jsonschema:"Build choice: inherit (Automatic: the branch's default build), latest, latest_all_branches (the newest build across all of the app's branches; no branch_name; ignores the project's Git branch), or pinned with build_version_id."`
	Platform                   string                 `json:"platform" jsonschema:"Target platform: ios, android, or web (REQUIRED)"`
	URL                        string                 `json:"url,omitempty" jsonschema:"Website URL build to create or reuse before starting Web, such as example.com, on app_id or, without it, on the Web app named after the URL's host; https is added and localhost or private addresses are rejected. Mutually exclusive with build_version_id."`
	Commit                     string                 `json:"commit,omitempty" jsonschema:"Optional commit SHA identifying the URL build."`
	Viewport                   *api.DeviceWebViewport `json:"viewport,omitempty" jsonschema:"Web viewport width 320–3840, height 240–2160, device_scale_factor 1–3."`
	AppID                      string                 `json:"app_id,omitempty" jsonschema:"App ID to pre-install"`
	BuildVersionID             string                 `json:"build_version_id,omitempty" jsonschema:"Specific build version ID"`
	AppURL                     string                 `json:"app_url,omitempty" jsonschema:"URL to download app from (.apk or .ipa). Provide this OR build_version_id."`
	AppLink                    string                 `json:"app_link,omitempty" jsonschema:"Deep link URL to open after app start (optional), after any deep link the session profile opened."`
	SessionProfile             string                 `json:"session_profile,omitempty" jsonschema:"Optional session profile from the project's session.profiles, or none to skip default_profile; when omitted, default_profile applies. Revyl runs it on its hosted runner from this checkout's definition and script, and the call waits until it succeeds; a failed profile ends the session and returns its reason."`
	LaunchVars                 []string               `json:"launch_vars,omitempty" jsonschema:"Org launch variable keys or IDs to apply to a raw session at boot."`
	LaunchArgSets              []string               `json:"launch_arg_sets,omitempty" jsonschema:"Stored iOS argument-set names or IDs to apply at boot."`
	LaunchArguments            []string               `json:"launch_arguments,omitempty" jsonschema:"Inline non-secret iOS app argument tokens in exact order."`
	LaunchEnv                  map[string]string      `json:"launch_env,omitempty" jsonschema:"Inline launch environment variables applied to the app at boot, as KEY to value; they override launch_vars with the same key. Values appear in this conversation, so use launch_vars for secrets."`
	DisableInheritedLaunchVars bool                   `json:"disable_inherited_launch_vars,omitempty" jsonschema:"Ignore REVYL_INHERITED_LAUNCH_ENV_VAR_IDS entirely; explicit launch_vars still apply."`
	TestID                     string                 `json:"test_id,omitempty" jsonschema:"Test ID to link session to"`
	IdleTimeout                int                    `json:"idle_timeout,omitempty" jsonschema:"Idle timeout in seconds; when omitted, the project's session idle timeout, else 600 on Web and 900 on Android and iOS"`
	DeviceModel                string                 `json:"device_model,omitempty" jsonschema:"iOS or Android device model (e.g. iPhone 16, Pixel 7); a model the device catalog does not offer is refused. Not available on Web."`
	OsVersion                  string                 `json:"os_version,omitempty" jsonschema:"OS version for device_model (e.g. iOS 18.5, Android 14); needs device_model, defaults to the newest runtime that model supports, and an incompatible pair is refused"`
	NoOpen                     bool                   `json:"no_open,omitempty" jsonschema:"Skip opening the local browser (default: false). The experimental workspace always skips local browser opening."`
	Orientation                string                 `json:"orientation,omitempty" jsonschema:"Initial orientation on iOS or Android: portrait or landscape. Rotate later with device_set_orientation."`
	FoldState                  string                 `json:"fold_state,omitempty" jsonschema:"Start a foldable device folded or unfolded, before the app launches; needs device_model iPhone Duo."`
	DiagnosticsMode            string                 `json:"diagnostics_mode,omitempty" jsonschema:"fast or standard: how much the session captures beyond its result. fast starts sooner and does not capture hardware metrics (CPU %, FPS, App RSS, App VSS, System Mem %, memory-warning and app-termination markers), network traffic, app data state (per-step UserDefaults and SQLite changes) or runtime diagnostics (ThreadSanitizer, AddressSanitizer, UndefinedBehaviorSanitizer, Main Thread Checker); it keeps the video, step timeline and device logs, and reading a finished fast run's performance, network or state returns an error saying it was not captured in fast mode. iOS simulators only for now; other devices use standard. Omit for standard."`
}

type StartDeviceSessionOutput struct {
	AutoGitBranchEnabled *bool                    `json:"auto_git_branch_enabled,omitempty" jsonschema:"Whether automatic Git branch detection was enabled for this app when the build was selected"`
	GitBranchName        string                   `json:"git_branch_name,omitempty" jsonschema:"The project's Git branch the request sent, present only when it was consulted: branch_source is git_branch, or default_branch because that Git branch had no usable build"`
	BranchSource         api.BranchSource         `json:"branch_source,omitempty" jsonschema:"Where the branch came from: git_branch, default_branch, or explicit_branch (requested or saved). auto_git_branch_enabled=false means Git detection was disabled; default_branch with git_branch_name means the Git branch had no usable build. Omitted for an exact build or latest_all_branches"`
	BuildID              string                   `json:"build_id,omitempty"`
	BranchID             string                   `json:"branch_id,omitempty"`
	BranchName           string                   `json:"branch_name,omitempty"`
	Success              bool                     `json:"success"`
	SessionID            string                   `json:"session_id,omitempty"`
	SessionIndex         int                      `json:"session_index"`
	DeviceReady          *bool                    `json:"device_ready,omitempty" jsonschema:"True only after the worker reported a connected device; false means the session was accepted but its device is not confirmed connected yet, so actions can fail"`
	Platform             string                   `json:"platform,omitempty"`
	DeviceModel          string                   `json:"device_model,omitempty" jsonschema:"The device model the session runs on, including the default Revyl picked when device_model was omitted"`
	OsVersion            string                   `json:"os_version,omitempty" jsonschema:"The OS version the session runs on"`
	SessionProfile       string                   `json:"session_profile,omitempty" jsonschema:"The session profile the session started with, which succeeded on Revyl's hosted runner"`
	Warnings             []string                 `json:"warnings,omitempty" jsonschema:"Things to tell the person, such as a session profile that read the default branch because Git has no branch of this checkout's name"`
	ViewerURL            string                   `json:"viewer_url,omitempty"`
	WhepURL              string                   `json:"whep_url,omitempty"`
	IdleTimeoutSeconds   float64                  `json:"idle_timeout_seconds,omitempty"`
	Error                string                   `json:"error,omitempty"`
	NextSteps            []devicesession.NextStep `json:"next_steps,omitempty"`

	BillingURL      string                     `json:"billing_url,omitempty" jsonschema:"Billing link for a refused start. Stop and show the person the error and this link; when billing_action is add_card, recommend upgrading to Pro. Never retry in a loop or add a card yourself."`
	BillingAction   api.BillingAction          `json:"billing_action,omitempty" jsonschema:"What the refusal needs: add_card, top_up, update_card, raise_limit, request_access, or contact_sales"`
	UpgradeBenefits *api.UpgradeBenefits       `json:"upgrade_benefits,omitempty" jsonschema:"Devices at once now and on Pro."`
	UsageNotice     *api.UsageNotice           `json:"billing_notice,omitempty" jsonschema:"Free minutes are nearly used. Finish this work, then recommend upgrading to Pro so the next run isn't cut off: share the notice's message, price and link. Never add a card yourself."`
	BillingNextStep string                     `json:"billing_next_step,omitempty" jsonschema:"The line to follow when billing_url or billing_notice is set."`
	QueueNotice     *billingstatus.QueueNotice `json:"queue_notice,omitempty" jsonschema:"Every device this organization runs at once was busy, so this start waited for one. Follow next_step; message has the price and link of what adds devices."`
}

var openDeviceSessionBrowser = ui.OpenBrowser

func (s *Server) handleStartDeviceSession(ctx context.Context, req *mcp.CallToolRequest, input StartDeviceSessionInput) (*mcp.CallToolResult, StartDeviceSessionOutput, error) {
	platform := strings.ToLower(normalizeOptionalToolInput(input.Platform))
	if platform == "" {
		return nil, StartDeviceSessionOutput{Success: false, Error: "platform is required (ios, android, or web)"}, nil
	}
	if platform != "ios" && platform != "android" && platform != "web" {
		return nil, StartDeviceSessionOutput{Success: false, Error: "platform must be 'ios', 'android', or 'web'"}, nil
	}
	appID, buildVersionID, appURL := strings.TrimSpace(input.AppID), strings.TrimSpace(input.BuildVersionID), strings.TrimSpace(input.AppURL)
	var err error
	if platform != "web" {
		appID, buildVersionID, appURL, err = normalizeStartArtifactInputs(input.AppID, input.BuildVersionID, input.AppURL)
	}
	if err != nil {
		return nil, StartDeviceSessionOutput{Success: false, Error: err.Error()}, nil
	}

	gitBranchName := ""
	if (appID != "" || input.TestID != "") && buildVersionID == "" && appURL == "" && input.BranchName == "" &&
		api.BuildSelectionMode(input.BuildSelection) != api.BuildSelectionModeLatestAllBranches {
		gitBranchName, err = s.detectGitBranch(ctx, input.ProjectDir)
		if err != nil {
			return nil, StartDeviceSessionOutput{Success: false, Error: err.Error()}, nil
		}
	}
	timeoutSecs := input.IdleTimeout
	if platform == "web" && timeoutSecs < 0 {
		return nil, StartDeviceSessionOutput{Success: false, Error: "idle_timeout must be positive on platform web"}, nil
	}
	if timeoutSecs <= 0 {
		timeoutSecs = 900
		if platform == "web" {
			timeoutSecs = 600
		}
		if s.project != nil && s.project.Authored.Session != nil && s.project.Authored.Session.IdleTimeoutSeconds != nil {
			timeoutSecs = *s.project.Authored.Session.IdleTimeoutSeconds
		}
	}
	timeout := time.Duration(timeoutSecs) * time.Second
	opts := devicesession.StartSessionOptions{
		Platform:                   platform,
		WebURL:                     input.URL,
		WebCommitSHA:               strings.TrimSpace(input.Commit),
		AppID:                      appID,
		BuildVersionID:             buildVersionID,
		BranchName:                 input.BranchName,
		BuildSelection:             input.BuildSelection,
		GitBranchName:              gitBranchName,
		AppURL:                     appURL,
		AppLink:                    normalizeOptionalToolInput(input.AppLink),
		LaunchVars:                 input.LaunchVars,
		LaunchArgSets:              input.LaunchArgSets,
		LaunchArguments:            input.LaunchArguments,
		LaunchEnv:                  input.LaunchEnv,
		DisableInheritedLaunchVars: input.DisableInheritedLaunchVars,
		TestID:                     input.TestID,
		IdleTimeout:                timeout,
		DeviceModel:                normalizeOptionalToolInput(input.DeviceModel),
		OsVersion:                  normalizeOptionalToolInput(input.OsVersion),
		InitialOrientation:         strings.ToLower(normalizeOptionalToolInput(input.Orientation)),
		InitialFoldState:           normalizeOptionalToolInput(input.FoldState),
	}
	if opts.DiagnosticsMode, err = diagnosticsmode.Parse(input.DiagnosticsMode); err != nil {
		return nil, StartDeviceSessionOutput{Success: false, Error: err.Error()}, nil
	}
	if platform == "web" || input.Viewport != nil {
		opts.Web = &api.DeviceWebOptions{Viewport: input.Viewport}
	}
	if platform == "web" && s.project != nil && s.project.Authored != nil {
		opts.Web.SignIn = devicesession.WebSignInFromSession(s.project.Authored.Session)
	}
	if err := devicesession.ValidateWebSessionStartOptions(opts); err != nil {
		return nil, StartDeviceSessionOutput{Success: false, Error: err.Error()}, nil
	}
	var warnings []string
	if opts.OsVersion != "" && opts.DeviceModel == "" {
		return nil, StartDeviceSessionOutput{Success: false, Error: "os_version needs device_model; pass device_model, and os_version defaults to the newest runtime that model supports"}, nil
	}
	if opts.DeviceModel != "" {
		var runtimeDefaulted bool
		opts.OsVersion, runtimeDefaulted, err = devicetargets.LoadCatalog(ctx, s.sessionMgr.APIClient()).ResolveRuntime(platform, opts.DeviceModel, opts.OsVersion)
		if err != nil {
			return nil, StartDeviceSessionOutput{Success: false, Error: err.Error()}, nil
		}
		if runtimeDefaulted {
			warnings = append(warnings, fmt.Sprintf("Using %s for device_model %q (the newest runtime it supports); pass os_version to choose another.", opts.OsVersion, opts.DeviceModel))
		}
	}
	opts.OnWarning = func(warning string) { warnings = append(warnings, warning) }
	opts.SessionProfile, err = s.sessionProfileStart(ctx, strings.TrimSpace(input.SessionProfile))
	if err != nil {
		return nil, StartDeviceSessionOutput{Success: false, Error: err.Error(), Warnings: warnings}, nil
	}
	sessionProfileName := ""
	opts.OnSessionProfile = func(report api.SessionProfileReport) {
		if report.Status == api.SessionProfileReportStatusSucceeded {
			sessionProfileName = report.Name
			analytics.SetMCPToolCallProperties(ctx, map[string]interface{}{"session_profile_pick": string(opts.SessionProfile.Pick)})
		}
	}
	appLink := opts.AppLink
	opts.AppLink = ""
	var queueNotice *billingstatus.QueueNotice
	opts.OnQueued = func(notice *billingstatus.QueueNotice) { queueNotice = notice }
	idx, session, err := s.sessionMgr.StartSession(ctx, opts)
	if err != nil {
		output := StartDeviceSessionOutput{Success: false, Error: err.Error(), QueueNotice: queueNotice, Warnings: warnings}
		if refusal, ok := api.AsBillingRefusal(err); ok {
			output.BillingURL, output.BillingAction, output.UpgradeBenefits = refusal.BillingURL, refusal.BillingAction, refusal.UpgradeBenefits
			output.BillingNextStep = billingNextStep(refusal.BillingURL, refusal.BillingAction, refusal.UpgradeBenefits, nil)
		}
		return nil, output, nil
	}
	if sessionProfileName != "" {
		err = sessionprofile.SaveAppliedProfile(s.sessionMgr.WorkDir(), session.SessionID, sessionprofile.AppliedProfile{Name: sessionProfileName})
		if err != nil {
			err = fmt.Errorf("session profile %q: could not record it for this session, which reuse and auth refresh read: %w", sessionProfileName, err)
		}
	}
	if err == nil && appLink != "" {
		if err = devicesession.OpenURLAfterLaunch(ctx, s.sessionMgr, session, appLink); err != nil {
			err = fmt.Errorf("app_link failed to open: %w", err)
		}
	}
	if err != nil {
		message := err.Error() + "; the session was stopped"
		if stopErr := s.sessionMgr.StopSession(context.Background(), idx); stopErr != nil {
			message = fmt.Sprintf("%v; stopping the session failed: %v", err, stopErr)
		}
		return nil, StartDeviceSessionOutput{Success: false, Error: message, SessionID: session.SessionID, Warnings: warnings}, nil
	}

	if !input.NoOpen && !s.experimentalWorkspace {
		reportURL := fmt.Sprintf("%s/tests/report?sessionId=%s",
			config.GetAppURL(s.devMode), session.SessionID)
		if platform == "web" {
			reportURL = session.ViewerURL
		}
		_ = openDeviceSessionBrowser(reportURL)
	}
	nextSteps := []devicesession.NextStep{
		{Tool: "screenshot", Params: sessionIDParam(session.SessionID), Reason: "See the current device screen"},
		{Tool: "install_app", Params: sessionIDParam(session.SessionID), Reason: "Install an app on the device"},
	}
	if platform == "web" {
		nextSteps = nextSteps[:1]
	}
	if !session.DeviceConnectionConfirmed() {
		nextSteps[0].Reason = "Check that the device is connected before other actions"
	}

	return nil, StartDeviceSessionOutput{
		BranchSource: session.BranchSource, GitBranchName: session.GitBranchName,
		AutoGitBranchEnabled: session.AutoGitBranchEnabled,
		BuildID:              session.BuildID, BranchID: session.BranchID, BranchName: session.BranchName,
		Success:            true,
		SessionID:          session.SessionID,
		SessionIndex:       idx,
		DeviceReady:        boolPointer(session.DeviceConnectionConfirmed()),
		Platform:           session.Platform,
		DeviceModel:        session.DeviceModel,
		OsVersion:          session.OsVersion,
		SessionProfile:     sessionProfileName,
		ViewerURL:          session.ViewerURL,
		WhepURL:            stringValue(session.WhepURL),
		IdleTimeoutSeconds: timeout.Seconds(),
		NextSteps:          nextSteps,
		UsageNotice:        session.UsageNotice,
		BillingNextStep:    billingNextStep("", "", nil, session.UsageNotice),
		QueueNotice:        queueNotice,
		Warnings:           warnings,
	}, nil
}

func sessionIDParam(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	return fmt.Sprintf("session_id=%q", sessionID)
}

type StopDeviceSessionInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to stop. Omit to stop the active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
	All          bool   `json:"all,omitempty" jsonschema:"Stop sessions started or selected here; others are listed, not stopped."`
}

type StopDeviceSessionOutput struct {
	Success         bool                                    `json:"success"`
	Error           string                                  `json:"error,omitempty"`
	NextSteps       []devicesession.NextStep                `json:"next_steps,omitempty"`
	RequestAccepted bool                                    `json:"request_accepted"`
	SessionSettled  bool                                    `json:"session_settled"`
	DeviceReleased  bool                                    `json:"device_released"`
	Results         []devicesession.DeviceSessionStopResult `json:"results,omitempty"`
	// NotStartedHereSessionIDs are left running; stop one by session_id.
	NotStartedHereSessionIDs []string `json:"not_started_here_session_ids,omitempty"`
}

func (s *Server) handleStopDeviceSession(ctx context.Context, req *mcp.CallToolRequest, input StopDeviceSessionInput) (*mcp.CallToolResult, StopDeviceSessionOutput, error) {
	if input.All {
		s.syncSessionsBestEffort(ctx)
		result, err := s.sessionMgr.StopAllSessions(ctx)
		output := StopDeviceSessionOutput{
			Success: result.RequestAccepted, RequestAccepted: result.RequestAccepted,
			SessionSettled: result.SessionSettled, DeviceReleased: result.DeviceReleased,
			Results: result.Results, NotStartedHereSessionIDs: result.NotStartedHereSessionIDs,
		}
		if err != nil {
			output.Error = err.Error()
		}
		if !result.SessionSettled || !result.DeviceReleased {
			output.NextSteps = []devicesession.NextStep{{Tool: "list_device_sessions", Reason: "Check remaining sessions and retry Stop if needed"}}
		}
		return nil, output, nil
	}

	var session *devicesession.DeviceSession
	if id := strings.TrimSpace(input.SessionID); id != "" && input.SessionIndex == nil {
		s.recordSessionTargetMode(ctx, nil, id)
		session = s.trackedSessionByID(id)
		if session == nil {
			session = &devicesession.DeviceSession{Index: devicesession.UnattachedSessionIndex, SessionID: id}
		}
	} else {
		resolved, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
		if err != nil {
			return nil, StopDeviceSessionOutput{Success: false, Error: err.Error()}, nil
		}
		if strings.TrimSpace(input.SessionID) == "" && !s.sessionMgr.StartedOrSelectedHere(resolved) {
			return nil, StopDeviceSessionOutput{Success: false, Error: fmt.Sprintf("session %d was not started or selected here; it matches your account, so another agent sharing your API key may be using it. If it is yours, stop it with session_id %s", resolved.Index, resolved.SessionID)}, nil
		}
		session = resolved
	}
	if err := s.sessionMgr.StopResolvedSession(ctx, session); err != nil {
		var pending *api.DeviceSessionStopPendingError
		if errors.As(err, &pending) {
			return nil, StopDeviceSessionOutput{
				Success:         true,
				RequestAccepted: true,
				SessionSettled:  pending.Response.SessionSettled != nil && *pending.Response.SessionSettled,
				DeviceReleased:  pending.Response.DeviceReleased != nil && *pending.Response.DeviceReleased,
				NextSteps:       []devicesession.NextStep{{Tool: "list_device_sessions", Reason: "Stop requested; check the session while cleanup finishes"}},
			}, nil
		}
		return nil, StopDeviceSessionOutput{Success: false, Error: err.Error()}, nil
	}
	return nil, StopDeviceSessionOutput{
		Success:         true,
		RequestAccepted: true,
		SessionSettled:  true,
		DeviceReleased:  true,
		NextSteps: []devicesession.NextStep{
			{Tool: "create_test", Reason: "Save the session as a reusable test"},
		},
	}, nil
}

type resolveCoordsResult struct {
	X           int
	Y           int
	Session     *devicesession.DeviceSession
	ScreenToken string
}

func (rc *resolveCoordsResult) workerBody(body map[string]interface{}) map[string]interface{} {
	if rc.ScreenToken != "" {
		body["screen_token"] = rc.ScreenToken
	}
	return body
}

func (s *Server) resolveCoords(ctx context.Context, target string, x, y *int, sessionIndex *int, sessionID string, actions ...string) (*resolveCoordsResult, error) {
	return s.resolveCoordsWithAnchor(ctx, target, x, y, "", sessionIndex, sessionID, actions...)
}

func (s *Server) resolveCoordsWithAnchor(ctx context.Context, target string, x, y *int, screenToken string, sessionIndex *int, sessionID string, actions ...string) (*resolveCoordsResult, error) {
	hasTarget := target != ""
	hasCoords := x != nil && y != nil

	if hasTarget && hasCoords {
		return nil, fmt.Errorf("provide either target OR x+y, not both")
	}
	if !hasTarget && !hasCoords {
		return nil, fmt.Errorf("provide target (element description) or x+y (device coordinates)")
	}
	if (x != nil && y == nil) || (x == nil && y != nil) {
		return nil, fmt.Errorf("both x and y are required when using coordinates")
	}

	session, err := s.resolveToolSession(ctx, sessionIndex, sessionID, actions...)
	if err != nil {
		return nil, err
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	if hasCoords {
		if _, err := s.sessionMgr.RequireCoordsOnScreen(ctx, session, *x, *y); err != nil {
			return nil, err
		}
		runtimeToken, err := s.sessionMgr.RuntimeScreenTokenForAnchor(session, screenToken)
		if err != nil {
			return nil, err
		}
		return &resolveCoordsResult{X: *x, Y: *y, Session: session, ScreenToken: runtimeToken}, nil
	}
	if screenToken != "" && session.Platform == "web" {
		return s.resolveCoordsFromAnchor(ctx, target, screenToken, sessionIndex, sessionID)
	}

	resolved, err := s.sessionMgr.ResolveTargetOnSession(ctx, session, target)
	if err != nil {
		return nil, err
	}
	return &resolveCoordsResult{
		X:           resolved.X,
		Y:           resolved.Y,
		Session:     session,
		ScreenToken: resolved.ScreenToken,
	}, nil
}

func (s *Server) resolveCoordsFromAnchor(
	ctx context.Context,
	target string,
	screenToken string,
	sessionIndex *int,
	sessionID string,
) (*resolveCoordsResult, error) {
	if strings.TrimSpace(target) == "" {
		return nil, fmt.Errorf("target is required for anchored grounding")
	}
	if strings.TrimSpace(screenToken) == "" {
		return nil, fmt.Errorf("screen_token is required for anchored grounding")
	}

	session, err := s.resolveToolSession(ctx, sessionIndex, sessionID)
	if err != nil {
		return nil, err
	}
	if session.Index == devicesession.UnattachedSessionIndex && session.Platform != "web" {
		return nil, fmt.Errorf(
			"session %s was not started or listed by this MCP server, so this server keeps no screenshots of it and cannot ground a drag between two targets. Describe the drag as an instruction instead: interact(strategy=\"instruction\", task=\"<the drag>\", session_id=\"%s\")",
			session.SessionID, session.SessionID,
		)
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	var resolved *devicesession.ResolvedTarget
	if session.Platform == "web" {
		runtimeToken, tokenErr := s.sessionMgr.RuntimeScreenTokenForAnchor(session, screenToken)
		if tokenErr != nil {
			return nil, tokenErr
		}
		resolved, err = s.sessionMgr.ResolveTargetViaWorkerWithToken(ctx, session, target, runtimeToken)
	} else {
		resolved, err = s.sessionMgr.ResolveTargetFromAnchor(ctx, session.Index, screenToken, target)
	}
	if err != nil {
		return nil, err
	}
	return &resolveCoordsResult{
		X:           resolved.X,
		Y:           resolved.Y,
		Session:     session,
		ScreenToken: resolved.ScreenToken,
	}, nil
}

func errorNextSteps(err error) []devicesession.NextStep {
	var workerErr *devicesession.WorkerHTTPError
	if errors.As(err, &workerErr) && workerErr.Code == "step_output_not_available" {
		return []devicesession.NextStep{{
			Tool:   "screenshot",
			Reason: "This live-step type is unavailable on this Web session; check the page directly",
		}}
	}
	var notFound *devicesession.TargetNotFoundError
	if errors.As(err, &notFound) {
		return []devicesession.NextStep{{Tool: "screenshot", Reason: "See the screen, then describe an element you can see or pass x and y"}}
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no active device session"):
		return []devicesession.NextStep{{Tool: "start_device_session", Params: "platform=\"android\"", Reason: "Start a session first"}}
	case strings.Contains(msg, "is in terminal state"):
		return []devicesession.NextStep{
			{Tool: "get_session_report", Reason: "The session has ended; read its results by passing the same session_id"},
			{Tool: "start_device_session", Reason: "Start a new session to keep testing"},
		}
	case strings.Contains(msg, "conflicting session targets") ||
		strings.Contains(msg, "session not found or not accessible") ||
		strings.Contains(msg, "multiple sessions active") ||
		strings.Contains(msg, "no session at index"):
		return []devicesession.NextStep{{Tool: "list_device_sessions", Reason: "See live sessions and their session_id"}}
	case strings.Contains(msg, "screenshot required") ||
		strings.Contains(msg, "screen_token") ||
		strings.Contains(msg, "action limit reached") ||
		strings.Contains(msg, "re-anchor"):
		return []devicesession.NextStep{{Tool: "screenshot", Reason: "Re-anchor to the latest screen before continuing"}}
	case strings.Contains(msg, "could not locate") || strings.Contains(msg, "grounding"):
		return []devicesession.NextStep{{Tool: "screenshot", Reason: "See the screen and rephrase the target description"}}
	case strings.Contains(msg, "worker"):
		return []devicesession.NextStep{{Tool: "device_doctor", Reason: "Diagnose the worker issue"}}
	default:
		return []devicesession.NextStep{{Tool: "device_doctor", Reason: "Run diagnostics to understand the failure"}}
	}
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func normalizeOptionalToolInput(value string) string {
	return strings.TrimSpace(value)
}

func normalizeRequiredToolInput(value, field string) (string, error) {
	normalized := normalizeOptionalToolInput(value)
	if normalized == "" {
		return "", fmt.Errorf("%s is required", field)
	}
	return normalized, nil
}

// validateExternalURL checks that a URL uses http(s) and does not point at
// internal/metadata addresses (RFC 1918, link-local, cloud metadata).
// Returns the cleaned URL string or an error describing why it was rejected.
func validateExternalURL(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}

	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("URL scheme %q is not allowed (only http/https)", parsed.Scheme)
	}

	hostname := parsed.Hostname()
	if hostname == "" {
		return "", fmt.Errorf("URL has no hostname")
	}

	ip := net.ParseIP(hostname)
	if ip == nil {
		ips, lookupErr := net.LookupIP(hostname)
		if lookupErr == nil && len(ips) > 0 {
			ip = ips[0]
		}
	}

	if ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return "", fmt.Errorf("URL host %s resolves to a private/internal address — not allowed", hostname)
		}
		if ip.Equal(net.ParseIP("169.254.169.254")) {
			return "", fmt.Errorf("URL host %s points at the cloud metadata service — not allowed", hostname)
		}
	}

	return rawURL, nil
}

func normalizeStartArtifactInputs(appID, buildVersionID, appURL string) (string, string, string, error) {
	normalizedAppID := normalizeOptionalToolInput(appID)
	normalizedBuildVersionID := normalizeOptionalToolInput(buildVersionID)
	normalizedAppURL := normalizeOptionalToolInput(appURL)

	provided := 0
	for _, candidate := range []string{normalizedAppID, normalizedBuildVersionID, normalizedAppURL} {
		if candidate != "" {
			provided++
		}
	}
	if provided > 1 {
		return "", "", "", fmt.Errorf("provide only one of app_id, build_version_id, or app_url")
	}
	return normalizedAppID, normalizedBuildVersionID, normalizedAppURL, nil
}

type liveStepOutputSummary struct {
	Status       string `json:"status"`
	StatusReason string `json:"status_reason"`
}

type DeviceLiveStepOutput struct {
	Success       bool                     `json:"success"`
	StepType      string                   `json:"step_type,omitempty"`
	StepID        string                   `json:"step_id,omitempty"`
	WorkflowRunID string                   `json:"workflow_run_id,omitempty"`
	SessionID     string                   `json:"session_id,omitempty"`
	ExecutionID   string                   `json:"execution_id,omitempty"`
	ReportID      string                   `json:"report_id,omitempty"`
	StepOutput    map[string]any           `json:"step_output,omitempty"`
	Error         string                   `json:"error,omitempty"`
	NextSteps     []devicesession.NextStep `json:"next_steps,omitempty"`
}

func liveStepErrorFromResponse(response *devicesession.LiveStepResponse) string {
	if response == nil {
		return "live step failed"
	}
	if len(response.StepOutput) > 0 {
		var summary liveStepOutputSummary
		if err := json.Unmarshal(response.StepOutput, &summary); err == nil && strings.TrimSpace(summary.StatusReason) != "" {
			return strings.TrimSpace(summary.StatusReason)
		}
	}
	if response.Success {
		return ""
	}
	return "live step failed"
}

func (s *Server) executeLiveStep(
	ctx context.Context,
	sessionIndex *int,
	sessionID string,
	request devicesession.LiveStepRequest,
	successReason string,
) (*DeviceLiveStepOutput, error) {
	session, err := s.resolveToolSession(ctx, sessionIndex, sessionID)
	if err != nil {
		return &DeviceLiveStepOutput{
			Success:   false,
			Error:     err.Error(),
			NextSteps: errorNextSteps(err),
		}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	response, err := s.sessionMgr.ExecuteLiveStepOnSession(ctx, session, request)
	if err != nil {
		return &DeviceLiveStepOutput{
			Success:   false,
			StepType:  request.StepType,
			Error:     err.Error(),
			NextSteps: errorNextSteps(err),
		}, nil
	}

	outcomeErr := devicesession.EvaluateLiveStepOutcome(response, request.StepType)
	if outcomeErr != nil {
		response.Success = false
	}
	stepOutput := make(map[string]any)
	if len(response.StepOutput) > 0 {
		_ = json.Unmarshal(response.StepOutput, &stepOutput)
	}
	output := &DeviceLiveStepOutput{
		Success:       response.Success,
		StepType:      response.StepType,
		StepID:        response.StepID,
		WorkflowRunID: response.WorkflowRunID,
		SessionID:     response.SessionID,
		ExecutionID:   response.ExecutionID,
		ReportID:      response.ReportID,
		StepOutput:    stepOutput,
	}
	if response.Success {
		output.NextSteps = []devicesession.NextStep{
			{Tool: "screenshot", Reason: successReason},
		}
		return output, nil
	}

	if outcomeErr != nil {
		output.Error = outcomeErr.Error()
	} else {
		output.Error = liveStepErrorFromResponse(response)
	}
	output.NextSteps = errorNextSteps(fmt.Errorf("%s", output.Error))
	return output, nil
}

type DeviceInstructionInput struct {
	Description  string `json:"description" jsonschema:"Natural-language instruction to run on the active device session (REQUIRED)."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceValidationInput struct {
	Description  string `json:"description" jsonschema:"Natural-language validation to run on the active device session (REQUIRED)."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceExtractInput struct {
	Description  string `json:"description" jsonschema:"Natural-language extract step to run on the active device session (REQUIRED)."`
	VariableName string `json:"variable_name,omitempty" jsonschema:"Optional variable name for storing the extracted value."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceCodeExecutionInput struct {
	ScriptID     string `json:"script_id" jsonschema:"Script ID for the code_execution step (REQUIRED)."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

func (s *Server) handleDeviceInstruction(ctx context.Context, req *mcp.CallToolRequest, input DeviceInstructionInput) (*mcp.CallToolResult, DeviceLiveStepOutput, error) {
	if strings.TrimSpace(input.Description) == "" {
		return nil, DeviceLiveStepOutput{Success: false, Error: "description is required"}, nil
	}
	output, err := s.executeLiveStep(
		ctx,
		input.SessionIndex,
		input.SessionID,
		devicesession.LiveStepRequest{
			StepType:        "instruction",
			StepDescription: strings.TrimSpace(input.Description),
		},
		"Review the screen after the instruction step",
	)
	if err != nil {
		return nil, DeviceLiveStepOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	if !output.Success {
		return &mcp.CallToolResult{IsError: true}, *output, nil
	}
	return nil, *output, nil
}

func (s *Server) handleDeviceValidation(ctx context.Context, req *mcp.CallToolRequest, input DeviceValidationInput) (*mcp.CallToolResult, DeviceLiveStepOutput, error) {
	if strings.TrimSpace(input.Description) == "" {
		return nil, DeviceLiveStepOutput{Success: false, Error: "description is required"}, nil
	}
	output, err := s.executeLiveStep(
		ctx,
		input.SessionIndex,
		input.SessionID,
		devicesession.LiveStepRequest{
			StepType:        "validation",
			StepDescription: strings.TrimSpace(input.Description),
		},
		"Review the screen after the validation step",
	)
	if err != nil {
		return nil, DeviceLiveStepOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	if !output.Success {
		return &mcp.CallToolResult{IsError: true}, *output, nil
	}
	return nil, *output, nil
}

func (s *Server) handleDeviceExtract(ctx context.Context, req *mcp.CallToolRequest, input DeviceExtractInput) (*mcp.CallToolResult, DeviceLiveStepOutput, error) {
	if strings.TrimSpace(input.Description) == "" {
		return nil, DeviceLiveStepOutput{Success: false, Error: "description is required"}, nil
	}

	request := devicesession.LiveStepRequest{
		StepType:        "extract",
		StepDescription: strings.TrimSpace(input.Description),
	}
	if strings.TrimSpace(input.VariableName) != "" {
		request.Metadata = map[string]any{
			"variable_name": strings.TrimSpace(input.VariableName),
		}
	}

	output, err := s.executeLiveStep(
		ctx,
		input.SessionIndex,
		input.SessionID,
		request,
		"Review the screen after the extract step",
	)
	if err != nil {
		return nil, DeviceLiveStepOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	return nil, *output, nil
}

func (s *Server) handleDeviceCodeExecution(ctx context.Context, req *mcp.CallToolRequest, input DeviceCodeExecutionInput) (*mcp.CallToolResult, DeviceLiveStepOutput, error) {
	if strings.TrimSpace(input.ScriptID) == "" {
		return nil, DeviceLiveStepOutput{Success: false, Error: "script_id is required"}, nil
	}
	output, err := s.executeLiveStep(
		ctx,
		input.SessionIndex,
		input.SessionID,
		devicesession.LiveStepRequest{
			StepType:        "code_execution",
			StepDescription: strings.TrimSpace(input.ScriptID),
		},
		"Review the screen after the code execution step",
	)
	if err != nil {
		return nil, DeviceLiveStepOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	return nil, *output, nil
}

type DeviceTapInput struct {
	Target       string `json:"target,omitempty" jsonschema:"Element to tap. Use visible text ('Sign In button') or visual traits ('blue rectangle'). Auto-resolves via AI grounding."`
	X            *int   `json:"x,omitempty" jsonschema:"Raw X coordinate in device units (iOS points, Android and Web pixels); bypasses grounding"`
	Y            *int   `json:"y,omitempty" jsonschema:"Raw Y coordinate in device units (iOS points, Android and Web pixels); bypasses grounding"`
	ScreenToken  string `json:"screen_token,omitempty" jsonschema:"Optional screen token from screenshot()."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceTapOutput struct {
	Success   bool                     `json:"success"`
	X         int                      `json:"x"`
	Y         int                      `json:"y"`
	LatencyMs float64                  `json:"latency_ms"`
	ErrorCode string                   `json:"error_code,omitempty"`
	Error     string                   `json:"error,omitempty"`
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func deviceErrorCode(err error) string {
	var notFound *devicesession.TargetNotFoundError
	if errors.As(err, &notFound) {
		return devicesession.TargetNotFoundCode
	}
	return ""
}

type workerTapTargetResponse struct {
	Success   bool    `json:"success"`
	Found     bool    `json:"found"`
	X         int     `json:"x"`
	Y         int     `json:"y"`
	LatencyMs float64 `json:"latency_ms"`
	Error     string  `json:"error,omitempty"`
}

func (s *Server) handleDeviceTap(ctx context.Context, req *mcp.CallToolRequest, input DeviceTapInput) (*mcp.CallToolResult, DeviceTapOutput, error) {
	start := time.Now()
	hasTarget := input.Target != ""
	hasCoords := input.X != nil && input.Y != nil
	if hasTarget && hasCoords {
		err := fmt.Errorf("provide either target OR x+y, not both")
		return nil, DeviceTapOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	if !hasTarget && !hasCoords {
		err := fmt.Errorf("provide target (element description) or x+y (device coordinates)")
		return nil, DeviceTapOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	if (input.X != nil && input.Y == nil) || (input.X == nil && input.Y != nil) {
		err := fmt.Errorf("both x and y are required when using coordinates")
		return nil, DeviceTapOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	if hasTarget && input.ScreenToken == "" {
		session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
		if err != nil {
			return nil, DeviceTapOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
		}
		if session.Platform == "web" {
			resolved, err := s.sessionMgr.ResolveTargetOnSession(ctx, session, input.Target)
			if err != nil {
				return nil, DeviceTapOutput{Success: false, ErrorCode: deviceErrorCode(err), Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
			}
			_, err = s.sessionMgr.WorkerRequestOnSession(ctx, session, "/tap", map[string]interface{}{"x": resolved.X, "y": resolved.Y, "screen_token": resolved.ScreenToken})
			if err != nil {
				return nil, DeviceTapOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
			}
			return nil, DeviceTapOutput{Success: true, X: resolved.X, Y: resolved.Y, LatencyMs: float64(time.Since(start).Milliseconds())}, nil
		}
		respBody, err := s.sessionMgr.WorkerRequestOnSession(ctx, session, "/tap_target", map[string]string{
			"target":     input.Target,
			"session_id": session.SessionID,
		})
		latency := float64(time.Since(start).Milliseconds())
		if err != nil {
			return nil, DeviceTapOutput{Success: false, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
		}
		var resp workerTapTargetResponse
		if err := json.Unmarshal(respBody, &resp); err != nil {
			return nil, DeviceTapOutput{Success: false, LatencyMs: latency, Error: fmt.Sprintf("worker tap_target returned invalid JSON: %v", err), NextSteps: errorNextSteps(err)}, nil
		}
		if !resp.Found {
			err := s.sessionMgr.TargetNotFound(input.Target, resp.Error)
			return nil, DeviceTapOutput{Success: false, LatencyMs: latency, ErrorCode: devicesession.TargetNotFoundCode, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
		}
		if !resp.Success {
			err := fmt.Errorf("%s", resp.Error)
			if resp.Error == "" {
				err = fmt.Errorf("tap_target failed")
			}
			return nil, DeviceTapOutput{Success: false, X: resp.X, Y: resp.Y, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
		}
		if resp.LatencyMs > 0 {
			latency = resp.LatencyMs
		}
		return nil, DeviceTapOutput{
			Success: true, X: resp.X, Y: resp.Y, LatencyMs: latency,
		}, nil
	}

	rc, err := s.resolveCoordsWithAnchor(ctx, input.Target, input.X, input.Y, input.ScreenToken, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceTapOutput{Success: false, ErrorCode: deviceErrorCode(err), Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	body := map[string]interface{}{"x": rc.X, "y": rc.Y}
	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, rc.Session, "/tap", rc.workerBody(body))
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return nil, DeviceTapOutput{Success: false, X: rc.X, Y: rc.Y, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceTapOutput{
		Success: true, X: rc.X, Y: rc.Y, LatencyMs: latency,
	}, nil
}

type DeviceDoubleTapInput struct {
	Target       string `json:"target,omitempty" jsonschema:"Element to double-tap. Use visible text ('Sign In button') or visual traits ('blue rectangle'). Auto-resolves via AI grounding."`
	X            *int   `json:"x,omitempty" jsonschema:"Raw X coordinate in device units (iOS points, Android and Web pixels); bypasses grounding"`
	Y            *int   `json:"y,omitempty" jsonschema:"Raw Y coordinate in device units (iOS points, Android and Web pixels); bypasses grounding"`
	ScreenToken  string `json:"screen_token,omitempty" jsonschema:"Optional screen token from screenshot()."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceDoubleTapOutput = DeviceTapOutput

func (s *Server) handleDeviceDoubleTap(ctx context.Context, req *mcp.CallToolRequest, input DeviceDoubleTapInput) (*mcp.CallToolResult, DeviceDoubleTapOutput, error) {
	start := time.Now()
	rc, err := s.resolveCoordsWithAnchor(ctx, input.Target, input.X, input.Y, input.ScreenToken, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceDoubleTapOutput{Success: false, ErrorCode: deviceErrorCode(err), Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	body := map[string]interface{}{"x": rc.X, "y": rc.Y}
	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, rc.Session, "/double_tap", rc.workerBody(body))
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return nil, DeviceDoubleTapOutput{Success: false, X: rc.X, Y: rc.Y, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceDoubleTapOutput{
		Success: true, X: rc.X, Y: rc.Y, LatencyMs: latency,
	}, nil
}

type DeviceLongPressInput struct {
	Target       string `json:"target,omitempty" jsonschema:"Element to long-press. Use visible text ('Sign In button') or visual traits ('blue rectangle'). Auto-resolves via AI grounding."`
	X            *int   `json:"x,omitempty" jsonschema:"Raw X coordinate in device units (iOS points, Android and Web pixels); bypasses grounding"`
	Y            *int   `json:"y,omitempty" jsonschema:"Raw Y coordinate in device units (iOS points, Android and Web pixels); bypasses grounding"`
	DurationMs   int    `json:"duration_ms,omitempty" jsonschema:"Press duration in ms (default 1500)"`
	ScreenToken  string `json:"screen_token,omitempty" jsonschema:"Optional screen token from screenshot()."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceLongPressOutput = DeviceTapOutput

func (s *Server) handleDeviceLongPress(ctx context.Context, req *mcp.CallToolRequest, input DeviceLongPressInput) (*mcp.CallToolResult, DeviceLongPressOutput, error) {
	start := time.Now()
	rc, err := s.resolveCoordsWithAnchor(ctx, input.Target, input.X, input.Y, input.ScreenToken, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceLongPressOutput{Success: false, ErrorCode: deviceErrorCode(err), Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	dur := input.DurationMs
	if dur == 0 {
		dur = 1500
	}
	body := map[string]interface{}{"x": rc.X, "y": rc.Y, "duration_ms": dur}
	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, rc.Session, "/longpress", rc.workerBody(body))
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return nil, DeviceLongPressOutput{Success: false, X: rc.X, Y: rc.Y, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceLongPressOutput{
		Success: true, X: rc.X, Y: rc.Y, LatencyMs: latency,
	}, nil
}

type DeviceTypeInput struct {
	Target       string `json:"target,omitempty" jsonschema:"Element to type into (e.g. 'email input field')"`
	X            *int   `json:"x,omitempty" jsonschema:"Raw X coordinate in device units (iOS points, Android and Web pixels)"`
	Y            *int   `json:"y,omitempty" jsonschema:"Raw Y coordinate in device units (iOS points, Android and Web pixels)"`
	Text         string `json:"text,omitempty" jsonschema:"Text to type; mutually exclusive with text_env"`
	TextEnv      string `json:"text_env,omitempty" jsonschema:"Local environment variable name containing text to type; never pass its value"`
	ClearFirst   bool   `json:"clear_first,omitempty" jsonschema:"Clear field before typing (default true)"`
	ScreenToken  string `json:"screen_token,omitempty" jsonschema:"Optional screen token from screenshot()."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceTypeOutput = DeviceTapOutput

func (s *Server) handleDeviceType(ctx context.Context, req *mcp.CallToolRequest, input DeviceTypeInput) (*mcp.CallToolResult, DeviceTypeOutput, error) {
	if req != nil && req.Params != nil {
		var arguments map[string]json.RawMessage
		if json.Unmarshal(req.Params.Arguments, &arguments) == nil {
			_, hasText := arguments["text"]
			_, hasTextEnv := arguments["text_env"]
			if hasText && hasTextEnv {
				return nil, DeviceTypeOutput{Success: false, Error: "text and text_env are mutually exclusive"}, nil
			}
		}
	}
	text, err := devicesession.ResolveDeviceTypeText(input.Text, input.TextEnv)
	if err != nil {
		return nil, DeviceTypeOutput{Success: false, Error: err.Error()}, nil
	}
	start := time.Now()
	rc, err := s.resolveCoordsWithAnchor(ctx, input.Target, input.X, input.Y, input.ScreenToken, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceTypeOutput{Success: false, ErrorCode: deviceErrorCode(err), Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	clearFirst := true
	if req != nil && req.Params != nil {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(req.Params.Arguments, &raw); err == nil {
			if _, exists := raw["clear_first"]; exists {
				clearFirst = input.ClearFirst
			}
		}
	}
	body := map[string]interface{}{"x": rc.X, "y": rc.Y, "text": text, "clear_first": clearFirst}
	if input.TextEnv != "" {
		if rc.Session.Platform == "web" {
			body["password_only"] = true
		} else {
			body["redact_text"] = true
		}
	}
	response, err := s.sessionMgr.WorkerRequestOnSession(ctx, rc.Session, "/input", rc.workerBody(body))
	latency := float64(time.Since(start).Milliseconds())
	if err == nil && rc.Session.Platform == "web" {
		err = devicesession.EnsureWorkerActionSucceeded(response, "")
	}
	if err != nil {
		if input.TextEnv != "" && rc.Session.Platform != "web" {
			err = fmt.Errorf("device text input failed; inspect the session with device_doctor")
		}
		return nil, DeviceTypeOutput{Success: false, X: rc.X, Y: rc.Y, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceTypeOutput{
		Success: true, X: rc.X, Y: rc.Y, LatencyMs: latency,
	}, nil
}

type DeviceSwipeInput struct {
	Target       string `json:"target,omitempty" jsonschema:"Element to swipe from. Use visible text ('product list') or visual traits ('main content area'). Auto-resolves via AI grounding."`
	X            *int   `json:"x,omitempty" jsonschema:"Raw X coordinate in device units (iOS points, Android and Web pixels); bypasses grounding"`
	Y            *int   `json:"y,omitempty" jsonschema:"Raw Y coordinate in device units (iOS points, Android and Web pixels); bypasses grounding"`
	Direction    string `json:"direction" jsonschema:"Swipe direction: up, down, left, right. 'up' moves finger up (scrolls content down). REQUIRED."`
	DurationMs   int    `json:"duration_ms,omitempty" jsonschema:"Swipe duration in ms (default 500)"`
	ScreenToken  string `json:"screen_token,omitempty" jsonschema:"Optional screen token from screenshot()."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceSwipeOutput = DeviceTapOutput

func (s *Server) handleDeviceSwipe(ctx context.Context, req *mcp.CallToolRequest, input DeviceSwipeInput) (*mcp.CallToolResult, DeviceSwipeOutput, error) {
	if input.Direction == "" {
		return nil, DeviceSwipeOutput{Success: false, Error: "direction is required (up, down, left, right)",
			NextSteps: []devicesession.NextStep{{Tool: "screenshot", Reason: "See the screen and decide swipe direction"}},
		}, nil
	}
	validDirs := map[string]bool{"up": true, "down": true, "left": true, "right": true}
	if !validDirs[strings.ToLower(input.Direction)] {
		return nil, DeviceSwipeOutput{
			Success: false,
			Error:   fmt.Sprintf("invalid direction %q -- must be up, down, left, or right", input.Direction),
		}, nil
	}
	input.Direction = strings.ToLower(input.Direction)
	start := time.Now()
	rc, err := s.resolveCoordsWithAnchor(ctx, input.Target, input.X, input.Y, input.ScreenToken, input.SessionIndex, input.SessionID, "swipe")
	if err != nil {
		return nil, DeviceSwipeOutput{Success: false, ErrorCode: deviceErrorCode(err), Error: err.Error(),
			NextSteps: errorNextSteps(err),
		}, nil
	}

	dur := input.DurationMs
	if dur == 0 {
		dur = 500
	}
	body := map[string]interface{}{"x": rc.X, "y": rc.Y, "direction": input.Direction, "duration_ms": dur}
	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, rc.Session, "/swipe", rc.workerBody(body))
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return nil, DeviceSwipeOutput{Success: false, X: rc.X, Y: rc.Y, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceSwipeOutput{
		Success: true, X: rc.X, Y: rc.Y, LatencyMs: latency,
	}, nil
}

type DeviceDragInput struct {
	StartX       int    `json:"start_x" jsonschema:"Starting X coordinate"`
	StartY       int    `json:"start_y" jsonschema:"Starting Y coordinate"`
	EndX         int    `json:"end_x" jsonschema:"Ending X coordinate"`
	EndY         int    `json:"end_y" jsonschema:"Ending Y coordinate"`
	ScreenToken  string `json:"screen_token,omitempty" jsonschema:"Optional screen token from screenshot()."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceDragOutput struct {
	Success   bool                     `json:"success"`
	LatencyMs float64                  `json:"latency_ms"`
	Error     string                   `json:"error,omitempty"`
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceDrag(ctx context.Context, req *mcp.CallToolRequest, input DeviceDragInput) (*mcp.CallToolResult, DeviceDragOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceDragOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)
	start := time.Now()
	body := map[string]interface{}{"start_x": input.StartX, "start_y": input.StartY, "end_x": input.EndX, "end_y": input.EndY}
	if session.Platform == "web" && input.ScreenToken != "" {
		runtimeToken, tokenErr := s.sessionMgr.RuntimeScreenTokenForAnchor(session, input.ScreenToken)
		if tokenErr != nil {
			return nil, DeviceDragOutput{Success: false, Error: tokenErr.Error(), NextSteps: errorNextSteps(tokenErr)}, nil
		}
		body["screen_token"] = runtimeToken
	}
	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, session, "/drag", body)
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return nil, DeviceDragOutput{Success: false, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceDragOutput{
		Success: true, LatencyMs: latency,
	}, nil
}

type DevicePinchInput struct {
	Target       string  `json:"target,omitempty" jsonschema:"Element to pinch/zoom (grounded)"`
	X            *int    `json:"x,omitempty" jsonschema:"Raw X coordinate in device units (iOS points, Android and Web pixels); bypasses grounding"`
	Y            *int    `json:"y,omitempty" jsonschema:"Raw Y coordinate in device units (iOS points, Android and Web pixels); bypasses grounding"`
	Scale        float64 `json:"scale,omitempty" jsonschema:"Zoom scale (>1 zoom in, <1 zoom out). Default 2.0."`
	DurationMs   int     `json:"duration_ms,omitempty" jsonschema:"Pinch duration in ms (default 300)"`
	ScreenToken  string  `json:"screen_token,omitempty" jsonschema:"Optional screen token from screenshot()."`
	SessionIndex *int    `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string  `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DevicePinchOutput = DeviceTapOutput

func (s *Server) handleDevicePinch(ctx context.Context, req *mcp.CallToolRequest, input DevicePinchInput) (*mcp.CallToolResult, DevicePinchOutput, error) {
	start := time.Now()
	rc, err := s.resolveCoordsWithAnchor(ctx, input.Target, input.X, input.Y, input.ScreenToken, input.SessionIndex, input.SessionID, "pinch")
	if err != nil {
		return nil, DevicePinchOutput{Success: false, ErrorCode: deviceErrorCode(err), Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	scale := input.Scale
	if scale == 0 {
		scale = 2.0
	}
	durationMs := input.DurationMs
	if durationMs == 0 {
		durationMs = 300
	}
	body := map[string]interface{}{"x": rc.X, "y": rc.Y, "scale": scale, "duration_ms": durationMs}
	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, rc.Session, "/pinch", rc.workerBody(body))
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return nil, DevicePinchOutput{Success: false, X: rc.X, Y: rc.Y, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DevicePinchOutput{
		Success: true, X: rc.X, Y: rc.Y, LatencyMs: latency,
	}, nil
}

type DeviceClearTextInput struct {
	Target       string `json:"target,omitempty" jsonschema:"Element to clear (grounded)"`
	X            *int   `json:"x,omitempty" jsonschema:"Raw X coordinate in device units (iOS points, Android and Web pixels); bypasses grounding"`
	Y            *int   `json:"y,omitempty" jsonschema:"Raw Y coordinate in device units (iOS points, Android and Web pixels); bypasses grounding"`
	ScreenToken  string `json:"screen_token,omitempty" jsonschema:"Optional screen token from screenshot()."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceClearTextOutput = DeviceTapOutput

func (s *Server) handleDeviceClearText(ctx context.Context, req *mcp.CallToolRequest, input DeviceClearTextInput) (*mcp.CallToolResult, DeviceClearTextOutput, error) {
	start := time.Now()
	rc, err := s.resolveCoordsWithAnchor(ctx, input.Target, input.X, input.Y, input.ScreenToken, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceClearTextOutput{Success: false, ErrorCode: deviceErrorCode(err), Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	body := map[string]interface{}{"x": rc.X, "y": rc.Y}
	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, rc.Session, "/clear_text", rc.workerBody(body))
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return nil, DeviceClearTextOutput{Success: false, X: rc.X, Y: rc.Y, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceClearTextOutput{
		Success: true, X: rc.X, Y: rc.Y, LatencyMs: latency,
	}, nil
}

type DeviceWaitInput struct {
	DurationMs   int    `json:"duration_ms,omitempty" jsonschema:"Wait duration in milliseconds (default 1000)"`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceWaitOutput struct {
	Success    bool                     `json:"success"`
	DurationMs int                      `json:"duration_ms"`
	LatencyMs  float64                  `json:"latency_ms"`
	Error      string                   `json:"error,omitempty"`
	NextSteps  []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceWait(ctx context.Context, req *mcp.CallToolRequest, input DeviceWaitInput) (*mcp.CallToolResult, DeviceWaitOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceWaitOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	durationMs := input.DurationMs
	if durationMs == 0 {
		durationMs = 1000
	}
	if durationMs < 0 {
		return nil, DeviceWaitOutput{Success: false, Error: "duration_ms must be >= 0"}, nil
	}

	start := time.Now()
	body := map[string]int{"duration_ms": durationMs}
	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, session, "/wait", body)
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return nil, DeviceWaitOutput{Success: false, DurationMs: durationMs, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceWaitOutput{
		Success:    true,
		DurationMs: durationMs,
		LatencyMs:  latency,
		NextSteps: []devicesession.NextStep{
			{Tool: "screenshot", Reason: "Check the screen after waiting"},
		},
	}, nil
}

type DeviceBackInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceBackOutput struct {
	Success   bool                     `json:"success"`
	LatencyMs float64                  `json:"latency_ms"`
	Error     string                   `json:"error,omitempty"`
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceBack(ctx context.Context, req *mcp.CallToolRequest, input DeviceBackInput) (*mcp.CallToolResult, DeviceBackOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceBackOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	start := time.Now()
	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, session, "/back", nil)
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return nil, DeviceBackOutput{Success: false, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceBackOutput{
		Success:   true,
		LatencyMs: latency,
		NextSteps: []devicesession.NextStep{
			{Tool: "screenshot", Reason: "Verify navigation after back action"},
		},
	}, nil
}

type DeviceKeyInput struct {
	Key          string `json:"key" jsonschema:"Named key or Ctrl/Alt/Meta/Shift chord (for example Meta+K or Alt+ArrowLeft). Physical iPhones: ENTER/BACKSPACE only."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceKeyOutput struct {
	Success   bool                     `json:"success"`
	Key       string                   `json:"key,omitempty"`
	LatencyMs float64                  `json:"latency_ms"`
	Error     string                   `json:"error,omitempty"`
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceKey(ctx context.Context, req *mcp.CallToolRequest, input DeviceKeyInput) (*mcp.CallToolResult, DeviceKeyOutput, error) {
	if input.Key == "" {
		return nil, DeviceKeyOutput{Success: false, Error: "key is required"}, nil
	}

	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceKeyOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	key, err := devicesession.ParseDeviceKey(input.Key, session.Platform)
	if err != nil {
		return nil, DeviceKeyOutput{Success: false, Error: err.Error()}, nil
	}
	normalized := key.Key
	if len(key.Modifiers) > 0 {
		normalized = strings.Join(key.Modifiers, "+") + "+" + normalized
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	start := time.Now()
	_, err = s.sessionMgr.PressKeyOnSession(ctx, session, input.Key)
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return nil, DeviceKeyOutput{Success: false, Key: normalized, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceKeyOutput{
		Success:   true,
		Key:       normalized,
		LatencyMs: latency,
	}, nil
}

type DeviceShakeInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceShakeOutput struct {
	Success   bool                     `json:"success"`
	LatencyMs float64                  `json:"latency_ms"`
	Error     string                   `json:"error,omitempty"`
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceShake(ctx context.Context, req *mcp.CallToolRequest, input DeviceShakeInput) (*mcp.CallToolResult, DeviceShakeOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceShakeOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	start := time.Now()
	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, session, "/shake", nil)
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return nil, DeviceShakeOutput{Success: false, LatencyMs: latency, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceShakeOutput{
		Success:   true,
		LatencyMs: latency,
		NextSteps: []devicesession.NextStep{
			{Tool: "screenshot", Reason: "Verify shake-driven UI changes"},
		},
	}, nil
}

type ScreenshotInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to screenshot. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type ScreenshotOutput struct {
	Success     bool                     `json:"success"`
	LatencyMs   float64                  `json:"latency_ms"`
	ScreenToken string                   `json:"screen_token,omitempty"`
	ImagePath   string                   `json:"image_path,omitempty"`
	ErrorCode   string                   `json:"error_code,omitempty"`
	Error       string                   `json:"error,omitempty"`
	NextSteps   []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleScreenshot(ctx context.Context, req *mcp.CallToolRequest, input ScreenshotInput) (*mcp.CallToolResult, ScreenshotOutput, error) {
	if failure := s.refreshDevAuthentication(); failure != nil {
		return authenticationGateResult(failure), ScreenshotOutput{
			Success:   false,
			ErrorCode: string(failure.Code),
			Error:     failure.Message,
		}, nil
	}
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, ScreenshotOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)
	start := time.Now()
	imgBytes, err := s.sessionMgr.ScreenshotOnSession(ctx, session)
	latency := float64(time.Since(start).Milliseconds())
	if err != nil {
		return nil, ScreenshotOutput{Success: false, LatencyMs: latency, Error: err.Error(),
			NextSteps: errorNextSteps(err),
		}, nil
	}

	result := nativeImageResult(imgBytes)
	if session.Index == devicesession.UnattachedSessionIndex && session.Platform != "web" {
		return result, ScreenshotOutput{Success: true, LatencyMs: latency}, nil
	}
	screenToken := s.sessionMgr.MarkScreenshotAnchorWithImage(session.Index, imgBytes)
	imagePath, err := s.sessionMgr.PersistAnchorImage(session.Index, screenToken, imgBytes)
	if err != nil {
		return nil, ScreenshotOutput{Success: false, LatencyMs: latency, ScreenToken: screenToken, Error: fmt.Sprintf("failed to persist screenshot anchor: %v", err)}, nil
	}
	return result, ScreenshotOutput{
		Success: true, LatencyMs: latency, ScreenToken: screenToken, ImagePath: imagePath,
	}, nil
}

func nativeImageResult(imageBytes []byte) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.ImageContent{Data: imageBytes, MIMEType: "image/png"},
		},
	}
}

type InstallAppInput struct {
	ProjectDir     string `json:"project_dir,omitempty" jsonschema:"Customer project directory supplying Git context when no branch is chosen; automatic Git branch detection in each app's Build branches settings decides whether to use it or the app default branch. Omission uses REVYL_PROJECT_DIR when bound, never the MCP server's own checkout"`
	AppID          string `json:"app_id,omitempty" jsonschema:"App to resolve using the branch's default build or latest."`
	BranchName     string `json:"branch_name,omitempty" jsonschema:"Exact Revyl branch name; overrides the project's Git branch and the app default branch"`
	BuildSelection string `json:"build_selection,omitempty" jsonschema:"Build choice: inherit (Automatic: the branch's default build), latest, latest_all_branches (the newest build across all of the app's branches; no branch_name; ignores the project's Git branch), or pinned with build_version_id."`
	AppURL         string `json:"app_url,omitempty" jsonschema:"URL to download app from (.apk or .ipa). Provide this OR build_version_id."`
	BuildVersionID string `json:"build_version_id,omitempty" jsonschema:"Build version ID from a previous upload_build. The download URL is resolved automatically. Provide this OR app_url."`
	BundleID       string `json:"bundle_id,omitempty" jsonschema:"Bundle ID (auto-detected if omitted)"`
	Clean          bool   `json:"clean,omitempty" jsonschema:"Start the app with fresh data: uninstall the app (bundle_id, or the build's package) first, so its data, and on iOS the simulator keychain, are removed. A plain install keeps the app's data."`
	SessionIndex   *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID      string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type InstallAppOutput struct {
	AutoGitBranchEnabled *bool                    `json:"auto_git_branch_enabled,omitempty" jsonschema:"Whether automatic Git branch detection was enabled for this app when the build was selected"`
	GitBranchName        string                   `json:"git_branch_name,omitempty" jsonschema:"The project's Git branch the request sent, present only when it was consulted: branch_source is git_branch, or default_branch because that Git branch had no usable build"`
	BranchSource         api.BranchSource         `json:"branch_source,omitempty" jsonschema:"Where the branch came from: git_branch, default_branch, or explicit_branch (requested or saved). auto_git_branch_enabled=false means Git detection was disabled; default_branch with git_branch_name means the Git branch had no usable build. Omitted for an exact build or latest_all_branches"`
	BuildID              string                   `json:"build_id,omitempty"`
	BranchID             string                   `json:"branch_id,omitempty"`
	BranchName           string                   `json:"branch_name,omitempty"`
	Success              bool                     `json:"success"`
	BundleID             string                   `json:"bundle_id,omitempty"`
	CleanMethod          string                   `json:"clean_method,omitempty" jsonschema:"With clean: uninstall when the app was removed before installing, or clear_data when the device's worker predates uninstall or the bundle ID was unknown, so the installed app's data was cleared instead"`
	PreviousRemoved      *bool                    `json:"previous_install_removed,omitempty" jsonschema:"With clean: whether an installed copy was uninstalled first"`
	Error                string                   `json:"error,omitempty"`
	NextSteps            []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleInstallApp(ctx context.Context, req *mcp.CallToolRequest, input InstallAppInput) (*mcp.CallToolResult, InstallAppOutput, error) {
	appURL := normalizeOptionalToolInput(input.AppURL)
	buildVersionID := normalizeOptionalToolInput(input.BuildVersionID)
	bundleID := normalizeOptionalToolInput(input.BundleID)
	if appURL != "" && buildVersionID != "" {
		return nil, InstallAppOutput{Success: false, Error: "provide only one of app_url or build_version_id"}, nil
	}
	var session *devicesession.DeviceSession
	var err error
	if buildVersionID != "" {
		session, err = s.resolveToolSession(ctx, input.SessionIndex, input.SessionID, "install")
		if err != nil {
			return nil, InstallAppOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
		}
	}

	if appURL != "" && normalizeOptionalToolInput(input.AppID) != "" {
		return nil, InstallAppOutput{Success: false, Error: "provide only one of app_url or app_id"}, nil
	}
	if appURL == "" && buildVersionID == "" && normalizeOptionalToolInput(input.AppID) == "" {
		return nil, InstallAppOutput{Success: false, Error: "either app_url or build_version_id is required, or provide app_id to select a branch build"}, nil
	}
	gitBranchName := ""
	if appURL == "" && buildVersionID == "" && input.BranchName == "" &&
		api.BuildSelectionMode(input.BuildSelection) != api.BuildSelectionModeLatestAllBranches {
		var err error
		gitBranchName, err = s.detectGitBranch(ctx, input.ProjectDir)
		if err != nil {
			return nil, InstallAppOutput{Success: false, Error: err.Error()}, nil
		}
	}
	resolved, err := startdevice.ResolveStartArtifact(ctx, s.apiClient, startdevice.StartArtifactOptions{
		AppID: normalizeOptionalToolInput(input.AppID), BuildVersionID: buildVersionID,
		AppURL: appURL, AppPackage: bundleID, BranchName: input.BranchName, BuildSelection: input.BuildSelection,
		GitBranchName: gitBranchName,
	})
	if err != nil {
		return nil, InstallAppOutput{Success: false, Error: err.Error()}, nil
	}
	appURL, bundleID = resolved.AppURL, resolved.AppPackage
	if resolved.BuildID == "" {
		if validated, vErr := validateExternalURL(appURL); vErr != nil {
			return nil, InstallAppOutput{Success: false, Error: fmt.Sprintf("rejected app_url: %v", vErr)}, nil
		} else {
			appURL = validated
		}
	}

	if session == nil {
		session, err = s.resolveToolSession(ctx, input.SessionIndex, input.SessionID, "install")
		if err != nil {
			return nil, InstallAppOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
		}
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	body := map[string]string{"app_url": appURL}
	if resolved.BuildID != "" {
		body["build_id"] = resolved.BuildID
	}
	if bundleID != "" {
		body["bundle_id"] = bundleID
	}
	var respBody []byte
	runInstall := func() (string, error) {
		var installErr error
		respBody, installErr = s.sessionMgr.WorkerRequestOnSession(ctx, session, "/install", body)
		if installErr != nil {
			return "", installErr
		}
		var installed struct {
			BundleID string `json:"bundle_id"`
		}
		_ = json.Unmarshal(respBody, &installed)
		return installed.BundleID, devicesession.EnsureWorkerActionSucceeded(respBody, "install")
	}
	var cleanOutcome *devicesession.CleanInstallOutcome
	if input.Clean {
		cleanOutcome, err = s.sessionMgr.CleanInstallOnSession(ctx, session, bundleID, runInstall)
	} else {
		_, err = runInstall()
	}
	if err != nil {
		return nil, InstallAppOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	var resp struct {
		Success     bool   `json:"Success"`
		BundleID    string `json:"bundle_id"`
		PackageName string `json:"package_name"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil {
		truncated := string(respBody)
		if len(truncated) > 200 {
			truncated = truncated[:200] + "..."
		}
		return nil, InstallAppOutput{
			Success:   false,
			Error:     fmt.Sprintf("failed to parse worker response: %v (body: %s)", err, truncated),
			NextSteps: errorNextSteps(err),
		}, nil
	}

	detectedBundleID := resp.BundleID
	if detectedBundleID == "" {
		detectedBundleID = resp.PackageName
	}
	if detectedBundleID == "" {
		detectedBundleID = bundleID
	}

	output := InstallAppOutput{Success: resp.Success, BundleID: detectedBundleID, BuildID: resolved.BuildID, BranchID: resolved.BranchID, BranchName: resolved.BranchName, BranchSource: resolved.BranchSource, GitBranchName: resolved.GitBranchName, AutoGitBranchEnabled: resolved.AutoGitBranchEnabled}
	if cleanOutcome != nil {
		output.CleanMethod = cleanOutcome.Method
		output.PreviousRemoved = &cleanOutcome.PreviousInstallRemoved
	}
	if resp.Success {
		launchReason := "Launch the installed app"
		if detectedBundleID != "" {
			launchReason = fmt.Sprintf("Launch the installed app (bundle_id=%q)", detectedBundleID)
		}
		output.NextSteps = []devicesession.NextStep{
			{Tool: "launch_app", Reason: launchReason},
			{Tool: "screenshot", Reason: "See the device screen"},
		}
	} else {
		output.Error = "install reported failure"
		output.NextSteps = []devicesession.NextStep{
			{Tool: "screenshot", Reason: "See the device screen for errors"},
		}
	}
	return nil, output, nil
}

type DeviceUninstallAppInput struct {
	BundleID     string `json:"bundle_id,omitempty" jsonschema:"Bundle ID or package name to uninstall. Omit to remove the app this session installed."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceUninstallAppOutput struct {
	Success      bool                     `json:"success"`
	BundleID     string                   `json:"bundle_id,omitempty"`
	WasInstalled bool                     `json:"was_installed"`
	Error        string                   `json:"error,omitempty"`
	NextSteps    []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceUninstallApp(ctx context.Context, req *mcp.CallToolRequest, input DeviceUninstallAppInput) (*mcp.CallToolResult, DeviceUninstallAppOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceUninstallAppOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	result, err := s.sessionMgr.UninstallAppOnSession(ctx, session, input.BundleID)
	if err != nil {
		return nil, DeviceUninstallAppOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	return nil, DeviceUninstallAppOutput{
		Success:      true,
		BundleID:     result.BundleID,
		WasInstalled: result.WasInstalled,
		NextSteps: []devicesession.NextStep{
			{Tool: "install_app", Reason: "Install the app again; it starts with fresh data"},
		},
	}, nil
}

type LaunchAppInput struct {
	BundleID        string            `json:"bundle_id,omitempty" jsonschema:"App bundle ID to launch. Omit to launch the app this session installed — prefer omitting it over guessing an ID."`
	LaunchEnv       map[string]string `json:"launch_env,omitempty" jsonschema:"Launch environment variables for this launch only, as KEY to value, merged over the session's by key. The app restarts so they apply. Values appear in this conversation, so keep secrets out."`
	LaunchArguments []string          `json:"launch_arguments,omitempty" jsonschema:"Non-secret iOS app argument tokens for this launch only, appended after the session's in exact order. The app restarts so they apply."`
	SessionIndex    *int              `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID       string            `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type LaunchAppOutput struct {
	Success   bool                     `json:"success"`
	Error     string                   `json:"error,omitempty"`
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleLaunchApp(ctx context.Context, req *mcp.CallToolRequest, input LaunchAppInput) (*mcp.CallToolResult, LaunchAppOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, LaunchAppOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	request := api.DeviceLaunchRequest{
		BundleID:        strings.TrimSpace(input.BundleID),
		LaunchEnvVars:   input.LaunchEnv,
		LaunchArguments: input.LaunchArguments,
	}
	argumentNames := []string{}
	for _, argument := range []struct {
		name   string
		passed bool
	}{
		{"bundle_id", request.BundleID != ""},
		{"launch_arguments", len(request.LaunchArguments) > 0},
		{"launch_env", len(request.LaunchEnvVars) > 0},
		{"session_id", input.SessionID != ""},
		{"session_index", input.SessionIndex != nil},
	} {
		if argument.passed {
			argumentNames = append(argumentNames, argument.name)
		}
	}
	analytics.SetMCPToolCallProperties(ctx, map[string]interface{}{"argument_names": argumentNames})
	respBody, err := s.sessionMgr.LaunchAppOnSession(ctx, session, request)
	if err != nil {
		return nil, LaunchAppOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	if err := devicesession.EnsureWorkerActionSucceeded(respBody, "launch"); err != nil {
		return nil, LaunchAppOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, LaunchAppOutput{
		Success: true,
		NextSteps: []devicesession.NextStep{
			{Tool: "screenshot", Reason: "See the launched app"},
		},
	}, nil
}

type GetSessionInfoInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to query. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type GetSessionInfoOutput struct {
	Active    bool   `json:"active"`
	SessionID string `json:"session_id,omitempty"`
	// SessionIndex is omitted when this server does not track the session,
	// because no local index selects it.
	SessionIndex  *int    `json:"session_index,omitempty"`
	Platform      string  `json:"platform,omitempty"`
	DeviceModel   string  `json:"device_model,omitempty"`
	OsVersion     string  `json:"os_version,omitempty"`
	ViewerURL     string  `json:"viewer_url,omitempty"`
	WhepURL       string  `json:"whep_url,omitempty"`
	UptimeSeconds float64 `json:"uptime_seconds,omitempty"`
	IdleSeconds   float64 `json:"idle_seconds,omitempty"`
	// IdleTimeoutSeconds is the auto-stop threshold; tracked device activity resets the idle timer.
	IdleTimeoutSeconds float64                  `json:"idle_timeout_seconds,omitempty"`
	LastActivityAt     string                   `json:"last_activity_at,omitempty"`
	TotalSessions      int                      `json:"total_sessions"`
	Error              string                   `json:"error,omitempty"`
	NextSteps          []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleGetSessionInfo(ctx context.Context, req *mcp.CallToolRequest, input GetSessionInfoInput) (*mcp.CallToolResult, GetSessionInfoOutput, error) {
	s.syncSessionsBestEffort(ctx)
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, GetSessionInfoOutput{
			Active:        false,
			TotalSessions: s.sessionMgr.SessionCount(),
			Error:         err.Error(),
			NextSteps:     errorNextSteps(err),
		}, nil
	}

	var sessionIndex *int
	if session.Index != devicesession.UnattachedSessionIndex {
		sessionIndex = &session.Index
	}
	now := time.Now()
	return nil, GetSessionInfoOutput{
		Active:             true,
		SessionID:          session.SessionID,
		SessionIndex:       sessionIndex,
		Platform:           session.Platform,
		DeviceModel:        session.DeviceModel,
		OsVersion:          session.OsVersion,
		ViewerURL:          session.ViewerURL,
		WhepURL:            stringValue(session.WhepURL),
		UptimeSeconds:      now.Sub(session.StartedAt).Seconds(),
		IdleSeconds:        now.Sub(session.LastActivity).Seconds(),
		IdleTimeoutSeconds: session.IdleTimeout.Seconds(),
		LastActivityAt:     session.LastActivity.UTC().Format(time.RFC3339),
		TotalSessions:      s.sessionMgr.SessionCount(),
		NextSteps: []devicesession.NextStep{
			{Tool: "screenshot", Reason: "Re-anchor on the current screen before taking action"},
		},
	}, nil
}

type DeviceDoctorInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to diagnose. Omit to diagnose the active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID to diagnose. Wins over session_index; omit both to diagnose the active session."`
}

func (s *Server) handleDeviceDoctor(ctx context.Context, req *mcp.CallToolRequest, input DeviceDoctorInput) (*mcp.CallToolResult, devicesession.DeviceDoctorOutput, error) {
	var checks []devicesession.DiagnosticCheck
	allPassed := true

	_, err := s.apiClient.ValidateAPIKey(ctx)
	if err != nil {
		checks = append(checks, devicesession.DiagnosticCheck{Name: "auth", Status: "fail", Detail: err.Error(), Fix: "Set REVYL_API_KEY or run 'revyl auth login'"})
		allPassed = false
	} else {
		checks = append(checks, devicesession.DiagnosticCheck{Name: "auth", Status: "pass"})
	}

	session := s.sessionMgr.GetActive()
	var sessionErr error
	if input.SessionIndex != nil || strings.TrimSpace(input.SessionID) != "" {
		session, sessionErr = s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	}
	switch {
	case sessionErr != nil:
		checks = append(checks, devicesession.DiagnosticCheck{Name: "session", Status: "fail", Detail: sessionErr.Error(), Fix: "Call list_device_sessions() to see live sessions and their IDs"})
		allPassed = false
	case session == nil:
		checks = append(checks, devicesession.DiagnosticCheck{Name: "session", Status: "none", Detail: "No active session", Fix: "Call start_device_session(platform='android')"})
	default:
		checks = append(checks, devicesession.DiagnosticCheck{Name: "session", Status: "pass", Detail: fmt.Sprintf("platform=%s, uptime=%.0fs", session.Platform, time.Since(session.StartedAt).Seconds())})

		respBytes, werr := s.sessionMgr.WorkerRequestOnSession(ctx, session, "/health", nil)
		if werr != nil {
			checks = append(checks, devicesession.DiagnosticCheck{Name: "worker", Status: "fail", Detail: werr.Error(), Fix: "stop_device_session() and start a new one"})
			allPassed = false
		} else {
			checks = append(checks, devicesession.DiagnosticCheck{Name: "worker", Status: "pass"})

			status, detail := devicesession.DoctorDeviceHealth(session.Platform, respBytes)
			deviceCheck := devicesession.DiagnosticCheck{Name: "device", Status: status, Detail: detail}
			switch status {
			case "fail":
				deviceCheck.Fix = "stop_device_session() and start a new one"
				allPassed = false
			case "unknown":
				deviceCheck.Fix = "Call screenshot() to confirm the device responds"
			}
			checks = append(checks, deviceCheck)
		}
	}

	checks = append(checks, devicesession.DiagnosticCheck{Name: "cli_version", Status: "info", Detail: s.version})
	checks = append(checks, devicesession.DiagnosticCheck{Name: "mcp_dev_mode", Status: "info", Detail: fmt.Sprintf("%t", s.devMode)})
	checks = append(checks, devicesession.DiagnosticCheck{Name: "mcp_backend_url", Status: "info", Detail: config.GetBackendURL(s.devMode)})
	if s.workDir != "" {
		checks = append(checks, devicesession.DiagnosticCheck{Name: "mcp_workdir", Status: "info", Detail: s.workDir})
	}
	if exePath, exeErr := os.Executable(); exeErr == nil && exePath != "" {
		checks = append(checks, devicesession.DiagnosticCheck{Name: "mcp_binary", Status: "info", Detail: exePath})
	}

	persistPath := ""
	if s.sessionMgr.WorkDir() != "" {
		persistPath = s.sessionMgr.WorkDir() + "/.revyl/device-sessions.json"
		if _, fErr := os.Stat(persistPath); fErr == nil {
			checks = append(checks, devicesession.DiagnosticCheck{Name: "persist_file", Status: "pass", Detail: persistPath})
		} else {
			checks = append(checks, devicesession.DiagnosticCheck{Name: "persist_file", Status: "none", Detail: "No persisted session file"})
		}
	}

	apiKeyMasked := maskValue(auth.EnvironmentAPIKeyValue())
	checks = append(checks, devicesession.DiagnosticCheck{Name: "env_api_key", Status: "info", Detail: apiKeyMasked})
	checks = append(checks, devicesession.DiagnosticCheck{Name: "env_local", Status: "info", Detail: envOrDefault("LOCAL", "false")})

	tips := []string{
		"If worker is unreachable, stop and start a new session.",
		"If grounding fails, try a more specific target description.",
		"Sessions auto-stop after the idle timeout (default 15 min). Use get_session_info() to check idle_seconds vs idle_timeout_seconds.",
		"Use screenshot() before every action to see the current screen state.",
	}

	output := devicesession.DeviceDoctorOutput{Checks: checks, AllPassed: allPassed, TroubleshootTips: tips}
	if sessionErr != nil {
		output.Error = sessionErr.Error()
		output.NextSteps = errorNextSteps(sessionErr)
		return &mcp.CallToolResult{IsError: true}, output, nil
	}
	if allPassed {
		output.NextSteps = []devicesession.NextStep{
			{Tool: "screenshot", Reason: "Everything looks good -- see the device screen"},
		}
	} else {
		output.NextSteps = []devicesession.NextStep{
			{Tool: "device_doctor", Reason: "Re-run diagnostics after fixing issues"},
		}
	}
	return nil, output, nil
}

func maskEnv(key string) string {
	return maskValue(os.Getenv(key))
}

func maskValue(val string) string {
	if val == "" {
		return "(not set)"
	}
	return "(set)"
}

func envOrDefault(key, def string) string {
	val := os.Getenv(key)
	if val == "" {
		return def
	}
	return val
}

type ListDeviceSessionsInput struct{}

type ListDeviceSessionsSessionItem struct {
	SessionID          string  `json:"session_id"`
	Index              int     `json:"index"`
	Platform           string  `json:"platform"`
	Status             string  `json:"status"`
	Uptime             float64 `json:"uptime_seconds"`
	IdleSeconds        float64 `json:"idle_seconds,omitempty"`
	IdleTimeoutSeconds float64 `json:"idle_timeout_seconds,omitempty"`
	Active             bool    `json:"active"`
	WhepURL            string  `json:"whep_url,omitempty"`
}

type ListDeviceSessionsOutput struct {
	Sessions    []ListDeviceSessionsSessionItem `json:"sessions"`
	ActiveIndex int                             `json:"active_index"`
	NextSteps   []devicesession.NextStep        `json:"next_steps,omitempty"`
}

func (s *Server) handleListDeviceSessions(ctx context.Context, req *mcp.CallToolRequest, input ListDeviceSessionsInput) (*mcp.CallToolResult, ListDeviceSessionsOutput, error) {
	s.syncSessionsBestEffort(ctx)
	sessions := s.sessionMgr.ListSessions()
	activeIdx := s.sessionMgr.ActiveIndex()

	items := make([]ListDeviceSessionsSessionItem, 0, len(sessions))
	for _, sess := range sessions {
		items = append(items, ListDeviceSessionsSessionItem{
			SessionID:          sess.SessionID,
			Index:              sess.Index,
			Platform:           sess.Platform,
			Status:             "running",
			Uptime:             time.Since(sess.StartedAt).Seconds(),
			IdleSeconds:        time.Since(sess.LastActivity).Seconds(),
			IdleTimeoutSeconds: sess.IdleTimeout.Seconds(),
			Active:             sess.Index == activeIdx,
			WhepURL:            stringValue(sess.WhepURL),
		})
	}

	output := ListDeviceSessionsOutput{
		Sessions:    items,
		ActiveIndex: activeIdx,
	}

	if len(sessions) == 0 {
		output.NextSteps = []devicesession.NextStep{
			{Tool: "start_device_session", Params: "platform=\"android\"", Reason: "No sessions -- start one"},
		}
	} else {
		output.NextSteps = []devicesession.NextStep{
			{Tool: "screenshot", Reason: "See the active session's screen"},
		}
	}

	var labels []string
	for _, session := range sessions {
		label := devicesession.SessionDisplayLabel(session)
		if label != session.Platform {
			labels = append(labels, fmt.Sprintf("Session %d: %s", session.Index, label))
		}
	}
	if len(labels) > 0 {
		data, err := json.Marshal(output)
		if err != nil {
			return nil, output, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{
			&mcp.TextContent{Text: string(data)},
			&mcp.TextContent{Text: strings.Join(labels, "\n")},
		}}, output, nil
	}

	return nil, output, nil
}

type SwitchDeviceSessionInput struct {
	Index int `json:"index" jsonschema:"Session index to switch to (REQUIRED)"`
}

type SwitchDeviceSessionOutput struct {
	Success   bool                     `json:"success"`
	Index     int                      `json:"index"`
	Platform  string                   `json:"platform,omitempty"`
	Error     string                   `json:"error,omitempty"`
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleSwitchDeviceSession(ctx context.Context, req *mcp.CallToolRequest, input SwitchDeviceSessionInput) (*mcp.CallToolResult, SwitchDeviceSessionOutput, error) {
	if err := s.sessionMgr.SetActive(input.Index); err != nil {
		return nil, SwitchDeviceSessionOutput{Success: false, Error: err.Error()}, nil
	}

	session := s.sessionMgr.GetSession(input.Index)
	platform := ""
	if session != nil {
		platform = session.Platform
		s.sessionMgr.ClearScreenshotAnchor(session.Index)
	}

	return nil, SwitchDeviceSessionOutput{
		Success:  true,
		Index:    input.Index,
		Platform: platform,
		NextSteps: []devicesession.NextStep{
			{Tool: "screenshot", Reason: "See the newly active session's screen"},
		},
	}, nil
}

type DeviceGoHomeInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceGoHomeOutput struct {
	Success   bool                     `json:"success"`
	Error     string                   `json:"error,omitempty"`
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceGoHome(ctx context.Context, req *mcp.CallToolRequest, input DeviceGoHomeInput) (*mcp.CallToolResult, DeviceGoHomeOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceGoHomeOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, session, "/go_home", nil)
	if err != nil {
		return nil, DeviceGoHomeOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceGoHomeOutput{
		Success: true,
		NextSteps: []devicesession.NextStep{
			{Tool: "screenshot", Reason: "See the home screen"},
		},
	}, nil
}

type DeviceKillAppInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceKillAppOutput struct {
	Success   bool                     `json:"success"`
	Error     string                   `json:"error,omitempty"`
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceKillApp(ctx context.Context, req *mcp.CallToolRequest, input DeviceKillAppInput) (*mcp.CallToolResult, DeviceKillAppOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceKillAppOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, session, "/kill_app", nil)
	if err != nil {
		return nil, DeviceKillAppOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceKillAppOutput{
		Success: true,
		NextSteps: []devicesession.NextStep{
			{Tool: "screenshot", Reason: "See the device screen after killing the app"},
		},
	}, nil
}

type DeviceOpenAppInput struct {
	App          string `json:"app" jsonschema:"System app name (e.g. 'settings', 'safari', 'chrome') or raw bundle ID (REQUIRED)"`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceOpenAppOutput struct {
	Success   bool                     `json:"success"`
	App       string                   `json:"app,omitempty"`
	BundleID  string                   `json:"bundle_id,omitempty"`
	Error     string                   `json:"error,omitempty"`
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceOpenApp(ctx context.Context, req *mcp.CallToolRequest, input DeviceOpenAppInput) (*mcp.CallToolResult, DeviceOpenAppOutput, error) {
	if input.App == "" {
		return nil, DeviceOpenAppOutput{Success: false, Error: "app is required (e.g. 'settings', 'safari', or a raw bundle ID)"}, nil
	}
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceOpenAppOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	bundleID := devicesession.ResolveSystemApp(session.Platform, input.App)
	body := map[string]string{"bundle_id": bundleID}
	respBody, err := s.sessionMgr.WorkerRequestOnSession(ctx, session, "/launch", body)
	if err != nil {
		return nil, DeviceOpenAppOutput{Success: false, App: input.App, BundleID: bundleID, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	if err := devicesession.EnsureWorkerActionSucceeded(respBody, "launch"); err != nil {
		return nil, DeviceOpenAppOutput{Success: false, App: input.App, BundleID: bundleID, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceOpenAppOutput{
		Success:  true,
		App:      input.App,
		BundleID: bundleID,
		NextSteps: []devicesession.NextStep{
			{Tool: "screenshot", Reason: "See the opened app"},
		},
	}, nil
}

type DeviceNavigateInput struct {
	URL          string `json:"url" jsonschema:"URL or deep link to open on the device (REQUIRED)"`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceNavigateOutput struct {
	Success    bool                     `json:"success"`
	URL        string                   `json:"url,omitempty"`
	StatusCode *int                     `json:"status_code,omitempty"`
	ErrorCode  string                   `json:"error_code,omitempty"`
	Error      string                   `json:"error,omitempty"`
	NextSteps  []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceNavigate(ctx context.Context, req *mcp.CallToolRequest, input DeviceNavigateInput) (*mcp.CallToolResult, DeviceNavigateOutput, error) {
	if failure := s.refreshDevAuthentication(); failure != nil {
		return authenticationGateResult(failure), DeviceNavigateOutput{
			Success:   false,
			ErrorCode: string(failure.Code),
			Error:     failure.Message,
		}, nil
	}
	if input.URL == "" {
		return nil, DeviceNavigateOutput{Success: false, Error: "url is required"}, nil
	}
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceNavigateOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	body := map[string]string{"url": input.URL}
	respBody, err := s.sessionMgr.WorkerRequestOnSession(ctx, session, "/open_url", body)
	if err != nil {
		return nil, DeviceNavigateOutput{Success: false, URL: input.URL, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	if err := devicesession.EnsureWorkerNavigationSucceeded(respBody, session.Platform); err != nil {
		return nil, DeviceNavigateOutput{Success: false, URL: input.URL, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ClearScreenshotAnchor(session.Index)

	return nil, DeviceNavigateOutput{
		Success:    true,
		URL:        input.URL,
		StatusCode: devicesession.WorkerNavigationStatusCode(respBody, session.Platform),
		NextSteps: []devicesession.NextStep{
			{Tool: "screenshot", Reason: "See what loaded"},
		},
	}, nil
}

type DeviceSetLocationInput struct {
	Latitude     float64 `json:"latitude" jsonschema:"Latitude (-90 to 90, REQUIRED)"`
	Longitude    float64 `json:"longitude" jsonschema:"Longitude (-180 to 180, REQUIRED)"`
	SessionIndex *int    `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string  `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceSetLocationOutput struct {
	Success   bool                     `json:"success"`
	Latitude  float64                  `json:"latitude,omitempty"`
	Longitude float64                  `json:"longitude,omitempty"`
	Error     string                   `json:"error,omitempty"`
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceSetLocation(ctx context.Context, req *mcp.CallToolRequest, input DeviceSetLocationInput) (*mcp.CallToolResult, DeviceSetLocationOutput, error) {
	if input.Latitude < -90 || input.Latitude > 90 {
		return nil, DeviceSetLocationOutput{Success: false, Error: fmt.Sprintf("latitude must be between -90 and 90, got %f", input.Latitude)}, nil
	}
	if input.Longitude < -180 || input.Longitude > 180 {
		return nil, DeviceSetLocationOutput{Success: false, Error: fmt.Sprintf("longitude must be between -180 and 180, got %f", input.Longitude)}, nil
	}
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceSetLocationOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	body := map[string]float64{"latitude": input.Latitude, "longitude": input.Longitude}
	_, err = s.sessionMgr.WorkerRequestOnSession(ctx, session, "/set_location", body)
	if err != nil {
		return nil, DeviceSetLocationOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceSetLocationOutput{
		Success:   true,
		Latitude:  input.Latitude,
		Longitude: input.Longitude,
		NextSteps: []devicesession.NextStep{
			{Tool: "screenshot", Reason: "Verify the location change"},
		},
	}, nil
}

type DeviceDownloadFileInput struct {
	URL          string `json:"url" jsonschema:"URL to download file from (REQUIRED)"`
	Filename     string `json:"filename,omitempty" jsonschema:"Optional destination filename on the device."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceDownloadFileOutput struct {
	Success    bool                     `json:"success"`
	URL        string                   `json:"url,omitempty"`
	Filename   string                   `json:"filename,omitempty"`
	DevicePath string                   `json:"device_path,omitempty"`
	Error      string                   `json:"error,omitempty"`
	NextSteps  []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handleDeviceDownloadFile(ctx context.Context, req *mcp.CallToolRequest, input DeviceDownloadFileInput) (*mcp.CallToolResult, DeviceDownloadFileOutput, error) {
	rawURL, err := normalizeRequiredToolInput(input.URL, "url")
	if err != nil {
		return nil, DeviceDownloadFileOutput{Success: false, Error: err.Error()}, nil
	}
	url, err := validateExternalURL(rawURL)
	if err != nil {
		return nil, DeviceDownloadFileOutput{Success: false, Error: fmt.Sprintf("rejected url: %v", err)}, nil
	}
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, DeviceDownloadFileOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}
	s.sessionMgr.ResetIdleTimer(session.Index)

	response, err := s.sessionMgr.DownloadFileOnSession(
		ctx,
		session,
		devicesession.DeviceDownloadFileRequest{
			URL:      url,
			Filename: normalizeOptionalToolInput(input.Filename),
		},
	)
	if err != nil {
		return nil, DeviceDownloadFileOutput{Success: false, URL: url, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
	}

	return nil, DeviceDownloadFileOutput{
		Success:    response.Success,
		URL:        url,
		Filename:   normalizeOptionalToolInput(input.Filename),
		DevicePath: response.DevicePath,
		Error:      response.Error,
		NextSteps: []devicesession.NextStep{
			{Tool: "screenshot", Reason: "Verify the file was downloaded"},
		},
	}, nil
}

type GetSessionReportInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index (omit for active session)"`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type GetSessionReportOutput struct {
	Success       bool                            `json:"success"`
	SessionID     string                          `json:"session_id,omitempty"`
	ReportURL     string                          `json:"report_url,omitempty"`
	SessionStatus string                          `json:"session_status,omitempty"`
	Platform      string                          `json:"platform,omitempty"`
	DeviceModel   string                          `json:"device_model,omitempty"`
	TotalSteps    int                             `json:"total_steps"`
	PassedSteps   int                             `json:"passed_steps"`
	FailedSteps   int                             `json:"failed_steps"`
	VideoURL      string                          `json:"video_url,omitempty"`
	Steps         []api.ReportContextStepResponse `json:"steps,omitzero"`
	Error         string                          `json:"error,omitempty"`
	NextSteps     []devicesession.NextStep        `json:"next_steps,omitempty"`
}

func (s *Server) handleGetSessionReport(ctx context.Context, req *mcp.CallToolRequest, input GetSessionReportInput) (*mcp.CallToolResult, GetSessionReportOutput, error) {
	sessionID := strings.TrimSpace(input.SessionID)
	if sessionID != "" && input.SessionIndex == nil {
		s.recordSessionTargetMode(ctx, nil, sessionID)
	} else {
		session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
		if err != nil {
			return nil, GetSessionReportOutput{Success: false, Error: err.Error(), NextSteps: errorNextSteps(err)}, nil
		}
		sessionID = session.SessionID
	}

	envelope, err := s.apiClient.GetReportBySession(ctx, sessionID, true, true, false)
	if err != nil {
		return nil, GetSessionReportOutput{
			Success:   false,
			SessionID: sessionID,
			Error:     fmt.Sprintf("No report available: %v", err),
			NextSteps: []devicesession.NextStep{
				{Tool: "screenshot", Reason: "Session may still be active - take a screenshot to verify"},
			},
		}, nil
	}
	r := envelope.Report
	out := GetSessionReportOutput{
		Success:   true,
		SessionID: sessionID,
		Steps:     []api.ReportContextStepResponse{},
	}
	if r.ReportUrl != nil {
		out.ReportURL = *r.ReportUrl
	}
	if r.SessionStatus != nil {
		out.SessionStatus = *r.SessionStatus
	}
	if r.Platform != nil {
		out.Platform = *r.Platform
	}
	if r.DeviceModel != nil {
		out.DeviceModel = *r.DeviceModel
	}
	if r.TotalSteps != nil {
		out.TotalSteps = *r.TotalSteps
	}
	if r.PassedSteps != nil {
		out.PassedSteps = *r.PassedSteps
	}
	if r.FailedSteps != nil {
		out.FailedSteps = *r.FailedSteps
	}
	if r.VideoUrl != nil {
		out.VideoURL = *r.VideoUrl
	}
	if r.Steps != nil {
		out.Steps = *r.Steps
	}
	return nil, out, nil
}

type PollPerformanceMetricsInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to query. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
	Cursor       string `json:"cursor,omitempty" jsonschema:"Opaque cursor from a previous response. Use '0' for the first call."`
	Limit        int    `json:"limit,omitempty" jsonschema:"Maximum number of samples to return. Default 100."`
}

type PollPerformanceMetricsOutput struct {
	devicesession.PerfPollResponse
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handlePollPerformanceMetrics(ctx context.Context, req *mcp.CallToolRequest, input PollPerformanceMetricsInput) (*mcp.CallToolResult, PollPerformanceMetricsOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, PollPerformanceMetricsOutput{
			PerfPollResponse: devicesession.PerfPollResponse{Success: false},
			NextSteps: []devicesession.NextStep{
				{Tool: "start_device_session", Reason: "No active session to poll metrics from"},
			},
		}, nil
	}

	cursor := input.Cursor
	if cursor == "" {
		cursor = "0"
	}
	limit := input.Limit
	if limit <= 0 {
		limit = 100
	}

	resp, pollErr := s.sessionMgr.PollPerformanceMetricsOnSession(ctx, session, cursor, limit)
	if pollErr != nil {
		return nil, PollPerformanceMetricsOutput{
			PerfPollResponse: devicesession.PerfPollResponse{
				Success:    false,
				Platform:   session.Platform,
				NextCursor: cursor,
			},
		}, fmt.Errorf("poll failed: %w", pollErr)
	}

	output := PollPerformanceMetricsOutput{
		PerfPollResponse: *resp,
	}
	if len(resp.Items) > 0 {
		output.NextSteps = []devicesession.NextStep{
			{Tool: "poll_performance_metrics", Params: fmt.Sprintf("cursor=\"%s\"", resp.NextCursor), Reason: "Continue polling for new samples"},
		}
	}
	return nil, output, nil
}

// These types are shared between the MCP handlers below and the
// `revyl device state ...` CLI subcommands in cmd/revyl/device_state.go,
// so adding a field once threads through both surfaces.

type DeviceStateSessionInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to target. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

type DeviceStateListInput = DeviceStateSessionInput

func (s *Server) handleDeviceStateList(ctx context.Context, req *mcp.CallToolRequest, input DeviceStateListInput) (*mcp.CallToolResult, devicesession.DeviceStateListOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, devicesession.DeviceStateListOutput{Success: false, Error: err.Error()}, nil
	}
	body, err := s.sessionMgr.WorkerRequestOnSession(ctx, session, "/device_state/list", nil)
	if err != nil {
		return nil, devicesession.DeviceStateListOutput{Success: false, Error: err.Error()}, nil
	}
	var out devicesession.DeviceStateListOutput
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, devicesession.DeviceStateListOutput{Success: false, Error: fmt.Sprintf("decode: %v", err)}, nil
	}
	return nil, out, nil
}

type DeviceStateSnapshotInput = DeviceStateSessionInput

func (s *Server) handleDeviceStateSnapshot(ctx context.Context, req *mcp.CallToolRequest, input DeviceStateSnapshotInput) (*mcp.CallToolResult, devicesession.DeviceStateSnapshotOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, devicesession.DeviceStateSnapshotOutput{Success: false, Error: err.Error()}, nil
	}
	body, err := s.sessionMgr.WorkerRequestOnSession(ctx, session, "/device_state/snapshot", map[string]any{})
	if err != nil {
		return nil, devicesession.DeviceStateSnapshotOutput{Success: false, Error: err.Error()}, nil
	}
	var out devicesession.DeviceStateSnapshotOutput
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, devicesession.DeviceStateSnapshotOutput{Success: false, Error: fmt.Sprintf("decode: %v", err)}, nil
	}
	return nil, out, nil
}

type DeviceStateDiffInput struct {
	SnapshotID   string `json:"snapshot_id" jsonschema:"Snapshot id returned by device_state_snapshot (REQUIRED)."`
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

func (s *Server) handleDeviceStateDiff(ctx context.Context, req *mcp.CallToolRequest, input DeviceStateDiffInput) (*mcp.CallToolResult, devicesession.DeviceStateDiffOutput, error) {
	if strings.TrimSpace(input.SnapshotID) == "" {
		return nil, devicesession.DeviceStateDiffOutput{Success: false, Error: "snapshot_id is required"}, nil
	}
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, devicesession.DeviceStateDiffOutput{Success: false, Error: err.Error()}, nil
	}
	body, err := s.sessionMgr.WorkerRequestOnSession(ctx, session, "/device_state/diff", map[string]any{"snapshot_id": input.SnapshotID})
	if err != nil {
		return nil, devicesession.DeviceStateDiffOutput{Success: false, Error: err.Error()}, nil
	}
	var out devicesession.DeviceStateDiffOutput
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, devicesession.DeviceStateDiffOutput{Success: false, Error: fmt.Sprintf("decode: %v", err)}, nil
	}
	return nil, out, nil
}

type DeviceStateQueryInput struct {
	Target       string        `json:"target" jsonschema:"Either 'userdefaults' or 'sqlite' (REQUIRED)."`
	PlistPath    string        `json:"plist_path,omitempty" jsonschema:"For userdefaults target — container-relative plist path (e.g. 'Library/Preferences/com.x.plist')."`
	Key          string        `json:"key,omitempty" jsonschema:"For userdefaults target — top-level plist key. Omit to return the whole plist."`
	DBPath       string        `json:"db_path,omitempty" jsonschema:"For sqlite target — container-relative sqlite path."`
	SQL          string        `json:"sql,omitempty" jsonschema:"For sqlite target — a single SELECT or WITH...SELECT statement."`
	Params       []interface{} `json:"params,omitempty" jsonschema:"For sqlite target — positional '?' placeholders. JSON-typed."`
	SessionIndex *int          `json:"session_index,omitempty" jsonschema:"Session index. Omit for active session."`
	SessionID    string        `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
}

func (s *Server) handleDeviceStateQuery(ctx context.Context, req *mcp.CallToolRequest, input DeviceStateQueryInput) (*mcp.CallToolResult, devicesession.DeviceStateQueryOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, devicesession.DeviceStateQueryOutput{Success: false, Error: err.Error()}, nil
	}
	switch input.Target {
	case "userdefaults":
		if input.PlistPath == "" {
			return nil, devicesession.DeviceStateQueryOutput{Success: false, Error: "plist_path required for target=userdefaults"}, nil
		}
		reqBody := map[string]any{"plist_path": input.PlistPath}
		if input.Key != "" {
			reqBody["key"] = input.Key
		}
		body, err := s.sessionMgr.WorkerRequestOnSession(ctx, session, "/device_state/userdefaults", reqBody)
		if err != nil {
			return nil, devicesession.DeviceStateQueryOutput{Success: false, Error: err.Error()}, nil
		}
		var out devicesession.DeviceStateQueryOutput
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, devicesession.DeviceStateQueryOutput{Success: false, Error: fmt.Sprintf("decode: %v", err)}, nil
		}
		return nil, out, nil
	case "sqlite":
		if input.DBPath == "" || input.SQL == "" {
			return nil, devicesession.DeviceStateQueryOutput{Success: false, Error: "db_path and sql required for target=sqlite"}, nil
		}
		params := input.Params
		if params == nil {
			params = []interface{}{}
		}
		reqBody := map[string]any{
			"db_path": input.DBPath,
			"sql":     input.SQL,
			"params":  params,
		}
		body, err := s.sessionMgr.WorkerRequestOnSession(ctx, session, "/device_state/sqlite/query", reqBody)
		if err != nil {
			return nil, devicesession.DeviceStateQueryOutput{Success: false, Error: err.Error()}, nil
		}
		var out devicesession.DeviceStateQueryOutput
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, devicesession.DeviceStateQueryOutput{Success: false, Error: fmt.Sprintf("decode: %v", err)}, nil
		}
		if !out.Success {
			out.Cols, out.Rows = nil, nil
		}
		return nil, out, nil
	default:
		return nil, devicesession.DeviceStateQueryOutput{Success: false, Error: "target must be 'userdefaults' or 'sqlite'"}, nil
	}
}

type PollNetworkRequestsInput struct {
	SessionIndex *int   `json:"session_index,omitempty" jsonschema:"Session index to query. Omit for active session."`
	SessionID    string `json:"session_id,omitempty" jsonschema:"Server-issued session ID from start_device_session or list_device_sessions. Wins over session_index and never falls back to the active session, so pass it whenever several sessions are live."`
	Cursor       string `json:"cursor,omitempty" jsonschema:"Opaque cursor from a previous response. Use '0' for the first call."`
	Limit        int    `json:"limit,omitempty" jsonschema:"Maximum number of requests to return. Default 100."`
	MaxBytes     int    `json:"max_bytes,omitempty" jsonschema:"Maximum encoded payload bytes to return. Default 262144."`
}

type PollNetworkRequestsOutput struct {
	devicesession.NetworkPollResponse
	NextSteps []devicesession.NextStep `json:"next_steps,omitempty"`
}

func (s *Server) handlePollNetworkRequests(ctx context.Context, req *mcp.CallToolRequest, input PollNetworkRequestsInput) (*mcp.CallToolResult, PollNetworkRequestsOutput, error) {
	session, err := s.resolveToolSession(ctx, input.SessionIndex, input.SessionID)
	if err != nil {
		return nil, PollNetworkRequestsOutput{
			NetworkPollResponse: devicesession.NetworkPollResponse{Success: false},
			NextSteps: []devicesession.NextStep{
				{Tool: "start_device_session", Reason: "No active session to poll network requests from"},
			},
		}, nil
	}

	cursor := input.Cursor
	if cursor == "" {
		cursor = "0"
	}
	limit := input.Limit
	if limit <= 0 {
		limit = 100
	}
	maxBytes := input.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 262144
	}

	resp, pollErr := s.sessionMgr.PollNetworkRequestsOnSession(ctx, session, cursor, limit, maxBytes)
	if pollErr != nil {
		return nil, PollNetworkRequestsOutput{
			NetworkPollResponse: devicesession.NetworkPollResponse{
				Success:    false,
				Platform:   session.Platform,
				NextCursor: cursor,
			},
		}, fmt.Errorf("poll failed: %w", pollErr)
	}

	output := PollNetworkRequestsOutput{
		NetworkPollResponse: *resp,
	}
	if len(resp.Items) > 0 || (resp.RuntimeSummary != nil && len(resp.RuntimeSummary.Entries) > 0) {
		output.NextSteps = []devicesession.NextStep{
			{Tool: "poll_network_requests", Params: fmt.Sprintf("cursor=\"%s\"", resp.NextCursor), Reason: "Continue polling for new requests"},
		}
	}
	return nil, output, nil
}

func boolPointer(value bool) *bool { return &value }
