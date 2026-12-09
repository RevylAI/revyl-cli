// Package devicetargets defines the available device models, OS runtimes, and
// compatibility rules for each mobile platform.
//
// The data (variables iosTargets, androidTargets, platformTargets) lives in
// targets_generated.go and is auto-generated from the backend API by
// scripts/generate-types.sh.  This file contains only the types and helpers.
package devicetargets

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Catalog represents a resolved device-target matrix for all supported
// platforms.
type Catalog struct {
	platformTargets map[string]*PlatformTargetConfig
}

// DevicePair is a device model + OS runtime combination.
type DevicePair struct {
	Model   string
	Runtime string
}

// PlatformTargetConfig describes the available targets and default pair for a
// single platform (ios or android).
type PlatformTargetConfig struct {
	DefaultPair        DevicePair
	AvailableRuntimes  []string
	AvailableModels    []string
	CompatibleRuntimes map[string][]string // model -> runtimes it supports
}

// NewCatalog builds an immutable device-target catalog from the provided
// platform configs.
//
// Parameters:
//   - platformTargets: platform -> target config mapping
//
// Returns:
//   - *Catalog: a catalog containing cloned target data
func NewCatalog(platformTargets map[string]*PlatformTargetConfig) *Catalog {
	return &Catalog{platformTargets: clonePlatformTargets(platformTargets)}
}

// DefaultCatalog returns a catalog backed by the generated embedded targets.
//
// Returns:
//   - *Catalog: catalog populated from targets_generated.go
func DefaultCatalog() *Catalog {
	return NewCatalog(platformTargets)
}

// GetPlatformTargets returns the target config for a platform.
//
// Parameters:
//   - platform: lowercase platform name ("ios" or "android")
//
// Returns:
//   - *PlatformTargetConfig: the config for the platform
//   - error: if the platform is unknown
func GetPlatformTargets(platform string) (*PlatformTargetConfig, error) {
	return DefaultCatalog().GetPlatformTargets(platform)
}

// GetPlatformTargets returns the target config for a platform.
//
// Parameters:
//   - platform: lowercase platform name ("ios" or "android")
//
// Returns:
//   - *PlatformTargetConfig: the config for the platform
//   - error: if the platform is unknown
func (c *Catalog) GetPlatformTargets(platform string) (*PlatformTargetConfig, error) {
	cfg, ok := c.platformTargets[strings.ToLower(platform)]
	if !ok {
		return nil, fmt.Errorf("unknown platform %q; available: ios, android", platform)
	}
	return clonePlatformTargetConfig(cfg), nil
}

// GetDefaultPair returns the default DevicePair for a platform.
//
// Parameters:
//   - platform: lowercase platform name
//
// Returns:
//   - DevicePair: the platform default
//   - error: if the platform is unknown
func GetDefaultPair(platform string) (DevicePair, error) {
	return DefaultCatalog().GetDefaultPair(platform)
}

// GetDefaultPair returns the default DevicePair for a platform.
//
// Parameters:
//   - platform: lowercase platform name
//
// Returns:
//   - DevicePair: the platform default
//   - error: if the platform is unknown
func (c *Catalog) GetDefaultPair(platform string) (DevicePair, error) {
	cfg, err := c.GetPlatformTargets(platform)
	if err != nil {
		return DevicePair{}, err
	}
	return cfg.DefaultPair, nil
}

// GetAvailableTargetPairs enumerates every valid (model, runtime) combination
// for a platform, ordered by runtime then model.
//
// Parameters:
//   - platform: lowercase platform name
//
// Returns:
//   - []DevicePair: all valid combinations
//   - error: if the platform is unknown
func GetAvailableTargetPairs(platform string) ([]DevicePair, error) {
	return DefaultCatalog().GetAvailableTargetPairs(platform)
}

// GetAvailableTargetPairs enumerates every valid (model, runtime) combination
// for a platform, ordered by model then runtime.
//
// Parameters:
//   - platform: lowercase platform name
//
// Returns:
//   - []DevicePair: all valid combinations
//   - error: if the platform is unknown
func (c *Catalog) GetAvailableTargetPairs(platform string) ([]DevicePair, error) {
	cfg, err := c.GetPlatformTargets(platform)
	if err != nil {
		return nil, err
	}

	var pairs []DevicePair
	for _, model := range cfg.AvailableModels {
		for _, rt := range cfg.runtimesFor(model) {
			pairs = append(pairs, DevicePair{Model: model, Runtime: rt})
		}
	}
	return pairs, nil
}

// ValidateDevicePair checks that a (model, runtime) combination is supported
// for the given platform.
//
// Parameters:
//   - platform: lowercase platform name
//   - model: device model name (e.g. "iPhone 16")
//   - runtime: OS runtime string (e.g. "iOS 18.5")
//
// Returns:
//   - error: nil when valid; descriptive error otherwise
func ValidateDevicePair(platform, model, runtime string) error {
	return DefaultCatalog().ValidateDevicePair(platform, model, runtime)
}

// ValidateDevicePair checks that a (model, runtime) combination is supported
// for the given platform.
//
// Parameters:
//   - platform: lowercase platform name
//   - model: device model name (e.g. "iPhone 16")
//   - runtime: OS runtime string (e.g. "iOS 18.5")
//
// Returns:
//   - error: nil when valid; descriptive error otherwise
func (c *Catalog) ValidateDevicePair(platform, model, runtime string) error {
	cfg, err := c.GetPlatformTargets(platform)
	if err != nil {
		return err
	}

	if !contains(cfg.AvailableModels, model) {
		return fmt.Errorf("unsupported %s device model %q; available: %q", platform, model, cfg.AvailableModels)
	}
	if !contains(cfg.AvailableRuntimes, runtime) {
		return fmt.Errorf("unsupported %s runtime %q; available: %q", platform, runtime, cfg.AvailableRuntimes)
	}

	compatible := cfg.runtimesFor(model)
	if !contains(compatible, runtime) {
		return fmt.Errorf("incompatible %s target %q / %q; compatible runtimes for %s: %q",
			platform, model, runtime, model, compatible)
	}
	return nil
}

// NewestRuntime returns the newest OS runtime the catalog supports for a
// device model. A stable release outranks a prerelease of the same version,
// so "iOS 27.0" is newer than "iOS 27-beta-4".
func (c *Catalog) NewestRuntime(platform, model string) (string, error) {
	cfg, err := c.GetPlatformTargets(platform)
	if err != nil {
		return "", err
	}
	if !contains(cfg.AvailableModels, model) {
		return "", fmt.Errorf("unsupported %s device model %q; available: %q", platform, model, cfg.AvailableModels)
	}
	newest := ""
	for _, runtime := range cfg.runtimesFor(model) {
		if newest == "" || compareRuntimeVersions(runtime, newest) > 0 {
			newest = runtime
		}
	}
	if newest == "" {
		return "", fmt.Errorf("no %s runtimes are available for device model %q", platform, model)
	}
	return newest, nil
}

var runtimeVersionPattern = regexp.MustCompile(`(\d+(?:\.\d+)*)(.*)$`)

var bareRuntimePattern = regexp.MustCompile(`^\d+(?:\.\d+)*(?:-[A-Za-z0-9.-]+)?$`)

// IsBareRuntime reports whether a runtime is a version with no platform
// label, such as "18.5" or an Android API level such as "34".
func IsBareRuntime(runtime string) bool {
	return bareRuntimePattern.MatchString(strings.TrimSpace(runtime))
}

// NormalizeRuntime returns the catalog runtime a bare version names, such as
// "iOS 18.5" for "18.5" on iOS. Any other value comes back trimmed.
func (c *Catalog) NormalizeRuntime(platform, runtime string) string {
	runtime = strings.TrimSpace(runtime)
	if !IsBareRuntime(runtime) {
		return runtime
	}
	cfg, err := c.GetPlatformTargets(platform)
	if err != nil {
		return runtime
	}
	for _, available := range cfg.AvailableRuntimes {
		if _, version, labelled := strings.Cut(available, " "); labelled && version == runtime {
			return available
		}
	}
	return runtime
}

// compareRuntimeVersions orders runtime labels such as "iOS 26.5" and
// "iOS 27-beta-4" by version number, ranking a stable release above a
// prerelease of the same version. Prerelease stages with the same build
// number fall back to name order, which ranks alpha < beta < rc.
func compareRuntimeVersions(left, right string) int {
	leftParts, leftPrerelease := parseRuntimeVersion(left)
	rightParts, rightPrerelease := parseRuntimeVersion(right)
	for i := 0; i < max(len(leftParts), len(rightParts)); i++ {
		var l, r int
		if i < len(leftParts) {
			l = leftParts[i]
		}
		if i < len(rightParts) {
			r = rightParts[i]
		}
		if l != r {
			return cmp.Compare(l, r)
		}
	}
	switch {
	case leftPrerelease == rightPrerelease:
		return 0
	case leftPrerelease == "":
		return 1
	case rightPrerelease == "":
		return -1
	}
	leftBuild, _ := parseRuntimeVersion(leftPrerelease)
	rightBuild, _ := parseRuntimeVersion(rightPrerelease)
	if order := slices.Compare(leftBuild, rightBuild); order != 0 {
		return order
	}
	return strings.Compare(strings.ToLower(leftPrerelease), strings.ToLower(rightPrerelease))
}

func parseRuntimeVersion(runtime string) (parts []int, prerelease string) {
	match := runtimeVersionPattern.FindStringSubmatch(runtime)
	if match == nil {
		return nil, runtime
	}
	for _, part := range strings.Split(match[1], ".") {
		number, _ := strconv.Atoi(part)
		parts = append(parts, number)
	}
	return parts, strings.TrimSpace(match[2])
}

// FormatPairLabel produces a human-readable label like "iPhone 16 · iOS 18.5".
//
// Parameters:
//   - pair: the device pair to format
//
// Returns:
//   - string: formatted label
func FormatPairLabel(pair DevicePair) string {
	return fmt.Sprintf("%s · %s", pair.Model, pair.Runtime)
}

// DevicePresets maps human-friendly preset names to their platform and
// default (model, runtime) pair. Integrations like Trailblaze reference
// these by name so they don't need to hardcode device/runtime strings.
var DevicePresets = map[string]struct {
	Platform string
	Pair     DevicePair
}{
	"revyl-android-phone": {Platform: "android"},
	"revyl-ios-iphone":    {Platform: "ios"},
}

// ResolvePreset looks up a named device preset and returns the platform,
// device model, and OS runtime. The returned pair uses the platform's
// current default from the generated target catalog, keeping presets
// in sync with backend changes automatically.
//
// Parameters:
//   - name: preset name (e.g. "revyl-android-phone")
//
// Returns:
//   - platform, model, runtime strings
//   - error if the preset name is unknown
func ResolvePreset(name string) (platform, model, runtime string, err error) {
	return DefaultCatalog().ResolvePreset(name)
}

// ResolvePreset looks up a named device preset and returns the platform,
// device model, and OS runtime using the catalog's current default pair.
//
// Parameters:
//   - name: preset name (e.g. "revyl-android-phone")
//
// Returns:
//   - platform, model, runtime strings
//   - error if the preset name is unknown
func (c *Catalog) ResolvePreset(name string) (platform, model, runtime string, err error) {
	preset, ok := DevicePresets[strings.ToLower(name)]
	if !ok {
		known := make([]string, 0, len(DevicePresets))
		for k := range DevicePresets {
			known = append(known, k)
		}
		return "", "", "", fmt.Errorf("unknown device preset %q; available: %v", name, known)
	}

	if preset.Pair.Model != "" && preset.Pair.Runtime != "" {
		return preset.Platform, preset.Pair.Model, preset.Pair.Runtime, nil
	}

	defaultPair, defErr := c.GetDefaultPair(preset.Platform)
	if defErr != nil {
		return "", "", "", fmt.Errorf("preset %q references platform %q: %w", name, preset.Platform, defErr)
	}
	return preset.Platform, defaultPair.Model, defaultPair.Runtime, nil
}

// ListPresets returns all available preset names.
func ListPresets() []string {
	names := make([]string, 0, len(DevicePresets))
	for k := range DevicePresets {
		names = append(names, k)
	}
	return names
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

func clonePlatformTargets(
	src map[string]*PlatformTargetConfig,
) map[string]*PlatformTargetConfig {
	cloned := make(map[string]*PlatformTargetConfig, len(src))
	for platform, cfg := range src {
		cloned[platform] = clonePlatformTargetConfig(cfg)
	}
	return cloned
}

// runtimesFor returns the runtimes a model can boot. A model absent from
// CompatibleRuntimes boots every available runtime; one listed with an empty
// set boots none.
func (cfg *PlatformTargetConfig) runtimesFor(model string) []string {
	if runtimes, listed := cfg.CompatibleRuntimes[model]; listed {
		return runtimes
	}
	return cfg.AvailableRuntimes
}

func clonePlatformTargetConfig(cfg *PlatformTargetConfig) *PlatformTargetConfig {
	if cfg == nil {
		return nil
	}

	compatible := make(map[string][]string, len(cfg.CompatibleRuntimes))
	for model, runtimes := range cfg.CompatibleRuntimes {
		compatible[model] = append([]string(nil), runtimes...)
	}

	return &PlatformTargetConfig{
		DefaultPair:        cfg.DefaultPair,
		AvailableRuntimes:  append([]string(nil), cfg.AvailableRuntimes...),
		AvailableModels:    append([]string(nil), cfg.AvailableModels...),
		CompatibleRuntimes: compatible,
	}
}
