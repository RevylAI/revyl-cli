package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devloop"
)

func TestFilterDetachArgs(t *testing.T) {
	got := filterDetachArgs([]string{
		"dev", "--remote", "--detach", "--json", "--platform", "ios",
		"--open=true", "--detach=true", "--json=false", "--timeout", "600",
	})
	want := []string{"dev", "--remote", "--platform", "ios", "--timeout", "600"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("filterDetachArgs() = %v, want %v", got, want)
	}
}

func TestProjectDetachArgsPinsResolvedSelectionAndRemovesChdir(t *testing.T) {
	got := projectDetachArgs([]string{
		"-C", "apps/old", "dev", "--profile=old", "--platform", "android", "--detach",
	}, projectDevInvocation{Profile: "development", Platform: "ios"})
	want := []string{"dev", "--build-profile", "development", "--platform", "ios"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("projectDetachArgs() = %v, want %v", got, want)
	}
}

func TestDevStatusOutputReady(t *testing.T) {
	if devStatusOutputReady(map[string]interface{}{"running": false}) {
		t.Fatal("not running should not be ready")
	}
	if devStatusOutputReady(map[string]interface{}{"running": true, "session_id": ""}) {
		t.Fatal("running without session should not be ready")
	}
	if !devStatusOutputReady(map[string]interface{}{"running": true, "session_id": "sess-1"}) {
		t.Fatal("running with session should be ready")
	}
}

func TestShouldAutoOpenViewer(t *testing.T) {
	// Ensure a clean flag/env baseline and restore after.
	prevNoOpen, prevOpen := devStartNoOpen, devStartOpen
	t.Cleanup(func() { devStartNoOpen, devStartOpen = prevNoOpen, prevOpen })
	devStartNoOpen, devStartOpen = false, true
	clearDetectedAgent(t)
	t.Setenv("CI", "")
	t.Setenv("SSH_CONNECTION", "")
	// CI runners are headless Linux; satisfy the no-display guard so the
	// default case behaves the same on every platform.
	t.Setenv("DISPLAY", ":0")

	dir := t.TempDir()
	cmd := &cobra.Command{Use: "dev"}
	cmd.Flags().BoolVar(&devStartOpen, "open", true, "")

	if !shouldAutoOpenViewer(cmd, dir) {
		t.Fatal("default should auto-open")
	}

	devStartNoOpen = true
	if shouldAutoOpenViewer(cmd, dir) {
		t.Fatal("--no-open must disable auto-open")
	}
	devStartNoOpen = false

	t.Setenv("CI", "true")
	if shouldAutoOpenViewer(cmd, dir) {
		t.Fatal("CI must disable auto-open")
	}
	t.Setenv("CI", "")

	t.Setenv("SSH_CONNECTION", "10.0.0.1 22")
	if shouldAutoOpenViewer(cmd, dir) {
		t.Fatal("SSH session must disable auto-open")
	}
	t.Setenv("SSH_CONNECTION", "")

	t.Setenv("CODEX_SHELL", "1")
	if shouldAutoOpenViewer(cmd, dir) {
		t.Fatal("a coding agent must not get the viewer opened unasked")
	}
	t.Setenv("CODEX_SHELL", "")

	if err := os.MkdirAll(filepath.Join(dir, ".revyl"), 0755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, ".revyl", "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("project:\n  name: x\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if !shouldAutoOpenViewer(cmd, dir) {
		t.Fatal("omitted defaults.open_browser should auto-open for dev")
	}

	cfgYAML := "project:\n  name: x\ndefaults:\n  open_browser: false\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0644); err != nil {
		t.Fatal(err)
	}
	if !shouldAutoOpenViewer(cmd, dir) {
		t.Fatal("legacy open_browser preference must not control dev behavior")
	}

	if err := cmd.Flags().Set("open", "true"); err != nil {
		t.Fatal(err)
	}
	if !shouldAutoOpenViewer(cmd, dir) {
		t.Fatal("explicit --open must override project config")
	}
}

func TestPrintDetachHandshake_ReportsOpenedBrowser(t *testing.T) {
	prevJSON, prevNoOpen, prevOpen := devStartJSON, devStartNoOpen, devStartOpen
	prevOpenBrowser := openDetachedDevBrowser
	t.Cleanup(func() {
		devStartJSON, devStartNoOpen, devStartOpen = prevJSON, prevNoOpen, prevOpen
		openDetachedDevBrowser = prevOpenBrowser
	})
	devStartJSON, devStartNoOpen, devStartOpen = true, false, true
	t.Setenv("CI", "")
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("DISPLAY", ":0")

	var openedURL string
	openDetachedDevBrowser = func(rawURL string) error {
		openedURL = rawURL
		return nil
	}

	cmd := &cobra.Command{Use: "dev"}
	cmd.Flags().BoolVar(&devStartOpen, "open", true, "")
	devCtx := &DevContext{
		Name:         "default",
		PID:          42,
		SessionID:    "session-1",
		SessionIndex: 3,
		ViewerURL:    "https://viewer.example",
	}

	output := captureStdout(t, func() {
		printDetachHandshake(cmd, t.TempDir(), devCtx, testRuntimePath("/tmp/detach.log"))
	})

	var handshake devDetachHandshake
	if err := json.Unmarshal([]byte(output), &handshake); err != nil {
		t.Fatalf("parse handshake: %v\noutput: %s", err, output)
	}
	if !handshake.OpenedBrowser {
		t.Fatal("opened_browser = false, want true")
	}
	if openedURL != devCtx.ViewerURL {
		t.Fatalf("opened URL = %q, want %q", openedURL, devCtx.ViewerURL)
	}
}

func TestPrintDetachHandshakeReportsBuildingDuringDetailedBuildPhase(t *testing.T) {
	prevJSON, prevNoOpen, prevOpen := devStartJSON, devStartNoOpen, devStartOpen
	t.Cleanup(func() {
		devStartJSON, devStartNoOpen, devStartOpen = prevJSON, prevNoOpen, prevOpen
	})
	devStartJSON, devStartNoOpen, devStartOpen = true, true, false

	cwd := t.TempDir()
	devCtx := &DevContext{
		Name:         "default",
		PID:          42,
		SessionID:    "session-1",
		SessionIndex: 3,
		ViewerURL:    "https://viewer.example",
	}
	writeDevLogsTestStatus(t, cwd, "default", devStatus{
		State: "building",
		Build: &devloop.BuildStatus{State: devloop.BuildStateBuilding},
		LastRebuild: &devRebuildInfo{
			Status: "running",
		},
	})
	setDevStatusBuildProgress(
		devCtxStatusPath(cwd, "default"),
		devloop.BuildStateQueued,
		"remote_queue",
		"Remote build queued",
	)

	output := captureStdout(t, func() {
		printDetachHandshake(&cobra.Command{Use: "dev"}, cwd, devCtx, testRuntimePath("/tmp/detach.log"))
	})

	var handshake devDetachHandshake
	if err := json.Unmarshal([]byte(output), &handshake); err != nil {
		t.Fatalf("parse handshake: %v\noutput: %s", err, output)
	}
	if handshake.State != "building" {
		t.Fatalf("handshake state = %q, want building", handshake.State)
	}
	if handshake.Build == nil || handshake.Build.Status != "running" {
		t.Fatalf("handshake build = %+v, want running", handshake.Build)
	}
}

func TestProjectDetachArgsFreezesBranchIdentity(t *testing.T) {
	got := projectDetachArgs([]string{"dev", "--branch", "main", "--branch-id=old", "--detach", "--build-selection", "latest"}, projectDevInvocation{Profile: "development", Platform: "ios", BranchID: "frozen-id", BranchName: "main"})
	want := []string{"dev", "--build-selection", "latest", "--branch-id", "frozen-id", "--build-profile", "development", "--platform", "ios"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("child selectors = %v, want %v", got, want)
	}
}

func TestProjectDetachArgsFreezesUnnamedBranchAndPreservesLatest(t *testing.T) {
	got := projectDetachArgs([]string{"dev", "--detach"}, projectDevInvocation{Profile: "development", Platform: "ios", BranchID: "default-id", BranchName: "base"})
	want := []string{"dev", "--branch-id", "default-id", "--build-selection", "latest", "--build-profile", "development", "--platform", "ios"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("child selectors = %v, want %v", got, want)
	}
}

func TestProjectDetachArgsKeepsInferredBranchDefaultAndExplicitSelections(t *testing.T) {
	for _, test := range []struct {
		name, gitBranch  string
		flags, preserved []string
	}{
		{name: "inferred branch default", gitBranch: "feature/login"},
		{name: "inferred read fallback", gitBranch: "feature/missing", flags: []string{"--no-build"}, preserved: []string{"--no-build"}},
		{name: "inferred seed latest", gitBranch: "feature/login", flags: []string{"--seed-latest"}, preserved: []string{"--seed-latest"}},
		{name: "explicit inherit without context", flags: []string{"--build-selection=inherit"}, preserved: []string{"--build-selection=inherit"}},
		{name: "exact build without context", flags: []string{"--build-version-id", "build-id"}, preserved: []string{"--build-version-id", "build-id"}},
		{name: "false seed flag retains legacy latest", flags: []string{"--seed-latest=false"}, preserved: []string{"--seed-latest=false", "--branch-id", "frozen-id", "--build-selection", "latest"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := append([]string{"dev", "--detach"}, test.flags...)
			got := projectDetachArgs(args, projectDevInvocation{Profile: "development", Platform: "ios", BranchID: "frozen-id", GitBranchName: test.gitBranch})
			want := append([]string{"dev"}, test.preserved...)
			if test.name != "false seed flag retains legacy latest" {
				want = append(want, "--branch-id", "frozen-id")
			}
			want = append(want, "--build-profile", "development", "--platform", "ios")
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("child selectors = %v, want %v", got, want)
			}
		})
	}
}

func TestPrintDetachHandshakeRelaysChildBillingNotice(t *testing.T) {
	prevJSON, prevNoOpen, prevOpen := devStartJSON, devStartNoOpen, devStartOpen
	prevNotice := devBillingNotice
	t.Cleanup(func() {
		devStartJSON, devStartNoOpen, devStartOpen = prevJSON, prevNoOpen, prevOpen
		devBillingNotice = prevNotice
	})
	devStartJSON, devStartNoOpen, devStartOpen = true, true, false

	cwd := t.TempDir()
	devCtx := &DevContext{Name: "default", PID: 42, SessionID: "session-1"}
	devBillingNotice = &api.UsageNotice{Level: "approaching", Message: "You've used 80% of this month's free minutes."}
	writeDevLogsTestStatus(t, cwd, "default", devStatus{State: "running", PID: 42, SessionID: "session-1", LastRebuild: &devRebuildInfo{Status: "success"}})

	stdout, stderr := captureStdoutAndStderrSeparate(t, func() {
		printDetachHandshake(&cobra.Command{Use: "dev"}, cwd, devCtx, testRuntimePath("/tmp/detach.log"))
	})

	var handshake devDetachHandshake
	if err := json.Unmarshal([]byte(stdout), &handshake); err != nil {
		t.Fatalf("parse handshake: %v\noutput: %s", err, stdout)
	}
	if handshake.BillingNotice == nil || handshake.BillingNotice.Message != devBillingNotice.Message {
		t.Fatalf("billing_notice = %+v, want the session start's notice", handshake.BillingNotice)
	}
	if !strings.Contains(stderr, "80% of this month's free minutes") {
		t.Fatalf("stderr = %q, want the notice", stderr)
	}
	if got := buildDevStatusOutput("default", 42, nil, readDevStatusSnapshot(devCtxStatusPath(cwd, "default")))["billing_notice"]; got == nil {
		t.Fatal("dev status billing_notice missing")
	}
}
