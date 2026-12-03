package devicesession

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/revyl/cli/internal/api"
)

func startDeviceRequestBody(t *testing.T, opts StartSessionOptions) string {
	t.Helper()

	var startBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution/start_device":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read start_device body: %v", err)
			}
			startBody = string(body)
			_, _ = w.Write([]byte(`{"workflow_run_id":"` + startIDWorkflowRunID + `","session_id":"` + startIDSessionID + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/streaming/worker-connection/"+startIDWorkflowRunID:
			_, _ = w.Write([]byte(`{"status":"ready","workflow_run_id":"` + startIDWorkflowRunID + `","worker_ws_url":"ws://` + r.Host + `/ws/stream?token=test"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution/device-proxy/"+startIDWorkflowRunID+"/health":
			_, _ = w.Write([]byte(`{"status":"ok","device_connected":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	mgr := NewDeviceSessionManager(api.NewClientWithBaseURL("test-key", server.URL), t.TempDir())
	index, _, err := mgr.StartSession(context.Background(), opts)
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	t.Cleanup(func() { mgr.StopIdleTimer(index) })
	return startBody
}

func TestStartSessionWithoutFontSizeOrAppearanceKeepsItsRequestBody(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		opts StartSessionOptions
		want string
	}{
		{"no run options", StartSessionOptions{Platform: "ios"}, `{"platform":"ios","is_simulation":true,"idle_timeout_seconds":900}`},
		{"existing run options", StartSessionOptions{Platform: "android", SkipAppInstall: true, InitialLocale: "fr_FR", InitialOrientation: "landscape"}, `{"platform":"android","is_simulation":true,"idle_timeout_seconds":900,"run_config":{"execution_mode":{"skip_app_install":true,"initial_orientation":"landscape","initial_locale":"fr_FR"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := startDeviceRequestBody(t, tc.opts); got != tc.want {
				t.Fatalf("start_device body = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestStartSessionForwardsFontSizeAndAppearance(t *testing.T) {
	t.Parallel()

	body := startDeviceRequestBody(t, StartSessionOptions{Platform: "ios", InitialFontSize: " ax-xxxl ", InitialAppearance: "dark"})

	if want := `"run_config":{"execution_mode":{"initial_font_size":"ax-xxxl","initial_appearance":"dark"}}`; !strings.Contains(body, want) {
		t.Fatalf("start_device body = %s, want it to contain %s", body, want)
	}
}

func TestStartSessionForwardsAnAndroidFontScale(t *testing.T) {
	t.Parallel()

	body := startDeviceRequestBody(t, StartSessionOptions{Platform: "android", InitialFontSize: "2.0"})

	if want := `"run_config":{"execution_mode":{"initial_font_size":"2.0"}}`; !strings.Contains(body, want) {
		t.Fatalf("start_device body = %s, want it to contain %s", body, want)
	}
}

func TestStartSessionForwardsAccessibilitySettings(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		opts StartSessionOptions
		want string
	}{
		{"every Android setting", StartSessionOptions{Platform: "android", InitialBoldText: boolPointer(true), InitialReduceMotion: boolPointer(true), InitialDisplaySize: " Largest ", InitialIncreaseContrast: boolPointer(true)}, `"run_config":{"execution_mode":{"initial_bold_text":true,"initial_reduce_motion":true,"initial_display_size":"largest","initial_increase_contrast":true}}`},
		{"increase contrast on iOS", StartSessionOptions{Platform: "ios", InitialIncreaseContrast: boolPointer(true)}, `"run_config":{"execution_mode":{"initial_increase_contrast":true}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if body := startDeviceRequestBody(t, tc.opts); !strings.Contains(body, tc.want) {
				t.Fatalf("start_device body = %s, want it to contain %s", body, tc.want)
			}
		})
	}
}

func TestStartSessionRefusesAccessibilitySettingsItCannotApply(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/telemetry/cli-traces" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		t.Errorf("unexpected API call %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	for _, tc := range []struct {
		name string
		opts StartSessionOptions
		want string
	}{
		{"bold text on iOS", StartSessionOptions{Platform: "ios", InitialBoldText: boolPointer(true)}, "bold text is not available on an iOS simulator"},
		{"bold text off on iOS", StartSessionOptions{Platform: "ios", InitialBoldText: boolPointer(false)}, "bold text is not available on an iOS simulator"},
		{"reduce motion on iOS", StartSessionOptions{Platform: "ios", InitialReduceMotion: boolPointer(true)}, "reduce motion is not available on an iOS simulator"},
		{"reduce motion off on iOS", StartSessionOptions{Platform: "ios", InitialReduceMotion: boolPointer(false)}, "reduce motion is not available on an iOS simulator"},
		{"display size on iOS", StartSessionOptions{Platform: "ios", InitialDisplaySize: "large"}, "display size is an Android setting; iOS has no display size"},
		{"unknown display size", StartSessionOptions{Platform: "android", InitialDisplaySize: "huge"}, `display size must be small, default, large or largest; got "huge"`},
		{"web bold text", StartSessionOptions{Platform: "web", AppID: webFixtureAppID, InitialBoldText: boolPointer(true)}, "bold_text is not available on platform web"},
		{"web increase contrast", StartSessionOptions{Platform: "web", AppID: webFixtureAppID, InitialIncreaseContrast: boolPointer(true)}, "increase_contrast is not available on platform web"},
		{"web increase contrast off", StartSessionOptions{Platform: "web", AppID: webFixtureAppID, InitialIncreaseContrast: boolPointer(false)}, "increase_contrast is not available on platform web"},
		{"web bold text off", StartSessionOptions{Platform: "web", AppID: webFixtureAppID, InitialBoldText: boolPointer(false)}, "bold_text is not available on platform web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewDeviceSessionManager(api.NewClientWithBaseURL("test-key", server.URL), t.TempDir())
			_, _, err := mgr.StartSession(context.Background(), tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("StartSession() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestStartSessionRefusesFontSizeAndAppearanceItCannotApply(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/telemetry/cli-traces" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		t.Errorf("unexpected API call %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	for _, tc := range []struct {
		name string
		opts StartSessionOptions
		want string
	}{
		{"unknown appearance", StartSessionOptions{Platform: "ios", InitialAppearance: "sepia"}, `appearance must be 'light' or 'dark'; got "sepia"`},
		{"font scale on iOS", StartSessionOptions{Platform: "ios", InitialFontSize: "2.0"}, `font size "2.0" is a scale, which iOS does not apply as a percentage; pass a content size code instead: no code is exactly 200%, ax-l puts body text at about 194% of the default and ax-xl at about 235%, ax-xxxl is the largest and l the default`},
		{"content size code on Android", StartSessionOptions{Platform: "android", InitialFontSize: "ax-xxxl"}, `font size "ax-xxxl" is an iOS content size code, which Android does not accept; pass a scale from 0.5 to 2.0 instead, for example 2.0 for 200%`},
		{"web font size", StartSessionOptions{Platform: "web", AppID: webFixtureAppID, InitialFontSize: "1.3"}, "font_size is not available on platform web"},
		{"web appearance", StartSessionOptions{Platform: "web", AppID: webFixtureAppID, InitialAppearance: "dark"}, "appearance is not available on platform web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewDeviceSessionManager(api.NewClientWithBaseURL("test-key", server.URL), t.TempDir())
			_, _, err := mgr.StartSession(context.Background(), tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("StartSession() error = %v, want %q", err, tc.want)
			}
		})
	}
}
