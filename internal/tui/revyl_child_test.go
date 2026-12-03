//go:build !windows

package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestRevylChildReportsAKeyItCannotPassInsteadOfRunning(t *testing.T) {
	t.Setenv("REVYL_API_KEY", strings.Repeat("k", 17<<10))

	if command, err := revylChildCommand("auth", "login"); err == nil {
		t.Fatalf("revylChildCommand ran %v; want an error", command.Args)
	}
	var reported error
	message := runRevylChild(func(err error) tea.Msg {
		reported = err
		return SetupActionMsg{Action: setupActionLogin, Err: err}
	}, authLoginArgs(false)...)()
	if action, ok := message.(SetupActionMsg); !ok || action.Err == nil || reported == nil {
		t.Fatalf("message = %#v; want the pass error reported", message)
	}
}
