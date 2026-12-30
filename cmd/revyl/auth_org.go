package main

import (
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/orgchoice"
	"github.com/revyl/cli/internal/ui"
)

// organizationLogin is a sign-in for one named organization, which keeps the
// logins already stored for others. A nil one is a plain sign-in.
type organizationLogin struct {
	reference string
	// id is empty when reference is a name no saved login could resolve.
	id       string
	previous auth.StoredLogins
}

func (l *organizationLogin) organizationID() string {
	if l == nil {
		return ""
	}
	return l.id
}

// loginOrganizationReference is the organization `revyl auth login` was asked
// to sign in for, from --org or REVYL_ORG_ID.
func loginOrganizationReference(cmd *cobra.Command) (string, error) {
	if reference, isGiven := organizationFlag(cmd); isGiven {
		if reference == "" {
			return "", errors.New("--org needs an organization's name or ID")
		}
		return reference, nil
	}
	return strings.TrimSpace(os.Getenv(orgchoice.EnvironmentVariable)), nil
}

// findLoggedInOrganization returns the organization reference names when a
// saved login already works there, so no sign-in is needed. It refuses a
// server that keeps one login per install, where signing in again would revoke
// the login in use. An API key from the environment is no saved login.
func findLoggedInOrganization(cmd *cobra.Command, manager *auth.Manager, reference string) (*orgchoice.Organization, error) {
	if !isSignedIn() {
		return nil, nil
	}
	list, err := manager.ListOrganizations(cmd.Context(), commandDevMode(cmd))
	var apiErr *api.APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if list.IsEnvironmentKey {
		return nil, nil
	}
	organization, err := list.Find(reference)
	if err != nil || organization == nil {
		return nil, err
	}
	isWorking, err := manager.HasWorkingLogin(cmd.Context(), commandDevMode(cmd), *organization)
	if err != nil {
		return nil, err
	}
	if !isWorking {
		ui.PrintWarning("The saved login for %s no longer works, so sign in to it again", organization)
		return nil, nil
	}
	return organization, nil
}

// checkResumedOrganization refuses --org on a resume that would finish a
// sign-in for a different organization.
func checkResumedOrganization(cmd *cobra.Command, pending string) error {
	reference, isGiven := organizationFlag(cmd)
	if !isGiven || strings.EqualFold(reference, pending) {
		return nil
	}
	waiting := "names no organization"
	if pending != "" {
		waiting = "is for " + strconv.Quote(pending)
	}
	return usageErrorf("the sign-in waiting for approval %s, not for %q. Finish it with 'revyl auth login --resume', without --org", waiting, reference)
}

// checkActiveLoginOfSeveral fails when the login in use no longer works, with
// the ways out that keep the saved logins that do.
func checkActiveLoginOfSeveral(cmd *cobra.Command, manager *auth.Manager) error {
	stored := manager.StoredOrganizations()
	isWorking, err := manager.HasWorkingLogin(cmd.Context(), commandDevMode(cmd), stored[0])
	if err != nil || isWorking {
		return nil
	}
	lines := []string{"the saved login for " + stored[0].String() + " no longer works. Your other logins are kept", "To sign in to it again:  revyl auth login --org " + stored[0].Reference(stored)}
	for _, other := range stored[1:] {
		lines = append(lines, "To work in "+other.String()+":  revyl org switch "+other.Reference(stored))
	}
	return analytics.WithFailureClass(errors.New(strings.Join(lines, "\n")), analytics.FailureClassAuth)
}

func newOrganizationLogin(manager *auth.Manager, reference string) (*organizationLogin, error) {
	previous, err := manager.CopyStoredLogins()
	if err != nil {
		return nil, err
	}
	id, _ := auth.OrganizationID(reference)
	return &organizationLogin{reference: reference, id: id, previous: previous}, nil
}

// finish keeps the logins stored before this sign-in and makes the approved
// organization the one in use. A plain sign-in has nothing to finish.
func (l *organizationLogin) finish(cmd *cobra.Command, manager *auth.Manager) (*orgchoice.Organization, error) {
	if l == nil {
		return nil, nil
	}
	return manager.FinishOrganizationLogin(cmd.Context(), commandDevMode(cmd), l.previous, l.reference)
}

// printOrganizationToApprove tells the person which organization to pick on
// the approval page.
func printOrganizationToApprove(organization *organizationLogin) {
	if organization != nil {
		ui.PrintInfo("  Organization to choose on the page: %s", organization.reference)
	}
}

// printLoginOrganization says which organization the new login acts in, and
// what someone in several organizations can do next.
func printLoginOrganization(manager *auth.Manager, userInfo *api.ValidateAPIKeyResponse, chosen *orgchoice.Organization) {
	isPinned := userInfo.OrganizationPinned != nil && *userInfo.OrganizationPinned
	switch {
	case chosen != nil:
		ui.PrintInfo("Organization: %s", chosen)
		if len(manager.StoredOrganizations()) > 1 {
			ui.PrintDim("Your other logins are kept. See them with: revyl org list")
		}
	case userInfo.OrgID == "" && userInfo.OrganizationPinned != nil:
		ui.PrintInfo("Organization: none chosen yet. See yours with: revyl org list")
	case isPinned && userInfo.OrgName != "":
		ui.PrintInfo("Organization: %s (%s)", userInfo.OrgName, userInfo.OrgID)
		ui.PrintDim("This login works in %s only. Add another organization with: revyl auth login --org <name>", userInfo.OrgName)
	case userInfo.OrgID != "":
		ui.PrintInfo("Organization: %s", userInfo.OrgID)
	}
}
