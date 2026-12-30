package analytics

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/revyl/cli/internal/agentinfo"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/orgchoice"
)

const (
	defaultBackendAnalyticsPath   = "/api/v1/telemetry/cli-analytics"
	anonymousBackendAnalyticsPath = "/api/v1/telemetry/cli-analytics/anonymous"
	backgroundFlushWait           = time.Second
)

type Config struct {
	Version    string
	Commit     string
	Date       string
	BackendURL string
	// InstallMethod classifies how this binary was installed. It is called
	// only on an install's first run, which is recorded only when it is set.
	InstallMethod func() string
}

type Recorder struct {
	enabled bool
	flush   func(TelemetryPayload)
	// Without a credential at start, the started event waits for the
	// terminal flush, so a signed-out command sends one payload.
	sendStartedAtStart bool
	// firstRunInstallMethod is set only in the process that created the
	// install's client identity.
	firstRunInstallMethod string

	mu              sync.Mutex
	userID          string
	orgID           string
	baseProps       map[string]interface{}
	events          []TelemetryEvent
	backgroundFlush <-chan struct{}
}

type identityInfo struct {
	ClientInstanceID      string
	ClientInstanceCreated bool
	UserID                string
	OrgID                 string
	AuthMethod            string
	HasValidAuth          bool
}

func NewFromEnv(cfg Config) *Recorder {
	if analyticsDisabled() {
		return NewNoop()
	}
	return NewWithFlusher(cfg, func(payload TelemetryPayload) {
		SpawnTelemetry(payload, cfg.BackendURL)
	})
}

func NewWithFlusher(cfg Config, flush func(TelemetryPayload)) *Recorder {
	if flush == nil {
		return NewNoop()
	}

	identity := loadIdentity()
	cliVersion := strings.TrimSpace(cfg.Version)
	if cliVersion == "" {
		cliVersion = "dev"
	}

	baseProps := map[string]interface{}{
		"cli_version": cliVersion,
		"os":          runtime.GOOS,
		"arch":        runtime.GOARCH,
		"service":     "revyl-cli",
	}
	if commit := strings.TrimSpace(cfg.Commit); commit != "" {
		baseProps["cli_commit"] = commit
	}
	if date := strings.TrimSpace(cfg.Date); date != "" {
		baseProps["cli_build_date"] = date
	}
	if identity.ClientInstanceID != "" {
		baseProps["client_instance_id"] = identity.ClientInstanceID
	}
	if ciProvider := detectCIProvider(); ciProvider != "" {
		baseProps["ci_provider"] = ciProvider
	}
	if agent := agentinfo.Detect(); agent.Name != "" {
		baseProps["agent"] = agent.Name
		if agent.SessionID != "" {
			baseProps["agent_session_id"] = sanitizeString(agent.SessionID)
		}
		if agent.Originator != "" {
			baseProps["agent_originator"] = sanitizeString(agent.Originator)
		}
		if agent.Remote {
			baseProps["agent_remote"] = true
		}
	}
	if guide, skillVersion := agentinfo.SkillCaller(); guide != "" {
		baseProps["skill_caller_guide"] = string(guide)
		if skillVersion != "" {
			baseProps["skill_caller_version"] = skillVersion
		}
	}
	if identity.AuthMethod != "" {
		baseProps["auth_method"] = identity.AuthMethod
	}

	recorder := &Recorder{
		enabled:            true,
		flush:              flush,
		sendStartedAtStart: identity.HasValidAuth,
		userID:             identity.UserID,
		orgID:              identity.OrgID,
		baseProps:          baseProps,
	}
	if identity.ClientInstanceCreated && cfg.InstallMethod != nil {
		recorder.firstRunInstallMethod = normalizeInstallMethod(cfg.InstallMethod())
	}
	return recorder
}

func normalizeInstallMethod(method string) string {
	switch method {
	case "homebrew", "npm", "npx", "pipx", "uv", "pip", "python", "direct", "read_only", "managed":
		return method
	default:
		return "unknown"
	}
}

func NewNoop() *Recorder {
	return &Recorder{}
}

func (r *Recorder) Enabled() bool {
	return r != nil && r.enabled && r.flush != nil
}

// Flush first waits, at most backgroundFlushWait, for an earlier background
// flush, so a fast command neither drops that payload nor stalls behind a slow
// helper spawn.
func (r *Recorder) Flush() {
	if !r.Enabled() {
		return
	}
	r.mu.Lock()
	backgroundFlush := r.backgroundFlush
	r.mu.Unlock()
	if backgroundFlush != nil {
		select {
		case <-backgroundFlush:
		case <-time.After(backgroundFlushWait):
		}
	}
	if payload, ok := r.takePendingEvents(); ok {
		r.flush(payload)
	}
}

// flushInBackground hands the pending events to the flusher without making
// the caller wait for it.
func (r *Recorder) flushInBackground() {
	payload, ok := r.takePendingEvents()
	if !ok {
		return
	}
	done := make(chan struct{})
	r.mu.Lock()
	r.backgroundFlush = done
	r.mu.Unlock()
	go func() {
		defer close(done)
		r.flush(payload)
	}()
}

func (r *Recorder) takePendingEvents() (TelemetryPayload, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.events) == 0 {
		return TelemetryPayload{}, false
	}
	events := r.events
	r.events = nil
	return TelemetryPayload{Events: events}, true
}

func (r *Recorder) eventProps(run *CommandRun) map[string]interface{} {
	r.mu.Lock()
	defer r.mu.Unlock()

	props := map[string]interface{}{}
	for key, value := range r.baseProps {
		props[key] = value
	}
	if r.userID != "" {
		props["user_id"] = r.userID
	}
	if r.orgID != "" {
		props["org_id"] = r.orgID
	}
	if run != nil {
		for key, value := range run.props {
			props[key] = value
		}
	}
	return props
}

func loadIdentity() identityInfo {
	mgr := auth.NewManager()
	clientID, created, err := mgr.EnsureClientInstanceID()
	if err != nil {
		clientID, created = "", false
	}

	info := identityInfo{ClientInstanceID: clientID, ClientInstanceCreated: created}
	creds, err := mgr.GetCredentials()
	if err != nil || creds == nil {
		return info
	}
	info.UserID = strings.TrimSpace(creds.UserID)
	info.OrgID = strings.TrimSpace(creds.OrgID)
	if organization, isChosen := orgchoice.Chosen(); isChosen {
		info.OrgID = organization.ID
	}
	info.AuthMethod = strings.TrimSpace(creds.AuthMethod)
	info.HasValidAuth = creds.HasValidAuth()
	return info
}

func analyticsDisabled() bool {
	telemetryDisabled, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("REVYL_TELEMETRY_DISABLED")))
	doNotTrack, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("DO_NOT_TRACK")))
	if telemetryDisabled || doNotTrack {
		return true
	}

	analyticsTest, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("REVYL_ANALYTICS_TEST")))
	if (strings.HasSuffix(os.Args[0], ".test") || strings.HasSuffix(os.Args[0], ".test.exe")) && !analyticsTest {
		return true
	}
	return false
}

func detectCIProvider() string {
	switch {
	case os.Getenv("GITHUB_ACTIONS") == "true":
		return "github_actions"
	case os.Getenv("GITLAB_CI") != "":
		return "gitlab"
	case os.Getenv("CIRCLECI") != "":
		return "circleci"
	case os.Getenv("BUILDKITE") != "":
		return "buildkite"
	case os.Getenv("JENKINS_URL") != "":
		return "jenkins"
	case os.Getenv("CI") != "":
		return "generic"
	default:
		return ""
	}
}
