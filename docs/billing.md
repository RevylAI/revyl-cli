# See usage and upgrade to Pro

```bash
revyl billing plans --json           # Every plan's terms and rates; no sign-in needed
revyl billing status                 # Plan, card, free minutes, devices, usage, limits, rates
revyl billing status --json          # The same as JSON
revyl billing add-card               # Upgrade to Pro: open Billing to add a card
revyl billing add-card --no-open     # Print the link instead
```

`billing status` shows limits, not live session counts. In JSON, `concurrency_budget`
shows the phone limit, separate iOS and Android limits when applicable, and the
Web session limit (100 per organization on every plan). Web builds use phone
capacity. `credits` excludes concurrency grants.

## Free, Pro, Enterprise

|                        | Free                          | Pro                                                 |
| ---------------------- | ----------------------------- | --------------------------------------------------- |
| Monthly fee            | None. No card.                | None                                                |
| Free device minutes    | Up to 1,200 every month       | The same, used first                                |
| After the free minutes | New work waits for next month | $0.075 per device minute on iOS and Android         |
| Agent workspace sessions | Web, from the free minutes  | $0.05 a session minute, web or macOS |
| Computer storage       | No persistent computers       | $0.04 per GB-month, from the same credit           |
| Devices at once        | 2                             | 10                                                  |
| Charged                | Nothing                       | $5 credit, charged when you add a card              |

**Enterprise:** let's talk. Email [support@revyl.ai](mailto:support@revyl.ai).

- **Pro:** you are on Pro once a card is on file. $5 buys about 66 device minutes on iOS or Android.
- **One allowance per person:** the free minutes are on the first organization you create. Joining a teammate's organization doesn't use them up. Another organization you create has none, so it needs a card before it can run anything.
- **Device minute at $0.075:** iOS and Android, devices and builds.
- **Up to 1,200:** AI usage, builds and agent session time draw from the same monthly allowance.
- **Auto-recharge:** $25 when credit first drops under $1, then under $5. Steps up as you use more. Set your own amount any time, or turn it off.
- **Monthly limit:** none unless you set one. Under a limit, auto-recharge still steps up, but only to smaller amounts the limit divides into evenly, and it never charges past the limit.
- **Cancel Pro:** owners and admins cancel from Billing settings. You move to Free right away, auto-recharge turns off and the credit you bought stays. To refund an unused credit pack, contact billing support.
- **Revyl computers**, macOS workspaces where agents build and test apps, come with Pro. Add a card to unlock them; your 1,200 free minutes still cover their sessions.
- **Computer storage:** saved disks and snapshots of persistent computers, with no free allowance. See [Storage pricing](computer-runs.md#storage-pricing).
- **Devices at once:** iOS and Android devices and Revyl computers share them; Web sessions don't use them. Need more than 10? [Talk to us](https://cal.com/landseer-enga/book-a-demo).
- **Organizations created earlier** keep the free minutes and rates shown on their Billing page.

`revyl billing plans` works before you sign in. It reads each self-serve
plan's terms from Revyl's billing catalog: what Free includes, what needs a
card, the free minutes and the rates after them. `--json` returns `plans`, each
with `id`, `summary`, `card_required`, `monthly_fee_usd`,
`free_minutes_per_month`, `concurrent_devices`, `mac_computers`,
`starting_credit_usd` and `rates`, plus `pricing_url`.

Owners and admins change billing in Billing settings. On an older paid plan,
such as Starter (legacy), `revyl billing status` shows that plan's own terms.
`Device limit` is the organization's own limit, the one Revyl enforces when
it starts devices and builds, which can differ from its plan's default. With
separate iOS and Android limits it shows the total and each, such as
`20 concurrent sessions (10 iOS, 10 Android)`; `concurrent_devices` in `--json` is the total.

On Free:

```text
Plan             Free
Card             none
Free minutes     85% used, 180 of 1,200 device min left, resets Dec 12
Device limit     2 concurrent sessions
Web limit        100 concurrent sessions
Rates            iOS Simulator     $0.075/min
                 Android Emulator  $0.075/min

With Pro         Keep running after free minutes
                 2 → 10 concurrent devices
                 No monthly fee
                 $5 credit, charged when you add a card
                 Auto-recharge $25 when credit first drops under $1, then under $5
                 Steps up as you use more. Set your own amount any time.
                 No monthly limit unless you set one

Upgrade to Pro: https://app.revyl.ai/settings/billing?add_card=1&organization_id=<org-id>&source=cli
```

On Pro:

```text
Plan             Pro
Card             on file
Free minutes     used up, resets Dec 3
This period      96 sessions, 1020 min, $31.50
Device limit     10 concurrent sessions
                 Need more than 10? Talk to us: https://cal.com/landseer-enga/book-a-demo
Web limit        100 concurrent sessions
Credit           $12.50
Auto-recharge    $25 when credit drops under $5
                 Steps up as you use more. Set your own amount any time.
Monthly limit    none unless you set one
Rates            iOS Simulator     $0.075/min
                 Android Emulator  $0.075/min

Billing settings: https://app.revyl.ai/settings/billing
```

When a charge fails, the card row reads `last charge failed` and the last line
is the link that updates the card.

The add-card and update-card links open Billing in the organization the CLI
acts for, so they work for people in more than one organization.

`--json` carries the same facts, including `plan_name`, `charge_failed` (with
`update_card_url` when it is true), `auto_recharge.steps_up`, and
`spending_limit_set` (`false` when no monthly limit is set). `free_minutes.phone_left` and `phone_total` are set when iOS and
Android share one number, and `null` when they differ. A field Revyl did not
send is `null`.

## At a limit

- **Free minutes nearly used:** a start prints a usage notice on stderr.
  `--json` carries it as `billing_notice`.
- **Refused start:** the error names the reason and the one step that resumes
  work, with its link. `--json` carries `billing_url`, `billing_action`
  (`add_card` to upgrade to Pro, `top_up`, `update_card`, `raise_limit`,
  `request_access`, or `contact_sales`), `next_step`, and `upgrade_benefits`
  when Revyl sends it.
- **No free minutes in this organization:** your free minutes come with one of
  your organizations. The error says so, and `--json` output has
  `billing_reason` `no_free_minutes`. A key that works in all your organizations
  also gets that one's name in `free_minutes_organization` (`id`, `name`) and
  the command that moves you there.
- **Every device busy:** the start waits for a free device instead of failing.
  `revyl test run`, `revyl device start`, and `revyl dev` print the queue
  notice on stderr when the wait begins. `revyl test run --json` and
  `revyl device start --json` carry it as `queue_notice` (`devices`,
  `action`, `billing_url`, `message`, `next_step`).
- **Computer at the device limit:** `revyl computer create` does not wait. It
  fails with `computer_limit`. On Free the error offers Pro, which runs 10
  devices at once; on Pro it names who to talk to for more. `--json` carries
  `billing_url`, `billing_action` (`add_card`, `request_access`, or
  `contact_sales`), and `next_step`.

## Coding agents

Each of these ends with an `Agents:` line. An agent recommends upgrading to
Pro when your task needs it, once, with the price and link Revyl printed. It
never adds a card, retries a refusal, or works around a limit.
