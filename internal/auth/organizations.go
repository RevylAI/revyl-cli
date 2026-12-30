package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/orgchoice"
	"github.com/revyl/cli/internal/ui"
)

// ErrServerCannotChooseOrganization reports a backend that predates choosing
// an organization per request.
var ErrServerCannotChooseOrganization = errors.New("this Revyl server is too old to list or choose organizations. " + orgchoice.ClearHint)

// NoLoginForOrganizationError reports that every saved login works only in
// other organizations.
type NoLoginForOrganizationError struct {
	Organization orgchoice.Organization
}

func (e *NoLoginForOrganizationError) Error() string {
	return fmt.Sprintf("no saved login works in %s; run 'revyl auth login --org %s'", e.Organization, e.Organization.ID)
}

// credentialsFile is credentials.json. The active login keeps the top-level
// fields a single login always had, so CLIs that know only those still use it.
type credentialsFile struct {
	Credentials
	OtherLogins          []Credentials           `json:"other_logins,omitempty"`
	SwitchedOrganization *orgchoice.Organization `json:"switched_organization,omitempty"`
	// RequestedOrganization is the organization a sign-in asked for when the
	// person approved another and no earlier choice stands. Commands stop until
	// one is chosen.
	RequestedOrganization string `json:"requested_organization,omitempty"`
}

// OrganizationNotApprovedError reports a sign-in approved for an organization
// other than the one it asked for.
type OrganizationNotApprovedError struct {
	Requested string
	Approved  []orgchoice.Organization
	// IsPreviousKept means the organization in use before still is, and InUse
	// names it.
	IsPreviousKept bool
	InUse          orgchoice.Organization
}

func (e *OrganizationNotApprovedError) Error() string {
	names, switches := make([]string, len(e.Approved)), []string{}
	for index, organization := range e.Approved {
		names[index] = organization.String()
		if !e.IsPreviousKept || organization.ID != e.InUse.ID {
			switches = append(switches, "revyl org switch "+organization.Reference(e.Approved))
		}
	}
	consequence := "Nothing runs until you choose one."
	if e.IsPreviousKept {
		consequence = "The login was saved, and commands still run in " + e.InUse.String() + "."
	}
	message := fmt.Sprintf("the sign-in asked for %q, but the login you approved works in %s. %s", e.Requested, strings.Join(names, ", "), consequence)
	if len(switches) > 0 {
		message += "\nTo use it: " + strings.Join(switches, ", or ")
	}
	return message + fmt.Sprintf("\nTo sign in to the one you asked for: revyl auth login --org '%s', and choose it on the approval page", strings.ReplaceAll(e.Requested, "'", `'\''`))
}

func (f *credentialsFile) logins() []Credentials {
	return slices.DeleteFunc(append([]Credentials{f.Credentials}, f.OtherLogins...), func(login Credentials) bool { return !login.HasValidAuth() })
}

func (f *credentialsFile) setLogins(logins []Credentials) {
	f.Credentials, f.OtherLogins = Credentials{}, nil
	if len(logins) > 0 {
		f.Credentials, f.OtherLogins = logins[0], logins[1:]
	}
}

// activate moves login to the top-level fields and keeps the others. Whether
// stored logins win over REVYL_API_KEY is a choice about all of them.
func (f *credentialsFile) activate(login Credentials) {
	login.LocalAuthOverride = login.LocalAuthOverride || f.LocalAuthOverride
	others := slices.DeleteFunc(f.logins(), login.isSameCredential)
	for index := range others {
		others[index].LocalAuthOverride = false
	}
	f.setLogins(append([]Credentials{login}, others...))
}

// loginFor returns the login that works in organizationID, or nil: one pinned
// to it, else one pinned to none, which names the organization per request.
func (f *credentialsFile) loginFor(organizationID string) *Credentials {
	logins := f.logins()
	for _, pin := range []string{organizationID, ""} {
		for index := range logins {
			if strings.EqualFold(logins[index].pinnedOrganizationID(), pin) {
				logins[index].LocalAuthOverride = f.LocalAuthOverride
				return &logins[index]
			}
		}
	}
	return nil
}

func (c Credentials) pinnedOrganizationID() string {
	if c.OrganizationPinned {
		return c.OrgID
	}
	return ""
}

func (c Credentials) organization() orgchoice.Organization {
	return orgchoice.Organization{ID: c.OrgID, Name: c.OrgName}
}

// IssuedBy is the backend origin that issued this login: production when the
// login predates recording it.
func (c Credentials) IssuedBy() string {
	if c.Origin == "" {
		return config.ProdBackendURL
	}
	return c.Origin
}

func (c Credentials) isSameCredential(other Credentials) bool {
	return (c.APIKey != "" && c.APIKey == other.APIKey) || (c.AccessToken != "" && c.AccessToken == other.AccessToken)
}

// replaces reports whether signing in as c leaves old without a use. It
// mirrors the keys the backend revokes for this install when it creates c.
func (c Credentials) replaces(old Credentials) bool {
	oldPin := old.pinnedOrganizationID()
	return c.isSameCredential(old) || (c.UserID == old.UserID && (oldPin == c.pinnedOrganizationID() || oldPin == c.OrgID))
}

// chosenFileCredentials returns the stored login that works in the
// organization chosen for this process, or the active one when none is.
func (m *Manager) chosenFileCredentials() (*Credentials, error) {
	organization, isChosen := orgchoice.Chosen()
	if !isChosen {
		return m.GetFileCredentials()
	}
	file, err := m.readCredentialsFile()
	if err != nil || file == nil || len(file.logins()) == 0 {
		return nil, err
	}
	login := file.loginFor(organization.ID)
	if login == nil {
		return nil, &NoLoginForOrganizationError{Organization: organization}
	}
	return login, nil
}

// StoredOrganizations returns the organization recorded for each usable
// stored login, the active login first.
func (m *Manager) StoredOrganizations() []orgchoice.Organization {
	file, err := m.readCredentialsFile()
	if err != nil || file == nil {
		return nil
	}
	organizations := []orgchoice.Organization{}
	for _, login := range file.logins() {
		organizations = append(organizations, login.organization())
	}
	return organizations
}

// ChooseOrganization makes this process act in organization. It fails when
// every stored login that would be used works only in other organizations; the
// choice still stands then, so no request goes out for another one.
func (m *Manager) ChooseOrganization(organization orgchoice.Organization) error {
	orgchoice.Choose(organization)
	resolution, err := m.ResolveCredentials()
	orgchoice.SetEnvironmentKey(resolution.Source.IsEnvironmentKey())
	var noLogin *NoLoginForOrganizationError
	if errors.As(err, &noLogin) {
		return noLogin
	}
	return nil
}

// ChooseDefaultOrganization applies REVYL_ORG_ID, else for a stored login the
// organization `revyl org switch` saved. With neither it changes nothing.
func (m *Manager) ChooseDefaultOrganization() error {
	if value := strings.TrimSpace(os.Getenv(orgchoice.EnvironmentVariable)); value != "" {
		id, ok := OrganizationID(value)
		if !ok {
			return fmt.Errorf("%s must be an organization's ID, as 'revyl org list' shows it; got %q", orgchoice.EnvironmentVariable, value)
		}
		return m.ChooseOrganizationID(id)
	}
	if resolution, _ := m.ResolveCredentials(); resolution.Source.IsEnvironmentKey() {
		orgchoice.SetEnvironmentKey(true)
		return nil
	}
	if organization := m.SwitchedOrganization(); organization != nil {
		return m.ChooseOrganization(*organization)
	}
	file, err := m.readCredentialsFile()
	if err != nil || file == nil || !file.Credentials.HasValidAuth() {
		return nil
	}
	if file.RequestedOrganization != "" {
		return &OrganizationNotApprovedError{Requested: file.RequestedOrganization, Approved: []orgchoice.Organization{file.Credentials.organization()}}
	}
	orgchoice.SetLoginOrganization(file.Credentials.organization())
	return nil
}

// ClearSwitchedOrganization forgets the organization `revyl org switch` saved
// and returns the one the active login records, or nil when it records none.
func (m *Manager) ClearSwitchedOrganization() (*orgchoice.Organization, error) {
	file, err := m.readCredentialsFile()
	if err != nil || file == nil {
		return nil, err
	}
	if file.SwitchedOrganization != nil {
		file.SwitchedOrganization = nil
		if err := m.writeCredentialsFile(file); err != nil {
			return nil, err
		}
	}
	if organization := file.Credentials.organization(); organization.ID != "" && file.Credentials.HasValidAuth() {
		return &organization, nil
	}
	return nil, nil
}

// ChooseOrganizationID chooses an organization by ID, without asking the server.
func (m *Manager) ChooseOrganizationID(id string) error {
	return m.ChooseOrganization(m.nameOrganization(id))
}

func (m *Manager) nameOrganization(id string) orgchoice.Organization {
	known := m.StoredOrganizations()
	if switched := m.SwitchedOrganization(); switched != nil {
		known = append(known, *switched)
	}
	for _, organization := range known {
		if organization.Name != "" && strings.EqualFold(organization.ID, id) {
			return orgchoice.Organization{ID: id, Name: organization.Name}
		}
	}
	return orgchoice.Organization{ID: id}
}

// SwitchedOrganization returns the organization `revyl org switch` saved, or nil.
func (m *Manager) SwitchedOrganization() *orgchoice.Organization {
	file, err := m.readCredentialsFile()
	if err != nil || file == nil {
		return nil
	}
	return file.SwitchedOrganization
}

// SwitchOrganization saves organization as the one later commands act in, and
// makes the stored login that works in it the active one.
func (m *Manager) SwitchOrganization(organization orgchoice.Organization) error {
	if err := m.ChooseOrganization(organization); err != nil {
		return err
	}
	file, err := m.readCredentialsFile()
	if err != nil {
		return err
	}
	if file == nil {
		file = &credentialsFile{}
	}
	if login := file.loginFor(organization.ID); login != nil {
		file.activate(*login)
	}
	file.SwitchedOrganization = &organization
	file.RequestedOrganization = ""
	return m.writeCredentialsFile(file)
}

// OrganizationID returns value as a canonical organization ID when it is one.
func OrganizationID(value string) (string, bool) {
	id, err := uuid.Parse(value)
	if err != nil || len(value) != len(id.String()) {
		return "", false
	}
	return id.String(), true
}

// OrganizationAccess is one organization this machine's credentials work in.
type OrganizationAccess struct {
	orgchoice.Organization
	Role string
	// IsActing marks the organization requests act in when none is chosen.
	IsActing bool
}

// OrganizationList is every organization this machine's credentials work in.
type OrganizationList struct {
	Organizations []OrganizationAccess
	// IsPinned means the credential in use works in one organization only.
	IsPinned bool
	// IsEnvironmentKey means the credential in use doesn't follow `revyl org switch`.
	IsEnvironmentKey bool
	// IsChoiceNeeded means the last sign-in was approved for an organization
	// other than the one it asked for, so none is in use.
	IsChoiceNeeded bool
}

// ListOrganizations merges the organizations the backend lists for the
// credential in use with those of the other stored logins. Call it before an
// organization is chosen. REVYL_API_KEY is listed alone, since no stored login
// is used while it is set.
func (m *Manager) ListOrganizations(ctx context.Context, devMode bool) (*OrganizationList, error) {
	resolution, err := m.ResolveCredentials()
	if err != nil {
		return nil, err
	}
	if resolution.Credentials == nil || !resolution.Credentials.HasValidAuth() {
		return &OrganizationList{}, nil
	}
	list := &OrganizationList{IsEnvironmentKey: resolution.Source.IsEnvironmentKey()}
	add := func(access OrganizationAccess) {
		if !slices.ContainsFunc(list.Organizations, func(known OrganizationAccess) bool { return strings.EqualFold(known.ID, access.ID) }) {
			list.Organizations = append(list.Organizations, access)
		}
	}
	own, activeErr := listOwnOrganizations(ctx, *resolution.Credentials, devMode)
	if activeErr != nil && !(isRejectedLogin(activeErr) && resolution.Source == CredentialSourceStoredLogin && len(m.StoredOrganizations()) > 1) {
		return nil, activeErr
	}
	if activeErr != nil {
		warnRejectedLogin(*resolution.Credentials)
	} else {
		list.IsPinned = own.OrganizationPinned
		for _, organization := range own.Organizations {
			add(organizationAccess(organization, organization.Acting))
		}
	}
	if resolution.Source != CredentialSourceStoredLogin {
		return list, nil
	}
	file, err := m.readCredentialsFile()
	if err != nil || file == nil {
		return list, err
	}
	list.IsChoiceNeeded = file.RequestedOrganization != ""
	origin, err := config.BackendOrigin(config.GetBackendURL(devMode))
	if err != nil {
		return nil, err
	}
	for _, login := range file.logins() {
		switch {
		case login.isSameCredential(*resolution.Credentials):
		case login.OrganizationPinned:
			add(OrganizationAccess{Organization: login.organization()})
		case login.IssuedBy() != origin:
		default:
			own, err := listOwnOrganizations(ctx, login, devMode)
			if err != nil {
				ui.PrintWarning("Could not list the organizations of the saved login for %s: %v", login.GetDisplayName(), err)
				continue
			}
			for _, organization := range own.Organizations {
				add(organizationAccess(organization, false))
			}
		}
	}
	if len(list.Organizations) == 0 && activeErr != nil {
		return nil, activeErr
	}
	return list, nil
}

// CheckOtherLogins asks the server about each listed login that works in one
// organization and isn't in use: it fills in the person's role there, and warns
// about and removes a login the server rejects.
func (m *Manager) CheckOtherLogins(ctx context.Context, devMode bool, list *OrganizationList) error {
	file, err := m.readCredentialsFile()
	if err != nil || file == nil || list.IsEnvironmentKey {
		return err
	}
	origin, err := config.BackendOrigin(config.GetBackendURL(devMode))
	if err != nil {
		return err
	}
	for _, login := range file.OtherLogins {
		index := slices.IndexFunc(list.Organizations, func(access OrganizationAccess) bool {
			return access.Role == "" && strings.EqualFold(access.ID, login.pinnedOrganizationID())
		})
		if index < 0 || !login.HasValidAuth() || login.IssuedBy() != origin {
			continue
		}
		own, err := listOwnOrganizations(ctx, login, devMode)
		switch {
		case isRejectedLogin(err):
			warnRejectedLogin(login)
			list.Organizations = slices.Delete(list.Organizations, index, index+1)
		case err != nil:
			ui.PrintWarning("Could not check the saved login for %s: %v", login.organization(), err)
		case len(own.Organizations) == 1:
			list.Organizations[index].Role = organizationAccess(own.Organizations[0], false).Role
		}
	}
	return nil
}

func isRejectedLogin(err error) bool {
	var apiErr *api.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized
}

func warnRejectedLogin(login Credentials) {
	organization := login.organization()
	if organization.ID == "" {
		ui.PrintWarning("The saved login in use no longer works. Your other logins still do: choose one with 'revyl org switch <name>'")
		return
	}
	reference := organization.Reference(nil)
	ui.PrintWarning("The saved login for %s no longer works. Sign in to it again with 'revyl auth login --org %s', or forget it with 'revyl auth logout --org %s'", organization, reference, reference)
}

// HasWorkingLogin asks the server whether the stored login for organization is
// still accepted.
func (m *Manager) HasWorkingLogin(ctx context.Context, devMode bool, organization orgchoice.Organization) (bool, error) {
	file, err := m.readCredentialsFile()
	if err != nil || file == nil {
		return false, err
	}
	login := file.loginFor(organization.ID)
	if login == nil {
		return false, nil
	}
	_, err = api.NewClientWithDevMode(login.token(), devMode).ValidateAPIKey(ctx)
	var apiErr *api.APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
		return false, nil
	}
	return err == nil, err
}

func organizationAccess(organization api.OwnOrganization, isActing bool) OrganizationAccess {
	access := OrganizationAccess{
		Organization: orgchoice.Organization{ID: organization.Id.String(), Name: organization.Name},
		IsActing:     isActing,
	}
	if organization.Role != nil {
		access.Role = *organization.Role
	}
	return access
}

func (c Credentials) token() string {
	if c.AccessToken != "" && !c.IsExpired() {
		return c.AccessToken
	}
	return c.APIKey
}

func listOwnOrganizations(ctx context.Context, login Credentials, devMode bool) (*api.OwnOrganizationsResponse, error) {
	own, err := api.NewClientWithDevMode(login.token(), devMode).ListOwnOrganizations(ctx)
	var apiErr *api.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return nil, ErrServerCannotChooseOrganization
	}
	if apiErr != nil && apiErr.StatusCode == http.StatusForbidden && !apiErr.IsOrganizationRefusal() {
		return ownOrganizationOfKey(ctx, login, devMode, err)
	}
	return own, err
}

// ownOrganizationOfKey reads the one organization an organization's own key
// works in, since such a key may not list a person's organizations.
func ownOrganizationOfKey(ctx context.Context, login Credentials, devMode bool, listErr error) (*api.OwnOrganizationsResponse, error) {
	identity, err := api.NewClientWithDevMode(login.token(), devMode).ValidateAPIKey(ctx)
	if err != nil {
		return nil, listErr
	}
	id, err := uuid.Parse(identity.OrgID)
	if err != nil {
		return nil, listErr
	}
	return &api.OwnOrganizationsResponse{
		OrganizationPinned: true,
		Organizations:      []api.OwnOrganization{{Id: id, Name: identity.OrgName, Acting: true}},
	}, nil
}

// All returns the organizations alone, in list order.
func (l *OrganizationList) All() []orgchoice.Organization {
	organizations := make([]orgchoice.Organization, len(l.Organizations))
	for index, access := range l.Organizations {
		organizations[index] = access.Organization
	}
	return organizations
}

// Find returns the organization reference names, by ID or by case-insensitive
// name, or nil. A name several organizations share is an error listing them.
func (l *OrganizationList) Find(reference string) (*orgchoice.Organization, error) {
	reference = strings.TrimSpace(reference)
	matches := []orgchoice.Organization{}
	for _, access := range l.Organizations {
		if strings.EqualFold(access.ID, reference) {
			return &access.Organization, nil
		}
		if strings.EqualFold(access.Name, reference) {
			matches = append(matches, access.Organization)
		}
	}
	if len(matches) > 1 {
		ids := make([]string, len(matches))
		for index, organization := range matches {
			ids[index] = organization.ID
		}
		return nil, fmt.Errorf("%d of your organizations are named %q; use an ID instead: %s", len(matches), reference, strings.Join(ids, ", "))
	}
	if len(matches) == 0 {
		return nil, nil
	}
	return &matches[0], nil
}

// StoredLogins is a copy of the stored logins, taken before an additional
// sign-in so FinishOrganizationLogin can keep them.
type StoredLogins struct{ file *credentialsFile }

func (m *Manager) CopyStoredLogins() (StoredLogins, error) {
	file, err := m.readCredentialsFile()
	return StoredLogins{file: file}, err
}

// FinishOrganizationLogin puts the logins stored before a sign-in for the
// organization reference names back beside the new one. The new login becomes
// active only when it works in that organization; otherwise the previous one
// stays active and the error says which organization was approved.
func (m *Manager) FinishOrganizationLogin(ctx context.Context, devMode bool, previous StoredLogins, reference string) (*orgchoice.Organization, error) {
	file, err := m.readCredentialsFile()
	if err != nil {
		return nil, err
	}
	if file == nil {
		return nil, errors.New("the new login was not saved")
	}
	login := file.Credentials
	approved := &OrganizationList{Organizations: []OrganizationAccess{{Organization: login.organization()}}}
	var listErr error
	if !login.OrganizationPinned {
		own, err := listOwnOrganizations(ctx, login, devMode)
		if err != nil {
			listErr = fmt.Errorf("the login was saved, but its organizations could not be read: %w", err)
			own = &api.OwnOrganizationsResponse{}
		}
		approved.Organizations = nil
		for _, organization := range own.Organizations {
			approved.Organizations = append(approved.Organizations, organizationAccess(organization, false))
		}
	}
	organization, findErr := approved.Find(reference)
	isInUseKept := false

	if previous.file != nil {
		restored := *previous.file
		kept := slices.DeleteFunc(restored.logins(), login.replaces)
		isPreviousKept := len(kept) > 0 && kept[0].isSameCredential(previous.file.Credentials)
		restored.setLogins(kept)
		if organization == nil && isPreviousKept {
			restored.OtherLogins = append(restored.OtherLogins, login)
			restored.OtherLogins[len(restored.OtherLogins)-1].LocalAuthOverride = false
			isInUseKept = previous.file.RequestedOrganization == "" || restored.SwitchedOrganization != nil
		} else {
			restored.activate(login)
			if switched := restored.SwitchedOrganization; switched != nil {
				isInUseKept = restored.loginFor(switched.ID) != nil
			} else {
				isInUseKept = previous.file.RequestedOrganization == "" && previous.file.Credentials.HasValidAuth() && previous.file.Credentials.OrgID == login.OrgID
			}
		}
		file = &restored
	}
	file.RequestedOrganization = ""
	if organization != nil {
		file.SwitchedOrganization = organization
	} else if !isInUseKept {
		file.SwitchedOrganization = nil
		file.RequestedOrganization = reference
	}
	if err := m.writeCredentialsFile(file); err != nil {
		return nil, err
	}
	if listErr != nil {
		return nil, listErr
	}
	if findErr != nil {
		return nil, findErr
	}
	if organization == nil {
		inUse := file.Credentials.organization()
		if file.SwitchedOrganization != nil {
			inUse = *file.SwitchedOrganization
		}
		return nil, &OrganizationNotApprovedError{Requested: reference, Approved: approved.All(), IsPreviousKept: isInUseKept, InUse: inUse}
	}
	return organization, nil
}

// LogOutOrganization revokes and removes only the stored login for the
// organization reference names, by ID or name.
func (m *Manager) LogOutOrganization(reference string) error {
	file, err := m.readCredentialsFile()
	if err != nil {
		return err
	}
	var logins []Credentials
	if file != nil {
		logins = file.logins()
	}
	stored := &OrganizationList{}
	for _, login := range logins {
		stored.Organizations = append(stored.Organizations, OrganizationAccess{Organization: login.organization()})
	}
	organization, err := stored.Find(reference)
	if err != nil {
		return err
	}
	if organization == nil && slices.ContainsFunc(logins, func(login Credentials) bool { return !login.OrganizationPinned }) {
		return fmt.Errorf("no saved login is for %q alone. A saved login that works in several organizations can only be removed whole, with 'revyl auth logout'", reference)
	}
	if organization == nil {
		return fmt.Errorf("no saved login is for organization %q; run 'revyl org list' to see yours, or 'revyl auth logout' to remove every login", reference)
	}
	index := slices.IndexFunc(logins, func(login Credentials) bool {
		return login.OrgID == organization.ID && login.OrganizationPinned
	})
	if index < 0 {
		index = slices.IndexFunc(logins, func(login Credentials) bool { return login.OrgID == organization.ID })
	}
	removed := logins[index]
	override := file.LocalAuthOverride
	file.setLogins(slices.Delete(logins, index, index+1))
	if len(file.logins()) == 0 {
		if err := m.ClearCredentials(); err != nil {
			return err
		}
	} else {
		file.LocalAuthOverride = override
		if switched := file.SwitchedOrganization; switched != nil && (switched.ID == organization.ID || file.loginFor(switched.ID) == nil) {
			file.SwitchedOrganization = nil
		}
		if err := m.writeCredentialsFile(file); err != nil {
			return err
		}
	}
	revokeLogin(removed)
	ui.PrintSuccess("Removed the saved login for %s", organization)
	if active := file.Credentials; active.HasValidAuth() {
		ui.PrintInfo("Now using the login for %s", describeLogin(active))
	}
	warnEnvironmentKeyRemains()
	return nil
}

func describeLogin(login Credentials) string {
	if login.OrgID == "" {
		return login.GetDisplayName()
	}
	return login.organization().String()
}

// revokeLogin asks the backend that issued the login to revoke its key. Another
// one would refuse the key as unknown, which looks like it was revoked already.
func revokeLogin(login Credentials) {
	if !IsInteractiveLoginAuthMethod(login.AuthMethod) || login.APIKeyID == "" || login.APIKey == "" {
		return
	}
	client := api.NewClientWithBaseURL(login.APIKey, login.IssuedBy())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	err := client.RevokeCLIAPIKey(ctx, login.APIKeyID)
	var apiErr *api.APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusNotFound) {
		return
	}
	if err != nil {
		ui.PrintWarning("Could not revoke browser auth key remotely: %v", err)
	}
}

func warnEnvironmentKeyRemains() {
	if apiKey := EnvironmentAPIKeyValue(); apiKey != "" && !IsUnresolvedAPIKeyEnvironmentValue(apiKey) {
		ui.PrintWarning("REVYL_API_KEY env var is still set — it will continue to authenticate.")
		ui.PrintInfo("To fully log out: unset REVYL_API_KEY")
	}
}
