---
name: revyl-cloud-agent
description: Revyl conventions for Cursor Cloud/background agents on Revyl cloud iOS simulators, Android emulators and Web browsers - CLI install, sign-in, remote builds, artifact evidence, session cleanup, and PR flow.
---

# Revyl Cloud Agent Skill

Use this skill whenever you are running as a Cursor Cloud/background agent (headless Linux VM) and working with Revyl. Revyl's cloud devices include iOS simulators and Android emulators, and the same `revyl dev` and `revyl device` commands drive both. Drive devices with the CLI. Do not use the plugin's `revyl-workspace` MCP tools here: they need an interactive sign-in and draw views a headless VM cannot show.

For Web projects, first read [manual Web setup](../revyl-cli-auth-bypass/references/web.md)
and use its explicit recipe/preview-URL flow instead of the mobile dev loop, together with the Web apps section of the `revyl-cli-dev-loop` skill.

## Environment Ground Rules (non-negotiable)

- The VM is headless and non-interactive. Never start the `revyl dev` TUI.
- Before the first `revyl` command, prepend the user PATH directories the
  plugin publishes the CLI onto (`~/.revyl/bin`, then `~/.local/bin` if that
  path already holds a different CLI):

```bash
export PATH="$HOME/.revyl/bin:$HOME/.local/bin:$PATH"
```

The plugin cache is not on PATH. Do not invoke `${CURSOR_PLUGIN_ROOT}` or the
cached binary as the shell command.

- If a real `REVYL_API_KEY` is in the environment, run `revyl auth persist-cloud-env` once so the key never reaches argv. Never print the key.
- If that command reports no key, run `revyl auth login` and post the printed approval URL as a clickable markdown link plus the short code, then wait. The request expires after 10 minutes; run it again if it does. Optional `REVYL_API_KEY` as a Runtime Secret is the unattended path, not the only path. Never request or accept the key in chat.
- **The VM has no Xcode and usually no Android SDK.** Native iOS and Android dev loops use `revyl dev --remote`; build Android locally only when the VM demonstrably has the SDK.

## Session Lifecycle (devices cost money and outlive the VM)

- Cloud device sessions do not die when the VM exits. `revyl dev stop` is mandatory before completion. Then confirm with `revyl device list --json` that the session is gone; while it is still listed, wait about ten seconds and run `revyl device stop -s <session-id> --json` once, which is finished when it says `stopped: true`; `status: stopping` (an older CLI says `stop_requested: true`) also counts, since Revyl accepted the stop and is still releasing the device, which needs nothing more. Only a failed stop (`status: failed`, or an `error`) gets one retry, never more.
- At the start of a run, use `revyl dev list` to check for a suitable existing session. Do not stack new devices on stale ones.

## Bounded Monitoring (never hang the shell)

- Use `revyl dev status` for independent status snapshots.
- After native changes, call `revyl dev rebuild`, continue independent work, then `revyl dev rebuild --wait` with a finite timeout.

## Artifacts and Evidence

- Post `viewer_url` as a clickable markdown link as soon as `revyl dev --detach --json` returns.
- Use `revyl device screenshot` and `revyl device validation` as evidence.
- Never claim the Cloud VM opened a browser or the user's local Cursor Desktop.

## Auth Bypass and Secrets

- Selected launch configurations apply automatically to fresh raw device, dev, test, and workflow runs. Do not fetch their payloads or repeat them explicitly.
- If the app shows a logged-out state mid-session but the boot token is still valid, run `revyl dev auth refresh --json`. If the token itself expired, `revyl dev stop` then `revyl dev` so a fresh mint is applied as launch environment.
- Never paste launch-configuration payloads, tokens, or API keys into code, chat, logs, screenshots, or PRs.

## Optional custom MCP

Users who add a personal MCP entry with a literal command such as `revyl` or
`/usr/local/bin/revyl` can install the MCP dev-loop skill by name. Never
`${CURSOR_PLUGIN_ROOT}` or `${env:...}`. The plugin does not start that server.
Do not call MCP tools unless that skill is installed and the tools are
registered.

## Git Hygiene

- Before committing, confirm `.revyl/.gitignore` exists (created by `revyl init`; it keeps dev-session runtime state out of git — only `config.yaml` and `tests/` belong in the repo).
- Never commit artifacts, screenshots, logs, or minted launch-var files.

## PR Flow

- If `gh` is read-only in this environment, use the ManagePullRequest tool instead.
- The PR body carries the evidence: the `viewer_url`, the key inline screenshots, and a one-line summary of what was verified on-device.
