---
name: ios-simulator-from-linux
description: Use when you need to run, see or test an iOS app in an iOS simulator from Linux, a container, CI or any machine without a Mac or Xcode. Revyl runs the simulator in the cloud and streams a live viewer.
---

# iOS simulator from Linux

Run an iOS app in a real iOS simulator without a Mac: Revyl runs the simulator
in the cloud and the `revyl` CLI drives it from Linux, a container or CI.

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
revyl dev --platform ios --detach --json
```

`revyl dev` prints a `viewer_url`: give it to your user so they can watch the
device, then drive and check the app with `revyl device screenshot` and
`revyl device tap --target "<element>"`. Stop the device with
`revyl dev stop <context> --json` when you are done.
