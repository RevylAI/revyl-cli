package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func serveArtifactDetail(detail map[string]interface{}, revisions ...interface{}) func(w http.ResponseWriter, r *http.Request, body []byte) bool {
	return func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+artifactFixtureID:
			writeArtifactFixtureJSON(w, http.StatusOK, detail)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+artifactFixtureID+"/revisions":
			writeArtifactFixtureJSON(w, http.StatusOK, map[string]interface{}{"items": revisions})
		default:
			return false
		}
		return true
	}
}

func TestArtifactOpenOpensTheArtifactPageOnlyInATerminal(t *testing.T) {
	latest := artifactHTMLRevision(artifactFixtureRevision2, 9, []interface{}{artifactFixtureFrameHTML, "Summary", artifactFixtureHTMLBody, "text/html"})
	latest["display_revision_number"] = 3
	older := artifactHTMLRevision(artifactFixtureRevision1, 4, []interface{}{artifactFixtureFrameHTML, "Summary", artifactFixtureHTMLBody, "text/html"})
	older["display_revision_number"] = 2
	newArtifactFixtureBackend(t, serveArtifactDetail(artifactDetailJSON("html", latest), latest, older))
	t.Setenv("REVYL_APP_URL", "https://app.example.test")
	var openedURLs []string
	restoreOpen, restoreTerminal := artifactOpenBrowserFn, artifactIsTerminalFn
	t.Cleanup(func() { artifactOpenBrowserFn, artifactIsTerminalFn = restoreOpen, restoreTerminal })
	artifactOpenBrowserFn = func(link string) error { openedURLs = append(openedURLs, link); return nil }
	base := "https://app.example.test/artifacts/" + artifactFixtureID

	cases := []struct {
		name     string
		terminal bool
		args     []string
		wantURL  string
		wantOpen bool
	}{
		{"terminal opens the latest page", true, nil, base, true},
		{"no-open only prints", true, []string{"--no-open"}, base, false},
		{"piped output only prints", false, nil, base, false},
		{"revision number pins the page", false, []string{"--revision", "2"}, base + "/revisions/" + artifactFixtureRevision1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			openedURLs = nil
			artifactIsTerminalFn = func(io.Writer) bool { return tc.terminal }
			out, err := runArtifactCommand(t, append([]string{"open", artifactFixtureID, "--json"}, tc.args...)...)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			var result struct {
				Contract string `json:"contract"`
				URL      string `json:"url"`
				Opened   bool   `json:"opened"`
			}
			if err := json.Unmarshal([]byte(out), &result); err != nil {
				t.Fatalf("open output is not JSON: %v\n%s", err, out)
			}
			if result.Contract != "revyl_artifact_open.v1" || result.URL != tc.wantURL || result.Opened != tc.wantOpen {
				t.Fatalf("open = %+v, want url %s opened %v", result, tc.wantURL, tc.wantOpen)
			}
			if tc.wantOpen != (len(openedURLs) == 1 && openedURLs[0] == tc.wantURL) {
				t.Fatalf("browser opened %v", openedURLs)
			}
		})
	}

	_, err := runArtifactCommand(t, "link", artifactFixtureID, "--revision", "7")
	if err == nil || !strings.Contains(err.Error(), "revyl artifact revisions") {
		t.Fatalf("link --revision 7 error = %v, want a pointer to the revisions list", err)
	}
}

func TestArtifactGetSummarizesABoardAndWhatItRestsOn(t *testing.T) {
	revision := artifactHTMLRevision(artifactFixtureRevision1, 1,
		[]interface{}{artifactFixtureFrameHTML, "Summary", artifactFixtureHTMLBody, "text/html"},
		[]interface{}{artifactFixtureFrameJSON, "Detail", artifactFixtureHTMLBody, "text/html"})
	frames := revision["document"].(map[string]interface{})["frames"].([]interface{})
	frames[0].(map[string]interface{})["data"] = artifactBlobJSON([]byte("{}"), "application/json")
	serve := serveArtifactDetail(artifactDetailJSON("html", revision))
	newArtifactFixtureBackend(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.URL.Path == "/api/v1/artifacts/"+artifactFixtureID+"/revisions/"+artifactFixtureRevision1+"/evidence" {
			writeArtifactFixtureJSON(w, http.StatusOK, []interface{}{
				map[string]interface{}{"id": artifactFixtureUpload, "source": "atlas", "title": "Home", "source_url": "/apps/x/atlas"},
			})
			return true
		}
		return serve(w, r, body)
	})

	out, err := runArtifactCommand(t, "get", artifactFixtureID, "--json")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	var summary artifactSummary
	if err := json.Unmarshal([]byte(out), &summary); err != nil {
		t.Fatalf("get output is not JSON: %v\n%s", err, out)
	}
	if summary.Contract != "revyl_artifact.v1" || summary.RendersAs != "board" || summary.Title != "Release review" || summary.LatestRevisionID != artifactFixtureRevision1 {
		t.Fatalf("summary = %+v", summary)
	}
	if p := summary.Provenance; p == nil || p.Frames != 2 || p.FramesWithCapturedData != 1 || p.CitedCaptures == nil || *p.CitedCaptures != 1 {
		t.Fatalf("provenance = %+v", summary.Provenance)
	}
}

func TestArtifactDownloadSavesFilesAndPagePDFsWithoutOverwriting(t *testing.T) {
	content := []byte("clip bytes")
	fileRevision := map[string]interface{}{
		"id": artifactFixtureRevision1, "artifact_id": artifactFixtureID, "revision_number": 1, "actor_type": "user", "source": "cli", "summary": "", "created_at": "2026-11-30T10:00:00Z",
		"document": map[string]interface{}{"kind": "file", "version": 1, "filename": "capture.mp4", "verified_content_type": "video/mp4", "verified_byte_size": len(content), "render_tier": "video", "blob": map[string]interface{}{"key": "k", "sha256": artifactSHA(content), "size_bytes": len(content), "content_type": "video/mp4"}},
	}
	backend, _ := newArtifactFixtureBackend(t, serveArtifactDetail(artifactDetailJSON("file", fileRevision)))
	backend.blobs["/api/v1/artifacts/"+artifactFixtureID+"/revisions/"+artifactFixtureRevision1+"/blobs/"+artifactSHA(content)] = content
	dir := t.TempDir()

	out, err := runArtifactCommand(t, "download", artifactFixtureID, "-o", dir, "--json")
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	var result struct {
		Path      string `json:"path"`
		Format    string `json:"format"`
		SizeBytes int    `json:"size_bytes"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("download output is not JSON: %v\n%s", err, out)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "capture.mp4")); result.Path != filepath.Join(dir, "capture.mp4") || result.Format != "file" || !bytes.Equal(got, content) {
		t.Fatalf("download = %+v, file %q", result, got)
	}
	if _, err := runArtifactCommand(t, "download", artifactFixtureID, "-o", dir); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("second download error = %v, want a refusal to overwrite", err)
	}

	pdf := []byte("%PDF-1.7 page")
	page := artifactHTMLRevision(artifactFixtureRevision1, 1, []interface{}{artifactFixtureFrameJSON, "Release review", artifactFixtureJSONBody, "application/json"})
	serve := serveArtifactDetail(artifactDetailJSON("html", page))
	var pdfRevision string
	newArtifactFixtureBackend(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.URL.Path == "/api/v1/chat/artifacts/"+artifactFixtureID+"/pdf" {
			pdfRevision = r.URL.Query().Get("revision_id")
			_, _ = w.Write(pdf)
			return true
		}
		return serve(w, r, body)
	})
	if _, err := runArtifactCommand(t, "download", artifactFixtureID, "-o", dir); err == nil || !strings.Contains(err.Error(), "--pdf") {
		t.Fatalf("download of a page without --pdf error = %v, want a pointer to --pdf", err)
	}
	if _, err := runArtifactCommand(t, "download", artifactFixtureID, "--pdf", "-o", dir); err != nil {
		t.Fatalf("download --pdf: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "release-review.pdf")); !bytes.Equal(got, pdf) || pdfRevision != artifactFixtureRevision1 {
		t.Fatalf("pdf = %q for revision %q", got, pdfRevision)
	}
}

func TestArtifactLinksWarnOnlyWhenTheAppIsLoopbackAndTheBackendIsNot(t *testing.T) {
	for _, tc := range []struct {
		appURL, backendURL string
		warn               bool
	}{
		{"http://localhost:3000", "https://backend.example.test", true},
		{"http://127.0.0.1:3000", "https://backend.example.test", true},
		{"http://localhost:3000", "http://localhost:8000", false},
		{"https://app.example.test", "https://backend.example.test", false},
	} {
		if warned := loopbackArtifactLinkWarning(tc.appURL, tc.backendURL) != ""; warned != tc.warn {
			t.Errorf("app %s with backend %s: warned %v, want %v", tc.appURL, tc.backendURL, warned, tc.warn)
		}
	}
}
