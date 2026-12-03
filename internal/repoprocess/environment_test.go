package repoprocess

import (
	"slices"
	"testing"
)

func TestEnvironmentLeavesOutTheRevylAPIKeyUnderAnyName(t *testing.T) {
	got := Environment([]string{
		"PATH=/usr/bin",
		"REVYL_API_KEY=revyl_sk_secret",
		"revyl_api_key=revyl_sk_secret",
		"CI_REVYL_SECRET=revyl_sk_secret",
		"REVYL_API_KEY_HINT=kept",
		"REVYL_BACKEND_URL=https://backend.revyl.ai",
	})

	want := []string{"PATH=/usr/bin", "REVYL_API_KEY_HINT=kept", "REVYL_BACKEND_URL=https://backend.revyl.ai"}
	if !slices.Equal(got, want) {
		t.Fatalf("Environment() = %q, want %q", got, want)
	}
}

func TestEnvironmentLeavesOutConcealedValuesAfterTheKeyLeftTheEnvironment(t *testing.T) {
	previous := concealedValues.values
	concealedValues.values = nil
	t.Cleanup(func() { concealedValues.values = previous })
	ConcealValue("revyl_sk_from_pipe")
	ConcealValue("  ")

	got := Environment([]string{"PATH=/usr/bin", "DEPLOY_KEY=revyl_sk_from_pipe", "EMPTY=", "OTHER=revyl_sk_other"})

	want := []string{"PATH=/usr/bin", "EMPTY=", "OTHER=revyl_sk_other"}
	if !slices.Equal(got, want) {
		t.Fatalf("Environment() = %q, want %q", got, want)
	}
}
