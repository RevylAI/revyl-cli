# Use Revyl as device infrastructure

Build your app in the cloud, start an iOS simulator or Android emulator, and
control it from your own tools. No Revyl test or AI agent is required.

Before you start, install the [Revyl CLI](https://docs.revyl.com/cli) and authenticate with
`revyl auth login`. Sessions and remote builds use your organization's cloud
resources. Use test data and keep API keys and screenshots private.

## 1. Build remotely

From your app's project directory, run `revyl init` once. Review the detected
recipe and its Revyl app ID using the [remote build setup](https://docs.revyl.com/remote-builds/quickstart),
then run the command for your platform:

```bash iOS
revyl build --remote --platform ios
```

```bash Android
revyl build --remote --platform android
```

The build runs on Revyl's cloud infrastructure and uploads the artifact to the
Revyl branch named after your Git branch when automatic detection is on, which
the upload creates if needed; with detection off it uses the app's default branch
([Build branches](https://docs.revyl.com/builds/branches)). No local Xcode or Android SDK is needed.
If more than one build profile matches, select one when prompted;
for unattended CI, follow the [remote build configuration guide](https://docs.revyl.com/remote-builds/configuration).

Already uploaded a build? Skip this step. iOS needs a simulator `.app` or zipped
`.app`; Android needs a compatible `.apk`. For project setup, dependencies, and
framework recipes, see [Remote Builds](https://docs.revyl.com/remote-builds/quickstart) and
[Framework Guides](https://docs.revyl.com/builds/frameworks).

## 2. Start a device with your app

Use the matching `app_id` from your app in Revyl or your project's
`.revyl/config.yaml`:

```bash iOS
revyl device start --platform ios --app-id YOUR_IOS_APP_ID
```

```bash Android
revyl device start --platform android --app-id YOUR_ANDROID_APP_ID
```

Revyl selects a default device and installs the default build of
[your Git branch](https://docs.revyl.com/builds/branches#git-branch-detection)
when automatic detection is on and it has a usable build,
otherwise of the app's default branch. If your build is on another branch, add
`--branch <name>`. For the other build choices, see
[Build branches from the CLI](build-branches.md#run-options). The command prints the session ID and a
live viewer link. Keep the session ID for the next steps; use the viewer to
watch the device.

To start an iOS simulator or Android emulator with a chosen text size or
appearance, add `--font-size` and `--appearance`:

```bash
revyl device start --platform ios --app-id YOUR_IOS_APP_ID --font-size ax-xxxl --appearance dark
revyl device start --platform android --app-id YOUR_ANDROID_APP_ID --font-size 2.0 --appearance dark
```

On iOS, `--font-size` takes a content size code: `xs`, `s`, `m`, `l`, `xl`,
`xxl`, `xxxl`, `ax-m`, `ax-l`, `ax-xl`, `ax-xxl`, or `ax-xxxl`, where `l` is
the default size and `ax-xxxl` the largest. No iOS code is exactly 200% of the
default. Body text is 17 pt at `l`, 33 pt at `ax-l` (about 194%), 40 pt at
`ax-xl` (about 235%), and 53 pt at `ax-xxxl` (about 312%), per the
[Dynamic Type sizes in Apple's Human Interface Guidelines](https://developer.apple.com/design/human-interface-guidelines/typography#Specifications). On Android it takes a scale from 0.5 to 2.0, where 1.0 is the default
size and 2.0 is exactly 200% and the largest. For a 200% text-size check, use `2.0` on Android; on iOS `ax-xl` is the first
code at or above 200% for body text, and `ax-l` is just under. Each platform refuses the
other's form with an error that names what to pass instead. A start that names
no platform, and no app, build or device that sets one, is an iOS start.
`--appearance` takes `light` or `dark`. The CLI refuses any other value before
it starts a device. Revyl applies both before it
launches the app, so the app's first screen renders with them, and they last
for that session only. A physical iPhone starts with its own settings: Revyl
skips these flags there and the report records none of them. Web sessions
refuse `--font-size`. Inside a computer, Android sessions take both flags when the
host can apply them, and iOS and Web sessions refuse them. The session report
shows the values a session started with under **Info**, in **Start Settings**,
and records changes made during the session. `revyl device report --json` lists
the same values in `launch_start_settings`, each with its `kind`, `key`, `label`,
and `value`, and leaves the field out when the session set none.

To start with accessibility settings on as well, add `--bold-text`,
`--reduce-motion`, `--display-size`, and `--increase-contrast`:

```bash
revyl device start --platform android --app-id YOUR_ANDROID_APP_ID --bold-text --reduce-motion --display-size largest --increase-contrast
revyl device start --platform ios --app-id YOUR_IOS_APP_ID --font-size ax-xxxl --increase-contrast
```

`--increase-contrast` turns on Increase Contrast on an iOS simulator and high
contrast text on an Android emulator. Bold text, reduce motion, and display size
are Android settings: an iOS start refuses them, whatever their value, because
the simulator offers no way to set them. The API refuses them the same way, with
a 422 and the CLI's message, so a caller that starts devices without the CLI
gets the same answer, and a running iOS simulator refuses them mid-session. Bold text needs Android 12 (API 31) or later. Reduce motion
turns off window, transition, and animator animations. `--display-size` takes
`small`, `default`, `large`, or `largest`, the steps Android's Display size
setting offers. Display size scales everything on screen, not only text, and
which steps exist depends on the screen: Android computes them from each
screen's own density, so `large` is the first step above the default and
`largest` the biggest one that screen allows. These flags follow the same rules
as `--font-size`: the CLI refuses a bad value before it starts a device, they
last for that session only, a physical iPhone skips them and the report records
none of them, Web sessions refuse all but `--reduce-motion`, and inside a computer only Android sessions whose host can apply them take them.

Android offers `large` and `largest` only on a screen big enough for a larger
step, so a small screen can have neither. Every other setting still applies
when one fails. On a running session,
`revyl device a11y set --bold-text --display-size largest --increase-contrast`
then turns on bold text and increase contrast and fails with an error that
names what applied and the steps the screen has:
`setting the accessibility settings failed: set bold text and increase contrast, but setting display size failed: This screen has no largest display size; Android offers default, small here`.
A start does not fail this way: the worker logs each setting that failed and
starts the session with every other setting applied, while the report still
lists the display size the start asked for. Check with `revyl device a11y get`
when it matters.

The report lists them in **Start Settings** as Bold text, Reduce motion,
Display size, and Increase contrast. For an Android session started with
`--font-size 2.0 --appearance dark --bold-text --display-size largest`,
`revyl device report --json` includes:

```json
"launch_start_settings": [
  {"kind": "font_size", "key": "initial_font_size", "label": "Font size", "value": "2.0"},
  {"kind": "device_setting", "key": "initial_appearance", "label": "Appearance", "value": "dark"},
  {"kind": "device_setting", "key": "initial_bold_text", "label": "Bold text", "value": "On"},
  {"kind": "device_setting", "key": "initial_display_size", "label": "Display size", "value": "largest"}
]
```

Each entry has a `kind`, a `key`, a `label` and a `value`. These are all the
keys a start can record:

| Key | Kind | Value |
| --- | --- | --- |
| `initial_locale` | `locale` | The locale identifier as given, such as `fr_FR` |
| `initial_location` | `location` | Latitude and longitude with six decimals, such as `37.774900,-122.419400` |
| `initial_orientation` | `orientation` | `portrait` or `landscape` |
| `initial_font_size` | `font_size` | An Android scale such as `2.0`, or an iOS content size code such as `ax-xl` |
| `initial_fold_state` | `fold_state` | `folded` or `unfolded`, on supported foldables only |
| `initial_appearance` | `device_setting` | `light` or `dark` |
| `initial_bold_text` | `device_setting` | `On`, Android only |
| `initial_reduce_motion` | `device_setting` | `On`, Android or Chrome Web |
| `initial_display_size` | `device_setting` | `small`, `default`, `large` or `largest`, Android only |
| `initial_increase_contrast` | `device_setting` | `On` |
| `initial_zoom_percent` | `device_setting` | Browser zoom from `101` to `400`, Chrome Web only |

The labels are Locale, Location, Orientation, Font size and Fold state, and a
device setting's label is its key without `initial_`, such as `Bold text`. A
setting the session did not set, or an on/off setting it left off, has no
entry; `launch_start_settings` is missing when the session started with none,
and a physical iPhone records none. An entry records what the start asked for,
so read `revyl device a11y get` for what the device holds now.
`revyl device report --no-steps --json` keeps `launch_start_settings` and leaves
out only the steps and their actions.

When `REVYL_COMPUTER_ID` is set, mobile `device start` uses that computer and
the configured app's detected branch build. Pass `--app-id` or
`--build-version-id` to choose explicitly, `--computer=none` to start a
standalone device, or unset `REVYL_COMPUTER_ID` to disable the default.
The viewer stays closed by default for an implicit computer start; pass
`--open` to open it on the computer's desktop.
Implicit computer starts skip `session.before_script` and `session.auth_bypass`
and use the app's defaults. An iOS or Android start with an explicit `--computer` keeps
them when the computer's host can deliver launch values, and skips them with a
warning otherwise. No app session started inside a computer runs a session
profile (run one on the computer itself with
`revyl computer create --session-profile`); standalone starts keep those
session settings.

The start waits until the device is ready, which takes longer when devices are
queued. As soon as Revyl accepts it, the command names the session on stderr,
and `revyl device list` shows that session as `queued` or `starting`, with no
local index, until its device is ready; target it by session ID in the
meantime.

If the device is not confirmed connected by the end of the start wait, the
session is still returned. Human output warns; `--json` reports `"device_ready": false`.
`--json` also reports the session's `device_model` and `os_version`, including
the default Revyl picked when the start named no device.
When the start runs a session profile, the command waits up to 3 minutes for
the worker to report readiness after the profile succeeds. A worker or session
terminal failure fails immediately. If readiness does not arrive in that time,
the command requests session cleanup, reports the cleanup result, and exits
non-zero. A failed session profile is reported with its profile error and the
worker records the session as failed.
Starts without a session profile keep the asynchronous `device_ready: false`
behavior above.

`revyl device list` shows sessions whose owner email matches the authenticated
CLI identity, sessions started in this directory, and the session last selected
with `revyl device attach` or `revyl device use`. Other sessions, including those
with an unknown owner email, are hidden and cannot become default targets.
`revyl device stop --all` stops the ready sessions in that set that were started
in this directory or selected here, not every session in the organization; it
names any listed sessions that are not ready and were not stopped. `--session-id`
and `REVYL_SESSION_ID` still target any session the backend authorizes without
adding it to local discovery.

Each cached session records the backend that runs it. A command run against
another backend, such as a different `REVYL_BACKEND_URL`, neither lists, targets,
stops nor ends it, and `-s` with its index names the backend it runs on, so
switching deployments in one directory never drops a live session.

If a device start fails after the backend assigns its session ID, the error
names that ID and includes the backend failure reason when available. Reasons
are length-limited and redact URLs and recognized credentials.

For a repeatable CI run, select one exact build with `--build-version-id`
instead of `--app-id`. A build ID is different from a remote build job ID. If you
pass both, the build must belong to that app; otherwise `device start` names the
app it belongs to and stops.

Device commands do not require a local config or a Git checkout. With no
`.revyl/config.yaml`, `device start` uses its command defaults and explicit
flags. In a Git checkout, it finds the nearest config within that worktree;
outside Git, it checks only the current directory. Use `-C <project-dir>` to
select a different directory.

An existing legacy config does not need migration for device commands.
`device start` reads canonical `session` settings or legacy `defaults.timeout`,
`before_session`, and `auth_bypass` settings without rewriting the file or
validating unrelated build and PR-review configuration. Explicit `--timeout`
still overrides the config. Invalid session settings, malformed YAML, and
unsafe config or script paths still fail before provisioning. Actions on an
existing session do not parse the config. `revyl build`, `revyl config validate`,
and `revyl config push` continue to require the canonical format.

When the config declares `session.profiles`, `device start` sends a
[session profile](https://docs.revyl.com/devices/session-profiles), the one
`--session-profile <name>` picks, otherwise `session.default_profile`, with its
definition and script from the checkout, and Revyl runs it on its hosted
runner before the session is ready. The start waits for it, prints its
progress, and when it fails prints the reason and exits non-zero; Revyl ends
that session. `--session-profile none` starts without one.

## 3. Control the device and capture evidence

### Snapshot or stream live data

`revyl device requests`, `revyl device logs`, and `revyl device perf` stream
until Ctrl-C when stdout is a terminal. With `--json`, a pipe, or redirected
stdout, they print a snapshot and exit. Use `--no-follow` to take a snapshot
in a terminal or `--follow` (`-f`) to keep streaming in a script.

```bash
revyl device requests --no-follow
revyl device requests --json > requests.json
revyl device requests --follow --json | jq -c .
```

### Web sessions

Web sessions open a URL or managed bundle build of a Web app. Start a website
directly with `--url`, start the app's latest build, or create or reuse a URL
build on a chosen app before starting:

```bash
revyl device start --platform web --url https://example.com/ --json
revyl app create --name "My Web App" --platform web --json
revyl device start --platform web --app YOUR_WEB_APP_ID --json
revyl device start --platform web --app YOUR_WEB_APP_ID --url https://example.com/ --json
revyl device start --platform web --app YOUR_WEB_APP_ID --build-version-id YOUR_BUILD_ID --viewport 1280x800 --json
```

`--app-id` remains an alias for the app selection. Without either, the app comes
from `build.profiles.<name>.web.app_id` in `.revyl/config.yaml`; when neither
names one, `--url` registers its build on your organization's Web app named
after the URL's host, such as `example.com`, creating that app on first use. To register a
URL build from CI without starting a session, use
`revyl build upload --platform web --url <https-url>` (see
[Web builds](web-builds.md)). `--commit` optionally identifies the URL build
when used with `--url`. URLs cannot contain credentials, query
strings, or fragments. No project input or local build is required.

A Chrome Web session can start with `--appearance light|dark`,
`--reduce-motion` and `--zoom` (100 to 400 percent), as in
`revyl device start --platform web --url https://example.com/ --appearance dark --reduce-motion --zoom 400`.
`--zoom 400` on the default 1280x800 viewport lays the page out 320 CSS pixels
wide, the WCAG 1.4.10 reflow check on a desktop. For the 320 CSS pixel reflow
check at 100%, start with `--viewport 320`, which uses height 800, or change
to it mid-session with `revyl device a11y set --viewport 320 --zoom 100`.
Safari and sessions inside a computer refuse these flags, and a zoom whose
layout viewport would fall below 320 CSS pixels wide is refused.

Managed Web builds run inside the session's app container. Revyl verifies the
bundle, starts its configured command (or a static server), and waits for the
configured health check before opening Chrome. Runtime `run.env_keys` and
`run.secret_names` reference organization launch variables; their values are
available only to the app process, not the browser or automation worker.

The default viewport is 1280x800 and the default Web idle timeout is 600 seconds, unless session configuration or
`--timeout` overrides it.

A Web session idles out after its idle timeout with nothing acting on it. Actions
and reads such as screenshots, tabs and logs from the CLI, MCP or API count as
activity. Background polling doesn't: neither the live viewer in the web app nor
the repeat polls of a following `revyl device logs`, `requests` or `perf`, so a
session left open in either still idles out. An idled-out session ends as `timeout`, and its detail's `end_reason`
is `idle_timeout`.

#### Signed-in web starts

For apps with a test-only sign-in route, configure a worker-minted link:

```yaml
session:
  auth_bypass:
    sign_in:
      path: /__e2e__/login
      secret: REVYL_SIGN_IN_SECRET
```

`secret` names a secret key-value launch variable in the session's organization;
never put its value in the config. The CLI and MCP send only its name. The
backend binds the session to that variable, and the trusted worker reads its
value and opens `<build-origin><path>?code=…` before handing over the
session. Web starts do not run `session.before_script` or the mobile
launch-variable or deep-link preparation pipeline. Use
`session.auth_bypass.sign_in` for Web sign-in; any data a Web proof needs must
already exist in the preview environment, for example seeded by the preview's
own deploy or a test-login route. A
[session profile](https://docs.revyl.com/devices/session-profiles) runs before
Web starts. Its script can seed data and write browser storage state, and it
can set the launch environment of a Web app Revyl runs with a start command
([Platform rules and limits](https://docs.revyl.com/devices/session-profiles#platform-rules-and-limits)).
To start with cookies or localStorage and no script, pass `--cookies-file`
([Cookies without a script](https://docs.revyl.com/devices/session-profiles#cookies-without-a-script)).

A pull request comment's Open preview link signs its Web preview in with
the project's published `sign_in`, as mobile previews apply
`auth_bypass`; the pull request's own config cannot change it.

A Web session started without a sign-in of its own, such as one started from
the dashboard, signs in with the `sign_in` its app's project configuration
authors, as Atlas explorations and Web test runs do. A start that passes
environment overrides never falls back to it.

`path` must begin with a single `/` and cannot contain a query, fragment,
backslash, or whitespace. It is limited to 512 characters. Every code expires
after 120 seconds. The app's sign-in handler chooses the destination after exchanging
the code; Revyl does not send a redirect parameter.

The code is an HS256 compact JWS, signed with the UTF-8 secret. Its header is
`{"alg":"HS256","typ":"JWT"}` and its claims are `iss: "revyl"`, `aud: <build
origin>` (lowercase, without a default port), `sub: "default"`, integer `iat`
and `exp: iat + 120`, and `jti` containing 16 random bytes encoded as
unpadded base64url. The app must verify the signature, issuer, audience, and
expiry, consume each `jti` only once, and exchange the code for its own session.

The worker allows 30 seconds, including reading the secret, for the app to
answer the link and leave the sign-in path on the same origin. When sign-in
doesn't complete, startup stops and the session records one of these reasons:

| Reason | When | Class |
|---|---|---|
| `sign_in_navigation_timeout` | No response to the link reached the browser before the 30 seconds ran out, while the browser still responded. | Infrastructure (Revyl) |
| `sign_in_navigation_uncommitted` | The site's response reached the browser, but the page didn't open before the 30 seconds ran out. | Infrastructure (Revyl) |
| `sign_in_redirect_timeout` | The page opened, but the app was still on its sign-in path when the 30 seconds ran out. | Customer (your app) |
| `sign_in_timeout` | Reading the sign-in secret timed out, a location check was unanswered when time ran out, or the browser stopped responding. | Infrastructure (Revyl) |
| `sign_in_secret_unavailable` | Revyl couldn't read the sign-in secret, for example because its backend answered with an error. | Infrastructure (Revyl) |
| `sign_in_failed` | The session's sign-in launch variable was deleted or is no longer a sign-in secret, or any other failure after the browser started opening the link. | Customer (your app) |

For the first three, the session's error shows that reason as its
`runtime_code` (sessions from older workers show
`runtime_code=sign_in_navigation_failed`), and for `sign_in_secret_unavailable`
it shows `runtime_code=sign_in_secret_unavailable`, each followed by a message
that names the case.

The signing secret and code stay out of workflow inputs, CLI output, and
reports; recording starts after the redirect. Only the selected variable ID is
retained in session metadata to authorize the worker's secret read.

The config block is accepted in shared project configuration, but only Web
sessions act on it. Existing mobile `launch_vars`, `before_script`, and
`deep_link` behavior is unchanged.

#### Per-session environment overrides

A managed Web session can replace or add to its app's environment for that
session only, for example to point the app at a pull request's backend behind a
public tunnel. Pass each value with `--launch-env`, the same flag mobile starts
use, and no configuration change is needed:

```bash
revyl device start --platform web \
  --launch-env BACKEND_URL=https://pr-123.example.dev \
  --launch-env REVYL_SIGN_IN_SECRET
```

`--launch-env KEY=VALUE` is a plain override. `--launch-env NAME` with no `=`
is a secret override: the CLI reads its value from the local environment
variable `NAME`, so the value is never a command argument, never printed, and
never written to session metadata. MCP `launch_env` takes plain values only,
because a secret value would pass through the agent's tool arguments.

Mobile device starts and `revyl test run` / `revyl workflow run` accept the
same `--launch-env NAME` form: the app launches with the value, and reports and
run logs record only the key. A session inside a computer refuses it.
`revyl device launch` accepts it too, for that one launch, and never records
the value.

An override replaces the organization's value for one of the run's `env_keys`
or adds a new variable to the app process. Names must match
`[A-Za-z_][A-Za-z0-9_]{0,127}`. A session takes at most 32 overrides, each
value is at most 4,096 bytes with no control characters, and names plus values
together stay within the runtime's 128 KiB environment limit. A pull request
preview start (`scm_preview_id`) takes no overrides. The runtime owns
`PATH`, `HOME`, `LANG`, `PORT`, `HOSTNAME`, and `WEB_APP_BOOTSTRAP`, and
names starting with `DYLD_`, `SIMCTL_CHILD_`, or `COGNISIM_` are reserved, so
overrides can't use them. A plain override can't use a name in the run's
`secret_names` or an encrypted organization launch variable; pass those as
secret overrides.

A session with any `--launch-env` or MCP `launch_env` override gets none of the
organization's secrets: no `secret_names` values and no organization sign-in
secret. A session profile's launch environment isn't an override, so on its
own it keeps them;
[Precedence](https://docs.revyl.com/devices/session-profiles#precedence) and
[Platform rules and limits](https://docs.revyl.com/devices/session-profiles#platform-rules-and-limits)
describe how it combines with overrides. Secret overrides
reach the app process as its secrets instead. If one is named by
`session.auth_bypass.sign_in.secret`, it becomes the session's sign-in secret:
the worker signs the sign-in code with it, and it never enters the app's
environment. That name can't be a plain override. Without it, sign-in is off for
that session. Revyl stores override values encrypted for the session only and
deletes them when the session ends. Sessions without overrides are unchanged,
and overrides need a managed Web bundle. The session report lists each
overridden name, marks secret ones, and shows only the host of plain values that
parse as URLs.

While a Web session is running, organization members who can control it can
click, scroll, type, and press Enter, Tab, Backspace, Escape, and the arrow keys
in the live viewer. Each input is recorded as a Manual control step, and typed
text is never written to the report. Shared report links get a view-only
player. Drag and hover are not available in the viewer; use CLI or
MCP actions for them.

Use the returned `session_id` for screenshots, navigation, taps, typing, reports,
and stopping. Web screenshots include a local `screen_token`; grounded actions
carry the matching observation token automatically. A stale target requires a
fresh screenshot and target resolution. Do not automatically repeat an action
reported as applied or uncertain.

For private text, use `revyl device type --session-id YOUR_SESSION_ID --target
"password field" --text-env PASSWORD_ENV_NAME`. The value stays out of command
arguments and CLI output, and session reports show a mask in its place; on Web,
this option only types into a focused password field. Web does not support phone-only actions such as app installation, Home, or
pinch.

#### Keyboard, scrolling, and native selects

Use keys to dismiss dialogs and test keyboard reachability, rather than assuming
a clickable element is keyboard-accessible:

```bash
revyl device key Escape --session-id YOUR_SESSION_ID --json
revyl device key Tab --session-id YOUR_SESSION_ID
revyl device key Enter --session-id YOUR_SESSION_ID
revyl device key "Shift+Tab" --session-id YOUR_SESSION_ID
revyl device key "Meta+K" --session-id YOUR_SESSION_ID
revyl device scroll down --amount 600 --session-id YOUR_SESSION_ID --json
revyl device scroll up --amount 300 --target "Results list" --session-id YOUR_SESSION_ID
revyl device scroll right --amount 200 --x 400 --y 300 --session-id YOUR_SESSION_ID
revyl device select "Canada" --target "Country" --session-id YOUR_SESSION_ID --json
```

Keys are case-insensitive: Enter (Return), Backspace, Tab, Escape (Esc), Delete,
Space, ArrowUp, ArrowDown, ArrowLeft, ArrowRight, Home, End, PageUp, and PageDown.
Chords use `+` with distinct Ctrl, Alt, Meta, or Shift modifiers and a named key
or one ASCII letter/digit. Bare letters/digits, function keys, and arbitrary
text are rejected; use `device type` for text. iOS simulators and Android
emulators accept the same keys and chords, sent as a hardware keyboard to the
focused field: Meta is Command and Alt is Option on iOS, so use `Meta+A` there
and `Ctrl+A` on Android. On phones a bare Delete keeps its Backspace alias,
while Delete in a chord is forward delete. Physical iPhones and devices on an
older worker accept only Enter and Backspace; other keys fail before anything
is sent.

`scroll` accepts `up`, `down`, `left`, or `right`, either positionally or through
`--direction`. `--amount` is 1–16384 pixels (default 600). Down and right move
the viewport toward later content. Web `swipe` uses the same page directions;
native iOS and Android swipes use finger-motion directions instead. With no
target, `scroll` acts at the viewport center. To scroll a nested region, supply
either `--target` or both `--x` and `--y`; never combine them.

`select` chooses one enabled, visible option by its exact label in a native
HTML `<select>`, not by its value attribute. Supply `--target` or both coordinates.
On desktop Web, opening a native single-choice dropdown temporarily uses the
browser's in-page picker so option taps reach the dropdown instead of the page
behind it. The original appearance returns when the picker closes. This also
applies to native month and year dropdowns within a page's date picker, not
operating-system date dialogs.
Custom dropdowns need normal taps or keys. Scroll and select are Web-only and
fail before dispatch on phones. All three commands accept `-s`/`--session-id`
and `--json`; successful output does not echo the key, option label, or target.

#### File uploads

`upload-file` picks one local file into a page's file input the way a person
does: it clicks `--target` (or both `--x` and `--y`), waits for the file
chooser that click opens, and hands the chooser the file. Target the upload
button, its label, or a visible file input; a hidden input that a button opens
is reached through that button. The page's `input` and `change` handlers see
the file's name, size, type, and contents.

```bash
revyl device upload-file --file ./avatar.png --target "Upload avatar button" --session-id YOUR_SESSION_ID --json
revyl device upload-file --file ./config.yaml --x 420 --y 310 --session-id YOUR_SESSION_ID
```

`--file` must name a regular file of at most 10 MiB; symbolic links, directories,
and larger files fail before anything is sent. The media type comes from the
file extension. The file travels only to the session's browser: it is not stored
in the session report, which records the click as a tap, and the CLI never logs
or reports its name or contents. The file input may be on the page or in any of
its frames, including a cross-origin iframe. If the click opens no file chooser,
the command fails with `target_not_found`. `upload-file` is Web-only; Safari Web sessions,
and a Web session or backend that predates it, answer `not_available_on_platform`
before anything reaches the page.
JSON output reports `bytes`, the uploaded size.

#### Tabs

A Web session holds up to five tabs, and every tab shares the session's cookies
and storage:

```bash
revyl device tab list --session-id YOUR_SESSION_ID --json
revyl device tab open https://example.com/settings --session-id YOUR_SESSION_ID
revyl device tab open /settings --session-id YOUR_SESSION_ID
revyl device tab switch 3F2A --session-id YOUR_SESSION_ID
revyl device tab close 3F2A --session-id YOUR_SESSION_ID --json
```

`tab open` opens a blank tab, or one at a URL (a path resolves against the
session's app URL), and makes it active. `switch` and `close` take a tab ID from
`tab list` or a unique prefix of at least four characters; the session's last
tab cannot be closed. Their `--json` output reports `tab_id`, `active_tab_id`,
and the `tabs` that remain, each with its ID, whether it is active, its title,
and its redacted URL.

When the page opens a tab itself, through `window.open` or a `target="_blank"`
link, the new tab becomes active as soon as it appears, even one Chrome would
open in the background. During a command, that happens before its after
screenshot, so the command that opened the tab usually ends with a screenshot of
the new tab. When the active tab closes, whether the page closes it or `tab close`
does, the tab the page opened it from becomes active if it is still open,
otherwise the most recently opened remaining tab. A tab from `tab open` has no
opener, so closing it activates the most recently opened remaining tab.
The hosted MCP's `device_action` `tab_switch` and `tab_close` take the same
unique prefix of at least four characters. A page-opened tab
past the five-tab limit is closed and appears in `device requests` as a
`blocked` tab entry; an accepted one appears as `adopted`.

### Phone sessions

Replace the placeholder with your session ID:

```bash
SESSION_ID="YOUR_SESSION_ID"
revyl device screenshot --session-id "$SESSION_ID" --out app.png
revyl device home --session-id "$SESSION_ID"
revyl device screenshot --session-id "$SESSION_ID" --out home.png
```

Inspect the screenshots to confirm the app opened and the home command changed
the screen. Your harness owns the assertions; a saved screenshot alone does
not prove a test passed. See the [device command reference](https://docs.revyl.com/cli/command-reference)
for taps, typing, app lifecycle, and other actions.

To check recent app logs without downloading the session's entire log, take a
snapshot with `--since` on iOS or Android:

```bash
revyl device logs --session-id "$SESSION_ID" --no-follow --since 30s
```

Use a positive duration such as `30s` or `5m`. The snapshot includes only
timestamped lines from the requested window. Omit `--since` for the entire
captured history, including lines without timestamps. Android workers that
support `--since` capture log timestamps in UTC.

After an iOS or Android session ends, use its session ID to read the saved
log: `revyl device logs --session-id "$SESSION_ID" --no-follow`. The CLI
requires a finished, nonempty upload. It won't guess which ended session
you meant from a local index. `--since` needs a live worker.

To change the text size or appearance of a running iOS simulator or Android
emulator without opening the Settings app:

```bash
revyl device set-font-size ax-xxxl --session-id "$SESSION_ID"
revyl device set-appearance dark --session-id "$SESSION_ID" --json
```

`set-font-size` takes the same values as `--font-size`: a content size code on
an iOS session and a scale such as `1.3` on an Android session.
`set-appearance` takes `light` or `dark`. The CLI refuses any other value, and
a size in the other platform's form, before it contacts the device. Both commands exit 0
only when the device reports the change applied; a failure exits nonzero and
prints nothing on stdout. With `--json`, `set-appearance dark` prints:

```json
{
  "appearance": "dark",
  "status": "set"
}
```

`set-font-size ax-xxxl` prints the same shape with `"font_size": "ax-xxxl"`. Web
sessions and physical iPhones refuse both commands.

To rotate a running iOS or Android device without starting a new session:

```bash
revyl device set-orientation landscape --session-id "$SESSION_ID" --json
revyl device set-orientation portrait --session-id "$SESSION_ID"
```

`set-orientation` takes `portrait` or `landscape`. An Android device that
supports exact rotation also takes `landscape_left`, `landscape_right`, and
`upside_down`; iOS refuses those before it contacts the device. The app keeps
its state. On iOS the screen size changes, so take a new screenshot before you
tap by coordinates. Android points stay those of the upright screen, so on a
turned Android screen tap by `--target` instead. A swipe's direction is the way
you see the screen, turned or not. With `--json`, `set-orientation landscape` prints
`{"orientation": "landscape", "status": "set"}`. Web sessions refuse it.

`revyl device info --json` reports `screen_width` and `screen_height` in iOS
points or Android pixels. They follow the active display after a fold or
rotation. If the mobile worker cannot report both dimensions, the CLI shows
the session's last recorded dimensions when available.

On a standalone iPhone Duo (`--computer=none`), `revyl device record` follows
the active display. You can start a clip folded or unfolded and switch panels
without stopping the recording. The MP4 fits both panel shapes onto a fixed
canvas without stretching them. Recordings on a Duo attached to a Revyl
computer still use the simulator's default display.

`revyl device a11y` reads, changes, and resets text size, appearance, and the
accessibility settings of a running session in one place:

```bash
revyl device a11y set --font-size 2.0 --bold-text --display-size largest --session-id "$SESSION_ID"
revyl device a11y set --reduce-motion=false --display-size default --session-id "$SESSION_ID"
revyl device a11y get --session-id "$SESSION_ID" --json
revyl device a11y reset --session-id "$SESSION_ID"
```

`a11y set` takes `--font-size` and `--appearance` with the same values as
`set-font-size` and `set-appearance`, plus the four start flags. It changes only
the settings you name; pass `--bold-text=false`, for example, to turn one off.
The platform rules match the start flags. The CLI looks up the session first,
then refuses any setting its platform cannot apply before it contacts the
device. With `--json` it prints `"status": "set"` and each setting
it changed. When a setting fails, the CLI still applies the others, and the
error names each one that failed and each one that applied. `a11y get --json` prints what the device reports now:

```json
{
  "font_size": "2.0",
  "appearance": "light",
  "bold_text": true,
  "reduce_motion": false,
  "display_size": "largest",
  "display_density_dpi": 540,
  "increase_contrast": false
}
```

| Key | Type | `null` when |
| --- | --- | --- |
| `font_size` | string | Never: a scale such as `"2.0"` on Android, a content size code such as `"ax-xl"` on iOS |
| `appearance` | string | Never: `light` or `dark` |
| `bold_text` | boolean | On an iOS simulator |
| `reduce_motion` | boolean | On an iOS simulator |
| `display_size` | string: `small`, `default`, `large` or `largest` | On an iOS simulator, and on Android when the density matches none of the steps |
| `display_density_dpi` | integer | On an iOS simulator |
| `increase_contrast` | boolean | Never |

`a11y reset` returns text size, appearance, and every
accessibility setting to the defaults. An Android emulator resets them, and any
locale the session changed, when the session stops; an iOS simulator is deleted
when it stops. Physical iPhones refuse the `a11y` commands, and
a session whose worker predates these settings refuses them with an error that
says to start a new session.

On a Chrome Web session `a11y set` takes `--appearance`, `--reduce-motion`
(`prefers-reduced-motion: reduce`), `--zoom`, a browser zoom from 100 to 400
percent, and `--viewport WIDTHxHEIGHT`, which resizes the session; a bare
`--viewport WIDTH`, such as `--viewport 320` for the WCAG 1.4.10 reflow width,
keeps the current height. They apply in one step. Zoom lays the page out at the
viewport divided by the zoom, so `--zoom 200` on a 1280x800 viewport gives the
page 640x400 CSS pixels; the screenshot keeps the viewport's size. A 320 pixel
viewport leaves no room for zoom, so pass `--zoom 100` with `--viewport 320`; a
combination that would leave less than 320 CSS pixels of width is refused and
nothing changes. The CLI refuses `--font-size`, `--bold-text`, `--display-size`
and `--increase-contrast` for a Web session, and `--zoom` and `--viewport` for
iOS and Android, before it contacts the session.

```bash
revyl device a11y set --appearance dark --reduce-motion --zoom 200 --session-id "$SESSION_ID"
revyl device a11y set --viewport 320 --zoom 100 --session-id "$SESSION_ID"
revyl device a11y get --session-id "$SESSION_ID" --json
revyl device a11y reset --session-id "$SESSION_ID"
```

`a11y get --json` on a Web session prints the settings Revyl applied:
`{"appearance": "dark", "reduce_motion": true, "zoom_percent": 200, "viewport": {"width": 1280, "height": 800, "device_scale_factor": 1}}`,
with `appearance` `null` when the browser default applies and `viewport` the
size before zoom. A page's own scripts can still change what they render; `get`
does not read the page back. `a11y reset` returns the settings to the defaults
and the session to its start viewport. Safari Web sessions refuse the `a11y`
commands.

`revyl device audit --a11y` audits the screen a running session shows now.
The device's accessibility rules run on the screen's accessibility tree and
its pixels; the audit taps nothing and changes nothing:

```bash
revyl device audit --a11y --session-id "$SESSION_ID" --json
revyl device audit --a11y --min-target-size 24 --warn-target-size 48 --session-id "$SESSION_ID"
revyl device audit --a11y --include-hidden --session-id "$SESSION_ID" --json
revyl device audit --a11y --min-coverage 25 --session-id "$SESSION_ID"
```

Each finding in `findings` names its `rule`, its `rule_source` (the engine that
applied it), its `wcag` criteria, `level` (`A`, `AA` or
`best-practice`), `severity` (`critical`, `serious`, `moderate` or `minor`),
the `element` with its `visual_frame` in logical units (points on iOS, dp on
Android), `measured` values (a `metric` of `contrast_ratio`, `target_width` or
`target_height` with its `measured` and `required` value) and a `suggestion`.
Its `category` (`missing_label`, `target_size`, `contrast`, `duplicate_label`
or `missing_trait`) is the same on both platforms, whatever the engine names the
rule. Its `id` is the same for the same rule on the same element of the same
screen across audits, whatever the label text, position or accessibility
settings: it hashes the platform, the rule, the audit's `screen_key` and the
element's `key`. The `screen_key` comes from the screen's developer
identifiers (accessibility identifiers on iOS, resource IDs on Android), or its
structure when it has fewer than two, and the element's `key` from its
identifier or its path from the nearest identified ancestor, with the cells of
a repeating list sharing one key. Generated parts of identifiers, such as
record numbers, are ignored. `identity_recipe` names the recipe and version
that derived them; compare ids only within one recipe.

On an iOS simulator the rules are `image-missing-label`,
`textfield-missing-label`, `button-missing-label`, `small-touch-target`,
`color-contrast-insufficient`, `duplicate-label`, `heading-trait-missing` and
`button-trait-missing`; `rule_source` is `revyl-ios-rules`, and frames are in
points. The
default `--warn-target-size` is 44 points. Static text contrast fails under
4.5:1, or 3:1 for large text: text whose every line drawn in the screenshot
has ink at least 18 points tall, so a two-line label is judged by each line.
The trait rules run only when the tree carries traits; otherwise
`skipped_rules` lists them. The heading rule looks only at single-line text,
and `skipped_rules` lists it with `text_size_unavailable` when the screenshot
shows none of the screen's text. A text field with no label but a placeholder
or value has no `textfield-missing-label` finding, since VoiceOver speaks that
text. Physical iPhones refuse the audit.

Touch targets under `--min-target-size` (24 by default) fail unless WCAG
2.5.8's spacing exception applies. Targets under `--warn-target-size` (the
device's default unless set; `0` turns it off) are a `minor` warning at level
`best-practice` that cites no WCAG criterion, and the human summary counts
`best-practice` findings apart from the WCAG findings. Target sizes are the
elements' accessibility frames, which can be smaller than the area that
responds to touch, which is why the larger size is only a warning. Findings
are listed most severe first, and within a severity, touch targets are listed
smallest first: shortest side, then smaller area. A target
smaller than `--min-target-size` that passes 2.5.8 only by the spacing
exception is such a warning, and its `severity_reason` says why: `code`
`spacing_exception`, `passed_wcag` `["2.5.8"]`, and the measurements, in
points (dp on Android). The test is WCAG's: no other target closer to the
target's center than half of `spacing_diameter_pt` (the minimum size the check
used), and no other target smaller than that diameter with its center closer
than the full diameter. `nearby_target_count` counts other targets whose edge
is within the diameter of the target's center; `nearest_target_edge_distance_pt` is the
nearest of those edges, and `nearest_small_target_center_distance_pt` the
nearest of those targets' centers among the ones smaller than the diameter.
Each distance is null when there is no such target within the diameter. The
human line gives the measured values against the limits, for example `passes
WCAG 2.5.8 by spacing (nearest target 23.1 dp from center, needs 12); 48 dp is
best practice`; with a smaller target nearby it adds `nearest small target
37.3 dp, needs 24`, and with nothing inside the circle it reads `passes WCAG
2.5.8 by spacing (nothing within 24 dp)`. A distance equal to the limit passes.
Under a `--min-target-size` below WCAG's 24, `passed_wcag` is empty and the
line starts `passes the configured 20 dp spacing` instead.
On Android, two more codes mark a 2.5.8 or 1.4.3 failure lowered from serious
to moderate because ATF could not settle it: `touch_area_unconfirmed` (ATF
could not confirm the touch area; a parent, touch delegate or web content may
handle the touch) and `contrast_unbounded` (ATF could not bound the ratio or
tell the text size). Their lines end `lowered from serious: touch area
unconfirmed` and `lowered from serious: contrast ratio or text size
unconfirmed`.
A touch target that fails 2.5.8 by spacing carries `code` `spacing_failed`, an
empty `passed_wcag` and the same measurements, and its line names only the
failed part, for example `fails spacing (nearest target 10 dp from center,
needs 12; nearest small target 20 dp, needs 24)`.
`severity_reason` is null when the rule alone explains a finding's severity,
and a reader should treat a `code` it does not know as information only. Rules
a screen cannot support, which neither pass nor fail, are listed in
`skipped_rules`.

Findings on elements that are not fully on screen are left out by default.
The rules measure only what the screen shows, so on an element partly covered
by a sheet, bar or dialog drawn on top, or cut off by a screen or scrolling
edge, they would judge only the visible slice: contrast against the covering
sheet, or the size of what is left. An element counts as fully on screen when
at most 2% of it, or a 1-point (1 dp) hairline along it, is hidden, and an
element larger than the screen or its scrolling area counts once it fills it.
`hidden_findings` gives `omitted_count` and `listed`, up to 10 of them
most severe first, each with its `rule`, `severity`, `element_key`,
`label` and `visibility`; scroll those elements into view or move what
covers them, then audit again.
`--include-hidden` returns them all in `findings`, each with `visibility`:
`visible_fraction` (0 to 1, or null on an Android Compose screen, where
Compose trims the hidden part from an element's bounds and the tree does not
say how much it trimmed), `causes` (`covered`; `cut_off`, by a screen,
scrolling or clipping edge; or `off_screen`, wholly outside the screen) and
`covered_by`, the type and label of what covers most of it. `hidden_findings` is absent with `--include-hidden`, and from a session
whose worker predates it, which leaves nothing out and which the CLI notes on
stderr.

`status` is `audited` or `not_audited`. Every screen is audited, however
little of it the app's accessibility tree describes, and every result reports
`tree_coverage_ratio`, the share of the screen the tree's elements describe;
`min_tree_coverage_ratio`, the cutoff applied (`0` for none); and
`meaningful_element_count`, the on-screen elements that are labelled,
interactive, editable, text or an image. The two measurements are null only
when no tree was read. A large unlabelled element with nothing described
inside it, such as a full-screen map or a game canvas, counts as undescribed.
When the tree describes less than 25% of an audited screen, or the screen has
fewer than 3 meaningful elements, the human summary says the rest of the screen has no elements the audit can check,
for example `The app's accessibility tree describes 4% of this screen
(2 elements); the rest of the screen has no elements the audit can check.` `--min-coverage <percent>` (0 to 100, such as `25` or `25%`) refuses
a screen whose tree describes less than that instead: it is `not_audited`
with `not_audited_reason` `low_tree_coverage` and a `not_audited_detail`, and
`findings` is `[]`, which is not a clean result. Workers released before
`--min-coverage` ignore it and always refuse screens under 25%, or with fewer
than 3 meaningful elements (`sparse_tree`); their results have no
`min_tree_coverage_ratio`, and the CLI fails with an error when it asked for a cutoff, since that cutoff was not applied. A device without an audit, such as a
physical device, and Web sessions refuse the audit, and a session whose worker
predates it refuses with an error that says to start a new session.

On an Android emulator, Google's Accessibility Test Framework (ATF) runs its
checks on the emulator's active window and a screenshot through Revyl's
auditor app, which the first audit on an emulator installs. `rule` names the
ATF check (`SpeakableTextPresentCheck`, `TouchTargetSizeCheck`,
`TextContrastCheck` or `DuplicateSpeakableTextCheck`), `rule_source` is `atf`,
`platform_severity` keeps ATF's own `ERROR` or `WARNING`, and `help_url` links
the check's help page. Sizes and frames are in dp: touch targets under
`--min-target-size` (24 by default) fail unless WCAG 2.5.8's spacing exception
applies, and under `--warn-target-size` (48 by default on Android) are a
`minor` warning. Android measures the area that responds to touch, including a
touch delegate, and reports it as the element's `touch_frame`. A screen that
does not settle, a foreground app that changes during the audit, or, with
`--min-coverage`, a tree that describes less of the screen than that, such as
a Flutter or game canvas, is `not_audited`; so is a screen another UI Automation client such as Appium or
Maestro holds (`preempted`), which the audit leaves alone. Physical Android
phones refuse the audit.

For supported foldable devices, see [live fold-state control](https://docs.revyl.com/reference/cli#live-fold-state).

### Device shell (Android)

`revyl device shell` runs one command in a running Android session's shell, as
the Android shell user, like `adb shell`. You don't need adb or the Android SDK:
Revyl runs the command on the session's device for you and never hands out an
adb connection. It is for app and device state, such as sending a broadcast to
flip a feature flag, reading logs, or checking settings:

```bash
revyl device shell -- am broadcast -a com.example.SET_FLAG -n com.example/.FlagReceiver --es flag checkout --es variant b
revyl device shell -- 'logcat -d -t 200 | grep MyTag'
revyl device shell --session-id <id> --json -- settings get global animator_duration_scale
```

- Put the command after `--`. Several arguments are quoted for you; a single
  argument runs as written, so quote a whole line to use pipes or redirects.
- stdout and stderr come back separately, and the CLI exits with the command's
  exit code, or 124 when `--timeout` (30s by default, at most 120s) stopped
  it. `--json` prints both streams, `exit_code` and `timed_out`.
- Each stream keeps its first 1 MiB. Each call is a new shell with no input;
  interactive programs aren't supported.
- A session runs up to four commands at once. Another is refused without
  running; run it again when one finishes.
- To look at or interact with the screen, use `revyl device screenshot`, `tap`,
  `type` and `swipe`, not `input`, `monkey`, `uiautomator` or `screencap`.

Device shell works only on Android sessions started with `revyl device start`,
not on test or workflow runs, for the person who started the session and the
organization's Admins and Owners, each using their own sign-in or API key, and
only for organizations Revyl has enabled it for; contact Revyl support to turn
it on. The hosted MCP server offers the same command as
`run_device_shell`.

### Reach your machine from a phone session

`revyl device tunnel` routes exact destinations of a running iOS simulator or
Android emulator session through the machine running the CLI, until you press
Ctrl+C. A bare port means `localhost:PORT`; any other `host:port` is routed as
written. The app keeps the address it already uses, and this
machine dials each destination, so its `/etc/hosts`, DNS and VPN apply:

```bash
revyl device tunnel --session-id "$SESSION_ID" 3000
revyl device tunnel --session-id "$SESSION_ID" 8080 api.staging.internal:443
```

Only the declared destinations are reachable, and a tunnel carries TCP only, up
to 64 connections at a time. Start it before the app opens its connections, or
relaunch the app afterwards.

A dev loop starts the same tunnel for you with `--tunnel-port`, once its device
is up and before the app's first launch, and removes it when the loop stops.
Use it when the app reports `Network request failed` or otherwise can't reach
a backend on this machine's `localhost`:

```bash
revyl dev --platform ios --tunnel-port 3000 --tunnel-port 8080
```

- On Android, a `localhost` destination needs a port of 1024 or higher. Any
  other destination reaches your machine through the emulator's HTTP proxy, so
  it works for apps and WebViews that use the system proxy; a connection that
  ignores the proxy isn't routed.
- On iOS, only the declared port of a host is routed; its other ports keep
  their usual route. A public hostname reaches your machine through the
  simulator's HTTP proxy, so a connection that ignores the system proxy keeps
  going to the public host. A hostname the simulator can't resolve, or a
  private IP, is routed for every connection on the declared port.

Traffic through the tunnel counts as session activity, so a session whose app
only talks through the tunnel doesn't hit its idle timeout. Stopping the CLI,
or the session ending, removes the tunnel. If the CLI goes away without
stopping it, for example when it is killed, the session's forwarder exits
after about three minutes and the simulator's network goes back to its usual
routes. If the session loses the tunnel
(for example when its device worker restarts), the CLI attaches it again
within about a minute. The CLI and the session's forwarder reconnect on their
own when the relay restarts. A second tunnel on the same session replaces the
first: the first CLI then stops with an error, and stopping it leaves the
second in place. For a Revyl computer and the
sessions it hosts, use `revyl computer tunnel` (see
[Computer runs](computer-runs.md)).

## 4. Stop the device

```bash
revyl device stop --session-id "$SESSION_ID"
```

Always release the session your job created, including when a test fails. Do
not stop every session in a shared organization.

## Appium and Maestro

This quickstart uses Revyl's native device commands. An unchanged Appium or
Maestro suite needs a framework connection layer; a viewer URL is not an
automation endpoint. The [Appium driver](https://docs.revyl.com/infrastructure/appium)
and [Maestro runner](https://docs.revyl.com/infrastructure/maestro) are
source-installed integrations that run a native command subset against existing
device sessions. Get them from
[RevylAI/appium-revyl-driver](https://github.com/RevylAI/appium-revyl-driver)
and [RevylAI/maestro-revyl-driver](https://github.com/RevylAI/maestro-revyl-driver).
The Maestro runner embeds the Maestro runtime; it is not a plugin for stock
`maestro test`. Neither provides standard UiAutomator2/XCUITest or full Maestro
compatibility; each page lists the commands it supports.

## Optional: a complete script for CI

The script below starts one device, opens Settings or an uploaded build,
saves screenshots, and stops only that session on exit. It needs Bash and `jq`.
It is a lifecycle smoke check, not an Appium or Maestro adapter.

<details>
<summary>Show the complete smoke script</summary>

```bash
#!/usr/bin/env bash
set -euo pipefail
umask 077

platform="${1:-}"
case "$platform" in
  ios|android) ;;
  *) printf 'Usage: bash smoke.sh <ios|android> [build-version-id]\n' >&2; exit 2 ;;
esac
if (( $# > 2 )); then
  printf 'Usage: bash smoke.sh <ios|android> [build-version-id]\n' >&2
  exit 2
fi
for dependency in revyl jq; do
  if ! command -v "$dependency" >/dev/null 2>&1; then
    printf 'Missing required command: %s\n' "$dependency" >&2
    exit 2
  fi
done

session_id=""
cleanup() {
  local exit_status=$?
  trap - EXIT
  if [[ -n "$session_id" ]]; then
    if ! revyl device stop --session-id "$session_id" >/dev/null; then
      printf 'Device cleanup failed; stop the session explicitly.\n' >&2
      if (( exit_status == 0 )); then exit_status=1; fi
    fi
  fi
  exit "$exit_status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

session_json=$(revyl device start --platform "$platform" --timeout 600 --open=false --json)
session_id=$(jq -er '.session_id | select(type == "string" and length > 0)' <<<"$session_json")
artifact_dir="artifacts/revyl-${platform}-${session_id}"
mkdir -p "$artifact_dir"
printf 'Session: %s\n' "$session_id"
jq -r 'select(.viewer_url != null and .viewer_url != "") | "Live viewer: \(.viewer_url)"' <<<"$session_json"
unset session_json

if [[ -n "${2:-}" ]]; then
  revyl device install --session-id "$session_id" --build-version-id "$2" >/dev/null
  revyl device launch --session-id "$session_id" >/dev/null
else
  revyl device open-app --session-id "$session_id" --app settings >/dev/null
fi
revyl device screenshot --session-id "$session_id" --out "$artifact_dir/app.png" >/dev/null
test -s "$artifact_dir/app.png"
revyl device home --session-id "$session_id" >/dev/null
revyl device screenshot --session-id "$session_id" --out "$artifact_dir/home.png" >/dev/null
test -s "$artifact_dir/home.png"
printf 'Device commands completed. Inspect screenshots in %s\n' "$artifact_dir"
```

</details>

Save the script as `smoke.sh`, then run `bash smoke.sh ios` or
`bash smoke.sh android`. Add a platform-matching build ID as the second
argument to open your own app instead of Settings.

The script sets a 600-second idle timeout as a fallback; an abrupt runner
termination can still prevent its cleanup trap from running. Give CI jobs their
own timeout, keep the returned session ID, and collect private screenshots even
when a job fails. Review the images before treating them as visual proof.
