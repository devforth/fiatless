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
it and it hands out no address. One entry leaves out lanes, not a network:
`EVM payouts and sweeping are off` means `EVM_OUTBOUND_POLICIES_JSON` is not a
JSON array, so every EVM network still takes deposits while no EVM payout or
sweep runs. The rest of the process keeps running and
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
4. A task a release stopped scheduling does not page: the scrape reports only
   the tasks the answering process schedules, as `/readyz` does. Its
   `task_health` row stays behind unread, and its series disappears once no
   replica of the old release runs. `canonical-evm-sweep-reorg-escalation` is
   such a task: a reorged sweep leg's case stays open until it ends
   (**SweepReorgCasesOpen**).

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

A `-withdrawal-settlement` or `-sweep-settlement` lane whose `last_error`
starts `settlement refused` has a payout or sweep leg whose settlement was
refused. The refusal is recorded and that item goes behind every other
candidate, so the rest of the network's payouts and sweeps keep settling. The
refused item keeps its holds and is retried whenever nothing else is ready, and
each retry fails the cycle, which is what keeps this alert up. A sweep leg
refused at its fee keeps its transaction link, so the treasury's credit still
posts. A refusal is not back-pressure: the chain's evidence and the held
amounts disagree (a sender that is not ours, or a fee past its hold that no
wallet of ours paid), which is a defect to fix, not to wait out. A fee past its
hold is not refused on its own, on any chain: the payout or leg settles at the
fee the chain charged, beside a `fee_hold_overrun` treasury incident at the
wallet that paid. Once the fix is deployed, the next retry settles the item;
nothing is released by hand. Find the items:

```sql
SELECT id, blockchain_id, status, last_error_at FROM withdrawals
 WHERE last_error = 'settlement_refused' AND status IN ('broadcast', 'confirming');
SELECT id, blockchain_id, kind, metadata ->> 'settlement_refused_at' AS refused_at
  FROM evm_sweep_leg_executions
 WHERE status = 'broadcast' AND metadata ? 'settlement_refused_at';
```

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

A `failed` deposit wallet names its reason in `history_sync_failure_code`. Fix
the cause, then `fiatless history-resume -wallet <deposit wallet id>` requeues
it. A token admitted since the wallet was created is not a cause: the wallet
is enrolled and resumed as usual (see `listing-a-token.md`).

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
4. On EVM, is the treasury's address lane held (`active_evm_address_lanes`)?
   Payouts are serial per network. A consolidation holds the treasury only
   while it spends from it: a two-leg ERC-20 plan gives it back once its gas
   top-up settles.
5. Is a node read after the claim failing? One that goes unanswered spends no
   attempt: the payout goes back to the queue, its attempt refunded, with
   `last_error` naming the read, and waits the outage out. Tron's head block
   (`reference_block_unavailable`), Solana's blockhash
   (`blockhash_unavailable`) or destination token account
   (`destination_token_account_unknown`), an XRPL destination's trust line
   (`trust_line_unavailable`), and the EVM estimate or a Tron token transfer's
   simulation, including a price past the fee ceiling (`rpc_estimate_failed`).
   Fix the provider; a price past the ceiling waits until the fee falls or the
   ceiling is raised. What the node answers about the payout itself still
   spends the attempt: an unusable destination token account, an XRPL
   destination with no account (`trust_line_account_not_found`), an EVM
   transfer the node refuses to run other than by a token's revert, or whose
   gas passes the gas ceiling (`rpc_estimate_refused`). Any JSON-RPC error
   body from `eth_estimateGas` counts as such an answer, so a provider that
   rate-limits with one (HTTP 200) spends attempts: use one that answers 429.
6. On XRPL, is the treasury's trust line of the currency refused for more than
   its balance? A payout waits for funds only while the line is short or
   missing. One from a line its issuer or this deployment froze, one the
   issuer has not authorized, or an issuer whose approval was withdrawn fails
   on its first attempt with the refusal as `failure_code` (for example
   `trust_line_is_frozen_by_the_issuer`), and "Ready to pay out" shows none of
   that currency. So does every payout of a currency whose issuer set Global
   Freeze (`issuer_global_freeze`) or charges a transfer fee
   (`issuer_transfer_fee_unsupported`: the lane never signs the SendMax a fee
   needs). Both are read from the issuer's account beside the treasury's line,
   so the next reading, within about ten minutes, shows the issuer lifting
   either. Lift this deployment's freeze or settle it with the issuer, then
   send a new payout. A currency whose issuer keeps a transfer fee cannot be
   paid out through Fiatless: check the issuer's `account_info` (no
   `lsfGlobalFreeze` in `Flags`, `TransferRate` absent or `1000000000`) before
   `approve-xrpl-issuer`.
7. On Tron or EVM, does a token refuse the transfer? Every TRC-20 payout is
   simulated from the treasury before it is signed (`TriggerConstantContract`),
   and every ERC-20 payout is estimated. A transfer that reverts, as USDT's or
   USDC's blacklist or pause makes it, fails on its first attempt, unsigned and
   burning no fee. The lane then tries the treasury's transfer to itself: if
   that reverts too, the issuer froze the treasury or paused the token, the
   payout fails as `token_refuses_the_treasury`, and "Ready to pay out" reads 0
   for that token (`treasury_custody.transfer_refused_at`). If it passes, the
   token refused this destination or amount, the payout fails as
   `token_refuses_the_transfer`, and payable is unchanged. Settle it with the
   issuer, then send a new payout: the first one that simulates cleanly clears
   `transfer_refused_at`. A TRC-20 that returns false instead of reverting is not
   refused here, since Tron USDT's transfer returns false when it succeeds. Its
   payout is sent and burns its fee, and settlement fails it: a Tron payout
   confirms only on its transfer (the treasury's debit and the destination's
   credit of its amount), and a success that moved none of its asset settles as
   `protocol_execution_failed` with its principal released, its fee posted and
   `withdrawal.failed` sent. On EVM an ERC-20 that returns false is sent too;
   its settlement is refused (`settlement_refused`) and stays refused, with its
   holds: no door releases it yet.
8. On Bitcoin, is a payout sending the same bytes again? A payout whose send
   went unanswered or was refused goes back to the queue with its coins held,
   and each later claim sends the dearest version it signed again, byte for
   byte. It signs the same coins again only when the node's estimate is above
   every rate the payout was signed at and both its coins and the project's
   balance can pay that fee. A send the node refuses while it starts
   (`node_not_ready`) or on its fee floor (`fee_below_node_floor`: its mempool
   or relay minimum, or a replacement that pays too little) spends no attempt,
   whether its claim signed a dearer version or sent an earlier one, and
   neither does a re-send the node does not answer (`send_outcome_unknown`);
   each waits about ten minutes. So an estimate that keeps rising under the
   node's floor signs a dearer version each time without running the budget
   out. To push one the estimate never re-prices, raise
   `BITCOIN_OUTBOUND_MIN_FEE_RATE` above the payout's rate and restart; one
   whose coins or balance cannot pay more waits for the node's floor to fall.
   Anything else the node refuses about the bytes spends the attempt, and a
   payout out of attempts is parked (see
   **OutboundReconciliationNeedsAnOperator**).

### OutboundReconciliationNeedsAnOperator

The lane could not determine what happened on chain and parked the case rather
than guessing. On EVM two things still work a parked payout without you (not
one parked on invalid evidence). The reconciliation task sends its exact signed
bytes again whenever a healthy node does not hold them, the treasury nonce is
still unconsumed at the scanner's latest block and the base fee is within the
cap. And when the scanner records that exact transaction, the task adopts it and
the payout settles as usual, whatever its case says. Otherwise the funds stay
uncertain until the bytes land or the nonce is taken. A node that answers those
sends with a refusal does not fail the task; see **OutboundReorgCasesOpen** for
the log line and what to do.

On EVM, `attention_reason_code` says why it was parked:

* `reconciliation_attempts_exhausted` — the retries ran out;
  `last_safe_error_code` says on what. A signed max fee below the head's base
  fee spends no attempt, and neither does a node that did not answer
  (`reconciliation_lookup_failed`, `reconciliation_nonce_lookup_failed`), so
  neither a fee spike nor an outage escalates a case: it waits in retry. What
  still runs the budget out is a node that answers and refuses, such as resends
  it keeps refusing (`reconciliation_send_failed`).
* `max_fee_below_base_fee` — a flag beside a broadcast payout that no block
  takes at its fee. If the node lost it, the same bytes go out again once the
  base fee is back within its cap.
* `nonce_consumed_elsewhere` — a flag: another transaction from the treasury
  took the payout's nonce. Our key signed something the gateway did not send;
  treat it as an incident.

A flag moves nothing by itself, and the payout keeps its holds; it closes
itself if the exact bytes land.

On Bitcoin, `attention_reason_code` is `bitcoin_signed_attempts_exhausted`,
when the payout's attempts ran out (each version it signs spends one unless the
node refuses it on its fee floor or while it starts, and so does each send the
node refuses over its bytes), or
`bitcoin_signed_coins_spent_elsewhere`, when a transaction that is not the
payout's spent one of its coins; treat the second as an incident. A Bitcoin
transaction never expires, so neither releases anything: the payout keeps its
holds and coins, and the lane adopts any version of it that lands and settles
it as usual. Once you have established why the node refused the bytes and that
it now takes them, send the dearest version yourself with
`bitcoin-cli sendrawtransaction <raw> 0`. Every version spends the same coins,
so at most one can confirm, and the lane adopts it once the scanner records it;
then resolve the case as below.

```sql
SELECT version.txid, version.fee_rate_sat_per_vbyte,
       encode(signed.signed_transaction_bytes, 'hex') AS raw
  FROM bitcoin_transaction_intents AS version
  JOIN signed_transaction_intents AS signed
    ON signed.id = version.signed_transaction_intent_id
 WHERE version.withdrawal_id = '<withdrawal id>'
 ORDER BY version.fee_sat DESC
 LIMIT 1;
```

Resolution is an audited operator action. Read the case, establish the on-chain
truth from a second source, then resolve it through the audited path
(`fiatless resolve-case`) rather than by updating rows. Resolving or cancelling
closes the case and nothing else: no hold is released, the nonce stays the
payout's, and the payout stays in `signing`. Unless the case was parked on
invalid evidence, the lane keeps sending its exact bytes while the nonce is
unconsumed and settles the payout from canonical evidence once they land. A
payout that must not be paid ends only when another transaction takes its
nonce, through the door below.

A payout whose nonce was taken has one more exit, and it is a person's. The
reconciliation task reads the treasury's nonce at the block the chain's
confirmation policy calls confirmed, for a payout in reconciliation, one
flagged `nonce_consumed_elsewhere`, or one whose block a reorg took after
settlement linked it (`confirming` with an open reorg case), and records the
node's answer in `evm_nonce_consumption_proofs` once it is past the payout's
while the payout's own hash is not on chain. That proof moves nothing. With it,
fail the payout from the console's Reconciliation page, beside its case, once
you have checked on chain that the transaction which took the nonce is not this
payout: the door records your attestation of exactly that. The payout fails
with `nonce_consumed_elsewhere`, both of its holds go back to the project and
every open case closes, its reorg case too, which lifts that case's account
freeze; all of it audited under your name. The door refuses without the proof,
while a reconciliation of the payout is running, and for a payout no longer
waiting on its signed nonce. A linked payout a reorg took has no reconciliation
case, and the console does not offer the door beside a reorg case yet. Read the
proof with:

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

### OutboundReconciliationNotResolving

A payout case has stayed open for an hour. Back-pressure spends no attempt, so
a node that cannot answer keeps a case waiting in `retry` rather than parking
it, and nothing else pages. `last_safe_error_code` names what keeps failing:

```sql
SELECT id, blockchain_id, withdrawal_id, last_safe_error_code, last_error_at, attempt_count
  FROM outbound_reconciliation_cases
 WHERE status IN ('pending', 'retry', 'running')
 ORDER BY created_at;
```

`reconciliation_lookup_failed` and `reconciliation_nonce_lookup_failed`: the
network's node does not answer the transaction, nonce or head read; fix or
replace the provider. `reconciliation_max_fee_below_base_fee`: the signed fee
cap is below the base fee, and the bytes go out once it falls. A case the lane
stopped claiming, or one on `canonical_send_deferred`: the scanner is not
healthy, and no case is claimed until it is; see **ScannerStreamStalled**.

### OutboundReorgCasesOpen

A payout's transaction the scanner had seen was orphaned by a chain
reorganisation. The case freezes the payout's accounts, the network's native
account among them, and while that account is frozen no payout on the network
is sent. A settled payout's debits are reversed until the case ends. A sweep
leg's reorg case may hold the same freeze (**SweepReorgCasesOpen**); the
account thaws only once both cases end.

A case ends without you when its exact transaction confirms again, which also
restores a settled payout's debits. A re-inclusion with the same outcome counts,
at another height and at another fee too: the ledger then charges the fee that
block charged. So does one with the other outcome, and the payout takes it: a
confirmed payout re-included as failed becomes failed
(`protocol_execution_failed`), its principal and any account rent stay reversed,
the ledger charges the fee the failed inclusion burned, and the merchant
receives `withdrawal.failed`; a failed payout re-included as succeeded becomes
confirmed, its principal and any rent are charged again, even where the
project's balance no longer covers them, and the merchant receives
`withdrawal.confirmed`. On Tron the outcome is what the transaction moved: a
success that moved none of the payout's asset is a failure here too. A
re-inclusion reorganised out again before it confirms leaves the case as it was. On Tron, Solana and XRPL it also ends when
the lane proves the send absent (its window closed and the scanner read every
block that could hold it): in that transaction the lane requeues the payout, or
fails it once its attempts are spent, and the case records the proof's code as
`superseded_reason_code`. On EVM the consumed-nonce door above fails the payout
and ends its case with it.

On Bitcoin every version a payout signs spends the same coins, and only the
version whose hash the payout records opens a case. A reorg that takes another
version, such as one whose send went unanswered before a dearer one was
accepted, opens nothing: the payout stays broadcast and settles by whichever
version lands. When another version lands and settles the payout, the recorded
one can never land, so the settlement ends the case, records
`bitcoin_other_version_confirmed` as its `superseded_reason_code` and thaws the
accounts.

On EVM the lane re-sends the payout's exact signed bytes itself, broadcast,
confirming, or settled with its case still open, while a healthy node does not
hold them, the treasury nonce is still unconsumed at the scanner's latest block
and the base fee is within the cap. Those bytes carry the same nonce, so they
can land at most once, and their confirmation resolves the case and thaws the
accounts. If another transaction took the nonce an unsettled payout is flagged
`nonce_consumed_elsewhere` and stays; treat that as an incident. A settled
payout is never flagged: its open case already names it.

A node can answer those sends with a refusal, for example `insufficient funds`
when the same reorg also took the sweep that funded the treasury. The
reconciliation task then logs "the node refused an evicted EVM withdrawal's
bytes" with the payout, the node's code and its reason, every cycle. It does not
fail for it and goes on to the next payout; only a node it cannot reach fails
the task. For a settled payout this alert is the page; nothing else pages for a
payout still broadcast, so find those with the query below. Remove the reason
(for insufficient funds, fund the treasury): the task's next send lands the
exact bytes, and they settle the payout or end its case. A broadcast or
confirming payout that must not be paid ends only once another transaction
takes its nonce: it is flagged `nonce_consumed_elsewhere` and the consumed-nonce
door above fails it. A settled payout whose nonce another transaction took has
no exit in this release (the door below refuses it): record it in the incident
and escalate it to the owner.

```sql
SELECT withdrawal.id, withdrawal.blockchain_id, withdrawal.status, intent.tx_hash, withdrawal.broadcast_at
  FROM withdrawals AS withdrawal
  JOIN signed_transaction_intents AS intent
    ON intent.withdrawal_id = withdrawal.id AND intent.tx_hash = withdrawal.tx_hash
 WHERE withdrawal.status IN ('broadcast', 'confirming')
   AND intent.protocol = 'evm'
   AND NOT EXISTS (SELECT 1 FROM chain_transactions AS landed
                    WHERE landed.blockchain_id = withdrawal.blockchain_id
                      AND landed.tx_hash = intent.tx_hash AND landed.state <> 'reverted')
 ORDER BY withdrawal.broadcast_at;
```

What nothing else closes, a Bitcoin payout's case while none of its versions
lands (no window to prove closed), a Bitcoin case left open by a payout that
settled by another version before the upgrade that ends it, or one left open by
a payout requeued before the upgrade that added these exits, you end with the
audited door:

```
fiatless supersede-reorg-case -case <id> -operator <name> -reason "<what you checked>"
```

It thaws the accounts only that case froze and leaves the payout what it holds,
so it still settles if its bytes land. The database refuses a settled payout's
case (its reversed debits would become spendable while its bytes can still
land; only their reappearance ends it), a transaction back on chain, and an EVM
case whose nonce is not proven taken.

One settled case the door does end: the one whose transaction is back on chain
with the other outcome (failed where it had succeeded, or the reverse), for when
the confirmation lane reports an error for that transaction every cycle instead
of ending the case itself. The lane sets that transaction aside for the cycle,
even when the database refuses it only at commit, and confirms the network's
other transactions meanwhile. The door first re-debits what the reorg reversed,
so the payout keeps the status and the charges it settled with, then thaws the
network. The chain now disagrees with that payout, so reconcile it by hand
before you close the incident: a payout that stays confirmed never reached the
customer, and one that stays failed did, although the ledger still counts its
amount as the project's.

Establish whether the transaction was re-included at a different height before
anything is re-broadcast. Signing one withdrawal twice is a double payout.

```sql
SELECT id, withdrawal_id, blockchain_id, tx_hash, former_withdrawal_status,
       detected_at
  FROM outbound_canonical_reorg_cases
 WHERE status <> 'resolved'
 ORDER BY detected_at;
```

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

A session enrols its wallets one page per planning lease, so a session for an
asset with many wallets stays `planning` for one lease per page. A claim that
plans a page gives the session its claim budget back, so no number of wallets
fails a session. `failed` with `planning_attempts_exhausted` means its claims
kept planning nothing until the budget ran out; the `-sweep-planning` lane's
`task_health.last_error` says why. The lane opens the next session by itself.

A token sweep from an address holding too little of the native asset for its
fee runs in two legs: the treasury sends the shortfall (the gas top-up), then
the address sends the token. That includes an address opened for the token
alone (`asset_ids` without the native asset), the usual USDT invoice: the
top-up's credit names no wallet there, and the sweep counts it by its sweep
link, as the ledger does. Native the address already holds from earlier
top-ups pays the next fee first, so the treasury sends only what is missing.
A fee that took more than the top-up brought counts the address at zero, and
the next sweep tops up in full. The leftover is not swept back: native sweeps
enrol only addresses that requested the native asset.

### BitcoinConsolidationStalled

As above, for Bitcoin. Runs stuck in `queued` or `signing` never reach a
broadcast; **BitcoinConsolidationNotConfirming** fires for a run still in
flight, broadcast or not, after 12 hours. This is a withdrawal blocker rather
than an optimisation: payouts spend the treasury, so no consolidation means no
payouts once the current balance is spent.

The lane ends a stuck run by itself, so read why it has not yet:

- A node that does not answer, is still starting, or gives no fee estimate
  costs a run nothing. A run that holds coins sends the same signed bytes
  again each lease until the node answers.
- A broadcast run whose transaction is not on chain is sent again, byte for
  byte, every 30 minutes. Once a version has waited 2 hours, or the node
  refused it, the same coins are signed again when the node's estimate is
  above every rate the run was signed at. To push one the estimate never
  re-prices, raise `BITCOIN_OUTBOUND_MIN_FEE_RATE` above the run's rate and
  restart; the policy applies to payouts too.
- A run whose every send the node refused gives its coins back once its
  attempts run out (`failure_code = 'every_send_refused'`), and one with a coin
  another transaction spent gives them back at once (`coins_spent_elsewhere`).
  The next run takes them again. One unanswered send is enough to keep the
  coins held: those bytes may be in a mempool.
- A run out of attempts that holds no coins is retired as `attempts_exhausted`
  when the next run opens.
- One run takes at most 200 coins, largest first, and leaves out any coin
  worth no more than its own input fee at the run's rate, so dust never blocks
  a sweep; the rest wait for the next run.

```sql
SELECT run.id, run.status, run.attempt_count, run.max_attempts, run.failure_code,
       intent.txid, intent.fee_rate_sat_per_vbyte, attempt.status, attempt.started_at
  FROM bitcoin_sweep_runs AS run
  JOIN bitcoin_sweep_intents AS intent ON intent.run_id = run.id
  LEFT JOIN bitcoin_sweep_broadcast_attempts AS attempt ON attempt.sweep_intent_id = intent.id
 WHERE run.status IN ('queued', 'signing', 'broadcast')
 ORDER BY intent.created_at, attempt.started_at;
```

### SweepReconciliationNeedsAnOperator

The sweep lane's equivalent of the outbound case, with the same exit: a leg
whose exact signed transaction lands is adopted and settles as usual, and
`attention_reason_code` says why the rest were parked. On EVM the two flags
sit beside a broadcast leg as their own case, generation 2 for
`max_fee_below_base_fee` and 3 for `nonce_consumed_elsewhere`. A fee flag
moves nothing: the leg's fee hold and its address's nonce lane stay held until
the exact bytes land, and if the node lost them they go out again once the
base fee is back within its cap. As for payouts, neither a fee spike nor a node
that does not answer (a failed lookup, or a pending-nonce read that fails just
before the resend) spends an attempt, and no sweep case is claimed at all while
the scanner is unhealthy. A leg whose case escalated on any code but invalid
evidence is sent again byte for byte while a healthy node does not hold it and
its nonce is unconsumed; its landing then closes the case. A node that refuses
those bytes does not fail the lane: it logs "the node refused an EVM sweep leg's
bytes" with the leg, the node's code and its reason, every cycle, as it does for
a broadcast leg the node lost. Remove the reason (for insufficient funds, send
the source what the leg spends) and the next send lands them.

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

### SweepReconciliationNotResolving

The sweep lane's equivalent of **OutboundReconciliationNotResolving**. No case
is claimed while the scanner is unhealthy, so a stalled scanner alone keeps
them open too.

```sql
SELECT id, blockchain_id, evm_sweep_leg_execution_id, last_safe_error_code, last_error_at, attempt_count
  FROM evm_sweep_reconciliation_cases
 WHERE status IN ('pending', 'retry', 'running')
 ORDER BY created_at;
```

`reconciliation_lookup_failed` (a chain-id, transaction, nonce or head read the
node did not answer) and `reconciliation_pre_send_failed` (the nonce read just
before the resend): fix or replace the provider.
`reconciliation_max_fee_below_base_fee`: the bytes go out once the base fee
falls.

### SweepReorgCasesOpen

A settled sweep leg's transaction was orphaned by a chain reorganisation. The
case freezes the swept asset's account and the network's native account, and
while the native account is frozen no payout on the network is sent. A
payout's reorg case and a sweep leg's case can hold that freeze together; it
lifts only once both end.

A case ends without you when the leg's exact transaction confirms again, at
any height and fee: the ledger charges the fee that block charged, and the case
records it as `reinclusion_fee_amount` (with `reinclusion_fee_posting_id`, the
debit that charged it) beside the leg's fee settlement, which keeps the first
block's fee. An OP-stack L1 fee can take a re-inclusion past the leg's share of
its hold: it still ends the case, beside a `fee_hold_overrun` treasury incident
naming the excess. If the first inclusion had already overrun, its incident
stands and names the transaction's overrun; incidents never change. A
re-inclusion that failed ends it too: the leg parks as
`protocol_execution_failed`, as a failed first inclusion does, what it did not
move stays in the deposit wallet for a later session, and the ledger charges
only the fee it burned. On EVM the sweep lane sends the leg's exact signed
bytes again while a healthy node does not hold them, the source's nonce is
still unconsumed at the scanner's latest block and the base fee is within the
cap. A case stays open however long this takes, and this alert keeps firing.

A native leg whose funding deposit the reorg replaced cannot pay for itself:
the node refuses its bytes. The sweep lane logs "the node refused an EVM sweep
leg's bytes" with the leg, the node's code and its reason every cycle, goes on
to the next leg and does not fail for it, so this alert is the page. Send the source the leg's value plus its gas
limit times its max fee per gas from the treasury. The lane's next send lands
the exact bytes, which take the nonce and end the case.

Off EVM (Tron, Solana, XRPL) nothing sends a reorged leg again. Once its
transaction has expired with its hash not on chain, its bytes can never land.

What nothing else ends, a leg whose nonce another transaction took
(`eth_getTransactionCount` at the latest block is past the leg's nonce, and its
hash is not on chain), an expired leg off EVM, or a case parked on evidence
that disagrees (`reappeared_outcome_unknown`, `reappeared_sender_mismatch`, or
`reappearance_timed_out` from before this release), you end with the audited
door:

```
fiatless supersede-reorg-case -case <id> -operator <name> -reason "<what you checked>"
```

It thaws the accounts only that case froze and parks a leg still waiting on the
case as `closed_by_operator`; a parked leg keeps its reason. If the bytes land
later, the ledger still posts them once. Do not use the door while an EVM
leg's nonce is free: the source's next sweep would be signed past it and wait
behind it. If that happened, send the leg's intent's `signed_transaction_bytes`
yourself; they take the nonce and the next sweep follows. The lane does not
send a leg parked before this release either, so if its nonce is free, send
its bytes yourself before you use the door.

```sql
SELECT reorg_case.id, reorg_case.evm_sweep_leg_execution_id, reorg_case.blockchain_id,
       reorg_case.tx_hash, reorg_case.status, reorg_case.attention_reason_code,
       reorg_case.detected_at, intent.protocol,
       encode(intent.signed_transaction_bytes, 'hex') AS signed_transaction_bytes
  FROM evm_sweep_canonical_reorg_cases AS reorg_case
  JOIN evm_sweep_signed_transaction_intents AS intent
    ON intent.id = reorg_case.signed_transaction_intent_id
 WHERE reorg_case.status <> 'resolved'
 ORDER BY reorg_case.detected_at;
```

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
