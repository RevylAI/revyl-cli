// Package orgchoice carries the organization a person chose for this process
// to every authenticated Revyl request, and refuses answers from any other.
package orgchoice

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
)

const (
	// Header names the organization on a request, and on a response the one the
	// request acted in.
	Header = "X-Revyl-Organization-Id"
	// EnvironmentVariable chooses an organization by ID.
	EnvironmentVariable = "REVYL_ORG_ID"

	whoAmIPath = "/api/v1/entity/users/get_user_uuid"
)

// publicPaths answer anyone, so their responses name no organization.
var publicPaths = []string{
	"/api/v1/backend-capabilities",
	"/api/v1/execution/billing/public-plans",
	"/health_check",
}

// ClearHint is how to go on with a server too old to choose an organization.
const ClearHint = "To work without choosing one, run 'revyl org switch --clear' and leave out --org and " + EnvironmentVariable + "."

// IsRefusedByOldServer reports whether code is how a server from before
// requests could name an organization refuses one that does.
func IsRefusedByOldServer(code string) bool {
	return code == "api_key_organization_mismatch" || code == "organization_header_not_allowed"
}

// Organization is one organization, with its display name when known.
type Organization struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

func (o Organization) String() string {
	if o.Name == "" {
		return o.ID
	}
	return fmt.Sprintf("%s (%s)", o.Name, o.ID)
}

// DisplayName is the organization's name, or its ID when the name is unknown.
func (o Organization) DisplayName() string {
	if o.Name == "" {
		return o.ID
	}
	return o.Name
}

// Reference returns the shortest shell-ready argument naming this organization
// alone among organizations: its name, or its ID when another shares the name
// or a shell could rewrite it.
func (o Organization) Reference(organizations []Organization) string {
	sharesName := func(other Organization) bool {
		return !strings.EqualFold(other.ID, o.ID) && strings.EqualFold(other.Name, o.Name)
	}
	isSafeWhenQuoted := strings.IndexFunc(o.Name, func(character rune) bool {
		return !unicode.IsLetter(character) && !unicode.IsDigit(character) && !strings.ContainsRune(" .,&'()+-_/", character)
	}) == -1
	if o.Name == "" || strings.HasPrefix(o.Name, "-") || !isSafeWhenQuoted || slices.ContainsFunc(organizations, sharesName) {
		return o.ID
	}
	if strings.ContainsAny(o.Name, " &'()") {
		return `"` + o.Name + `"`
	}
	return o.Name
}

// EnvironmentKeyChoice is how a command with an API key from the environment
// names this organization alone among organizations.
func (o Organization) EnvironmentKeyChoice(organizations []Organization) string {
	return "--org " + o.Reference(organizations) + "  or  " + EnvironmentVariable + "=" + o.ID
}

// MismatchError reports an answer that was discarded because it did not come
// from the chosen organization.
type MismatchError struct {
	Wanted Organization
	// ActedIn is empty when the server named no organization.
	ActedIn string
}

func (e *MismatchError) Error() string {
	if e.ActedIn == "" {
		return fmt.Sprintf("this Revyl server is too old to choose an organization: it didn't confirm acting in %s, so the CLI stopped and used nothing it returned. %s", e.Wanted, ClearHint)
	}
	return fmt.Sprintf("Revyl acted in organization %s instead of %s, so the CLI stopped and used nothing it returned", e.ActedIn, e.Wanted)
}

var (
	chosen         atomic.Pointer[Organization]
	loginOwn       atomic.Pointer[Organization]
	savedLogins    atomic.Pointer[[]Organization]
	environmentKey atomic.Bool
	keyLimit       atomic.Pointer[func() (Organization, bool)]
	writeAnnouncer atomic.Pointer[func(Organization)]
	writeAnnounced atomic.Bool

	confirmMu sync.Mutex
	confirmed struct{ backendURL, organizationID string }
)

// Choose makes every later authenticated request name organization.
func Choose(organization Organization) { chosen.Store(&organization) }

// Forget undoes Choose, for a sign-in that picks its own organization.
func Forget() { chosen.Store(nil) }

// Chosen returns the organization chosen for this process, if any.
func Chosen() (Organization, bool) {
	if organization := chosen.Load(); organization != nil {
		return *organization, true
	}
	return Organization{}, false
}

// SetLoginOrganization records the organization the stored login in use acts in
// when none is chosen.
func SetLoginOrganization(organization Organization) { loginOwn.Store(&organization) }

// InUse returns the organization commands act in, as far as this machine
// knows without asking the server.
func InUse() (Organization, bool) {
	if organization, isChosen := Chosen(); isChosen {
		return organization, true
	}
	if organization := loginOwn.Load(); organization != nil && organization.ID != "" {
		return *organization, true
	}
	return Organization{}, false
}

// SetSavedLogins records the organization of each saved login.
func SetSavedLogins(organizations []Organization) { savedLogins.Store(&organizations) }

// SavedLogins returns what SetSavedLogins recorded.
func SavedLogins() []Organization {
	if organizations := savedLogins.Load(); organizations != nil {
		return *organizations
	}
	return nil
}

// SetEnvironmentKeyLimit registers how to ask the server for the one
// organization the API key from the environment works in, if it has one.
func SetEnvironmentKeyLimit(read func() (Organization, bool)) { keyLimit.Store(&read) }

// EnvironmentKeyLimit returns the one organization the API key from the
// environment works in, or false when it isn't limited to one or can't be read.
func EnvironmentKeyLimit() (Organization, bool) {
	if read := keyLimit.Load(); read != nil && IsEnvironmentKey() {
		return (*read)()
	}
	return Organization{}, false
}

// SetEnvironmentKey records whether this process signs its requests with an API
// key from its environment, which follows --org and EnvironmentVariable but not
// `revyl org switch`.
func SetEnvironmentKey(isEnvironmentKey bool) { environmentKey.Store(isEnvironmentKey) }

// IsEnvironmentKey reports what SetEnvironmentKey recorded.
func IsEnvironmentKey() bool { return environmentKey.Load() }

// AnnounceFirstWrite registers the function told, once, which organization the
// first request that changes something acts in. Its argument is empty when the
// server didn't say.
func AnnounceFirstWrite(announce func(Organization)) { writeAnnouncer.Store(&announce) }

func announceWrite(organization Organization) {
	if announce := writeAnnouncer.Load(); announce != nil && writeAnnounced.CompareAndSwap(false, true) {
		(*announce)(organization)
	}
}

// Transport wraps base for a client that talks to the backend at backendURL.
// Only requests to that backend that carry a credential name the organization,
// so presigned storage links and other hosts never receive it.
func Transport(base http.RoundTripper, backendURL string) http.RoundTripper {
	backend, err := url.Parse(backendURL)
	if err != nil {
		backend = &url.URL{}
	}
	return transport{base: base, backend: backend}
}

type transport struct {
	base    http.RoundTripper
	backend *url.URL
}

func (t transport) send(request *http.Request) (*http.Response, error) {
	if t.base == nil {
		return http.DefaultTransport.RoundTrip(request)
	}
	return t.base.RoundTrip(request)
}

func (t transport) RoundTrip(request *http.Request) (*http.Response, error) {
	path := strings.TrimPrefix(request.URL.Path, strings.TrimSuffix(t.backend.Path, "/"))
	if request.Header.Get("Authorization") == "" || request.URL.Scheme != t.backend.Scheme ||
		request.URL.Host != t.backend.Host || slices.Contains(publicPaths, path) {
		return t.send(request)
	}
	isWrite := request.Method != http.MethodGet && request.Method != http.MethodHead &&
		request.Method != http.MethodOptions && !strings.Contains(path, "/telemetry/")

	organization, isChosen := Chosen()
	if !isChosen {
		response, err := t.send(request)
		if isWrite && err == nil && response.StatusCode < http.StatusBadRequest {
			announceWrite(Organization{ID: response.Header.Get(Header)})
		}
		return response, err
	}

	if isWrite {
		if refusal, err := t.confirmBeforeWrite(request, organization); refusal != nil || err != nil {
			if request.Body != nil {
				_ = request.Body.Close()
			}
			return refusal, err
		}
	}
	return t.sendNaming(request, organization)
}

func (t transport) sendNaming(request *http.Request, organization Organization) (*http.Response, error) {
	named := request.Clone(request.Context())
	named.Header.Set(Header, organization.ID)
	response, err := t.send(named)
	if err != nil || response.StatusCode >= http.StatusBadRequest {
		return response, err
	}
	if actedIn := response.Header.Get(Header); !strings.EqualFold(actedIn, organization.ID) {
		_ = response.Body.Close()
		return nil, &MismatchError{Wanted: organization, ActedIn: actedIn}
	}
	return response, nil
}

// confirmBeforeWrite asks the server, once per process, who the credential
// acts as. A server that ignores the header would otherwise change another
// organization before its answer showed that. A refusal is returned as the
// write's own response, since the write was never sent.
func (t transport) confirmBeforeWrite(request *http.Request, organization Organization) (*http.Response, error) {
	confirmMu.Lock()
	defer confirmMu.Unlock()
	if confirmed.backendURL == t.backend.String() && confirmed.organizationID == organization.ID {
		return nil, nil
	}
	whoAmI, err := http.NewRequestWithContext(request.Context(), http.MethodGet, t.backend.JoinPath(whoAmIPath).String(), nil)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"Authorization", "User-Agent", "X-Revyl-Client"} {
		whoAmI.Header[name] = request.Header.Values(name)
	}
	response, err := t.sendNaming(whoAmI, organization)
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= http.StatusBadRequest {
		return response, nil
	}
	defer response.Body.Close()
	if organization.Name == "" {
		var identity struct {
			OrganizationName string `json:"org_name"`
		}
		_ = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&identity)
		organization.Name = identity.OrganizationName
	}
	confirmed.backendURL, confirmed.organizationID = t.backend.String(), organization.ID
	announceWrite(organization)
	return nil, nil
}
