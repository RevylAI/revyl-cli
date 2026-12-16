# @revyl/mcp

MCP server for cloud iOS simulators, Android emulators, web browsers and Macs, for Claude Code, Codex, Cursor and other coding agents. Your agent can start a device, install and open your app, tap, type, take screenshots and run tests, with no local Xcode, simulator or emulator.

It is a stdio relay to [Revyl](https://revyl.com)'s hosted MCP server: `npx -y @revyl/mcp` runs `revyl mcp serve` from [`@revyl/cli`](https://www.npmjs.com/package/@revyl/cli). The tools are the hosted server's; nothing runs on your machine.

```json
{
  "mcpServers": {
    "revyl": {
      "command": "npx",
      "args": ["-y", "@revyl/mcp"]
    }
  }
}
```

## Sign in

A person approves access in the browser once:

```sh
npx @revyl/cli auth login
```

It prints a link and a code. Open the link, sign in or create an account, and approve the code; the CLI then saves a personal API key that this server uses. In CI or another headless place, set `REVYL_API_KEY` to a personal key a person created ([how](https://docs.revyl.com/authentication#getting-an-api-key)) instead. With no credential, the server answers the MCP handshake with an error that says how to sign in.

If your MCP host can connect to a URL with OAuth, connect it to `https://backend.revyl.ai/api/v1/mcp` directly instead. Setup for each host: https://docs.revyl.com/agents/mcp
