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
configuration, node or provisioning failed, so nothing watches it and it hands
out no address; a network whose treasury binding its seed does not derive is
not left out but halted, and `money_lanes` names it
([signer-binding-provisioning.md](signer-binding-provisioning.md)). An EVM
network without valid fee limits is not left out either: it takes deposits,
pays and sweeps nothing, and `money_lanes` names its sweep skip until its
console page sets them. The rest of the process keeps running, and the check also names
the next composition attempt: what was left out is composed again in the
background, and once it composes the process exits with code 75 so the
restart policy starts it with every chain (see the production runbook). A
cause that never clears by itself keeps the replica `degraded`: fix it and
recreate the `api` with `docker compose --env-file /path/to/operator.env -f
compose.yml up -d --force-recreate api` (a `restart` or a plain `up -d` can
keep the old value, so a corrected setting would not apply). Until then an
orchestrator that routes on readiness keeps it out of rotation.

Bitcoin is left out while `BITCOIN_CANONICAL_MAX_REORG_DEPTH` reaches the
count the network's confirmation policy stores: a reorg that deep takes back
a confirmed coin, which may be reserved or spent by then. The refusal names
both numbers. `BITCOIN_CANONICAL_CONFIRMATIONS` only seeds a new network's
policy, so raising it with the depth changes nothing. Either lower the depth
below the stored count and recreate the `api` (`docker compose --env-file
/path/to/operator.env -f compose.yml up -d --force-recreate api`; a `restart`
keeps the old environment file), or, off mainnet, raise the count above the
depth on the console's Confirmation Policies page (which refuses a Bitcoin
count at or below the depth): the next composition attempt then composes
Bitcoin. On mainnet the stored count has no door; keep the depth below it. A
depth lowered below the reorgs the network makes halts the scanner at the next
deeper one (`halted-chain-recovery.md`): off mainnet, prefer raising the count. A
transaction keeps the count it was detected under, so Bitcoin is left out too
while one detected under a count at or below the depth is unconfirmed,
reverted (it can land again under that count), or confirmed within that many
blocks of the node's head; that refusal names the count, and a depth below it
composes. To raise both, raise the count first, and the depth only once those
transactions are confirmed deeper than the new depth; a reverted one that never
lands again keeps the depth below its count for good. A count of 1, which the
door accepted before it compared counts with the depth, never refuses: no depth
is below it.

The endpoint is unauthenticated, so every other check carries only facts the
process composed itself — check names, counts, lane names — and never echoes a
database or provider error string, because those contain the node endpoint and
a node endpoint usually contains an API key. A refused setting is named, never
quoted, with the form it takes (`TRON_RPS is not a number`), since what an
operator pasted there by mistake may be a key or a seed. `chains` prints each refusal in its
own words, but what it quotes of a URL or of user info, and the database
driver's text, read `<a URL, in the api log>`, `<user info, in the api log>`,
`database error <SQLSTATE> (its text is in the api log)` or `the database
connection failed (its text is in the api log)`: the full text is on the
`ERROR` line that recorded the refusal (`chain did not compose`, `EVM network
left out`). `money_lanes` also prints, after `sweeping nothing on these
networks until you fix each and recreate the api:`, why the EVM sweep lane
left out each network it names there, withheld the same way, as the lane
logged it at `ERROR`
(`EVM sweep lane skipped a network`); the check stays `ok`, and the network
keeps its deposits and payouts, even when every EVM network is skipped. The
reason for a lane failure is in `task_health.last_error` (query below) and in
the process log.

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

A run that finds another replica holding the lane's lease (a scanner stream's
checkpoint) is not an outcome. It counts in `run_count` and moves `updated_at`,
`state` keeps the last outcome, and `consecutive_failures`, `success_count` and
`failure_count` are left alone: the streak counts the cycles of the replicas
that held the lease and failed, whatever the number of replicas.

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
| Lane progress | `max by (lane, network_id) (fiatless_lane_stalled_seconds)` | Absent while a lane owes nothing; a sawtooth is a lane finishing its work, a ramp is one finishing none. |
| Readiness | `min by (instance) (fiatless_ready)` | 1 for every replica `/readyz` calls ready. |
| Scanner freshness | `max by (network_id, stream) (fiatless_chain_sync_checkpoint_age_seconds)` | Seconds since each stream last completed a step against its node; a sawtooth under the poll interval is healthy, on a chain with no new blocks too. |
| Scanner progress | `max by (network_id, stream) (fiatless_chain_sync_checkpoint_position)` | Should rise monotonically; flat means stalled. |
| Scanner lag | `max by (network_id, stream) (fiatless_chain_sync_lag_blocks)` and `max by (network_id, stream) (fiatless_chain_sync_lag_seconds)` | Blocks behind the node's head, and the age of the newest block scanned while behind; 0 at the head. |
| Halted scanners | `fiatless_chain_sync_checkpoints_halted` | Any non-zero value is human work. |
| Recovery hold | `fiatless_recovery_hold_open` | 1 while a point-in-time recovery holds payouts, sweeps and new addresses; human work. |
| Treasury binding | `fiatless_treasury_binding_halted` | 1 per network whose seed derives another treasury than the bound one; human work (TreasuryBindingHalted, in signer-binding-provisioning.md). |
| Wallet history | `sum by (status) (fiatless_wallet_history_sync)` | Anything outside `completed` never consolidates. |
| History jobs | `sum by (status) (fiatless_history_backfill_jobs)` | Per-wallet download backlog. |
| Withdrawals | `sum by (status) (fiatless_withdrawals)` | Outbound funnel; watch `queued`. |
| Payouts not on chain | `max by (network_id) (fiatless_withdrawal_unlanded_seconds)` | Absent while every broadcast payout is in a block. |
| Consolidation (EVM) | `sum by (status) (fiatless_evm_sweep_sessions)` and `sum by (status) (fiatless_evm_sweep_items)` | Treasury funding, planning then per-wallet work. |
| Consolidation (Bitcoin) | `sum by (status) (fiatless_bitcoin_sweep_runs)` | Same, for the chain where it blocks payouts first. |
| Deposits not swept | `max by (network_id, asset_id) (fiatless_deposit_unswept_seconds)` | Age of the oldest deposit no sweep has handled; it should fall back with every sweep cycle. |
| Sweeps waiting for funds | `max by (network_id) (fiatless_sweeps_waiting_for_native_funds)` | Queued sweeps whose fee hold the project's native balance cannot cover; 0 while it can. |
| Reorg cases | `sum by (status) (fiatless_outbound_reorg_cases)` and `sum by (status) (fiatless_evm_sweep_reorg_cases)` | Orphaned money transactions. |
| Reconciliation | `sum by (status) (fiatless_outbound_reconciliation_cases)` and `sum by (status) (fiatless_evm_sweep_reconciliation_cases)` | Parked cases; on EVM only the exact signed transaction landing, or for a sweep leg its nonce proven taken, closes one without a human. |
| Deposit gaps | `sum by (kind) (fiatless_deposit_gap_incidents_open)` and `sum by (network_id) (fiatless_deposit_balance_read_failures)` | Customer addresses read on chain against the ledger; `ledger_above_chain` is an alarm. |
| Unrequested arrivals | `sum by (network_id) (fiatless_unrequested_arrivals_open)` | Customer addresses holding an asset they did not request; each waits for an operator. |
| Webhooks | `fiatless_outbox_events_unpublished` and `fiatless_outbox_oldest_unpublished_seconds` | Count for volume, age for health. |
| Deliveries | `sum by (status) (fiatless_webhook_deliveries)` and `max(fiatless_webhook_oldest_due_delivery_seconds)` | Receiver-side failures, and how far the delivery lane is behind; a few seconds is healthy. `failed` and `superseded` count every delivery that ever ended so; `pending` and `delivering` are what waits now. Delivered deliveries are not counted. |
| Ingest conflicts | `sum by (sources) (fiatless_chain_ingest_conflicts)` | Node and indexer disagreeing. |
| Set-aside items | `sum by (lane) (fiatless_lane_items_quarantined)` | Items a lane stopped retrying after the same failure five times; any non-zero value is human work. |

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
   (`evm_sweep_reconciliation_cases`). `collect unswept deposits: no read has
   finished in 10m0s` means the deposit read beside the scrape keeps failing:
   the earlier `the unswept deposits read failed` lines name why (see
   **DepositsNotSwept**).

### FiatlessTargetDown

Prometheus could not scrape one replica for five minutes (`up == 0`) while
it served `fiatless_up` some time in the last day, so the rule needs no job
name. **FiatlessScrapeFailing** fires only once no replica answers; this one
names the replica that stopped, while the others may still answer.

1. `GET /livez` on that replica. No answer: the process or its host is down,
   or it restarts in a loop (exit code 75 is a deliberate restart, see the
   production runbook).
2. It answers: the scrape itself fails. A `503 # metrics unavailable` is
   **FiatlessScrapeFailing**'s step 3; a `401` or `403` means the scrape's key
   lost the `admin:metrics` scope; a timeout means the replica answers slower
   than the scrape's timeout.

A target that has not served `fiatless_up` for a day drops out of this rule;
**FiatlessScrapeFailing** still covers the last replica.

### Watchdog

Always firing, on purpose. Route it to a dead man's switch outside this
monitoring stack (a service that pages when the alert stops arriving), never to
a person: when Prometheus, its rule evaluation or the alert delivery path stops,
no other alert here can reach anyone, and only its silence says so.

### ReplicaNotReady

The replica that answered the scrape has said "not ready" on `GET /readyz` for
five minutes: `fiatless_ready` is 1 while it answers `ready` and 0 while it
answers `starting` or `degraded`. `starting` lasts until every scheduled lane
records its first outcome, and the lanes start at once, so five minutes of it
is not a rollout.

1. `GET /readyz` on that replica. The body names the check that decided; follow
   **Before anything else**.
2. A `chains` failure names a network left out at startup, or a network the
   database scanned before that this replica does not run (`scanned before but
   not run here`). It stays until you act: fix the cause and recreate the `api`
   as **Before anything else** says, or retire a network the deployment no
   longer runs
   ([production-deploy-and-rollback.md](production-deploy-and-rollback.md#a-network-nothing-runs)).
3. A `tasks` failure clears by itself once the lane is healthy again; its
   reason is in `task_health.last_error`.

Scrape each replica directly. Behind a load balancer that routes on readiness
the not-ready replica is never scraped, and this alert cannot fire.

### ScannerStreamStalled

A scanner stream has not completed a step against its node in 15 minutes. No
deposits are being detected on that network, and no count-based metric can see
it — they all simply stop moving.

`fiatless_chain_sync_checkpoint_age_seconds` runs from the stream's
`last_successful_scan_at`. Every successful step sets it, a step at the node's
head with no new block included, so a chain with no new blocks (Bitcoin
between blocks, an idle testnet) stays under one poll interval. A claim or a
failed step does not set it, so replicas taking the lease in turn cannot keep
a stalled stream looking fresh; `updated_at` moves with every claim and failure
and says nothing here.

```sql
SELECT blockchain_id, stream, next_position, halted_at, halt_reason,
       clock_timestamp() - last_successful_scan_at AS since_success, last_error
  FROM chain_sync_checkpoints ORDER BY last_successful_scan_at;
SELECT task_name, state, consecutive_failures,
       clock_timestamp() - updated_at AS since_heartbeat, left(last_error, 200) AS last_error
  FROM task_health WHERE task_name LIKE 'canonical-%-live-%';
```

1. If `halted_at` is set, this is **ScannerHalted** — follow
   [halted-chain-recovery.md](halted-chain-recovery.md) instead.
2. If the network's live lane, `canonical-<family>-live-<blockchain_id>`, is
   failing, its `task_health.last_error` says how each step ends: a node or
   provider fault, or a step cut by its own deadline, which is a node that
   takes calls and never answers. The checkpoint's own `last_error` is not
   written for a cut step, except an EVM run cut before its first block:
   `evm_node_slower_than_run` is a node too slow to read the next block inside
   the run. A checkpoint `last_error` of `evm_node_state_unavailable`,
   `evm_node_history_unavailable`, `evm_node_slower_than_run`,
   `evm_node_trace_failed`, `evm_node_response_too_large`,
   `bitcoin_node_response_too_large`, `bitcoin_node_block_unproven`, `solana_node_history_unavailable`,
   `solana_node_response_too_large`, `solana_node_answer_malformed`,
   `solana_node_slower_than_lease`, `solana_node_height_discontinuous`,
   `tron_node_response_too_large` or
   `xrpl_node_response_too_large` is a node that cannot serve the next block
   (**ScannerBehindHead**). Fix or replace the node; the stream resumes at the
   block it stopped on. On Bitcoin, Solana, Tron and XRPL a block's read may
   outlast the run, up to the scanner's lease less 5 s, so a block as large as
   the protocol allows is read; a step cut there is a node too slow for it.
   **LaneFailingEveryCycle** pages for the same lane.
3. If the lane's heartbeat is old or its row is missing, no replica runs it:
   check `/readyz` (its `chains` check names a network left out at startup, or
   one nothing runs) and **LaneHeartbeatMissing**. A retired network's
   checkpoint keeps aging, so silence this alert for its `network_id`.

A node that serves a frozen head is the one stall this alert cannot see: each
step at that head succeeds. See the end of **ScannerBehindHead**.

Do not "fix" a stalled stream by moving `next_position` by hand. Skipping
positions loses deposits permanently; the reorg walk follows blocks, not
positions, for the same reason.

### ScannerBehindHead

A scanner stream is behind the node's head. Freshness is not lag: a stream can
advance every cycle, so **ScannerStreamStalled** stays quiet, while the chain
outruns it. `fiatless_chain_sync_lag_blocks` counts the blocks between the head
the stream last read from its node and the last block it scanned;
`fiatless_chain_sync_lag_seconds` is the age of that last block while the stream
is behind, and 0 at the head. A halted stream reports neither (**ScannerHalted**
pages), and neither does one that has not read its node's heads yet.

While a stream is behind, deposits on its network are credited late. Payouts
and sweeps go on while it is fewer blocks behind than the network's count of
confirmations, counted from the head it last read from its node, and they act
only on blocks it has scanned. At the count, or a block behind on a network
whose policy confirms by tag, both wait, spending no payout attempt and no
sweep session or item attempt, and they resume by themselves once the stream is
back inside it; a sweep leg claimed before then can spend that claim
(**LaneFailingEveryCycle**). On BSC a stream a few blocks behind is ordinary:
its scanner polls every 3 s, so a drain opens about 7 blocks behind, under the
12-block count.

An EVM payout or sweep reservation that meets the stream past its gate waits
for it up to 5 s inside its own tick, and the planning lane tries again at its
next tick. Each wait is logged at `INFO`, naming the gate, for example
`gate=scanner_lag required=12 scanner_lag=15`; the other gates are
`scanner_stale`, `halted`, `scanner_error` and `unprovisioned`, with the
checkpoint's `last_error` where it has one, and `unread` when the checkpoint
could not be read. `gate=none` means every clause
holds again: the lane's own check of its evidence against the reference block
refused (a rewind inside the count, or a balance that moved while it was read),
or the stream caught up as it was read. Neither the wait nor giving up fails
the lane, so a stream that stays behind shows here and in
**ScannerStreamStalled**, not in **LaneFailingEveryCycle**. On Tron, Solana,
XRPL and Bitcoin a payout the stream holds back is logged at `INFO` each tick
as `a payout waits for the scanner` with its `lane` and `network_id`. A Solana
payout also waits, uncharged, as `a payout waits for the scanner's next block to
sign under` while the stream's last good step is more than 15 s old (after a
restart, or while it reads a slow block): its newest blockhash may be one the
cluster no longer takes. A sweep
reservation it holds back, on any family, as `sweep reservation waits for the
scanner`, and a Tron, Solana or XRPL sweep leg as `sweep execution waits for
the scanner`, each with its `network_ids`.

```sql
SELECT blockchain_id, stream, observed_position - (next_position - 1) AS lag_blocks,
       clock_timestamp() - node_heads_observed_at AS since_heads, last_error
  FROM chain_sync_checkpoints
 WHERE halted_at IS NULL
 ORDER BY lag_blocks DESC NULLS LAST;
```

1. `last_error = 'evm_node_state_unavailable'` or
   `'evm_node_history_unavailable'`: the node no longer holds the state the
   next block's trace needs, or its receipts; `'evm_node_slower_than_run'`: it
   cannot read the next block inside the live scanner's 8 s run;
   `'evm_node_trace_failed'`: it served the next block and its receipts, not
   its trace; `'evm_node_response_too_large'`: it answered the next block or
   its receipts with more than 256 MiB, which no block below some 280M gas
   holds. The scanner waits on that block and never skips it; see "A
   scanner waiting on its node" in
   [canonical-evm-runtime-provisioning.md](canonical-evm-runtime-provisioning.md),
   its `fiatless reanchor` section when no reachable node serves the gap, and
   "A block its node cannot trace" when no node traces the block.
   On Solana, `'solana_node_history_unavailable'`: the node, or one backend
   behind a pooled URL, does not hold the next slot. A slot counts as empty only
   when the next block the node lists names a parent below it; a node pruned past
   the slot, or restarted from a snapshot above it, lists later blocks as if the
   slot were empty, and their parents give it away. `task_health.last_error`
   names the slot, the block the node listed and that block's parent. A pool
   often answers from a backend that holds the slot at the next cycle, and the
   stream then moves on by itself. If it lasts, point `SOLANA_NODE_URL` at a node
   whose `getFirstAvailableBlock` is at or below `next_position`: an RPC with
   long-term (BigTable) storage, or your own node with a ledger that reaches back
   that far, and recreate the `api` (`docker compose --env-file
   /path/to/operator.env -f compose.yml up -d --force-recreate api`; a `restart`
   or a plain `up -d` can keep the old value). Do not move `next_position` by hand. A reorg walk
   that meets such a node waits the same way, as `'read_reorg_ancestor_failed'`,
   its `task_health.last_error` naming the slot and `SOLANA_NODE_URL`.
   `'bitcoin_node_response_too_large'`, `'solana_node_response_too_large'`,
   `'tron_node_response_too_large'` and `'xrpl_node_response_too_large'`: the
   node answered the next block with something no valid block holds, so the
   node or a proxy in front of it is likely broken. Bitcoin, Solana and XRPL
   blocks are read a transaction at a time, and a block of any size the
   protocol allows is read: the refusal is one transaction (on Bitcoin one
   input or output) larger than any valid one, more transactions than a block
   can hold, on XRPL one transaction listing more affected ledger entries than
   any metadata holds, or on Bitcoin one transaction of more inputs and outputs
   than a block can hold. On Tron it is a block or its transaction info past
   256 MiB, one listing more entries than its size holds in any valid answer,
   or a contract larger than the 500 KiB java-tron takes in a transaction.
   Point `BITCOIN_NODE_URL`, `SOLANA_NODE_URL`, `TRON_NODE_ADDRESS` or
   `XRPL_NODE_URL` at another node and recreate the `api` as above; if a
   healthy node answers the same, report it. On XRPL, `'decode_failed'` with
   `task_health.last_error` naming a `classic address`, or `'read_block_failed'`
   with it saying `AffectedNodes is listed twice`: the node answered the next
   ledger with something rippled never prints (an account with a character
   outside base58 or in another spelling, or one transaction's affected entries
   listed twice), so it or a proxy in front of it is broken.
   The stream waits on that ledger and reads nothing past it; point
   `XRPL_NODE_URL` at another node and recreate the `api` as above.
   `'bitcoin_node_block_unproven'`: the node answered the next block with one
   that does not prove itself, so the network never made it. Each block read
   is checked without trusting the node: its header must hash to the hash the
   node named, meet the target its bits name, and keep its parent's bits
   inside a retarget period (at most a fourth of the work at a retarget); its
   transactions' bytes must hash to their txids and their txids to the
   header's merkle root, and outputs are read from those bytes.
   `task_health.last_error` names which check failed. The node, or a proxy or
   a hop in front of it, is broken or lying: point `BITCOIN_NODE_URL` at a
   node you trust, over TLS or on your own network, and recreate the `api` as
   above. The stream resumes at the block it stopped on. A history read that
   meets such a block fails its wallet's job as
   `history_bitcoin_malformed_observation`: once the node is fixed, run
   `fiatless history-resume` for each wallet `fiatless history` lists as
   failed.
   `'solana_node_answer_malformed'`: the node answered getBlock with an error
   or a second result after the block, which JSON-RPC forbids, or with a block
   that carries no transaction list, a null one or two, where Agave sends
   exactly one (`[]` for a block of none), so a proxy or pool in front of the
   node is broken. The block's transactions are never counted twice, and a
   block is never taken as empty because its list went missing: the read ends
   there and the same block is read again at the next cycle. Point
   `SOLANA_NODE_URL` at another node and recreate the `api` as above.
   `'solana_node_height_discontinuous'`: the node gave the next block a
   `blockHeight` other than its parent's plus one, or none after a parent that
   had one. Each produced block adds exactly one height, and payouts and sweeps
   count a blockhash's age in the heights the scanner stored, so it takes no
   height a node did not earn block by block; `task_health.last_error` names
   both heights. The scanner reads the same slot again every cycle and never
   skips it. A pool often answers from a sound backend at the next cycle; if it
   lasts, point `SOLANA_NODE_URL` at another node and recreate the `api` as
   above.
   `'solana_node_slower_than_lease'`: no block finished inside the Solana
   scanner's 90 s lease, so the node, or the link to it, cannot deliver the next
   block in time. The scanner reads the same block again every cycle and never
   skips it. The largest block the protocol allows is about 5 GB of JSON in the
   rendering the scanner reads: at 1 Gbit/s that alone takes about 40 s, and a
   slower link never finishes it. The `api` decodes it on four cores in about
   20 s, so a host without four free cores can also be the cause. Point
   `SOLANA_NODE_URL` at a node on the same host or network as the `api` (your
   own RPC node), give the `api` its cores, recreate the `api` as above, and the
   stream resumes at the block it stopped on.
2. Throughput: the chain makes blocks faster than the stream reads them within
   its node's request budget (`*_RPS`, and on EVM `*_SCANNER_PREFETCH_DEPTH`).
   Raise it within the provider's limit and recreate the `api` as above;
   section 5A of the same runbook gives the rate each network needs. On Solana
   the stream costs one `getBlock` a block and about one `getLatestBlockhash` a
   second for its head. Mainnet makes about 2.5 blocks a second and devnet about
   4.2, so `SOLANA_RPS` must stay above about 5.5 on devnet and 3.5 on mainnet,
   with room to catch up after an outage: against a node answering `getBlock`
   in 0.3 to 1 s it caught up from 600 blocks behind at about 9 blocks a second
   with `SOLANA_RPS` 40, and at about 4 under a cap of 6 `getBlock` a second. A
   provider's cap per method binds whatever `SOLANA_RPS` says: set `SOLANA_RPS`
   at or below the plan's `getBlock` cap, because past a cap the node answers
   429 with a `Retry-After` that stops every call until it ends (at 10 under a
   cap of 6 the stream fell behind devnet; at 6 it kept pace), and the public
   devnet node allows 6 in 10 s, about 0.6 blocks a second, far below the
   cluster's rate. The stream
   waits out a `Retry-After` without failing a run; a pause that outlasts what
   is left of the run (45 s) fails it, the checkpoint's `last_error` reading
   `read_heads_failed` or `read_block_failed` and `task_health.last_error`
   `the Solana node asked, with a 429's Retry-After, not to be called before
   <time>`, until the pause ends. Point `SOLANA_NODE_URL` at a plan that covers
   the cluster's rate. These figures are the stream's alone. `SOLANA_RPS` is
   each Solana client's own rate, and the history lane has its own client
   reading `getBlock` too: beside a second client making 2 `getBlock` a second
   under the same cap of 6, the stream read 2.65 of devnet's 4.2 slots a second
   and fell behind, so while wallets' histories are walked keep the sum under
   the cap. Keeping pace is not enough for payouts: with Solana's one
   confirmation a payout is admitted only while the stream sits at its node's
   head. Against a paced test node (2026-11-21, one slot in 25 skipped), a node
   answering `getBlock` in 50-150 ms at mainnet's pace admitted payouts 85% of
   the time; 150-400 ms at devnet's pace, 14%; 0.3-1 s at mainnet's pace under
   a cap of 6, 2%, though the stream kept pace, 1 to 5 slots behind. A node
   that answers a block well inside a slot, your own on the same host or
   network, keeps Solana payouts flowing.
3. A long restart or outage leaves a backlog the stream drains by itself;
   `lag_blocks` falls while it does.

Never move `next_position` by hand: the blocks it skips carry deposits.

Neither gauge sees a node that serves a frozen head: the stream sits at that
head with both at 0. When payouts stop landing (**PayoutNotOnChain**), compare
`observed_position` with a public explorer.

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
zero after two clean cycles in a row and the alert clears itself. A Tron live
lane failing with `tron_contract_unreadable` is no dependency fault: follow
"A Tron contract the scanner cannot read" in
[halted-chain-recovery.md](halted-chain-recovery.md). A Solana live lane failing
with `solana_transaction_unreadable` may be one, a node that mangles its
answers: follow "A Solana transaction the scanner cannot read" there. A live
lane whose `task_health.last_error` begins `task panic:` met a node answer its
decoder does not survive; it fails that lane's runs alone, never the process.
Point the network's node setting at another node and recreate the `api`; if a
healthy node answers the same, report it with the `task panic recovered` log
line, which carries the stack. An EVM
live lane whose `task_health.last_error` begins `the trace of the next block`
asks for that trace again only after a pause once it failed twice in a row,
and the runs between record a heartbeat, so its count grows once per try:
follow "A block its node cannot trace" in
[canonical-evm-runtime-provisioning.md](canonical-evm-runtime-provisioning.md).
An EVM withdrawal-recovery lane failing with `invalid durable EVM
prepared-attempt evidence: withdrawal <id>` holds a payout whose signed attempt,
nonce and holds contradict each other: it changes none of them and passes over
that payout, so every other payout still recovers. However many there are, a
cycle passes over a bounded number and the next resumes after the last of them,
so each is named again within a few cycles. Keep that payout for an engineer.

The count is the same with any number of replicas. A scanner's live lane runs
on every replica, and the run that finds another replica holding the stream's
lease records a heartbeat, not a clean cycle (see **Before anything else**),
so a node that fails whichever replica holds the lease still adds one failure
per held cycle.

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
[production-deploy-and-rollback.md](production-deploy-and-rollback.md)). A
network provisioned before reads last, on every chain but Bitcoin, the block
its scanner stopped at: a node that stops answering only there is composed
after its 30 s, not left out, and its lanes then fail every cycle until it
answers (**LaneFailingEveryCycle**, and **ScannerStreamStalled** if it stays
silent). If calls still time out a minute after the change, fresh
connections fail too: compare a request to an HTTP node from inside the api
container with one from the host:

```
docker compose exec api wget -q -T 10 -O /dev/null <node URL>
```

No output, or an HTTP error such as `server returned error: HTTP/1.1 405`,
shows the path works; `download timed out` after 10 s shows it does not. Only
the container failing: recreate it (`up -d --force-recreate api`, as
[production-deploy-and-rollback.md](production-deploy-and-rollback.md) starts
it). Both failing: fix the host's network; no restart helps. A BSC stream the
stall left past its node's state window (about 56 s on the testnet data seed)
waits on `evm_node_state_unavailable`: see **ScannerBehindHead**.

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

A `-sweep-broadcast` lane on any family, or a `-sweep-planning` or
`-sweep-reserve` lane on Tron, Solana or XRPL, whose `last_error` is `EVM sweep
canonical checkpoint is temporarily unavailable` found its network's scanner as
many blocks behind its node as the
confirmation count, or fenced for a reorg, stale, halted or failing
(**ScannerBehindHead**), or rewound inside the count below a block a wallet was
read at, or confirmed a transfer of a wallet while it was being read or
planned. It heals by itself at the first cycle after the stream is back inside
the count, or past that block again, or on the scanner's next block, and spends
no session or item attempt meanwhile: a page held back returns its session to
the queue with its claim refunded, and a wallet is not tried. A leg already
claimed waits under its own two-minute lease for up to half of it. Past that
the claim is spent, one of the leg's 20, and the leg is claimed again once that
lease expires, up to a minute after the stream is back. An EVM leg that such a
rewind catches after it is signed and before it is sent is refused unsent; the
reconciliation lane sends those bytes once the scanner is past the leg's
evidence again, and spends none of the case's attempts meanwhile. While an EVM
leg waits, its replica sends no other EVM network's leg. A gas top-up whose
claim misses twice ends its plan as `plan_expired_unsigned`, and a leg out of
claims ends it as `preparation_attempts_exhausted`; either way the next session
plans the wallet again (**ConsolidationSessionsNotDraining**). On Tron, Solana
and XRPL a `-sweep-expiry` cycle fails the same way when the scanner stops
being healthy between the lane finding that a sent leg's window has closed and
its ending that leg: the leg stays as it is, and a later cycle ends it once the
scanner is back. Only a halt needs a human (**ScannerHalted**). An item
already skipped as `reservation_attempts_exhausted` with `failure_code =
planning_authority_unavailable` needs nothing either: the next session enrols
its wallet again. The EVM `-sweep-planning` and `-sweep-reserve` lanes do not
fail on it: they name the gate at `INFO` and try again inside the tick or at
the next one (**ScannerBehindHead**).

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
longer retried: it is set aside (**LaneItemSetAside**), this alert clears, and after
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
**OutboundReorgCasesOpen**), records it beside its audit event, and keeps it.
A shortfall the treasury has no `wallets` row to name
(`a payout's shortfall has no treasury wallet to name it at`) also settles on a
delivered ruling. A ruling on a payout that was set aside also ends its
set-aside case, so its lane settles it on the next cycle with no **Retry**.
Find the items:

```sql
SELECT id, blockchain_id, status, last_error_at FROM withdrawals
 WHERE last_error = 'settlement_refused' AND status IN ('broadcast', 'confirming');
SELECT id, blockchain_id, kind, metadata ->> 'settlement_refused_at' AS refused_at
  FROM evm_sweep_leg_executions
 WHERE status = 'broadcast' AND metadata ? 'settlement_refused_at';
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
and its failures still reach `task_health` and **LaneFailingEveryCycle**.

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
   check that the network's custody reader runs (**LaneFailingEveryCycle**).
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
SELECT blockchain_id, chain_asset_id, address, kept.confirmed AS kept, summed.confirmed AS effects
  FROM (SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, sum(effect.amount) AS confirmed
          FROM public.chain_effects AS effect
          JOIN public.chain_events AS event
            ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
         WHERE effect.kind IN ('balance_delta', 'fee') AND event.status = 'canonical'
           AND event.finality IN ('confirmed', 'finalized') AND event.block_position IS NOT NULL
         GROUP BY 1, 2, 3) AS summed
  FULL JOIN public.chain_address_balances AS kept USING (blockchain_id, chain_asset_id, address)
 WHERE COALESCE(kept.confirmed, 0) <> COALESCE(summed.confirmed, 0);
```

```sql
-- Treasuries whose kept count is not the sum of their postings
WITH RECURSIVE roots AS (
    SELECT root.id, root.blockchain_id, root.chain_asset_id
      FROM public.project_asset_postings AS root
      LEFT JOIN public.chain_effects AS effect ON effect.id = root.chain_effect_id
      LEFT JOIN public.wallet_meta AS meta ON meta.blockchain_id = root.blockchain_id
      LEFT JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = root.blockchain_id
     WHERE root.reverses_posting_id IS NULL
       AND NOT EXISTS (SELECT 1 FROM public.deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
       AND (root.source_type <> 'chain_effect'
            OR (runtime.blockchain_id IS NOT NULL
                AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(meta.main_wallet)
                                          ELSE meta.main_wallet END))
), chain AS (
    SELECT roots.blockchain_id, roots.chain_asset_id, posting.id, posting.direction, posting.amount
      FROM roots JOIN public.project_asset_postings AS posting ON posting.id = roots.id
    UNION ALL
    SELECT chain.blockchain_id, chain.chain_asset_id, reversal.id, reversal.direction, reversal.amount
      FROM chain JOIN public.project_asset_postings AS reversal ON reversal.reverses_posting_id = chain.id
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
           SELECT 1 FROM public.project_asset_postings AS settled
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
      FROM public.evm_sweep_signed_transaction_intents AS intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
     WHERE NOT EXISTS (SELECT 1 FROM public.evm_sweep_transaction_links AS link
                        WHERE link.chain_transaction_id = landed.id)
    UNION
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
     WHERE NOT EXISTS (SELECT 1 FROM public.project_chain_transaction_roles AS visible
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

A row is a defect: save the output and report it. Then rebuild the totals from
the history as the schema owner (the role migrations run as). It holds every
effect, event and posting write until it commits, which takes about as long as
migration 138 took (nothing else writes a total):

```sql
BEGIN;
LOCK TABLE public.chain_events, public.chain_effects, public.project_asset_postings,
           public.deposit_gap_incidents, public.wallet_meta, public.chain_runtime_identities
    IN SHARE ROW EXCLUSIVE MODE;
ALTER TABLE public.chain_address_balances DISABLE TRIGGER chain_address_balances_follow_effects;
ALTER TABLE public.treasury_posted_balances DISABLE TRIGGER treasury_posted_balances_follow_postings;
UPDATE public.chain_address_balances SET confirmed = 0 WHERE confirmed <> 0;
INSERT INTO public.chain_address_balances AS balance (blockchain_id, chain_asset_id, address, confirmed)
SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, sum(effect.amount)
  FROM public.chain_effects AS effect
  JOIN public.chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
 WHERE effect.kind IN ('balance_delta', 'fee') AND event.status = 'canonical'
   AND event.finality IN ('confirmed', 'finalized') AND event.block_position IS NOT NULL
 GROUP BY 1, 2, 3
    ON CONFLICT (blockchain_id, chain_asset_id, address) DO UPDATE SET confirmed = EXCLUDED.confirmed;
SELECT public.recount_treasury_posted_balances(id) FROM public.blockchains;
ALTER TABLE public.treasury_posted_balances ENABLE TRIGGER treasury_posted_balances_follow_postings;
ALTER TABLE public.chain_address_balances ENABLE TRIGGER chain_address_balances_follow_effects;
COMMIT;
```

A row from the landing or movement checks is rebuilt the same way, as the
schema owner. It holds every transaction, intent, posting, link, effect, event
and wallet write until it commits, about as long as migration 143 took:

```sql
BEGIN;
LOCK TABLE public.evm_sweep_sessions, public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_transaction_links, public.bitcoin_sweep_intents,
           public.bitcoin_sweep_transaction_links, public.chain_transactions, public.chain_events,
           public.chain_effects, public.project_asset_postings, public.signed_transaction_intents,
           public.project_chain_transaction_roles, public.wallet_meta, public.chain_runtime_identities,
           public.wallets
    IN SHARE ROW EXCLUSIVE MODE;
ALTER TABLE public.unsettled_payout_landings DISABLE TRIGGER unsettled_payout_landings_follow_landings;
ALTER TABLE public.unlinked_sweep_landings DISABLE TRIGGER unlinked_sweep_landings_follow_landings;
ALTER TABLE public.wallet_movements DISABLE TRIGGER wallet_movements_follow_effects;
DELETE FROM public.unsettled_payout_landings;
DELETE FROM public.unlinked_sweep_landings;
SELECT public.refresh_landings(ARRAY(
    SELECT landed.id
      FROM public.signed_transaction_intents AS intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
    UNION
    SELECT landed.id
      FROM public.evm_sweep_signed_transaction_intents AS intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
    UNION
    SELECT landed.id
      FROM public.bitcoin_sweep_intents AS intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.txid));
DELETE FROM public.wallet_movements;
SELECT public.recount_wallet_movements_of_wallets(ARRAY(SELECT id FROM public.wallets));
ALTER TABLE public.wallet_movements ENABLE TRIGGER wallet_movements_follow_effects;
ALTER TABLE public.unlinked_sweep_landings ENABLE TRIGGER unlinked_sweep_landings_follow_landings;
ALTER TABLE public.unsettled_payout_landings ENABLE TRIGGER unsettled_payout_landings_follow_landings;
COMMIT;
```

The checks then list none, and the next evaluation settles on the totals.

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

### LaneMakingNoProgress

A lane has owed work on a network for two hours and finished none of it, while
its heartbeat may look perfect. `fiatless_lane_stalled_seconds{lane,
network_id}` counts from the later of two moments: when the lane's oldest owed
item there was created, and when it last finished one. A lane that owes nothing
has no series, and any finish restarts the clock: one item stuck behind a lane
that keeps finishing others pages elsewhere (**PayoutNotOnChain**,
**DepositsNotSwept**, the reconciliation alerts).

| Lane | Owes | Finishes | Look at |
| --- | --- | --- | --- |
| `payouts` | payouts queued, signing, broadcast or confirming | one confirmed, failed or cancelled | **WithdrawalsNotLeavingTheQueue**, **PayoutNotOnChain** |
| `confirmations` | transactions in a block, detected or confirming | one confirmed | **ScannerBehindHead**, **ScannerHalted**, the network's confirmation lane in `task_health` |
| `sweeps` | sweep items queued or reserved | one settled | **ConsolidationSessionsNotDraining**, the sweep reconciliation and reorg alerts |
| `history` | history jobs pending or retry | one completed | **WalletHistoryNeverCompletes** (a job waiting in `retry` names why in its own `last_error`; a wait fails no task), **HistoryBackfillJobsDead**, a node fault in `task_health.last_error` |

The lane resumes by itself once its cause is fixed, and the alert clears at its
next finish. Bitcoin consolidation runs are not counted here; they page as
**BitcoinConsolidationStalled**.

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
is enrolled and resumed as usual (see `listing-a-token.md`). A wallet used
before Fiatless is not a fault to fix: see **UsedBeforeFiatless** below.

A `pending` wallet whose `history_enrollment_error` names
`history_<family>_node_unavailable` waits for its network's node to answer
the freshness probe; it is asked again every pass and charged nothing.

### UsedBeforeFiatless

A deposit wallet is swept automatically only if its address was fresh when
Fiatless created it. Every family but EVM checks this with one read of its
own node, in the history task's pass, never inside `POST /wallets`, and judges
the address at its creation floor (the scanner's position when the wallet was
created), so the customer's first deposit, which activates or funds the
address after that point, never counts against it:

| Family | Fresh at the floor | Read |
|---|---|---|
| EVM | nonce 0, no code, the balance the ledger credits (`history_evm_node_state_*`) | the node-state job |
| Tron | no account, or one java-tron stamps with a time at or after the floor block's | `GetAccount`, the floor block |
| XRPL | no account now, or none in the floor ledger | `account_info` twice |
| Bitcoin | no confirmed transaction at or below the floor | the Esplora index (`BITCOIN_HISTORY_INDEX_URL`) |
| Solana | no signature at or below the floor, and no account no listed signature explains | `getSignaturesForAddress`, `getBalance` |

Any other address fails with `history_address_used_before` (EVM: its own
codes) and the console shows it as **Used before Fiatless**. Its deposits are
credited as any other; it is never swept automatically, and `history-resume`
refuses it, because the activity at its floor does not go away. A wallet with
no creation floor is judged the same. An operator decides:

- move its coins with the key, outside Fiatless, or leave them; the treasury
  Count covers a balance that reaches the treasury;
- give the customer a new address: an install that started on a seed with
  used addresses keeps handing them out, so raise `wallet_meta.last_index`
  past the used indexes, or move to a fresh seed.

```sql
SELECT id, blockchain_id, external_id, history_sync_failure_code, history_enrollment_error
  FROM deposit_wallets
 WHERE status = 'active' AND history_sync_failure_code IN
       ('history_address_used_before', 'history_evm_node_state_nonce_nonzero',
        'history_evm_node_state_code_present', 'history_evm_node_state_balance_mismatch');
```

The check is sound only for keys nobody else ever held. It cannot see an
allowance granted by a signed permit (EIP-2612, or a TRC-20 with the same
permit): the spender submits the signature, so the owner's nonce stays 0 and
a Tron account stays unactivated. On Solana it trusts the node's address
index: a node whose index is pruned shows no old signatures, so a reused
address that still holds an old account and received again before its first
check reads as fresh; run Solana against a node with full address-index
retention. The treasury is outside the rule: its history is walked, and the
same standing-permission risk applies to it.

`history_bitcoin_response_too_large`, `history_evm_response_too_large`,
`history_solana_response_too_large`, `history_tron_response_too_large` and
`history_xrpl_response_too_large` are an answer larger than the history
reader takes, or an index page listing more rows than it was asked for,
refused by name rather than cut into malformed JSON. The same read would be
refused again, so the wallet fails at once instead of spending its attempts.
An Esplora page, XRPL's `account_tx` pages, and a Bitcoin, Solana or XRPL
node's block or ledger, are read a transaction at a time, so only a value no
valid answer holds is refused (past 256 MiB in an Esplora row, 64 MiB in an
XRPL transaction or a Bitcoin input or output, 1 MiB in a Solana transaction),
or an `account_tx` page of more than 1,000 transactions; a Tronscan
transaction page and a Tron node's block or transaction info are refused past
256 MiB, far above any answer about standard transactions, and a Tron node's
also when it lists more entries than its size holds in any valid answer or a
contract larger than a transaction; a Tronscan
page is refused when it lists more rows than were asked for, and an EVM node's
transaction or receipt past the client's ceiling. So the
node, the index or a proxy in front of it is broken:
point `BITCOIN_NODE_URL`, `BITCOIN_HISTORY_INDEX_URL`, `SOLANA_NODE_URL`,
`TRON_NODE_ADDRESS`, `TRONSCAN_BASE_URL`, `XRPL_NODE_URL` or the EVM network's
node URL, whichever the code's family reads, at another one, recreate the
`api`, then run `fiatless history-resume` for the wallet.

A `running` wallet whose job is in `retry` (`fiatless history` counts it under
`RETRYING`) names its last failed read in the job's `last_error`:

```sql
SELECT blockchain_id, attempt_count, max_attempts, last_error_at, last_error
  FROM history_backfill_jobs WHERE status = 'retry'
 ORDER BY last_error_at DESC LIMIT 20;
```

A `*_provider_unavailable` whose `last_error` says `the provider stopped sending
its answer midway` is an index or node that went silent for 30 s (2 minutes
for a Bitcoin node) in the middle of an answer. A read that keeps receiving
runs on to the end of its attempt, however long its answer; only one that
receives nothing for that long is cut off. It is retried like any outage; if
it repeats, check the provider and the link to it.

`history_tron_provider_unavailable` naming `TRONSCAN_BASE_URL`, its host and
any HTTP status is Tronscan failing: a 401, 403, 429 or 5xx, DNS, TLS, or no
answer. `history_tron_index_behind_boundary` is Tronscan's index still below
the block a wallet's history stops at, and `history_tron_decoder_behind_revision`
a job frozen at a token listing this process has not adopted yet, which its
live scanner does on its next tick. None spends an attempt or fails a task
cycle: the wallet reads again at most five minutes apart and completes by
itself. Neither does `history_backfill_cancelled`, a read a restart or deploy
cut short. Fix `TRONSCAN_BASE_URL` or `TRONSCAN_API_KEY` if either is wrong and
recreate the `api`; otherwise wait the outage out.
`history_tron_tronscan_misconfigured` is Tronscan answering 404 or 400, a
`TRONSCAN_BASE_URL` that names no Tronscan API: it spends attempts. The same
`history_tron_provider_unavailable` without a host is a read past Tronscan,
usually the node at `TRON_NODE_ADDRESS`:
that spends attempts, and a wallet whose node cannot serve its range ends
`failed` for a decision.

`history_block_not_canonical` is a history page that read a block the live
scanner does not hold: a block a reorg replaced, or a height the scanner has
not read again since a rewind. The page writes nothing (a credit at such a
block could never be reversed) and spends no attempt; it is read again by
itself once the scanner settles. If it lasts, `last_error` names both blocks:
check the network's checkpoint for a `halt_reason`
([halted-chain-recovery.md](halted-chain-recovery.md)) and that its node
(`TRON_NODE_ADDRESS` or `<NETWORK>_NODE_URL`) answers from one fork, not a
pool whose backends disagree.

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

`last_error` names the read that spent the last attempt: `history backfill
failed with code history_backfill_attempts_exhausted: its last attempt failed
with code <code>`, then the setting and host where the code has one. Tronscan's
failures spend no attempt (see **WalletHistoryNeverCompletes**), so they never
end a job here, apart from `history_tron_tronscan_misconfigured`, a 404 or 400
from a wrong `TRONSCAN_BASE_URL`. Fix the cause, then run `fiatless history` and, for each wallet
it lists, `fiatless history-resume -wallet <id> -operator <you> -reason <why>`:
the history task enrolls the wallet again at a fresh boundary. A dead job
whose wallet has a newer generation is not counted, here or in `fiatless
history`'s `DEAD`, so the alert clears once the resumed wallets are enrolled
again, within a history task cycle.

### WithdrawalsNotLeavingTheQueue

Withdrawals are accepted but not claimed. Customer-visible.

1. Is the outbound lane heart-beating? If not, this is a lane alert, not a
   withdrawal one. Are payout sends held? `fiatless recovery-status` names an
   operator's hold (`hold-payout-sends`, for a planned backup; a restore of a
   backup taken under it brings it back), and each lane logs `a payout waits
   for an operator's hold on payout sends`. `release-payout-sends` ends it
   ([Holding payout sends](backup-restore-and-pitr.md#holding-payout-sends-for-a-planned-backup)).
2. Is the treasury funded? Withdrawals spend the treasury only, so a stalled
   consolidation lane starves them — see
   **ConsolidationSessionsNotDraining**. A Solana payout that waits with
   `last_error` `treasury_rent_exempt_minimum_insufficient` needs the
   treasury's SOL to cover the payout and its fee and still keep its
   rent-exempt minimum (0.00089088 SOL) and one consolidation's fee (two
   signatures), since the treasury pays the fee of every sweep. It waits
   unclaimed, spending no attempt. A treasury below that, or one that never
   held SOL, holds the network's sweeps too (**DepositsNotSwept**, item 12):
   send the treasury SOL and press **Count** for it on the console's Home page.
   On Bitcoin a coin a coinbase paid (a miner or pool paying the treasury)
   funds nothing, and is not in "Ready to pay out", until it is 100 blocks
   deep at the scanner's tip: the node refuses to spend it sooner. A payout
   only it would fund waits as `treasury_funds_insufficient` and spends no
   attempt. A Solana token payout that waits as `treasury_funds_insufficient`
   while the treasury holds the token in a second account
   (`spl-token accounts <mint> --owner <treasury address> -v` marks it `Aux`):
   payouts spend the treasury's associated token account only, but anyone can
   open another token account the treasury owns and pay into it, and the
   scanner credits that to the treasury. Move it into the associated account
   as **DepositsNotSwept** item 13 does, with the treasury's keypair as
   `--owner`; nothing is credited or debited.
3. Are they exhausted rather than queued? A withdrawal that spent every attempt
   is closed by the chain-neutral exhaustion lane; if that lane is down,
   nothing owns those rows. A Tron payout whose worker died mid-send is signed
   again once its send is proven absent, spending one attempt for that send;
   the attempt no worker recorded reads `send_outcome_unrecorded`. A Bitcoin
   payout whose worker died before it sent anything goes back to the queue at
   the lane's next cycle (`signing_lease_expired`), its last attempt too: then
   the exhaustion lane closes it, or, if it signed a version before, the lane
   parks it as an operator case.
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
   (`trust_line_unavailable`), and the EVM estimate, a Tron token transfer's
   simulations and the energy prices and token factor it is priced at
   (**PayoutsOverTheFeeLimit**), or the Solana, XRPL and Bitcoin dry run (item 9), including a
   price past the fee ceiling (`rpc_estimate_failed`). A dry run the node
   answers with "not now" waits the same way: Solana's cluster limits or an
   account in use, an XRPL `ter` or `tel` result (the fee under load, or
   `telCAN_NOT_QUEUE` when the node cannot apply it at once), and Bitcoin's fee
   floor, a full mempool, a replacement that pays too little, an unconfirmed
   chain or conflict that must clear, a coin the node has not seen yet
   (`missing-inputs`), a coinbase coin it still counts young (a lane node
   behind the scanner's: `premature-spend-of-coinbase`), a node still
   starting, or any error of the node's own
   (internal, database) rather than about the bytes or the request. A Bitcoin
   payout waits about ten minutes, the others about one. A coin the scanner saw
   another transaction spend waits until the UTXO ingester marks it spent, after
   the confirmation count, and the payout then takes other coins. A coin the
   node still calls missing six blocks after its first such answer (one twelve
   blocks old starts the wait again), with no spend the scanner saw, is gone,
   not unseen: that payout fails as `node_refuses_the_transfer` (item 9), and
   the coin stays in `bitcoin_utxos`, so report it as a defect. Fix the provider; a price past the ceiling
   waits until the fee falls or the ceiling is raised (on XRPL,
   `XRPL_OUTBOUND_FEE_DROPS` while the network's fee stays above it). An XRPL
   payout is not even claimed while the node's fee floor is above
   `XRPL_OUTBOUND_FEE_DROPS` (its `server_state`: the base fee times the load
   the node enforces, fee escalation included), since a payment under it is
   queued or refused and each window it missed would spend an attempt. It
   waits as `fee_below_node_floor`, spending no attempt; the log says once, at
   WARN, "the XRPL node's fee floor is above XRPL_OUTBOUND_FEE_DROPS: payouts
   wait, unclaimed and uncharged" with `fee_drops`, `floor_drops` and
   `next_step`, and at INFO once it is back under. To send meanwhile, raise
   `XRPL_OUTBOUND_FEE_DROPS` to at least `floor_drops` and recreate the `api`
   (`docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api`;
   a `restart` keeps the old environment file). A Tron token payout whose
   energy at today's price needs a fee limit above what this deployment may sign
   waits unsigned as `network_fee_above_limit`, spending no attempt: see
   **PayoutsOverTheFeeLimit**. What the
   node answers about the payout itself still spends the attempt: an unusable
   destination token account (one whose address only holds SOL someone sent it
   is not: the payout opens it, paying what its rent still lacks), an XRPL
   destination with no account
   (`trust_line_account_not_found`), an EVM transfer the node refuses to run
   other than by a token's revert, or whose gas passes the gas ceiling
   (`rpc_estimate_refused`). A JSON-RPC error body from `eth_estimateGas`
   counts as such an answer unless it is back-pressure (code -32005, -32007,
   -32603 or 429, or a message naming a rate or request limit, too many
   requests, a quota, capacity, or header not found), which waits as
   `rpc_estimate_failed`, refunded; a revert naming any of them is still the
   token's refusal.
   Back-pressure that arrives after the claim, before the payout is signed,
   spends no attempt either: on every network the scanner falling as many
   blocks behind as the confirmation count or opening its reorg fence
   (`canonical_checkpoint_unavailable`, see **ScannerBehindHead**), and on EVM,
   Tron and Bitcoin a reorg case freezing an account the payout draws on
   (`project_account_frozen`, see **OutboundReorgCasesOpen**). The payout goes
   out at the next claim once the scanner is back inside the count. On XRPL a
   payout also waits as `canonical_checkpoint_unavailable` while its node's
   validated ledger is more than 20 ledgers past the last ledger the scanner
   read, and a sweep leg waits the same way: a signed payment stays valid until
   the end of its ledger window, so a window starts no further from the scanner
   than that. The log says, at WARN, "an XRPL payout waits, uncharged, for the
   scanner to read up to its node's validated ledger" (a sweep leg: "an XRPL
   sweep leg waits for the scanner to read up to its node's validated ledger")
   with both ledgers. It goes out once the scanner catches up. If the scanner
   is at the network's head (compare `observed_position` with a public
   explorer), the node answers with a ledger the network does not have: point
   `XRPL_NODE_URL` at a node you trust and recreate the `api`. On Tron and
   Bitcoin, another replica's payout taking the treasury funds or coins this
   claim's gate counted (`treasury_funds_insufficient`) spends none either: the
   payout waits as one the treasury cannot fund.
   A cycle its time budget or a stop cut before signing finished spends no
   attempt on Bitcoin and XRPL: the payout goes back as `signing_interrupted`
   (a Bitcoin consolidation run goes back the same way). Seen on every cycle,
   the database answers slower than the lane's cycle: check its load and slow
   queries; the payout goes out once a cycle finishes. A signing that committed
   though its cycle never learned it keeps the payout `signing` until its lease
   lapses: a Bitcoin payout then sends those bytes again, and an XRPL one waits
   for their ledger window to close. An XRPL payout signed again at its
   sequence before the node's validated ledger moved would be the bytes it
   already holds: it waits as `validated_ledger_unchanged`, spending no
   attempt, and signs anew once the ledger moves. If it stays there, the node's
   ledger is stuck (its `server_info` `validated_ledger.seq` does not move):
   point `XRPL_NODE_URL` at a node that follows the network and recreate the
   `api`. A Solana payout signed under a blockhash another payout alike (the
   same destination, asset and amount) already signed under would be that
   payout's bytes: it waits as `blockhash_unavailable`, spending no attempt,
   and signs anew once the node's blockhash moves. If it stays there, the
   node's finalized blockhash does not move: point `SOLANA_NODE_URL` at a node
   that follows the cluster and recreate the `api`.
   An XRPL node that answers a payout's or a sweep's command with more than
   4 MiB (`last_error` reads `answered with more than 4 MiB`) is broken, or a
   proxy in front of it is: no answer to those commands comes near that. Point
   `XRPL_NODE_URL` at another node and recreate the `api`.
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
   `lsfGlobalFreeze` but `lsfDefaultRipple` in `Flags`, `TransferRate` absent
   or `1000000000`) before `approve-xrpl-issuer`. An issuer whose NoRipple sits
   on its side of both the treasury's and the destination's line (one without
   DefaultRipple when the lines were made) lets no payment ripple through it:
   the payout fails on its first attempt as `issuer_blocks_rippling`, and "Ready
   to pay out" reads 0 for the currency until a payout of it passes. NoRipple on
   one of the two lines does not block. The issuer clears it with a `TrustSet`
   carrying `tfClearNoRipple` on the line, and sets DefaultRipple for new ones.
   The issuer is read by its own account, so a pseudo-account issuer such as an
   AMM (`Sequence` 0) reads normally, and an issuer the node cannot read holds
   back that currency's payouts and no other.
7. On Tron or EVM, does a token refuse the transfer? Every TRC-20 payout is
   simulated from the treasury before it is signed (`TriggerConstantContract`),
   and every ERC-20 payout is estimated. A transfer that reverts, as USDT's or
   USDC's blacklist or pause makes it, or asserts, as Ethereum USDT's SafeMath
   does on a balance it cannot pay (geth answers `invalid opcode: INVALID`,
   reth and today's public providers `EVM error: InvalidFEOpcode`), fails on its
   first attempt, unsigned and burning no fee, once the lane has asked again.
   It reads the treasury's token balance at the head (on EVM at one canonical
   block, which answers every question after it): short of the amount (a spend
   that came after the lane's reading), the payout waits as one the treasury
   cannot fund (`treasury_funds_insufficient`), spending no attempt, and an
   unanswered read waits as `rpc_estimate_failed`. A treasury its issuer froze
   and emptied reads short too: check the token's blacklist before funding it,
   since USDT takes a transfer into an address it froze. With the amount there, the
   transfer is asked again: passing now (a refill landed in between), a Tron
   payout pays and an EVM payout waits one retry as `rpc_estimate_failed`.
   Refused again, the lane tries the treasury's transfer to itself: if
   that is refused too (on Tron only while the balance, read once more, still
   holds the amount; short, the payout waits as above), the issuer froze the
   treasury or paused the token, the
   payout fails as `token_refuses_the_treasury`, and "Ready to pay out" reads 0
   for that token (a row in `treasury_transfer_refusals`). Otherwise the token
   refused this destination or amount, the payout fails as
   `token_refuses_the_transfer`, and payable is unchanged. Settle it with the
   issuer, then send a new payout: the first one that simulates cleanly clears
   the row (on EVM only a refusal recorded before that payout was claimed; a
   newer one stands for the next). The sweep lane asks the token the
   treasury's own transfer as well,
   before it plans any sweep of it, so the same freeze or pause holds that
   token's sweeps, uncharged and named, instead of moving deposits into a
   frozen treasury (USDT refuses only its sender) or spending their attempts
   (**DepositsNotSwept**, item 8). A TRC-20 simulation passes only
   when the transfer returns true or
   logs the token's Transfer of its amount from the treasury to the destination:
   Tron USDT's transfer returns false when it succeeds, and logs that Transfer.
   One that returns false or nothing and logs no such Transfer moved nothing,
   and is refused like a revert. A payout still confirms only on its transfer
   (the treasury's debit and the destination's credit of its amount; see
   **LaneFailingEveryCycle**): one that moved none of its asset after all
   settles as `protocol_execution_failed` with its principal released, its fee
   posted and `payout.failed` sent. On EVM an ERC-20 that returns false is
   sent, since an estimate does not read the return, and settles the same way.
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
   each waits about ten minutes. A send still waiting on the node when its
   claim's 2-minute lease ends is recorded unanswered before anything goes out
   again (the log says "a Bitcoin payout send outlived its worker's lease"),
   and the next claim sends its bytes under an attempt of its own; whatever the
   slow worker hears back is dropped. Every new version first runs past the node's
   mempool (item 9): a first version under its floor waits unsigned, and a
   dearer one it will not take is never recorded, the dearest version it was
   given going out again instead. So an estimate that keeps rising under the
   node's floor runs nothing out. To push one the estimate never re-prices,
   raise `BITCOIN_OUTBOUND_MIN_FEE_RATE` above the payout's rate and recreate the
   `api` (`docker compose --env-file /path/to/operator.env -f compose.yml up -d
   --force-recreate api`; a `restart` keeps the old environment file); one
   whose coins or balance cannot pay more waits for the node's floor to fall.
   Anything else the node refuses about the bytes of a recorded version spends
   the attempt, and a payout out of attempts is parked (see
   **OutboundReconciliationNeedsAnOperator**).
9. On Solana, XRPL or Bitcoin, did the node refuse the payout? Each payout is
   run by the node before it is signed: Solana's `simulateTransaction` under its
   latest blockhash, XRPL's `simulate` (rippled 2.4 and later), and Bitcoin's
   `testmempoolaccept` of the version about to be recorded, which the node
   never relays. One the node would include and fail, or refuses outright (on
   Bitcoin a reject reason, or bytes it cannot decode or that break the
   network's rules), fails on its first attempt as `node_refuses_the_transfer`,
   unsigned and burning no fee. The node's answer (a Solana TransactionError, an
   XRPL engine result, Bitcoin's reject reason) is in the lane's warning "the
   node refuses a payout; it fails unsigned" with the payout's `withdrawal_id`,
   never in its `failure_message`, which the merchant reads. "Ready to pay out"
   then reads 0 for that asset (a row in `treasury_transfer_refusals`, which
   needs no custody reading) until a payout of it passes the dry run. When the
   answer is about this payout (a new account it would leave below rent, a
   dust output), send the next payout; otherwise settle the cause first. On
   XRPL an answer about the destination fails that payout alone, by a code
   that names the cause in its `failure_message` too, and leaves "Ready to pay
   out" as it was: `destination_account_below_reserve` (`tecNO_DST_INSUF_XRP`:
   the destination has no account, and a payment that creates one must carry
   at least the network's base reserve), `destination_account_not_found`
   (`tecNO_DST`), `destination_tag_required` (`tecDST_TAG_NEEDED`) and
   `destination_refuses_the_sender` (`tecNO_PERMISSION`: the destination takes
   payments only from senders it authorized). The merchant changes the payout
   and sends it again. A Bitcoin payout below its
   destination's dust limit never reaches the node: the API refuses it with
   `amount_below_dust_limit`, and one queued before that rule fails on its first
   claim with that code, unsigned, leaving "Ready to pay out" as it was. A dry run that finds the treasury
   short (Solana's lamports or token account, XRPL's XRP) waits for funds as a
   raced gate does, spending the attempt. A node without the method or one that
   withholds it (rippled before 2.4, an HTTP 403 from a proxy or from Bitcoin
   Core's `rpcwhitelist`), or one that will not take the request (on Bitcoin a
   parameter of the wrong value or type), leaves the payout to the checks above
   and the send, unchecked: Solana and Bitcoin log a warning, and such a payout
   clears no refusal. Allow the method on the node (add `testmempoolaccept` to
   the RPC user's `rpcwhitelist`) to restore the check. A Bitcoin dry run
   unanswered within 20 seconds is no answer (item 5).
10. Can the payout never be paid? One its lane set aside (**LaneItemSetAside**),
   such as a payout of a token no longer enabled for withdrawals, or a queued
   one requested more than an hour ago, such as an XRPL payout whose issuer's
   account cannot be read, is failed by a person once its cause cannot be fixed.
   The hour counts from the request, not from the payout's last return to the
   queue, so the door also takes one its lane put back moments ago and would
   still pay (`last_error` says why it went back, such as
   `expired_without_inclusion`). Press **Fail payout…** beside a set-aside payout under Needs
   attention on Home, or on the payout's own page an hour after it was
   requested (the door needs `withdrawals.fail`, which no seeded role holds), or
   run:

   ```
   fiatless fail-payout -withdrawal <id> -operator <name> -reason "<why it can never be paid>"
   ```

   It fails as `failed_by_operator`: any holds go back to the project, its
   set-aside case ends and the merchant gets `payout.failed`, all audited
   under your name. Nothing is sent. The door refuses a payout that is not
   queued (`payout_not_queued`), one its lane has not set aside that was
   requested less than an hour ago (`payout_still_in_its_lane`), and one that
   signed a transaction that can still land (`signed_send_may_land`): a Tron, Solana or
   XRPL one until the chain is past its expiry, and a Bitcoin or EVM one always,
   since those stay with the payout's own case. While a point-in-time recovery
   is open it also refuses until the recovery shows the old database did not
   pay the payout (`recovery_not_settled`, and `transfer_pays_this_payout` with
   the `recovery-match-payout` command for one it did): see [Recovering after a
   restore](backup-restore-and-pitr.md#recovering-after-a-restore), step 2.
11. On EVM, does `last_error` say `treasury_nonce_drift`? The node reports a
    treasury nonce pending that the gateway never allocated, and the network's
    payouts wait for it, unclaimed and spending nothing: see
    **TreasuryNonceDrift**.
12. Does a payout the ledger covers fail `insufficient_balance`? The payout
    gates, a payout's check before it is signed, the reservations and the
    sends' solvency checks, the sweeps' fee gate and the treasury page read
    each ledger account's posted total from `project_asset_account_balances`,
    which the statement that posts keeps. This check lists every account
    whose total differs from its postings, and lists none unless something
    wrote past the schema's triggers:

    ```sql
    -- Ledger accounts whose posted total is not the sum of their postings
    SELECT account.id, account.blockchain_id, account.chain_asset_id,
           COALESCE(balance.posted, 0) AS posted_total, COALESCE(posted.total, 0) AS postings
      FROM project_asset_accounts AS account
      LEFT JOIN project_asset_account_balances AS balance ON balance.project_asset_account_id = account.id
     CROSS JOIN LATERAL (
           SELECT sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END) AS total
             FROM project_asset_postings AS posting
            WHERE posting.project_asset_account_id = account.id) AS posted
     WHERE COALESCE(balance.posted, 0) <> COALESCE(posted.total, 0);
    ```

    A row is a defect: save the output and report it. Then set each total
    back to its postings as the schema owner (the role migrations run as),
    which holds every posting write until it commits (nothing else writes a
    total):

    ```sql
    BEGIN;
    LOCK TABLE public.project_asset_postings IN SHARE ROW EXCLUSIVE MODE;
    ALTER TABLE public.project_asset_account_balances DISABLE TRIGGER project_asset_account_balances_follow_postings;
    INSERT INTO public.project_asset_account_balances AS balance (project_asset_account_id, posted)
    SELECT account.id, COALESCE((
               SELECT sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END)
                 FROM public.project_asset_postings AS posting
                WHERE posting.project_asset_account_id = account.id), 0)
      FROM public.project_asset_accounts AS account
        ON CONFLICT (project_asset_account_id) DO UPDATE SET posted = EXCLUDED.posted;
    ALTER TABLE public.project_asset_account_balances ENABLE TRIGGER project_asset_account_balances_follow_postings;
    COMMIT;
    ```

    The check then lists none. A payout that failed meanwhile stays failed:
    the merchant creates a new one.

### PayoutsOverTheFeeLimit

A Tron TRC-20 payout waits unsigned because the fee limit its transfer needs at
today's energy price is above what this deployment may sign.
`fiatless_withdrawals_over_the_fee_limit{network_id}` counts them. Before it
signs, the lane prices the payout: the dearer of its own simulation and the same
transfer into a fresh address (a recipient that empties its balance first is
written as a new holder), every opcode at the highest dynamic energy factor it
can be charged before the payout expires, a 64th more for a nested call, times
`getEnergyFee`. That factor is the token's own (`energy_factor` in the node's
`/wallet/getcontractinfo`, absent when 0) after one maintenance period's rise
(`getDynamicEnergyIncreaseFactor`), at most the chain's highest
(`getDynamicEnergyMaxFactor`); a transfer that calls another contract is priced
at the highest. A node that reports dynamic energy on (`getAllowDynamicEnergy`
1) but either factor as 0 or not at all is no answer: the payout waits as
`rpc_estimate_failed`, refunded, as it does when the node is down. Above
`TRON_OUTBOUND_FEE_LIMIT_SUN`, or above
its hold (that limit plus 400000 sun) less 400 bytes of bandwidth at today's price, it is
not signed: signed short, it would run out of energy, burn its whole limit and
fail. It waits in `queued` with `last_error` `network_fee_above_limit`, spending
no attempt and burning nothing, and is priced again at each retry, about every
30 seconds. When even a new holder's figure is past the limit, the whole token
is held by one row in `outbound_fee_limit_holds`, written again at each of the
claimed payout's retries and lapsing 10 minutes after the last: its other
payouts stay queued, unclaimed and unwritten, so payouts of other assets go out
meanwhile and only the claimed one asks the price each retry. Once a payout of
the token fits again, or a new holder's figure does while the claimed one's own
transfer costs more, the row is deleted and its payouts are claimed again,
oldest first. If the claimed one leaves the queue (failed by its own check, by
the door below or by the reaper), the row holds nothing and the token's next
payout is priced at its next cycle. A payout with every attempt spent
stays due, so the reaper fails it, and one waiting on the treasury
(`treasury_funds_insufficient`) keeps that reason. The merchant sees
`waiting_reason` `network_unavailable`, and the console's Payouts page says
"Waiting for the network fee to fall" on each of the token's queued payouts. The log
says once per token, at WARN, "a Tron token payout needs a fee limit above what
this deployment may sign at today's energy price" with `fee_limit_sun`,
`limit_sun`, `energy_price_sun` and `next_step`, and at INFO once one fits
again. Mainnet USDT, at the highest factor, needs 132,499 energy into a new
holder, 13.25 TRX at 100 sun an energy, so the 15 TRX default covers it up to
113 sun; USDD, at factor 0, needs 33,788 and is covered up to 443 sun. Tron's
energy price was 210 sun from September 2024 to August 2025 and 420 sun before
that.

1. Read the price: `getEnergyFee` in the node's `/wallet/getchainparameters`.
   Once it falls back, the claimed payout goes out at its next retry and the
   token's other payouts are claimed behind it.
2. To send meanwhile, raise `TRON_OUTBOUND_FEE_LIMIT_SUN` to at least the logged
   `fee_limit_sun` (each payout then holds it plus 400000 sun), then recreate
   the `api`
   (`docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api`;
   a `restart` keeps the old environment file). Every payout then holds the
   larger fee against the project's TRX balance and needs the treasury to hold
   it beside the payout: see **WithdrawalsNotLeavingTheQueue**, item 2.
3. To give one up instead, fail it with `fiatless fail-payout` once it was
   requested an hour ago (**WithdrawalsNotLeavingTheQueue**, item 10). It signed
   nothing, so the door takes it.

A Super Representative vote that raises the energy price, the highest factor or
its rise per period, and takes effect inside a payout's 60-second expiration,
can still run that one payout out of energy: it burns its fee limit, inside its
hold, and fails as `protocol_execution_failed`. The next payout is priced at the
new figures.

On Bitcoin the alert counts payouts the node prices above
`BITCOIN_OUTBOUND_MAX_FEE_RATE`: its `estimatesmartfee` at
`BITCOIN_OUTBOUND_CONFIRMATION_TARGET` blocks answered more. Every queued payout
of the network waits unclaimed with `last_error` `network_fee_above_limit`,
spending no attempt, and the merchant sees `waiting_reason`
`network_unavailable`; one waiting on the treasury keeps
`treasury_funds_insufficient`. Consolidations wait the same way. Neither lane
fails: the log says once, at WARN, "the node prices Bitcoin payouts above
BITCOIN_OUTBOUND_MAX_FEE_RATE", and at INFO once the estimate fits again, when
the payouts go out and lose the name.

1. A test network's estimate can stay far above what its blocks pay: signet
   asked about 2,000 sat/vB at every target up to 12 blocks while 2 sat/vB
   confirmed. Set `BITCOIN_OUTBOUND_CONFIRMATION_TARGET` to `144` there and
   recreate the `api` as in step 2 above.
2. On mainnet, wait for the estimate to fall, or raise
   `BITCOIN_OUTBOUND_MAX_FEE_RATE` to at least the logged estimate and recreate
   the `api`: every payout then pays that rate. Do not raise it on a node you
   do not trust; a node that inflates its estimate is what the ceiling stops.
3. To give one up instead, `fiatless fail-payout` takes it once it was
   requested an hour ago: it signed nothing.

### PayoutNotOnChain

A payout was broadcast more than an hour ago, it is still `broadcast` or
`confirming`, and no transaction it signed is in a block (a reverted one does
not count). `fiatless_withdrawal_unlanded_seconds{network_id}` is the oldest
such payout's age since its broadcast. Nothing else pages for an EVM payout
whose bytes the node keeps refusing: its lane does not fail, and no case opens
until its nonce is taken.

```sql
SELECT withdrawal.id, withdrawal.blockchain_id, withdrawal.status, withdrawal.tx_hash,
       withdrawal.broadcast_at, withdrawal.last_error
  FROM withdrawals AS withdrawal
 WHERE withdrawal.status IN ('broadcast', 'confirming')
   AND NOT EXISTS (
       SELECT 1 FROM chain_transactions AS landed
        WHERE landed.blockchain_id = withdrawal.blockchain_id AND landed.tx_hash = withdrawal.tx_hash
          AND landed.inclusion_position IS NOT NULL)
   AND NOT EXISTS (
       SELECT 1
         FROM signed_transaction_intents AS intent
         JOIN chain_transactions AS landed
           ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
        WHERE intent.withdrawal_id = withdrawal.id AND landed.inclusion_position IS NOT NULL)
 ORDER BY withdrawal.broadcast_at;
```

* **EVM.** The reconciliation task sends the payout's exact bytes again while a
  healthy node does not hold them, its nonce is unconsumed and the base fee is
  within its cap. A node that refuses them logs "the node refused an evicted
  EVM withdrawal's bytes" with its code and reason every cycle: remove the
  reason (for `insufficient funds`, fund the treasury) and the next send lands.
  A max fee below the base fee waits for the fee to fall. A payout whose nonce
  another transaction took is flagged `nonce_consumed_elsewhere`, and the
  consumed-nonce door fails it (**OutboundReconciliationNeedsAnOperator**). A
  payout signed above a nonce nothing fills never lands: the treasury's nonce
  at the latest block (`eth_getTransactionCount` at `latest`) stays below the
  payout's, and the lane sends its bytes again every cycle, or the node keeps
  them as a future transaction. Fill the gap below it, lowest nonce first:

  ```
  fiatless fill-nonce-gap -withdrawal <id> -nonce <n> -operator <name> -reason "<what you checked>"
  ```

  The door records your request, audited as
  `withdrawal.nonce_gap_fill_requested`, and the reconciliation task signs a
  zero-value transfer from the treasury to itself at that nonce, with the
  network's own signer, once it reads the treasury's nonce at the scanner's
  latest canonical block to be exactly that one. It records the bytes before
  it sends them, sends them again while no node holds them and that block
  shows the nonce empty, and marks the fill `filled` once the nonce is taken,
  by the fill or by anything else: the task reads it taken at the block the
  confirmation policy calls confirmed, keeps that answer in
  `evm_nonce_consumption_proofs`, and ends the fill once that block has sunk
  below the deepest reorg the scanner follows (`EVM_MAX_REORG_DEPTH`) while
  still canonical. A reorg above it can empty the nonce again, and the same
  bytes then go out again. The payout's own bytes
  land at the next nonce and settle as usual. The fill
  burns its fee from the treasury; on a network whose treasury the ledger
  counts, that fee posts as an outside outflow beside an `outside_outflow`
  treasury incident on the fill's hash, which you acknowledge as the fill's
  fee. The door refuses a nonce any payout or sweep
  of ours was ever signed at (its bytes may still land: that payout has its own
  exit), one not below the payout's own, and a second fill of the same nonce;
  the task refuses one that is no longer the empty nonce when it reads the
  chain (`nonce_already_taken`, `lower_nonce_empty`: request the lower one
  first). Read what happened with:

  ```sql
  SELECT id, nonce, status, refusal_code, tx_hash, requested_by, updated_at
    FROM evm_nonce_gap_fills
   WHERE withdrawal_id = '<withdrawal id>'
   ORDER BY nonce;
  ```
* **Tron, Solana and XRPL.** A signed send expires. Once its window has closed
  and the scanner has read every block that could hold it, the lane proves it
  absent and claims the payout again, or fails it once its attempts are spent,
  and this alert clears. A payout still here is waiting on that proof: is the
  scanner behind or halted (**ScannerBehindHead**, **ScannerHalted**), or is
  the payout lane not running?
* **Bitcoin.** A signed transaction never expires, and nothing sends a version
  the node accepted again. Ask the node for it (`bitcoin-cli getmempoolentry
  <txid>`). If the node dropped it, send the dearest version yourself
  (`bitcoin-cli sendrawtransaction <raw> 0`; the query is under
  **OutboundReconciliationNeedsAnOperator**): every version spends the same
  coins, so at most one confirms, and the lane settles whichever lands. One
  out of attempts is parked there as an operator case. A node that answers
  `bad-txns-inputs-missingorspent` lost a coin of the payout to another
  transaction: once the UTXO ingester records that spend, the payout is parked
  as `bitcoin_signed_coins_spent_elsewhere`, and its door is there too.

Nothing is released or re-signed by the alert; it clears once a version lands.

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
* `project_insolvent` or `project_account_frozen` — no node was ever given the
  payout's bytes, and for 30 minutes the send authorization refused them
  because the project's posted balance no longer covered its holds, or an
  account it draws on stayed frozen (see
  **OutboundReconciliationNotResolving**). The payout held its network's nonce
  lane all that time, so the case parks and the task sends the exact bytes, as
  for any parked case: the payout is paid over the shortfall, and settles
  as usual. Find what took the balance (a credit a reorg reversed, a failed
  payout re-included as succeeded, a fee charged past its hold), credit the
  project if it is owed, and resolve the case.

A flag moves nothing by itself, and the payout keeps its holds; it closes
itself if the exact bytes land.

On Bitcoin, `attention_reason_code` is `bitcoin_signed_attempts_exhausted`,
when the payout's attempts ran out (each version it signs spends one unless the
node refuses it on its fee floor or while it starts, and so does each send the
node refuses over its bytes), or
`bitcoin_signed_coins_spent_elsewhere`, when a confirmed transaction that is not
the payout's spent one of its coins; treat the second as an incident. A Bitcoin
transaction never expires, so neither releases anything: the payout keeps its
holds and coins, and the lane adopts any version of it that lands and settles
it as usual. Once you have established why the node refused the bytes and that
it now takes them, send the dearest version yourself with
`bitcoin-cli sendrawtransaction <raw> 0`. Every version spends the same coins,
so at most one can confirm, and the lane adopts it once the scanner records it;
then resolve the case as below.

A payout parked as `bitcoin_signed_coins_spent_elsewhere` can never land: every
version spends the coin that went to the other transaction, whose hash is the
coin's `bitcoin_utxos.spent_by_txid`. Check on chain whether this transaction
paid the payout's destination its amount. If it did, it is this payout: a
version a third party altered in flight (possible only from a legacy `p2pkh`
treasury), or the payout made by hand with the treasury key. Confirm the payout
on it:

```
fiatless settle-spent-payout -withdrawal <id> -spender-is-this-payout -operator <name> -reason "<what you checked>"
```

The payout ends `confirmed` on that transaction and the merchant gets
`payout.confirmed` (one that was queued gets `payout.broadcast` first).
The ledger counts that transaction's treasury movement once: the treasury
funding branch posted it already where it runs, a Count counted it if one read
the treasury at or above its block, and otherwise the door posts it as the
branch would. So both holds go back instead of posting the amount and fee
again, and the transaction's link to the payout keeps the branch from posting
it later. Any of its coins no transaction spent go back to the treasury, its
cases close, a reorg case too, all audited under your name. Acknowledge the
`reserved_input_spent` incident the branch raised for it
(**TreasuryIncidentsUnacknowledged**). Until you act, the payout's holds and
that debit both count against what the project can pay out. The door refuses
a payout no such transaction paid (`spender_not_proven_paid`), one a live
claim holds or that never signed (`payout_not_awaiting_its_coins`), and a
payout of another family (`payout_not_bitcoin`, naming its network): both
spent-coins doors are Bitcoin's.

If the transaction did not pay the destination, fail the payout:

```
fiatless fail-spent-payout -withdrawal <id> -spender-is-not-this-payout -operator <name> -reason "<what you checked>"
```

It fails as `coins_spent_elsewhere`: both holds go back to the project, any of
its coins no transaction spent go back to the treasury, its cases close, a
reorg case too, and the merchant gets `payout.failed`, all audited under
your name. The door refuses a payout with no signed version, or one that is
neither queued, broadcast nor left `signing` by a claim whose lease lapsed
(`payout_not_awaiting_its_coins`, as while a live claim holds it), and one with
no confirmed spend of its coins that is none of its versions and does not pay
its destination the amount (`coins_not_proven_spent_elsewhere`): the spend
counts once the UTXO ingester records it. It also refuses one such a spend
paid (`spender_paid_this_payout`): a paid payout is confirmed, never failed;
and a payout of another family (`payout_not_bitcoin`).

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
closes the case, and its set-aside mark if it had one, and nothing else: no hold
is released, the nonce stays the
payout's, and the payout stays in `signing`. Unless the case was parked on
invalid evidence, the lane keeps sending its exact bytes while the nonce is
unconsumed and settles the payout from canonical evidence once they land. A
payout that must not be paid ends only when another transaction takes its
nonce, through the door below.

A payout whose nonce was taken has one more exit, and it is a person's. The
reconciliation task reads the treasury's nonce at the block the chain's
confirmation policy calls confirmed, where a full node keeps state, for a
payout in reconciliation, one flagged `nonce_consumed_elsewhere`, or one whose
block a reorg took after settlement linked it (`confirming` with an open reorg
case), and records the node's answer in `evm_nonce_consumption_proofs`, with
the deepest reorg the scanner follows (`EVM_MAX_REORG_DEPTH`, 128 by default),
once it is past the payout's while the payout's own hash is not on chain. The
door accepts such a proof only once its block has sunk below that depth (with
a count, `max(count, depth + 1)` below the scanner's next block: about 26
minutes on Ethereum after the transaction that took the nonce mines) and is
still canonical; meanwhile the payout is not read again, and a rewind that
orphans the block lets the task read a fresh proof. A proof recorded before
this rule names no depth and is taken again. That proof moves nothing. With it,
fail the payout from the console's Reconciliation page, beside its case, once
you have checked on chain that the transaction which took the nonce is not this
payout: the door records your attestation of exactly that. The payout fails
with `nonce_consumed_elsewhere`, both of its holds go back to the project and
every open case closes, its reorg case too, which lifts that case's account
freeze, and its set-aside cases end; all of it audited under your name. The door refuses without the proof,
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

The send authorization's other refusals are named too, and none spends an
attempt. `canonical_send_not_admitted`: the payout's network, asset or signer
no longer admits a send (withdrawals disabled, an asset or chain switched off,
an allowlist revision not yet adopted); it waits until that is undone and
never parks, holding its network's other payouts behind its nonce meanwhile:
switch the asset back on. `project_insolvent`: the project's posted balance no longer covers
its holds. `project_account_frozen`: a reorg case froze an account the payout
draws on (**OutboundReorgCasesOpen**). The last two refuse only bytes no node
was ever given: a payout whose bytes a node had, even once, is sent again
whatever the ledger says, since refusing public bytes stops no one else from
sending them. Each waits for a credit or the thaw, then sends; after 30 minutes
of such refusals the case parks under the same code
(**OutboundReconciliationNeedsAnOperator**), so the payout holds its network's
nonce lane no longer than that.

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
receives `payout.failed`; a failed payout re-included as succeeded becomes
confirmed, its principal and any rent are charged again, even where the
project's balance no longer covers them, and the merchant receives
`payout.confirmed`. On every chain the outcome is what the transaction
moved: a success that moved none of the payout's asset is a failure here too,
and one its token skimmed confirms beside its `transfer_shortfall` incident. A
failed payout back as a success whose transfer is anything else is refused
every cycle (`<Family> principal settlement requires exact canonical paired
transfer effects` for that transaction), its case open and the network frozen,
until you rule on it with `fiatless settle-payout` (see
**LaneFailingEveryCycle**); the next cycle settles it as ruled and ends the
case. A re-inclusion reorganised out again before it confirms leaves the case as it was. On Tron, Solana and XRPL it also ends when
the lane proves the send absent (its window closed and the scanner read every
block that could hold it): in that transaction the lane requeues the payout, or
fails it once its attempts are spent, and the case records the proof's code as
`superseded_reason_code`. On EVM the consumed-nonce door above fails the payout
and ends its case with it. The proof ends only an unsettled payout's case by
itself. A settled Tron payout whose transaction a reorg took after its window
closed can never land again, and its network's payouts wait behind the freeze
until you end its case with the door below, once the same proof holds: until
then the door refuses with "the settled Tron payout's transaction is out of
the chain but may still land" and changes nothing. The door fails a confirmed
payout as `failed_by_operator` and the merchant receives `payout.failed`
(the merchant pays the customer with a new payout); a payout that had failed on
chain stays failed. Nothing is sent. The reversal of its settlement stands, so
what the payout charged the project is the project's again, as it is still the
treasury's on chain, and the network's payouts go on. On mainnet
`TRON_CANONICAL_CONFIRMATIONS` is at least Tron's solidification depth of 19,
so only a consensus failure reorganises a settled payout: record it in the
incident. A testnet with a lower count can see it after an ordinary fork.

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
and escalate it to whoever owns the deployment's funds.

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
settled by another version before the upgrade that ends it, one left open by
a payout requeued before the upgrade that added these exits, or the case of a
settled Tron payout whose transaction can land no more (above), you end with
the audited door:

```
fiatless supersede-reorg-case -case <id> -operator <name> -reason "<what you checked>"
```

It thaws the accounts only that case froze and leaves the payout what it holds,
so it still settles if its bytes land, except the settled Tron payout above,
which it fails, its audit row `withdrawal.failed_after_reorg` beside the case's.
The database refuses a settled payout's case (its reversed debits would become
spendable while its bytes can still land; only their reappearance ends it),
except that Tron payout's once it is proven absent and failed; it also refuses
a transaction back on chain and an EVM case whose nonce is not proven taken.

One settled case the door does end: the one whose transaction is back on chain
with the other outcome (failed where it had succeeded, or the reverse), for when
the confirmation lane reports an error for that transaction every cycle instead
of ending the case itself. The lane sets that transaction aside for the cycle,
even when the database refuses it only at commit, and confirms the network's
other transactions meanwhile. The door first re-debits what the reorg reversed,
so the payout keeps the status and the charges it settled with, then thaws the
network. No event tells the merchant: the payout's newest event stays
`payout.reorg_detected`, and `getPayout` shows the status it kept. The
chain now disagrees with that payout, so reconcile it by hand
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

### TreasuryNonceDrift

The node reports a treasury nonce pending above the next one the gateway
allocates (`evm_account_nonce_states.next_nonce`, 0 before the network's first
payout or top-up): the treasury key signed a transaction outside the gateway
that waits in the node's pool, or the provider answered a wrong pending count.
`fiatless_evm_treasury_nonce_drift{network_id}` is that pending nonce. A payout
signed above it could sit over a nonce nothing ever fills, and its live nonce
would stop every payout on the network, so the network's payouts wait,
unclaimed: no attempt is spent, `last_error` and the API's `waiting_reason` say
`treasury_nonce_drift`, and other networks go on. The payout lane refreshes the reading on every cycle while
payouts wait, and, while a point-in-time recovery is open, on every network whose scanner is current, where a drift
that no landed transaction explains holds the recovery
([Recovering after a restore](backup-restore-and-pitr.md#recovering-after-a-restore), step 4). The series goes once
the reading is 15 minutes old. For a
stale count at or below that next nonce (below), the series is the nonce the
confirmed block shows instead.

It ends without you, on a node that keeps state at the confirmed block (a full
node does). Once the outside transaction is mined, the lane reads the
treasury's nonce at the newest block below the deepest reorg the scanner
follows (see **OutboundReconciliationNeedsAnOperator**), on every cycle while
the payouts wait. A node that keeps state that deep (an archive node) answers
there and the payout adopts the nonce as soon as that answer equals the pending
count: it waits until the transaction is `EVM_MAX_REORG_DEPTH` + 1 blocks
deep (about 26 minutes on Ethereum, about a minute on BSC), and not at all for
an older one. A node without that state is asked at the block the confirmation
policy calls confirmed instead; its answer is kept in
`evm_nonce_consumption_proofs` and adopted once that block has sunk below that
depth while still canonical. Either adoption first reads the nonce at the
confirmed block too, and an answer there above the pending count holds the
payouts instead (below). The lane reads only while payouts wait, so on such a
node the first payout after an older outside transaction waits
`EVM_MAX_REORG_DEPTH` + 1 blocks less the confirmation count. On Ethereum, at
the default depth of 128, that is 65 blocks of 12 s, about 13 minutes, at the
approved mainnet count of 64, and 117 blocks, about 23 minutes, on Sepolia at
the testnet default of 12. This alert fires for it. A rewind that orphans that
block makes the lane read the nonce again. If the node drops the
transaction (pools evict an unmined one within hours) or the provider answers
correctly again, the payout is signed at the gateway's own next nonce. A node
that cannot answer at the confirmed block keeps the network held and the series
up, and every cycle fails with "read the EVM treasury nonce at the confirmed
block": fix or replace the provider.

A pending count below the nonce the node reports at the confirmed block, or at
a block an answer was kept at, is a stale answer, from a load-balanced backend
lagging behind the others, say. Signing at it would reuse a nonce the chain has
taken, so the payouts wait and the lane reads again every cycle, also when the
count equals an answer below the depth or a kept answer that has sunk, since
the confirmed block shows the nonce taken. With a count at or below the
gateway's next nonce, payouts are signed at that next nonce, so on every cycle
while payouts wait the lane first reads the nonce at the confirmed block once:
one `eth_getTransactionCount` a cycle, none while no payout waits. An answer there
above the next nonce shows that an outside transaction took it, and the
payouts wait the same way, the series at that answer; the answer is kept in
`evm_nonce_consumption_proofs`. While an answer kept there at a block still
canonical shows the next nonce taken, the payouts wait on it without that read,
and the preparation checks the kept answers once more under the cursor's lock:
one kept since the cycle's reads defers the payout as `rpc_estimate_failed`,
spending no attempt. On each cycle an answer read or kept shows the count, or
the next, taken, the lane logs "a stale EVM treasury
pending nonce, one the chain has already taken, holds its payouts back" with
`blockchain_id`, both nonces and the `block_position` of that answer. They go
out at the fresh count. If the series stays up, fix or replace the provider.

A kept answer stops counting once a lower one is read at a newer confirmed
block: nonces only grow, so the provider answered too high at the earlier block.
While a kept answer holds the payouts, each cycle on which the confirmed block
is newer than the kept answer's block reads the nonce there; an answer below
the kept one (an answer below the gateway's own landed nonces, or a 0 while its
next nonce is above 0, is no answer) retires every answer kept above it at an
older block into `evm_nonce_proof_retirements`, unless it is below the number of
transactions the treasury sent that the scanner recorded by that block: each of
those took a nonce. The lane logs "a lower EVM nonce
answer at a newer confirmed block retired the answers kept above it" with
`blockchain_id`, `address`, `account_nonce`, `block_position`, `retired`, the
`cause` and the `next_step`. A sweep's top-up read retires such an answer the
same way, with no payout waiting. Nothing reads a retired answer again: not
the payout or top-up holds, preparation's lock check, the consumed-nonce door,
the schema's release of an allocation or a gap fill. Nothing is deleted: the
retirement names the block, the answer and the provider that retired the kept
answer. So fixing or replacing a provider that answered too high ends the hold
on the first payout cycle or top-up claim once the confirmed block has moved
past the kept answer's block. The replacement must answer
`eth_getTransactionCount` at a block hash (EIP-1898); while that read fails or
answers no lower, the hold stays. A provider that answers too low, yet not
below those recorded transactions, retires a true answer the same way (history
the treasury made before the scanner followed it is not recorded): the payouts
then sign at the next nonce and the node refuses them (below).

```sql
SELECT proof.block_position, proof.nonce, proof.account_nonce, proof.provider,
       retired.block_position AS retired_at, retired.account_nonce AS retired_by
  FROM evm_nonce_consumption_proofs AS proof
  LEFT JOIN evm_nonce_proof_retirements AS retired ON retired.proof_id = proof.id
 WHERE proof.blockchain_id = '<network id>'
 ORDER BY proof.block_position DESC
 LIMIT 20;
```

Behind a stale count, two cases still sign at a nonce the chain has taken: the
transaction that took it mined after the confirmed block, which no read before
the send sees, or a count at or below the gateway's next nonce while the read
at the confirmed block fails and no kept answer shows that nonce taken. That
read is on every payout's path, so a failure does not hold the payouts. Whether
the node refuses it, does not finish it
within the read's timeout, or the scanner holds no block there yet (for about
the confirmation count of blocks after a fresh anchor), the lane signs at its
own next nonce as before. It logs "the EVM treasury nonce at the confirmed
block went unread, so payouts sign at the gateway's next nonce without that
check until it reads again" once per network and outage, with `blockchain_id`,
`next_nonce` and the `error` that says why, and "the EVM treasury nonce at the
confirmed block reads again" once it does. If that outage persists, fix or
replace the provider. An answer below the nonces the gateway's own
transactions in blocks up to that one had already taken counts as unread too,
and so does a 0 while the gateway's next nonce is above 0 and none of its own
transactions has landed at or below that block: a node may answer 0 for a
block it does not hold instead of refusing, `requireCanonical` notwithstanding
(ethrex does). On a new treasury, a payout signed before the first has
confirmed logs it once. The node refuses
such a send ("nonce too low"). Each lane logs the first refusal, from the
payout, top-up or deposit-address sends alike, as "the node refused an EVM
transaction as nonce too low: another transaction from the address took its
nonce, so nothing was sent" with `blockchain_id`, `address`, `nonce`,
`tx_hash`, the `cause` and the `next_step`, once per address until a send from
it is accepted ("the node accepts EVM transactions from the address again after
refusing one as nonce too low"), not once per resend. The
payout stays `signing` with an `ambiguous_broadcast` case, and nothing else is
signed for it; once the proof that another transaction took its nonce has sunk
below the depth, fail it through the consumed-nonce door (see
**OutboundReconciliationNeedsAnOperator**).

A sweep's gas top-up is signed from the treasury at that same next nonce (0
while the treasury has none yet, as for a payout), so top-ups wait too. The
sweep lane reads the nonce at the confirmed block once for each leg it
prepares: the treasury's for a top-up, a deposit address's for its other legs
(see **DepositsNotSwept**, item 10). A pending count above the next
nonce holds the top-up unsigned whether or not a payout waits, and records the
drift as above, the series at that count and `next_nonce` at the next nonce,
refreshed by each held claim; the lane logs "an EVM treasury pending nonce the
gateway did not allocate holds its sweep gas top-ups back" with
`blockchain_id`, `pending_nonce`, `next_nonce`, `account_nonce` (its answer at
the confirmed block, or `unread`), `block_position`, the `cause` and the
`next_step`. The first held claim whose answer there reaches the count keeps
it in `evm_nonce_consumption_proofs`, and the lane adopts the nonce as a payout
does: on that answer once its block has sunk below the followed reorg depth
while still canonical, and only while the confirmed block reads the count. It
then signs the top-up above it and deletes the drift row. The lane never reads
below the depth itself, so that takes `EVM_MAX_REORG_DEPTH` + 1 blocks less
the confirmation count from the first held claim, plus up to a claim's
2-minute lease, even for an old outside transaction: about 15 minutes on
Ethereum at the default depth and the approved count of 64. A queued payout
adopts it the same way from its own reads, whichever comes first. If
`next_step` says to queue a payout, this lane cannot adopt the nonce itself
and a payout on that network has to. With a count at or below the next nonce,
an answer there above the nonce the top-up would sign at holds it unsigned and
records the drift as above, the series at that answer and `next_nonce` at that
nonce, and keeps the answer in `evm_nonce_consumption_proofs`: while it stays
canonical, and until a lower answer at a newer confirmed block retires it
(above), it holds later top-ups and payouts at that nonce the same way, the
read at the confirmed block unread included. The lane logs "a stale EVM treasury
pending nonce, one the chain has already taken, holds its sweep gas top-ups
back" with `blockchain_id`, both nonces, `next_nonce` and the `block_position`
of the answer. Either hold spends the claim,
and a second miss ends the plan as `plan_expired_unsigned`, so the next session
plans the wallet again; nothing is signed, sent or charged meanwhile. The read
at the confirmed block counts as unread if it fails or answers below the nonces
the gateway's own transactions in blocks up to that one had already taken, or
answers 0 while the gateway's next nonce is above 0 (some nodes answer 0 for a
block they do not hold instead of refusing; the payout lane's read there counts
such an answer as unread too). Unread, a count above
the next nonce waits as above, and with a count at or below it the top-up is
signed as before unless a kept answer shows that nonce taken, logged once per
network and outage as "the EVM treasury
nonce at the confirmed block went unread, so sweep gas top-ups sign without
that check until it reads again" with `blockchain_id` and the `error`, and
"the EVM treasury nonce at the confirmed block reads again, so sweep gas
top-ups are checked against it" once it does.

```sql
SELECT blockchain_id, address, pending_nonce, next_nonce, observed_at
  FROM evm_treasury_nonce_drifts
 ORDER BY observed_at;
```

A transaction you did not send is an incident: the treasury key signed it.
Find it on the node (`eth_getTransactionCount` at `latest` and at `pending`,
`txpool_content`, or a block explorer). If it is a manual transfer of yours,
let it mine. If it must not mine, replace it from the treasury key at the same
nonce with a higher fee, a zero-value transfer to the treasury itself, and let
that mine instead. A wrong provider: fix or replace it.

### FailedPayoutLanded

A failed payout had its own transaction confirmed after all, on any network.
It failed on a proof that none of its transactions could land: on EVM networks
that another transaction took its nonce (`nonce_consumed_elsewhere`); on Tron,
XRPL and Solana that each one expired without landing; on Bitcoin that another
transaction spent its coins (`fail-spent-payout`). The treasury paid it while
the ledger had given its holds back to the project, so the project's balance
still counts that money, and paying the same payout again pays it twice. A
proof is taken and accepted only below the deepest reorg the scanner follows,
so this needs a deeper one (a halted chain recovered onto a branch that drops
what the proof read, or `EVM_MAX_REORG_DEPTH` raised past proofs taken
before), or a node that answered the proof wrongly. The confirmation lane
raises a `failed_payout_landed` treasury incident instead of skipping the
payout's own hash (`amount` is the principal, negative); nothing else moves.
Where no treasury wallet row can name the incident, it logs "a failed payout's
own transaction confirmed and no treasury wallet row names its incident" with
the payout instead. If it paid one of the install's own customer addresses,
its transaction's `transaction.confirmed` carries that address's credit alone,
as `getTransaction` does, and on EVM and Tron waits, with this incident, until
the payout has failed.

```sql
SELECT incident.id, incident.blockchain_id, landed.tx_hash, intent.withdrawal_id,
       incident.amount, incident.detected_at
  FROM treasury_incidents AS incident
  JOIN chain_transactions AS landed ON landed.id = incident.chain_transaction_id
  JOIN signed_transaction_intents AS intent
    ON intent.blockchain_id = landed.blockchain_id AND intent.tx_hash = landed.tx_hash
 WHERE incident.kind = 'failed_payout_landed' AND incident.acknowledged_at IS NULL;
```

The merchant received `payout.failed` and may have sent the payout again.
There is no in-app debit for this: escalate it to whoever owns the deployment's
funds, settle the amount with the merchant, then acknowledge the incident from
the console with what was done.

### TreasuryIncidentsUnacknowledged

Two rules point here. **TreasuryOutflowNotByTheGateway** pages: money left a
treasury in a transaction the gateway did not make (`outside_outflow`), or a
coin a Bitcoin payout had reserved was spent elsewhere
(`reserved_input_spent`). Either means the treasury's key signed outside the
gateway: a transfer of your own, a nonce gap fill's fee (see
**PayoutNotOnChain**), or someone else holding the key. On Tron
nothing else signals it. **TreasuryIncidentsUnacknowledged** is a ticket for
every other kind but `failed_payout_landed` (which has its own page): a fee
the chain charged past its hold (`fee_hold_overrun`), a Solana token account's
rent past its hold, after the cluster's rent rose between signing and landing
or a node under-reported it (`rent_hold_overrun`: compare the node's
`getMinimumBalanceForRentExemption` for 165 bytes with another node's, and
replace a node that answers less), or a token that delivered less than the treasury paid
(`transfer_shortfall`). Those payouts and sweep legs already settled at what
the chain shows.

```sql
SELECT incident.kind, network.name, network.network, landed.tx_hash, incident.amount, incident.detected_at
  FROM treasury_incidents AS incident
  JOIN blockchains AS network ON network.id = incident.blockchain_id
  JOIN chain_transactions AS landed ON landed.id = incident.chain_transaction_id
 WHERE incident.acknowledged_at IS NULL
 ORDER BY incident.detected_at;
```

Read each transaction on an explorer. A movement you cannot account for is a
key compromise until shown otherwise: stop payouts and sweeps on that network
and move what the treasury still holds. Then acknowledge each incident from the
console (Home, **Needs attention**; permission
`custom:treasury_incidents.acknowledge`) with what you found; the alert clears
once none of its kinds is open.

### LaneItemSetAside

One lane item failed the same way five times in a row, so its lane set it aside
and went on with the items behind it. The lanes that do this, and what fails:

* `payout`: a claim the database refuses or that cannot load the payout, or a
  settlement the ledger keeps refusing;
* `sweep_planning` and `sweep_item`: a deposit wallet that breaks every planning
  page, whose sweep hold keeps being refused, or whose reserved leg cannot be
  claimed for signing (per asset), including one that heads the preparation
  queue and finds no leg it can claim (`preparation_claim_refused` with no
  SQLSTATE), which would otherwise hold every wallet behind it;
* `reconciliation`: an EVM payout case whose claim or landed adoption keeps
  rolling back;
* `sweep_reconciliation`: an EVM sweep case whose claim conflicts with its own
  evidence;
* `history`: a history job whose claim, completion or yield keeps
  rolling back.

Back-pressure never counts: a node that does not answer, a rate limit, a lost
lease, a claim another worker took first, a busy address lane, the scanner
behind the head, a policy change, a deadlock, a timeout, or a project short of
native for a sweep's fee hold (**SweepsWaitingForNativeFunds**). Scanner blocks
are never set aside; a block that cannot be ingested halts its network instead
(**ScannerHalted**). A payout's recovery (adopting a landed send, proving a
send absent, requeueing a stranded signing) is not set aside either: it fails
the lane's every cycle (**LaneFailingEveryCycle**).

Nothing moved. No payout was failed or released, no wallet was swept and nothing
was credited: the item waits where it stopped (a payout keeps its status and its
holds), and a restart does not bring it back. A sweep wallet is left out of
planning until it is returned. One set aside with a reserved leg keeps its fee
hold, so its session stays open and that asset's next session waits for it.

```sql
SELECT id, lane, item_id, chain_asset_id, blockchain_id, failure_code,
       consecutive_failures, first_failed_at, quarantined_at
  FROM lane_item_quarantine
 WHERE status = 'operator_attention'
 ORDER BY quarantined_at;
```

`item_id` is the withdrawal (`payout`), the reconciliation case
(`reconciliation`: `outbound_reconciliation_cases`; `sweep_reconciliation`:
`evm_sweep_reconciliation_cases`), the deposit wallet with its asset
(`sweep_planning`, `sweep_item`) or the history job (`history`).
`failure_code` names the step, and for a database refusal its SQLSTATE and
constraint, never error text; the lane's `task_health.last_error` and its log
carry the rest. A `counting` row is a run still in progress, and a success
ends it.

Fix the cause first: for example `custody_identity_inconsistent` (the wallet row
no longer matches its deposit address) or `withdrawal_not_admitted_for_signing`
(the payout's asset is not enabled for withdrawals). A `sweep_item` set aside as
`token_refuses_the_transfer` holds a deposit the token will not move from that
one address, while the treasury may still send it: the issuer froze the address
(USDT's `isBlackListed`, Tron USDT's `getBlackListStatus`, USDC's
`isBlacklisted` on a block explorer). The project's balance still counts that
deposit, and payouts cannot spend it, so settle it with the issuer and the
merchant. A pause of the token or a freeze of the treasury sets no wallet
aside: the token's sweeps wait, uncharged, and "Ready to pay out" reads 0 for
it (**DepositsNotSwept**, item 8). Then press **Retry** beside
the item under Needs attention on the console's Home page. The door needs
`lane_items.return`, records you in the audit trail first, and deletes the
case; the lane takes the item on its next claim, and five more failures the
same way set it aside again. Retry only returns an item to its lane: it never
pays, fails or releases anything by itself.

A payout that can never be paid, such as one of a token that will not be enabled
for withdrawals again, is failed instead: press **Fail payout…** beside it, or
run `fiatless fail-payout` (see **WithdrawalsNotLeavingTheQueue**, item 10). The
other doors end their item's case themselves, so it leaves the list and the
alert clears: a ruling (`settle-payout`), whose payout then settles on its next
cycle, `resolve-case`, the consumed-nonce door, and `fail-payout`.

### DepositsNotSwept

A confirmed deposit of an asset with a sweep policy has waited six hours, and
no sweep enrolled since it confirmed has settled the wallet or found it below
its policy. A sweep the chain included and failed settles without moving
anything, so it does not count. `fiatless_deposit_unswept_seconds{network_id, asset_id}` is the age
of the oldest such deposit since its transaction confirmed. The money is in
custody, but payouts spend the treasury only, so deposits that never reach it
starve them later.

The gauge reads deposits from the last 7 days only: an older one drops out, so
an alert that clears after a week with no new deposit is not resolved.

The deposits no sweep has handled are kept in `unswept_deposit_credits` by the
statements that write the credits, their transactions, the sweeps and the
policies, so the gauge reads each asset's oldest by index, not the week's
deposits. A deposit is handled by a sweep of its wallet and asset that
confirmed and was created after it confirmed, or by the planner's later
answer that the wallet was empty or below its minimum.
Bitcoin's coins, below, are still read from the week's history. The
scrape does not wait for that read: each replica reads beside the scrape, at
most every 30 seconds and for at most 2 minutes, and a scrape serves the newest
read with its ages carried forward. Only a replica's first scrape waits for its
first read. Once no read has finished for 10 minutes, every scrape of that
replica fails, so **FiatlessScrapeFailing** or **FiatlessTargetDown** pages, and
the replica's log names why: `the unswept deposits read failed`, with the
database's error (a read cut at its 2 minutes by a storm of Bitcoin deposit
coins, or a refused query).

A deposit the gauge ages that a sweep has already settled, or one it does not
age though nothing swept it, means the kept list parted from the history (a
table whose triggers were disabled, or a restore of only some tables). This
lists the credits the history owes that the list misses, and those the list
holds that the history does not owe; both are empty:

```sql
-- Deposit credits the kept list and the history disagree on
WITH owed AS (
    SELECT credit.id
      FROM public.chain_effects AS credit
      JOIN public.chain_sweep_policies AS policy ON policy.chain_asset_id = credit.chain_asset_id
      JOIN public.deposit_wallets AS deposit ON deposit.wallet_id = credit.wallet_id
      JOIN public.chain_events AS event ON event.id = credit.event_id AND event.blockchain_id = credit.blockchain_id
      JOIN public.chain_transactions AS chain_tx ON chain_tx.id = event.chain_transaction_id
     WHERE credit.created_at > now() - interval '7 days'
       AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND chain_tx.blockchain_id = event.blockchain_id AND chain_tx.state = 'confirmed'
       AND NOT EXISTS (
           SELECT 1 FROM public.evm_sweep_items AS item
            WHERE item.deposit_wallet_id = deposit.id AND item.chain_asset_id = credit.chain_asset_id
              AND item.created_at > chain_tx.confirmed_at
              AND (item.status = 'settled' AND NOT EXISTS (
                       SELECT 1 FROM public.evm_sweep_leg_executions AS failed
                        WHERE failed.evm_sweep_item_id = item.id
                          AND failed.attention_reason_code = 'protocol_execution_failed')
                   OR item.skip_reason_code IN ('zero_balance', 'below_threshold')))
       AND NOT EXISTS (
           SELECT 1 FROM public.withdrawals AS sweep
            WHERE sweep.source_wallet_id = deposit.id AND sweep.chain_asset_id = credit.chain_asset_id
              AND sweep.kind = 'sweep' AND sweep.status = 'confirmed' AND sweep.created_at > chain_tx.confirmed_at)
       AND NOT EXISTS (
           SELECT 1 FROM public.sweep_verdicts AS verdict
            WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = credit.chain_asset_id
              AND verdict.verdict IN ('zero_balance', 'below_threshold')
              AND verdict.decided_at > chain_tx.confirmed_at)
), kept AS (
    SELECT chain_effect_id AS id FROM public.unswept_deposit_credits
     WHERE credited_at > now() - interval '7 days'
)
SELECT 'missed' AS kind, id FROM (SELECT id FROM owed EXCEPT SELECT id FROM kept) AS missed
UNION ALL
SELECT 'extra', id FROM (SELECT id FROM kept EXCEPT SELECT id FROM owed) AS extra;
```

A row is a defect: save the output and report it. Then set the week's credits
again as the schema owner, which holds credit, transaction and sweep writes
until it commits:

```sql
BEGIN;
LOCK TABLE public.chain_transactions, public.chain_events, public.chain_effects, public.deposit_wallets,
           public.chain_sweep_policies, public.evm_sweep_items, public.evm_sweep_leg_executions,
           public.withdrawals, public.sweep_verdicts
    IN SHARE ROW EXCLUSIVE MODE;
ALTER TABLE public.unswept_deposit_credits DISABLE TRIGGER unswept_deposit_credits_follow_credits;
SELECT public.refresh_unswept_deposit_credits(ARRAY(
    SELECT credit.id FROM public.chain_effects AS credit
     WHERE credit.created_at > now() - interval '7 days' AND credit.wallet_id IS NOT NULL
       AND credit.kind = 'balance_delta' AND credit.amount > 0
    UNION
    SELECT chain_effect_id FROM public.unswept_deposit_credits));
ALTER TABLE public.unswept_deposit_credits ENABLE TRIGGER unswept_deposit_credits_follow_credits;
COMMIT;
```

An `extra` credit can also come from a sweep's planning that ran while that
credit's confirmation was still being written: the planning could not see the
deposit, so its verdict does not cover it, and the next verdict on that wallet
clears it. Only one that outlives the wallet's next sweep is a defect.

Bitcoin has no sweep policies. There a deposit is a coin, owed once the
network's consolidation lane has opened a run, while it is `available` at a
deposit address, from its transaction's confirmation. A run begun after the
coin arrived that signed fewer than its 200-input limit left it out on purpose:
not worth its own input fee at the run's rate, a wallet whose history has not
completed, or a coinbase still maturing. A full run vouches for nothing, so
deposits arriving faster than consolidation drains them (about 2,400 to 4,100
a day at 6 confirmations, see **BitcoinConsolidationStalled**) page here, as
does a lane that was switched off or stopped signing. The coins it counts,
oldest first:

```sql
-- The Bitcoin deposit coins no consolidation took
SELECT coin.txid, coin.vout, coin.address, coin.amount_sat, creator.confirmed_at, coin.created_at AS ingested_at
  FROM bitcoin_utxos AS coin
 CROSS JOIN LATERAL (
     SELECT confirmed_at, state FROM chain_transactions WHERE id = coin.chain_transaction_id OFFSET 0) AS creator
 WHERE coin.blockchain_id = '<network id>' AND coin.status = 'available' AND creator.state = 'confirmed'
   AND coin.created_at > now() - interval '7 days'
   AND EXISTS (SELECT 1 FROM deposit_wallets AS deposit
                WHERE deposit.address = coin.address AND deposit.blockchain_id = coin.blockchain_id)
 ORDER BY creator.confirmed_at
 LIMIT 50;
```

Read the newest runs with the query under **BitcoinConsolidationStalled**: runs
that each take 200 coins mean the backlog outgrows the lane; none recently
means `BITCOIN_SWEEP_ENABLED` is off or the lane fails (`task_health` for
`canonical-bitcoin-sweep-*`).

```sql
SELECT deposit.id AS deposit_wallet_id, deposit.address, deposit.history_sync_status,
       credit.chain_asset_id, chain_tx.tx_hash, chain_tx.confirmed_at,
       (SELECT item.status || coalesce(' ' || item.skip_reason_code, '')
          FROM evm_sweep_items AS item
         WHERE item.deposit_wallet_id = deposit.id AND item.chain_asset_id = credit.chain_asset_id
         ORDER BY item.created_at DESC LIMIT 1) AS newest_sweep_item
  FROM chain_effects AS credit
  JOIN chain_sweep_policies AS policy ON policy.chain_asset_id = credit.chain_asset_id
  JOIN deposit_wallets AS deposit ON deposit.wallet_id = credit.wallet_id
  JOIN chain_events AS event ON event.id = credit.event_id AND event.blockchain_id = credit.blockchain_id
  JOIN chain_transactions AS chain_tx
    ON chain_tx.id = event.chain_transaction_id AND chain_tx.blockchain_id = event.blockchain_id
 WHERE credit.created_at > now() - interval '7 days'
   AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0
   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
   AND chain_tx.state = 'confirmed'
   AND NOT EXISTS (
       SELECT 1 FROM evm_sweep_items AS item
        WHERE item.deposit_wallet_id = deposit.id AND item.chain_asset_id = credit.chain_asset_id
          AND item.created_at > chain_tx.confirmed_at
          AND (item.status = 'settled' AND NOT EXISTS (
                   SELECT 1 FROM evm_sweep_leg_executions AS failed
                    WHERE failed.evm_sweep_item_id = item.id
                      AND failed.attention_reason_code = 'protocol_execution_failed')
               OR item.skip_reason_code IN ('zero_balance', 'below_threshold')))
 ORDER BY chain_tx.confirmed_at;
```

Causes, cheapest first:

1. `history_sync_status` is not `completed`: no sweep enrols the wallet
   (**WalletHistoryNeverCompletes**).
2. The policy was set after the last restart: a policy applies at the next
   restart.
3. No sweep lane runs for the network: its `-sweep-` tasks are missing from
   `task_health`, or `/readyz` says `EVM payouts and sweeping are off`.
4. The newest sweep item is `queued` or `reserved` and does not settle: see
   **LaneMakingNoProgress** for `sweeps` and the sweep reconciliation and reorg
   alerts. A token leg behind its gas top-up waits out a fee above its ceiling,
   unsigned and failing no cycle, logged at `INFO` as "a sweep's token leg waits
   unsigned"; each try spends one of its 20 claims, and a leg out of them ends
   as `preparation_attempts_exhausted` and the next session plans the wallet
   again. A sweep is planned, reserved and prepared only while its network's scanner
   is fewer blocks behind its node than the confirmation count and not fenced,
   stale, halted or failing, and settled only while it is not stale, so a
   scanner past that (**ScannerBehindHead**, **ScannerHalted**) holds that
   network's sweeps and no other network's, spending no session or item
   attempt; what a leg already claimed spends is under **LaneFailingEveryCycle**.
5. The newest item is skipped as `address_lane_busy`: an item from an earlier
   session still holds the address. Skipped as `plan_expired_unsigned`: its
   plan could not be signed on fresh evidence, a fee past its ceiling included,
   and the next session plans the wallet again (see
   **ConsolidationSessionsNotDraining**).
6. The newest item is `queued` and its network pages
   **SweepsWaitingForNativeFunds**: the project cannot hold the sweep's fee.
7. The newest item is `reserved` and its leg is parked (`operator_attention`)
   as `expiry_proof_refused` or `expiry_exit_refused`, on Tron, Solana or XRPL.
   The `-sweep-expiry` lane is this leg's exit: once the leg's window has
   closed and the healthy scanner has read every block that could hold its
   bytes, it ends the leg as `expired_unsent`, skips its item, releases its fee
   hold and resolves its open reconciliation case, and the next session plans
   the wallet again. It parks a leg only when the database refuses that ending
   while a fresh read still chooses the leg: `expiry_proof_refused` when the
   refusal is the proof that the bytes can no longer land, `expiry_exit_refused`
   for any other. A scanner that stopped being healthy in between, or bytes
   that landed in between, park nothing (see **LaneFailingEveryCycle**). A
   parked leg needs nothing from you: the lane tries it again every cycle and
   ends it as soon as the database agrees, one parked before this release
   included. That covers a leg the `-sweep-settlement` lane linked while its
   transaction sat in a block a rewind then took back: once that transaction
   is reverted the link claims nothing, so the leg expires like any other, and
   one an earlier release parked as `expiry_proof_refused` for this leaves at
   the first cycle after the upgrade. A leg that stays parked while its
   network's scanner is healthy keeps failing that lane with `EVM sweep
   execution conflicts with persisted evidence`: the database refuses what the
   lane reads as an ending, which is a defect to report; the lane ends the leg
   at its first cycle after the fix is deployed. Find them with:

   ```sql
   SELECT id, blockchain_id, evm_sweep_item_id, attention_reason_code, attention_requested_at
     FROM evm_sweep_leg_executions
    WHERE status = 'operator_attention'
      AND attention_reason_code IN ('expiry_proof_refused', 'expiry_exit_refused')
    ORDER BY attention_requested_at;
   ```
8. The newest item is a token's, `queued` and never tried (`attempt_count` 0,
   no `failure_code`), and the token has a row in `treasury_transfer_refusals`:
   the token refuses the treasury's own transfer, so all its sweeps wait. Before
   any of a token's wallets is planned, each reserve pass asks the token for the
   treasury's transfer of nothing to itself and, only if the token refuses that,
   of 1 unit, since some tokens (Ethereum's BNB ERC-20) refuse any transfer of
   nothing: an `eth_call` at the block the plan reads (the confirmation
   reference) on EVM, `TriggerConstantContract` at the head on Tron. On EVM a
   wallet's plan asks again at its own block when the reference has moved since
   the pass's probe, and every reservation reads the row again, so a freeze the
   plan's block shows, or a refusal a payout records meanwhile, holds the wallet
   uncharged rather than planning it. While the
   token refuses both, none of its wallets is planned, topped up, held for,
   charged or set aside; the network's native sweeps and its other tokens go
   on. The log says so once, at WARN: "the token refuses the treasury's own
   transfer: its sweeps wait, …" with the network, asset, contract and
   treasury. "Ready to pay out" reads 0 for the token, and Home and the
   network's page say why beside it: "USDT refuses the treasury's own transfer
   since …: its sweeps wait and its payouts fail. Settle it with the issuer; …".
   Its payouts fail as `token_refuses_the_treasury` (**WithdrawalsNotLeavingTheQueue**,
   item 7). Per token the launch checklist lists:

   | Token | What refuses the treasury | Its answer |
   |---|---|---|
   | Ethereum USDT | Tether's blacklist of the treasury (`isBlackListed`) or `pause()` | `execution reverted`, no reason |
   | Ethereum USDC | Circle's blacklist of the treasury (`isBlacklisted`) or `pause()` | `execution reverted: Blacklistable: account is blacklisted`, or `…: Pausable: paused` |
   | Tron USDT | Tether's blacklist (`getBlackListStatus`) or `pause()` | `REVERT opcode executed` |
   | BSC USDT, BSC USDC | neither control today; BSC USDC is upgradeable, so one can arrive | none |

   Check those controls for the treasury's address on a block explorer and settle
   it with the issuer. Nothing else is needed: the first pass whose probe passes
   deletes the row it read (one a payout recorded while that probe was in flight
   stands), logs "its sweeps resume" at INFO and plans each waiting
   wallet, which is swept once. On EVM the hold starts and lifts once the
   issuer's change is as deep as the plan's block; on Tron at once. A pass's
   probe the node does not answer, or that times out, records nothing, and a
   fresh Tron treasury no transaction has created yet passes. A token whose
   probe goes unanswered (on EVM at the pass or at the plan's block, on Tron at
   the pass) waits instead of being planned: none of its wallets is planned or
   charged and no row is written, since only that answer tells a frozen
   treasury from a working one, while the lane's other assets sweep on. The
   log says once, at WARN, "the token's treasury probe at its sweep's block
   went unanswered: its sweeps wait, uncharged, until the node answers there"
   (on Tron "at the head") with the network, asset, contract, treasury, block
   and `next_step`, and "answers again" at INFO when a pass's probe does. It
   clears by itself once the node answers; if it lasts, fix or replace the
   node provider. A treasury that holds none
   of a token refusing any transfer of nothing is held too: send it 1 unit of
   the token. On EVM the hold lifts only once that unit is as deep as the
   plan's block and that block is newer than the refusal row; on Tron, at the
   next pass. A sweep reserved before the
   hold began still signs and sends its legs. The deposits stay on the project's
   ledger meanwhile; if the issuer will not lift it, remove the token's sweep
   policy (`fiatless remove-sweep-policy`) and settle the deposits with the
   issuer and the merchants. A payout's own probe, at the head, writes the same
   row, and each refusal a payout records moves `refused_at` forward (never
   back), so on EVM a re-freeze the payout lane records while the row stands
   holds until the plan's block is newer than it: a sweep probe at a block made
   between an unfreeze and the re-freeze, where the token accepted the
   transfer, does not lift it. The "since" beside "Ready to pay out" is that
   `refused_at`, the newest refusal recorded and not the first, so while
   payouts of the token keep failing it shows the time of the latest one.

   ```sql
   SELECT refusal.blockchain_id, asset.asset_key, refusal.refused_at
     FROM treasury_transfer_refusals AS refusal
     JOIN chain_assets AS asset ON asset.id = refusal.chain_asset_id
    WHERE asset.standard IN ('evm_erc20', 'tron_trc20');
   ```
9. The newest item is a token's on Ethereum or BSC, `reserved` with its gas
   top-up unsigned or skipped as `plan_expired_unsigned`, and
   **TreasuryNonceDrift** fires for the network: the treasury's pending nonce
   is above the next one the gateway allocates, after a treasury transaction
   signed outside the gateway (a manual transfer from a restored wallet, say)
   or on a wrong count from the node. The log says "an EVM treasury pending
   nonce the gateway did not allocate holds its sweep gas top-ups back" with
   the network, both nonces and the `next_step`. No top-up is signed, sent or
   charged meanwhile, and the network's native sweeps and token sweeps that
   need no top-up go on. It needs no payout: the lane adopts the nonce itself
   once its read at the confirmed block has sunk below `EVM_MAX_REORG_DEPTH`,
   about 15 minutes on Ethereum after the first held top-up, and the sweeps
   resume. If it does not, or `next_step` says to queue a payout, follow
   **TreasuryNonceDrift**: a transaction you did not send is an incident.
10. The newest item is `reserved` on Ethereum or BSC, the wallet has never been
   swept, and the log says "an EVM deposit address's first sweep waits until its
   pending nonce is the one its confirmed block shows" with the network, the
   `address`, `pending_nonce`, `account_nonce` (the node's answer at the block
   the confirmation policy calls confirmed, or `unread`), the `block_position`,
   the `cause` and the `next_step`. A deposit address's first leg signs at the
   node's pending count only where that answer is the same; a count above it
   would sign above a nonce nothing fills and strand the address. A pending
   transaction from the address that the gateway did not sign clears by itself
   once it is that deep, which is an incident all the same: the deposit key
   signed it. A node answering a wrong count, or none at that block, does not
   clear: fix or replace the provider. Nothing is signed, sent or charged
   meanwhile and no drift row is written; the leg is claimed again each lease
   until its attempts run out, and the next session plans the wallet again.
   A wallet swept before waits the same way when its pending count is above
   the next nonce the gateway allocates to it: the log says "an EVM deposit
   address's pending nonce is above the gateway's next one, so its sweep
   waits" with the `address`, `pending_nonce`, `next_nonce`, `account_nonce`,
   `cause` and `next_step`. It clears by itself once the count is proven: the
   leg keeps its read at the confirmed block, and once that block has sunk
   below `EVM_MAX_REORG_DEPTH` while the node's count there still equals the
   pending one and the scanner holds as many sends from the address, the
   sweep adopts the count, records an `evm_sweep.deposit_nonce_adopted` audit
   event and signs above it; after a restore that is a sweep the replaced
   database sent after its point. Look the address up on a block explorer: a
   transaction you did not send is an incident, since the deposit key signed
   it; otherwise fix or replace the provider. A held leg, here, in item 9 and
   under **TreasuryNonceDrift**, is an outcome of its claim, not a failure: the
   `-sweep-broadcast` task records the cycle as succeeded however many legs
   wait, so `/readyz` stays ready while they do.
11. On XRPL, the newest item is skipped as `treasury_account_unfunded`,
   `treasury_requires_destination_tag` or
   `treasury_requires_deposit_authorization`. Before it holds any fee, each
   reservation reads the treasury on the validated ledger, because a
   consolidation the treasury cannot receive is included as a failure with its
   fee burned: the treasury account does not exist yet and the amount is below
   the base reserve, the least that creates an account
   (`tecNO_DST_INSUF_XRP`); the treasury sets RequireDest, and a consolidation
   carries no tag (`tecDST_TAG_NEEDED`); or it sets DepositAuth, which refuses
   a deposit address it did not preauthorize (`tecNO_PERMISSION`), and the lane
   holds every one rather than ask which it did. Such an item is
   skipped instead, holding nothing and spending no attempt, and its wallet is
   left out until a new deposit moves it, or for an hour. The log says once, at WARN, "the XRPL treasury cannot receive
   consolidations: each waits, uncharged and named …" with the network,
   `treasury`, `cause` and `next_step`, and "the XRPL treasury receives
   consolidations again" at INFO. For `treasury_account_unfunded`, send the
   treasury at least the base reserve (1 XRP on mainnet) from outside; a
   consolidation of at least that much is sent and creates it. Otherwise clear
   the flag on the treasury: an AccountSet with `ClearFlag` 1 for RequireDest,
   9 for DepositAuth. The held wallets are swept within the hour. A newest
   item `settled` whose leg is parked (`operator_attention`) as
   `protocol_execution_failed` was included and failed by the chain, its fee
   burned, on any network: its wallet is left out the same way, so the lane
   tries it at most once an hour until a new deposit arrives. Look the leg's
   transaction up on a block explorer for the chain's result code and settle
   its cause.
12. On Solana, the newest item is `queued` and never tried, and the log says
   once, at WARN, "the Solana treasury cannot pay a consolidation's fee above
   its rent-exempt minimum: the asset's sweeps wait, unsigned and uncharged"
   with the network, asset, treasury, `lamports`, `rent_exempt_minimum`,
   `held_for_sweeps_and_payouts`, `fee`, `shortfall`, `cause` and `next_step`.
   The treasury signs every consolidation as its fee payer, and the cluster
   refuses a fee payer the fee would leave below its rent-exempt minimum
   (0.00089088 SOL), so a treasury that never held SOL, or one payouts, fees or
   a transfer drained to that floor, could sweep nothing. The SOL that payouts
   in flight hold counts as spent, as other sweeps' fees do. The first sweep of
   a token also pays the treasury's token account rent (0.00203928 SOL, less
   what its address already holds if someone sent it SOL). To spare the
   treasury that rent, open the account from any wallet you control, which pays
   it and needs nothing from the treasury:
   `spl-token create-account <mint> --owner <treasury address> --fee-payer <your keypair>`.
   Nothing is planned, held, signed or charged meanwhile, and the reserve task
   records its cycle as succeeded. Send the treasury at least the `shortfall` in SOL and press
   **Count** for it on the console's Home page so the project's ledger can hold
   the fees; the sweeps resume by themselves and the log says "its sweeps
   resume" at INFO. Payouts leave the floor and one consolidation's fee, twice
   Solana's 5000-lamport base fee. Token sweeps bring no SOL back, though, and a SOL sweep smaller
   than its fee brings back less than it costs, so their fees lower the
   treasury until a SOL sweep or SOL you send refills it. An asset whose
   sweeps wait sits out each pass of the reserve task, which goes on to the
   network's other sweeps, and is asked again on the next pass.
13. On Solana, the log says once, at WARN, "a Solana deposit wallet holds part
   of its balance outside its associated token account: its sweeps move what
   that account holds, and the rest stays credited at the wallet until it is
   moved there" with the `network_id`, `wallet`, `mint`, `outside_atomic`,
   `cause` and `next_step`. Anyone can open another token account the wallet
   owns and pay a token into it, for about 0.002 SOL of rent, and the scanner
   credits the wallet for every token account it owns, while a sweep moves its
   associated account only. Each sweep moves what that account holds once the
   wallet's accounts together hold what the ledger counts there; the rest stays
   at the wallet, counted by the ledger and held on chain, so the deposit
   reconciliation agrees and nothing pages. Payouts
   cannot spend it until it reaches the treasury. To bring it in, move it into
   the wallet's associated account with the wallet's key (the mnemonic at its
   `derivation_path`), paying the fee from a keypair of your own so the wallet
   spends no SOL:
   `spl-token transfer --from <account> --owner <wallet keypair> --fee-payer <your keypair> <mint> <amount> <wallet address>`,
   where `spl-token accounts <mint> --owner <wallet address> -v` lists the
   accounts with their addresses (the others marked `Aux`); add
   `--fund-recipient` if the wallet has no associated account yet, so your
   keypair pays its rent. The wallet's balance does not change, so nothing is credited or
   debited; the scanner records the move at the wallet, so the next session's
   sweep takes it with the rest, and the
   log says "all in its associated token account again" at INFO. Left where it
   is, it stays credited at the wallet and in custody.

14. On EVM, Tron, Solana and XRPL, the newest items are `queued` or
   `reserved`, the network's `-sweep-` tasks succeed in `task_health`, and
   their number grows: deposits arrive faster than the lane takes them. Each
   stage's pace, per network:
   - a session opens for each swept asset at the lane's next tick (every
     30 s) once its last one completed, or once that one has drained for an
     hour, and plans about 100,000 wallets in a minute and a half. Such a
     following session plans only the wallets the earlier one does not hold
     (new deposits, and wallets whose money moved since their skip), and
     reservation takes its wallets first;
   - reservation reads each wallet at the node and broadcast signs and sends
     each leg, item after item, for a quarter of every tick of theirs (a third
     of the poll interval), so each replica takes at most that share of the
     node's rate: about 100 items a tick against a node that answers at once,
     otherwise a quarter of the tick over each item's node round trips (2.5 s
     at the default poll). Reservation asks the network's identity once a
     burst, so an empty wallet costs one round trip and about 25 ms of database
     time: about 33 a tick at a 50 ms round trip;
   - settlement is database-only and settles every leg it can at each poll
     tick. A token sweep's second leg waits for its gas top-up to settle.

   A wallet a sweep found empty or below its policy is not read again until
   its balance can have moved, or for as long as it had been still when
   skipped (see **ConsolidationSessionsNotDraining**), so an idle address
   costs at most one node read a week, not one an hour. Count the backlog:

   ```sql
   SELECT item.chain_asset_id, item.status, count(*), min(item.created_at)
     FROM evm_sweep_items AS item
    WHERE item.blockchain_id = '<network id>' AND item.status IN ('queued', 'reserved')
    GROUP BY 1, 2;
   ```

   The lane's pace follows the node: a provider plan with a higher rate, and
   `*_RPS` raised to it, lets each tick's quarter take more; a nearer node
   takes more items a tick. `*_RPS` is per replica: each replica's client has
   its own limiter at that rate, so set it to the plan's rate divided by the
   replicas, and buy a plan the scanner's replica can still keep pace on. On
   EVM and Tron a replica's scanner and lanes share one client, and a scanner
   request waits behind at most one sweep request; on Solana and XRPL each lane
   and the scanner hold a client of their own at `*_RPS`, so one replica can
   send several times it. Payouts spend the treasury only, so while the backlog drains,
   fund the treasury from outside and press **Count** for it on the console's
   Home page (door `treasury.count`) if payouts wait as
   `treasury_funds_insufficient`.

Nothing is swept or credited by the alert. It clears once a sweep settles the
wallet, and the chain does not fail it, or finds it below its policy.

### SweepsWaitingForNativeFunds

Every sweep holds its fees, gas top-up included, from the project's native
balance on its network (TRX, ETH, BNB): what that account's ledger posted, less
every active hold. Fees spend it and only native deposits and the treasury's
Count refill it, so a project paid in tokens runs short in ordinary operation.
When a sweep's planned hold no longer fits, its item waits in `queued`:
`fiatless_sweeps_waiting_for_native_funds{network_id}` counts those items. A
waiting sweep spends no attempt and is never set aside; the lane plans it once,
then leaves it until the balance covers that plan's hold, and plans it again.
The network's payouts hold their fees from the same balance.

```sql
SELECT account.blockchain_id, asset.asset_key,
       (SELECT coalesce(sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END), 0)
          FROM project_asset_postings AS posting WHERE posting.project_asset_account_id = account.id) AS posted,
       (SELECT coalesce(sum(hold.amount), 0)
          FROM active_project_asset_holds AS hold WHERE hold.project_asset_account_id = account.id) AS held
  FROM project_asset_accounts AS account
  JOIN chain_assets AS asset ON asset.id = account.chain_asset_id
 WHERE asset.standard = 'native' AND account.status = 'active';
```

The exit: send the network's native coin to its treasury address, then press
**Count** for it under Treasury on the console's Home page (door
`treasury.count`), which credits what arrived to the project's ledger. Fund at
least the largest waiting hold; the next reserve tick takes the waiting sweeps,
one two-leg plan at a time since each holds the treasury, and the gauge reads 0.
Nothing needs Retry.

Before this alert existed, a shortage set its wallets aside under `sweep_item`
as `reservation_failed`. Migration 97 returned every row under that code to its
lane once, each with an `audit_events` row by `migration-97`
(`lane_items.return`); one that fails five more times the same way is set aside
again, for its own reason.

### ConsolidationSessionsNotDraining

Consolidation moves deposits into the treasury, and withdrawals spend the
treasury only. A stalled consolidation lane is a payout outage on a delay, even
while every withdrawal metric still looks fine.

```sql
SELECT status, count(*), min(created_at) FROM evm_sweep_sessions GROUP BY 1;
```

Common causes, cheapest first: wallet history not `completed` (see above), a
treasury binding the seed does not derive, which halts the network's sweeps
([signer-binding-provisioning.md](signer-binding-provisioning.md)), the lane
disabled by configuration, or
the source-address mutex held by an item from an earlier session.

A token sweep is planned only when the address's transfer to the treasury
simulates cleanly. On Tron the transfer must return true or log the token's
Transfer of the amount to the treasury (Tron USDT returns false when it
succeeds, and logs it). On EVM it must return true, or nothing at all from a
contract (Ethereum USDT returns nothing); a call cannot show a log there, so a
false is refused. Before any of a token's wallets is planned, the pass asks the
token for the treasury's transfer of nothing to itself; a token that refuses it,
and then 1 unit too, holds all its wallets, uncharged (**DepositsNotSwept**,
item 8). A transfer the token reverts for one address while the treasury may
send, as for an address its issuer blacklisted (Ethereum USDT reverts with no
reason, USDC with
`Blacklistable: account is blacklisted`, Tron USDT with
`REVERT opcode executed`), or asserts on a balance the address does not hold
(`invalid opcode: INVALID`, `EVM error: InvalidFEOpcode`), spends one of the
item's attempts per try as `token_refuses_the_transfer`, and five in a row set
the wallet aside under that name (**LaneItemSetAside**). Any other refusal
spends them as `reservation_failed`. An item out of attempts is skipped
(`reservation_attempts_exhausted`) and the next session enrols the wallet
again, unless it was set aside.

A session enrols its wallets one page per planning lease, so a session for an
asset with many wallets stays `planning` for one lease per page. A claim that
plans a page gives the session its claim budget back, so no number of wallets
fails a session. `failed` with `planning_attempts_exhausted` means its claims
kept planning nothing until the budget ran out; the `-sweep-planning` lane's
`task_health.last_error` says why. The lane opens the next session by itself.
A wallet that fails every page the same way, such as
`custody_identity_inconsistent`, is set aside after five such claims and the
session plans the rest; see **LaneItemSetAside**.

A wallet skipped as `zero_balance` or `below_threshold` is enrolled again only
once its confirmed balance of that asset can have moved: a new transfer at the
address, the confirmation of one, a reorg that takes back a confirmed one or
confirms it again, a credited deposit gap (**DepositGapsOpen**) or an accepted
arrival (**UnrequestedArrivalsOpen**); or once the asset's sweep policy
changed and the lane restarted. A deposit seen while it was still confirming
leaves its wallet skipped on the confirmed balance; the first session after the
deposit confirms plans the wallet. With none of these, the skip holds the
wallet from when it was made for as long as the wallet had been still then
(since its last transfer, or since it requested the asset): an hour at least,
a week at most. A wallet paid a minute before its skip is planned again an hour
after it, which is also how a node's wrong zero on fresh money heals; one idle
for a month is read again a week after its skip. A skip on a node reading below
the wallet's confirmed balance holds only the hour, so a node's wrong zero on
old money heals the same way (**LedgerAboveChain** names a reading that stays low). A token payment that a history
read added to a transaction already confirmed (on Tron, a TRC-20 transfer in a
transaction the TRX read stored first), which the confirmation worker confirms
later, shows none of these: its wallet waits out its hold, an hour, since the
payment is fresh.
**Sweep now** (`POST /api/v1/sweeps/sessions`) runs the same tick under the
same rule: it plans a wallet whose deposit has confirmed, and leaves a held
one to its hold.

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

On EVM and Tron every leg signs on a fresh look at its wallet: the lane reads
the wallet again when it claims the leg, so a leg that waited its turn behind
the treasury, or whose claim missed on a node that did not answer, signs on its
next claim. A look counts while it is under two minutes old by the clock and by
chain time behind the scanner's reference block (where the scanner stored no
block time, by the policy's block gap: 12 blocks on EVM, 20 on Tron). On any
network, a leg that signed nothing and cannot sign on fresh evidence ends its
plan at once: the wallet holds less than the plan moves, a reorg took the
look's block, the head's base fee passed the leg's fee ceiling, on Tron today's
energy and bandwidth prices put the token transfer past its fee ceiling (a
vote raised them since the plan), or, on Solana
and XRPL, which do not look again, the look or the fee quote aged out. So does
a gas top-up whose claim misses twice, so a two-leg plan never holds the
treasury's lane for more than one lease after a miss. The leg is parked and its
item skipped as `plan_expired_unsigned` and its fee hold released, nothing is
charged to the wallet, and the next session plans it again. A token leg behind
its top-up never ends this way, and no plan does once any of its legs signed
bytes: the schema refuses it. Such a leg on Tron, priced past its ceiling,
signs nothing and waits for the price to fall, each claim spending one of its
attempts; when they run out, the exhausted-preparation exit releases its hold.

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
  recreate the `api` (`docker compose --env-file /path/to/operator.env -f
  compose.yml up -d --force-recreate api`; a `restart` keeps the old environment
  file); the policy
  applies to payouts too.
- A run whose every send the node refused gives its coins back once its
  attempts run out (`failure_code = 'every_send_refused'`), and one with a coin
  another transaction spent gives them back at once (`coins_spent_elsewhere`).
  The next run takes them again. One unanswered send is enough to keep the
  coins held: those bytes may be in a mempool.
- A send still waiting on the node when its worker's 2-minute lease ends is
  recorded as unanswered (`send_outcome_unknown`) before anything goes out
  again, and the log says "a Bitcoin consolidation send outlived its worker's
  lease". The next claim sends the same bytes as an attempt of its own and
  charges none of the run's attempts; whatever the slow worker hears back is
  dropped. As above, that run keeps its coins until a version lands or a coin
  is spent elsewhere.
- A run settles only on the version that spent its coins. If a reorg replaces
  its version with a twin (the same spend under another txid, possible with
  legacy `p2pkh` addresses), it retires as `coins_spent_elsewhere`; the twin's
  treasury output posts through the treasury funding gate, or a Count credits
  it while the gate is shut.
- A version of a run that already failed can still land, for example one a
  release before this one gave up on. Once the ingester records its spend the
  lane links it and the treasury credit posts; the run stays `failed`. Until
  then a treasury Count waits on `sweep_unlinked`.
- A run out of attempts that holds no coins is retired as `attempts_exhausted`
  when the next run opens.
- One run takes at most 200 coins, largest first, and leaves out any coin
  worth no more than its own input fee at the run's rate, so dust never blocks
  a sweep; the rest wait for the next run. Only deposit wallets whose history
  sync `completed` are consolidated (see **WalletHistoryNeverCompletes**).
- A coin a coinbase paid (a pool paying a depositor in its blocks) is left out
  of every run until it is 100 blocks deep at the scanner's tip, about 17
  hours: the node refuses to spend it sooner. The first run after that takes
  it; nothing needs doing.
- One run is in flight per network, and the next opens up to 15 minutes after
  it settles at `BITCOIN_CANONICAL_CONFIRMATIONS`. At 6 confirmations that is
  about 200 coins every 70 to 120 minutes, some 2,400 to 4,100 deposits a day.
  Busier deposit traffic piles up on deposit addresses while payouts drain the
  treasury; the count of `available` coins off the treasury address in
  `bitcoin_utxos` shows the backlog, and **DepositsNotSwept** pages once a
  deposit has waited 6 hours.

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

On Tron, Solana and XRPL nothing sends a leg's bytes again, so its case stays
`pending` until one of two lanes closes it: `-sweep-reconciliation` when the
exact bytes land, or `-sweep-expiry` when it ends the leg as `expired_unsent`,
which resolves the case in the same transaction with `resolution_code =
'expired_unsent'`; the database refuses to end a leg and leave its case open.
The upgrade to this release resolved the cases earlier releases left open
beside expired legs the same way (`resolution_actor_id = 'migration-103'`), so
an expired leg no longer keeps this alert up; the metric itself is unchanged.
A case still open there belongs to a leg whose window has not closed yet, or
that the expiry lane parked (**DepositsNotSwept**, item 7).

```sql
SELECT id, blockchain_id, evm_sweep_leg_execution_id, last_safe_error_code, last_error_at, attempt_count
  FROM evm_sweep_reconciliation_cases
 WHERE status IN ('pending', 'retry', 'running')
 ORDER BY created_at;
```

`reconciliation_lookup_failed` (a chain-id, transaction, nonce or head read the
node did not answer) and `reconciliation_pre_send_failed` (the nonce read just
before the resend): fix or replace the provider. For a leg that was never sent,
`reconciliation_pre_send_failed` can also mean a rewind inside the count left
its evidence above the scanner's reference; that clears by itself once the
scanner passes the block again.
`reconciliation_max_fee_below_base_fee`: the bytes go out once the base fee
falls.

### SweepReorgCasesOpen

A settled sweep leg's transaction was orphaned by a chain reorganisation. The
case freezes the swept asset's account and the network's native account, and
while the native account is frozen no payout on the network is sent. A
payout's reorg case and a sweep leg's case can hold that freeze together; it
lifts only once both end.

A leg settles only while its network's scanner is not fenced for a rewind and
its transaction is still confirmed in the block the settlement read it at. A
leg the scanner takes back before it settles opens no case: it stays
`broadcast` on its hold, and the lane sends its bytes again on EVM or lets
them expire elsewhere, as for any leg not yet on chain.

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
the exact bytes, which take the nonce and end the case. That send is a
treasury-key transaction outside the lanes: it takes the treasury's next
nonce, which may be the one a reorged gas top-up on that network is waiting
to land at. That top-up then can never land, and the lane ends its case as
below.

A gas top-up a reorg took back is sent again like any EVM leg while its nonce
is free. Once another treasury transaction has taken that nonce (the account's
count at the block the confirmation policy calls confirmed is past it, and its
hash is not on chain), the sweep lane, in one transaction, records the proof
in `evm_nonce_consumption_proofs`, parks the top-up as
`nonce_consumed_elsewhere`, resolves its case under that code with an audit
row from the worker and thaws the accounts only that case froze. The treasury
is free for payouts and the next plan from then on. If the plan's token leg
never signed, the same transaction parks it beside the top-up, skips the item
and gives the fee hold back, and a later session plans the wallet again. A
token leg that did sign keeps the plan, since its bytes still land once the
wallet has gas, and **DepositsNotSwept** pages while it waits. Send the
wallet that leg's gas limit times its max fee per gas from the treasury: the
lane lands its bytes and the plan settles. If that leg's own nonce is taken
instead, the lane ends the plan as it ends any leg whose nonce was taken. A
parked top-up whose proof a later reorg took back (the transaction that took
its nonce left the chain) holds the treasury again and nothing sends its
bytes, until that transaction lands again or you take the nonce with any
treasury transaction at that nonce, not with the top-up's own bytes, which
would land beside a plan nothing ends.

Off EVM (Tron, Solana, XRPL) nothing sends a reorged leg again. Once its
transaction has expired with its hash not on chain, its bytes can never land.

What nothing else ends, a leg whose nonce another transaction took
(`eth_getTransactionCount` at the latest block is past the leg's nonce, and its
hash is not on chain), an expired leg off EVM, or a case parked on evidence
that disagrees (`reappeared_outcome_unknown`, `reappeared_sender_mismatch`, or
`reappearance_timed_out` from before this release), you end with the audited
door. The door refuses a reorged EVM gas top-up whose plan is still open
("ends in the sweep lane, not at the door"): the lane sends its bytes while the
nonce is free and ends its case once the nonce is taken.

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

### DepositGapsOpen

The deposit reconciliation (`deposit-reconciliation-<network id>`, every
minute) reads each active deposit wallet whose history is `completed` on chain,
the native asset and every token the wallet requested, through the client the
family already reads with: EVM at the scanner's finalized block (it waits while
the scanner is more than 32 blocks behind), Tron's solidified state, Bitcoin's
Esplora confirmed balance, Solana at finalized commitment, XRPL at the validated
ledger, where an account never funded reads 0. Money of an asset the wallet
did not request is no gap here (such a token is not read, and such native
agrees with the ledger's sum): it raises **UnrequestedArrivalsOpen**. Every
wallet is read at least daily, again 15 minutes after anything is recorded at
it, and each cycle reads at most twice its daily share. Measured with 10,000
quiet wallets holding the
native asset and a token: the first day reads each wallet twice (40,000 node
calls), every later day once (20,000 calls, about 14 a minute), and no cycle
reads more than 24 wallets (48 calls). A cycle that reads anything adds two head
reads on Tron and Bitcoin and one or two ledger reads on XRPL.
A reading is compared only once a second one agrees with it, nothing was
recorded at the address between them, the scanner holds the block as deep as
the network's confirmation policy, nothing at or below it waits on a
confirmation, and the wallet's history walk is complete. Then the chain is
compared with the ledger's confirmed balance at that block
(`wallet_asset_balances`' sum, credited gaps included). Tron and Bitcoin answer
for a window of blocks rather than one, so a wallet there that moves every few
minutes is compared only once it rests.

More on chain than in the ledger is a `deposit_gap` incident: money a customer
sent that no decoder recorded, such as a transfer made from inside a contract
on a node without traces, a SELFDESTRUCT, or a shape nobody has seen yet. It is
safe where it is. One incident per wallet and asset follows the latest
comparison and resolves itself when the two agree again. Nothing is credited
automatically. The console lists them under Blockchain, Deposit gaps:

```sql
SELECT gap.id, gap.kind, deposit.external_id, gap.chain_asset_id, gap.position, gap.block_hash,
       gap.chain_balance, gap.ledger_balance, gap.delta, gap.detected_at, gap.last_seen_at
  FROM deposit_gap_incidents AS gap
  JOIN deposit_wallets AS deposit ON deposit.id = gap.deposit_wallet_id
 WHERE gap.status = 'open'
 ORDER BY gap.detected_at;
```

Find the transaction on an explorer, then credit the gap from its page
(Credit, with a reason and, if you found it, the transaction hash). The door
needs `custom:deposit_gaps.credit`, which no seeded role holds
(`security_admin` has it through `*`); you type the amount back. It
credits exactly the delta you saw as an `operator_adjustment` posting, records
your name, the block, the delta and the hash, closes the incident as
`credited`, and sends the merchant `wallet.deposit_credited`. A second call
returns the first credit. It refuses with `gap_changed` (the gap, or the ledger
at its block, moved since the comparison, as when a history walk recorded the
deposit, or is about to: the wallet's history is being walked, or a movement at
or below the block is still confirming; review the gap after the next
comparison), `gap_not_open`, `ledger_above_chain`, `reading_orphaned` (wait for
a new reading) and `account_frozen` (a reorg froze the asset's account: resolve
that case first).

It also refuses with `unnamed_spend_at_address` when a confirmed spend at the
address at or below the gap's block names no wallet, so the ledger never
debited it: the gap is the chain less every recorded movement, and crediting
it would make the ledger count that money as still held. The refusal names the
transaction. Do not credit the gap. No lane of ours made that spend, so a key
outside this install signs for the address (a reused seed's other holder):
treat it as **LedgerAboveChain** does. The gap stays open, a ticket, until an
engineer posts the adjustment that matches what the address holds. A payment
that names no wallet (an unrequested arrival) never offsets such a spend, since
a reorg can take it. Before the address's history floor its earlier life nets
instead: the door refuses only when, in movements that name no wallet, that
life spent more than it received, and names the shortfall.

Crediting money of an asset the wallet did not request (the native coin at a
token-only address) also requests the asset for the address, as accepting an
arrival does: later payments of it there are the customer's like any requested
asset's, and a token sweep's fee paid from the credited coin is counted against
it. The next consolidation that plans the wallet moves the whole balance, credited
part included, on EVM, Tron, Solana and XRPL; a wallet whose last sweep was
skipped for a zero or small balance is planned again by the next session. Bitcoin's
consolidation spends only coins its UTXO set recorded, and a coin no decoder
recorded is not in it: a credited Bitcoin gap stays at the deposit address, where
the chain and the ledger agree. To move it, spend it to the treasury with the
address's key (the mnemonic at the wallet's `derivation_path`); the scanner
records the spend at the deposit address, and the treasury's Count credits what
arrived there.

If a decoder later records the money you credited, the ledger counts it twice
and the next comparison raises **LedgerAboveChain** for the credited amount.

### LedgerAboveChain

The ledger counts more at a customer address than the chain holds at the same
block, after two agreeing readings. Payouts could spend money the project does
not hold, so this pages, and there is no button: nothing is debited or
credited by itself. Causes, most likely first: a credited gap a decoder later
recorded too (the delta equals that credit; its `credit_tx_hash` names the
transaction), money that left the address in a transaction no decoder
recorded, a reorg the ledger kept, or a node answering state from the past.
The comparison also weighs what the ledger itself counts there (effects naming
the wallet, already posted or a linked sweep leg's, and credited gaps): when
that is above the chain while every recorded effect agrees with it, a spend at
the address names no wallet the ledger debits, such as one a key outside
Fiatless signed from our own leftover, or one written beside an accept before
migration 105. `ledger_balance` is then what the ledger counts.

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

Do not credit or count anything to make it go away. A double count stands until
an engineer posts the reversing adjustment; until then the treasury's own
reading still bounds every payout, and the merchant was told to credit a
transaction once (`docs-site/payments.md`). Money that left without a recorded
transaction means a key outside Fiatless signed for the address: treat it as an
incident. The alarm resolves itself once the chain and the ledger agree.

### DepositReconciliationReadsFailing

Some deposit wallets' last on-chain read failed. A refused wallet is retried
after 15 minutes behind every other wallet due, so the lane keeps succeeding
and the alert is the only sign that those wallets are never compared. The
task's last error names the wallet and the node's answer:

```sql
SELECT left(last_error, 400) FROM task_health WHERE task_name LIKE 'deposit-reconciliation-%';

SELECT failure.deposit_wallet_id, deposit.address, failure.failed_at
  FROM deposit_balance_read_failures AS failure
  JOIN deposit_wallets AS deposit ON deposit.id = failure.deposit_wallet_id
 WHERE failure.failed_at IS NOT NULL;
```

A token whose `balanceOf` reverts for an address, a node that cannot serve
state at the scanner's finalized block, or an address the node rejects are
the usual causes. Fix the node or the asset; the wallet is compared again on
its next successful read.

### UnrequestedArrivalsOpen

Money of an active asset its wallet did not request arrived at a customer
address: USDC at a USDT invoice, ether or TRX at a token-only address, a token
at a native-only one. Only assets in `asset_ids` are credited automatically, so
the ledger counts none of it and the merchant hears nothing. The incident
counts what arrived, not what is still there: an address that lived before
this install allocated it (a reused seed) may have spent it before its history
floor, and a spend that no lane of ours made takes it too. `accept` never
leaves the ledger counting more at the address than the address still holds,
even beside a spend the scanner writes while it runs: a write of the asset at
the address in flight when the accept starts commits first and is counted, and
one that reaches the address meanwhile waits for the accept and names the
customer's wallet.
The confirmation worker raises one incident per address and asset when such a
payment confirms, follows it as more arrives, and closes it as `resolved` when
a reorg takes what arrived.
Transfers from the install's own wallets never count, so a gas top-up and what
it leaves behind raise nothing; a zero-value transfer records nothing to count.
`fiatless_unrequested_arrivals_open{network_id}` counts the open incidents.

Every deposit reconciliation cycle (`deposit-reconciliation-<network>`, once a
minute, before its balance reads) also opens any incident that is missing and
follows any that is stale, whatever changed: a token paid while it was admitted
but not yet enabled (raised once `enable-asset` makes it active), an asset made
active again by hand, an address paid before its deposit wallet was active, a
reorg while the asset was quarantined, or anything that changed while the
backend was down (the first walk after a start). An asset that is not active
raises nothing until it is. A failing cycle names the error in `task_health`
(`SELECT left(last_error, 400) FROM task_health WHERE task_name LIKE
'deposit-reconciliation-%'`). This pass walks the network's transactions in
hash order and follows each payment whose share at a customer address drifted.
It stops at half the cycle, so the balance reads still run, and the next cycle
resumes where it stopped: a walk of 300,000 transactions took 12 s on a test
host (2026-11-12), so a network with millions of transactions takes several
cycles to walk, while the confirmation worker keeps each incident current as
payments confirm. Two errors name this section:

- `the unrequested-arrival pass did not finish inside half the cycle`: the
  cycle could not read even one chunk of transactions. Usually another
  session holds a customer address's lock (look for long `advisory` locks in
  `pg_locks`); the next cycle reads a smaller chunk. If it repeats for an
  hour, keep the error for the engineers.
- `an incident counted in full did not finish inside half the pass`: an
  incident whose payments' shares do not add up to it (opened before version
  124, or followed by an older replica during a rolling deploy) is too large
  to count in a quarter of a minute. The walk passes over that address
  meanwhile, and each payment the worker confirms there waits for the same
  count. Run `ANALYZE;`; if the error stays, keep it for the engineers.

```sql
-- The 20 oldest open incidents; OFFSET 20 shows the next ones.
SELECT incident.id, deposit.external_id, incident.deposit_wallet_id, incident.chain_asset_id,
       trim_scale(incident.amount) AS amount,
       unrequested_arrival_review(incident.deposit_wallet_id, incident.chain_asset_id) AS review,
       incident.detected_at
  FROM unrequested_arrival_incidents AS incident
  JOIN deposit_wallets AS deposit ON deposit.id = incident.deposit_wallet_id
 WHERE incident.status = 'open'
 ORDER BY incident.detected_at, incident.id
 LIMIT 20;

SELECT arrival.tx_hash, arrival.block_position, arrival.amount,
       dismissal.chain_effect_id IS NOT NULL AS dismissed
  FROM unrequested_arrivals AS arrival
  LEFT JOIN unrequested_arrival_dismissals AS dismissal ON dismissal.chain_effect_id = arrival.chain_effect_id
 WHERE arrival.deposit_wallet_id = '<deposit wallet id>' AND arrival.chain_asset_id = '<asset id>'
 ORDER BY arrival.block_position;

-- What the address holds of the asset now, and where its history floor is.
SELECT trim_scale(balance.confirmed_amount) AS held, deposit.history_floor_position, deposit.history_sync_status
  FROM deposit_wallets AS deposit
  LEFT JOIN wallet_asset_balances AS balance
    ON balance.wallet_id = deposit.wallet_id AND balance.chain_asset_id = '<asset id>'
 WHERE deposit.id = '<deposit wallet id>';
```

Ask the merchant, then decide with the door, passing the incident's `amount`
and `review` from the first query: the review digests exactly the payments
undecided there, the second query's rows not `dismissed`. Each review reads
every payment at its address whole, so one wide payment (an airdrop) makes
each row cost as much as the payment has transfers: decide those per payment,
as below.

```
fiatless resolve-arrival -incident <id> -amount <amount> -review <review> -as accept -operator <name> -reason <text>
fiatless resolve-arrival -incident <id> -amount <amount> -review <review> -as dismiss -operator <name> -reason <text>
```

The door decides exactly those payments or nothing. If what is undecided at
the address is anything else when it runs (a payment confirmed after you
looked, even while the command waited for it, a reorg took one, or one left and
another of the same amount arrived), it refuses with `arrival_changed`, names
the amount and review undecided now, and changes nothing: the incident stays
open. Look again, ask again if the difference matters, and run it with the new
amount and review. It refuses the same way, without figures, when a payment
reached the address while the command waited and a write or a confirmation of
it is still running: the door never waits for one there, so neither it nor the
scanner is cut as a deadlock victim. Run it again.

One payment to many customer addresses (an airdrop, a multi-send) opens one
incident per address. Decide them with one call per payment and asset instead:

```sql
-- The payments behind the open incidents, the widest first. Each incident's
-- effects and their events are read by index (the OFFSET 0 subqueries), whatever
-- the statistics say.
SELECT event.chain_transaction_id, effect.chain_asset_id, count(DISTINCT incident.id) AS incidents
  FROM unrequested_arrival_incidents AS incident
  JOIN deposit_wallets AS deposit ON deposit.id = incident.deposit_wallet_id
 CROSS JOIN LATERAL (
       SELECT CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END AS address
         FROM chain_runtime_identities AS runtime WHERE runtime.blockchain_id = deposit.blockchain_id) AS spelled
 CROSS JOIN LATERAL (
       SELECT effect.event_id, effect.blockchain_id, effect.chain_asset_id FROM chain_effects AS effect
        WHERE effect.chain_asset_id = incident.chain_asset_id AND effect.address = spelled.address
          AND effect.blockchain_id = deposit.blockchain_id AND effect.wallet_id IS NULL
          AND effect.kind = 'balance_delta' AND effect.amount > 0
       OFFSET 0) AS effect
 CROSS JOIN LATERAL (
       SELECT event.chain_transaction_id FROM chain_events AS event
        WHERE event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
       OFFSET 0) AS event
 WHERE incident.status = 'open'
 GROUP BY 1, 2
 ORDER BY 3 DESC;
```

```
fiatless payment-arrivals -transaction <chain transaction id>
fiatless resolve-payment-arrivals -transaction <id> -asset <asset id> -incidents <n> -amount <amount> -review <review> -as accept -operator <name> -reason <text>
```

`payment-arrivals` prints, per asset, the open incidents holding an undecided
arrival of the payment, what is undecided at those addresses, and its review.
`resolve-payment-arrivals` takes them back and decides every one of those
incidents as `resolve-arrival` would, all of them or none: any refusal below at
any address refuses the whole call, names the first customer refused and how
many are, and changes nothing. An incident there that also holds another
payment's arrivals (`shared` counts them) is decided whole, those arrivals
included. A repeat returns the first decision. An accept refuses
`arrival_changed` without figures, as `resolve-arrival` does, when a payment
reached one of the addresses while it waited and a write or a confirmation of
it is still running: it never waits for one there. Run it again. In the
console, the payment's on-chain record (Canonical Transactions, the
transaction's page) shows the same review with Accept and Dismiss to a role
holding
`custom:unrequested_arrivals.decide`; no seeded role but `security_admin` holds
it. The audit row is `unrequested_arrival.payment_accepted` or
`.payment_dismissed` on the transaction, and every incident it decided points
at it. Accepting takes one PostgreSQL lock for the asset and one per address,
dismissing one per address; past 1,000 addresses either call locks the
incidents table instead, as a confirmation does, and every network's
confirmations wait for it to commit. The lock table holds about
`max_locks_per_transaction` times `max_connections` locks, shared by every
session; a call that finds it full is refused with
`arrivals_exceed_lock_table` and changes nothing. Find who holds the locks and
raise `max_locks_per_transaction` (it takes a PostgreSQL restart) as runbook
5A's
[A lane failing with out of shared memory](canonical-evm-runtime-provisioning.md#a-lane-failing-with-out-of-shared-memory)
shows, then decide again, or decide each incident with `resolve-arrival`.
Both calls read each address a payment paid, and every payment at those
addresses, by index (migration 118 and this release), whatever the statistics
say, and so do the confirmation runs that count the arrivals and post an
accepted payment: no `ANALYZE;` is needed first. On a test database
(2026-11-10), with statistics older than the payments, a payment to 16,000
addresses took 0.5 s to review, 1.6 s to dismiss and 3.5 s to accept; five
payments to the same 10,000 addresses took 1.4 s to review and 6 s to accept,
and the next Tron confirmation run posted all 50,000 credits in 18 s. Each
further payment at the same addresses adds to every figure. Before this
release an accept beside a second payment took minutes, and the confirmation
runs never posted the five payments' credits: each was cut at its lease.
Whether our own wallet sent a payment is read from that payment's own
transfers, whatever the token's history at other addresses (migration 122),
and stored when the payment confirms (migration 125): the listing above, the
review and the console's payment pages read it by key. Twenty payments to the
same 10,000 addresses, beside a million of the token's transfers elsewhere,
took 4.5 to 7 s to review and 24 to 48 s to accept on loaded test hosts
(2026-11-10 and 11), most of it naming the 200,000 arrivals. An accept's time grows with the
arrivals it names, so the console's accept names at most 100,000: past that it
is refused with `arrivals_exceed_console` and changes nothing. Accept those
with `resolve-payment-arrivals`, which has no wait; it holds the addresses'
naming locks while it names, so a payment the scanner writes to one of them
waits for it.

`accept` credits it to the customer as a payment. The asset joins the
address's `asset_ids` (`getWallet` shows it), the wallet is named on each
payment the second query above lists and on the address's life before its
history floor (below), and the confirmation worker posts each transaction once
and sends the merchant `transaction.confirmed` naming the customer, as for any
requested asset. The install's own transfers there since it allocated the
address (gas top-ups, a token leg's fee, a leftover swept back, a payout to it)
are left as they were: the accept neither credits them nor adds them to the
customer's `/transactions?wallet_id=` or `?source=deposit`.
From the next session the address's sweeps take it like any requested asset,
once its history is `completed`, an asset the address had already requested
included: the accept moves its balance (see
**ConsolidationSessionsNotDraining**). Accepting credits every confirmed
payment of that asset there, including what was dismissed before, so its
amount can be more than the one you passed. A payment still confirming when
you accept names no wallet and opens a new incident when it confirms: accept
that one too. One the scanner writes while the accept runs waits for it and
names the customer's wallet, as for any requested asset.

Below the address's history floor (the third query) lies its life before this
install allocated it: a reused seed's earlier install, or an earlier owner.
A requested asset posts that life whole, and so does an accept: what the
address received there, what it spent and the fees it paid, an earlier
install's top-ups included. The decision's amount is therefore the arrivals
net of that earlier life, and can be less than the one you passed: 10 TRX in,
then 8 out with a 0.001 fee, before the floor (as on a reused test-stack
address) credits 1.999 for an incident of 10. The door refuses, changing nothing:

- `arrival_not_in_custody` when nothing of what arrived is left (it all left
  before the floor), and when the ledger would then count more of the asset at
  the address than the address holds confirmed. It names both figures, and any
  money leaving in a transaction still confirming. Do not accept it. Find where
  the money went (a spend that no lane of ours made from an address this
  install allocated means someone else holds its key) and dismiss the arrival;
  if a transaction was still confirming, look again once it confirms.
- `arrival_history_incomplete` while the address's history is not `completed`,
  whether or not the walk has read anything before the floor yet: it may still
  read a spend there. Accept once `fiatless history` shows it completed; a
  failed one needs `fiatless history-resume -wallet <deposit wallet id>` first.
  It refuses the same way while a movement before the floor is still
  confirming, naming its transaction; look again once it confirms.

`dismiss` closes the incident with your reason, for dust such as an
address-poisoning transfer, and credits nothing. Whatever of it is still at the
address stays there; only what arrives later opens a new incident. A dismissal
covers the payments it saw, one by one (`unrequested_arrival_dismissals`): if a reorg
takes one, it stops counting, so it never hides money that arrives later; if
the chain includes that same payment again, it is still dismissed (one the
scanner re-reads as different events opens a new incident instead). To return
money to its sender, accept it instead and pay it out: a dismissed incident
cannot be accepted, and its money is credited only when you accept a later
arrival of that asset there.

Both record your name and reason on the incident and in `audit_events`
(`unrequested_arrival.accepted` or `.dismissed`, with the amount and review you
passed as `expected_amount` and `review`), and a repeat returns the first
decision. The door refuses
with `arrival_not_open` once the incident is decided or resolved; when nothing
undecided is left at the address (a reorg took it), it closes the incident as
`resolved` and the alert clears. It refuses `asset_not_depositable` for an
asset whose deposits are off, as a token enabled with `-withdraw` alone is.
`enable-asset` refuses an asset that is already active, so turn its deposits on
with the door below, then accept again; or dismiss the arrival. Deposits on
also let merchants request the asset for new addresses.

```
fiatless enable-asset-deposit -asset <chain asset id> -operator <name> -reason <text>
```

It records your name and reason in `audit_events` (`chain_asset.enable_deposit`)
and changes nothing else; a repeat says deposits are already on and writes
nothing. It refuses an asset that is not active.

### KeptTotalDrifted

A total the triggers keep differs from the history it sums, on the network the
alert names. `fiatless_kept_totals_drifted{kept,network_id}` counts the rows that
differ, per kept table: `project_asset_account_balances` (what the payout gates,
the reservations and the sweeps' fee gate may spend), `chain_address_balances`,
`treasury_posted_balances`, `unsettled_payout_landings`,
`unlinked_sweep_landings`, `wallet_movements` and `unswept_deposit_credits` (a
deposit the history owes a sweep that the list misses). Each replica compares
them every 15 minutes, one network per statement, beside the scrape. Only a
write past the schema's triggers parts them (a table whose triggers were
disabled, a restore of only some tables), and nothing repairs it by itself:
until it is repaired, the payout gates and Home read the kept figure, not the
history.

Run the table's check above (the account balances under
**WithdrawalsNotLeavingTheQueue**, item 12; the others under **A custody
evaluation run cut by its deadline**, and the deposit credits under
**DepositsNotSwept**), save the rows it lists, report them, and rebuild the
totals as each section says. The series reads 0 at the next pass after the
repair.

### KeptTotalsUnchecked

No pass has compared every kept total of every network with its history for an
hour, or none has finished since the replica started
(`fiatless_kept_totals_checked_seconds` is -1). A comparison that runs past its
two minutes, or that the database refuses, leaves the pass incomplete; the log
says which at ERROR, "a kept total could not be compared with its history",
with `kept`, `network_id` and the error. So does a deployment of more than 71
networks: a pass reads only the first 71 by id, and logs "the kept totals check
reads only the first networks". A drift there would go unseen. Relieve
the database (the query in **A custody evaluation run cut by its deadline**
shows what holds the rows), or run that table's check by hand.

### OutboxNotDraining

Events are durable but not being fanned out, so integrators are not being
called. Age is the signal, not count: a busy outbox is healthy, an old one is
not.

```sql
SELECT count(*), min(occurred_at)
  FROM outbox_events WHERE published_at IS NULL;
```

Every api replica runs the webhook delivery lane, since none starts without
`WEBHOOK_SIGNING_KEY`: an outbox that keeps ageing means the lane's runs fail
(see **LaneFailingEveryCycle**).

### WebhookDeliveriesNotDraining

Events were fanned out, but a delivery has waited more than 15 minutes past its
attempt time, so integrators hear of payments and payouts late. Each event
waits as one delivery per active endpoint, and every confirmed payment to a
customer address queues one, whatever its amount: outsider dust fills this
queue too. A payment still short of its policy at its first check queues a
`transaction.detected` as well, except to an endpoint whose `events` leave it
out; one an outcome its endpoint receives overtook ends
`superseded` unsent and is neither due nor failed. Each replica drains each endpoint on its own, 4 deliveries at a
time, and runs again at once while a run ends with work left. A delivery
waiting out a retry, one out of attempts, and one to a disabled endpoint do not
count.

```sql
-- How far behind each active endpoint is
SELECT endpoint.id, endpoint.url, count(*) AS due,
       clock_timestamp() - min(delivery.next_attempt_at) AS oldest
  FROM webhook_deliveries AS delivery
  JOIN webhook_endpoints AS endpoint ON endpoint.id = delivery.webhook_endpoint_id
 WHERE endpoint.status = 'active' AND delivery.status = 'pending'
   AND delivery.attempt_count < delivery.max_attempts
   AND delivery.next_attempt_at <= clock_timestamp()
 GROUP BY endpoint.id, endpoint.url ORDER BY oldest DESC;
```

- **Every endpoint is behind:** the lane is not running. Read
  `SELECT state, consecutive_failures, left(last_error, 400) FROM task_health
  WHERE task_name = 'webhook-delivery'` (and see **LaneFailingEveryCycle**).
- **One endpoint is behind:** it answers slowly. 4 answers at a time per
  replica is all it gets (80 a second at 50 ms an answer), so one that takes
  seconds falls behind while the others keep up. Make it answer `2xx` at once and do its work after; if it
  cannot, `disableWebhookEndpoint` stops its deliveries for good: those
  waiting are never sent (they stop counting here), so the integrator reads
  the current state of its payments and payouts from the API, and a new
  endpoint receives the events published after it is registered.
- **Every endpoint is a little behind and `due` keeps growing:** more events
  than the replicas deliver. Count recent events by type
  (`SELECT event_type, count(*) FROM outbox_events WHERE occurred_at > now() -
  interval '1 hour' GROUP BY 1`); a flood of `transaction.confirmed` and
  `transaction.detected` is usually dust. Another replica adds 4 deliveries at a time per endpoint.
  An integrator that does not show pending payments can halve a dust flood's
  deliveries: `updateWebhookEndpoint` with `events` listing every type but
  `transaction.detected` stops its `transaction.detected`.

### WebhookDeliveriesFailing

Deliveries exhausted their attempts in the last hour. Usually the receiver, not
us. Confirm with one endpoint before treating it as an outage; a single broken
integrator must not be read as a delivery-lane failure. A failed delivery stays
`failed` after its replay, so the rule counts new failures: it clears an hour
after the last one, whether or not you replayed it.

A delivery that reached no endpoint reads `last_error_code =
'endpoint_unreachable'`. The `api` logs each such attempt at WARN with its
`delivery_id`, `endpoint_id` and the transport's `cause`: an expired or
untrusted certificate, a name that does not resolve or resolves to a non-public
address, a refused connection, a timeout, or response headers over 64 KiB
(`server response headers exceeded`; over HTTP/2 `COMPRESSION_ERROR` or
`response header list larger than advertised limit`). Tell the merchant what the
cause names, then replay.

The `failed` count is a running total that `webhook_delivery_totals` keeps as
each delivery ends, so a scrape never reads the delivery history. Each run of
the lane removes up to 1000 deliveries that ended more than 30 days ago (a dead
letter whose replay is still kept stays with it), and the total does not fall
when they go. The count of what the table still holds is
`SELECT status, count(*) FROM webhook_deliveries GROUP BY status`; it reads
every delivery, so expect seconds on a large install.

Replay is supported and is a first-class operation: a replayed delivery is a
new generation of the same event, not an edit of the old one. A delivery whose
replica stopped during its last attempt is dead-lettered with
`last_error_code = 'delivery_lease_expired'` once its lease runs out; replay it
like any other. Builds older than migration 132 put such a delivery back to
pending, where nothing claimed it again; the upgrade to this release
dead-letters every one they left, and each run of the lane dead-letters any an
older replica still running beside it leaves, so they reach this alert and
replay too:

```sql
-- Should stay empty: what is pending with no attempt left
SELECT id, webhook_endpoint_id, outbox_event_id, last_attempt_at
  FROM webhook_deliveries WHERE status = 'pending' AND attempt_count >= max_attempts;
```

A `superseded` delivery is no failure and the alert does not count it: a
`transaction.detected` the lane did not send because a later
`transaction.confirmed` or `transaction.reverted` of its payment came first.
It is final, and replay refuses it.
