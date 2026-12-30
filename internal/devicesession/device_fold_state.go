package devicesession

import (
	"context"
	"fmt"

	"github.com/revyl/cli/internal/api"
)

func (m *DeviceSessionManager) SetFoldStateOnSession(ctx context.Context, session *DeviceSession, state api.DeviceFoldState) error {
	if session == nil {
		return fmt.Errorf("no session resolved for set_fold_state")
	}
	if session.Platform != "ios" && session.Platform != "android" {
		return fmt.Errorf("set_fold_state is not supported on platform %s; select a session on a foldable device, such as iPhone Duo", session.Platform)
	}
	body, err := m.workerRequestForSession(ctx, session, "/set_fold_state", api.DeviceSetFoldStateRequest{FoldState: state})
	if err != nil {
		return fmt.Errorf("set_fold_state completion is unconfirmed: %w; inspect the same session before issuing another fold action", err)
	}
	if err := EnsureWorkerActionSucceeded(body, "set_fold_state"); err != nil {
		return fmt.Errorf("set_fold_state was not confirmed: %w; fold control requires a foldable device, such as iPhone Duo; inspect the same session before issuing another fold action", err)
	}
	return nil
}
