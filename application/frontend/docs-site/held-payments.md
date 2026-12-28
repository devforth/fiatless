# Held payments

A confirmed payment can wait for your decision before its money moves. Use this when you check where money comes from, for example with an anti-money-laundering provider. The check itself is yours: Fiatless only keeps the money at the customer's address until you answer.

This is off by default. While it is off, no payment waits and you can skip this page.

## Turn it on

1. Teach your webhook handler `held_payment_id`, as the next section shows. A handler that does not know it credits the customer at once.
2. Set `HOLD_PAYMENTS=true` on the api and create its container again ([Configuration](./operate/install/configuration.md#hold-payments)).

Payments your install announced before that are not held.

## Check a payment, then release it

1. Take `transaction.confirmed` as usual. Each row of `credits` that waits carries a `held_payment_id`:

   ```json
   {
     "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
     "external_id": "8842",
     "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
     "asset": "btc",
     "amount": "0.25",
     "held_payment_id": "5b0f6c1e-7a52-4f0b-9c3d-2e8a41d7f690"
   }
   ```

2. Do not credit that row yet. Store its `held_payment_id` with it, and show the payment to your customer as pending. Credit a row without a `held_payment_id` as usual. An event can arrive late or twice: a row whose `held_payment_id` you already released stays credited. If you are not sure, read `held_payment.status` in `getTransaction`, or send the release again.
3. Ask your provider about the payment. `tx_hash` and `network` name it.
4. When you accept the payment, call `decideHeldPayment` with that id:

   ```sh
   curl -sS "$FIATLESS_URL/api/v1/held-payments/$HELD_PAYMENT_ID/decision" \
     -H "Authorization: Bearer $FIATLESS_KEY" \
     --json '{"decision": "release"}'
   ```

   It answers `200` with `status: "released"`. The key needs the `payouts:write` scope.
5. After the `200`, credit the customer.

After the release the install sweeps the money into the treasury like any other. A release cannot be taken back. If the call fails or you lose its answer, send it again: the same answer twice changes nothing.

A payment that pays two of your customers, or one customer in two assets, has one `held_payment_id` for each credit. Answer each one.

## While a payment waits

- **It waits as long as you need.** Nothing releases it by itself.
- **Nothing leaves the customer's address,** not even other payments that arrived there. They are swept after your last answer.
- **Your balance already counts it.** `available` in `listBalances` includes payments that wait. Subtract those you have not released before you send a payout. `held` there is the money of payouts and sweeps in progress, not of held payments.
- **`getTransaction` shows it.** Each row of its `credits` has `held_payment`, with the `id` and a `status` of `waiting` or `released`. It is null when the credit was never held. `listTransactions` with `type=payment` shows the same for every payment, so it finds one whose id you did not store.

If you do not accept a payment, do not release it. The money stays at the customer's address. Nothing else that arrives at this address is swept either, so give the customer a new address under another `external_id`, or stop crediting this one.

## Rare cases

- **The payment leaves the chain.** `transaction.reverted` arrives, as for any payment. A release then answers `409` with `payment_not_confirmed`: credit nothing. If the payment confirms again, `transaction.confirmed` names the same `held_payment_id`, and you answer then. It names it even when you released it before. Read `held_payment.status` in `getTransaction`, or send the same answer again, before you credit.
- **The payment comes back with another amount.** If you released it before, the new amount is swept without a second question. If not, it waits with the new amount.
- **A deep reorg meets a sweep that is already signed.** If a reorg removes more blocks than the network's confirmations and takes a released payment, its sweep can still land and take the next payment at that address, one that waits. The money reaches your treasury all the same.
- **The operator credited the money before.** An operator can credit money that no payment event reported ([Credits by an operator](./payments.md#credits-by-an-operator)). If your install later reads it as a payment, that payment waits too, though its money may already be in the treasury. Release it: that moves nothing, but the address can be swept again.
- **The operator restored the database.** An answer you gave after the backup is lost, and no event says so: send the answers you gave since then again. A payment that arrived after the backup comes back with a new `transaction_id` and a new `held_payment_id`: find it by its `tx_hash` and answer the new id.
- **The operator turned `HOLD_PAYMENTS` off.** New payments no longer wait. Those that already wait still need your answer.
