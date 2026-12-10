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
tree, one per line: its ref, role, name and the named actions it lists. Give a
ref as the target of click, type or select to act on exactly that element;
after any input, list again, since an older ref is refused. --json adds each
element's value, context and frame in screenshot pixels. At most %d
elements, top to bottom and left to right; truncated says the list was cut.

The first read on a computer starts its accessibility reader, which can take a
few seconds; screen_ax_unavailable means retry. A Linux computer, or a
host that predates this command, refuses with screen_ax_unsupported.`, api.ComputerScreenAXMaxElements),
		Example: "  revyl computer " + name + " C1\n  revyl computer click C1 12.7\n  revyl computer " + name + " C1 --json",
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
	fmt.Fprintf(out, "%s — %s (%d elements)\n", computerPrintable(result.App), computerPrintable(result.Window), len(result.Elements))
	for _, element := range result.Elements {
		line := fmt.Sprintf("%-8s %-10s %s", element.Ref, element.Role, computerPrintable(element.Name))
		if len(element.Actions) > 0 {
			line += "  [" + strings.Join(element.Actions, " ") + "]"
		}
		fmt.Fprintln(out, strings.TrimRight(line, " "))
	}
	if result.Truncated {
		fmt.Fprintf(cmd.ErrOrStderr(), "The list was cut at %d elements or the reader's line limit.\n", len(result.Elements))
	}
	return nil
}
