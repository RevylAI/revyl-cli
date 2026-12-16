package sessionprofile

import (
	"errors"
	"fmt"
	"strings"

	"github.com/revyl/cli/internal/api"
)

// Codes the CLI refuses a session profile with itself, before it asks Revyl to
// start or save anything. The undefined code is Revyl's own for the same
// refusal.
const (
	refusalCodeUndefined             = "session_profile_undefined"
	refusalCodePickInvalid           = "session_profile_pick_invalid"
	refusalCodePickNeedsNewerBackend = "session_profile_pick_needs_newer_backend"
)

var refusalNextSteps = map[string]string{
	refusalCodeUndefined:                 "define it under session.profiles in the .revyl/config.yaml at that project's root, or pick another profile or none",
	"session_profile_script_unavailable": "check that the profile's script exists in .revyl/scripts at that project's root, at its repository path, or in the Library",
	"session_profile_output_invalid":     "fix the output the message names in the profile's script",
	// The message for these already says what to do.
	"session_profile_workers_unavailable": "",
	"session_profile_runners_unavailable": "",
	"project_configuration_invalid":       "",
	"session_profile_app_not_targeted":    "",
	refusalCodePickInvalid:                "",

	"project_not_found":                    "check that project.id in .revyl/config.yaml names a project in this organization",
	"repository_connection_missing":        "connect the project's Git repository to Revyl, or pick a profile that doesn't need it",
	"repository_unavailable":               "Revyl couldn't read the repository just now; retry in a minute",
	"session_profile_platform_unsupported": "pick none instead, on the start or for that test in its settings or test file",
	refusalCodePickNeedsNewerBackend:       "leave it out for now",
}

// RefusalError carries a diagnostic for a profile Revyl, or the CLI before it
// asks Revyl, refused, so nothing was started or saved. Refusal details must
// omit script output and secret values.
type RefusalError struct {
	Code   string
	Detail string
}

const refusalPrefix = "Revyl refused the session profile ("

func (e *RefusalError) Error() string {
	detail := strings.TrimSuffix(e.Detail, ".")
	message := fmt.Sprintf("%s%s): %s", refusalPrefix, e.Code, detail)
	if nextStep := refusalNextSteps[e.Code]; nextStep != "" && !strings.HasSuffix(detail, nextStep) {
		return message + "; " + nextStep
	}
	return message
}

// RefusalFromOutput finds the refusal a revyl command printed, so whoever ran
// it as a child process can tell a refused start, which wrote nothing, from a
// failure whose outcome is unknown.
func RefusalFromOutput(output string) (*RefusalError, bool) {
	start := strings.Index(output, refusalPrefix)
	if start < 0 {
		return nil, false
	}
	line, _, _ := strings.Cut(output[start+len(refusalPrefix):], "\n")
	code, detail, found := strings.Cut(line, "): ")
	nextStep, known := refusalNextSteps[code]
	if !found || !known {
		return nil, false
	}
	return &RefusalError{Code: code, Detail: strings.TrimSuffix(detail, "; "+nextStep)}, true
}

// InvalidPickRefusal is the CLI refusing a session profile pick it can't send
// as given.
func InvalidPickRefusal(format string, args ...any) error {
	return &RefusalError{Code: refusalCodePickInvalid, Detail: fmt.Sprintf(format, args...)}
}

func AsRefusal(err error) (*RefusalError, bool) {
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) {
		return nil, false
	}
	if _, ok := refusalNextSteps[apiErr.Code]; ok {
		detail := apiErr.Detail
		if detail == "" {
			detail = apiErr.Message
		}
		return &RefusalError{Code: apiErr.Code, Detail: detail}, true
	}
	detailCode := apiErr.DetailString("code")
	if _, ok := refusalNextSteps[detailCode]; ok {
		return &RefusalError{Code: detailCode, Detail: apiErr.DetailString("message")}, true
	}
	return nil, false
}

// RefusalMessage is err's message, with the next step when it is a session
// profile refusal.
func RefusalMessage(err error) string {
	if refusal, ok := AsRefusal(err); ok {
		return refusal.Error()
	}
	return err.Error()
}
