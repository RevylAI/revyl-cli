package sessionprofile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/revyl/cli/internal/config"
)

// PickSource says why a start applies its profile, using the values of the
// session_profile_pick analytics property.
type PickSource string

const (
	PickExplicit PickSource = "explicit"
	PickDefault  PickSource = "default"
	PickNone     PickSource = "none"
)

// Pick is the session profile a start applies. Name is empty when none does.
type Pick struct {
	Name   string
	Source PickSource
}

// ResolvePick picks the profile for one start: the explicit pick when given
// ("none" skips the default), else the project's default_profile. configPath
// is the checkout's .revyl/config.yaml holding session, which the error for an
// undefined pick names.
func ResolvePick(session config.AuthoredSession, configPath, explicit string) (Pick, error) {
	explicit = strings.TrimSpace(explicit)
	if explicit == config.NoSessionProfile {
		return Pick{Source: PickNone}, nil
	}
	if explicit != "" {
		if _, ok := session.Profiles[explicit]; !ok {
			return Pick{}, undefinedProfileError(session, configPath, explicit)
		}
		return Pick{Name: explicit, Source: PickExplicit}, nil
	}
	if session.DefaultProfile != nil && *session.DefaultProfile != config.NoSessionProfile {
		return Pick{Name: *session.DefaultProfile, Source: PickDefault}, nil
	}
	return Pick{Source: PickNone}, nil
}

// undefinedProfileError words an undefined pick the way the Revyl backend
// does, naming the config file that holds the checkout's session profiles.
func undefinedProfileError(session config.AuthoredSession, configPath, name string) error {
	project := "this project's .revyl/config.yaml"
	if configPath != "" {
		project = configPath
		if cwd, err := os.Getwd(); err == nil {
			if relative, err := filepath.Rel(cwd, configPath); err == nil && !strings.HasPrefix(relative, "..") {
				project = relative
			}
		}
	}
	names := session.SessionProfileNames()
	if len(names) == 0 {
		return &RefusalError{Code: refusalCodeUndefined, Detail: fmt.Sprintf("Session profile %q is not defined: %s has no session profiles", name, project)}
	}
	return &RefusalError{Code: refusalCodeUndefined, Detail: fmt.Sprintf("Session profile %q is not defined; %s defines %s", name, project, strings.Join(names, ", "))}
}
