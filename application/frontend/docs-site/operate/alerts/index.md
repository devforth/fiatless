---
title: "Alerts"
---

# Alerts

Fiatless ships its alert rules as a Prometheus rules file ([the rules](../reference/alerts.md), with a download of
the file). Load it into the Prometheus, Grafana Alerting or other system that scrapes the api
([Monitoring](../connect/monitoring.md)). Fiatless sends no message to anyone by itself: an alert reaches a person
only through the delivery you route the rules to. Each rule's `runbook` annotation links its section on these pages,
one page per rule group:

| Page | What it covers |
|---|---|
| [Readiness](readiness.md) | The scrape, the replicas and the alerting path itself |
| [Scanners](scanners.md) | Each network's scanner: stalled, behind its node, halted, or holding old blocks |
| [Lanes](lanes.md) | Background lanes that stopped, fail every cycle, never finish or do no work |
| [History](history.md) | A deposit address's freshness check, and addresses used before Fiatless |
| [Recovery](recovery.md) | An open recovery after a restore, and a network halted by its treasury binding |
| [Payouts](payouts.md) | Payouts that do not go out, land or settle, the treasury cases behind them, and approvals |
| [Sweeps](sweeps.md) | Deposits not swept, and Bitcoin's consolidation runs |
| [Deposits](deposits.md) | Customer addresses whose chain balance disagrees with the ledger, balance checks that fall behind, and unrequested deposits |
| [Ledger totals](ledger.md) | The totals the ledger keeps, checked against its history |
| [Webhooks](webhooks.md) | Events not published, and deliveries late or refused |

## Page and ticket {#severity}

Each rule carries a `severity` label, which your routing reads:

- `page` wakes someone: money is not moving, a treasury moved without the gateway, or every other alert may be blind.
- `ticket` waits for working hours: work piles up, or a case waits for a person, and nothing is lost meanwhile.
- `watchdog` is [Watchdog](readiness.md#watchdog) alone. It always fires; route it to a dead man's switch, never to a
  person.

The thresholds and `for` durations fit the shipped cycle times. Adapt them to yours before you rely on them.

## Who runs the queries {#queries}

A query on these pages with no role named only reads: run it as any role with `SELECT` on the tables it names, such
as a read-only role you grant for diagnosis, never as the api's own. A block that repairs (it starts with `BEGIN;` and
turns a trigger off) runs as the schema owner, the role `fiatless migrate` runs as, which owns every table, and only
when its section says so. Save what a check lists before you repair anything, and report every row a check calls a defect.

## Before anything else {#before-anything-else}

Two checks answer most of these, and both are read-only.

**1. Ask the process what it thinks.**

```
GET /readyz
```

Unauthenticated, `200` when the replica is serving. It returns JSON with one
entry per check (`database`, `schema`, `chains`, `tasks`, `money_lanes`) and a
status of `ready`, `starting` or `degraded`. Both un-ready answers are `503`.
Without a key each check gives its name and status alone; its detail, which
names what decided and every network, setting or lane these pages say a check
names, needs an API key that holds `admin:metrics`, sent from a file only you
may read, since every account on the host reads a command line:
`curl -H @<file> .../readyz`, the file holding the line
`Authorization: Bearer <key>` ([Monitoring](../connect/monitoring.md#metrics-key)).

* `starting` — a lane has not completed its first cycle yet. Nothing is wrong;
  this is a rollout. Do not page.
* `degraded` — a lane stopped, is failing every cycle, is wedged inside a run,
  the schema is behind, or a configured chain or network was left out at
  startup. Someone is paged.

A failed `chains` check names each chain or network left out and why: its own
configuration, node or provisioning failed, so nothing watches it and it hands
out no address; a network whose treasury binding its seed does not derive is
not left out but halted, and `money_lanes` names it
([TreasuryBindingHalted](recovery.md#treasurybindinghalted)). An EVM
network without valid fee limits is not left out either: it takes deposits,
pays and sweeps nothing, and `money_lanes` names its sweep skip until its
console page sets them. The rest of the process keeps running, and the check also names
the next composition attempt: what was left out is composed again in the
background, and once it composes the process exits with code 75 so the
restart policy starts it with every chain (see [Deploy](../install/deploy.md)). A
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
keeps the old environment file), or raise the count above the depth on the
console's Confirmation Policies page (which refuses a Bitcoin count at or
below the depth): the next composition attempt then composes Bitcoin. A
depth lowered below the reorgs the network makes halts the scanner at the next
deeper one ([Halted scanner](../incidents/halted-scanner.md)): prefer raising the count. A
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
keeps its deposits and payouts, even when every EVM network is skipped. It also
says `turn Auto sweep on for` a Bitcoin network that runs payouts while its Auto
sweep is off, as the network's page does: payouts spend the treasury, which only
sweeps fill. The reason for a lane failure is in `task_health.last_error` (query
below) and in the process log.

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

## Dashboard {#dashboard}

Panel definitions, not a dashboard file. Every panel is one query against the
scrape, so any tool that reads the exposition format can build it; nothing here
assumes a particular product. The test suite checks that every metric these
pages name is one this build exports.

| Panel | Query | Reads as |
| --- | --- | --- |
| Lane heartbeat | `max by (task) (fiatless_task_heartbeat_age_seconds)` | Flat lines are healthy lanes; a climbing line is a lane going silent. |
| Lane failures | `max by (task) (fiatless_task_consecutive_failures)` | Anything above zero is a lane doing no work while heart-beating, except the Tron custody fallback's one failure per start (see **LaneFailingEveryCycle**). |
| Lane run time | `max by (task) (fiatless_task_running_seconds)` | A sawtooth is normal; a ramp that never resets is a wedged run. |
| Lane progress | `max by (lane, network_id) (fiatless_lane_stalled_seconds)` | Absent while a lane owes nothing; a sawtooth is a lane finishing its work, a ramp is one finishing none. |
| Readiness | `min by (instance) (fiatless_ready)` | 1 for every replica `/readyz` calls ready. |
| Scanner freshness | `max by (network_id, stream) (fiatless_chain_sync_checkpoint_age_seconds)` | Seconds since each stream last completed a step against its node; a sawtooth under the poll interval is healthy, on a chain with no new blocks too. A ramp is how far behind a stuck stream is. |
| Scanner progress | `max by (network_id, stream) (fiatless_chain_sync_checkpoint_position)` | Should rise monotonically; flat means stalled. |
| Scanner lag | `max by (network_id, stream) (fiatless_chain_sync_lag_blocks)` and `max by (network_id, stream) (fiatless_chain_sync_lag_seconds)` | Blocks behind the node's head, and the age of the newest block scanned while behind; 0 at the head. The blocks stand still while the node's head cannot be read: for a stuck stream read Scanner freshness. |
| Halted scanners | `fiatless_chain_sync_checkpoints_halted` | Any non-zero value is human work. |
| Recovery hold | `fiatless_recovery_hold_open` | 1 while a point-in-time recovery holds payouts, sweeps and new addresses; human work. |
| Treasury binding | `fiatless_treasury_binding_halted` | 1 per network whose seed derives another treasury than the bound one; human work ([TreasuryBindingHalted](recovery.md#treasurybindinghalted)). |
| Wallet history | `sum by (status) (fiatless_wallet_history_sync)` | Anything outside `completed` never consolidates. |
| History jobs | `sum by (status) (fiatless_history_backfill_jobs)` | Per-wallet download backlog. |
| Withdrawals | `sum by (kind, status) (fiatless_withdrawals)` | Payouts, sweeps and gas top-ups by status; watch queued payouts. |
| Not on chain | `max by (network_id, kind) (fiatless_withdrawal_unlanded_seconds)` | Absent while every broadcast payout, sweep and gas top-up is in a block. |
| Consolidation (Bitcoin) | `sum by (status) (fiatless_bitcoin_sweep_runs)` | Treasury funding on Bitcoin, where a stalled run blocks payouts first. |
| Deposits not swept | `max by (network_id, asset_id) (fiatless_deposit_unswept_seconds)` | Age of the oldest deposit no sweep has handled; it should fall back with every sweep cycle. |
| Sweeps waiting for funds | `max by (network_id) (fiatless_sweeps_waiting_for_native_funds)` | Queued sweeps whose fee ceiling the ledger's native balance cannot hold; 0 while it can. |
| Reorg cases | `sum by (status) (fiatless_outbound_reorg_cases)` | Orphaned payouts, sweeps and gas top-ups. |
| Reconciliation | `sum by (status) (fiatless_outbound_reconciliation_cases)` | Parked payout, sweep and gas top-up cases; on EVM only the exact signed transaction landing closes one without a human. |
| Deposit gaps | `sum by (kind) (fiatless_deposit_gap_incidents_open)` and `sum by (network_id) (fiatless_deposit_balance_read_failures)` | Customer addresses read on chain against the ledger; `ledger_above_chain` is an alarm. |
| Balance checks | `max by (network_id) (fiatless_deposit_balance_check_oldest_due_seconds)` | How long the balance check due longest has waited past its time; near 0 while the checks keep up, a ramp is one never read. |
| Unrequested arrivals | `sum by (network_id) (fiatless_unrequested_arrivals_open)` | Customer addresses holding an asset they did not request; each waits for an operator. |
| Webhooks | `fiatless_outbox_events_unpublished` and `fiatless_outbox_oldest_unpublished_seconds` | Count for volume, age for health. |
| Deliveries | `sum by (status) (fiatless_webhook_deliveries)` and `max(fiatless_webhook_oldest_due_delivery_seconds)` | Receiver-side failures, and how far the delivery lane is behind; a few seconds is healthy. `failed` and `superseded` count every delivery that ever ended so; `pending` and `delivering` are what waits now. Delivered deliveries are not counted. |
| Set-aside items | `sum by (lane) (fiatless_lane_items_quarantined)` | Items a lane stopped retrying after the same failure five times; any non-zero value is human work. |
| Deposit keys | `sum by (network_id) (fiatless_deposit_keys_set_aside)` | Customer addresses whose key derives another address, set aside at once; any non-zero value is human work. |
