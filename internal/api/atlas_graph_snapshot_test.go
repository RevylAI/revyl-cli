package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

func atlasGraphServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{"build":"` + request.URL.Query().Get("build_id") + `","screens":37}`))
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func TestAtlasGraphReadsOfOneScopeShareOneRequestWithinASnapshotDirectory(t *testing.T) {
	t.Setenv(AtlasGraphSnapshotDirEnv, t.TempDir())
	server, requests := atlasGraphServer(t)
	query := AtlasQuery{AppID: "app-1", BuildID: "build-1"}

	var group sync.WaitGroup
	graphs := make([]AtlasResponse, 4)
	failures := make([]error, 4)
	for index := range graphs {
		group.Add(1)
		go func() {
			defer group.Done()
			graphs[index], failures[index] = NewClientWithBaseURL("test-key", server.URL).GetAtlasGraph(context.Background(), query)
		}()
	}
	group.Wait()
	later, err := NewClientWithBaseURL("test-key", server.URL).GetAtlasGraph(context.Background(), query)

	if err != nil {
		t.Fatal(err)
	}
	for index, failure := range failures {
		if failure != nil {
			t.Fatalf("read %d: %v", index, failure)
		}
		if graphs[index]["build"] != "build-1" || graphs[index]["screens"] != float64(37) {
			t.Fatalf("read %d returned %v", index, graphs[index])
		}
	}
	if later["build"] != "build-1" || later["screens"] != float64(37) {
		t.Fatalf("later read returned %v", later)
	}
	if count := requests.Load(); count != 1 {
		t.Fatalf("graph requests = %d, want 1", count)
	}
}

func TestAtlasGraphReadsOfDifferentScopesEachReachTheBackend(t *testing.T) {
	t.Setenv(AtlasGraphSnapshotDirEnv, t.TempDir())
	server, requests := atlasGraphServer(t)
	client := NewClientWithBaseURL("test-key", server.URL)

	first, err := client.GetAtlasGraph(context.Background(), AtlasQuery{AppID: "app-1", BuildID: "build-1"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.GetAtlasGraph(context.Background(), AtlasQuery{AppID: "app-1", BuildID: "build-2"})
	if err != nil {
		t.Fatal(err)
	}
	launched, err := client.GetAtlasGraph(context.Background(), AtlasQuery{AppID: "app-1", BuildID: "build-1", LaunchTerms: []string{"onboarding:done"}})
	if err != nil {
		t.Fatal(err)
	}

	if first["build"] != "build-1" || second["build"] != "build-2" || launched["build"] != "build-1" {
		t.Fatalf("reads returned %v, %v, %v", first, second, launched)
	}
	if count := requests.Load(); count != 3 {
		t.Fatalf("graph requests = %d, want 3", count)
	}
}

func TestAtlasGraphReadsWithoutASnapshotDirectoryAlwaysReachTheBackend(t *testing.T) {
	t.Setenv(AtlasGraphSnapshotDirEnv, "")
	server, requests := atlasGraphServer(t)
	client := NewClientWithBaseURL("test-key", server.URL)
	query := AtlasQuery{AppID: "app-1", BuildID: "build-1"}

	for range 2 {
		if _, err := client.GetAtlasGraph(context.Background(), query); err != nil {
			t.Fatal(err)
		}
	}

	if count := requests.Load(); count != 2 {
		t.Fatalf("graph requests = %d, want 2", count)
	}
}
