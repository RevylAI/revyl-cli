package auth

import (
	"os"
	"testing"
)

// environmentKeyHelperVariable marks a helper process that tests the key it
// was given, so TestMain leaves REVYL_API_KEY in place for it.
const environmentKeyHelperVariable = "REVYL_TEST_ENVIRONMENT_KEY_HELPER"

// TestMain clears an inherited REVYL_API_KEY so tests opt in to environment credentials.
func TestMain(m *testing.M) {
	if os.Getenv(environmentKeyHelperVariable) == "" {
		if err := os.Unsetenv("REVYL_API_KEY"); err != nil {
			panic("clear REVYL_API_KEY: " + err.Error())
		}
	}
	os.Exit(m.Run())
}
