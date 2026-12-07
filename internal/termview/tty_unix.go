//go:build !windows

package termview

import (
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

func watchResize(_ *os.File, resized chan<- struct{}) func() {
	signals := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(signals, syscall.SIGWINCH)
	go func() {
		for {
			select {
			case <-signals:
				select {
				case resized <- struct{}{}:
				default:
				}
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(signals)
		close(done)
	}
}

func cellSize(out *os.File, cols, rows int) CellSize {
	size, err := unix.IoctlGetWinsize(int(out.Fd()), unix.TIOCGWINSZ)
	if err != nil || size.Xpixel == 0 || size.Ypixel == 0 || cols <= 0 || rows <= 0 {
		return CellSize{}
	}
	return CellSize{WidthPx: int(size.Xpixel) / cols, HeightPx: int(size.Ypixel) / rows}
}
