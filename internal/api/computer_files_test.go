package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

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
