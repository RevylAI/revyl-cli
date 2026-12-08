package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/artifactkit"
)

type artifactConformanceCase struct {
	Name   string `json:"name"`
	Expect struct {
		Status string   `json:"status"`
		Codes  []string `json:"codes"`
	} `json:"expect"`
	Request  api.ArtifactValidateRequest `json:"request"`
	Response json.RawMessage             `json:"response"`
}

func loadArtifactConformanceCases(t *testing.T) []artifactConformanceCase {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("..", "..", "internal", "artifactkit", "testdata", "conformance", "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no conformance cases found: %v", err)
	}
	cases := make([]artifactConformanceCase, 0, len(paths))
	for _, path := range paths {
		var item artifactConformanceCase
		if err := json.Unmarshal(readArtifactFixtureFile(t, path), &item); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		cases = append(cases, item)
	}
	return cases
}

func decodeArtifactValidateResponse(t *testing.T, raw []byte) api.ArtifactValidateResponse {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var response api.ArtifactValidateResponse
	if err := decoder.Decode(&response); err != nil {
		t.Fatalf("validate response does not decode into the CLI contract: %v", err)
	}
	return response
}

// writeArtifactCheckFixture writes a new, unpushed folder holding the frames
// and queries of a validate request.
func writeArtifactCheckFixture(t *testing.T, request api.ArtifactValidateRequest) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "artifact")
	if err := os.MkdirAll(filepath.Join(dir, "frames"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := artifactManifest{Contract: artifactManifestContract, Kind: "html", Title: "Fixture"}
	for _, frame := range request.Frames {
		title := ""
		if frame.Title != nil {
			title = *frame.Title
		}
		manifest.Frames = append(manifest.Frames, artifactManifestFrame{ID: frame.Id, Title: title, ContentType: "text/html"})
		if err := os.WriteFile(filepath.Join(dir, "frames", frame.Id+".html"), []byte(frame.Html), 0o644); err != nil {
			t.Fatal(err)
		}
		if frame.Queries != nil {
			if err := writeArtifactJSON(filepath.Join(dir, "frames", frame.Id+".queries.json"), *frame.Queries); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writeArtifactJSON(filepath.Join(dir, "manifest.json"), manifest); err != nil {
		t.Fatal(err)
	}
	return dir
}

func serveArtifactValidation(t *testing.T, status int, body []byte) *artifactFixtureBackend {
	t.Helper()
	backend, _ := newArtifactFixtureBackend(t, func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/artifacts/validate" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return true
	})
	return backend
}

func artifactExitStatus(err error) int {
	var exitErr *commandExitError
	if errors.As(err, &exitErr) {
		return exitErr.code
	}
	if err != nil {
		return 1
	}
	return 0
}

func artifactCheckAttempts(backend *artifactFixtureBackend) []string {
	attempts := []string{}
	for _, request := range backend.recorded(http.MethodPost, "/api/v1/artifacts/validate") {
		attempts = append(attempts, request.header.Get(api.ArtifactCheckAttemptHeader))
	}
	return attempts
}

func TestArtifactCheckReportsEveryConformanceGolden(t *testing.T) {
	wantExit := map[string]int{"pass": 0, "repaired": 0, "degraded": 0, "rejected": 1}
	for _, item := range loadArtifactConformanceCases(t) {
		t.Run(item.Name, func(t *testing.T) {
			response := decodeArtifactValidateResponse(t, item.Response)
			if string(response.Status) != item.Expect.Status {
				t.Fatalf("golden status %s, expected %s", response.Status, item.Expect.Status)
			}
			for _, mode := range []string{"json", "text"} {
				t.Run(mode, func(t *testing.T) {
					backend := serveArtifactValidation(t, http.StatusOK, item.Response)
					dir := writeArtifactCheckFixture(t, item.Request)
					args := []string{"check", dir}
					if mode == "json" {
						args = append(args, "--json")
					}

					stdout, err := runArtifactCommand(t, args...)

					if got := artifactExitStatus(err); got != wantExit[item.Expect.Status] {
						t.Fatalf("exit %d (%v), want %d", got, err, wantExit[item.Expect.Status])
					}
					if err != nil {
						var completed *analytics.CompletedError
						if !errors.As(err, &completed) || completed.Completion().ExitCode != wantExit[item.Expect.Status] {
							t.Errorf("a reported outcome must carry its exit code to analytics: %v", err)
						}
					}
					posts := backend.recorded(http.MethodPost, "/api/v1/artifacts/validate")
					if len(posts) != 1 {
						t.Fatalf("validate posts = %d", len(posts))
					}
					var sent, golden api.ArtifactValidateRequest
					if err := json.Unmarshal(posts[0].body, &sent); err != nil {
						t.Fatal(err)
					}
					golden = item.Request
					if sent.Mode == nil || *sent.Mode != api.ArtifactValidateRequestModeAuthor || sent.KitVersion != nil || sent.EvidenceIds != nil {
						t.Errorf("request envelope = %+v", sent)
					}
					sentFrames, _ := json.Marshal(sent.Frames)
					goldenFrames, _ := json.Marshal(golden.Frames)
					if !bytes.Equal(sentFrames, goldenFrames) {
						t.Errorf("folder became frames\n%s\nwant the golden request's\n%s", sentFrames, goldenFrames)
					}
					if bytes.Contains(posts[0].body, []byte("\"results\"")) {
						t.Error("check sent query results")
					}
					if posts[0].header.Get(api.ArtifactCheckAttemptHeader) != "1" {
						t.Errorf("attempt header = %q", posts[0].header.Get(api.ArtifactCheckAttemptHeader))
					}
					if mode == "json" {
						var got, want interface{}
						if err := json.Unmarshal([]byte(stdout), &got); err != nil {
							t.Fatalf("--json stdout is not one JSON document: %q", stdout)
						}
						_ = json.Unmarshal(item.Response, &want)
						gotJSON, _ := json.Marshal(got)
						wantJSON, _ := json.Marshal(want)
						if !bytes.Equal(gotJSON, wantJSON) {
							t.Errorf("--json does not print the server's response unchanged")
						}
						return
					}
					if !strings.HasPrefix(stdout, item.Expect.Status+" (kit ") || !strings.Contains(stdout, response.Repair) {
						t.Errorf("summary lacks the status or the repair text:\n%s", stdout)
					}
					for _, code := range item.Expect.Codes {
						if !strings.Contains(stdout, code) {
							t.Errorf("summary lacks code %s:\n%s", code, stdout)
						}
					}
				})
			}
		})
	}
}

func artifactGolden(t *testing.T, name string) artifactConformanceCase {
	t.Helper()
	for _, item := range loadArtifactConformanceCases(t) {
		if item.Name == name {
			return item
		}
	}
	t.Fatalf("no conformance case %s", name)
	return artifactConformanceCase{}
}

func TestArtifactCheckStrictFailsADegradedArtifactWithExitTwo(t *testing.T) {
	item := artifactGolden(t, "valid-bound-page")
	var response map[string]interface{}
	_ = json.Unmarshal(item.Response, &response)
	response["status"] = "degraded"
	degraded, _ := json.Marshal(response)
	serveArtifactValidation(t, http.StatusOK, degraded)
	dir := writeArtifactCheckFixture(t, item.Request)

	_, lenient := runArtifactCommand(t, "check", dir)
	stdout, strict := runArtifactCommand(t, "check", dir, "--strict", "--json")

	if lenient != nil {
		t.Errorf("a degraded artifact without --strict exits 0, got %v", lenient)
	}
	if artifactExitStatus(strict) != artifactExitDegraded || !json.Valid([]byte(stdout)) {
		t.Errorf("--strict on a degraded artifact: exit %d, stdout %q", artifactExitStatus(strict), stdout)
	}
}

func TestArtifactCheckCountsAttemptsUntilACleanCheckWithinItsBound(t *testing.T) {
	rejected, passing := artifactGolden(t, "invalid-binding"), artifactGolden(t, "valid-bound-page")
	responses := [][]byte{rejected.Response, rejected.Response, passing.Response, rejected.Response}
	call := 0
	backend, _ := newArtifactFixtureBackend(t, func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		if r.URL.Path != "/api/v1/artifacts/validate" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(responses[call])
		call++
		return true
	})
	dir := writeArtifactCheckFixture(t, rejected.Request)
	statePath := filepath.Join(dir, artifactCheckStateFileName)

	for range 3 {
		_, _ = runArtifactCommand(t, "check", dir, "--json")
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a passing check must reset the attempt count: %v", err)
	}
	if err := writeArtifactJSON(statePath, artifactCheckState{Contract: artifactCheckStateContract, Attempt: artifactCheckAttemptLimit}); err != nil {
		t.Fatal(err)
	}
	_, _ = runArtifactCommand(t, "check", dir, "--json")

	want := []string{"1", "2", "3", strconv.Itoa(artifactCheckAttemptLimit)}
	if got := artifactCheckAttempts(backend); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("attempt headers = %v, want %v", got, want)
	}
}

func TestArtifactCheckSaysWhyValidationIsUnavailableAndWhetherToRetry(t *testing.T) {
	item := artifactGolden(t, "valid-bound-page")
	for name, reply := range map[string]struct {
		status       int
		body         string
		wantError    string
		wantNextStep string
	}{
		"validator not set up":      {http.StatusServiceUnavailable, `{"detail": {"code": "validation_unavailable", "message": "Artifact validation is not enabled on this server", "retryable": false}}`, "cannot validate artifacts (artifact validation is not enabled on this server)", "Retrying won't help"},
		"validator unreachable":     {http.StatusServiceUnavailable, `{"detail": {"code": "validation_unavailable", "message": "The artifact validator could not be reached", "retryable": true}}`, "right now (the artifact validator could not be reached)", "Try again in a few minutes. "},
		"backend that does not say": {http.StatusServiceUnavailable, `{"detail": {"code": "validation_unavailable", "message": "The artifact validator is not configured"}}`, "right now (the artifact validator is not configured)", "if it keeps failing, this backend may not run artifact validation"},
		"backend without route":     {http.StatusNotFound, `{"detail": "Not Found"}`, "cannot validate artifacts (it predates artifact validation)", "Retrying won't help"},
	} {
		t.Run(name, func(t *testing.T) {
			serveArtifactValidation(t, reply.status, []byte(reply.body))
			dir := writeArtifactCheckFixture(t, item.Request)

			stdout, err := runArtifactCommand(t, "check", dir, "--json")

			if artifactExitStatus(err) != artifactExitUnavailable {
				t.Fatalf("exit %d (%v), want %d", artifactExitStatus(err), err, artifactExitUnavailable)
			}
			var envelope artifactErrorJSON
			if json.Unmarshal([]byte(stdout), &envelope) != nil || envelope.ErrorCode != "validation_unavailable" {
				t.Fatalf("envelope = %q", stdout)
			}
			if !strings.Contains(envelope.Error, reply.wantError) || !strings.Contains(envelope.Error, "nothing was checked") {
				t.Errorf("error = %q, want it to contain %q", envelope.Error, reply.wantError)
			}
			if !strings.Contains(envelope.NextStep, reply.wantNextStep) || !strings.Contains(envelope.NextStep, "push publishes plain HTML frames unchecked") {
				t.Errorf("next_step = %q, want it to contain %q and say what still publishes", envelope.NextStep, reply.wantNextStep)
			}
		})
	}
}

func TestArtifactCheckWriteSavesOnlyLosslessFixes(t *testing.T) {
	for _, name := range []string{"valid-lossless-enum-case", "invalid-binding"} {
		t.Run(name, func(t *testing.T) {
			item := artifactGolden(t, name)
			response := decodeArtifactValidateResponse(t, item.Response)
			serveArtifactValidation(t, http.StatusOK, item.Response)
			dir := writeArtifactCheckFixture(t, item.Request)
			framePath := filepath.Join(dir, "frames", item.Request.Frames[0].Id+".html")

			_, _ = runArtifactCommand(t, "check", dir, "--write", "--json")

			got := string(readArtifactFixtureFile(t, framePath))
			want := item.Request.Frames[0].Html
			if response.Status == api.ArtifactKitStatusRepaired {
				want = response.Frames[0].Html
			}
			if got != want || (response.Status == api.ArtifactKitStatusRepaired && got == item.Request.Frames[0].Html) {
				t.Fatalf("frame after --write = %q, want %q", got, want)
			}
		})
	}
}

func TestArtifactCheckRefusesFrameIDsThatAreNotFileNames(t *testing.T) {
	dir := t.TempDir()
	manifest := artifactManifest{Contract: artifactManifestContract, Kind: "html", Frames: []artifactManifestFrame{{ID: "../escape", ContentType: "text/html"}}}
	if err := writeArtifactJSON(filepath.Join(dir, "manifest.json"), manifest); err != nil {
		t.Fatal(err)
	}

	stdout, err := runArtifactCommand(t, "check", dir, "--json")

	if err == nil || !strings.Contains(stdout, `"error_code": "invalid_manifest"`) {
		t.Fatalf("check accepted an unsafe frame id: %v %s", err, stdout)
	}
}

// artifactFixtureValidation returns a golden response retargeted at the
// pulled fixture's HTML frame.
func artifactFixtureValidation(t *testing.T, name string) []byte {
	t.Helper()
	var response map[string]interface{}
	_ = json.Unmarshal(artifactGolden(t, name).Response, &response)
	response["frames"].([]interface{})[0].(map[string]interface{})["id"] = artifactFixtureFrameHTML
	body, _ := json.Marshal(response)
	return body
}

func pulledArtifactFixtureWithValidation(t *testing.T, status int, body []byte) (*artifactFixtureBackend, string) {
	t.Helper()
	backend, dir := pulledArtifactFixture(t, func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/validate":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write(body)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/"+artifactFixtureID+"/revisions":
			writeArtifactFixtureJSON(w, http.StatusCreated, artifactHTMLRevision(artifactFixtureRevision2, 2,
				[]interface{}{artifactFixtureFrameHTML, "Summary", []byte("pushed"), "text/html"},
				[]interface{}{artifactFixtureFrameJSON, "Legacy page", artifactFixtureJSONBody, "application/json"},
			))
		default:
			return false
		}
		return true
	})
	return backend, dir
}

func TestArtifactPushChecksFirstAndRefusesWhatTheCheckRejects(t *testing.T) {
	kitFrame := []byte(`<h1><rv-value query="runs" field="total"></rv-value> runs</h1>`)
	plainFrame := []byte("<h1>Release review, edited</h1>\n")
	unavailable := []byte(`{"detail": {"code": "validation_unavailable", "message": "The artifact validator is not configured"}}`)
	for _, scenario := range []struct {
		name       string
		frame      []byte
		status     int
		body       []byte
		wantExit   int
		wantPushed bool
		wantCode   string
	}{
		{name: "rejected", frame: kitFrame, status: http.StatusOK, body: artifactFixtureValidation(t, "invalid-binding"), wantExit: artifactExitRejected, wantCode: "artifact_rejected"},
		{name: "passing", frame: kitFrame, status: http.StatusOK, body: artifactFixtureValidation(t, "valid-bound-page"), wantPushed: true},
		{name: "unavailable with kit elements", frame: kitFrame, status: http.StatusServiceUnavailable, body: unavailable, wantExit: artifactExitUnavailable, wantCode: "validation_unavailable"},
		{name: "unavailable with plain HTML", frame: plainFrame, status: http.StatusServiceUnavailable, body: unavailable, wantPushed: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			backend, dir := pulledArtifactFixtureWithValidation(t, scenario.status, scenario.body)
			if err := os.WriteFile(filepath.Join(dir, "frames", artifactFixtureFrameHTML+".html"), scenario.frame, 0o644); err != nil {
				t.Fatal(err)
			}
			baseBefore := readArtifactFixtureFile(t, filepath.Join(dir, ".revyl-artifact-base"))

			stdout, err := runArtifactCommand(t, "push", dir, "--json")

			if got := artifactExitStatus(err); got != scenario.wantExit {
				t.Fatalf("exit %d (%v), want %d; stdout %s", got, err, scenario.wantExit, stdout)
			}
			validations := backend.recorded(http.MethodPost, "/api/v1/artifacts/validate")
			if len(validations) != 1 {
				t.Fatalf("validate posts = %d", len(validations))
			}
			var sent api.ArtifactValidateRequest
			_ = json.Unmarshal(validations[0].body, &sent)
			if len(sent.Frames) != 1 || sent.Frames[0].Id != artifactFixtureFrameHTML || sent.Frames[0].Html != string(scenario.frame) {
				t.Errorf("push checked %+v, want only the HTML frame as edited", sent.Frames)
			}
			pushes := backend.recorded(http.MethodPost, "/api/v1/artifacts/"+artifactFixtureID+"/revisions")
			if scenario.wantPushed != (len(pushes) == 1) {
				t.Fatalf("revision posts = %d, want pushed=%t", len(pushes), scenario.wantPushed)
			}
			if !scenario.wantPushed {
				var envelope artifactErrorJSON
				if json.Unmarshal([]byte(stdout), &envelope) != nil || envelope.ErrorCode != scenario.wantCode || !strings.Contains(envelope.Error, "nothing was pushed") {
					t.Fatalf("envelope = %s", stdout)
				}
				if !bytes.Equal(readArtifactFixtureFile(t, filepath.Join(dir, ".revyl-artifact-base")), baseBefore) {
					t.Fatal("a refused push changed the base marker")
				}
				return
			}
			for _, key := range []string{"data", "kit_version", "queries", "results"} {
				if bytes.Contains(pushes[0].body, []byte(`"`+key+`"`)) {
					t.Errorf("push sent %s to a server that did not advertise query captures", key)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, artifactCheckStateFileName)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a successful push must reset the attempt count: %v", err)
			}
		})
	}
}

var artifactPreviewPolicyPattern = regexp.MustCompile(`<meta http-equiv="Content-Security-Policy" content="([^"]+)">`)

func TestArtifactPreviewRendersEveryReleasedKitWithItsShellPolicyAndCapturedValues(t *testing.T) {
	item := artifactGolden(t, "valid-bound-page")
	for _, version := range artifactkit.ReleasedKitVersions {
		t.Run("kit "+strconv.Itoa(version), func(t *testing.T) {
			var response map[string]interface{}
			_ = json.Unmarshal(item.Response, &response)
			response["kit_version"] = version
			body, _ := json.Marshal(response)
			backend := serveArtifactValidation(t, http.StatusOK, body)
			dir := writeArtifactCheckFixture(t, item.Request)

			stdout, err := runArtifactCommand(t, "preview", dir, "--json")

			if err != nil {
				t.Fatalf("preview: %v", err)
			}
			var result map[string]interface{}
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("stdout is not JSON: %q", stdout)
			}
			if result["kit_runtime"] != true || result["kit_version"] != float64(version) || result["bound"] != true || result["check_status"] != "pass" {
				t.Fatalf("preview result = %v", result)
			}
			if posts := backend.recorded(http.MethodPost, "/api/v1/artifacts/validate"); len(posts) != 1 || posts[0].header.Get(api.ArtifactCheckAttemptHeader) != "" {
				t.Fatalf("preview must capture once without counting a check attempt: %d posts", len(posts))
			}
			page := string(readArtifactFixtureFile(t, result["path"].(string)))
			shellPolicy, kitHash, err := artifactkit.ShellPolicy(version)
			if err != nil {
				t.Fatal(err)
			}
			pagePolicy := artifactPreviewPolicyPattern.FindStringSubmatch(page)
			if pagePolicy == nil || !strings.Contains(pagePolicy[1], "default-src 'none'") || !strings.Contains(pagePolicy[1], "connect-src 'none'") ||
				!strings.Contains(pagePolicy[1], "script-src "+artifactPreviewScriptHash(artifactPreviewBootScript)+" "+kitHash+";") {
				t.Fatalf("page policy must admit only the boot script and the kit runtime and block the network: %v", pagePolicy)
			}
			frames := regexp.MustCompile(`<iframe sandbox="([^"]*)" data-rv-frame="1"[^>]*srcdoc="([^"]*)"`).FindStringSubmatch(page)
			if frames == nil || frames[1] != "allow-scripts" {
				t.Fatalf("the kit frame is not sandboxed with scripts alone:\n%.2000s", page)
			}
			document := html.UnescapeString(frames[2])
			wantDocument, err := artifactkit.FrameDocument(version, item.Request.Frames[0].Html)
			if err != nil {
				t.Fatal(err)
			}
			if document != wantDocument || !strings.Contains(document, `content="`+shellPolicy+`"`) || strings.Contains(document, artifactkit.DocumentBodyMarker) {
				t.Fatal("the frame document is not the kit shell, with its policy, holding the frame at the marker")
			}
			data := regexp.MustCompile(`(?s)<script type="application/json" id="rv-preview-data">(.*?)</script>`).FindStringSubmatch(page)
			var preview struct {
				Frames map[string]artifactPreviewFrameData `json:"frames"`
			}
			if data == nil || json.Unmarshal([]byte(data[1]), &preview) != nil {
				t.Fatal("the page carries no preview data")
			}
			if rows, _ := preview.Frames["1"].Results["runs"].([]interface{}); len(rows) != 3 || preview.Frames["1"].Queries["runs"].Tool != "tests.history" || preview.Frames["1"].Meta["frozen_at"] == "" {
				t.Fatalf("preview data = %+v", preview.Frames["1"])
			}
			for _, source := range []string{`src="http`, `href="http`, "src=&#34;http", "href=&#34;http", "<link"} {
				if strings.Contains(page, source) {
					t.Fatalf("the page loads a network resource: %s", source)
				}
			}
		})
	}
}

func TestArtifactPreviewSeedsAPlaceholderForEachCaptureTheCheckAccepts(t *testing.T) {
	item := artifactGolden(t, "valid-compare-and-flow")
	var response map[string]interface{}
	if err := json.Unmarshal(item.Response, &response); err != nil {
		t.Fatal(err)
	}
	accepted := "8f0c4c2e-7d3a-4b8e-9a51-2f6b1c0d9e11"
	response["frames"].([]interface{})[0].(map[string]interface{})["evidence_used"] = []string{accepted}
	checked, _ := json.Marshal(response)
	for name, want := range map[string][]string{
		"online":  {accepted},
		"offline": {accepted, "1d2e3f40-5a6b-4c7d-8e9f-0a1b2c3d4e5f"},
	} {
		t.Run(name, func(t *testing.T) {
			serveArtifactValidation(t, http.StatusOK, checked)
			dir := writeArtifactCheckFixture(t, item.Request)
			args := []string{"preview", dir, "--json"}
			if name == "offline" {
				args = append(args, "--offline")
			}

			stdout, err := runArtifactCommand(t, args...)

			if err != nil {
				t.Fatalf("preview: %v", err)
			}
			var result map[string]interface{}
			_ = json.Unmarshal([]byte(stdout), &result)
			page := string(readArtifactFixtureFile(t, result["path"].(string)))
			data := regexp.MustCompile(`(?s)<script type="application/json" id="rv-preview-data">(.*?)</script>`).FindStringSubmatch(page)
			var preview struct {
				Frames      map[string]artifactPreviewFrameData `json:"frames"`
				Placeholder string                              `json:"placeholder"`
			}
			if data == nil || json.Unmarshal([]byte(data[1]), &preview) != nil {
				t.Fatal("the page carries no preview data")
			}
			if !slices.Equal(preview.Frames["1"].Evidence, want) || !strings.HasPrefix(preview.Placeholder, "<svg") {
				t.Fatalf("placeholder evidence = %v, want %v", preview.Frames["1"].Evidence, want)
			}
		})
	}
}

func TestArtifactPreviewRendersUnboundWithANoteWhenValidationIsUnavailable(t *testing.T) {
	item := artifactGolden(t, "valid-bound-page")
	for name, args := range map[string][]string{"unavailable": {}, "offline": {"--offline"}} {
		t.Run(name, func(t *testing.T) {
			backend := serveArtifactValidation(t, http.StatusServiceUnavailable, []byte(`{"detail": {"code": "validation_unavailable"}}`))
			dir := writeArtifactCheckFixture(t, item.Request)

			stdout, err := runArtifactCommand(t, append([]string{"preview", dir, "--json"}, args...)...)

			if err != nil {
				t.Fatalf("preview must not fail when values cannot be captured: %v", err)
			}
			var result map[string]interface{}
			_ = json.Unmarshal([]byte(stdout), &result)
			note, _ := result["note"].(string)
			if result["bound"] != false || result["kit_version"] != float64(artifactkit.KitVersion) || !strings.HasPrefix(note, "Values are unbound") {
				t.Fatalf("preview result = %v", result)
			}
			if posts := len(backend.recorded(http.MethodPost, "/api/v1/artifacts/validate")); (name == "offline") != (posts == 0) {
				t.Fatalf("validate posts = %d", posts)
			}
			page := string(readArtifactFixtureFile(t, result["path"].(string)))
			if !strings.Contains(page, "<p>"+note+"</p>") {
				t.Fatal("the page does not show the unbound note")
			}
		})
	}
}

func TestArtifactPushSendsQueriesOnlyToAServerThatCapturesThem(t *testing.T) {
	kitFrame := []byte(`<h1><rv-value query="runs" field="total"></rv-value> runs</h1>`)
	queries := []byte(`{"runs": {"tool": "list_runs", "arguments": {"days": 7}}}`)
	for _, scenario := range []struct {
		name      string
		captures  bool
		editFrame bool
		unbound   bool
	}{
		{name: "capturing server, edited frame", captures: true, editFrame: true},
		{name: "capturing server, unchanged bound frame", captures: true},
		{name: "capturing server, renamed folder without queries", captures: true, unbound: true},
		{name: "server without captures", editFrame: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var response map[string]interface{}
			_ = json.Unmarshal(artifactFixtureValidation(t, "valid-bound-page"), &response)
			if scenario.captures {
				response["publish_captures_queries"] = true
			}
			validation, _ := json.Marshal(response)
			backend, dir := pulledArtifactFixtureWithValidation(t, http.StatusOK, validation)
			if !scenario.unbound {
				if err := os.WriteFile(filepath.Join(dir, "frames", artifactFixtureFrameHTML+".queries.json"), queries, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if scenario.editFrame {
				if err := os.WriteFile(filepath.Join(dir, "frames", artifactFixtureFrameHTML+".html"), kitFrame, 0o644); err != nil {
					t.Fatal(err)
				}
			} else {
				var manifest map[string]interface{}
				_ = json.Unmarshal(readArtifactFixtureFile(t, filepath.Join(dir, "manifest.json")), &manifest)
				manifest["title"] = "Release review, renamed"
				if err := writeArtifactJSON(filepath.Join(dir, "manifest.json"), manifest); err != nil {
					t.Fatal(err)
				}
			}

			stdout, err := runArtifactCommand(t, "push", dir, "--json")

			pushes := backend.recorded(http.MethodPost, "/api/v1/artifacts/"+artifactFixtureID+"/revisions")
			if !scenario.captures {
				var commandErr *artifactCommandError
				if !errors.As(err, &commandErr) || commandErr.code != "queries_not_captured" {
					t.Fatalf("push to a server without captures = %v, want queries_not_captured", err)
				}
				if len(pushes) != 0 {
					t.Fatalf("a bound frame was published without its values: %d revision posts", len(pushes))
				}
				return
			}
			if err != nil {
				t.Fatalf("push: %v; stdout %s", err, stdout)
			}
			if len(pushes) != 1 {
				t.Fatalf("revision posts = %d", len(pushes))
			}
			if bytes.Contains(pushes[0].body, []byte(`"results"`)) {
				t.Error("push sent query results; only the server captures them")
			}
			if scenario.unbound {
				for _, key := range []string{`"kit_version"`, `"queries"`, `"html"`} {
					if bytes.Contains(pushes[0].body, []byte(key)) {
						t.Errorf("a carry-only push sent %s", key)
					}
				}
				return
			}
			var sent api.ArtifactRevisionCreateRequest
			if err := json.Unmarshal(pushes[0].body, &sent); err != nil {
				t.Fatal(err)
			}
			if sent.KitVersion == nil || float64(*sent.KitVersion) != response["kit_version"] {
				t.Errorf("kit_version = %v, want the validated %v", sent.KitVersion, response["kit_version"])
			}
			var bound *api.ArtifactHtmlFrameInput
			for index, frame := range *sent.Frames {
				if frame.Id.String() == artifactFixtureFrameHTML {
					bound = &(*sent.Frames)[index]
				}
			}
			if bound == nil || bound.Html == nil || bound.CarrySha256 != nil {
				t.Fatalf("bound frame = %+v, want it sent in full so its values are captured again", bound)
			}
			if bound.Queries == nil || (*bound.Queries)["runs"].Tool != "list_runs" {
				t.Errorf("bound frame queries = %v", bound.Queries)
			}
		})
	}
}

func TestArtifactPushCreatesAnHTMLArtifactFromANewFolder(t *testing.T) {
	frame := []byte("<h1>Release review</h1>\n")
	backend, _ := newArtifactFixtureBackend(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/validate":
			writeArtifactFixtureJSON(w, http.StatusOK, passingArtifactValidation(t, body))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts":
			writeArtifactFixtureJSON(w, http.StatusCreated, artifactDetailJSON("html", artifactHTMLRevision(artifactFixtureRevision1, 1,
				[]interface{}{artifactFixtureFrameHTML, "Summary", frame, "text/html"},
			)))
		default:
			return false
		}
		return true
	})
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "frames"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "frames", artifactFixtureFrameHTML+".html"), frame, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeArtifactJSON(filepath.Join(dir, "manifest.json"), map[string]interface{}{"title": "Release review", "frames": []map[string]string{{"id": artifactFixtureFrameHTML, "title": "Summary"}}}); err != nil {
		t.Fatal(err)
	}

	stdout, err := runArtifactCommand(t, "push", dir, "--json")

	if err != nil {
		t.Fatalf("push: %v; stdout %s", err, stdout)
	}
	creates := backend.recorded(http.MethodPost, "/api/v1/artifacts")
	if len(creates) != 1 {
		t.Fatalf("create posts = %d", len(creates))
	}
	var sent api.ArtifactCreateRequest
	if err := json.Unmarshal(creates[0].body, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Kind != api.ArtifactCreateRequestKindHtml || sent.Title != "Release review" || sent.Visibility == nil || *sent.Visibility != api.ArtifactCreateRequestVisibilityOrg {
		t.Errorf("create request = %+v, want an org-visible html artifact titled from the manifest", sent)
	}
	if sent.Frames == nil || len(*sent.Frames) != 1 || (*sent.Frames)[0].Html == nil || *(*sent.Frames)[0].Html != string(frame) {
		t.Errorf("create frames = %+v, want the frame sent in full", sent.Frames)
	}
	var result map[string]interface{}
	_ = json.Unmarshal([]byte(stdout), &result)
	if result["created"] != true || result["artifact_id"] != artifactFixtureID {
		t.Errorf("push result = %v, want the created artifact", result)
	}
	var base artifactManifest
	if err := json.Unmarshal(readArtifactFixtureFile(t, filepath.Join(dir, ".revyl-artifact-base")), &base); err != nil {
		t.Fatal(err)
	}
	if base.ArtifactID != artifactFixtureID || base.RevisionID != artifactFixtureRevision1 {
		t.Errorf("base = %+v, want the created artifact's first revision", base)
	}

	stdout, err = runArtifactCommand(t, "push", dir, "--json")

	if err != nil || !strings.Contains(stdout, `"pushed": false`) || len(backend.recorded(http.MethodPost, "/api/v1/artifacts")) != 1 {
		t.Errorf("second push = %v %s, want nothing to push", err, stdout)
	}
}

func TestArtifactPushRefusesAFolderWithNeitherABaseNorAManifest(t *testing.T) {
	newArtifactFixtureBackend(t, nil)

	_, err := runArtifactCommand(t, "push", t.TempDir(), "--json")

	var commandErr *artifactCommandError
	if !errors.As(err, &commandErr) || commandErr.code != "not_a_pulled_folder" || !strings.Contains(commandErr.nextStep, "manifest.json") {
		t.Fatalf("push = %v, want not_a_pulled_folder naming both ways forward", err)
	}
}

func TestArtifactPreviewReadsANewManifestWithoutKindAsHTML(t *testing.T) {
	serveArtifactValidation(t, http.StatusServiceUnavailable, []byte(`{"detail": {"code": "validation_unavailable"}}`))
	dir := writeArtifactCheckFixture(t, artifactGolden(t, "valid-bound-page").Request)
	manifestPath := filepath.Join(dir, artifactManifestFileName)
	var manifest map[string]interface{}
	if err := readArtifactJSON(manifestPath, &manifest); err != nil {
		t.Fatal(err)
	}
	delete(manifest, "kind")
	if err := writeArtifactJSON(manifestPath, manifest); err != nil {
		t.Fatal(err)
	}

	stdout, err := runArtifactCommand(t, "preview", dir, "--offline", "--json")

	if err != nil {
		t.Fatalf("preview of a new manifest without kind: %v", err)
	}
	var result map[string]interface{}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil || result["kind"] != "html" {
		t.Fatalf("preview result = %v (%v)", result, err)
	}
}

var artifactFixtureBoundData = []byte(`{"queries": {"runs": {"tool": "list_runs", "arguments": {"days": 7}}}, "results": {"runs": {"total": 3}}, "captured_at": "2026-11-30T10:00:00Z"}`)

// pulledBoundArtifactFixture pulls a one-frame page whose frame has stored
// query data; latest swaps the revision the artifact serves from then on.
func pulledBoundArtifactFixture(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, body []byte) bool) (backend *artifactFixtureBackend, dir string, latest func(map[string]interface{})) {
	t.Helper()
	revision := artifactHTMLRevision(artifactFixtureRevision1, 1,
		[]interface{}{artifactFixtureFrameHTML, "Summary", artifactFixtureHTMLBody, "text/html"},
	)
	frames := revision["document"].(map[string]interface{})["frames"].([]interface{})
	frames[0].(map[string]interface{})["data"] = artifactBlobJSON(artifactFixtureBoundData, "application/json")
	var mu sync.Mutex
	backend, _ = newArtifactFixtureBackend(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+artifactFixtureID {
			mu.Lock()
			defer mu.Unlock()
			writeArtifactFixtureJSON(w, http.StatusOK, artifactDetailJSON("html", revision))
			return true
		}
		return handle != nil && handle(w, r, body)
	})
	blobPath := "/api/v1/artifacts/" + artifactFixtureID + "/revisions/" + artifactFixtureRevision1 + "/blobs/"
	backend.blobs[blobPath+artifactSHA(artifactFixtureHTMLBody)] = artifactFixtureHTMLBody
	backend.blobs[blobPath+artifactSHA(artifactFixtureBoundData)] = artifactFixtureBoundData
	dir = filepath.Join(t.TempDir(), "review")
	if _, err := runArtifactCommand(t, "pull", artifactFixtureID, dir, "--json"); err != nil {
		t.Fatalf("pull: %v", err)
	}
	return backend, dir, func(next map[string]interface{}) {
		mu.Lock()
		defer mu.Unlock()
		revision = next
	}
}

func TestArtifactPullWritesABoundFramesQueriesSoItCanBeEditedAndPushed(t *testing.T) {
	_, dir, _ := pulledBoundArtifactFixture(t, nil)

	queries, err := readArtifactFrameQueries(dir, artifactFixtureFrameHTML)

	if err != nil || len(queries) != 1 || queries["runs"].Tool != "list_runs" {
		t.Fatalf("pulled queries = %v, %v; want the frame's saved query definitions", queries, err)
	}
	if bytes.Contains(readArtifactFixtureFile(t, filepath.Join(dir, "frames", artifactFixtureFrameHTML+".queries.json")), []byte("results")) {
		t.Error("pull wrote captured results into the queries file")
	}
	stdout, err := runArtifactCommand(t, "push", dir, "--json")
	if err != nil || !strings.Contains(stdout, `"pushed": false`) {
		t.Errorf("push of the unedited pull = %v %s, want nothing to push", err, stdout)
	}
}

func TestArtifactPushPublishesAnEditToAFramesQueriesAlone(t *testing.T) {
	var response map[string]interface{}
	_ = json.Unmarshal(artifactFixtureValidation(t, "valid-bound-page"), &response)
	response["publish_captures_queries"] = true
	validation, _ := json.Marshal(response)
	backend, dir := pulledArtifactFixtureWithValidation(t, http.StatusOK, validation)
	queries := []byte(`{"runs": {"tool": "list_runs", "arguments": {"days": 30}}}`)
	if err := os.WriteFile(filepath.Join(dir, "frames", artifactFixtureFrameHTML+".queries.json"), queries, 0o644); err != nil {
		t.Fatal(err)
	}

	stdout, err := runArtifactCommand(t, "push", dir, "--json")

	if err != nil {
		t.Fatalf("push: %v; stdout %s", err, stdout)
	}
	pushes := backend.recorded(http.MethodPost, "/api/v1/artifacts/"+artifactFixtureID+"/revisions")
	if len(pushes) != 1 {
		t.Fatalf("revision posts = %d, want the query edit published", len(pushes))
	}
	var sent api.ArtifactRevisionCreateRequest
	if err := json.Unmarshal(pushes[0].body, &sent); err != nil {
		t.Fatal(err)
	}
	frame := (*sent.Frames)[0]
	sentQueries, _ := json.Marshal(frame.Queries)
	if !bytes.Contains(sentQueries, []byte(`"days":30`)) {
		t.Errorf("bound frame queries = %s, want the edited definition", sentQueries)
	}
}

func TestArtifactPushResendsAFrameWhoseQueriesWereRemoved(t *testing.T) {
	for name, unbind := range map[string]func(path string) error{
		"deleted": os.Remove,
		"emptied": func(path string) error { return os.WriteFile(path, []byte("{}"), 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			backend, dir, _ := pulledBoundArtifactFixture(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/validate":
					writeArtifactFixtureJSON(w, http.StatusOK, passingArtifactValidation(t, body))
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/"+artifactFixtureID+"/revisions":
					writeArtifactFixtureJSON(w, http.StatusCreated, artifactHTMLRevision(artifactFixtureRevision2, 2,
						[]interface{}{artifactFixtureFrameHTML, "Summary", artifactFixtureHTMLBody, "text/html"},
					))
				default:
					return false
				}
				return true
			})
			if err := unbind(filepath.Join(dir, "frames", artifactFixtureFrameHTML+".queries.json")); err != nil {
				t.Fatal(err)
			}

			stdout, err := runArtifactCommand(t, "push", dir, "--json")

			if err != nil {
				t.Fatalf("push: %v; stdout %s", err, stdout)
			}
			pushes := backend.recorded(http.MethodPost, "/api/v1/artifacts/"+artifactFixtureID+"/revisions")
			if len(pushes) != 1 {
				t.Fatalf("revision posts = %d, want the unbinding published", len(pushes))
			}
			var sent api.ArtifactRevisionCreateRequest
			if err := json.Unmarshal(pushes[0].body, &sent); err != nil {
				t.Fatal(err)
			}
			frame := (*sent.Frames)[0]
			if frame.Html == nil || frame.CarrySha256 != nil || (frame.Queries != nil && len(*frame.Queries) > 0) {
				t.Errorf("unbound frame = %+v, want its HTML sent without queries so the stored data is dropped", frame)
			}
			stdout, err = runArtifactCommand(t, "push", dir, "--json")
			if err != nil || !strings.Contains(stdout, `"pushed": false`) {
				t.Errorf("second push = %v %s, want nothing to push", err, stdout)
			}
			if pushes := backend.recorded(http.MethodPost, "/api/v1/artifacts/"+artifactFixtureID+"/revisions"); len(pushes) != 1 {
				t.Errorf("revision posts after a second push = %d, want the unbinding published once", len(pushes))
			}
		})
	}
}

func TestArtifactPullRemovesTheQueriesOfAFrameTheNewRevisionUnbound(t *testing.T) {
	backend, dir, latest := pulledBoundArtifactFixture(t, nil)
	latest(artifactHTMLRevision(artifactFixtureRevision2, 2,
		[]interface{}{artifactFixtureFrameHTML, "Summary", artifactFixtureHTMLBody, "text/html"},
	))
	backend.blobs["/api/v1/artifacts/"+artifactFixtureID+"/revisions/"+artifactFixtureRevision2+"/blobs/"+artifactSHA(artifactFixtureHTMLBody)] = artifactFixtureHTMLBody

	if _, err := runArtifactCommand(t, "pull", artifactFixtureID, dir, "--json"); err != nil {
		t.Fatalf("second pull: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, "frames", artifactFixtureFrameHTML+".queries.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("queries file after pulling an unbound frame: %v, want it removed", err)
	}
}

func TestArtifactPullNeverDeletesOutsideTheFolderABaseMarkerNames(t *testing.T) {
	_, dir, _ := pulledBoundArtifactFixture(t, nil)
	outside := filepath.Dir(dir)
	for _, name := range []string{"victim.html", "victim.queries.json"} {
		if err := os.WriteFile(filepath.Join(outside, name), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var base map[string]interface{}
	if err := json.Unmarshal(readArtifactFixtureFile(t, filepath.Join(dir, ".revyl-artifact-base")), &base); err != nil {
		t.Fatal(err)
	}
	base["frames"] = append(base["frames"].([]interface{}), map[string]interface{}{
		"id": "../../victim", "title": "Tampered", "content_type": "text/html", "sha256": "x",
		"path": "../victim.html", "queries_sha256": "x",
	})
	if err := writeArtifactJSON(filepath.Join(dir, ".revyl-artifact-base"), base); err != nil {
		t.Fatal(err)
	}

	if _, err := runArtifactCommand(t, "pull", artifactFixtureID, dir, "--force", "--json"); err != nil {
		t.Fatalf("pull: %v", err)
	}

	for _, name := range []string{"victim.html", "victim.queries.json"} {
		if _, err := os.Stat(filepath.Join(outside, name)); err != nil {
			t.Errorf("%s outside the folder: %v, want it untouched", name, err)
		}
	}
}

func TestArtifactPullNeverWritesOrDeletesThroughASymlinkedFramesDirectory(t *testing.T) {
	_, dir, _ := pulledBoundArtifactFixture(t, nil)
	outside := t.TempDir()
	kept := []string{artifactFixtureFrameHTML + ".html", "stale.html"}
	for _, name := range kept {
		if err := os.WriteFile(filepath.Join(outside, name), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(filepath.Join(dir, "frames")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "frames")); err != nil {
		t.Fatal(err)
	}
	var base map[string]interface{}
	if err := json.Unmarshal(readArtifactFixtureFile(t, filepath.Join(dir, ".revyl-artifact-base")), &base); err != nil {
		t.Fatal(err)
	}
	base["frames"] = append(base["frames"].([]interface{}), map[string]interface{}{
		"id": "stale", "title": "Stale", "content_type": "text/html", "sha256": "x", "path": "frames/stale.html",
	})
	if err := writeArtifactJSON(filepath.Join(dir, ".revyl-artifact-base"), base); err != nil {
		t.Fatal(err)
	}

	_, _ = runArtifactCommand(t, "pull", artifactFixtureID, dir, "--force", "--json")

	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(kept) {
		t.Errorf("outside directory holds %d entries after pull, want the %d it had", len(entries), len(kept))
	}
	for _, name := range kept {
		if data, err := os.ReadFile(filepath.Join(outside, name)); err != nil || string(data) != "keep" {
			t.Errorf("%s outside the folder: %q, %v, want it untouched", name, data, err)
		}
	}
}
