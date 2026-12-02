//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestAndroidDeviceLogsAfterMidSessionInstall checks that a raw Android
// session starts capturing the app's device logs once the app is installed
// and launched mid-session, and that launching it again adds no duplicates.
//
// Gated by REVYL_E2E_DEVICE=true and REVYL_E2E_ANDROID_LOG_APP_URL, an .apk
// URL the session's worker can download whose app logs on startup.
func TestAndroidDeviceLogsAfterMidSessionInstall(t *testing.T) {
	if os.Getenv("REVYL_E2E_DEVICE") != "true" {
		t.Skip("REVYL_E2E_DEVICE not set; skipping device tests (slow/expensive)")
	}
	appURL := os.Getenv("REVYL_E2E_ANDROID_LOG_APP_URL")
	if appURL == "" {
		t.Skip("REVYL_E2E_ANDROID_LOG_APP_URL not set; skipping mid-session device logs test")
	}

	projectDir := t.TempDir()
	var sessionID string

	step(t, "start_raw_android_session", func(st *testing.T) {
		result := runCLI(t, "-C", projectDir, "device", "start", "--platform", "android", "--open=false", "--json")
		if result.ExitCode != 0 {
			st.Fatalf("device start failed: %s\n%s", result.Stdout, result.Stderr)
		}
		var resp struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal([]byte(extractJSON(result.Stdout)), &resp); err != nil || resp.SessionID == "" {
			st.Fatalf("device start returned no session ID: %v\n%s", err, result.Stdout)
		}
		sessionID = resp.SessionID
		t.Cleanup(func() {
			_ = runCLI(t, "-C", projectDir, "device", "stop", "--session-id", sessionID)
		})
	})
	if sessionID == "" {
		t.FailNow()
	}

	step(t, "raw_session_has_no_device_logs", func(st *testing.T) {
		if lines := readDeviceLogLines(st, projectDir, sessionID); len(lines) != 0 {
			st.Fatalf("raw session returned %d device log lines before any app was installed", len(lines))
		}
	})

	step(t, "install_without_bundle_id", func(st *testing.T) {
		result := runCLI(t, "-C", projectDir, "device", "install", "--session-id", sessionID, "--app-url", appURL, "--json")
		if result.ExitCode != 0 {
			st.Fatalf("device install failed: %s\n%s", result.Stdout, result.Stderr)
		}
	})

	var firstLaunchLines []string
	step(t, "launch_returns_app_logs", func(st *testing.T) {
		launchApp(st, projectDir, sessionID)
		firstLaunchLines = waitForDeviceLogLines(st, projectDir, sessionID)
	})
	if len(firstLaunchLines) == 0 {
		t.FailNow()
	}

	step(t, "relaunch_adds_no_duplicate_lines", func(st *testing.T) {
		launchApp(st, projectDir, sessionID)
		time.Sleep(5 * time.Second)
		lines := readDeviceLogLines(st, projectDir, sessionID)
		if len(lines) < len(firstLaunchLines) || !slices.Equal(lines[:len(firstLaunchLines)], firstLaunchLines) {
			st.Fatalf("relaunch rewrote earlier device logs: had %d lines, now %d", len(firstLaunchLines), len(lines))
		}
		for _, line := range lines[len(firstLaunchLines):] {
			if slices.Contains(firstLaunchLines, line) {
				st.Fatalf("relaunch repeated an earlier device log line: %q", line)
			}
		}
	})
}

func launchApp(t *testing.T, projectDir, sessionID string) {
	t.Helper()
	result := runCLI(t, "-C", projectDir, "device", "launch", "--session-id", sessionID, "--json")
	if result.ExitCode != 0 {
		t.Fatalf("device launch failed: %s\n%s", result.Stdout, result.Stderr)
	}
}

func waitForDeviceLogLines(t *testing.T, projectDir, sessionID string) []string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if lines := readDeviceLogLines(t, projectDir, sessionID); len(lines) > 0 {
			return lines
		}
		if time.Now().After(deadline) {
			t.Fatal("no device log lines within 30s of launching the installed app")
		}
		time.Sleep(2 * time.Second)
	}
}

func readDeviceLogLines(t *testing.T, projectDir, sessionID string) []string {
	t.Helper()
	result := runCLI(t, "-C", projectDir, "device", "logs", "--session-id", sessionID, "--no-follow", "--json")
	if result.ExitCode != 0 {
		t.Fatalf("device logs failed: %s\n%s", result.Stdout, result.Stderr)
	}
	var lines []string
	for _, page := range strings.Split(strings.TrimSpace(result.Stdout), "\n") {
		if page == "" {
			continue
		}
		var resp struct {
			Items []string `json:"items"`
		}
		if err := json.Unmarshal([]byte(page), &resp); err != nil {
			t.Fatalf("device logs page is not JSON: %v\n%s", err, page)
		}
		for _, line := range resp.Items {
			if !strings.HasPrefix(line, "--------- beginning of ") {
				lines = append(lines, line)
			}
		}
	}
	return lines
}
