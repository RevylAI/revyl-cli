package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunAppDeletePromptNamesEverythingTheDeleteChanges(t *testing.T) {
	const otherAppID = "33333333-3333-4333-8333-333333333333"
	cases := []struct {
		name        string
		expoStatus  int
		expoConfigs []map[string]any
		want        []string
		notWant     []string
	}{
		{
			name:       "config left without an app",
			expoStatus: http.StatusOK,
			expoConfigs: []map[string]any{
				{"project_id": "p1", "expo_project_name": "shop", "auto_sync_enabled": true, "ios_app_id": appTestID},
				{"project_id": "p2", "expo_project_name": "shared", "auto_sync_enabled": true, "ios_app_id": appTestID, "android_app_id": otherAppID},
				{"project_id": "p3", "expo_project_name": "unrelated", "auto_sync_enabled": true, "ios_app_id": otherAppID},
			},
			want: []string{
				"Expo: will unlink it from project \"shop\", which then has no app, so auto-sync turns off and Revyl tries to delete its webhook from your EAS account",
				"Expo: will unlink it from project \"shared\"\n",
			},
			notWant: []string{"unrelated"},
		},
		{
			name:        "no config uses the app",
			expoStatus:  http.StatusOK,
			expoConfigs: []map[string]any{{"project_id": "p3", "expo_project_name": "unrelated", "ios_app_id": otherAppID}},
			notWant:     []string{"Expo:"},
		},
		{
			name:       "configs unreadable",
			expoStatus: http.StatusForbidden,
			want:       []string{"Expo: will unlink it from any Expo project config; a config left with no app turns off auto-sync and Revyl tries to delete its webhook from your EAS account"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("REVYL_API_KEY", "test-key")
			withWorkingDir(t, t.TempDir())

			deleteCalled := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/apps/"+appTestID:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": appTestID, "name": "Expo App", "platform": "iOS",
						"versions_count": 1, "latest_version": "1.0",
					})
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/integrations/expo/projects":
					w.WriteHeader(tc.expoStatus)
					_ = json.NewEncoder(w).Encode(map[string]any{"projects": tc.expoConfigs})
				case r.Method == http.MethodDelete:
					deleteCalled = true
					_ = json.NewEncoder(w).Encode(map[string]any{"detached_tests": 0})
				default:
					http.Error(w, "unexpected request", http.StatusNotFound)
				}
			}))
			defer server.Close()
			t.Setenv("REVYL_BACKEND_URL", server.URL)

			originalForce := appDeleteForce
			t.Cleanup(func() { appDeleteForce = originalForce })
			appDeleteForce = false

			cmd := newLeafCommand("delete", runAppDelete)
			cmd.SetContext(context.Background())
			var output string
			withStdin(t, "n\n", func() {
				output = captureStdoutAndStderr(t, func() {
					if err := runAppDelete(cmd, []string{appTestID}); err != nil {
						t.Fatal(err)
					}
				})
			})

			if deleteCalled {
				t.Fatal("declined prompt still sent the delete")
			}
			for _, want := range append([]string{
				"Remote: will delete app and ALL build versions",
				"Tests: will clear the version, branch and build pins of every test that uses it",
			}, tc.want...) {
				if !strings.Contains(output, want) {
					t.Errorf("prompt missing %q\n%s", want, output)
				}
			}
			for _, notWant := range tc.notWant {
				if strings.Contains(output, notWant) {
					t.Errorf("prompt mentions %q\n%s", notWant, output)
				}
			}
		})
	}
}
