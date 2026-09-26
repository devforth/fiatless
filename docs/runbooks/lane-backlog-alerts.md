# Runbook — money-lane backlogs and stalls

Each alert in `lane-backlog-alerts.yml` carries a `runbook` annotation. Most
point at a section here; `ScannerHalted` is the exception and points at
`halted-chain-recovery.md` instead. Follow the annotation on the alert you got
rather than assuming the section is in this file. The rules file is
**reference configuration**: this repository defines the metrics, the
thresholds and the procedures, and does not deploy or claim any monitoring
platform.

## Before anything else

Two checks answer most of these, and both are read-only.

**1. Ask the process what it thinks.**

```
GET /readyz
```

Unauthenticated, `200` when the replica is serving. It returns JSON with one
entry per check (`database`, `schema`, `chains`, `tasks`, `money_lanes`) and a
status of `ready`, `starting` or `degraded`. Both un-ready answers are `503`,
and the body names the check that decided.

* `starting` — a lane has not completed its first cycle yet. Nothing is wrong;
  this is a rollout. Do not page.
* `degraded` — a lane stopped, is failing every cycle, is wedged inside a run,
  the schema is behind, or a configured chain or network was left out at
  startup. Someone is paged.

A failed `chains` check names each chain or network left out and why: its own
configuration, node, signer binding or provisioning failed, so nothing watches
it and it hands out no address. The rest of the process keeps running and
nothing restarts it, since a restart policy acts on exit, not on health. Fix
the cause and restart; until then the replica stays `degraded`, and an
orchestrator that routes on readiness keeps it out of rotation.

The endpoint is unauthenticated, so every other check carries only facts the
process composed itself — check names, counts, lane names — and never echoes a
database or provider error string, because those contain the node endpoint and
a node endpoint usually contains an API key. `chains` is the exception: it
prints each refusal as recorded, and a refusal from a node that could not be
reached can include that node's URL. The reason for a lane failure is in
`task_health.last_error` (query below) and in the process log.

**2. Ask the database what the lanes did.**

```sql
SELECT task_name, state, consecutive_failures,
       clock_timestamp() - updated_at        AS since_heartbeat,
       clock_timestamp() - last_success_at   AS since_success,
       runner_id, left(last_error, 200)      AS last_error
  FROM task_health
 ORDER BY updated_at;
```

This survives restarts, so it also answers "was this lane healthy before the
crash?". Rows exist for recurring lanes only — one-shot per-wallet backfills
are tracked in `history_backfill_jobs`.

`runner_id` is attribution, not ownership: the row is keyed by task name and
shared by every replica, because the question that matters is "is anything
advancing this lane".

## Dashboard

Panel definitions, not a dashboard file. Every panel is one query against the
scrape, so any tool that reads the exposition format can build it; nothing here
assumes a particular product. `internal/server/alerts_test.go` checks that every
metric named on this page is one this build actually exports.

| Panel | Query | Reads as |
| --- | --- | --- |
| Lane heartbeat | `max by (task) (fiatless_task_heartbeat_age_seconds)` | Flat lines are healthy lanes; a climbing line is a lane going silent. |
| Lane failures | `max by (task) (fiatless_task_consecutive_failures)` | Anything above zero is a lane doing no work while heart-beating, except the Tron custody fallback's one failure per start (see **LaneFailingEveryCycle**). |
| Lane run time | `max by (task) (fiatless_task_running_seconds)` | A sawtooth is normal; a ramp that never resets is a wedged run. |
| Scanner freshness | `max by (network_id, stream) (fiatless_chain_sync_checkpoint_age_seconds)` | Per-network ingestion lag. |
| Scanner progress | `max by (network_id, stream) (fiatless_chain_sync_checkpoint_position)` | Should rise monotonically; flat means stalled. |
| Halted scanners | `fiatless_chain_sync_checkpoints_halted` | Any non-zero value is human work. |
| Wallet history | `sum by (status) (fiatless_wallet_history_sync)` | Anything outside `completed` never consolidates. |
| History jobs | `sum by (status) (fiatless_history_backfill_jobs)` | Per-wallet download backlog. |
| Withdrawals | `sum by (status) (fiatless_withdrawals)` | Outbound funnel; watch `queued`. |
| Consolidation (EVM) | `sum by (status) (fiatless_evm_sweep_sessions)` and `sum by (status) (fiatless_evm_sweep_items)` | Treasury funding, planning then per-wallet work. |
| Consolidation (Bitcoin) | `sum by (status) (fiatless_bitcoin_sweep_runs)` | Same, for the chain where it blocks payouts first. |
| Reorg cases | `sum by (status) (fiatless_outbound_reorg_cases)` and `sum by (status) (fiatless_evm_sweep_reorg_cases)` | Orphaned money transactions. |
| Reconciliation | `sum by (status) (fiatless_outbound_reconciliation_cases)` and `sum by (status) (fiatless_evm_sweep_reconciliation_cases)` | Parked cases; on EVM only the exact signed transaction landing, or for a sweep leg its nonce proven taken, closes one without a human. |
| Webhooks | `fiatless_outbox_events_unpublished` and `fiatless_outbox_oldest_unpublished_seconds` | Count for volume, age for health. |
| Deliveries | `sum by (status) (fiatless_webhook_deliveries)` | Receiver-side failures. |
| Ingest conflicts | `sum by (sources) (fiatless_chain_ingest_conflicts)` | Node and indexer disagreeing. |
| Wallets | `sum by (status) (fiatless_deposit_wallets)` | Allocation volume, for context under the rest. |

---

### FiatlessScrapeFailing

The scrape stopped answering, so every other alert here is blind and should be
treated as unknown rather than clear.

`GET /api/v1/metrics` requires the `admin:metrics` scope and fails the whole
response — `503 # metrics unavailable` — if any single query fails, rather than
serving a partial one. A missing series would otherwise read as a zero backlog.

1. Confirm the replica is up at all: `GET /livez` (never touches a dependency).
2. `GET /readyz` — if `database` is failing, this is a database incident.
3. Check the process logs for `collect <metric>: ...`. A `permission denied for
   table` here means the runtime role is missing a `SELECT` grant, which takes
   down the entire scrape; a pre-v1 migration fixed one such case
   (`evm_sweep_reconciliation_cases`).

### ScannerStreamStalled

A scanner stream has not advanced its checkpoint. No deposits are being
detected on that network, and no count-based metric can see it — they all
simply stop moving.

```sql
SELECT blockchain_id, stream, next_position, halted_at, halt_reason,
       clock_timestamp() - updated_at AS age, last_error
  FROM chain_sync_checkpoints ORDER BY updated_at;
```

1. If `halted_at` is set, this is **ScannerHalted** — follow
   [halted-chain-recovery.md](halted-chain-recovery.md) instead.
2. If the lane's `task_health` row is failing, `last_error` names the provider
   or node fault. Treat it as **LaneFailingEveryCycle**.
3. If the lane is heart-beating and succeeding but the position is frozen, the
   node is serving a stale head. Compare `next_position` with the node's own
   head before restarting anything.

Do not "fix" a stalled stream by moving `next_position` by hand. Skipping
positions loses deposits permanently; the reorg walk follows blocks, not
positions, for the same reason.

### ChainIngestConflictsOpen

A node and an indexer reported different content for the same canonical event.
Nothing is credited from a disputed observation, so this is a deposit outage
scoped to the affected events.

```sql
SELECT incumbent_source, observed_source, count(*)
  FROM chain_ingest_conflicts WHERE status = 'open'
 GROUP BY 1, 2;
```

Resolve by deciding which source is authoritative for that network, then
re-scanning the affected range. A conflict that clears on its own was a
provider lagging; a conflict that persists is a provider serving a different
chain, which is a provisioning fault.

### LaneHeartbeatMissing

The recurring job stopped recording outcomes entirely — not failing, silent.
`/readyz` on that replica is already returning `degraded`, so an orchestrator
should have pulled it from rotation; this alert fires when the whole deployment
is in that state.

1. Is the process alive? A dead process leaves the row in `running`, which is
   **LaneRunWedged**.
2. Is the lane's row absent altogether? Then it never completed a cycle since
   the last deploy — **LaneNeverSucceeded**.
3. Check for heartbeat write failures in the log: `task heartbeat not
   recorded`. A heartbeat that cannot be written makes a healthy lane look
   dead; the lane keeps working.

### LaneFailingEveryCycle

The lane runs on schedule and fails every time. It heart-beats perfectly, so
freshness alone reports it healthy — the consecutive-failure count is the only
signal.

`task_health.last_error` carries the reason. Almost always a provider, node or
credential fault rather than a backlog. Fix the dependency; the count resets to
zero after two clean cycles in a row and the alert clears itself.

One failure per start is expected and is not a lane doing no work. On a Tron
node without balance history (java-tron without
`storage.balance.history.lookup = true`; see README.md's `TRON_NODE_ADDRESS`),
after each start the first cycle of `canonical-tron-treasury-custody-<network>`
that has to fall back fails with a `last_error` naming
`tron_trx_custody_fallback`. Its count sits at 1 until two clean cycles clear
it, below this alert's threshold, and `last_error` keeps the text until another
failure replaces it. TRX custody is still recorded, from the node's solidified
account, but on the ±100-block lag bound TRC-20 tokens use
(`internal/treasuryreaders/tron.go`): a reading is kept only if the treasury
did not move within 100 blocks of its reads, which assumes the node answers
within 100 blocks of its solidified head.

### LaneRunWedged

A cycle has been open far past its own timeout. Either the process that claimed
it died without closing the row, or the work itself is blocked.

`runner_id` names the process that opened it. If that process is gone, the row
is stale evidence — it is cleared by the next successful cycle on any replica.
If the process is alive, take a goroutine dump before restarting it: a lane
blocked on a node call that never times out will do this again.

### LaneNeverSucceeded

`fiatless_task_last_success_age_seconds` reports `-1` for a lane that has never
completed a cycle. "Just succeeded" and "never succeeded" must not share a
value, which is why it is not zero.

After a deploy this is a broken release, not a backlog: the lane is running and
has never once finished. Roll back or fix forward; do not wait it out.

### WalletHistoryNeverCompletes

The silent failure. A deposit wallet whose `history_sync_status` is not
`completed` is skipped by **every** consolidation query, with no error
anywhere. The deployment runs its full sweep schedule, consolidates nothing,
and looks entirely healthy.

```sql
SELECT history_sync_status, count(*)
  FROM deposit_wallets WHERE status = 'active'
 GROUP BY 1;
```

The same lane walks each network's main wallet (the treasury), whose state is
on `wallet_meta.history_sync_status` (migration 17). It gates nothing that
sweeps, but until it is `completed` the console flags the treasury's balance as
partial and values none of it: an incomplete ledger of a mostly outbound
address sums to a number far above the truth. `fiatless history` lists a failed
main wallet beside the deposit wallets and `fiatless history-resume -wallet
<wallet_meta id>` requeues it.

A chain needs four lanes, not three: scanner, outbound, consolidation **and**
wallet history sync. A chain with no configured `internal/historybackfill`
source leaves every wallet at the default status forever and therefore sweeps
nothing. If a whole network is stuck, check that its history lane exists and is
scheduled — see
`fiatless_task_heartbeat_age_seconds{task=~"canonical-.*-history.*"}`. The task
is named `canonical-evm-history-backfill` for EVM (one global task covering
every admitted EVM network) and `canonical-<chain>-history-<network-id>` for
Bitcoin, Solana, Tron and XRPL (one per network).

### HistoryBackfillJobsDead

Per-wallet history downloads that exhausted their attempts. `dead` is terminal:
nothing retries them, and those wallets will not consolidate.

```sql
SELECT blockchain_id, count(*), max(last_error)
  FROM history_backfill_jobs WHERE status = 'dead' GROUP BY 1;
```

Fix the underlying provider fault, then re-enroll the affected wallets. The
recurring sync lane picks up a wallet again once its job is re-armed.

### WithdrawalsNotLeavingTheQueue

Withdrawals are accepted but not claimed. Customer-visible.

1. Is the outbound lane heart-beating? If not, this is a lane alert, not a
   withdrawal one.
2. Is the treasury funded? Withdrawals spend the treasury only, so a stalled
   consolidation lane starves them — see
   **ConsolidationSessionsNotDraining**.
3. Are they exhausted rather than queued? A withdrawal that spent every attempt
   is closed by the chain-neutral exhaustion lane; if that lane is down,
   nothing owns those rows.

### OutboundReconciliationNeedsAnOperator

The lane could not determine what happened on chain and parked the case rather
than guessing. On EVM, one thing still closes a parked case without you: when
the scanner records the case's exact signed transaction, the reconciliation
task adopts it and the payout settles as usual (not a case parked on invalid
evidence). Otherwise it stays until a human resolves it, and the funds stay
uncertain until then.

On EVM, `attention_reason_code` says why it was parked:

* `reconciliation_attempts_exhausted` — the retries ran out;
  `last_safe_error_code` says on what. A signed max fee below the head's base
  fee spends no attempt, so a fee spike never escalates a case. A case that ran
  out on the fee before migration 53 (`reconciliation_max_fee_below_base_fee`
  there) is sent again byte for byte once the node has lost it, its nonce is
  still unconsumed at the scanner's latest block and the base fee is back
  within its cap; its landing then closes it.
* `max_fee_below_base_fee` — a flag beside a broadcast payout that no block
  takes at its fee. If the node lost it, the same bytes go out again once the
  base fee is back within its cap.
* `nonce_consumed_elsewhere` — a flag: another transaction from the treasury
  took the payout's nonce. Our key signed something the gateway did not send;
  treat it as an incident.

A flag moves nothing by itself, and the payout keeps its holds; it closes
itself if the exact bytes land.

Resolution is an audited operator action. Read the case, establish the on-chain
truth from a second source, then resolve it through the audited path
(`fiatless resolve-case`) rather than by updating rows. Resolving moves no
money: the lane still settles a payout only from canonical evidence.

A payout whose nonce was taken has one more exit, and it is a person's. The
reconciliation task reads the treasury's nonce at the block the chain's
confirmation policy calls confirmed, for a payout in reconciliation or one
flagged `nonce_consumed_elsewhere`, and records the node's answer in
`evm_nonce_consumption_proofs` once it is past the payout's while the payout's
own hash is not on chain. That proof moves nothing. With it, fail the payout
from the console's Reconciliation page, beside its case, once you have checked
on chain that the transaction which took the nonce is not this payout: the
door records your attestation of exactly that. The payout fails with
`nonce_consumed_elsewhere`, both of its holds go back to the project and every
open case closes, audited under your name. The door refuses without the proof,
while a reconciliation of the payout is running, and for a payout no longer
waiting on its signed nonce. Read the proof with:

```sql
SELECT allocation.nonce, intent.tx_hash, proof.block_position,
       proof.block_hash, proof.account_nonce, proof.observed_at
  FROM evm_nonce_allocations AS allocation
  JOIN signed_transaction_intents AS intent
    ON intent.evm_nonce_allocation_id = allocation.id
  LEFT JOIN evm_nonce_consumption_proofs AS proof
    ON proof.blockchain_id = allocation.blockchain_id
   AND proof.address = lower(allocation.address)
   AND proof.nonce = allocation.nonce
 WHERE allocation.withdrawal_id = '<withdrawal id>';
```

### OutboundReorgCasesOpen

A transaction that was already confirmed was orphaned by a chain
reorganisation. The account is fenced so the lane cannot re-spend the nonce
underneath the investigation.

Establish whether the transaction was re-included at a different height before
anything is re-broadcast. Two broadcasts of one withdrawal is a double payout.

### ConsolidationSessionsNotDraining

Consolidation moves deposits into the treasury, and withdrawals spend the
treasury only. A stalled consolidation lane is a payout outage on a delay, even
while every withdrawal metric still looks fine.

```sql
SELECT status, count(*), min(created_at) FROM evm_sweep_sessions GROUP BY 1;
```

Common causes, cheapest first: wallet history not `completed` (see above), no
signer binding for the treasury address, the lane disabled by configuration, or
the source-address mutex held by an item from an earlier session.

### BitcoinConsolidationStalled

As above, for Bitcoin. Runs stuck in `queued` or `signing` never reach a
broadcast. This is a withdrawal blocker rather than an optimisation: payouts
spend the treasury, so no consolidation means no payouts once the current
balance is spent.

### SweepReconciliationNeedsAnOperator

The sweep lane's equivalent of the outbound case, with the same exit: a leg
whose exact signed transaction lands is adopted and settles as usual, and
`attention_reason_code` says why the rest were parked. On EVM the two flags
sit beside a broadcast leg as their own case, generation 2 for
`max_fee_below_base_fee` and 3 for `nonce_consumed_elsewhere`. A fee flag
moves nothing: the leg's fee hold and its address's nonce lane stay held until
the exact bytes land, and if the node lost them they go out again once the
base fee is back within its cap. As for payouts, a fee spike spends no attempt
and never escalates a case, and one that ran out on the fee before migration 53
is sent again byte for byte the same way.

A leg whose nonce was taken is released without you. Once the reconciliation
task reads the source account's nonce past the leg's at the block the chain's
confirmation policy calls confirmed, with the leg's own hash not on chain, it
records that answer in `evm_nonce_consumption_proofs` and, in the same
transaction, parks the leg as `nonce_consumed_elsewhere`, marks its nonce
allocation `replaced`, resolves every open case beside it under that code and
skips its item, and its fee hold goes back to the project. The address is free
for the next session. The release waits for a running reconciliation of the
leg and for every other leg of its plan to settle. The alert clears then, but
the incident stands: our key signed something the gateway did not send.

Nothing else closes a parked sweep case, and there is no operator door for one.
Off mainnet, the console's Reconciliation page lists these cases read-only,
oldest first, to holders of `outbound_reconciliation_cases:list`: how long each
has waited, its leg and asset, its network and its reason. For their ids and
generations, read them with:

```sql
SELECT id, blockchain_id, evm_sweep_leg_execution_id, generation,
       attention_reason_code, last_safe_error_code, attention_requested_at
  FROM evm_sweep_reconciliation_cases
 WHERE status = 'operator_attention'
 ORDER BY attention_requested_at;
```

### SweepReorgCasesOpen

A settled sweep transaction was orphaned. Until it is resolved, the treasury
credit it produced is not trustworthy — check the ledger effect before
re-planning that address.

### OutboxNotDraining

Events are durable but not being fanned out, so integrators are not being
called. Age is the signal, not count: a busy outbox is healthy, an old one is
not.

```sql
SELECT count(*), min(occurred_at)
  FROM outbox_events WHERE published_at IS NULL;
```

If the webhook delivery lane is not scheduled at all — it is off when no
signing key is configured, rather than sending unsigned callbacks — this alert
will never clear on its own.

### WebhookDeliveriesFailing

Deliveries that exhausted their attempts. Usually the receiver, not us. Confirm
with one endpoint before treating it as an outage; a single broken integrator
must not be read as a delivery-lane failure.

Replay is supported and is a first-class operation: a replayed delivery is a
new generation of the same event, not an edit of the old one.
