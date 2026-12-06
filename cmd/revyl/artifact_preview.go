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
	// results from the page's inert JSON data block, and sizes the frame.
	artifactPreviewBootScript = `(() => {
  const frameOf = (source) => Array.from(document.querySelectorAll("iframe[data-rv-frame]")).find((frame) => frame.contentWindow === source);
  addEventListener("message", (event) => {
    const frame = frameOf(event.source);
    const message = event.data;
    if (!frame || !message || message.rv !== 1) return;
    if (message.type === "boot") {
      const preview = JSON.parse(document.getElementById("rv-preview-data").textContent);
      const entry = preview.frames[frame.dataset.rvFrame] || {};
      frame.contentWindow.postMessage({ rv: 1, type: "init", theme: "light", layout: preview.layout, evidence: {}, results: entry.results || {}, queries: entry.queries || {}, meta: entry.meta || {} }, "*");
    } else if ((message.type === "resize" || message.type === "ready") && message.height > 0) {
      frame.style.height = Math.min(Math.ceil(message.height) + 2, 20000) + "px";
    }
  });
})();`
)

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
	Results map[string]interface{}           `json:"results"`
	Queries map[string]api.ArtifactPageQuery `json:"queries"`
	Meta    map[string]string                `json:"meta"`
}

// bindArtifactPreview asks the server to capture the folder's declared
// queries. It never fails the preview: without a session, a reachable
// validator or any declared query, frames render unbound with a note.
func bindArtifactPreview(cmd *cobra.Command, dir string) (artifactPreviewBinding, error) {
	binding := artifactPreviewBinding{kitVersion: artifactkit.KitVersion}
	folder, err := readArtifactCheckFolder(dir)
	if err != nil {
		return binding, err
	}
	declared := slices.ContainsFunc(folder.request.Frames, func(frame api.ArtifactValidateFrame) bool { return frame.Queries != nil })
	if !declared {
		return binding, nil
	}
	apiKey, err := auth.NewManager().GetActiveToken()
	if err != nil || strings.TrimSpace(apiKey) == "" {
		binding.note = "Values are unbound: you are not signed in, so Revyl did not capture the declared queries. Run revyl auth login, then preview again."
		return binding, nil
	}
	devMode, _ := cmd.Flags().GetBool("dev")
	response, _, err := api.NewClientWithDevMode(apiKey, devMode).ValidateArtifact(cmd.Context(), &folder.request, 0)
	switch {
	case errors.Is(err, api.ErrArtifactValidationUnavailable):
		binding.note = "Values are unbound: " + readArtifactValidationOutage(err).describe("the declared queries were not captured") + "."
		return binding, nil
	case err != nil:
		binding.note = "Values are unbound: Revyl could not capture the declared queries. Run revyl artifact check " + dir + " to see why."
		return binding, nil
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
			if contentType == artifactContentTypeJSON {
				fmt.Fprintf(&sections, "<section><h2>%s</h2><iframe sandbox=\"\" referrerpolicy=\"no-referrer\" loading=\"lazy\" title=\"%s\" srcdoc=\"%s\"></iframe></section>\n",
					html.EscapeString(frame.Title), html.EscapeString(frame.Title), html.EscapeString(artifactPreviewFrameDocument(body, contentType)))
				continue
			}
			queries, err := readArtifactFrameQueries(dir, frame.ID)
			if err != nil {
				return "", 0, err
			}
			data := artifactPreviewFrameData{Results: map[string]interface{}{}, Queries: queries, Meta: map[string]string{}}
			if validated, bound := binding.frames[frame.ID]; bound {
				data.Results = validated.Results
				data.Meta["frozen_at"] = validated.CapturedAt.UTC().Format(time.RFC3339)
			}
			key := strconv.Itoa(frameCount)
			frameData[key] = data
			document, err := artifactkit.FrameDocument(binding.kitVersion, string(body))
			if err != nil {
				return "", 0, err
			}
			fmt.Fprintf(&sections, "<section><h2>%s</h2><iframe sandbox=\"allow-scripts\" data-rv-frame=\"%s\" referrerpolicy=\"no-referrer\" loading=\"lazy\" title=\"%s\" srcdoc=\"%s\"></iframe></section>\n",
				html.EscapeString(frame.Title), key, html.EscapeString(frame.Title), html.EscapeString(document))
		}
		notes = append(notes, fmt.Sprintf("Rendered with the Revyl kit %d, offline: the page makes no network requests.", binding.kitVersion))
		if binding.checkStatus != "" {
			notes = append(notes, "Values were captured by Revyl; the check status is "+binding.checkStatus+".")
		}
		notes = append(notes, "Screens and other captures show as placeholders, because the preview does not download images.")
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
	previewData, err := json.Marshal(map[string]interface{}{"layout": kitLayout, "frames": frameData})
	if err != nil {
		return "", 0, err
	}
	policy := "default-src 'none'; script-src " + strings.Join(scriptHashes, " ") + "; style-src 'unsafe-inline'; img-src data: blob:; media-src data:; font-src data:; connect-src 'none'; base-uri 'none'; form-action 'none'"
	var noteHTML strings.Builder
	for _, note := range notes {
		noteHTML.WriteString("<p>" + html.EscapeString(note) + "</p>")
	}
	page := `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="` + policy + `">
<meta name="referrer" content="no-referrer">
<title>` + html.EscapeString(manifest.Title) + ` - local preview</title>
<style>
body{margin:0;font:14px system-ui,sans-serif;background:#f4f4f5;color:#18181b}
header{padding:16px 24px;background:#fff;border-bottom:1px solid #e4e4e7}
h1{margin:0;font-size:18px}h2{margin:0 0 8px;font-size:13px;font-weight:600}
header p{margin:4px 0 0;color:#52525b}
main{padding:24px;display:grid;gap:24px}
main.board{grid-template-columns:repeat(auto-fill,minmax(420px,1fr))}
iframe{width:100%;height:640px;border:1px solid #d4d4d8;border-radius:8px;background:#fff;resize:vertical}
main.page iframe{height:calc(100vh - 160px)}
img{max-width:100%}
</style>
<script type="application/json" id="rv-preview-data">` + string(previewData) + `</script>
<script>` + artifactPreviewBootScript + `</script>
</head>
<body>
<header><h1>` + html.EscapeString(manifest.Title) + `</h1><p>` + html.EscapeString(fmt.Sprintf("%s artifact, revision %d, local files.", manifest.Kind, manifest.RevisionNumber)) + `</p>` + noteHTML.String() + `</header>
<main class="` + layout + `">
` + sections.String() + `</main>
</body>
</html>
`
	return page, frameCount, nil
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
				binding.note = "Values are unbound: --offline skips capturing the declared queries."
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
