package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/ui"
)

var (
	artifactOpenBrowserFn = ui.OpenBrowser
	artifactIsTerminalFn  = func(w io.Writer) bool {
		file, ok := ui.UnwrapWriter(w).(*os.File)
		return ok && term.IsTerminal(int(file.Fd()))
	}
	artifactSlugUnsafe = regexp.MustCompile("[^a-z0-9]+")
)

// artifactTarget is an artifact and the revision a command acts on: the latest
// one, or the one --revision pinned.
type artifactTarget struct {
	artifact api.Artifact
	revision api.ArtifactRevision
	pinned   bool
}

// resolveArtifactTarget finds the revision --revision names by the number
// people see or by its id, among the revisions revyl artifact revisions lists.
func resolveArtifactTarget(cmd *cobra.Command, rawID, revision, action string) (*api.Client, *artifactTarget, error) {
	artifactID, err := parseArtifactUUID("artifact id", rawID)
	if err != nil {
		return nil, nil, err
	}
	revision = strings.TrimSpace(revision)
	number, numberErr := strconv.Atoi(strings.TrimPrefix(revision, "#"))
	revisionID, idErr := uuid.Parse(revision)
	if revision != "" && (idErr != nil && (numberErr != nil || number < 1)) {
		return nil, nil, usageErrorf("--revision must be a revision number or id from revyl artifact revisions %s", artifactID)
	}
	client, err := newCommandAPIClient(cmd)
	if err != nil {
		return nil, nil, err
	}
	detail, err := client.GetArtifact(cmd.Context(), artifactID)
	if err != nil {
		return nil, nil, artifactAPIError(action, err)
	}
	target := &artifactTarget{artifact: detail.Artifact, revision: detail.LatestRevision}
	if revision == "" {
		return client, target, nil
	}
	cursor := ""
	for {
		page, err := client.ListArtifactRevisions(cmd.Context(), artifactID, cursor, 100)
		if err != nil {
			return nil, nil, artifactAPIError(action, err)
		}
		for _, candidate := range page.Items {
			if (idErr == nil && candidate.Id == revisionID) || (idErr != nil && artifactRevisionNumber(candidate) == number) {
				target.revision, target.pinned = candidate, true
				return client, target, nil
			}
		}
		if page.NextCursor == nil {
			break
		}
		cursor = *page.NextCursor
	}
	return nil, nil, &artifactCommandError{code: "revision_not_found", message: "artifact " + artifactID + " has no revision " + revision, nextStep: "List its revisions with revyl artifact revisions " + artifactID}
}

// artifactPageURL is the artifact's own page in the app, the page its shared
// link opens: the latest revision, or the pinned one.
func artifactPageURL(cmd *cobra.Command, target *artifactTarget) string {
	if target.pinned {
		return artifactRevisionURL(cmd, target.artifact.Id.String(), target.revision.Id.String())
	}
	return artifactAppURL(cmd, target.artifact.Id.String())
}

func newArtifactOpenCommand() *cobra.Command {
	var revision string
	var noOpen bool
	command := &cobra.Command{
		Use:   "open <artifact-id>",
		Short: "Open an artifact's page in your browser",
		Long: `Open an artifact's page, the page its link opens, in your browser. --revision
opens one revision by the number or id revyl artifact revisions lists. The link
is always printed. With --no-open, or when the output is not a terminal, it is
only printed.`,
		Example: `  revyl artifact open <artifact-id>
  revyl artifact open <artifact-id> --revision 3
  revyl artifact open <artifact-id> --no-open --json`,
		Args: cobra.ExactArgs(1),
		RunE: artifactRunE(func(cmd *cobra.Command, args []string) error {
			_, target, err := resolveArtifactTarget(cmd, args[0], revision, "artifact open")
			if err != nil {
				return err
			}
			link := artifactPageURL(cmd, target)
			opened := false
			if !noOpen && artifactIsTerminalFn(cmd.OutOrStdout()) {
				if err := artifactOpenBrowserFn(link); err != nil {
					cmd.PrintErrf("Could not open a browser (%v); open the link below.\n", err)
				} else {
					opened = true
				}
			}
			status := "link_printed"
			if opened {
				status = "opened"
			}
			setArtifactCompletion(cmd, status, target.artifact.Id.String())
			if artifactJSONOutput(cmd) {
				return writeIndentedJSON(cmd.OutOrStdout(), map[string]interface{}{
					"contract":    "revyl_artifact_open.v1",
					"artifact_id": target.artifact.Id.String(),
					"revision_id": target.revision.Id.String(),
					"url":         link,
					"opened":      opened,
				})
			}
			if opened {
				cmd.PrintErrf("Opened %q revision %d.\n", target.artifact.Title, artifactRevisionNumber(target.revision))
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), link)
			return err
		}),
	}
	command.Flags().StringVar(&revision, "revision", "", "Open this revision (number or id from revyl artifact revisions)")
	command.Flags().BoolVar(&noOpen, "no-open", false, "Print the link without opening a browser")
	command.Flags().Bool("json", false, "Output stable JSON")
	return command
}

func newArtifactLinkCommand() *cobra.Command {
	var revision string
	command := &cobra.Command{
		Use:    "link <artifact-id>",
		Short:  "Print the link to an artifact's page (use revyl artifact open --no-open)",
		Hidden: true,
		Long: `Print the link to an artifact's page, which anyone in your organization can
open. The link follows the latest revision; --revision links
one revision by the number or id revyl artifact revisions lists.`,
		Example: `  revyl artifact link <artifact-id>
  revyl artifact link <artifact-id> --revision 2 --json`,
		Args: cobra.ExactArgs(1),
		RunE: artifactRunE(func(cmd *cobra.Command, args []string) error {
			_, target, err := resolveArtifactTarget(cmd, args[0], revision, "artifact link")
			if err != nil {
				return err
			}
			link := artifactPageURL(cmd, target)
			setArtifactCompletion(cmd, "linked", target.artifact.Id.String())
			if artifactJSONOutput(cmd) {
				return writeIndentedJSON(cmd.OutOrStdout(), map[string]interface{}{
					"contract":    "revyl_artifact_link.v1",
					"artifact_id": target.artifact.Id.String(),
					"revision_id": target.revision.Id.String(),
					"url":         link,
				})
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), link)
			return err
		}),
	}
	command.Flags().StringVar(&revision, "revision", "", "Link this revision (number or id from revyl artifact revisions)")
	command.Flags().Bool("json", false, "Output stable JSON")
	return command
}

type artifactSummaryFile struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int    `json:"size_bytes"`
}

// artifactProvenance counts what an HTML artifact rests on. A frame carries
// captured data when it stores query values beside its HTML, or when it is an
// Atlas Chat frame, which stores its captured values inside. CitedCaptures is
// nil when the server cannot list citations.
type artifactProvenance struct {
	Frames                 int  `json:"frames"`
	FramesWithCapturedData int  `json:"frames_with_captured_data"`
	CitedCaptures          *int `json:"cited_captures,omitempty"`
}

type artifactSummary struct {
	Contract             string               `json:"contract"`
	ArtifactID           string               `json:"artifact_id"`
	Kind                 string               `json:"kind"`
	Title                string               `json:"title"`
	Visibility           string               `json:"visibility"`
	LatestRevisionID     string               `json:"latest_revision_id"`
	LatestRevisionNumber int                  `json:"latest_revision_number"`
	RevisionCount        int                  `json:"revision_count"`
	RendersAs            string               `json:"renders_as"`
	File                 *artifactSummaryFile `json:"file,omitempty"`
	Provenance           *artifactProvenance  `json:"provenance,omitempty"`
	UpdatedAt            time.Time            `json:"updated_at"`
	URL                  string               `json:"url"`
}

func newArtifactGetCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "get <artifact-id>",
		Short: "Show an artifact's title, kind, visibility, revisions and links",
		Long: `Show what an artifact is at a glance: its title, kind, visibility, latest
revision and revision count, how its page renders it (board, page, or a file's
viewer), its link, and what it rests on: frames, frames carrying captured data,
and the captures its frames cite. Use revyl artifact pull for its contents.`,
		Example: `  revyl artifact get <artifact-id>
  revyl artifact get <artifact-id> --json`,
		Args: cobra.ExactArgs(1),
		RunE: artifactRunE(func(cmd *cobra.Command, args []string) error {
			client, target, err := resolveArtifactTarget(cmd, args[0], "", "artifact get")
			if err != nil {
				return err
			}
			artifactID := target.artifact.Id.String()
			number := artifactRevisionNumber(target.revision)
			summary := artifactSummary{
				Contract:             "revyl_artifact.v1",
				ArtifactID:           artifactID,
				Kind:                 string(target.artifact.Kind),
				Title:                target.artifact.Title,
				Visibility:           string(target.artifact.Visibility),
				LatestRevisionID:     target.revision.Id.String(),
				LatestRevisionNumber: number,
				RevisionCount:        number,
				UpdatedAt:            target.artifact.UpdatedAt,
				URL:                  artifactPageURL(cmd, target),
			}
			switch target.artifact.Kind {
			case api.ArtifactKindHtml:
				document, err := target.revision.Document.AsHtmlArtifactDocument()
				if err != nil {
					return fmt.Errorf("read the html revision: %w", err)
				}
				provenance := &artifactProvenance{Frames: len(document.Frames)}
				for _, frame := range document.Frames {
					if frame.Data != nil || frame.Blob.ContentType == artifactContentTypeJSON {
						provenance.FramesWithCapturedData++
					}
				}
				summary.RendersAs = "board"
				if len(document.Frames) == 1 && artifactFrameRendersAsPage(document.Frames[0]) {
					summary.RendersAs = "page"
				}
				evidence, err := client.ListArtifactEvidence(cmd.Context(), artifactID, summary.LatestRevisionID)
				var apiErr *api.APIError
				switch {
				case err == nil:
					cited := len(evidence)
					provenance.CitedCaptures = &cited
				case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound:
				default:
					return artifactAPIError("artifact get", err)
				}
				summary.Provenance = provenance
			case api.ArtifactKindFile:
				document, err := target.revision.Document.AsFileArtifactDocument()
				if err != nil {
					return fmt.Errorf("read the file revision: %w", err)
				}
				summary.RendersAs = string(document.RenderTier)
				summary.File = &artifactSummaryFile{Filename: document.Filename, ContentType: document.VerifiedContentType, SizeBytes: document.VerifiedByteSize}
			default:
				return fmt.Errorf("artifact kind %q is not supported by this CLI version; upgrade with revyl upgrade", target.artifact.Kind)
			}
			setArtifactCompletion(cmd, "fetched", artifactID)
			if artifactJSONOutput(cmd) {
				return writeIndentedJSON(cmd.OutOrStdout(), summary)
			}
			table := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintf(table, "Title\t%s\n", summary.Title)
			fmt.Fprintf(table, "ID\t%s\n", summary.ArtifactID)
			fmt.Fprintf(table, "Kind\t%s, shown as %s\n", summary.Kind, summary.RendersAs)
			fmt.Fprintf(table, "Visibility\t%s\n", summary.Visibility)
			fmt.Fprintf(table, "Revision\t%d of %d (%s)\n", summary.LatestRevisionNumber, summary.RevisionCount, summary.LatestRevisionID)
			fmt.Fprintf(table, "Updated\t%s\n", summary.UpdatedAt.UTC().Format("2006-01-02 15:04"))
			if summary.File != nil {
				fmt.Fprintf(table, "File\t%s, %s, %d bytes\n", summary.File.Filename, summary.File.ContentType, summary.File.SizeBytes)
			}
			if provenance := summary.Provenance; provenance != nil {
				cited := "citations unavailable"
				if provenance.CitedCaptures != nil {
					cited = fmt.Sprintf("cited captures %d", *provenance.CitedCaptures)
				}
				fmt.Fprintf(table, "Provenance\tframes %d, with captured data %d, %s\n", provenance.Frames, provenance.FramesWithCapturedData, cited)
			}
			fmt.Fprintf(table, "Link\t%s\n", summary.URL)
			return table.Flush()
		}),
	}
	command.Flags().Bool("json", false, "Output stable JSON")
	return command
}

// artifactFrameRendersAsPage reports whether an artifact's only frame shows as
// a scrolling page: an HTML frame, or an Atlas Chat page, which keeps its
// conversation-scoped storage key. Other Atlas Chat frames are board frames.
func artifactFrameRendersAsPage(frame api.ArtifactFrame) bool {
	return frame.Blob.ContentType != artifactContentTypeJSON || strings.HasPrefix(frame.Blob.Key, "atlas-chat/")
}

// artifactPDFFilename names a page's PDF as the page's own PDF button does.
func artifactPDFFilename(title string) string {
	slug := strings.Trim(artifactSlugUnsafe.ReplaceAllString(strings.ToLower(title), "-"), "-")
	if len(slug) > 60 {
		slug = strings.TrimRight(slug[:60], "-")
	}
	if slug == "" {
		slug = "page"
	}
	return slug + ".pdf"
}

// artifactDownloadPath is where download writes: the default name in the
// current directory, inside -o when it is a directory, or -o itself. It never
// names an existing file.
func artifactDownloadPath(output, defaultName string) (string, error) {
	path := defaultName
	if output != "" {
		path = output
		if info, err := os.Stat(output); err == nil && info.IsDir() {
			path = filepath.Join(output, defaultName)
		}
	}
	if _, err := os.Lstat(path); err == nil {
		return "", &artifactCommandError{code: "file_exists", message: path + " already exists", nextStep: "Pass -o <path> to save it elsewhere"}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return path, nil
}

func newArtifactDownloadCommand() *cobra.Command {
	var output, revision string
	var pdf bool
	command := &cobra.Command{
		Use:   "download <artifact-id>",
		Short: "Download a file artifact, or a page as PDF",
		Long: `Download a file artifact's file under its own name in the current directory,
or to -o <path> (a file path, or a directory to save into). --pdf downloads an
Atlas Chat page as the PDF its page's PDF button gives. --revision downloads one
revision by the number or id revyl artifact revisions lists. Download never
overwrites an existing file. To save an HTML artifact's frames, use
revyl artifact pull.`,
		Example: `  revyl artifact download <artifact-id>
  revyl artifact download <artifact-id> -o ./downloads/ --revision 2
  revyl artifact download <artifact-id> --pdf --json`,
		Args: cobra.ExactArgs(1),
		RunE: artifactRunE(func(cmd *cobra.Command, args []string) error {
			client, target, err := resolveArtifactTarget(cmd, args[0], revision, "artifact download")
			if err != nil {
				return err
			}
			artifactID, revisionID := target.artifact.Id.String(), target.revision.Id.String()
			format, path := "file", ""
			var sizeBytes int64
			switch {
			case pdf && target.artifact.Kind == api.ArtifactKindFile:
				return &artifactCommandError{code: "no_pdf", message: "artifact " + artifactID + " is a file artifact", nextStep: "Download its file without --pdf"}
			case pdf:
				format = "pdf"
				if path, err = artifactDownloadPath(output, artifactPDFFilename(target.artifact.Title)); err != nil {
					return err
				}
				err = writeArtifactFileAtomically(path, func(w io.Writer) error {
					written, err := client.DownloadArtifactPagePDF(cmd.Context(), artifactID, revisionID, w)
					sizeBytes = written
					return err
				})
				var apiErr *api.APIError
				if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
					return &artifactCommandError{code: "no_pdf", message: "artifact " + artifactID + " has no PDF: only Atlas Chat pages do", nextStep: "Save its frames with revyl artifact pull " + artifactID}
				}
				if err != nil {
					return artifactAPIError("artifact download", err)
				}
			case target.artifact.Kind == api.ArtifactKindFile:
				document, err := target.revision.Document.AsFileArtifactDocument()
				if err != nil {
					return fmt.Errorf("read the file revision: %w", err)
				}
				if path, err = artifactDownloadPath(output, artifactLocalFilename(document.Filename)); err != nil {
					return err
				}
				if err := writeArtifactFileAtomically(path, func(w io.Writer) error {
					return client.DownloadArtifactBlob(cmd.Context(), artifactID, revisionID, document.Blob, w)
				}); err != nil {
					return artifactAPIError("artifact download", err)
				}
				sizeBytes = int64(document.Blob.SizeBytes)
			default:
				return &artifactCommandError{code: "not_a_file", message: "artifact " + artifactID + " is an html artifact", nextStep: "Pass --pdf for a page, or save its frames with revyl artifact pull " + artifactID}
			}
			setArtifactCompletion(cmd, "downloaded_"+format, artifactID)
			if artifactJSONOutput(cmd) {
				return writeIndentedJSON(cmd.OutOrStdout(), map[string]interface{}{
					"contract":    "revyl_artifact_download.v1",
					"artifact_id": artifactID,
					"revision_id": revisionID,
					"path":        path,
					"format":      format,
					"size_bytes":  sizeBytes,
				})
			}
			cmd.PrintErrf("Downloaded %q revision %d (%d bytes).\n", target.artifact.Title, artifactRevisionNumber(target.revision), sizeBytes)
			_, err = fmt.Fprintln(cmd.OutOrStdout(), path)
			return err
		}),
	}
	command.Flags().StringVarP(&output, "output", "o", "", "Save to this path, or into this directory")
	command.Flags().StringVar(&revision, "revision", "", "Download this revision (number or id from revyl artifact revisions)")
	command.Flags().BoolVar(&pdf, "pdf", false, "Download an Atlas Chat page as PDF")
	command.Flags().Bool("json", false, "Output stable JSON")
	return command
}
