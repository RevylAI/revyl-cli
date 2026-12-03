//go:build windows

package auth

import (
	"os/exec"
	"testing"
)

func TestWindowsLeavesREVYL_API_KEYInTheEnvironment(t *testing.T) {
	t.Setenv("REVYL_API_KEY", "revyl_sk_windows_sentinel")
	t.Setenv("REVYL_API_KEY_FD", "3")

	ReadInheritedAPIKey()
	if err := ConcealEnvironmentAPIKey(); err != nil {
		t.Fatal(err)
	}

	if value, configured := EnvironmentAPIKey(); value != "revyl_sk_windows_sentinel" || !configured {
		t.Fatalf("EnvironmentAPIKey() = %q, %v", value, configured)
	}
	command := exec.Command("revyl")
	release, err := PassEnvironmentAPIKey(command)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if command.Env != nil || len(command.ExtraFiles) != 0 {
		t.Fatalf("PassEnvironmentAPIKey changed the command: env %d entries, %d extra files", len(command.Env), len(command.ExtraFiles))
	}
	environment, release, err := ExecEnvironmentWithAPIKey([]string{"REVYL_API_KEY=revyl_sk_windows_sentinel"})
	if err != nil {
		t.Fatal(err)
	}
	release()
	if len(environment) != 1 || environment[0] != "REVYL_API_KEY=revyl_sk_windows_sentinel" {
		t.Fatalf("ExecEnvironmentWithAPIKey changed the environment: %d entries", len(environment))
	}
}
