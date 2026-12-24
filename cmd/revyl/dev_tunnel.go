package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/revyl/cli/internal/ui"
)

var devStartTunnelPorts []string

// validateDevTunnelPorts checks --tunnel-port before the dev loop builds or
// starts a device, so a bad value fails fast.
func validateDevTunnelPorts(computerSessionID string) error {
	if len(devStartTunnelPorts) == 0 {
		return nil
	}
	if computerSessionID != "" {
		return errors.New("--tunnel-port tunnels to a standalone device; a device inside a computer reaches the computer's localhost, so route this machine's ports there with revyl computer tunnel <computer-id> <port>, or pass --computer=none")
	}
	if _, err := parseTunnelSelectors(devStartTunnelPorts); err != nil {
		return fmt.Errorf("--tunnel-port: %w", err)
	}
	return nil
}

func warnDevTunnelPortsNotApplied() {
	if len(devStartTunnelPorts) == 0 {
		return
	}
	ui.PrintWarning("--tunnel-port applies only when revyl dev starts the loop; for this running loop, run revyl device tunnel %s in another terminal and relaunch the app.", strings.Join(devStartTunnelPorts, " "))
}

// devLoopTunnel is a tunnel a dev loop starts to its device or its computer. It
// lives until the loop ends.
type devLoopTunnel struct {
	run     *tunnelRun
	detach  func(context.Context)
	cancel  context.CancelFunc
	done    chan struct{}
	failed  chan error
	outcome string
}

// startDevLoopTunnel attaches the --tunnel-port tunnel to the dev loop's
// session, as revyl device tunnel does, and returns nil without
// --tunnel-port. Call it before the loop launches the app, so the app's first
// connections already use the tunnel.
func startDevLoopTunnel(ctx context.Context, cmd *cobra.Command, mgr *devicesession.DeviceSessionManager, session *devicesession.DeviceSession) (*devLoopTunnel, error) {
	if len(devStartTunnelPorts) == 0 {
		return nil, nil
	}
	selectors, err := parseTunnelSelectors(devStartTunnelPorts)
	if err != nil {
		return nil, fmt.Errorf("--tunnel-port: %w", err)
	}
	run, err := attachSessionTunnel(ctx, mgr, session, selectors)
	if err != nil {
		failed := &tunnelRun{sku: session.Platform, selectors: selectors}
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Properties: failed.completionProperties("attach_failed", tunnelAttachErrorFailure(err))})
		return nil, fmt.Errorf("--tunnel-port: %w", err)
	}
	ui.PrintSuccess("Tunnel active: session %s reaches %s on this machine.", session.SessionID, strings.Join(tunnelDestinations(selectors), ", "))
	printTunnelEndpoints(tunnelEndpoints(selectors))

	watchCtx, cancel := context.WithCancel(ctx)
	tunnel := &devLoopTunnel{run: run, cancel: cancel, done: make(chan struct{})}
	tunnel.detach = func(ctx context.Context) {
		if tunnel.outcome == "session_ended" || tunnel.outcome == "replaced" {
			run.stop()
		} else {
			run.detachSession(ctx)
		}
	}
	go func() {
		defer close(tunnel.done)
		outcome, waitErr := run.wait(watchCtx, run.watchSession(watchCtx))
		tunnel.outcome = outcome
		if waitErr != nil && outcome != "session_ended" {
			ui.PrintWarning("%v. Restart the dev loop, or run revyl device tunnel %s -s %s, to reach this machine again.", waitErr, strings.Join(devStartTunnelPorts, " "), session.SessionID)
		}
	}()
	return tunnel, nil
}

// startDevComputerMetroTunnel makes the Metro port inside another computer
// reach the dev server here, so a bare React Native app on that computer's
// simulator loads its bundle from localhost. React Native drops the relay's
// HTTPS scheme, so the app can't load from the relay itself. Call it before
// the loop launches the app.
func startDevComputerMetroTunnel(ctx context.Context, cmd *cobra.Command, client *api.Client, computerSessionID string, port int) (*devLoopTunnel, error) {
	computerID, err := uuid.Parse(computerSessionID)
	if err != nil {
		return nil, fmt.Errorf("--computer must be a computer ID or none")
	}
	selectors := []tunnelSelector{{host: "localhost", port: port}}
	attachFailed := func(failure string, err error) error {
		failed := &tunnelRun{sku: "computer", selectors: selectors}
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Properties: failed.completionProperties("attach_failed", failure)})
		return fmt.Errorf("could not connect computer %s to Metro on this machine: %w", computerSessionID, err)
	}
	run, err := startTunnelRelay(ctx, client, "computer", selectors)
	if err != nil {
		return nil, attachFailed("relay_unavailable", err)
	}
	watchCtx, cancel := context.WithCancel(ctx)
	forwarder := newComputerForwarder(client, computerID, run)
	detach := func(ctx context.Context) {
		forwarder.stop(ctx)
		run.stop()
	}
	ended, err := forwarder.start(watchCtx)
	if err != nil {
		cancel()
		detach(cmd.Context())
		return nil, attachFailed("computer_unsupported", err)
	}
	run.attached = time.Now()
	ui.PrintSuccess("Metro connected: localhost:%d inside computer %s reaches this machine.", port, computerSessionID)
	if forwarder.execConcurrency(watchCtx) == tunnelExecsWait {
		ui.PrintWarning("%s", computerTunnelHoldsExecs)
	}

	tunnel := &devLoopTunnel{run: run, detach: detach, cancel: cancel, done: make(chan struct{}), failed: make(chan error, 1)}
	go func() {
		defer close(tunnel.done)
		outcome, waitErr := run.wait(watchCtx, ended)
		tunnel.outcome = outcome
		if waitErr != nil {
			tunnel.failed <- waitErr
		}
	}()
	return tunnel, nil
}

// failures reports a tunnel that ended for good; a nil tunnel never fails.
func (t *devLoopTunnel) failures() <-chan error {
	if t == nil {
		return nil
	}
	return t.failed
}

// stop removes the tunnel from its session when the dev loop ends and records
// its analytics on the dev command.
func (t *devLoopTunnel) stop(cmd *cobra.Command) {
	if t == nil {
		return
	}
	t.cancel()
	<-t.done
	t.detach(cmd.Context())
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Properties: t.run.completionProperties(t.outcome, "")})
	ui.PrintInfo("%s", t.run.summary())
}
