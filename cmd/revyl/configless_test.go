package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/execution"
	"github.com/revyl/cli/internal/testutil"
)

func writeConfiglessLocalYAML(t *testing.T, path, name, buildName string) {
	t.Helper()

	content := `test:
  metadata:
    name: "` + name + `"
    platform: "ios"
  build:
    name: "` + buildName + `"
  blocks:
    - type: instructions
      step_description: "Open inbox"
`

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
}

// setTestHomeDir points os.UserHomeDir at dir on every platform; Windows reads
// USERPROFILE, not HOME.
func setTestHomeDir(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

func withWorkingDir(t *testing.T, dir string) {
	t.Helper()

	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd() error = %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir(%q) error = %v", dir, err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(oldWD)
	})
}

func TestRunTestsPush_BootstrapsConfigWithoutProjectConfig(t *testing.T) {
	t.Setenv("REVYL_API_KEY", "test-key")
	homeDir := t.TempDir()
	testutil.SetHomeDir(t, homeDir)
	if err := os.MkdirAll(filepath.Join(homeDir, ".revyl"), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".revyl", "credentials.json"), []byte(`{"api_key":"file-key","org_id":"org-stale"}`), 0o644); err != nil {
		t.Fatalf("WriteFile(credentials.json) error = %v", err)
	}

	var createReq map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/entity/users/get_user_uuid":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"user_id":"user-1","org_id":"org-live","email":"test@example.com","concurrency_limit":1}`))
		case "/api/v1/apps/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"id":"app-ios","name":"ios-test","platform":"ios","versions_count":2,"latest_version":"1.0.0"}],"total":1,"page":1,"page_size":100,"total_pages":1,"has_next":false,"has_previous":false}`))
		case "/api/v1/tests/create":
			if err := json.NewDecoder(r.Body).Decode(&createReq); err != nil {
				t.Fatalf("Decode create request: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"remote-test-1","version":3}`))
		case "/api/v1/variables/custom/delete_all":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"message":"deleted all"}`))
		case "/api/v1/tests/scripts":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"scripts":[],"count":0}`))
		case "/api/v1/modules/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"message":"ok","result":[]}`))
		case "/api/v1/tests/yaml/validate-yaml":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"is_valid":true,"validation_type":"full_test","errors":0,"warnings":0,"messages":[]}`))
		default:
			t.Fatalf("unexpected request: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)

	tmp := t.TempDir()
	gitInitBuildRepository(t, tmp)
	writeProjectBuildConfig(t, tmp, "project:\n  id: 11111111-1111-4111-8111-111111111111\n")
	withWorkingDir(t, tmp)

	testsDir := filepath.Join(tmp, ".revyl", "tests")
	if err := os.MkdirAll(testsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	testName := "yahoo-login-onboarding-inbox-ios"
	testPath := filepath.Join(testsDir, testName+".yaml")
	writeConfiglessLocalYAML(t, testPath, testName, "ios-test")

	originalPushDryRun := testsPushDryRun
	originalTestsForce := testsForce
	t.Cleanup(func() {
		testsPushDryRun = originalPushDryRun
		testsForce = originalTestsForce
	})
	testsPushDryRun = false
	testsForce = false

	cmd := newLeafCommand("push", runTestsPush)
	if err := runTestsPush(cmd, []string{testName}); err != nil {
		t.Fatalf("runTestsPush() error = %v", err)
	}

	remoteID, err := config.GetLocalTestRemoteID(testsDir, testName)
	if err != nil {
		t.Fatalf("GetLocalTestRemoteID() error = %v", err)
	}
	if remoteID != "remote-test-1" {
		t.Fatalf("local remote_id = %q, want remote-test-1", remoteID)
	}

	localTest, err := config.LoadLocalTest(testPath)
	if err != nil {
		t.Fatalf("LoadLocalTest() error = %v", err)
	}
	if got := localTest.Meta.RemoteID; got != "remote-test-1" {
		t.Fatalf("local remote_id = %q, want remote-test-1", got)
	}
	if got := localTest.Meta.RemoteVersion; got != 3 {
		t.Fatalf("local remote_version = %d, want 3", got)
	}
	if got := createReq["app_id"]; got != "app-ios" {
		t.Fatalf("app_id = %v, want app-ios", got)
	}
	if got := createReq["org_id"]; got != "org-live" {
		t.Fatalf("org_id = %v, want org-live", got)
	}
}

func TestRunTestsPush_StopsWhenBackendYAMLValidationFails(t *testing.T) {
	t.Setenv("REVYL_API_KEY", "test-key")
	testutil.SetHomeDir(t, t.TempDir())

	createCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tests/yaml/validate-yaml":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"is_valid": false,
				"validation_type": "full_test",
				"errors": 1,
				"warnings": 0,
				"messages": [{
					"severity": "error",
					"code": "SCRIPT_NOT_FOUND",
					"message": "Script 'Missing script' was not found in this organization.",
					"field_path": "test.blocks[0].script",
					"line": 9,
					"suggestion": "Create the resource first or use an existing exact name."
				}]
			}`))
		case "/api/v1/tests/create":
			createCalled = true
			t.Fatalf("create should not be called after validation failure")
		default:
			t.Fatalf("unexpected request: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)

	tmp := t.TempDir()
	gitInitBuildRepository(t, tmp)
	writeProjectBuildConfig(t, tmp, "project:\n  id: 11111111-1111-4111-8111-111111111111\n")
	withWorkingDir(t, tmp)
	testsDir := filepath.Join(tmp, ".revyl", "tests")
	if err := os.MkdirAll(testsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	testName := "missing-script"
	writeConfiglessLocalYAML(t, filepath.Join(testsDir, testName+".yaml"), testName, "ios-test")

	originalPushDryRun := testsPushDryRun
	originalTestsForce := testsForce
	t.Cleanup(func() {
		testsPushDryRun = originalPushDryRun
		testsForce = originalTestsForce
	})
	testsPushDryRun = false
	testsForce = false

	cmd := newLeafCommand("push", runTestsPush)
	if err := runTestsPush(cmd, []string{testName}); err == nil {
		t.Fatal("runTestsPush() error = nil, want validation failure")
	}
	if createCalled {
		t.Fatal("create was called after validation failure")
	}
}

func TestRunTestsPushDryRun_WorksWithoutProjectConfig(t *testing.T) {
	t.Setenv("REVYL_API_KEY", "test-key")
	t.Setenv("REVYL_BACKEND_URL", "https://example.invalid")
	testutil.SetHomeDir(t, t.TempDir())

	tmp := t.TempDir()
	gitInitBuildRepository(t, tmp)
	writeProjectBuildConfig(t, tmp, "project:\n  id: 11111111-1111-4111-8111-111111111111\n")
	withWorkingDir(t, tmp)

	testsDir := filepath.Join(tmp, ".revyl", "tests")
	if err := os.MkdirAll(testsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	testName := "local-only-test"
	writeConfiglessLocalYAML(t, filepath.Join(testsDir, testName+".yaml"), testName, "ios-test")

	originalPushDryRun := testsPushDryRun
	originalTestsForce := testsForce
	t.Cleanup(func() {
		testsPushDryRun = originalPushDryRun
		testsForce = originalTestsForce
	})
	testsPushDryRun = true
	testsForce = false

	cmd := newLeafCommand("push", runTestsPush)
	if err := runTestsPush(cmd, []string{testName}); err != nil {
		t.Fatalf("runTestsPush() error = %v", err)
	}

	if _, err := os.Stat(filepath.Join(tmp, ".revyl", "config.yaml")); err != nil {
		t.Fatalf("canonical config missing after dry-run: %v", err)
	}
}

func TestRunTestExec_ResolvesRemoteNameWithoutProjectConfig(t *testing.T) {
	t.Setenv("REVYL_API_KEY", "test-key")
	testutil.SetHomeDir(t, t.TempDir())

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tests/get_simple_tests":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tests":[{"id":"test-uuid-001","name":"Login Flow","platform":"ios"}],"count":1}`))
		default:
			t.Fatalf("unexpected request: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	t.Setenv("REVYL_BACKEND_URL", server.URL)

	tmp := t.TempDir()
	withWorkingDir(t, tmp)

	originalRunTestExecution := runTestExecution
	originalRunNoWait := runNoWait
	originalRunOpen := runOpen
	originalRunRetries := runRetries
	originalRunOutputJSON := runOutputJSON
	t.Cleanup(func() {
		runTestExecution = originalRunTestExecution
		runNoWait = originalRunNoWait
		runOpen = originalRunOpen
		runRetries = originalRunRetries
		runOutputJSON = originalRunOutputJSON
	})

	resolvedID := ""
	executionResult := &execution.RunTestResult{
		TaskID:    "task-123",
		ReportURL: "https://app.example/report/task-123",
	}
	runTestExecution = func(ctx context.Context, apiKey string, cfg *config.ProjectConfig, params execution.RunTestParams) (*execution.RunTestResult, error) {
		resolvedID = params.TestNameOrID
		return executionResult, nil
	}
	runNoWait = true
	runOpen = false
	runRetries = 1
	runOutputJSON = false

	cmd := newLeafCommand("run", runTestExec)
	cmd.Flags().Bool("open", false, "")
	cmd.Flags().Int("timeout", execution.DefaultRunTimeoutSeconds, "")
	if err := cmd.Flags().Set("open", "false"); err != nil {
		t.Fatalf("Set(open) error = %v", err)
	}

	if err := runTestExec(cmd, []string{"Login Flow"}); err != nil {
		t.Fatalf("runTestExec() error = %v", err)
	}
	if resolvedID != "test-uuid-001" {
		t.Fatalf("resolved test id = %q, want test-uuid-001", resolvedID)
	}
	if executionResult.TestName != "Login Flow" {
		t.Fatalf("result test name = %q, want Login Flow", executionResult.TestName)
	}
}
