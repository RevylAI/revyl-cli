package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/revyl/cli/internal/api"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func TestAtlasExactAppIDReadsGraphBesideTheAppLookup(t *testing.T) {
	const appID = "55555555-5555-4555-8555-555555555555"
	graphRequested := make(chan struct{})
	var markGraphRequested sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/apps/" + appID:
			select {
			case <-graphRequested:
			case <-time.After(5 * time.Second):
				t.Error("the app lookup gated the Atlas graph read")
			}
			_ = json.NewEncoder(w).Encode(api.App{ID: appID, Name: "Vault", Platform: "ios", DefaultBranchID: "66666666-6666-4666-8666-666666666666"})
		case "/api/v1/atlas/v2/apps/" + appID + "/graph":
			markGraphRequested.Do(func() { close(graphRequested) })
			graph := atlasContractFixture()
			graph["app_id"] = appID
			_ = json.NewEncoder(w).Encode(graph)
		default:
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := api.NewClientWithBaseURL("test", server.URL)
	var summary map[string]interface{}
	cmd := &cobra.Command{Use: "graph", SilenceUsage: true, SilenceErrors: true, RunE: func(cmd *cobra.Command, _ []string) error {
		query, app, err := atlasQueryFor(cmd, client)
		if err != nil {
			return err
		}
		graph, err := client.GetAtlasGraph(cmd.Context(), query)
		if err != nil {
			return err
		}
		summary = atlasAppSummary(app, graph)
		return nil
	}}
	cmd.SetContext(context.Background())
	addAtlasScopeFlags(cmd, true)
	addAtlasOutputFlags(cmd)
	cmd.Flags().VisitAll(func(flag *pflag.Flag) {
		value := flag.Value.String()
		t.Cleanup(func() { _ = flag.Value.Set(value) })
	})
	cmd.SetArgs([]string{"--app", appID})

	err := cmd.Execute()

	if err != nil {
		t.Fatal(err)
	}
	if summary["id"] != appID || summary["name"] != "Vault" || summary["platform"] != "ios" {
		t.Fatalf("app summary lost the looked-up app: %v", summary)
	}
}
