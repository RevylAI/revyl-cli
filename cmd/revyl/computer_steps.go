package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
)

func addComputerStepCommands(parent *cobra.Command) {
	for _, step := range []struct{ name, short, example string }{
		{"instruction", "Click, double-click, right-click or type into the one thing a plain-language instruction names", `revyl computer instruction C1 "Open the File menu"
  revyl computer instruction C1 "type refund into the Search articles field"
  revyl computer instruction C1 "double-click report.pdf"
  revyl computer instruction C1 "right-click the file"`},
		{"validation", "Check a plain-language statement against the computer's screen", `revyl computer validation C1 "The cart shows 2 items"`},
		{"extract", "Read a value off the computer's screen", `revyl computer extract C1 "the order number"`},
	} {
		command := &cobra.Command{
			Use:     step.name + " C1 DESCRIPTION",
			Short:   step.short,
			Example: "  " + step.example,
			Args:    cobra.ExactArgs(2),
		}
		command.Flags().String("engine", "auto", "Who answers: local (the computer's own model), hosted (Revyl's hosted grounding), or auto (local first, hosted as the fallback)")
		command.RunE = func(cmd *cobra.Command, args []string) error {
			return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
				id, err := resolveComputerID(cmd, invocation, args[0])
				if err != nil {
					return nil, err
				}
				invocation.ComputerSessionID = id.String()
				engine, _ := cmd.Flags().GetString("engine")
				request := api.ComputerStepRequest{StepType: step.name, Description: args[1], Engine: engine, Via: "cli"}
				if err := api.ValidateComputerStep(request); err != nil {
					return nil, err
				}
				client, err := computerClient(cmd)
				if err != nil {
					return nil, err
				}
				result, err := client.RunComputerStep(cmd.Context(), id, request)
				var refusal *api.APIError
				if errors.As(err, &refusal) && refusal.StatusCode == 404 && refusal.Code == "" {
					refusal.Message = "this Revyl server does not run computer steps yet"
				}
				return result, err
			})
		}
		parent.AddCommand(command)
	}
	parent.AddCommand(newComputerOpenCommand(), newComputerWaitCommand(), newComputerAXCommand(), newComputerPermissionsCommand())
}

func newComputerPermissionsCommand() *cobra.Command {
	permissions := &cobra.Command{Use: "permissions", Short: "Set an app's macOS privacy permissions on a Mac computer", RunE: computerHelp}
	set := &cobra.Command{
		Use:   "set C1 --app PATH <name=value>...",
		Short: "Allow, deny or unset Accessibility, Screen Recording and Microphone for a signed app",
		Long: `Set macOS privacy permissions for one signed app on a Mac computer, so the
app can see the screen, drive the Mac and hear the microphone however it is
launched: open, Finder or the Dock, not only through Revyl. Each argument is
name=value: name is accessibility, screen_recording or microphone, and value
is allow, deny or unset.

--app is the absolute path of the .app bundle inside the computer; copying an
app into /Applications needs sudo, and the workspace does not. Each grant
is keyed by the app's bundle identifier and bound to its code signature, so a
rebuild signed by the same Developer ID keeps it and a different app that
reuses the identifier gets nothing. An ad-hoc signed app's grant holds only
for that exact build. Unsigned apps, Apple's apps and Revyl's own agents are
refused. The grant lives on the computer's disk: a persistent computer, and a
snapshot of one, keep it. It shows in the computer's Activity, and needs a
role that may run commands on the computer.

applied means the computer read every permission back as asked; refused and
failed exit non-zero.`,
		Example: `  revyl computer upload C1 MyApp.zip MyApp.zip
  revyl computer exec C1 -- /usr/bin/ditto -x -k MyApp.zip .
  revyl computer permissions set C1 --app /Users/computer/workspace/MyApp.app accessibility=allow screen_recording=allow microphone=allow
  revyl computer exec C1 -- /usr/bin/open /Users/computer/workspace/MyApp.app`,
		Args: cobra.MinimumNArgs(2),
	}
	set.Flags().String("app", "", "Absolute path of the .app bundle inside the computer (required)")
	set.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			id, err := resolveComputerID(cmd, invocation, args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = id.String()
			granted, err := api.ParseComputerAppPermissions(args[1:])
			if err != nil {
				return nil, err
			}
			app, _ := cmd.Flags().GetString("app")
			request := api.ComputerAppPermissionsRequest{App: app, Permissions: granted, Via: "cli"}
			if err := api.ValidateComputerAppPermissions(request); err != nil {
				return nil, err
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			return client.SetComputerAppPermissions(cmd.Context(), id, request)
		})
	}
	permissions.AddCommand(set)
	return permissions
}

func writeComputerAppPermissions(cmd *cobra.Command, result *api.ComputerAppPermissionsResult, jsonOutput bool) error {
	if jsonOutput {
		return writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON)
	}
	names := make([]string, 0, len(result.Permissions))
	for name, value := range result.Permissions {
		names = append(names, name+"="+value)
	}
	sort.Strings(names)
	summary := fmt.Sprintf("permissions %s app=%s", result.Status, computerPrintable(result.App))
	if result.BundleID != nil {
		summary += " bundle_id=" + computerPrintable(*result.BundleID)
	}
	if result.TeamID != nil {
		summary += " team_id=" + computerPrintable(*result.TeamID)
	}
	if len(names) > 0 {
		summary += " " + strings.Join(names, " ")
	}
	fmt.Fprintln(cmd.OutOrStdout(), summary)
	if result.Reason != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "reason: "+computerPrintable(*result.Reason))
	}
	if result.AdhocSigned != nil && *result.AdhocSigned {
		fmt.Fprintln(cmd.ErrOrStderr(), "This app is ad-hoc signed, so the grant holds only for this exact build; sign it with a Developer ID to keep it across rebuilds.")
	}
	return nil
}

func newComputerOpenCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "open C1 APP [URL]",
		Short: "Open an app, a web page, or a page in a named app on a Mac computer",
		Long: `Open an app, a web page, or a page in a named app on a Mac computer, and
return once the app is frontmost. APP is an application's name, such as Safari
or "Google Chrome"; a lone http or https URL opens in Safari. The guest runs
open with these as separate arguments, never through a shell.

opened means the app is in front, not that a page finished loading; follow
with revyl computer wait for the page's content. timed_out means the app was
not frontmost within --timeout, and failed that open refused, such as for an
app the computer does not have. Both exit non-zero.`,
		Example: `  revyl computer open C1 Safari https://example.com
  revyl computer open C1 "System Settings"
  revyl computer open C1 https://example.com`,
		Args: cobra.RangeArgs(2, 3),
	}
	command.Flags().Duration("timeout", api.ComputerAppOpenDefaultSeconds*time.Second, fmt.Sprintf("How long to wait for the app to be frontmost (1s-%ds)", api.ComputerAppOpenMaxSeconds))
	command.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			id, err := resolveComputerID(cmd, invocation, args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = id.String()
			timeout, _ := cmd.Flags().GetDuration("timeout")
			request := api.ComputerAppOpenRequest{TimeoutSeconds: timeout.Seconds(), Via: "cli"}
			switch {
			case len(args) == 3:
				request.App, request.URL = args[1], args[2]
			case strings.Contains(args[1], "://"):
				request.URL = args[1]
			default:
				request.App = args[1]
			}
			if err := api.ValidateComputerAppOpen(request); err != nil {
				return nil, err
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			return client.OpenComputerApp(cmd.Context(), id, request)
		})
	}
	return command
}

func newComputerWaitCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "wait C1 STATEMENT",
		Short: "Wait until a plain-language statement holds on the computer's screen",
		Long: `Check a plain-language statement against the computer's screen, as
validation does, again and again with a growing pause until it holds or
--timeout passes. It never sleeps blindly: every pause is followed by a check.
passed exits zero; timed_out exits non-zero with the last check's answer.`,
		Example: `  revyl computer wait C1 "The search results list refund articles"
  revyl computer wait C1 "The page shows Order confirmed" --timeout 60s`,
		Args: cobra.ExactArgs(2),
	}
	command.Flags().Duration("timeout", api.ComputerWaitDefaultSeconds*time.Second, fmt.Sprintf("How long to keep checking (1s-%ds)", api.ComputerWaitMaxSeconds))
	command.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			id, err := resolveComputerID(cmd, invocation, args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = id.String()
			timeout, _ := cmd.Flags().GetDuration("timeout")
			request := api.ComputerWaitRequest{Statement: args[1], TimeoutSeconds: timeout.Seconds(), Via: "cli"}
			if err := api.ValidateComputerWait(request); err != nil {
				return nil, err
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			return client.WaitForComputerStatement(cmd.Context(), id, request)
		})
	}
	return command
}

func writeComputerWait(cmd *cobra.Command, result *api.ComputerWaitResult, jsonOutput bool) error {
	if jsonOutput {
		return writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON)
	}
	summary := fmt.Sprintf("wait %s attempts=%d seconds=%.2f", result.Status, result.Attempts, result.Seconds)
	if last := result.Last; last != nil {
		summary += " last=" + last.Status + " engine=" + last.Engine
	}
	fmt.Fprintln(cmd.OutOrStdout(), summary)
	if last := result.Last; last != nil && last.StatusReason != nil && *last.StatusReason != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "last check: "+computerPrintable(*last.StatusReason))
	}
	return nil
}

func writeComputerAppOpen(cmd *cobra.Command, result *api.ComputerAppOpenResult, jsonOutput bool) error {
	if jsonOutput {
		return writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON)
	}
	summary := fmt.Sprintf("open %s app=%s attempts=%d seconds=%.2f", result.Status, computerPrintable(result.App), result.Attempts, result.Seconds)
	if result.FrontmostApp != nil {
		summary += " frontmost=" + computerPrintable(*result.FrontmostApp)
	}
	fmt.Fprintln(cmd.OutOrStdout(), summary)
	if result.Reason != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "reason: "+computerPrintable(*result.Reason))
	}
	return nil
}

func writeComputerStep(cmd *cobra.Command, result *api.ComputerStepResult, jsonOutput bool) error {
	if jsonOutput {
		return writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON)
	}
	summary := fmt.Sprintf("%s %s engine=%s attempts=%d seconds=%.2f", result.StepType, result.Status, result.Engine, result.Attempts, result.Seconds)
	if result.LocalEngine != nil {
		summary += " local_engine=" + computerPrintable(*result.LocalEngine)
	}
	if result.Point != nil {
		summary += fmt.Sprintf(" point=(%d,%d)", result.Point.X, result.Point.Y)
	}
	fmt.Fprintln(cmd.OutOrStdout(), summary)
	if result.ExtractedData != nil {
		fmt.Fprintln(cmd.OutOrStdout(), computerPrintable(result.ExtractedData.Information))
	}
	if result.StatusReason != nil && *result.StatusReason != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "reason: "+computerPrintable(*result.StatusReason))
	}
	if timing := result.Timing; timing != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "timing: capture=%.2f host_round_trip=%.2f queue=%.2f image=%.2f first_token=%.2f decode=%.2f act=%.2f\n", timing.CaptureSeconds, timing.HostRoundTripSeconds, timing.QueueSeconds, timing.ImageSeconds, timing.FirstTokenSeconds, timing.DecodeSeconds, timing.ActSeconds)
	}
	if result.Status == "uncertain" {
		fmt.Fprintln(cmd.ErrOrStderr(), "Revyl could not confirm this step, so it is not a pass; input may already have been sent. Take a screenshot before acting again.")
	}
	return nil
}
