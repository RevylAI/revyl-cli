package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/build"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/devloop"
	"github.com/revyl/cli/internal/hotreload"
	"github.com/revyl/cli/internal/ui"
)

func TestShouldAttemptHotReloadAutoSetup(t *testing.T) {
	tests := []struct {
		name string
		cfg  *config.ProjectConfig
		want bool
	}{
		{
			name: "expo with build platforms still attempts auto setup",
			cfg: &config.ProjectConfig{
				Build: config.BuildConfig{
					System: "Expo",
					Platforms: map[string]config.BuildPlatform{
						"ios": {},
					},
				},
			},
			want: true,
		},
		{
			name: "react native with build platforms still attempts auto setup",
			cfg: &config.ProjectConfig{
				Build: config.BuildConfig{
					System: "React Native",
					Platforms: map[string]config.BuildPlatform{
						"ios": {},
					},
				},
			},
			want: true,
		},
		{
			name: "gradle uses rebuild-only loop",
			cfg: &config.ProjectConfig{
				Build: config.BuildConfig{
					System: "Gradle (Android)",
					Platforms: map[string]config.BuildPlatform{
						"android": {},
					},
				},
			},
			want: false,
		},
		{
			name: "no build platforms still attempts auto setup",
			cfg: &config.ProjectConfig{
				Build: config.BuildConfig{
					System: "Unknown",
				},
			},
			want: true,
		},
		{
			name: "existing hot reload config skips auto setup",
			cfg: &config.ProjectConfig{
				HotReload: config.HotReloadConfig{
					Providers: map[string]*config.ProviderConfig{
						"expo": {},
					},
				},
				Build: config.BuildConfig{
					System: "Expo",
					Platforms: map[string]config.BuildPlatform{
						"ios": {},
					},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldAttemptHotReloadAutoSetup(tt.cfg); got != tt.want {
				t.Fatalf("shouldAttemptHotReloadAutoSetup() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRegisterDevStartFlagsLaunchVarParsesRepeatedValues(t *testing.T) {
	orig := devStartLaunchVars
	t.Cleanup(func() { devStartLaunchVars = orig })

	devStartLaunchVars = nil
	cmd := &cobra.Command{Use: "dev-test"}
	registerDevStartFlags(cmd)

	if err := cmd.ParseFlags([]string{"--launch-var", "API_URL", "--launch-var", "DEBUG"}); err != nil {
		t.Fatalf("ParseFlags() error = %v", err)
	}

	want := []string{"API_URL", "DEBUG"}
	if fmt.Sprint(devStartLaunchVars) != fmt.Sprint(want) {
		t.Fatalf("devStartLaunchVars = %v, want %v", devStartLaunchVars, want)
	}
}

func TestRegisterDevStartFlagsReadyTimeoutParses(t *testing.T) {
	orig := devStartReadyTimeout
	t.Cleanup(func() { devStartReadyTimeout = orig })

	devStartReadyTimeout = 0
	cmd := &cobra.Command{Use: "dev-test"}
	registerDevStartFlags(cmd)

	if err := cmd.ParseFlags([]string{"--ready-timeout", "45"}); err != nil {
		t.Fatalf("ParseFlags() error = %v", err)
	}
	if devStartReadyTimeout != 45 {
		t.Fatalf("devStartReadyTimeout = %d, want 45", devStartReadyTimeout)
	}
	if !cmd.Flags().Changed("ready-timeout") {
		t.Fatal("expected ready-timeout flag to be marked changed")
	}
}

func TestRegisterDevStartFlagsReadyTimeoutDefault(t *testing.T) {
	orig := devStartReadyTimeout
	t.Cleanup(func() { devStartReadyTimeout = orig })

	devStartReadyTimeout = 0
	cmd := &cobra.Command{Use: "dev-test"}
	registerDevStartFlags(cmd)

	if err := cmd.ParseFlags(nil); err != nil {
		t.Fatalf("ParseFlags() error = %v", err)
	}
	want := int(hotreload.DefaultMetroReadyTimeout / time.Second)
	if devStartReadyTimeout != want {
		t.Fatalf("devStartReadyTimeout = %d, want default %d", devStartReadyTimeout, want)
	}
	if cmd.Flags().Changed("ready-timeout") {
		t.Fatal("expected ready-timeout flag to be unchanged by default")
	}
}

func TestRegisterDevStartFlagsPrewarmTimeoutParses(t *testing.T) {
	orig := devStartPrewarmTimeout
	t.Cleanup(func() { devStartPrewarmTimeout = orig })

	devStartPrewarmTimeout = 0
	cmd := &cobra.Command{Use: "dev-test"}
	registerDevStartFlags(cmd)

	if err := cmd.ParseFlags([]string{"--prewarm-timeout", "420"}); err != nil {
		t.Fatalf("ParseFlags() error = %v", err)
	}
	if devStartPrewarmTimeout != 420 {
		t.Fatalf("devStartPrewarmTimeout = %d, want 420", devStartPrewarmTimeout)
	}
	if !cmd.Flags().Changed("prewarm-timeout") {
		t.Fatal("expected prewarm-timeout flag to be marked changed")
	}
}

func TestRegisterDevStartFlagsPrewarmTimeoutDefault(t *testing.T) {
	orig := devStartPrewarmTimeout
	t.Cleanup(func() { devStartPrewarmTimeout = orig })

	devStartPrewarmTimeout = 0
	cmd := &cobra.Command{Use: "dev-test"}
	registerDevStartFlags(cmd)

	if err := cmd.ParseFlags(nil); err != nil {
		t.Fatalf("ParseFlags() error = %v", err)
	}
	want := int(hotreload.DefaultExpoBundlePrewarmTimeout / time.Second)
	if devStartPrewarmTimeout != want {
		t.Fatalf("devStartPrewarmTimeout = %d, want default %d", devStartPrewarmTimeout, want)
	}
	if cmd.Flags().Changed("prewarm-timeout") {
		t.Fatal("expected prewarm-timeout flag to be unchanged by default")
	}
}

func TestWithDevStartLaunchVarsCopiesLaunchVarsIntoStartOptions(t *testing.T) {
	originalLaunchVars := devStartLaunchVars
	originalDisableInheritedLaunchVars := devDisableInheritedLaunchVars
	t.Cleanup(func() {
		devStartLaunchVars = originalLaunchVars
		devDisableInheritedLaunchVars = originalDisableInheritedLaunchVars
	})

	devStartLaunchVars = []string{"REVYL_AUTH_BYPASS_ENABLED", "REVYL_AUTH_BYPASS_TOKEN"}
	devDisableInheritedLaunchVars = true
	opts, err := withDevStartLaunchVars(context.Background(), devicesession.StartSessionOptions{Platform: "ios"})
	if err != nil {
		t.Fatalf("withDevStartLaunchVars() error = %v", err)
	}

	want := []string{"REVYL_AUTH_BYPASS_ENABLED", "REVYL_AUTH_BYPASS_TOKEN"}
	if fmt.Sprint(opts.LaunchVars) != fmt.Sprint(want) {
		t.Fatalf("LaunchVars = %v, want %v", opts.LaunchVars, want)
	}

	devStartLaunchVars[0] = "MUTATED"
	if opts.LaunchVars[0] != "REVYL_AUTH_BYPASS_ENABLED" {
		t.Fatalf("LaunchVars shared backing array; got %v", opts.LaunchVars)
	}
	if !opts.DisableInheritedLaunchVars {
		t.Fatal("DisableInheritedLaunchVars = false, want true")
	}
}

func TestValidateLaunchSettingsForSessionReuseRejectsOverrides(t *testing.T) {
	tests := []struct {
		name                       string
		explicitLaunchVars         []string
		explicitLaunchArgSets      []string
		inlineLaunchArguments      []string
		disableInheritedLaunchVars bool
	}{
		{name: "explicit launch variable", explicitLaunchVars: []string{"API_URL"}},
		{name: "explicit iOS argument set", explicitLaunchArgSets: []string{"AuthArgs"}},
		{name: "inline iOS argument", inlineLaunchArguments: []string{"--uitesting"}},
		{name: "inherited launch variables opt-out", disableInheritedLaunchVars: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateLaunchSettingsForSessionReuse(
				test.explicitLaunchVars,
				test.explicitLaunchArgSets,
				test.inlineLaunchArguments,
				test.disableInheritedLaunchVars,
			)
			if err == nil ||
				!strings.Contains(err.Error(), "stop_dev_loop") ||
				!strings.Contains(err.Error(), "revyl dev stop") {
				t.Fatalf("error = %v, want fresh-session remediation", err)
			}
		})
	}
}

func TestValidateLaunchSettingsForSessionReuseAllowsInheritedDefaults(t *testing.T) {
	if err := validateLaunchSettingsForSessionReuse(
		nil,
		nil,
		nil,
		false,
	); err != nil {
		t.Fatalf("validateLaunchSettingsForSessionReuse() error = %v", err)
	}
}

func TestResolveDevServerPortKeepsFreeConfiguredPort(t *testing.T) {
	ln, port := listenOnFreePort(t)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	result, err := resolveDevServerPort(&config.ProviderConfig{Port: port}, "expo", false, 0)
	if err != nil {
		t.Fatalf("resolveDevServerPort() error = %v", err)
	}
	if result.Port != port {
		t.Fatalf("Port = %d, want %d", result.Port, port)
	}
	if result.Changed {
		t.Fatal("Changed = true, want false")
	}
}

func TestResolveDevServerPortAutoSelectsNextFreePort(t *testing.T) {
	ln, port := listenOnPortWithFreeSuccessor(t)
	defer ln.Close()

	result, err := resolveDevServerPort(&config.ProviderConfig{Port: port}, "expo", false, 0)
	if err != nil {
		t.Fatalf("resolveDevServerPort() error = %v", err)
	}
	if !result.Changed {
		t.Fatal("Changed = false, want true")
	}
	if result.OriginalPort != port {
		t.Fatalf("OriginalPort = %d, want %d", result.OriginalPort, port)
	}
	if result.Port <= port || result.Port > port+devServerAutoPortSearchSpan {
		t.Fatalf("Port = %d, want in (%d, %d]", result.Port, port, port+devServerAutoPortSearchSpan)
	}
	if !isPortAvailable(result.Port) {
		t.Fatalf("selected port %d is not available", result.Port)
	}
}

func TestResolveDevServerPortExplicitBusyPortFails(t *testing.T) {
	ln, port := listenOnFreePort(t)
	defer ln.Close()

	_, err := resolveDevServerPort(&config.ProviderConfig{}, "expo", true, port)
	if err == nil {
		t.Fatal("expected busy explicit port error")
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("port %d is already in use", port)) {
		t.Fatalf("error = %q, want busy port detail", err.Error())
	}
}

func TestIsPortAvailableDetectsWildcardListener(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()

	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener addr %T is not *net.TCPAddr", ln.Addr())
	}

	if isPortAvailable(addr.Port) {
		t.Fatalf("isPortAvailable(%d) = true, want false for wildcard listener", addr.Port)
	}
}

func TestDevContextPortFromStartResultUsesRuntimePort(t *testing.T) {
	got := devContextPortFromStartResult(&hotreload.StartResult{DevServerPort: 19001}, 8081)
	if got != 19001 {
		t.Fatalf("port = %d, want runtime port 19001", got)
	}

	got = devContextPortFromStartResult(&hotreload.StartResult{}, 8081)
	if got != 8081 {
		t.Fatalf("fallback port = %d, want 8081", got)
	}
}

func TestFormatDevActionDebugPayloadShowsOpenURL(t *testing.T) {
	got := formatDevActionDebugPayload(map[string]string{
		"url": "myapp://expo-development-client/?url=https%3A%2F%2Frelay.example",
	})

	if !strings.Contains(got, "url=myapp://expo-development-client/?url=https%3A%2F%2Frelay.example") {
		t.Fatalf("payload = %q, want full open_url value", got)
	}
}

func listenOnFreePort(t *testing.T) (net.Listener, int) {
	t.Helper()
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		t.Fatalf("listener addr %T is not *net.TCPAddr", ln.Addr())
	}
	return ln, addr.Port
}

func listenOnPortWithFreeSuccessor(t *testing.T) (net.Listener, int) {
	t.Helper()
	for attempt := 0; attempt < 100; attempt++ {
		ln, port := listenOnFreePort(t)
		if port+devServerAutoPortSearchSpan <= 65535 && isPortAvailable(port+1) {
			return ln, port
		}
		_ = ln.Close()
	}
	t.Fatal("failed to find a busy test port with an available successor")
	return nil, 0
}

func TestFormatDevActionDebugPayloadMasksInstallAppURL(t *testing.T) {
	got := formatDevActionDebugPayload(map[string]string{
		"app_url":   "https://storage.example/app.ipa?X-Amz-Signature=secret",
		"bundle_id": "com.example.app",
	})

	if strings.Contains(got, "secret") {
		t.Fatalf("payload = %q, leaked presigned query", got)
	}
	if !strings.Contains(got, "bundle_id=com.example.app") {
		t.Fatalf("payload = %q, want bundle id", got)
	}
}

func TestDevStartLaunchVarsReachSessionStartOptions(t *testing.T) {
	orig := devStartLaunchVars
	t.Cleanup(func() { devStartLaunchVars = orig })

	devStartLaunchVars = nil
	cmd := &cobra.Command{Use: "dev-test"}
	registerDevStartFlags(cmd)
	if err := cmd.ParseFlags([]string{"--launch-var", "A", "--launch-var", "B"}); err != nil {
		t.Fatalf("ParseFlags() error = %v", err)
	}

	starter := &fakeDevSessionStarter{
		index:   1,
		session: &devicesession.DeviceSession{Index: 1, Platform: "ios"},
	}
	recorder := &devSessionProgressRecorder{}

	startOpts, err := withDevStartLaunchVars(context.Background(), devicesession.StartSessionOptions{Platform: "ios"})
	if err != nil {
		t.Fatalf("withDevStartLaunchVars() error = %v", err)
	}
	_, _, err = startDevSessionWithProgress(
		context.Background(),
		starter,
		startOpts,
		80*time.Millisecond,
		recorder.hooks(),
	)
	if err != nil {
		t.Fatalf("startDevSessionWithProgress() error = %v", err)
	}

	want := []string{"A", "B"}
	if fmt.Sprint(starter.opts.LaunchVars) != fmt.Sprint(want) {
		t.Fatalf("StartSession LaunchVars = %v, want %v", starter.opts.LaunchVars, want)
	}
}

func TestEnsureWorkerActionSucceeded_LowercaseSuccess(t *testing.T) {
	body := []byte(`{"success":true,"action":"install"}`)
	if err := ensureWorkerActionSucceeded(body, "install"); err != nil {
		t.Fatalf("ensureWorkerActionSucceeded() error = %v, want nil", err)
	}
}

func TestEnsureWorkerActionSucceeded_UppercaseSuccess(t *testing.T) {
	body := []byte(`{"Success":true}`)
	if err := ensureWorkerActionSucceeded(body, "launch"); err != nil {
		t.Fatalf("ensureWorkerActionSucceeded() error = %v, want nil", err)
	}
}

func TestEnsureWorkerActionSucceeded_Failure(t *testing.T) {
	body := []byte(`{"success":false,"action":"open_url","error":"bad scheme"}`)
	err := ensureWorkerActionSucceeded(body, "open_url")
	if err == nil {
		t.Fatal("ensureWorkerActionSucceeded() error = nil, want non-nil")
	}
	if !strings.Contains(err.Error(), "bad scheme") {
		t.Fatalf("error = %q, want to contain %q", err.Error(), "bad scheme")
	}
}

func TestEnsureWorkerActionSucceeded_ActionMismatch(t *testing.T) {
	body := []byte(`{"success":true,"action":"launch"}`)
	err := ensureWorkerActionSucceeded(body, "install")
	if err == nil {
		t.Fatal("ensureWorkerActionSucceeded() error = nil, want non-nil")
	}
	if !strings.Contains(err.Error(), `action="launch"`) && !strings.Contains(err.Error(), `action=\"launch\"`) {
		t.Fatalf("error = %q, want action mismatch", err.Error())
	}
}

func TestEnsureWorkerActionSucceeded_MissingSuccess(t *testing.T) {
	body := []byte(`{"action":"install"}`)
	err := ensureWorkerActionSucceeded(body, "install")
	if err == nil {
		t.Fatal("ensureWorkerActionSucceeded() error = nil, want non-nil")
	}
	if !strings.Contains(err.Error(), "unexpected response") {
		t.Fatalf("error = %q, want unexpected response", err.Error())
	}
}

func TestExtractInstallBundleID_PrefersBundleID(t *testing.T) {
	body := []byte(`{"bundle_id":"com.example.bundle","package_name":"com.example.package","app_package":"com.example.app"}`)
	got := extractInstallBundleID(body)
	if got != "com.example.bundle" {
		t.Fatalf("extractInstallBundleID() = %q, want %q", got, "com.example.bundle")
	}
}

func TestExtractInstallBundleID_FallsBackToPackageName(t *testing.T) {
	body := []byte(`{"package_name":"com.example.package"}`)
	got := extractInstallBundleID(body)
	if got != "com.example.package" {
		t.Fatalf("extractInstallBundleID() = %q, want %q", got, "com.example.package")
	}
}

func TestExtractInstallBundleID_FallsBackToAppPackage(t *testing.T) {
	body := []byte(`{"app_package":"com.example.app"}`)
	got := extractInstallBundleID(body)
	if got != "com.example.app" {
		t.Fatalf("extractInstallBundleID() = %q, want %q", got, "com.example.app")
	}
}

func TestExtractInstallBundleID_InvalidBody(t *testing.T) {
	body := []byte(`not-json`)
	got := extractInstallBundleID(body)
	if got != "" {
		t.Fatalf("extractInstallBundleID() = %q, want empty string", got)
	}
}

func TestIsUnsupportedWorkerRoute_Matches404Path(t *testing.T) {
	err := &devicesession.WorkerHTTPError{
		StatusCode: 404,
		Path:       "/open_url",
		Body:       `{"detail":"Not Found"}`,
	}
	if !isUnsupportedWorkerRoute(err, "/open_url") {
		t.Fatal("isUnsupportedWorkerRoute() = false, want true")
	}
}

func TestIsUnsupportedWorkerRoute_UsesErrorsAs(t *testing.T) {
	base := &devicesession.WorkerHTTPError{
		StatusCode: 404,
		Path:       "/open_url",
		Body:       `{"detail":"Not Found"}`,
	}
	err := fmt.Errorf("outer: %w", base)
	if !isUnsupportedWorkerRoute(err, "/open_url") {
		t.Fatal("isUnsupportedWorkerRoute() = false for wrapped error, want true")
	}
}

func TestIsUnsupportedWorkerRoute_Non404OrDifferentPath(t *testing.T) {
	err := &devicesession.WorkerHTTPError{
		StatusCode: 500,
		Path:       "/open_url",
		Body:       `{"detail":"boom"}`,
	}
	if isUnsupportedWorkerRoute(err, "/open_url") {
		t.Fatal("isUnsupportedWorkerRoute() = true for non-404, want false")
	}

	err = &devicesession.WorkerHTTPError{
		StatusCode: 404,
		Path:       "/launch",
		Body:       `{"detail":"Not Found"}`,
	}
	if isUnsupportedWorkerRoute(err, "/open_url") {
		t.Fatal("isUnsupportedWorkerRoute() = true for wrong path, want false")
	}
}

func TestIsContextCanceledError(t *testing.T) {
	if !isContextCanceledError(context.Canceled) {
		t.Fatal("isContextCanceledError(context.Canceled) = false, want true")
	}

	wrapped := fmt.Errorf("wrapped: %w", context.Canceled)
	if !isContextCanceledError(wrapped) {
		t.Fatal("isContextCanceledError(wrapped context.Canceled) = false, want true")
	}

	textOnly := fmt.Errorf("request failed: context canceled")
	if !isContextCanceledError(textOnly) {
		t.Fatal("isContextCanceledError(text-only context canceled) = false, want true")
	}

	if isContextCanceledError(fmt.Errorf("boom")) {
		t.Fatal("isContextCanceledError(non-cancel error) = true, want false")
	}
}

func TestDevLoopStopKeysRecognizeCtrlC(t *testing.T) {
	if !isDevLoopInterruptKey(devLoopCtrlCKey) {
		t.Fatal("Ctrl+C key was not recognized as dev-loop interrupt")
	}
	if !isDevLoopStopKey(devLoopCtrlCKey) {
		t.Fatal("Ctrl+C key was not recognized as dev-loop stop key")
	}
	if !isDevLoopStopKey('q') {
		t.Fatal("q key was not recognized as dev-loop stop key")
	}
	if isDevLoopStopKey('r') {
		t.Fatal("r key was recognized as dev-loop stop key")
	}
}

func TestDevLoopDrainStdinKeysHonorsCtrlC(t *testing.T) {
	ch := make(chan byte, 3)
	ch <- 'r'
	ch <- devLoopCtrlCKey

	if !drainStdinKeys(ch) {
		t.Fatal("drainStdinKeys() = false, want true for Ctrl+C")
	}
}

func TestDevLoopDrainStdinKeysHonorsQ(t *testing.T) {
	ch := make(chan byte, 2)
	ch <- 'r'
	ch <- 'q'

	if !drainStdinKeys(ch) {
		t.Fatal("drainStdinKeys() = false, want true for q")
	}
}

func TestDevLoopStopperFirstInterruptCancelsGracefully(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var interrupted int32

	stopper := newDevLoopStopper("root", "ctx-a", cancel, &interrupted)
	cleanupCalls := make(chan string, 1)
	exitCalls := make(chan int, 1)
	stopper.forceCleanup = func(cwd, ctxName string) {
		cleanupCalls <- cwd + "/" + ctxName
	}
	stopper.exitFunc = func(code int) {
		exitCalls <- code
	}

	_ = captureStdoutAndStderr(t, func() {
		stopper.RequestStop()
	})

	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for dev-loop context cancellation")
	}
	if got := atomic.LoadInt32(&interrupted); got != 1 {
		t.Fatalf("interrupted = %d, want 1", got)
	}
	if !stopper.IsUserCanceled(context.Canceled) {
		t.Fatal("IsUserCanceled(context.Canceled) = false, want true")
	}

	select {
	case call := <-cleanupCalls:
		t.Fatalf("unexpected force cleanup on first interrupt: %s", call)
	default:
	}
	select {
	case code := <-exitCalls:
		t.Fatalf("unexpected force exit on first interrupt: %d", code)
	default:
	}
}

func TestDevLoopStopperSecondInterruptForcesExit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var interrupted int32

	stopper := newDevLoopStopper("root", "ctx-b", cancel, &interrupted)
	cleanupCalls := make(chan string, 1)
	exitCalls := make(chan int, 1)
	stopper.forceCleanup = func(cwd, ctxName string) {
		cleanupCalls <- cwd + "/" + ctxName
	}
	stopper.exitFunc = func(code int) {
		exitCalls <- code
	}

	_ = captureStdoutAndStderr(t, func() {
		stopper.RequestStop()
		stopper.RequestStop()
	})

	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for dev-loop context cancellation")
	}
	if got := atomic.LoadInt32(&interrupted); got != 2 {
		t.Fatalf("interrupted = %d, want 2", got)
	}

	select {
	case call := <-cleanupCalls:
		if call != "root/ctx-b" {
			t.Fatalf("cleanup call = %q, want root/ctx-b", call)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for force cleanup")
	}

	select {
	case code := <-exitCalls:
		if code != devLoopForceExitCode {
			t.Fatalf("exit code = %d, want %d", code, devLoopForceExitCode)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for force exit")
	}
}

func TestPrintDevReadyFooter_PrintsInteractionShortcuts(t *testing.T) {
	ui.SetQuietMode(false)
	t.Cleanup(func() {
		ui.SetQuietMode(false)
	})

	output := captureStdoutAndStderr(t, func() {
		printDevReadyFooter("http://127.0.0.1:3232", "https://viewer.example", "nof1://expo-development-client/?url=https%3A%2F%2Ftunnel.example", false, false, false, "default", 0)
	})

	for _, expected := range []string{
		"Dev loop ready",
		"Local cockpit:",
		"Hosted viewer:",
		"Deep Link:",
		"[r] rebuild native + reinstall",
		"[q]/Ctrl+C quit",
		"Context: default",
		"Run revyl dev again; Revyl will pick a safe context name.",
		"In a new terminal:",
		"Manage the session:",
		"revyl dev status",
		"revyl dev rebuild",
		"revyl dev list",
		"Interact with the device:",
		`revyl device tap --target "Login button" -s 0`,
		"# AI-grounded tap",
		`revyl device instruction "log in and verify" -s 0`,
		"revyl device screenshot -s 0",
		`revyl device validation -s 0 "expected outcome"`,
		"Promote a verified flow:",
		"revyl test create <name> --from-session <id>",
		"revyl test run <name>",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("output missing %q\noutput:\n%s", expected, output)
		}
	}

	for _, unexpected := range []string{
		"Custom flows without hot reload:",
		"revyl device start --platform",
		"revyl device install --app-url <url>",
	} {
		if strings.Contains(output, unexpected) {
			t.Fatalf("output unexpectedly contains %q\noutput:\n%s", unexpected, output)
		}
	}
}

func TestDevBrowserOpenTargetPrefersLocalCockpit(t *testing.T) {
	hosted := "https://app.revyl.ai/sessions/sess-123"
	local := "http://127.0.0.1:3232"

	if got := devBrowserOpenTarget(local, hosted); got != local {
		t.Fatalf("devBrowserOpenTarget() = %q, want local cockpit", got)
	}
	if got := devBrowserOpenTarget("", hosted); got != hosted {
		t.Fatalf("devBrowserOpenTarget() = %q, want hosted viewer fallback", got)
	}
}

func TestPrintDevReadyFooter_SessionIndexInCommandHints(t *testing.T) {
	ui.SetQuietMode(false)
	t.Cleanup(func() {
		ui.SetQuietMode(false)
	})

	output := captureStdoutAndStderr(t, func() {
		printDevReadyFooter("", "https://viewer.example", "nof1://example", false, false, false, "ios-main", 2)
	})

	for _, expected := range []string{
		"Context: ios-main",
		"-s 2",
		`revyl device tap --target "Login button" -s 2`,
		`revyl device instruction "log in and verify" -s 2`,
		"revyl device screenshot -s 2",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("output missing %q\noutput:\n%s", expected, output)
		}
	}
}

func TestDevHelpExplainsContextIsOptional(t *testing.T) {
	for _, expected := range []string{
		"Run revyl dev for the common path.",
		"Dev contexts are worktree-local",
		"separate worktrees can each use the default context automatically",
		"--context only when intentionally targeting a specific named loop",
	} {
		if !strings.Contains(devCmd.Long, expected) {
			t.Fatalf("dev help missing %q\nhelp:\n%s", expected, devCmd.Long)
		}
	}
}

func TestPrintHotReloadReady_HidesRelayDetailsByDefault(t *testing.T) {
	ui.SetQuietMode(false)
	ui.SetDebugMode(false)
	t.Cleanup(func() {
		ui.SetQuietMode(false)
		ui.SetDebugMode(false)
	})

	output := captureStdoutAndStderr(t, func() {
		printHotReloadReady("Expo", &hotreload.StartResult{
			RelayID:   "a-test",
			TunnelURL: "https://hr-a-test.relay.revyl.ai",
		})
	})

	if !strings.Contains(output, "Hot reload ready: Expo server and tunnel are running") {
		t.Fatalf("output missing hot reload success\noutput:\n%s", output)
	}
	for _, unexpected := range []string{
		"relay:",
		"a-test",
		"tunnel:",
		"https://hr-a-test.relay.revyl.ai",
	} {
		if strings.Contains(output, unexpected) {
			t.Fatalf("output unexpectedly contains %q\noutput:\n%s", unexpected, output)
		}
	}
}

func TestPrintHotReloadReady_ShowsRelayDetailsInDebugMode(t *testing.T) {
	ui.SetQuietMode(false)
	ui.SetDebugMode(true)
	t.Cleanup(func() {
		ui.SetQuietMode(false)
		ui.SetDebugMode(false)
	})

	output := captureStdoutAndStderr(t, func() {
		printHotReloadReady("Expo", &hotreload.StartResult{
			RelayID:   "a-test",
			TunnelURL: "https://hr-a-test.relay.revyl.ai",
		})
	})

	for _, expected := range []string{
		"Hot reload ready: Expo server and tunnel are running",
		"relay: a-test",
		"tunnel: https://hr-a-test.relay.revyl.ai",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("output missing %q\noutput:\n%s", expected, output)
		}
	}
}

func TestPrintDevReadyFooter_QuietModeSuppressesInteractionHints(t *testing.T) {
	ui.SetQuietMode(true)
	t.Cleanup(func() {
		ui.SetQuietMode(false)
	})

	output := captureStdout(t, func() {
		printDevReadyFooter("", "https://viewer.example", "nof1://example", false, false, false, "default", 0)
	})

	if strings.Contains(output, "Try device interactions:") {
		t.Fatalf("output unexpectedly contains interaction header in quiet mode:\n%s", output)
	}
	if strings.Contains(output, "revyl device tap --target") {
		t.Fatalf("output unexpectedly contains tap shortcut in quiet mode:\n%s", output)
	}
	if strings.Contains(output, "revyl device screenshot") {
		t.Fatalf("output unexpectedly contains screenshot shortcut in quiet mode:\n%s", output)
	}
}

func TestPrintDevReadyFooter_BareRN_ShowsTunnelURLInsteadOfDeepLink(t *testing.T) {
	ui.SetQuietMode(false)
	t.Cleanup(func() {
		ui.SetQuietMode(false)
	})

	output := captureStdoutAndStderr(t, func() {
		printDevReadyFooter("", "https://viewer.example", "https://abc-def.trycloudflare.com", false, true, false, "default", 0)
	})

	if !strings.Contains(output, "Tunnel URL:") {
		t.Fatalf("output missing 'Tunnel URL:' for bare RN footer\noutput:\n%s", output)
	}
	if strings.Contains(output, "Deep Link:") {
		t.Fatalf("output unexpectedly contains 'Deep Link:' for bare RN footer\noutput:\n%s", output)
	}
}

func TestPrintDevReadyFooter_Expo_ShowsDeepLink(t *testing.T) {
	ui.SetQuietMode(false)
	t.Cleanup(func() {
		ui.SetQuietMode(false)
	})

	output := captureStdoutAndStderr(t, func() {
		printDevReadyFooter("", "https://viewer.example", "nof1://expo-development-client/?url=https%3A%2F%2Ftunnel.example", false, false, false, "default", 0)
	})

	if !strings.Contains(output, "Deep Link:") {
		t.Fatalf("output missing 'Deep Link:' for Expo footer\noutput:\n%s", output)
	}
	if strings.Contains(output, "Tunnel URL:") {
		t.Fatalf("output unexpectedly contains 'Tunnel URL:' for Expo footer\noutput:\n%s", output)
	}
}

func TestPrintRebuildLoopControls_WithKeybinds(t *testing.T) {
	ui.SetQuietMode(false)
	t.Cleanup(func() {
		ui.SetQuietMode(false)
	})

	output := captureStdoutAndStderr(t, func() {
		printRebuildLoopControls(true, false)
	})

	if !strings.Contains(output, "[r] rebuild + reinstall") {
		t.Fatalf("output missing keybinding rebuild hint:\n%s", output)
	}
	if !strings.Contains(output, "[q]/Ctrl+C quit") {
		t.Fatalf("output missing quit/Ctrl+C hint:\n%s", output)
	}
	if strings.Contains(output, "revyl dev rebuild") {
		t.Fatalf("output unexpectedly contains non-TTY rebuild hint:\n%s", output)
	}
}

func TestPrintRebuildLoopControls_WithoutKeybinds(t *testing.T) {
	ui.SetQuietMode(false)
	t.Cleanup(func() {
		ui.SetQuietMode(false)
	})

	output := captureStdoutAndStderr(t, func() {
		printRebuildLoopControls(false, false)
	})

	if !strings.Contains(output, "Trigger rebuild: revyl dev rebuild") {
		t.Fatalf("output missing non-TTY rebuild hint:\n%s", output)
	}
	if !strings.Contains(output, "Stop session:    Ctrl+C") {
		t.Fatalf("output missing Ctrl+C hint:\n%s", output)
	}
	if strings.Contains(output, "[r] rebuild + reinstall") {
		t.Fatalf("output unexpectedly contains TTY keybinding hint:\n%s", output)
	}
}

func TestResolveRebuildLoopPlatform_UsesExplicitPlatformKey(t *testing.T) {
	cfg := &config.ProjectConfig{
		Build: config.BuildConfig{
			Platforms: map[string]config.BuildPlatform{
				"custom-ios": {
					Command: "xcodebuild",
					Output:  "build/*.app",
				},
			},
		},
	}

	platformKey, devicePlatform, err := resolveRebuildLoopPlatform(cfg, "ios", "custom-ios", false)
	if err != nil {
		t.Fatalf("resolveRebuildLoopPlatform() error = %v, want nil", err)
	}
	if platformKey != "custom-ios" {
		t.Fatalf("platformKey = %q, want %q", platformKey, "custom-ios")
	}
	if devicePlatform != "ios" {
		t.Fatalf("devicePlatform = %q, want %q", devicePlatform, "ios")
	}
}

func TestResolveRebuildLoopPlatform_RejectsMismatchedExplicitPlatform(t *testing.T) {
	cfg := &config.ProjectConfig{
		Build: config.BuildConfig{
			Platforms: map[string]config.BuildPlatform{
				"ios-dev": {
					Command: "xcodebuild",
					Output:  "build/*.app",
				},
			},
		},
	}

	_, _, err := resolveRebuildLoopPlatform(cfg, "android", "ios-dev", true)
	if err == nil {
		t.Fatal("resolveRebuildLoopPlatform() error = nil, want mismatch error")
	}
	if !strings.Contains(err.Error(), "ios build") {
		t.Fatalf("error = %q, want ios build mismatch", err.Error())
	}
}

func TestResolveRebuildLoopPlatform_RejectsAmbiguousKeysWithoutPlatformKey(t *testing.T) {
	cfg := &config.ProjectConfig{
		Build: config.BuildConfig{
			Platforms: map[string]config.BuildPlatform{
				"simulator": {
					Command: "xcodebuild",
					Output:  "build/*.app",
				},
				"device": {
					Command: "./gradlew assembleDebug",
					Output:  "app-debug.apk",
				},
			},
		},
	}

	_, _, err := resolveRebuildLoopPlatform(cfg, "ios", "", false)
	if err == nil {
		t.Fatal("resolveRebuildLoopPlatform() error = nil, want ambiguity error")
	}
	if !strings.Contains(err.Error(), "Use --platform-key to choose one") {
		t.Fatalf("error = %q, want explicit platform-key guidance", err.Error())
	}
}

func TestFormatBuildVersionLabel_PrefersVersionAndID(t *testing.T) {
	label := formatBuildVersionLabel(&api.BuildVersion{
		ID:      "ver_123",
		Version: "1.2.3-ios",
	})
	if label != "1.2.3-ios (ver_123)" {
		t.Fatalf("formatBuildVersionLabel() = %q, want %q", label, "1.2.3-ios (ver_123)")
	}
}

type fakeDevRebuildBuildResolver struct {
	latestVersion       *api.BuildVersion
	buildDetails        map[string]*api.BuildVersionDetail
	latestCalls         int
	requestedVersionIDs []string
}

func (f *fakeDevRebuildBuildResolver) ResolveBuildSelection(context.Context, string, api.BuildSelection) (*api.BuildVersionDetail, error) {
	f.latestCalls++
	if f.latestVersion == nil {
		return nil, nil
	}
	return f.buildDetails[f.latestVersion.ID], nil
}

func (f *fakeDevRebuildBuildResolver) GetBuildVersionDownloadURL(
	_ context.Context,
	versionID string,
) (*api.BuildVersionDetail, error) {
	f.requestedVersionIDs = append(f.requestedVersionIDs, versionID)
	return f.buildDetails[versionID], nil
}

func TestResolveDevRebuildInitialBuildPinsNewUploadAcrossConcurrentUploads(t *testing.T) {
	for _, uploadSource := range []string{"configured build", "local simulator build"} {
		t.Run(uploadSource, func(t *testing.T) {
			uploadedVersionID := "uploaded-by-this-command"
			resolver := &fakeDevRebuildBuildResolver{
				latestVersion: &api.BuildVersion{ID: "newer-concurrent-upload"},
				buildDetails: map[string]*api.BuildVersionDetail{
					uploadedVersionID: {
						ID:          uploadedVersionID,
						Version:     "1.2.3",
						DownloadURL: "https://example.test/uploaded-by-this-command.zip",
					},
				},
			}

			selectedVersion, buildDetail, err := resolveDevRebuildInitialBuild(
				context.Background(), resolver, "app-id", uploadedVersionID,
			)
			if err != nil {
				t.Fatal(err)
			}
			if resolver.latestCalls != 0 {
				t.Fatalf("GetLatestBuildVersion() calls = %d, want 0", resolver.latestCalls)
			}
			if got := strings.Join(resolver.requestedVersionIDs, ","); got != uploadedVersionID {
				t.Fatalf("download resolution version = %q, want %q", got, uploadedVersionID)
			}
			if selectedVersion.ID != uploadedVersionID {
				t.Fatalf("selected build version = %q, want %q", selectedVersion.ID, uploadedVersionID)
			}
			if buildDetail.DownloadURL != "https://example.test/uploaded-by-this-command.zip" {
				t.Fatalf("install URL = %q, want this command's uploaded artifact", buildDetail.DownloadURL)
			}
		})
	}
}

func TestResolveDevRebuildInitialBuildUsesLatestWithoutNewUpload(t *testing.T) {
	latestVersionID := "latest-existing-build"
	resolver := &fakeDevRebuildBuildResolver{
		latestVersion: &api.BuildVersion{ID: latestVersionID, Version: "1.2.2"},
		buildDetails: map[string]*api.BuildVersionDetail{
			latestVersionID: {
				ID:          latestVersionID,
				DownloadURL: "https://example.test/latest-existing-build.zip",
			},
		},
	}

	selectedVersion, _, err := resolveDevRebuildInitialBuild(
		context.Background(), resolver, "app-id", "",
	)
	if err != nil {
		t.Fatal(err)
	}
	if resolver.latestCalls != 1 {
		t.Fatalf("GetLatestBuildVersion() calls = %d, want 1", resolver.latestCalls)
	}
	if selectedVersion.ID != latestVersionID {
		t.Fatalf("selected build version = %q, want %q", selectedVersion.ID, latestVersionID)
	}
}

func TestTryLaunchInstalledApp_WarnsWithResolvedIdentifier(t *testing.T) {
	ui.SetQuietMode(false)
	t.Cleanup(func() {
		ui.SetQuietMode(false)
	})

	requester := &fakeWorkerSessionRequester{
		err: fmt.Errorf("launch route unavailable"),
	}
	output := captureStdoutAndStderr(t, func() {
		tryLaunchInstalledApp(context.Background(), requester, testSession(7), "android", "com.example.app", "", "")
	})

	if !strings.Contains(output, "launch failed") {
		t.Fatalf("output missing launch failure warning:\n%s", output)
	}
	if !strings.Contains(output, "Package name com.example.app") {
		t.Fatalf("output missing resolved package identifier:\n%s", output)
	}
	if requester.path != "/launch" {
		t.Fatalf("path = %q, want /launch", requester.path)
	}
	if requester.sessionIndex != 7 {
		t.Fatalf("sessionIndex = %d, want 7", requester.sessionIndex)
	}
}

func TestLaunchIOSAppAfterDeltaInstallRelaunchesWithPackagerSettings(t *testing.T) {
	requester := &fakeWorkerSessionRequester{
		resp: []byte(`{"success":true,"action":"launch"}`),
	}

	err := launchIOSAppAfterDeltaInstall(
		context.Background(),
		requester,
		testSession(7),
		"ios",
		"com.example.installed",
		"com.example.fallback",
		"hr-abc.relay.revyl.ai:443",
		"https",
	)
	if err != nil {
		t.Fatalf("launchIOSAppAfterDeltaInstall() error = %v", err)
	}
	if requester.sessionIndex != 7 || requester.path != "/launch" {
		t.Fatalf(
			"request target = session %d path %s, want session 7 /launch",
			requester.sessionIndex,
			requester.path,
		)
	}
	wantBody := map[string]string{
		"bundle_id":       "com.example.installed",
		"packager_host":   "hr-abc.relay.revyl.ai:443",
		"packager_scheme": "https",
	}
	if !reflect.DeepEqual(requester.body, wantBody) {
		t.Fatalf("launch body = %#v, want %#v", requester.body, wantBody)
	}
}

func TestLaunchIOSAppAfterDeltaInstallSkipsAndroid(t *testing.T) {
	requester := &fakeWorkerSessionRequester{}

	err := launchIOSAppAfterDeltaInstall(
		context.Background(),
		requester,
		testSession(7),
		"android",
		"com.example.app",
		"",
		"",
		"",
	)
	if err != nil {
		t.Fatalf("launchIOSAppAfterDeltaInstall() error = %v", err)
	}
	if requester.path != "" {
		t.Fatalf("unexpected Android launch request to %s", requester.path)
	}
}

func TestLaunchIOSAppAfterDeltaInstallPropagatesLaunchFailure(t *testing.T) {
	requester := &fakeWorkerSessionRequester{
		resp: []byte(`{"success":false,"action":"launch","error":"app crashed"}`),
	}

	err := launchIOSAppAfterDeltaInstall(
		context.Background(),
		requester,
		testSession(7),
		"ios",
		"",
		"com.example.fallback",
		"",
		"",
	)
	if err == nil || !strings.Contains(err.Error(), "app crashed") {
		t.Fatalf("launchIOSAppAfterDeltaInstall() error = %v, want app crashed", err)
	}
	if requester.body["bundle_id"] != "com.example.fallback" {
		t.Fatalf(
			"bundle_id = %q, want fallback bundle id",
			requester.body["bundle_id"],
		)
	}
}

func TestIsNoSessionAtIndexError(t *testing.T) {
	if !isNoSessionAtIndexError(fmt.Errorf("no session at index 3"), 3) {
		t.Fatal("expected no-session error match")
	}
	if isNoSessionAtIndexError(fmt.Errorf("backend cancel failed"), 3) {
		t.Fatal("unexpected no-session error match")
	}
}

func TestStartDevSessionWithProgress_PrintsTimedHintsForSlowProvisioning(t *testing.T) {
	starter := &fakeDevSessionStarter{
		delay:   70 * time.Millisecond,
		index:   2,
		session: &devicesession.DeviceSession{Index: 2, Platform: "ios"},
	}
	recorder := &devSessionProgressRecorder{}

	idx, session, err := startDevSessionWithProgress(
		context.Background(),
		starter,
		devicesession.StartSessionOptions{Platform: "ios"},
		20*time.Millisecond,
		recorder.hooks(),
	)
	if err != nil {
		t.Fatalf("startDevSessionWithProgress() error = %v, want nil", err)
	}
	if idx != 2 {
		t.Fatalf("index = %d, want %d", idx, 2)
	}
	if session == nil || session.Index != 2 {
		t.Fatalf("session = %#v, want index 2 session", session)
	}

	startCalls, stopCalls, infoMessages := recorder.snapshot()
	if startCalls < 2 {
		t.Fatalf("start spinner calls = %d, want >= 2 (initial + after at least one hint)", startCalls)
	}
	if stopCalls < 2 {
		t.Fatalf("stop spinner calls = %d, want >= 2 (hint + deferred final stop)", stopCalls)
	}
	if len(infoMessages) == 0 {
		t.Fatal("expected at least one timed provisioning hint")
	}
	if !strings.Contains(infoMessages[0], "Still provisioning device...") {
		t.Fatalf("first hint = %q, want provisioning hint", infoMessages[0])
	}
}

func TestStartDevSessionWithProgress_FastSuccessSkipsTimedHints(t *testing.T) {
	starter := &fakeDevSessionStarter{
		delay:   5 * time.Millisecond,
		index:   1,
		session: &devicesession.DeviceSession{Index: 1, Platform: "android"},
	}
	recorder := &devSessionProgressRecorder{}

	idx, session, err := startDevSessionWithProgress(
		context.Background(),
		starter,
		devicesession.StartSessionOptions{Platform: "android"},
		time.Hour,
		recorder.hooks(),
	)
	if err != nil {
		t.Fatalf("startDevSessionWithProgress() error = %v, want nil", err)
	}
	if idx != 1 || session == nil || session.Index != 1 {
		t.Fatalf("got index=%d session=%#v, want index=1 with session", idx, session)
	}

	startCalls, stopCalls, infoMessages := recorder.snapshot()
	if startCalls != 1 {
		t.Fatalf("start spinner calls = %d, want 1", startCalls)
	}
	if stopCalls != 1 {
		t.Fatalf("stop spinner calls = %d, want 1", stopCalls)
	}
	if len(infoMessages) != 0 {
		t.Fatalf("timed hints = %v, want none for fast success", infoMessages)
	}
}

func TestStartDevSessionWithProgress_ReturnsStartError(t *testing.T) {
	starter := &fakeDevSessionStarter{
		delay: 30 * time.Millisecond,
		err:   fmt.Errorf("backend unavailable"),
	}
	recorder := &devSessionProgressRecorder{}

	_, _, err := startDevSessionWithProgress(
		context.Background(),
		starter,
		devicesession.StartSessionOptions{Platform: "ios"},
		time.Hour,
		recorder.hooks(),
	)
	if err == nil {
		t.Fatal("startDevSessionWithProgress() error = nil, want non-nil")
	}
	if !strings.Contains(err.Error(), "backend unavailable") {
		t.Fatalf("error = %q, want backend unavailable", err.Error())
	}

	startCalls, stopCalls, _ := recorder.snapshot()
	if startCalls != 1 {
		t.Fatalf("start spinner calls = %d, want 1", startCalls)
	}
	if stopCalls != 1 {
		t.Fatalf("stop spinner calls = %d, want 1", stopCalls)
	}
}

func TestStartDevSessionWithProgress_ReturnsContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	starter := &fakeDevSessionStarter{
		waitForCancel: true,
	}
	recorder := &devSessionProgressRecorder{}

	done := make(chan error, 1)
	go func() {
		_, _, err := startDevSessionWithProgress(
			ctx,
			starter,
			devicesession.StartSessionOptions{Platform: "ios"},
			10*time.Millisecond,
			recorder.hooks(),
		)
		done <- err
	}()

	time.AfterFunc(25*time.Millisecond, cancel)

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("startDevSessionWithProgress() error = nil, want context canceled")
		}
		if err != context.Canceled {
			t.Fatalf("error = %v, want %v", err, context.Canceled)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("startDevSessionWithProgress did not return after cancellation")
	}
}

type fakeDevSessionStarter struct {
	delay         time.Duration
	index         int
	session       *devicesession.DeviceSession
	err           error
	waitForCancel bool
	opts          devicesession.StartSessionOptions
}

func (f *fakeDevSessionStarter) StartSession(
	ctx context.Context,
	opts devicesession.StartSessionOptions,
) (int, *devicesession.DeviceSession, error) {
	f.opts = opts
	if f.waitForCancel {
		<-ctx.Done()
		return -1, nil, ctx.Err()
	}
	if f.delay > 0 {
		timer := time.NewTimer(f.delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return -1, nil, ctx.Err()
		case <-timer.C:
		}
	}
	if f.err != nil {
		return -1, nil, f.err
	}
	return f.index, f.session, nil
}

type devSessionProgressRecorder struct {
	mu           sync.Mutex
	startCalls   int
	stopCalls    int
	infoMessages []string
}

func (r *devSessionProgressRecorder) hooks() *devSessionProgressHooks {
	return &devSessionProgressHooks{
		startSpinner: func(message string) {
			_ = message
			r.mu.Lock()
			defer r.mu.Unlock()
			r.startCalls++
		},
		stopSpinner: func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.stopCalls++
		},
		printInfo: func(format string, args ...interface{}) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.infoMessages = append(r.infoMessages, fmt.Sprintf(format, args...))
		},
	}
}

func (r *devSessionProgressRecorder) snapshot() (int, int, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	msgs := make([]string, len(r.infoMessages))
	copy(msgs, r.infoMessages)
	return r.startCalls, r.stopCalls, msgs
}

type fakeWorkerSessionRequester struct {
	sessionIndex int
	path         string
	body         map[string]string
	resp         []byte
	err          error
}

func (f *fakeWorkerSessionRequester) WorkerRequestOnSession(
	ctx context.Context,
	session *devicesession.DeviceSession,
	path string,
	body interface{},
) ([]byte, error) {
	_ = ctx
	f.sessionIndex = session.Index
	f.path = path
	if payload, ok := body.(map[string]string); ok {
		f.body = payload
	}
	return f.resp, f.err
}

func TestDevLaunchesWithPackagerHostOnlyWithoutADevClientDeepLink(t *testing.T) {
	withDevClient := t.TempDir()
	if err := os.WriteFile(filepath.Join(withDevClient, "package.json"), []byte(`{"dependencies":{"expo":"*","expo-dev-client":"*"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	withoutDevClient := t.TempDir()
	if err := os.WriteFile(filepath.Join(withoutDevClient, "package.json"), []byte(`{"dependencies":{"expo":"*"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name           string
		provider       string
		projectRoot    string
		externalTunnel bool
		want           bool
	}{
		{name: "Expo with expo-dev-client opens the deep link", provider: "expo", projectRoot: withDevClient},
		{name: "Expo without expo-dev-client launches with Metro's address", provider: "expo", projectRoot: withoutDevClient, want: true},
		{name: "a customer-run Expo tunnel opens the deep link", provider: "expo", projectRoot: withoutDevClient, externalTunnel: true},
		{name: "bare React Native launches with Metro's address", provider: "react-native", projectRoot: withDevClient, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := devLaunchesWithPackagerHost(tt.provider, tt.projectRoot, tt.externalTunnel); got != tt.want {
				t.Fatalf("devLaunchesWithPackagerHost() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRetargetHotReloadDeviceExpoOpensReplacementDeepLink(t *testing.T) {
	requester := &fakeWorkerSessionRequester{resp: []byte(`{"success":true,"action":"open_url"}`)}
	result := &hotreload.StartResult{
		TunnelURL:   "https://hr-a-new.relay.example",
		DeepLinkURL: "myapp://expo-development-client/?url=https%3A%2F%2Fhr-a-new.relay.example",
		Transport:   "relay",
		RelayID:     "a-new",
	}

	if err := retargetHotReloadDevice(context.Background(), requester, testSession(2), false, "ios", "com.example.app", result); err != nil {
		t.Fatalf("retargetHotReloadDevice() error = %v", err)
	}
	if requester.sessionIndex != 2 || requester.path != "/open_url" {
		t.Fatalf("request target = session %d path %s, want session 2 /open_url", requester.sessionIndex, requester.path)
	}
	if requester.body["url"] != result.DeepLinkURL {
		t.Fatalf("open_url body = %+v, want replacement deep link", requester.body)
	}
}

func TestRetargetHotReloadDeviceBareRNIOSRelaunchesWithPackagerHost(t *testing.T) {
	requester := &fakeWorkerSessionRequester{resp: []byte(`{"success":true,"action":"launch"}`)}
	result := &hotreload.StartResult{
		TunnelURL: "https://hr-a-new.relay.example",
		Transport: "relay",
		RelayID:   "a-new",
	}

	if err := retargetHotReloadDevice(context.Background(), requester, testSession(1), true, "ios", "com.example.app", result); err != nil {
		t.Fatalf("retargetHotReloadDevice() error = %v", err)
	}
	if requester.sessionIndex != 1 || requester.path != "/launch" {
		t.Fatalf("request target = session %d path %s, want session 1 /launch", requester.sessionIndex, requester.path)
	}
	if requester.body["bundle_id"] != "com.example.app" {
		t.Fatalf("bundle_id = %q, want com.example.app", requester.body["bundle_id"])
	}
	if requester.body["packager_host"] != "hr-a-new.relay.example:443" {
		t.Fatalf("packager_host = %q, want relay host:443", requester.body["packager_host"])
	}
	if requester.body["packager_scheme"] != "https" {
		t.Fatalf("packager_scheme = %q, want https", requester.body["packager_scheme"])
	}
}

func TestRetargetHotReloadDeviceBareRNAndroidUnsupported(t *testing.T) {
	requester := &fakeWorkerSessionRequester{resp: []byte(`{"success":true,"action":"launch"}`)}
	err := retargetHotReloadDevice(
		context.Background(),
		requester,
		testSession(1),
		true,
		"android",
		"com.example.app",
		&hotreload.StartResult{TunnelURL: "https://hr-a-new.relay.example"},
	)
	if err == nil || !strings.Contains(err.Error(), "iOS only") {
		t.Fatalf("retargetHotReloadDevice() error = %v, want iOS-only unsupported error", err)
	}
}

// ---------------------------------------------------------------------------
// Delta push / status file tests
// ---------------------------------------------------------------------------

func TestWaitForDevRebuildCompletion_IgnoresRunningSnapshot(t *testing.T) {
	previousInterval := devRebuildPollInterval
	devRebuildPollInterval = time.Millisecond
	t.Cleanup(func() { devRebuildPollInterval = previousInterval })

	statusPath := testRuntimePath(filepath.Join(t.TempDir(), "status.json"))
	writeDevStatusSnapshot(statusPath, devStatus{
		LastRebuild: &devRebuildInfo{
			Seq:         3,
			Status:      "success",
			CompletedAt: time.Now().UTC().Format(time.RFC3339Nano),
		},
	})

	type waitResult struct {
		rebuild *devRebuildInfo
		err     error
	}
	var progress []devloop.RebuildProgressEvent
	runningObserved := make(chan struct{}, 1)
	resultCh := make(chan waitResult, 1)
	go func() {
		rebuild, err := waitForDevRebuildCompletionWithProgress(
			context.Background(),
			statusPath,
			3,
			time.Second,
			func(event devloop.RebuildProgressEvent) {
				progress = append(progress, event)
				if event.Status == "running" {
					select {
					case runningObserved <- struct{}{}:
					default:
					}
				}
			},
		)
		resultCh <- waitResult{rebuild: rebuild, err: err}
	}()

	writeDevStatusSnapshot(statusPath, devStatus{
		LastRebuild: &devRebuildInfo{
			Seq:    4,
			Status: "running",
		},
	})

	select {
	case result := <-resultCh:
		t.Fatalf("wait returned for running snapshot: rebuild=%#v err=%v", result.rebuild, result.err)
	case <-runningObserved:
	case <-time.After(time.Second):
		t.Fatal("waitForDevRebuildCompletion() did not observe running snapshot")
	}

	writeDevStatusSnapshot(statusPath, devStatus{
		LastRebuild: &devRebuildInfo{
			Seq:         4,
			Status:      "success",
			CompletedAt: time.Now().UTC().Format(time.RFC3339Nano),
		},
	})

	select {
	case result := <-resultCh:
		if result.err != nil {
			t.Fatalf("waitForDevRebuildCompletion() error = %v", result.err)
		}
		if result.rebuild == nil || result.rebuild.Seq != 4 || result.rebuild.Status != "success" {
			t.Fatalf("waitForDevRebuildCompletion() = %#v, want completed seq 4", result.rebuild)
		}
		if !containsRebuildProgressStatus(progress, "running") || !containsRebuildProgressStatus(progress, "success") {
			t.Fatalf("rebuild progress = %#v, want running and success", progress)
		}
	case <-time.After(time.Second):
		t.Fatal("waitForDevRebuildCompletion() did not return after terminal snapshot")
	}
}

// containsRebuildProgressStatus reports whether events contain one status.
func containsRebuildProgressStatus(events []devloop.RebuildProgressEvent, status string) bool {
	for _, event := range events {
		if event.Status == status {
			return true
		}
	}
	return false
}

func TestWaitForDevRebuildCompletion_TimesOut(t *testing.T) {
	previousInterval := devRebuildPollInterval
	devRebuildPollInterval = time.Millisecond
	t.Cleanup(func() { devRebuildPollInterval = previousInterval })

	statusPath := testRuntimePath(filepath.Join(t.TempDir(), "status.json"))
	writeDevStatusSnapshot(statusPath, devStatus{
		LastRebuild: &devRebuildInfo{
			Seq:    2,
			Status: "running",
		},
	})

	rebuild, err := waitForDevRebuildCompletion(context.Background(), statusPath, 1, 20*time.Millisecond)
	if rebuild != nil {
		t.Fatalf("waitForDevRebuildCompletion() rebuild = %#v, want nil", rebuild)
	}
	if !errors.Is(err, errDevRebuildWaitTimeout) {
		t.Fatalf("waitForDevRebuildCompletion() error = %v, want timeout", err)
	}
}

func TestDevRebuildProgressTrackerDeduplicatesLifecycleAndLogs(t *testing.T) {
	tracker := newDevRebuildProgressTracker()
	queuedLog := newDevRebuildLog("info", "Remote build queued")
	queued := &devStatus{
		Build: &devloop.BuildStatus{
			State:       devloop.BuildStateQueued,
			Phase:       "remote_queue",
			RemoteJobID: "job-1",
		},
		LastRebuild: &devRebuildInfo{
			Seq:         4,
			Status:      "running",
			RemoteJobID: "job-1",
			Logs:        []devRebuildLogEntry{queuedLog},
		},
	}

	first := tracker.events(queued)
	if len(first) != 2 {
		t.Fatalf("first progress events = %#v, want lifecycle and log", first)
	}
	if first[0].State != devloop.BuildStateQueued || first[0].Phase != "remote_queue" {
		t.Fatalf("queued lifecycle = %+v", first[0])
	}
	if first[1].Message != "Remote build queued" || first[1].RemoteJobID != "job-1" {
		t.Fatalf("queued log = %+v", first[1])
	}
	if duplicate := tracker.events(queued); len(duplicate) != 0 {
		t.Fatalf("duplicate progress events = %#v", duplicate)
	}

	building := &devStatus{
		Build: &devloop.BuildStatus{
			State:       devloop.BuildStateBuilding,
			Phase:       "compile",
			RemoteJobID: "job-1",
		},
		LastRebuild: &devRebuildInfo{
			Seq:         4,
			Status:      "running",
			RemoteJobID: "job-1",
			Logs: []devRebuildLogEntry{
				queuedLog,
				newDevRebuildLog("info", "Compiling app"),
			},
		},
	}
	next := tracker.events(building)
	if len(next) != 2 || next[0].Phase != "compile" || next[1].Message != "Compiling app" {
		t.Fatalf("building progress events = %#v", next)
	}

	terminal := &devStatus{
		Build: &devloop.BuildStatus{
			State:             devloop.BuildStateSuccess,
			RemoteJobID:       "job-1",
			FreshBuildApplied: true,
			BuiltVersion:      "version-1",
		},
		LastRebuild: &devRebuildInfo{
			Seq:         4,
			Status:      "success",
			CompletedAt: time.Now().UTC().Format(time.RFC3339Nano),
			RemoteJobID: "job-1",
			Logs:        building.LastRebuild.Logs,
		},
	}
	final := tracker.events(terminal)
	if len(final) != 1 || final[0].State != devloop.BuildStateSuccess || final[0].Status != "success" {
		t.Fatalf("terminal progress events = %#v", final)
	}
}

func TestWriteDevRebuildProgressEventUsesPrefixedJSONL(t *testing.T) {
	event := devloop.RebuildProgressEvent{
		Sequence: 4,
		Status:   "running",
		State:    devloop.BuildStateInstalling,
		Phase:    "device_install",
		Message:  "Installing remote build on device",
	}
	var output bytes.Buffer

	writeDevRebuildProgressEvent(&output, event)

	line := strings.TrimSpace(output.String())
	if !strings.HasPrefix(line, devloop.RebuildProgressPrefix) {
		t.Fatalf("progress line = %q, missing prefix", line)
	}
	var decoded devloop.RebuildProgressEvent
	payload := strings.TrimPrefix(line, devloop.RebuildProgressPrefix)
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("decode progress event: %v", err)
	}
	if decoded != event {
		t.Fatalf("decoded progress = %+v, want %+v", decoded, event)
	}
}

func TestWaitForDevRebuildCompletionReturnsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rebuild, err := waitForDevRebuildCompletion(ctx, testRuntimePath(filepath.Join(t.TempDir(), "status.json")), 0, time.Second)

	if rebuild != nil {
		t.Fatalf("cancelled rebuild = %#v, want nil", rebuild)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled error = %v, want context.Canceled", err)
	}
}

func TestWaitForExpectedDevRebuildCompletionReturnsExistingTerminalResult(t *testing.T) {
	previousInterval := devRebuildPollInterval
	devRebuildPollInterval = time.Millisecond
	t.Cleanup(func() { devRebuildPollInterval = previousInterval })
	statusPath := testRuntimePath(filepath.Join(t.TempDir(), "status.json"))
	writeDevStatusSnapshot(statusPath, devStatus{
		Build: &devloop.BuildStatus{State: devloop.BuildStateSuccess},
		LastRebuild: &devRebuildInfo{
			Seq:         7,
			Status:      "success",
			CompletedAt: time.Now().UTC().Format(time.RFC3339Nano),
		},
	})

	rebuild, err := waitForExpectedDevRebuildCompletion(
		context.Background(),
		statusPath,
		7,
		time.Second,
		nil,
	)

	if err != nil {
		t.Fatalf("waitForExpectedDevRebuildCompletion(): %v", err)
	}
	if rebuild == nil || rebuild.Seq != 7 || rebuild.Status != "success" {
		t.Fatalf("terminal rebuild = %#v", rebuild)
	}
}

func TestWaitForExpectedDevRebuildCompletionReturnsRetainedResultAfterNextRebuildStarts(t *testing.T) {
	previousInterval := devRebuildPollInterval
	devRebuildPollInterval = time.Millisecond
	t.Cleanup(func() { devRebuildPollInterval = previousInterval })
	statusPath := testRuntimePath(filepath.Join(t.TempDir(), "status.json"))
	session := &devicesession.DeviceSession{SessionID: "session-1"}
	writeDevStatus(
		statusPath,
		session,
		"https://app.revyl.ai/sessions/session-1",
		"",
		"",
		"",
		"ios",
		7,
		false,
		devRebuildResult{elapsed: time.Second},
	)
	writeDevStatusRebuildStarted(
		statusPath,
		session,
		"https://app.revyl.ai/sessions/session-1",
		"",
		"",
		"",
		"ios",
		8,
		false,
		"ios-dev",
	)

	rebuild, err := waitForExpectedDevRebuildCompletion(
		context.Background(),
		statusPath,
		7,
		time.Second,
		nil,
	)

	if err != nil {
		t.Fatalf("waitForExpectedDevRebuildCompletion(): %v", err)
	}
	if rebuild == nil || rebuild.Seq != 7 || rebuild.Status != "success" {
		t.Fatalf("retained terminal rebuild = %#v", rebuild)
	}
}

func TestWaitForExpectedDevRebuildCompletionRejectsSupersededHandle(t *testing.T) {
	previousInterval := devRebuildPollInterval
	devRebuildPollInterval = time.Millisecond
	t.Cleanup(func() { devRebuildPollInterval = previousInterval })
	statusPath := testRuntimePath(filepath.Join(t.TempDir(), "status.json"))
	writeDevStatusSnapshot(statusPath, devStatus{
		LastRebuild: &devRebuildInfo{
			Seq:         8,
			Status:      "success",
			CompletedAt: time.Now().UTC().Format(time.RFC3339Nano),
		},
	})

	rebuild, err := waitForExpectedDevRebuildCompletion(
		context.Background(),
		statusPath,
		7,
		time.Second,
		nil,
	)

	if rebuild != nil {
		t.Fatalf("superseded rebuild = %#v, want nil", rebuild)
	}
	if !errors.Is(err, errDevRebuildSuperseded) {
		t.Fatalf("superseded error = %v", err)
	}
}

func TestValidateInternalRebuildHandleRejectsDifferentProcessGeneration(t *testing.T) {
	handle := devloop.RebuildHandle{
		ProjectDir:           "/tmp/project",
		Context:              "default",
		BaselineSequence:     3,
		ExpectedSequence:     4,
		ProcessID:            42,
		ProcessStartedAtNano: 100,
	}

	err := validateInternalRebuildHandle(handle, "/tmp/project", "default", 42, 101)

	if err == nil || !strings.Contains(err.Error(), "previous dev-loop process generation") {
		t.Fatalf("validateInternalRebuildHandle() error = %v", err)
	}
}

func TestValidateInternalRebuildHandleAcceptsLegacyNumericGeneration(t *testing.T) {
	handle := devloop.RebuildHandle{
		ProjectDir:           "/tmp/project",
		Context:              "default",
		BaselineSequence:     3,
		ExpectedSequence:     4,
		ProcessID:            42,
		ProcessStartedAtNano: 100,
	}

	err := validateInternalRebuildHandle(handle, "/tmp/project", "default", 42, 100)

	if err != nil {
		t.Fatalf("validateInternalRebuildHandle() error = %v", err)
	}
}

func TestValidateInternalRebuildHandleAcceptsExactGenerationAfterJSONNumberRounding(t *testing.T) {
	const exactProcessStartedAtNano int64 = 1784692688213490950
	handle := devloop.RebuildHandle{
		ProjectDir:           "/tmp/project",
		Context:              "default",
		BaselineSequence:     3,
		ExpectedSequence:     4,
		ProcessID:            42,
		ProcessStartedAtNano: 1784692688213491000,
		ProcessGeneration:    "1784692688213490950",
	}

	err := validateInternalRebuildHandle(
		handle,
		"/tmp/project",
		"default",
		42,
		exactProcessStartedAtNano,
	)

	if err != nil {
		t.Fatalf("validateInternalRebuildHandle() error = %v", err)
	}
}

func TestValidateInternalRebuildHandleRejectsDifferentExactGeneration(t *testing.T) {
	handle := devloop.RebuildHandle{
		ProjectDir:           "/tmp/project",
		Context:              "default",
		BaselineSequence:     3,
		ExpectedSequence:     4,
		ProcessID:            42,
		ProcessStartedAtNano: 100,
		ProcessGeneration:    "101",
	}

	err := validateInternalRebuildHandle(handle, "/tmp/project", "default", 42, 100)

	if err == nil || !strings.Contains(err.Error(), "previous dev-loop process generation") {
		t.Fatalf("validateInternalRebuildHandle() error = %v", err)
	}
}

func TestValidateInternalRebuildHandleRejectsCorrelationMismatch(t *testing.T) {
	base := devloop.RebuildHandle{
		ProjectDir:           "/tmp/project",
		Context:              "default",
		BaselineSequence:     3,
		ExpectedSequence:     4,
		ProcessID:            42,
		ProcessStartedAtNano: 100,
	}
	tests := []struct {
		name    string
		handle  devloop.RebuildHandle
		project string
		context string
		pid     int
		want    string
	}{
		{name: "project", handle: base, project: "/tmp/other", context: "default", pid: 42, want: "does not match"},
		{name: "context", handle: base, project: "/tmp/project", context: "other", pid: 42, want: "does not match"},
		{name: "pid", handle: base, project: "/tmp/project", context: "default", pid: 43, want: "does not match"},
		{
			name: "sequence",
			handle: devloop.RebuildHandle{
				ProjectDir:       "/tmp/project",
				Context:          "default",
				BaselineSequence: 3,
				ExpectedSequence: 5,
				ProcessID:        42,
			},
			project: "/tmp/project",
			context: "default",
			pid:     42,
			want:    "sequence is invalid",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateInternalRebuildHandle(test.handle, test.project, test.context, test.pid, 100)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validateInternalRebuildHandle() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestDevRebuildTerminalError(t *testing.T) {
	tests := []struct {
		name    string
		rebuild *devRebuildInfo
		wantErr bool
	}{
		{name: "success", rebuild: &devRebuildInfo{Status: "success"}},
		{name: "skipped", rebuild: &devRebuildInfo{Status: "skipped"}},
		{name: "build failed", rebuild: &devRebuildInfo{Status: "build_failed", Error: "compile failed"}, wantErr: true},
		{name: "push failed", rebuild: &devRebuildInfo{Status: "push_failed"}, wantErr: true},
		{name: "missing result", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := devRebuildTerminalError(tt.rebuild)
			if (err != nil) != tt.wantErr {
				t.Fatalf("devRebuildTerminalError() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestWriteDevStatus_Success(t *testing.T) {
	dir := t.TempDir()
	statusPath := testRuntimePath(dir + "/status.json")

	session := &devicesession.DeviceSession{
		SessionID: "sess-123",
		ViewerURL: "https://app.revyl.ai/device/sess-123",
	}
	viewerURL := devSessionViewerURL(session, false)

	result := devRebuildResult{
		elapsed:       15 * time.Second,
		buildDuration: 14 * time.Second,
		pushDuration:  1 * time.Second,
		usedDelta:     true,
		dataPreserved: true,
		filesChanged:  2,
		manifest:      &build.AppManifest{Hash: "abc"},
	}

	writeDevStatus(
		statusPath,
		session,
		viewerURL,
		"https://hr-abc.revyl.ai",
		"myapp://expo-development-client/?url=https://hr-abc.revyl.ai",
		"relay",
		"ios",
		3,
		true,
		result,
	)

	data, err := os.ReadFile(statusPath.String())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	var ds devStatus
	if err := json.Unmarshal(data, &ds); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if ds.State != "idle" {
		t.Fatalf("expected state=idle, got %s", ds.State)
	}
	if ds.SessionID != "sess-123" {
		t.Fatalf("expected session_id=sess-123, got %s", ds.SessionID)
	}
	if ds.ViewerURL != "https://app.revyl.ai/sessions/sess-123" {
		t.Fatalf("expected viewer_url=%s, got %s", "https://app.revyl.ai/sessions/sess-123", ds.ViewerURL)
	}
	if ds.TunnelURL != "https://hr-abc.revyl.ai" {
		t.Fatalf("expected tunnel_url=https://hr-abc.revyl.ai, got %s", ds.TunnelURL)
	}
	if ds.DeepLinkURL != "myapp://expo-development-client/?url=https://hr-abc.revyl.ai" {
		t.Fatalf("expected deep_link_url to be persisted, got %s", ds.DeepLinkURL)
	}
	if ds.Transport != "relay" {
		t.Fatalf("expected transport=relay, got %s", ds.Transport)
	}
	if ds.RebuildCount != 3 {
		t.Fatalf("expected rebuild_count=3, got %d", ds.RebuildCount)
	}
	if ds.LastRebuild == nil {
		t.Fatal("expected last_rebuild to be non-nil")
	}
	if ds.LastRebuild.Status != "success" {
		t.Fatalf("expected status=success, got %s", ds.LastRebuild.Status)
	}
	if ds.LastRebuild.PushMode != "delta" {
		t.Fatalf("expected push_mode=delta, got %s", ds.LastRebuild.PushMode)
	}
	if !ds.LastRebuild.DataPreserved {
		t.Fatal("expected data_preserved=true")
	}
	if ds.LastRebuild.FilesChanged != 2 {
		t.Fatalf("expected files_changed=2, got %d", ds.LastRebuild.FilesChanged)
	}
	if len(ds.LastRebuild.Logs) == 0 {
		t.Fatal("expected rebuild logs to be persisted")
	}
	if ds.LastRebuild.Logs[0].Kind != "success" {
		t.Fatalf("expected synthesized success log, got %#v", ds.LastRebuild.Logs[0])
	}
}

func TestWriteDevStatus_PreservesSeedMetadata(t *testing.T) {
	statusPath := testRuntimePath(filepath.Join(t.TempDir(), "status.json"))
	session := &devicesession.DeviceSession{SessionID: "sess-seeded"}

	writeDevStatusRemoteBuildRunning(
		statusPath,
		session,
		"https://app.revyl.ai/sessions/sess-seeded",
		"ios",
		"ios-dev",
		"",
		nil,
		"1.2.3",
		true,
	)
	writeDevStatus(
		statusPath,
		session,
		"https://app.revyl.ai/sessions/sess-seeded",
		"",
		"",
		"",
		"ios",
		0,
		false,
		devRebuildResult{buildMode: "remote"},
	)

	var completed devStatus
	data, err := os.ReadFile(statusPath.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &completed); err != nil {
		t.Fatal(err)
	}
	if !completed.InstalledSeed || completed.SeededVersion != "1.2.3" {
		t.Fatalf("completed seed metadata = (%v, %q), want (true, %q)", completed.InstalledSeed, completed.SeededVersion, "1.2.3")
	}

	writeDevStatusRebuildStarted(
		statusPath,
		session,
		"https://app.revyl.ai/sessions/sess-seeded",
		"",
		"",
		"",
		"ios",
		1,
		false,
		"ios-dev",
	)
	var rebuilding devStatus
	data, err = os.ReadFile(statusPath.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &rebuilding); err != nil {
		t.Fatal(err)
	}
	if !rebuilding.InstalledSeed || rebuilding.SeededVersion != "1.2.3" {
		t.Fatalf("rebuild seed metadata = (%v, %q), want (true, %q)", rebuilding.InstalledSeed, rebuilding.SeededVersion, "1.2.3")
	}
	if rebuilding.BuildMode != "remote" {
		t.Fatalf("rebuild build_mode = %q, want remote", rebuilding.BuildMode)
	}
}

func TestWriteDevStatusRemoteBuildRunningPreservesLegacyValues(t *testing.T) {
	tests := []struct {
		name           string
		remoteJobID    string
		wantBuildState devloop.BuildState
	}{
		{name: "preparing", wantBuildState: devloop.BuildStatePreparing},
		{name: "building", remoteJobID: "job-1", wantBuildState: devloop.BuildStateBuilding},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			statusPath := testRuntimePath(filepath.Join(t.TempDir(), "status.json"))
			writeDevStatusRemoteBuildRunning(
				statusPath,
				&devicesession.DeviceSession{SessionID: "session-1"},
				"https://viewer.example",
				"ios",
				"ios-dev",
				test.remoteJobID,
				nil,
				"",
				false,
			)

			data, err := os.ReadFile(statusPath.String())
			if err != nil {
				t.Fatal(err)
			}
			var status devStatus
			if err := json.Unmarshal(data, &status); err != nil {
				t.Fatal(err)
			}
			if status.State != "building" || status.LastRebuild == nil || status.LastRebuild.Status != "running" {
				t.Fatalf("legacy status = %+v", status)
			}
			if status.Build == nil || status.Build.State != test.wantBuildState {
				t.Fatalf("build status = %+v, want %q", status.Build, test.wantBuildState)
			}
		})
	}
}

func TestSetDevStatusBuildProgressPreservesLoopState(t *testing.T) {
	tests := []struct {
		name  string
		state devloop.BuildState
		phase string
	}{
		{name: "preparing", state: devloop.BuildStatePreparing, phase: "packaging"},
		{name: "queued", state: devloop.BuildStateQueued, phase: "remote_queue"},
		{name: "building", state: devloop.BuildStateBuilding, phase: "compile"},
		{name: "installing", state: devloop.BuildStateInstalling, phase: "device_install"},
		{name: "launching", state: devloop.BuildStateLaunching, phase: "app_launch"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			statusPath := testRuntimePath(filepath.Join(t.TempDir(), "status.json"))
			writeDevStatusSnapshot(statusPath, devStatus{
				State: "building",
				Build: &devloop.BuildStatus{State: devloop.BuildStateBuilding},
				LastRebuild: &devRebuildInfo{
					Status: "running",
				},
			})

			setDevStatusBuildProgress(statusPath, test.state, test.phase, "Build progress")

			data, err := os.ReadFile(statusPath.String())
			if err != nil {
				t.Fatal(err)
			}
			var status devStatus
			if err := json.Unmarshal(data, &status); err != nil {
				t.Fatal(err)
			}
			if status.State != "building" {
				t.Fatalf("loop state = %q, want building", status.State)
			}
			if status.Build == nil || status.Build.State != test.state || status.Build.Phase != test.phase {
				t.Fatalf("build status = %+v, want state=%q phase=%q", status.Build, test.state, test.phase)
			}
		})
	}
}

func TestWriteDevStatus_DoesNotCarrySeedToDifferentSession(t *testing.T) {
	statusPath := testRuntimePath(filepath.Join(t.TempDir(), "status.json"))
	writeDevStatusSnapshot(statusPath, devStatus{
		PID:            os.Getpid(),
		SessionID:      "old-session",
		InstalledSeed:  true,
		SeededVersion:  "1.2.3",
		LastRebuild:    &devRebuildInfo{Status: "running"},
		RebuildCount:   0,
		DeltaCacheWarm: false,
	})

	writeDevStatus(
		statusPath,
		&devicesession.DeviceSession{SessionID: "new-session"},
		"",
		"",
		"",
		"",
		"ios",
		0,
		false,
		devRebuildResult{buildMode: "remote"},
	)

	var status devStatus
	data, err := os.ReadFile(statusPath.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	if status.InstalledSeed || status.SeededVersion != "" {
		t.Fatalf("seed metadata leaked into new session: (%v, %q)", status.InstalledSeed, status.SeededVersion)
	}
}

func TestWriteDevStatusRebuildStarted(t *testing.T) {
	dir := t.TempDir()
	statusPath := testRuntimePath(dir + "/status.json")

	writeDevStatusRebuildStarted(
		statusPath,
		&devicesession.DeviceSession{SessionID: "sess-123"},
		"https://app.revyl.ai/sessions/sess-123",
		"https://hr-abc.revyl.ai",
		"myapp://expo-development-client/?url=https://hr-abc.revyl.ai",
		"relay",
		"ios",
		4,
		true,
		"ios-dev",
	)

	data, err := os.ReadFile(statusPath.String())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	var ds devStatus
	if err := json.Unmarshal(data, &ds); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if ds.State != "building" {
		t.Fatalf("expected state=building, got %s", ds.State)
	}
	if ds.RebuildCount != 4 {
		t.Fatalf("expected rebuild_count=4, got %d", ds.RebuildCount)
	}
	if ds.LastRebuild == nil {
		t.Fatal("expected last_rebuild to be non-nil")
	}
	if ds.LastRebuild.Status != "running" {
		t.Fatalf("expected status=running, got %s", ds.LastRebuild.Status)
	}
	if ds.LastRebuild.PushMode != "pending" {
		t.Fatalf("expected push_mode=pending, got %s", ds.LastRebuild.PushMode)
	}
	if len(ds.LastRebuild.Logs) < 2 {
		t.Fatalf("expected started rebuild logs, got %#v", ds.LastRebuild.Logs)
	}
	if !strings.Contains(ds.LastRebuild.Logs[1].Message, "ios-dev") {
		t.Fatalf("expected platform key in rebuild log, got %#v", ds.LastRebuild.Logs)
	}
}

func TestSanitizeDevRebuildLogMessage(t *testing.T) {
	got := sanitizeDevRebuildLogMessage("\x1b[2K\rBuild\tline\x00\x1b[31mfailed\x1b[0m")
	want := "Build line failed"
	if got != want {
		t.Fatalf("sanitizeDevRebuildLogMessage() = %q, want %q", got, want)
	}
}

func TestWriteDevStatus_BuildFailure(t *testing.T) {
	dir := t.TempDir()
	statusPath := testRuntimePath(dir + "/status.json")

	result := devRebuildResult{
		buildErr:      fmt.Errorf("exit code 65"),
		elapsed:       8 * time.Second,
		buildDuration: 8 * time.Second,
		buildErrors: []build.BuildError{
			{File: "LoginView.swift", Line: 42, Column: 15, Severity: "error", Message: "type mismatch"},
		},
	}

	writeDevStatus(statusPath, nil, "", "", "", "", "ios", 1, false, result)

	data, err := os.ReadFile(statusPath.String())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	var ds devStatus
	if err := json.Unmarshal(data, &ds); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if ds.LastRebuild.Status != "build_failed" {
		t.Fatalf("expected status=build_failed, got %s", ds.LastRebuild.Status)
	}
	if len(ds.LastRebuild.BuildErrors) != 1 {
		t.Fatalf("expected 1 build error, got %d", len(ds.LastRebuild.BuildErrors))
	}
	if ds.LastRebuild.BuildErrors[0].File != "LoginView.swift" {
		t.Fatalf("expected LoginView.swift, got %s", ds.LastRebuild.BuildErrors[0].File)
	}
	if len(ds.LastRebuild.Logs) == 0 || ds.LastRebuild.Logs[0].Kind != "error" {
		t.Fatalf("expected error rebuild log, got %#v", ds.LastRebuild.Logs)
	}
}

func TestWriteDevStatus_CapacityBlockPreservesLegacyFailure(t *testing.T) {
	statusPath := testRuntimePath(filepath.Join(t.TempDir(), "status.json"))
	writeDevStatus(statusPath, nil, "", "", "", "", "ios", 1, false, devRebuildResult{
		buildErr: fmt.Errorf("remote build capacity unavailable"),
	})

	data, err := os.ReadFile(statusPath.String())
	if err != nil {
		t.Fatal(err)
	}
	var status devStatus
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	if status.LastRebuild == nil || status.LastRebuild.Status != "build_failed" {
		t.Fatalf("legacy rebuild status = %+v", status.LastRebuild)
	}
	if status.Build == nil ||
		status.Build.State != devloop.BuildStateCapacityBlocked ||
		!status.Build.Retryable {
		t.Fatalf("additive build status = %+v", status.Build)
	}
	if len(status.LastRebuild.Logs) == 0 || status.LastRebuild.Logs[0].Kind != "warning" {
		t.Fatalf("capacity logs = %+v", status.LastRebuild.Logs)
	}
}

func TestWriteDevStatus_Skipped(t *testing.T) {
	dir := t.TempDir()
	statusPath := testRuntimePath(dir + "/status.json")

	result := devRebuildResult{
		elapsed:  3 * time.Second,
		skipped:  true,
		manifest: &build.AppManifest{Hash: "abc"},
	}

	writeDevStatus(statusPath, nil, "", "", "", "", "ios", 5, true, result)

	data, _ := os.ReadFile(statusPath.String())
	var ds devStatus
	_ = json.Unmarshal(data, &ds)

	if ds.LastRebuild.Status != "skipped" {
		t.Fatalf("expected status=skipped, got %s", ds.LastRebuild.Status)
	}
	if ds.LastRebuild.PushMode != "none" {
		t.Fatalf("expected push_mode=none, got %s", ds.LastRebuild.PushMode)
	}
}

func TestBuildDevStatusOutput_FallsBackToContextTunnelMetadata(t *testing.T) {
	ctxMeta := &DevContext{
		Name:         "default",
		Platform:     "ios",
		SessionID:    "sess-123",
		SessionOwned: true,
		ViewerURL:    "https://app.revyl.ai/sessions/sess-123",
		TunnelURL:    "https://hr-abc.revyl.ai",
		DeepLinkURL:  "myapp://expo-development-client/?url=https://hr-abc.revyl.ai",
		Transport:    "relay",
		State:        devContextStateRunning,
	}

	out := buildDevStatusOutput("default", 4242, ctxMeta, nil)

	if got := out["tunnel_url"]; got != "https://hr-abc.revyl.ai" {
		t.Fatalf("tunnel_url = %v, want relay URL", got)
	}
	if got := out["deep_link_url"]; got != "myapp://expo-development-client/?url=https://hr-abc.revyl.ai" {
		t.Fatalf("deep_link_url = %v, want relay deep link", got)
	}
	if got := out["transport"]; got != "relay" {
		t.Fatalf("transport = %v, want relay", got)
	}
	if got := out["session_id"]; got != "sess-123" {
		t.Fatalf("session_id = %v, want sess-123", got)
	}
}

func TestBuildDevStatusOutput_IncludesSeedMetadata(t *testing.T) {
	out := buildDevStatusOutput("default", 4242, nil, &devStatus{
		InstalledSeed: true,
		SeededVersion: "1.2.3",
	})

	if got := out["installed_seed"]; got != true {
		t.Fatalf("installed_seed = %v, want true", got)
	}
	if got := out["seeded_version"]; got != "1.2.3" {
		t.Fatalf("seeded_version = %v, want 1.2.3", got)
	}
}

func TestParseExternalTunnelInput_HTTPURL(t *testing.T) {
	input := "https://example.ngrok.app"

	parsed, err := parseExternalTunnelInput(input)
	if err != nil {
		t.Fatalf("parseExternalTunnelInput() error = %v", err)
	}

	if parsed.tunnelURL != input {
		t.Fatalf("tunnelURL = %q, want %q", parsed.tunnelURL, input)
	}
	if parsed.deepLinkURL != "" {
		t.Fatalf("deepLinkURL = %q, want empty", parsed.deepLinkURL)
	}
	if parsed.fromDeepLink {
		t.Fatal("fromDeepLink = true, want false")
	}
}

func TestParseExternalTunnelInput_ExpoDeepLink(t *testing.T) {
	input := "myapp://expo-development-client/?url=https%3A%2F%2Fexample.ngrok.app"

	parsed, err := parseExternalTunnelInput(input)
	if err != nil {
		t.Fatalf("parseExternalTunnelInput() error = %v", err)
	}

	if parsed.tunnelURL != "https://example.ngrok.app" {
		t.Fatalf("tunnelURL = %q, want nested tunnel URL", parsed.tunnelURL)
	}
	if parsed.deepLinkURL != input {
		t.Fatalf("deepLinkURL = %q, want original input", parsed.deepLinkURL)
	}
	if !parsed.fromDeepLink {
		t.Fatal("fromDeepLink = false, want true")
	}
}

func TestParseExternalTunnelInput_ExpoDeepLinkWithReadableTunnelURL(t *testing.T) {
	input := "myapp://expo-development-client/?url=https://example.ngrok.app"

	parsed, err := parseExternalTunnelInput(input)
	if err != nil {
		t.Fatalf("parseExternalTunnelInput() error = %v", err)
	}

	if parsed.tunnelURL != "https://example.ngrok.app" {
		t.Fatalf("tunnelURL = %q, want nested tunnel URL", parsed.tunnelURL)
	}
	if parsed.deepLinkURL != input {
		t.Fatalf("deepLinkURL = %q, want original input", parsed.deepLinkURL)
	}
	if !parsed.fromDeepLink {
		t.Fatal("fromDeepLink = false, want true")
	}
}

func TestParseExternalTunnelInput_ExpPrefixedDeepLink(t *testing.T) {
	input := "exp+myapp://expo-development-client/?url=https%3A%2F%2Fu.expo.dev%2Fabc%3Fchannel-name%3Dmain"

	parsed, err := parseExternalTunnelInput(input)
	if err != nil {
		t.Fatalf("parseExternalTunnelInput() error = %v", err)
	}

	if parsed.tunnelURL != "https://u.expo.dev/abc?channel-name=main" {
		t.Fatalf("tunnelURL = %q, want decoded nested tunnel URL", parsed.tunnelURL)
	}
	if parsed.deepLinkURL != input {
		t.Fatalf("deepLinkURL = %q, want original input", parsed.deepLinkURL)
	}
}

func TestParseExternalTunnelInput_RejectsDeepLinkWithoutTunnelURL(t *testing.T) {
	_, err := parseExternalTunnelInput("myapp://expo-development-client/")
	if err == nil {
		t.Fatal("parseExternalTunnelInput() error = nil, want error")
	}
	if !strings.Contains(err.Error(), "url=") {
		t.Fatalf("error = %v, want url= hint", err)
	}
}

type warningDevSessionStarter struct {
	warning          string
	receivedHandlers *[]bool
}

func (s warningDevSessionStarter) StartSession(
	ctx context.Context,
	opts devicesession.StartSessionOptions,
) (int, *devicesession.DeviceSession, error) {
	if s.receivedHandlers != nil {
		*s.receivedHandlers = append(*s.receivedHandlers, opts.OnWarning != nil)
	}
	if opts.OnWarning != nil {
		opts.OnWarning(s.warning)
	}
	return 0, &devicesession.DeviceSession{Index: 0, Platform: opts.Platform}, nil
}

func TestStartDevSessionWithProgress_LeavesStandardWarningsToTheSession(t *testing.T) {
	var receivedHandlers []bool
	hooks := &devSessionProgressHooks{
		startSpinner: func(string) {},
		stopSpinner:  func() {},
		printInfo:    func(string, ...interface{}) {},
		printWarning: func(string, ...interface{}) {},
	}

	_, _, err := startDevSessionWithProgress(
		context.Background(),
		warningDevSessionStarter{warning: "unused", receivedHandlers: &receivedHandlers},
		devicesession.StartSessionOptions{Platform: "android"},
		time.Hour,
		hooks,
	)

	if err != nil {
		t.Fatalf("startDevSessionWithProgress() error = %v", err)
	}
	if len(receivedHandlers) != 1 || receivedHandlers[0] {
		t.Fatalf("OnWarning set = %v, want one start with no handler", receivedHandlers)
	}
}

func TestStartDevSessionWithProgress_PrintsWarningsBetweenSpinners(t *testing.T) {
	var mu sync.Mutex
	var events []string
	record := func(event string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}
	hooks := &devSessionProgressHooks{
		startSpinner: func(message string) { record("start " + message) },
		stopSpinner:  func() { record("stop") },
		printInfo:    func(format string, args ...interface{}) { record("info") },
		printWarning: func(format string, args ...interface{}) { record("warning " + fmt.Sprintf(format, args...)) },
	}

	_, _, err := startDevSessionWithProgress(
		context.Background(),
		warningDevSessionStarter{warning: "this Revyl backend predates diagnostics modes and ignores fast mode"},
		devicesession.StartSessionOptions{Platform: "android", DiagnosticsMode: api.DiagnosticsModeFast},
		time.Hour,
		hooks,
	)

	if err != nil {
		t.Fatalf("startDevSessionWithProgress() error = %v", err)
	}
	want := []string{
		"start Provisioning android device...",
		"stop",
		"warning this Revyl backend predates diagnostics modes and ignores fast mode",
		"start Provisioning android device...",
		"stop",
	}
	if strings.Join(events, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events = %q, want %q", events, want)
	}
}
