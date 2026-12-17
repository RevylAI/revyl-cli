# Work with artifacts

Artifacts are your organization's shareable results. An HTML artifact is an
ordered set of frames: one frame renders as a scrolling page, several as a
board. A file artifact is one verified file, such as an image, a video, a PDF or
a download. Every change publishes a new revision; earlier revisions stay.

Artifacts are visible to your whole organization.

The `revyl artifact` commands list artifacts, open, link, summarize and download
one as its page does, pull one into a local folder, check its frames against the
Revyl kit, preview the folder offline, push your edits as a new revision, and
upload files. Every command prints actionable text on stderr and, with `--json`, one
JSON document on stdout. On failure, `--json` prints
`{"success": false, "error_code": ..., "error": ..., "next_step": ...}` and the
command exits non-zero.

## List artifacts

```bash
revyl artifact list
revyl artifact list --kind html --limit 20 --json
revyl artifact list --cursor <next_cursor>
```

The list shows the artifacts you can see in your organization. Follow
`next_cursor` to page.

## List an artifact's revisions

```bash
revyl artifact revisions <artifact-id>
revyl artifact revisions <artifact-id> --json
```

Each revision shows the number Revyl shows for it everywhere, as in "Revision 2",
and a link that opens exactly that revision in the app. An agent run's
in-between saves fold into the revision it finished with: they keep their own
ids and stay openable, but are not listed or counted. `push` and `upload`
also return the new revision's `display_revision_number` and `revision_url`
with `--json`; their `revision_number` is the storage order, not the number
people see.

## Open and summarize an artifact

```bash
revyl artifact open <artifact-id>                    # opens its page in your browser
revyl artifact open <artifact-id> --revision 2       # one revision, by number or id
revyl artifact open <artifact-id> --no-open          # print the link only
revyl artifact open <artifact-id> --no-open --json   # the link to share
revyl artifact get <artifact-id>                     # title, kind, visibility, revisions, links
```

`open` opens the artifact's page, the page its link opens, in your browser,
and prints the link. It only prints the link when you pass `--no-open` or its
output is not a terminal, so scripts and agents get the link without a browser.
Links use the app address the CLI is configured with: Revyl's app, or
`REVYL_APP_URL` when it is set. When that address is on this machine
(`localhost` or a loopback IP) and the backend isn't, these commands print a
warning on stderr, because the links open only on this machine.
`link` prints the link, which anyone in your organization can open. Without
`--revision`, the link follows the latest revision; with it, the link opens
exactly that revision. `--revision` takes the number or the id that
`revyl artifact revisions` lists.

`get` shows what an artifact is at a glance: title, kind, visibility, its latest
revision and revision count, how its page shows it (`board`, `page`, or a
file's `image`, `video`, `pdf` or `download` viewer), the file's name and
size, and its link. For an HTML artifact it also counts
what the artifact rests on: its frames, the frames that carry captured data, and
the Atlas captures its frames cite. Atlas Chat frames store their captured
values inside the frame, so they count as frames with captured data. `get` does
not download frames; use `pull` for those.

| Command | `--json` contract | Fields |
| --- | --- | --- |
| `open` | `revyl_artifact_open.v1` | `artifact_id`, `revision_id`, `url`, `opened` |
| `link` | `revyl_artifact_link.v1` | `artifact_id`, `revision_id`, `url` |
| `get` | `revyl_artifact.v1` | `artifact_id`, `kind`, `title`, `visibility`, `latest_revision_id`, `latest_revision_number`, `revision_count`, `renders_as`, `file`, `provenance`, `updated_at`, `url` |

`provenance.cited_captures` is left out when the server cannot list citations.

## Download an artifact

```bash
revyl artifact download <artifact-id>                     # the file, under its own name
revyl artifact download <artifact-id> -o ./downloads/     # into a directory
revyl artifact download <artifact-id> --revision 2 -o clip.mp4
revyl artifact download <artifact-id> --pdf               # an Atlas Chat page as PDF
```

`download` saves a file artifact's file, as its page's download button does,
into the current directory under the file's own name, or to `-o`: a file path,
or a directory to save into. `--pdf` saves an Atlas Chat page as the PDF its
page's PDF button gives, named after the page title. Other HTML artifacts have
no PDF (`error_code` `no_pdf`); save their frames with `pull`. Download never
overwrites a file (`error_code` `file_exists`). With `--json` it prints
`revyl_artifact_download.v1`: `artifact_id`, `revision_id`, `path`, `format`
(`file` or `pdf`) and `size_bytes`.

## Pull an artifact into a folder

```bash
revyl artifact pull <artifact-id>              # writes ./<artifact-id>
revyl artifact pull <artifact-id> ./review
```

The folder holds:

| Path | Contents |
| --- | --- |
| `manifest.json` | Artifact id, kind, title, visibility, revision id, storage `revision_number` and the `display_revision_number` people see, and each frame's id, title, content type and SHA-256 (plus `source_sha256` for a converted chat page), or the file's name, type, size, SHA-256 and render tier |
| `frames/<frame-id>.html` | One file per HTML frame, including each Atlas Chat page |
| `frames/<frame-id>.json` | A chat frame that pull cannot write as HTML, such as a page citing retained media or an older block page; push can only carry it unchanged |
| `frames/<frame-id>.queries.json` | Optional: the read-only queries a frame's kit elements bind to, as an object mapping each query name to `{"tool": "<capability>", "arguments": {...}, "pick": "<optional.path>"}`. Pull writes it for a chat page; you write it for frames you author |
| `<filename>` | The file of a file artifact |
| `.revyl-artifact-base` | The revision and hashes you pulled; push compares the folder against it |
| `.revyl-artifact-check.json` | Written by check: how many checks in a row the folder has needed |

Atlas Chat stores each page as a JSON envelope. Pull writes the page's HTML
as `frames/<frame-id>.html`, with each evidence id rewritten to the Atlas
observation it names, and its queries as `frames/<frame-id>.queries.json`, so
you check, preview and edit it like any HTML frame. While that HTML is
unchanged, push carries the stored envelope, which keeps the values and renders
it captured; once you edit it, push sends it as a new HTML frame.

Pull refuses to write into a folder that is not empty, that holds another
artifact, or that has local edits. Pass `--force` to write anyway and discard
those edits.

## Check a folder

```bash
revyl artifact check ./review            # summary and repair instructions
revyl artifact check ./review --json     # the server's validate response
revyl artifact check ./review --write    # also save the server's lossless fixes
revyl artifact check ./review --strict   # also fail a degraded artifact
```

Check sends the folder's HTML frames and each frame's
`frames/<frame-id>.queries.json` to Revyl. Revyl runs every declared query
itself, with your credentials, and lints each frame against the artifact kit:
its elements, attributes, bindings, evidence IDs and security rules. Check never
sends query results. It works on a pulled folder and on a new folder that holds
only `manifest.json` and its frames.

Every problem has a code, a severity, the element, attribute and line, a
message, the expected values and a suggestion. Errors reject the artifact,
warnings degrade it (the element renders with a visible marker), and notes are
taste hints or fixes the server applied. The human output is one line per frame
plus the server's numbered repair instructions; `--json` prints the server's
response unchanged. When frames use an `rv-action` (or `data-rv-action`) that
only Atlas Chat runs, which is every action except `open_in_atlas`, check adds
a note on stderr: a reader who opens the artifact outside Atlas Chat won't see
those buttons.

| Status | Exit code |
| --- | --- |
| `pass`, `repaired` | 0 |
| `degraded` | 0, or 2 with `--strict` |
| `rejected` | 1 |
| Validation unavailable (`error_code` `validation_unavailable`) | 69 |

When the backend cannot validate, the error says why and whether to retry. A
validator that is only unreachable for now says to try again in a few minutes.
A backend that is not set up to validate, or that predates validation, says
retrying won't help. Either way, `push` still publishes plain HTML frames
unchecked, refuses frames that declare queries or use kit elements, and
`revyl artifact preview --offline` renders the frames locally.

`--write` saves the server's HTML, with its lossless fixes applied (such as an
enum value in the wrong case), into each frame that passed or was repaired.
Frames that are degraded or rejected keep your file.

Check counts consecutive attempts in `.revyl-artifact-check.json` and sends the
count, at most 50, as the `X-Revyl-Check-Attempt` header. A check that is not
rejected, or a successful push, resets the count.

## Preview a folder

```bash
revyl artifact preview ./review             # prints the preview page path
revyl artifact preview ./review --open      # also opens it in your browser
revyl artifact preview ./review --offline   # never asks Revyl for values
```

Preview renders the folder's current files into
`.revyl-artifact-preview.html` inside the folder. Each HTML frame renders inside
the Revyl kit's frame document, in an `<iframe sandbox="allow-scripts">` under
the kit's Content-Security-Policy: only the kit runtime runs, and every network
request is blocked. When frames use kit elements, preview asks Revyl to check
them, as check does: the kit elements show the captured values of declared
queries, and every capture the check accepts shows as a grey placeholder,
because the preview does not download images. Without a session or a reachable
validator, or with `--offline`, the frames render unbound, the page says why
when they declare queries, and every well-formed evidence id shows as a
placeholder. The page uses the app's dark theme, fits a phone's width, and
shows several frames as tabs, one frame at a time, as the app does. Preview
opens a browser only with `--open`.

## Push your edits

```bash
revyl artifact push ./review
revyl artifact push ./review --summary "Tighten the summary frame" --json
```

Push re-hashes every frame. It sends the body only for frames that changed and
carries the others by id and SHA-256. Edit `manifest.json` to rename the
artifact or a frame, reorder frames, remove a frame, or add one (give it a new
UUID and create `frames/<id>.html`). For a file artifact, push uploads the file
only when it changed. After a successful push, the
folder records the new revision as its base.

To create a new HTML artifact, push a folder you never pulled: write
`manifest.json` with a `title` and a `frames` list of `{"id": "<uuid>", "title": "..."}`
entries, leave out `artifact_id`, and create each `frames/<id>.html`. `kind` is
optional: a new artifact without one is HTML. Push checks
the frames, creates the artifact, visible to your organization,
reports its id as `artifact_id` with `"created": true`, and records it as the
folder's base, so later pushes publish revisions of it.

Before an HTML artifact publishes, push runs the same check. A rejected
artifact publishes nothing: push prints the repair instructions and exits 1
with `error_code` `artifact_rejected`. When Revyl cannot validate right now,
push refuses a folder whose frames declare queries or use kit elements (exit
69, `validation_unavailable`) and publishes plain HTML frames unchecked. The
`--json` result reports `check_status`. Push publishes your files as they are,
so run `revyl artifact check --write` first to keep the server's fixes.

When the check reports that the server captures queries on publish, push also
sends each frame's declared queries and the kit version it validated against.
Revyl runs those queries as you, stores the results with the revision, and the
artifact viewer renders the same values preview showed. A frame that declares
queries is sent in full on every push, so its values are captured again,
except an unchanged chat page, which keeps its envelope's values. A
server that does not capture queries would publish those frames without their
values, so push refuses the folder (`error_code` `queries_not_captured`) and
publishes nothing. Folders without queries push as before.

Push names the revision you pulled as the expected latest revision. If someone
published a newer revision since, push publishes nothing, leaves your files as
they are, and exits non-zero with `error_code` `revision_conflict` and the
`latest_revision_id`. Pull the latest revision into a new folder, reapply your
edits there, and push from it.

## Flow arrows

An `<rv-flow>` joins its steps with arrows. When the published artifact opens,
Revyl looks up the transitions Atlas recorded between the screens of the
captures its frames cite, and the flow draws an arrow solid when Atlas recorded
a transition from one step's screen to the next, in that direction, in any run
of the app. A capture of a screen's variant, such as its keyboard state, counts
as that screen. Every other arrow is dashed, with a note that its transition was
not recorded: a step whose two screens Atlas never saw in that order, a missing
step, or an arrow the lookup could not answer in time. Preview has no Atlas
data, so it draws every arrow dashed.

A solid arrow shows that Atlas recorded the transition, not that one run took
the whole path. To show a path that happened, take every step from one run.
Read the run's `report_id` from `atlas.observation` or `atlas.report`, then
scope `atlas.graph` to it, which returns that run's screens, a capture of each
from that run, and its recorded transitions in one call:

```bash
revyl tools call atlas.graph '{"app": "<app-id>", "report_id": "<report-id>"}'
revyl atlas graph --app <app-id> --report-id <report-id> --json
```

## Upload a file

```bash
revyl artifact upload ./report.pdf --title "Release report"
revyl artifact upload ./capture.mp4 --json
revyl artifact upload ./capture.mp4 --artifact <artifact-id>   # new revision
```

Upload creates a file artifact visible to your organization, or publishes a new
revision of the file artifact that `--artifact` names. The CLI hashes the file locally and streams it to storage: files up to 64 MiB go in
one request, larger ones in parts. Only the transfer of the bytes, or of a
single part, is retried. Revyl then verifies the file's size, SHA-256 and real
type before it publishes anything. Images, videos and PDFs render inline;
anything else, including HTML and SVG files, is offered as a download.

## Delete an artifact

```bash
revyl artifact delete <artifact-id>                  # asks first
revyl artifact delete <artifact-id> --force --json
```

Delete removes an artifact for good, with every revision of it. It needs the
Member role and an artifact you can see. Without `--force` it asks first, and
with `--json` or no terminal to ask in it refuses instead. An artifact Atlas
Chat still keeps in its own tables is refused with `error_code`
`chat_artifact`. `--json` prints `revyl_artifact_deleted.v1`: `success`,
`artifact_id`, `title`.

## Agent runs and attribution

A revision records who published it. When your coding agent runs the CLI, the
revision is attributed to that agent. Inside a Revyl agent run, where
`REVYL_AGENT_RUN_ID` is set, push and upload send that run id, and Revyl checks
that it matches the run your key belongs to.

## Agent tools

The `revyl tools` catalog exposes `artifacts.list` and `artifacts.pull` as
read-only tools. `artifacts.pull` always writes to `./<artifact_id>`. Check,
push, upload, preview, open, link, get, download and delete are not in the
catalog: they read or write a local folder or file you choose, open a browser,
publish revisions, or delete for good, and `artifacts.revisions` already gives agents each revision's link,
so run them as CLI commands. The
`revyl-artifacts` skill (`revyl skill install --name revyl-artifacts`) teaches
a coding agent the kit and this check, preview and push loop.
