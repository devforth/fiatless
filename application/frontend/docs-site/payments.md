# Payments

A payment is confirmed when `transaction.confirmed` arrives and `getTransaction` shows `status: "confirmed"`. It is still not final: a reorg can revert it, which sends `transaction.reverted`.

<StatusRail family="transaction" current="confirmed" />

No event is sent before `confirmed`. A payment that is `detected` or `confirming` shows only in `getTransaction` and `listTransactions`, where `confirmations` tracks its progress. Each network's `confirmation_policy` sets when a payment counts as confirmed.

## Handle an event

Store each event once by its `id`. Events can arrive twice, late and out of order: per `transaction_id`, act only on the highest `canonicality_generation`.

A payment that confirms again after a revert sends a new `transaction.confirmed` with a new `id`. A `transaction.reverted` can arrive for a payment you never saw confirmed.

Sweeps and EVM payouts send these events too. On other networks, follow a payout by its `withdrawal.*` events. Only a positive entry in `amounts` is money in.

## Credit a customer

`wallets` lists each customer address the transaction moved money at. Each entry has its `wallet_id`, your `external_id` and its signed `amounts` per asset, fee excluded. Credit the customer that `external_id` names with each positive amount.

A negative amount, such as a sweep to the treasury, takes nothing from the customer. `transaction.reverted` repeats the `wallets` of the confirmation it undoes: take back what you credited for it.

::: warning
A gas top-up or a payout into a customer address can also read positive in `wallets`, while `amounts` reads `0`. Credit a customer only when `amounts` is positive for that asset too.
:::

## Amounts

`amounts` lists, per asset, the signed change to the install's funds. The network fee is not part of it: `getTransaction` reports it as `fee`.

## Find payments

`listTransactions` filters by `wallet_id`, `network_id`, `asset_id`, `status`, `source` and more. With `wallet_id` it lists the transactions that touched one customer address.

::: warning
`source=deposit` also returns sweeps: every transaction that touches a customer address gets that role.
:::
