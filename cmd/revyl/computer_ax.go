package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
)

func newComputerAXCommand() *cobra.Command {
	name := api.ComputerScreenAXName
	command := &cobra.Command{
		Use:   name + " C1",
		Short: "List the frontmost window's elements on a Mac computer",
		Long: fmt.Sprintf(`List the frontmost window's elements from the Mac computer's accessibility
tree: each element's role, name, value and context, and its frame in
screenshot pixels, the coordinates click --x/--y and the other screen actions
take. At most %d elements, top to bottom and left to right; truncated says the
list was cut. age_ms is how long ago the computer last confirmed the list.

The first read on a computer starts its accessibility reader, which can take a
few seconds; screen_ax_unavailable means retry. A Linux computer, or a
host that predates this command, refuses with screen_ax_unsupported.`, api.ComputerScreenAXMaxElements),
		Example: "  revyl computer " + name + " C1\n  revyl computer " + name + " C1 --json",
		Args:    cobra.ExactArgs(1),
	}
	command.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			id, err := resolveComputerID(cmd, invocation, args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = id.String()
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			return client.GetComputerScreenAX(cmd.Context(), id, "cli")
		})
	}
	return command
}

func writeComputerScreenAX(cmd *cobra.Command, result *api.ComputerScreenAX, jsonOutput bool) error {
	if jsonOutput {
		return writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "%s — %s (%d elements, %.0f ms old)\n", computerPrintable(result.App), computerPrintable(result.Window), len(result.Elements), result.AgeMs)
	for _, element := range result.Elements {
		line := fmt.Sprintf("%-10s %4d,%-4d %4dx%-4d %s", element.Role, element.X, element.Y, element.Width, element.Height, computerPrintable(element.Name))
		if element.Value != "" && element.Value != element.Name {
			line += " = " + computerPrintable(element.Value)
		}
		if element.Context != "" {
			line += " [" + computerPrintable(element.Context) + "]"
		}
		fmt.Fprintln(out, strings.TrimRight(line, " "))
	}
	if result.Truncated {
		fmt.Fprintf(cmd.ErrOrStderr(), "The list was cut at %d elements or the reader's line limit.\n", len(result.Elements))
	}
	return nil
}
