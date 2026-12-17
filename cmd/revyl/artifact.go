package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/ui"
)

const (
	artifactManifestFileName = "manifest.json"
	artifactBaseFileName     = ".revyl-artifact-base"
	artifactFramesDirName    = "frames"
	artifactManifestContract = "revyl_artifact_manifest.v1"
	artifactBaseContract     = "revyl_artifact_base.v1"
	artifactTitleMaxRunes    = 160
	artifactContentTypeHTML  = "text/html"
	artifactContentTypeJSON  = "application/json"
)

// artifactManifest is the folder contract written by pull. The hidden base
// marker holds the same shape as pulled, so push can diff the folder against it.
type artifactManifest struct {
	Contract       string `json:"contract"`
	ArtifactID     string `json:"artifact_id"`
	Kind           string `json:"kind"`
	Title          string `json:"title"`
	Visibility     string `json:"visibility"`
	RevisionID     string `json:"revision_id"`
	RevisionNumber int    `json:"revision_number"`
	// DisplayRevisionNumber is the number people see for the revision, which
	// pull and push print; revision_number is its storage order.
	DisplayRevisionNumber int                     `json:"display_revision_number,omitempty"`
	Frames                []artifactManifestFrame `json:"frames,omitempty"`
	File                  *artifactManifestFile   `json:"file,omitempty"`
}

type artifactManifestFrame struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	ContentType string `json:"content_type"`
	Sha256      string `json:"sha256"`
	Path        string `json:"path"`
	// QueriesSha256 hashes the frame's queries file as pulled or pushed, so
	// push sees an edit to the queries alone.
	QueriesSha256 string `json:"queries_sha256,omitempty"`
	// SourceSha256 is the stored blob pull converted this frame from, an
	// Atlas Chat page envelope; push carries that blob while the frame's
	// HTML is unchanged.
	SourceSha256 string `json:"source_sha256,omitempty"`
}

type artifactManifestFile struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int    `json:"size_bytes"`
	Sha256      string `json:"sha256"`
	RenderTier  string `json:"render_tier"`
	Path        string `json:"path"`
}

type artifactDownload struct {
	blob    api.ArtifactBlob
	path    string
	frameID string
	// queriesOf names the frame whose stored data this download is; pull
	// keeps only its query definitions, as the frame's queries file.
	queriesOf string
}

// artifactCommandError is a failure with a stable --json error_code and the
// next useful action. A non-zero exitCode replaces exit status 1; reported
// marks an outcome the command already printed, so --json adds no envelope.
type artifactCommandError struct {
	code             string
	message          string
	nextStep         string
	latestRevisionID string
	exitCode         int
	reported         bool
}

func (e *artifactCommandError) Error() string {
	if e.nextStep == "" {
		return e.message
	}
	return e.message + ". " + e.nextStep
}

type artifactErrorJSON struct {
	Success          bool   `json:"success"`
	Action           string `json:"action"`
	ErrorCode        string `json:"error_code"`
	Error            string `json:"error"`
	NextStep         string `json:"next_step,omitempty"`
	HTTPStatus       int    `json:"http_status,omitempty"`
	LatestRevisionID string `json:"latest_revision_id,omitempty"`
}

func newArtifactCommand() *cobra.Command {
	command := &cobra.Command{
		Use:     "artifact",
		Aliases: []string{"artifacts"},
		Short:   "Open, link, download, pull, check, push, upload and delete organization artifacts",
		Long: `Work with your organization's artifacts: HTML artifacts made of frames and
file artifacts. Open an artifact's page, print its link, summarize it or
download it, as its page does. Pull an artifact into a folder, edit its frames
locally, check them against the Revyl kit, preview them in a sandboxed page, and
push a new revision. Upload creates a file artifact, or a new revision of one.
Artifacts are visible to your whole organization.`,
		Args: cobra.NoArgs,
	}
	command.AddCommand(
		newArtifactListCommand(),
		newArtifactRevisionsCommand(),
		newArtifactGetCommand(),
		newArtifactOpenCommand(),
		newArtifactLinkCommand(),
		newArtifactDownloadCommand(),
		newArtifactPullCommand(),
		newArtifactCheckCommand(),
		newArtifactPreviewCommand(),
		newArtifactPushCommand(),
		newArtifactUploadCommand(),
		newArtifactDeleteCommand(),
	)
	return command
}

func artifactJSONOutput(cmd *cobra.Command) bool {
	local, _ := cmd.Flags().GetBool("json")
	global, _ := cmd.Root().PersistentFlags().GetBool("json")
	return local || global
}

// artifactRunE writes a failed command's stable error envelope to stdout in
// --json mode; the error still reaches stderr and the exit status.
func artifactRunE(run func(cmd *cobra.Command, args []string) error) func(cmd *cobra.Command, args []string) error {
	return func(cmd *cobra.Command, args []string) error {
		err := run(cmd, args)
		if err == nil {
			return nil
		}
		var commandErr *artifactCommandError
		isCommandErr := errors.As(err, &commandErr)
		if artifactJSONOutput(cmd) && !(isCommandErr && commandErr.reported) {
			envelope := artifactErrorJSON{Action: "artifact " + cmd.Name(), ErrorCode: "request_failed", Error: err.Error()}
			var apiErr *api.APIError
			switch {
			case isCommandErr:
				envelope.ErrorCode, envelope.Error, envelope.NextStep, envelope.LatestRevisionID = commandErr.code, commandErr.message, commandErr.nextStep, commandErr.latestRevisionID
			case errors.As(err, &apiErr):
				envelope.HTTPStatus = apiErr.StatusCode
				if code := apiErr.DetailString("code"); code != "" {
					envelope.ErrorCode = code
				}
			}
			if envelope.NextStep == "" {
				envelope.NextStep = notSignedInNextStep(cmd.Context(), err)
			}
			_ = writeIndentedJSON(cmd.OutOrStdout(), envelope)
		}
		if artifactJSONOutput(cmd) {
			err = stdoutJSONErrorWritten{err}
		}
		if isCommandErr && commandErr.exitCode != 0 {
			return &commandExitError{code: commandErr.exitCode, err: analytics.CompletedWithExitCode(err, analytics.CommandCompletion{ExitCode: commandErr.exitCode})}
		}
		return err
	}
}

func artifactAPIError(action string, err error) error {
	var apiErr *api.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return &artifactCommandError{code: "not_found", message: action + ": the artifact was not found or is not visible to you", nextStep: "Check the id with revyl artifact list"}
	}
	return fmt.Errorf("%s: %w", action, err)
}

func artifactAgentRunID() (*uuid.UUID, error) {
	value := strings.TrimSpace(os.Getenv(agentRunIDEnvironmentVariable))
	if value == "" {
		return nil, nil
	}
	parsed, err := uuid.Parse(value)
	if err != nil {
		return nil, usageErrorf("%s is not an agent run ID (a UUID)", agentRunIDEnvironmentVariable)
	}
	return &parsed, nil
}

func parseArtifactUUID(name, value string) (string, error) {
	parsed, err := uuid.Parse(strings.TrimSpace(value))
	if err != nil {
		return "", usageErrorf("%s must be a UUID", name)
	}
	return parsed.String(), nil
}

// artifactVisibilityEnvironmentVariable is set to "org" where Revyl publishes
// every artifact org-visible, as inside an Atlas Chat run.
const artifactVisibilityEnvironmentVariable = "REVYL_ARTIFACT_VISIBILITY"

func artifactVisibilityFlag(cmd *cobra.Command, value string) (string, bool, error) {
	if !cmd.Flags().Changed("visibility") {
		return "", false, nil
	}
	if value != "private" && value != "org" {
		return "", false, usageErrorf("--visibility must be org")
	}
	if value == "private" && os.Getenv(artifactVisibilityEnvironmentVariable) == "org" {
		return "", false, usageErrorf("Atlas Chat artifacts are org-visible: drop --visibility private")
	}
	return value, true, nil
}

func setArtifactCompletion(cmd *cobra.Command, status, artifactID string) {
	completion := analytics.CommandCompletion{Domain: "artifact", DomainStatus: status}
	if artifactID != "" {
		completion.Properties = map[string]interface{}{"entity_id": artifactID}
	}
	analytics.SetCommandCompletion(cmd.Context(), completion)
}

func newArtifactListCommand() *cobra.Command {
	var kind, conversation, cursor string
	var limit int
	command := &cobra.Command{
		Use:   "list",
		Short: "List artifacts visible to you in your organization",
		Example: `  revyl artifact list
  revyl artifact list --kind html --limit 20 --json
  revyl artifact list --cursor <next_cursor>`,
		Args: cobra.NoArgs,
		RunE: artifactRunE(func(cmd *cobra.Command, _ []string) error {
			if kind != "" && kind != "html" && kind != "file" {
				return usageErrorf("--kind must be html or file")
			}
			if limit < 1 || limit > 100 {
				return usageErrorf("--limit must be between 1 and 100")
			}
			options := api.ArtifactListOptions{Kind: kind, Cursor: cursor, Limit: limit}
			var err error
			if conversation != "" {
				if options.AgentConversationID, err = parseArtifactUUID("--conversation", conversation); err != nil {
					return err
				}
			}
			client, err := newCommandAPIClient(cmd)
			if err != nil {
				return err
			}
			page, err := client.ListArtifacts(cmd.Context(), options)
			if err != nil {
				return artifactAPIError("artifact list", err)
			}
			setArtifactCompletion(cmd, "listed", "")
			if artifactJSONOutput(cmd) {
				return writeIndentedJSON(cmd.OutOrStdout(), map[string]interface{}{
					"contract":    "revyl_artifact_list.v1",
					"items":       page.Items,
					"next_cursor": page.NextCursor,
				})
			}
			if len(page.Items) == 0 {
				cmd.PrintErrln("No artifacts found.")
				return nil
			}
			table := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(table, "ID\tKIND\tVISIBILITY\tUPDATED\tTITLE")
			for _, item := range page.Items {
				fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", item.Id, item.Kind, item.Visibility, item.UpdatedAt.UTC().Format("2006-01-02 15:04"), item.Title)
			}
			if err := table.Flush(); err != nil {
				return err
			}
			if page.NextCursor != nil {
				cmd.PrintErrf("More artifacts: revyl artifact list --cursor %s\n", *page.NextCursor)
			}
			return nil
		}),
	}
	command.Flags().StringVar(&kind, "kind", "", "Only html or file artifacts")
	command.Flags().StringVar(&conversation, "conversation", "", "Only artifacts of this agent conversation id")
	command.Flags().StringVar(&cursor, "cursor", "", "Continue from a previous page's next_cursor")
	command.Flags().IntVar(&limit, "limit", 50, "Artifacts per page (1-100)")
	command.Flags().Bool("json", false, "Output stable JSON")
	return command
}

// artifactRevisionNumber is the number people see for a revision, or its stored
// number from a server that predates display numbering.
func artifactRevisionNumber(revision api.ArtifactRevision) int {
	if revision.DisplayRevisionNumber != nil {
		return *revision.DisplayRevisionNumber
	}
	return revision.RevisionNumber
}

// artifactAppURL is an app page under /artifacts/<artifact-id>/.
func artifactAppURL(cmd *cobra.Command, artifactID string, segments ...string) string {
	devMode, _ := cmd.Flags().GetBool("dev")
	appURL := strings.TrimRight(config.GetAppURL(devMode), "/")
	if warning := loopbackArtifactLinkWarning(appURL, config.GetBackendURL(devMode)); warning != "" && loopbackLinkWarnedCommand != cmd {
		loopbackLinkWarnedCommand = cmd
		fmt.Fprintln(cmd.ErrOrStderr(), warning)
	}
	link := appURL + "/artifacts/" + url.PathEscape(artifactID)
	for _, segment := range segments {
		link += "/" + url.PathEscape(segment)
	}
	return link
}

var loopbackLinkWarnedCommand *cobra.Command

// loopbackArtifactLinkWarning names a link that opens only on this machine:
// the app URL is a loopback address while the backend is not, so an agent
// that hands the link on would be handing on a dead one.
func loopbackArtifactLinkWarning(appURL, backendURL string) string {
	if !isLoopbackURL(appURL) || isLoopbackURL(backendURL) {
		return ""
	}
	return "Warning: artifact links use " + appURL + ", which opens only on this machine, but the backend is " + backendURL + ". Set REVYL_APP_URL to the app's public URL; don't share these links."
}

func isLoopbackURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := parsed.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// artifactRevisionURL is the app page that opens one revision.
func artifactRevisionURL(cmd *cobra.Command, artifactID, revisionID string) string {
	return artifactAppURL(cmd, artifactID, "revisions", revisionID)
}

type artifactRevisionItem struct {
	RevisionID string    `json:"revision_id"`
	Number     int       `json:"number"`
	CreatedAt  time.Time `json:"created_at"`
	Source     string    `json:"source"`
	Summary    string    `json:"summary"`
	URL        string    `json:"url"`
}

func newArtifactRevisionsCommand() *cobra.Command {
	var cursor string
	var limit int
	command := &cobra.Command{
		Use:   "revisions <artifact-id>",
		Short: "List an artifact's revisions, newest first, each with its number and link",
		Long: `List the revisions of an artifact as people see them, newest first. Each
revision has the number Revyl shows for it and a link that opens exactly that
revision in the app. An agent run's in-between saves fold into the revision it
finished with, so they are not listed.`,
		Example: `  revyl artifact revisions <artifact-id>
  revyl artifact revisions <artifact-id> --json
  revyl artifact revisions <artifact-id> --cursor <next_cursor>`,
		Args: cobra.ExactArgs(1),
		RunE: artifactRunE(func(cmd *cobra.Command, args []string) error {
			artifactID, err := parseArtifactUUID("artifact id", args[0])
			if err != nil {
				return err
			}
			if limit < 1 || limit > 100 {
				return usageErrorf("--limit must be between 1 and 100")
			}
			client, err := newCommandAPIClient(cmd)
			if err != nil {
				return err
			}
			page, err := client.ListArtifactRevisions(cmd.Context(), artifactID, cursor, limit)
			if err != nil {
				return artifactAPIError("artifact revisions", err)
			}
			setArtifactCompletion(cmd, "revisions_listed", artifactID)
			items := make([]artifactRevisionItem, 0, len(page.Items))
			for _, revision := range page.Items {
				items = append(items, artifactRevisionItem{
					RevisionID: revision.Id.String(),
					Number:     artifactRevisionNumber(revision),
					CreatedAt:  revision.CreatedAt,
					Source:     string(revision.Source),
					Summary:    revision.Summary,
					URL:        artifactRevisionURL(cmd, artifactID, revision.Id.String()),
				})
			}
			if artifactJSONOutput(cmd) {
				return writeIndentedJSON(cmd.OutOrStdout(), map[string]interface{}{
					"contract":    "revyl_artifact_revisions.v1",
					"artifact_id": artifactID,
					"items":       items,
					"next_cursor": page.NextCursor,
				})
			}
			if len(items) == 0 {
				cmd.PrintErrln("No revisions found.")
				return nil
			}
			table := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(table, "REVISION\tCREATED\tSOURCE\tLINK")
			for _, item := range items {
				fmt.Fprintf(table, "%d\t%s\t%s\t%s\n", item.Number, item.CreatedAt.UTC().Format("2006-01-02 15:04"), item.Source, item.URL)
			}
			if err := table.Flush(); err != nil {
				return err
			}
			if page.NextCursor != nil {
				cmd.PrintErrf("More revisions: revyl artifact revisions %s --cursor %s\n", artifactID, *page.NextCursor)
			}
			return nil
		}),
	}
	command.Flags().StringVar(&cursor, "cursor", "", "Continue from a previous page's next_cursor")
	command.Flags().IntVar(&limit, "limit", 50, "Revisions per page (1-100)")
	command.Flags().Bool("json", false, "Output stable JSON")
	return command
}

func newArtifactDeleteCommand() *cobra.Command {
	var force bool
	command := &cobra.Command{
		Use:   "delete <artifact-id>",
		Short: "Delete an artifact for good, with all its revisions",
		Long: `Delete an artifact for good, with every revision of it. It cannot be undone.
You need the Member role and must be able to see the artifact. Without --force
it asks first, and with --json or no terminal to ask in it refuses instead.`,
		Example: `  revyl artifact delete <artifact-id>
  revyl artifact delete <artifact-id> --force --json`,
		Args: cobra.ExactArgs(1),
		RunE: artifactRunE(func(cmd *cobra.Command, args []string) error {
			artifactID, err := parseArtifactUUID("artifact id", args[0])
			if err != nil {
				return err
			}
			client, err := newCommandAPIClient(cmd)
			if err != nil {
				return err
			}
			detail, err := client.GetArtifact(cmd.Context(), artifactID)
			if err != nil {
				return artifactAPIError("artifact delete", err)
			}
			if !force {
				if artifactJSONOutput(cmd) || !term.IsTerminal(int(os.Stdin.Fd())) {
					return usageErrorf("artifact delete asks before deleting; pass --force to delete %s without asking", artifactID)
				}
				confirmed, promptErr := ui.PromptConfirm(fmt.Sprintf("Delete artifact %q and all its revisions for good?", detail.Artifact.Title), false)
				if promptErr != nil || !confirmed {
					setArtifactCompletion(cmd, "delete_cancelled", artifactID)
					cmd.PrintErrln("Cancelled; nothing was deleted.")
					return nil
				}
			}
			if err := client.DeleteArtifact(cmd.Context(), artifactID); err != nil {
				var apiErr *api.APIError
				if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict && apiErr.DetailString("code") == "chat_artifact" {
					return &artifactCommandError{code: "chat_artifact", message: "artifact delete: Atlas Chat still keeps this artifact in its own tables, so it cannot be deleted yet"}
				}
				return artifactAPIError("artifact delete", err)
			}
			setArtifactCompletion(cmd, "deleted", artifactID)
			if artifactJSONOutput(cmd) {
				return writeIndentedJSON(cmd.OutOrStdout(), map[string]interface{}{
					"contract":    "revyl_artifact_deleted.v1",
					"success":     true,
					"artifact_id": artifactID,
					"title":       detail.Artifact.Title,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted artifact %s (%s)\n", artifactID, detail.Artifact.Title)
			return nil
		}),
	}
	command.Flags().BoolVarP(&force, "force", "f", false, "Delete without asking first")
	command.Flags().Bool("json", false, "Output stable JSON")
	return command
}

func artifactFramePath(frameID, contentType string) string {
	extension := ".html"
	if contentType == artifactContentTypeJSON {
		extension = ".json"
	}
	return artifactFramesDirName + "/" + frameID + extension
}

// artifactLocalFilename keeps a server filename inside the pulled folder and
// clear of the names the folder contract reserves.
func artifactLocalFilename(filename string) string {
	name := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(filename)
	switch {
	case name == "" || name == "." || name == "..":
		return "file"
	case strings.HasPrefix(name, ".") || name == artifactManifestFileName || name == artifactFramesDirName:
		return "file-" + strings.TrimLeft(name, ".")
	}
	return name
}

// artifactSnapshot describes a revision as the folder holds it. filePath keeps
// a file artifact at its existing local name; empty derives it.
func artifactSnapshot(artifact api.Artifact, title, visibility string, revision api.ArtifactRevision, filePath string) (artifactManifest, []artifactDownload, error) {
	manifest := artifactManifest{
		Contract:              artifactManifestContract,
		ArtifactID:            artifact.Id.String(),
		Kind:                  string(artifact.Kind),
		Title:                 title,
		Visibility:            visibility,
		RevisionID:            revision.Id.String(),
		RevisionNumber:        revision.RevisionNumber,
		DisplayRevisionNumber: artifactRevisionNumber(revision),
	}
	var downloads []artifactDownload
	switch artifact.Kind {
	case api.ArtifactKindHtml:
		document, err := revision.Document.AsHtmlArtifactDocument()
		if err != nil {
			return manifest, nil, fmt.Errorf("read the html revision: %w", err)
		}
		for _, frame := range document.Frames {
			path := artifactFramePath(frame.Id.String(), frame.Blob.ContentType)
			manifest.Frames = append(manifest.Frames, artifactManifestFrame{ID: frame.Id.String(), Title: frame.Title, ContentType: frame.Blob.ContentType, Sha256: frame.Blob.Sha256, Path: path})
			downloads = append(downloads, artifactDownload{blob: frame.Blob, path: path, frameID: frame.Id.String()})
			if frame.Data != nil {
				downloads = append(downloads, artifactDownload{blob: *frame.Data, path: artifactQueriesPath(frame.Id.String()), queriesOf: frame.Id.String()})
			}
		}
	case api.ArtifactKindFile:
		document, err := revision.Document.AsFileArtifactDocument()
		if err != nil {
			return manifest, nil, fmt.Errorf("read the file revision: %w", err)
		}
		if filePath == "" {
			filePath = artifactLocalFilename(document.Filename)
		}
		manifest.File = &artifactManifestFile{Filename: document.Filename, ContentType: document.VerifiedContentType, SizeBytes: document.VerifiedByteSize, Sha256: document.Blob.Sha256, RenderTier: string(document.RenderTier), Path: filePath}
		downloads = append(downloads, artifactDownload{blob: document.Blob, path: filePath})
	default:
		return manifest, nil, fmt.Errorf("artifact kind %q is not supported by this CLI version; upgrade with revyl upgrade", artifact.Kind)
	}
	return manifest, downloads, nil
}

func writeArtifactFileAtomically(path string, write func(io.Writer) error) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".revyl-tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if err := write(temporary); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	// #nosec G302 -- pulled artifact files are a working copy the caller edits and shares, readable like a checkout.
	if err := os.Chmod(temporary.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

// writeArtifactFolderFile writes name, a slash path inside the artifact folder
// dir, through an os.Root, so a symlink in the folder cannot carry the write
// outside it.
func writeArtifactFolderFile(dir, name string, write func(io.Writer) error) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	name = filepath.FromSlash(name)
	// #nosec G301 -- the artifact folder is a working copy the caller chose, with a checkout's normal directory mode.
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	temporary := filepath.Join(filepath.Dir(name), ".revyl-tmp-"+hex.EncodeToString(suffix))
	file, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(temporary) }()
	if err := write(file); err != nil {
		return errors.Join(err, file.Close())
	}
	// #nosec G302 -- pulled artifact files are a working copy the caller edits and shares, readable like a checkout.
	if err := file.Chmod(0o644); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := file.Close(); err != nil {
		return err
	}
	return root.Rename(temporary, name)
}

func writeArtifactFolderJSON(dir, name string, value interface{}) error {
	return writeArtifactFolderFile(dir, name, func(w io.Writer) error {
		encoder := json.NewEncoder(w)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		return encoder.Encode(value)
	})
}

func writeArtifactJSON(path string, value interface{}) error {
	return writeArtifactFileAtomically(path, func(w io.Writer) error {
		encoder := json.NewEncoder(w)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		return encoder.Encode(value)
	})
}

func readArtifactJSON(path string, value interface{}) error {
	// #nosec G304 -- a JSON file inside the artifact folder the caller chose.
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

func readArtifactBase(dir string) (*artifactManifest, error) {
	var base artifactManifest
	err := readArtifactJSON(filepath.Join(dir, artifactBaseFileName), &base)
	if errors.Is(err, os.ErrNotExist) {
		return nil, &artifactCommandError{code: "not_a_pulled_folder", message: dir + " holds no pulled artifact (no " + artifactBaseFileName + ")", nextStep: "Run revyl artifact pull <artifact-id> " + dir + " first"}
	}
	if err != nil || base.Contract != artifactBaseContract || base.ArtifactID == "" || base.RevisionID == "" {
		return nil, &artifactCommandError{code: "invalid_folder", message: "the base marker " + filepath.Join(dir, artifactBaseFileName) + " is unreadable", nextStep: "Pull the artifact into a new folder"}
	}
	return &base, nil
}

func readArtifactManifest(dir string, base *artifactManifest) (*artifactManifest, error) {
	var manifest artifactManifest
	if err := readArtifactJSON(filepath.Join(dir, artifactManifestFileName), &manifest); err != nil {
		return nil, &artifactCommandError{code: "invalid_manifest", message: "cannot read " + filepath.Join(dir, artifactManifestFileName) + ": " + err.Error(), nextStep: "Fix the JSON, or pull the artifact into a new folder"}
	}
	if manifest.Kind == "" && manifest.ArtifactID == "" {
		manifest.Kind = string(api.ArtifactKindHtml)
	}
	if base != nil && (manifest.ArtifactID != base.ArtifactID || manifest.Kind != base.Kind) {
		return nil, &artifactCommandError{code: "invalid_manifest", message: "manifest.json names another artifact or kind than the folder was pulled from", nextStep: "Restore artifact_id and kind in manifest.json"}
	}
	return &manifest, nil
}

// readArtifactPushFolder reads a pulled folder, or a new one whose
// manifest.json has no artifact_id, which push publishes as a new html artifact.
func readArtifactPushFolder(dir string) (base, manifest *artifactManifest, creating bool, err error) {
	base, err = readArtifactBase(dir)
	if err == nil {
		manifest, err = readArtifactManifest(dir, base)
		return base, manifest, false, err
	}
	var commandErr *artifactCommandError
	if !errors.As(err, &commandErr) || commandErr.code != "not_a_pulled_folder" {
		return nil, nil, false, err
	}
	commandErr.nextStep = "Run revyl artifact pull <artifact-id> " + dir + " first, or write a manifest.json with no artifact_id to create a new artifact"
	if _, statErr := os.Stat(filepath.Join(dir, artifactManifestFileName)); errors.Is(statErr, os.ErrNotExist) {
		return nil, nil, false, commandErr
	}
	if manifest, err = readArtifactManifest(dir, nil); err != nil {
		return nil, nil, false, err
	}
	if manifest.ArtifactID != "" {
		return nil, nil, false, commandErr
	}
	if manifest.Kind != "" && manifest.Kind != string(api.ArtifactKindHtml) {
		return nil, nil, false, &artifactCommandError{code: "invalid_manifest", message: "push creates only html artifacts", nextStep: "Publish a file with revyl artifact upload"}
	}
	if strings.TrimSpace(manifest.Title) == "" || len(manifest.Frames) == 0 {
		return nil, nil, false, &artifactCommandError{code: "invalid_manifest", message: "a new artifact needs a title and at least one frame in manifest.json", nextStep: "Set title and list each frames/<frame-id>.html in frames"}
	}
	return &artifactManifest{Kind: string(api.ArtifactKindHtml), Title: manifest.Title, Visibility: string(api.ArtifactCreateRequestVisibilityOrg)}, manifest, true, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// artifactPushPlan is the difference between a pulled folder and its base.
type artifactPushPlan struct {
	frames []api.ArtifactHtmlFrameInput
	// carriedPages are the frames that carry an Atlas Chat page envelope,
	// which keeps the values it captured.
	carriedPages  map[string]bool
	newFrames     int
	carriedFrames int
	fileChanged   bool
	fileSha256    string
	fileSize      int64
	titleChanged  bool
	changed       bool
}

func planArtifactPush(dir string, base, manifest *artifactManifest) (*artifactPushPlan, error) {
	plan := &artifactPushPlan{titleChanged: manifest.Title != base.Title, carriedPages: map[string]bool{}}
	if base.Kind == string(api.ArtifactKindFile) {
		if base.File == nil {
			return nil, &artifactCommandError{code: "invalid_folder", message: "the base marker records no file", nextStep: "Pull the artifact into a new folder"}
		}
		sha, size, err := api.HashFileSHA256(filepath.Join(dir, base.File.Path))
		if err != nil {
			return nil, &artifactCommandError{code: "file_missing", message: "cannot read the artifact file " + base.File.Path + ": " + err.Error(), nextStep: "Restore the file, or pull the artifact into a new folder"}
		}
		plan.fileSha256, plan.fileSize, plan.fileChanged = sha, size, sha != base.File.Sha256
		plan.changed = plan.fileChanged || plan.titleChanged
		return plan, nil
	}
	baseFrames := map[string]artifactManifestFrame{}
	for _, frame := range base.Frames {
		baseFrames[frame.ID] = frame
	}
	plan.changed = plan.titleChanged || len(manifest.Frames) != len(base.Frames)
	for index, frame := range manifest.Frames {
		frameID, err := uuid.Parse(frame.ID)
		if err != nil {
			return nil, &artifactCommandError{code: "invalid_manifest", message: fmt.Sprintf("frame %d in manifest.json has no UUID id", index+1), nextStep: "Give every frame a unique UUID id"}
		}
		contentType := frame.ContentType
		if contentType == "" {
			contentType = artifactContentTypeHTML
		}
		path := artifactFramePath(frameID.String(), contentType)
		// #nosec G304 -- a frame file inside the artifact folder the caller chose, named by the frame's UUID.
		body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
		if err != nil {
			return nil, &artifactCommandError{code: "frame_missing", message: "cannot read frame " + path + ": " + err.Error(), nextStep: "Restore the frame file, or remove the frame from manifest.json"}
		}
		sha := sha256Hex(body)
		input := api.ArtifactHtmlFrameInput{Id: frameID, Title: frame.Title}
		baseFrame, known := baseFrames[frameID.String()]
		if index >= len(base.Frames) || base.Frames[index].ID != frameID.String() || base.Frames[index].Title != frame.Title {
			plan.changed = true
		}
		queriesSha, err := artifactQueriesSha256(dir, frameID.String())
		if err != nil {
			return nil, err
		}
		if queriesSha != baseFrame.QueriesSha256 {
			plan.changed = true
		}
		unbinding := baseFrame.QueriesSha256 != "" && queriesSha == ""
		switch {
		case known && baseFrame.Sha256 == sha && baseFrame.ContentType == contentType && !unbinding:
			carried := sha
			if baseFrame.SourceSha256 != "" {
				carried = baseFrame.SourceSha256
				plan.carriedPages[frame.ID] = true
			}
			input.CarrySha256 = &carried
			plan.carriedFrames++
		case contentType != artifactContentTypeHTML && !known:
			return nil, &artifactCommandError{code: "unsupported_frame_edit", message: "frame " + path + " is a JSON page envelope from an Atlas Chat publish, which only the artifact that stores it can carry", nextStep: "Pull the chat artifact with this CLI, which writes its page frames as HTML, and copy frames/<frame-id>.html and its queries file instead, or replace the frame with an HTML frame"}
		case contentType != artifactContentTypeHTML:
			return nil, &artifactCommandError{code: "unsupported_frame_edit", message: "frame " + path + " is a JSON page envelope from an Atlas Chat publish and can only be carried unchanged", nextStep: "Undo the edit to that frame, or pull the artifact again with this CLI, which writes its page frames as HTML"}
		case !utf8.Valid(body):
			return nil, &artifactCommandError{code: "invalid_frame", message: "frame " + path + " is not valid UTF-8", nextStep: "Save the frame as UTF-8 HTML"}
		default:
			html := string(body)
			input.Html = &html
			plan.newFrames++
			plan.changed = true
		}
		plan.frames = append(plan.frames, input)
	}
	return plan, nil
}

func checkArtifactPullTarget(dir, artifactID string, force bool) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(entries) == 0) || force {
		return nil
	}
	if err != nil {
		return err
	}
	base, err := readArtifactBase(dir)
	if err != nil {
		return &artifactCommandError{code: "folder_not_empty", message: dir + " is not empty and holds no pulled artifact", nextStep: "Pull into a new folder, or pass --force to write into this one"}
	}
	if base.ArtifactID != artifactID {
		return &artifactCommandError{code: "folder_holds_other_artifact", message: dir + " holds artifact " + base.ArtifactID, nextStep: "Pull into a new folder, or pass --force to write into this one"}
	}
	manifest, err := readArtifactManifest(dir, base)
	if err == nil {
		var plan *artifactPushPlan
		if plan, err = planArtifactPush(dir, base, manifest); err == nil && !plan.changed {
			return nil
		}
	}
	return &artifactCommandError{code: "local_changes", message: dir + " has local changes that a pull would overwrite", nextStep: "Push them with revyl artifact push " + dir + ", pull into a new folder, or pass --force to discard them"}
}

// writeArtifactFolder downloads every blob, then writes the manifest and the
// base marker last, so an interrupted pull never records a base it lacks. A
// first pull that fails removes the files it wrote and any folder it left
// empty, so the same pull can be retried.
func writeArtifactFolder(cmd *cobra.Command, client *api.Client, dir string, manifest artifactManifest, downloads []artifactDownload) error {
	previous, _ := readArtifactBase(dir)
	// #nosec G301 -- the artifact folder is a working copy the caller chose, with a checkout's normal directory mode.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	written := []string{}
	for _, download := range downloads {
		var err error
		paths := []string{download.path}
		switch {
		case download.queriesOf != "":
			err = writeArtifactFrameQueries(cmd, client, manifest, download, dir)
		case download.frameID != "" && download.blob.ContentType == artifactContentTypeJSON:
			paths, err = writeArtifactChatFrame(cmd, client, &manifest, download, dir)
		default:
			err = writeArtifactFolderFile(dir, download.path, func(w io.Writer) error {
				return client.DownloadArtifactBlob(cmd.Context(), manifest.ArtifactID, manifest.RevisionID, download.blob, w)
			})
		}
		if err != nil {
			if previous == nil {
				for _, path := range written {
					_ = root.Remove(filepath.FromSlash(path))
				}
				_ = root.Remove(artifactFramesDirName)
				// Windows refuses to remove a directory while a Root holds it open.
				_ = root.Close()
				_ = os.Remove(dir)
			}
			var mismatch *api.ArtifactBlobMismatchError
			if errors.As(err, &mismatch) {
				return &artifactCommandError{code: "blob_mismatch", message: "artifact pull: download " + download.path + ": " + mismatch.Error(), nextStep: "Something between this machine and Revyl changed the download, such as a proxy or CDN that rewrites HTML; nothing was pushed or overwritten. Pull again, and if it keeps failing, pull from another network or report it with revyl feedback --type bug"}
			}
			return fmt.Errorf("artifact pull: download %s: %w", download.path, err)
		}
		written = append(written, paths...)
	}
	if previous != nil && previous.ArtifactID == manifest.ArtifactID {
		kept := map[string]bool{}
		for _, path := range written {
			kept[path] = true
		}
		for _, frame := range previous.Frames {
			if !kept[frame.Path] {
				_ = root.Remove(filepath.FromSlash(frame.Path))
			}
			if !artifactFrameIDIsFileName(frame.ID) {
				continue
			}
			if queries := artifactQueriesPath(frame.ID); frame.QueriesSha256 != "" && !kept[queries] {
				_ = root.Remove(filepath.FromSlash(queries))
			}
		}
	}
	for index := range manifest.Frames {
		if !artifactFrameIDIsFileName(manifest.Frames[index].ID) {
			continue
		}
		sha, err := artifactQueriesSha256(dir, manifest.Frames[index].ID)
		if err != nil {
			return err
		}
		manifest.Frames[index].QueriesSha256 = sha
	}
	if err := writeArtifactFolderJSON(dir, artifactManifestFileName, manifest); err != nil {
		return err
	}
	base := manifest
	base.Contract = artifactBaseContract
	return writeArtifactFolderJSON(dir, artifactBaseFileName, base)
}

func newArtifactPullCommand() *cobra.Command {
	var force bool
	command := &cobra.Command{
		Use:   "pull <artifact-id> [dir]",
		Short: "Write an artifact's latest revision into a local folder",
		Long: `Write an artifact's latest revision into a folder (default: ./<artifact-id>):
manifest.json, frames/<frame-id>.html for each HTML frame (frames/<frame-id>.json
for a legacy chat envelope) or the file itself for a file artifact, and a hidden
.revyl-artifact-base marker recording the pulled revision and hashes, which push
uses to send only what changed. Pull refuses to overwrite local changes unless
--force is passed.`,
		Example: `  revyl artifact pull <artifact-id>
  revyl artifact pull <artifact-id> ./my-artifact --json`,
		Args: cobra.RangeArgs(1, 2),
		RunE: artifactRunE(func(cmd *cobra.Command, args []string) error {
			artifactID, err := parseArtifactUUID("artifact id", args[0])
			if err != nil {
				return err
			}
			dir := artifactID
			if len(args) == 2 {
				dir = args[1]
			}
			if err := checkArtifactPullTarget(dir, artifactID, force); err != nil {
				return err
			}
			client, err := newCommandAPIClient(cmd)
			if err != nil {
				return err
			}
			detail, err := client.GetArtifact(cmd.Context(), artifactID)
			if err != nil {
				return artifactAPIError("artifact pull", err)
			}
			manifest, downloads, err := artifactSnapshot(detail.Artifact, detail.Artifact.Title, string(detail.Artifact.Visibility), detail.LatestRevision, "")
			if err != nil {
				return err
			}
			if err := writeArtifactFolder(cmd, client, dir, manifest, downloads); err != nil {
				return err
			}
			setArtifactCompletion(cmd, "pulled_"+manifest.Kind, manifest.ArtifactID)
			if artifactJSONOutput(cmd) {
				return writeIndentedJSON(cmd.OutOrStdout(), map[string]interface{}{"contract": "revyl_artifact_pull.v1", "dir": dir, "manifest": manifest})
			}
			cmd.PrintErrf("Pulled %q revision %d into %s. Edit it, check it with revyl artifact check %s, look at it with revyl artifact preview %s, then publish it with revyl artifact push %s.\n", manifest.Title, manifest.DisplayRevisionNumber, dir, dir, dir, dir)
			_, err = fmt.Fprintln(cmd.OutOrStdout(), dir)
			return err
		}),
	}
	command.Flags().BoolVar(&force, "force", false, "Write into a non-empty folder, discarding local changes")
	command.Flags().Bool("json", false, "Output stable JSON")
	return command
}

func newArtifactPushCommand() *cobra.Command {
	var visibility, summary string
	command := &cobra.Command{
		Use:   "push [dir]",
		Short: "Publish a pulled folder's changes as a new revision, or a new folder as a new artifact",
		Long: `Publish a pulled folder (default: the current directory) as a new revision.
A folder that was never pulled publishes as a new html artifact when its
manifest.json has a title, frames and no artifact_id; push then records the new
artifact as the folder's base.
Push re-hashes the local frames, sends bodies only for frames that changed and
carries the rest by id and SHA-256; a file artifact uploads its file only when it
changed. Before an HTML artifact publishes, push runs revyl artifact check on the
folder and refuses a rejected artifact. When the server cannot validate, push
refuses folders that declare queries or use kit elements (exit 69,
validation_unavailable) and publishes plain HTML unchecked. Frame order, frame titles and the artifact title come from
manifest.json. The revision names the pulled revision as the expected latest
one: if someone published since, push changes nothing, leaves your files as they
are, and exits non-zero with error_code revision_conflict.`,
		Example: `  revyl artifact push ./my-artifact
  revyl artifact push ./my-artifact --summary "Tighten the summary frame" --json`,
		Args: cobra.MaximumNArgs(1),
		RunE: artifactRunE(func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			visibilityValue, visibilityChanged, err := artifactVisibilityFlag(cmd, visibility)
			if err != nil {
				return err
			}
			agentRunID, err := artifactAgentRunID()
			if err != nil {
				return err
			}
			base, manifest, creating, err := readArtifactPushFolder(dir)
			if err != nil {
				return err
			}
			plan, err := planArtifactPush(dir, base, manifest)
			if err != nil {
				return err
			}
			result := map[string]interface{}{
				"contract":             "revyl_artifact_push.v1",
				"artifact_id":          base.ArtifactID,
				"kind":                 base.Kind,
				"previous_revision_id": base.RevisionID,
				"frames_changed":       plan.newFrames,
				"frames_carried":       plan.carriedFrames,
				"file_changed":         plan.fileChanged,
			}
			if !plan.changed && (!visibilityChanged || visibilityValue == base.Visibility) {
				setArtifactCompletion(cmd, "unchanged", base.ArtifactID)
				number := base.DisplayRevisionNumber
				if number == 0 {
					number = base.RevisionNumber
				}
				result["pushed"], result["revision_id"], result["revision_number"], result["display_revision_number"] = false, base.RevisionID, base.RevisionNumber, number
				if artifactJSONOutput(cmd) {
					return writeIndentedJSON(cmd.OutOrStdout(), result)
				}
				cmd.PrintErrln("Nothing to push: the folder matches revision", number)
				return nil
			}
			var expected uuid.UUID
			if !creating {
				if expected, err = uuid.Parse(base.RevisionID); err != nil {
					return &artifactCommandError{code: "invalid_folder", message: "the base marker's revision id is not a UUID", nextStep: "Pull the artifact into a new folder"}
				}
			}
			client, err := newCommandAPIClient(cmd)
			if err != nil {
				return err
			}
			var validation *api.ArtifactValidateResponse
			if base.Kind == string(api.ArtifactKindHtml) {
				validation, err = checkArtifactBeforePush(cmd, client, dir, base.ArtifactID)
				if err != nil {
					return err
				}
				result["check_status"] = "not_run"
				if validation != nil {
					result["check_status"] = validation.Status
				}
			}
			source := api.ArtifactRevisionCreateRequestSourceCli
			request := &api.ArtifactRevisionCreateRequest{ExpectedLatestRevisionId: expected, Source: &source, AgentRunId: agentRunID}
			if summary != "" {
				request.Summary = &summary
			}
			if plan.titleChanged {
				request.Title = &manifest.Title
			}
			title, newVisibility := base.Title, base.Visibility
			if plan.titleChanged {
				title = manifest.Title
			}
			if visibilityChanged {
				value := api.ArtifactRevisionCreateRequestVisibility(visibilityValue)
				request.Visibility, newVisibility = &value, visibilityValue
			}
			filePath := ""
			if base.Kind == string(api.ArtifactKindFile) {
				filePath = base.File.Path
				request.File = &api.ArtifactFileInput{Sha256: base.File.Sha256, Filename: base.File.Filename}
				if plan.fileChanged {
					verified, _, err := uploadArtifactFile(cmd, client, filepath.Join(dir, filePath), base.File.Filename, plan.fileSha256, plan.fileSize)
					if err != nil {
						return err
					}
					request.File.Sha256 = verified.Blob.Sha256
				}
			} else {
				kitVersion, resent, err := attachArtifactQueries(dir, plan.frames, plan.carriedPages, validation)
				if err != nil {
					return err
				}
				plan.newFrames, plan.carriedFrames = plan.newFrames+resent, plan.carriedFrames-resent
				result["frames_changed"], result["frames_carried"] = plan.newFrames, plan.carriedFrames
				request.Frames, request.KitVersion = &plan.frames, kitVersion
			}
			var revision *api.ArtifactRevision
			if creating {
				createSource, createVisibility := api.ArtifactCreateRequestSourceCli, api.ArtifactCreateRequestVisibility(newVisibility)
				detail, err := client.CreateArtifact(cmd.Context(), &api.ArtifactCreateRequest{Kind: api.ArtifactCreateRequestKindHtml, Title: title, Frames: request.Frames, KitVersion: request.KitVersion, Source: &createSource, Visibility: &createVisibility, Summary: request.Summary, AgentRunId: agentRunID})
				if err != nil {
					return artifactAPIError("artifact push: create the artifact", err)
				}
				revision = &detail.LatestRevision
			} else {
				revision, err = client.CreateArtifactRevision(cmd.Context(), base.ArtifactID, request)
			}
			var conflict *api.ArtifactRevisionConflictError
			if errors.As(err, &conflict) {
				setArtifactCompletion(cmd, "conflict", base.ArtifactID)
				return &artifactCommandError{
					code:             "revision_conflict",
					message:          "artifact " + base.ArtifactID + " has a newer revision than the one " + dir + " was pulled from; nothing was pushed and your local files are unchanged",
					nextStep:         "Pull the latest revision into a new folder (revyl artifact pull " + base.ArtifactID + " <new-dir>), reapply your edits there, and push from it",
					latestRevisionID: conflict.LatestRevisionID,
				}
			}
			if err != nil {
				return artifactAPIError("artifact push", err)
			}
			artifact := api.Artifact{Id: revision.ArtifactId, Kind: api.ArtifactKind(base.Kind)}
			updated, _, err := artifactSnapshot(artifact, title, newVisibility, *revision, filePath)
			if err != nil {
				return err
			}
			keepConvertedArtifactFrames(&updated, base)
			for index := range updated.Frames {
				if updated.Frames[index].QueriesSha256, err = artifactQueriesSha256(dir, updated.Frames[index].ID); err != nil {
					return err
				}
			}
			if err := writeArtifactFolderJSON(dir, artifactManifestFileName, updated); err != nil {
				return err
			}
			updated.Contract = artifactBaseContract
			if err := writeArtifactFolderJSON(dir, artifactBaseFileName, updated); err != nil {
				return err
			}
			if err := clearArtifactCheckAttempts(dir); err != nil {
				cmd.PrintErrf("Could not reset %s: %v\n", artifactCheckStateFileName, err)
			}
			setArtifactCompletion(cmd, "pushed_"+base.Kind, revision.ArtifactId.String())
			result["pushed"], result["revision_id"], result["revision_number"], result["visibility"] = true, revision.Id.String(), revision.RevisionNumber, newVisibility
			result["artifact_id"], result["created"] = revision.ArtifactId.String(), creating
			result["display_revision_number"] = artifactRevisionNumber(*revision)
			result["revision_url"] = artifactRevisionURL(cmd, revision.ArtifactId.String(), revision.Id.String())
			if artifactJSONOutput(cmd) {
				return writeIndentedJSON(cmd.OutOrStdout(), result)
			}
			if creating {
				cmd.PrintErrf("Created %s artifact %s with %d frame(s).\n", newVisibility, revision.ArtifactId, plan.newFrames)
			} else if base.Kind == string(api.ArtifactKindHtml) {
				cmd.PrintErrf("Pushed revision %d: %d frame(s) sent, %d carried unchanged.\n", artifactRevisionNumber(*revision), plan.newFrames, plan.carriedFrames)
			} else {
				cmd.PrintErrf("Pushed revision %d.\n", artifactRevisionNumber(*revision))
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), revision.Id.String())
			return err
		}),
	}
	command.Flags().StringVar(&visibility, "visibility", "", "Accepted for older scripts; artifacts are always visible to your organization")
	_ = command.Flags().MarkHidden("visibility")
	command.Flags().StringVar(&summary, "summary", "", "Short note describing this revision")
	command.Flags().Bool("json", false, "Output stable JSON")
	return command
}

func artifactContentType(path string) string {
	if byExtension := mime.TypeByExtension(strings.ToLower(filepath.Ext(path))); byExtension != "" {
		if mediaType, _, err := mime.ParseMediaType(byExtension); err == nil {
			return mediaType
		}
	}
	// #nosec G304 -- the caller explicitly selects this local file to upload.
	file, err := os.Open(path)
	if err != nil {
		return "application/octet-stream"
	}
	defer file.Close()
	head := make([]byte, 512)
	read, _ := io.ReadFull(file, head)
	mediaType, _, err := mime.ParseMediaType(http.DetectContentType(head[:read]))
	if err != nil {
		return "application/octet-stream"
	}
	return mediaType
}

// uploadArtifactFile grants, transfers and completes one upload. Only the
// presigned PUTs retry; the grant and completion are sent once.
func uploadArtifactFile(cmd *cobra.Command, client *api.Client, path, filename, sha string, size int64) (*api.FileArtifactDocument, api.ArtifactUploadMode, error) {
	if int64(int(size)) != size {
		return nil, "", &artifactCommandError{code: "file_too_large", message: "the file is too large to upload from this platform"}
	}
	grant, err := client.GrantArtifactUpload(cmd.Context(), &api.ArtifactUploadRequest{Filename: filename, ContentType: artifactContentType(path), SizeBytes: int(size), Sha256: sha})
	if err != nil {
		return nil, "", artifactAPIError("artifact upload", err)
	}
	if grant.Multipart != nil {
		cmd.PrintErrf("Uploading %d bytes in %d parts...\n", size, len(grant.Multipart.PartUrls))
	} else {
		cmd.PrintErrf("Uploading %d bytes...\n", size)
	}
	mode, parts, err := client.TransferArtifactUpload(cmd.Context(), grant, path, size)
	if err != nil {
		return nil, mode, &artifactCommandError{code: "upload_failed", message: "uploading the file failed: " + err.Error(), nextStep: "Check your connection and run the command again; nothing was published"}
	}
	complete := &api.ArtifactUploadCompleteRequest{}
	if grant.Multipart != nil {
		complete.MultipartUploadId, complete.Parts = &grant.Multipart.MultipartUploadId, &parts
	}
	completed, err := client.CompleteArtifactUpload(cmd.Context(), grant.UploadId.String(), complete)
	if err != nil {
		return nil, mode, artifactAPIError("artifact upload: verify the uploaded file", err)
	}
	return &completed.File, mode, nil
}

func truncateArtifactTitle(title string) string {
	runes := []rune(title)
	if len(runes) > artifactTitleMaxRunes {
		return string(runes[:artifactTitleMaxRunes])
	}
	return title
}

func newArtifactUploadCommand() *cobra.Command {
	var artifactFlag, title, visibility, summary string
	command := &cobra.Command{
		Use:   "upload <path>",
		Short: "Upload a file as a new file artifact, or a new revision of one",
		Long: `Upload a file as a new file artifact, visible to your organization, or as a
new revision of the file artifact named by --artifact. The CLI hashes the file
locally and streams it to storage: files up to 64 MiB go in one request, larger
ones in parts. Only the transfer of the bytes is retried; the server verifies
the size, SHA-256 and real type before anything is published.`,
		Example: `  revyl artifact upload ./report.pdf --title "Release report"
  revyl artifact upload ./capture.mp4 --artifact <artifact-id> --json`,
		Args: cobra.ExactArgs(1),
		RunE: artifactRunE(func(cmd *cobra.Command, args []string) error {
			path := args[0]
			visibilityValue, visibilityChanged, err := artifactVisibilityFlag(cmd, visibility)
			if err != nil {
				return err
			}
			agentRunID, err := artifactAgentRunID()
			if err != nil {
				return err
			}
			if artifactFlag != "" {
				if artifactFlag, err = parseArtifactUUID("--artifact", artifactFlag); err != nil {
					return err
				}
			}
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				return usageErrorf("%s is not a readable file", path)
			}
			client, err := newCommandAPIClient(cmd)
			if err != nil {
				return err
			}
			var expected uuid.UUID
			if artifactFlag != "" {
				detail, err := client.GetArtifact(cmd.Context(), artifactFlag)
				if err != nil {
					return artifactAPIError("artifact upload", err)
				}
				if detail.Artifact.Kind != api.ArtifactKindFile {
					return &artifactCommandError{code: "kind_mismatch", message: "artifact " + artifactFlag + " is an html artifact", nextStep: "Upload replaces only file artifacts; edit html artifacts with pull and push"}
				}
				expected = detail.LatestRevision.Id
			}
			sha, size, err := api.HashFileSHA256(path)
			if err != nil {
				return fmt.Errorf("artifact upload: read %s: %w", path, err)
			}
			filename := filepath.Base(path)
			if extension := strings.ToLower(filepath.Ext(filename)); extension == ".html" || extension == ".htm" {
				cmd.PrintErrf("Uploading %s as a downloadable file. Use revyl artifact push for HTML pages.\n", filename)
			}
			verified, mode, err := uploadArtifactFile(cmd, client, path, filename, sha, size)
			if err != nil {
				return err
			}
			file := &api.ArtifactFileInput{Sha256: verified.Blob.Sha256, Filename: filename}
			var revision api.ArtifactRevision
			var artifactID string
			created := artifactFlag == ""
			if created {
				source := api.ArtifactCreateRequestSourceCli
				visibilityRequest := api.ArtifactCreateRequestVisibilityOrg
				if visibilityChanged {
					visibilityRequest = api.ArtifactCreateRequestVisibility(visibilityValue)
				}
				if title == "" {
					title = truncateArtifactTitle(filename)
				}
				request := &api.ArtifactCreateRequest{Kind: api.ArtifactCreateRequestKindFile, Title: title, File: file, Source: &source, Visibility: &visibilityRequest, AgentRunId: agentRunID}
				if summary != "" {
					request.Summary = &summary
				}
				detail, err := client.CreateArtifact(cmd.Context(), request)
				if err != nil {
					return artifactAPIError("artifact upload: create the artifact", err)
				}
				revision, artifactID = detail.LatestRevision, detail.Artifact.Id.String()
			} else {
				source := api.ArtifactRevisionCreateRequestSourceCli
				request := &api.ArtifactRevisionCreateRequest{ExpectedLatestRevisionId: expected, File: file, Source: &source, AgentRunId: agentRunID}
				if title != "" {
					request.Title = &title
				}
				if visibilityChanged {
					value := api.ArtifactRevisionCreateRequestVisibility(visibilityValue)
					request.Visibility = &value
				}
				if summary != "" {
					request.Summary = &summary
				}
				published, err := client.CreateArtifactRevision(cmd.Context(), artifactFlag, request)
				var conflict *api.ArtifactRevisionConflictError
				if errors.As(err, &conflict) {
					setArtifactCompletion(cmd, "conflict", artifactFlag)
					return &artifactCommandError{code: "revision_conflict", message: "artifact " + artifactFlag + " got a new revision while uploading; nothing was published", nextStep: "Run the upload again to publish on top of the newest revision", latestRevisionID: conflict.LatestRevisionID}
				}
				if err != nil {
					return artifactAPIError("artifact upload: publish the revision", err)
				}
				revision, artifactID = *published, artifactFlag
			}
			setArtifactCompletion(cmd, "uploaded_"+string(mode), artifactID)
			if artifactJSONOutput(cmd) {
				return writeIndentedJSON(cmd.OutOrStdout(), map[string]interface{}{
					"contract":                "revyl_artifact_upload.v1",
					"artifact_id":             artifactID,
					"created":                 created,
					"revision_id":             revision.Id.String(),
					"revision_number":         revision.RevisionNumber,
					"display_revision_number": artifactRevisionNumber(revision),
					"revision_url":            artifactRevisionURL(cmd, artifactID, revision.Id.String()),
					"upload_mode":             mode,
					"file": map[string]interface{}{
						"filename":     filename,
						"content_type": verified.VerifiedContentType,
						"size_bytes":   verified.VerifiedByteSize,
						"sha256":       verified.Blob.Sha256,
						"render_tier":  verified.RenderTier,
					},
				})
			}
			if created {
				cmd.PrintErrf("Created file artifact %s (%s, %s).\n", artifactID, verified.VerifiedContentType, verified.RenderTier)
			} else {
				cmd.PrintErrf("Published revision %d of %s.\n", artifactRevisionNumber(revision), artifactID)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), artifactID)
			return err
		}),
	}
	command.Flags().StringVar(&artifactFlag, "artifact", "", "Publish a new revision of this file artifact instead of creating one")
	command.Flags().StringVar(&title, "title", "", "Artifact title (default: the file name for a new artifact; unchanged for a revision)")
	command.Flags().StringVar(&visibility, "visibility", "", "Accepted for older scripts; artifacts are always visible to your organization")
	_ = command.Flags().MarkHidden("visibility")
	command.Flags().StringVar(&summary, "summary", "", "Short note describing this revision")
	command.Flags().Bool("json", false, "Output stable JSON")
	return command
}

// writeArtifactFrameQueries saves the query definitions from a frame's stored
// data as its queries file; the captured results stay on the server.
// artifactChatPageEnvelope is the part of a stored Atlas Chat page frame that
// pull converts: the page's HTML, the queries it binds to, and the sources its
// evidence ids name.
type artifactChatPageEnvelope struct {
	Kind string `json:"kind"`
	Page struct {
		HTML    string `json:"html"`
		Queries map[string]struct {
			Tool      string                   `json:"tool"`
			Arguments map[string]api.JsonValue `json:"arguments"`
			Pick      string                   `json:"pick"`
		} `json:"queries"`
	} `json:"page"`
	Sources []struct {
		ID            string  `json:"id"`
		Source        string  `json:"source"`
		ObservationID *string `json:"observation_id"`
	} `json:"sources"`
}

// convertArtifactChatPage turns a chat page envelope into the HTML frame and
// queries an org artifact stores, with each evidence id rewritten from the
// envelope's source id to the Atlas observation it names. ok is false when the
// envelope is not a page or its HTML cites a source with no observation, such
// as retained media, which an HTML frame cannot cite.
func convertArtifactChatPage(body []byte) (frameHTML string, queries map[string]api.ArtifactPageQuery, ok bool) {
	var envelope artifactChatPageEnvelope
	if json.Unmarshal(body, &envelope) != nil || envelope.Kind != "atlas_page" || strings.TrimSpace(envelope.Page.HTML) == "" {
		return "", nil, false
	}
	replacements := []string{}
	for _, source := range envelope.Sources {
		if source.ID == "" {
			continue
		}
		if source.Source != "atlas" || source.ObservationID == nil {
			if strings.Contains(envelope.Page.HTML, source.ID) {
				return "", nil, false
			}
			continue
		}
		replacements = append(replacements, source.ID, *source.ObservationID)
	}
	frameHTML = strings.NewReplacer(replacements...).Replace(envelope.Page.HTML)
	if len(envelope.Page.Queries) == 0 {
		return frameHTML, nil, true
	}
	queries = map[string]api.ArtifactPageQuery{}
	for name, query := range envelope.Page.Queries {
		converted := api.ArtifactPageQuery{Tool: query.Tool}
		if len(query.Arguments) > 0 {
			arguments := query.Arguments
			converted.Arguments = &arguments
		}
		if query.Pick != "" {
			pick := query.Pick
			converted.Pick = &pick
		}
		queries[name] = converted
	}
	return frameHTML, queries, true
}

// writeArtifactChatFrame downloads a chat page envelope frame and writes it
// as frames/<frame-id>.html, with its queries file, recording the envelope as
// the frame's source. An envelope it cannot convert is written unchanged as
// frames/<frame-id>.json. It returns the paths it wrote.
func writeArtifactChatFrame(cmd *cobra.Command, client *api.Client, manifest *artifactManifest, download artifactDownload, dir string) ([]string, error) {
	var stored bytes.Buffer
	if err := client.DownloadArtifactBlob(cmd.Context(), manifest.ArtifactID, manifest.RevisionID, download.blob, &stored); err != nil {
		return nil, err
	}
	write := func(path string, body []byte) error {
		return writeArtifactFolderFile(dir, path, func(w io.Writer) error {
			_, err := w.Write(body)
			return err
		})
	}
	frameHTML, queries, ok := convertArtifactChatPage(stored.Bytes())
	if !ok {
		return []string{download.path}, write(download.path, stored.Bytes())
	}
	path := artifactFramePath(download.frameID, artifactContentTypeHTML)
	if err := write(path, []byte(frameHTML)); err != nil {
		return nil, err
	}
	paths := []string{path}
	if queries != nil {
		if err := writeArtifactFolderJSON(dir, artifactQueriesPath(download.frameID), queries); err != nil {
			return paths, err
		}
		paths = append(paths, artifactQueriesPath(download.frameID))
	}
	for index := range manifest.Frames {
		if frame := &manifest.Frames[index]; frame.ID == download.frameID {
			frame.ContentType, frame.Path, frame.Sha256, frame.SourceSha256 = artifactContentTypeHTML, path, sha256Hex([]byte(frameHTML)), download.blob.Sha256
		}
	}
	return paths, nil
}

// keepConvertedArtifactFrames keeps a pushed revision's frames that still
// carry a chat envelope as the HTML the folder holds for them.
func keepConvertedArtifactFrames(updated *artifactManifest, base *artifactManifest) {
	converted := map[string]artifactManifestFrame{}
	for _, frame := range base.Frames {
		if frame.SourceSha256 != "" {
			converted[frame.ID] = frame
		}
	}
	for index, frame := range updated.Frames {
		if local, ok := converted[frame.ID]; ok && frame.Sha256 == local.SourceSha256 {
			local.Title = frame.Title
			updated.Frames[index] = local
		}
	}
}

func writeArtifactFrameQueries(cmd *cobra.Command, client *api.Client, manifest artifactManifest, download artifactDownload, dir string) error {
	var stored bytes.Buffer
	if err := client.DownloadArtifactBlob(cmd.Context(), manifest.ArtifactID, manifest.RevisionID, download.blob, &stored); err != nil {
		return err
	}
	var data struct {
		Queries map[string]api.ArtifactPageQuery `json:"queries"`
	}
	if err := json.Unmarshal(stored.Bytes(), &data); err != nil {
		return fmt.Errorf("read frame %s's stored queries: %w", download.queriesOf, err)
	}
	return writeArtifactFolderJSON(dir, download.path, data.Queries)
}

// artifactQueriesSha256 hashes a frame's queries file, or returns "" when the
// frame declares no queries: no file, or an empty one.
func artifactQueriesSha256(dir, frameID string) (string, error) {
	queries, err := readArtifactFrameQueries(dir, frameID)
	if err != nil || len(queries) == 0 {
		return "", err
	}
	// #nosec G304 -- a frame's queries file inside the artifact folder the caller chose, named by the frame's UUID.
	body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(artifactQueriesPath(frameID))))
	if err != nil {
		return "", &artifactCommandError{code: "invalid_queries", message: "cannot read " + artifactQueriesPath(frameID) + ": " + err.Error(), nextStep: "Restore the queries file, or remove it"}
	}
	return sha256Hex(body), nil
}
