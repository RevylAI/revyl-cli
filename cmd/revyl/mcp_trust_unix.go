//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// mcpProxyHomeDirectory returns the home directory the system user database
// records for this account. It never falls back to HOME, which an MCP
// configuration can set.
func mcpProxyHomeDirectory() (string, error) {
	return homeDirectoryOfUID(os.Getuid())
}

func homeDirectoryOfUID(uid int) (string, error) {
	account, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return "", fmt.Errorf("could not find this account (uid %d) in the system user database, so its home directory is unknown", uid)
	}
	if account.HomeDir == "" {
		return "", fmt.Errorf("the system user database records no home directory for this account (uid %d)", uid)
	}
	return account.HomeDir, nil
}

// openMCPProxyTrustFile opens homeDirectory's trusted-backends file, or
// returns an error matching fs.ErrNotExist when there is none. It opens the
// directory, then .revyl and the file inside the descriptors already open,
// following no symbolic link at either name, and checks each descriptor it
// read from: whoever can write the file, .revyl, the home directory or a
// directory above it can change what the file says, as with ssh's
// authorized_keys.
func openMCPProxyTrustFile(homeDirectory string) (*os.File, error) {
	uid := os.Getuid()
	// #nosec G304 -- homeDirectory is this account's home from the system user database, never HOME or caller input.
	home, err := os.Open(homeDirectory)
	if err != nil {
		return nil, err
	}
	defer home.Close()
	revylDescriptor, err := unix.Openat(int(home.Fd()), ".revyl", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return nil, fmt.Errorf("~/.revyl is a symbolic link or not a directory; make it a directory that belongs to you")
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: filepath.Join(homeDirectory, ".revyl"), Err: err}
	}
	revyl := os.NewFile(uintptr(revylDescriptor), filepath.Join(homeDirectory, ".revyl"))
	defer revyl.Close()
	fileDescriptor, err := unix.Openat(revylDescriptor, filepath.Base(mcpProxyTrustedBackendsFile), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ELOOP) {
		return nil, fmt.Errorf("it is a symbolic link; replace it with the file itself")
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: filepath.Join(homeDirectory, filepath.FromSlash(mcpProxyTrustedBackendsFile)), Err: err}
	}
	file := os.NewFile(uintptr(fileDescriptor), filepath.Join(homeDirectory, filepath.FromSlash(mcpProxyTrustedBackendsFile)))
	if err := checkMCPProxyTrustChain(file, revyl, home, uid); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func checkMCPProxyTrustChain(file, revyl, home *os.File, uid int) error {
	fileStatus, err := descriptorStatus(file)
	if err != nil {
		return err
	}
	if fileStatus.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return fmt.Errorf("it is not a regular file")
	}
	if err := checkMCPProxyTrustOwner(fileStatus, uid, false); err != nil {
		return err
	}
	revylStatus, err := descriptorStatus(revyl)
	if err != nil {
		return err
	}
	if err := checkMCPProxyTrustOwner(revylStatus, uid, false); err != nil {
		return fmt.Errorf("its directory ~/.revyl: %w", err)
	}
	homeStatus, err := descriptorStatus(home)
	if err != nil {
		return err
	}
	if err := checkMCPProxyTrustOwner(homeStatus, uid, true); err != nil {
		return fmt.Errorf("your home directory %s: %w", home.Name(), err)
	}
	resolvedHome, err := filepath.EvalSymlinks(home.Name())
	if err != nil {
		return err
	}
	for directory := filepath.Dir(resolvedHome); ; directory = filepath.Dir(directory) {
		var status syscall.Stat_t
		if err := syscall.Stat(directory, &status); err != nil {
			return err
		}
		if err := checkMCPProxyTrustParent(&status, uid); err != nil {
			return fmt.Errorf("%s, above your home directory: %w", directory, err)
		}
		if filepath.Dir(directory) == directory {
			return nil
		}
	}
}

func descriptorStatus(file *os.File) (*syscall.Stat_t, error) {
	var status syscall.Stat_t
	if err := syscall.Fstat(int(file.Fd()), &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// checkMCPProxyTrustOwner refuses a file or directory that another account
// owns, root excepted where rootMayOwn, or that group or others can write.
func checkMCPProxyTrustOwner(status *syscall.Stat_t, uid int, rootMayOwn bool) error {
	if int(status.Uid) != uid && !(rootMayOwn && status.Uid == 0) {
		return fmt.Errorf("it is owned by uid %d, not by this account (uid %d)", status.Uid, uid)
	}
	if status.Mode&0o022 != 0 {
		return fmt.Errorf("group or others can write it (mode %04o); run chmod go-w on it", status.Mode&0o7777)
	}
	return nil
}

// checkMCPProxyTrustParent applies the owner rule to a directory above the
// home directory, which root or this account must own. One that group or
// others can write is accepted only when root owns it and its sticky bit is
// set, as on /tmp: there nobody else can rename or replace the entries under
// it.
func checkMCPProxyTrustParent(status *syscall.Stat_t, uid int) error {
	if status.Uid == 0 && status.Mode&syscall.S_ISVTX != 0 {
		return nil
	}
	return checkMCPProxyTrustOwner(status, uid, true)
}
