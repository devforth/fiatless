# Payments

A payment is confirmed when `transaction.confirmed` arrives and `getTransaction` shows `status: "confirmed"`. It is still not final: a reorg can revert it, which sends `transaction.reverted`.

<StatusRail family="transaction" current="confirmed" />

No event is sent before `confirmed`. A payment that is `detected` or `confirming` shows only in `getTransaction` and `listTransactions`, where `confirmations` tracks its progress. Each network's `confirmation_policy` sets when a payment counts as confirmed.

## Handle an event

Store each event once by its `id`. Events can arrive twice, late and out of order, so apply them by `canonicality_generation` and then `occurred_at`, never by arrival. Compare `occurred_at` as a time, as [Order events](/webhooks/#order-events) explains.

A payment that confirms again after a revert sends a new `transaction.confirmed` with a new `id`. A later change to its amounts or customers repeats `transaction.confirmed` for the same `canonicality_generation`: a credit that posts late, such as a token listed after the payment, or a sweep whose send timed out, which your install recognises as its own only after it confirmed. On EVM, and on TRON for a payout to one of your customer addresses, a payout's transaction is announced once the payout's outcome is known: an EVM payout whose send timed out sends its first `transaction.confirmed` once your install recognises it, and one whose transfer the chain leaves short or unclear once it settles, after an operator's ruling where it needs one. A TRON payout's transaction that a reorg reported as reverted is announced again once it confirms again and the payout has settled. On Solana, XRPL and Bitcoin, a payout to one of your customer addresses is announced with that address's credit alone and is not repeated as it settles: follow such a payout by its `withdrawal.*` events. A `transaction.reverted` can arrive for a payment that was never announced as confirmed in the generation it ends, and then lists no `amounts` and no `wallets`.

Sweeps and EVM payouts send these events too. On other networks, follow a payout by its `withdrawal.*` events. Only a positive entry in the `amounts` of a `transaction.confirmed` is money in.

## Credit a customer

`wallets` lists the customers a transaction paid: each customer address that received money from outside your install, with its `wallet_id`, your `external_id` and what it received per asset, fee excluded. A transaction sent by one of your own addresses pays no customer, so a sweep, a gas top-up or a payout from your treasury lists none. A Bitcoin transaction names no sender, so one that spends from any of your own addresses lists none either. A transaction anyone else sends lists no customer in an asset it takes, on balance, from one of your own addresses, such as a token issuer's transfer out of your treasury.

Set a credit, never add to it. Keep the amount you credited per `transaction_id`, `wallet_id` and `asset_id`, and the last event you applied per `transaction_id`. Apply one event per `transaction_id` at a time, under a row lock or a conditional update on what you stored. For each event:

1. Skip it unless it is newer: a higher `canonicality_generation`, or the same one with a later `occurred_at`. It then becomes the last event you applied.
2. On `transaction.confirmed`, set each amount to the one its `wallets` lists, and to 0 where it lists none.
3. On `transaction.reverted`, set each amount to 0.

A customer's balance is the sum of their amounts. Applied this way, it ends where the chain did, whatever order the events arrive in.

### Credits by an operator

A customer address can receive money no payment event reports, such as a transfer made from inside a contract. The install reads every customer address on chain and shows such a gap to the operator, who may credit it. Each credit sends `wallet.deposit_credited`, with a `credit_id` and the `amounts` credited. Add each `credit_id` to the customer once, beside their payment amounts. When the operator found the transaction, `tx_hash` names it: if a later `transaction.confirmed` reports that same transaction, credit only one of the two. The install raises that double count to the operator as an alarm too.

## Amounts

`amounts` lists, per asset, the signed change to the install's funds. The network fee is not part of it: `getTransaction` reports it as `fee`. On Bitcoin, a sweep's `amounts` include the fee its inputs paid, so a sweep reads minus that fee rather than 0.

A `transaction.reverted` repeats the `amounts` and `wallets` of the `transaction.confirmed` events it takes back, those one `canonicality_generation` below its own: the newest one's `amounts`, and every customer they named. It lists neither when you were sent none. The revert takes them back, so the transaction moves nothing, as `getTransaction` shows for a reverted transaction.

## Find payments

`listTransactions` filters by `wallet_id`, `network_id`, `asset_id`, `status`, `source` and more. With `wallet_id` it lists the transactions that touched one customer address.

::: warning
`source=deposit` also returns sweeps: every transaction that touches a customer address gets that role.
:::
