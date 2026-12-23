# Revyl for bb

This [bb](https://getbb.app) plugin lets a thread's agent start Revyl cloud iOS
and Android devices, web browsers on a Web app, and Mac computers, see and
drive them, and stop them, through Revyl's hosted MCP server. Every device tool returns the screen as an image the
model sees, and the thread's **Revyl device** tab shows each device beside the
conversation.

## Install

1. Install the plugin into bb from this directory, or from the public
   repository:

   ```bash
   bb plugin install git:https://github.com/RevylAI/revyl-cli.git@main --subdirectory plugins/revyl-bb
   ```

2. Sign in to Revyl, one of two ways:
   - **API key** (remote or headless bb): set a personal Revyl API key as
     **Revyl API key** in **Settings → Revyl**, or run
     `bb plugin config revyl-devices set apiKey "$REVYL_API_KEY"`. Without
     one there, bb uses `REVYL_API_KEY` from its own environment. The key
     wins over the browser sign-in, and `bb revyl-devices status` checks it.
   - **Browser**: choose **Sign in to Revyl** in **Settings → Revyl**, or run
     `bb revyl-devices sign-in` and open the page it prints. It uses Revyl's
     OAuth flow and finishes on a `127.0.0.1` callback, so open it in a
     browser on the machine that runs the bb server.

   Setup for other hosts is in [Revyl's MCP guide](https://docs.revyl.com/agents/mcp).

## Tools

- `revyl_start_device` starts an iOS or Android device with an app from
  Revyl's `list_apps`, a web browser on a Web app, or a Mac, and returns its
  first screen. A Mac started with `persistent` keeps its disk when it stops,
  and `computer_id` or `computer_name` starts it again.
- `revyl_screenshot` returns the current screen.
- `revyl_device_instruction` and `revyl_device_validation` act on a device
  or browser, or check it, from a plain-language step.
- `revyl_device_action` does up to 10 direct actions (tap, type, swipe,
  back, open a URL and more) on a device or browser.
- `revyl_computer_action` clicks, types, presses keys, scrolls or drags on a
  Mac, one action at a time.
- `revyl_stop_device` stops one session, or every session the thread started.
- `revyl_tools` and `revyl_call` reach Revyl's other hosted tools, such as
  apps, builds, tests, Atlas, persistent Macs and snapshots.

## In the thread

- When the agent starts a device, the **Revyl device** tab opens with its
  latest screen, and a composer banner shows which devices are live.
- **Watch here** shows Revyl's live viewer inside the tab, and **Open viewer**
  opens it in the browser. Both use the browser's own Revyl sign-in.
- **Follow** refreshes the screen every few seconds, and **Stop** stops the
  device. A stopped persistent Mac shows **Start again**, which boots it from
  its saved disk.
- Archiving or deleting a thread stops its devices. `bb revyl-devices
  devices` and `bb revyl-devices stop` list and stop a thread's devices from
  the terminal.

## Skills

- `skills/revyl-device-loop/` tells the agent how to use these tools.
- `skills/revyl-cli-dev-loop/` is the Revyl CLI's dev loop, for when the CLI is
  installed.

Both are generated from `revyl-cli/integrations/skills/` by
`make -C revyl-cli sync-skills`; don't edit them here.

## Develop

```bash
npm install
npm run typecheck
bb plugin install . --yes
bb plugin build . && bb plugin reload revyl-devices
```

`node --test server.test.ts` covers both sign-ins, the device tools and the device
tab's RPCs with a fake bb host and a fake Revyl server.
`go test ./plugins/revyl-bb` from `revyl-cli/` runs the same tests with the
CLI's suite. `PLUGIN_OVERVIEW.md` and `bbMarketplace` in `package.json` are
the bb marketplace listing; `bb plugin publish --check` validates them.
