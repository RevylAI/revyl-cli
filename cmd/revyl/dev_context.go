// Package main provides dev context management for named, worktree-local dev loops.
//
// A dev context owns local bootstrap state (provider, tunnel, rebuild cache)
// and is bound to exactly one runtime platform and one primary device session.
// Multiple agents or terminals may share one existing context.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/buildselection"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/privatefs"
	"github.com/revyl/cli/internal/ui"
)

// DevContext represents a named local dev loop in a worktree.
// Each context is bound to one runtime platform and one primary device session.
//
// Fields:
//   - Name: context identifier (e.g. "default", "ios-main")
//   - Platform: resolved runtime platform ("ios" or "android")
//   - Profile: selected canonical-config build profile
//   - PlatformKey: build.platforms key (e.g. "ios-dev")
//   - Provider: hot reload provider name (e.g. "expo", "react-native", "swift")
//   - SessionID: primary device session ID
//   - SessionIndex: local session index in the DeviceSessionManager
//   - SessionOwned: true if this context created the session (vs attached)
//   - ViewerURL: browser URL for the live device viewer
//   - TunnelURL: public URL of the hot-reload tunnel (empty for rebuild-only)
//   - DeepLinkURL: deep link URL for launching the dev client (empty for rebuild-only)
//   - Transport: public transport type ("relay")
//   - RelayID: backend relay identifier when transport=relay
//   - PID: process ID of the owning dev loop
//   - State: "running" or "stopped"
//   - Port: local dev server port
//   - CreatedAt: when the context was first created
//   - LastActivity: most recent activity timestamp
type DevContext struct {
	BranchID     string `json:"branch_id,omitempty"`
	BranchName   string `json:"branch_name,omitempty"`
	Name         string `json:"name"`
	Platform     string `json:"platform"`
	Profile      string `json:"profile,omitempty"`
	PlatformKey  string `json:"platform_key,omitempty"`
	Provider     string `json:"provider,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	SessionIndex int    `json:"session_index"`
	SessionOwned bool   `json:"session_owned"`
	// ComputerSessionID is the computer the session runs inside, empty for a
	// standalone device.
	ComputerSessionID string    `json:"computer_session_id,omitempty"`
	ViewerURL         string    `json:"viewer_url,omitempty"`
	TunnelURL         string    `json:"tunnel_url,omitempty"`
	DeepLinkURL       string    `json:"deep_link_url,omitempty"`
	Transport         string    `json:"transport,omitempty"`
	RelayID           string    `json:"relay_id,omitempty"`
	PID               int       `json:"pid"`
	StartedAtNano     int64     `json:"started_at_nano,omitempty"`
	State             string    `json:"state"`
	Port              int       `json:"port,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	LastActivity      time.Time `json:"last_activity"`
}

const (
	devContextsDir         = "dev-sessions"
	devContextMetaFile     = "context.json"
	devContextPIDFileName  = "dev.pid"
	devContextStatusFile   = "status.json"
	devContextManifestFile = "manifest.json"
	devContextCleanFile    = "clean-rebuild"
	devContextCurrentFile  = "_current"
	devActiveLoopsDir      = "_active"

	devContextStateRunning = "running"
	devContextStateStopped = "stopped"

	defaultDevContextName         = "default"
	maxAutoDevContextNameAttempts = 1000
)

// devCtxDir returns the directory for a named dev context.
//
// Params:
//   - repoRoot: worktree root containing .revyl/
//   - name: context name
//
// Returns:
//   - absolute path to the context directory
func devCtxDir(repoRoot, name string) string {
	return filepath.Join(repoRoot, ".revyl", devContextsDir, name)
}

// devCtxPIDPath returns the PID file path for a context.
func devCtxPIDPath(repoRoot, name string) privateRuntimePath {
	return privateRuntimePath{repoRoot, filepath.Join(".revyl", devContextsDir, name, devContextPIDFileName)}
}

// devCtxStatusPath returns the status file path for a context.
func devCtxStatusPath(repoRoot, name string) privateRuntimePath {
	return privateRuntimePath{repoRoot, filepath.Join(".revyl", devContextsDir, name, devContextStatusFile)}
}

// devCtxManifestPath returns the push manifest path for a context.
func devCtxManifestPath(repoRoot, name string) privateRuntimePath {
	return privateRuntimePath{repoRoot, filepath.Join(".revyl", devContextsDir, name, devContextManifestFile)}
}

// devCtxCleanRebuildPath returns the file that asks a context's next rebuild
// to install with fresh app data.
func devCtxCleanRebuildPath(repoRoot, name string) privateRuntimePath {
	return privateRuntimePath{repoRoot, filepath.Join(".revyl", devContextsDir, name, devContextCleanFile)}
}

// consumeDevCleanRebuildRequest reports whether 'revyl dev rebuild --clean'
// asked this dev-loop process for a rebuild with fresh app data. It removes the
// request either way, including one left for an earlier process, so no later
// rebuild inherits it.
func consumeDevCleanRebuildRequest(path privateRuntimePath, processStartedAtNano int64) bool {
	data, err := os.ReadFile(path.String())
	if err != nil {
		return false
	}
	_ = os.Remove(path.String())
	return strings.TrimSpace(string(data)) == strconv.FormatInt(processStartedAtNano, 10)
}

// loadDevContext reads a dev context from disk.
//
// Params:
//   - repoRoot: worktree root
//   - name: context name
//
// Returns:
//   - *DevContext: loaded context, or nil on error
//   - error: if the file cannot be read or parsed
func loadDevContext(repoRoot, name string) (*DevContext, error) {
	if err := validateDevContextName(name); err != nil {
		return nil, err
	}
	path := privateRuntimePath{repoRoot, filepath.Join(".revyl", devContextsDir, name, devContextMetaFile)}
	data, err := readManagedRuntimeFile(path)
	if err != nil {
		return nil, err
	}
	var ctx DevContext
	if err := json.Unmarshal(data, &ctx); err != nil {
		return nil, fmt.Errorf("failed to parse context %s: %w", name, err)
	}
	return &ctx, nil
}

// saveDevContext persists a dev context to disk atomically.
//
// Params:
//   - repoRoot: worktree root
//   - ctx: context to persist
//
// Returns:
//   - error: if the directory cannot be created or the file cannot be written
func saveDevContext(repoRoot string, ctx *DevContext) error {
	if err := validateDevContextName(ctx.Name); err != nil {
		return err
	}
	sessionsRoot, err := privatefs.CreateDirectory(repoRoot, filepath.Join(".revyl", devContextsDir))
	if err != nil {
		return err
	}
	defer func() { _ = sessionsRoot.Close() }()
	contextRoot, err := privatefs.CreateDirectoryInRoot(sessionsRoot, ctx.Name)
	if err != nil {
		return err
	}
	defer func() { _ = contextRoot.Close() }()
	data, err := json.MarshalIndent(ctx, "", "  ")
	if err != nil {
		return err
	}
	return writeDevStatusFileInRoot(contextRoot, devContextMetaFile, data)
}

// listDevContexts returns all dev contexts in the worktree, sorted by name.
// Updates liveness state based on PID checks.
//
// Params:
//   - repoRoot: worktree root
//
// Returns:
//   - []*DevContext: sorted list of contexts (empty slice if none)
//   - error: if the directory cannot be read (os.IsNotExist returns nil, nil)
func listDevContexts(repoRoot string) ([]*DevContext, error) {
	root, err := privatefs.OpenDirectory(repoRoot, filepath.Join(".revyl", devContextsDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = root.Close() }()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var contexts []*DevContext
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), "_") {
			continue
		}
		ctx, loadErr := loadDevContext(repoRoot, entry.Name())
		if loadErr != nil {
			continue
		}
		pidPath := devCtxPIDPath(repoRoot, ctx.Name)
		if running, _ := isDevCtxProcessAlive(ctx.PID, ctx.StartedAtNano, pidPath); !running {
			ctx.State = devContextStateStopped
		}
		contexts = append(contexts, ctx)
	}
	sort.Slice(contexts, func(i, j int) bool {
		return contexts[i].Name < contexts[j].Name
	})
	return contexts, nil
}

// findLiveDevContexts returns the names of currently running dev contexts.
// Used to warn users when they start a test without --context while a dev
// loop is already active.
//
// Parameters:
//   - repoRoot: The project root directory
//
// Returns:
//   - []string: Names of contexts in "running" state, or nil on any error
func findLiveDevContexts(repoRoot string) []string {
	contexts, err := listDevContexts(repoRoot)
	if err != nil {
		return nil
	}
	var live []string
	for _, ctx := range contexts {
		if ctx.State == devContextStateRunning {
			live = append(live, ctx.Name)
		}
	}
	return live
}

// validateDevContextName rejects context names that could escape the
// dev-sessions directory via path traversal or contain problematic chars.
//
// Params:
//   - name: context name to validate
//
// Returns:
//   - error: if the name is empty, contains path separators, or has ".."
func validateDevContextName(name string) error {
	if name == "" {
		return fmt.Errorf("context name cannot be empty")
	}
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return fmt.Errorf("context name %q contains invalid characters", name)
	}
	return nil
}

// resolveDevContextName resolves the target context name using the resolution rules:
//  1. If explicitContext is non-empty, use it.
//  2. Else if a current-context marker exists, use that.
//  3. Else if exactly one context exists, use it.
//  4. Else if no contexts exist, use "default".
//  5. Else fail with an ambiguity error.
//
// The resolved name is validated against path traversal before returning.
//
// Params:
//   - repoRoot: worktree root
//   - explicitContext: value from --context flag (may be empty)
//
// Returns:
//   - string: resolved context name
//   - error: if resolution is ambiguous or the name is invalid
func resolveDevContextName(repoRoot, explicitContext string) (string, error) {
	var resolved string
	if explicitContext != "" {
		resolved = explicitContext
	} else if current, err := readCurrentDevContext(repoRoot); err == nil && current != "" {
		resolved = current
	} else {
		contexts, err := listDevContexts(repoRoot)
		if err != nil || len(contexts) == 0 {
			resolved = defaultDevContextName
		} else if len(contexts) == 1 {
			resolved = contexts[0].Name
		} else {
			return "", fmt.Errorf("multiple dev contexts exist in this worktree; run 'revyl dev list', then 'revyl dev use <context>' or pass '--context <context>'")
		}
	}
	if err := validateDevContextName(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

// resolveDevStartContextName resolves a context for starting a new dev loop.
// Unlike resolveDevContextName, it may auto-select a new context for implicit
// starts when the current/default context is busy or bound to another platform.
func resolveDevStartContextName(repoRoot, explicitContext, requestedPlatform string) (string, error) {
	explicitContext = strings.TrimSpace(explicitContext)
	requestedPlatform = strings.TrimSpace(requestedPlatform)
	if explicitContext != "" {
		if err := validateDevContextName(explicitContext); err != nil {
			return "", err
		}
		existing, _ := loadDevContext(repoRoot, explicitContext)
		if existing != nil && existing.Platform != "" && requestedPlatform != "" && existing.Platform != requestedPlatform {
			return "", fmt.Errorf(
				"context '%s' is configured for %s, but --platform %s was requested",
				explicitContext, existing.Platform, requestedPlatform,
			)
		}
		return explicitContext, nil
	}

	contexts, err := listDevContexts(repoRoot)
	if err != nil {
		contexts = nil
	}

	candidate := ""
	if current, currentErr := readCurrentDevContext(repoRoot); currentErr == nil && current != "" {
		if currentCtx, _ := loadDevContext(repoRoot, current); currentCtx != nil {
			candidate = current
		}
	}
	if candidate == "" && len(contexts) == 0 {
		candidate = defaultDevContextName
	} else if candidate == "" && len(contexts) == 1 {
		candidate = contexts[0].Name
	} else if candidate == "" {
		if reusable := findReusableDevStartContext(repoRoot, contexts, requestedPlatform); reusable != nil {
			ui.PrintInfo("Using existing %s dev context '%s'.", requestedPlatform, reusable.Name)
			return reusable.Name, nil
		}
		name := suggestAutoDevContextName(repoRoot, requestedPlatform)
		ui.PrintInfo("Multiple dev contexts exist; starting new context '%s'.", name)
		return name, nil
	}

	if err := validateDevContextName(candidate); err != nil {
		return "", err
	}

	existing, _ := loadDevContext(repoRoot, candidate)
	if existing == nil {
		return candidate, nil
	}
	if isDevContextRunning(repoRoot, existing) {
		name := suggestAutoDevContextName(repoRoot, requestedPlatform)
		ui.PrintInfo("Context '%s' is already running; starting new context '%s'.", candidate, name)
		return name, nil
	}
	if existing.Platform != "" && requestedPlatform != "" && existing.Platform != requestedPlatform {
		if reusable := findReusableDevStartContext(repoRoot, contexts, requestedPlatform); reusable != nil {
			ui.PrintInfo("Context '%s' is for %s; using '%s' for %s.", candidate, existing.Platform, reusable.Name, requestedPlatform)
			return reusable.Name, nil
		}
		name := suggestAutoDevContextName(repoRoot, requestedPlatform)
		ui.PrintInfo("Context '%s' is for %s; starting new context '%s' for %s.", candidate, existing.Platform, name, requestedPlatform)
		return name, nil
	}
	return candidate, nil
}

func findReusableDevStartContext(repoRoot string, contexts []*DevContext, requestedPlatform string) *DevContext {
	if requestedPlatform == "" {
		return nil
	}
	for _, ctx := range contexts {
		if ctx == nil || ctx.Platform != requestedPlatform {
			continue
		}
		if isDevContextRunning(repoRoot, ctx) {
			continue
		}
		return ctx
	}
	return nil
}

func isDevContextRunning(repoRoot string, ctx *DevContext) bool {
	if ctx == nil {
		return false
	}
	running, _ := isDevCtxProcessAlive(ctx.PID, ctx.StartedAtNano, devCtxPIDPath(repoRoot, ctx.Name))
	return running
}

func printIfDevStartContextAlreadyRunning(repoRoot, ctxName string, invocation projectDevInvocation, computerSessionID string) (bool, error) {
	existing, _ := loadDevContext(repoRoot, ctxName)
	if !isDevContextRunning(repoRoot, existing) {
		return false, nil
	}
	if !strings.EqualFold(existing.ComputerSessionID, computerSessionID) {
		return false, fmt.Errorf("dev context %q is running with its device placed elsewhere (computer or standalone); stop that context or choose another --context", ctxName)
	}
	if existing.BranchID == "" && devSelectionIsAppDefault(invocation) {
		ui.PrintWarning("Dev context %q was started without a recorded branch; showing its existing session", ctxName)
	} else if existing.BranchID != invocation.BranchID || invocation.branchAwaitsFirstUpload() {
		return false, fmt.Errorf("dev context %q is running on a different or unrecorded branch; stop that context or choose another --context", ctxName)
	}
	if err := devSessionProfile.refusePickForRunningSession(repoRoot, existing.SessionID); err != nil {
		return false, err
	}
	printDevContextAlreadyRunning(existing)
	warnDevTunnelPortsNotApplied()
	return true, nil
}

func devActiveLoopPath(repoRoot string, pid int) privateRuntimePath {
	return privateRuntimePath{repoRoot, filepath.Join(".revyl", devContextsDir, devActiveLoopsDir, strconv.Itoa(pid))}
}

// claimDevLoop records this process as a dev loop in the project from the
// start of startup, before its context is visible, and then refuses an
// implicit start while any other loop runs or holds a claim. Each start writes
// its claim before it checks, so of two overlapping starts at least one sees
// the other; at worst both refuse, never both proceed. It returns the release;
// --context skips the refusal to start a second loop on purpose.
func claimDevLoop(repoRoot, explicitContext string) (func(), error) {
	path := devActiveLoopPath(repoRoot, os.Getpid())
	if err := writeManagedRuntimeFile(path, nil); err != nil {
		return nil, fmt.Errorf("failed to record the dev loop for this project: %w", err)
	}
	release := func() { _ = removeManagedRuntimeFile(path) }
	if strings.TrimSpace(explicitContext) != "" {
		return release, nil
	}
	if err := refuseConcurrentDevLoop(repoRoot); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// findOtherDevLoop returns another live dev loop in the project: a running
// context or a live claim. A detached child ignores the parent that spawned
// it. contextName is empty for a loop that is still starting.
func findOtherDevLoop(repoRoot string) (contextName string, pid int, found bool) {
	ownPID := os.Getpid()
	spawningParentPID := 0
	if isDetachedDevChild() {
		spawningParentPID = os.Getppid()
	}
	contexts, _ := listDevContexts(repoRoot)
	for _, ctx := range contexts {
		if ctx.State == devContextStateRunning && ctx.PID != ownPID && ctx.PID != spawningParentPID {
			return ctx.Name, ctx.PID, true
		}
	}
	root, err := privatefs.OpenDirectory(repoRoot, filepath.Join(".revyl", devContextsDir, devActiveLoopsDir))
	if err != nil {
		return "", 0, false
	}
	defer func() { _ = root.Close() }()
	entries, _ := fs.ReadDir(root.FS(), ".")
	for _, entry := range entries {
		loopPID, parseErr := strconv.Atoi(entry.Name())
		if parseErr != nil || loopPID == ownPID || loopPID == spawningParentPID {
			continue
		}
		if isProcessAlive(loopPID) {
			return "", loopPID, true
		}
		_ = root.Remove(entry.Name())
	}
	return "", 0, false
}

func refuseConcurrentDevLoop(repoRoot string) error {
	contextName, pid, found := findOtherDevLoop(repoRoot)
	if !found {
		return nil
	}
	if contextName == "" {
		return analytics.WithFailureClass(fmt.Errorf(
			"another dev loop (PID %d) is starting in this project; wait for it and use 'revyl dev list', or pass --context <name> to start a second loop on purpose",
			pid,
		), analytics.FailureClassUsage)
	}
	return analytics.WithFailureClass(fmt.Errorf(
		"a dev loop is already running in this project (context '%s', PID %d); reuse it, stop it with 'revyl dev stop %s', or pass --context <name> to start a second loop on purpose",
		contextName, pid, contextName,
	), analytics.FailureClassUsage)
}

func suggestAutoDevContextName(repoRoot, platform string) string {
	base := autoDevContextBaseName(repoRoot, platform)
	for i, candidate := 1, base; i <= maxAutoDevContextNameAttempts; i++ {
		if i > 1 {
			candidate = fmt.Sprintf("%s-%d", base, i)
		}
		if _, err := loadDevContext(repoRoot, candidate); err != nil {
			return candidate
		}
	}
	return fmt.Sprintf("%s-%d", base, time.Now().UnixNano())
}

func autoDevContextBaseName(repoRoot, platform string) string {
	platform = slugDevContextPart(platform)
	branch := slugDevContextPart(buildselection.CurrentBranch(repoRoot))
	switch {
	case branch != "" && platform != "":
		return branch + "-" + platform
	case platform != "":
		return platform
	case branch != "":
		return branch
	default:
		return defaultDevContextName
	}
}

func slugDevContextPart(value string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" || value == "head" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(value))
	lastDash := false
	for _, r := range value {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlphaNum {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash {
			b.WriteRune('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 48 {
		slug = strings.Trim(slug[:48], "-")
	}
	return slug
}

// readCurrentDevContext reads the current-context marker file.
func readCurrentDevContext(repoRoot string) (string, error) {
	path := privateRuntimePath{repoRoot, filepath.Join(".revyl", devContextsDir, devContextCurrentFile)}
	data, err := readManagedRuntimeFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// setCurrentDevContext writes the current-context marker file.
//
// Params:
//   - repoRoot: worktree root
//   - name: context name to mark as current
//
// Returns:
//   - error: if the marker cannot be written
func setCurrentDevContext(repoRoot, name string) error {
	if err := validateDevContextName(name); err != nil {
		return err
	}
	path := privateRuntimePath{repoRoot, filepath.Join(".revyl", devContextsDir, devContextCurrentFile)}
	return writeManagedRuntimeFile(path, []byte(name+"\n"))
}

// isDevCtxProcessAlive checks if a PID belongs to the dev loop that wrote it.
// Guards against PID reuse by comparing the start-time nonce stored in the
// PID file against the value in the DevContext.
//
// Params:
//   - pid: process ID from context.json
//   - startedAtNano: nonce from context.json (0 means legacy, skip nonce check)
//   - pidFilePath: path to the PID file for nonce comparison
//
// Returns:
//   - bool: true if the process is alive AND the nonce matches
//   - error: from os.FindProcess or Signal
func isDevCtxProcessAlive(pid int, startedAtNano int64, pidFilePath privateRuntimePath) (bool, error) {
	if pid <= 0 {
		return false, nil
	}
	if !isProcessAlive(pid) {
		return false, nil
	}
	if startedAtNano == 0 {
		return true, nil
	}
	_, fileNonce := readDevCtxPIDFile(pidFilePath)
	if fileNonce == 0 {
		return true, nil
	}
	return fileNonce == startedAtNano, nil
}

// writeDevCtxPIDFile writes a PID file with a start-time nonce.
// Format: "<pid> <unix_nano_nonce>\n"
func writeDevCtxPIDFile(path privateRuntimePath, pid int, nonce int64) error {
	root, err := path.openOrCreateDirectory(true)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return writeDevCtxPIDFileInRoot(root, filepath.Base(path.relativePath), pid, nonce)
}

func writeDevCtxPIDFileInRoot(root *os.Root, name string, pid int, nonce int64) error {
	file, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return writeAndClosePrivateFile(file, []byte(fmt.Sprintf("%d %d", pid, nonce)))
}

// readDevCtxPIDFile reads a PID file, returning the PID and optional nonce.
// Backward-compatible with old single-PID format.
func readDevCtxPIDFile(path privateRuntimePath) (pid int, nonce int64) {
	data, err := readManagedRuntimeFile(path)
	if err != nil {
		return 0, 0
	}
	parts := strings.Fields(strings.TrimSpace(string(data)))
	if len(parts) == 0 {
		return 0, 0
	}
	pid, _ = strconv.Atoi(parts[0])
	if len(parts) >= 2 {
		nonce, _ = strconv.ParseInt(parts[1], 10, 64)
	}
	return pid, nonce
}

// resolveSessionIndexByID re-resolves a session index from a session ID
// using the DeviceSessionManager. Session indices can shift between CLI
// invocations as SyncSessions reassigns them, so the saved SessionIndex
// in DevContext may be stale.
//
// Params:
//   - mgr: device session manager (already synced)
//   - sessionID: the durable session identifier
//
// Returns:
//   - int: current session index, or -1 if the session cannot be found
func resolveSessionIndexByID(mgr *devicesession.DeviceSessionManager, sessionID string) int {
	if sessionID == "" || mgr == nil {
		return -1
	}
	sessions := mgr.ListSessions()
	for _, s := range sessions {
		if s.SessionID == sessionID {
			return s.Index
		}
	}
	return -1
}

// SessionReuseResult holds the outcome of trying to reuse a saved device
// session from a DevContext.
//
// Fields:
//   - Session: the resolved live device session
//   - SessionOwned: whether the context owns (created) this session
type SessionReuseResult struct {
	Session      *devicesession.DeviceSession
	SessionOwned bool
}

// tryReuseDevContextSession checks whether a saved DevContext has a live,
// reusable device session. First tries the local session manager, then
// falls back to re-attaching via the backend API. Returns nil when the
// caller should provision a new session instead.
//
// Params:
//   - ctx: context for backend API calls
//   - mgr: device session manager (already synced)
//   - saved: the DevContext loaded from disk (must not be nil)
//   - requestedPlatform: the platform the caller resolved ("ios" or "android")
//
// Returns:
//   - *SessionReuseResult: non-nil if a live session was resolved
func tryReuseDevContextSession(
	ctx context.Context,
	mgr *devicesession.DeviceSessionManager,
	saved *DevContext,
	requestedPlatform string,
	requestedComputerSessionID string,
) *SessionReuseResult {
	if saved == nil || saved.SessionID == "" {
		return nil
	}
	if !strings.EqualFold(saved.ComputerSessionID, requestedComputerSessionID) {
		ui.PrintDebug("saved session computer %q != requested %q; skipping reuse", saved.ComputerSessionID, requestedComputerSessionID)
		return nil
	}
	if saved.Platform != "" && saved.Platform != requestedPlatform {
		ui.PrintDebug("saved session platform %s != requested %s; skipping reuse", saved.Platform, requestedPlatform)
		return nil
	}

	if mgr == nil {
		return nil
	}

	idx := resolveSessionIndexByID(mgr, saved.SessionID)
	if idx >= 0 {
		session := mgr.GetSession(idx)
		if session != nil {
			checkCtx, checkCancel := context.WithTimeout(ctx, 5*time.Second)
			alive, reason := mgr.CheckSessionAlive(checkCtx, session)
			checkCancel()
			if alive {
				ui.PrintInfo("Reusing attached device session %s", truncatePrefix(saved.SessionID, 8))
				return &SessionReuseResult{
					Session:      session,
					SessionOwned: saved.SessionOwned,
				}
			}
			ui.PrintDim("Attached session %s is no longer alive (%s); provisioning new session", truncatePrefix(saved.SessionID, 8), reason)
			return nil
		}
	}

	_, session, err := mgr.AttachBySessionID(ctx, saved.SessionID)
	if err != nil {
		ui.PrintDebug("could not re-attach session %s: %v; provisioning new session", truncatePrefix(saved.SessionID, 8), err)
		return nil
	}

	ui.PrintInfo("Re-attached device session %s", truncatePrefix(saved.SessionID, 8))
	return &SessionReuseResult{
		Session:      session,
		SessionOwned: saved.SessionOwned,
	}
}

// loadDevContextTunnel checks whether a named dev context has a running dev
// loop with an active hot-reload tunnel. Returns the tunnel and deep-link URLs
// only when the owning process is still alive and the URLs are populated.
//
// Params:
//   - repoRoot: worktree root
//   - ctxName: context name
//
// Returns:
//   - tunnelURL: the public tunnel URL (empty when ok is false)
//   - deepLinkURL: the deep link URL (empty when ok is false)
//   - ok: true only if the dev loop is running and has an active tunnel
func loadDevContextTunnel(repoRoot, ctxName string) (tunnelURL, deepLinkURL string, ok bool) {
	ctx, err := loadDevContext(repoRoot, ctxName)
	if err != nil || ctx == nil {
		return "", "", false
	}
	if ctx.TunnelURL == "" || ctx.DeepLinkURL == "" {
		return "", "", false
	}
	pidPath := devCtxPIDPath(repoRoot, ctxName)
	alive, _ := isDevCtxProcessAlive(ctx.PID, ctx.StartedAtNano, pidPath)
	if !alive {
		return "", "", false
	}
	return ctx.TunnelURL, ctx.DeepLinkURL, true
}

// forceCleanupDevContext performs best-effort local filesystem cleanup when
// a dev loop is force-killed (e.g. double Ctrl+C → os.Exit). It removes the
// PID file and marks the context as stopped so the next invocation does not
// see stale "running" state. No network calls are made.
//
// Params:
//   - repoRoot: worktree root
//   - ctxName: context name
func forceCleanupDevContext(repoRoot, ctxName string) {
	_ = removeManagedRuntimeFile(devCtxPIDPath(repoRoot, ctxName))
	if ctx, err := loadDevContext(repoRoot, ctxName); err == nil {
		ctx.State = devContextStateStopped
		ctx.PID = 0
		ctx.TunnelURL = ""
		ctx.DeepLinkURL = ""
		_ = saveDevContext(repoRoot, ctx)
	}
}

// getDevContextFlag reads the --context flag from a cobra command.
// Falls back to empty string if not set.
func getDevContextFlag(cmd *cobra.Command) string {
	val, _ := cmd.Flags().GetString("context")
	return strings.TrimSpace(val)
}

// resolveDevCwd resolves the working directory to the nearest canonical
// project root while preserving genuinely standalone context operations.
func resolveDevCwd() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get current directory: %w", err)
	}
	project, err := resolveOptionalProjectContext(cwd)
	if err != nil {
		return "", err
	}
	if project != nil {
		return project.ProjectRoot, nil
	}
	return cwd, nil
}

// ---------------------------------------------------------------------------
// Dev context subcommands
// ---------------------------------------------------------------------------

var devAttachCmd = &cobra.Command{
	Use:   "attach <session-id|index|active>",
	Short: "Attach a device session to a dev context",
	Long: `Bind an existing device session to a dev context.

Records the session as the primary device for the named context so that
subsequent 'revyl dev --context <name>' reuses it instead of provisioning
a new device session. The session must already be running.

This command does not start the local dev bootstrap (hot reload, tunnel,
rebuild cache) -- run 'revyl dev --context <name>' after attaching to
start the loop on the attached session.

When the dev loop exits, attached sessions are left running (they are
not owned by the context). Use 'revyl device stop' or the viewer to
end the session, or 'revyl dev stop' to detach it from the context.

If no --context is specified, uses the default context resolution rules.
If the target context does not exist, it is created using the session's
platform.

Examples:
  revyl dev attach active
  revyl dev attach 0
  revyl dev attach e2b927a6
  revyl dev attach active --context checkout`,
	Args: cobra.ExactArgs(1),
	RunE: runDevAttach,
}

var devListCmd = &cobra.Command{
	Use:   "list",
	Short: "List dev contexts in the current worktree",
	Long: `Show all dev contexts with their platform, state, session, and viewer URL.

Examples:
  revyl dev list`,
	RunE: runDevList,
}

var devContextUseCmd = &cobra.Command{
	Use:   "use <context>",
	Short: "Set the current dev context",
	Long: `Mark a context as current so status, rebuild, and stop
target it by default.

If the context has a primary device session, also makes that session
the active revyl device session.

Examples:
  revyl dev use ios-main
  revyl dev use default`,
	Args: cobra.ExactArgs(1),
	RunE: runDevContextUse,
}

var devStopCmd = &cobra.Command{
	Use:   "stop [context]",
	Short: "Stop a dev context",
	Long: `Stop the local dev loop for the specified context.

If the context created its device session, that session is stopped too.
If the context attached to an existing session, only the local dev
bootstrap is stopped and the device session is left running.

Without a context name, it stops the current context, unless more than one
context has a running loop or its own device session; then it lists them
and stops nothing. When exactly one context is live and the current context
is a loop that has already exited, it stops the live one and says so.

With --all, stops every context in the current worktree.

Examples:
  revyl dev stop
  revyl dev stop ios-main
  revyl dev stop --all`,
	RunE: runDevStop,
}

var devStopAll bool

func runDevAttach(cmd *cobra.Command, args []string) error {
	effectiveDirectory, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current directory: %w", err)
	}
	project, err := resolveOptionalProjectContext(effectiveDirectory)
	if err != nil {
		return err
	}
	cwd, err := resolveDevCwd()
	if err != nil {
		return err
	}

	contextName, err := resolveDevContextName(cwd, getDevContextFlag(cmd))
	if err != nil {
		return err
	}

	existing, _ := loadDevContext(cwd, contextName)
	if existing != nil {
		pidPath := devCtxPIDPath(cwd, contextName)
		if running, _ := isDevCtxProcessAlive(existing.PID, existing.StartedAtNano, pidPath); running {
			return fmt.Errorf(
				"context '%s' already has a running dev loop (PID %d);\n"+
					"use a different --context name or run 'revyl dev stop %s' first",
				contextName, existing.PID, contextName,
			)
		}
		if existing.SessionID != "" {
			return fmt.Errorf(
				"context '%s' already has a primary device session (%s);\n"+
					"create a new context or run 'revyl dev stop %s' first",
				contextName, existing.SessionID, contextName,
			)
		}
	}

	mgr, err := getDeviceSessionMgr(cmd)
	if err != nil {
		return err
	}

	target := strings.TrimSpace(args[0])
	var session *devicesession.DeviceSession
	var sessionIdx int

	switch {
	case target == "active":
		session, err = mgr.ResolveSession(-1)
		if err != nil {
			return fmt.Errorf("no active device session to attach: %w", err)
		}
		sessionIdx = session.Index
	default:
		if idx, parseErr := strconv.Atoi(target); parseErr == nil {
			session = mgr.GetSession(idx)
			if session == nil {
				return fmt.Errorf("no device session at index %d", idx)
			}
			sessionIdx = idx
		} else {
			sessionIdx, session, err = mgr.AttachBySessionID(cmd.Context(), target)
			if err != nil {
				return fmt.Errorf("failed to attach to session %s: %w", target, err)
			}
		}
	}

	if existing != nil && existing.Platform != "" && existing.Platform != session.Platform {
		return fmt.Errorf(
			"device session platform %s does not match context '%s' (%s)",
			session.Platform, contextName, existing.Platform,
		)
	}

	now := time.Now()
	ctx := &DevContext{
		Name:         contextName,
		Platform:     session.Platform,
		SessionID:    session.SessionID,
		SessionIndex: sessionIdx,
		SessionOwned: false,
		ViewerURL:    session.ViewerURL,
		PID:          0,
		State:        devContextStateStopped,
		CreatedAt:    now,
		LastActivity: now,
	}

	if project != nil {
		selection, selectionErr := config.ResolveProfilePlatform(*project.Aggregate, "", session.Platform, true)
		if selectionErr != nil {
			return selectionErr
		}
		if selection.Resolved != nil {
			configuration, ok := buildablePlatformConfiguration(
				*project.Aggregate,
				selection.Resolved.Profile,
				selection.Resolved.Platform,
			)
			if ok {
				ctx.Profile = selection.Resolved.Profile
				ctx.PlatformKey = selection.Resolved.Platform
				ctx.Provider = devContextProvider(configuration.Recipe.Framework)
			}
		}
	}
	if err := saveDevContext(cwd, ctx); err != nil {
		return fmt.Errorf("failed to save context: %w", err)
	}
	if err := setCurrentDevContext(cwd, contextName); err != nil {
		ui.PrintDebug("failed to set current context: %v", err)
	}
	if err := mgr.SetActive(sessionIdx); err != nil {
		ui.PrintDebug("failed to set active session: %v", err)
	}

	ui.PrintSuccess("Attached session %s to dev context '%s' (%s)", session.SessionID, contextName, session.Platform)
	if session.ViewerURL != "" {
		ui.PrintLink("Viewer", session.ViewerURL)
	}
	ui.Println()
	ui.PrintInfo("Start the dev loop on this session:")
	ui.PrintDim("  revyl dev --context %s", contextName)
	ui.Println()
	ui.PrintInfo("Or interact directly:")
	ui.PrintDim("  revyl device screenshot")
	ui.PrintDim("  revyl device tap --target \"Login button\"")

	return nil
}

func runDevList(cmd *cobra.Command, _ []string) error {
	cwd, err := resolveDevCwd()
	if err != nil {
		return err
	}

	contexts, err := listDevContexts(cwd)
	if err != nil {
		return err
	}

	jsonOutput, _ := cmd.Flags().GetBool("json")

	if len(contexts) == 0 {
		if jsonOutput {
			fmt.Println("[]")
		} else {
			ui.PrintDim("No dev contexts yet.")
			ui.PrintDim("  Start with: revyl dev")
		}
		return nil
	}

	current, _ := readCurrentDevContext(cwd)

	if jsonOutput {
		type devListEntry struct {
			*DevContext
			BuildProfile string `json:"build_profile,omitempty"`
		}
		entries := make([]devListEntry, 0, len(contexts))
		for _, ctx := range contexts {
			entries = append(entries, devListEntry{DevContext: ctx, BuildProfile: ctx.Profile})
		}
		out, _ := json.MarshalIndent(entries, "", "  ")
		fmt.Println(string(out))
		return nil
	}

	fmt.Printf("  %-3s %-16s %-16s %-10s %-10s %-8s %s\n", "", "CONTEXT", "PROFILE", "PLATFORM", "STATE", "SESSION", "VIEWER")
	for _, ctx := range contexts {
		marker := "  "
		if ctx.Name == current {
			marker = "* "
		}
		sessionShort := ""
		if ctx.SessionID != "" && len(ctx.SessionID) >= 8 {
			sessionShort = ctx.SessionID[:8]
		} else {
			sessionShort = ctx.SessionID
		}
		ownership := ""
		if !ctx.SessionOwned && ctx.SessionID != "" {
			ownership = " (attached)"
		}
		fmt.Printf("%s %-16s %-16s %-10s %-10s %-8s %s%s\n",
			marker, ui.CleanTerminalCell(ctx.Name), ui.CleanTerminalCell(ctx.Profile), ui.CleanTerminalCell(ctx.Platform), ui.CleanTerminalCell(ctx.State), ui.CleanTerminalCell(sessionShort), ui.CleanTerminalCell(ctx.ViewerURL), ownership)
	}
	ui.Println()
	ui.PrintDim("* current context. Switch with: revyl dev use <context>")
	ui.PrintDim("Starting another loop in this worktree? Run revyl dev; Revyl will pick a safe name if needed.")
	return nil
}

func runDevContextUse(cmd *cobra.Command, args []string) error {
	cwd, err := resolveDevCwd()
	if err != nil {
		return err
	}

	name := strings.TrimSpace(args[0])
	if err := validateDevContextName(name); err != nil {
		return err
	}
	ctx, loadErr := loadDevContext(cwd, name)
	if loadErr != nil {
		return fmt.Errorf("context '%s' not found; run 'revyl dev list' to see available contexts", name)
	}

	if err := setCurrentDevContext(cwd, name); err != nil {
		return fmt.Errorf("failed to set current context: %w", err)
	}

	if ctx.SessionID != "" {
		mgr, mgrErr := getDeviceSessionMgr(cmd)
		if mgrErr == nil {
			idx := resolveSessionIndexByID(mgr, ctx.SessionID)
			if idx >= 0 {
				if setErr := mgr.SetActive(idx); setErr != nil {
					ui.PrintDebug("could not set active device session: %v", setErr)
				}
			} else {
				ui.PrintDebug("session %s no longer active; skipping SetActive", ctx.SessionID)
			}
		}
	}

	ui.PrintSuccess("Switched to dev context '%s' (%s)", name, ctx.Platform)
	if running, _ := isDevCtxProcessAlive(ctx.PID, ctx.StartedAtNano, devCtxPIDPath(cwd, name)); running {
		ui.PrintDim("  Dev loop running (PID %d)", ctx.PID)
	} else {
		ui.PrintDim("  Dev loop not running; start with: revyl dev --context %s", name)
	}
	return nil
}

func runDevStop(cmd *cobra.Command, args []string) error {
	cwd, err := resolveDevCwd()
	if err != nil {
		return err
	}

	if devStopAll {
		return stopAllDevContexts(cmd, cwd)
	}

	var contextName string
	if len(args) > 0 {
		contextName = strings.TrimSpace(args[0])
		if err := validateDevContextName(contextName); err != nil {
			return err
		}
	} else {
		explicitContext := getDevContextFlag(cmd)
		var onlyLive *DevContext
		if explicitContext == "" {
			if onlyLive, err = soleLiveDevContextForUntargetedStop(cmd, cwd); err != nil {
				return err
			}
		}
		contextName, err = resolveDevContextName(cwd, explicitContext)
		if err != nil {
			return err
		}
		// The current-context pointer follows the latest loop start and is not
		// cleared when that loop is killed, so it can name a dead context while
		// another one is still running. Only a current context whose metadata
		// was read (or that is gone) is known not to be live; an unreadable one
		// still fails below.
		if onlyLive != nil && contextName != onlyLive.Name {
			current, loadErr := loadDevContext(cwd, contextName)
			_, statErr := os.Stat(devCtxDir(cwd, contextName))
			if current != nil || (errors.Is(loadErr, fs.ErrNotExist) && errors.Is(statErr, fs.ErrNotExist)) {
				ui.PrintInfo("Using dev context '%s' (the only live context in this worktree; the current context '%s' is not running). Pass a context name to choose another.", onlyLive.Name, contextName)
				recordAppliedDefault(cmd, appliedDefault{Flag: "context", Value: onlyLive.Name, Reason: "only_live_context"})
				contextName = onlyLive.Name
			}
		}
	}

	return stopOneDevContext(cmd, cwd, contextName)
}

// liveDevContext is a context whose stop would end a running loop or a device
// session the context started.
type liveDevContext struct {
	ctx     *DevContext
	running bool
}

// dropContextsWithEndedSessions removes contexts that are live only because
// they still record a device session Revyl no longer lists, which happens when
// a loop was killed before it could clean up. Without a confirmed session list
// every entry is kept, so an unknown session is never treated as ended.
func dropContextsWithEndedSessions(cmd *cobra.Command, live []liveDevContext) []liveDevContext {
	mgr, err := getDeviceSessionMgr(cmd)
	if err != nil || !mgr.InventoryConfirmed() {
		return live
	}
	liveIDs := make(map[string]bool)
	for _, session := range mgr.ListSessions() {
		liveIDs[session.SessionID] = true
	}
	for _, id := range mgr.UnreachableSessionIDs() {
		liveIDs[id] = true
	}
	kept := make([]liveDevContext, 0, len(live))
	for _, entry := range live {
		if entry.running || liveIDs[entry.ctx.SessionID] {
			kept = append(kept, entry)
		}
	}
	return kept
}

// soleLiveDevContextForUntargetedStop returns the only live context in the
// worktree, or nil when none is live, for a dev stop that names no context. It
// refuses while several are live: every new loop moves the worktree's
// current-context pointer, so with parallel agents it can name another
// agent's loop and device session.
func soleLiveDevContextForUntargetedStop(cmd *cobra.Command, cwd string) (*DevContext, error) {
	contexts, err := listDevContexts(cwd)
	if err != nil {
		return nil, fmt.Errorf("could not list dev contexts to choose one to stop: %w; name the context, for example 'revyl dev stop <context>'", err)
	}
	var live []liveDevContext
	holdsSessionOnly := false
	for _, ctx := range contexts {
		running := isDevContextRunning(cwd, ctx)
		if !running && (!ctx.SessionOwned || ctx.SessionID == "") {
			continue
		}
		live = append(live, liveDevContext{ctx: ctx, running: running})
		holdsSessionOnly = holdsSessionOnly || !running
	}
	if len(live) > 1 && holdsSessionOnly {
		live = dropContextsWithEndedSessions(cmd, live)
	}
	switch len(live) {
	case 0:
		return nil, nil
	case 1:
		return live[0].ctx, nil
	}
	var list strings.Builder
	for _, entry := range live {
		state := "holds its device session"
		if entry.running {
			state = "loop running"
		}
		if !entry.ctx.CreatedAt.IsZero() {
			state += ", started " + devicesession.FormatAge(time.Since(entry.ctx.CreatedAt)) + " ago"
		}
		fmt.Fprintf(&list, "\n  %-16s  %-7s  %-36s  revyl dev stop %s", entry.ctx.Name, entry.ctx.Platform, state, entry.ctx.Name)
	}
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
		Domain:       "dev_stop",
		DomainStatus: "multiple_live_contexts",
	})
	return nil, fmt.Errorf(
		"multiple dev contexts are live in this worktree, so 'revyl dev stop' did not pick one. Stop the one you started, or stop them all with 'revyl dev stop --all':%s",
		list.String(),
	)
}

func stopOneDevContext(cmd *cobra.Command, cwd, name string) error {
	ctx, loadErr := loadDevContext(cwd, name)
	if _, statErr := os.Stat(devCtxDir(cwd, name)); errors.Is(loadErr, fs.ErrNotExist) && errors.Is(statErr, fs.ErrNotExist) {
		reportNothingToStop(cmd, "dev_stop",
			fmt.Sprintf("No dev context '%s' in this worktree; nothing to stop. Run 'revyl dev list' to see contexts.", name),
			map[string]interface{}{"context": name, "stopped": false})
		return nil
	}
	if loadErr != nil {
		return fmt.Errorf("could not read dev context '%s' to stop it: %w", name, loadErr)
	}

	if running, _ := isDevCtxProcessAlive(ctx.PID, ctx.StartedAtNano, devCtxPIDPath(cwd, name)); running {
		proc, _ := os.FindProcess(ctx.PID)
		if proc != nil {
			_ = proc.Signal(syscall.SIGTERM)
			ui.PrintInfo("Sent stop signal to dev loop (PID %d)", ctx.PID)
		}
	}

	sessionStopped := true
	if ctx.SessionOwned && ctx.SessionID != "" {
		mgr, mgrErr := getDeviceSessionMgr(cmd)
		if mgrErr == nil {
			idx := resolveSessionIndexByID(mgr, ctx.SessionID)
			if idx >= 0 {
				var stopErr error
				waitForDeviceStopToSettle(cmd.Context(), deviceStopSettleTimeout, func() bool {
					stopErr = mgr.StopSession(cmd.Context(), idx)
					var pending *api.DeviceSessionStopPendingError
					return errors.As(stopErr, &pending)
				})
				if stopErr != nil {
					sessionStopped = false
					ui.PrintWarning("Device session %s did not confirm it stopped: %v", ctx.SessionID, stopErr)
					ui.PrintDim("  Check with 'revyl device list --json' and stop it with 'revyl device stop -s %s'", ctx.SessionID)
				} else {
					ui.PrintInfo("Stopped device session %s", ctx.SessionID)
				}
			} else {
				ui.PrintDim("Device session %s no longer active; skipping stop", ctx.SessionID)
			}
		}
	} else if ctx.SessionID != "" {
		ui.PrintWarning("Device session %s is still running (attached, not owned by this context)", ctx.SessionID)
		ui.PrintDim("  To stop the device session:  revyl device stop")
		ui.PrintDim("  To reuse it in a new loop:   revyl dev --context %s", name)
	}

	stoppedSessionID := ctx.SessionID
	ctx.State = devContextStateStopped
	ctx.PID = 0
	ctx.SessionID = ""
	ctx.SessionIndex = 0
	ctx.ViewerURL = ""
	_ = saveDevContext(cwd, ctx)

	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		data, _ := json.MarshalIndent(withAppliedDefaults(cmd, map[string]interface{}{
			"context":       name,
			"stopped":       sessionStopped,
			"session_id":    stoppedSessionID,
			"session_owned": ctx.SessionOwned,
		}), "", "  ")
		fmt.Println(string(data))
		return nil
	}

	ui.PrintSuccess("Stopped dev context '%s'", name)
	if ctx.SessionOwned && sessionStopped {
		ui.PrintDim("Device session was stopped with the context.")
	}
	return nil
}

func stopAllDevContexts(cmd *cobra.Command, cwd string) error {
	contexts, err := listDevContexts(cwd)
	if err != nil {
		return err
	}
	if len(contexts) == 0 {
		reportNothingToStop(cmd, "dev_stop", "No dev contexts in this worktree; nothing to stop.",
			map[string]interface{}{"contexts": []string{}, "stopped": false})
		return nil
	}
	for _, ctx := range contexts {
		if err := stopOneDevContext(cmd, cwd, ctx.Name); err != nil {
			ui.PrintWarning("Failed to stop context '%s': %v", ctx.Name, err)
		}
	}
	return nil
}

// printDevContextAlreadyRunning prints a summary when a context is already
// active and the user tries to start it again.
func printDevContextAlreadyRunning(ctx *DevContext) {
	ui.PrintSuccess("Dev context '%s' is already running (PID %d)", ctx.Name, ctx.PID)
	if ctx.ViewerURL != "" {
		ui.PrintLink("Viewer", ctx.ViewerURL)
	}
	ui.PrintInfo("Session: %s (%s)", ctx.SessionID, ctx.Platform)
	if ctx.SessionOwned {
		ui.PrintDim("  Session is owned by this context and will stop when the context stops.")
	} else {
		ui.PrintDim("  Session is attached (not owned). Stopping this context leaves the device running.")
	}
	ui.Println()
	ui.PrintDim("  revyl dev status --context %s    # check context state", ctx.Name)
	ui.PrintDim("  revyl dev rebuild --context %s   # trigger a rebuild", ctx.Name)
	ui.PrintDim("  revyl dev stop --context %s      # stop this context", ctx.Name)
	ui.PrintDim("  revyl dev --context <name>        # start a second loop on purpose")
	ui.Println()
	ui.PrintInfo("Interact with the device:")
	ui.PrintDim("    revyl device tap --target \"Login button\" -s %d    # AI-grounded tap", ctx.SessionIndex)
	ui.PrintDim("    revyl device instruction \"log in and verify\" -s %d  # multi-step AI instruction", ctx.SessionIndex)
	ui.PrintDim("    revyl device screenshot -s %d                       # save a screenshot locally", ctx.SessionIndex)
	ui.Println()
	ui.PrintDim("  To intentionally reuse this device in another context:")
	ui.PrintDim("    revyl dev attach active --context <name>")
}
