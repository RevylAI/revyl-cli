package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/artifactkit"
)

const (
	artifactCheckStateFileName = ".revyl-artifact-check.json"
	artifactCheckStateContract = "revyl_artifact_check_state.v1"
	artifactCheckAttemptLimit  = 50
	artifactQueriesSuffix      = ".queries.json"
	artifactExitRejected       = 1
	artifactExitDegraded       = 2
	artifactExitUnavailable    = 69
)

var artifactKitElementPattern = regexp.MustCompile(`(?i)<rv-[a-z]`)

var artifactActionPattern = regexp.MustCompile(`(?i)<rv-action\b[^>]*?\bdo\s*=\s*["']([^"']+)["']|\bdata-rv-action\s*=\s*["']([^"']+)["']`)

// artifactChatOnlyActions returns, sorted, the kit actions the frames use that
// only Atlas Chat runs: every action but open_in_atlas, under its current name.
func artifactChatOnlyActions(frames []api.ArtifactValidateFrame) []string {
	known := map[string]bool{}
	for _, action := range artifactkit.Actions {
		known[action] = true
	}
	used := map[string]bool{}
	for _, frame := range frames {
		for _, match := range artifactActionPattern.FindAllStringSubmatch(frame.Html, -1) {
			action := strings.TrimSpace(match[1] + match[2])
			if replacement, ok := artifactkit.ActionReplacements[action]; ok {
				action = replacement
			}
			if known[action] && action != "open_in_atlas" {
				used[action] = true
			}
		}
	}
	actions := make([]string, 0, len(used))
	for action := range used {
		actions = append(actions, action)
	}
	sort.Strings(actions)
	return actions
}

// artifactCheckFolder is a folder's HTML frames and their declared queries as
// one validate request. usesKit records whether any frame declares queries or
// uses kit elements, which publish only after a check.
type artifactCheckFolder struct {
	manifest *artifactManifest
	request  api.ArtifactValidateRequest
	usesKit  bool
}

// artifactCheckState counts the checks a folder has needed since its last
// clean check or push, capped at artifactCheckAttemptLimit.
type artifactCheckState struct {
	Contract string `json:"contract"`
	Attempt  int    `json:"attempt"`
}

func artifactFrameIDIsFileName(id string) bool {
	return id != "" && len(id) <= 128 && id != "." && id != ".." && !strings.ContainsAny(id, "/\\:\x00")
}

func artifactQueriesPath(frameID string) string {
	return artifactFramesDirName + "/" + frameID + artifactQueriesSuffix
}

func readArtifactFrameQueries(dir, frameID string) (map[string]api.ArtifactPageQuery, error) {
	path := artifactQueriesPath(frameID)
	// #nosec G304 -- a frame's queries file inside the artifact folder the caller chose.
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	invalid := func(reason string) error {
		return &artifactCommandError{code: "invalid_queries", message: "cannot read " + path + ": " + reason, nextStep: `Write an object mapping each query name to {"tool": "<capability>", "arguments": {...}, "pick": "<optional.path>"}`}
	}
	if err != nil {
		return nil, invalid(err.Error())
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var queries map[string]api.ArtifactPageQuery
	if err := decoder.Decode(&queries); err != nil {
		return nil, invalid(err.Error())
	}
	return queries, nil
}

// readArtifactCheckFolder reads manifest.json and every HTML frame with its
// queries. A pulled folder and a new, unpushed one are both checkable; legacy
// JSON frames are left out because the kit does not apply to them.
func readArtifactCheckFolder(dir string) (*artifactCheckFolder, error) {
	manifest, err := readArtifactManifest(dir, nil)
	if err != nil {
		return nil, err
	}
	if manifest.Kind != "" && manifest.Kind != string(api.ArtifactKindHtml) {
		return nil, &artifactCommandError{code: "unsupported_kind", message: "check validates html artifacts, and " + dir + " holds a " + manifest.Kind + " artifact", nextStep: "Publish file artifacts with revyl artifact push or revyl artifact upload"}
	}
	mode := api.ArtifactValidateRequestModeAuthor
	folder := &artifactCheckFolder{manifest: manifest, request: api.ArtifactValidateRequest{Mode: &mode}}
	for index, frame := range manifest.Frames {
		if frame.ContentType != "" && frame.ContentType != artifactContentTypeHTML {
			continue
		}
		if !artifactFrameIDIsFileName(frame.ID) {
			return nil, &artifactCommandError{code: "invalid_manifest", message: fmt.Sprintf("frame %d in manifest.json has an id that cannot name a file", index+1), nextStep: "Give every frame a unique UUID id"}
		}
		path := artifactFramePath(frame.ID, artifactContentTypeHTML)
		// #nosec G304 -- a frame file inside the artifact folder the caller chose; the frame id was just checked to be a plain file name.
		body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
		if err != nil {
			return nil, &artifactCommandError{code: "frame_missing", message: "cannot read frame " + path + ": " + err.Error(), nextStep: "Restore the frame file, or remove the frame from manifest.json"}
		}
		if !utf8.Valid(body) {
			return nil, &artifactCommandError{code: "invalid_frame", message: "frame " + path + " is not valid UTF-8", nextStep: "Save the frame as UTF-8 HTML"}
		}
		queries, err := readArtifactFrameQueries(dir, frame.ID)
		if err != nil {
			return nil, err
		}
		input := api.ArtifactValidateFrame{Id: frame.ID, Html: string(body)}
		if queries != nil {
			input.Queries = &queries
		}
		if frame.Title != "" {
			title := frame.Title
			input.Title = &title
		}
		folder.usesKit = folder.usesKit || len(queries) > 0 || artifactKitElementPattern.Match(body)
		folder.request.Frames = append(folder.request.Frames, input)
	}
	return folder, nil
}

func recordArtifactCheckAttempt(dir string) (int, error) {
	path := filepath.Join(dir, artifactCheckStateFileName)
	var state artifactCheckState
	if err := readArtifactJSON(path, &state); err != nil || state.Contract != artifactCheckStateContract || state.Attempt < 0 {
		state = artifactCheckState{}
	}
	state.Contract = artifactCheckStateContract
	state.Attempt = min(state.Attempt+1, artifactCheckAttemptLimit)
	return state.Attempt, writeArtifactFolderJSON(dir, artifactCheckStateFileName, state)
}

func clearArtifactCheckAttempts(dir string) error {
	err := os.Remove(filepath.Join(dir, artifactCheckStateFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// artifactValidationOutage is why a backend could not validate, and whether
// trying again can help. known is false for a backend that does not say.
type artifactValidationOutage struct {
	reason    string
	known     bool
	permanent bool
}

func readArtifactValidationOutage(err error) artifactValidationOutage {
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) {
		return artifactValidationOutage{}
	}
	if apiErr.StatusCode == http.StatusNotFound {
		return artifactValidationOutage{reason: "it predates artifact validation", known: true, permanent: true}
	}
	outage := artifactValidationOutage{reason: strings.TrimSuffix(strings.TrimSpace(apiErr.DetailString("message")), ".")}
	if outage.reason != "" {
		outage.reason = strings.ToLower(outage.reason[:1]) + outage.reason[1:]
	}
	if retryable, ok := apiErr.DetailObject["retryable"].(bool); ok {
		outage.known, outage.permanent = true, !retryable
	}
	return outage
}

func (outage artifactValidationOutage) describe(consequence string) string {
	because := ""
	if outage.reason != "" {
		because = " (" + outage.reason + ")"
	}
	if outage.permanent {
		return "this Revyl backend cannot validate artifacts" + because + ", so " + consequence
	}
	return "artifact validation is unavailable on this Revyl backend right now" + because + ", so " + consequence
}

const artifactUnvalidatedPublishing = "Meanwhile, push publishes plain HTML frames unchecked but refuses frames that declare queries or use kit elements, and revyl artifact preview --offline renders the frames locally"

func artifactValidationUnavailableError(err error) *artifactCommandError {
	outage := readArtifactValidationOutage(err)
	nextStep := "Try again in a few minutes. " + artifactUnvalidatedPublishing
	switch {
	case outage.permanent:
		nextStep = "Retrying won't help: whoever runs this backend has to enable artifact validation. " + artifactUnvalidatedPublishing
	case !outage.known:
		nextStep = "Try again in a few minutes; if it keeps failing, this backend may not run artifact validation. " + artifactUnvalidatedPublishing
	}
	return &artifactCommandError{code: "validation_unavailable", message: outage.describe("nothing was checked"), nextStep: nextStep, exitCode: artifactExitUnavailable}
}

// runArtifactCheck counts one attempt and validates the folder on the server.
// A result that is not rejected ends the run of attempts.
func runArtifactCheck(cmd *cobra.Command, client *api.Client, dir string, folder *artifactCheckFolder) (*api.ArtifactValidateResponse, []byte, error) {
	attempt, err := recordArtifactCheckAttempt(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("artifact check: record the attempt in %s: %w", artifactCheckStateFileName, err)
	}
	response, raw, err := client.ValidateArtifact(cmd.Context(), &folder.request, attempt)
	var apiErr *api.APIError
	switch {
	case errors.Is(err, api.ErrArtifactValidationUnavailable):
		return nil, nil, artifactValidationUnavailableError(err)
	case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity:
		return nil, nil, &artifactCommandError{code: "invalid_request", message: "the server refused the folder as a check request: " + apiErr.Error(), nextStep: "Fix manifest.json, the frames and their .queries.json files, then check again"}
	case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadGateway:
		return nil, nil, &artifactCommandError{code: "validator_failed", message: "the artifact validator failed on the server", nextStep: "Run the check again; if it keeps failing, report it with revyl feedback --type bug"}
	case err != nil:
		return nil, nil, artifactAPIError("artifact check", err)
	}
	if response.Status != api.ArtifactKitStatusRejected {
		if err := clearArtifactCheckAttempts(dir); err != nil {
			return nil, nil, fmt.Errorf("artifact check: reset %s: %w", artifactCheckStateFileName, err)
		}
	}
	return response, raw, nil
}

func artifactCheckExitCode(status api.ArtifactKitStatus, strict bool) int {
	switch status {
	case api.ArtifactKitStatusRejected:
		return artifactExitRejected
	case api.ArtifactKitStatusDegraded:
		if strict {
			return artifactExitDegraded
		}
	}
	return 0
}

func setArtifactCheckCompletion(cmd *cobra.Command, artifactID, status string, response *api.ArtifactValidateResponse) {
	completion := analytics.CommandCompletion{Domain: "artifact", DomainStatus: status, Properties: map[string]interface{}{}}
	if _, err := uuid.Parse(artifactID); err == nil {
		completion.Properties["entity_id"] = artifactID
	}
	if response != nil {
		rejectedFrames := 0
		for _, frame := range response.Frames {
			if frame.Status == api.ArtifactKitStatusRejected {
				rejectedFrames++
			}
		}
		completion.Properties["validation_file_count"] = len(response.Frames)
		completion.Properties["validation_invalid_files"] = rejectedFrames
		completion.Properties["validation_error_count"] = response.Counts.Error
		completion.Properties["validation_warning_count"] = response.Counts.Warning
	}
	analytics.SetCommandCompletion(cmd.Context(), completion)
}

// writeArtifactCheckFixes saves the server's HTML for frames that passed or
// were repaired. Degraded and rejected frames keep the author's file, because
// the server's copy carries render markers rather than fixes.
func writeArtifactCheckFixes(dir string, folder *artifactCheckFolder, response *api.ArtifactValidateResponse) ([]string, error) {
	local := map[string]string{}
	for _, frame := range folder.request.Frames {
		local[frame.Id] = frame.Html
	}
	written := []string{}
	for _, frame := range response.Frames {
		html, sent := local[frame.Id]
		if !sent || frame.Html == html || (frame.Status != api.ArtifactKitStatusPass && frame.Status != api.ArtifactKitStatusRepaired) {
			continue
		}
		path := artifactFramePath(frame.Id, artifactContentTypeHTML)
		err := writeArtifactFolderFile(dir, path, func(w io.Writer) error {
			_, err := io.WriteString(w, frame.Html)
			return err
		})
		if err != nil {
			return written, fmt.Errorf("artifact check: write %s: %w", path, err)
		}
		written = append(written, path)
	}
	return written, nil
}

func artifactPlural(count int, singular, plural string) string {
	if count == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", count, plural)
}

func writeArtifactCheckSummary(w io.Writer, folder *artifactCheckFolder, response *api.ArtifactValidateResponse) error {
	titles := map[string]string{}
	for _, frame := range folder.manifest.Frames {
		titles[frame.ID] = frame.Title
	}
	fmt.Fprintf(w, "%s (kit %d): %s, %s, %s.\n", response.Status, response.KitVersion,
		artifactPlural(response.Counts.Error, "error", "errors"), artifactPlural(response.Counts.Warning, "warning", "warnings"), artifactPlural(response.Counts.Info, "note", "notes"))
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, frame := range response.Frames {
		codes := []string{}
		seen := map[string]bool{}
		counts := api.ArtifactDiagnosticCounts{}
		for _, diagnostic := range frame.Diagnostics {
			switch diagnostic.Severity {
			case "error":
				counts.Error++
			case "warning":
				counts.Warning++
			default:
				counts.Info++
			}
			if !seen[diagnostic.Code] {
				seen[diagnostic.Code] = true
				codes = append(codes, diagnostic.Code)
			}
		}
		label := frame.Id
		if title := titles[frame.Id]; title != "" {
			label = title + " (" + frame.Id + ")"
		}
		fmt.Fprintf(table, "  %s\t%s\t%d error, %d warning, %d note\t%s\n", frame.Status, label, counts.Error, counts.Warning, counts.Info, strings.Join(codes, ", "))
	}
	if err := table.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "\n%s\n", strings.TrimRight(response.Repair, "\n"))
	return err
}

func newArtifactCheckCommand() *cobra.Command {
	var write, strict bool
	command := &cobra.Command{
		Use:   "check [dir]",
		Short: "Validate an artifact folder against the Revyl kit on the server",
		Long: `Validate a folder (default: the current directory) against the Revyl artifact
kit. Check sends manifest.json's HTML frames and each frame's declared queries
(frames/<frame-id>.queries.json) to Revyl, which runs the queries itself and
lints every frame. It never sends query results. Check prints a summary and the
server's repair instructions; --json prints the server's response unchanged.

Statuses: pass and repaired exit 0, rejected exits 1, degraded exits 0, or 2
with --strict. When the server cannot validate right now, check exits 69 with
error_code validation_unavailable. --write saves the server's HTML, with its
lossless fixes applied, into the frames that passed or were repaired.

Check counts consecutive attempts in .revyl-artifact-check.json inside the
folder (at most 50) and sends the count as the X-Revyl-Check-Attempt header; a
check that is not rejected, or a successful push, resets it.`,
		Example: `  revyl artifact check ./my-artifact
  revyl artifact check ./my-artifact --json
  revyl artifact check ./my-artifact --write --strict`,
		Args: cobra.MaximumNArgs(1),
		RunE: artifactRunE(func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			folder, err := readArtifactCheckFolder(dir)
			if err != nil {
				return err
			}
			if len(folder.request.Frames) == 0 {
				return &artifactCommandError{code: "no_html_frames", message: "manifest.json lists no HTML frame to check", nextStep: "Add a frame to manifest.json and write it to frames/<frame-id>.html"}
			}
			client, err := newCommandAPIClient(cmd)
			if err != nil {
				return err
			}
			response, raw, err := runArtifactCheck(cmd, client, dir, folder)
			var commandErr *artifactCommandError
			if errors.As(err, &commandErr) && commandErr.code == "validation_unavailable" {
				setArtifactCheckCompletion(cmd, folder.manifest.ArtifactID, "check_unavailable", nil)
			}
			if err != nil {
				return err
			}
			setArtifactCheckCompletion(cmd, folder.manifest.ArtifactID, "check_"+string(response.Status), response)
			written := []string{}
			if write {
				if written, err = writeArtifactCheckFixes(dir, folder, response); err != nil {
					return err
				}
			}
			if artifactJSONOutput(cmd) {
				if _, err := rawCommandStdout(cmd).Write(append(bytes.TrimRight(raw, "\n"), '\n')); err != nil {
					return err
				}
			} else if err := writeArtifactCheckSummary(cmd.OutOrStdout(), folder, response); err != nil {
				return err
			}
			if len(written) > 0 {
				cmd.PrintErrf("Wrote the server's fixes into %s.\n", strings.Join(written, ", "))
			}
			switch response.Status {
			case api.ArtifactKitStatusRejected:
				cmd.PrintErrf("Fix every error, then run revyl artifact check %s again.\n", dir)
			case api.ArtifactKitStatusRepaired:
				if !write {
					cmd.PrintErrf("The server applied lossless fixes; run revyl artifact check %s --write to keep them in your files.\n", dir)
				}
			}
			if actions := artifactChatOnlyActions(folder.request.Frames); len(actions) > 0 {
				cmd.PrintErrf("Note: frames use %s, which only Atlas Chat runs, so a reader who opens this artifact outside Atlas Chat won't see those buttons. Only open_in_atlas shows everywhere.\n", strings.Join(actions, ", "))
			}
			if response.Status != api.ArtifactKitStatusRejected {
				cmd.PrintErrf("Preview it with revyl artifact preview %s, then publish with revyl artifact push %s.\n", dir, dir)
			}
			if exitCode := artifactCheckExitCode(response.Status, strict); exitCode != 0 {
				return &artifactCommandError{code: "artifact_" + string(response.Status), message: "artifact check: the artifact is " + string(response.Status), exitCode: exitCode, reported: true}
			}
			return nil
		}),
	}
	command.Flags().BoolVar(&write, "write", false, "Save the server's fixed HTML into frames that passed or were repaired")
	command.Flags().BoolVar(&strict, "strict", false, "Exit 2 when the artifact is degraded")
	command.Flags().Bool("json", false, "Print the server's validate response")
	return command
}

// attachArtifactQueries adds each HTML frame's declared queries and the
// validated kit version to a push when the server advertises that publishing
// captures queries. A frame that declares queries is refused by any other
// server, because its bound values would publish empty. A bound frame is sent
// in full, even unchanged, so its values are captured again, and the kit
// version is sent only with new HTML. A carried chat page keeps the values its
// envelope captured. It returns the kit version to send and how many carried
// frames it resent.
func attachArtifactQueries(dir string, frames []api.ArtifactHtmlFrameInput, carriedPages map[string]bool, validation *api.ArtifactValidateResponse) (*int, int, error) {
	captures := validation != nil && validation.PublishCapturesQueries != nil && *validation.PublishCapturesQueries
	resent, sendsHTML := 0, false
	for index := range frames {
		frame := &frames[index]
		if carriedPages[frame.Id.String()] {
			continue
		}
		queries, err := readArtifactFrameQueries(dir, frame.Id.String())
		if err != nil {
			return nil, 0, err
		}
		if len(queries) > 0 {
			if !captures {
				return nil, 0, &artifactCommandError{code: "queries_not_captured", message: "push refused: this server does not capture query results, so frame " + frame.Id.String() + " would publish without its bound values; nothing was pushed", nextStep: "Push to a server with artifact kit writes enabled, or remove the frame's queries file and its bindings"}
			}
			if frame.Html == nil {
				path := artifactFramePath(frame.Id.String(), artifactContentTypeHTML)
				// #nosec G304 -- a frame file inside the artifact folder the caller chose, named by the frame's UUID.
				body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
				if err != nil {
					return nil, 0, &artifactCommandError{code: "frame_missing", message: "cannot read frame " + path + ": " + err.Error(), nextStep: "Restore the frame file, or remove its queries file"}
				}
				html := string(body)
				frame.Html, frame.CarrySha256 = &html, nil
				resent++
			}
			frame.Queries = &queries
		}
		sendsHTML = sendsHTML || frame.Html != nil
	}
	if !captures || !sendsHTML {
		return nil, resent, nil
	}
	kitVersion := validation.KitVersion
	return &kitVersion, resent, nil
}

// checkArtifactBeforePush validates an HTML folder before it publishes and
// returns the validation, or nil when it did not run: the folder has no HTML
// frame, or the server cannot validate and the folder is plain HTML.
func checkArtifactBeforePush(cmd *cobra.Command, client *api.Client, dir, artifactID string) (*api.ArtifactValidateResponse, error) {
	folder, err := readArtifactCheckFolder(dir)
	if err != nil {
		return nil, err
	}
	if len(folder.request.Frames) == 0 {
		return nil, nil
	}
	response, _, err := runArtifactCheck(cmd, client, dir, folder)
	var commandErr *artifactCommandError
	if errors.As(err, &commandErr) && commandErr.code == "validation_unavailable" {
		if !folder.usesKit {
			cmd.PrintErrln("Artifact validation is unavailable; publishing these plain HTML frames unchecked.")
			return nil, nil
		}
		setArtifactCheckCompletion(cmd, artifactID, "check_unavailable", nil)
		commandErr.message = "push refused: this folder declares queries or uses kit elements, which publish only after a check, but " + strings.TrimSuffix(commandErr.message, ", so nothing was checked") + "; nothing was pushed"
		return nil, commandErr
	}
	if err != nil {
		return nil, err
	}
	switch response.Status {
	case api.ArtifactKitStatusRejected:
		setArtifactCheckCompletion(cmd, artifactID, "check_rejected", response)
		cmd.PrintErrln(response.Repair)
		return nil, &artifactCommandError{code: "artifact_rejected", message: "push refused: the check rejected the artifact; nothing was pushed", nextStep: "Run revyl artifact check " + dir + ", fix every error, and push again", exitCode: artifactExitRejected}
	case api.ArtifactKitStatusRepaired:
		cmd.PrintErrf("The check found lossless fixes your files do not have yet; run revyl artifact check %s --write to keep them.\n", dir)
	}
	setArtifactCheckCompletion(cmd, artifactID, "check_"+string(response.Status), response)
	return response, nil
}
