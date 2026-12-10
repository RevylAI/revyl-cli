package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
)

func addComputerScreenCommands(parent *cobra.Command) {
	for _, action := range []string{"screenshot", "click", "move", "drag", "scroll", "type", "select", "key"} {
		usage := computerScreenUsage[action]
		command := &cobra.Command{Use: action + " C1" + usage.args, Short: usage.short, Long: usage.long, Example: "  " + usage.example}
		if action == "screenshot" {
			command.Flags().String("out", "", "Save the PNG to this local file")
		} else {
			command.Flags().String("out", "", "Also save the screen after the action as a PNG to this local file, in the same call")
		}
		switch action {
		case "screenshot":
			command.Flags().String("zoom", "", "Crop a screenshot region: x0,y0,x1,y1")
		case "click", "move", "scroll":
			command.Flags().Int("x", 0, "X coordinate in screenshot pixels (required)")
			command.Flags().Int("y", 0, "Y coordinate in screenshot pixels (required)")
			if action == "click" {
				command.Flags().Lookup("x").Usage = "X coordinate in screenshot pixels (or use --target)"
				command.Flags().Lookup("y").Usage = "Y coordinate in screenshot pixels (or use --target)"
				command.Flags().String("target", "", "What to click, as the TARGET argument takes it: words, or an element ref from revyl computer ax")
				command.Flags().String("action", "", "With a ref: run this named action the element lists in ax, such as AXShowMenu, instead of pressing it")
				command.Flags().String("button", "left", "Mouse button: left, right, or middle")
				command.Flags().Int("count", 1, "Click count (1-3)")
				command.Flags().StringSlice("mods", nil, "Modifiers: shift, ctrl, alt (Option), cmd (comma separated)")
			}
			if action == "scroll" {
				command.Flags().String("direction", "", "Scroll direction: up, down, left, or right (required)")
				command.Flags().Int("amount", 3, "Scroll amount (1-20)")
				command.Flags().StringSlice("mods", nil, "Modifiers: shift, ctrl, alt (Option), cmd (comma separated)")
			}
		case "drag":
			for _, name := range []string{"start-x", "start-y", "end-x", "end-y"} {
				command.Flags().Int(name, 0, "Coordinate in screenshot pixels (required)")
			}
		case "type":
			command.Flags().String("text", "", "Text to type: up to 500 Unicode characters and 1,500 UTF-8 bytes; newline and tab are the only control characters")
			command.Flags().String("text-env", "", "Local environment variable containing text to type (not printed)")
			command.Flags().Bool("replace", false, "With a ref: set the element's whole value to the text instead of typing it")
		case "select":
			command.Flags().String("prefix", "", "Text right before TEXT, to pick one of several")
			command.Flags().String("suffix", "", "Text right after TEXT, to pick one of several")
			command.Flags().String("cursor", "", "Put the cursor before or after TEXT instead of selecting it")
		case "key":
			command.Flags().String("key", "", "Key chords separated by spaces, such as cmd+space (required)")
			command.Flags().Float64("hold", 0, "Seconds to hold the key (0-5); only with a single chord")
		}
		command.RunE = func(cmd *cobra.Command, args []string) error {
			return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
				if len(args) < 1 || len(args) > 1+usage.positional {
					return nil, fmt.Errorf("usage: revyl computer %s C1%s", action, usage.args)
				}
				id, err := resolveComputerID(cmd, invocation, args[0])
				if err != nil {
					return nil, err
				}
				invocation.ComputerSessionID = id.String()
				out, _ := cmd.Flags().GetString("out")
				if cmd.Flags().Changed("out") && out == "" {
					return nil, errors.New("--out requires a local file path")
				}
				var screenAction api.ComputerScreenAction
				var region []int
				if action == "screenshot" {
					region, err = computerScreenshotRegion(cmd)
				} else {
					screenAction, err = computerScreenAction(cmd, action, args[1:])
				}
				if err != nil {
					return nil, err
				}
				client, err := computerClient(cmd)
				if err != nil {
					return nil, err
				}
				if action == "screenshot" {
					return client.GetComputerScreenshot(cmd.Context(), id, region, "cli")
				}
				result, err := client.PerformComputerScreenAction(cmd.Context(), id, api.ComputerScreenActionRequest{
					Action: screenAction, Screenshot: out != "", Via: "cli",
				})
				var refusal *api.APIError
				if screenAction.Target != "" && errors.As(err, &refusal) && refusal.Code == "invalid_request" {
					refusal.Message += "; a backend from before --target refuses it, so use --x and --y there"
				}
				if screenAction.Ref != "" && errors.As(err, &refusal) && refusal.Code == "invalid_request" {
					refusal.Message += "; a backend from before element refs refuses them, so describe the target in words there"
				}
				return result, err
			})
		}
		parent.AddCommand(command)
	}
}

const computerRefRule = `A target that is a bare <number>.<number> token, such as 12.7, is an element
ref from the latest revyl computer ax list; anything else is words. A ref is
refused once the screen took input after that list (screen_ax_ref_stale):
run ax again. The answer's accessibility-tree verdict is passed, or
uncertain, which exits 1, is never a pass and may already have happened;
take a screenshot before acting again.`

var computerScreenUsage = map[string]struct {
	args, short, long, example string
	positional                 int
}{
	"screenshot": {short: "Save the screen as a PNG", example: "revyl computer screenshot C1 --out screen.png"},
	"click": {args: " [TARGET]", positional: 1, short: "Click a target, a ref or a point", long: `Click TARGET: words, such as "the Save button", or an element ref from
revyl computer ax, such as 12.7. Words are found on the screen; on a host that
runs the AX-first locate, a plain left click presses the element it picks
(AXPress) when the element lists it, and clicks the pointer otherwise. A ref
presses exactly that element, or runs --action, a named action it lists; an
element with no AXPress gets a left click at its centre. --x and --y click a
point instead.

` + computerRefRule, example: `revyl computer click C1 "the Save button"
  revyl computer click C1 12.7
  revyl computer click C1 12.9 --action AXShowMenu
  revyl computer click C1 --x 640 --y 400`},
	"move":   {short: "Move the pointer to a point", example: "revyl computer move C1 --x 640 --y 400"},
	"drag":   {short: "Drag from one point to another", example: "revyl computer drag C1 --start-x 100 --start-y 200 --end-x 400 --end-y 200"},
	"scroll": {short: "Scroll at a point", example: "revyl computer scroll C1 --x 640 --y 400 --direction down"},
	"type": {args: " [REF] [TEXT]", positional: 2, short: "Type text into the focused field or an element by ref", long: `Type TEXT into whatever has focus, or into the element REF names: it is
focused with the cursor at the end of its text, then typed; nothing is typed
when it does not take focus (screen_ax_not_focused). --replace sets REF's
whole value to TEXT through the accessibility tree instead. TEXT can come
from --text or --text-env instead; a lone argument that looks like a ref is
a ref, so type such text with --text.

` + computerRefRule, example: `revyl computer type C1 "hello"
  revyl computer type C1 12.20 "hello"
  revyl computer type C1 12.20 "hello" --replace`},
	"select": {args: " REF TEXT", positional: 2, short: "Select text in an element by ref", long: `Select the first occurrence of TEXT in the element REF names. --prefix and
--suffix are the text right before and after it, to pick one of several;
--cursor before or after puts the cursor there instead.

` + computerRefRule, example: `revyl computer select C1 12.20 "hello"
  revyl computer select C1 12.20 "hello" --cursor after`},
	"key": {short: "Press keys or chords", example: "revyl computer key C1 --key cmd+space"},
}

func computerScreenshotRegion(cmd *cobra.Command) ([]int, error) {
	if !cmd.Flags().Changed("zoom") {
		return nil, nil
	}
	text, _ := cmd.Flags().GetString("zoom")
	parts := strings.Split(text, ",")
	if len(parts) != 4 {
		return nil, errors.New("--zoom requires four integers: x0,y0,x1,y1")
	}
	region := make([]int, 4)
	for i, part := range parts {
		coordinate, err := strconv.Atoi(part)
		if err != nil || coordinate < 0 || coordinate > 4095 {
			return nil, errors.New("--zoom requires coordinates from 0 to 4095")
		}
		region[i] = coordinate
	}
	if region[0] >= region[2] || region[1] >= region[3] {
		return nil, errors.New("--zoom requires positive width and height")
	}
	return region, nil
}

func computerScreenAction(cmd *cobra.Command, kind string, positional []string) (api.ComputerScreenAction, error) {
	action := api.ComputerScreenAction{Action: kind}
	coordinate := func(name string) (*int, error) {
		if !cmd.Flags().Changed(name) {
			return nil, fmt.Errorf("--%s is required", name)
		}
		value, _ := cmd.Flags().GetInt(name)
		return &value, nil
	}
	var err error
	switch kind {
	case "click", "move", "scroll":
		if kind == "click" {
			action.AXAction, _ = cmd.Flags().GetString("action")
		}
		if kind == "click" && (cmd.Flags().Changed("target") || len(positional) == 1) {
			if cmd.Flags().Changed("x") || cmd.Flags().Changed("y") || cmd.Flags().Changed("target") && len(positional) == 1 {
				return action, errors.New("give the target once: as TARGET, --target, or --x and --y")
			}
			target, _ := cmd.Flags().GetString("target")
			if len(positional) == 1 {
				target = positional[0]
			}
			if api.IsComputerScreenAXRef(target) {
				action.Ref = target
			} else {
				action.Target = target
			}
			action.Button, _ = cmd.Flags().GetString("button")
			count, _ := cmd.Flags().GetInt("count")
			action.Count = &count
			action.Modifiers, _ = cmd.Flags().GetStringSlice("mods")
			break
		}
		if kind == "click" && !cmd.Flags().Changed("x") && !cmd.Flags().Changed("y") {
			return action, errors.New("give TARGET (words or a ref from revyl computer ax), or --x and --y")
		}
		action.X, err = coordinate("x")
		if err != nil {
			return action, err
		}
		action.Y, err = coordinate("y")
		if err != nil {
			return action, err
		}
		if kind == "click" {
			action.Button, _ = cmd.Flags().GetString("button")
			count, _ := cmd.Flags().GetInt("count")
			action.Count = &count
			action.Modifiers, _ = cmd.Flags().GetStringSlice("mods")
		}
		if kind == "scroll" {
			action.Direction, _ = cmd.Flags().GetString("direction")
			amount, _ := cmd.Flags().GetInt("amount")
			action.Amount = &amount
			action.Modifiers, _ = cmd.Flags().GetStringSlice("mods")
		}
	case "drag":
		for _, field := range []struct {
			name  string
			value **int
		}{{"start-x", &action.StartX}, {"start-y", &action.StartY}, {"end-x", &action.EndX}, {"end-y", &action.EndY}} {
			*field.value, err = coordinate(field.name)
			if err != nil {
				return action, err
			}
		}
	case "type":
		flagText := cmd.Flags().Changed("text") || cmd.Flags().Changed("text-env")
		if len(positional) == 2 || len(positional) == 1 && flagText {
			if !api.IsComputerScreenAXRef(positional[0]) {
				return action, errors.New("type's REF must be an element ref from revyl computer ax, such as 12.7; to type into what has focus, give only the text")
			}
			action.Ref, positional = positional[0], positional[1:]
		}
		action.Replace, _ = cmd.Flags().GetBool("replace")
		if len(positional) == 1 {
			if flagText {
				return action, errors.New("give the text once: as TEXT, --text or --text-env")
			}
			if api.IsComputerScreenAXRef(positional[0]) {
				return action, errors.New("a lone 12.20-style token is a ref: give the text as revyl computer type C1 REF TEXT, or type that text into what has focus with --text")
			}
			action.Text = positional[0]
			break
		}
		if cmd.Flags().Changed("text") == cmd.Flags().Changed("text-env") {
			return action, errors.New("provide the text as TEXT, or exactly one of --text or --text-env")
		}
		action.Text, _ = cmd.Flags().GetString("text")
		if cmd.Flags().Changed("text-env") {
			name, _ := cmd.Flags().GetString("text-env")
			var ok bool
			action.Text, ok = os.LookupEnv(name)
			if !ok || name == "" {
				return action, errors.New("--text-env must name a set local environment variable")
			}
		}
	case "select":
		if len(positional) != 2 || !api.IsComputerScreenAXRef(positional[0]) {
			return action, errors.New("usage: revyl computer select C1 REF TEXT, with REF an element ref from revyl computer ax, such as 12.20")
		}
		action.Ref, action.Text = positional[0], positional[1]
		action.Prefix, _ = cmd.Flags().GetString("prefix")
		action.Suffix, _ = cmd.Flags().GetString("suffix")
		switch cursor, _ := cmd.Flags().GetString("cursor"); cursor {
		case "":
		case "before", "after":
			action.Selection = "cursor_" + cursor
		default:
			return action, errors.New("--cursor must be before or after")
		}
	case "key":
		action.Keys, _ = cmd.Flags().GetString("key")
		action.HoldSeconds, _ = cmd.Flags().GetFloat64("hold")
	}
	return action, api.ValidateComputerScreenAction(action)
}

func writeComputerScreenOutput(cmd *cobra.Command, value any, jsonOutput bool) error {
	var screenshot *api.ComputerScreenshot
	var cursor *api.ComputerScreenPoint
	switch result := value.(type) {
	case *api.ComputerScreenshot:
		copy := *result
		screenshot, cursor, value = &copy, copy.Cursor, &copy
	case *api.ComputerScreenActionResult:
		copy := *result
		cursor = copy.Cursor
		if copy.Screenshot != nil {
			image := *copy.Screenshot
			copy.Screenshot, screenshot = &image, &image
		}
		value = &copy
	}
	if screenshot != nil {
		data, err := screenshot.DecodePNG()
		if err != nil {
			return err
		}
		out, _ := cmd.Flags().GetString("out")
		if out != "" {
			if err := os.WriteFile(out, data, 0600); err != nil {
				reason := err
				var pathErr *fs.PathError
				if errors.As(err, &pathErr) {
					reason = pathErr.Err
				}
				return fmt.Errorf("--out %s: %w (a local file error; the computer call succeeded)", computerPrintable(out), reason)
			}
			if !jsonOutput {
				fmt.Fprintf(cmd.ErrOrStderr(), "Saved %s (%dx%d)\n", computerPrintable(out), screenshot.Width, screenshot.Height)
			}
		} else if !jsonOutput {
			fmt.Fprintf(cmd.ErrOrStderr(), "Screenshot %dx%d; use --out to save the PNG\n", screenshot.Width, screenshot.Height)
		}
		screenshot.PNG = api.EncodeComputerBytes(data)
	}
	if jsonOutput {
		return writeComputerJSON(cmd.OutOrStdout(), value, api.ComputerScreenMaxResponseJSON)
	}
	if result, ok := value.(*api.ComputerScreenActionResult); ok {
		if result.Point != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Clicked the target at (%d, %d)\n", result.Point.X, result.Point.Y)
		}
		if result.AX != nil {
			verdict := "Accessibility tree: " + result.AX.Status
			if result.AX.Reason == "pointer" {
				verdict += " (no AXPress, so it was clicked at its centre)"
			} else if result.AX.Reason != "" {
				verdict += " (" + result.AX.Reason + ")"
			}
			fmt.Fprintln(cmd.OutOrStdout(), verdict)
		}
	}
	if cursor != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Cursor (%d, %d)\n", cursor.X, cursor.Y)
	} else {
		fmt.Fprintln(cmd.ErrOrStderr(), "Cursor unknown")
	}
	return nil
}
