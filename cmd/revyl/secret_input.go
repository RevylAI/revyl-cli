package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/revyl/cli/internal/ui"
)

const maxSecretInputBytes = 512 * 1024

// readSecretInput reads a value without it appearing on argv: from stdin when
// fromStdin is set and stdin is piped, otherwise from a masked terminal prompt.
func readSecretInput(name string, fromStdin bool) (string, error) {
	if fromStdin && !term.IsTerminal(int(os.Stdin.Fd())) {
		return readBoundedSecret(os.Stdin, "value")
	}
	value, err := ui.PromptSecret(fmt.Sprintf("Value for %s:", name))
	if err != nil {
		return "", fmt.Errorf("%w; pipe the value with --stdin in non-interactive environments", err)
	}
	return value, nil
}

// readBoundedSecret reads a size-capped secret and removes one line ending.
func readBoundedSecret(reader io.Reader, noun string) (string, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxSecretInputBytes+1))
	if err != nil {
		return "", fmt.Errorf("failed to read %s from stdin: %w", noun, err)
	}
	if len(data) > maxSecretInputBytes {
		return "", fmt.Errorf("%s value must be %d KB or smaller", noun, maxSecretInputBytes/1024)
	}
	value := strings.TrimSuffix(string(data), "\n")
	value = strings.TrimSuffix(value, "\r")
	return value, nil
}

// warnSecretValueOnCommandLine points at the entry form that keeps a secret
// out of shell history and process listings.
func warnSecretValueOnCommandLine(saferCommand string) {
	ui.PrintWarning(
		"The secret value was passed on the command line, where shell history and process listings can record it. Next time run `%s` and enter it at the prompt, or pipe it with --stdin.",
		saferCommand,
	)
}
