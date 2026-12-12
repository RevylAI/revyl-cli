//go:build windows

package main

import (
	"os"
	"os/user"
	"path/filepath"
)

// mcpProxyHomeDirectory returns the profile directory Windows records for
// this account, which HOME does not change.
func mcpProxyHomeDirectory() (string, error) {
	account, err := user.Current()
	if err != nil {
		return "", err
	}
	return account.HomeDir, nil
}

// openMCPProxyTrustFile opens homeDirectory's trusted-backends file. Windows
// checks no owner or access list here; the profile directory's default access
// list already limits it to this account, SYSTEM and administrators.
func openMCPProxyTrustFile(homeDirectory string) (*os.File, error) {
	return os.Open(filepath.Join(homeDirectory, filepath.FromSlash(mcpProxyTrustedBackendsFile)))
}
