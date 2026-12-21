package devicetargets

import (
	"context"
	"strings"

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

// RuntimeDefault says why ResolveRuntime chose a runtime nobody named.
type RuntimeDefault string

const (
	RuntimeNamed           RuntimeDefault = ""
	NewestRuntimeForModel  RuntimeDefault = "newest_runtime_for_model"
	DefaultRuntimeForModel RuntimeDefault = "default_runtime_for_model"
)

// ResolveRuntime validates an explicitly requested device model and runtime.
// A bare version takes its catalog label first; one the catalog doesn't name,
// such as an Android API level, goes to the backend as typed, which resolves
// or refuses it. An empty runtime resolves to the platform's default runtime
// on Android when the model runs it, since newer Android runtimes are opt-in,
// and otherwise to the newest one the model supports; the returned
// RuntimeDefault tells callers which so they can tell the person.
func (c *Catalog) ResolveRuntime(platform, model, runtime string) (string, RuntimeDefault, error) {
	runtime = c.NormalizeRuntime(platform, runtime)
	if IsBareRuntime(runtime) {
		return runtime, RuntimeNamed, nil
	}
	reason := RuntimeNamed
	if runtime == "" {
		var err error
		runtime, reason, err = c.defaultRuntime(platform, model)
		if err != nil {
			return "", RuntimeNamed, err
		}
	}
	if err := c.ValidateDevicePair(platform, model, runtime); err != nil {
		return "", RuntimeNamed, err
	}
	return runtime, reason, nil
}

func (c *Catalog) defaultRuntime(platform, model string) (string, RuntimeDefault, error) {
	cfg, err := c.GetPlatformTargets(platform)
	if err != nil {
		return "", RuntimeNamed, err
	}
	if strings.EqualFold(platform, "android") && contains(cfg.AvailableModels, model) && contains(cfg.runtimesFor(model), cfg.DefaultPair.Runtime) {
		return cfg.DefaultPair.Runtime, DefaultRuntimeForModel, nil
	}
	newest, err := c.NewestRuntime(platform, model)
	if err != nil {
		return "", RuntimeNamed, err
	}
	return newest, NewestRuntimeForModel, nil
}
