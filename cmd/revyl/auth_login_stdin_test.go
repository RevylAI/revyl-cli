package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAPIKeyLoginReadsTheKeyFromStandardInput(t *testing.T) {
	const helperProcessVariable = "REVYL_AUTH_STDIN_HELPER_PROCESS"
	const apiKey = "revyl_sk_stdin_login_sentinel"
	if os.Getenv(helperProcessVariable) == "1" {
		rootCmd.SetArgs([]string{"auth", "login", "--api-key"})
		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("execute auth login: %v", err)
		}
		return
	}

	var presentedKey string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		presentedKey = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"user_id":"user-1","org_id":"org-1","email":"agent@example.com"}`))
	}))
	defer backend.Close()
	homeDirectory := t.TempDir()
	command := exec.Command(os.Args[0], "-test.run=^TestAPIKeyLoginReadsTheKeyFromStandardInput$")
	command.Env = append(
		environmentWithoutVariables(helperProcessVariable, "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "REVYL_API_KEY", "REVYL_AUTH_DIRECTORY", "REVYL_BACKEND_URL"),
		helperProcessVariable+"=1",
		"HOME="+homeDirectory,
		"USERPROFILE="+homeDirectory,
		"APPDATA="+filepath.Join(homeDirectory, "AppData", "Roaming"),
		"LOCALAPPDATA="+filepath.Join(homeDirectory, "AppData", "Local"),
		"REVYL_BACKEND_URL="+backend.URL,
		"REVYL_TELEMETRY_DISABLED=1",
	)
	command.Stdin = strings.NewReader(apiKey + "\n")

	output, err := command.CombinedOutput()

	if err != nil {
		t.Fatalf("auth login process error = %v\n%s", err, output)
	}
	if presentedKey != apiKey {
		t.Fatalf("backend received a different key than the one on standard input")
	}
	if strings.Contains(string(output), apiKey) {
		t.Fatal("auth login output exposed the API key")
	}
	credentials, err := os.ReadFile(filepath.Join(homeDirectory, ".revyl", "credentials.json"))
	if err != nil {
		t.Fatalf("read saved credentials: %v", err)
	}
	if !strings.Contains(string(credentials), apiKey) {
		t.Fatal("saved credentials do not hold the key from standard input")
	}
	info, err := os.Stat(filepath.Join(homeDirectory, ".revyl", "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestMaskCredentialForDisplayShowsOnlyThePrefixAndLastFourCharacters(t *testing.T) {
	for credential, want := range map[string]string{
		"revyl_sk_abcdefghijklmnop": "revyl_sk_...mnop",
		"a1b2c3d4e5f6g7h8i9j0":      "...i9j0",
	} {
		if got := maskCredentialForDisplay(credential); got != want {
			t.Errorf("maskCredentialForDisplay(%q) = %q, want %q", credential, got, want)
		}
	}
}
