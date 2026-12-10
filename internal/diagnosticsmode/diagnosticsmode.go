// Package diagnosticsmode holds the client side of a run's diagnostics mode:
// fast or standard, which sets how much a run captures beyond its result.
package diagnosticsmode

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/revyl/cli/internal/api"
)

// BackendCapability is the backend capability that honors diagnostics_mode
// on a run's run_config. An older backend accepts the field and ignores it.
const BackendCapability = "diagnostics_mode"

// FastFlagName names the flag of revyl test run and revyl device start that
// picks the fast mode.
const FastFlagName = "fast"

// CapabilityLister reads the capabilities the Revyl backend advertises.
type CapabilityLister interface {
	GetBackendCapabilities(ctx context.Context) ([]string, error)
}

// Parse reads a diagnostics mode a person or agent typed. Empty means none
// was chosen.
func Parse(value string) (api.DiagnosticsMode, error) {
	mode := api.DiagnosticsMode(strings.ToLower(strings.TrimSpace(value)))
	if mode == "" || mode.Valid() {
		return mode, nil
	}
	return "", fmt.Errorf("diagnostics mode must be fast or standard, got %q", value)
}

// FromFlag returns the mode the --fast flag picks, or "" when it is not set,
// so the request leaves diagnostics_mode out.
func FromFlag(fast bool) api.DiagnosticsMode {
	if fast {
		return api.DiagnosticsModeFast
	}
	return ""
}

// Warnings returns what to tell the person before a fast run on a backend
// that ignores the mode. The run proceeds either way, so a failed capability
// check is a warning too. Standard, like no mode, needs no warning.
func Warnings(ctx context.Context, backend CapabilityLister, mode api.DiagnosticsMode) []string {
	if mode != api.DiagnosticsModeFast {
		return nil
	}
	capabilities, err := backend.GetBackendCapabilities(ctx)
	var apiErr *api.APIError
	if err != nil && !(errors.As(err, &apiErr) && apiErr.StatusCode == 404) {
		return []string{fmt.Sprintf("could not check whether this Revyl backend supports fast diagnostics mode (%v); the run proceeds and may start without fast mode's shorter setup", err)}
	}
	if !slices.Contains(capabilities, BackendCapability) {
		return []string{"this Revyl backend predates diagnostics modes and ignores fast mode; the run proceeds and may start without fast mode's shorter setup"}
	}
	return nil
}
