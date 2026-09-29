# Payouts

Call `createWithdrawal`, which answers `202` with `status: "queued"`. The payout has arrived when `withdrawal.confirmed` comes, or when `getWithdrawal` shows `status: "confirmed"`.

## Balances

Payouts draw on one balance per asset, shared by the whole install. Read it with `listBalances` for a network.

| Field | Meaning |
|---|---|
| `confirmed` | Confirmed money in, minus money out |
| `held` | Held for payouts and sweeps in progress, network fees included |
| `available` | `confirmed` minus `held`, less the treasury's reserve on native XRP and SOL, or `"0"` while `spendable` is `false` |
| `spendable` | `false` while payouts cannot draw on it, such as before the first payment confirms, or while a reorg undoes a payout |

`available` counts payments not yet swept into the treasury.

## Send a payout

Send `source: "treasury"`, an `asset_id`, a decimal-string `amount`, a `destination` and a `fee_policy`. Every payout leaves from the treasury. A payout into one of your customers' addresses is not reported as a payment to them.

| Network | `destination` |
|---|---|
| Bitcoin, TRON, and native SOL on Solana | `address` |
| EVM | `address`, with its EIP-55 checksum |
| Solana tokens | The owner's `address`, with `type: "wallet_owner"` |
| XRPL | `address`, plus `tag` when the receiver needs one |
| Every network | `memo` must be `null`, and only XRPL takes a `tag` |

::: danger
A payout cannot be cancelled. Check the `address`, and the XRPL `tag`, before you send.
:::

## When money is short

`available` must cover the amount, and the native asset's `available` the network fee. Check `listBalances` before you send.

| Short of | What happens |
|---|---|
| `available`, while `spendable` is `true` | The payout fails with `insufficient_balance`, and nothing is sent. |
| Treasury funds, while `available` covers it | The payout waits in `queued`, spending no attempt, until the treasury can fund it. Its `waiting_reason` is `treasury_underfunded`. |
| A reorg, or a scanner that is behind (`spendable` is `false`) | The payout waits in `queued` with no `waiting_reason`. The rows above apply once it ends. |

Where networks differ:

- On native XRP and SOL, a payout that reaches into the treasury's reserve is not refused. It waits like one the treasury cannot fund.
- On EVM and Bitcoin, the fee is priced after the claim. A payout whose fee `available` cannot cover may first wait with `treasury_underfunded`, then fail with `insufficient_balance`.
- On XRPL, an issued-currency payout whose treasury trust line refuses to send for more than its balance, such as one its issuer froze, does not wait. It fails at once, and its `failure_code` names the refusal.

::: warning
A waiting payout cannot be cancelled, so a second payout sent as a retry can pay twice.
:::

## Follow a payout

<StatusRail family="withdrawal" current="queued" />

Each status sends its event at most once per payout, except after a reorg as described below, so read `getWithdrawal` for the current status. On EVM, a payout whose signing claim lapses before anything was signed returns to `queued` and sends `withdrawal.retry_scheduled`. Other retries send no event.

| Event | Meaning |
|---|---|
| `withdrawal.confirmed` | The payout arrived. |
| `withdrawal.failed` | Final: the amount did not leave. Read `failure_code`, then create a new payout to try again. |
| `withdrawal.attempts_exhausted` | Sent instead of `withdrawal.failed` when retries ran out before anything was sent. |

After a reorg, `getWithdrawal` shows `reconciliation_required` until the payout settles again. Where its transaction lands again with the other outcome, the payout takes it: a confirmed payout sends `withdrawal.failed`, and a failed one sends `withdrawal.confirmed`, even if it sent that event before. [Payout events](/webhooks/events/withdrawal) lists every `withdrawal.*` event.
