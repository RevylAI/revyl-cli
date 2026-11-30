package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type computerTransferFixture struct {
	mu          sync.Mutex
	staged      []byte
	committed   map[string]any
	reads       int
	deleted     bool
	storageAuth []string
}

func serveComputerTransfers(t *testing.T, id, transferID uuid.UUID, pendingReads int, guestFile []byte) (*Client, *computerTransferFixture) {
	t.Helper()
	previous := computerTransferPollInterval
	computerTransferPollInterval = time.Millisecond
	t.Cleanup(func() { computerTransferPollInterval = previous })
	fixture := &computerTransferFixture{}
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		fixture.storageAuth = append(fixture.storageAuth, r.Header.Get("Authorization"))
		switch r.Method {
		case http.MethodPut:
			fixture.staged, _ = io.ReadAll(r.Body)
		case http.MethodGet:
			_, _ = w.Write(guestFile)
		}
	}))
	t.Cleanup(storage.Close)
	base := fmt.Sprintf("/api/v1/computer-runs/%s/files", id)
	transfer := func(direction, state string, extra string) string {
		return fmt.Sprintf(`{"transfer_id":%q,"direction":%q,"state":%q%s}`, transferID, direction, state, extra)
	}
	settled := func(direction string) string {
		fixture.reads++
		if fixture.reads <= pendingReads {
			return transfer(direction, "pending", "")
		}
		if direction == "download" {
			return transfer(direction, "succeeded", fmt.Sprintf(`,"size_bytes":%d,"download_url":%q,"download_expires_at":"2026-11-30T00:00:00Z"`, len(guestFile), storage.URL+"/get"))
		}
		return transfer(direction, "succeeded", fmt.Sprintf(`,"size_bytes":%d`, len(fixture.staged)))
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == base+"/uploads":
			var body ComputerFileUploadCreate
			_ = json.NewDecoder(r.Body).Decode(&body)
			fmt.Fprintf(w, `{"transfer_id":%q,"size_bytes":%d,"upload_url":%q,"expires_at":"2026-11-30T00:00:00Z"}`, transferID, body.SizeBytes, storage.URL+"/put")
		case r.Method == http.MethodPost && r.URL.Path == fmt.Sprintf("%s/uploads/%s/commit", base, transferID):
			_ = json.NewDecoder(r.Body).Decode(&fixture.committed)
			fmt.Fprint(w, settled("upload"))
		case r.Method == http.MethodGet && r.URL.Path == fmt.Sprintf("%s/uploads/%s", base, transferID):
			fmt.Fprint(w, settled("upload"))
		case r.Method == http.MethodPost && r.URL.Path == base+"/downloads":
			_ = json.NewDecoder(r.Body).Decode(&fixture.committed)
			fmt.Fprint(w, settled("download"))
		case r.Method == http.MethodGet && r.URL.Path == fmt.Sprintf("%s/downloads/%s", base, transferID):
			fmt.Fprint(w, settled("download"))
		case r.Method == http.MethodDelete && r.URL.Path == fmt.Sprintf("%s/downloads/%s", base, transferID):
			fixture.deleted = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(backend.Close)
	return NewClientWithBaseURL("fixture-key", backend.URL), fixture
}

func TestComputerUploadStreamsToStorageWithoutCredentialsAndWaitsForTheCommit(t *testing.T) {
	id, transferID := uuid.New(), uuid.New()
	client, fixture := serveComputerTransfers(t, id, transferID, 2, nil)
	data := bytes.Repeat([]byte("revyl"), 100_000)

	upload, err := client.CreateComputerFileUpload(context.Background(), id, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if err := PutComputerFileUpload(context.Background(), upload, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	transfer, err := client.CommitComputerFileUpload(context.Background(), id, upload.TransferId, "app/build.tgz", true)
	if err != nil {
		t.Fatal(err)
	}

	if transfer.State != ComputerFileTransferStateSucceeded || *transfer.SizeBytes != len(data) || fixture.reads != 3 {
		t.Fatalf("transfer = %+v after %d reads", transfer, fixture.reads)
	}
	if !bytes.Equal(fixture.staged, data) || fixture.storageAuth[0] != "" {
		t.Fatalf("storage got %d bytes with Authorization %q", len(fixture.staged), fixture.storageAuth[0])
	}
	path, _ := base64.URLEncoding.DecodeString(fixture.committed["path_b64"].(string))
	if string(path) != "app/build.tgz" || fixture.committed["append"] != true {
		t.Fatalf("commit = %v", fixture.committed)
	}
}

func TestComputerDownloadFetchesExactlyTheGuestFileAndDeletesIt(t *testing.T) {
	id, transferID := uuid.New(), uuid.New()
	guestFile := []byte("zipped output")
	client, fixture := serveComputerTransfers(t, id, transferID, 1, guestFile)

	transfer, err := client.CreateComputerFileDownload(context.Background(), id, "dist.zip")
	if err != nil {
		t.Fatal(err)
	}
	var received bytes.Buffer
	if err := FetchComputerFileDownload(context.Background(), transfer, &received); err != nil {
		t.Fatal(err)
	}
	if err := client.DeleteComputerFileDownload(context.Background(), id, transfer.TransferId); err != nil {
		t.Fatal(err)
	}

	if received.String() != string(guestFile) || !fixture.deleted || fixture.storageAuth[0] != "" {
		t.Fatalf("received %q, deleted %v, storage Authorization %q", received.String(), fixture.deleted, fixture.storageAuth[0])
	}
}

func TestComputerDownloadRefusesBytesThatDoNotMatchTheGuestFile(t *testing.T) {
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("short"))
	}))
	defer storage.Close()
	size, url := 9, storage.URL
	transfer := &ComputerFileTransfer{SizeBytes: &size, DownloadUrl: &url}

	err := FetchComputerFileDownload(context.Background(), transfer, io.Discard)

	if err == nil || !strings.Contains(err.Error(), "size did not match") {
		t.Fatalf("err = %v", err)
	}
}

func TestComputerTransferURLMustBeHTTPS(t *testing.T) {
	for _, raw := range []string{"http://storage.invalid/put", "file:///etc/passwd", "https://"} {
		if _, err := computerTransferURL(raw); err == nil {
			t.Errorf("%q was accepted", raw)
		}
	}
	if _, err := computerTransferURL("https://storage.invalid/put?X-Amz-Signature=x"); err != nil {
		t.Fatal(err)
	}
}

func TestComputerUploadRefusesAFileOverTheBound(t *testing.T) {
	if _, err := NewClientWithBaseURL("fixture-key", "http://127.0.0.1:1").CreateComputerFileUpload(context.Background(), uuid.New(), ComputerMaxTransferBytes+1); err == nil {
		t.Fatal("an oversize upload was staged")
	}
}

func TestComputerTransferStillPendingAtTheWaitLimitIsReturnedPending(t *testing.T) {
	id, transferID := uuid.New(), uuid.New()
	client, fixture := serveComputerTransfers(t, id, transferID, 1_000_000, nil)
	previous := computerTransferWaitLimit
	computerTransferWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { computerTransferWaitLimit = previous })

	transfer, err := client.CommitComputerFileUpload(context.Background(), id, transferID, "app/build.tgz", false)

	if err != nil || transfer.State != ComputerFileTransferStatePending || fixture.reads < 2 {
		t.Fatalf("transfer = %+v, err = %v after %d reads", transfer, err, fixture.reads)
	}
}
