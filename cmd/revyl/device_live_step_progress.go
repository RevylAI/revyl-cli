package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/revyl/cli/internal/ui"
)

// liveStepHeartbeatInterval is how often a running instruction step reports
// how long it has been running.
const liveStepHeartbeatInterval = 30 * time.Second

// startLiveStepHeartbeat writes how long the step has been running to stderr
// every liveStepHeartbeatInterval. The returned stop ends it and returns once
// nothing more can be written.
func startLiveStepHeartbeat(stepLabel string) (stop func()) {
	startedAt := time.Now()
	ticker := time.NewTicker(liveStepHeartbeatInterval)
	stopHeartbeat := make(chan struct{})
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		defer ticker.Stop()
		for {
			select {
			case <-stopHeartbeat:
				return
			case tickedAt := <-ticker.C:
				ui.PrintProgressLine(fmt.Sprintf("%s running for %s…", stepLabel, formatLiveStepProgressDuration(tickedAt.Sub(startedAt))))
			}
		}
	}()
	return func() {
		close(stopHeartbeat)
		<-heartbeatDone
	}
}

func formatLiveStepProgressDuration(d time.Duration) string {
	text := d.Round(time.Second).String()
	if strings.HasSuffix(text, "m0s") {
		text = strings.TrimSuffix(text, "0s")
	}
	return text
}
