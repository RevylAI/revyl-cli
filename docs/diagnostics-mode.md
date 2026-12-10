# Diagnostics modes

A run's **diagnostics mode** sets how much `revyl test run` and
`revyl device start` capture beyond the run's result: `fast` or `standard`.
Without a flag a run uses `standard`.

```mermaid
flowchart LR
  F["--fast<br/>video, step timeline, device logs¹"] --> R["Run"]
  S["no flag<br/>standard capture"] --> R
  R --> E["revyl run, revyl device report<br/>say what fast did not capture"]
```

¹ iOS simulator only. On a real iPhone, Android or Web the run uses `standard`.

## Modes

- `fast`
  - : The app's first frame and the first step come sooner. See
    [What fast does not capture](#what-fast-does-not-capture).
- `standard`
  - : Today's capture. The default.

## Flags

- `--fast` Optional
  - : Runs in `fast` mode. It applies to one run and is never saved on the
    test. A device session inside a computer refuses it.

## What fast does not capture

Fast mode is for iOS simulators only for now. A fast run does not capture:

- **Hardware metrics**: CPU %, FPS, App RSS, App VSS and System Mem %; the peak CPU, peak memory and average FPS summary; and the memory-warning and app-termination markers on the Performance chart.
- **Network traffic**: the whole Network tab (requests, waterfall, headers, payloads and timing) and `network_requests.json.gz`.
- **App data state**: the per-step UserDefaults and SQLite changes behind state reads.
- **Runtime diagnostics**: ThreadSanitizer, AddressSanitizer, UndefinedBehaviorSanitizer and Main Thread Checker findings.

Still captured: the video, the step timeline and device logs (iOS syslog). Device logs can miss the app's first lines at launch, because a fast run does not wait for the log stream before starting the app.

## Description

A crash during startup still fails a fast run after the usual relaunch
attempts.

`revyl run`, `revyl device report --artifact perf` or `--artifact network`
and the MCP tools say "not captured in fast mode" where the skipped artifacts
would appear, and state, network and perf reads of a finished fast run fail
with that message. Through
`revyl tools`, the error code is `evidence_unavailable`. Waiting or retrying
does not produce them.

A backend that predates diagnostics modes ignores `--fast`; the run proceeds
with standard capture and the CLI prints a warning on stderr.

## Examples

### Start a test run sooner

```bash
revyl test run login-flow --fast
```

### Start a device session sooner

```bash
revyl device start --platform ios --app-id <app_id> --fast
```

## Compatibility

| Platform              | `--fast`                  |
| --------------------- | ------------------------- |
| iOS simulator         | Yes                       |
| Real iPhone           | Runs `standard`           |
| Android               | Runs `standard`           |
| Web                   | Runs `standard`           |
| Session in a computer | Refused                   |

## Related

- [Compose agent investigations](agent-investigations.md)
- [Use Revyl as device infrastructure](device-infrastructure.md)
