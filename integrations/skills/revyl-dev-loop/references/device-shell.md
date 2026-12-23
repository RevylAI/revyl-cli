# Device shell

`revyl device shell` runs one command in a running Android session's shell as
the Android shell user, like `adb shell`, with no adb or Android SDK on this
machine. Through Revyl's hosted MCP, the same command is the `run_device_shell`
tool, which takes `session_id`, `command` and `timeout_seconds`.

Use it for app and device state: `am broadcast`, `am start`, `pm`,
`settings`, `getprop`, `dumpsys`, `run-as` and `logcat -d`.

```bash
revyl device shell -s <session-id> -- am broadcast -n <package>/.<Receiver> -a <action> --es <key> <value>
revyl device shell -s <session-id> -- 'logcat -d -t 200 | grep <Tag>'
```

- **One command per call:** put it after `--`, and quote the whole line for
  pipes, redirects and `&&`. Each call is a new shell with no state from
  earlier calls. Interactive programs, such as `top` or a shell with no
  command, aren't supported.
- **Timeout:** a command is stopped after 30 seconds unless you pass
  `--timeout` (1s to 120s), and the CLI then exits 124. Read logs with
  `logcat -d`, never a streaming `logcat`, which only runs into the timeout.
- **Output:** stdout and stderr come back separately, the CLI exits with the
  command's exit code, and `--json` returns all three as JSON. Output over
  1 MiB per stream is cut off.
- **Broadcasts:** give an explicit component (`-n <package>/<receiver>`) or
  package (`-p <package>`). Android 8 and later silently drop an implicit
  broadcast and `am` still exits 0, so confirm the effect on screen or with
  `logcat -d`.
- **The screen:** look at and drive it with Revyl device actions
  (`revyl device screenshot`, `tap`, `type`, `swipe`), never `input`,
  `monkey`, `uiautomator` or `screencap`.

## Where it works

- Revyl CLI 0.3.55 or later. On an older CLI, upgrade.
- Android sessions only.
- Live sessions started with `revyl device start` or `revyl dev`, or with
  `start_device_session` through the MCP. Revyl test and workflow runs can't
  use device shell, so never put it in a test.
- The person who started the session, or an Admin or Owner of the
  organization. Other Members can't use it on that session.
- Organizations Revyl has enabled it for. It is off until then.

When Revyl refuses:

- "Device shell is not enabled for your organization": tell the user, and
  don't work around it.
- "Device shell wasn't enabled when this session started": offer to start a
  new session, which uses device time, and run the command there once the
  user agrees.
- "Device shell is only available on sessions started with revyl device
  start, not on test or workflow runs": offer to start a device session for
  it instead.
- "Device shell on this session is only for the person who started it": offer
  to start your own session and run the command there once the user agrees.
