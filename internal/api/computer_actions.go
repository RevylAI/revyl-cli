package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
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

const (
	ComputerWaitDefaultSeconds    = 30
	ComputerWaitMaxSeconds        = 120
	computerWaitRequestMaxSeconds = 60
	ComputerAppOpenDefaultSeconds = 15
	ComputerAppOpenMaxSeconds     = 60
	computerWaitCheckGrace        = 60 * time.Second
	computerAppOpenGrace          = 30 * time.Second
	computerAppURLMaxChars        = 2048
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
