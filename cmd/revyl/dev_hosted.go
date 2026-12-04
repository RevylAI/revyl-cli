package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devloop"
	"github.com/revyl/cli/internal/ui"
)

// devHostedRebuildErrors is the fixed message for each reason a rebuild
// failed. The session carries only these, never the rebuild's own output,
// which can hold paths, secrets or source.
var devHostedRebuildErrors = map[string]string{
	"build_failed":               "The native build failed. Its output stays on the machine running the dev loop.",
	"push_failed":                "The new build could not be installed on the device. The details stay on the machine running the dev loop.",
	"build_capacity_unavailable": "No build capacity was available. Ask for the rebuild again shortly.",
	"rebuild_failed":             "The rebuild failed. The details stay on the machine running the dev loop.",
}

// devHostedPublishTimeout bounds one snapshot write to the backend.
const devHostedPublishTimeout = 10 * time.Second

// devHostedHeartbeatTimeout bounds one heartbeat.
const devHostedHeartbeatTimeout = 5 * time.Second

// devHostedHeartbeatInterval is how often a running loop checks in; the
// backend forgets a loop that has not checked in for a minute.
const devHostedHeartbeatInterval = 10 * time.Second

// devHostedPublishAttempts bounds the tries for one snapshot the backend could
// not take.
const devHostedPublishAttempts = 3

// devLoopSnapshotVersion is the version of the snapshot this CLI publishes.
const devLoopSnapshotVersion = 1

// devHostedClient is the backend surface a dev loop reports itself through.
type devHostedClient interface {
	PublishDevLoopSnapshot(ctx context.Context, sessionID string, snapshot any) error
	SendDevLoopHeartbeat(ctx context.Context, sessionID string, heartbeat any) (*api.DevLoopHeartbeatAnswer, error)
}

// devHostedLoopKind names how a dev loop updates the app.
type devHostedLoopKind string

const (
	devHostedLoopHotReload     devHostedLoopKind = "hot_reload"
	devHostedLoopLocalRebuild  devHostedLoopKind = "local_rebuild"
	devHostedLoopRemoteRebuild devHostedLoopKind = "remote_rebuild"
)

// devHostedStatic is what a dev loop knows about itself once its session runs.
type devHostedStatic struct {
	Framework          string
	Platform           string
	Loop               devHostedLoopKind
	BundleID           string
	PackagerHostLaunch bool
	RebuildAvailable   bool
}

// devLoopSnapshotRebuild is the newest rebuild in a published snapshot.
type devLoopSnapshotRebuild struct {
	Seq         int    `json:"seq"`
	Status      string `json:"status"`
	StartedAt   string `json:"started_at,omitempty"`
	CompletedAt string `json:"completed_at,omitempty"`
	DurationMs  int64  `json:"duration_ms,omitempty"`
	ErrorCode   string `json:"error_code,omitempty"`
	Error       string `json:"error,omitempty"`
	RemoteJobID string `json:"remote_job_id,omitempty"`
}

// devLoopSnapshot is what a dev loop publishes on its device session so hosted
// MCP tools can report it; the backend owns the schema.
type devLoopSnapshot struct {
	Version          int                     `json:"version"`
	Framework        string                  `json:"framework,omitempty"`
	Platform         string                  `json:"platform"`
	Loop             devHostedLoopKind       `json:"loop"`
	State            string                  `json:"state"`
	Transport        string                  `json:"transport,omitempty"`
	BundleID         string                  `json:"bundle_id,omitempty"`
	RebuildAvailable bool                    `json:"rebuild_available"`
	RebuildCount     int                     `json:"rebuild_count"`
	LastRebuild      *devLoopSnapshotRebuild `json:"last_rebuild,omitempty"`
	CLIVersion       string                  `json:"cli_version,omitempty"`
	UpdatedAt        string                  `json:"updated_at"`
}

// devLoopHeartbeat is what a running dev loop sends its session every few
// seconds: how to reopen the app on its dev server. It never reaches the
// session row, because the link carries the relay's address.
type devLoopHeartbeat struct {
	DeepLinkURL    string `json:"deep_link_url,omitempty"`
	PackagerHost   string `json:"packager_host,omitempty"`
	PackagerScheme string `json:"packager_scheme,omitempty"`
}

// devHostedLoop reports a running dev loop on its device session, sends the
// session heartbeats, and takes the native rebuilds hosted MCP tools asked for
// from their answers. All of it is best effort: a backend that refuses either
// half stops that half for the loop's life, and the loop never waits on it.
type devHostedLoop struct {
	client    devHostedClient
	sessionID string
	static    devHostedStatic
	pending   chan devLoopSnapshot
	beat      chan struct{}
	stopped   chan struct{}
	cancel    context.CancelFunc

	mu       sync.Mutex
	lastSent string
	last     *devLoopSnapshot
	launch   devLoopHeartbeat

	rebuildPending atomic.Bool
	publishOff     atomic.Bool
	heartbeatOff   atomic.Bool
}

// devHosted is this process's dev loop reporter; nil when the loop runs on no
// iOS or Android session.
var devHosted *devHostedLoop

// startDevHostedLoop starts reporting the dev loop on sessionID and sets it as
// this process's reporter.
func startDevHostedLoop(client devHostedClient, sessionID string, static devHostedStatic) *devHostedLoop {
	return startDevHostedLoopEvery(client, sessionID, static, devHostedHeartbeatInterval)
}

func startDevHostedLoopEvery(client devHostedClient, sessionID string, static devHostedStatic, interval time.Duration) *devHostedLoop {
	sessionID = strings.TrimSpace(sessionID)
	if client == nil || sessionID == "" || (static.Platform != "ios" && static.Platform != "android") {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	loop := &devHostedLoop{
		client:    client,
		sessionID: sessionID,
		static:    static,
		pending:   make(chan devLoopSnapshot, 1),
		beat:      make(chan struct{}, 1),
		stopped:   make(chan struct{}),
		cancel:    cancel,
	}
	go loop.run(ctx, interval)
	devStatusWriteMu.Lock()
	devHosted = loop
	devStatusWriteMu.Unlock()
	return loop
}

func (l *devHostedLoop) run(ctx context.Context, interval time.Duration) {
	defer close(l.stopped)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var unsent *devLoopSnapshot
	attempts := 0
	l.sendHeartbeat(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case snapshot := <-l.pending:
			unsent, attempts = &snapshot, 0
		case <-l.beat:
			l.sendHeartbeat(ctx)
			continue
		case <-ticker.C:
			l.sendHeartbeat(ctx)
			if unsent == nil {
				continue
			}
		}
		attempts++
		if l.sendSnapshot(ctx, *unsent) || attempts >= devHostedPublishAttempts {
			if attempts >= devHostedPublishAttempts {
				l.mu.Lock()
				l.lastSent = ""
				l.mu.Unlock()
			}
			unsent = nil
		}
	}
}

// sendSnapshot reports whether the snapshot needs no further try.
func (l *devHostedLoop) sendSnapshot(ctx context.Context, snapshot devLoopSnapshot) bool {
	if l.publishOff.Load() {
		return true
	}
	sendCtx, cancel := context.WithTimeout(ctx, devHostedPublishTimeout)
	defer cancel()
	err := l.client.PublishDevLoopSnapshot(sendCtx, l.sessionID, snapshot)
	if err == nil {
		return true
	}
	if devHostedRefused(err) {
		l.publishOff.Store(true)
		ui.PrintDebug("dev loop status is not reported to hosted tools: %v", err)
		return true
	}
	ui.PrintDebug("dev loop status report failed: %v", err)
	return false
}

func (l *devHostedLoop) sendHeartbeat(ctx context.Context) {
	if l.heartbeatOff.Load() {
		return
	}
	l.mu.Lock()
	heartbeat := l.launch
	l.mu.Unlock()
	beatCtx, cancel := context.WithTimeout(ctx, devHostedHeartbeatTimeout)
	defer cancel()
	answer, err := l.client.SendDevLoopHeartbeat(beatCtx, l.sessionID, heartbeat)
	if err != nil {
		if devHostedRefused(err) {
			l.heartbeatOff.Store(true)
			ui.PrintDebug("hosted tools cannot reach this dev loop: %v", err)
		}
		return
	}
	if answer.RebuildRequested {
		l.rebuildPending.Store(true)
	}
}

// devHostedRefused reports a backend answer that will not change on retry.
func devHostedRefused(err error) bool {
	var apiErr *api.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 &&
		apiErr.StatusCode != http.StatusTooManyRequests && apiErr.StatusCode != http.StatusRequestTimeout
}

// publish queues the dev status for the session, replacing an unsent one, and
// skips a status the session already holds. A changed launch target goes out
// in a heartbeat at once.
func (l *devHostedLoop) publish(ds devStatus) {
	if l == nil {
		return
	}
	if id := strings.TrimSpace(ds.SessionID); id != "" && id != l.sessionID {
		return
	}
	snapshot := l.snapshotOf(ds)
	launch := l.launchOf(ds)
	l.mu.Lock()
	defer l.mu.Unlock()
	if launch != l.launch {
		l.launch = launch
		select {
		case l.beat <- struct{}{}:
		default:
		}
	}
	if l.publishOff.Load() {
		return
	}
	key, err := json.Marshal(snapshot)
	if err != nil || string(key) == l.lastSent {
		return
	}
	l.lastSent = string(key)
	l.last = &snapshot
	snapshot.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	select {
	case <-l.pending:
	default:
	}
	l.pending <- snapshot
}

func (l *devHostedLoop) snapshotOf(ds devStatus) devLoopSnapshot {
	snapshot := devLoopSnapshot{
		Version:          devLoopSnapshotVersion,
		Framework:        devHostedField(l.static.Framework, 32),
		Platform:         l.static.Platform,
		Loop:             l.static.Loop,
		State:            devHostedField(ds.State, 32),
		Transport:        devHostedField(ds.Transport, 32),
		RebuildAvailable: l.static.RebuildAvailable,
		RebuildCount:     ds.RebuildCount,
		CLIVersion:       devHostedField(version, 64),
	}
	if snapshot.State == "" {
		snapshot.State = "running"
	}
	if l.static.Loop == devHostedLoopHotReload {
		snapshot.BundleID = strings.TrimSpace(l.static.BundleID)
	}
	if rebuild := ds.LastRebuild; rebuild != nil {
		snapshot.LastRebuild = &devLoopSnapshotRebuild{
			Seq:         rebuild.Seq,
			Status:      devHostedField(rebuild.Status, 32),
			StartedAt:   devHostedTimestamp(rebuild.StartedAt),
			CompletedAt: devHostedTimestamp(rebuild.CompletedAt),
			DurationMs:  max(rebuild.DurationMs, 0),
			RemoteJobID: devHostedField(rebuild.RemoteJobID, 64),
		}
		if snapshot.LastRebuild.Status == "" {
			snapshot.LastRebuild.Status = "unknown"
		}
		if code := devHostedRebuildErrorCode(ds.Build, rebuild); code != "" {
			snapshot.LastRebuild.ErrorCode = code
			snapshot.LastRebuild.Error = devHostedRebuildErrors[code]
		}
	}
	return snapshot
}

// launchOf is how a hot reload loop's app reopens on its dev server; a
// rebuild loop has none.
func (l *devHostedLoop) launchOf(ds devStatus) devLoopHeartbeat {
	if l.static.Loop != devHostedLoopHotReload {
		return devLoopHeartbeat{}
	}
	if l.static.PackagerHostLaunch {
		host, scheme := metroPackagerAddressFromTunnelURL(ds.TunnelURL)
		return devLoopHeartbeat{PackagerHost: host, PackagerScheme: scheme}
	}
	link := strings.TrimSpace(ds.DeepLinkURL)
	if devHostedIsWebURL(link) || len(link) > 2048 || strings.ContainsAny(link, " \t\r\n") {
		return devLoopHeartbeat{}
	}
	return devLoopHeartbeat{DeepLinkURL: link}
}

// devHostedIsWebURL reports a dev server's own address: bare React Native, and
// Expo without an app scheme, report the tunnel URL as their deep link, which
// opens a browser instead of the app.
func devHostedIsWebURL(link string) bool {
	scheme, _, found := strings.Cut(link, "://")
	scheme = strings.ToLower(scheme)
	return found && (scheme == "http" || scheme == "https")
}

// devHostedRebuildErrorCode is why a failed rebuild failed, or empty for one
// that did not fail.
func devHostedRebuildErrorCode(build *devloop.BuildStatus, rebuild *devRebuildInfo) string {
	if strings.TrimSpace(rebuild.Error) == "" {
		return ""
	}
	if build != nil && build.State == devloop.BuildStateCapacityBlocked {
		return "build_capacity_unavailable"
	}
	if _, known := devHostedRebuildErrors[rebuild.Status]; known {
		return rebuild.Status
	}
	return "rebuild_failed"
}

func devHostedField(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) <= limit {
		return value
	}
	return strings.ToValidUTF8(value[:limit], "")
}

func devHostedTimestamp(value string) string {
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if err != nil {
		return ""
	}
	return parsed.UTC().Format(time.RFC3339Nano)
}

// rebuildRequested takes the native rebuild a hosted MCP tool asked for, which
// a heartbeat answer delivered.
func (l *devHostedLoop) rebuildRequested() bool {
	return l != nil && l.rebuildPending.Swap(false)
}

// stop reports the loop as stopped, within a short bound, and ends reporting.
func (l *devHostedLoop) stop() {
	if l == nil {
		return
	}
	l.cancel()
	<-l.stopped
	devStatusWriteMu.Lock()
	if devHosted == l {
		devHosted = nil
	}
	devStatusWriteMu.Unlock()
	l.mu.Lock()
	last := l.last
	l.mu.Unlock()
	if last == nil || l.publishOff.Load() {
		return
	}
	final := *last
	final.State = "stopped"
	final.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	ctx, cancel := context.WithTimeout(context.Background(), devHostedPublishTimeout)
	defer cancel()
	if err := l.client.PublishDevLoopSnapshot(ctx, l.sessionID, final); err != nil {
		ui.PrintDebug("dev loop stop report failed: %v", err)
	}
}
