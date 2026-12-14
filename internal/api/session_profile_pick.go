package api

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// SessionProfilePick is a session profile picked for one test, as Revyl's API
// carries it: NoSessionProfilePick, written "none", or a project's named
// session profile, written {project_id, name}. A test's saved pick and a run's
// one-off pick for a test are both one.
type SessionProfilePick struct {
	// ProjectID is the project that defines Name, uuid.Nil for
	// NoSessionProfilePick.
	ProjectID uuid.UUID

	// Name is the picked session profile's name, empty for
	// NoSessionProfilePick.
	Name string
}

// NoSessionProfilePick picks no session profile, so the test runs without one.
var NoSessionProfilePick = SessionProfilePick{}

const noSessionProfilePickJSON = "none"

type namedSessionProfilePickJSON struct {
	ProjectID uuid.UUID `json:"project_id"`
	Name      string    `json:"name"`
}

// MarshalJSON writes "none" or {project_id, name}, refusing a pick that has
// only one of the two.
func (pick SessionProfilePick) MarshalJSON() ([]byte, error) {
	if pick == NoSessionProfilePick {
		return json.Marshal(noSessionProfilePickJSON)
	}
	if pick.ProjectID == uuid.Nil || pick.Name == "" {
		return nil, fmt.Errorf("session profile pick %q of project %s needs both a project and a name", pick.Name, pick.ProjectID)
	}
	return json.Marshal(namedSessionProfilePickJSON(pick))
}

// UnmarshalJSON reads "none" or {project_id, name}, refusing anything else.
func (pick *SessionProfilePick) UnmarshalJSON(data []byte) error {
	var none string
	if json.Unmarshal(data, &none) == nil {
		if none != noSessionProfilePickJSON {
			return fmt.Errorf("session_profile %q is neither \"none\" nor {project_id, name}", none)
		}
		*pick = NoSessionProfilePick
		return nil
	}
	var named namedSessionProfilePickJSON
	if err := json.Unmarshal(data, &named); err != nil {
		return fmt.Errorf("session_profile is neither \"none\" nor {project_id, name}: %w", err)
	}
	if named.ProjectID == uuid.Nil || named.Name == "" {
		return errors.New("session_profile {project_id, name} needs both a project_id and a name")
	}
	*pick = SessionProfilePick(named)
	return nil
}

// SessionProfilePickExpectation is the saved session profile pick a test
// update expects the test to still have, so the update fails as a version
// conflict if someone saved another pick after it was read. The zero value
// expects nothing and leaves expected_session_profile out of the request; Set
// with a nil Saved expects no saved pick, sent as null.
type SessionProfilePickExpectation struct {
	Set   bool
	Saved *SessionProfilePick
}

// IsZero reports whether the update expects nothing, so an omitzero field
// leaves expected_session_profile out of the request.
func (expectation SessionProfilePickExpectation) IsZero() bool {
	return !expectation.Set
}

// MarshalJSON writes null to expect no saved pick, or the expected pick.
func (expectation SessionProfilePickExpectation) MarshalJSON() ([]byte, error) {
	if expectation.Saved == nil {
		return []byte("null"), nil
	}
	return json.Marshal(*expectation.Saved)
}

// SessionProfilePickUpdate is what a test update does to the test's saved
// session profile pick. The zero value keeps the saved pick and leaves
// session_profile out of the request; Clear removes it, sent as null; Pick
// saves that pick.
type SessionProfilePickUpdate struct {
	Pick  *SessionProfilePick
	Clear bool
}

// IsZero reports whether the update keeps the saved pick, so an omitzero
// field leaves session_profile out of the request.
func (update SessionProfilePickUpdate) IsZero() bool {
	return update.Pick == nil && !update.Clear
}

// MarshalJSON writes null to clear the saved pick, or the pick to save.
func (update SessionProfilePickUpdate) MarshalJSON() ([]byte, error) {
	switch {
	case update.Pick != nil && update.Clear:
		return nil, errors.New("a session profile pick update can't both save a pick and clear the saved one")
	case update.Clear:
		return []byte("null"), nil
	case update.Pick != nil:
		return json.Marshal(*update.Pick)
	default:
		return nil, errors.New("a session profile pick update that keeps the saved pick has nothing to send; mark its field omitzero")
	}
}
