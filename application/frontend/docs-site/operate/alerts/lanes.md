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

Read its transaction on an explorer, then answer on the payout's page, in **Details**. The lane settles it at its next
cycle.

- **It paid.** Press **This transaction paid it** with the payout's own hash: the amount and the fee are booked.
- **It did not.** Press **It was not paid**: the amount goes back, the fee is booked and the merchant gets
  `payout.failed`.

A sweep or a gas top-up has no page: press **It was not paid** beside it on Home once it is set aside. The ledger follows
the chain either way.

If the page says that the payout's own transaction ends it by itself, yet it stays refused, that is a defect: report it.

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

What the ledger counts for each treasury, `treasury_posted` of `ledger_account_balances`. The last column counts the
postings whose `at_treasury` is wrong: the rebuild cannot correct those, so such a row stays listed after it.

```sql
-- Treasuries whose kept count is not the sum of their postings
WITH RECURSIVE judged AS (
    SELECT root.id, root.ledger_account_id, root.direction, root.amount, root.at_treasury,
           NOT EXISTS (SELECT 1 FROM public.deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
           AND (root.source_type <> 'chain_effect' OR bound.blockchain_id IS NOT NULL) AS ours
      FROM public.ledger_postings AS root
      LEFT JOIN public.chain_effects AS effect ON effect.id = root.chain_effect_id
      LEFT JOIN (public.chain_signer_bindings AS bound
                 JOIN public.chain_runtime_identities AS runtime USING (blockchain_id))
        ON bound.blockchain_id = effect.blockchain_id
       AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(bound.main_address)
                                 ELSE bound.main_address END
     WHERE root.reverses_posting_id IS NULL
    UNION ALL
    SELECT reversal.id, reversal.ledger_account_id, reversal.direction, reversal.amount, reversal.at_treasury, judged.ours
      FROM judged JOIN public.ledger_postings AS reversal ON reversal.reverses_posting_id = judged.id
), summed AS (
    SELECT ledger_account_id, count(*) FILTER (WHERE at_treasury <> ours) AS wrong_marks,
           sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END) FILTER (WHERE ours) AS posted
      FROM judged GROUP BY 1
)
SELECT account.blockchain_id, account.chain_asset_id, balance.treasury_posted AS kept, summed.posted AS postings,
       summed.wrong_marks
  FROM public.ledger_accounts AS account
  LEFT JOIN public.ledger_account_balances AS balance ON balance.ledger_account_id = account.id
  LEFT JOIN summed ON summed.ledger_account_id = account.id
 WHERE COALESCE(balance.treasury_posted, 0) <> COALESCE(summed.posted, 0) OR summed.wrong_marks > 0;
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
LOCK TABLE public.chain_events, public.chain_effects, public.ledger_postings IN SHARE ROW EXCLUSIVE MODE;
UPDATE public.chain_address_balances SET confirmed_amount = 0 WHERE confirmed_amount <> 0;
INSERT INTO public.chain_address_balances AS balance (blockchain_id, chain_asset_id, address, confirmed_amount)
SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, sum(effect.amount)
  FROM public.chain_effects AS effect
  JOIN public.chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
 WHERE effect.kind IN ('balance_delta', 'fee') AND event.status = 'canonical'
   AND event.finality IN ('confirmed', 'finalized') AND event.block_position IS NOT NULL
 GROUP BY 1, 2, 3
    ON CONFLICT (blockchain_id, chain_asset_id, address) DO UPDATE SET confirmed_amount = EXCLUDED.confirmed_amount;
UPDATE public.ledger_account_balances AS balance
   SET treasury_posted = COALESCE((
           SELECT sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END)
             FROM public.ledger_postings AS posting
            WHERE posting.ledger_account_id = balance.ledger_account_id AND posting.at_treasury), 0);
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

## Rare cases {#rare-cases}

**One failure at each start on Tron.** On a node without `storage.balance.history.lookup`, the first cycle of
`canonical-tron-treasury-custody-<network>` after a start fails, naming `tron_trx_custody_fallback`. The lane works from
then on. Nothing to do.

**Tron custody runs that fail while a small plan catches up.** `read the Tron solidified head` in `last_error`: the
scanner is spending the plan's credits. It passes by itself ([Small plans](../connect/tron.md#small-plans)).
