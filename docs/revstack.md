# Install revstack skills from the CLI

[revstack](https://github.com/RevylAI/revstack) is a set of slash skills that
prove a change on Revyl with the `revyl` CLI:

| Skill | What it does |
|-------|--------------|
| `/proof` | Plans which of the skills below a change needs, runs them within a stated budget, and publishes one proof page |
| `/verify` | Verifies the current change on one bounded Revyl session and ends with PASS, FAIL or INCONCLUSIVE |
| `/chaos` | Attacks one flow the way an impatient, distracted user would and rates what broke |
| `/repro` | Reproduces a bug report with minimal steps, a recording, logs and requests |
| `/matrix` | Runs one flow across a bounded matrix of devices, OS versions and display settings |
| `/perf` | Measures one flow against a baseline build on the same device model |
| `/explore` | Runs one bounded exploration and reads the resulting Atlas map |

Each released CLI embeds one pinned revstack release, so installing these
skills needs no network access and no other tool.

## Install

```bash
revyl skill install revstack                 # all seven
revyl skill install verify chaos             # only the ones you name
revyl skill install revstack --claude --yes  # one agent, no prompts
revyl skill install revstack --global        # user scope instead of the project
```

`revyl skill install` without names also offers `revstack` in its picker,
beside each of the seven. The skills install where the CLI's own skills do:
one shared package per skill in `.agents/skills/`, with per-skill links in
`.claude/skills/` for Claude Code, or a copy per agent with `--copy`. They keep
revstack's names, so their slash commands stay `/proof`, `/verify` and so on.
`--all` still means every CLI and MCP skill; revstack installs only by name.
An install of revstack skills alone doesn't write the Revyl skill index into
the repository's `AGENTS.md`.

An existing package with the same name is left unchanged unless you pass
`--force`, which replaces it. That includes a revstack skill you installed
another way, such as with `npx skills add revylai/revstack`.

## See what is installed

```bash
revyl skill list                     # names the revstack release this CLI carries
revyl skill list --all --json        # each skill, plus a bundles entry with version and sha256
revyl skill list --installed --json  # installed packages, with source RevylAI/revstack@<version>
revyl skill show verify              # print a revstack SKILL.md
revyl skill show chaos --reference probes
```

## Update

```bash
revyl upgrade
revyl skill update
```

A newer CLI can carry a newer revstack release. `revyl skill update` refreshes
the revstack packages Revyl installed and leaves edited ones, reporting them;
it ignores revstack packages that another tool installed, and keeps one that a
newer revstack release dropped.

## How the CLI gets revstack

RevylAI/revstack stays the source, and Git holds only a pin:
`revyl-cli/skills/revstack.json` names the repository, the release tag, the
release asset URL pattern and the asset's SHA-256. From `revyl-cli/`:

```bash
make revstack                        # download, verify and extract the pinned release
make check-revstack                  # fail unless the extracted skills are that release
make bump-revstack VERSION=v0.2.0    # pin another release; a two-line diff
REVSTACK_DIR=../../revstack make revstack   # offline: an unpinned bundle from a local checkout
```

`make revstack` downloads the release asset `revstack-X.Y.Z.tar.gz` over HTTPS
with a timeout and a size limit, refuses it unless its SHA-256 matches the pin,
and extracts each `skills/<name>/` (except its `README.md` and `images/`) from
regular archive entries only, refusing unsafe paths and links. It adds
`metadata.internal: true` to each `SKILL.md`, so the CLI repository's
`npx skills add` keeps offering only the CLI's default skills, and writes the
result into the gitignored `internal/revstack/bundle/`, which `go:embed` reads.
It skips the download when the bundle already matches the pin, and reuses a
verified copy of the asset from your user cache (`revyl/revstack/<sha256>.tar.gz`)
when it has one, so a later fetch works offline. `make build`,
`make test` and `make install` run it first; so do the CI jobs and the release
workflow, which also run `check-revstack`. A plain `go build` without it embeds
no revstack skills, and `revyl skill install revstack` then says so.

`bump-revstack` downloads the new release, checks it against the release's
`.sha256` asset, extracts it and rewrites the pin's `version` and `sha256`. A
`REVSTACK_DIR` bundle is marked unpinned: `revyl skill list` shows
`RevylAI/revstack@local (unpinned)`, and `check-revstack` and the release
workflow refuse it.
