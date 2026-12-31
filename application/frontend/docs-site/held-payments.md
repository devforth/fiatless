# Held payments

A confirmed payment can wait for your decision before its money moves. Use this when you check where money comes from, for example with an anti-money-laundering provider. The check itself is yours: Fiatless only keeps the money at the customer's address until you answer. You then release the payment, or send its money to an address you name.

This is off by default. While it is off, no payment waits and you can skip this page.

## Turn it on

1. Teach your webhook handler `held_payment_id`, as the next section shows. A handler that does not know it credits the customer at once.
2. If your endpoint has an `events` list, add `held_payment.updated` to it. Without it you never hear that a send arrived or failed, or that an operator answered for you.
3. Set `HOLD_PAYMENTS=true` on the api and create its container again ([Configuration](./operate/install/configuration.md#hold-payments)).

Payments that confirmed before that are not held. One you know from `transaction.detected` alone is.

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

2. Do not credit that row yet. Store its `held_payment_id` with it, and show the payment to your customer as pending. Credit a row without a `held_payment_id` as usual. An event can arrive late or twice: a row you already credited stays credited. If you are not sure, read `held_payment` in `getTransaction`, or send the release again, and go by its `status` and `reason` as step 5 says.
3. Ask your provider about the payment. `tx_hash` and `network` name it.
4. When you accept the payment, call `decideHeldPayment` with that id:

   ```sh
   curl -sS "$FIATLESS_URL/api/v1/held-payments/$HELD_PAYMENT_ID/decision" \
     -H "Authorization: Bearer $FIATLESS_KEY" \
     --json '{"decision": "release"}'
   ```

   The key needs the `payouts:write` scope. It answers `200`:

   ```json
   {
     "id": "5b0f6c1e-7a52-4f0b-9c3d-2e8a41d7f690",
     "status": "released",
     "destination": null,
     "amount_sent": null,
     "tx_hash": null,
     "reason": null
   }
   ```

5. After the `200`, credit the customer if `reason` is null. That is the rule for every `released`. With `money_already_left` or `restored` in `reason`, credit nothing on the answer alone: [your own record of the payment decides](#release-with-a-reason).

After the release the install sweeps the money into the treasury like any other. A release cannot be taken back. If the call fails or you lose its answer, send it again: the same answer twice changes nothing.

A payment that pays two of your customers, or one customer in two assets, has one `held_payment_id` for each credit. Answer each one.

## While a payment waits

- **It waits as long as you need.** Nothing releases it by itself.
- **Nothing leaves the customer's address,** not even other payments that arrived there. They are swept after your last answer. A send waits too, until you have answered every payment at the address.
- **Your balance already counts it.** `available` in `listBalances` includes payments that wait. Subtract those you have not released before you send a payout. `held` there is the money of payouts and sweeps in progress, not of held payments.
- **`getTransaction` shows it.** Each row of its `credits` has `held_payment`, with the `id` and the `status`. It is null when the credit was never held. `listTransactions` with `type=payment` shows the same for every payment, so it finds one whose id you did not store.

If you do not accept a payment, do not release it. Send its money away, as the next section shows, or let it stay at the customer's address. While it stays, nothing else that arrives at this address is swept either: give the customer a new address under another `external_id`, or stop crediting this one.

## Send the money to an address

You can send a payment you do not accept straight from the customer's address, for example back to the customer.

1. Ask the customer for the address, and on XRPL for its destination tag, which goes into `destination` as `tag`. Do not take the one the payment came from: an exchange often sends from an address where it credits nobody.
2. Call `decideHeldPayment` with it:

   ```sh
   curl -sS "$FIATLESS_URL/api/v1/held-payments/$HELD_PAYMENT_ID/decision" \
     -H "Authorization: Bearer $FIATLESS_KEY" \
     --json '{"decision": "send", "destination": {"address": "TPyNPixJNqQ5T2wtCvT7DE4D66JUrBn2Ew"}}'
   ```

   It answers `200` with `status: "sending"`.
3. Never credit this payment.
4. Wait for `held_payment.updated` with `status: "returned"`. `amount_sent` is what the address received, and `tx_hash` the transaction:

   ```json
   {
     "id": "0f6f3b0e-4c55-5a0c-8a4f-6d5b1f6c9a21",
     "type": "held_payment.updated",
     "occurred_at": "2026-12-09T08:31:17.204418Z",
     "data": {
       "held_payment_id": "5b0f6c1e-7a52-4f0b-9c3d-2e8a41d7f690",
       "status": "returned",
       "destination": { "address": "TPyNPixJNqQ5T2wtCvT7DE4D66JUrBn2Ew", "tag": null },
       "amount_sent": "250",
       "tx_hash": "7c2d4e6f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b",
       "reason": null,
       "transaction_id": "2f7b9d1c-3e5a-4b6c-8d0e-1f2a3b4c5d6e",
       "network_id": "0ff4b3b2-1f6b-4b0a-9c2f-7a4d9d1e6c38",
       "network": "tron",
       "wallet_id": "6c1d2e3f-4a5b-4c6d-8e7f-9a0b1c2d3e4f",
       "external_id": "8842"
     }
   }
   ```

It is sent once, and never more than the payment brought. The network fee of a native coin, such as TRX, ETH or BTC, comes out of the amount. For a token, and for SOL, the install pays it, and on Solana it may also pay to open the receiver's token account. So do not send a very small token payment back automatically: it can cost you more than the payment is worth. Let a person decide about those.

Once the status is `sending`, `returned` or `released`, another answer gets `409`. The same answer twice changes nothing.

### When an operator must approve

An address you name counts against the install's [payout limits](./payouts.md#when-a-payout-waits-for-approval). Over one of them, or when the coin has no fresh USD price, the answer is `needs_approval`, and nothing is sent yet:

```json
{
  "id": "5b0f6c1e-7a52-4f0b-9c3d-2e8a41d7f690",
  "status": "needs_approval",
  "destination": { "address": "TPyNPixJNqQ5T2wtCvT7DE4D66JUrBn2Ew", "tag": null },
  "amount_sent": null,
  "tx_hash": null,
  "reason": "over the 5,000 USD limit for one destination (6,200 USD to it in 24 hours)"
}
```

The operator approves it, and `held_payment.updated` says `sending`. Until then you can still change your answer: name another address, or release the payment.

### When the money did not arrive

`held_payment.updated` then says `waiting` again, and `reason` says why:

```json
{
  "id": "3d9a1c57-2b60-5e8f-9c14-7e2f0b6d8a35",
  "type": "held_payment.updated",
  "occurred_at": "2026-12-09T08:14:09.551270Z",
  "data": {
    "held_payment_id": "5b0f6c1e-7a52-4f0b-9c3d-2e8a41d7f690",
    "status": "waiting",
    "destination": null,
    "amount_sent": null,
    "tx_hash": null,
    "reason": "token_refused",
    "transaction_id": "2f7b9d1c-3e5a-4b6c-8d0e-1f2a3b4c5d6e",
    "network_id": "0ff4b3b2-1f6b-4b0a-9c2f-7a4d9d1e6c38",
    "network": "tron",
    "wallet_id": "6c1d2e3f-4a5b-4c6d-8e7f-9a0b1c2d3e4f",
    "external_id": "8842"
  }
}
```

Answer again: name another address, name the same one, or release the payment.

| `reason` | What happened |
|---|---|
| `token_refused`, `node_refuses_the_transfer` | The address or the token refused the transfer. Name another address |
| `destination_tag_required` | The XRPL address takes only payments with a destination tag. Ask the customer for it |
| `destination_refuses_the_sender` | The XRPL address takes payments only from senders it authorized. Name another address |
| `destination_account_below_reserve` | The XRPL address has no account yet, and the payment is too small to create one. Name one that has |
| `destination_token_account_unusable` | The Solana address cannot receive this token. Name another address |
| `amount_below_fee` | The payment is not worth its network fee, or the customer's address must keep all of it |
| `money_already_left` | Money left the customer's address after this payment arrived, this payment's or another one's. Look on the chain first whether the address you named has it |
| `coins_not_available`, `coins_spent_elsewhere` | On Bitcoin: another transaction spent the payment's coins, or they cannot be spent now. Look on the chain first whether the address you named has them |
| `restored` | The operator restored the database. See [Rare cases](#rare-cases) |
| `payment_brought_less` | The payment came back from a reorg with less than it brought before |
| Any other | The send failed, as the code says |

## When an operator answers for you

An operator of the install can release a payment or send it to an address in the console, for example when you ask them to. `held_payment.updated` then says `released` or `sending`, as after your own answer. On `released` with `reason` null, credit the customer if you have not; with a reason, [your own record decides](#release-with-a-reason).

## Rare cases

- **Payouts of the asset are off.** To name an address then gets `422` with `asset_unavailable`. A release still works. An address of the install itself, a customer's or the treasury's, gets `422` with `destination_not_allowed`.
- **The payment leaves the chain.** `transaction.reverted` arrives, as for any payment. An answer to a payment you had not released then gets `409` with `payment_not_confirmed`. A release you repeat still gets `200`, so credit nothing while the newest event of the transaction is `transaction.reverted`. If the payment confirms again, `transaction.confirmed` names the same `held_payment_id`, and you answer then. It names it even when you released it before. Read `status` and `reason` of its `held_payment` in `getTransaction`, or send the same answer again, before you credit.
- **The payment comes back with another amount.** If you released it before, the new amount is swept without a second question. If not, it waits with the new amount.
- **An XRPL address keeps its reserve.** The network lets no account go below its base reserve, 1 XRP when this was written. So the first payment to a customer's address arrives without it, and the next ones whole, less the fee.
- **A Solana address keeps nothing or a minimum.** If the send would leave the customer's address less SOL than the network's rent-exempt minimum, a part of a thousandth of a SOL, that minimum stays there and the send is smaller by the difference. An address new to Solana cannot receive less SOL than the minimum either: such a send fails as `node_refuses_the_transfer`.
- **A send failed on the chain.** It still paid its network fee. For a native coin the next send takes that fee out of the money at the customer's address, so less can arrive. You are asked again a little later, once one reorg of the depth your operator's scanner follows can no longer turn that transaction into one that pays: a few minutes on Tron, Solana and XRPL, and on an EVM network as many blocks as the operator's `EVM_MAX_REORG_DEPTH` (128 by default, about 26 minutes on Ethereum). Until then the payment stays `sending`. If the transaction pays after such a reorg, the payment becomes `returned`.
- **A send can wait up to an hour.** It does after a send that failed, and when another payment arrived at the address just before it left.
- **A Bitcoin payment in many outputs.** One send takes the payment's 200 largest outputs at the customer's address and leaves out those worth less than their own fee. `amount_sent` is what arrived. What stays is swept into the treasury.
- **A deep reorg meets a send.** If a reorg removes more blocks than the network's confirmations, a send that is already signed can take the next payment at that address, and one that arrived can leave the chain for good while its status stays `returned`. On an EVM network, Tron, Solana and XRPL a failed one can still land after you answered again only if the reorg is deeper than your operator's scanner follows, or a second one follows the first; the gateway itself never sends a failed one again. A Bitcoin send that the node refused can still be mined without any reorg. No answer of yours can prevent this. Your operator gets an alert when one that arrived leaves the chain, except on Bitcoin.
- **A deep reorg meets a sweep that is already signed.** If a reorg removes more blocks than the network's confirmations and takes a released payment, its sweep can still land and take the next payment at that address, one that waits. The money reaches your treasury all the same.
- **The operator credited the money before.** An operator can credit money that no payment event reported ([Credits by an operator](./payments.md#credits-by-an-operator)). If your install later reads it as a payment, that payment waits too, though its money may already be in the treasury. Release it: that moves nothing, but the address can be swept again.
- **The operator restored the database.** An answer you gave after the backup is lost, and no event says so: send the answers you gave since then again. Give each payment the same answer as before, and never send away one you have credited. A payment that was on its way to an address comes back as `waiting` with `restored` or `money_already_left`: look on the chain first, also for a transaction that is in no block yet. If it is on its way to the address you named, wait. If that address has the money, release the payment and credit nothing: that only lets the customer's address be swept again. If it has not, answer the payment again. A release can now [have a reason](#release-with-a-reason) too. While the operator recovers the database, every answer gets `503`. A payment that arrived after the backup comes back with a new `transaction_id` and a new `held_payment_id`: find it by its `tx_hash` and answer the new id.
- **The operator turned `HOLD_PAYMENTS` off.** New payments no longer wait. Those that already wait still need your answer.

### When a release has a reason {#release-with-a-reason}

`money_already_left` or `restored` on a `released` payment means: after this payment arrived, money left the customer's address in a transaction the install does not know, or may have. This happens almost only after the operator restored the database. It was this payment's money or another payment's at the same address, and the install cannot tell which. So go by what you had answered before the restore, not by this release. For a payment you had sent to an address, look on the chain first, also for a transaction that is in no block yet:

| Your last answer before the restore | What to do |
|---|---|
| Send it to an address, and the chain shows it there or on its way there | Credit nothing |
| Send it to an address, and it never got there | As for no answer, the last row: the money can still be at the customer's address |
| Release it | Keep the credit, or give it if you had not. The treasury has the money, or gets it with the next sweep |
| None | Ask your operator, who [compares the address's balance](./operate/run/backups-and-recovery.md#compare-a-held-payment) with the payment. Credit the customer only when the money is there |

To send such a payment to an address when its money is still there, release it and request a [payout](./payouts.md) instead: except on Bitcoin, a send comes back as `waiting` with `money_already_left` each time.
