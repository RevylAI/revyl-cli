package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
)

const ComputerMaxTransferBytes int64 = 1 << 30

const computerTransferURLTimeout = time.Hour

var computerTransferPollInterval = 2 * time.Second

// computerTransferWaitLimit covers the guest's five-minute exec bound plus
// queueing on its host; a transfer still pending after it is returned as is.
var computerTransferWaitLimit = 10 * time.Minute

var errComputerTransferURL = errors.New("computer transfer URL is invalid; retry the transfer")

// computerTransferHTTP sends presigned storage requests with no Revyl
// credentials and no redirects; the URL itself is the only authority.
var computerTransferHTTP = &http.Client{
	Timeout:       computerTransferURLTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// CreateComputerFileUpload stages an upload of exactly sizeBytes bytes.
func (c *Client) CreateComputerFileUpload(ctx context.Context, id uuid.UUID, sizeBytes int64) (*ComputerFileUpload, error) {
	if sizeBytes < 0 || sizeBytes > ComputerMaxTransferBytes {
		return nil, fmt.Errorf("computer uploads are at most %d bytes", ComputerMaxTransferBytes)
	}
	response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/files/uploads", id), ComputerFileUploadCreate{SizeBytes: int(sizeBytes)}, uuid.NewString(), DefaultTimeout)
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, err
	}
	var upload ComputerFileUpload
	if response.StatusCode != http.StatusOK || decodeComputerJSON(body, &upload, "transfer_id", "size_bytes", "upload_url", "expires_at") != nil || upload.TransferId == uuid.Nil || int64(upload.SizeBytes) != sizeBytes {
		return nil, errComputerResponse
	}
	return &upload, nil
}

// PutComputerFileUpload streams sizeBytes bytes from body to the staged upload.
func PutComputerFileUpload(ctx context.Context, upload *ComputerFileUpload, body io.Reader) error {
	target, err := computerTransferURL(upload.UploadUrl)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, target, body)
	if err != nil {
		return errComputerTransferURL
	}
	request.ContentLength = int64(upload.SizeBytes)
	if upload.SizeBytes == 0 {
		request.Body = http.NoBody
	}
	response, err := computerTransferHTTP.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("computer upload to storage failed; check the network and retry")
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<16))
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("computer upload to storage was refused with HTTP %d; retry the upload", response.StatusCode)
	}
	return nil
}

// CommitComputerFileUpload writes or appends a staged upload at a guest path
// and waits until the transfer settles. A repeated commit answers the first one.
func (c *Client) CommitComputerFileUpload(ctx context.Context, id, transferID uuid.UUID, path string, appendBytes bool) (*ComputerFileTransfer, error) {
	if err := ValidateComputerPath(path); err != nil {
		return nil, err
	}
	request := ComputerFileUploadCommit{PathB64: EncodeComputerBytes([]byte(path)), Append: &appendBytes}
	transfer, err := c.computerTransfer(ctx, http.MethodPost, fmt.Sprintf("/api/v1/computer-runs/%s/files/uploads/%s/commit", id, transferID), request, transferID)
	if err != nil {
		return nil, err
	}
	return c.awaitComputerTransfer(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/files/uploads/%s", id, transferID), transfer)
}

// CreateComputerFileDownload stages a guest file for download and waits until it settles.
func (c *Client) CreateComputerFileDownload(ctx context.Context, id uuid.UUID, path string) (*ComputerFileTransfer, error) {
	if err := ValidateComputerPath(path); err != nil {
		return nil, err
	}
	transfer, err := c.computerTransfer(ctx, http.MethodPost, fmt.Sprintf("/api/v1/computer-runs/%s/files/downloads", id), ComputerFileDownloadCreate{PathB64: EncodeComputerBytes([]byte(path))}, uuid.Nil)
	if err != nil {
		return nil, err
	}
	return c.awaitComputerTransfer(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/files/downloads/%s", id, transfer.TransferId), transfer)
}

// FetchComputerFileDownload streams a succeeded download's bytes to destination.
func FetchComputerFileDownload(ctx context.Context, transfer *ComputerFileTransfer, destination io.Writer) error {
	if transfer.DownloadUrl == nil || transfer.SizeBytes == nil {
		return errComputerResponse
	}
	target, err := computerTransferURL(*transfer.DownloadUrl)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return errComputerTransferURL
	}
	response, err := computerTransferHTTP.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("computer download from storage failed; check the network and retry")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("computer download from storage was refused with HTTP %d; retry the download", response.StatusCode)
	}
	written, err := io.Copy(destination, io.LimitReader(response.Body, int64(*transfer.SizeBytes)+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("computer download was cut off; retry the download")
	}
	if written != int64(*transfer.SizeBytes) {
		return errors.New("computer download size did not match the guest file; retry the download")
	}
	return nil
}

// DeleteComputerFileDownload deletes a download's staged bytes.
func (c *Client) DeleteComputerFileDownload(ctx context.Context, id, transferID uuid.UUID) error {
	response, err := c.doComputerRequestOnce(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/computer-runs/%s/files/downloads/%s", id, transferID), nil, transferID.String(), DefaultTimeout)
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusNoContent {
		response.Body.Close()
		return nil
	}
	if _, err := readComputerBody(response, nil); err != nil {
		return err
	}
	return errComputerResponse
}

func (c *Client) computerTransfer(ctx context.Context, method, path string, body any, expected uuid.UUID) (*ComputerFileTransfer, error) {
	requestID := expected.String()
	if expected == uuid.Nil {
		requestID = uuid.NewString()
	}
	var (
		response *http.Response
		err      error
	)
	if method == http.MethodGet {
		response, err = c.doComputerRead(ctx, path)
	} else {
		response, err = c.doComputerRequestOnce(ctx, method, path, body, requestID, computerOperationWait)
	}
	responseBody, err := readComputerBody(response, err)
	if err != nil {
		return nil, err
	}
	var transfer ComputerFileTransfer
	if response.StatusCode != http.StatusOK || decodeComputerJSON(responseBody, &transfer, "transfer_id", "direction", "state") != nil || transfer.TransferId == uuid.Nil || expected != uuid.Nil && transfer.TransferId != expected {
		return nil, errComputerResponse
	}
	return &transfer, nil
}

func (c *Client) awaitComputerTransfer(ctx context.Context, path string, transfer *ComputerFileTransfer) (*ComputerFileTransfer, error) {
	deadline := time.After(computerTransferWaitLimit)
	for transfer.State == ComputerFileTransferStatePending {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline:
			return transfer, nil
		case <-time.After(computerTransferPollInterval):
		}
		next, err := c.computerTransfer(ctx, http.MethodGet, path, nil, transfer.TransferId)
		if err != nil {
			return nil, err
		}
		transfer = next
	}
	return transfer, nil
}

func computerTransferURL(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.Scheme != "https" && !(parsed.Scheme == "http" && isLoopbackHost(parsed.Hostname())) {
		return "", errComputerTransferURL
	}
	return parsed.String(), nil
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
