package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// ComputerWaitRequest checks a statement against a computer's screen until it
// holds or TimeoutSeconds pass.
type ComputerWaitRequest struct {
	Statement      string  `json:"statement"`
	TimeoutSeconds float64 `json:"timeout_seconds"`
	Via            string  `json:"via"`
}

type ComputerWaitResult struct {
	Status   string              `json:"status"`
	Attempts int                 `json:"attempts"`
	Seconds  float64             `json:"seconds"`
	Last     *ComputerStepResult `json:"last"`
}

// ComputerAppOpenRequest opens an app, a web page, or a page in a named app on
// a Mac computer.
type ComputerAppOpenRequest struct {
	App            string  `json:"app,omitempty"`
	URL            string  `json:"url,omitempty"`
	TimeoutSeconds float64 `json:"timeout_seconds"`
	Via            string  `json:"via"`
}

type ComputerAppOpenResult struct {
	Status       string  `json:"status"`
	Reason       *string `json:"reason"`
	App          string  `json:"app"`
	FrontmostApp *string `json:"frontmost_app"`
	Attempts     int     `json:"attempts"`
	Seconds      float64 `json:"seconds"`
}

// ComputerAppPermissionsRequest allows, denies or unsets macOS privacy
// permissions for one signed .app bundle on a Mac computer.
type ComputerAppPermissionsRequest struct {
	App         string            `json:"app"`
	Permissions map[string]string `json:"permissions"`
	Via         string            `json:"via"`
}

type ComputerAppPermissionsResult struct {
	Status      string            `json:"status"`
	Reason      *string           `json:"reason"`
	App         string            `json:"app"`
	BundleID    *string           `json:"bundle_id"`
	TeamID      *string           `json:"team_id"`
	AdhocSigned *bool             `json:"adhoc_signed"`
	Permissions map[string]string `json:"permissions"`
}

// ComputerAppPermissionNames are the macOS privacy permissions a computer
// sets for an app; ComputerAppPermissionValues are what each can be set to.
var (
	ComputerAppPermissionNames  = []string{"accessibility", "screen_recording", "microphone"}
	ComputerAppPermissionValues = []string{"allow", "deny", "unset"}
)

const (
	ComputerWaitDefaultSeconds    = 30
	ComputerWaitMaxSeconds        = 120
	computerWaitRequestMaxSeconds = 60
	ComputerAppOpenDefaultSeconds = 15
	ComputerAppOpenMaxSeconds     = 60
	computerWaitCheckGrace        = 60 * time.Second
	computerAppOpenGrace          = 30 * time.Second
	computerAppURLMaxChars        = 2048
	computerAppPathMaxChars       = 1024
	computerAppPermissionsTimeout = 90 * time.Second
)

var computerAppNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._+&'()-]{0,127}$`)

func ValidateComputerWait(request ComputerWaitRequest) error {
	if strings.TrimSpace(request.Statement) == "" || utf8.RuneCountInString(request.Statement) > ComputerStepDescriptionMaxChars {
		return fmt.Errorf("describe what to wait for in 1 to %d characters", ComputerStepDescriptionMaxChars)
	}
	if request.TimeoutSeconds < 1 || request.TimeoutSeconds > ComputerWaitMaxSeconds {
		return fmt.Errorf("--timeout must be from 1s to %ds", ComputerWaitMaxSeconds)
	}
	if request.Via != "cli" && request.Via != "mcp" && request.Via != "api" {
		return errors.New("computer wait request is invalid")
	}
	return nil
}

// ValidComputerAppName reports whether name is an application name the API opens:
// letters, digits, spaces and ._+&'()- up to 128 characters, never a path or option.
func ValidComputerAppName(name string) bool {
	return computerAppNamePattern.MatchString(name)
}

// ValidComputerAppURL reports whether raw is an http or https address with a host
// and no whitespace or control characters.
func ValidComputerAppURL(raw string) bool {
	if raw == "" || utf8.RuneCountInString(raw) > computerAppURLMaxChars {
		return false
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return false
		}
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	return (scheme == "http" || scheme == "https") && parsed.Hostname() != ""
}

func ValidateComputerAppOpen(request ComputerAppOpenRequest) error {
	if request.App == "" && request.URL == "" {
		return errors.New("name an app, a URL, or both")
	}
	if request.App != "" && !ValidComputerAppName(request.App) {
		return errors.New("the app must be an application's name, such as Safari or \"Google Chrome\": letters, digits, spaces and ._+&'()- up to 128 characters")
	}
	if request.URL != "" && !ValidComputerAppURL(request.URL) {
		return errors.New("the URL must be an http or https address")
	}
	if request.TimeoutSeconds < 1 || request.TimeoutSeconds > ComputerAppOpenMaxSeconds {
		return fmt.Errorf("--timeout must be from 1s to %ds", ComputerAppOpenMaxSeconds)
	}
	if request.Via != "cli" && request.Via != "mcp" && request.Via != "api" {
		return errors.New("computer open request is invalid")
	}
	return nil
}

// ParseComputerAppPermissions reads name=value arguments such as
// accessibility=allow into a permissions map.
func ParseComputerAppPermissions(assignments []string) (map[string]string, error) {
	if len(assignments) == 0 {
		return nil, errors.New("name at least one permission, for example accessibility=allow")
	}
	permissions := make(map[string]string, len(assignments))
	for _, assignment := range assignments {
		name, value, found := strings.Cut(strings.TrimSpace(assignment), "=")
		name, value = strings.ToLower(strings.TrimSpace(name)), strings.ToLower(strings.TrimSpace(value))
		if !found || !slices.Contains(ComputerAppPermissionNames, name) {
			return nil, fmt.Errorf("permission %q must be name=value with name one of %s", assignment, strings.Join(ComputerAppPermissionNames, ", "))
		}
		if !slices.Contains(ComputerAppPermissionValues, value) {
			return nil, fmt.Errorf("permission %s has value %q; use %s", name, value, strings.Join(ComputerAppPermissionValues, ", "))
		}
		if _, repeated := permissions[name]; repeated {
			return nil, fmt.Errorf("permission %s is given more than once", name)
		}
		permissions[name] = value
	}
	return permissions, nil
}

func ValidateComputerAppPermissions(request ComputerAppPermissionsRequest) error {
	app := strings.TrimRight(request.App, "/")
	if !strings.HasPrefix(request.App, "/") || !strings.HasSuffix(app, ".app") || strings.Contains(request.App+"/", "/../") || utf8.RuneCountInString(request.App) > computerAppPathMaxChars || strings.IndexFunc(request.App, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return errors.New("--app must be the absolute path of a .app bundle inside the computer, such as /Users/computer/workspace/MyApp.app")
	}
	if len(request.Permissions) == 0 {
		return errors.New("name at least one permission, for example accessibility=allow")
	}
	for name, value := range request.Permissions {
		if !slices.Contains(ComputerAppPermissionNames, name) || !slices.Contains(ComputerAppPermissionValues, value) {
			return errors.New("computer permissions request is invalid")
		}
	}
	if request.Via != "cli" && request.Via != "mcp" && request.Via != "api" {
		return errors.New("computer permissions request is invalid")
	}
	return nil
}

// SetComputerAppPermissions sets the app's permissions once and returns what
// the computer read back. It is never retried: a lost answer is reported, and
// the same call can be made again because setting a permission is idempotent.
func (c *Client) SetComputerAppPermissions(ctx context.Context, id uuid.UUID, request ComputerAppPermissionsRequest) (*ComputerAppPermissionsResult, error) {
	if id == uuid.Nil {
		return nil, errors.New("computer permissions request is invalid")
	}
	if err := ValidateComputerAppPermissions(request); err != nil {
		return nil, err
	}
	response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/permissions", id), request, id.String(), computerAppPermissionsTimeout)
	body, err := readComputerScreenBody(response, err)
	if err != nil {
		return nil, unsupportedComputerRoute(err, "permissions")
	}
	var result ComputerAppPermissionsResult
	if response.StatusCode != http.StatusOK || len(body) > computerStepMaxResponseJSON || decodeComputerJSON(body, &result, "status", "app") != nil || !validComputerAppPermissionsResult(result) {
		return nil, errors.New("computer permissions response is invalid")
	}
	if result.Permissions == nil {
		result.Permissions = map[string]string{}
	}
	return &result, nil
}

func validComputerAppPermissionsResult(result ComputerAppPermissionsResult) bool {
	return (result.Status == "applied" || result.Status == "refused" || result.Status == "failed") && result.App != ""
}

// WaitForComputerStatement checks the statement until it holds or the wait's
// timeout passes, and returns how the wait ended. A wait longer than
// computerWaitRequestMaxSeconds is several waits in a row, since Cloudflare
// ends a proxied response at about 100 seconds; their attempts and seconds add up.
func (c *Client) WaitForComputerStatement(ctx context.Context, id uuid.UUID, request ComputerWaitRequest) (*ComputerWaitResult, error) {
	if id == uuid.Nil {
		return nil, errors.New("computer wait request is invalid")
	}
	if err := ValidateComputerWait(request); err != nil {
		return nil, err
	}
	total := ComputerWaitResult{}
	remaining := request.TimeoutSeconds
	for {
		part := request
		part.TimeoutSeconds = min(remaining, computerWaitRequestMaxSeconds)
		result, err := c.waitForComputerStatementOnce(ctx, id, part)
		if err != nil {
			return nil, err
		}
		total.Status = result.Status
		total.Attempts += result.Attempts
		total.Seconds = math.Round((total.Seconds+result.Seconds)*1000) / 1000
		if result.Last != nil {
			total.Last = result.Last
		}
		remaining -= part.TimeoutSeconds
		if result.Status == "passed" || remaining < 1 || result.Seconds < part.TimeoutSeconds {
			return &total, nil
		}
	}
}

func (c *Client) waitForComputerStatementOnce(ctx context.Context, id uuid.UUID, request ComputerWaitRequest) (*ComputerWaitResult, error) {
	timeout := time.Duration(request.TimeoutSeconds*float64(time.Second)) + computerWaitCheckGrace
	response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/waits", id), request, id.String(), timeout)
	body, err := readComputerScreenBody(response, err)
	if err != nil {
		return nil, unsupportedComputerRoute(err, "waits")
	}
	var result ComputerWaitResult
	if response.StatusCode != http.StatusOK || len(body) > computerStepMaxResponseJSON || decodeComputerJSON(body, &result, "status", "attempts", "seconds") != nil || !validComputerWaitResult(result) {
		return nil, errors.New("computer wait response is invalid")
	}
	return &result, nil
}

// OpenComputerApp opens the app or page and returns once the app is frontmost
// or the open's timeout passes.
func (c *Client) OpenComputerApp(ctx context.Context, id uuid.UUID, request ComputerAppOpenRequest) (*ComputerAppOpenResult, error) {
	if id == uuid.Nil {
		return nil, errors.New("computer open request is invalid")
	}
	if err := ValidateComputerAppOpen(request); err != nil {
		return nil, err
	}
	timeout := time.Duration(request.TimeoutSeconds*float64(time.Second)) + computerAppOpenGrace
	response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/launches", id), request, id.String(), timeout)
	body, err := readComputerScreenBody(response, err)
	if err != nil {
		return nil, unsupportedComputerRoute(err, "opens")
	}
	var result ComputerAppOpenResult
	if response.StatusCode != http.StatusOK || len(body) > computerStepMaxResponseJSON || decodeComputerJSON(body, &result, "status", "app", "attempts", "seconds") != nil || !validComputerAppOpenResult(result) {
		return nil, errors.New("computer open response is invalid")
	}
	return &result, nil
}

func unsupportedComputerRoute(err error, what string) error {
	var refusal *APIError
	if errors.As(err, &refusal) && refusal.StatusCode == http.StatusNotFound && refusal.Code == "" {
		refusal.Message = "this Revyl server does not run computer " + what + " yet"
	}
	return err
}

func validComputerWaitResult(result ComputerWaitResult) bool {
	return (result.Status == "passed" || result.Status == "timed_out") &&
		result.Attempts >= 0 && result.Seconds >= 0 &&
		(result.Last == nil || validComputerStepResult(*result.Last, "validation"))
}

func validComputerAppOpenResult(result ComputerAppOpenResult) bool {
	return (result.Status == "opened" || result.Status == "failed" || result.Status == "timed_out") &&
		result.App != "" && result.Attempts >= 0 && result.Seconds >= 0
}
