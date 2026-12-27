//go:build !windows

package main

import (
	"os"
	"syscall"
)

// belongsToAnotherUser reports whether files made in directory now, such as
// under sudo, would be unreadable to the person it belongs to.
func belongsToAnotherUser(directory string) (bool, error) {
	info, err := os.Stat(directory)
	if err != nil {
		return false, err
	}
	owner, known := info.Sys().(*syscall.Stat_t)
	return known && int(owner.Uid) != os.Geteuid(), nil
}
