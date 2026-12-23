---
name: revyl-device-loop
description: Check app work on a Revyl cloud iOS or Android device or web browser, or work on a cloud Mac, from Amp - start a session, look at its screen, act on it, check the result after each edit, and stop it. Use when the user asks to run, preview, test, or verify an app on a device or in a browser, asks for a Mac, or before calling a mobile or web change done.
builtin-tools:
  - revyl_start_device
  - revyl_screenshot
  - revyl_device_instruction
  - revyl_device_validation
  - revyl_computer_action
  - revyl_tap
  - revyl_type
  - revyl_swipe
  - revyl_stop_devices
---

# Revyl device loop in Amp

Get the app running on a Revyl cloud device, show the user the live device,
and check each change on it before calling the work done. The `revyl_*` tools
drive Revyl cloud devices through Revyl's hosted MCP server, which the user
connects once in Amp with Revyl's OAuth sign-in. Every device tool returns the
screen as an image: look at it before you describe it or act on it.

## Start only when asked

A session uses the organization's device time until it stops. Start a device,
browser, Mac or build only for work the user asked for, or after they say yes
to your offer to check a change on one. When you changed app code in this task
(screens, components, navigation, styles, native modules, or app
configuration) and are about to report it done, first offer once to check it
on a Revyl cloud device, naming the app, the platform, and that the check uses
the organization's device time.
Do not defer that check to a pull request's proof of changes. If the user
declines, finish without the check and do not ask again for the same change.
Skip the offer when the change cannot affect the running app, such as docs,
tests, or CI configuration only.

## Pick the app and build

1. Find the app with Revyl's `list_apps` tool. If several apps match, ask which one;
   never guess an ID or put a URL in an ID field.
2. A session installs the app's default build unless you name one. For a
   branch or pull request, pass its `branch`, or an exact `build_id` from
   `list_builds`. Read the branch from the checkout, for example with
   `git branch --show-current`; the server can't read it.
3. A branch with no completed build starts nothing: say so, and never
   substitute another branch's build. Unpushed changes need a build of their
   own: `revyl-cli-dev-loop` builds them and hot reloads with `revyl dev`
   when the Revyl CLI is installed.

## Start a session

Call `revyl_start_device` with an explicit `platform`:

- `ios` or `android` for a cloud device with the app installed: pass `app_id`,
  or a `build_id` or `branch` for a specific build.
- `web` for a cloud browser on a Web app. `app_id` is required and must be a
  Web app's.
- `macos` for a cloud Mac computer, with no app. See Macs below.

It waits for the device to boot, which can take a couple of minutes on
Android, and returns the first screen. Start one session per platform; never
start another to retry a slow one. Tell the user the thread
now has a **Watch live** button for each session and a **Stop devices**
button.

If Revyl's tools are missing, the user connects Revyl's hosted MCP server to
Amp once with `amp mcp add revyl https://backend.revyl.ai/api/v1/mcp`, then
`amp mcp doctor` to sign in.

If the start is refused for billing, stop and pass on what the message says.
If it queues, tell the user and wait; do not start another.

## Macs

`platform: macos` starts a cloud Mac with no app. Pass `persistent: true`
(and a `name`) when the user wants to keep its disk, or `from_snapshot` to
start a new persistent Mac from a snapshot. A stopped persistent Mac starts
again from its saved disk with `computer_id` or `computer_name`; find them
with `list_persistent_computers`. Each start is a cold boot. Computers
must be enabled for the organization; if the result says they are not, pass
that on rather than retrying.

Drive a Mac with `revyl_computer_action`, one action at a time: `click` a `target`
described in plain words or a point, `type` text, press `keys` such as
`cmd+space`, `scroll`, `move` or `drag`. `revyl_device_instruction`,
`revyl_device_validation` don't work on a Mac. Look at the screen each action
returns before the next one, and never repeat an action that may already
have happened. Delete a persistent Mac with
`delete_persistent_computer` only when the user asks, and avoid
purchases, messages, deletions, or other externally visible actions unless
the user asked for that particular one.

## Act and check

With several sessions live, pass `session_id` to each call.

- `revyl_device_instruction` does one step in plain language ("tap Sign in", "add
  the first item to the cart") and returns Revyl's verdict and the screen.
  It finds the element itself.
- `revyl_device_validation` checks the screen against a plain-language
  statement and returns pass or fail with a reason. A false or missing verdict
  is a failed check.
- `revyl_tap`, `revyl_type` and `revyl_swipe` act at an exact point on iOS
  and Android, given in the pixels of that session's latest screenshot. They
  call Revyl's API with an API key, so the first use may ask the user for one.
  Use them when an instruction cannot name the element.
- `revyl_screenshot` shows the current screen without acting. Take one before a
  state-dependent action, and look at it before you describe the screen.

Describe targets in plain language rather than calculating coordinates. Up to
two actions may run before checking for an obvious two-step entry, such as
filling two form fields. Never type secrets through an instruction.

## After you edit code

A release build does not change until it is rebuilt and reinstalled; a
development build with hot reload shows JS changes within seconds. While a
device is live, each successful `edit_file`, `create_file` or `apply_patch`
result may carry a fresh screenshot link from the device. Open it with
`view_media` before you claim the change works. When the Revyl CLI is installed,
`revyl-cli-dev-loop` covers rebuilding and hot reload with `revyl dev`.

## Finish

Stop every session you started with `revyl_stop_devices` when the check is
done, unless the user wants to keep using it. When you ship, put the before
and after screenshots the thread captured in the pull request description.
