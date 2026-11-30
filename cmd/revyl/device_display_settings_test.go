package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

type displaySettingWorkerCall struct {
	action string
	body   string
}

func newDisplaySettingServer(t *testing.T, platform, workerResponse string, calls *[]displaySettingWorkerCall) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		proxy := "/api/v1/execution/device-proxy/" + flowWorkflowRunID + "/"
		switch r.URL.Path {
		case "/api/v1/execution/device-sessions/" + flowSessionID:
			_, _ = fmt.Fprintf(w, `{"id":%q,"org_id":"fixture-org","platform":%q,"viewer_kind":"whep","status":"running","workflow_run_id":%q}`, flowSessionID, platform, flowWorkflowRunID)
		case proxy + "health":
			_, _ = io.WriteString(w, `{"status":"ok","device_connected":true}`)
		case proxy + "set_font_size", proxy + "set_appearance":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read worker request body: %v", err)
			}
			action := strings.TrimPrefix(r.URL.Path, proxy)
			*calls = append(*calls, displaySettingWorkerCall{action: action, body: string(body)})
			_, _ = fmt.Fprintf(w, workerResponse, action)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func runDisplaySettingCommand(t *testing.T, serverURL string, command *cobra.Command, args ...string) (stdout string, err error, terminal map[string]interface{}) {
	t.Helper()

	withWorkingDirectory(t, t.TempDir())
	t.Setenv("REVYL_API_KEY", "test-api-key")
	t.Setenv(sessionIDEnvVar, "")
	t.Setenv("REVYL_BACKEND_URL", serverURL)

	cmd := &cobra.Command{Use: command.Use}
	cmd.SetContext(context.Background())
	cmd.Flags().Bool("json", false, "")
	registerSessionTargetFlags(cmd)
	if err := cmd.ParseFlags([]string{"--json", "--session-id", flowSessionID}); err != nil {
		t.Fatal(err)
	}
	stdout, _, err, terminal = runStopWithAnalytics(t, cmd, command.RunE, args)
	return stdout, err, terminal
}

const displaySettingWorkerSuccess = `{"success":true,"action":"%s","latency_ms":1}`

func TestDeviceDisplaySettingCommandsSendTheValueToTheWorker(t *testing.T) {
	for _, tc := range []struct {
		name       string
		command    *cobra.Command
		platform   string
		arg        string
		wantCall   displaySettingWorkerCall
		wantOutput map[string]string
	}{
		{"font size code on iOS", deviceSetFontSizeCmd, "ios", "ax-xxxl", displaySettingWorkerCall{"set_font_size", `{"scale":"ax-xxxl"}`}, map[string]string{"font_size": "ax-xxxl", "status": "set"}},
		{"font scale on Android", deviceSetFontSizeCmd, "android", "1.3", displaySettingWorkerCall{"set_font_size", `{"scale":"1.3"}`}, map[string]string{"font_size": "1.3", "status": "set"}},
		{"appearance on Android", deviceSetAppearanceCmd, "android", "Dark", displaySettingWorkerCall{"set_appearance", `{"appearance":"dark"}`}, map[string]string{"appearance": "dark", "status": "set"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []displaySettingWorkerCall
			server := newDisplaySettingServer(t, tc.platform, displaySettingWorkerSuccess, &calls)

			stdout, err, terminal := runDisplaySettingCommand(t, server.URL, tc.command, tc.arg)

			if err != nil {
				t.Fatalf("command error = %v", err)
			}
			if len(calls) != 1 || calls[0] != tc.wantCall {
				t.Fatalf("worker calls = %+v, want one %+v", calls, tc.wantCall)
			}
			var output map[string]string
			if err := json.Unmarshal([]byte(stdout), &output); err != nil {
				t.Fatalf("stdout is not one JSON document: %v\n%s", err, stdout)
			}
			if fmt.Sprint(output) != fmt.Sprint(tc.wantOutput) {
				t.Fatalf("output = %v, want %v", output, tc.wantOutput)
			}
			for name, property := range terminal {
				if value, ok := property.(string); ok && strings.EqualFold(value, tc.arg) {
					t.Fatalf("terminal analytics property %s captured the argument value", name)
				}
			}
		})
	}
}

func TestDeviceDisplaySettingCommandsAreRefusedOnWebSessions(t *testing.T) {
	for _, tc := range []struct {
		command *cobra.Command
		arg     string
	}{
		{deviceSetFontSizeCmd, "1.3"},
		{deviceSetAppearanceCmd, "dark"},
	} {
		t.Run(tc.command.Name(), func(t *testing.T) {
			var calls []displaySettingWorkerCall
			server := newDisplaySettingServer(t, "web", displaySettingWorkerSuccess, &calls)

			_, err, _ := runDisplaySettingCommand(t, server.URL, tc.command, tc.arg)

			if want := tc.command.Name() + " is not available on platform web"; err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
			if len(calls) != 0 {
				t.Fatalf("worker received %+v, want no calls", calls)
			}
		})
	}
}

func TestDeviceSetFontSizeReportsTheWorkersRefusal(t *testing.T) {
	var calls []displaySettingWorkerCall
	server := newDisplaySettingServer(t, "ios", `{"success":false,"action":"%s","latency_ms":0,"error":"Real-device font-size override is not implemented"}`, &calls)

	stdout, err, _ := runDisplaySettingCommand(t, server.URL, deviceSetFontSizeCmd, "xl")

	if want := "Real-device font-size override is not implemented"; err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want nothing on failure", stdout)
	}
}

const (
	fontSizeShapeRefusal       = `font size must be an Android scale from 0.5 to 2.0 (1.0 is the default, 2.0 is 200%%) or an iOS content size code (xs, s, m, l, xl, xxl, xxxl, ax-m, ax-l, ax-xl, ax-xxl, ax-xxxl); got %q`
	fontSizeAndroidCodeRefusal = `font size "ax-xxxl" is an iOS content size code, which Android does not accept; pass a scale from 0.5 to 2.0 instead, for example 2.0 for 200%`
	fontSizeIOSScaleRefusal    = `font size %q is a scale, which iOS does not apply as a percentage; pass a content size code instead: no code is exactly 200%%, ax-l puts body text at about 194%% of the default and ax-xl at about 235%%, ax-xxxl is the largest and l the default`
	appearanceRefusal          = `appearance must be 'light' or 'dark'; got "sepia"`
)

func newRefuseEveryRequestServer(t *testing.T) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected API call %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestDeviceDisplaySettingCommandsRefuseAValueNoDeviceAcceptsBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		command *cobra.Command
		arg     string
		want    string
	}{
		{deviceSetFontSizeCmd, "huge", fmt.Sprintf(fontSizeShapeRefusal, "huge")},
		{deviceSetFontSizeCmd, "3.0", fmt.Sprintf(fontSizeShapeRefusal, "3.0")},
		{deviceSetFontSizeCmd, "0.4", fmt.Sprintf(fontSizeShapeRefusal, "0.4")},
		{deviceSetFontSizeCmd, "NaN", fmt.Sprintf(fontSizeShapeRefusal, "NaN")},
		{deviceSetAppearanceCmd, "sepia", appearanceRefusal},
	} {
		t.Run(tc.command.Name()+" "+tc.arg, func(t *testing.T) {
			stdout, err, _ := runDisplaySettingCommand(t, newRefuseEveryRequestServer(t).URL, tc.command, tc.arg)

			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want nothing on failure", stdout)
			}
		})
	}
}

func TestDeviceSetFontSizeRefusesAContentSizeCodeOnAndroidBeforeTheWorker(t *testing.T) {
	var calls []displaySettingWorkerCall
	server := newDisplaySettingServer(t, "android", displaySettingWorkerSuccess, &calls)

	stdout, err, _ := runDisplaySettingCommand(t, server.URL, deviceSetFontSizeCmd, "AX-XXXL")

	if err == nil || err.Error() != fontSizeAndroidCodeRefusal {
		t.Fatalf("error = %v, want %q", err, fontSizeAndroidCodeRefusal)
	}
	if len(calls) != 0 {
		t.Fatalf("worker received %+v, want no calls", calls)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want nothing on failure", stdout)
	}
}

func TestDeviceSetFontSizeRefusesAScaleOnIOSBeforeTheWorker(t *testing.T) {
	for _, scale := range []string{"2.0", "1.0"} {
		t.Run(scale, func(t *testing.T) {
			var calls []displaySettingWorkerCall
			server := newDisplaySettingServer(t, "ios", displaySettingWorkerSuccess, &calls)

			stdout, err, _ := runDisplaySettingCommand(t, server.URL, deviceSetFontSizeCmd, scale)

			if want := fmt.Sprintf(fontSizeIOSScaleRefusal, scale); err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
			if len(calls) != 0 {
				t.Fatalf("worker received %+v, want no calls", calls)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want nothing on failure", stdout)
			}
		})
	}
}

func TestWebDeviceStartRefusesFontSizeAndAppearance(t *testing.T) {
	for _, flag := range []string{"font-size", "appearance"} {
		t.Run(flag, func(t *testing.T) {
			cmd := &cobra.Command{Use: "start"}
			cmd.Flags().String(flag, "", "")
			if err := cmd.Flags().Set(flag, "dark"); err != nil {
				t.Fatal(err)
			}

			err := runWebDeviceStart(cmd)

			if want := "--" + flag + " is not available on platform web"; err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
		})
	}
}

func TestDeviceStartRefusesAContentSizeCodeOnAnInferredAndroidPlatformBeforeStarting(t *testing.T) {
	withWorkingDirectory(t, t.TempDir())
	t.Setenv("REVYL_API_KEY", "test-api-key")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/execution/start_device" {
			t.Errorf("start_device was called for a font size Android refuses")
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	cmd := &cobra.Command{Use: "start"}
	cmd.SetContext(context.Background())
	cmd.Flags().AddFlagSet(deviceStartCmd.Flags())
	t.Cleanup(func() {
		for _, name := range []string{"app-url", "font-size", "json"} {
			flag := cmd.Flags().Lookup(name)
			_ = flag.Value.Set(flag.DefValue)
			flag.Changed = false
		}
	})
	if err := cmd.ParseFlags([]string{"--json", "--app-url", "https://example.com/app.apk", "--font-size", "ax-xxxl"}); err != nil {
		t.Fatal(err)
	}

	var err error
	stdout, _ := captureStdoutAndStderrSeparate(t, func() { err = deviceStartCmd.RunE(cmd, nil) })

	if err == nil || err.Error() != fontSizeAndroidCodeRefusal {
		t.Fatalf("error = %v, want %q", err, fontSizeAndroidCodeRefusal)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want nothing on failure", stdout)
	}
}

func TestDeviceStartRefusesAFontSizeOrAppearanceItCannotApplyBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"unknown appearance", []string{"--platform", "ios", "--appearance", "sepia"}, appearanceRefusal},
		{"unknown font size", []string{"--platform", "ios", "--font-size", "huge"}, fmt.Sprintf(fontSizeShapeRefusal, "huge")},
		{"font scale out of range", []string{"--platform", "android", "--font-size", "3.0"}, fmt.Sprintf(fontSizeShapeRefusal, "3.0")},
		{"unknown font size without a platform", []string{"--app-id", "app-123", "--font-size", "huge"}, fmt.Sprintf(fontSizeShapeRefusal, "huge")},
		{"content size code on Android", []string{"--platform", "android", "--font-size", "ax-xxxl", "--appearance", "dark"}, fontSizeAndroidCodeRefusal},
		{"font scale on iOS", []string{"--platform", "ios", "--font-size", "2.0", "--appearance", "dark"}, fmt.Sprintf(fontSizeIOSScaleRefusal, "2.0")},
		{"default font scale on iOS", []string{"--platform", "IOS", "--font-size", "1.0"}, fmt.Sprintf(fontSizeIOSScaleRefusal, "1.0")},
		{"font scale without a platform", []string{"--font-size", "2.0"}, fmt.Sprintf(fontSizeIOSScaleRefusal, "2.0")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withWorkingDirectory(t, t.TempDir())
			t.Setenv("REVYL_API_KEY", "test-api-key")
			t.Setenv("REVYL_BACKEND_URL", newRefuseEveryRequestServer(t).URL)
			cmd := &cobra.Command{Use: "start"}
			cmd.SetContext(context.Background())
			cmd.Flags().AddFlagSet(deviceStartCmd.Flags())
			t.Cleanup(func() {
				for _, name := range []string{"platform", "app-id", "font-size", "appearance", "json"} {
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
