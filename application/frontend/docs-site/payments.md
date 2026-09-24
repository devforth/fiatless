# Payments

A payment is confirmed when `transaction.confirmed` arrives and `getTransaction` shows `status: "confirmed"`. It is still not final: a chain reorganisation can revert it, which sends `transaction.reverted`.

<StatusRail family="transaction" current="confirmed" />

`confirmed` can become `reverted`, and `confirmed` again.

No event is sent before `confirmed`. A payment that is `detected` or `confirming` shows only in `getTransaction` and `listTransactions`, where `confirmations` tracks its progress. Each network's `confirmation_policy` sets when a payment counts as confirmed.

## Handle an event

Store each event once by its `id`, then read `getTransaction` and act on its current `status`. Events can arrive twice, late and out of order.

A payment that confirms again after a revert sends a new `transaction.confirmed` with a new `id`. A `transaction.reverted` can arrive for a payment you never saw confirmed.

Payouts and sweeps send these events too. Only a positive entry in `amounts` is money in.

## Amounts

`amounts` lists, per asset, the signed change to the install's funds. The network fee is not part of it: `getTransaction` reports it as `fee`.

::: warning
Payment events and `getTransaction` name no customer: they carry no `wallet_id` or `external_id`. Their `amounts` are the install's total, even when one transaction pays several customers.
:::

## Find payments

`listTransactions` filters by `wallet_id`, `network_id`, `asset_id`, `status`, `source` and more. With `wallet_id` it lists the transactions that touched one customer address.

::: warning
`source=deposit` also returns sweeps: every transaction that touches a customer address gets that role.
:::
