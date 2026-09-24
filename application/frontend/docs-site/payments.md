# Payments

A payment is confirmed when `transaction.confirmed` arrives and `getTransaction` shows `status: "confirmed"`. It is still not final: a reorg can revert it, which sends `transaction.reverted`.

<StatusRail family="transaction" current="confirmed" />

No event is sent before `confirmed`. A payment that is `detected` or `confirming` shows only in `getTransaction` and `listTransactions`, where `confirmations` tracks its progress. Each network's `confirmation_policy` sets when a payment counts as confirmed.

## Handle an event

Store each event once by its `id`. Events can arrive twice, late and out of order, so apply them by `canonicality_generation`, never by arrival.

A payment that confirms again after a revert sends a new `transaction.confirmed` with a new `id`. A `transaction.reverted` can arrive for a payment you never saw confirmed.

Sweeps and EVM payouts send these events too. On other networks, follow a payout by its `withdrawal.*` events. Only a positive entry in `amounts` is money in.

## Credit a customer

`wallets` lists the customers a transaction paid: each customer address that received money from outside your install, with its `wallet_id`, your `external_id` and what it received per asset, fee excluded. A transaction one of your own addresses sent pays no customer, so a sweep, a gas top-up or a payout from your treasury lists none.

Set a credit, never add to it. Keep the amount you credited per `transaction_id`, `wallet_id` and `asset_id`, and the highest `canonicality_generation` you have applied per `transaction_id`. For each event:

1. If its `canonicality_generation` is lower than the highest you applied, ignore it. Otherwise it becomes the highest.
2. On `transaction.confirmed`, set each amount to the one its `wallets` lists, and to 0 where it lists none.
3. On `transaction.reverted`, set each amount to 0.

A customer's balance is the sum of their amounts. Whatever order the events arrive in, it ends where the chain did.

::: warning
Bitcoin records no sender, so there a payout from your treasury into a customer address is listed as a payment to that customer.
:::

## Amounts

`amounts` lists, per asset, the signed change to the install's funds. The network fee is not part of it: `getTransaction` reports it as `fee`.

## Find payments

`listTransactions` filters by `wallet_id`, `network_id`, `asset_id`, `status`, `source` and more. With `wallet_id` it lists the transactions that touched one customer address.

::: warning
`source=deposit` also returns sweeps: every transaction that touches a customer address gets that role.
:::
