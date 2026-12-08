package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/revyl/cli/internal/toolcatalog"
)

const (
	artifactFixtureID        = "a0000000-0000-4000-8000-000000000001"
	artifactFixtureRevision1 = "b0000000-0000-4000-8000-000000000001"
	artifactFixtureRevision2 = "b0000000-0000-4000-8000-000000000002"
	artifactFixtureFrameHTML = "c0000000-0000-4000-8000-000000000001"
	artifactFixtureFrameJSON = "c0000000-0000-4000-8000-000000000002"
	artifactFixtureUpload    = "d0000000-0000-4000-8000-000000000001"
)

type artifactFixtureRequest struct {
	method, path string
	header       http.Header
	body         []byte
}

type artifactFixtureBackend struct {
	mu       sync.Mutex
	requests []artifactFixtureRequest
	blobs    map[string][]byte
	handle   func(w http.ResponseWriter, r *http.Request, body []byte) bool
}

func (b *artifactFixtureBackend) recorded(method, path string) []artifactFixtureRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	matches := []artifactFixtureRequest{}
	for _, request := range b.requests {
		if request.method == method && request.path == path {
			matches = append(matches, request)
		}
	}
	return matches
}

func artifactSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func artifactBlobJSON(data []byte, contentType string) map[string]interface{} {
	sha := artifactSHA(data)
	return map[string]interface{}{"key": "artifacts/scope/" + artifactFixtureID + "/" + sha, "sha256": sha, "size_bytes": len(data), "content_type": contentType}
}

func artifactHTMLRevision(revisionID string, number int, frames ...[]interface{}) map[string]interface{} {
	documentFrames := []interface{}{}
	for _, frame := range frames {
		documentFrames = append(documentFrames, map[string]interface{}{"id": frame[0], "title": frame[1], "blob": artifactBlobJSON(frame[2].([]byte), frame[3].(string))})
	}
	return map[string]interface{}{
		"id": revisionID, "artifact_id": artifactFixtureID, "revision_number": number, "actor_type": "user", "source": "ui",
		"summary": "", "created_at": "2026-11-30T10:00:00Z",
		"document": map[string]interface{}{"kind": "html", "version": 1, "frames": documentFrames},
	}
}

func artifactDetailJSON(kind string, revision map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"artifact": map[string]interface{}{
			"id": artifactFixtureID, "kind": kind, "visibility": "private", "title": "Release review",
			"latest_revision_id": revision["id"], "created_at": "2026-11-30T10:00:00Z", "updated_at": "2026-11-30T10:00:00Z",
		},
		"latest_revision": revision,
	}
}

func newArtifactFixtureBackend(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, body []byte) bool) (*artifactFixtureBackend, *httptest.Server) {
	t.Helper()
	backend := &artifactFixtureBackend{blobs: map[string][]byte{}, handle: handle}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		backend.mu.Lock()
		backend.requests = append(backend.requests, artifactFixtureRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: body})
		blob, isBlob := backend.blobs[r.URL.Path]
		backend.mu.Unlock()
		if r.Method == http.MethodGet && isBlob {
			_, _ = w.Write(blob)
			return
		}
		if backend.handle != nil && backend.handle(w, r, body) {
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("REVYL_API_KEY", "fixture-key")
	t.Setenv("REVYL_BACKEND_URL", server.URL)
	t.Setenv("REVYL_AGENT_RUN_ID", "")
	return backend, server
}

func writeArtifactFixtureJSON(w http.ResponseWriter, status int, value interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func runArtifactCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return runStructureCommand(t, newArtifactCommand(), args...)
}

var (
	artifactFixtureHTMLBody = []byte("<main class=\"rv-screen\"><h1>Release review</h1></main>\n")
	artifactFixtureJSONBody = []byte("{\"kind\":\"page\",\"blocks\":[]}\n")
)

// passingArtifactValidation answers a validate request with a pass for every
// frame, as a validator would for plain HTML.
func passingArtifactValidation(t *testing.T, body []byte) map[string]interface{} {
	t.Helper()
	var request struct {
		Frames []struct {
			ID   string `json:"id"`
			HTML string `json:"html"`
		} `json:"frames"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Errorf("validate request is not JSON: %v", err)
	}
	frames := []interface{}{}
	for _, frame := range request.Frames {
		frames = append(frames, map[string]interface{}{"id": frame.ID, "status": "pass", "html": frame.HTML, "diagnostics": []interface{}{}, "evidence_used": []interface{}{}, "queries": map[string]interface{}{}, "results": map[string]interface{}{}, "captured_at": "2026-11-30T00:00:00Z"})
	}
	return map[string]interface{}{"kit_version": 2, "status": "pass", "counts": map[string]int{"error": 0, "warning": 0, "info": 0}, "frames": frames, "repair": "No problems to fix."}
}

// pulledArtifactFixture serves revision 1 of an html artifact with one HTML
// frame and one legacy JSON frame, and pulls it into a temporary folder.
func pulledArtifactFixture(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, body []byte) bool) (*artifactFixtureBackend, string) {
	t.Helper()
	revision := artifactHTMLRevision(artifactFixtureRevision1, 1,
		[]interface{}{artifactFixtureFrameHTML, "Summary", artifactFixtureHTMLBody, "text/html"},
		[]interface{}{artifactFixtureFrameJSON, "Legacy page", artifactFixtureJSONBody, "application/json"},
	)
	backend, _ := newArtifactFixtureBackend(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+artifactFixtureID {
			writeArtifactFixtureJSON(w, http.StatusOK, artifactDetailJSON("html", revision))
			return true
		}
		if handle != nil && handle(w, r, body) {
			return true
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/validate" {
			writeArtifactFixtureJSON(w, http.StatusOK, passingArtifactValidation(t, body))
			return true
		}
		return false
	})
	blobPath := "/api/v1/artifacts/" + artifactFixtureID + "/revisions/" + artifactFixtureRevision1 + "/blobs/"
	backend.blobs[blobPath+artifactSHA(artifactFixtureHTMLBody)] = artifactFixtureHTMLBody
	backend.blobs[blobPath+artifactSHA(artifactFixtureJSONBody)] = artifactFixtureJSONBody
	dir := filepath.Join(t.TempDir(), "review")
	if _, err := runArtifactCommand(t, "pull", artifactFixtureID, dir, "--json"); err != nil {
		t.Fatalf("pull: %v", err)
	}
	return backend, dir
}

func readArtifactFixtureFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestArtifactPullWritesFramesManifestAndBaseMarker(t *testing.T) {
	_, dir := pulledArtifactFixture(t, nil)

	if got := readArtifactFixtureFile(t, filepath.Join(dir, "frames", artifactFixtureFrameHTML+".html")); !bytes.Equal(got, artifactFixtureHTMLBody) {
		t.Fatalf("html frame = %q", got)
	}
	if got := readArtifactFixtureFile(t, filepath.Join(dir, "frames", artifactFixtureFrameJSON+".json")); !bytes.Equal(got, artifactFixtureJSONBody) {
		t.Fatalf("json frame = %q", got)
	}
	var manifest, base artifactManifest
	if err := json.Unmarshal(readArtifactFixtureFile(t, filepath.Join(dir, "manifest.json")), &manifest); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(readArtifactFixtureFile(t, filepath.Join(dir, ".revyl-artifact-base")), &base); err != nil {
		t.Fatal(err)
	}
	if manifest.Contract != "revyl_artifact_manifest.v1" || manifest.ArtifactID != artifactFixtureID || manifest.Kind != "html" || manifest.Title != "Release review" || manifest.Visibility != "private" || manifest.RevisionID != artifactFixtureRevision1 || manifest.RevisionNumber != 1 {
		t.Fatalf("manifest = %+v", manifest)
	}
	if len(manifest.Frames) != 2 || manifest.Frames[0].ContentType != "text/html" || manifest.Frames[1].Path != "frames/"+artifactFixtureFrameJSON+".json" {
		t.Fatalf("manifest frames = %+v", manifest.Frames)
	}
	if base.Contract != "revyl_artifact_base.v1" || base.RevisionID != artifactFixtureRevision1 || base.Frames[0].Sha256 != artifactSHA(artifactFixtureHTMLBody) || base.Frames[1].Sha256 != artifactSHA(artifactFixtureJSONBody) {
		t.Fatalf("base marker = %+v", base)
	}
}

func TestArtifactPullThatFailsMidDownloadLeavesNoFolderAndCanBeRetried(t *testing.T) {
	revision := artifactHTMLRevision(artifactFixtureRevision1, 1,
		[]interface{}{artifactFixtureFrameHTML, "Summary", artifactFixtureHTMLBody, "text/html"},
		[]interface{}{artifactFixtureFrameJSON, "Legacy page", artifactFixtureJSONBody, "application/json"},
	)
	blobPath := "/api/v1/artifacts/" + artifactFixtureID + "/revisions/" + artifactFixtureRevision1 + "/blobs/"
	backend, _ := newArtifactFixtureBackend(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+artifactFixtureID:
			writeArtifactFixtureJSON(w, http.StatusOK, artifactDetailJSON("html", revision))
		case r.Method == http.MethodGet && r.URL.Path == blobPath+artifactSHA(artifactFixtureJSONBody):
			writeArtifactFixtureJSON(w, http.StatusNotFound, map[string]interface{}{"detail": map[string]string{"code": "invalid_blob", "message": "Blob does not belong to this organization"}})
		default:
			return false
		}
		return true
	})
	backend.blobs[blobPath+artifactSHA(artifactFixtureHTMLBody)] = artifactFixtureHTMLBody
	dir := filepath.Join(t.TempDir(), "review")

	if _, err := runArtifactCommand(t, "pull", artifactFixtureID, dir, "--json"); err == nil {
		t.Fatal("pull succeeded with a blob the server refuses")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed pull left %s behind: %v", dir, err)
	}

	backend.mu.Lock()
	backend.blobs[blobPath+artifactSHA(artifactFixtureJSONBody)] = artifactFixtureJSONBody
	backend.mu.Unlock()
	if _, err := runArtifactCommand(t, "pull", artifactFixtureID, dir, "--json"); err != nil {
		t.Fatalf("retried pull: %v", err)
	}
	if got := readArtifactFixtureFile(t, filepath.Join(dir, "frames", artifactFixtureFrameJSON+".json")); !bytes.Equal(got, artifactFixtureJSONBody) {
		t.Fatalf("json frame = %q", got)
	}
}

func TestArtifactPullSurvivesAnHTMLRewritingCDNAndNamesAMismatch(t *testing.T) {
	revision := artifactHTMLRevision(artifactFixtureRevision1, 1,
		[]interface{}{artifactFixtureFrameHTML, "Summary", artifactFixtureHTMLBody, "text/html"},
	)
	blobPath := "/api/v1/artifacts/" + artifactFixtureID + "/revisions/" + artifactFixtureRevision1 + "/blobs/" + artifactSHA(artifactFixtureHTMLBody)
	rewriteAlways := false
	newArtifactFixtureBackend(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+artifactFixtureID:
			writeArtifactFixtureJSON(w, http.StatusOK, artifactDetailJSON("html", revision))
		case r.Method == http.MethodGet && r.URL.Path == blobPath:
			served := artifactFixtureHTMLBody
			if rewriteAlways || strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				served = append(append([]byte{}, served...), []byte(`<script defer src="https://beacon.example/beacon.js"></script>`)...)
			}
			_, _ = w.Write(served)
		default:
			return false
		}
		return true
	})

	dir := filepath.Join(t.TempDir(), "review")
	if _, err := runArtifactCommand(t, "pull", artifactFixtureID, dir, "--json"); err != nil {
		t.Fatalf("pull through a CDN that rewrites compressible HTML: %v", err)
	}
	if got := readArtifactFixtureFile(t, filepath.Join(dir, "frames", artifactFixtureFrameHTML+".html")); !bytes.Equal(got, artifactFixtureHTMLBody) {
		t.Fatalf("html frame = %q", got)
	}

	rewriteAlways = true
	output, err := runArtifactCommand(t, "pull", artifactFixtureID, filepath.Join(t.TempDir(), "again"), "--json")
	if err == nil {
		t.Fatal("pull accepted a rewritten blob")
	}
	var envelope artifactErrorJSON
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("error envelope %q: %v", output, err)
	}
	want := fmt.Sprintf("expected %d bytes", len(artifactFixtureHTMLBody))
	if envelope.ErrorCode != "blob_mismatch" || !strings.Contains(envelope.Error, want) || !strings.Contains(envelope.Error, "received ") || envelope.NextStep == "" {
		t.Fatalf("envelope = %+v", envelope)
	}
}

func TestArtifactPushSendsOnlyChangedFramesAgainstTheBaseRevision(t *testing.T) {
	edited := []byte("<main class=\"rv-screen\"><h1>Release review, edited</h1></main>\n")
	backend, dir := pulledArtifactFixture(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/artifacts/"+artifactFixtureID+"/revisions" {
			return false
		}
		writeArtifactFixtureJSON(w, http.StatusCreated, artifactHTMLRevision(artifactFixtureRevision2, 2,
			[]interface{}{artifactFixtureFrameHTML, "Summary", edited, "text/html"},
			[]interface{}{artifactFixtureFrameJSON, "Legacy page", artifactFixtureJSONBody, "application/json"},
		))
		return true
	})
	if err := os.WriteFile(filepath.Join(dir, "frames", artifactFixtureFrameHTML+".html"), edited, 0o644); err != nil {
		t.Fatal(err)
	}

	stdout, err := runArtifactCommand(t, "push", dir, "--json")
	if err != nil {
		t.Fatalf("push: %v", err)
	}

	posts := backend.recorded(http.MethodPost, "/api/v1/artifacts/"+artifactFixtureID+"/revisions")
	if len(posts) != 1 {
		t.Fatalf("revision posts = %d", len(posts))
	}
	var sent map[string]interface{}
	if err := json.Unmarshal(posts[0].body, &sent); err != nil {
		t.Fatal(err)
	}
	if sent["expected_latest_revision_id"] != artifactFixtureRevision1 || sent["source"] != "cli" {
		t.Fatalf("revision request = %v", sent)
	}
	for _, key := range []string{"visibility", "title", "agent_run_id"} {
		if _, present := sent[key]; present {
			t.Errorf("push sent %s without a change", key)
		}
	}
	frames := sent["frames"].([]interface{})
	changed, carried := frames[0].(map[string]interface{}), frames[1].(map[string]interface{})
	if changed["html"] != string(edited) || changed["carry_sha256"] != nil {
		t.Fatalf("changed frame = %v", changed)
	}
	if carried["carry_sha256"] != artifactSHA(artifactFixtureJSONBody) || carried["html"] != nil {
		t.Fatalf("carried frame = %v", carried)
	}
	var result map[string]interface{}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("stdout is not JSON: %q", stdout)
	}
	if result["pushed"] != true || result["revision_id"] != artifactFixtureRevision2 || result["frames_changed"] != float64(1) || result["frames_carried"] != float64(1) {
		t.Fatalf("push result = %v", result)
	}
	var base artifactManifest
	if err := json.Unmarshal(readArtifactFixtureFile(t, filepath.Join(dir, ".revyl-artifact-base")), &base); err != nil {
		t.Fatal(err)
	}
	if base.RevisionID != artifactFixtureRevision2 || base.Frames[0].Sha256 != artifactSHA(edited) {
		t.Fatalf("base marker after push = %+v", base)
	}

	stdout, err = runArtifactCommand(t, "push", dir, "--json")
	if err != nil || !strings.Contains(stdout, "\"pushed\": false") || !strings.Contains(stdout, "\"display_revision_number\"") {
		t.Fatalf("second push should find nothing to send: %v %s", err, stdout)
	}
	if posts := backend.recorded(http.MethodPost, "/api/v1/artifacts/"+artifactFixtureID+"/revisions"); len(posts) != 1 {
		t.Fatalf("an unchanged folder was pushed again")
	}
}

func TestArtifactPullWritesAChatPageAsHTMLAndPushCarriesItsEnvelope(t *testing.T) {
	const sourceID, observationID = "e0000000-0000-4000-8000-000000000001", "f0000000-0000-4000-8000-000000000001"
	envelope := []byte(`{"kind":"atlas_page","version":1,"kit_version":2,"page":{"id":"` + artifactFixtureID + `","title":"Checkout","summary":"",` +
		`"queries":{"brief":{"tool":"atlas.brief","arguments":{"app":"a1000000-0000-4000-8000-000000000001"}}},` +
		`"html":"<rv-screen ev=\"` + sourceID + `\"></rv-screen>"},"document_html":"<html></html>","captured_at":"2026-11-30T10:00:00Z",` +
		`"sources":[{"id":"` + sourceID + `","source":"atlas","title":"Cart","app_id":"a1000000-0000-4000-8000-000000000001","observation_id":"` + observationID + `"}]}`)
	edited := []byte("<main class=\"rv-screen\"><h1>Release review, edited</h1></main>\n")
	backend, _ := newArtifactFixtureBackend(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+artifactFixtureID:
			writeArtifactFixtureJSON(w, http.StatusOK, artifactDetailJSON("html", artifactHTMLRevision(artifactFixtureRevision1, 1,
				[]interface{}{artifactFixtureFrameHTML, "Summary", artifactFixtureHTMLBody, "text/html"},
				[]interface{}{artifactFixtureFrameJSON, "Checkout", envelope, "application/json"},
			)))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/validate":
			writeArtifactFixtureJSON(w, http.StatusOK, passingArtifactValidation(t, body))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/"+artifactFixtureID+"/revisions":
			writeArtifactFixtureJSON(w, http.StatusCreated, artifactHTMLRevision(artifactFixtureRevision2, 2,
				[]interface{}{artifactFixtureFrameHTML, "Summary", edited, "text/html"},
				[]interface{}{artifactFixtureFrameJSON, "Checkout", envelope, "application/json"},
			))
		default:
			return false
		}
		return true
	})
	blobPath := "/api/v1/artifacts/" + artifactFixtureID + "/revisions/" + artifactFixtureRevision1 + "/blobs/"
	backend.blobs[blobPath+artifactSHA(artifactFixtureHTMLBody)] = artifactFixtureHTMLBody
	backend.blobs[blobPath+artifactSHA(envelope)] = envelope
	dir := filepath.Join(t.TempDir(), "review")

	if _, err := runArtifactCommand(t, "pull", artifactFixtureID, dir, "--json"); err != nil {
		t.Fatalf("pull: %v", err)
	}

	page := string(readArtifactFixtureFile(t, filepath.Join(dir, "frames", artifactFixtureFrameJSON+".html")))
	if page != `<rv-screen ev="`+observationID+`"></rv-screen>` {
		t.Fatalf("converted page = %q", page)
	}
	if _, err := os.Stat(filepath.Join(dir, "frames", artifactFixtureFrameJSON+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pull also left the envelope behind: %v", err)
	}
	var queries map[string]map[string]interface{}
	if err := json.Unmarshal(readArtifactFixtureFile(t, filepath.Join(dir, "frames", artifactFixtureFrameJSON+".queries.json")), &queries); err != nil {
		t.Fatal(err)
	}
	if queries["brief"]["tool"] != "atlas.brief" {
		t.Fatalf("queries = %v", queries)
	}
	var manifest artifactManifest
	if err := json.Unmarshal(readArtifactFixtureFile(t, filepath.Join(dir, "manifest.json")), &manifest); err != nil {
		t.Fatal(err)
	}
	if frame := manifest.Frames[1]; frame.ContentType != "text/html" || frame.Path != "frames/"+artifactFixtureFrameJSON+".html" {
		t.Fatalf("converted manifest frame = %+v", frame)
	}

	if err := os.WriteFile(filepath.Join(dir, "frames", artifactFixtureFrameHTML+".html"), edited, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runArtifactCommand(t, "push", dir, "--json"); err != nil {
		t.Fatalf("push: %v", err)
	}
	var sent struct {
		Frames []map[string]interface{} `json:"frames"`
	}
	if err := json.Unmarshal(backend.recorded(http.MethodPost, "/api/v1/artifacts/"+artifactFixtureID+"/revisions")[0].body, &sent); err != nil {
		t.Fatal(err)
	}
	if carried := sent.Frames[1]; carried["carry_sha256"] != artifactSHA(envelope) || carried["html"] != nil {
		t.Fatalf("unchanged converted frame = %v", carried)
	}
	stdout, err := runArtifactCommand(t, "push", dir, "--json")
	if err != nil || !strings.Contains(stdout, "\"pushed\": false") {
		t.Fatalf("the pushed folder should match its new revision: %v %s", err, stdout)
	}
}

func TestArtifactPushConflictKeepsLocalFilesAndAsksToPullAgain(t *testing.T) {
	_, dir := pulledArtifactFixture(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/artifacts/"+artifactFixtureID+"/revisions" {
			return false
		}
		writeArtifactFixtureJSON(w, http.StatusConflict, map[string]interface{}{"code": "revision_conflict", "message": "The artifact has a newer revision", "latest_revision_id": artifactFixtureRevision2})
		return true
	})
	framePath := filepath.Join(dir, "frames", artifactFixtureFrameHTML+".html")
	edited := []byte("<p>local edit</p>\n")
	if err := os.WriteFile(framePath, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	manifestBefore := readArtifactFixtureFile(t, filepath.Join(dir, "manifest.json"))
	baseBefore := readArtifactFixtureFile(t, filepath.Join(dir, ".revyl-artifact-base"))

	stdout, err := runArtifactCommand(t, "push", dir, "--json")

	if err == nil {
		t.Fatal("a conflicting push must exit non-zero")
	}
	var envelope artifactErrorJSON
	if jsonErr := json.Unmarshal([]byte(stdout), &envelope); jsonErr != nil {
		t.Fatalf("stdout is not JSON: %q", stdout)
	}
	if envelope.Success || envelope.ErrorCode != "revision_conflict" || envelope.LatestRevisionID != artifactFixtureRevision2 || !strings.Contains(envelope.NextStep, "revyl artifact pull "+artifactFixtureID) {
		t.Fatalf("conflict envelope = %+v", envelope)
	}
	if !bytes.Equal(readArtifactFixtureFile(t, framePath), edited) ||
		!bytes.Equal(readArtifactFixtureFile(t, filepath.Join(dir, "manifest.json")), manifestBefore) ||
		!bytes.Equal(readArtifactFixtureFile(t, filepath.Join(dir, ".revyl-artifact-base")), baseBefore) {
		t.Fatal("a conflicting push changed local files")
	}

	stdout, err = runArtifactCommand(t, "pull", artifactFixtureID, dir, "--json")
	if err == nil || !strings.Contains(stdout, "\"error_code\": \"local_changes\"") {
		t.Fatalf("pull over local edits must refuse: %v %s", err, stdout)
	}
	if !bytes.Equal(readArtifactFixtureFile(t, framePath), edited) {
		t.Fatal("a refused pull overwrote a local edit")
	}
}

func TestArtifactUploadFollowsSingleAndMultipartGrants(t *testing.T) {
	content := []byte("0123456789")
	for _, mode := range []string{"single", "multipart"} {
		t.Run(mode, func(t *testing.T) {
			var server *httptest.Server
			backend, server := newArtifactFixtureBackend(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/uploads":
					grant := map[string]interface{}{"upload_id": artifactFixtureUpload, "expires_at": "2026-11-30T11:00:00Z"}
					if mode == "single" {
						grant["single"] = map[string]interface{}{"url": server.URL + "/storage/single", "headers": map[string]string{"Content-Type": "text/plain", "x-amz-meta-declared-sha256": artifactSHA(content)}}
					} else {
						grant["multipart"] = map[string]interface{}{"multipart_upload_id": "mpu-1", "part_size_bytes": 4, "part_urls": []string{server.URL + "/storage/part/1", server.URL + "/storage/part/2", server.URL + "/storage/part/3"}}
					}
					writeArtifactFixtureJSON(w, http.StatusCreated, grant)
				case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/storage/"):
					w.Header().Set("ETag", fmt.Sprintf("\"etag-%s\"", filepath.Base(r.URL.Path)))
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/uploads/"+artifactFixtureUpload+"/complete":
					sha := artifactSHA(content)
					writeArtifactFixtureJSON(w, http.StatusOK, map[string]interface{}{"file": map[string]interface{}{
						"kind": "file", "version": 1, "filename": "notes.txt", "verified_content_type": "application/octet-stream", "verified_byte_size": len(content), "render_tier": "download",
						"blob": map[string]interface{}{"key": "artifacts/scope/org/" + sha, "sha256": sha, "size_bytes": len(content), "content_type": "application/octet-stream"},
					}})
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts":
					writeArtifactFixtureJSON(w, http.StatusCreated, map[string]interface{}{
						"artifact":        map[string]interface{}{"id": artifactFixtureID, "kind": "file", "visibility": "private", "title": "notes.txt", "created_at": "2026-11-30T10:00:00Z", "updated_at": "2026-11-30T10:00:00Z"},
						"latest_revision": map[string]interface{}{"id": artifactFixtureRevision1, "artifact_id": artifactFixtureID, "revision_number": 1, "actor_type": "user", "source": "cli", "summary": "", "created_at": "2026-11-30T10:00:00Z", "document": map[string]interface{}{"kind": "file", "version": 1, "filename": "notes.txt", "verified_content_type": "application/octet-stream", "verified_byte_size": len(content), "render_tier": "download", "blob": map[string]interface{}{"key": "k", "sha256": artifactSHA(content), "size_bytes": len(content), "content_type": "application/octet-stream"}}},
					})
				default:
					return false
				}
				return true
			})
			path := filepath.Join(t.TempDir(), "notes.txt")
			if err := os.WriteFile(path, content, 0o644); err != nil {
				t.Fatal(err)
			}

			stdout, err := runArtifactCommand(t, "upload", path, "--json")
			if err != nil {
				t.Fatalf("upload: %v", err)
			}

			var grantRequest map[string]interface{}
			_ = json.Unmarshal(backend.recorded(http.MethodPost, "/api/v1/artifacts/uploads")[0].body, &grantRequest)
			if grantRequest["sha256"] != artifactSHA(content) || grantRequest["size_bytes"] != float64(len(content)) || grantRequest["filename"] != "notes.txt" {
				t.Fatalf("grant request = %v", grantRequest)
			}
			var complete map[string]interface{}
			_ = json.Unmarshal(backend.recorded(http.MethodPost, "/api/v1/artifacts/uploads/"+artifactFixtureUpload+"/complete")[0].body, &complete)
			if mode == "single" {
				puts := backend.recorded(http.MethodPut, "/storage/single")
				if len(puts) != 1 || !bytes.Equal(puts[0].body, content) || puts[0].header.Get("X-Amz-Meta-Declared-Sha256") != artifactSHA(content) {
					t.Fatalf("single PUT = %+v", puts)
				}
				if len(complete) != 0 {
					t.Fatalf("single completion carried multipart fields: %v", complete)
				}
			} else {
				var assembled []byte
				for part := 1; part <= 3; part++ {
					puts := backend.recorded(http.MethodPut, fmt.Sprintf("/storage/part/%d", part))
					if len(puts) != 1 {
						t.Fatalf("part %d PUTs = %d", part, len(puts))
					}
					assembled = append(assembled, puts[0].body...)
				}
				parts, _ := complete["parts"].([]interface{})
				if !bytes.Equal(assembled, content) || complete["multipart_upload_id"] != "mpu-1" || len(parts) != 3 || parts[2].(map[string]interface{})["etag"] != "\"etag-3\"" {
					t.Fatalf("multipart upload: assembled %q, completion %v", assembled, complete)
				}
			}
			var created map[string]interface{}
			_ = json.Unmarshal(backend.recorded(http.MethodPost, "/api/v1/artifacts")[0].body, &created)
			file, _ := created["file"].(map[string]interface{})
			if created["kind"] != "file" || created["source"] != "cli" || created["visibility"] != "org" || file["sha256"] != artifactSHA(content) {
				t.Fatalf("create request = %v", created)
			}
			if !strings.Contains(stdout, "\"upload_mode\": \""+mode+"\"") || !strings.Contains(stdout, "\"created\": true") {
				t.Fatalf("upload result = %s", stdout)
			}
		})
	}
}

func TestArtifactPreviewSandboxesEveryFrameWithoutNetwork(t *testing.T) {
	backend, _ := newArtifactFixtureBackend(t, nil)
	dir := t.TempDir()
	frameOne, frameTwo := "e0000000-0000-4000-8000-000000000001", "e0000000-0000-4000-8000-000000000002"
	manifest := artifactManifest{Contract: artifactManifestContract, ArtifactID: artifactFixtureID, Kind: "html", Title: "Board <review>", RevisionID: artifactFixtureRevision1, RevisionNumber: 3,
		Frames: []artifactManifestFrame{{ID: frameOne, Title: "One", ContentType: "text/html"}, {ID: frameTwo, Title: "Two", ContentType: "text/html"}}}
	if err := writeArtifactJSON(filepath.Join(dir, "manifest.json"), manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "frames"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{frameOne, frameTwo} {
		if err := os.WriteFile(filepath.Join(dir, "frames", id+".html"), []byte("<h1 class=\"rv-screen\">Frame \"quoted\" & co</h1>"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	stdout, err := runArtifactCommand(t, "preview", dir, "--json")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}

	var result map[string]interface{}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("stdout is not JSON: %q", stdout)
	}
	if result["frame_count"] != float64(2) || result["kit_runtime"] != true || result["bound"] != false || result["opened"] != false {
		t.Fatalf("preview result = %v", result)
	}
	if len(backend.requests) != 0 {
		t.Fatalf("a folder without queries was previewed with %d network requests", len(backend.requests))
	}
	page := string(readArtifactFixtureFile(t, result["path"].(string)))
	if strings.Count(page, "<iframe sandbox=\"allow-scripts\"") != 2 || strings.Contains(page, "allow-same-origin") {
		t.Fatalf("frames are not sandboxed with scripts alone:\n%.2000s", page)
	}
	if !strings.Contains(page, "content=\"default-src 'none'; script-src 'sha256-") || !strings.Contains(page, "connect-src 'none'") {
		t.Fatalf("preview page may reach the network:\n%.2000s", page)
	}
	if !strings.Contains(page, "Frame &#34;quoted&#34; &amp; co") || !strings.Contains(page, "Board &lt;review&gt;") {
		t.Fatalf("frame bodies or titles are not escaped:\n%.2000s", page)
	}
}

func TestArtifactRevisionsListsTheNumbersPeopleSeeWithAppLinks(t *testing.T) {
	kept := artifactHTMLRevision(artifactFixtureRevision1, 5, []interface{}{artifactFixtureFrameHTML, "Summary", artifactFixtureHTMLBody, "text/html"})
	kept["display_revision_number"] = 2
	newArtifactFixtureBackend(t, func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/artifacts/"+artifactFixtureID+"/revisions" {
			return false
		}
		writeArtifactFixtureJSON(w, http.StatusOK, map[string]interface{}{"items": []interface{}{kept}})
		return true
	})
	t.Setenv("REVYL_APP_URL", "https://app.example.test/")

	out, err := runArtifactCommand(t, "revisions", artifactFixtureID, "--json")
	if err != nil {
		t.Fatalf("revisions: %v", err)
	}
	var result struct {
		Items []artifactRevisionItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("revisions output is not JSON: %v\n%s", err, out)
	}
	want := "https://app.example.test/artifacts/" + artifactFixtureID + "/revisions/" + artifactFixtureRevision1
	if len(result.Items) != 1 || result.Items[0].Number != 2 || result.Items[0].URL != want {
		t.Fatalf("items = %+v, want revision 2 linked at %s", result.Items, want)
	}
}

func TestArtifactCatalogExposesOnlyTheReadCommandsAsReads(t *testing.T) {
	catalog, err := toolcatalog.Build(rootCmd, investigationToolSpecs())
	if err != nil {
		t.Fatal(err)
	}
	exposed := map[string]toolcatalog.Definition{}
	for _, tool := range catalog {
		exposed[strings.Join(tool.Command, " ")] = tool
	}
	for _, command := range []string{"artifact list", "artifact revisions", "artifact pull"} {
		if tool, ok := exposed[command]; !ok || !tool.ReadOnly {
			t.Errorf("%s must be a read-only catalog tool", command)
		}
	}
	if _, ok := exposed["artifact pull"].InputSchema.Properties["dir"]; ok {
		t.Error("artifacts.pull must not take an output path")
	}
	for _, command := range []string{"artifact check", "artifact push", "artifact upload", "artifact preview", "artifact open", "artifact download"} {
		if _, ok := exposed[command]; ok {
			t.Errorf("%s must stay out of the catalog", command)
		}
	}
}

func TestArtifactKindIsExactlyHTMLOrFile(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi.json"))
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]interface{}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	paths, _ := spec["paths"].(map[string]interface{})
	components, _ := spec["components"].(map[string]interface{})
	schemas, _ := components["schemas"].(map[string]interface{})
	var stringValues func(node interface{}, into map[string]bool)
	stringValues = func(node interface{}, into map[string]bool) {
		switch value := node.(type) {
		case map[string]interface{}:
			for key, child := range value {
				if text, ok := child.(string); ok && key == "const" {
					into[text] = true
				} else if items, ok := child.([]interface{}); ok && key == "enum" {
					for _, item := range items {
						if text, ok := item.(string); ok {
							into[text] = true
						}
					}
				} else {
					stringValues(child, into)
				}
			}
		case []interface{}:
			for _, child := range value {
				stringValues(child, into)
			}
		}
	}
	kinds, values := map[string]bool{}, map[string]bool{}
	var walk func(node interface{})
	walk = func(node interface{}) {
		switch value := node.(type) {
		case map[string]interface{}:
			if properties, ok := value["properties"].(map[string]interface{}); ok {
				stringValues(properties["kind"], kinds)
			}
			if value["name"] == "kind" {
				stringValues(value["schema"], kinds)
			}
			for _, child := range value {
				walk(child)
			}
		case []interface{}:
			for _, child := range value {
				walk(child)
			}
		}
	}
	for name, schema := range schemas {
		if strings.Contains(name, "Artifact") {
			walk(schema)
			stringValues(schema, values)
		}
	}
	for path, operations := range paths {
		if strings.HasPrefix(path, "/api/v1/artifacts") {
			walk(operations)
			stringValues(operations, values)
		}
	}
	if len(kinds) != 2 || !kinds["html"] || !kinds["file"] {
		t.Errorf("artifact kinds in the API contract = %v, want exactly html and file", kinds)
	}
	for _, forbidden := range []string{"page", "board"} {
		if values[forbidden] {
			t.Errorf("the artifact API contract admits %q", forbidden)
		}
		if _, err := runArtifactCommand(t, "list", "--kind", forbidden); err == nil || !strings.Contains(err.Error(), "--kind must be html or file") {
			t.Errorf("artifact list --kind %s error = %v, want a usage error", forbidden, err)
		}
	}
}

func TestArtifactUploadRefusesPrivateWhereArtifactsAreOrgVisible(t *testing.T) {
	newArtifactFixtureBackend(t, nil)
	t.Setenv("REVYL_ARTIFACT_VISIBILITY", "org")
	path := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(path, []byte("notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := runArtifactCommand(t, "upload", path, "--visibility", "private")
	if err == nil || !strings.Contains(err.Error(), "org-visible") {
		t.Fatalf("upload --visibility private error = %v, want an org-visible refusal", err)
	}
}
