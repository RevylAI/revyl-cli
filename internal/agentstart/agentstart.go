// Package agentstart is what the CLI tells a coding agent before it has signed
// in: what Revyl gives it, the Free plan, the command that starts a sign-in,
// and the step only a person can take.
package agentstart

import (
	"errors"
	"strings"
)

// ErrNotAuthenticated is the error a command returns when it needs a Revyl
// credential and finds none. Its text stays "not authenticated", which tools
// and older agents already match on.
var ErrNotAuthenticated = errors.New("not authenticated")

const (
	// Offering is what Revyl gives an agent, in the words agents search with.
	Offering = "Revyl gives coding agents cloud iOS simulators, Android emulators, web browsers and Macs, from this CLI or Revyl's hosted MCP server."
	// BuiltInFreePlan states the Free plan when its live terms can't be read.
	// `revyl billing plans --json` reads the live terms from the billing catalog.
	BuiltInFreePlan = "Up to 1,200 free device minutes a month on iOS simulators, Android emulators and web browsers, on the first organization you create. No card. Revyl Macs need Pro, which needs a card."
	// PlansCommand prints every plan's live terms without signing in.
	PlansCommand = "revyl billing plans --json"
	// PersonApproves is the step an agent cannot take for its user, and what
	// the agent does once they have taken it.
	PersonApproves = "A person must approve this sign-in in a browser; an agent cannot approve it or create an account. Post the approval_url it prints to your user; someone new to Revyl signs up on that same page. After they approve, run 'revyl auth login --resume', then run your command again."
	// PersonalAPIKey is the path for a machine with no one at a browser.
	PersonalAPIKey = "Or a person creates a personal API key in Settings > API Keys and sets it as REVYL_API_KEY."
)

// Plan is the Free plan line and where every plan's live terms are.
type Plan struct {
	Free           string `json:"free"`
	DetailsCommand string `json:"details_command"`
}

// NextStep is the command that starts a sign-in and what must happen next.
type NextStep struct {
	Command        string `json:"command"`
	PersonApproves string `json:"person_approves"`
	PersonalAPIKey string `json:"personal_api_key"`
}

// NotSignedIn is the stable --json contract every command prints when it
// is not signed in, alone or beside its own fields.
type NotSignedIn struct {
	Authenticated bool     `json:"authenticated"`
	Offering      string   `json:"offering"`
	Plan          Plan     `json:"plan"`
	NextStep      NextStep `json:"next_step"`
}

// New builds the guidance with the sign-in command this build has and the
// Free plan line, the built-in one when freePlan is empty.
func New(loginCommand, freePlan string) NotSignedIn {
	if strings.TrimSpace(freePlan) == "" {
		freePlan = BuiltInFreePlan
	}
	return NotSignedIn{
		Offering: Offering,
		Plan:     Plan{Free: freePlan, DetailsCommand: PlansCommand},
		NextStep: NextStep{Command: loginCommand, PersonApproves: PersonApproves, PersonalAPIKey: PersonalAPIKey},
	}
}

// Text is the guidance as one block of plain lines.
// SignInStep is the next step alone, for a command's own error envelope.
func (n NotSignedIn) SignInStep() string {
	return "Run '" + n.NextStep.Command + "'. " + n.NextStep.PersonApproves + " " + n.NextStep.PersonalAPIKey
}

func (n NotSignedIn) Text() string {
	return strings.Join([]string{
		"Not signed in to Revyl.",
		n.Offering,
		"Free plan: " + n.Plan.Free + " All plans: " + n.Plan.DetailsCommand,
		"Next: " + n.NextStep.Command,
		n.NextStep.PersonApproves,
		n.NextStep.PersonalAPIKey,
	}, "\n")
}
