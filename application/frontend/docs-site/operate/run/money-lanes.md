---
title: "Payouts and sweeps"
---

# Payouts and sweeps

Payouts and sweeps: their switches, their fee policies and the treasury they draw on.

## Payout approval {#payout-approval}

Whether a payout waits for a person before its lane may send it. Set it on the console's **Payout approval** page
(System); the next payout follows it, and a payout already waiting keeps waiting.

| Mode | What waits |
|---|---|
| Auto within limits | A payout that would pass a limit below, or whose asset has no fresh USD price. The shipped mode. |
| All manual | Every payout. |
| Off | Nothing. |

The limits are in USD, at the price the install's rate collector reads when the payout is created, and count only the
payouts that went out without approval. Sweeps and gas top-ups never count.

| Limit | Shipped |
|---|---|
| One destination address over the last 24 hours | 5,000 USD |
| The install over the last hour | 10,000 USD and 60 payouts |
| The install since 00:00 UTC | 25,000 USD and 500 payouts |

Each create under Auto takes one lock for the whole install, so payouts that arrive together are counted one after
another: five payouts of 4,000 USD under the 10,000 USD hour send two and hold three.

A held payout shows **To approve** on the Payouts page and in the Payouts badge, and its page says which limit held
it. **Approve** sends it like any other payout; **Reject** fails it with `rejected_by_operator`. Nothing is reserved
or sent while it waits, and the merchant hears `payout.needs_approval`, then `payout.queued` or `payout.failed`. Both
doors need the `custom:withdrawals.approve` permission and the page needs `custom:payout_limits.configure`; only
security_admin holds them until a role is granted them. Every change is in the audit log with the person and the
reason. While a restored database's recovery is open, no payout is approved or rejected.

USD prices come from the rate collector (`RATES_ENABLED`, see [Rates](../connect/rates.md)). With it off no price is
fresh, so under Auto every payout waits for approval; Home says so. A coin with no price sources, such as a test token,
always waits under Auto.

The alerts below the limits are under [Payouts](../alerts/payouts.md#payoutsnearthedailylimit): today's payouts past
85% of the daily limit, more than 40 payouts in an hour, more than 200 destinations in a day, approvals past ten
times the daily limit, and one person approving 5 or more payouts in 10 minutes.

The operator API: `GET` and `POST /api/v1/admin/payout-approval`, `POST /api/v1/admin/payouts/{id}/approve` and
`/reject`, each under `admin:chains`.

## Payout fee policies {#payout-policies}
