package main

import (
	"fmt"
	"math"
	"os"
	"time"

	"github.com/revyl/cli/internal/ui"
)

const apiKeyExpiryWarningWindow = 14 * 24 * time.Hour

var credentialKindLabels = map[string]string{
	"person_session": "person session",
	"personal_key":   "personal key",
	"org_key":        "org key",
	"runtime":        "runtime",
	"service":        "service",
}

// credentialKindLabel names a backend credential kind for people, passing an
// unknown kind from a newer backend through unchanged.
func credentialKindLabel(kind string) string {
	if label, ok := credentialKindLabels[kind]; ok {
		return label
	}
	return kind
}

func parseAPIKeyExpiresAt(value *string) (time.Time, bool) {
	if value == nil || *value == "" {
		return time.Time{}, false
	}
	expiresAt, err := time.Parse(time.RFC3339, *value)
	if err != nil {
		return time.Time{}, false
	}
	return expiresAt, true
}

func describeTimeUntilKeyExpiry(expiresAt time.Time) string {
	remaining := time.Until(expiresAt)
	if remaining <= 0 {
		return "expired"
	}
	days := int(math.Ceil(remaining.Hours() / 24))
	if days == 1 {
		return "in 1 day"
	}
	return fmt.Sprintf("in %d days", days)
}

// printAPIKeyExpiryWarning tells the person running the CLI that its API key
// expires soon, as a GitHub Actions annotation when running in a workflow.
func printAPIKeyExpiryWarning(expiresAt time.Time) {
	message := fmt.Sprintf(
		"This Revyl API key expires on %s (%s). Create a replacement in Revyl Settings before then (Personal API keys, or Organization → Org API keys for an org key) and update REVYL_API_KEY wherever it is stored.",
		expiresAt.UTC().Format("2006-01-02"),
		describeTimeUntilKeyExpiry(expiresAt),
	)
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		fmt.Fprintf(os.Stderr, "::warning title=Revyl API key expires soon::%s\n", message)
		return
	}
	ui.PrintWarning("%s", message)
}
