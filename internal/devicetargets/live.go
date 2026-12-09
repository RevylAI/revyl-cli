package devicetargets

import (
	"context"

	"github.com/revyl/cli/internal/api"
)

// LiveTargetsClient fetches the backend's current device-target matrix.
type LiveTargetsClient interface {
	GetDeviceTargets(ctx context.Context) (*api.AllPlatformTargets, error)
}

// LoadCatalog returns the backend's live device-target catalog, falling back
// to the embedded catalog when the client is nil or the fetch fails.
func LoadCatalog(ctx context.Context, client LiveTargetsClient) *Catalog {
	if client == nil {
		return DefaultCatalog()
	}
	liveTargets, err := client.GetDeviceTargets(ctx)
	if err != nil || liveTargets == nil || len(liveTargets.Platforms) == 0 {
		return DefaultCatalog()
	}
	converted := make(map[string]*PlatformTargetConfig, len(liveTargets.Platforms))
	for platform, cfg := range liveTargets.Platforms {
		compatible := make(map[string][]string)
		if cfg.CompatibleRuntimes != nil {
			compatible = make(map[string][]string, len(*cfg.CompatibleRuntimes))
			for model, runtimes := range *cfg.CompatibleRuntimes {
				compatible[model] = append([]string(nil), runtimes...)
			}
		}
		converted[platform] = &PlatformTargetConfig{
			DefaultPair:        DevicePair{Model: cfg.DefaultPair.Model, Runtime: cfg.DefaultPair.Runtime},
			AvailableRuntimes:  append([]string(nil), cfg.AvailableRuntimes...),
			AvailableModels:    append([]string(nil), cfg.AvailableModels...),
			CompatibleRuntimes: compatible,
		}
	}
	return NewCatalog(converted)
}

// ResolveRuntime validates an explicitly requested device model and runtime.
// A bare version takes its catalog label first; one the catalog doesn't name,
// such as an Android API level, goes to the backend as typed, which resolves
// or refuses it. An empty runtime resolves to the newest one the model
// supports, reported through runtimeDefaulted so callers can tell the person
// which one was used.
func (c *Catalog) ResolveRuntime(platform, model, runtime string) (resolvedRuntime string, runtimeDefaulted bool, err error) {
	runtime = c.NormalizeRuntime(platform, runtime)
	if IsBareRuntime(runtime) {
		return runtime, false, nil
	}
	if runtime == "" {
		runtime, err = c.NewestRuntime(platform, model)
		if err != nil {
			return "", false, err
		}
		runtimeDefaulted = true
	}
	if err := c.ValidateDevicePair(platform, model, runtime); err != nil {
		return "", false, err
	}
	return runtime, runtimeDefaulted, nil
}
