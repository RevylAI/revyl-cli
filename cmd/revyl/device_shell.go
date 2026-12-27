package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/revyl/cli/internal/agentinfo"
	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/ui"
	"github.com/spf13/cobra"
)

const deviceShellAnalyticsDomain = "device_shell"

// deviceShellTimedOutExitCode is what timeout(1) exits with when it stops a command.
const deviceShellTimedOutExitCode = 124

const deviceShellAgentNotice = "Note for agents: revyl device shell is for app and device state (am, pm, " +
	"settings, getprop, dumpsys, run-as, logcat -d). To look at or interact with the screen, " +
	"use Revyl device actions (revyl device screenshot, tap, type, swipe), not input, monkey, " +
	"uiautomator or screencap."

var deviceShellNoticeSessionPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

var deviceShellCmd = &cobra.Command{
	Use:   "shell [flags] -- COMMAND [ARG]...",
	Short: "Run one command in an Android session's shell",
	Long: `Run one command in the shell of a running Android session, as the Android
shell user, and print its output, like adb shell. You don't need adb or the
Android SDK on this machine.

Put the command after --. Several arguments are quoted for you and run as one
command; a single argument runs as written, so pipes, redirects and && work
when you quote the whole line.

stdout and stderr come back separately, and the CLI exits with the command's
exit code (124 when --timeout stopped it). Each call is a new shell with no
state from earlier calls. Output over 1 MiB per stream is cut off. Interactive
programs (top, a shell with no command) aren't supported.

Use this for app and device state: am broadcast, am start, pm, settings,
getprop, dumpsys, run-as, logcat -d. To look at or interact with the screen,
use Revyl device actions (revyl device screenshot, tap, type, swipe), not
input, monkey, uiautomator or screencap.

Device shell works only on sessions started with revyl device start, for the
person who started the session and the organization's Admins and Owners, and
only for organizations Revyl has enabled it for.`,
	Example: `  revyl device shell -- getprop ro.build.version.release
  revyl device shell -s 0 -- pm list packages -3
  revyl device shell --session-id <id> -- 'logcat -d -t 200 | grep MyTag'
  revyl device shell -- am broadcast -a com.example.SET_FLAG -n com.example/.FlagReceiver --es flag checkout
  revyl device shell --json -- settings get global animator_duration_scale`,
	Args: func(cmd *cobra.Command, args []string) error {
		if cmd.ArgsLenAtDash() != 0 || len(args) == 0 {
			return fmt.Errorf("put the command after --, for example: revyl device shell -- getprop ro.product.model")
		}
		return nil
	},
	RunE: runDeviceShell,
}

func init() {
	deviceShellCmd.Flags().Duration("timeout", 30*time.Second, "Stop the command after this long (1s to 120s)")
	registerSessionTargetFlags(deviceShellCmd)
	deviceCmd.AddCommand(deviceShellCmd)
}

// remoteShellCommandLine joins argv into one line for a remote shell: one
// argument runs as written, several are each quoted.
func remoteShellCommandLine(args []string) string {
	if len(args) == 1 {
		return args[0]
	}
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = remoteShellWord(arg)
	}
	return strings.Join(quoted, " ")
}

// remoteShellWord quotes arg so a POSIX shell reads it as one word.
func remoteShellWord(arg string) string {
	if arg != "" && strings.Trim(arg, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@%+=:,./_-") == "" {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

type deviceShellResult struct {
	SessionID string `json:"session_id"`
	api.DeviceShellResponse
}

func runDeviceShell(cmd *cobra.Command, args []string) error {
	timeout, _ := cmd.Flags().GetDuration("timeout")
	if timeout < time.Second || timeout > api.DeviceShellMaxTimeout {
		return fmt.Errorf("--timeout must be between 1s and %s", api.DeviceShellMaxTimeout)
	}
	mgr, err := getDeviceSessionMgr(cmd)
	if err != nil {
		return err
	}
	session, err := resolveSessionTarget(cmd, mgr)
	if err != nil {
		return err
	}
	if session.Platform != "android" {
		deviceShellCompletion(cmd, "not_android")
		return fmt.Errorf("revyl device shell works only on Android sessions; session %s is %s. Use revyl device screenshot, tap and type to work with it", session.SessionID, session.Platform)
	}
	printDeviceShellAgentNotice(cmd, session.SessionID)

	body, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/device_shell", api.DeviceShellRequest{
		Command:        remoteShellCommandLine(args),
		TimeoutSeconds: int(math.Ceil(timeout.Seconds())),
	})
	if err != nil {
		deviceShellCompletion(cmd, "refused")
		return deviceShellRequestError(err)
	}
	var result deviceShellResult
	if err := json.Unmarshal(body, &result.DeviceShellResponse); err != nil {
		return fmt.Errorf("device shell: the backend's answer was unreadable: %w", err)
	}
	result.SessionID = session.SessionID

	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		data, _ := json.MarshalIndent(result, "", "  ")
		fmt.Fprintln(ui.UnwrapWriter(cmd.OutOrStdout()), string(data))
	} else {
		fmt.Fprint(ui.UnwrapWriter(cmd.OutOrStdout()), result.Stdout)
		fmt.Fprint(ui.UnwrapWriter(cmd.ErrOrStderr()), result.Stderr)
		if result.StdoutTruncated || result.StderrTruncated {
			fmt.Fprintln(cmd.ErrOrStderr(), "revyl: output was cut off at 1 MiB per stream; narrow the command with grep, head or tail")
		}
	}

	switch {
	case result.TimedOut:
		cmd.SilenceErrors = true
		fmt.Fprintf(cmd.ErrOrStderr(), "revyl: the command was still running after %s and was stopped\n", timeout)
		return deviceShellExit(cmd, deviceShellTimedOutExitCode, "timed_out")
	case result.ExitCode == nil:
		return fmt.Errorf("device shell: the device reported no exit code")
	case *result.ExitCode != 0:
		cmd.SilenceErrors = true
		return deviceShellExit(cmd, *result.ExitCode, "exited_nonzero")
	}
	deviceShellCompletion(cmd, "exited_zero")
	return nil
}

func deviceShellCompletion(cmd *cobra.Command, status string) {
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: deviceShellAnalyticsDomain, DomainStatus: status})
}

func deviceShellExit(cmd *cobra.Command, code int, status string) error {
	completion := analytics.CommandCompletion{Domain: deviceShellAnalyticsDomain, DomainStatus: status, ExitCode: code}
	return &commandExitError{code: code, err: analytics.CompletedWithExitCode(fmt.Errorf("the device command exited with code %d", code), completion)}
}

// deviceShellRequestError words a refusal from the backend or worker; an
// ended session already carries its own message.
func deviceShellRequestError(err error) error {
	var workerErr *devicesession.WorkerHTTPError
	if !errors.As(err, &workerErr) {
		return fmt.Errorf("device shell: %w", err)
	}
	var answer struct {
		Detail any    `json:"detail"`
		Code   string `json:"code"`
	}
	_ = json.Unmarshal([]byte(workerErr.Body), &answer)
	detail, _ := answer.Detail.(string)
	switch {
	case workerErr.StatusCode == http.StatusNotFound && (strings.EqualFold(strings.TrimSpace(detail), "not found") || strings.HasPrefix(detail, "Unknown device action path")):
		return fmt.Errorf("device shell isn't available on this session yet: Revyl's backend or this session's device predates it. Start a new session later, or contact Revyl support")
	case detail != "" && workerErr.StatusCode < http.StatusInternalServerError:
		return fmt.Errorf("device shell: %s", detail)
	}
	return fmt.Errorf("device shell: %w", err)
}

// printDeviceShellAgentNotice reminds a detected agent, once per session, to
// drive the screen with Revyl device actions. It goes to stderr only, so
// --json stdout stays parseable.
func printDeviceShellAgentNotice(cmd *cobra.Command, sessionID string) {
	if agentinfo.Detect().Name == "" {
		return
	}
	marker := deviceShellNoticeMarker(sessionID)
	if marker != "" {
		if _, err := os.Stat(marker); err == nil {
			return
		}
	}
	fmt.Fprintln(cmd.ErrOrStderr(), deviceShellAgentNotice)
	if marker == "" {
		return
	}
	dir := filepath.Dir(marker)
	pruneDeviceShellNoticeMarkers(dir)
	if os.MkdirAll(dir, 0o700) == nil {
		_ = os.WriteFile(marker, nil, 0o600)
	}
}

func deviceShellNoticeMarker(sessionID string) string {
	home, err := os.UserHomeDir()
	if err != nil || !deviceShellNoticeSessionPattern.MatchString(sessionID) {
		return ""
	}
	return filepath.Join(home, ".revyl", "device-shell-notices", sessionID)
}

func pruneDeviceShellNoticeMarkers(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > 7*24*time.Hour {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}
