//go:build !windows

package main

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestMCPProxyHomeDirectoryComesFromTheUserDatabaseAndNeverFromHOME(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	account, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil {
		t.Skipf("this account is not in the user database: %v", err)
	}

	home, err := homeDirectoryOfUID(os.Getuid())
	if err != nil || home != account.HomeDir {
		t.Fatalf("home = %q, err = %v; want %q", home, err, account.HomeDir)
	}

	const uidWithoutAnAccount = 2147480000
	if _, err := user.LookupId(strconv.Itoa(uidWithoutAnAccount)); err == nil {
		t.Skip("the test uid has an account here")
	}
	if home, err := homeDirectoryOfUID(uidWithoutAnAccount); err == nil {
		t.Fatalf("uid without an account: home = %q; want an error rather than HOME", home)
	}
}

func TestReadMCPProxyTrustedBackendsRefusesAFileOthersCanWrite(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".revyl", "trusted-backends.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"backends": ["https://backend.example.test"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, mode := range []os.FileMode{0o600, 0o644, 0o444} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := readMCPProxyTrustedBackends(home); err != nil {
			t.Errorf("mode %04o: %v; want the file read", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0o620, 0o602, 0o666} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if origins, err := readMCPProxyTrustedBackends(home); err == nil {
			t.Errorf("mode %04o: origins = %q; want a refusal", mode, origins)
		}
	}
}

func TestCheckMCPProxyTrustOwnerRefusesAnotherAccountAndAllowsRootOnlyWhereAsked(t *testing.T) {
	uid := os.Getuid()
	ownedByThisAccount := &syscall.Stat_t{Uid: uint32(uid), Mode: 0o700}
	ownedByRoot := &syscall.Stat_t{Uid: 0, Mode: 0o755}
	ownedByAnother := &syscall.Stat_t{Uid: uint32(uid + 1), Mode: 0o700}

	if err := checkMCPProxyTrustOwner(ownedByThisAccount, uid, false); err != nil {
		t.Fatalf("owned by this account: %v", err)
	}
	if uid != 0 {
		if err := checkMCPProxyTrustOwner(ownedByRoot, uid, false); err == nil {
			t.Fatal("a root-owned trust file: want a refusal")
		}
	}
	if err := checkMCPProxyTrustOwner(ownedByRoot, uid, true); err != nil {
		t.Fatalf("a root-owned home or parent: %v", err)
	}
	if err := checkMCPProxyTrustOwner(ownedByAnother, uid, true); err == nil {
		t.Fatal("owned by another account: want a refusal")
	}
}

func TestCheckMCPProxyTrustParentAcceptsOnlyARootOwnedStickyDirectoryOthersCanWrite(t *testing.T) {
	uid := os.Getuid()
	for _, tc := range []struct {
		name   string
		status syscall.Stat_t
		want   bool
	}{
		{name: "root 0755", status: syscall.Stat_t{Uid: 0, Mode: 0o755}, want: true},
		{name: "root sticky 1777, like /tmp", status: syscall.Stat_t{Uid: 0, Mode: syscall.S_ISVTX | 0o777}, want: true},
		{name: "root 0777 without sticky", status: syscall.Stat_t{Uid: 0, Mode: 0o777}},
		{name: "this account 0775", status: syscall.Stat_t{Uid: uint32(uid), Mode: 0o775}},
		{name: "another account sticky 1777", status: syscall.Stat_t{Uid: uint32(uid + 1), Mode: syscall.S_ISVTX | 0o777}},
	} {
		if err := checkMCPProxyTrustParent(&tc.status, uid); (err == nil) != tc.want {
			t.Errorf("%s: err = %v, want accepted = %t", tc.name, err, tc.want)
		}
	}
}

func TestReadMCPProxyTrustedBackendsRefusesARevylDirectoryThatIsASymbolicLink(t *testing.T) {
	home := t.TempDir()
	elsewhere := t.TempDir()
	writeTrustedBackendsFile(t, elsewhere)
	if err := os.Symlink(filepath.Join(elsewhere, ".revyl"), filepath.Join(home, ".revyl")); err != nil {
		t.Fatal(err)
	}

	origins, err := readMCPProxyTrustedBackends(home)

	if err == nil || !strings.Contains(err.Error(), "~/.revyl is a symbolic link") {
		t.Fatalf("origins = %q, err = %v; want a refusal naming ~/.revyl", origins, err)
	}
}

func TestReadMCPProxyTrustedBackendsRefusesAHomeOrParentOthersCanWrite(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent")
	home := filepath.Join(parent, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTrustedBackendsFile(t, home)
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700); _ = os.Chmod(home, 0o700) })
	if _, err := readMCPProxyTrustedBackends(home); err != nil {
		t.Fatalf("safe home and parents: %v", err)
	}

	for _, tc := range []struct {
		directory string
		mode      os.FileMode
		want      string
	}{
		{directory: home, mode: 0o770, want: "your home directory"},
		{directory: home, mode: 0o707, want: "your home directory"},
		{directory: parent, mode: 0o777, want: "above your home directory"},
		{directory: parent, mode: 0o770, want: "above your home directory"},
	} {
		if err := os.Chmod(tc.directory, tc.mode); err != nil {
			t.Fatal(err)
		}
		origins, err := readMCPProxyTrustedBackends(home)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s mode %04o: origins = %q, err = %v; want a refusal containing %q", tc.directory, tc.mode, origins, err, tc.want)
		}
		if err := os.Chmod(tc.directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func writeTrustedBackendsFile(t *testing.T, home string) string {
	t.Helper()
	path := filepath.Join(home, ".revyl", "trusted-backends.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"backends": ["https://backend.example.test"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadMCPProxyTrustedBackendsRefusesASymbolicLinkInPlaceOfTheFile(t *testing.T) {
	home := t.TempDir()
	path := writeTrustedBackendsFile(t, home)
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}

	origins, err := readMCPProxyTrustedBackends(home)

	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("origins = %q, err = %v; want a refusal naming the symbolic link", origins, err)
	}
}

func TestReadMCPProxyTrustedBackendsRefusesADirectoryOthersCanWrite(t *testing.T) {
	home := t.TempDir()
	path := writeTrustedBackendsFile(t, home)
	directory := filepath.Dir(path)

	for _, mode := range []os.FileMode{0o700, 0o755, 0o555} {
		if err := os.Chmod(directory, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := readMCPProxyTrustedBackends(home); err != nil {
			t.Errorf("directory mode %04o: %v; want the file read", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0o770, 0o707, 0o777} {
		if err := os.Chmod(directory, mode); err != nil {
			t.Fatal(err)
		}
		if origins, err := readMCPProxyTrustedBackends(home); err == nil || !strings.Contains(err.Error(), "its directory") {
			t.Errorf("directory mode %04o: origins = %q, err = %v; want a refusal naming the directory", mode, origins, err)
		}
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestReadMCPProxyTrustedBackendsRefusesAFileThatIsNotRegular(t *testing.T) {
	home := t.TempDir()
	path := writeTrustedBackendsFile(t, home)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("cannot make a FIFO here: %v", err)
	}

	origins, err := readMCPProxyTrustedBackends(home)

	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("origins = %q, err = %v; want a refusal without blocking on the FIFO", origins, err)
	}
}
