package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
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

// devLoopTunnel is the device tunnel a dev loop starts for --tunnel-port. It
// lives until the loop ends.
type devLoopTunnel struct {
	run     *tunnelRun
	cancel  context.CancelFunc
	done    chan struct{}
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

// stop removes the tunnel from its session when the dev loop ends and records
// its analytics on the dev command.
func (t *devLoopTunnel) stop(cmd *cobra.Command) {
	if t == nil {
		return
	}
	t.cancel()
	<-t.done
	if t.outcome == "session_ended" || t.outcome == "replaced" {
		t.run.stop()
	} else {
		t.run.detachSession(cmd.Context())
	}
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Properties: t.run.completionProperties(t.outcome, "")})
	ui.PrintInfo("%s", t.run.summary())
}
