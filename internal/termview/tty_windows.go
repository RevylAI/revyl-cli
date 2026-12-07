//go:build windows

package termview

import (
	"os"
	"time"

	"golang.org/x/term"
)

const resizePollInterval = 500 * time.Millisecond

func watchResize(out *os.File, resized chan<- struct{}) func() {
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(resizePollInterval)
		defer ticker.Stop()
		lastCols, lastRows, _ := term.GetSize(int(out.Fd()))
		for {
			select {
			case <-ticker.C:
				cols, rows, err := term.GetSize(int(out.Fd()))
				if err != nil || cols == lastCols && rows == lastRows {
					continue
				}
				lastCols, lastRows = cols, rows
				select {
				case resized <- struct{}{}:
				default:
				}
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}

func cellSize(*os.File, int, int) CellSize { return CellSize{} }
