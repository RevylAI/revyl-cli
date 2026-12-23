# Revyl for Amp

This Amp plugin lets the agent use Revyl cloud iOS and Android devices, web
browsers and Mac computers through Revyl's hosted MCP server. Every device tool returns the screen as an image
that the model sees and Amp shows in the thread.

## Install

1. Add Revyl's hosted MCP server to the Amp CLI and sign in:

   ```bash
   amp mcp add revyl https://backend.revyl.ai/api/v1/mcp
   amp mcp doctor
   ```

   Sign-in finishes in your browser. Add the server locally like this, not as
   a remote server stored on ampcode.com, because Revyl's sign-in doesn't
   accept Amp's web callback yet. Setup for other hosts is in
   [Revyl's MCP guide](https://docs.revyl.com/agents/mcp).

2. Copy this directory to `~/.config/amp/plugins/revyl-amp/` to use it in
   every project on your machine, or to `.amp/plugins/revyl-amp/` to use it in
   one project. Copy the files; Amp doesn't list a symlinked plugin. In a
   thread that is already running, run `plugins: reload`.

3. Optional: set `REVYL_API_KEY` to an API key from the same Revyl
   organization you signed in to. Only raw taps, typing and swipes need it.
   Without it, the plugin asks for the key the first time, and Amp keeps it
   in memory until the plugin reloads.

## Tools

- `revyl_start_device` starts an iOS or Android device with an app from
  Revyl's `list_apps`, a browser on a Web app, or a Mac, and returns its first
  screen.
- `revyl_screenshot` returns the current screen.
- `revyl_device_instruction` and `revyl_device_validation` act on a device or
  browser or check it from a plain-language step.
- `revyl_computer_action` does one click, typing, key press, scroll, move or
  drag on a Mac.
- `revyl_tap`, `revyl_type` and `revyl_swipe` send raw input at a point
  in the latest screenshot's pixels, scaled to the device's screen, and refuse
  while either size is unknown. They call Revyl's device API with the
  API key rather than the hosted server's `device_action`.
- `revyl_stop_devices` stops the sessions this thread started.

Revyl's own MCP tools, including persistent Macs, builds and tests, stay
available to the agent beside these.

## In the thread

- **Watch iOS live**, **Watch Android live**, **Watch browser live** and
  **Watch Mac live** buttons open each session's live viewer. A **Stop devices** button stops every device the thread
  started.
- Reloading the plugin or quitting Amp stops the devices it started. Closing a
  thread doesn't, so stop them first or the sessions idle out on their own.
- After `edit_file`, `create_file` or `apply_patch` succeeds while a device
  is live, the plugin waits two seconds, takes a screenshot (at most one every
  15 seconds) and adds its link to the edit result so the agent checks the
  screen.
- **Ship** adds a request to verify the change on a Revyl device and put
  before and after screenshots in the pull request, with the links it
  captured.
- The **Revyl: Compare before and after** command shows the first and latest
  screen of each device. Confirming it asks the agent to add them to the pull
  request.

## Skills

- `skills/revyl-device-loop/` tells the agent how to use these tools.
- `skills/revyl-cli-dev-loop/` is the Revyl CLI's dev loop, for when the CLI is
  installed.

Both are generated from `revyl-cli/integrations/skills/` by
`make -C revyl-cli sync-skills`; don't edit them here.

## Tests

`node --test index.test.ts` covers the tools, buttons, hooks and skill copy
with a fake Amp host. `go test ./plugins/revyl-amp` from `revyl-cli/` runs
the same tests with the CLI's suite.
