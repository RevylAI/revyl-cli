package api

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestRequestRetryPolicy(t *testing.T) {
	for _, policy := range []struct {
		method       string
		wantAttempts int32
	}{
		{http.MethodGet, 2},
		{http.MethodHead, 2},
		{http.MethodOptions, 2},
		{http.MethodPost, 1},
		{http.MethodPut, 1},
		{http.MethodPatch, 1},
		{http.MethodDelete, 1},
	} {
		t.Run(policy.method, func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer server.Close()
			client := NewClientWithBaseURL("test-key", server.URL)
			client.maxRetries = 1
			client.retryBaseDelay = time.Millisecond
			client.retryMaxDelay = time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			response, err := client.doRequest(ctx, policy.method, "/resource", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if attempts.Load() != policy.wantAttempts {
				t.Fatalf("attempts = %d, want %d", attempts.Load(), policy.wantAttempts)
			}
		})
	}
}

func TestSubmissionsDoNotRetry(t *testing.T) {
	for _, operation := range []string{"test", "device", "workflow", "relay"} {
		for _, status := range []int{http.StatusServiceUnavailable, 0} {
			t.Run(fmt.Sprintf("%s/%d", operation, status), func(t *testing.T) {
				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					attempts.Add(1)
					if status == 0 {
						connection, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Errorf("hijack response: %v", err)
							return
						}
						_ = connection.Close()
						return
					}
					http.Error(w, `{"detail":"submission outcome unknown"}`, status)
				}))
				defer server.Close()
				client := NewClientWithBaseURL("test-key", server.URL)
				client.retryBaseDelay = time.Millisecond
				client.retryMaxDelay = time.Millisecond
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				ctx = WithTraceHandoff(ctx, &TraceHandoff{
					Traceparent:  "00-1234567890abcdef1234567890abcdef-1111111111111111-01",
					HandoffToken: "test-handoff",
					RequestID:    "test-request",
				})
				var err error
				switch operation {
				case "test":
					_, err = client.ExecuteTest(ctx, &ExecuteTestRequest{TestID: "test-id"})
				case "device":
					_, err = client.StartDevice(ctx, &StartDeviceRequest{Platform: "ios"})
				case "workflow":
					_, err = client.ExecuteWorkflow(ctx, &ExecuteWorkflowRequest{WorkflowID: "workflow-id"})
				case "relay":
					_, err = client.CreateHotReloadRelay(ctx, HotReloadRelayCreateParams{Provider: "expo"})
				}
				if attempts.Load() != 1 || err == nil {
					t.Fatalf("attempts = %d, error = %v; want one failed attempt", attempts.Load(), err)
				}
				if status != 0 {
					var apiErr *APIError
					if !errors.As(err, &apiErr) || apiErr.StatusCode != status || apiErr.Detail != "submission outcome unknown" {
						t.Fatalf("error response was not preserved: %v", err)
					}
				}
			})
		}
	}
}

func writeTestArtifact(t *testing.T) string {
	t.Helper()
	return writeTestArtifactOfSize(t, 16)
}

func writeZipArtifact(t *testing.T, files map[string][]byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "artifact.zip")
	out, err := os.Create(path)
	if err != nil {
		t.Fatalf("failed to create zip artifact: %v", err)
	}
	zw := zip.NewWriter(out)
	for name, payload := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("failed to create zip entry %s: %v", name, err)
		}
		if _, err := w.Write(payload); err != nil {
			t.Fatalf("failed to write zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("failed to close zip writer: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("failed to close zip artifact: %v", err)
	}
	return path
}

func TestValidateLocalBuildArtifactRejectsAPKS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.apks")
	if err := os.WriteFile(path, []byte("apk-set"), 0o644); err != nil {
		t.Fatalf("failed to write artifact: %v", err)
	}

	err := validateLocalBuildArtifact(path, map[string]interface{}{"platform": "android"})
	if err == nil {
		t.Fatal("validateLocalBuildArtifact() error = nil, want split APK error")
	}
	if !strings.Contains(err.Error(), "split APKs") {
		t.Fatalf("error = %q, want split APK message", err)
	}
}

func TestValidateLocalBuildArtifactRejectsSplitNamedAPK(t *testing.T) {
	path := filepath.Join(t.TempDir(), "split_config.en.apk")
	if err := os.WriteFile(path, []byte("apk"), 0o644); err != nil {
		t.Fatalf("failed to write artifact: %v", err)
	}

	err := validateLocalBuildArtifact(path, map[string]interface{}{"platform": "android"})
	if err == nil {
		t.Fatal("validateLocalBuildArtifact() error = nil, want split APK error")
	}
	if !strings.Contains(err.Error(), "split APKs") {
		t.Fatalf("error = %q, want split APK message", err)
	}
}

func TestValidateLocalBuildArtifactRejectsZipWithMultipleAPKs(t *testing.T) {
	path := writeZipArtifact(t, map[string][]byte{
		"base.apk":                []byte("base"),
		"split_config.en.apk":     []byte("config"),
		"split_config.x86_64.apk": []byte("abi"),
	})

	err := validateLocalBuildArtifact(path, map[string]interface{}{"platform": "android"})
	if err == nil {
		t.Fatal("validateLocalBuildArtifact() error = nil, want split APK error")
	}
	if !strings.Contains(err.Error(), "split APKs") {
		t.Fatalf("error = %q, want split APK message", err)
	}
}

func tracesDataShape(data *tracepb.TracesData) string {
	resourceSpans := data.GetResourceSpans()
	scopeSpans := 0
	spans := 0
	if len(resourceSpans) > 0 {
		firstScopeSpans := resourceSpans[0].GetScopeSpans()
		scopeSpans = len(firstScopeSpans)
		if len(firstScopeSpans) > 0 {
			spans = len(firstScopeSpans[0].GetSpans())
		}
	}
	return fmt.Sprintf("resource_spans=%d scope_spans[0]=%d spans[0][0]=%d", len(resourceSpans), scopeSpans, spans)
}

func testUploadBuildClient(
	t *testing.T,
	uploadHandler http.HandlerFunc,
	completeHandler http.HandlerFunc,
) (*Client, string, *int32, *int32) {
	t.Helper()

	var uploadAttempts int32
	var completeCalls int32

	uploadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&uploadAttempts, 1)
		uploadHandler(w, r)
	}))
	t.Cleanup(uploadServer.Close)

	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/apps/app-1/builds/upload-session":
			if r.Method != http.MethodPost {
				t.Fatalf("unexpected method for upload-session endpoint: %s", r.Method)
			}
			var body map[string]interface{}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("failed to decode upload-session body: %v", err)
			}
			if got := body["file_name"]; got != "artifact.apk" {
				t.Fatalf("unexpected file_name in session body: got %v", got)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(
				w,
				`{"upload_id":"up-1","upload_url":"%s/upload","upload_expires_at":123,"content_type":"application/vnd.android.package-archive"}`,
				uploadServer.URL,
			)
		case "/api/v1/apps/app-1/builds":
			if r.Method != http.MethodPost {
				t.Fatalf("unexpected method for create-build endpoint: %s", r.Method)
			}
			atomic.AddInt32(&completeCalls, 1)
			completeHandler(w, r)
		default:
			t.Fatalf("unexpected backend path: %s", r.URL.Path)
		}
	}))
	t.Cleanup(backendServer.Close)

	client := NewClientWithBaseURL("test-key", backendServer.URL)
	client.uploadClient = uploadServer.Client()
	client.retryBaseDelay = time.Millisecond
	client.retryMaxDelay = 2 * time.Millisecond

	return client, writeTestArtifact(t), &uploadAttempts, &completeCalls
}

func TestUploadBuild_RetriesRetryableStatusThenSucceeds(t *testing.T) {
	var seen int32
	client, artifactPath, uploadAttempts, completeCalls := testUploadBuildClient(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut {
				t.Fatalf("unexpected upload method: %s", r.Method)
			}
			if atomic.AddInt32(&seen, 1) == 1 {
				http.Error(w, "temporary outage", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		},
		func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Fatalf("unexpected complete method: %s", r.Method)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ver-1","version":"v1"}`))
		},
	)

	resp, err := client.UploadBuild(context.Background(), &UploadBuildRequest{
		AppID:    "app-1",
		Version:  "v1",
		FilePath: artifactPath,
	})
	if err != nil {
		t.Fatalf("UploadBuild() error = %v, want nil", err)
	}
	if resp.VersionID != "ver-1" {
		t.Fatalf("UploadBuild() version_id = %q, want %q", resp.VersionID, "ver-1")
	}
	if got := atomic.LoadInt32(uploadAttempts); got != 2 {
		t.Fatalf("upload attempts = %d, want 2", got)
	}
	if got := atomic.LoadInt32(completeCalls); got != 1 {
		t.Fatalf("complete-upload calls = %d, want 1", got)
	}
}

func TestUploadBuild_PropagatesArtifactWarnings(t *testing.T) {
	client, artifactPath, _, _ := testUploadBuildClient(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		},
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"ver-1",
				"version":"v1",
				"package_name":"com.example.app",
				"metadata":{
					"artifact_validation":{
						"warnings":["This Android APK does not appear to be debuggable."]
					}
				}
			}`))
		},
	)

	resp, err := client.UploadBuild(context.Background(), &UploadBuildRequest{
		AppID:    "app-1",
		Version:  "v1",
		FilePath: artifactPath,
	})
	if err != nil {
		t.Fatalf("UploadBuild() error = %v, want nil", err)
	}
	if len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "debuggable") {
		t.Fatalf("warnings = %#v, want debuggable warning", resp.Warnings)
	}
}

func TestUploadBuild_FallsBackToLegacyPresignedFlow(t *testing.T) {
	uploadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/upload" {
			t.Fatalf("unexpected upload path: %s", r.URL.Path)
		}
		if r.Method != http.MethodPut {
			t.Fatalf("upload method = %s, want PUT", r.Method)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(uploadServer.Close)

	var legacyPresignCalled bool
	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/apps/app-1/builds/upload-session":
			http.Error(w, "not found", http.StatusNotFound)
		case "/api/v1/apps/app-1/builds/upload-url":
			legacyPresignCalled = true
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(
				w,
				`{"version_id":"legacy-ver-1","version":"v1","upload_url":"%s/upload","content_type":"application/vnd.android.package-archive"}`,
				uploadServer.URL,
			)
		case "/api/v1/apps/builds/legacy-ver-1/extract-package-id":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"package_id":"com.example.legacy"}`))
		case "/api/v1/apps/builds/legacy-ver-1/complete-upload":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"v1"}`))
		default:
			t.Fatalf("unexpected backend path: %s", r.URL.Path)
		}
	}))
	t.Cleanup(backendServer.Close)

	client := NewClientWithBaseURL("test-key", backendServer.URL)
	client.uploadClient = uploadServer.Client()

	resp, err := client.UploadBuild(context.Background(), &UploadBuildRequest{
		AppID:    "app-1",
		Version:  "v1",
		FilePath: writeTestArtifact(t),
	})
	if err != nil {
		t.Fatalf("UploadBuild() error = %v, want nil", err)
	}
	if !legacyPresignCalled {
		t.Fatal("legacy upload-url endpoint was not called")
	}
	if resp.VersionID != "legacy-ver-1" {
		t.Fatalf("version_id = %q, want legacy-ver-1", resp.VersionID)
	}
	if resp.PackageID != "com.example.legacy" {
		t.Fatalf("package_id = %q, want com.example.legacy", resp.PackageID)
	}
}

func TestCancelRemoteBuildUsesDeleteEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Fatalf("method = %s, want DELETE", r.Method)
		}
		if r.URL.Path != "/api/v1/apps/remote/job-1" {
			t.Fatalf("path = %s, want /api/v1/apps/remote/job-1", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Fatalf("authorization header = %q, want Bearer test-key", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"cancelled","build_job_id":"job-1"}`))
	}))
	defer server.Close()

	client := NewClientWithBaseURL("test-key", server.URL)
	if err := client.CancelRemoteBuild(context.Background(), "job-1"); err != nil {
		t.Fatalf("CancelRemoteBuild() error = %v, want nil", err)
	}
}

type failFirstTransport struct {
	base  http.RoundTripper
	err   error
	calls int32
}

func (t *failFirstTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if atomic.AddInt32(&t.calls, 1) == 1 {
		return nil, t.err
	}
	if t.base == nil {
		return http.DefaultTransport.RoundTrip(req)
	}
	return t.base.RoundTrip(req)
}

func TestUploadBuild_RetriesTransportErrorThenSucceeds(t *testing.T) {
	client, artifactPath, uploadAttempts, completeCalls := testUploadBuildClient(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		},
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ver-1","version":"v1"}`))
		},
	)

	baseTransport := client.uploadClient.Transport
	failTransport := &failFirstTransport{
		base: baseTransport,
		err:  errors.New("write: broken pipe"),
	}
	client.uploadClient = &http.Client{
		Transport: failTransport,
		Timeout:   UploadTimeout,
	}

	_, err := client.UploadBuild(context.Background(), &UploadBuildRequest{
		AppID:    "app-1",
		Version:  "v1",
		FilePath: artifactPath,
	})
	if err != nil {
		t.Fatalf("UploadBuild() error = %v, want nil", err)
	}
	if got := atomic.LoadInt32(&failTransport.calls); got != 2 {
		t.Fatalf("transport calls = %d, want 2", got)
	}
	if got := atomic.LoadInt32(uploadAttempts); got != 1 {
		t.Fatalf("upload attempts = %d, want 1", got)
	}
	if got := atomic.LoadInt32(completeCalls); got != 1 {
		t.Fatalf("complete-upload calls = %d, want 1", got)
	}
}

func TestParseAPIErrorBodyIncludesValidationErrors(t *testing.T) {
	err := parseAPIErrorBody(http.StatusUnprocessableEntity, []byte(`{
		"message":"Validation error",
		"errors":[{
			"field":"body.setup_command",
			"message":"Value error, setup_command must start with an allowed tool: git, bash",
			"type":"value_error"
		}]
	}`))

	got := err.Error()
	if want := "Validation error: setup_command: setup_command must start with an allowed tool: git, bash"; got != want {
		t.Fatalf("error = %q, want the field without its request location and the validator's own message: %q", got, want)
	}
	if len(err.ValidationIssues) != 1 || err.ValidationIssues[0] != (APIValidationIssue{
		Field:   "body.setup_command",
		Message: "Value error, setup_command must start with an allowed tool: git, bash",
		Type:    "value_error",
	}) {
		t.Fatalf("ValidationIssues = %#v", err.ValidationIssues)
	}
}

func TestParseAPIErrorBodyWordsValidationIssuesForPeople(t *testing.T) {
	for _, test := range []struct {
		name, issue, want string
	}{
		{
			name:  "validator message on a body field",
			issue: `{"field":"body.name","message":"Value error, Branch names must be nonempty and have no surrounding whitespace","type":"value_error"}`,
			want:  "Validation error: name: Branch names must be nonempty and have no surrounding whitespace",
		},
		{
			name:  "built-in check on a query parameter",
			issue: `{"field":"query.page","message":"Input should be greater than or equal to 1","type":"greater_than_equal"}`,
			want:  "Validation error: page: Input should be greater than or equal to 1",
		},
		{
			name:  "whole body",
			issue: `{"field":"body","message":"Field required","type":"missing"}`,
			want:  "Validation error: body: Field required",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := parseAPIErrorBody(http.StatusUnprocessableEntity, []byte(`{"message":"Validation error","errors":[`+test.issue+`]}`)).Error()
			if got != test.want {
				t.Fatalf("error = %q, want %q", got, test.want)
			}
		})
	}
}

func TestParseAPIErrorBodyRetainsStableTopLevelCode(t *testing.T) {
	err := parseAPIErrorBody(http.StatusConflict, []byte(`{
		"code":"observed_configuration_changed",
		"message":"Project configuration operation could not be completed"
	}`))

	if err.Code != "observed_configuration_changed" {
		t.Fatalf("Code = %q", err.Code)
	}
}

func TestParseAPIErrorBodyPreservesCLIUpgradeRequiredResponse(t *testing.T) {
	previous := defaultVersion
	defaultVersion = "0.2.128"
	t.Cleanup(func() { defaultVersion = previous })

	err := parseAPIErrorBody(http.StatusUpgradeRequired, []byte(`{
		"code":"cli_upgrade_required",
		"message":"This Revyl CLI version is no longer compatible. Run 'revyl upgrade' and retry."
	}`))

	if err.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("StatusCode = %d", err.StatusCode)
	}
	if err.Code != "cli_upgrade_required" {
		t.Fatalf("Code = %q", err.Code)
	}
	wantMessage := "This Revyl CLI version is no longer compatible. Run 'revyl upgrade' and retry."
	if err.Error() != wantMessage {
		t.Fatalf("Error() = %q, want %q", err.Error(), wantMessage)
	}
	if isRetryableError(nil, err.StatusCode) {
		t.Fatal("upgrade-required response must not be retried")
	}
}

func TestUploadBuild_DoesNotRetryNonRetryableStatus(t *testing.T) {
	client, artifactPath, uploadAttempts, completeCalls := testUploadBuildClient(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "forbidden", http.StatusForbidden)
		},
		func(w http.ResponseWriter, r *http.Request) {
			t.Fatalf("complete-upload should not be called when upload fails")
		},
	)

	_, err := client.UploadBuild(context.Background(), &UploadBuildRequest{
		AppID:    "app-1",
		Version:  "v1",
		FilePath: artifactPath,
	})
	if err == nil {
		t.Fatal("UploadBuild() error = nil, want non-nil")
	}
	if !strings.Contains(err.Error(), "status 403") {
		t.Fatalf("error = %q, want status 403", err.Error())
	}
	if got := atomic.LoadInt32(uploadAttempts); got != 1 {
		t.Fatalf("upload attempts = %d, want 1", got)
	}
	if got := atomic.LoadInt32(completeCalls); got != 0 {
		t.Fatalf("complete-upload calls = %d, want 0", got)
	}
}

func TestUploadFileToPresignedURLWithHeadersAppliesSignedHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Fatalf("Content-Type = %q", got)
		}
		if got := r.Header.Get("X-Amz-Meta-Test"); got != "signed-value" {
			t.Fatalf("X-Amz-Meta-Test = %q", got)
		}
		if r.ContentLength != 2 {
			t.Fatalf("ContentLength = %d", r.ContentLength)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	path := filepath.Join(t.TempDir(), "attachment.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := NewClientWithBaseURL("test-key", server.URL)
	client.uploadClient = server.Client()
	if err := client.UploadFileToPresignedURLWithHeaders(
		context.Background(),
		server.URL,
		map[string]string{
			"Content-Type":    "application/json",
			"X-Amz-Meta-Test": "signed-value",
		},
		path,
		2,
	); err != nil {
		t.Fatal(err)
	}
}

func TestUploadHTTPErrorDoesNotExposeProviderResponseBody(t *testing.T) {
	err := formatUploadStatusError(
		http.StatusForbidden,
		[]byte("<Signature>secret-signature-material</Signature>"),
		nil,
	)
	if strings.Contains(err.Error(), "secret-signature-material") {
		t.Fatalf("error exposed provider response body: %q", err)
	}
	var uploadHTTPError *UploadHTTPError
	if !errors.As(err, &uploadHTTPError) || uploadHTTPError.StatusCode != http.StatusForbidden {
		t.Fatalf("error = %#v, want typed 403", err)
	}
}

func TestUploadBuild_FailsAfterRetryExhaustion(t *testing.T) {
	client, artifactPath, uploadAttempts, completeCalls := testUploadBuildClient(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "temporary outage", http.StatusServiceUnavailable)
		},
		func(w http.ResponseWriter, r *http.Request) {
			t.Fatalf("complete-upload should not be called when upload fails")
		},
	)
	client.maxRetries = 2

	_, err := client.UploadBuild(context.Background(), &UploadBuildRequest{
		AppID:    "app-1",
		Version:  "v1",
		FilePath: artifactPath,
	})
	if err == nil {
		t.Fatal("UploadBuild() error = nil, want non-nil")
	}
	if !strings.Contains(err.Error(), "upload failed after 3 attempts") {
		t.Fatalf("error = %q, want retry exhaustion message", err.Error())
	}
	if !strings.Contains(err.Error(), "status 503") {
		t.Fatalf("error = %q, want status 503", err.Error())
	}
	if got := atomic.LoadInt32(uploadAttempts); got != 3 {
		t.Fatalf("upload attempts = %d, want 3", got)
	}
	if got := atomic.LoadInt32(completeCalls); got != 0 {
		t.Fatalf("complete-upload calls = %d, want 0", got)
	}
}

func TestUploadBuild_CancelledDuringRetryBackoff(t *testing.T) {
	firstAttempt := make(chan struct{}, 1)
	client, artifactPath, uploadAttempts, completeCalls := testUploadBuildClient(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			select {
			case firstAttempt <- struct{}{}:
			default:
			}
			http.Error(w, "temporary outage", http.StatusServiceUnavailable)
		},
		func(w http.ResponseWriter, r *http.Request) {
			t.Fatalf("complete-upload should not be called when upload fails")
		},
	)
	client.maxRetries = 3
	client.retryBaseDelay = 250 * time.Millisecond
	client.retryMaxDelay = 250 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-firstAttempt
		cancel()
	}()

	_, err := client.UploadBuild(ctx, &UploadBuildRequest{
		AppID:    "app-1",
		Version:  "v1",
		FilePath: artifactPath,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("UploadBuild() error = %v, want context canceled", err)
	}
	if got := atomic.LoadInt32(uploadAttempts); got != 1 {
		t.Fatalf("upload attempts = %d, want 1", got)
	}
	if got := atomic.LoadInt32(completeCalls); got != 0 {
		t.Fatalf("complete-upload calls = %d, want 0", got)
	}
}

func TestCreateBuildFromURL_Success(t *testing.T) {
	var capturedBody map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/apps/app-1/builds/from-url" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Fatalf("unexpected method: %s", r.Method)
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &capturedBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"ver-url-1",
			"app_id":"app-1",
			"version":"1.0.0",
			"artifact_url":"org/builds/app-1/1.0.0/app.ipa",
			"package_name":"com.example.app"
		}`))
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	resp, err := client.CreateBuildFromURL(context.Background(), &CreateBuildFromURLRequest{
		AppID:   "app-1",
		FromURL: "https://artifacts.internal.company.com/builds/app-latest.ipa",
		Headers: map[string]string{"Authorization": "Bearer secret"},
		Version: "1.0.0",
		Metadata: map[string]interface{}{
			"source": "cli_url_upload",
		},
		Pin: true,
	})
	if err != nil {
		t.Fatalf("CreateBuildFromURL() error = %v", err)
	}
	if resp.ID != "ver-url-1" {
		t.Fatalf("ID = %q, want %q", resp.ID, "ver-url-1")
	}
	if resp.Version != "1.0.0" {
		t.Fatalf("Version = %q, want %q", resp.Version, "1.0.0")
	}
	if resp.PackageName != "com.example.app" {
		t.Fatalf("PackageName = %q, want %q", resp.PackageName, "com.example.app")
	}

	if fromURL, ok := capturedBody["from_url"].(string); !ok || fromURL != "https://artifacts.internal.company.com/builds/app-latest.ipa" {
		t.Fatalf("from_url = %v, want the artifact URL", capturedBody["from_url"])
	}
	if headers, ok := capturedBody["headers"].(map[string]interface{}); !ok || headers["Authorization"] != "Bearer secret" {
		t.Fatalf("headers = %v, want Authorization header", capturedBody["headers"])
	}
	if pin, ok := capturedBody["pin"].(bool); !ok || !pin {
		t.Fatalf("pin = %v, want true", capturedBody["pin"])
	}
	if _, sent := capturedBody["set_as_current"]; sent {
		t.Fatalf("set_as_current must not be sent: %v", capturedBody)
	}
}

func TestCreateBuildFromURL_IdempotentReuse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"ver-existing",
			"app_id":"app-1",
			"version":"1.0.0",
			"artifact_url":"org/builds/app-1/1.0.0/app.ipa",
			"was_reused":true
		}`))
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	resp, err := client.CreateBuildFromURL(context.Background(), &CreateBuildFromURLRequest{
		AppID:   "app-1",
		FromURL: "https://example.com/app.ipa",
		Version: "1.0.0",
	})
	if err != nil {
		t.Fatalf("CreateBuildFromURL() error = %v", err)
	}
	if !resp.WasReused {
		t.Fatalf("WasReused = false, want true")
	}
}

func TestCreateBuildFromURL_BackendFetchFailure(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.Header().Set("Content-Type", "application/json")
		http.Error(w, `{"detail":"Failed to fetch source URL"}`, http.StatusBadGateway)
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	_, err := client.CreateBuildFromURL(context.Background(), &CreateBuildFromURLRequest{
		AppID:   "app-1",
		FromURL: "https://bad-url.example.com/missing.ipa",
		Version: "1.0.0",
	})
	if err == nil {
		t.Fatal("CreateBuildFromURL() expected error for 502, got nil")
	}
	if !strings.Contains(err.Error(), "502") && !strings.Contains(err.Error(), "Failed to fetch") {
		t.Fatalf("error should mention 502 or fetch failure, got: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("request attempts = %d, want 1", got)
	}
}

func TestCreateBuildFromURL_NoHeadersAndNoPin(t *testing.T) {
	var capturedBody map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &capturedBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"ver-2",
			"app_id":"app-1",
			"version":"2.0.0",
			"artifact_url":"s3-key"
		}`))
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	_, err := client.CreateBuildFromURL(context.Background(), &CreateBuildFromURLRequest{
		AppID:   "app-1",
		FromURL: "https://public.example.com/app.apk",
		Version: "2.0.0",
	})
	if err != nil {
		t.Fatalf("CreateBuildFromURL() error = %v", err)
	}
	if _, exists := capturedBody["headers"]; exists {
		t.Fatalf("headers should be omitted when nil, got: %v", capturedBody["headers"])
	}
	for _, field := range []string{"pin", "set_as_current"} {
		if _, sent := capturedBody[field]; sent {
			t.Fatalf("an upload that doesn't pin must omit %s: %v", field, capturedBody)
		}
	}
}

func TestCreateBuildFromURL_UsesUploadClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(25 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"ver-url-1",
			"app_id":"app-1",
			"version":"1.0.0",
			"artifact_url":"s3-key"
		}`))
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	client.httpClient = &http.Client{Timeout: time.Nanosecond}
	client.uploadClient = &http.Client{Timeout: time.Second}
	client.maxRetries = 0

	_, err := client.CreateBuildFromURL(context.Background(), &CreateBuildFromURLRequest{
		AppID:   "app-1",
		FromURL: "https://example.com/app.ipa",
		Version: "1.0.0",
	})
	if err != nil {
		t.Fatalf("CreateBuildFromURL() error = %v, want nil", err)
	}
}

func TestDoRequestWithRetry_NegativeMaxRetriesStillAttemptsOnce(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("temporary outage"))
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	client.maxRetries = -1

	resp, err := client.doRequestWithRetry(context.Background(), http.MethodGet, "/", nil)
	if err != nil {
		t.Fatalf("doRequestWithRetry() error = %v, want nil", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusServiceUnavailable)
	}
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatalf("failed to read response body: %v", readErr)
	}
	if got := strings.TrimSpace(string(body)); got != "temporary outage" {
		t.Fatalf("response body = %q, want %q", got, "temporary outage")
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
}

func TestDoRequestWithRetry_ReturnsFinalRetryableResponseWithReadableBody(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprintf(w, "attempt-%d", attempt)
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	client.maxRetries = 2
	client.retryBaseDelay = time.Millisecond
	client.retryMaxDelay = time.Millisecond

	resp, err := client.doRequestWithRetry(context.Background(), http.MethodGet, "/", nil)
	if err != nil {
		t.Fatalf("doRequestWithRetry() error = %v, want nil", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusServiceUnavailable)
	}
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatalf("failed to read response body: %v", readErr)
	}
	if got := strings.TrimSpace(string(body)); got != "attempt-3" {
		t.Fatalf("response body = %q, want %q", got, "attempt-3")
	}
	if got := atomic.LoadInt32(&attempts); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
}

func TestListApps_HydratesMissingVersionSummaries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/apps/":
			if r.Method != http.MethodGet {
				t.Fatalf("unexpected method for list apps: %s", r.Method)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"items": [
					{"id":"app-1","name":"Yahoo Mail","platform":"android","versions_count":0},
					{"id":"app-2","name":"ios-test","platform":"ios","versions_count":2,"latest_version":"2.0.0"}
				],
				"total": 2,
				"page": 1,
				"page_size": 100,
				"total_pages": 1,
				"has_next": false,
				"has_previous": false
			}`))
		case "/api/v1/apps/app-1/builds":
			if got := r.URL.Query().Get("page"); got != "1" {
				t.Fatalf("unexpected page query for app-1 versions: %q", got)
			}
			if got := r.URL.Query().Get("page_size"); got != "1" {
				t.Fatalf("unexpected page_size query for app-1 versions: %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"items": [{"id":"ver-1","version":"2026.03.05","uploaded_at":"2026-03-05T00:00:00Z"}],
				"total": 1,
				"page": 1,
				"page_size": 1,
				"total_pages": 1,
				"has_next": false,
				"has_previous": false
			}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)

	resp, err := client.ListApps(context.Background(), "", 1, 100)
	if err != nil {
		t.Fatalf("ListApps() error = %v, want nil", err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("ListApps() returned %d items, want 2", len(resp.Items))
	}
	if got := resp.Items[0].VersionsCount; got != 1 {
		t.Fatalf("app-1 versions_count = %d, want 1 after hydration", got)
	}
	if got := resp.Items[0].LatestVersion; got != "2026.03.05" {
		t.Fatalf("app-1 latest_version = %q, want %q", got, "2026.03.05")
	}
	if got := resp.Items[1].VersionsCount; got != 2 {
		t.Fatalf("app-2 versions_count = %d, want 2", got)
	}
	if got := resp.Items[1].LatestVersion; got != "2.0.0" {
		t.Fatalf("app-2 latest_version = %q, want %q", got, "2.0.0")
	}
}

func TestListAllApps_PaginatesAcrossAllPages(t *testing.T) {
	var requestedPages []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/apps/" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if r.Method != http.MethodGet {
			t.Fatalf("unexpected method for list apps: %s", r.Method)
		}

		page := r.URL.Query().Get("page")
		requestedPages = append(requestedPages, page)

		w.Header().Set("Content-Type", "application/json")
		switch page {
		case "1":
			_, _ = w.Write([]byte(`{
				"items": [{"id":"app-1","name":"Alpha","platform":"ios","versions_count":1,"latest_version":"1.0.0"}],
				"total": 2,
				"page": 1,
				"page_size": 100,
				"total_pages": 2,
				"has_next": true,
				"has_previous": false
			}`))
		case "2":
			_, _ = w.Write([]byte(`{
				"items": [{"id":"app-2","name":"Zulu","platform":"ios","versions_count":1,"latest_version":"2.0.0"}],
				"total": 2,
				"page": 2,
				"page_size": 100,
				"total_pages": 2,
				"has_next": false,
				"has_previous": true
			}`))
		default:
			t.Fatalf("unexpected page: %s", page)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)

	apps, err := client.ListAllApps(context.Background(), "ios", 100)
	if err != nil {
		t.Fatalf("ListAllApps() error = %v, want nil", err)
	}

	if got, want := requestedPages, []string{"1", "2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("requested pages = %v, want %v", got, want)
	}
	if len(apps) != 2 {
		t.Fatalf("ListAllApps() returned %d items, want 2", len(apps))
	}
	if apps[0].ID != "app-1" || apps[1].ID != "app-2" {
		t.Fatalf("unexpected apps = %#v", apps)
	}
}

func TestGetApp_HydratesMissingVersionSummaries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/apps/app-1":
			if r.Method != http.MethodGet {
				t.Fatalf("unexpected method for get app: %s", r.Method)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"app-1",
				"name":"ios-test",
				"platform":"ios",
				"versions_count":0
			}`))
		case "/api/v1/apps/app-1/builds":
			if got := r.URL.Query().Get("page"); got != "1" {
				t.Fatalf("unexpected page query for app-1 versions: %q", got)
			}
			if got := r.URL.Query().Get("page_size"); got != "1" {
				t.Fatalf("unexpected page_size query for app-1 versions: %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"items": [{"id":"ver-1","version":"2026.03.05","uploaded_at":"2026-03-05T00:00:00Z"}],
				"total": 1,
				"page": 1,
				"page_size": 1,
				"total_pages": 1,
				"has_next": false,
				"has_previous": false
			}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)

	app, err := client.GetApp(context.Background(), "app-1")
	if err != nil {
		t.Fatalf("GetApp() error = %v, want nil", err)
	}
	if got := app.VersionsCount; got != 1 {
		t.Fatalf("versions_count = %d, want 1 after hydration", got)
	}
	if got := app.LatestVersion; got != "2026.03.05" {
		t.Fatalf("latest_version = %q, want %q", got, "2026.03.05")
	}
}

func TestProxyWorkerRequest_InferMethodFromAction(t *testing.T) {
	tests := []struct {
		name           string
		action         string
		body           interface{}
		wantMethod     string
		wantBody       string
		wantStatusCode int
	}{
		{
			name:           "read only action uses get and drops body",
			action:         "health",
			body:           map[string]string{"ignored": "value"},
			wantMethod:     http.MethodGet,
			wantBody:       "",
			wantStatusCode: http.StatusOK,
		},
		{
			name:           "mutating action uses post and forwards body",
			action:         "tap",
			body:           map[string]int{"x": 12, "y": 34},
			wantMethod:     http.MethodPost,
			wantBody:       `{"x":12,"y":34}`,
			wantStatusCode: http.StatusCreated,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Path; got != "/api/v1/execution/device-proxy/wf-1/"+tt.action {
					t.Fatalf("unexpected path: %s", got)
				}
				if got := r.Method; got != tt.wantMethod {
					t.Fatalf("method = %s, want %s", got, tt.wantMethod)
				}

				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatalf("failed to read request body: %v", err)
				}
				if got := strings.TrimSpace(string(body)); got != tt.wantBody {
					t.Fatalf("body = %q, want %q", got, tt.wantBody)
				}

				w.WriteHeader(tt.wantStatusCode)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			t.Cleanup(server.Close)

			client := NewClientWithBaseURL("test-key", server.URL)

			_, statusCode, err := client.ProxyWorkerRequest(context.Background(), "wf-1", tt.action, tt.body)
			if err != nil {
				t.Fatalf("ProxyWorkerRequest() error = %v, want nil", err)
			}
			if statusCode != tt.wantStatusCode {
				t.Fatalf("statusCode = %d, want %d", statusCode, tt.wantStatusCode)
			}
		})
	}
}

func TestProxyWorkerRequest_InstallUsesLongRunningClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Path; got != "/api/v1/execution/device-proxy/wf-1/install" {
			t.Fatalf("unexpected path: %s", got)
		}
		time.Sleep(25 * time.Millisecond)
		_, _ = w.Write([]byte(`{"Success":true}`))
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	client.httpClient = &http.Client{Timeout: time.Nanosecond}
	client.uploadClient = &http.Client{Timeout: time.Second}

	_, statusCode, err := client.ProxyWorkerRequest(
		context.Background(),
		"wf-1",
		"install",
		map[string]string{"app_url": "https://example.test/app.apk"},
	)
	if err != nil {
		t.Fatalf("ProxyWorkerRequest() error = %v, want nil", err)
	}
	if statusCode != http.StatusOK {
		t.Fatalf("statusCode = %d, want %d", statusCode, http.StatusOK)
	}
}

func TestProxyWorkerRequest_InstallAsyncDoesNotRetry(t *testing.T) {
	t.Parallel()

	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		if got := r.URL.Path; got != "/api/v1/execution/device-proxy/wf-1/install_async" {
			t.Fatalf("unexpected path: %s", got)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"detail":"device not ready"}`))
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	_, statusCode, err := client.ProxyWorkerRequest(
		context.Background(),
		"wf-1",
		"install_async",
		map[string]string{"app_url": "https://example.test/app.apk"},
	)
	if err != nil {
		t.Fatalf("ProxyWorkerRequest() error = %v, want nil", err)
	}
	if statusCode != http.StatusServiceUnavailable {
		t.Fatalf("statusCode = %d, want %d", statusCode, http.StatusServiceUnavailable)
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("attempts = %d, want 1 for non-idempotent install_async", got)
	}
}

func TestStartDeviceExportsCLITraceHandoff(t *testing.T) {
	var telemetryRequestID string
	var startRequestID string
	var exportedTraceID string
	var startTraceparent string
	var startToken string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/telemetry/cli-traces":
			if r.Method != http.MethodPost {
				t.Fatalf("telemetry method = %s, want POST", r.Method)
			}
			if got := r.Header.Get("Content-Type"); got != otlpProtobufContentType {
				t.Fatalf("telemetry content-type = %q, want %q", got, otlpProtobufContentType)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
				t.Fatalf("telemetry authorization = %q", got)
			}
			telemetryRequestID = r.Header.Get(traceRequestIDHeader)
			if telemetryRequestID == "" {
				t.Fatal("telemetry request missing X-Request-ID")
			}
			payload, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read telemetry body: %v", err)
			}
			var export tracepb.TracesData
			if err := proto.Unmarshal(payload, &export); err != nil {
				t.Fatalf("decode telemetry body: %v", err)
			}
			if len(export.ResourceSpans) != 1 ||
				len(export.ResourceSpans[0].ScopeSpans) != 1 ||
				len(export.ResourceSpans[0].ScopeSpans[0].Spans) != 1 {
				t.Fatalf("unexpected telemetry shape: %s", tracesDataShape(&export))
			}
			span := export.ResourceSpans[0].ScopeSpans[0].Spans[0]
			if span.Name != cliTraceSpanName {
				t.Fatalf("span name = %q, want %q", span.Name, cliTraceSpanName)
			}
			exportedTraceID = fmt.Sprintf("%x", span.TraceId)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(
				w,
				`{"handoff_token":"handoff-token","trace_id":%q,"request_id":%q}`,
				exportedTraceID,
				telemetryRequestID,
			)
		case "/api/v1/execution/start_device":
			if r.Method != http.MethodPost {
				t.Fatalf("method = %s, want POST", r.Method)
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode start_device request: %v", err)
			}
			if _, ok := body["trace_context"]; ok {
				t.Fatalf("start_device body unexpectedly included trace_context: %#v", body)
			}
			startRequestID = r.Header.Get(traceRequestIDHeader)
			startTraceparent = r.Header.Get(cliTraceparentHeader)
			startToken = r.Header.Get(cliTraceHandoffHeader)
			if startRequestID == "" || startRequestID != telemetryRequestID {
				t.Fatalf("start request ID = %q, telemetry request ID = %q", startRequestID, telemetryRequestID)
			}
			if startToken != "handoff-token" {
				t.Fatalf("handoff token = %q, want handoff-token", startToken)
			}
			if startTraceparent == "" || !strings.Contains(startTraceparent, exportedTraceID) {
				t.Fatalf("start traceparent = %q, exported trace ID = %q", startTraceparent, exportedTraceID)
			}
			if got := r.Header.Get("traceparent"); got != "" {
				t.Fatalf("standard traceparent header = %q, want empty", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"workflow_run_id":"11111111-1111-1111-1111-111111111111","trace_id":%q}`, exportedTraceID)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	req := &StartDeviceRequest{Platform: "ios"}
	resp, err := client.StartDevice(context.Background(), req)
	if err != nil {
		t.Fatalf("StartDevice() error = %v, want nil", err)
	}
	if resp.TraceId == nil {
		t.Fatal("StartDevice() response missing trace_id")
	}
	if *resp.TraceId != exportedTraceID {
		t.Fatalf("response trace_id = %q, want %q", *resp.TraceId, exportedTraceID)
	}
}

func TestStartDeviceUsesContextTraceHandoff(t *testing.T) {
	handoff := &TraceHandoff{
		Traceparent:  "00-1234567890abcdef1234567890abcdef-1111111111111111-01",
		HandoffToken: "handoff-token",
		TraceID:      "1234567890abcdef1234567890abcdef",
		RequestID:    "req-dev",
	}
	var sawStart bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/telemetry/cli-traces":
			t.Fatal("StartDevice should reuse context handoff instead of exporting a new root")
		case "/api/v1/execution/start_device":
			sawStart = true
			if got := r.Header.Get(traceRequestIDHeader); got != "req-dev" {
				t.Fatalf("X-Request-ID = %q, want req-dev", got)
			}
			if got := r.Header.Get(cliTraceparentHeader); got != handoff.Traceparent {
				t.Fatalf("traceparent = %q, want %q", got, handoff.Traceparent)
			}
			if got := r.Header.Get(cliTraceHandoffHeader); got != "handoff-token" {
				t.Fatalf("handoff token = %q, want handoff-token", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"workflow_run_id":"11111111-1111-1111-1111-111111111111","trace_id":"1234567890abcdef1234567890abcdef"}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	_, err := client.StartDevice(WithTraceHandoff(context.Background(), handoff), &StartDeviceRequest{Platform: "ios"})
	if err != nil {
		t.Fatalf("StartDevice() error = %v, want nil", err)
	}
	if !sawStart {
		t.Fatal("StartDevice() did not call start_device")
	}
}

func TestStartDeviceFallsBackWhenCLITraceExportFails(t *testing.T) {
	var sawStart bool
	var startRequestID string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/telemetry/cli-traces":
			http.Error(w, "collector unavailable", http.StatusBadGateway)
		case "/api/v1/execution/start_device":
			sawStart = true
			startRequestID = r.Header.Get(traceRequestIDHeader)
			if got := r.Header.Get(cliTraceparentHeader); got != "" {
				t.Fatalf("fallback start sent CLI traceparent = %q", got)
			}
			if got := r.Header.Get(cliTraceHandoffHeader); got != "" {
				t.Fatalf("fallback start sent handoff token = %q", got)
			}
			if got := r.Header.Get("traceparent"); got != "" {
				t.Fatalf("fallback start sent standard traceparent = %q", got)
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode start_device request: %v", err)
			}
			if _, ok := body["trace_context"]; ok {
				t.Fatalf("fallback body unexpectedly included trace_context: %#v", body)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"workflow_run_id":"11111111-1111-1111-1111-111111111111","trace_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	resp, err := client.StartDevice(context.Background(), &StartDeviceRequest{Platform: "ios"})
	if err != nil {
		t.Fatalf("StartDevice() error = %v, want nil", err)
	}
	if !sawStart {
		t.Fatal("StartDevice() did not call start_device after telemetry failure")
	}
	if startRequestID == "" {
		t.Fatal("fallback start missing X-Request-ID")
	}
	if resp.TraceId == nil || *resp.TraceId != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("TraceId = %v, want backend returned fallback trace ID", resp.TraceId)
	}
}

func TestCreateHotReloadRelayUsesContextTraceHandoff(t *testing.T) {
	handoff := &TraceHandoff{
		Traceparent:  "00-1234567890abcdef1234567890abcdef-1111111111111111-01",
		HandoffToken: "handoff-token",
		TraceID:      "1234567890abcdef1234567890abcdef",
		RequestID:    "req-dev",
	}
	var sawRelayCreate bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/hotreload/relays" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		sawRelayCreate = true
		if got := r.Header.Get(traceRequestIDHeader); got != "req-dev" {
			t.Fatalf("X-Request-ID = %q, want req-dev", got)
		}
		if got := r.Header.Get(cliTraceparentHeader); got != handoff.Traceparent {
			t.Fatalf("traceparent = %q, want %q", got, handoff.Traceparent)
		}
		if got := r.Header.Get(cliTraceHandoffHeader); got != "handoff-token" {
			t.Fatalf("handoff token = %q, want handoff-token", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"relay_id":"a-123abc",
			"public_url":"https://hr-a-123abc-public.relay-a.revyl.ai",
			"connect_url":"wss://relay-a.revyl.ai/api/v1/hotreload/relays/a-123abc/connect",
			"connect_token":"connect-token",
			"transport":"relay",
			"expires_at":"2026-04-10T12:00:00Z"
		}`))
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	session, err := client.CreateHotReloadRelay(WithTraceHandoff(context.Background(), handoff), HotReloadRelayCreateParams{Provider: "expo"})
	if err != nil {
		t.Fatalf("CreateHotReloadRelay() error = %v, want nil", err)
	}
	if !sawRelayCreate {
		t.Fatal("CreateHotReloadRelay() did not call backend")
	}
	if session.RelayID != "a-123abc" {
		t.Fatalf("RelayID = %q, want a-123abc", session.RelayID)
	}
}

func TestDevTraceHandoffReusedForRelayAndStartDevice(t *testing.T) {
	var telemetryCalls int32
	var relayCalls int32
	var startCalls int32
	var exportedRequestID string
	var exportedTraceparent string
	var exportedTraceID string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/telemetry/cli-traces":
			atomic.AddInt32(&telemetryCalls, 1)
			if got := r.Header.Get("Content-Type"); got != otlpProtobufContentType {
				t.Fatalf("telemetry content-type = %q, want %q", got, otlpProtobufContentType)
			}
			exportedRequestID = r.Header.Get(traceRequestIDHeader)
			if exportedRequestID == "" {
				t.Fatal("telemetry request missing X-Request-ID")
			}
			payload, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read telemetry body: %v", err)
			}
			var export tracepb.TracesData
			if err := proto.Unmarshal(payload, &export); err != nil {
				t.Fatalf("decode telemetry body: %v", err)
			}
			if len(export.ResourceSpans) != 1 ||
				len(export.ResourceSpans[0].ScopeSpans) != 1 ||
				len(export.ResourceSpans[0].ScopeSpans[0].Spans) != 1 {
				t.Fatalf("unexpected telemetry shape: %s", tracesDataShape(&export))
			}
			span := export.ResourceSpans[0].ScopeSpans[0].Spans[0]
			if span.Name != cliDevTraceSpanName {
				t.Fatalf("span name = %q, want %q", span.Name, cliDevTraceSpanName)
			}
			if len(span.ParentSpanId) != 0 {
				t.Fatalf("dev root span parent = %x, want empty", span.ParentSpanId)
			}
			exportedTraceID = fmt.Sprintf("%x", span.TraceId)
			exportedTraceparent = fmt.Sprintf("00-%x-%x-01", span.TraceId, span.SpanId)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(
				w,
				`{"handoff_token":"dev-handoff-token","trace_id":%q,"request_id":%q}`,
				exportedTraceID,
				exportedRequestID,
			)
		case "/api/v1/hotreload/relays":
			atomic.AddInt32(&relayCalls, 1)
			if got := r.Header.Get(traceRequestIDHeader); got != exportedRequestID {
				t.Fatalf("relay X-Request-ID = %q, want %q", got, exportedRequestID)
			}
			if got := r.Header.Get(cliTraceparentHeader); got != exportedTraceparent {
				t.Fatalf("relay traceparent = %q, want %q", got, exportedTraceparent)
			}
			if got := r.Header.Get(cliTraceHandoffHeader); got != "dev-handoff-token" {
				t.Fatalf("relay handoff token = %q, want dev-handoff-token", got)
			}
			if got := r.Header.Get("traceparent"); got != "" {
				t.Fatalf("relay standard traceparent = %q, want empty", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"relay_id":"a-123abc",
				"public_url":"https://hr-a-123abc-public.relay-a.revyl.ai",
				"connect_url":"wss://relay-a.revyl.ai/api/v1/hotreload/relays/a-123abc/connect",
				"connect_token":"connect-token",
				"transport":"relay",
				"expires_at":"2026-04-10T12:00:00Z"
			}`))
		case "/api/v1/execution/start_device":
			atomic.AddInt32(&startCalls, 1)
			if got := r.Header.Get(traceRequestIDHeader); got != exportedRequestID {
				t.Fatalf("start_device X-Request-ID = %q, want %q", got, exportedRequestID)
			}
			if got := r.Header.Get(cliTraceparentHeader); got != exportedTraceparent {
				t.Fatalf("start_device traceparent = %q, want %q", got, exportedTraceparent)
			}
			if got := r.Header.Get(cliTraceHandoffHeader); got != "dev-handoff-token" {
				t.Fatalf("start_device handoff token = %q, want dev-handoff-token", got)
			}
			if got := r.Header.Get("traceparent"); got != "" {
				t.Fatalf("start_device standard traceparent = %q, want empty", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"workflow_run_id":"11111111-1111-1111-1111-111111111111","trace_id":%q}`, exportedTraceID)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	handoff, err := client.ExportDevTraceHandoff(context.Background())
	if err != nil {
		t.Fatalf("ExportDevTraceHandoff() error = %v, want nil", err)
	}
	ctx := WithTraceHandoff(context.Background(), handoff)
	session, err := client.CreateHotReloadRelay(ctx, HotReloadRelayCreateParams{Provider: "expo", Platform: "ios"})
	if err != nil {
		t.Fatalf("CreateHotReloadRelay() error = %v, want nil", err)
	}
	if session.RelayID != "a-123abc" {
		t.Fatalf("RelayID = %q, want a-123abc", session.RelayID)
	}
	started, err := client.StartDevice(ctx, &StartDeviceRequest{Platform: "ios"})
	if err != nil {
		t.Fatalf("StartDevice() error = %v, want nil", err)
	}
	if started.TraceId == nil || *started.TraceId != exportedTraceID {
		t.Fatalf("StartDevice trace_id = %v, want %q", started.TraceId, exportedTraceID)
	}
	if got := atomic.LoadInt32(&telemetryCalls); got != 1 {
		t.Fatalf("telemetry calls = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&relayCalls); got != 1 {
		t.Fatalf("relay create calls = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&startCalls); got != 1 {
		t.Fatalf("start_device calls = %d, want 1", got)
	}
}

func TestExportHotReloadLocalMetroSpanPostsChildSpan(t *testing.T) {
	var sawSpan bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/telemetry/cli-spans" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		sawSpan = true
		if got := r.Header.Get("Content-Type"); got != otlpProtobufContentType {
			t.Fatalf("content-type = %q, want %q", got, otlpProtobufContentType)
		}
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read span body: %v", err)
		}
		var export tracepb.TracesData
		if err := proto.Unmarshal(payload, &export); err != nil {
			t.Fatalf("decode span body: %v", err)
		}
		span := export.ResourceSpans[0].ScopeSpans[0].Spans[0]
		if span.Name != cliLocalMetroSpanName {
			t.Fatalf("span name = %q, want %q", span.Name, cliLocalMetroSpanName)
		}
		if got := fmt.Sprintf("%x", span.TraceId); got != "1234567890abcdef1234567890abcdef" {
			t.Fatalf("trace ID = %q", got)
		}
		if got := fmt.Sprintf("%x", span.ParentSpanId); got != "1111111111111111" {
			t.Fatalf("parent span ID = %q", got)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	err := client.ExportHotReloadLocalMetroSpan(context.Background(), HotReloadLocalMetroSpanInput{
		ParentTraceparent: "00-1234567890abcdef1234567890abcdef-1111111111111111-01",
		Method:            http.MethodGet,
		Path:              "/index.bundle",
		RequestClass:      "bundle",
		Platform:          "ios",
		StatusCode:        http.StatusOK,
		StartedAt:         time.Now().Add(-10 * time.Millisecond),
		EndedAt:           time.Now(),
		TTFB:              5 * time.Millisecond,
		FirstBodyByte:     6 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("ExportHotReloadLocalMetroSpan() error = %v, want nil", err)
	}
	if !sawSpan {
		t.Fatal("span ingest endpoint was not called")
	}
}

func TestUploadOrgFile_CallsCompleteUpload(t *testing.T) {
	var completeCalls int32

	uploadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Fatalf("unexpected upload method: %s", r.Method)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(uploadServer.Close)

	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/files/upload-url" && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{
				"file":{"id":"file-1","org_id":"org-1","user_id":"u-1","filename":"test.txt","file_size":16,"status":"pending","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"},
				"upload_url":"%s/upload",
				"expires_in":3600,
				"content_type":"text/plain"
			}`, uploadServer.URL)
		case r.URL.Path == "/api/v1/files/file-1/complete-upload" && r.Method == http.MethodPost:
			atomic.AddInt32(&completeCalls, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"file-1","org_id":"org-1","user_id":"u-1","filename":"test.txt","file_size":16,"status":"ready","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(backendServer.Close)

	client := NewClientWithBaseURL("test-key", backendServer.URL)
	client.uploadClient = uploadServer.Client()
	client.retryBaseDelay = time.Millisecond

	filePath := filepath.Join(t.TempDir(), "test.txt")
	if err := os.WriteFile(filePath, []byte("fake-file-bytes!"), 0o644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	result, err := client.UploadOrgFile(context.Background(), filePath, "test.txt", "")
	if err != nil {
		t.Fatalf("UploadOrgFile() error = %v, want nil", err)
	}
	if got := atomic.LoadInt32(&completeCalls); got != 1 {
		t.Fatalf("complete-upload calls = %d, want 1", got)
	}
	if result.Status != "ready" {
		t.Fatalf("returned file status = %q, want %q", result.Status, "ready")
	}
}

func TestReplaceOrgFileContent_CallsCompleteUpload(t *testing.T) {
	var completeCalls int32
	var capturedCompleteBody CLIOrgFileCompleteUploadRequest

	uploadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Fatalf("unexpected upload method: %s", r.Method)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(uploadServer.Close)

	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/files/file-1/replace-url" && r.Method == http.MethodPut:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{
				"file":{"id":"file-1","org_id":"org-1","user_id":"u-1","filename":"old.txt","file_size":16,"status":"ready","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"},
				"upload_url":"%s/upload",
				"expires_in":3600,
				"content_type":"text/plain",
				"s3_key":"org/org-1/file-1/new.txt"
			}`, uploadServer.URL)
		case r.URL.Path == "/api/v1/files/file-1/complete-upload" && r.Method == http.MethodPost:
			atomic.AddInt32(&completeCalls, 1)
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("failed to read complete-upload body: %v", err)
			}
			if err := json.Unmarshal(body, &capturedCompleteBody); err != nil {
				t.Fatalf("failed to decode complete-upload body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"file-1","org_id":"org-1","user_id":"u-1","filename":"new.txt","file_size":16,"status":"ready","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(backendServer.Close)

	client := NewClientWithBaseURL("test-key", backendServer.URL)
	client.uploadClient = uploadServer.Client()
	client.retryBaseDelay = time.Millisecond

	filePath := filepath.Join(t.TempDir(), "new.txt")
	if err := os.WriteFile(filePath, []byte("fake-file-bytes!"), 0o644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	result, err := client.ReplaceOrgFileContent(context.Background(), "file-1", filePath, "new.txt", "")
	if err != nil {
		t.Fatalf("ReplaceOrgFileContent() error = %v, want nil", err)
	}
	if got := atomic.LoadInt32(&completeCalls); got != 1 {
		t.Fatalf("complete-upload calls = %d, want 1", got)
	}
	if capturedCompleteBody.S3Key != "org/org-1/file-1/new.txt" {
		t.Fatalf("complete-upload s3_key = %q, want %q", capturedCompleteBody.S3Key, "org/org-1/file-1/new.txt")
	}
	if capturedCompleteBody.Filename != "new.txt" {
		t.Fatalf("complete-upload filename = %q, want %q", capturedCompleteBody.Filename, "new.txt")
	}
	if capturedCompleteBody.FileSize != 16 {
		t.Fatalf("complete-upload file_size = %d, want 16", capturedCompleteBody.FileSize)
	}
	if result.Filename != "new.txt" {
		t.Fatalf("returned file filename = %q, want %q", result.Filename, "new.txt")
	}
}

func TestUploadOrgFile_ConfirmFailure_ReturnsError(t *testing.T) {
	var completeCalls int32

	uploadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(uploadServer.Close)

	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/files/upload-url" && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{
				"file":{"id":"file-1","org_id":"org-1","user_id":"u-1","filename":"test.txt","file_size":16,"status":"pending","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"},
				"upload_url":"%s/upload",
				"expires_in":3600,
				"content_type":"text/plain"
			}`, uploadServer.URL)
		case r.URL.Path == "/api/v1/files/file-1/complete-upload" && r.Method == http.MethodPost:
			atomic.AddInt32(&completeCalls, 1)
			http.Error(w, "internal server error", http.StatusInternalServerError)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(backendServer.Close)

	client := NewClientWithBaseURL("test-key", backendServer.URL)
	client.uploadClient = uploadServer.Client()
	client.retryBaseDelay = time.Millisecond
	client.maxRetries = 0

	filePath := filepath.Join(t.TempDir(), "test.txt")
	if err := os.WriteFile(filePath, []byte("fake-file-bytes!"), 0o644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	_, err := client.UploadOrgFile(context.Background(), filePath, "test.txt", "")
	if err == nil {
		t.Fatal("UploadOrgFile() error = nil, want non-nil")
	}
	if !strings.Contains(err.Error(), "failed to confirm") {
		t.Fatalf("error = %q, want it to contain %q", err.Error(), "failed to confirm")
	}
	if got := atomic.LoadInt32(&completeCalls); got != 1 {
		t.Fatalf("complete-upload calls = %d, want 1", got)
	}
}

func TestHotReloadRelaySessionConnectWebSocketURL_DoesNotEmbedToken(t *testing.T) {
	session := &HotReloadRelaySession{
		ConnectURL:   "wss://relay-a.revyl.ai/api/v1/hotreload/relays/a-123abc/connect",
		ConnectToken: "secret-token",
	}

	got, err := session.ConnectWebSocketURL()
	if err != nil {
		t.Fatalf("ConnectWebSocketURL() error = %v", err)
	}
	if got != session.ConnectURL {
		t.Fatalf("ConnectWebSocketURL() = %q, want %q", got, session.ConnectURL)
	}
	if strings.Contains(got, "secret-token") {
		t.Fatalf("ConnectWebSocketURL() leaked token in url: %q", got)
	}
}

func TestHotReloadRelaySessionConnectAuthHeader(t *testing.T) {
	session := &HotReloadRelaySession{ConnectToken: "secret-token"}

	if got := session.ConnectAuthHeader(); got != "Bearer secret-token" {
		t.Fatalf("ConnectAuthHeader() = %q, want Bearer secret-token", got)
	}
}

func TestCreateHotReloadRelay(t *testing.T) {
	var authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/hotreload/relays" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		authorization = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"relay_id":"a-123abc",
			"public_url":"https://hr-a-123abc.relay-a.revyl.ai",
			"connect_url":"wss://relay-a.revyl.ai/api/v1/hotreload/relays/a-123abc/connect",
			"connect_token":"relay-connect-token",
			"expires_at":"2026-04-10T12:00:00Z",
			"transport":"relay"
		}`)
	}))
	defer server.Close()

	client := NewClientWithBaseURL("backend-token", server.URL)
	resp, err := client.CreateHotReloadRelay(context.Background(), HotReloadRelayCreateParams{
		Provider: "expo",
	})
	if err != nil {
		t.Fatalf("CreateHotReloadRelay() error = %v", err)
	}
	if authorization != "Bearer backend-token" {
		t.Fatalf("Authorization header = %q, want Bearer backend-token", authorization)
	}
	if resp.RelayID != "a-123abc" {
		t.Fatalf("RelayID = %q, want a-123abc", resp.RelayID)
	}
}

func TestProxyWorkerMethodForAction(t *testing.T) {
	t.Parallel()

	// Read-only device-proxy actions: the worker exposes these as GET only,
	// so the CLI must not fall through to the POST default.
	getActions := []string{
		"screenshot",
		"health",
		"device_info",
		"step_status",
		"step_status/abc-123",
		"install_status",
		"install_status/install-123",
		"hierarchy",
		"performance_metrics",
		"network_requests",
		"device_logs",
		"page_logs?cursor=0&limit=100",
	}
	for _, action := range getActions {
		if got := proxyWorkerMethodForAction(action); got != http.MethodGet {
			t.Errorf("proxyWorkerMethodForAction(%q) = %q, want GET", action, got)
		}
	}

	postActions := []string{"tap", "swipe", "execute_step", "install", "install_async", "launch"}
	for _, action := range postActions {
		if got := proxyWorkerMethodForAction(action); got != http.MethodPost {
			t.Errorf("proxyWorkerMethodForAction(%q) = %q, want POST", action, got)
		}
	}
}

func TestProxyWorkerRequestDetailed_ReturnsRetryAfter(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "4")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"detail":"slow down"}`))
	}))
	t.Cleanup(server.Close)

	client := NewClientWithBaseURL("test-key", server.URL)
	resp, err := client.ProxyWorkerRequestDetailed(context.Background(), "wf-1", "step_status/step-1", nil, true)
	if err != nil {
		t.Fatalf("ProxyWorkerRequestDetailed() error = %v, want nil", err)
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("StatusCode = %d, want %d", resp.StatusCode, http.StatusTooManyRequests)
	}
	if resp.RetryAfter != 4*time.Second {
		t.Fatalf("RetryAfter = %v, want 4s", resp.RetryAfter)
	}
}

const taskValidationFailureBody = `{"detail":{"message":"Task validation failed","issues":[{"severity":"error","message":"Step type 'set_fold_state' not supported on android","field_path":"blocks[1].step_type","suggestion":"Supported on: ios"}],"summary":"blocks[1].step_type: Step type 'set_fold_state' not supported on android"}}`

func TestParseAPIErrorBodyIncludesTaskValidationIssues(t *testing.T) {
	err := parseAPIErrorBody(http.StatusUnprocessableEntity, []byte(taskValidationFailureBody))

	want := "Task validation failed: blocks[1].step_type: Step type 'set_fold_state' not supported on android (Supported on: ios)"
	if got := err.Error(); got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
	if len(err.ValidationIssues) != 1 || err.ValidationIssues[0].Field != "blocks[1].step_type" {
		t.Fatalf("ValidationIssues = %#v", err.ValidationIssues)
	}
}

func TestParseAPIErrorBodyLogsBodyForDebug(t *testing.T) {
	var logged []string
	previous := debugLogf
	debugLogf = func(format string, args ...interface{}) { logged = append(logged, fmt.Sprintf(format, args...)) }
	t.Cleanup(func() { debugLogf = previous })

	_ = parseAPIErrorBody(http.StatusUnprocessableEntity, []byte(taskValidationFailureBody))

	if len(logged) != 1 || !strings.Contains(logged[0], "HTTP 422") || !strings.Contains(logged[0], `"field_path":"blocks[1].step_type"`) {
		t.Fatalf("debug log = %q, want the status and the error body", logged)
	}
}

func TestADevelopmentBuildRejectedForItsVersionIsToldWhyAndNotToUpgrade(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUpgradeRequired)
		_, _ = w.Write([]byte(`{"code": "cli_upgrade_required", "message": "This Revyl CLI version is no longer supported; version 0.1.94 or later is required. Run 'revyl upgrade', or raise the Revyl CLI version pinned in CI, then retry."}`))
	}))
	defer server.Close()
	for _, tc := range []struct {
		version  string
		devBuild bool
	}{{"dev", true}, {"0.2.128", false}} {
		t.Run(tc.version, func(t *testing.T) {
			previous := defaultVersion
			SetDefaultVersion(tc.version)
			t.Cleanup(func() { SetDefaultVersion(previous) })

			_, err := NewClientWithBaseURL("test-key", server.URL).GetArtifact(context.Background(), "11111111-1111-4111-8111-111111111111")

			message := fmt.Sprint(err)
			if tc.devBuild != strings.Contains(message, "development build") || tc.devBuild == strings.Contains(message, "Run 'revyl upgrade'") {
				t.Fatalf("error for version %q = %q", tc.version, message)
			}
			if tc.devBuild && !strings.Contains(message, "make build") {
				t.Fatalf("a development build is not told how to set its version: %q", message)
			}
		})
	}
}
