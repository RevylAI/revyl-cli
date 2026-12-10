package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/google/uuid"
)

// ComputerScreenAXName is the user-facing name of the frontmost window's
// element list: the CLI command and the revyl mcp serve action.
const ComputerScreenAXName = "ax"

// ComputerScreenAXMaxElements is the most elements one list carries.
const ComputerScreenAXMaxElements = 400

const computerScreenAXPath = "/api/v1/computer-runs/%s/screen/ax?via=%s"

// ComputerScreenAXElement is one element of the frontmost window, its frame in
// screenshot pixels.
type ComputerScreenAXElement struct {
	Role    string   `json:"role"`
	Name    string   `json:"name"`
	Value   string   `json:"value"`
	Context string   `json:"context"`
	X       int      `json:"x"`
	Y       int      `json:"y"`
	Width   int      `json:"width"`
	Height  int      `json:"height"`
	Ref     string   `json:"ref,omitempty"`
	Actions []string `json:"actions,omitzero"`
}

// ComputerScreenAX is the frontmost window's element list.
type ComputerScreenAX struct {
	App       string                    `json:"app"`
	Window    string                    `json:"window"`
	Truncated bool                      `json:"truncated"`
	AgeMs     float64                   `json:"age_ms"`
	Elements  []ComputerScreenAXElement `json:"elements"`
}

// GetComputerScreenAX reads the frontmost window's elements from the
// computer's accessibility tree.
func (c *Client) GetComputerScreenAX(ctx context.Context, id uuid.UUID, via string) (*ComputerScreenAX, error) {
	if id == uuid.Nil || via != "cli" && via != "mcp" && via != "api" {
		return nil, errors.New("computer " + ComputerScreenAXName + " request is invalid")
	}
	path := fmt.Sprintf(computerScreenAXPath, id, url.QueryEscape(via))
	response, err := c.doComputerRead(ctx, path)
	body, err := readComputerScreenBody(response, err)
	if err != nil {
		return nil, unsupportedComputerRoute(err, ComputerScreenAXName)
	}
	var result ComputerScreenAX
	if response.StatusCode != http.StatusOK || decodeComputerJSON(body, &result, "app", "window", "truncated", "age_ms", "elements") != nil || !validComputerScreenAX(result) {
		return nil, errors.New("computer " + ComputerScreenAXName + " response is invalid")
	}
	if result.Elements == nil {
		result.Elements = []ComputerScreenAXElement{}
	}
	return &result, nil
}

func validComputerScreenAX(result ComputerScreenAX) bool {
	if len(result.Elements) > ComputerScreenAXMaxElements || result.AgeMs < 0 {
		return false
	}
	for _, element := range result.Elements {
		if element.Role == "" || element.Width < 0 || element.Height < 0 {
			return false
		}
	}
	return true
}

// ComputerScreenAXValueMaxChars is the longest text a select by ref takes,
// and the longest prefix or suffix.
const ComputerScreenAXValueMaxChars = 1000

const computerScreenAXActTimeout = 30 * time.Second

var (
	computerScreenAXRefPattern        = regexp.MustCompile(`^[1-9][0-9]{0,8}\.[1-9][0-9]{0,2}$`)
	computerScreenAXActionNamePattern = regexp.MustCompile(`^AX[A-Za-z]{1,30}$`)
	computerScreenAXRefToken          = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)
)

// IsComputerScreenAXRef says whether target is an element ref: a bare
// <int>.<int> token, the form an ax list gives refs. Any other target is words.
func IsComputerScreenAXRef(target string) bool {
	return computerScreenAXRefToken.MatchString(target)
}

// ComputerScreenAXActResult is what an action on an element by its ref did,
// read back from the accessibility tree: passed, or uncertain, which is never
// a pass. Reason pointer is a press on an element with no AXPress, clicked at
// its centre instead.
type ComputerScreenAXActResult struct {
	Status  string  `json:"status"`
	Reason  string  `json:"reason,omitempty"`
	Seconds float64 `json:"seconds"`
}

func validComputerScreenAXActResult(result *ComputerScreenAXActResult) bool {
	return result == nil || (result.Status == "passed" && result.Reason == "" ||
		result.Status == "uncertain" && (result.Reason == "" || result.Reason == "not_shown" || result.Reason == "ax_error" || result.Reason == "pointer")) &&
		result.Seconds >= 0
}
