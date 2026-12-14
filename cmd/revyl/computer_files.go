package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
)

// computerTransferResult is the stable output of an upload or download; it
// never carries a presigned URL.
type computerTransferResult struct {
	ComputerSessionID string `json:"computer_session_id"`
	TransferID        string `json:"transfer_id"`
	Direction         string `json:"direction"`
	State             string `json:"state"`
	LocalPath         string `json:"local_path"`
	RemotePath        string `json:"remote_path"`
	SizeBytes         *int   `json:"size_bytes,omitempty"`
	ErrorCode         string `json:"error_code,omitempty"`
}

var computerTransferErrors = map[string]string{
	"not_found":       "nothing exists at that path in the computer's workspace",
	"access_denied":   "the computer refused access to that path",
	"not_a_file":      "that path is not a regular file",
	"too_large":       fmt.Sprintf("the file is larger than %d bytes", api.ComputerMaxTransferBytes),
	"transfer_failed": "the computer could not reach Revyl's storage; retry",
	"size_mismatch":   "the bytes that arrived did not match the file's size; retry",
	"write_failed":    "the computer could not write that path; check the path and free space",
	"timed_out":       "the transfer took longer than 5 minutes inside the computer",
	"unknown":         "the transfer's outcome is unknown; check the file before retrying",
}

func addComputerFileTransferCommands(command *cobra.Command) {
	upload := &cobra.Command{
		Use:   "upload C1 LOCAL REMOTE",
		Short: "Upload a local file of up to 1 GiB to a guest-relative path",
		Long: `Upload a local file to a path relative to the computer's workspace,
creating missing directories. The file streams through Revyl's storage, so it
can be up to 1 GiB. --append adds the bytes to the end of the remote file
instead of replacing it.`,
	}
	upload.Flags().Bool("append", false, "Append to the remote file instead of replacing it")
	upload.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			if len(args) != 3 {
				return nil, errors.New("computer upload requires a computer UUID or name, a local file and a guest-relative path")
			}
			id, err := resolveComputerID(cmd, invocation, args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = id.String()
			if err := api.ValidateComputerPath(args[2]); err != nil {
				return nil, err
			}
			appendBytes, _ := cmd.Flags().GetBool("append")
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			return uploadComputerFile(cmd.Context(), client, id, args[1], args[2], appendBytes)
		})
	}
	download := &cobra.Command{
		Use:   "download C1 REMOTE LOCAL",
		Short: "Download a guest file of up to 1 GiB",
		Long: `Download a regular file from a path relative to the computer's workspace.
The file streams through Revyl's storage, so it can be up to 1 GiB; LOCAL is
replaced only once every byte has arrived.`,
	}
	download.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			if len(args) != 3 {
				return nil, errors.New("computer download requires a computer UUID or name, a guest-relative path and a local file")
			}
			id, err := resolveComputerID(cmd, invocation, args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = id.String()
			if err := api.ValidateComputerPath(args[1]); err != nil {
				return nil, err
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			return downloadComputerFile(cmd.Context(), client, id, args[1], args[2])
		})
	}
	command.AddCommand(upload, download)
}

func uploadComputerFile(ctx context.Context, client *api.Client, id uuid.UUID, localPath, remotePath string, appendBytes bool) (*computerTransferResult, error) {
	// #nosec G304 -- the caller explicitly selects this local file as the upload source.
	file, err := os.Open(localPath)
	if err != nil {
		return nil, errors.New("local file could not be opened; check the path and permissions")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("local path must be a regular file")
	}
	if info.Size() > api.ComputerMaxTransferBytes {
		return nil, fmt.Errorf("local file is larger than the %d-byte upload limit", api.ComputerMaxTransferBytes)
	}
	upload, err := client.CreateComputerFileUpload(ctx, id, info.Size())
	if err != nil {
		return nil, err
	}
	if err := api.PutComputerFileUpload(ctx, upload, io.LimitReader(file, info.Size())); err != nil {
		return nil, err
	}
	transfer, err := client.CommitComputerFileUpload(ctx, id, upload.TransferId, remotePath, appendBytes)
	if err != nil {
		return nil, err
	}
	return computerTransferOutput(id, transfer, localPath, remotePath), nil
}

func downloadComputerFile(ctx context.Context, client *api.Client, id uuid.UUID, remotePath, localPath string) (*computerTransferResult, error) {
	transfer, err := client.CreateComputerFileDownload(ctx, id, remotePath)
	if err != nil {
		return nil, err
	}
	if transfer.State != api.ComputerFileTransferStateSucceeded {
		return computerTransferOutput(id, transfer, localPath, remotePath), nil
	}
	defer func() {
		if deleteErr := client.DeleteComputerFileDownload(context.WithoutCancel(ctx), id, transfer.TransferId); deleteErr != nil {
			fmt.Fprintln(os.Stderr, "revyl: the download's staged copy was not deleted; Revyl's storage expires it automatically after about a day")
		}
	}()
	file, err := os.CreateTemp(filepath.Dir(localPath), ".revyl-computer-download-*")
	if err != nil {
		return nil, errors.New("download destination could not be created; check the directory and permissions")
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := api.FetchComputerFileDownload(ctx, transfer, file); err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, errors.New("download could not be saved; check disk space and retry")
	}
	if err := os.Rename(file.Name(), localPath); err != nil {
		return nil, errors.New("download could not replace the destination; check permissions and retry")
	}
	return computerTransferOutput(id, transfer, localPath, remotePath), nil
}

func computerTransferOutput(id uuid.UUID, transfer *api.ComputerFileTransfer, localPath, remotePath string) *computerTransferResult {
	result := &computerTransferResult{
		ComputerSessionID: id.String(),
		TransferID:        transfer.TransferId.String(),
		Direction:         string(transfer.Direction),
		State:             string(transfer.State),
		LocalPath:         localPath,
		RemotePath:        remotePath,
		SizeBytes:         transfer.SizeBytes,
	}
	if transfer.ErrorCode != nil {
		result.ErrorCode = string(*transfer.ErrorCode)
	}
	return result
}
