# Composable agent investigations

The CLI tool catalog lets shell-capable agents discover a small operation,
inspect its JSON input schema, and call it using the same authenticated CLI
implementation as a human. It needs a shell, not an MCP client: Revyl's MCP
server, which `revyl mcp serve` relays to, doesn't expose the catalog.

```bash
revyl tools search "device logs"
revyl tools describe reports.logs
revyl tools call reports.logs '{"execution_id":"<EXECUTION_UUID>","tail":50}'
```

Use `-` instead of the JSON argument to read from stdin and avoid shell
quoting or command-history storage. Annotation bodies also reach the child
command through stdin; other validated fields become command arguments.
Never pass credentials or secrets as tool arguments. Calls reject
unknown parameters, invalid types, invalid UUID references and unsupported
limits. Arguments become individual argv entries; they are never shell code.
Each call has a 60-second execution budget and a 120,000-byte result budget.
Oversized results fail explicitly; they are never returned as truncated JSON.
`tools call --max-output-bytes` can lower that budget (4,096–120,000 bytes).
Tool execution and JSON argument validation failures from `call` and `hydrate`
return a versioned JSON error on stdout and a
nonzero exit status. The error carries `code`, `retry_unchanged`, and `recovery`
with concrete tool arguments when available. Oversized report reads suggest a
bounded overview; that recovery does not mean the whole report was analyzed.
Timeouts, missing evidence, unavailable resources, authentication failures, and
uncertain writes have separate codes. When Revyl refuses an `agents.run` or
`agents.stop` call, such as a turn sent to a busy conversation, the error
carries the agent runs API's own code, such as `agent_conversation_busy`, or
`write_refused` when the refusal has none, and nothing was started or stopped.
An `agents.run` refused with a code that says no run started, such as
`credit_check_unavailable`, is a refusal too, unless an earlier attempt may
have started the run: then it returns `write_outcome_unknown`, with the
arguments to call again in `recovery`.
A refused `agents.get`, `agents.list`, `agents.wait` or `agents.resources` call
carries the CLI's or API's own code and next step, such as
`agent_run_not_found`. When the API or the CLI rejects an argument, such as an
unsupported `device_model` or `os_version` on `explorations.launch` or
`tests.run`, the error is `invalid_arguments` with their own message, which
lists the supported values; `retry_unchanged` is false and nothing was
started. A read whose command exits nonzero after printing its JSON result,
such as `explorations.status` for a failed exploration, returns that result
and exits 0.
Raw child stderr is not forwarded.

`tools search` and `tools describe` need no login. Calls use normal CLI auth
and routing. Specify the intended environment through the existing CLI
configuration before investigating. Permissions remain enforced by the backend.

Atlas tools read All branches unless you pass `branch_id` (that branch's
evidence) or an exact build UUID in `build`. Results and suggested follow-up
commands keep the branch.

`builds.list` reads All branches, like `revyl build list --app`. Pass `branch`
to list one Revyl branch; if no Revyl branch has that name, it lists builds built
from the Git branch of that name, and `branch_filter_kind` says which filter
applied. Page with `page` and `limit`. A filtered page can be empty; keep paging
while `has_next` is true.

Atlas scope-aware tools accept `device_model` and `runtime`, independently or
together, mapping to `--device-model` and `--runtime`. The tool argument is
`runtime`, not the backend field name `device_runtime`:

```bash
revyl tools call atlas.graph '{"app":"<APP_UUID>","device_model":"Pixel 7","runtime":"Android 14"}' --read-only
```

They also accept the map's other filters: `range` (`recent`, `1d`, `7d`, `30d`
or `all`), `report_id`, `test_id`, `workflow_execution_id` and, on graph reads,
`launch` as a list of up to eight `KEY=VALUE` terms, or `KEY` for runs
launched with that key set. Launch terms reach the child command on stdin, never
as arguments. `atlas.filters` lists the available keys and values with run
counts; secret launch keys never list values and filter only by whether they
were set.
`atlas.graph` accepts `flows` and `atlas.screen` accepts `details`.

```bash
echo '{"app":"<APP_UUID>","launch":["REGION=EU"],"range":"7d"}' | revyl tools call atlas.graph - --read-only
```

## Consequential operations

`explorations.launch`, `tests.run`, `agents.run` and `agents.stop` are writes
and are rejected by `--read-only`. Obtain the user's authorization for the
target and scope before invoking them. `explorations.launch`, `tests.run` and
`agents.run` return after dispatch without waiting for completion. Exploration defaults to
one explorer and a ten-minute maximum; inspect its schema for explicit overrides.
Called inside an agent run, `agents.run` starts a subagent: a run that another
run started, which works in parallel with it and whose `parent_agent_run_id`
names that run. A subagent runs on the model, effort and speed of the run that
started it, so `agents.run` inside an agent run takes no `model`, `effort` or
`fast`. Inside an agent run, wait for the explorations, tests and
subagents it launched with `agents.wait` and `children: true` rather than
polling, then read the outcomes with `explorations.status`, test history and
reports; outside an agent run, check those directly. `explorations.status`
returns its JSON whether the exploration succeeded or failed; `.outcome` and
`.success` say which, and each `.explorer_sessions` entry carries
`.error_message` with the reason when that explorer's session failed or was
blocked. Dispatch
requests are sent once: a `write_outcome_unknown` error may still have launched
work, so inspect existing runs before trying again. To retry `agents.run`, pass the same
`idempotency_key`, which returns the run Revyl already accepted instead of
starting a second one. Follow an agent run with `agents.wait`, passing its
`agent_run_id` or `children: true`, the default without an ID, but not both:
each call waits at most `"55s"`, `"30s"` by default, and returns the `revyl agent wait --json`
object even when a run failed, was stopped or is still going, so call it again
while `wait_timed_out` is true. Backend permissions still apply when
an agent has permission from the user.

## Discover capabilities

| Family | Capabilities |
| --- | --- |
| `apps`, `builds` | Find apps, list builds, inspect a build job, page through exactly attributed executions |
| `tests` | Find a bounded test sample, read current instructions/device targets/configuration, check each test's newest run on a Git branch or commit, page through one test's history or every test's on a branch or commit, inspect saved versions, launch an existing test when authorized |
| `explorations` | Launch a focused exploration when authorized and read its progress/report |
| `atlas` | Orient, search, inspect exact captures, traverse neighbors/edges, inspect source reports, project selected reports, compare observed build evidence |
| `reports` | Read a report/summary and drill into device logs, network, CPU/memory, or captured device state |
| `sessions` | Discover Explore and test sessions for an app, build, Git branch or commit, read their reports, and inspect performance, logs, network or device state without a test execution |
| `annotations` | Read threads, create a grounded annotation, reply with an idempotency key |
| `agents` | Start a turn of Revyl's agent when authorized, wait for runs, read and list runs and what they created, list agent templates and the models, efforts and speeds a run can choose, stop a run and everything under it |
| `artifacts` | List the organization's artifacts and pull one into `./<artifact_id>` ([Work with artifacts](artifacts.md)) |

`revyl tools search` is the current executable inventory. Its schema is derived
from a curated subset of the owning commands' flags. File downloads, browser
launches, arbitrary paths for output, credential changes and implicit sharing
are not part of this catalog; the one download is `artifacts.pull`, which
writes only to its fixed `./<artifact_id>` folder. `revyl artifact check`,
`push`, `upload` and `preview` stay out of the catalog because they publish
revisions or read and write a folder the caller chooses. Existing CLI commands remain available
separately.

`revyl tools cookbook` lists reusable workflows. Read a specific one with
`revyl tools cookbook failed-build`, `atlas-drilldown`, `compare-builds`,
`explore-diagnostics`, `branch-status`, `existing-findings`, or `annotate-evidence`. These instructions are available inside the binary, so
local agents and sandbox agents can learn the same investigation patterns.

## Cookbook: failures into Atlas, then down into logs

1. Find an app with `apps.list`, then its versions with `builds.list`. App
   discovery accepts `limit`/`offset`; builds accept `limit`/`page`. Use exact
   UUIDs from results; execution IDs, report IDs and screen IDs are different.
2. Call `builds.runs` with `build_id`, `page` and `limit`. Select failed
   executions from that page. Follow `has_next` if the investigation requires
   more pages; no failures on one page is not proof of a healthy build.
3. Call `reports.inspect` with `reference_id` set to the execution UUID and
   `id_kind: "execution"`. Start with `section: "overview"`, then filter/page
   `steps` or `actions`. Read effective outcomes, validation results and capture
   availability. A failed execution can contain successful steps. Preserve the
   returned report ID and execution ID.
4. Call `atlas.from_reports` with `app` and up to five report UUIDs in
   `reports`. Keep every per-report membership entry, including unmapped ones.
   The graph contains the report's observed evidence, not only its failing step.
5. Call `reports.logs` on the selected execution. Narrow `grep` or `level`
   before increasing `tail`. `matched_before_limit`, `matched`, `truncated`
   and `partial` describe different boundaries: matching lines, returned lines,
   output truncation and a capture still in progress.
6. Follow the evidence with `reports.network`, `reports.performance` or
   `reports.state` as needed. Missing capture is not a zero measurement.
   Run-level CPU/memory cannot identify the highest-CPU screen.

## Cookbook: Explore sessions and captured performance

Start app-activity questions with `sessions.list`, not `builds.runs`: Explore
reports can exist without any test execution. The server applies `app`, `build`,
`source`, `status`, `platform`, `from`, `to`, `branch` and `git_commit_sha`
before pagination. The tool defaults
to `status: "all"`, including active sessions; use `status: "running"` for only
active sessions. Direct `device history` retains its finished-session default
unless `--status all` is supplied. Date boundaries
are timezone-aware and the upper bound is exclusive. Follow `offset` and `total`.

```bash
revyl tools call sessions.list '{"app":"<APP_UUID>","source":"explore","limit":5}' --read-only
revyl tools call sessions.performance '{"session_id":"<SESSION_UUID>"}' --view --read-only
revyl tools call sessions.logs '{"session_id":"<SESSION_UUID>","tail":50}' --read-only
```

Select one to five sessions before downloading diagnostics. `sessions.report`
returns the exact report ID for `atlas.from_reports`. Session diagnostics use
the session report endpoint, never an execution-ID fallback. The equivalent
direct commands are `revyl device history --app <APP_UUID> --source explore --json`
and `revyl run perf <SESSION_UUID> --id-kind session --timeline --json`.

`sessions.report` defaults to `no_actions: true`, retaining step outcomes while
omitting bulky action details. Use `no_steps: true` for summary-only orientation,
or use `reports.inspect` to select action details without returning every action. The direct command's
additive `--no-actions` and `--no-steps` flags preserve its full-detail default.

### Progressive report reads

```bash
revyl tools call reports.inspect '{"reference_id":"<SESSION_UUID>","id_kind":"session","section":"overview"}' --read-only
revyl tools call reports.inspect '{"reference_id":"<SESSION_UUID>","id_kind":"session","section":"steps","status":"failed"}' --read-only
revyl tools call reports.inspect '{"reference_id":"<SESSION_UUID>","id_kind":"session","section":"actions","step_id":"<STEP_UUID>","limit":5}' --read-only
revyl tools call reports.inspect '{"reference_id":"<SESSION_UUID>","id_kind":"session","section":"field","step_id":"<STEP_UUID>","action_id":"<ACTION_UUID>","field":"/reasoning"}' --read-only
```

The direct equivalent is `revyl run inspect <REFERENCE_UUID> --id-kind session`;
use `--section`, `--step-id`, `--action-id`, `--status`, `--grep`, `--offset`, and
`--limit` for the same investigation. Its default is a readable overview;
`--json` emits the compact machine contract. Existing `device report --json`
and `test report --json` full exports keep their contracts.

Pages contain at most 100 items and 48,000 bytes. `total` counts candidates in
the selected report/step/action scope; `matched` counts them after regex and
step-status filtering. Search evaluates full fetched values before compaction.
`returned`, `offset`, `next_offset`, and `truncated` describe pagination.
`omitted_fields` lists large fields removed from each item, with JSON pointers,
encoded byte lengths, and short string previews. `excluded_fields` separately
names intentionally unfetched content. Finishing a page sequence does not mean
omitted fields or external captures were inspected.

For any field, select its stable step/action IDs and use `section: "field"` with
an RFC 6901 pointer relative to that report, step, or action. Field pages contain
up to 4,000 Unicode characters of **encoded JSON**, with character offsets;
pass the first chunk's `field.version` as `field_version` on continuations,
concatenate `field.content` chunks, then decode the completed JSON. A changed
field returns `evidence_changed` instead of mixing versions; select a stable
nested text field when a collection contains expiring media URLs. `limit`
applies to item pages, not field chunks. Full LLM call payloads are excluded.
The CLI currently narrows the existing backend context response locally;
action reads and fields that traverse actions still fetch all actions. `updated_at` identifies the returned
report revision, but live reports can change between reads; these are not
snapshot-isolated cursors.

Use `reports.logs` / `sessions.logs` with `grep`, `context` (0–20 surrounding
lines), and `limit`/`offset` to investigate stack traces. `match_line_numbers`
identifies matched source lines; `lines` also includes deduplicated context and
one-based `line_number`. `next_offset` continues through matching lines.
`tail` instead returns the latest matches and cannot combine with pagination.
`matched_before_limit` counts all matches in the parsed capture; `partial`
identifies a capture still in progress. Parser failures are errors, never a
successful search of a silently truncated file. Zero matches in a complete
capture differ from `evidence_unavailable`.

A finished iOS run in fast mode keeps its video, steps and device logs but has
no device state, network capture, hardware metrics or runtime-checker findings.
`run summary` then sets `artifacts.not_captured_reason`, and state, identity,
network and perf reads fail with `evidence_unavailable` saying fast mode skipped
them; waiting or retrying does not produce them.

iOS builds compiled with ThreadSanitizer, AddressSanitizer, or
UndefinedBehaviorSanitizer also run with Main Thread Checker.
Their reports are deduplicated into `runtime_checker_findings` on
`reports.get` / `test report --json` and `reports.summary` / `run summary`:
each finding has a `kind` (`tsan_data_race`, `tsan_swift_access_race`,
`tsan_other`, `main_thread_checker`, `address_sanitizer`,
`undefined_behavior_sanitizer`), `title`, `occurrences`, and demangled
`stacks`. Nullable `first_observed_at` and `last_observed_at` are UTC observation
times for the timed occurrences in each group. Each occurrence carries its
observation time from guest-local capture; these approximate when the checker
header was read, not the exact time of the underlying violation.
Untimed occurrences still count without clearing known observation times. Older
reports and groups with no timed occurrences have missing or null timestamps.
The web report maps available times to its recording and supports seeking to either
endpoint. In `reports.inspect`, read `/runtime_checker_findings` as a field.
A report with no findings returns it as an empty list.
Absolute source paths in new findings are shortened to the filename, line, and
column; relative source paths are preserved. This applies to locations, stack
frames, summaries, and diagnostic excerpts. Existing saved reports are unchanged.
TSan grouping uses app stack symbols and source locations before shortening paths,
keeping distinct race sites separate.
The diagnostic excerpt is only in the web report. Device logs do not contain
complete sanitizer output. An absent findings field does not prove an app is
free of runtime issues: the build may lack instrumentation, capture may be
unavailable, or the exercised code may not have triggered a diagnostic.
AddressSanitizer normally terminates the app after a memory violation;
UndefinedBehaviorSanitizer may report and continue, depending on build and
runtime options. Findings do not require the test itself to pass.

Experimental simulator sessions with framework-warning capture enabled can also
return `swiftui_runtime_warning` and `uikit_runtime_warning`. These findings use
fixed summaries, with a small allowlist of SwiftUI explanations, and contain no
raw diagnostic excerpt. Available main-app frames carry `app_image` UUID,
architecture, and relative offset metadata. Available symbols resolve function
names and source filenames/lines; unresolved frames retain `Symbol unavailable`.
For source lines, place the matching simulator-build `App.app.dSYM` beside
`App.app` in the same uploaded ZIP, using your app's bundle name, then rerun.
Keep the signed app unchanged. Symbols must match the binary UUID and architecture;
symbols from another build cannot identify the source accurately. Inspect the
first source-bearing app frame and its callers rather than treating it as a
confirmed root cause. An empty stack means no verified app frames were available.
These framework
warnings currently have null observation times and cannot seek the recording.
They do not require a sanitizer build, but are not enabled by default and do not
guarantee coverage of all framework or Auto Layout warnings.

For iOS simulator crashes, include the matching `App.app.dSYM` beside `App.app`
in the same ZIP. Standard simulator tests can then show source lines for the
executable and its debug dylib without enabling framework warnings. Fast
diagnostics and hosted simulators skip this lookup. Uploading only the `.app`
directory omits a sibling dSYM. If lookup is unavailable,
`revyl test report` still shows the original crash frames and any source lines
the OS supplied.

Screenshot and video URLs remain evidence locators. Retrieving a URL does not
inspect pixels or motion. Shell agents can open selected media with their image
or video tools; hosted Atlas Chat currently attaches exact Atlas observations,
not arbitrary report screenshot URLs, and cannot inspect transition clips.

Each action with a screenshot carries `screenshot_reference`, a
`revyl:report_action/<report-action-id>` reference to it, and
`screenshot_reference_taken`: `after_action` when it was taken just after the
action, or `before_action` when only the screen before it was kept. `run inspect
--section actions`, `device report --json` and `test report --json` all carry
both. A frame taken just after an action can still show the screen from before
the action took effect, so caption it by the screen you see in it, not by the
screen the action should have led to. In a hosted agent run,
each Atlas capture an Atlas read returns carries a
`revyl:observation/<observation-id>` `reference`. `agents.evidence`
(`revyl agent evidence <reference>`) opens either one: a hosted agent run gets
the image attached to the result, and a shell agent gets a `download_url` that
lasts an hour to open with its image tools. An agent run's answer cites the
image as `![what it shows](<reference>)`. The references are listed in the
[agent runs reference](https://docs.revyl.com/reference/agent-runs#evidence-references).

Network tools default to 50 compact requests, omitting headers and body previews
and removing URL credentials, query strings and fragments. `matched` is the total
after filtering; `returned`, `offset` and `has_more` describe the page. Use
`min_duration_ms` and `slowest_first` to investigate latency, then page or narrow by
host, status, failure or recording time. The direct `run network` command offers
the corresponding `--limit`, `--offset`, `--min-duration-ms`, `--slowest-first` and
`--compact` flags; its existing unbounded/full-detail defaults remain unchanged.

Performance tools include a bounded timeline by default; the direct `run perf`
command adds it only with `--timeline`. Up to 302 actual samples preserve CPU
and memory peaks, alongside up to 16 timestamped action captures. All samples
still contribute to summary statistics. `time_reference` distinguishes recording
time from time since capture began. An `alignment_notice` identifies historical
clock inconsistencies: screenshots can be browsed separately but must not be
associated with metric spikes. A nearby capture never proves causality.

Initial Atlas orientation defaults to all builds and all surfaces, using the
existing summary-backed paths where eligible. Name a build explicitly when
needed; its coverage may be much smaller than the whole app. A narrowed result
must retain its scope, especially after recovering from a failed broader read.
`atlas.search` matches every supplied keyword across names, descriptions, actions
and labels; it is not embedding search. Use short concepts, then traverse
`atlas.neighbors` to build the connected scope.

For a test-first investigation, use `tests.history` with `test_id`, `limit` and
`offset`. Add `branch` or `git_commit_sha` to keep only that test's runs on a
Git branch or at a commit, or pass either one without `test_id` to read every
test's runs there, newest first. Each run names its test in `test_id` and
`test_name`. Read `has_more`, and add `shown_count` to `offset` for the next
page, before claiming a complete execution history. Compare relevant
successful runs of the same test/build/configuration; differing context is a
confounder, not proof of the cause.

For a branch-first investigation, use `tests.status` with `branch` or
`git_commit_sha`. It returns every test's newest matching run in one response,
failed first, with counts across all of them, so there is no page to follow. A
test with no matching run isn't listed. Add `since`, such as `7d`, to count
each test's finished runs and passes in that window. Pass `test_id` to read only
that test's newest matching run; with `test_id` alone, it reads that test's
newest run on any branch. A test that a workflow run has queued before its
device session starts counts as running, with `status: "queued"` and a
`workflow_task_id` instead of a `task_id` and `session_id`.

`tests.get` (also `revyl test inspect <TEST_UUID> --json`) reads the current
definition, including instructions, validations, saved device targets and
run configuration. `tests.configuration` reads just the saved configuration.
These are current settings, not a reconstruction of a past run's definition
version or resolved overrides. An empty configuration does not establish the
defaults or launch arguments used by a run.

`tests.list` uses the bounded `revyl test query` command. `app`, `search` and
`platform` filter on the server before `limit`/`offset` pagination; results
sort by name. The optional `tag` name filter applies to the fetched page.
`filter_scope` distinguishes these cases. Preserve `scanned_count` and follow
`next_offset` while `has_more` is true, even when tag filtering leaves an empty
page. `total` describes the server-filtered cohort before local tag filtering,
and is null if unavailable; a full page then conservatively indicates more rows.
`status_counts` are the Tests page's Total, Passing, Failing and Not run numbers
for the app (or the organization), unaffected by `search`, `platform`, `tag` or
paging: each test counts by its latest finished run, and cancelled, timed-out
and errored runs count as failing. They are null when the server could not
count in time. Each row carries the page's `last_status`,
`last_execution_time` and `last_execution_id`.

## Cookbook: test status on a Git branch or commit

`revyl tools cookbook branch-status` prints the recipe for finding which tests
fail on a Git branch or at an exact commit and tracing each failure to its
report:

1. Call `tests.status` with `branch` or `git_commit_sha`. Each row has the
   test's `test_id`, its newest run's `run_result` (`failed`, `running`,
   `unknown` or `passed`, failed first) and that run's `task_id`, which is its
   execution ID. Add `since`, such as `7d`, to count only runs in that window
   and add each test's finished runs and passes.
2. Call `tests.history` with a failing test's `test_id` and the same `branch` or
   `git_commit_sha` to compare its newest failure with earlier runs there.
   Check each run's `git_commit_sha` and `has_uncommitted_definition_changes`
   before blaming a code change.
3. For up to five failures, call `reports.inspect` with `reference_id` set to
   the `task_id` and `id_kind: "execution"`, then `reports.logs` with that
   `execution_id`.
4. Call `sessions.list` with the same `branch` or `git_commit_sha`, adding `app`
   to keep one app's sessions. A session without a `test_execution_id` ran no
   test, such as an Explore session.

```bash
revyl tools call tests.status '{"branch":"<branch-name>","since":"7d"}' --read-only
revyl tools call tests.history '{"test_id":"<TEST_UUID>","branch":"<branch-name>"}' --read-only
revyl tools call reports.inspect '{"reference_id":"<TASK_UUID>","id_kind":"execution","section":"overview"}' --read-only
revyl tools call sessions.list '{"branch":"<branch-name>"}' --read-only
```

`git_commit_sha` takes a full lowercase 40- or 64-character SHA and matches only
runs whose test definitions came from that commit. `tests.history` and
`sessions.list` match `branch` against the Git branch a run's tests came from
and the Revyl branch its build came from. `tests.status` uses the Git branch,
else the build's Revyl branch, as
[How test status matches and counts runs](run-tests-from-git.md#how-test-status-matches-and-counts-runs)
explains. A test with no run on the branch or commit isn't listed, so its
absence isn't a pass.

A Revyl server that can't filter by Git branch or commit yet refuses these
arguments with `invalid_arguments`, never with unfiltered results. The one
exception is `sessions.list` with `app` and `branch`: it lists sessions whose
build came from that Revyl branch and adds
`"branch_matched_revyl_build_branch_only": true`.

## Cookbook: compare build evidence

For any two filter scopes, or for screens seen under only one value of a
filter, use `atlas.diff`. It returns bounded only-in-A, only-in-B and shared
lists with totals instead of both full graphs:

```bash
revyl tools call atlas.diff '{"app":"<APP_UUID>","a":["build=<BASE_UUID>"],"b":["build=<HEAD_UUID>"]}'
revyl tools call atlas.diff '{"app":"<APP_UUID>","b":["build=latest"]}'
revyl tools call atlas.diff '{"app":"<APP_UUID>","partition_by":"device_model"}'
```

The second call answers which screens have no capture from the latest build:
side A is every build and side B the latest, so `screens.only_a` lists them. A
side's `build` takes `latest`, `all`, a version or an exact ID. When the app has
one build, both sides match and `only_a` is empty.

`atlas.brief` returns the common build, branch, device and OS values inline,
so they can be passed straight to `atlas.diff`. `atlas.graph` adds them only
with `with_filters: true`; pass it only when no filter values are known yet.
A `tools search` that matches at most 6 tools includes each one's
`input_schema`, so a narrow search can replace a separate `describe`.

`atlas.compare_builds` keeps both full build graphs:

```bash
revyl tools call atlas.compare_builds '{"app":"<APP_UUID>","base_build":"<BASE_UUID>","head_build":"<HEAD_UUID>","limit":100}'
```

The result compares current Atlas screen and transition identities supported
by the two builds. It retains both graphs, projection metadata, and a `partial`
indicator. `observed_only_in_head` does not mean newly implemented;
`observed_only_in_base` does not mean removed. Shared identity does not establish
pixel equality or even a verified logical-screen match: Atlas can over-group
distinct screens. Open the exact captures and establish correspondence before
making visual-drift claims.

The direct commands are also available:

```bash
revyl build runs <BUILD_UUID> --page 1 --limit 20 --json
revyl atlas from-reports --app <APP_UUID> --reports <REPORT_UUID>,<REPORT_UUID> --json
revyl atlas compare --app <APP_UUID> --base-build <BASE_UUID> --head-build <HEAD_UUID> --json
```

## Query-backed view contract

For supported reads, `tools call ... --view` returns `{ "view": ..., "data": ... }`.
The view is a small serializable recipe:

```json
{
  "version": 1,
  "renderer": "atlas_build_comparison",
  "query": {
    "tool": "atlas.compare_builds",
    "arguments": {
      "app": "<APP_UUID>",
      "base_build": "<BASE_UUID>",
      "head_build": "<HEAD_UUID>",
      "limit": 100
    }
  }
}
```

Pass only the `view` object to `revyl tools hydrate -`. Hydration executes the
same read under current authorization and returns a refreshed envelope. Store
the recipe rather than signed media URLs. Views refresh current evidence;
they are not immutable result snapshots. Use exact build UUIDs and absolute
`from`/`to` times when applicable; moving build aliases, relative calendar
windows (`since`, and `range` other than `all`) and launch filters are rejected. Numeric network `since`/`until` offsets remain valid
because they refer to seconds within an exact execution.

Renderer names are fixed by the catalog. They describe a native UI binding,
not executable React, HTML, JavaScript or arbitrary layout. The CLI validates
and hydrates recipes; a host must implement the corresponding renderer before
offering that view. The initial contract includes Atlas graphs, report
projections, build comparisons, reports, device logs, network requests,
performance timelines and execution/session tables.

Hydration is always read-only. `tools call --read-only` also rejects mutations.
Annotations are separate explicit calls; inspect the exact capture first and
reuse `client_request_id` when recovering an uncertain write. A failed or
timed-out mutation can have completed remotely: read back before retrying.

## Boundaries

The catalog exposes existing reads and bounded compositions. It does not add
organization-wide diagnostic indexing, screen-time performance attribution,
arbitrary locale cohorts, launch-argument cohorts outside Atlas launch filters, Figma discovery or OAuth, persistent
chat history, or shared saved views. A query that needs one of those facilities
must report the missing capability instead of simulating an answer.
