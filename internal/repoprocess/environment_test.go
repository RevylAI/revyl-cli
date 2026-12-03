package repoprocess

import (
	"slices"
	"testing"
)

func TestEnvironmentLeavesOutOnlyTheRevylAPIKey(t *testing.T) {
	got := Environment([]string{
		"PATH=/usr/bin",
		"REVYL_API_KEY=revyl_sk_secret",
		"revyl_api_key=revyl_sk_secret",
		"REVYL_API_KEY_HINT=kept",
		"REVYL_BACKEND_URL=https://backend.revyl.ai",
	})

	want := []string{"PATH=/usr/bin", "REVYL_API_KEY_HINT=kept", "REVYL_BACKEND_URL=https://backend.revyl.ai"}
	if !slices.Equal(got, want) {
		t.Fatalf("Environment() = %q, want %q", got, want)
	}
}
