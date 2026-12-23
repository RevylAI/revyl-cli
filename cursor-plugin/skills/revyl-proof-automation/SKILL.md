---
name: revyl-proof-automation
description: Set up a Cursor Automation that proves each pull request on a Revyl cloud device using a CI-uploaded build. Use when creating Cursor proof, BYO-CI device proof, proof of changes without the Revyl GitHub App, or wiring revyl build upload plus a Cursor Automation.
---

# Revyl Proof Automation Setup

Make each pull request get checked on a Revyl device automatically. This skill
writes configuration and CI files in the repository and explains the one-time
steps only the user can take. It starts no device and spends nothing; to prove
one pull request that already has a matching CI build, use
`revyl-proof-ci`.

This plugin sets up [Cursor proof (BYO-CI)](https://docs.revyl.com/integrations/cursor/proof):
CI uploads the build and a Cursor Automation proves it. It cannot create the
Automation in Cursor's UI, and it does not connect the Revyl GitHub App.

## Sign-in and links

If a command needs sign-in, run `revyl auth login` and hand the user its
approval link; wait for approval. Never print or ask for credentials. Post each URL
as a clickable Markdown link. Automations and Cloud Agents set
`REVYL_API_KEY` themselves.

## 1. Add one upload step to the job that already builds the app

Inspect the existing GitHub Actions (or equivalent) workflows. After the job
that already produces a simulator `.app` or an installable `.apk`, add an
upload step to that workflow; do not add a second, unrelated workflow file.

```bash
revyl build upload \
  --file path/to/app.app.zip \
  --app "<your-app-id>" \
  --platform ios \
  --version "${{ github.event.pull_request.head.sha || github.sha }}" \
  --yes \
  --json
```

Use `--platform ios` with a simulator `.app.zip`, or `--platform android` with
an `.apk`, to match the Revyl app. For a web app, there is no file: run
`revyl build upload --platform web --url <preview-url> --app "<web-app-id>" --json`
after the preview deploys. Web uploads take no `--version`: GitHub Actions
supplies the commit, and outside supported CI pass
`--repo <owner>/<repo> --commit <sha>`. Do not guess Android; wait until the
platform is known before writing the upload command. Use the PR head SHA, and
store `REVYL_API_KEY` as a CI secret. Bake the app ID into the command rather
than adding a `REVYL_APP_ID` GitHub variable. GitHub Actions metadata
(`scm_head_sha`, the PR number, and related fields) is stamped automatically.

Hard rules for CI:

- The file is a simulator `.app` / `.app.zip` or an installable `.apk`, not a
  store `.ipa` or Play AAB.
- The upload job **only uploads**. It does not start a device, prove, or
  comment.
- Signing keys, Expo tokens, and store credentials stay in CI; the
  Automation never needs them.
- No Cursor API key belongs in GitHub.

## 2. Emit the Automation checklist

The agent cannot create the Automation. Tell the user to finish at
[cursor.com/automations](https://cursor.com/automations):

1. Paste the contents of [PROMPT.md](PROMPT.md) in this skill directory
   **verbatim** as the Automation instructions. Read that file and show it in a
   copy-ready block. Do not paraphrase.
2. Enable **Comment on pull request** and **shell**. Do not enable Revyl MCP.
   Do not call `start_dev_loop` or `list_builds`.
3. Trigger must be **CI completed** / **Workflow run completed** scoped to the
   upload job. Do not recommend Pull request pushed as the default.
4. Add secret `REVYL_API_KEY` (a Revyl CLI API key from Settings) and
   variable `REVYL_APP_ID`.
5. Surface, do not pretend to fix: paid Cursor plan, and the repo connected in
   Cursor so Comment on pull request works.

The Automation runner must install the CLI itself (the install command in
PROMPT.md). The desktop plugin pin does not apply there.

Do **not** rely on `gh` or the GitHub API for commenting. The native Comment
tool posts as the Automation identity.

| Name | Kind | Where |
| --- | --- | --- |
| `REVYL_API_KEY` | Secret | CI + Cursor Automation |
| `REVYL_APP_ID` | Variable | Automation only |
| Signing / Expo / store credentials | Secret | CI only |

## What the Automation will do

```text
CI builds the app
  → revyl build upload (commit metadata stamped)
  → Cursor Automation starts
  → matches Revyl build for the PR head SHA
  → revyl device start --build-version-id …
  → screenshots / validations
  → revyl report annotations create … (pinned findings, as discovered)
  → session share + publish
  → ## Revyl device proof comment on the PR (findings digest + write-up)
```

If no matching build exists after a brief wait, it comments that proof was not
run and stops. It never rebuilds and never claims proof without a device
session.

## Finish

Show the diff, run `revyl config validate --json`, and list what the user
still has to do outside the repository (connect GitHub, add secrets, create
the Automation, merge).

## Related

- Prove a PR that already has a CI-uploaded build: `revyl-proof-ci`
- Cloud agent hygiene: `revyl-cloud-agent`
- Docs: [Cursor proof (BYO-CI)](https://docs.revyl.com/integrations/cursor/proof)
