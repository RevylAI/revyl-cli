package mcp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/revyl/cli/internal/devicesession"
)

func TestResolveCoordsRefusesAPointOffTheRecordedScreen(t *testing.T) {
	mgr := seededManager(nil, "", 0, map[int]*devicesession.DeviceSession{0: {Index: 0, SessionID: "test", Platform: "ios", ScreenWidth: 402, ScreenHeight: 874, IdleTimeout: 5 * time.Minute, StartedAt: time.Now(), LastActivity: time.Now()}})
	srv := &Server{sessionMgr: mgr}
	x, y := 600, 1950

	_, err := srv.resolveCoords(context.Background(), "", &x, &y, nil, "")

	if err == nil || !strings.Contains(err.Error(), "(600, 1950) is outside the 402x874 iOS screen; iOS coordinates are points") {
		t.Fatalf("resolveCoords() error = %v, want the off-screen refusal", err)
	}
}
