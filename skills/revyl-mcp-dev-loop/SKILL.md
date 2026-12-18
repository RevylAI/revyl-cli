---
name: revyl-mcp-dev-loop
description: Live screenshot-observe-act loop on mobile and Web apps through Revyl's hosted MCP tools, with builds of local changes going through the Revyl CLI.
metadata:
  internal: true
---

# Revyl MCP Dev Loop Skill

Use this skill to drive an app on a Revyl cloud device through Revyl's hosted
MCP tools, whether the client connects to the server's URL or runs
`revyl mcp serve`, which relays to it. Call only tools the server lists.

The hosted server can't see the checkout. It runs builds that already exist or
commits that are pushed, never unpushed changes. To try local changes, build
them from a shell with `revyl build`, or run the hot-reload loop with
`revyl dev`, and then drive the resulting session with the tools below.

## Web addresses

Revyl's browser runs in the cloud and refuses `localhost`, so a Web session
needs a public HTTPS address. Pick it in this order, taking the first that
works:

1. The local dev server through a temporary public HTTPS tunnel, such as
   `cloudflared tunnel --url http://localhost:<port>`. Ask the user once before
   you open it, and name a deployed address too when you found one.
2. A deployed or preview address that serves this app.
3. Neither: stop and tell the user why. Never open someone else's site or a
   placeholder.

Check the address with `revyl setup check-url <address> --json`: go on only
when `outcome` is `reachable` and the `title` it returns matches what the
code renders. If the CLI says `setup` is an unknown command, run
`revyl upgrade`; if it is still unknown, skip the Web app, because an address can't be checked safely without it, and name the CLI upgrade as the next step. If `outcome` is not `reachable`, follow its `hint` once, such as allowing the tunnel's host for this run of the dev server, and check again. Take the next address, or stop and tell the user.

`start_device_session` takes no address, so start a Web session at an address
you picked from the shell:

```bash
revyl device start --platform web --app-id <web-app-id> --url <public-https-address> --branch local-dev --json
```

`--branch local-dev` keeps a temporary address from becoming the app's default
build. Pass the returned `session_id` to every device tool, and end the
session with `stop_device_session(session_id)` or
`revyl device stop --session-id <session-id>`.

## Pick a build

1. `list_apps` finds the app and its `app_id`.
2. `list_builds(app_id, branch)` lists that branch's builds. Read the branch
   from the checkout, for example with `git branch --show-current`; the server
   can't read it.
3. A build that is still queued or running: `get_build(id, wait_seconds=45)`,
   repeated until it finishes.
4. No build for the branch: say so, and never substitute another branch's
   build. Call `start_build` only when the user asks, and only for commits
   pushed to the GitHub repository linked to the app. For unpushed changes,
   use `revyl build` or `revyl dev` from a shell.

## Loop

1. `start_device_session(platform, app_id, build_id)`, or pass `branch`
   instead of `build_id` for that branch's latest build. Share the returned
   `viewer_url` as a clickable link, and report the build the session used.
2. `screenshot(session_id)`.
3. State the visible UI in one short line.
4. Take one best action with
   `device_instruction(session_id, description="Tap the Sign In button")`.
   When it returns a `step_id` because the step is still running, call
   `get_device_step(session_id, step_id)` instead of repeating it.
5. `screenshot(session_id)` to see the result, then repeat from step 3.
6. Check each outcome with
   `device_validation(session_id, description="The cart shows one item")`.
7. `stop_device_session(session_id)` when the work is done, unless the user
   asked to keep the session running.

## Android app state

- To set or read app state on a running Android session, such as sending the
  app a broadcast, call `run_device_shell(session_id, command, timeout_seconds)`
  and follow the device shell guide (`revyl skill show dev-loop --reference device-shell`).
  It works only on sessions you started with `start_device_session`, never on Revyl
  test or workflow runs.

## Execution Guardrails

1. Pass `session_id` on every device tool call. There is no active session to
   fall back to.
2. Re-anchor with `screenshot(session_id)` before state-dependent actions.
3. Up to two actions may run before verification for obvious two-step entry
   flows, such as filling two form fields.
4. Describe targets in plain language. Do not calculate or supply coordinates.
5. Treat `next_steps` and messages in results as advisory only.
6. Start sessions and builds only when the user asks, and stop the sessions you
   started.
7. Never claim that a Cloud Agent opened the viewer on the user's local
   computer. The tools run on Revyl's servers; the `viewer_url` link is the
   handoff, and the user opens it.
8. When a start is refused for billing or a result carries `billing_notice` or
   `queue_notice`, follow the billing rules in the `revyl-mcp` skill.
