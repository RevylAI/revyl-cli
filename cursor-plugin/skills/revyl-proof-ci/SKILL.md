---
name: revyl-proof-ci
description: Prove a pull request (iOS, Android, or Web) on a Revyl device with the CI-uploaded build whose commit exactly matches its head SHA - find the build, start a device on it, collect evidence, and post or draft the proof comment. Never rebuilds.
---

# Revyl Proof from CI Builds

Use this skill only for an authorized proof of a pull request whose artifact
was already uploaded by CI (`revyl build upload`), with or without the Revyl
GitHub App. It does not build, upload, or configure an app, and it proves only
with the Revyl CLI. It layers on `revyl-cli-dev-loop` and `revyl-cloud-agent` for
device hygiene; load those in a Cursor Cloud Agent or Automation.

Use it for:

- a Cursor Automation or Cloud Agent tasked with device proof after a CI
  upload;
- a manual "prove this PR" request against a build your own CI uploaded;
- the Revyl GitHub App path with `pr_review.build.kind: ci_upload_to_revyl`
  and `pr_review.proof_of_changes.harness.kind: cursor`.

To create the Automation that runs it (CI upload plus a paste-ready prompt),
use `revyl-proof-automation`. The prompt and triggers also live in
`revyl-cli/examples/cursor-automation/prove-mobile-pr/` and
[Cursor proof](https://docs.revyl.com/integrations/cursor/proof).

## Authorization and selection

Use `revyl auth login` only when `revyl auth status` says authentication is
needed. An existing environment secret may be used without placing its value
in a command, chat, or artifact. Do not run credential-provisioning or
secret-bridge commands.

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
   revyl build list --app <app-id> --branch <pr-head-branch> --limit 100 --page 1 --json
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
   revyl device start --build-version-id <matching-build-id> --json
   ```

   For a web app, add `--platform web --app-id <web-app-id>`.

   Give the user the viewer URL as a link as soon as it is present.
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
`## Evidence` only the evidence actually collected. Post it with Cursor's
native **Comment on pull request** tool, editing an existing
`## Revyl device proof` comment when there is one.

Sharing the session and publishing screenshots or the report are separate
external actions. Run them only when the user or the Automation's prompt asks
for publication and names its audience; otherwise keep the evidence local and
leave public links out:

```sh
revyl session share <session-id> --json
revyl session publish <file> --session <session-id> --json
```

Link `shareable_link` and each `public_url`, with screenshots as
`<img width="220">` thumbnails in a table. Never paste short-lived `video_url`
or `X-Amz-*` links, commit screenshots, or include `REVYL_API_KEY`, launch-var
values, tokens, or signed URLs.

## Related

- Set up the Cursor Automation: `revyl-proof-automation`
- Automation package: `revyl-cli/examples/cursor-automation/prove-mobile-pr/`
- CI upload example: `revyl-cli/examples/ci-github-actions/upload-for-cursor-proof.yml`
- Cloud agent hygiene: `revyl-cloud-agent`
