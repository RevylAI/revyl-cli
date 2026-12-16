package ui

import (
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

const banner = `
  ██████╗ ███████╗██╗   ██╗██╗   ██╗██╗     
  ██╔══██╗██╔════╝██║   ██║╚██╗ ██╔╝██║     
  ██████╔╝█████╗  ██║   ██║ ╚████╔╝ ██║     
  ██╔══██╗██╔══╝  ╚██╗ ██╔╝  ╚██╔╝  ██║     
  ██║  ██║███████╗ ╚████╔╝    ██║   ███████╗
  ╚═╝  ╚═╝╚══════╝  ╚═══╝     ╚═╝   ╚══════╝`

// Tagline says what Revyl gives an agent in the words agents search with.
const Tagline = "Cloud iOS simulators, Android emulators, browsers and Macs for coding agents"

const DocsURL = "https://docs.revyl.com"

// DisplayVersion trims version, strips at most one leading "v", and prepends "v".
func DisplayVersion(version string) string {
	return "v" + strings.TrimPrefix(strings.TrimSpace(version), "v")
}

func PrintBanner(version string) {
	if quietMode {
		return
	}

	styledBanner := lipgloss.NewStyle().
		Foreground(Purple).
		Bold(true).
		Render(banner)

	fmt.Fprintln(os.Stderr, styledBanner)
	fmt.Fprintln(os.Stderr)

	taglineStyle := lipgloss.NewStyle().
		Foreground(lipgloss.Color("245")).
		Italic(true).
		PaddingLeft(2)
	fmt.Fprintln(os.Stderr, taglineStyle.Render(Tagline))
	fmt.Fprintln(os.Stderr)

	infoStyle := lipgloss.NewStyle().
		Foreground(lipgloss.Color("245")).
		PaddingLeft(2)

	fmt.Fprintln(os.Stderr, infoStyle.Render(fmt.Sprintf("Version: %s", version)))
	fmt.Fprintln(os.Stderr, infoStyle.Render(fmt.Sprintf("Docs:    %s", DocsURL)))
	fmt.Fprintln(os.Stderr)
}

type helpRow struct{ command, description string }

// helpSection renders a heading and its rows with the descriptions aligned.
func helpSection(heading string, rows []helpRow) string {
	purple := lipgloss.NewStyle().Foreground(Purple).Bold(true)
	width := 0
	for _, row := range rows {
		width = max(width, len(row.command))
	}
	lines := []string{purple.Render(heading)}
	for _, row := range rows {
		padding := strings.Repeat(" ", width-len(row.command)+2)
		lines = append(lines, "  "+purple.Render(row.command)+padding+row.description)
	}
	return strings.Join(lines, "\n")
}

var agentHelpRows = []helpRow{
	{"revyl billing plans", "Free plan, Pro rates and what needs a card; no sign-in"},
	{"revyl skill install", "Add Revyl's skills to Claude Code, Codex or Cursor"},
	{"revyl mcp", "Connect MCP hosts to Revyl's hosted MCP server"},
	{"revyl schema", "Machine-readable CLI schema"},
}

var startHelpRows = []helpRow{
	{"revyl auth login", "Sign in; a person approves in a browser"},
	{"revyl init", "Detect your app and write .revyl/config.yaml"},
	{"revyl dev", "Run your app on a cloud simulator or emulator with a live viewer"},
	{"revyl device start", "Start a cloud device or browser and drive it"},
	{"revyl test run <name>", "Run a Revyl test"},
}

// GetCondensedHelp returns the compact CLI help shown by root revyl when not launching the TUI.
func GetCondensedHelp() string {
	purple := lipgloss.NewStyle().Foreground(Purple).Bold(true)
	dim := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	hint := lipgloss.NewStyle().Foreground(lipgloss.Color("245")).Italic(true)

	return fmt.Sprintf("%s\n\n%s\n\n%s\n\n%s  %s\n%s  support@revyl.ai\n\n%s\n",
		purple.Render("Revyl")+" - "+dim.Render(Tagline),
		helpSection("Getting Started:", startHelpRows),
		helpSection("For coding agents:", agentHelpRows),
		purple.Render("Docs: "),
		DocsURL,
		purple.Render("Help: "),
		hint.Render(`Use "revyl --help" for a full list of commands.`),
	)
}

func GetHelpText() string {
	purple := lipgloss.NewStyle().Foreground(Purple).Bold(true)
	dim := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	quickStart := append(append([]helpRow{}, startHelpRows...),
		helpRow{"revyl workflow run <name>", "Run a workflow"},
		helpRow{"revyl explore run [app]", "Build an Atlas map of your app"},
	)

	return fmt.Sprintf("%s\n\n%s\n\n%s\n\n%s  %s\n%s  support@revyl.ai",
		dim.Render(Tagline+". Run, see and test your app on Revyl's cloud devices from Claude Code, Codex, Cursor or a terminal."),
		helpSection("Quick Start:", quickStart),
		helpSection("For coding agents:", agentHelpRows),
		purple.Render("Docs: "),
		DocsURL,
		purple.Render("Help: "),
	)
}
