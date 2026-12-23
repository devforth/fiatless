---
title: "Lanes"
---

# Lanes

The background lanes: one that stopped, fails every cycle, never finishes a run or does no work.

## LaneHeartbeatMissing {#laneheartbeatmissing}

The recurring job stopped recording outcomes entirely — not failing, silent.
`/readyz` on that replica is already returning `degraded`, so an orchestrator
should have pulled it from rotation; this alert fires when the whole deployment
is in that state.

1. Is the process alive? A dead process leaves the row in `running`, which is
   [LaneRunWedged](#lanerunwedged).
2. Is the lane's row absent altogether? Then it never completed a cycle since
   the last deploy — [LaneNeverSucceeded](#laneneversucceeded).
3. Check for heartbeat write failures in the log: `task heartbeat not
   recorded`. A heartbeat that cannot be written makes a healthy lane look
   dead; the lane keeps working.
4. A task a release stopped scheduling does not page: the scrape reports only
   the tasks the answering process schedules, as `/readyz` does. Its
   `task_health` row stays behind unread, and its series disappears once no
   replica of the old release runs.

## LaneFailingEveryCycle {#lanefailingeverycycle}

The lane runs on schedule and fails every time. It heart-beats perfectly, so
freshness alone reports it healthy — the consecutive-failure count is the only
signal.

`task_health.last_error` carries the reason. Almost always a provider, node or
credential fault rather than a backlog. Fix the dependency; the count resets to
zero after two clean cycles in a row and the alert clears itself. A Tron live
lane failing with `tron_contract_unreadable` is no dependency fault: follow
[A Tron contract the scanner cannot read](../incidents/halted-scanner.md#a-tron-contract-the-scanner-cannot-read). A Solana live lane failing
with `solana_transaction_unreadable` may be one, a node that mangles its
answers: follow [A Solana transaction the scanner cannot
read](../incidents/halted-scanner.md#a-solana-transaction-the-scanner-cannot-read). A live
lane whose `task_health.last_error` begins `task panic:` met a node answer its
decoder does not survive; it fails that lane's runs alone, never the process.
Point the network's node setting at another node and recreate the `api`; if a
healthy node answers the same, report it with the `task panic recovered` log
line, which carries the stack. An EVM
live lane whose `task_health.last_error` begins `the trace of the next block`
asks for that trace again only after a pause once it failed twice in a row,
and the runs between record a heartbeat, so its count grows once per try:
follow
[A block its node cannot trace](../connect/evm-nodes.md#untraceable-block).
An EVM withdrawal-recovery lane failing with `invalid durable EVM
prepared-attempt evidence: withdrawal <id>` holds a payout whose signed attempt,
nonce and holds contradict each other: it changes none of them and passes over
that payout, so every other payout still recovers. However many there are, a
cycle passes over a bounded number and the next resumes after the last of them,
so each is named again within a few cycles. Keep that payout for an engineer.

The count is the same with any number of replicas. A scanner's live lane runs
on every replica, and the run that finds another replica holding the stream's
lease records a heartbeat, not a clean cycle (see [Before anything else](index.md#before-anything-else)),
so a node that fails whichever replica holds the lease still adds one failure
per held cycle.

**`the node answered for a position further past the scanner than its reader
allows`.** A balance check (`deposit-reconciliation-…`) or a treasury reading
(`canonical-…-treasury-custody-…`) refused an answer: the node, or on Bitcoin
the Esplora index, named a block more than a day past the last one the scanner
read, on XRPL more than 20 ledgers. If the scanner is that far behind
([ScannerBehindHead](scanners.md#scannerbehindhead)), the readings pass again
as it catches up. If it is not, the node names blocks the chain does not have:
point the network at another one. Nothing it said was kept.

**Every node call times out while the node answers from elsewhere.** Several
lanes fail together on timeouts (EVM `ethereum restricted RPC request failed`,
Tron `DeadlineExceeded` or `keepalive ping failed`, rates `rate provider:
unavailable`), while the same URL answers at once from the host. The
connections the api already holds went silent under it: a VPN or route change
on the host, or a NAT or a provider's load balancer that dropped its state.
This heals by itself. An HTTP/2 connection (most HTTPS providers speak it) is
pinged once it has heard nothing for 15 s, in a call or idle, and a Tron gRPC
connection once a call has heard nothing for 15 s; either is closed when the
ping goes 10 s unanswered, so at most 25 s after the last answer the next call
opens a fresh connection. A Tron node that holds a call open and silent for
half a minute or more answers those pings with a GOAWAY (`too_many_pings`:
java-tron takes one ping in 5 minutes); that call fails, and the next one opens
a fresh connection that pings every 15 s again, so the 25 s bound still holds.
If that fresh connection cannot be made either, gRPC retries it on its own
backoff, which grows to 2 minutes, and Tron calls fail at once with
`Unavailable` meanwhile: Tron can take up to two and a half minutes to pass
again after the path or its node is back.
An HTTP/1.1 connection, plain or over TLS, is closed by the call that timed out,
so it costs that call's own timeout. The lanes pass again on their next cycle.
At startup each read a network makes of its node while it composes waits at
most 30 s (Bitcoin's read of its node's capabilities up to 2 minutes): a node
that stops answering delays startup by about that much for each read it holds,
then its network is left out and composed again in the background (see
[A network left out](../install/deploy.md#a-network-left-out)). A
network provisioned before reads last, on every chain but Bitcoin, the block
its scanner stopped at: a node that stops answering only there is composed
after its 30 s, not left out, and its lanes then fail every cycle until it
answers ([LaneFailingEveryCycle](#lanefailingeverycycle), and [ScannerStreamStalled](scanners.md#scannerstreamstalled) if it stays
silent). If calls still time out a minute after the change, fresh
connections fail too: compare a request to an HTTP node from inside the api
container with one from the host:

```
docker run --rm --network container:<api container> --entrypoint wget <image> -q -T 10 -O /dev/null <scheme>://<node host>[:<port>]/
```

It runs in a new container on the api's network, without its settings: an
exec in the api's container would hold every seed where the api's uid reads it
([What it guarantees](../install/deploy.md#guarantees)). Name the node by its
scheme, host and port alone: its path or query often carries the provider's
key, and every account on the host reads a command line, a container's too.
No output, or an HTTP error such as `server returned error: HTTP/1.1 405`,
shows the path works; `download timed out` after 10 s shows it does not. Only
the container failing: recreate it (`up -d --force-recreate api`, as
[Applying a change](../install/configuration.md#apply-a-change) shows). Both failing: fix the host's network; no restart helps. A BSC stream the
stall left past its node's state window (about 56 s on the testnet data seed)
waits on `evm_node_state_unavailable`: see [ScannerBehindHead](scanners.md#scannerbehindhead).

One failure per start is expected and is not a lane doing no work. On a Tron
node without balance history (java-tron without
`storage.balance.history.lookup = true`; see [Tron](../connect/tron.md#node-requirements)),
after each start the first cycle of `canonical-tron-treasury-custody-<network>`
that has to fall back fails with a `last_error` naming
`tron_trx_custody_fallback`. Its count sits at 1 until two clean cycles clear
it, below this alert's threshold, and `last_error` keeps the text until another
failure replaces it. TRX custody is still recorded, from the node's solidified
account, but on the ±100-block lag bound TRC-20 tokens use: a reading is kept only if the treasury
did not move within 100 blocks of its reads, which assumes the node answers
within 100 blocks of its solidified head. Runs of the same lane that fail while
a free plan catches up are
[below](#tron-custody-runs-while-a-free-plan-catches-up).

A `-sweep-withdrawal-` lane is the sweep instance of its family's payout
lane: what this section says of the `-withdrawal-` lanes holds for it, for
sweeps and gas top-ups. A `-sweep-planner` lane names its cause in
`task_health.last_error`, almost always the node; a pass its 5-minute deadline
cuts resumes at the next tick.

A `-withdrawal-settlement` lane, a `-sweep-withdrawal-settlement` one
included, whose `last_error` starts `settlement refused` has a payout, sweep or
gas top-up whose settlement was refused. The refusal is recorded and that item goes behind every other
candidate, so the rest of the network's payouts and sweeps keep settling. The
refused item keeps its holds and is retried whenever nothing else is ready, and
each retry fails the cycle, which is what keeps this alert up. A refusal is not back-pressure: the chain's evidence and the held
amounts disagree (a sender that is not ours, or a fee past its hold that no
wallet of ours paid), which is a defect to fix, not to wait out. A fee past its
hold is not refused on its own, on any chain: the withdrawal settles at the
fee the chain charged, beside a `fee_hold_overrun` treasury incident at the
wallet that paid. A Solana token payout that may open the destination's token
account holds the whole rent-exempt minimum, since the recipient can empty a
funded address again first, and its rent is not refused either: it posts what
the transaction paid, none where the account was already open (the hold
released as `rent_not_charged`), part where SOL sent to the account's address
covered the rest (the hold consumed as `rent_partially_charged`, the rest of it
released), and more than the hold where the cluster's rent rose after signing,
or a node under-reported it (beside a `rent_hold_overrun` treasury incident at
the treasury). Once the fix is
deployed, the next retry settles the item; nothing is released by hand. A payout refused five times in a row is no
longer retried: it is set aside ([LaneItemSetAside](payouts.md#laneitemsetaside)), this alert clears, and after
the fix you press **Retry** for it; a ruling below returns it by itself.

A payout settles on its transfer, on every chain: the canonical chain must show
the treasury debited and the destination credited its amount, in its asset. On
Bitcoin that is an output of the amount to the destination. On XRPL the
currency's issuer holds no line, so when the treasury or the destination issues
it, the other side's line is the whole transfer. A success that moved none of
the payout's asset (a TRC-20 or ERC-20 returning false) settles as
`protocol_execution_failed`: the principal is released, the fee posted and
`payout.failed` sent. A token that skims in transit (the treasury debited
the amount, the destination credited less) settles as delivered at what the
treasury paid, beside a `transfer_shortfall` treasury incident at the treasury
naming what the destination lacks. Anything else, such as the treasury paying
and nobody or someone else being credited, is refused (`<Family> principal
settlement requires exact canonical paired transfer effects`) until you rule on
it. Read the transaction on an explorer first, then:

```
fiatless settle-payout -withdrawal <id> -as delivered|failed -operator <name> -reason "<what the chain shows>"
```

The payout's lane settles it as ruled on its next cycle. Delivered posts the
principal and the fee. Failed releases the principal, posts the fee and sends
`payout.failed`. The database takes a ruling only for a refused payout's own
confirmed transaction whose transfer is short or unclear, or for a failed
payout's own transaction its open reorg case brought back (see
[OutboundReorgCasesOpen](payouts.md#outboundreorgcasesopen)), records it beside its audit event, and keeps it.
A shortfall the treasury has no `wallets` row to name
(`a payout's shortfall has no treasury wallet to name it at`) also settles on a
delivered ruling. A ruling on a payout that was set aside also ends its
set-aside case, so its lane settles it on the next cycle with no **Retry**.
Find the items:

```sql
SELECT id, blockchain_id, kind, status, last_error_at FROM withdrawals
 WHERE last_error = 'settlement_refused' AND status IN ('broadcast', 'confirming');
```

A `bitcoin-utxo-ingest-<network>` lane whose `last_error` starts `bitcoin UTXO
ingestion run was cut by its deadline`: see the next section.

### A Bitcoin UTXO ingestion run cut by its deadline

`bitcoin-utxo-ingest-<network>` fails and its `task_health.last_error` starts
`bitcoin UTXO ingestion run was cut by its deadline before it committed,
positions <A> to <B>`. This lane turns the network's confirmed transactions
into the coins payouts and consolidations spend, and marks spent the coins
they spend. A run is one database transaction with 60 s. A run cut there wrote
nothing, and the next one takes the same window again: nothing is skipped or
written twice. Until a run commits, later blocks wait: their change
and consolidated coins cannot be spent yet, and payouts whose coins they spent
do not settle.

A run takes at most 100 blocks, and stops before the block that would take it
past 20,000 inputs and outputs; a block holding more is taken alone. So a
window an outsider fills with dust to addresses we track commits over several
runs. On a test database a run of a block paying 26,000 outputs to a tracked
address, on a gateway with 30,000 deposit addresses, wrote in about 2 s. A run
that still runs out is waiting for the database:

1. `before it chose its window` instead of positions: the run waited for the
   lane's cursor and no run has committed for 5 minutes, so something other
   than a run of ours holds it (step 2). A run that waits while another
   replica's run holds the cursor and the lane moves records a heartbeat, not
   a failure.
2. Look for a transaction holding rows the run needs (an open `psql` session,
   a migration, a stuck job). A payout holds its coins for up to 20 s while
   the node checks it; a run waits that out.

   ```sql
   SELECT pid, state, wait_event_type, wait_event, now() - xact_start AS open_for,
          left(query, 120) AS query
     FROM pg_stat_activity
    WHERE datname = current_database() AND xact_start < now() - interval '10 seconds'
    ORDER BY xact_start;
   ```

   End the one that should not be there with `SELECT pg_cancel_backend(<pid>)`,
   then `pg_terminate_backend(<pid>)` if it stays.
3. Otherwise the database is overloaded (CPU or I/O); relieve it. The lane
   resumes by itself at its next run once one fits.

Do not move `bitcoin_utxo_ingestion_cursors` by hand: the coins of the blocks
skipped would never exist and their spends never apply. If none of this applies
and the error persists, keep the positions from the error for the engineers: no
setting raises the run's time or lowers its bound.

### A custody evaluation run cut by its deadline

`canonical-<family>-custody-evaluation-<network>` fails and its
`task_health.last_error` ends `context deadline exceeded`. This lane compares
each treasury reading of the network with what the ledger counts at the
reading's block, for Home's treasury figures. It runs every 30 s with 30 s for
the run, apart from the confirmation lane, so a slow evaluation never cuts a
confirmation run. It is optional: it never takes a replica out of `/readyz`,
and its failures still reach `task_health` and [LaneFailingEveryCycle](#lanefailingeverycycle).

While its runs are cut, Home shows the asset's treasury as still being
evaluated. No money waits on it: confirmations, payouts and sweeps never read
it, and **Count** on Home evaluates its reading itself before it credits
anything. The run does not read the treasury's history. What the ledger counts
for each treasury is kept in `treasury_posted_balances`, and what each address
holds on chain in `chain_address_balances` (Bitcoin's recorded reading and the
treasury page's deposits read it). The statements that post and that write
effects and events keep both. The payouts and consolidations that can still
leave a reading unsettled are kept in `unsettled_payout_landings` (a payout's
transaction that landed while the payout has no settlement posting) and
`unlinked_sweep_landings` (a consolidation's that landed with no link, or a
sweep's or gas top-up's with no `sweep` role yet); the statements that write
transactions, intents, postings, links and roles keep them. A
run reads only those and what moved above the reading's block. A run that runs
out is waiting for the database:

1. Look for a transaction holding rows the run needs (the query in the section
   above) and end the one that should not be there.
2. A reading far behind the chain makes the run read every block since it:
   check that the network's custody reader runs ([LaneFailingEveryCycle](#lanefailingeverycycle)).
3. Otherwise the database is overloaded; relieve it. The lane passes again at
   its next run that fits.

If it still runs out, keep the error for the engineers and count the treasury
with **Count** on Home, which needs nothing from this lane. No setting raises
the run's time.

Home's figure, a Count and the treasury page are only as right as those totals.
These checks list every total that differs from the history it sums, and list
none unless something wrote past the schema's triggers (a table whose triggers
were disabled, or a restore of only some tables):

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

```sql
-- Payout landings the kept list holds otherwise than their history
WITH history AS (
    SELECT intent.id, intent.withdrawal_id, landed.blockchain_id, landed.id AS chain_transaction_id
      FROM public.signed_transaction_intents AS intent
      JOIN public.withdrawals AS payout ON payout.id = intent.withdrawal_id AND payout.kind = 'payout'
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
     WHERE NOT EXISTS (
           SELECT 1 FROM public.ledger_postings AS settled
            WHERE settled.withdrawal_id = intent.withdrawal_id AND settled.source_type = 'withdrawal_settlement')
)
SELECT history.id AS history_intent, kept.signed_transaction_intent_id AS kept_intent,
       COALESCE(history.withdrawal_id, kept.withdrawal_id) AS withdrawal_id
  FROM history FULL JOIN public.unsettled_payout_landings AS kept ON kept.signed_transaction_intent_id = history.id
 WHERE (history.id, history.withdrawal_id, history.blockchain_id, history.chain_transaction_id)
       IS DISTINCT FROM (kept.signed_transaction_intent_id, kept.withdrawal_id, kept.blockchain_id,
                         kept.chain_transaction_id);
```

```sql
-- Consolidation landings the kept list holds otherwise than their history
WITH history AS (
    SELECT landed.id, landed.blockchain_id
      FROM public.bitcoin_sweep_intents AS intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.txid
     WHERE NOT EXISTS (SELECT 1 FROM public.bitcoin_sweep_transaction_links AS link
                        WHERE link.chain_transaction_id = landed.id)
    UNION
    SELECT landed.id, landed.blockchain_id
      FROM public.signed_transaction_intents AS intent
      JOIN public.withdrawals AS moved ON moved.id = intent.withdrawal_id AND moved.kind <> 'payout'
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
     WHERE NOT EXISTS (SELECT 1 FROM public.ledger_chain_transaction_roles AS visible
                        WHERE visible.chain_transaction_id = landed.id AND visible.role = 'sweep')
)
SELECT history.id AS history_transaction, kept.chain_transaction_id AS kept_transaction
  FROM history FULL JOIN public.unlinked_sweep_landings AS kept ON kept.chain_transaction_id = history.id
 WHERE (history.id, history.blockchain_id) IS DISTINCT FROM (kept.chain_transaction_id, kept.blockchain_id);
```

The console's Payments and Transactions read each wallet's movements from
`wallet_movements`, kept by the statements that write effects, events and
wallets. This check lists every movement whose kept row differs from its
effects:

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

The Wallets list sorts by each wallet's last activity, kept in
`wallet_activity` by the statements that write movements and revert
transactions. A stale date there moves no money and no payout gate reads it.
This check lists every wallet whose kept date differs from its movements, or
whose row names another network than the wallet's:

```sql
-- Wallets whose kept last activity is not their movements'
SELECT COALESCE(summed.wallet_id, kept.wallet_id) AS wallet_id, kept.last_activity_at AS kept,
       summed.last_activity_at AS movements
  FROM (SELECT movement.wallet_id,
               max(movement.event_time) FILTER (WHERE chain_tx.state <> 'reverted') AS last_activity_at
          FROM public.wallet_movements AS movement
          JOIN public.chain_transactions AS chain_tx ON chain_tx.id = movement.chain_transaction_id
         GROUP BY 1) AS summed
  FULL JOIN (SELECT kept.wallet_id, kept.blockchain_id, kept.last_activity_at, meta.blockchain_id AS network
               FROM public.wallet_activity AS kept
               JOIN public.wallets AS ours ON ours.id = kept.wallet_id
               JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id) AS kept
    ON kept.wallet_id = summed.wallet_id
 WHERE summed.last_activity_at IS DISTINCT FROM kept.last_activity_at OR kept.blockchain_id <> kept.network;
```

A row is a defect: save the output and report it. Then rebuild the totals from
the history as the schema owner (the role migrations run as). It holds every
effect, event and posting write until it commits, about as long as summing the
whole history takes (nothing else writes a total):

```sql
BEGIN;
LOCK TABLE public.chain_events, public.chain_effects, public.ledger_postings,
           public.deposit_gap_incidents, public.chain_signer_bindings, public.chain_runtime_identities
    IN SHARE ROW EXCLUSIVE MODE;
ALTER TABLE public.chain_address_balances DISABLE TRIGGER chain_address_balances_follow_effects;
ALTER TABLE public.treasury_posted_balances DISABLE TRIGGER treasury_posted_balances_follow_postings;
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
ALTER TABLE public.treasury_posted_balances ENABLE TRIGGER treasury_posted_balances_follow_postings;
ALTER TABLE public.chain_address_balances ENABLE TRIGGER chain_address_balances_follow_effects;
COMMIT;
```

A row from the landing, movement or last activity checks is rebuilt the same
way, as the schema owner. It holds every transaction, intent, posting, link, effect, event
and wallet write until it commits, again about as long as summing the history
takes:

```sql
BEGIN;
LOCK TABLE public.bitcoin_sweep_intents, public.bitcoin_sweep_transaction_links, public.chain_transactions,
           public.chain_events,
           public.chain_effects, public.ledger_postings, public.signed_transaction_intents,
           public.ledger_chain_transaction_roles, public.wallet_meta, public.chain_runtime_identities,
           public.wallets
    IN SHARE ROW EXCLUSIVE MODE;
ALTER TABLE public.unsettled_payout_landings DISABLE TRIGGER unsettled_payout_landings_follow_landings;
ALTER TABLE public.unlinked_sweep_landings DISABLE TRIGGER unlinked_sweep_landings_follow_landings;
ALTER TABLE public.wallet_movements DISABLE TRIGGER wallet_movements_follow_effects;
ALTER TABLE public.wallet_movements DISABLE TRIGGER wallet_movements_recount_wallet_activity;
ALTER TABLE public.wallet_movements DISABLE TRIGGER wallet_movements_recount_changed_wallet_activity;
ALTER TABLE public.wallet_movements DISABLE TRIGGER wallet_movements_recount_deleted_wallet_activity;
ALTER TABLE public.wallet_activity DISABLE TRIGGER wallet_activity_follow_movements;
DELETE FROM public.unsettled_payout_landings;
DELETE FROM public.unlinked_sweep_landings;
SELECT public.refresh_landings(ARRAY(
    SELECT landed.id
      FROM public.signed_transaction_intents AS intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
    UNION
    SELECT landed.id
      FROM public.bitcoin_sweep_intents AS intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.txid));
DELETE FROM public.wallet_movements;
SELECT public.recount_wallet_movements_of_wallets(ARRAY(SELECT id FROM public.wallets));
DELETE FROM public.wallet_activity;
INSERT INTO public.wallet_activity (wallet_id, blockchain_id, last_activity_at)
SELECT ours.id, meta.blockchain_id,
       (SELECT movement.event_time FROM public.wallet_movements AS movement
         WHERE movement.wallet_id = ours.id AND movement.event_time IS NOT NULL
           AND EXISTS (SELECT 1 FROM public.chain_transactions AS chain_tx
                        WHERE chain_tx.id = movement.chain_transaction_id AND chain_tx.state <> 'reverted')
         ORDER BY movement.event_time DESC LIMIT 1)
  FROM public.wallets AS ours JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id
 WHERE EXISTS (SELECT 1 FROM public.wallet_movements AS moved WHERE moved.wallet_id = ours.id);
ALTER TABLE public.wallet_activity ENABLE TRIGGER wallet_activity_follow_movements;
ALTER TABLE public.wallet_movements ENABLE TRIGGER wallet_movements_recount_deleted_wallet_activity;
ALTER TABLE public.wallet_movements ENABLE TRIGGER wallet_movements_recount_changed_wallet_activity;
ALTER TABLE public.wallet_movements ENABLE TRIGGER wallet_movements_recount_wallet_activity;
ALTER TABLE public.wallet_movements ENABLE TRIGGER wallet_movements_follow_effects;
ALTER TABLE public.unlinked_sweep_landings ENABLE TRIGGER unlinked_sweep_landings_follow_landings;
ALTER TABLE public.unsettled_payout_landings ENABLE TRIGGER unsettled_payout_landings_follow_landings;
COMMIT;
```

The checks then list none, and the next evaluation settles on the totals.

The console's Payments read a pending payment's own-spend verdicts (whether one of our wallets sent it) from
`pending_own_spend_verdicts`, kept by the batch that writes the transaction and dropped by the statements that
change its effects, events, sender or state, or a wallet at an address it names. A payment with no kept row is
judged from its effects, which is slower and as right. This check lists every kept row that differs from what its
transaction gives now, or whose transaction is no longer pending:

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

A wallet created at an address a payment names, while a batch writes that payment for the first time or again after
a rewind, can leave one such row until the payment confirms. Any other row is a defect: save the output and report
it. Deleting kept rows is always safe (`DELETE FROM public.pending_own_spend_verdicts`): the console judges those
payments from their effects. To keep them again, as the schema owner; it holds every pending transaction's row until
it commits:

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

### Tron custody runs that fail while a free plan catches up {#tron-custody-runs-while-a-free-plan-catches-up}

On a Tron plan read cheaply, while the scanner catches up, `canonical-tron-treasury-custody-<network>` can fail runs
with `read the Tron solidified head` or `the run ended before the Tron treasury's balances were read`: the head read
that closes its run waits for credits the scanner is spending. Such a run keeps nothing that minute, and custody
converges by itself. Three failed runs in a row can raise this alert during a long catch-up, while
[ScannerBehindHead](scanners.md#scannerbehindhead) already says the plan is too small. Nothing to do here: the cure
is a plan that serves block infos ([Small plans](../connect/tron.md#small-plans)).

## LaneRunWedged {#lanerunwedged}

A cycle has been open far past its own timeout. Either the process that claimed
it died without closing the row, or the work itself is blocked.

`runner_id` names the process that opened it. If that process is gone, the row
is stale evidence — it is cleared by the next successful cycle on any replica.
If the process is alive, take a goroutine dump before restarting it: a lane
blocked on a node call that never times out will do this again.

## LaneNeverSucceeded {#laneneversucceeded}

`fiatless_task_last_success_age_seconds` reports `-1` for a lane that has never
completed a cycle. "Just succeeded" and "never succeeded" must not share a
value, which is why it is not zero.

After a deploy this is a broken release, not a backlog: the lane is running and
has never once finished. Roll back or fix forward; do not wait it out.

## LaneMakingNoProgress {#lanemakingnoprogress}

A lane has owed work on a network for two hours and finished none of it, while
its heartbeat may look perfect. `fiatless_lane_stalled_seconds{lane,
network_id}` counts from the later of two moments: when the lane's oldest owed
item there was created, and when it last finished one. A lane that owes nothing
has no series, and any finish restarts the clock: one item stuck behind a lane
that keeps finishing others pages elsewhere ([PayoutNotOnChain](payouts.md#payoutnotonchain),
[DepositsNotSwept](sweeps.md#depositsnotswept), the reconciliation alerts).

| Lane | Owes | Finishes | Look at |
| --- | --- | --- | --- |
| `payouts` | payouts queued, signing, broadcast or confirming | one confirmed, failed or cancelled | [WithdrawalsNotLeavingTheQueue](payouts.md#withdrawalsnotleavingthequeue), [PayoutNotOnChain](payouts.md#payoutnotonchain) |
| `confirmations` | transactions in a block, detected or confirming | one confirmed | [ScannerBehindHead](scanners.md#scannerbehindhead), [ScannerHalted](scanners.md#scannerhalted), the network's confirmation lane in `task_health` |
| `sweeps` | sweeps and gas top-ups queued, signing, broadcast or confirming | one confirmed or failed | [DepositsNotSwept](sweeps.md#depositsnotswept), [SweepNotOnChain](sweeps.md#sweepnotonchain), the payout case alerts |
| `history` | history jobs pending | one completed | [WalletHistoryNeverCompletes](history.md#wallethistorynevercompletes) (a pending job waiting to retry names why in its own `last_error`; a wait fails no task), [HistoryBackfillJobsDead](history.md#historybackfilljobsdead), a node fault in `task_health.last_error` |

The lane resumes by itself once its cause is fixed, and the alert clears at its
next finish. Bitcoin consolidation runs are not counted here; they page as
[BitcoinConsolidationStalled](sweeps.md#bitcoinconsolidationstalled).
