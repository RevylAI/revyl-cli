package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type a11yWorker struct {
	platform  string
	responses map[string]string
	calls     []displaySettingWorkerCall
}

func newA11yWorkerServer(t *testing.T, worker *a11yWorker) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		proxy := "/api/v1/execution/device-proxy/" + flowWorkflowRunID + "/"
		if r.URL.Path == "/api/v1/execution/device-sessions/"+flowSessionID {
			_, _ = fmt.Fprintf(w, `{"id":%q,"org_id":"fixture-org","platform":%q,"viewer_kind":"whep","status":"running","workflow_run_id":%q}`, flowSessionID, worker.platform, flowWorkflowRunID)
			return
		}
		if r.URL.Path == "/api/v1/execution/streaming/worker-connection/"+flowWorkflowRunID {
			_, _ = fmt.Fprintf(w, `{"status":"ready","workflow_run_id":%q}`, flowWorkflowRunID)
			return
		}
		if r.URL.Path == proxy+"health" {
			_, _ = io.WriteString(w, `{"status":"ok","device_connected":true}`)
			return
		}
		action := strings.TrimPrefix(r.URL.Path, proxy)
		response, known := worker.responses[action]
		if !strings.HasPrefix(r.URL.Path, proxy) || !known {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read worker request body: %v", err)
		}
		worker.calls = append(worker.calls, displaySettingWorkerCall{action: r.Method + " " + action, body: string(body)})
		if status, rest, found := strings.Cut(response, " "); found && len(status) == 3 && strings.Trim(status, "0123456789") == "" {
			var code int
			_, _ = fmt.Sscanf(status, "%d", &code)
			w.WriteHeader(code)
			response = rest
		}
		_, _ = io.WriteString(w, response)
	}))
	t.Cleanup(server.Close)
	return server
}

func runA11yCommand(t *testing.T, serverURL string, command *cobra.Command, args ...string) (stdout string, err error, terminal map[string]interface{}) {
	t.Helper()

	stdout, _, err, terminal = runA11yCommandOutput(t, serverURL, command, append([]string{"--json"}, args...)...)
	return stdout, err, terminal
}

func runA11yCommandOutput(t *testing.T, serverURL string, command *cobra.Command, args ...string) (stdout, stderr string, err error, terminal map[string]interface{}) {
	t.Helper()

	withWorkingDirectory(t, t.TempDir())
	t.Setenv("REVYL_API_KEY", "test-api-key")
	t.Setenv(sessionIDEnvVar, "")
	t.Setenv("REVYL_BACKEND_URL", serverURL)
	t.Cleanup(func() {
		command.Flags().VisitAll(func(flag *pflag.Flag) {
			_ = flag.Value.Set(flag.DefValue)
			flag.Changed = false
		})
	})

	cmd := &cobra.Command{Use: command.Use}
	cmd.SetContext(t.Context())
	cmd.Flags().AddFlagSet(command.Flags())
	if err := cmd.ParseFlags(append([]string{"--session-id", flowSessionID}, args...)); err != nil {
		t.Fatal(err)
	}
	return runStopWithAnalytics(t, cmd, command.RunE, nil)
}

func a11yActionSuccess(action string) string {
	return fmt.Sprintf(`{"success":true,"action":%q,"latency_ms":1}`, action)
}

func TestDeviceA11ySetSendsEachSettingToItsWorkerEndpoint(t *testing.T) {
	worker := &a11yWorker{platform: "android", responses: map[string]string{
		"set_font_size":              a11yActionSuccess("set_font_size"),
		"set_appearance":             a11yActionSuccess("set_appearance"),
		"set_accessibility_settings": a11yActionSuccess("set_accessibility_settings"),
	}}
	server := newA11yWorkerServer(t, worker)

	stdout, err, terminal := runA11yCommand(t, server.URL, deviceA11ySetCmd,
		"--font-size", "2.0", "--appearance", "Dark", "--bold-text", "--reduce-motion=false", "--display-size", "Largest", "--increase-contrast")

	if err != nil {
		t.Fatalf("command error = %v", err)
	}
	want := []displaySettingWorkerCall{
		{"POST set_font_size", `{"scale":"2.0"}`},
		{"POST set_appearance", `{"appearance":"dark"}`},
		{"POST set_accessibility_settings", `{"bold_text":true,"reduce_motion":false,"display_size":"largest","increase_contrast":true}`},
	}
	if fmt.Sprint(worker.calls) != fmt.Sprint(want) {
		t.Fatalf("worker calls = %+v, want %+v", worker.calls, want)
	}
	if wantOutput := `{"status":"set","font_size":"2.0","appearance":"dark","bold_text":true,"reduce_motion":false,"display_size":"largest","increase_contrast":true}`; compactJSON(t, stdout) != wantOutput {
		t.Fatalf("stdout = %s, want %s", stdout, wantOutput)
	}
	for name, property := range terminal {
		if value, ok := property.(string); ok && (strings.EqualFold(value, "largest") || value == "2.0") {
			t.Fatalf("terminal analytics property %s captured a flag value", name)
		}
	}
}

func TestDeviceA11ySetSendsOnlyTheNamedAccessibilitySetting(t *testing.T) {
	worker := &a11yWorker{platform: "ios", responses: map[string]string{
		"set_accessibility_settings": a11yActionSuccess("set_accessibility_settings"),
	}}
	server := newA11yWorkerServer(t, worker)

	_, err, _ := runA11yCommand(t, server.URL, deviceA11ySetCmd, "--increase-contrast")

	if err != nil {
		t.Fatalf("command error = %v", err)
	}
	want := []displaySettingWorkerCall{{"POST set_accessibility_settings", `{"increase_contrast":true}`}}
	if fmt.Sprint(worker.calls) != fmt.Sprint(want) {
		t.Fatalf("worker calls = %+v, want %+v", worker.calls, want)
	}
}

func TestDeviceA11ySetRefusesWhatTheSessionCannotApplyBeforeAnyWorkerCall(t *testing.T) {
	for _, tc := range []struct {
		name     string
		platform string
		args     []string
		want     string
	}{
		{"bold text on iOS", "ios", []string{"--bold-text"}, "bold text is not available on an iOS simulator, which has no simctl option for it; it works on Android 12 (API 31) or later"},
		{"turning bold text off on iOS", "ios", []string{"--bold-text=false"}, "bold text is not available on an iOS simulator, which has no simctl option for it; it works on Android 12 (API 31) or later"},
		{"reduce motion on iOS", "ios", []string{"--reduce-motion"}, "reduce motion is not available on an iOS simulator, which has no simctl option for it; it works on Android"},
		{"display size on iOS", "ios", []string{"--display-size", "large"}, "display size is an Android setting; iOS has no display size"},
		{"content size code on Android", "android", []string{"--font-size", "ax-xxxl"}, fontSizeAndroidCodeRefusal},
		{"web session", "web", []string{"--increase-contrast"}, "revyl device a11y is not available on platform web; it needs an iOS simulator or Android emulator session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := &a11yWorker{platform: tc.platform, responses: map[string]string{}}
			server := newA11yWorkerServer(t, worker)

			stdout, err, _ := runA11yCommand(t, server.URL, deviceA11ySetCmd, tc.args...)

			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if len(worker.calls) != 0 || stdout != "" {
				t.Fatalf("worker calls = %+v, stdout = %q, want neither", worker.calls, stdout)
			}
		})
	}
}

func TestDeviceA11ySetRefusesBadValuesBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "name at least one setting to change: --font-size, --appearance, --bold-text, --reduce-motion, --display-size or --increase-contrast"},
		{[]string{"--display-size", "huge"}, `display size must be small, default, large or largest; got "huge"`},
		{[]string{"--appearance", "sepia"}, appearanceRefusal},
		{[]string{"--font-size", "3.0"}, fmt.Sprintf(fontSizeShapeRefusal, "3.0")},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			_, err, _ := runA11yCommand(t, newRefuseEveryRequestServer(t).URL, deviceA11ySetCmd, tc.args...)

			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDeviceA11ySetNamesWhatItAppliedBeforeAWorkerRefusal(t *testing.T) {
	worker := &a11yWorker{platform: "android", responses: map[string]string{
		"set_font_size":              a11yActionSuccess("set_font_size"),
		"set_accessibility_settings": `{"success":false,"action":"set_accessibility_settings","latency_ms":0,"error":"Bold text needs Android 12 (API 31) or later; this emulator runs API 30"}`,
	}}
	server := newA11yWorkerServer(t, worker)

	stdout, err, _ := runA11yCommand(t, server.URL, deviceA11ySetCmd, "--font-size", "1.3", "--bold-text")

	if want := "set the font size, but setting the accessibility settings failed: Bold text needs Android 12 (API 31) or later; this emulator runs API 30"; err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want nothing on failure", stdout)
	}
}

func TestDeviceA11ySetStillSendsTheOtherSettingsAfterAWorkerRefusal(t *testing.T) {
	worker := &a11yWorker{platform: "android", responses: map[string]string{
		"set_font_size":              `{"success":false,"action":"set_font_size","latency_ms":0,"error":"adb went away"}`,
		"set_appearance":             a11yActionSuccess("set_appearance"),
		"set_accessibility_settings": a11yActionSuccess("set_accessibility_settings"),
	}}
	server := newA11yWorkerServer(t, worker)

	stdout, err, _ := runA11yCommand(t, server.URL, deviceA11ySetCmd, "--font-size", "1.3", "--appearance", "dark", "--increase-contrast")

	if want := "set the appearance and the accessibility settings, but setting the font size failed: adb went away"; err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	want := []displaySettingWorkerCall{
		{"POST set_font_size", `{"scale":"1.3"}`},
		{"POST set_appearance", `{"appearance":"dark"}`},
		{"POST set_accessibility_settings", `{"increase_contrast":true}`},
	}
	if fmt.Sprint(worker.calls) != fmt.Sprint(want) {
		t.Fatalf("worker calls = %+v, want %+v", worker.calls, want)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want nothing on failure", stdout)
	}
}

func TestDeviceA11yCommandsExplainAWorkerWithoutAccessibilitySettings(t *testing.T) {
	for _, tc := range []struct {
		command *cobra.Command
		action  string
		args    []string
		want    string
	}{
		{deviceA11ySetCmd, "set_accessibility_settings", []string{"--increase-contrast"}, "setting the accessibility settings failed: this session's device worker predates accessibility settings; start a new session to use revyl device a11y"},
		{deviceA11yGetCmd, "accessibility_settings", nil, "reading the accessibility settings failed: this session's device worker predates accessibility settings; start a new session to use revyl device a11y"},
		{deviceA11yResetCmd, "reset_accessibility_settings", nil, "resetting the accessibility settings failed: this session's device worker predates accessibility settings; start a new session to use revyl device a11y"},
	} {
		t.Run(tc.command.Name(), func(t *testing.T) {
			worker := &a11yWorker{platform: "android", responses: map[string]string{
				tc.action: `404 {"detail":"Not Found"}`,
			}}
			server := newA11yWorkerServer(t, worker)

			_, err, _ := runA11yCommand(t, server.URL, tc.command, tc.args...)

			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDeviceA11yGetPrintsTheSettingsTheDeviceReports(t *testing.T) {
	for _, tc := range []struct {
		platform string
		report   string
	}{
		{"android", `{"font_size":"2.0","appearance":"dark","bold_text":true,"reduce_motion":true,"display_size":"largest","display_density_dpi":540,"increase_contrast":true}`},
		{"ios", `{"font_size":"ax-xxxl","appearance":"light","bold_text":null,"reduce_motion":null,"display_size":null,"display_density_dpi":null,"increase_contrast":false}`},
	} {
		t.Run(tc.platform, func(t *testing.T) {
			worker := &a11yWorker{platform: tc.platform, responses: map[string]string{"accessibility_settings": tc.report}}
			server := newA11yWorkerServer(t, worker)

			stdout, err, _ := runA11yCommand(t, server.URL, deviceA11yGetCmd)

			if err != nil {
				t.Fatalf("command error = %v", err)
			}
			if len(worker.calls) != 1 || worker.calls[0].action != "GET accessibility_settings" {
				t.Fatalf("worker calls = %+v, want one GET accessibility_settings", worker.calls)
			}
			if got := compactJSON(t, stdout); got != tc.report {
				t.Fatalf("stdout = %s, want %s", got, tc.report)
			}
		})
	}
}

func TestDeviceA11yGetPrintsItsTableOnStdout(t *testing.T) {
	worker := &a11yWorker{platform: "android", responses: map[string]string{
		"accessibility_settings": `{"font_size":"2.0","appearance":"dark","bold_text":true,"reduce_motion":false,"display_size":"largest","display_density_dpi":540,"increase_contrast":true}`,
	}}
	server := newA11yWorkerServer(t, worker)

	stdout, stderr, err, _ := runA11yCommandOutput(t, server.URL, deviceA11yGetCmd)

	if err != nil {
		t.Fatalf("command error = %v", err)
	}
	want := strings.Join([]string{
		"Font size:         2.0",
		"Appearance:        dark",
		"Bold text:         on",
		"Reduce motion:     off",
		"Display size:      largest (540 dpi)",
		"Increase contrast: on",
	}, "\n") + "\n"
	if stdout != want {
		t.Fatalf("stdout = %q, want %q", stdout, want)
	}
	if strings.Contains(stderr, "Font size") {
		t.Fatalf("stderr = %q, want the table only on stdout", stderr)
	}
}

func TestDeviceA11ySetAndResetConfirmOnStderr(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command *cobra.Command
		action  string
		args    []string
		want    string
	}{
		{"set", deviceA11ySetCmd, "set_accessibility_settings", []string{"--reduce-motion"}, "Accessibility settings set: reduce motion on"},
		{"reset", deviceA11yResetCmd, "reset_accessibility_settings", nil, "Accessibility settings reset to the defaults"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := &a11yWorker{platform: "android", responses: map[string]string{tc.action: a11yActionSuccess(tc.action)}}
			server := newA11yWorkerServer(t, worker)

			stdout, stderr, err, _ := runA11yCommandOutput(t, server.URL, tc.command, tc.args...)

			if err != nil {
				t.Fatalf("command error = %v", err)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want nothing", stdout)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Fatalf("stderr = %q, want %q", stderr, tc.want)
			}
		})
	}
}

func TestDeviceA11yResetAsksTheWorkerToReset(t *testing.T) {
	worker := &a11yWorker{platform: "ios", responses: map[string]string{
		"reset_accessibility_settings": a11yActionSuccess("reset_accessibility_settings"),
	}}
	server := newA11yWorkerServer(t, worker)

	stdout, err, _ := runA11yCommand(t, server.URL, deviceA11yResetCmd)

	if err != nil {
		t.Fatalf("command error = %v", err)
	}
	if want := []displaySettingWorkerCall{{"POST reset_accessibility_settings", "{}"}}; fmt.Sprint(worker.calls) != fmt.Sprint(want) {
		t.Fatalf("worker calls = %+v, want %+v", worker.calls, want)
	}
	if got := compactJSON(t, stdout); got != `{"status":"reset"}` {
		t.Fatalf("stdout = %s", got)
	}
}

func TestDeviceStartRefusesAccessibilitySettingsItCannotApplyBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"bold text on iOS", []string{"--platform", "ios", "--bold-text"}, "bold text is not available on an iOS simulator, which has no simctl option for it; it works on Android 12 (API 31) or later"},
		{"reduce motion on iOS", []string{"--platform", "ios", "--reduce-motion"}, "reduce motion is not available on an iOS simulator, which has no simctl option for it; it works on Android"},
		{"bold text off on iOS", []string{"--platform", "ios", "--bold-text=false"}, "bold text is not available on an iOS simulator, which has no simctl option for it; it works on Android 12 (API 31) or later"},
		{"reduce motion off on iOS", []string{"--platform", "ios", "--reduce-motion=false"}, "reduce motion is not available on an iOS simulator, which has no simctl option for it; it works on Android"},
		{"display size on iOS", []string{"--platform", "ios", "--display-size", "large"}, "display size is an Android setting; iOS has no display size"},
		{"display size on the default platform", []string{"--display-size", "large"}, "display size is an Android setting; iOS has no display size"},
		{"unknown display size", []string{"--platform", "android", "--display-size", "huge"}, `display size must be small, default, large or largest; got "huge"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withWorkingDirectory(t, t.TempDir())
			t.Setenv("REVYL_API_KEY", "test-api-key")
			t.Setenv("REVYL_BACKEND_URL", newRefuseEveryRequestServer(t).URL)
			cmd := &cobra.Command{Use: "start"}
			cmd.SetContext(t.Context())
			cmd.Flags().AddFlagSet(deviceStartCmd.Flags())
			t.Cleanup(func() {
				for _, name := range []string{"platform", "bold-text", "reduce-motion", "display-size", "json"} {
					flag := cmd.Flags().Lookup(name)
					_ = flag.Value.Set(flag.DefValue)
					flag.Changed = false
				}
			})
			if err := cmd.ParseFlags(append([]string{"--json"}, tc.args...)); err != nil {
				t.Fatal(err)
			}

			var err error
			stdout, stderr := captureStdoutAndStderrSeparate(t, func() { err = deviceStartCmd.RunE(cmd, nil) })

			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if stdout != "" || stderr != "" {
				t.Fatalf("stdout = %q, stderr = %q, want no output before the refusal", stdout, stderr)
			}
		})
	}
}

func TestDeviceStartInsideAComputerRefusesANamedAccessibilityFlagSetOff(t *testing.T) {
	for _, flag := range []string{"bold-text", "reduce-motion", "increase-contrast"} {
		t.Run(flag, func(t *testing.T) {
			withWorkingDirectory(t, t.TempDir())
			var writes []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/entity/users/get_user_uuid" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"user_id":"user-1","org_id":"org-1","email":"test@example.com","concurrency_limit":1}`))
					return
				}
				if r.Method != http.MethodGet {
					writes = append(writes, r.Method+" "+r.URL.Path)
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(server.Close)
			t.Setenv("REVYL_API_KEY", "test-api-key")
			t.Setenv("REVYL_BACKEND_URL", server.URL)
			cmd := &cobra.Command{Use: "start"}
			cmd.SetContext(t.Context())
			cmd.Flags().AddFlagSet(deviceStartCmd.Flags())
			t.Cleanup(func() {
				for _, name := range []string{"platform", "app-id", "computer", flag, "json"} {
					f := cmd.Flags().Lookup(name)
					_ = f.Value.Set(f.DefValue)
					f.Changed = false
				}
			})
			if err := cmd.ParseFlags([]string{"--json", "--platform", "android", "--app-id", "app-123", "--computer", "00000000-0000-4000-8000-000000000050", "--" + flag + "=false"}); err != nil {
				t.Fatal(err)
			}

			var err error
			captureStdoutAndStderrSeparate(t, func() { err = deviceStartCmd.RunE(cmd, nil) })

			if want := "a session inside a computer launches the app with its default run options"; err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want %q", err, want)
			}
			if len(writes) != 0 {
				t.Fatalf("requests that change state before the refusal = %v, want none", writes)
			}
		})
	}
}

func TestWebDeviceStartRefusesAccessibilitySettings(t *testing.T) {
	for _, tc := range []struct{ flag, value string }{
		{"bold-text", "true"}, {"bold-text", "false"},
		{"reduce-motion", "true"}, {"reduce-motion", "false"},
		{"display-size", "large"},
		{"increase-contrast", "true"}, {"increase-contrast", "false"},
	} {
		flag := tc.flag
		t.Run(flag+"="+tc.value, func(t *testing.T) {
			cmd := &cobra.Command{Use: "start"}
			cmd.Flags().AddFlagSet(deviceStartCmd.Flags())
			t.Cleanup(func() {
				f := cmd.Flags().Lookup(flag)
				_ = f.Value.Set(f.DefValue)
				f.Changed = false
			})
			if err := cmd.Flags().Set(flag, tc.value); err != nil {
				t.Fatal(err)
			}

			err := runWebDeviceStart(cmd)

			if want := "--" + flag + " is not available on platform web"; err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
		})
	}
}

func compactJSON(t *testing.T, raw string) string {
	t.Helper()

	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(raw)); err != nil {
		t.Fatalf("output is not one JSON document: %v\n%s", err, raw)
	}
	return compact.String()
}
