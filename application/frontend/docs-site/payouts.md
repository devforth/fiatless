# Payouts

Call `createWithdrawal`, which answers `202` with `status: "queued"`. The payout has arrived when `withdrawal.confirmed` comes, or when `getWithdrawal` shows `status: "confirmed"`.

## Balances

Payouts draw on one balance per asset, shared by the whole install. Read it with `listBalances` for a network.

| Field | Meaning |
|---|---|
| `confirmed` | Confirmed money in, minus money out |
| `held` | Held for payouts and sweeps in progress, network fees included |
| `available` | `confirmed` minus `held`, or `"0"` while `spendable` is `false` |
| `spendable` | `false` while payouts cannot draw on it, such as before the first payment confirms, or while a reorg undoes a payout |

`available` counts payments not yet swept into the treasury.

## Send a payout

Send `source: "treasury"`, an `asset_id`, a decimal-string `amount`, a `destination` and a `fee_policy`. Every payout leaves from the treasury.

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
| `available` | The payout fails with `insufficient_balance`, and nothing is sent. |
| Treasury funds, while `available` covers it | The payout waits in `queued` until a sweep funds the treasury. Its `waiting_reason` is `treasury_underfunded`. |

::: warning
A waiting payout cannot be cancelled, so a second payout sent as a retry can pay twice.
:::

## Follow a payout

<StatusRail family="withdrawal" current="queued" />

Each status sends its event at most once per payout. A payout back in `queued` sends nothing new, so read `getWithdrawal` for its current status.

| Event | Meaning |
|---|---|
| `withdrawal.confirmed` | The payout arrived. |
| `withdrawal.failed` | Final: the amount did not leave. Read `failure_code`, then create a new payout to try again. |
| `withdrawal.attempts_exhausted` | Sent instead of `withdrawal.failed` when retries ran out before anything was sent. |

After a reorg, `getWithdrawal` shows `reconciliation_required` until the payout settles again. [Payout events](/webhooks/events/withdrawal) lists every `withdrawal.*` event.
