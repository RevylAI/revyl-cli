# Revyl Cloud Devices

Check your app on a cloud iOS simulator, Android emulator or web browser, or
work on a cloud Mac, without leaving the thread. The agent starts a Revyl
session, looks at the screen, works through the flow you describe, verifies
the result, and stops the session when it is done.

## What you get

- Agent tools to start a device, browser or Mac, take a screenshot, do one
  plain-language step ("add the first item to the cart"), check the screen
  against a statement, click and type on a Mac, and stop the session. Every
  tool returns the screen as an image the model sees.
- Persistent Macs that keep their disk between runs, started again from the
  tab with one click.
- A Revyl device tab beside the thread that opens when a device starts, shows
  the latest screen, follows it live, embeds Revyl's live viewer, and stops the
  device.
- A composer banner while a device is live, so nobody forgets one running.
- Access to the rest of Revyl's hosted tools: apps, builds, tests, runs, Atlas
  app maps, persistent Macs and snapshots.
- Devices stop when you archive or delete the thread.

## Getting started

1. Install the plugin.
2. Open Settings, then Revyl, and either paste a Revyl API key, which also
   works for a remote or headless bb, or sign in with your Revyl account in a
   browser on the machine that runs bb.
3. In a thread, ask the agent to run your app on an iOS or Android device, open
   your Web app in a browser, or start a Mac.

Devices and browsers need an uploaded build or a Web app in Revyl; Macs need
none. Every session uses your organization's Revyl time until it stops.

Docs: https://docs.revyl.com/agents/mcp
