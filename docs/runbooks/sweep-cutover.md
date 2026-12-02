# Sweep cutover: draining the old sweep engine

From schema version 182 the payout lanes sweep EVM, Tron, Solana and XRPL deposits (a sweep is a `withdrawals` row
of kind `sweep`, its gas a row of kind `gas_top_up`), and the old sweep engine is no longer composed. Bitcoin keeps
its batched consolidation and needs nothing here. A fresh install has nothing to drain.

Migration 182 refuses with `old_sweeps_not_drained`, naming each table that still holds live state, while any leg of
the old engine is live: an active fee hold, a leg that is not terminal, a live nonce, or an unresolved reconciliation
or reorg case. A leg the old engine parked for good counts as drained once it proves nothing can land: parked as
`plan_expired_unsigned`, `nonce_consumed_elsewhere` or `closed_by_operator`, with each byte it signed on a nonce that
another transaction took, its allocation `replaced` or the taking proven at a block the chain has confirmed. A refused
upgrade applies nothing; the running version keeps running.

Migration 184 checks again, then drops the old engine's tables. It also refuses while a transaction of the old engine
that landed waits for its link in `unlinked_sweep_landings`, whose treasury credit would then never post, or while an
account is still frozen for one of its reorgs. No version from 182 on can finish either: the treasury custody reading
stays unsettled on that network, naming the transaction, until it is resolved by hand. Run the drain query below on a
version before 184; it reads tables 184 drops.

A refused job leaves the stream at its version and dirty, and `/readyz` fails its `schema` check until it is set back:
once the cause is resolved, run `force 181` after 182, or `force 183` after 184, as
[Forcing the recorded version](production-deploy-and-rollback.md#forcing-the-recorded-version) shows, then the job again.

## Steps

1. On the running version, turn **Auto sweep** off on every EVM, Tron, Solana and XRPL network page. Press no
   **Sweep now**.
2. Run the query below every few minutes until `live` is 0 on every row. Tron legs end within about 30 minutes,
   Solana and XRPL legs within their signing windows, EVM legs once they confirm or reach reconciliation.
3. A leg that will not end goes through the doors the running version still has (resolve its reconciliation case,
   fail its consumed nonce). Never delete a row: a signed leg can still land.
4. Wait until `newest_settled_depth` is above the network's followed reorg depth (`EVM_MAX_REORG_DEPTH`, or the
   network's confirmation count elsewhere), so no settled leg can still be reorged away.
5. Deploy. Turn Auto sweep back on.

## The drain query

```sql
SELECT chain.name AS network,
       (SELECT count(*) FROM evm_sweep_fee_reservations AS hold
         WHERE hold.blockchain_id = chain.id AND hold.status = 'active')
     + (SELECT count(*) FROM evm_sweep_leg_executions AS leg
         WHERE leg.blockchain_id = chain.id
           AND leg.status NOT IN ('settled', 'failed', 'cancelled', 'expired_unsent')
           AND NOT (leg.status = 'operator_attention' AND
                    leg.attention_reason_code IN ('plan_expired_unsigned', 'nonce_consumed_elsewhere',
                                                  'closed_by_operator') AND
                    NOT EXISTS (SELECT 1 FROM evm_sweep_signed_transaction_intents AS intent
                                  JOIN evm_sweep_nonce_allocations AS nonce
                                    ON nonce.id = intent.evm_sweep_nonce_allocation_id
                                 WHERE intent.evm_sweep_leg_execution_id = leg.id
                                   AND nonce.status <> 'replaced'
                                   AND NOT evm_nonce_consumed_elsewhere(nonce.blockchain_id, nonce.address,
                                                                        nonce.nonce, intent.tx_hash))))
     + (SELECT count(*) FROM evm_sweep_nonce_allocations AS nonce
         WHERE nonce.blockchain_id = chain.id
           AND nonce.status IN ('allocated', 'signed', 'broadcast', 'reconciliation_required', 'operator_attention'))
     + (SELECT count(*) FROM evm_sweep_reconciliation_cases AS reconciliation
         WHERE reconciliation.blockchain_id = chain.id AND reconciliation.status <> 'resolved')
     + (SELECT count(*) FROM evm_sweep_canonical_reorg_cases AS reorg
         WHERE reorg.blockchain_id = chain.id AND reorg.status <> 'resolved') AS live,
       (SELECT min(checkpoint.next_position - landed.inclusion_position)
          FROM evm_sweep_transaction_links AS link
          JOIN chain_transactions AS landed ON landed.id = link.chain_transaction_id
          JOIN chain_sync_checkpoints AS checkpoint
            ON checkpoint.blockchain_id = link.blockchain_id AND checkpoint.stream LIKE 'live:%'
         WHERE link.blockchain_id = chain.id) AS newest_settled_depth
  FROM blockchains AS chain
 ORDER BY chain.name;
```
