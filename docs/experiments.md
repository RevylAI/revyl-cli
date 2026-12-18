# Experiments

Experiments are Revyl features your organization can try before they're
generally available. Manage them in **Settings → Experiments** or with
`revyl feature-flag`; each change applies to the whole organization. For your
own app's feature flags, use
[launch configurations](https://docs.revyl.com/library/launch-vars).

## Who can change experiments

Owners and admins turn self-serve experiments on and off and request access to
the others. Members and viewers can only see them. **Settings → Users** shows
each person's role.

[Sign in to the CLI](https://docs.revyl.com/authentication) with your own
account, or in CI set `REVYL_API_KEY` to a
[personal API key](https://docs.revyl.com/authentication#getting-an-api-key).
The CLI acts in the first organization Revyl returns for your account, which
`list` and `show` name, and can't switch organizations; change another
organization in its **Settings → Experiments**. If the organization differs
from the one saved at sign-in, change commands warn on stderr and continue.

## Commands

`<feature-flag-key>` is a key from `list`. Its `ACTIONS` column shows the
change commands you can run for that key.

```bash
# List your organization's experiments, their keys, states and available actions.
revyl feature-flag list
    [--json]

# Show what an experiment changes, who set it and its latest access request.
revyl feature-flag show <feature-flag-key>
    [--json]

# Turn on a self-serve experiment after you confirm the organization.
revyl feature-flag enable <feature-flag-key>
    [--yes]          # Skip the confirmation. Required without a terminal.
    [--json]

# Turn off a self-serve experiment without confirmation, even while Revyl has it paused.
revyl feature-flag disable <feature-flag-key>
    [--json]

# Ask Revyl for access. If a request is pending, show it instead of sending another.
revyl feature-flag request-access <feature-flag-key>
    [--note <text>]  # How you plan to use the experiment, 1 to 500 characters.
    [--json]

# Withdraw your organization's pending access request.
revyl feature-flag withdraw-request <feature-flag-key>
    [--json]
```

| Flag | Type | Default | Description |
|---|---|---|---|
| `--json` | Boolean | `false` | Print JSON on stdout. Prompts and warnings go to stderr. |
| `--yes` | Boolean | `false` | Skip the `enable` prompt. At the prompt, `y` confirms and Enter alone cancels. |
| `--note <text>` | String | No note | Only Revyl staff can read the note. |

## Examples

These outputs replace organization names, IDs, people and dates with
placeholders.

List your organization's experiments:

```bash
revyl feature-flag list
```

```text
Experiments for <organization> (<organization-id>)

KEY                                 STATE        YOUR ORGANIZATION                        ACTIONS
computer_use_agent_latency_preview  setting: on  Revyl's agent assignments take priority  none: Set by Revyl
atlas_compare_and_pr_review         off          chose off (<date>)                       enable
shiptok_web_highlights              on           chose on (<date>)                        disable
tembo_integration                   on           set by Revyl, access granted             none: Set by Revyl
```

Check what **Atlas compare and PR review** changes before you turn it on:

```bash
revyl feature-flag show atlas_compare_and_pr_review
```

```text
Experiments for <organization> (<organization-id>)

Atlas compare and PR review: Compare screens between branches and builds in Atlas.

KEY                          STATE  YOUR ORGANIZATION   ACTIONS
atlas_compare_and_pr_review  off    chose off (<date>)  enable

What changes: Your team can compare screens and review visual changes in pull requests.
How to undo: Turn it off in Experiments to stop new comparisons and reviews.
Set by: <organization-user>
```

Request access when `ACTIONS` shows `request-access`:

```bash
revyl feature-flag request-access tembo_integration
```

```text
Experiments for <organization> (<organization-id>)

Requested access from Revyl.
```

While the request is pending, `ACTIONS` shows `withdraw-request`.
Withdrawing cancels the request for the whole organization:

```bash
revyl feature-flag withdraw-request tembo_integration
```

```text
Experiments for <organization> (<organization-id>)

Withdrew your organization's access request.
```

After a withdrawal, `show` lists Revyl's answer to your organization's
previous request, if there was one.

## Settings and access requests

| What the row shows | What it means |
|---|---|
| A switch | A self-serve experiment. To turn it on, check the organization in the confirmation and choose **Turn on**. Turning it off takes effect at once. |
| **Request access** | Revyl decides who gets it. Choose **Request access**, add an optional note and choose **Send request**. **Open support request** sends files to support instead and doesn't request access. |
| **Requested** | Revyl hasn't answered yet. An owner or admin can choose **Withdraw**. |
| **Not available** | Revyl declined, with its message if it sent one. Owners and admins also see **Ask again**, which opens the same request form. |
| **Managed by Revyl** or **Turned off by Revyl** | Revyl turned the experiment on (**Managed by Revyl**), for example by granting your request, or off (**Turned off by Revyl**) for your organization. To change it, contact [support@revyl.ai](mailto:support@revyl.ai). |
| **Paused by Revyl** | Revyl turned the experiment off for every organization while it fixes a problem. If your organization had it on, it comes back on when the pause ends unless an owner or admin chooses **Keep it off** or runs `disable`. |

## JSON, exit codes and errors

With `--json`, `list` returns `organization_id`, `organization_name` and
`catalog_entries` (empty when none are listed); `show` returns the same
organization fields and one `catalog_entry`. Each entry has:

- `feature_flag_key`: the key the commands take.
- `is_enabled`: whether it's on now. For **Faster computer use agent**, an
  agent Revyl assigned takes priority even when this is `true`.
- `organization_setting`: your organization's saved choice, or `null`.
- `available_actions`: a list of what you can do now, from `turn_on`,
  `turn_off`, `request_access` and `withdraw_access_request`; empty when you
  can't change it.
- `access_request`: the latest request, or `null`. Its `request_status` is
  `pending`, `granted` or `declined`.

Change commands return `changed`, which is `false` when nothing changed. Run
`show` to read the result.

```text
0  Done or unchanged, including a canceled confirmation.
1  Invalid usage, sign-in failure, unknown key, network error or server error.
2  Revyl refused the change. The error's code and next step say why.
```

| Error | Cause and fix |
|---|---|
| `This Revyl deployment doesn't support Experiments from the CLI yet` | The Revyl server doesn't support these commands yet. Use **Settings → Experiments**. |
| `Experiment not found` (`feature_flag_not_found`) | Revyl doesn't list this key for your organization. Choose a key from `list`. |
| `Only organization Owners and Admins can change Experiments` (`feature_flag_change_requires_organization_admin`) | Your role can't make changes. Ask an owner or admin. |

Other refusals print their code and the next step.

## Related

- [Turn on Highlights](https://docs.revyl.com/shiptok/turn-on-highlights)
- [Tembo](https://docs.revyl.com/integrations/tembo/cloud-agents)
