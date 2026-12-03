package auth

import (
	"os"

	"golang.org/x/sys/unix"
)

func processRecord() ([]byte, error) {
	return unix.SysctlRaw("kern.procargs2", os.Getpid())
}
