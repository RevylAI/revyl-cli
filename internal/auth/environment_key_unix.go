//go:build !windows

package auth

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// ReadInheritedAPIKey takes REVYL_API_KEY from the pipe a parent revyl process
// passed through PassEnvironmentAPIKey or ExecEnvironmentWithAPIKey, when it
// passed one. Call it first in main.
func ReadInheritedAPIKey() {
	descriptor, ok := os.LookupEnv(apiKeyDescriptorVariable)
	if !ok {
		return
	}
	_ = os.Unsetenv(apiKeyDescriptorVariable)
	value, err := readAPIKeyDescriptor(descriptor)
	rememberEnvironmentAPIKey(value, err == nil)
}

// ConcealEnvironmentAPIKey moves REVYL_API_KEY, and every other variable that
// holds the same key, out of the process environment into memory, so no child
// process inherits it and EnvironmentAPIKey still returns it. The environment a process starts with stays readable by other
// processes of the same user (/proc/<pid>/environ, KERN_PROCARGS2), so when
// the key arrived that way the CLI executes itself again without it and reads
// it back from an inherited pipe. Call it after ReadInheritedAPIKey, before a
// command that runs repository code starts. It returns only when the key is
// already out of the starting environment, or with an error when the CLI could
// not execute itself again, in which case the caller must not run that code.
func ConcealEnvironmentAPIKey() error {
	if environmentAPIKeyConcealed() {
		return nil
	}
	value, configured := os.LookupEnv(apiKeyEnvironmentVariable)
	_ = os.Unsetenv(apiKeyEnvironmentVariable)
	rememberEnvironmentAPIKey(value, configured)
	if strings.TrimSpace(value) == "" {
		return nil
	}
	for _, entry := range os.Environ() {
		if holdsAPIKey(entry, value) {
			name, _, _ := strings.Cut(entry, "=")
			_ = os.Unsetenv(name)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find this revyl binary: %w", err)
	}
	environment, release, err := environmentWithInheritedAPIKey(os.Environ())
	if err != nil {
		return err
	}
	// #nosec G204 -- the CLI re-executes its own binary with its own arguments, without a shell.
	err = syscall.Exec(executable, os.Args, environment)
	release()
	return fmt.Errorf("run %s again: %w", executable, err)
}

// ExecEnvironmentWithAPIKey returns environment for syscall.Exec of a revyl
// binary: it names a descriptor that stays open across the exec and holds
// REVYL_API_KEY. release closes that descriptor when the exec fails.
func ExecEnvironmentWithAPIKey(environment []string) (execEnvironment []string, release func(), err error) {
	if _, configured := EnvironmentAPIKey(); !configured {
		return environment, func() {}, nil
	}
	return environmentWithInheritedAPIKey(withoutAPIKeyVariables(environment))
}

func environmentWithInheritedAPIKey(environment []string) ([]string, func(), error) {
	value, _ := EnvironmentAPIKey()
	reader, err := newAPIKeyPipe(value)
	if err != nil {
		return nil, nil, err
	}
	if _, err := unix.FcntlInt(reader.Fd(), unix.F_SETFD, 0); err != nil {
		_ = reader.Close()
		return nil, nil, err
	}
	withDescriptor := append(append([]string(nil), environment...), fmt.Sprintf("%s=%d", apiKeyDescriptorVariable, reader.Fd()))
	return withDescriptor, func() { _ = reader.Close() }, nil
}

// PassEnvironmentAPIKey gives a revyl child process REVYL_API_KEY through an
// inherited pipe instead of its environment. Call release once cmd has
// started, or when it will not start.
func PassEnvironmentAPIKey(cmd *exec.Cmd) (release func(), err error) {
	value, configured := EnvironmentAPIKey()
	if !configured {
		return func() {}, nil
	}
	reader, err := newAPIKeyPipe(value)
	if err != nil {
		return nil, err
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(withoutAPIKeyVariables(cmd.Env), fmt.Sprintf("%s=%d", apiKeyDescriptorVariable, 3+len(cmd.ExtraFiles)))
	cmd.ExtraFiles = append(cmd.ExtraFiles, reader)
	return func() { _ = reader.Close() }, nil
}

func withoutAPIKeyVariables(environment []string) []string {
	key := EnvironmentAPIKeyValue()
	filtered := make([]string, 0, len(environment))
	for _, entry := range environment {
		if strings.HasPrefix(entry, apiKeyEnvironmentVariable+"=") || strings.HasPrefix(entry, apiKeyDescriptorVariable+"=") || holdsAPIKey(entry, key) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}
