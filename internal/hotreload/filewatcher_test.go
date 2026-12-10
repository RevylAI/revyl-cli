package hotreload

import (
	"testing"
	"time"
)

func TestFlutterWatchConfig_HasExpectedDefaults(t *testing.T) {
	cfg := FlutterWatchConfig()

	if len(cfg.Extensions) == 0 {
		t.Fatal("expected non-empty extensions")
	}

	hasDart := false
	for _, ext := range cfg.Extensions {
		if ext == ".dart" {
			hasDart = true
		}
	}
	if !hasDart {
		t.Fatalf("expected .dart in extensions, got %v", cfg.Extensions)
	}

	if cfg.Debounce != 800*time.Millisecond {
		t.Fatalf("expected 800ms debounce, got %v", cfg.Debounce)
	}

	hasBuildExclude := false
	for _, dir := range cfg.ExcludeDirs {
		if dir == "build" {
			hasBuildExclude = true
		}
	}
	if !hasBuildExclude {
		t.Fatalf("expected 'build' in excludes, got %v", cfg.ExcludeDirs)
	}
}
