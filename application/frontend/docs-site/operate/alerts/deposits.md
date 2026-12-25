---
title: "Deposits"
---

# Deposits

Each customer address is read on chain at least once a day and compared with the ledger. These alerts say where the two
disagree, and where the reading itself falls behind.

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

The ledger counts more at a customer address than the chain holds, so payouts could spend money that is not there. There
is no button. Do not credit or count anything to make it go away.

Compare the address's recorded transactions with an explorer:

```sql
SELECT gap.deposit_wallet_id, gap.chain_asset_id, gap.position, gap.chain_balance, gap.ledger_balance, gap.delta,
       credit.credit_tx_hash, credit.closed_at AS credited_at
  FROM deposit_gap_incidents AS gap
  LEFT JOIN deposit_gap_incidents AS credit
    ON credit.deposit_wallet_id = gap.deposit_wallet_id AND credit.chain_asset_id = gap.chain_asset_id
   AND credit.status = 'credited'
 WHERE gap.kind = 'ledger_above_chain' AND gap.status = 'open';

SELECT tx_hash, state, wallet_amount, block_position
  FROM wallet_transactions
 WHERE wallet_id = (SELECT wallet_id FROM deposit_wallets WHERE id = '<deposit wallet id>')
   AND chain_asset_id = '<asset id>'
 ORDER BY block_position;
```

- **The difference equals an earlier credit.** The ledger counts that deposit twice. It is reversed by itself when a
  decoder records the credit's own transaction. Otherwise reverse it:

  ```
  fiatless reverse-gap-credit -incident <alarm> -credit <credited gap> -amount <delta> -operator <you> -reason "<what you checked>"
  ```

  The merchant gets `wallet.deposit_credit_reversed`.
- **Money left in a transaction the ledger does not have.** Someone else signed with the address's key: treat it as
  [a leaked seed](../incidents/compromise.md#seed).
- **Neither.** The node answered with old data, or the ledger kept something a reorg took. Compare with a second node, and
  keep the case for an engineer if it stays.

It closes by itself once the chain and the ledger agree.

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
