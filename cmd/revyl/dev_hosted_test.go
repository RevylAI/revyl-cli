package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devloop"
)

type fakeDevHostedClient struct {
	mu           sync.Mutex
	published    []devLoopSnapshot
	publishErr   error
	heartbeats   []devLoopHeartbeat
	answers      []bool
	heartbeatErr error
	refused      int
	sent         chan struct{}
	beats        chan struct{}
}

func newFakeDevHostedClient() *fakeDevHostedClient {
	return &fakeDevHostedClient{sent: make(chan struct{}, 16), beats: make(chan struct{}, 16)}
}

func (f *fakeDevHostedClient) PublishDevLoopSnapshot(_ context.Context, sessionID string, snapshot any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sessionID != "s-1" {
		panic("published to the wrong session")
	}
	f.published = append(f.published, snapshot.(devLoopSnapshot))
	f.sent <- struct{}{}
	return f.publishErr
}

func (f *fakeDevHostedClient) SendDevLoopHeartbeat(_ context.Context, sessionID string, heartbeat any) (*api.DevLoopHeartbeatAnswer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sessionID != "s-1" {
		panic("sent a heartbeat to the wrong session")
	}
	f.heartbeats = append(f.heartbeats, heartbeat.(devLoopHeartbeat))
	select {
	case f.beats <- struct{}{}:
	default:
	}
	if f.heartbeatErr != nil {
		f.refused++
		return nil, f.heartbeatErr
	}
	requested := len(f.answers) > 0 && f.answers[0]
	if len(f.answers) > 0 {
		f.answers = f.answers[1:]
	}
	return &api.DevLoopHeartbeatAnswer{RebuildRequested: requested}, nil
}

func (f *fakeDevHostedClient) snapshots() []devLoopSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]devLoopSnapshot(nil), f.published...)
}

func waitForDevHostedSend(t *testing.T, client *fakeDevHostedClient) {
	t.Helper()
	select {
	case <-client.sent:
	case <-time.After(5 * time.Second):
		t.Fatal("no snapshot was published")
	}
}

func waitForDevHostedHeartbeat(t *testing.T, client *fakeDevHostedClient, done func(*fakeDevHostedClient) bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		client.mu.Lock()
		ok := done(client)
		client.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-client.beats:
		case <-deadline:
			t.Fatal("the awaited heartbeat never came")
		}
	}
}

func lastHeartbeatIs(want devLoopHeartbeat) func(*fakeDevHostedClient) bool {
	return func(f *fakeDevHostedClient) bool {
		return len(f.heartbeats) > 0 && f.heartbeats[len(f.heartbeats)-1] == want
	}
}

const devHostedTestNoTicks = time.Hour

func TestDevHostedSnapshotCarriesAFailedRebuildsReasonButNotItsOutput(t *testing.T) {
	output := "error: /Users/dev/shop/.env:3 STRIPE_KEY=sk_live_abc not found"
	cases := []struct {
		name   string
		status string
		build  *devloop.BuildStatus
		want   string
	}{
		{"build", "build_failed", &devloop.BuildStatus{State: devloop.BuildStateFailed}, "build_failed"},
		{"push", "push_failed", nil, "push_failed"},
		{"capacity", "build_failed", &devloop.BuildStatus{State: devloop.BuildStateCapacityBlocked}, "build_capacity_unavailable"},
		{"other", "failed", nil, "rebuild_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loop := &devHostedLoop{static: devHostedStatic{Platform: "ios", Loop: devHostedLoopLocalRebuild}}

			snapshot := loop.snapshotOf(devStatus{
				State: "idle", Build: tc.build,
				LastRebuild: &devRebuildInfo{Seq: 2, Status: tc.status, Error: output},
			})

			stored, _ := json.Marshal(snapshot)
			if strings.Contains(string(stored), "sk_live_abc") || strings.Contains(string(stored), "/Users/dev") {
				t.Fatalf("the session snapshot carries the rebuild's output: %s", stored)
			}
			if snapshot.LastRebuild.ErrorCode != tc.want || snapshot.LastRebuild.Error != devHostedRebuildErrors[tc.want] {
				t.Fatalf("last rebuild = %+v, want code %q", snapshot.LastRebuild, tc.want)
			}
		})
	}
}

func TestDevHostedLoopPublishesTheExpoDevLoopOnceAndItsStopAndBeatsItsLink(t *testing.T) {
	client := newFakeDevHostedClient()
	loop := startDevHostedLoopEvery(client, "s-1", devHostedStatic{
		Framework: "expo", Platform: "ios", Loop: devHostedLoopHotReload,
		BundleID: "com.acme.shop", RebuildAvailable: true,
	}, devHostedTestNoTicks)
	status := devStatus{
		State: "idle", SessionID: "s-1", DeepLinkURL: "exp+shop://expo-development-client/?url=x",
		TunnelURL: "https://r.relay.example", Transport: "relay", RebuildCount: 1,
		LastRebuild: &devRebuildInfo{Seq: 1, Status: "success", CompletedAt: "2026-11-27T10:00:00Z", DurationMs: 4000},
	}

	loop.publish(status)
	waitForDevHostedSend(t, client)
	waitForDevHostedHeartbeat(t, client, lastHeartbeatIs(devLoopHeartbeat{DeepLinkURL: status.DeepLinkURL}))
	loop.publish(status)
	loop.stop()

	published := client.snapshots()
	if len(published) != 2 {
		t.Fatalf("published %d snapshots, want the status once and the stop", len(published))
	}
	first := published[0]
	if first.Loop != devHostedLoopHotReload || first.State != "idle" || first.BundleID != "com.acme.shop" || !first.RebuildAvailable {
		t.Fatalf("snapshot = %+v", first)
	}
	if first.LastRebuild == nil || first.LastRebuild.CompletedAt != "2026-11-27T10:00:00Z" || first.UpdatedAt == "" {
		t.Fatalf("last rebuild = %+v, updated_at = %q", first.LastRebuild, first.UpdatedAt)
	}
	stored, _ := json.Marshal(first)
	if strings.Contains(string(stored), "relay.example") || strings.Contains(string(stored), "exp+shop") {
		t.Fatalf("the session snapshot carries the launch target: %s", stored)
	}
	if published[1].State != "stopped" {
		t.Fatalf("final state = %q", published[1].State)
	}
	if devHosted != nil {
		t.Fatal("a stopped loop is still this process's reporter")
	}
}

func TestDevHostedLoopBeatsTheBareReactNativePackagerHostInsteadOfALink(t *testing.T) {
	client := newFakeDevHostedClient()
	loop := startDevHostedLoopEvery(client, "s-1", devHostedStatic{
		Framework: "bare_rn", Platform: "ios", Loop: devHostedLoopHotReload,
		BundleID: "com.acme.shop", PackagerHostLaunch: true,
	}, devHostedTestNoTicks)
	defer loop.stop()

	loop.publish(devStatus{State: "idle", TunnelURL: "https://r.relay.example", DeepLinkURL: "ignored://x"})

	host, scheme := metroPackagerAddressFromTunnelURL("https://r.relay.example")
	if host == "" {
		t.Fatal("the tunnel URL has no packager host")
	}
	waitForDevHostedHeartbeat(t, client, lastHeartbeatIs(devLoopHeartbeat{PackagerHost: host, PackagerScheme: scheme}))
}

func TestDevHostedLoopStopsPublishingWhenTheBackendRefuses(t *testing.T) {
	client := newFakeDevHostedClient()
	client.publishErr = &api.APIError{StatusCode: http.StatusForbidden}
	loop := startDevHostedLoopEvery(client, "s-1", devHostedStatic{Platform: "android", Loop: devHostedLoopRemoteRebuild}, devHostedTestNoTicks)

	loop.publish(devStatus{State: "idle"})
	waitForDevHostedSend(t, client)
	loop.stop()
	loop.publish(devStatus{State: "rebuilding"})

	if published := client.snapshots(); len(published) != 1 {
		t.Fatalf("published %d snapshots after a refusal", len(published))
	}
}

func TestDevHostedLoopRetriesASnapshotTheBackendCouldNotTakeAtMostThreeTimes(t *testing.T) {
	client := newFakeDevHostedClient()
	client.publishErr = &api.APIError{StatusCode: http.StatusServiceUnavailable}
	loop := startDevHostedLoopEvery(client, "s-1", devHostedStatic{Platform: "android", Loop: devHostedLoopRemoteRebuild}, time.Millisecond)

	loop.publish(devStatus{State: "idle"})
	for range devHostedPublishAttempts {
		waitForDevHostedSend(t, client)
	}
	waitForDevHostedHeartbeat(t, client, func(f *fakeDevHostedClient) bool { return len(f.heartbeats) > devHostedPublishAttempts+2 })
	loop.stop()

	published := client.snapshots()
	if len(published) != devHostedPublishAttempts+1 {
		t.Fatalf("published %d snapshots, want %d tries and the stop", len(published), devHostedPublishAttempts)
	}
	for _, snapshot := range published[:devHostedPublishAttempts] {
		if snapshot.State != "idle" {
			t.Fatalf("retried state = %q", snapshot.State)
		}
	}
}

func TestDevHostedLoopTakesHostedRebuildsFromHeartbeatsUntilAnOldBackendAnswersNotFound(t *testing.T) {
	client := newFakeDevHostedClient()
	client.answers = []bool{true}
	loop := startDevHostedLoopEvery(client, "s-1", devHostedStatic{Platform: "ios", Loop: devHostedLoopLocalRebuild}, time.Millisecond)
	defer loop.stop()

	waitForDevHostedHeartbeat(t, client, func(f *fakeDevHostedClient) bool { return len(f.heartbeats) >= 2 })
	first, second := loop.rebuildRequested(), loop.rebuildRequested()
	client.mu.Lock()
	client.heartbeatErr = &api.APIError{StatusCode: http.StatusNotFound}
	client.mu.Unlock()
	waitForDevHostedHeartbeat(t, client, func(f *fakeDevHostedClient) bool { return f.refused > 0 })
	loop.stop()

	if !first || second {
		t.Fatalf("rebuild requests = %v %v, want one", first, second)
	}
	if client.refused != 1 {
		t.Fatalf("sent %d heartbeats after the not-found answer", client.refused-1)
	}
}

func TestDevHostedLoopKeepsBeatingThroughAnOutage(t *testing.T) {
	client := newFakeDevHostedClient()
	client.heartbeatErr = &api.APIError{StatusCode: http.StatusServiceUnavailable}
	loop := startDevHostedLoopEvery(client, "s-1", devHostedStatic{Platform: "ios", Loop: devHostedLoopLocalRebuild}, time.Millisecond)
	defer loop.stop()

	waitForDevHostedHeartbeat(t, client, func(f *fakeDevHostedClient) bool { return f.refused >= 3 })
}

func TestDevHostedLoopIsOffForAComputerSessionOrWithoutASession(t *testing.T) {
	client := newFakeDevHostedClient()

	if startDevHostedLoop(client, "s-1", devHostedStatic{Platform: "macos"}) != nil ||
		startDevHostedLoop(client, " ", devHostedStatic{Platform: "ios"}) != nil {
		t.Fatal("a reporter started without an iOS or Android session")
	}
	var loop *devHostedLoop
	loop.publish(devStatus{State: "idle"})
	if loop.rebuildRequested() {
		t.Fatal("a missing reporter asked for a rebuild")
	}
	loop.stop()
}
