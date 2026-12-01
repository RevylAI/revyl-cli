---
name: revyl-device-loop
description: Check mobile app work on a Revyl cloud iOS or Android device from Amp - start a device with an app, look at its screen, act on it, check the result after each edit, and stop it. Use when the user asks to run, preview, test, or verify an app on a device, or before calling a mobile change done.
builtin-tools:
  - revyl_start_device
  - revyl_screenshot
  - revyl_device_instruction
  - revyl_device_validation
  - revyl_tap
  - revyl_type
  - revyl_swipe
  - revyl_stop_devices
---

# Revyl device loop in Amp

These tools drive Revyl cloud devices through Revyl's hosted MCP server, which
the user connects once in Amp with Revyl's OAuth sign-in. Every tool returns
the device screen as an image: look at it before you describe it or act on it.

## Start only when asked

A device uses the organization's device time until it stops. Start one only
when the user asks for a device, or after they say yes to your offer to check
a mobile change on one.

1. Find the app with Revyl's `list_apps` tool. If several apps match, ask
   which one; never guess an ID.
2. Call `revyl_start_device` with `platform` (`ios` or `android`) and
   `app_id`, or a `build_id` or `branch` for a specific build. It waits for
   the device to boot, which can take a couple of minutes on Android, and
   returns the first screen. Start one device per platform; never start
   another to retry a slow one.
3. Tell the user the thread now has a **Watch live** button for each device
   and a **Stop devices** button.

If the start is refused for billing, stop and pass on what the message says.
If it queues, tell the user and wait; do not start another.

## Act and check

- `revyl_device_instruction` does one step in plain language ("tap Sign
  in", "add the first item to the cart") and returns Revyl's verdict and the
  screen. Prefer it: it finds the element itself.
- `revyl_device_validation` checks the screen against a plain-language
  statement and returns pass or fail with a reason.
- `revyl_tap`, `revyl_type` and `revyl_swipe` act at an exact point,
  given in the pixels of that session's latest screenshot. They call Revyl's
  API with an API key, so the first use may ask the user for one. Use them
  when an instruction cannot name the element, and never type secrets.
- `revyl_screenshot` shows the current screen without acting.

With several devices live, pass `session_id` to each call.

## After you edit code

While a device is live, each successful `edit_file`, `create_file` or
`apply_patch` result may carry a fresh screenshot link from the device.
Open it with `view_media` before you claim the change works. A release build
does not change until it is rebuilt and reinstalled; a development build with
hot reload shows JS changes within seconds.

## Finish

Stop every device you started with `revyl_stop_devices` when the check is
done, unless the user wants to keep using it. When you ship, put the before and
after screenshots the thread captured in the pull request description.
