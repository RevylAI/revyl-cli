---
name: revyl-proof-ci
description: Prove a pull request (iOS, Android, or Web) on a Revyl device with the CI-uploaded build whose commit exactly matches its head SHA - find the build, start a device on it, collect evidence, and post or draft the proof comment. Never rebuilds.
---

# Revyl Proof from CI Builds

## Run Revyl through this plugin

This skill is shared with Revyl's other agent packages. In this plugin, run each
Revyl command it shows through the plugin's pinned launcher, never `revyl`
from `PATH` or another installed CLI. Resolve the launcher from this skill's
own directory:

- **Claude Code** substitutes that directory here: `${CLAUDE_SKILL_DIR}`.
- **Codex** lists the path of this `SKILL.md`; use its absolute parent
  directory. If the Claude Code value above isn't an absolute path, use this
  rule instead.

The launcher is `../../scripts/launch-revyl` from that directory on POSIX and
`../../scripts/launch-revyl.cmd` on Windows. Write its resolved absolute path
into each command; the commands below show it as `"$LAUNCHER"`, and a `revyl`
command named in prose means the same command through the launcher. Run each
command from the app directory (the one holding `.revyl/config.yaml`), never
from the plugin's own folder: the CLI reads the current directory's Git branch,
commit, and config, so a command run inside the plugin resolves the wrong build
or project.

Use this skill only for an authorized proof of a pull request whose artifact
was already uploaded by CI (`revyl build upload`), with or without the Revyl
GitHub App. It does not build, upload, or configure an app, and it proves only
with the Revyl CLI. It needs shell access, and behaves the same in Claude Code
and Codex; where the hosts differ, each rule names the host it applies to. Do
not silently switch to a hosted build lookup: its search and pagination
contract may differ from the exact-SHA checks in this skill.

## Authorization and selection

Use `revyl auth login` only when `revyl auth status` says authentication is
needed. An existing environment secret may be used without placing its value
in a command, chat, or artifact. Do not run credential-provisioning or
secret-bridge commands. Never open a browser or claim that one opened; give the user
each login or viewer URL as a link and wait for approval:

- **Claude Code**: put the full `https://` URL on its own line, not only inside
  Markdown link text, so terminals and the IDE panels keep it clickable.
- **Codex**: give it as a Markdown link; the Codex app opens it when the user
  clicks.

Before starting a device or another paid action, require authorization naming
the app, environment, and paid operation; an Automation's prompt that asks for
the proof is that authorization. Resolve the pull request's **full** head SHA
and platform from read-only PR, repository, and user context; ask only when
ambiguous. Do not treat a short SHA, a branch name, or a version label other
than the full head SHA as a match.
Run from the app directory that owns `.revyl/config.yaml`, so its session
settings (`session.profiles`, or `session.auth_bypass` and
`session.before_script`) apply.

If the CLI reports that the local configuration uses a legacy format, run
`revyl config migrate --check --json` and summarize the fields it would drop.
Migrating rewrites `.revyl/config.yaml` (keeping a backup), so ask before
running `revyl config migrate --write`, and never hand-edit the file to get
past the error.

## Proof loop

1. Find a CI-uploaded build whose `metadata.scm_head_sha`,
   `metadata.commit_sha`, `metadata.source_metadata.commit_sha`, or
   `metadata.git.commit` exactly equals the full PR SHA, or whose version
   string is the full PR SHA (CI that passed `--version <sha>`), skipping any
   build whose `metadata.git.dirty` is true. Narrow the list to the pull request's
   head Git branch and read it a page at a time, newest first:

   ```sh
   "$LAUNCHER" build list --app <app-id> --branch <pr-head-branch> --limit 100 --page 1 --json
   ```

   Each page returns `versions` and `has_next`. Read the next page with
   `--page 2` and so on while `has_next` is true and no exact match has
   appeared, for at most five pages. Whenever that search ends without an
   exact match, including after five pages, repeat it without `--branch`,
   which lists every branch, with the same five-page limit: a CI upload can
   record a different branch name than the pull request's, for example `HEAD`
   from a detached checkout. Only if the fifth page of that all-branch search
   still has more, report **proof not run: build lookup incomplete** rather
   than claiming the build is absent. While the named CI upload is pending,
   make at most three retries, ten seconds apart. If no exact match arrives,
   stop and report **proof not run: no CI build of this commit**. Do not
   bypass CLI authentication, rebuild, re-upload, or use an unrelated artifact
   as a fallback.
2. Start a device on the matching build and save its exact session ID:

   ```sh
   "$LAUNCHER" device start --build-version-id <matching-build-id> --json --open=false
   ```

   For a web app, add `--platform web --app-id <web-app-id>`.

   Give the user the viewer URL as a link as soon as it is present. When
   the hosted Revyl workspace tools are connected (an `open_revyl_workspace`
   tool), open the same session with `view="device"` and its returned
   `session_id`. Never start a second device through `start_device_session`.
   If browser access fails, keep the CLI's session and report the
   account-linking problem instead of replacing it.
3. Read the PR diff and exercise only the behavior it changes. Target every
   device command with `-s <session-id>`, save a small set of key screenshots
   locally with descriptive names, and open each one before describing it. A
   false or missing `revyl device validation` verdict is a failed proof.
4. Stop that exact session with `revyl device stop -s <session-id> --json`,
   whatever the result; never use global cleanup. A stop is finished when its
   JSON says `stopped: true`. `status: stopping` (an older CLI says
   `stop_requested: true`) also counts: Revyl accepted the stop and is still
   releasing the device, which needs nothing more. After a failed stop
   (`status: failed`, or an `error`), while `revyl device list --json` still
   lists the session, wait about ten seconds and stop it once more; never
   retry more than once.
5. Get the report with `revyl device report --session-id <session-id> --json`.
   Report success only when a matching device session produced the evidence; a
   missing device session is never a passed proof.

## Proof comment

Head the comment `## Revyl device proof`, with the full SHA, the matching
**build ID**, the **device**, and **pass** or **fail** in bold, and under
`## Evidence` only the evidence actually collected. When an authorized PR-comment
surface is available, use it to add or update that comment; otherwise return
it as a ready-to-post draft.

Sharing the session and publishing screenshots or the report are separate
external actions. Run them only when the user or the Automation's prompt asks
for publication and names its audience; otherwise keep the evidence local and
leave public links out:

```sh
"$LAUNCHER" session share <session-id> --json
"$LAUNCHER" session publish <file> --session <session-id> --json
```

Link `shareable_link` and each `public_url`, with screenshots as
`<img width="220">` thumbnails in a table. Never paste short-lived `video_url`
or `X-Amz-*` links, commit screenshots, or include `REVYL_API_KEY`, launch-var
values, tokens, or signed URLs.
