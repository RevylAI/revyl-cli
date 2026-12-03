//go:build linux || darwin

package auth

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
)

const environmentKeySentinel = "revyl_sk_environment_key_sentinel"

func TestConcealEnvironmentAPIKeyLeavesTheKeyOutOfEveryProcessRecord(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "-test.run=^TestEnvironmentKeyHelperProcess$")
	command.Env = append(withoutAPIKeyVariables(os.Environ()), environmentKeyHelperVariable+"=parent", "REVYL_API_KEY="+environmentKeySentinel)
	var stderr bytes.Buffer
	command.Stderr = &stderr

	output, err := command.Output()
	if err != nil {
		t.Fatalf("helper: %v\n%s", err, stderr.String())
	}

	want := []string{
		"parent record holds key=false",
		"parent environment holds key=false",
		"parent key=" + environmentKeySentinel,
		"child record holds key=false",
		"child environment holds key=false",
		"child key=" + environmentKeySentinel,
	}
	for _, line := range want {
		if !strings.Contains(string(output), line+"\n") {
			t.Errorf("helper output lacks %q:\n%s", line, output)
		}
	}
}

func TestConcealEnvironmentAPIKeyAlsoRemovesCopiesOfTheKeyUnderOtherNames(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "-test.run=^TestEnvironmentKeyHelperProcess$")
	command.Env = append(withoutAPIKeyVariables(os.Environ()), environmentKeyHelperVariable+"=parent", "REVYL_API_KEY="+environmentKeySentinel, "CI_REVYL_SECRET="+environmentKeySentinel)

	output, err := command.Output()
	if err != nil {
		t.Fatalf("helper: %v", err)
	}

	for _, line := range []string{
		"parent record holds key=false",
		"parent environment holds key=false",
		"parent key=" + environmentKeySentinel,
		"child record holds key=false",
		"child environment holds key=false",
	} {
		if !strings.Contains(string(output), line+"\n") {
			t.Errorf("helper output lacks %q:\n%s", line, output)
		}
	}
}

func TestConcealEnvironmentAPIKeyKeepsTheKeyWhenStartedWithClosedStandardDescriptors(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command("/bin/sh", "-c", `exec "$0" "$1" 0<&- 2>&-`, executable, "-test.run=^TestEnvironmentKeyHelperProcess$")
	command.Env = append(withoutAPIKeyVariables(os.Environ()), environmentKeyHelperVariable+"=parent", "REVYL_API_KEY="+environmentKeySentinel)

	output, err := command.Output()
	if err != nil {
		t.Fatalf("helper: %v\n%s", err, output)
	}

	for _, line := range []string{"parent key=" + environmentKeySentinel, "child key=" + environmentKeySentinel, "parent environment holds key=false"} {
		if !strings.Contains(string(output), line+"\n") {
			t.Errorf("helper output lacks %q:\n%s", line, output)
		}
	}
}

func TestConcealEnvironmentAPIKeyReportsAnErrorWhenItCannotRunAgain(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "-test.run=^TestEnvironmentKeyHelperProcess$")
	oversizedKey := environmentKeySentinel + strings.Repeat("x", maxEnvironmentAPIKeyLength)
	command.Env = append(withoutAPIKeyVariables(os.Environ()), environmentKeyHelperVariable+"=oversized", "REVYL_API_KEY="+oversizedKey)

	output, err := command.Output()
	if err != nil {
		t.Fatalf("helper: %v", err)
	}

	if !strings.HasPrefix(string(output), "oversized conceal failed: ") || strings.Contains(string(output), "record holds") {
		t.Fatalf("helper output = %q; want only the conceal error", output)
	}
}

func TestEnvironmentKeyHelperProcess(t *testing.T) {
	role := os.Getenv(environmentKeyHelperVariable)
	if role == "" {
		t.Skip("runs only as a helper process")
	}
	ReadInheritedAPIKey()
	if err := ConcealEnvironmentAPIKey(); err != nil {
		_, _ = os.Stdout.WriteString(role + " conceal failed: " + err.Error() + "\n")
		return
	}
	record, err := processRecord()
	if err != nil {
		t.Fatal(err)
	}
	value, _ := EnvironmentAPIKey()
	var report strings.Builder
	report.WriteString(role + " record holds key=" + boolText(bytes.Contains(record, []byte(environmentKeySentinel))) + "\n")
	report.WriteString(role + " environment holds key=" + boolText(strings.Contains(strings.Join(os.Environ(), "\n"), environmentKeySentinel)) + "\n")
	report.WriteString(role + " key=" + value + "\n")
	if role == "parent" {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		child := exec.Command(executable, "-test.run=^TestEnvironmentKeyHelperProcess$")
		child.Env = append(withoutAPIKeyVariables(os.Environ()), environmentKeyHelperVariable+"=child")
		release, err := PassEnvironmentAPIKey(child)
		if err != nil {
			t.Fatal(err)
		}
		output, err := child.Output()
		release()
		if err != nil {
			t.Fatalf("child: %v", err)
		}
		report.Write(output)
	}
	_, _ = os.Stdout.WriteString(report.String())
}

func boolText(value bool) string {
	if value {
		return "true"
	}
	return "false"
}
