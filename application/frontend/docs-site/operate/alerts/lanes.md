---
title: "Lanes"
external: [max_locks_per_transaction]
---

# Lanes

The background lanes: one that does no work, and one that owes work and finishes none.

## LaneFailingEveryCycle {#lanefailingeverycycle}

A lane does no work: it fails every cycle, went silent, hangs in one run, or never succeeded since it was installed.

```sql
SELECT task_name, state, consecutive_failures, runner_id, last_success_at,
       clock_timestamp() - updated_at AS since_heartbeat, left(last_error, 400) AS last_error
  FROM task_health ORDER BY consecutive_failures DESC, updated_at;
```

1. **It fails.** `last_error` says why, almost always a node, a provider or a credential. Fix that; the alert clears
   after two clean cycles.
2. **It is silent** (an old heartbeat, or no row). No replica runs it: is the `api` up, and does `/readyz`, read with an
   `admin:metrics` key, name its network as left out? `task heartbeat not recorded` in the log is the database refusing
   the heartbeat, not a dead lane.
3. **It hangs in one run** (`state` is `running` for over 30 minutes). `runner_id` names the process. If it is gone, the
   next good cycle on any replica clears the row. If it is alive, restart that replica.
4. **It never succeeded.** After an update this is a broken release: go back or fix it, do not wait.

### What `last_error` names {#last-error}

| `last_error` | What to do |
|---|---|
| `tron_contract_unreadable` | [A Tron contract the scanner cannot read](../incidents/halted-scanner.md#a-tron-contract-the-scanner-cannot-read) |
| `solana_transaction_unreadable` | [A Solana transaction the scanner cannot read](../incidents/halted-scanner.md#a-solana-transaction-the-scanner-cannot-read) |
| `the trace of the next block` | [A block its node cannot trace](../connect/evm-nodes.md#untraceable-block) |
| `the node answered for a position further past the scanner than its reader allows` | The scanner is far behind ([ScannerBehindHead](scanners.md#scannerbehindhead)), or the node names blocks the chain does not have: use another node |
| `task panic:` | The lane met an answer it cannot read. Use another node. If a healthy one answers the same, report it with the `task panic recovered` log line |
| `invalid durable EVM prepared-attempt evidence: withdrawal <id>` | That payout contradicts itself. Nothing moves it and the others go on: keep it for an engineer |
| `settlement refused` | [A settlement the chain does not match](#settlement-refused) |
| `bitcoin UTXO ingestion run was cut by its deadline` | [The section below](#a-bitcoin-utxo-ingestion-run-cut-by-its-deadline) |
| `out of shared memory` | [The database is out of locks](#out-of-shared-memory) |

### Every node call times out, and the node answers from elsewhere {#node-calls-time-out}

The `api`'s open connections went silent: a VPN or route change on the host, or a load balancer that dropped them. The
`api` opens fresh ones by itself within about 25 seconds, on Tron within two and a half minutes. If calls still time out,
ask the node from the `api`'s network, by its scheme, host and port alone (the path often carries the key):

```
docker run --rm --network container:<api container> --entrypoint wget <image> -q -T 10 -O /dev/null <scheme>://<node host>[:<port>]/
```

No output, or an HTTP error, means the path works. `download timed out` means it does not: if the host reaches the node,
recreate the `api`; if not, fix the host's network.

### The database is out of locks {#out-of-shared-memory}

`out of shared memory (SQLSTATE 53200)` means that PostgreSQL's table of locks is full. Lanes on every network fail until
it has room, and nothing is half-written. Find who holds the locks:

```sql
SELECT lock.pid, count(*) AS locks, session.usename, session.state,
       now() - session.xact_start AS open_for, left(session.query, 80) AS query
  FROM pg_locks AS lock
  JOIN pg_stat_activity AS session ON session.pid = lock.pid
 GROUP BY lock.pid, session.usename, session.state, session.xact_start, session.query
 ORDER BY locks DESC
 LIMIT 10;
```

End a session that should not be there with `SELECT pg_cancel_backend(<pid>)`. If they are Fiatless's own, set
`max_locks_per_transaction` to 256, on a standby too, and restart the database server.

### A settlement the chain does not match {#settlement-refused}

A payout settles only when the chain shows the treasury debited and the destination credited the amount. A payout whose
transaction shows something else is refused, keeps its holds and is tried again. After five refusals it is
[set aside](payouts.md#laneitemsetaside).

```sql
SELECT id, blockchain_id, kind, status, tx_hash, last_error_at FROM withdrawals
 WHERE last_error = 'settlement_refused' AND status IN ('broadcast', 'confirming');
```

Read its transaction on an explorer, then rule on it. The lane settles it at its next cycle:

```
fiatless settle-payout -withdrawal <id> -as delivered|failed -operator <name> -reason "<what the chain shows>"
```

`delivered` books the amount and the fee. `failed` gives the amount back, books the fee and sends `payout.failed`. The
command takes only a refused payout whose own confirmed transaction is short or unclear. Any other refusal is a defect:
report it.

## LaneMakingNoProgress {#lanemakingnoprogress}

A lane owes work on a network and has finished none for two hours, or a sweep or gas top-up it sent is in no block after
an hour. The lane goes on by itself once the cause is fixed.

| Lane | Owes | Look at |
| --- | --- | --- |
| `payouts` | A payout not finished | [WithdrawalsNotLeavingTheQueue](payouts.md#withdrawalsnotleavingthequeue), [PayoutNotOnChain](payouts.md#payoutnotonchain) |
| `confirmations` | A transaction in a block, not confirmed | [ScannerBehindHead](scanners.md#scannerbehindhead), [ScannerHalted](scanners.md#scannerhalted), the network's confirmation lane in `task_health` |
| `sweeps` | A sweep or gas top-up not finished | [DepositsNotSwept](sweeps.md#depositsnotswept), and [PayoutNotOnChain](payouts.md#payoutnotonchain) for one already sent |
| `history` | A history job not finished | [WalletHistoryNeverCompletes](history.md#wallethistorynevercompletes) |

[PayoutNotOnChain](payouts.md#payoutnotonchain)'s query lists sent sweeps and top-ups too, and its steps apply. On EVM a
gas top-up takes the treasury's next nonce, so the network's payouts wait behind one the node keeps refusing.

## The lanes that keep the totals {#kept-totals}

### A Bitcoin UTXO ingestion run cut by its deadline

The `bitcoin-utxo-ingest-<network>` lane records the coins that payouts and consolidations spend. A run gets 60 seconds
in one transaction. One cut there wrote nothing, and the next run takes the same blocks again: nothing is skipped or
written twice. Until one commits, new coins cannot be spent and payouts that spent coins do not settle.

The run was waiting for the database:

1. Look for a transaction that holds the rows it needs, such as an open `psql` session or a stuck job. `before it chose
   its window` in the error means that something holds the lane's own cursor.

   ```sql
   SELECT pid, state, wait_event_type, wait_event, now() - xact_start AS open_for,
          left(query, 120) AS query
     FROM pg_stat_activity
    WHERE datname = current_database() AND xact_start < now() - interval '10 seconds'
    ORDER BY xact_start;
   ```

   End the one that should not be there with `SELECT pg_cancel_backend(<pid>)`, then `pg_terminate_backend(<pid>)` if it
   stays.
2. Otherwise the database is overloaded: relieve it. The lane goes on by itself.

Do not move `bitcoin_utxo_ingestion_cursors` by hand: the coins of the skipped blocks would never exist. If the error
stays, keep the positions it names for an engineer.

### A custody evaluation run cut by its deadline

The `canonical-<family>-custody-evaluation-<network>` lane compares the treasury's balance on chain with the ledger, for
Home. Until a run finishes, Home shows the treasury as still being evaluated. No money waits on it, and **Count** works
without it. Free the database as in the section above.

### Check the kept totals {#check-kept-totals}

Home, **Count** and the console's payment lists read totals that the database keeps beside the history. Each check below
lists the rows that differ from the history. It lists none unless something wrote past the schema's triggers, such as a
restore of only some tables. A listed row is a defect: save the output and report it, then rebuild.

What each address holds on chain:

```sql
-- Addresses whose kept custody is not the sum of their counted effects
SELECT blockchain_id, chain_asset_id, address, kept.confirmed_amount AS kept, summed.confirmed AS effects
  FROM (SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, sum(effect.amount) AS confirmed
          FROM public.chain_effects AS effect
          JOIN public.chain_events AS event
            ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
         WHERE effect.kind IN ('balance_delta', 'fee') AND event.status = 'canonical'
           AND event.finality IN ('confirmed', 'finalized') AND event.block_position IS NOT NULL
         GROUP BY 1, 2, 3) AS summed
  FULL JOIN public.chain_address_balances AS kept USING (blockchain_id, chain_asset_id, address)
 WHERE COALESCE(kept.confirmed_amount, 0) <> COALESCE(summed.confirmed, 0);
```

What the ledger counts for each treasury:

```sql
-- Treasuries whose kept count is not the sum of their postings
WITH RECURSIVE roots AS (
    SELECT root.id, root.blockchain_id, root.chain_asset_id
      FROM public.ledger_postings AS root
      LEFT JOIN public.chain_effects AS effect ON effect.id = root.chain_effect_id
      LEFT JOIN public.chain_signer_bindings AS bound ON bound.blockchain_id = root.blockchain_id
      LEFT JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = root.blockchain_id
     WHERE root.reverses_posting_id IS NULL
       AND NOT EXISTS (SELECT 1 FROM public.deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
       AND (root.source_type <> 'chain_effect'
            OR (runtime.blockchain_id IS NOT NULL
                AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(bound.main_address)
                                          ELSE bound.main_address END))
), chain AS (
    SELECT roots.blockchain_id, roots.chain_asset_id, posting.id, posting.direction, posting.amount
      FROM roots JOIN public.ledger_postings AS posting ON posting.id = roots.id
    UNION ALL
    SELECT chain.blockchain_id, chain.chain_asset_id, reversal.id, reversal.direction, reversal.amount
      FROM chain JOIN public.ledger_postings AS reversal ON reversal.reverses_posting_id = chain.id
), summed AS (
    SELECT blockchain_id, chain_asset_id,
           sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END) AS posted
      FROM chain GROUP BY 1, 2
)
SELECT blockchain_id, chain_asset_id, kept.posted AS kept, summed.posted AS postings
  FROM summed FULL JOIN public.treasury_posted_balances AS kept USING (blockchain_id, chain_asset_id)
 WHERE COALESCE(kept.posted, 0) <> COALESCE(summed.posted, 0);
```

Each wallet's movements, which Payments and Transactions show:

```sql
-- Movements whose kept row is not the sum of their effects
WITH summed AS (
    SELECT ours.id AS wallet_id, effect.chain_asset_id, event.chain_transaction_id, effect.blockchain_id,
           COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) AS amount,
           max(event.event_time) AS event_time, max(event.block_position) AS block_position
      FROM public.chain_effects AS effect
     -- Each effect's wallet of ours by its address alone, and its event by key: read from the wallets' side,
     -- statistics that see one address holding most effects scanned every effect once per wallet; joined to the
     -- wallets' meta, no statistics read every wallet once per effect.
     CROSS JOIN LATERAL (
           SELECT ours.id
             FROM (SELECT ours.id, ours.address, ours.meta_id FROM public.wallets AS ours
                    WHERE ours.address = effect.address OR lower(ours.address) = effect.address
                   OFFSET 0) AS ours
             JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id
             JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
            WHERE meta.blockchain_id = effect.blockchain_id
              AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(ours.address) ELSE ours.address END
           OFFSET 0) AS ours
     CROSS JOIN LATERAL (
           SELECT event.chain_transaction_id, event.status, event.event_time, event.block_position
             FROM public.chain_events AS event WHERE event.id = effect.event_id
           OFFSET 0) AS event
     WHERE effect.kind IN ('balance_delta', 'fee') AND event.chain_transaction_id IS NOT NULL
     GROUP BY 1, 2, 3, 4
)
SELECT COALESCE(summed.wallet_id, kept.wallet_id) AS wallet_id,
       COALESCE(summed.chain_asset_id, kept.chain_asset_id) AS chain_asset_id,
       COALESCE(summed.chain_transaction_id, kept.chain_transaction_id) AS chain_transaction_id,
       kept.amount::text AS kept, summed.amount::text AS effects
  FROM summed
  FULL JOIN public.wallet_movements AS kept
    ON kept.wallet_id = summed.wallet_id AND kept.chain_asset_id = summed.chain_asset_id
   AND kept.chain_transaction_id = summed.chain_transaction_id
 WHERE (summed.wallet_id, summed.blockchain_id, summed.amount::text, summed.event_time, summed.block_position)
       IS DISTINCT FROM (kept.wallet_id, kept.blockchain_id, kept.amount::text, kept.event_time, kept.block_position);
```

Rebuild as the schema owner, the role `fiatless migrate` runs as. Each rebuild holds every write of the history until it
commits, about as long as summing the whole history takes. The first is for addresses and treasuries, the second for
movements:

```sql
BEGIN;
LOCK TABLE public.chain_events, public.chain_effects, public.ledger_postings,
           public.deposit_gap_incidents, public.chain_signer_bindings, public.chain_runtime_identities
    IN SHARE ROW EXCLUSIVE MODE;
UPDATE public.chain_address_balances SET confirmed_amount = 0 WHERE confirmed_amount <> 0;
INSERT INTO public.chain_address_balances AS balance (blockchain_id, chain_asset_id, address, confirmed_amount)
SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, sum(effect.amount)
  FROM public.chain_effects AS effect
  JOIN public.chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
 WHERE effect.kind IN ('balance_delta', 'fee') AND event.status = 'canonical'
   AND event.finality IN ('confirmed', 'finalized') AND event.block_position IS NOT NULL
 GROUP BY 1, 2, 3
    ON CONFLICT (blockchain_id, chain_asset_id, address) DO UPDATE SET confirmed_amount = EXCLUDED.confirmed_amount;
SELECT public.recount_treasury_posted_balances(id) FROM public.blockchains;
COMMIT;
```

```sql
BEGIN;
LOCK TABLE public.chain_events, public.chain_effects, public.wallet_meta, public.chain_runtime_identities,
           public.wallets
    IN SHARE ROW EXCLUSIVE MODE;
DELETE FROM public.wallet_movements;
SELECT public.recount_wallet_movements_of_wallets(ARRAY(SELECT id FROM public.wallets));
COMMIT;
```

Whether one of our wallets sent a payment that is still pending:

```sql
-- Pending payments whose kept own-spend verdicts are not their rule
SELECT kept.chain_transaction_id, kept.verdicts AS kept, judged.verdicts AS rule
  FROM public.pending_own_spend_verdicts AS kept
  LEFT JOIN LATERAL (
       SELECT jsonb_object_agg(moved.chain_asset_id::text, ((EXISTS (
            SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
             WHERE meta.blockchain_id = payment.blockchain_id
               AND own.address = payment.sender_address)
        OR (EXISTS (
            SELECT 1 FROM public.chain_runtime_identities AS runtime
             WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
        AND EXISTS (
            SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
             WHERE meta.blockchain_id = payment.blockchain_id
               AND lower(own.address) = lower(payment.sender_address))))
        OR (payment.sender_address IS NULL AND EXISTS (
            SELECT 1 FROM public.chain_events AS spent_event
             CROSS JOIN LATERAL (
                   SELECT spent.address, spent.amount, spent.blockchain_id FROM public.chain_effects AS spent
                    WHERE spent.event_id = spent_event.id
                   OFFSET 0) AS spent
             WHERE spent_event.chain_transaction_id = payment.id
               AND spent.blockchain_id = spent_event.blockchain_id AND spent.amount < 0
               AND (EXISTS (
            SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
             WHERE meta.blockchain_id = payment.blockchain_id
               AND own.address = spent.address)
        OR (EXISTS (
            SELECT 1 FROM public.chain_runtime_identities AS runtime
             WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
        AND EXISTS (
            SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
             WHERE meta.blockchain_id = payment.blockchain_id
               AND lower(own.address) = lower(spent.address))))))
        OR EXISTS (
            SELECT 1 FROM (
                   SELECT spent.address FROM public.chain_events AS spent_event
                    CROSS JOIN LATERAL (
                          SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
                            FROM public.chain_effects AS spent
                           WHERE spent.event_id = spent_event.id
                          OFFSET 0) AS spent
                    WHERE spent_event.chain_transaction_id = payment.id
                      AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = moved.chain_asset_id
                      AND spent_event.status <> 'orphaned'
                    GROUP BY spent.address
                   HAVING sum(spent.amount) < 0) AS spender
             WHERE (EXISTS (
            SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
             WHERE meta.blockchain_id = payment.blockchain_id
               AND own.address = spender.address)
        OR (EXISTS (
            SELECT 1 FROM public.chain_runtime_identities AS runtime
             WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
        AND EXISTS (
            SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
             WHERE meta.blockchain_id = payment.blockchain_id
               AND lower(own.address) = lower(spender.address))))))) AS verdicts
         FROM public.chain_transactions AS payment
        CROSS JOIN LATERAL (
              SELECT DISTINCT effect.chain_asset_id
                FROM public.chain_events AS event
                JOIN public.chain_effects AS effect ON effect.event_id = event.id
               WHERE event.chain_transaction_id = payment.id) AS moved
        WHERE payment.id = kept.chain_transaction_id AND payment.state IN ('detected', 'confirming')) AS judged ON true
 WHERE kept.verdicts IS DISTINCT FROM judged.verdicts;
```

One such row can appear when a wallet is created while its payment is being written, and it goes once the payment
confirms. Deleting these rows is always safe (`DELETE FROM public.pending_own_spend_verdicts`): the console then judges
those payments from their history. To keep them again, as the schema owner:

```sql
BEGIN;
SELECT public.forget_pending_own_spends(ARRAY(
    SELECT payment.id FROM public.chain_transactions AS payment WHERE payment.state IN ('detected', 'confirming')
    UNION
    SELECT kept.chain_transaction_id FROM public.pending_own_spend_verdicts AS kept));
WITH judged AS (
    SELECT payment.id AS chain_transaction_id, moved.chain_asset_id,
           (WITH spent_event AS MATERIALIZED (
                 SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status
                   FROM public.chain_events AS event WHERE event.chain_transaction_id = payment.id)
            SELECT ((EXISTS (
            SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
             WHERE meta.blockchain_id = payment.blockchain_id
               AND own.address = payment.sender_address)
        OR (EXISTS (
            SELECT 1 FROM public.chain_runtime_identities AS runtime
             WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
        AND EXISTS (
            SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
             WHERE meta.blockchain_id = payment.blockchain_id
               AND lower(own.address) = lower(payment.sender_address))))
        OR (payment.sender_address IS NULL AND EXISTS (
            SELECT 1 FROM spent_event AS spent_event
             CROSS JOIN LATERAL (
                   SELECT spent.address, spent.amount, spent.blockchain_id FROM public.chain_effects AS spent
                    WHERE spent.event_id = spent_event.id
                   OFFSET 0) AS spent
             WHERE spent_event.chain_transaction_id = payment.id
               AND spent.blockchain_id = spent_event.blockchain_id AND spent.amount < 0
               AND (EXISTS (
            SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
             WHERE meta.blockchain_id = payment.blockchain_id
               AND own.address = spent.address)
        OR (EXISTS (
            SELECT 1 FROM public.chain_runtime_identities AS runtime
             WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
        AND EXISTS (
            SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
             WHERE meta.blockchain_id = payment.blockchain_id
               AND lower(own.address) = lower(spent.address))))))
        OR EXISTS (
            SELECT 1 FROM (
                   SELECT spent.address FROM spent_event AS spent_event
                    CROSS JOIN LATERAL (
                          SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
                            FROM public.chain_effects AS spent
                           WHERE spent.event_id = spent_event.id
                          OFFSET 0) AS spent
                    WHERE spent_event.chain_transaction_id = payment.id
                      AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = moved.chain_asset_id
                      AND spent_event.status <> 'orphaned'
                    GROUP BY spent.address
                   HAVING sum(spent.amount) < 0) AS spender
             WHERE (EXISTS (
            SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
             WHERE meta.blockchain_id = payment.blockchain_id
               AND own.address = spender.address)
        OR (EXISTS (
            SELECT 1 FROM public.chain_runtime_identities AS runtime
             WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
        AND EXISTS (
            SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
             WHERE meta.blockchain_id = payment.blockchain_id
               AND lower(own.address) = lower(spender.address))))))) AS own
      FROM (SELECT DISTINCT wanted.id FROM unnest(ARRAY(SELECT payment.id FROM public.chain_transactions AS payment WHERE payment.state IN ('detected', 'confirming'))::uuid[]) AS wanted (id)) AS wanted
     CROSS JOIN LATERAL (
           SELECT payment.id, payment.blockchain_id, payment.state, payment.sender_address
             FROM public.chain_transactions AS payment WHERE payment.id = wanted.id
           OFFSET 0) AS payment
     CROSS JOIN LATERAL unnest(ARRAY(
           SELECT DISTINCT effect.chain_asset_id
             FROM public.chain_events AS event
            CROSS JOIN LATERAL (
                  SELECT effect.chain_asset_id FROM public.chain_effects AS effect WHERE effect.event_id = event.id
                  OFFSET 0) AS effect
            WHERE event.chain_transaction_id = payment.id)) AS moved (chain_asset_id)
     WHERE payment.state IN ('detected', 'confirming') AND NOT EXISTS (
           SELECT 1 FROM public.pending_own_spend_verdicts AS kept WHERE kept.chain_transaction_id = payment.id
           OFFSET 0)
)
INSERT INTO public.pending_own_spend_verdicts (chain_transaction_id, verdicts)
SELECT chain_transaction_id, jsonb_object_agg(chain_asset_id::text, own) FROM judged GROUP BY chain_transaction_id
ON CONFLICT (chain_transaction_id) DO NOTHING;
COMMIT;
```

## Rare cases {#rare-cases}

**One failure at each start on Tron.** On a node without `storage.balance.history.lookup`, the first cycle of
`canonical-tron-treasury-custody-<network>` after a start fails, naming `tron_trx_custody_fallback`. The lane works from
then on. Nothing to do.

**Tron custody runs that fail while a small plan catches up.** `read the Tron solidified head` in `last_error`: the
scanner is spending the plan's credits. It passes by itself ([Small plans](../connect/tron.md#small-plans)).
