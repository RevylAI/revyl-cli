---
name: cloud-android-emulator
description: Use when you need a cloud Android emulator to install, run, see or test an Android app, without a local emulator, Android Studio or KVM. Revyl runs the emulator in the cloud and streams a live viewer.
---

# Cloud Android emulator

Run an Android app in a cloud Android emulator: no local emulator, Android
Studio or KVM needed. The `revyl` CLI starts it, installs the app and drives it.

## Install and sign in

1. Install the CLI if `revyl` is missing:
   `curl -fsSL https://revyl.com/install.sh | sh && export PATH="$HOME/.revyl/bin:$PATH"`.
2. Run `revyl auth status --json`. When `authenticated` is false, run the
   `next_step.command` it prints (`revyl auth login` on a CLI that prints
   none). A person must approve the sign-in in a browser, and an agent cannot
   approve it or create an account: post the approval link to your user as a
   clickable link and wait for them. A person can instead create a personal
   API key in Settings > API Keys and set it as `REVYL_API_KEY`.

## Then follow the dev loop

This skill is a job-named entry to Revyl's dev loop and adds no rules of its
own. Read the full guide with `revyl skill show dev-loop` and follow it, or
install every Revyl guide with `revyl skill install`. The usual path, from the
app directory:

```bash
revyl init --detect
revyl dev --platform android --detach --json
```

`revyl dev` prints a `viewer_url`: give it to your user so they can watch the
device, then drive and check the app with `revyl device screenshot` and
`revyl device tap --target "<element>"`. Stop the device with
`revyl dev stop <context> --json` when you are done.

To set or read app state on the running emulator, such as sending the app a broadcast, run
`revyl device shell -s <session-id> -- <command>` after reading
`revyl skill show dev-loop --reference device-shell` (or
`revyl device shell --help` on a CLI without that reference). Revyl test and
workflow runs can't use it.
