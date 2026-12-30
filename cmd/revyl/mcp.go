// Package main provides the MCP command for the Revyl CLI.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/mcpproxy"
	"github.com/revyl/cli/internal/orgchoice"
)

const mcpProxyAnalyticsDomain = "mcp_proxy"

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Connect MCP hosts to the Revyl cloud MCP server",
	Long: `Connect MCP hosts to the Revyl cloud MCP server.

Revyl's MCP server runs in the cloud. Add its URL to your MCP host and sign in
with OAuth, or send a personal Revyl API key as an Authorization header. Use
"revyl mcp serve" only for a host that can do neither.

Setup for each host: https://docs.revyl.com/agents/mcp`,
}

// mcpServeCmd relays an MCP host's stdio messages to the cloud MCP server.
var mcpServeCmd = &cobra.Command{
	Use:   "serve",
	Short: "Relay stdio MCP messages to the Revyl cloud MCP server",
	Long: `Relay an MCP host's stdio messages to the Revyl cloud MCP server.

Each JSON-RPC message the host writes to stdin is sent unchanged to the cloud
MCP server, and each response is written to stdout as one line. The tools are
the cloud server's tools; nothing runs locally.

The relay uses REVYL_API_KEY, else the credential saved by "revyl auth login".
If you belong to several organizations, set REVYL_ORG_ID in the host's entry to
choose the one its tools act in. Without it, a saved login follows
"revyl org switch"; REVYL_API_KEY doesn't.
It never starts a browser sign-in. When it starts, it writes one line to
stderr naming the backend and where the credential came from, never the
credential itself. With no credential it answers the host's
handshake with an MCP error that names "revyl auth login" and exits with an
error; a rejected credential gets the same kind of MCP error, and the relay
exits with an error once the host closes stdin. When the relay refuses
REVYL_BACKEND_URL for the credential, it sends that backend no analytics.

Hosts that can send a URL with OAuth or an Authorization header should connect
to the cloud server directly instead: https://docs.revyl.com/agents/mcp

The relay sends nothing upstream, and answers the host's handshake with an MCP
error that says why, when REVYL_BACKEND_URL uses http for a host other than
this computer or contains a user name, when the credential saved by "revyl auth
login" was issued by a different backend than the one REVYL_BACKEND_URL names,
or when that credential is a short-lived browser token. REVYL_API_KEY is sent
only to https://backend.revyl.ai and to the backends listed under "backends" in
~/.revyl/trusted-backends.json, for example
{"backends": ["https://backend.example.com"]}. On macOS and Linux that file
must be a regular file and ~/.revyl a directory, neither a symbolic link, and
both must belong to you and be writable by you alone. As with ssh, your home
directory must belong to you or root and every directory above it to root or
you, none writable by group or others (a root-owned sticky directory such as
/tmp excepted). The home directory comes from the system's user database, not
HOME. Windows checks no owner or permissions on the file, so keep your
profile's default permissions.

--tool-profile (or --profile) chooses the cloud toolsets: dev offers core; core
adds devices, builds, runs and tests; full, and no profile, add atlas, agents,
apps, automations, library, org, project, proof and workflows as well. Any
other value is refused. --experimental-computer adds the computers toolset and
--experimental-workspace the workspace toolset; without them neither is
offered. REVYL_PROJECT_DIR is ignored.`,
	Example: `  revyl mcp serve
  REVYL_API_KEY=<key> revyl mcp serve`,
	PreRun: withholdTelemetryFromARefusedBackend,
	RunE:   runMCPServe,
}

func init() {
	mcpCmd.AddCommand(mcpServeCmd)
	flags := mcpServeCmd.Flags()
	for _, name := range []string{"tool-profile", "profile"} {
		flags.String(name, "", "Tool profile: dev, core or full; limits the cloud server's toolsets")
		_ = flags.MarkHidden(name)
	}
	for _, name := range []string{"experimental-workspace", "experimental-computer"} {
		flags.Bool(name, false, "Offer the cloud server's "+strings.TrimPrefix(name, "experimental-")+" tools")
		_ = flags.MarkHidden(name)
	}
}

// withholdTelemetryFromARefusedBackend runs before command analytics start.
// The telemetry helper sends the active credential to REVYL_BACKEND_URL, so a
// backend the relay would not send that credential to gets no analytics.
func withholdTelemetryFromARefusedBackend(cmd *cobra.Command, _ []string) {
	if mcpProxyCredentialRefusal(cmd) != "" {
		cmd.SetContext(analytics.ContextWithTelemetryWithheld(cmd.Context()))
	}
}

// mcpProxyCredentialRefusal says why the backend may not receive a credential
// this process would send it, or returns "" when it may receive each.
func mcpProxyCredentialRefusal(cmd *cobra.Command) string {
	credential, err := resolveMCPProxyCredential(auth.NewManager())
	if err != nil {
		return fmt.Sprintf("Could not read the saved Revyl credential: %v.", err)
	}
	backendURL := config.GetBackendURL(commandDevMode(cmd))
	refusal := mcpProxyDestinationRefusal(backendURL, credential, readMCPProxyTrustedBackendsOfThisAccount)
	if refusal == "" && credential.skippedStoredLogin != nil {
		refusal = mcpProxyDestinationRefusal(backendURL, *credential.skippedStoredLogin, readMCPProxyTrustedBackendsOfThisAccount)
	}
	return refusal
}

func runMCPServe(cmd *cobra.Command, args []string) error {
	credential, credentialErr := resolveMCPProxyCredential(auth.NewManager())
	if credential.skippedStoredLogin != nil && os.Getenv(orgchoice.EnvironmentVariable) == "" {
		orgchoice.Forget()
	}
	if organizationChoiceError != nil {
		credential.organization = orgchoice.Organization{}
	}
	backendURL := config.GetBackendURL(commandDevMode(cmd))
	fmt.Fprintln(os.Stderr, mcpProxyStartupLine(backendURL, credential))
	endpoint, refusal := mcpProxyTarget(mcpProxyToolsFromFlags(cmd), backendURL, credential, readMCPProxyTrustedBackendsOfThisAccount)
	if credentialErr != nil {
		endpoint, refusal = "", fmt.Sprintf("Could not read the saved Revyl credential: %v. Run `revyl auth login`, or set REVYL_API_KEY.", credentialErr)
	}
	if organizationChoiceError != nil && (refusal == "" || credentialErr != nil) {
		endpoint, refusal = "", fmt.Sprintf("Could not choose the organization: %v. Then restart this MCP server.", organizationChoiceError)
	}
	if refusal != "" {
		fmt.Fprintln(os.Stderr, "revyl mcp serve: "+refusal)
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	outcome, err := mcpproxy.Run(ctx, mcpproxy.Config{
		Endpoint:  endpoint,
		Token:     credential.token,
		Refusal:   refusal,
		UserAgent: "revyl-cli/" + version,
		Stdin:     os.Stdin,
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
	})
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: mcpProxyAnalyticsDomain, DomainStatus: string(outcome)})
	return err
}

type mcpProxyCredential struct {
	token      string
	shortLived bool
	// origin is the only backend origin a saved credential may be sent to;
	// empty for REVYL_API_KEY, which may also go to a trusted backend.
	origin string
	// organization is the one a saved login recorded; empty for an API key.
	organization orgchoice.Organization
	// source is empty when there is no usable credential.
	source auth.CredentialSource
	// unexpandedEnvironmentKey means the host passed REVYL_API_KEY as literal
	// interpolation syntax, which resolution ignores.
	unexpandedEnvironmentKey bool
	// skippedStoredLogin is the short-lived stored login that would have won
	// over REVYL_API_KEY, which the relay used instead. The telemetry helper
	// still sends that stored login.
	skippedStoredLogin *mcpProxyCredential
}

// resolveMCPProxyCredential prefers a persistent API key over a browser access
// token, because the cloud MCP server accepts only API keys and its own OAuth
// tokens. A saved credential is bound to the backend that issued it, or to the
// production backend when its login predates recording that.
func resolveMCPProxyCredential(manager *auth.Manager) (mcpProxyCredential, error) {
	resolution, err := manager.ResolveCredentials()
	credential := mcpProxyCredential{unexpandedEnvironmentKey: resolution.APIKeyEnvironment == auth.APIKeyEnvironmentUnresolved}
	if err != nil {
		return credential, err
	}
	stored := resolution.Credentials
	switch {
	case stored == nil:
		return credential, nil
	case stored.APIKey != "":
		credential.token = stored.APIKey
	case stored.AccessToken != "" && !stored.IsExpired():
		credential.token, credential.shortLived = stored.AccessToken, true
	default:
		return credential, nil
	}
	credential.source = resolution.Source
	if credential.source != auth.CredentialSourceEnvironment {
		credential.origin = stored.IssuedBy()
	}
	if credential.source == auth.CredentialSourceStoredLogin {
		credential.organization = orgchoice.Organization{ID: stored.OrgID, Name: stored.OrgName}
	}
	if credential.shortLived && resolution.APIKeyEnvironment == auth.APIKeyEnvironmentPresent {
		skipped := credential
		credential = mcpProxyCredential{token: auth.EnvironmentAPIKeyValue(), source: auth.CredentialSourceEnvironment, skippedStoredLogin: &skipped}
	}
	return credential, nil
}

func readMCPProxyTrustedBackendsOfThisAccount() ([]string, error) {
	homeDirectory, err := mcpProxyHomeDirectory()
	if err != nil {
		return nil, err
	}
	return readMCPProxyTrustedBackends(homeDirectory)
}

// mcpProxyTrustedBackendsFile, in the person's home directory, lists the
// backends besides production that REVYL_API_KEY may be sent to.
const mcpProxyTrustedBackendsFile = ".revyl/trusted-backends.json"

// readMCPProxyTrustedBackends returns the origins listed in homeDirectory's
// trusted-backends file; a missing file lists none. Outside Windows the file,
// ~/.revyl, the home directory and every directory above it must be safe from
// other accounts (see openMCPProxyTrustFile).
func readMCPProxyTrustedBackends(homeDirectory string) ([]string, error) {
	file, err := openMCPProxyTrustFile(homeDirectory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	var document struct {
		Backends []string `json:"backends"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	origins := make([]string, 0, len(document.Backends))
	for _, backend := range document.Backends {
		origin, err := config.BackendOrigin(backend)
		if err != nil {
			return nil, fmt.Errorf("an entry under backends: %w", err)
		}
		origins = append(origins, origin)
	}
	return origins, nil
}

// mcpProxyToolsetsByProfile maps each --tool-profile of the former local
// server to cloud toolsets. No profile gets what full gets, as the local
// server's flat mode registered every tool. None includes the computers or
// workspace toolset, which the experimental flags add, as on the local server.
var mcpProxyToolsetsByProfile = map[string][]string{
	"dev":  {"core"},
	"core": {"core", "devices", "builds", "runs", "tests"},
	"full": mcpProxyFullToolsets,
	"":     mcpProxyFullToolsets,
}

var mcpProxyFullToolsets = []string{"core", "devices", "builds", "runs", "tests", "atlas", "agents", "apps", "automations", "library", "org", "project", "proof", "workflows"}

type mcpProxyTools struct {
	profile   string
	computer  bool
	workspace bool
}

// mcpProxyToolsFromFlags reads --tool-profile, else its older spelling
// --profile, and the experimental flags.
func mcpProxyToolsFromFlags(cmd *cobra.Command) mcpProxyTools {
	flags := cmd.Flags()
	profile, _ := flags.GetString("tool-profile")
	if !flags.Changed("tool-profile") {
		profile, _ = flags.GetString("profile")
	}
	computer, _ := flags.GetBool("experimental-computer")
	workspace, _ := flags.GetBool("experimental-workspace")
	return mcpProxyTools{profile: profile, computer: computer, workspace: workspace}
}

// mcpProxyTarget returns the cloud MCP URL to relay to, or the reason nothing
// may be sent anywhere. trustedBackends is read only for REVYL_API_KEY bound
// for a backend other than production.
func mcpProxyTarget(tools mcpProxyTools, backendURL string, credential mcpProxyCredential, trustedBackends func() ([]string, error)) (endpoint, refusal string) {
	profileToolsets, known := mcpProxyToolsetsByProfile[tools.profile]
	if !known {
		return "", fmt.Sprintf("Unknown tool profile %q. Use dev, core or full, or remove --tool-profile.", tools.profile)
	}
	if refusal := mcpProxyDestinationRefusal(backendURL, credential, trustedBackends); refusal != "" {
		return "", refusal
	}
	if credential.shortLived {
		return "", "The Revyl cloud MCP accepts a personal Revyl API key, not the short-lived browser token `revyl auth login` saved. Set REVYL_API_KEY to a personal Revyl API key, or run `revyl auth login` again."
	}
	toolsets := append([]string(nil), profileToolsets...)
	if tools.computer {
		toolsets = append(toolsets, "computers")
	}
	if tools.workspace {
		toolsets = append(toolsets, "workspace")
	}
	return backendURL + "/api/v1/mcp?" + url.Values{"toolsets": {strings.Join(toolsets, ",")}}.Encode(), ""
}

// mcpProxyDestinationRefusal says why backendURL may not receive credential,
// or returns "" when it may.
func mcpProxyDestinationRefusal(backendURL string, credential mcpProxyCredential, trustedBackends func() ([]string, error)) string {
	parsed, err := url.Parse(backendURL)
	switch {
	case err != nil || parsed.Hostname() == "":
		return "REVYL_BACKEND_URL is not a valid URL."
	case parsed.User != nil:
		return "REVYL_BACKEND_URL must not contain a user name or password."
	case parsed.Scheme != "https" && !(parsed.Scheme == "http" && isLoopbackHost(parsed.Hostname())):
		return "REVYL_BACKEND_URL must use https unless it names this computer (localhost)."
	}
	origin, err := config.BackendOrigin(backendURL)
	if err != nil {
		return "REVYL_BACKEND_URL is not a valid URL."
	}
	switch {
	case credential.token == "":
	case credential.source == auth.CredentialSourceEnvironment:
		if origin == config.ProdBackendURL {
			break
		}
		trusted, err := trustedBackends()
		if err != nil {
			return fmt.Sprintf("Could not read ~/%s: %v.", mcpProxyTrustedBackendsFile, err)
		}
		if !slices.Contains(trusted, origin) {
			return fmt.Sprintf("REVYL_API_KEY is sent only to %s and the backends listed in ~/%s, so it is not sent to %s. To use that backend, add it under \"backends\" in that file.", config.ProdBackendURL, mcpProxyTrustedBackendsFile, origin)
		}
	case credential.origin != origin && credential.source == auth.CredentialSourceCloudRuntime:
		return fmt.Sprintf("The API key `revyl auth persist-cloud-env` saved is sent only to %s, so it is not sent to %s. Set REVYL_API_KEY in this MCP entry, with the backend in ~/%s.", credential.origin, origin, mcpProxyTrustedBackendsFile)
	case credential.origin != origin:
		return fmt.Sprintf("The credential saved by `revyl auth login` was issued by %s, so it is not sent to %s. Run `revyl auth login` with this REVYL_BACKEND_URL, or set REVYL_API_KEY.", credential.origin, origin)
	}
	return ""
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// mcpProxyStartupLine names the backend and where the credential came from,
// never its value, so a host that dropped REVYL_API_KEY is visible in its log.
func mcpProxyStartupLine(backendURL string, credential mcpProxyCredential) string {
	backend := "the Revyl backend"
	if parsed, err := url.Parse(backendURL); err == nil && parsed.Host != "" {
		backend = parsed.Scheme + "://" + parsed.Host
	}
	var from string
	switch credential.source {
	case auth.CredentialSourceEnvironment:
		from = "with REVYL_API_KEY from the environment"
	case auth.CredentialSourceStoredLogin:
		from = "with the credential stored by `revyl auth login`"
	case auth.CredentialSourceCloudRuntime:
		from = "with the API key `revyl auth persist-cloud-env` saved"
	default:
		from = "with no credential; run `revyl auth login`, or set REVYL_API_KEY"
	}
	line := "revyl mcp serve: relaying to " + backend + " " + from
	if credential.unexpandedEnvironmentKey {
		line += " (REVYL_API_KEY held unexpanded interpolation syntax and was ignored)"
	}
	organization, isChosen := orgchoice.Chosen()
	if !isChosen {
		organization = credential.organization
	}
	if organization.ID != "" {
		line += ", in organization " + organization.String()
	}
	return line
}
