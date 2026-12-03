package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func TestAppFlagsAcceptAppIDWithoutListingIt(t *testing.T) {
	root := &cobra.Command{Use: "revyl"}
	appOnly := &cobra.Command{Use: "list", Run: func(*cobra.Command, []string) {}}
	appOnly.Flags().String("app", "", "App name or ID")
	both := &cobra.Command{Use: "start", Run: func(*cobra.Command, []string) {}}
	both.Flags().String("app", "", "App UUID")
	both.Flags().String("app-id", "", "App ID")
	root.AddCommand(appOnly, both)

	acceptAppIDForAppFlags(root)

	if err := appOnly.ParseFlags([]string{"--app-id", "Shop"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := appOnly.Flags().GetString("app"); got != "Shop" {
		t.Fatalf("--app-id set --app to %q, want Shop", got)
	}
	if err := both.ParseFlags([]string{"--app-id", "a", "--app", "b"}); err != nil {
		t.Fatal(err)
	}
	if appID, _ := both.Flags().GetString("app-id"); appID != "a" {
		t.Fatalf("a command with its own --app-id read it as %q, want a", appID)
	}
	var names []string
	appOnly.Flags().VisitAll(func(flag *pflag.Flag) { names = append(names, flag.Name) })
	if strings.Join(names, ",") != "app" {
		t.Fatalf("flags listed = %v, want only app", names)
	}
}

func TestAppFlagsRefuseTwoDifferentAppsThroughAppAndAppID(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		want    string
		refused bool
	}{
		{[]string{"--app", "Shop", "--app-id", "Bank"}, "", true},
		{[]string{"--app-id", "Shop", "--app", "Bank"}, "", true},
		{[]string{"--app", "Shop", "--app-id", "Shop"}, "Shop", false},
		{[]string{"--app-id", "Shop"}, "Shop", false},
	} {
		cmd := &cobra.Command{Use: "list", Run: func(*cobra.Command, []string) {}}
		cmd.Flags().String("app", "", "App name or ID")
		acceptAppIDForAppFlags(cmd)

		err := cmd.ParseFlags(tc.args)

		if tc.refused {
			if err == nil || !strings.Contains(err.Error(), "--app and --app-id must name the same app") {
				t.Fatalf("%v parsed with err %v, want the same-app refusal", tc.args, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%v refused: %v", tc.args, err)
		}
		if got, _ := cmd.Flags().GetString("app"); got != tc.want {
			t.Fatalf("%v set --app to %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestRevylCommandsAcceptAppIDExceptOpenApp(t *testing.T) {
	acceptAppIDForAppFlags(rootCmd)

	for _, cmd := range []*cobra.Command{buildListCmd, buildUploadCmd} {
		if flag := cmd.Flags().Lookup("app-id"); flag == nil || flag.Name != "app" {
			t.Fatalf("%s --app-id = %v, want the --app flag", cmd.CommandPath(), flag)
		}
	}
	if deviceOpenAppCmd.Flags().Lookup("app-id") != nil {
		t.Fatal("device open-app accepted --app-id, but its --app names a system app")
	}
}

func TestTestRunNamesTheWayToRunSeveralTests(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "'revyl test list' shows your tests"},
		{[]string{"login", "checkout"}, "revyl test run takes one test, got 2; run each with its own 'revyl test run', or add them to a workflow and run 'revyl workflow run <workflow>'"},
	} {
		err := testRunCmd.Args(testRunCmd, tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("test run %v said %v, want %q", tc.args, err, tc.want)
		}
	}
	if err := testRunCmd.Args(testRunCmd, []string{"login"}); err != nil {
		t.Fatalf("test run login refused: %v", err)
	}
}

func TestDeviceExtractUnknownFlagSaysTheDescriptionIsTheArgument(t *testing.T) {
	err := deviceExtractCmd.FlagErrorFunc()(deviceExtractCmd, errors.New("unknown flag: --query"))
	if err == nil || err.Error() != `unknown flag: --query; say what to extract as the argument, for example: revyl device extract "the order total"` {
		t.Fatalf("device extract --query said %v", err)
	}
}

func TestDeviceStartResolvesAnAppNameBeforeUsingIt(t *testing.T) {
	withWorkingDirectory(t, t.TempDir())
	t.Setenv("REVYL_API_KEY", "test-api-key")
	const appID = "6f1d2c3b-4a5e-4f60-8a7b-9c0d1e2f3a4b"
	var mu sync.Mutex
	var later []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/apps/" && r.URL.Query().Get("search") == "Shop" {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{{"id": appID, "name": "Shop", "platform": "ios"}}, "total": 1, "page": 1, "page_size": 20, "total_pages": 1})
			return
		}
		mu.Lock()
		later = append(later, r.URL.String())
		mu.Unlock()
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	cmd := &cobra.Command{Use: "start"}
	cmd.SetContext(context.Background())
	cmd.Flags().AddFlagSet(deviceStartCmd.Flags())
	t.Cleanup(func() {
		for _, name := range []string{"app", "app-id", "json"} {
			flag := cmd.Flags().Lookup(name)
			_ = flag.Value.Set(flag.DefValue)
			flag.Changed = false
		}
	})
	if err := cmd.ParseFlags([]string{"--json", "--app", "Shop"}); err != nil {
		t.Fatal(err)
	}

	captureStdoutAndStderrSeparate(t, func() { _ = deviceStartCmd.RunE(cmd, nil) })

	mu.Lock()
	defer mu.Unlock()
	if len(later) == 0 || !strings.Contains(later[0], appID) {
		t.Fatalf("requests after the name lookup = %v, want the first to use app %s", later, appID)
	}
	for _, request := range later {
		if strings.Contains(request, "Shop") {
			t.Fatalf("request %s sent the app name instead of its ID", request)
		}
	}
}
