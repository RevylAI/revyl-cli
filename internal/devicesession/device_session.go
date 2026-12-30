package devicesession

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/beforesession"
	"github.com/revyl/cli/internal/billingstatus"
	"github.com/revyl/cli/internal/config"
	startdevice "github.com/revyl/cli/internal/device"
	"github.com/revyl/cli/internal/devicetargets"
	"github.com/revyl/cli/internal/diagnosticsmode"
	"github.com/revyl/cli/internal/filelock"
	"github.com/revyl/cli/internal/launcharguments"
	"github.com/revyl/cli/internal/launchenv"
	"github.com/revyl/cli/internal/launchvars"
	"github.com/revyl/cli/internal/privatefs"
	"github.com/revyl/cli/internal/sessionprofile"
	"github.com/revyl/cli/internal/ui"

	openapi_types "github.com/oapi-codegen/runtime/types"
)

var screenTokenPattern = regexp.MustCompile(`^screen--?[0-9]+-[0-9]+$`)

func pngDimensions(data []byte) (int, int, bool) {
	if len(data) < 24 {
		return 0, 0, false
	}
	pngSig := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	for i, b := range pngSig {
		if data[i] != b {
			return 0, 0, false
		}
	}
	width := int(binary.BigEndian.Uint32(data[16:20]))
	height := int(binary.BigEndian.Uint32(data[20:24]))
	if width <= 0 || height <= 0 {
		return 0, 0, false
	}
	return width, height, true
}

const (
	// Agent-driven sessions routinely have multi-minute gaps between device
	// actions, so the default absorbs those gaps without leaking devices.
	defaultSessionIdleTimeout = 15 * time.Minute

	// Interactive device tasks may wait in Hatchet for up to 30 minutes. Keep
	// the client alive through that queue SLA plus terminal-state propagation.
	deviceWorkerReadyTimeout = 35 * time.Minute
	deviceStopReasonMaxRunes = 200

	// Covers an iOS model or OS swap, which boots a new simulator and installs
	// the app before the worker binds the device (about 90 seconds observed).
	deviceConnectWaitTimeout      = 3 * time.Minute
	profileDeviceReadyWaitTimeout = deviceConnectWaitTimeout

	// Bounds the retries of an action the worker refused because its device is
	// not bound yet, such as a brief reconnect mid-session.
	deviceConnectRetryBudget   = 30 * time.Second
	deviceConnectRetryMaxDelay = 8 * time.Second
)

var (
	deviceHealthPollDelay        = 2 * time.Second
	deviceConnectRetryDelay      = time.Second
	deviceSessionStateCheckDelay = 5 * time.Second
	// A web stop takes about 7 seconds to confirm.
	failedStartCleanupTimeout = 15 * time.Second
	// The Web proxy answers 502 when its own retries run out against a runtime
	// that is still coming up, so readiness retries 502 for this long.
	webReadinessBadGatewayTolerance = 10 * time.Second
	// A Web runtime that ends during startup answers 404 or 409 before its
	// worker records why. Readiness keeps polling the session for this long so
	// it reports that reason instead of stopping the session over it.
	webReadinessRuntimeEndedTolerance = 20 * time.Second
)

func boolPointer(value bool) *bool { return &value }

func (s *DeviceSession) DeviceConnectionConfirmed() bool {
	return s != nil && s.DeviceReady != nil && *s.DeviceReady
}

func resolveIdleTimeout(d time.Duration) time.Duration {
	if d == 0 {
		return defaultSessionIdleTimeout
	}
	return d
}

type DeviceSession struct {
	AutoGitBranchEnabled *bool            `json:"auto_git_branch_enabled,omitempty"`
	AppName              string           `json:"-"`
	BranchSource         api.BranchSource `json:"branch_source,omitempty"`
	GitBranchName        string           `json:"git_branch_name,omitempty"`
	BuildID              string           `json:"build_id,omitempty"`
	BuildVersion         string           `json:"build_version,omitempty"`
	CommitSHA            string           `json:"commit_sha,omitempty"`
	BranchID             string           `json:"branch_id,omitempty"`
	BranchName           string           `json:"branch_name,omitempty"`
	Index                int              `json:"index"`

	SessionID string `json:"session_id"`

	WorkflowRunID string `json:"workflow_run_id"`

	TraceID string `json:"trace_id,omitempty"`

	WorkerBaseURL string `json:"worker_base_url"`

	ViewerURL string `json:"viewer_url"`

	WhepURL *string `json:"whep_url,omitempty"`

	Platform string `json:"platform"`

	// ComputerSessionID is the computer an app session runs inside, empty for
	// a standalone device or browser.
	ComputerSessionID string `json:"computer_session_id,omitempty"`

	// DeviceModel and OsVersion are the device Revyl runs the session on,
	// including the platform default it picked when the start named none.
	DeviceModel string `json:"device_model,omitempty"`
	OsVersion   string `json:"os_version,omitempty"`

	// ScreenWidth is the device screen width in device units: points on iOS,
	// pixels on Android and Web (0 when unknown).
	ScreenWidth int `json:"screen_width,omitempty"`

	// ScreenHeight is the device screen height in device units (0 when unknown).
	ScreenHeight int `json:"screen_height,omitempty"`

	// DeviceReady is nil when the start never evaluated connected health; nil is not connected.
	DeviceReady *bool `json:"device_ready,omitempty"`

	StartedAt time.Time `json:"started_at"`

	LastActivity time.Time `json:"last_activity"`

	IdleTimeout time.Duration `json:"idle_timeout"`

	// BackendOrigin is the backend that runs the session; empty for sessions
	// cached before the CLI recorded it.
	BackendOrigin string `json:"backend_origin,omitempty"`

	// OrgID is the organization the session was started in; empty for sessions
	// cached before it was recorded.
	OrgID string `json:"org_id,omitempty"`

	BackendStatus string `json:"-"`

	UsageNotice *api.UsageNotice `json:"-"`
}

type persistedState struct {
	Active    int              `json:"active"`
	NextIdx   int              `json:"next_index"`
	OrgID     string           `json:"org_id"`
	UserEmail string           `json:"user_email"`
	Sessions  []*DeviceSession `json:"sessions"`
	Ended     []*EndedSession  `json:"ended_sessions,omitempty"`

	StartedHere    []persistedSessionRef `json:"started_here,omitempty"`
	Selected       *persistedSessionRef  `json:"selected,omitempty"`
	LastUntargeted *persistedSessionRef  `json:"last_untargeted,omitempty"`
}

type sessionCacheIdentity struct {
	sessionID     string
	workflowRunID string
}

type sessionCacheMutation struct {
	removedSessions  []sessionCacheIdentity
	addedSessions    []*DeviceSession
	updatedSessions  []*DeviceSession
	endedSessions    []*EndedSession
	startedSession   *DeviceSession
	selectedSession  *DeviceSession
	untargetedChoice *DeviceSession
	resetNextIndex   bool
}

type screenAnchorState struct {
	Token              string
	ImageBytes         []byte
	ImagePath          string
	RuntimeScreenToken string
	SessionID          string
}

// DeviceSessionManager manages local and backend-synced device sessions.
type DeviceSessionManager struct {
	sessions          map[int]*DeviceSession
	ownedSessions     map[int]bool
	idleTimerDisabled map[int]bool
	activeIndex       int
	nextIndex         int
	mu                sync.RWMutex
	apiClient         *api.Client
	idleTimers        map[int]*time.Timer
	screenAnchors     map[int]*screenAnchorState
	workDir           string
	orgID             string
	userEmail         string

	httpClient *http.Client

	devMode bool

	persistenceDisabled bool

	inventoryConfirmed bool

	unreachableSessions []DeviceSession

	sessionsElsewhere []*DeviceSession

	errorSurface ErrorSurface

	endedSessions []*EndedSession

	startedHere    []sessionCacheIdentity
	selected       *sessionCacheIdentity
	lastUntargeted *sessionCacheIdentity
}

// UnattachedSessionIndex marks a session resolved by durable ID that is not in the local index map.
const UnattachedSessionIndex = -1

func (m *DeviceSessionManager) SetDevMode(devMode bool) {
	m.devMode = devMode
}

// DisablePersistence suppresses writes to device-sessions.json while keeping the manager usable for device commands.
func (m *DeviceSessionManager) DisablePersistence() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.persistenceDisabled = true
}

func NewDeviceSessionManager(apiClient *api.Client, workDir string) *DeviceSessionManager {
	return &DeviceSessionManager{
		apiClient:         apiClient,
		workDir:           workDir,
		httpClient:        &http.Client{Timeout: 30 * time.Second},
		sessions:          make(map[int]*DeviceSession),
		ownedSessions:     make(map[int]bool),
		idleTimerDisabled: make(map[int]bool),
		idleTimers:        make(map[int]*time.Timer),
		screenAnchors:     make(map[int]*screenAnchorState),
		activeIndex:       -1,
	}
}

func (m *DeviceSessionManager) ResolveBuildVersionURL(ctx context.Context, buildVersionID string) (appURL string, packageName string, err error) {
	detail, err := m.apiClient.GetBuildVersionDownloadURL(ctx, buildVersionID)
	if err != nil {
		return "", "", fmt.Errorf("failed to resolve build version %s: %w", buildVersionID, err)
	}
	if detail == nil || strings.TrimSpace(detail.DownloadURL) == "" {
		return "", "", fmt.Errorf("build version %s has no download URL", buildVersionID)
	}
	return strings.TrimSpace(detail.DownloadURL), strings.TrimSpace(detail.PackageName), nil
}

func shortPrefix(s string, max int) string {
	if max <= 0 || s == "" {
		return ""
	}
	if len(s) <= max {
		return s
	}
	return s[:max]
}

func reconcileSessionIDsByWorkflow(sessions map[int]*DeviceSession, backendIDsByWorkflow map[string]string) {
	for _, s := range sessions {
		if s == nil || s.WorkflowRunID == "" || s.Platform == "web" {
			continue
		}
		if backendID, ok := backendIDsByWorkflow[s.WorkflowRunID]; ok {
			s.SessionID = backendID
		}
	}
}

func (m *DeviceSessionManager) backendOrigin() string {
	if m.apiClient == nil {
		return ""
	}
	origin, err := config.BackendOrigin(m.apiClient.BaseURL())
	if err != nil {
		return ""
	}
	return origin
}

// runsOnOtherBackend reports whether the cache recorded that session on a
// backend other than the one this manager talks to, whose answers about it
// (not active, not found) therefore say nothing.
func (m *DeviceSessionManager) runsOnOtherBackend(session *DeviceSession) bool {
	current := m.backendOrigin()
	return session.BackendOrigin != "" && current != "" && session.BackendOrigin != current
}

func (m *DeviceSessionManager) runsInOtherOrganization(session *DeviceSession) bool {
	return session.OrgID != "" && m.orgID != "" && !strings.EqualFold(session.OrgID, m.orgID)
}

// tagOrganization records orgID on the sessions cached before each named its
// own, when the whole cache belonged to one organization.
func tagOrganization(sessions []*DeviceSession, orgID string) {
	for _, session := range sessions {
		if session != nil && session.OrgID == "" {
			session.OrgID = orgID
		}
	}
}

// sortSessionsByOrganizationLocked sorts the cached sessions again once the
// organization in use is known, which the cache can't tell after a switch.
func (m *DeviceSessionManager) sortSessionsByOrganizationLocked() {
	cached := m.sessionsElsewhere
	for _, session := range m.sessions {
		cached = append(cached, session)
	}
	kept := m.keepSessionsHere(cached)
	for _, elsewhere := range m.sessionsElsewhere {
		if m.sessions[elsewhere.Index] == elsewhere {
			m.discardSessionLocked(elsewhere.Index)
		}
	}
	for _, session := range kept {
		m.sessions[session.Index] = session
	}
}

// keepSessionsHere returns the sessions this manager may show, target,
// prune or stop, and remembers the rest so lookups can say where they run.
func (m *DeviceSessionManager) keepSessionsHere(sessions []*DeviceSession) []*DeviceSession {
	kept := make([]*DeviceSession, 0, len(sessions))
	m.sessionsElsewhere = nil
	for _, session := range sessions {
		if session == nil {
			continue
		}
		if m.runsOnOtherBackend(session) || m.runsInOtherOrganization(session) {
			m.sessionsElsewhere = append(m.sessionsElsewhere, session)
			continue
		}
		kept = append(kept, session)
	}
	return kept
}

func (m *DeviceSessionManager) sessionElsewhereAtIndexLocked(index int) *DeviceSession {
	for _, session := range m.sessionsElsewhere {
		if session.Index == index {
			return session
		}
	}
	return nil
}

// ensureOrgInfoLocked populates cached org/user info.
// Caller must hold m.mu.
func (m *DeviceSessionManager) ensureOrgInfoLocked(ctx context.Context) error {
	if m.apiClient == nil {
		if m.orgID != "" {
			return nil
		}
		return fmt.Errorf("no API client configured")
	}
	validateResp, err := m.apiClient.ValidateAPIKey(ctx)
	if err != nil {
		if m.orgID != "" {
			ui.PrintDebug("failed to validate API key, using cached org info: %v", err)
			return nil
		}
		return fmt.Errorf("failed to validate API key: %w", err)
	}
	m.orgID = validateResp.OrgID
	m.userEmail = validateResp.Email
	return nil
}

// StartSessionOptions configures device provisioning.
type StartSessionOptions struct {
	Platform            string
	Web                 *api.DeviceWebOptions
	WebURL              string
	WebCommitSHA        string
	ResolvedWebArtifact *startdevice.ResolvedStartArtifact
	// ResolvedMobileArtifact skips a second ResolveStartArtifact call when
	// the caller already prepared the mobile build while syncing sessions.
	ResolvedMobileArtifact *startdevice.ResolvedStartArtifact
	OnPhase                func(string)

	AppID              string
	BranchID           string
	BranchName         string
	GitBranchName      string
	BuildSelection     string
	BuildVersionID     string
	AppURL             string
	BuildVersionDetail *api.BuildVersionDetail

	AppLink                    string
	AppPackage                 string
	LaunchVars                 []string
	LaunchArgSets              []string
	DisableInheritedLaunchVars bool

	// LaunchEnv holds inline launch environment variables (KEY=VALUE) applied to
	// the app's launch environment. Merged over LaunchVars; inline takes precedence.
	LaunchEnv map[string]string

	// SecretLaunchEnvKeys names the LaunchEnv entries whose values are secret.
	// Mobile starts only; a Web start carries secrets in Web.SecretEnvVars.
	SecretLaunchEnvKeys []string

	// LaunchArguments are inline, non-secret iOS app argument tokens.
	LaunchArguments []string

	// SessionProfile is the session profile the start sends for Revyl to run on
	// its hosted runner. StartSession waits until that run succeeds, and fails
	// when it fails, when Revyl refuses it, or when Revyl starts the session
	// without a named profile.
	SessionProfile sessionprofile.Start
	// OnSessionProfile, when set, is called with each status of the session's
	// profile run StartSession observes, its last succeeded.
	OnSessionProfile func(api.SessionProfileReport)
	// OnWarning, when set, receives the start's warnings instead of stderr.
	OnWarning func(string)

	TestID string

	// SkipAppInstall asks the backend boot path to attach a clean device without
	// installing the app. Callers that need deterministic dev-client install
	// behavior can then install through the worker HTTP API after the session is
	// connected.
	SkipAppInstall bool

	InitialOrientation string
	InitialLocale      string
	InitialFontSize    string
	InitialAppearance  string

	InitialBoldText         *bool
	InitialReduceMotion     *bool
	InitialDisplaySize      string
	InitialIncreaseContrast *bool
	// InitialFoldState folds or unfolds a foldable device before the app launches.
	InitialFoldState string

	// DiagnosticsMode picks how much the session captures: fast or
	// standard. Empty leaves diagnostics_mode out of the start request.
	DiagnosticsMode api.DiagnosticsMode

	// IdleTimeout overrides the platform default idle timeout when non-zero.
	IdleTimeout time.Duration

	DeviceModel    string
	OsVersion      string
	DeviceRunnerID string

	ComputerSessionID        string
	DefaultComputerSessionID string
	// Inference "local" runs an iOS or Web session's steps inside its computer
	// on the computer's own model first.
	Inference string

	// OnStartAccepted, when set, runs once the backend accepts the start
	// (sessionID may be empty on legacy responses), before readiness polling.
	OnStartAccepted func(sessionID string)

	OnQueued func(notice *billingstatus.QueueNotice)
}

// BackendCapabilityDeviceLocalInference is the backend capability that
// accepts inference "local" on a session start inside a computer.
const BackendCapabilityDeviceLocalInference = "device_local_inference"

const BackendCapabilityWebAccessibilitySettings = "web_accessibility_settings"

func ValidateComputerSessionStart(opts StartSessionOptions, platform, computerSessionID string) error {
	if opts.Inference != "" && (opts.Inference != "local" || (platform != "ios" && platform != "web") || computerSessionID == "") {
		return fmt.Errorf("--inference local runs only for iOS and Web sessions inside a computer; pass --platform ios or web and --computer <computer-id>")
	}
	if computerSessionID == "" {
		return nil
	}
	if _, err := uuid.Parse(computerSessionID); err != nil {
		return fmt.Errorf("computer session ID must be a UUID")
	}
	if platform != "ios" && (opts.DeviceModel != "" || opts.OsVersion != "") {
		return fmt.Errorf("only iOS sessions inside a computer accept a device model and OS version; omit them")
	}
	if opts.DeviceRunnerID != "" || strings.TrimSpace(opts.AppURL) != "" || strings.TrimSpace(opts.TestID) != "" {
		return fmt.Errorf("a session inside a computer uses an uploaded build; omit the device runner, app URL and test")
	}
	if platform != "ios" && platform != "android" && (len(opts.LaunchVars) > 0 || len(opts.LaunchEnv) > 0) {
		return fmt.Errorf("only iOS and Android sessions inside a computer accept launch variables and environment; omit them")
	}
	if platform != "ios" && (len(opts.LaunchArgSets) > 0 || len(opts.LaunchArguments) > 0) {
		return fmt.Errorf("only iOS sessions inside a computer accept launch arguments; omit them")
	}
	if (opts.Web != nil && len(opts.Web.SecretEnvVars) > 0) || opts.SkipAppInstall || strings.TrimSpace(opts.InitialLocale) != "" || strings.TrimSpace(opts.InitialFoldState) != "" || opts.DiagnosticsMode != "" {
		return fmt.Errorf("a session inside a computer launches the app with its default run options; omit secret Web environment, install skip, locale, fold state and diagnostics mode")
	}
	if platform != "android" && (strings.TrimSpace(opts.InitialOrientation) != "" || strings.TrimSpace(opts.InitialFontSize) != "" || strings.TrimSpace(opts.InitialAppearance) != "" || opts.InitialBoldText != nil || opts.InitialReduceMotion != nil || strings.TrimSpace(opts.InitialDisplaySize) != "" || opts.InitialIncreaseContrast != nil) {
		return fmt.Errorf("only Android sessions inside a computer accept orientation, font size, appearance and accessibility settings at start; omit them and set them after the session starts")
	}
	if opts.SessionProfile.Runs() {
		return fmt.Errorf("a session inside a computer starts without a session profile; pick none")
	}
	return nil
}

// hostedSlotSettlingMaxWait bounds the one retry of a start into a full
// computer; a longer Retry-After is answered with the refusal instead.
var hostedSlotSettlingMaxWait = 60 * time.Second

// hostedSlotSettlingWait is the Retry-After of a start into a computer refused
// because a session there that has not started yet holds its last slot, and
// false for any other outcome. Such a refusal created nothing, so the start
// may be sent again.
func hostedSlotSettlingWait(err error, computerSessionID string) (time.Duration, bool) {
	var refusal *api.APIError
	if computerSessionID == "" || !errors.As(err, &refusal) || refusal.StatusCode != http.StatusConflict {
		return 0, false
	}
	switch refusal.DetailString("error") {
	case "computer_platform_at_capacity", "computer_at_capacity", "computer_not_running":
	default:
		return 0, false
	}
	return refusal.RetryAfter, refusal.RetryAfter > 0 && refusal.RetryAfter <= hostedSlotSettlingMaxWait
}

// StartSession provisions a cloud device session and registers it in the local map.
func (m *DeviceSessionManager) StartSession(
	ctx context.Context,
	opts StartSessionOptions,
) (int, *DeviceSession, error) {
	if err := launcharguments.Validate(opts.LaunchArguments); err != nil {
		return -1, nil, err
	}
	if err := launchenv.Validate(opts.LaunchEnv); err != nil {
		return -1, nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	platform := strings.ToLower(strings.TrimSpace(opts.Platform))
	if platform != "ios" && platform != "android" && platform != "web" {
		return -1, nil, fmt.Errorf("platform must be 'ios', 'android', or 'web'")
	}
	if err := ValidateWebSessionStartOptions(opts); err != nil {
		return -1, nil, err
	}
	computerSessionID := strings.TrimSpace(opts.ComputerSessionID)
	if computerSessionID == "" {
		computerSessionID = strings.TrimSpace(opts.DefaultComputerSessionID)
	}
	var resolvedArtifact startdevice.ResolvedStartArtifact
	if platform == "web" && opts.WebURL == "" {
		var err error
		resolvedArtifact, err = m.PrepareWebStartArtifact(ctx, opts)
		if err != nil {
			return -1, nil, err
		}
		if resolvedArtifact.ArtifactKind == "web_bundle" && opts.ComputerSessionID == "" {
			computerSessionID = ""
		}
	}
	if err := ValidateComputerSessionStart(opts, platform, computerSessionID); err != nil {
		return -1, nil, err
	}
	if platform == "web" && opts.WebURL != "" {
		var err error
		resolvedArtifact, err = m.PrepareWebStartArtifact(ctx, opts)
		if err != nil {
			return -1, nil, err
		}
	}
	launchVars := opts.LaunchVars
	var inheritedLaunchConfigurationIDs []string
	if platform == "web" {
		launchVars = nil
	} else if strings.TrimSpace(opts.TestID) != "" && len(launchVars) > 0 {
		ui.PrintWarning("Ignoring --launch-var for test-backed device start; attached test launch vars will be used")
		launchVars = nil
	} else if strings.TrimSpace(opts.TestID) == "" {
		var err error
		inheritedLaunchConfigurationIDs, err = launchvars.LoadInheritedIDs(
			opts.DisableInheritedLaunchVars || computerSessionID != "",
		)
		if err != nil {
			return -1, nil, err
		}
	}

	idleTimeout := resolveIdleTimeout(opts.IdleTimeout)
	if platform == "web" && opts.IdleTimeout == 0 {
		idleTimeout = 10 * time.Minute
	}

	var traceHandoffCh chan *api.TraceHandoff
	if _, attached := api.TraceHandoffFromContext(ctx); !attached && m.apiClient != nil {
		traceHandoffCh = make(chan *api.TraceHandoff, 1)
		go func() {
			traceHandoffCh <- m.apiClient.ExportStartDeviceTraceHandoff(ctx)
		}()
	}

	testSelectsBuild := opts.TestID != "" && opts.AppID == "" && opts.BuildVersionID == "" && opts.AppURL == ""
	var resolvedLaunchConfigurationIDs []string
	if platform != "web" {
		artifactOptions := startdevice.StartArtifactOptions{
			AppID: opts.AppID, BuildVersionID: opts.BuildVersionID, AppURL: opts.AppURL, AppPackage: opts.AppPackage,
			BranchID: opts.BranchID, BranchName: opts.BranchName, BuildSelection: opts.BuildSelection,
			GitBranchName: opts.GitBranchName, HostedStart: computerSessionID != "",
		}
		if testSelectsBuild {
			artifactOptions.BranchID, artifactOptions.BranchName, artifactOptions.BuildSelection = "", "", ""
			artifactOptions.GitBranchName = ""
		}
		var launchConfigurationErr error
		var launchConfigurationWG sync.WaitGroup
		launchConfigurationWG.Add(1)
		go func() {
			defer launchConfigurationWG.Done()
			resolvedLaunchConfigurationIDs, launchConfigurationErr = startdevice.ResolveLaunchConfigurationSelection(
				ctx,
				m.apiClient,
				inheritedLaunchConfigurationIDs,
				launchVars,
				opts.LaunchArgSets,
			)
		}()
		var artifactResolver startdevice.ArtifactResolver = m.apiClient
		if opts.BuildVersionDetail != nil {
			memo := startdevice.NewBuildVersionDetailMemo(m.apiClient)
			memo.Remember(opts.BuildVersionID, opts.BuildVersionDetail)
			artifactResolver = memo
		}
		var artifactErr error
		if opts.ResolvedMobileArtifact != nil {
			resolvedArtifact = *opts.ResolvedMobileArtifact
		} else {
			resolvedArtifact, artifactErr = startdevice.ResolveStartArtifact(ctx, artifactResolver, artifactOptions)
		}
		launchConfigurationWG.Wait()
		if artifactErr != nil {
			return -1, nil, artifactErr
		}
		if launchConfigurationErr != nil {
			return -1, nil, launchConfigurationErr
		}
	}

	req := &api.StartDeviceRequest{
		Platform:     platform,
		IsSimulation: platform != "web" && strings.TrimSpace(opts.TestID) == "",
		Web:          opts.Web,
	}
	if platform == "web" {
		if req.Web == nil {
			req.Web = &api.DeviceWebOptions{}
		}
		req.SessionID = uuid.NewString()
	}
	if idleTimeout > 0 {
		req.IdleTimeoutSeconds = int(idleTimeout.Seconds())
	}
	if strings.TrimSpace(opts.TestID) != "" {
		req.TestID = strings.TrimSpace(opts.TestID)
	}
	if resolvedArtifact.AppID != "" {
		req.AppID = resolvedArtifact.AppID
	}
	if resolvedArtifact.BuildID != "" {
		req.BuildID = resolvedArtifact.BuildID
	}
	if testSelectsBuild {
		req.BranchID, req.BranchName = opts.BranchID, opts.BranchName
		req.BuildSelection = api.BuildSelectionMode(opts.BuildSelection)
		req.GitBranchName = opts.GitBranchName
	}
	if resolvedArtifact.AppURL != "" {
		req.AppURL = resolvedArtifact.AppURL
	}
	if strings.TrimSpace(opts.AppLink) != "" {
		req.AppLink = strings.TrimSpace(opts.AppLink)
	}
	if resolvedArtifact.AppPackage != "" {
		req.AppPackage = resolvedArtifact.AppPackage
	}
	if len(resolvedLaunchConfigurationIDs) > 0 {
		req.LaunchEnvVarIds = resolvedLaunchConfigurationIDs
	}
	if len(opts.LaunchEnv) > 0 {
		req.EnvVars = opts.LaunchEnv
		req.SecretEnvVarKeys = opts.SecretLaunchEnvKeys
	}
	if len(opts.LaunchArguments) > 0 {
		req.LaunchArguments = append([]string(nil), opts.LaunchArguments...)
	}
	if opts.SessionProfile.Runs() || computerSessionID == "" {
		req.SessionProfile, req.SessionProfileSource, req.SessionProfileFiles = opts.SessionProfile.Instruction, opts.SessionProfile.Source, opts.SessionProfile.Files
	}
	initialOrientation := strings.TrimSpace(opts.InitialOrientation)
	initialLocale := strings.TrimSpace(opts.InitialLocale)
	initialFontSize := strings.TrimSpace(opts.InitialFontSize)
	initialAppearance := strings.TrimSpace(opts.InitialAppearance)
	initialDisplaySize := strings.TrimSpace(opts.InitialDisplaySize)
	if err := api.CheckDeviceAccessibilitySettingsPlatform(platform, opts.InitialBoldText != nil, opts.InitialReduceMotion != nil, initialDisplaySize); err != nil {
		return -1, nil, err
	}
	initialBoldText := opts.InitialBoldText != nil && *opts.InitialBoldText
	initialReduceMotion := opts.InitialReduceMotion != nil && *opts.InitialReduceMotion
	initialIncreaseContrast := opts.InitialIncreaseContrast != nil && *opts.InitialIncreaseContrast
	var initialFoldState api.DeviceFoldState
	if value := strings.TrimSpace(opts.InitialFoldState); value != "" {
		parsed, err := api.ParseDeviceFoldState(strings.ToLower(value))
		if err != nil {
			return -1, nil, err
		}
		if err := api.CheckInitialFoldStateTarget(platform, opts.DeviceModel); err != nil {
			return -1, nil, err
		}
		initialFoldState = parsed
	}
	if opts.SkipAppInstall || initialOrientation != "" || initialLocale != "" || initialFontSize != "" || initialAppearance != "" || initialBoldText || initialReduceMotion || initialDisplaySize != "" || initialIncreaseContrast || initialFoldState != "" {
		executionMode := &api.DeviceExecutionModeConfig{
			SkipAppInstall: opts.SkipAppInstall,
		}
		if initialOrientation != "" {
			if initialOrientation != "portrait" && initialOrientation != "landscape" {
				return -1, nil, fmt.Errorf("initial orientation must be 'portrait' or 'landscape'")
			}
			executionMode.InitialOrientation = initialOrientation
		}
		if initialLocale != "" {
			executionMode.InitialLocale = initialLocale
		}
		if initialFontSize != "" {
			fontSize, err := api.ParseDeviceFontSize(initialFontSize, platform)
			if err != nil {
				return -1, nil, err
			}
			executionMode.InitialFontSize = fontSize
		}
		if initialAppearance != "" {
			appearance, err := api.ParseDeviceAppearance(initialAppearance)
			if err != nil {
				return -1, nil, err
			}
			executionMode.InitialAppearance = appearance
		}
		if initialDisplaySize != "" {
			displaySize, err := api.ParseDeviceDisplaySize(initialDisplaySize)
			if err != nil {
				return -1, nil, err
			}
			executionMode.InitialDisplaySize = displaySize
		}
		executionMode.InitialBoldText = initialBoldText
		executionMode.InitialReduceMotion = initialReduceMotion
		executionMode.InitialIncreaseContrast = initialIncreaseContrast
		executionMode.InitialFoldState = initialFoldState
		req.RunConfig = &api.DeviceRunConfig{
			ExecutionMode: executionMode,
		}
	}
	if opts.DiagnosticsMode != "" && platform != "web" {
		if !opts.DiagnosticsMode.Valid() {
			return -1, nil, fmt.Errorf("diagnostics mode must be fast or standard, got %q", opts.DiagnosticsMode)
		}
		if req.RunConfig == nil {
			req.RunConfig = &api.DeviceRunConfig{}
		}
		mode := opts.DiagnosticsMode
		req.RunConfig.DiagnosticsMode = &mode
	}
	if opts.DeviceModel != "" {
		req.DeviceModel = opts.DeviceModel
	}
	if opts.OsVersion != "" {
		req.OsVersion = opts.OsVersion
	}
	if opts.DeviceRunnerID != "" {
		req.DeviceRunnerID = strings.TrimSpace(opts.DeviceRunnerID)
	}
	if computerSessionID != "" {
		bareDevice := platform != "web" && req.AppID == "" && req.BuildID == ""
		if !bareDevice && (req.AppID == "" || req.BuildID == "") {
			return -1, nil, fmt.Errorf("a session inside a computer needs an app and one of its builds")
		}
		req.ComputerSessionID = computerSessionID
		req.Inference = opts.Inference
		req.AppURL, req.AppPackage = "", ""
	}

	startCtx := ctx
	if traceHandoffCh != nil {
		startCtx = api.WithTraceHandoff(ctx, <-traceHandoffCh)
	}
	warn := opts.OnWarning
	if warn == nil {
		warn = func(message string) { ui.PrintWarning("%s", message) }
	}
	if opts.DiagnosticsMode != "" && platform != "web" {
		for _, warning := range diagnosticsmode.Warnings(ctx, m.apiClient, opts.DiagnosticsMode) {
			warn(warning)
		}
	}
	if req.Inference != "" {
		if err := sessionprofile.RequireBackendCapability(ctx, m.apiClient, BackendCapabilityDeviceLocalInference, "--inference local"); err != nil {
			return -1, nil, err
		}
	}
	profile := opts.SessionProfile
	if err := profile.RequireHostedRun(ctx, m.apiClient); err != nil {
		return -1, nil, analytics.WithSafeDiagnostic(err, "session profile can't run on this backend")
	}
	resp, err := m.apiClient.StartDevice(startCtx, req)
	if wait, ok := hostedSlotSettlingWait(err, req.ComputerSessionID); ok {
		var refusal *api.APIError
		if errors.As(err, &refusal) && refusal.DetailString("error") == "computer_not_running" {
			warn(fmt.Sprintf("This computer is still starting; retrying once in %s", wait))
		} else {
			warn(fmt.Sprintf("This computer is still starting or stopping its other app session; retrying once in %s", wait))
		}
		select {
		case <-ctx.Done():
			return -1, nil, fmt.Errorf("failed to start device: %w", ctx.Err())
		case <-time.After(wait):
		}
		resp, err = m.apiClient.StartDevice(api.WithTraceHandoff(ctx, m.apiClient.ExportStartDeviceTraceHandoff(ctx)), req)
	}
	if refusal, ok := sessionprofile.AsRefusal(err); ok && req.SessionProfile != nil {
		return -1, nil, analytics.WithSafeDiagnostic(fmt.Errorf("failed to start device: session profile %s: %w", profile.Name(), refusal), "session profile refused: "+refusal.Code)
	}
	if err != nil {
		return -1, nil, fmt.Errorf("failed to start device: %w", err)
	}

	if resp.WorkflowRunId == nil || *resp.WorkflowRunId == (openapi_types.UUID{}) {
		errMsg := "no workflow run ID returned"
		if resp.Error != nil {
			errMsg = *resp.Error
		}
		if resp.BillingURL != "" {
			action := resp.BillingAction
			if action == "" {
				action = api.BillingActionAddCard
			}
			return -1, nil, fmt.Errorf("failed to start device: %w", &api.BillingRefusal{Message: errMsg, BillingURL: resp.BillingURL, BillingAction: action, UpgradeBenefits: resp.UpgradeBenefits, NoFreeMinutes: resp.NoFreeMinutes})
		}
		return -1, nil, fmt.Errorf("failed to start device: %s", errMsg)
	}

	workflowRunID := resp.WorkflowRunId.String()
	sessionID := ""
	if resp.SessionId != nil {
		sessionID = resp.SessionId.String()
	}
	traceID := ""
	if resp.TraceId != nil {
		traceID = strings.TrimSpace(*resp.TraceId)
	}
	if platform == "web" && sessionID != req.SessionID {
		return -1, nil, m.requestRuntimeStartCleanup(req.SessionID, fmt.Errorf("web start acknowledgement did not preserve its canonical session ID"))
	}
	acknowledged := resp.SessionProfile != nil && resp.SessionProfile.Name == profile.Name() ||
		!profile.Runs() && resp.SessionProfileName != nil && *resp.SessionProfileName == profile.Name()
	if profile.Name() != "" && !acknowledged {
		profileErr := analytics.WithSafeDiagnostic(fmt.Errorf("session profile %q: the Revyl backend started the session without it", profile.Name()), "session profile missing from start")
		return -1, nil, m.settleAfterSessionProfileError(platform, sessionID, workflowRunID, profileErr)
	}
	if opts.OnStartAccepted != nil {
		opts.OnStartAccepted(sessionID)
	}
	if queued := billingstatus.QueuedStart(resp.QueueNotice); queued != nil && opts.OnQueued != nil {
		opts.OnQueued(queued)
	}
	if report := resp.SessionProfile; report != nil {
		if report.MissingGitBranchName != nil {
			warn(fmt.Sprintf("Git has no branch %q, so session profile %s reads the repository's default branch instead", *report.MissingGitBranchName, report.Name))
		}
		if err := m.awaitSessionProfile(ctx, sessionID, *report, opts.OnSessionProfile); err != nil {
			return -1, nil, m.settleAfterSessionProfileError(platform, sessionID, workflowRunID, err)
		}
	}
	profileReadyDeadline := time.Time{}
	if profile.Runs() {
		profileReadyDeadline = time.Now().Add(profileDeviceReadyWaitTimeout)
	}
	autoGitBranchEnabled := resolvedArtifact.AutoGitBranchEnabled
	if autoGitBranchEnabled == nil {
		autoGitBranchEnabled = resp.AutoGitBranchEnabled
	}
	if platform == "web" {
		now := time.Now()
		session := &DeviceSession{Index: UnattachedSessionIndex, SessionID: sessionID, WorkflowRunID: workflowRunID, TraceID: traceID, Platform: "web", BuildID: resolvedArtifact.BuildID, BranchID: resolvedArtifact.BranchID, BranchName: resolvedArtifact.BranchName, BranchSource: resolvedArtifact.BranchSource, GitBranchName: resolvedArtifact.GitBranchName, AutoGitBranchEnabled: autoGitBranchEnabled, UsageNotice: resp.UsageNotice, StartedAt: now, LastActivity: now, IdleTimeout: idleTimeout, ViewerURL: fmt.Sprintf("%s/sessions/%s", config.GetAppURL(m.devMode), url.PathEscape(sessionID))}
		readyTimeout := deviceWorkerReadyTimeout
		if profile.Runs() {
			readyTimeout = time.Until(profileReadyDeadline)
		}
		frame, screenToken, err := m.waitForRuntimeReadyLocked(ctx, session, readyTimeout, opts.OnPhase, warn)
		if err != nil {
			if profile.Runs() {
				if reason, ended := m.checkSessionStatusOnFailure(session); ended {
					return -1, nil, m.workerStartFailureError(ctx, sessionID, errors.New(reason))
				}
				return -1, nil, m.settleAfterSessionProfileError(platform, sessionID, workflowRunID, m.workerStartFailureError(ctx, sessionID, err))
			}
			return -1, nil, m.requestRuntimeStartCleanup(sessionID, err)
		}
		session.DeviceReady = boolPointer(true)
		index, err := m.registerStartedSession(session)
		if err != nil {
			return -1, nil, m.requestRuntimeStartCleanup(sessionID, fmt.Errorf("web session registration failed: %w", err))
		}
		m.screenAnchors[index] = &screenAnchorState{ImageBytes: frame, RuntimeScreenToken: screenToken, SessionID: sessionID}
		return index, session, nil
	}

	workerURLTimeout := deviceWorkerReadyTimeout
	if profile.Runs() {
		workerURLTimeout = time.Until(profileReadyDeadline)
	}
	workerBaseURL, err := m.waitForWorkerURL(ctx, workflowRunID, sessionID, workerURLTimeout)
	if err != nil {
		startErr := m.workerStartFailureError(ctx, sessionID, err)
		if profile.Runs() {
			statusSession := &DeviceSession{SessionID: sessionID, WorkflowRunID: workflowRunID, Platform: platform}
			if reason, ended := m.checkSessionStatusOnFailure(statusSession); ended {
				return -1, nil, m.workerStartFailureError(ctx, sessionID, errors.New(reason))
			}
			return -1, nil, m.settleAfterSessionProfileError(platform, sessionID, workflowRunID, startErr)
		}
		_, _ = m.apiClient.CancelDevice(context.Background(), workflowRunID)
		return -1, nil, startErr
	}

	needsDeviceTargetDetail := sessionID != "" && (opts.DeviceModel == "" || opts.OsVersion == "" || devicetargets.IsBareRuntime(opts.OsVersion))
	type sessionDetailResult struct {
		detail *api.DeviceSessionDetail
		err    error
	}
	var prefetchedDetailCh chan sessionDetailResult
	if needsDeviceTargetDetail && m.apiClient != nil {
		prefetchedDetailCh = make(chan sessionDetailResult, 1)
		go func() {
			detailCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			detail, err := m.apiClient.GetDeviceSessionByID(detailCtx, sessionID)
			prefetchedDetailCh <- sessionDetailResult{detail: detail, err: err}
		}()
	}

	// The worker URL exists before the worker binds the device, and a model or
	// OS swap boots a new simulator before installing the app, so poll /health
	// until device_connected is true rather than for a fixed attempt count.
	tmpSession := &DeviceSession{WorkerBaseURL: workerBaseURL, WorkflowRunID: workflowRunID, TraceID: traceID}
	deviceReady := false
	var lastHealth workerHealthResponse
	pollStarted := time.Now()
	deadline := pollStarted.Add(deviceConnectWaitTimeout)
	if profile.Runs() {
		deadline = profileReadyDeadline
	}
	nextSessionCheck := pollStarted.Add(deviceSessionStateCheckDelay)
	var lastHealthErr error
	for {
		if health, err := m.healthCheckSession(tmpSession); err == nil {
			lastHealth = health
			deviceReady = true
			break
		} else {
			lastHealthErr = err
			if !errors.Is(err, errWorkerDeviceNotConnected) {
				if reason, ended := m.checkSessionStatusOnFailure(tmpSession); ended {
					return -1, nil, m.workerStartFailureError(ctx, sessionID, errors.New(reason))
				}
			}
		}
		if !time.Now().Before(nextSessionCheck) {
			reason, ended := m.checkSessionStatusOnFailure(tmpSession)
			if !ended && sessionID != "" {
				reason, ended = m.sessionStopRequested(ctx, sessionID)
			}
			if ended {
				startErr := m.workerStartFailureError(ctx, sessionID, errors.New(reason))
				_, _ = m.apiClient.CancelDevice(context.Background(), workflowRunID)
				return -1, nil, startErr
			}
			nextSessionCheck = time.Now().Add(deviceSessionStateCheckDelay)
		}
		if !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			_, _ = m.apiClient.CancelDevice(context.Background(), workflowRunID)
			return -1, nil, fmt.Errorf("cancelled while waiting for device to connect: %w", ctx.Err())
		case <-time.After(readinessPollInterval(time.Since(pollStarted))):
		}
	}
	if profile.Runs() && !deviceReady {
		if lastHealthErr == nil {
			lastHealthErr = errors.New("device did not report ready")
		}
		return -1, nil, m.settleAfterSessionProfileError(platform, sessionID, workflowRunID, m.workerStartFailureError(ctx, sessionID, lastHealthErr))
	}
	// Without a session profile, a device that never reported ready is not an
	// error: the worker exists, the session is addressable, and the device
	// commonly connects moments later.

	if sessionID == "" {
		ui.PrintWarning(
			"Device started but its session ID is not available yet, so this session cannot be "+
				"targeted by ID (workflow run %s). Run 'revyl device list --json' to look it up.",
			workflowRunID,
		)
	}
	appURL := config.GetAppURL(m.devMode)
	viewerURL := ""
	if sessionID != "" {
		viewerURL = fmt.Sprintf("%s/sessions/%s", appURL, url.PathEscape(sessionID))
	}

	branchSource, gitBranchName := resolvedArtifact.BranchSource, resolvedArtifact.GitBranchName
	if branchSource == "" && resp.BranchSource != nil {
		branchSource, gitBranchName = *resp.BranchSource, ""
		if resp.GitBranchName != nil {
			gitBranchName = *resp.GitBranchName
		}
	}
	now := time.Now()
	session := &DeviceSession{
		BranchSource: branchSource, GitBranchName: gitBranchName,
		AutoGitBranchEnabled: autoGitBranchEnabled,
		UsageNotice:          resp.UsageNotice,
		BuildID:              resolvedArtifact.BuildID, BranchID: resolvedArtifact.BranchID, BranchName: resolvedArtifact.BranchName,
		SessionID:     sessionID,
		WorkflowRunID: workflowRunID,
		TraceID:       traceID,
		WorkerBaseURL: workerBaseURL,
		ViewerURL:     viewerURL,
		Platform:      platform,
		DeviceModel:   opts.DeviceModel,
		OsVersion:     opts.OsVersion,
		StartedAt:     now,
		LastActivity:  now,
		IdleTimeout:   idleTimeout,
	}
	if sessionID != "" && (session.DeviceModel == "" || session.OsVersion == "" || devicetargets.IsBareRuntime(session.OsVersion)) {
		var detail *api.DeviceSessionDetail
		var detailErr error
		if prefetchedDetailCh != nil {
			res := <-prefetchedDetailCh
			detail, detailErr = res.detail, res.err
		}
		if detailErr != nil || detail == nil || detail.DeviceModel == nil || detail.OsVersion == nil || devicetargets.IsBareRuntime(stringValue(detail.OsVersion)) {
			detailCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			detail, detailErr = m.apiClient.GetDeviceSessionByID(detailCtx, sessionID)
			cancel()
		}
		if detailErr == nil && detail != nil {
			applyBackendDeviceTarget(session, detail.DeviceModel, detail.OsVersion)
		} else if detailErr != nil {
			ui.PrintDebug("could not read session %s's device model and OS version: %v", shortPrefix(sessionID, 8), detailErr)
		}
	}

	session.DeviceReady = boolPointer(deviceReady)
	if deviceReady {
		session.ScreenWidth = lastHealth.ScreenWidth
		session.ScreenHeight = lastHealth.ScreenHeight
	}

	idx, err := m.registerStartedSession(session)
	if err != nil {
		_, _ = m.apiClient.CancelDevice(context.Background(), workflowRunID)
		return -1, nil, fmt.Errorf("device started but session registration failed: %w", err)
	}

	return idx, session, nil
}

// hostedSessionProfileSetupBudget is a hosted run's whole setup time,
// HOSTED_SESSION_PROFILE_SETUP_SECONDS in cognisim_schemas, which a start
// waits out from when the run starts when its backend reports no setup deadline.
const hostedSessionProfileSetupBudget = 15 * time.Minute

// sessionProfileSetupDeadlineSettlement is how long past a run's setup deadline
// a start keeps waiting to see how the run ended: the session's worker ends the
// session at the deadline, and Revyl reconciles timed-out work once a minute.
const sessionProfileSetupDeadlineSettlement = 2 * time.Minute

// sessionProfileBadReadLimit is how many reads in a row that refuse the
// session or omit its profile end a profile wait.
const sessionProfileBadReadLimit = 3

// awaitSessionProfile polls the session until its hosted profile run
// succeeds, reporting each new status to onStatus. A pending run waits as long
// as a queued device does; once the run reports its setup deadline the wait
// ends sessionProfileSetupDeadlineSettlement after it, and a running run from
// a backend that reports none waits hostedSessionProfileSetupBudget plus that.
// The caller stops the session when it returns an error.
func (m *DeviceSessionManager) awaitSessionProfile(ctx context.Context, sessionID string, report api.SessionProfileReport, onStatus func(api.SessionProfileReport)) error {
	deadline := time.Now().Add(deviceWorkerReadyTimeout)
	var lastStatus api.SessionProfileReportStatus
	badReads := 0
	for {
		if report.SessionProfileSetupDeadlineAt != nil {
			deadline = report.SessionProfileSetupDeadlineAt.Add(sessionProfileSetupDeadlineSettlement)
		}
		if report.Status != lastStatus {
			lastStatus = report.Status
			if report.Status == api.SessionProfileReportStatusRunning && report.SessionProfileSetupDeadlineAt == nil {
				deadline = time.Now().Add(hostedSessionProfileSetupBudget + sessionProfileSetupDeadlineSettlement)
			}
			if onStatus != nil {
				onStatus(report)
			}
		}
		switch report.Status {
		case api.SessionProfileReportStatusSucceeded:
			return nil
		case api.SessionProfileReportStatusFailed:
			reason := "its script didn't succeed"
			if report.FailureReason != nil && strings.TrimSpace(*report.FailureReason) != "" {
				reason = strings.TrimSpace(*report.FailureReason)
			}
			if m.sessionProfileRunEndedBeforeScript(ctx, sessionID, report) {
				return &sessionProfileRunFailure{err: m.workerStartFailureError(ctx, sessionID, errors.New(reason))}
			}
			return &sessionProfileRunFailure{err: analytics.WithSafeDiagnostic(fmt.Errorf("session profile %s failed: %s", report.Name, reason), "session profile failed: script failed")}
		}
		if !time.Now().Before(deadline) {
			return analytics.WithSafeDiagnostic(fmt.Errorf("session profile %s is still %s after waiting for it", report.Name, report.Status), "session profile wait ended")
		}
		select {
		case <-ctx.Done():
			return analytics.WithSafeDiagnostic(fmt.Errorf("cancelled while session profile %s was %s: %w", report.Name, report.Status, ctx.Err()), "session profile wait cancelled")
		case <-time.After(deviceHealthPollDelay):
		}
		detail, err := m.apiClient.GetDeviceSessionByID(ctx, sessionID)
		var apiErr *api.APIError
		var badRead error
		switch {
		case errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != http.StatusTooManyRequests:
			badRead = analytics.WithSafeDiagnostic(fmt.Errorf("could not read session profile %s's status: %w", report.Name, err), "session profile status unreadable")
		case err != nil:
			continue
		case detail.SessionProfile == nil:
			badRead = analytics.WithSafeDiagnostic(fmt.Errorf("session profile %s: Revyl stopped reporting it, so it may not have run", report.Name), "session profile missing from status")
		}
		if badRead != nil {
			badReads++
			if badReads >= sessionProfileBadReadLimit {
				return badRead
			}
			continue
		}
		badReads = 0
		report = *detail.SessionProfile
		switch strings.ToLower(detail.Status) {
		case "completed", "cancelled", "failed", "timeout":
			if report.Status != api.SessionProfileReportStatusSucceeded && report.Status != api.SessionProfileReportStatusFailed {
				return analytics.WithSafeDiagnostic(fmt.Errorf("the session ended (%s) before session profile %s finished", strings.ToLower(detail.Status), report.Name), "session profile failed: session ended")
			}
		}
	}
}

func (m *DeviceSessionManager) sessionProfileRunEndedBeforeScript(
	ctx context.Context,
	sessionID string,
	report api.SessionProfileReport,
) bool {
	const cancelledBeforeScriptOutcome = "cancelled_before_script_execution"
	if report.Outcome != nil && string(*report.Outcome) == cancelledBeforeScriptOutcome {
		return true
	}
	if sessionID == "" || report.Outcome != nil {
		return false
	}
	detailCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	detail, err := m.apiClient.GetDeviceSessionByID(detailCtx, sessionID)
	if err != nil {
		return false
	}
	switch strings.ToLower(detail.Status) {
	case "completed", "cancelled", "failed", "timeout":
		return true
	default:
		return false
	}
}

func (m *DeviceSessionManager) registerStartedSession(session *DeviceSession) (int, error) {
	previousActiveIndex := m.activeIndex
	previousNextIndex := m.nextIndex
	idx := m.nextIndex
	m.nextIndex++
	session.Index = idx
	m.sessions[idx] = session
	if m.ownedSessions == nil {
		m.ownedSessions = make(map[int]bool)
	}
	m.ownedSessions[idx] = true
	delete(m.idleTimerDisabled, idx)

	if m.activeIndex < 0 || len(m.sessions) == 1 {
		m.activeIndex = idx
	}

	if err := m.persistSessionsWithMutation(sessionCacheMutation{
		addedSessions:   []*DeviceSession{session},
		startedSession:  session,
		selectedSession: session,
	}); err != nil {
		delete(m.sessions, idx)
		delete(m.sessions, session.Index)
		delete(m.ownedSessions, idx)
		delete(m.ownedSessions, session.Index)
		delete(m.idleTimerDisabled, idx)
		delete(m.idleTimerDisabled, session.Index)
		m.activeIndex = previousActiveIndex
		m.nextIndex = previousNextIndex
		return -1, err
	}

	idx = session.Index
	m.resetIdleTimerForSessionLocked(idx, context.Background())

	return idx, nil
}

type sessionProfileRunFailure struct {
	err error
}

func (e *sessionProfileRunFailure) Error() string {
	return e.err.Error()
}

func (e *sessionProfileRunFailure) Unwrap() error {
	return e.err
}

// settleAfterSessionProfileError preserves the worker's failed status for a
// failed session profile run; other profile-start failures are stopped here.
func (m *DeviceSessionManager) settleAfterSessionProfileError(platform, sessionID, workflowRunID string, profileErr error) error {
	var profileFailure *sessionProfileRunFailure
	if errors.As(profileErr, &profileFailure) {
		return profileErr
	}
	var stopErr error
	if platform == "web" {
		ctx, cancel := context.WithTimeout(context.Background(), failedStartCleanupTimeout)
		defer cancel()
		_, stopErr = m.apiClient.StopDeviceSession(ctx, sessionID)
	} else {
		_, stopErr = m.apiClient.CancelDevice(context.Background(), workflowRunID)
	}
	if stopErr != nil {
		return fmt.Errorf("%w; %s", profileErr, failedStartCleanupHint(sessionID, stopErr))
	}
	return fmt.Errorf("%w, so the session was stopped", profileErr)
}

func (m *DeviceSessionManager) requestRuntimeStartCleanup(sessionID string, startErr error) error {
	ctx, cancel := context.WithTimeout(context.Background(), failedStartCleanupTimeout)
	defer cancel()
	if _, err := m.apiClient.StopDeviceSession(ctx, sessionID); err != nil {
		return fmt.Errorf("%w; %s", startErr, failedStartCleanupHint(sessionID, err))
	}
	return startErr
}

// failedStartCleanupHint says what is known about the stop a failed start
// requested: accepted but unconfirmed, unanswered in time, or refused.
func failedStartCleanupHint(sessionID string, stopErr error) string {
	var pending *api.DeviceSessionStopPendingError
	switch {
	case errors.As(stopErr, &pending):
		return fmt.Sprintf("Revyl accepted the stop of session %s but hasn't confirmed its cleanup; check 'revyl device list --json' or retry 'revyl device stop -s %s'", sessionID, sessionID)
	case errors.Is(stopErr, context.DeadlineExceeded):
		return fmt.Sprintf("the stop of session %s was requested but not confirmed within %s; check 'revyl device list --json' or retry 'revyl device stop -s %s'", sessionID, failedStartCleanupTimeout, sessionID)
	}
	return fmt.Sprintf("cleanup request failed; run 'revyl device stop -s %s'", sessionID)
}

var errWebRuntimeStateUnpublished = errors.New("web session has not published its admitted running runtime state")

func (m *DeviceSessionManager) readRuntimeReadyLocked(ctx context.Context, session *DeviceSession) ([]byte, string, error) {
	detail, err := m.apiClient.GetDeviceSessionByID(ctx, session.SessionID)
	if err != nil {
		return nil, "", err
	}
	if detail.ID != session.SessionID || !isWebSessionDetail(detail) {
		return nil, "", fmt.Errorf("web control requires the requested Web session")
	}
	switch detail.Status {
	case "failed", "completed", "cancelled", "timeout", "stopping":
		return nil, "", webSessionEndedBeforeReadyError(detail)
	case "running":
		if detail.ViewerLookupTimedOut || (stringValue(detail.ViewerKind) == "" && detail.WorkflowRunID == nil) {
			return nil, "", &WorkerHTTPError{StatusCode: 503, Path: "/screenshot", Code: "not_ready"}
		}
		if stringValue(detail.ViewerKind) != string(api.DeviceSessionDetailResponseViewerKindWhep) || detail.WorkflowRunID == nil || *detail.WorkflowRunID == "" || (session.WorkflowRunID != "" && session.WorkflowRunID != *detail.WorkflowRunID) {
			return nil, "", errWebRuntimeStateUnpublished
		}
	case "queued", "starting":
		return nil, "", &WorkerHTTPError{StatusCode: 503, Path: "/screenshot", Code: "not_ready"}
	default:
		return nil, "", fmt.Errorf("web session returned an invalid lifecycle state")
	}
	session.WorkflowRunID = *detail.WorkflowRunID
	frame, status, screenToken, err := m.apiClient.ProxyWorkerRequestWithScreenToken(ctx, session.WorkflowRunID, "screenshot?fresh=1", nil, true)
	if err == nil && status == http.StatusUnprocessableEntity {
		frame, status, screenToken, err = m.apiClient.ProxyWorkerRequestWithScreenToken(ctx, session.WorkflowRunID, "screenshot", nil, true)
	}
	if err != nil {
		return nil, "", fmt.Errorf("web screenshot observation unavailable")
	}
	if status >= 400 {
		return nil, "", &WorkerHTTPError{StatusCode: status, Path: "/screenshot", Code: "not_ready"}
	}
	width, height, valid := pngDimensions(frame)
	if status != 200 || screenToken == "" || !valid || width > 11520 || height > 6480 {
		return nil, "", fmt.Errorf("web screenshot observation omitted a valid PNG or screen_token")
	}
	applyBackendRuntimeInfo(session, detail)
	session.ScreenWidth, session.ScreenHeight = width, height
	session.WorkerBaseURL, session.WhepURL = "", nil
	return frame, screenToken, nil
}

func readinessPollInterval(elapsed time.Duration) time.Duration {
	if elapsed < 10*time.Second {
		return 75 * time.Millisecond
	}
	if elapsed < 25*time.Second {
		return 150 * time.Millisecond
	}
	if elapsed < time.Minute {
		return 500 * time.Millisecond
	}
	return 2 * time.Second
}

func (m *DeviceSessionManager) waitForRuntimeReadyLocked(ctx context.Context, session *DeviceSession, timeout time.Duration, onPhase func(string), warn func(string)) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if onPhase != nil {
		onPhase("initializing")
	}
	pollStarted := time.Now()
	var badGatewaySince, runtimeEndedSince time.Time
	badGatewayNoticed := false
	awaitRecordedEnd := func(cause error) error {
		if runtimeEndedSince.IsZero() {
			runtimeEndedSince = time.Now()
		} else if endingFor := time.Since(runtimeEndedSince); endingFor >= webReadinessRuntimeEndedTolerance {
			return fmt.Errorf("web runtime ended and the session didn't record why within %v: %w", endingFor.Round(time.Second), cause)
		}
		return nil
	}
	for {
		frame, screenToken, err := m.readRuntimeReadyLocked(ctx, session)
		if err == nil {
			if onPhase != nil {
				onPhase("ready")
			}
			return frame, screenToken, nil
		}
		var workerErr *WorkerHTTPError
		switch {
		case errors.Is(err, errWebRuntimeStateUnpublished) && !runtimeEndedSince.IsZero():
			if endErr := awaitRecordedEnd(err); endErr != nil {
				return nil, "", endErr
			}
		case !errors.As(err, &workerErr):
			return nil, "", err
		case workerErr.StatusCode == http.StatusServiceUnavailable:
			badGatewaySince = time.Time{}
		case workerErr.StatusCode == http.StatusNotFound || workerErr.StatusCode == http.StatusConflict:
			badGatewaySince = time.Time{}
			if endErr := awaitRecordedEnd(err); endErr != nil {
				return nil, "", endErr
			}
		case workerErr.StatusCode == http.StatusBadGateway:
			if badGatewaySince.IsZero() {
				badGatewaySince = time.Now()
				if !badGatewayNoticed {
					badGatewayNoticed = true
					warn(fmt.Sprintf("Web runtime answered HTTP 502; retrying for up to %v", webReadinessBadGatewayTolerance))
				}
			} else if failingFor := time.Since(badGatewaySince); failingFor >= webReadinessBadGatewayTolerance {
				return nil, "", fmt.Errorf("web runtime kept answering HTTP 502 for %v: %w", failingFor.Round(time.Second), err)
			}
		default:
			return nil, "", err
		}
		select {
		case <-ctx.Done():
			return nil, "", fmt.Errorf("web readiness observation timed out or was cancelled: %w", ctx.Err())
		case <-time.After(readinessPollInterval(time.Since(pollStarted))):
		}
	}
}

func (m *DeviceSessionManager) StopSession(ctx context.Context, index int) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	session, ok := m.sessions[index]
	if !ok {
		return fmt.Errorf("no session at index %d", index)
	}

	removedSession := sessionCacheIdentityFor(session)
	cancelErr := m.stopSessionAtIndexLocked(ctx, index, session)
	mutation := sessionCacheMutation{}
	if cancelErr == nil {
		mutation.removedSessions = []sessionCacheIdentity{removedSession}
		mutation.endedSessions = []*EndedSession{locallyEndedSession(session, index, EndedSessionStopped)}
	}
	m.persistSessionsWithMutation(mutation)
	return cancelErr
}

// StopResolvedSession stops an already-resolved session and releases the device.
// Sessions resolved by durable ID carry UnattachedSessionIndex and have no entry
// in the local index map, so they are torn down through the backend directly
// without disturbing local session state.
func (m *DeviceSessionManager) StopResolvedSession(ctx context.Context, session *DeviceSession) error {
	if session == nil {
		return fmt.Errorf("no session resolved to stop")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, tracked := m.sessions[session.Index]; tracked {
		removedSession := sessionCacheIdentityFor(session)
		stoppedIndex := session.Index
		cancelErr := m.stopSessionAtIndexLocked(ctx, stoppedIndex, session)
		mutation := sessionCacheMutation{}
		if cancelErr == nil {
			mutation.removedSessions = []sessionCacheIdentity{removedSession}
			mutation.endedSessions = []*EndedSession{locallyEndedSession(session, stoppedIndex, EndedSessionStopped)}
		}
		m.persistSessionsWithMutation(mutation)
		return cancelErr
	}

	if m.apiClient == nil {
		return fmt.Errorf("no API client configured")
	}
	var resp *api.CancelDeviceResponse
	var err error
	if session.Platform == "web" && session.SessionID == "" {
		return fmt.Errorf("web stop requires its canonical session ID")
	}
	if (session.Platform == "web" || session.WorkflowRunID == "") && session.SessionID != "" {
		resp, err = m.apiClient.StopDeviceSession(ctx, session.SessionID)
	} else {
		resp, err = m.apiClient.CancelDevice(ctx, session.WorkflowRunID)
	}
	if err != nil {
		ui.PrintDebug("CancelDevice failed for %s: %v", session.WorkflowRunID, err)
		return fmt.Errorf("backend cancel failed: %w", err)
	}
	ui.PrintDebug("CancelDevice succeeded for %s: %s", session.WorkflowRunID, resp.Message)

	// Drop boot-time before_session secrets once the session is gone so a
	// later auth refresh cannot reuse another session's token by ID collision.
	_ = beforesession.ClearSessionValues(m.workDir, session.SessionID)
	if err := sessionprofile.ClearAppliedProfile(m.workDir, session.SessionID); err != nil {
		ui.PrintWarning("%v", err)
	}
	return nil
}

type DeviceSessionStopResult struct {
	SessionIndex    int    `json:"session_index"`
	SessionID       string `json:"session_id"`
	WorkflowRunID   string `json:"workflow_run_id"`
	RequestAccepted bool   `json:"request_accepted"`
	SessionSettled  bool   `json:"session_settled"`
	DeviceReleased  bool   `json:"device_released"`
	Error           string `json:"error,omitempty"`
}

type DeviceSessionStopBatchResult struct {
	RequestAccepted bool                      `json:"request_accepted"`
	SessionSettled  bool                      `json:"session_settled"`
	DeviceReleased  bool                      `json:"device_released"`
	Results         []DeviceSessionStopResult `json:"results"`
	// NotStartedHereSessionIDs are live sessions left running because this
	// directory neither started nor selected them.
	NotStartedHereSessionIDs []string `json:"not_started_here_session_ids,omitempty"`
}

const stopAllSessionsConcurrency = 8

// StopAllSessions stops the sessions this directory started or selected,
// retains pending ones, and returns errors only for failed requests. Other
// sessions on the account are left running and listed, since another agent
// sharing the API key may be using them.
func (m *DeviceSessionManager) StopAllSessions(ctx context.Context) (DeviceSessionStopBatchResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	result := DeviceSessionStopBatchResult{
		RequestAccepted: true, SessionSettled: true, DeviceReleased: true,
		Results: make([]DeviceSessionStopResult, 0, len(m.sessions)),
	}
	var stopErrors []error
	removedSessions := make([]sessionCacheIdentity, 0, len(m.sessions))
	endedSessions := make([]*EndedSession, 0, len(m.sessions))
	indices := make([]int, 0, len(m.sessions))
	for idx := range m.sessions {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	ownIndices := indices[:0]
	for _, idx := range indices {
		if m.startedOrSelectedHereLocked(m.sessions[idx]) {
			ownIndices = append(ownIndices, idx)
		} else {
			result.NotStartedHereSessionIDs = append(result.NotStartedHereSessionIDs, m.sessions[idx].SessionID)
		}
	}
	indices = ownIndices
	stopErrsByPosition, stopRequestedByPosition := m.requestSessionStopsLocked(ctx, indices)
	for position, idx := range indices {
		session := m.sessions[idx]
		identity := sessionCacheIdentityFor(session)
		outcome := DeviceSessionStopResult{
			SessionIndex: idx, SessionID: session.SessionID, WorkflowRunID: session.WorkflowRunID,
			RequestAccepted: true, SessionSettled: true, DeviceReleased: true,
		}
		err := stopErrsByPosition[position]
		if stopRequestedByPosition[position] {
			err = m.applySessionStopLocked(idx, session, err)
		}
		if err != nil {
			var pending *api.DeviceSessionStopPendingError
			if errors.As(err, &pending) {
				outcome.SessionSettled = pending.Response.SessionSettled != nil && *pending.Response.SessionSettled
				outcome.DeviceReleased = pending.Response.DeviceReleased != nil && *pending.Response.DeviceReleased
			} else {
				outcome.RequestAccepted = false
				outcome.SessionSettled = false
				outcome.DeviceReleased = false
				outcome.Error = err.Error()
				stopErrors = append(stopErrors, err)
			}
		} else {
			removedSessions = append(removedSessions, identity)
			endedSessions = append(endedSessions, locallyEndedSession(session, idx, EndedSessionStopped))
		}
		result.RequestAccepted = result.RequestAccepted && outcome.RequestAccepted
		result.SessionSettled = result.SessionSettled && outcome.SessionSettled
		result.DeviceReleased = result.DeviceReleased && outcome.DeviceReleased
		result.Results = append(result.Results, outcome)
	}
	if len(m.sessions) == 0 {
		m.nextIndex = 0
	}
	m.persistSessionsWithMutation(sessionCacheMutation{
		removedSessions: removedSessions,
		endedSessions:   endedSessions,
		resetNextIndex:  len(m.sessions) == 0,
	})
	return result, errors.Join(stopErrors...)
}

// requestSessionStopsLocked stops the idle timers of the sessions at indices
// and sends their backend stop requests concurrently, returning per-position
// errors and whether a stop request was sent. Caller must hold m.mu and apply
// the outcomes with applySessionStopLocked.
func (m *DeviceSessionManager) requestSessionStopsLocked(ctx context.Context, indices []int) ([]error, []bool) {
	stopErrsByPosition := make([]error, len(indices))
	stopRequestedByPosition := make([]bool, len(indices))
	var stopWG sync.WaitGroup
	stopSem := make(chan struct{}, stopAllSessionsConcurrency)
	for position, idx := range indices {
		session := m.sessions[idx]
		m.stopIdleTimerLocked(idx)
		if err := m.checkSessionStoppable(session); err != nil {
			stopErrsByPosition[position] = err
			continue
		}
		stopRequestedByPosition[position] = true
		stopWG.Add(1)
		go func(position int, session *DeviceSession) {
			defer stopWG.Done()
			stopSem <- struct{}{}
			defer func() { <-stopSem }()
			stopErrsByPosition[position] = m.requestSessionStop(ctx, session)
		}(position, session)
	}
	stopWG.Wait()
	return stopErrsByPosition, stopRequestedByPosition
}

func (m *DeviceSessionManager) StopOwnedSessions(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	var firstErr error
	removedSessions := make([]sessionCacheIdentity, 0, len(m.ownedSessions))
	endedSessions := make([]*EndedSession, 0, len(m.ownedSessions))
	indices := make([]int, 0, len(m.ownedSessions))
	for idx := range m.sessions {
		if m.ownedSessions[idx] {
			indices = append(indices, idx)
		}
	}
	sort.Ints(indices)
	stopErrsByPosition, stopRequestedByPosition := m.requestSessionStopsLocked(ctx, indices)
	for position, idx := range indices {
		session := m.sessions[idx]
		identity := sessionCacheIdentityFor(session)
		err := stopErrsByPosition[position]
		if stopRequestedByPosition[position] {
			err = m.applySessionStopLocked(idx, session, err)
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			removedSessions = append(removedSessions, identity)
			endedSessions = append(endedSessions, locallyEndedSession(session, idx, EndedSessionStopped))
		}
	}
	m.persistSessionsWithMutation(sessionCacheMutation{
		removedSessions: removedSessions,
		endedSessions:   endedSessions,
	})
	return firstErr
}

func (m *DeviceSessionManager) GetActive() *DeviceSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.activeSessionLocked()
}

// activeSessionLocked returns the active session only while it belongs to this
// directory, so a session another agent started is never reported as active.
func (m *DeviceSessionManager) activeSessionLocked() *DeviceSession {
	session, ok := m.sessions[m.activeIndex]
	if !ok || !m.startedOrSelectedHereLocked(session) {
		return nil
	}
	return session
}

func (m *DeviceSessionManager) GetSession(index int) *DeviceSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessions[index]
}

func (m *DeviceSessionManager) SetActive(index int) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.sessions[index]; !ok {
		return fmt.Errorf("no session at index %d", index)
	}
	previousActiveIndex := m.activeIndex
	m.activeIndex = index
	if err := m.persistSessionsWithMutation(sessionCacheMutation{selectedSession: m.sessions[index]}); err != nil {
		m.activeIndex = previousActiveIndex
		return fmt.Errorf("could not save the selected session: %w", err)
	}
	return nil
}

func (m *DeviceSessionManager) ListSessions() []*DeviceSession {
	m.mu.RLock()
	defer m.mu.RUnlock()

	result := make([]*DeviceSession, 0, len(m.sessions))
	indices := make([]int, 0, len(m.sessions))
	for idx := range m.sessions {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		result = append(result, m.sessions[idx])
	}
	return result
}

func SessionDisplayLabel(session *DeviceSession) string {
	if !strings.EqualFold(strings.TrimSpace(session.Platform), "web") {
		if strings.TrimSpace(session.Platform) == "" {
			return "Unknown"
		}
		return session.Platform
	}

	label := "Web · Chrome"
	if appName := strings.TrimSpace(session.AppName); appName != "" {
		label += " · " + appName
	}
	return label
}

func (m *DeviceSessionManager) ActiveIndex() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.activeSessionLocked() == nil {
		return -1
	}
	return m.activeIndex
}

func (m *DeviceSessionManager) SessionCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

func (m *DeviceSessionManager) ResolveSession(index int) (*DeviceSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.resolveSessionLocked(index)
}

func (m *DeviceSessionManager) resolveSessionLocked(index int) (*DeviceSession, error) {
	if index >= 0 {
		s, ok := m.sessions[index]
		if !ok {
			if other := m.sessionElsewhereAtIndexLocked(index); other != nil && !m.runsOnOtherBackend(other) {
				return nil, &SessionLookupError{
					Reason:  SessionLookupInOtherOrganization,
					Index:   index,
					message: fmt.Sprintf("session %d (%s %s) runs in another organization, %s; switch to it with 'revyl org switch %s'", index, other.Platform, shortPrefix(other.SessionID, 8), other.OrgID, other.OrgID),
				}
			} else if other != nil {
				return nil, &SessionLookupError{
					Reason:  SessionLookupOnOtherBackend,
					Index:   index,
					message: fmt.Sprintf("no session at index %d on %s. Session %d (%s %s) runs on %s; run this command against that backend, for example with REVYL_BACKEND_URL=%s", index, m.backendOrigin(), index, other.Platform, shortPrefix(other.SessionID, 8), other.BackendOrigin, other.BackendOrigin),
				}
			}
			guidance := m.nextStep(nextStepListSessions)
			if ended := m.endedSessionAtIndexLocked(index); ended != nil {
				guidance = m.endedSessionGuidance(ended)
				if len(m.sessions) > 0 {
					guidance = fmt.Sprintf("%s. %s", capitalizeFirst(ended.describe(time.Now())), m.nextStep(nextStepListSessions))
				}
			}
			return nil, &SessionLookupError{
				Reason:  SessionLookupIndexNotFound,
				Index:   index,
				message: fmt.Sprintf("no session at index %d. %s", index, guidance),
			}
		}
		return s, nil
	}

	choice, err := m.untargetedSessionLocked()
	if err != nil {
		return nil, err
	}
	return choice.Session, nil
}

func (m *DeviceSessionManager) noActiveSessionsErrorLocked() error {
	guidance := m.nextStep(nextStepStartSession)
	if len(m.endedSessions) > 0 {
		guidance = m.endedSessionGuidance(m.endedSessions[0])
	}
	return &SessionLookupError{
		Reason:  SessionLookupNoActiveSessions,
		Index:   -1,
		message: "no active device sessions. " + guidance,
	}
}

type SessionLookupReason int

const (
	SessionLookupNoActiveSessions SessionLookupReason = iota + 1
	SessionLookupIndexNotFound
	SessionLookupNoneStartedHere
	SessionLookupOnOtherBackend
	SessionLookupInOtherOrganization
)

// SessionLookupError reports a ResolveSession failure. Its message keeps the
// established prefixes ("no active device sessions", "no session at index N")
// that MCP clients and scripts already match on.
type SessionLookupError struct {
	Reason  SessionLookupReason
	Index   int
	message string
}

func (e *SessionLookupError) Error() string {
	return e.message
}

// InventoryConfirmed reports whether SyncSessions has successfully read the backend active-session list.
func (m *DeviceSessionManager) InventoryConfirmed() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.inventoryConfirmed
}

// UnreachableSessionIDs returns session IDs from the last SyncSessions that had no ready worker or failed health checks.
func (m *DeviceSessionManager) UnreachableSessionIDs() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, len(m.unreachableSessions))
	for _, session := range m.unreachableSessions {
		ids = append(ids, session.SessionID)
	}
	return ids
}

func (m *DeviceSessionManager) UnreachableSessions() []DeviceSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]DeviceSession(nil), m.unreachableSessions...)
}

func unreachableSessionFrom(bs api.ActiveDeviceSessionItem) DeviceSession {
	session := DeviceSession{
		Index:         UnattachedSessionIndex,
		SessionID:     bs.Id,
		Platform:      bs.Platform,
		BackendStatus: bs.Status,
	}
	applyBackendComputerSession(&session, bs)
	switch {
	case bs.StartedAt != nil:
		session.StartedAt = *bs.StartedAt
	case bs.CreatedAt != nil:
		session.StartedAt = *bs.CreatedAt
	}
	return session
}

// ResetIdleTimer resets the local idle timer for a tracked session index.
func (m *DeviceSessionManager) ResetIdleTimer(index int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	session, ok := m.sessions[index]
	if !ok {
		return
	}

	session.LastActivity = time.Now()
	m.resetIdleTimerForSessionLocked(index, context.Background())
	m.persistSessionsWithMutation(sessionCacheMutation{
		updatedSessions: []*DeviceSession{session},
	})
}

// StopIdleTimer disables manager-owned idle enforcement without stopping the
// session. Used by `revyl dev` to delegate idle timeout enforcement to the
// worker process, which has accurate cross-source activity tracking.
func (m *DeviceSessionManager) StopIdleTimer(index int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[index]; !ok {
		return
	}
	if m.idleTimerDisabled == nil {
		m.idleTimerDisabled = make(map[int]bool)
	}
	m.idleTimerDisabled[index] = true
	if timer, ok := m.idleTimers[index]; ok {
		timer.Stop()
		delete(m.idleTimers, index)
	}
}

func (m *DeviceSessionManager) MarkScreenshotAnchor(index int) string {
	return m.MarkScreenshotAnchorWithImage(index, nil)
}

func (m *DeviceSessionManager) MarkScreenshotAnchorWithImage(index int, imageBytes []byte) string {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.sessions[index]; !ok && (m.screenAnchors[index] == nil || m.screenAnchors[index].RuntimeScreenToken == "") {
		return ""
	}
	if m.screenAnchors == nil {
		m.screenAnchors = make(map[int]*screenAnchorState)
	}

	token := fmt.Sprintf("screen-%d-%d", index, time.Now().UnixNano())
	runtimeToken := ""
	sessionID := ""
	if anchor := m.screenAnchors[index]; anchor != nil && bytes.Equal(anchor.ImageBytes, imageBytes) {
		runtimeToken = anchor.RuntimeScreenToken
		sessionID = anchor.SessionID
	}
	imageCopy := make([]byte, len(imageBytes))
	copy(imageCopy, imageBytes)
	m.screenAnchors[index] = &screenAnchorState{
		Token:              token,
		ImageBytes:         imageCopy,
		RuntimeScreenToken: runtimeToken,
		SessionID:          sessionID,
	}
	return token
}

func (m *DeviceSessionManager) ClearScreenshotAnchor(index int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.screenAnchors, index)
}

func (m *DeviceSessionManager) PersistAnchorImage(index int, screenToken string, imageBytes []byte) (string, error) {
	if len(imageBytes) == 0 {
		return "", fmt.Errorf("cannot persist empty anchor image")
	}
	token := strings.TrimSpace(screenToken)
	if token == "" {
		return "", fmt.Errorf("screen_token is required to persist anchor image")
	}

	m.mu.Lock()
	anchor, ok := m.screenAnchors[index]
	if !ok || anchor == nil || anchor.Token == "" {
		m.mu.Unlock()
		return "", fmt.Errorf("no screenshot anchor found for session")
	}
	if token != anchor.Token {
		m.mu.Unlock()
		return "", fmt.Errorf("screen_token does not match the latest screenshot for this session")
	}
	m.mu.Unlock()

	path, err := m.writePNGArtifact(filepath.Join("screenshots", fmt.Sprintf("session-%d", index)), token+".png", imageBytes)
	if err != nil {
		return "", err
	}
	if anchor.RuntimeScreenToken != "" {
		data, marshalErr := json.Marshal(struct {
			SessionID   string `json:"session_id"`
			ScreenToken string `json:"screen_token"`
		}{anchor.SessionID, anchor.RuntimeScreenToken})
		if marshalErr != nil {
			return "", marshalErr
		}
		if _, err := m.writePNGArtifact(filepath.Join("screenshots", fmt.Sprintf("session-%d", index)), token+".json", data); err != nil {
			return "", err
		}
	}

	m.mu.Lock()
	if current, ok := m.screenAnchors[index]; ok && current != nil && current.Token == token {
		current.ImagePath = path
	}
	m.mu.Unlock()
	return path, nil
}

func (m *DeviceSessionManager) RuntimeScreenTokenForAnchor(session *DeviceSession, screenToken string) (string, error) {
	if session == nil || session.Platform != "web" || screenToken == "" {
		return "", nil
	}
	m.mu.RLock()
	anchor := m.screenAnchors[session.Index]
	if anchor != nil && anchor.Token == screenToken && anchor.RuntimeScreenToken != "" && anchor.SessionID == session.SessionID {
		token := anchor.RuntimeScreenToken
		m.mu.RUnlock()
		return token, nil
	}
	m.mu.RUnlock()
	if !screenTokenPattern.MatchString(screenToken) {
		return "", fmt.Errorf("stale_target: screen_token is not a local screenshot anchor; capture a fresh screenshot")
	}
	directory, err := privatefs.OpenDirectory(m.artifactRootDirectory(), filepath.Join(".revyl", "mcp", "screenshots", fmt.Sprintf("session-%d", session.Index)))
	if err != nil {
		return "", fmt.Errorf("stale_target: screenshot anchor is unavailable; capture a fresh screenshot")
	}
	defer func() { _ = directory.Close() }()
	data, err := directory.ReadFile(screenToken + ".json")
	if err != nil || len(data) > 16384 {
		return "", fmt.Errorf("stale_target: runtime screenshot anchor is unavailable; capture a fresh screenshot")
	}
	var stored struct {
		SessionID   string `json:"session_id"`
		ScreenToken string `json:"screen_token"`
	}
	if json.Unmarshal(data, &stored) != nil || stored.SessionID != session.SessionID || stored.ScreenToken == "" || len(stored.ScreenToken) > 8192 {
		return "", fmt.Errorf("stale_target: runtime screenshot anchor does not match this session; capture a fresh screenshot")
	}
	return stored.ScreenToken, nil
}

func (m *DeviceSessionManager) LoadAnchorImage(index int, screenToken string) ([]byte, string, error) {
	token := strings.TrimSpace(screenToken)
	if token == "" {
		return nil, "", fmt.Errorf("screen_token is required")
	}

	m.mu.RLock()
	anchor, ok := m.screenAnchors[index]
	if !ok || anchor == nil || anchor.Token == "" {
		m.mu.RUnlock()
		return nil, "", fmt.Errorf("no screenshot anchor found for session")
	}
	if token != anchor.Token {
		m.mu.RUnlock()
		return nil, "", fmt.Errorf("screen_token does not match the latest screenshot for this session")
	}
	mem := make([]byte, len(anchor.ImageBytes))
	copy(mem, anchor.ImageBytes)
	path := anchor.ImagePath
	m.mu.RUnlock()

	if len(mem) > 0 {
		return mem, path, nil
	}
	if strings.TrimSpace(path) == "" {
		return nil, "", fmt.Errorf("no image data available for anchor")
	}
	root := m.artifactRootDirectory()
	relativePath, err := filepath.Rel(root, path)
	if err != nil {
		return nil, path, err
	}
	directoryRoot, err := privatefs.OpenDirectory(root, filepath.Dir(relativePath))
	if err != nil {
		return nil, path, err
	}
	defer func() { _ = directoryRoot.Close() }()
	data, err := directoryRoot.ReadFile(filepath.Base(relativePath))
	return data, path, err
}

func (m *DeviceSessionManager) artifactRootDirectory() string {
	if strings.TrimSpace(m.workDir) == "" {
		return os.TempDir()
	}
	return m.workDir
}

func (m *DeviceSessionManager) writePNGArtifact(relDir, fileName string, imageBytes []byte) (string, error) {
	root := m.artifactRootDirectory()
	directoryRoot, err := privatefs.CreateDirectory(root, filepath.Join(".revyl", "mcp", relDir))
	if err != nil {
		return "", err
	}
	defer func() { _ = directoryRoot.Close() }()

	tmpName := fileName + "." + rand.Text() + ".tmp"
	file, err := directoryRoot.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer func() { _ = directoryRoot.Remove(tmpName) }()
	if _, err := file.Write(imageBytes); err != nil {
		return "", errors.Join(err, file.Close())
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	if err := directoryRoot.Rename(tmpName, fileName); err != nil {
		return "", err
	}
	return filepath.Join(root, ".revyl", "mcp", relDir, fileName), nil
}

// stopSessionAtIndexLocked stops a specific session without acquiring the lock.
// Caller must hold m.mu.
func (m *DeviceSessionManager) stopSessionAtIndexLocked(ctx context.Context, index int, session *DeviceSession) error {
	m.stopIdleTimerLocked(index)
	if err := m.checkSessionStoppable(session); err != nil {
		return err
	}
	return m.applySessionStopLocked(index, session, m.requestSessionStop(ctx, session))
}

func (m *DeviceSessionManager) stopIdleTimerLocked(index int) {
	if timer, ok := m.idleTimers[index]; ok {
		timer.Stop()
		delete(m.idleTimers, index)
	}
}

func (m *DeviceSessionManager) checkSessionStoppable(session *DeviceSession) error {
	if m.apiClient != nil && session != nil && session.Platform == "web" && session.SessionID == "" {
		return fmt.Errorf("web stop requires its canonical session ID")
	}
	return nil
}

func (m *DeviceSessionManager) requestSessionStop(ctx context.Context, session *DeviceSession) error {
	if m.apiClient == nil || session == nil {
		return nil
	}
	var resp *api.CancelDeviceResponse
	var err error
	if session.Platform == "web" && session.SessionID != "" {
		resp, err = m.apiClient.StopDeviceSession(ctx, session.SessionID)
	} else {
		resp, err = m.apiClient.CancelDevice(ctx, session.WorkflowRunID)
	}
	if err != nil {
		ui.PrintDebug("CancelDevice failed for %s: %v", session.WorkflowRunID, err)
		return fmt.Errorf("backend cancel failed: %w", err)
	}
	ui.PrintDebug("CancelDevice succeeded for %s: %s", session.WorkflowRunID, resp.Message)
	return nil
}

// applySessionStopLocked records the outcome of a backend stop request.
// Caller must hold m.mu.
func (m *DeviceSessionManager) applySessionStopLocked(index int, session *DeviceSession, cancelErr error) error {
	if cancelErr != nil {
		m.resetIdleTimerForSessionLocked(index, context.Background())
		return cancelErr
	}

	// Drop boot-time before_session secrets once the session is gone so a
	// later auth refresh cannot reuse another session's token by ID collision.
	if session != nil {
		_ = beforesession.ClearSessionValues(m.workDir, session.SessionID)
		if err := sessionprofile.ClearAppliedProfile(m.workDir, session.SessionID); err != nil {
			ui.PrintWarning("%v", err)
		}
	}

	delete(m.sessions, index)
	delete(m.screenAnchors, index)
	delete(m.ownedSessions, index)
	delete(m.idleTimerDisabled, index)

	if m.activeIndex == index {
		lowest := -1
		for idx := range m.sessions {
			if lowest < 0 || idx < lowest {
				lowest = idx
			}
		}
		m.activeIndex = lowest
	}

	return nil
}

// resetIdleTimerForSessionLocked resets the idle timer for a specific session.
// Caller must hold m.mu.
func (m *DeviceSessionManager) resetIdleTimerForSessionLocked(index int, ctx context.Context) {
	if timer, ok := m.idleTimers[index]; ok {
		timer.Stop()
		delete(m.idleTimers, index)
	}

	session, ok := m.sessions[index]
	if !ok {
		return
	}
	if !m.ownedSessions[index] || m.idleTimerDisabled[index] {
		return
	}

	timeout := session.IdleTimeout
	if timeout <= 0 {
		return
	}
	m.idleTimers[index] = time.AfterFunc(timeout, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if !m.ownedSessions[index] || m.idleTimerDisabled[index] {
			return
		}
		if s, ok := m.sessions[index]; ok {
			identity := sessionCacheIdentityFor(s)
			if err := m.stopSessionAtIndexLocked(ctx, index, s); err == nil {
				m.persistSessionsWithMutation(sessionCacheMutation{
					removedSessions: []sessionCacheIdentity{identity},
					endedSessions:   []*EndedSession{locallyEndedSession(s, index, EndedSessionIdleTimeout)},
				})
			}
		}
	})
}

// waitForWorkerURL polls the backend until the worker URL is available. It also
// reads the session every deviceSessionStateCheckDelay and gives up once the
// session is stopping with a recorded stop request: the backend never lets such
// a session start again, while the worker-connection endpoint keeps reporting
// it as not ready.
func (m *DeviceSessionManager) waitForWorkerURL(ctx context.Context, workflowRunID, sessionID string, timeout time.Duration) (string, error) {
	pollStarted := time.Now()
	deadline := pollStarted.Add(timeout)
	nextSessionCheck := pollStarted.Add(deviceSessionStateCheckDelay)

	for time.Now().Before(deadline) {
		resp, err := m.apiClient.GetWorkerWSURL(ctx, workflowRunID)
		if err == nil {
			if resp.WorkerWsUrl != nil && *resp.WorkerWsUrl != "" {
				return wsURLToHTTP(*resp.WorkerWsUrl), nil
			}
			status := strings.ToLower(strings.TrimSpace(string(resp.Status)))
			switch status {
			case "cancelled", "stopped", "failed":
				message := ""
				if resp.Message != nil {
					message = strings.TrimSpace(*resp.Message)
				}
				if message == "" {
					message = fmt.Sprintf("worker connection status is %s", status)
				}
				return "", fmt.Errorf("%s", message)
			}
		}
		if sessionID != "" && !time.Now().Before(nextSessionCheck) {
			nextSessionCheck = time.Now().Add(deviceSessionStateCheckDelay)
			if reason, stopping := m.sessionStopRequested(ctx, sessionID); stopping {
				return "", errors.New(reason)
			}
		}

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(readinessPollInterval(time.Since(pollStarted))):
		}
	}

	return "", fmt.Errorf("timed out waiting for worker URL after %v", timeout)
}

// sessionStopRequested reports a session that is stopping because a stop was
// requested before its device became ready, with the requester's reason.
func (m *DeviceSessionManager) sessionStopRequested(ctx context.Context, sessionID string) (reason string, stopping bool) {
	detail, err := m.apiClient.GetDeviceSessionByID(ctx, sessionID)
	if err != nil || !strings.EqualFold(detail.Status, "stopping") {
		return "", false
	}
	stop, ok := detail.SourceMetadata["stop_request"].(map[string]interface{})
	if !ok {
		return "", false
	}
	reason = "the session was stopped before its device became ready"
	if message, ok := stop["error_message"].(string); ok && strings.TrimSpace(message) != "" {
		reason = strings.Join(strings.Fields(analytics.SanitizeDiagnostic(message)), " ")
		if runes := []rune(reason); len(runes) > deviceStopReasonMaxRunes {
			reason = string(runes[:deviceStopReasonMaxRunes]) + "..."
		}
	}
	return reason, true
}

func wsURLToHTTP(wsURL string) string {
	httpURL := strings.Replace(wsURL, "wss://", "https://", 1)
	httpURL = strings.Replace(httpURL, "ws://", "http://", 1)

	if idx := strings.Index(httpURL, "/ws/"); idx != -1 {
		httpURL = httpURL[:idx]
	}

	return httpURL
}

func sessionCacheIdentityFor(session *DeviceSession) sessionCacheIdentity {
	if session == nil {
		return sessionCacheIdentity{}
	}
	return sessionCacheIdentity{
		sessionID:     session.SessionID,
		workflowRunID: session.WorkflowRunID,
	}
}

func sessionCacheIdentitiesMatch(left, right sessionCacheIdentity) bool {
	if left.sessionID != "" && right.sessionID != "" && left.sessionID == right.sessionID {
		return true
	}
	return left.workflowRunID != "" && right.workflowRunID != "" && left.workflowRunID == right.workflowRunID
}

func sessionCacheContainsIdentity(identities []sessionCacheIdentity, session *DeviceSession) bool {
	identity := sessionCacheIdentityFor(session)
	for _, candidate := range identities {
		if sessionCacheIdentitiesMatch(candidate, identity) {
			return true
		}
	}
	return false
}

func mergePersistedSession(existing, local *DeviceSession) {
	if existing == nil || local == nil {
		return
	}
	if local.SessionID == "" || local.SessionID == local.WorkflowRunID {
		if existing.SessionID != "" {
			local.SessionID = existing.SessionID
		}
	}
	if local.WorkflowRunID == "" {
		local.WorkflowRunID = existing.WorkflowRunID
	}
	if local.TraceID == "" {
		local.TraceID = existing.TraceID
	}
	if local.WorkerBaseURL == "" {
		local.WorkerBaseURL = existing.WorkerBaseURL
	}
	if local.ViewerURL == "" {
		local.ViewerURL = existing.ViewerURL
	}
	if local.WhepURL == nil {
		local.WhepURL = existing.WhepURL
	}
	if local.Platform == "" {
		local.Platform = existing.Platform
	}
	if local.ScreenWidth == 0 {
		local.ScreenWidth = existing.ScreenWidth
	}
	if local.ScreenHeight == 0 {
		local.ScreenHeight = existing.ScreenHeight
	}
	if local.StartedAt.IsZero() {
		local.StartedAt = existing.StartedAt
	}
	if existing.LastActivity.After(local.LastActivity) {
		local.LastActivity = existing.LastActivity
	}
	if local.IdleTimeout == 0 {
		local.IdleTimeout = existing.IdleTimeout
	}
	if local.BackendOrigin == "" {
		local.BackendOrigin = existing.BackendOrigin
	}
	if local.OrgID == "" {
		local.OrgID = existing.OrgID
	}
}

func persistedSessionIndex(sessions []*DeviceSession, identity sessionCacheIdentity) (int, bool) {
	for index, session := range sessions {
		if sessionCacheIdentitiesMatch(sessionCacheIdentityFor(session), identity) {
			return index, true
		}
	}
	return -1, false
}

func persistedStateHasIndex(sessions []*DeviceSession, index int) bool {
	for _, session := range sessions {
		if session != nil && session.Index == index {
			return true
		}
	}
	return false
}

// persistedDirectoryDefaultIndex picks the active index by the same rule as
// untargeted commands: the session selected here, else the newest session
// started here, else none. A session this directory never started or selected
// is never made active, since another agent sharing the API key may own it.
func persistedDirectoryDefaultIndex(sessions []*DeviceSession, startedHere []persistedSessionRef, selected *persistedSessionRef) int {
	if selected != nil {
		if index, ok := persistedSessionIndex(sessions, selected.identity()); ok {
			return sessions[index].Index
		}
	}
	var newest *DeviceSession
	for _, ref := range startedHere {
		index, ok := persistedSessionIndex(sessions, ref.identity())
		if !ok {
			continue
		}
		if session := sessions[index]; newest == nil || !session.StartedAt.Before(newest.StartedAt) {
			newest = session
		}
	}
	if newest == nil {
		return -1
	}
	return newest.Index
}

func (m *DeviceSessionManager) applyPersistedSessions(
	sessions []*DeviceSession,
	activeIndex int,
	nextIndex int,
) {
	previousSessions := m.sessions
	previousOwned := m.ownedSessions
	previousDisabled := m.idleTimerDisabled
	previousAnchors := m.screenAnchors
	previousTimers := m.idleTimers

	m.sessions = make(map[int]*DeviceSession, len(sessions))
	m.ownedSessions = make(map[int]bool)
	m.idleTimerDisabled = make(map[int]bool)
	m.screenAnchors = make(map[int]*screenAnchorState)
	m.idleTimers = make(map[int]*time.Timer)

	reusedTimers := make(map[int]bool)
	timersToReset := make([]int, 0)
	for _, persisted := range m.keepSessionsHere(sessions) {
		m.sessions[persisted.Index] = persisted
		identity := sessionCacheIdentityFor(persisted)
		for previousIndex, previous := range previousSessions {
			if !sessionCacheIdentitiesMatch(identity, sessionCacheIdentityFor(previous)) {
				continue
			}
			if previousOwned[previousIndex] {
				m.ownedSessions[persisted.Index] = true
			}
			if previousDisabled[previousIndex] {
				m.idleTimerDisabled[persisted.Index] = true
			}
			if anchor, ok := previousAnchors[previousIndex]; ok {
				m.screenAnchors[persisted.Index] = anchor
			}
			if timer, ok := previousTimers[previousIndex]; ok {
				if previousIndex == persisted.Index {
					m.idleTimers[persisted.Index] = timer
					reusedTimers[previousIndex] = true
				} else {
					timer.Stop()
					reusedTimers[previousIndex] = true
					timersToReset = append(timersToReset, persisted.Index)
				}
			}
			break
		}
	}

	for previousIndex, timer := range previousTimers {
		if !reusedTimers[previousIndex] {
			timer.Stop()
		}
	}
	m.activeIndex = activeIndex
	m.nextIndex = nextIndex
	for _, index := range timersToReset {
		m.resetIdleTimerForSessionLocked(index, context.Background())
	}
}

func (m *DeviceSessionManager) persistSessionsWithMutation(mutation sessionCacheMutation) error {
	if m.workDir == "" || m.persistenceDisabled {
		m.endedSessions = mergeEndedSessions(m.endedSessions, mutation.endedSessions, time.Now())
		m.applyDirectoryTargeting(mutation)
		return nil
	}

	dir := filepath.Join(m.workDir, ".revyl")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) {
			return fmt.Errorf("%w; the device session registry lives in .revyl/ under the working directory, so run revyl device commands from a writable project directory (REVYL_AUTH_DIRECTORY moves only sign-in state)", err)
		}
		return err
	}
	release, err := lockSessionStore(filepath.Join(dir, "device-sessions.lock"))
	if err != nil {
		return fmt.Errorf("lock device session store: %w", err)
	}
	defer release()

	path := filepath.Join(dir, "device-sessions.json")
	existing := persistedState{Active: -1}
	hasPersistedState := false
	// #nosec G304 -- the path uses the local project root and a fixed cache name.
	if existingData, readErr := os.ReadFile(path); readErr == nil {
		if json.Unmarshal(existingData, &existing) == nil {
			hasPersistedState = true
		} else {
			existing = persistedState{Active: -1}
		}
	}
	if !hasPersistedState {
		existing.Active = m.activeIndex
		existing.NextIdx = m.nextIndex
		existing.OrgID = m.orgID
		existing.UserEmail = m.userEmail
		existing.Sessions = make([]*DeviceSession, 0, len(m.sessions))
		for _, session := range m.sessions {
			existing.Sessions = append(existing.Sessions, session)
		}
		existing.Ended = m.endedSessions
		existing.StartedHere, existing.Selected, existing.LastUntargeted = m.directoryTargetingRefs()
	}
	for _, added := range mutation.addedSessions {
		if added != nil && added.BackendOrigin == "" {
			added.BackendOrigin = m.backendOrigin()
		}
	}
	tagOrganization(mutation.addedSessions, m.orgID)
	tagOrganization(existing.Sessions, existing.OrgID)
	sessions := make([]*DeviceSession, 0, len(existing.Sessions)+len(m.sessions))
	for _, session := range existing.Sessions {
		if session == nil || sessionCacheContainsIdentity(mutation.removedSessions, session) {
			continue
		}
		sessions = append(sessions, session)
	}

	nextIndex := max(m.nextIndex, existing.NextIdx)
	for _, session := range sessions {
		nextIndex = max(nextIndex, session.Index+1)
	}

	updatedSessions := append([]*DeviceSession(nil), mutation.updatedSessions...)
	sort.Slice(updatedSessions, func(i, j int) bool {
		return updatedSessions[i].Index < updatedSessions[j].Index
	})
	for _, local := range updatedSessions {
		if local == nil || sessionCacheContainsIdentity(mutation.removedSessions, local) {
			continue
		}
		identity := sessionCacheIdentityFor(local)
		if existingIndex, ok := persistedSessionIndex(sessions, identity); ok {
			persisted := sessions[existingIndex]
			mergePersistedSession(persisted, local)
			local.Index = persisted.Index
			sessions[existingIndex] = local
		}
	}

	addedSessions := append([]*DeviceSession(nil), mutation.addedSessions...)
	sort.Slice(addedSessions, func(i, j int) bool {
		return addedSessions[i].Index < addedSessions[j].Index
	})
	for _, local := range addedSessions {
		if local == nil || sessionCacheContainsIdentity(mutation.removedSessions, local) {
			continue
		}
		identity := sessionCacheIdentityFor(local)
		if existingIndex, ok := persistedSessionIndex(sessions, identity); ok {
			persisted := sessions[existingIndex]
			mergePersistedSession(persisted, local)
			local.Index = persisted.Index
			sessions[existingIndex] = local
			continue
		}
		assignedIndex := local.Index
		if assignedIndex < 0 || persistedStateHasIndex(sessions, assignedIndex) {
			assignedIndex = nextIndex
			for persistedStateHasIndex(sessions, assignedIndex) {
				assignedIndex++
			}
		}
		local.Index = assignedIndex
		nextIndex = max(nextIndex, assignedIndex+1)
		sessions = append(sessions, local)
	}

	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].Index < sessions[j].Index
	})
	if mutation.resetNextIndex && len(sessions) == 0 {
		nextIndex = 0
	} else {
		for _, session := range sessions {
			nextIndex = max(nextIndex, session.Index+1)
		}
	}

	startedHere := existing.StartedHere
	if mutation.startedSession != nil {
		startedHere = append(startedHere, sessionRefFor(mutation.startedSession))
	}
	for index, owned := range m.ownedSessions {
		if session := m.sessions[index]; owned && session != nil {
			startedHere = append(startedHere, sessionRefFor(session))
		}
	}
	startedHere = liveSessionRefs(startedHere, sessions)
	selected := existing.Selected
	if mutation.selectedSession != nil {
		ref := sessionRefFor(mutation.selectedSession)
		selected = &ref
	}
	selected = optionalLiveSessionRef(selected, sessions)

	activeIndex := persistedDirectoryDefaultIndex(sessions, startedHere, selected)

	orgID := m.orgID
	if orgID == "" {
		orgID = existing.OrgID
	}
	userEmail := m.userEmail
	if userEmail == "" {
		userEmail = existing.UserEmail
	}
	lastUntargeted := existing.LastUntargeted
	if mutation.untargetedChoice != nil {
		ref := sessionRefFor(mutation.untargetedChoice)
		lastUntargeted = &ref
	}
	state := persistedState{
		Active:         activeIndex,
		NextIdx:        nextIndex,
		OrgID:          orgID,
		UserEmail:      userEmail,
		Sessions:       sessions,
		Ended:          mergeEndedSessions(existing.Ended, mutation.endedSessions, time.Now()),
		StartedHere:    startedHere,
		Selected:       selected,
		LastUntargeted: lastUntargeted,
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(path, data); err != nil {
		return err
	}
	m.applyPersistedSessions(sessions, activeIndex, nextIndex)
	m.endedSessions = state.Ended
	m.loadDirectoryTargeting(state)
	return nil
}

// writeFileAtomic writes data to path via a temp file and rename, so a reader
// never observes a partially written session store.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".device-sessions-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func (m *DeviceSessionManager) persistAllSessionsForBootstrap() {
	sessions := make([]*DeviceSession, 0, len(m.sessions))
	for _, session := range m.sessions {
		sessions = append(sessions, session)
	}
	_ = m.persistSessionsWithMutation(sessionCacheMutation{
		addedSessions: sessions,
	})
}

// loadLocalCache reads device-sessions.json from disk into memory.
// Also handles migration from old device-session.json (singular) format.
// Does NOT validate sessions against the backend.
func (m *DeviceSessionManager) loadLocalCache() {
	if m.workDir == "" {
		return
	}

	path := filepath.Join(m.workDir, ".revyl", "device-sessions.json")
	data, err := os.ReadFile(path)
	if err == nil {
		var state persistedState
		if json.Unmarshal(data, &state) == nil {
			m.activeIndex = state.Active
			m.nextIndex = state.NextIdx
			if state.OrgID != "" {
				m.orgID = state.OrgID
			}
			if state.UserEmail != "" {
				m.userEmail = state.UserEmail
			}
			tagOrganization(state.Sessions, state.OrgID)
			for _, s := range m.keepSessionsHere(state.Sessions) {
				m.sessions[s.Index] = s
			}
			m.endedSessions = mergeEndedSessions(nil, state.Ended, time.Now())
			m.loadDirectoryTargeting(state)
			return
		}
	}

	oldPath := filepath.Join(m.workDir, ".revyl", "device-session.json")
	oldData, oldErr := os.ReadFile(oldPath)
	if oldErr != nil {
		return
	}

	var oldSession DeviceSession
	if json.Unmarshal(oldData, &oldSession) != nil {
		return
	}

	oldSession.Index = 0
	m.sessions[0] = &oldSession
	m.activeIndex = 0
	m.nextIndex = 1
	_ = m.persistSessionsWithMutation(sessionCacheMutation{
		addedSessions:   []*DeviceSession{&oldSession},
		selectedSession: &oldSession,
	})

	_ = os.Remove(oldPath)
}

// LoadPersistedSession loads sessions from the local cache file.
// This is used by CLI commands that use cache-first strategy.
// Deprecated: use loadLocalCache() directly within the manager.
func (m *DeviceSessionManager) LoadPersistedSession() *DeviceSession {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(m.sessions) > 0 && m.activeIndex >= 0 {
		if s, ok := m.sessions[m.activeIndex]; ok {
			return s
		}
	}

	m.loadLocalCache()

	if m.activeIndex >= 0 {
		return m.sessions[m.activeIndex]
	}
	return nil
}

func (m *DeviceSessionManager) checkSessionStatusOnFailure(session *DeviceSession) (reason string, ended bool) {
	if session == nil || m.apiClient == nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if session.Platform == "web" {
		alive, reason := m.CheckSessionAlive(ctx, session)
		return reason, !alive
	}
	resp, err := m.apiClient.GetWorkerWSURL(ctx, session.WorkflowRunID)
	if err != nil {
		return "", false
	}
	switch resp.Status {
	case api.WorkerConnectionResponseStatusStopped:
		return workerConnectionStoppedReason(resp), true
	case api.WorkerConnectionResponseStatusCancelled:
		return "session was cancelled externally (from browser or another client)", true
	case api.WorkerConnectionResponseStatusFailed:
		return "session failed on the worker", true
	case api.WorkerConnectionResponseStatusNotReady:
		return "device is not accepting commands yet (still starting); retry shortly", false
	default:
		return "", false
	}
}

func (m *DeviceSessionManager) sessionStateGuidance(session *DeviceSession) string {
	reason, ended := m.checkSessionStatusOnFailure(session)
	if ended {
		return reason + ". " + m.nextStep(nextStepStartNewSession)
	}
	return reason
}

// CheckSessionAlive queries the backend to determine whether a device session
// is still running. Used by the dev loop poll to detect worker-side idle
// timeout, cancellation, or failure without maintaining a local timer.
// Returns alive=true when running or status is indeterminate, and reason when false.
func (m *DeviceSessionManager) CheckSessionAlive(ctx context.Context, session *DeviceSession) (alive bool, reason string) {
	if session == nil || m.apiClient == nil {
		return true, ""
	}
	if session.Platform == "web" {
		detail, err := m.apiClient.GetDeviceSessionByID(ctx, session.SessionID)
		if err != nil {
			return true, ""
		}
		switch detail.Status {
		case "completed", "failed", "cancelled", "timeout", "stopping":
			return false, webSessionEndedReason(detail)
		default:
			return true, ""
		}
	}
	resp, err := m.apiClient.GetWorkerWSURL(ctx, session.WorkflowRunID)
	if err != nil {
		return true, "" // network error -- assume alive, don't kill
	}
	switch resp.Status {
	case api.WorkerConnectionResponseStatusStopped:
		return false, workerConnectionStoppedReason(resp)
	case api.WorkerConnectionResponseStatusCancelled:
		return false, "session was cancelled externally (from browser or another client)"
	case api.WorkerConnectionResponseStatusFailed:
		return false, "session failed on the worker"
	default:
		return true, ""
	}
}

func workerConnectionStoppedReason(resp *api.WorkerConnectionResponse) string {
	if resp == nil {
		return "session was stopped externally (from browser or another client)"
	}
	message := ""
	if resp.Message != nil {
		message = strings.TrimSpace(*resp.Message)
	}
	normalized := strings.ToLower(message)
	if strings.Contains(normalized, "idle") || strings.Contains(normalized, "timeout") {
		return "session idle timeout"
	}
	if message != "" {
		return "session ended externally: " + message
	}
	return "session was stopped externally (from browser or another client)"
}

type workerHealthResponse struct {
	Status          string `json:"status"`
	DeviceConnected bool   `json:"device_connected"`
	ScreenWidth     int    `json:"screen_width"`
	ScreenHeight    int    `json:"screen_height"`

	SupportsHardwareKeys        bool `json:"supports_hardware_keys"`
	SupportsPerLaunchValues     bool `json:"supports_per_launch_values"`
	SupportsCameraFeedDownloads bool `json:"supports_camera_feed_downloads"`
}

func (m *DeviceSessionManager) healthCheckSession(session *DeviceSession) (workerHealthResponse, error) {
	if session == nil {
		return workerHealthResponse{}, fmt.Errorf("no session")
	}
	if session.Platform == "web" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		probe := *session
		_, _, err := m.readRuntimeReadyLocked(ctx, &probe)
		if err != nil {
			return workerHealthResponse{}, err
		}
		return workerHealthResponse{Status: "observed", DeviceConnected: true, ScreenWidth: probe.ScreenWidth, ScreenHeight: probe.ScreenHeight}, nil
	}
	if m.apiClient != nil && strings.TrimSpace(session.WorkflowRunID) != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		body, err := m.proxyWorkerRequestForSession(ctx, session, "/health", nil)
		if err != nil {
			var workerErr *WorkerHTTPError
			if errors.As(err, &workerErr) {
				return workerHealthResponse{}, workerErr
			}
			if reason, _ := m.checkSessionStatusOnFailure(session); reason != "" {
				return workerHealthResponse{}, fmt.Errorf("%s", reason)
			}
			return workerHealthResponse{}, err
		}
		return parseWorkerHealth(body)
	}

	url := session.WorkerBaseURL + "/health"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return workerHealthResponse{}, err
	}
	client := m.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if reason, _ := m.checkSessionStatusOnFailure(session); reason != "" {
			return workerHealthResponse{}, fmt.Errorf("%s", reason)
		}
		return workerHealthResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return workerHealthResponse{}, fmt.Errorf("worker returned %d", resp.StatusCode)
	}

	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return workerHealthResponse{}, fmt.Errorf("reading worker health response: %w", readErr)
	}
	return parseWorkerHealth(body)
}

// RequireCoordsOnScreen refuses a raw native coordinate outside the device's
// screen, which the device would otherwise report as a successful action on
// nothing. Native coordinates are device units: points on iOS, pixels on
// Android. The size recorded for the session decides when it contains the
// point; otherwise the worker's current size decides, which covers a rotation
// and a session resolved without a recorded size.
// Returns unchecked=true when neither the session nor the worker reports a screen size.
func (m *DeviceSessionManager) RequireCoordsOnScreen(ctx context.Context, session *DeviceSession, x, y int) (bool, error) {
	if session == nil || session.Platform == "web" {
		return false, nil
	}
	width, height := session.ScreenWidth, session.ScreenHeight
	onScreen := func() bool { return x >= 0 && y >= 0 && x < width && y < height }
	if width > 0 && height > 0 && onScreen() {
		return false, nil
	}
	if body, err := m.WorkerRequestOnSession(ctx, session, "/health", nil); err == nil {
		if health, _ := parseWorkerHealth(body); health.ScreenWidth > 0 && health.ScreenHeight > 0 {
			width, height = health.ScreenWidth, health.ScreenHeight
		}
	}
	if width <= 0 || height <= 0 {
		return true, nil
	}
	if onScreen() {
		return false, nil
	}
	platform, unit := "Android", "pixels"
	if session.Platform == "ios" {
		platform, unit = "iOS", "points"
	}
	return false, fmt.Errorf("(%d, %d) is outside the %dx%d %s screen; %s coordinates are %s from the top-left corner", x, y, width, height, platform, platform, unit)
}

// DoctorDeviceHealth reads a session's /health body for the doctor's device
// check. A mobile worker reports device_connected; a Web session's runtime
// reports whether its browser is ready, with a fresh frame, for this session,
// and whether it has shown its first frame at all.
func DoctorDeviceHealth(platform string, body []byte) (status string, detail string) {
	if platform == "web" {
		var health struct {
			Ready              *bool `json:"ready"`
			FirstFrameObserved *bool `json:"first_frame_observed"`
		}
		if json.Unmarshal(body, &health) != nil || health.Ready == nil {
			return "unknown", "Browser runtime health did not report ready"
		}
		if *health.Ready {
			return "pass", ""
		}
		if health.FirstFrameObserved != nil && !*health.FirstFrameObserved {
			return "fail", "Browser running but has not shown its first frame yet"
		}
		return "fail", "Browser running but not ready for input"
	}
	var health struct {
		DeviceConnected *bool `json:"device_connected"`
	}
	if json.Unmarshal(body, &health) != nil || health.DeviceConnected == nil {
		return "unknown", "Worker health did not report device_connected"
	}
	if !*health.DeviceConnected {
		return "fail", "Worker running but device not connected"
	}
	return "pass", ""
}

// errWorkerDeviceNotConnected is a worker that answered while its device is
// still coming up, so its session has not ended.
var errWorkerDeviceNotConnected = errors.New("worker healthy but device not connected")

func parseWorkerHealth(body []byte) (workerHealthResponse, error) {
	var health workerHealthResponse
	if jsonErr := json.Unmarshal(body, &health); jsonErr != nil {
		return workerHealthResponse{}, fmt.Errorf("worker health response is not valid JSON: %w", jsonErr)
	}
	if !health.DeviceConnected {
		return health, errWorkerDeviceNotConnected
	}
	return health, nil
}

func (m *DeviceSessionManager) ScreenDimensionsForInfo(ctx context.Context, session *DeviceSession) (int, int) {
	if session.Platform == "ios" || session.Platform == "android" {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		body, err := m.proxyWorkerRequestForSession(ctx, session, "/health", nil)
		if err == nil {
			health, err := parseWorkerHealth(body)
			if err == nil && health.ScreenWidth > 0 && health.ScreenHeight > 0 {
				return health.ScreenWidth, health.ScreenHeight
			}
		}
	}
	return session.ScreenWidth, session.ScreenHeight
}

func applyBackendScreenDimensions(session *DeviceSession, width, height *int) {
	if width != nil && *width > 0 {
		session.ScreenWidth = *width
	}
	if height != nil && *height > 0 {
		session.ScreenHeight = *height
	}
}

func applyBackendDeviceTarget(session *DeviceSession, deviceModel, osVersion *string) {
	if model := strings.TrimSpace(stringValue(deviceModel)); model != "" {
		session.DeviceModel = model
	}
	if version := strings.TrimSpace(stringValue(osVersion)); version != "" {
		session.OsVersion = version
	}
}

func applyBackendIdleTimeout(session *DeviceSession, bs api.ActiveDeviceSessionItem) {
	if bs.IdleTimeoutSeconds != nil && *bs.IdleTimeoutSeconds > 0 {
		session.IdleTimeout = time.Duration(*bs.IdleTimeoutSeconds) * time.Second
	}
}

func applyBackendComputerSession(session *DeviceSession, bs api.ActiveDeviceSessionItem) {
	session.ComputerSessionID = strings.TrimSpace(stringValue(bs.ComputerSessionId))
}

func applyBackendLastActivity(session *DeviceSession, bs api.ActiveDeviceSessionItem) {
	if bs.LastActivityAt == nil {
		return
	}
	lastActivity, err := time.Parse(time.RFC3339Nano, *bs.LastActivityAt)
	if err == nil && lastActivity.After(session.LastActivity) {
		session.LastActivity = lastActivity
	}
}

type WorkerHTTPRequest struct {
	Method string
	Path   string
	Body   interface{}
}

type WorkerHTTPResponse struct {
	StatusCode int
	Body       []byte
}

type WorkerHTTPError struct {
	StatusCode         int
	Path               string
	Body               string
	Code               string
	ExecutionUncertain bool
	ActionApplied      *bool
	Recorded           *bool
	InputDispatched    *bool
	RetryAfter         time.Duration
	cause              error
	sessionTraceID     string
	failureStage       string
	proxyCode          string
	proxyDetail        string
	notFoundDetail     string
	navigationError    *api.RuntimeNavigationError
}

var runtimeNetErrorPattern = regexp.MustCompile(`^net::ERR_[A-Z0-9_]{1,55}$`)

// decodeRuntimeNavigationError reads navigation_error on its own, so a field the
// CLI cannot use never discards the rest of the failure body.
func decodeRuntimeNavigationError(raw json.RawMessage) *api.RuntimeNavigationError {
	var navigation api.RuntimeNavigationError
	if len(raw) == 0 || json.Unmarshal(raw, &navigation) != nil {
		return nil
	}
	switch navigation.Reason {
	case "navigation_cert_error", "navigation_http_error", "navigation_net_error", "navigation_egress_failed":
	default:
		return nil
	}
	if navigation.FailureClass != "customer" && navigation.FailureClass != "infra" {
		return nil
	}
	if navigation.NetError != "" && !runtimeNetErrorPattern.MatchString(navigation.NetError) {
		return nil
	}
	if navigation.StatusCode != nil && (*navigation.StatusCode < 100 || *navigation.StatusCode > 599) {
		return nil
	}
	return &navigation
}

// navigationFailureSummary names why the browser could not load a page, falling
// back to the likely causes when the backend or worker predates navigation_error.
func navigationFailureSummary(navigation *api.RuntimeNavigationError) string {
	const nextStep = "; check the URL and the site, and see the page with 'revyl device screenshot --out screen.png'"
	if navigation == nil {
		return "the browser could not load the page, for example because of a certificate error, a redirect loop, a download, an HTTP auth prompt or an unreachable host; check the page with 'revyl device screenshot --out screen.png'"
	}
	var summary string
	switch navigation.Reason {
	case "navigation_cert_error":
		summary = "the site's TLS certificate was rejected"
		switch navigation.NetError {
		case "net::ERR_CERT_DATE_INVALID":
			summary = "the site's TLS certificate is expired or not yet valid"
		case "net::ERR_CERT_COMMON_NAME_INVALID":
			summary = "the site's TLS certificate is for a different host name"
		case "net::ERR_CERT_AUTHORITY_INVALID":
			summary = "the site's TLS certificate is not signed by a trusted authority"
		}
	case "navigation_http_error":
		summary = "the site answered with an HTTP error"
		if navigation.StatusCode != nil {
			summary = fmt.Sprintf("the site answered HTTP %d", *navigation.StatusCode)
		}
	case "navigation_egress_failed":
		summary = "Revyl's network egress could not reach the site"
		if navigation.NetError != "" {
			summary += " (" + navigation.NetError + ")"
		}
		return summary + "; retry, and report it to Revyl if it persists; reason=" + navigation.Reason
	default:
		switch navigation.NetError {
		case "net::ERR_NAME_NOT_RESOLVED":
			summary = "the site's host name did not resolve (DNS)"
		case "net::ERR_TOO_MANY_REDIRECTS":
			summary = "the site redirected in a loop"
		case "net::ERR_CONNECTION_REFUSED":
			summary = "the site refused the connection"
		case "net::ERR_ABORTED":
			summary = "the browser aborted the navigation, for example because the URL is a download"
		default:
			summary = "the browser could not load the page"
		}
	}
	if navigation.NetError != "" {
		summary += " (" + navigation.NetError + ")"
	}
	return summary + nextStep + "; reason=" + navigation.Reason
}

const maxProxyFailureDetailRunes = 200

var proxyFailureCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// proxyFailureSummary extracts the backend device proxy's error code and a
// sanitized, capped detail from a failure body so they can be shown safely.
func proxyFailureSummary(body []byte) (code, detail string) {
	var failure struct {
		Code   json.RawMessage `json:"code"`
		Detail json.RawMessage `json:"detail"`
	}
	if json.Unmarshal(body, &failure) != nil {
		return "", ""
	}
	if json.Unmarshal(failure.Code, &code) != nil || !proxyFailureCodePattern.MatchString(code) {
		code = ""
	}
	if json.Unmarshal(failure.Detail, &detail) != nil {
		detail = ""
	}
	detail = strings.Join(strings.Fields(analytics.SanitizeDiagnostic(detail)), " ")
	if runes := []rune(detail); len(runes) > maxProxyFailureDetailRunes {
		detail = string(runes[:maxProxyFailureDetailRunes]) + "..."
	}
	return code, detail
}

type WorkerActionResponse struct {
	Success       bool    `json:"success"`
	Action        string  `json:"action"`
	LatencyMs     float64 `json:"latency_ms"`
	Error         string  `json:"error,omitempty"`
	BundleID      string  `json:"bundle_id,omitempty"`
	DevicePath    string  `json:"device_path,omitempty"`
	DataPreserved bool    `json:"data_preserved,omitempty"`
	InstallMethod string  `json:"install_method,omitempty"`
}

type workerActionResultEnvelope struct {
	SuccessLower *bool  `json:"success"`
	SuccessUpper *bool  `json:"Success"`
	Action       string `json:"action"`
	Error        string `json:"error"`
	StatusCode   *int   `json:"status_code,omitempty"`
}

func EnsureWorkerActionSucceeded(respBody []byte, expectedAction string) error {
	var resp workerActionResultEnvelope
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return fmt.Errorf("failed to parse worker %s response: %w", expectedAction, err)
	}

	if resp.Action != "" && expectedAction != "" && resp.Action != expectedAction {
		return fmt.Errorf("worker returned action=%q, expected %q", resp.Action, expectedAction)
	}

	successKnown := false
	success := false
	if resp.SuccessLower != nil {
		successKnown = true
		success = *resp.SuccessLower
	}
	if resp.SuccessUpper != nil {
		successKnown = true
		success = *resp.SuccessUpper
	}
	if !successKnown {
		return fmt.Errorf("device action %s returned an unexpected response", expectedAction)
	}
	if !success {
		errMsg := strings.TrimSpace(resp.Error)
		if errMsg == "" {
			errMsg = fmt.Sprintf("device action %s failed", expectedAction)
		}
		return errors.New(errMsg)
	}
	return nil
}

type WorkerSessionRequester interface {
	WorkerRequestOnSession(ctx context.Context, session *DeviceSession, path string, body interface{}) ([]byte, error)
}

const openAfterLaunchDeviceWait = 90 * time.Second

// OpenURLAfterLaunch opens a URL on a session's launched app. A value with a
// ${NAME} reference goes to the worker proxy's template route, which fills it
// from the organization's stored launch configurations.
func OpenURLAfterLaunch(ctx context.Context, requester WorkerSessionRequester, session *DeviceSession, urlOrTemplate string) error {
	value := strings.TrimSpace(urlOrTemplate)
	if value == "" {
		return nil
	}
	if strings.Contains(value, "${") {
		return openOnLaunchedApp(ctx, requester, session, "/open_url_template", api.DeviceOpenURLTemplateRequest{URLTemplate: value})
	}
	return openOnLaunchedApp(ctx, requester, session, "/open_url", api.DeviceOpenURLRequest{URL: value})
}

// openOnLaunchedApp sends one open to the worker. While the worker answers 503
// because the device hasn't connected yet, nothing has opened, so the open is
// retried until openAfterLaunchDeviceWait passes. An open that succeeds proves
// the device is connected, so the session is marked ready.
func openOnLaunchedApp(ctx context.Context, requester WorkerSessionRequester, session *DeviceSession, path string, body interface{}) error {
	open := func() error {
		respBody, err := requester.WorkerRequestOnSession(ctx, session, path, body)
		if err != nil {
			return err
		}
		return EnsureWorkerActionSucceeded(respBody, "open_url")
	}
	deadline := time.Now().Add(openAfterLaunchDeviceWait)
	err := open()
	var workerErr *WorkerHTTPError
	for errors.As(err, &workerErr) && workerErr.StatusCode == http.StatusServiceUnavailable && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(deviceHealthPollDelay):
			err = open()
		}
	}
	if err == nil {
		session.DeviceReady = boolPointer(true)
	}
	return err
}

func EnsureWorkerNavigationSucceeded(respBody []byte, platform string) error {
	expectedAction := "open_url"
	if platform == "web" {
		expectedAction = "navigate"
	}
	return EnsureWorkerActionSucceeded(respBody, expectedAction)
}

func WorkerNavigationStatusCode(respBody []byte, platform string) *int {
	if platform != "web" {
		return nil
	}
	var response workerActionResultEnvelope
	if json.Unmarshal(respBody, &response) != nil || response.StatusCode == nil {
		return nil
	}
	return response.StatusCode
}

type DeviceDownloadFileRequest struct {
	URL      string `json:"url"`
	Filename string `json:"filename,omitempty"`
}

type DeviceInstallMode string

const (
	DeviceInstallModeFast  DeviceInstallMode = "fast"
	DeviceInstallModeDelta DeviceInstallMode = "delta"
)

type DeviceInstallRequest struct {
	BuildID      string            `json:"build_id,omitempty"`
	AppURL       string            `json:"app_url,omitempty"`
	AppPath      string            `json:"app_path,omitempty"`
	BundleID     string            `json:"bundle_id,omitempty"`
	Platform     string            `json:"platform,omitempty"`
	InstallMode  DeviceInstallMode `json:"install_mode,omitempty"`
	DeletedFiles []string          `json:"deleted_files,omitempty"`
}

type installAcceptedResponse struct {
	InstallID string `json:"install_id"`
	Status    string `json:"status"`
}

// installUnconfirmedError is an install the worker accepted but whose result was never read, so it may still finish.
type installUnconfirmedError struct{ err error }

func (e *installUnconfirmedError) Error() string { return e.err.Error() }
func (e *installUnconfirmedError) Unwrap() error { return e.err }

// IsInstallUnconfirmed reports whether the caller stopped waiting for an install that may still finish.
func IsInstallUnconfirmed(err error) bool {
	var unconfirmed *installUnconfirmedError
	return errors.As(err, &unconfirmed)
}

type installStatusResponse struct {
	InstallID string                `json:"install_id"`
	Status    string                `json:"status"`
	Result    *WorkerActionResponse `json:"result,omitempty"`
}

const (
	installPollBaseDelay              = 500 * time.Millisecond
	installPollMaxDelay               = 5 * time.Second
	installStartWaitTimeout           = 31 * time.Minute
	installExecutionTimeout           = 31 * time.Minute
	installStartMaxUnavailableRetries = 3
	installPollMaxConsecutiveErrors   = 6
)

type LiveStepRequest struct {
	StepType        string         `json:"step_type"`
	StepDescription string         `json:"step_description"`
	Metadata        map[string]any `json:"metadata,omitempty"`
	StepID          string         `json:"step_id,omitempty"`
	NodeID          string         `json:"node_id,omitempty"`
	TestID          string         `json:"test_id,omitempty"`
	RunID           string         `json:"run_id,omitempty"`
	SessionID       string         `json:"session_id,omitempty"`
	OrgID           string         `json:"org_id,omitempty"`
	AccessToken     string         `json:"access_token,omitempty"`
	WorkflowRunID   string         `json:"workflow_run_id,omitempty"`
	ExecutionID     string         `json:"execution_id,omitempty"`
	ReportID        string         `json:"report_id,omitempty"`
	StepDBID        string         `json:"step_db_id,omitempty"`
	ParentStepDBID  string         `json:"parent_step_db_id,omitempty"`
	SourceModuleID  string         `json:"source_module_id,omitempty"`
}

type LiveStepResponse struct {
	Success       bool            `json:"success"`
	StepType      string          `json:"step_type"`
	StepID        string          `json:"step_id"`
	WorkflowRunID string          `json:"workflow_run_id,omitempty"`
	SessionID     string          `json:"session_id,omitempty"`
	ExecutionID   string          `json:"execution_id,omitempty"`
	ReportID      string          `json:"report_id,omitempty"`
	StepOutput    json.RawMessage `json:"step_output"`
}

func (e *WorkerHTTPError) Error() string {
	if e == nil {
		return "worker request failed"
	}
	path := e.Path
	if e.cause != nil {
		action := strings.SplitN(strings.TrimPrefix(path, "/"), "?", 2)[0]
		switch action {
		case "resolve_target", "screenshot", "health", "tabs", "logs", "requests", "page_logs", "step_status", "step_cancel", "step_output":
			path = "/" + action
		default:
			if runtimeInputAction(action) {
				path = "/" + action
			} else {
				path = "/worker_request"
			}
		}
	}
	if e.cause == nil && e.proxyDetail != "" && e.workerEnded() {
		return e.proxyDetail
	}
	message := fmt.Sprintf("worker returned %d on %s", e.StatusCode, path)
	if e.Code != "" {
		message = fmt.Sprintf("worker %s on %s (HTTP %d)", e.Code, path, e.StatusCode)
	}
	if e.ExecutionUncertain {
		guidance := "execution_uncertain: the action may have been applied; do not repeat it automatically. Inspect the session report before deciding what to do next"
		if e.cause == nil && e.failureStage == "" && e.sessionTraceID == "" && e.InputDispatched == nil {
			return guidance
		}
		message = guidance + "; " + message
	} else if e.Code == "input_blocked" {
		message = "This input was blocked before it reached the page."
	} else if e.Code == "request_timeout" && e.InputDispatched != nil && *e.InputDispatched && e.ActionApplied != nil && *e.ActionApplied {
		guidance := "action_applied: input was delivered before the timeout; do not repeat it. Inspect the session report"
		if e.failureStage == "settle" || e.failureStage == "publication" {
			guidance = "action_applied: input was delivered; only " + e.failureStage + " timed out; do not repeat it. Inspect the session report"
		}
		message = guidance + "; " + message
	} else if e.ActionApplied != nil && *e.ActionApplied && e.Recorded != nil && !*e.Recorded {
		message = "action_applied: the action was applied but recording failed; do not repeat it. Inspect the session report"
	} else if e.Code == "stale_target" {
		message = "stale_target: the screen changed; capture a fresh screenshot and resolve the target again before another action"
	} else if e.Code == "navigation_failed" {
		message = navigationFailureSummary(e.navigationError) + "; " + message
	}
	if e.ExecutionUncertain && e.navigationError != nil {
		message += "; reason=" + e.navigationError.Reason
	} else if e.Code == "step_output_not_available" {
		if e.Path == "/execute_step" {
			message = "this live-step type is not available on this Web session; Web live sessions do not support live code execution or cross-step variables yet; check the page with 'revyl device screenshot --out screen.png' or run a Web test execution"
		} else {
			message = "the requested live-step output is not available from this Web session/server; run a Web test execution"
		}
	}
	if e.cause != nil {
		if e.proxyDetail != "" {
			message += "; detail=" + e.proxyDetail
		}
		message += fmt.Sprintf("; failure_class=%s", analytics.FailureClassForError(e.cause))
	} else if e.proxyCode != "" || e.proxyDetail != "" {
		if e.proxyCode != "" {
			message += "; proxy_code=" + e.proxyCode
		}
		if e.proxyDetail != "" {
			message += "; detail=" + e.proxyDetail
		}
		message += fmt.Sprintf("; failure_class=%s", e.proxyFailureClass())
		action := strings.SplitN(strings.TrimPrefix(e.Path, "/"), "?", 2)[0]
		if e.proxyCode == "" && e.StatusCode >= http.StatusInternalServerError && runtimeInputAction(action) {
			message += undeliveredInputGuidance(action)
		}
	} else if e.failedAtGateway() {
		action := strings.TrimPrefix(e.Path, "/")
		message += "; Revyl's API gateway failed the request before the device proxy answered"
		if api.ProxyWorkerActionIsRead(action) {
			message += "; retrying the same command is safe"
		} else {
			message += ", so whether the " + strings.SplitN(action, "?", 2)[0] +
				" took effect is unconfirmed; check the device with 'revyl device screenshot --out screen.png' before retrying it"
		}
		message += fmt.Sprintf("; failure_class=%s", analytics.FailureClassServer)
	} else if action := strings.SplitN(strings.TrimPrefix(e.Path, "/"), "?", 2)[0]; e.Code == "" && e.StatusCode >= http.StatusInternalServerError && runtimeInputAction(action) {
		message += undeliveredInputGuidance(action)
	}
	if e.failureStage != "" {
		message += "; failure_stage=" + e.failureStage
	}
	if e.Code == "request_timeout" && e.InputDispatched != nil {
		message += fmt.Sprintf("; input_dispatched=%t", *e.InputDispatched)
	}
	if traceID, err := trace.TraceIDFromHex(strings.ToLower(e.sessionTraceID)); err == nil {
		message += "; session_trace_id=" + traceID.String()
	}
	return message
}

// workerSessionEndedError replaces the proxy's generic next step with this surface's own.
type workerSessionEndedError struct {
	worker   *WorkerHTTPError
	nextStep string
}

func (e *workerSessionEndedError) Error() string {
	return strings.TrimSuffix(e.worker.Error(), " Start a new session to continue.") + " " + e.nextStep + "."
}

func (e *workerSessionEndedError) Unwrap() error {
	return e.worker
}

func (e *WorkerHTTPError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.cause == nil && (e.proxyCode != "" || e.proxyDetail != "" || e.failedAtGateway()) {
		return &api.APIError{StatusCode: e.StatusCode, Code: e.proxyCode}
	}
	return e.cause
}

func (e *WorkerHTTPError) workerDetail() string {
	if e.StatusCode != http.StatusServiceUnavailable {
		return ""
	}
	var body struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal([]byte(e.Body), &body) != nil {
		return ""
	}
	return body.Detail
}

// deviceNotConnected reports a 503 the worker returns before it has bound its
// device. The worker refuses the action before running any of it.
func (e *WorkerHTTPError) deviceNotConnected() bool {
	switch e.workerDetail() {
	case "Device not connected", "Live step executor is not ready for this device session":
		return true
	}
	return false
}

func (e *WorkerHTTPError) proxyFailureClass() analytics.FailureClass {
	switch {
	case e.deviceNotConnected():
		return analytics.FailureClassDeviceNotReady
	case e.sessionTerminating():
		return analytics.FailureClassSessionEnded
	}
	return analytics.FailureClassServer
}

// screenRefusalDetail returns the worker's own text for a 409 about the state of
// the screen. Every other 409, such as the backend's "conflict", is a busy session.
func (e *WorkerHTTPError) screenRefusalDetail() string {
	if e.StatusCode != http.StatusConflict {
		return ""
	}
	switch code, detail := proxyFailureSummary([]byte(e.Body)); code {
	case "ui_not_idle", "no_focused_input", "focused_input_unavailable":
		return detail
	default:
		return ""
	}
}

// workerEnded reports a proxy failure that ended the session with its worker.
func (e *WorkerHTTPError) workerEnded() bool {
	return e.proxyCode == "worker_gone" || e.proxyCode == "worker_unresponsive"
}

// workerUnreachable reports a request the device proxy never sent because it
// could not connect to a worker whose session is still running.
func (e *WorkerHTTPError) workerUnreachable() bool {
	return e.proxyCode == "worker_unreachable"
}

func (e *WorkerHTTPError) sessionTerminating() bool {
	switch e.workerDetail() {
	case "Device not connected: session is terminating", "Session is terminating":
		return true
	}
	return false
}

// undeliveredInputGuidance tells the caller that a bare 5xx left an input
// action's delivery unknown, so the screen must be checked before a retry.
func undeliveredInputGuidance(action string) string {
	return "; the " + action + " may not have been delivered; take a screenshot before retrying"
}

// failedAtGateway reports a mobile proxy 502, 503 or 504 that carries no
// backend error code: the backend tags every device-proxy failure it returns,
// so an untagged one came from the gateway in front of it.
func (e *WorkerHTTPError) failedAtGateway() bool {
	return e.cause == nil && e.Code == "" && e.proxyCode == "" && e.proxyDetail == "" &&
		e.StatusCode >= http.StatusBadGateway && e.StatusCode <= http.StatusGatewayTimeout
}

func (m *DeviceSessionManager) DownloadFileForSession(
	ctx context.Context,
	index int,
	req DeviceDownloadFileRequest,
) (*WorkerActionResponse, error) {
	session, err := m.ResolveSession(index)
	if err != nil {
		return nil, err
	}
	return m.DownloadFileOnSession(ctx, session, req)
}

func (m *DeviceSessionManager) DownloadFileOnSession(
	ctx context.Context,
	session *DeviceSession,
	req DeviceDownloadFileRequest,
) (*WorkerActionResponse, error) {
	respBody, err := m.WorkerRequestOnSession(ctx, session, "/download_file", req)
	if err != nil {
		return nil, err
	}

	var result WorkerActionResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse download_file response: %w", err)
	}
	return &result, nil
}

func (m *DeviceSessionManager) InstallAppForSession(
	ctx context.Context,
	index int,
	req DeviceInstallRequest,
) (*WorkerActionResponse, error) {
	return m.InstallAppForSessionWithProgress(ctx, index, req, nil)
}

// InstallAppUnlessBusy fails at once when another step or install is running, where the other installs wait for it.
func (m *DeviceSessionManager) InstallAppUnlessBusy(
	ctx context.Context,
	session *DeviceSession,
	req DeviceInstallRequest,
) (*WorkerActionResponse, error) {
	return m.installApp(ctx, session, req, nil, false)
}

func (m *DeviceSessionManager) InstallAppForSessionWithProgress(
	ctx context.Context,
	index int,
	req DeviceInstallRequest,
	onStatus func(status string),
) (*WorkerActionResponse, error) {
	session, err := m.ResolveSession(index)
	if err != nil {
		return nil, err
	}
	return m.InstallAppOnSessionWithProgress(ctx, session, req, onStatus)
}

func (m *DeviceSessionManager) InstallAppOnSessionWithProgress(
	ctx context.Context,
	session *DeviceSession,
	req DeviceInstallRequest,
	onStatus func(status string),
) (*WorkerActionResponse, error) {
	return m.installApp(ctx, session, req, onStatus, true)
}

func (m *DeviceSessionManager) installApp(
	ctx context.Context,
	session *DeviceSession,
	req DeviceInstallRequest,
	onStatus func(status string),
	waitWhileBusy bool,
) (*WorkerActionResponse, error) {
	if session == nil {
		return nil, fmt.Errorf("no session resolved for app install")
	}

	deadline := time.Now().Add(installStartWaitTimeout)
	delay := installPollBaseDelay
	unavailableRetries := 0
	for {
		respBody, requestErr := m.workerRequestForSession(
			ctx,
			session,
			"/install_async",
			req,
		)
		if requestErr == nil {
			var accepted installAcceptedResponse
			if err := json.Unmarshal(respBody, &accepted); err != nil {
				return nil, fmt.Errorf("failed to parse install_async response: %w", err)
			}
			if accepted.Status != "accepted" || strings.TrimSpace(accepted.InstallID) == "" {
				return nil, fmt.Errorf(
					"worker returned invalid install acceptance: status=%q install_id=%q",
					accepted.Status,
					accepted.InstallID,
				)
			}
			return m.pollInstallUntilDone(ctx, session, accepted.InstallID, onStatus)
		}

		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}

		var workerErr *WorkerHTTPError
		if !errors.As(requestErr, &workerErr) {
			return nil, requestErr
		}
		switch workerErr.StatusCode {
		case http.StatusConflict:
			if !waitWhileBusy {
				return nil, m.explainWorkerSessionState(session, requestErr)
			}
			if time.Now().After(deadline) {
				return nil, m.explainWorkerSessionState(session, fmt.Errorf(
					"install could not start within %v: %w",
					installStartWaitTimeout,
					requestErr,
				))
			}
		case http.StatusServiceUnavailable:
			if workerErr.deviceNotConnected() || workerErr.sessionTerminating() || unavailableRetries >= installStartMaxUnavailableRetries {
				return nil, m.explainWorkerSessionState(session, requestErr)
			}
			unavailableRetries++
		default:
			return nil, m.explainWorkerSessionState(session, requestErr)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		if delay < installPollMaxDelay {
			delay *= 2
			if delay > installPollMaxDelay {
				delay = installPollMaxDelay
			}
		}
	}
}

func (m *DeviceSessionManager) pollInstallUntilDone(
	ctx context.Context,
	session *DeviceSession,
	installID string,
	onStatus func(status string),
) (*WorkerActionResponse, error) {
	deadline := time.Now().Add(installExecutionTimeout)
	delay := installPollBaseDelay
	consecutiveErrors := 0
	path := "/install_status/" + installID
	lastStatus := ""

	for {
		if time.Now().After(deadline) {
			return nil, &installUnconfirmedError{fmt.Errorf(
				"install %s did not complete within %v",
				installID,
				installExecutionTimeout,
			)}
		}

		respBody, err := m.workerRequestForSession(ctx, session, path, nil)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, &installUnconfirmedError{ctxErr}
			}

			var workerErr *WorkerHTTPError
			if errors.As(err, &workerErr) &&
				(workerErr.deviceNotConnected() || workerErr.sessionTerminating() ||
					workerErr.StatusCode < http.StatusInternalServerError &&
						workerErr.StatusCode != http.StatusTooManyRequests) {
				pollErr := fmt.Errorf(
					"failed to poll install status for %s: %w",
					installID,
					err,
				)
				if workerErr.StatusCode == http.StatusNotFound {
					return nil, &installUnconfirmedError{pollErr}
				}
				return nil, pollErr
			}

			consecutiveErrors++
			if consecutiveErrors > installPollMaxConsecutiveErrors {
				return nil, &installUnconfirmedError{fmt.Errorf(
					"failed to poll install status for %s after %d attempts: %w",
					installID,
					consecutiveErrors,
					err,
				)}
			}
		} else {
			consecutiveErrors = 0

			var status installStatusResponse
			if err := json.Unmarshal(respBody, &status); err != nil {
				return nil, fmt.Errorf(
					"failed to parse install_status response for %s: %w",
					installID,
					err,
				)
			}
			if status.InstallID != "" && status.InstallID != installID {
				return nil, fmt.Errorf(
					"worker returned install_id %q while polling %q",
					status.InstallID,
					installID,
				)
			}

			if onStatus != nil && status.Status != "" && status.Status != lastStatus {
				lastStatus = status.Status
				onStatus(status.Status)
			}

			switch status.Status {
			case "running":
			case "completed", "failed", "cancelled":
				if status.Result == nil {
					return nil, fmt.Errorf(
						"install %s finished with status %q but no result",
						installID,
						status.Status,
					)
				}
				return status.Result, nil
			default:
				return nil, fmt.Errorf(
					"install %s returned unknown status %q",
					installID,
					status.Status,
				)
			}
		}

		select {
		case <-ctx.Done():
			return nil, &installUnconfirmedError{ctx.Err()}
		case <-time.After(delay):
		}
		if delay < installPollMaxDelay {
			delay *= 2
			if delay > installPollMaxDelay {
				delay = installPollMaxDelay
			}
		}
	}
}

type stepAcceptedResponse struct {
	StepID string `json:"step_id"`
	Status string `json:"status"`
}

type stepStatusResponse struct {
	StepID string          `json:"step_id"`
	Status string          `json:"status"`
	Result json.RawMessage `json:"result"`
}

const (
	stepPollBaseDelay = 500 * time.Millisecond
	stepPollMaxDelay  = time.Second
	stepPollTimeout   = 10 * time.Minute

	// stepPollFailureTolerance is how long transient step_status failures may
	// persist, without a single good response, before the poll gives up. The
	// step keeps running on the worker regardless, and abandoning it leaves
	// the next live step to 409. It is longer than the 3.5 s of transport
	// retries a non-Web poll got before, and than the zero a Web poll got.
	stepPollFailureTolerance = 15 * time.Second
)

func nextStepPollDelay(delay time.Duration) time.Duration {
	return min(delay*2, stepPollMaxDelay)
}

func classifyStepPollError(err error) (retryAfter time.Duration, transient bool) {
	var workerErr *WorkerHTTPError
	if errors.As(err, &workerErr) && (workerErr.deviceNotConnected() || workerErr.sessionTerminating()) {
		return 0, false
	}
	if errors.As(err, &workerErr) && workerErr.StatusCode == 0 {
		switch workerErr.Code {
		case "connection_closed", "request_timeout":
			return 0, true
		}
	}
	if errors.As(err, &workerErr) && workerErr.StatusCode != 0 {
		switch workerErr.StatusCode {
		case http.StatusTooManyRequests, http.StatusServiceUnavailable:
			return workerErr.RetryAfter, true
		case http.StatusRequestTimeout, http.StatusBadGateway, http.StatusGatewayTimeout:
			return 0, true
		}
		return 0, false
	}
	var netErr net.Error
	transient = errors.As(err, &netErr) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.DeadlineExceeded)
	return 0, transient
}

// ExecuteLiveStepForSession executes one high-level step through the worker's
// canonical execute_step route and returns the shared JSON contract used by
// CLI, MCP, and SDK consumers.
// The worker returns HTTP 202 and runs the step asynchronously. This method
// polls GET /step_status/{step_id} until a terminal status is reached, then
// returns the final LiveStepResponse. For backward compatibility with older
// workers that return 200 synchronously, the response body is inspected.
func (m *DeviceSessionManager) ExecuteLiveStepForSession(
	ctx context.Context,
	index int,
	req LiveStepRequest,
) (*LiveStepResponse, error) {
	session, err := m.ResolveSession(index)
	if err != nil {
		return nil, err
	}
	return m.ExecuteLiveStepOnSession(ctx, session, req)
}

func (m *DeviceSessionManager) ExecuteLiveStepOnSession(
	ctx context.Context,
	session *DeviceSession,
	req LiveStepRequest,
) (*LiveStepResponse, error) {
	if session == nil {
		return nil, fmt.Errorf("no session resolved for live step execution")
	}

	if strings.TrimSpace(req.SessionID) == "" {
		req.SessionID = session.SessionID
	}
	if strings.TrimSpace(req.WorkflowRunID) == "" {
		req.WorkflowRunID = session.WorkflowRunID
	}

	respBody, err := m.workerRequestForSession(ctx, session, "/execute_step", req)
	if err != nil {
		return nil, m.explainWorkerSessionState(session, err)
	}

	var accepted stepAcceptedResponse
	if err := json.Unmarshal(respBody, &accepted); err == nil && accepted.Status == "accepted" && accepted.StepID != "" {
		result, pollErr := m.pollStepUntilDone(ctx, session, accepted.StepID, stepPollTimeout)
		if pollErr != nil {
			return nil, m.explainWorkerSessionState(session, pollErr)
		}
		return result, nil
	}

	// Sync fallback for older workers returning 200 with full result.
	var result LiveStepResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse execute_step response: %w", err)
	}
	return &result, nil
}

func (m *DeviceSessionManager) pollStepUntilDone(
	ctx context.Context,
	session *DeviceSession,
	stepID string,
	timeout time.Duration,
) (*LiveStepResponse, error) {
	deadline := time.Now().Add(timeout)
	delay := stepPollBaseDelay
	var retryAfter time.Duration
	var failingSince time.Time
	path := "/step_status/" + stepID

	for {
		if time.Now().After(deadline) {
			m.cancelStepBestEffort(session, stepID)
			return nil, fmt.Errorf("step %s did not complete within %v", stepID, timeout)
		}
		pause := max(delay, min(retryAfter, time.Until(deadline)))
		retryAfter = 0

		select {
		case <-ctx.Done():
			m.cancelStepBestEffort(session, stepID)
			return nil, ctx.Err()
		case <-time.After(pause):
		}

		respBody, err := m.workerRequestForSession(ctx, session, path, nil)
		if err != nil {
			// User cancelled mid-request: the in-flight HTTP call aborts
			// before the next loop iteration's <-ctx.Done() select can
			// fire. Treat this as a cancel and tell the worker to stop.
			if ctxErr := ctx.Err(); ctxErr != nil {
				m.cancelStepBestEffort(session, stepID)
				return nil, ctxErr
			}
			serverDelay, transient := classifyStepPollError(err)
			if !transient {
				return nil, fmt.Errorf("failed to poll step status for %s: %w", stepID, err)
			}
			if failingSince.IsZero() {
				failingSince = time.Now()
			}
			if failingFor := time.Since(failingSince); failingFor >= stepPollFailureTolerance {
				return nil, fmt.Errorf("failed to poll step status for %s after failing for %v: %w", stepID, failingFor.Round(time.Second), err)
			}
			retryAfter = serverDelay
			delay = nextStepPollDelay(delay)
			continue
		}
		failingSince = time.Time{}

		var status stepStatusResponse
		if err := json.Unmarshal(respBody, &status); err != nil {
			return nil, fmt.Errorf("failed to parse step_status response: %w", err)
		}

		if status.Status == "running" {
			delay = nextStepPollDelay(delay)
			continue
		}

		if status.Result == nil {
			return nil, fmt.Errorf("step %s finished with status %q but no result", stepID, status.Status)
		}
		var result LiveStepResponse
		if err := json.Unmarshal(status.Result, &result); err != nil {
			return nil, fmt.Errorf("failed to parse step result for %s: %w", stepID, err)
		}
		return &result, nil
	}
}

// stepCancelBudget caps the total time spent on POST /step_cancel + the
// post-cancel poll for terminal status. Picked so a healthy agent loop has
// enough yield points to land CancelledError, but a stuck step doesn't
// block the user's terminal indefinitely.
const stepCancelBudget = 5 * time.Second

func (m *DeviceSessionManager) cancelStepBestEffort(session *DeviceSession, stepID string) {
	cancelCtx, cancelFn := context.WithTimeout(context.Background(), stepCancelBudget)
	defer cancelFn()

	if _, err := m.workerRequestForSession(cancelCtx, session, "/step_cancel/"+stepID, nil); err != nil {
		return
	}

	// Poll briefly so the worker's _live_step_executing flag is cleared
	// before we exit. If the step doesn't terminate in budget, we exit
	// anyway -- the user has already given up.
	statusPath := "/step_status/" + stepID
	delay := 200 * time.Millisecond
	for {
		select {
		case <-cancelCtx.Done():
			return
		case <-time.After(delay):
		}

		body, err := m.workerRequestForSession(cancelCtx, session, statusPath, nil)
		if err != nil {
			return
		}
		var status stepStatusResponse
		if err := json.Unmarshal(body, &status); err != nil {
			return
		}
		if status.Status != "running" {
			return
		}
		if delay < time.Second {
			delay *= 2
		}
	}
}

func isWorkerConnectivityError(err error) bool {
	if err == nil {
		return false
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"no such host",
		"i/o timeout",
		"connection refused",
		"network is unreachable",
		"no route to host",
		"temporary failure in name resolution",
		"proxyconnect",
		"tls handshake timeout",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func workerProxyActionFromPath(path string) (string, error) {
	action := strings.TrimSpace(path)
	if action == "" {
		return "", fmt.Errorf("invalid worker path %q for proxy fallback", path)
	}
	action = strings.Trim(action, "/")
	if action == "" {
		return "", fmt.Errorf("invalid worker path %q for proxy fallback", path)
	}
	if strings.Contains(action, "/") {
		base := action[:strings.Index(action, "/")]
		if compoundPathActions[base] {
			return action, nil
		}
		return "", fmt.Errorf("invalid worker path %q for proxy fallback", path)
	}
	return action, nil
}

var compoundPathActions = map[string]bool{
	"step_status":        true,
	"step_cancel":        true,
	"install_status":     true,
	"device_state":       true,
	"camera_feed_status": true,
}

// proxyWorkerRequestForSession forwards a worker action through the backend
// device-proxy endpoint. CLI/MCP device control uses this as the canonical
// transport so sandboxed environments never depend on direct worker DNS.
func (m *DeviceSessionManager) proxyWorkerRequestForSession(
	ctx context.Context,
	session *DeviceSession,
	path string,
	body interface{},
) ([]byte, error) {
	if m.apiClient == nil {
		return nil, fmt.Errorf("backend proxy unavailable: no API client configured")
	}
	if session == nil || strings.TrimSpace(session.WorkflowRunID) == "" {
		return nil, fmt.Errorf("backend proxy unavailable: missing workflow run ID")
	}
	action, err := workerProxyActionFromPath(path)
	if err != nil {
		return nil, err
	}
	proxied, err := m.apiClient.ProxyWorkerRequestDetailed(ctx, session.WorkflowRunID, action, body, session.Platform == "web")
	respBody, statusCode, screenToken := proxied.Body, proxied.StatusCode, proxied.ScreenToken
	if err != nil {
		if session.Platform == "web" {
			var networkErr net.Error
			if !errors.Is(err, context.Canceled) && errors.As(err, &networkErr) && networkErr.Timeout() {
				err = analytics.WithFailureClass(err, analytics.FailureClassTimeout)
			}
			code := "connection_closed"
			switch analytics.FailureClassForError(err) {
			case analytics.FailureClassTimeout:
				code = "request_timeout"
			case analytics.FailureClassCancelled:
				code = "request_cancelled"
			}
			failure := &WorkerHTTPError{StatusCode: statusCode, Path: path, Code: code, ExecutionUncertain: runtimeInputAction(action), cause: err, sessionTraceID: session.TraceID}
			return nil, analytics.WithSafeDiagnostic(failure, failure.Error())
		}
		return nil, err
	}
	if statusCode >= 400 {
		code := ""
		var failure api.RuntimeWorkerFailure
		if session.Platform == "web" {
			code = "protocol_error"
			if json.Unmarshal(respBody, &failure) != nil {
				failure = api.RuntimeWorkerFailure{}
			} else {
				switch failure.Error {
				case "input_blocked":
					code = failure.Error
				case "stale_target", "target_unstable", "not_available_on_platform", "unsupported_web_element", "not_ready", "target_not_found", "no_focused_input", "invalid_request", "invalid_coordinates", "request_timeout", "observer_failed", "report_not_available", "grounding_failed", "connection_closed", "protocol_error", "unauthorized", "internal_error", "invalid_endpoint", "capacity_exhausted", "unsafe_navigation", "invalid_action", "capture_failed", "browser_crashed", "navigation_failed", "password_field_required", "password_focus_changed", "step_output_not_available", "session_stopping", "header_refused":
					code = failure.Error
				}
			}
			if runtimeInputAction(action) && (code == "request_timeout" || code == "connection_closed" || code == "protocol_error" || code == "session_stopping" && failure.ActionApplied == nil) {
				knownTimeoutOutcome := code == "request_timeout" && failure.InputDispatched != nil &&
					(!*failure.InputDispatched && (failure.ActionApplied == nil || !*failure.ActionApplied) ||
						*failure.InputDispatched && failure.ActionApplied != nil && *failure.ActionApplied)
				if !knownTimeoutOutcome {
					failure.ExecutionUncertain = true
				}
			}
			respBody = nil
		}
		workerErr := &WorkerHTTPError{
			StatusCode:         statusCode,
			Path:               path,
			Body:               string(respBody),
			Code:               code,
			ExecutionUncertain: failure.ExecutionUncertain,
			ActionApplied:      failure.ActionApplied,
			Recorded:           failure.Recorded,
			RetryAfter:         proxied.RetryAfter,
		}
		if session.Platform == "web" {
			if statusCode == http.StatusNotFound {
				var notFound struct {
					Detail string `json:"detail"`
				}
				if json.Unmarshal(proxied.Body, &notFound) == nil {
					workerErr.notFoundDetail = notFound.Detail
				}
			}
			if failure.Error == "" && statusCode < http.StatusInternalServerError {
				_, workerErr.proxyDetail = proxyFailureSummary(proxied.Body)
			}
			workerErr.cause = &api.APIError{StatusCode: statusCode}
			if code == "step_output_not_available" {
				workerErr.cause = analytics.WithFailureClass(
					workerErr.cause, analytics.FailureClassUsage,
				)
			} else if navigation := decodeRuntimeNavigationError(failure.NavigationError); code == "navigation_failed" && navigation != nil {
				workerErr.navigationError = navigation
				if navigation.FailureClass == "customer" {
					workerErr.cause = analytics.WithFailureClass(workerErr.cause, analytics.FailureClassUsage)
				}
			} else if code == "request_timeout" {
				workerErr.cause = analytics.WithFailureClass(workerErr.cause, analytics.FailureClassTimeout)
				workerErr.InputDispatched = failure.InputDispatched
				switch failure.FailureStage {
				case "grounding", "capture", "guard", "input", "settle", "publication":
					workerErr.failureStage = failure.FailureStage
				}
			}
			if failure.Error == "protocol_error" && failure.FailureStage == "response_validation" {
				workerErr.failureStage = failure.FailureStage
			}
			workerErr.sessionTraceID = session.TraceID
			return nil, analytics.WithSafeDiagnostic(workerErr, workerErr.Error())
		}
		if statusCode >= http.StatusInternalServerError {
			workerErr.proxyCode, workerErr.proxyDetail = proxyFailureSummary(respBody)
		}
		return nil, workerErr
	}
	if action == "screenshot" && session.Platform == "web" {
		if screenToken == "" {
			return nil, fmt.Errorf("web screenshot omitted its screen_token; capture a fresh screenshot before grounding")
		}
		m.mu.Lock()
		if m.screenAnchors == nil {
			m.screenAnchors = make(map[int]*screenAnchorState)
		}
		m.screenAnchors[session.Index] = &screenAnchorState{ImageBytes: append([]byte(nil), respBody...), RuntimeScreenToken: screenToken, SessionID: session.SessionID}
		m.mu.Unlock()
	}
	return respBody, nil
}

func runtimeInputAction(action string) bool {
	switch action {
	case "tap", "tap_target", "double_tap", "longpress", "drag", "swipe", "input", "clear_text", "key", "open_url", "navigate", "back", "hover", "scroll", "select", "upload_file", "reload", "forward", "hotkey", "tab_open", "tab_switch", "tab_close", "viewport", "clear_state":
		return true
	}
	return false
}

func (m *DeviceSessionManager) WorkerRequest(ctx context.Context, path string, body interface{}) ([]byte, error) {
	session, err := m.ResolveSession(-1)
	if err != nil {
		return nil, err
	}
	return m.WorkerRequestOnSession(ctx, session, path, body)
}

func (m *DeviceSessionManager) WorkerRequestForSession(ctx context.Context, index int, path string, body interface{}) ([]byte, error) {
	session, err := m.ResolveSession(index)
	if err != nil {
		return nil, err
	}
	return m.WorkerRequestOnSession(ctx, session, path, body)
}

// WorkerRequestOnSession sends a worker action to an already-resolved session.
// Prefer this over WorkerRequestForSession when the caller holds a session
// reference, since it works for sessions resolved by durable ID that carry
// UnattachedSessionIndex and therefore have no local index to look up.
func (m *DeviceSessionManager) WorkerRequestOnSession(ctx context.Context, session *DeviceSession, path string, body interface{}) ([]byte, error) {
	if session == nil {
		return nil, fmt.Errorf("no session resolved for worker request %s", path)
	}
	respBody, err := m.workerRequestForSession(ctx, session, path, body)
	if session.Platform == "web" && path == "/input" {
		if err != nil {
			var workerErr *WorkerHTTPError
			if errors.As(err, &workerErr) {
				return nil, err
			}
			return nil, fmt.Errorf("web text input failed; %s", m.nextStep(nextStepDiagnose))
		}
		type inputResponse struct {
			Success   *bool       `json:"success"`
			LatencyMs json.Number `json:"latency_ms,omitempty"`
			X         *int        `json:"x,omitempty"`
			Y         *int        `json:"y,omitempty"`
		}
		var response inputResponse
		if json.Unmarshal(respBody, &response) != nil || response.Success == nil {
			return nil, &WorkerHTTPError{Path: path, Code: "protocol_error", ExecutionUncertain: true}
		}
		return json.Marshal(struct {
			inputResponse
			api.WorkerActionTiming
		}{inputResponse: response, WorkerActionTiming: api.ParseWorkerActionTiming(respBody)})
	}
	if err != nil {
		return nil, m.explainWorkerSessionState(session, err)
	}
	return respBody, nil
}

func (m *DeviceSessionManager) lockInputAction(ctx context.Context, session *DeviceSession) (func(), error) {
	if m.workDir == "" {
		return func() {}, nil
	}
	if session == nil {
		return nil, fmt.Errorf("device session is required")
	}
	identity := strings.TrimSpace(session.SessionID)
	if identity == "" {
		identity = strings.TrimSpace(session.WorkflowRunID)
	}
	if identity == "" {
		return nil, fmt.Errorf("device session has no durable identity")
	}
	dir := filepath.Join(m.workDir, ".revyl")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(identity))
	lockName := fmt.Sprintf("device-input-%x.lock", digest[:10])
	return filelock.Acquire(ctx, filepath.Join(dir, lockName))
}

// nonIdempotentPaths lists worker paths whose side-effects make retry unsafe.
// Retrying these creates duplicate work (e.g. duplicate agent steps).
var nonIdempotentPaths = map[string]bool{
	"/set_fold_state":         true,
	"/start_screen_recording": true,
	"/stop_screen_recording":  true,
	"/input":                  true,
	"/execute_step":           true,
	"/install_async":          true,
	"/push_notification":      true,
	"/scroll":                 true,
	"/open_url":               true,
	"/device_shell":           true,
}

func CheckDeviceActionPlatform(session *DeviceSession, action string) error {
	action = strings.TrimPrefix(strings.SplitN(action, "?", 2)[0], "/")
	if session != nil && session.Platform != "web" && (action == "scroll" || action == "select" || action == "upload_file" || action == "tabs" || strings.HasPrefix(action, "tab_")) {
		return &api.APIError{StatusCode: http.StatusNotImplemented, Code: "not_available_on_platform", Message: fmt.Sprintf("%s is not supported on this platform; use a Web session", action)}
	}
	if session == nil || session.Platform != "web" {
		return nil
	}
	switch action {
	case "hierarchy", "code_execution", "code-execution", "pinch", "shake", "install", "install_async", "launch", "relaunch", "home", "go_home", "go-home", "kill_app", "kill-app", "open-app", "set_location", "push_notification", "push", "performance_metrics", "performance", "perf", "device-state", "state", "device_state", "download_file", "download-file", "start_screen_recording", "stop_screen_recording", "accessibility_audit":
		return &api.APIError{StatusCode: http.StatusNotImplemented, Code: "not_available_on_platform", Message: fmt.Sprintf("%s is not available on platform web", action)}
	}
	if action != "set_accessibility_settings" && (strings.HasPrefix(action, "set-") || strings.HasPrefix(action, "set_") || strings.HasPrefix(action, "device_state/")) {
		return fmt.Errorf("%s is not available on platform web", action)
	}
	return nil
}

func (m *DeviceSessionManager) workerRequestForSession(ctx context.Context, session *DeviceSession, path string, body interface{}) ([]byte, error) {
	if err := CheckDeviceActionPlatform(session, path); err != nil {
		return nil, err
	}
	if path == "/input" {
		unlock, err := m.lockInputAction(ctx, session)
		if err != nil {
			return nil, fmt.Errorf("serialize device input: %w", err)
		}
		defer unlock()
	}
	if session != nil {
		m.ResetIdleTimer(session.Index)
	}

	respBody, err := m.proxyWorkerRequestForSession(ctx, session, path, body)
	if err == nil {
		return respBody, nil
	}
	if session.Platform == "web" {
		return nil, err
	}

	var workerErr *WorkerHTTPError
	if errors.As(err, &workerErr) && workerErr.deviceNotConnected() {
		respBody, err = m.retryWhileDeviceConnects(ctx, session, path, body, workerErr)
		if err == nil || ctx.Err() != nil || errors.As(err, &workerErr) && workerErr.deviceNotConnected() {
			return respBody, err
		}
	}
	if errors.As(err, &workerErr) && workerErr.workerUnreachable() {
		respBody, err = m.retryWhileWorkerUnreachable(ctx, session, path, body, workerErr)
		if err == nil || ctx.Err() != nil {
			return respBody, err
		}
		if errors.As(err, &workerErr) && workerErr.workerUnreachable() {
			return nil, analytics.WithFailureClass(fmt.Errorf("%w. %s", workerErr, m.nextStep(nextStepDiagnose)), analytics.FailureClassNetwork)
		}
	}
	if errors.As(err, &workerErr) && workerErr.sessionTerminating() {
		return nil, analytics.WithFailureClass(workerErr, analytics.FailureClassSessionEnded)
	}
	if errors.As(err, &workerErr) && workerErr.workerEnded() {
		return nil, &workerSessionEndedError{worker: workerErr, nextStep: m.nextStep(nextStepStartNewSession)}
	}

	// Non-idempotent actions must not be retried -- return errors directly.
	if nonIdempotentPaths[path] {
		if errors.As(err, &workerErr) {
			return nil, workerErr
		}
		return nil, fmt.Errorf("backend device control request failed: %w", err)
	}

	if errors.As(err, &workerErr) {
		if workerErr.StatusCode == http.StatusServiceUnavailable {
			time.Sleep(2 * time.Second)

			retryRespBody, retryErr := m.proxyWorkerRequestForSession(ctx, session, path, body)
			if retryErr == nil {
				return retryRespBody, nil
			}

			var retryWorkerErr *WorkerHTTPError
			if errors.As(retryErr, &retryWorkerErr) {
				if guidance := m.sessionStateGuidance(session); guidance != "" {
					return nil, fmt.Errorf("%w. %s", retryWorkerErr, guidance)
				}
				return nil, fmt.Errorf("%w. %s", retryWorkerErr, m.nextStep(nextStepDeviceConnecting))
			}
			return nil, retryErr
		}
		if workerErr.StatusCode >= 500 {
			if guidance := m.sessionStateGuidance(session); guidance != "" {
				return nil, fmt.Errorf("%w. %s", workerErr, guidance)
			}
			return nil, fmt.Errorf("%w. %s", workerErr, m.nextStep(nextStepDiagnose))
		}
		return nil, workerErr
	}

	if reason, ended := m.checkSessionStatusOnFailure(session); reason != "" {
		if ended {
			return nil, analytics.WithFailureClass(fmt.Errorf("%s. %s", reason, m.nextStep(nextStepStartNewSession)), analytics.FailureClassSessionEnded)
		}
		return nil, fmt.Errorf("%s", reason)
	}

	return nil, fmt.Errorf("backend device control request failed: %w", err)
}

// retryWhileDeviceConnects repeats an action the worker refused because its
// device was not bound yet, backing off until deviceConnectRetryBudget runs
// out. The worker refuses before running anything, so a repeat cannot
// duplicate a non-idempotent action. It returns the first response that is not
// that refusal, or a device_not_ready failure once the budget is spent.
func (m *DeviceSessionManager) retryWhileDeviceConnects(ctx context.Context, session *DeviceSession, path string, body interface{}, workerErr *WorkerHTTPError) ([]byte, error) {
	deadline := time.Now().Add(deviceConnectRetryBudget)
	for delay := deviceConnectRetryDelay; ; delay = min(delay*2, deviceConnectRetryMaxDelay) {
		if time.Now().Add(delay).After(deadline) {
			return nil, analytics.WithFailureClass(
				fmt.Errorf("%w. The device was still not connected after retrying for %s. %s", workerErr, deviceConnectRetryBudget, m.nextStep(nextStepDiagnose)),
				analytics.FailureClassDeviceNotReady,
			)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("cancelled while waiting for the device to connect: %w", ctx.Err())
		case <-time.After(delay):
		}
		respBody, err := m.proxyWorkerRequestForSession(ctx, session, path, body)
		if err == nil || !errors.As(err, &workerErr) || !workerErr.deviceNotConnected() {
			return respBody, err
		}
	}
}

const (
	workerUnreachableRetries    = 3
	workerUnreachableRetryDelay = 2 * time.Second
	workerUnreachableMaxDelay   = 5 * time.Second
)

// retryWhileWorkerUnreachable repeats a request the device proxy could not
// connect the session's worker for. The proxy sends nothing to a worker it
// cannot connect to, so even an input action is safe to repeat.
func (m *DeviceSessionManager) retryWhileWorkerUnreachable(ctx context.Context, session *DeviceSession, path string, body interface{}, workerErr *WorkerHTTPError) ([]byte, error) {
	var err error = workerErr
	for attempt := 0; attempt < workerUnreachableRetries; attempt++ {
		delay := workerErr.RetryAfter
		if delay <= 0 || delay > workerUnreachableMaxDelay {
			delay = workerUnreachableRetryDelay
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("cancelled while retrying an unreachable device worker: %w", ctx.Err())
		case <-time.After(delay):
		}
		var respBody []byte
		respBody, err = m.proxyWorkerRequestForSession(ctx, session, path, body)
		if err == nil || !errors.As(err, &workerErr) || !workerErr.workerUnreachable() {
			return respBody, err
		}
	}
	return nil, err
}

func (m *DeviceSessionManager) explainWorkerSessionState(session *DeviceSession, err error) error {
	if session != nil && session.Platform == "web" {
		return err
	}
	var workerErr *WorkerHTTPError
	if !errors.As(err, &workerErr) {
		return err
	}
	switch {
	case workerErr.StatusCode == http.StatusNotFound:
		reason, ended := m.checkSessionStatusOnFailure(session)
		if ended {
			return analytics.WithFailureClass(fmt.Errorf("%w. %s. %s", err, reason, m.nextStep(nextStepStartNewSession)), analytics.FailureClassSessionEnded)
		}
		if reason != "" {
			return fmt.Errorf("%w. %s", err, reason)
		}
		return fmt.Errorf("%w. The device session did not accept this action and may have ended. %s", err, m.nextStep(nextStepListSessions))
	case workerErr.screenRefusalDetail() != "":
		return analytics.WithFailureClass(fmt.Errorf("%w. %s", err, workerErr.screenRefusalDetail()), analytics.FailureClassDevice)
	case workerErr.StatusCode == http.StatusConflict:
		return analytics.WithFailureClass(fmt.Errorf("%w. The device session is busy with another step or app install. %s", err, m.nextStep(nextStepRetryWhenIdle)), analytics.FailureClassSessionBusy)
	case workerErr.sessionTerminating():
		return analytics.WithFailureClass(fmt.Errorf("%w. The device session is ending. %s", err, m.nextStep(nextStepStartNewSession)), analytics.FailureClassSessionEnded)
	case workerErr.deviceNotConnected(), workerErr.workerUnreachable():
		return err
	case workerErr.StatusCode == http.StatusServiceUnavailable && nonIdempotentPaths[workerErr.Path]:
		if guidance := m.sessionStateGuidance(session); guidance != "" {
			return fmt.Errorf("%w. %s", err, guidance)
		}
		return fmt.Errorf("%w. %s", err, m.nextStep(nextStepDeviceConnecting))
	}
	return err
}

func (m *DeviceSessionManager) Screenshot(ctx context.Context) ([]byte, error) {
	return m.WorkerRequest(ctx, "/screenshot", nil)
}

func (m *DeviceSessionManager) ScreenshotForSession(ctx context.Context, index int) ([]byte, error) {
	return m.WorkerRequestForSession(ctx, index, "/screenshot", nil)
}

func (m *DeviceSessionManager) ScreenshotOnSession(ctx context.Context, session *DeviceSession) ([]byte, error) {
	return m.WorkerRequestOnSession(ctx, session, "/screenshot", nil)
}

type DeviceLogsPollResponse struct {
	Success        bool                    `json:"success"`
	Platform       string                  `json:"platform"`
	SessionID      string                  `json:"session_id,omitempty"`
	NextCursor     string                  `json:"next_cursor"`
	CaptureRunning bool                    `json:"capture_running"`
	Items          []string                `json:"items"`
	PageLogs       *api.RuntimePageLogPage `json:"page_logs,omitempty"`
	WindowHasMore  *bool                   `json:"-"`
}

type PerfSampleItem struct {
	Timestamp    float64                `json:"timestamp"`
	CPU          map[string]interface{} `json:"cpu,omitempty"`
	MemoryApp    map[string]interface{} `json:"memory_app,omitempty"`
	MemorySystem map[string]interface{} `json:"memory_system,omitempty"`
	FPS          *float64               `json:"fps,omitempty"`
}

type PerfPollSummary struct {
	SampleCount   int      `json:"sample_count"`
	WindowStart   *float64 `json:"window_start,omitempty"`
	WindowEnd     *float64 `json:"window_end,omitempty"`
	AvgCPUPercent *float64 `json:"avg_cpu_percent,omitempty"`
	PeakRSSMB     *float64 `json:"peak_rss_mb,omitempty"`
	AvgRSSMB      *float64 `json:"avg_rss_mb,omitempty"`
	AvgFPS        *float64 `json:"avg_fps,omitempty"`
}

type PerfPollResponse struct {
	Success        bool             `json:"success"`
	Platform       string           `json:"platform"`
	SessionID      string           `json:"session_id,omitempty"`
	NextCursor     string           `json:"next_cursor"`
	CaptureRunning bool             `json:"capture_running"`
	Items          []PerfSampleItem `json:"items"`
	Summary        *PerfPollSummary `json:"summary,omitempty"`
}

type LiveNetworkTiming struct {
	DNSMs      *float64 `json:"dns_ms,omitempty"`
	ConnectMs  *float64 `json:"connect_ms,omitempty"`
	TLSMs      *float64 `json:"tls_ms,omitempty"`
	TTFBMs     *float64 `json:"ttfb_ms,omitempty"`
	DownloadMs *float64 `json:"download_ms,omitempty"`
	Protocol   *string  `json:"protocol,omitempty"`
}

type LiveNetworkRequestItem struct {
	URL              string             `json:"url"`
	Method           string             `json:"method"`
	StatusCode       int                `json:"status_code"`
	StartTimeS       float64            `json:"start_time_s"`
	VideoRelativeS   *float64           `json:"video_relative_s,omitempty"`
	DurationMs       float64            `json:"duration_ms"`
	RequestBodySize  int                `json:"request_body_size"`
	ResponseBodySize int                `json:"response_body_size"`
	Error            *string            `json:"error,omitempty"`
	IsAuth           bool               `json:"is_auth"`
	ContentType      *string            `json:"content_type,omitempty"`
	Timing           *LiveNetworkTiming `json:"timing,omitempty"`
}

type NetworkPollResponse struct {
	Success        bool                     `json:"success"`
	Platform       string                   `json:"platform"`
	SessionID      string                   `json:"session_id,omitempty"`
	NextCursor     string                   `json:"next_cursor"`
	CaptureRunning bool                     `json:"capture_running"`
	Items          []LiveNetworkRequestItem `json:"items"`
	RuntimeSummary *api.RuntimeSummaryPage  `json:"runtime_summary,omitempty"`
}

func (m *DeviceSessionManager) PollDeviceLogsForSession(ctx context.Context, index int, cursor string, limit int) (*DeviceLogsPollResponse, error) {
	session, err := m.ResolveSession(index)
	if err != nil {
		return nil, err
	}
	return m.PollDeviceLogsOnSession(ctx, session, cursor, limit, nil, false)
}

// PollDeviceLogsOnSession reads captured log lines after cursor. A passive read,
// such as a follow loop's repeat poll, leaves the session's idle timer alone.
func (m *DeviceSessionManager) PollDeviceLogsOnSession(ctx context.Context, session *DeviceSession, cursor string, limit int, sinceUnixMs *int64, passive bool) (*DeviceLogsPollResponse, error) {
	if session.Platform == "web" {
		var page api.RuntimePageLogPage
		if err := m.readRuntimePage(ctx, session, "page_logs", cursor, limit, passive, &page); err != nil {
			return nil, err
		}
		if page.Entries == nil || len(page.Entries) > limit || page.NextCursor < 0 {
			return nil, fmt.Errorf("web page_logs returned an invalid response")
		}
		lines := make([]string, len(page.Entries))
		for i, entry := range page.Entries {
			lines[i] = fmt.Sprintf("%s %s/%s: %s", entry.LoggedAt, entry.Level, entry.Source, entry.Text)
		}
		// The worker answers page_logs only while it captures the page, so a page is proof the capture runs.
		return &DeviceLogsPollResponse{Success: true, Platform: "web", SessionID: session.SessionID, NextCursor: strconv.FormatInt(page.NextCursor, 10), CaptureRunning: true, Items: lines, PageLogs: &page}, nil
	}
	path := fmt.Sprintf("/device_logs?cursor=%s&limit=%d", url.QueryEscape(cursor), limit)
	if sinceUnixMs != nil {
		path += "&since_unix_ms=" + strconv.FormatInt(*sinceUnixMs, 10)
	}
	respBody, err := m.WorkerRequestOnSession(ctx, session, withPassiveRead(path, passive), nil)
	if err != nil {
		return nil, err
	}
	var result struct {
		DeviceLogsPollResponse
		WindowHasMore *bool `json:"window_has_more"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse device_logs response: %w", err)
	}
	result.DeviceLogsPollResponse.WindowHasMore = result.WindowHasMore
	return &result.DeviceLogsPollResponse, nil
}

func (m *DeviceSessionManager) PollPerformanceMetricsForSession(ctx context.Context, index int, cursor string, limit int) (*PerfPollResponse, error) {
	session, err := m.ResolveSession(index)
	if err != nil {
		return nil, err
	}
	return m.PollPerformanceMetricsOnSession(ctx, session, cursor, limit, false)
}

// PollPerformanceMetricsOnSession reads performance samples after cursor. A
// passive read leaves the session's idle timer alone.
func (m *DeviceSessionManager) PollPerformanceMetricsOnSession(ctx context.Context, session *DeviceSession, cursor string, limit int, passive bool) (*PerfPollResponse, error) {
	path := fmt.Sprintf("/performance_metrics?cursor=%s&limit=%d", url.QueryEscape(cursor), limit)
	respBody, err := m.WorkerRequestOnSession(ctx, session, withPassiveRead(path, passive), nil)
	if err != nil {
		return nil, err
	}
	var result PerfPollResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse performance_metrics response: %w", err)
	}
	return &result, nil
}

func (m *DeviceSessionManager) PollNetworkRequestsForSession(ctx context.Context, index int, cursor string, limit int, maxBytes int) (*NetworkPollResponse, error) {
	session, err := m.ResolveSession(index)
	if err != nil {
		return nil, err
	}
	return m.PollNetworkRequestsOnSession(ctx, session, cursor, limit, maxBytes, false)
}

// PollNetworkRequestsOnSession reads captured requests after cursor. A passive
// read leaves the session's idle timer alone.
func (m *DeviceSessionManager) PollNetworkRequestsOnSession(ctx context.Context, session *DeviceSession, cursor string, limit int, maxBytes int, passive bool) (*NetworkPollResponse, error) {
	if session.Platform == "web" {
		startCursor, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil || startCursor < 0 || limit < 1 || limit > runtimeSummaryPageMaxEntries {
			return nil, fmt.Errorf("web requests polls require a nonnegative cursor and a limit from 1 to %d", runtimeSummaryPageMaxEntries)
		}
		return m.readWebRequests(ctx, session, startCursor, limit, false, passive)
	}
	path := fmt.Sprintf(
		"/network_requests?cursor=%s&limit=%d&max_bytes=%d",
		url.QueryEscape(cursor),
		limit,
		maxBytes,
	)
	respBody, err := m.WorkerRequestOnSession(ctx, session, withPassiveRead(path, passive), nil)
	if err != nil {
		return nil, err
	}
	var result NetworkPollResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse network_requests response: %w", err)
	}
	return &result, nil
}

// ReadNewestWebRequestsOnSession reads a Web session's whole retained request
// feed once and returns its newest limit request entries, oldest first.
// DroppedBeforeCursor is true when older entries were left out.
func (m *DeviceSessionManager) ReadNewestWebRequestsOnSession(ctx context.Context, session *DeviceSession, limit int) (*NetworkPollResponse, error) {
	if session.Platform != "web" || limit < 1 || limit > runtimeSummaryPageMaxEntries {
		return nil, fmt.Errorf("newest web requests reads require a Web session and a limit from 1 to %d", runtimeSummaryPageMaxEntries)
	}
	return m.readWebRequests(ctx, session, 0, limit, true, false)
}

func (m *DeviceSessionManager) readWebRequests(ctx context.Context, session *DeviceSession, startCursor int64, limit int, newest bool, passive bool) (*NetworkPollResponse, error) {
	requests := &api.RuntimeSummaryPage{Entries: []api.RuntimeLiveSummary{}, NextCursor: startCursor}
	full := func() bool { return !newest && len(requests.Entries) == limit }
	maxPages := webRequestPollMaxPages
	if newest {
		maxPages = webRequestNewestReadMaxPages
	}
	for range maxPages {
		page, err := m.pollRuntimeSummaries(ctx, session, "requests", strconv.FormatInt(requests.NextCursor, 10), runtimeSummaryPageMaxEntries, passive)
		if err != nil {
			return nil, err
		}
		requests.DroppedBeforeCursor = requests.DroppedBeforeCursor || page.DroppedBeforeCursor
		requests.NextCursor = page.NextCursor
		for _, entry := range page.Entries {
			if full() {
				break
			}
			requests.NextCursor = entry.Sequence
			if entry.Kind == "request" {
				requests.Entries = append(requests.Entries, entry)
			}
		}
		if full() || len(page.Entries) < runtimeSummaryPageMaxEntries {
			break
		}
	}
	if excess := len(requests.Entries) - limit; excess > 0 {
		requests.Entries = append([]api.RuntimeLiveSummary{}, requests.Entries[excess:]...)
		requests.DroppedBeforeCursor = true
	}
	return &NetworkPollResponse{Success: true, Platform: "web", SessionID: session.SessionID, NextCursor: strconv.FormatInt(requests.NextCursor, 10), CaptureRunning: true, RuntimeSummary: requests}, nil
}

const runtimeSummaryPageMaxEntries = 100

// withPassiveRead marks a worker read as automatic polling so it does not count
// as session activity. Only passive=true is sent: the Web proxy refuses any
// other value, and workers count a read that names neither as activity.
func withPassiveRead(path string, passive bool) string {
	if !passive {
		return path
	}
	return path + "&passive=true"
}

// webRequestPollMaxPages bounds one Web request poll to three pages of
// summaries, more than the 256 the Web worker keeps, so a poll reads the whole
// feed captured when it started.
const webRequestPollMaxPages = 3

// webRequestNewestReadMaxPages bounds a newest-first read, which keeps reading
// until a short page so summaries the page adds during the read still count.
const webRequestNewestReadMaxPages = 10

func (m *DeviceSessionManager) pollRuntimeSummaries(ctx context.Context, session *DeviceSession, action, cursor string, limit int, passive bool) (*api.RuntimeSummaryPage, error) {
	var page api.RuntimeSummaryPage
	if err := m.readRuntimePage(ctx, session, action, cursor, limit, passive, &page); err != nil {
		return nil, err
	}
	if page.Entries == nil || len(page.Entries) > runtimeSummaryPageMaxEntries || page.NextCursor < 0 {
		return nil, fmt.Errorf("runtime summaries returned an invalid response")
	}
	return &page, nil
}

func (m *DeviceSessionManager) readRuntimePage(ctx context.Context, session *DeviceSession, action, cursor string, limit int, passive bool, page any) error {
	parsedCursor, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil || parsedCursor < 0 || limit < 1 || limit > 100 {
		return fmt.Errorf("web %s polls require a nonnegative cursor and a limit from 1 to 100", action)
	}
	body, err := m.WorkerRequestOnSession(ctx, session, withPassiveRead(fmt.Sprintf("/%s?cursor=%d&limit=%d", action, parsedCursor, limit), passive), nil)
	if err != nil {
		return err
	}
	if json.Unmarshal(body, page) != nil {
		return fmt.Errorf("web %s returned an invalid response", action)
	}
	return nil
}

type ResolvedTarget struct {
	X           int
	Y           int
	ScreenToken string
}

type workerResolveTargetRequest = api.WorkerResolveTargetRequest
type workerResolveTargetResponse = api.WorkerResolveTargetResponse

func (m *DeviceSessionManager) ResolveTarget(ctx context.Context, target string) (*ResolvedTarget, error) {
	session, err := m.ResolveSession(-1)
	if err != nil {
		return nil, err
	}
	return m.resolveTargetForSession(ctx, session, target)
}

func (m *DeviceSessionManager) ResolveTargetForSession(ctx context.Context, index int, target string) (*ResolvedTarget, error) {
	session, err := m.ResolveSession(index)
	if err != nil {
		return nil, err
	}
	return m.resolveTargetForSession(ctx, session, target)
}

func (m *DeviceSessionManager) ResolveTargetOnSession(ctx context.Context, session *DeviceSession, target string) (*ResolvedTarget, error) {
	if session == nil {
		return nil, fmt.Errorf("no session resolved for grounding target %q", target)
	}
	return m.resolveTargetForSession(ctx, session, target)
}

func (m *DeviceSessionManager) ResolveTargetFromAnchor(
	ctx context.Context,
	index int,
	screenToken string,
	target string,
) (*ResolvedTarget, error) {
	session, err := m.ResolveSession(index)
	if err != nil {
		return nil, err
	}
	if session.Platform == "web" {
		runtimeToken, err := m.RuntimeScreenTokenForAnchor(session, screenToken)
		if err != nil {
			return nil, err
		}
		return m.resolveTargetViaWorkerWithToken(ctx, session, target, runtimeToken)
	}
	screenshotBytes, _, err := m.LoadAnchorImage(session.Index, screenToken)
	if err != nil {
		return nil, fmt.Errorf("load screenshot anchor for grounding: %w", err)
	}
	return m.resolveTargetFromImageForSession(ctx, session, target, screenshotBytes)
}

func (m *DeviceSessionManager) resolveTargetForSession(ctx context.Context, session *DeviceSession, target string) (*ResolvedTarget, error) {
	resolved, workerErr := m.resolveTargetViaWorkerForSession(ctx, session, target)
	if workerErr == nil {
		return resolved, nil
	}

	if session.Platform == "web" || !shouldFallbackToBackendGrounding(workerErr) {
		return nil, m.explainWorkerSessionState(session, workerErr)
	}

	ui.PrintDebug("worker resolve_target unavailable, falling back to backend grounding: %v", workerErr)
	resolved, err := m.resolveTargetViaBackendForSession(ctx, session, target)
	if err != nil {
		return nil, m.explainWorkerSessionState(session, err)
	}
	return resolved, nil
}

func shouldFallbackToBackendGrounding(err error) bool {
	if err == nil {
		return false
	}

	var workerErr *WorkerHTTPError
	if errors.As(err, &workerErr) {
		if workerErr.StatusCode >= 500 {
			return true
		}
		switch workerErr.StatusCode {
		case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
			return true
		default:
			return false
		}
	}

	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "worker resolve_target returned invalid json")
}

func (m *DeviceSessionManager) resolveTargetViaWorkerForSession(ctx context.Context, session *DeviceSession, target string) (*ResolvedTarget, error) {
	return m.resolveTargetViaWorkerWithToken(ctx, session, target, "")
}

func (m *DeviceSessionManager) resolveTargetViaWorkerWithToken(ctx context.Context, session *DeviceSession, target, screenToken string) (*ResolvedTarget, error) {
	body := workerResolveTargetRequest{
		Target:      target,
		SessionID:   session.SessionID,
		ScreenToken: screenToken,
	}
	respBody, err := m.workerRequestForSession(ctx, session, "/resolve_target", body)
	if err != nil {
		return nil, err
	}

	var resolvedResp workerResolveTargetResponse
	if err := json.Unmarshal(respBody, &resolvedResp); err != nil {
		return nil, fmt.Errorf("worker resolve_target returned invalid JSON: %w", err)
	}

	if !resolvedResp.Found {
		reason := resolvedResp.Error
		if session.Platform == "web" {
			reason = ""
		}
		return nil, m.TargetNotFound(target, reason)
	}
	if resolvedResp.X == nil || resolvedResp.Y == nil {
		return nil, fmt.Errorf("worker resolve_target response omitted resolved coordinates")
	}
	if session.Platform == "web" && (resolvedResp.ScreenToken == "" || len(resolvedResp.ScreenToken) > 8192 || *resolvedResp.X < 0 || *resolvedResp.Y < 0) {
		return nil, fmt.Errorf("worker resolve_target omitted a valid screen_token or coordinates; capture a fresh screenshot")
	}

	return &ResolvedTarget{
		X:           *resolvedResp.X,
		Y:           *resolvedResp.Y,
		ScreenToken: resolvedResp.ScreenToken,
	}, nil
}

// resolveTargetViaBackendForSession resolves coordinates through the backend
// grounding proxy, used as compatibility fallback for older workers.
func (m *DeviceSessionManager) resolveTargetViaBackendForSession(ctx context.Context, session *DeviceSession, target string) (*ResolvedTarget, error) {
	screenshotBytes, err := m.workerRequestForSession(ctx, session, "/screenshot", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to capture screenshot for grounding: %w", err)
	}
	return m.resolveTargetFromImageForSession(ctx, session, target, screenshotBytes)
}

func (m *DeviceSessionManager) resolveTargetFromImageForSession(
	ctx context.Context,
	session *DeviceSession,
	target string,
	screenshotBytes []byte,
) (*ResolvedTarget, error) {
	imageBase64 := base64.StdEncoding.EncodeToString(screenshotBytes)

	width, height, ok := pngDimensions(screenshotBytes)
	if !ok {
		width = 1080
		height = 1920
	}

	// Step 3: Call backend grounding endpoint (routes through Hatchet)
	sessionID := session.SessionID
	platform := session.Platform

	groundResp, err := m.apiClient.GroundElement(ctx, &api.GroundElementRequest{
		Target:      target,
		ImageBase64: imageBase64,
		Width:       width,
		Height:      height,
		Platform:    platform,
		SessionID:   sessionID,
	})
	if err != nil {
		return nil, fmt.Errorf("grounding request failed: %w", err)
	}

	if !groundResp.Found {
		return nil, m.TargetNotFound(target, groundResp.Error)
	}

	resolvedX := groundResp.X
	resolvedY := groundResp.Y
	if session.ScreenWidth > 0 && session.ScreenHeight > 0 {
		resolvedX = scaleGroundedCoordinate(groundResp.X, width, session.ScreenWidth)
		resolvedY = scaleGroundedCoordinate(groundResp.Y, height, session.ScreenHeight)
	}
	return &ResolvedTarget{
		X: resolvedX,
		Y: resolvedY,
	}, nil
}

func scaleGroundedCoordinate(imageCoordinate, imageSize, deviceSize int) int {
	if imageSize <= 0 || deviceSize <= 0 {
		return imageCoordinate
	}
	scaled := imageCoordinate * deviceSize / imageSize
	return max(0, min(scaled, deviceSize-1))
}

// SyncSessions reconciles local session state against the backend active-session list.
func (m *DeviceSessionManager) SyncSessions(ctx context.Context) (syncErr error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	defer func() {
		if syncErr == nil {
			return
		}
		for idx, session := range m.sessions {
			if !m.sessionOwnerAllowedLocked(nil, sessionCacheIdentityFor(session)) {
				m.discardSessionLocked(idx)
			}
		}
	}()

	if len(m.sessions) == 0 {
		m.loadLocalCache()
	}

	type activeSessionsResult struct {
		resp *api.ActiveDeviceSessionsResponse
		err  error
	}
	var prefetchedActive chan activeSessionsResult
	if m.apiClient != nil && m.orgID != "" {
		prefetchedActive = make(chan activeSessionsResult, 1)
		cachedOrgID := m.orgID
		go func() {
			resp, err := m.apiClient.GetActiveDeviceSessions(ctx, cachedOrgID)
			prefetchedActive <- activeSessionsResult{resp: resp, err: err}
		}()
	}

	if err := m.ensureOrgInfoLocked(ctx); err != nil {
		return err
	}
	m.sortSessionsByOrganizationLocked()

	var active activeSessionsResult
	if prefetchedActive != nil {
		active = <-prefetchedActive
	} else {
		active.resp, active.err = m.apiClient.GetActiveDeviceSessions(ctx, m.orgID)
	}
	if active.err != nil {
		return fmt.Errorf("failed to fetch active sessions: %w", active.err)
	}
	activeResp := active.resp
	m.inventoryConfirmed = true
	m.unreachableSessions = nil

	removedSessions := make([]sessionCacheIdentity, 0)
	backendSessions := make([]api.ActiveDeviceSessionItem, 0, len(activeResp.Sessions))
	for _, s := range activeResp.Sessions {
		identity := sessionCacheIdentity{sessionID: s.Id, workflowRunID: stringValue(s.WorkflowRunId)}
		if m.sessionOwnerAllowedLocked(s.UserEmail, identity) {
			backendSessions = append(backendSessions, s)
		} else {
			removedSessions = append(removedSessions, identity)
		}
	}

	sort.Slice(backendSessions, func(i, j int) bool {
		var ci, cj time.Time
		if backendSessions[i].CreatedAt != nil {
			ci = *backendSessions[i].CreatedAt
		}
		if backendSessions[j].CreatedAt != nil {
			cj = *backendSessions[j].CreatedAt
		}
		if ci.Equal(cj) {
			return backendSessions[i].Id < backendSessions[j].Id
		}
		return ci.Before(cj)
	})

	allBackendIDs := make(map[string]bool)
	for _, s := range activeResp.Sessions {
		allBackendIDs[s.Id] = true
	}

	backendIDsByWorkflow := make(map[string]string)
	backendSessionByID := make(map[string]api.ActiveDeviceSessionItem, len(backendSessions))
	backendSessionByWorkflow := make(map[string]api.ActiveDeviceSessionItem)
	for _, bs := range backendSessions {
		backendSessionByID[bs.Id] = bs
		if bs.WorkflowRunId != nil && *bs.WorkflowRunId != "" {
			backendIDsByWorkflow[*bs.WorkflowRunId] = bs.Id
			backendSessionByWorkflow[*bs.WorkflowRunId] = bs
		}
	}

	for _, other := range m.sessionsElsewhere {
		if allBackendIDs[other.SessionID] || backendIDsByWorkflow[other.WorkflowRunID] != "" {
			other.BackendOrigin = m.backendOrigin()
			other.OrgID = m.orgID
			m.sessions[other.Index] = other
		}
	}

	endedSessions := make([]*EndedSession, 0)
	for idx, ls := range m.sessions {
		if sessionCacheContainsIdentity(removedSessions, ls) {
			m.discardSessionLocked(idx)
		}
	}

	reconcileSessionIDsByWorkflow(m.sessions, backendIDsByWorkflow)
	for _, ls := range m.sessions {
		if bs, ok := backendSessionByID[ls.SessionID]; ok {
			ls.BackendOrigin = m.backendOrigin()
			ls.AppName = stringValue(bs.AppName)
			if ls.Platform != "web" {
				ls.WhepURL = bs.WhepUrl
			}
			if bs.TraceId != nil {
				ls.TraceID = strings.TrimSpace(*bs.TraceId)
			}
			applyBackendScreenDimensions(ls, bs.ScreenWidth, bs.ScreenHeight)
			applyBackendDeviceTarget(ls, bs.DeviceModel, bs.OsVersion)
			applyBackendLastActivity(ls, bs)
			applyBackendComputerSession(ls, bs)
			applyBackendIdleTimeout(ls, bs)
			continue
		}
		if ls.Platform == "web" {
			continue
		}
		if bs, ok := backendSessionByWorkflow[ls.WorkflowRunID]; ok {
			ls.BackendOrigin = m.backendOrigin()
			ls.AppName = stringValue(bs.AppName)
			ls.SessionID = bs.Id
			ls.WhepURL = bs.WhepUrl
			if bs.TraceId != nil {
				ls.TraceID = strings.TrimSpace(*bs.TraceId)
			}
			applyBackendScreenDimensions(ls, bs.ScreenWidth, bs.ScreenHeight)
			applyBackendDeviceTarget(ls, bs.DeviceModel, bs.OsVersion)
			applyBackendLastActivity(ls, bs)
			applyBackendComputerSession(ls, bs)
			applyBackendIdleTimeout(ls, bs)
		}
	}
	settlementReads := m.readSessionSettlements(ctx, allBackendIDs)
	pruneTime := time.Now()
	var settlementReadErrors []error
	for idx, ls := range m.sessions {
		if allBackendIDs[ls.SessionID] {
			continue
		}
		settlement := settlementReads[idx]
		detail, err := settlement.detail, settlement.err
		if err != nil {
			var apiError *api.APIError
			if !errors.As(err, &apiError) || apiError.StatusCode != http.StatusNotFound {
				settlementReadErrors = append(settlementReadErrors, fmt.Errorf("could not confirm session %s cleanup: %w", ls.SessionID, err))
				if !m.sessionOwnerAllowedLocked(nil, sessionCacheIdentityFor(ls)) {
					removedSessions = append(removedSessions, sessionCacheIdentityFor(ls))
					m.discardSessionLocked(idx)
				}
				continue
			}
		} else if !detail.StopConfirmed() {
			if !m.sessionOwnerAllowedLocked(detail.UserEmail, sessionCacheIdentityFor(ls)) {
				removedSessions = append(removedSessions, sessionCacheIdentityFor(ls))
				m.discardSessionLocked(idx)
			}
			continue
		}
		// Drop boot-time before_session secrets for sessions that vanished
		// without StopSession (idle expiry on the backend, crash, etc.).
		if ls != nil {
			_ = beforesession.ClearSessionValues(m.workDir, ls.SessionID)
			if err := sessionprofile.ClearAppliedProfile(m.workDir, ls.SessionID); err != nil {
				ui.PrintWarning("%v", err)
			}
			removedSessions = append(removedSessions, sessionCacheIdentityFor(ls))
			endedSessions = append(endedSessions, endedSessionFromPrune(ls, detail, pruneTime))
		}
		// The backend is authoritative about which sessions still exist, so this
		// pruning must survive the merge instead of being re-read from the file.
		m.discardSessionLocked(idx)
	}

	localByID := make(map[string]int)
	for idx, ls := range m.sessions {
		if ls.SessionID != "" {
			localByID[ls.SessionID] = idx
		}
	}

	uncachedSessions := make([]api.ActiveDeviceSessionItem, 0)
	for _, bs := range backendSessions {
		if _, exists := localByID[bs.Id]; exists {
			continue
		}
		if isOtherProofRunSession(bs.SourceMetadata, activeResp.ProofRunId) {
			continue
		}
		uncachedSessions = append(uncachedSessions, bs)
	}
	workerProbes := m.probeUncachedSessionWorkers(ctx, uncachedSessions)

	addedSessions := make([]*DeviceSession, 0)
	for probeIdx, bs := range uncachedSessions {
		if bs.Platform == "web" {
			detail, err := m.apiClient.GetDeviceSessionByID(ctx, bs.Id)
			if err == nil && !isWebSessionDetail(detail) {
				continue
			}
			if err != nil || detail.WorkflowRunID == nil || *detail.WorkflowRunID == "" || stringValue(detail.ViewerKind) != string(api.DeviceSessionDetailResponseViewerKindWhep) || detail.Status != "running" {
				m.unreachableSessions = append(m.unreachableSessions, unreachableSessionFrom(bs))
				continue
			}
			session := &DeviceSession{Index: m.nextIndex, SessionID: bs.Id, WorkflowRunID: *detail.WorkflowRunID, Platform: "web", AppName: stringValue(bs.AppName), ViewerURL: fmt.Sprintf("%s/sessions/%s", config.GetAppURL(m.devMode), url.PathEscape(bs.Id)), StartedAt: time.Now(), LastActivity: time.Now()}
			frame, token, err := m.readRuntimeReadyLocked(ctx, session)
			if err != nil {
				m.unreachableSessions = append(m.unreachableSessions, unreachableSessionFrom(bs))
				continue
			}
			m.nextIndex++
			if bs.StartedAt != nil {
				session.StartedAt = *bs.StartedAt
			}
			applyBackendLastActivity(session, bs)
			applyBackendComputerSession(session, bs)
			applyBackendIdleTimeout(session, bs)
			m.sessions[session.Index] = session
			m.screenAnchors[session.Index] = &screenAnchorState{ImageBytes: frame, RuntimeScreenToken: token, SessionID: bs.Id}
			addedSessions = append(addedSessions, session)
			m.resetIdleTimerForSessionLocked(session.Index, context.Background())
			continue
		}

		probe := workerProbes[probeIdx]
		if probe.workerBaseURL == "" {
			m.unreachableSessions = append(m.unreachableSessions, unreachableSessionFrom(bs))
			continue
		}
		if probe.healthErr != nil {
			ui.PrintDebug("skipping session %s: worker unreachable (%v)", shortPrefix(bs.Id, 8), probe.healthErr)
			m.unreachableSessions = append(m.unreachableSessions, unreachableSessionFrom(bs))
			continue
		}
		workerBaseURL := probe.workerBaseURL
		workflowRunID := *bs.WorkflowRunId
		traceID := ""
		if bs.TraceId != nil {
			traceID = strings.TrimSpace(*bs.TraceId)
		}

		appURL := config.GetAppURL(m.devMode)
		viewerURL := fmt.Sprintf("%s/sessions/%s", appURL, url.PathEscape(bs.Id))

		startedAt := time.Now()
		if bs.StartedAt != nil {
			startedAt = *bs.StartedAt
		}

		idx := m.nextIndex
		m.nextIndex++

		session := &DeviceSession{
			Index:         idx,
			AppName:       stringValue(bs.AppName),
			SessionID:     bs.Id,
			WorkflowRunID: workflowRunID,
			TraceID:       traceID,
			WorkerBaseURL: workerBaseURL,
			ViewerURL:     viewerURL,
			WhepURL:       bs.WhepUrl,
			Platform:      bs.Platform,
			StartedAt:     startedAt,
			LastActivity:  time.Now(),
		}
		applyBackendScreenDimensions(session, bs.ScreenWidth, bs.ScreenHeight)
		applyBackendDeviceTarget(session, bs.DeviceModel, bs.OsVersion)
		applyBackendLastActivity(session, bs)
		applyBackendComputerSession(session, bs)
		applyBackendIdleTimeout(session, bs)

		m.sessions[idx] = session
		addedSessions = append(addedSessions, session)
		m.resetIdleTimerForSessionLocked(idx, context.Background())
	}

	if m.activeIndex >= 0 {
		if _, ok := m.sessions[m.activeIndex]; !ok {
			m.activeIndex = -1
		}
	}

	updatedSessions := make([]*DeviceSession, 0, len(m.sessions))
	for _, session := range m.sessions {
		updatedSessions = append(updatedSessions, session)
	}
	syncErr = m.persistSessionsWithMutation(sessionCacheMutation{
		removedSessions: removedSessions,
		addedSessions:   addedSessions,
		updatedSessions: updatedSessions,
		endedSessions:   endedSessions,
		resetNextIndex:  len(m.sessions) == 0,
	})
	return errors.Join(syncErr, errors.Join(settlementReadErrors...))
}

const syncSessionWorkerProbeConcurrency = 8

type sessionWorkerProbe struct {
	workerBaseURL string
	healthErr     error
}

type sessionSettlementRead struct {
	detail *api.DeviceSessionDetail
	err    error
}

// readSessionSettlements reads, concurrently, the backend detail of every
// cached session missing from the active list, keyed by session index. Caller
// must hold m.mu.
func (m *DeviceSessionManager) readSessionSettlements(
	ctx context.Context,
	activeSessionIDs map[string]bool,
) map[int]sessionSettlementRead {
	sessionIDsByIndex := make(map[int]string)
	for idx, session := range m.sessions {
		if !activeSessionIDs[session.SessionID] {
			sessionIDsByIndex[idx] = session.SessionID
		}
	}
	reads := make(map[int]sessionSettlementRead, len(sessionIDsByIndex))
	var readsMu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, syncSessionWorkerProbeConcurrency)
	for idx, sessionID := range sessionIDsByIndex {
		wg.Add(1)
		go func(idx int, sessionID string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			detail, err := m.apiClient.GetDeviceSessionByID(ctx, sessionID)
			readsMu.Lock()
			reads[idx] = sessionSettlementRead{detail: detail, err: err}
			readsMu.Unlock()
		}(idx, sessionID)
	}
	wg.Wait()
	return reads
}

func (m *DeviceSessionManager) probeUncachedSessionWorkers(
	ctx context.Context,
	sessions []api.ActiveDeviceSessionItem,
) []sessionWorkerProbe {
	probes := make([]sessionWorkerProbe, len(sessions))
	var wg sync.WaitGroup
	sem := make(chan struct{}, syncSessionWorkerProbeConcurrency)
	for i := range sessions {
		if sessions[i].Platform == "web" {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			probes[idx] = m.probeSessionWorker(ctx, sessions[idx])
		}(i)
	}
	wg.Wait()
	return probes
}

func (m *DeviceSessionManager) probeSessionWorker(ctx context.Context, bs api.ActiveDeviceSessionItem) sessionWorkerProbe {
	if bs.WorkflowRunId == nil || *bs.WorkflowRunId == "" {
		return sessionWorkerProbe{}
	}
	workflowRunID := *bs.WorkflowRunId
	wsResp, wsErr := m.apiClient.GetWorkerWSURL(ctx, workflowRunID)
	if wsErr != nil || wsResp.WorkerWsUrl == nil || *wsResp.WorkerWsUrl == "" {
		return sessionWorkerProbe{}
	}
	probe := sessionWorkerProbe{workerBaseURL: wsURLToHTTP(*wsResp.WorkerWsUrl)}
	traceID := ""
	if bs.TraceId != nil {
		traceID = strings.TrimSpace(*bs.TraceId)
	}
	// Worker DNS is removed before the backend marks the session ended, so a
	// resolved URL does not prove the worker is alive.
	_, probe.healthErr = m.healthCheckSession(&DeviceSession{WorkerBaseURL: probe.workerBaseURL, WorkflowRunID: workflowRunID, TraceID: traceID})
	return probe
}

func (m *DeviceSessionManager) sessionOwnerAllowedLocked(userEmail *string, identity sessionCacheIdentity) bool {
	if strings.EqualFold(strings.TrimSpace(m.userEmail), stringValue(userEmail)) && strings.TrimSpace(m.userEmail) != "" {
		return true
	}
	if m.selected != nil && sessionCacheIdentitiesMatch(*m.selected, identity) {
		return true
	}
	for _, started := range m.startedHere {
		if sessionCacheIdentitiesMatch(started, identity) {
			return true
		}
	}
	for index, local := range m.sessions {
		if m.ownedSessions[index] && sessionCacheIdentitiesMatch(sessionCacheIdentityFor(local), identity) {
			return true
		}
	}
	return false
}

func (m *DeviceSessionManager) discardSessionLocked(index int) {
	if timer, ok := m.idleTimers[index]; ok {
		timer.Stop()
		delete(m.idleTimers, index)
	}
	delete(m.sessions, index)
	delete(m.screenAnchors, index)
	delete(m.ownedSessions, index)
	delete(m.idleTimerDisabled, index)
	if m.activeIndex == index {
		m.activeIndex = -1
	}
}

func (m *DeviceSessionManager) workerStartFailureError(ctx context.Context, sessionID string, waitErr error) error {
	reason := waitErr.Error()
	if sessionID != "" {
		detailCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if detail, err := m.apiClient.GetDeviceSessionByID(detailCtx, sessionID); err == nil && detail.FailureReason() != "" {
			reason = detail.FailureReason()
		}
	}
	reason = strings.Join(strings.Fields(analytics.SanitizeDiagnostic(reason)), " ")
	if len([]rune(reason)) > 256 {
		reason = string([]rune(reason)[:256]) + "..."
	}
	if sessionID == "" {
		return fmt.Errorf("device started but worker not ready: %s. %s", reason, m.nextStep(nextStepRetryStart))
	}
	return fmt.Errorf("device started but worker not ready for session %s: %s. %s", sessionID, reason, m.nextStep(nextStepRetryStart))
}

// AttachBySessionID attaches an accessible backend session by ID into the local session map and activates it.
func (m *DeviceSessionManager) AttachBySessionID(ctx context.Context, sessionID string) (int, *DeviceSession, error) {
	if m.apiClient == nil {
		return -1, nil, fmt.Errorf("no API client configured")
	}

	m.mu.Lock()
	knownIndex, known, knownFound, err := m.activateKnownSessionLocked(ctx, sessionID)
	m.mu.Unlock()
	if knownFound {
		return knownIndex, known, err
	}

	detail, err := m.readSessionDetailByID(ctx, sessionID)
	if err != nil {
		return -1, nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if knownIndex, known, knownFound, err := m.activateKnownSessionLocked(ctx, sessionID); knownFound {
		return knownIndex, known, err
	}
	session, err := m.unattachedSessionFromDetailLocked(sessionID, detail)
	if err != nil {
		return -1, nil, err
	}
	var runtimeFrame []byte
	var runtimeToken string
	if session.Platform == "web" {
		runtimeFrame, runtimeToken, err = m.readRuntimeReadyLocked(ctx, session)
		if err != nil {
			return -1, nil, err
		}
	}

	previousActiveIndex := m.activeIndex
	previousNextIndex := m.nextIndex
	idx := m.nextIndex
	m.nextIndex++
	session.Index = idx

	m.sessions[idx] = session
	m.activeIndex = idx
	m.resetIdleTimerForSessionLocked(idx, ctx)
	if err := m.persistSessionsWithMutation(sessionCacheMutation{
		addedSessions:   []*DeviceSession{session},
		selectedSession: session,
	}); err != nil {
		if timer, ok := m.idleTimers[idx]; ok {
			timer.Stop()
			delete(m.idleTimers, idx)
		}
		delete(m.sessions, idx)
		m.activeIndex = previousActiveIndex
		m.nextIndex = previousNextIndex
		return -1, nil, fmt.Errorf("could not save the attached session: %w", err)
	}
	idx = session.Index
	if session.Platform == "web" {
		m.screenAnchors[idx] = &screenAnchorState{ImageBytes: runtimeFrame, RuntimeScreenToken: runtimeToken, SessionID: session.SessionID}
	}

	return idx, session, nil
}

// activateKnownSessionLocked activates sessionID when it is already in the
// local map and reports whether it was found there. Caller must hold m.mu.
func (m *DeviceSessionManager) activateKnownSessionLocked(ctx context.Context, sessionID string) (int, *DeviceSession, bool, error) {
	for idx, s := range m.sessions {
		if s.SessionID == sessionID {
			var frame []byte
			var token string
			if s.Platform == "web" {
				var err error
				frame, token, err = m.readRuntimeReadyLocked(ctx, s)
				if err != nil {
					return -1, nil, true, err
				}
			}
			previousActiveIndex := m.activeIndex
			m.activeIndex = idx
			if err := m.persistSessionsWithMutation(sessionCacheMutation{selectedSession: s}); err != nil {
				m.activeIndex = previousActiveIndex
				return -1, nil, true, fmt.Errorf("could not save the attached session: %w", err)
			}
			if s.Platform == "web" {
				m.screenAnchors[s.Index] = &screenAnchorState{ImageBytes: frame, RuntimeScreenToken: token, SessionID: s.SessionID}
			}
			return idx, s, true, nil
		}
	}
	return -1, nil, false, nil
}

// ResolveSessionByID resolves a session ID into an unattached DeviceSession without reading or mutating local session state.
func (m *DeviceSessionManager) ResolveSessionByID(ctx context.Context, sessionID string) (*DeviceSession, error) {
	if m.apiClient == nil {
		return nil, fmt.Errorf("no API client configured")
	}
	detail, err := m.readSessionDetailByID(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	return m.unattachedSessionFromDetailLocked(sessionID, detail)
}

func (m *DeviceSessionManager) readSessionDetailByID(ctx context.Context, sessionID string) (*api.DeviceSessionDetail, error) {
	detail, err := m.apiClient.GetDeviceSessionByID(ctx, sessionID)
	for attempt := 0; err == nil && detail.ViewerLookupTimedOut && attempt < api.DefaultMaxRetries; attempt++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(readinessPollInterval(0)):
		}
		detail, err = m.apiClient.GetDeviceSessionByID(ctx, sessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("session not found or not accessible: %w", err)
	}
	return detail, nil
}

// unattachedSessionFromDetailLocked builds an unattached DeviceSession from a
// fetched session detail without any backend call or local-state mutation, so
// both ResolveSessionByID and AttachBySessionID can share it. Caller must hold
// m.mu.
func (m *DeviceSessionManager) unattachedSessionFromDetailLocked(sessionID string, detail *api.DeviceSessionDetail) (*DeviceSession, error) {
	shortID := shortPrefix(sessionID, 8)

	status := strings.ToLower(detail.Status)
	if status == "completed" || status == "failed" || status == "cancelled" || status == "timeout" {
		if detail.EndedAt == nil {
			return nil, analytics.WithFailureClass(fmt.Errorf("session %s is in terminal state: %s", shortID, detail.Status), analytics.FailureClassSessionEnded)
		}
		ended := endedSessionFromPrune(&DeviceSession{SessionID: sessionID}, detail, time.Now())
		return nil, analytics.WithFailureClass(fmt.Errorf("session %s is in terminal state: %s; it %s", shortID, detail.Status, ended.endedPhrase(time.Now())), analytics.FailureClassSessionEnded)
	}

	if detail.WorkflowRunID == nil || *detail.WorkflowRunID == "" {
		return nil, fmt.Errorf("session %s has no workflow run ID (may still be queued)", shortID)
	}
	traceID := ""
	if detail.TraceID != nil {
		traceID = strings.TrimSpace(*detail.TraceID)
	}

	platform := "unknown"
	if detail.Platform != nil {
		platform = *detail.Platform
	}
	if platform == "web" {
		if detail.ID != sessionID {
			return nil, fmt.Errorf("Web session response did not match the requested session")
		}
		if status != "running" || stringValue(detail.ViewerKind) != string(api.DeviceSessionDetailResponseViewerKindWhep) {
			return nil, fmt.Errorf("web session has not published ready viewer state")
		}
	}

	startedAt := time.Now()
	if detail.StartedAt != nil {
		if t, parseErr := time.Parse(time.RFC3339, *detail.StartedAt); parseErr == nil {
			startedAt = t
		}
	}

	appURL := config.GetAppURL(m.devMode)
	viewerURL := fmt.Sprintf("%s/sessions/%s", appURL, url.PathEscape(sessionID))

	session := &DeviceSession{
		Index:         UnattachedSessionIndex,
		SessionID:     sessionID,
		WorkflowRunID: *detail.WorkflowRunID,
		TraceID:       traceID,
		ViewerURL:     viewerURL,
		WhepURL:       detail.WhepURL,
		Platform:      platform,
		StartedAt:     startedAt,
		LastActivity:  time.Now(),
		IdleTimeout:   backendIdleTimeout(detail),
	}
	applyBackendScreenDimensions(session, detail.ScreenWidth, detail.ScreenHeight)
	applyBackendDeviceTarget(session, detail.DeviceModel, detail.OsVersion)
	applyBackendRuntimeInfo(session, detail)
	return session, nil
}

func (m *DeviceSessionManager) WorkDir() string {
	return m.workDir
}

func (m *DeviceSessionManager) APIClient() *api.Client {
	return m.apiClient
}

// SetOrgInfo seeds cached organization ID and user email on the manager.
func (m *DeviceSessionManager) SetOrgInfo(orgID, userEmail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.orgID = orgID
	m.userEmail = userEmail
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}
