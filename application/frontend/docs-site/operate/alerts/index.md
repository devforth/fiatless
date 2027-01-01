---
title: "Alerts"
---

# Alerts

Fiatless ships its alert rules as a Prometheus rules file ([the rules](../reference/alerts.md), with a download). Load it
into the Prometheus, Grafana Alerting or other system that scrapes the api ([Monitoring](../connect/monitoring.md)), and
route the alerts to a person: Fiatless sends no message by itself. Each rule's `runbook` annotation links its section on
these pages:

| Page | What it covers |
|---|---|
| [Readiness](readiness.md) | The scrape, the replicas and the alerting path itself |
| [Scanners](scanners.md) | Each network's scanner: behind its chain, or halted |
| [Lanes](lanes.md) | Background lanes that do no work |
| [History](history.md) | The check of a new customer address, and addresses used before Fiatless |
| [Recovery](recovery.md) | An open recovery after a restore, and a network halted by its treasury binding |
| [Payouts](payouts.md) | Payouts that do not go out, land or settle, the treasury cases behind them, and approvals |
| [Sweeps](sweeps.md) | Deposits not swept, and Bitcoin's consolidation |
| [Deposits](deposits.md) | Customer addresses whose balance on chain disagrees with the ledger, and held payments nobody answers |
| [Ledger totals](ledger.md) | The totals the ledger keeps, checked against its history |
| [Webhooks](webhooks.md) | Events and deliveries that are late or refused |

Watch the host yourself: its disk above all, then its memory and CPU. Fiatless does not see them.

## Page and ticket {#severity}

Each rule carries a `severity` label:

- `page` wakes someone: money is not moving, a treasury moved without the gateway, or every other alert may be blind.
- `ticket` waits for working hours: work piles up or a case waits for a person, and nothing is lost meanwhile.
- `watchdog` is [Watchdog](readiness.md#watchdog) alone. It always fires. Route it to a dead man's switch, never to a
  person.

## Who runs the queries {#queries}

A query on these pages only reads: run it as any role with `SELECT` on its tables, or as the role its section names, never
as the api's own. A block that starts with `BEGIN;` repairs: run it as the schema owner, the role `fiatless migrate` runs
as, and only when its section says so. Save what a check lists before you repair anything.

## Before anything else {#before-anything-else}

Two read-only checks answer most alerts.

**1. Ask the replica.** `GET /readyz` answers `200` when it is ready, and `503` while it is `starting` (a rollout, wait) or
`degraded` (something needs you). With a key that holds `admin:metrics` it also says what decided: keep the line
`Authorization: Bearer <key>` in a file only you can read, and send it with `curl -H @<file> .../readyz`
([Monitoring](../connect/monitoring.md#metrics-key)).

- `chains` names a network that was left out at startup, and why: its settings, its node, or for Bitcoin a
  `BITCOIN_CANONICAL_MAX_REORG_DEPTH` that is not below the network's confirmation count. Nothing watches such a network
  meanwhile. The gateway tries again by itself and restarts (exit code 75) once it works. A wrong setting needs you: fix
  it and [recreate the `api`](../install/configuration.md#apply-a-change).
- `money_lanes` names a network that runs but does not pay or sweep, and why.
- `tasks` names a lane that fails or stopped: see the next check.

An error text that could hold a key is withheld there and written to the api's log.

**2. Ask the database what the lanes did.**

```sql
SELECT task_name, state, consecutive_failures,
       clock_timestamp() - updated_at        AS since_heartbeat,
       clock_timestamp() - last_success_at   AS since_success,
       runner_id, left(last_error, 200)      AS last_error
  FROM task_health
 ORDER BY updated_at;
```

One row per lane, shared by every replica; it survives a restart.

## Dashboard {#dashboard}

Panels to build in any tool that reads Prometheus. [Metrics](../reference/metrics.md) lists every series.

| Panel | Query | Reads as |
| --- | --- | --- |
| Lane heartbeat | `max by (task) (fiatless_task_heartbeat_age_seconds)` | A climbing line is a lane that went silent. |
| Lane failures | `max by (task) (fiatless_task_consecutive_failures)` | Above 0 is a lane that fails. |
| Lane run time | `max by (task) (fiatless_task_running_seconds)` | A ramp that never resets is a run that hangs. |
| Lane progress | `max by (lane, network_id) (fiatless_lane_stalled_seconds)` | A ramp is a lane that finishes nothing it owes. |
| Readiness | `min by (instance) (fiatless_ready)` | 1 for every ready replica. |
| Scanner freshness | `max by (network_id, stream) (fiatless_chain_sync_checkpoint_age_seconds)` | Seconds since the last step. A ramp is a stuck scanner. |
| Scanner progress | `max by (network_id, stream) (fiatless_chain_sync_checkpoint_position)` | Should only rise. |
| Scanner lag | `max by (network_id, stream) (fiatless_chain_sync_lag_blocks)` and `max by (network_id, stream) (fiatless_chain_sync_lag_seconds)` | Blocks, and seconds, behind the node's head. 0 at the head. |
| Newest block | `max by (network_id, stream) (fiatless_chain_sync_block_age_seconds)` | Near the chain's block time. A ramp is a node at a stopped head. |
| Halted scanners | `fiatless_chain_sync_checkpoints_halted` | Above 0 needs a person. |
| Recovery hold | `fiatless_recovery_hold_open` | 1 while a recovery holds payouts and sweeps. |
| Treasury binding | `fiatless_treasury_binding_halted` | 1 for a network halted by another seed ([TreasuryBindingHalted](recovery.md#treasurybindinghalted)). |
| Wallet history | `sum by (status) (fiatless_wallet_history_sync)` | Only `completed` addresses are swept. |
| History jobs | `sum by (status) (fiatless_history_backfill_jobs)` | The backlog of history reads. |
| Withdrawals | `sum by (kind, status) (fiatless_withdrawals)` | Watch the queued payouts. |
| Not on chain | `max by (network_id, kind) (fiatless_withdrawal_unlanded_seconds)` | The oldest one sent and not in a block. |
| Consolidation (Bitcoin) | `sum by (status) (fiatless_bitcoin_sweep_runs)` | The runs that fill the Bitcoin treasury. |
| Deposits not swept | `max by (network_id, asset_id) (fiatless_deposit_unswept_seconds)` | The oldest deposit that waits for a sweep. |
| Sweeps waiting for funds | `max by (network_id) (fiatless_sweeps_waiting_for_native_funds)` | Above 0, the treasury is short of the native coin. |
| Payouts off chain | `max by (network_id) (fiatless_payouts_off_chain)` | Finished payouts, sweeps and gas top-ups that a reorg left without the transaction that ended them. |
| Reconciliation | `sum by (status) (fiatless_outbound_reconciliation_cases)` | `operator_attention` needs a person. |
| Deposit gaps | `sum by (kind) (fiatless_deposit_gap_incidents_open)` and `sum by (network_id) (fiatless_deposit_balance_read_failures)` | `ledger_above_chain` is an alarm. |
| Balance checks | `max by (network_id) (fiatless_deposit_balance_check_oldest_due_seconds)` | Near 0 while the checks keep up. |
| Webhooks | `fiatless_outbox_events_unpublished` and `fiatless_outbox_oldest_unpublished_seconds` | Count for volume, age for health. |
| Deliveries | `sum by (status) (fiatless_webhook_deliveries)` and `max(fiatless_webhook_oldest_due_delivery_seconds)` | `failed` counts every delivery that ever failed. |
| Set-aside items | `sum by (lane) (fiatless_lane_items_quarantined)` | Above 0 needs a person. |
| Deposit keys | `sum by (network_id) (fiatless_deposit_keys_set_aside)` | Customer addresses whose key does not match. Above 0 needs a person. |
