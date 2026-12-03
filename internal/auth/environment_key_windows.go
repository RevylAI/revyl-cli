//go:build windows

package auth

import "os/exec"

// ReadInheritedAPIKey does nothing on Windows, where no revyl process passes
// the key through a pipe.
func ReadInheritedAPIKey() {}

// ConcealEnvironmentAPIKey leaves REVYL_API_KEY in the environment on Windows,
// where child processes cannot inherit a pipe through os/exec.
func ConcealEnvironmentAPIKey() error { return nil }

// ExecEnvironmentWithAPIKey returns environment unchanged on Windows.
func ExecEnvironmentWithAPIKey(environment []string) (execEnvironment []string, release func(), err error) {
	return environment, func() {}, nil
}

// PassEnvironmentAPIKey leaves cmd to inherit REVYL_API_KEY on Windows.
func PassEnvironmentAPIKey(cmd *exec.Cmd) (release func(), err error) {
	return func() {}, nil
}
