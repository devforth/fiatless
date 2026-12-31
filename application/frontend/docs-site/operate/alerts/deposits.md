---
title: "Deposits"
---

# Deposits

Each customer address is read on chain at least once a day and compared with the ledger. These alerts say where the two
disagree, and where the reading itself falls behind. One more is about payments that wait for an answer.

## DepositGapsOpen {#depositgapsopen}

A customer address holds more than the ledger counts: money arrived in a way no decoder recorded, such as a token paid
before you added it, or a validator's withdrawal. It is safe at the address. Nothing credits it by itself.

The console lists the gaps under Blockchain, **Deposit gaps**:

```sql
SELECT gap.id, gap.kind, deposit.external_id, gap.chain_asset_id, gap.position, gap.block_hash,
       gap.chain_balance, gap.ledger_balance, gap.delta, gap.detected_at, gap.last_seen_at
  FROM deposit_gap_incidents AS gap
  JOIN deposit_wallets AS deposit ON deposit.id = gap.deposit_wallet_id
 WHERE gap.status = 'open'
 ORDER BY gap.detected_at;
```

1. Find the transaction on an explorer.
2. Credit the gap on its page (**Credit**, with a reason and the transaction hash). This needs
   `custom:deposit_gaps.credit`. The ledger gets exactly the difference you saw, and the merchant gets
   `wallet.deposit_credited`.

The next sweep moves the money to the treasury, except on Bitcoin: there, spend the coin to the treasury with the
address's own key, then **Count** on Home.

The page can refuse:

| Code | What to do |
|---|---|
| `gap_changed`, `gap_not_open` | The gap moved or closed. Look at it again after the next comparison |
| `reading_orphaned` | A reorg took the block it was read at. Wait for a new reading |
| `payout_off_chain` | A reorg undid a payout of the coin. Wait until it lands again ([PayoutOffChain](payouts.md#payoutoffchain)) |
| `ledger_above_chain` | This is the opposite case: [LedgerAboveChain](#ledgerabovechain) |
| `unnamed_spend_at_address` | Someone else signed with the address's key. Do not credit it: treat it as [a leaked seed](../incidents/compromise.md#seed) and keep the gap for an engineer |

## LedgerAboveChain {#ledgerabovechain}

The ledger counts more at a customer address than the chain holds, so payouts could spend money that is not there. Do not
credit or count anything to make it go away.

Open the case in **Cases**, under **Deposit gaps**. Compare the address's transactions on the customer's page with an
explorer.

- **A credit covers a payment the ledger has recorded since.** The ledger counts that payment twice. A credit is reversed
  by itself when a decoder records its own transaction for the whole amount. Otherwise press **Take back credit** beside
  the case (`custom:deposit_gaps.credit`), and choose the credit if the address has several: the one that equals the
  excess if one does, else the one that covers the payment. When the ledger took in nothing since the credit, look for an
  outflow in an explorer before you take it back. The credit goes back whole, and the merchant gets
  `wallet.deposit_credit_reversed`. This cannot be undone. The dialog says what the next comparison should find:
  - nothing, when the credit equals the excess: the case closes;
  - a [deposit gap](#depositgapsopen), when the credit covered more payments than are recorded: credit it. If it is
    smaller than the dialog said and no payment was recorded since, money may have left the address: do not credit it,
    and go on as below;
  - this case again with a smaller excess: go through this list again.
- **The case says "Left by the readings".** That much left the address in no recorded transaction, or a node once answered
  too much. Look for the outflow in an explorer. Only if there is none, take back the credit that equals the excess, or
  each credit when all of them together equal it: the case then closes, and no alarm shows that money again.
- **Money left in a transaction the ledger does not have.** Someone else signed with the address's key: treat it as
  [a leaked seed](../incidents/compromise.md#seed).
- **Neither.** The node answered with old data, or the ledger kept something a reorg took. Compare with a second node, and
  keep the case for an engineer if it stays.

It closes by itself once the chain and the ledger agree.

**Take back credit** can refuse:

| Code | What to do |
|---|---|
| `alarm_is_not_the_credit` | It names the credit to take back instead. If it names none, money left the address by its earlier readings, and taking this credit back would hide it: go on as for money that left. The same when it refuses a larger credit after you took back the smaller one it named: the larger one waits until the ledger records its other payment |
| `unnamed_spend_at_address` | Someone else signed with the address's key: treat it as [a leaked seed](../incidents/compromise.md#seed) |
| `gap_changed`, `gap_not_open`, `credit_not_credited` | The case changed or closed, or the credit is already taken back. Look again after the next comparison |
| `reading_orphaned`, `payout_off_chain` | As for [a credit](#depositgapsopen) |

## DepositBalanceChecksBehind {#depositbalancechecksbehind}

For two hours, balance checks on the network have been over 4.5 hours late, or its node has refused an address's read:
the alert's `cause` says which, and both can fire at once.
Until they pass, a gap at those addresses goes unseen.

```sql
SELECT left(last_error, 400) FROM task_health WHERE task_name LIKE 'deposit-reconciliation-%';

SELECT failure.deposit_wallet_id, deposit.address, failure.failed_at
  FROM deposit_balance_read_failures AS failure
  JOIN deposit_wallets AS deposit ON deposit.id = failure.deposit_wallet_id
 WHERE failure.failed_at IS NOT NULL;
```

- **The second query lists addresses.** `last_error` has the node's answer. The usual causes are a token whose `balanceOf` fails for the
  address, and a node without the state it is asked for. Fix the node or the coin; each address is read again after 15
  minutes.
- **It lists none, and you created many addresses or added a token.** Wait: 10,000 new addresses take about seven hours.
- **It lists none, and nothing was added.** The network was left out at startup (`/readyz` names it to an `admin:metrics`
  key), or its node or Tron plan is too slow for the addresses. Use a faster node or a larger plan ([Small
  plans](../connect/tron.md#small-plans)).

## HeldPaymentsWaiting {#heldpaymentswaiting}

A [held payment](../../held-payments.md) on this network has waited more than a day. The money is safe at the customer's
address, but nothing else that arrived there moves either. The console lists it under **Held payments**, and its state
says what it waits for:

- **Waiting: the merchant's answer.** Ask for it, the event may have been missed. You can answer for the merchant:
  **Release** when it accepts the payment, **Send…** when it names an address for the money. Neither can be
  taken back, and the merchant hears of both.
- **To approve: your approval.** The merchant named an address, and the payment is over a
  [payout limit](../run/money-lanes.md#payout-approval). **Approve…** sends the money there.
- **Sending: the transfer.** It goes out by itself once its cause ends. This lists what each one waits for:

```sql
-- What each held payment on its way to an address waits for
SELECT hold.id, hold.blockchain_id, hold.answered_at,
       (SELECT count(*) FROM payment_holds AS other
          JOIN chain_transactions AS payment ON payment.id = other.chain_transaction_id AND payment.state <> 'reverted'
         WHERE other.deposit_wallet_id = hold.deposit_wallet_id
           AND other.status IN ('waiting', 'needs_approval')) AS others,
       (SELECT concat_ws(' ', send.status, send.tx_hash, send.failure_code, send.last_error) FROM withdrawals AS send
         WHERE send.payment_hold_id = hold.id ORDER BY send.created_at DESC LIMIT 1) AS newest_send,
       (SELECT concat_ws(' ', run.status, run.failure_code) FROM bitcoin_sweep_runs AS run
         WHERE run.payment_hold_id = hold.id ORDER BY run.created_at DESC LIMIT 1) AS newest_bitcoin_send
  FROM payment_holds AS hold
 WHERE hold.status = 'sending'
 ORDER BY hold.answered_at;
```

| You see | What to do |
|---|---|
| `others` is not 0 | Another payment at the address waits for its answer. Get that one first |
| No send, or a `failed` one | The api's log says why: search it for the payment's id. The fee is over [your limit](payouts.md#payoutsoverthefeelimit), the treasury is short of the native coin, or the node does not answer |
| A send `queued` | `last_error` says what it waits for ([the table](sweeps.md#queued-sweeps)) |
| A send `broadcast` or `confirming`, and its transaction failed in a block | It waits until one reorg of the followed depth can no longer change that, then the merchant is asked again. If it stays, the scanner is [halted](../incidents/halted-scanner.md) or [behind](scanners.md#scannerbehindhead) |
| A send `broadcast` or `confirming`, in no block | It does not land: [PayoutNotOnChain](payouts.md#payoutnotonchain), on Bitcoin [BitcoinConsolidationNotConfirming](sweeps.md#bitcoinconsolidationnotconfirming) |
