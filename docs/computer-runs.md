# Computer runs

`revyl computer` and `revyl device start --computer` run in Revyl computers,
macOS workspaces where an agent builds, runs and tests apps. They come with Pro.
Add a card with `revyl billing add-card` to unlock them; your 1,200 free device
minutes a month still cover their sessions. On the Free plan,
`revyl computer create` returns `computer_not_enabled` (HTTP 403) without
creating anything until a card is added, and prints the Billing link that adds
one (for a member, the link to send an owner or admin); with `--json` that link
is `billing_url` beside `billing_action`. Other paid plans that include Revyl
computers keep them; if yours doesn't, contact support@revyl.ai.

`revyl computer` addresses an explicit computer-run UUID. It does not select an
assigned physical Mac or change native device targeting.

A configured computer runtime is required; a server without one returns
`runtime_unavailable` on create, and there is no fake mode. Create also returns
`runtime_unavailable` when no registered host can run a computer for its full
lifetime; that refusal carries `reason: no_computer_host` and a `Retry-After`
header. Nothing is created, so the CLI says the proposed `computer_session_id`
was not created, `--json` omits it, and `next_step` says to tell the person or
try once more in a few minutes rather than retry in a loop. A
`runtime_unavailable` without that reason is a transient service fault; retry
after a few seconds. Every other refused create also names no computer ID. A create whose
computer was recorded but could not be started returns `start_failed`, and
that computer reads as `failed`. A computer that isn't persistent, restored
or a snapshot, and whose first Mac started it but couldn't connect it to
Revyl, is started once more on another Mac under the same ID before it reads
`failed`; it reads `starting` meanwhile. So is a new persistent computer whose
first Mac had no disk room for it or never reached its macOS. A persistent
computer, or one created from a snapshot, whose Mac couldn't start it from its
saved disk also reads `starting`, while Revyl arranges to restore it on another
Mac; stopping it then cancels that second start. Reading and stopping an existing computer
still work. A hosted server admits only organizations enabled for computers,
and only while its device lane has headroom (`computer_limit`): queued work
counts against that lane, a computer takes one slot of the budget its iOS
sessions use, and the sessions hosted inside it take none. On Pro, the
`computer_limit` refusal also names adding a device and links to Billing; see
[Billing](billing.md). A computer runs for
two hours from creation unless create asks for up to 72 hours with `--timeout`;
a longer lifetime takes the same one slot. Like a device start, create
also needs the payer's compute credits and fails with a billing error
(HTTP 402) when they are exhausted or unpaid. Organization Viewers cannot
create, run operations on or stop a computer (`forbidden`). A computer keeps that slot until its cleanup is confirmed, so a
computer that reads `failed`, `owner_lost` or `stopped` with release `unknown`
still holds it. `revyl computer stop` on that computer frees the slot once its
cleanup can be confirmed. Revyl computers can host iOS and Web app sessions
when their hosting capability includes those platforms.

Partner connection credentials can create, read, stop and run operations on
enabled computers, including screenshots, screen actions and hosted app
sessions. Their outer computer bills to the connection's payer: the partner's
Mac or Linux computer meter with `bill_to: partner`, or the workspace's own plan
with `bill_to: workspace`. Hosted sessions add no compute charge or shared
device slot. Disconnecting the connection stops its computers through the same
owner cleanup path. Live viewer leases still require a person.

## Commands

Use the existing `revyl auth login` or `REVYL_API_KEY` authentication. The server
derives organization access from authentication, not possession of a UUID.
C1, request IDs, operation IDs and process handles are canonical nonzero UUIDs.

The CLI sends command arguments and file paths as padded URL-safe base64 UTF-8
fields (`argv_b64` and `path_b64`). File contents and stdin already use base64.
The API accepts only this encoded request shape and applies the same decoded
argument, path and byte limits; an older client sending `argv` or `path` receives
HTTP 422 with an upgrade message. Update the CLI before running operations.
Process commands carry only run-owned handles, limits and timeouts, not command
text. Exec's optional working directory and environment travel the same way, as
`cwd_b64` and a map of names to encoded values in `env_b64`.

For every CLI command, an HTTP 403 response with `text/html`, a nonempty
`cf-ray` header, and a body that is not valid JSON is reported as
`edge_blocked`, not an authentication, access or configuration failure.
Contact Revyl support to review the edge security rule; signing in again does
not resolve that block. The CLI does not retry the
operation automatically. Structured API refusals such as `forbidden` keep their
existing meaning.

```sh
revyl computer create
revyl computer create --os macos --json
revyl computer create --os macos --wait --json
revyl computer create --os macos --wait --wait-timeout 5m
revyl computer create --os macos --id "$C1" --json
revyl computer create --os macos --display 1440x900 --json
revyl computer create --os macos --timeout 8h --json
revyl computer create --os macos --session-profile signed-in --json
revyl computer create --os macos --inference --json
revyl computer skus
revyl computer create --os macos --sku m5-pro-48gb --json
revyl computer extend "$C1" --timeout 4h --json
revyl computer
revyl computer list
revyl computer current --json        # inside a computer
revyl computer get "$C1"
revyl computer get "$C1" --full
revyl computer hosting "$C1"
revyl computer sessions "$C1" --limit 10
revyl computer get "$C1" --json
revyl computer exec "$C1" --timeout 30s --request-id "$R1" -- git status
revyl computer exec "$C1" --stdin input.bin --json -- tool arg
revyl computer exec "$C1" --stream --timeout 45m -- make test | tee test.log
revyl computer exec "$C1" --stream --json -- make test
revyl computer exec "$C1" --timeout 45m --cwd app --env CI=1 --env NPM_TOKEN -- make test
revyl computer files write "$C1" notes.txt --from local.bin --json
revyl computer files read "$C1" notes.txt > downloaded.bin
revyl computer files stat "$C1" notes.txt --json
revyl computer upload "$C1" build.tgz app/build.tgz --json
revyl computer download "$C1" app/dist.zip dist.zip --json
revyl computer permissions set "$C1" --app /Users/computer/workspace/MyApp.app accessibility=allow screen_recording=allow
revyl computer process list "$C1" --json
revyl computer process inspect "$C1" "$HANDLE" --json
revyl computer process terminate "$C1" "$HANDLE" --json
revyl computer operation get "$C1" "$O1" --json
revyl computer report "$C1" --format json
revyl computer report "$C1" --format atif
revyl computer report "$C1" --format performance
revyl computer report "$C1" --format performance --json
revyl computer report "$C1" --format performance --watch --interval 5s --timeout 10m
revyl computer report "$C1" --format performance --watch --json
revyl computer export "$C1" --format harbor
revyl computer export "$C1" --format harbor --out ./computer.zip
revyl computer stop "$C1" --json
```

`revyl computer list` and `revyl computer get` show **Hardware**, the class of
Mac host serving the computer as chip and memory (for example `m4-pro-24gb`);
`--json` carries it as `host_sku`, with `host_local_model` true when that host
also runs its own local vision model and so leaves the computer less memory.
The host records it when it takes the computer, and it stays the same for that
run. A computer that started on a host that didn't report one shows
`unknown`; one not placed yet shows nothing. `get` also shows **SKU**, the
serving host's SKU as `create --sku` names it (for example `m5-pro-48gb`, or
`m5-pro-48gb-inference` for a host running its own vision model); `--json`
carries it as `sku` on `get` and on each computer `list` returns, null until
the computer is placed.

On an active Mac with a recent guest disk reading, `revyl computer get`
shows a **Disk** row (such as `28.4 GiB free of 50.0 GiB`,
with `(low disk)` below 10 GiB) and `--json` carries `disk_space` (`free_bytes`,
`total_bytes`, and `low_disk`). When `low_disk` is true, human output prints a
warning to stderr so you can free space before builds, installs, or disk saves
fail. A missing `disk_space` means free space is unknown, not that there's
room on the disk. A Mac restored from an older save can still run a guest
that doesn't report disk space, even on an updated host.

A computer started from a saved disk or snapshot can be `active` while the rest
of that disk is still downloading to its host. Until it has loaded, `revyl
computer get` shows a **Disk loading** row and `--json` carries
`"disk_loading": true`. Commands run, but can be slow for up to about 10
minutes. Keep the computer running: a stop has to finish the download before it
can save, and a start on another host loads the disk again. The field is left out
once the disk has loaded, and when Revyl can't tell, as on a host that isn't
updated yet.

### Host SKUs

A SKU names a class of macOS host by chip and memory, such as `m5-pro-48gb`,
`m5-pro-24gb`, `m4-pro-24gb` or `m6-16gb`. A SKU ending in `-inference`, such
as `m5-pro-48gb-inference`, is a host that runs its own local vision model
(see [Local inference](#local-inference)), which leaves the guest less memory.
`revyl computer skus` lists the SKUs hosts serve right now, smallest guest
memory first, as a SKU / MEMORY / VCPU table of the memory and vCPUs a computer's
guest gets on each; a host that predates reporting them shows `-`. `--json`
prints the API's `{"skus": [{"sku", "memory_gib", "cpu_count"}]}`, leaving
out `memory_gib` and `cpu_count` when unknown; `skus` is `[]` when no host
advertises one.

`revyl computer create --sku SKU` (macOS only) places the computer only on a
host of that SKU, so its guest gets that SKU's memory and vCPUs. The CLI checks
the SKU's shape before sending anything. Without `--sku`, create places the
computer on any host. A persistent computer created
with `--sku` keeps that SKU on every `revyl computer start`, which has no SKU
flag. The SKU changes placement only: billing is the same as for any other
computer.

| Refusal | HTTP | When | What to do |
| --- | --- | --- | --- |
| `sku_unsupported` | 422 | No host serves that SKU. The refusal lists the SKUs hosts serve now, and the CLI prints them. | Pick one from `revyl computer skus`, or omit `--sku`. |
| `sku_unavailable` | 409 | At most one host of that SKU could run this computer, and it isn't free right now, on create or on a persistent computer's start. | Retry later, or create with another SKU from `revyl computer skus`. |

Neither refusal creates or starts anything. When several hosts of the SKU could
run the computer and all are busy, the create or start waits, `starting`, up to
two minutes for one to free up; Revyl never places it on another SKU. If none
does, the computer ends `failed` with `failure_reason` `no_host`, and a
persistent computer is `stopped` again with its disk unchanged. A persistent
computer's start waits for the Mac holding its disk before it waits for any
host of the SKU, so it can take about four minutes to end. The wait takes one
of your organization's device slots and isn't billed. `revyl computer stop`
ends it.

Create uses `--os macos`, the default, so a bare `revyl computer create`
starts a Mac; it takes an optional proposed `--id`; otherwise it
generates C1 once. Create returns as soon as the computer is recorded, usually
still `starting`. Add `--wait` to return only once it is `active` and accepts
operations: the CLI re-reads the computer every 250 ms and prints the report
the way create does. `--wait-timeout`
(default 3m, 1s to 30m, only with `--wait`) counts from the create request; it
was `--timeout` before `--timeout` became the lifetime, and create refuses
`--wait` with `--timeout` but no `--wait-timeout` before creating anything. A
computer that ends instead of becoming active exits non-zero and names its
state and release (`failed` and `owner_lost` exit 125, others 1); one still
starting at the timeout exits 124 and keeps starting, so read it with `get` or
stop it. `--session-profile NAME`, described in
[Session profiles on a computer](#session-profiles-on-a-computer), runs a
profile on the computer before create returns. `--display WIDTHxHEIGHT` sets the screen size in pixels for the
computer's lifetime: an even width from 800 to 1920 and an even height from 600
to 1080, default 1280x800. Pick the size of the pane you view it in to avoid
letterboxing; a non-default size always boots a fresh VM, so it starts slower
than the default. When no host can apply a display size yet, create returns
`display_unsupported` (HTTP 409) without creating anything; omit `--display` to
start at the default. `stop` waits up to a minute for a pending release and evidence to
settle, re-reading the computer every second, so stopping a computer that is
still starting exits 0 once its release is confirmed. A stopped computer whose
release reads `unknown` before its lifetime ends is still settling, because
Revyl keeps retrying its cleanup until then, so `stop` waits for it the same
way. A computer stopped
before it started reads `stopped` with no start time. Other commands require
C1 explicitly. `exec` requires `--`
before structured argv and never invokes a local shell. `--stdin -` and
`files write --from -` read bounded stdin. Process handles are run-owned, not PIDs.

`revyl computer` with no arguments prints the running computers among the
newest 25 and their counts by state; when none of those is running but older ones exist, it says older ones may still run. It adds a pointer to `list --limit 100` when there are more, or help when you're signed out; `--json`
prints the same page as `list --json`. `list` prints the organization's newest
computers with their state, newest first (`--limit 1..100`, default 25), and a
footer counting them by state. `get` prints the computer's state, a count of its
steps by outcome and its last 20 steps as a table, cutting commands at 80
characters; `--full` prints every step and whole commands, and `--json` prints
the full detail instead. Human output from the bare command, `list`, `create`
and `get` suggests next commands on stderr: driving an active, ready computer,
waiting on one still starting or running its session profile, stopping one that
still holds a device slot, and `create` only when nothing else applies. With `--json`,
a failure prints `error`, plus `error_code` when the refusal named one (for
example `computer_limit` or `forbidden`). An unknown flag names the flag and
exits non-zero; a bad flag value names the flag, never the value. `hosting` prints the app-session platforms the computer can host now, how many
at once and how many it holds now, any advertised iOS simulator models, and the
simulator an iOS start without `--device-model` gets; it is empty until the
computer is running. `sessions` lists the app sessions hosted inside the computer, newest
first (`--limit 1..100`, default 25), and after the table why each ended one
ended when Revyl recorded a reason, such as `Computer stopped`.

There is no active-computer setting, provider/image/TTL selector or recursive
sync in this family; [SSH](#ssh) gives an interactive terminal and `rsync`. An ordinary computer has
no snapshot; snapshots name the saved disk of a
[persistent computer](#persistent-computers). Existing `revyl device`
commands still target native session IDs independently.

### Session profiles on a computer

From an app's checkout, `create --os macos` runs the checkout's
`session.default_profile` on the Mac once the computer is running, and
`--session-profile NAME` runs that profile instead; `none` runs none. Like
`revyl test run`, create sends the profile's definition and script file from
the checkout, uncommitted changes included (at most 64 KiB), with the
checkout's `project.id`; a script name with no `.revyl/scripts/` file is a
Library Script, which Revyl reads itself. `--from-checkout=false` has Revyl
read the script from Git, and the profile, or the project's default, from the
project's `.revyl/config.yaml` in Git, or from its last `revyl config push`
when its configuration isn't managed in Git. Outside a checkout, or in one
without a default, create runs no profile. The flags need `--os macos`.

The computer checks the repository out for `requires_repository_checkout`,
and reads a script that comes from Git, at the commit `--commit` names, else
at the head of `--branch`, else of the checkout's Git branch, else of the
repository's default branch; `--commit` and `--branch` can't be combined.
`--commit` sends a full commit SHA as is. A short SHA or a tag, annotated or
not, is resolved by the checkout's Git to the commit it names, and create
prints `--commit COMMIT is commit SHA`.
A short SHA or tag the checkout's Git doesn't have fails the create before it
starts anything: `--commit COMMIT isn't a commit or tag in this checkout's
Git; fetch it into the checkout, or pass the full commit SHA`.

A computer never swaps the requested commit or branch for another. When the
repository doesn't have the commit, create starts nothing and prints Revyl's
`repository_commit_not_found` refusal, `Commit SHA is not in REPOSITORY on
github; push it, or start from a commit the repository has`; a branch it
doesn't have gets `repository_branch_not_found`, `Branch "BRANCH" is not in
REPOSITORY on github; ...`, the checkout's own Git branch included. When
Revyl can't read the commit or branch right now (a provider rate limit or lost
access), create starts nothing and prints which repository it couldn't read;
retry it.

A profile implies `--wait`, with `--wait-timeout` defaulting to 10m. Create
returns once the profile has succeeded, and the human output adds
`session_profile=succeeded`. Until then the computer refuses commands and
screen control, and `revyl computer exec` says it is still running its session
profile. When the profile fails, Revyl stops the computer; create prints
`session profile NAME failed: REASON; Revyl stopped the computer` and exits 1.
A profile still running at the timeout makes create stop the computer and exit
124. When the backend can't run profiles yet, create starts nothing and says to
pass `--session-profile none`. Other refusals, such as a profile the project
doesn't define, print Revyl's sentence.

[Session profiles in a Revyl computer](https://docs.revyl.com/devices/session-profiles#on-a-mac-computer)
describes where and how the script runs, which outputs apply, how the
repository is checked out, and how Git in the checkout keeps reading the
repository while the computer runs. App sessions started inside the computer
still run no profile.

### Command user and home directory

On macOS, commands run as the `computer` account, not root. Each
`exec` starts in `/Users/computer/workspace` with `HOME` set to that same
directory. Relative file-operation paths also start there: `notes.txt` means
`/Users/computer/workspace/notes.txt`, not `/Users/computer/notes.txt`.
The workspace's `Library/Keychains` is a link to the account's login keychains,
so an app started from `exec`, such as Chrome, finds its keychain instead of
asking for one.

While `computer` is logged in to the desktop, which it is unless you turn
automatic login off, a computer started from a current image runs each `exec`
command inside that desktop session. Screen & System Audio Recording,
Accessibility, and Automation of System Events, Finder, TextEdit, Safari,
Terminal and Chrome for Testing are already allowed for those commands, so
`screencapture`, screenshot tools, AppleScript UI scripting through System
Events and accessibility automation run without a permission prompt:

```bash
revyl computer exec "$C1" -- screencapture -x /Users/computer/workspace/screen.png
```

`DYLD_*` variables you pass with `--env` don't reach a command in the desktop
session. A computer from an older image, including a persistent computer whose
disk was saved before this change, runs `exec` commands outside the desktop
session: they can't capture the screen or drive the UI, and command-line tools
such as `security` don't see the login keychain. To run one in the desktop
session there, wrap it in a shell like this:

```bash
revyl computer exec "$C1" -- /bin/zsh -lc \
  'sudo -n launchctl asuser "$(id -u computer)" sudo -n -u computer -H security list-keychains'
```

This relies on passwordless `sudo`; on a computer without it, `sudo -n` stops at
once with "a password is required".

`PATH` ends with Homebrew's `/opt/homebrew/bin` and
`/opt/homebrew/sbin`, and `computer` owns `/opt/homebrew`, so
`revyl computer exec "$C1" -- brew install hello` works without `sudo`.

Git saves no credentials by default. Xcode's and Homebrew's git normally keep
HTTPS credentials in the login keychain through the `osxkeychain` helper. Once
that keychain is locked, the helper waits on a password dialog that an `exec`
command has no one to answer, so `git fetch` or `swift package resolve` stops.
A computer from a current image sets an empty `credential.helper` in
`/etc/gitconfig` and `/opt/homebrew/etc/gitconfig`, so git asks no helper and a
fetch that needs a credential fails at once. The checkout a session profile
with `requires_repository_checkout: true` leaves at `$HOME/<repository name>`
is the exception: its own `.git/config` has a Revyl credential helper that
reads that repository while the computer runs, as
[Git in the checkout](https://docs.revyl.com/devices/session-profiles#git-in-the-checkout)
describes. For anything else, pass the token with each command, or pick a
helper that shows no dialog:

```bash
revyl computer exec "$C1" -- git config --global credential.helper store
```

`store` keeps the token in plain text in `.git-credentials` under `HOME`, so it
stays on a persistent computer's disk and in its snapshots. A persistent
computer whose disk was saved before this default keeps the keychain helper;
`git config --global credential.helper ''` turns it off there. Other commands
that read a locked login keychain, such as `security find-generic-password` or
`codesign` with a keychain identity, show the same dialog and wait.

A Terminal opened on the desktop uses the same account but its login home is
`/Users/computer`. It does not inherit an `exec` process's environment or working
directory. To use the same files from that Terminal, run
`cd /Users/computer/workspace`. Tools that store configuration under `$HOME`
can still use different state; when needed, run that tool in Terminal with
`HOME=/Users/computer/workspace`. Changing directory alone does not change
`HOME`, and changing either value in one `exec` does not persist into the next.

macOS loads a LaunchAgent at login only from the account's
`/Users/computer/Library/LaunchAgents`. One written from `exec` to
`$HOME/Library/LaunchAgents` lands in the workspace and never loads, so write
the plist to the account path and load it with
`launchctl bootstrap gui/$(id -u) /Users/computer/Library/LaunchAgents/<name>.plist`.
The CLI warns when an `exec` names `Library/LaunchAgents` anywhere else.

### Administrator access

On macOS the `computer` account is an administrator with the password `revyl`.
Enter `computer` and `revyl` when macOS asks for an administrator's name and
password, for example to allow Screen & System Audio Recording or Accessibility
for an app in System Settings, or to install a package.

`sudo` needs no password:

```bash
revyl computer exec "$C1" -- sudo installer -pkg MyApp.pkg -target /
```

If `sudo` says a password is required, give it `revyl` on stdin with
`sudo -S`, since `exec` has no terminal:

```bash
printf 'revyl\n' | revyl computer exec "$C1" --stdin - -- sudo -S installer -pkg MyApp.pkg -target /
```

Root inside the computer doesn't change its network limits, which the host
enforces outside the VM. Root can stop Revyl's agent in the computer, and that
ends the computer's screen stream and recording.

Each computer is a fresh copy of the image and is deleted when it stops, so
administrator changes never carry over to another computer. A
[persistent computer](#persistent-computers) is the exception: it keeps
its disk, administrator changes included, across stop and start.

### Keep automatic login on `computer`

Revyl shows the screen and runs iOS and web app sessions in the `computer` account's desktop, so
leave automatic login set to `computer` and its password set to `revyl`. If either changes, a saved
computer still starts, but it takes a few minutes longer, and only commands and files work. To
repair it, set both back, then stop and start the computer:

```bash
revyl computer exec "$C1" -- sudo dscl . -passwd /Users/computer revyl
revyl computer exec "$C1" -- sudo sh -c "umask 077; printf '\017\354\044\132\276\274\335\352\243\271\037\175' > /etc/kcpassword; defaults write /Library/Preferences/com.apple.loginwindow autoLoginUser computer"
```

The second command writes `revyl` in the form macOS keeps the automatic login password in.
`sysadminctl -autologin set` can't do it here: it prints `SACSetAutoLoginPassword error:22` and leaves
the old password in place.

### Restart macOS inside a computer

On an updated Mac host, a computer survives a restart of its macOS, such as
`sudo shutdown -r now`. It keeps its ID, files, session and expiry, and stays
`active`. While it restarts:

- `revyl computer get` shows a **Restarting** row, and `--json` carries
  `restarting_since`.
- A command that was running ends as `unknown` with `lost_ack` and
  `"termination":"confirmed"`: it may have run only in part.
- A new command is refused with `computer_restarting` and isn't run. Retry it
  after the `Retry-After` wait.
- The screen can't be opened or controlled. It comes back by itself, and you
  take control again if you had it.
- Running programs, open windows and unsaved work are lost, and app and web
  sessions inside the computer end. Start new ones once it is back.

A computer that isn't back within 5 minutes ends with `guest_restarted`. One
still loading its saved disk gets longer. A shutdown from inside, such as
`sudo shutdown -h now`, also ends the computer. A persistent computer keeps its
disk either way.

On a host that hasn't been updated yet, a restart ends the run, usually as
`host_unavailable`.

Turning on FileVault and installing macOS updates inside a computer aren't
supported: FileVault stops macOS at an unlock screen that Revyl can't get past,
and an update can take longer than Revyl waits.

### App privacy permissions

An app you install yourself starts with no macOS privacy permissions, so
launched on its own (`open MyApp.app`, Finder or the Dock) it can't read the
screen or drive the Mac, and macOS asks a person to allow it. `permissions set`
grants them up front:

```bash
revyl computer upload "$C1" MyApp.zip MyApp.zip
revyl computer exec "$C1" -- /usr/bin/ditto -x -k MyApp.zip .
revyl computer permissions set "$C1" --app /Users/computer/workspace/MyApp.app \
  accessibility=allow screen_recording=allow microphone=allow
revyl computer exec "$C1" -- /usr/bin/open /Users/computer/workspace/MyApp.app
```

Each argument is `name=value`: `accessibility`, `screen_recording` or
`microphone`, set to `allow`, `deny` or `unset`. `--app` is the absolute
path of a `.app` bundle inside the computer. Copying an app into
`/Applications` instead needs `sudo`. The computer keys each grant by
the app's bundle identifier and binds it to the app's code signature, so it
holds however the app is launched, a rebuild signed by the same Developer ID
keeps it, and a different app that reuses the identifier gets nothing. An
ad-hoc signed app's grant holds only for that exact build, so sign the app to
keep it across rebuilds. Unsigned apps, Apple's apps and Revyl's own agents are
refused. A Screen Recording grant also answers macOS's private window picker
alert for the app, so a capture shows no prompt.

Outside `/Applications`, macOS keeps that answer by the app's path: updating the
app in place keeps it, but set the permission again after moving the app. An app
path containing `#` or `?` still shows the alert.

Changing an app's Screen Recording permission ends every screen capture already
running inside the computer, another app's included; a ScreenCaptureKit stream
stops with error -3805 and can start again right away. Setting the value it
already has ends nothing. Revyl's live screen, recording and screenshots come
from outside the computer and continue. A change can take about 10 seconds longer
when a capture started just before it.

`status` is `applied` when the computer read every permission back as asked,
`refused` (`reason` `app_not_found`, `app_refused`, `app_unsigned` or
`signature_invalid`) when it changed nothing, or `failed` (`grant_failed`,
or `grant_uncertain` when the outcome is unknown); the result also names the
`bundle_id`, the signer's `team_id` and whether the app is `adhoc_signed`.
The command exits 1 unless it applied. It runs as one exec in the guest
through `sudo`, so it needs the same access as `exec` and shows in the
computer's Activity as that command, with the app and permissions; a Linux
computer refuses with `invalid_request`, and an older backend answers HTTP 404.
The grant lives on the computer's disk, so set it once on a
[persistent computer](#persistent-computers), or in a snapshot, and every
start keeps it; a computer that isn't persistent needs it again each run.

### Safari WebDriver

On macOS, Safari's WebDriver is on for the `computer` account: `safaridriver`
runs in the computer's desktop session and listens on port 4444 of the guest's
loopback only (`127.0.0.1` and `::1`). A WebDriver client running in the computer, for example one started with
`exec`, opens Safari at `http://127.0.0.1:4444` with no setup. The port has no
authentication, so any process in the computer can drive Safari as `computer`
through it.

### Working directory, environment and long commands

`--cwd DIR` runs the command in `DIR`, absolute or relative to the workspace.
`--env NAME=VALUE` sets a variable over the default `PATH` and `HOME`; `--env NAME`
copies your local `NAME` so its value never appears on your command line. Both
apply to that one `exec` only. Steps, `get`, reports, logs and analytics record
neither the directory nor any variable; `command_display` shows argv only.

`exec --timeout` accepts up to `60m`. The CLI waits that long plus 30 seconds.
If you interrupt it or the connection drops, the command keeps running: read its
result with `operation get C1 O1` (exit 75 while it is still running), see it
in `process list` and stop it with `process terminate`. Nothing replays it.
While it runs, `files read` and `files stat` answer beside it, so you can follow
a log it writes. Up to 8 execs run at the same time on one computer; a ninth
waits until one ends, and on a host that predates concurrent execs each exec
waits for the one before it. A file write waits until no exec is running, because the
computer runs a write only while no exec runs; `upload` and `download` run as an exec, so they
move files beside a running command. On a Linux computer with older saved software, a file write
also waits until typed text or a held key ends. The wait counts toward the command's `--timeout`. A command
whose timeout passes while it waits never starts: `exec` and `files` exit 124 with "Command never
started", and the JSON result is `timed_out` with `"termination":"confirmed"` and
`"queued":true`. A command also ends this way, without waiting for its timeout,
when the check made before the command is sent gets no answer from the computer's
host, or the host doesn't find the computer running. The computer itself ends if
its host no longer has it, or stays unreachable. In each case the command wasn't
sent and nothing ran, so retrying it is safe. A command whose process
the computer can't confirm killed after its timeout, such as one stuck reading a
disk that is still being restored, ends `timed_out` with `"termination":"unknown"`;
the computer keeps running and kills it once it can. On a computer started from
a disk saved before this, such a result ends the computer. Buffered exec output
keeps only the first 1 MiB, so send a long build's output to a file and read the
end of it, for example `-- /bin/zsh -lc 'make test > test.log 2>&1; status=$?; tail -n 200 test.log; exit $status'`,
or stream it.

One run of a computer takes at most 8,092 commands and file operations. `exec`,
`files`, `process`, `upload` and `download` all count, and a `download` counts twice.
For the last 1,000, each command prints how many are left on stderr, and API
responses carry the number in `X-Revyl-Computer-Operations-Left`. Download the files
you need then. A `download` takes one file, so pack a folder into one archive first,
for example `-- /usr/bin/tar -czf out.tar.gz out`. At the limit, commands are refused
with `operation_limit` (HTTP 429). `files read`, `files stat` and `download` still
work for up to 100 more file operations, enough for 50 downloads, and then only the
screen and app sessions do. Listing a Mac window's elements with `ax`, and clicking or
typing by their refs, are commands too: past the limit, take a screenshot and give a
point. A computer started from an old saved disk can reach its
limit sooner and keeps none for downloads. Stopping a persistent computer
and starting it again keeps its files and starts the count over; `extend` and
restarting its operating system don't. Any other computer loses its files when it
stops, so continue on a new one.

When stdout is a terminal and `--json` is not set, `exec` streams: stdout and
stderr print to their own streams as the command writes them, followed by the
same `operation_id=... outcome=... evidence=...` line and exit code as a buffered
exec. `--stream` streams anyway, for example into a pipe; `--no-stream` waits and
prints the output once the command ends, as `exec` does by default when stdout is
not a terminal or `--json` is set. `--stream --json` prints each stream event as
one JSON line as it arrives: `{"type":"output","stream":"stdout","data":"..."}`
(`stderr` for stderr; `data` is padded URL-safe base64), `{"type":"heartbeat"}`
while the command prints nothing, then a final
`{"type":"result","response":{...},"output_truncated":false}` holding the
operation result, or `{"type":"error","detail":"<code>"}`. The exit code follows
the result as in buffered mode.

A streamed exec takes up to 1,048,576 bytes (1 MiB) of `--stdin` and streams up
to 64 MiB of output. Output past that, or more than the connection keeps up with,
is dropped: `output_truncated` is `true`, and without `--json` a note on stderr
says so. Streamed output is not stored, so reading the operation later with
`operation get` returns its outcome and exit code with empty stdout and stderr.
If the connection breaks before the result, as when a Revyl backend restarts,
the command keeps running: the CLI reads its result by operation ID until it
ends, then reports it as above with `output_truncated` `true`, since output
after the break is not delivered. If that read can't confirm the outcome either,
the CLI exits with an error naming the `operation get` command that reads it. A
stream that ends with an `error` event exits 1 with that code. A stream refused
at its start with an HTTP 5xx status and no error code also names that
`operation get` command, since the command may have started. A backend or
computer that can't stream yet makes the CLI run the exec buffered instead,
printing its usual output (with `--json`, the single operation result); when `--stdin` is larger than buffered exec accepts,
the CLI stops with an error instead and nothing runs.

Run long work as one long `exec`. Don't rely on a process you start in the
background with `&` or `nohup` to keep running after its `exec` returns. A
command still running when the computer reaches its 120-minute end ends
`timed_out`.

A computer whose host predates these options refuses `--cwd`, `--env` and an
exec timeout over `5m` with `exec_options_unsupported` (HTTP 409) and runs
nothing. Run the same command through a shell instead, for example
`-- /bin/zsh -lc 'cd app && CI=1 make test'`.

`files write` takes 65,536 bytes per call. To move a larger file, use
`upload` and `download`, which stream up to 1 GiB through Revyl's storage
instead of the operation request:

```sh
revyl computer upload "$C1" build.tgz app/build.tgz
revyl computer upload "$C1" more.log logs/run.log --append
revyl computer download "$C1" app/dist.zip dist.zip
```

`upload` creates missing directories and replaces the remote file, or adds to
its end with `--append`; an append writes a new copy and swaps it in, so an
interrupted append leaves the file as it was. Both refuse a path through a
symlink with `access_denied`, as the file commands do. `download` copies only a regular file and replaces the
local file only once every byte has arrived. Each runs as one exec operation
inside the computer, bounded by five minutes, and fails with an `error_code`
such as `not_found`, `too_large`, `transfer_failed`, `size_mismatch` or
`timed_out`; a timeout exits 124. The CLI waits up to 10 minutes; a transfer
still running then also exits 124 and names its transfer ID, and an upload's
remote file is worth checking with `files stat` before a retry. An upload's staged copy is deleted once it
settles, and the CLI deletes a download's copy after fetching it. Revyl's
storage also expires abandoned copies automatically after about a day, as a
backstop rather than a deadline. Through the API, `POST
/api/v1/computer-runs/{id}/files/uploads` returns a presigned `upload_url` for
an exact `size_bytes`; `PUT` the bytes there, then `POST
.../files/uploads/{transfer_id}/commit` with `path_b64` and `append`. `POST
.../files/downloads` with `path_b64` answers a `download_url` once the transfer
succeeds; `DELETE .../files/downloads/{transfer_id}` when the bytes are
fetched. A transfer still running answers `state: pending`; read it with `GET
.../files/uploads/{transfer_id}` or `GET .../files/downloads/{transfer_id}`
until it settles. Presigned URLs are credentials: keep them out of logs.

## Persistent computers

Persistent computers are included in paid plans. In an organization on the Free
plan, create, start and snapshot save are refused with
`persistent_computers_not_enabled` (HTTP 403); upgrade the organization's plan
to use them. An organization keeps at most 100 snapshots unless Revyl raised
its limit.

An ordinary computer is deleted when it stops. A persistent computer keeps its
whole disk instead, so it can start again later under the same ID with your
files, Homebrew installs, repositories, LaunchAgents, simulators and other
system changes in place. A persistent computer runs macOS or Linux, and a
computer created from a snapshot runs the OS of the snapshot's computer.
[Persistent computers](https://docs.revyl.com/computers/persistent) has a
quickstart and guides for coding agents, CI from a snapshot and troubleshooting.

```sh
revyl computer create --persistent --os macos --wait --json
revyl computer stop "$C1" --wait
revyl computer list --persistent
revyl computer start "$C1" --wait
revyl computer start "$C1" --timeout 8h --display 1440x900 --wait
revyl computer delete "$C1" --yes
```

### Lifecycle

| State | Meaning |
| --- | --- |
| `starting` | A run is booting from the computer's disk. |
| `running` | The run is active and accepts operations. |
| `stopping` | The run is ending and its Mac is saving the disk. |
| `stopped` | The disk is saved and nothing runs. |

`create --persistent` works like any create: the same `--wait`, `--timeout`,
`--display`, `--inference` and `--sku` flags apply, and the ID it prints is the
computer's ID for life. A computer created with `--sku` starts on a host of
that SKU every time (see [Host SKUs](#host-skus)). Commands that take a computer ID, such as
`exec`, `files`, `process`, `operation get`, the screen commands, `report`,
`sessions` and `extend`, accept it and act on the current run; on a persistent
computer, `get` adds a `persistent` object with
its state, `run_session_id`, `saved_at`, `durable`,
`saved_disk_expires_at` and, only when it applies, `save_status`. With `--json` these fields are only under
`persistent` (`.persistent.durable`, not `.durable`), and `list --persistent`
returns the same object for each computer. The top-level `state` and
`failure_reason` of `get` describe only the current run, the one
`persistent.run_session_id` names: a start that never became active leaves that
run `failed` while the computer is `stopped` on its disk. Use `persistent.state`
to decide whether to start, stop or snapshot a persistent computer. Such a
run's `failure_reason` is `restore_failed` when its Mac couldn't load the
saved disk (start it again), `host_start_failed` when its Mac couldn't start
it for another reason (start it again), `control_plane_failed` when Revyl
couldn't connect to the computer its Mac started (start it again), or
`retried` when Revyl started the computer again in a new run in its place, so
the computer itself is fine; `list` and the Sessions page leave such a run out
and show only the run that replaced it. A run that went active and then failed reads
`host_unavailable` when its Mac stopped answering, `guest_restarted` when the
computer was shut down from inside, or restarted and didn't come back (see
[Restart macOS inside a computer](#restart-macos-inside-a-computer)),
`guest_profile_escape` when Revyl ended it because a program in a Linux
computer ran outside the limits every program there runs under, so that run's
changes were not saved (contact support), `command_unanswered` when a
command was sent to it and it never answered, `vm_exited` when the
computer's virtual machine stopped on its own, `lazy_source_unavailable`
when its Mac was still loading the saved disk and couldn't reach storage for
minutes, or `connection_lost` when Revyl lost its connection to the computer;
start it again. A run that went
active, failed or `stopped`, reads `disk_not_saved` when its Mac couldn't
save the disk at its end, so the computer is back on its last save without
that run's changes. Any other run that stopped has no `failure_reason`.

`stop` ends the current run and saves the disk on the Mac it runs on.
From the stop on, the run reads `closing` until it ends. A stop while the Mac
is still loading the computer's saved disk stops the virtual machine, then
finishes loading the disk so the save is whole before it confirms the save.
Without `--wait` it returns while the computer is still `stopping`;
`stop --wait` returns once the save is confirmed and prints
`computer_id=… state=stopped run_session_id=… saved_at=… durable=false`, with
`saved_disk_expires_at=…` added when the save has an end.
`--wait-timeout` (default 10m, 1s to 30m, only with `--wait`) bounds that wait;
a computer still stopping then exits 124, and its disk stays on its Mac.
Stopping a computer that is still starting ends that start and leaves its disk
as it was; `stop --wait` waits for that start to end too and exits 0 once the
computer is stopped, or 124 if it is still ending its start at `--wait-timeout`. Reaching the end of a run's lifetime also stops the computer and
keeps its disk. A persistent run starts saving 3 minutes before its
`expires_at`, so a run lasts about 3 minutes less than its lifetime, and a
persistent create or start with a `--timeout` under 9m, which covers that
save and a slow start, is refused with `invalid_request` naming that minimum. Give
each run a lifetime of at least several minutes, or extend it with
`revyl computer extend`.

A save is on its Mac first, and Revyl then copies it off that Mac at a capped
rate of about one minute per GB the disk changed since its last copy, so a
save with several GB of new data takes 10 minutes or more. `list --persistent` shows a stopped computer as
`stopped (saved on host)` until the copy is done and `stopped (saved off host)`
after; with `--json`, `durable` is `false` and then `true`. Until then, losing
that Mac loses the save. When the computer's guest didn't confirm syncing its
disk at a stop, its Mac keeps the disk as it was and `persistent.save_status`
reads `kept_unsynced`: that save may miss the guest's last writes. It stays
until a later save replaces that one, and is absent for any other save. `get` and
`list --persistent` say it in words, such as `stopped (saved on host …, kept
without the guest's final sync, may miss its last writes)`, and print any value
this CLI doesn't know as it is.

`start` boots a stopped computer from its saved disk as a new run: the computer
ID stays, the run gets a new `run_session_id`, and the serial number and
hardware UUID are the ones the computer had before. Memory and running
processes don't survive a stop, so a start is a cold boot. `start` takes
`--display` and `--timeout` (9m up to the server's cap, 72h today; default 2h) for the new run, as create
does, and `--wait` with `--wait-timeout` (default 20m, 1s to 30m); a computer
still starting at that timeout exits 124 and keeps starting. A start goes to
the Mac that holds the save while it is online. When that Mac is offline or
already runs another computer, a save that is off host starts on another Mac at
once, which takes longer because the disk is restored first; a save still only
on its host waits like a create for that Mac, and can't start while it is
offline (`saved_disk_unavailable`). If a start never
becomes active, the computer is stopped again with its disk unchanged and
`start --wait` exits 1. Starting a computer that is already starting or running
returns its current state with `already_running=true` (and `"already_running": true`
in `--json`) and prints a warning to stderr noting that no new run was started and
another caller or agent may be using it; starting a stopped computer returns
`already_running=false`. A start counts against your device slots and
long-computer limit like a create.

`delete` removes a persistent computer and its saved disk for good. It asks
for confirmation in a terminal; pass `--yes` otherwise. A running computer is
stopped first, without saving its disk; a Mac still loading the saved disk
stops loading it. A Mac running an older runtime saves the disk as any stop
does, and that save is deleted too. Deleting a computer again prints the same
`state=deleted`. Snapshots of the computer stay; each keeps the save it names
until you delete the snapshot.

A saved disk is kept until you delete the computer; Revyl doesn't delete a
stopped persistent computer on its own. Some saves still have an end: one made
by an older Mac runtime ends 30 days after it was made, and one whose stop could
not finish preparing the disk keeps the end of the disk it started from. In its
last 72 hours such a save can't start (`saved_disk_expired`); delete the
computer and create a new one. `saved_disk_expires_at` is when that begins: it
shows in the `SAVE EXPIRES` column of `list --persistent`, the `Save expires`
row of `get`, and the `start` and `stop` lines. A computer created from a
snapshot that hasn't saved its own disk yet shows the snapshot's. It is empty
before a first save otherwise, and for a save that never ends. A persistent computer bills agent session time like
any other computer, only while a run is running. Its saved disk and snapshots
bill as [storage](#storage-pricing).

If persistent computers are turned off for your organization, `list --persistent`,
`snapshot list`, `snapshot get` and both deletes keep working, so you can still
clean up what you saved.

### Names and labels

A persistent computer can have a name, so scripts and agents find the same Mac
again without keeping their own map from names to IDs. A snapshot is a
different thing: `--from-snapshot` creates a new computer, while a name
addresses the live computer and its latest disk.

```sh
revyl computer create --persistent --name build-mac --label owner=e2e --label run=41 --wait
revyl computer start build-mac --wait
revyl computer get build-mac
revyl computer stop build-mac --wait
revyl computer rename build-mac ci-mac
revyl computer rename ci-mac --clear
revyl computer list --persistent --label owner=e2e
revyl computer delete build-mac --yes
```

- **Names** are 1-64 letters, digits, `.`, `_` or `-`, start with a letter or
  digit, are never a UUID, and are never `persistent` or `snapshots`. A name is
  unique among your organization's live computers: a create or rename to a name
  another live computer holds is refused with `computer_name_taken`, and
  deleting a computer frees its name. So does a create that never gets a Mac,
  which leaves nothing to start. `create --name` and `rename` set it;
  `rename --clear` removes it. Computers created before names existed have none
  until you rename them.
- **Where a name works:** every `revyl computer` command that takes a
  computer's ID also takes its name, such as `start`, `get`, `stop`, `delete`,
  `rename`, `exec`, `files`, `upload`, `download`, `process`, the screen
  commands, `extend`, `tunnel`, `ssh` and `snapshot save`, and acts on the computer's
  current run as the ID does.
  `start`, `delete` and `rename` send the name to the API; the others first
  look the name up with `list --persistent --name`. The hosted MCP's
  `screenshot` and `computer_action` tools take `computer_name` in place of
  `session_id`.
- **Labels** are up to 16 `KEY=VALUE` pairs given at create with repeated
  `--label`, each key and value written like a name. They can't be changed
  later. `list --persistent --label KEY=VALUE` shows only computers carrying
  every label given, and `list --persistent --name NAME` only the computer with
  that name.
- **Output:** `list --persistent` has a `NAME` column, and status lines add
  `name=…` and `labels=…`; with `--json`, `name` is null for a computer without
  one and `labels` is `{}` without labels.
- **Older servers:** a server that predates names refuses a name with
  `invalid_request`, and the CLI says to use the ID. A name lookup or list
  filter it ignores is reported as an error rather than acting on, or showing,
  another computer.

### Snapshots

A snapshot names a stopped persistent computer's current saved disk under a
name unique in your organization. It copies nothing, so it is ready at once.

```sh
revyl computer stop "$C1" --wait
revyl computer list --persistent        # wait for: stopped (saved off host)
revyl computer snapshot save "$C1" --name xcode-ready --description "Xcode 26, iOS 26 simulators, app repo built"
revyl computer snapshot list
revyl computer snapshot get xcode-ready --json
revyl computer create --from-snapshot xcode-ready --wait --wait-timeout 10m --json
revyl computer snapshot delete xcode-ready --yes
```

`snapshot save C1 --name NAME` needs a computer that is `stopped` and whose save
is off host. A name is 1 to 64 letters, digits, `.`, `_` or `-`, starts with a
letter or digit, and can't be a UUID. A deleted snapshot's name can be used
again. The snapshot keeps the save it named: later starts and stops of the
computer don't change it, and neither does deleting the computer.

`--description TEXT` (`-d`) is optional and tells your team what the snapshot
holds. It is trimmed, may be up to 500 characters, and a blank one counts as
none. A snapshot keeps the description it was saved with; it can't be edited
later. `snapshot get` prints it as `description="..."`, `--json` output carries
`description` (`null` when there is none), and `snapshot list` shows it in a
`DESCRIPTION` column, cut to one line of 60 characters, or `-` when there is
none.

`snapshot list` prints the organization's snapshots, newest save first
(`--limit 1..100`, default 25), with each one's ID, name, source computer,
`saved_at`, in `EXPIRES` when create from it stops working, and its description. `snapshot get` and `snapshot delete` take a
snapshot ID or name; `delete` asks for confirmation in a terminal and needs
`--yes` otherwise. Deleting a snapshot again by its ID prints the same
`state=deleted`; its name stops resolving once it is deleted, so deleting it
again by name answers `inaccessible`.

`create --from-snapshot S1` (an ID or name) creates a new persistent Revyl
computer whose disk starts as the snapshot's. It implies `--persistent` and
gets its own ID. Create as many
computers from one snapshot as you need; each is independent. A new computer
prefers the Mac that saved the snapshot, except while the snapshot's source
computer is starting or running there, which keeps that Mac. When the new
computer lands on another Mac than the one that saved the snapshot, its disk is
restored first and becoming active can take several minutes, longer than
create's default 3m `--wait-timeout`; a create still starting at its timeout
exits 124 and keeps starting, so pass a longer `--wait-timeout` or check it
with `get`.

What a computer created from a snapshot gets:

- **Carries over:** everything on the disk, including files, secrets stored in
  them, Homebrew installs, repositories, LaunchAgents, simulators, app data and
  the login keychain. Anyone in your organization who can create computers can
  use what a snapshot holds, so treat it like the secrets on it.
- **Doesn't carry over:** memory and running processes; the source's ID; and
  items in the data-protection keychain (Apple Account, iCloud, Internet
  Accounts and Safari's saved passwords), which are tied to the original
  computer's hardware identity.
- **May come up signed out:** many sites, Revyl's included, replace a browser's
  session token each time it is used, so once the source computer or another
  computer made from the snapshot has used that session, a new computer opens
  the site signed out. Sign in again, or create the computer with a session
  profile that signs in.

A snapshot lasts until you delete it, or until the save it names nears its
end: from `saved_disk_expires_at`, 72 hours before the save's `expires_at`,
create from it answers `snapshot_expired`. `snapshot save` and `snapshot get`
print both, and both are empty when the save has no end. Deleting a snapshot never
changes a computer already created from it.

### Storage pricing

Saved disks and snapshots bill at $0.04 per GB-month,
with no free allowance.
They're one line, Computer storage, charged to the same credit as computer
session time. A GB is 1,000,000,000 bytes.

- **What counts:** each persistent computer's current saved disk, plus the
  saves your snapshots keep. Each stored chunk counts once, even when several
  saves or snapshots share it. Revyl's base images, the sealed images every
  computer starts from, never count; a computer stores only the blocks it
  changed from its base image.
- **Snapshots:** a snapshot copies nothing; it keeps one save of its computer.
  A snapshot of the computer's current save adds nothing, and a snapshot of an
  older save adds the blocks that differ.
- **Measured:** once a day, in UTC. Each day adds that day's GB divided by the
  number of days in the month, so a month bills your average stored GB.
- **Where to see it:** Billing & Usage in the Revyl app shows Computer storage
  under the Sessions usage line, after macOS session minutes.
- **To reduce it:** `snapshot delete` the snapshots and `delete` the persistent
  computers you no longer need; they stop counting from the next daily
  measurement. A snapshot of a deleted computer keeps that one save until you
  delete the snapshot. Expired saves, past `SAVE EXPIRES` in
  `list --persistent`, stop counting too.

### Refusals

Without `--json`, the CLI prints the sentence below in place of the code; with
`--json`, `error_code` carries the code.

| Code | HTTP | When | What to do |
| --- | --- | --- | --- |
| `persistent_computers_not_enabled` | 403 | Your organization isn't on a paid plan. Create, start and snapshot save refuse; reads and deletes still work. | Upgrade the organization's plan. |
| `snapshot_limit` | 429 | The organization already keeps its maximum of snapshots. | Delete one you no longer need, then save again. |
| `computer_not_persistent` | 409 | `start`, `delete` or `snapshot save` named a computer created without `--persistent`. | Use `stop` for an ordinary computer; it is deleted when it stops. |
| `computer_name_taken` | 409 | `create --name` or `rename` chose a name another live computer in your organization has. Nothing is created or renamed. | Start that computer by its name, or pick another name. |
| `computer_not_stopped` | 409 | `snapshot save` on a computer that isn't `stopped`. | Run `revyl computer stop C1 --wait`, then save. |
| `saved_disk_not_durable` | 409 | `snapshot save` before the save is off host. | Wait until `list --persistent` shows `saved off host`, then save. |
| `snapshot_name_taken` | 409 | Another live snapshot in your organization has that name. | Pick another name, or delete the old snapshot first. |
| `saved_disk_unavailable` | 503 | The Mac holding the save is offline and the save isn't off host yet, or no Mac can start it right now. | The disk stays saved; start again later. |
| `run_conflict` | 409 | `start` while the last run is still finishing its save, up to a minute after a stop while the save is only on its Mac and that Mac is still finishing the stop, or while the save is only on its Mac and that Mac is paused until the save is copied off it. The API refusal carries `reason: previous_run_settling` and a `Retry-After`. | Start again after the time the CLI names, or check the computer with `get`. `start --wait` retries it itself, after each refusal's `Retry-After`, until its `--wait-timeout`. `delete` still works. |
| `saved_disk_expired` | 409 | `start` or `snapshot save` on a save in its last 72 hours. | Delete the computer and create a new one. |
| `snapshot_expired` | 409 | `create --from-snapshot` on a snapshot whose save is in its last 72 hours. | Save a new snapshot from a recently stopped computer. |
| `inaccessible` | 404 | No computer or live snapshot in your organization has that ID or name. | Check it with `list --persistent` or `snapshot list`. |

Create and start can also answer the refusals every computer can, such as
`computer_limit`, `lifetime_unsupported` or a billing
error; see [Bounds and output](#bounds-and-output). Organization Viewers can
list and read persistent computers and snapshots but get `forbidden` on every
change.

## Performance reports

`report --format performance` reads one page from cursor 0, up to 2,048 samples.
Human output shows the state, source, sample count and duration, followed by
latest/minimum/average/maximum CPU %, system memory %, disk read/write KB/s,
network in/out KB/s and desktop FPS. A measure without samples is shown as an em dash (U+2014).
`--json` prints the API report, including nullable measures, without rounding.

`--watch` follows new samples using the returned cursor, including the final
saved report after the computer ends. Human output prints one line per new
sample; `--json` prints one API page per line (JSON Lines), including empty pages.
State changes and other notices go to stderr. Samples arrive about every 5s.
`--interval` defaults to `5s` and accepts `2s..60s`; `--timeout` defaults to `10m`
and accepts `1s..2h`. Both flags require `--watch`, and all three flags require
`--format performance`.

The source is `live` while reading the running host, `saved` when reading its
retained samples, or `none` while no samples are available. An empty live report
says it is waiting for the first sample; an empty ended report says no performance
was saved. Watching exits 0 after a terminal state (`stopped`, `failed` or
`owner_lost`) and a saved read. If an ended computer has no saved samples, it
allows a 10s grace period before exiting 0. Reaching `--timeout` exits 124 with
`performance watch timed out`; Ctrl-C or context cancellation exits 130 with
`performance watch canceled`. Neither stops the computer. An API or output
failure exits 1.

## Control the screen

The `revyl computer` command group can capture and control a computer
run. Coordinates are pixels in the returned screenshot, not framebuffer
pixels: a 1920x1080 console is returned as 1280x720, so use `(640, 360)` for
its center. Actions return a fresh screenshot only when `--out` is supplied.
These commands use the same explicit computer UUID and never select an assigned
physical Mac.

```bash
revyl computer screenshot C1 --out shot.png
revyl computer screenshot C1 --zoom 100,100,900,600 --out detail.png
revyl computer click C1 --x 640 --y 360
revyl computer click C1 "the Save button"
revyl computer click C1 12.7
revyl computer move C1 --x 640 --y 360
revyl computer drag C1 --start-x 100 --start-y 100 --end-x 600 --end-y 400
revyl computer scroll C1 --x 640 --y 360 --direction down --amount 5
revyl computer type C1 --text-env PASSWORD
revyl computer type C1 12.20 "refund"
revyl computer select C1 12.20 "refund"
revyl computer key C1 --key cmd+space
revyl computer view C1 --terminal
```

`view --terminal` draws the live screen in your terminal pane and sends clicks,
drags, scrolling and typing to it; see [terminal-viewer.md](terminal-viewer.md).

`click` takes one target: words such as `"the Save button"`, an element ref
from [`ax`](#accessibility-elements) such as `12.7`, or `--x` and `--y`. The
target can also be given as `--target`. A target that is a bare
`<number>.<number>` token is always a ref; anything else is words.

With words, a plain left click on a computer created with `--inference`, whose
host runs the AX-first locate, picks the element from the window's
accessibility list and presses it (`AXPress`) when it is a native app element
that lists that action, or clicks the pointer there otherwise; it is never
pressed and clicked twice. An element inside web content (any page in Safari or
another app's web view) always takes the pointer, which is faster there than
`AXPress`; a ref click presses it either way.
Elsewhere, or when that finds nothing, Revyl takes a screenshot, finds the
described element on it and clicks there through the same click. The
result's `point` is where it clicked, in screenshot pixels. When the lookup reports no match, the click fails
with `screen_target_not_found` and nothing is clicked; `screen_target_unavailable`
means the lookup itself failed, and nothing is clicked either. The lookup can
still return a point for a look-alike, or for a target that isn't on the screen
at all, and then that point is clicked, so check `point` or the screenshot
when it matters.

`click` accepts `--button left|right|middle` (default `left`), `--count 1..3`
(default 1), and comma-separated `--mods shift,ctrl,alt,cmd`. `scroll` accepts
`--direction up|down|left|right`, `--amount 1..20` (default 3), and `--mods`.
`key --hold 0..5` holds a single chord for that many seconds.

`--text` and `--text-env` are mutually exclusive. The latter reads a local
environment variable and never prints its value. Text may be any Unicode,
including accented letters, CJK and emoji, up to 500 characters (code points)
and 1,500 UTF-8 bytes. Newline types Return and tab types Tab; other control
characters are refused. A refused text, or one the computer cannot type, fails
with `screen_text_unsupported` and types nothing.

`type C1 REF TEXT` types into the element a ref names: it is focused with the
cursor at the end of its text, then typed, and nothing is typed when the tree
does not show it focused (`screen_ax_not_focused`). `--replace` sets its
whole value to the text through the accessibility tree instead. A lone
argument that is a ref token is the ref, so type such text with `--text`.

`type` is not idempotent: sending the same text twice types it twice. Never
retry a failed `type` blindly; take a screenshot first to see what was typed.
`screen_input_uncertain` means Revyl sent the action but its answer was lost,
for example to a timeout or a dropped connection, so it may still be applied. Text with characters outside
printable ASCII types more slowly, up to about 28 seconds for long text.

On a Linux computer, `alt` is Alt and `cmd` is Super, and `key` refuses
`ctrl+alt` with F1 to F12 (`screen_key_unsupported`), which would leave the
desktop for a text console. Success means the desktop received every key, not
that the app used it, so take a screenshot when it matters.

On a Mac computer, Home, End, Page Up and Page Down do what they do on a Mac
keyboard: in most apps they scroll and leave the cursor where it is, and `shift`
selects. A Mac computer saved from an older image can't press them and answers
`screen_key_unsupported`; use `scroll`, or `cmd` with an arrow key.

One run can send 345,600 `type` and `key` actions on a Linux computer, one a
second for four days. On a Mac the same allowance covers `type` actions with
characters outside printable ASCII, and Home, End, Page Up and Page Down from
`key` or the live view. A computer whose saved disk or host predates this
allowance takes at most 4,096. Past the limit nothing is typed and the action is
refused with `operation_limit`, while commands and files keep working.

Use `--json` for a stable machine-readable
result: screenshots return `width`, `height`, `observed_at`, `png` and `cursor`;
actions return `screenshot` (null unless `--out` is set), `cursor`, `point`
and `engine` after a click on words, and `ax` after a click, `--replace` or
`select` by ref or a click Revyl pressed. The cursor
is an `{ "x": ..., "y": ... }` point or null. PNG data uses padded URL-safe
base64 in CLI JSON output.

### Accessibility elements

`revyl computer ax C1` lists the frontmost window's elements from a Mac
computer's accessibility tree, without a screenshot or a model:

```bash
revyl computer ax C1
revyl computer ax C1 --json
```

Each element has a `role` (such as `button`, `textfield` or `link`), its
`name`, its `value` (a field's text or a control's number; secure text fields
never report one), its `context` (the group or toolbar holding it) and its
frame as `x`, `y`, `width` and `height` in screenshot pixels, so
`click --x --y` can take the frame's center. The result also names the `app`
and `window`, returns at most 400 elements top to bottom with `truncated` when
the list was cut, and reports `age_ms`, how long ago the computer last confirmed
the list. Names and values are cut to 40 and 200 characters.

The first read on a computer starts its accessibility reader, which can take a
few seconds; `screen_ax_unavailable` means retry. A Linux computer, or one on a
host that predates the command, refuses with `screen_ax_unsupported`. The list
shows only what the app exposes to accessibility: a canvas, a game or a web view
without labels lists little or nothing, so take a screenshot then.

On a host that runs AX actions, each element also has a `ref` such as `3.12`,
naming it in this list, and `actions`, the named actions it lists, such as
`AXPress` or `AXShowMenu`. Without `--json`, each line is just the ref, role,
name and actions. Give a ref as the target of `click`, `type` or `select` to
act on exactly that element, with no model:

```bash
revyl computer click C1 3.12
revyl computer click C1 3.7 --action AXShowMenu
revyl computer type C1 3.4 "refund"
revyl computer type C1 3.4 "refund" --replace
revyl computer select C1 3.4 "refund" --suffix " policy"
revyl computer select C1 3.4 "refund" --cursor after
```

`click` presses the element (`AXPress`), or with `--action` runs a named
action it lists; an element with no `AXPress` gets a left click at its
centre, reported `uncertain` with reason `pointer` since the tree cannot
confirm a pointer click. `type` focuses the element and types at the end of
its text, and its answer carries no `ax`, since typed text is not read back;
`--replace` sets its whole value, at most 500 characters. `select`
selects the first occurrence of the text in an editable element's value, with
`--prefix` and `--suffix` the text right before and after it, or with
`--cursor before` or `after` puts the cursor there. A secure text field takes
only a typed value.

The answer's `ax` is read back from the accessibility tree. `passed` means the
tree shows it: the value equal to what was set, letter case aside; the
selection where it was asked; or, for a press or named
action, the window's elements, focus, open menus, frontmost app or window
changed. `uncertain` (other than `pointer`) exits 1 and is never a pass: the
action was sent but the tree did not show it, so it may already have
happened; list again or take a screenshot before acting again. A ref from a
list read before the last input on the computer is refused with
`screen_ax_ref_stale`, so list again after every action. What `ax` does not
list, describe in words or use a plain-language step for.

## Plain-language steps

```bash
revyl computer instruction C1 "Open the File menu"
revyl computer instruction C1 "type refund into the Search articles field"
revyl computer instruction C1 "double-click report.pdf"
revyl computer instruction C1 "right-click the file"
revyl computer validation C1 "The cart shows 2 items" --json
revyl computer extract C1 "the order number"
revyl computer instruction C1 "Click Save" --engine local
```

These take the device verbs' plain-language form on a computer's screen. An
`instruction` clicks the one thing it names. One that opens with
`double-click` or `right-click` (also `right click`, `control-click`) sends
that click, and one of the form `type TEXT into FIELD` (or `type TEXT in
FIELD`, `enter TEXT into FIELD`, with TEXT optionally in quotes) clicks the
field and types the text. Any other wording clicks as before; for keys or
several steps, use the screen commands above. A `validation` checks a
statement against the screen, and an `extract` reads a value off it. On a
computer created with `--inference` whose host runs Revyl's host agent, an
`instruction` with `auto` or `local` acts through that agent instead: the
host picks the target from the app's accessibility list, falls back to its
model's vision locate, and checks the screen afterwards against the
instruction itself, so there is no separate expectation to pass. A click it
sent passes with `engine` `local` when the check or its fallback click
confirmed it, and fails otherwise without a second, hosted click; under
`auto`, one it couldn't place falls back to hosted grounding. A typing
instruction is checked after the typing: when the check says the screen does
not show it, the step fails with `status_reason` `typed_text_not_shown` and
nothing is typed again, when the check can't give an answer the step is
`uncertain` with `typed_text_unverified`, and a click whose typing the host
could not confirm is refused as `screen_input_uncertain`. A host that predates double-clicks,
right-clicks or typing through its agent runs them by its model or hosted
grounding instead; there a typing instruction is checked the same way after
the typing, and fails with `typed_text_not_shown` when the screen doesn't show
it, or answers `uncertain` with `typed_text_unverified` on a computer whose
model can't check.

`--engine` picks who answers. `local` is a vision model running on the
computer's own host, which code inside the computer can prompt only through
`revyl computer inference`'s endpoint; only a
computer created with `--inference` has one (see
[Local inference](#local-inference)). `hosted` is Revyl's hosted vision model
(grounding for `instruction`, hosted vision for `validation` and `extract`).
`auto`, the default, tries the local model first when the computer has one and
falls back to Revyl's hosted model otherwise, so `instruction`, `validation`,
`extract`, and `wait` all work on any computer — with or without `--inference`.
A step with `--engine local` on a computer without a model fails with
`step_engine_unavailable` (HTTP 409), and nothing is clicked. A computer's
model answers one step at a time, shared with the app sessions inside it. With
`--engine local`, a step still waiting past its turn fails with
`step_engine_busy` (HTTP 409); under `auto`, a busy or unavailable host model
falls back to hosted. A description is 1 to 2,000 characters.

The result has the device verbs' fields, `success`, `step_type`, `status`
(`passed`, `failed` or `uncertain`), `status_reason`, `validation_result` and
`extracted_data.information`, plus `point` for an instruction, `engine`
(`local` or `hosted`), `local_engine` (which model server on the host
answered, when it did), `attempts` (model answers across both engines), `seconds`, and `timing` when the host's model answered: the
step's seconds by phase (`capture_seconds`, `host_round_trip_seconds`,
`queue_seconds`, `image_seconds`, `first_token_seconds`, `decode_seconds` and
`act_seconds`), also printed to stderr without `--json`. The command exits 1
unless the status is `passed`. `click --target`
uses the same engines with `auto`, and its `--json` result names the `engine`
that found the target. The hosted MCP's `device_instruction` and
`device_validation` tools run these steps when given a computer session, and
the hosted MCP's `computer_step` tool, which `revyl mcp serve` relays, runs
them, `wait` and `open` on a computer, with the same
arguments and result fields: `engine` for the three steps only, and
`timeout_seconds` for `wait` and `open`, which the hosted tool caps at 45
because some MCP hosts end a tool call sooner.

### Waiting for the screen

```bash
revyl computer wait C1 "The search results list refund articles"
revyl computer wait C1 "The page shows Order confirmed" --timeout 60s --json
```

`wait` checks a statement against the screen as `validation` does, again and
again until one check passes or `--timeout` (1s to 120s, default 30s) passes.
It pauses 0.5s after the first miss and twice as long after each later one, up
to 4s, so it never sleeps blindly; an `uncertain` check counts as a miss. A
check in flight at the deadline finishes, and none starts after it. A wait
longer than 60s goes to the API as consecutive waits of at most 60s each,
whose `attempts` and `seconds` add up, because the proxy in front of Revyl's
API ends a response at about 100s. The result
has `status` (`passed` or `timed_out`), `attempts` (the checks it made),
`seconds`, and `last`, the last check's full step result. The command exits 1
unless it passed. Like `validation`, it uses the computer's local model when
available and falls back to Revyl's hosted model on computers without
`--inference`; an older backend answers HTTP 404.

### Opening apps and pages

```bash
revyl computer open C1 Safari https://example.com
revyl computer open C1 "System Settings"
revyl computer open C1 https://example.com
```

`open` opens an app, a web page, or a page in a named app on a Mac computer,
and returns once the app is frontmost. The app is an application's name as
Finder shows it (letters, digits, spaces and `._+&'()-`, up to 128 characters);
the page is an http or https address, and a page on its own opens in Safari.
The guest runs `/usr/bin/open -a APP [URL]` with each as its own argument,
never through a shell, then reads the frontmost app from LaunchServices with
`lsappinfo`, which needs no Accessibility or Automation permission, pausing
0.2s and then up to 1s between reads, until it is the app or `--timeout` (1s to
60s, default 15s) passes; a slow open still gets one read. `status` is `opened`, `failed` (`reason`
`app_not_found` or `open_failed`) or `timed_out` (`open_uncertain`,
`not_frontmost` or `frontmost_unread`), with `app`, the last
`frontmost_app` read, `attempts` and `seconds`. `opened` means the app is in
front, not that a page finished loading: follow it with `wait` on the page's
content. The command exits 1 unless it opened. Opening runs execs in the
guest, so it needs the same access as `exec`; a Linux computer refuses with
`invalid_request`, and an older backend answers HTTP 404.

### Playing audio into the microphone

```bash
revyl computer audio play C1 ./prompt.wav
revyl computer audio play C1 recordings/hello.m4a --in-guest --no-wait --json
revyl computer audio status C1
revyl computer audio stop C1
```

A Mac computer has a microphone, Revyl Microphone, which is the guest's default
input. `audio play` uploads a local audio file to a new folder under
`.revyl-audio/` in the computer's workspace and plays it into that microphone, so an app recording
from it, such as a voice assistant or a dictation field, hears the clip as if
someone spoke; `--in-guest` plays a file already in the workspace instead. The
file may be WAV, AIFF, CAF, MP3, M4A, AAC, FLAC, or the audio track of an MP4 or
MOV, of at most 600 seconds. It plays once, in real time, as mono 48 kHz, and
replaces any clip still playing; between clips the microphone records silence.

By default `play` waits until the clip has ended and answers how: `played`
when the whole clip went into the microphone, or `stopped`, exiting 1, when a
stop or a newer clip cut it short. `--no-wait` answers `playing` with the
clip's `clip_id` and `duration_seconds` as soon as it starts. `played` doesn't
mean an app heard it, so check the app afterwards. `status` answers `playing`,
with `clip_id`, `duration_seconds` and `elapsed_seconds`, or `idle`, naming
the last clip's `clip_id` and how it `ended` (`played` or `stopped`). `stop`
ends a clip early. Plays and stops take turns inside the computer, so a
replaced clip never keeps playing. A play that cannot start answers `failed` and exits 1, with `reason`
`file_not_found`, `unreadable_audio`, `audio_too_long` or
`microphone_unavailable` (a computer started from an image without the
microphone). The app that records needs Microphone access, as with any
microphone: macOS asks for it the first time, and until that prompt is
answered the guest's audio waits. Playing runs execs in the guest, so it needs
the same access as `exec`; a Linux computer refuses with `invalid_request`,
and an older backend answers HTTP 404.

### Local inference

[Local inference on Revyl computers](computer-inference.md) walks through this
end to end. This section is the reference.

Local inference is included in paid plans. In an organization on the Free plan,
`create --inference` is refused with `inference_not_enabled` (HTTP 403) and
nothing is created; upgrade the organization's plan to use it.

```bash
revyl computer create --os macos --inference --wait --json
revyl computer get "$C1"                     # Inference: ready, unavailable or unknown
revyl computer validation "$C1" "The cart shows 2 items"
revyl computer extract "$C1" "the order number"
revyl computer instruction "$C1" "Click Save" --engine local
revyl computer click "$C1" --target "the Save button"
revyl device start --platform ios --app "$APP" --computer "$C1" --inference local --json
```

`revyl computer create --os macos --inference` places the computer on a host whose
own vision model is loaded, so its steps can run there. It needs `--os macos`. For
an organization that isn't on a paid plan, create fails with
`inference_not_enabled` (HTTP 403) and creates nothing, whatever hosts are up.
When no host with a model is up, create fails with `inference_unavailable`
(HTTP 409) and creates nothing; retry later, or create without `--inference`.
When every such host is busy, the computer waits for one like any other.
`revyl computer get` then shows `Inference`, and its `--json` output the
`inference` field: `ready` when the computer's inference endpoint would serve it
now, `unavailable` when it would not (the host's model doesn't answer, or the host
serves the computer no endpoint), and `unknown` until the computer is active or
while its host cannot be asked. A computer created without `--inference` has no `inference` field. An
older backend refuses `--inference` with HTTP 422.

What uses the model on a computer created with `--inference`:

- `instruction`, `validation` and `extract`, as described above: `validation`
  and `extract` need it, and an instruction with the default `auto` tries it
  before hosted grounding.
- `click` on words, which presses or clicks the element the AX-first locate
  picks, then falls back to `auto`: the model first, then hosted grounding. It
  works on any computer; without a model it uses hosted grounding only.
- iOS and Web app sessions started inside the computer with
  `--inference local`; see [App sessions inside a computer](#app-sessions-inside-a-computer).
- The hosted MCP's `device_instruction` and `device_validation` tools, given the
  computer's session, which run as `auto`.
- Code inside the computer, through the OpenAI-compatible endpoint that
  `revyl computer inference [C1]` opens (C1 defaults to `REVYL_COMPUTER_ID`).
  Its human output gives the base URL, API key, model, output cap and usage so
  far; `--json` prints `available` with those fields, or `reason`; `--env`
  prints `OPENAI_BASE_URL`, `OPENAI_API_KEY` and `OPENAI_MODEL` export lines
  for `eval` and can't be combined with `--json`. It exits 1 when the endpoint
  is unavailable: `host_unsupported` (the computer's host doesn't serve the
  endpoint yet), `computer_inference_off` or `model_unavailable`. A
  computer that isn't running is refused with `screen_input_unavailable`, and
  an older backend answers HTTP 404.

```bash
revyl computer create --os macos --persistent --inference --wait --json
revyl computer stop "$C1" --wait
revyl computer start "$C1" --wait                 # placed beside a model again
revyl computer start "$C1" --no-inference --wait  # when none is up: this run only
revyl computer create --from-snapshot S1 --inference --wait --wait-timeout 10m --json
```

With [persistent computers](#persistent-computers), the flag belongs to
the computer: one created with `--inference` is placed on a host with a model
on every later start, and `start` has no `--inference` of its own. When no
host with a model is up, `start` fails with `inference_unavailable` (HTTP 409)
and the computer stays stopped; the CLI's refusal names `--no-inference`. When
the host holding its disk has no model, a save that is off host is restored on
a host that has one, and a save still only on its host can't start
(`saved_disk_unavailable`). `start --no-inference` starts one run without a
model, placed like a computer created without `--inference`, so you can reach
the disk while no host with a model is available; that run's `inference` says
whether its host would serve it the endpoint, and later starts ask for the model again. A computer created with
`--from-snapshot` does not take the source computer's flag: pass `--inference`
with `--from-snapshot` to place the new computer beside a model, which is then
checked like any create. If your organization is no longer on a paid plan, its
computers created with `--inference` start and run without a model: `inference` reads
`unavailable`, `validation` and `extract` refuse, and instructions use hosted
grounding.

The local model clicks only a point it has checked. A point it cannot confirm, a
statement it cannot settle and a value it cannot read are `uncertain`, never a
pass. An uncertain instruction may already have clicked or typed, so take a
screenshot before acting again.

A computer created with `--inference` bills its agent session time like any
other computer; local inference is included in the session, with no separate
meter.

| Code | HTTP | When | What to do |
| --- | --- | --- | --- |
| `inference_not_enabled` | 403 | `create --inference` in an organization that isn't on a paid plan. | Create without `--inference`, or upgrade the organization's plan. |
| `inference_unavailable` | 409 | `create --inference`, or `start` of a persistent computer created with it, when no host with a model is up. Nothing is created or started. | Retry later; create without `--inference`, or `start --no-inference` to run once without the model. The refusal names Enterprise, which gets dedicated local inference capacity, and its contact link; in `--json` that link is `billing_url` with `billing_action` `contact_sales`. |
| `step_engine_unavailable` | 409 | A step with `--engine local` when the computer has no model or its model isn't answering, or when the hosted vision engine cannot answer. | Check `inference` with `get`, retry, or omit `--engine local` to allow hosted fallback. |
| `step_engine_busy` | 409 | A step that needs the model stayed waiting past its turn while the model answered another step. | Send one computer's steps one at a time, then retry. |
| `computer_local_inference_unavailable` | 409 | `device start --inference local` in a computer without a model. | Start without `--inference local`, or use a computer created with `--inference` whose `inference` reads `ready`. |
| `screen_target_not_found` | 422 | `click --target` found nothing that matches. Nothing is clicked. | Describe the target differently, or click by coordinates. |
| `screen_target_unavailable` | 503 | `click --target` or an instruction couldn't run its hosted lookup. Nothing is clicked. | Retry. |
| `screen_ax_unsupported` | 409 | `ax` on a Linux computer, or on a host that predates it. | Take a screenshot instead. |
| `screen_ax_unavailable` | 503 | `ax` before the computer's accessibility reader answered, such as on the first read while it starts. | Retry in a few seconds. |
| `screen_ax_act_unsupported` | 409 | A `click`, `type` or `select` by ref on a Linux computer, or on a host that predates AX actions. Nothing is done. | Describe the target in words instead. |
| `screen_ax_ref_stale` | 409 | The ref is from a list read before the last input, or one the computer no longer shows. Nothing is done. | List again with `ax` and use a ref from it. |
| `screen_ax_ref_unknown` | 422 | The ref names no element of the computer's latest list. Nothing is done. | List again with `ax` and use a ref from it. |
| `screen_ax_action_unsupported` | 422 | The element doesn't list that action, isn't editable, or is a secure text field. Nothing is done. | Check its `actions`, or use a plain-language step. |
| `screen_ax_text_not_found` | 422 | `select` found no such text, with that prefix and suffix, in the element's value. Nothing is done. | Read its `value` with `ax --json`. |
| `screen_ax_not_focused` | 409 | `type` by ref: the tree did not show the element focused. Nothing is typed. | Click it, then `type` with no ref, or use `--replace`. |

The hosted MCP's `computer_action` tool does one click, typing, key press,
scroll, pointer move or drag on a computer session, and `screenshot` shows its
screen. `revyl mcp serve` relays to the hosted MCP and adds no tools of its
own; it offers the hosted computer tools only with `--experimental-computer`.

## App sessions inside a computer

```sh
revyl build --platform ios
revyl device start --platform ios
./run-tests.sh
revyl device stop

# Explicit escapes:
revyl build --remote --platform ios
revyl device start --platform ios --build-version-id "$BUILD_VERSION_ID"
revyl device start --platform ios --computer=none

revyl device start --platform ios --app "$APP" --computer "$C1" --json
revyl device start --platform web --app "$WEB_APP" --computer "$C1" --json
revyl device start --platform web --app "$WEB_APP" --computer "$C1" --browser safari --json
```

A mobile `device start --json` reports `computer_session_id`: the computer the
app session runs inside, or `null` for a standalone device.

Inside a computer, `revyl computer current --json` reports the computer
`REVYL_COMPUTER_ID` names, with the fields a `computer list` entry has, and
`viewer_url`, its session page in the Revyl app. That page shows the computer
live to signed-in members of its organization; the link carries no credential.
The key an agent outpost or dev loop holds there reaches only its own computer,
so `computer list` is refused with that key and `computer current` is how it
finds its computer. A server from before `computer current` refuses it with a
hint that names the computer and its page.

Commands run with `computer exec` have `REVYL_COMPUTER_ID` set to their
computer's ID; `--env REVYL_COMPUTER_ID=` clears it. SSH sessions, terminals on
the desktop, and computers saved before this default don't have it.

Inside a running computer, `REVYL_COMPUTER_ID` makes `revyl build` run the
configured recipe locally and makes `device start` target that computer. The
device viewer stays closed by default inside a computer; pass `--open` when the
viewer should open on the computer's desktop. Bare start selects the newest
build on the checkout's detected Git branch when
that branch follows Latest; concurrent uploads to the same branch can still
race, so use `--build-version-id` when exact build identity matters. Unset the
variable to disable both defaults. Explicit `--remote`, `--app-id`,
`--build-version-id`, and `--computer=none` override the defaults. When only the
variable chose the computer, both commands say so and name the flag to use
instead.

A bare mobile start infers the platform and app when the project has one
eligible build recipe. Managed Web bundles keep running as standalone Web
sessions when only `REVYL_COMPUTER_ID` supplies the target; explicit
`--computer` still requires a registered deployment URL build.

An iOS or Android start that passes `--computer` explicitly runs the project's
`session.before_script` and applies `session.auth_bypass`, as a standalone
start does, when the computer's host can deliver launch values to its apps.
When it can't yet, the CLI warns and starts the app with its defaults instead
of running either. Implicit starts, where only `REVYL_COMPUTER_ID` places the
session in the computer, always use the app's defaults. No
app session started inside a computer runs a session profile, and a
`--session-profile <name>` pick there is refused; run the profile on the
computer itself with `computer create --session-profile`. Use `--computer=none` when
those standalone session settings are required.

On an agent outpost's computer, phones start inside that computer by default.
Use `--computer=none` there only for a model the computer can't run; the
outpost stops every session it started outside its computer when it ends.

`--computer` takes a computer ID or a persistent computer's name, which runs
the session in that computer's current run, and requires computer runs to be
enabled for your organization. `revyl device list` shows the computer each
app session runs inside. It starts an app session when the running computer's hosting capability lists that
platform: iOS simulators and Web on macOS. While the computer is still starting,
the start is refused with `409 computer_not_running` and `Retry-After`, and the
CLI retries the start once after it. The capability also caps each
platform (`max_children_by_platform`); a start past that cap is refused with
`409 computer_platform_at_capacity` before anything runs, naming the app
session that holds the oldest slot so you can stop it or use another computer. While the session
holding the last slot has not started yet, the refusal carries `Retry-After`
and the CLI retries the start once after it. An earlier session that failed to
start frees its slot once the computer confirms its simulator or browser
stopped; when it can't confirm that, start a new computer. Hosted Web needs
no separate Web enablement and uses a registered deployment URL build, not a
managed Web bundle. Hosted Web runs in Chrome by default; `--browser safari`
runs it in Safari when the computer is a Mac whose hosting capability lists
`safari` in `browsers` (omitted `browsers` means Chrome only). Otherwise the
start is refused with `409 computer_cannot_host_browser`, and Safari outside a
computer is refused locally and with `422 web_browser_unsupported`. Safari asks
before it takes a click on its window on the computer's own screen:
**Stop Session** and **Turn Off All Automation** both end the app session, and so
does leaving the question open for about 30 seconds. Use the page through the app
session instead, with `revyl device` or in its own view. Select an
app and one of its builds (`--app`, optionally
`--build-version-id`; an iOS app alone runs its default simulator build); the computer chooses
the device, so `--app-url`, most run options and test-backed starts are refused.
An Android app accepts `--orientation`, `--font-size`, `--appearance` and the
accessibility flags when the computer's host can apply them; otherwise the start
is refused with `409 computer_start_settings_unsupported` before anything runs.
To run a build that is only a file on your machine or on the computer, pass
`--file` (see [Run an app you built on the computer](#run-an-app-you-built-on-the-computer)).
An iOS app accepts launch variables (`--launch-var`), argument sets, arguments
and environment (`--launch-env`) when the computer's host can deliver them;
otherwise the start is refused with `409 computer_launch_values_unsupported`
before anything runs. An Android app accepts launch variables and environment
the same way, but no launch arguments. Secret launch variables are refused with
`422 secret_launch_variable_refused`. For hosted iOS starts, `--device-model "iPhone Air"` runs an iPhone
Air when the computer's image supports it; otherwise the backend refuses the
start.
An iOS or Android start with no app selected or configured runs the device with no app.
The app session has its own session ID, stream, report and `revyl device stop`.
Stopping it leaves C1 running; stopping C1 ends it. Its report attributes only
the actions Revyl's driver took, and commands run in C1 can also change the
app.

`--inference local` on an iOS or Web start inside a computer sends the session's
steps to the computer host's own vision model first, the one `computer create
--inference` places the computer beside. A validation is checked there, and an
instruction that is a single tap or click on one thing (`"Tap Settings"`) is
located and tapped there. Every other step, an answer the model can't give for
certain, a model busy with another step for more than two seconds, and a host or
backend that predates the flag all go to Revyl's hosted model, as they would
without it. Each step's `--json` result names the `engine` that answered (`local`
or `hosted`). The start is refused with `409 computer_local_inference_unavailable`
when the computer has no model of its own (it wasn't created with `--inference`,
or its host has none), and with HTTP 422 for Android or a session outside a
computer. The choice is fixed when the session starts. See
[Local inference](#local-inference) for creating a computer with a model.

### Coding agents inside a computer

A Revyl computer carries a guide for coding agents at
`/opt/revyl/computer-guide.md`. The image writes it when it is built, from what
that image can host: the iPhone models and iOS runtime its hosted sessions run,
the browser, and how many of each run at once. `xcrun simctl list` in the
computer also shows simulators that hosted sessions can't use. The guide also
covers starting a phone or browser, installing a simulator build made on the
computer, opening a local dev server, and cost. The same text is copied to
where each agent reads instructions:

- Claude Code: `/Library/Application Support/ClaudeCode/CLAUDE.md`
- Codex: `~/.codex/AGENTS.md`
- Devin: `~/.config/devin/AGENTS.md`
- Cursor, and other agents that read `AGENTS.md` or agent skills:
  `/Users/computer/workspace/AGENTS.md` and the
  `~/.agents/skills/revyl-computer/` skill

`~` here is both `/Users/computer` and `/Users/computer/workspace`, the home
directory `revyl computer exec` uses. An agent outpost appends the same guide to
the outpost instructions it writes.

To install a build made on the computer, upload the simulator `.app` and start
the session with that build:

```sh
revyl build upload --file path/to/MyApp.app --platform ios --app "$APP" --json
revyl device start --platform ios --app "$APP" --build-version-id "$BUILD_ID" --json
```

### Run an app you built on the computer

`--file` uploads the build and uses it, in one command. Run it on the computer,
where `revyl` is installed and `REVYL_COMPUTER_ID` places the phone inside, after
signing in with `REVYL_API_KEY` or `revyl auth login`:

```sh
revyl app create --name "My App" --platform android   # once per app
revyl device start --file app/build/outputs/apk/debug/app-debug.apk --app "My App"
```

After a rebuild, put the new build on the same running phone:

```sh
revyl device install --file app/build/outputs/apk/debug/app-debug.apk --app-id "My App"
```

Without `--app` or `--app-id`, the build goes to the app your project's
`.revyl/config.yaml` names.

`--file` takes an `.apk`, a simulator `.app` or an `.app.zip`, and works the same
for a standalone device. The build stays in the app's build list like any other
upload.

A Linux computer builds Android apps written in Kotlin or Java. Apps that need
Google's Android NDK or CMake don't build there, or not fully, because Google
makes those tools for x86_64 Linux only and the computer is arm64:

- React Native Android builds and other native C or C++ code stop when they
  start CMake.
- `flutter build apk --debug` works, but the APK keeps its debug symbols, so a
  new app's is about 1.4 GB. `flutter build apk --release` fails, because
  Flutter has no Android release compiler for arm64 Linux.

Build those on a Mac or an x86_64 machine, and pass the result to `--file`.

### Hot reload inside a computer

`revyl dev` on the computer runs its iOS device inside that computer too, the
way `device start` does: `REVYL_COMPUTER_ID` supplies `--computer`, and
`--computer=none` keeps a standalone cloud device. The hosted simulator shares
the computer's network, so the dev loop starts Metro or Expo on the computer and
the app loads its bundle from `http://127.0.0.1:<port>`: no Revyl relay or
public tunnel is created, and the deep link and packager host name that address.
A hosted Android device runs on its own network, so it keeps the relay.
`revyl dev` checks the computer's hosting capability first and stops before any
build or dev server starts when the computer isn't running or can't host the
platform.

```sh
revyl dev --platform ios --no-build
revyl dev --platform ios --computer=none   # standalone device through the relay
```

The dev loop uses an existing simulator build, as a standalone loop does.
Inside a computer it runs the project's `session.before_script` and
`session.auth_bypass` only for an iOS or Android loop started with an explicit
`--computer` whose host can deliver launch values; otherwise it launches that
build with the app's defaults. Launch variables and arguments that the computer
can't take are refused before any build starts.

Passing `--computer` with another computer's ID, or from outside a computer,
still hosts the device in that computer while the dev server stays on your
machine. An Expo dev client reaches it through the relay. A bare React Native
app, or an Expo app without `expo-dev-client`, can't load from the relay, so for
an iOS device `revyl dev` tunnels the Metro port as `revyl computer tunnel`
does, and the app loads its bundle from `http://127.0.0.1:<port>` inside the
computer. If something in the computer already listens on that port, pass
another with `--port`. If the tunnel dies, the loop stops with an error; run
`revyl dev` again. The tunnel renews about once an hour, which drops open
connections; when the app then says Fast Refresh is disconnected, reload it.

### SSH

SSH is turned on per organization. Until it is, connecting is refused with
`remote_access_not_enabled`; ask support@revyl.ai.

`revyl computer ssh` opens a terminal on a running Mac computer, or runs one
command there with its stdin, stdout, stderr and exit code passed through:

```sh
revyl computer ssh "$COMPUTER_ID"
revyl computer ssh build-mac -- sw_vers
tar cz src | revyl computer ssh build-mac -- 'tar xz -C ~/work'
```

After `--`, one argument runs as a shell command line, and several are quoted
and run as one command. `--tty` gives a command a terminal. You sign in as
`computer`, which has `sudo`, inside the logged-in desktop.

Run `revyl computer ssh-config` once to use other tools. It writes
`~/.revyl/ssh/config` and adds one `Include` line at the top of `~/.ssh/config`,
after which every Mac computer is `NAME.revyl` or `ID.revyl` to `ssh`, `scp`,
`sftp`, `rsync` and `git`:

```sh
revyl computer ssh-config
scp app.zip build-mac.revyl:
rsync -a src/ build-mac.revyl:src/
ssh -L 3000:localhost:3000 build-mac.revyl
```

In VS Code or Cursor, install Remote-SSH, run **Remote-SSH: Connect to Host…**
and enter `build-mac.revyl`. `--print` prints the configuration without writing
it. Every connection uses your Revyl login, so an app opened from the Dock needs
`revyl auth login` rather than `REVYL_API_KEY` in a terminal. Connect an editor
only to a computer whose contents you trust: through Remote-SSH, code on the
computer can run code on your machine.

- **Who can connect:** the people and keys that can run `exec` on the computer.
  Viewers can't.
- **What it opens:** the computer gets no public address and no password. Each
  connection starts its own SSH server in the computer, which accepts one
  connection from a key made on your machine, and dials out to Revyl's relay.
- **When it ends:** when the computer stops or restarts, and within about two
  minutes of losing your access to it. The CLI says which. A Revyl release can
  also drop a connection; connect again, and start long jobs with `nohup` so
  they outlive it.
- **Limits:** a computer takes up to 16 connections at once. Large copies share
  Revyl's relay with other connections, so their speed varies; a terminal stays
  responsive beside them.
- **Alongside other commands:** a connection holds no `exec`, so `exec`,
  `upload`, `files write` and the live screen keep working.

### Tunnel to your machine

`revyl computer tunnel` makes a computer's `localhost` ports reach the same
ports on the machine running the CLI, until you press Ctrl+C. Safari, the iOS
simulators and the Web sessions the computer hosts all share its network, so
they reach your dev server at the address they would use locally:

```sh
revyl computer tunnel "$COMPUTER_ID" 3000
```

Each port is a `localhost` port from 1024 up that is free on the computer.
Nothing else on your machine is reachable through the tunnel, and it carries
TCP only, up to 64 connections at a time. The tunnel runs as one long `exec`
in the computer. On a computer that can't stream `exec` output, which runs one
`exec` at a time, other `exec`, `upload`, `download` and `files write` calls wait
until the tunnel stops, and the tunnel warns about that when it starts; on a
computer that streams, they run beside it, except `files write`, which still
waits. Screen actions, `files read` and `process list` keep working either way. The CLI renews that `exec` every hour, and new
connections are refused for a few seconds at each renewal; if another `exec`
takes the computer at that handoff, the tunnel stops with an error rather than
staying silently down. Stopping the CLI removes it, and if the CLI is killed
the forwarder notices within about three minutes and exits.

`--url` refuses `localhost` and private addresses. To test a dev server running
on the computer, start a hosted Web session on any public page, then navigate
its browser, which runs on the computer:

```sh
revyl device start --platform web --url https://example.com --json
revyl device navigate http://localhost:3000
```

## Bounds and output

A new run lives 2 hours from creation, or `--timeout` (at least 1m) when create
sets it. The CLI checks only that lower bound and whole seconds; the server caps
the lifetime, at 72 hours today. When the lifetime passes that cap, or no host
serves a lifetime that long yet, create answers `lifetime_unsupported` (HTTP
409) without creating anything; its `max_timeout_seconds` is the longest
lifetime the server allows and a live host serves, and the CLI
prints it as the largest `--timeout` to retry with. `revyl computer extend C1 --timeout DURATION` moves `expires_at` to at least
DURATION from now, never earlier and never past 72 hours from creation; repeating
it is safe. A computer whose host predates extend answers
`extend_unsupported` (HTTP 409) and keeps its expiry. An extend also moves the
end of every hosted app session already open in the computer. An iOS or Android
session still runs at most 24 hours from its own start, and a Web session at most
1 hour; start a new one to keep going. A host that predates this ends an open app
session at the expiry it started with, and the session then says so. The returned `expires_at` is
authoritative. Operations accept
`--timeout 1ms..5m` (`exec` up to `60m`; default 30s), additionally bounded by run
lifetime. Exec accepts at most 64 arguments, 64 environment variables named
`[A-Za-z_][A-Za-z0-9_]*`, and 16,384 total UTF-8 bytes of argv, stdin, working
directory and environment names and values; a streamed exec sends stdin
separately, up to 1,048,576 bytes. A program or `--cwd` that no file on the
computer can have, with a name over 255 characters (255 bytes on Linux) or a
path over 1,023 bytes (4,095 on Linux), is refused with `invalid_request` and runs nothing; pass
a whole script to a shell instead, as in `-- /bin/sh -c SCRIPT`. Buffered exec keeps the
first 1,048,576 bytes (1 MiB) of combined stdout/stderr, and streamed exec up to
64 MiB; the command still runs to
completion and reports its real exit code, and later output is dropped. A
buffered exec result that dropped output carries `"output_truncated": true`
and, when the computer counted it, `stdout_byte_count` and
`stderr_byte_count`: the bytes the command wrote to each stream. When a Linux
computer runs out of memory during an exec, its kernel ends programs to free
some, and the result carries `out_of_memory_kill_count`: how many of yours it
ended while the command ran, whether or not the command started them. The phone
of an open Android session counts as one. The CLI says so on
stderr too. The command's own exit code is unchanged, so check for a missing
result even after exit code 0. A computer that can't count leaves it out. A computer
that can't count flags any result whose kept output is exactly 1 MiB, so output
of exactly that size reads as truncated there. Reads accept
`--max-bytes 1..1048576` and return at most that many bytes from the start of
the file. A read that fills the limit then stats the file: when it is longer, a
note on stderr gives both sizes and `--json` adds `"truncated": true` and
`size_bytes`; when the size can't be read, the note says the file may be
longer. Use `download` for larger files. Writes accept at most 65,536 bytes, `upload` and
`download` move at most 1 GiB (1,073,741,824 bytes), and process lists
accept `--max-items 1..64`. Guest paths other than `--cwd` are
relative, at most 1,024 UTF-8 bytes, without empty/dot/traversal components,
controls, backslashes or colons. Local inputs must be regular files or stdin;
symlinks and special files are rejected. Local input acquisition and reads honor
the selected `--timeout` and command cancellation. Oversize inputs fail rather
than silently truncate.

`--json` writes one JSON value (one per poll with performance `--watch`). Operation responses preserve typed results,
including padded URL-safe base64 binary fields; `exec --stream --json` instead
writes one JSON event per line. Without JSON, exec writes exact
stdout/stderr bytes to their corresponding streams; file read writes exact bytes
to stdout. Identity/outcome notices go to stderr, including a note when exec output
reached the 1 MiB limit, with the bytes each stream wrote when known, or a streamed exec dropped output. JSON and ATIF reports always emit JSON,
including the server's ATIF projection; the CLI has no separate ATIF exporter.
Performance reports use a human-readable table unless `--json` is set.

`export` saves C1 as a Harbor trial bundle. `--format` defaults to `harbor`, the
only supported format. The default path is `./revyl-computer-<C1>.zip`; use
`--out FILE` to choose another file. The destination directory must exist.
The CLI streams downloads for up to 30 minutes and honors cancellation. It
checks the ZIP central directory and the expected
`revyl-computers/computer-<C1>/agent/trajectory.json` before replacing the
output file. Failed downloads remove the temporary file and leave an existing
destination unchanged. If an export was cut off, retry the download.

Successful exports print the saved path, byte size and viewing command to stderr.
`--json` instead emits `computer_session_id`, `format`, `path` and `size_bytes`
on stdout.
The ZIP contains the Harbor trial configuration, result and trajectory, with
available screenshots and the desktop recording embedded rather than linked.
Treat the downloaded evidence as private. To view it with Harbor installed:

```sh
revyl computer export "$C1" --out ./computer.zip
unzip ./computer.zip -d jobs && harbor view jobs
```

Reports/ATIF contain summary evidence, not argv, stdin, paths or raw output.
`get` additionally shows each recorded `exec` step's `command_display`: the
shell-quoted argv with the credential forms the backend recognizes replaced by
`<redacted>` (anything else is shown as typed), at most 200 characters, never
output or stdin. Viewers can read it; reports, ATIF and
analytics never carry it. If the display cannot be read, `get` still succeeds
without it.
Lifecycle analytics contain bounded outcome/evidence/release facts, never those
contents. Authorized raw bytes bypass the diagnostic-output observer.

## Uncertainty and inspection

The CLI prints C1, a request UUID and its derived operation UUID before dispatch.
Supply `--request-id` to retain an automation key. Identical requests with the
same key return the original result; changed input conflicts. Mutations are sent
once, never redirected or replayed after a timeout/disconnect. Operations are sent
with `Prefer: respond-async`; when the backend answers that one is still running,
the CLI reads it by operation UUID every 2 seconds until its evidence settles,
within the same overall wait.

A submit answered `outcome_unknown` reached the computer, so the CLI reads that
step the same way instead of reporting a refusal; so does one answered
`runtime_unavailable` without `reason`, which an older backend also sends after
the step started, and one answered with an HTTP 5xx status and no error code,
since Revyl's API can fail after the step reached the computer. When the
computer has no such step, nothing ran and the refusal stands, with a hint to retry under the same `--request-id`. When it has
one, the CLI first resubmits the identical request, which the computer answers
with that step, or `request_conflict` if the step is another input sent under
the same request ID, and never starts twice. Reads
answered `runtime_unavailable` or `outcome_unknown` are retried for about a
minute; past that, or once any other refusal comes back for a started step, the
CLI exits 1 with `status: unconfirmed` and `error_code: outcome_unknown`, and
never says the step was refused:

```text
Error: the command may still be running as step O1: Revyl couldn't confirm its outcome (runtime_unavailable); check `revyl computer operation get C1 O1` before retrying
To wait for it without running it twice, rerun the same command with --request-id R1.
```

Rerunning with the same `--request-id` and input reads that step's result
instead of starting it again.

Any other answer without an error code names its HTTP status, says when Revyl
gave no reason, and says whether a retry can help. A server error (5xx) is
Revyl's failure: a read says to retry after the `Retry-After` wait, or about 5
seconds without one, but a change may already have taken effect, so check the
computer before you retry it. A 408 or 429 can be retried after that wait, a 401 says how to sign in
again, a 402 links to Billing, and any other status says retrying the same
request won't help.

On a lost response use `operation get C1 O1`, `get C1` or `report C1`, not a fresh
submission. A running result reports `status: pending`. An unavailable original
owner cannot be recreated by retrying; there is no cross-restart command recovery
guarantee. Summary reports may remain readable after raw results are unavailable.

Execution outcome (`succeeded`, `failed`, `timed_out`, `unknown`), evidence health
(`recorded`, `pending`, `failed`) and release certainty (`pending`, `confirmed`,
`unknown`) are independent. Timeout does not imply termination or rollback.

| Exit | Meaning |
| --- | --- |
| 0 | Successful recorded operation, successful read, confirmed recorded stop, or successful `create`. A computer that is `active`, with its session profile succeeded, counts even while Revyl is still recording a step that just ran on it. |
| 1–255 | A command that exited non-zero exits with the guest's code and prints `Command exited with code N`. A guest code outside 1–255, such as a signal's negative code, exits 1 with the same message. |
| 1 | Invalid input, authentication/API/transport failure, or another failed operation (`Command failed: <code>`; for `exec`, `not_found` means the program or `--cwd` directory doesn't exist). Without `--json`, stdout carries only the command's own output; `--json` prints the remote result. |
| 74 | Execution succeeded but evidence is not recorded. For `create`, Revyl couldn't record all of the new computer's evidence; `revyl computer get` shows what was recorded. |
| 75 | Operation result remains pending, or a stopped computer's release is still pending, or still `unknown` before its lifetime ends, after stop's one-minute wait; run `stop` again to confirm it. |
| 124 | Execution timed out (`Command timed out`); JSON retains termination certainty. |
| 124 | Performance watch reached its timeout; the computer is not stopped. |
| 130 | Performance watch was canceled; the computer is not stopped. |
| 125 | Execution is unknown (`Command outcome unknown: <code>`; `stopped` means the computer was stopped or deleted, or reached the end of its lifetime, while the command ran, so it may have run only in part; `lost_ack` means the computer didn't confirm the result, with `"termination":"confirmed"` in JSON when it restarted, which ended the command; `executor_error` means the computer couldn't run it, or lost track of it, for example with no processes or memory left: if this keeps happening, copy out the files you need, then stop the computer and start it again, or create a new one; with `"termination":"confirmed"` in JSON the computer refused it before running it, so nothing ran), release is unknown past the computer's lifetime or on a failed or lost-owner computer, or creation returned failed/lost-owner state. |

A report read succeeds even when describing a failed historical operation. Stop
does not delete evidence or treat unknown physical release as confirmation.
