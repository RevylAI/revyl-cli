package config

import "testing"

func TestGetAppURLFollowsALoopbackBackendInsteadOfProduction(t *testing.T) {
	for _, tc := range []struct {
		backendURL string
		want       string
	}{
		{"http://localhost:8000", "http://localhost:3123"},
		{"http://127.0.0.1:8000/", "http://localhost:3123"},
		{"http://[::1]:8000", "http://localhost:3123"},
		{"https://backend-staging.revyl.ai", StagingAppURL},
		{"https://Backend-Staging.revyl.ai:443/", StagingAppURL},
		{"https://backend.revyl.ai", ProdAppURL},
		{"", ProdAppURL},
	} {
		t.Run(tc.backendURL, func(t *testing.T) {
			t.Setenv("REVYL_APP_URL", "")
			t.Setenv("REVYL_FRONTEND_PORT", "3123")
			t.Setenv("REVYL_BACKEND_URL", tc.backendURL)

			if got := GetAppURL(false); got != tc.want {
				t.Fatalf("GetAppURL(false) with REVYL_BACKEND_URL=%q = %q, want %q", tc.backendURL, got, tc.want)
			}
		})
	}
}

func TestGetAppURLPrefersAnExplicitAppURLOverALoopbackBackend(t *testing.T) {
	t.Setenv("REVYL_APP_URL", "https://app.example.test/")
	t.Setenv("REVYL_BACKEND_URL", "http://localhost:8000")

	if got := GetAppURL(false); got != "https://app.example.test" {
		t.Fatalf("GetAppURL(false) = %q, want the explicit app URL", got)
	}
}
