package diagnosticsmode

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/revyl/cli/internal/api"
)

type fakeBackend struct {
	capabilities []string
	err          error
	calls        int
}

func (b *fakeBackend) GetBackendCapabilities(context.Context) ([]string, error) {
	b.calls++
	return b.capabilities, b.err
}

func TestWarningsNameEveryReasonFastIsNotHonored(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backend *fakeBackend
		want    string
	}{
		{name: "current backend", backend: &fakeBackend{capabilities: []string{"session_profiles", BackendCapability}}},
		{name: "older backend", backend: &fakeBackend{capabilities: []string{"session_profiles"}}, want: "ignores fast mode; the run proceeds and may start without fast mode's shorter setup"},
		{name: "backend without the capability route", backend: &fakeBackend{err: &api.APIError{StatusCode: 404}}, want: "predates diagnostics modes"},
		{name: "capability check failed", backend: &fakeBackend{err: errors.New("connection refused")}, want: "could not check whether this Revyl backend supports fast diagnostics mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Warnings(context.Background(), tc.backend, api.DiagnosticsModeFast)

			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("warnings = %q, want none", got)
				}
				return
			}
			if len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Fatalf("warnings = %q, want one containing %q", got, tc.want)
			}
		})
	}
}

func TestStandardOrNoModeNeedsNoBackendCheck(t *testing.T) {
	for _, mode := range []api.DiagnosticsMode{"", api.DiagnosticsModeStandard} {
		backend := &fakeBackend{}

		if got := Warnings(context.Background(), backend, mode); len(got) != 0 || backend.calls != 0 {
			t.Fatalf("mode %q: warnings = %q, capability calls = %d; want neither", mode, got, backend.calls)
		}
	}
}

func TestParseAcceptsOnlyFastAndStandard(t *testing.T) {
	for value, want := range map[string]api.DiagnosticsMode{"": "", " Fast ": api.DiagnosticsModeFast, "STANDARD": api.DiagnosticsModeStandard} {
		if got, err := Parse(value); err != nil || got != want {
			t.Fatalf("Parse(%q) = %q, %v; want %q", value, got, err, want)
		}
	}
	for _, value := range []string{"debug", "verbose"} {
		if _, err := Parse(value); err == nil {
			t.Fatalf("Parse accepted %q", value)
		}
	}
}

func TestFromFlagLeavesTheModeOutWhenFastIsNotSet(t *testing.T) {
	if FromFlag(false) != "" || FromFlag(true) != api.DiagnosticsModeFast {
		t.Fatalf("FromFlag(false) = %q, FromFlag(true) = %q", FromFlag(false), FromFlag(true))
	}
}
