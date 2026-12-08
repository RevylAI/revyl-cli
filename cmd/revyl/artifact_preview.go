package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/artifactkit"
	"github.com/revyl/cli/internal/auth"
)

const (
	artifactPreviewFileName = ".revyl-artifact-preview.html"
	// artifactPreviewPolicy blocks every network request and every script. It
	// guards legacy JSON frames, which render without the kit runtime.
	artifactPreviewPolicy       = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; media-src data:; font-src data:; base-uri 'none'; form-action 'none'"
	artifactPreviewInlineMaxLen = 32 * 1024 * 1024
	// artifactPreviewBootScript answers each kit frame's boot message with the
	// init message the kit runtime waits for, carrying that frame's captured
	// results from the page's inert JSON data block and a grey placeholder for
	// each capture it cites, sizes the frame, and switches the board's tabs.
	artifactPreviewBootScript = `(() => {
  const frameOf = (source) => Array.from(document.querySelectorAll("iframe[data-rv-frame]")).find((frame) => frame.contentWindow === source);
  addEventListener("message", (event) => {
    const frame = frameOf(event.source);
    const message = event.data;
    if (!frame || !message || message.rv !== 1) return;
    if (message.type === "boot") {
      const preview = JSON.parse(document.getElementById("rv-preview-data").textContent);
      const entry = preview.frames[frame.dataset.rvFrame] || {};
      const placeholder = new TextEncoder().encode(preview.placeholder);
      const evidence = Object.fromEntries((entry.evidence || []).map((id) => [id, { mime: "image/svg+xml", bytes: placeholder, meta: { screen_name: "Capture " + id.slice(0, 8) } }]));
      frame.contentWindow.postMessage({ rv: 1, type: "init", theme: "dark", layout: preview.layout, evidence, results: entry.results || {}, queries: entry.queries || {}, meta: entry.meta || {} }, "*");
    } else if ((message.type === "resize" || message.type === "ready") && message.height > 0) {
      frame.style.height = Math.min(Math.ceil(message.height) + 2, 20000) + "px";
    }
  });
  addEventListener("DOMContentLoaded", () => {
    const tabs = Array.from(document.querySelectorAll("[role=tab]"));
    for (const tab of tabs) tab.addEventListener("click", () => {
      for (const other of tabs) {
        const selected = other === tab;
        other.setAttribute("aria-selected", String(selected));
        document.getElementById(other.getAttribute("aria-controls")).hidden = !selected;
      }
    });
  });
})();`
	// artifactPreviewPlaceholder stands in for every capture, because the
	// preview never downloads images.
	artifactPreviewPlaceholder = "<svg xmlns='http://www.w3.org/2000/svg' width='390' height='844' viewBox='0 0 390 844'><rect width='390' height='844' rx='36' fill='#2a2a2e'/><rect x='24' y='72' width='342' height='44' rx='8' fill='#3a3a40'/><rect x='24' y='140' width='342' height='220' rx='12' fill='#3a3a40'/><rect x='24' y='384' width='220' height='20' rx='6' fill='#45454c'/><rect x='24' y='420' width='300' height='20' rx='6' fill='#45454c'/><rect x='24' y='740' width='342' height='52' rx='26' fill='#55555c'/><text x='195' y='600' font-family='sans-serif' font-size='22' text-anchor='middle' fill='#9ca3af'>Capture placeholder</text></svg>"
)

// artifactPreviewEvidencePattern matches a well-formed evidence id.
var artifactPreviewEvidencePattern = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)

func artifactPreviewScriptHash(script string) string {
	sum := sha256.Sum256([]byte(script))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// artifactPreviewBinding is what a preview knows about a folder's captured
// query results: the kit to render with, each frame's validated result when
// the server captured them, and a note shown on the page when it did not.
type artifactPreviewBinding struct {
	kitVersion  int
	checkStatus string
	frames      map[string]api.ArtifactValidatedFrame
	note        string
}

type artifactPreviewFrameData struct {
	Results  map[string]interface{}           `json:"results"`
	Queries  map[string]api.ArtifactPageQuery `json:"queries"`
	Meta     map[string]string                `json:"meta"`
	Evidence []string                         `json:"evidence"`
}

// bindArtifactPreview asks the server to check a folder that uses the kit, as
// revyl artifact check does, capturing its declared queries and naming the
// captures it cites. It never fails the preview: without a session or a
// reachable validator, frames render unbound, with a note when they declare
// queries, and every well-formed evidence id gets a placeholder.
func bindArtifactPreview(cmd *cobra.Command, dir string) (artifactPreviewBinding, error) {
	binding := artifactPreviewBinding{kitVersion: artifactkit.KitVersion}
	folder, err := readArtifactCheckFolder(dir)
	if err != nil {
		return binding, err
	}
	if !folder.usesKit {
		return binding, nil
	}
	declared := slices.ContainsFunc(folder.request.Frames, func(frame api.ArtifactValidateFrame) bool { return frame.Queries != nil })
	unbound := func(note string) (artifactPreviewBinding, error) {
		if declared {
			binding.note = note
		}
		return binding, nil
	}
	apiKey, err := auth.NewManager().GetActiveToken()
	if err != nil || strings.TrimSpace(apiKey) == "" {
		return unbound("Values are unbound: you are not signed in, so Revyl did not capture the declared queries. Run revyl auth login, then preview again.")
	}
	devMode, _ := cmd.Flags().GetBool("dev")
	response, _, err := api.NewClientWithDevMode(apiKey, devMode).ValidateArtifact(cmd.Context(), &folder.request, 0)
	switch {
	case errors.Is(err, api.ErrArtifactValidationUnavailable):
		return unbound("Values are unbound: " + readArtifactValidationOutage(err).describe("the declared queries were not captured") + ".")
	case err != nil:
		return unbound("Values are unbound: Revyl could not capture the declared queries. Run revyl artifact check " + dir + " to see why.")
	}
	binding.checkStatus = string(response.Status)
	binding.frames = map[string]api.ArtifactValidatedFrame{}
	for _, frame := range response.Frames {
		binding.frames[frame.Id] = frame
	}
	if slices.Contains(artifactkit.ReleasedKitVersions, response.KitVersion) {
		binding.kitVersion = response.KitVersion
	} else {
		binding.note = fmt.Sprintf("Revyl checked this artifact against kit %d, which this CLI does not include; it renders with kit %d. Upgrade with revyl upgrade.", response.KitVersion, artifactkit.KitVersion)
	}
	return binding, nil
}

func artifactPreviewFrameDocument(body []byte, contentType string) string {
	head := `<meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="` + artifactPreviewPolicy + `">`
	if contentType == artifactContentTypeJSON {
		return head + `<p style="font:13px system-ui">Legacy chat envelope (JSON), shown as source.</p><pre style="white-space:pre-wrap;font:12px ui-monospace,monospace">` + html.EscapeString(string(body)) + `</pre>`
	}
	return head + string(body)
}

// renderArtifactPreview builds one static page from the folder's current
// files. Each HTML frame renders inside the kit's frame document, with its
// Content-Security-Policy, in an <iframe sandbox="allow-scripts"> without
// allow-same-origin; the page script hands each frame its captured results.
func renderArtifactPreview(dir string, manifest *artifactManifest, binding artifactPreviewBinding) (string, int, error) {
	var sections strings.Builder
	layout := "page"
	frameCount := 0
	scriptHashes := []string{artifactPreviewScriptHash(artifactPreviewBootScript)}
	frameData := map[string]artifactPreviewFrameData{}
	notes := []string{}
	tabs := []string{}
	switch manifest.Kind {
	case string(api.ArtifactKindHtml):
		if len(manifest.Frames) > 1 {
			layout = "board"
		}
		_, kitScriptHash, err := artifactkit.ShellPolicy(binding.kitVersion)
		if err != nil {
			return "", 0, err
		}
		scriptHashes = append(scriptHashes, kitScriptHash)
		for _, frame := range manifest.Frames {
			contentType := frame.ContentType
			if contentType == "" {
				contentType = artifactContentTypeHTML
			}
			path := artifactFramePath(frame.ID, contentType)
			// #nosec G304 -- a frame file inside the artifact folder the caller chose; the manifest's frame ids are checked to be plain file names.
			body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
			if err != nil {
				return "", 0, &artifactCommandError{code: "frame_missing", message: "cannot read frame " + path + ": " + err.Error(), nextStep: "Restore the frame file, or remove the frame from manifest.json"}
			}
			frameCount++
			tabs = append(tabs, frame.Title)
			if contentType == artifactContentTypeJSON {
				fmt.Fprintf(&sections, "%s<iframe sandbox=\"\" referrerpolicy=\"no-referrer\" loading=\"lazy\" title=\"%s\" srcdoc=\"%s\"></iframe></section>\n",
					artifactPreviewPanel(frameCount, len(manifest.Frames)), html.EscapeString(frame.Title), html.EscapeString(artifactPreviewFrameDocument(body, contentType)))
				continue
			}
			queries, err := readArtifactFrameQueries(dir, frame.ID)
			if err != nil {
				return "", 0, err
			}
			data := artifactPreviewFrameData{Results: map[string]interface{}{}, Queries: queries, Meta: map[string]string{}, Evidence: artifactPreviewEvidenceIDs(body)}
			if validated, bound := binding.frames[frame.ID]; bound {
				data.Results = validated.Results
				data.Meta["frozen_at"] = validated.CapturedAt.UTC().Format(time.RFC3339)
				data.Evidence = append([]string{}, validated.EvidenceUsed...)
			}
			key := strconv.Itoa(frameCount)
			frameData[key] = data
			document, err := artifactkit.FrameDocument(binding.kitVersion, string(body))
			if err != nil {
				return "", 0, err
			}
			fmt.Fprintf(&sections, "%s<iframe sandbox=\"allow-scripts\" data-rv-frame=\"%s\" referrerpolicy=\"no-referrer\" loading=\"lazy\" title=\"%s\" srcdoc=\"%s\"></iframe></section>\n",
				artifactPreviewPanel(frameCount, len(manifest.Frames)), key, html.EscapeString(frame.Title), html.EscapeString(document))
		}
		notes = append(notes, fmt.Sprintf("Rendered with the Revyl kit %d, offline: the page makes no network requests.", binding.kitVersion))
		if binding.checkStatus != "" {
			notes = append(notes, "Revyl checked these frames and captured their values; the check status is "+binding.checkStatus+".")
		}
		notes = append(notes, "Screens and other captures show as grey placeholders, because the preview does not download images.")
		if binding.note != "" {
			notes = append(notes, binding.note)
		}
	case string(api.ArtifactKindFile):
		if manifest.File == nil {
			return "", 0, &artifactCommandError{code: "invalid_manifest", message: "manifest.json records no file", nextStep: "Pull the artifact into a new folder"}
		}
		file := manifest.File
		localPath := filepath.Join(dir, filepath.FromSlash(file.Path))
		info, err := os.Stat(localPath)
		if err != nil {
			return "", 0, &artifactCommandError{code: "file_missing", message: "cannot read the artifact file " + file.Path + ": " + err.Error(), nextStep: "Restore the file, or pull the artifact into a new folder"}
		}
		link := fmt.Sprintf("<p><a href=\"%s\">Open %s</a> (%s, %d bytes)</p>", html.EscapeString("./"+url.PathEscape(file.Path)), html.EscapeString(file.Filename), html.EscapeString(file.ContentType), info.Size())
		sections.WriteString("<section>" + link)
		if file.RenderTier == "image" && info.Size() <= artifactPreviewInlineMaxLen {
			// #nosec G304 -- the artifact's own file inside the folder the caller chose.
			data, err := os.ReadFile(localPath)
			if err != nil {
				return "", 0, err
			}
			fmt.Fprintf(&sections, "<img alt=\"%s\" src=\"data:%s;base64,%s\">", html.EscapeString(file.Filename), html.EscapeString(file.ContentType), base64.StdEncoding.EncodeToString(data))
		}
		sections.WriteString("</section>\n")
		notes = append(notes, "Offline preview: no scripts, no network.")
	default:
		return "", 0, &artifactCommandError{code: "invalid_manifest", message: fmt.Sprintf("manifest.json has kind %q, but an artifact is html or file", manifest.Kind), nextStep: "Set kind to \"html\", or leave kind out to create a new html artifact"}
	}
	kitLayout := "page"
	if layout == "board" {
		kitLayout = "card"
	}
	previewData, err := json.Marshal(map[string]interface{}{"layout": kitLayout, "frames": frameData, "placeholder": artifactPreviewPlaceholder})
	if err != nil {
		return "", 0, err
	}
	policy := "default-src 'none'; script-src " + strings.Join(scriptHashes, " ") + "; style-src 'unsafe-inline'; img-src data: blob:; media-src data:; font-src data:; connect-src 'none'; base-uri 'none'; form-action 'none'"
	revisionNumber := manifest.DisplayRevisionNumber
	if revisionNumber == 0 {
		revisionNumber = manifest.RevisionNumber
	}
	revision := fmt.Sprintf("%s artifact, revision %d, local files.", manifest.Kind, revisionNumber)
	if manifest.ArtifactID == "" {
		revision = "New " + manifest.Kind + " artifact, local files."
	}
	var noteHTML strings.Builder
	for _, note := range notes {
		noteHTML.WriteString("<p>" + html.EscapeString(note) + "</p>")
	}
	var tabHTML strings.Builder
	if len(tabs) > 1 {
		tabHTML.WriteString(`<nav role="tablist" aria-label="Frames">`)
		for index, title := range tabs {
			label := title
			if strings.TrimSpace(label) == "" {
				label = fmt.Sprintf("Frame %d", index+1)
			}
			fmt.Fprintf(&tabHTML, `<button type="button" role="tab" id="rv-tab-%d" aria-controls="rv-panel-%d" aria-selected="%t">%s</button>`, index+1, index+1, index == 0, html.EscapeString(label))
		}
		tabHTML.WriteString("</nav>\n")
	}
	page := `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="` + policy + `">
<meta name="referrer" content="no-referrer">
<title>` + html.EscapeString(manifest.Title) + ` - local preview</title>
<style>
:root{color-scheme:dark}
body{margin:0;font:14px -apple-system,BlinkMacSystemFont,Inter,ui-sans-serif,system-ui,sans-serif;background:rgb(22 22 24);color:rgb(243 244 246)}
header{padding:16px 24px;background:rgb(23 23 25);border-bottom:1px solid rgb(55 65 81)}
h1{margin:0;font-size:18px;overflow-wrap:anywhere}
header p{margin:4px 0 0;color:rgb(156 163 175)}
nav[role=tablist]{display:flex;overflow-x:auto;padding:0 24px;background:rgb(23 23 25);border-bottom:1px solid rgb(55 65 81);scrollbar-width:thin}
[role=tab]{flex:none;padding:10px 12px;font:inherit;font-size:13px;color:rgb(156 163 175);background:none;border:0;border-bottom:2px solid transparent;cursor:pointer;white-space:nowrap}
[role=tab][aria-selected=true]{color:rgb(243 244 246);border-bottom-color:rgb(196 161 255)}
main{padding:24px;max-width:1200px;margin:0 auto}
iframe{display:block;width:100%;height:640px;border:0;background:rgb(22 22 24)}
a{color:rgb(139 177 211)}
img{max-width:100%}
@media (max-width:640px){header,main{padding:12px}nav[role=tablist]{padding:0 12px}}
</style>
<script type="application/json" id="rv-preview-data">` + string(previewData) + `</script>
<script>` + artifactPreviewBootScript + `</script>
</head>
<body>
<header><h1>` + html.EscapeString(manifest.Title) + `</h1><p>` + html.EscapeString(revision) + `</p>` + noteHTML.String() + `</header>
` + tabHTML.String() + `<main class="` + layout + `">
` + sections.String() + `</main>
</body>
</html>
`
	return page, frameCount, nil
}

// artifactPreviewPanel opens the section of the index-th of count frames: a
// tab panel, shown first, when the artifact has several frames.
func artifactPreviewPanel(index, count int) string {
	if count < 2 {
		return "<section>"
	}
	hidden := ""
	if index > 1 {
		hidden = " hidden"
	}
	return fmt.Sprintf(`<section role="tabpanel" id="rv-panel-%d" aria-labelledby="rv-tab-%d"%s>`, index, index, hidden)
}

// artifactPreviewEvidenceIDs lists every well-formed evidence id a frame's
// HTML holds, for a preview Revyl did not check.
func artifactPreviewEvidenceIDs(body []byte) []string {
	ids := []string{}
	for _, id := range artifactPreviewEvidencePattern.FindAllString(string(body), -1) {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func openLocalFile(path string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", path).Start()
	case "linux":
		return exec.Command("xdg-open", path).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", path).Start()
	default:
		return fmt.Errorf("unsupported platform: %s", runtime.GOOS)
	}
}

func newArtifactPreviewCommand() *cobra.Command {
	var open, offline bool
	command := &cobra.Command{
		Use:   "preview [dir]",
		Short: "Render a folder as a local, sandboxed preview page with the Revyl kit",
		Long: `Render a folder (default: the current directory) from its local files into
one static page, written as .revyl-artifact-preview.html inside the folder.
Each HTML frame renders inside the Revyl kit's frame document, in an
<iframe sandbox="allow-scripts"> under the kit's Content-Security-Policy, which
admits only the kit runtime and blocks every network request. When frames
declare queries (frames/<frame-id>.queries.json), preview asks Revyl to capture
them, as revyl artifact check does, and binds the captured values into the
page; without a session or a reachable validator, or with --offline, the frames
render unbound with a note. The page itself never reaches the network, and
screens show as placeholders. The page path is printed; pass --open to open it
in your browser.`,
		Example: `  revyl artifact preview ./my-artifact
  revyl artifact preview ./my-artifact --open
  revyl artifact preview ./my-artifact --offline --json`,
		Args: cobra.MaximumNArgs(1),
		RunE: artifactRunE(func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			manifest, err := readArtifactManifest(dir, nil)
			if err != nil {
				return err
			}
			binding := artifactPreviewBinding{kitVersion: artifactkit.KitVersion}
			if offline && manifest.Kind == string(api.ArtifactKindHtml) {
				if folder, err := readArtifactCheckFolder(dir); err == nil && slices.ContainsFunc(folder.request.Frames, func(frame api.ArtifactValidateFrame) bool { return frame.Queries != nil }) {
					binding.note = "Values are unbound: --offline skips capturing the declared queries."
				}
			} else if manifest.Kind == string(api.ArtifactKindHtml) {
				if binding, err = bindArtifactPreview(cmd, dir); err != nil {
					return err
				}
			}
			page, frameCount, err := renderArtifactPreview(dir, manifest, binding)
			if err != nil {
				return err
			}
			path, err := filepath.Abs(filepath.Join(dir, artifactPreviewFileName))
			if err != nil {
				return err
			}
			// #nosec G306 -- the preview is a page the caller opens in a browser, built from files already in their artifact folder.
			if err := os.WriteFile(path, []byte(page), 0o644); err != nil {
				return fmt.Errorf("artifact preview: write %s: %w", path, err)
			}
			opened := false
			if open {
				if err := openLocalFile(path); err != nil {
					cmd.PrintErrf("Could not open a browser (%v); open %s yourself.\n", err, path)
				} else {
					opened = true
				}
			}
			setArtifactCompletion(cmd, "previewed", manifest.ArtifactID)
			kitRuntime := manifest.Kind == string(api.ArtifactKindHtml)
			if artifactJSONOutput(cmd) {
				result := map[string]interface{}{
					"contract":    "revyl_artifact_preview.v1",
					"path":        path,
					"artifact_id": manifest.ArtifactID,
					"kind":        manifest.Kind,
					"frame_count": frameCount,
					"kit_runtime": kitRuntime,
					"bound":       binding.frames != nil,
					"opened":      opened,
				}
				if kitRuntime {
					result["kit_version"] = binding.kitVersion
				}
				if binding.checkStatus != "" {
					result["check_status"] = binding.checkStatus
				}
				if binding.note != "" {
					result["note"] = binding.note
				}
				return writeIndentedJSON(cmd.OutOrStdout(), result)
			}
			if binding.note != "" {
				cmd.PrintErrln(binding.note)
			}
			cmd.PrintErrln("Preview written. It renders offline and sandboxed.")
			_, err = fmt.Fprintln(cmd.OutOrStdout(), path)
			return err
		}),
	}
	command.Flags().BoolVar(&open, "open", false, "Open the preview in your default browser")
	command.Flags().BoolVar(&offline, "offline", false, "Render without asking Revyl to capture the declared queries")
	command.Flags().Bool("json", false, "Output stable JSON")
	return command
}
