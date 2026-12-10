//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestComputerLocalInputRejectsConcurrentSymlinkSwaps(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "input")
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(path, []byte("allowed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("forbidden"), 0600); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var done sync.WaitGroup
	done.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			swap := filepath.Join(dir, "swap")
			_ = os.Symlink(other, swap)
			_ = os.Rename(swap, path)
			_ = os.WriteFile(swap, []byte("allowed"), 0600)
			_ = os.Rename(swap, path)
		}
	})
	defer func() { close(stop); done.Wait() }()
	for range 100 {
		file, err := openComputerInput(path)
		if err != nil {
			continue
		}
		data, readErr := readComputerInput(file, 64)
		file.Close()
		if readErr == nil && string(data) == "forbidden" {
			t.Fatal("symlink race read an unintended file")
		}
	}
}
