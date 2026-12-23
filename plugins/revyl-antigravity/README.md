# Revyl plugin for Antigravity

Run your app on Revyl cloud iOS and Android devices, web browsers and macOS computers, run its saved tests, and read Revyl Atlas, your team's shared record of how your app behaves, through Revyl's hosted MCP server. Sign in with your Revyl account on first connection; no API key or local install needed.

The plugin contains one MCP server configuration and one skill. It has no
hooks, runs no local commands, and downloads nothing.

## Install

From the Antigravity CLI:

```bash
agy plugin install https://github.com/RevylAI/revyl-cli/tree/main/plugins/revyl-antigravity
```

The plugin installs enabled. If it shows **Sign in required**, open it
under **Plugins > Installed** (or `/plugin` in the CLI) and choose
**Sign in**. Headless runs that can't complete a browser sign-in can add
the server with a personal Revyl API key instead:

```bash
agy mcp add --type http -H "Authorization: Bearer $REVYL_API_KEY" revyl https://backend.revyl.ai/api/v1/mcp
```

## What you can ask

- **Live sessions:** start, watch, screenshot and stop cloud iOS and Android
  devices, browsers on your web apps, and Mac computers, including persistent
  Macs that keep their disk and snapshots of them.
- **Act and check:** carry out plain-language steps and checks on a session,
  or exact taps, typing and swipes; read the screen's UI tree, app storage,
  device logs and network requests.
- **Builds:** follow the build a pull request produced, build from your linked
  GitHub repository, or add a build from a file or link.
- **Tests:** list, run and read saved tests and workflows with each run's
  failing step, screenshot and evidence; create or change a test when you ask.
- **Atlas:** answer how the app works from its screens and flows, compare two
  builds, explore an app to fill in its map, and read or reply to feedback
  pinned on its screens.
- **Sharing:** share a run report or an Atlas map when you ask, and make
  Revyl pages and boards, publishing one to your organization only when you
  ask or when everyone in it may see it.

Starting a session, running a test, exploring an app and building use your
organization's device time or build minutes, so the skill does these, and
creates or changes saved tests, only when you ask. Revyl's MCP tool reference
is at <https://docs.revyl.com/reference/mcp-tools>.

Each tool that opens Atlas or a live session returns a link that opens it in
your browser.

## Network endpoints and credentials

- `https://backend.revyl.ai/api/v1/mcp`: Revyl's hosted MCP server, configured in
  `mcp_config.json` as `revyl`.
- `https://auth.revyl.ai/oauth/2.1`: OAuth sign-in for that server, which Antigravity
  opens on first connection so you can choose the organization to connect.
- `https://app.revyl.ai`: the Atlas and device pages the tools link to.

The plugin carries no API key.

## Privacy

The plugin itself stores nothing and sends nothing outside the endpoints
above. Requests reach Revyl's server with your sign-in token, and Revyl handles
your apps, device sessions and screenshots under its privacy policy:
<https://revyl.com/privacy>. Questions go to support@revyl.ai.

For other editors and the Revyl CLI, see
[Revyl's IDE and MCP setup guide](https://docs.revyl.com/agents/mcp).

## License

MIT
