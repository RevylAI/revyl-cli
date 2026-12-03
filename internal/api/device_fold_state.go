package api

import (
	"fmt"
	"slices"
)

// MultiDisplayDeviceModels are the device models that fold.
var MultiDisplayDeviceModels = []string{"iPhone Duo"}

type DeviceSetFoldStateRequest struct {
	FoldState DeviceFoldState `json:"fold_state"`
}

func ParseDeviceFoldState(value string) (DeviceFoldState, error) {
	switch DeviceFoldState(value) {
	case DeviceFoldStateFolded, DeviceFoldStateUnfolded:
		return DeviceFoldState(value), nil
	default:
		return "", fmt.Errorf("fold state must be 'folded' or 'unfolded'")
	}
}

// CheckInitialFoldStateTarget refuses a start-time fold state for a device
// that does not fold, which the worker would otherwise skip.
func CheckInitialFoldStateTarget(platform, deviceModel string) error {
	if platform != "ios" || !slices.Contains(MultiDisplayDeviceModels, deviceModel) {
		return fmt.Errorf("a start fold state needs a foldable device; start platform ios with device model \"iPhone Duo\", got platform %q and device model %q", platform, deviceModel)
	}
	return nil
}
