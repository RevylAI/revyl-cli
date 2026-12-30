package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/auth"
)

func TestMCPServeAcceptsEveryLegacyFlagSpelling(t *testing.T) {
	cmd, _, err := rootCmd.Find([]string{"mcp", "serve"})
	if err != nil {
		t.Fatal(err)
	}
	resetFlags := func() {
		cmd.Flags().VisitAll(func(flag *pflag.Flag) {
			_ = flag.Value.Set(flag.DefValue)
			flag.Changed = false
		})
	}
	t.Cleanup(resetFlags)
	for _, args := range [][]string{
		nil,
		{"--profile", "dev"},
		{"--tool-profile", "dev"},
		{"--tool-profile", "core", "--experimental-workspace"},
		{"--tool-profile=full", "--experimental-computer"},
		{"--profile", "dev", "--tool-profile", "core"},
		{"--tool-profile", "no-such-profile"},
		{"--chdir", "/tmp"},
		{"--chdir", "/tmp", "--profile", "dev"},
		{"-C", "/tmp", "--tool-profile", "dev"},
	} {
		resetFlags()
		if err := cmd.ParseFlags(args); err != nil {
			t.Errorf("revyl mcp serve %s: %v", strings.Join(args, " "), err)
		}
	}
}

func TestResolveMCPProxyCredentialPicksASourceAndTheStartupLineNamesItWithoutTheValue(t *testing.T) {
	unsetAPIKey := func(t *testing.T) {
		t.Setenv("REVYL_API_KEY", "")
		_ = os.Unsetenv("REVYL_API_KEY")
	}
	cases := []struct {
		name          string
		envKey        string
		store         func(*auth.Manager) error
		wantToken     string
		wantShortLive bool
		wantOrigin    string
		wantLine      string
	}{
		{name: "environment key over stored login", envKey: "revyl_sk_env", store: func(m *auth.Manager) error {
			return m.SaveAPIKeyCredentials("revyl_sk_stored", &api.ValidateAPIKeyResponse{})
		}, wantToken: "revyl_sk_env", wantLine: "with REVYL_API_KEY from the environment"},
		{name: "stored API key", store: func(m *auth.Manager) error {
			return m.SaveAPIKeyCredentials("revyl_sk_stored", &api.ValidateAPIKeyResponse{})
		}, wantToken: "revyl_sk_stored", wantOrigin: "https://backend.revyl.ai", wantLine: "with the credential stored by `revyl auth login`"},
		{name: "stored API key bound to the backend that issued it", store: func(m *auth.Manager) error {
			if err := m.SaveAPIKeyCredentials("revyl_sk_stored", &api.ValidateAPIKeyResponse{}); err != nil {
				return err
			}
			return m.SetCredentialOrigin("https://staging.example.test")
		}, wantToken: "revyl_sk_stored", wantOrigin: "https://staging.example.test", wantLine: "with the credential stored by `revyl auth login`"},
		{name: "stored browser token", store: func(m *auth.Manager) error {
			return m.SaveBrowserCredentials(&auth.BrowserAuthResult{Token: "header.payload.signature"}, time.Hour)
		}, wantToken: "header.payload.signature", wantShortLive: true, wantOrigin: "https://backend.revyl.ai", wantLine: "with the credential stored by `revyl auth login`"},
		{name: "cloud runtime file", store: func(m *auth.Manager) error {
			return m.SaveCloudRuntimeContext("revyl_sk_cloud", true)
		}, wantToken: "revyl_sk_cloud", wantOrigin: "https://backend.revyl.ai", wantLine: "with the API key `revyl auth persist-cloud-env` saved"},
		{name: "unexpanded environment key falls through to the stored login", envKey: "${env:REVYL_API_KEY}", store: func(m *auth.Manager) error {
			return m.SaveAPIKeyCredentials("revyl_sk_stored", &api.ValidateAPIKeyResponse{})
		}, wantToken: "revyl_sk_stored", wantOrigin: "https://backend.revyl.ai", wantLine: "with the credential stored by `revyl auth login` (REVYL_API_KEY held unexpanded interpolation syntax and was ignored)"},
		{name: "nothing stored", wantLine: "with no credential; run `revyl auth login`, or set REVYL_API_KEY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unsetAPIKey(t)
			if tc.envKey != "" {
				t.Setenv("REVYL_API_KEY", tc.envKey)
			}
			manager := auth.NewManagerWithDir(t.TempDir())
			if tc.store != nil {
				if err := tc.store(manager); err != nil {
					t.Fatal(err)
				}
			}

			credential, err := resolveMCPProxyCredential(manager)
			if err != nil {
				t.Fatal(err)
			}
			line := mcpProxyStartupLine("https://backend.example.test", credential)

			if credential.token != tc.wantToken || credential.shortLived != tc.wantShortLive || credential.origin != tc.wantOrigin {
				t.Fatalf("token = %q shortLived = %v origin = %q, want %q %v %q", credential.token, credential.shortLived, credential.origin, tc.wantToken, tc.wantShortLive, tc.wantOrigin)
			}
			if want := "revyl mcp serve: relaying to https://backend.example.test " + tc.wantLine; line != want {
				t.Fatalf("startup line = %q, want %q", line, want)
			}
			if credential.token != "" && strings.Contains(line, credential.token) {
				t.Fatalf("startup line %q contains the credential", line)
			}
		})
	}
}

func TestMCPProxyTargetSendsACredentialOnlyWhereItMayGo(t *testing.T) {
	storedLogin := mcpProxyCredential{token: "revyl_sk_stored", origin: "https://backend.revyl.ai", source: auth.CredentialSourceStoredLogin}
	environmentKey := mcpProxyCredential{token: "revyl_sk_env", source: auth.CredentialSourceEnvironment}
	const production = "https://backend.revyl.ai/api/v1/mcp?toolsets=core%2Cdevices%2Cbuilds%2Cruns%2Ctests%2Catlas%2Cagents%2Capps%2Cautomations%2Clibrary%2Corg%2Cproject%2Cproof%2Cworkflows"
	cases := []struct {
		name         string
		tools        mcpProxyTools
		backendURL   string
		credential   mcpProxyCredential
		trusted      []string
		trustedErr   error
		wantEndpoint string
		wantRefusal  string
	}{
		{name: "stored login to the backend that issued it", backendURL: "https://backend.revyl.ai", credential: storedLogin, wantEndpoint: production},
		{name: "stored login to another spelling of that backend", backendURL: "HTTPS://Backend.Revyl.AI:443", credential: storedLogin, wantEndpoint: "HTTPS://Backend.Revyl.AI:443/api/v1/mcp?toolsets=core%2Cdevices%2Cbuilds%2Cruns%2Ctests%2Catlas%2Cagents%2Capps%2Cautomations%2Clibrary%2Corg%2Cproject%2Cproof%2Cworkflows"},
		{name: "stored login to another backend", backendURL: "https://backend.example.test", credential: storedLogin, wantRefusal: "was issued by https://backend.revyl.ai, so it is not sent to https://backend.example.test"},
		{name: "stored login to a backend the person trusts for keys", backendURL: "https://backend.example.test", credential: storedLogin, trusted: []string{"https://backend.example.test"}, wantRefusal: "was issued by https://backend.revyl.ai"},
		{name: "stored login over http to this computer", tools: mcpProxyTools{profile: "dev"}, backendURL: "http://127.0.0.1:8000", credential: mcpProxyCredential{token: "revyl_sk_local", origin: "http://127.0.0.1:8000"}, wantEndpoint: "http://127.0.0.1:8000/api/v1/mcp?toolsets=core"},
		{name: "environment key to production", backendURL: "https://backend.revyl.ai", credential: environmentKey, trustedErr: errors.New("not read"), wantEndpoint: production},
		{name: "environment key to an untrusted backend", backendURL: "https://backend.example.test", credential: environmentKey, wantRefusal: "REVYL_API_KEY is sent only to https://backend.revyl.ai and the backends listed in ~/.revyl/trusted-backends.json, so it is not sent to https://backend.example.test"},
		{name: "environment key to a trusted backend", tools: mcpProxyTools{profile: "dev"}, backendURL: "https://backend.example.test/", credential: environmentKey, trusted: []string{"https://backend.example.test"}, wantEndpoint: "https://backend.example.test//api/v1/mcp?toolsets=core"},
		{name: "environment key to this computer untrusted", backendURL: "http://localhost:8000", credential: environmentKey, wantRefusal: "not sent to http://localhost:8000"},
		{name: "environment key when the trust file is unreadable", backendURL: "https://backend.example.test", credential: environmentKey, trustedErr: errors.New("bad JSON"), wantRefusal: "Could not read ~/.revyl/trusted-backends.json: bad JSON."},
		{name: "environment key over http to another computer", backendURL: "http://backend.example.test", credential: environmentKey, trusted: []string{"http://backend.example.test"}, wantRefusal: "must use https unless it names this computer"},
		{name: "http to a host named like localhost", backendURL: "http://localhost.example.test", credential: environmentKey, wantRefusal: "must use https unless it names this computer"},
		{name: "backend URL with a user name", backendURL: "https://person:secret@backend.example.test", credential: environmentKey, wantRefusal: "must not contain a user name or password"},
		{name: "browser token", backendURL: "https://backend.revyl.ai", credential: mcpProxyCredential{token: "header.payload.signature", shortLived: true, origin: "https://backend.revyl.ai"}, wantRefusal: "not the short-lived browser token"},
		{name: "no credential is left to the relay", backendURL: "https://backend.revyl.ai", wantEndpoint: production},
		{name: "core profile", tools: mcpProxyTools{profile: "core"}, backendURL: "https://backend.revyl.ai", credential: storedLogin, wantEndpoint: "https://backend.revyl.ai/api/v1/mcp?toolsets=core%2Cdevices%2Cbuilds%2Cruns%2Ctests"},
		{name: "full profile", tools: mcpProxyTools{profile: "full"}, backendURL: "https://backend.revyl.ai", credential: storedLogin, wantEndpoint: production},
		{name: "dev profile with both experimental flags", tools: mcpProxyTools{profile: "dev", computer: true, workspace: true}, backendURL: "https://backend.revyl.ai", credential: storedLogin, wantEndpoint: "https://backend.revyl.ai/api/v1/mcp?toolsets=core%2Ccomputers%2Cworkspace"},
		{name: "no profile with the computer flag", tools: mcpProxyTools{computer: true}, backendURL: "https://backend.revyl.ai", credential: storedLogin, wantEndpoint: production + "%2Ccomputers"},
		{name: "unknown profile", tools: mcpProxyTools{profile: "no-such-profile"}, backendURL: "https://backend.revyl.ai", credential: storedLogin, wantRefusal: "Unknown tool profile \"no-such-profile\""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			endpoint, refusal := mcpProxyTarget(tc.tools, tc.backendURL, tc.credential, func() ([]string, error) {
				return tc.trusted, tc.trustedErr
			})

			if endpoint != tc.wantEndpoint {
				t.Fatalf("endpoint = %q, want %q", endpoint, tc.wantEndpoint)
			}
			if (tc.wantRefusal == "") != (refusal == "") || !strings.Contains(refusal, tc.wantRefusal) {
				t.Fatalf("refusal = %q, want one containing %q", refusal, tc.wantRefusal)
			}
			if strings.Contains(refusal, "secret") || (tc.credential.token != "" && strings.Contains(refusal, tc.credential.token)) {
				t.Fatalf("refusal %q repeats a secret", refusal)
			}
		})
	}
}

func TestReadMCPProxyTrustedBackendsReadsOriginsFromTheHomeDirectory(t *testing.T) {
	home := t.TempDir()
	if origins, err := readMCPProxyTrustedBackends(home); err != nil || len(origins) != 0 {
		t.Fatalf("without the file: origins = %q, err = %v; want none", origins, err)
	}
	path := filepath.Join(home, ".revyl", "trusted-backends.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(content string) {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(`{"backends": ["https://Backend.Example.Test:443/", "http://localhost:8000"]}`)
	origins, err := readMCPProxyTrustedBackends(home)
	if err != nil || !slices.Equal(origins, []string{"https://backend.example.test", "http://localhost:8000"}) {
		t.Fatalf("origins = %q, err = %v", origins, err)
	}

	for _, content := range []string{`{"backends": ["backend.example.test"]}`, `not json`} {
		write(content)
		if _, err := readMCPProxyTrustedBackends(home); err == nil {
			t.Errorf("%s: want an error", content)
		}
	}
}

func TestMCPServeReadsTheToolProfileFromEitherSpellingAndTheExperimentalFlags(t *testing.T) {
	cmd, _, err := rootCmd.Find([]string{"mcp", "serve"})
	if err != nil {
		t.Fatal(err)
	}
	resetFlags := func() {
		cmd.Flags().VisitAll(func(flag *pflag.Flag) {
			_ = flag.Value.Set(flag.DefValue)
			flag.Changed = false
		})
	}
	t.Cleanup(resetFlags)
	for _, tc := range []struct {
		args []string
		want mcpProxyTools
	}{
		{nil, mcpProxyTools{}},
		{[]string{"--profile", "dev"}, mcpProxyTools{profile: "dev"}},
		{[]string{"--tool-profile", "full", "--experimental-computer"}, mcpProxyTools{profile: "full", computer: true}},
		{[]string{"--profile", "dev", "--tool-profile", "core", "--experimental-workspace"}, mcpProxyTools{profile: "core", workspace: true}},
	} {
		resetFlags()
		if err := cmd.ParseFlags(tc.args); err != nil {
			t.Fatal(err)
		}
		if got := mcpProxyToolsFromFlags(cmd); got != tc.want {
			t.Errorf("revyl mcp serve %s: tools = %+v, want %+v", strings.Join(tc.args, " "), got, tc.want)
		}
	}
}

func TestMCPServeWithholdsTelemetryFromABackendItWouldNotSendTheCredentialTo(t *testing.T) {
	t.Setenv(auth.AuthDirectoryEnvironmentVariableName, t.TempDir())
	t.Setenv("REVYL_API_KEY", "revyl_sk_canary")
	original := mcpServeCmd.Context()
	t.Cleanup(func() { mcpServeCmd.SetContext(original) })
	for _, tc := range []struct {
		backendURL   string
		wantWithheld bool
	}{
		{backendURL: "https://untrusted.example.test", wantWithheld: true},
		{backendURL: "https://backend.revyl.ai", wantWithheld: false},
	} {
		t.Setenv("REVYL_BACKEND_URL", tc.backendURL)
		mcpServeCmd.SetContext(context.Background())

		mcpServeCmd.PreRun(mcpServeCmd, nil)

		if withheld := analytics.TelemetryWithheld(mcpServeCmd.Context()); withheld != tc.wantWithheld {
			t.Fatalf("telemetry withheld for %s = %v, want %v", tc.backendURL, withheld, tc.wantWithheld)
		}
	}
}

func TestMCPServeSendsNoCredentialToARefusedBackendToResolveAnOrganizationName(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	t.Setenv("REVYL_ORG_ID", "")
	t.Setenv("REVYL_API_KEY", "")
	t.Setenv(auth.AuthDirectoryEnvironmentVariableName, t.TempDir())
	manager := auth.NewManager()
	if err := manager.SaveAPIKeyCredentials("revyl_sk_stored", &api.ValidateAPIKeyResponse{UserID: "u", OrgID: "o"}); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetCredentialOrigin("https://issuer.example.test"); err != nil {
		t.Fatal(err)
	}
	if err := mcpServeCmd.ParseFlags([]string{"--org", "Acme"}); err != nil {
		t.Fatal(err)
	}
	original := mcpServeCmd.Context()
	mcpServeCmd.SetContext(context.Background())
	t.Cleanup(func() {
		mcpServeCmd.SetContext(original)
		flag := mcpServeCmd.Flags().Lookup("org")
		_ = flag.Value.Set(flag.DefValue)
		flag.Changed = false
	})
	for _, environmentKey := range []string{"", "revyl_sk_canary"} {
		t.Setenv("REVYL_API_KEY", environmentKey)
		if err := chooseOrganization(mcpServeCmd); err == nil {
			t.Errorf("REVYL_API_KEY=%q: the organization name was resolved against a refused backend", environmentKey)
		}
	}
	if sent := requests.Load(); sent != 0 {
		t.Fatalf("the refused backend received %d requests, want none", sent)
	}
}
