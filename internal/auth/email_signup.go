package auth

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/revyl/cli/internal/api"
)

const (
	emailSignupsPath      = "/api/v1/entity/users/email-signups"
	emailSignupVerifyPath = "/api/v1/entity/users/email-signups/verification"

	pendingSignupFilename = "pending-signup.json"
)

// Statuses a refused email signup reports, in the CLI's JSON and in
// EmailSignupError.Status. The server's own codes pass through unchanged.
const (
	SignupStatusInvalidCode      = "invalid_code"
	SignupStatusExpired          = "expired"
	SignupStatusAccountExists    = "account_exists"
	SignupStatusEmailNotAccepted = "email_not_accepted"
	SignupStatusEmailNotSent     = "email_not_sent"
	SignupStatusRateLimited      = "rate_limited"
	SignupStatusUnavailable      = "signup_unavailable"
	SignupStatusTryAgain         = "try_again"
	SignupStatusNoPendingSignup  = "no_pending_signup"
	signupServerCodeSignupPaused = "signup_paused"
	signupServerCodeInProgress   = "in_progress"
	rateLimitRetryAfterSeconds   = 60
)

// EmailSignupError is a refused signup call, named by a stable status.
type EmailSignupError struct {
	Status            string
	AttemptsRemaining *int
	RetryAfterSeconds int
}

func (e *EmailSignupError) Error() string {
	return "email signup refused: " + e.Status
}

// JoinReason is the optional answer to "Why are you trying Revyl?". The zero
// value means nobody was asked and sends nothing.
type JoinReason struct {
	Declined bool
	Text     string
}

// EmailSignupStart is what the first call needs.
type EmailSignupStart struct {
	Email            string
	OrgName          string
	JoinReason       JoinReason
	ClientInstanceID string
	DeviceLabel      string
	ClientSource     *api.CLIClientSource
	CLIVersion       string
}

// EmailSignupClient calls Revyl's unauthenticated email-signup routes.
type EmailSignupClient struct {
	BackendURL string
	// CLIVersion names this CLI in the User-Agent, which the backend's CLI
	// version check reads.
	CLIVersion string
	HTTPClient *http.Client
}

// Start asks Revyl to email a code and returns the signup to finish with it.
func (c *EmailSignupClient) Start(ctx context.Context, start EmailSignupStart) (*api.StartEmailSignupResponse, error) {
	request := api.StartEmailSignupRequest{
		Email:       openapi_types.Email(start.Email),
		AcceptTerms: true,
	}
	if start.OrgName != "" {
		request.OrgName = &start.OrgName
	}
	if start.ClientInstanceID != "" {
		request.ClientInstanceId = &start.ClientInstanceID
	}
	if start.DeviceLabel != "" {
		request.DeviceLabel = &start.DeviceLabel
	}
	request.ClientSource = start.ClientSource
	if releasedCLIVersionPattern.MatchString(start.CLIVersion) {
		request.CliVersion = &start.CLIVersion
	}
	body, err := startSignupBody(request, start.JoinReason)
	if err != nil {
		return nil, err
	}
	var started api.StartEmailSignupResponse
	if err := c.post(ctx, emailSignupsPath, body, &started); err != nil {
		return nil, err
	}
	if started.SignupId == "" {
		return nil, errors.New("the server returned an unusable signup")
	}
	return &started, nil
}

// Verify presents the emailed code and returns the new account and its key.
func (c *EmailSignupClient) Verify(ctx context.Context, signupID, code string) (*api.VerifyEmailSignupResponse, error) {
	var account api.VerifyEmailSignupResponse
	err := c.post(ctx, emailSignupVerifyPath, api.VerifyEmailSignupRequest{SignupId: signupID, Code: code}, &account)
	if err != nil {
		return nil, err
	}
	if account.ApiKey == "" {
		return nil, errors.New("the server returned no usable credential")
	}
	return &account, nil
}

// startSignupBody encodes the request, adding join_reason as null when the
// person declined, which the generated type's omitempty cannot express.
func startSignupBody(request api.StartEmailSignupRequest, joinReason JoinReason) (map[string]any, error) {
	encoded, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to encode the signup request: %w", err)
	}
	var body map[string]any
	if err := json.Unmarshal(encoded, &body); err != nil {
		return nil, fmt.Errorf("failed to encode the signup request: %w", err)
	}
	switch {
	case joinReason.Declined:
		body["join_reason"] = nil
	case joinReason.Text != "":
		body["join_reason"] = joinReason.Text
	}
	return body, nil
}

func (c *EmailSignupClient) post(ctx context.Context, path string, body any, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("failed to encode the signup request: %w", err)
	}
	endpoint := strings.TrimSuffix(c.BackendURL, "/") + path
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("failed to build the signup request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Revyl-Client", "cli")
	request.Header.Set("User-Agent", "revyl-cli/"+cmp.Or(c.CLIVersion, "dev"))

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("failed to reach Revyl: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode >= 200 && response.StatusCode < 300 {
		if err := json.NewDecoder(response.Body).Decode(out); err != nil {
			return fmt.Errorf("failed to read the signup response: %w", err)
		}
		return nil
	}

	var refusal struct {
		Detail struct {
			Code              string `json:"code"`
			AttemptsRemaining *int   `json:"attempts_remaining"`
		} `json:"detail"`
	}
	_ = json.NewDecoder(response.Body).Decode(&refusal)
	return signupRefusal(path, response.StatusCode, refusal.Detail.Code, refusal.Detail.AttemptsRemaining)
}

// signupRefusal maps a refused call to its status. A backend without these
// routes answers 404, which reads the same as a paused one.
func signupRefusal(path string, statusCode int, code string, attemptsRemaining *int) error {
	switch {
	case statusCode == http.StatusNotFound || code == signupServerCodeSignupPaused:
		return &EmailSignupError{Status: SignupStatusUnavailable}
	case statusCode == http.StatusTooManyRequests:
		return &EmailSignupError{Status: SignupStatusRateLimited, RetryAfterSeconds: rateLimitRetryAfterSeconds}
	case code == SignupStatusInvalidCode:
		return &EmailSignupError{Status: SignupStatusInvalidCode, AttemptsRemaining: attemptsRemaining}
	case code == SignupStatusExpired, code == SignupStatusAccountExists,
		code == SignupStatusEmailNotAccepted, code == SignupStatusEmailNotSent:
		return &EmailSignupError{Status: code}
	case path == emailSignupsPath && statusCode == http.StatusUnprocessableEntity:
		return &EmailSignupError{Status: SignupStatusEmailNotAccepted}
	case path == emailSignupVerifyPath && (code == signupServerCodeInProgress || statusCode >= 500):
		return &EmailSignupError{Status: SignupStatusTryAgain}
	}
	return fmt.Errorf("signup request failed with status %d", statusCode)
}

// PendingSignup is the signup this machine started and has not finished.
type PendingSignup struct {
	SignupID  string    `json:"signup_id"`
	Email     string    `json:"email"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (m *Manager) pendingSignupPath() string {
	return filepath.Join(m.configDir, pendingSignupFilename)
}

// SavePendingSignup keeps the signup id, a secret, in a private file beside
// the credentials until its code arrives.
func (m *Manager) SavePendingSignup(pending PendingSignup) error {
	content, err := json.Marshal(pending)
	if err != nil {
		return fmt.Errorf("failed to encode the pending signup: %w", err)
	}
	return m.writePrivateFile(m.pendingSignupPath(), content)
}

// LoadPendingSignup returns the unfinished signup, or nil when there is none.
func (m *Manager) LoadPendingSignup() (*PendingSignup, error) {
	content, err := os.ReadFile(m.pendingSignupPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the pending signup: %w", err)
	}
	var pending PendingSignup
	if err := json.Unmarshal(content, &pending); err != nil || pending.SignupID == "" {
		return nil, nil
	}
	return &pending, nil
}

// ClearPendingSignup forgets the unfinished signup.
func (m *Manager) ClearPendingSignup() error {
	err := os.Remove(m.pendingSignupPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to remove the pending signup: %w", err)
	}
	return nil
}
