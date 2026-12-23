---
name: revyl-device-loop
description: Check app work on a Revyl cloud iOS or Android device or web browser, or work on a cloud Mac, from a bb thread - start a session, look at its screen, act on it, check the result after each edit, and stop it. Use when the user asks to run, preview, test, or verify an app on a device or in a browser, asks for a Mac, or before calling a mobile or web change done.
---

# Revyl device loop in bb

Get the app running on a Revyl cloud device, show the user the live device,
and check each change on it before calling the work done. The `revyl_*` tools drive
Revyl cloud devices through Revyl's hosted MCP server, with the Revyl account
bb signed in to. Every device tool returns the screen as an image: look at it
before you describe it or act on it. The thread's **Revyl device** tab shows
each device live beside the conversation.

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

1. Find the app with `revyl_call` and Revyl's `list_apps` tool. If several apps match, ask which one;
   never guess an ID or put a URL in an ID field.
2. A session installs the app's default build unless you name one. For a
   branch or pull request, pass its `branch`, or an exact `build_id` from
   `list_builds` (through `revyl_call`). Read the branch from the checkout, for example with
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
start another to retry a slow one. Tell the user the session is in
the thread's **Revyl device** tab, where they can watch it live or stop it.

If a tool says bb is not signed in to Revyl, pass on what it says (the sign-in
page, or setting a Revyl API key in Settings → Revyl) and wait for the user; do
not retry until they say they did. If Revyl refuses the API key, tell the user
the reason it gives; never ask for the key itself.

If the start is refused for billing, stop and pass on what the message says.
If it queues, tell the user and wait; do not start another.

## Macs

`platform: macos` starts a cloud Mac with no app. Pass `persistent: true`
(and a `name`) when the user wants to keep its disk, or `from_snapshot` to
start a new persistent Mac from a snapshot. A stopped persistent Mac starts
again from its saved disk with `computer_id` or `computer_name`; find them
with `revyl_call` on `list_persistent_computers`. Each start is a cold boot. Computers
must be enabled for the organization; if the result says they are not, pass
that on rather than retrying.

Drive a Mac with `revyl_computer_action`, one action at a time: `click` a `target`
described in plain words or a point, `type` text, press `keys` such as
`cmd+space`, `scroll`, `move` or `drag`. `revyl_device_instruction`,
`revyl_device_validation` and `revyl_device_action` don't work on a Mac. Look at the screen each action
returns before the next one, and never repeat an action that may already
have happened. Delete a persistent Mac with
`revyl_call` on `delete_persistent_computer` only when the user asks, and avoid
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
- `revyl_device_action` does up to 10 exact actions in order (tap or type
  into a `target` named in plain words, swipe, back, open a URL, launch the
  app) and returns the screen. Use it when you know exactly what to press; use
  `revyl_device_instruction` for a goal.
- `revyl_screenshot` shows the current screen without acting. Take one before a
  state-dependent action, and look at it before you describe the screen.

Describe targets in plain language rather than calculating coordinates. Up to
two actions may run before checking for an obvious two-step entry, such as
filling two form fields. Never type secrets through an instruction.

`revyl_tools` lists the rest of Revyl's hosted tools (apps, builds, tests,
runs, Atlas, persistent Macs and snapshots) and `revyl_call` calls one by
name. Starting, screenshots, steps, actions and stopping always go through
their own `revyl_*` tools so the device tab can follow them.

## After you edit code

A release build does not change until it is rebuilt and reinstalled; a
development build with hot reload shows JS changes within seconds. After an
edit, call `revyl_screenshot` or `revyl_device_validation` and look at the result before
you claim the change works. When the Revyl CLI is installed,
`revyl-cli-dev-loop` covers rebuilding and hot reload with `revyl dev`.

## Finish

Stop every session you started with `revyl_stop_device` when the check is
done, unless the user wants to keep using it. A persistent Mac keeps its disk
when it stops. Archiving or deleting the thread stops its devices too.
