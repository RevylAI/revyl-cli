package main

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestNormalizeDeviceStartPlatform(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    string
		wantErr string
	}{
		{name: "defaults to ios when empty", input: "", want: "ios"},
		{name: "defaults to ios when whitespace", input: "   ", want: "ios"},
		{name: "accepts ios", input: "ios", want: "ios"},
		{name: "accepts ios uppercase", input: "IOS", want: "ios"},
		{name: "accepts android", input: "android", want: "android"},
		{name: "accepts android mixed case", input: "AnDrOiD", want: "android"},
		{name: "rejects invalid platform", input: "web", wantErr: "platform must be 'ios' or 'android'"},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := normalizeDeviceStartPlatform(tt.input)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("normalizeDeviceStartPlatform(%q) error = nil, want %q", tt.input, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("normalizeDeviceStartPlatform(%q) error = %q, want contains %q", tt.input, err.Error(), tt.wantErr)
				}
				return
			}

			if err != nil {
				t.Fatalf("normalizeDeviceStartPlatform(%q) error = %v, want nil", tt.input, err)
			}
			if got != tt.want {
				t.Fatalf("normalizeDeviceStartPlatform(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestDeviceStartPlatformFlagDefault(t *testing.T) {
	flag := deviceStartCmd.Flags().Lookup("platform")
	if flag == nil {
		t.Fatal("expected --platform flag on device start command")
	}
	// Default is empty so the command can detect when the user did not pass
	// --platform and fall back to inference from --app-id/--build-version-id.
	if flag.DefValue != "" {
		t.Fatalf("device start --platform default = %q, want empty (inferred from app-id/build-version-id)", flag.DefValue)
	}
	if strings.Contains(strings.ToLower(flag.Usage), "required") {
		t.Fatalf("device start --platform usage should not say required, got %q", flag.Usage)
	}
}

func TestDeviceStartOpenBrowserDefaultsOffInsideComputer(t *testing.T) {
	allowBrowser(t)
	t.Setenv("REVYL_COMPUTER_ID", "computer-1")

	cmd := &cobra.Command{}
	cmd.Flags().Bool("open", true, "")
	computerSessionID := computerSessionIDForStart(cmd)
	if got := deviceStartOpensBrowser(cmd, computerSessionID); got {
		t.Fatal("device start should not open a browser by default inside a computer")
	}

	if err := cmd.Flags().Set("open", "true"); err != nil {
		t.Fatalf("set --open: %v", err)
	}
	if got := deviceStartOpensBrowser(cmd, computerSessionID); !got {
		t.Fatal("explicit --open should open a browser inside a computer")
	}

	t.Setenv("REVYL_COMPUTER_ID", "")
	standalone := &cobra.Command{}
	standalone.Flags().Bool("open", true, "")
	if got := deviceStartOpensBrowser(standalone, computerSessionIDForStart(standalone)); !got {
		t.Fatal("device start should keep opening the browser by default outside a computer")
	}
}

func TestDeviceStartNoOpenDisablesBrowser(t *testing.T) {
	allowBrowser(t)
	t.Setenv("REVYL_COMPUTER_ID", "")
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "default opens", want: true},
		{name: "no-open disables", args: []string{"--no-open"}, want: false},
		{name: "open=false still disables", args: []string{"--open=false"}, want: false},
		{name: "no-open wins over open", args: []string{"--open", "--no-open"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{Use: "start"}
			for _, name := range []string{"open", "no-open"} {
				registered := deviceStartCmd.Flags().Lookup(name)
				if registered == nil {
					t.Fatalf("device start is missing --%s", name)
				}
				cmd.Flags().Bool(name, registered.DefValue == "true", registered.Usage)
			}
			if err := cmd.ParseFlags(tt.args); err != nil {
				t.Fatalf("parse %v: %v", tt.args, err)
			}
			if got := deviceStartOpensBrowser(cmd, computerSessionIDForStart(cmd)); got != tt.want {
				t.Fatalf("deviceStartOpensBrowser(%v) = %t, want %t", tt.args, got, tt.want)
			}
		})
	}
}

func TestDeviceStartOpensABrowserForAnAgentOrWithoutATerminalOnlyWhenAsked(t *testing.T) {
	t.Setenv("REVYL_COMPUTER_ID", "")
	for _, caller := range []struct {
		name  string
		setup func(t *testing.T)
	}{
		{name: "coding agent", setup: func(t *testing.T) { allowBrowser(t); t.Setenv("CURSOR_AGENT", "1") }},
		{name: "no terminal", setup: func(t *testing.T) {
			allowBrowser(t)
			runReportBrowserSupportedFn = func() bool { return false }
		}},
	} {
		t.Run(caller.name, func(t *testing.T) {
			caller.setup(t)
			cmd := &cobra.Command{Use: "start"}
			cmd.Flags().Bool("open", true, "")
			cmd.Flags().Bool("no-open", false, "")

			if deviceStartOpensBrowser(cmd, "") {
				t.Fatal("device start opened a browser nobody asked for")
			}
			if err := cmd.Flags().Set("open", "true"); err != nil {
				t.Fatal(err)
			}
			if !deviceStartOpensBrowser(cmd, "") {
				t.Fatal("explicit --open should still open the viewer")
			}
		})
	}
}
