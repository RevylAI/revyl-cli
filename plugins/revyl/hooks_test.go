package revylplugin_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestHostedMCPServerIsTheProductionWorkspace(t *testing.T) {
	var config struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(readFile(t, filepath.Join(pluginRoot(t), ".mcp.json")), &config); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]any{"revyl-workspace": {"type": "http", "url": "https://backend.revyl.ai/api/v1/mcp"}}
	if !reflect.DeepEqual(config.MCPServers, want) {
		t.Fatalf(".mcp.json = %v, want only the hosted production workspace %v", config.MCPServers, want)
	}
}

type hookHandler struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

type hookMatcher struct {
	Matcher string        `json:"matcher"`
	Hooks   []hookHandler `json:"hooks"`
}

func readHooks(t *testing.T) map[string][]hookMatcher {
	t.Helper()
	var config struct {
		Hooks map[string][]hookMatcher `json:"hooks"`
	}
	if err := json.Unmarshal(readFile(t, filepath.Join(pluginRoot(t), "hooks/hooks.json")), &config); err != nil {
		t.Fatal(err)
	}
	return config.Hooks
}

var hookCommandPattern = regexp.MustCompile(`^"\$\{CLAUDE_PLUGIN_ROOT\}"/hooks/([a-z-]+)$`)

func TestHooksRunBundledScriptsWithinTimeouts(t *testing.T) {
	root := pluginRoot(t)
	hooks := readHooks(t)
	if len(hooks["SessionStart"]) != 1 || hooks["SessionStart"][0].Matcher != "startup|resume|clear" {
		t.Fatalf("SessionStart hooks = %+v, want one startup|resume|clear matcher", hooks["SessionStart"])
	}
	for event, matchers := range hooks {
		for _, matcher := range matchers {
			for _, handler := range matcher.Hooks {
				match := hookCommandPattern.FindStringSubmatch(handler.Command)
				if handler.Type != "command" || match == nil || handler.Timeout < 1 || handler.Timeout > 15 {
					t.Fatalf("%s hook %+v must run a bundled hooks/ script within 15 seconds", event, handler)
				}
				info, err := os.Stat(filepath.Join(root, "hooks", match[1]))
				if err != nil {
					t.Fatal(err)
				}
				if runtime.GOOS != "windows" && info.Mode().Perm()&0111 == 0 {
					t.Fatalf("hook script %s is not executable", match[1])
				}
			}
		}
	}
}

var hookLauncherCall = regexp.MustCompile(`"\$LAUNCHER"((?: [a-z-]+)+)`)

func TestHookScriptsCallOnlyReadOnlyCLICommands(t *testing.T) {
	allowed := map[string]bool{"doctor --json": true, "github status --json": true, "version": true}
	entries, err := os.ReadDir(filepath.Join(pluginRoot(t), "hooks"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == "hooks.json" {
			continue
		}
		content := string(readFile(t, filepath.Join(pluginRoot(t), "hooks", entry.Name())))
		if !strings.HasPrefix(content, "#!/bin/sh\n") {
			t.Errorf("%s must be a POSIX sh script", entry.Name())
		}
		for _, forbidden := range []string{"github connect", "github setup", "install-url", "auth login", "config push"} {
			if strings.Contains(content, forbidden) {
				t.Errorf("%s mentions %q; hooks must stay read-only", entry.Name(), forbidden)
			}
		}
		for _, call := range hookLauncherCall.FindAllStringSubmatch(content, -1) {
			if command := strings.TrimSpace(call[1]); !allowed[command] {
				t.Errorf("%s runs the CLI command %q; hooks may run only %v", entry.Name(), command, allowed)
			}
		}
	}
}

func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}
