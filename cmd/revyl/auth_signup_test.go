package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"

	"github.com/revyl/cli/internal/auth"
)

const (
	testSignupID = "signup-secret-sentinel"
	testAPIKey   = "api-key-secret-sentinel"
)

// signupEnvironment isolates credentials and points the CLI at a fake backend.
func signupEnvironment(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	homeDirectory := t.TempDir()
	authDirectory := filepath.Join(homeDirectory, "auth")
	t.Setenv("HOME", homeDirectory)
	t.Setenv("USERPROFILE", homeDirectory)
	t.Setenv(auth.AuthDirectoryEnvironmentVariableName, authDirectory)
	t.Setenv("REVYL_API_KEY", "")
	if handler != nil {
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		t.Setenv("REVYL_BACKEND_URL", server.URL)
	} else {
		t.Setenv("REVYL_BACKEND_URL", "http://127.0.0.1:1")
	}
	return authDirectory
}

// runSignup runs 'revyl --json auth signup' with flags and returns its JSON line.
func runSignup(t *testing.T, flags map[string]string) (authSignupOutput, error) {
	t.Helper()
	if err := rootCmd.PersistentFlags().Set("json", "true"); err != nil {
		t.Fatalf("set JSON output: %v", err)
	}
	for name, value := range flags {
		if err := authSignupCmd.Flags().Set(name, value); err != nil {
			t.Fatalf("set --%s: %v", name, err)
		}
	}
	defer func() {
		_ = rootCmd.PersistentFlags().Set("json", "false")
		authSignupCmd.Flags().VisitAll(func(flag *pflag.Flag) {
			_ = flag.Value.Set(flag.DefValue)
			flag.Changed = false
		})
	}()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("create output pipe: %v", err)
	}
	originalStdout := os.Stdout
	os.Stdout = writer
	authSignupCmd.SetContext(context.Background())
	runErr := runAuthSignup(authSignupCmd, nil)
	_ = writer.Close()
	os.Stdout = originalStdout
	output, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if readErr != nil {
		t.Fatalf("read command output: %v", readErr)
	}
	if strings.Contains(string(output), testSignupID) || strings.Contains(string(output), testAPIKey) {
		t.Fatalf("signup output exposed a secret: %s", output)
	}
	if strings.Contains(string(output), `\u003c`) {
		t.Fatalf("signup output escaped <code> for HTML: %s", output)
	}
	var result authSignupOutput
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatalf("decode output %q: %v", output, err)
	}
	return result, runErr
}

func writeJSON(t *testing.T, writer http.ResponseWriter, status int, body string) {
	t.Helper()
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_, _ = io.WriteString(writer, body)
}

func savePendingSignup(t *testing.T, authDirectory string) {
	t.Helper()
	err := auth.NewManagerWithDir(authDirectory).SavePendingSignup(auth.PendingSignup{
		SignupID:  testSignupID,
		Email:     "ada@example.dev",
		ExpiresAt: time.Now().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("save pending signup: %v", err)
	}
}

func TestAuthSignupStartThenVerifySignsIn(t *testing.T) {
	var verified atomic.Bool
	authDirectory := signupEnvironment(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("X-Revyl-Client") != "cli" {
			t.Errorf("X-Revyl-Client = %q, want cli", request.Header.Get("X-Revyl-Client"))
		}
		if !strings.HasPrefix(request.Header.Get("User-Agent"), "revyl-cli/") {
			t.Errorf("User-Agent = %q, want the CLI's versioned agent", request.Header.Get("User-Agent"))
		}
		var body map[string]any
		_ = json.NewDecoder(request.Body).Decode(&body)
		switch request.URL.Path {
		case "/api/v1/entity/users/email-signups":
			if body["email"] != "ada@example.dev" || body["accept_terms"] != true {
				t.Errorf("start body = %v", body)
			}
			writeJSON(t, writer, http.StatusAccepted, `{"signup_id":"`+testSignupID+`","expires_in":600}`)
		case "/api/v1/entity/users/email-signups/verification":
			if body["signup_id"] != testSignupID || body["code"] != "482913" {
				t.Errorf("verify body = %v", body)
			}
			verified.Store(true)
			writeJSON(t, writer, http.StatusCreated, `{"api_key":"`+testAPIKey+`","api_key_id":"key-1","user_id":"user-1","org_id":"org-1","org_name":"Example","email":"ada@example.dev","plan":"free"}`)
		default:
			t.Errorf("unexpected path %s", request.URL.Path)
		}
	})

	started, err := runSignup(t, map[string]string{"email": "ada@example.dev", "accept-terms": "true"})
	if err != nil {
		t.Fatalf("start error = %v", err)
	}
	if started.Status != signupStatusCodeSent || started.ExpiresIn != 600 || started.Email != "ada@example.dev" || started.NextStep == "" {
		t.Fatalf("start output = %+v", started)
	}
	pendingInfo, err := os.Stat(filepath.Join(authDirectory, "pending-signup.json"))
	if err != nil {
		t.Fatalf("pending signup not saved: %v", err)
	}
	if runtime.GOOS != "windows" && pendingInfo.Mode().Perm() != 0o600 {
		t.Fatalf("pending signup mode = %v, want 0600", pendingInfo.Mode().Perm())
	}

	signedIn, err := runSignup(t, map[string]string{"code": " 482 913 "})
	if err != nil {
		t.Fatalf("verify error = %v", err)
	}
	if !verified.Load() {
		t.Fatal("verify route was not called")
	}
	if signedIn.Status != signupStatusSignedIn || signedIn.OrgName != "Example" || signedIn.Plan != "free" {
		t.Fatalf("verify output = %+v", signedIn)
	}
	creds, err := auth.NewManagerWithDir(authDirectory).GetFileCredentials()
	if err != nil || creds == nil || creds.APIKey != testAPIKey || creds.OrgID != "org-1" || creds.APIKeyID != "key-1" {
		t.Fatalf("saved credentials = %+v, %v", creds, err)
	}
	if _, err := os.Stat(filepath.Join(authDirectory, "pending-signup.json")); !os.IsNotExist(err) {
		t.Fatalf("pending signup still present after sign-in: %v", err)
	}
}

func TestAuthSignupJoinReasonEncoding(t *testing.T) {
	cases := []struct {
		name  string
		flags map[string]string
		want  string
	}{
		{name: "not asked omits the field", flags: map[string]string{}, want: ""},
		{name: "declined sends null", flags: map[string]string{"no-join-reason": "true"}, want: "null"},
		{name: "answered sends the text", flags: map[string]string{"join-reason": "Testing our app"}, want: `"Testing our app"`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var sent string
			signupEnvironment(t, func(writer http.ResponseWriter, request *http.Request) {
				var body map[string]json.RawMessage
				_ = json.NewDecoder(request.Body).Decode(&body)
				sent = string(body["join_reason"])
				writeJSON(t, writer, http.StatusAccepted, `{"signup_id":"`+testSignupID+`","expires_in":600}`)
			})
			flags := map[string]string{"email": "ada@example.dev", "accept-terms": "true"}
			for name, value := range testCase.flags {
				flags[name] = value
			}
			if _, err := runSignup(t, flags); err != nil {
				t.Fatalf("start error = %v", err)
			}
			if sent != testCase.want {
				t.Fatalf("join_reason sent = %q, want %q", sent, testCase.want)
			}
		})
	}
}

func TestAuthSignupRefusalsReportStableStatus(t *testing.T) {
	cases := []struct {
		name              string
		flags             map[string]string
		pending           bool
		status            int
		body              string
		wantStatus        string
		wantAttemptsLeft  int
		wantPendingKept   bool
		wantServerSkipped bool
	}{
		{
			name:       "backend without the routes",
			flags:      map[string]string{"email": "ada@example.dev", "accept-terms": "true"},
			status:     http.StatusNotFound,
			body:       `{"detail":"Not Found"}`,
			wantStatus: auth.SignupStatusUnavailable,
		},
		{
			name:       "switch off",
			flags:      map[string]string{"email": "ada@example.dev", "accept-terms": "true"},
			status:     http.StatusServiceUnavailable,
			body:       `{"detail":{"code":"signup_paused","message":"paused"}}`,
			wantStatus: auth.SignupStatusUnavailable,
		},
		{
			name:              "terms not accepted",
			flags:             map[string]string{"email": "ada@example.dev"},
			wantStatus:        signupStatusTermsNotAccepted,
			wantServerSkipped: true,
		},
		{
			name:              "code without a pending signup",
			flags:             map[string]string{"code": "482913"},
			wantStatus:        auth.SignupStatusNoPendingSignup,
			wantServerSkipped: true,
		},
		{
			name:             "wrong code keeps the signup",
			flags:            map[string]string{"code": "111111"},
			pending:          true,
			status:           http.StatusBadRequest,
			body:             `{"detail":{"code":"invalid_code","message":"wrong","attempts_remaining":3}}`,
			wantStatus:       auth.SignupStatusInvalidCode,
			wantAttemptsLeft: 3,
			wantPendingKept:  true,
		},
		{
			name:              "malformed code is refused here and keeps the signup",
			flags:             map[string]string{"code": "12"},
			pending:           true,
			wantStatus:        auth.SignupStatusInvalidCode,
			wantPendingKept:   true,
			wantServerSkipped: true,
		},
		{
			name:       "expired code ends the signup",
			flags:      map[string]string{"code": "482913"},
			pending:    true,
			status:     http.StatusGone,
			body:       `{"detail":{"code":"expired","message":"expired"}}`,
			wantStatus: auth.SignupStatusExpired,
		},
		{
			name:            "rate-limited code keeps the signup",
			flags:           map[string]string{"code": "482913"},
			pending:         true,
			status:          http.StatusTooManyRequests,
			body:            `{"detail":"Too many requests"}`,
			wantStatus:      auth.SignupStatusRateLimited,
			wantPendingKept: true,
		},
		{
			name:            "unfinished creation can be retried",
			flags:           map[string]string{"code": "482913"},
			pending:         true,
			status:          http.StatusConflict,
			body:            `{"detail":{"code":"in_progress","message":"in progress"}}`,
			wantStatus:      auth.SignupStatusTryAgain,
			wantPendingKept: true,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var called atomic.Bool
			authDirectory := signupEnvironment(t, func(writer http.ResponseWriter, request *http.Request) {
				called.Store(true)
				writeJSON(t, writer, testCase.status, testCase.body)
			})
			if testCase.pending {
				savePendingSignup(t, authDirectory)
			}

			result, err := runSignup(t, testCase.flags)

			if err == nil {
				t.Fatal("refused signup returned no error")
			}
			if result.Status != testCase.wantStatus || result.NextStep == "" {
				t.Fatalf("output = %+v, want status %s with a next step", result, testCase.wantStatus)
			}
			if testCase.wantAttemptsLeft != 0 && (result.AttemptsRemaining == nil || *result.AttemptsRemaining != testCase.wantAttemptsLeft) {
				t.Fatalf("attempts_remaining = %v, want %d", result.AttemptsRemaining, testCase.wantAttemptsLeft)
			}
			if called.Load() == testCase.wantServerSkipped {
				t.Fatalf("server called = %v, want %v", called.Load(), !testCase.wantServerSkipped)
			}
			if testCase.pending {
				_, statErr := os.Stat(filepath.Join(authDirectory, "pending-signup.json"))
				if kept := statErr == nil; kept != testCase.wantPendingKept {
					t.Fatalf("pending signup kept = %v, want %v", kept, testCase.wantPendingKept)
				}
			}
		})
	}
}

func TestDefaultSignupOrgNameMatchesTheWebDefault(t *testing.T) {
	cases := map[string]string{
		"ada@acme.dev":           "Acme",
		"ada@mail.acme-labs.io":  "Mail",
		"ada.lovelace@gmail.com": "Ada",
		"ada+revyl@outlook.com":  "Ada",
		"42@gmail.com":           "My workspace",
	}
	for email, want := range cases {
		if got := defaultSignupOrgName(email); got != want {
			t.Errorf("defaultSignupOrgName(%q) = %q, want %q", email, got, want)
		}
	}
}
