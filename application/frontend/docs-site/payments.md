# Payments

A payment is a transaction that pays one of your customer addresses. It is confirmed when `transaction.confirmed` arrives and `getTransaction` shows `status: "confirmed"`. It is still not final: a reorg can revert it, which sends `transaction.reverted`.

<StatusRail family="transaction" current="confirmed" />

Nothing is credited before `confirmed`. Each network's `confirmations.required` is the number of blocks a payment needs to count as confirmed. Before that, a payment to one of your customer addresses sends `transaction.detected` once, and `getTransaction` and `listTransactions` show it as `pending`, where `confirmations` counts `current` blocks of the `required` ones.

Only payments send these events. A payout, a sweep or a gas top-up pays no customer and sends none: follow a payout by its `payout.*` events, and find any of them with `listTransactions`. A [held payment you sent to an address](./held-payments.md#send-the-money-to-an-address) is listed as a `sweep`.

## Show a pending payment

`transaction.detected` says a payment is on its way, never that it arrived. It names the `credits` its confirmation would set, and its `confirmations` when it was seen: `current` and `required`. Show it to your customer as pending, such as "2.5 USDT on its way, 1 of 12 confirmations", and never credit, ship or release anything on it: the payment can still leave the chain. Keep the pending entry by `transaction_id`, and apply it like any other event of the payment, in the order [Credit a customer](#credit-a-customer) sets out:

- `transaction.confirmed` of the same `generation` turns the pending entry into the credit.
- `transaction.reverted` of the same `generation` means the payment left the chain before it confirmed: clear the pending entry. Its `credits` are empty, since nothing was credited.
- A later `transaction.detected`, at a higher `generation`, is the same payment seen again in another block: it is pending again, and any credit of an earlier generation was taken back, even if its `transaction.reverted` has not reached you yet.

`transaction.detected` is not repeated as confirmations grow; read `getTransaction` for the current count. It may arrive late. Never credit on it, and ignore it after a `transaction.confirmed` of the same or a later `generation`. One not yet sent when a later `transaction.confirmed` or `transaction.reverted` of its payment exists is never sent: the delivery ends `superseded`.

A payment that already meets its policy at the install's first check sends no `transaction.detected`, and `transaction.confirmed` is its first event: a payment found long after its block on any network, and every payment on XRPL under its default policy of one confirmation, since its scanner reads only validated ledgers. Solana's scanner reads only finalized slots too, yet its default policy of 8 confirmations sends `transaction.detected` for a payment found as it happens. If the operator raises the policy on XRPL, each payment there, already final on chain, sends `transaction.detected` until it reaches that policy.

`transaction.detected` is sent for a payment of any amount, dust included: anyone can send one of your customer addresses a tiny amount, and each such payment is announced like any other. Your install filters nothing; ignore small amounts on your side if you want to. An endpoint whose `events` leave it out receives no `transaction.detected` at all.

## Handle an event

Store each event once by its `id`. Events can arrive twice, late and out of order, so apply them by `generation` and then `occurred_at`, never by arrival. Compare `occurred_at` as a time, as [Order events](./webhooks/index.md#order-events) explains.

A payment that confirms again after a revert sends a new `transaction.confirmed` with a new `id`. A later change to its credits repeats `transaction.confirmed` for the same `generation`, listing every credit again: a credit that posts late, such as a token listed after the payment, or one your install stops counting once it recognises the transaction as its own, such as a sweep whose send timed out. Such a repeat can list no credit at all. A `transaction.reverted` can arrive for a payment that was never announced as confirmed in the generation it ends, and then its `credits` are empty.

## Credit a customer

`credits` lists what a payment paid your customers: one row per customer address and asset that received money from outside your install, with its `wallet_id`, your `external_id`, the `asset_id` and its `asset` code, and the `amount`, fee excluded. A transaction sent by one of your own addresses pays no customer, so a sweep, a gas top-up or a payout from your treasury lists none. A Bitcoin transaction names no sender, so one that spends from any of your own addresses lists none either. A transaction anyone else sends lists no customer in an asset it takes, on balance, from one of your own addresses, such as a token issuer's transfer out of your treasury.

Set a credit, never add to it. Keep the amount you credited per `transaction_id`, `wallet_id` and `asset_id`, and the last event you applied per `transaction_id`. Apply one event per `transaction_id` at a time, under a row lock or a conditional update on what you stored. For each event:

1. Skip it unless it is newer: a higher `generation`, or the same one with a later `occurred_at`. It then becomes the last event you applied.
2. On `transaction.detected`, set each amount to 0, then show its `credits` as pending until a newer event arrives: an event of a newer generation means every earlier credit was taken back.
3. On `transaction.confirmed`, set each amount to the one its `credits` lists, and to 0 where it lists none.
4. On `transaction.reverted`, set each amount to 0.

A credit with a `held_payment_id` waits for your answer: do not credit it until you release it ([Held payments](./held-payments.md)). One you already credited stays credited. If you are not sure, read `held_payment` in `getTransaction`: credit when its `status` is `released` and its `reason` is null. With a reason, [your own record decides](./held-payments.md#release-with-a-reason).

A customer's balance is the sum of their amounts. Applied this way, it ends where the chain did, whatever order the events arrive in, and a payment that only waits is never left credited.

After your install's operator restores its database to an earlier point, a payment made after that point comes again under a new `transaction_id` with the same `tx_hash`. Before you credit a `transaction_id` you have not seen, look its `tx_hash` up on its network, and move a credit you set under the old `transaction_id` to the new one rather than add a second: [Answer](./webhooks/index.md#answer) has the whole restore rule.

### Credits by an operator

A customer address can receive money no payment event reports, such as a transfer made from inside a contract. The install reads every customer address on chain and shows such a gap to the operator, who may credit it ([Deposit gaps](./operate/alerts/deposits.md#depositgapsopen) says how). Each credit sends `wallet.deposit_credited`, with a `credit_id`, the `asset` and the `amount` credited. Add each `credit_id` to the customer once, beside their payment amounts. When the operator found the transaction, `tx_hash` names it. If the install later reads that same money as a payment, it sends `transaction.confirmed` for the payment and takes the credit back with `wallet.deposit_credit_reversed`, which carries the same `credit_id`: subtract that credit once. The operator can reverse a credit counted twice the same way.

## Amounts

`getTransaction` lists in `amounts`, per asset, the signed change to the install's funds; what to credit is in `credits`. The network fee is not part of it: `getTransaction` reports it as `fee`. On Bitcoin, a sweep's `amounts` include the fee its inputs paid, so a sweep reads minus that fee rather than 0. So does a move from a customer address into the treasury that your install did not make, such as an earlier install's sweep that an install rebuilt from the same seed reads again: the money stayed yours.

A `transaction.reverted` restates every credit of the `transaction.confirmed` events it takes back, those one `generation` below its own, each with its newest amount, and lists none when you were sent none. The revert takes them back, so the transaction moves nothing, as `getTransaction` shows for a reverted transaction.

Beside each amount and credit, `usd_rate` is the asset's USD reference rate as `listRates` reported it, read once the payment confirmed. It is a reference, never a quote and never what was credited: null until the payment confirms. When no fresh rate existed then, as while rates are off, it is the first fresh one within 24 hours after, and null for good if none came. Events do not carry it.

## Find payments

`listTransactions` filters by `wallet_id`, `external_id`, `network`, `asset`, `status`, `type` and more; `network` and `asset` take a code or an id. With `external_id` it lists the transactions of one customer's addresses, on every network unless `network` names one, and with `wallet_id` those of one customer address. `type` set to `payment` lists the payments `transaction.*` events announce, so it finds one whose events you missed.

`tx_hash` is the hash as its network's nodes and explorers name it: 0x and 64 lowercase hex characters on an EVM network, 64 lowercase hex characters on Tron and Bitcoin, 64 uppercase hex characters on XRPL, and the transaction's first signature in base58 on Solana. Look a payment up on its explorer, or filter `listTransactions` by `tx_hash`, with it as the API spells it.
