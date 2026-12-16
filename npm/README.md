# @revyl/cli

The [Revyl](https://revyl.com) CLI: cloud iOS simulators, Android emulators, web browsers and Macs for coding agents and developers. Run, test and verify mobile apps from Claude Code, Codex, Cursor, CI or your terminal, with no local Xcode, simulator or emulator.

```sh
npm install --global @revyl/cli
revyl --help
```

Or run it without installing:

```sh
npx @revyl/cli --help
```

`npx revyl` runs the same CLI, and [`@revyl/mcp`](https://www.npmjs.com/package/@revyl/mcp) is its MCP server for agents.

npm installs the prebuilt binary for your platform from an optional dependency such as `@revyl/cli-linux-x64`, so no install script runs and nothing is downloaded after install. Supported platforms are macOS, Linux and Windows on x64 and arm64. Installing with `--omit=optional` leaves out the binary.

Documentation: https://docs.revyl.com. Source and other install methods: https://github.com/RevylAI/revyl-cli.
