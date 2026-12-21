# Revyl plugin for Antigravity

Run your app on Revyl cloud iOS and Android devices and web browsers, run its
saved tests, read its Atlas map and use Revyl cloud Macs from Antigravity,
through Revyl's hosted MCP server.

The plugin contains one MCP server configuration and one skill. It has no
hooks, rules, agents or sidecars, runs no local commands, and downloads
nothing.

## Install

From the Antigravity CLI:

```bash
agy plugin install https://github.com/RevylAI/revyl-cli/tree/main/plugins/revyl-antigravity
```

The plugin installs enabled. When its server first connects, Antigravity opens
Revyl's sign-in in your browser, where you choose the organization to connect.
If it shows **Sign in required**, open the plugin under **Plugins > Installed**
(or `/plugin` in the CLI) and choose **Sign in**.

## Sign in with an API key instead

Headless runs that can't complete a browser sign-in can add the same server
with a personal Revyl API key instead of installing the plugin:

```bash
agy mcp add --type http -H "Authorization: Bearer $REVYL_API_KEY" revyl https://backend.revyl.ai/api/v1/mcp
```

The plugin itself carries no key, because a plugin that asks for one stays
disabled until the key is entered.

## Network endpoints and credentials

| Endpoint                              | Purpose                                                               |
| ------------------------------------- | --------------------------------------------------------------------- |
| `https://backend.revyl.ai/api/v1/mcp` | Revyl's hosted MCP server, configured in `mcp_config.json` as `revyl` |
| `https://auth.revyl.ai/oauth/2.1`     | OAuth sign-in for that server; Antigravity opens it when it connects  |
| `https://app.revyl.ai`                | The Atlas and live session pages the tools link to                    |

Device sessions use your organization's device time, so the skill starts one,
or a test run, only when you ask, and it creates or changes a saved test only
when you ask.

## What you can ask

- Open an app's Atlas map, or search and compare it between builds.
- Start a cloud iOS or Android device, or a web browser, on a build, act on it
  in plain language, check what's on screen, and stop it.
- List, run and read saved tests and workflows, or create and change a test.
- Follow or start a build from the app's linked GitHub repository.
- Start and drive a Revyl cloud Mac.

Every tool that opens Atlas or a live session also returns a link that opens
it in your browser, which is how the Antigravity CLI shows them.

## Privacy

The plugin stores nothing and sends nothing outside the endpoints above.
Requests reach Revyl's server with your sign-in token, and Revyl handles your
apps, device sessions and screenshots under its privacy policy:
<https://revyl.com/privacy>. Questions go to support@revyl.ai.

For other editors and the Revyl CLI, see
[Revyl's IDE and MCP setup guide](https://docs.revyl.com/agents/mcp).

## Maintainers

`skills/revyl-workspace/SKILL.md` is a copy of
`plugins/revyl-mcp/skills/revyl-workspace/SKILL.md`; that package's Go test
fails when the two differ. Changes merged to staging receive an automatic
patch-version bump in `.antigravity-plugin/plugin.json` before publication.
Check a change with `agy plugin validate --strict .`.

## License

MIT
