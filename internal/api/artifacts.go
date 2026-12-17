package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
)

// ArtifactListOptions filters an organization's artifact listing.
type ArtifactListOptions struct {
	Kind                string
	AgentConversationID string
	Cursor              string
	Limit               int
}

// ArtifactRevisionConflictError is a 409 from a revision write whose
// expected_latest_revision_id is no longer the artifact's latest revision.
type ArtifactRevisionConflictError struct {
	Message          string
	LatestRevisionID string
}

func (e *ArtifactRevisionConflictError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return "the artifact has a newer revision"
}

// ArtifactUploadMode reports how a file reached storage.
type ArtifactUploadMode string

const (
	ArtifactUploadModeSingle    ArtifactUploadMode = "single"
	ArtifactUploadModeMultipart ArtifactUploadMode = "multipart"
)

func (c *Client) ListArtifacts(ctx context.Context, options ArtifactListOptions) (*ArtifactPage, error) {
	values := url.Values{}
	for name, value := range map[string]string{
		"kind":                  options.Kind,
		"agent_conversation_id": options.AgentConversationID,
		"cursor":                options.Cursor,
	} {
		if value != "" {
			values.Set(name, value)
		}
	}
	if options.Limit > 0 {
		values.Set("limit", strconv.Itoa(options.Limit))
	}
	path := "/api/v1/artifacts"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	resp, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var page ArtifactPage
	if err := parseResponse(resp, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

func (c *Client) GetArtifact(ctx context.Context, artifactID string) (*ArtifactDetail, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, fmt.Sprintf("/api/v1/artifacts/%s", url.PathEscape(artifactID)), nil)
	if err != nil {
		return nil, err
	}
	var detail ArtifactDetail
	if err := parseResponse(resp, &detail); err != nil {
		return nil, err
	}
	return &detail, nil
}

// DeleteArtifact deletes an artifact for good, with every revision and the
// stored content no other artifact in the organization uses.
func (c *Client) DeleteArtifact(ctx context.Context, artifactID string) error {
	resp, err := c.doRequest(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/artifacts/%s", url.PathEscape(artifactID)), nil)
	if err != nil {
		return err
	}
	return parseResponse(resp, nil)
}

// ListArtifactRevisions returns the revisions people saw, newest first. Servers
// that predate display numbering return every stored revision.
func (c *Client) ListArtifactRevisions(ctx context.Context, artifactID, cursor string, limit int) (*ArtifactRevisionPage, error) {
	values := url.Values{}
	if cursor != "" {
		values.Set("cursor", cursor)
	}
	if limit > 0 {
		values.Set("limit", strconv.Itoa(limit))
	}
	path := fmt.Sprintf("/api/v1/artifacts/%s/revisions", url.PathEscape(artifactID))
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	resp, err := c.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var page ArtifactRevisionPage
	if err := parseResponse(resp, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// CreateArtifact is not retried: a repeated create would make a second artifact.
// ListArtifactEvidence returns the captures a revision's HTML frames cite.
func (c *Client) ListArtifactEvidence(ctx context.Context, artifactID, revisionID string) ([]ChatEvidence, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, fmt.Sprintf("/api/v1/artifacts/%s/revisions/%s/evidence", url.PathEscape(artifactID), url.PathEscape(revisionID)), nil)
	if err != nil {
		return nil, err
	}
	var evidence []ChatEvidence
	if err := parseResponse(resp, &evidence); err != nil {
		return nil, err
	}
	return evidence, nil
}

func (c *Client) CreateArtifact(ctx context.Context, request *ArtifactCreateRequest) (*ArtifactDetail, error) {
	resp, err := c.doRequestOnce(ctx, http.MethodPost, "/api/v1/artifacts", request)
	if err != nil {
		return nil, err
	}
	var detail ArtifactDetail
	if err := parseResponse(resp, &detail); err != nil {
		return nil, err
	}
	return &detail, nil
}

// CreateArtifactRevision is not retried. A stale expected_latest_revision_id
// returns *ArtifactRevisionConflictError carrying the current latest revision.
func (c *Client) CreateArtifactRevision(ctx context.Context, artifactID string, request *ArtifactRevisionCreateRequest) (*ArtifactRevision, error) {
	resp, err := c.doRequestOnce(ctx, http.MethodPost, fmt.Sprintf("/api/v1/artifacts/%s/revisions", url.PathEscape(artifactID)), request)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusConflict {
		defer resp.Body.Close()
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxUploadErrorBodyBytes))
		var conflict ArtifactRevisionConflict
		if readErr == nil && json.Unmarshal(body, &conflict) == nil && conflict.Code != nil && *conflict.Code == "revision_conflict" {
			result := &ArtifactRevisionConflictError{Message: conflict.Message}
			if conflict.LatestRevisionId != nil {
				result.LatestRevisionID = conflict.LatestRevisionId.String()
			}
			return nil, result
		}
		return nil, parseAPIErrorBody(resp.StatusCode, body)
	}
	var revision ArtifactRevision
	if err := parseResponse(resp, &revision); err != nil {
		return nil, err
	}
	return &revision, nil
}

// artifactBlobOverrunBytes bounds how far past its recorded size a mismatched
// download is read, so the error can report what arrived.
const artifactBlobOverrunBytes = 1 << 20

// ArtifactBlobMismatchError is a downloaded blob whose bytes differ from the
// size and SHA-256 its revision records, as when a proxy rewrites the body.
type ArtifactBlobMismatchError struct {
	ExpectedSha256  string
	ExpectedSize    int64
	ReceivedSha256  string
	ReceivedSize    int64
	ReceivedAtLeast bool
	ContentType     string
	ContentEncoding string
}

func (e *ArtifactBlobMismatchError) Error() string {
	received := fmt.Sprintf("%d bytes, SHA-256 %s", e.ReceivedSize, e.ReceivedSha256)
	if e.ReceivedAtLeast {
		received = fmt.Sprintf("more than %d bytes", e.ReceivedSize)
	}
	served := "Content-Type " + e.ContentType
	if e.ContentEncoding != "" {
		served += ", Content-Encoding " + e.ContentEncoding
	}
	return fmt.Sprintf("downloaded blob %s does not match its recorded size and SHA-256: expected %d bytes, SHA-256 %s; received %s (%s)", e.ExpectedSha256, e.ExpectedSize, e.ExpectedSha256, received, served)
}

// DownloadArtifactBlob streams one blob of a revision into w and verifies its
// size and SHA-256. It asks for the stored bytes unencoded, because a CDN may
// rewrite a compressible body. The request is retried only before a response
// arrives.
func (c *Client) DownloadArtifactBlob(ctx context.Context, artifactID, revisionID string, blob ArtifactBlob, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, partUploadAttemptTimeout(int64(blob.SizeBytes)))
	defer cancel()
	path := fmt.Sprintf("/api/v1/artifacts/%s/revisions/%s/blobs/%s", url.PathEscape(artifactID), url.PathEscape(revisionID), url.PathEscape(blob.Sha256))
	downloadClient := *c.httpClient
	downloadClient.Timeout = 0
	resp, err := c.doRequestWithRetryClient(ctx, http.MethodGet, path, nil, &downloadClient, map[string]string{"Accept-Encoding": "identity"})
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return parseResponse(resp, nil)
	}
	defer resp.Body.Close()
	hasher := sha256.New()
	limit := int64(blob.SizeBytes) + artifactBlobOverrunBytes
	written, err := io.Copy(io.MultiWriter(w, hasher), io.LimitReader(resp.Body, limit))
	if err != nil {
		return fmt.Errorf("download of blob %s was interrupted: %w", blob.Sha256, err)
	}
	if received := hex.EncodeToString(hasher.Sum(nil)); written != int64(blob.SizeBytes) || received != blob.Sha256 {
		return &ArtifactBlobMismatchError{
			ExpectedSha256:  blob.Sha256,
			ExpectedSize:    int64(blob.SizeBytes),
			ReceivedSha256:  received,
			ReceivedSize:    written,
			ReceivedAtLeast: written == limit,
			ContentType:     resp.Header.Get("Content-Type"),
			ContentEncoding: resp.Header.Get("Content-Encoding"),
		}
	}
	return nil
}

// DownloadArtifactPagePDF streams the PDF of an Atlas Chat page revision into
// w and returns its size. Pages that are not Atlas Chat pages answer 404.
func (c *Client) DownloadArtifactPagePDF(ctx context.Context, artifactID, revisionID string, w io.Writer) (int64, error) {
	path := fmt.Sprintf("/api/v1/chat/artifacts/%s/pdf", url.PathEscape(artifactID)) + "?" + url.Values{"revision_id": {revisionID}}.Encode()
	resp, err := c.doRequestWithRetry(ctx, http.MethodGet, path, nil)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode >= 400 {
		return 0, parseResponse(resp, nil)
	}
	defer resp.Body.Close()
	written, err := io.Copy(w, resp.Body)
	if err != nil {
		return written, fmt.Errorf("download of the page PDF was interrupted: %w", err)
	}
	return written, nil
}

// GrantArtifactUpload is not retried; an unused grant expires on its own.
func (c *Client) GrantArtifactUpload(ctx context.Context, request *ArtifactUploadRequest) (*ArtifactUploadGrant, error) {
	resp, err := c.doRequestOnce(ctx, http.MethodPost, "/api/v1/artifacts/uploads", request)
	if err != nil {
		return nil, err
	}
	var grant ArtifactUploadGrant
	if err := parseResponse(resp, &grant); err != nil {
		return nil, err
	}
	if (grant.Single == nil) == (grant.Multipart == nil) {
		return nil, errors.New("the upload grant names neither or both of a single and a multipart upload")
	}
	return &grant, nil
}

// CompleteArtifactUpload is sent once. The server hashes every byte, so it
// runs under the upload timeout instead of the default request timeout.
func (c *Client) CompleteArtifactUpload(ctx context.Context, uploadID string, request *ArtifactUploadCompleteRequest) (*ArtifactUploadCompleted, error) {
	resp, err := c.doRequestOnceWithClient(ctx, http.MethodPost, fmt.Sprintf("/api/v1/artifacts/uploads/%s/complete", url.PathEscape(uploadID)), request, c.uploadClient)
	if err != nil {
		return nil, err
	}
	var completed ArtifactUploadCompleted
	if err := parseResponse(resp, &completed); err != nil {
		return nil, err
	}
	return &completed, nil
}

// TransferArtifactUpload sends a file's bytes to a presigned grant. Only the
// idempotent PUTs are retried, each with bounded attempts. The returned parts
// complete a multipart upload and are empty for a single one.
func (c *Client) TransferArtifactUpload(ctx context.Context, grant *ArtifactUploadGrant, filePath string, fileSize int64) (ArtifactUploadMode, []ArtifactUploadPart, error) {
	if grant.Single != nil {
		return ArtifactUploadModeSingle, nil, c.uploadFileWithHeadersAndRetry(ctx, grant.Single.Url, grant.Single.Headers, filePath, fileSize)
	}
	multipart := grant.Multipart
	partSize := int64(multipart.PartSizeBytes)
	if partSize <= 0 || int64(len(multipart.PartUrls)) != (fileSize+partSize-1)/partSize {
		return ArtifactUploadModeMultipart, nil, errors.New("the multipart upload grant does not cover this file's size")
	}
	plan := &multipartPlan{partSize: partSize, parts: make([]multipartUploadPartURL, len(multipart.PartUrls))}
	for index, partURL := range multipart.PartUrls {
		plan.parts[index] = multipartUploadPartURL{PartNumber: index + 1, UploadURL: partURL}
	}
	completed, err := c.uploadMultipartParts(ctx, filePath, fileSize, plan)
	if err != nil {
		return ArtifactUploadModeMultipart, nil, err
	}
	parts := make([]ArtifactUploadPart, len(completed))
	for index, part := range completed {
		parts[index] = ArtifactUploadPart{PartNumber: part.PartNumber, Etag: part.ETag}
	}
	return ArtifactUploadModeMultipart, parts, nil
}

// HashFileSHA256 streams a file and returns its lowercase hex SHA-256 and size.
func HashFileSHA256(path string) (string, int64, error) {
	// #nosec G304 -- the caller explicitly selects this local file to hash and upload.
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	hasher := sha256.New()
	size, err := io.Copy(hasher, file)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), size, nil
}
