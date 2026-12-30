# Work in more than one organization

If you belong to one organization, you never need this page: every command acts
in it.

If you belong to several, choose the one to work in:

```bash
revyl org list                       # Your organizations; * marks the one in use
revyl org switch Acme                # Work in Acme from now on
revyl --org "Beta Mobile" test list  # This command only
```

`--org` and `revyl org switch` take a name, in any case, or an ID. A name two of
your organizations share is refused with their IDs. A command that needs an
organization, when you have chosen none, stops and lists yours with the command
that chooses each. `revyl org switch --clear` forgets the choice.

The first of these that is set decides where a command acts:

1. `--org <name-or-id>`
2. `REVYL_ORG_ID=<id>`, for a shell, a CI job or an MCP server entry
3. for a saved login, the organization `revyl org switch` saved

A key in `REVYL_API_KEY` doesn't follow `revyl org switch`.

## Add a login for another organization

When you sign in and belong to several organizations, you pick one on the
approval page and that login works only there. Add another while staying signed
in to the first:

```bash
revyl auth login --org "Beta Mobile"
```

Pick the same organization on the approval page. The CLI keeps both logins and
`revyl org switch` moves between them. With `--no-wait`, finish with
`revyl auth login --resume`.

If you approve a different organization than the one you asked for, the CLI keeps
the organization already in use. On a first sign-in there is none, so commands
stop until you choose one with `revyl org switch`, or sign in again and approve
the one you asked for.

If a saved login stops working, for example because you left its organization,
the others keep working: `revyl org list` checks each and says which one
stopped, and `revyl org switch` moves to another.

`revyl auth logout` removes every saved login. `revyl auth logout --org Acme`
removes only Acme's.

## API keys

`REVYL_API_KEY` wins over saved logins, and follows only `--org` and
`REVYL_ORG_ID`, so switching your saved login never changes what a script or an
MCP server entry with its own key does.

The exception is a browser sign-in while `REVYL_API_KEY` is set: from then on
that machine uses the saved login and ignores the key. `revyl auth status` says
so, and `revyl auth logout` makes the key count again. A CI machine with no saved
login always uses its key.

A key created for one organization works only there, and naming another is an
error. A key that works in all your organizations needs one of the two when you
belong to several.

## What the CLI checks

Once you choose an organization, the CLI names it on every signed-in request and
uses only answers Revyl confirms came from it. Before the first change, it asks
Revyl which organization it is acting in and prints it:

```
Organization: Acme (<organization-id>)
```

With `REVYL_API_KEY` and nothing chosen, it prints the same line as it makes the
first change, except for single device and computer actions. The line shows only
the organization's ID when no saved login on that machine has its name.

A server too old to confirm the organization is refused before anything changes.
Run `revyl org switch --clear` to use such a server.
`revyl mcp serve` follows the same rules and the same check. It reads the choice
when it starts, so if it uses your saved login, restart it after
`revyl org switch`.

## Older CLIs

An older CLI on the same machine uses the login you switched to last. If it signs
in or changes its saved login, the other saved logins are dropped; add them again
with `revyl auth login --org`.
