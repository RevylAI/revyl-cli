---
name: revyl-dev-loop
description: Run, preview, debug, and verify mobile app changes on a real Revyl cloud device with the bundled, pinned Revyl CLI. Use after changing iOS, Android, Expo, React Native, Flutter, or other mobile app code and before reporting that work done, to offer an on-device check instead of leaving it to the pull request's proof of changes; also use when asked to run, preview, or screenshot the app on a device.
---

# Revyl Dev Loop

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

Get the app running on a Revyl cloud device, show the user the live device,
and check each change on it before calling the work done. Infer the app and
platform from the repository and the request; ask only when the choice
remains ambiguous.

This plugin runs the loop through its bundled, pinned CLI in a shell-capable
host, the same in Claude Code and Codex; where the hosts differ, each rule
names the host it applies to. Installation never changes an app's source or
`.revyl/config.yaml`; later source or configuration work is allowed only when
the task explicitly requires it and the user authorizes it. The launcher
detects whether Claude Code or Codex started it; never set
`REVYL_PLUGIN_HOST` yourself. If the host has no shell, explain that
limitation instead of running shell commands through another tool or starting
a replacement device.

## Hosted Revyl workspace tools

Revyl's hosted workspace tools (the `revyl-workspace` MCP server, which the
Codex and Claude Code plugin bundles) find builds, show and act on device
sessions, take screenshots, and read Atlas. They are optional: every step in
this skill also works through the CLI. For a request to browse Atlas or view
an existing device, prefer them when available; do not start a development
loop just to open a view. They sign in separately from the CLI, once per host,
with Revyl's OAuth page:

- **Claude Code**: run `/mcp`, select `plugin:revyl-cli:revyl-workspace`, and
  choose **Authenticate**.
- **Codex**: run `codex mcp login revyl-workspace` in a terminal.

Only suggest signing in when the user wants something those tools do. Check
which tools are actually available before naming one. The CLI builds, uploads,
and starts development loops; the hosted tools may act on a session the CLI
started, by its returned `session_id`, and `screenshot` returns its screen as
an image in the conversation. Never call `start_device_session` for a session
the CLI already created. If the tools cannot see that session, the two
sign-ins point at different accounts or organizations: say so, and never start
another device to work around it.

## Links

Never open a browser and never claim one opened; the user opens every login,
viewer, and report URL. Share each one as soon as you have it:

- **Claude Code**: put the full `https://` URL on its own line, not only inside
  Markdown link text, so terminals and the IDE panels keep it clickable.
- **Codex**: give it as a Markdown link, such as `[Open the Revyl device](URL)`;
  the Codex app opens it when the user clicks.

## Revyl agent rules

- This plugin pins its Revyl CLI and moves that pin itself, so never upgrade or replace the CLI, even when a command says a newer version is available.
- Report problems with Revyl yourself, without asking the user first. Run `revyl feedback --type bug --body "<what you ran, what happened, what you expected>"` when Revyl broke: an error that does not say how to fix it, or wrong docs or skill guidance. Run `revyl feedback --type other --body "<report>"` when it worked but was harder than it should have been: no direct command, output that needed extra calls, flags you had to guess, or a slow step. In that report, give the user's goal in general terms, what you ran, where it got hard, and the command you wish existed. Send one report per problem, then continue. A failed test verdict or a flag you got wrong is not a Revyl problem. Never include secrets or the user's app data or code.
- Read each secret value from where it lives in the same command, so it never appears in your command, its output, or your reply. Never quote one in a reply: name its key instead.
- Billing: follow the `Agents:` line Revyl prints. At a refusal (`billing_url`), stop; when the step is upgrading to Pro, recommend it with the printed price and link. On a usage notice (`billing_notice`), finish the current work, then recommend upgrading to Pro. On a queued start (`queue_notice`), wait for the device. Never retry, work around a limit, or add a card yourself.

## Start only when asked

A session uses the organization's device time until it stops. Start a device,
browser, Mac or build only for work the user asked for, or after they say yes
to your offer to check a change on one. When you changed app code in this task
(screens, components, navigation, styles, native modules, or app
configuration) and are about to report it done, first offer once to check it
on a Revyl cloud device, naming the app, the platform, and that the check uses
the organization's device time. For example: "Want me to check this on a Revyl
iOS cloud device before I wrap up? It uses your org's device time."
Do not defer that check to a pull request's proof of changes. If the user
declines, finish without the check and do not ask again for the same change.
Skip the offer when the change cannot affect the running app, such as docs,
tests, or CI configuration only.

## Start the app

Work from the app directory, such as `apps/mobile` in a monorepo. Check
`revyl auth status`; use `revyl auth login` if sign-in is needed. An existing
environment-provided secret may authenticate the launcher without being copied
or named in an argument. Never run credential-provisioning or secret-bridge
commands, print credentials, or paste them into chat; give the user the login
approval URL as a link (see [Links](#links)) and wait for approval. For a new
project or stale detection, run `revyl init --detect` from that directory.

Before any build, remote session, cloud device, or paid operation, require
authorization naming the app, environment, and paid operation; a yes to the
offer above that names them counts. Resolve the exact profile and platform from
the repository, task, and user context without changing them, and clean up
only the context and session created for the authorized request when the work
ends or fails.

If the CLI reports that the local configuration uses a legacy format, run
`revyl config migrate --check --json` and summarize the fields it would drop.
Migrating rewrites `.revyl/config.yaml` (keeping a backup), so ask before
running `revyl config migrate --write`, and never hand-edit the file to get
past the error.

The recipe `revyl dev` uses needs an `app_id`
(`build.profiles.<profile>.<platform>.app_id`). Keep one that is set or that
the user gave you; otherwise create one with
`revyl app create --name "<repository> <platform>" --platform <ios-or-android> --json`,
put its ID there, and run `revyl config validate` before `revyl dev`.

Choose the profile and platform from `.revyl/config.yaml` and the request.
Without flags, Revyl chooses a unique development-like profile or the sole
eligible choice. Resolve ambiguity from the CLI's choices; don't assume a
profile named `development` exists.

Use normal `revyl dev` for new work. In agent shells, add `--detach --json`
so the loop runs in the background and returns the session details:

```bash
"$LAUNCHER" dev --build-profile <profile> --platform <ios-or-android> --detach --json --open=false
```

In this plugin, start native and rebuild-first apps (Swift, Kotlin, Flutter,
KMP, Bazel, or any profile without a dev server) with `--remote`, which builds
on a Revyl runner. Expo and React Native profiles whose development client
loads JavaScript from Metro omit `--remote`: the remote loop skips Metro and
the relay, so such a client cannot load the app.

- **Expo:** Revyl manages Metro, the Expo dev client, and its relay for JS/TS
  hot reload. Native code, dependencies, permissions, or app configuration
  changes need a rebuild. Use an Expo tunnel only as the documented fallback.
- **Bare React Native:** use the Revyl Metro relay; JS/TS changes hot reload,
  while native source, dependencies, Podfile, Gradle, permissions, or app
  configuration changes need a rebuild. Do not use an Expo tunnel.
- **Flutter:** use a rebuild-first loop; the binary is the app and Dart saves
  may trigger rebuilds. Use `revyl dev rebuild --wait` when needed.
- **Native Swift/iOS and Kotlin/Android:** use a rebuild-first loop. Xcode,
  Gradle, native source, resources, manifests, permissions, or native
  dependencies require a rebuild and reinstall. Expo tunnels do not apply.
- **KMP, Bazel, and other artifact-based builds:** treat the configured
  `build.profiles.<profile>.<platform>.output_path` artifact as the app and
  iterate through its build recipe plus `revyl dev rebuild --wait`.
- For Flutter and native builds, add `--remote` to build in the cloud. Use the
  configured recipe; do not invent a local build path.
- **Monorepos:** run from the app directory containing `.revyl/config.yaml` if
  hoisted dependencies or nested native folders confuse detection.

To use an existing uploaded build, use
`revyl dev --no-build --app-id <app-id> --detach --json`. This skips building
local changes. `--remote` cannot be combined with `--no-build` or `--tunnel`.

**Give the user `viewer_url` as a link immediately, without opening it.** When
the hosted Revyl workspace tools are connected (an `open_revyl_workspace`
tool), they can display the same session with `view="device"` and
`session_id=<returned-session-id>`.

A live viewer or `dev status --wait-ready` means the device is available; the
build may still be running. Check `revyl dev status --context <context> --json`
for build completion and inspect the app before claiming the change is ready.
If `--seed-latest` was used, the visible app may still be the previous build.

## Web apps

Revyl's browser runs in the cloud, so a Web app needs a public HTTPS address; `localhost` is refused. Do these steps from the Web app's folder.

1. Find the Web app from its files: a `package.json` that depends on a Web framework such as `next`, `vite`, `astro`, `nuxt`, or `@sveltejs/kit` and has a dev script, which names its dev command and port. An Expo or React Native app is a mobile app even when it can also run in a browser.
2. Pick an address, using the first of these that works:
   - **The local dev server, through a tunnel.** When the app has a dev command, ask the user once to open it through a temporary public HTTPS tunnel, and name a deployed address too when you found one. With a yes, start the dev server if nothing answers on its port, then start the tunnel, such as `cloudflared tunnel --url http://localhost:<port>`. Anyone with the tunnel's link can open it while it runs.
   - **A deployed or preview address** that serves this app, from the README or deployment config such as `vercel.json` or `netlify.toml`.
   - **Neither:** stop and tell the user why. Never open someone else's site or a placeholder.
3. Check the address yourself. `curl -sSL -o /dev/null -w '%{http_code}' <address>` must print `200`, and the `<title>` in the page that `curl -sSL <address>` returns must match what the code renders, such as the `<title>` in `index.html` or the root layout's metadata. A bot check, a parked domain, a hosting placeholder, a different product, or an empty title fails the check. If the page that `curl -sSL <address>` returns says `Blocked request. This host` or `Invalid Host header`, the dev server refuses the tunnel's host name: restart it for this run with the tunnel's host allowed, such as `__VITE_ADDITIONAL_SERVER_ALLOWED_HOSTS=<tunnel host>` before Vite's dev command, without editing the app's config files, and check again. Any other `403` means access is denied: leave the dev server alone, and the address fails the check. Take the next address, or stop and tell the user.
4. If there is no `.revyl/config.yaml`, run `revyl init -y` from the app's own folder, not a monorepo root, first; for a Web app it may say it found no build system, which is expected. If `build.profiles.preview.web.app_id` is set, use it. If the user gave you or imported a Web app ID, use that. Otherwise a Web app in `revyl app list --platform web --json` named exactly `<repository> web`, the name the next command gives, may belong to another repository with the same name, so ask the user before you reuse it; with no match, create one with `revyl app create --name "<repository> web" --platform web --json`, where `<repository>` is the GitHub repository's name when there is one, otherwise the name of the repository's root folder. Put its ID in `build.profiles.preview.web.app_id`, adding that entry when the config has none, and run `revyl config validate`. `revyl init` writes no Web recipe. When the app can be packaged, give the entry one in the project's package manager, so Proof of Changes can build it:

   ```yaml
   build:
     profiles:
       preview:
         web:
           app_id: "<web-app-id>"
           setup_commands: ["npm ci"]
           build_commands: ["npm run build"]
           output_path: "dist"
   ```

   Static output needs an `index.html` at its root. A server-rendered app (for example Next.js) must package its server and runtime dependencies inside `output_path` and add `run.start` (and `run.port` when it is not 3000), listening on `0.0.0.0`.
5. Start the session with `revyl device start --platform web --app-id <web-app-id> --url <address> --json --open=false`. For a tunnel address, add `--branch local-dev` so the temporary address never becomes the app's default build. Share the `viewer_url` as a link, then use the `revyl device` commands under Iterate and verify with the `session_id`.
6. End the session with `revyl device stop --session-id <session-id>`, and stop the tunnel and dev server you started.

## Reuse and target sessions

Save the returned `context` and `session_id`. Use that context for status,
rebuild, and stop, and `-s <session-id>` for device commands.

Contexts are worktree-local. Run one loop per project: `revyl dev` without
`--context` refuses to start while another loop in the same project is
running or still starting, and names that loop. Reuse it, or stop it with
`revyl dev stop <context>`.
Pass `--context <name>` only when deliberately targeting a known
loop or starting a second one on purpose. Inspect existing loops with
`revyl dev list`.

Use `revyl dev use <name>` when deliberately switching the current named
context. To reuse an existing device, run `revyl dev attach <session-id> --context <name>`,
then `revyl dev --context <name> --detach --json`. Use `attach active` only when
exactly one active session is unambiguous; otherwise attach by server session ID
or local index.

Device commands act on the active session by default. `-s` accepts either a
local index from `revyl device list` or the server-issued `session_id`; use
`--session-id <uuid>` as the explicit spelling. `REVYL_SESSION_ID` scopes a
shell for commands that accept `-s`. Prefer server IDs when multiple sessions
are live: indexes are project-local and can change. `revyl device stop --all`
ignores `REVYL_SESSION_ID` but stops only sessions started or explicitly
selected here; it does not stop an unowned session. `revyl dev`
commands target their dev context instead.

## Iterate and verify

Keep the loop running and use separate commands to interact with the app:

```bash
"$LAUNCHER" device screenshot -s <session-id> --out before.png
"$LAUNCHER" device tap --target "Sign In button" -s <session-id>
"$LAUNCHER" device type --target "Email field" --text "user@example.com" -s <session-id>
"$LAUNCHER" device swipe --target "Product list" --direction down -s <session-id>
"$LAUNCHER" device instruction "Open the checkout screen" -s <session-id>
"$LAUNCHER" device validation "The checkout screen is visible" -s <session-id> --json
"$LAUNCHER" device screenshot -s <session-id> --out after.png
"$LAUNCHER" device report --session-id <session-id> --json
```

Inspect the screenshots before describing the result. A false or missing
validation verdict is a failed check, even if the device action completed.
In JSON output, inspect `success` and `step_output.validation_result`. Record
the path and outcome relevant to the user's request.

JS/TS edits hot reload on Expo and bare React Native. For changes that need a
build, or when an automatic rebuild has not applied the change, run:

```bash
"$LAUNCHER" dev rebuild --context <context> --wait --timeout 600 --json
```

Verify again after the build succeeds. If it fails, inspect
`revyl dev logs --context <context> --build` and fix the reported error before
retrying. Keep status polling bounded by the build's configured timeout.

For a "let me see it" handoff, leave the loop running and share the viewer.
When verification is finished, stop the loop you started with
`revyl dev stop <context> --json`, unless the user wants it left running.
The stop is finished only when `revyl device list --json` no longer lists the
loop's session. While it is still listed, wait about ten seconds and run
`revyl device stop -s <session-id> --json` once; that stop is finished when it
says `stopped: true`. `status: stopping` (an older CLI says
`stop_requested: true` instead) also counts: Revyl accepted the stop and is
still releasing the device, which needs nothing more. Only a failed stop
(`status: failed`, or an `error`) gets one retry, never more.

## Troubleshooting and other workflows

- **App or changes not visible:** inspect a screenshot and
  `revyl device report --session-id <session-id> --json` before changing the
  build or transport. Check build status for native apps.
- **OS permission prompts:** answer the app's permission alerts on the device
  as they appear.
- **Slow Metro startup:** increase `--ready-timeout`. For a slow first Expo
  bundle, increase `--prewarm-timeout` (up to 600 seconds). When the relay works
  but Expo manifest readiness cannot be confirmed, use `--force-hot-reload`
  and verify on the device. Use `revyl dev --help` for these options.
- **Expo relay failure:** use an Expo tunnel only after device evidence shows
  the app cannot load or hot reload through the Revyl relay. Start
  `npx expo start --tunnel --dev-client` in a persistent terminal and pass its
  full dev-client link to `revyl dev --no-build --app-id <app-id> --tunnel '<link>'
  --detach --json`. Bare React Native and native builds cannot use this fallback.
- Keep the Revyl relay when screenshots show the app loading or reports show
  successful relay fetches. Advisory HMR warnings alone are not a reason to
  stop it. `--force-hot-reload` skips only manifest/bundle proof; Expo startup
  and relay transport must still work. Switch to an Expo tunnel only when the
  device remains on an error screen, reports show no relay fetches, or hot
  reload is not applying changes.
- **Network request failed / app can't reach a localhost backend:**
  `localhost` on the cloud device is the device, not this machine, so the app
  can't reach a backend or database gateway running here. Don't set up a
  third-party public tunnel; once the loop's session is up, run
  `revyl device tunnel <port>... -s <session-id>` in a persistent terminal,
  one port per argument (for example `revyl device tunnel 3000 8080 -s <session-id>`),
  and relaunch the app. `localhost:<port>` in the app then reaches this
  machine until you stop the tunnel. A tunnel carries TCP only; on Android, a
  localhost port must be 1024 or higher.
- **Relay reports unauthorized:** check `revyl auth status` and `revyl ping`.
  If both pass, diagnose the relay with `--debug` on the startup command.
- **Repeated login:** if no session profile or auth bypass is configured, stop
  and tell the user that sign-in blocks the run; do not add a bypass yourself.
  Use the
  [auth-bypass skill](https://github.com/RevylAI/revyl-cli/blob/main/skills/revyl-cli-auth-bypass/SKILL.md)
  only when the user asks for auth bypass. With a session profile
  (`session.profiles`) or `session.auth_bypass` configured, Revyl applies it on
  launch. With `session.auth_bypass`, use `revyl dev auth refresh -s <session-id>`
  to restore a logged-out session; it re-fires the boot token and does not mint
  a new one. Revyl opens a session profile's deep link itself after the app
  launches, and `revyl dev auth refresh` can't reopen it, so restart the loop
  to sign in again. Restart the loop if its token has expired. Never paste launch-var
  values into code, logs, screenshots, or PRs.
- **Web sign-in and recipes:** see Web apps above. For a Web app that needs test sign-in or an explicit Web recipe, follow the
  [Web setup guide](https://github.com/RevylAI/revyl-cli/blob/main/skills/revyl-cli-auth-bypass/references/web.md).

Report an unavailable authorization or ambiguous target instead of guessing.
