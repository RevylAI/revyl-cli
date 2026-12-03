//go:build !windows

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

const concealHelperVariable = "REVYL_TEST_CONCEAL_HELPER"

func TestRepositoryCodeCommandsRefuseToRunWhenTheKeyCannotBeMoved(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "-test.run=^TestConcealBeforeRepositoryCodeHelperProcess$")
	var environment []string
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "REVYL_API_KEY") {
			environment = append(environment, entry)
		}
	}
	command.Env = append(environment, concealHelperVariable+"=1", "REVYL_API_KEY="+strings.Repeat("k", 17<<10))

	output, err := command.Output()
	if err != nil {
		t.Fatalf("helper: %v", err)
	}

	if !strings.Contains(string(output), "device tap: runs\n") {
		t.Errorf("an ordinary command was refused:\n%s", output)
	}
	if !strings.Contains(string(output), "dev: refused: ") || !strings.Contains(string(output), "revyl auth login") {
		t.Errorf("dev ran, or its refusal does not say how to proceed:\n%s", output)
	}
}

func TestConcealBeforeRepositoryCodeHelperProcess(t *testing.T) {
	if os.Getenv(concealHelperVariable) == "" {
		t.Skip("runs only as a helper process")
	}
	for _, args := range [][]string{{"device", "tap"}, {"dev"}} {
		outcome := "runs"
		if err := concealAPIKeyBeforeRepositoryCode(args); err != nil {
			outcome = "refused: " + err.Error()
		}
		_, _ = os.Stdout.WriteString(strings.Join(args, " ") + ": " + outcome + "\n")
	}
}
